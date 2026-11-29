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

//go:build unix

package convjob

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

// TestRealClaudeConverterSubprocessEndToEnd runs the real
// `sciontool internal trajectory-convert --harness claude --parser-version claude-1`
// binary inside the real SandboxExecutor (`sciontool internal normalize-exec`
// rlimit shim + scrubbed environment + GOMEMLIMIT ExtraEnv + OnStdoutLine
// streaming) over real synthetic Claude JSONL fixtures stored in LocalStorage,
// including:
//   - a multi-segment clean session (sess-alpha.jsonl)
//   - a session with a mid-file malformed native JSONL line (sess-beta.jsonl)
//   - a zero-step session containing only malformed lines (sess-broken.jsonl)
//
// Validates every emitted ATIF object against the ATIF-v1.8 JSON Schema +
// Harbor strict ParseTrajectory semantics, verifies session_meta.stats.parse_error
// propagation and zero-step atif_object:null handling, verifies stamped L1
// usage records, PeakRSSBytes > 0, and byte-identical --reconvert idempotency.
func TestRealClaudeConverterSubprocessEndToEnd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("AllowCurrentNonRoot requires non-root euid; root drop is covered in pkg/sciontool/trajectory")
	}

	binDir := t.TempDir()
	sciontoolBin := filepath.Join(binDir, "sciontool")
	buildTool := exec.Command("go", "build", "-buildvcs=false", "-o", sciontoolBin, "../../../cmd/sciontool")
	if out, err := buildTool.CombinedOutput(); err != nil {
		t.Fatalf("build sciontool: %v\n%s", err, out)
	}

	alphaBytes, err := os.ReadFile(filepath.Join("..", "convert", "claude", "testdata", "sess-alpha.jsonl"))
	if err != nil {
		t.Fatalf("read sess-alpha.jsonl fixture: %v", err)
	}
	betaBytes, err := os.ReadFile(filepath.Join("..", "convert", "claude", "testdata", "sess-beta.jsonl"))
	if err != nil {
		t.Fatalf("read sess-beta.jsonl fixture: %v", err)
	}
	// Inject a mid-file malformed native line into sess-beta.jsonl (R1).
	betaWithMalformed := append([]byte(`{"type":"assistant","message": BROKEN}`+"\n"), betaBytes...)
	// Dedicated session with ONLY malformed lines (zero-step session, R1).
	onlyBroken := []byte("not-json-line-1\n{\"broken\":\n")

	// Split sess-alpha.jsonl into two contiguous segments to exercise reassembly.
	splitIdx := bytes.IndexByte(alphaBytes, '\n') + 1
	if splitIdx <= 0 || splitIdx >= len(alphaBytes) {
		t.Fatalf("unexpected sess-alpha.jsonl split index %d (len %d)", splitIdx, len(alphaBytes))
	}

	const hubID = "hub-real-claude"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	const alphaRel = ".claude/projects/-workspace/sess-alpha.jsonl"
	const betaRel = ".claude/projects/-workspace/sess-beta.jsonl"
	const brokenRel = ".claude/projects/-workspace/sess-broken.jsonl"

	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-real", agentID: "agent-real", runID: "run-real",
		harness: "claude", relPath: alphaRel, generation: 0, byteStart: 0,
		raw: alphaBytes[:splitIdx], committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-real", agentID: "agent-real", runID: "run-real",
		harness: "claude", relPath: alphaRel, generation: 0, byteStart: int64(splitIdx),
		raw: alphaBytes[splitIdx:], committedAt: tCommit.Add(2 * time.Minute), v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-real", agentID: "agent-real", runID: "run-real",
		harness: "claude", relPath: betaRel, generation: 0, byteStart: 0,
		raw: betaWithMalformed, committedAt: tCommit.Add(5 * time.Minute), v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-real", agentID: "agent-real", runID: "run-real",
		harness: "claude", relPath: brokenRel, generation: 0, byteStart: 0,
		raw: onlyBroken, committedAt: tCommit.Add(6 * time.Minute), v2: true,
	})

	sbExec, err := trajectory.NewSandboxExecutor(trajectory.SandboxExecutorConfig{
		HomeDir:             t.TempDir(),
		AllowCurrentNonRoot: true,
		SelfExe:             sciontoolBin,
	})
	if err != nil {
		t.Fatalf("NewSandboxExecutor: %v", err)
	}

	opts := Options{
		StorageURL: "file://" + filepath.Join(rootDir, hubID),
		Settle:     time.Hour,
		SettleSet:  true,
		Now:        func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:   sbExec,
		ConverterCommand: func(harness, pv string) ([]string, error) {
			return []string{sciontoolBin, "internal", "trajectory-convert", "--harness", harness, "--parser-version", pv}, nil
		},
		ConverterVersion: "e2e-real",
	}

	sum, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run with real claude converter: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ExitCode() != ExitCodeOK {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	runOut := sum.Runs[0]
	if runOut.InventorySeq != 4 || runOut.SessionCount != 3 || runOut.UsageRecordCount == 0 {
		t.Fatalf("unexpected run outcome: %+v", runOut)
	}
	if runOut.PeakRSSBytes <= 0 {
		t.Errorf("PeakRSSBytes = %d, want > 0 from real sandbox subprocess", runOut.PeakRSSBytes)
	}

	// Verify completion marker and validate every ATIF output against ATIF-v1.8
	// JSON Schema + Harbor strict ParseTrajectory semantics.
	markerPath := l1.CompletionMarkerObjectPath(hubID, "proj-real", "agent-real", "run-real", "claude-1", 4)
	markerRaw := readAllObject(t, loc, markerPath)
	var marker l1.SessionIndex
	if err := json.Unmarshal(markerRaw, &marker); err != nil {
		t.Fatalf("unmarshal completion marker: %v", err)
	}
	if len(marker.Sessions) != 3 || marker.AttributionIncomplete {
		t.Fatalf("unexpected marker: %+v", marker)
	}

	byRel := make(map[string]l1.SessionIndexEntry, len(marker.Sessions))
	for _, s := range marker.Sessions {
		byRel[s.NativeRelativePath] = s
	}

	// 1. Good sessions: alpha (0 errors) and beta (1 converter parse error).
	for _, rel := range []string{alphaRel, betaRel} {
		sess, ok := byRel[rel]
		if !ok {
			t.Fatalf("missing session entry for %s", rel)
		}
		if sess.StepCount == 0 || sess.ATIFObject == nil || *sess.ATIFObject == "" {
			t.Fatalf("expected non-empty ATIF for %s, got %+v", rel, sess)
		}
		if sess.NormalizeStatus != telemetrycontract.NormalizeStatusOK {
			t.Errorf("%s normalize_status = %q, want ok", rel, sess.NormalizeStatus)
		}
		if rel == betaRel && (sess.ParseErrorCount != 1 || sess.FirstError == "") {
			t.Errorf("beta session expected ParseErrorCount=1 with FirstError, got %+v", sess)
		}
		atifJSON := gunzipBytes(t, readAllObject(t, loc, *sess.ATIFObject))
		if err := v1_8.ValidateTrajectoryJSON(atifJSON); err != nil {
			t.Errorf("ATIF %s failed JSON Schema validation: %v", *sess.ATIFObject, err)
		}
		parsedTraj, err := v1_8.ParseTrajectory(atifJSON)
		if err != nil {
			t.Errorf("ATIF %s failed strict ParseTrajectory: %v", *sess.ATIFObject, err)
		} else if len(parsedTraj.Steps) != sess.StepCount {
			t.Errorf("ATIF %s step count = %d, marker says %d", *sess.ATIFObject, len(parsedTraj.Steps), sess.StepCount)
		}
		if parsedTraj != nil {
			scionMeta, ok := parsedTraj.Agent.Extra["scion"].(map[string]any)
			if !ok || scionMeta["hub_id"] != hubID || scionMeta["parser_version"] != "claude-1" {
				t.Errorf("ATIF %s missing stamped agent.extra.scion: %+v", *sess.ATIFObject, parsedTraj.Agent.Extra)
			}
		}
	}

	// 2. Zero-step broken session: step_count=0, atif_object=null, no ATIF file in storage.
	brokenSess, ok := byRel[brokenRel]
	if !ok {
		t.Fatalf("missing session entry for %s", brokenRel)
	}
	if brokenSess.StepCount != 0 || brokenSess.ATIFObject != nil || brokenSess.ParseErrorCount != 2 || brokenSess.FirstError == "" {
		t.Fatalf("unexpected broken session entry: %+v", brokenSess)
	}
	if brokenSess.NormalizeStatus != telemetrycontract.NormalizeStatusParseFailed {
		t.Errorf("broken session normalize_status = %q, want parse_failed", brokenSess.NormalizeStatus)
	}
	if !strings.Contains(string(markerRaw), `"atif_object":null`) {
		t.Errorf("expected atif_object:null in marker JSON: %s", markerRaw)
	}
	brokenATIFPath := l1.ATIFObjectPath(
		hubID, "proj-real", "agent-real", "run-real", l1.SessionKey(brokenRel),
		"claude-1", 4, telemetrycontract.ATIFFileFormatJSON, telemetrycontract.TrajectoryContentEncodingGzip,
	)
	if exists, err := loc.Exists(context.Background(), brokenATIFPath); err != nil || exists {
		t.Errorf("zero-step session must not write ATIF object %s (exists=%v err=%v)", brokenATIFPath, exists, err)
	}

	// Verify run_inventory + usage_records chunk contents and rid1 hashing.
	invPath := l1.RunInventoryObjectPath(hubID, "2026-11-26", "proj-real", "agent-real", "run-real", "claude-1", 4)
	var inv telemetrycontract.RunInventory
	if err := json.Unmarshal(readAllObject(t, loc, invPath), &inv); err != nil {
		t.Fatalf("unmarshal run_inventory: %v", err)
	}
	if !inv.Final || len(inv.Chunks) != 1 || inv.Chunks[0].ExpectedRowCount != runOut.UsageRecordCount {
		t.Fatalf("unexpected run_inventory: %+v", inv)
	}

	chunkPath := l1.UsageRecordsObjectPath(hubID, "2026-11-26", "proj-real", "agent-real", "run-real", "claude-1", 4, inv.Chunks[0].ChunkID)
	usageRaw := gunzipBytes(t, readAllObject(t, loc, chunkPath))
	usageLines := bytes.Split(bytes.TrimSpace(usageRaw), []byte("\n"))
	if len(usageLines) != runOut.UsageRecordCount {
		t.Fatalf("usage line count = %d, want %d", len(usageLines), runOut.UsageRecordCount)
	}
	for i, line := range usageLines {
		if strings.Contains(string(line), "native_request_id_raw") {
			t.Fatalf("usage row %d leaked native_request_id_raw", i)
		}
		var row map[string]any
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatalf("unmarshal usage row %d: %v", i, err)
		}
		if row["hub_id"] != hubID || row["project_id"] != "proj-real" || row["parser_version"] != "claude-1" {
			t.Errorf("usage row %d missing stamped dimensions: %+v", i, row)
		}
		if rid, _ := row["native_request_id"].(string); rid != "" && !strings.HasPrefix(rid, "rid1:") {
			t.Errorf("usage row %d native_request_id = %q, want rid1: prefix", i, rid)
		}
	}

	// Reconvert must verify every object with 0 writes (byte-identical).
	opts.Reconvert = true
	sum2, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Reconvert run failed: %v", err)
	}
	if sum2.ConvertedRuns != 1 || sum2.Runs[0].ObjectsWritten != 0 || sum2.Runs[0].ObjectsVerified != runOut.ObjectsWritten {
		t.Fatalf("Reconvert expected 0 written / %d verified, got %+v", runOut.ObjectsWritten, sum2.Runs[0])
	}
}

// TestStreamingLargeStdoutExceeds64MiB verifies R3: streaming converter stdout
// via SandboxExecutor.OnStdoutLine + MaxStdoutTotalBytes converts a run whose
// stdout exceeds the legacy 64 MiB per-round cap.
func TestStreamingLargeStdoutExceeds64MiB(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("AllowCurrentNonRoot requires non-root euid")
	}

	binDir := t.TempDir()
	sciontoolBin := filepath.Join(binDir, "sciontool")
	buildTool := exec.Command("go", "build", "-buildvcs=false", "-o", sciontoolBin, "../../../cmd/sciontool")
	if out, err := buildTool.CombinedOutput(); err != nil {
		t.Fatalf("build sciontool: %v\n%s", err, out)
	}

	// Fake converter that emits ~66 MiB of valid stdout across two sessions
	// (each ~33 MiB, below the 64 MiB per-session ATIF cap, while total stdout
	// exceeds the legacy 64 MiB per-round total cap).
	bigSrc := filepath.Join(binDir, "bigconv.go")
	const bigCode = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	_, _ = io.ReadAll(os.Stdin)
	w := bufio.NewWriterSize(os.Stdout, 256*1024)
	payload := strings.Repeat("x", 100*1024) // 100 KiB message per step
	for _, sess := range []struct{ id, rel string }{
		{"sess-big-1", ".claude/projects/-workspace/big1.jsonl"},
		{"sess-big-2", ".claude/projects/-workspace/big2.jsonl"},
	} {
		for stepID := 1; stepID <= 340; stepID++ {
			fmt.Fprintf(w, "{\"type\":\"atif_step\",\"session_id\":%q,\"step\":{\"step_id\":%d,\"source\":\"user\",\"message\":%q}}\n", sess.id, stepID, payload)
		}
		meta, _ := json.Marshal(map[string]any{
			"type": "session_meta", "session_id": sess.id, "native_relative_path": sess.rel,
			"agent": map[string]any{"name": "claude", "version": "2.1.0"}, "is_subagent": false,
		})
		_, _ = w.Write(meta)
		_ = w.WriteByte('\n')
	}
	_, _ = w.WriteString("{\"type\":\"parsed_offsets\",\"offsets\":{\".claude/projects/-workspace/big1.jsonl\":10}}\n")
	_, _ = w.WriteString("{\"type\":\"state\",\"state\":{}}\n")
	_ = w.Flush()
}
`
	if err := os.WriteFile(bigSrc, []byte(bigCode), 0o600); err != nil {
		t.Fatalf("write bigconv.go: %v", err)
	}
	bigBin := filepath.Join(binDir, "bigconv")
	buildBig := exec.Command("go", "build", "-buildvcs=false", "-o", bigBin, bigSrc)
	if out, err := buildBig.CombinedOutput(); err != nil {
		t.Fatalf("build bigconv: %v\n%s", err, out)
	}

	const hubID = "hub-big"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-big",
		harness: "claude", relPath: ".claude/projects/-workspace/big1.jsonl",
		generation: 0, byteStart: 0, raw: []byte("{\"ok\":1}\n"),
		committedAt: tCommit, v2: true,
	})

	sbExec, err := trajectory.NewSandboxExecutor(trajectory.SandboxExecutorConfig{
		HomeDir:             t.TempDir(),
		AllowCurrentNonRoot: true,
		SelfExe:             sciontoolBin,
	})
	if err != nil {
		t.Fatalf("NewSandboxExecutor: %v", err)
	}

	sum, err := Run(context.Background(), Options{
		StorageURL:       "file://" + filepath.Join(rootDir, hubID),
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         sbExec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{bigBin}, nil },
		ConverterVersion: "e2e-big",
	})
	if err != nil {
		t.Fatalf("Run big stdout failed: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ExitCode() != ExitCodeOK {
		t.Fatalf("expected big stdout run to convert cleanly, got %+v", sum)
	}
	if sum.Runs[0].SessionCount != 2 || sum.Runs[0].PeakRSSBytes <= 0 {
		t.Fatalf("unexpected big stdout outcome: %+v", sum.Runs[0])
	}
}

// TestRealSandboxExecutor_OnStdoutLinePanicIsolated verifies R2: a panic raised
// inside ProcessLine on os/exec's stdout-copy goroutine under the REAL
// SandboxExecutor + real normalize-exec shim is recovered into a per-run
// parse_failed error without crashing the job process, and the following
// healthy run in the same batch converts cleanly.
func TestRealSandboxExecutor_OnStdoutLinePanicIsolated(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("AllowCurrentNonRoot requires non-root euid")
	}

	binDir := t.TempDir()
	sciontoolBin := filepath.Join(binDir, "sciontool")
	buildTool := exec.Command("go", "build", "-buildvcs=false", "-o", sciontoolBin, "../../../cmd/sciontool")
	if out, err := buildTool.CombinedOutput(); err != nil {
		t.Fatalf("build sciontool: %v\n%s", err, out)
	}

	betaBytes, err := os.ReadFile(filepath.Join("..", "convert", "claude", "testdata", "sess-beta.jsonl"))
	if err != nil {
		t.Fatalf("read sess-beta.jsonl: %v", err)
	}
	panicSessionBytes := bytes.ReplaceAll(betaBytes, []byte("Second session prompt."), []byte("PANIC_TRIGGER_REAL_EXEC"))

	const hubID = "hub-panic-real"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)

	// Run A triggers a panic inside ProcessLine on the real stdout-copy goroutine.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-a-panic",
		harness: "claude", relPath: ".claude/projects/-workspace/sess-beta.jsonl",
		generation: 0, byteStart: 0, raw: panicSessionBytes, committedAt: tCommit, v2: true,
	})
	// Run B is healthy and must convert cleanly in the same batch.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a2", runID: "run-b-ok",
		harness: "claude", relPath: ".claude/projects/-workspace/sess-beta.jsonl",
		generation: 0, byteStart: 0, raw: betaBytes, committedAt: tCommit, v2: true,
	})

	sbExec, err := trajectory.NewSandboxExecutor(trajectory.SandboxExecutorConfig{
		HomeDir:             t.TempDir(),
		AllowCurrentNonRoot: true,
		SelfExe:             sciontoolBin,
	})
	if err != nil {
		t.Fatalf("NewSandboxExecutor: %v", err)
	}

	sum, err := Run(context.Background(), Options{
		StorageURL: "file://" + filepath.Join(rootDir, hubID),
		Settle:     time.Hour,
		SettleSet:  true,
		Now:        func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:   sbExec,
		ConverterCommand: func(harness, pv string) ([]string, error) {
			return []string{sciontoolBin, "internal", "trajectory-convert", "--harness", harness, "--parser-version", pv}, nil
		},
		onStdoutLineHook: func(line []byte) error {
			if bytes.Contains(line, []byte("PANIC_TRIGGER_REAL_EXEC")) {
				panic("validator panic on real sandbox stdout goroutine")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Run returned fatal error instead of isolating panic: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 1 || sum.ExitCode() != ExitCodeParseFailed {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if sum.Runs[0].RunID != "run-a-panic" || !strings.Contains(sum.Runs[0].Error, "panic while processing converter output") {
		t.Errorf("run-a-panic = %+v, want recovered panic", sum.Runs[0])
	}
	if sum.Runs[1].RunID != "run-b-ok" || sum.Runs[1].Status != RunStatusConverted {
		t.Errorf("run-b-ok = %+v, want converted", sum.Runs[1])
	}
}

// TestRealClaudeConverter_500MBRawPeakRSS is the acceptance measurement test
// for a >= 500 MB raw synthetic Claude transcript converted end-to-end by the
// real `sciontool trajectory convert` CLI, real SandboxExecutor, and real
// Claude Go converter. It verifies that:
//   - total raw input is >= 500 MiB (520 MiB across 9 sessions, including one
//     session exceeding the 64 MiB ATIF accumulation cap that degrades to
//     index-only while keeping all Tier A usage_records);
//   - the parent job process peak RSS (kernel ru_maxrss) stays <= 1 GiB;
//   - the converter subprocess peak RSS stays <= 1 GiB;
//   - peak RSS and wall time are reported in the test log.
func TestRealClaudeConverter_500MBRawPeakRSS(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 500 MB raw scale measurement in -short mode")
	}
	if os.Geteuid() == 0 {
		t.Skip("AllowCurrentNonRoot requires non-root euid")
	}

	binDir := t.TempDir()
	sciontoolBin := filepath.Join(binDir, "sciontool")
	buildTool := exec.Command("go", "build", "-buildvcs=false", "-o", sciontoolBin, "../../../cmd/sciontool")
	if out, err := buildTool.CombinedOutput(); err != nil {
		t.Fatalf("build sciontool: %v\n%s", err, out)
	}

	const (
		hubID          = "hub-scale-500m"
		normalSessions = 8
		targetSegBytes = 14 << 20 // 14 MiB per segment (< 16 MiB per-segment cap)
		segsPerNormal  = 4        // 56 MiB per normal session * 8 = 448 MiB
		segsPerOversz  = 6        // 84 MiB oversized session (> 64 MiB ATIF cap) -> total ~532 MiB
	)

	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)

	// Realistic synthetic Claude user+assistant turn (~32 KiB per turn pair).
	toolResultPayload := strings.Repeat("line of synthetic tool output for scale measurement 0123456789abcdef\n", 450)
	var totalRawBytes int64
	var expectedUsageRows int
	var segSeq int

	writeSyntheticSession := func(sessIdx, numSegs int) {
		sessID := fmt.Sprintf("sess-scale-%02d", sessIdx)
		relPath := fmt.Sprintf(".claude/projects/-workspace/%s.jsonl", sessID)
		var byteStart int64
		turnIdx := 0

		for seg := 0; seg < numSegs; seg++ {
			var rawBuf bytes.Buffer
			rawBuf.Grow(targetSegBytes + 64*1024)
			for rawBuf.Len() < targetSegBytes {
				turnIdx++
				ts := tCommit.Add(time.Duration(turnIdx) * time.Second).Format(time.RFC3339)
				fmt.Fprintf(&rawBuf,
					`{"type":"user","sessionId":%q,"uuid":"u-%d-%d","timestamp":%q,"message":{"role":"user","content":%q}}`+"\n",
					sessID, sessIdx, turnIdx, ts, toolResultPayload,
				)
				fmt.Fprintf(&rawBuf,
					`{"type":"assistant","sessionId":%q,"uuid":"a-%d-%d","requestId":"req_%d_%d","timestamp":%q,"message":{"id":"msg_%d_%d","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Processed tool output cleanly."}],"usage":{"input_tokens":1200,"output_tokens":180,"cache_read_input_tokens":400,"cache_creation_input_tokens":50}}}`+"\n",
					sessID, sessIdx, turnIdx, sessIdx, turnIdx, ts, sessIdx, turnIdx,
				)
				expectedUsageRows++
			}
			raw := rawBuf.Bytes()
			rawLen := int64(len(raw))
			totalRawBytes += rawLen
			segSeq++

			objPath := telemetrycontract.TrajectoryRawObjectPath(
				hubID, "proj-scale", "agent-scale", "run-scale-500m", "claude", relPath, 0, byteStart,
			)
			var gzBuf bytes.Buffer
			gz := gzip.NewWriter(&gzBuf)
			if _, err := gz.Write(raw); err != nil {
				t.Fatalf("gzip segment: %v", err)
			}
			if err := gz.Close(); err != nil {
				t.Fatalf("close gzip segment: %v", err)
			}
			zero := int64(0)
			if _, err := loc.Upload(context.Background(), objPath, bytes.NewReader(gzBuf.Bytes()), storage.UploadOptions{
				ContentType:       "application/gzip",
				IfGenerationMatch: &zero,
			}); err != nil {
				t.Fatalf("upload segment: %v", err)
			}

			rawSum := sha256.Sum256(raw)
			compSum := sha256.Sum256(gzBuf.Bytes())
			manBytes, err := json.Marshal(map[string]any{
				"schema_version":       "2",
				"hub_id":               hubID,
				"origin_hub_id":        hubID,
				"project_id":           "proj-scale",
				"agent_id":             "agent-scale",
				"run_id":               "run-scale-500m",
				"harness":              "claude",
				"harness_config":       "claude-default",
				"template":             "developer",
				"native_relative_path": relPath,
				"artifact_kind":        telemetrycontract.TrajectoryArtifactKindJSONLAppend,
				"generation":           0,
				"byte_start":           byteStart,
				"byte_end":             byteStart + rawLen,
				"raw_sha256":           hex.EncodeToString(rawSum[:]),
				"compressed_size":      int64(gzBuf.Len()),
				"compressed_sha256":    hex.EncodeToString(compSum[:]),
				"content_encoding":     "gzip",
				"object_path":          objPath,
				"committed_at":         tCommit.Add(time.Duration(segSeq) * time.Second).Format(time.RFC3339Nano),
				"launch_id":            "launch-scale-500m",
				"harness_version":      "2.1.0",
			})
			if err != nil {
				t.Fatalf("marshal manifest: %v", err)
			}
			if _, err := loc.Upload(context.Background(), telemetrycontract.TrajectoryRawManifestPath(objPath), bytes.NewReader(manBytes), storage.UploadOptions{
				ContentType:       "application/json",
				IfGenerationMatch: &zero,
			}); err != nil {
				t.Fatalf("upload manifest: %v", err)
			}
			byteStart += rawLen
		}
	}

	genStart := time.Now()
	for i := 0; i < normalSessions; i++ {
		writeSyntheticSession(i, segsPerNormal)
	}
	// Session 8 is ~84 MiB (> 64 MiB ATIF accumulation cap).
	writeSyntheticSession(normalSessions, segsPerOversz)
	genDur := time.Since(genStart)

	const minRawBytes = int64(500) << 20 // 500 MiB
	if totalRawBytes < minRawBytes {
		t.Fatalf("generated raw bytes = %d (< 500 MiB)", totalRawBytes)
	}
	t.Logf("generated %.1f MiB raw synthetic Claude transcript (%d segments, %d usage rows) in %s",
		float64(totalRawBytes)/(1<<20), segSeq, expectedUsageRows, genDur.Round(time.Millisecond))

	workDir := t.TempDir()
	cmd := exec.Command(
		sciontoolBin, "trajectory", "convert",
		"--storage", "file://"+filepath.Join(rootDir, hubID),
		"--settle", "0s",
		"--work-dir", workDir,
		"--format", "json",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runStart := time.Now()
	err = cmd.Run()
	wallTime := time.Since(runStart)
	if err != nil {
		t.Fatalf("sciontool trajectory convert failed after %s: %v\nstderr:\n%s\nstdout:\n%s",
			wallTime, err, stderr.String(), stdout.String())
	}

	var jobPeakRSSBytes int64
	if ru, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok && ru != nil {
		if runtime.GOOS == "darwin" {
			jobPeakRSSBytes = int64(ru.Maxrss)
		} else {
			jobPeakRSSBytes = int64(ru.Maxrss) * 1024
		}
	}

	var sum Summary
	if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil {
		t.Fatalf("unmarshal CLI JSON summary: %v\n%s", err, stdout.String())
	}
	if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 0 || len(sum.Runs) != 1 {
		t.Fatalf("unexpected scale summary: %+v", sum)
	}
	runOut := sum.Runs[0]
	if runOut.UsageRecordCount != expectedUsageRows {
		t.Fatalf("UsageRecordCount = %d, want %d (no Tier A rows may be lost)", runOut.UsageRecordCount, expectedUsageRows)
	}
	if runOut.SessionCount != normalSessions+1 {
		t.Fatalf("SessionCount = %d, want %d", runOut.SessionCount, normalSessions+1)
	}

	// Verify the oversized session degraded to index-only while normal sessions
	// produced ATIF objects.
	var marker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, runOut.MarkerPath), &marker); err != nil {
		t.Fatalf("unmarshal marker: %v", err)
	}
	var atifWritten, atifDegraded int
	for _, s := range marker.Sessions {
		if s.ATIFObject != nil {
			atifWritten++
		} else if s.NormalizeStatus == telemetrycontract.NormalizeStatusParseFailed && strings.Contains(s.FirstError, "ATIF exceeds") {
			atifDegraded++
		}
	}
	if atifWritten != normalSessions || atifDegraded != 1 {
		t.Errorf("ATIF sessions written=%d degraded=%d, want %d/1", atifWritten, atifDegraded, normalSessions)
	}

	t.Logf("500 MB+ raw E2E measurement: raw=%.1f MiB, wall=%s, job_peak_rss=%.1f MiB, converter_peak_rss=%.1f MiB, usage_rows=%d, sessions=%d (atif=%d, degraded=%d)",
		float64(totalRawBytes)/(1<<20),
		wallTime.Round(time.Millisecond),
		float64(jobPeakRSSBytes)/(1<<20),
		float64(runOut.PeakRSSBytes)/(1<<20),
		runOut.UsageRecordCount,
		runOut.SessionCount,
		atifWritten,
		atifDegraded,
	)

	const maxPeakRSSBytes = int64(1) << 30 // 1 GiB
	if jobPeakRSSBytes <= 0 {
		t.Errorf("failed to measure parent job peak RSS (got %d)", jobPeakRSSBytes)
	} else if jobPeakRSSBytes > maxPeakRSSBytes {
		t.Errorf("parent job peak RSS = %.1f MiB, exceeds 1 GiB cap", float64(jobPeakRSSBytes)/(1<<20))
	}
	if runOut.PeakRSSBytes > maxPeakRSSBytes {
		t.Errorf("converter subprocess peak RSS = %.1f MiB, exceeds 1 GiB cap", float64(runOut.PeakRSSBytes)/(1<<20))
	}
}
