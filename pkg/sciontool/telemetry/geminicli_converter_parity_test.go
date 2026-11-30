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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/geminicli"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

func makeParityGeminiAPIResponse(
	ts time.Time,
	sessionID, promptID, model string,
	inputPrompt, outputCandidates, cached, thoughts, tool int64,
) *logspb.LogRecord {
	ns := uint64(ts.UnixNano())
	total := inputPrompt + outputCandidates + thoughts + tool
	return &logspb.LogRecord{
		TimeUnixNano:         ns,
		ObservedTimeUnixNano: ns,
		EventName:            geminiCLIAPIResponseEvent,
		Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "API response from " + model + "."}},
		Attributes: []*commonpb.KeyValue{
			{Key: "session.id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: sessionID}}},
			{Key: "prompt_id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: promptID}}},
			{Key: "event.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: geminiCLIAPIResponseEvent}}},
			{Key: "event.timestamp", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: ts.UTC().Format(time.RFC3339Nano)}}},
			{Key: "model", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: model}}},
			{Key: "input_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: inputPrompt}}},
			{Key: "output_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: outputCandidates}}},
			{Key: "cached_content_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: cached}}},
			{Key: "thoughts_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: thoughts}}},
			{Key: "tool_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: tool}}},
			{Key: "total_token_count", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: total}}},
		},
	}
}

// TestGeminiCLIConverter_Track1Track2Parity drives Track 1's real
// geminiCLIUsageRule + UsageAnalytics pipeline on a synthetic OTLP stream
// shaped like testdata/usage/gemini-cli-0.62.0.pb.json, and drives the Track 2
// Gemini CLI Go converter on a matching synthetic JSONL session (including
// tool_token_count > 0, cached tokens, thoughts, subagent model, and a rewound
// call whose API spend still counts). Asserts exact per-(run, model) parity on
// input, output, cache_read, cache_write (=0), reasoning, and call counts.
//
// Track 1 for Gemini CLI carries no per-request ID (SourceIdentityComposite),
// so parity is per-(run, model) and RequestIDScope/RequestIDEvent stay unset.
func TestGeminiCLIConverter_Track1Track2Parity(t *testing.T) {
	setAnalyticsEnv(t, "gemini-cli")

	spec, ok := telemetrycontract.HarnessTrajectorySpecFor("gemini-cli")
	if !ok {
		t.Fatal("HarnessTrajectorySpecFor(gemini-cli) = false, want true")
	}
	if spec.RequestIDScope != "" || spec.RequestIDEvent != "" {
		t.Fatalf("gemini-cli spec must not set RequestIDScope/RequestIDEvent, got %q/%q", spec.RequestIDScope, spec.RequestIDEvent)
	}

	baseTS := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)

	// Track 1: 4 API calls across 2 models:
	// - Call 1 (gemini-2.5-pro): input=1500, cached=1000, output=80, thoughts=20, tool=50
	//   -> canonical: input=550, output=100, cache_read=1000, reasoning=20
	// - Call 2 (gemini-2.5-pro, rewound in session): input=1200, cached=800, output=60, thoughts=15, tool=0
	//   -> canonical: input=400, output=75, cache_read=800, reasoning=15
	// - Call 3 (gemini-2.5-pro, post-rewind): input=2000, cached=1500, output=45, thoughts=10, tool=25
	//   -> canonical: input=525, output=55, cache_read=1500, reasoning=10
	// - Call 4 (gemini-2.5-flash, subagent): input=600, cached=400, output=25, thoughts=5, tool=0
	//   -> canonical: input=200, output=30, cache_read=400, reasoning=5
	resourceLogs := []*logspb.ResourceLogs{
		{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "gemini-cli"}}},
					{Key: "session.id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "sess-main-parity"}}},
				},
			},
			ScopeLogs: []*logspb.ScopeLogs{
				{
					Scope: &commonpb.InstrumentationScope{Name: "gemini-cli"},
					LogRecords: []*logspb.LogRecord{
						makeParityGeminiAPIResponse(baseTS.Add(2*time.Second), "sess-main-parity", "p-1", "gemini-2.5-pro", 1500, 80, 1000, 20, 50),
						makeParityGeminiAPIResponse(baseTS.Add(4*time.Second), "sess-main-parity", "p-2", "gemini-2.5-pro", 1200, 60, 800, 15, 0),
						makeParityGeminiAPIResponse(baseTS.Add(6*time.Second), "sess-main-parity", "p-3", "gemini-2.5-pro", 2000, 45, 1500, 10, 25),
						makeParityGeminiAPIResponse(baseTS.Add(8*time.Second), "sess-sub-parity", "p-4", "gemini-2.5-flash", 600, 25, 400, 5, 0),
					},
				},
			},
		},
	}

	deriver, outbox := analyticsDeriver(t, filepath.Join(t.TempDir(), "ob"), geminiCLIUsageRule{})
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
			t.Errorf("Track 1 gemini-cli event SourceIdentity = %q, want composite", ev.SourceIdentity)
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

	// Track 2: matching synthetic JSONL sessions (including upsert-by-id and $rewindTo).
	mainSession := strings.Join([]string{
		`{"sessionId":"sess-main-parity","startTime":"2026-11-29T18:00:00Z","kind":"main"}`,
		`{"id":"u-1","timestamp":"2026-11-29T18:00:01Z","type":"user","content":[{"text":"Start"}]}`,
		`{"id":"g-1","timestamp":"2026-11-29T18:00:02Z","type":"gemini","content":"Step 1","tokens":{"input":1500,"output":80,"cached":1000,"thoughts":20,"tool":50,"total":1650},"model":"gemini-2.5-pro"}`,
		// Upsert same id g-1 with toolCalls — must NOT double-count!
		`{"id":"g-1","timestamp":"2026-11-29T18:00:02Z","type":"gemini","content":"Step 1","toolCalls":[{"id":"tc-1","name":"run_shell_command","args":{"command":"ls"},"status":"success","result":[{"functionResponse":{"id":"tc-1","name":"run_shell_command","response":{"output":"ok"}}}]}],"tokens":{"input":1500,"output":80,"cached":1000,"thoughts":20,"tool":50,"total":1650},"model":"gemini-2.5-pro"}`,
		`{"id":"u-2","timestamp":"2026-11-29T18:00:03Z","type":"user","content":[{"text":"Draft"}]}`,
		`{"id":"g-2","timestamp":"2026-11-29T18:00:04Z","type":"gemini","content":"Rewound draft","tokens":{"input":1200,"output":60,"cached":800,"thoughts":15,"tool":0,"total":1275},"model":"gemini-2.5-pro"}`,
		`{"$rewindTo":"u-2"}`,
		`{"id":"u-2","timestamp":"2026-11-29T18:00:05Z","type":"user","content":[{"text":"Revised"}]}`,
		`{"id":"g-3","timestamp":"2026-11-29T18:00:06Z","type":"gemini","content":"Final","tokens":{"input":2000,"output":45,"cached":1500,"thoughts":10,"tool":25,"total":2080},"model":"gemini-2.5-pro"}`,
	}, "\n") + "\n"

	subSession := strings.Join([]string{
		`{"sessionId":"sess-sub-parity","startTime":"2026-11-29T18:00:07Z","kind":"subagent","parentSessionId":"sess-main-parity"}`,
		`{"id":"su-1","timestamp":"2026-11-29T18:00:07.5Z","type":"user","content":[{"text":"Sub task"}]}`,
		`{"id":"sg-1","timestamp":"2026-11-29T18:00:08Z","type":"gemini","content":"Sub done","tokens":{"input":600,"output":25,"cached":400,"thoughts":5,"tool":0,"total":630},"model":"gemini-2.5-flash"}`,
	}, "\n") + "\n"

	t2ByModel := map[string]modelTotals{}
	err := geminicli.New().Convert(context.Background(), convert.Input{
		HarnessVersion: "0.71.1",
		Files: []convert.File{
			{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-main.jsonl",
				Generation:         0,
				Reader:             strings.NewReader(mainSession),
			},
			{
				NativeRelativePath: ".gemini/tmp/workspace/chats/session-sub.jsonl",
				Generation:         0,
				Reader:             strings.NewReader(subSession),
			},
		},
	}, func(rec convert.Record) error {
		if rec.Type != convert.RecordTypeUsage || rec.Usage == nil {
			return nil
		}
		u := rec.Usage
		if u.NativeRequestIDRaw != "" {
			t.Errorf("Track 2 gemini-cli usage unexpectedly set NativeRequestIDRaw=%q", u.NativeRequestIDRaw)
		}
		if u.CacheWrite != nil {
			t.Errorf("Track 2 gemini-cli usage unexpectedly set CacheWrite=%d", *u.CacheWrite)
		}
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
		if u.Reasoning != nil {
			tot.Reasoning += *u.Reasoning
		}
		t2ByModel[u.Model] = tot
		return nil
	})
	if err != nil {
		t.Fatalf("geminicli Convert failed: %v", err)
	}

	if len(t1ByModel) != 2 || len(t2ByModel) != 2 {
		t.Fatalf("model count mismatch: t1=%+v t2=%+v", t1ByModel, t2ByModel)
	}
	for model, want := range t1ByModel {
		got, ok := t2ByModel[model]
		if !ok {
			t.Fatalf("model %q missing from Track 2 totals", model)
		}
		if got != want {
			t.Errorf("per-model parity mismatch for %q:\n  Track 2 = %+v\n  Track 1 = %+v", model, got, want)
		}
	}
}
