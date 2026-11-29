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

package telemetry

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/codex"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

func makeParityCodexResponseCompleted(
	ts time.Time,
	convID, model string,
	inputInclusive, outputInclusive, cached, cacheWrite, reasoning int64,
) *logspb.LogRecord {
	ns := uint64(ts.UnixNano())
	return &logspb.LogRecord{
		TimeUnixNano:         ns,
		ObservedTimeUnixNano: ns,
		EventName:            codexUsageEventName,
		Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: codexUsageEventName}},
		Attributes: []*commonpb.KeyValue{
			{Key: "event.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: codexUsageEventName}}},
			{Key: "event.kind", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: codexUsageEventKind}}},
			{Key: "event.timestamp", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: ts.UTC().Format(time.RFC3339Nano)}}},
			{Key: "conversation.id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: convID}}},
			{Key: "model", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: model}}},
			{Key: "input_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: strconv.FormatInt(inputInclusive, 10)}}},
			{Key: "output_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: strconv.FormatInt(outputInclusive, 10)}}},
			{Key: "cached_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: strconv.FormatInt(cached, 10)}}},
			{Key: "cache_write_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: strconv.FormatInt(cacheWrite, 10)}}},
			{Key: "reasoning_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: strconv.FormatInt(reasoning, 10)}}},
		},
	}
}

// TestCodexConverter_Track1Track2Parity drives Track 1's real codexUsageRule +
// UsageAnalytics pipeline on a synthetic OTLP stream matching the
// codex-0.160.0.pb.json wire shape, and drives the Track 2 Codex Go converter
// on the matching synthetic rollout, asserting exact per-(run, model) parity
// on input, cache_read, cache_write, output, reasoning, and call counts.
//
// Track 1 for Codex carries no per-request ID (SourceIdentityComposite), so
// parity is per-(run, model) and RequestIDScope/RequestIDEvent stay unset.
func TestCodexConverter_Track1Track2Parity(t *testing.T) {
	setAnalyticsEnv(t, "codex")

	spec, ok := telemetrycontract.HarnessTrajectorySpecFor("codex")
	if !ok {
		t.Fatal("HarnessTrajectorySpecFor(codex) = false, want true")
	}
	if spec.RequestIDScope != "" || spec.RequestIDEvent != "" {
		t.Fatalf("codex spec must not set RequestIDScope/RequestIDEvent, got %q/%q", spec.RequestIDScope, spec.RequestIDEvent)
	}

	baseTS := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)

	// Track 1: 3 calls across 2 models (2 main-session calls on gpt-5.1-codex,
	// 1 subagent call on gpt-5.1-codex-mini).
	resourceLogs := []*logspb.ResourceLogs{
		{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "codex_exec"}}},
					{Key: "service.version", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "0.172.0"}}},
				},
			},
			ScopeLogs: []*logspb.ScopeLogs{
				{
					Scope: &commonpb.InstrumentationScope{Name: "codex_otel.log_only"},
					LogRecords: []*logspb.LogRecord{
						makeParityCodexResponseCompleted(baseTS.Add(2*time.Second), "conv-main", "gpt-5.1-codex", 1500, 80, 1000, 200, 20),
						makeParityCodexResponseCompleted(baseTS.Add(5*time.Second), "conv-main", "gpt-5.1-codex", 2000, 50, 1600, 0, 10),
						makeParityCodexResponseCompleted(baseTS.Add(8*time.Second), "conv-sub", "gpt-5.1-codex-mini", 600, 25, 400, 0, 5),
					},
				},
			},
		},
	}

	deriver, outbox := analyticsDeriver(t, filepath.Join(t.TempDir(), "ob"), codexUsageRule{})
	feed(deriver, resourceLogs)

	type modelTotals struct {
		Input      int64
		Output     int64
		CacheRead  int64
		CacheWrite int64
		Reasoning  int64
		Calls      int64
	}
	t1ByModel := map[string]modelTotals{}
	for _, ev := range stagedEvents(t, outbox) {
		if ev.SourceIdentity != telemetrycontract.SourceIdentityComposite {
			t.Errorf("Track 1 codex event SourceIdentity = %q, want composite", ev.SourceIdentity)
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

	// Track 2: matching synthetic rollout (main + subagent).
	mainRollout := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:00Z","type":"session_meta","ordinal":0,"payload":{"id":"conv-main","cli_version":"0.172.0","source":"cli"}}`,
		`{"timestamp":"2026-11-29T18:00:01Z","type":"turn_context","ordinal":1,"payload":{"turn_id":"t1","model":"gpt-5.1-codex"}}`,
		`{"timestamp":"2026-11-29T18:00:01.5Z","type":"response_item","ordinal":2,"payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Step 1"}]}}`,
		`{"timestamp":"2026-11-29T18:00:02Z","type":"token_usage_record","ordinal":3,"payload":{"thread_id":"conv-main","response_id":"resp_p1","usage":{"input_tokens":1500,"cached_input_tokens":1000,"cache_write_input_tokens":200,"output_tokens":80,"reasoning_output_tokens":20,"total_tokens":1580}}}`,
		`{"timestamp":"2026-11-29T18:00:02.1Z","type":"event_msg","ordinal":4,"payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1500,"cached_input_tokens":1000,"cache_write_input_tokens":200,"output_tokens":80,"reasoning_output_tokens":20,"total_tokens":1580},"last_token_usage":{"input_tokens":1500,"cached_input_tokens":1000,"cache_write_input_tokens":200,"output_tokens":80,"reasoning_output_tokens":20,"total_tokens":1580}}}}`,
		`{"timestamp":"2026-11-29T18:00:04.5Z","type":"response_item","ordinal":5,"payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Step 2"}]}}`,
		`{"timestamp":"2026-11-29T18:00:05Z","type":"token_usage_record","ordinal":6,"payload":{"thread_id":"conv-main","response_id":"resp_p2","usage":{"input_tokens":2000,"cached_input_tokens":1600,"cache_write_input_tokens":0,"output_tokens":50,"reasoning_output_tokens":10,"total_tokens":2050}}}`,
	}, "\n") + "\n"

	subRollout := strings.Join([]string{
		`{"timestamp":"2026-11-29T18:00:06Z","type":"session_meta","ordinal":0,"payload":{"id":"conv-sub","cli_version":"0.172.0","source":{"subagent":{"thread_spawn":{"parent_thread_id":"conv-main","agent_nickname":"sub1"}}}}}`,
		`{"timestamp":"2026-11-29T18:00:07Z","type":"turn_context","ordinal":1,"payload":{"turn_id":"st1","model":"gpt-5.1-codex-mini"}}`,
		`{"timestamp":"2026-11-29T18:00:07.5Z","type":"response_item","ordinal":2,"payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Sub step"}]}}`,
		`{"timestamp":"2026-11-29T18:00:08Z","type":"token_usage_record","ordinal":3,"payload":{"thread_id":"conv-sub","response_id":"resp_sub_1","usage":{"input_tokens":600,"cached_input_tokens":400,"cache_write_input_tokens":0,"output_tokens":25,"reasoning_output_tokens":5,"total_tokens":625}}}`,
	}, "\n") + "\n"

	t2ByModel := map[string]modelTotals{}
	err := codex.New().Convert(context.Background(), convert.Input{
		Files: []convert.File{
			{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-main.jsonl",
				Reader:             strings.NewReader(mainRollout),
			},
			{
				NativeRelativePath: ".codex/sessions/2026/11/29/rollout-sub.jsonl",
				Reader:             strings.NewReader(subRollout),
			},
		},
		RunID:   "run-codex-parity",
		AgentID: "agent-codex-parity",
	}, func(rec convert.Record) error {
		if rec.Type != convert.RecordTypeUsage || rec.Usage == nil {
			return nil
		}
		u := rec.Usage
		tot := t2ByModel[u.Model]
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
		t2ByModel[u.Model] = tot
		return nil
	})
	if err != nil {
		t.Fatalf("codex Convert: %v", err)
	}

	if len(t1ByModel) != 2 || len(t2ByModel) != 2 {
		t.Fatalf("model count mismatch: Track 1=%+v Track 2=%+v", t1ByModel, t2ByModel)
	}
	for model, want := range t1ByModel {
		got, ok := t2ByModel[model]
		if !ok {
			t.Fatalf("model %q missing from Track 2 output", model)
		}
		if got != want {
			t.Errorf("per-(run,model) parity mismatch for %q: Track 2=%+v Track 1=%+v", model, got, want)
		}
	}
}
