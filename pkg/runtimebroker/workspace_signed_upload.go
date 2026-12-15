// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package runtimebroker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

// The signed-URL workspace upload (sync-from).
//
// The broker sends batches of up to api.WorkspaceUploadBatchSize (500) filtered
// manifest files to the Hub's broker-self workspace-upload endpoint, which
// returns PUT-only signed URLs and required headers. The broker then PUTs each
// file straight to the object store through an os.Root on the workspace
// directory, using the plain uninstrumented defaultSignedDownloadClient.
//
// A signed URL is a bearer capability. Nothing here logs, stores, or returns
// one: every failure is mapped to a signedUploadError carrying only the batch
// and file index, an HTTP status, and a fixed class.

// signedUploadError is the only error the signed-URL workspace upload returns.
// It holds no URL, path, bucket, or response text.
type signedUploadError struct {
	// Stage is "batch" for a batch URL request to the Hub, "file" for an object
	// PUT or file read.
	Stage string
	// Batch is the 1-based batch number.
	Batch int
	// File is the 0-based index of the file in its batch, -1 for a batch request.
	File int
	// Status is the HTTP status, 0 when there was none.
	Status int
	// Class is one of the signedClass* constants, "http_<status>" for an object
	// PUT status, or "endpoint_<status>" for a Hub status.
	Class string
}

func (e *signedUploadError) Error() string {
	if e.Stage == "batch" {
		return fmt.Sprintf("signed workspace upload: batch %d request: %s", e.Batch, e.Class)
	}
	return fmt.Sprintf("signed workspace upload: batch %d file %d: %s", e.Batch, e.File, e.Class)
}

// signedUploadTarget identifies the agent and Hub connection for a signed-URL
// workspace upload.
type signedUploadTarget struct {
	AgentID       string
	HubConnection string
}

// signedUploadSettings are the signed-URL upload's object client, batch URL
// requester, and timing. Zero-value fields take their defaults.
type signedUploadSettings struct {
	// client PUTs to the signed URLs. Must stay a plain uninstrumented client.
	client *http.Client
	// requestBatch replaces the Hub batch URL request (tests).
	requestBatch func(ctx context.Context, target signedUploadTarget, req *api.WorkspaceUploadRequest) (*api.WorkspaceUploadResponse, error)
	// sleep waits between retries; returns ctx.Err() when ctx ends first.
	sleep func(ctx context.Context, d time.Duration) error
	// now is the clock for batch expiry.
	now func() time.Time
	// batchBackoff are the waits before each batch request retry.
	batchBackoff []time.Duration
	// fileBackoff are the waits before each object PUT retry.
	fileBackoff []time.Duration
	// concurrency is the number of concurrent object PUTs.
	concurrency int
	// stallTimeout ends an object PUT that makes no progress for this long.
	stallTimeout time.Duration
}

func (st signedUploadSettings) resolved() signedUploadSettings {
	if st.client == nil {
		st.client = defaultSignedDownloadClient
	}
	if st.sleep == nil {
		st.sleep = sleepCtx
	}
	if st.now == nil {
		st.now = time.Now
	}
	if st.batchBackoff == nil {
		st.batchBackoff = defaultSignedPageBackoff
	}
	if st.fileBackoff == nil {
		st.fileBackoff = defaultSignedFileBackoff
	}
	if st.concurrency <= 0 {
		st.concurrency = signedDownloadConcurrency
	}
	if st.stallTimeout <= 0 {
		st.stallTimeout = signedDownloadStallTimeout
	}
	return st
}

// errNoSignedUploadHub: the request's Hub connection is not known or has no
// client, so there is no Hub to ask for signed PUT URLs.
var errNoSignedUploadHub = errors.New("no hub connection for the signed workspace upload")

// signedWorkspaceUploadTarget uploads files from workspacePath via Hub-issued
// signed PUT URLs in batches of api.WorkspaceUploadBatchSize.
func (s *Server) signedWorkspaceUploadTarget(ctx context.Context, target signedUploadTarget, workspacePath string, files []transfer.FileInfo) error {
	if len(files) == 0 {
		return nil
	}
	st := s.signedUpload.resolved()
	if st.requestBatch == nil {
		st.requestBatch = s.requestSignedUploadBatch
	}
	root, err := os.OpenRoot(workspacePath)
	if err != nil {
		return &signedUploadError{Stage: "file", Batch: 0, File: -1, Class: signedClassWrite}
	}
	defer func() { _ = root.Close() }()

	u := &signedUploader{st: st, target: target, root: root}
	return u.run(ctx, files)
}

func (s *Server) requestSignedUploadBatch(ctx context.Context, target signedUploadTarget, req *api.WorkspaceUploadRequest) (*api.WorkspaceUploadResponse, error) {
	s.hubMu.RLock()
	conn := s.hubConnections[target.HubConnection]
	s.hubMu.RUnlock()
	if target.HubConnection == "" || conn == nil || conn.HubClient == nil {
		return nil, errNoSignedUploadHub
	}
	return conn.HubClient.RuntimeBrokers().WorkspaceUpload(ctx, conn.BrokerID, target.AgentID, req)
}

type signedUploader struct {
	st     signedUploadSettings
	target signedUploadTarget
	root   *os.Root
}

func (u *signedUploader) run(ctx context.Context, files []transfer.FileInfo) error {
	for start, batchNum := 0, 1; start < len(files); start, batchNum = start+api.WorkspaceUploadBatchSize, batchNum+1 {
		end := start + api.WorkspaceUploadBatchSize
		if end > len(files) {
			end = len(files)
		}
		if err := u.uploadBatch(ctx, batchNum, files[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func (u *signedUploader) uploadBatch(ctx context.Context, batchNum int, batch []transfer.FileInfo) error {
	done := make(map[string]bool, len(batch))
	idleRefreshes := 0

	for {
		remaining := make([]transfer.FileInfo, 0, len(batch)-len(done))
		reqFiles := make([]api.WorkspaceUploadFileRequest, 0, len(batch)-len(done))
		for _, f := range batch {
			if done[f.Path] {
				continue
			}
			remaining = append(remaining, f)
			reqFiles = append(reqFiles, api.WorkspaceUploadFileRequest{
				Path: f.Path,
				Size: f.Size,
			})
		}
		if len(remaining) == 0 {
			return nil
		}

		resp, err := u.fetchBatch(ctx, batchNum, &api.WorkspaceUploadRequest{Files: reqFiles})
		if err != nil {
			return err
		}

		urlsByPath := make(map[string]api.WorkspaceUploadFile, len(resp.Files))
		for i, uf := range resp.Files {
			if uf.Path == "" || uf.URL == "" {
				return &signedUploadError{Stage: "file", Batch: batchNum, File: i, Class: signedClassInvalidEntry}
			}
			if _, dup := urlsByPath[uf.Path]; dup {
				return &signedUploadError{Stage: "file", Batch: batchNum, File: i, Class: signedClassInvalidEntry}
			}
			urlsByPath[uf.Path] = uf
		}
		for i, f := range remaining {
			if _, ok := urlsByPath[f.Path]; !ok {
				return &signedUploadError{Stage: "file", Batch: batchNum, File: i, Class: signedClassInvalidEntry}
			}
		}

		deadline := uploadBatchDeadline(resp, u.st.now())
		completedSinceRefresh := 0
		needRefresh := deadline.Sub(u.st.now()) < signedDownloadRefreshMargin
		if !needRefresh {
			completed, refresh, err := u.round(ctx, batchNum, remaining, urlsByPath, done)
			if err != nil {
				return err
			}
			completedSinceRefresh = completed
			if !refresh {
				return nil
			}
		}

		if completedSinceRefresh == 0 {
			idleRefreshes++
		} else {
			idleRefreshes = 0
		}
		if idleRefreshes > signedDownloadMaxIdleRefreshes {
			return &signedUploadError{Stage: "batch", Batch: batchNum, File: -1, Class: signedClassExpired}
		}
	}
}

func uploadBatchDeadline(resp *api.WorkspaceUploadResponse, received time.Time) time.Time {
	if resp.ExpiresInSeconds > 0 {
		return received.Add(time.Duration(resp.ExpiresInSeconds) * time.Second)
	}
	return resp.Expires
}

func (u *signedUploader) fetchBatch(ctx context.Context, batchNum int, req *api.WorkspaceUploadRequest) (*api.WorkspaceUploadResponse, error) {
	for attempt := 0; ; attempt++ {
		resp, err := u.st.requestBatch(ctx, u.target, req)
		if err == nil {
			if resp == nil {
				return nil, &signedUploadError{Stage: "batch", Batch: batchNum, File: -1, Class: signedClassDecode}
			}
			return resp, nil
		}
		mapped, retryable := mapUploadBatchError(batchNum, err)
		if !retryable || ctx.Err() != nil || attempt >= len(u.st.batchBackoff) {
			if ctx.Err() != nil {
				return nil, &signedUploadError{Stage: "batch", Batch: batchNum, File: -1, Class: contextClass(ctx.Err())}
			}
			return nil, mapped
		}
		if serr := u.st.sleep(ctx, u.st.batchBackoff[attempt]); serr != nil {
			return nil, &signedUploadError{Stage: "batch", Batch: batchNum, File: -1, Class: contextClass(serr)}
		}
	}
}

func mapUploadBatchError(batchNum int, err error) (*signedUploadError, bool) {
	out := &signedUploadError{Stage: "batch", Batch: batchNum, File: -1}
	var apiErr *apiclient.APIError
	switch {
	case errors.Is(err, errNoSignedUploadHub):
		out.Class = signedClassNoHub
		return out, false
	case errors.As(err, &apiErr):
		out.Status = apiErr.StatusCode
		out.Class = "endpoint_" + strconv.Itoa(apiErr.StatusCode)
		return out, apiErr.StatusCode >= 500
	}
	out.Class = transportClass(err)
	if out.Class == signedClassDecode {
		return out, false
	}
	return out, out.Class != signedClassCanceled
}

func (u *signedUploader) round(
	ctx context.Context,
	batchNum int,
	remaining []transfer.FileInfo,
	urlsByPath map[string]api.WorkspaceUploadFile,
	done map[string]bool,
) (int, bool, error) {
	roundCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		path  string
		state signedFileState
		err   error
	}

	work := make(chan int)
	results := make(chan result)
	var wg sync.WaitGroup
	workers := u.st.concurrency
	if workers > len(remaining) {
		workers = len(remaining)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				f := remaining[i]
				uf := urlsByPath[f.Path]
				st, err := u.putFile(roundCtx, batchNum, i, f, uf)
				results <- result{path: f.Path, state: st, err: err}
			}
		}()
	}
	go func() {
		defer close(work)
		for i := range remaining {
			select {
			case work <- i:
			case <-roundCtx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()

	completed := 0
	refresh := false
	var firstErr error
	for r := range results {
		switch r.state {
		case signedFileDone:
			done[r.path] = true
			completed++
		case signedFileRefresh:
			refresh = true
		case signedFileFailed:
			if firstErr == nil {
				firstErr = r.err
				cancel()
			}
		}
	}
	if firstErr != nil {
		return completed, false, firstErr
	}
	if err := ctx.Err(); err != nil {
		return completed, false, &signedUploadError{Stage: "batch", Batch: batchNum, File: -1, Class: contextClass(err)}
	}
	return completed, refresh, nil
}

func (u *signedUploader) putFile(ctx context.Context, batchNum, index int, f transfer.FileInfo, uf api.WorkspaceUploadFile) (signedFileState, error) {
	fail := func(status int, class string) (signedFileState, error) {
		return signedFileFailed, &signedUploadError{Stage: "file", Batch: batchNum, File: index, Status: status, Class: class}
	}
	if err := transfer.ValidateRelPath(f.Path); err != nil || transfer.ExcludeWorkspaceObject(f.Path) != transfer.WorkspaceObjectKept {
		return fail(0, signedClassInvalidEntry)
	}
	rel := filepath.FromSlash(f.Path)
	for attempt := 0; ; attempt++ {
		fh, err := u.root.Open(rel)
		if err != nil {
			return fail(0, signedClassWrite)
		}
		info, statErr := fh.Stat()
		if statErr != nil || !info.Mode().IsRegular() {
			_ = fh.Close()
			return fail(0, signedClassWrite)
		}
		if info.Size() != f.Size {
			_ = fh.Close()
			return fail(0, signedClassSizeMismatch)
		}
		status, class, retryable := signedPutOnce(ctx, u.st.client, uf.URL, uf.Headers, fh, f.Size, u.st.stallTimeout)
		_ = fh.Close()
		switch {
		case class == "":
			return signedFileDone, nil
		case status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden:
			return signedFileRefresh, nil
		case !retryable || ctx.Err() != nil || attempt >= len(u.st.fileBackoff):
			if err := ctx.Err(); err != nil {
				return fail(0, contextClass(err))
			}
			return fail(status, class)
		}
		if err := u.st.sleep(ctx, u.st.fileBackoff[attempt]); err != nil {
			return fail(0, contextClass(err))
		}
	}
}
