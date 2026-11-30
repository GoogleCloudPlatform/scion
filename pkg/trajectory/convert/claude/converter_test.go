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

package claude_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"
)

var updateGolden = flag.Bool("update-golden", false, "update checked-in golden fixture files")

func loadFixtureFiles(t *testing.T) []convert.File {
	t.Helper()
	specs := []struct {
		relPath  string
		diskPath string
	}{
		{
			relPath:  ".claude/projects/-workspace/sess-alpha.jsonl",
			diskPath: filepath.Join("testdata", "sess-alpha.jsonl"),
		},
		{
			relPath:  ".claude/projects/-workspace/sess-alpha/subagents/agent-sub01.jsonl",
			diskPath: filepath.Join("testdata", "sess-alpha", "subagents", "agent-sub01.jsonl"),
		},
		{
			relPath:  ".claude/projects/-workspace/sess-beta.jsonl",
			diskPath: filepath.Join("testdata", "sess-beta.jsonl"),
		},
	}

	files := make([]convert.File, 0, len(specs))
	for _, s := range specs {
		data, err := os.ReadFile(s.diskPath)
		if err != nil {
			t.Fatalf("read fixture %s: %v", s.diskPath, err)
		}
		files = append(files, convert.File{
			NativeRelativePath: s.relPath,
			Generation:         0,
			Reader:             bytes.NewReader(data),
			EndOffset:          int64(len(data)),
		})
	}
	return files
}

func runConvert(t *testing.T, files []convert.File, harnessVersion string) []convert.Record {
	t.Helper()
	conv := claude.New()
	var records []convert.Record
	err := conv.Convert(context.Background(), convert.Input{
		Files:          files,
		HarnessVersion: harnessVersion,
		RunID:          "run-fixture-1",
		AgentID:        "agent-fixture-1",
	}, func(r convert.Record) error {
		records = append(records, r)
		return nil
	})
	if err != nil {
		t.Fatalf("Convert failed: %v", err)
	}
	return records
}

func TestClaudeConverter_GoldenFixtures(t *testing.T) {
	records := runConvert(t, loadFixtureFiles(t), "2.1.296")

	// Validate every usage_record and atif_step against normlib + ATIF-v1.8 JSON Schema.
	var usageBuf bytes.Buffer
	prevStepBySession := map[string]int{}
	for _, r := range records {
		switch r.Type {
		case convert.RecordTypeUsage:
			if r.Usage == nil {
				t.Fatal("nil Usage on usage_record")
			}
			lineBytes, err := json.Marshal(r.Usage)
			if err != nil {
				t.Fatalf("marshal usage_record: %v", err)
			}
			if _, _, err := telemetrycontract.ValidateUsageRecordLine(lineBytes, "claude"); err != nil {
				t.Fatalf("ValidateUsageRecordLine failed: %v\nline: %s", err, lineBytes)
			}
			usageBuf.Write(lineBytes)
			usageBuf.WriteByte('\n')
		case convert.RecordTypeATIFStep:
			if r.ATIFStep == nil {
				t.Fatal("nil ATIFStep on atif_step")
			}
			stepBytes, err := atifv18.EncodeStep(r.ATIFStep)
			if err != nil {
				t.Fatalf("encode atif_step: %v", err)
			}
			if err := atifv18.ValidateStepJSON(stepBytes); err != nil {
				t.Fatalf("ValidateStepJSON failed for session %s step %d: %v", r.SessionID, r.ATIFStep.StepID, err)
			}
			prev := prevStepBySession[r.SessionID]
			if _, err := telemetrycontract.ValidateATIFStep(stepBytes, prev); err != nil {
				t.Fatalf("ValidateATIFStep failed for session %s step %d: %v\nstep: %s", r.SessionID, r.ATIFStep.StepID, err, stepBytes)
			}
			prevStepBySession[r.SessionID] = r.ATIFStep.StepID
		}
	}

	// Compare usage_records against golden file.
	usageGoldenPath := filepath.Join("testdata", "usage_records.golden.jsonl")
	if *updateGolden {
		if err := os.WriteFile(usageGoldenPath, usageBuf.Bytes(), 0o644); err != nil {
			t.Fatalf("write usage golden: %v", err)
		}
	} else {
		want, err := os.ReadFile(usageGoldenPath)
		if err != nil {
			t.Fatalf("read usage golden %s (run with -update-golden to generate): %v", usageGoldenPath, err)
		}
		if !bytes.Equal(usageBuf.Bytes(), want) {
			t.Fatalf("usage_records mismatch:\ngot:\n%s\nwant:\n%s", usageBuf.String(), string(want))
		}
	}

	// Assemble full ATIF-v1.8 trajectories (with embedded subagents) and validate + compare goldens.
	trajs, err := claude.BuildTrajectories(records)
	if err != nil {
		t.Fatalf("BuildTrajectories failed: %v", err)
	}
	if len(trajs) != 2 {
		t.Fatalf("got %d parent trajectories, want 2 (sess-alpha + sess-beta)", len(trajs))
	}

	for _, traj := range trajs {
		if err := atifv18.ValidateTrajectory(traj); err != nil {
			t.Fatalf("ValidateTrajectory failed for %v: %v", traj.SessionID, err)
		}
		pretty, err := atifv18.EncodeTrajectoryIndent(traj)
		if err != nil {
			t.Fatalf("encode trajectory: %v", err)
		}
		pretty = append(pretty, '\n')
		if err := atifv18.ValidateTrajectoryJSON(pretty); err != nil {
			t.Fatalf("ValidateTrajectoryJSON failed: %v", err)
		}

		sid := *traj.SessionID
		goldenPath := filepath.Join("testdata", sid+".atif.json")
		if *updateGolden {
			if err := os.WriteFile(goldenPath, pretty, 0o644); err != nil {
				t.Fatalf("write ATIF golden %s: %v", goldenPath, err)
			}
		} else {
			want, err := os.ReadFile(goldenPath)
			if err != nil {
				t.Fatalf("read ATIF golden %s (run with -update-golden to generate): %v", goldenPath, err)
			}
			if !bytes.Equal(pretty, want) {
				t.Fatalf("ATIF golden mismatch for %s:\ngot:\n%s\nwant:\n%s", sid, pretty, want)
			}
		}
	}
}

func TestClaudeConverter_Determinism(t *testing.T) {
	files1 := loadFixtureFiles(t)
	files2 := loadFixtureFiles(t)
	// Reverse input file order on run 2 to prove ordering independence.
	for i, j := 0, len(files2)-1; i < j; i, j = i+1, j-1 {
		files2[i], files2[j] = files2[j], files2[i]
	}

	recs1 := runConvert(t, files1, "2.1.296")
	recs2 := runConvert(t, files2, "2.1.296")

	b1, err := json.Marshal(recs1)
	if err != nil {
		t.Fatalf("marshal run 1: %v", err)
	}
	b2, err := json.Marshal(recs2)
	if err != nil {
		t.Fatalf("marshal run 2: %v", err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("AC1 determinism violation: two runs produced different bytes")
	}
}

// TestClaudeConverter_StreamingPlusIterations verifies R1 & O2: when streaming
// chunks of the same (message.id, requestId) arrive both with and without
// usage.iterations (in either order), iteration expansion supersedes the plain
// aggregate so neither usage_records nor ATIF step metrics double-count, and
// multi-iteration step extras carry the base dedupe key.
func TestClaudeConverter_StreamingPlusIterations(t *testing.T) {
	const reqID = "req_01STREAMITER0000001"
	chunkNoIter := `{"type":"assistant","uuid":"u1","sessionId":"s-iter","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"` + reqID + `","message":{"id":"msg_si","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"thinking","thinking":"step 1"}],"usage":{"input_tokens":120,"output_tokens":1,"cache_read_input_tokens":30,"cache_creation_input_tokens":5}}}`
	chunkWithIter := `{"type":"assistant","uuid":"u2","sessionId":"s-iter","version":"2.1.296","timestamp":"2026-11-28T10:00:02Z","requestId":"` + reqID + `","message":{"id":"msg_si","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":"final answer"}],"usage":{"input_tokens":200,"output_tokens":60,"iterations":[{"type":"advisor_message","model":"claude-opus-4-6","input_tokens":80,"output_tokens":20,"cache_read_input_tokens":10,"cache_creation_input_tokens":0},{"type":"message","model":"claude-sonnet-4-6","input_tokens":120,"output_tokens":40,"cache_read_input_tokens":30,"cache_creation_input_tokens":5}]}}}`

	for _, tc := range []struct {
		name  string
		lines string
	}{
		{"plain_then_iterations", chunkNoIter + "\n" + chunkWithIter + "\n"},
		{"iterations_then_plain", chunkWithIter + "\n" + chunkNoIter + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recs := runConvert(t, []convert.File{{
				NativeRelativePath: ".claude/projects/-workspace/s-iter.jsonl",
				Reader:             strings.NewReader(tc.lines),
			}}, "2.1.296")

			var (
				usageCount int
				sumInput   int64
				sumOutput  int64
				step       *atifv18.Step
			)
			for _, r := range recs {
				if r.Type == convert.RecordTypeUsage && r.Usage != nil {
					usageCount++
					if r.Usage.Input != nil {
						sumInput += *r.Usage.Input
					}
					if r.Usage.Output != nil {
						sumOutput += *r.Usage.Output
					}
				}
				if r.Type == convert.RecordTypeATIFStep && r.ATIFStep != nil {
					step = r.ATIFStep
				}
			}
			if usageCount != 2 {
				t.Fatalf("usage record count = %d, want 2 (iterations only, no plain base aggregate)", usageCount)
			}
			if sumInput != 200 || sumOutput != 60 {
				t.Fatalf("usage sums = (input=%d, output=%d), want (200, 60)", sumInput, sumOutput)
			}
			if step == nil || step.Metrics == nil {
				t.Fatalf("expected agent ATIF step with metrics")
			}
			// Inclusive prompt = (80+10+0) + (120+30+5) = 245; completion = 60.
			if step.Metrics.PromptTokens == nil || *step.Metrics.PromptTokens != 245 {
				t.Fatalf("step prompt_tokens = %v, want 245", step.Metrics.PromptTokens)
			}
			if step.Metrics.CompletionTokens == nil || *step.Metrics.CompletionTokens != 60 {
				t.Fatalf("step completion_tokens = %v, want 60", step.Metrics.CompletionTokens)
			}
			scionExtra, _ := step.Metrics.Extra["scion"].(map[string]any)
			wantBaseKey := "claude:msg_si:" + reqID
			if got := scionExtra["dedupe_key"]; got != wantBaseKey {
				t.Fatalf("multi-iteration step extra.scion.dedupe_key = %v, want base key %q", got, wantBaseKey)
			}
		})
	}
}

// TestClaudeConverter_SpeedOverridesServiceTier verifies R2: when Claude writes
// both service_tier:"standard" and speed:"fast" on usage, "fast" wins in both
// usage_records and ATIF metrics.extra.scion.service_tier.
func TestClaudeConverter_SpeedOverridesServiceTier(t *testing.T) {
	line := `{"type":"assistant","uuid":"u1","sessionId":"s-speed","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01SPEED0000000000001","message":{"id":"msg_sp","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"fast response"}],"usage":{"input_tokens":50,"output_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"service_tier":"standard","speed":"fast"}}}` + "\n"
	recs := runConvert(t, []convert.File{{
		NativeRelativePath: ".claude/projects/-workspace/s-speed.jsonl",
		Reader:             strings.NewReader(line),
	}}, "2.1.296")

	var gotUsageTier, gotStepTier string
	for _, r := range recs {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil {
			gotUsageTier = r.Usage.ServiceTier
		}
		if r.Type == convert.RecordTypeATIFStep && r.ATIFStep != nil && r.ATIFStep.Metrics != nil {
			if scionExtra, ok := r.ATIFStep.Metrics.Extra["scion"].(map[string]any); ok {
				gotStepTier, _ = scionExtra["service_tier"].(string)
			}
		}
	}
	if gotUsageTier != "fast" {
		t.Fatalf("usage_record service_tier = %q, want %q", gotUsageTier, "fast")
	}
	if gotStepTier != "fast" {
		t.Fatalf("ATIF metrics.extra.scion.service_tier = %q, want %q", gotStepTier, "fast")
	}
}

// TestClaudeConverter_RequestIDShapeGate verifies O1: first-party (req_...),
// Vertex (req_vrtx_...), and Bedrock (req_bdrk_...) request IDs matching the
// shared telemetrycontract.IsTrustedClaudeRequestID shape populate
// native_request_id_raw / rid1:, while malformed IDs do not.
func TestClaudeConverter_RequestIDShapeGate(t *testing.T) {
	lines := strings.Join([]string{
		`{"type":"assistant","uuid":"u1","sessionId":"s-rid","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01VALIDREQ00000001","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"valid"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"assistant","uuid":"u2","sessionId":"s-rid","version":"2.1.296","timestamp":"2026-11-28T10:00:02Z","requestId":"req_vrtx_011ChXRHzxUQJQZkQ74Mh4uk","message":{"id":"msg_2","role":"assistant","model":"claude-haiku-4-5-20251001","content":[{"type":"text","text":"vertex"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"assistant","uuid":"u3","sessionId":"s-rid","version":"2.1.296","timestamp":"2026-11-28T10:00:03Z","requestId":"req_bdrk_011ChXRHzxUQJQZkQ74Mh4uk","message":{"id":"msg_3","role":"assistant","model":"claude-haiku-4-5-20251001","content":[{"type":"text","text":"bedrock"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"assistant","uuid":"u4","sessionId":"s-rid","version":"2.1.296","timestamp":"2026-11-28T10:00:04Z","requestId":"req_short","message":{"id":"msg_4","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"short"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"assistant","uuid":"u5","sessionId":"s-rid","version":"2.1.296","timestamp":"2026-11-28T10:00:05Z","requestId":"req_vrtx_short","message":{"id":"msg_5","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"vertex short"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"assistant","uuid":"u6","sessionId":"s-rid","version":"2.1.296","timestamp":"2026-11-28T10:00:06Z","requestId":"req_other_0123456789abcdef","message":{"id":"msg_6","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"unknown provider"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		"",
	}, "\n")
	recs := runConvert(t, []convert.File{{
		NativeRelativePath: ".claude/projects/-workspace/s-rid.jsonl",
		Reader:             strings.NewReader(lines),
	}}, "2.1.296")

	wantRawByMsg := map[string]string{
		"msg_1": "req_01VALIDREQ00000001",
		"msg_2": "req_vrtx_011ChXRHzxUQJQZkQ74Mh4uk",
		"msg_3": "req_bdrk_011ChXRHzxUQJQZkQ74Mh4uk",
		"msg_4": "",
		"msg_5": "",
		"msg_6": "",
	}
	wantStepRaw := []string{
		"req_01VALIDREQ00000001",
		"req_vrtx_011ChXRHzxUQJQZkQ74Mh4uk",
		"req_bdrk_011ChXRHzxUQJQZkQ74Mh4uk",
		"",
		"",
		"",
	}

	gotUsageCount := 0
	gotStepIdx := 0
	for _, r := range recs {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil {
			gotUsageCount++
			matched := false
			for msgID, wantRaw := range wantRawByMsg {
				if strings.Contains(r.Usage.DedupeKey, msgID) {
					matched = true
					if r.Usage.NativeRequestIDRaw != wantRaw {
						t.Fatalf("%s NativeRequestIDRaw = %q, want %q", msgID, r.Usage.NativeRequestIDRaw, wantRaw)
					}
				}
			}
			if !matched {
				t.Fatalf("unexpected usage record dedupe_key: %q", r.Usage.DedupeKey)
			}
		}
		if r.Type == convert.RecordTypeATIFStep && r.ATIFStep != nil && r.ATIFStep.Metrics != nil {
			scionExtra, _ := r.ATIFStep.Metrics.Extra["scion"].(map[string]any)
			gotRID, _ := scionExtra["native_request_id"].(string)
			wantRID := telemetrycontract.NativeRequestIDHashForHarness("claude", wantStepRaw[gotStepIdx])
			if gotRID != wantRID {
				t.Fatalf("step %d native_request_id = %q, want %q", gotStepIdx+1, gotRID, wantRID)
			}
			gotStepIdx++
		}
	}
	if gotUsageCount != len(wantRawByMsg) {
		t.Fatalf("got %d usage records, want %d", gotUsageCount, len(wantRawByMsg))
	}
	if gotStepIdx != len(wantStepRaw) {
		t.Fatalf("got %d ATIF steps with metrics, want %d", gotStepIdx, len(wantStepRaw))
	}
}

func TestClaudeConverter_VertexFixture(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "sess-vertex.jsonl"))
	if err != nil {
		t.Fatalf("read sess-vertex.jsonl: %v", err)
	}
	recs := runConvert(t, []convert.File{{
		NativeRelativePath: ".claude/projects/-workspace/sess-vertex.jsonl",
		Reader:             bytes.NewReader(data),
		EndOffset:          int64(len(data)),
	}}, "2.1.332")

	wantReqIDs := []string{
		"req_vrtx_011VRTX00000000000000001",
		"req_vrtx_011VRTX00000000000000002",
	}
	var gotUsageRaw []string
	var gotStepRIDs []string
	prevStep := 0
	for _, r := range recs {
		switch r.Type {
		case convert.RecordTypeUsage:
			lineBytes, err := json.Marshal(r.Usage)
			if err != nil {
				t.Fatalf("marshal usage_record: %v", err)
			}
			if _, _, err := telemetrycontract.ValidateUsageRecordLine(lineBytes, "claude"); err != nil {
				t.Fatalf("ValidateUsageRecordLine failed: %v\nline: %s", err, lineBytes)
			}
			gotUsageRaw = append(gotUsageRaw, r.Usage.NativeRequestIDRaw)
		case convert.RecordTypeATIFStep:
			stepBytes, err := atifv18.EncodeStep(r.ATIFStep)
			if err != nil {
				t.Fatalf("encode atif_step: %v", err)
			}
			if err := atifv18.ValidateStepJSON(stepBytes); err != nil {
				t.Fatalf("ValidateStepJSON failed: %v", err)
			}
			if _, err := telemetrycontract.ValidateATIFStep(stepBytes, prevStep); err != nil {
				t.Fatalf("ValidateATIFStep failed: %v", err)
			}
			prevStep = r.ATIFStep.StepID
			if r.ATIFStep.Metrics != nil {
				if scionExtra, ok := r.ATIFStep.Metrics.Extra["scion"].(map[string]any); ok {
					if nid, ok := scionExtra["native_request_id"].(string); ok && nid != "" {
						gotStepRIDs = append(gotStepRIDs, nid)
					}
				}
			}
		}
	}
	if len(gotUsageRaw) != len(wantReqIDs) {
		t.Fatalf("got %d usage records, want %d", len(gotUsageRaw), len(wantReqIDs))
	}
	if len(gotStepRIDs) != len(wantReqIDs) {
		t.Fatalf("got %d ATIF step rid1 values, want %d", len(gotStepRIDs), len(wantReqIDs))
	}
	for i, wantRaw := range wantReqIDs {
		if gotUsageRaw[i] != wantRaw {
			t.Fatalf("usage[%d] NativeRequestIDRaw = %q, want %q", i, gotUsageRaw[i], wantRaw)
		}
		wantRID := telemetrycontract.NativeRequestIDHashForHarness("claude", wantRaw)
		if gotStepRIDs[i] != wantRID {
			t.Fatalf("step[%d] native_request_id = %q, want %q", i, gotStepRIDs[i], wantRID)
		}
	}

	trajs, err := claude.BuildTrajectories(recs)
	if err != nil {
		t.Fatalf("BuildTrajectories: %v", err)
	}
	if len(trajs) != 1 {
		t.Fatalf("got %d trajectories, want 1", len(trajs))
	}
	if err := atifv18.ValidateTrajectory(trajs[0]); err != nil {
		t.Fatalf("ValidateTrajectory: %v", err)
	}
	pretty, err := atifv18.EncodeTrajectoryIndent(trajs[0])
	if err != nil {
		t.Fatalf("EncodeTrajectoryIndent: %v", err)
	}
	if err := atifv18.ValidateTrajectoryJSON(pretty); err != nil {
		t.Fatalf("ValidateTrajectoryJSON: %v", err)
	}
}

// TestClaudeConverter_GenerationsContinueStepIDs verifies O3: multiple
// generations of the same native file continue step_id monotonically per
// session rather than restarting at 1.
func TestClaudeConverter_GenerationsContinueStepIDs(t *testing.T) {
	gen0 := `{"type":"user","uuid":"g0-u","sessionId":"s-gen","version":"2.1.296","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"gen 0 prompt"}}` + "\n" +
		`{"type":"assistant","uuid":"g0-a","sessionId":"s-gen","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01GEN0000000000001","message":{"id":"msg_g0","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"gen 0 reply"}],"usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"
	gen1 := `{"type":"user","uuid":"g1-u","sessionId":"s-gen","version":"2.1.296","timestamp":"2026-11-28T10:01:00Z","message":{"role":"user","content":"gen 1 prompt"}}` + "\n" +
		`{"type":"assistant","uuid":"g1-a","sessionId":"s-gen","version":"2.1.296","timestamp":"2026-11-28T10:01:01Z","requestId":"req_01GEN1000000000001","message":{"id":"msg_g1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"gen 1 reply"}],"usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"

	recs := runConvert(t, []convert.File{
		{NativeRelativePath: ".claude/projects/-workspace/s-gen.jsonl", Generation: 1, Reader: strings.NewReader(gen1)},
		{NativeRelativePath: ".claude/projects/-workspace/s-gen.jsonl", Generation: 0, Reader: strings.NewReader(gen0)},
	}, "2.1.296")

	var ids []int
	for _, r := range recs {
		if r.Type == convert.RecordTypeATIFStep && r.ATIFStep != nil {
			ids = append(ids, r.ATIFStep.StepID)
		}
	}
	want := []int{1, 2, 3, 4}
	if len(ids) != len(want) {
		t.Fatalf("step IDs = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("step IDs = %v, want %v", ids, want)
		}
	}
}

// TestClaudeConverter_MissingTimestampNotFabricated verifies O6: an event with
// a missing/invalid timestamp does not fabricate 1970-01-01T00:00:00Z; instead
// it records a parse error in session_meta.
func TestClaudeConverter_MissingTimestampNotFabricated(t *testing.T) {
	line := `{"type":"assistant","uuid":"u-nots","sessionId":"s-nots","version":"2.1.296","requestId":"req_01NOTS00000000000001","message":{"id":"msg_nots","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"no ts"}],"usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"
	recs := runConvert(t, []convert.File{{
		NativeRelativePath: ".claude/projects/-workspace/s-nots.jsonl",
		Reader:             strings.NewReader(line),
	}}, "2.1.296")

	var parseErrCount int
	for _, r := range recs {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil {
			t.Fatalf("unexpected usage_record with fabricated timestamp: %+v", r.Usage)
		}
		if r.Type == convert.RecordTypeSessionMeta && r.SessionMeta != nil {
			if pe, ok := r.SessionMeta.Stats["parse_error"].(map[string]any); ok {
				if cnt, ok := pe["count"].(int); ok {
					parseErrCount = cnt
				}
			}
		}
	}
	if parseErrCount < 1 {
		t.Fatalf("expected session_meta.parse_error.count >= 1, got %d", parseErrCount)
	}
}

func TestClaudeConverter_VersionGate(t *testing.T) {
	// Untested harness version forces token_status=unverified on every usage_record.
	records := runConvert(t, loadFixtureFiles(t), "3.0.0-alpha")
	usageCount := 0
	for _, r := range records {
		if r.Type != convert.RecordTypeUsage || r.Usage == nil {
			continue
		}
		usageCount++
		if r.Usage.TokenStatus != telemetrycontract.TokenStatusUnverified {
			t.Fatalf("usage_record %s token_status = %q, want %q for untested harness version",
				r.Usage.DedupeKey, r.Usage.TokenStatus, telemetrycontract.TokenStatusUnverified)
		}
	}
	if usageCount == 0 {
		t.Fatal("expected usage records")
	}
}

// TestClaudeConverter_RunWideDedupeUniqueKeys verifies dedupe_key is
// unique across the entire run across (a) two session files, (b) generations 0
// and 1 of the same file, and (c) a late chunk arriving more than 256 distinct
// keys after the first chunk; skips are counted in session_meta.stats.
func TestClaudeConverter_RunWideDedupeUniqueKeys(t *testing.T) {
	dupLine := `{"type":"assistant","uuid":"u-dup","sessionId":"s-dup","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01DUPKEY000000000001","message":{"id":"msg_dup","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":50,"output_tokens":10}}}` + "\n"

	t.Run("across_two_files", func(t *testing.T) {
		recs := runConvert(t, []convert.File{
			{NativeRelativePath: ".claude/projects/-workspace/s-a.jsonl", Reader: strings.NewReader(dupLine)},
			{NativeRelativePath: ".claude/projects/-workspace/s-b.jsonl", Reader: strings.NewReader(dupLine)},
		}, "2.1.296")
		usageCount, skipped := countUsageAndSkips(recs)
		if usageCount != 1 || skipped != 1 {
			t.Fatalf("across_two_files: usageCount=%d skipped=%d, want 1 and 1", usageCount, skipped)
		}
	})

	t.Run("across_generations", func(t *testing.T) {
		recs := runConvert(t, []convert.File{
			{NativeRelativePath: ".claude/projects/-workspace/s-g.jsonl", Generation: 0, Reader: strings.NewReader(dupLine)},
			{NativeRelativePath: ".claude/projects/-workspace/s-g.jsonl", Generation: 1, Reader: strings.NewReader(dupLine)},
		}, "2.1.296")
		usageCount, skipped := countUsageAndSkips(recs)
		if usageCount != 1 || skipped != 1 {
			t.Fatalf("across_generations: usageCount=%d skipped=%d, want 1 and 1", usageCount, skipped)
		}
	})

	t.Run("late_chunk_beyond_256_window", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(dupLine)
		for i := 1; i <= 270; i++ {
			fmt.Fprintf(&sb,
				`{"type":"assistant","uuid":"u-pad-%d","sessionId":"s-win","version":"2.1.296","timestamp":"2026-11-28T10:00:02Z","requestId":"req_%016d","message":{"id":"msg_pad_%d","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"p"}],"usage":{"input_tokens":1,"output_tokens":1}}}`+"\n",
				i, i, i,
			)
		}
		// Late chunk for msg_dup / req_01DUPKEY... arriving >256 keys later:
		sb.WriteString(`{"type":"assistant","uuid":"u-dup-late","sessionId":"s-win","version":"2.1.296","timestamp":"2026-11-28T10:05:00Z","requestId":"req_01DUPKEY000000000001","message":{"id":"msg_dup","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"late"}],"usage":{"input_tokens":50,"output_tokens":12}}}` + "\n")

		recs := runConvert(t, []convert.File{
			{NativeRelativePath: ".claude/projects/-workspace/s-win.jsonl", Reader: strings.NewReader(sb.String())},
		}, "2.1.296")
		seen := map[string]int{}
		for _, r := range recs {
			if r.Type == convert.RecordTypeUsage && r.Usage != nil {
				seen[r.Usage.DedupeKey]++
			}
		}
		if seen["claude:msg_dup:req_01DUPKEY000000000001"] != 1 {
			t.Fatalf("expected exactly 1 row for msg_dup after >256 window, got %d", seen["claude:msg_dup:req_01DUPKEY000000000001"])
		}
		_, skipped := countUsageAndSkips(recs)
		if skipped != 1 {
			t.Fatalf("expected duplicate_usage_skipped == 1, got %d", skipped)
		}
	})
}

func countUsageAndSkips(recs []convert.Record) (usageCount, skipped int) {
	for _, r := range recs {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil {
			usageCount++
		}
		if r.Type == convert.RecordTypeSessionMeta && r.SessionMeta != nil {
			if s, ok := r.SessionMeta.Stats["duplicate_usage_skipped"].(int); ok {
				skipped += s
			}
		}
	}
	return usageCount, skipped
}

// TestClaudeConverter_ReopenedTurnNoDoubleCountATIFMetrics verifies that if a
// tool_result flushes a turn between two chunks of the same message.id, the
// reopened second step does not re-attach the same base key's metrics.
func TestClaudeConverter_ReopenedTurnNoDoubleCountATIFMetrics(t *testing.T) {
	lines := strings.Join([]string{
		`{"type":"assistant","uuid":"u1","sessionId":"s-reopen","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01REOPEN000000000001","message":{"id":"msg_r","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u2","sessionId":"s-reopen","version":"2.1.296","timestamp":"2026-11-28T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`,
		`{"type":"assistant","uuid":"u3","sessionId":"s-reopen","version":"2.1.296","timestamp":"2026-11-28T10:00:03Z","requestId":"req_01REOPEN000000000001","message":{"id":"msg_r","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"trailing chunk"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		"",
	}, "\n")
	recs := runConvert(t, []convert.File{
		{NativeRelativePath: ".claude/projects/-workspace/s-reopen.jsonl", Reader: strings.NewReader(lines)},
	}, "2.1.296")

	stepsWithMetrics := 0
	for _, r := range recs {
		if r.Type == convert.RecordTypeATIFStep && r.ATIFStep != nil && r.ATIFStep.Metrics != nil {
			stepsWithMetrics++
		}
	}
	if stepsWithMetrics != 1 {
		t.Fatalf("stepsWithMetrics = %d, want 1 (reopened turn must not double-count ATIF metrics)", stepsWithMetrics)
	}
}

// TestClaudeConverter_AssistantSyntheticAPIError verifies Claude Code 2.1's
// real API-error shape (type:"assistant", isApiErrorMessage:true,
// model:"<synthetic>") emits a status:"error" usage_record without creating a
// synthetic ATIF step.
func TestClaudeConverter_AssistantSyntheticAPIError(t *testing.T) {
	line := `{"type":"assistant","uuid":"u-err","sessionId":"s-err","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01SYNERR000000000001","isApiErrorMessage":true,"message":{"id":"msg_syn_err","role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"API Error: 529 Overloaded"}]}}` + "\n"
	recs := runConvert(t, []convert.File{
		{NativeRelativePath: ".claude/projects/-workspace/s-err.jsonl", Reader: strings.NewReader(line)},
	}, "2.1.296")

	var usageRec *telemetrycontract.UsageRecordInput
	stepCount := 0
	for _, r := range recs {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil {
			usageRec = r.Usage
		}
		if r.Type == convert.RecordTypeATIFStep {
			stepCount++
		}
	}
	if usageRec == nil {
		t.Fatal("expected status:error usage_record for assistant isApiErrorMessage:<synthetic>")
	}
	if usageRec.Status != telemetrycontract.UsageRecordStatusError || usageRec.Model != "unknown" || usageRec.TokenStatus != telemetrycontract.TokenStatusNotReported {
		t.Fatalf("unexpected error usage_record: %+v", usageRec)
	}
	if stepCount != 0 {
		t.Fatalf("expected 0 ATIF steps for synthetic API error, got %d", stepCount)
	}
}

// TestClaudeConverter_IterationsEventLevelCostAllocation verifies event-level
// costUSD is preserved and allocated proportionally across iterations when
// per-iteration costUSD is absent.
func TestClaudeConverter_IterationsEventLevelCostAllocation(t *testing.T) {
	line := `{"type":"assistant","uuid":"u-ic","sessionId":"s-ic","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01ITERCOST00000001","costUSD":0.0045,"message":{"id":"msg_ic","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":300,"output_tokens":100,"iterations":[{"type":"advisor_message","model":"claude-opus-4-6","input_tokens":100,"output_tokens":0},{"type":"message","model":"claude-sonnet-4-6","input_tokens":200,"output_tokens":100}]}}}` + "\n"
	recs := runConvert(t, []convert.File{
		{NativeRelativePath: ".claude/projects/-workspace/s-ic.jsonl", Reader: strings.NewReader(line)},
	}, "2.1.296")

	var totalMicros int64
	count := 0
	for _, r := range recs {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil {
			count++
			if r.Usage.ReportedCostMicros == nil {
				t.Fatalf("iteration %s missing allocated reported_cost_micros", r.Usage.DedupeKey)
			}
			totalMicros += *r.Usage.ReportedCostMicros
		}
	}
	if count != 2 || totalMicros != 4500 {
		t.Fatalf("iterations count=%d totalMicros=%d, want 2 and 4500", count, totalMicros)
	}
}

// TestClaudeConverter_UnparseableStepTimestampOmitted verifies unparseable
// timestamps are omitted on ATIF steps instead of emitted verbatim.
func TestClaudeConverter_UnparseableStepTimestampOmitted(t *testing.T) {
	line := `{"type":"user","uuid":"u-badts","sessionId":"s-badts","version":"2.1.296","timestamp":"not-a-timestamp","message":{"role":"user","content":"hello"}}` + "\n"
	recs := runConvert(t, []convert.File{
		{NativeRelativePath: ".claude/projects/-workspace/s-badts.jsonl", Reader: strings.NewReader(line)},
	}, "2.1.296")

	for _, r := range recs {
		if r.Type == convert.RecordTypeATIFStep && r.ATIFStep != nil {
			if r.ATIFStep.Timestamp != nil {
				t.Fatalf("expected unparseable timestamp to be omitted, got %q", *r.ATIFStep.Timestamp)
			}
			b, err := atifv18.EncodeStep(r.ATIFStep)
			if err != nil {
				t.Fatalf("encode step: %v", err)
			}
			if err := atifv18.ValidateStepJSON(b); err != nil {
				t.Fatalf("ValidateStepJSON failed: %v", err)
			}
		}
	}
}

// TestClaudeConverter_SwitchSessionNormalizesNextSIDWithInvalidUTF8Path
// verifies that switchSessionIfNeeded compares the normalized nextSID against
// st.sessionID so a raw invalid-UTF-8 path whose filename-derived session ID
// normalized to U+FFFD does not trigger spurious mid-turn flushes when events
// carry the matching UTF-8 sessionId.
func TestClaudeConverter_SwitchSessionNormalizesNextSIDWithInvalidUTF8Path(t *testing.T) {
	// Raw path contains invalid UTF-8 byte 0xff in the filename stem;
	// NormalizeID turns "s\xff" into "s\ufffd".
	rawPath := ".claude/projects/-workspace/s\xff.jsonl"
	// Streaming assistant chunks for the SAME msg_1 carrying sessionId "s\ufffd"
	// must collapse into ONE assistant turn (not flush mid-turn on every chunk).
	lines := strings.Join([]string{
		`{"type":"assistant","uuid":"a1","sessionId":"s` + "\ufffd" + `","requestId":"req_01AAAAAAAAAAAAAAAA","timestamp":"2026-11-30T06:00:00Z","version":"2.1.296","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"part1"}],"usage":{"input_tokens":10,"output_tokens":3}}}`,
		`{"type":"assistant","uuid":"a2","sessionId":"s` + "\ufffd" + `","requestId":"req_01AAAAAAAAAAAAAAAA","timestamp":"2026-11-30T06:00:01Z","version":"2.1.296","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"part1 part2"}],"usage":{"input_tokens":10,"output_tokens":6}}}`,
	}, "\n") + "\n"

	recs := runConvert(t, []convert.File{
		{NativeRelativePath: rawPath, Reader: strings.NewReader(lines)},
	}, "2.1.296")

	var steps, usages, metas int
	for _, r := range recs {
		switch r.Type {
		case convert.RecordTypeATIFStep:
			steps++
			if r.SessionID != "s\ufffd" {
				t.Errorf("step session_id = %q, want %q", r.SessionID, "s\ufffd")
			}
		case convert.RecordTypeUsage:
			usages++
			if r.Usage.Output == nil || *r.Usage.Output != 6 {
				t.Errorf("usage output = %v, want 6 (collapsed final streaming chunk)", r.Usage.Output)
			}
		case convert.RecordTypeSessionMeta:
			metas++
			if r.SessionMeta.SessionID != "s\ufffd" {
				t.Errorf("meta session_id = %q, want %q", r.SessionMeta.SessionID, "s\ufffd")
			}
		}
	}
	if steps != 1 || usages != 1 || metas != 1 {
		t.Fatalf("expected 1 collapsed step, 1 usage, 1 meta; got steps=%d usages=%d metas=%d", steps, usages, metas)
	}
}
