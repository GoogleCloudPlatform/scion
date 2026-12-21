/*
Copyright 2026 The Scion Authors.
*/

package telemetry

import (
	"context"
	stdlog "log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	antigravityToolTurnFixturePath         = "testdata/usage/antigravity-1.5.31-tool-turn-logs.pb.json"
	antigravityTUIToolTurnFixturePath      = "testdata/usage/antigravity-1.5.31-tui-tool-turn-logs.pb.json"
	antigravityError400FixturePath         = "testdata/usage/antigravity-1.5.31-error-400-logs.pb.json"
	antigravityError429RetryFixturePath    = "testdata/usage/antigravity-1.5.31-error-429-retry-logs.pb.json"
	antigravityError429TerminalFixturePath = "testdata/usage/antigravity-1.5.31-error-429-terminal-logs.pb.json"
	antigravity161FixturePath              = "testdata/usage/antigravity-1.6.1-logs.pb.json"
)

// loadAntigravityUsageFixture loads a scrubbed agy OTLP/HTTP protobuf
// log capture from testdata/usage/.
func loadAntigravityUsageFixture(t *testing.T, path string) []*logspb.ResourceLogs {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading fixture %s: %v", path, err)
	}
	var req collogspb.ExportLogsServiceRequest
	if err := protojson.Unmarshal(data, &req); err != nil {
		t.Fatalf("unmarshaling fixture %s: %v", path, err)
	}
	if len(req.ResourceLogs) == 0 {
		t.Fatalf("fixture %s has no resource logs", path)
	}
	return req.ResourceLogs
}

func antigravityFixtureRecords(t *testing.T, path, eventName string) ([]*logspb.LogRecord, []string) {
	t.Helper()
	var records []*logspb.LogRecord
	var scopes []string
	for _, rl := range loadAntigravityUsageFixture(t, path) {
		for _, sl := range rl.ScopeLogs {
			scopeName := sl.GetScope().GetName()
			for _, record := range sl.LogRecords {
				ev, err := normalizedLogEventName(record, scopeName)
				if err == nil && ev == eventName {
					records = append(records, record)
					scopes = append(scopes, scopeName)
				}
			}
		}
	}
	return records, scopes
}

func TestAntigravityUsageRuleMatchesToolTurnFixtures(t *testing.T) {
	// Both headless (-p) and interactive TUI (--prompt-interactive) captures
	// emit identical antigravity.gen_ai.usage schemas and token counts.
	wantTokens := []map[string]int64{
		{
			// Call 1: input_tokens=700 (already exclusive of cache_read=300),
			// output_tokens=170 (already inclusive of thinking_output_tokens=50).
			telemetrycontract.TokenTypeInput:     700,
			telemetrycontract.TokenTypeOutput:    170,
			telemetrycontract.TokenTypeCacheRead: 300,
			telemetrycontract.TokenTypeReasoning: 50,
		},
		{
			// Call 2: input_tokens=900 (exclusive of cache_read=600),
			// output_tokens=120 (inclusive of thinking_output_tokens=40).
			telemetrycontract.TokenTypeInput:     900,
			telemetrycontract.TokenTypeOutput:    120,
			telemetrycontract.TokenTypeCacheRead: 600,
			telemetrycontract.TokenTypeReasoning: 40,
		},
	}

	for _, tc := range []struct {
		name string
		path string
	}{
		{"headless", antigravityToolTurnFixturePath},
		{"tui", antigravityTUIToolTurnFixturePath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records, scopes := antigravityFixtureRecords(t, tc.path, antigravityUsageEventName)
			if len(records) != 2 {
				t.Fatalf("fixture %s records = %d, want 2", antigravityUsageEventName, len(records))
			}
			for i, record := range records {
				if scopes[i] != "antigravity.language_server" {
					t.Fatalf("record[%d] scope = %q, want antigravity.language_server", i, scopes[i])
				}
				inc, matched, err := antigravityUsageRule{}.MatchLog(scopes[i], mustEventName(t, record, scopes[i]), record)
				if !matched || err != nil {
					t.Fatalf("record[%d]: matched=%v err=%v, want matched=true err=nil", i, matched, err)
				}
				if inc.Calls != 1 || inc.Status != telemetrycontract.StatusSuccess || inc.Model != "gemini-2.5-pro" {
					t.Fatalf("record[%d]: increment = %+v", i, inc)
				}
				assertTokensByType(t, inc.Tokens, wantTokens[i])
			}
		})
	}
}

func TestAntigravityUsageRuleMatchesErrorAndRetryFixtures(t *testing.T) {
	t.Run("error 400 terminal failure", func(t *testing.T) {
		records, scopes := antigravityFixtureRecords(t, antigravityError400FixturePath, antigravityUsageEventName)
		if len(records) != 1 {
			t.Fatalf("records = %d, want 1", len(records))
		}
		inc, matched, err := antigravityUsageRule{}.MatchLog(scopes[0], mustEventName(t, records[0], scopes[0]), records[0])
		if !matched || err != nil {
			t.Fatalf("matched=%v err=%v, want matched=true err=nil", matched, err)
		}
		// Error-path model passes through verbatim (gen_ai.response.model / gen_ai.request.model).
		if inc.Calls != 1 || inc.Status != telemetrycontract.StatusError || len(inc.Tokens) != 0 || inc.Model != "MODEL_PLACEHOLDER_M36" {
			t.Fatalf("increment = %+v, want tokenless error call with MODEL_PLACEHOLDER_M36", inc)
		}
	})

	t.Run("error 429 retried internally to 200", func(t *testing.T) {
		records, scopes := antigravityFixtureRecords(t, antigravityError429RetryFixturePath, antigravityUsageEventName)
		if len(records) != 1 {
			t.Fatalf("records = %d, want 1", len(records))
		}
		inc, matched, err := antigravityUsageRule{}.MatchLog(scopes[0], mustEventName(t, records[0], scopes[0]), records[0])
		if !matched || err != nil {
			t.Fatalf("matched=%v err=%v, want matched=true err=nil", matched, err)
		}
		if inc.Calls != 1 || inc.Status != telemetrycontract.StatusSuccess || inc.Model != "gemini-2.5-pro" {
			t.Fatalf("increment = %+v", inc)
		}
		assertTokensByType(t, inc.Tokens, map[string]int64{
			telemetrycontract.TokenTypeInput:     400,
			telemetrycontract.TokenTypeOutput:    45,
			telemetrycontract.TokenTypeCacheRead: 100,
			telemetrycontract.TokenTypeReasoning: 15,
		})
	})

	t.Run("error 429 terminal retry failure", func(t *testing.T) {
		records, scopes := antigravityFixtureRecords(t, antigravityError429TerminalFixturePath, antigravityUsageEventName)
		if len(records) != 1 {
			t.Fatalf("records = %d, want 1", len(records))
		}
		inc, matched, err := antigravityUsageRule{}.MatchLog(scopes[0], mustEventName(t, records[0], scopes[0]), records[0])
		if !matched || err != nil {
			t.Fatalf("matched=%v err=%v, want matched=true err=nil", matched, err)
		}
		if inc.Calls != 1 || inc.Status != telemetrycontract.StatusError || len(inc.Tokens) != 0 || inc.Model != "MODEL_PLACEHOLDER_M36" {
			t.Fatalf("increment = %+v, want tokenless error call with MODEL_PLACEHOLDER_M36", inc)
		}
	})
}

func TestAntigravityUsageRuleIgnoresSiblingEvents(t *testing.T) {
	for _, eventName := range []string{
		"antigravity.step.completed",
		"antigravity.hook",
		"antigravity.tool.execution",
		"antigravity.execution.completed",
	} {
		records, scopes := antigravityFixtureRecords(t, antigravityToolTurnFixturePath, eventName)
		if len(records) == 0 {
			t.Fatalf("fixture has no %s record", eventName)
		}
		for i, record := range records {
			if _, matched, err := (antigravityUsageRule{}).MatchLog(scopes[i], mustEventName(t, record, scopes[i]), record); matched || err != nil {
				t.Errorf("%s[%d]: matched=%v err=%v, want matched=false err=nil", eventName, i, matched, err)
			}
		}
	}
}

func antigravityUsageRecord(extra ...*commonpb.KeyValue) *logspb.LogRecord {
	attrs := []*commonpb.KeyValue{
		{Key: "event.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: antigravityUsageEventName}}},
		{Key: "gen_ai.request.model", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "MODEL_PLACEHOLDER_M36"}}},
		{Key: "gen_ai.response.model", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "gemini-2.5-pro"}}},
	}
	return &logspb.LogRecord{
		SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_INFO,
		SeverityText:   "INFO",
		Body:           &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: antigravityUsageEventName}},
		Attributes:     append(attrs, extra...),
	}
}

func antigravityIntAttr(key string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}}
}

func antigravityStrAttr(key, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func TestAntigravityUsageRuleAllTokenTypesAndModelFallback(t *testing.T) {
	t.Run("all 5 token types mapped directly without double subtraction or addition", func(t *testing.T) {
		record := antigravityUsageRecord(
			antigravityIntAttr("gen_ai.usage.input_tokens", 700),
			antigravityIntAttr("gen_ai.usage.output_tokens", 170),
			antigravityIntAttr("gen_ai.usage.cache_read.input_tokens", 300),
			antigravityIntAttr("gen_ai.usage.cache_creation.input_tokens", 150),
			antigravityIntAttr("antigravity.usage.thinking_output_tokens", 50),
		)
		inc, matched, err := antigravityUsageRule{}.MatchLog("antigravity.language_server", antigravityUsageEventName, record)
		if !matched || err != nil {
			t.Fatalf("matched=%v err=%v, want matched=true err=nil", matched, err)
		}
		assertTokensByType(t, inc.Tokens, map[string]int64{
			telemetrycontract.TokenTypeInput:      700,
			telemetrycontract.TokenTypeOutput:     170,
			telemetrycontract.TokenTypeCacheRead:  300,
			telemetrycontract.TokenTypeCacheWrite: 150,
			telemetrycontract.TokenTypeReasoning:  50,
		})
	})

	t.Run("falls back verbatim to gen_ai.request.model when gen_ai.response.model is absent", func(t *testing.T) {
		record := &logspb.LogRecord{
			SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_INFO,
			Attributes: []*commonpb.KeyValue{
				antigravityStrAttr("event.name", antigravityUsageEventName),
				antigravityStrAttr("gen_ai.request.model", "MODEL_PLACEHOLDER_M36"),
				antigravityIntAttr("gen_ai.usage.input_tokens", 10),
				antigravityIntAttr("gen_ai.usage.output_tokens", 5),
			},
		}
		inc, matched, err := antigravityUsageRule{}.MatchLog("antigravity.language_server", antigravityUsageEventName, record)
		if !matched || err != nil || inc.Model != "MODEL_PLACEHOLDER_M36" {
			t.Fatalf("matched=%v err=%v inc=%+v, want Model=MODEL_PLACEHOLDER_M36", matched, err, inc)
		}
	})

	t.Run("severity ERROR without error.type still emits StatusError", func(t *testing.T) {
		record := antigravityUsageRecord(
			antigravityIntAttr("gen_ai.usage.input_tokens", 100),
		)
		record.SeverityNumber = logspb.SeverityNumber_SEVERITY_NUMBER_ERROR
		inc, matched, err := antigravityUsageRule{}.MatchLog("antigravity.language_server", antigravityUsageEventName, record)
		if !matched || err != nil || inc.Status != telemetrycontract.StatusError || inc.Calls != 1 || len(inc.Tokens) != 0 {
			t.Fatalf("matched=%v err=%v inc=%+v, want tokenless error call", matched, err, inc)
		}
	})

	t.Run("error.type on INFO record still emits StatusError", func(t *testing.T) {
		record := antigravityUsageRecord(
			antigravityStrAttr("error.type", "generator_error"),
			antigravityIntAttr("gen_ai.usage.input_tokens", 100),
		)
		inc, matched, err := antigravityUsageRule{}.MatchLog("antigravity.language_server", antigravityUsageEventName, record)
		if !matched || err != nil || inc.Status != telemetrycontract.StatusError || inc.Calls != 1 || len(inc.Tokens) != 0 {
			t.Fatalf("matched=%v err=%v inc=%+v, want tokenless error call", matched, err, inc)
		}
	})
}

func TestAntigravityUsageRuleMalformedCases(t *testing.T) {
	cases := []struct {
		name  string
		attrs []*commonpb.KeyValue
	}{
		{"negative input", []*commonpb.KeyValue{antigravityIntAttr("gen_ai.usage.input_tokens", -1)}},
		{"negative output", []*commonpb.KeyValue{antigravityIntAttr("gen_ai.usage.output_tokens", -5)}},
		{"non-numeric cache_read", []*commonpb.KeyValue{antigravityStrAttr("gen_ai.usage.cache_read.input_tokens", "bad")}},
		{"non-numeric cache_write", []*commonpb.KeyValue{antigravityStrAttr("gen_ai.usage.cache_creation.input_tokens", "bad")}},
		{"non-numeric thinking", []*commonpb.KeyValue{antigravityStrAttr("antigravity.usage.thinking_output_tokens", "lots")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := antigravityUsageRecord(tc.attrs...)
			inc, matched, err := antigravityUsageRule{}.MatchLog("antigravity.language_server", antigravityUsageEventName, record)
			if !matched || err == nil {
				t.Fatalf("matched=%v err=%v, want matched=true err!=nil", matched, err)
			}
			if inc.Calls != 1 || inc.Status != telemetrycontract.StatusSuccess || len(inc.Tokens) != 0 {
				t.Fatalf("increment = %+v, want a counted success call with no tokens", inc)
			}
		})
	}
}

func TestAntigravityUsageRuleZeroUsage(t *testing.T) {
	record := antigravityUsageRecord(
		antigravityIntAttr("gen_ai.usage.input_tokens", 0),
		antigravityIntAttr("gen_ai.usage.output_tokens", 0),
	)
	inc, matched, err := antigravityUsageRule{}.MatchLog("antigravity.language_server", antigravityUsageEventName, record)
	if !matched || err != nil || inc.Calls != 1 || len(inc.Tokens) != 0 {
		t.Fatalf("matched=%v err=%v increment=%+v, want one call and no tokens", matched, err, inc)
	}
}

func TestNewUsageDeriverBuildsAntigravityRule(t *testing.T) {
	t.Setenv("SCION_HARNESS", "antigravity")
	t.Setenv("SCION_USAGE_SOURCE", "native")
	d, err := NewUsageDeriver(context.Background(), &Config{Enabled: true, GRPCPort: availableTCPPort(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownTestDeriver(d) })
	if len(d.rules) != 1 {
		t.Fatalf("rules = %d, want 1", len(d.rules))
	}
	if _, ok := d.rules[0].(antigravityUsageRule); !ok {
		t.Fatalf("rule = %T, want antigravityUsageRule", d.rules[0])
	}
}

func TestNewUsageDeriverAntigravityStaysOffWithoutNativeSource(t *testing.T) {
	t.Setenv("SCION_HARNESS", "antigravity")
	t.Setenv("SCION_USAGE_SOURCE", "")
	d, err := NewUsageDeriver(context.Background(), &Config{Enabled: true, GRPCPort: availableTCPPort(t)})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.rules) != 0 {
		t.Fatal("antigravity deriver must be a no-op unless SCION_USAGE_SOURCE=native")
	}
}

func TestPipelineDerivesAntigravityUsageEndToEnd(t *testing.T) {
	combined := append(
		loadAntigravityUsageFixture(t, antigravityToolTurnFixturePath),
		loadAntigravityUsageFixture(t, antigravityError400FixturePath)...,
	)
	result := deriveUsageThroughPipeline(t, "antigravity", combined)
	if result.diag.Derived != 3 || result.diag.Malformed != 0 || result.diag.Duplicate != 0 {
		t.Fatalf("diagnostics = %+v, want Derived=3 Malformed=0 Duplicate=0", result.diag)
	}
	if len(result.callsByStatus) != 2 || result.callsByStatus["success"] != 2 || result.callsByStatus["error"] != 1 {
		t.Fatalf("calls by status = %+v, want success=2 error=1", result.callsByStatus)
	}
	assertTokensByType(t, result.tokensByType, map[string]int64{
		telemetrycontract.TokenTypeInput:     1600,
		telemetrycontract.TokenTypeOutput:    290,
		telemetrycontract.TokenTypeCacheRead: 900,
		telemetrycontract.TokenTypeReasoning: 90,
	})
	for _, labels := range result.tokenLabels {
		if labels["harness"] != "antigravity" || labels["model"] != "gemini-2.5-pro" {
			t.Errorf("unexpected tokens series labels: %+v", labels)
		}
	}
}

func TestUsageAnalyticsAntigravityFixture(t *testing.T) {
	setAnalyticsEnv(t, "antigravity")
	d, o := analyticsDeriver(t, filepath.Join(t.TempDir(), "ob"), antigravityUsageRule{})
	toolFixture := loadAntigravityUsageFixture(t, antigravityToolTurnFixturePath)
	errFixture := loadAntigravityUsageFixture(t, antigravityError400FixturePath)
	feed(d, toolFixture)
	feed(d, errFixture)

	evs := stagedEvents(t, o)
	if len(evs) != 3 {
		t.Fatalf("staged events = %d, want 3 (2 success + 1 error)", len(evs))
	}

	if evs[0].UsageSource != telemetrycontract.UsageSourceNative ||
		evs[0].SourceKind != "antigravity.gen_ai.usage" ||
		evs[0].Harness != "antigravity" ||
		evs[0].HarnessVersion != "1.5.31" ||
		evs[0].Model != "gemini-2.5-pro" ||
		evs[0].SessionID != "00000000-0000-4000-8000-000000000001" ||
		evs[0].Status != telemetrycontract.StatusSuccess ||
		evs[0].Calls != 1 {
		t.Fatalf("evs[0] metadata = %+v", evs[0])
	}
	assertTokens(t, "antigravity call 1", evs[0], tokenView{
		Input: i64(700), Output: i64(170), CacheRead: i64(300), CacheWrite: i64(0), Reasoning: i64(50),
		Overlaps: true, Derivation: telemetrycontract.InputDerivationReported, Status: telemetrycontract.TokenStatusReported,
	})

	assertTokens(t, "antigravity call 2", evs[1], tokenView{
		Input: i64(900), Output: i64(120), CacheRead: i64(600), CacheWrite: i64(0), Reasoning: i64(40),
		Overlaps: true, Derivation: telemetrycontract.InputDerivationReported, Status: telemetrycontract.TokenStatusReported,
	})

	if evs[2].SourceKind != "antigravity.gen_ai.usage" ||
		evs[2].SessionID != "00000000-0000-4000-8000-000000000001" ||
		evs[2].Model != "MODEL_PLACEHOLDER_M36" ||
		evs[2].Status != telemetrycontract.StatusError ||
		evs[2].Calls != 1 ||
		evs[2].TokenStatus != telemetrycontract.TokenStatusNotReported {
		t.Fatalf("evs[2] = %+v", evs[2])
	}

	// Replaying the exact same fixtures dedupes at the counter layer.
	feed(d, toolFixture)
	feed(d, errFixture)
	if diag := d.Diagnostics(); diag.Derived != 3 || diag.Duplicate != 3 {
		t.Fatalf("after replay diagnostics = %+v, want Derived=3 Duplicate=3", diag)
	}
}

func TestAPIOutcomeAntigravityFixtures(t *testing.T) {
	t.Run("error 400 maps antigravity.retry_reason", func(t *testing.T) {
		records, _ := antigravityFixtureRecords(t, antigravityError400FixturePath, antigravityUsageEventName)
		out := apiOutcomeFromRecord(records[0], usageIncrement{Model: "MODEL_PLACEHOLDER_M36", Status: telemetrycontract.StatusError, Calls: 1}, time.Now())
		if out.OK || out.Model != "MODEL_PLACEHOLDER_M36" || out.Message != "RETRY_REASON_NON_RECOVERABLE" {
			t.Fatalf("outcome = %+v, want OK=false Model=MODEL_PLACEHOLDER_M36 Message=RETRY_REASON_NON_RECOVERABLE", out)
		}
	})

	t.Run("error 429 terminal maps RETRY_REASON_API_RETRYABLE", func(t *testing.T) {
		records, _ := antigravityFixtureRecords(t, antigravityError429TerminalFixturePath, antigravityUsageEventName)
		out := apiOutcomeFromRecord(records[0], usageIncrement{Model: "MODEL_PLACEHOLDER_M36", Status: telemetrycontract.StatusError, Calls: 1}, time.Now())
		if out.OK || out.Message != "RETRY_REASON_API_RETRYABLE" {
			t.Fatalf("outcome = %+v, want OK=false Message=RETRY_REASON_API_RETRYABLE", out)
		}
	})
}

func TestAntigravityUsageRuleMatches161Fixture(t *testing.T) {
	records, scopes := antigravityFixtureRecords(t, antigravity161FixturePath, antigravityUsageEventName)
	if len(records) != 1 {
		t.Fatalf("fixture %s records = %d, want 1", antigravityUsageEventName, len(records))
	}
	if scopes[0] != "antigravity.language_server" {
		t.Fatalf("scope = %q, want antigravity.language_server", scopes[0])
	}
	inc, matched, err := antigravityUsageRule{}.MatchLog(scopes[0], mustEventName(t, records[0], scopes[0]), records[0])
	if !matched || err != nil {
		t.Fatalf("matched=%v err=%v, want matched=true err=nil", matched, err)
	}
	if inc.Calls != 1 || inc.Status != telemetrycontract.StatusSuccess || inc.Model != "gemini-4-carbon" {
		t.Fatalf("increment = %+v", inc)
	}
	// output_tokens=297 is inclusive of thinking_output_tokens=212 (response_output_tokens=85).
	assertTokensByType(t, inc.Tokens, map[string]int64{
		telemetrycontract.TokenTypeInput:     14424,
		telemetrycontract.TokenTypeOutput:    297,
		telemetrycontract.TokenTypeReasoning: 212,
	})

	// Verify sibling events in the 1.6.1 capture are still ignored.
	for _, eventName := range []string{
		"antigravity.step.completed",
		"antigravity.hook",
		"antigravity.tool.execution",
		"antigravity.execution.completed",
	} {
		sibRecords, sibScopes := antigravityFixtureRecords(t, antigravity161FixturePath, eventName)
		if len(sibRecords) == 0 {
			t.Fatalf("1.6.1 fixture has no %s record", eventName)
		}
		for i, record := range sibRecords {
			if _, matched, err := (antigravityUsageRule{}).MatchLog(sibScopes[i], mustEventName(t, record, sibScopes[i]), record); matched || err != nil {
				t.Errorf("1.6.1 %s[%d]: matched=%v err=%v, want matched=false err=nil", eventName, i, matched, err)
			}
		}
	}

	// Verify end-to-end analytics staging reports HarnessVersion 1.6.1 without error.
	setAnalyticsEnv(t, "antigravity")
	d, o := analyticsDeriver(t, filepath.Join(t.TempDir(), "ob-161"), antigravityUsageRule{})
	feed(d, loadAntigravityUsageFixture(t, antigravity161FixturePath))
	evs := stagedEvents(t, o)
	if len(evs) != 1 {
		t.Fatalf("staged events = %d, want 1", len(evs))
	}
	if evs[0].HarnessVersion != "1.6.1" || evs[0].Model != "gemini-4-carbon" || evs[0].Status != telemetrycontract.StatusSuccess {
		t.Fatalf("evs[0] metadata = %+v", evs[0])
	}
	assertTokens(t, "antigravity 1.6.1 call", evs[0], tokenView{
		Input: i64(14424), Output: i64(297), CacheRead: i64(0), CacheWrite: i64(0), Reasoning: i64(212),
		Overlaps: true, Derivation: telemetrycontract.InputDerivationReported, Status: telemetrycontract.TokenStatusReported,
	})
}

func TestAntigravityVerifiedVersionsMatchesFixtures(t *testing.T) {
	if len(AntigravityVerifiedVersions) == 0 {
		t.Fatal("AntigravityVerifiedVersions must not be empty")
	}
	fixturePaths := []string{
		antigravityToolTurnFixturePath,
		antigravity161FixturePath,
	}
	for _, v := range AntigravityVerifiedVersions {
		matched := false
		for _, p := range fixturePaths {
			if strings.Contains(p, "antigravity-"+v+"-") {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("AntigravityVerifiedVersions entry %q has no matching fixture in %v", v, fixturePaths)
		}
	}
}

func TestMatchAntigravityVerifiedVersion(t *testing.T) {
	cases := []struct {
		raw     string
		wantVer string
		wantOK  bool
	}{
		{"1.5.31", "1.5.31", true},
		{"v1.5.31\n", "1.5.31", true},
		{"agy 1.5.31", "1.5.31", true},
		{"1.6.1", "1.6.1", true},
		{"v1.6.1\n", "1.6.1", true},
		{"agy 1.6.1", "1.6.1", true},
		{"1.5.32", "1.5.32", false},
		{"1.6.2", "1.6.2", false},
		{"1.5.31-rc.1", "1.5.31-rc.1", false},
		{"1.6.1-rc.1", "1.6.1-rc.1", false},
		{"", "", false},
		{"dev", "", false},
	}
	for _, tc := range cases {
		ver, ok := matchAntigravityVerifiedVersion(tc.raw)
		if ver != tc.wantVer || ok != tc.wantOK {
			t.Errorf("matchAntigravityVerifiedVersion(%q) = (%q, %v), want (%q, %v)", tc.raw, ver, ok, tc.wantVer, tc.wantOK)
		}
	}
}

func TestAntigravityUnverifiedVersionWarning(t *testing.T) {
	swapSlog := func(t *testing.T, h slog.Handler) {
		t.Helper()
		prevSlog := slog.Default()
		prevWriter := stdlog.Writer()
		prevFlags := stdlog.Flags()
		slog.SetDefault(slog.New(h))
		t.Cleanup(func() {
			slog.SetDefault(prevSlog)
			stdlog.SetOutput(prevWriter)
			stdlog.SetFlags(prevFlags)
		})
	}
	makeRecord := func(idx int64) *logspb.LogRecord {
		return antigravityUsageRecord(
			antigravityIntAttr("antigravity.generator.index", idx),
			antigravityIntAttr("gen_ai.usage.input_tokens", 100),
			antigravityIntAttr("gen_ai.usage.output_tokens", 20),
		)
	}
	resAttrs := func(ver string) []*commonpb.KeyValue {
		if ver == "" {
			return nil
		}
		return []*commonpb.KeyValue{antigravityStrAttr("service.version", ver)}
	}

	t.Run("matching version emits no warning", func(t *testing.T) {
		for _, ver := range []string{"1.5.31", "1.6.1"} {
			t.Run(ver, func(t *testing.T) {
				cap := &captureSlogHandler{}
				swapSlog(t, cap)
				d := &UsageDeriver{
					rules: []usageRule{antigravityUsageRule{}},
					seen:  newBoundedLRU(usageDedupeCapacity, usageDedupeTTL),
				}
				if !d.observeRecord(context.Background(), "antigravity.language_server", resAttrs(ver), makeRecord(0)) {
					t.Fatal("observeRecord returned false, want true")
				}
				if got := cap.warnings(); len(got) != 0 {
					t.Fatalf("warnings = %+v, want 0", got)
				}
			})
		}
	})

	t.Run("differing version emits exactly one warning across multiple events", func(t *testing.T) {
		cap := &captureSlogHandler{}
		swapSlog(t, cap)
		d := &UsageDeriver{
			rules: []usageRule{antigravityUsageRule{}},
			seen:  newBoundedLRU(usageDedupeCapacity, usageDedupeTTL),
		}
		if !d.observeRecord(context.Background(), "antigravity.language_server", resAttrs("1.6.0"), makeRecord(0)) {
			t.Fatal("first observeRecord returned false, want true")
		}
		if !d.observeRecord(context.Background(), "antigravity.language_server", resAttrs("1.6.0"), makeRecord(1)) {
			t.Fatal("second observeRecord returned false, want true")
		}
		warns := cap.warnings()
		if len(warns) != 1 {
			t.Fatalf("warnings count = %d, want 1 (%+v)", len(warns), warns)
		}
		w := warns[0]
		if w.attrs["harness"] != "antigravity" || w.attrs["installed_version"] != "1.6.0" || w.attrs["verified_versions"] != strings.Join(AntigravityVerifiedVersions, ",") {
			t.Errorf("warning attrs = %+v", w.attrs)
		}
	})
}
