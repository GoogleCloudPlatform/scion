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
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"
)

var updateGolden = flag.Bool("update-golden", false, "update checked-in golden fixture files")

func loadFixtureFiles(t *testing.T) []convert.File {
	t.Helper()
	specs := []struct {
		relPath  string
		diskPath string
	}{
		{
			relPath:  ".claude/projects/-workspace/sess-alpha.jsonl",
			diskPath: filepath.Join("testdata", "sess-alpha.jsonl"),
		},
		{
			relPath:  ".claude/projects/-workspace/sess-alpha/subagents/agent-sub01.jsonl",
			diskPath: filepath.Join("testdata", "sess-alpha", "subagents", "agent-sub01.jsonl"),
		},
		{
			relPath:  ".claude/projects/-workspace/sess-beta.jsonl",
			diskPath: filepath.Join("testdata", "sess-beta.jsonl"),
		},
	}

	files := make([]convert.File, 0, len(specs))
	for _, s := range specs {
		data, err := os.ReadFile(s.diskPath)
		if err != nil {
			t.Fatalf("read fixture %s: %v", s.diskPath, err)
		}
		files = append(files, convert.File{
			NativeRelativePath: s.relPath,
			Generation:         0,
			Reader:             bytes.NewReader(data),
			EndOffset:          int64(len(data)),
		})
	}
	return files
}

func runConvert(t *testing.T, files []convert.File, harnessVersion string) []convert.Record {
	t.Helper()
	conv := claude.New()
	var records []convert.Record
	err := conv.Convert(context.Background(), convert.Input{
		Files:          files,
		HarnessVersion: harnessVersion,
		RunID:          "run-fixture-1",
		AgentID:        "agent-fixture-1",
	}, func(r convert.Record) error {
		records = append(records, r)
		return nil
	})
	if err != nil {
		t.Fatalf("Convert failed: %v", err)
	}
	return records
}

func TestClaudeConverter_GoldenFixtures(t *testing.T) {
	records := runConvert(t, loadFixtureFiles(t), "2.1.296")

	// Validate every usage_record and atif_step against normlib + ATIF-v1.8 JSON Schema.
	var usageBuf bytes.Buffer
	prevStepBySession := map[string]int{}
	for _, r := range records {
		switch r.Type {
		case convert.RecordTypeUsage:
			if r.Usage == nil {
				t.Fatal("nil Usage on usage_record")
			}
			lineBytes, err := json.Marshal(r.Usage)
			if err != nil {
				t.Fatalf("marshal usage_record: %v", err)
			}
			if _, _, err := telemetrycontract.ValidateUsageRecordLine(lineBytes, "claude"); err != nil {
				t.Fatalf("ValidateUsageRecordLine failed: %v\nline: %s", err, lineBytes)
			}
			usageBuf.Write(lineBytes)
			usageBuf.WriteByte('\n')
		case convert.RecordTypeATIFStep:
			if r.ATIFStep == nil {
				t.Fatal("nil ATIFStep on atif_step")
			}
			stepBytes, err := atifv18.EncodeStep(r.ATIFStep)
			if err != nil {
				t.Fatalf("encode atif_step: %v", err)
			}
			if err := atifv18.ValidateStepJSON(stepBytes); err != nil {
				t.Fatalf("ValidateStepJSON failed for session %s step %d: %v", r.SessionID, r.ATIFStep.StepID, err)
			}
			prev := prevStepBySession[r.SessionID]
			if _, err := telemetrycontract.ValidateATIFStep(stepBytes, prev); err != nil {
				t.Fatalf("ValidateATIFStep failed for session %s step %d: %v\nstep: %s", r.SessionID, r.ATIFStep.StepID, err, stepBytes)
			}
			prevStepBySession[r.SessionID] = r.ATIFStep.StepID
		}
	}

	// Compare usage_records against golden file.
	usageGoldenPath := filepath.Join("testdata", "usage_records.golden.jsonl")
	if *updateGolden {
		if err := os.WriteFile(usageGoldenPath, usageBuf.Bytes(), 0o644); err != nil {
			t.Fatalf("write usage golden: %v", err)
		}
	} else {
		want, err := os.ReadFile(usageGoldenPath)
		if err != nil {
			t.Fatalf("read usage golden %s (run with -update-golden to generate): %v", usageGoldenPath, err)
		}
		if !bytes.Equal(usageBuf.Bytes(), want) {
			t.Fatalf("usage_records mismatch:\ngot:\n%s\nwant:\n%s", usageBuf.String(), string(want))
		}
	}

	// Assemble full ATIF-v1.8 trajectories (with embedded subagents) and validate + compare goldens.
	trajs, err := claude.BuildTrajectories(records)
	if err != nil {
		t.Fatalf("BuildTrajectories failed: %v", err)
	}
	if len(trajs) != 2 {
		t.Fatalf("got %d parent trajectories, want 2 (sess-alpha + sess-beta)", len(trajs))
	}

	for _, traj := range trajs {
		if err := atifv18.ValidateTrajectory(traj); err != nil {
			t.Fatalf("ValidateTrajectory failed for %v: %v", traj.SessionID, err)
		}
		pretty, err := atifv18.EncodeTrajectoryIndent(traj)
		if err != nil {
			t.Fatalf("encode trajectory: %v", err)
		}
		pretty = append(pretty, '\n')
		if err := atifv18.ValidateTrajectoryJSON(pretty); err != nil {
			t.Fatalf("ValidateTrajectoryJSON failed: %v", err)
		}

		sid := *traj.SessionID
		goldenPath := filepath.Join("testdata", sid+".atif.json")
		if *updateGolden {
			if err := os.WriteFile(goldenPath, pretty, 0o644); err != nil {
				t.Fatalf("write ATIF golden %s: %v", goldenPath, err)
			}
		} else {
			want, err := os.ReadFile(goldenPath)
			if err != nil {
				t.Fatalf("read ATIF golden %s (run with -update-golden to generate): %v", goldenPath, err)
			}
			if !bytes.Equal(pretty, want) {
				t.Fatalf("ATIF golden mismatch for %s:\ngot:\n%s\nwant:\n%s", sid, pretty, want)
			}
		}
	}
}

func TestClaudeConverter_Determinism(t *testing.T) {
	files1 := loadFixtureFiles(t)
	files2 := loadFixtureFiles(t)
	// Reverse input file order on run 2 to prove ordering independence.
	for i, j := 0, len(files2)-1; i < j; i, j = i+1, j-1 {
		files2[i], files2[j] = files2[j], files2[i]
	}

	recs1 := runConvert(t, files1, "2.1.296")
	recs2 := runConvert(t, files2, "2.1.296")

	b1, err := json.Marshal(recs1)
	if err != nil {
		t.Fatalf("marshal run 1: %v", err)
	}
	b2, err := json.Marshal(recs2)
	if err != nil {
		t.Fatalf("marshal run 2: %v", err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("AC1 determinism violation: two runs produced different bytes")
	}
}

func TestClaudeConverter_NativeRequestIDMatchesTrack1(t *testing.T) {
	records := runConvert(t, loadFixtureFiles(t), "2.1.296")
	rawReqID := "req_01ALPHA001"
	wantHash := telemetrycontract.NativeRequestIDHash(
		telemetrycontract.ClaudeRequestIDScope,
		telemetrycontract.ClaudeRequestIDEvent,
		rawReqID,
	)
	if !strings.HasPrefix(wantHash, "rid1:") {
		t.Fatalf("expected rid1: prefix, got %q", wantHash)
	}
	if got := telemetrycontract.NativeRequestIDHashForHarness("claude", rawReqID); got != wantHash {
		t.Fatalf("NativeRequestIDHashForHarness = %q, want %q", got, wantHash)
	}

	foundStepHash := false
	foundUsageRaw := false
	for _, r := range records {
		if r.Type == convert.RecordTypeUsage && r.Usage != nil && r.Usage.NativeRequestIDRaw == rawReqID {
			foundUsageRaw = true
			// Enriching with Track 1's shared helper yields the exact same rid1:.
			got := telemetrycontract.NativeRequestIDHashForHarness("claude", r.Usage.NativeRequestIDRaw)
			if got != wantHash {
				t.Fatalf("usage_record rid1 = %q, want %q", got, wantHash)
			}
		}
		if r.Type == convert.RecordTypeATIFStep && r.ATIFStep != nil && r.ATIFStep.Metrics != nil {
			if scionMap, ok := r.ATIFStep.Metrics.Extra["scion"].(map[string]any); ok {
				if nid, ok := scionMap["native_request_id"].(string); ok && nid == wantHash {
					foundStepHash = true
				}
			}
		}
	}
	if !foundUsageRaw {
		t.Fatalf("did not find usage_record with native_request_id_raw=%q", rawReqID)
	}
	if !foundStepHash {
		t.Fatalf("did not find ATIF step metrics.extra.scion.native_request_id=%q", wantHash)
	}
}

func TestClaudeConverter_VersionGate(t *testing.T) {
	// Untested harness version forces token_status=unverified on every usage_record.
	records := runConvert(t, loadFixtureFiles(t), "3.0.0-alpha")
	usageCount := 0
	for _, r := range records {
		if r.Type != convert.RecordTypeUsage || r.Usage == nil {
			continue
		}
		usageCount++
		if r.Usage.TokenStatus != telemetrycontract.TokenStatusUnverified {
			t.Fatalf("usage_record %s token_status = %q, want %q for untested harness version",
				r.Usage.DedupeKey, r.Usage.TokenStatus, telemetrycontract.TokenStatusUnverified)
		}
	}
	if usageCount == 0 {
		t.Fatal("expected usage records")
	}
}

// track1Event is a minimal Track 1 usage event shape for parity checks.
type track1Event struct {
	RunID      string
	Model      string
	Calls      int64
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

type modelTotals struct {
	Calls      int64
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// TestClaudeConverter_ParityWithTrack1 verifies that per-(run, model) totals
// produced by the Claude converter match matching Track 1 events.
func TestClaudeConverter_ParityWithTrack1(t *testing.T) {
	const runID = "run-fixture-1"
	records := runConvert(t, loadFixtureFiles(t), "2.1.296")

	// Expected Track 1 events corresponding to the testdata/ fixtures:
	// - sess-alpha msg_01A (max of streaming chunks): sonnet-4-6, in=120 out=45 cr=80 cw=25
	// - sess-alpha msg_02ITER iter 1: opus-4-6, in=80 out=20 cr=10 cw=0
	// - sess-alpha msg_02ITER iter 2: sonnet-4-6, in=120 out=40 cr=30 cw=5
	// - sess-alpha api_error: model="", calls=1 (error, no tokens)
	// - sess-alpha/subagents/agent-sub01: haiku-4-5, in=50 out=12 cr=10 cw=0
	// - sess-beta msg_beta1: sonnet-4-6, in=60 out=18 cr=20 cw=0
	// (<synthetic> and parent-file isSidechain:true are excluded from both tracks)
	track1 := []track1Event{
		{RunID: runID, Model: "claude-sonnet-4-6", Calls: 1, Input: 120, Output: 45, CacheRead: 80, CacheWrite: 25},
		{RunID: runID, Model: "claude-opus-4-6", Calls: 1, Input: 80, Output: 20, CacheRead: 10, CacheWrite: 0},
		{RunID: runID, Model: "claude-sonnet-4-6", Calls: 1, Input: 120, Output: 40, CacheRead: 30, CacheWrite: 5},
		{RunID: runID, Model: "", Calls: 1},
		{RunID: runID, Model: "claude-haiku-4-5", Calls: 1, Input: 50, Output: 12, CacheRead: 10, CacheWrite: 0},
		{RunID: runID, Model: "claude-sonnet-4-6", Calls: 1, Input: 60, Output: 18, CacheRead: 20, CacheWrite: 0},
	}

	type key struct{ runID, model string }
	t1Totals := map[key]modelTotals{}
	for _, ev := range track1 {
		k := key{ev.RunID, ev.Model}
		cur := t1Totals[k]
		cur.Calls += ev.Calls
		cur.Input += ev.Input
		cur.Output += ev.Output
		cur.CacheRead += ev.CacheRead
		cur.CacheWrite += ev.CacheWrite
		t1Totals[k] = cur
	}

	t2Totals := map[key]modelTotals{}
	for _, r := range records {
		if r.Type != convert.RecordTypeUsage || r.Usage == nil {
			continue
		}
		k := key{runID, r.Usage.Model}
		cur := t2Totals[k]
		cur.Calls += r.Usage.Calls
		if r.Usage.Input != nil {
			cur.Input += *r.Usage.Input
		}
		if r.Usage.Output != nil {
			cur.Output += *r.Usage.Output
		}
		if r.Usage.CacheRead != nil {
			cur.CacheRead += *r.Usage.CacheRead
		}
		if r.Usage.CacheWrite != nil {
			cur.CacheWrite += *r.Usage.CacheWrite
		}
		t2Totals[k] = cur
	}

	if len(t2Totals) != len(t1Totals) {
		t.Fatalf("model count mismatch: Track 2 has %d, Track 1 has %d\nT2=%+v\nT1=%+v", len(t2Totals), len(t1Totals), t2Totals, t1Totals)
	}
	for k, want := range t1Totals {
		got, ok := t2Totals[k]
		if !ok {
			t.Fatalf("missing key %+v in Track 2 totals", k)
		}
		if got != want {
			t.Fatalf("parity mismatch for %+v: Track 2 = %+v, Track 1 = %+v", k, got, want)
		}
	}
}
