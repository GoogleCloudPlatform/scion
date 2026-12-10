/*
Copyright 2026 The Scion Authors.
*/

package handlers

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/dialects"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassifyHarnessError(t *testing.T) {
	tests := []struct {
		name   string
		status int
		text   string
		want   state.Activity
	}{
		{"http 429 status", 429, "generic error", state.ActivityQuotaExhausted},
		{"antigravity RESOURCE_EXHAUSTED", 0, "RESOURCE_EXHAUSTED (code 429): TPM quota exhausted", state.ActivityQuotaExhausted},
		{"claude rate_limit category", 0, "rate_limit: API Error: 429 Too Many Requests", state.ActivityQuotaExhausted},
		{"grok 429", 0, "API error (status 429 Too Many Requests): rate_limit_exceeded", state.ActivityQuotaExhausted},
		{"opencode 429", 0, "APIError (status 429)", state.ActivityQuotaExhausted},
		{"opencode v2 429", 0, "provider.rate-limit (status 429)", state.ActivityQuotaExhausted},
		{"pi 429", 0, "429 rate limited: retry later", state.ActivityQuotaExhausted},
		{"openai quota message", 0, "You exceeded your current quota, please check your plan", state.ActivityQuotaExhausted},
		{"vertex gemini 429", 0, "Error 429, Message: Quota exceeded for quota metric, Status: RESOURCE_EXHAUSTED", state.ActivityQuotaExhausted},
		{"http 400 is harness_error", 400, "API Error: 400 bad request", state.ActivityHarnessError},
		{"http 401 is harness_error", 401, "authentication_failed: API Error: 401", state.ActivityHarnessError},
		{"unrelated 429 line number is harness_error", 0, "syntax error at line 429 in config.yaml", state.ActivityHarnessError},
		{"empty is harness_error", 0, "", state.ActivityHarnessError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ClassifyHarnessError(tt.status, tt.text))
		})
	}
}

func TestExtractRetryAfter(t *testing.T) {
	tests := []struct {
		name   string
		text   string
		want   time.Duration
		wantOK bool
	}{
		{"retry-after bare seconds", "HTTP 429 Too Many Requests; Retry-After: 60", 60 * time.Second, true},
		{"retry_after with unit", "rate_limit_exceeded (retry_after=45s)", 45 * time.Second, true},
		{"retry in minutes", "TPM quota exhausted. Please retry in 5 minutes.", 5 * time.Minute, true},
		{"try again in seconds", "Too many requests, try again in 30 seconds", 30 * time.Second, true},
		{"resets in ms", "Rate limit exceeded, resets in 1500ms", 1500 * time.Millisecond, true},
		{"json retryDelay", `{"error":{"details":[{"retryDelay":"90s"}]}}`, 90 * time.Second, true},
		{"json retry_after numeric", `{"retry_after": 120}`, 120 * time.Second, true},
		{"absent", "RESOURCE_EXHAUSTED (code 429): TPM quota exhausted", 0, false},
		{"zero ignored", "Retry-After: 0", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ExtractRetryAfter(tt.text)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseRetryAfterValue(t *testing.T) {
	now := time.Date(2026, 12, 3, 22, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		raw    string
		want   time.Duration
		wantOK bool
	}{
		{"delta seconds", "120", 2 * time.Minute, true},
		{"delta seconds at max bound", "86400", 24 * time.Hour, true},
		{"go duration", "1m30s", 90 * time.Second, true},
		{"go duration ms", "1500ms", 1500 * time.Millisecond, true},
		{"number and unit seconds", "45 seconds", 45 * time.Second, true},
		{"number and unit minutes", "5 minutes", 5 * time.Minute, true},
		{"http date", "Thu, 03 Dec 2026 22:05:00 GMT", 5 * time.Minute, true},
		{"rfc3339", "2026-12-03T22:03:30Z", 3*time.Minute + 30*time.Second, true},
		{"past http date", "Thu, 03 Dec 2026 21:55:00 GMT", 0, false},
		{"empty", "", 0, false},
		{"zero", "0", 0, false},
		{"negative", "-5", 0, false},
		{"above max bound", "86401", 0, false},
		{"NaN", "NaN", 0, false},
		{"+Inf", "+Inf", 0, false},
		{"-Inf", "-Inf", 0, false},
		{"huge float", "1e100", 0, false},
		{"trailing words rejected", "5 minutes ago", 0, false},
		{"leading garbage rejected", "garbage 30 seconds", 0, false},
		{"embedded phrase rejected", "garbage wait 30 seconds", 0, false},
		{"huge number with unit rejected", "999999999999999999999999 seconds", 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, ok := ParseRetryAfterValue(tt.raw, now)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, d)
		})
	}
}

func TestFormatQuotaExhaustedReason(t *testing.T) {
	// With retry-after parsed from text.
	got := FormatQuotaExhaustedReason("model API", "RESOURCE_EXHAUSTED (code 429): TPM quota exhausted. Retry after 90s.", 0)
	assert.Equal(t, "model API: RESOURCE_EXHAUSTED (code 429): TPM quota exhausted. Retry after 90s. (retry after 1m30s)", got)

	// Without retry-after: no suffix added.
	got = FormatQuotaExhaustedReason("model API", "RESOURCE_EXHAUSTED (code 429): TPM quota exhausted", 0)
	assert.Equal(t, "model API: RESOURCE_EXHAUSTED (code 429): TPM quota exhausted", got)

	// Long text truncated while preserving retry-after hint and rune cap.
	longText := "RESOURCE_EXHAUSTED: " + strings.Repeat("x", 500)
	got = FormatQuotaExhaustedReason("model API", longText, 5*time.Minute)
	assert.LessOrEqual(t, utf8.RuneCountInString(got), harnessErrorReasonMaxRunes)
	assert.True(t, strings.HasSuffix(got, " (retry after 5m)"), "got=%q", got)
}

func TestQuotaExhausted_HookPathAndClearing(t *testing.T) {
	// Antigravity Stop with 429 RESOURCE_EXHAUSTED sets quota_exhausted locally
	// and on the Hub; the next PreInvocation clears it and drops the stale reason.
	steps := replayErrorFixture(t, mappingDialect(t, "antigravity"), []map[string]interface{}{
		{"hook_event_name": "PreInvocation", "conversationId": "conv-1"},
		{
			"hook_event_name": "Stop",
			"conversationId":  "conv-1",
			"error":           "RESOURCE_EXHAUSTED (code 429): TPM quota exhausted; retry in 5 minutes",
		},
		{"hook_event_name": "PreInvocation", "conversationId": "conv-1"},
	})
	require.Len(t, steps, 3)

	wantMsg := "model API: RESOURCE_EXHAUSTED (code 429): TPM quota exhausted; retry in 5 minutes (retry after 5m)"
	assert.Equal(t, "quota_exhausted", steps[1].activity)
	assert.Equal(t, wantMsg, steps[1].message)
	require.Len(t, steps[1].reports, 1)
	assert.Equal(t, hubReport{
		Activity: "quota_exhausted",
		Status:   "quota_exhausted",
		Message:  wantMsg,
	}, steps[1].reports[0])

	// Cleared by next model-start (PreInvocation).
	assertClearedStep(t, steps[2], "thinking")
}

func TestQuotaExhausted_ClaudeStopFailure(t *testing.T) {
	steps := replayErrorFixture(t, dialects.NewClaudeDialect(), []map[string]interface{}{
		{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "hi"},
		{
			"hook_event_name":        "StopFailure",
			"session_id":             "s1",
			"error":                  "rate_limit",
			"last_assistant_message": "API Error: 429 Too Many Requests (Retry-After: 60)",
		},
	})
	require.Len(t, steps, 2)
	assert.Equal(t, "quota_exhausted", steps[1].activity)
	assert.Contains(t, steps[1].message, "(retry after 1m)")
	require.Len(t, steps[1].reports, 1)
	assert.Equal(t, "quota_exhausted", steps[1].reports[0].Activity)
}

func TestLoggingHandler_QuotaExhaustedActivity(t *testing.T) {
	h := &LoggingHandler{}
	ev := &hooks.Event{
		Name: hooks.EventAgentEnd,
		Data: hooks.EventData{Error: "RESOURCE_EXHAUSTED (code 429): TPM quota exhausted"},
	}
	assert.Equal(t, string(state.ActivityQuotaExhausted), h.eventToTag(ev))
}
