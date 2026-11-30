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

package codex_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/codex"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

var updateGolden = flag.Bool("update", false, "update golden fixture files")

func runConvert(t *testing.T, in convert.Input) []convert.Record {
	t.Helper()
	var recs []convert.Record
	if err := codex.New().Convert(context.Background(), in, func(r convert.Record) error {
		recs = append(recs, r)
		return nil
	}); err != nil {
		t.Fatalf("Convert failed: %v", err)
	}
	return recs
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read testdata/%s: %v", name, err)
	}
	return b
}

func TestCodexConverter_GoldenAndSubagent(t *testing.T) {
	mainBytes := readTestdata(t, "session_with_records.jsonl")
	subBytes := readTestdata(t, "subagent_spawn.jsonl")

	makeInput := func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-2026-11-29T18-17-56-11111111-2222-3333-4444-555555555555.jsonl",
					Generation:         0,
					Reader:             bytes.NewReader(mainBytes),
				},
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-2026-11-29T18-18-05-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl",
					Generation:         0,
					Reader:             bytes.NewReader(subBytes),
				},
			},
			RunID:   "run-golden-codex",
			AgentID: "agent-golden-codex",
		}
	}

	// Full kittest conformance + >= 20 determinism runs + reversed file order.
	res := kittest.CheckConformance(t, codex.New(), makeInput, nil)

	// 3 calls from parent + 1 post-prefix call from subagent = 4 usage records.
	// Neither the parent's token_count lines nor the subagent's copied parent
	// prefix (ordinal 4 < subagent_history_start_ordinal 5) may be counted.
	if len(res.Usage) != 4 {
		t.Fatalf("usage records = %d, want 4: %+v", len(res.Usage), res.Usage)
	}
	if len(res.Metas) != 2 {
		t.Fatalf("session_meta count = %d, want 2", len(res.Metas))
	}

	// Verify exclusive input arithmetic on first call: 1500 - 1000 - 200 = 300.
	u0 := res.Usage[0]
	if u0.DedupeKey != "codex:resp:resp_synth_0001" {
		t.Errorf("u0.DedupeKey = %q, want codex:resp:resp_synth_0001", u0.DedupeKey)
	}
	if u0.Input == nil || *u0.Input != 300 {
		t.Errorf("u0.Input = %v, want 300", u0.Input)
	}
	if u0.CacheRead == nil || *u0.CacheRead != 1000 {
		t.Errorf("u0.CacheRead = %v, want 1000", u0.CacheRead)
	}
	if u0.CacheWrite == nil || *u0.CacheWrite != 200 {
		t.Errorf("u0.CacheWrite = %v, want 200", u0.CacheWrite)
	}
	if u0.Output == nil || *u0.Output != 80 {
		t.Errorf("u0.Output = %v, want 80", u0.Output)
	}
	if u0.Reasoning == nil || *u0.Reasoning != 20 {
		t.Errorf("u0.Reasoning = %v, want 20", u0.Reasoning)
	}
	if u0.InputDerivation != telemetrycontract.InputDerivationDerived {
		t.Errorf("u0.InputDerivation = %q, want derived", u0.InputDerivation)
	}
	if u0.TokenStatus != telemetrycontract.TokenStatusReported {
		t.Errorf("u0.TokenStatus = %q, want reported", u0.TokenStatus)
	}
	if u0.ReportedCostMicros != nil {
		t.Errorf("u0.ReportedCostMicros = %v, want nil", u0.ReportedCostMicros)
	}

	// Verify subagent usage record carries is_subagent + subagent_id.
	uSub := res.Usage[3]
	if uSub.DedupeKey != "codex:resp:resp_sub_0001" || !uSub.IsSubagent || uSub.SubagentID != "helper-1" {
		t.Errorf("unexpected subagent usage: %+v", uSub)
	}
	if uSub.Input == nil || *uSub.Input != 200 {
		t.Errorf("uSub.Input = %v, want 200 (600 - 400)", uSub.Input)
	}

	// Build complete ATIF-v1.8 trajectory and compare against golden files.
	recs := runConvert(t, makeInput())
	trajs, err := buildTrajectories(recs)
	if err != nil {
		t.Fatalf("BuildTrajectories: %v", err)
	}
	if len(trajs) != 1 {
		t.Fatalf("top-level trajectories = %d, want 1 (subagent embedded)", len(trajs))
	}
	if len(trajs[0].SubagentTrajectories) != 1 {
		t.Fatalf("embedded subagent trajectories = %d, want 1", len(trajs[0].SubagentTrajectories))
	}

	atifJSON, err := json.MarshalIndent(trajs[0], "", "  ")
	if err != nil {
		t.Fatalf("marshal ATIF: %v", err)
	}
	atifJSON = append(atifJSON, '\n')

	usageJSON, err := json.MarshalIndent(res.Usage, "", "  ")
	if err != nil {
		t.Fatalf("marshal usage: %v", err)
	}
	usageJSON = append(usageJSON, '\n')

	goldenATIFPath := filepath.Join("testdata", "golden", "session_with_records.atif.json")
	goldenUsagePath := filepath.Join("testdata", "golden", "session_with_records.usage.json")
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(goldenATIFPath), 0o755); err != nil {
			t.Fatalf("mkdir golden: %v", err)
		}
		if err := os.WriteFile(goldenATIFPath, atifJSON, 0o644); err != nil {
			t.Fatalf("write golden ATIF: %v", err)
		}
		if err := os.WriteFile(goldenUsagePath, usageJSON, 0o644); err != nil {
			t.Fatalf("write golden usage: %v", err)
		}
	}

	wantATIF, err := os.ReadFile(goldenATIFPath)
	if err != nil {
		t.Fatalf("read %s (run with -update to generate): %v", goldenATIFPath, err)
	}
	if !bytes.Equal(atifJSON, wantATIF) {
		t.Errorf("ATIF golden mismatch:\ngot:\n%s\nwant:\n%s", atifJSON, wantATIF)
	}

	wantUsage, err := os.ReadFile(goldenUsagePath)
	if err != nil {
		t.Fatalf("read %s (run with -update to generate): %v", goldenUsagePath, err)
	}
	if !bytes.Equal(usageJSON, wantUsage) {
		t.Errorf("usage golden mismatch:\ngot:\n%s\nwant:\n%s", usageJSON, wantUsage)
	}
}

func TestCodexConverter_TokenCountFallbackAndCost(t *testing.T) {
	raw := readTestdata(t, "session_token_count_only.jsonl")
	makeInput := func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-2026-11-29T17-00-00-99999999-8888-7777-6666-555555555555.jsonl",
					Generation:         0,
					Reader:             bytes.NewReader(raw),
				},
			},
		}
	}

	res := kittest.CheckConformance(t, codex.New(), makeInput, nil)
	// Duplicate heartbeat token_count must be skipped: only 2 distinct calls.
	if len(res.Usage) != 2 {
		t.Fatalf("usage records = %d, want 2: %+v", len(res.Usage), res.Usage)
	}
	if res.Usage[0].DedupeKey != "codex:tc:seq:99999999-8888-7777-6666-555555555555:1" {
		t.Errorf("u0.DedupeKey = %q", res.Usage[0].DedupeKey)
	}
	if res.Usage[0].Input == nil || *res.Usage[0].Input != 300 {
		t.Errorf("u0.Input = %v, want 300 (400 - 100)", res.Usage[0].Input)
	}
	if res.Usage[0].ReportedCostMicros == nil || *res.Usage[0].ReportedCostMicros != 2500 {
		t.Errorf("u0.ReportedCostMicros = %v, want 2500 ($0.0025)", res.Usage[0].ReportedCostMicros)
	}
	if res.Usage[1].DedupeKey != "codex:tc:seq:99999999-8888-7777-6666-555555555555:2" {
		t.Errorf("u1.DedupeKey = %q", res.Usage[1].DedupeKey)
	}
	if res.Usage[1].Input == nil || *res.Usage[1].Input != 150 {
		t.Errorf("u1.Input = %v, want 150 (500 - 350)", res.Usage[1].Input)
	}
}

func TestCodexConverter_TokenCountPrecedingTokenUsageRecordNeverDoubleCounts(t *testing.T) {
	// Even if an event_msg/token_count arrives BEFORE token_usage_record for
	// the first call, the single-buffered pendingTC is discarded once
	// token_usage_record is seen, so the call is counted exactly once.
	jsonl := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","payload":{"id":"sess-order","cli_version":"0.172.0"}}`,
		`{"timestamp":"2026-11-29T18:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}}`,
		`{"timestamp":"2026-11-29T18:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":500,"cached_input_tokens":200,"output_tokens":20,"total_tokens":520},"last_token_usage":{"input_tokens":500,"cached_input_tokens":200,"output_tokens":20,"total_tokens":520}}}}`,
		`{"timestamp":"2026-11-29T18:00:03.100Z","type":"token_usage_record","payload":{"thread_id":"sess-order","response_id":"resp_order_1","usage":{"input_tokens":500,"cached_input_tokens":200,"output_tokens":20,"total_tokens":520}}}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-order.jsonl",
				Reader:             strings.NewReader(jsonl),
			}},
		}
	}, nil)

	if len(res.Usage) != 1 {
		t.Fatalf("usage records = %d, want 1 (must not sum token_count + token_usage_record)", len(res.Usage))
	}
	if res.Usage[0].DedupeKey != "codex:resp:resp_order_1" {
		t.Errorf("DedupeKey = %q, want codex:resp:resp_order_1", res.Usage[0].DedupeKey)
	}
	if len(res.Steps) != 1 || res.Steps[0].LLMCallCount == nil || *res.Steps[0].LLMCallCount != 1 {
		t.Errorf("expected single agent step with llm_call_count=1 (no double increment when preceding token_count matched), got steps=%+v", res.Steps)
	}
}

func TestCodexConverter_VersionGateDegradesToUnverified(t *testing.T) {
	jsonl := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","payload":{"id":"sess-v2","cli_version":"2.0.0"}}`,
		`{"timestamp":"2026-11-29T18:00:01Z","type":"turn_context","payload":{"model":"gpt-6.0-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Done."}}`,
		`{"timestamp":"2026-11-29T18:00:03Z","type":"token_usage_record","payload":{"response_id":"resp_v2_1","usage":{"input_tokens":300,"cached_input_tokens":100,"output_tokens":50,"total_tokens":350}}}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-v2.jsonl",
				Reader:             strings.NewReader(jsonl),
			}},
		}
	}, nil)

	if len(res.Usage) != 1 {
		t.Fatalf("usage records = %d, want 1", len(res.Usage))
	}
	if res.Usage[0].TokenStatus != telemetrycontract.TokenStatusUnverified {
		t.Errorf("TokenStatus = %q, want %q for untested major cli_version 2.0.0", res.Usage[0].TokenStatus, telemetrycontract.TokenStatusUnverified)
	}
}

func TestCodexConverter_ForkBurstAndMultiGenerationDedupe(t *testing.T) {
	// Forked session copies parent history in a burst <1000ms after session_meta;
	// only the post-fork model call should be counted.
	forked := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:10.000Z","type":"session_meta","payload":{"id":"sess-fork","timestamp":"2026-11-29T18:00:10.000Z","cli_version":"0.172.0","forked_from_id":"sess-parent"}}`,
		`{"timestamp":"2026-11-29T18:00:05.000Z","type":"token_usage_record","payload":{"response_id":"resp_pre_fork","usage":{"input_tokens":500,"cached_input_tokens":0,"output_tokens":20}}}`,
		`{"timestamp":"2026-11-29T18:00:10.200Z","type":"token_usage_record","payload":{"response_id":"resp_burst_copy","usage":{"input_tokens":500,"cached_input_tokens":0,"output_tokens":20}}}`,
		`{"timestamp":"2026-11-29T18:00:12.000Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:12.500Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Post-fork answer."}}`,
		`{"timestamp":"2026-11-29T18:00:12.600Z","type":"token_usage_record","payload":{"response_id":"resp_post_fork","usage":{"input_tokens":700,"cached_input_tokens":300,"output_tokens":30}}}`,
	}, "\n") + "\n"

	// Generation 1 replays generation 0 and adds one new call.
	gen1 := forked +
		`{"timestamp":"2026-11-29T18:00:20.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Follow-up."}}` + "\n" +
		`{"timestamp":"2026-11-29T18:00:20.100Z","type":"token_usage_record","payload":{"response_id":"resp_post_fork_2","usage":{"input_tokens":800,"cached_input_tokens":400,"output_tokens":40}}}` + "\n"

	res := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-fork.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(forked),
				},
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-fork.jsonl",
					Generation:         1,
					Reader:             strings.NewReader(gen1),
				},
			},
		}
	}, nil)

	// Only 2 unique post-fork calls across both generations, 1 session_meta.
	if len(res.Usage) != 2 {
		t.Fatalf("usage records = %d, want 2: %+v", len(res.Usage), res.Usage)
	}
	if len(res.Metas) != 1 {
		t.Fatalf("session_meta count = %d, want 1", len(res.Metas))
	}
	if res.Usage[0].DedupeKey != "codex:resp:resp_post_fork" || res.Usage[1].DedupeKey != "codex:resp:resp_post_fork_2" {
		t.Errorf("unexpected dedupe keys: %q, %q", res.Usage[0].DedupeKey, res.Usage[1].DedupeKey)
	}
}

func TestCodexConverter_MalformedTokensAndHostileInput(t *testing.T) {
	huge := strings.Repeat("x", 2*1024*1024) // 2 MiB message -> must degrade to <= 1 MiB
	jsonl := strings.Join([]string{
		`not-valid-json`,
		`{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","payload":{"id":"` + strings.Repeat("s", 400) + `","cli_version":12345,"source":["unexpected-array"]}}`,
		`{"timestamp":"2026-11-29T18:00:01Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		// Malformed tokens: cached > input -> emits TokenStatusMalformed with parse_error.
		`{"timestamp":"2026-11-29T18:00:02Z","type":"token_usage_record","payload":{"response_id":"resp_malformed","usage":{"input_tokens":100,"cached_input_tokens":250,"output_tokens":10}}}`,
		// Oversized assistant message + valid usage -> step degrades, metrics preserved.
		`{"timestamp":"2026-11-29T18:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"` + huge + `"}}`,
		`{"timestamp":"2026-11-29T18:00:04Z","type":"token_usage_record","payload":{"response_id":"resp_huge_ok","usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":50}}}`,
	}, "\n") + "\n" + `{"truncated_partial_line_no_newline":`

	res := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-hostile.jsonl",
				Reader:             strings.NewReader(jsonl),
			}},
		}
	}, nil)

	if len(res.Usage) != 2 {
		t.Fatalf("usage records = %d, want 2", len(res.Usage))
	}
	if res.Usage[0].TokenStatus != telemetrycontract.TokenStatusMalformed {
		t.Errorf("u0.TokenStatus = %q, want malformed", res.Usage[0].TokenStatus)
	}
	if res.Usage[1].Input == nil || *res.Usage[1].Input != 600 {
		t.Errorf("u1.Input = %v, want 600", res.Usage[1].Input)
	}
	if len(res.Metas) != 1 {
		t.Fatalf("session_meta count = %d, want 1", len(res.Metas))
	}
	if !strings.HasPrefix(res.Metas[0].SessionID, "h:") {
		t.Errorf("expected oversized session_id to be hashed to h:..., got %q", res.Metas[0].SessionID)
	}
	pe, ok := res.Metas[0].Stats["parse_error"].(map[string]any)
	if !ok || pe["count"] == nil {
		t.Fatalf("expected stats.parse_error on session_meta, got %+v", res.Metas[0].Stats)
	}
}

func TestCodexConverter_RealisticForkBurst_TokenCountOnly(t *testing.T) {
	parentRollout := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:00.000Z","type":"session_meta","payload":{"id":"sess-parent-tc","timestamp":"2026-11-29T18:00:00.000Z","cli_version":"0.158.0","source":"cli"}}`,
		`{"timestamp":"2026-11-29T18:00:00.100Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:01.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Parent call 1"}]}}`,
		`{"timestamp":"2026-11-29T18:00:01.100Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"call_p1","name":"exec","input":"ls"}}`,
		`{"timestamp":"2026-11-29T18:00:01.200Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110},"total_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110}}}}`,
		`{"timestamp":"2026-11-29T18:00:02.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Parent call 2"}]}}`,
		`{"timestamp":"2026-11-29T18:00:02.100Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":200,"cached_input_tokens":0,"output_tokens":10,"total_tokens":210},"total_token_usage":{"input_tokens":300,"cached_input_tokens":0,"output_tokens":20,"total_tokens":320}}}}`,
	}, "\n") + "\n"

	// Realistic fork: copied assistant + tool_call + token_count lines arrive
	// within 200ms of the fork's session_meta, followed by a post-burst
	// heartbeat with identical totals, then a real post-burst call 5s later.
	forkRollout := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:10.000Z","type":"session_meta","payload":{"id":"sess-fork-tc","timestamp":"2026-11-29T18:00:10.000Z","cli_version":"0.158.0","forked_from_id":"sess-parent-tc"}}`,
		`{"timestamp":"2026-11-29T18:00:10.050Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:10.100Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Parent call 1"}]}}`,
		`{"timestamp":"2026-11-29T18:00:10.120Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"call_p1","name":"exec","input":"ls"}}`,
		`{"timestamp":"2026-11-29T18:00:10.140Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110},"total_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110}}}}`,
		`{"timestamp":"2026-11-29T18:00:10.180Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Parent call 2"}]}}`,
		`{"timestamp":"2026-11-29T18:00:10.200Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":200,"cached_input_tokens":0,"output_tokens":10,"total_tokens":210},"total_token_usage":{"input_tokens":300,"cached_input_tokens":0,"output_tokens":20,"total_tokens":320}}}}`,
		// Post-burst heartbeat repeating cumulative total 300/20 must still be skipped.
		`{"timestamp":"2026-11-29T18:00:12.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":200,"cached_input_tokens":0,"output_tokens":10,"total_tokens":210},"total_token_usage":{"input_tokens":300,"cached_input_tokens":0,"output_tokens":20,"total_tokens":320}}}}`,
		// Real post-burst call 5s later.
		`{"timestamp":"2026-11-29T18:00:15.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Fork real call"}]}}`,
		`{"timestamp":"2026-11-29T18:00:15.100Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":400,"cached_input_tokens":0,"output_tokens":15,"total_tokens":415},"total_token_usage":{"input_tokens":700,"cached_input_tokens":0,"output_tokens":35,"total_tokens":735}}}}`,
	}, "\n") + "\n"

	// 1. Fork rollout ALONE (parent absent from run): only the 400-token call.
	resAlone := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-fork-tc.jsonl",
				Reader:             strings.NewReader(forkRollout),
			}},
		}
	}, nil)
	if len(resAlone.Usage) != 1 {
		t.Fatalf("fork-only token_count usage = %d, want 1: %+v", len(resAlone.Usage), resAlone.Usage)
	}
	if resAlone.Usage[0].Input == nil || *resAlone.Usage[0].Input != 400 {
		t.Fatalf("fork-only usage input = %v, want 400", resAlone.Usage[0].Input)
	}
	if resAlone.Usage[0].Model != "gpt-5.1-codex" {
		t.Errorf("fork-only usage model = %q, want gpt-5.1-codex (inherited from turn_context)", resAlone.Usage[0].Model)
	}

	// 2. Parent + fork in the same run: 2 parent calls + 1 fork call = 3 rows.
	resBoth := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-parent-tc.jsonl",
					Reader:             strings.NewReader(parentRollout),
				},
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-fork-tc.jsonl",
					Reader:             strings.NewReader(forkRollout),
				},
			},
		}
	}, nil)
	if len(resBoth.Usage) != 3 {
		t.Fatalf("parent+fork token_count usage = %d, want 3 (100, 200, 400): %+v", len(resBoth.Usage), resBoth.Usage)
	}
}

func TestCodexConverter_RealisticForkBurst_TokenUsageRecords(t *testing.T) {
	parentRollout := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:00.000Z","type":"session_meta","payload":{"id":"sess-parent-rec","timestamp":"2026-11-29T18:00:00.000Z","cli_version":"0.172.0","source":"cli"}}`,
		`{"timestamp":"2026-11-29T18:00:00.100Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:01.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Parent step"}]}}`,
		`{"timestamp":"2026-11-29T18:00:01.100Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"call_r1","name":"exec","input":"pwd"}}`,
		`{"timestamp":"2026-11-29T18:00:01.200Z","type":"token_usage_record","payload":{"thread_id":"sess-parent-rec","response_id":"resp_parent_1","usage":{"input_tokens":500,"cached_input_tokens":200,"cache_write_input_tokens":0,"output_tokens":25,"reasoning_output_tokens":5,"total_tokens":525}}}`,
		`{"timestamp":"2026-11-29T18:00:01.300Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":500,"cached_input_tokens":200,"cache_write_input_tokens":0,"output_tokens":25,"reasoning_output_tokens":5,"total_tokens":525},"total_token_usage":{"input_tokens":500,"cached_input_tokens":200,"cache_write_input_tokens":0,"output_tokens":25,"reasoning_output_tokens":5,"total_tokens":525}}}}`,
	}, "\n") + "\n"

	// Realistic fork with copied parent session_meta + message/tool_call/record/count
	// triple inside the <1000ms burst window, followed by a real post-burst call.
	forkRollout := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:10.000Z","type":"session_meta","payload":{"id":"sess-fork-rec","timestamp":"2026-11-29T18:00:10.000Z","cli_version":"0.172.0","forked_from_id":"sess-parent-rec"}}`,
		// Copied parent session_meta inside burst must NOT rebind the file.
		`{"timestamp":"2026-11-29T18:00:10.050Z","type":"session_meta","payload":{"id":"sess-parent-rec","timestamp":"2026-11-29T18:00:00.000Z","cli_version":"0.172.0","source":"cli"}}`,
		`{"timestamp":"2026-11-29T18:00:10.080Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:10.100Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Parent step"}]}}`,
		`{"timestamp":"2026-11-29T18:00:10.120Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"call_r1","name":"exec","input":"pwd"}}`,
		`{"timestamp":"2026-11-29T18:00:10.150Z","type":"token_usage_record","payload":{"thread_id":"sess-parent-rec","response_id":"resp_parent_1","usage":{"input_tokens":500,"cached_input_tokens":200,"cache_write_input_tokens":0,"output_tokens":25,"reasoning_output_tokens":5,"total_tokens":525}}}`,
		`{"timestamp":"2026-11-29T18:00:10.200Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":500,"cached_input_tokens":200,"cache_write_input_tokens":0,"output_tokens":25,"reasoning_output_tokens":5,"total_tokens":525},"total_token_usage":{"input_tokens":500,"cached_input_tokens":200,"cache_write_input_tokens":0,"output_tokens":25,"reasoning_output_tokens":5,"total_tokens":525}}}}`,
		// Real post-burst call in the fork.
		`{"timestamp":"2026-11-29T18:00:15.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Fork step"}]}}`,
		`{"timestamp":"2026-11-29T18:00:15.100Z","type":"token_usage_record","payload":{"thread_id":"sess-fork-rec","response_id":"resp_fork_1","usage":{"input_tokens":900,"cached_input_tokens":500,"cache_write_input_tokens":0,"output_tokens":40,"reasoning_output_tokens":10,"total_tokens":940}}}`,
		`{"timestamp":"2026-11-29T18:00:15.200Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":900,"cached_input_tokens":500,"cache_write_input_tokens":0,"output_tokens":40,"reasoning_output_tokens":10,"total_tokens":940},"total_token_usage":{"input_tokens":1400,"cached_input_tokens":700,"cache_write_input_tokens":0,"output_tokens":65,"reasoning_output_tokens":15,"total_tokens":1465}}}}`,
	}, "\n") + "\n"

	// 1. Fork rollout ALONE (parent absent from run): only resp_fork_1 on sess-fork-rec.
	resAlone := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-fork-rec.jsonl",
				Reader:             strings.NewReader(forkRollout),
			}},
		}
	}, nil)
	if len(resAlone.Usage) != 1 {
		t.Fatalf("fork-only record usage = %d, want 1: %+v", len(resAlone.Usage), resAlone.Usage)
	}
	if resAlone.Usage[0].DedupeKey != "codex:resp:resp_fork_1" || resAlone.Usage[0].SessionID != "sess-fork-rec" {
		t.Fatalf("unexpected fork-only usage: %+v", resAlone.Usage[0])
	}
	if len(resAlone.Metas) != 1 || resAlone.Metas[0].SessionID != "sess-fork-rec" {
		t.Fatalf("expected 1 session_meta bound to sess-fork-rec (never rebound to parent), got %+v", resAlone.Metas)
	}

	// 2. Parent + fork in the same run: 1 parent call + 1 fork call = 2 rows.
	resBoth := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-parent-rec.jsonl",
					Reader:             strings.NewReader(parentRollout),
				},
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-fork-rec.jsonl",
					Reader:             strings.NewReader(forkRollout),
				},
			},
		}
	}, nil)
	if len(resBoth.Usage) != 2 {
		t.Fatalf("parent+fork record usage = %d, want 2: %+v", len(resBoth.Usage), resBoth.Usage)
	}
}

func TestCodexConverter_SubagentCopiedSessionMetaDoesNotRebind(t *testing.T) {
	subRollout := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:18:05.000Z","type":"session_meta","ordinal":0,"payload":{"id":"sess-child-1","timestamp":"2026-11-29T18:18:05.000Z","cli_version":"0.172.0","subagent_history_start_ordinal":4,"source":{"subagent":{"thread_spawn":{"parent_thread_id":"sess-parent-1","agent_nickname":"worker-a"}}}}}`,
		// Copied parent session_meta inside ordinal < 4 must NOT rebind the child file.
		`{"timestamp":"2026-11-29T18:17:00.000Z","type":"session_meta","ordinal":1,"payload":{"id":"sess-parent-1","timestamp":"2026-11-29T18:17:00.000Z","cli_version":"0.172.0","source":"cli"}}`,
		`{"timestamp":"2026-11-29T18:17:10.000Z","type":"token_usage_record","ordinal":2,"payload":{"thread_id":"sess-parent-1","response_id":"resp_copied_p","usage":{"input_tokens":300,"cached_input_tokens":0,"output_tokens":10}}}`,
		`{"timestamp":"2026-11-29T18:18:05.100Z","type":"turn_context","ordinal":4,"payload":{"model":"gpt-5.1-codex-mini"}}`,
		`{"timestamp":"2026-11-29T18:18:06.000Z","type":"response_item","ordinal":5,"payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Child result."}]}}`,
		`{"timestamp":"2026-11-29T18:18:06.100Z","type":"token_usage_record","ordinal":6,"payload":{"thread_id":"sess-child-1","response_id":"resp_child_1","usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":20}}}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-child-1.jsonl",
				Reader:             strings.NewReader(subRollout),
			}},
		}
	}, nil)

	if len(res.Usage) != 1 {
		t.Fatalf("usage records = %d, want 1", len(res.Usage))
	}
	if res.Usage[0].SessionID != "sess-child-1" || !res.Usage[0].IsSubagent || res.Usage[0].DedupeKey != "codex:resp:resp_child_1" {
		t.Fatalf("child usage attributed wrongly: %+v", res.Usage[0])
	}
	if len(res.Metas) != 1 || res.Metas[0].SessionID != "sess-child-1" || !res.Metas[0].IsSubagent {
		t.Fatalf("child session_meta corrupted: %+v", res.Metas)
	}
}

func TestCodexConverter_MixedEra_TokenCountToRecordAndStandaloneCases(t *testing.T) {
	// 1. Mixed-era file: 3 pre-record token_count calls (100, 200, 300),
	//    followed by a 0.172.0 resume with token_usage_record (400) + paired
	//    token_count (400), followed by a standalone token_count without a
	//    record (500), followed by a trailing token_usage_record without a
	//    count at EOF (600) => 6 total calls, zero lost and zero double-counted.
	mixed := strings.Join([]string{
		`{"timestamp":"2026-11-29T17:00:00Z","type":"session_meta","payload":{"id":"sess-mixed","cli_version":"0.150.0","source":"cli"}}`,
		`{"timestamp":"2026-11-29T17:00:01Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		// Old call 1 (100)
		`{"timestamp":"2026-11-29T17:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Old 1"}}`,
		`{"timestamp":"2026-11-29T17:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110},"total_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110}}}}`,
		// Old call 2 (200)
		`{"timestamp":"2026-11-29T17:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Old 2"}}`,
		`{"timestamp":"2026-11-29T17:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":200,"cached_input_tokens":0,"output_tokens":10,"total_tokens":210},"total_token_usage":{"input_tokens":300,"cached_input_tokens":0,"output_tokens":20,"total_tokens":320}}}}`,
		// Old call 3 (300)
		`{"timestamp":"2026-11-29T17:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Old 3"}}`,
		`{"timestamp":"2026-11-29T17:00:07Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":300,"cached_input_tokens":0,"output_tokens":10,"total_tokens":310},"total_token_usage":{"input_tokens":600,"cached_input_tokens":0,"output_tokens":30,"total_tokens":630}}}}`,
		// Upgraded resume: call 4 has record (400) + paired token_count (400)
		`{"timestamp":"2026-11-29T18:00:01Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"New 4"}}`,
		`{"timestamp":"2026-11-29T18:00:02Z","type":"token_usage_record","payload":{"thread_id":"sess-mixed","response_id":"resp_mix_4","usage":{"input_tokens":400,"cached_input_tokens":0,"output_tokens":10,"total_tokens":410}}}`,
		`{"timestamp":"2026-11-29T18:00:02.1Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":400,"cached_input_tokens":0,"output_tokens":10,"total_tokens":410},"total_token_usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":40,"total_tokens":1040}}}}`,
		// Standalone count without a record: call 5 (500)
		`{"timestamp":"2026-11-29T18:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Count only 5"}}`,
		`{"timestamp":"2026-11-29T18:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":500,"cached_input_tokens":0,"output_tokens":10,"total_tokens":510},"total_token_usage":{"input_tokens":1500,"cached_input_tokens":0,"output_tokens":50,"total_tokens":1550}}}}`,
		// Trailing record without a count at EOF: call 6 (600)
		`{"timestamp":"2026-11-29T18:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Record at EOF 6"}}`,
		`{"timestamp":"2026-11-29T18:00:06Z","type":"token_usage_record","payload":{"thread_id":"sess-mixed","response_id":"resp_mix_6","usage":{"input_tokens":600,"cached_input_tokens":0,"output_tokens":10,"total_tokens":610}}}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-mixed.jsonl",
				Reader:             strings.NewReader(mixed),
			}},
		}
	}, nil)

	wantInputs := []int64{100, 200, 300, 400, 500, 600}
	if len(res.Usage) != len(wantInputs) {
		t.Fatalf("mixed-era usage records = %d, want %d: %+v", len(res.Usage), len(wantInputs), res.Usage)
	}
	for i, want := range wantInputs {
		if res.Usage[i].Input == nil || *res.Usage[i].Input != want {
			t.Errorf("usage[%d].Input = %v, want %d (dedupe=%q)", i, res.Usage[i].Input, want, res.Usage[i].DedupeKey)
		}
	}
}

func TestCodexConverter_FallbackDedupeKeysConsistentAcrossGenerations(t *testing.T) {
	// Id-less token_usage_record (both with ordinal and without ordinal) and
	// token_count replayed across generation 0 and generation 1 must dedupe
	// consistently without double-counting and without colliding across ord/seq.
	gen0 := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","ordinal":0,"payload":{"id":"sess-dedupe","cli_version":"0.172.0"}}`,
		`{"timestamp":"2026-11-29T18:00:01Z","type":"turn_context","ordinal":1,"payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:02Z","type":"token_usage_record","ordinal":5,"payload":{"usage":{"input_tokens":110,"cached_input_tokens":0,"output_tokens":10}}}`,
		`{"timestamp":"2026-11-29T18:00:03Z","type":"token_usage_record","payload":{"usage":{"input_tokens":120,"cached_input_tokens":0,"output_tokens":10}}}`,
		`{"timestamp":"2026-11-29T18:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":130,"cached_input_tokens":0,"output_tokens":10},"total_token_usage":{"input_tokens":360,"cached_input_tokens":0,"output_tokens":30}}}}`,
	}, "\n") + "\n"
	gen1 := gen0 +
		`{"timestamp":"2026-11-29T18:00:05Z","type":"token_usage_record","ordinal":9,"payload":{"usage":{"input_tokens":140,"cached_input_tokens":0,"output_tokens":10}}}` + "\n"

	res := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-dedupe.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(gen0),
				},
				{
					NativeRelativePath: ".codex/sessions/2026/11/29/rollout-dedupe.jsonl",
					Generation:         1,
					Reader:             strings.NewReader(gen1),
				},
			},
		}
	}, nil)

	if len(res.Usage) != 4 {
		t.Fatalf("usage records across gen 0+1 = %d, want 4: %+v", len(res.Usage), res.Usage)
	}
	wantKeys := []string{
		"codex:rec:ord:sess-dedupe:5",
		"codex:rec:seq:sess-dedupe:1",
		"codex:tc:seq:sess-dedupe:1",
		"codex:rec:ord:sess-dedupe:9",
	}
	for i, wk := range wantKeys {
		if res.Usage[i].DedupeKey != wk {
			t.Errorf("usage[%d].DedupeKey = %q, want %q", i, res.Usage[i].DedupeKey, wk)
		}
	}
}

func TestCodexConverter_TokenCountCumulativeReset_ResumedAndUnseededFork(t *testing.T) {
	// (a) Mid-file resumed token_count-only rollout whose cumulative totals
	//     reset below the previous peak (1000 -> 3000, task_started, then
	//     1500 -> 2700), plus a post-reset heartbeat with no model output that
	//     must still be skipped. Expect 4 real calls (1000, 2000, 1500, 1200).
	resumed := strings.Join([]string{
		`{"timestamp":"2026-11-29T17:00:00Z","type":"session_meta","payload":{"id":"sess-resume-tc","cli_version":"0.158.0","source":"cli"}}`,
		`{"timestamp":"2026-11-29T17:00:01Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T17:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Call 1"}}`,
		`{"timestamp":"2026-11-29T17:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":20,"total_tokens":1020},"total_token_usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":20,"total_tokens":1020}}}}`,
		`{"timestamp":"2026-11-29T17:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Call 2"}}`,
		`{"timestamp":"2026-11-29T17:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":2000,"cached_input_tokens":0,"output_tokens":30,"total_tokens":2030},"total_token_usage":{"input_tokens":3000,"cached_input_tokens":0,"output_tokens":50,"total_tokens":3050}}}}`,
		// Resumed session: cumulative total_token_usage restarts from 0.
		`{"timestamp":"2026-11-29T18:00:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t-resume"}}`,
		`{"timestamp":"2026-11-29T18:00:01Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Resumed call 3"}}`,
		`{"timestamp":"2026-11-29T18:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1500,"cached_input_tokens":0,"output_tokens":25,"total_tokens":1525},"total_token_usage":{"input_tokens":1500,"cached_input_tokens":0,"output_tokens":25,"total_tokens":1525}}}}`,
		// Heartbeat with NO model output repeating 1500 after reset must still be skipped.
		`{"timestamp":"2026-11-29T18:00:02.5Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1500,"cached_input_tokens":0,"output_tokens":25,"total_tokens":1525},"total_token_usage":{"input_tokens":1500,"cached_input_tokens":0,"output_tokens":25,"total_tokens":1525}}}}`,
		`{"timestamp":"2026-11-29T18:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Resumed call 4"}}`,
		`{"timestamp":"2026-11-29T18:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1200,"cached_input_tokens":0,"output_tokens":15,"total_tokens":1215},"total_token_usage":{"input_tokens":2700,"cached_input_tokens":0,"output_tokens":40,"total_tokens":2740}}}}`,
	}, "\n") + "\n"

	resResumed := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-resume-tc.jsonl",
				Reader:             strings.NewReader(resumed),
			}},
		}
	}, nil)

	wantResumed := []int64{1000, 2000, 1500, 1200}
	if len(resResumed.Usage) != len(wantResumed) {
		t.Fatalf("resumed token_count usage = %d, want %d: %+v", len(resResumed.Usage), len(wantResumed), resResumed.Usage)
	}
	for i, want := range wantResumed {
		if resResumed.Usage[i].Input == nil || *resResumed.Usage[i].Input != want {
			t.Errorf("resumed usage[%d].Input = %v, want %d", i, resResumed.Usage[i].Input, want)
		}
	}

	// (b) Unseeded fork: copied burst raises cumulative watermark to 3000 inside
	//     1s, then live calls start from 0 (totals 1500 -> 2700), with a
	//     heartbeat after the first live call. Expect 2 live calls (1500, 1200).
	unseededFork := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:10.000Z","type":"session_meta","payload":{"id":"sess-unseeded-fork","timestamp":"2026-11-29T18:00:10.000Z","cli_version":"0.158.0","forked_from_id":"sess-parent"}}`,
		`{"timestamp":"2026-11-29T18:00:10.050Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:10.100Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Copied 1"}}`,
		`{"timestamp":"2026-11-29T18:00:10.150Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":20,"total_tokens":1020},"total_token_usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":20,"total_tokens":1020}}}}`,
		`{"timestamp":"2026-11-29T18:00:10.200Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Copied 2"}}`,
		`{"timestamp":"2026-11-29T18:00:10.250Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":2000,"cached_input_tokens":0,"output_tokens":30,"total_tokens":2030},"total_token_usage":{"input_tokens":3000,"cached_input_tokens":0,"output_tokens":50,"total_tokens":3050}}}}`,
		// Live unseeded fork calls (cumulative totals start from 0, below 3000 peak).
		`{"timestamp":"2026-11-29T18:00:15.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Live fork 1"}}`,
		`{"timestamp":"2026-11-29T18:00:15.100Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1500,"cached_input_tokens":0,"output_tokens":25,"total_tokens":1525},"total_token_usage":{"input_tokens":1500,"cached_input_tokens":0,"output_tokens":25,"total_tokens":1525}}}}`,
		// Heartbeat with no model output after reset must be skipped.
		`{"timestamp":"2026-11-29T18:00:15.500Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1500,"cached_input_tokens":0,"output_tokens":25,"total_tokens":1525},"total_token_usage":{"input_tokens":1500,"cached_input_tokens":0,"output_tokens":25,"total_tokens":1525}}}}`,
		`{"timestamp":"2026-11-29T18:00:20.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Live fork 2"}}`,
		`{"timestamp":"2026-11-29T18:00:20.100Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1200,"cached_input_tokens":0,"output_tokens":15,"total_tokens":1215},"total_token_usage":{"input_tokens":2700,"cached_input_tokens":0,"output_tokens":40,"total_tokens":2740}}}}`,
	}, "\n") + "\n"

	resFork := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-unseeded-fork.jsonl",
				Reader:             strings.NewReader(unseededFork),
			}},
		}
	}, nil)

	wantFork := []int64{1500, 1200}
	if len(resFork.Usage) != len(wantFork) {
		t.Fatalf("unseeded fork usage = %d, want %d: %+v", len(resFork.Usage), len(wantFork), resFork.Usage)
	}
	for i, want := range wantFork {
		if resFork.Usage[i].Input == nil || *resFork.Usage[i].Input != want {
			t.Errorf("unseeded fork usage[%d].Input = %v, want %d", i, resFork.Usage[i].Input, want)
		}
	}
}

func TestCodexConverter_SubagentOrdinalStripWithPostSpawnTimestamps(t *testing.T) {
	// Dedicated test for subagent_history_start_ordinal when copied parent lines
	// carry rewritten timestamps AFTER session_meta.timestamp (so only the
	// ordinal check protects against double-counting, with parent absent).
	subRollout := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:18:00.000Z","type":"session_meta","ordinal":0,"payload":{"id":"sess-sub-ord","timestamp":"2026-11-29T18:18:00.000Z","cli_version":"0.172.0","subagent_history_start_ordinal":4,"source":{"subagent":{"thread_spawn":{"parent_thread_id":"sess-parent-ord","agent_nickname":"ord-worker"}}}}}`,
		// Copied lines with ordinal < 4 AND timestamps strictly AFTER session_meta.
		`{"timestamp":"2026-11-29T18:18:05.000Z","type":"response_item","ordinal":1,"payload":{"type":"message","role":"assistant","content":"Copied parent reply"}}`,
		`{"timestamp":"2026-11-29T18:18:06.000Z","type":"token_usage_record","ordinal":2,"payload":{"thread_id":"sess-sub-ord","response_id":"resp_copied_post_ts","usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":20}}}`,
		`{"timestamp":"2026-11-29T18:18:07.000Z","type":"event_msg","ordinal":3,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":20},"total_token_usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":20}}}}`,
		// Real child lines starting at ordinal 4.
		`{"timestamp":"2026-11-29T18:18:08.000Z","type":"turn_context","ordinal":4,"payload":{"model":"gpt-5.1-codex-mini"}}`,
		`{"timestamp":"2026-11-29T18:18:09.000Z","type":"response_item","ordinal":5,"payload":{"type":"message","role":"assistant","content":"Real child reply"}}`,
		`{"timestamp":"2026-11-29T18:18:10.000Z","type":"token_usage_record","ordinal":6,"payload":{"thread_id":"sess-sub-ord","response_id":"resp_real_child","usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":30}}}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-sub-ord.jsonl",
				Reader:             strings.NewReader(subRollout),
			}},
		}
	}, nil)

	if len(res.Usage) != 1 {
		t.Fatalf("usage records = %d, want 1 (copied ordinal<4 lines must be stripped even with post-spawn timestamps): %+v", len(res.Usage), res.Usage)
	}
	if res.Usage[0].DedupeKey != "codex:resp:resp_real_child" {
		t.Errorf("DedupeKey = %q, want codex:resp:resp_real_child", res.Usage[0].DedupeKey)
	}
	if got, ok := res.Metas[0].Stats["copied_prefix_skipped"].(int); !ok || got != 3 {
		t.Errorf("copied_prefix_skipped = %v (%T), want 3", res.Metas[0].Stats["copied_prefix_skipped"], res.Metas[0].Stats["copied_prefix_skipped"])
	}
}

func TestCodexConverter_OutOfOrderRecordCountPairsNeverDoubleCount(t *testing.T) {
	// Speculative out-of-order sequence: rec(r1), rec(r2), tc(r1), tc(r2).
	// Both counts must match their respective records in the bounded window
	// and be suppressed, yielding exactly 2 usage rows.
	jsonl := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","payload":{"id":"sess-ooo","cli_version":"0.172.0"}}`,
		`{"timestamp":"2026-11-29T18:00:01Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Call 1"}}`,
		`{"timestamp":"2026-11-29T18:00:02.1Z","type":"token_usage_record","payload":{"response_id":"resp_ooo_1","usage":{"input_tokens":300,"cached_input_tokens":100,"output_tokens":20}}}`,
		`{"timestamp":"2026-11-29T18:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Call 2"}}`,
		`{"timestamp":"2026-11-29T18:00:03.1Z","type":"token_usage_record","payload":{"response_id":"resp_ooo_2","usage":{"input_tokens":500,"cached_input_tokens":200,"output_tokens":30}}}`,
		`{"timestamp":"2026-11-29T18:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":300,"cached_input_tokens":100,"output_tokens":20},"total_token_usage":{"input_tokens":300,"cached_input_tokens":100,"output_tokens":20}}}}`,
		`{"timestamp":"2026-11-29T18:00:04.1Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":500,"cached_input_tokens":200,"output_tokens":30},"total_token_usage":{"input_tokens":800,"cached_input_tokens":300,"output_tokens":50}}}}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-ooo.jsonl",
				Reader:             strings.NewReader(jsonl),
			}},
		}
	}, nil)

	if len(res.Usage) != 2 {
		t.Fatalf("out-of-order record/count usage = %d, want 2: %+v", len(res.Usage), res.Usage)
	}
	if res.Usage[0].DedupeKey != "codex:resp:resp_ooo_1" || res.Usage[1].DedupeKey != "codex:resp:resp_ooo_2" {
		t.Errorf("unexpected dedupe keys: %q, %q", res.Usage[0].DedupeKey, res.Usage[1].DedupeKey)
	}
}

func TestCodexConverter_RepeatedHeartbeatAfterNextModelOutput_BothEras(t *testing.T) {
	// Record era: rec(r1), tc(100), next assistant msg, repeated tc(100), rec(r2), tc(200) -> 2 rows.
	recordEra := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","payload":{"id":"sess-hb-rec","cli_version":"0.172.0"}}`,
		`{"timestamp":"2026-11-29T18:00:01Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Call 1"}}`,
		`{"timestamp":"2026-11-29T18:00:02.1Z","type":"token_usage_record","payload":{"response_id":"resp_hb_1","usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110}}}`,
		`{"timestamp":"2026-11-29T18:00:02.2Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110},"total_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110}}}}`,
		// Next call's model output starts, then an identical heartbeat snapshot arrives.
		`{"timestamp":"2026-11-29T18:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Call 2"}}`,
		`{"timestamp":"2026-11-29T18:00:03.1Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110},"total_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110}}}}`,
		`{"timestamp":"2026-11-29T18:00:03.2Z","type":"token_usage_record","payload":{"response_id":"resp_hb_2","usage":{"input_tokens":200,"cached_input_tokens":0,"output_tokens":20,"total_tokens":220}}}`,
		`{"timestamp":"2026-11-29T18:00:03.3Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":200,"cached_input_tokens":0,"output_tokens":20,"total_tokens":220},"total_token_usage":{"input_tokens":300,"cached_input_tokens":0,"output_tokens":30,"total_tokens":330}}}}`,
	}, "\n") + "\n"

	resRec := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-hb-rec.jsonl",
				Reader:             strings.NewReader(recordEra),
			}},
		}
	}, nil)
	if len(resRec.Usage) != 2 {
		t.Fatalf("record-era heartbeat usage = %d, want 2: %+v", len(resRec.Usage), resRec.Usage)
	}

	// token_count era: msg, tc(100), msg, repeated tc(100), tc(200) -> 2 rows.
	tcEra := strings.Join([]string{
		`{"timestamp":"2026-11-29T17:00:00Z","type":"session_meta","payload":{"id":"sess-hb-tc","cli_version":"0.158.0"}}`,
		`{"timestamp":"2026-11-29T17:00:01Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T17:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Call 1"}}`,
		`{"timestamp":"2026-11-29T17:00:02.1Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110},"total_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110}}}}`,
		`{"timestamp":"2026-11-29T17:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"Call 2"}}`,
		// Identical snapshot repeating total 100/10 after Call 2's assistant msg.
		`{"timestamp":"2026-11-29T17:00:03.1Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110},"total_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110}}}}`,
		`{"timestamp":"2026-11-29T17:00:03.2Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":200,"cached_input_tokens":0,"output_tokens":20,"total_tokens":220},"total_token_usage":{"input_tokens":300,"cached_input_tokens":0,"output_tokens":30,"total_tokens":330}}}}`,
	}, "\n") + "\n"

	resTC := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-hb-tc.jsonl",
				Reader:             strings.NewReader(tcEra),
			}},
		}
	}, nil)
	if len(resTC.Usage) != 2 {
		t.Fatalf("token_count-era heartbeat usage = %d, want 2: %+v", len(resTC.Usage), resTC.Usage)
	}
}

func TestCodexConverter_UnmatchedRecordEvictionStat(t *testing.T) {
	// 20 consecutive token_usage_records without intervening token_counts exceed
	// the bounded 16-entry window by 4, recording unmatched_record_evicted == 4.
	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","payload":{"id":"sess-evict","cli_version":"0.172.0"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-11-29T18:00:01Z","type":"turn_context","payload":{"model":"gpt-5.1-codex"}}` + "\n")
	for i := 1; i <= 20; i++ {
		inTok := 100 + i
		sb.WriteString(`{"timestamp":"2026-11-29T18:00:02Z","type":"token_usage_record","payload":{"response_id":"resp_ev_` + string(rune('a'+i-1)) + `","usage":{"input_tokens":` + strconv.Itoa(inTok) + `,"cached_input_tokens":0,"output_tokens":10}}}` + "\n")
	}

	res := kittest.CheckConformance(t, codex.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-evict.jsonl",
				Reader:             strings.NewReader(sb.String()),
			}},
		}
	}, nil)

	if len(res.Usage) != 20 {
		t.Fatalf("usage records = %d, want 20", len(res.Usage))
	}
	if got, ok := res.Metas[0].Stats["unmatched_record_evicted"].(int); !ok || got != 4 {
		t.Errorf("unmatched_record_evicted = %v (%T), want 4", res.Metas[0].Stats["unmatched_record_evicted"], res.Metas[0].Stats["unmatched_record_evicted"])
	}
}
