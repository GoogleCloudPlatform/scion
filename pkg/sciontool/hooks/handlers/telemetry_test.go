/*
Copyright 2025 The Scion Authors.
*/

package handlers

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestNewTelemetryHandler(t *testing.T) {
	scrubTelemetryEnv(t)
	// Test with nil TracerProvider (should use noop)
	h := NewTelemetryHandler(nil, nil, nil)
	if h == nil {
		t.Fatal("NewTelemetryHandler should not return nil")
	}
	if h.tracer == nil {
		t.Error("handler should have a tracer (even if noop)")
	}
}

func TestNewTelemetryHandler_AcceptsLegacyRedactorArgument(t *testing.T) {
	scrubTelemetryEnv(t)
	redactor := telemetry.NewRedactor(telemetry.RedactionConfig{
		Redact: []string{"prompt"},
		Hash:   []string{"session_id"},
	})

	h := NewTelemetryHandler(nil, nil, redactor)
	if h == nil {
		t.Fatal("NewTelemetryHandler should not return nil")
	}
}

func TestTelemetryHandler_HandleNilEvent(t *testing.T) {
	scrubTelemetryEnv(t)
	h := NewTelemetryHandler(nil, nil, nil)

	// Should not panic on nil event
	err := h.Handle(nil)
	if err != nil {
		t.Errorf("Handle(nil) should not return error, got: %v", err)
	}
}

func TestTelemetryHandler_MetricAttrsPreferCanonicalProject(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_PROJECT_ID", "canonical-project")
	h := NewTelemetryHandler(nil, nil, nil)
	attrs := h.metricAttrs()
	foundProject := false
	for _, attr := range attrs {
		if string(attr.Key) == "project_id" {
			foundProject = true
			if attr.Value.AsString() != "canonical-project" {
				t.Fatalf("project_id = %q, want canonical-project", attr.Value.AsString())
			}
		}
	}
	if !foundProject {
		t.Fatal("project_id metric dimension missing")
	}
}

func TestTelemetryHandler_HandleUnknownEvent(t *testing.T) {
	scrubTelemetryEnv(t)
	h := NewTelemetryHandler(nil, nil, nil)

	event := &hooks.Event{
		Name: "unknown-event-type",
		Data: hooks.EventData{},
	}

	err := h.Handle(event)
	if err != nil {
		t.Errorf("Handle should not return error for unknown event, got: %v", err)
	}
}

func TestTelemetryHandler_HandleToolStart(t *testing.T) {
	scrubTelemetryEnv(t)
	h := NewTelemetryHandler(nil, nil, nil)

	event := &hooks.Event{
		Name:    hooks.EventToolStart,
		RawName: "PreToolUse",
		Dialect: "claude",
		Data: hooks.EventData{
			ToolName:  "Bash",
			ToolInput: "ls -la",
		},
	}

	err := h.Handle(event)
	if err != nil {
		t.Errorf("Handle should not return error, got: %v", err)
	}
}

func TestTelemetryHandler_HandleToolStartEnd(t *testing.T) {
	scrubTelemetryEnv(t)
	h := NewTelemetryHandler(nil, nil, nil)

	// Start event
	startEvent := &hooks.Event{
		Name: hooks.EventToolStart,
		Data: hooks.EventData{
			ToolName:  "Bash",
			ToolInput: "ls -la",
		},
	}
	if err := h.Handle(startEvent); err != nil {
		t.Errorf("Handle start should not return error, got: %v", err)
	}

	// End event
	endEvent := &hooks.Event{
		Name: hooks.EventToolEnd,
		Data: hooks.EventData{
			ToolName:   "Bash",
			ToolOutput: "file1.txt\nfile2.txt",
			Success:    true,
		},
	}
	if err := h.Handle(endEvent); err != nil {
		t.Errorf("Handle end should not return error, got: %v", err)
	}
}

func TestTelemetryHandler_HandleSessionEvents(t *testing.T) {
	scrubTelemetryEnv(t)
	h := NewTelemetryHandler(nil, nil, nil)

	events := []struct {
		name string
		data hooks.EventData
	}{
		{hooks.EventSessionStart, hooks.EventData{SessionID: "sess-123", Source: "cli"}},
		{hooks.EventPromptSubmit, hooks.EventData{Prompt: "Hello, world!"}},
		{hooks.EventModelStart, hooks.EventData{}},
		{hooks.EventModelEnd, hooks.EventData{Success: true}},
		{hooks.EventSessionEnd, hooks.EventData{Reason: "user_exit"}},
	}

	for _, tc := range events {
		event := &hooks.Event{
			Name: tc.name,
			Data: tc.data,
		}
		if err := h.Handle(event); err != nil {
			t.Errorf("Handle(%s) should not return error, got: %v", tc.name, err)
		}
	}
}

func TestTelemetryHandler_Flush(t *testing.T) {
	scrubTelemetryEnv(t)
	h := NewTelemetryHandler(nil, nil, nil)

	// Start some events without ending them
	_ = h.Handle(&hooks.Event{
		Name: hooks.EventToolStart,
		Data: hooks.EventData{ToolName: "Bash"},
	})
	_ = h.Handle(&hooks.Event{
		Name: hooks.EventModelStart,
		Data: hooks.EventData{},
	})

	// Flush should clean up all in-progress spans
	h.Flush()

	// Verify spanStore is empty by trying to end the spans (should create new single spans)
	// This is a bit indirect but tests the cleanup happened
}

func TestSpanMapping(t *testing.T) {
	scrubTelemetryEnv(t)
	expectedMappings := map[string]string{
		hooks.EventSessionStart:     "agent.session.start",
		hooks.EventSessionEnd:       "agent.session.end",
		hooks.EventToolStart:        "agent.tool.call",
		hooks.EventToolEnd:          "agent.tool.result",
		hooks.EventPromptSubmit:     "agent.user.prompt",
		hooks.EventModelStart:       "gen_ai.api.request",
		hooks.EventModelEnd:         "gen_ai.api.response",
		hooks.EventAgentStart:       "agent.turn.start",
		hooks.EventAgentEnd:         "agent.turn.end",
		hooks.EventAgentError:       "agent.turn.end",
		hooks.EventNotification:     "agent.notification",
		hooks.EventResponseComplete: "agent.response.complete",
	}

	for eventName, expectedSpan := range expectedMappings {
		if SpanMapping[eventName] != expectedSpan {
			t.Errorf("SpanMapping[%s] = %s, want %s", eventName, SpanMapping[eventName], expectedSpan)
		}
	}
}

// recordingProcessor captures log records for test assertions.
type recordingProcessor struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (p *recordingProcessor) OnEmit(_ context.Context, record *sdklog.Record) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.records = append(p.records, record.Clone())
	return nil
}

func (p *recordingProcessor) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }
func (p *recordingProcessor) Shutdown(context.Context) error                         { return nil }
func (p *recordingProcessor) ForceFlush(context.Context) error                       { return nil }

func (p *recordingProcessor) Records() []sdklog.Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]sdklog.Record, len(p.records))
	copy(out, p.records)
	return out
}

func TestTelemetryHandler_NilLoggerProvider(t *testing.T) {
	scrubTelemetryEnv(t)
	// Handler with nil LoggerProvider should process events without error
	h := NewTelemetryHandler(nil, nil, nil)
	if h.logger != nil {
		t.Error("logger should be nil when LoggerProvider is nil")
	}

	event := &hooks.Event{
		Name: hooks.EventToolStart,
		Data: hooks.EventData{
			ToolName:  "Bash",
			ToolInput: "ls",
		},
	}
	if err := h.Handle(event); err != nil {
		t.Errorf("Handle should not error with nil LoggerProvider, got: %v", err)
	}
}

func TestTelemetryHandler_WithLoggerProvider(t *testing.T) {
	scrubTelemetryEnv(t)
	proc := &recordingProcessor{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(proc))
	defer func() { _ = lp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, lp, nil)
	if h.logger == nil {
		t.Fatal("logger should be set when LoggerProvider is provided")
	}

	event := &hooks.Event{
		Name:    hooks.EventSessionStart,
		RawName: "SessionStart",
		Dialect: "claude",
		Data: hooks.EventData{
			SessionID: "sess-abc",
			Source:    "cli",
		},
	}
	if err := h.Handle(event); err != nil {
		t.Fatalf("Handle error: %v", err)
	}

	records := proc.Records()
	if len(records) != 1 {
		t.Fatalf("expected 1 log record, got %d", len(records))
	}

	rec := &records[0]
	body := rec.Body().AsString()
	if body != "agent.session.start" {
		t.Errorf("log body = %q, want %q", body, "agent.session.start")
	}

	// Check that event attributes are present in the log record
	found := map[string]string{}
	rec.WalkAttributes(func(kv attribute.KeyValue) bool {
		found[string(kv.Key)] = kv.Value.AsString()
		return true
	})

	if found["event.name"] != "agent.session.start" {
		t.Errorf("event.name = %q, want %q", found["event.name"], "agent.session.start")
	}
	if found["session_id"] != "sess-abc" {
		t.Errorf("session_id = %q, want %q", found["session_id"], "sess-abc")
	}
	if found["source"] != "cli" {
		t.Errorf("source = %q, want %q", found["source"], "cli")
	}
}

func TestTelemetryHandler_LeavesPolicyTransformationToReceiver(t *testing.T) {
	scrubTelemetryEnv(t)
	proc := &recordingProcessor{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(proc))
	defer func() { _ = lp.Shutdown(context.Background()) }()

	redactor := telemetry.NewRedactor(telemetry.RedactionConfig{
		Redact: []string{"prompt", "tool_input", "tool_output"},
		Hash:   []string{"session_id"},
	})

	h := NewTelemetryHandler(nil, lp, redactor)

	event := &hooks.Event{
		Name: hooks.EventPromptSubmit,
		Data: hooks.EventData{
			SessionID: "sess-secret",
			Prompt:    "my secret prompt",
		},
	}
	if err := h.Handle(event); err != nil {
		t.Fatalf("Handle error: %v", err)
	}

	records := proc.Records()
	if len(records) != 1 {
		t.Fatalf("expected 1 log record, got %d", len(records))
	}

	found := map[string]string{}
	rec := &records[0]
	rec.WalkAttributes(func(kv attribute.KeyValue) bool {
		found[string(kv.Key)] = kv.Value.AsString()
		return true
	})

	// Producers retain raw values so the receiver is the single authoritative
	// policy boundary and hashes each accepted field exactly once.
	if found["prompt"] != "my secret prompt" {
		t.Errorf("prompt = %q, want unprocessed producer value", found["prompt"])
	}
	if found["session_id"] != "sess-secret" {
		t.Errorf("session_id = %q, want unprocessed producer value", found["session_id"])
	}
}

func TestTelemetryHandler_LogRecordIncludesFilePath(t *testing.T) {
	scrubTelemetryEnv(t)
	proc := &recordingProcessor{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(proc))
	defer func() { _ = lp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, lp, nil)

	event := &hooks.Event{
		Name:    hooks.EventToolEnd,
		RawName: "PostToolUse",
		Dialect: "claude",
		Data: hooks.EventData{
			ToolName: "Write",
			FilePath: "/workspace/src/main.go",
			Success:  true,
		},
	}
	if err := h.Handle(event); err != nil {
		t.Fatalf("Handle error: %v", err)
	}

	records := proc.Records()
	if len(records) != 1 {
		t.Fatalf("expected 1 log record, got %d", len(records))
	}

	found := map[string]string{}
	rec := &records[0]
	rec.WalkAttributes(func(kv attribute.KeyValue) bool {
		if kv.Value.Type() == attribute.STRING {
			found[string(kv.Key)] = kv.Value.AsString()
		}
		return true
	})

	if found["file_path"] != "/workspace/src/main.go" {
		t.Errorf("file_path = %q, want %q", found["file_path"], "/workspace/src/main.go")
	}
	if found["tool_name"] != "Write" {
		t.Errorf("tool_name = %q, want %q", found["tool_name"], "Write")
	}
}

func TestTelemetryHandler_LogRecordIncludesTokens(t *testing.T) {
	scrubTelemetryEnv(t)
	proc := &recordingProcessor{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(proc))
	defer func() { _ = lp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, lp, nil)

	event := &hooks.Event{
		Name:    hooks.EventSessionEnd,
		Dialect: "claude",
		Data: hooks.EventData{
			Reason:       "user_exit",
			InputTokens:  3000,
			OutputTokens: 1200,
			CachedTokens: 500,
		},
	}
	if err := h.Handle(event); err != nil {
		t.Fatalf("Handle error: %v", err)
	}

	records := proc.Records()
	if len(records) != 1 {
		t.Fatalf("expected 1 log record, got %d", len(records))
	}

	found := map[string]int64{}
	rec := &records[0]
	rec.WalkAttributes(func(kv attribute.KeyValue) bool {
		if kv.Value.Type() == attribute.INT64 {
			found[string(kv.Key)] = kv.Value.AsInt64()
		}
		return true
	})

	if found["gen_ai.usage.input_tokens"] != 3000 {
		t.Errorf("gen_ai.usage.input_tokens = %d, want 3000", found["gen_ai.usage.input_tokens"])
	}
	if found["gen_ai.usage.output_tokens"] != 1200 {
		t.Errorf("gen_ai.usage.output_tokens = %d, want 1200", found["gen_ai.usage.output_tokens"])
	}
	if found["gen_ai.usage.cached_tokens"] != 500 {
		t.Errorf("gen_ai.usage.cached_tokens = %d, want 500", found["gen_ai.usage.cached_tokens"])
	}
}

func TestNewTelemetryHandler_WithMeterProvider(t *testing.T) {
	scrubTelemetryEnv(t)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)
	if h == nil {
		t.Fatal("NewTelemetryHandler should not return nil")
	}
	if h.usageTokens == nil {
		t.Error("usageTokens instrument should be initialized")
	}
	if h.toolCalls == nil {
		t.Error("toolCalls instrument should be initialized")
	}
	if h.toolDuration == nil {
		t.Error("toolDuration instrument should be initialized")
	}
	if h.sessionCount == nil {
		t.Error("sessionCount instrument should be initialized")
	}
	if h.apiCalls == nil {
		t.Error("apiCalls instrument should be initialized")
	}
	if h.apiDuration == nil {
		t.Error("apiDuration instrument should be initialized")
	}
}

func TestTelemetryHandler_NilMeterProviderNoInstruments(t *testing.T) {
	scrubTelemetryEnv(t)
	h := NewTelemetryHandler(nil, nil, nil)
	if h.usageTokens != nil {
		t.Error("usageTokens should be nil without MeterProvider")
	}
	if h.toolCalls != nil {
		t.Error("toolCalls should be nil without MeterProvider")
	}
}

func TestTelemetryHandler_ToolMetrics(t *testing.T) {
	scrubTelemetryEnv(t)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)

	// tool-start
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventToolStart,
		Data: hooks.EventData{ToolName: "Bash", ToolInput: "ls"},
	}); err != nil {
		t.Fatalf("Handle tool-start error: %v", err)
	}

	// tool-end
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventToolEnd,
		Data: hooks.EventData{ToolName: "Bash", ToolOutput: "ok", Success: true},
	}); err != nil {
		t.Fatalf("Handle tool-end error: %v", err)
	}

	// Collect metrics
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect error: %v", err)
	}

	foundToolCalls := false
	foundToolDuration := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "agent.tool.calls":
				foundToolCalls = true
			case "agent.tool.duration":
				foundToolDuration = true
			}
		}
	}

	if !foundToolCalls {
		t.Error("expected agent.tool.calls metric to be recorded")
	}
	if !foundToolDuration {
		t.Error("expected agent.tool.duration metric to be recorded")
	}
}

func TestTelemetryHandler_ModelMetrics(t *testing.T) {
	scrubTelemetryEnv(t)
	// Usage (gen_ai.api.calls / scion.usage.tokens) is gated by
	// SCION_USAGE_SOURCE=hooks (design D10 vetting gate); see
	// TestTelemetryHandler_UsageSourceGate for the unset/native states.
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)

	// model-start
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventModelStart,
		Data: hooks.EventData{},
	}); err != nil {
		t.Fatalf("Handle model-start error: %v", err)
	}

	// model-end
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventModelEnd,
		Data: hooks.EventData{Success: true},
	}); err != nil {
		t.Fatalf("Handle model-end error: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect error: %v", err)
	}

	foundAPICalls := false
	foundAPIDuration := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "gen_ai.api.calls":
				foundAPICalls = true
			case "gen_ai.api.duration":
				foundAPIDuration = true
			}
		}
	}

	if !foundAPICalls {
		t.Error("expected gen_ai.api.calls metric to be recorded")
	}
	if !foundAPIDuration {
		t.Error("expected gen_ai.api.duration metric to be recorded")
	}
}

func TestTelemetryHandler_SessionMetrics(t *testing.T) {
	scrubTelemetryEnv(t)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)

	// session-end (without session files, token metrics will be skipped but session count should work)
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventSessionEnd,
		Data: hooks.EventData{Reason: "user_exit"},
	}); err != nil {
		t.Fatalf("Handle session-end error: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect error: %v", err)
	}

	foundSessionCount := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "agent.session.count" {
				foundSessionCount = true
			}
		}
	}

	if !foundSessionCount {
		t.Error("expected agent.session.count metric to be recorded")
	}
}

func TestSessionMetricScopesSeparateHookAndLifecycleSources(t *testing.T) {
	scrubTelemetryEnv(t)
	for _, tc := range []struct {
		name, scope string
		newHandler  func(metric.MeterProvider) *TelemetryHandler
	}{
		{"hook", hookMetricScope, func(mp metric.MeterProvider) *TelemetryHandler { return NewTelemetryHandler(nil, nil, nil, mp) }},
		{"lifecycle", telemetry.LifecycleMetricScope, func(mp metric.MeterProvider) *TelemetryHandler {
			return NewLifecycleTelemetryHandler(nil, nil, nil, mp)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(context.Background()) }()
			if err := tc.newHandler(mp).Handle(&hooks.Event{Name: hooks.EventSessionEnd}); err != nil {
				t.Fatal(err)
			}
			var rm metricdata.ResourceMetrics
			if err := reader.Collect(context.Background(), &rm); err != nil {
				t.Fatal(err)
			}
			if len(rm.ScopeMetrics) != 1 || rm.ScopeMetrics[0].Scope.Name != tc.scope || len(rm.ScopeMetrics[0].Metrics) != 1 || rm.ScopeMetrics[0].Metrics[0].Name != "agent.session.count" {
				t.Fatalf("session metric scope or name changed: %+v", rm.ScopeMetrics)
			}
		})
	}
}

// usageTokenTotals sums scion.usage.tokens data points by their token_type
// attribute value.
func usageTokenTotals(rm metricdata.ResourceMetrics) map[string]int64 {
	totals := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetrycontract.MetricUsageTokens {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, point := range sum.DataPoints {
				tokenType, _ := point.Attributes.Value(attribute.Key(telemetrycontract.TokenTypeLabel))
				totals[tokenType.AsString()] += point.Value
			}
		}
	}
	return totals
}

func TestTelemetryHandler_TokenMetricsOnModelEnd(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)

	// model-start
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventModelStart,
		Data: hooks.EventData{},
	}); err != nil {
		t.Fatalf("Handle model-start error: %v", err)
	}

	// model-end with token usage
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventModelEnd,
		Data: hooks.EventData{
			Success:      true,
			InputTokens:  1500,
			OutputTokens: 500,
			CachedTokens: 200,
		},
	}); err != nil {
		t.Fatalf("Handle model-end error: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect error: %v", err)
	}

	found := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			found[m.Name] = true
		}
	}

	totals := usageTokenTotals(rm)
	if totals[telemetrycontract.TokenTypeInput] != 1500 {
		t.Errorf("expected %s token_type=%s = 1500, got %d", telemetrycontract.MetricUsageTokens, telemetrycontract.TokenTypeInput, totals[telemetrycontract.TokenTypeInput])
	}
	if totals[telemetrycontract.TokenTypeOutput] != 500 {
		t.Errorf("expected %s token_type=%s = 500, got %d", telemetrycontract.MetricUsageTokens, telemetrycontract.TokenTypeOutput, totals[telemetrycontract.TokenTypeOutput])
	}
	// "cached" maps to the canonical "cache_read" (design §3.5).
	if totals[telemetrycontract.TokenTypeCacheRead] != 200 {
		t.Errorf("expected %s token_type=%s = 200, got %d", telemetrycontract.MetricUsageTokens, telemetrycontract.TokenTypeCacheRead, totals[telemetrycontract.TokenTypeCacheRead])
	}
	if !found[telemetrycontract.MetricAPICalls] {
		t.Error("expected gen_ai.api.calls metric to be recorded")
	}
	for _, oldName := range []string{"gen_ai.tokens.input", "gen_ai.tokens.output", "gen_ai.tokens.cached", "scion.hook.tokens.input", "scion.hook.tokens.output", "scion.hook.tokens.cached"} {
		if found[oldName] {
			t.Errorf("normalized hook emitted retired token name %s", oldName)
		}
	}
}

// TestTelemetryHandler_UsageTokenLabelsMatchContract asserts that every
// scion.usage.tokens point the real handler emits carries exactly the
// contract's producer label set -- UsageTokenPointAttrs(harness, model) plus
// token_type -- and nothing else, on both the paired and unpaired model-end
// paths. This is the handler-side complement to
// pkg/sciontool/telemetry.TestHookUsageTokensPassStrictGCPCloudAdmission,
// which guards the UsageTokenPointAttrs helper against real GCP admission
// but never runs recordTokenMetrics itself (the two packages can't import
// each other in tests; see that test's doc comment). Without this test nothing
// would catch a regression where the handler goes back to including
// agent_id/project_id, since the admission test would keep passing.
//
// gen_ai.api.calls is asserted in the same run to carry exactly harness,
// model and status: like scion.usage.tokens it has no unprefixed agent_id or
// project_id (ptone/scion#3668), so both metrics share the canonical scion_*
// identity labels the pipeline stamps.
func TestTelemetryHandler_UsageTokenLabelsMatchContract(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_AGENT_ID", "agent-1")
	t.Setenv("SCION_PROJECT_ID", "project-1")
	t.Setenv("SCION_HARNESS", "muse-code")
	t.Setenv("SCION_MODEL", "test-model")

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)

	// Paired path.
	if err := h.Handle(&hooks.Event{Name: hooks.EventModelStart, Data: hooks.EventData{}}); err != nil {
		t.Fatalf("Handle model-start error: %v", err)
	}
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventModelEnd,
		Data: hooks.EventData{Success: true, InputTokens: 100, OutputTokens: 50, CachedTokens: 10},
	}); err != nil {
		t.Fatalf("Handle model-end error: %v", err)
	}
	// Unpaired path (recordUnpairedEndMetrics): a second model-end with no
	// matching start, the normal hook-per-process case.
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventModelEnd,
		Data: hooks.EventData{Success: true, InputTokens: 5, OutputTokens: 2, CachedTokens: 1},
	}); err != nil {
		t.Fatalf("Handle unpaired model-end error: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect error: %v", err)
	}

	wantTokenKeys := map[string]bool{
		telemetrycontract.HarnessLabel:   true,
		telemetrycontract.ModelLabel:     true,
		telemetrycontract.TokenTypeLabel: true,
	}
	sawUsageTokenPoint := false
	sawAPICallPoint := false
	// Both model-end events share the same attribute set, so the SDK merges
	// them into one series per token_type: summed totals prove both the
	// paired (input=100, output=50, cached=10) and unpaired (input=5,
	// output=2, cached=1) calls actually contributed, which the key-set
	// check alone doesn't show.
	tokenTotals := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case telemetrycontract.MetricUsageTokens:
				sum, ok := m.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("%s: unexpected data type %T", m.Name, m.Data)
				}
				for _, point := range sum.DataPoints {
					sawUsageTokenPoint = true
					gotKeys := map[string]bool{}
					for _, kv := range point.Attributes.ToSlice() {
						gotKeys[string(kv.Key)] = true
					}
					if len(gotKeys) != len(wantTokenKeys) {
						t.Errorf("%s point attribute keys = %v, want exactly %v", m.Name, gotKeys, wantTokenKeys)
						continue
					}
					for key := range wantTokenKeys {
						if !gotKeys[key] {
							t.Errorf("%s point attribute keys = %v, missing %q", m.Name, gotKeys, key)
						}
					}
					if tokenType, ok := point.Attributes.Value(attribute.Key(telemetrycontract.TokenTypeLabel)); ok {
						tokenTotals[tokenType.AsString()] += point.Value
					}
				}
			case telemetrycontract.MetricAPICalls:
				sum, ok := m.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("%s: unexpected data type %T", m.Name, m.Data)
				}
				// Exactly harness, model and status: no unprefixed
				// agent_id/project_id, so calls and tokens share one
				// identity label set once the pipeline stamps the
				// canonical scion_* labels (ptone/scion#3668).
				wantCallKeys := map[string]bool{
					telemetrycontract.HarnessLabel: true,
					telemetrycontract.ModelLabel:   true,
					telemetrycontract.StatusLabel:  true,
				}
				for _, point := range sum.DataPoints {
					sawAPICallPoint = true
					gotKeys := map[string]bool{}
					for _, kv := range point.Attributes.ToSlice() {
						gotKeys[string(kv.Key)] = true
					}
					if len(gotKeys) != len(wantCallKeys) {
						t.Errorf("%s point attribute keys = %v, want exactly %v", m.Name, gotKeys, wantCallKeys)
						continue
					}
					for key := range wantCallKeys {
						if !gotKeys[key] {
							t.Errorf("%s point attribute keys = %v, missing %q", m.Name, gotKeys, key)
						}
					}
				}
			}
		}
	}
	if !sawUsageTokenPoint {
		t.Fatalf("expected at least one %s point", telemetrycontract.MetricUsageTokens)
	}
	if !sawAPICallPoint {
		t.Fatalf("expected at least one %s point", telemetrycontract.MetricAPICalls)
	}
	wantTotals := map[string]int64{
		telemetrycontract.TokenTypeInput:     105, // 100 (paired) + 5 (unpaired)
		telemetrycontract.TokenTypeOutput:    52,  // 50 (paired) + 2 (unpaired)
		telemetrycontract.TokenTypeCacheRead: 11,  // 10 (paired) + 1 (unpaired)
	}
	for tokenType, want := range wantTotals {
		if got := tokenTotals[tokenType]; got != want {
			t.Errorf("token_type=%s total = %d, want %d (both the paired and unpaired model-end must have contributed)", tokenType, got, want)
		}
	}
}

// TestTelemetryHandler_APICallsOmitsHarnessWhenUnset verifies ptone/scion#5892:
// when SCION_HARNESS is unset, gen_ai.api.calls emits {model, status} without
// an empty harness label, matching UsageDeriver.record via
// telemetrycontract.APICallsPointAttrs.
func TestTelemetryHandler_APICallsOmitsHarnessWhenUnset(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "")
	t.Setenv("SCION_MODEL", "test-model")

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventModelEnd,
		Data: hooks.EventData{Success: true, InputTokens: 10},
	}); err != nil {
		t.Fatalf("Handle model-end error: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect error: %v", err)
	}

	sawCall := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetrycontract.MetricAPICalls {
				continue
			}
			sum := m.Data.(metricdata.Sum[int64])
			for _, pt := range sum.DataPoints {
				sawCall = true
				if _, ok := pt.Attributes.Value(attribute.Key(telemetrycontract.HarnessLabel)); ok {
					t.Errorf("gen_ai.api.calls should omit %q when SCION_HARNESS is unset, got attrs=%v", telemetrycontract.HarnessLabel, pt.Attributes.ToSlice())
				}
				if got := pt.Attributes.Len(); got != 2 {
					t.Errorf("gen_ai.api.calls attr count = %d, want 2 (model, status): %v", got, pt.Attributes.ToSlice())
				}
			}
		}
	}
	if !sawCall {
		t.Fatal("expected gen_ai.api.calls point")
	}
}

// TestTelemetryHandler_RecordsCacheWriteAndReasoningTokens pins design §3.7
// "Hook token plumbing" (GoogleCloudPlatform/scion#2057 review): a model-end
// with all five token fields populated emits exactly five
// scion.usage.tokens points -- input, output, cache_read, cache_write and
// reasoning -- each with the exact contract label set
// {harness, model, token_type}, gated the same way as the other three by
// SCION_USAGE_SOURCE (none when unset or native, all five when hooks).
func TestTelemetryHandler_RecordsCacheWriteAndReasoningTokens(t *testing.T) {
	scrubTelemetryEnv(t)
	for _, tc := range []struct {
		name            string
		usageSource     string
		wantTokenPoints int
	}{
		{name: "unset (vetting gate default)", usageSource: "", wantTokenPoints: 0},
		{name: "native (deriver owns usage)", usageSource: "native", wantTokenPoints: 0},
		{name: "hooks (opted in)", usageSource: "hooks", wantTokenPoints: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SCION_USAGE_SOURCE", tc.usageSource)
			t.Setenv("SCION_HARNESS", "test-harness")
			t.Setenv("SCION_MODEL", "test-model")

			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(context.Background()) }()

			h := NewTelemetryHandler(nil, nil, nil, mp)
			// Unpaired model-end (recordUnpairedEndMetrics): the normal
			// hook-per-process case, same as
			// TestTelemetryHandler_UnpairedModelEnd.
			if err := h.Handle(&hooks.Event{
				Name: hooks.EventModelEnd,
				Data: hooks.EventData{
					Success:          true,
					InputTokens:      100,
					OutputTokens:     50,
					CachedTokens:     10,
					CacheWriteTokens: 30,
					ReasoningTokens:  15,
				},
			}); err != nil {
				t.Fatalf("Handle model-end error: %v", err)
			}

			var rm metricdata.ResourceMetrics
			if err := reader.Collect(context.Background(), &rm); err != nil {
				t.Fatalf("Collect error: %v", err)
			}

			wantTokenKeys := map[string]bool{
				telemetrycontract.HarnessLabel:   true,
				telemetrycontract.ModelLabel:     true,
				telemetrycontract.TokenTypeLabel: true,
			}
			gotByType := map[string]int64{}
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if m.Name != telemetrycontract.MetricUsageTokens {
						continue
					}
					sum, ok := m.Data.(metricdata.Sum[int64])
					if !ok {
						t.Fatalf("%s: unexpected data type %T", m.Name, m.Data)
					}
					for _, point := range sum.DataPoints {
						gotKeys := map[string]bool{}
						for _, kv := range point.Attributes.ToSlice() {
							gotKeys[string(kv.Key)] = true
						}
						if len(gotKeys) != len(wantTokenKeys) {
							t.Errorf("point attribute keys = %v, want exactly %v", gotKeys, wantTokenKeys)
							continue
						}
						for key := range wantTokenKeys {
							if !gotKeys[key] {
								t.Errorf("point attribute keys = %v, missing %q", gotKeys, key)
							}
						}
						if tokenType, ok := point.Attributes.Value(attribute.Key(telemetrycontract.TokenTypeLabel)); ok {
							gotByType[tokenType.AsString()] = point.Value
						}
					}
				}
			}

			if len(gotByType) != tc.wantTokenPoints {
				t.Fatalf("%s token points = %d (%v), want %d", telemetrycontract.MetricUsageTokens, len(gotByType), gotByType, tc.wantTokenPoints)
			}
			if tc.wantTokenPoints == 0 {
				return
			}
			want := map[string]int64{
				telemetrycontract.TokenTypeInput:      100,
				telemetrycontract.TokenTypeOutput:     50,
				telemetrycontract.TokenTypeCacheRead:  10,
				telemetrycontract.TokenTypeCacheWrite: 30,
				telemetrycontract.TokenTypeReasoning:  15,
			}
			for tokenType, want := range want {
				if got := gotByType[tokenType]; got != want {
					t.Errorf("token_type=%s = %d, want %d", tokenType, got, want)
				}
			}
		})
	}
}

// TestTelemetryHandler_UsageSourceGate pins design D4/D10 and the Phase 2 AC:
// hook-sourced usage (gen_ai.api.calls, scion.usage.tokens) is recorded only
// when SCION_USAGE_SOURCE=hooks. It is suppressed both when the variable is
// unset (the vetting-gate default) and when it is "native" (the deriver owns
// usage instead). Tool and session hook metrics are unaffected in every case.
func TestTelemetryHandler_UsageSourceGate(t *testing.T) {
	scrubTelemetryEnv(t)
	for _, tc := range []struct {
		name        string
		usageSource string
		wantUsage   bool
	}{
		{name: "unset (vetting gate default)", usageSource: "", wantUsage: false},
		{name: "native (deriver owns usage)", usageSource: "native", wantUsage: false},
		{name: "hooks (opted in)", usageSource: "hooks", wantUsage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// An empty value is equivalent to unset for usageHookRecordingEnabled
			// (both compare != "hooks"), and t.Setenv restores the previous
			// value automatically, so this also covers the true-unset default.
			t.Setenv("SCION_USAGE_SOURCE", tc.usageSource)

			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(context.Background()) }()

			h := NewTelemetryHandler(nil, nil, nil, mp)

			// Paired model-start/model-end.
			if err := h.Handle(&hooks.Event{Name: hooks.EventModelStart, Data: hooks.EventData{}}); err != nil {
				t.Fatalf("Handle model-start error: %v", err)
			}
			if err := h.Handle(&hooks.Event{
				Name: hooks.EventModelEnd,
				Data: hooks.EventData{Success: true, InputTokens: 100, OutputTokens: 50},
			}); err != nil {
				t.Fatalf("Handle model-end error: %v", err)
			}
			// Unpaired model-end: the normal hook-per-process case
			// (recordUnpairedEndMetrics), gated the same way as the paired
			// path above.
			if err := h.Handle(&hooks.Event{
				Name: hooks.EventModelEnd,
				Data: hooks.EventData{Success: true, InputTokens: 10, OutputTokens: 5},
			}); err != nil {
				t.Fatalf("Handle unpaired model-end error: %v", err)
			}
			if err := h.Handle(&hooks.Event{Name: hooks.EventToolStart, Data: hooks.EventData{ToolName: "Bash"}}); err != nil {
				t.Fatalf("Handle tool-start error: %v", err)
			}
			if err := h.Handle(&hooks.Event{Name: hooks.EventToolEnd, Data: hooks.EventData{ToolName: "Bash", Success: true}}); err != nil {
				t.Fatalf("Handle tool-end error: %v", err)
			}
			// session-end: agent.session.count must be recorded in every
			// state, since the gate is scoped to usage only (D4, narrow).
			if err := h.Handle(&hooks.Event{Name: hooks.EventSessionEnd, Data: hooks.EventData{Reason: "user_exit"}}); err != nil {
				t.Fatalf("Handle session-end error: %v", err)
			}

			var rm metricdata.ResourceMetrics
			if err := reader.Collect(context.Background(), &rm); err != nil {
				t.Fatalf("Collect error: %v", err)
			}

			found := map[string]bool{}
			var foundAPIDuration bool
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					found[m.Name] = true
					if m.Name == "gen_ai.api.duration" {
						foundAPIDuration = true
					}
				}
			}

			if found[telemetrycontract.MetricAPICalls] != tc.wantUsage {
				t.Errorf("%s recorded=%v, want %v", telemetrycontract.MetricAPICalls, found[telemetrycontract.MetricAPICalls], tc.wantUsage)
			}
			if found[telemetrycontract.MetricUsageTokens] != tc.wantUsage {
				t.Errorf("%s recorded=%v, want %v", telemetrycontract.MetricUsageTokens, found[telemetrycontract.MetricUsageTokens], tc.wantUsage)
			}
			// gen_ai.api.duration is not part of the usage contract (design
			// D4 "the switch covers only usage"), so it is unaffected.
			if !foundAPIDuration {
				t.Error("expected gen_ai.api.duration to be recorded regardless of SCION_USAGE_SOURCE")
			}
			// Tool and session metrics are unaffected either way (D4, narrow).
			if !found["agent.tool.calls"] {
				t.Error("expected agent.tool.calls to be recorded regardless of SCION_USAGE_SOURCE")
			}
			if !found[telemetrycontract.MetricSessionCount] {
				t.Error("expected agent.session.count to be recorded regardless of SCION_USAGE_SOURCE")
			}
		})
	}
}

func TestTelemetryHandler_SessionTotalsDoNotDuplicateModelTokens(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)
	if err := h.Handle(&hooks.Event{Name: hooks.EventModelEnd, Data: hooks.EventData{Success: true, InputTokens: 1500, OutputTokens: 500}}); err != nil {
		t.Fatal(err)
	}

	// session-end with cumulative token usage
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventSessionEnd,
		Data: hooks.EventData{
			Reason:       "user_exit",
			InputTokens:  5000,
			OutputTokens: 2000,
		},
	}); err != nil {
		t.Fatalf("Handle session-end error: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect error: %v", err)
	}

	found := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			found[m.Name] = true
		}
	}

	if !found["agent.session.count"] {
		t.Error("expected agent.session.count metric to be recorded")
	}
	totals := usageTokenTotals(rm)
	if totals[telemetrycontract.TokenTypeInput] != 1500 || totals[telemetrycontract.TokenTypeOutput] != 500 {
		t.Errorf("session totals duplicated model increments: input=%d output=%d", totals[telemetrycontract.TokenTypeInput], totals[telemetrycontract.TokenTypeOutput])
	}
}

func TestTelemetryHandler_UnpairedToolEnd(t *testing.T) {
	scrubTelemetryEnv(t)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)

	// Send tool-end WITHOUT a preceding tool-start (simulates hook-per-process mode)
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventToolEnd,
		Data: hooks.EventData{ToolName: "Bash", ToolOutput: "ok", Success: true},
	}); err != nil {
		t.Fatalf("Handle tool-end error: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect error: %v", err)
	}

	foundToolCalls := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "agent.tool.calls" {
				foundToolCalls = true
			}
		}
	}

	if !foundToolCalls {
		t.Error("expected agent.tool.calls metric from unpaired tool-end event")
	}
}

func TestTelemetryHandler_UnpairedModelEnd(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)

	// Send model-end WITHOUT a preceding model-start (hook-per-process mode)
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventModelEnd,
		Data: hooks.EventData{
			Success:      true,
			InputTokens:  1000,
			OutputTokens: 300,
		},
	}); err != nil {
		t.Fatalf("Handle model-end error: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect error: %v", err)
	}

	found := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			found[m.Name] = true
		}
	}

	if !found[telemetrycontract.MetricAPICalls] {
		t.Error("expected gen_ai.api.calls metric from unpaired model-end")
	}
	totals := usageTokenTotals(rm)
	if totals[telemetrycontract.TokenTypeInput] != 1000 {
		t.Errorf("expected scion.usage.tokens token_type=input from unpaired model-end, got %d", totals[telemetrycontract.TokenTypeInput])
	}
	if totals[telemetrycontract.TokenTypeOutput] != 300 {
		t.Errorf("expected scion.usage.tokens token_type=output from unpaired model-end, got %d", totals[telemetrycontract.TokenTypeOutput])
	}
}

func TestTelemetryHandler_NoTokenMetricsWhenZero(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)

	// session-end without token data
	if err := h.Handle(&hooks.Event{
		Name: hooks.EventSessionEnd,
		Data: hooks.EventData{Reason: "user_exit"},
	}); err != nil {
		t.Fatalf("Handle session-end error: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect error: %v", err)
	}

	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == telemetrycontract.MetricUsageTokens {
				t.Errorf("did not expect %s metric when token counts are zero", m.Name)
			}
		}
	}
}

// TestTelemetryHandler_ModelAttributeOnSpansAndLogs pins that hook spans
// and log records carry a `model` attribute when, and only when, the event
// payload named one (EventData.Model, ptone/scion#2242). Unlike the usage
// metric label, they never fall back to SCION_MODEL or "unknown".
func TestTelemetryHandler_ModelAttributeOnSpansAndLogs(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_MODEL", "configured-model")

	cases := []struct {
		name      string
		model     string
		wantModel string // "" means the attribute must be absent
	}{
		{"payload model", "provider/model-x", "provider/model-x"},
		{"no payload model", "", ""},
		{"whitespace payload model", "  ", ""},
		{"long payload model is truncated", strings.Repeat("m", 200), strings.Repeat("m", telemetrycontract.MaxModelLabelBytes)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
			defer func() { _ = tp.Shutdown(context.Background()) }()
			proc := &recordingProcessor{}
			lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(proc))
			defer func() { _ = lp.Shutdown(context.Background()) }()

			h := NewTelemetryHandler(tp, lp, nil)
			for _, name := range []string{hooks.EventModelStart, hooks.EventModelEnd} {
				if err := h.Handle(&hooks.Event{Name: name, Data: hooks.EventData{Model: tc.model}}); err != nil {
					t.Fatalf("Handle(%s): %v", name, err)
				}
			}

			spans := sr.Ended()
			if len(spans) != 1 {
				t.Fatalf("ended spans = %d, want 1 (paired model-start/model-end)", len(spans))
			}
			var spanModel string
			var spanHasModel bool
			for _, kv := range spans[0].Attributes() {
				if string(kv.Key) == telemetrycontract.ModelLabel {
					spanModel, spanHasModel = kv.Value.AsString(), true
				}
			}
			if tc.wantModel == "" && spanHasModel {
				t.Errorf("span has model attribute %q, want none", spanModel)
			}
			if tc.wantModel != "" && spanModel != tc.wantModel {
				t.Errorf("span model attribute = %q, want %q", spanModel, tc.wantModel)
			}

			records := proc.Records()
			if len(records) != 2 {
				t.Fatalf("log records = %d, want 2", len(records))
			}
			for i := range records {
				found := map[string]string{}
				records[i].WalkAttributes(func(kv attribute.KeyValue) bool {
					found[string(kv.Key)] = kv.Value.AsString()
					return true
				})
				got, ok := found[telemetrycontract.ModelLabel]
				if tc.wantModel == "" && ok {
					t.Errorf("log record %d has model attribute %q, want none", i, got)
				}
				if tc.wantModel != "" && got != tc.wantModel {
					t.Errorf("log record %d model attribute = %q, want %q", i, got, tc.wantModel)
				}
			}
		})
	}
}

func TestTelemetryHandler_SingleSpanUnpairedModelEndEmitsTokenAttributes(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "antigravity")

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(tp, nil, nil)

	// Unpaired model-end (hook-per-process singleSpan path) with all 5 token types > 0.
	if err := h.Handle(&hooks.Event{
		Name:    hooks.EventModelEnd,
		RawName: "PostInvocation",
		Dialect: "antigravity",
		Data: hooks.EventData{
			SessionID:        "conv-single-span",
			Model:            "gemini-3.8-flash-medium",
			InputTokens:      4889,
			OutputTokens:     123,
			CachedTokens:     3705,
			CacheWriteTokens: 42,
			ReasoningTokens:  19,
		},
	}); err != nil {
		t.Fatalf("Handle unpaired model-end: %v", err)
	}

	// Second unpaired model-end with zero cache_write and reasoning tokens (must omit zero keys).
	if err := h.Handle(&hooks.Event{
		Name:    hooks.EventModelEnd,
		RawName: "PostInvocation",
		Dialect: "antigravity",
		Data: hooks.EventData{
			SessionID:    "conv-single-span",
			Model:        "gemini-3.8-flash-medium",
			InputTokens:  1000,
			OutputTokens: 50,
			CachedTokens: 200,
		},
	}); err != nil {
		t.Fatalf("Handle second unpaired model-end: %v", err)
	}

	spans := sr.Ended()
	if len(spans) != 2 {
		t.Fatalf("ended spans = %d, want 2", len(spans))
	}

	assertIntAttrs := func(idx int, want map[string]int64, absent []string) {
		t.Helper()
		if spans[idx].Name() != "gen_ai.api.response" {
			t.Errorf("spans[%d].Name = %q, want gen_ai.api.response", idx, spans[idx].Name())
		}
		got := map[string]int64{}
		for _, kv := range spans[idx].Attributes() {
			if kv.Value.Type() == attribute.INT64 {
				got[string(kv.Key)] = kv.Value.AsInt64()
			}
		}
		for k, w := range want {
			if v, ok := got[k]; !ok || v != w {
				t.Errorf("spans[%d] attr %s = (%d, %t), want %d", idx, k, v, ok, w)
			}
		}
		for _, k := range absent {
			if v, ok := got[k]; ok {
				t.Errorf("spans[%d] unexpectedly has attr %s = %d", idx, k, v)
			}
		}
	}

	assertIntAttrs(0, map[string]int64{
		"gen_ai.usage.input_tokens":       4889,
		"gen_ai.usage.output_tokens":      123,
		"gen_ai.usage.cached_tokens":      3705,
		"gen_ai.usage.cache_write_tokens": 42,
		"gen_ai.usage.reasoning_tokens":   19,
	}, nil)

	assertIntAttrs(1, map[string]int64{
		"gen_ai.usage.input_tokens":  1000,
		"gen_ai.usage.output_tokens": 50,
		"gen_ai.usage.cached_tokens": 200,
	}, []string{
		"gen_ai.usage.cache_write_tokens",
		"gen_ai.usage.reasoning_tokens",
	})
}

func TestTelemetryHandler_ConcurrentToolSpansByToolCallID(t *testing.T) {
	scrubTelemetryEnv(t)

	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	proc := &recordingProcessor{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(proc))
	defer func() { _ = lp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(tp, lp, nil)

	// Start two concurrent calls to the same tool with distinct ToolCallIDs,
	// plus a third fallback call (no ToolCallID) whose ToolName matches one of
	// the IDs to verify the ID namespace never collides with the toolName
	// fallback namespace.
	events := []*hooks.Event{
		{
			Name:    hooks.EventToolStart,
			Dialect: "antigravity",
			Data: hooks.EventData{
				ToolName:   "run_command",
				ToolCallID: "call-1",
				ToolInput:  "echo first",
			},
		},
		{
			Name:    hooks.EventToolStart,
			Dialect: "antigravity",
			Data: hooks.EventData{
				ToolName:   "run_command",
				ToolCallID: "Bash",
				ToolInput:  "echo second",
			},
		},
		{
			Name:    hooks.EventToolStart,
			Dialect: "claude",
			Data: hooks.EventData{
				ToolName:  "Bash",
				ToolInput: "echo legacy",
			},
		},
		// End out of order: second (id="Bash"), legacy (no id, tool="Bash"), first (id="call-1").
		{
			Name:    hooks.EventToolEnd,
			Dialect: "antigravity",
			Data: hooks.EventData{
				ToolName:   "run_command",
				ToolCallID: "Bash",
				ToolOutput: "second",
				Success:    true,
			},
		},
		{
			Name:    hooks.EventToolEnd,
			Dialect: "claude",
			Data: hooks.EventData{
				ToolName:   "Bash",
				ToolOutput: "legacy",
				Success:    true,
			},
		},
		{
			Name:    hooks.EventToolEnd,
			Dialect: "antigravity",
			Data: hooks.EventData{
				ToolName:   "run_command",
				ToolCallID: "call-1",
				ToolOutput: "first",
				Success:    true,
			},
		},
	}

	for i, ev := range events {
		if err := h.Handle(ev); err != nil {
			t.Fatalf("Handle(events[%d]): %v", i, err)
		}
	}

	// No spans should remain open in spanStore.
	h.Flush()

	spans := exporter.GetSpans()
	if len(spans) != 3 {
		t.Fatalf("span count = %d, want 3 paired spans", len(spans))
	}

	byInput := make(map[string]tracetest.SpanStub, len(spans))
	for _, sp := range spans {
		if sp.Name != "agent.tool.call" {
			t.Errorf("span name = %q, want agent.tool.call", sp.Name)
		}
		attrs := make(map[string]string, len(sp.Attributes))
		for _, a := range sp.Attributes {
			attrs[string(a.Key)] = a.Value.AsString()
		}
		byInput[attrs["tool_input"]] = sp
	}

	want := []struct {
		input      string
		toolName   string
		toolCallID string
		output     string
	}{
		{"echo first", "run_command", "call-1", "first"},
		{"echo second", "run_command", "Bash", "second"},
		{"echo legacy", "Bash", "", "legacy"},
	}
	for _, tc := range want {
		sp, ok := byInput[tc.input]
		if !ok {
			t.Fatalf("missing span for tool_input=%q", tc.input)
		}
		attrs := make(map[string]string, len(sp.Attributes))
		for _, a := range sp.Attributes {
			attrs[string(a.Key)] = a.Value.AsString()
		}
		if attrs["tool_name"] != tc.toolName {
			t.Errorf("%s tool_name = %q, want %q", tc.input, attrs["tool_name"], tc.toolName)
		}
		if attrs["tool_call_id"] != tc.toolCallID {
			t.Errorf("%s tool_call_id = %q, want %q", tc.input, attrs["tool_call_id"], tc.toolCallID)
		}
		if attrs["tool_output"] != tc.output {
			t.Errorf("%s tool_output = %q, want %q", tc.input, attrs["tool_output"], tc.output)
		}
	}

	// Each paired start/end log record pair should correlate to its span ID and
	// carry tool_call_id when present.
	records := proc.Records()
	if len(records) != 6 {
		t.Fatalf("log record count = %d, want 6", len(records))
	}
	logSpanIDsByCallID := map[string]map[string]int{}
	for i := range records {
		rec := &records[i]
		var callID string
		rec.WalkAttributes(func(kv attribute.KeyValue) bool {
			if string(kv.Key) == "tool_call_id" {
				callID = kv.Value.AsString()
			}
			return true
		})
		if callID == "" {
			continue
		}
		if logSpanIDsByCallID[callID] == nil {
			logSpanIDsByCallID[callID] = map[string]int{}
		}
		logSpanIDsByCallID[callID][rec.SpanID().String()]++
	}
	for _, callID := range []string{"call-1", "Bash"} {
		spanCounts := logSpanIDsByCallID[callID]
		if len(spanCounts) != 1 {
			t.Errorf("tool_call_id=%q correlated to %d distinct span IDs, want 1 (%v)", callID, len(spanCounts), spanCounts)
		}
		for sid, cnt := range spanCounts {
			if cnt != 2 {
				t.Errorf("tool_call_id=%q span %s has %d log records, want 2 (start+end)", callID, sid, cnt)
			}
		}
	}
}
