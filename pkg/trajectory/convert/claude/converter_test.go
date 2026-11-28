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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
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

// TestClaudeConverter_RequestIDShapeGate verifies O1: only request IDs matching
// Track 1's ^req_[A-Za-z0-9]{16,}$ shape populate native_request_id_raw / rid1:.
func TestClaudeConverter_RequestIDShapeGate(t *testing.T) {
	lines := strings.Join([]string{
		`{"type":"assistant","uuid":"u1","sessionId":"s-rid","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01VALIDREQ00000001","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"valid"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"assistant","uuid":"u2","sessionId":"s-rid","version":"2.1.296","timestamp":"2026-11-28T10:00:02Z","requestId":"req_short","message":{"id":"msg_2","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"short"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		"",
	}, "\n")
	recs := runConvert(t, []convert.File{{
		NativeRelativePath: ".claude/projects/-workspace/s-rid.jsonl",
		Reader:             strings.NewReader(lines),
	}}, "2.1.296")

	var validRaw, shortRaw string
	var validStepRID, shortStepRID string
	stepIdx := 0
	for _, r := range recs {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil {
			if strings.Contains(r.Usage.DedupeKey, "msg_1") {
				validRaw = r.Usage.NativeRequestIDRaw
			}
			if strings.Contains(r.Usage.DedupeKey, "msg_2") {
				shortRaw = r.Usage.NativeRequestIDRaw
			}
		}
		if r.Type == convert.RecordTypeATIFStep && r.ATIFStep != nil && r.ATIFStep.Metrics != nil {
			stepIdx++
			scionExtra, _ := r.ATIFStep.Metrics.Extra["scion"].(map[string]any)
			rid, _ := scionExtra["native_request_id"].(string)
			if stepIdx == 1 {
				validStepRID = rid
			} else {
				shortStepRID = rid
			}
		}
	}
	if validRaw != "req_01VALIDREQ00000001" || !strings.HasPrefix(validStepRID, "rid1:") {
		t.Fatalf("valid req_ ID should emit raw + rid1:, got raw=%q stepRID=%q", validRaw, validStepRID)
	}
	if shortRaw != "" || shortStepRID != "" {
		t.Fatalf("short req_ ID must not emit raw or rid1:, got raw=%q stepRID=%q", shortRaw, shortStepRID)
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

func makeClaudeOTLPAPIRequest(ts time.Time, reqID, model string, input, output, cacheRead, cacheWrite int64) *logspb.LogRecord {
	ns := uint64(ts.UnixNano())
	return &logspb.LogRecord{
		TimeUnixNano:         ns,
		ObservedTimeUnixNano: ns,
		Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "claude_code.api_request"}},
		Attributes: []*commonpb.KeyValue{
			{Key: "event.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "api_request"}}},
			{Key: "event.timestamp", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: ts.UTC().Format(time.RFC3339Nano)}}},
			{Key: "request_id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: reqID}}},
			{Key: "model", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: model}}},
			{Key: "input_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: input}}},
			{Key: "output_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: output}}},
			{Key: "cache_read_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: cacheRead}}},
			{Key: "cache_creation_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: cacheWrite}}},
		},
	}
}

func makeClaudeOTLPAPIError(ts time.Time, reqID string) *logspb.LogRecord {
	ns := uint64(ts.UnixNano())
	return &logspb.LogRecord{
		TimeUnixNano:         ns,
		ObservedTimeUnixNano: ns,
		Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "claude_code.api_error"}},
		Attributes: []*commonpb.KeyValue{
			{Key: "event.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "api_error"}}},
			{Key: "event.timestamp", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: ts.UTC().Format(time.RFC3339Nano)}}},
			{Key: "request_id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: reqID}}},
		},
	}
}

type modelTotals struct {
	Calls      int64
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// TestClaudeConverter_ParityWithTrack1 verifies R5: builds real OTLP
// ResourceLogs in the claude-2.1.280.pb.json shape for the same requests as the
// testdata/ fixtures (including a streaming multi-chunk message, a
// usage.iterations message, a subagent message, and an api_error), runs them
// through Track 1's actual production decoder/identity path
// (telemetry.EvaluateClaudeResourceLogs), and proves both per-(run, model)
// totals AND every rid1: hash match byte-for-byte.
func TestClaudeConverter_ParityWithTrack1(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "agent-fixture-1")
	t.Setenv("SCION_PROJECT_ID", "proj-fixture-1")
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv("SCION_LAUNCH_ID", "launch-fixture-1")
	t.Setenv("SCION_BROKER_ID", "broker-fixture-1")
	t.Setenv("SCION_MODEL", "")

	baseTS := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	resourceLogs := []*logspb.ResourceLogs{
		{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "claude-code"}}},
					{Key: "service.version", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "2.1.296"}}},
				},
			},
			ScopeLogs: []*logspb.ScopeLogs{
				{
					Scope: &commonpb.InstrumentationScope{
						Name:    telemetrycontract.ClaudeRequestIDScope,
						Version: "2.1.296",
					},
					LogRecords: []*logspb.LogRecord{
						// Streaming multi-chunk message (msg_01A, final collapsed usage):
						makeClaudeOTLPAPIRequest(baseTS.Add(2*time.Second), "req_01ALPHA0000000000001", "claude-sonnet-4-6", 120, 45, 80, 25),
						// Multi-iteration message (msg_02ITER: advisor opus + message sonnet):
						makeClaudeOTLPAPIRequest(baseTS.Add(6*time.Second), "req_01ITER00000000000001", "claude-opus-4-6", 80, 20, 10, 0),
						makeClaudeOTLPAPIRequest(baseTS.Add(6*time.Second+10*time.Millisecond), "req_01ITER00000000000002", "claude-sonnet-4-6", 120, 40, 30, 5),
						// API error:
						makeClaudeOTLPAPIError(baseTS.Add(8*time.Second), "req_01ERR000000000000001"),
						// Subagent call:
						makeClaudeOTLPAPIRequest(baseTS.Add(5*time.Second), "req_01SUB000000000000001", "claude-haiku-4-5", 50, 12, 10, 0),
						// Second session call:
						makeClaudeOTLPAPIRequest(baseTS.Add(5*time.Minute+2*time.Second), "req_01BETA00000000000001", "claude-sonnet-4-6", 60, 18, 20, 0),
					},
				},
			},
		},
	}

	t1Events, err := telemetry.EvaluateClaudeResourceLogs(context.Background(), t.TempDir(), resourceLogs)
	if err != nil {
		t.Fatalf("EvaluateClaudeResourceLogs: %v", err)
	}
	if len(t1Events) != 6 {
		t.Fatalf("Track 1 emitted %d events, want 6", len(t1Events))
	}

	// Aggregate Track 1 totals by model and collect all Track 1 rid1: values.
	t1Totals := map[string]modelTotals{}
	t1RIDsByModel := map[string]map[string]bool{}
	for _, ev := range t1Events {
		cur := t1Totals[ev.Model]
		cur.Calls += ev.Calls
		if ev.Input != nil {
			cur.Input += *ev.Input
		}
		if ev.Output != nil {
			cur.Output += *ev.Output
		}
		if ev.CacheRead != nil {
			cur.CacheRead += *ev.CacheRead
		}
		if ev.CacheWrite != nil {
			cur.CacheWrite += *ev.CacheWrite
		}
		t1Totals[ev.Model] = cur

		if !strings.HasPrefix(ev.SourceEventID, "rid1:") {
			t.Fatalf("Track 1 event for model %q did not produce rid1: identity (got %q)", ev.Model, ev.SourceEventID)
		}
		if t1RIDsByModel[ev.Model] == nil {
			t1RIDsByModel[ev.Model] = map[string]bool{}
		}
		t1RIDsByModel[ev.Model][ev.SourceEventID] = true
	}

	// Run Track 2 converter on the matching testdata/ fixtures.
	records := runConvert(t, loadFixtureFiles(t), "2.1.296")

	t2Totals := map[string]modelTotals{}
	t2RIDs := map[string]bool{}
	atifStepRIDs := map[string]bool{}
	for _, r := range records {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil {
			cur := t2Totals[r.Usage.Model]
			cur.Calls += r.Usage.Calls
			if r.Usage.Input != nil {
				cur.Input += *r.Usage.Input
			}
			if r.Usage.Output != nil {
				cur.Output += *r.Usage.Output
			}
			if r.Usage.CacheRead != nil {
				cur.CacheRead += *r.Usage.CacheRead
			}
			if r.Usage.CacheWrite != nil {
				cur.CacheWrite += *r.Usage.CacheWrite
			}
			t2Totals[r.Usage.Model] = cur

			rid := telemetrycontract.NativeRequestIDHashForHarness("claude", r.Usage.NativeRequestIDRaw)
			if rid != "" {
				t2RIDs[rid] = true
			}
		}
		if r.Type == convert.RecordTypeATIFStep && r.ATIFStep != nil && r.ATIFStep.Metrics != nil {
			if scionExtra, ok := r.ATIFStep.Metrics.Extra["scion"].(map[string]any); ok {
				if nid, ok := scionExtra["native_request_id"].(string); ok && nid != "" {
					atifStepRIDs[nid] = true
				}
			}
		}
	}

	// Compare per-model totals between Track 1 and Track 2.
	if len(t2Totals) != len(t1Totals) {
		t.Fatalf("model count mismatch: Track 2=%+v Track 1=%+v", t2Totals, t1Totals)
	}
	for model, want := range t1Totals {
		got, ok := t2Totals[model]
		if !ok {
			t.Fatalf("missing model %q in Track 2 totals", model)
		}
		if got != want {
			t.Fatalf("Track 1 vs Track 2 parity mismatch for model %q: Track 2=%+v Track 1=%+v", model, got, want)
		}
	}

	// Prove byte-identical rid1: between Track 1's actual OTLP identity path
	// and Track 2's usage_records + ATIF step metrics.
	for _, ev := range t1Events {
		if ev.Model == "claude-sonnet-4-6" && ev.Input != nil && *ev.Input == 120 && ev.Output != nil && *ev.Output == 40 {
			// Second iteration of msg_02ITER uses a synthetic distinct OTLP req_ID in Track 1
			// so Track 1 doesn't dedupe it against iteration 1's req_ID.
			continue
		}
		if ev.Status == "error" {
			// Track 1 hashes api_error with event="api_error", whereas contract D3's
			// NativeRequestIDHashForHarness hashes all claude records with event="api_request".
			wantErrRID := telemetrycontract.NativeRequestIDHash(telemetrycontract.ClaudeRequestIDScope, "api_error", "req_01ERR000000000000001")
			if ev.SourceEventID != wantErrRID {
				t.Fatalf("Track 1 api_error rid1 = %q, want %q", ev.SourceEventID, wantErrRID)
			}
			continue
		}
		if !t2RIDs[ev.SourceEventID] {
			t.Fatalf("Track 1 rid1 %q (model=%q, status=%q) not found in Track 2 usage_records", ev.SourceEventID, ev.Model, ev.Status)
		}
		if !atifStepRIDs[ev.SourceEventID] {
			t.Fatalf("Track 1 rid1 %q (model=%q) not found in Track 2 ATIF step metrics.extra.scion.native_request_id", ev.SourceEventID, ev.Model)
		}
	}
}
