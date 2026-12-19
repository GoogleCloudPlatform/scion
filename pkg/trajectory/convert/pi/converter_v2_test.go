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
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/pi"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

func loadPiV2FixtureFiles(t *testing.T) []convert.File {
	t.Helper()
	type spec struct {
		disk string
		rel  string
	}
	specs := []spec{
		{
			disk: "testdata/session_branched.jsonl",
			rel:  ".pi/agent/sessions/--workspace--/2026-11-29T18-00-00Z_sess-pi-branched-001.jsonl",
		},
		{
			disk: "testdata/session_forked.jsonl",
			rel:  ".pi/agent/sessions/--workspace--/2026-11-29T18-00-20Z_sess-pi-forked-002.jsonl",
		},
		{
			disk: "testdata/session_legacy_no_ids.jsonl",
			rel:  ".pi/agent/sessions/--workspace--/2026-11-29T18-01-00Z_sess-pi-legacy-003.jsonl",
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

func TestPiV2_RegistryRegistration(t *testing.T) {
	c1, ok := convert.Lookup("pi", "")
	if !ok || c1.ParserVersion() != "pi-1" || c1.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV18 {
		t.Fatalf("Lookup(pi, \"\") = (%v, %v), want pi-1/ATIF-v1.8", c1, ok)
	}
	c2, ok := convert.Lookup("pi", "pi-2")
	if !ok || c2.ParserVersion() != "pi-2" || c2.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV20 {
		t.Fatalf("Lookup(pi, pi-2) = (%v, %v), want pi-2/ATIF-v2.0", c2, ok)
	}
	c2ByVer, ok := convert.LookupForATIFVersion("pi", telemetrycontract.ATIFSchemaVersionV20)
	if !ok || c2ByVer.ParserVersion() != "pi-2" {
		t.Fatalf("LookupForATIFVersion(pi, ATIF-v2.0) = (%v, %v), want pi-2", c2ByVer, ok)
	}
}

func TestPiV2_TierAUsageParityWithV1(t *testing.T) {
	ctx := context.Background()

	var v1UsageLines [][]byte
	c1 := pi.New()
	if err := c1.Convert(ctx, convert.Input{
		Files:          loadPiV2FixtureFiles(t),
		HarnessVersion: "1.3.0",
		RunID:          "run-pi-parity",
		AgentID:        "agent-pi-parity",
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
		t.Fatalf("pi-1 Convert: %v", err)
	}

	var v2UsageLines [][]byte
	c2 := pi.NewV2()
	if err := c2.Convert(ctx, convert.Input{
		Files:          loadPiV2FixtureFiles(t),
		HarnessVersion: "1.3.0",
		RunID:          "run-pi-parity",
		AgentID:        "agent-pi-parity",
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
		t.Fatalf("pi-2 Convert: %v", err)
	}

	if len(v1UsageLines) == 0 {
		t.Fatal("expected non-empty usage_record lines from pi-1")
	}
	if len(v1UsageLines) != len(v2UsageLines) {
		t.Fatalf("usage_record count mismatch: pi-1=%d, pi-2=%d", len(v1UsageLines), len(v2UsageLines))
	}
	for i := range v1UsageLines {
		if !bytes.Equal(v1UsageLines[i], v2UsageLines[i]) {
			t.Fatalf("usage_record[%d] differs between pi-1 and pi-2:\n  v1: %s\n  v2: %s",
				i, string(v1UsageLines[i]), string(v2UsageLines[i]))
		}
	}
}

func TestPiV2_NativeFidelityDeterminismAndSchemaValidation(t *testing.T) {
	ctx := context.Background()
	c2 := pi.NewV2()

	runOnce := func() ([][]byte, []convert.Record) {
		var lines [][]byte
		var recs []convert.Record
		if err := c2.Convert(ctx, convert.Input{
			Files:          loadPiV2FixtureFiles(t),
			HarnessVersion: "1.3.0",
			RunID:          "run-pi-v2",
			AgentID:        "agent-pi-v2",
		}, func(rec convert.Record) error {
			b, err := convert.MarshalRecord(rec)
			if err != nil {
				return err
			}
			lines = append(lines, b)
			recs = append(recs, rec)
			return nil
		}); err != nil {
			t.Fatalf("pi-2 Convert: %v", err)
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

	// Verify native v2 step fields and abandoned branch filtering.
	var (
		sawReasoning       bool
		sawColocatedAction bool
		sawFullMetrics     bool
		sawCompaction      bool
		sawResponseID      bool
		sawErrorInfo       bool
	)
	for _, rec := range recsA {
		if rec.Type != convert.RecordTypeATIFV2Step || rec.ATIFV2Step == nil {
			continue
		}
		if rec.TrajectoryID != rec.SessionID {
			t.Fatalf("expected trajectory_id == session_id, got %q vs %q", rec.TrajectoryID, rec.SessionID)
		}
		s := rec.ATIFV2Step
		for _, p := range s.Content {
			if p.Type == "text" && p.Text != nil && strings.Contains(*p.Text, "Abandoned draft response") {
				t.Fatalf("abandoned branch entry leaked into ATIF v2 step: %+v", s)
			}
			if p.Type == "reasoning" && p.Reasoning != nil && p.Reasoning.Text != nil && *p.Reasoning.Text != "" {
				sawReasoning = true
			}
		}
		for _, a := range s.Actions {
			if a.ActionID == "call_1" && a.Name == "bash" && a.Executor != nil && *a.Executor == "environment" &&
				len(a.Output) == 1 && a.Output[0].Text != nil && strings.Contains(*a.Output[0].Text, "## main") &&
				a.EndTime != nil && s.EndTime != nil {
				sawColocatedAction = true
			}
		}
		if s.Metrics != nil &&
			s.Metrics.InputTokens != nil && *s.Metrics.InputTokens == 525 && // 380 + 120 + 25
			s.Metrics.OutputTokens != nil && *s.Metrics.OutputTokens == 45 &&
			s.Metrics.CacheReadTokens != nil && *s.Metrics.CacheReadTokens == 120 &&
			s.Metrics.CacheWriteTokens != nil && *s.Metrics.CacheWriteTokens == 25 &&
			s.Metrics.ReasoningTokens != nil && *s.Metrics.ReasoningTokens == 15 &&
			s.Metrics.CostUSD != nil && *s.Metrics.CostUSD > 0 {
			sawFullMetrics = true
		}
		if s.Metrics != nil && s.Metrics.ResponseID != nil && *s.Metrics.ResponseID == "msg_pi_001" {
			sawResponseID = true
		}
		if s.Compaction != nil && s.Compaction.Summary != nil && *s.Compaction.Summary == "Compacted git status check." &&
			s.Compaction.TokensBefore != nil && *s.Compaction.TokensBefore == 620 {
			sawCompaction = true
		}
		if s.Error != nil && s.Error.Message != nil && *s.Error.Message == "429 rate limited" {
			sawErrorInfo = true
		}
	}
	if !sawReasoning {
		t.Error("expected at least one v2 step with reasoning content part")
	}
	if !sawColocatedAction {
		t.Error("expected at least one v2 step with colocated Action + Output + EndTime")
	}
	if !sawFullMetrics {
		t.Error("expected v2 step with inclusive input_tokens=525, cache_read=120, cache_write=25, reasoning=15, cost_usd")
	}
	if !sawResponseID {
		t.Error("expected v2 step with metrics.response_id == msg_pi_001")
	}
	if !sawCompaction {
		t.Error("expected v2 step with CompactionInfo (summary + tokens_before=620)")
	}
	if !sawErrorInfo {
		t.Error("expected v2 step with ErrorInfo for errored assistant response")
	}

	// Verify through convjob's real stream verifier and ATIF-v2.0 NDJSON builder.
	res, err := stream.VerifyConverterStream(linesA, stream.VerifyOptions{
		Harness:           "pi",
		ParserVersion:     pi.ParserVersionV2,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
	})
	if err != nil {
		t.Fatalf("VerifyConverterStream(v2): %v", err)
	}
	if res.DroppedLines != 0 || res.DroppedSteps != 0 || len(res.ATIFErrors) != 0 || len(res.MissingMetaSessions) != 0 {
		t.Fatalf("unexpected stream verification issues: %+v", res)
	}
	if res.ATIFTrajectories != 3 {
		t.Fatalf("expected 3 assembled ATIF-v2.0 trajectories, got %d", res.ATIFTrajectories)
	}

	workDir := t.TempDir()
	parser, err := stream.NewParser("pi", workDir, filepath.Join(workDir, "usage.jsonl"), 0, 0, 0)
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
	ordered := stream.OrderSessions(parsed.Sessions, "pi", "1.3.0")
	attr := l1.RunAttribution{
		HubID:         "hub-test",
		OriginHubID:   "hub-test",
		ProjectID:     "proj-test",
		AgentID:       "agent-pi-v2",
		RunID:         "run-pi-v2",
		Harness:       "pi",
		HarnessConfig: "pi",
		Template:      "default",
	}
	for _, sa := range ordered {
		if !sa.ShouldEmitATIF() {
			continue
		}
		var gzBuf1, gzBuf2 bytes.Buffer
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, pi.ParserVersionV2, &gzBuf1); err != nil {
			t.Fatalf("BuildAndValidateATIFV2ToHandle(1) for %s: %v", sa.Meta.SessionID, err)
		}
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, pi.ParserVersionV2, &gzBuf2); err != nil {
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

func TestPiV2_ResumedJSONLDeltaOffset(t *testing.T) {
	fullData, err := os.ReadFile("testdata/session_branched.jsonl")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	// Find byte offset of line 5 (first assistant turn e3), simulating a resumed
	// run starting mid-file at baseOffset > 0 with no session header at byte 0
	// and parentId pointing to an entry before baseOffset.
	lines := bytes.SplitAfter(fullData, []byte("\n"))
	if len(lines) < 6 {
		t.Fatalf("expected >= 6 lines in fixture, got %d", len(lines))
	}
	baseOffset := int64(len(lines[0]) + len(lines[1]) + len(lines[2]) + len(lines[3]))
	if baseOffset <= 0 {
		t.Fatalf("expected positive baseOffset, got %d", baseOffset)
	}
	relPath := ".pi/agent/sessions/--workspace--/2026-11-29T18-00-00Z_resumed-delta-sess.jsonl"

	// Subcase 1: io.ReadSeeker positioned at baseOffset > 0.
	seekReaderV1 := bytes.NewReader(fullData)
	if _, err := seekReaderV1.Seek(baseOffset, io.SeekStart); err != nil {
		t.Fatalf("seek v1: %v", err)
	}
	seekReaderV2 := bytes.NewReader(fullData)
	if _, err := seekReaderV2.Seek(baseOffset, io.SeekStart); err != nil {
		t.Fatalf("seek v2: %v", err)
	}

	var v1Usage [][]byte
	if err := pi.New().Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: relPath,
			Reader:             seekReaderV1,
			EndOffset:          int64(len(fullData)),
		}},
		HarnessVersion: "1.3.0",
		RunID:          "run-resume",
		AgentID:        "agent-resume",
	}, func(rec convert.Record) error {
		if rec.Type == convert.RecordTypeUsage {
			b, err := convert.MarshalRecord(rec)
			if err != nil {
				return err
			}
			v1Usage = append(v1Usage, b)
		}
		return nil
	}); err != nil {
		t.Fatalf("pi-1 resumed Convert: %v", err)
	}

	var v2Lines [][]byte
	var v2Usage [][]byte
	var v2Steps []*atifv2.Step
	if err := pi.NewV2().Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: relPath,
			Reader:             seekReaderV2,
			EndOffset:          int64(len(fullData)),
		}},
		HarnessVersion: "1.3.0",
		RunID:          "run-resume",
		AgentID:        "agent-resume",
	}, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		v2Lines = append(v2Lines, b)
		if rec.Type == convert.RecordTypeUsage {
			v2Usage = append(v2Usage, b)
		}
		if rec.Type == convert.RecordTypeATIFV2Step && rec.ATIFV2Step != nil {
			v2Steps = append(v2Steps, rec.ATIFV2Step)
		}
		return nil
	}); err != nil {
		t.Fatalf("pi-2 resumed Convert: %v", err)
	}

	if len(v1Usage) == 0 || len(v1Usage) != len(v2Usage) {
		t.Fatalf("resumed usage count mismatch: v1=%d v2=%d", len(v1Usage), len(v2Usage))
	}
	for i := range v1Usage {
		if !bytes.Equal(v1Usage[i], v2Usage[i]) {
			t.Fatalf("resumed usage[%d] mismatch:\n  v1: %s\n  v2: %s", i, v1Usage[i], v2Usage[i])
		}
	}
	if len(v2Steps) == 0 {
		t.Fatal("expected non-empty v2 steps from resumed mid-file slice")
	}
	// Verify sequential 1-based step_ids and full stream validation.
	for i, s := range v2Steps {
		if s.StepID != i+1 {
			t.Fatalf("step[%d].StepID = %d, want %d", i, s.StepID, i+1)
		}
	}
	res, err := stream.VerifyConverterStream(v2Lines, stream.VerifyOptions{
		Harness:           "pi",
		ParserVersion:     pi.ParserVersionV2,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
	})
	if err != nil {
		t.Fatalf("VerifyConverterStream(resumed): %v", err)
	}
	if res.DroppedLines != 0 || res.DroppedSteps != 0 || len(res.ATIFErrors) != 0 {
		t.Fatalf("resumed stream verification issues: %+v", res)
	}

	// Subcase 2: standalone delta-slice bytes (no leading bytes before baseOffset).
	deltaSlice := fullData[baseOffset:]
	var deltaLines [][]byte
	if err := pi.NewV2().Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: relPath,
			Reader:             bytes.NewReader(deltaSlice),
			EndOffset:          int64(len(fullData)),
		}},
		HarnessVersion: "1.3.0",
		RunID:          "run-resume",
		AgentID:        "agent-resume",
	}, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		deltaLines = append(deltaLines, b)
		return nil
	}); err != nil {
		t.Fatalf("pi-2 delta slice Convert: %v", err)
	}
	if len(deltaLines) != len(v2Lines) {
		t.Fatalf("delta slice line count %d != seeked mid-file line count %d", len(deltaLines), len(v2Lines))
	}
	for i := range v2Lines {
		if !bytes.Equal(v2Lines[i], deltaLines[i]) {
			t.Fatalf("delta slice output[%d] differs from seeked mid-file output", i)
		}
	}
}

func TestPiV2_ErroredToolResultAndMultibyteTruncation(t *testing.T) {
	longUTF8Err := strings.Repeat("🔥エラー", 300) // > 512 bytes, multi-byte runes
	transcript := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-err-001","timestamp":"2026-11-29T18:00:00Z"}`,
		`{"type":"message","id":"m1","parentId":null,"timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"toolCall","id":"call_err","name":"bash","arguments":{"command":"false"}}],"usage":{"input":50,"output":10,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"toolUse"}}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-11-29T18:00:02Z","message":{"role":"toolResult","toolCallId":"call_err","toolName":"bash","content":[{"type":"text","text":"` + longUTF8Err + `"}],"isError":true}}`,
	}, "\n") + "\n"

	var steps []*atifv2.Step
	if err := pi.NewV2().Convert(context.Background(), convert.Input{
		Files: []convert.File{{
			NativeRelativePath: ".pi/agent/sessions/--workspace--/sess-err-001.jsonl",
			Reader:             strings.NewReader(transcript),
		}},
		HarnessVersion: "1.3.0",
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
