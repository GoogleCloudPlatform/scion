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
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

func makeParityClaudeAPIRequest(ts time.Time, reqID, model string, input, output, cacheRead, cacheWrite int64) *logspb.LogRecord {
	ns := uint64(ts.UnixNano())
	return &logspb.LogRecord{
		TimeUnixNano:         ns,
		ObservedTimeUnixNano: ns,
		Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "claude_code.api_request"}},
		Attributes: []*commonpb.KeyValue{
			{Key: "event.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "api_request"}}},
			{Key: "event.timestamp", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: ts.UTC().Format(time.RFC3339Nano)}}},
			{Key: "request_id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: reqID}}},
			{Key: "model", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: model}}},
			{Key: "input_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: input}}},
			{Key: "output_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: output}}},
			{Key: "cache_read_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: cacheRead}}},
			{Key: "cache_creation_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: cacheWrite}}},
		},
	}
}

func makeParityClaudeAPIError(ts time.Time, reqID string) *logspb.LogRecord {
	ns := uint64(ts.UnixNano())
	return &logspb.LogRecord{
		TimeUnixNano:         ns,
		ObservedTimeUnixNano: ns,
		Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "claude_code.api_error"}},
		Attributes: []*commonpb.KeyValue{
			{Key: "event.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "api_error"}}},
			{Key: "event.timestamp", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: ts.UTC().Format(time.RFC3339Nano)}}},
			{Key: "request_id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: reqID}}},
		},
	}
}

// TestClaudeConverter_Track1Track2Parity enforces the Sub-Gate 7a” parity
// contract (contract-v3 §E) by driving Track 1's actual production
// claudeUsageRule + logRecordIdentity + UsageAnalytics path with real-shaped
// OTLP ResourceLogs (one api_request per request_id, no fabricated IDs) and
// comparing against the Track 2 Claude Go converter on the matching fixture:
//
//  1. Per-rid1 parity (excluding error rows): Track 1's event totals for each
//     rid1 equal the SUM of all Track 2 usage_records sharing that rid1 (so
//     multi-iteration requests like req_01ITER... sum their advisor + message
//     rows to match Track 1's single api_request event).
//  2. Per-(run, model) parity (excluding iterations requests): documented
//     divergence because Track 1 attributes one model per request while Track 2
//     expands per-iteration models. All non-iteration requests match per model.
//  3. Error rows are excluded from per-rid1 parity (Track 1 hashes api_error
//     with event="api_error"; contract D3 hashes Track 2 with "api_request").
func TestClaudeConverter_Track1Track2Parity(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "agent-parity-1")
	t.Setenv("SCION_PROJECT_ID", "proj-parity-1")
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv("SCION_LAUNCH_ID", "launch-parity-1")
	t.Setenv("SCION_BROKER_ID", "broker-parity-1")
	t.Setenv("SCION_MODEL", "")

	baseTS := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	const iterReqID = "req_01ITER00000000000001"
	iterRID := telemetrycontract.NativeRequestIDHashForHarness("claude", iterReqID)

	// Real Claude OTLP shape: exactly ONE api_request per request_id.
	resourceLogs := []*logspb.ResourceLogs{
		{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "claude-code"}}},
					{Key: "service.version", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "2.1.296"}}},
				},
			},
			ScopeLogs: []*logspb.ScopeLogs{
				{
					Scope: &commonpb.InstrumentationScope{
						Name:    telemetrycontract.ClaudeRequestIDScope,
						Version: "2.1.296",
					},
					LogRecords: []*logspb.LogRecord{
						// Streaming multi-chunk message (msg_01A, collapsed max):
						makeParityClaudeAPIRequest(baseTS.Add(2*time.Second), "req_01ALPHA0000000000001", "claude-sonnet-4-6", 120, 45, 80, 25),
						// Iterations message (msg_02ITER): ONE OTLP api_request under primary model
						// carrying combined totals (80+120=200 in, 20+40=60 out, 10+30=40 cr, 0+5=5 cw):
						makeParityClaudeAPIRequest(baseTS.Add(6*time.Second), iterReqID, "claude-sonnet-4-6", 200, 60, 40, 5),
						// API error:
						makeParityClaudeAPIError(baseTS.Add(8*time.Second), "req_01ERR000000000000001"),
						// Subagent call:
						makeParityClaudeAPIRequest(baseTS.Add(5*time.Second), "req_01SUB000000000000001", "claude-haiku-4-5", 50, 12, 10, 0),
						// Second session call:
						makeParityClaudeAPIRequest(baseTS.Add(5*time.Minute+2*time.Second), "req_01BETA00000000000001", "claude-sonnet-4-6", 60, 18, 20, 0),
					},
				},
			},
		},
	}

	d, outbox := analyticsDeriver(t, t.TempDir(), claudeUsageRule{})
	feed(d, resourceLogs)
	t1Events := stagedEvents(t, outbox)
	if len(t1Events) != 5 {
		t.Fatalf("Track 1 emitted %d events, want 5", len(t1Events))
	}

	// Load the matching Track 2 Claude fixtures from pkg/trajectory/convert/claude/testdata/.
	fixtureRoot := filepath.Join("..", "..", "trajectory", "convert", "claude", "testdata")
	specs := []struct {
		rel  string
		disk string
	}{
		{".claude/projects/-workspace/sess-alpha.jsonl", filepath.Join(fixtureRoot, "sess-alpha.jsonl")},
		{".claude/projects/-workspace/sess-alpha/subagents/agent-sub01.jsonl", filepath.Join(fixtureRoot, "sess-alpha", "subagents", "agent-sub01.jsonl")},
		{".claude/projects/-workspace/sess-beta.jsonl", filepath.Join(fixtureRoot, "sess-beta.jsonl")},
	}
	var files []convert.File
	for _, s := range specs {
		raw, err := os.ReadFile(s.disk)
		if err != nil {
			t.Fatalf("read fixture %s: %v", s.disk, err)
		}
		files = append(files, convert.File{
			NativeRelativePath: s.rel,
			Reader:             bytes.NewReader(raw),
		})
	}

	var t2Usage []*telemetrycontract.UsageRecordInput
	atifRIDs := map[string]bool{}
	if err := claude.New().Convert(context.Background(), convert.Input{
		Files:          files,
		HarnessVersion: "2.1.296",
		RunID:          "run-parity-1",
	}, func(rec convert.Record) error {
		if rec.Type == convert.RecordTypeUsage && rec.Usage != nil {
			u := *rec.Usage
			t2Usage = append(t2Usage, &u)
		}
		if rec.Type == convert.RecordTypeATIFStep && rec.ATIFStep != nil && rec.ATIFStep.Metrics != nil {
			if scionExtra, ok := rec.ATIFStep.Metrics.Extra["scion"].(map[string]any); ok {
				if nid, ok := scionExtra["native_request_id"].(string); ok && nid != "" {
					atifRIDs[nid] = true
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("claude.Convert: %v", err)
	}

	type tokenTotals struct {
		Input, Output, CacheRead, CacheWrite int64
	}
	type modelTotals struct {
		Calls                                int64
		Input, Output, CacheRead, CacheWrite int64
	}

	// 1. Per-rid1 parity (excluding error rows): Track 1 event vs SUM of Track 2 rows sharing that rid1.
	t1ByRID := map[string]tokenTotals{}
	t1ByModelNoIter := map[string]modelTotals{}
	for _, ev := range t1Events {
		if !strings.HasPrefix(ev.SourceEventID, "rid1:") {
			t.Fatalf("Track 1 event model=%q status=%q missing rid1: identity (got %q)", ev.Model, ev.Status, ev.SourceEventID)
		}
		if ev.Status != "error" {
			cur := t1ByRID[ev.SourceEventID]
			if ev.Input != nil {
				cur.Input += *ev.Input
			}
			if ev.Output != nil {
				cur.Output += *ev.Output
			}
			if ev.CacheRead != nil {
				cur.CacheRead += *ev.CacheRead
			}
			if ev.CacheWrite != nil {
				cur.CacheWrite += *ev.CacheWrite
			}
			t1ByRID[ev.SourceEventID] = cur
		}
		// Exclude iterations requests from per-(run, model) parity (documented divergence).
		if ev.SourceEventID == iterRID {
			continue
		}
		mt := t1ByModelNoIter[ev.Model]
		mt.Calls += ev.Calls
		if ev.Input != nil {
			mt.Input += *ev.Input
		}
		if ev.Output != nil {
			mt.Output += *ev.Output
		}
		if ev.CacheRead != nil {
			mt.CacheRead += *ev.CacheRead
		}
		if ev.CacheWrite != nil {
			mt.CacheWrite += *ev.CacheWrite
		}
		t1ByModelNoIter[ev.Model] = mt
	}

	t2ByRID := map[string]tokenTotals{}
	t2ByModelNoIter := map[string]modelTotals{}
	for _, u := range t2Usage {
		rid := telemetrycontract.NativeRequestIDHashForHarness("claude", u.NativeRequestIDRaw)
		if u.Status != telemetrycontract.UsageRecordStatusError {
			if rid == "" {
				t.Fatalf("Track 2 non-error record %s missing rid1:", u.DedupeKey)
			}
			cur := t2ByRID[rid]
			if u.Input != nil {
				cur.Input += *u.Input
			}
			if u.Output != nil {
				cur.Output += *u.Output
			}
			if u.CacheRead != nil {
				cur.CacheRead += *u.CacheRead
			}
			if u.CacheWrite != nil {
				cur.CacheWrite += *u.CacheWrite
			}
			t2ByRID[rid] = cur
		}
		if strings.Contains(u.DedupeKey, ":iter:") {
			continue
		}
		mt := t2ByModelNoIter[u.Model]
		mt.Calls += u.Calls
		if u.Input != nil {
			mt.Input += *u.Input
		}
		if u.Output != nil {
			mt.Output += *u.Output
		}
		if u.CacheRead != nil {
			mt.CacheRead += *u.CacheRead
		}
		if u.CacheWrite != nil {
			mt.CacheWrite += *u.CacheWrite
		}
		t2ByModelNoIter[u.Model] = mt
	}

	// Verify exact per-rid1 set equality and token-sum equality.
	if len(t2ByRID) != len(t1ByRID) {
		t.Fatalf("non-error rid1 set size mismatch: Track 2=%d Track 1=%d", len(t2ByRID), len(t1ByRID))
	}
	for rid, want := range t1ByRID {
		got, ok := t2ByRID[rid]
		if !ok {
			t.Fatalf("Track 1 rid1 %q missing from Track 2", rid)
		}
		if got != want {
			t.Fatalf("per-rid1 parity mismatch for %q: Track 2 sum=%+v Track 1=%+v", rid, got, want)
		}
		if !atifRIDs[rid] {
			t.Fatalf("Track 1 rid1 %q missing from ATIF step metrics.extra.scion.native_request_id", rid)
		}
	}

	// Verify exact per-(run, model) parity for all non-iteration requests.
	if len(t2ByModelNoIter) != len(t1ByModelNoIter) {
		t.Fatalf("non-iteration model set mismatch: Track 2=%+v Track 1=%+v", t2ByModelNoIter, t1ByModelNoIter)
	}
	for model, want := range t1ByModelNoIter {
		got, ok := t2ByModelNoIter[model]
		if !ok {
			t.Fatalf("missing model %q in Track 2 non-iteration totals", model)
		}
		if got != want {
			t.Fatalf("per-(run,model) parity mismatch for %q: Track 2=%+v Track 1=%+v", model, got, want)
		}
	}
}

// TestClaudeConverter_Track1Track2Parity_VertexAndBedrock proves that Vertex
// (req_vrtx_...) and Bedrock (req_bdrk_...) request IDs produce identical rid1:
// identifiers and matching per-rid1 token totals in Track 1 and in the Track 2
// Claude converter.
func TestClaudeConverter_Track1Track2Parity_VertexAndBedrock(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "agent-parity-vb")
	t.Setenv("SCION_PROJECT_ID", "proj-parity-vb")
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv("SCION_LAUNCH_ID", "launch-parity-vb")
	t.Setenv("SCION_BROKER_ID", "broker-parity-vb")
	t.Setenv("SCION_MODEL", "")

	baseTS := time.Date(2026, 11, 29, 15, 0, 44, 0, time.UTC)
	const (
		vrtxReq1 = "req_vrtx_011VRTX00000000000000001"
		vrtxReq2 = "req_vrtx_011VRTX00000000000000002"
		bdrkReq1 = "req_bdrk_011BDRK00000000000000001"
	)

	resourceLogs := []*logspb.ResourceLogs{
		{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "claude-code"}}},
					{Key: "service.version", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "2.1.332"}}},
				},
			},
			ScopeLogs: []*logspb.ScopeLogs{
				{
					Scope: &commonpb.InstrumentationScope{
						Name:    telemetrycontract.ClaudeRequestIDScope,
						Version: "2.1.332",
					},
					LogRecords: []*logspb.LogRecord{
						makeParityClaudeAPIRequest(baseTS.Add(2*time.Second), vrtxReq1, "claude-haiku-4-5-20251001", 10, 309, 0, 18719),
						makeParityClaudeAPIRequest(baseTS.Add(4*time.Second), vrtxReq2, "claude-haiku-4-5-20251001", 5, 87, 18719, 382),
						makeParityClaudeAPIRequest(baseTS.Add(6*time.Second), bdrkReq1, "claude-sonnet-4-6", 20, 42, 1000, 128),
					},
				},
			},
		},
	}

	d, outbox := analyticsDeriver(t, t.TempDir(), claudeUsageRule{})
	feed(d, resourceLogs)
	t1Events := stagedEvents(t, outbox)
	if len(t1Events) != 3 {
		t.Fatalf("Track 1 emitted %d events, want 3", len(t1Events))
	}

	vertexFixturePath := filepath.Join("..", "..", "trajectory", "convert", "claude", "testdata", "sess-vertex.jsonl")
	vertexBytes, err := os.ReadFile(vertexFixturePath)
	if err != nil {
		t.Fatalf("read %s: %v", vertexFixturePath, err)
	}
	bedrockJSONL := strings.Join([]string{
		`{"type":"user","uuid":"bk-u-001","sessionId":"sess-bedrock","version":"2.1.332","timestamp":"2026-11-29T15:00:49Z","message":{"role":"user","content":"Synthetic Bedrock prompt."}}`,
		`{"type":"assistant","uuid":"bk-a-001","sessionId":"sess-bedrock","version":"2.1.332","timestamp":"2026-11-29T15:00:50Z","requestId":"` + bdrkReq1 + `","message":{"id":"msg_bdrk_011BDRK00000000000000001","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":"Synthetic Bedrock reply."}],"usage":{"input_tokens":20,"output_tokens":42,"cache_read_input_tokens":1000,"cache_creation_input_tokens":128}}}`,
		"",
	}, "\n")

	var t2Usage []*telemetrycontract.UsageRecordInput
	atifRIDs := map[string]bool{}
	if err := claude.New().Convert(context.Background(), convert.Input{
		Files: []convert.File{
			{NativeRelativePath: ".claude/projects/-workspace/sess-vertex.jsonl", Reader: bytes.NewReader(vertexBytes)},
			{NativeRelativePath: ".claude/projects/-workspace/sess-bedrock.jsonl", Reader: strings.NewReader(bedrockJSONL)},
		},
		HarnessVersion: "2.1.332",
		RunID:          "run-parity-vb",
	}, func(rec convert.Record) error {
		if rec.Type == convert.RecordTypeUsage && rec.Usage != nil {
			u := *rec.Usage
			t2Usage = append(t2Usage, &u)
		}
		if rec.Type == convert.RecordTypeATIFStep && rec.ATIFStep != nil && rec.ATIFStep.Metrics != nil {
			if scionExtra, ok := rec.ATIFStep.Metrics.Extra["scion"].(map[string]any); ok {
				if nid, ok := scionExtra["native_request_id"].(string); ok && nid != "" {
					atifRIDs[nid] = true
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("claude.Convert: %v", err)
	}

	type tokenTotals struct {
		Input, Output, CacheRead, CacheWrite int64
	}
	t1ByRID := map[string]tokenTotals{}
	for _, ev := range t1Events {
		if ev.SourceIdentity != telemetrycontract.SourceIdentityRequestID || !strings.HasPrefix(ev.SourceEventID, "rid1:") {
			t.Fatalf("Track 1 event missing rid1: identity: %+v", ev)
		}
		t1ByRID[ev.SourceEventID] = tokenTotals{
			Input:      *ev.Input,
			Output:     *ev.Output,
			CacheRead:  *ev.CacheRead,
			CacheWrite: *ev.CacheWrite,
		}
	}

	t2ByRID := map[string]tokenTotals{}
	for _, u := range t2Usage {
		rid := telemetrycontract.NativeRequestIDHashForHarness("claude", u.NativeRequestIDRaw)
		if !strings.HasPrefix(rid, "rid1:") {
			t.Fatalf("Track 2 record %s missing rid1: (raw=%q)", u.DedupeKey, u.NativeRequestIDRaw)
		}
		t2ByRID[rid] = tokenTotals{
			Input:      *u.Input,
			Output:     *u.Output,
			CacheRead:  *u.CacheRead,
			CacheWrite: *u.CacheWrite,
		}
	}

	if len(t1ByRID) != 3 || len(t2ByRID) != 3 {
		t.Fatalf("rid1 count mismatch: Track 1=%d Track 2=%d, want 3", len(t1ByRID), len(t2ByRID))
	}
	for rid, want := range t1ByRID {
		got, ok := t2ByRID[rid]
		if !ok {
			t.Fatalf("Track 1 rid1 %q missing from Track 2", rid)
		}
		if got != want {
			t.Fatalf("per-rid1 parity mismatch for %q: Track 2=%+v Track 1=%+v", rid, got, want)
		}
		if !atifRIDs[rid] {
			t.Fatalf("Track 1 rid1 %q missing from ATIF step metrics.extra.scion.native_request_id", rid)
		}
	}
}
