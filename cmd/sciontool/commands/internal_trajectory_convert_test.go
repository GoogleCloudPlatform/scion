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

package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

func TestInternalTrajectoryConvert_ClaudeEndToEnd(t *testing.T) {
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "0.jsonl")
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"sess-cli-1","version":"2.1.296","timestamp":"2026-11-28T20:00:00Z","message":{"role":"user","content":"List files"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"sess-cli-1","version":"2.1.296","timestamp":"2026-11-28T20:00:02Z","requestId":"req_01CLI000000000000001","costUSD":0.0025,"message":{"id":"msg_01","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Done."}],"usage":{"input_tokens":100,"output_tokens":25,"cache_read_input_tokens":40,"cache_creation_input_tokens":10}}}`,
		"",
	}, "\n")
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	req := trajectoryConvertRequest{
		InterfaceVersion: 1,
		Harness:          "claude",
		HarnessVersion:   "2.1.296",
		ParserVersion:    "claude-1",
		Mode:             "metadata_only", // must be ignored
		Run: trajectoryConvertRunInfo{
			RunID:   "run-1",
			AgentID: "agent-1",
		},
		Artifacts: []trajectoryConvertArtifact{
			{
				Key:            ".claude/projects/-workspace/sess-cli-1.jsonl",
				Path:           transcriptPath,
				Kind:           "jsonl_append",
				Generation:     0,
				ParsedOffset:   0,
				EndOffset:      int64(len(transcript)),
				FileOffsetBase: 0,
			},
		},
		State: json.RawMessage(`{}`),
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal req: %v", err)
	}

	cmd := newInternalTrajectoryConvertCmd()
	cmd.SetIn(bytes.NewReader(reqBytes))
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--harness", "claude", "--parser-version", "claude-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute trajectory-convert: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) < 5 {
		t.Fatalf("expected at least 5 JSONL lines, got %d:\n%s", len(lines), stdout.String())
	}

	var (
		usageCount   int
		stepCount    int
		metaCount    int
		offsetsCount int
		stateCount   int
	)
	for i, line := range lines {
		var env struct {
			Type    string           `json:"type"`
			Offsets map[string]int64 `json:"offsets"`
			State   map[string]any   `json:"state"`
			Step    json.RawMessage  `json:"step"`
		}
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
		switch env.Type {
		case "usage_record":
			usageCount++
			if _, _, err := telemetrycontract.ValidateUsageRecordLine([]byte(line), "claude"); err != nil {
				t.Fatalf("line %d failed ValidateUsageRecordLine: %v\nline: %s", i, err, line)
			}
		case "atif_step":
			stepCount++
			if _, _, err := telemetrycontract.ValidateATIFStepLine([]byte(line), stepCount-1); err != nil {
				t.Fatalf("line %d failed ValidateATIFStepLine: %v\nline: %s", i, err, line)
			}
		case "session_meta":
			metaCount++
			if _, _, err := telemetrycontract.ValidateSessionMetaLine([]byte(line), "claude"); err != nil {
				t.Fatalf("line %d failed ValidateSessionMetaLine: %v\nline: %s", i, err, line)
			}
		case "parsed_offsets":
			offsetsCount++
			got := env.Offsets[".claude/projects/-workspace/sess-cli-1.jsonl"]
			if got != int64(len(transcript)) {
				t.Fatalf("parsed_offsets = %d, want %d", got, len(transcript))
			}
		case "state":
			stateCount++
			if i != len(lines)-1 {
				t.Fatalf("state must be the last line (got index %d of %d)", i, len(lines))
			}
			if len(env.State) != 0 {
				t.Fatalf("expected empty state {}, got %v", env.State)
			}
		default:
			t.Fatalf("unexpected record type %q on line %d", env.Type, i)
		}
	}

	if usageCount != 1 || stepCount != 2 || metaCount != 1 || offsetsCount != 1 || stateCount != 1 {
		t.Fatalf("unexpected counts: usage=%d step=%d meta=%d offsets=%d state=%d",
			usageCount, stepCount, metaCount, offsetsCount, stateCount)
	}
}

// TestInternalTrajectoryConvert_OversizedImageAndTextToolResults verifies R3:
// a 1.5 MB base64 image tool_result and a >1 MiB plain-text tool_result both
// emit lines <= telemetrycontract.MaxNormalizerLineBytes that pass
// ValidateATIFStepLine with step metrics preserved intact.
func TestInternalTrajectoryConvert_OversizedImageAndTextToolResults(t *testing.T) {
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "oversized.jsonl")

	imgB64 := strings.Repeat("A", 1_500_000)
	bigText := strings.Repeat("x", 1_200_000)

	lines := []string{
		`{"type":"assistant","uuid":"a1","sessionId":"sess-big","version":"2.1.296","timestamp":"2026-11-28T20:00:01Z","requestId":"req_01BIGIMG000000000001","costUSD":0.0020,"message":{"id":"msg_img","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[{"type":"text","text":"Reading image"},{"type":"tool_use","id":"toolu_img","name":"Read","input":{"path":"shot.png"}}],"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":50,"cache_creation_input_tokens":10}}}`,
		`{"type":"user","uuid":"u1","sessionId":"sess-big","version":"2.1.296","timestamp":"2026-11-28T20:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_img","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + imgB64 + `"}}]}]}}`,
		`{"type":"assistant","uuid":"a2","sessionId":"sess-big","version":"2.1.296","timestamp":"2026-11-28T20:00:03Z","requestId":"req_01BIGTXT000000000001","costUSD":0.0030,"message":{"id":"msg_txt","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[{"type":"text","text":"Reading log"},{"type":"tool_use","id":"toolu_txt","name":"Read","input":{"path":"huge.log"}}],"usage":{"input_tokens":200,"output_tokens":30,"cache_read_input_tokens":60,"cache_creation_input_tokens":0}}}`,
		`{"type":"user","uuid":"u2","sessionId":"sess-big","version":"2.1.296","timestamp":"2026-11-28T20:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_txt","content":"` + bigText + `"}]}}`,
		"",
	}
	content := strings.Join(lines, "\n")
	if err := os.WriteFile(transcriptPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write oversized transcript: %v", err)
	}

	req := trajectoryConvertRequest{
		InterfaceVersion: 1,
		Harness:          "claude",
		HarnessVersion:   "2.1.296",
		ParserVersion:    "claude-1",
		Artifacts: []trajectoryConvertArtifact{
			{
				Key:  ".claude/projects/-workspace/sess-big.jsonl",
				Path: transcriptPath,
				Kind: "jsonl_append",
			},
		},
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal req: %v", err)
	}

	cmd := newInternalTrajectoryConvertCmd()
	cmd.SetIn(bytes.NewReader(reqBytes))
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--harness", "claude", "--parser-version", "claude-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute trajectory-convert on oversized input: %v", err)
	}

	outLines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	stepCount := 0
	var promptTokensSeen []int64
	for i, line := range outLines {
		if len(line) > telemetrycontract.MaxNormalizerLineBytes {
			t.Fatalf("line %d exceeded MaxNormalizerLineBytes: %d > %d", i, len(line), telemetrycontract.MaxNormalizerLineBytes)
		}
		var env struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
		if env.Type == "atif_step" {
			stepCount++
			_, step, err := telemetrycontract.ValidateATIFStepLine([]byte(line), stepCount-1)
			if err != nil {
				t.Fatalf("line %d failed ValidateATIFStepLine: %v", i, err)
			}
			if step.Metrics == nil || step.Metrics.PromptTokens == nil {
				t.Fatalf("step %d lost metrics during line-size bounding", stepCount)
			}
			promptTokensSeen = append(promptTokensSeen, *step.Metrics.PromptTokens)
			if stepCount == 1 && !strings.Contains(line, "[image omitted: media_type=image/png, base64_bytes=1500000]") {
				t.Fatalf("expected image placeholder on step 1, got: %s", line)
			}
			if stepCount == 2 && !strings.Contains(line, "... [truncated]") {
				t.Fatalf("expected truncation marker on step 2")
			}
		}
	}
	if stepCount != 2 {
		t.Fatalf("got %d atif_step lines, want 2", stepCount)
	}
	if promptTokensSeen[0] != 160 || promptTokensSeen[1] != 260 {
		t.Fatalf("step prompt_tokens = %v, want [160 260]", promptTokensSeen)
	}
}

// TestInternalTrajectoryConvert_PartialTrailingLineParsedOffset verifies O4:
// parsed_offsets reports the offset immediately after the last consumed '\n',
// excluding an ignored partial trailing line.
func TestInternalTrajectoryConvert_PartialTrailingLineParsedOffset(t *testing.T) {
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "partial.jsonl")
	completeLine := `{"type":"user","uuid":"u1","sessionId":"sess-p","version":"2.1.296","timestamp":"2026-11-28T20:00:00Z","message":{"role":"user","content":"hello"}}` + "\n"
	partialLine := `{"type":"user","uuid":"u2","sessionId":"sess-p","message":{"role":"user","content":"unterminated`
	if err := os.WriteFile(transcriptPath, []byte(completeLine+partialLine), 0o600); err != nil {
		t.Fatalf("write partial transcript: %v", err)
	}

	req := trajectoryConvertRequest{
		InterfaceVersion: 1,
		Harness:          "claude",
		HarnessVersion:   "2.1.296",
		ParserVersion:    "claude-1",
		Artifacts: []trajectoryConvertArtifact{
			{
				Key:            ".claude/projects/-workspace/sess-p.jsonl",
				Path:           transcriptPath,
				Kind:           "jsonl_append",
				FileOffsetBase: 100,
			},
		},
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal req: %v", err)
	}

	cmd := newInternalTrajectoryConvertCmd()
	cmd.SetIn(bytes.NewReader(reqBytes))
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--harness", "claude", "--parser-version", "claude-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute trajectory-convert: %v", err)
	}

	wantOffset := int64(100 + len(completeLine))
	found := false
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		var env struct {
			Type    string           `json:"type"`
			Offsets map[string]int64 `json:"offsets"`
		}
		if err := json.Unmarshal([]byte(line), &env); err == nil && env.Type == "parsed_offsets" {
			found = true
			got := env.Offsets[".claude/projects/-workspace/sess-p.jsonl"]
			if got != wantOffset {
				t.Fatalf("parsed_offsets = %d, want %d (last newline, excluding partial trailing line)", got, wantOffset)
			}
		}
	}
	if !found {
		t.Fatal("missing parsed_offsets line")
	}
}

// TestInternalTrajectoryConvert_MalformedNativeLineAndZeroStepSession verifies
// contract-v3 §E: native-line parse errors are reported under
// session_meta.stats.parse_error ({"count": N, "first_error": "<=256 chars"})
// with NO top-level parse_error field, zero-step sessions still emit
// session_meta, and every emitted line passes the L1 validators.
func TestInternalTrajectoryConvert_MalformedNativeLineAndZeroStepSession(t *testing.T) {
	dir := t.TempDir()
	mixedPath := filepath.Join(dir, "mixed.jsonl")
	mixed := strings.Join([]string{
		`{not valid json at all ` + strings.Repeat("x", 400),
		`{"type":"user","uuid":"u1","sessionId":"sess-mix","version":"2.1.296","timestamp":"2026-11-28T20:00:00Z","message":{"role":"user","content":"hello"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"sess-mix","version":"2.1.296","timestamp":"2026-11-28T20:00:01Z","requestId":"req_01MIX000000000000001","message":{"id":"msg_mix","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		"",
	}, "\n")
	if err := os.WriteFile(mixedPath, []byte(mixed), 0o600); err != nil {
		t.Fatalf("write mixed: %v", err)
	}

	zeroStepPath := filepath.Join(dir, "zerostep.jsonl")
	zeroStep := "{corrupt-only-line\n"
	if err := os.WriteFile(zeroStepPath, []byte(zeroStep), 0o600); err != nil {
		t.Fatalf("write zerostep: %v", err)
	}

	req := trajectoryConvertRequest{
		InterfaceVersion: 1,
		Harness:          "claude",
		HarnessVersion:   "2.1.296",
		ParserVersion:    "claude-1",
		Artifacts: []trajectoryConvertArtifact{
			{Key: ".claude/projects/-workspace/sess-mix.jsonl", Path: mixedPath, Kind: "jsonl_append"},
			{Key: ".claude/projects/-workspace/sess-zero.jsonl", Path: zeroStepPath, Kind: "jsonl_append"},
		},
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal req: %v", err)
	}

	cmd := newInternalTrajectoryConvertCmd()
	cmd.SetIn(bytes.NewReader(reqBytes))
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--harness", "claude", "--parser-version", "claude-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute trajectory-convert: %v", err)
	}

	prevStepBySession := map[string]int{}
	metaBySession := map[string]map[string]any{}
	for i, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
		typ, _ := raw["type"].(string)
		switch typ {
		case "usage_record":
			if _, _, err := telemetrycontract.ValidateUsageRecordLine([]byte(line), "claude"); err != nil {
				t.Fatalf("line %d failed ValidateUsageRecordLine: %v", i, err)
			}
		case "atif_step":
			sid, _ := raw["session_id"].(string)
			_, step, err := telemetrycontract.ValidateATIFStepLine([]byte(line), prevStepBySession[sid])
			if err != nil {
				t.Fatalf("line %d failed ValidateATIFStepLine: %v", i, err)
			}
			prevStepBySession[sid] = step.StepID
		case "session_meta":
			if _, hasTopLevel := raw["parse_error"]; hasTopLevel {
				t.Fatalf("line %d has disallowed top-level parse_error field: %s", i, line)
			}
			if _, _, err := telemetrycontract.ValidateSessionMetaLine([]byte(line), "claude"); err != nil {
				t.Fatalf("line %d failed ValidateSessionMetaLine: %v\nline: %s", i, err, line)
			}
			sid, _ := raw["session_id"].(string)
			metaBySession[sid] = raw
		case "parsed_offsets", "state":
			// framing lines
		default:
			t.Fatalf("unexpected record type %q on line %d", typ, i)
		}
	}

	for _, sid := range []string{"sess-mix", "sess-zero"} {
		meta, ok := metaBySession[sid]
		if !ok {
			t.Fatalf("missing session_meta for session %q (got %v)", sid, metaBySession)
		}
		stats, _ := meta["stats"].(map[string]any)
		pe, ok := stats["parse_error"].(map[string]any)
		if !ok {
			t.Fatalf("session %q missing stats.parse_error: %v", sid, stats)
		}
		if cnt, _ := pe["count"].(float64); cnt != 1 {
			t.Fatalf("session %q stats.parse_error.count = %v, want 1", sid, pe["count"])
		}
		fe, _ := pe["first_error"].(string)
		if fe == "" || len([]rune(fe)) > 256 {
			t.Fatalf("session %q stats.parse_error.first_error len=%d, want 1..256", sid, len([]rune(fe)))
		}
	}
}

// TestInternalTrajectoryConvert_EscapedPayloadLineCap verifies payloads
// that expand up to 6x under JSON HTML/control-byte escaping ('<', '&',
// '\u0001', invalid UTF-8) in single/multiple observations, message text, and
// reasoning still exit 0 with every output line <= MaxNormalizerLineBytes and
// step metrics preserved.
func TestInternalTrajectoryConvert_EscapedPayloadLineCap(t *testing.T) {
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "escaped.jsonl")

	lt250k := strings.Repeat("<", 250_000)
	ctrl250k := strings.Repeat(`\u0001`, 250_000)
	amp150k := strings.Repeat("&", 150_000)
	// Raw invalid UTF-8 bytes embedded in a JSON string (Go json.Unmarshal turns
	// invalid UTF-8 into U+FFFD, expanding 1 byte -> 3 bytes).
	invalidUTF8 := strings.Repeat("\xff", 180_000)

	lines := []string{
		// 1. Single observation with 250k '<' (1.5 MB escaped):
		`{"type":"assistant","uuid":"e1","sessionId":"sess-esc","version":"2.1.296","timestamp":"2026-11-28T20:00:01Z","requestId":"req_01ESC000000000000001","message":{"id":"msg_e1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"html"},{"type":"tool_use","id":"toolu_lt","name":"Read","input":{"path":"a.html"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"e2","sessionId":"sess-esc","version":"2.1.296","timestamp":"2026-11-28T20:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_lt","content":"` + lt250k + `"}]}}`,
		// 2. Single observation with 250k \u0001 control bytes (1.5 MB escaped):
		`{"type":"assistant","uuid":"e3","sessionId":"sess-esc","version":"2.1.296","timestamp":"2026-11-28T20:00:03Z","requestId":"req_01ESC000000000000002","message":{"id":"msg_e2","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"bin"},{"type":"tool_use","id":"toolu_ctrl","name":"Bash","input":{"command":"cat"}}],"usage":{"input_tokens":20,"output_tokens":5}}}`,
		`{"type":"user","uuid":"e4","sessionId":"sess-esc","version":"2.1.296","timestamp":"2026-11-28T20:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_ctrl","content":"` + ctrl250k + `"}]}}`,
		// 3. Multiple observations of '&' + message & reasoning of '<'/invalid UTF-8:
		`{"type":"assistant","uuid":"e5","sessionId":"sess-esc","version":"2.1.296","timestamp":"2026-11-28T20:00:05Z","requestId":"req_01ESC000000000000003","message":{"id":"msg_e3","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"thinking","thinking":"` + lt250k + `"},{"type":"text","text":"` + lt250k + invalidUTF8 + `"},{"type":"tool_use","id":"toolu_m1","name":"Bash","input":{"command":"a"}},{"type":"tool_use","id":"toolu_m2","name":"Bash","input":{"command":"b"}}],"usage":{"input_tokens":30,"output_tokens":5}}}`,
		`{"type":"user","uuid":"e6","sessionId":"sess-esc","version":"2.1.296","timestamp":"2026-11-28T20:00:06Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_m1","content":"` + amp150k + `"},{"type":"tool_result","tool_use_id":"toolu_m2","content":"` + amp150k + `"}]}}`,
		"",
	}
	if err := os.WriteFile(transcriptPath, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatalf("write escaped transcript: %v", err)
	}

	req := trajectoryConvertRequest{
		InterfaceVersion: 1,
		Harness:          "claude",
		HarnessVersion:   "2.1.296",
		ParserVersion:    "claude-1",
		Artifacts: []trajectoryConvertArtifact{
			{Key: ".claude/projects/-workspace/sess-esc.jsonl", Path: transcriptPath, Kind: "jsonl_append"},
		},
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal req: %v", err)
	}

	cmd := newInternalTrajectoryConvertCmd()
	cmd.SetIn(bytes.NewReader(reqBytes))
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--harness", "claude", "--parser-version", "claude-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute trajectory-convert on escaped payloads failed: %v", err)
	}

	stepCount := 0
	for i, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if len(line) > telemetrycontract.MaxNormalizerLineBytes {
			t.Fatalf("line %d exceeded MaxNormalizerLineBytes: %d > %d", i, len(line), telemetrycontract.MaxNormalizerLineBytes)
		}
		var env struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
		if env.Type == "atif_step" {
			stepCount++
			_, step, err := telemetrycontract.ValidateATIFStepLine([]byte(line), stepCount-1)
			if err != nil {
				t.Fatalf("line %d failed ValidateATIFStepLine: %v", i, err)
			}
			if step.Metrics == nil || step.Metrics.PromptTokens == nil {
				t.Fatalf("step %d lost metrics under escaped-size bounding", stepCount)
			}
		}
	}
	if stepCount != 3 {
		t.Fatalf("got %d atif_step lines, want 3", stepCount)
	}
}

func TestInternalTrajectoryConvert_HiddenAndSuppressesLogging(t *testing.T) {
	cmd := newInternalTrajectoryConvertCmd()
	if !cmd.Hidden {
		t.Fatal("trajectory-convert must be Hidden")
	}
	if !isHookInvocation([]string{"internal", "trajectory-convert", "--harness", "claude"}) {
		t.Fatal("expected internal trajectory-convert to suppress startup logging")
	}
}

// TestInternalTrajectoryConvert_SpecConvertersAreRegistered ensures
// bidirectional consistency between telemetrycontract.HarnessTrajectorySpec
// and the converters registered in sciontool via convert.Register:
//   - every spec declaring a ConverterParserVersion has a matching converter;
//   - every registered converter has a matching spec with the same
//     ConverterParserVersion.
func TestInternalTrajectoryConvert_SpecConvertersAreRegistered(t *testing.T) {
	for _, spec := range telemetrycontract.RegisteredHarnessTrajectorySpecs() {
		if spec.ConverterParserVersion == "" {
			continue
		}
		if _, ok := convert.Lookup(spec.Harness, spec.ConverterParserVersion); !ok {
			t.Errorf("telemetrycontract spec for %q declares ConverterParserVersion=%q, but no converter is registered in sciontool (missing blank import in internal_trajectory_convert.go?)",
				spec.Harness, spec.ConverterParserVersion)
		}
	}
	for _, h := range convert.RegisteredHarnesses() {
		c, ok := convert.Lookup(h, "")
		if !ok {
			continue
		}
		spec, hasSpec := telemetrycontract.HarnessTrajectorySpecFor(h)
		if !hasSpec {
			t.Errorf("converter %q (%s) is registered in sciontool but has no HarnessTrajectorySpec in pkg/telemetrycontract",
				h, c.ParserVersion())
			continue
		}
		if spec.ConverterParserVersion != c.ParserVersion() {
			t.Errorf("converter %q parser_version %q does not match telemetrycontract ConverterParserVersion %q",
				h, c.ParserVersion(), spec.ConverterParserVersion)
		}
	}
}

type seekSnapshotProbeConverter struct {
	harness string
	pv      string
	seenIn  convert.Input
	pass1   []byte
	pass2   []byte
}

func (c *seekSnapshotProbeConverter) Harness() string       { return c.harness }
func (c *seekSnapshotProbeConverter) ParserVersion() string     { return c.pv }
func (c *seekSnapshotProbeConverter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }
func (c *seekSnapshotProbeConverter) Convert(_ context.Context, in convert.Input, _ func(convert.Record) error) error {
	c.seenIn = in
	if len(in.Files) != 1 {
		return fmt.Errorf("got %d files, want 1", len(in.Files))
	}
	rs, ok := in.Files[0].Reader.(io.ReadSeeker)
	if !ok {
		return fmt.Errorf("convert.File.Reader does not implement io.ReadSeeker (got %T)", in.Files[0].Reader)
	}
	var err error
	c.pass1, err = io.ReadAll(rs)
	if err != nil {
		return fmt.Errorf("pass1 read: %w", err)
	}
	if pos, err := rs.Seek(0, io.SeekStart); err != nil || pos != 0 {
		return fmt.Errorf("seek back to 0: pos=%d err=%v", pos, err)
	}
	c.pass2, err = io.ReadAll(rs)
	if err != nil {
		return fmt.Errorf("pass2 read: %w", err)
	}
	return nil
}

func TestInternalTrajectoryConvert_SeekableReaderAndSnapshotFields(t *testing.T) {
	dir := t.TempDir()
	workDir := filepath.Join(dir, "conv-work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatalf("mkdir workDir: %v", err)
	}
	payload := []byte("first-line\nsecond-line\ntrailing-partial")
	snapPath := filepath.Join(dir, "0000.raw")
	if err := os.WriteFile(snapPath, payload, 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	probe := &seekSnapshotProbeConverter{harness: "seekprobe", pv: "seekprobe-1"}
	t.Cleanup(convert.RegisterTemporary(probe))

	req := trajectoryConvertRequest{
		InterfaceVersion: 1,
		Harness:          "seekprobe",
		ParserVersion:    "seekprobe-1",
		Run:              trajectoryConvertRunInfo{RunID: "run-seek", AgentID: "agent-seek"},
		WorkDir:          workDir,
		Artifacts: []trajectoryConvertArtifact{
			{
				Key:            ".probe/state.vscdb",
				Path:           snapPath,
				Kind:           telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod: telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
				Generation:     3,
				Size:           int64(len(payload)),
				EndOffset:      int64(len(payload)),
				FileOffsetBase: 10,
			},
		},
		State: json.RawMessage(`{}`),
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal req: %v", err)
	}

	cmd := newInternalTrajectoryConvertCmd()
	cmd.SetIn(bytes.NewReader(reqBytes))
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--harness", "seekprobe", "--parser-version", "seekprobe-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute trajectory-convert: %v", err)
	}

	if !bytes.Equal(probe.pass1, payload) || !bytes.Equal(probe.pass2, payload) {
		t.Fatalf("two-pass seek read mismatch: pass1=%q pass2=%q want=%q", probe.pass1, probe.pass2, payload)
	}
	if probe.seenIn.WorkDir != workDir {
		t.Fatalf("Input.WorkDir = %q, want %q", probe.seenIn.WorkDir, workDir)
	}
	f := probe.seenIn.Files[0]
	if f.Kind != telemetrycontract.TrajectoryArtifactKindSnapshot ||
		f.SnapshotMethod != telemetrycontract.TrajectorySnapshotMethodRawCopyTar ||
		f.Size != int64(len(payload)) ||
		f.Generation != 3 {
		t.Fatalf("unexpected File metadata: %+v", f)
	}

	// Confirm parsed_offsets still reflects the exact newline boundary (10 + len("first-line\nsecond-line\n") = 33).
	var sawOffsets bool
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		var po parsedOffsetsLine
		if err := json.Unmarshal([]byte(line), &po); err == nil && po.Type == "parsed_offsets" {
			sawOffsets = true
			if got := po.Offsets[".probe/state.vscdb"]; got != 10+int64(len("first-line\nsecond-line\n")) {
				t.Fatalf("parsed_offsets = %d, want %d", got, 10+len("first-line\nsecond-line\n"))
			}
		}
	}
	if !sawOffsets {
		t.Fatalf("missing parsed_offsets line in stdout:\n%s", stdout.String())
	}
}

// TestInternalTrajectoryConvert_PiBranchedOver4MiB exercises a > 4 MiB branched
// Pi session through the real `sciontool internal trajectory-convert` command
// wrapping (`lastNewlineTracker`, which implements io.Seeker). It asserts that:
//   - the abandoned branch NEVER leaks into any emitted atif_step;
//   - all usage_records (including the abandoned branch) are emitted;
//   - all active-branch ATIF steps are emitted with
//     abandoned_branch_entries_skipped == 1 and zero parse errors.
func TestInternalTrajectoryConvert_PiBranchedOver4MiB(t *testing.T) {
	const activeTurns = 5000
	var sb strings.Builder
	sb.WriteString(`{"type":"session","version":3,"id":"sess-cmd-big-branch","timestamp":"2026-11-29T18:00:00Z","cwd":"/workspace"}` + "\n")
	sb.WriteString(`{"type":"model_change","id":"mc0","parentId":null,"timestamp":"2026-11-29T18:00:01Z","provider":"anthropic","modelId":"claude-sonnet-4-5"}` + "\n")
	sb.WriteString(`{"type":"message","id":"u0","parentId":"mc0","timestamp":"2026-11-29T18:00:02Z","message":{"role":"user","content":"Start task."}}` + "\n")
	sb.WriteString(`{"type":"message","id":"abandoned-1","parentId":"u0","timestamp":"2026-11-29T18:00:03Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ABANDONED_CMD_SENTINEL"}],"usage":{"input":200,"output":25,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}` + "\n")

	pad := strings.Repeat("x", 900)
	prev := "u0"
	for i := 1; i <= activeTurns; i++ {
		id := fmt.Sprintf("a%06d", i)
		fmt.Fprintf(&sb,
			`{"type":"message","id":"%s","parentId":"%s","timestamp":"2026-11-29T18:00:04Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"text","text":"active %d %s"}],"usage":{"input":100,"output":10,"cacheRead":50,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`+"\n",
			id, prev, i, pad,
		)
		prev = id
	}
	raw := []byte(sb.String())
	if len(raw) <= 4<<20 {
		t.Fatalf("fixture size = %d bytes, want > 4 MiB", len(raw))
	}

	dir := t.TempDir()
	artPath := filepath.Join(dir, "0.jsonl")
	if err := os.WriteFile(artPath, raw, 0o444); err != nil {
		t.Fatalf("write artifact: %v", err)
	}

	reqBody, err := json.Marshal(trajectoryConvertRequest{
		InterfaceVersion: 1,
		Harness:          "pi",
		HarnessVersion:   "1.3.0",
		ParserVersion:    "pi-1",
		Run:              trajectoryConvertRunInfo{RunID: "run-pi-4mb", AgentID: "agent-pi"},
		Artifacts: []trajectoryConvertArtifact{{
			Key:        ".pi/agent/sessions/--workspace--/sess-cmd-big-branch.jsonl",
			Path:       artPath,
			Kind:       "jsonl_append",
			Generation: 0,
			EndOffset:  int64(len(raw)),
		}},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	cmd := newInternalTrajectoryConvertCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetIn(bytes.NewReader(reqBody))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--harness", "pi", "--parser-version", "pi-1"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("internal trajectory-convert failed: %v (stderr=%s)", err, stderr.String())
	}

	var usageCount, stepCount int
	var metaStats map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(stdout.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var env struct {
			Type  string         `json:"type"`
			Stats map[string]any `json:"stats"`
		}
		if err := json.Unmarshal(line, &env); err != nil {
			t.Fatalf("unmarshal stdout line: %v", err)
		}
		switch env.Type {
		case "usage_record":
			usageCount++
		case "atif_step":
			stepCount++
			if bytes.Contains(line, []byte("ABANDONED_CMD_SENTINEL")) {
				t.Fatalf("abandoned branch leaked into ATIF step via real subcommand")
			}
		case "session_meta":
			metaStats = env.Stats
		}
	}

	if usageCount != activeTurns+1 {
		t.Fatalf("usage_records = %d, want %d (abandoned + active)", usageCount, activeTurns+1)
	}
	if metaStats == nil {
		t.Fatal("missing session_meta")
	}

	if stepCount != activeTurns+1 {
		t.Fatalf("seekable subcommand ATIF steps = %d, want %d", stepCount, activeTurns+1)
	}
	if skipped, _ := metaStats["abandoned_branch_entries_skipped"].(float64); int(skipped) != 1 {
		t.Errorf("abandoned_branch_entries_skipped = %v, want 1", metaStats["abandoned_branch_entries_skipped"])
	}
	if metaStats["parse_error"] != nil {
		t.Errorf("unexpected parse_error on seekable subcommand: %#v", metaStats["parse_error"])
	}
}
