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

//go:build !no_sqlite

package hub

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestTriggerValidate_ChatSystemOneEnv covers B2 validate route acceptance and
// proposal-submission parity for the chat-scoped System One content environment
// ("trigger_chat", ptone/scion#11605):
//   - a valid envelope naming chat fields (event.message.body, etc.) under
//     sourceKind="chat" returns 200 {valid:true, ruleCount:N};
//   - an undeclared field under sourceKind="chat" is rejected with a
//     kind-aware message referencing "trigger_chat";
//   - a chat-only field (event.message.body) under sourceKind="webhook" is
//     rejected with a kind-aware message referencing "trigger";
//   - agent create proposal submission for source.kind="chat" with
//     inputs:["event.message.body"] is accepted by submission validation (no
//     drift between validate, proposal submission, and direct create).
func TestTriggerValidate_ChatSystemOneEnv(t *testing.T) {
	chatBodyS1 := `{"inputs":["event.message.body","event.message.context.conversation.id","event.actor.kind"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Is this a trivia question?"}],"output":{"question":"q1"}}}`
	undeclaredFieldS1 := `{"inputs":["event.not_in_chat_env"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Is this valid?"}],"output":{"question":"q1"}}}`

	t.Run("chat_source_valid_envelope_accepted", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		rec := f.doTrigger(t, f.agentAAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			SourceKind: store.TriggerSourceKindChat,
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"chat.message.text"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: `event.message.kind == "text" && event.actor.kind == "user"`},
					{Dialect: "system_one", Expr: chatBodyS1},
				},
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.Equal(t, map[string]any{"valid": true, "ruleCount": float64(2)}, raw)
	})

	t.Run("chat_source_undeclared_field_rejected_with_kind_aware_message", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		rec := f.doTrigger(t, f.agentAAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			SourceKind: store.TriggerSourceKindChat,
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"chat.message.text"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "system_one", Expr: undeclaredFieldS1},
				},
			},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "event.not_in_chat_env")
		assert.Contains(t, rec.Body.String(), "trigger_chat",
			"rejection under chat source must identify the trigger_chat content environment")
	})

	t.Run("webhook_source_chat_field_rejected_with_kind_aware_message", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		rec := f.doTrigger(t, f.agentAAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			SourceKind: store.TriggerSourceKindWebhook,
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "system_one", Expr: chatBodyS1},
				},
			},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "event.message.body")
		assert.Contains(t, rec.Body.String(), `content environment \"trigger\"`)
	})

	t.Run("chat_source_proposal_submission_accepts_chat_env", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		cur := f.srv.experimentRegistry()
		active := make([]experiments.Experiment, 0, len(cur.All()))
		for _, e := range cur.All() {
			switch e.Name {
			case experiments.Triggers, experiments.ChatTriggers, experiments.RuleProposals, experiments.SystemOne:
				e.Default = true
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, cur.Retired())
		require.NoError(t, err)
		f.srv.setExperimentRegistry(reg)

		rec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
			Name: "chat-s1-proposal",
			Source: TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   "conv-proposal-test",
			},
			Match: &TriggerMatchSpec{
				Types: []string{"chat.message.text"},
				Rules: []TriggerMatchRuleSpec{
					{Dialect: "system_one", Expr: chatBodyS1},
				},
			},
			Action: TriggerActionSpec{
				Type:    store.TriggerActionMessage,
				AgentID: f.agentA.ID,
				Message: "Chat S1 proposal triggered",
			},
		})
		// Submission validation passes (202 Accepted proposal), not 400 invalid_rule.
		require.Equal(t, http.StatusAccepted, rec.Code, "body=%s", rec.Body.String())
	})
}
