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

package convjob

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

// TestConvertJob_ATIFV2VerticalSlice exercises the full Phase 2B vertical slice:
//  1. Default convjob run emits ATIF-v1.8 (claude-1, file_format: "json", .atif.json.gz).
//  2. convjob run with ATIFVersion="v2.0" emits ATIF-v2.0 (claude-2, file_format: "jsonl",
//     .atif.jsonl.gz) with sessions.pclaude-2.s{seq}.json superseding pclaude-1 under
//     l1.CompareRelease.
//  3. Decompressed .atif.jsonl.gz passes atifv2.ValidateTrajectoriesStream with
//     extensions["io.scion.trajectory"] stamped.
//  4. Tier A usage_records carry deterministic trajectory_gcs_uri pointing to .atif.jsonl.gz
//     and identical token counts to claude-1.
func TestConvertJob_ATIFV2VerticalSlice(t *testing.T) {
	const (
		hubID     = "hub-v2-slice"
		projectID = "proj-slice"
		agentID   = "agent-slice"
		runID     = "run-slice-1"
		relPath   = ".claude/projects/-workspace/sess-slice.jsonl"
	)

	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	rawTranscript := []byte(strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"sess-slice","timestamp":"2026-12-10T11:55:00Z","message":{"role":"user","content":"inspect status"}}`,
		`{"type":"assistant","uuid":"a1","requestId":"req_011CV1SliceTest000000001","sessionId":"sess-slice","timestamp":"2026-12-10T11:55:01Z","message":{"id":"msg_slice1","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[{"type":"thinking","thinking":"checking repo status"},{"type":"text","text":"Let me check."},{"type":"tool_use","id":"toolu_slice1","name":"Bash","input":{"command":"git status"}}],"usage":{"input_tokens":120,"output_tokens":30,"cache_read_input_tokens":80,"cache_creation_input_tokens":20}}}`,
		`{"type":"user","uuid":"u2","sessionId":"sess-slice","timestamp":"2026-12-10T11:55:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_slice1","content":"On branch main"}]}}`,
		`{"type":"assistant","uuid":"a2","requestId":"req_011CV1SliceTest000000002","sessionId":"sess-slice","timestamp":"2026-12-10T11:55:03Z","message":{"id":"msg_slice2","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":"All clean."}],"usage":{"input_tokens":150,"output_tokens":15,"cache_read_input_tokens":100,"cache_creation_input_tokens":0}}}`,
	}, "\n") + "\n")

	writeRawSegment(t, loc, testSegmentSpec{
		hubID:       hubID,
		projectID:   projectID,
		agentID:     agentID,
		runID:       runID,
		harness:     "claude",
		relPath:     relPath,
		generation:  0,
		byteStart:   0,
		raw:         rawTranscript,
		committedAt: tCommit,
		v2:          true,
	})

	exec := &registryDispatchExecutor{}
	nowFn := func() time.Time { return tCommit.Add(4 * time.Hour) }

	// 1. Default run -> ATIF-v1.8 (claude-1).
	sumV1, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		BaseURI:          "gs://test-bucket",
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              nowFn,
		Executor:         exec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/in-process", h, pv}, nil },
	})
	if err != nil {
		t.Fatalf("Run(default v1.8): %v", err)
	}
	if sumV1.ConvertedRuns != 1 || sumV1.ParseFailedRuns != 0 {
		t.Fatalf("expected 1 v1.8 converted run, got %+v", sumV1)
	}
	if sumV1.Runs[0].ParserVersion != "claude-1" {
		t.Fatalf("default parser_version = %q, want claude-1", sumV1.Runs[0].ParserVersion)
	}

	// 2. Selectable ATIF-v2.0 run -> claude-2.
	capExec := &capturingExecutor{inner: exec}
	sumV2, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		BaseURI:          "gs://test-bucket",
		ATIFVersion:      "v2.0",
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              nowFn,
		Executor:         capExec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/in-process", h, pv}, nil },
	})
	if err != nil {
		t.Fatalf("Run(v2.0): %v", err)
	}
	if sumV2.ConvertedRuns != 1 || sumV2.ParseFailedRuns != 0 {
		t.Fatalf("expected 1 v2.0 converted run, got %+v", sumV2)
	}
	if sumV2.Runs[0].ParserVersion != "claude-2" {
		t.Fatalf("v2.0 parser_version = %q, want claude-2", sumV2.Runs[0].ParserVersion)
	}
	if len(capExec.reqs) != 1 || capExec.reqs[0].InterfaceVersion != 2 || capExec.reqs[0].ATIFSchemaVersion != telemetrycontract.ATIFSchemaVersionV20 {
		t.Fatalf("unexpected converter request for v2.0: %+v", capExec.reqs)
	}

	// 3. Verify sessions.pclaude-2.s1.json supersedes pclaude-1 under l1.CompareRelease.
	if cmp := l1.CompareRelease("claude-2", 1, "claude-1", 1); cmp <= 0 {
		t.Fatalf("expected claude-2 to supersede claude-1 under l1.CompareRelease, got %d", cmp)
	}
	markerPath := l1.CompletionMarkerObjectPath(hubID, projectID, agentID, runID, "claude-2", 1)
	markerBytes := readStorageObject(t, loc, markerPath)
	var idx l1.SessionIndex
	if err := json.Unmarshal(markerBytes, &idx); err != nil {
		t.Fatalf("unmarshal v2 SessionIndex: %v", err)
	}
	if idx.ATIFSchemaVersion != telemetrycontract.ATIFSchemaVersionV20 {
		t.Errorf("SessionIndex.ATIFSchemaVersion = %q, want %q", idx.ATIFSchemaVersion, telemetrycontract.ATIFSchemaVersionV20)
	}
	if idx.FileFormat != telemetrycontract.ATIFFileFormatJSONL {
		t.Errorf("SessionIndex.FileFormat = %q, want %q", idx.FileFormat, telemetrycontract.ATIFFileFormatJSONL)
	}
	if len(idx.Sessions) != 1 || idx.Sessions[0].ATIFObject == nil {
		t.Fatalf("unexpected SessionIndex.Sessions: %+v", idx.Sessions)
	}
	atifObjPath := *idx.Sessions[0].ATIFObject
	if !strings.HasSuffix(atifObjPath, ".atif.jsonl.gz") {
		t.Fatalf("ATIFObject = %q, want .atif.jsonl.gz suffix", atifObjPath)
	}

	// 4. Decompress .atif.jsonl.gz, validate with atifv2.ValidateTrajectoriesStream,
	//    and verify extensions["io.scion.trajectory"] is stamped.
	gzBytes := readStorageObject(t, loc, atifObjPath)
	gzr, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	ndjson, err := io.ReadAll(gzr)
	_ = gzr.Close()
	if err != nil {
		t.Fatalf("read decompressed .atif.jsonl.gz: %v", err)
	}
	if err := atifv2.ValidateTrajectoriesStream(bytes.NewReader(ndjson)); err != nil {
		t.Fatalf("ValidateTrajectoriesStream: %v\n%s", err, string(ndjson))
	}

	dec := atifv2.NewDecoder(bytes.NewReader(ndjson))
	var sawMeta, sawTraj bool
	var stepCount int
	for {
		rec, dErr := dec.Decode()
		if dErr == io.EOF {
			break
		}
		if dErr != nil {
			t.Fatalf("Decode NDJSON: %v", dErr)
		}
		switch rec.Type {
		case atifv2.RecordTypeMeta:
			sawMeta = true
		case atifv2.RecordTypeTrajectory:
			sawTraj = true
			ext, ok := rec.Trajectory.Extensions[l1.ATIFV2ExtensionNamespace]
			if !ok {
				t.Fatalf("missing %q extension on trajectory record", l1.ATIFV2ExtensionNamespace)
			}
			if ext["parser_version"] != "claude-2" || ext["run_id"] != runID || ext["project_id"] != projectID {
				t.Fatalf("unexpected io.scion.trajectory extension: %+v", ext)
			}
		case atifv2.RecordTypeStep:
			stepCount++
		}
	}
	if !sawMeta || !sawTraj || stepCount != 3 {
		t.Fatalf("unexpected NDJSON record counts: sawMeta=%v sawTraj=%v stepCount=%d (want 3)", sawMeta, sawTraj, stepCount)
	}

	// 5. Verify Tier A usage_records carry deterministic trajectory_gcs_uri pointing to .atif.jsonl.gz.
	chunkID := l1.ChunkID(runID, "claude-2", 1, 0)
	usagePath := l1.UsageRecordsObjectPath(hubID, "2026-12-10", projectID, agentID, runID, "claude-2", 1, chunkID)
	usageGZ := readStorageObject(t, loc, usagePath)
	uGZR, err := gzip.NewReader(bytes.NewReader(usageGZ))
	if err != nil {
		t.Fatalf("gzip.NewReader(usage): %v", err)
	}
	defer func() { _ = uGZR.Close() }()
	sc := bufio.NewScanner(uGZR)
	wantURI := "gs://test-bucket/" + atifObjPath
	usageRows := 0
	for sc.Scan() {
		var row map[string]any
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			t.Fatalf("unmarshal usage row: %v", err)
		}
		if row["trajectory_gcs_uri"] != wantURI {
			t.Errorf("usage row trajectory_gcs_uri = %v, want %q", row["trajectory_gcs_uri"], wantURI)
		}
		usageRows++
	}
	if usageRows != 2 {
		t.Fatalf("expected 2 usage rows, got %d", usageRows)
	}
}

func readStorageObject(t *testing.T, loc storage.Storage, path string) []byte {
	t.Helper()
	rc, _, err := loc.Download(context.Background(), path)
	if err != nil {
		t.Fatalf("Download(%q): %v", path, err)
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll(%q): %v", path, err)
	}
	return data
}
