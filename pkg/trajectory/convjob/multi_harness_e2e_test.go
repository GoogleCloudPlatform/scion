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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"    // register built-in claude converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/codex"     // register built-in codex converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/geminicli" // register built-in gemini-cli converter
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/musecode" // register built-in muse-code converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/pi"       // register built-in pi converter
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

// fakeSecondHarnessConverter is a test-only second harness converter built on
// kit for "antigravity" (which already has allow-listed trajectory rules in
// telemetrycontract but no built-in converter yet).
type fakeSecondHarnessConverter struct {
	calls atomic.Int64
}

func (*fakeSecondHarnessConverter) Harness() string       { return "antigravity" }
func (*fakeSecondHarnessConverter) ParserVersion() string { return "antigravity-1" }
func (*fakeSecondHarnessConverter) ATIFSchemaVersion() string {
	return telemetrycontract.ATIFSchemaVersionV18
}

func (f *fakeSecondHarnessConverter) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	f.calls.Add(1)
	em, err := kit.NewEmitter(kit.Config{
		Harness:       f.Harness(),
		ParserVersion: f.ParserVersion(),
		AgentName:     "antigravity",
	}, emit)
	if err != nil {
		return err
	}

	for _, file := range kit.SortFiles(in.Files) {
		if file.Reader == nil {
			continue
		}
		sc := bufio.NewScanner(file.Reader)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			raw := bytes.TrimSpace(sc.Bytes())
			if len(raw) == 0 {
				continue
			}
			var ev struct {
				SessionID string           `json:"session_id"`
				ID        string           `json:"id"`
				TS        string           `json:"ts"`
				Model     string           `json:"model"`
				Text      string           `json:"text"`
				Input     kit.FlexInt64Ptr `json:"input"`
				Output    kit.FlexInt64Ptr `json:"output"`
			}
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			sid := ev.SessionID
			if sid == "" {
				sid = "ag-sess"
			}
			sess := em.Sessions().Ensure(sid, file.NativeRelativePath, false, "", "")
			if ev.Model != "" && sess.DefaultModel == "" {
				sess.DefaultModel = ev.Model
			}
			ts := kit.NormalizeTimestampStrict(ev.TS)
			if ts != "" {
				model, modelSrc := kit.ResolveModel(ev.Model)
				if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
					SessionID:       sess.SessionID,
					DedupeKey:       kit.BuildDedupeKey(f.Harness(), ev.ID),
					EventTS:         ts,
					Model:           model,
					ModelSource:     modelSrc,
					Status:          telemetrycontract.UsageRecordStatusOK,
					Calls:           1,
					Input:           kit.NonNegPtr(ev.Input.Val),
					Output:          kit.NonNegPtr(ev.Output.Val),
					InputDerivation: telemetrycontract.InputDerivationReported,
					TokenStatus:     telemetrycontract.TokenStatusReported,
				}); err != nil {
					return err
				}
			}
			calls := 1
			step := &atifv18.Step{
				StepID:       em.Sessions().NextStepID(sess.SessionID),
				Timestamp:    kit.OptStrPtr(ts),
				Source:       "agent",
				ModelName:    kit.OptStrPtr(ev.Model),
				Message:      atifv18.TextMessage(ev.Text),
				LLMCallCount: &calls,
			}
			if ev.Input.Val != nil || ev.Output.Val != nil {
				step.Metrics = &atifv18.Metrics{
					PromptTokens:     kit.NonNegPtr(ev.Input.Val),
					CompletionTokens: kit.NonNegPtr(ev.Output.Val),
				}
			}
			if err := em.EmitStep(sess.SessionID, step); err != nil {
				return err
			}
		}
		if err := sc.Err(); err != nil {
			return err
		}
	}
	return em.EmitAllSessionMeta("0.1.0", nil)
}

// registryDispatchExecutor executes converters looked up via convert.Lookup
// using the v1 §2 stdio protocol, proving end-to-end registry-driven routing
// without hard-coding any harness name.
type registryDispatchExecutor struct {
	routed []string
}

func (e *registryDispatchExecutor) Execute(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
	var in converterRequest
	if err := json.Unmarshal(req.Input, &in); err != nil {
		return nil, fmt.Errorf("decode request: %w", err)
	}
	conv, ok := convert.Lookup(in.Harness, in.ParserVersion)
	if !ok {
		return &trajectory.NormalizeExecResult{
			ExitCode: 1,
			Stderr:   []byte(fmt.Sprintf("no converter registered for harness %q parser_version %q", in.Harness, in.ParserVersion)),
		}, nil
	}
	e.routed = append(e.routed, fmt.Sprintf("%s:%s", in.Harness, in.ParserVersion))

	type trackerKey struct {
		key string
		gen int
	}
	var files []convert.File
	trackers := make(map[trackerKey]*convert.SeekableLineTracker, len(in.Artifacts))
	var opened []*os.File
	defer func() {
		for _, f := range opened {
			_ = f.Close()
		}
	}()
	for _, art := range in.Artifacts {
		file, tracker, f, err := convert.OpenSpooledFile(convert.SpooledFileSpec{
			NativeRelativePath: art.Key,
			Path:               art.Path,
			Kind:               art.Kind,
			SnapshotMethod:     art.SnapshotMethod,
			Generation:         art.Generation,
			Size:               art.Size,
			EndOffset:          art.EndOffset,
			FileOffsetBase:     art.FileOffsetBase,
		})
		if err != nil {
			return &trajectory.NormalizeExecResult{ExitCode: 1, Stderr: []byte(err.Error())}, nil
		}
		opened = append(opened, f)
		trackers[trackerKey{key: art.Key, gen: art.Generation}] = tracker
		files = append(files, file)
	}

	var outLines [][]byte
	emitLine := func(b []byte) error {
		if len(b) == 0 {
			return nil
		}
		if req.OnStdoutLine != nil {
			return req.OnStdoutLine(b)
		}
		outLines = append(outLines, b)
		return nil
	}

	err := conv.Convert(ctx, convert.Input{
		Files:          files,
		HarnessVersion: in.HarnessVersion,
		RunID:          in.Run.RunID,
		AgentID:        in.Run.AgentID,
		WorkDir:        in.WorkDir,
	}, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		return emitLine(b)
	})
	if err != nil {
		return &trajectory.NormalizeExecResult{ExitCode: 1, Stderr: []byte(err.Error())}, nil
	}

	offsets := make(map[string]int64, len(in.Artifacts))
	maxGenByKey := make(map[string]int, len(in.Artifacts))
	for _, art := range in.Artifacts {
		if tr, ok := trackers[trackerKey{key: art.Key, gen: art.Generation}]; ok {
			prevGen, seen := maxGenByKey[art.Key]
			if !seen || art.Generation >= prevGen {
				maxGenByKey[art.Key] = art.Generation
				offsets[art.Key] = tr.ParsedOffset()
			}
		}
	}

	po, _ := json.Marshal(map[string]any{"type": "parsed_offsets", "offsets": offsets})
	if err := emitLine(po); err != nil {
		return nil, err
	}
	st, _ := json.Marshal(map[string]any{"type": "state", "state": map[string]any{}})
	if err := emitLine(st); err != nil {
		return nil, err
	}

	return &trajectory.NormalizeExecResult{ExitCode: 0, StdoutLines: outLines}, nil
}

// TestMultiHarnessRoutingEndToEnd registers a test-only second harness
// converter ("antigravity" / "antigravity-1") and drives convjob.Run end to
// end over LocalStorage with runs of:
//   - claude (built-in converter -> claude-1)
//   - antigravity (test-only second converter -> antigravity-1)
//   - copilot (no converter registered -> skipped_no_converter)
//
// Verifies per-harness routing, parser_version, harness stamping, ATIF
// validity, and --parser-version without --harness.
func TestMultiHarnessRoutingEndToEnd(t *testing.T) {
	fakeAG := &fakeSecondHarnessConverter{}
	cleanup := convert.RegisterTemporary(fakeAG)
	t.Cleanup(cleanup)

	const hubID = "hub-multi-harness"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	claudeFixture, err := os.ReadFile(filepath.Join("..", "convert", "claude", "testdata", "sess-alpha.jsonl"))
	if err != nil {
		t.Fatalf("read claude fixture: %v", err)
	}
	agTranscript := []byte(`{"session_id":"ag-sess-1","id":"req-ag-1","ts":"2026-11-26T10:00:01Z","model":"gemini-3-pro","text":"hello from antigravity","input":120,"output":45}` + "\n")
	copilotPayload := []byte(`{"type":"placeholder"}` + "\n")

	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)

	// 1. Claude run.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-mh", agentID: "agent-claude", runID: "run-claude-1",
		harness: "claude", relPath: ".claude/projects/-workspace/sess-alpha.jsonl",
		generation: 0, byteStart: 0, raw: claudeFixture, committedAt: tCommit, v2: true,
	})
	// 2. Antigravity run (second registered converter).
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-mh", agentID: "agent-ag", runID: "run-ag-1",
		harness: "antigravity", relPath: ".gemini/antigravity-cli/brain/ag-sess-1/.system_generated/logs/transcript_full.jsonl",
		generation: 0, byteStart: 0, raw: agTranscript, committedAt: tCommit.Add(time.Minute), v2: true,
	})
	// 3. Unregistered harness run (harness with no registered converter).
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-mh", agentID: "agent-copilot", runID: "run-copilot-1",
		harness: "copilot", relPath: ".copilot/session.jsonl",
		generation: 0, byteStart: 0, raw: copilotPayload, committedAt: tCommit.Add(2 * time.Minute), v2: true,
	})

	exec := &registryDispatchExecutor{}
	sum, err := Run(context.Background(), Options{
		Storage:   loc,
		HubID:     hubID,
		BaseURI:   "file://" + filepath.Join(rootDir, hubID),
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  exec,
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.ExitCode() != ExitCodeOK {
		t.Fatalf("ExitCode = %d, want 0 (summary=%+v)", sum.ExitCode(), sum)
	}
	if sum.DiscoveredRuns != 3 || sum.ConvertedRuns != 2 || sum.SkippedRuns != 1 || sum.ParseFailedRuns != 0 {
		t.Fatalf("unexpected summary counts: discovered=%d converted=%d skipped=%d failed=%d runs=%+v",
			sum.DiscoveredRuns, sum.ConvertedRuns, sum.SkippedRuns, sum.ParseFailedRuns, sum.Runs)
	}
	if fakeAG.calls.Load() != 1 {
		t.Fatalf("fake antigravity converter called %d times, want 1", fakeAG.calls.Load())
	}

	byRun := map[string]RunOutcome{}
	for _, r := range sum.Runs {
		byRun[r.RunID] = r
	}

	// Verify Claude run outcome & stamped L1 outputs.
	claudeOut := byRun["run-claude-1"]
	if claudeOut.Status != RunStatusConverted || claudeOut.Harness != "claude" || claudeOut.ParserVersion != "claude-1" {
		t.Fatalf("unexpected claude outcome: %+v", claudeOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-mh", "agent-claude", "run-claude-1", "claude", "claude-1", 1, claudeOut.DT)

	// Verify Antigravity run outcome & stamped L1 outputs.
	agOut := byRun["run-ag-1"]
	if agOut.Status != RunStatusConverted || agOut.Harness != "antigravity" || agOut.ParserVersion != "antigravity-1" || agOut.UsageRecordCount != 1 {
		t.Fatalf("unexpected antigravity outcome: %+v", agOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-mh", "agent-ag", "run-ag-1", "antigravity", "antigravity-1", 1, agOut.DT)

	// Verify unregistered harness run skipped cleanly in SkipCounts (contract-v3 §G).
	if sum.SkipCounts[RunStatusSkippedNoConverter] != 1 {
		t.Fatalf("SkipCounts[%q] = %d, want 1 (SkipCounts=%+v)", RunStatusSkippedNoConverter, sum.SkipCounts[RunStatusSkippedNoConverter], sum.SkipCounts)
	}
	if len(sum.Runs) != 2 {
		t.Fatalf("expected 2 per-run entries (routine skips aggregated in SkipCounts), got %d: %+v", len(sum.Runs), sum.Runs)
	}

	// Verify --parser-version antigravity-1 WITHOUT --harness works via registry
	// (no hardcoded harness names in isAnyHarnessImplementing).
	sumPV, err := Run(context.Background(), Options{
		Storage:       loc,
		HubID:         hubID,
		BaseURI:       "file://" + filepath.Join(rootDir, hubID),
		ParserVersion: "antigravity-1",
		Settle:        time.Hour,
		SettleSet:     true,
		Now:           func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:      exec,
		InProcess:     true,
	})
	if err != nil {
		t.Fatalf("Run --parser-version antigravity-1 failed: %v", err)
	}
	if len(sumPV.Runs) != 0 {
		t.Fatalf("expected 0 per-run entries for routine skips, got %d: %+v", len(sumPV.Runs), sumPV.Runs)
	}
	if sumPV.SkipCounts[RunStatusSkippedAlreadyDone] != 1 {
		t.Fatalf("expected SkipCounts[%q] = 1 (run-ag-1), got %+v", RunStatusSkippedAlreadyDone, sumPV.SkipCounts)
	}
	if sumPV.SkipCounts[RunStatusSkippedFiltered] != 2 {
		t.Fatalf("expected SkipCounts[%q] = 2 (run-claude-1 + run-oc-1), got %+v", RunStatusSkippedFiltered, sumPV.SkipCounts)
	}

	// Unknown parser version must still fail fast.
	if _, err := Run(context.Background(), Options{
		Storage:       loc,
		HubID:         hubID,
		ParserVersion: "nonexistent-99",
		InProcess:     true,
	}); err == nil {
		t.Fatal("expected error for unimplemented --parser-version nonexistent-99")
	}
}

// TestConvJob_LocalStorage_ClaudeAndCodexEndToEnd verifies that the built-in
// codex converter converts a multi-file Codex run (parent + spawned subagent
// raw segments with harness: "codex") end to end alongside a built-in claude
// run over LocalStorage, producing valid stamped usage_records, inventories,
// ATIF-v1.8 trajectories, and deterministic completion markers.
func TestConvJob_LocalStorage_ClaudeAndCodexEndToEnd(t *testing.T) {
	const hubID = "hub-claude-codex-e2e"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	claudeFixture, err := os.ReadFile(filepath.Join("..", "convert", "claude", "testdata", "sess-alpha.jsonl"))
	if err != nil {
		t.Fatalf("read claude fixture: %v", err)
	}
	codexMain, err := os.ReadFile(filepath.Join("..", "convert", "codex", "testdata", "session_with_records.jsonl"))
	if err != nil {
		t.Fatalf("read codex main fixture: %v", err)
	}
	codexSub, err := os.ReadFile(filepath.Join("..", "convert", "codex", "testdata", "subagent_spawn.jsonl"))
	if err != nil {
		t.Fatalf("read codex subagent fixture: %v", err)
	}

	tCommit := time.Date(2026, 11, 29, 18, 20, 0, 0, time.UTC)

	// Claude run.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-claude", runID: "run-claude-e2e",
		harness: "claude", relPath: ".claude/projects/-workspace/sess-alpha.jsonl",
		generation: 0, byteStart: 0, raw: claudeFixture, committedAt: tCommit, v2: true,
	})
	// Codex run (parent + subagent segments -> inventory_seq = 2).
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-codex", runID: "run-codex-e2e",
		harness: "codex", relPath: ".codex/sessions/2026/11/29/rollout-2026-11-29T18-17-56-11111111-2222-3333-4444-555555555555.jsonl",
		generation: 0, byteStart: 0, raw: codexMain, committedAt: tCommit.Add(time.Minute), v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-codex", runID: "run-codex-e2e",
		harness: "codex", relPath: ".codex/sessions/2026/11/29/rollout-2026-11-29T18-18-05-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl",
		generation: 0, byteStart: 0, raw: codexSub, committedAt: tCommit.Add(2 * time.Minute), v2: true,
	})

	exec := &registryDispatchExecutor{}
	opts := Options{
		Storage:   loc,
		HubID:     hubID,
		BaseURI:   "file://" + filepath.Join(rootDir, hubID),
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  exec,
		InProcess: true,
	}

	sum, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.ExitCode() != ExitCodeOK {
		t.Fatalf("ExitCode = %d, want 0 (summary=%+v)", sum.ExitCode(), sum)
	}
	if sum.DiscoveredRuns != 2 || sum.ConvertedRuns != 2 || sum.ParseFailedRuns != 0 {
		t.Fatalf("unexpected summary: discovered=%d converted=%d failed=%d runs=%+v",
			sum.DiscoveredRuns, sum.ConvertedRuns, sum.ParseFailedRuns, sum.Runs)
	}

	byRun := map[string]RunOutcome{}
	for _, r := range sum.Runs {
		byRun[r.RunID] = r
	}

	claudeOut := byRun["run-claude-e2e"]
	if claudeOut.Status != RunStatusConverted || claudeOut.Harness != "claude" || claudeOut.ParserVersion != "claude-1" {
		t.Fatalf("unexpected claude outcome: %+v", claudeOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-e2e", "agent-claude", "run-claude-e2e", "claude", "claude-1", 1, claudeOut.DT)

	codexOut := byRun["run-codex-e2e"]
	if codexOut.Status != RunStatusConverted || codexOut.Harness != "codex" || codexOut.ParserVersion != "codex-1" || codexOut.UsageRecordCount != 4 || codexOut.SessionCount != 2 {
		t.Fatalf("unexpected codex outcome: %+v", codexOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-e2e", "agent-codex", "run-codex-e2e", "codex", "codex-1", 2, codexOut.DT)

	// Reconvert must verify byte-identical hashes and succeed without conflict.
	reconvOpts := opts
	reconvOpts.Reconvert = true
	sumReconv, err := Run(context.Background(), reconvOpts)
	if err != nil {
		t.Fatalf("Reconvert Run failed: %v", err)
	}
	if sumReconv.ExitCode() != ExitCodeOK || sumReconv.ConvertedRuns != 2 {
		t.Fatalf("unexpected reconvert summary: %+v", sumReconv)
	}
}

func verifyStampedUsageAndATIF(t *testing.T, loc *storage.LocalStorage, hubID, proj, agent, runID, wantHarness, wantPV string, seq int, dt string) {
	t.Helper()
	invPath := l1.RunInventoryObjectPath(hubID, dt, proj, agent, runID, wantPV, seq)
	var inv telemetrycontract.RunInventory
	if err := json.Unmarshal(readAllObject(t, loc, invPath), &inv); err != nil {
		t.Fatalf("unmarshal inventory %s: %v", invPath, err)
	}
	if inv.ParserVersion != wantPV || len(inv.Chunks) == 0 {
		t.Fatalf("unexpected inventory for %s: %+v", runID, inv)
	}
	chunkPath := l1.UsageRecordsObjectPath(hubID, dt, proj, agent, runID, wantPV, seq, inv.Chunks[0].ChunkID)
	chunkRaw := gunzipBytes(t, readAllObject(t, loc, chunkPath))
	sc := bufio.NewScanner(bytes.NewReader(chunkRaw))
	rows := 0
	for sc.Scan() {
		var row struct {
			Harness       string `json:"harness"`
			ParserVersion string `json:"parser_version"`
		}
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			t.Fatalf("unmarshal usage row for %s: %v", runID, err)
		}
		if row.Harness != wantHarness || row.ParserVersion != wantPV {
			t.Fatalf("run %s usage row stamped (harness=%q, pv=%q), want (%q, %q)",
				runID, row.Harness, row.ParserVersion, wantHarness, wantPV)
		}
		rows++
	}
	if rows == 0 {
		t.Fatalf("run %s produced 0 usage rows", runID)
	}

	markerPath := l1.CompletionMarkerObjectPath(hubID, proj, agent, runID, wantPV, seq)
	var marker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, markerPath), &marker); err != nil {
		t.Fatalf("unmarshal marker %s: %v", markerPath, err)
	}
	if marker.ParserVersion != wantPV || len(marker.Sessions) == 0 {
		t.Fatalf("unexpected marker for %s: %+v", runID, marker)
	}
	for _, s := range marker.Sessions {
		if s.ATIFObject == nil {
			t.Fatalf("run %s session %s missing ATIF object", runID, s.SessionID)
		}
		atifJSON := gunzipBytes(t, readAllObject(t, loc, *s.ATIFObject))
		if err := atifv18.ValidateTrajectoryJSON(atifJSON); err != nil {
			t.Fatalf("run %s ATIF invalid: %v", runID, err)
		}
		var traj struct {
			Agent struct {
				Extra struct {
					Scion struct {
						ParserVersion string `json:"parser_version"`
					} `json:"scion"`
				} `json:"extra"`
			} `json:"agent"`
		}
		if err := json.Unmarshal(atifJSON, &traj); err != nil {
			t.Fatalf("unmarshal ATIF %s: %v", *s.ATIFObject, err)
		}
		if traj.Agent.Extra.Scion.ParserVersion != wantPV {
			t.Fatalf("run %s ATIF agent.extra.scion.parser_version = %q, want %q",
				runID, traj.Agent.Extra.Scion.ParserVersion, wantPV)
		}
	}
}

// TestMuseCodeEndToEndNextToClaude verifies that a real muse-code run (root
// session.jsonl + nested observer subagent session.jsonl + v2 manifests)
// converts end-to-end through convjob.Run next to a claude run, and that
// reconverting produces byte-identical outputs without conflicts.
func TestMuseCodeEndToEndNextToClaude(t *testing.T) {
	const hubID = "hub-muse-e2e"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	claudeRaw, err := os.ReadFile(filepath.Join("..", "convert", "claude", "testdata", "sess-alpha.jsonl"))
	if err != nil {
		t.Fatalf("read claude fixture: %v", err)
	}
	museRootRaw, err := os.ReadFile(filepath.Join("..", "convert", "musecode", "testdata", "session_full.jsonl"))
	if err != nil {
		t.Fatalf("read muse root fixture: %v", err)
	}
	museSubRaw, err := os.ReadFile(filepath.Join("..", "convert", "musecode", "testdata", "subagent_observer.jsonl"))
	if err != nil {
		t.Fatalf("read muse subagent fixture: %v", err)
	}

	tCommit := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)

	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-muse-e2e", agentID: "agent-claude", runID: "run-claude-e2e",
		harness: "claude", relPath: ".claude/projects/-workspace/sess-alpha.jsonl",
		generation: 0, byteStart: 0, raw: claudeRaw, committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-muse-e2e", agentID: "agent-muse", runID: "run-muse-e2e",
		harness: "muse-code", relPath: ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/session.jsonl",
		generation: 0, byteStart: 0, raw: museRootRaw, committedAt: tCommit.Add(time.Minute), v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-muse-e2e", agentID: "agent-muse", runID: "run-muse-e2e",
		harness: "muse-code", relPath: ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/observers/00000002-0000-4000-8000-000000000002/session.jsonl",
		generation: 0, byteStart: 0, raw: museSubRaw, committedAt: tCommit.Add(2 * time.Minute), v2: true,
	})

	exec := &registryDispatchExecutor{}
	opts := Options{
		Storage:   loc,
		HubID:     hubID,
		BaseURI:   "file://" + filepath.Join(rootDir, hubID),
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  exec,
		InProcess: true,
	}

	sum, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.ExitCode() != ExitCodeOK {
		t.Fatalf("ExitCode = %d, want 0 (summary=%+v)", sum.ExitCode(), sum)
	}
	if sum.DiscoveredRuns != 2 || sum.ConvertedRuns != 2 || sum.ParseFailedRuns != 0 {
		t.Fatalf("unexpected summary: discovered=%d converted=%d failed=%d runs=%+v",
			sum.DiscoveredRuns, sum.ConvertedRuns, sum.ParseFailedRuns, sum.Runs)
	}

	byRun := map[string]RunOutcome{}
	for _, r := range sum.Runs {
		byRun[r.RunID] = r
	}

	claudeOut := byRun["run-claude-e2e"]
	if claudeOut.Status != RunStatusConverted || claudeOut.Harness != "claude" || claudeOut.ParserVersion != "claude-1" {
		t.Fatalf("unexpected claude outcome: %+v", claudeOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-muse-e2e", "agent-claude", "run-claude-e2e", "claude", "claude-1", 1, claudeOut.DT)

	// Muse Code run: 4 usage_records (3 root + 1 observer), 2 sessions, 2 segments -> seq=2.
	museOut := byRun["run-muse-e2e"]
	if museOut.Status != RunStatusConverted || museOut.Harness != "muse-code" || museOut.ParserVersion != "muse-code-1" || museOut.UsageRecordCount != 4 || museOut.SessionCount != 2 {
		t.Fatalf("unexpected muse-code outcome: %+v", museOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-muse-e2e", "agent-muse", "run-muse-e2e", "muse-code", "muse-code-1", 2, museOut.DT)

	// Reconvert must verify byte-identical hashes and succeed without conflict.
	reconvOpts := opts
	reconvOpts.Reconvert = true
	sumReconv, err := Run(context.Background(), reconvOpts)
	if err != nil {
		t.Fatalf("Reconvert Run failed: %v", err)
	}
	if sumReconv.ExitCode() != ExitCodeOK || sumReconv.ConvertedRuns != 2 {
		t.Fatalf("unexpected reconvert summary: %+v", sumReconv)
	}
}

// TestGeminiCLIAndClaudeEndToEnd converts a gemini-cli run (main + subagent
// raw segments with harness: gemini-cli) alongside a claude run over
// LocalStorage, verifying stamped usage_records, ATIF-v1.8 validity,
// parser_version, harness stamping, and idempotent re-run behavior.
func TestGeminiCLIAndClaudeEndToEnd(t *testing.T) {
	const hubID = "hub-geminicli-e2e"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	claudeFixture, err := os.ReadFile(filepath.Join("..", "convert", "claude", "testdata", "sess-alpha.jsonl"))
	if err != nil {
		t.Fatalf("read claude fixture: %v", err)
	}
	geminiMain, err := os.ReadFile(filepath.Join("..", "convert", "geminicli", "testdata", "session_basic.jsonl"))
	if err != nil {
		t.Fatalf("read gemini session_basic.jsonl: %v", err)
	}
	geminiSub, err := os.ReadFile(filepath.Join("..", "convert", "geminicli", "testdata", "session_subagent.jsonl"))
	if err != nil {
		t.Fatalf("read gemini session_subagent.jsonl: %v", err)
	}

	tCommit := time.Date(2026, 11, 29, 18, 30, 0, 0, time.UTC)

	// Claude run.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-claude", runID: "run-claude-e2e",
		harness: "claude", relPath: ".claude/projects/-workspace/sess-alpha.jsonl",
		generation: 0, byteStart: 0, raw: claudeFixture, committedAt: tCommit, v2: true,
	})
	// Gemini CLI run (2 segments: main + subagent).
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-gemini", runID: "run-gemini-e2e",
		harness: "gemini-cli", relPath: ".gemini/tmp/workspace/chats/session-2026-11-29T18-18-11111111.jsonl",
		generation: 0, byteStart: 0, raw: geminiMain, committedAt: tCommit.Add(time.Minute), v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-gemini", runID: "run-gemini-e2e",
		harness: "gemini-cli", relPath: ".gemini/tmp/workspace/chats/session-2026-11-29T18-18-aaaaaaaa.jsonl",
		generation: 0, byteStart: 0, raw: geminiSub, committedAt: tCommit.Add(2 * time.Minute), v2: true,
	})

	exec := &registryDispatchExecutor{}
	opts := Options{
		Storage:   loc,
		HubID:     hubID,
		BaseURI:   "file://" + filepath.Join(rootDir, hubID),
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  exec,
		InProcess: true,
	}

	sum, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.ExitCode() != ExitCodeOK {
		t.Fatalf("ExitCode = %d, want 0 (summary=%+v)", sum.ExitCode(), sum)
	}
	if sum.DiscoveredRuns != 2 || sum.ConvertedRuns != 2 || sum.SkippedRuns != 0 || sum.ParseFailedRuns != 0 {
		t.Fatalf("unexpected summary counts: discovered=%d converted=%d skipped=%d failed=%d runs=%+v",
			sum.DiscoveredRuns, sum.ConvertedRuns, sum.SkippedRuns, sum.ParseFailedRuns, sum.Runs)
	}

	byRun := map[string]RunOutcome{}
	for _, r := range sum.Runs {
		byRun[r.RunID] = r
	}

	claudeOut := byRun["run-claude-e2e"]
	if claudeOut.Status != RunStatusConverted || claudeOut.Harness != "claude" || claudeOut.ParserVersion != "claude-1" {
		t.Fatalf("unexpected claude outcome: %+v", claudeOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-e2e", "agent-claude", "run-claude-e2e", "claude", "claude-1", 1, claudeOut.DT)

	geminiOut := byRun["run-gemini-e2e"]
	if geminiOut.Status != RunStatusConverted || geminiOut.Harness != "gemini-cli" || geminiOut.ParserVersion != "gemini-cli-1" || geminiOut.UsageRecordCount != 3 {
		t.Fatalf("unexpected gemini-cli outcome: %+v", geminiOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-e2e", "agent-gemini", "run-gemini-e2e", "gemini-cli", "gemini-cli-1", 2, geminiOut.DT)

	// Re-run without --reconvert: both runs must be skipped_already_done.
	sum2, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("second Run failed: %v", err)
	}
	if sum2.ConvertedRuns != 0 || sum2.SkipCounts[string(RunStatusSkippedAlreadyDone)] != 2 {
		t.Fatalf("second Run unexpected summary: converted=%d skip_counts=%+v", sum2.ConvertedRuns, sum2.SkipCounts)
	}
}

// TestConvertJob_MultiHarness_PiAndClaudeE2E verifies that the standalone
// convert job converts a real pi run (branched session + compaction usage) end
// to end alongside a claude run on local storage, stamps all Tier A and Tier B
// objects cleanly, and is idempotent on reconvert.
func TestConvertJob_MultiHarness_PiAndClaudeE2E(t *testing.T) {
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	hubID := "hub-pi-e2e"
	tCommit := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)

	claudeRaw, err := os.ReadFile(filepath.Join("..", "convert", "claude", "testdata", "sess-alpha.jsonl"))
	if err != nil {
		t.Fatalf("read claude fixture: %v", err)
	}
	piSession := []byte(strings.Join([]string{
		`{"type":"session","version":3,"id":"pi-sess-e2e","timestamp":"2026-11-29T18:00:00Z","cwd":"/workspace"}`,
		`{"type":"model_change","id":"e1","parentId":null,"timestamp":"2026-11-29T18:00:01Z","provider":"anthropic","modelId":"claude-sonnet-4-5"}`,
		`{"type":"message","id":"e2","parentId":"e1","timestamp":"2026-11-29T18:00:02Z","message":{"role":"user","content":"List files in workspace."}}`,
		`{"type":"message","id":"e3","parentId":"e2","timestamp":"2026-11-29T18:00:03Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"thinking","thinking":"Inspect directory."},{"type":"toolCall","id":"tc1","name":"bash","arguments":{"command":"ls"}}],"usage":{"input":300,"output":40,"cacheRead":100,"cacheWrite":20,"reasoning":10,"cost":{"total":0.0025}},"stopReason":"toolUse"}}`,
		`{"type":"message","id":"e4","parentId":"e3","timestamp":"2026-11-29T18:00:04Z","message":{"role":"toolResult","toolCallId":"tc1","toolName":"bash","content":[{"type":"text","text":"README.md\n"}],"isError":false}}`,
		`{"type":"message","id":"e5-abandoned","parentId":"e4","timestamp":"2026-11-29T18:00:05Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"text","text":"Abandoned draft."}],"usage":{"input":350,"output":15,"cacheRead":120,"cacheWrite":0,"reasoning":0,"cost":{"total":0.001}},"stopReason":"stop"}}`,
		`{"type":"compaction","id":"e6","parentId":"e4","timestamp":"2026-11-29T18:00:06Z","summary":"Compacted earlier file listing.","tokensBefore":500,"usage":{"input":100,"output":25,"cacheRead":0,"cacheWrite":0,"reasoning":0,"cost":{"total":0.0005}}}`,
		`{"type":"message","id":"e7","parentId":"e6","timestamp":"2026-11-29T18:00:07Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"text","text":"Found README.md."}],"usage":{"input":180,"output":20,"cacheRead":50,"cacheWrite":0,"reasoning":5,"cost":{"total":0.0012}},"stopReason":"stop"}}`,
	}, "\n") + "\n")

	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-pi-e2e", agentID: "agent-claude", runID: "run-claude-e2e",
		harness: "claude", relPath: ".claude/projects/-workspace/sess-alpha.jsonl",
		generation: 0, byteStart: 0, raw: claudeRaw, committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-pi-e2e", agentID: "agent-pi", runID: "run-pi-e2e",
		harness: "pi", relPath: ".pi/agent/sessions/--workspace--/2026-11-29T18-00-00Z_pi-sess-e2e.jsonl",
		generation: 0, byteStart: 0, raw: piSession, committedAt: tCommit.Add(time.Minute), v2: true,
	})

	exec := &registryDispatchExecutor{}
	opts := Options{
		Storage:   loc,
		HubID:     hubID,
		BaseURI:   "file://" + filepath.Join(rootDir, hubID),
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  exec,
		InProcess: true,
	}

	sum, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.ExitCode() != ExitCodeOK {
		t.Fatalf("ExitCode = %d, want 0 (summary=%+v)", sum.ExitCode(), sum)
	}
	if sum.DiscoveredRuns != 2 || sum.ConvertedRuns != 2 || sum.ParseFailedRuns != 0 {
		t.Fatalf("unexpected summary: discovered=%d converted=%d failed=%d runs=%+v",
			sum.DiscoveredRuns, sum.ConvertedRuns, sum.ParseFailedRuns, sum.Runs)
	}

	byRun := map[string]RunOutcome{}
	for _, r := range sum.Runs {
		byRun[r.RunID] = r
	}

	claudeOut := byRun["run-claude-e2e"]
	if claudeOut.Status != RunStatusConverted || claudeOut.Harness != "claude" || claudeOut.ParserVersion != "claude-1" {
		t.Fatalf("unexpected claude outcome: %+v", claudeOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-pi-e2e", "agent-claude", "run-claude-e2e", "claude", "claude-1", 1, claudeOut.DT)

	// Pi run: 4 usage_records (e3 + e5-abandoned + e6 compaction + e7), 1 session.
	piOut := byRun["run-pi-e2e"]
	if piOut.Status != RunStatusConverted || piOut.Harness != "pi" || piOut.ParserVersion != "pi-1" || piOut.UsageRecordCount != 4 || piOut.SessionCount != 1 {
		t.Fatalf("unexpected pi outcome: %+v", piOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-pi-e2e", "agent-pi", "run-pi-e2e", "pi", "pi-1", 1, piOut.DT)

	// Confirm the stamped Pi ATIF contains only the active branch (4 steps:
	// user e2, agent e3+obs e4, compaction e6, agent e7) and excludes e5-abandoned.
	piMarkerPath := l1.CompletionMarkerObjectPath(hubID, "proj-pi-e2e", "agent-pi", "run-pi-e2e", "pi-1", 1)
	var piMarker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, piMarkerPath), &piMarker); err != nil {
		t.Fatalf("unmarshal pi marker: %v", err)
	}
	if len(piMarker.Sessions) != 1 || piMarker.Sessions[0].ATIFObject == nil {
		t.Fatalf("unexpected pi marker sessions: %+v", piMarker.Sessions)
	}
	if piMarker.Sessions[0].StepCount != 4 {
		t.Fatalf("pi ATIF step_count = %d, want 4 (active branch only)", piMarker.Sessions[0].StepCount)
	}
	piATIF := gunzipBytes(t, readAllObject(t, loc, *piMarker.Sessions[0].ATIFObject))
	if bytes.Contains(piATIF, []byte("Abandoned draft.")) {
		t.Fatalf("pi stamped ATIF unexpectedly contains abandoned branch text")
	}

	// Reconvert must verify byte-identical hashes and succeed without conflict.
	reconvOpts := opts
	reconvOpts.Reconvert = true
	sumReconv, err := Run(context.Background(), reconvOpts)
	if err != nil {
		t.Fatalf("Reconvert Run failed: %v", err)
	}
	if sumReconv.ExitCode() != ExitCodeOK || sumReconv.ConvertedRuns != 2 {
		t.Fatalf("unexpected reconvert summary: %+v", sumReconv)
	}
}

// TestConvjobHasNoHardcodedHarnessNames guards that non-test production code in
// pkg/trajectory/convjob and pkg/trajectory/convjob/stream stays 100%
// registry-driven and never hard-codes a specific harness name.
func TestConvjobHasNoHardcodedHarnessNames(t *testing.T) {
	forbidden := []string{`"claude"`, `"codex"`, `"gemini-cli"`, `"antigravity"`, `"opencode"`}
	for _, dir := range []string{".", "stream"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir %s: %v", dir, err)
		}
		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			rel := filepath.Join(dir, name)
			src, err := os.ReadFile(rel)
			if err != nil {
				t.Fatalf("read %s: %v", rel, err)
			}
			text := string(src)
			for _, tok := range forbidden {
				if strings.Contains(text, tok) {
					t.Errorf("%s contains hard-coded harness literal %s; convjob must stay registry-driven", rel, tok)
				}
			}
		}
	}
}
