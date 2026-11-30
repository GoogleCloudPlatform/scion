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

package geminicli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/geminicli"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

var updateGolden = flag.Bool("update", false, "rewrite golden testdata files")

func runConvert(t *testing.T, in convert.Input) []convert.Record {
	t.Helper()
	var records []convert.Record
	if err := geminicli.New().Convert(context.Background(), in, func(r convert.Record) error {
		records = append(records, r)
		return nil
	}); err != nil {
		t.Fatalf("Convert failed: %v", err)
	}
	return records
}

func TestGeminiCLIConverter_GoldenAndConformance(t *testing.T) {
	mainBytes, err := os.ReadFile(filepath.Join("testdata", "session_basic.jsonl"))
	if err != nil {
		t.Fatalf("read session_basic.jsonl: %v", err)
	}
	subBytes, err := os.ReadFile(filepath.Join("testdata", "session_subagent.jsonl"))
	if err != nil {
		t.Fatalf("read session_subagent.jsonl: %v", err)
	}

	makeInput := func() convert.Input {
		return convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{
				{
					NativeRelativePath: ".gemini/tmp/workspace/chats/session-2026-11-29T18-18-11111111.jsonl",
					Generation:         0,
					Reader:             bytes.NewReader(mainBytes),
				},
				{
					NativeRelativePath: ".gemini/tmp/workspace/chats/session-2026-11-29T18-18-aaaaaaaa.jsonl",
					Generation:         0,
					Reader:             bytes.NewReader(subBytes),
				},
			},
		}
	}

	// Full kit conformance (convjob stream oracle, <= 1 MiB, ATIF schema, >= 20 determinism runs).
	res := kittest.CheckConformance(t, geminicli.New(), makeInput, nil)
	if len(res.Usage) != 3 {
		t.Fatalf("usage count = %d, want 3 (2 main + 1 subagent)", len(res.Usage))
	}
	if len(res.Metas) != 2 {
		t.Fatalf("session_meta count = %d, want 2", len(res.Metas))
	}

	// Verify exact Track 1 token math on g-001:
	// raw: input=1500, cached=1000, output=80, thoughts=20, tool=50
	// canonical: Input = 1500 - 1000 + 50 = 550, Output = 80 + 20 = 100, CacheRead = 1000, Reasoning = 20, CacheWrite = nil.
	u0 := res.Usage[0]
	if u0.Input == nil || *u0.Input != 550 {
		t.Fatalf("u0.Input = %v, want 550", u0.Input)
	}
	if u0.Output == nil || *u0.Output != 100 {
		t.Fatalf("u0.Output = %v, want 100", u0.Output)
	}
	if u0.CacheRead == nil || *u0.CacheRead != 1000 {
		t.Fatalf("u0.CacheRead = %v, want 1000", u0.CacheRead)
	}
	if u0.Reasoning == nil || *u0.Reasoning != 20 {
		t.Fatalf("u0.Reasoning = %v, want 20", u0.Reasoning)
	}
	if u0.CacheWrite != nil {
		t.Fatalf("u0.CacheWrite = %v, want nil", *u0.CacheWrite)
	}
	if u0.InputDerivation != telemetrycontract.InputDerivationDerived {
		t.Fatalf("u0.InputDerivation = %q, want derived", u0.InputDerivation)
	}
	if u0.TokenStatus != telemetrycontract.TokenStatusReported {
		t.Fatalf("u0.TokenStatus = %q, want reported", u0.TokenStatus)
	}

	// Build trajectories and compare against golden files.
	records := runConvert(t, makeInput())
	trajs, err := buildTrajectories(records)
	if err != nil {
		t.Fatalf("BuildTrajectories: %v", err)
	}
	if len(trajs) != 1 {
		t.Fatalf("expected 1 top-level trajectory (with embedded subagent), got %d", len(trajs))
	}
	if len(trajs[0].SubagentTrajectories) != 1 {
		t.Fatalf("expected 1 embedded subagent trajectory, got %d", len(trajs[0].SubagentTrajectories))
	}
	// Verify upsert-by-id collapsed g-001 (3 lines -> 1 step) and pure functionResponse u-002 was skipped:
	// main steps: u-001 (user), g-001 (agent with tool_calls + observation), g-002 (agent) = 3 steps.
	if len(trajs[0].Steps) != 3 {
		t.Fatalf("main steps = %d, want 3", len(trajs[0].Steps))
	}
	if len(trajs[0].Steps[1].ToolCalls) != 1 || trajs[0].Steps[1].Observation == nil || len(trajs[0].Steps[1].Observation.Results) != 1 {
		t.Fatalf("expected g-001 to carry merged tool_calls + observation, got %+v", trajs[0].Steps[1])
	}

	gotATIF, err := json.MarshalIndent(trajs[0], "", "  ")
	if err != nil {
		t.Fatalf("marshal ATIF: %v", err)
	}
	gotATIF = append(gotATIF, '\n')

	gotUsage, err := json.MarshalIndent(res.Usage, "", "  ")
	if err != nil {
		t.Fatalf("marshal usage: %v", err)
	}
	gotUsage = append(gotUsage, '\n')

	atifGoldenPath := filepath.Join("testdata", "golden", "session_basic.atif.json")
	usageGoldenPath := filepath.Join("testdata", "golden", "session_basic.usage.json")
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(atifGoldenPath), 0o755); err != nil {
			t.Fatalf("mkdir golden: %v", err)
		}
		if err := os.WriteFile(atifGoldenPath, gotATIF, 0o644); err != nil {
			t.Fatalf("write atif golden: %v", err)
		}
		if err := os.WriteFile(usageGoldenPath, gotUsage, 0o644); err != nil {
			t.Fatalf("write usage golden: %v", err)
		}
	}

	wantATIF, err := os.ReadFile(atifGoldenPath)
	if err != nil {
		t.Fatalf("read golden ATIF (run with -update to create): %v", err)
	}
	if !bytes.Equal(gotATIF, wantATIF) {
		t.Fatalf("ATIF golden mismatch.\n--- got ---\n%s\n--- want ---\n%s", gotATIF, wantATIF)
	}

	wantUsage, err := os.ReadFile(usageGoldenPath)
	if err != nil {
		t.Fatalf("read golden usage (run with -update to create): %v", err)
	}
	if !bytes.Equal(gotUsage, wantUsage) {
		t.Fatalf("usage golden mismatch.\n--- got ---\n%s\n--- want ---\n%s", gotUsage, wantUsage)
	}
}

func TestGeminiCLIConverter_RewindCountsUsageAndReplaysATIF(t *testing.T) {
	rewindBytes, err := os.ReadFile(filepath.Join("testdata", "session_rewind.jsonl"))
	if err != nil {
		t.Fatalf("read session_rewind.jsonl: %v", err)
	}
	makeInput := func() convert.Input {
		return convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-rewind.jsonl",
				Generation:         0,
				Reader:             bytes.NewReader(rewindBytes),
			}},
		}
	}

	res := kittest.CheckConformance(t, geminicli.New(), makeInput, nil)

	// Usage MUST include all 3 model calls (g-1, rewound g-2, post-rewind g-2) with distinct injective dedupe keys.
	if len(res.Usage) != 3 {
		t.Fatalf("usage count = %d, want 3 (g-1 + rewound g-2 + new g-2)", len(res.Usage))
	}
	keys := map[string]bool{}
	for _, u := range res.Usage {
		if keys[u.DedupeKey] {
			t.Fatalf("duplicate dedupe_key %q across rewind", u.DedupeKey)
		}
		keys[u.DedupeKey] = true
	}
	// Verify post-rewind g-2 got the :rw1 injective suffix.
	foundRW := false
	for k := range keys {
		if strings.HasSuffix(k, ":rw1") {
			foundRW = true
		}
	}
	if !foundRW {
		t.Fatalf("expected post-rewind reused ID to have :rw1 dedupe suffix, keys=%v", keys)
	}

	// ATIF MUST reflect the replayed final state: u-1, g-1, u-2 (corrected), g-2 (corrected) = 4 steps.
	// The rewound "Wrong direction" / "Draft response to be rewound" must NOT appear in ATIF.
	if len(res.Steps) != 4 {
		t.Fatalf("ATIF steps = %d, want 4", len(res.Steps))
	}
	for _, st := range res.Steps {
		if strings.Contains(st.Message.Text, "Wrong direction") || strings.Contains(st.Message.Text, "Draft response to be rewound") {
			t.Fatalf("rewound message leaked into ATIF step %d: %q", st.StepID, st.Message.Text)
		}
	}
	if !strings.Contains(res.Steps[2].Message.Text, "Corrected second question") {
		t.Fatalf("step 3 = %q, want Corrected second question", res.Steps[2].Message.Text)
	}
	if !strings.Contains(res.Steps[3].Message.Text, "Final corrected answer") {
		t.Fatalf("step 4 = %q, want Final corrected answer", res.Steps[3].Message.Text)
	}
}

func TestGeminiCLIConverter_MessageUpdateInOrderAndOutOfOrder(t *testing.T) {
	input := strings.Join([]string{
		`{"sessionId":"sess-upd","startTime":"2026-11-29T19:00:00Z","kind":"main"}`,
		// Out-of-order update arrives BEFORE g-out appears:
		`{"type":"message_update","id":"g-out","tokens":{"thoughts":15,"tool":10}}`,
		`{"id":"g-in","timestamp":"2026-11-29T19:00:01Z","type":"gemini","content":"initial","tokens":{"input":500,"cached":100,"output":20},"model":"gemini-2.5-pro"}`,
		// In-order update merges additional tokens and updated content:
		`{"type":"message_update","id":"g-in","content":"final text","tokens":{"output":30,"thoughts":5}}`,
		`{"id":"g-out","timestamp":"2026-11-29T19:00:02Z","type":"gemini","content":"after update","tokens":{"input":400,"cached":50,"output":25},"model":"gemini-2.5-pro"}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, geminicli.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-upd.jsonl",
				Generation:         0,
				Reader:             strings.NewReader(input),
			}},
		}
	}, nil)

	if len(res.Usage) != 2 {
		t.Fatalf("usage count = %d, want 2", len(res.Usage))
	}
	// g-in: input=500-100=400, output=30+5=35, cached=100, reasoning=5
	if *res.Usage[0].Input != 400 || *res.Usage[0].Output != 35 || *res.Usage[0].Reasoning != 5 {
		t.Fatalf("g-in merged tokens mismatch: %+v", res.Usage[0])
	}
	// g-out: input=400-50+10=360, output=25+15=40, cached=50, reasoning=15
	if *res.Usage[1].Input != 360 || *res.Usage[1].Output != 40 || *res.Usage[1].Reasoning != 15 {
		t.Fatalf("g-out merged tokens mismatch: %+v", res.Usage[1])
	}
	if res.Steps[0].Message.Text != "final text" {
		t.Fatalf("step 1 text = %q, want %q", res.Steps[0].Message.Text, "final text")
	}
}

func TestGeminiCLIConverter_VersionGating(t *testing.T) {
	line := strings.Join([]string{
		`{"sessionId":"sess-ver","startTime":"2026-11-29T19:00:00Z","kind":"main"}`,
		`{"id":"g-1","timestamp":"2026-11-29T19:00:01Z","type":"gemini","content":"hi","tokens":{"input":100,"cached":20,"output":10,"thoughts":0,"tool":0},"model":"gemini-2.5-pro"}`,
	}, "\n") + "\n"

	cases := []struct {
		ver        string
		wantStatus string
	}{
		{"0.40.0", telemetrycontract.TokenStatusReported},
		{"0.62.0", telemetrycontract.TokenStatusReported},
		{"0.71.1", telemetrycontract.TokenStatusReported},
		{"", telemetrycontract.TokenStatusReported},
		{"0.4.0", telemetrycontract.TokenStatusUnverified},
		{"0.39.0", telemetrycontract.TokenStatusUnverified},
		{"0.72.0", telemetrycontract.TokenStatusUnverified},
		{"0.79.0", telemetrycontract.TokenStatusUnverified},
		{"1.0.0", telemetrycontract.TokenStatusUnverified},
		{"9.9.9-beta", telemetrycontract.TokenStatusUnverified},
	}
	for _, tc := range cases {
		t.Run("ver="+tc.ver, func(t *testing.T) {
			res := kittest.CheckConformance(t, geminicli.New(), func() convert.Input {
				return convert.Input{
					HarnessVersion: tc.ver,
					Files: []convert.File{{
						NativeRelativePath: ".gemini/tmp/workspace/chats/session-ver.jsonl",
						Generation:         0,
						Reader:             strings.NewReader(line),
					}},
				}
			}, nil)
			if len(res.Usage) != 1 {
				t.Fatalf("usage count = %d, want 1", len(res.Usage))
			}
			if res.Usage[0].TokenStatus != tc.wantStatus {
				t.Fatalf("TokenStatus = %q, want %q", res.Usage[0].TokenStatus, tc.wantStatus)
			}
		})
	}
}

func TestGeminiCLIConverter_MalformedTokensAndMissingTimestamp(t *testing.T) {
	input := strings.Join([]string{
		`{"sessionId":"sess-edge","startTime":"2026-11-29T19:00:00Z","kind":"main"}`,
		// cached > input -> malformed
		`{"id":"g-mal-1","timestamp":"2026-11-29T19:00:01Z","type":"gemini","content":"bad cached","tokens":{"input":10,"cached":50,"output":5},"model":"gemini-2.5-pro"}`,
		// negative output -> malformed
		`{"id":"g-mal-2","timestamp":"2026-11-29T19:00:02Z","type":"gemini","content":"neg out","tokens":{"input":10,"cached":0,"output":-1},"model":"gemini-2.5-pro"}`,
		// missing timestamp -> usage skipped + parse_error recorded, step still emitted without timestamp
		`{"id":"g-nots","type":"gemini","content":"no ts","tokens":{"input":100,"cached":0,"output":10},"model":"gemini-2.5-pro"}`,
		// invalid JSON line -> parse_error recorded
		`{not valid json`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, geminicli.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-edge.jsonl",
				Generation:         0,
				Reader:             strings.NewReader(input),
			}},
		}
	}, nil)

	if len(res.Usage) != 2 {
		t.Fatalf("usage count = %d, want 2 (2 malformed; missing-ts skipped)", len(res.Usage))
	}
	for i, u := range res.Usage {
		if u.TokenStatus != telemetrycontract.TokenStatusMalformed {
			t.Fatalf("usage[%d].TokenStatus = %q, want malformed", i, u.TokenStatus)
		}
		if u.Input != nil || u.Output != nil || u.CacheRead != nil || u.Reasoning != nil {
			t.Fatalf("malformed usage[%d] must have nil token fields: %+v", i, u)
		}
	}
	// Step 3 (g-nots) must have nil Timestamp (no fabricated timestamp).
	if len(res.Steps) != 3 {
		t.Fatalf("steps = %d, want 3", len(res.Steps))
	}
	if res.Steps[2].Timestamp != nil {
		t.Fatalf("expected nil timestamp on g-nots step, got %q", *res.Steps[2].Timestamp)
	}
	// Parse errors recorded in session_meta.
	if len(res.Metas) != 1 {
		t.Fatalf("metas = %d, want 1", len(res.Metas))
	}
	pe, ok := res.Metas[0].Stats["parse_error"].(map[string]any)
	if !ok || pe["count"] != 2 {
		t.Fatalf("expected parse_error.count == 2 (missing ts + bad JSON), got %#v", res.Metas[0].Stats["parse_error"])
	}
}

func TestGeminiCLIConverter_MultiGenerationDedupe(t *testing.T) {
	// Use the real 0.71.1 per-call line sequence (header, user, $set, gemini,
	// $set, gemini toolCalls scheduled, gemini toolCalls success+result,
	// user functionResponse, $set) across generation 0 and generation 1,
	// including a $rewindTo in generation 1 of a message already emitted in gen 0.
	gen0 := strings.Join([]string{
		`{"sessionId":"sess-mg","projectHash":"projhash0001","startTime":"2026-11-29T19:00:00Z","lastUpdated":"2026-11-29T19:00:00Z","kind":"main"}`,
		`{"id":"u-1","timestamp":"2026-11-29T19:00:01Z","type":"user","content":[{"text":"Hello"}]}`,
		`{"$set":{"lastUpdated":"2026-11-29T19:00:01.05Z"}}`,
		`{"id":"g-1","timestamp":"2026-11-29T19:00:02Z","type":"gemini","content":"World","thoughts":[{"subject":"Step","description":"Run echo.","timestamp":"2026-11-29T19:00:01.9Z"}],"tokens":{"input":100,"cached":0,"output":10,"thoughts":2,"tool":0,"total":112},"model":"gemini-2.5-pro"}`,
		`{"$set":{"lastUpdated":"2026-11-29T19:00:02.05Z"}}`,
		`{"id":"g-1","timestamp":"2026-11-29T19:00:02Z","type":"gemini","content":"World","thoughts":[{"subject":"Step","description":"Run echo.","timestamp":"2026-11-29T19:00:01.9Z"}],"toolCalls":[{"id":"tc-1","name":"run_shell_command","args":{"command":"echo hi"},"status":"scheduled","timestamp":"2026-11-29T19:00:02.1Z"}],"tokens":{"input":100,"cached":0,"output":10,"thoughts":2,"tool":0,"total":112},"model":"gemini-2.5-pro"}`,
		`{"id":"g-1","timestamp":"2026-11-29T19:00:02Z","type":"gemini","content":"World","thoughts":[{"subject":"Step","description":"Run echo.","timestamp":"2026-11-29T19:00:01.9Z"}],"toolCalls":[{"id":"tc-1","name":"run_shell_command","args":{"command":"echo hi"},"status":"success","result":[{"functionResponse":{"id":"tc-1","name":"run_shell_command","response":{"output":"hi\n"}}}],"resultDisplay":"hi","timestamp":"2026-11-29T19:00:02.1Z"}],"tokens":{"input":100,"cached":0,"output":10,"thoughts":2,"tool":0,"total":112},"model":"gemini-2.5-pro"}`,
		`{"id":"u-1-fr","timestamp":"2026-11-29T19:00:02.5Z","type":"user","content":[{"functionResponse":{"id":"tc-1","name":"run_shell_command","response":{"output":"hi\n"}}}]}`,
		`{"$set":{"lastUpdated":"2026-11-29T19:00:02.55Z"}}`,
	}, "\n") + "\n"
	gen1 := gen0 + strings.Join([]string{
		`{"id":"g-2","timestamp":"2026-11-29T19:00:03Z","type":"gemini","content":"Again","tokens":{"input":200,"cached":50,"output":15,"thoughts":0,"tool":0,"total":215},"model":"gemini-2.5-pro"}`,
		`{"$set":{"lastUpdated":"2026-11-29T19:00:03.05Z"}}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, geminicli.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{
				{
					NativeRelativePath: ".gemini/tmp/workspace/chats/session-mg.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(gen0),
				},
				{
					NativeRelativePath: ".gemini/tmp/workspace/chats/session-mg.jsonl",
					Generation:         1,
					Reader:             strings.NewReader(gen1),
				},
			},
		}
	}, nil)

	if len(res.Usage) != 2 {
		t.Fatalf("usage count = %d, want 2 (g-1 deduped across gen0/gen1 + g-2)", len(res.Usage))
	}
	if len(res.Steps) != 3 {
		t.Fatalf("steps = %d, want 3 (u-1, g-1, g-2 without cross-gen duplicates)", len(res.Steps))
	}
	if len(res.Metas) != 1 {
		t.Fatalf("metas = %d, want 1", len(res.Metas))
	}
	if dup, _ := res.Metas[0].Stats["duplicate_usage_skipped"].(int); dup != 1 {
		t.Fatalf("duplicate_usage_skipped = %v, want 1", res.Metas[0].Stats["duplicate_usage_skipped"])
	}
}

func TestGeminiCLIConverter_MixedTextAndFunctionResponseUserTurn(t *testing.T) {
	// Real 0.71.1 captures can include a user message with both text and
	// functionResponse parts; the text must be emitted as a user step while
	// functionResponse-only user turns are skipped.
	input := strings.Join([]string{
		`{"sessionId":"sess-mixed","startTime":"2026-11-29T19:00:00Z","kind":"main"}`,
		`{"id":"u-fr-only","timestamp":"2026-11-29T19:00:01Z","type":"user","content":[{"functionResponse":{"id":"tc-1","name":"run_shell_command","response":{"output":"ok"}}}]}`,
		`{"id":"u-mixed","timestamp":"2026-11-29T19:00:02Z","type":"user","content":[{"text":"Follow-up user note"},{"functionResponse":{"id":"tc-2","name":"run_shell_command","response":{"output":"ok"}}}]}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, geminicli.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-mixed.jsonl",
				Generation:         0,
				Reader:             strings.NewReader(input),
			}},
		}
	}, nil)

	if len(res.Steps) != 1 {
		t.Fatalf("steps = %d, want 1 (only mixed user turn with text)", len(res.Steps))
	}
	if res.Steps[0].Source != "user" || res.Steps[0].Message.Text != "Follow-up user note" {
		t.Fatalf("unexpected step: %+v", res.Steps[0])
	}
}

func TestGeminiCLIConverter_SessionSwitchPropagatesEmitError(t *testing.T) {
	input := strings.Join([]string{
		`{"sessionId":"sess-A","startTime":"2026-11-29T19:00:00Z","kind":"main"}`,
		`{"id":"u-1","timestamp":"2026-11-29T19:00:01Z","type":"user","content":[{"text":"Hello A"}]}`,
		`{"$set":{"sessionId":"sess-B"}}`,
		`{"id":"u-2","timestamp":"2026-11-29T19:00:02Z","type":"user","content":[{"text":"Hello B"}]}`,
	}, "\n") + "\n"

	// Fail ONLY on the first emit call (which occurs inside flushAll during the
	// mid-file sessionId switch). Subsequent emits succeed, so swallowing the
	// flushAll error would cause Convert to return nil instead of wantErr.
	wantErr := errors.New("sink broken pipe")
	calls := 0
	err := geminicli.New().Convert(context.Background(), convert.Input{
		HarnessVersion: "0.71.1",
		Files: []convert.File{{
			NativeRelativePath: ".gemini/tmp/workspace/chats/session-switch.jsonl",
			Generation:         0,
			Reader:             strings.NewReader(input),
		}},
	}, func(convert.Record) error {
		calls++
		if calls == 1 {
			return wantErr
		}
		return nil
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Convert error = %v, want %v (emit calls=%d)", err, wantErr, calls)
	}
	if calls != 1 {
		t.Fatalf("expected Convert to stop after first failed emit, got %d calls", calls)
	}
}

func TestGeminiCLIConverter_RewoundMessageUpsertedAfterRewindCountedOnce(t *testing.T) {
	input := strings.Join([]string{
		`{"sessionId":"sess-rw-upsert","startTime":"2026-11-29T19:00:00Z","kind":"main"}`,
		`{"id":"u-1","timestamp":"2026-11-29T19:00:01Z","type":"user","content":[{"text":"Prompt"}]}`,
		`{"id":"g-1","timestamp":"2026-11-29T19:00:02Z","type":"gemini","content":"Response","tokens":{"input":1000,"cached":200,"output":50,"thoughts":10,"tool":0,"total":1060},"model":"gemini-2.5-pro"}`,
		`{"$rewindTo":"g-1"}`,
		// Late upsert of the same rewound message g-1 (same timestamp and tokens, adding toolCalls):
		`{"id":"g-1","timestamp":"2026-11-29T19:00:02Z","type":"gemini","content":"Response","toolCalls":[{"id":"tc-1","name":"run_shell_command","args":{"command":"ls"},"status":"success","result":[{"functionResponse":{"id":"tc-1","name":"run_shell_command","response":{"output":"ok"}}}]}],"tokens":{"input":1000,"cached":200,"output":50,"thoughts":10,"tool":0,"total":1060},"model":"gemini-2.5-pro"}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, geminicli.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-rw-upsert.jsonl",
				Generation:         0,
				Reader:             strings.NewReader(input),
			}},
		}
	}, nil)

	if len(res.Usage) != 1 {
		t.Fatalf("usage count = %d, want 1 (late upsert of rewound g-1 must not double-count)", len(res.Usage))
	}
	if *res.Usage[0].Input != 800 || *res.Usage[0].Output != 60 {
		t.Fatalf("unexpected usage totals: %+v", res.Usage[0])
	}
}

func TestGeminiCLIConverter_RewoundMultipleCopiesLateUpsertCountedOnce(t *testing.T) {
	// Sequence: call A (id=g-1) -> rewind A -> new call B (reusing id=g-1) ->
	// rewind B -> late upsert of A (same ts + tokens as A).
	// Both A and B must be counted exactly once (total input = 100 + 150 = 250).
	input := strings.Join([]string{
		`{"sessionId":"sess-rw-multi","startTime":"2026-11-29T19:00:00Z","kind":"main"}`,
		`{"id":"u-1","timestamp":"2026-11-29T19:00:01Z","type":"user","content":[{"text":"Prompt A"}]}`,
		`{"id":"g-1","timestamp":"2026-11-29T19:00:02Z","type":"gemini","content":"Resp A","tokens":{"input":100,"cached":0,"output":10,"thoughts":0,"tool":0,"total":110},"model":"gemini-2.5-pro"}`,
		`{"$rewindTo":"g-1"}`,
		`{"id":"g-1","timestamp":"2026-11-29T19:00:03Z","type":"gemini","content":"Resp B","tokens":{"input":150,"cached":0,"output":20,"thoughts":0,"tool":0,"total":170},"model":"gemini-2.5-pro"}`,
		`{"$rewindTo":"g-1"}`,
		// Late upsert of earlier rewound copy A:
		`{"id":"g-1","timestamp":"2026-11-29T19:00:02Z","type":"gemini","content":"Resp A","toolCalls":[{"id":"tc-a","name":"run_shell_command","args":{"command":"true"},"status":"success","result":[{"functionResponse":{"id":"tc-a","name":"run_shell_command","response":{"output":"ok"}}}]}],"tokens":{"input":100,"cached":0,"output":10,"thoughts":0,"tool":0,"total":110},"model":"gemini-2.5-pro"}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, geminicli.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-rw-multi.jsonl",
				Generation:         0,
				Reader:             strings.NewReader(input),
			}},
		}
	}, nil)

	if len(res.Usage) != 2 {
		t.Fatalf("usage count = %d, want 2 (A + B; late upsert of A must not double-count)", len(res.Usage))
	}
	var totalInput int64
	for _, u := range res.Usage {
		if u.Input != nil {
			totalInput += *u.Input
		}
	}
	if totalInput != 250 {
		t.Fatalf("total input = %d, want 250", totalInput)
	}
}

func TestGeminiCLIConverter_TruncatedToolArgsRetainsPreview(t *testing.T) {
	largeBody := strings.Repeat("line of legitimate file content\n", 2500) // ~80 KiB > 64 KiB cap
	bodyJSON, err := json.Marshal(largeBody)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	argsJSON := `{"path":"/workspace/large_output.txt","content":` + string(bodyJSON) + `}`
	input := strings.Join([]string{
		`{"sessionId":"sess-preview","startTime":"2026-11-29T19:00:00Z","kind":"main"}`,
		`{"id":"g-1","timestamp":"2026-11-29T19:00:02Z","type":"gemini","content":"Writing file","toolCalls":[{"id":"tc-wf","name":"write_file","args":` + argsJSON + `,"status":"success","result":[{"functionResponse":{"id":"tc-wf","name":"write_file","response":{"output":"written"}}}]}],"tokens":{"input":500,"cached":0,"output":50,"thoughts":0,"tool":0,"total":550},"model":"gemini-2.5-pro"}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, geminicli.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-preview.jsonl",
				Generation:         0,
				Reader:             strings.NewReader(input),
			}},
		}
	}, nil)

	if len(res.Steps) != 1 || len(res.Steps[0].ToolCalls) != 1 {
		t.Fatalf("expected 1 step with 1 tool call, got %+v", res.Steps)
	}
	gotArgs := res.Steps[0].ToolCalls[0].Arguments
	if trunc, _ := gotArgs["_truncated"].(bool); !trunc {
		t.Fatalf("expected _truncated=true, got %+v", gotArgs)
	}
	preview, _ := gotArgs["_preview"].(string)
	if !strings.Contains(preview, "/workspace/large_output.txt") || !strings.HasSuffix(preview, "... [truncated]") {
		t.Fatalf("expected _preview to retain file path and truncation marker, got %q", preview)
	}
	if len(res.Metas) != 1 {
		t.Fatalf("expected 1 session_meta, got %d", len(res.Metas))
	}
	if n, _ := res.Metas[0].Stats["truncated_tool_args"].(int); n != 1 {
		t.Fatalf("truncated_tool_args = %v, want 1", res.Metas[0].Stats["truncated_tool_args"])
	}
}

type hostilePendingUpdateReader struct {
	totalLines  int
	curLine     int
	buf         []byte
	pos         int
	toolCalls   int
	argsPayload string
	textPayload string
	resPayload  string
	sampleEvery int
	peakLive    uint64
}

func (r *hostilePendingUpdateReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.buf) {
		if r.sampleEvery > 0 && r.curLine > 0 && r.curLine%r.sampleEvery == 0 {
			runtime.GC()
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > r.peakLive {
				r.peakLive = ms.HeapAlloc
			}
		}
		if r.curLine > r.totalLines {
			return 0, io.EOF
		}
		if r.curLine == 0 {
			r.buf = []byte(`{"sessionId":"sess-hostile-upd","startTime":"2026-11-29T19:00:00Z","kind":"main"}` + "\n")
		} else {
			var sb strings.Builder
			fmt.Fprintf(&sb, `{"type":"message_update","id":"missing-%04d","content":"%s","thoughts":[{"subject":"S","description":"%s"}],"toolCalls":[`,
				r.curLine, r.textPayload, r.textPayload)
			tcCount := r.toolCalls
			if tcCount <= 0 {
				tcCount = 1
			}
			for i := 0; i < tcCount; i++ {
				if i > 0 {
					sb.WriteByte(',')
				}
				fmt.Fprintf(&sb, `{"id":"t%d","name":"exec","args":{"blob":"%s"},"result":[{"functionResponse":{"id":"t%d","name":"exec","response":{"output":"%s"}}}]}`,
					i, r.argsPayload, i, r.resPayload)
			}
			sb.WriteString(`],"tokens":{"input":100,"cached":0,"output":10}}` + "\n")
			r.buf = []byte(sb.String())
		}
		r.curLine++
		r.pos = 0
	}
	n := copy(p, r.buf[r.pos:])
	r.pos += n
	return n, nil
}

func TestGeminiCLIConverter_PendingUpdatesMemoryBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping hostile pending_update memory test in -short mode")
	}

	t.Run("oversized_args_capped", func(t *testing.T) {
		// 260 out-of-order updates with 1 MiB args each -> exercises 64 KiB args cap.
		reader := &hostilePendingUpdateReader{
			totalLines:  260,
			toolCalls:   1,
			argsPayload: strings.Repeat("A", 1024*1024),
			textPayload: strings.Repeat("B", 32*1024),
			resPayload:  strings.Repeat("C", 32*1024),
			sampleEvery: 40,
		}
		var metas []convert.SessionMeta
		err := geminicli.New().Convert(context.Background(), convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-hostile-args.jsonl",
				Generation:         0,
				Reader:             reader,
			}},
		}, func(rec convert.Record) error {
			if rec.Type == convert.RecordTypeSessionMeta && rec.SessionMeta != nil {
				metas = append(metas, *rec.SessionMeta)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Convert failed: %v", err)
		}
		peakMiB := float64(reader.peakLive) / (1024 * 1024)
		t.Logf("oversized_args_capped peak live HeapAlloc = %.1f MiB", peakMiB)
		if peakMiB > 64.0 {
			t.Fatalf("peak live HeapAlloc = %.1f MiB exceeds 64.0 MiB bound", peakMiB)
		}
		if len(metas) != 1 {
			t.Fatalf("expected 1 session_meta, got %d", len(metas))
		}
		if dropped, _ := metas[0].Stats["pending_updates_dropped"].(int); dropped <= 0 {
			t.Fatalf("expected pending_updates_dropped > 0, got %v", metas[0].Stats["pending_updates_dropped"])
		}
		if trunc, _ := metas[0].Stats["truncated_tool_args"].(int); trunc != 260 {
			t.Fatalf("expected truncated_tool_args == 260, got %v", metas[0].Stats["truncated_tool_args"])
		}
	})

	t.Run("under_cap_fat_updates_byte_budget", func(t *testing.T) {
		// 120 unknown-id updates whose per-call args stay strictly UNDER the
		// 64 KiB args cap (48 KiB args x 8 calls + 120 KiB results + 180 KiB
		// content + 180 KiB thoughts per update). truncated_tool_args must be 0,
		// so ONLY the pendingUpd byte budget and single-update strip bound heap.
		// Without them, 120 updates retain > 150 MiB live heap.
		reader := &hostilePendingUpdateReader{
			totalLines:  120,
			toolCalls:   8,
			argsPayload: strings.Repeat("a", 48*1024),
			textPayload: strings.Repeat("b", 180*1024),
			resPayload:  strings.Repeat("c", 100*1024),
			sampleEvery: 20,
		}
		var metas []convert.SessionMeta
		err := geminicli.New().Convert(context.Background(), convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-hostile-fat.jsonl",
				Generation:         0,
				Reader:             reader,
			}},
		}, func(rec convert.Record) error {
			if rec.Type == convert.RecordTypeSessionMeta && rec.SessionMeta != nil {
				metas = append(metas, *rec.SessionMeta)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Convert failed: %v", err)
		}
		peakMiB := float64(reader.peakLive) / (1024 * 1024)
		t.Logf("under_cap_fat_updates_byte_budget peak live HeapAlloc = %.1f MiB", peakMiB)
		if peakMiB > 64.0 {
			t.Fatalf("peak live HeapAlloc = %.1f MiB exceeds 64.0 MiB bound", peakMiB)
		}
		if len(metas) != 1 {
			t.Fatalf("expected 1 session_meta, got %d", len(metas))
		}
		if trunc, _ := metas[0].Stats["truncated_tool_args"].(int); trunc != 0 {
			t.Fatalf("expected truncated_tool_args == 0 (all args under 64 KiB cap), got %d", trunc)
		}
		if dropped, _ := metas[0].Stats["pending_updates_dropped"].(int); dropped <= 0 {
			t.Fatalf("expected pending_updates_dropped > 0 from byte budget, got %v", metas[0].Stats["pending_updates_dropped"])
		}
	})

	t.Run("under_2mib_entries_byte_budget_eviction", func(t *testing.T) {
		// 256 unknown-id updates whose per-call args stay under the 64 KiB cap
		// AND whose per-entry estimated size stays under maxPendingUpdateBytes
		// (2 MiB): 3 tool calls x (63 KiB args + 120 KiB result) + 250 KiB
		// content + 250 KiB thoughts (~1.6 MiB estimated per entry).
		// Neither the args cap, nor the single-update strip, nor the 256-entry
		// count cap fires — ONLY byte-budget eviction bounds live heap.
		reader := &hostilePendingUpdateReader{
			totalLines:  256,
			toolCalls:   3,
			argsPayload: strings.Repeat("a", 63*1024),
			textPayload: strings.Repeat("b", 250*1024),
			resPayload:  strings.Repeat("c", 120*1024),
			sampleEvery: 32,
		}
		var metas []convert.SessionMeta
		err := geminicli.New().Convert(context.Background(), convert.Input{
			HarnessVersion: "0.71.1",
			Files: []convert.File{{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-hostile-evict.jsonl",
				Generation:         0,
				Reader:             reader,
			}},
		}, func(rec convert.Record) error {
			if rec.Type == convert.RecordTypeSessionMeta && rec.SessionMeta != nil {
				metas = append(metas, *rec.SessionMeta)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Convert failed: %v", err)
		}
		peakMiB := float64(reader.peakLive) / (1024 * 1024)
		t.Logf("under_2mib_entries_byte_budget_eviction peak live HeapAlloc = %.1f MiB", peakMiB)
		if peakMiB > 64.0 {
			t.Fatalf("peak live HeapAlloc = %.1f MiB exceeds 64.0 MiB bound", peakMiB)
		}
		if len(metas) != 1 {
			t.Fatalf("expected 1 session_meta, got %d", len(metas))
		}
		if trunc, _ := metas[0].Stats["truncated_tool_args"].(int); trunc != 0 {
			t.Fatalf("expected truncated_tool_args == 0 (all args under 64 KiB cap), got %d", trunc)
		}
		if dropped, _ := metas[0].Stats["pending_updates_dropped"].(int); dropped < 200 {
			t.Fatalf("expected pending_updates_dropped >= 200 from byte-budget eviction, got %v", metas[0].Stats["pending_updates_dropped"])
		}
	})
}
