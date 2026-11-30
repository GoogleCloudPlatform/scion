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

package pi_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/pi"
)

// FuzzPiConverter exercises the Pi converter against arbitrary and adversarial
// native session streams, asserting all Track 2 L1 output invariants via
// kittest.CheckFuzzInvariants:
//   - no panic and no unexpected error;
//   - every encoded JSONL line <= 1 MiB;
//   - valid L1 usage_record, atif_step (ATIF-v1.8 JSON Schema), and session_meta;
//   - unique dedupe_key across all files and generations;
//   - monotonic step_id per session;
//   - exactly one session_meta per session_id (<= 256 bytes);
//   - byte-identical output under reversed input file order.
func FuzzPiConverter(f *testing.F) {
	for _, name := range []string{
		"session_branched.jsonl",
		"session_forked.jsonl",
		"session_legacy_no_ids.jsonl",
	} {
		if b, err := os.ReadFile(filepath.Join("testdata", name)); err == nil {
			f.Add(b)
		}
	}

	// Structured adversarial seeds: invalid UTF-8, escapable control chars,
	// parentId cycles/self-loops, huge strings, overflow tokens/costs,
	// loosely typed fields, unmatched toolCallId, and replays.
	f.Add([]byte(""))
	f.Add([]byte("not-json\n{}\n[]\n123\n\"str\"\n"))
	f.Add([]byte("{\"type\":\"session\",\"id\":\"\xff\xfe\x00\x01\",\"timestamp\":\"2026-11-29T18:00:00Z\"}\n{\"type\":\"message\",\"id\":\"e:1%2\",\"parentId\":\"e:1%2\",\"timestamp\":1795975209500,\"message\":{\"role\":\"assistant\",\"provider\":42,\"model\":\"m\",\"usage\":{\"input\":-5,\"output\":10,\"reasoning\":99,\"cost\":{\"total\":1e30}}}}\n"))
	f.Add([]byte(
		`{"type":"session","id":"` + strings.Repeat("a", 500) + `","timestamp":"2026-11-29T18:00:00Z"}` + "\n" +
			`{"type":"message","id":"c1","parentId":"c2","timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"t1","name":"bash","arguments":"` + strings.Repeat("\\u0000\\n\\t", 100) + `"}],"usage":{"input":100,"output":20}}}` + "\n" +
			`{"type":"message","id":"c2","parentId":"c1","timestamp":"2026-11-29T18:00:02Z","message":{"role":"toolResult","toolCallId":"wrong","content":"out"}}` + "\n" +
			`{"type":"compaction","id":"c3","parentId":"c2","timestamp":"2026-11-29T18:00:03Z","summary":"` + strings.Repeat("Z", 1200000) + `","usage":{"input":9223372036854775807,"cacheRead":9223372036854775800,"output":1}}` + "\n",
	))

	conv := pi.New()
	f.Fuzz(func(t *testing.T, data []byte) {
		makeInput := func() convert.Input {
			if len(data) < 8 {
				return convert.Input{
					Files: []convert.File{{
						NativeRelativePath: ".pi/agent/sessions/--workspace--/fuzz-0.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data),
					}},
				}
			}
			mid := len(data) / 2
			return convert.Input{
				Files: []convert.File{
					{
						NativeRelativePath: ".pi/agent/sessions/--workspace--/fuzz-0.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data[:mid]),
					},
					{
						NativeRelativePath: ".pi/agent/sessions/--workspace--/fuzz-0.jsonl",
						Generation:         1,
						Reader:             bytes.NewReader(data[mid:]),
					},
				},
			}
		}
		kittest.CheckFuzzInvariants(t, conv, makeInput)
	})
}
