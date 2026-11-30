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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/geminicli"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

// FuzzGeminiCLIConverter exercises the Gemini CLI converter against arbitrary
// and adversarial native JSONL streams, asserting all Track 2 L1 output
// invariants via kittest.CheckFuzzInvariants:
//   - no panic and no unexpected error;
//   - every encoded JSONL line <= 1 MiB;
//   - valid L1 usage_record, atif_step (ATIF-v1.8 JSON Schema), and session_meta;
//   - unique dedupe_key across all files and generations;
//   - monotonic step_id per session;
//   - exactly one session_meta per session_id (<= 256 bytes);
//   - byte-identical output under reversed input file order.
func FuzzGeminiCLIConverter(f *testing.F) {
	// Seed with realistic synthetic fixtures.
	for _, name := range []string{
		"session_basic.jsonl",
		"session_subagent.jsonl",
		"session_rewind.jsonl",
	} {
		if b, err := os.ReadFile(filepath.Join("testdata", name)); err == nil {
			f.Add(b)
		}
	}

	// Structured adversarial seeds: invalid UTF-8, escapable control bytes,
	// huge strings, loosely typed fields, negative/overflow tokens, tool bursts,
	// rewinds with ID reuse, out-of-order message_update, $set session switches.
	f.Add([]byte(""))
	f.Add([]byte("not-json\n{}\n[]\n123\n\"str\"\n"))
	f.Add([]byte("{\"sessionId\":\"\xff\xfe\x00\x01\",\"kind\":42}\n{\"id\":\"m:1%2\",\"timestamp\":\"2026-11-29T18:00:01Z\",\"type\":\"gemini\",\"content\":123,\"tokens\":{\"input\":10,\"cached\":20,\"output\":-5}}\n"))
	f.Add([]byte(
		`{"sessionId":"` + strings.Repeat("a", 500) + `","kind":"subagent","parentSessionId":"` + strings.Repeat("p", 400) + `"}` + "\n" +
			`{"type":"message_update","id":"m1","tokens":{"thoughts":10,"tool":5}}` + "\n" +
			`{"id":"m1","timestamp":"2026-11-29T18:00:01Z","type":"gemini","content":"` + strings.Repeat("\\u0000\\n\\t", 200) + `","toolCalls":[{"id":"c1","name":"exec","args":{"k":"v"},"result":[{"functionResponse":{"id":"c1","name":"exec","response":{"output":"ok"}}}]}],"tokens":{"input":500,"cached":200,"output":30}}` + "\n" +
			`{"$rewindTo":"m1"}` + "\n" +
			`{"id":"m1","timestamp":"2026-11-29T18:00:02Z","type":"gemini","content":"reused","tokens":{"input":600,"cached":100,"output":40}}` + "\n" +
			`{"$set":{"sessionId":"h:deadbeef","model":"gemini-2.5-pro"}}` + "\n" +
			`{"id":"m2","timestamp":"2026-11-29T18:00:03Z","type":"gemini","content":"after switch","tokens":{"input":9223372036854775807,"cached":0,"tool":10,"output":10}}` + "\n",
	))
	f.Add([]byte(
		`{"sessionId":"s-big","kind":"main"}` + "\n" +
			`{"id":"m-big","timestamp":"2026-11-29T18:00:01Z","type":"gemini","content":"` + strings.Repeat("Z", 1200000) + `","tokens":{"input":100,"cached":50,"output":10}}` + "\n",
	))

	conv := geminicli.New()
	f.Fuzz(func(t *testing.T, data []byte) {
		makeInput := func() convert.Input {
			if len(data) < 8 {
				return convert.Input{
					Files: []convert.File{{
						NativeRelativePath: ".gemini/tmp/workspace/chats/session-fuzz-0.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data),
					}},
				}
			}
			mid := len(data) / 2
			return convert.Input{
				Files: []convert.File{
					{
						NativeRelativePath: ".gemini/tmp/workspace/chats/session-fuzz-0.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data[:mid]),
					},
					{
						NativeRelativePath: ".gemini/tmp/workspace/chats/session-fuzz-0.jsonl",
						Generation:         1,
						Reader:             bytes.NewReader(data),
					},
					{
						NativeRelativePath: ".gemini/tmp/workspace/chats/session-fuzz-1.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(data[mid:]),
					},
				},
			}
		}
		kittest.CheckFuzzInvariants(t, conv, makeInput)
	})
}
