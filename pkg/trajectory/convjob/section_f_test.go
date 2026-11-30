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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
	"google.golang.org/api/googleapi"
)

const sectionFProbeRaw = `{"kind":"user","text":"hello"}` + "\n" +
	`{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-11-26T09:59:00Z","input":10,"output":5,"cache_read":0,"text":"ok"}` + "\n"

// TestConvertJob_TransientMidBodyReadNoFailedMarker verifies that a mid-body
// transient storage read error (e.g. GCS 503 after 12 bytes) does NOT write a
// failed or attempt marker, and the run converts cleanly on the next pass.
func TestConvertJob_TransientMidBodyReadNoFailedMarker(t *testing.T) {
	const hubID = "hub-midbody"
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-x",
		harness: "claude", relPath: ".claude/projects/-w/s1.jsonl",
		raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
	})
	st := &midStreamErrStorage{Storage: loc, substr: "run=run-x", n: 1}
	opts := Options{
		Storage:          st,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	}
	sum1, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("pass1 fatal err: %v", err)
	}
	if sum1.ParseFailedRuns != 1 {
		t.Fatalf("pass1 ParseFailedRuns = %d, want 1", sum1.ParseFailedRuns)
	}
	fp := l1.FailedMarkerObjectPath(hubID, "p1", "a1", "run-x", "claude-1", 1)
	if ex, _ := loc.Exists(context.Background(), fp); ex {
		t.Fatalf("transient mid-body 503 must not write failed marker %s", fp)
	}
	ap := l1.AttemptMarkerObjectPath(hubID, "p1", "a1", "run-x", "claude-1", 1, 1)
	if ex, _ := loc.Exists(context.Background(), ap); ex {
		t.Fatalf("transient mid-body 503 must not write attempt marker %s", ap)
	}

	// Pass 2 (storage healthy) must convert cleanly.
	sum2, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("pass2 fatal err: %v", err)
	}
	if sum2.ConvertedRuns != 1 || sum2.ExitCode() != ExitCodeOK {
		t.Fatalf("pass2 expected converted, got %+v", sum2)
	}
}

// TestConvertJob_TransientHandlerIONoFailedMarker verifies that an unclassified
// local I/O error from ProcessLine (e.g. ENOSPC while spooling usage_record)
// is treated as transient and writes no failed or attempt marker.
func TestConvertJob_TransientHandlerIONoFailedMarker(t *testing.T) {
	const hubID = "hub-handler-io"
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-x",
		harness: "claude", relPath: ".claude/projects/-w/s1.jsonl",
		raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
	})
	opts := Options{
		Storage:          loc,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &staticLinesExecutor{lines: []string{`{"type":"parsed_offsets","offsets":{}}`, `{"type":"state","state":{}}`}},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
		onStdoutLineHook: func([]byte) error {
			return fmt.Errorf("spool usage_record: %w", errors.New("no space left on device"))
		},
	}
	sum1, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("pass1 fatal err: %v", err)
	}
	if sum1.ParseFailedRuns != 1 {
		t.Fatalf("pass1 ParseFailedRuns = %d, want 1", sum1.ParseFailedRuns)
	}
	fp := l1.FailedMarkerObjectPath(hubID, "p1", "a1", "run-x", "claude-1", 1)
	if ex, _ := loc.Exists(context.Background(), fp); ex {
		t.Fatalf("local work-dir ENOSPC must not write failed marker %s", fp)
	}
	ap := l1.AttemptMarkerObjectPath(hubID, "p1", "a1", "run-x", "claude-1", 1, 1)
	if ex, _ := loc.Exists(context.Background(), ap); ex {
		t.Fatalf("local work-dir ENOSPC must not write attempt marker %s", ap)
	}
}

// TestConvertJob_ATIFBuildIOErrorNeverCompletesDegraded verifies that a local
// I/O error during buildAndValidateATIFToFile fails the run as transient
// (writing neither a completion marker nor a failed marker) rather than
// completing a release with a degraded session.
func TestConvertJob_ATIFBuildIOErrorNeverCompletesDegraded(t *testing.T) {
	sa := &sessionAccum{
		Meta: telemetrycontract.SessionMeta{
			SessionID:          "s1",
			NativeRelativePath: ".claude/projects/-w/s1.jsonl",
			Agent:              telemetrycontract.ATIFAgent{Name: "claude", Version: "2.1.0"},
		},
		StepsFile: filepath.Join(t.TempDir(), "nonexistent-steps.jsonl"),
		StepCount: 1,
	}
	attr := l1.RunAttribution{
		HubID: "h1", OriginHubID: "h1", ProjectID: "p1", AgentID: "a1", RunID: "r1",
		Harness: "claude",
	}
	err := buildAndValidateATIFToFile(sa, attr, "claude-1", filepath.Join(t.TempDir(), "out.atif.json.gz"))
	if err == nil {
		t.Fatal("expected I/O error opening nonexistent steps file")
	}
	var valErr *atifValidationError
	if errors.As(err, &valErr) {
		t.Fatalf("local I/O error must NOT be classified as atifValidationError: %v", err)
	}
}

// TestConvertJob_ReconvertDifferentBinaryVersion verifies that completion
// marker bytes depend only on the snapshot and parser_version (no
// converter_version field), so reconverting an unchanged snapshot with a
// different binary version verifies with 0 writes and writes no failed marker.
func TestConvertJob_ReconvertDifferentBinaryVersion(t *testing.T) {
	const hubID = "hub-reconv-ver"
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-x",
		harness: "claude", relPath: ".claude/projects/-w/s1.jsonl",
		raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
	})
	base := Options{
		Storage:          loc,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
		ConverterVersion: "v-a",
	}
	sum1, err := Run(context.Background(), base)
	if err != nil || sum1.ConvertedRuns != 1 {
		t.Fatalf("pass1 failed: err=%v sum=%+v", err, sum1)
	}
	markerBytes := readAllObject(t, loc, sum1.Runs[0].MarkerPath)
	if strings.Contains(string(markerBytes), "converter_version") {
		t.Fatalf("completion marker must not contain converter_version: %s", markerBytes)
	}

	reconv := base
	reconv.ConverterVersion = "v-b"
	reconv.Reconvert = true
	sum2, err := Run(context.Background(), reconv)
	if err != nil {
		t.Fatalf("pass2 fatal err: %v", err)
	}
	if sum2.ConvertedRuns != 1 || sum2.ParseFailedRuns != 0 || sum2.Runs[0].ObjectsWritten != 0 {
		t.Fatalf("reconvert with different binary version failed: %+v", sum2)
	}
	fp := l1.FailedMarkerObjectPath(hubID, "p1", "a1", "run-x", "claude-1", 1)
	if ex, _ := loc.Exists(context.Background(), fp); ex {
		t.Fatalf("failed marker must not exist next to completion marker %s", fp)
	}
}

// TestConvertJob_DiscoveryZeroPerRunExistsCalls verifies that marker checks
// come from a single ATIF prefix listing, never per-run Exists/HEAD calls.
func TestConvertJob_DiscoveryZeroPerRunExistsCalls(t *testing.T) {
	const hubID = "hub-zero-head"
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "p1", agentID: fmt.Sprintf("a%d", i), runID: fmt.Sprintf("run-%d", i),
			harness: "claude", relPath: ".claude/projects/-w/s1.jsonl",
			raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
		})
	}
	cs := &existsCountingStorage{Storage: loc}
	opts := Options{
		Storage:          cs,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	}
	if sum1, err := Run(context.Background(), opts); err != nil || sum1.ConvertedRuns != 5 {
		t.Fatalf("pass1 failed: err=%v sum=%+v", err, sum1)
	}

	cs.existsCalls.Store(0)
	sum2, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("pass2 fatal err: %v", err)
	}
	if sum2.SkippedRuns != 5 || sum2.ConvertedRuns != 0 {
		t.Fatalf("pass2 expected 5 skipped, got %+v", sum2)
	}
	if got := cs.existsCalls.Load(); got != 0 {
		t.Fatalf("pass2 issued %d Exists/HEAD calls, want 0 (must use ATIF prefix listing)", got)
	}
}

// TestConvertJob_IdempotentUploadRetriesTransientErrors verifies that
// transient 503 upload errors retry with backoff and succeed without failing
// the run.
func TestConvertJob_IdempotentUploadRetriesTransientErrors(t *testing.T) {
	origDelay := uploadRetryBaseDelay
	uploadRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { uploadRetryBaseDelay = origDelay })

	const hubID = "hub-retry-up"
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-retry",
		harness: "claude", relPath: ".claude/projects/-w/s1.jsonl",
		raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
	})
	flakyUp := &flakyUploadStorage{
		Storage:       loc,
		failFirstN:    2,
		failErr:       &googleapi.Error{Code: http.StatusServiceUnavailable, Message: "transient 503"},
		matchContains: "/analytics/v1/usage_records/",
	}
	sum, err := Run(context.Background(), Options{
		Storage:          flakyUp,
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
	if sum.ConvertedRuns != 1 || sum.ExitCode() != ExitCodeOK {
		t.Fatalf("expected upload retry to succeed, got %+v", sum)
	}
	if flakyUp.attempts.Load() < 3 {
		t.Fatalf("expected >= 3 upload attempts on flaky chunk, got %d", flakyUp.attempts.Load())
	}
}

// TestConvertJob_SessionKeyCollisionPreservesTierA verifies that two sessions
// mapping to the same session_key (e.g. a session without session_meta whose
// session_id equals another session's native_relative_path) degrade only the
// colliding session to index-only instead of failing the whole run.
func TestConvertJob_SessionKeyCollisionPreservesTierA(t *testing.T) {
	const hubID = "hub-sk-collide"
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-w/s1.jsonl"
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-collide",
		harness: "claude", relPath: relPath,
		raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
	})
	step := func(sid, msg string) string {
		return fmt.Sprintf(`{"type":"atif_step","session_id":%q,"step":{"step_id":1,"source":"user","message":%q}}`, sid, msg)
	}
	usage := `{"type":"usage_record","session_id":"A","dedupe_key":"claude:k1:r1","native_request_id_raw":"r1","event_ts":"2026-11-26T09:59:00Z","model":"claude-sonnet-4-6","status":"ok","calls":1,"input":1,"output":1,"token_status":"reported"}`
	sum, err := Run(context.Background(), Options{
		Storage:   loc,
		HubID:     hubID,
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor: &staticLinesExecutor{lines: []string{
			usage,
			step("A", "a"),
			fmt.Sprintf(`{"type":"session_meta","session_id":"A","native_relative_path":%q,"agent":{"name":"claude","version":"2.1.296"},"is_subagent":false}`, relPath),
			step(relPath, "b"),
			`{"type":"parsed_offsets","offsets":{}}`,
			`{"type":"state","state":{}}`,
		}},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run fatal err: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 0 || sum.Runs[0].UsageRecordCount != 1 {
		t.Fatalf("expected converted preserving Tier A usage, got %+v", sum)
	}
	var marker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, sum.Runs[0].MarkerPath), &marker); err != nil {
		t.Fatalf("unmarshal marker: %v", err)
	}
	if len(marker.Sessions) != 2 {
		t.Fatalf("expected 2 sessions in index, got %+v", marker.Sessions)
	}
	wantFirstKey := l1.SessionKey(relPath)
	wantSecondKey := l1.SessionKeyWithSessionID(relPath, marker.Sessions[1].SessionID)
	seenPaths := map[string]bool{}
	for i, s := range marker.Sessions {
		if s.ATIFObject == nil || *s.ATIFObject == "" {
			t.Fatalf("session %d (%q) missing ATIFObject (contract-v3 §G must preserve colliding sessions): %+v", i, s.SessionID, s)
		}
		if seenPaths[*s.ATIFObject] {
			t.Fatalf("duplicate ATIFObject %q across colliding sessions", *s.ATIFObject)
		}
		seenPaths[*s.ATIFObject] = true
		wantKey := wantFirstKey
		if i == 1 {
			wantKey = wantSecondKey
		}
		if !strings.Contains(*s.ATIFObject, "/"+wantKey+".p") {
			t.Errorf("session %d (%q) ATIFObject = %q, want session_key %q", i, s.SessionID, *s.ATIFObject, wantKey)
		}
		if len(readAllObject(t, loc, *s.ATIFObject)) == 0 {
			t.Errorf("session %d ATIFObject %q is empty", i, *s.ATIFObject)
		}
	}
}

// TestConvertJob_UntilUsesManifestCommittedAtNotObjectCreated verifies that
// --until does not drop runs whose object Created time is newer than --until
// (e.g. after a bucket copy/migration) when manifest committed_at <= --until.
func TestConvertJob_UntilUsesManifestCommittedAtNotObjectCreated(t *testing.T) {
	const hubID = "hub-until"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	tMigrated := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	tNow := time.Date(2026, 11, 26, 14, 0, 0, 0, time.UTC)
	until := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)

	obj := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-migrated",
		harness: "claude", relPath: ".claude/projects/-w/s1.jsonl",
		raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
	})
	manFull := filepath.Join(rootDir, filepath.FromSlash(telemetrycontract.TrajectoryRawManifestPath(obj)))
	if err := os.Chtimes(manFull, tMigrated, tMigrated); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	sum, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		Until:            &until,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tNow },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run fatal err: %v", err)
	}
	if sum.ConvertedRuns != 1 {
		t.Fatalf("migrated run with committed_at <= --until must convert, got %+v", sum)
	}
}

// TestConvertJob_MalformedPathRunCountsFullSeq verifies that a run mixing
// valid and malformed raw segment paths counts ALL manifest-backed segments
// into InventorySeq.
func TestConvertJob_MalformedPathRunCountsFullSeq(t *testing.T) {
	const hubID = "hub-malformed-seq"
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	// Two valid segments + one malformed segment in the same run -> seq=3.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-mix",
		harness: "claude", relPath: ".claude/projects/-w/s1.jsonl", generation: 0, byteStart: 0,
		raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-mix",
		harness: "claude", relPath: ".claude/projects/-w/s2.jsonl", generation: 0, byteStart: 0,
		raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
	})
	zero := int64(0)
	badObj := hubID + "/trajectories/v1/raw/project=p1/agent=a1/run=run-mix/claude/not-a-valid-segment.seg.gz"
	_, _ = loc.Upload(context.Background(), badObj, bytes.NewReader([]byte("x")), storage.UploadOptions{IfGenerationMatch: &zero})
	_, _ = loc.Upload(context.Background(), badObj+".manifest.json", bytes.NewReader([]byte("{}")), storage.UploadOptions{IfGenerationMatch: &zero})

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
	if sum.ParseFailedRuns != 1 || sum.Runs[0].InventorySeq != 3 {
		t.Fatalf("expected parse_failed with InventorySeq=3, got %+v", sum.Runs)
	}
	wantFailed := l1.FailedMarkerObjectPath(hubID, "p1", "a1", "run-mix", "claude-1", 3)
	if sum.Runs[0].MarkerPath != wantFailed {
		t.Fatalf("MarkerPath = %q, want %q", sum.Runs[0].MarkerPath, wantFailed)
	}
}

// TestConvertJob_SessionIDCapAndMaxSessionsPerRun verifies contract-v3 §F's
// 256-byte session_id hashing and per-run session count cap (degrading extra
// sessions to index-only with a counted reason).
func TestConvertJob_SessionIDCapAndMaxSessionsPerRun(t *testing.T) {
	const hubID = "hub-sess-caps"
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-caps",
		harness: "claude", relPath: ".claude/projects/-w/s1.jsonl",
		raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
	})

	longPrefix := strings.Repeat("L", 4096)
	exec := &funcExecutor{
		fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
			// Emit 5 distinct 4 KiB session IDs with MaxSessionsPerRun=3:
			// first 3 get hashed to h:<32-hex> and emit ATIF; sessions 4 and 5
			// degrade to index-only with "session count exceeds 3 per-run cap".
			for i := 0; i < 5; i++ {
				sid := fmt.Sprintf("S%04d-%s", i, longPrefix)
				rel := fmt.Sprintf(".claude/projects/-w/s-%d.jsonl", i)
				if err := req.OnStdoutLine([]byte(fmt.Sprintf(
					`{"type":"atif_step","session_id":%q,"step":{"step_id":1,"source":"user","message":"hi"}}`, sid,
				))); err != nil {
					return nil, err
				}
				if err := req.OnStdoutLine([]byte(fmt.Sprintf(
					`{"type":"session_meta","session_id":%q,"native_relative_path":%q,"agent":{"name":"claude","version":"2.1.0"},"is_subagent":false}`, sid, rel,
				))); err != nil {
					return nil, err
				}
			}
			_ = req.OnStdoutLine([]byte(`{"type":"parsed_offsets","offsets":{}}`))
			_ = req.OnStdoutLine([]byte(`{"type":"state","state":{}}`))
			return &trajectory.NormalizeExecResult{ExitCode: 0}, nil
		},
	}

	sum, err := Run(context.Background(), Options{
		Storage:           loc,
		HubID:             hubID,
		Settle:            time.Hour,
		SettleSet:         true,
		MaxSessionsPerRun: 3,
		Now:               func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:          exec,
		ConverterCommand:  func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil || sum.ConvertedRuns != 1 {
		t.Fatalf("Run failed: err=%v sum=%+v", err, sum)
	}
	var marker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, sum.Runs[0].MarkerPath), &marker); err != nil {
		t.Fatalf("unmarshal marker: %v", err)
	}
	if len(marker.Sessions) != 5 {
		t.Fatalf("marker sessions = %d, want 5", len(marker.Sessions))
	}
	var atifCount, cappedCount int
	for _, s := range marker.Sessions {
		if !strings.HasPrefix(s.SessionID, "h:") || len(s.SessionID) > MaxSessionIDBytes {
			t.Errorf("expected hashed session_id <= 256 B with h: prefix, got len=%d %q", len(s.SessionID), s.SessionID)
		}
		if s.ATIFObject != nil {
			atifCount++
		} else if strings.Contains(s.FirstError, "session count exceeds 3 per-run cap") {
			cappedCount++
		}
	}
	if atifCount != 3 || cappedCount != 2 {
		t.Fatalf("atifCount=%d cappedCount=%d, want 3/2", atifCount, cappedCount)
	}
}

// TestConvertJob_SingleRunChildCrashIsolated verifies process-per-run
// isolation when a `--single-run` child is SIGKILL'd (simulated OOM): the
// parent writes attempt.p*.n1.json for run 1 and converts run 2 cleanly.
func TestConvertJob_SingleRunChildCrashIsolated(t *testing.T) {
	const hubID = "hub-child-crash"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	for _, runID := range []string{"run-1-oom", "run-2-ok"} {
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "p1", agentID: "a1", runID: runID,
			harness: "claude", relPath: ".claude/projects/-w/s1.jsonl",
			raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
		})
	}

	childExec := &funcExecutor{
		fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
			var in SingleRunInput
			if err := json.Unmarshal(req.Input, &in); err != nil {
				return nil, err
			}
			if in.Candidate.Key.RunID == "run-1-oom" {
				return &trajectory.NormalizeExecResult{
					ExitCode:     -1,
					Signal:       "killed",
					PeakRSSBytes: 512 << 20,
				}, nil
			}
			res := SingleRunResult{
				Outcome: RunOutcome{
					ProjectID:        "p1",
					AgentID:          "a1",
					RunID:            "run-2-ok",
					Harness:          "claude",
					ParserVersion:    "claude-1",
					InventorySeq:     1,
					Status:           RunStatusConverted,
					UsageRecordCount: 1,
					SessionCount:     1,
				},
			}
			b, _ := json.Marshal(res)
			return &trajectory.NormalizeExecResult{
				ExitCode:     0,
				StdoutLines:  [][]byte{b},
				PeakRSSBytes: 32 << 20,
			}, nil
		},
	}

	sum, err := Run(context.Background(), Options{
		StorageURL:        "file://" + filepath.Join(rootDir, hubID),
		Settle:            time.Hour,
		SettleSet:         true,
		Now:               func() time.Time { return tCommit.Add(4 * time.Hour) },
		SingleRunExecutor: childExec,
		SelfExe:           "/fake/sciontool",
	})
	if err != nil {
		t.Fatalf("Run fatal err: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 1 || sum.ExitCode() != ExitCodeParseFailed {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if sum.Runs[0].RunID != "run-1-oom" || !strings.HasPrefix(filepath.Base(sum.Runs[0].MarkerPath), "attempt.p") {
		t.Fatalf("run-1-oom expected attempt marker, got %+v", sum.Runs[0])
	}
	if sum.Runs[1].RunID != "run-2-ok" || sum.Runs[1].Status != RunStatusConverted || sum.Runs[1].ChildPeakRSSBytes != 32<<20 {
		t.Fatalf("run-2-ok expected converted with ChildPeakRSSBytes=32MiB, got %+v", sum.Runs[1])
	}
}

// TestConvertJob_DeterministicMarkerBytesUnderMultiKeyValidationFailures
// converts the same snapshot 30 times into fresh storage where converter
// output contains multi-key validation failures (usage_record with 2+
// dimension keys and 2+ disallowed keys, atif_step with 8 disallowed envelope
// keys, and a separate failed-marker case with multi-key disallowed
// session_meta.agent fields), asserting 30/30 byte-identical markers and
// identical stripped_dimensions.
func TestConvertJob_DeterministicMarkerBytesUnderMultiKeyValidationFailures(t *testing.T) {
	const (
		hubID = "hub-det-multikey"
		runs  = 30
	)
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-w/s1.jsonl"

	t.Run("completion marker with multi-key usage_record and atif_step failures", func(t *testing.T) {
		lines := []string{
			// Valid usage_record with 2 stripped dimensions.
			`{"type":"usage_record","hub_id":"evil","project_id":"evil-p","session_id":"s1","native_request_id_raw":"r1","dedupe_key":"claude:m1:r1","event_ts":"2026-11-26T09:59:00Z","model":"claude-sonnet-4-6","status":"ok","calls":1,"input":10,"output":5,"token_status":"reported"}`,
			// Invalid usage_record with 2+ dimension keys AND 4 disallowed keys.
			`{"type":"usage_record","hub_id":"evil","agent_id":"evil-a","zz8":1,"zz3":2,"zz1":3,"zz6":4,"session_id":"s1","native_request_id_raw":"r2","dedupe_key":"claude:m2:r2","event_ts":"2026-11-26T09:59:01Z","model":"claude-sonnet-4-6","status":"ok","calls":1,"input":10,"output":5,"token_status":"reported"}`,
			// Invalid atif_step with 8 disallowed envelope keys.
			`{"type":"atif_step","session_id":"s1","zz8":1,"zz7":2,"zz6":3,"zz5":4,"zz4":5,"zz3":6,"zz2":7,"zz1":8,"step":{"step_id":1,"source":"user","message":"hi"}}`,
			fmt.Sprintf(`{"type":"session_meta","session_id":"s1","native_relative_path":%q,"agent":{"name":"claude","version":"2.1.0"},"is_subagent":false}`, relPath),
			`{"type":"parsed_offsets","offsets":{}}`,
			`{"type":"state","state":{}}`,
		}

		var wantMarker []byte
		var wantStripped int
		for i := 0; i < runs; i++ {
			loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("NewLocal: %v", err)
			}
			writeRawSegment(t, loc, testSegmentSpec{
				hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-det",
				harness: "claude", relPath: relPath,
				raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
			})
			sum, err := Run(context.Background(), Options{
				Storage:          loc,
				HubID:            hubID,
				Settle:           time.Hour,
				SettleSet:        true,
				Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
				Executor:         &staticLinesExecutor{lines: lines},
				ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
			})
			if err != nil || sum.ConvertedRuns != 1 {
				t.Fatalf("iter %d: Run failed: err=%v sum=%+v", i, err, sum)
			}
			gotMarker := readAllObject(t, loc, sum.Runs[0].MarkerPath)
			if i == 0 {
				wantMarker = gotMarker
				wantStripped = sum.Runs[0].StrippedDimensions
				if wantStripped != 2 {
					t.Fatalf("StrippedDimensions = %d, want 2", wantStripped)
				}
			} else {
				if !bytes.Equal(gotMarker, wantMarker) {
					t.Fatalf("iter %d: completion marker bytes diverged:\ngot:  %s\nwant: %s", i, gotMarker, wantMarker)
				}
				if sum.Runs[0].StrippedDimensions != wantStripped {
					t.Fatalf("iter %d: StrippedDimensions = %d, want %d", i, sum.Runs[0].StrippedDimensions, wantStripped)
				}
			}
		}
	})

	t.Run("failed marker with multi-key session_meta agent failure", func(t *testing.T) {
		lines := []string{
			fmt.Sprintf(`{"type":"session_meta","session_id":"s1","native_relative_path":%q,"agent":{"name":"claude","zz9":1,"zz4":2,"zz1":3,"zz6":4},"is_subagent":false}`, relPath),
			`{"type":"parsed_offsets","offsets":{}}`,
			`{"type":"state","state":{}}`,
		}

		var wantFailed []byte
		for i := 0; i < runs; i++ {
			loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("NewLocal: %v", err)
			}
			writeRawSegment(t, loc, testSegmentSpec{
				hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-det-fail",
				harness: "claude", relPath: relPath,
				raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
			})
			sum, err := Run(context.Background(), Options{
				Storage:          loc,
				HubID:            hubID,
				Settle:           time.Hour,
				SettleSet:        true,
				Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
				Executor:         &staticLinesExecutor{lines: lines},
				ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
			})
			if err != nil || sum.ParseFailedRuns != 1 {
				t.Fatalf("iter %d: Run unexpected: err=%v sum=%+v", i, err, sum)
			}
			gotFailed := readAllObject(t, loc, sum.Runs[0].MarkerPath)
			if i == 0 {
				wantFailed = gotFailed
			} else if !bytes.Equal(gotFailed, wantFailed) {
				t.Fatalf("iter %d: failed marker bytes diverged:\ngot:  %s\nwant: %s", i, gotFailed, wantFailed)
			}
		}
	})
}

// TestConvertJob_SingleRunChildLimitsAndTimeoutMargin verifies that the
// `--single-run` child receives RLIMIT_AS 6144 MiB (>= converter 4096 MiB),
// wall-clock timeout = converter timeout + I/O margin, and RLIMIT_CPU =
// converter CPU + I/O margin.
func TestConvertJob_SingleRunChildLimitsAndTimeoutMargin(t *testing.T) {
	const hubID = "hub-child-limits"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-lim",
		harness: "claude", relPath: ".claude/projects/-w/s1.jsonl",
		raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
	})

	var gotReq trajectory.NormalizeExecRequest
	childExec := &funcExecutor{
		fn: func(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
			gotReq = req
			b, _ := json.Marshal(SingleRunResult{
				Outcome: RunOutcome{
					ProjectID: "p1", AgentID: "a1", RunID: "run-lim",
					Harness: "claude", ParserVersion: "claude-1", InventorySeq: 1,
					Status: RunStatusConverted,
				},
			})
			return &trajectory.NormalizeExecResult{ExitCode: 0, StdoutLines: [][]byte{b}}, nil
		},
	}

	sum, err := Run(context.Background(), Options{
		StorageURL:        "file://" + filepath.Join(rootDir, hubID),
		Settle:            time.Hour,
		SettleSet:         true,
		Now:               func() time.Time { return tCommit.Add(4 * time.Hour) },
		SingleRunExecutor: childExec,
		SelfExe:           "/fake/sciontool",
	})
	if err != nil || sum.ConvertedRuns != 1 {
		t.Fatalf("Run failed: err=%v sum=%+v", err, sum)
	}
	if gotReq.Limits.MaxAddressSpaceMiB != DefaultSingleRunMaxAddressSpaceMiB || gotReq.Limits.MaxAddressSpaceMiB < DefaultConverterMaxAddressSpaceMiB {
		t.Errorf("child RLIMIT_AS = %d MiB, want %d MiB (>= converter %d MiB)",
			gotReq.Limits.MaxAddressSpaceMiB, DefaultSingleRunMaxAddressSpaceMiB, DefaultConverterMaxAddressSpaceMiB)
	}
	wantTimeout := DefaultConverterTimeout + DefaultSingleRunTimeoutMargin
	if gotReq.Timeout != wantTimeout {
		t.Errorf("child timeout = %s, want %s (converter %s + margin %s)",
			gotReq.Timeout, wantTimeout, DefaultConverterTimeout, DefaultSingleRunTimeoutMargin)
	}
	wantCPU := DefaultConverterCPUSeconds + DefaultSingleRunCPUMarginSeconds
	if gotReq.Limits.CPUSeconds != wantCPU {
		t.Errorf("child CPUSeconds = %d, want %d (converter %d + margin %d)",
			gotReq.Limits.CPUSeconds, wantCPU, DefaultConverterCPUSeconds, DefaultSingleRunCPUMarginSeconds)
	}
}

// TestClassifyRunFailure_DeterministicLocalErrors verifies explicit
// classification of bufio.ErrTooLong (permanent) while unknown errors remain
// transient.
func TestClassifyRunFailure_DeterministicLocalErrors(t *testing.T) {
	if kind, class := classifyRunFailure(fmt.Errorf("read usage spool: %w", bufio.ErrTooLong)); kind != FailureKindPermanent || class != FailureClassProtocolError {
		t.Errorf("bufio.ErrTooLong classified as (%q, %q), want (%q, %q)", kind, class, FailureKindPermanent, FailureClassProtocolError)
	}
	if kind, class := classifyRunFailure(errors.New("some unknown local error")); kind != FailureKindTransient || class != "" {
		t.Errorf("unknown error classified as (%q, %q), want (%q, \"\")", kind, class, FailureKindTransient)
	}
}

type midStreamErrStorage struct {
	storage.Storage
	substr string
	n      int
}

type errAfterReader struct {
	r   io.ReadCloser
	n   int
	err error
}

func (e *errAfterReader) Read(p []byte) (int, error) {
	if e.n <= 0 {
		return 0, e.err
	}
	if len(p) > e.n {
		p = p[:e.n]
	}
	k, err := e.r.Read(p)
	e.n -= k
	return k, err
}

func (e *errAfterReader) Close() error { return e.r.Close() }

func (s *midStreamErrStorage) Download(ctx context.Context, p string) (io.ReadCloser, *storage.Object, error) {
	rc, o, err := s.Storage.Download(ctx, p)
	if err != nil || !strings.Contains(p, s.substr) || !strings.HasSuffix(p, ".seg.gz") || s.n == 0 {
		return rc, o, err
	}
	s.n--
	return &errAfterReader{r: rc, n: 12, err: &googleapi.Error{Code: http.StatusServiceUnavailable, Message: "backend 503 mid-body"}}, o, nil
}

type existsCountingStorage struct {
	storage.Storage
	existsCalls atomic.Int64
}

func (s *existsCountingStorage) Exists(ctx context.Context, objectPath string) (bool, error) {
	s.existsCalls.Add(1)
	return s.Storage.Exists(ctx, objectPath)
}

type flakyUploadStorage struct {
	storage.Storage
	mu            sync.Mutex
	failFirstN    int
	failErr       error
	matchContains string
	attempts      atomic.Int64
}

func (s *flakyUploadStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	if strings.Contains(objectPath, s.matchContains) {
		n := s.attempts.Add(1)
		s.mu.Lock()
		shouldFail := int(n) <= s.failFirstN
		s.mu.Unlock()
		if shouldFail {
			return nil, s.failErr
		}
	}
	return s.Storage.Upload(ctx, objectPath, reader, opts)
}
