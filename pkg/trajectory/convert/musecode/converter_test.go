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
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/musecode"
)

var updateGolden = flag.Bool("update", false, "update golden ATIF and usage fixtures")

func computeFinalMetrics(steps []atifv18.Step) *atifv18.FinalMetrics {
	var prompt, comp, cached int64
	var hasPrompt, hasComp, hasCached bool
	var cost float64
	hasAnyCost := false
	missingCost := false
	for _, st := range steps {
		if st.Metrics == nil {
			continue
		}
		if st.Metrics.PromptTokens != nil {
			prompt += *st.Metrics.PromptTokens
			hasPrompt = true
		}
		if st.Metrics.CompletionTokens != nil {
			comp += *st.Metrics.CompletionTokens
			hasComp = true
		}
		if st.Metrics.CachedTokens != nil {
			cached += *st.Metrics.CachedTokens
			hasCached = true
		}
		if st.Metrics.CostUSD != nil {
			cost += *st.Metrics.CostUSD
			hasAnyCost = true
		} else {
			missingCost = true
		}
	}
	totalSteps := len(steps)
	fm := &atifv18.FinalMetrics{TotalSteps: &totalSteps}
	if hasPrompt {
		fm.TotalPromptTokens = &prompt
	}
	if hasComp {
		fm.TotalCompletionTokens = &comp
	}
	if hasCached {
		fm.TotalCachedTokens = &cached
	}
	if hasAnyCost && !missingCost {
		fm.TotalCostUSD = &cost
	}
	return fm
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read testdata/%s: %v", name, err)
	}
	return b
}

func TestMuseCodeConverter_GoldenFullSession(t *testing.T) {
	raw := readTestdata(t, "session_full.jsonl")
	relPath := ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/session.jsonl"

	res := kittest.CheckConformance(t, musecode.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: relPath,
				Generation:         0,
				Reader:             bytes.NewReader(raw),
			}},
		}
	}, nil)

	if len(res.Metas) != 1 {
		t.Fatalf("len(Metas) = %d, want 1", len(res.Metas))
	}
	meta := res.Metas[0]
	if meta.SessionID != "00000001-0000-4000-8000-000000000001" {
		t.Fatalf("SessionID = %q", meta.SessionID)
	}
	if meta.IsSubagent || meta.ParentSessionID != nil {
		t.Fatalf("root session marked as subagent: %+v", meta)
	}
	if meta.Agent.Version != "1.4.25-R9361.1" {
		t.Fatalf("Agent.Version = %q, want 1.4.25-R9361.1", meta.Agent.Version)
	}

	// Expect 3 usage records: resp-001 (model_completed), resp-002 (model_completed),
	// and rec-013 (automated_review_completed).
	if len(res.Usage) != 3 {
		t.Fatalf("len(Usage) = %d, want 3: %+v", len(res.Usage), res.Usage)
	}
	// resp-001: input_tokens=1000, cache_read=250, cache_write=50 -> input=700, output=120, reasoning=40, cost=2500 micros
	u0 := res.Usage[0]
	if u0.Input == nil || *u0.Input != 700 {
		t.Fatalf("u0.Input = %v, want 700", u0.Input)
	}
	if u0.CacheRead == nil || *u0.CacheRead != 250 {
		t.Fatalf("u0.CacheRead = %v, want 250", u0.CacheRead)
	}
	if u0.CacheWrite == nil || *u0.CacheWrite != 50 {
		t.Fatalf("u0.CacheWrite = %v, want 50", u0.CacheWrite)
	}
	if u0.Output == nil || *u0.Output != 120 || u0.Reasoning == nil || *u0.Reasoning != 40 {
		t.Fatalf("u0 output/reasoning = %v/%v, want 120/40", u0.Output, u0.Reasoning)
	}
	if u0.InputDerivation != telemetrycontract.InputDerivationDerived {
		t.Fatalf("u0.InputDerivation = %q, want derived", u0.InputDerivation)
	}
	if u0.TokenStatus != telemetrycontract.TokenStatusReported {
		t.Fatalf("u0.TokenStatus = %q, want reported", u0.TokenStatus)
	}
	if u0.ReportedCostMicros == nil || *u0.ReportedCostMicros != 2500 || u0.ReportedCostCurrency != "USD" {
		t.Fatalf("u0 cost = %v %q, want 2500 USD", u0.ReportedCostMicros, u0.ReportedCostCurrency)
	}

	// resp-002: input_tokens=1200, cached_tokens=600, cache_write=0 -> input=600
	u1 := res.Usage[1]
	if u1.Input == nil || *u1.Input != 600 || u1.CacheRead == nil || *u1.CacheRead != 600 {
		t.Fatalf("u1 input/cache_read = %v/%v, want 600/600", u1.Input, u1.CacheRead)
	}

	// rec-013 (automated_review_completed, payload_schema_version=3): model=muse-spark-review, input=400, cache_read=100
	u2 := res.Usage[2]
	if u2.Model != "muse-spark-review" || u2.Input == nil || *u2.Input != 400 || u2.TokenStatus != telemetrycontract.TokenStatusReported {
		t.Fatalf("u2 automated_review_completed unexpected: %+v", u2)
	}

	// Verify tool_result_batch_committed superseded individual tool_result on step 3.
	if len(res.Steps) != 6 {
		t.Fatalf("len(Steps) = %d, want 6 (user, system, agent+tool, agent, review, compaction)", len(res.Steps))
	}
	toolStep := res.Steps[2]
	if toolStep.Observation == nil || len(toolStep.Observation.Results) != 1 {
		t.Fatalf("expected 1 superseded observation result on tool step, got %+v", toolStep.Observation)
	}
	if toolStep.Observation.Results[0].Content == nil || toolStep.Observation.Results[0].Content.Text != "README.md\ngo.mod\n" {
		t.Fatalf("expected batch tool result content, got %+v", toolStep.Observation.Results[0].Content)
	}

	// Assemble ATIF-v1.8 Trajectory for golden comparison & Harbor Pydantic CI check.
	traj := atifv18.Trajectory{
		SchemaVersion: atifv18.SchemaVersionV18,
		SessionID:     &meta.SessionID,
		Agent:         meta.Agent,
		Steps:         res.Steps,
		FinalMetrics:  computeFinalMetrics(res.Steps),
	}
	gotATIF, err := json.MarshalIndent(traj, "", "  ")
	if err != nil {
		t.Fatalf("marshal ATIF: %v", err)
	}
	gotATIF = append(gotATIF, '\n')
	if err := atifv18.ValidateTrajectoryJSON(gotATIF); err != nil {
		t.Fatalf("ValidateTrajectoryJSON failed: %v", err)
	}

	gotUsage, err := json.MarshalIndent(res.Usage, "", "  ")
	if err != nil {
		t.Fatalf("marshal usage: %v", err)
	}
	gotUsage = append(gotUsage, '\n')

	atifGoldenPath := filepath.Join("testdata", "golden", "session_full.atif.json")
	usageGoldenPath := filepath.Join("testdata", "golden", "session_full.usage.json")
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(atifGoldenPath), 0o755); err != nil {
			t.Fatalf("mkdir golden: %v", err)
		}
		if err := os.WriteFile(atifGoldenPath, gotATIF, 0o644); err != nil {
			t.Fatalf("write %s: %v", atifGoldenPath, err)
		}
		if err := os.WriteFile(usageGoldenPath, gotUsage, 0o644); err != nil {
			t.Fatalf("write %s: %v", usageGoldenPath, err)
		}
		return
	}

	wantATIF, err := os.ReadFile(atifGoldenPath)
	if err != nil {
		t.Fatalf("read golden ATIF %s (run with -update to create): %v", atifGoldenPath, err)
	}
	if !bytes.Equal(gotATIF, wantATIF) {
		t.Fatalf("ATIF golden mismatch:\ngot:\n%s\nwant:\n%s", gotATIF, wantATIF)
	}

	wantUsage, err := os.ReadFile(usageGoldenPath)
	if err != nil {
		t.Fatalf("read golden usage %s (run with -update to create): %v", usageGoldenPath, err)
	}
	if !bytes.Equal(gotUsage, wantUsage) {
		t.Fatalf("usage golden mismatch:\ngot:\n%s\nwant:\n%s", gotUsage, wantUsage)
	}
}

func TestMuseCodeConverter_SubagentLinkageAndNoDoubleCounting(t *testing.T) {
	parentRaw := readTestdata(t, "session_full.jsonl")
	childRaw := readTestdata(t, "subagent_observer.jsonl")

	parentPath := ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/session.jsonl"
	childPath := ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/observers/00000002-0000-4000-8000-000000000002/session.jsonl"

	res := kittest.CheckConformance(t, musecode.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{NativeRelativePath: parentPath, Generation: 0, Reader: bytes.NewReader(parentRaw)},
				{NativeRelativePath: childPath, Generation: 0, Reader: bytes.NewReader(childRaw)},
				// Non-session.jsonl file must be ignored cleanly.
				{NativeRelativePath: ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/debug.jsonl", Generation: 0, Reader: strings.NewReader("not-json\n")},
			},
		}
	}, nil)

	if len(res.Metas) != 2 {
		t.Fatalf("len(Metas) = %d, want 2", len(res.Metas))
	}
	byID := map[string]convert.SessionMeta{}
	for _, m := range res.Metas {
		byID[m.SessionID] = m
	}

	parent := byID["00000001-0000-4000-8000-000000000001"]
	child := byID["00000002-0000-4000-8000-000000000002"]

	if parent.IsSubagent || parent.ParentSessionID != nil {
		t.Fatalf("parent should not be subagent: %+v", parent)
	}
	if !child.IsSubagent || child.ParentSessionID == nil || *child.ParentSessionID != parent.SessionID {
		t.Fatalf("child subagent linkage wrong: %+v (want parent %q)", child, parent.SessionID)
	}

	// Parent has 3 usage records, child has 1 usage record -> 4 total (never double-counted).
	if len(res.Usage) != 4 {
		t.Fatalf("len(Usage) = %d, want 4", len(res.Usage))
	}
	var parentUsageCount, childUsageCount int
	for _, u := range res.Usage {
		switch u.SessionID {
		case parent.SessionID:
			parentUsageCount++
			if u.IsSubagent {
				t.Fatalf("parent usage record marked is_subagent=true: %+v", u)
			}
		case child.SessionID:
			childUsageCount++
			if !u.IsSubagent || u.SubagentID != "00000002-0000-4000-8000-000000000002" {
				t.Fatalf("child usage record missing subagent fields: %+v", u)
			}
			if u.Input == nil || *u.Input != 450 {
				t.Fatalf("child input = %v, want 450 (500 - 50)", u.Input)
			}
		default:
			t.Fatalf("unexpected usage session %q", u.SessionID)
		}
	}
	if parentUsageCount != 3 || childUsageCount != 1 {
		t.Fatalf("usage split parent=%d child=%d, want 3 and 1", parentUsageCount, childUsageCount)
	}
}

func TestMuseCodeConverter_ReplayVersionsErrorsAndMalformed(t *testing.T) {
	raw := readTestdata(t, "session_replay_and_versions.jsonl")
	relPath := ".local/share/muse/sessions/2026/11/29/00000003-0000-4000-8000-000000000003/session.jsonl"

	// Replay the same file across two generations to prove run-wide
	// dedupe_key uniqueness, step-level replay dedupe, and single session_meta
	// per session_id.
	res := kittest.CheckConformance(t, musecode.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{NativeRelativePath: relPath, Generation: 0, Reader: bytes.NewReader(raw)},
				{NativeRelativePath: relPath, Generation: 1, Reader: bytes.NewReader(raw)},
			},
		}
	}, nil)

	if len(res.Metas) != 1 {
		t.Fatalf("len(Metas) = %d, want 1", len(res.Metas))
	}
	meta := res.Metas[0]
	// Parse errors: malformed usage (cache_read > input_tokens) + missing recorded_at (0).
	pe, ok := meta.Stats["parse_error"].(map[string]any)
	if !ok || pe["count"] == nil {
		t.Fatalf("expected stats.parse_error, got %+v", meta.Stats)
	}

	// Step-level replay dedupe: in-file duplicate (rec-v2-3 under a new
	// envelope id) and generation-1 replay must NOT emit duplicate ATIF steps
	// or inflate step metrics. Expected 4 distinct steps: started (user),
	// resp-v2-1 (prompt_tokens=600), resp-v2-err (error, nil prompt_tokens),
	// and resp-v2-nots (recorded_at=0, prompt_tokens=100) -> sum=700.
	if len(res.Steps) != 4 {
		t.Fatalf("len(Steps) = %d, want 4 (step-level replay dedupe failed): %+v", len(res.Steps), res.Steps)
	}
	var sumPromptTokens int64
	for _, st := range res.Steps {
		if st.Metrics != nil && st.Metrics.PromptTokens != nil {
			sumPromptTokens += *st.Metrics.PromptTokens
		}
	}
	if sumPromptTokens != 700 {
		t.Fatalf("sum(Step.Metrics.PromptTokens) = %d, want 700 (duplicate step metrics emitted)", sumPromptTokens)
	}

	// Expect 3 usage records:
	// 1. resp-v2-1 (version 2.0.0-alpha.1 -> token_status=unverified; duplicate rec-v2-3 skipped)
	// 2. resp-v2-err (status=error, token_status=unverified)
	// 3. resp-v2-bad (malformed cache_read > input_tokens -> token_status=malformed)
	// And resp-v2-nots (recorded_at=0) skipped with parse error (no fabricated timestamp).
	if len(res.Usage) != 3 {
		t.Fatalf("len(Usage) = %d, want 3: %+v", len(res.Usage), res.Usage)
	}
	if res.Usage[0].TokenStatus != telemetrycontract.TokenStatusUnverified {
		t.Fatalf("u0 TokenStatus = %q, want unverified (untested 2.0.0)", res.Usage[0].TokenStatus)
	}
	if res.Usage[1].Status != telemetrycontract.UsageRecordStatusError {
		t.Fatalf("u1 Status = %q, want error", res.Usage[1].Status)
	}
	if res.Usage[2].TokenStatus != telemetrycontract.TokenStatusMalformed {
		t.Fatalf("u2 TokenStatus = %q, want malformed", res.Usage[2].TokenStatus)
	}
}

func TestMuseCodeConverter_OversizedLineDegradesAndPreservesMetrics(t *testing.T) {
	hugeText := strings.Repeat("A", 1200000)
	lines := strings.Join([]string{
		`{"schema_version":1,"id":"e1","stream":{"kind":"session","id":"sess-huge"},"sequence":1,"recorded_at":1795888800000000,"payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr1","event":{"kind":"started","prompt":"hi"}}}`,
		`{"schema_version":1,"id":"e2","stream":{"kind":"session","id":"sess-huge"},"sequence":2,"recorded_at":1795888801000000,"payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr2","event":{"kind":"model_response_created","response_id":"resp-1"}}}`,
		`{"schema_version":1,"id":"e3","stream":{"kind":"session","id":"sess-huge"},"sequence":3,"recorded_at":1795888801100000,"payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr3","event":{"kind":"assistant_message_committed","response_id":"resp-1","text":"` + hugeText + `"}}}`,
		`{"schema_version":1,"id":"e4","stream":{"kind":"session","id":"sess-huge"},"sequence":4,"recorded_at":1795888801200000,"payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr4","event":{"kind":"model_completed","response_id":"resp-1","model":"muse-spark-1.2","usage":{"input_tokens":500,"cache_read_tokens":100,"output_tokens":50}}}}`,
		`{"schema_version":1,"id":"e5","stream":{"kind":"session","id":"sess-huge"},"sequence":5,"recorded_at":1795888802000000,"payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr5","event":{"kind":"terminal","terminal":"completed"}}}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, musecode.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{{
				NativeRelativePath: ".local/share/muse/sessions/2026/11/29/sess-huge/session.jsonl",
				Generation:         0,
				Reader:             strings.NewReader(lines),
			}},
		}
	}, nil)

	if len(res.Usage) != 1 || res.Usage[0].Input == nil || *res.Usage[0].Input != 400 {
		t.Fatalf("usage metrics not preserved on huge line: %+v", res.Usage)
	}
}

func TestMuseCodeConverter_ObjectFormModelAndSourceTruthfulness(t *testing.T) {
	withMeta := strings.Join([]string{
		`{"schema_version":1,"id":"m1","stream":{"kind":"session","id":"sess-obj-model"},"sequence":1,"recorded_at":1795888800000000,"payload":{"kind":"metadata","record":{"model_id":"muse-spark-1.2","build":{"semver":"1.4.25-R9361.1"}}}}`,
		`{"schema_version":1,"id":"m2","stream":{"kind":"session","id":"sess-obj-model"},"sequence":2,"recorded_at":1795888801000000,"payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr-obj-1","event":{"kind":"model_completed","response_id":"resp-1","model":{"model_id":"muse-spark-object"},"usage":{"input_tokens":500,"cache_read_tokens":100,"output_tokens":40}}}}`,
		`{"schema_version":1,"id":"m3","stream":{"kind":"session","id":"sess-obj-model"},"sequence":3,"recorded_at":1795888802000000,"payload_schema_version":3,"payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr-obj-2","event":{"kind":"automated_review_completed","model":{"model_id":"review-model"},"summary":"Review OK","usage":{"input_tokens":300,"cache_read_tokens":50,"output_tokens":20}}}}`,
		`{"schema_version":1,"id":"m4","stream":{"kind":"session","id":"sess-obj-model"},"sequence":4,"recorded_at":1795888803000000,"payload_schema_version":3,"payload":{"kind":"run","run_id":"r1","source_run_record_id":"sr-obj-3","event":{"kind":"automated_review_completed","model":{},"summary":"Review empty model obj","usage":{"input_tokens":200,"cache_read_tokens":0,"output_tokens":10}}}}`,
	}, "\n") + "\n"

	noMeta := `{"schema_version":1,"id":"n1","stream":{"kind":"session","id":"sess-no-meta"},"sequence":1,"recorded_at":1795888804000000,"payload":{"kind":"run","run_id":"r2","source_run_record_id":"sr-nometa-1","event":{"kind":"model_completed","response_id":"resp-n1","model":{"other":"ignored"},"usage":{"input_tokens":100,"output_tokens":10}}}}` + "\n"

	res := kittest.CheckConformance(t, musecode.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".local/share/muse/sessions/2026/11/29/sess-obj-model/session.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(withMeta),
				},
				{
					NativeRelativePath: ".local/share/muse/sessions/2026/11/29/sess-no-meta/session.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(noMeta),
				},
			},
		}
	}, nil)

	if len(res.Usage) != 4 {
		t.Fatalf("len(Usage) = %d, want 4: %+v", len(res.Usage), res.Usage)
	}
	byDedupe := map[string]telemetrycontract.UsageRecordInput{}
	for _, u := range res.Usage {
		byDedupe[u.DedupeKey] = u
	}

	u1 := byDedupe["muse-code:src:sr-obj-1"]
	if u1.Model != "muse-spark-object" || u1.ModelSource != telemetrycontract.ModelSourceEvent {
		t.Fatalf("model_completed object model = (%q, %q), want (muse-spark-object, event)", u1.Model, u1.ModelSource)
	}
	u2 := byDedupe["muse-code:src:sr-obj-2"]
	if u2.Model != "review-model" || u2.ModelSource != telemetrycontract.ModelSourceEvent {
		t.Fatalf("automated_review_completed object model = (%q, %q), want (review-model, event)", u2.Model, u2.ModelSource)
	}
	u3 := byDedupe["muse-code:src:sr-obj-3"]
	if u3.Model != "muse-spark-object" || u3.ModelSource != telemetrycontract.ModelSourceConfigured {
		t.Fatalf("empty object model fallback = (%q, %q), want (muse-spark-object, configured)", u3.Model, u3.ModelSource)
	}
	u4 := byDedupe["muse-code:src:sr-nometa-1"]
	if u4.Model != "unknown" || u4.ModelSource != telemetrycontract.ModelSourceUnknown {
		t.Fatalf("no-meta object without model_id = (%q, %q), want (unknown, unknown)", u4.Model, u4.ModelSource)
	}

	// Verify ATIF step model_name on the object-form calls.
	var sawObjModelStep, sawReviewModelStep bool
	for _, st := range res.Steps {
		if st.ModelName == nil {
			continue
		}
		switch *st.ModelName {
		case "muse-spark-object":
			sawObjModelStep = true
		case "review-model":
			sawReviewModelStep = true
		}
	}
	if !sawObjModelStep || !sawReviewModelStep {
		t.Fatalf("expected ATIF steps with object-form model_name (muse-spark-object=%v, review-model=%v)", sawObjModelStep, sawReviewModelStep)
	}
}

func TestMuseCodeConverter_ObserverAndReviewDedupeBySourceRecordID(t *testing.T) {
	// Observer emits model_completed under run_id="obs-run-1" with
	// source_run_record_id="shared:rec%1". Parent copies the same record into
	// automated_review_completed under a different run_id="parent-run-1" and
	// different envelope id. Keying on source_run_record_id alone must dedupe
	// them to a single usage_record with an injective escaped key.
	observerRaw := strings.Join([]string{
		`{"schema_version":1,"id":"obs-env-1","stream":{"kind":"session","id":"sess-obs-1"},"sequence":1,"recorded_at":1795888801000000,"payload":{"kind":"run","run_id":"obs-run-1","source_run_record_id":"shared:rec%1","event":{"kind":"model_completed","response_id":"obs-resp-1","model":"muse-spark-review","usage":{"input_tokens":400,"cache_read_tokens":100,"output_tokens":50}}}}`,
	}, "\n") + "\n"

	parentRaw := strings.Join([]string{
		`{"schema_version":1,"id":"parent-env-1","stream":{"kind":"session","id":"sess-parent-1"},"sequence":1,"recorded_at":1795888802000000,"payload_schema_version":3,"payload":{"kind":"run","run_id":"parent-run-1","source_run_record_id":"shared:rec%1","event":{"kind":"automated_review_completed","model":{"model_id":"muse-spark-review"},"summary":"Copied review","usage":{"input_tokens":400,"cache_read_tokens":100,"output_tokens":50}}}}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, musecode.New(), func() convert.Input {
		return convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".local/share/muse/sessions/2026/11/29/sess-parent-1/session.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(parentRaw),
				},
				{
					NativeRelativePath: ".local/share/muse/sessions/2026/11/29/sess-parent-1/observers/sess-obs-1/session.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(observerRaw),
				},
			},
		}
	}, nil)

	if len(res.Usage) != 1 {
		t.Fatalf("len(Usage) = %d, want 1 (observer/review copy double-counted): %+v", len(res.Usage), res.Usage)
	}
	wantKey := "muse-code:src:shared%3Arec%251"
	if res.Usage[0].DedupeKey != wantKey {
		t.Fatalf("DedupeKey = %q, want %q", res.Usage[0].DedupeKey, wantKey)
	}
}
