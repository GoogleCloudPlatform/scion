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

package handlers

import (
	"context"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/dialects"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/musecode"
)

// TestMuseCodeTrack1Track2PerModelParity drives equivalent synthetic Muse Code
// 1.4.25 events through:
//   - Track 1: the real hook path (harnesses/muse-code/dialect.yaml ->
//     TelemetryHandler with per-turn cumulative delta normalization ->
//     hookSourceIdentity -> analytics outbox), and
//   - Track 2: the Go muse-code converter (pkg/trajectory/convert/musecode).
//
// Per harnesses/muse-code/dialect.yaml and fact sheet §6.5:
//   - Muse Code Track 1 uses composite hook identity (no rid1: native request
//     ID; NativeRequestIDHashForHarness("muse-code", ...) is empty).
//   - Track 1 PostLLMCall receives turn-cumulative usage per (session_id,
//     turn_id) and diffs it into per-step increments; Track 2 session.jsonl
//     model_completed records per-step usage directly.
//   - Track 1 PostLLMCall cannot observe automated_review_completed events.
//     Therefore:
//     1. Per-(run, model) totals agree EXACTLY between Track 1 and Track 2
//     across root multi-step turns and subagent calls when
//     automated_review_completed is excluded.
//     2. Including automated_review_completed in Track 2 increases Track 2
//     totals by exactly that call's usage (documented divergence).
func TestMuseCodeTrack1Track2PerModelParity(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "muse-code")

	if got := telemetrycontract.NativeRequestIDHashForHarness("muse-code", "resp_step0"); got != "" {
		t.Fatalf("NativeRequestIDHashForHarness(muse-code) = %q, want empty", got)
	}

	md, err := dialects.LoadMappingDialect(testutil.HarnessDialectPath(t, "muse-code"))
	if err != nil {
		t.Fatalf("LoadMappingDialect(muse-code): %v", err)
	}

	analytics, outboxDir := hookAnalytics(t)
	h := NewTelemetryHandler(nil, nil, nil)
	h.Analytics = analytics

	// Track 1: synthetic PostLLMCall hook payloads matching
	// pkg/sciontool/hooks/dialects/testdata/muse-code/session-usage-1.4.25.jsonl
	// with non-zero cache_write_tokens so parity defends the full
	// input = input_tokens - cache_read - cache_write derivation:
	//   - Turn 1 step 0: input=800, cache_read=200, cache_write=50, output=120, reasoning=40 (excl input=550)
	//   - Turn 1 step 1 (cumulative in hook: input=2000, cache_read=800, cache_write=120, output=270, reasoning=70
	//     -> per-step increment: input=1200, cache_read=600, cache_write=70, output=150, reasoning=30; excl input=530)
	//   - Subagent turn: input=500, cache_read=50, cache_write=25, output=60, reasoning=0 (excl input=425)
	hookPayloads := []map[string]interface{}{
		{
			"hook_event_name": "PostLLMCall",
			"session_id":      "00000001-0000-4000-8000-000000000001",
			"turn_id":         "turn-001",
			"step":            float64(0),
			"attempt":         float64(1),
			"request_id":      "turn-001:0:1",
			"response_id":     "resp_step0",
			"model":           "muse-spark-1.2",
			"status":          "tool_calls",
			"usage": map[string]interface{}{
				"input_tokens":       float64(800),
				"cache_read_tokens":  float64(200),
				"cached_tokens":      float64(200),
				"cache_write_tokens": float64(50),
				"output_tokens":      float64(120),
				"reasoning_tokens":   float64(40),
			},
		},
		{
			"hook_event_name": "PostLLMCall",
			"session_id":      "00000001-0000-4000-8000-000000000001",
			"turn_id":         "turn-001",
			"step":            float64(1),
			"attempt":         float64(1),
			"request_id":      "turn-001:1:1",
			"response_id":     "resp_step1",
			"model":           "muse-spark-1.2",
			"status":          "success",
			"usage": map[string]interface{}{
				"input_tokens":       float64(2000),
				"cache_read_tokens":  float64(800),
				"cached_tokens":      float64(800),
				"cache_write_tokens": float64(120),
				"output_tokens":      float64(270),
				"reasoning_tokens":   float64(70),
			},
		},
		{
			"hook_event_name": "PostLLMCall",
			"session_id":      "00000002-0000-4000-8000-000000000002",
			"turn_id":         "sub-turn-001",
			"step":            float64(0),
			"attempt":         float64(1),
			"request_id":      "sub-turn-001:0:1",
			"response_id":     "resp_sub0",
			"model":           "muse-spark-1.2",
			"status":          "success",
			"usage": map[string]interface{}{
				"input_tokens":       float64(500),
				"cache_read_tokens":  float64(50),
				"cached_tokens":      float64(50),
				"cache_write_tokens": float64(25),
				"output_tokens":      float64(60),
				"reasoning_tokens":   float64(0),
			},
		},
	}

	for i, raw := range hookPayloads {
		ev, err := md.Parse(raw)
		if err != nil {
			t.Fatalf("Track 1 Parse[%d]: %v", i, err)
		}
		if err := h.Handle(ev); err != nil {
			t.Fatalf("Track 1 Handle[%d]: %v", i, err)
		}
	}

	type modelTotals struct {
		Calls      int64
		Input      int64
		Output     int64
		CacheRead  int64
		CacheWrite int64
		Reasoning  int64
	}

	t1ByModel := map[string]modelTotals{}
	for _, ev := range hookStagedEvents(t, outboxDir) {
		if ev.SourceIdentity != telemetrycontract.SourceIdentityComposite {
			t.Errorf("Track 1 muse-code event SourceIdentity = %q, want composite", ev.SourceIdentity)
		}
		tot := t1ByModel[ev.Model]
		tot.Calls += ev.Calls
		if ev.Input != nil {
			tot.Input += *ev.Input
		}
		if ev.Output != nil {
			tot.Output += *ev.Output
		}
		if ev.CacheRead != nil {
			tot.CacheRead += *ev.CacheRead
		}
		if ev.CacheWrite != nil {
			tot.CacheWrite += *ev.CacheWrite
		}
		if ev.Reasoning != nil {
			tot.Reasoning += *ev.Reasoning
		}
		t1ByModel[ev.Model] = tot
	}

	// Track 2: equivalent native session.jsonl files (per-step model_completed
	// usage in root + nested subagent session.jsonl), plus an optional
	// automated_review_completed event that Track 1 cannot observe.
	rootCommon := strings.Join([]string{
		`{"schema_version":1,"id":"e1","stream":{"kind":"session","id":"00000001-0000-4000-8000-000000000001"},"sequence":1,"recorded_at":1795888800000000,"payload":{"kind":"metadata","record":{"model_id":"muse-spark-1.2","build":{"semver":"1.4.25-R9361.1"}}}}`,
		`{"schema_version":1,"id":"e2","stream":{"kind":"session","id":"00000001-0000-4000-8000-000000000001"},"sequence":2,"recorded_at":1795888801000000,"payload":{"kind":"run","run_id":"turn-001","source_run_record_id":"sr1","event":{"kind":"started","prompt":"Run step loop"}}}`,
		`{"schema_version":1,"id":"e3","stream":{"kind":"session","id":"00000001-0000-4000-8000-000000000001"},"sequence":3,"recorded_at":1795888802000000,"payload":{"kind":"run","run_id":"turn-001","source_run_record_id":"sr2","event":{"kind":"model_completed","response_id":"resp_step0","model":"muse-spark-1.2","usage":{"input_tokens":800,"cache_read_tokens":200,"cache_write_tokens":50,"output_tokens":120,"reasoning_tokens":40}}}}`,
		`{"schema_version":1,"id":"e4","stream":{"kind":"session","id":"00000001-0000-4000-8000-000000000001"},"sequence":4,"recorded_at":1795888803000000,"payload":{"kind":"run","run_id":"turn-001","source_run_record_id":"sr3","event":{"kind":"model_completed","response_id":"resp_step1","model":"muse-spark-1.2","usage":{"input_tokens":1200,"cache_read_tokens":600,"cache_write_tokens":70,"output_tokens":150,"reasoning_tokens":30}}}}`,
	}, "\n") + "\n"

	subCommon := strings.Join([]string{
		`{"schema_version":1,"id":"s1","stream":{"kind":"session","id":"00000002-0000-4000-8000-000000000002"},"sequence":1,"recorded_at":1795888804000000,"payload":{"kind":"metadata","record":{"model_id":"muse-spark-1.2","build":{"semver":"1.4.25-R9361.1"}}}}`,
		`{"schema_version":1,"id":"s2","stream":{"kind":"session","id":"00000002-0000-4000-8000-000000000002"},"sequence":2,"recorded_at":1795888804500000,"payload":{"kind":"run","run_id":"sub-turn-001","source_run_record_id":"sub-sr1","event":{"kind":"model_completed","response_id":"resp_sub0","model":"muse-spark-1.2","usage":{"input_tokens":500,"cache_read_tokens":50,"cache_write_tokens":25,"output_tokens":60,"reasoning_tokens":0}}}}`,
	}, "\n") + "\n"

	reviewLine := `{"schema_version":1,"id":"e5","stream":{"kind":"session","id":"00000001-0000-4000-8000-000000000001"},"sequence":5,"recorded_at":1795888805000000,"payload_schema_version":3,"payload":{"kind":"run","run_id":"turn-001","source_run_record_id":"sr4","event":{"kind":"automated_review_completed","model":"muse-spark-review","summary":"ok","usage":{"input_tokens":400,"cache_read_tokens":100,"output_tokens":50,"reasoning_tokens":10}}}}` + "\n"

	runTrack2 := func(rootData string) map[string]modelTotals {
		t.Helper()
		totals := map[string]modelTotals{}
		err := musecode.New().Convert(context.Background(), convert.Input{
			Files: []convert.File{
				{
					NativeRelativePath: ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/session.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(rootData),
				},
				{
					NativeRelativePath: ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/observers/00000002-0000-4000-8000-000000000002/session.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(subCommon),
				},
			},
		}, func(rec convert.Record) error {
			if rec.Type != convert.RecordTypeUsage || rec.Usage == nil {
				return nil
			}
			u := rec.Usage
			tot := totals[u.Model]
			tot.Calls += u.Calls
			if u.Input != nil {
				tot.Input += *u.Input
			}
			if u.Output != nil {
				tot.Output += *u.Output
			}
			if u.CacheRead != nil {
				tot.CacheRead += *u.CacheRead
			}
			if u.CacheWrite != nil {
				tot.CacheWrite += *u.CacheWrite
			}
			if u.Reasoning != nil {
				tot.Reasoning += *u.Reasoning
			}
			totals[u.Model] = tot
			return nil
		})
		if err != nil {
			t.Fatalf("Track 2 Convert: %v", err)
		}
		return totals
	}

	// 1. Exact per-(run, model) parity on model_completed calls (root + subagent).
	t2Common := runTrack2(rootCommon)
	if len(t1ByModel) != len(t2Common) {
		t.Fatalf("model count mismatch: Track1=%+v Track2=%+v", t1ByModel, t2Common)
	}
	for model, want := range t1ByModel {
		got := t2Common[model]
		if got != want {
			t.Errorf("per-model parity mismatch for %q:\nTrack1: %+v\nTrack2: %+v", model, want, got)
		}
	}

	// Expected totals for muse-spark-1.2:
	//   Calls=3, Input=(550+530+425)=1505, Output=(120+150+60)=330,
	//   CacheRead=(200+600+50)=850, CacheWrite=(50+70+25)=145, Reasoning=(40+30+0)=70.
	wantSpark := modelTotals{Calls: 3, Input: 1505, Output: 330, CacheRead: 850, CacheWrite: 145, Reasoning: 70}
	if got := t2Common["muse-spark-1.2"]; got != wantSpark {
		t.Fatalf("muse-spark-1.2 totals = %+v, want %+v", got, wantSpark)
	}

	// 2. Documented divergence: automated_review_completed is visible in Track 2
	// session.jsonl but not emitted to Track 1 PostLLMCall hooks.
	t2WithReview := runTrack2(rootCommon + reviewLine)
	if t2WithReview["muse-spark-1.2"] != t1ByModel["muse-spark-1.2"] {
		t.Errorf("muse-spark-1.2 changed unexpectedly with review call: %+v", t2WithReview["muse-spark-1.2"])
	}
	wantReview := modelTotals{Calls: 1, Input: 300, Output: 50, CacheRead: 100, CacheWrite: 0, Reasoning: 10}
	if got := t2WithReview["muse-spark-review"]; got != wantReview {
		t.Errorf("muse-spark-review totals = %+v, want %+v", got, wantReview)
	}
}
