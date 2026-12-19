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

package musecode_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/musecode"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

// Note: No live muse-code session.jsonl captures exist yet (tracked under
// ptone/scion#10527 item 4b). These tests exercise the synthetic fixtures under
// pkg/trajectory/convert/musecode/testdata/ and contract invariants.

func TestMuseCodeV2_RegistryRegistration(t *testing.T) {
	c1, ok := convert.Lookup("muse-code", "")
	if !ok || c1.ParserVersion() != "muse-code-1" || c1.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV18 {
		t.Fatalf("Lookup(muse-code, \"\") = (%v, %v), want muse-code-1/ATIF-v1.8", c1, ok)
	}
	c2, ok := convert.Lookup("muse-code", "muse-code-2")
	if !ok || c2.ParserVersion() != "muse-code-2" || c2.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV20 {
		t.Fatalf("Lookup(muse-code, muse-code-2) = (%v, %v), want muse-code-2/ATIF-v2.0", c2, ok)
	}
	c2ByVer, ok := convert.LookupForATIFVersion("muse-code", telemetrycontract.ATIFSchemaVersionV20)
	if !ok || c2ByVer.ParserVersion() != "muse-code-2" {
		t.Fatalf("LookupForATIFVersion(muse-code, ATIF-v2.0) = (%v, %v), want muse-code-2", c2ByVer, ok)
	}
	if cmp := l1.CompareRelease(musecode.ParserVersionV2, 1, musecode.ParserVersionName, 1); cmp <= 0 {
		t.Fatalf("CompareRelease(%q, 1, %q, 1) = %d, want > 0", musecode.ParserVersionV2, musecode.ParserVersionName, cmp)
	}
}

func TestMuseCodeV2_TierAUsageParityWithV1(t *testing.T) {
	fixtures := []struct {
		name    string
		relPath string
	}{
		{
			name:    "session_full.jsonl",
			relPath: ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/session.jsonl",
		},
		{
			name:    "session_replay_and_versions.jsonl",
			relPath: ".local/share/muse/sessions/2026/11/29/00000002-0000-4000-8000-000000000002/session.jsonl",
		},
		{
			name:    "subagent_observer.jsonl",
			relPath: ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/observers/00000003-0000-4000-8000-000000000003/session.jsonl",
		},
	}

	ctx := context.Background()
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			raw := readTestdata(t, fx.name)

			var v1UsageLines [][]byte
			if err := musecode.New().Convert(ctx, convert.Input{
				Files: []convert.File{{
					NativeRelativePath: fx.relPath,
					Generation:         0,
					Reader:             bytes.NewReader(raw),
				}},
				RunID:   "run-muse-parity",
				AgentID: "agent-muse-parity",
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
				t.Fatalf("muse-code-1 Convert(%s): %v", fx.name, err)
			}

			var v2UsageLines [][]byte
			if err := musecode.NewV2().Convert(ctx, convert.Input{
				Files: []convert.File{{
					NativeRelativePath: fx.relPath,
					Generation:         0,
					Reader:             bytes.NewReader(raw),
				}},
				RunID:   "run-muse-parity",
				AgentID: "agent-muse-parity",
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
				t.Fatalf("muse-code-2 Convert(%s): %v", fx.name, err)
			}

			if len(v1UsageLines) == 0 {
				t.Fatalf("expected non-empty usage_record lines from muse-code-1 on %s", fx.name)
			}
			if len(v1UsageLines) != len(v2UsageLines) {
				t.Fatalf("%s usage_record count mismatch: v1=%d, v2=%d", fx.name, len(v1UsageLines), len(v2UsageLines))
			}
			for i := range v1UsageLines {
				if !bytes.Equal(v1UsageLines[i], v2UsageLines[i]) {
					t.Fatalf("%s usage_record[%d] differs between muse-code-1 and muse-code-2:\n  v1: %s\n  v2: %s",
						fx.name, i, string(v1UsageLines[i]), string(v2UsageLines[i]))
				}
			}
		})
	}
}

func validateV2StreamAndNDJSON(t *testing.T, lines [][]byte, harnessVer string) {
	t.Helper()
	res, err := stream.VerifyConverterStream(lines, stream.VerifyOptions{
		Harness:           musecode.HarnessName,
		ParserVersion:     musecode.ParserVersionV2,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
	})
	if err != nil {
		t.Fatalf("VerifyConverterStream: %v", err)
	}
	if res.DroppedLines != 0 || res.DroppedSteps != 0 || len(res.ATIFErrors) != 0 || len(res.MissingMetaSessions) != 0 {
		t.Fatalf("unexpected stream verification issues: %+v", res)
	}
	if res.ATIFTrajectories == 0 {
		t.Fatal("expected >=1 assembled ATIF-v2.0 trajectory")
	}

	workDir := t.TempDir()
	parser, err := stream.NewParser(musecode.HarnessName, workDir, filepath.Join(workDir, "usage.jsonl"), 0, 0, 0)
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
	ordered := stream.OrderSessions(parsed.Sessions, musecode.HarnessName, harnessVer)
	attr := l1.RunAttribution{
		HubID:         "hub-test",
		OriginHubID:   "hub-test",
		ProjectID:     "proj-test",
		AgentID:       "agent-muse-v2",
		RunID:         "run-muse-v2",
		Harness:       musecode.HarnessName,
		HarnessConfig: musecode.HarnessName,
		Template:      "default",
	}
	for _, sa := range ordered {
		if !sa.ShouldEmitATIF() {
			continue
		}
		var gzBuf1, gzBuf2 bytes.Buffer
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, musecode.ParserVersionV2, &gzBuf1); err != nil {
			t.Fatalf("BuildAndValidateATIFV2ToHandle(1) for %s: %v", sa.Meta.SessionID, err)
		}
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, musecode.ParserVersionV2, &gzBuf2); err != nil {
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

func TestMuseCodeV2_NativeFidelityDeterminismAndSchemaValidation(t *testing.T) {
	ctx := context.Background()
	c2 := musecode.NewV2()

	runOnce := func(name, relPath string) ([][]byte, []convert.Record) {
		raw := readTestdata(t, name)
		var lines [][]byte
		var recs []convert.Record
		if err := c2.Convert(ctx, convert.Input{
			Files: []convert.File{{
				NativeRelativePath: relPath,
				Generation:         0,
				Reader:             bytes.NewReader(raw),
			}},
			RunID:   "run-muse-v2",
			AgentID: "agent-muse-v2",
		}, func(rec convert.Record) error {
			b, err := convert.MarshalRecord(rec)
			if err != nil {
				return err
			}
			lines = append(lines, b)
			recs = append(recs, rec)
			return nil
		}); err != nil {
			t.Fatalf("muse-code-2 Convert(%s): %v", name, err)
		}
		return lines, recs
	}

	fullRel := ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/session.jsonl"
	linesA, recsA := runOnce("session_full.jsonl", fullRel)
	linesB, _ := runOnce("session_full.jsonl", fullRel)

	// Determinism: byte-identical JSONL output across repeated runs.
	if len(linesA) != len(linesB) {
		t.Fatalf("line count mismatch across runs: %d vs %d", len(linesA), len(linesB))
	}
	for i := range linesA {
		if !bytes.Equal(linesA[i], linesB[i]) {
			t.Fatalf("non-deterministic output at line %d:\n  A: %s\n  B: %s", i, string(linesA[i]), string(linesB[i]))
		}
	}

	var (
		sawReasoning        bool
		sawActionWithOutput bool
		sawCompaction       bool
		sawMetricsFull      bool
		sawStartEndDuration bool
		sawModel            bool
	)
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
			if a.ActionID != "" && a.Name != "" && a.Executor != nil && *a.Executor == "environment" && len(a.Output) > 0 {
				sawActionWithOutput = true
			}
		}
		if s.Compaction != nil && s.Compaction.Summary != nil {
			sawCompaction = true
		}
		if s.Model != nil && s.Model.Name != nil && *s.Model.Name != "" {
			sawModel = true
		}
		if s.StartTime != nil && s.EndTime != nil && s.Metrics != nil && s.Metrics.DurationMS != nil && *s.Metrics.DurationMS >= 0 {
			sawStartEndDuration = true
		}
		if s.Metrics != nil &&
			s.Metrics.InputTokens != nil && *s.Metrics.InputTokens == 1000 &&
			s.Metrics.OutputTokens != nil && *s.Metrics.OutputTokens == 120 &&
			s.Metrics.CacheReadTokens != nil && *s.Metrics.CacheReadTokens == 250 &&
			s.Metrics.CacheWriteTokens != nil && *s.Metrics.CacheWriteTokens == 50 &&
			s.Metrics.ReasoningTokens != nil && *s.Metrics.ReasoningTokens == 40 &&
			s.Metrics.CostUSD != nil && *s.Metrics.CostUSD > 0 {
			sawMetricsFull = true
		}
	}
	if !sawReasoning {
		t.Error("expected reasoning ContentPart in muse-code-2 output")
	}
	if !sawActionWithOutput {
		t.Error("expected colocated Action with Output in muse-code-2 output")
	}
	if !sawCompaction {
		t.Error("expected Step.Compaction populated in muse-code-2 output")
	}
	if !sawModel {
		t.Error("expected Step.Model populated in muse-code-2 output")
	}
	if !sawStartEndDuration {
		t.Error("expected Step.StartTime, Step.EndTime, and Step.Metrics.DurationMS populated in muse-code-2 output")
	}
	if !sawMetricsFull {
		t.Error("expected Step.Metrics with inclusive input/output, cache_read, cache_write, reasoning, and cost_usd")
	}

	validateV2StreamAndNDJSON(t, linesA, "1.4.25-R9361.1")

	for _, fx := range []struct {
		name    string
		relPath string
	}{
		{
			name:    "session_replay_and_versions.jsonl",
			relPath: ".local/share/muse/sessions/2026/11/29/00000002-0000-4000-8000-000000000002/session.jsonl",
		},
		{
			name:    "subagent_observer.jsonl",
			relPath: ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/observers/00000003-0000-4000-8000-000000000003/session.jsonl",
		},
	} {
		t.Run("stream_"+fx.name, func(t *testing.T) {
			lines, _ := runOnce(fx.name, fx.relPath)
			validateV2StreamAndNDJSON(t, lines, "1.4.25-R9361.1")
		})
	}
}

func TestMuseCodeV2_ResumedJSONLDeltaOffset(t *testing.T) {
	raw := readTestdata(t, "session_full.jsonl")
	// Skip the initial metadata line (line 1) to simulate a resumed mid-file
	// delta slice starting at baseOffset > 0 without a session header at byte 0.
	firstNL := bytes.IndexByte(raw, '\n')
	if firstNL < 0 {
		t.Fatal("session_full.jsonl missing newline")
	}
	completeDelta := raw[firstNL+1:]
	if len(completeDelta) == 0 || completeDelta[len(completeDelta)-1] != '\n' {
		t.Fatal("expected newline-terminated delta slice")
	}
	partialTrailing := []byte(`{"schema_version":1,"id":"partial-incomplete`)
	spooledBytes := append(append([]byte(nil), completeDelta...), partialTrailing...)

	const baseOffset int64 = 4096
	endOffset := baseOffset + int64(len(spooledBytes))
	relPath := ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/session.jsonl"

	spoolPath := filepath.Join(t.TempDir(), "resumed_delta.jsonl")
	if err := os.WriteFile(spoolPath, spooledBytes, 0o600); err != nil {
		t.Fatalf("write spool file: %v", err)
	}

	openDelta := func(t *testing.T) (convert.File, *convert.SeekableLineTracker, *os.File) {
		t.Helper()
		f, tracker, fh, err := convert.OpenSpooledFile(convert.SpooledFileSpec{
			NativeRelativePath: relPath,
			Path:               spoolPath,
			Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
			Generation:         0,
			Size:               int64(len(spooledBytes)),
			EndOffset:          endOffset,
			FileOffsetBase:     baseOffset,
		})
		if err != nil {
			t.Fatalf("OpenSpooledFile: %v", err)
		}
		return f, tracker, fh
	}

	ctx := context.Background()

	// Run v2 on the resumed mid-file delta slice.
	fV2, trackerV2, fhV2 := openDelta(t)
	defer func() { _ = fhV2.Close() }()

	var v2Lines [][]byte
	var v2Usage [][]byte
	if err := musecode.NewV2().Convert(ctx, convert.Input{
		Files:          []convert.File{fV2},
		HarnessVersion: "1.4.25",
		RunID:          "run-muse-resumed",
		AgentID:        "agent-muse-resumed",
	}, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		v2Lines = append(v2Lines, b)
		if rec.Type == convert.RecordTypeUsage {
			v2Usage = append(v2Usage, b)
		}
		return nil
	}); err != nil {
		t.Fatalf("muse-code-2 resumed Convert: %v", err)
	}

	wantParsedOffset := baseOffset + int64(len(completeDelta))
	if got := trackerV2.ParsedOffset(); got != wantParsedOffset {
		t.Fatalf("v2 ParsedOffset = %d, want %d (baseOffset %d + completeDelta %d, excluding partial trailing line)",
			got, wantParsedOffset, baseOffset, len(completeDelta))
	}

	// Verify Tier A usage_record parity with muse-code-1 on the exact same resumed slice.
	fV1, trackerV1, fhV1 := openDelta(t)
	defer func() { _ = fhV1.Close() }()

	var v1Usage [][]byte
	if err := musecode.New().Convert(ctx, convert.Input{
		Files:          []convert.File{fV1},
		HarnessVersion: "1.4.25",
		RunID:          "run-muse-resumed",
		AgentID:        "agent-muse-resumed",
	}, func(rec convert.Record) error {
		if rec.Type != convert.RecordTypeUsage {
			return nil
		}
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		v1Usage = append(v1Usage, b)
		return nil
	}); err != nil {
		t.Fatalf("muse-code-1 resumed Convert: %v", err)
	}

	if trackerV1.ParsedOffset() != wantParsedOffset {
		t.Fatalf("v1 ParsedOffset = %d, want %d", trackerV1.ParsedOffset(), wantParsedOffset)
	}
	if len(v1Usage) == 0 || len(v1Usage) != len(v2Usage) {
		t.Fatalf("resumed usage count mismatch: v1=%d, v2=%d", len(v1Usage), len(v2Usage))
	}
	for i := range v1Usage {
		if !bytes.Equal(v1Usage[i], v2Usage[i]) {
			t.Fatalf("resumed usage_record[%d] differs between v1 and v2:\n  v1: %s\n  v2: %s",
				i, string(v1Usage[i]), string(v2Usage[i]))
		}
	}

	// Validate the assembled v2.0 NDJSON stream from the resumed delta slice.
	validateV2StreamAndNDJSON(t, v2Lines, "1.4.25")
}
