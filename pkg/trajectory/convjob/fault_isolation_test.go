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
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
)

// TestIsStorageAuthError_TypedOnly verifies R1: auth classification matches
// only typed provider/client errors, never untrusted message substrings.
func TestIsStorageAuthError_TypedOnly(t *testing.T) {
	if !IsStorageAuthError(storage.ErrAccessDenied) {
		t.Error("expected ErrAccessDenied to classify as storage auth error")
	}
	if !IsStorageAuthError(&googleapi.Error{Code: http.StatusUnauthorized}) {
		t.Error("expected googleapi 401 to classify as storage auth error")
	}
	if !IsStorageAuthError(&googleapi.Error{Code: http.StatusForbidden}) {
		t.Error("expected googleapi 403 to classify as storage auth error")
	}
	if IsStorageAuthError(&googleapi.Error{Code: http.StatusNotFound}) {
		t.Error("googleapi 404 must not classify as storage auth error")
	}
	if !IsStorageAuthError(&oauth2.RetrieveError{ErrorCode: "invalid_grant"}) {
		t.Error("expected oauth2 invalid_grant RetrieveError to classify as storage auth error")
	}
	for _, msg := range []string{
		"segment contiguity error for .claude/projects/x/permission denied.jsonl gen 0: got byte_start=10, want 0",
		"segment .claude/projects/x/unauthenticated.jsonl raw_sha256 mismatch",
		"segment .claude/projects/x/invalid_grant.jsonl raw length mismatch",
		"could not find default credentials",
	} {
		if IsStorageAuthError(errors.New(msg)) {
			t.Errorf("plain string error %q must NOT classify as storage auth error", msg)
		}
	}
}

// TestConvertJob_HostileBatchIsolationProperty verifies the per-run fault
// isolation and poison-persistence properties across a single batch containing
// healthy runs before and after hostile ones:
//   - an oversized ATIF session (degrades to index-only, keeps Tier A usage)
//   - a run that blows the per-run memory budget
//   - auth-looking filenames ("permission denied", "unauthenticated", "invalid_grant") with contiguity gaps
//   - a gzip decompression bomb
//   - a forged object_path redirecting to another run
//   - a panic-inducing output line
//
// Pass 1: every healthy run (and the oversized-ATIF run) converts with valid
// outputs; every hostile run ends parse_failed with a deterministic failed
// marker. Pass 2: every healthy run is skipped_already_converted, every hostile
// run is skipped_previously_failed, with zero downloads and zero converter calls.
func TestConvertJob_HostileBatchIsolationProperty(t *testing.T) {
	const hubID = "hub-iso"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	goodRaw := []byte(
		`{"kind":"user","text":"hello"}` + "\n" +
			`{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-11-26T09:59:00Z","input":10,"output":5,"cache_read":0,"text":"ok"}` + "\n",
	)
	zero := int64(0)

	// Healthy run A (first).
	healthyRel := ".claude/projects/-workspace/healthy.jsonl"
	healthyObj := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a0", runID: "run-0-healthy-first",
		harness: "claude", relPath: healthyRel, generation: 0, byteStart: 0,
		raw: goodRaw, committedAt: tCommit, v2: true,
	})

	// Run with an oversized ATIF session (above the test ATIF cap): degrades
	// that session to index-only while preserving Tier A usage_records.
	var bigATIFRaw bytes.Buffer
	bigText := strings.Repeat("A", 4096)
	for i := 0; i < 6; i++ {
		fmt.Fprintf(&bigATIFRaw, `{"kind":"user","text":%q}`+"\n", bigText)
	}
	fmt.Fprintf(&bigATIFRaw, `{"kind":"assistant","req_id":"r-big","msg_id":"m-big","ts":"2026-11-26T09:59:00Z","input":100,"output":50,"cache_read":0,"text":"done"}`+"\n")
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a0b", runID: "run-0b-oversized-atif",
		harness: "claude", relPath: healthyRel, generation: 0, byteStart: 0,
		raw: bigATIFRaw.Bytes(), committedAt: tCommit, v2: true,
	})

	// Hostile 0: run that blows the per-run parent memory budget (1200 unique
	// usage records * 32 B = 38.4 KiB > 32 KiB test budget).
	var budgetRaw bytes.Buffer
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&budgetRaw, `{"kind":"assistant","req_id":"rb-%d","msg_id":"mb-%d","ts":"2026-11-26T09:59:00Z","input":1,"output":1,"cache_read":0,"text":"x"}`+"\n", i, i)
	}
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a0c", runID: "run-0c-budget-blow",
		harness: "claude", relPath: healthyRel, generation: 0, byteStart: 0,
		raw: budgetRaw.Bytes(), committedAt: tCommit, v2: true,
	})

	// Hostile 1–3: auth-looking native_relative_path combined with an intra-run contiguity gap.
	for i, hostileName := range []string{"permission denied", "unauthenticated", "invalid_grant"} {
		rel := fmt.Sprintf(".claude/projects/x/%s.jsonl", hostileName)
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "p1", agentID: fmt.Sprintf("a%d", i+1),
			runID:   fmt.Sprintf("run-1-authstr-%d", i),
			harness: "claude", relPath: rel,
			generation: 0, byteStart: 0,
			raw: goodRaw, committedAt: tCommit, v2: true,
		})
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "p1", agentID: fmt.Sprintf("a%d", i+1),
			runID:   fmt.Sprintf("run-1-authstr-%d", i),
			harness: "claude", relPath: rel,
			generation: 0, byteStart: int64(len(goodRaw)) + 10, // genuine gap inside the run
			raw: goodRaw, committedAt: tCommit.Add(time.Minute), v2: true,
		})
	}

	// Hostile 4: gzip decompression bomb.
	bombPayload := make([]byte, 1<<20)
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, _ = gz.Write(bombPayload)
	_ = gz.Close()
	bombObj := telemetrycontract.TrajectoryRawObjectPath(hubID, "p1", "a4", "run-2-bomb", "claude", healthyRel, 0, 0)
	_, _ = loc.Upload(context.Background(), bombObj, bytes.NewReader(gzBuf.Bytes()), storage.UploadOptions{IfGenerationMatch: &zero})
	chtimesLocalObject(t, loc, bombObj, tCommit)
	fakeSHA := sha256.Sum256([]byte("1234567890"))
	bombMan, _ := json.Marshal(map[string]any{
		"schema_version": "2", "hub_id": hubID, "project_id": "p1", "agent_id": "a4", "run_id": "run-2-bomb",
		"harness": "claude", "native_relative_path": healthyRel, "generation": 0,
		"byte_start": 0, "byte_end": 10, "raw_sha256": hex.EncodeToString(fakeSHA[:]),
		"object_path": bombObj, "committed_at": tCommit.Format(time.RFC3339Nano),
	})
	bombManPath := telemetrycontract.TrajectoryRawManifestPath(bombObj)
	_, _ = loc.Upload(context.Background(), bombManPath, bytes.NewReader(bombMan), storage.UploadOptions{IfGenerationMatch: &zero})
	chtimesLocalObject(t, loc, bombManPath, tCommit)

	// Hostile 5: manifest object_path points at healthyObj while all other identity fields match run-3-redirect.
	redirObj := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a5", runID: "run-3-redirect",
		harness: "claude", relPath: healthyRel, generation: 0, byteStart: 0,
		raw: goodRaw, committedAt: tCommit, v2: true, omitManif: true,
	})
	rawSum := sha256.Sum256(goodRaw)
	redirMan, _ := json.Marshal(map[string]any{
		"schema_version": "2", "hub_id": hubID, "project_id": "p1", "agent_id": "a5", "run_id": "run-3-redirect",
		"harness": "claude", "native_relative_path": healthyRel, "generation": 0,
		"byte_start": 0, "byte_end": int64(len(goodRaw)), "raw_sha256": hex.EncodeToString(rawSum[:]),
		"object_path": healthyObj, "committed_at": tCommit.Format(time.RFC3339Nano),
	})
	redirManPath := telemetrycontract.TrajectoryRawManifestPath(redirObj)
	_, _ = loc.Upload(context.Background(), redirManPath, bytes.NewReader(redirMan), storage.UploadOptions{IfGenerationMatch: &zero})
	chtimesLocalObject(t, loc, redirManPath, tCommit)

	// Hostile 6: panic-inducing line in ProcessLine.
	panicRaw := []byte(`{"kind":"user","text":"TRIGGER_PANIC_LINE"}` + "\n")
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a6", runID: "run-4-panicline",
		harness: "claude", relPath: healthyRel, generation: 0, byteStart: 0,
		raw: panicRaw, committedAt: tCommit, v2: true,
	})

	// Healthy run B (last, must still convert after every hostile run!).
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a9", runID: "run-9-healthy-last",
		harness: "claude", relPath: healthyRel, generation: 0, byteStart: 0,
		raw: goodRaw, committedAt: tCommit, v2: true,
	})

	recStore := &recordingStorage{Storage: loc}
	exec := &fakeClaudeExecutor{}
	opts := Options{
		Storage:                  recStore,
		HubID:                    hubID,
		Settle:                   time.Hour,
		SettleSet:                true,
		Now:                      func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:                 exec,
		ConverterCommand:         func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
		MaxRunMemoryBytes:        32 << 10, // 32 KiB test budget
		MaxATIFAccumulationBytes: 16 << 10, // 16 KiB test ATIF cap
		onStdoutLineHook: func(line []byte) error {
			if bytes.Contains(line, []byte("TRIGGER_PANIC_LINE")) {
				panic("simulated validator panic on hostile line")
			}
			return nil
		},
	}

	// Pass 1: healthy + oversized-ATIF runs convert; hostile runs fail with failed markers.
	sum, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("batch aborted fatally instead of isolating hostile runs: %v", err)
	}
	if sum.ExitCode() != ExitCodeParseFailed {
		t.Fatalf("ExitCode = %d, want %d (sum=%+v)", sum.ExitCode(), ExitCodeParseFailed, sum)
	}
	if sum.ConvertedRuns != 3 || sum.ParseFailedRuns != 7 {
		t.Fatalf("ConvertedRuns=%d ParseFailedRuns=%d, want 3/7; runs=%+v", sum.ConvertedRuns, sum.ParseFailedRuns, sum.Runs)
	}
	byRun := make(map[string]RunOutcome, len(sum.Runs))
	for _, r := range sum.Runs {
		byRun[r.RunID] = r
	}
	for _, okID := range []string{"run-0-healthy-first", "run-0b-oversized-atif", "run-9-healthy-last"} {
		r := byRun[okID]
		if r.Status != RunStatusConverted || r.UsageRecordCount != 1 {
			t.Errorf("run %s = %+v, want converted with 1 usage record", okID, r)
		}
	}
	// Verify oversized ATIF session degraded to index-only while preserving Tier A usage.
	var bigMarker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, byRun["run-0b-oversized-atif"].MarkerPath), &bigMarker); err != nil {
		t.Fatalf("unmarshal oversized-atif marker: %v", err)
	}
	if len(bigMarker.Sessions) != 1 || bigMarker.Sessions[0].ATIFObject != nil || bigMarker.Sessions[0].NormalizeStatus != telemetrycontract.NormalizeStatusParseFailed {
		t.Errorf("oversized-atif marker expected degraded index-only session, got %+v", bigMarker.Sessions)
	}
	if !strings.Contains(byRun["run-0c-budget-blow"].Error, "per-run memory budget exceeded") {
		t.Errorf("run-0c-budget-blow error = %q, want budget exceeded", byRun["run-0c-budget-blow"].Error)
	}
	if !strings.Contains(byRun["run-3-redirect"].Error, "object_path") {
		t.Errorf("run-3-redirect error = %q, want object_path mismatch", byRun["run-3-redirect"].Error)
	}
	if !strings.Contains(byRun["run-4-panicline"].Error, "panic while processing converter output") {
		t.Errorf("run-4-panicline error = %q, want recovered panic message", byRun["run-4-panicline"].Error)
	}

	permanentHostileIDs := []string{
		"run-1-authstr-0", "run-1-authstr-1", "run-1-authstr-2",
		"run-2-bomb", "run-3-redirect", "run-4-panicline",
	}
	for _, hid := range permanentHostileIDs {
		r := byRun[hid]
		if !strings.HasPrefix(filepath.Base(r.MarkerPath), "failed.p") {
			t.Errorf("permanent hostile run %s missing failed.p* marker path: %+v", hid, r)
			continue
		}
		if exists, err := loc.Exists(context.Background(), r.MarkerPath); err != nil || !exists {
			t.Errorf("permanent hostile run %s failed marker %s not persisted (exists=%v err=%v)", hid, r.MarkerPath, exists, err)
		}
	}
	// Budget breach is attempt-counted per contract-v3 §F: attempt 1 writes
	// attempt.p*.n1.json; attempts 2 and 3 write n2, n3 + failed.p*.json.
	if !strings.HasPrefix(filepath.Base(byRun["run-0c-budget-blow"].MarkerPath), "attempt.p") {
		t.Errorf("attempt-counted run-0c-budget-blow expected attempt.p* marker on pass 1, got %+v", byRun["run-0c-budget-blow"])
	}

	// Pass 2 & Pass 3 exhaust attempt-counted retries on run-0c-budget-blow
	// (while all 3 healthy runs and 6 permanent hostile runs are skipped with 0 downloads).
	for pass := 2; pass <= MaxRetryAttempts; pass++ {
		recStore.resetDownloads()
		callsBefore := exec.calls.Load()
		sumN, err := Run(context.Background(), opts)
		if err != nil {
			t.Fatalf("Pass %d fatal error: %v", pass, err)
		}
		if sumN.ConvertedRuns != 0 || sumN.ParseFailedRuns != 1 || sumN.SkippedRuns != 9 {
			t.Fatalf("Pass %d unexpected summary: %+v", pass, sumN)
		}
		if exec.calls.Load() != callsBefore+1 {
			t.Fatalf("Pass %d converter calls = %d, want 1 (only attempt-counted run-0c-budget-blow)", pass, exec.calls.Load()-callsBefore)
		}
		for _, dl := range recStore.downloadedPaths() {
			if !strings.Contains(dl, "run=run-0c-budget-blow") {
				t.Errorf("Pass %d unexpectedly downloaded %s for already-marked run", pass, dl)
			}
		}
	}

	// Pass 4: every healthy run is skipped_already_converted and EVERY hostile
	// run (including budget-blow after 3 attempts) is skipped_previously_failed
	// with ZERO downloads and ZERO converter calls.
	recStore.resetDownloads()
	callsBefore := exec.calls.Load()
	sum4, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Pass 4 fatal error: %v", err)
	}
	if sum4.ExitCode() != ExitCodeOK || sum4.ConvertedRuns != 0 || sum4.ParseFailedRuns != 0 || sum4.SkippedRuns != 10 {
		t.Fatalf("Pass 4 unexpected summary: %+v", sum4)
	}
	if exec.calls.Load() != callsBefore {
		t.Fatalf("Pass 4 invoked converter %d times, want 0", exec.calls.Load()-callsBefore)
	}
	if dls := recStore.downloadedPaths(); len(dls) != 0 {
		t.Fatalf("Pass 4 downloaded %d objects despite completion/failed markers: %v", len(dls), dls)
	}
	if len(sum4.Runs) != 0 {
		t.Errorf("Pass 4 expected 0 per-run entries for routine skips, got %d: %+v", len(sum4.Runs), sum4.Runs)
	}
	if sum4.SkipCounts[RunStatusSkippedAlreadyDone] != 3 {
		t.Errorf("Pass 4 SkipCounts[%q] = %d, want 3", RunStatusSkippedAlreadyDone, sum4.SkipCounts[RunStatusSkippedAlreadyDone])
	}
	wantPrevFailed := 1 + len(permanentHostileIDs)
	if sum4.SkipCounts[RunStatusSkippedPreviouslyFail] != wantPrevFailed {
		t.Errorf("Pass 4 SkipCounts[%q] = %d, want %d", RunStatusSkippedPreviouslyFail, sum4.SkipCounts[RunStatusSkippedPreviouslyFail], wantPrevFailed)
	}
}

// TestConvertJob_DroppedATIFStepPreservesUsageAndReportsCounters verifies O1
// and O3: dropping an invalid ATIF step (step 2 of 3) degrades ONLY that
// session to an index-only entry (atif_object=null, normalize_status=parse_failed),
// preserves the run's Tier A usage_records and run_inventory, and reports
// dropped_lines, stripped_dimensions, and duplicate_usage_merged in both
// RunOutcome and sessions.json.
func TestConvertJob_DroppedATIFStepPreservesUsageAndReportsCounters(t *testing.T) {
	const hubID = "hub-o1o3"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-dropstep",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: []byte("{}\n"), committedAt: tCommit, v2: true,
	})

	// Custom executor emitting:
	// - 2 duplicate usage_records (one with untrusted hub_id) -> duplicate_usage_merged=1, stripped_dimensions=1
	// - 3 ATIF steps where step 2 has an unknown field (dropped by ValidateStepJSON)
	exec := &staticLinesExecutor{
		lines: []string{
			`{"type":"usage_record","hub_id":"evil","session_id":"s1","native_request_id_raw":"req_1","dedupe_key":"claude:m1:req_1","event_ts":"2026-11-26T09:59:00Z","model":"claude-sonnet-4-6","status":"ok","calls":1,"input":10,"output":5,"token_status":"reported"}`,
			`{"type":"usage_record","session_id":"s1","native_request_id_raw":"req_1","dedupe_key":"claude:m1:req_1","event_ts":"2026-11-26T09:59:00Z","model":"claude-sonnet-4-6","status":"ok","calls":1,"input":10,"output":9,"token_status":"reported"}`,
			`{"type":"atif_step","session_id":"s1","step":{"step_id":1,"source":"user","message":"hi"}}`,
			`{"type":"atif_step","session_id":"s1","step":{"step_id":2,"source":"agent","message":"bad","unknown_bad_field":123}}`,
			`{"type":"atif_step","session_id":"s1","step":{"step_id":3,"source":"agent","message":"after gap"}}`,
			`{"type":"session_meta","session_id":"s1","native_relative_path":"` + relPath + `","agent":{"name":"claude","version":"2.1.0"},"is_subagent":false}`,
			`{"type":"parsed_offsets","offsets":{"` + relPath + `":3}}`,
			`{"type":"state","state":{}}`,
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
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ExitCode() != ExitCodeOK {
		t.Fatalf("expected run to convert preserving Tier A usage, got %+v", sum)
	}
	r := sum.Runs[0]
	if r.UsageRecordCount != 1 {
		t.Errorf("UsageRecordCount = %d, want 1", r.UsageRecordCount)
	}
	if r.DroppedLines < 1 || r.FirstDropError == "" || r.StrippedDimensions != 1 || r.DuplicateUsageMerged != 1 {
		t.Errorf("unexpected O3 counters on RunOutcome: %+v", r)
	}

	var marker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, r.MarkerPath), &marker); err != nil {
		t.Fatalf("unmarshal marker: %v", err)
	}
	if len(marker.Sessions) != 1 {
		t.Fatalf("marker sessions = %d, want 1", len(marker.Sessions))
	}
	if marker.Sessions[0].ATIFObject != nil || marker.Sessions[0].NormalizeStatus != telemetrycontract.NormalizeStatusParseFailed {
		t.Errorf("expected degraded index-only session entry, got %+v", marker.Sessions[0])
	}
	if marker.DroppedLines < 1 || marker.StrippedDimensions != 1 || marker.DuplicateUsageMerged != 1 {
		t.Errorf("unexpected O3 counters on marker: %+v", marker)
	}

	// Tier A run_inventory must exist with 1 row.
	invPath := l1.RunInventoryObjectPath(hubID, "2026-11-26", "p1", "a1", "run-dropstep", "claude-1", 1)
	var inv telemetrycontract.RunInventory
	if err := json.Unmarshal(readAllObject(t, loc, invPath), &inv); err != nil {
		t.Fatalf("unmarshal run_inventory: %v", err)
	}
	if len(inv.Chunks) != 1 || inv.Chunks[0].ExpectedRowCount != 1 {
		t.Fatalf("Tier A inventory missing usage chunk: %+v", inv)
	}
}

type staticLinesExecutor struct {
	lines []string
}

func (s *staticLinesExecutor) Execute(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
	if req.OnStdoutLine != nil {
		for _, l := range s.lines {
			if err := req.OnStdoutLine([]byte(l)); err != nil {
				return nil, err
			}
		}
		return &trajectory.NormalizeExecResult{ExitCode: 0}, nil
	}
	out := make([][]byte, len(s.lines))
	for i, l := range s.lines {
		out[i] = []byte(l)
	}
	return &trajectory.NormalizeExecResult{StdoutLines: out, ExitCode: 0}, nil
}

// TestConvertJob_ContextCancelStopsBatchFatal verifies O4: cancelling the job
// context stops the batch immediately and returns context.Canceled (exit 1).
func TestConvertJob_ContextCancelStopsBatchFatal(t *testing.T) {
	const hubID = "hub-cancel"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	raw := []byte(`{"kind":"user","text":"hi"}` + "\n")
	for i := 1; i <= 3; i++ {
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "p1", agentID: fmt.Sprintf("a%d", i), runID: fmt.Sprintf("run-%d", i),
			harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
			raw: raw, committedAt: tCommit, v2: true,
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	cancellingExec := &cancelOnFirstExec{cancel: cancel, calls: &calls}

	_, err = Run(ctx, Options{
		Storage:          loc,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         cancellingExec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled fatal error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("executor called %d times, want 1 (batch should stop immediately on cancel)", calls)
	}
}

type cancelOnFirstExec struct {
	cancel context.CancelFunc
	calls  *int
}

func (c *cancelOnFirstExec) Execute(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
	*c.calls++
	c.cancel()
	return nil, context.Canceled
}

// TestATIFBuildAt64MiBCapPeakHeap verifies O5: streaming ATIF assembly at the
// 64 MiB session cap keeps parent heap bounded (well below the ~480 MiB peak
// of in-memory marshaling + full-tree generic decode) and produces valid gzip JSON.
func TestATIFBuildAt64MiBCapPeakHeap(t *testing.T) {
	dir := t.TempDir()
	stepsFile := filepath.Join(dir, "steps.jsonl")
	f, err := os.Create(stepsFile)
	if err != nil {
		t.Fatalf("create steps file: %v", err)
	}

	// Write ~60 MiB of valid ATIF steps (600 steps x ~100 KiB each).
	payload := strings.Repeat("a", 100*1024)
	const numSteps = 600
	for i := 1; i <= numSteps; i++ {
		_, err := fmt.Fprintf(f, `{"message":%q,"source":"user","step_id":%d}`+"\n", payload, i)
		if err != nil {
			_ = f.Close()
			t.Fatalf("write step %d: %v", i, err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close steps file: %v", err)
	}

	sa := &sessionAccum{
		Meta: telemetrycontract.SessionMeta{
			SessionID:          "sess-60m",
			NativeRelativePath: ".claude/projects/-workspace/60m.jsonl",
			Agent:              telemetrycontract.ATIFAgent{Name: "claude", Version: "2.1.0"},
		},
		StepsFile: stepsFile,
		StepCount: numSteps,
	}
	attr := l1.RunAttribution{
		HubID: "hub-1", OriginHubID: "hub-1", ProjectID: "p1", AgentID: "a1", RunID: "r1",
		Harness: "claude", HarnessConfig: "default", Template: "dev",
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	// Sample HeapAlloc continuously during streaming ATIF build to capture the
	// true peak live heap (not just post-build heap).
	stopSample := make(chan struct{})
	peakDone := make(chan uint64, 1)
	go func() {
		var maxHeap uint64
		ticker := time.NewTicker(2 * time.Millisecond)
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

	outPath := filepath.Join(dir, "out.atif.json.gz")
	err = buildAndValidateATIFToFile(sa, attr, "claude-1", outPath)
	close(stopSample)
	sampledPeak := <-peakDone
	if err != nil {
		t.Fatalf("buildAndValidateATIFToFile: %v", err)
	}

	runtime.ReadMemStats(&after)
	peakDeltaMiB := float64(0)
	if sampledPeak > before.HeapAlloc {
		peakDeltaMiB = float64(sampledPeak-before.HeapAlloc) / (1 << 20)
	}
	totalAllocDeltaMiB := float64(after.TotalAlloc-before.TotalAlloc) / (1 << 20)
	t.Logf("60 MiB ATIF streaming build: sampledPeakDelta=%.1f MiB, totalAllocDelta=%.1f MiB, HeapInuse=%.1f MiB",
		peakDeltaMiB, totalAllocDeltaMiB, float64(after.HeapInuse)/(1<<20))
	if peakDeltaMiB > 32 {
		t.Errorf("60 MiB ATIF streaming build peak HeapAlloc delta = %.1f MiB, want <= 32 MiB", peakDeltaMiB)
	}
	if totalAllocDeltaMiB > 128 {
		t.Errorf("60 MiB ATIF streaming build TotalAlloc delta = %.1f MiB, want <= 128 MiB", totalAllocDeltaMiB)
	}

	// Verify the output is valid gzipped JSON with all 600 steps.
	gzFile, err := os.Open(outPath)
	if err != nil {
		t.Fatalf("open outPath: %v", err)
	}
	defer func() { _ = gzFile.Close() }()
	gzr, err := gzip.NewReader(gzFile)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer func() { _ = gzr.Close() }()
	var check struct {
		SchemaVersion string            `json:"schema_version"`
		Steps         []json.RawMessage `json:"steps"`
	}
	if err := json.NewDecoder(gzr).Decode(&check); err != nil {
		t.Fatalf("decode streamed ATIF JSON: %v", err)
	}
	if check.SchemaVersion != telemetrycontract.ATIFSchemaVersionV18 || len(check.Steps) != numSteps {
		t.Fatalf("decoded streamed ATIF: schema=%q steps=%d, want %d", check.SchemaVersion, len(check.Steps), numSteps)
	}
}
