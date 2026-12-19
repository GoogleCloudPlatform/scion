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
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/geminicli"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

func loadGeminiV2FixtureFiles(t *testing.T) []convert.File {
	t.Helper()
	type spec struct {
		disk string
		rel  string
	}
	specs := []spec{
		{
			disk: "testdata/session_basic.jsonl",
			rel:  ".gemini/tmp/projhash0001/chats/session-2026-11-29T18-18-11111111.jsonl",
		},
		{
			disk: "testdata/session_rewind.jsonl",
			rel:  ".gemini/tmp/projhash0001/chats/session-2026-11-29T19-00-22222222.jsonl",
		},
		{
			disk: "testdata/session_subagent.jsonl",
			rel:  ".gemini/tmp/projhash0001/chats/session-2026-11-29T18-19-aaaaaaaa.jsonl",
		},
	}

	files := make([]convert.File, 0, len(specs))
	for _, s := range specs {
		data, err := os.ReadFile(s.disk)
		if err != nil {
			t.Fatalf("read fixture %s: %v", s.disk, err)
		}
		files = append(files, convert.File{
			NativeRelativePath: s.rel,
			Reader:             bytes.NewReader(data),
		})
	}
	return files
}

func TestGeminiCLIV2_RegistryRegistration(t *testing.T) {
	c1, ok := convert.Lookup("gemini-cli", "")
	if !ok || c1.ParserVersion() != "gemini-cli-1" || c1.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV18 {
		t.Fatalf("Lookup(gemini-cli, \"\") = (%v, %v), want gemini-cli-1/ATIF-v1.8", c1, ok)
	}
	c2, ok := convert.Lookup("gemini-cli", "gemini-cli-2")
	if !ok || c2.ParserVersion() != "gemini-cli-2" || c2.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV20 {
		t.Fatalf("Lookup(gemini-cli, gemini-cli-2) = (%v, %v), want gemini-cli-2/ATIF-v2.0", c2, ok)
	}
	c2ByVer, ok := convert.LookupForATIFVersion("gemini-cli", telemetrycontract.ATIFSchemaVersionV20)
	if !ok || c2ByVer.ParserVersion() != "gemini-cli-2" {
		t.Fatalf("LookupForATIFVersion(gemini-cli, ATIF-v2.0) = (%v, %v), want gemini-cli-2", c2ByVer, ok)
	}
}

func TestGeminiCLIV2_TierAUsageParityWithV1(t *testing.T) {
	ctx := context.Background()

	var v1UsageLines [][]byte
	c1 := geminicli.New()
	if err := c1.Convert(ctx, convert.Input{
		Files:          loadGeminiV2FixtureFiles(t),
		HarnessVersion: "0.71.1",
		RunID:          "run-parity",
		AgentID:        "agent-parity",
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
		t.Fatalf("gemini-cli-1 Convert: %v", err)
	}

	var v2UsageLines [][]byte
	c2 := geminicli.NewV2()
	if err := c2.Convert(ctx, convert.Input{
		Files:          loadGeminiV2FixtureFiles(t),
		HarnessVersion: "0.71.1",
		RunID:          "run-parity",
		AgentID:        "agent-parity",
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
		t.Fatalf("gemini-cli-2 Convert: %v", err)
	}

	if len(v1UsageLines) == 0 {
		t.Fatal("expected non-empty usage_record lines from gemini-cli-1")
	}
	if len(v1UsageLines) != len(v2UsageLines) {
		t.Fatalf("usage_record count mismatch: gemini-cli-1=%d, gemini-cli-2=%d", len(v1UsageLines), len(v2UsageLines))
	}
	for i := range v1UsageLines {
		if !bytes.Equal(v1UsageLines[i], v2UsageLines[i]) {
			t.Fatalf("usage_record[%d] differs between gemini-cli-1 and gemini-cli-2:\n  v1: %s\n  v2: %s",
				i, string(v1UsageLines[i]), string(v2UsageLines[i]))
		}
	}
}

func TestGeminiCLIV2_NativeFidelityDeterminismAndSchemaValidation(t *testing.T) {
	ctx := context.Background()
	c2 := geminicli.NewV2()

	runOnce := func() ([][]byte, []convert.Record) {
		var lines [][]byte
		var recs []convert.Record
		if err := c2.Convert(ctx, convert.Input{
			Files:          loadGeminiV2FixtureFiles(t),
			HarnessVersion: "0.71.1",
			RunID:          "run-v2",
			AgentID:        "agent-v2",
		}, func(rec convert.Record) error {
			b, err := convert.MarshalRecord(rec)
			if err != nil {
				return err
			}
			lines = append(lines, b)
			recs = append(recs, rec)
			return nil
		}); err != nil {
			t.Fatalf("gemini-cli-2 Convert: %v", err)
		}
		return lines, recs
	}

	linesA, recsA := runOnce()
	linesB, _ := runOnce()

	if len(linesA) != len(linesB) {
		t.Fatalf("line count mismatch across runs: %d vs %d", len(linesA), len(linesB))
	}
	for i := range linesA {
		if !bytes.Equal(linesA[i], linesB[i]) {
			t.Fatalf("non-deterministic output at line %d:\n  A: %s\n  B: %s", i, string(linesA[i]), string(linesB[i]))
		}
	}

	var sawReasoning, sawPairedAction, sawCacheRead, sawReasoningTokens, sawModel, sawCorrected bool
	for _, rec := range recsA {
		if rec.Type != convert.RecordTypeATIFV2Step || rec.ATIFV2Step == nil {
			continue
		}
		s := rec.ATIFV2Step
		if s.Model != nil && s.Model.Name != nil && *s.Model.Name != "" {
			sawModel = true
		}
		for _, p := range s.Content {
			if p.Type == "reasoning" && p.Reasoning != nil && p.Reasoning.Text != nil && *p.Reasoning.Text != "" {
				sawReasoning = true
			}
			if p.Type == "text" && p.Text != nil {
				if strings.Contains(*p.Text, "Draft response to be rewound") {
					t.Error("rewound draft message must not appear in ATIF-v2.0 steps")
				}
				if strings.Contains(*p.Text, "Final corrected answer") {
					sawCorrected = true
				}
			}
		}
		for _, a := range s.Actions {
			if a.ActionID != "" && a.Name != "" && a.Executor != nil && len(a.Output) > 0 {
				sawPairedAction = true
			}
		}
		if s.Metrics != nil {
			if s.Metrics.CacheReadTokens != nil && *s.Metrics.CacheReadTokens > 0 {
				sawCacheRead = true
			}
			if s.Metrics.ReasoningTokens != nil && *s.Metrics.ReasoningTokens > 0 {
				sawReasoningTokens = true
			}
		}
	}
	if !sawModel {
		t.Error("expected at least one v2 step with Step.model")
	}
	if !sawReasoning {
		t.Error("expected at least one v2 step with reasoning content part")
	}
	if !sawPairedAction {
		t.Error("expected at least one v2 step with colocated paired Action + output")
	}
	if !sawCacheRead {
		t.Error("expected at least one v2 step with first-class cache_read_tokens in Step.metrics")
	}
	if !sawReasoningTokens {
		t.Error("expected at least one v2 step with first-class reasoning_tokens in Step.metrics")
	}
	if !sawCorrected {
		t.Error("expected post-rewind corrected answer step")
	}

	verifyGeminiV2StreamAndNDJSON(t, linesA)
}

func TestGeminiCLIV2_ResumedJSONLDeltaOffset(t *testing.T) {
	// Simulate a mid-file resumed JSONL slice (baseOffset > 0) with no session
	// header line at byte 0.
	delta := strings.Join([]string{
		`{"id":"u-resumed-1","timestamp":"2026-11-29T20:00:01.000Z","type":"user","content":[{"text":"Continue resumed session"}]}`,
		`{"id":"g-resumed-1","timestamp":"2026-11-29T20:00:02.000Z","type":"gemini","content":"Resumed cleanly.","thoughts":[{"subject":"Resume","description":"Continuing from offset.","timestamp":"2026-11-29T20:00:01.900Z"}],"tokens":{"input":900,"output":40,"cached":300,"thoughts":10,"tool":20,"total":970},"model":"gemini-2.5-pro"}`,
	}, "\n") + "\n"

	spoolPath := filepath.Join(t.TempDir(), "resumed.jsonl")
	if err := os.WriteFile(spoolPath, []byte(delta), 0o600); err != nil {
		t.Fatalf("write spool: %v", err)
	}

	const baseOffset int64 = 2048
	const relPath = ".gemini/tmp/projhash0001/chats/session-2026-11-29T20-00-resumed1.jsonl"
	file, tracker, f, err := convert.OpenSpooledFile(convert.SpooledFileSpec{
		NativeRelativePath: relPath,
		Path:               spoolPath,
		FileOffsetBase:     baseOffset,
		EndOffset:          baseOffset + int64(len(delta)),
	})
	if err != nil {
		t.Fatalf("OpenSpooledFile: %v", err)
	}
	defer func() { _ = f.Close() }()

	var lines [][]byte
	var usageCount, stepCount int
	var gotSID string
	c2 := geminicli.NewV2()
	if err := c2.Convert(context.Background(), convert.Input{
		Files:          []convert.File{file},
		HarnessVersion: "0.71.1",
		RunID:          "run-resumed",
		AgentID:        "agent-resumed",
	}, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		lines = append(lines, b)
		switch rec.Type {
		case convert.RecordTypeUsage:
			usageCount++
		case convert.RecordTypeATIFV2Step:
			stepCount++
			gotSID = rec.SessionID
		}
		return nil
	}); err != nil {
		t.Fatalf("gemini-cli-2 Convert on resumed slice: %v", err)
	}

	wantParsed := baseOffset + int64(len(delta))
	if got := tracker.ParsedOffset(); got != wantParsed {
		t.Fatalf("ParsedOffset = %d, want %d (baseOffset=%d + len=%d)", got, wantParsed, baseOffset, len(delta))
	}
	if gotSID != "session-2026-11-29T20-00-resumed1" {
		t.Fatalf("derived session_id = %q, want fallback filename stem", gotSID)
	}
	if usageCount != 1 || stepCount != 2 {
		t.Fatalf("got usageCount=%d stepCount=%d, want 1 and 2", usageCount, stepCount)
	}

	verifyGeminiV2StreamAndNDJSON(t, lines)
}

func TestGeminiCLIV2_CompactionAndErroredAction(t *testing.T) {
	transcript := strings.Join([]string{
		`{"sessionId":"33333333-4444-5555-8666-777777777777","projectHash":"projhash0001","startTime":"2026-11-29T21:00:00.000Z","lastUpdated":"2026-11-29T21:00:00.000Z","kind":"main"}`,
		`{"id":"u-err","timestamp":"2026-11-29T21:00:01.000Z","type":"user","content":[{"text":"Run failing tool"}]}`,
		`{"id":"g-err","timestamp":"2026-11-29T21:00:02.000Z","type":"gemini","content":"Running command.","toolCalls":[{"id":"run_shell_command__err_1","name":"run_shell_command","args":{"command":"false"},"status":"error","result":[{"functionResponse":{"id":"run_shell_command__err_1","name":"run_shell_command","response":{"error":"exit status 1"}}}],"timestamp":"2026-11-29T21:00:02.500Z"}],"tokens":{"input":400,"output":25,"cached":100,"thoughts":5,"tool":10,"total":440},"model":"gemini-2.5-pro"}`,
		`{"id":"c-1","timestamp":"2026-11-29T21:00:03.000Z","type":"compaction","content":"Compressed earlier chat turns."}`,
	}, "\n") + "\n"

	var lines [][]byte
	var steps []*atifv2.Step
	c2 := geminicli.NewV2()
	if err := c2.Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: ".gemini/tmp/projhash0001/chats/session-2026-11-29T21-00-33333333.jsonl",
			Reader:             strings.NewReader(transcript),
		}},
		HarnessVersion: "0.71.1",
		RunID:          "run-comp",
		AgentID:        "agent-comp",
	}, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		lines = append(lines, b)
		if rec.Type == convert.RecordTypeATIFV2Step && rec.ATIFV2Step != nil {
			steps = append(steps, rec.ATIFV2Step)
		}
		return nil
	}); err != nil {
		t.Fatalf("Convert: %v", err)
	}

	if len(steps) != 3 {
		t.Fatalf("expected 3 steps (user, agent+errored action, compaction), got %d", len(steps))
	}
	agentStep := steps[1]
	if len(agentStep.Actions) != 1 || agentStep.Actions[0].Errored == nil || !*agentStep.Actions[0].Errored {
		t.Fatalf("expected errored action on agent step, got %+v", agentStep.Actions)
	}
	if agentStep.Actions[0].Error == nil || agentStep.Actions[0].Error.Message == nil || !strings.Contains(*agentStep.Actions[0].Error.Message, "exit status 1") {
		t.Fatalf("expected error message on errored action, got %+v", agentStep.Actions[0].Error)
	}
	// Inclusive input_tokens = (400 - 100 + 10) + 100 = 410; output_tokens = 25 + 5 = 30.
	if agentStep.Metrics == nil || agentStep.Metrics.InputTokens == nil || *agentStep.Metrics.InputTokens != 410 {
		t.Fatalf("expected inclusive input_tokens=410, got %+v", agentStep.Metrics)
	}
	if agentStep.Metrics.OutputTokens == nil || *agentStep.Metrics.OutputTokens != 30 {
		t.Fatalf("expected inclusive output_tokens=30, got %+v", agentStep.Metrics)
	}
	if agentStep.Metrics.ReasoningTokens == nil || *agentStep.Metrics.ReasoningTokens != 5 {
		t.Fatalf("expected reasoning_tokens=5, got %+v", agentStep.Metrics)
	}

	compStep := steps[2]
	if compStep.Source != "system" || compStep.Compaction == nil || compStep.Compaction.Summary == nil || *compStep.Compaction.Summary != "Compressed earlier chat turns." {
		t.Fatalf("expected system compaction step, got %+v", compStep)
	}

	verifyGeminiV2StreamAndNDJSON(t, lines)
}

func verifyGeminiV2StreamAndNDJSON(t *testing.T, lines [][]byte) {
	t.Helper()

	res, err := stream.VerifyConverterStream(lines, stream.VerifyOptions{
		Harness:           geminicli.HarnessName,
		ParserVersion:     geminicli.ParserVersionV2,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
	})
	if err != nil {
		t.Fatalf("VerifyConverterStream(v2): %v", err)
	}
	if res.DroppedLines != 0 || res.DroppedSteps != 0 || len(res.ATIFErrors) != 0 || len(res.MissingMetaSessions) != 0 {
		t.Fatalf("unexpected stream verification issues: %+v", res)
	}
	if res.ATIFTrajectories == 0 {
		t.Fatal("expected at least 1 assembled ATIF-v2.0 trajectory")
	}

	workDir := t.TempDir()
	parser, err := stream.NewParser(geminicli.HarnessName, workDir, filepath.Join(workDir, "usage.jsonl"), 0, 0, 0)
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}
	defer func() { _ = parser.Close() }()
	parser.SetATIFSchemaVersion(telemetrycontract.ATIFSchemaVersionV20)
	for _, line := range lines {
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
	ordered := stream.OrderSessions(parsed.Sessions, geminicli.HarnessName, "0.71.1")
	attr := l1.RunAttribution{
		HubID:         "hub-test",
		OriginHubID:   "hub-test",
		ProjectID:     "proj-test",
		AgentID:       "agent-v2",
		RunID:         "run-v2",
		Harness:       geminicli.HarnessName,
		HarnessConfig: geminicli.HarnessName,
		Template:      "default",
	}
	for _, sa := range ordered {
		if !sa.ShouldEmitATIF() {
			continue
		}
		var gzBuf1, gzBuf2 bytes.Buffer
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, geminicli.ParserVersionV2, &gzBuf1); err != nil {
			t.Fatalf("BuildAndValidateATIFV2ToHandle(1) for %s: %v", sa.Meta.SessionID, err)
		}
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, geminicli.ParserVersionV2, &gzBuf2); err != nil {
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
