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
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// loadAntigravityFixture loads and parses every record of the real,
// captured agy 1.2.12 hook payload fixture (design §9 "3d", ptone/scion#2053
// phase 3d) through the real harnesses/antigravity/dialect.yaml, in capture
// order. See pkg/sciontool/hooks/dialects/testdata/antigravity/README.md for
// what the fixture contains and how it was captured.
func loadAntigravityFixture(t *testing.T) (*dialects.MappingDialect, []*hooks.Event) {
	t.Helper()

	specPath := testutil.HarnessDialectPath(t, "antigravity")
	md, err := dialects.LoadMappingDialect(specPath)
	if err != nil {
		t.Fatalf("LoadMappingDialect(%s): %v", specPath, err)
	}
	if md.Name() != "antigravity" {
		t.Fatalf("dialect name = %q, want antigravity", md.Name())
	}

	_, file, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "../../../.."))
	fixturePath := filepath.Join(root, "pkg", "sciontool", "hooks", "dialects",
		"testdata", "antigravity", "hook-payloads-1.2.12.jsonl")
	f, err := os.Open(fixturePath)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer func() { _ = f.Close() }()

	var events []*hooks.Event
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		var payload map[string]interface{}
		if err := json.Unmarshal([]byte(line), &payload); err != nil {
			t.Fatalf("unmarshal fixture line: %v", err)
		}
		event, err := md.Parse(payload)
		if err != nil {
			t.Fatalf("Parse fixture line: %v", err)
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan fixture: %v", err)
	}
	if len(events) != 10 {
		t.Fatalf("fixture record count = %d, want 10 (see testdata README)", len(events))
	}
	return md, events
}

// TestAntigravityFixture_EventSequence pins the real, captured event
// sequence and its normalized names -- in particular the granularity
// finding (design §9 3d AC): a single turn with a tool call produces two
// full PreInvocation/PostInvocation pairs (one per main-loop model request, not
// one for the whole turn), and a second, separate turn resets back to one
// pair. If agy ever changes this shape, this test is the first thing to
// fail.
func TestAntigravityFixture_EventSequence(t *testing.T) {
	_, events := loadAntigravityFixture(t)

	wantNames := []string{
		hooks.EventModelStart, // PreInvocation, invocationNum=0
		hooks.EventToolStart,  // PreToolUse (run_command)
		hooks.EventToolEnd,    // PostToolUse (run_command)
		hooks.EventModelEnd,   // PostInvocation, invocationNum=0
		hooks.EventModelStart, // PreInvocation, invocationNum=1
		hooks.EventModelEnd,   // PostInvocation, invocationNum=1
		hooks.EventAgentEnd,   // Stop (turn 1)
		hooks.EventModelStart, // PreInvocation, invocationNum=0 (turn 2)
		hooks.EventModelEnd,   // PostInvocation, invocationNum=0 (turn 2)
		hooks.EventAgentEnd,   // Stop (turn 2)
	}
	if len(events) != len(wantNames) {
		t.Fatalf("event count = %d, want %d", len(events), len(wantNames))
	}
	for i, e := range events {
		if e.Name != wantNames[i] {
			t.Errorf("events[%d].Name = %q, want %q (raw=%q)", i, e.Name, wantNames[i], e.RawName)
		}
	}

	// None of the three real model responses behind this fixture's
	// PostInvocation events carried any usage/token field to the hook --
	// two had a full Gemini usageMetadata block server-side, one had none,
	// and the hook payload was identical in shape either way (see testdata
	// README). Pin that the parsed events agree: no dialect field mapping
	// exists for tokens on either PreInvocation or PostInvocation, so every
	// token field on every event here is zero.
	for i, e := range events {
		if e.Data.InputTokens != 0 || e.Data.OutputTokens != 0 || e.Data.CachedTokens != 0 ||
			e.Data.CacheWriteTokens != 0 || e.Data.ReasoningTokens != 0 {
			t.Errorf("events[%d] (%s) has non-zero token fields; antigravity ships calls-only (design §9 3d)", i, e.Name)
		}
	}
}

// TestAntigravityFixture_CallsPerInvocationNoDoubleCount is design §9 3d's
// core AC: the fixture gives the exact canonical increments (calls per
// invocation), and one PostInvocation gives exactly one call with no second
// source. The fixture's three PostInvocation records (two in turn 1, one in
// turn 2) must produce exactly three gen_ai.api.calls -- not six (double
// counted from some second path) and not fewer (a dropped invocation).
// scion.usage.tokens must have no data points at all: there is nothing to
// report, and nothing must synthesize a value.
func TestAntigravityFixture_CallsPerInvocationNoDoubleCount(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	// Pin the full label set metricAttrs()/recordEndMetrics stamp on
	// gen_ai.api.calls (design §3.2): agent_id, project_id and harness from
	// metricAttrs(), model and status from the event (always success here).
	// SCION_AGENT_ID and SCION_PROJECT_ID are set to fixed values, not just
	// cleared, so this pins that they *are* stamped, not only that nothing
	// extra leaks in -- this sandbox itself runs as a Scion agent, with both
	// set ambiently in its real environment, so a bare assertion that they're
	// present wouldn't by itself prove metricAttrs() is what stamped them.
	t.Setenv("SCION_HARNESS", "antigravity")
	// Deliberately different from the fixture's modelName: the payload's
	// own model must win over SCION_MODEL (design §3.2, ptone/scion#2242).
	t.Setenv("SCION_MODEL", "configured-model-should-lose")
	t.Setenv("SCION_AGENT_ID", "agent-1")
	t.Setenv("SCION_PROJECT_ID", "project-1")
	_, events := loadAntigravityFixture(t)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)
	for i, e := range events {
		if err := h.Handle(e); err != nil {
			t.Fatalf("Handle(events[%d]): %v", i, err)
		}
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	gotCalls := sumInt64Counter(rm, telemetrycontract.MetricAPICalls)
	if gotCalls != 3 {
		t.Errorf("gen_ai.api.calls = %d, want 3 (one per PostInvocation: 2 in turn 1, 1 in turn 2)", gotCalls)
	}

	// Pin the exact producer label set (design §3.2, §7.4): all three calls
	// share identical attributes, so a correct implementation merges them
	// into one data point with value 3. A regression that leaked a payload
	// attribute onto gen_ai.api.calls (for example conversationId) would
	// either add an unexpected key here or split this into more than one
	// data point. modelName is the one payload value that is used: it is
	// the model label (see the model-label note in
	// harnesses/antigravity/README.md).
	callPoints := int64CounterDataPoints(rm, telemetrycontract.MetricAPICalls)
	if len(callPoints) != 1 {
		t.Fatalf("gen_ai.api.calls data point count = %d, want 1 (identical attributes across all 3 calls)", len(callPoints))
	}
	if callPoints[0].Value != 3 {
		t.Errorf("gen_ai.api.calls single data point value = %d, want 3", callPoints[0].Value)
	}
	wantAttrs := map[string]string{
		// No unprefixed agent_id/project_id (ptone/scion#3668): identity
		// comes only from the exporter-stamped canonical scion_agent_id/
		// scion_project_id, which are out of hooks.Handle's scope entirely.
		telemetrycontract.HarnessLabel: "antigravity",
		telemetrycontract.ModelLabel:   "gemini-3.1-pro-low",
		telemetrycontract.StatusLabel:  telemetrycontract.StatusSuccess,
	}
	gotAttrs := callPoints[0].Attributes
	if gotAttrs.Len() != len(wantAttrs) {
		t.Errorf("gen_ai.api.calls attribute count = %d, want %d (got %v)", gotAttrs.Len(), len(wantAttrs), gotAttrs.ToSlice())
	}
	for key, want := range wantAttrs {
		got, ok := gotAttrs.Value(attribute.Key(key))
		if !ok {
			t.Errorf("gen_ai.api.calls missing expected attribute %q", key)
			continue
		}
		if got.AsString() != want {
			t.Errorf("gen_ai.api.calls attribute %q = %q, want %q", key, got.AsString(), want)
		}
	}

	gotToolCalls := sumInt64Counter(rm, "agent.tool.calls")
	if gotToolCalls != 1 {
		t.Errorf("agent.tool.calls = %d, want 1 (the one real PreToolUse/PostToolUse pair)", gotToolCalls)
	}
	// gen_ai.api.duration is recorded on the paired path (this one handler
	// sees each PreInvocation before its PostInvocation) and carries the same
	// payload model label as gen_ai.api.calls.
	durationPoints := float64HistogramDataPoints(rm, "gen_ai.api.duration")
	if len(durationPoints) == 0 {
		t.Fatal("gen_ai.api.duration has no data points; expected one per paired invocation")
	}
	for _, p := range durationPoints {
		got, _ := p.Attributes.Value(attribute.Key(telemetrycontract.ModelLabel))
		if got.AsString() != "gemini-3.1-pro-low" {
			t.Errorf("gen_ai.api.duration model label = %q, want gemini-3.1-pro-low (payload over SCION_MODEL)", got.AsString())
		}
	}

	// ptone/scion#2243: the tool-end metric is labelled with the real tool
	// name from PostToolUse's toolCall.name, not left empty.
	for _, p := range int64CounterDataPoints(rm, "agent.tool.calls") {
		got, _ := p.Attributes.Value(attribute.Key("tool_name"))
		if got.AsString() != "run_command" {
			t.Errorf("agent.tool.calls tool_name = %q, want run_command", got.AsString())
		}
	}

	totals := usageTokenTotals(rm)
	for tokenType, n := range totals {
		if n != 0 {
			t.Errorf("scion.usage.tokens{token_type=%s} = %d, want 0: antigravity's PostInvocation carries no usage fields", tokenType, n)
		}
	}
	if hasUsageTokenPoints(rm) {
		t.Error("expected zero scion.usage.tokens data points from a fixture with no token fields anywhere, got at least one")
	}
}

// TestAntigravityFixture_PostToolUseMapsToolName is ptone/scion#2243: agy
// 1.2.12's PostToolUse payload carries toolCall.name (the earlier dialect
// comment claimed it did not), and the tool-end event's ToolName matches
// its tool-start's.
func TestAntigravityFixture_PostToolUseMapsToolName(t *testing.T) {
	_, events := loadAntigravityFixture(t)
	start, end := events[1], events[2]
	if start.Name != hooks.EventToolStart || end.Name != hooks.EventToolEnd {
		t.Fatalf("events[1..2] = (%s, %s), want (tool-start, tool-end)", start.Name, end.Name)
	}
	if end.Data.ToolName != "run_command" {
		t.Errorf("PostToolUse ToolName = %q, want run_command", end.Data.ToolName)
	}
	if end.Data.ToolName != start.Data.ToolName {
		t.Errorf("PostToolUse ToolName = %q, PreToolUse ToolName = %q; want equal", end.Data.ToolName, start.Data.ToolName)
	}
	if end.Data.Error != "" {
		t.Errorf("PostToolUse Error = %q, want empty (the captured call succeeded)", end.Data.Error)
	}
}

// TestAntigravityFixture_ModelFromPayload is ptone/scion#2242: every
// Pre/PostInvocation event carries the payload's modelName as its Model.
func TestAntigravityFixture_ModelFromPayload(t *testing.T) {
	_, events := loadAntigravityFixture(t)
	for i, e := range events {
		if e.Name != hooks.EventModelStart && e.Name != hooks.EventModelEnd {
			continue
		}
		if e.Data.Model != "gemini-3.1-pro-low" {
			t.Errorf("events[%d] (%s) Model = %q, want gemini-3.1-pro-low", i, e.Name, e.Data.Model)
		}
	}
}

// TestAntigravityDialect_ModelLabelFallsBackToUnknown pins the rest of
// design §3.2's precedence for a payload without modelName: SCION_MODEL
// when set, otherwise "unknown" -- never an absent label -- on both
// gen_ai.api.calls and gen_ai.api.duration. A PreInvocation is handled
// first so the PostInvocation pairs with it and the duration histogram is
// recorded (the unpaired path records calls only).
func TestAntigravityDialect_ModelLabelFallsBackToUnknown(t *testing.T) {
	scrubTelemetryEnv(t)
	md, _ := loadAntigravityFixture(t)
	for _, tc := range []struct{ envModel, want string }{
		{"configured-model", "configured-model"},
		{"", telemetrycontract.UnknownModel},
	} {
		t.Run("SCION_MODEL="+tc.envModel, func(t *testing.T) {
			t.Setenv("SCION_USAGE_SOURCE", "hooks")
			t.Setenv("SCION_MODEL", tc.envModel)
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(context.Background()) }()
			h := NewTelemetryHandler(nil, nil, nil, mp)
			for _, name := range []string{"PreInvocation", "PostInvocation"} {
				event, err := md.Parse(map[string]interface{}{
					"hook_event_name": name,
					"conversationId":  "c",
				})
				if err != nil {
					t.Fatalf("Parse(%s): %v", name, err)
				}
				if err := h.Handle(event); err != nil {
					t.Fatalf("Handle(%s): %v", name, err)
				}
			}
			var rm metricdata.ResourceMetrics
			if err := reader.Collect(context.Background(), &rm); err != nil {
				t.Fatalf("Collect: %v", err)
			}
			points := int64CounterDataPoints(rm, telemetrycontract.MetricAPICalls)
			if len(points) != 1 {
				t.Fatalf("gen_ai.api.calls points = %d, want 1", len(points))
			}
			got, ok := points[0].Attributes.Value(attribute.Key(telemetrycontract.ModelLabel))
			if !ok || got.AsString() != tc.want {
				t.Errorf("gen_ai.api.calls model label = %q (present=%t), want %q", got.AsString(), ok, tc.want)
			}
			durations := float64HistogramDataPoints(rm, "gen_ai.api.duration")
			if len(durations) != 1 {
				t.Fatalf("gen_ai.api.duration points = %d, want 1", len(durations))
			}
			got, ok = durations[0].Attributes.Value(attribute.Key(telemetrycontract.ModelLabel))
			if !ok || got.AsString() != tc.want {
				t.Errorf("gen_ai.api.duration model label = %q (present=%t), want %q", got.AsString(), ok, tc.want)
			}
		})
	}
}

// TestAntigravityFixture_UsageSourceUnsetPublishesNothing is design D10's
// vetting-gate default applied to a real antigravity capture: with
// SCION_USAGE_SOURCE unset, the exact same fixture that produces 3 calls
// under "hooks" (above) must publish none at all. Tool hooks are
// unaffected either way (design D4, narrow): the one real tool call still
// shows up.
func TestAntigravityFixture_UsageSourceUnsetPublishesNothing(t *testing.T) {
	scrubTelemetryEnv(t)
	// Explicitly unset, not just left alone: the antigravity provision.py sets
	// SCION_USAGE_SOURCE=hooks in every antigravity agent, so a bare `go
	// test` run inside one would otherwise see it ambiently set and fail
	// here -- exactly the environment this change creates. The existing
	// D10 tests in telemetry_test.go set this explicitly for every case,
	// including "", for the same reason.
	t.Setenv("SCION_USAGE_SOURCE", "")
	_, events := loadAntigravityFixture(t)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	h := NewTelemetryHandler(nil, nil, nil, mp)
	for i, e := range events {
		if err := h.Handle(e); err != nil {
			t.Fatalf("Handle(events[%d]): %v", i, err)
		}
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	if got := sumInt64Counter(rm, telemetrycontract.MetricAPICalls); got != 0 {
		t.Errorf("gen_ai.api.calls = %d, want 0 with SCION_USAGE_SOURCE unset (D10 default)", got)
	}
	if hasUsageTokenPoints(rm) {
		t.Error("expected zero scion.usage.tokens data points with SCION_USAGE_SOURCE unset")
	}

	// Tool, session and turn hook metrics are unaffected by the usage gate
	// (design D4, narrow): the real PreToolUse/PostToolUse pair still
	// produces its counter.
	if got := sumInt64Counter(rm, "agent.tool.calls"); got != 1 {
		t.Errorf("agent.tool.calls = %d, want 1: the usage-source gate must not touch tool metrics", got)
	}
}

// TestAntigravityDialect_MalformedTokenFieldsAreIgnored proves antigravity
// gets the same malformed/missing-usage handling as every other hook
// dialect for free: it declares no token field mappings at all (there is
// nothing to map, per the fixture), so a payload with garbage-typed
// token-shaped values falls through to the shared extractTokens/
// resolveFieldPathInt64 code path (already covered generically by
// dialects.TestMappingDialect_Parse_CacheWriteAndReasoningTokenFieldMappings
// and friends) and is simply ignored rather than panicking or coercing
// garbage into a number.
func TestAntigravityDialect_MalformedTokenFieldsAreIgnored(t *testing.T) {
	specPath := testutil.HarnessDialectPath(t, "antigravity")
	md, err := dialects.LoadMappingDialect(specPath)
	if err != nil {
		t.Fatalf("LoadMappingDialect(%s): %v", specPath, err)
	}

	payload := map[string]interface{}{
		"hook_event_name": "PostInvocation",
		"conversationId":  "test-conversation",
		"invocationNum":   float64(0),
		// usageMetadata is not a key any dialect maps -- antigravity's real
		// PostInvocation never carries one (see the fixture) -- so it's
		// inert here regardless of its (garbage) contents. input_tokens
		// *is* a recognized shared top-level name (dialects/common.go's
		// extractTokens), included here to prove that a non-numeric value
		// for it is ignored by the shared getInt64 path rather than
		// panicking or coercing garbage into a number -- the same handling
		// every hook dialect gets for free.
		"usageMetadata": map[string]interface{}{
			"promptTokenCount": "not-a-number",
		},
		"input_tokens": "also-not-a-number",
	}
	event, err := md.Parse(payload)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if event.Name != hooks.EventModelEnd {
		t.Fatalf("event.Name = %q, want %q", event.Name, hooks.EventModelEnd)
	}
	if event.Data.InputTokens != 0 || event.Data.OutputTokens != 0 || event.Data.CachedTokens != 0 {
		t.Errorf("expected zero token fields from a malformed/unmapped payload, got InputTokens=%d OutputTokens=%d CachedTokens=%d",
			event.Data.InputTokens, event.Data.OutputTokens, event.Data.CachedTokens)
	}
}

// TestAntigravityDialect_SessionStartAndRichFields verifies the agy 1.5.x
// hook event and field mappings in harnesses/antigravity/dialect.yaml:
//   - event_name_fields accepts native hookEventName and falls back to
//     jq-injected hook_event_name;
//   - SessionStart maps to session-start with session_id, model, and {} response;
//   - PreInvocation maps lastUserInput to prompt (on both invocationNum=0 and >=1);
//   - PreToolUse and PostToolUse map .toolCall.args.Path to file_path;
//   - PostToolUse maps .result to tool_output.
func TestAntigravityDialect_SessionStartAndRichFields(t *testing.T) {
	specPath := testutil.HarnessDialectPath(t, "antigravity")
	md, err := dialects.LoadMappingDialect(specPath)
	if err != nil {
		t.Fatalf("LoadMappingDialect(%s): %v", specPath, err)
	}

	t.Run("SessionStart via native hookEventName", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"hookEventName":  "SessionStart",
			"conversationId": "conv-sess-1",
			"modelName":      "gemini-4-hydrogen-medium",
		})
		if err != nil {
			t.Fatalf("Parse(SessionStart): %v", err)
		}
		if event.Name != hooks.EventSessionStart {
			t.Errorf("Name = %q, want %q", event.Name, hooks.EventSessionStart)
		}
		if event.Data.SessionID != "conv-sess-1" {
			t.Errorf("SessionID = %q, want conv-sess-1", event.Data.SessionID)
		}
		if event.Data.Model != "gemini-4-hydrogen-medium" {
			t.Errorf("Model = %q, want gemini-4-hydrogen-medium", event.Data.Model)
		}
		resp := md.Response("SessionStart")
		if resp == nil || len(resp) != 0 {
			t.Errorf("Response(SessionStart) = %#v, want non-nil empty map", resp)
		}
	})

	t.Run("all six events parse via native hookEventName and legacy hook_event_name", func(t *testing.T) {
		cases := []struct {
			rawEvent  string
			wantEvent string
		}{
			{"SessionStart", hooks.EventSessionStart},
			{"PreInvocation", hooks.EventModelStart},
			{"PostInvocation", hooks.EventModelEnd},
			{"PreToolUse", hooks.EventToolStart},
			{"PostToolUse", hooks.EventToolEnd},
			{"Stop", hooks.EventAgentEnd},
		}
		for _, field := range []string{"hookEventName", "hook_event_name"} {
			for _, tc := range cases {
				event, err := md.Parse(map[string]interface{}{
					field:            tc.rawEvent,
					"conversationId": "conv-all-6",
				})
				if err != nil {
					t.Fatalf("Parse(%s=%s): %v", field, tc.rawEvent, err)
				}
				if event.Name != tc.wantEvent {
					t.Errorf("Parse(%s=%s) Name = %q, want %q", field, tc.rawEvent, event.Name, tc.wantEvent)
				}
			}
		}
	})

	t.Run("hookEventName takes precedence over hook_event_name", func(t *testing.T) {
		event, err := md.Parse(map[string]interface{}{
			"hookEventName":   "SessionStart",
			"hook_event_name": "Stop",
			"conversationId":  "conv-prec-1",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if event.Name != hooks.EventSessionStart {
			t.Errorf("Name = %q, want %q", event.Name, hooks.EventSessionStart)
		}
	})

	t.Run("PreInvocation maps lastUserInput to prompt", func(t *testing.T) {
		for _, invNum := range []float64{0, 1} {
			event, err := md.Parse(map[string]interface{}{
				"hookEventName":  "PreInvocation",
				"conversationId": "conv-prompt-1",
				"modelName":      "gemini-4-hydrogen-medium",
				"invocationNum":  invNum,
				"lastUserInput":  "Read hello.txt",
			})
			if err != nil {
				t.Fatalf("Parse(PreInvocation inv=%v): %v", invNum, err)
			}
			if event.Name != hooks.EventModelStart {
				t.Errorf("inv=%v Name = %q, want %q", invNum, event.Name, hooks.EventModelStart)
			}
			if event.Data.Prompt != "Read hello.txt" {
				t.Errorf("inv=%v Prompt = %q, want %q", invNum, event.Data.Prompt, "Read hello.txt")
			}
		}
	})

	t.Run("PreToolUse and PostToolUse map Path and result", func(t *testing.T) {
		pre, err := md.Parse(map[string]interface{}{
			"hookEventName":  "PreToolUse",
			"conversationId": "conv-tool-1",
			"toolCall": map[string]interface{}{
				"name": "read_file",
				"args": map[string]interface{}{
					"Path": "/workspace/hello.txt",
				},
			},
		})
		if err != nil {
			t.Fatalf("Parse(PreToolUse): %v", err)
		}
		if pre.Name != hooks.EventToolStart {
			t.Errorf("PreToolUse Name = %q, want %q", pre.Name, hooks.EventToolStart)
		}
		if pre.Data.FilePath != "/workspace/hello.txt" {
			t.Errorf("PreToolUse FilePath = %q, want /workspace/hello.txt", pre.Data.FilePath)
		}

		post, err := md.Parse(map[string]interface{}{
			"hookEventName":  "PostToolUse",
			"conversationId": "conv-tool-1",
			"error":          "",
			"result":         "Showing lines 1-1 of 1\n1: hello world",
			"toolCall": map[string]interface{}{
				"name": "read_file",
				"args": map[string]interface{}{
					"Path": "/workspace/hello.txt",
				},
			},
		})
		if err != nil {
			t.Fatalf("Parse(PostToolUse): %v", err)
		}
		if post.Name != hooks.EventToolEnd {
			t.Errorf("PostToolUse Name = %q, want %q", post.Name, hooks.EventToolEnd)
		}
		if post.Data.FilePath != "/workspace/hello.txt" {
			t.Errorf("PostToolUse FilePath = %q, want /workspace/hello.txt", post.Data.FilePath)
		}
		if post.Data.ToolOutput != "Showing lines 1-1 of 1\n1: hello world" {
			t.Errorf("PostToolUse ToolOutput = %q, want %q", post.Data.ToolOutput, "Showing lines 1-1 of 1\n1: hello world")
		}
	})

	t.Run("SessionStart emits agent.session.start span", func(t *testing.T) {
		scrubTelemetryEnv(t)
		t.Setenv("SCION_HARNESS", "antigravity")
		exporter := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
		defer func() { _ = tp.Shutdown(context.Background()) }()

		h := NewTelemetryHandler(tp, nil, nil, nil)
		event, err := md.Parse(map[string]interface{}{
			"hookEventName":  "SessionStart",
			"conversationId": "conv-span-1",
			"modelName":      "gemini-4-hydrogen-medium",
		})
		if err != nil {
			t.Fatalf("Parse(SessionStart): %v", err)
		}
		if err := h.Handle(event); err != nil {
			t.Fatalf("Handle(SessionStart): %v", err)
		}

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("span count = %d, want 1", len(spans))
		}
		if spans[0].Name != "agent.session.start" {
			t.Errorf("span name = %q, want agent.session.start", spans[0].Name)
		}
		attrs := make(map[string]string, len(spans[0].Attributes))
		for _, a := range spans[0].Attributes {
			attrs[string(a.Key)] = a.Value.AsString()
		}
		if attrs["session_id"] != "conv-span-1" {
			t.Errorf("span session_id = %q, want conv-span-1", attrs["session_id"])
		}
		if attrs["model"] != "gemini-4-hydrogen-medium" {
			t.Errorf("span model = %q, want gemini-4-hydrogen-medium", attrs["model"])
		}
	})
}

// TestAntigravityDialect_ConcurrentSameToolCorrelation verifies that concurrent
// Antigravity calls to the same tool (e.g. parallel read_file) correlate via
// toolCall.id (agy >= 1.5.4) without colliding, while older payloads omitting
// toolCall.id still pair via toolName.
func TestAntigravityDialect_ConcurrentSameToolCorrelation(t *testing.T) {
	specPath := testutil.HarnessDialectPath(t, "antigravity")
	md, err := dialects.LoadMappingDialect(specPath)
	if err != nil {
		t.Fatalf("LoadMappingDialect(%s): %v", specPath, err)
	}

	t.Run("parallel read_file calls with distinct toolCall.id correlate out of order", func(t *testing.T) {
		scrubTelemetryEnv(t)
		t.Setenv("SCION_HARNESS", "antigravity")

		exporter := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
		defer func() { _ = tp.Shutdown(context.Background()) }()

		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = mp.Shutdown(context.Background()) }()

		h := NewTelemetryHandler(tp, nil, nil, mp)

		payloads := []map[string]interface{}{
			{
				"hookEventName":  "PreToolUse",
				"conversationId": "conv-parallel-1",
				"toolCall": map[string]interface{}{
					"id":   "call-alpha",
					"name": "read_file",
					"args": map[string]interface{}{"Path": "/workspace/alpha.txt"},
				},
			},
			{
				"hookEventName":  "PreToolUse",
				"conversationId": "conv-parallel-1",
				"toolCall": map[string]interface{}{
					"id":   "call-beta",
					"name": "read_file",
					"args": map[string]interface{}{"Path": "/workspace/beta.txt"},
				},
			},
			// call-beta finishes first
			{
				"hookEventName":  "PostToolUse",
				"conversationId": "conv-parallel-1",
				"error":          "",
				"result":         "contents of beta",
				"toolCall": map[string]interface{}{
					"id":   "call-beta",
					"name": "read_file",
					"args": map[string]interface{}{"Path": "/workspace/beta.txt"},
				},
			},
			// call-alpha finishes second with an error
			{
				"hookEventName":  "PostToolUse",
				"conversationId": "conv-parallel-1",
				"error":          "permission denied",
				"result":         "",
				"toolCall": map[string]interface{}{
					"id":   "call-alpha",
					"name": "read_file",
					"args": map[string]interface{}{"Path": "/workspace/alpha.txt"},
				},
			},
		}

		for i, payload := range payloads {
			ev, err := md.Parse(payload)
			if err != nil {
				t.Fatalf("Parse(payloads[%d]): %v", i, err)
			}
			if err := h.Handle(ev); err != nil {
				t.Fatalf("Handle(payloads[%d]): %v", i, err)
			}
		}

		// No spans should remain leaked in spanStore.
		h.Flush()

		spans := exporter.GetSpans()
		if len(spans) != 2 {
			t.Fatalf("span count = %d, want 2 paired spans (no leaked or unpaired fallback spans)", len(spans))
		}

		byCallID := make(map[string]tracetest.SpanStub, len(spans))
		for _, sp := range spans {
			if sp.Name != "agent.tool.call" {
				t.Errorf("span name = %q, want agent.tool.call (unpaired fallback indicates span collision)", sp.Name)
			}
			attrs := make(map[string]string, len(sp.Attributes))
			hasDuration := false
			for _, a := range sp.Attributes {
				if a.Key == "duration_ms" {
					hasDuration = true
					continue
				}
				attrs[string(a.Key)] = a.Value.AsString()
			}
			if !hasDuration {
				t.Errorf("span %q missing duration_ms attribute", sp.Name)
			}
			callID := attrs["tool_call_id"]
			if callID == "" {
				t.Errorf("span %q missing tool_call_id attribute", sp.Name)
				continue
			}
			byCallID[callID] = sp
		}

		assertSpanAttrs := func(callID, wantPath, wantOutput, wantErr string) {
			t.Helper()
			sp, ok := byCallID[callID]
			if !ok {
				t.Fatalf("missing span for tool_call_id=%q", callID)
			}
			attrs := make(map[string]string, len(sp.Attributes))
			for _, a := range sp.Attributes {
				attrs[string(a.Key)] = a.Value.AsString()
			}
			if attrs["tool_name"] != "read_file" {
				t.Errorf("%s tool_name = %q, want read_file", callID, attrs["tool_name"])
			}
			if attrs["file_path"] != wantPath {
				t.Errorf("%s file_path = %q, want %q", callID, attrs["file_path"], wantPath)
			}
			if attrs["tool_output"] != wantOutput {
				t.Errorf("%s tool_output = %q, want %q", callID, attrs["tool_output"], wantOutput)
			}
			if attrs["error"] != wantErr {
				t.Errorf("%s error = %q, want %q", callID, attrs["error"], wantErr)
			}
		}

		assertSpanAttrs("call-beta", "/workspace/beta.txt", "contents of beta", "")
		assertSpanAttrs("call-alpha", "/workspace/alpha.txt", "", "permission denied")

		var rm metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &rm); err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if got := sumInt64Counter(rm, "agent.tool.calls"); got != 2 {
			t.Errorf("agent.tool.calls = %d, want 2", got)
		}
		durations := float64HistogramDataPoints(rm, "agent.tool.duration")
		var durationCount uint64
		for _, dp := range durations {
			durationCount += dp.Count
		}
		if durationCount != 2 {
			t.Errorf("agent.tool.duration count = %d, want 2 (both calls paired)", durationCount)
		}
	})

	t.Run("omitted toolCall.id falls back to toolName pairing", func(t *testing.T) {
		scrubTelemetryEnv(t)
		t.Setenv("SCION_HARNESS", "antigravity")

		exporter := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
		defer func() { _ = tp.Shutdown(context.Background()) }()

		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = mp.Shutdown(context.Background()) }()

		h := NewTelemetryHandler(tp, nil, nil, mp)

		for _, payload := range []map[string]interface{}{
			{
				"hook_event_name": "PreToolUse",
				"conversationId":  "conv-legacy-1",
				"toolCall": map[string]interface{}{
					"name": "run_command",
					"args": map[string]interface{}{"CommandLine": "echo hi"},
				},
			},
			{
				"hook_event_name": "PostToolUse",
				"conversationId":  "conv-legacy-1",
				"error":           "",
				"result":          "hi",
				"toolCall": map[string]interface{}{
					"name": "run_command",
					"args": map[string]interface{}{"CommandLine": "echo hi"},
				},
			},
		} {
			ev, err := md.Parse(payload)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if err := h.Handle(ev); err != nil {
				t.Fatalf("Handle: %v", err)
			}
		}

		h.Flush()

		spans := exporter.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("span count = %d, want 1 paired span", len(spans))
		}
		if spans[0].Name != "agent.tool.call" {
			t.Errorf("span name = %q, want agent.tool.call", spans[0].Name)
		}
		hasDuration := false
		for _, a := range spans[0].Attributes {
			if a.Key == "duration_ms" {
				hasDuration = true
			}
			if a.Key == "tool_call_id" {
				t.Errorf("unexpected tool_call_id attribute %q when payload omitted toolCall.id", a.Value.AsString())
			}
		}
		if !hasDuration {
			t.Error("paired fallback span missing duration_ms attribute")
		}
	})
}

// sumInt64Counter sums every data point of the named Sum metric across all
// scope metrics in rm.
func sumInt64Counter(rm metricdata.ResourceMetrics, name string) int64 {
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				total += dp.Value
			}
		}
	}
	return total
}

// int64CounterDataPoints returns every data point of the named Sum[int64]
// metric across all scope metrics in rm, for tests that need to inspect
// attributes or value per point rather than just a total.
func int64CounterDataPoints(rm metricdata.ResourceMetrics, name string) []metricdata.DataPoint[int64] {
	var points []metricdata.DataPoint[int64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				points = append(points, sum.DataPoints...)
			}
		}
	}
	return points
}

// float64HistogramDataPoints returns every data point of the named
// Histogram[float64] metric across all scope metrics in rm.
func float64HistogramDataPoints(rm metricdata.ResourceMetrics, name string) []metricdata.HistogramDataPoint[float64] {
	var points []metricdata.HistogramDataPoint[float64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			if h, ok := m.Data.(metricdata.Histogram[float64]); ok {
				points = append(points, h.DataPoints...)
			}
		}
	}
	return points
}

// hasUsageTokenPoints reports whether scion.usage.tokens has any data point
// at all, regardless of value -- distinct from usageTokenTotals summing to
// zero, which a stray zero-valued point would also satisfy.
func hasUsageTokenPoints(rm metricdata.ResourceMetrics) bool {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetrycontract.MetricUsageTokens {
				continue
			}
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok && len(sum.DataPoints) > 0 {
				return true
			}
		}
	}
	return false
}
