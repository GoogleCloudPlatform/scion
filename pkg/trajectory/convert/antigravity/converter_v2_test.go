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
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/antigravity"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

func loadAntigravityV2Files(t *testing.T, dbBytes, transcriptBytes []byte) []convert.File {
	t.Helper()
	const convID = "conv-joined-001"
	return []convert.File{
		{
			NativeRelativePath: ".gemini/antigravity-cli/conversations/" + convID + ".db",
			Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
			SnapshotMethod:     antigravity.SnapshotMethodVacuumInto,
			Generation:         0,
			Size:               int64(len(dbBytes)),
			Reader:             bytes.NewReader(dbBytes),
		},
		{
			NativeRelativePath: ".gemini/antigravity-cli/brain/" + convID + "/.system_generated/logs/transcript_full.jsonl",
			Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
			Generation:         0,
			Size:               int64(len(transcriptBytes)),
			Reader:             bytes.NewReader(transcriptBytes),
		},
	}
}

func TestAntigravityV2_RegistryRegistration(t *testing.T) {
	c1, ok := convert.Lookup("antigravity", "")
	if !ok || c1.ParserVersion() != "antigravity-1" || c1.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV18 {
		t.Fatalf("Lookup(antigravity, \"\") = (%v, %v), want antigravity-1/ATIF-v1.8", c1, ok)
	}
	c2, ok := convert.Lookup("antigravity", "antigravity-2")
	if !ok || c2.ParserVersion() != "antigravity-2" || c2.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV20 {
		t.Fatalf("Lookup(antigravity, antigravity-2) = (%v, %v), want antigravity-2/ATIF-v2.0", c2, ok)
	}
	c2ByVer, ok := convert.LookupForATIFVersion("antigravity", telemetrycontract.ATIFSchemaVersionV20)
	if !ok || c2ByVer.ParserVersion() != "antigravity-2" {
		t.Fatalf("LookupForATIFVersion(antigravity, ATIF-v2.0) = (%v, %v), want antigravity-2", c2ByVer, ok)
	}
}

func TestAntigravityV2_TierAUsageParityWithV1(t *testing.T) {
	ctx := context.Background()
	transcriptBytes, err := os.ReadFile(filepath.Join("testdata", "transcript_session.jsonl"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	dbBytes := standardJoinedDB(t)

	var v1UsageLines [][]byte
	c1 := antigravity.New()
	if err := c1.Convert(ctx, convert.Input{
		Files:          loadAntigravityV2Files(t, dbBytes, transcriptBytes),
		HarnessVersion: "1.5.18",
		RunID:          "run-agy-parity",
		AgentID:        "agent-agy-parity",
		WorkDir:        t.TempDir(),
	}, func(rec convert.Record) error {
		if rec.Type != convert.RecordTypeUsage {
			return nil
		}
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		v1UsageLines = append(v1UsageLines, b)
		return nil
	}); err != nil {
		t.Fatalf("antigravity-1 Convert: %v", err)
	}

	var v2UsageLines [][]byte
	c2 := antigravity.NewV2()
	if err := c2.Convert(ctx, convert.Input{
		Files:          loadAntigravityV2Files(t, dbBytes, transcriptBytes),
		HarnessVersion: "1.5.18",
		RunID:          "run-agy-parity",
		AgentID:        "agent-agy-parity",
		WorkDir:        t.TempDir(),
	}, func(rec convert.Record) error {
		if rec.Type != convert.RecordTypeUsage {
			return nil
		}
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		v2UsageLines = append(v2UsageLines, b)
		return nil
	}); err != nil {
		t.Fatalf("antigravity-2 Convert: %v", err)
	}

	if len(v1UsageLines) == 0 {
		t.Fatal("expected non-empty usage_record lines from antigravity-1")
	}
	if len(v1UsageLines) != len(v2UsageLines) {
		t.Fatalf("usage_record count mismatch: antigravity-1=%d, antigravity-2=%d", len(v1UsageLines), len(v2UsageLines))
	}
	for i := range v1UsageLines {
		if !bytes.Equal(v1UsageLines[i], v2UsageLines[i]) {
			t.Fatalf("usage_record[%d] differs between antigravity-1 and antigravity-2:\n  v1: %s\n  v2: %s",
				i, string(v1UsageLines[i]), string(v2UsageLines[i]))
		}
	}
}

func TestAntigravityV2_NativeFidelityDeterminismAndSchemaValidation(t *testing.T) {
	ctx := context.Background()
	transcriptBytes, err := os.ReadFile(filepath.Join("testdata", "transcript_session.jsonl"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	dbBytes := standardJoinedDB(t)
	c2 := antigravity.NewV2()

	runOnce := func() ([][]byte, []convert.Record) {
		var lines [][]byte
		var recs []convert.Record
		if err := c2.Convert(ctx, convert.Input{
			Files:          loadAntigravityV2Files(t, dbBytes, transcriptBytes),
			HarnessVersion: "1.5.18",
			RunID:          "run-agy-v2",
			AgentID:        "agent-agy-v2",
			WorkDir:        t.TempDir(),
		}, func(rec convert.Record) error {
			b, err := convert.MarshalRecord(rec)
			if err != nil {
				return err
			}
			lines = append(lines, b)
			recs = append(recs, rec)
			return nil
		}); err != nil {
			t.Fatalf("antigravity-2 Convert: %v", err)
		}
		return lines, recs
	}

	linesA, recsA := runOnce()
	linesB, _ := runOnce()

	// Determinism: byte-identical JSONL output across repeated runs.
	if len(linesA) != len(linesB) {
		t.Fatalf("line count mismatch across runs: %d vs %d", len(linesA), len(linesB))
	}
	for i := range linesA {
		if !bytes.Equal(linesA[i], linesB[i]) {
			t.Fatalf("non-deterministic output at line %d:\n  A: %s\n  B: %s", i, string(linesA[i]), string(linesB[i]))
		}
	}

	// Verify native v2 step fields: content[], actions[], metrics, model, timestamps.
	var (
		steps              []*atifv2.Step
		sawReasoning       bool
		sawColocatedAction bool
		sawStep1Metrics    bool
		sawStep4Metrics    bool
	)
	for _, rec := range recsA {
		if rec.Type != convert.RecordTypeATIFV2Step || rec.ATIFV2Step == nil {
			continue
		}
		if rec.TrajectoryID != rec.SessionID {
			t.Fatalf("expected trajectory_id == session_id, got %q vs %q", rec.TrajectoryID, rec.SessionID)
		}
		s := rec.ATIFV2Step
		steps = append(steps, s)
		for _, p := range s.Content {
			if p.Type == "reasoning" && p.Reasoning != nil && p.Reasoning.Text != nil {
				if strings.Contains(*p.Reasoning.Text, "Checking go.mod first...") {
					t.Fatalf("RUNNING snapshot leaked into ATIF v2 step: %+v", s)
				}
				if *p.Reasoning.Text != "" {
					sawReasoning = true
				}
			}
		}
		for _, a := range s.Actions {
			if a.Name == "read_file" && a.Executor != nil && *a.Executor == "environment" &&
				len(a.Output) == 1 && a.Output[0].Text != nil && strings.Contains(*a.Output[0].Text, "go 1.26.11") &&
				a.EndTime != nil && s.EndTime != nil {
				sawColocatedAction = true
			}
		}
		if s.Metrics != nil && s.Metrics.InputTokens != nil {
			// Step 1: input=17943, output=283, reasoning=121
			if *s.Metrics.InputTokens == 17943 &&
				s.Metrics.OutputTokens != nil && *s.Metrics.OutputTokens == 283 &&
				s.Metrics.ReasoningTokens != nil && *s.Metrics.ReasoningTokens == 121 &&
				s.Model != nil && s.Model.Name != nil && *s.Model.Name == "gemini-4-neon" {
				sawStep1Metrics = true
			}
			// Step 4: input=2091 + cacheRead=17772 = 19863 (inclusive), output=295, reasoning=120
			if *s.Metrics.InputTokens == 19863 &&
				s.Metrics.CacheReadTokens != nil && *s.Metrics.CacheReadTokens == 17772 &&
				s.Metrics.OutputTokens != nil && *s.Metrics.OutputTokens == 295 &&
				s.Metrics.ReasoningTokens != nil && *s.Metrics.ReasoningTokens == 120 {
				sawStep4Metrics = true
			}
		}
	}
	if len(steps) != 3 {
		t.Fatalf("expected 3 steps (user, planner+action, final planner), got %d", len(steps))
	}
	if !sawReasoning {
		t.Error("expected at least one v2 step with reasoning content part")
	}
	if !sawColocatedAction {
		t.Error("expected v2 step with colocated read_file Action + Output + EndTime")
	}
	if !sawStep1Metrics {
		t.Error("expected step 1 joined DB metrics (input=17943, output=283, reasoning=121, model=gemini-4-neon)")
	}
	if !sawStep4Metrics {
		t.Error("expected step 4 joined DB metrics (inclusive input=19863, cache_read=17772, output=295, reasoning=120)")
	}

	// Verify through convjob's real stream verifier and ATIF-v2.0 NDJSON builder.
	res, err := stream.VerifyConverterStream(linesA, stream.VerifyOptions{
		Harness:           "antigravity",
		ParserVersion:     antigravity.ParserVersionV2,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
	})
	if err != nil {
		t.Fatalf("VerifyConverterStream(v2): %v", err)
	}
	if res.DroppedLines != 0 || res.DroppedSteps != 0 || len(res.ATIFErrors) != 0 || len(res.MissingMetaSessions) != 0 {
		t.Fatalf("unexpected stream verification issues: %+v", res)
	}
	if res.ATIFTrajectories != 1 {
		t.Fatalf("expected 1 assembled ATIF-v2.0 trajectory, got %d", res.ATIFTrajectories)
	}

	workDir := t.TempDir()
	parser, err := stream.NewParser("antigravity", workDir, filepath.Join(workDir, "usage.jsonl"), 0, 0, 0)
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}
	defer func() { _ = parser.Close() }()
	parser.SetATIFSchemaVersion(telemetrycontract.ATIFSchemaVersionV20)
	for _, line := range linesA {
		if err := parser.ProcessLine(line); err != nil {
			t.Fatalf("ProcessLine: %v", err)
		}
	}
	_ = parser.ProcessLine([]byte(`{"type":"parsed_offsets","offsets":{}}`))
	_ = parser.ProcessLine([]byte(`{"type":"state","state":{}}`))
	parsed, err := parser.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	ordered := stream.OrderSessions(parsed.Sessions, "antigravity", "1.5.18")
	attr := l1.RunAttribution{
		HubID:         "hub-test",
		OriginHubID:   "hub-test",
		ProjectID:     "proj-test",
		AgentID:       "agent-agy-v2",
		RunID:         "run-agy-v2",
		Harness:       "antigravity",
		HarnessConfig: "antigravity",
		Template:      "default",
	}
	for _, sa := range ordered {
		if !sa.ShouldEmitATIF() {
			continue
		}
		var gzBuf1, gzBuf2 bytes.Buffer
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, antigravity.ParserVersionV2, &gzBuf1); err != nil {
			t.Fatalf("BuildAndValidateATIFV2ToHandle(1) for %s: %v", sa.Meta.SessionID, err)
		}
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, antigravity.ParserVersionV2, &gzBuf2); err != nil {
			t.Fatalf("BuildAndValidateATIFV2ToHandle(2) for %s: %v", sa.Meta.SessionID, err)
		}
		if !bytes.Equal(gzBuf1.Bytes(), gzBuf2.Bytes()) {
			t.Fatalf("non-deterministic gzip output for session %s", sa.Meta.SessionID)
		}
		gzr, err := gzip.NewReader(bytes.NewReader(gzBuf1.Bytes()))
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		ndjson, err := io.ReadAll(gzr)
		_ = gzr.Close()
		if err != nil {
			t.Fatalf("decompress .atif.jsonl.gz: %v", err)
		}
		if err := atifv2.ValidateTrajectoriesStream(bytes.NewReader(ndjson)); err != nil {
			t.Fatalf("ValidateTrajectoriesStream failed for %s: %v\nndjson:\n%s", sa.Meta.SessionID, err, string(ndjson))
		}
	}
}

func TestAntigravityV2_ErroredObservationAndMultibyteTruncation(t *testing.T) {
	longUTF8Err := strings.Repeat("🔥失敗", 300) // > 512 bytes, multi-byte runes
	transcript := strings.Join([]string{
		`{"step_index":0,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-11-26T13:33:25Z","model":"gemini-4-neon","tool_calls":[{"name":"run_command","args":{"CommandLine":"false"}}]}`,
		`{"step_index":1,"type":"GENERIC","source":"MODEL","status":"DONE","created_at":"2026-11-26T13:33:26Z","content":"command failed","error":"` + longUTF8Err + `","exit_code":1}`,
	}, "\n") + "\n"

	var steps []*atifv2.Step
	if err := antigravity.NewV2().Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: ".gemini/antigravity-cli/brain/conv-err-001/.system_generated/logs/transcript_full.jsonl",
			Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
			Reader:             strings.NewReader(transcript),
		}},
		HarnessVersion: "1.5.18",
		WorkDir:        t.TempDir(),
	}, func(rec convert.Record) error {
		if rec.Type == convert.RecordTypeATIFV2Step && rec.ATIFV2Step != nil {
			steps = append(steps, rec.ATIFV2Step)
		}
		return nil
	}); err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if len(steps) != 1 || len(steps[0].Actions) != 1 {
		t.Fatalf("expected 1 step with 1 action, got %+v", steps)
	}
	act := steps[0].Actions[0]
	if act.Errored == nil || !*act.Errored {
		t.Fatalf("expected action.Errored == true, got %+v", act.Errored)
	}
	if act.Error == nil || act.Error.Message == nil || *act.Error.Message == "" {
		t.Fatalf("expected non-empty action.Error.Message, got %+v", act.Error)
	}
	if !utf8.ValidString(*act.Error.Message) {
		t.Fatalf("action.Error.Message is not valid UTF-8 after truncation")
	}
}
