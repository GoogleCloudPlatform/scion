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
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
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

	t.Run("chat_source_omitted_types_defaults_in_validate_create_and_proposal", func(t *testing.T) {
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

		// 1. Dry-run validate with sourceKind=chat and empty types -> 200 OK.
		valRec := f.doTrigger(t, f.agentAAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			SourceKind: store.TriggerSourceKindChat,
			Match: &triggerhandlers.TriggerMatchSpec{
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "system_one", Expr: chatBodyS1},
				},
			},
		})
		require.Equal(t, http.StatusOK, valRec.Code, "validate body=%s", valRec.Body.String())
		var valResp triggerhandlers.ValidateTriggerMatchResponse
		require.NoError(t, json.Unmarshal(valRec.Body.Bytes(), &valResp))
		assert.True(t, valResp.Valid)
		assert.Equal(t, 1, valResp.RuleCount)

		// 2. Direct create with source.kind=chat and empty types -> 201 Created
		//    with match.types defaulted to ["chat.message.text"].
		now := time.Now().UTC()
		conv := &store.Conversation{
			ID:          uuid.NewString(),
			Kind:        "group",
			Surface:     "native",
			ExternalRef: "thread:" + f.projectID + ":" + uuid.NewString(),
			ProjectID:   &f.projectID,
			DriftState:  "active",
		}
		require.NoError(t, f.store.CreateConversation(t.Context(), conv))
		require.NoError(t, f.store.AddParticipant(t.Context(), &store.ConversationParticipant{
			ID:             uuid.NewString(),
			ConversationID: conv.ID,
			PrincipalKind:  "user",
			PrincipalID:    f.owner.ID,
			Role:           "member",
			JoinedAt:       now,
		}))
		require.NoError(t, f.store.CreateChatTriggerBinding(t.Context(), &store.ChatTriggerBinding{
			ID:             uuid.NewString(),
			ProjectID:      f.projectID,
			ConversationID: conv.ID,
			BoundBy:        f.owner.ID,
			CreatedAt:      now,
		}))

		createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name: "chat-default-type-create",
			Source: TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   conv.ID,
			},
			Match: &TriggerMatchSpec{
				Rules: []TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: `event.message.kind == "text"`},
				},
			},
			Action: TriggerActionSpec{
				Type:    store.TriggerActionMessage,
				AgentID: f.targetAgent.ID,
				Message: "Chat default type created",
			},
		})
		require.Equal(t, http.StatusCreated, createRec.Code, "create body=%s", createRec.Body.String())
		var created TriggerResponse
		require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
		assert.Equal(t, []string{triggerhandlers.DefaultChatMatchType}, created.Match.Types)

		// 3. Agent create proposal with source.kind=chat and empty types -> 202 Accepted.
		propRec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
			Name: "chat-default-type-proposal",
			Source: TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   conv.ID,
			},
			Match: &TriggerMatchSpec{
				Rules: []TriggerMatchRuleSpec{
					{Dialect: "system_one", Expr: chatBodyS1},
				},
			},
			Action: TriggerActionSpec{
				Type:    store.TriggerActionMessage,
				AgentID: f.agentA.ID,
				Message: "Chat default type proposal",
			},
		})
		require.Equal(t, http.StatusAccepted, propRec.Code, "proposal body=%s", propRec.Body.String())
	})

	genericPayloadS1 := `{"inputs":["event.payload"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Is this payload relevant?"}],"output":{"question":"q1"}}}`

	seedChatS1Trigger := func(t *testing.T, f *triggersTestFixture, name string) string {
		t.Helper()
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

		id := uuid.NewString()
		tr := &store.Trigger{
			ID:         id,
			ProjectID:  f.projectID,
			Name:       name,
			SourceKind: store.TriggerSourceKindChat,
			SourceID:   "conv-seeded-chat",
			MatchTypes: []string{"chat.message.text"},
			MatchRules: []store.TriggerMatchRule{
				{Dialect: "system_one", Expr: chatBodyS1},
			},
			Actions: []store.TriggerAction{{
				Type:    store.TriggerActionMessage,
				Payload: `{"agentId":"` + f.agentA.ID + `","message":"triggered"}`,
			}},
			Status:    store.TriggerStatusActive,
			CreatedBy: f.agentA.ID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    f.agentA.ID,
				InitiatorCredentialKind: "agent_jwt",
				AuthorizationRevision:   1,
			},
		}
		require.NoError(t, f.store.CreateTrigger(t.Context(), tr))
		return id
	}

	t.Run("patch_proposal_chat_to_chat_keeps_chat_s1_rule_accepted", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })
		trID := seedChatS1Trigger(t, f, "tr-chat-keep")

		// Source stays chat, match omitted.
		rec := f.doTrigger(t, f.agentAAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   "conv-seeded-chat-2",
			},
		})
		require.Equal(t, http.StatusAccepted, rec.Code, "body=%s", rec.Body.String())

		// Source stays chat, only match.types updated while keeping stored chat S1 rule.
		newTypes := []string{"chat.message.text", "chat.message.file"}
		recTypes := f.doTrigger(t, f.agentAAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   "conv-seeded-chat-2",
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &newTypes,
			},
		})
		require.Equal(t, http.StatusAccepted, recTypes.Code, "body=%s", recTypes.Body.String())
	})

	t.Run("patch_proposal_chat_to_webhook_no_match_change_rejected", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })
		trID := seedChatS1Trigger(t, f, "tr-chat-to-wh-nomatch")

		rec := f.doTrigger(t, f.agentAAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindWebhook,
				ID:   "ep-webhook-target",
			},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "event.message.body")
		assert.Contains(t, rec.Body.String(), `content environment \"trigger\"`)
	})

	t.Run("patch_proposal_chat_to_webhook_types_only_change_rejected", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })
		trID := seedChatS1Trigger(t, f, "tr-chat-to-wh-types")

		whTypes := []string{"webhook.received"}
		rec := f.doTrigger(t, f.agentAAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindWebhook,
				ID:   "ep-webhook-target",
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &whTypes,
			},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "event.message.body")
		assert.Contains(t, rec.Body.String(), `content environment \"trigger\"`)
	})

	t.Run("patch_proposal_chat_to_webhook_replacing_rules_with_generic_accepted", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })
		trID := seedChatS1Trigger(t, f, "tr-chat-to-wh-replace")

		whTypes := []string{"webhook.received"}
		genericRules := []triggerhandlers.TriggerMatchRuleSpec{
			{Dialect: "system_one", Expr: genericPayloadS1},
		}
		rec := f.doTrigger(t, f.agentAAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindWebhook,
				ID:   "ep-webhook-target",
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &whTypes,
				Rules: &genericRules,
			},
		})
		require.Equal(t, http.StatusAccepted, rec.Code, "body=%s", rec.Body.String())
	})
}

// TestTriggerDirectPatch_ChatSystemOneSourceKindChange pins direct-PATCH
// (UpdateTriggerCore) re-admission behaviour across source.kind changes for
// stored System One rules (ptone/scion#11605 F2):
//   - chat→webhook with unchanged stored chat S1 rule (both req.Match == nil
//     and types-only req.Match): 400 with kind-aware declared-field error;
//   - chat→chat metadata-only and same-kind PATCH: skips re-admission even
//     when the stored rule's dialect is currently ungranted;
//   - webhook→chat with unchanged generic S1 rule: 200 OK.
func TestTriggerDirectPatch_ChatSystemOneSourceKindChange(t *testing.T) {
	chatBodyS1Bound := `{"inputs":["event.message.body"],"spec":{"version":1,"binding":{"instance":"hub-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Is this a trivia question?"}],"output":{"question":"q1"}}}`
	genericPayloadS1Bound := `{"inputs":["event.payload"],"spec":{"version":1,"binding":{"instance":"hub-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Is this payload relevant?"}],"output":{"question":"q1"}}}`

	setExperiments := func(t *testing.T, f *triggersTestFixture, systemOneEnabled bool) {
		t.Helper()
		cur := f.srv.experimentRegistry()
		active := make([]experiments.Experiment, 0, len(cur.All()))
		for _, e := range cur.All() {
			switch e.Name {
			case experiments.Triggers, experiments.ChatTriggers:
				e.Default = true
			case experiments.SystemOne:
				e.Default = systemOneEnabled
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, cur.Retired())
		require.NoError(t, err)
		f.srv.setExperimentRegistry(reg)
	}

	setupFixture := func(t *testing.T, systemOneEnabled bool) (*triggersTestFixture, string) {
		t.Helper()
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })
		setExperiments(t, f, systemOneEnabled)

		now := time.Now().UTC()
		inst := &store.SystemOneInstance{
			ID:        uuid.NewString(),
			Name:      "hub-judge",
			Adapter:   "typesafe",
			Model:     "jev-v1",
			Endpoint:  "https://judge.example.com",
			Auth:      store.SystemOneInstanceAuth{Kind: "api_key"},
			Enabled:   true,
			Revision:  1,
			CreatedAt: now,
			UpdatedAt: now,
		}
		require.NoError(t, f.store.CreateSystemOneInstance(t.Context(), inst))
		_, _, err := f.store.SetProjectSystemOneInstances(t.Context(), f.projectID, []string{"hub-judge"})
		require.NoError(t, err)

		epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "direct-patch-ep"})
		require.Equal(t, http.StatusCreated, epRec.Code, "body=%s", epRec.Body.String())
		var ep WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))
		return f, ep.ID
	}

	seedTrigger := func(t *testing.T, f *triggersTestFixture, name, sourceKind, sourceID string, matchTypes []string, s1Expr string) string {
		t.Helper()
		id := uuid.NewString()
		tr := &store.Trigger{
			ID:         id,
			ProjectID:  f.projectID,
			Name:       name,
			SourceKind: sourceKind,
			SourceID:   sourceID,
			MatchTypes: matchTypes,
			MatchRules: []store.TriggerMatchRule{
				{Dialect: "system_one", Expr: s1Expr},
			},
			Actions: []store.TriggerAction{{
				Type:    store.TriggerActionMessage,
				Payload: `{"agentId":"` + f.targetAgent.ID + `","message":"triggered"}`,
			}},
			Status:    store.TriggerStatusActive,
			CreatedBy: f.owner.ID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.owner.ID,
				InitiatorCredentialKind: "api",
				AuthorizationRevision:   1,
			},
		}
		require.NoError(t, f.store.CreateTrigger(t.Context(), tr))
		return id
	}

	t.Run("chat_to_webhook_no_match_change_rejected", func(t *testing.T) {
		f, epID := setupFixture(t, true)
		trID := seedTrigger(t, f, "dp-chat-to-wh-nomatch", store.TriggerSourceKindChat, "", []string{"chat.message.text"}, chatBodyS1Bound)

		rec := f.doTrigger(t, f.ownerAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindWebhook,
				ID:   epID,
			},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "event.message.body")
		assert.Contains(t, rec.Body.String(), `content environment \"trigger\"`)
	})

	t.Run("chat_to_webhook_types_only_change_rejected", func(t *testing.T) {
		f, epID := setupFixture(t, true)
		trID := seedTrigger(t, f, "dp-chat-to-wh-types", store.TriggerSourceKindChat, "", []string{"chat.message.text"}, chatBodyS1Bound)

		whTypes := []string{"webhook.received"}
		rec := f.doTrigger(t, f.ownerAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindWebhook,
				ID:   epID,
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &whTypes,
			},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "event.message.body")
		assert.Contains(t, rec.Body.String(), `content environment \"trigger\"`)
	})

	t.Run("chat_to_chat_metadata_only_and_same_kind_skips_readmission", func(t *testing.T) {
		// Disable hub.system_one so re-admitting the stored system_one element
		// would fail with UnsupportedDialectError unless AllowStoredAdmissionSkip is true.
		f, _ := setupFixture(t, false)
		trID := seedTrigger(t, f, "dp-chat-keep-skip", store.TriggerSourceKindChat, "", []string{"chat.message.text"}, chatBodyS1Bound)

		// Metadata-only PATCH succeeds without re-admitting stored rules.
		desc := "updated description"
		recMeta := f.doTrigger(t, f.ownerAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Description: &desc,
		})
		require.Equal(t, http.StatusOK, recMeta.Code, "body=%s", recMeta.Body.String())

		// Same-kind chat→chat PATCH with match.types-only change (req.Match != nil site).
		newTypes := []string{"chat.message.text", "chat.message.file"}
		recTypes := f.doTrigger(t, f.ownerAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   "",
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &newTypes,
			},
		})
		require.Equal(t, http.StatusOK, recTypes.Code, "body=%s", recTypes.Body.String())

		// Same-kind chat→chat PATCH with req.Match == nil (changesFutureDispatch site).
		recSource := f.doTrigger(t, f.ownerAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   "",
			},
		})
		require.Equal(t, http.StatusOK, recSource.Code, "body=%s", recSource.Body.String())
	})

	t.Run("webhook_to_chat_generic_rules_accepted", func(t *testing.T) {
		f, epID := setupFixture(t, true)
		trID := seedTrigger(t, f, "dp-wh-to-chat-generic", store.TriggerSourceKindWebhook, epID, []string{"webhook.received"}, genericPayloadS1Bound)

		chatTypes := []string{"chat.message.text"}
		rec := f.doTrigger(t, f.ownerAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   "",
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &chatTypes,
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		var updated TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
		assert.Equal(t, store.TriggerSourceKindChat, updated.Source.Kind)
	})
}

// TestTriggerDirectPatch_AgentCrossKindSystemOnePrefixEnforced verifies that
// D2 agent system_one prefix enforcement holds on cross-kind direct PATCHes
// (both chat→webhook and webhook→chat) even though AllowStoredAdmissionSkip is
// false when source.kind changes:
//   - agent clearing match.rules ([]) in either direction -> 400 invalid_rule (agent_not_allowed);
//   - agent replacing stored system_one with CEL in either direction -> 400 invalid_rule (agent_not_allowed);
//   - positive control: direct-authoring agent (rule.author_direct + trigger.create + trigger.update)
//     keeping the stored generic-env system_one rule across webhook→chat -> 200 OK.
func TestTriggerDirectPatch_AgentCrossKindSystemOnePrefixEnforced(t *testing.T) {
	chatBodyS1Bound := `{"inputs":["event.message.body"],"spec":{"version":1,"binding":{"instance":"hub-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Is this a trivia question?"}],"output":{"question":"q1"}}}`
	genericPayloadS1Bound := `{"inputs":["event.payload"],"spec":{"version":1,"binding":{"instance":"hub-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Is this payload relevant?"}],"output":{"question":"q1"}}}`

	setupFixture := func(t *testing.T, agentPerms []string) (*triggersTestFixture, string) {
		t.Helper()
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		cur := f.srv.experimentRegistry()
		active := make([]experiments.Experiment, 0, len(cur.All()))
		for _, e := range cur.All() {
			switch e.Name {
			case experiments.Triggers, experiments.ChatTriggers, experiments.SystemOne, experiments.RuleProposals:
				e.Default = true
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, cur.Retired())
		require.NoError(t, err)
		f.srv.setExperimentRegistry(reg)

		roleDef := createTestRoleDefinition(t, f.store, "cross-kind-agent-role-"+uuid.NewString()[:8], store.RoleScopeProject, agentPerms)
		_, err = f.store.CreateRoleBinding(t.Context(), &store.RoleBinding{
			RoleDefinitionID: roleDef.ID,
			PrincipalType:    store.RoleBindingPrincipalAgent,
			PrincipalID:      f.agentA.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projectID,
			CreatedBy:        f.owner.ID,
			CreatedAt:        time.Now().UTC(),
		})
		require.NoError(t, err)

		now := time.Now().UTC()
		inst := &store.SystemOneInstance{
			ID:        uuid.NewString(),
			Name:      "hub-judge",
			Adapter:   "typesafe",
			Model:     "jev-v1",
			Endpoint:  "https://judge.example.com",
			Auth:      store.SystemOneInstanceAuth{Kind: "api_key"},
			Enabled:   true,
			Revision:  1,
			CreatedAt: now,
			UpdatedAt: now,
		}
		require.NoError(t, f.store.CreateSystemOneInstance(t.Context(), inst))
		_, _, err = f.store.SetProjectSystemOneInstances(t.Context(), f.projectID, []string{"hub-judge"})
		require.NoError(t, err)

		epRec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "agent-cross-kind-ep"})
		require.Equal(t, http.StatusCreated, epRec.Code, "body=%s", epRec.Body.String())
		var ep WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))
		return f, ep.ID
	}

	seedAgentOwnedTrigger := func(t *testing.T, f *triggersTestFixture, name, sourceKind, sourceID string, matchTypes []string, s1Expr string) string {
		t.Helper()
		id := uuid.NewString()
		tr := &store.Trigger{
			ID:         id,
			ProjectID:  f.projectID,
			Name:       name,
			SourceKind: sourceKind,
			SourceID:   sourceID,
			MatchTypes: matchTypes,
			MatchRules: []store.TriggerMatchRule{
				{Dialect: "system_one", Expr: s1Expr},
			},
			Actions: []store.TriggerAction{{
				Type:    store.TriggerActionMessage,
				Payload: `{"agentId":"` + f.agentA.ID + `","message":"triggered"}`,
			}},
			Status:    store.TriggerStatusActive,
			CreatedBy: f.agentA.ID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    f.agentA.ID,
				InitiatorCredentialKind: "agent_jwt",
				AuthorizationRevision:   1,
			},
		}
		require.NoError(t, f.store.CreateTrigger(t.Context(), tr))
		return id
	}

	assertAgentNotAllowed := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		eb := decodeTriggerRuleError(t, rec)
		assert.Equal(t, ErrCodeInvalidRule, eb.Code)
		assert.Equal(t, "system_one", eb.Details["dialect"])
		assert.Equal(t, triggerReasonAgentNotAllowed, eb.Details["reason"])
		assert.Equal(t, triggerReasonAgentNotAllowed, eb.Details["category"])
	}

	emptyRules := []triggerhandlers.TriggerMatchRuleSpec{}
	celOnlyRules := []triggerhandlers.TriggerMatchRuleSpec{
		{Dialect: "cel", Expr: "true"},
	}

	updateOnlyPerms := []string{"rule.author_direct", "trigger.update"}
	createAndUpdatePerms := []string{"rule.author_direct", "trigger.create", "trigger.update"}

	t.Run("chat_to_webhook_clear_rules_rejected", func(t *testing.T) {
		f, epID := setupFixture(t, updateOnlyPerms)
		trID := seedAgentOwnedTrigger(t, f, "ag-chat-to-wh-clear", store.TriggerSourceKindChat, "", []string{"chat.message.text"}, chatBodyS1Bound)

		whTypes := []string{"webhook.received"}
		rec := f.doTrigger(t, f.agentAAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindWebhook,
				ID:   epID,
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &whTypes,
				Rules: &emptyRules,
			},
		})
		assertAgentNotAllowed(t, rec)
	})

	t.Run("webhook_to_chat_clear_rules_rejected", func(t *testing.T) {
		f, epID := setupFixture(t, updateOnlyPerms)
		trID := seedAgentOwnedTrigger(t, f, "ag-wh-to-chat-clear", store.TriggerSourceKindWebhook, epID, []string{"webhook.received"}, genericPayloadS1Bound)

		chatTypes := []string{"chat.message.text"}
		rec := f.doTrigger(t, f.agentAAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   "",
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &chatTypes,
				Rules: &emptyRules,
			},
		})
		assertAgentNotAllowed(t, rec)
	})

	t.Run("chat_to_webhook_replace_with_cel_rejected", func(t *testing.T) {
		f, epID := setupFixture(t, updateOnlyPerms)
		trID := seedAgentOwnedTrigger(t, f, "ag-chat-to-wh-cel", store.TriggerSourceKindChat, "", []string{"chat.message.text"}, chatBodyS1Bound)

		whTypes := []string{"webhook.received"}
		rec := f.doTrigger(t, f.agentAAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindWebhook,
				ID:   epID,
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &whTypes,
				Rules: &celOnlyRules,
			},
		})
		assertAgentNotAllowed(t, rec)
	})

	t.Run("webhook_to_chat_replace_with_cel_rejected", func(t *testing.T) {
		f, epID := setupFixture(t, updateOnlyPerms)
		trID := seedAgentOwnedTrigger(t, f, "ag-wh-to-chat-cel", store.TriggerSourceKindWebhook, epID, []string{"webhook.received"}, genericPayloadS1Bound)

		chatTypes := []string{"chat.message.text"}
		rec := f.doTrigger(t, f.agentAAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   "",
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &chatTypes,
				Rules: &celOnlyRules,
			},
		})
		assertAgentNotAllowed(t, rec)
	})

	t.Run("webhook_to_chat_keep_stored_s1_prefix_accepted", func(t *testing.T) {
		f, epID := setupFixture(t, createAndUpdatePerms)

		trID := seedAgentOwnedTrigger(t, f, "ag-wh-to-chat-keep", store.TriggerSourceKindWebhook, epID, []string{"webhook.received"}, genericPayloadS1Bound)

		chatTypes := []string{"chat.message.text"}
		keptRules := []triggerhandlers.TriggerMatchRuleSpec{
			{Dialect: "system_one", Expr: genericPayloadS1Bound},
		}
		rec := f.doTrigger(t, f.agentAAuth, trID, http.MethodPatch, triggerhandlers.UpdateTriggerRequest{
			Source: &triggerhandlers.TriggerSourceSpec{
				Kind: store.TriggerSourceKindChat,
				ID:   "",
			},
			Match: &triggerhandlers.TriggerMatchPatchSpec{
				Types: &chatTypes,
				Rules: &keptRules,
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		var updated TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
		assert.Equal(t, store.TriggerSourceKindChat, updated.Source.Kind)
		require.Len(t, updated.Match.Rules, 1)
		assert.Equal(t, "system_one", updated.Match.Rules[0].Dialect)
	})
}
