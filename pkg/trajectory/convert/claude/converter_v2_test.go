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

package claude_test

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
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

func loadV2FixtureFiles(t *testing.T) []convert.File {
	t.Helper()
	type spec struct {
		disk string
		rel  string
	}
	specs := []spec{
		{disk: "testdata/sess-alpha.jsonl", rel: ".claude/projects/-workspace/sess-alpha.jsonl"},
		{disk: "testdata/sess-beta.jsonl", rel: ".claude/projects/-workspace/sess-beta.jsonl"},
		{disk: "testdata/sess-vertex.jsonl", rel: ".claude/projects/-workspace/sess-vertex.jsonl"},
	}
	// Include any subagent files under testdata/sess-alpha/subagents/.
	subDir := filepath.Join("testdata", "sess-alpha", "subagents")
	if entries, err := os.ReadDir(subDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
				specs = append(specs, spec{
					disk: filepath.Join(subDir, e.Name()),
					rel:  ".claude/projects/-workspace/sess-alpha/subagents/" + e.Name(),
				})
			}
		}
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

func TestClaudeV2_RegistryRegistration(t *testing.T) {
	c1, ok := convert.Lookup("claude", "")
	if !ok || c1.ParserVersion() != "claude-1" || c1.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV18 {
		t.Fatalf("Lookup(claude, \"\") = (%v, %v), want claude-1/ATIF-v1.8", c1, ok)
	}
	c2, ok := convert.Lookup("claude", "claude-2")
	if !ok || c2.ParserVersion() != "claude-2" || c2.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV20 {
		t.Fatalf("Lookup(claude, claude-2) = (%v, %v), want claude-2/ATIF-v2.0", c2, ok)
	}
	c2ByVer, ok := convert.LookupForATIFVersion("claude", telemetrycontract.ATIFSchemaVersionV20)
	if !ok || c2ByVer.ParserVersion() != "claude-2" {
		t.Fatalf("LookupForATIFVersion(claude, ATIF-v2.0) = (%v, %v), want claude-2", c2ByVer, ok)
	}
}

func TestClaudeV2_TierAUsageParityWithV1(t *testing.T) {
	ctx := context.Background()

	var v1UsageLines [][]byte
	c1 := claude.New()
	if err := c1.Convert(ctx, convert.Input{
		Files:          loadV2FixtureFiles(t),
		HarnessVersion: "2.1.40",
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
		t.Fatalf("claude-1 Convert: %v", err)
	}

	var v2UsageLines [][]byte
	c2 := claude.NewV2()
	if err := c2.Convert(ctx, convert.Input{
		Files:          loadV2FixtureFiles(t),
		HarnessVersion: "2.1.40",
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
		t.Fatalf("claude-2 Convert: %v", err)
	}

	if len(v1UsageLines) == 0 {
		t.Fatal("expected non-empty usage_record lines from claude-1")
	}
	if len(v1UsageLines) != len(v2UsageLines) {
		t.Fatalf("usage_record count mismatch: claude-1=%d, claude-2=%d", len(v1UsageLines), len(v2UsageLines))
	}
	for i := range v1UsageLines {
		if !bytes.Equal(v1UsageLines[i], v2UsageLines[i]) {
			t.Fatalf("usage_record[%d] differs between claude-1 and claude-2:\n  v1: %s\n  v2: %s",
				i, string(v1UsageLines[i]), string(v2UsageLines[i]))
		}
	}
}

func TestClaudeV2_NativeFidelityDeterminismAndSchemaValidation(t *testing.T) {
	ctx := context.Background()
	c2 := claude.NewV2()

	runOnce := func() ([][]byte, []convert.Record) {
		var lines [][]byte
		var recs []convert.Record
		if err := c2.Convert(ctx, convert.Input{
			Files:          loadV2FixtureFiles(t),
			HarnessVersion: "2.1.40",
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
			t.Fatalf("claude-2 Convert: %v", err)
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

	// Verify native v2 step fields: content[], actions[], metrics, compaction, model.
	var sawReasoning, sawAction, sawMetricsWithCacheWrite, sawCompaction bool
	for _, rec := range recsA {
		if rec.Type != convert.RecordTypeATIFV2Step || rec.ATIFV2Step == nil {
			continue
		}
		s := rec.ATIFV2Step
		for _, p := range s.Content {
			if p.Type == "reasoning" && p.Reasoning != nil && p.Reasoning.Text != nil && *p.Reasoning.Text != "" {
				sawReasoning = true
			}
		}
		for _, a := range s.Actions {
			if a.ActionID != "" && a.Name != "" && a.Executor != nil {
				sawAction = true
			}
		}
		if s.Metrics != nil && s.Metrics.InputTokens != nil && s.Metrics.CacheWriteTokens != nil {
			sawMetricsWithCacheWrite = true
		}
		if s.Compaction != nil && s.Compaction.Summary != nil {
			sawCompaction = true
		}
	}
	if !sawReasoning {
		t.Error("expected at least one v2 step with reasoning content part")
	}
	if !sawAction {
		t.Error("expected at least one v2 step with colocated Action")
	}
	if !sawMetricsWithCacheWrite {
		t.Error("expected at least one v2 step with first-class cache_write_tokens in Step.metrics")
	}
	_ = sawCompaction // exercised explicitly in compaction test below

	// Feed all lines through stream.VerifyConverterStream (real convjob acceptance path).
	res, err := stream.VerifyConverterStream(linesA, stream.VerifyOptions{
		Harness:           "claude",
		ParserVersion:     claude.ParserVersionV2,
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

	// Build deterministic .atif.jsonl.gz via stream.Parser + BuildAndValidateATIFV2ToHandle
	// and validate the decompressed NDJSON against atifv2.ValidateTrajectoriesStream.
	workDir := t.TempDir()
	parser, err := stream.NewParser("claude", workDir, filepath.Join(workDir, "usage.jsonl"), 0, 0, 0)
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
	ordered := stream.OrderSessions(parsed.Sessions, "claude", "2.1.40")
	attr := l1.RunAttribution{
		HubID:         "hub-test",
		OriginHubID:   "hub-test",
		ProjectID:     "proj-test",
		AgentID:       "agent-v2",
		RunID:         "run-v2",
		Harness:       "claude",
		HarnessConfig: "claude",
		Template:      "default",
	}
	for _, sa := range ordered {
		if !sa.ShouldEmitATIF() {
			continue
		}
		var gzBuf1, gzBuf2 bytes.Buffer
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, claude.ParserVersionV2, &gzBuf1); err != nil {
			t.Fatalf("BuildAndValidateATIFV2ToHandle(1) for %s: %v", sa.Meta.SessionID, err)
		}
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, claude.ParserVersionV2, &gzBuf2); err != nil {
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

func TestClaudeV2_CompactionAndErroredAction(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"sess-comp","timestamp":"2026-04-17T10:00:00Z","message":{"role":"user","content":"run test"}}`,
		`{"type":"assistant","uuid":"a1","requestId":"req_011CV1CompactionTest000001","sessionId":"sess-comp","timestamp":"2026-04-17T10:00:01Z","message":{"id":"msg_comp1","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_err1","name":"Bash","input":{"command":"false"}}],"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":50,"cache_creation_input_tokens":10}}}`,
		`{"type":"user","uuid":"u2","sessionId":"sess-comp","timestamp":"2026-04-17T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_err1","is_error":true,"content":"exit status 1"}]}}`,
		`{"type":"summary","uuid":"s1","sessionId":"sess-comp","timestamp":"2026-04-17T10:00:03Z","summary":"Compacted conversation summary"}`,
	}, "\n") + "\n"

	var steps []*atifv2.Step
	c2 := claude.NewV2()
	if err := c2.Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: ".claude/projects/-workspace/sess-comp.jsonl",
			Reader:             strings.NewReader(transcript),
		}},
		HarnessVersion: "2.1.40",
		RunID:          "run-comp",
		AgentID:        "agent-comp",
	}, func(rec convert.Record) error {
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
	if agentStep.Metrics == nil || agentStep.Metrics.InputTokens == nil || *agentStep.Metrics.InputTokens != 160 {
		t.Fatalf("expected inclusive input_tokens=160 (100+50+10), got %+v", agentStep.Metrics)
	}
	compStep := steps[2]
	if compStep.Source != "system" || compStep.Compaction == nil || compStep.Compaction.Summary == nil || *compStep.Compaction.Summary != "Compacted conversation summary" {
		t.Fatalf("expected system compaction step, got %+v", compStep)
	}
}
