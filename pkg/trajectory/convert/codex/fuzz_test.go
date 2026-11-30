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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/codex"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

// FuzzCodexConverter exercises the Codex converter against arbitrary and
// adversarial native rollout streams, asserting all Track 2 L1 output
// invariants via kittest.CheckFuzzInvariants:
//   - no panic and no unexpected error;
//   - every encoded JSONL line <= 1 MiB;
//   - valid L1 usage_record, atif_step (ATIF-v1.8 JSON Schema), and session_meta;
//   - unique dedupe_key across all files and generations;
//   - monotonic step_id per session;
//   - exactly one session_meta per session_id (<= 256 bytes);
//   - byte-identical output under reversed input file order.
func FuzzCodexConverter(f *testing.F) {
	// Seed with realistic synthetic fixtures.
	for _, name := range []string{
		"session_with_records.jsonl",
		"subagent_spawn.jsonl",
		"session_token_count_only.jsonl",
	} {
		if b, err := os.ReadFile(filepath.Join("testdata", name)); err == nil {
			f.Add(b)
		}
	}

	// Structured adversarial seeds: invalid UTF-8, escapable control bytes,
	// huge strings, loosely typed fields, negative/overflow tokens, tool bursts,
	// session switches, fork bursts, and replays.
	f.Add([]byte(""))
	f.Add([]byte("not-json\n{}\n[]\n123\n\"str\"\n"))
	f.Add([]byte("{\"timestamp\":\"2026-11-29T18:00:00Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"\xff\xfe\x00\x01\",\"cli_version\":\"9.9.9\",\"source\":42}}\n{\"timestamp\":\"2026-11-29T18:00:01Z\",\"type\":\"token_usage_record\",\"payload\":{\"response_id\":\"r:1%2\",\"usage\":{\"input_tokens\":10,\"cached_input_tokens\":20,\"output_tokens\":-5}}}\n"))
	f.Add([]byte(
		`{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","payload":{"id":"` + strings.Repeat("a", 500) + `","cli_version":"0.172.0","forked_from_id":"p1","subagent_history_start_ordinal":2}}` + "\n" +
			`{"timestamp":"2026-11-29T18:00:00.100Z","type":"token_usage_record","ordinal":1,"payload":{"response_id":"resp_copied","usage":{"input_tokens":100,"cached_input_tokens":50,"output_tokens":10}}}` + "\n" +
			`{"timestamp":"2026-11-29T18:00:02Z","type":"response_item","ordinal":2,"payload":{"type":"custom_tool_call","call_id":"c1","name":"exec","input":"` + strings.Repeat("\\u0000\\n\\t", 200) + `"}}` + "\n" +
			`{"timestamp":"2026-11-29T18:00:02.1Z","type":"response_item","ordinal":3,"payload":{"type":"custom_tool_call_output","call_id":"c1","output":[{"type":"input_text","text":"ok"}]}}` + "\n" +
			`{"timestamp":"2026-11-29T18:00:03Z","type":"event_msg","ordinal":4,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":500,"cached_input_tokens":200,"output_tokens":30},"total_token_usage":{"input_tokens":500,"cached_input_tokens":200,"output_tokens":30},"cost_usd":0.01}}}` + "\n",
	))
	f.Add([]byte(
		`{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","payload":{"id":"s1","cli_version":"0.172.0"}}` + "\n" +
			`{"timestamp":"2026-11-29T18:00:01Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"` + strings.Repeat("Z", 1200000) + `"}}` + "\n" +
			`{"timestamp":"2026-11-29T18:00:02Z","type":"token_usage_record","payload":{"response_id":"resp_big","usage":{"input_tokens":9223372036854775807,"cached_input_tokens":9223372036854775800,"cache_write_input_tokens":100,"output_tokens":10}}}` + "\n",
	))

	conv := codex.New()
	f.Fuzz(func(t *testing.T, data []byte) {
		// Split across two files/generations when non-trivial to fuzz
		// multi-file ordering, cross-generation dedupe, and session merging.
		makeInput := func() convert.Input {
			if len(data) < 8 {
				return convert.Input{
					Files: []convert.File{{
						NativeRelativePath: ".codex/sessions/2026/11/29/rollout-fuzz-0.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data),
					}},
				}
			}
			mid := len(data) / 2
			return convert.Input{
				Files: []convert.File{
					{
						NativeRelativePath: ".codex/sessions/2026/11/29/rollout-fuzz-0.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data[:mid]),
					},
					{
						NativeRelativePath: ".codex/sessions/2026/11/29/rollout-fuzz-0.jsonl",
						Generation:         1,
						Reader:             bytes.NewReader(data),
					},
					{
						NativeRelativePath: ".codex/sessions/2026/11/29/rollout-fuzz-1.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data[mid:]),
					},
				},
			}
		}
		kittest.CheckFuzzInvariants(t, conv, makeInput)
	})
}
