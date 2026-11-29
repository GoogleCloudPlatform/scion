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
	trajs, err := codex.BuildTrajectories(recs)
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
	if res.Usage[0].DedupeKey != "codex:tc:99999999-8888-7777-6666-555555555555:1" {
		t.Errorf("u0.DedupeKey = %q", res.Usage[0].DedupeKey)
	}
	if res.Usage[0].Input == nil || *res.Usage[0].Input != 300 {
		t.Errorf("u0.Input = %v, want 300 (400 - 100)", res.Usage[0].Input)
	}
	if res.Usage[0].ReportedCostMicros == nil || *res.Usage[0].ReportedCostMicros != 2500 {
		t.Errorf("u0.ReportedCostMicros = %v, want 2500 ($0.0025)", res.Usage[0].ReportedCostMicros)
	}
	if res.Usage[1].DedupeKey != "codex:tc:99999999-8888-7777-6666-555555555555:2" {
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
