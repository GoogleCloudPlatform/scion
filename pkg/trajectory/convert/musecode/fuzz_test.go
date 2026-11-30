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

package musecode_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/musecode"
)

// FuzzMuseCodeConverter exercises the Muse Code converter against arbitrary and
// adversarial native session.jsonl streams, asserting all Track 2 L1 output
// invariants via kittest.CheckFuzzInvariants:
//   - no panic and no unexpected error;
//   - every encoded JSONL line <= 1 MiB;
//   - valid L1 usage_record, atif_step (ATIF-v1.8 JSON Schema), and session_meta;
//   - unique dedupe_key across all files and generations;
//   - monotonic step_id per session;
//   - exactly one session_meta per session_id (<= 256 bytes);
//   - byte-identical output under reversed input file order.
func FuzzMuseCodeConverter(f *testing.F) {
	// Seed with realistic synthetic fixtures.
	for _, name := range []string{
		"session_full.jsonl",
		"subagent_observer.jsonl",
		"session_replay_and_versions.jsonl",
	} {
		if b, err := os.ReadFile(filepath.Join("testdata", name)); err == nil {
			f.Add(b)
		}
	}

	// Structured adversarial seeds: empty, non-JSON, invalid UTF-8, escapable
	// control bytes, huge strings, loosely typed fields, negative/overflow tokens,
	// literal "h:" session IDs, tool bursts, session switches, and replays.
	f.Add([]byte(""))
	f.Add([]byte("not-json\n{}\n[]\n123\n\"str\"\n"))
	f.Add([]byte(
		"{\"schema_version\":1,\"id\":\"\xff\xfe\x00\",\"stream\":{\"id\":\"h:deadbeef\"},\"recorded_at\":1795888800000000,\"payload\":{\"kind\":\"run\",\"run_id\":\"r:1%2\",\"source_run_record_id\":\"s:3%4\",\"event\":{\"kind\":\"model_completed\",\"model\":42,\"usage\":{\"input_tokens\":10,\"cache_read_tokens\":20,\"output_tokens\":-5}}}}\n",
	))
	f.Add([]byte(
		`{"schema_version":1,"id":"e1","stream":{"id":"` + strings.Repeat("a", 500) + `"},"recorded_at":1795888800000000,"payload_schema_version":99,"payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr1","event":{"kind":"assistant_tool_calls_committed","response_id":"resp1","tool_calls":[{"call_id":"c1","name":"shell","args":"` + strings.Repeat("\\u0000\\n\\t", 200) + `"}]}}}` + "\n" +
			`{"schema_version":1,"id":"e2","stream":{"id":"` + strings.Repeat("a", 500) + `"},"recorded_at":"2026-11-29T18:00:01Z","payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr2","event":{"kind":"tool_result_batch_committed","results":[{"tool_call_id":"c1","text":"ok"},{"tool_call_id":"orphan","text":"orphan-out"}]}}}` + "\n" +
			`{"schema_version":1,"id":"e3","stream":{"id":"` + strings.Repeat("a", 500) + `"},"recorded_at":1795888802000000,"payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr3","event":{"kind":"automated_review_completed","usage":{"input_tokens":9223372036854775807,"cache_read_tokens":9223372036854775800,"cache_write_tokens":100,"output_tokens":10,"cost_usd":1e309}}}}` + "\n",
	))
	// Keep fuzz seeds compact so Go's corpus minimizer does not stall on
	// multi-MiB blobs (>1 MiB degradation is covered directly by
	// TestMuseCodeConverter_OversizedLineDegradesAndPreservesMetrics).
	f.Add([]byte(
		`{"schema_version":1,"id":"big1","stream":{"id":"s-big"},"recorded_at":1795888800000000,"payload":{"kind":"run","run_id":"r1","event":{"kind":"assistant_message_committed","text":"` + strings.Repeat("Z", 8192) + `"}}}` + "\n" +
			`{"schema_version":1,"id":"big2","stream":{"id":"s-big"},"recorded_at":1795888801000000,"payload":{"kind":"run","run_id":"r1","event":{"kind":"model_completed","usage":{"input_tokens":500,"cached_tokens":100,"output_tokens":20}}}}` + "\n",
	))

	conv := musecode.New()
	f.Fuzz(func(t *testing.T, data []byte) {
		makeInput := func() convert.Input {
			if len(data) < 8 {
				return convert.Input{
					Files: []convert.File{{
						NativeRelativePath: ".local/share/muse/sessions/2026/11/29/fuzz-root/session.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data),
					}},
				}
			}
			mid := len(data) / 2
			return convert.Input{
				Files: []convert.File{
					{
						NativeRelativePath: ".local/share/muse/sessions/2026/11/29/fuzz-root/session.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data[:mid]),
					},
					{
						NativeRelativePath: ".local/share/muse/sessions/2026/11/29/fuzz-root/session.jsonl",
						Generation:         1,
						Reader:             bytes.NewReader(data),
					},
					{
						NativeRelativePath: ".local/share/muse/sessions/2026/11/29/fuzz-root/subagents/fuzz-sub/session.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data[mid:]),
					},
				},
			}
		}
		kittest.CheckFuzzInvariants(t, conv, makeInput)
	})
}
