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
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/codex"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

func loadCodexV2FixtureFiles(t *testing.T) []convert.File {
	t.Helper()
	type spec struct {
		disk string
		rel  string
	}
	specs := []spec{
		{
			disk: "testdata/session_with_records.jsonl",
			rel:  ".codex/sessions/2026/11/29/rollout-2026-11-29T18-17-56-11111111-2222-3333-4444-555555555555.jsonl",
		},
		{
			disk: "testdata/session_token_count_only.jsonl",
			rel:  ".codex/sessions/2026/11/29/rollout-2026-11-29T19-00-00-22222222-3333-4444-5555-666666666666.jsonl",
		},
		{
			disk: "testdata/subagent_spawn.jsonl",
			rel:  ".codex/sessions/2026/11/29/rollout-2026-11-29T18-18-10-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl",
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

func TestCodexV2_RegistryRegistration(t *testing.T) {
	c1, ok := convert.Lookup("codex", "")
	if !ok || c1.ParserVersion() != "codex-1" || c1.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV18 {
		t.Fatalf("Lookup(codex, \"\") = (%v, %v), want codex-1/ATIF-v1.8", c1, ok)
	}
	c2, ok := convert.Lookup("codex", "codex-2")
	if !ok || c2.ParserVersion() != "codex-2" || c2.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV20 {
		t.Fatalf("Lookup(codex, codex-2) = (%v, %v), want codex-2/ATIF-v2.0", c2, ok)
	}
	c2ByVer, ok := convert.LookupForATIFVersion("codex", telemetrycontract.ATIFSchemaVersionV20)
	if !ok || c2ByVer.ParserVersion() != "codex-2" {
		t.Fatalf("LookupForATIFVersion(codex, ATIF-v2.0) = (%v, %v), want codex-2", c2ByVer, ok)
	}
}

func TestCodexV2_TierAUsageParityWithV1(t *testing.T) {
	ctx := context.Background()

	var v1UsageLines [][]byte
	c1 := codex.New()
	if err := c1.Convert(ctx, convert.Input{
		Files:          loadCodexV2FixtureFiles(t),
		HarnessVersion: "0.172.0",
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
		t.Fatalf("codex-1 Convert: %v", err)
	}

	var v2UsageLines [][]byte
	c2 := codex.NewV2()
	if err := c2.Convert(ctx, convert.Input{
		Files:          loadCodexV2FixtureFiles(t),
		HarnessVersion: "0.172.0",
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
		t.Fatalf("codex-2 Convert: %v", err)
	}

	if len(v1UsageLines) == 0 {
		t.Fatal("expected non-empty usage_record lines from codex-1")
	}
	if len(v1UsageLines) != len(v2UsageLines) {
		t.Fatalf("usage_record count mismatch: codex-1=%d, codex-2=%d", len(v1UsageLines), len(v2UsageLines))
	}
	for i := range v1UsageLines {
		if !bytes.Equal(v1UsageLines[i], v2UsageLines[i]) {
			t.Fatalf("usage_record[%d] differs between codex-1 and codex-2:\n  v1: %s\n  v2: %s",
				i, string(v1UsageLines[i]), string(v2UsageLines[i]))
		}
	}
}

func TestCodexV2_NativeFidelityDeterminismAndSchemaValidation(t *testing.T) {
	ctx := context.Background()
	c2 := codex.NewV2()

	runOnce := func() ([][]byte, []convert.Record) {
		var lines [][]byte
		var recs []convert.Record
		if err := c2.Convert(ctx, convert.Input{
			Files:          loadCodexV2FixtureFiles(t),
			HarnessVersion: "0.172.0",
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
			t.Fatalf("codex-2 Convert: %v", err)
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

	var sawReasoning, sawPairedAction, sawCacheWrite, sawReasoningTokens, sawRespID, sawModel bool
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
		}
		for _, a := range s.Actions {
			if a.ActionID != "" && a.Name != "" && a.Executor != nil && len(a.Output) > 0 {
				sawPairedAction = true
			}
		}
		if s.Metrics != nil {
			if s.Metrics.CacheWriteTokens != nil && *s.Metrics.CacheWriteTokens > 0 {
				sawCacheWrite = true
			}
			if s.Metrics.ReasoningTokens != nil && *s.Metrics.ReasoningTokens > 0 {
				sawReasoningTokens = true
			}
			if s.Metrics.ResponseID != nil && *s.Metrics.ResponseID != "" {
				sawRespID = true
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
	if !sawCacheWrite {
		t.Error("expected at least one v2 step with first-class cache_write_tokens in Step.metrics")
	}
	if !sawReasoningTokens {
		t.Error("expected at least one v2 step with first-class reasoning_tokens in Step.metrics")
	}
	if !sawRespID {
		t.Error("expected at least one v2 step with response_id in Step.metrics")
	}

	verifyV2StreamAndNDJSON(t, linesA)
}

func TestCodexV2_ResumedJSONLDeltaOffset(t *testing.T) {
	// Simulate a mid-file resumed JSONL slice (baseOffset > 0) with no
	// session_meta header at byte 0.
	delta := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:20:00.000Z","type":"turn_context","ordinal":20,"payload":{"turn_id":"turn-002","model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:20:01.000Z","type":"response_item","ordinal":21,"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Continue from resumed offset."}]}}`,
		`{"timestamp":"2026-11-29T18:20:02.000Z","type":"response_item","ordinal":22,"payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Resumed cleanly."}]}}`,
		`{"timestamp":"2026-11-29T18:20:02.200Z","type":"token_usage_record","ordinal":23,"payload":{"response_id":"resp_resumed_001","usage":{"input_tokens":500,"cached_input_tokens":200,"cache_write_input_tokens":50,"output_tokens":30,"reasoning_output_tokens":10,"total_tokens":530}}}`,
	}, "\n") + "\n"

	spoolPath := filepath.Join(t.TempDir(), "resumed.jsonl")
	if err := os.WriteFile(spoolPath, []byte(delta), 0o600); err != nil {
		t.Fatalf("write spool: %v", err)
	}

	const baseOffset int64 = 4096
	const relPath = ".codex/sessions/2026/11/29/rollout-2026-11-29T18-17-56-33333333-4444-5555-6666-777777777777.jsonl"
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
	c2 := codex.NewV2()
	if err := c2.Convert(context.Background(), convert.Input{
		Files:          []convert.File{file},
		HarnessVersion: "0.172.0",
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
		t.Fatalf("codex-2 Convert on resumed slice: %v", err)
	}

	wantParsed := baseOffset + int64(len(delta))
	if got := tracker.ParsedOffset(); got != wantParsed {
		t.Fatalf("ParsedOffset = %d, want %d (baseOffset=%d + len=%d)", got, wantParsed, baseOffset, len(delta))
	}
	if gotSID != "33333333-4444-5555-6666-777777777777" {
		t.Fatalf("derived session_id = %q, want rollout UUID", gotSID)
	}
	if usageCount != 1 || stepCount != 2 {
		t.Fatalf("got usageCount=%d stepCount=%d, want 1 and 2", usageCount, stepCount)
	}

	verifyV2StreamAndNDJSON(t, lines)
}

func TestCodexV2_CompactionAndErroredAction(t *testing.T) {
	transcript := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:30:00.000Z","type":"session_meta","ordinal":0,"payload":{"id":"44444444-5555-6666-7777-888888888888","timestamp":"2026-11-29T18:30:00.000Z","cli_version":"0.172.0"}}`,
		`{"timestamp":"2026-11-29T18:30:00.500Z","type":"turn_context","ordinal":1,"payload":{"turn_id":"turn-err","model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:30:01.000Z","type":"response_item","ordinal":2,"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Run failing command"}]}}`,
		`{"timestamp":"2026-11-29T18:30:02.000Z","type":"response_item","ordinal":3,"payload":{"type":"custom_tool_call","call_id":"call_fail_1","name":"exec","input":"false"}}`,
		`{"timestamp":"2026-11-29T18:30:02.100Z","type":"response_item","ordinal":4,"payload":{"type":"web_search_call","call_id":"call_ws_1","action":{"query":"atif v2"}}}`,
		`{"timestamp":"2026-11-29T18:30:02.500Z","type":"response_item","ordinal":5,"payload":{"type":"custom_tool_call_output","call_id":"call_fail_1","output":[{"type":"input_text","text":"Exit code: 1\nOutput:\ncommand failed"}]}}`,
		`{"timestamp":"2026-11-29T18:30:02.600Z","type":"token_usage_record","ordinal":6,"payload":{"response_id":"resp_err_1","usage":{"input_tokens":200,"cached_input_tokens":50,"cache_write_input_tokens":20,"output_tokens":30,"reasoning_output_tokens":10,"total_tokens":230}}}`,
		`{"timestamp":"2026-11-29T18:30:03.000Z","type":"compacted","ordinal":7,"payload":{"message":"Compacted context window","trigger":"auto","tokens_before":120000,"tokens_after":18000}}`,
	}, "\n") + "\n"

	var lines [][]byte
	var steps []*atifv2.Step
	c2 := codex.NewV2()
	if err := c2.Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: ".codex/sessions/2026/11/29/rollout-2026-11-29T18-30-00-44444444-5555-6666-7777-888888888888.jsonl",
			Reader:             strings.NewReader(transcript),
		}},
		HarnessVersion: "0.172.0",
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
		t.Fatalf("expected 3 steps (user, agent+actions, compaction), got %d", len(steps))
	}
	agentStep := steps[1]
	if len(agentStep.Actions) != 2 {
		t.Fatalf("expected 2 actions, got %d", len(agentStep.Actions))
	}
	if agentStep.Actions[0].Errored == nil || !*agentStep.Actions[0].Errored {
		t.Fatalf("expected first action to be errored, got %+v", agentStep.Actions[0])
	}
	if agentStep.Actions[0].Error == nil || agentStep.Actions[0].Error.Message == nil || !strings.Contains(*agentStep.Actions[0].Error.Message, "Exit code: 1") {
		t.Fatalf("expected error message on errored action, got %+v", agentStep.Actions[0].Error)
	}
	if agentStep.Actions[1].Executor == nil || *agentStep.Actions[1].Executor != "provider" {
		t.Fatalf("expected web_search_call executor=provider, got %+v", agentStep.Actions[1].Executor)
	}
	if agentStep.Metrics == nil || agentStep.Metrics.InputTokens == nil || *agentStep.Metrics.InputTokens != 200 {
		t.Fatalf("expected inclusive input_tokens=200, got %+v", agentStep.Metrics)
	}

	compStep := steps[2]
	if compStep.Source != "system" || compStep.Compaction == nil || compStep.Compaction.Summary == nil || *compStep.Compaction.Summary != "Compacted context window" {
		t.Fatalf("expected system compaction step, got %+v", compStep)
	}
	if compStep.Compaction.TokensBefore == nil || *compStep.Compaction.TokensBefore != 120000 || compStep.Compaction.TokensAfter == nil || *compStep.Compaction.TokensAfter != 18000 {
		t.Fatalf("expected tokens_before=120000, tokens_after=18000, got %+v", compStep.Compaction)
	}

	verifyV2StreamAndNDJSON(t, lines)
}

func TestCodexV2_CompactionDeduplication(t *testing.T) {
	t.Run("compacted_and_context_compacted_emit_one_step", func(t *testing.T) {
		transcript := strings.Join([]string{
			`{"timestamp":"2026-11-29T18:35:00.000Z","type":"session_meta","ordinal":0,"payload":{"id":"55555555-6666-7777-8888-999999999999","timestamp":"2026-11-29T18:35:00.000Z","cli_version":"0.172.0"}}`,
			`{"timestamp":"2026-11-29T18:35:01.000Z","type":"response_item","ordinal":1,"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Before compaction"}]}}`,
			`{"timestamp":"2026-11-29T18:35:02.000Z","type":"compacted","ordinal":2,"payload":{"message":"Compacted summary text"}}`,
			`{"timestamp":"2026-11-29T18:35:02.050Z","type":"event_msg","ordinal":3,"payload":{"type":"context_compacted"}}`,
			`{"timestamp":"2026-11-29T18:35:03.000Z","type":"response_item","ordinal":4,"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"After compaction"}]}}`,
		}, "\n") + "\n"

		var lines [][]byte
		var compSteps []*atifv2.Step
		c2 := codex.NewV2()
		if err := c2.Convert(context.Background(), convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-2026-11-29T18-35-00-55555555-6666-7777-8888-999999999999.jsonl",
				Reader:             strings.NewReader(transcript),
			}},
			HarnessVersion: "0.172.0",
			RunID:          "run-comp-dedupe",
			AgentID:        "agent-comp-dedupe",
		}, func(rec convert.Record) error {
			b, err := convert.MarshalRecord(rec)
			if err != nil {
				return err
			}
			lines = append(lines, b)
			if rec.Type == convert.RecordTypeATIFV2Step && rec.ATIFV2Step != nil && rec.ATIFV2Step.Compaction != nil {
				compSteps = append(compSteps, rec.ATIFV2Step)
			}
			return nil
		}); err != nil {
			t.Fatalf("Convert: %v", err)
		}

		if len(compSteps) != 1 {
			t.Fatalf("expected exactly 1 compaction step when both compacted and context_compacted appear, got %d", len(compSteps))
		}
		if compSteps[0].Compaction.Summary == nil || *compSteps[0].Compaction.Summary != "Compacted summary text" {
			t.Fatalf("expected compaction summary preserved, got %+v", compSteps[0].Compaction)
		}
		verifyV2StreamAndNDJSON(t, lines)
	})

	t.Run("context_compacted_alone_emits_fallback_step", func(t *testing.T) {
		transcript := strings.Join([]string{
			`{"timestamp":"2026-11-29T18:36:00.000Z","type":"session_meta","ordinal":0,"payload":{"id":"66666666-7777-8888-9999-aaaaaaaaaaaa","timestamp":"2026-11-29T18:36:00.000Z","cli_version":"0.172.0"}}`,
			`{"timestamp":"2026-11-29T18:36:01.000Z","type":"event_msg","ordinal":1,"payload":{"type":"context_compacted","message":"Fallback event summary"}}`,
		}, "\n") + "\n"

		var lines [][]byte
		var compSteps []*atifv2.Step
		c2 := codex.NewV2()
		if err := c2.Convert(context.Background(), convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-2026-11-29T18-36-00-66666666-7777-8888-9999-aaaaaaaaaaaa.jsonl",
				Reader:             strings.NewReader(transcript),
			}},
			HarnessVersion: "0.172.0",
			RunID:          "run-comp-fallback",
			AgentID:        "agent-comp-fallback",
		}, func(rec convert.Record) error {
			b, err := convert.MarshalRecord(rec)
			if err != nil {
				return err
			}
			lines = append(lines, b)
			if rec.Type == convert.RecordTypeATIFV2Step && rec.ATIFV2Step != nil && rec.ATIFV2Step.Compaction != nil {
				compSteps = append(compSteps, rec.ATIFV2Step)
			}
			return nil
		}); err != nil {
			t.Fatalf("Convert: %v", err)
		}

		if len(compSteps) != 1 {
			t.Fatalf("expected 1 fallback compaction step for standalone context_compacted, got %d", len(compSteps))
		}
		if compSteps[0].Compaction.Summary == nil || *compSteps[0].Compaction.Summary != "Fallback event summary" {
			t.Fatalf("expected fallback summary preserved, got %+v", compSteps[0].Compaction)
		}
		verifyV2StreamAndNDJSON(t, lines)
	})
}

func verifyV2StreamAndNDJSON(t *testing.T, lines [][]byte) {
	t.Helper()

	res, err := stream.VerifyConverterStream(lines, stream.VerifyOptions{
		Harness:           codex.HarnessName,
		ParserVersion:     codex.ParserVersionV2,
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
	parser, err := stream.NewParser(codex.HarnessName, workDir, filepath.Join(workDir, "usage.jsonl"), 0, 0, 0)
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
	ordered := stream.OrderSessions(parsed.Sessions, codex.HarnessName, "0.172.0")
	attr := l1.RunAttribution{
		HubID:         "hub-test",
		OriginHubID:   "hub-test",
		ProjectID:     "proj-test",
		AgentID:       "agent-v2",
		RunID:         "run-v2",
		Harness:       codex.HarnessName,
		HarnessConfig: codex.HarnessName,
		Template:      "default",
	}
	for _, sa := range ordered {
		if !sa.ShouldEmitATIF() {
			continue
		}
		var gzBuf1, gzBuf2 bytes.Buffer
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, codex.ParserVersionV2, &gzBuf1); err != nil {
			t.Fatalf("BuildAndValidateATIFV2ToHandle(1) for %s: %v", sa.Meta.SessionID, err)
		}
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, codex.ParserVersionV2, &gzBuf2); err != nil {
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
