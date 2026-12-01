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
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/antigravity"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

// FuzzAntigravityConverter exercises the Antigravity converter against
// arbitrary and adversarial transcript JSONL, SQLite DB, and raw_copy_tar
// streams (seeded with valid SQLite DBs, valid raw_copy_tar archives with and
// without WAL, crafted tars, and corrupt DBs), asserting all Track 2 L1 output
// invariants via kittest.CheckFuzzInvariants.
func FuzzAntigravityConverter(f *testing.F) {
	transcriptSeed, _ := os.ReadFile(filepath.Join("testdata", "transcript_session.jsonl"))

	// Synthesize valid SQLite DB, raw_copy_tar (no WAL), raw_copy_tar (with WAL),
	// and crafted invalid tar seeds so fuzzing reaches the full SQLite, WAL
	// replay, agydecode, and tar-unpack code paths.
	validDB := standardJoinedDB(f)
	validTarNoWAL := buildSyntheticRawCopyTar(f, validDB, nil)

	baseSec := uint64(time.Date(2026, 11, 26, 16, 0, 0, 0, time.UTC).Unix())
	walDBBytes, walBytes := buildSyntheticWALDBPair(f,
		[]testStepRow{{
			idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
			primary: &testPBUsage{modelID: 1466, hasInput: true, input: 100, hasOutput: true, output: 10, id11: "req-fz-base"},
		}},
		[]testStepRow{{
			idx: 2, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 5,
			primary: &testPBUsage{modelID: 1466, hasInput: true, input: 200, hasOutput: true, output: 20, id11: "req-fz-wal"},
		}},
	)
	validTarWithWAL := buildSyntheticRawCopyTar(f, walDBBytes, walBytes)

	var craftedTarBuf bytes.Buffer
	tw := tar.NewWriter(&craftedTarBuf)
	_ = tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeSymlink, Name: "db", Linkname: "/etc/passwd", Mode: 0o600, Format: tar.FormatUSTAR,
	})
	_ = tw.Close()
	craftedTar := craftedTarBuf.Bytes()

	// Valid SQLite DB with wrong schema (passes PRAGMA integrity_check, fails agydecode).
	wrongSchemaDB := buildSchemaDriftDBBytes(f, `CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER);`)
	wrongSchemaTar := buildSyntheticRawCopyTar(f, wrongSchemaDB, nil)

	// Valid DB & tar seeds across explicit and auto-sniffed snapshot methods.
	f.Add(transcriptSeed, validDB, "1.5.18", uint8(1))         // vacuum_into
	f.Add(transcriptSeed, validTarNoWAL, "1.5.18", uint8(2))   // raw_copy_tar (no WAL)
	f.Add(transcriptSeed, validTarWithWAL, "1.5.18", uint8(2)) // raw_copy_tar (with WAL)
	f.Add([]byte(nil), wrongSchemaDB, "1.5.18", uint8(1))      // valid SQLite, wrong schema (vacuum_into)
	f.Add([]byte(nil), wrongSchemaTar, "1.5.18", uint8(2))     // valid SQLite, wrong schema (raw_copy_tar)
	f.Add([]byte(nil), validDB, "", uint8(0))                  // auto-sniff + unknown version
	f.Add([]byte(nil), craftedTar, "1.5.18", uint8(2))         // crafted symlink tar
	f.Add([]byte(nil), validDB, "1.5.18", uint8(3))            // rejected raw_copy method

	// Adversarial transcript & corrupt DB seeds.
	f.Add([]byte(""), []byte(""), "", uint8(0))
	f.Add([]byte("not-json\n{}\n[]\n123\n\"str\"\n"), []byte("not-sqlite"), "1.5.18", uint8(1))
	f.Add([]byte(
		`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-11-26T13:33:20Z","content":"hello \xff\xfe\x00"}`+"\n"+
			`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"RUNNING","created_at":1795700001,"model":42,"thinking":"...","tool_calls":[{"name":"read","args":"not-an-object"}]}`+"\n"+
			`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":1795700002000,"model":"gemini-4-neon","tool_calls":[{"name":"`+strings.Repeat("x", 400)+`","args":{"k":"`+strings.Repeat("\\u0000\\n", 100)+`"}}]}`+"\n"+
			`{"step_index":2,"type":"GENERIC","source":"MODEL","status":"ERROR","created_at":"bad-ts","content":{"text":"boom"},"error":"failed","exit_code":1}`+"\n",
	), []byte("SQLite format 3\x00corrupt-body"), "9.9.9", uint8(4))

	methods := []string{
		"",
		telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
		telemetrycontract.TrajectorySnapshotMethodRawCopy,
		"bogus_method",
	}

	conv := antigravity.NewWithOptions(antigravity.Options{
		MaxSnapshotBytes: 2 << 20, // 2 MiB cap for fast fuzz iterations
	})

	f.Fuzz(func(t *testing.T, transcriptData []byte, dbData []byte, version string, methodIdx uint8) {
		method := methods[int(methodIdx)%len(methods)]
		makeInput := func() convert.Input {
			workDir := t.TempDir()
			var files []convert.File
			if len(transcriptData) < 8 {
				files = append(files, convert.File{
					NativeRelativePath: ".gemini/antigravity-cli/brain/fuzz-conv/.system_generated/logs/transcript_full.jsonl",
					Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
					Generation:         0,
					Size:               int64(len(transcriptData)),
					Reader:             bytes.NewReader(transcriptData),
				})
			} else {
				mid := len(transcriptData) / 2
				files = append(files,
					convert.File{
						NativeRelativePath: ".gemini/antigravity-cli/brain/fuzz-conv/.system_generated/logs/transcript_full.jsonl",
						Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
						Generation:         0,
						Size:               int64(mid),
						Reader:             bytes.NewReader(transcriptData[:mid]),
					},
					convert.File{
						NativeRelativePath: ".gemini/antigravity-cli/brain/fuzz-conv/.system_generated/logs/transcript_full.jsonl",
						Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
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
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     method,
						Generation:         0,
						Size:               int64(len(dbData)),
						Reader:             bytes.NewReader(dbData),
					},
					convert.File{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/fuzz-conv-fork.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     method,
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
