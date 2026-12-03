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
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
	"google.golang.org/api/googleapi"
)

// TestConvertJob_OversizedATIFDegradesSessionKeepsTierA verifies that a session
// exceeding the ATIF accumulation cap degrades ONLY that session to an
// index-only entry (atif_object: null, normalize_status: parse_failed, reason)
// while keeping all Tier A usage_records, run_inventory, and other normal
// sessions' ATIF objects intact.
func TestConvertJob_OversizedATIFDegradesSessionKeepsTierA(t *testing.T) {
	const hubID = "hub-atif-cap"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	bigRel := ".claude/projects/-workspace/big.jsonl"
	smallRel := ".claude/projects/-workspace/small.jsonl"
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-oversized-atif",
		harness: "claude", relPath: bigRel, generation: 0, byteStart: 0,
		raw: []byte("{}\n"), committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-oversized-atif",
		harness: "claude", relPath: smallRel, generation: 0, byteStart: 0,
		raw: []byte("{}\n"), committedAt: tCommit.Add(time.Minute), v2: true,
	})

	bigPayload := strings.Repeat("z", 4096)
	exec := &funcExecutor{
		fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
			emit := func(s string) error {
				return req.OnStdoutLine([]byte(s))
			}
			// Big session: 10 steps x ~4 KiB = ~40 KiB (exceeds 16 KiB test cap),
			// plus 5 usage records (including ones emitted AFTER the cap breach!).
			for i := 1; i <= 10; i++ {
				if err := emit(fmt.Sprintf(
					`{"type":"atif_step","session_id":"sess-big","step":{"step_id":%d,"source":"user","message":%q}}`,
					i, bigPayload,
				)); err != nil {
					return nil, err
				}
				if i <= 5 {
					if err := emit(fmt.Sprintf(
						`{"type":"usage_record","session_id":"sess-big","native_request_id_raw":"big_req_%d","dedupe_key":"claude:big:%d","event_ts":"2026-11-26T09:59:0%dZ","model":"claude-sonnet-4-6","status":"ok","calls":1,"input":100,"output":25,"token_status":"reported"}`,
						i, i, i,
					)); err != nil {
						return nil, err
					}
				}
			}
			if err := emit(fmt.Sprintf(
				`{"type":"session_meta","session_id":"sess-big","native_relative_path":%q,"agent":{"name":"claude","version":"2.1.0"},"is_subagent":false}`,
				bigRel,
			)); err != nil {
				return nil, err
			}

			// Small normal session: 2 steps + 2 usage records.
			if err := emit(`{"type":"atif_step","session_id":"sess-small","step":{"step_id":1,"source":"user","message":"hello"}}`); err != nil {
				return nil, err
			}
			if err := emit(`{"type":"atif_step","session_id":"sess-small","step":{"step_id":2,"source":"agent","message":"world"}}`); err != nil {
				return nil, err
			}
			for i := 1; i <= 2; i++ {
				if err := emit(fmt.Sprintf(
					`{"type":"usage_record","session_id":"sess-small","native_request_id_raw":"small_req_%d","dedupe_key":"claude:small:%d","event_ts":"2026-11-26T09:59:1%dZ","model":"claude-sonnet-4-6","status":"ok","calls":1,"input":50,"output":10,"token_status":"reported"}`,
					i, i, i,
				)); err != nil {
					return nil, err
				}
			}
			if err := emit(fmt.Sprintf(
				`{"type":"session_meta","session_id":"sess-small","native_relative_path":%q,"agent":{"name":"claude","version":"2.1.0"},"is_subagent":false}`,
				smallRel,
			)); err != nil {
				return nil, err
			}
			if err := emit(fmt.Sprintf(`{"type":"parsed_offsets","offsets":{%q:3,%q:3}}`, bigRel, smallRel)); err != nil {
				return nil, err
			}
			if err := emit(`{"type":"state","state":{}}`); err != nil {
				return nil, err
			}
			return &trajectory.NormalizeExecResult{ExitCode: 0}, nil
		},
	}

	sum, err := Run(context.Background(), Options{
		Storage:                  loc,
		HubID:                    hubID,
		Settle:                   time.Hour,
		SettleSet:                true,
		Now:                      func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:                 exec,
		ConverterCommand:         func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
		MaxATIFAccumulationBytes: 16 << 10, // 16 KiB test cap
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ExitCode() != ExitCodeOK {
		t.Fatalf("expected run to convert cleanly, got %+v", sum)
	}
	r := sum.Runs[0]
	if r.UsageRecordCount != 7 {
		t.Fatalf("UsageRecordCount = %d, want 7 (all Tier A rows from both sessions)", r.UsageRecordCount)
	}

	var marker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, r.MarkerPath), &marker); err != nil {
		t.Fatalf("unmarshal marker: %v", err)
	}
	byID := make(map[string]l1.SessionIndexEntry, len(marker.Sessions))
	for _, s := range marker.Sessions {
		byID[s.SessionID] = s
	}

	bigSess := byID["sess-big"]
	if bigSess.ATIFObject != nil || bigSess.StepCount != 0 || bigSess.NormalizeStatus != telemetrycontract.NormalizeStatusParseFailed {
		t.Fatalf("big session expected degraded index-only entry, got %+v", bigSess)
	}
	if !strings.Contains(bigSess.FirstError, "ATIF exceeds") {
		t.Errorf("big session FirstError = %q, want cap reason", bigSess.FirstError)
	}
	bigATIFPath := l1.ATIFObjectPath(
		hubID, "p1", "a1", "run-oversized-atif", l1.SessionKey(bigRel),
		"claude-1", 2, telemetrycontract.ATIFFileFormatJSON, telemetrycontract.TrajectoryContentEncodingGzip,
	)
	if exists, err := loc.Exists(context.Background(), bigATIFPath); err != nil || exists {
		t.Errorf("degraded oversized session must not write ATIF object %s (exists=%v err=%v)", bigATIFPath, exists, err)
	}

	smallSess := byID["sess-small"]
	if smallSess.ATIFObject == nil || smallSess.StepCount != 2 || smallSess.NormalizeStatus != telemetrycontract.NormalizeStatusOK {
		t.Fatalf("small session expected intact ATIF, got %+v", smallSess)
	}
	if err := v1_8.ValidateTrajectoryJSON(gunzipBytes(t, readAllObject(t, loc, *smallSess.ATIFObject))); err != nil {
		t.Fatalf("small session ATIF failed schema validation: %v", err)
	}

	// Verify Tier A run_inventory has all 7 usage records.
	invPath := l1.RunInventoryObjectPath(hubID, "2026-11-26", "p1", "a1", "run-oversized-atif", "claude-1", 2)
	var inv telemetrycontract.RunInventory
	if err := json.Unmarshal(readAllObject(t, loc, invPath), &inv); err != nil {
		t.Fatalf("unmarshal run_inventory: %v", err)
	}
	if len(inv.Chunks) != 1 || inv.Chunks[0].ExpectedRowCount != 7 {
		t.Fatalf("unexpected run_inventory: %+v", inv)
	}
}

// TestConvertJob_BoundedParentMemoryStreamedChunks streams 200,000 usage
// records (4 chunks of 50k rows) followed by a second run, asserting that
// parent live heap stays bounded (does not scale linearly with full records),
// all chunks and run_inventory are streamed accurately, and the following run
// converts cleanly.
func TestConvertJob_BoundedParentMemoryStreamedChunks(t *testing.T) {
	const (
		hubID      = "hub-bounded-mem"
		numRecords = 200_000
	)
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/dense.jsonl"
	for _, runID := range []string{"run-0-dense", "run-1-after"} {
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "p1", agentID: "a1", runID: runID,
			harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
			raw: []byte("{}\n"), committedAt: tCommit, v2: true,
		})
	}

	exec := &funcExecutor{
		fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
			var in converterRequest
			if err := json.Unmarshal(req.Input, &in); err != nil {
				return nil, err
			}
			count := numRecords
			if in.Run.RunID == "run-1-after" {
				count = 5
			}
			for i := 0; i < count; i++ {
				line := fmt.Sprintf(
					`{"type":"usage_record","session_id":"s1","native_request_id_raw":"r_%d","dedupe_key":"claude:m_%d:r_%d","event_ts":"2026-11-26T09:59:00Z","model":"claude-sonnet-4-6","status":"ok","calls":1,"input":10,"output":5,"token_status":"reported"}`,
					i, i, i,
				)
				if err := req.OnStdoutLine([]byte(line)); err != nil {
					return nil, err
				}
			}
			if err := req.OnStdoutLine([]byte(`{"type":"atif_step","session_id":"s1","step":{"step_id":1,"source":"user","message":"ok"}}`)); err != nil {
				return nil, err
			}
			if err := req.OnStdoutLine([]byte(fmt.Sprintf(`{"type":"session_meta","session_id":"s1","native_relative_path":%q,"agent":{"name":"claude","version":"2.1.0"},"is_subagent":false}`, relPath))); err != nil {
				return nil, err
			}
			if err := req.OnStdoutLine([]byte(fmt.Sprintf(`{"type":"parsed_offsets","offsets":{%q:3}}`, relPath))); err != nil {
				return nil, err
			}
			if err := req.OnStdoutLine([]byte(`{"type":"state","state":{}}`)); err != nil {
				return nil, err
			}
			return &trajectory.NormalizeExecResult{ExitCode: 0}, nil
		},
	}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	stopSample := make(chan struct{})
	peakDone := make(chan uint64, 1)
	go func() {
		var maxHeap uint64
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > maxHeap {
				maxHeap = ms.HeapAlloc
			}
			select {
			case <-stopSample:
				peakDone <- maxHeap
				return
			case <-ticker.C:
			}
		}
	}()

	sum, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         exec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	close(stopSample)
	peakHeap := <-peakDone
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if sum.ConvertedRuns != 2 || sum.ExitCode() != ExitCodeOK {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if sum.Runs[0].UsageRecordCount != numRecords || sum.Runs[1].UsageRecordCount != 5 {
		t.Fatalf("unexpected usage counts: run0=%d run1=%d", sum.Runs[0].UsageRecordCount, sum.Runs[1].UsageRecordCount)
	}

	peakDeltaMiB := float64(0)
	if peakHeap > before.HeapAlloc {
		peakDeltaMiB = float64(peakHeap-before.HeapAlloc) / (1 << 20)
	}
	t.Logf("%d usage records streamed: peak HeapAlloc delta=%.1f MiB", numRecords, peakDeltaMiB)
	if peakDeltaMiB > 128 {
		t.Errorf("peak HeapAlloc delta = %.1f MiB, want <= 128 MiB", peakDeltaMiB)
	}

	// Verify run_inventory has 4 chunks of 50,000 rows each.
	invPath := l1.RunInventoryObjectPath(hubID, "2026-11-26", "p1", "a1", "run-0-dense", "claude-1", 1)
	var inv telemetrycontract.RunInventory
	if err := json.Unmarshal(readAllObject(t, loc, invPath), &inv); err != nil {
		t.Fatalf("unmarshal run_inventory: %v", err)
	}
	if len(inv.Chunks) != 4 {
		t.Fatalf("chunk count = %d, want 4", len(inv.Chunks))
	}
	for i, c := range inv.Chunks {
		if c.ExpectedRowCount != DefaultMaxUsageRecordsPerChunk {
			t.Errorf("chunk %d ExpectedRowCount = %d, want %d", i, c.ExpectedRowCount, DefaultMaxUsageRecordsPerChunk)
		}
	}
}

// TestConvertJob_PoisonPersistenceAndTransientRetry verifies:
//   - Deterministic failure writes a create-if-absent, deterministic failed marker.
//   - Second invocation skips it from listing alone (0 downloads, 0 converter calls).
//   - --reconvert ignores the failed marker and verifies existing marker bytes (0 writes).
//   - Appending a new segment (higher seq) makes the run eligible again.
//   - Transient errors (storage 503) do NOT write a failed marker, so the next invocation retries.
func TestConvertJob_PoisonPersistenceAndTransientRetry(t *testing.T) {
	const hubID = "hub-poison"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	goodRaw := []byte(`{"kind":"user","text":"hello"}` + "\n" + `{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-11-26T09:59:00Z","input":10,"output":5,"cache_read":0,"text":"ok"}` + "\n")

	// 1. Deterministically failing run (converter crash).
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-crash",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: goodRaw, committedAt: tCommit, v2: true,
	})
	// 2. Run that will hit a transient 503 on pass 1, then succeed on pass 2.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a2", runID: "run-transient",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: goodRaw, committedAt: tCommit, v2: true,
	})

	flaky := &transientFailStorage{
		Storage:        loc,
		failSubstrOnce: "run=run-transient",
		failErr:        &googleapi.Error{Code: http.StatusServiceUnavailable, Message: "backend 503"},
	}
	recStore := &recordingStorage{Storage: flaky}
	exec := &fakeClaudeExecutor{failOnRunID: "run-crash"}

	opts := Options{
		Storage:          recStore,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         exec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
		ConverterVersion: "test-poison",
	}

	// Pass 1: run-crash is attempt-counted (converter_exit) -> writes attempt n1,
	// not yet failed.p*; run-transient fails transiently with 503 -> writes NO marker.
	sum1, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Pass 1 fatal err: %v", err)
	}
	if sum1.ParseFailedRuns != 2 {
		t.Fatalf("Pass 1 ParseFailedRuns = %d, want 2 (%+v)", sum1.ParseFailedRuns, sum1.Runs)
	}

	attempt1Path := l1.AttemptMarkerObjectPath(hubID, "p1", "a1", "run-crash", "claude-1", 1, 1)
	if exists, err := loc.Exists(context.Background(), attempt1Path); err != nil || !exists {
		t.Fatalf("expected attempt 1 marker at %s (exists=%v err=%v)", attempt1Path, exists, err)
	}
	crashFailedPath := l1.FailedMarkerObjectPath(hubID, "p1", "a1", "run-crash", "claude-1", 1)
	if exists, err := loc.Exists(context.Background(), crashFailedPath); err != nil || exists {
		t.Fatalf("failed marker must not exist after attempt 1 (%s)", crashFailedPath)
	}

	transientFailedPath := l1.FailedMarkerObjectPath(hubID, "p1", "a2", "run-transient", "claude-1", 1)
	if exists, err := loc.Exists(context.Background(), transientFailedPath); err != nil || exists {
		t.Fatalf("transient 503 must NOT write failed marker %s (exists=%v err=%v)", transientFailedPath, exists, err)
	}

	// Pass 2: run-transient retries and converts cleanly; run-crash records attempt n2.
	sum2, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Pass 2 fatal err: %v", err)
	}
	if sum2.ConvertedRuns != 1 || sum2.ParseFailedRuns != 1 {
		t.Fatalf("Pass 2 unexpected summary: %+v", sum2)
	}

	// Pass 3: run-crash records attempt n3 and escalates to failed.p*.json.
	sum3, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Pass 3 fatal err: %v", err)
	}
	if sum3.ParseFailedRuns != 1 || sum3.SkippedRuns != 1 {
		t.Fatalf("Pass 3 unexpected summary: %+v", sum3)
	}
	if exists, err := loc.Exists(context.Background(), crashFailedPath); err != nil || !exists {
		t.Fatalf("expected failed marker at %s after 3 attempts (exists=%v err=%v)", crashFailedPath, exists, err)
	}
	var fm l1.FailedMarker
	if err := json.Unmarshal(readAllObject(t, loc, crashFailedPath), &fm); err != nil {
		t.Fatalf("unmarshal failed marker: %v", err)
	}
	if fm.FailureClass != FailureClassConverterExit || fm.Status != RunStatusParseFailed || fm.InventorySeq != 1 || fm.Attempts != 3 {
		t.Fatalf("unexpected failed marker: %+v", fm)
	}

	// Pass 4: run-crash is skipped from listing alone (0 downloads, 0 converter calls).
	recStore.resetDownloads()
	callsBefore := exec.calls.Load()
	sum4Skip, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Pass 4 fatal err: %v", err)
	}
	if sum4Skip.ConvertedRuns != 0 || sum4Skip.SkippedRuns != 2 || sum4Skip.ParseFailedRuns != 0 || sum4Skip.ExitCode() != ExitCodeOK {
		t.Fatalf("Pass 4 unexpected summary: %+v", sum4Skip)
	}
	if len(sum4Skip.Runs) != 0 || sum4Skip.SkipCounts[RunStatusSkippedPreviouslyFail] != 1 || sum4Skip.SkipCounts[RunStatusSkippedAlreadyDone] != 1 {
		t.Fatalf("Pass 4 routine skip counts = %+v (runs=%d), want 1 previously_failed + 1 already_converted and 0 per-run entries", sum4Skip.SkipCounts, len(sum4Skip.Runs))
	}
	if exec.calls.Load() != callsBefore {
		t.Fatalf("Pass 4 converter calls = %d, want 0", exec.calls.Load()-callsBefore)
	}
	if dls := recStore.downloadedPaths(); len(dls) != 0 {
		t.Fatalf("Pass 4 downloaded %v for already-marked runs", dls)
	}

	// Pass 5: --reconvert ignores failed marker and verifies existing attempt+failed markers (0 writes).
	recStore.resetOrder()
	reconvOpts := opts
	reconvOpts.RunID = "run-crash"
	reconvOpts.Reconvert = true
	sum5, err := Run(context.Background(), reconvOpts)
	if err != nil {
		t.Fatalf("Pass 5 reconvert fatal err: %v", err)
	}
	if sum5.ParseFailedRuns != 1 || sum5.Runs[0].ObjectsWritten != 0 || sum5.Runs[0].ObjectsVerified != 2 {
		t.Fatalf("Pass 5 reconvert expected 0 written / 2 verified (attempt+failed), got %+v", sum5.Runs[0])
	}

	// Pass 6: appending a new segment (seq 1 -> 2) makes run-crash eligible again.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-crash",
		harness: "claude", relPath: relPath, generation: 0, byteStart: int64(len(goodRaw)),
		raw: goodRaw, committedAt: tCommit.Add(10 * time.Minute), v2: true,
	})
	exec.failOnRunID = "" // fixed parser / new snapshot succeeds
	newSeqOpts := opts
	newSeqOpts.RunID = "run-crash"
	sum6, err := Run(context.Background(), newSeqOpts)
	if err != nil {
		t.Fatalf("Pass 6 new seq fatal err: %v", err)
	}
	if sum6.ConvertedRuns != 1 || sum6.Runs[0].InventorySeq != 2 {
		t.Fatalf("Pass 6 expected seq=2 to convert, got %+v", sum6)
	}
}

// TestConvertJob_ListingOnlyPreFiltersSkipManifestReads verifies O1:
// manifests are read ONLY for runs that will actually be converted, not for
// already-converted, previously-failed, unsettled, --since/--until excluded,
// or --max-runs exceeded runs.
func TestConvertJob_ListingOnlyPreFiltersSkipManifestReads(t *testing.T) {
	const hubID = "hub-o1"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tNow := time.Date(2026, 11, 26, 14, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	raw := []byte(`{"kind":"user","text":"hi"}` + "\n")

	setManifestTime := func(objPath string, ts time.Time) {
		manPath := telemetrycontract.TrajectoryRawManifestPath(objPath)
		full := filepath.Join(rootDir, filepath.FromSlash(manPath))
		if err := os.Chtimes(full, ts, ts); err != nil {
			t.Fatalf("Chtimes %s: %v", full, err)
		}
	}

	// 1. Unsettled run (10m old, settle=1h).
	unsettledTime := tNow.Add(-10 * time.Minute)
	obj := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-1-unsettled",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: unsettledTime, v2: true,
	})
	setManifestTime(obj, unsettledTime)

	// 2. Too-old run (before --since).
	oldTime := tNow.Add(-48 * time.Hour)
	obj = writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a2", runID: "run-2-before-since",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: oldTime, v2: true,
	})
	setManifestTime(obj, oldTime)

	// 3. Eligible run (will be converted; hits MaxRuns=1).
	okTime := tNow.Add(-4 * time.Hour)
	obj = writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a3", runID: "run-3-eligible",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: okTime, v2: true,
	})
	setManifestTime(obj, okTime)

	// 4. Eligible run beyond --max-runs=1 (must NOT download manifests).
	obj = writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a4", runID: "run-4-over-maxruns",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: okTime, v2: true,
	})
	setManifestTime(obj, okTime)

	recStore := &recordingStorage{Storage: loc}
	since := tNow.Add(-24 * time.Hour)
	sum, err := Run(context.Background(), Options{
		Storage:          recStore,
		HubID:            hubID,
		Since:            &since,
		Settle:           time.Hour,
		SettleSet:        true,
		MaxRuns:          1,
		Now:              func() time.Time { return tNow },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.SkippedRuns != 2 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	for _, dl := range recStore.downloadedPaths() {
		if !strings.Contains(dl, "run=run-3-eligible") {
			t.Errorf("downloaded %s for a run that was not converted (violates §E)", dl)
		}
	}
}

// TestConvertJob_GzipBombBoundObservedByCountingReader verifies O3:
// streams a 50 MiB on-the-fly gzip bomb via io.Pipe and counts uncompressed
// bytes produced. With io.LimitReader(gz, wantLen+1) intact, decompression
// stops immediately after ~wantLen bytes (< 2 MiB produced); removing the
// LimitReader drains all 50 MiB and fails this test.
func TestConvertJob_GzipBombBoundObservedByCountingReader(t *testing.T) {
	const (
		hubID     = "hub-bomb-count"
		wantLen   = 1024
		bombTotal = 50 << 20 // 50 MiB uncompressed
	)
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/bomb.jsonl"
	bombObj := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-bomb",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: make([]byte, wantLen), committedAt: tCommit, v2: true,
	})

	var uncompressedProduced atomic.Int64
	bombStore := &streamingBombStorage{
		Storage:  loc,
		bombPath: bombObj,
		total:    bombTotal,
		produced: &uncompressedProduced,
	}

	sum, err := Run(context.Background(), Options{
		Storage:          bombStore,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run fatal error: %v", err)
	}
	if sum.ParseFailedRuns != 1 || !strings.Contains(sum.Runs[0].Error, "decompressed size exceeds declared length") {
		t.Fatalf("expected bomb parse_failed, got %+v", sum.Runs)
	}
	produced := uncompressedProduced.Load()
	t.Logf("gzip bomb stopped after %d uncompressed bytes produced (bomb total=%d)", produced, bombTotal)
	// Without io.LimitReader(gz, wantLen+1), all 50 MiB would be produced.
	if produced > 2<<20 {
		t.Fatalf("gunzip bound failed: produced %d uncompressed bytes (> 2 MiB) for wantLen=%d", produced, wantLen)
	}
}

// TestConvertJob_LocalStorageURIIsLocationIndependent verifies O4: converting
// the same local storage directory via two different mount paths produces
// byte-identical usage_records chunks with local://<object_path> URIs and 0
// writes on reconvert.
func TestConvertJob_LocalStorageURIIsLocationIndependent(t *testing.T) {
	const hubID = "hub-loc-uri"
	parentA := t.TempDir()
	parentB := t.TempDir()
	realRoot := filepath.Join(parentA, "storage-mount-a")
	if err := os.MkdirAll(realRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	altMount := filepath.Join(parentB, "different-container-mount-b")
	if err := os.Symlink(realRoot, altMount); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: realRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	raw := []byte(`{"kind":"user","text":"hi"}` + "\n" + `{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-11-26T09:59:00Z","input":10,"output":5,"cache_read":0,"text":"ok"}` + "\n")
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-loc",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: tCommit, v2: true,
	})

	sum1, err := Run(context.Background(), Options{
		StorageURL:       "file://" + filepath.Join(realRoot, hubID),
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
		ConverterVersion: "test-loc",
	})
	if err != nil || sum1.ConvertedRuns != 1 {
		t.Fatalf("Run 1 from mount A failed: sum=%+v err=%v", sum1, err)
	}

	// Verify trajectory_gcs_uri uses location-independent local:// scheme.
	chunkID := l1.ChunkID("run-loc", "claude-1", 1, 0)
	chunkPath := l1.UsageRecordsObjectPath(hubID, "2026-11-26", "p1", "a1", "run-loc", "claude-1", 1, chunkID)
	usageRaw := gunzipBytes(t, readAllObject(t, loc, chunkPath))
	var row map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(usageRaw), &row); err != nil {
		t.Fatalf("unmarshal usage row: %v", err)
	}
	uri, _ := row["trajectory_gcs_uri"].(string)
	if !strings.HasPrefix(uri, "local://"+hubID+"/trajectories/v1/atif/") {
		t.Fatalf("trajectory_gcs_uri = %q, want local://%s/trajectories/v1/atif/...", uri, hubID)
	}
	if strings.Contains(uri, "storage-mount-a") {
		t.Fatalf("trajectory_gcs_uri %q leaked host mount path", uri)
	}

	// Reconvert from a completely different mount path: must verify byte-identical with 0 writes.
	sum2, err := Run(context.Background(), Options{
		StorageURL:       "file://" + filepath.Join(altMount, hubID),
		Reconvert:        true,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
		ConverterVersion: "test-loc",
	})
	if err != nil {
		t.Fatalf("Run 2 from mount B failed: %v", err)
	}
	if sum2.ConvertedRuns != 1 || sum2.Runs[0].ObjectsWritten != 0 || sum2.Runs[0].ObjectsVerified != sum1.Runs[0].ObjectsWritten {
		t.Fatalf("Run 2 from mount B expected 0 written / %d verified, got %+v", sum1.Runs[0].ObjectsWritten, sum2.Runs[0])
	}
}

// TestConvertJob_PartialSummaryOnFatalAbort verifies O5: when a fatal error
// (storage auth failure) aborts the batch mid-way, Run returns the partial
// summary of runs that already completed alongside the error.
func TestConvertJob_PartialSummaryOnFatalAbort(t *testing.T) {
	const hubID = "hub-partial"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	raw := []byte(`{"kind":"user","text":"hi"}` + "\n")
	for _, runID := range []string{"run-1-ok", "run-2-authfail"} {
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "p1", agentID: "a1", runID: runID,
			harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
			raw: raw, committedAt: tCommit, v2: true,
		})
	}

	authOnSecond := &transientFailStorage{
		Storage:        loc,
		failSubstrOnce: "run=run-2-authfail",
		failErr:        storage.ErrAccessDenied,
	}

	sum, err := Run(context.Background(), Options{
		Storage:          authOnSecond,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if !errors.Is(err, storage.ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied, got %v", err)
	}
	if sum == nil || sum.ConvertedRuns != 1 || len(sum.Runs) != 1 || sum.Runs[0].RunID != "run-1-ok" {
		t.Fatalf("expected partial summary with run-1-ok converted, got %+v", sum)
	}
}

// TestConvertJob_RejectsEmptyManifestHubID verifies that a manifest with an
// empty hub_id is rejected and persisted as a deterministic failure.
func TestConvertJob_RejectsEmptyManifestHubID(t *testing.T) {
	const hubID = "hub-empty-id"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	raw := []byte("{}\n")
	obj := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-empty-hub",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: tCommit, v2: true, omitManif: true,
	})
	sumRaw := sha256.Sum256(raw)
	manBytes, _ := json.Marshal(map[string]any{
		"schema_version": "2", "hub_id": "", "project_id": "p1", "agent_id": "a1", "run_id": "run-empty-hub",
		"harness": "claude", "native_relative_path": relPath, "generation": 0,
		"byte_start": 0, "byte_end": int64(len(raw)), "raw_sha256": hex.EncodeToString(sumRaw[:]),
		"object_path": obj, "committed_at": tCommit.Format(time.RFC3339Nano),
	})
	zero := int64(0)
	manPath := telemetrycontract.TrajectoryRawManifestPath(obj)
	_, _ = loc.Upload(context.Background(), manPath, bytes.NewReader(manBytes), storage.UploadOptions{IfGenerationMatch: &zero})
	chtimesLocalObject(t, loc, manPath, tCommit)

	sum, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run fatal err: %v", err)
	}
	if sum.ParseFailedRuns != 1 || !strings.Contains(sum.Runs[0].Error, "missing required hub_id") {
		t.Fatalf("expected missing required hub_id parse_failed, got %+v", sum.Runs)
	}
}

// TestConvertJob_HarnessVersionFromFirstNonEmptyInSnapshotOrder verifies that
// when early segments omit harness_version, the converter request receives the
// first non-empty harness_version across manifests in snapshot order.
func TestConvertJob_HarnessVersionFromFirstNonEmptyInSnapshotOrder(t *testing.T) {
	const hubID = "hub-hv"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	seg1Raw := []byte(`{"kind":"user","text":"hi"}` + "\n")
	seg2Raw := []byte(`{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-11-26T09:59:00Z","input":10,"output":5,"cache_read":0,"text":"ok"}` + "\n")

	// Segment 1 (earliest): v2 manifest WITHOUT harness_version.
	obj1 := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-hv",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: seg1Raw, committedAt: tCommit, v2: true, omitManif: true,
	})
	sum1Raw := sha256.Sum256(seg1Raw)
	man1, _ := json.Marshal(map[string]any{
		"schema_version": "2", "hub_id": hubID, "project_id": "p1", "agent_id": "a1", "run_id": "run-hv",
		"harness": "claude", "native_relative_path": relPath, "generation": 0,
		"byte_start": 0, "byte_end": int64(len(seg1Raw)), "raw_sha256": hex.EncodeToString(sum1Raw[:]),
		"object_path": obj1, "committed_at": tCommit.Format(time.RFC3339Nano),
	})
	zero := int64(0)
	man1Path := telemetrycontract.TrajectoryRawManifestPath(obj1)
	_, _ = loc.Upload(context.Background(), man1Path, bytes.NewReader(man1), storage.UploadOptions{IfGenerationMatch: &zero})
	chtimesLocalObject(t, loc, man1Path, tCommit)

	// Segment 2 (later): v2 manifest WITH harness_version="2.1.88".
	obj2 := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-hv",
		harness: "claude", relPath: relPath, generation: 0, byteStart: int64(len(seg1Raw)),
		raw: seg2Raw, committedAt: tCommit.Add(time.Minute), v2: true, omitManif: true,
	})
	sum2Raw := sha256.Sum256(seg2Raw)
	man2, _ := json.Marshal(map[string]any{
		"schema_version": "2", "hub_id": hubID, "project_id": "p1", "agent_id": "a1", "run_id": "run-hv",
		"harness": "claude", "harness_version": "2.1.88", "native_relative_path": relPath, "generation": 0,
		"byte_start": int64(len(seg1Raw)), "byte_end": int64(len(seg1Raw) + len(seg2Raw)), "raw_sha256": hex.EncodeToString(sum2Raw[:]),
		"object_path": obj2, "committed_at": tCommit.Add(time.Minute).Format(time.RFC3339Nano),
	})
	man2Path := telemetrycontract.TrajectoryRawManifestPath(obj2)
	_, _ = loc.Upload(context.Background(), man2Path, bytes.NewReader(man2), storage.UploadOptions{IfGenerationMatch: &zero})
	chtimesLocalObject(t, loc, man2Path, tCommit.Add(time.Minute))

	var gotHarnessVersion string
	inner := &fakeClaudeExecutor{}
	exec := &funcExecutor{
		fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
			var in converterRequest
			if err := json.Unmarshal(req.Input, &in); err != nil {
				return nil, err
			}
			gotHarnessVersion = in.HarnessVersion
			return inner.Execute(ctx, req)
		},
	}

	sum, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         exec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil || sum.ConvertedRuns != 1 {
		t.Fatalf("Run failed: sum=%+v err=%v", sum, err)
	}
	if gotHarnessVersion != "2.1.88" {
		t.Fatalf("converter received harness_version = %q, want %q", gotHarnessVersion, "2.1.88")
	}
	if sum.Runs[0].AttributionConflicts != 0 {
		t.Fatalf("AttributionConflicts = %d, want 0", sum.Runs[0].AttributionConflicts)
	}
}

// TestConvertJob_LateFillDigestsBeforeAndAfterEcho verifies that when a run's
// first segment commits before the broker's effective-config echo lands (nil
// template_digest and harness_config_digest) and a later segment commits after
// the echo lands (both digests set), L1 conversion adopts the first non-nil
// digests onto usage_records and ATIF metadata with zero attribution conflicts.
func TestConvertJob_LateFillDigestsBeforeAndAfterEcho(t *testing.T) {
	const (
		hubID     = "hub-digest-echo"
		tplDigest = "sha256:tpl-after-echo"
		hcDigest  = "sha256:hc-after-echo"
	)
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	recStore := &recordingStorage{Storage: loc}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	seg1Raw := []byte(`{"kind":"user","text":"hi"}` + "\n")
	seg2Raw := []byte(`{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-11-26T09:59:00Z","input":10,"output":5,"cache_read":0,"text":"ok"}` + "\n")

	// Segment 1 (earliest, before broker echo): v2 manifest without digests.
	obj1 := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-echo",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: seg1Raw, committedAt: tCommit, v2: true, omitManif: true,
	})
	sum1Raw := sha256.Sum256(seg1Raw)
	man1, _ := json.Marshal(map[string]any{
		"schema_version": "2", "hub_id": hubID, "project_id": "p1", "agent_id": "a1", "run_id": "run-echo",
		"harness": "claude", "harness_config": "claude-default", "template": "dev",
		"native_relative_path": relPath, "generation": 0,
		"byte_start": 0, "byte_end": int64(len(seg1Raw)), "raw_sha256": hex.EncodeToString(sum1Raw[:]),
		"object_path": obj1, "committed_at": tCommit.Format(time.RFC3339Nano),
	})
	zero := int64(0)
	man1Path := telemetrycontract.TrajectoryRawManifestPath(obj1)
	if _, err := loc.Upload(context.Background(), man1Path, bytes.NewReader(man1), storage.UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("upload man1: %v", err)
	}
	chtimesLocalObject(t, loc, man1Path, tCommit)

	// Segment 2 (later, after broker echo): v2 manifest with both digests populated.
	obj2 := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-echo",
		harness: "claude", relPath: relPath, generation: 0, byteStart: int64(len(seg1Raw)),
		raw: seg2Raw, committedAt: tCommit.Add(time.Minute), v2: true, omitManif: true,
	})
	sum2Raw := sha256.Sum256(seg2Raw)
	man2, _ := json.Marshal(map[string]any{
		"schema_version": "2", "hub_id": hubID, "project_id": "p1", "agent_id": "a1", "run_id": "run-echo",
		"harness": "claude", "harness_config": "claude-default", "harness_config_digest": hcDigest,
		"template": "dev", "template_digest": tplDigest,
		"native_relative_path": relPath, "generation": 0,
		"byte_start": int64(len(seg1Raw)), "byte_end": int64(len(seg1Raw) + len(seg2Raw)), "raw_sha256": hex.EncodeToString(sum2Raw[:]),
		"object_path": obj2, "committed_at": tCommit.Add(time.Minute).Format(time.RFC3339Nano),
	})
	man2Path := telemetrycontract.TrajectoryRawManifestPath(obj2)
	if _, err := loc.Upload(context.Background(), man2Path, bytes.NewReader(man2), storage.UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("upload man2: %v", err)
	}
	chtimesLocalObject(t, loc, man2Path, tCommit.Add(time.Minute))

	sum, err := Run(context.Background(), Options{
		Storage:          recStore,
		HubID:            hubID,
		BaseURI:          "file://" + rootDir,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil || sum.ConvertedRuns != 1 {
		t.Fatalf("Run failed: sum=%+v err=%v", sum, err)
	}
	if sum.Runs[0].AttributionConflicts != 0 {
		t.Fatalf("AttributionConflicts = %d, want 0", sum.Runs[0].AttributionConflicts)
	}

	var usagePath, atifPath, markerPath string
	for _, p := range recStore.order() {
		switch {
		case strings.Contains(p, "/analytics/v1/usage_records/"):
			usagePath = p
		case strings.HasSuffix(p, ".atif.json.gz"):
			atifPath = p
		case strings.HasSuffix(p, "/sessions.pclaude-1.s2.json"):
			markerPath = p
		}
	}
	if usagePath == "" || atifPath == "" || markerPath == "" {
		t.Fatalf("missing expected outputs: usage=%q atif=%q marker=%q", usagePath, atifPath, markerPath)
	}

	var marker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, markerPath), &marker); err != nil {
		t.Fatalf("unmarshal marker: %v", err)
	}
	if marker.AttributionConflicts != 0 || marker.AttributionIncomplete {
		t.Fatalf("marker conflicts=%d incomplete=%v, want 0/false", marker.AttributionConflicts, marker.AttributionIncomplete)
	}

	usageRaw := gunzipBytes(t, readAllObject(t, loc, usagePath))
	usageLines := bytes.Split(bytes.TrimSpace(usageRaw), []byte("\n"))
	if len(usageLines) != 1 {
		t.Fatalf("expected 1 usage_record row, got %d", len(usageLines))
	}
	var uRow map[string]any
	if err := json.Unmarshal(usageLines[0], &uRow); err != nil {
		t.Fatalf("unmarshal usage_record: %v", err)
	}
	if uRow["template_digest"] != tplDigest {
		t.Errorf("usage_record template_digest = %v, want %q", uRow["template_digest"], tplDigest)
	}
	if uRow["harness_config_digest"] != hcDigest {
		t.Errorf("usage_record harness_config_digest = %v, want %q", uRow["harness_config_digest"], hcDigest)
	}

	var atifDoc struct {
		Agent struct {
			Extra struct {
				Scion map[string]any `json:"scion"`
			} `json:"extra"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(gunzipBytes(t, readAllObject(t, loc, atifPath)), &atifDoc); err != nil {
		t.Fatalf("unmarshal ATIF: %v", err)
	}
	if atifDoc.Agent.Extra.Scion["template_digest"] != tplDigest {
		t.Errorf("ATIF template_digest = %v, want %q", atifDoc.Agent.Extra.Scion["template_digest"], tplDigest)
	}
	if atifDoc.Agent.Extra.Scion["harness_config_digest"] != hcDigest {
		t.Errorf("ATIF harness_config_digest = %v, want %q", atifDoc.Agent.Extra.Scion["harness_config_digest"], hcDigest)
	}
}

type funcExecutor struct {
	fn func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error)
}

func (f *funcExecutor) Execute(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
	return f.fn(ctx, req)
}

type transientFailStorage struct {
	storage.Storage
	mu             sync.Mutex
	failSubstrOnce string
	failErr        error
	failed         bool
}

func (s *transientFailStorage) Download(ctx context.Context, objectPath string) (io.ReadCloser, *storage.Object, error) {
	s.mu.Lock()
	if !s.failed && s.failSubstrOnce != "" && strings.Contains(objectPath, s.failSubstrOnce) {
		s.failed = true
		err := s.failErr
		s.mu.Unlock()
		return nil, nil, err
	}
	s.mu.Unlock()
	return s.Storage.Download(ctx, objectPath)
}

type streamingBombStorage struct {
	storage.Storage
	bombPath string
	total    int64
	produced *atomic.Int64
}

func (s *streamingBombStorage) Download(ctx context.Context, objectPath string) (io.ReadCloser, *storage.Object, error) {
	if objectPath != s.bombPath {
		return s.Storage.Download(ctx, objectPath)
	}
	pr, pw := io.Pipe()
	go func() {
		gz := gzip.NewWriter(pw)
		chunk := make([]byte, 32*1024)
		var written int64
		for written < s.total {
			n := int64(len(chunk))
			if s.total-written < n {
				n = s.total - written
			}
			w, err := gz.Write(chunk[:n])
			s.produced.Add(int64(w))
			if err != nil {
				_ = gz.Close()
				_ = pw.CloseWithError(err)
				return
			}
			// Flush each 32 KiB block so the reader observes decompressed
			// bytes immediately and pipe backpressure stops the producer as
			// soon as the consumer closes the reader.
			if err := gz.Flush(); err != nil {
				_ = gz.Close()
				_ = pw.CloseWithError(err)
				return
			}
			written += int64(w)
		}
		_ = gz.Close()
		_ = pw.Close()
	}()
	return pr, &storage.Object{Name: objectPath, Size: -1}, nil
}
