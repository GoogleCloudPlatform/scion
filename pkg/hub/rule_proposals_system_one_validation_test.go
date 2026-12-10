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
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type invalidRuleErrorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details struct {
			Field    string `json:"field"`
			Elements []struct {
				Element  int    `json:"element"`
				Dialect  string `json:"dialect"`
				Category string `json:"category"`
				Message  string `json:"message"`
				Path     string `json:"path"`
				Line     int    `json:"line"`
				Column   int    `json:"column"`
			} `json:"elements"`
		} `json:"details"`
	} `json:"error"`
}

func enableRuleProposalExperiments(t *testing.T, srv *Server, names ...string) {
	t.Helper()
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	var active []experiments.Experiment
	found := make(map[string]bool, len(names))
	for _, e := range srv.experimentRegistry().All() {
		if want[e.Name] {
			e.Default = true
			found[e.Name] = true
		}
		active = append(active, e)
	}
	for _, n := range names {
		require.True(t, found[n], "experiment %q must be registered", n)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

func assertNoProposalOrDecisionCard(t *testing.T, f *ruleProposalTestFixture, agentID string) {
	t.Helper()
	ctx := context.Background()
	cnt, err := f.store.CountPendingRuleProposalsByProposer(ctx, f.projectID, agentID)
	require.NoError(t, err)
	assert.Equal(t, 0, cnt, "rejected submission must not create a proposal row")

	decisions, _, err := f.store.ListAgentDecisions(ctx, agentID, store.DecisionListStateAll, "", "", 50)
	require.NoError(t, err)
	assert.Empty(t, decisions, "rejected submission must not create a decision card")
}

// TestRuleProposals_SystemOneSubmissionValidation verifies submission-time
// declared-field validation against the static "trigger" System One content
// environment, the friendly non-JSON envelope error without echoing the body,
// update-proposal parity, and approval-time defence in depth (ptone/scion#11604).
func TestRuleProposals_SystemOneSubmissionValidation(t *testing.T) {
	t.Run("create_proposal_rejects_undeclared_field_and_creates_nothing", func(t *testing.T) {
		f := setupRuleProposalTestFixture(t)
		enableRuleProposalsExperimentByName(t, f.srv, true)
		epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "s1-bad-field-ep")

		badBody := `{"inputs":["event.message.body"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Is this trivia?"}],"output":{"question":"q1"}}}`
		rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   "bad-s1-input",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match: &TriggerMatchSpec{
					Types: []string{"webhook.received"},
					Rules: []TriggerMatchRuleSpec{
						{Dialect: "cel", Expr: `event.type == "webhook.received"`},
						{Dialect: "system_one", Expr: badBody},
					},
				},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
			})

		require.Equal(t, http.StatusBadRequest, rec.Code, "undeclared system_one input must fail at submission: %s", rec.Body.String())
		var env invalidRuleErrorEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.Equal(t, ErrCodeInvalidRule, env.Error.Code)
		require.Len(t, env.Error.Details.Elements, 1)
		entry := env.Error.Details.Elements[0]
		assert.Equal(t, 2, entry.Element)
		assert.Equal(t, "system_one", entry.Dialect)
		assert.Equal(t, "input", entry.Category)
		assert.Equal(t, "inputs[0]", entry.Path)
		assert.Contains(t, entry.Message, `field "event.message.body" is not declared in content environment "trigger"`)

		assertNoProposalOrDecisionCard(t, f, f.agentA.ID)
	})

	t.Run("create_proposal_rejects_probe_only_field_text", func(t *testing.T) {
		f := setupRuleProposalTestFixture(t)
		enableRuleProposalsExperimentByName(t, f.srv, true)
		epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "s1-probe-field-ep")

		// "text" is declared in ProbeEnvironment() but NOT in trigger.SystemOneContentEnv().
		probeFieldBody := `{"inputs":["text"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"q1"}}}`
		rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   "probe-field-s1",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match: &TriggerMatchSpec{
					Types: []string{"webhook.received"},
					Rules: []TriggerMatchRuleSpec{
						{Dialect: "system_one", Expr: probeFieldBody},
					},
				},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
			})

		require.Equal(t, http.StatusBadRequest, rec.Code, "probe-only field must fail against trigger env: %s", rec.Body.String())
		var env invalidRuleErrorEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.Equal(t, ErrCodeInvalidRule, env.Error.Code)
		require.Len(t, env.Error.Details.Elements, 1)
		assert.Equal(t, "input", env.Error.Details.Elements[0].Category)
		assert.Contains(t, env.Error.Details.Elements[0].Message, `field "text" is not declared in content environment "trigger"`)

		assertNoProposalOrDecisionCard(t, f, f.agentA.ID)
	})

	t.Run("create_proposal_accepts_valid_event_payload_with_payload_paths", func(t *testing.T) {
		f := setupRuleProposalTestFixture(t)
		// Intentionally leave hub.system_one OFF to prove submission does not
		// perform DialectFor/D1/D2/provider I/O checks (design §3.6.2(2)).
		enableRuleProposalsExperimentByName(t, f.srv, true)
		epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "s1-valid-ep")

		validBody := `{"inputs":["event.payload"],"payload_paths":["body"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Is this trivia?"}],"output":{"question":"q1"}}}`
		rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   "valid-s1-payload",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match: &TriggerMatchSpec{
					Types: []string{"webhook.received"},
					Rules: []TriggerMatchRuleSpec{
						{Dialect: "cel", Expr: `event.type == "webhook.received"`},
						{Dialect: "system_one", Expr: validBody},
					},
				},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
			})

		require.Equal(t, http.StatusAccepted, rec.Code, "valid event.payload + payload_paths must be accepted as pending proposal: %s", rec.Body.String())
		var resp oracleProposalSubmitResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Proposed)
		assert.Equal(t, store.RuleProposalStatusPending, resp.Proposal.Status)
		assert.NotEmpty(t, resp.DecisionRef)
	})

	t.Run("create_proposal_prose_body_returns_friendly_error_without_echo", func(t *testing.T) {
		f := setupRuleProposalTestFixture(t)
		enableRuleProposalsExperimentByName(t, f.srv, true)
		epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "s1-prose-ep")

		sentinel := "secret-prose-sentinel-do-not-echo"
		rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   "prose-s1",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match: &TriggerMatchSpec{
					Types: []string{"webhook.received"},
					Rules: []TriggerMatchRuleSpec{
						{Dialect: "system_one", Expr: "Is this message asking a trivia question? " + sentinel},
					},
				},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
			})

		require.Equal(t, http.StatusBadRequest, rec.Code, "prose system_one body must fail with 400: %s", rec.Body.String())
		rawResp := rec.Body.String()
		assert.NotContains(t, rawResp, sentinel, "non-JSON error must never echo submitted body")
		assert.NotContains(t, rawResp, "invalid character", "raw json decoder error must be replaced with friendly envelope message")

		var env invalidRuleErrorEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.Equal(t, ErrCodeInvalidRule, env.Error.Code)
		require.Len(t, env.Error.Details.Elements, 1)
		entry := env.Error.Details.Elements[0]
		assert.Equal(t, 1, entry.Element)
		assert.Equal(t, "system_one", entry.Dialect)
		assert.Equal(t, "syntax", entry.Category)
		assert.Equal(t, `system_one rule must be a JSON envelope: {"inputs":[...],"spec":{...}}`, entry.Message)

		assertNoProposalOrDecisionCard(t, f, f.agentA.ID)
	})

	t.Run("direct_create_and_self_targeted_prose_body_return_friendly_error_without_echo", func(t *testing.T) {
		f := setupRuleProposalTestFixture(t)
		enableRuleProposalExperiments(t, f.srv, oracleRuleProposalsExperimentName, experiments.SystemOne)
		epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "s1-direct-prose-ep")

		sentinel := "direct-prose-secret-sentinel"
		// 1. Human owner direct-create path (reaches compileTriggerMatchRule -> systemonespec.Compile).
		ownerRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   "direct-prose-owner",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match: &TriggerMatchSpec{
					Types: []string{"webhook.received"},
					Rules: []TriggerMatchRuleSpec{
						{Dialect: "system_one", Expr: "Is this urgent? " + sentinel},
					},
				},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "hi"},
			})
		require.Equal(t, http.StatusBadRequest, ownerRec.Code, ownerRec.Body.String())
		assert.NotContains(t, ownerRec.Body.String(), sentinel)
		assert.NotContains(t, ownerRec.Body.String(), "invalid character")
		var ownerEnv invalidRuleErrorEnvelope
		require.NoError(t, json.Unmarshal(ownerRec.Body.Bytes(), &ownerEnv))
		assert.Equal(t, ErrCodeInvalidRule, ownerEnv.Error.Code)
		require.Len(t, ownerEnv.Error.Details.Elements, 1)
		assert.Equal(t, "system_one", ownerEnv.Error.Details.Elements[0].Dialect)
		assert.Equal(t, "syntax", ownerEnv.Error.Details.Elements[0].Category)
		assert.Equal(t, `system_one rule must be a JSON envelope: {"inputs":[...],"spec":{...}}`, ownerEnv.Error.Details.Elements[0].Message)

		// 2. Agent self-targeted create with prose system_one -> 400 with friendly text, no proposal, no card.
		agentRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   "self-prose-agent",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match: &TriggerMatchSpec{
					Types: []string{"webhook.received"},
					Rules: []TriggerMatchRuleSpec{
						{Dialect: "system_one", Expr: "Is this urgent? " + sentinel},
					},
				},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "hi self"},
			})
		require.Equal(t, http.StatusBadRequest, agentRec.Code, agentRec.Body.String())
		assert.NotContains(t, agentRec.Body.String(), sentinel)
		assert.NotContains(t, agentRec.Body.String(), "invalid character")
		var agentEnv invalidRuleErrorEnvelope
		require.NoError(t, json.Unmarshal(agentRec.Body.Bytes(), &agentEnv))
		assert.Equal(t, ErrCodeInvalidRule, agentEnv.Error.Code)
		require.Len(t, agentEnv.Error.Details.Elements, 1)
		assert.Equal(t, "syntax", agentEnv.Error.Details.Elements[0].Category)
		assert.Equal(t, `system_one rule must be a JSON envelope: {"inputs":[...],"spec":{...}}`, agentEnv.Error.Details.Elements[0].Message)
		assertNoProposalOrDecisionCard(t, f, f.agentA.ID)
	})

	t.Run("create_proposal_json_object_with_unknown_field_keeps_specific_error", func(t *testing.T) {
		f := setupRuleProposalTestFixture(t)
		enableRuleProposalsExperimentByName(t, f.srv, true)
		epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "s1-unknown-field-ep")

		rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   "unknown-field-s1",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match: &TriggerMatchSpec{
					Types: []string{"webhook.received"},
					Rules: []TriggerMatchRuleSpec{
						{Dialect: "system_one", Expr: `{"inputs":["event.payload"],"bogus_key":true}`},
					},
				},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
			})

		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		var env invalidRuleErrorEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.Equal(t, ErrCodeInvalidRule, env.Error.Code)
		require.Len(t, env.Error.Details.Elements, 1)
		assert.Equal(t, "syntax", env.Error.Details.Elements[0].Category)
		assert.Contains(t, env.Error.Details.Elements[0].Message, "bogus_key")
		assert.NotContains(t, env.Error.Details.Elements[0].Message, "system_one rule must be a JSON envelope")

		assertNoProposalOrDecisionCard(t, f, f.agentA.ID)
	})

	t.Run("update_proposal_enforces_declared_field_and_friendly_prose_error", func(t *testing.T) {
		f := setupRuleProposalTestFixture(t)
		enableRuleProposalsExperimentByName(t, f.srv, true)
		epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "s1-patch-ep")

		// Create an existing self-targeted trigger held by agentA (direct 201)
		// so agentA's PATCH adding a system_one rule goes through the update-proposal path.
		createRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   "patch-target-trigger",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "hi self"},
			})
		require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
		var created struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
		require.NotEmpty(t, created.ID)

		// 1. Update with undeclared field -> 400 invalid_rule, no proposal, no decision card.
		badBody := `{"inputs":["event.message.body"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Is this trivia?"}],"output":{"question":"q1"}}}`
		badRules := []TriggerMatchRuleSpec{{Dialect: "system_one", Expr: badBody}}
		patchRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
			"/api/v1/projects/"+f.projectID+"/triggers/"+created.ID,
			UpdateTriggerRequest{
				Match: &TriggerMatchPatchSpec{Rules: &badRules},
			})
		require.Equal(t, http.StatusBadRequest, patchRec.Code, "update proposal with bad system_one field must fail: %s", patchRec.Body.String())
		var env invalidRuleErrorEnvelope
		require.NoError(t, json.Unmarshal(patchRec.Body.Bytes(), &env))
		assert.Equal(t, ErrCodeInvalidRule, env.Error.Code)
		require.Len(t, env.Error.Details.Elements, 1)
		assert.Equal(t, 1, env.Error.Details.Elements[0].Element)
		assert.Equal(t, "system_one", env.Error.Details.Elements[0].Dialect)
		assert.Equal(t, "input", env.Error.Details.Elements[0].Category)
		assert.Equal(t, "inputs[0]", env.Error.Details.Elements[0].Path)
		assert.Contains(t, env.Error.Details.Elements[0].Message, `field "event.message.body" is not declared in content environment "trigger"`)
		assertNoProposalOrDecisionCard(t, f, f.agentA.ID)

		// 2. Update with prose body -> 400 invalid_rule with friendly message, no echo.
		proseRules := []TriggerMatchRuleSpec{{Dialect: "system_one", Expr: "Is this urgent? patch-prose-sentinel"}}
		proseRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
			"/api/v1/projects/"+f.projectID+"/triggers/"+created.ID,
			UpdateTriggerRequest{
				Match: &TriggerMatchPatchSpec{Rules: &proseRules},
			})
		require.Equal(t, http.StatusBadRequest, proseRec.Code, proseRec.Body.String())
		assert.NotContains(t, proseRec.Body.String(), "patch-prose-sentinel")
		assert.NotContains(t, proseRec.Body.String(), "invalid character")
		var proseEnv invalidRuleErrorEnvelope
		require.NoError(t, json.Unmarshal(proseRec.Body.Bytes(), &proseEnv))
		assert.Equal(t, ErrCodeInvalidRule, proseEnv.Error.Code)
		require.Len(t, proseEnv.Error.Details.Elements, 1)
		assert.Equal(t, "syntax", proseEnv.Error.Details.Elements[0].Category)
		assert.Equal(t, `system_one rule must be a JSON envelope: {"inputs":[...],"spec":{...}}`, proseEnv.Error.Details.Elements[0].Message)
		assertNoProposalOrDecisionCard(t, f, f.agentA.ID)
	})

	t.Run("approval_still_rejects_preexisting_bad_field_defence_in_depth", func(t *testing.T) {
		f := setupRuleProposalTestFixture(t)
		enableRuleProposalExperiments(t, f.srv, oracleRuleProposalsExperimentName, experiments.SystemOne)
		epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "s1-seeded-ep")

		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		badExpr := `{"inputs":["event.message.body"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Is this trivia?"}],"output":{"question":"q1"}}}`
		contentObj := CreateTriggerRequest{
			Name:   "seeded-bad-s1",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match: &TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []TriggerMatchRuleSpec{
					{Dialect: "system_one", Expr: badExpr},
				},
			},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
		}
		rawContent, err := json.Marshal(contentObj)
		require.NoError(t, err)

		seeded := &store.RuleProposal{
			ID:                    tid("s1-seeded-bad"),
			ProjectID:             f.projectID,
			Consumer:              store.RuleProposalConsumerTrigger,
			Verb:                  store.RuleProposalVerbCreate,
			Content:               string(rawContent),
			ContentDigest:         store.ComputeRuleProposalDigest(rawContent),
			ProposerPrincipalKind: store.DelegationPrincipalAgent,
			ProposerPrincipalID:   f.agentA.ID,
			Status:                store.RuleProposalStatusPending,
			CreatedAt:             now,
			ExpiresAt:             now.Add(24 * time.Hour),
		}
		require.NoError(t, f.store.CreateRuleProposal(ctx, seeded))

		apRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/rule-proposals/"+seeded.ID+"/approve",
			map[string]any{"contentDigest": seeded.ContentDigest})
		require.Equal(t, http.StatusBadRequest, apRec.Code, "approval must still reject pre-existing bad system_one field: %s", apRec.Body.String())

		var env invalidRuleErrorEnvelope
		require.NoError(t, json.Unmarshal(apRec.Body.Bytes(), &env))
		assert.Equal(t, ErrCodeInvalidRule, env.Error.Code)
		require.Len(t, env.Error.Details.Elements, 1)
		assert.Equal(t, 1, env.Error.Details.Elements[0].Element)
		assert.Equal(t, "system_one", env.Error.Details.Elements[0].Dialect)
		assert.Equal(t, "input", env.Error.Details.Elements[0].Category)
		assert.Contains(t, env.Error.Details.Elements[0].Message, `field "event.message.body" is not declared in content environment "trigger"`)

		_, gerr := f.store.GetTriggerByName(ctx, f.projectID, "seeded-bad-s1")
		assert.ErrorIs(t, gerr, store.ErrNotFound, "rejected approval must not create trigger")
	})
}
