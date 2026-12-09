/*
Copyright 2026 The Scion Authors.
*/

package handlers

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/dialects"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"gopkg.in/yaml.v3"
)

// loadOpencodeHookPayloadFixture reads
// pkg/sciontool/hooks/dialects/testdata/opencode/hook-payloads-2.5.0.jsonl,
// one JSON object per line in the exact shape scion-bridge.js's
// emitHookEvent sends as `sciontool hook --dialect=opencode`'s stdin.
//
// Provenance: this is the real stdin scion-bridge.js wrote to a stub
// `sciontool` binary at capture time, while driving a real npm-installed
// @opencode/cli@2.5.0 (`opencode --standalone --auto --prompt`) through a
// 3-step tool loop (shell, then read, then a final answer with no more tool
// calls) against a local, credential-free mock OpenAI-compatible model server.
// Thirteen records: session.created, session.execution.started, three paired
// session.step.started / session.step.ended records, tool.execute.before/after
// for shell and read, and session.execution.succeeded.
func loadOpencodeHookPayloadFixture(t *testing.T) []map[string]interface{} {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "../../../.."))
	path := filepath.Join(root, "pkg", "sciontool", "hooks", "dialects", "testdata", "opencode", "hook-payloads-2.5.0.jsonl")

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer func() { _ = f.Close() }()

	var records []map[string]interface{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		var data map[string]interface{}
		if err := json.Unmarshal([]byte(line), &data); err != nil {
			t.Fatalf("decode fixture line %q: %v", line, err)
		}
		records = append(records, data)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan fixture: %v", err)
	}
	if len(records) != 13 {
		t.Fatalf("fixture record count = %d, want 13", len(records))
	}
	return records
}

func loadOpencodeDialect(t *testing.T) *dialects.MappingDialect {
	t.Helper()
	specPath := testutil.HarnessDialectPath(t, "opencode")
	md, err := dialects.LoadMappingDialect(specPath)
	if err != nil {
		t.Fatalf("LoadMappingDialect(%s): %v", specPath, err)
	}
	if md.Name() != "opencode" {
		t.Fatalf("dialect name = %q, want opencode", md.Name())
	}
	return md
}

// apiCallTotal sums every gen_ai.api.calls data point, regardless of status.
func apiCallTotal(rm metricdata.ResourceMetrics) int64 {
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetrycontract.MetricAPICalls {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, point := range sum.DataPoints {
				total += point.Value
			}
		}
	}
	return total
}

// TestOpencodeDialectFixtureDrivesCanonicalUsage drives hook-payloads-2.5.0.jsonl
// through harnesses/opencode/dialect.yaml and TelemetryHandler:
//   - session-start, agent-start, agent-end, model-start, model-end, tool-start,
//     tool-end all fire;
//   - N completed LLM steps give gen_ai.api.calls = N (3);
//   - tokens per token_type match the step-ended records, with output already
//     summed with reasoning by the bridge (design §3.2) and no double-summing;
//   - tool_input is populated with real shell/read arguments.
func TestOpencodeDialectFixtureDrivesCanonicalUsage(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "opencode")

	md := loadOpencodeDialect(t)
	records := loadOpencodeHookPayloadFixture(t)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	h := NewTelemetryHandler(nil, nil, nil, mp)

	var sessionStarts, agentStarts, agentEnds, modelStarts, modelEnds int
	var toolInputs []string
	var toolSuccesses []bool

	for _, raw := range records {
		event, err := md.Parse(raw)
		if err != nil {
			t.Fatalf("Parse(%v): %v", raw, err)
		}
		switch event.Name {
		case hooks.EventSessionStart:
			sessionStarts++
		case hooks.EventAgentStart:
			agentStarts++
		case hooks.EventAgentEnd:
			agentEnds++
		case hooks.EventModelStart:
			modelStarts++
		case hooks.EventModelEnd:
			modelEnds++
		case hooks.EventToolStart:
			toolInputs = append(toolInputs, event.Data.ToolInput)
		case hooks.EventToolEnd:
			toolSuccesses = append(toolSuccesses, event.Data.Success)
		}
		if err := h.Handle(event); err != nil {
			t.Fatalf("Handle(%v): %v", event, err)
		}
	}

	if sessionStarts != 1 {
		t.Errorf("session-start count = %d, want 1", sessionStarts)
	}
	if agentStarts != 1 {
		t.Errorf("agent-start count = %d, want 1", agentStarts)
	}
	if agentEnds != 1 {
		t.Errorf("agent-end count = %d, want 1", agentEnds)
	}
	if modelStarts != 3 {
		t.Errorf("model-start count = %d, want 3", modelStarts)
	}
	if modelEnds != 3 {
		t.Errorf("model-end count = %d, want 3", modelEnds)
	}
	if len(toolInputs) != 2 {
		t.Fatalf("tool-start count = %d, want 2", len(toolInputs))
	}
	if toolInputs[0] != `{"command":"ls -la"}` {
		t.Errorf("first tool_input = %q, want real shell args", toolInputs[0])
	}
	if toolInputs[1] != `{"path":"/workspace/project/README.md"}` {
		t.Errorf("second tool_input = %q, want real read args", toolInputs[1])
	}
	if len(toolSuccesses) != 2 || !toolSuccesses[0] || !toolSuccesses[1] {
		t.Errorf("tool-end successes = %v, want [true, true]", toolSuccesses)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	if calls := apiCallTotal(rm); calls != 3 {
		t.Errorf("gen_ai.api.calls total = %d, want 3 (N completed LLM steps -> calls = N)", calls)
	}

	totals := usageTokenTotals(rm)
	// Captured step-ended tokens:
	// step1 input=400 output=25+5(reasoning)=30 cache.read=0 reasoning=5;
	// step2 input=516 output=25 cache.read=384 reasoning=0;
	// step3 input=148 output=18 cache.read=1152 reasoning=0.
	wantInput := int64(400 + 516 + 148)
	wantOutput := int64(30 + 25 + 18)
	wantCacheRead := int64(0 + 384 + 1152)
	wantReasoning := int64(5)
	if got := totals[telemetrycontract.TokenTypeInput]; got != wantInput {
		t.Errorf("token_type=input total = %d, want %d", got, wantInput)
	}
	if got := totals[telemetrycontract.TokenTypeOutput]; got != wantOutput {
		t.Errorf("token_type=output total = %d, want %d (already includes reasoning, design §3.2)", got, wantOutput)
	}
	if got := totals[telemetrycontract.TokenTypeCacheRead]; got != wantCacheRead {
		t.Errorf("token_type=cache_read total = %d, want %d", got, wantCacheRead)
	}
	if got := totals[telemetrycontract.TokenTypeReasoning]; got != wantReasoning {
		t.Errorf("token_type=reasoning total = %d, want %d (informational only, not added into output)", got, wantReasoning)
	}
	if got, ok := totals[telemetrycontract.TokenTypeCacheWrite]; ok && got != 0 {
		t.Errorf("token_type=cache_write total = %d, want 0 or absent", got)
	}
}

// TestOpencodeDialectSuppressesUsageWhenSourceUnset pins design D10 (the
// vetting gate): with SCION_USAGE_SOURCE unset, no usage is published, but
// every other hook signal (tool calls, sessions) still is.
func TestOpencodeDialectSuppressesUsageWhenSourceUnset(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_HARNESS", "opencode")
	t.Setenv("SCION_USAGE_SOURCE", "")

	md := loadOpencodeDialect(t)
	records := loadOpencodeHookPayloadFixture(t)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	h := NewTelemetryHandler(nil, nil, nil, mp)

	for _, raw := range records {
		event, err := md.Parse(raw)
		if err != nil {
			t.Fatalf("Parse(%v): %v", raw, err)
		}
		if err := h.Handle(event); err != nil {
			t.Fatalf("Handle(%v): %v", event, err)
		}
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if calls := apiCallTotal(rm); calls != 0 {
		t.Errorf("gen_ai.api.calls total = %d, want 0 when SCION_USAGE_SOURCE is unset (D10)", calls)
	}
	totals := usageTokenTotals(rm)
	for tokenType, n := range totals {
		if n != 0 {
			t.Errorf("token_type=%s total = %d, want 0 when SCION_USAGE_SOURCE is unset (D10)", tokenType, n)
		}
	}
	var toolCalls int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "agent.tool.calls" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, point := range sum.DataPoints {
				toolCalls += point.Value
			}
		}
	}
	if toolCalls != 2 {
		t.Errorf("agent.tool.calls total = %d, want 2 (unaffected by the usage gate)", toolCalls)
	}
}

// TestOpencodeHandlerHasNoDedupeReplayDoubles re-parses and re-handles the
// whole fixture a second time and asserts the canonical totals exactly double.
// Dedupe lives in scion-bridge.js, not in the hook handler.
func TestOpencodeHandlerHasNoDedupeReplayDoubles(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "opencode")

	md := loadOpencodeDialect(t)
	records := loadOpencodeHookPayloadFixture(t)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	h := NewTelemetryHandler(nil, nil, nil, mp)

	replay := func() {
		for _, raw := range records {
			event, err := md.Parse(raw)
			if err != nil {
				t.Fatalf("Parse(%v): %v", raw, err)
			}
			if err := h.Handle(event); err != nil {
				t.Fatalf("Handle(%v): %v", event, err)
			}
		}
	}
	replay()
	replay()

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if calls := apiCallTotal(rm); calls != 6 {
		t.Errorf("gen_ai.api.calls total after replay = %d, want 6 (2x3; dedupe boundary is scion-bridge.js)", calls)
	}
}

// TestOpencodeDialectStepEndMappingOmitsExtractTokensFields guards both
// session.step.ended and session.step.failed against reintroducing
// input_tokens/output_tokens/cached_tokens in `fields:` (dialects/common.go's
// extractTokens runs after `fields:` and reads those top-level keys directly).
func TestOpencodeDialectStepEndMappingOmitsExtractTokensFields(t *testing.T) {
	specPath := testutil.HarnessDialectPath(t, "opencode")

	data, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", specPath, err)
	}
	var spec dialects.MappingDialectSpec
	if err := yaml.Unmarshal(data, &spec); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}

	for _, key := range []string{"session.step.ended", "session.step.failed"} {
		entry, ok := spec.Mappings[key]
		if !ok {
			t.Fatalf("dialect.yaml has no %q mapping", key)
		}
		for _, forbidden := range []string{"input_tokens", "output_tokens", "cached_tokens"} {
			if _, present := entry.Fields[forbidden]; present {
				t.Errorf("%s mapping.fields contains %q; extractTokens (dialects/common.go) reads this key from the top-level payload unconditionally", key, forbidden)
			}
		}
	}
}

// TestOpencodeDialectCacheWriteMapsToNonZeroTokenType covers the cache_write
// mapping path at a non-zero value.
func TestOpencodeDialectCacheWriteMapsToNonZeroTokenType(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "opencode")

	md := loadOpencodeDialect(t)
	payload := map[string]interface{}{
		"hook_event_name":    "session.step.ended",
		"session_id":         "ses_synthetic_cache_write",
		"cache_write_tokens": float64(7),
	}
	event, err := md.Parse(payload)
	if err != nil {
		t.Fatalf("Parse(%v): %v", payload, err)
	}
	if event.Name != hooks.EventModelEnd {
		t.Fatalf("event.Name = %q, want %q", event.Name, hooks.EventModelEnd)
	}
	if event.Data.CacheWriteTokens != 7 {
		t.Fatalf("event.Data.CacheWriteTokens = %d, want 7", event.Data.CacheWriteTokens)
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	h := NewTelemetryHandler(nil, nil, nil, mp)
	if err := h.Handle(event); err != nil {
		t.Fatalf("Handle(%v): %v", event, err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	totals := usageTokenTotals(rm)
	if got := totals[telemetrycontract.TokenTypeCacheWrite]; got != 7 {
		t.Errorf("token_type=cache_write total = %d, want 7", got)
	}
}

// TestOpencodeDialectHasNoSessionErrorMapping guards dialect.yaml's deliberate
// omission of removed V1 event names (`session.error` and `session.idle`).
func TestOpencodeDialectHasNoSessionErrorMapping(t *testing.T) {
	md := loadOpencodeDialect(t)

	for _, rawName := range []string{"session.error", "session.idle"} {
		payload := map[string]interface{}{
			"hook_event_name": rawName,
			"session_id":      "ses_synthetic",
			"error":           "synthetic error",
			"reason":          "error",
		}
		event, err := md.Parse(payload)
		if err != nil {
			t.Fatalf("Parse(%s): %v", rawName, err)
		}
		if event.Name == hooks.EventAgentEnd {
			t.Errorf("%s must not map to agent-end", rawName)
		}
		if event.Name == hooks.EventSessionEnd {
			t.Errorf("%s must not map to session-end", rawName)
		}
		if event.Name != rawName {
			t.Errorf("event.Name = %q, want raw name %q unchanged (no mapping entry exists)", event.Name, rawName)
		}
	}
}

// TestOpencodeDialectCarriesSessionErrorOntoTurnEndSpan verifies that
// session.execution.failed sets codes.Error on agent.turn.end while
// session.execution.succeeded and session.execution.interrupted end cleanly.
func TestOpencodeDialectCarriesSessionErrorOntoTurnEndSpan(t *testing.T) {
	scrubTelemetryEnv(t)
	md := loadOpencodeDialect(t)

	failedPayload := map[string]interface{}{
		"hook_event_name": "session.execution.failed",
		"session_id":      "ses_v2_err",
		"error":           "provider.invalid-request (status 400)",
	}
	event, err := md.Parse(failedPayload)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if event.Name != hooks.EventAgentEnd {
		t.Fatalf("event.Name = %q, want %q", event.Name, hooks.EventAgentEnd)
	}
	if event.Data.Error != "provider.invalid-request (status 400)" {
		t.Errorf("event.Data.Error = %q, want structured error", event.Data.Error)
	}

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	h := NewTelemetryHandler(tp, nil, nil)
	if err := h.Handle(event); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	spans := sr.Ended()
	if len(spans) != 1 {
		t.Fatalf("ended span count = %d, want 1 (one turn, one agent.turn.end)", len(spans))
	}
	if spans[0].Name() != "agent.turn.end" {
		t.Errorf("span name = %q, want agent.turn.end", spans[0].Name())
	}
	if got := spans[0].Status(); got.Code != codes.Error || got.Description != "provider.invalid-request (status 400)" {
		t.Errorf("span status = %+v, want Error with structured error", got)
	}

	clean, err := md.Parse(map[string]interface{}{"hook_event_name": "session.execution.succeeded", "session_id": "ses_clean"})
	if err != nil {
		t.Fatalf("Parse succeeded: %v", err)
	}
	if clean.Name != hooks.EventAgentEnd || clean.Data.Error != "" {
		t.Errorf("clean session.execution.succeeded = (%q, error %q), want agent-end with no error", clean.Name, clean.Data.Error)
	}

	interrupted, err := md.Parse(map[string]interface{}{"hook_event_name": "session.execution.interrupted", "session_id": "ses_int", "reason": "user"})
	if err != nil {
		t.Fatalf("Parse interrupted: %v", err)
	}
	if interrupted.Name != hooks.EventAgentEnd || interrupted.Data.Error != "" || interrupted.Data.Reason != "user" {
		t.Errorf("session.execution.interrupted = (%q, error %q, reason %q), want agent-end with reason=user and no error", interrupted.Name, interrupted.Data.Error, interrupted.Data.Reason)
	}
}

// TestOpencodeDialectModelLabelFromPayload verifies the bridge's joined
// provider/model wins over SCION_MODEL on gen_ai.api.calls, scion.usage.tokens,
// and gen_ai.api.duration. In in-process replay, session.step.started pairs
// with session.step.ended and records gen_ai.api.duration (note: on
// tool-calling steps OpenCode 2.0 emits session.step.ended after tool
// execution completes, so in-process duration includes tool wall time; in
// production hook-per-process mode gen_ai.api.duration is unpaired/skipped).
func TestOpencodeDialectModelLabelFromPayload(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "opencode")
	t.Setenv("SCION_MODEL", "configured-model-should-lose")

	md := loadOpencodeDialect(t)
	records := loadOpencodeHookPayloadFixture(t)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	h := NewTelemetryHandler(nil, nil, nil, mp)

	for _, raw := range records {
		event, err := md.Parse(raw)
		if err != nil {
			t.Fatalf("Parse(%v): %v", raw, err)
		}
		if (event.Name == hooks.EventModelStart || event.Name == hooks.EventModelEnd) && event.Data.Model != "mockprov/mock-model" {
			t.Errorf("%s event.Data.Model = %q, want mockprov/mock-model", event.Name, event.Data.Model)
		}
		if err := h.Handle(event); err != nil {
			t.Fatalf("Handle: %v", err)
		}
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	durations := float64HistogramDataPoints(rm, "gen_ai.api.duration")
	if len(durations) == 0 {
		t.Fatalf("gen_ai.api.duration has 0 points, want > 0 (session.step.started pairs with session.step.ended)")
	}
	for _, p := range durations {
		got, _ := p.Attributes.Value(attribute.Key(telemetrycontract.ModelLabel))
		if got.AsString() != "mockprov/mock-model" {
			t.Errorf("gen_ai.api.duration model label = %q, want mockprov/mock-model", got.AsString())
		}
	}
	for _, name := range []string{telemetrycontract.MetricAPICalls, telemetrycontract.MetricUsageTokens} {
		points := int64CounterDataPoints(rm, name)
		if len(points) == 0 {
			t.Fatalf("%s has no data points", name)
		}
		for _, p := range points {
			got, _ := p.Attributes.Value(attribute.Key(telemetrycontract.ModelLabel))
			if got.AsString() != "mockprov/mock-model" {
				t.Errorf("%s model label = %q, want mockprov/mock-model (payload over SCION_MODEL)", name, got.AsString())
			}
		}
	}
}

// TestOpencodeDialectStepFailedCountsAndMarksPendingError verifies Q1:
// non-aborted session.step.failed maps to model-end with Failed=true,
// increments LimitsHandler (max_model_calls), records gen_ai.api.calls{status="error"}
// and UsageAnalytics{Status="error", TokenStatus="not_reported"}, writes
// pending harness error in TurnMarkHandler, and returns false from IsTurnEvent
// and isHarnessProgressEvent.
func TestOpencodeDialectStepFailedCountsAndMarksPendingError(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "opencode")

	md := loadOpencodeDialect(t)
	startEv, err := md.Parse(map[string]interface{}{
		"hook_event_name": "session.step.started",
		"session_id":      "ses_fail",
		"model":           "mockprov/llm_error_400",
	})
	if err != nil {
		t.Fatalf("Parse step.started: %v", err)
	}
	failEv, err := md.Parse(map[string]interface{}{
		"hook_event_name": "session.step.failed",
		"session_id":      "ses_fail",
		"model":           "mockprov/llm_error_400",
		"error":           "provider.invalid-request (status 400)",
	})
	if err != nil {
		t.Fatalf("Parse step.failed: %v", err)
	}
	if failEv.Name != hooks.EventModelEnd {
		t.Fatalf("event.Name = %q, want %q", failEv.Name, hooks.EventModelEnd)
	}
	if !failEv.Data.Failed {
		t.Errorf("event.Data.Failed = false, want true")
	}
	if failEv.Data.Error != "provider.invalid-request (status 400)" {
		t.Errorf("event.Data.Error = %q, want structured error", failEv.Data.Error)
	}
	if IsTurnEvent(failEv) {
		t.Errorf("IsTurnEvent(session.step.failed) = true, want false")
	}
	if isHarnessProgressEvent(failEv) {
		t.Errorf("isHarnessProgressEvent(session.step.failed) = true, want false")
	}

	// TelemetryHandler: paired span closes with codes.Error, metric records status="error",
	// and analytics stages Status="error", TokenStatus="not_reported".
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	analytics, outboxDir := hookAnalytics(t)
	th := NewTelemetryHandler(tp, nil, nil, mp)
	th.Analytics = analytics

	if err := th.Handle(startEv); err != nil {
		t.Fatalf("Handle step.started: %v", err)
	}
	if err := th.Handle(failEv); err != nil {
		t.Fatalf("Handle step.failed: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	points := int64CounterDataPoints(rm, telemetrycontract.MetricAPICalls)
	if len(points) != 1 || points[0].Value != 1 {
		t.Fatalf("gen_ai.api.calls points = %+v, want 1 point with value 1", points)
	}
	if st, _ := points[0].Attributes.Value(attribute.Key("status")); st.AsString() != "error" {
		t.Errorf("gen_ai.api.calls status = %q, want error", st.AsString())
	}

	spans := sr.Ended()
	if len(spans) != 1 || spans[0].Status().Code != codes.Error {
		t.Errorf("ended spans = %+v, want 1 span with codes.Error", spans)
	}

	staged := hookStagedEvents(t, outboxDir)
	if len(staged) != 1 {
		t.Fatalf("staged analytics events = %d, want 1", len(staged))
	}
	if staged[0].Status != "error" || staged[0].TokenStatus != telemetrycontract.TokenStatusNotReported {
		t.Errorf("staged = (status=%q, token_status=%q), want (error, not_reported)", staged[0].Status, staged[0].TokenStatus)
	}

	// LimitsHandler increments model_call_count on session.step.failed.
	limitsPath := filepath.Join(t.TempDir(), "agent-limits.json")
	if err := InitLimitsFile(limitsPath, 0, 10, 0, 0); err != nil {
		t.Fatalf("InitLimitsFile: %v", err)
	}
	lh := NewLimitsHandlerWithPath(0, 10, limitsPath)
	if err := lh.Handle(failEv); err != nil {
		t.Fatalf("LimitsHandler.Handle: %v", err)
	}
	rawLimits, err := os.ReadFile(limitsPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", limitsPath, err)
	}
	var limState struct {
		ModelCallCount int `json:"model_call_count"`
	}
	if err := json.Unmarshal(rawLimits, &limState); err != nil {
		t.Fatalf("unmarshal limits: %v", err)
	}
	if limState.ModelCallCount != 1 {
		t.Errorf("model_call_count = %d, want 1", limState.ModelCallCount)
	}

	// TurnMarkHandler writes pending harness error and does not write turn-events.
	markDir := t.TempDir()
	tm := &TurnMarkHandler{
		TurnEventsPath:   filepath.Join(markDir, "turn-events"),
		PendingErrorPath: filepath.Join(markDir, "pending-error.json"),
	}
	if err := tm.Handle(failEv); err != nil {
		t.Fatalf("TurnMarkHandler.Handle: %v", err)
	}
	if _, ok := ReadLastTurnEventAt(tm.TurnEventsPath); ok {
		t.Errorf("TurnMarkHandler unexpectedly wrote turn-events for session.step.failed")
	}
	pending, ok := ReadPendingHarnessError(tm.PendingErrorPath)
	if !ok {
		t.Fatalf("TurnMarkHandler did not write pending harness error")
	}
	if pending.Event != hooks.EventModelEnd {
		t.Errorf("pending.Event = %q, want %q", pending.Event, hooks.EventModelEnd)
	}
}

// TestOpencodeDialectToolEndFailure verifies that tool.execute.after with
// success: false produces a failed tool-end metric and error span status.
func TestOpencodeDialectToolEndFailure(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_HARNESS", "opencode")

	md := loadOpencodeDialect(t)
	startEv, err := md.Parse(map[string]interface{}{
		"hook_event_name": "tool.execute.before",
		"session_id":      "ses_tool_err",
		"tool_name":       "read",
		"tool_input":      `{"path":"/workspace/project/does-not-exist.txt"}`,
	})
	if err != nil {
		t.Fatalf("Parse tool.execute.before: %v", err)
	}
	endEv, err := md.Parse(map[string]interface{}{
		"hook_event_name": "tool.execute.after",
		"session_id":      "ses_tool_err",
		"tool_name":       "read",
		"success":         false,
	})
	if err != nil {
		t.Fatalf("Parse tool.execute.after: %v", err)
	}
	if endEv.Name != hooks.EventToolEnd {
		t.Fatalf("event.Name = %q, want %q", endEv.Name, hooks.EventToolEnd)
	}
	if endEv.Data.Success || !endEv.Data.Failed {
		t.Errorf("tool-end (Success=%v, Failed=%v), want (false, true)", endEv.Data.Success, endEv.Data.Failed)
	}

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	h := NewTelemetryHandler(tp, nil, nil, mp)

	if err := h.Handle(startEv); err != nil {
		t.Fatalf("Handle tool-start: %v", err)
	}
	if err := h.Handle(endEv); err != nil {
		t.Fatalf("Handle tool-end: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	points := int64CounterDataPoints(rm, "agent.tool.calls")
	if len(points) != 1 || points[0].Value != 1 {
		t.Fatalf("agent.tool.calls points = %+v, want 1 point with value 1", points)
	}
	if st, _ := points[0].Attributes.Value(attribute.Key("status")); st.AsString() != "error" {
		t.Errorf("agent.tool.calls status = %q, want error", st.AsString())
	}

	spans := sr.Ended()
	if len(spans) != 1 || spans[0].Status().Code != codes.Error {
		t.Errorf("ended tool spans = %+v, want 1 span with codes.Error", spans)
	}
}

func TestOpencodeDialect_MeasuredZerosAndAnalytics(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "opencode")

	md := loadOpencodeDialect(t)
	analytics, outboxDir := hookAnalytics(t)
	h := NewTelemetryHandler(nil, nil, nil)
	h.Analytics = analytics

	// Step-ended payload shaped like scion-bridge.js output with measured zeros.
	payload := map[string]interface{}{
		"hook_event_name":    "session.step.ended",
		"session_id":         "ses_zero_analytics",
		"model":              "mockprov/mock-model",
		"input_tokens":       float64(400),
		"output_tokens":      float64(30),
		"cached_tokens":      float64(0),
		"cache_write_tokens": float64(0),
		"reasoning_tokens":   float64(5),
	}
	ev, err := md.Parse(payload)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := h.Handle(ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	staged := hookStagedEvents(t, outboxDir)
	if len(staged) != 1 {
		t.Fatalf("staged events = %d, want 1", len(staged))
	}
	got := staged[0]
	if got.TokenStatus != telemetrycontract.TokenStatusReported {
		t.Errorf("TokenStatus = %q, want reported", got.TokenStatus)
	}
	if got.Input == nil || *got.Input != 400 || got.Output == nil || *got.Output != 30 ||
		got.CacheRead == nil || *got.CacheRead != 0 || got.CacheWrite == nil || *got.CacheWrite != 0 ||
		got.Reasoning == nil || *got.Reasoning != 5 {
		t.Errorf("staged tokens = %+v, want 400/30/0/0/5", got)
	}
}
