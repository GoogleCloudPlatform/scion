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

package opencode_test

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
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/opencode"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

func loadOpenCodeFixtureFile(t *testing.T, fixtureName string) convert.File {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", fixtureName))
	if err != nil {
		t.Fatalf("read testdata/%s: %v", fixtureName, err)
	}
	return convert.File{
		NativeRelativePath: ".local/share/opencode/opencode.db",
		Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
		SnapshotMethod:     opencode.SnapshotMethodAllowlistCopy,
		Generation:         0,
		Size:               int64(len(b)),
		Reader:             bytes.NewReader(b),
	}
}

func TestOpenCodeV2_RegistryRegistration(t *testing.T) {
	c1, ok := convert.Lookup("opencode", "")
	if !ok || c1.ParserVersion() != "opencode-1" || c1.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV18 {
		t.Fatalf("Lookup(opencode, \"\") = (%v, %v), want opencode-1/ATIF-v1.8", c1, ok)
	}
	c2, ok := convert.Lookup("opencode", "opencode-2")
	if !ok || c2.ParserVersion() != "opencode-2" || c2.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV20 {
		t.Fatalf("Lookup(opencode, opencode-2) = (%v, %v), want opencode-2/ATIF-v2.0", c2, ok)
	}
	c2ByVer, ok := convert.LookupForATIFVersion("opencode", telemetrycontract.ATIFSchemaVersionV20)
	if !ok || c2ByVer.ParserVersion() != "opencode-2" {
		t.Fatalf("LookupForATIFVersion(opencode, ATIF-v2.0) = (%v, %v), want opencode-2", c2ByVer, ok)
	}
}

func TestOpenCodeV2_TierAUsageParityWithV1(t *testing.T) {
	fixtures := []string{
		"anthropic_session.db",
		"vertex_ai_session.db",
		"fork_and_subagent.db",
		"resumed_gen0.db",
		"resumed_gen1.db",
	}

	ctx := context.Background()
	for _, name := range fixtures {
		t.Run(name, func(t *testing.T) {
			var v1UsageLines [][]byte
			if err := opencode.New().Convert(ctx, convert.Input{
				Files:          []convert.File{loadOpenCodeFixtureFile(t, name)},
				WorkDir:        t.TempDir(),
				HarnessVersion: "2.5.0",
				RunID:          "run-oc-parity",
				AgentID:        "agent-oc-parity",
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
				t.Fatalf("opencode-1 Convert(%s): %v", name, err)
			}

			var v2UsageLines [][]byte
			if err := opencode.NewV2().Convert(ctx, convert.Input{
				Files:          []convert.File{loadOpenCodeFixtureFile(t, name)},
				WorkDir:        t.TempDir(),
				HarnessVersion: "2.5.0",
				RunID:          "run-oc-parity",
				AgentID:        "agent-oc-parity",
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
				t.Fatalf("opencode-2 Convert(%s): %v", name, err)
			}

			if len(v1UsageLines) == 0 {
				t.Fatalf("expected non-empty usage_record lines from opencode-1 on %s", name)
			}
			if len(v1UsageLines) != len(v2UsageLines) {
				t.Fatalf("%s usage_record count mismatch: opencode-1=%d, opencode-2=%d", name, len(v1UsageLines), len(v2UsageLines))
			}
			for i := range v1UsageLines {
				if !bytes.Equal(v1UsageLines[i], v2UsageLines[i]) {
					t.Fatalf("%s usage_record[%d] differs between opencode-1 and opencode-2:\n  v1: %s\n  v2: %s",
						name, i, string(v1UsageLines[i]), string(v2UsageLines[i]))
				}
			}
		})
	}
}

func TestOpenCodeV2_NativeFidelityDeterminismAndSchemaValidation(t *testing.T) {
	ctx := context.Background()
	c2 := opencode.NewV2()

	runOnce := func(fixtureName string) ([][]byte, []convert.Record) {
		var lines [][]byte
		var recs []convert.Record
		if err := c2.Convert(ctx, convert.Input{
			Files:          []convert.File{loadOpenCodeFixtureFile(t, fixtureName)},
			WorkDir:        t.TempDir(),
			HarnessVersion: "2.5.0",
			RunID:          "run-oc-v2",
			AgentID:        "agent-oc-v2",
		}, func(rec convert.Record) error {
			b, err := convert.MarshalRecord(rec)
			if err != nil {
				return err
			}
			lines = append(lines, b)
			recs = append(recs, rec)
			return nil
		}); err != nil {
			t.Fatalf("opencode-2 Convert(%s): %v", fixtureName, err)
		}
		return lines, recs
	}

	linesA, recsA := runOnce("anthropic_session.db")
	linesB, _ := runOnce("anthropic_session.db")

	// Determinism: byte-identical JSONL output across repeated runs (distinct WorkDirs).
	if len(linesA) != len(linesB) {
		t.Fatalf("line count mismatch across runs: %d vs %d", len(linesA), len(linesB))
	}
	for i := range linesA {
		if !bytes.Equal(linesA[i], linesB[i]) {
			t.Fatalf("non-deterministic output at line %d:\n  A: %s\n  B: %s", i, string(linesA[i]), string(linesB[i]))
		}
		if strings.Contains(string(linesA[i]), "CANARY_ANTHROPIC_SIG_DO_NOT_EMIT") {
			t.Fatalf("reasoning signature canary leaked in line %d", i)
		}
	}

	// Verify native v2 fidelity on anthropic_session.db.
	var (
		sawReasoning        bool
		sawCompletedAction  bool
		sawErroredAction    bool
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
			if a.ActionID != "" && a.Name != "" && a.Executor != nil && *a.Executor == "environment" {
				if a.Errored != nil && *a.Errored && a.Error != nil && a.Error.Message != nil && *a.Error.Message != "" {
					sawErroredAction = true
				} else if len(a.Output) > 0 {
					sawCompletedAction = true
				}
			}
		}
		if s.Model != nil && s.Model.Name != nil && *s.Model.Name != "" {
			sawModel = true
		}
		if s.StartTime != nil && s.EndTime != nil && s.Metrics != nil && s.Metrics.DurationMS != nil && *s.Metrics.DurationMS > 0 {
			sawStartEndDuration = true
		}
		if s.Metrics != nil &&
			s.Metrics.InputTokens != nil && *s.Metrics.InputTokens == 150 && // 110 + 25 + 15 inclusive
			s.Metrics.OutputTokens != nil && *s.Metrics.OutputTokens == 45 && // 35 + 10 inclusive
			s.Metrics.CacheReadTokens != nil && *s.Metrics.CacheReadTokens == 25 &&
			s.Metrics.CacheWriteTokens != nil && *s.Metrics.CacheWriteTokens == 15 &&
			s.Metrics.ReasoningTokens != nil && *s.Metrics.ReasoningTokens == 10 &&
			s.Metrics.CostUSD != nil && *s.Metrics.CostUSD > 0 {
			sawMetricsFull = true
		}
	}
	if !sawReasoning {
		t.Error("expected reasoning ContentPart in opencode-2 output")
	}
	if !sawCompletedAction {
		t.Error("expected completed colocated Action with output in opencode-2 output")
	}
	if !sawErroredAction {
		t.Error("expected errored colocated Action with ErrorInfo in opencode-2 output")
	}
	if !sawModel {
		t.Error("expected Step.Model populated in opencode-2 output")
	}
	if !sawStartEndDuration {
		t.Error("expected Step.StartTime, Step.EndTime, and Step.Metrics.DurationMS populated in opencode-2 output")
	}
	if !sawMetricsFull {
		t.Error("expected Step.Metrics with inclusive input/output, cache_read, cache_write, reasoning, and cost_usd")
	}

	// Validate all 5 fixtures end-to-end through convjob stream.Parser + BuildAndValidateATIFV2ToHandle + ValidateTrajectoriesStream.
	for _, fixtureName := range []string{
		"anthropic_session.db",
		"vertex_ai_session.db",
		"fork_and_subagent.db",
		"resumed_gen0.db",
		"resumed_gen1.db",
	} {
		t.Run("stream_"+fixtureName, func(t *testing.T) {
			lines, _ := runOnce(fixtureName)

			res, err := stream.VerifyConverterStream(lines, stream.VerifyOptions{
				Harness:           opencode.HarnessName,
				ParserVersion:     opencode.ParserVersionV2,
				ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
			})
			if err != nil {
				t.Fatalf("VerifyConverterStream(%s): %v", fixtureName, err)
			}
			if res.DroppedLines != 0 || res.DroppedSteps != 0 || len(res.ATIFErrors) != 0 || len(res.MissingMetaSessions) != 0 {
				t.Fatalf("unexpected stream verification issues for %s: %+v", fixtureName, res)
			}
			if res.ATIFTrajectories == 0 {
				t.Fatalf("expected >=1 ATIF-v2.0 trajectory for %s", fixtureName)
			}

			workDir := t.TempDir()
			parser, err := stream.NewParser(opencode.HarnessName, workDir, filepath.Join(workDir, "usage.jsonl"), 0, 0, 0)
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
			ordered := stream.OrderSessions(parsed.Sessions, opencode.HarnessName, "2.5.0")
			attr := l1.RunAttribution{
				HubID:         "hub-test",
				OriginHubID:   "hub-test",
				ProjectID:     "proj-test",
				AgentID:       "agent-oc-v2",
				RunID:         "run-oc-v2",
				Harness:       opencode.HarnessName,
				HarnessConfig: opencode.HarnessName,
				Template:      "default",
			}
			for _, sa := range ordered {
				if !sa.ShouldEmitATIF() {
					continue
				}
				var gzBuf1, gzBuf2 bytes.Buffer
				if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, opencode.ParserVersionV2, &gzBuf1); err != nil {
					t.Fatalf("BuildAndValidateATIFV2ToHandle(1) for %s: %v", sa.Meta.SessionID, err)
				}
				if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, opencode.ParserVersionV2, &gzBuf2); err != nil {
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
					t.Fatalf("ValidateTrajectoriesStream failed for %s (%s): %v\nndjson:\n%s",
						fixtureName, sa.Meta.SessionID, err, string(ndjson))
				}
			}
		})
	}
}

func TestOpenCodeV2_GenerationFallback(t *testing.T) {
	goodBytes, err := os.ReadFile(filepath.Join("testdata", "resumed_gen0.db"))
	if err != nil {
		t.Fatalf("read resumed_gen0.db: %v", err)
	}
	corruptBytes := []byte("not a sqlite file")

	var lines [][]byte
	if err := opencode.NewV2().Convert(context.Background(), convert.Input{
		Files: []convert.File{
			{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     opencode.SnapshotMethodAllowlistCopy,
				Generation:         1,
				Size:               int64(len(corruptBytes)),
				Reader:             bytes.NewReader(corruptBytes),
			},
			{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     opencode.SnapshotMethodAllowlistCopy,
				Generation:         0,
				Size:               int64(len(goodBytes)),
				Reader:             bytes.NewReader(goodBytes),
			},
		},
		WorkDir:        t.TempDir(),
		HarnessVersion: "2.5.0",
	}, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		lines = append(lines, b)
		return nil
	}); err != nil {
		t.Fatalf("Convert with generation fallback: %v", err)
	}

	res, err := stream.VerifyConverterStream(lines, stream.VerifyOptions{
		Harness:           opencode.HarnessName,
		ParserVersion:     opencode.ParserVersionV2,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
	})
	if err != nil {
		t.Fatalf("VerifyConverterStream: %v", err)
	}
	if res.ATIFTrajectories == 0 || len(res.ATIFErrors) != 0 {
		t.Fatalf("expected clean fallback trajectory, got %+v", res)
	}
}

func TestOpenCodeV2_ForkCopiedContextAndSubagentProvenance(t *testing.T) {
	ctx := context.Background()
	var lines [][]byte
	stepsBySess := make(map[string][]*atifv2.Step)

	if err := opencode.NewV2().Convert(ctx, convert.Input{
		Files:          []convert.File{loadOpenCodeFixtureFile(t, "fork_and_subagent.db")},
		WorkDir:        t.TempDir(),
		HarnessVersion: "2.5.0",
		RunID:          "run-fork-subagent",
		AgentID:        "agent-fork-subagent",
	}, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		lines = append(lines, b)
		if rec.Type == convert.RecordTypeATIFV2Step && rec.ATIFV2Step != nil {
			stepsBySess[rec.SessionID] = append(stepsBySess[rec.SessionID], rec.ATIFV2Step)
		}
		return nil
	}); err != nil {
		t.Fatalf("opencode-2 Convert(fork_and_subagent.db): %v", err)
	}

	// 1. Origin session: subagent tool action + synthetic subagent completion metadata.
	originSteps := stepsBySess["ses_origin"]
	if len(originSteps) != 3 {
		t.Fatalf("ses_origin step count = %d, want 3", len(originSteps))
	}
	subToolStep := originSteps[1]
	if len(subToolStep.Actions) != 1 || subToolStep.Actions[0].Canonical == nil ||
		subToolStep.Actions[0].Canonical.Type != "subagent" ||
		subToolStep.Actions[0].Canonical.Subagent == nil ||
		subToolStep.Actions[0].Canonical.Subagent.TrajectoryID == nil ||
		*subToolStep.Actions[0].Canonical.Subagent.TrajectoryID != "ses_child" {
		t.Fatalf("expected canonical subagent trajectory_id=ses_child on ses_origin step 2, got %+v", subToolStep.Actions)
	}
	subSynthStep := originSteps[2]
	if _, reserved := subSynthStep.Extensions["io.scion.trajectory"]; reserved {
		t.Fatal("step extensions must never use reserved io.scion.trajectory namespace")
	}
	subExt := subSynthStep.Extensions["io.scion.opencode"]
	if subExt == nil || subExt["source"] != "subagent" || subExt["child_session_id"] != "ses_child" ||
		subExt["agent"] != "General" || subExt["state"] != "completed" {
		t.Fatalf("expected subagent provenance in io.scion.opencode extension, got %+v", subSynthStep.Extensions)
	}

	// 2. First-hop fork (ses_fork1): copied steps + fork notice carry origin lineage; post-fork steps do not.
	fork1Steps := stepsBySess["ses_fork1"]
	if len(fork1Steps) < 5 {
		t.Fatalf("ses_fork1 step count = %d, want >= 5", len(fork1Steps))
	}
	for _, idx := range []int{0, 1} {
		st := fork1Steps[idx]
		if st.OriginalTrajectoryID == nil || *st.OriginalTrajectoryID != "ses_origin" {
			t.Fatalf("ses_fork1 copied step[%d] OriginalTrajectoryID = %v, want ses_origin", idx, st.OriginalTrajectoryID)
		}
		if st.OriginalTrajectoryReason == nil || *st.OriginalTrajectoryReason != "fork" {
			t.Fatalf("ses_fork1 copied step[%d] OriginalTrajectoryReason = %v, want fork", idx, st.OriginalTrajectoryReason)
		}
		ext := st.Extensions["io.scion.opencode"]
		if ext == nil || ext["is_copied_context"] != true {
			t.Fatalf("ses_fork1 copied step[%d] missing is_copied_context=true in io.scion.opencode: %+v", idx, st.Extensions)
		}
		if st.Metrics != nil {
			t.Fatalf("ses_fork1 copied step[%d] must omit Metrics, got %+v", idx, st.Metrics)
		}
	}
	forkNotice := fork1Steps[2]
	if forkNotice.Source != "system" ||
		forkNotice.OriginalTrajectoryID == nil || *forkNotice.OriginalTrajectoryID != "ses_origin" ||
		forkNotice.OriginalTrajectoryReason == nil || *forkNotice.OriginalTrajectoryReason != "fork" {
		t.Fatalf("ses_fork1 fork notice missing origin lineage: %+v", forkNotice)
	}
	fnExt := forkNotice.Extensions["io.scion.opencode"]
	if fnExt == nil || fnExt["is_copied_context"] != true || fnExt["fork_notice"] != true {
		t.Fatalf("ses_fork1 fork notice missing is_copied_context/fork_notice markers: %+v", forkNotice.Extensions)
	}
	// Native post-fork steps must NOT carry copied-context provenance.
	for _, idx := range []int{3, 4} {
		st := fork1Steps[idx]
		if st.OriginalTrajectoryID != nil || st.OriginalTrajectoryReason != nil {
			t.Fatalf("ses_fork1 post-fork step[%d] unexpectedly has OriginalTrajectory lineage: %+v", idx, st)
		}
		if ext := st.Extensions["io.scion.opencode"]; ext != nil && ext["is_copied_context"] == true {
			t.Fatalf("ses_fork1 post-fork step[%d] unexpectedly marked is_copied_context: %+v", idx, st.Extensions)
		}
	}
	if fork1Steps[4].Metrics == nil || fork1Steps[4].Metrics.InputTokens == nil {
		t.Fatalf("ses_fork1 post-fork assistant step must carry Metrics, got %+v", fork1Steps[4].Metrics)
	}

	// 3. Second-hop fork (ses_fork2): copied steps reference ses_fork1.
	fork2Steps := stepsBySess["ses_fork2"]
	if len(fork2Steps) == 0 {
		t.Fatal("expected steps for ses_fork2")
	}
	if fork2Steps[0].OriginalTrajectoryID == nil || *fork2Steps[0].OriginalTrajectoryID != "ses_fork1" ||
		fork2Steps[0].OriginalTrajectoryReason == nil || *fork2Steps[0].OriginalTrajectoryReason != "fork" {
		t.Fatalf("ses_fork2 copied step[0] lineage = (%v, %v), want (ses_fork1, fork)",
			fork2Steps[0].OriginalTrajectoryID, fork2Steps[0].OriginalTrajectoryReason)
	}

	// 4. Full convjob stream + ATIF-v2.0 NDJSON validation across all sessions.
	workDir := t.TempDir()
	parser, err := stream.NewParser(opencode.HarnessName, workDir, filepath.Join(workDir, "usage.jsonl"), 0, 0, 0)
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
	attr := l1.RunAttribution{
		HubID:         "hub-test",
		OriginHubID:   "hub-test",
		ProjectID:     "proj-test",
		AgentID:       "agent-fork-subagent",
		RunID:         "run-fork-subagent",
		Harness:       opencode.HarnessName,
		HarnessConfig: opencode.HarnessName,
		Template:      "default",
	}
	for _, sa := range stream.OrderSessions(parsed.Sessions, opencode.HarnessName, "2.5.0") {
		if !sa.ShouldEmitATIF() {
			continue
		}
		var gzBuf bytes.Buffer
		if _, _, err := stream.BuildAndValidateATIFV2ToHandle(sa, attr, opencode.ParserVersionV2, &gzBuf); err != nil {
			t.Fatalf("BuildAndValidateATIFV2ToHandle(%s): %v", sa.Meta.SessionID, err)
		}
		gzr, err := gzip.NewReader(bytes.NewReader(gzBuf.Bytes()))
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		ndjson, err := io.ReadAll(gzr)
		_ = gzr.Close()
		if err != nil {
			t.Fatalf("decompress .atif.jsonl.gz: %v", err)
		}
		if err := atifv2.ValidateTrajectoriesStream(bytes.NewReader(ndjson)); err != nil {
			t.Fatalf("ValidateTrajectoriesStream(%s): %v\n%s", sa.Meta.SessionID, err, string(ndjson))
		}
	}
}
