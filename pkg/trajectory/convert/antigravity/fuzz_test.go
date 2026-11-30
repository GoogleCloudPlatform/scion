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

package antigravity_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/antigravity"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

// FuzzAntigravityConverter exercises the Antigravity converter against
// arbitrary and adversarial transcript JSONL, SQLite DB, and raw_copy_tar
// streams, asserting all Track 2 L1 output invariants via
// kittest.CheckFuzzInvariants:
//   - no panic and no unexpected error;
//   - every encoded JSONL line <= 1 MiB;
//   - valid L1 usage_record, atif_step (ATIF-v1.8 JSON Schema), and session_meta;
//   - unique dedupe_key across all files and generations;
//   - monotonic step_id per session;
//   - exactly one session_meta per session_id (<= 256 bytes);
//   - byte-identical output under reversed input file order.
func FuzzAntigravityConverter(f *testing.F) {
	if b, err := os.ReadFile(filepath.Join("testdata", "transcript_session.jsonl")); err == nil {
		f.Add(b, []byte(nil), "1.5.18")
	}

	// Adversarial transcript seeds: invalid UTF-8, escapable control bytes,
	// huge strings, loosely typed fields, non-terminal snapshot bursts,
	// missing timestamps, and tool-call bursts.
	f.Add([]byte(""), []byte(""), "")
	f.Add([]byte("not-json\n{}\n[]\n123\n\"str\"\n"), []byte("not-sqlite"), "1.5.18")
	f.Add([]byte(
		`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-11-26T13:33:20Z","content":"hello \xff\xfe\x00"}`+"\n"+
			`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"RUNNING","created_at":1795700001,"model":42,"thinking":"...","tool_calls":[{"name":"read","args":"not-an-object"}]}`+"\n"+
			`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":1795700002000,"model":"gemini-4-neon","tool_calls":[{"name":"`+strings.Repeat("x", 400)+`","args":{"k":"`+strings.Repeat("\\u0000\\n", 100)+`"}}]}`+"\n"+
			`{"step_index":2,"type":"GENERIC","source":"MODEL","status":"ERROR","created_at":"bad-ts","content":{"text":"boom"},"error":"failed","exit_code":1}`+"\n",
	), []byte("SQLite format 3\x00corrupt-body"), "9.9.9")

	conv := antigravity.NewWithOptions(antigravity.Options{
		MaxSnapshotBytes: 2 << 20, // 2 MiB cap for fast fuzz iterations
	})

	f.Fuzz(func(t *testing.T, transcriptData []byte, dbData []byte, version string) {
		workDir := t.TempDir()
		makeInput := func() convert.Input {
			var files []convert.File
			if len(transcriptData) < 8 {
				files = append(files, convert.File{
					NativeRelativePath: ".gemini/antigravity-cli/brain/fuzz-conv/.system_generated/logs/transcript_full.jsonl",
					Kind:               "jsonl_append",
					Generation:         0,
					Size:               int64(len(transcriptData)),
					Reader:             bytes.NewReader(transcriptData),
				})
			} else {
				mid := len(transcriptData) / 2
				files = append(files,
					convert.File{
						NativeRelativePath: ".gemini/antigravity-cli/brain/fuzz-conv/.system_generated/logs/transcript_full.jsonl",
						Kind:               "jsonl_append",
						Generation:         0,
						Size:               int64(mid),
						Reader:             bytes.NewReader(transcriptData[:mid]),
					},
					convert.File{
						NativeRelativePath: ".gemini/antigravity-cli/brain/fuzz-conv/.system_generated/logs/transcript_full.jsonl",
						Kind:               "jsonl_append",
						Generation:         1,
						Size:               int64(len(transcriptData)),
						Reader:             bytes.NewReader(transcriptData),
					},
				)
			}
			if len(dbData) > 0 {
				files = append(files,
					convert.File{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/fuzz-conv.db",
						Kind:               "snapshot",
						Generation:         0,
						Size:               int64(len(dbData)),
						Reader:             bytes.NewReader(dbData),
					},
					convert.File{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/fuzz-conv-fork.db",
						Kind:               "snapshot",
						Generation:         0,
						Size:               int64(len(dbData)),
						Reader:             bytes.NewReader(dbData),
					},
				)
			}
			return convert.Input{
				HarnessVersion: version,
				WorkDir:        workDir,
				Files:          files,
			}
		}
		kittest.CheckFuzzInvariants(t, conv, makeInput)
	})
}
