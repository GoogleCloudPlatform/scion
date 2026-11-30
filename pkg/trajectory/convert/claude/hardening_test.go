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
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

type hardeningConvFile struct {
	rel  string
	gen  int
	body string
}

type hardeningConvOut struct {
	lines [][]byte
	usage []telemetrycontract.UsageRecordInput
	steps []atifv18.Step
	metas []convert.SessionMeta
}

func runAndValidateHardening(t *testing.T, ver string, pfs []hardeningConvFile) hardeningConvOut {
	t.Helper()
	files := make([]convert.File, 0, len(pfs))
	for _, p := range pfs {
		files = append(files, convert.File{
			NativeRelativePath: p.rel,
			Generation:         p.gen,
			Reader:             strings.NewReader(p.body),
		})
	}
	var out hardeningConvOut
	err := claude.New().Convert(context.Background(), convert.Input{
		Files:          files,
		HarnessVersion: ver,
		RunID:          "run-hardening",
	}, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		out.lines = append(out.lines, b)
		switch rec.Type {
		case convert.RecordTypeUsage:
			out.usage = append(out.usage, *rec.Usage)
		case convert.RecordTypeATIFStep:
			out.steps = append(out.steps, *rec.ATIFStep)
		case convert.RecordTypeSessionMeta:
			out.metas = append(out.metas, *rec.SessionMeta)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Convert failed: %v", err)
	}

	seen := map[string]bool{}
	prev := map[string]int{}
	for i, l := range out.lines {
		if len(l) > telemetrycontract.MaxNormalizerLineBytes {
			t.Fatalf("line %d exceeded MaxNormalizerLineBytes: %d", i, len(l))
		}
		var env struct {
			Type      string          `json:"type"`
			SessionID string          `json:"session_id"`
			Step      json.RawMessage `json:"step"`
		}
		if err := json.Unmarshal(l, &env); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
		switch env.Type {
		case convert.RecordTypeUsage:
			u, _, err := telemetrycontract.ValidateUsageRecordLine(l, claude.HarnessName)
			if err != nil {
				t.Fatalf("line %d usage invalid: %v", i, err)
			}
			if seen[u.DedupeKey] {
				t.Fatalf("line %d duplicate dedupe_key %q", i, u.DedupeKey)
			}
			seen[u.DedupeKey] = true
		case convert.RecordTypeATIFStep:
			sid, st, err := telemetrycontract.ValidateATIFStepLine(l, prev[env.SessionID])
			if err != nil {
				t.Fatalf("line %d step invalid: %v", i, err)
			}
			if err := atifv18.ValidateStepJSON(env.Step); err != nil {
				t.Fatalf("line %d step schema invalid: %v", i, err)
			}
			prev[sid] = st.StepID
		case convert.RecordTypeSessionMeta:
			if _, _, err := telemetrycontract.ValidateSessionMetaLine(l, claude.HarnessName); err != nil {
				t.Fatalf("line %d session_meta invalid: %v", i, err)
			}
		}
	}
	return out
}

func hardeningAsstLine(uuid, sess, msgID, req, ts, usage, content string) string {
	return fmt.Sprintf(
		`{"type":"assistant","uuid":%q,"sessionId":%q,"version":"2.1.296","timestamp":%q,"requestId":%q,"message":{"id":%q,"role":"assistant","model":"claude-sonnet-4-6","content":%s,"usage":%s}}`+"\n",
		uuid, sess, ts, req, msgID, content, usage,
	)
}

// TestClaudeConverter_NonObjectToolUseResult verifies that string and array
// toolUseResult values (written by Claude Code for tool errors and MCP block
// results) never produce parse errors and preserve the tool_result observation
// and tool_result_is_error flag.
func TestClaudeConverter_NonObjectToolUseResult(t *testing.T) {
	t.Run("string_tool_error", func(t *testing.T) {
		body := `{"type":"user","uuid":"u0","sessionId":"s1","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"go"}}` + "\n" +
			hardeningAsstLine("a1", "s1", "m1", "req_01AAAAAAAAAAAAAAAAAA", "2026-11-28T10:00:01Z", `{"input_tokens":1,"output_tokens":1}`, `[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"/x"}}]`) +
			`{"type":"user","uuid":"u1","sessionId":"s1","timestamp":"2026-11-28T10:00:02Z","toolUseResult":"Error: File does not exist.","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","is_error":true,"content":"<tool_use_error>File does not exist.</tool_use_error>"}]}}` + "\n"
		out := runAndValidateHardening(t, "2.1.296", []hardeningConvFile{{rel: ".claude/projects/-w/s1.jsonl", body: body}})
		for _, m := range out.metas {
			if _, ok := m.Stats["parse_error"]; ok {
				t.Fatalf("valid line with string toolUseResult counted as parse_error: %v", m.Stats["parse_error"])
			}
		}
		foundObs := false
		for _, s := range out.steps {
			if s.Observation != nil && len(s.Observation.Results) > 0 {
				res := s.Observation.Results[0]
				if res.Content == nil || !strings.Contains(res.Content.Text, "File does not exist.") {
					t.Fatalf("unexpected observation content: %+v", res.Content)
				}
				if res.Extra["tool_result_is_error"] != true {
					t.Fatalf("expected tool_result_is_error=true, got %+v", res.Extra)
				}
				foundObs = true
			}
		}
		if !foundObs {
			t.Fatal("tool_result observation lost for string toolUseResult")
		}
	})

	t.Run("array_mcp_result", func(t *testing.T) {
		body := hardeningAsstLine("a1", "s1", "m1", "req_01AAAAAAAAAAAAAAAAAA", "2026-11-28T10:00:01Z", `{"input_tokens":1,"output_tokens":1}`, `[{"type":"tool_use","id":"toolu_1","name":"mcp__x","input":{}}]`) +
			`{"type":"user","uuid":"u1","sessionId":"s1","timestamp":"2026-11-28T10:00:02Z","toolUseResult":[{"type":"text","text":"ok"}],"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","is_error":true,"content":[{"type":"text","text":"mcp error detail"}]}]}}` + "\n"
		out := runAndValidateHardening(t, "2.1.296", []hardeningConvFile{{rel: ".claude/projects/-w/s1.jsonl", body: body}})
		for _, m := range out.metas {
			if _, ok := m.Stats["parse_error"]; ok {
				t.Fatalf("valid line with array toolUseResult counted as parse_error: %v", m.Stats["parse_error"])
			}
		}
		foundObs := false
		for _, s := range out.steps {
			if s.Observation != nil && len(s.Observation.Results) > 0 {
				res := s.Observation.Results[0]
				if res.Content == nil || !strings.Contains(res.Content.Text, "mcp error detail") {
					t.Fatalf("unexpected observation content: %+v", res.Content)
				}
				if res.Extra["tool_result_is_error"] != true {
					t.Fatalf("expected tool_result_is_error=true, got %+v", res.Extra)
				}
				foundObs = true
			}
		}
		if !foundObs {
			t.Fatal("tool_result observation lost for array toolUseResult")
		}
	})
}

// TestClaudeConverter_RunWideBaseKeySupersession verifies that an aggregate
// chunk in one generation/file and an iterations chunk for the same base key
// in another generation/file (in either order) never double-count per rid1.
func TestClaudeConverter_RunWideBaseKeySupersession(t *testing.T) {
	agg := hardeningAsstLine("a1", "s1", "m1", "req_01AAAAAAAAAAAAAAAAAA", "2026-11-28T10:00:01Z", `{"input_tokens":200,"output_tokens":60}`, `[{"type":"text","text":"x"}]`)
	iter := hardeningAsstLine("a1b", "s1", "m1", "req_01AAAAAAAAAAAAAAAAAA", "2026-11-28T10:00:02Z", `{"input_tokens":200,"output_tokens":60,"iterations":[{"type":"advisor_message","model":"claude-opus-4-6","input_tokens":80,"output_tokens":20},{"type":"message","input_tokens":120,"output_tokens":40}]}`, `[{"type":"text","text":"x"}]`)

	for _, tc := range []struct {
		name  string
		order [2]string
	}{
		{"agg_then_iter", [2]string{agg, iter}},
		{"iter_then_agg", [2]string{iter, agg}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := runAndValidateHardening(t, "2.1.296", []hardeningConvFile{
				{rel: ".claude/projects/-w/s1.jsonl", gen: 0, body: tc.order[0]},
				{rel: ".claude/projects/-w/s1.jsonl", gen: 1, body: tc.order[1]},
			})
			var sumIn, sumOut int64
			for _, u := range out.usage {
				if u.Input != nil {
					sumIn += *u.Input
				}
				if u.Output != nil {
					sumOut += *u.Output
				}
			}
			if sumIn != 200 || sumOut != 60 {
				t.Fatalf("%s: per-rid1 totals = (in=%d, out=%d), want (200, 60)", tc.name, sumIn, sumOut)
			}
		})
	}
}

// TestClaudeConverter_OversizedTurnEnvelopeBudgetLinearCost guards against
// quadratic full-envelope re-marshalling on a worst-case turn: 128 tool calls
// each with a 256 KiB control-byte (\u0001) observation (6x JSON expansion,
// ~192 MiB encoded), plus a huge tool input argument.
func TestClaudeConverter_OversizedTurnEnvelopeBudgetLinearCost(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"type":"user","uuid":"u0","sessionId":"s1","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"go"}}` + "\n")
	var tools []string
	hugeArg := strings.Repeat("<", 300_000)
	for i := 0; i < 128; i++ {
		if i == 0 {
			tools = append(tools, fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":"Bash","input":{"command":%q}}`, i, hugeArg))
		} else {
			tools = append(tools, fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":"Bash","input":{"command":"x"}}`, i))
		}
	}
	sb.WriteString(hardeningAsstLine("a1", "s1", "m1", "req_01AAAAAAAAAAAAAAAAAA", "2026-11-28T10:00:01Z", `{"input_tokens":10,"output_tokens":5}`, "["+strings.Join(tools, ",")+"]"))
	payload := strings.Repeat(`\u0001`, 256<<10)
	for i := 0; i < 128; i++ {
		fmt.Fprintf(&sb, `{"type":"user","uuid":"r%d","sessionId":"s1","timestamp":"2026-11-28T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%d","content":"%s"}]}}`+"\n", i, i, payload)
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	out := runAndValidateHardening(t, "2.1.296", []hardeningConvFile{
		{rel: ".claude/projects/-w/s1.jsonl", body: sb.String()},
	})
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	allocDelta := after.TotalAlloc - before.TotalAlloc
	inputBytes := uint64(len(sb.String()))
	t.Logf("128 calls x 256 KiB control-byte observations: input=%d MiB alloc=%d MiB (%.1fx input) elapsed=%s lines=%d",
		inputBytes>>20, allocDelta>>20, float64(allocDelta)/float64(inputBytes), elapsed.Round(time.Millisecond), len(out.lines))

	// Quadratic full-envelope re-marshalling allocated >12 GiB (>60x input);
	// O(fields) accounting stays within ~6x input (independent of CPU speed or -race).
	maxAllocBytes := inputBytes * 12
	if allocDelta > maxAllocBytes {
		t.Fatalf("oversized turn allocated %d MiB (> 12x input of %d MiB); possible quadratic re-marshalling regression",
			allocDelta>>20, inputBytes>>20)
	}
	if len(out.usage) != 1 || out.usage[0].Input == nil || *out.usage[0].Input != 10 {
		t.Fatalf("usage metrics not preserved: %+v", out.usage)
	}
}

// TestClaudeConverter_DeterminismOversizedMultiKeyArgs verifies byte-identical
// output across repeated runs for tool calls whose multi-key argument maps
// exceed 1 MiB encoded (including escape-heavy strings and nested maps with
// numeric leaves near the boundary).
func TestClaudeConverter_DeterminismOversizedMultiKeyArgs(t *testing.T) {
	inputObj := map[string]any{
		"a": strings.Repeat("<", 300_000),
		"b": strings.Repeat("x", 5000),
		"c": strings.Repeat("y", 7000),
		"d": 1,
		"nested": map[string]any{
			"k1": 123456,
			"k2": strings.Repeat("&", 50_000),
			"k3": true,
			"k4": []any{1, 2, 3, strings.Repeat(">", 50_000)},
		},
	}
	contentJSON, err := json.Marshal([]any{
		map[string]any{
			"type":  "tool_use",
			"id":    "toolu_bigargs",
			"name":  "Write",
			"input": inputObj,
		},
	})
	if err != nil {
		t.Fatalf("marshal tool_use: %v", err)
	}
	body := hardeningAsstLine(
		"a1", "s-det", "m1", "req_01AAAAAAAAAAAAAAAAAA",
		"2026-11-28T10:00:01Z", `{"input_tokens":10,"output_tokens":5}`,
		string(contentJSON),
	)

	var first string
	for run := 0; run < 30; run++ {
		out := runAndValidateHardening(t, "2.1.296", []hardeningConvFile{
			{rel: ".claude/projects/-w/s-det.jsonl", body: body},
		})
		var sb strings.Builder
		for _, l := range out.lines {
			sb.Write(l)
			sb.WriteByte('\n')
		}
		got := sb.String()
		if run == 0 {
			first = got
			if !strings.Contains(got, `"_truncated":true`) || !strings.Contains(got, `"_original_bytes":`) {
				t.Fatalf("expected truncated arguments marker, got: %s", got)
			}
		} else if got != first {
			t.Fatalf("non-deterministic output on run %d:\nrun 0: %s\nrun %d: %s", run, first, run, got)
		}
	}
}

// TestClaudeConverter_SingleAggregatedSessionMetaAcrossFilesAndGenerations
// verifies that a session spanning multiple generations and files emits
// exactly ONE session_meta with aggregated stats (parse_error, steps, usage,
// duplicates) and the first-seen native_relative_path.
func TestClaudeConverter_SingleAggregatedSessionMetaAcrossFilesAndGenerations(t *testing.T) {
	gen0 := "{corrupt-gen0\n" +
		`{"type":"user","uuid":"u0","sessionId":"s-multi","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"g0"}}` + "\n" +
		hardeningAsstLine("a0", "s-multi", "m0", "req_01GEN000000000000001", "2026-11-28T10:00:01Z", `{"input_tokens":10,"output_tokens":5}`, `[{"type":"text","text":"r0"}]`)
	gen1 := "{corrupt-gen1\n" +
		`{"type":"user","uuid":"u1","sessionId":"s-multi","timestamp":"2026-11-28T10:01:00Z","message":{"role":"user","content":"g1"}}` + "\n" +
		hardeningAsstLine("a1", "s-multi", "m1", "req_01GEN100000000000001", "2026-11-28T10:01:01Z", `{"input_tokens":20,"output_tokens":6}`, `[{"type":"text","text":"r1"}]`) +
		// Replay of gen0 usage to verify duplicate_usage_skipped aggregation:
		hardeningAsstLine("a0-replay", "s-multi", "m0", "req_01GEN000000000000001", "2026-11-28T10:00:01Z", `{"input_tokens":10,"output_tokens":5}`, `[{"type":"text","text":"r0"}]`)
	otherFile := "{corrupt-other\n" +
		`{"type":"user","uuid":"u2","sessionId":"s-multi","timestamp":"2026-11-28T10:02:00Z","message":{"role":"user","content":"other"}}` + "\n"

	out := runAndValidateHardening(t, "2.1.296", []hardeningConvFile{
		{rel: ".claude/projects/-w/a-first.jsonl", gen: 0, body: gen0},
		{rel: ".claude/projects/-w/a-first.jsonl", gen: 1, body: gen1},
		{rel: ".claude/projects/-w/b-second.jsonl", gen: 0, body: otherFile},
	})

	if len(out.metas) != 1 {
		t.Fatalf("expected exactly 1 aggregated session_meta, got %d: %+v", len(out.metas), out.metas)
	}
	meta := out.metas[0]
	if meta.SessionID != "s-multi" {
		t.Fatalf("session_id = %q, want %q", meta.SessionID, "s-multi")
	}
	if meta.NativeRelativePath != ".claude/projects/-w/a-first.jsonl" {
		t.Fatalf("native_relative_path = %q, want first-seen %q", meta.NativeRelativePath, ".claude/projects/-w/a-first.jsonl")
	}
	pe, ok := meta.Stats["parse_error"].(map[string]any)
	if !ok {
		t.Fatalf("missing stats.parse_error: %+v", meta.Stats)
	}
	if cnt, _ := pe["count"].(int); cnt != 3 {
		t.Fatalf("stats.parse_error.count = %v, want 3 (aggregated across gen0, gen1, otherFile)", pe["count"])
	}
	if got, _ := meta.Stats["steps_emitted"].(int); got != 6 {
		t.Fatalf("stats.steps_emitted = %v, want 6", meta.Stats["steps_emitted"])
	}
	if got, _ := meta.Stats["usage_records_emitted"].(int); got != 2 {
		t.Fatalf("stats.usage_records_emitted = %v, want 2", meta.Stats["usage_records_emitted"])
	}
	if got, _ := meta.Stats["duplicate_usage_skipped"].(int); got != 1 {
		t.Fatalf("stats.duplicate_usage_skipped = %v, want 1", meta.Stats["duplicate_usage_skipped"])
	}
}

func TestClaudeConverter_KitConformance(t *testing.T) {
	gen0 := "{corrupt-gen0\n" +
		`{"type":"user","uuid":"u0","sessionId":"s-conf","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"g0"}}` + "\n" +
		hardeningAsstLine("a0", "s-conf", "m0", "req_01CONF00000000000001", "2026-11-28T10:00:01Z", `{"input_tokens":10,"output_tokens":5}`, `[{"type":"text","text":"r0"}]`)
	gen1 := `{"type":"user","uuid":"u1","sessionId":"s-conf","timestamp":"2026-11-28T10:01:00Z","message":{"role":"user","content":"g1"}}` + "\n" +
		hardeningAsstLine("a1", "s-conf", "m1", "req_01CONF00000000000002", "2026-11-28T10:01:01Z", `{"input_tokens":20,"output_tokens":6}`, `[{"type":"text","text":"r1"}]`) +
		hardeningAsstLine("a0-replay", "s-conf", "m0", "req_01CONF00000000000001", "2026-11-28T10:00:01Z", `{"input_tokens":10,"output_tokens":5}`, `[{"type":"text","text":"r0"}]`)

	res := kittest.CheckConformance(t, claude.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "2.1.296",
			RunID:          "run-conformance",
			Files: []convert.File{
				{NativeRelativePath: ".claude/projects/-w/s-conf.jsonl", Generation: 0, Reader: strings.NewReader(gen0)},
				{NativeRelativePath: ".claude/projects/-w/s-conf.jsonl", Generation: 1, Reader: strings.NewReader(gen1)},
			},
		}
	}, nil)
	if len(res.Metas) != 1 || len(res.Usage) != 2 || len(res.Steps) != 5 {
		t.Fatalf("unexpected conformance counts: metas=%d usage=%d steps=%d", len(res.Metas), len(res.Usage), len(res.Steps))
	}
}

// TestClaudeConverter_Gen1SummaryBeforeSessionSwitchPreservesStats verifies
// that when a later generation starts with a sessionId-less summary step
// (emitted under the filename-derived default session already tracked from
// gen 0) and then switches to another sessionId, the pre-switch stats stay on
// the default session rather than moving to the new session.
func TestClaudeConverter_Gen1SummaryBeforeSessionSwitchPreservesStats(t *testing.T) {
	gen0 := `{"type":"user","uuid":"u0","sessionId":"S","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"hello"}}` + "\n"
	gen1 := `{"type":"summary","uuid":"sum1","timestamp":"2026-11-28T10:01:00Z","summary":"compacted context"}` + "\n" +
		`{"type":"user","uuid":"u1","sessionId":"T","timestamp":"2026-11-28T10:02:00Z","message":{"role":"user","content":"switched"}}` + "\n"

	out := runAndValidateHardening(t, "2.1.296", []hardeningConvFile{
		{rel: ".claude/projects/-w/S.jsonl", gen: 0, body: gen0},
		{rel: ".claude/projects/-w/S.jsonl", gen: 1, body: gen1},
	})

	bySID := map[string]convert.SessionMeta{}
	for _, m := range out.metas {
		bySID[m.SessionID] = m
	}
	ms, ok := bySID["S"]
	if !ok {
		t.Fatalf("missing session_meta for S: %+v", out.metas)
	}
	mt, ok := bySID["T"]
	if !ok {
		t.Fatalf("missing session_meta for T: %+v", out.metas)
	}
	if got := ms.Stats["compaction_events"]; got != 1 {
		t.Fatalf("S compaction_events = %v, want 1", got)
	}
	if got := ms.Stats["lines_read"]; got != 3 {
		t.Fatalf("S lines_read = %v, want 3", got)
	}
	if got := ms.Stats["steps_emitted"]; got != 2 {
		t.Fatalf("S steps_emitted = %v, want 2", got)
	}
	if got := mt.Stats["compaction_events"]; got != 0 {
		t.Fatalf("T compaction_events = %v, want 0", got)
	}
	if got := mt.Stats["lines_read"]; got != 0 {
		t.Fatalf("T lines_read = %v, want 0", got)
	}
	if got := mt.Stats["steps_emitted"]; got != 1 {
		t.Fatalf("T steps_emitted = %v, want 1", got)
	}
}

// TestClaudeConverter_LegacySubagentSessionIDCap528 verifies claude-1 keeps
// its pre-kit 528-byte session_id cap so subagent IDs composed of two <=256B
// parts ("<parent>:subagent:<agent>") remain byte-identical without hashing.
func TestClaudeConverter_LegacySubagentSessionIDCap528(t *testing.T) {
	parent := strings.Repeat("p", 160)
	agent := strings.Repeat("a", 160)
	wantSID := parent + ":subagent:" + agent
	body := fmt.Sprintf(
		`{"type":"user","uuid":"u0","sessionId":%q,"agentId":%q,"isSidechain":true,"timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"subagent prompt"}}`+"\n",
		parent, agent,
	)
	rel := fmt.Sprintf(".claude/projects/-w/%s/subagents/agent-%s.jsonl", parent, agent)
	out := runAndValidateHardening(t, "2.1.296", []hardeningConvFile{{rel: rel, body: body}})
	if len(out.metas) != 1 || out.metas[0].SessionID != wantSID {
		t.Fatalf("subagent session_id = %+v, want %q (len=%d)", out.metas, wantSID, len(wantSID))
	}
}

// TestClaudeConverter_LegacyUnlimitedSessions verifies claude-1 preserves its
// pre-kit behavior without applying the 10,000 sessions/run index-only cap.
func TestClaudeConverter_LegacyUnlimitedSessions(t *testing.T) {
	const totalSessions = 10_050
	var sb strings.Builder
	sb.Grow(totalSessions * 160)
	for i := 0; i < totalSessions; i++ {
		fmt.Fprintf(&sb,
			`{"type":"user","uuid":"u%d","sessionId":"s-%05d","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"hi"}}`+"\n",
			i, i,
		)
	}
	var stepCount, metaCount int
	err := claude.New().Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: ".claude/projects/-w/many.jsonl",
			Reader:             strings.NewReader(sb.String()),
		}},
		HarnessVersion: "2.1.296",
		RunID:          "run-many-sessions",
	}, func(rec convert.Record) error {
		switch rec.Type {
		case convert.RecordTypeATIFStep:
			stepCount++
		case convert.RecordTypeSessionMeta:
			metaCount++
			if rec.SessionMeta.Stats["index_only"] == true {
				return fmt.Errorf("unexpected index_only on claude-1 session %s", rec.SessionMeta.SessionID)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Convert failed: %v", err)
	}
	if stepCount != totalSessions || metaCount != totalSessions {
		t.Fatalf("got steps=%d metas=%d, want %d each", stepCount, metaCount, totalSessions)
	}
}

// TestClaudeConverter_EmptyFilenameSessionNormalizedToUnknown verifies that a
// transcript file whose basename yields an empty session_id (".jsonl") without
// event-level sessionId emits validator-clean steps, usage, and session_meta
// all sharing the normalized "unknown" session_id.
func TestClaudeConverter_EmptyFilenameSessionNormalizedToUnknown(t *testing.T) {
	body := `{"type":"user","uuid":"u1","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"hi"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01EMPTY0000000000001","message":{"id":"m1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"
	out := runAndValidateHardening(t, "2.1.296", []hardeningConvFile{
		{rel: ".claude/projects/-w/.jsonl", body: body},
	})
	if len(out.metas) != 1 || out.metas[0].SessionID != "unknown" {
		t.Fatalf("metas = %+v, want single meta with session_id=unknown", out.metas)
	}
	if len(out.usage) != 1 || out.usage[0].SessionID != "unknown" {
		t.Fatalf("usage = %+v, want single usage with session_id=unknown", out.usage)
	}
	if len(out.steps) != 2 {
		t.Fatalf("steps = %d, want 2", len(out.steps))
	}
}
