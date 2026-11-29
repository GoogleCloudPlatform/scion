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

package convjob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

type recordedListCall struct {
	Prefix           string
	Delimiter        string
	MaxResults       int
	StartOffset      string
	ObjectsReturned  int
	PrefixesReturned int
}

type pagedTrackingStorage struct {
	storage.Storage
	mu           sync.Mutex
	listCalls    []recordedListCall
	existsCalls  int
	getObjCalls  int
	downloadKeys []string
}

func (p *pagedTrackingStorage) List(ctx context.Context, opts storage.ListOptions) (*storage.ListResult, error) {
	res, err := p.Storage.List(ctx, opts)
	p.mu.Lock()
	defer p.mu.Unlock()
	call := recordedListCall{
		Prefix:      opts.Prefix,
		Delimiter:   opts.Delimiter,
		MaxResults:  opts.MaxResults,
		StartOffset: opts.StartOffset,
	}
	if res != nil {
		call.ObjectsReturned = len(res.Objects)
		call.PrefixesReturned = len(res.Prefixes)
	}
	p.listCalls = append(p.listCalls, call)
	return res, err
}

func (p *pagedTrackingStorage) Exists(ctx context.Context, objectPath string) (bool, error) {
	p.mu.Lock()
	p.existsCalls++
	p.mu.Unlock()
	return p.Storage.Exists(ctx, objectPath)
}

func (p *pagedTrackingStorage) GetObject(ctx context.Context, objectPath string) (*storage.Object, error) {
	p.mu.Lock()
	p.getObjCalls++
	p.mu.Unlock()
	return p.Storage.GetObject(ctx, objectPath)
}

func (p *pagedTrackingStorage) Download(ctx context.Context, objectPath string) (io.ReadCloser, *storage.Object, error) {
	p.mu.Lock()
	p.downloadKeys = append(p.downloadKeys, objectPath)
	p.mu.Unlock()
	return p.Storage.Download(ctx, objectPath)
}

// TestDiscoverAndRun_StreamsPerProjectAndRunBounded proves that discovery
// paginates per project and streams per run so parent memory is bounded by a
// single run's listing rather than the hub's history, while preserving
// contract-v3 §E/§F guarantees (no per-run HEAD, manifests read only for runs
// that actually convert).
func TestDiscoverAndRun_StreamsPerProjectAndRunBounded(t *testing.T) {
	const (
		hubID        = "hub-bounded"
		numProjects  = 12
		runsPerProj  = 4
		segsPerRun   = 3
		listPageSize = 5
	)

	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	tCommit := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	expectedTotalRuns := numProjects * runsPerProj
	expectedAlreadyDone := 0
	expectedConverted := 0

	for p := 0; p < numProjects; p++ {
		projID := fmt.Sprintf("proj-%02d", p)
		for r := 0; r < runsPerProj; r++ {
			agentID := fmt.Sprintf("agent-%02d", r)
			runID := fmt.Sprintf("run-%02d", r)
			var byteStart int64
			for s := 0; s < segsPerRun; s++ {
				chunk := []byte(fmt.Sprintf("{\"line\":%d}\n", s))
				writeRawSegment(t, loc, testSegmentSpec{
					hubID: hubID, projectID: projID, agentID: agentID, runID: runID,
					harness: "claude", relPath: ".claude/projects/w/sess.jsonl",
					generation: 0, byteStart: byteStart, raw: chunk,
					committedAt: tCommit.Add(time.Duration(s) * time.Minute), v2: true,
				})
				byteStart += int64(len(chunk))
			}
			// Mark half the runs as already converted so we can prove zero
			// manifests are downloaded for them.
			if r%2 == 0 {
				expectedAlreadyDone++
				markerPath := l1.CompletionMarkerObjectPath(hubID, projID, agentID, runID, "claude-1", segsPerRun)
				zero := int64(0)
				if _, err := loc.Upload(context.Background(), markerPath, bytes.NewReader([]byte(`{"schema_version":1}`)), storage.UploadOptions{
					ContentType:       "application/json",
					IfGenerationMatch: &zero,
				}); err != nil {
					t.Fatalf("upload marker %s: %v", markerPath, err)
				}
			} else {
				expectedConverted++
			}
		}
	}

	tracker := &pagedTrackingStorage{Storage: loc}
	var peakRetainedNames int
	opts := Options{
		Storage:      tracker,
		HubID:        hubID,
		BaseURI:      "file://" + rootDir + "/" + hubID,
		Settle:       time.Hour,
		SettleSet:    true,
		Now:          func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:     &fakeClaudeExecutor{},
		InProcess:    true,
		ListPageSize: listPageSize,
		onDiscoveryAccumulatorPeak: func(n int) {
			if n > peakRetainedNames {
				peakRetainedNames = n
			}
		},
	}

	sum, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sum.DiscoveredRuns != expectedTotalRuns {
		t.Fatalf("DiscoveredRuns = %d, want %d", sum.DiscoveredRuns, expectedTotalRuns)
	}
	if sum.ConvertedRuns != expectedConverted {
		t.Fatalf("ConvertedRuns = %d, want %d", sum.ConvertedRuns, expectedConverted)
	}
	if sum.SkippedRuns != expectedAlreadyDone {
		t.Fatalf("SkippedRuns = %d, want %d", sum.SkippedRuns, expectedAlreadyDone)
	}
	if sum.SkipCounts[RunStatusSkippedAlreadyDone] != expectedAlreadyDone {
		t.Fatalf("SkipCounts[%q] = %d, want %d", RunStatusSkippedAlreadyDone, sum.SkipCounts[RunStatusSkippedAlreadyDone], expectedAlreadyDone)
	}
	// Per contract-v3 §G, routine skips must not add per-run entries to Runs.
	if len(sum.Runs) != expectedConverted {
		t.Fatalf("len(sum.Runs) = %d, want %d (already-converted skips must not retain RunOutcome entries)", len(sum.Runs), expectedConverted)
	}

	// 1. Peak retained names in the streaming accumulator must be bounded by a
	// single run (segsPerRun segments + segsPerRun manifests = 6), never the
	// hub total (288) or even a single project's total (24).
	maxSingleRunNames := segsPerRun * 2
	if peakRetainedNames == 0 || peakRetainedNames > maxSingleRunNames {
		t.Fatalf("peakRetainedNames = %d, want in [1, %d] (hub total = %d)",
			peakRetainedNames, maxSingleRunNames, expectedTotalRuns*segsPerRun*2)
	}

	// 2. Zero per-run HEAD (Exists/GetObject) calls (contract-v3 §F).
	if tracker.existsCalls != 0 || tracker.getObjCalls != 0 {
		t.Errorf("expected 0 Exists/GetObject calls, got exists=%d getObject=%d",
			tracker.existsCalls, tracker.getObjCalls)
	}

	// 3. Verify pagination and per-project scoping of List calls.
	rawRoot := l1.RawPrefix(hubID, "")
	atifRoot := l1.ATIFPrefix(hubID, "")
	var projectPages, rawProjectCalls, atifProjectCalls int
	for _, c := range tracker.listCalls {
		if c.MaxResults != listPageSize {
			t.Errorf("List(%q) MaxResults = %d, want %d", c.Prefix, c.MaxResults, listPageSize)
		}
		if c.ObjectsReturned > listPageSize {
			t.Errorf("List(%q) returned %d objects (> pageSize %d)", c.Prefix, c.ObjectsReturned, listPageSize)
		}
		if c.PrefixesReturned > listPageSize {
			t.Errorf("List(%q) returned %d prefixes (> pageSize %d)", c.Prefix, c.PrefixesReturned, listPageSize)
		}
		switch {
		case c.Prefix == rawRoot:
			if c.Delimiter != "/" {
				t.Errorf("hub-wide raw listing must use Delimiter=/, got %q", c.Delimiter)
			}
			projectPages++
		case strings.HasPrefix(c.Prefix, rawRoot+"project="):
			rawProjectCalls++
		case c.Prefix == atifRoot:
			t.Errorf("unexpected hub-wide ATIF listing %q; markers must be listed per project", c.Prefix)
		case strings.HasPrefix(c.Prefix, atifRoot+"project="):
			atifProjectCalls++
		default:
			t.Errorf("unexpected List prefix %q", c.Prefix)
		}
	}
	// 12 projects with pageSize=5 must take at least 3 pages.
	if projectPages < 3 {
		t.Errorf("project discovery pages = %d, want >= 3 for %d projects at pageSize %d",
			projectPages, numProjects, listPageSize)
	}
	if rawProjectCalls < numProjects {
		t.Errorf("raw project list calls = %d, want >= %d", rawProjectCalls, numProjects)
	}
	if atifProjectCalls < numProjects {
		t.Errorf("atif project list calls = %d, want >= %d", atifProjectCalls, numProjects)
	}

	// 4. Manifests must ONLY be downloaded for runs that actually converted,
	// never for the already-converted runs (contract-v3 §E).
	manifestDownloads := 0
	for _, k := range tracker.downloadKeys {
		if strings.HasSuffix(k, manifestSuffix) {
			manifestDownloads++
		}
	}
	wantManifestDownloads := expectedConverted * segsPerRun
	if manifestDownloads != wantManifestDownloads {
		t.Errorf("manifest downloads = %d, want %d (already-converted runs must not read manifests)",
			manifestDownloads, wantManifestDownloads)
	}
}

// TestRun_RejectsConverterASAboveSingleRunAS verifies that setting converter
// RLIMIT_AS above the single-run child RLIMIT_AS returns an explicit error
// instead of silently clamping inside the grandchild.
func TestRun_RejectsConverterASAboveSingleRunAS(t *testing.T) {
	t.Run("converter AS above explicit single-run AS fails", func(t *testing.T) {
		_, err := Run(context.Background(), Options{
			HubID: "hub-1",
			Limits: trajectory.NormalizeLimits{
				MaxAddressSpaceMiB: 8192,
			},
			SingleRunLimits: trajectory.NormalizeLimits{
				MaxAddressSpaceMiB: 6144,
			},
		})
		if err == nil || !strings.Contains(err.Error(), "--max-address-space-mib") || !strings.Contains(err.Error(), "--single-run-max-address-space-mib") {
			t.Fatalf("err = %v, want explicit --max-address-space-mib vs --single-run-max-address-space-mib error", err)
		}
	})

	t.Run("default converter AS above lowered single-run AS fails", func(t *testing.T) {
		_, err := Run(context.Background(), Options{
			HubID: "hub-1",
			SingleRunLimits: trajectory.NormalizeLimits{
				MaxAddressSpaceMiB: 2048,
			},
		})
		if err == nil || !strings.Contains(err.Error(), "--max-address-space-mib") {
			t.Fatalf("err = %v, want explicit error when default converter AS exceeds single-run AS", err)
		}
	})

	t.Run("converter AS above default single-run AS (zero) fails", func(t *testing.T) {
		_, err := Run(context.Background(), Options{
			HubID: "hub-1",
			Limits: trajectory.NormalizeLimits{
				MaxAddressSpaceMiB: 8192,
			},
		})
		if err == nil || !strings.Contains(err.Error(), "--max-address-space-mib") || !strings.Contains(err.Error(), "--single-run-max-address-space-mib") {
			t.Fatalf("err = %v, want explicit error when converter AS exceeds default single-run AS", err)
		}
	})

	t.Run("negative address space limits fail", func(t *testing.T) {
		if _, err := Run(context.Background(), Options{
			HubID:  "hub-1",
			Limits: trajectory.NormalizeLimits{MaxAddressSpaceMiB: -1},
		}); err == nil {
			t.Fatal("expected error for negative --max-address-space-mib")
		}
		if _, err := Run(context.Background(), Options{
			HubID:           "hub-1",
			SingleRunLimits: trajectory.NormalizeLimits{MaxAddressSpaceMiB: -1},
		}); err == nil {
			t.Fatal("expected error for negative --single-run-max-address-space-mib")
		}
	})
}

// TestDiscoverAndRun_LocalLexicalOrderAndSiblingPrefixes verifies paginated
// discovery on LocalStorage at page sizes 1..N when path components are
// prefixes of siblings followed by bytes < '/' ('-workspace'/'-workspace-sub',
// '<sess>/subagents/...'/'<sess>.jsonl', and sibling IDs p/p-2/p.3 at project,
// agent, and run levels). Asserts exact inventory_seq, no duplicate run keys,
// and the full run set.
func TestDiscoverAndRun_LocalLexicalOrderAndSiblingPrefixes(t *testing.T) {
	const hubID = "hub-lexical"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	tCommit := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	// 1. Single run with 3 tricky Claude relPaths (3 segments each => seq=9).
	trickyRelPaths := []string{
		"-workspace/s1.jsonl",
		"-workspace/s1/subagents/agent-a.jsonl",
		"-workspace-sub/s2.jsonl",
	}
	projects := []string{"p", "p-2", "p.3"}
	agents := []string{"dev", "dev-2", "dev.x"}
	runs := []string{"r", "r-2", "r.3"}

	wantSeqByKey := make(map[RunKey]int)
	for _, proj := range projects {
		for _, ag := range agents {
			for _, runID := range runs {
				key := RunKey{ProjectID: proj, AgentID: ag, RunID: runID}
				if proj == "p" && ag == "dev" && runID == "r" {
					for _, rel := range trickyRelPaths {
						var byteStart int64
						for s := 0; s < 3; s++ {
							chunk := []byte(fmt.Sprintf("{\"line\":%d}\n", s))
							writeRawSegment(t, loc, testSegmentSpec{
								hubID: hubID, projectID: proj, agentID: ag, runID: runID,
								harness: "claude", relPath: rel, generation: 0, byteStart: byteStart,
								raw: chunk, committedAt: tCommit.Add(time.Duration(s) * time.Minute), v2: true,
							})
							byteStart += int64(len(chunk))
						}
					}
					wantSeqByKey[key] = 9
				} else {
					writeRawSegment(t, loc, testSegmentSpec{
						hubID: hubID, projectID: proj, agentID: ag, runID: runID,
						harness: "claude", relPath: "-workspace/s1.jsonl", generation: 0, byteStart: 0,
						raw: []byte("{\"line\":0}\n"), committedAt: tCommit, v2: true,
					})
					wantSeqByKey[key] = 1
				}
			}
		}
	}

	for _, pageSize := range []int{1, 2, 3, 4, 5, 7, 10, 50} {
		sum, err := Run(context.Background(), Options{
			Storage:      loc,
			HubID:        hubID,
			BaseURI:      "file://" + rootDir + "/" + hubID,
			Settle:       time.Hour,
			SettleSet:    true,
			Now:          func() time.Time { return tCommit.Add(4 * time.Hour) },
			DryRun:       true,
			InProcess:    true,
			ListPageSize: pageSize,
		})
		if err != nil {
			t.Fatalf("pageSize=%d Run: %v", pageSize, err)
		}
		if sum.DiscoveredRuns != len(wantSeqByKey) {
			t.Fatalf("pageSize=%d DiscoveredRuns = %d, want %d", pageSize, sum.DiscoveredRuns, len(wantSeqByKey))
		}
		seen := make(map[RunKey]int, len(sum.Runs))
		for _, r := range sum.Runs {
			k := RunKey{ProjectID: r.ProjectID, AgentID: r.AgentID, RunID: r.RunID}
			if _, dup := seen[k]; dup {
				t.Fatalf("pageSize=%d duplicate run key %+v", pageSize, k)
			}
			seen[k] = r.InventorySeq
			if wantSeq, ok := wantSeqByKey[k]; !ok {
				t.Fatalf("pageSize=%d unexpected run key %+v", pageSize, k)
			} else if r.InventorySeq != wantSeq {
				t.Fatalf("pageSize=%d run %+v InventorySeq = %d, want %d", pageSize, k, r.InventorySeq, wantSeq)
			}
		}
		if len(seen) != len(wantSeqByKey) {
			t.Fatalf("pageSize=%d discovered %d unique runs, want %d", pageSize, len(seen), len(wantSeqByKey))
		}
	}
}

// TestRun_SummarySkipsBoundedByRoutineSkipCounts verifies contract-v3 §G:
// retained Summary.Runs entries do not grow with the number of already-done
// runs; routine skips are reported only in SkipCounts.
func TestRun_SummarySkipsBoundedByRoutineSkipCounts(t *testing.T) {
	const (
		hubID       = "hub-skip-bound"
		alreadyDone = 40
		eligible    = 2
	)
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	zero := int64(0)

	for i := 0; i < alreadyDone+eligible; i++ {
		runID := fmt.Sprintf("run-%03d", i)
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "proj-1", agentID: "agent-1", runID: runID,
			harness: "claude", relPath: ".claude/projects/w/sess.jsonl", generation: 0, byteStart: 0,
			raw: []byte("{\"line\":0}\n"), committedAt: tCommit, v2: true,
		})
		if i < alreadyDone {
			mp := l1.CompletionMarkerObjectPath(hubID, "proj-1", "agent-1", runID, "claude-1", 1)
			if _, err := loc.Upload(context.Background(), mp, bytes.NewReader([]byte(`{"schema_version":1}`)), storage.UploadOptions{
				ContentType:       "application/json",
				IfGenerationMatch: &zero,
			}); err != nil {
				t.Fatalf("upload marker %s: %v", mp, err)
			}
		}
	}

	sum, err := Run(context.Background(), Options{
		Storage:   loc,
		HubID:     hubID,
		BaseURI:   "file://" + rootDir + "/" + hubID,
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  &fakeClaudeExecutor{},
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sum.ConvertedRuns != eligible || sum.SkippedRuns != alreadyDone {
		t.Fatalf("summary counts = converted:%d skipped:%d, want %d/%d", sum.ConvertedRuns, sum.SkippedRuns, eligible, alreadyDone)
	}
	if sum.SkipCounts[RunStatusSkippedAlreadyDone] != alreadyDone {
		t.Fatalf("SkipCounts[%q] = %d, want %d", RunStatusSkippedAlreadyDone, sum.SkipCounts[RunStatusSkippedAlreadyDone], alreadyDone)
	}
	if len(sum.Runs) != eligible {
		t.Fatalf("len(sum.Runs) = %d, want %d (already-done runs must not be retained in Summary.Runs)", len(sum.Runs), eligible)
	}
}

type faultInjectingListStorage struct {
	storage.Storage
	failPrefix string
	failErr    error
}

func (f *faultInjectingListStorage) List(ctx context.Context, opts storage.ListOptions) (*storage.ListResult, error) {
	if f.failPrefix != "" && strings.HasPrefix(opts.Prefix, f.failPrefix) {
		return nil, f.failErr
	}
	return f.Storage.List(ctx, opts)
}

// TestRun_TransientProjectListErrorContinuesAndExitsOne verifies contract-v3 §G:
// a transient listing error in one project is recorded in Summary.ProjectErrors
// while remaining projects still convert and ExitCode() returns 1; a storage
// auth error aborts immediately.
func TestRun_TransientProjectListErrorContinuesAndExitsOne(t *testing.T) {
	const hubID = "hub-proj-err"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for _, proj := range []string{"proj-a", "proj-b", "proj-c"} {
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: proj, agentID: "agent-1", runID: "run-1",
			harness: "claude", relPath: ".claude/projects/w/sess.jsonl", generation: 0, byteStart: 0,
			raw: []byte("{\"line\":0}\n"), committedAt: tCommit, v2: true,
		})
	}

	// 1. Transient error on proj-b raw listing: proj-a and proj-c convert; exit code 1.
	transientStore := &faultInjectingListStorage{
		Storage:    loc,
		failPrefix: l1.RawPrefix(hubID, "proj-b"),
		failErr:    fmt.Errorf("transient 503 backend error"),
	}
	sum, err := Run(context.Background(), Options{
		Storage:   transientStore,
		HubID:     hubID,
		BaseURI:   "file://" + rootDir + "/" + hubID,
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  &fakeClaudeExecutor{},
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("transient project list error must not abort Run, got err=%v", err)
	}
	if sum.ConvertedRuns != 2 {
		t.Fatalf("ConvertedRuns = %d, want 2 (proj-a and proj-c)", sum.ConvertedRuns)
	}
	if len(sum.ProjectErrors) != 1 || sum.ProjectErrors[0].ProjectID != "proj-b" {
		t.Fatalf("ProjectErrors = %+v, want 1 error for proj-b", sum.ProjectErrors)
	}
	if sum.ExitCode() != ExitCodeFatal {
		t.Fatalf("ExitCode() = %d, want %d", sum.ExitCode(), ExitCodeFatal)
	}

	// 2. Auth error on proj-b aborts immediately (proj-c is never processed).
	authStore := &faultInjectingListStorage{
		Storage:    loc,
		failPrefix: l1.RawPrefix(hubID, "proj-b"),
		failErr:    storage.ErrAccessDenied,
	}
	authSum, err := Run(context.Background(), Options{
		Storage:   authStore,
		HubID:     hubID,
		BaseURI:   "file://" + rootDir + "/" + hubID,
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  &fakeClaudeExecutor{},
		InProcess: true,
		Reconvert: true,
	})
	if err == nil || !IsStorageAuthError(err) {
		t.Fatalf("expected immediate storage auth error, got err=%v", err)
	}
	for _, r := range authSum.Runs {
		if r.ProjectID == "proj-c" {
			t.Fatalf("auth error on proj-b must abort before proj-c, got %+v", r)
		}
	}
}

type midListFailStorage struct {
	storage.Storage
	failPrefix string
	calls      int
}

func (f *midListFailStorage) List(ctx context.Context, opts storage.ListOptions) (*storage.ListResult, error) {
	if opts.Prefix == f.failPrefix && opts.StartOffset != "" {
		f.calls++
		return nil, fmt.Errorf("transient 503 on page 2")
	}
	return f.Storage.List(ctx, opts)
}

// TestRun_MidListingErrorDoesNotFlushPartialRun verifies that when a project's
// raw listing fails transiently on a subsequent page (StartOffset != ""), the
// run straddling the page boundary is NOT flushed or converted with a truncated
// inventory_seq, the error is recorded in Summary.ProjectErrors, remaining
// projects still convert, and ExitCode() returns 1.
func TestRun_MidListingErrorDoesNotFlushPartialRun(t *testing.T) {
	const hubID = "hub-mid-list"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	var byteStart int64
	for s := 0; s < 4; s++ {
		chunk := []byte(fmt.Sprintf("{\"line\":%d}\n", s))
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "pa", agentID: "a", runID: "r1",
			harness: "claude", relPath: ".claude/projects/w/s.jsonl",
			generation: 0, byteStart: byteStart, raw: chunk, committedAt: tCommit, v2: true,
		})
		byteStart += int64(len(chunk))
	}
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "pb", agentID: "a", runID: "r1",
		harness: "claude", relPath: ".claude/projects/w/s.jsonl",
		generation: 0, byteStart: 0, raw: []byte("{\"line\":0}\n"), committedAt: tCommit, v2: true,
	})

	st := &midListFailStorage{Storage: loc, failPrefix: l1.RawPrefix(hubID, "pa")}
	sum, err := Run(context.Background(), Options{
		Storage:      st,
		HubID:        hubID,
		BaseURI:      "file://" + rootDir + "/" + hubID,
		Settle:       time.Hour,
		SettleSet:    true,
		Now:          func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:     &fakeClaudeExecutor{},
		InProcess:    true,
		ListPageSize: 3,
	})
	if err != nil {
		t.Fatalf("mid-listing transient error must not abort Run, got err=%v", err)
	}
	if st.calls == 0 {
		t.Fatal("mid-listing fault was not reached")
	}
	for _, r := range sum.Runs {
		if r.ProjectID == "pa" {
			t.Fatalf("partial run from failed listing must not be converted: %+v", r)
		}
	}
	if len(sum.ProjectErrors) != 1 || sum.ProjectErrors[0].ProjectID != "pa" {
		t.Fatalf("ProjectErrors = %+v, want 1 error for pa", sum.ProjectErrors)
	}
	if sum.ConvertedRuns != 1 || sum.ExitCode() != ExitCodeFatal {
		t.Fatalf("unexpected summary: %+v (exit=%d)", sum, sum.ExitCode())
	}
	// Verify no completion or failed marker was written for pa/a/r1.
	atifRes, err := loc.List(context.Background(), storage.ListOptions{Prefix: l1.ATIFPrefix(hubID, "pa")})
	if err != nil {
		t.Fatalf("list pa atif: %v", err)
	}
	if len(atifRes.Objects) != 0 {
		t.Fatalf("expected 0 ATIF objects for aborted partial run pa, got %+v", atifRes.Objects)
	}
}

// TestRun_ATIFListingTransientErrorContinuesAndExitsOne verifies that a
// transient error listing one project's ATIF marker prefix is recorded in
// Summary.ProjectErrors while remaining projects still convert and ExitCode()
// returns 1.
func TestRun_ATIFListingTransientErrorContinuesAndExitsOne(t *testing.T) {
	const hubID = "hub-atif-err"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for _, p := range []string{"pa", "pb"} {
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: p, agentID: "a", runID: "r1",
			harness: "claude", relPath: ".claude/projects/w/s.jsonl",
			generation: 0, byteStart: 0, raw: []byte("{\"line\":0}\n"), committedAt: tCommit, v2: true,
		})
	}
	st := &faultInjectingListStorage{
		Storage:    loc,
		failPrefix: l1.ATIFPrefix(hubID, "pa"),
		failErr:    fmt.Errorf("transient 503 on ATIF list"),
	}
	sum, err := Run(context.Background(), Options{
		Storage:   st,
		HubID:     hubID,
		BaseURI:   "file://" + rootDir + "/" + hubID,
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  &fakeClaudeExecutor{},
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("transient ATIF list error must not abort Run, got err=%v", err)
	}
	if len(sum.ProjectErrors) != 1 || sum.ProjectErrors[0].ProjectID != "pa" {
		t.Fatalf("ProjectErrors = %+v, want 1 error for pa", sum.ProjectErrors)
	}
	if sum.ConvertedRuns != 1 || sum.ExitCode() != ExitCodeFatal {
		t.Fatalf("unexpected summary: %+v (exit=%d)", sum, sum.ExitCode())
	}
}

// TestRun_MaxRunsFollowsLexicalFullPathOrder verifies that --max-runs selects
// eligible runs in storage lexical full-path order (GCS order) and that
// DiscoverRunCandidates returns the exact same order as Run.
func TestRun_MaxRunsFollowsLexicalFullPathOrder(t *testing.T) {
	const hubID = "hub-order"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for _, p := range []string{"p", "p-2", "p.3"} {
		for _, r := range []string{"r", "r-2"} {
			writeRawSegment(t, loc, testSegmentSpec{
				hubID: hubID, projectID: p, agentID: "a", runID: r,
				harness: "claude", relPath: ".claude/projects/w/s.jsonl",
				generation: 0, byteStart: 0, raw: []byte("{\"line\":0}\n"), committedAt: tCommit, v2: true,
			})
		}
	}
	sum, err := Run(context.Background(), Options{
		Storage:      loc,
		HubID:        hubID,
		BaseURI:      "file://" + rootDir + "/" + hubID,
		Settle:       time.Hour,
		SettleSet:    true,
		Now:          func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:     &fakeClaudeExecutor{},
		InProcess:    true,
		MaxRuns:      1,
		DryRun:       true,
		ListPageSize: 1,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(sum.Runs) != 6 || sum.Runs[0].ProjectID != "p-2" || sum.Runs[0].RunID != "r-2" || sum.Runs[0].Status != RunStatusDryRun {
		t.Fatalf("first processed = %+v, want p-2/r-2 dry_run", sum.Runs)
	}
	cands, err := DiscoverRunCandidates(context.Background(), loc, hubID, "")
	if err != nil {
		t.Fatalf("DiscoverRunCandidates: %v", err)
	}
	if len(cands) != len(sum.Runs) {
		t.Fatalf("DiscoverRunCandidates len = %d, want %d", len(cands), len(sum.Runs))
	}
	for i, c := range cands {
		if c.Key.ProjectID != sum.Runs[i].ProjectID || c.Key.RunID != sum.Runs[i].RunID {
			t.Fatalf("order mismatch at %d: DiscoverRunCandidates=%+v Run=%s/%s", i, c.Key, sum.Runs[i].ProjectID, sum.Runs[i].RunID)
		}
	}
}
