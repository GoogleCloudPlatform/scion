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

package v2

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestGeneratedTypesUpToDate(t *testing.T) {
	tmpOut := filepath.Join(t.TempDir(), "types_gen.go")
	cmd := exec.Command("go", "run", "gen_types.go", "-out", tmpOut)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run gen_types.go: %v\n%s", err, string(out))
	}
	want, err := os.ReadFile(tmpOut)
	if err != nil {
		t.Fatalf("read generated types: %v", err)
	}
	got, err := os.ReadFile("types_gen.go")
	if err != nil {
		t.Fatalf("read committed types_gen.go: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("types_gen.go is out of date; run `go generate ./pkg/trajectory/atif/v2/...`")
	}
}

func TestSchemaCompilationOffline(t *testing.T) {
	recSchema, stpSchema, err := compileSchemas()
	if err != nil {
		t.Fatalf("compileSchemas failed: %v", err)
	}
	if recSchema == nil || stpSchema == nil {
		t.Fatalf("compileSchemas returned nil schema")
	}
}

func TestConformance_TrajectoriesValid(t *testing.T) {
	baseDir := filepath.Join("testdata", "conformance", "trajectories", "valid")
	entries := mustReadCaseDirs(t, baseDir)
	if len(entries) != 6 {
		t.Fatalf("expected 6 trajectories/valid conformance cases, got %d", len(entries))
	}
	for _, name := range entries {
		t.Run(name, func(t *testing.T) {
			inPath := filepath.Join(baseDir, name, "input.atif.jsonl")
			raw, err := os.ReadFile(inPath)
			if err != nil {
				t.Fatalf("read %s: %v", inPath, err)
			}
			if err := ValidateTrajectoriesStream(bytes.NewReader(raw)); err != nil {
				t.Fatalf("ValidateTrajectoriesStream rejected valid fixture %s: %v", name, err)
			}
			// Verify format detector identifies trajectories NDJSON.
			det, err := DetectFormatBytes(raw)
			if err != nil {
				t.Fatalf("DetectFormatBytes(%s): %v", name, err)
			}
			if det.Format != FormatV2NDJSON || det.DocumentType != DocumentTypeTrajectories {
				t.Fatalf("DetectFormatBytes(%s) = %+v, want FormatV2NDJSON/trajectories", name, det)
			}
			// Verify strict Decoder reads every record cleanly and round-trips through Encoder.
			dec := NewDecoder(bytes.NewReader(raw))
			var out bytes.Buffer
			enc := NewEncoder(&out)
			count := 0
			for {
				rec, err := dec.Decode()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("Decode(%s) record %d: %v", name, count+1, err)
				}
				if err := enc.EncodeRecord(rec); err != nil {
					t.Fatalf("EncodeRecord(%s) record %d: %v", name, count+1, err)
				}
				count++
			}
			if count == 0 {
				t.Fatalf("decoded 0 records from %s", name)
			}
			if err := ValidateTrajectoriesStream(bytes.NewReader(out.Bytes())); err != nil {
				t.Fatalf("re-encoded %s failed ValidateTrajectoriesStream: %v", name, err)
			}
		})
	}
}

func TestConformance_TrajectoriesInvalid(t *testing.T) {
	baseDir := filepath.Join("testdata", "conformance", "trajectories", "invalid")
	entries := mustReadCaseDirs(t, baseDir)
	if len(entries) != 26 {
		t.Fatalf("expected 26 trajectories/invalid conformance cases, got %d", len(entries))
	}
	for _, name := range entries {
		t.Run(name, func(t *testing.T) {
			inPath := filepath.Join(baseDir, name, "input.atif.jsonl")
			raw, err := os.ReadFile(inPath)
			if err != nil {
				t.Fatalf("read %s: %v", inPath, err)
			}
			if err := ValidateTrajectoriesStream(bytes.NewReader(raw)); err == nil {
				t.Fatalf("ValidateTrajectoriesStream unexpectedly accepted invalid fixture %s", name)
			}
		})
	}
}

func TestConformance_EventsValid(t *testing.T) {
	baseDir := filepath.Join("testdata", "conformance", "events", "valid")
	entries := mustReadCaseDirs(t, baseDir)
	if len(entries) != 15 {
		t.Fatalf("expected 15 events/valid conformance cases, got %d", len(entries))
	}
	for _, name := range entries {
		t.Run(name, func(t *testing.T) {
			inPath := filepath.Join(baseDir, name, "input.atif-e.jsonl")
			raw, err := os.ReadFile(inPath)
			if err != nil {
				t.Fatalf("read %s: %v", inPath, err)
			}
			if err := ValidateEventsStream(bytes.NewReader(raw)); err != nil {
				t.Fatalf("ValidateEventsStream rejected valid fixture %s: %v", name, err)
			}
		})
	}
}

func TestConformance_EventsInvalid(t *testing.T) {
	baseDir := filepath.Join("testdata", "conformance", "events", "invalid")
	entries := mustReadCaseDirs(t, baseDir)
	if len(entries) != 23 {
		t.Fatalf("expected 23 events/invalid conformance cases, got %d", len(entries))
	}
	for _, name := range entries {
		t.Run(name, func(t *testing.T) {
			inPath := filepath.Join(baseDir, name, "input.atif-e.jsonl")
			raw, err := os.ReadFile(inPath)
			if err != nil {
				t.Fatalf("read %s: %v", inPath, err)
			}
			if err := ValidateEventsStream(bytes.NewReader(raw)); err == nil {
				t.Fatalf("ValidateEventsStream unexpectedly accepted invalid fixture %s", name)
			}
		})
	}
}

func TestConformance_Reader(t *testing.T) {
	baseDir := filepath.Join("testdata", "conformance", "reader")
	entries := mustReadCaseDirs(t, baseDir)
	if len(entries) != 5 {
		t.Fatalf("expected 5 reader conformance cases, got %d", len(entries))
	}
	for _, name := range entries {
		t.Run(name, func(t *testing.T) {
			caseDir := filepath.Join(baseDir, name)
			inFiles, err := filepath.Glob(filepath.Join(caseDir, "input.*"))
			if err != nil || len(inFiles) == 0 {
				t.Fatalf("find input file in %s: %v", caseDir, err)
			}
			inPath := inFiles[0]
			if strings.HasSuffix(inPath, ".zst") {
				t.Skip("zstd (.zst) reader fixtures are out of scope for Phase 1 (deferred to follow-up issue)")
			}
			expFiles, err := filepath.Glob(filepath.Join(caseDir, "expected.*"))
			if err != nil || len(expFiles) == 0 {
				t.Fatalf("find expected file in %s: %v", caseDir, err)
			}
			expPath := expFiles[0]

			rawIn, err := os.ReadFile(inPath)
			if err != nil {
				t.Fatalf("read %s: %v", inPath, err)
			}
			rawExp, err := os.ReadFile(expPath)
			if err != nil {
				t.Fatalf("read %s: %v", expPath, err)
			}

			dec := NewLenientDecoder(bytes.NewReader(rawIn))
			var gotLines [][]byte
			for {
				rec, err := dec.Decode()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("LenientDecoder.Decode(%s): %v", name, err)
				}
				line, err := EncodeRecord(rec)
				if err != nil {
					t.Fatalf("EncodeRecord(%s): %v", name, err)
				}
				gotLines = append(gotLines, line)
			}

			var wantLines [][]byte
			for _, l := range bytes.Split(bytes.TrimSpace(rawExp), []byte("\n")) {
				l = bytes.TrimSpace(l)
				if len(l) > 0 {
					wantLines = append(wantLines, l)
				}
			}

			if len(gotLines) != len(wantLines) {
				t.Fatalf("case %s: got %d records, want %d", name, len(gotLines), len(wantLines))
			}
			for i := range wantLines {
				gotObj := mustUnmarshalGeneric(t, gotLines[i])
				wantObj := mustUnmarshalGeneric(t, wantLines[i])
				// Empty optional slices (like ancestor_trajectory_ids: []) are
				// omitted by omitempty on Go struct re-encode; normalize empty
				// arrays when comparing semantic equality with expected JSON.
				stripEmptyArrays(gotObj)
				stripEmptyArrays(wantObj)
				if !reflect.DeepEqual(gotObj, wantObj) {
					t.Fatalf("case %s record %d mismatch:\n got: %s\nwant: %s", name, i+1, gotLines[i], wantLines[i])
				}
			}
		})
	}
}

func TestDetectFormat(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantFmt DetectedFormat
		wantDoc string
		wantVer string
		wantErr bool
	}{
		{
			name:    "step1_v2_trajectories",
			input:   "{\"type\":\"meta\",\"meta\":{\"schema_version\":\"ATIF-v2.0\",\"document_type\":\"trajectories\"}}\n",
			wantFmt: FormatV2NDJSON,
			wantDoc: DocumentTypeTrajectories,
			wantVer: "ATIF-v2.0",
		},
		{
			name:    "step1_v2_events_with_leading_blank_lines",
			input:   "\n  \n{\"type\":\"meta\",\"meta\":{\"schema_version\":\"ATIF-v2.1\",\"document_type\":\"events\"}}\n",
			wantFmt: FormatV2NDJSON,
			wantDoc: DocumentTypeEvents,
			wantVer: "ATIF-v2.1",
		},
		{
			name:    "step2_v1_minified",
			input:   "{\"schema_version\":\"ATIF-v1.8\",\"session_id\":\"s1\",\"agent\":{\"name\":\"a\"},\"steps\":[]}\n",
			wantFmt: FormatV1JSON,
			wantVer: "ATIF-v1.8",
		},
		{
			name:    "step3_v2_headerless_events",
			input:   "{\"type\":\"event\",\"trajectory_id\":\"t1\",\"event\":{\"event_id\":\"e1\",\"timestamp\":\"2026-10-30T10:00:00Z\",\"step\":{\"source\":\"user\"}}}\n",
			wantFmt: FormatV2EventsHeaderless,
			wantDoc: DocumentTypeEvents,
		},
		{
			name:    "step4_v1_pretty_printed",
			input:   "{\n  \"schema_version\": \"ATIF-v1.8\",\n  \"session_id\": \"s1\"\n}\n",
			wantFmt: FormatV1JSON,
		},
		{
			name:    "empty_input_error",
			input:   "   \n\n  ",
			wantErr: true,
		},
		{
			name:    "non_object_error",
			input:   "[1,2,3]\n",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			det, err := DetectFormatBytes([]byte(tc.input))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", det)
				}
				return
			}
			if err != nil {
				t.Fatalf("DetectFormatBytes: %v", err)
			}
			if det.Format != tc.wantFmt || det.DocumentType != tc.wantDoc || det.SchemaVersion != tc.wantVer {
				t.Fatalf("got %+v, want {Format:%v DocumentType:%q SchemaVersion:%q}", det, tc.wantFmt, tc.wantDoc, tc.wantVer)
			}
		})
	}
}

func TestCodec_LargeLineAndLineLimit(t *testing.T) {
	// Verify >64 KiB single line succeeds (proves bufio.Reader, not bufio.Scanner).
	bigText := strings.Repeat("a", 128*1024)
	step := &Step{
		StepID:  1,
		Source:  "agent",
		Content: []ContentPart{TextPart(bigText)},
	}
	var buf bytes.Buffer
	enc := NewEncoder(&buf)
	if err := enc.EncodeMetaRecord(&DocumentMeta{
		SchemaVersion: SchemaVersionV20,
		DocumentType:  DocumentTypeTrajectories,
	}); err != nil {
		t.Fatalf("EncodeMetaRecord: %v", err)
	}
	if err := enc.EncodeTrajectoryRecord(nil, "traj-big", &Trajectory{
		Agent: AgentMetadata{Name: "test-agent"},
	}); err != nil {
		t.Fatalf("EncodeTrajectoryRecord: %v", err)
	}
	if err := enc.EncodeStepRecord(nil, "traj-big", step); err != nil {
		t.Fatalf("EncodeStepRecord: %v", err)
	}

	dec := NewDecoder(bytes.NewReader(buf.Bytes()))
	var recs []*AtifRecord
	for {
		r, err := dec.Decode()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Decode >64KiB line failed: %v", err)
		}
		recs = append(recs, r)
	}
	if len(recs) != 3 || recs[2].Step == nil || *recs[2].Step.Content[0].Text != bigText {
		t.Fatalf("unexpected decoded records for >64KiB line")
	}

	// Verify MaxLineBytes rejects oversized lines cleanly with ErrLineTooLong.
	decSmall := NewDecoder(bytes.NewReader(buf.Bytes()))
	decSmall.SetMaxLineBytes(1024)
	var gotErr error
	for {
		_, err := decSmall.Decode()
		if err != nil {
			gotErr = err
			break
		}
	}
	if !errors.Is(gotErr, ErrLineTooLong) {
		t.Fatalf("expected ErrLineTooLong, got %v", gotErr)
	}
}

func TestCodec_PreservesLargeInt64AndDeterminism(t *testing.T) {
	// Integer above 2^53 (9007199254740993) in opaque arguments map must stay exact.
	line := `{"type":"step","trajectory_id":"t1","step":{"step_id":1,"source":"agent","actions":[{"action_id":"a1","name":"tool","arguments":{"big_id":9007199254740993}}]}}`
	if err := ValidateRecordJSON([]byte(line)); err != nil {
		t.Fatalf("ValidateRecordJSON: %v", err)
	}
	rec, err := ParseRecord([]byte(line))
	if err != nil {
		t.Fatalf("ParseRecord: %v", err)
	}
	out1, err := EncodeRecord(rec)
	if err != nil {
		t.Fatalf("EncodeRecord 1: %v", err)
	}
	out2, err := EncodeRecord(rec)
	if err != nil {
		t.Fatalf("EncodeRecord 2: %v", err)
	}
	if !bytes.Equal(out1, out2) {
		t.Fatalf("EncodeRecord is not deterministic")
	}
	if !bytes.Contains(out1, []byte(`"big_id":9007199254740993`)) {
		t.Fatalf("int64 > 2^53 lost precision: %s", out1)
	}
}

func TestContentPart_EmptyDataObjectRoundTrip(t *testing.T) {
	t.Run("step_content_empty_data", func(t *testing.T) {
		raw := []byte(`{"type":"step","trajectory_id":"t1","step":{"step_id":1,"source":"agent","content":[{"type":"data","data":{}}]}}`)
		if err := ValidateRecordJSON(raw); err != nil {
			t.Fatalf("initial ValidateRecordJSON: %v", err)
		}
		rec, err := ParseRecord(raw)
		if err != nil {
			t.Fatalf("ParseRecord: %v", err)
		}
		encoded, err := EncodeRecord(rec)
		if err != nil {
			t.Fatalf("EncodeRecord: %v", err)
		}
		if !bytes.Contains(encoded, []byte(`"data":{}`)) {
			t.Fatalf("EncodeRecord dropped empty data object: %s", encoded)
		}
		if err := ValidateRecordJSON(encoded); err != nil {
			t.Fatalf("re-encoded ValidateRecordJSON failed: %v\nencoded: %s", err, encoded)
		}
	})

	t.Run("action_output_empty_data", func(t *testing.T) {
		raw := []byte(`{"type":"step","trajectory_id":"t1","step":{"step_id":1,"source":"agent","actions":[{"action_id":"a1","name":"tool","output":[{"type":"data","data":{}}]}]}}`)
		if err := ValidateRecordJSON(raw); err != nil {
			t.Fatalf("initial ValidateRecordJSON: %v", err)
		}
		rec, err := ParseRecord(raw)
		if err != nil {
			t.Fatalf("ParseRecord: %v", err)
		}
		encoded, err := EncodeRecord(rec)
		if err != nil {
			t.Fatalf("EncodeRecord: %v", err)
		}
		if !bytes.Contains(encoded, []byte(`"data":{}`)) {
			t.Fatalf("EncodeRecord dropped empty action.output data object: %s", encoded)
		}
		if err := ValidateRecordJSON(encoded); err != nil {
			t.Fatalf("re-encoded ValidateRecordJSON failed: %v\nencoded: %s", err, encoded)
		}
	})

	t.Run("constructors_empty_data", func(t *testing.T) {
		tid := "t1"
		rec := &AtifRecord{
			Type:         RecordTypeStep,
			TrajectoryID: &tid,
			Step: &Step{
				StepID:  1,
				Source:  "agent",
				Content: []ContentPart{DataPart(map[string]any{})},
				Actions: []Action{
					{
						ActionID: "a1",
						Name:     "tool",
						Output:   []OutputContentPart{OutputDataPart(map[string]any{})},
					},
				},
			},
		}
		encoded, err := EncodeRecord(rec)
		if err != nil {
			t.Fatalf("EncodeRecord: %v", err)
		}
		if err := ValidateRecordJSON(encoded); err != nil {
			t.Fatalf("ValidateRecordJSON failed for DataPart/OutputDataPart empty map: %v\nencoded: %s", err, encoded)
		}
		parsed, err := ParseRecord(encoded)
		if err != nil {
			t.Fatalf("ParseRecord: %v", err)
		}
		if parsed.Step == nil || len(parsed.Step.Content) != 1 || parsed.Step.Content[0].Data == nil {
			t.Fatalf("round-tripped step.content[0].Data is nil: %+v", parsed.Step)
		}
		if len(parsed.Step.Actions) != 1 || len(parsed.Step.Actions[0].Output) != 1 || parsed.Step.Actions[0].Output[0].Data == nil {
			t.Fatalf("round-tripped action.output[0].Data is nil: %+v", parsed.Step)
		}
	})

	t.Run("events_inferred_empty_data", func(t *testing.T) {
		// Events mode allows omitting type and inferring it from "data": {}.
		raw := []byte(`{"type":"event","trajectory_id":"t1","event":{"event_id":"e1","timestamp":"2026-10-30T10:00:00Z","step":{"source":"agent","content":[{"data":{}}]}}}`)
		if err := ValidateRecordJSON(raw); err != nil {
			t.Fatalf("initial ValidateRecordJSON: %v", err)
		}
		rec, err := ParseRecord(raw)
		if err != nil {
			t.Fatalf("ParseRecord: %v", err)
		}
		encoded, err := EncodeRecord(rec)
		if err != nil {
			t.Fatalf("EncodeRecord: %v", err)
		}
		if err := ValidateRecordJSON(encoded); err != nil {
			t.Fatalf("re-encoded event ValidateRecordJSON failed: %v\nencoded: %s", err, encoded)
		}
	})
}

func TestValidateEventsStream_BoundedMemoryOnManyActionsAndBranches(t *testing.T) {
	const (
		numActions  = 20000
		numBranches = 200
	)
	var b strings.Builder
	b.Grow(2 << 20)
	b.WriteString(`{"type":"meta","meta":{"schema_version":"ATIF-v2.0","document_type":"events"}}` + "\n")
	b.WriteString(`{"type":"event","trajectory_id":"t1","event":{"event_id":"ev-1","timestamp":"2026-10-30T10:00:00Z","step":{"source":"agent","actions":[`)
	for i := 0; i < numActions; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"action_id":"a`)
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`","name":"t"}`)
	}
	b.WriteString(`]}}}` + "\n")
	for i := 0; i < numBranches; i++ {
		b.WriteString(`{"type":"event","trajectory_id":"t1","event":{"event_id":"br-`)
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`","timestamp":"2026-10-30T10:00:01Z","branch":{"after_event_id":"ev-1","reason":"rewind"}}}` + "\n")
	}
	payload := b.String()

	// Warm schema compilation before measuring allocations.
	if _, _, err := compileSchemas(); err != nil {
		t.Fatalf("compileSchemas: %v", err)
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	if err := ValidateEventsStream(strings.NewReader(payload)); err != nil {
		t.Fatalf("ValidateEventsStream failed: %v", err)
	}

	runtime.ReadMemStats(&after)
	allocDelta := after.TotalAlloc - before.TotalAlloc
	const maxAllowedAlloc = 150 << 20 // 150 MiB ceiling (O(K*N) cloning exceeds 400 MiB)
	if allocDelta > maxAllowedAlloc {
		t.Fatalf("ValidateEventsStream allocated %d MiB (limit %d MiB) for %d actions + %d branches; expected bounded allocation",
			allocDelta>>20, maxAllowedAlloc>>20, numActions, numBranches)
	}
}

func TestValidateTrajectoriesStream_LinearChainAndCycles(t *testing.T) {
	t.Run("50k_linear_chain_bounded_time", func(t *testing.T) {
		const numTraj = 50000
		var b strings.Builder
		b.Grow(numTraj * 110)
		b.WriteString(`{"type":"meta","meta":{"schema_version":"ATIF-v2.0","document_type":"trajectories"}}` + "\n")
		b.WriteString(`{"type":"trajectory","trajectory_id":"t0","trajectory":{"agent":{"name":"a"}}}` + "\n")
		for i := 1; i < numTraj; i++ {
			b.WriteString(`{"type":"trajectory","trajectory_id":"t`)
			b.WriteString(strconv.Itoa(i))
			b.WriteString(`","trajectory":{"parent_trajectory_id":"t`)
			b.WriteString(strconv.Itoa(i - 1))
			b.WriteString(`","agent":{"name":"a"}}}` + "\n")
		}
		payload := b.String()

		if _, _, err := compileSchemas(); err != nil {
			t.Fatalf("compileSchemas: %v", err)
		}
		start := time.Now()
		if err := ValidateTrajectoriesStream(strings.NewReader(payload)); err != nil {
			t.Fatalf("ValidateTrajectoriesStream failed on 50k linear chain: %v", err)
		}
		elapsed := time.Since(start)
		if elapsed > 25*time.Second {
			t.Fatalf("ValidateTrajectoriesStream took %v on %d-trajectory chain (limit 25s)", elapsed, numTraj)
		}
	})

	cycleCases := []struct {
		name    string
		payload string
	}{
		{
			name: "self_parent",
			payload: strings.Join([]string{
				`{"type":"meta","meta":{"schema_version":"ATIF-v2.0","document_type":"trajectories"}}`,
				`{"type":"trajectory","trajectory_id":"a","trajectory":{"parent_trajectory_id":"a","agent":{"name":"x"}}}`,
			}, "\n") + "\n",
		},
		{
			name: "two_cycle",
			payload: strings.Join([]string{
				`{"type":"meta","meta":{"schema_version":"ATIF-v2.0","document_type":"trajectories"}}`,
				`{"type":"trajectory","trajectory_id":"a","trajectory":{"parent_trajectory_id":"b","agent":{"name":"x"}}}`,
				`{"type":"trajectory","trajectory_id":"b","trajectory":{"parent_trajectory_id":"a","agent":{"name":"x"}}}`,
			}, "\n") + "\n",
		},
		{
			name: "cycle_reachable_from_tail",
			payload: strings.Join([]string{
				`{"type":"meta","meta":{"schema_version":"ATIF-v2.0","document_type":"trajectories"}}`,
				`{"type":"trajectory","trajectory_id":"tail","trajectory":{"parent_trajectory_id":"a","agent":{"name":"x"}}}`,
				`{"type":"trajectory","trajectory_id":"a","trajectory":{"parent_trajectory_id":"b","agent":{"name":"x"}}}`,
				`{"type":"trajectory","trajectory_id":"b","trajectory":{"parent_trajectory_id":"a","agent":{"name":"x"}}}`,
			}, "\n") + "\n",
		},
	}
	for _, tc := range cycleCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateTrajectoriesStream(strings.NewReader(tc.payload)); err == nil {
				t.Fatalf("ValidateTrajectoriesStream unexpectedly accepted %s", tc.name)
			}
		})
	}
}

func TestValidateEventsStream_LongActionChain(t *testing.T) {
	const numActions = 80000
	var b strings.Builder
	b.Grow(numActions * 130)
	b.WriteString(`{"type":"meta","meta":{"schema_version":"ATIF-v2.0","document_type":"events"}}` + "\n")
	b.WriteString(`{"type":"event","trajectory_id":"t1","event":{"event_id":"ev-0","timestamp":"2026-10-30T10:00:00Z","step":{"source":"agent","actions":[{"action_id":"a0","name":"t"}]}}}` + "\n")
	for i := 1; i <= numActions; i++ {
		id := strconv.Itoa(i)
		b.WriteString(`{"type":"event","trajectory_id":"t1","event":{"event_id":"ev-`)
		b.WriteString(id)
		b.WriteString(`","timestamp":"2026-10-30T10:00:01Z","action":{"action_id":"a`)
		b.WriteString(id)
		b.WriteString(`","name":"t"}}}` + "\n")
	}
	// Verify content[].action_id lookup against both the earliest and latest action in the chain.
	b.WriteString(`{"type":"event","trajectory_id":"t1","event":{"event_id":"ev-ref","timestamp":"2026-10-30T10:00:02Z","step":{"source":"agent","content":[{"type":"action","action_id":"a0"},{"type":"action","action_id":"a80000"}]}}}` + "\n")
	payload := b.String()

	if _, _, err := compileSchemas(); err != nil {
		t.Fatalf("compileSchemas: %v", err)
	}
	start := time.Now()
	if err := ValidateEventsStream(strings.NewReader(payload)); err != nil {
		t.Fatalf("ValidateEventsStream failed on %d sequential action events: %v", numActions, err)
	}
	elapsed := time.Since(start)
	if elapsed > 25*time.Second {
		t.Fatalf("ValidateEventsStream took %v on %d sequential action events (limit 25s)", elapsed, numActions)
	}
}

func TestStrictVsLenientBoundary(t *testing.T) {
	// 1. Lone UTF-16 surrogates rejected by BOTH strict and lenient parsers.
	loneHigh := []byte(`{"type":"step","trajectory_id":"t1","step":{"step_id":1,"source":"user","content":[{"type":"text","text":"bad \uD800 surrogate"}]}}`)
	if err := ValidateRecordJSON(loneHigh); err == nil {
		t.Fatalf("strict ValidateRecordJSON accepted lone high surrogate")
	}
	if _, _, err := ParseRecordLenient(loneHigh); err == nil {
		t.Fatalf("ParseRecordLenient accepted lone high surrogate")
	}

	// Valid surrogate pair (U+1F600 = \uD83D\uDE00) is accepted.
	validPair := []byte(`{"type":"step","trajectory_id":"t1","step":{"step_id":1,"source":"user","content":[{"type":"text","text":"ok \uD83D\uDE00"}]}}`)
	if err := ValidateRecordJSON(validPair); err != nil {
		t.Fatalf("strict ValidateRecordJSON rejected valid surrogate pair: %v", err)
	}

	// 2. Stringified int64 rejected by strict, accepted & normalized by lenient.
	protojsonStep := []byte(`{"type":"step","trajectory_id":"t1","step":{"step_id":"1","source":"agent","metrics":{"input_tokens":"100","output_tokens":"20"}}}`)
	if err := ValidateRecordJSON(protojsonStep); err == nil {
		t.Fatalf("strict ValidateRecordJSON accepted stringified int64")
	}
	rec, skipped, err := ParseRecordLenient(protojsonStep)
	if err != nil || skipped || rec == nil || rec.Step == nil || rec.Step.StepID != 1 {
		t.Fatalf("ParseRecordLenient failed on protojson int64: rec=%+v skipped=%v err=%v", rec, skipped, err)
	}
	if rec.Step.Metrics == nil || *rec.Step.Metrics.InputTokens != 100 {
		t.Fatalf("ParseRecordLenient did not normalize input_tokens: %+v", rec.Step.Metrics)
	}

	// 3. Non-integer string in int64 field rejected by BOTH strict and lenient.
	badIntStr := []byte(`{"type":"step","trajectory_id":"t1","step":{"step_id":"not-a-number","source":"user"}}`)
	if _, _, err := ParseRecordLenient(badIntStr); err == nil {
		t.Fatalf("ParseRecordLenient accepted non-integer string in step_id")
	}

	// 4. Unknown record type rejected by strict, skipped by lenient.
	unknownRec := []byte(`{"type":"future_record","foo":"bar"}`)
	if err := ValidateRecordJSON(unknownRec); err == nil {
		t.Fatalf("strict ValidateRecordJSON accepted unknown record type")
	}
	rec, skipped, err = ParseRecordLenient(unknownRec)
	if err != nil || !skipped || rec != nil {
		t.Fatalf("ParseRecordLenient on unknown record type: got (%v, %v, %v), want (nil, true, nil)", rec, skipped, err)
	}

	// 5. Strict RFC 3339 timestamp check rejects naive timestamps without offset.
	naiveTS := []byte(`{"type":"step","trajectory_id":"t1","step":{"step_id":1,"source":"user","start_time":"2026-10-30T10:00:00"}}`)
	if err := ValidateRecordJSON(naiveTS); err == nil {
		t.Fatalf("strict ValidateRecordJSON accepted naive timestamp without timezone offset")
	}

	// 6. ValidateStepJSON validates standalone Step objects.
	validStep := []byte(`{"step_id":1,"source":"agent","start_time":"2026-10-30T10:00:00Z","content":[{"type":"text","text":"hello"}],"metrics":{"input_tokens":100,"cache_read_tokens":40,"cache_write_tokens":20,"output_tokens":50,"reasoning_tokens":10}}`)
	if err := ValidateStepJSON(validStep); err != nil {
		t.Fatalf("ValidateStepJSON rejected valid step: %v", err)
	}
	badReasoningStep := []byte(`{"step_id":1,"source":"agent","metrics":{"output_tokens":10,"reasoning_tokens":20}}`)
	if err := ValidateStepJSON(badReasoningStep); err == nil {
		t.Fatalf("ValidateStepJSON accepted output_tokens < reasoning_tokens")
	}
}

func mustReadCaseDirs(t *testing.T, baseDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		t.Fatalf("read dir %s: %v", baseDir, err)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	return dirs
}

func mustUnmarshalGeneric(t *testing.T, data []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("unmarshal %s: %v", string(data), err)
	}
	return m
}

func stripEmptyArrays(m map[string]any) {
	for k, v := range m {
		switch tv := v.(type) {
		case []any:
			if len(tv) == 0 {
				delete(m, k)
			} else {
				for _, elem := range tv {
					if em, ok := elem.(map[string]any); ok {
						stripEmptyArrays(em)
					}
				}
			}
		case map[string]any:
			stripEmptyArrays(tv)
		}
	}
}
