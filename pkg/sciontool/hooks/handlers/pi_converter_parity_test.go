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
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/pi"
)

// TestPiTrack1Track2PerModelParity drives equivalent synthetic Pi 1.3.0 events
// through:
//   - Track 1: the real hook bridge path (harnesses/pi/dialect.yaml ->
//     TelemetryHandler -> hookSourceIdentity -> analytics outbox), and
//   - Track 2: the Go pi converter (pkg/trajectory/convert/pi).
//
// Per harnesses/pi/usage.yaml and the Track 2 contract:
//   - Pi Track 1 uses composite hook identity (no rid1: native request ID;
//     NativeRequestIDHashForHarness("pi", ...) is empty).
//   - Track 1 cannot observe compaction or branch_summary calls. Therefore:
//     1. Per-(run, model) totals agree EXACTLY between Track 1 and Track 2
//     when compaction and branch_summary records are excluded.
//     2. Including compaction/branch_summary in Track 2 increases Track 2
//     totals by exactly those entries' usage (documented divergence).
func TestPiTrack1Track2PerModelParity(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "pi")

	if got := telemetrycontract.NativeRequestIDHashForHarness("pi", "chatcmpl-mock-1"); got != "" {
		t.Fatalf("NativeRequestIDHashForHarness(pi) = %q, want empty", got)
	}

	md, err := dialects.LoadMappingDialect(testutil.HarnessDialectPath(t, "pi"))
	if err != nil {
		t.Fatalf("LoadMappingDialect(pi): %v", err)
	}

	analytics, outboxDir := hookAnalytics(t)
	h := NewTelemetryHandler(nil, nil, nil)
	h.Analytics = analytics

	// Track 1: synthetic scion-bridge.js message_end hook payloads for two
	// models plus one error call (with EMPTY_USAGE omitted by the bridge).
	bridgePayloads := []map[string]interface{}{
		{
			"hook_event_name":    "message_end",
			"message_id":         "e3",
			"response_id":        "resp-1",
			"timestamp":          float64(1795975203000),
			"model":              "anthropic/claude-sonnet-4-5-20261001",
			"input_tokens":       float64(380),
			"output_tokens":      float64(45),
			"cached_tokens":      float64(120),
			"cache_write_tokens": float64(25),
			"reasoning_tokens":   float64(15),
		},
		{
			"hook_event_name":    "message_end",
			"message_id":         "e5",
			"response_id":        "resp-2",
			"timestamp":          float64(1795975205000),
			"model":              "openai/gpt-4.1",
			"input_tokens":       float64(210),
			"output_tokens":      float64(30),
			"cached_tokens":      float64(90),
			"cache_write_tokens": float64(0),
			"reasoning_tokens":   float64(5),
		},
		{
			"hook_event_name": "message_end",
			"message_id":      "e6-err",
			"timestamp":       float64(1795975206000),
			"model":           "anthropic/claude-sonnet-4-5",
			"error":           "429 rate limited",
		},
	}
	for i, raw := range bridgePayloads {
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
			t.Errorf("Track 1 pi event SourceIdentity = %q, want composite", ev.SourceIdentity)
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

	// Track 2: matching Pi session JSONL plus one compaction call and one
	// branch_summary call that Track 1 cannot observe.
	piSession := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-parity","timestamp":"2026-11-29T18:00:00Z"}`,
		`{"type":"model_change","id":"e1","parentId":null,"timestamp":"2026-11-29T18:00:01Z","provider":"anthropic","modelId":"claude-sonnet-4-5"}`,
		`{"type":"message","id":"e2","parentId":"e1","timestamp":"2026-11-29T18:00:02Z","message":{"role":"user","content":"Parity test."}}`,
		`{"type":"message","id":"e3","parentId":"e2","timestamp":1795975203000,"message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","responseModel":"claude-sonnet-4-5-20261001","responseId":"resp-1","content":[{"type":"text","text":"First reply."}],"usage":{"input":380,"output":45,"cacheRead":120,"cacheWrite":25,"reasoning":15},"stopReason":"stop"}}`,
		`{"type":"message","id":"e5","parentId":"e3","timestamp":1795975205000,"message":{"role":"assistant","provider":"openai","model":"gpt-4.1","responseId":"resp-2","content":[{"type":"text","text":"Second reply."}],"usage":{"input":210,"output":30,"cacheRead":90,"cacheWrite":0,"reasoning":5},"stopReason":"stop"}}`,
		`{"type":"message","id":"e6-err","parentId":"e5","timestamp":1795975206000,"message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[],"usage":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"totalTokens":0},"stopReason":"error","errorMessage":"429 rate limited"}}`,
		// Track 2-only entries (invisible to Track 1 scion-bridge.js):
		`{"type":"compaction","id":"e7-compact","parentId":"e6-err","timestamp":"2026-11-29T18:00:07Z","summary":"Compacted history.","provider":"anthropic","model":"claude-sonnet-4-5","usage":{"input":100,"output":20,"cacheRead":0,"cacheWrite":0,"reasoning":0}}`,
		`{"type":"branch_summary","id":"e8-bsum","parentId":"e7-compact","timestamp":"2026-11-29T18:00:08Z","summary":"Branch summary.","provider":"anthropic","model":"claude-sonnet-4-5","usage":{"input":60,"output":12,"cacheRead":0,"cacheWrite":0,"reasoning":0}}`,
	}, "\n") + "\n"

	t2ExclSummary := map[string]modelTotals{}
	t2All := map[string]modelTotals{}
	err = pi.New().Convert(context.Background(), convert.Input{
		HarnessVersion: "1.3.0",
		RunID:          "run-pi-parity",
		AgentID:        "agent-pi-parity",
		Files: []convert.File{{
			NativeRelativePath: ".pi/agent/sessions/--workspace--/sess-parity.jsonl",
			Reader:             strings.NewReader(piSession),
		}},
	}, func(rec convert.Record) error {
		if rec.Type != convert.RecordTypeUsage || rec.Usage == nil {
			return nil
		}
		u := rec.Usage
		addTo := func(m map[string]modelTotals) {
			tot := m[u.Model]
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
			m[u.Model] = tot
		}
		addTo(t2All)
		// Exclude compaction and branch_summary calls when comparing against Track 1.
		if !strings.HasPrefix(u.DedupeKey, "pi:e7-compact:") && !strings.HasPrefix(u.DedupeKey, "pi:e8-bsum:") {
			addTo(t2ExclSummary)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("pi Convert: %v", err)
	}

	// 1. Exact per-(run, model) parity excluding compaction & branch_summary.
	if len(t1ByModel) != len(t2ExclSummary) {
		t.Fatalf("model count mismatch: Track 1=%+v Track 2 (excl compaction/branch_summary)=%+v", t1ByModel, t2ExclSummary)
	}
	for model, want := range t1ByModel {
		got, ok := t2ExclSummary[model]
		if !ok {
			t.Fatalf("model %q missing from Track 2 output", model)
		}
		if got != want {
			t.Errorf("per-(run,model) parity mismatch for %q: Track 2=%+v Track 1=%+v", model, got, want)
		}
	}

	// 2. Documented divergence: Track 2 includes compaction (+100 in, +20 out, +1 call)
	//    and branch_summary (+60 in, +12 out, +1 call) on anthropic/claude-sonnet-4-5.
	gotSonnetAll := t2All["anthropic/claude-sonnet-4-5"]
	wantSonnetAll := t1ByModel["anthropic/claude-sonnet-4-5"]
	wantSonnetAll.Calls += 2
	wantSonnetAll.Input += 160
	wantSonnetAll.Output += 32
	if gotSonnetAll != wantSonnetAll {
		t.Errorf("Track 2 all-entries totals for anthropic/claude-sonnet-4-5 = %+v, want %+v", gotSonnetAll, wantSonnetAll)
	}
}
