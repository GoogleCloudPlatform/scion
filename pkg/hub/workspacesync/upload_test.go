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

package workspacesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeUploadStore struct {
	store.Store
	agents    map[string]*store.Agent
	providers map[string]bool // "projectID|brokerID"
}

func (f *fakeUploadStore) GetAgent(_ context.Context, id string) (*store.Agent, error) {
	a, ok := f.agents[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *a
	return &cp, nil
}

func (f *fakeUploadStore) GetProjectProvider(_ context.Context, projectID, brokerID string) (*store.ProjectProvider, error) {
	if !f.providers[projectID+"|"+brokerID] {
		return nil, store.ErrNotFound
	}
	return &store.ProjectProvider{ProjectID: projectID, BrokerID: brokerID}, nil
}

type recordedSignCall struct {
	objectPath string
	opts       storage.SignedURLOptions
}

type fakeUploadStorage struct {
	provider storage.Provider
	bucket   string
	mu       sync.Mutex
	calls    []recordedSignCall
	signErr  error
	headers  map[string]string
}

func (f *fakeUploadStorage) Provider() storage.Provider { return f.provider }
func (f *fakeUploadStorage) Bucket() string             { return f.bucket }
func (f *fakeUploadStorage) Close() error               { return nil }
func (f *fakeUploadStorage) Upload(context.Context, string, io.Reader, storage.UploadOptions) (*storage.Object, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeUploadStorage) Download(context.Context, string) (io.ReadCloser, *storage.Object, error) {
	return nil, nil, errors.New("not implemented")
}
func (f *fakeUploadStorage) Delete(context.Context, string) error         { return nil }
func (f *fakeUploadStorage) DeletePrefix(context.Context, string) error   { return nil }
func (f *fakeUploadStorage) Exists(context.Context, string) (bool, error) { return false, nil }
func (f *fakeUploadStorage) GetObject(context.Context, string) (*storage.Object, error) {
	return nil, storage.ErrNotFound
}
func (f *fakeUploadStorage) List(context.Context, storage.ListOptions) (*storage.ListResult, error) {
	return &storage.ListResult{}, nil
}
func (f *fakeUploadStorage) Copy(context.Context, string, string) (*storage.Object, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeUploadStorage) GenerateSignedURL(_ context.Context, objectPath string, opts storage.SignedURLOptions) (*storage.SignedURL, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, recordedSignCall{objectPath: objectPath, opts: opts})
	if f.signErr != nil {
		return nil, f.signErr
	}
	u := "https://storage.example.com/" + f.bucket + "/" + url.PathEscape(objectPath) +
		"?X-Signature=SECRET-TOKEN-" + fmt.Sprint(len(f.calls))
	hdrs := map[string]string{}
	for k, v := range f.headers {
		hdrs[k] = v
	}
	return &storage.SignedURL{
		URL:     u,
		Method:  opts.Method,
		Headers: hdrs,
		Expires: time.Now().Add(opts.Expires),
	}, nil
}

type uploadTestFixture struct {
	st      *fakeUploadStore
	stor    *fakeUploadStorage
	broker  string
	project string
	agent   *store.Agent
	hubID   string
	denials int
	logBuf  bytes.Buffer
}

func newUploadTestFixture(provider storage.Provider) *uploadTestFixture {
	f := &uploadTestFixture{
		broker:  "broker-1",
		project: "proj-1",
		hubID:   "hub-1",
		stor: &fakeUploadStorage{
			provider: provider,
			bucket:   "ws-bucket",
			headers:  map[string]string{"Content-Type": "application/octet-stream"},
		},
	}
	f.agent = &store.Agent{
		ID:              "agent-1",
		Slug:            "agent-slug",
		ProjectID:       f.project,
		RuntimeBrokerID: f.broker,
		Phase:           string(state.PhaseRunning),
	}
	f.st = &fakeUploadStore{
		agents:    map[string]*store.Agent{f.agent.ID: f.agent},
		providers: map[string]bool{f.project + "|" + f.broker: true},
	}
	return f
}

func (f *uploadTestFixture) doPost(t *testing.T, callerBrokerID, targetBrokerID, agentID string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	switch v := body.(type) {
	case nil:
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		var err error
		raw, err = json.Marshal(v)
		require.NoError(t, err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+targetBrokerID+"/agents/"+agentID+"/workspace-upload", bytes.NewReader(raw))
	rr := httptest.NewRecorder()
	var stor storage.Storage
	if f.stor != nil {
		stor = f.stor
	}
	deps := Deps{
		Store:           f.st,
		Storage:         stor,
		HubID:           f.hubID,
		SignedURLExpiry: 15 * time.Minute,
		Log:             slog.New(slog.NewTextHandler(&f.logBuf, nil)),
		CallerBrokerID: func(context.Context) (string, bool) {
			if callerBrokerID == "" {
				return "", false
			}
			return callerBrokerID, true
		},
		LogAuthzDenial: func(*http.Request, string, string) {
			f.denials++
		},
	}
	HandleUpload(rr, req, deps, targetBrokerID, agentID)
	return rr
}

func TestHandleUpload_AuthzMatrix(t *testing.T) {
	validReq := api.WorkspaceUploadRequest{
		Files: []api.WorkspaceUploadFileRequest{
			{Path: "main.go", Size: 42},
			{Path: "dir/sub.txt", Size: 0},
		},
	}

	for _, provider := range []storage.Provider{storage.ProviderGCS, storage.ProviderS3} {
		t.Run("self broker succeeds on "+string(provider), func(t *testing.T) {
			f := newUploadTestFixture(provider)
			if provider == storage.ProviderS3 {
				f.stor.headers = map[string]string{
					"Content-Type":   "application/octet-stream",
					"x-amz-acl":      "private",
					"Content-Length": "42",
				}
			}
			rr := f.doPost(t, f.broker, f.broker, f.agent.ID, validReq)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			var resp api.WorkspaceUploadResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
			require.Len(t, resp.Files, 2)
			assert.Equal(t, 900, resp.ExpiresInSeconds)
			assert.WithinDuration(t, time.Now().Add(15*time.Minute), resp.Expires, time.Minute)
			assert.Equal(t, "main.go", resp.Files[0].Path)
			assert.NotEmpty(t, resp.Files[0].URL)
			assert.Equal(t, f.stor.headers, resp.Files[0].Headers)

			wantPrefix := storage.WorkspaceStoragePath(f.hubID, f.project, f.agent.ID) + "/files/"
			require.Len(t, f.stor.calls, 2)
			assert.Equal(t, wantPrefix+"main.go", f.stor.calls[0].objectPath)
			assert.Equal(t, http.MethodPut, f.stor.calls[0].opts.Method)
			assert.Equal(t, "application/octet-stream", f.stor.calls[0].opts.ContentType)
			require.NotNil(t, f.stor.calls[0].opts.ContentLengthRange)
			assert.Equal(t, int64(42), f.stor.calls[0].opts.ContentLengthRange.Min)
			assert.Equal(t, int64(42), f.stor.calls[0].opts.ContentLengthRange.Max)

			assert.Equal(t, wantPrefix+"dir/sub.txt", f.stor.calls[1].objectPath)
			require.NotNil(t, f.stor.calls[1].opts.ContentLengthRange)
			assert.Equal(t, int64(0), f.stor.calls[1].opts.ContentLengthRange.Min)
			assert.Equal(t, int64(0), f.stor.calls[1].opts.ContentLengthRange.Max)
		})
	}

	t.Run("no broker identity gets 403", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		rr := f.doPost(t, "", f.broker, f.agent.ID, validReq)
		assert.Equal(t, http.StatusForbidden, rr.Code)
		assert.Equal(t, 1, f.denials)
	})

	t.Run("different broker identity gets 403", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		rr := f.doPost(t, "other-broker", f.broker, f.agent.ID, validReq)
		assert.Equal(t, http.StatusForbidden, rr.Code)
		assert.Equal(t, 1, f.denials)
	})

	t.Run("agent assigned to another broker gets 404", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		rr := f.doPost(t, "other-broker", "other-broker", f.agent.ID, validReq)
		assert.Equal(t, http.StatusNotFound, rr.Code)
	})

	t.Run("unknown agent gets 404", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		rr := f.doPost(t, f.broker, f.broker, "no-such-agent", validReq)
		assert.Equal(t, http.StatusNotFound, rr.Code)
	})

	t.Run("withdrawn project provider gets 403", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		delete(f.st.providers, f.project+"|"+f.broker)
		rr := f.doPost(t, f.broker, f.broker, f.agent.ID, validReq)
		assert.Equal(t, http.StatusForbidden, rr.Code)
		assert.Equal(t, 1, f.denials)
	})

	t.Run("non-running agent gets 409", func(t *testing.T) {
		for _, phase := range []state.Phase{state.PhaseProvisioning, state.PhaseStopped, state.PhaseCreated} {
			f := newUploadTestFixture(storage.ProviderGCS)
			f.agent.Phase = string(phase)
			rr := f.doPost(t, f.broker, f.broker, f.agent.ID, validReq)
			assert.Equal(t, http.StatusConflict, rr.Code, "phase=%s", phase)
		}
	})

	t.Run("deleting agent gets 409", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		f.agent.DeletionState = store.DeletionStateDeleting
		assert.Equal(t, http.StatusConflict, f.doPost(t, f.broker, f.broker, f.agent.ID, validReq).Code)

		f2 := newUploadTestFixture(storage.ProviderGCS)
		f2.agent.DeletedAt = time.Now()
		assert.Equal(t, http.StatusConflict, f2.doPost(t, f2.broker, f2.broker, f2.agent.ID, validReq).Code)
	})

	t.Run("local storage gets 409 workspace_download_unsupported", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderLocal)
		rr := f.doPost(t, f.broker, f.broker, f.agent.ID, validReq)
		require.Equal(t, http.StatusConflict, rr.Code)
		var resp struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeWorkspaceDownloadUnsupported, resp.Error.Code)
	})

	t.Run("nil storage gets 409 workspace_download_unsupported", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		f.stor = nil
		rr := f.doPost(t, f.broker, f.broker, f.agent.ID, validReq)
		require.Equal(t, http.StatusConflict, rr.Code)
		var resp struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeWorkspaceDownloadUnsupported, resp.Error.Code)
	})

	t.Run("validation rejects bad requests with 400", func(t *testing.T) {
		tooMany := make([]api.WorkspaceUploadFileRequest, api.WorkspaceUploadBatchSize+1)
		for i := range tooMany {
			tooMany[i] = api.WorkspaceUploadFileRequest{Path: fmt.Sprintf("f-%04d.txt", i), Size: 1}
		}
		cases := []struct {
			name string
			body any
		}{
			{"empty body", ""},
			{"invalid json", "{bad"},
			{"empty files", api.WorkspaceUploadRequest{}},
			{"too many files", api.WorkspaceUploadRequest{Files: tooMany}},
			{"oversized body", `{"files":[{"path":"` + strings.Repeat("a", workspaceUploadMaxBody+10) + `","size":1}]}`},
			{"duplicate path", api.WorkspaceUploadRequest{Files: []api.WorkspaceUploadFileRequest{{Path: "a.txt", Size: 1}, {Path: "a.txt", Size: 1}}}},
			{"negative size", api.WorkspaceUploadRequest{Files: []api.WorkspaceUploadFileRequest{{Path: "a.txt", Size: -1}}}},
			{"parent traversal", api.WorkspaceUploadRequest{Files: []api.WorkspaceUploadFileRequest{{Path: "../etc/passwd", Size: 1}}}},
			{"nested traversal", api.WorkspaceUploadRequest{Files: []api.WorkspaceUploadFileRequest{{Path: "a/../../b", Size: 1}}}},
			{"absolute path", api.WorkspaceUploadRequest{Files: []api.WorkspaceUploadFileRequest{{Path: "/etc/passwd", Size: 1}}}},
			{"nul byte", api.WorkspaceUploadRequest{Files: []api.WorkspaceUploadFileRequest{{Path: "a\x00b.txt", Size: 1}}}},
			{"backslash", api.WorkspaceUploadRequest{Files: []api.WorkspaceUploadFileRequest{{Path: `a\b.txt`, Size: 1}}}},
			{"excluded .scion file", api.WorkspaceUploadRequest{Files: []api.WorkspaceUploadFileRequest{{Path: ".scion", Size: 1}}}},
			{"excluded .scion subdir", api.WorkspaceUploadRequest{Files: []api.WorkspaceUploadFileRequest{{Path: ".scion/config.yaml", Size: 1}}}},
			{"excluded uppercase .SCION", api.WorkspaceUploadRequest{Files: []api.WorkspaceUploadFileRequest{{Path: ".SCION/id", Size: 1}}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newUploadTestFixture(storage.ProviderGCS)
				rr := f.doPost(t, f.broker, f.broker, f.agent.ID, tc.body)
				assert.Equal(t, http.StatusBadRequest, rr.Code, "body=%s", rr.Body.String())
				assert.Empty(t, f.stor.calls, "must not sign URLs on invalid request")
			})
		}
	})
}

func TestHandleUpload_SignedURLNotLoggedOrLeaked(t *testing.T) {
	t.Run("success log never includes signed URLs or paths", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		rr := f.doPost(t, f.broker, f.broker, f.agent.ID, api.WorkspaceUploadRequest{
			Files: []api.WorkspaceUploadFileRequest{{Path: "secret/file.txt", Size: 10}},
		})
		require.Equal(t, http.StatusOK, rr.Code)
		logs := f.logBuf.String()
		assert.Contains(t, logs, "Workspace upload batch issued")
		assert.NotContains(t, logs, "SECRET-TOKEN")
		assert.NotContains(t, logs, "storage.example.com")
		assert.NotContains(t, logs, "secret/file.txt")
	})

	t.Run("signing failure logs fixed error class only", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderS3)
		f.stor.signErr = errors.New("bucket=secret-bucket key=internal/path SignatureDoesNotMatch")
		rr := f.doPost(t, f.broker, f.broker, f.agent.ID, api.WorkspaceUploadRequest{
			Files: []api.WorkspaceUploadFileRequest{{Path: "main.go", Size: 10}},
		})
		require.Equal(t, http.StatusBadGateway, rr.Code)
		assert.NotContains(t, rr.Body.String(), "secret-bucket")
		assert.NotContains(t, rr.Body.String(), "SignatureDoesNotMatch")
		logs := f.logBuf.String()
		assert.Contains(t, logs, "error_class=storage_error")
		assert.NotContains(t, logs, "secret-bucket")
		assert.NotContains(t, logs, "SignatureDoesNotMatch")
	})
}

func TestHandleUpload_FileSizeCap(t *testing.T) {
	const fiveGiB int64 = 5 << 30

	t.Run("exact 5 GiB file is accepted", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		rr := f.doPost(t, f.broker, f.broker, f.agent.ID, api.WorkspaceUploadRequest{
			Files: []api.WorkspaceUploadFileRequest{{Path: "max.bin", Size: fiveGiB}},
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		var resp api.WorkspaceUploadResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		require.Len(t, resp.Files, 1)
		assert.Equal(t, "max.bin", resp.Files[0].Path)
		require.Len(t, f.stor.calls, 1)
		require.NotNil(t, f.stor.calls[0].opts.ContentLengthRange)
		assert.Equal(t, fiveGiB, f.stor.calls[0].opts.ContentLengthRange.Min)
		assert.Equal(t, fiveGiB, f.stor.calls[0].opts.ContentLengthRange.Max)
	})

	t.Run("5 GiB plus 1 byte is rejected with 400", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		rr := f.doPost(t, f.broker, f.broker, f.agent.ID, api.WorkspaceUploadRequest{
			Files: []api.WorkspaceUploadFileRequest{{Path: "too-big.bin", Size: fiveGiB + 1}},
		})
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Empty(t, f.stor.calls, "must not sign URLs on oversize file")

		fNeg := newUploadTestFixture(storage.ProviderGCS)
		rrNeg := fNeg.doPost(t, fNeg.broker, fNeg.broker, fNeg.agent.ID, api.WorkspaceUploadRequest{
			Files: []api.WorkspaceUploadFileRequest{{Path: "neg.bin", Size: -1}},
		})
		require.Equal(t, http.StatusBadRequest, rrNeg.Code)
		assert.JSONEq(t, rrNeg.Body.String(), rr.Body.String(), "oversize rejection must match negative-size error shape")
	})

	t.Run("mixed valid and oversize files rejected as a whole without partial signing", func(t *testing.T) {
		f := newUploadTestFixture(storage.ProviderGCS)
		rr := f.doPost(t, f.broker, f.broker, f.agent.ID, api.WorkspaceUploadRequest{
			Files: []api.WorkspaceUploadFileRequest{
				{Path: "small.txt", Size: 42},
				{Path: "huge.bin", Size: fiveGiB + 1},
			},
		})
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Empty(t, f.stor.calls, "must not partially sign valid files before rejecting oversize file")
	})
}
