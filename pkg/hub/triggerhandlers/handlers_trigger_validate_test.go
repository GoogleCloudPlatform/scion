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

package triggerhandlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestDefaultMatchTypeForSourceKind(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		sourceKind string
		want       string
	}{
		{name: "webhook", sourceKind: store.TriggerSourceKindWebhook, want: DefaultWebhookMatchType},
		{name: "webhook_trimmed", sourceKind: "  webhook  ", want: DefaultWebhookMatchType},
		{name: "chat", sourceKind: store.TriggerSourceKindChat, want: DefaultChatMatchType},
		{name: "chat_trimmed", sourceKind: " chat ", want: DefaultChatMatchType},
		{name: "github", sourceKind: store.TriggerSourceKindGitHub, want: ""},
		{name: "agent_lifecycle", sourceKind: store.TriggerSourceKindAgentLifecycle, want: ""},
		{name: "jira", sourceKind: store.TriggerSourceKindJira, want: ""},
		{name: "empty", sourceKind: "", want: ""},
		{name: "unknown", sourceKind: "custom", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, DefaultMatchTypeForSourceKind(tc.sourceKind))
		})
	}
}

func TestValidateTriggerMatch_DefaultTypesBySourceKind(t *testing.T) {
	// Register all authoring-supported source kinds for this test; webhook is
	// built-in, while chat/github/agent_lifecycle/jira are registered in pkg/hub.
	for _, kind := range []string{
		store.TriggerSourceKindChat,
		store.TriggerSourceKindGitHub,
		store.TriggerSourceKindAgentLifecycle,
		store.TriggerSourceKindJira,
	} {
		trigger.RegisterTestSourceKind(t, kind, trigger.SourceKindPolicy{
			MetricsLabel:       kind,
			AuthoringSupported: true,
		})
	}

	re, trRules := newTestTriggerRuleEngine(t)
	svc := New(&fakeDeps{ruleEngine: re, trigRules: trRules})
	projectID := "proj-validate-default-types"

	postValidate := func(body map[string]any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+projectID+"/triggers/validate", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		svc.ValidateTriggerMatch(rec, req, projectID)
		return rec
	}

	chatBodyS1 := `{"inputs":["event.message.body"],"spec":{"version":1,"questions":[{"id":"is_urgent","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"is_urgent"}}}`

	t.Run("chat_empty_types_defaults_and_accepts_chat_s1_rule", func(t *testing.T) {
		rec := postValidate(map[string]any{
			"sourceKind": store.TriggerSourceKindChat,
			"match": map[string]any{
				"rules": []map[string]any{
					{"dialect": "system_one", "expr": chatBodyS1},
				},
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		var resp ValidateTriggerMatchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Valid)
		assert.Equal(t, 1, resp.RuleCount)
	})

	t.Run("webhook_empty_types_defaults_to_webhook_received", func(t *testing.T) {
		rec := postValidate(map[string]any{
			"sourceKind": store.TriggerSourceKindWebhook,
			"match": map[string]any{
				"rules": []map[string]any{
					{"dialect": "cel", "expr": `event.type == "webhook.received"`},
				},
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		var resp ValidateTriggerMatchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Valid)
		assert.Equal(t, 1, resp.RuleCount)
	})

	t.Run("omitted_source_kind_empty_types_defaults_to_webhook_received", func(t *testing.T) {
		rec := postValidate(map[string]any{
			"match": map[string]any{
				"rules": []map[string]any{
					{"dialect": "cel", "expr": `event.type == "webhook.received"`},
				},
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		var resp ValidateTriggerMatchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Valid)
		assert.Equal(t, 1, resp.RuleCount)
	})

	for _, kind := range []string{
		store.TriggerSourceKindGitHub,
		store.TriggerSourceKindAgentLifecycle,
		store.TriggerSourceKindJira,
	} {
		t.Run(kind+"_empty_types_rejected_with_400", func(t *testing.T) {
			rec := postValidate(map[string]any{
				"sourceKind": kind,
				"match": map[string]any{
					"rules": []map[string]any{
						{"dialect": "cel", "expr": "true"},
					},
				},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), "match.types must contain at least 1 entry")
		})
	}
}

func TestWriteAndValidateTriggerMatch_DefaultTypesBySourceKind(t *testing.T) {
	t.Parallel()

	re, trRules := newTestTriggerRuleEngine(t)
	svc := New(&fakeDeps{ruleEngine: re, trigRules: trRules})
	ctx := context.Background()

	t.Run("chat_default_type", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		types, rules, ok := svc.WriteAndValidateTriggerMatch(rec, ctx, "proj-1", nil, TriggerMatchValidationOpts{
			DefaultType: DefaultMatchTypeForSourceKind(store.TriggerSourceKindChat),
			SourceKind:  store.TriggerSourceKindChat,
		})
		require.True(t, ok, "body=%s", rec.Body.String())
		assert.Equal(t, []string{DefaultChatMatchType}, types)
		assert.Empty(t, rules)
	})

	t.Run("webhook_default_type", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		types, rules, ok := svc.WriteAndValidateTriggerMatch(rec, ctx, "proj-1", nil, TriggerMatchValidationOpts{
			DefaultType: DefaultMatchTypeForSourceKind(store.TriggerSourceKindWebhook),
			SourceKind:  store.TriggerSourceKindWebhook,
		})
		require.True(t, ok, "body=%s", rec.Body.String())
		assert.Equal(t, []string{DefaultWebhookMatchType}, types)
		assert.Empty(t, rules)
	})

	t.Run("empty_default_type_rejects_missing_types", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		types, rules, ok := svc.WriteAndValidateTriggerMatch(rec, ctx, "proj-1", nil, TriggerMatchValidationOpts{
			DefaultType: DefaultMatchTypeForSourceKind(store.TriggerSourceKindGitHub),
			SourceKind:  store.TriggerSourceKindGitHub,
		})
		assert.False(t, ok)
		assert.Nil(t, types)
		assert.Nil(t, rules)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "match.types must contain at least 1 entry")
	})
}

func TestValidateTriggerMatch_IncludesSourceAuthoringWarnings(t *testing.T) {
	registerTriggerTestSourceKinds(t)

	re, trRules := newTestTriggerRuleEngine(t)
	var gotKind string
	var gotTypes []string
	deps := &fakeDeps{
		ruleEngine: re,
		trigRules:  trRules,
		authoringWarningsFn: func(sourceKind string, matchTypes []string) []TriggerLintWarning {
			gotKind = sourceKind
			gotTypes = append([]string(nil), matchTypes...)
			return []TriggerLintWarning{{
				Slot:    "match",
				Code:    "optional_event_unsubscribed",
				Message: `GitHub App is not subscribed to optional webhook event "push"`,
			}}
		},
	}
	svc := New(deps)

	body := `{"sourceKind":"github","match":{"types":["github.push"],"rules":[{"dialect":"cel","expr":"event.type == 'github.push'"}]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers/validate", strings.NewReader(body))
	rec := httptest.NewRecorder()
	svc.ValidateTriggerMatch(rec, req, "proj-1")

	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	assert.Equal(t, store.TriggerSourceKindGitHub, gotKind)
	assert.Equal(t, []string{"github.push"}, gotTypes)

	var resp ValidateTriggerMatchResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Valid)
	assert.Equal(t, 1, resp.RuleCount)
	require.Len(t, resp.Warnings, 1)
	assert.Equal(t, "match", resp.Warnings[0].Slot)
	assert.Equal(t, "optional_event_unsubscribed", resp.Warnings[0].Code)
	assert.Contains(t, resp.Warnings[0].Message, `"push"`)
}
