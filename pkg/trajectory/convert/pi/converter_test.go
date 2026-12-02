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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/pi"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func runConvert(t *testing.T, in convert.Input) []convert.Record {
	t.Helper()
	var recs []convert.Record
	if err := pi.New().Convert(context.Background(), in, func(r convert.Record) error {
		recs = append(recs, r)
		return nil
	}); err != nil {
		t.Fatalf("Convert failed: %v", err)
	}
	return recs
}

func TestPiConverter_GoldenBranchedSession(t *testing.T) {
	raw := loadFixture(t, "session_branched.jsonl")
	recs := runConvert(t, convert.Input{
		HarnessVersion: "1.3.0",
		Files: []convert.File{{
			NativeRelativePath: ".pi/agent/sessions/--workspace--/2026-11-29T18-00-00Z_sess-pi-branched-001.jsonl",
			Generation:         0,
			Reader:             bytes.NewReader(raw),
		}},
	})

	trajs, err := pi.BuildTrajectories(recs)
	if err != nil {
		t.Fatalf("BuildTrajectories: %v", err)
	}
	if len(trajs) != 1 {
		t.Fatalf("trajectories = %d, want 1", len(trajs))
	}

	gotATIF, err := json.MarshalIndent(trajs[0], "", "  ")
	if err != nil {
		t.Fatalf("marshal ATIF: %v", err)
	}
	gotATIF = append(gotATIF, '\n')

	// Confirm the abandoned branch response is excluded from ATIF while
	// remaining in usage_records.
	if bytes.Contains(gotATIF, []byte("Abandoned draft response")) {
		t.Fatalf("ATIF trajectory unexpectedly contains abandoned branch text")
	}
	if bytes.Contains(gotATIF, []byte("Streaming...")) {
		t.Fatalf("ATIF trajectory unexpectedly contains pending placeholder text")
	}

	var usageRecs []telemetrycontract.UsageRecordInput
	var metas []*convert.SessionMeta
	for _, r := range recs {
		switch r.Type {
		case convert.RecordTypeUsage:
			usageRecs = append(usageRecs, *r.Usage)
		case convert.RecordTypeSessionMeta:
			metas = append(metas, r.SessionMeta)
		}
	}

	// Expected usage_records (6 total):
	// 1. e3 (assistant toolUse)
	// 2. e5-abandoned (abandoned branch assistant — MUST still be billed!)
	// 3. e6 (compaction)
	// 4. e7 (branch_summary)
	// 5. e10 (final assistant with responseModel + Unix ms timestamp)
	// 6. e11-err (error assistant with EMPTY_USAGE -> status=error, not_reported)
	if len(usageRecs) != 6 {
		t.Fatalf("usage_records = %d, want 6", len(usageRecs))
	}
	if len(metas) != 1 {
		t.Fatalf("session_meta = %d, want 1", len(metas))
	}
	if got, _ := metas[0].Stats["abandoned_branch_entries_skipped"].(int); got != 1 {
		t.Errorf("abandoned_branch_entries_skipped = %v, want 1 (e5-abandoned)", metas[0].Stats["abandoned_branch_entries_skipped"])
	}

	gotUsage, err := json.MarshalIndent(usageRecs, "", "  ")
	if err != nil {
		t.Fatalf("marshal usage: %v", err)
	}
	gotUsage = append(gotUsage, '\n')

	goldenATIFPath := filepath.Join("testdata", "golden", "session_branched.atif.json")
	goldenUsagePath := filepath.Join("testdata", "golden", "session_branched.usage.json")
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll(filepath.Dir(goldenATIFPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenATIFPath, gotATIF, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenUsagePath, gotUsage, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	wantATIF, err := os.ReadFile(goldenATIFPath)
	if err != nil {
		t.Fatalf("read golden ATIF %s: %v", goldenATIFPath, err)
	}
	if !bytes.Equal(gotATIF, wantATIF) {
		t.Fatalf("ATIF golden mismatch (set UPDATE_GOLDEN=1 to update)\ngot:\n%s\nwant:\n%s", gotATIF, wantATIF)
	}

	wantUsage, err := os.ReadFile(goldenUsagePath)
	if err != nil {
		t.Fatalf("read golden usage %s: %v", goldenUsagePath, err)
	}
	if !bytes.Equal(gotUsage, wantUsage) {
		t.Fatalf("usage golden mismatch (set UPDATE_GOLDEN=1 to update)\ngot:\n%s\nwant:\n%s", gotUsage, wantUsage)
	}

	// Double-check assembled ATIF against Harbor JSON Schema.
	if err := atifv18.ValidateTrajectoryJSON(gotATIF); err != nil {
		t.Fatalf("ValidateTrajectoryJSON failed: %v", err)
	}
}

func TestPiConverter_ForkAndReplayDeduplication(t *testing.T) {
	mainRaw := loadFixture(t, "session_branched.jsonl")
	forkRaw := loadFixture(t, "session_forked.jsonl")

	recs := runConvert(t, convert.Input{
		HarnessVersion: "1.3.0",
		Files: []convert.File{
			{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/2026-11-29T18-00-00Z_sess-pi-branched-001.jsonl",
				Generation:         0,
				Reader:             bytes.NewReader(mainRaw),
			},
			// Replay of generation 1 of the same file -> all 7 usage rows must dedupe.
			{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/2026-11-29T18-00-00Z_sess-pi-branched-001.jsonl",
				Generation:         1,
				Reader:             bytes.NewReader(mainRaw),
			},
			// Forked session copies e3 (deduped) and adds f1 (new).
			{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/2026-11-29T18-00-20Z_sess-pi-forked-002.jsonl",
				Generation:         0,
				Reader:             bytes.NewReader(forkRaw),
			},
		},
	})

	usageCount := 0
	stepsBySess := map[string]int{}
	seenDedupe := map[string]bool{}
	metas := map[string]*convert.SessionMeta{}
	for _, r := range recs {
		switch r.Type {
		case convert.RecordTypeUsage:
			usageCount++
			if seenDedupe[r.Usage.DedupeKey] {
				t.Fatalf("duplicate dedupe_key emitted: %q", r.Usage.DedupeKey)
			}
			seenDedupe[r.Usage.DedupeKey] = true
		case convert.RecordTypeATIFStep:
			stepsBySess[r.SessionID]++
		case convert.RecordTypeSessionMeta:
			if _, dup := metas[r.SessionMeta.SessionID]; dup {
				t.Fatalf("duplicate session_meta for %q", r.SessionMeta.SessionID)
			}
			metas[r.SessionMeta.SessionID] = r.SessionMeta
		}
	}

	// 6 from main + 1 new (f1) from fork = 7 unique usage records.
	if usageCount != 7 {
		t.Fatalf("unique usage_records = %d, want 7", usageCount)
	}
	if len(metas) != 2 {
		t.Fatalf("session_meta count = %d, want 2", len(metas))
	}
	// Generation 1 replayed the same entries for sess-pi-branched-001; ATIF
	// steps must NOT be duplicated across generations (7 steps, not 14).
	if stepsBySess["sess-pi-branched-001"] != 7 {
		t.Errorf("main ATIF step count across gen0+gen1 = %d, want 7 (no replay duplication)", stepsBySess["sess-pi-branched-001"])
	}
	// Forked session has its own session_id and keeps its full active path (3 steps: user e2, agent e3+obs e4, agent f1).
	if stepsBySess["sess-pi-forked-002"] != 3 {
		t.Errorf("fork ATIF step count = %d, want 3", stepsBySess["sess-pi-forked-002"])
	}
	if dupSkipped, _ := metas["sess-pi-branched-001"].Stats["duplicate_usage_skipped"].(int); dupSkipped != 6 {
		t.Errorf("main duplicate_usage_skipped = %v, want 6", metas["sess-pi-branched-001"].Stats["duplicate_usage_skipped"])
	}
	if dupSkipped, _ := metas["sess-pi-forked-002"].Stats["duplicate_usage_skipped"].(int); dupSkipped != 1 {
		t.Errorf("fork duplicate_usage_skipped = %v, want 1", metas["sess-pi-forked-002"].Stats["duplicate_usage_skipped"])
	}
}

// TestPiConverter_ToleranceToolResultUsageAndPending verifies tolerance for
// synthetic/future toolResult entries carrying usage, non-terminal pending
// placeholders, and errorMessage alongside stopReason:"stop" (matching
// scion-bridge.js, which treats only stopReason "error"/"aborted" as errors).
func TestPiConverter_ToleranceToolResultUsageAndPending(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-tol","timestamp":"2026-11-29T18:00:00Z"}`,
		`{"type":"message","id":"t1","parentId":"","timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"toolCall","id":"c1","name":"sub","arguments":{}}],"usage":{"input":100,"output":20,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"toolUse"}}`,
		`{"type":"message","id":"t2","parentId":"t1","timestamp":"2026-11-29T18:00:02Z","message":{"role":"toolResult","toolCallId":"c1","toolName":"sub","content":"ok","usage":{"input":50,"output":10,"cacheRead":0,"cacheWrite":0,"reasoning":0}}}`,
		`{"type":"message","id":"t3-pend","parentId":"t2","timestamp":"2026-11-29T18:00:03Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"Streaming...","stopReason":"pending"}}`,
		`{"type":"message","id":"t4-ok","parentId":"t2","timestamp":"2026-11-29T18:00:04Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"Done.","errorMessage":"transient warning","usage":{"input":80,"output":12,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
	}, "\n") + "\n"

	recs := runConvert(t, convert.Input{
		HarnessVersion: "1.3.0",
		Files: []convert.File{{
			NativeRelativePath: ".pi/agent/sessions/--workspace--/sess-tol.jsonl",
			Reader:             strings.NewReader(raw),
		}},
	})

	var usage []telemetrycontract.UsageRecordInput
	var steps []*atifv18.Step
	for _, r := range recs {
		switch r.Type {
		case convert.RecordTypeUsage:
			usage = append(usage, *r.Usage)
		case convert.RecordTypeATIFStep:
			steps = append(steps, r.ATIFStep)
		}
	}
	if len(usage) != 3 {
		t.Fatalf("usage count = %d, want 3 (t1 + toolResult t2 + t4-ok; t3-pend skipped)", len(usage))
	}
	if usage[2].Status != telemetrycontract.UsageRecordStatusOK {
		t.Errorf("t4-ok with stopReason=stop and non-empty errorMessage got status %q, want ok (matching scion-bridge.js)", usage[2].Status)
	}
	if len(steps) != 2 {
		t.Fatalf("ATIF step count = %d, want 2", len(steps))
	}
}

func buildBranchedOver4MiBSession(activeTurns int) []byte {
	var sb strings.Builder
	sb.WriteString(`{"type":"session","version":3,"id":"sess-big-branch","timestamp":"2026-11-29T18:00:00Z","cwd":"/workspace"}` + "\n")
	sb.WriteString(`{"type":"model_change","id":"mc0","parentId":"","timestamp":"2026-11-29T18:00:01Z","provider":"anthropic","modelId":"claude-sonnet-4-5"}` + "\n")
	sb.WriteString(`{"type":"message","id":"u0","parentId":"mc0","timestamp":"2026-11-29T18:00:02Z","message":{"role":"user","content":"Start task."}}` + "\n")
	// Abandoned branch off u0 (must be billed in usage_records, NEVER emitted in ATIF).
	sb.WriteString(`{"type":"message","id":"abandoned-1","parentId":"u0","timestamp":"2026-11-29T18:00:03Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ABANDONED_SENTINEL_TEXT"}],"usage":{"input":200,"output":25,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}` + "\n")

	pad := strings.Repeat("x", 900)
	prev := "u0"
	for i := 1; i <= activeTurns; i++ {
		id := fmt.Sprintf("a%06d", i)
		fmt.Fprintf(&sb,
			`{"type":"message","id":"%s","parentId":"%s","timestamp":"2026-11-29T18:00:04Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"text","text":"active %d %s"}],"usage":{"input":100,"output":10,"cacheRead":50,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`+"\n",
			id, prev, i, pad,
		)
		prev = id
	}
	return []byte(sb.String())
}

// TestPiConverter_BranchedOver4MiB_Seekable verifies that a branched session
// larger than 4 MiB converted via io.ReadSeeker uses the two-pass active-branch
// path: emits only active steps, excludes abandoned branches from ATIF, records
// abandoned_branch_entries_skipped, and bills all branches in usage_records.
func TestPiConverter_BranchedOver4MiB_Seekable(t *testing.T) {
	const activeTurns = 5000
	data := buildBranchedOver4MiBSession(activeTurns)
	if len(data) <= 4<<20 {
		t.Fatalf("fixture size = %d bytes, want > 4 MiB", len(data))
	}

	recs := runConvert(t, convert.Input{
		HarnessVersion: "1.3.0",
		Files: []convert.File{{
			NativeRelativePath: ".pi/agent/sessions/--workspace--/big-branched.jsonl",
			Reader:             bytes.NewReader(data),
		}},
	})

	var steps, usage int
	var meta *convert.SessionMeta
	for _, r := range recs {
		switch r.Type {
		case convert.RecordTypeATIFStep:
			steps++
			if strings.Contains(r.ATIFStep.Message.Text, "ABANDONED_SENTINEL_TEXT") {
				t.Fatalf("abandoned branch leaked into ATIF step %d", r.ATIFStep.StepID)
			}
		case convert.RecordTypeUsage:
			usage++
		case convert.RecordTypeSessionMeta:
			meta = r.SessionMeta
		}
	}
	if steps != activeTurns+1 {
		t.Fatalf("ATIF steps = %d, want %d (u0 + %d active turns)", steps, activeTurns+1, activeTurns)
	}
	if usage != activeTurns+1 {
		t.Fatalf("usage_records = %d, want %d (abandoned-1 + %d active turns)", usage, activeTurns+1, activeTurns)
	}
	if meta == nil {
		t.Fatal("missing session_meta")
	}
	if skipped, _ := meta.Stats["abandoned_branch_entries_skipped"].(int); skipped != 1 {
		t.Errorf("abandoned_branch_entries_skipped = %v, want 1", meta.Stats["abandoned_branch_entries_skipped"])
	}
	if pe := meta.Stats["parse_error"]; pe != nil {
		t.Errorf("unexpected parse_error on seekable >4MiB branched input: %#v", pe)
	}
}

type readOnlyReader struct{ r io.Reader }

func (ro readOnlyReader) Read(p []byte) (int, error) { return ro.r.Read(p) }

// TestPiConverter_NonSeekableOver4MiB_NeverEmitsAbandonedBranches verifies that
// a non-seekable reader larger than 4 MiB never emits abandoned branches into
// ATIF: it still emits all Tier A usage_records and records a counted parse
// error instead of emitting unverified ATIF steps.
func TestPiConverter_NonSeekableOver4MiB_NeverEmitsAbandonedBranches(t *testing.T) {
	const activeTurns = 5000
	data := buildBranchedOver4MiBSession(activeTurns)
	if len(data) <= 4<<20 {
		t.Fatalf("fixture size = %d bytes, want > 4 MiB", len(data))
	}

	recs := runConvert(t, convert.Input{
		HarnessVersion: "1.3.0",
		Files: []convert.File{{
			NativeRelativePath: ".pi/agent/sessions/--workspace--/big-nonseek.jsonl",
			Reader:             readOnlyReader{r: bytes.NewReader(data)},
		}},
	})

	var steps, usage int
	var meta *convert.SessionMeta
	for _, r := range recs {
		switch r.Type {
		case convert.RecordTypeATIFStep:
			steps++
			if strings.Contains(r.ATIFStep.Message.Text, "ABANDONED_SENTINEL_TEXT") {
				t.Fatalf("abandoned branch leaked into ATIF step %d", r.ATIFStep.StepID)
			}
		case convert.RecordTypeUsage:
			usage++
		case convert.RecordTypeSessionMeta:
			meta = r.SessionMeta
		}
	}
	if steps != 0 {
		t.Fatalf("ATIF steps on non-seekable >4MiB input = %d, want 0 (must not emit unverified/abandoned branches)", steps)
	}
	if usage != activeTurns+1 {
		t.Fatalf("usage_records = %d, want %d (billing must still cover all lines)", usage, activeTurns+1)
	}
	if meta == nil {
		t.Fatal("missing session_meta")
	}
	pe, _ := meta.Stats["parse_error"].(map[string]any)
	if pe == nil || pe["count"] != 1 {
		t.Fatalf("stats.parse_error = %#v, want count=1 for non-seekable >4MiB input", pe)
	}
}

// TestPiConverter_ReplayDedupeBeyond8192Entries proves that exact 16-byte hash
// per-session ATIF replay deduplication does not break past 8,192 entries: a
// 10,000-entry session replayed across Generation 0 and Generation 1 yields
// exactly 10,000 ATIF steps and 10,000 unique usage_records.
func TestPiConverter_ReplayDedupeBeyond8192Entries(t *testing.T) {
	const n = 10_000
	var sb strings.Builder
	sb.WriteString(`{"type":"session","version":3,"id":"sess-replay-10k","timestamp":"2026-11-29T18:00:00Z"}` + "\n")
	prev := ""
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("e%06d", i)
		fmt.Fprintf(&sb,
			`{"type":"message","id":"%s","parentId":"%s","timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"step %d","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`+"\n",
			id, prev, i,
		)
		prev = id
	}
	raw := []byte(sb.String())

	recs := runConvert(t, convert.Input{
		HarnessVersion: "1.3.0",
		Files: []convert.File{
			{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/replay-10k.jsonl",
				Generation:         0,
				Reader:             bytes.NewReader(raw),
			},
			{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/replay-10k.jsonl",
				Generation:         1,
				Reader:             bytes.NewReader(raw),
			},
		},
	})

	var steps, usage int
	var meta *convert.SessionMeta
	for _, r := range recs {
		switch r.Type {
		case convert.RecordTypeATIFStep:
			steps++
		case convert.RecordTypeUsage:
			usage++
		case convert.RecordTypeSessionMeta:
			meta = r.SessionMeta
		}
	}
	if steps != n {
		t.Fatalf("ATIF steps across gen0+gen1 replay = %d, want exact %d", steps, n)
	}
	if usage != n {
		t.Fatalf("usage_records across gen0+gen1 replay = %d, want exact %d", usage, n)
	}
	if meta == nil {
		t.Fatal("missing session_meta")
	}
	// Also test two distinct NativeRelativePaths sharing one session_id so the
	// cross-file replayIDTracker path is exercised past 8,192 entries.
	recsTwoPaths := runConvert(t, convert.Input{
		HarnessVersion: "1.3.0",
		Files: []convert.File{
			{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/replay-10k-a.jsonl",
				Generation:         0,
				Reader:             bytes.NewReader(raw),
			},
			{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/replay-10k-b.jsonl",
				Generation:         0,
				Reader:             bytes.NewReader(raw),
			},
		},
	})
	var twoPathSteps, twoPathUsage int
	for _, r := range recsTwoPaths {
		switch r.Type {
		case convert.RecordTypeATIFStep:
			twoPathSteps++
		case convert.RecordTypeUsage:
			twoPathUsage++
		}
	}
	if twoPathSteps != n || twoPathUsage != n {
		t.Fatalf("two-path same-session replay: steps=%d usage=%d, want exact %d/%d", twoPathSteps, twoPathUsage, n, n)
	}
}

func TestPiConverter_TokenSemanticsAndVersionGate(t *testing.T) {
	// Tests:
	// - reasoning > output is clamped to output
	// - cost.total > 0 -> micros USD
	// - cost.total == 0 -> omitted
	// - untested harness_version (2.0.0) forces token_status=unverified
	// - missing timestamp skips usage and increments stats.parse_error
	// - legacy no-ID fallback dedupe key pi:pos:<sid>:<line>
	raw := strings.Join([]string{
		`{"type":"session","id":"sess-sem","timestamp":"2026-11-29T18:00:00Z"}`,
		`{"type":"message","id":"m1","parentId":"","timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"ok","usage":{"input":100,"output":20,"cacheRead":50,"cacheWrite":10,"reasoning":35,"cost":{"total":0.005}}}}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-11-29T18:00:02Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"no cost","usage":{"input":10,"output":5,"cost":{"total":0}}}}`,
		`{"type":"message","id":"m3-nots","parentId":"m2","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"missing ts","usage":{"input":10,"output":5}}}`,
		`not valid json`,
	}, "\n") + "\n"

	recs := runConvert(t, convert.Input{
		HarnessVersion: "2.0.0", // outside tested 1.3.*
		Files: []convert.File{{
			NativeRelativePath: ".pi/agent/sessions/--workspace--/sess-sem.jsonl",
			Reader:             strings.NewReader(raw),
		}},
	})

	var usage []telemetrycontract.UsageRecordInput
	var meta *convert.SessionMeta
	for _, r := range recs {
		if r.Type == convert.RecordTypeUsage {
			usage = append(usage, *r.Usage)
		}
		if r.Type == convert.RecordTypeSessionMeta {
			meta = r.SessionMeta
		}
	}
	if len(usage) != 2 {
		t.Fatalf("usage count = %d, want 2", len(usage))
	}
	if usage[0].Reasoning == nil || *usage[0].Reasoning != 20 {
		t.Errorf("m1 reasoning = %v, want clamped 20", usage[0].Reasoning)
	}
	if usage[0].ReportedCostMicros == nil || *usage[0].ReportedCostMicros != 5000 {
		t.Errorf("m1 cost micros = %v, want 5000", usage[0].ReportedCostMicros)
	}
	if usage[0].TokenStatus != telemetrycontract.TokenStatusUnverified {
		t.Errorf("m1 token_status = %q, want unverified for 2.0.0", usage[0].TokenStatus)
	}
	if usage[1].ReportedCostMicros != nil {
		t.Errorf("m2 cost micros = %v, want nil for cost=0", usage[1].ReportedCostMicros)
	}
	if meta == nil {
		t.Fatal("missing session_meta")
	}
	pe, _ := meta.Stats["parse_error"].(map[string]any)
	if pe == nil || pe["count"] != 2 {
		t.Errorf("stats.parse_error = %#v, want count=2 (missing ts + malformed JSON)", pe)
	}

	// Legacy no-ID session uses pi:pos:<sid>:<line> fallback.
	legacyRaw := loadFixture(t, "session_legacy_no_ids.jsonl")
	legacyRecs := runConvert(t, convert.Input{
		Files: []convert.File{{
			NativeRelativePath: ".pi/agent/sessions/legacy.jsonl",
			Reader:             bytes.NewReader(legacyRaw),
		}},
	})
	var legacyUsage []telemetrycontract.UsageRecordInput
	for _, r := range legacyRecs {
		if r.Type == convert.RecordTypeUsage {
			legacyUsage = append(legacyUsage, *r.Usage)
		}
	}
	if len(legacyUsage) != 1 {
		t.Fatalf("legacy usage = %d, want 1", len(legacyUsage))
	}
	if !strings.HasPrefix(legacyUsage[0].DedupeKey, "pi:pos:v1:sess-pi-legacy-003:") {
		t.Errorf("legacy dedupe_key = %q, want pi:pos:v1:sess-pi-legacy-003:*", legacyUsage[0].DedupeKey)
	}
}

// TestPiConverter_DedupeKeyInjectivity proves that crafted normal entries
// (id="pos", session_id matching an RFC3339 timestamp, model="3") can never
// collide with the positional fallback dedupe key pi:pos:v1:<sid>:<line>.
func TestPiConverter_DedupeKeyInjectivity(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"session","version":3,"id":"2026-11-29T18:00:01Z","timestamp":"2026-11-29T18:00:00Z"}`,
		`{"type":"message","id":"pos","parentId":null,"timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","model":"3","content":"crafted normal","usage":{"input":10,"output":5}}}`,
		`{"type":"message","timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","model":"3","content":"legacy no-id at line 3","usage":{"input":20,"output":7}}}`,
	}, "\n") + "\n"

	recs := runConvert(t, convert.Input{
		HarnessVersion: "1.3.0",
		Files: []convert.File{{
			NativeRelativePath: ".pi/agent/sessions/--workspace--/injective.jsonl",
			Reader:             strings.NewReader(raw),
		}},
	})

	var keys []string
	for _, r := range recs {
		if r.Type == convert.RecordTypeUsage {
			keys = append(keys, r.Usage.DedupeKey)
		}
	}
	if len(keys) != 2 {
		t.Fatalf("usage_records = %d, want 2 (crafted normal and legacy fallback must not collide): keys=%v", len(keys), keys)
	}
	if keys[0] == keys[1] {
		t.Fatalf("dedupe_key collision: %q == %q", keys[0], keys[1])
	}
}

// TestPiConverter_CrossGenerationAbandonedBranchExcluded verifies that when a
// session undergoes a generation bump followed by tree navigation
// (gen0: A, B, C(parent B); gen1: A, B, C, D(parent B)), the abandoned entry C
// is NEVER leaked into ATIF while still billed in usage_records, and
// abandoned_branch_entries_skipped is counted once (not inflated per generation).
func TestPiConverter_CrossGenerationAbandonedBranchExcluded(t *testing.T) {
	gen0 := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-xgen","timestamp":"2026-11-29T18:00:00Z"}`,
		`{"type":"message","id":"A","parentId":null,"timestamp":"2026-11-29T18:00:01Z","message":{"role":"user","content":"Step A"}}`,
		`{"type":"message","id":"B","parentId":"A","timestamp":"2026-11-29T18:00:02Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"Step B","usage":{"input":100,"output":10,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
		`{"type":"message","id":"C","parentId":"B","timestamp":"2026-11-29T18:00:03Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"Step C-ABANDONED","usage":{"input":110,"output":11,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
	}, "\n") + "\n"

	gen1 := gen0 + `{"type":"message","id":"D","parentId":"B","timestamp":"2026-11-29T18:00:04Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"Step D-ACTIVE","usage":{"input":120,"output":12,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}` + "\n"

	recs := runConvert(t, convert.Input{
		HarnessVersion: "1.3.0",
		Files: []convert.File{
			{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/xgen.jsonl",
				Generation:         0,
				Reader:             strings.NewReader(gen0),
			},
			{
				NativeRelativePath: ".pi/agent/sessions/--workspace--/xgen.jsonl",
				Generation:         1,
				Reader:             strings.NewReader(gen1),
			},
		},
	})

	var stepMsgs []string
	var usageCount int
	var meta *convert.SessionMeta
	for _, r := range recs {
		switch r.Type {
		case convert.RecordTypeATIFStep:
			stepMsgs = append(stepMsgs, r.ATIFStep.Message.Text)
		case convert.RecordTypeUsage:
			usageCount++
		case convert.RecordTypeSessionMeta:
			meta = r.SessionMeta
		}
	}

	// Active path in gen1 is A, B, D (3 steps). C must NOT appear in ATIF.
	if len(stepMsgs) != 3 || stepMsgs[0] != "Step A" || stepMsgs[1] != "Step B" || stepMsgs[2] != "Step D-ACTIVE" {
		t.Fatalf("ATIF steps = %v, want [Step A, Step B, Step D-ACTIVE]", stepMsgs)
	}
	// All 3 model calls (B, C, D) must be billed in usage_records.
	if usageCount != 3 {
		t.Fatalf("usage_records = %d, want 3 (B, C, D)", usageCount)
	}
	if meta == nil {
		t.Fatal("missing session_meta")
	}
	if skipped, _ := meta.Stats["abandoned_branch_entries_skipped"].(int); skipped != 1 {
		t.Errorf("abandoned_branch_entries_skipped = %v, want 1", meta.Stats["abandoned_branch_entries_skipped"])
	}
	if sup, _ := meta.Stats["superseded_generations"].(int); sup != 1 {
		t.Errorf("superseded_generations = %v, want 1", meta.Stats["superseded_generations"])
	}
}

// TestPiConverter_TruncateAndRegrowPreservesSteps verifies that an older
// generation is superseded ONLY when the newest generation has the same
// session_id and is at least as large. Both truncate-and-regrow cases must
// preserve all legitimate ATIF steps:
//   - same session truncated and regrown smaller (gen0 > gen1);
//   - different session written into the same path (even when gen1 >= gen0).
func TestPiConverter_TruncateAndRegrowPreservesSteps(t *testing.T) {
	t.Run("same_session_truncated_smaller", func(t *testing.T) {
		gen0 := strings.Join([]string{
			`{"type":"session","version":3,"id":"sess-trunc","timestamp":"2026-11-29T18:00:00Z"}`,
			`{"type":"message","id":"OLD-A","parentId":null,"timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"OLD-A-CONTENT","usage":{"input":100,"output":10,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
			`{"type":"message","id":"OLD-B","parentId":"OLD-A","timestamp":"2026-11-29T18:00:02Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"OLD-B-CONTENT","usage":{"input":110,"output":11,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
		}, "\n") + "\n"
		gen1 := strings.Join([]string{
			`{"type":"session","version":3,"id":"sess-trunc","timestamp":"2026-11-29T18:01:00Z"}`,
			`{"type":"message","id":"NEW-X","parentId":null,"timestamp":"2026-11-29T18:01:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"NEW-X-CONTENT","usage":{"input":120,"output":12,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
		}, "\n") + "\n"

		recs := runConvert(t, convert.Input{
			HarnessVersion: "1.3.0",
			Files: []convert.File{
				{NativeRelativePath: ".pi/agent/sessions/--workspace--/trunc.jsonl", Generation: 0, Reader: strings.NewReader(gen0)},
				{NativeRelativePath: ".pi/agent/sessions/--workspace--/trunc.jsonl", Generation: 1, Reader: strings.NewReader(gen1)},
			},
		})

		var msgs []string
		var usageCount int
		var meta *convert.SessionMeta
		for _, r := range recs {
			switch r.Type {
			case convert.RecordTypeATIFStep:
				msgs = append(msgs, r.ATIFStep.Message.Text)
			case convert.RecordTypeUsage:
				usageCount++
			case convert.RecordTypeSessionMeta:
				meta = r.SessionMeta
			}
		}
		if len(msgs) != 3 || msgs[0] != "OLD-A-CONTENT" || msgs[1] != "OLD-B-CONTENT" || msgs[2] != "NEW-X-CONTENT" {
			t.Fatalf("ATIF steps = %v, want [OLD-A-CONTENT, OLD-B-CONTENT, NEW-X-CONTENT]", msgs)
		}
		if usageCount != 3 {
			t.Fatalf("usage_records = %d, want 3", usageCount)
		}
		if meta == nil {
			t.Fatal("missing session_meta")
		}
		if sup, _ := meta.Stats["superseded_generations"].(int); sup != 0 {
			t.Errorf("superseded_generations = %v, want 0 (truncated smaller gen1 must not supersede gen0)", meta.Stats["superseded_generations"])
		}
	})

	t.Run("different_session_in_newer_gen", func(t *testing.T) {
		gen0 := strings.Join([]string{
			`{"type":"session","version":3,"id":"sess-old","timestamp":"2026-11-29T18:00:00Z"}`,
			`{"type":"message","id":"OLD-A","parentId":null,"timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"OLD-A","usage":{"input":100,"output":10,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
			`{"type":"message","id":"OLD-B","parentId":"OLD-A","timestamp":"2026-11-29T18:00:02Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"OLD-B","usage":{"input":110,"output":11,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
		}, "\n") + "\n"
		gen1 := strings.Join([]string{
			`{"type":"session","version":3,"id":"sess-new","timestamp":"2026-11-29T18:01:00Z"}`,
			`{"type":"message","id":"NEW-X","parentId":null,"timestamp":"2026-11-29T18:01:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"NEW-X","usage":{"input":120,"output":12,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
			`{"type":"message","id":"NEW-Y","parentId":"NEW-X","timestamp":"2026-11-29T18:01:02Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"NEW-Y","usage":{"input":130,"output":13,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
			`{"type":"message","id":"NEW-Z","parentId":"NEW-Y","timestamp":"2026-11-29T18:01:03Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"NEW-Z","usage":{"input":140,"output":14,"cacheRead":0,"cacheWrite":0,"reasoning":0},"stopReason":"stop"}}`,
		}, "\n") + "\n"

		recs := runConvert(t, convert.Input{
			HarnessVersion: "1.3.0",
			Files: []convert.File{
				{NativeRelativePath: ".pi/agent/sessions/--workspace--/reused.jsonl", Generation: 0, Reader: strings.NewReader(gen0)},
				{NativeRelativePath: ".pi/agent/sessions/--workspace--/reused.jsonl", Generation: 1, Reader: strings.NewReader(gen1)},
			},
		})

		stepsBySess := map[string][]string{}
		metas := map[string]*convert.SessionMeta{}
		usageCount := 0
		for _, r := range recs {
			switch r.Type {
			case convert.RecordTypeATIFStep:
				stepsBySess[r.SessionID] = append(stepsBySess[r.SessionID], r.ATIFStep.Message.Text)
			case convert.RecordTypeUsage:
				usageCount++
			case convert.RecordTypeSessionMeta:
				metas[r.SessionMeta.SessionID] = r.SessionMeta
			}
		}
		if len(stepsBySess["sess-old"]) != 2 || stepsBySess["sess-old"][0] != "OLD-A" || stepsBySess["sess-old"][1] != "OLD-B" {
			t.Fatalf("sess-old ATIF steps = %v, want [OLD-A, OLD-B]", stepsBySess["sess-old"])
		}
		if len(stepsBySess["sess-new"]) != 3 || stepsBySess["sess-new"][0] != "NEW-X" || stepsBySess["sess-new"][2] != "NEW-Z" {
			t.Fatalf("sess-new ATIF steps = %v, want [NEW-X, NEW-Y, NEW-Z]", stepsBySess["sess-new"])
		}
		if usageCount != 5 {
			t.Fatalf("usage_records = %d, want 5", usageCount)
		}
		if sup, _ := metas["sess-old"].Stats["superseded_generations"].(int); sup != 0 {
			t.Errorf("sess-old superseded_generations = %v, want 0 (different session must not be superseded)", metas["sess-old"].Stats["superseded_generations"])
		}
	})
}

func TestPiConverter_ConformanceSuite(t *testing.T) {
	mainRaw := loadFixture(t, "session_branched.jsonl")
	forkRaw := loadFixture(t, "session_forked.jsonl")
	legacyRaw := loadFixture(t, "session_legacy_no_ids.jsonl")

	t.Run("realistic_multi_file", func(t *testing.T) {
		kittest.CheckConformance(t, pi.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.3.0",
				Files: []convert.File{
					{
						NativeRelativePath: ".pi/agent/sessions/--workspace--/2026-11-29T18-00-00Z_sess-pi-branched-001.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(mainRaw),
					},
					{
						NativeRelativePath: ".pi/agent/sessions/--workspace--/2026-11-29T18-00-20Z_sess-pi-forked-002.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(forkRaw),
					},
					{
						NativeRelativePath: ".pi/agent/sessions/legacy.jsonl",
						Generation:         0,
						Reader:             bytes.NewReader(legacyRaw),
					},
				},
			}
		}, nil)
	})

	t.Run("hostile_oversized_and_utf8", func(t *testing.T) {
		hugeText := strings.Repeat("A", 1_200_000)
		longSID := strings.Repeat("s", 400)
		hostile := strings.Join([]string{
			`{"type":"session","id":"` + longSID + `","timestamp":"2026-11-29T18:00:00Z"}`,
			`{"type":"message","id":"h1","parentId":"","timestamp":"2026-11-29T18:00:01Z","message":{"role":"user","content":"` + hugeText + `"}}`,
			`{"type":"message","id":"h2","parentId":"h1","timestamp":"2026-11-29T18:00:02Z","message":{"role":"assistant","provider":"p","model":"m:1%2","content":[{"type":"text","text":"ok"},{"type":"toolCall","id":"tc1","name":"bash","arguments":"not-an-object"}],"usage":{"input":100,"output":20,"cacheRead":0,"cacheWrite":0,"reasoning":0,"cost":{"total":1e30}}}}`,
			`{"type":"message","id":"h3","parentId":"h2","timestamp":"2026-11-29T18:00:03Z","message":{"role":"toolResult","toolCallId":"unmatched_id","content":"result"}}`,
			`{"type":"message","id":"h4","parentId":"h3","timestamp":0,"message":{"role":"assistant","content":"epoch zero","usage":{"input":5,"output":5}}}`,
			`{"type":"message","id":"h5","parentId":"h3","timestamp":"2026-11-29T18:00:05Z","message":{"role":"assistant","provider":123,"model":true,"content":42,"usage":{"input":9223372036854775807,"cacheRead":9223372036854775800,"output":1}}}`,
		}, "\n") + "\n"

		kittest.CheckConformance(t, pi.New(), func() convert.Input {
			return convert.Input{
				Files: []convert.File{{
					NativeRelativePath: ".pi/agent/sessions/--workspace--/hostile.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(hostile),
				}},
			}
		}, nil)
	})

	t.Run("literal_h_prefix_session_id", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"type":"session","id":"h:0123456789abcdef0123456789abcdef","timestamp":"2026-11-29T18:00:00Z"}`,
			`{"type":"message","id":"e1","parentId":"","timestamp":"2026-11-29T18:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"ok","usage":{"input":10,"output":5}}}`,
		}, "\n") + "\n"

		kittest.CheckConformance(t, pi.New(), func() convert.Input {
			return convert.Input{
				Files: []convert.File{{
					NativeRelativePath: ".pi/agent/sessions/hprefix.jsonl",
					Reader:             strings.NewReader(raw),
				}},
			}
		}, nil)
	})

	t.Run("non_seekable_over_4MiB_conformance", func(t *testing.T) {
		data := buildBranchedOver4MiBSession(5000)
		if len(data) <= 4<<20 {
			t.Fatalf("fixture size = %d bytes, want > 4 MiB", len(data))
		}
		kittest.CheckConformance(t, pi.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.3.0",
				Files: []convert.File{{
					NativeRelativePath: ".pi/agent/sessions/--workspace--/small.jsonl",
					Reader:             bytes.NewReader(mainRaw),
				}},
			}
		}, &kittest.ConformanceOptions{
			LargeNonSeekableMinBytes: 4<<20 + 1,
			MakeLargeInput: func(_ int64) convert.Input {
				return convert.Input{
					HarnessVersion: "1.3.0",
					Files: []convert.File{{
						NativeRelativePath: ".pi/agent/sessions/--workspace--/big-branched.jsonl",
						Reader:             bytes.NewReader(data),
					}},
				}
			},
		})
	})
}

// TestPiConverter_CrossPathReplayDedupe_LargeHeaderAndLeadingBlankLines
// verifies that the first-line session pre-scan agrees with Pass 1 for session
// headers > 64 KiB and files with > 16 leading blank lines, so cross-path ATIF
// replay dedupe remains active on both seekable and non-seekable readers.
func TestPiConverter_CrossPathReplayDedupe_LargeHeaderAndLeadingBlankLines(t *testing.T) {
	const sharedSID = "sess-large-hdr-dedupe"
	padding := strings.Repeat("p", 72*1024) // > 64 KiB header line
	leadingBlanks := strings.Repeat("\n", 25)

	file1 := leadingBlanks + strings.Join([]string{
		`{"type":"session","id":"` + sharedSID + `","cwd":"` + padding + `","timestamp":"2026-11-29T18:00:00Z"}`,
		`{"type":"message","id":"m1","parentId":"","timestamp":"2026-11-29T18:00:01Z","message":{"role":"user","content":"hello"}}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-11-29T18:00:02Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"world","usage":{"input":10,"output":5}}}`,
	}, "\n") + "\n"

	file2 := leadingBlanks + strings.Join([]string{
		`{"type":"session","id":"` + sharedSID + `","cwd":"` + padding + `","timestamp":"2026-11-29T18:00:00Z"}`,
		`{"type":"message","id":"m1","parentId":"","timestamp":"2026-11-29T18:00:01Z","message":{"role":"user","content":"hello"}}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-11-29T18:00:02Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":"world","usage":{"input":10,"output":5}}}`,
		`{"type":"message","id":"m3","parentId":"m2","timestamp":"2026-11-29T18:00:03Z","message":{"role":"user","content":"follow-up"}}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, pi.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "1.3.0",
			Files: []convert.File{
				{
					NativeRelativePath: ".pi/agent/sessions/--workspace--/a.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(file1),
				},
				{
					NativeRelativePath: ".pi/agent/sessions/--workspace--/b.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(file2),
				},
			},
		}
	}, nil)

	// m1 and m2 replayed in b.jsonl must be deduped, leaving exactly 3 steps (m1, m2, m3).
	if len(res.Steps) != 3 {
		t.Fatalf("ATIF steps = %d, want 3 (cross-path replay dedupe must deduplicate m1 and m2)", len(res.Steps))
	}
	if len(res.Metas) != 1 || res.Metas[0].SessionID != sharedSID {
		t.Fatalf("unexpected session_meta: %+v", res.Metas)
	}
}
