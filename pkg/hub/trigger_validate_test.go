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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setTriggerValidateExperiments(t *testing.T, srv *Server, overrides map[string]bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if v, ok := overrides[e.Name]; ok {
			e.Default = v
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

// TestTriggerValidate covers the dry-run match rule validation route
// POST /api/v1/projects/{projectId}/triggers/validate (ptone/scion#11604 B2):
//   - valid CEL + system_one returns 200 {valid:true, ruleCount:N} with zero side effects;
//   - undeclared system_one input matches proposal submission's invalid_rule byte-for-byte;
//   - prose system_one body and malformed JSON never echo submitted bytes;
//   - unknown sourceKind returns 400 validation naming only the kind;
//   - compile bounds under trigger.read (body cap, MaxMatchRuleBytes, CEL syntax/cost, S1 spec bounds);
//   - inherited per-project rate limiter (429 + Retry-After: 1);
//   - authz matrix (member, agent with project:read, agent without project:read, outsider, cross-project agent, unauth);
//   - experiment gating (hub.triggers off => 404);
//   - method check and zero-deps fail-closed.
func TestTriggerValidate(t *testing.T) {
	validS1 := `{"inputs":["event.payload"],"payload_paths":["body"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"q1"}}}`
	badFieldS1 := `{"inputs":["event.message.body"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Is this trivia?"}],"output":{"question":"q1"}}}`

	t.Run("valid_cel_and_system_one_zero_side_effects", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		ctx := context.Background()
		_, auditBefore, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{})
		require.NoError(t, err)

		rec := f.doTrigger(t, f.agentAAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			SourceKind: store.TriggerSourceKindWebhook,
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: `event.type == "webhook.received"`},
					{Dialect: "system_one", Expr: validS1},
				},
			},
		})

		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

		// Exact closed-shape response: {valid: true, ruleCount: 2}, no compiled artefacts.
		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.Equal(t, map[string]any{"valid": true, "ruleCount": float64(2)}, raw)

		// Zero side effects: no triggers, no proposals, no decision cards, no new audit records.
		trList, err := f.store.ListTriggers(ctx, store.TriggerFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 50})
		require.NoError(t, err)
		assert.Empty(t, trList.Items, "validate must not create trigger rows")

		propCount, err := f.store.CountPendingRuleProposalsByProposer(ctx, f.projectID, f.agentA.ID)
		require.NoError(t, err)
		assert.Equal(t, 0, propCount, "validate must not create rule proposal rows")

		decisions, _, err := f.store.ListAgentDecisions(ctx, f.agentA.ID, store.DecisionListStateAll, "", "", 50)
		require.NoError(t, err)
		assert.Empty(t, decisions, "validate must not create decision cards")

		_, auditAfter, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{})
		require.NoError(t, err)
		assert.Equal(t, auditBefore, auditAfter, "validate must not emit mutation audit records")
	})

	t.Run("undeclared_s1_field_matches_submission_response_verbatim", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })
		setTriggerValidateExperiments(t, f.srv, map[string]bool{
			experiments.Triggers:      true,
			experiments.RuleProposals: true,
		})

		// Create a webhook endpoint for the submission comparison path.
		epCreated := f.mustCreateEndpoint(t, f.ownerAuth, "validate-parity-ep")
		require.NotEmpty(t, epCreated.ID)

		matchSpec := &triggerhandlers.TriggerMatchSpec{
			Types: []string{"webhook.received"},
			Rules: []triggerhandlers.TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: badFieldS1},
			},
		}

		// 1. Dry-run validate response
		valRec := f.doTrigger(t, f.agentAAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			SourceKind: store.TriggerSourceKindWebhook,
			Match:      matchSpec,
		})
		require.Equal(t, http.StatusBadRequest, valRec.Code, "body=%s", valRec.Body.String())

		// 2. Proposal submission response for the exact same match spec
		subRec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, triggerhandlers.CreateTriggerRequest{
			Name:   "parity-check-trigger",
			Source: triggerhandlers.TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epCreated.ID},
			Match:  matchSpec,
			Action: triggerhandlers.TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusBadRequest, subRec.Code, "body=%s", subRec.Body.String())

		// Assert exact equality of the structured error JSON between dry-run and submission.
		var valBody, subBody map[string]any
		require.NoError(t, json.Unmarshal(valRec.Body.Bytes(), &valBody))
		require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subBody))
		assert.Equal(t, subBody, valBody, "dry-run invalid_rule response must match submission verbatim")

		// Also assert the specific structured fields (element=2, dialect=system_one, category=input, path).
		errObj, ok := valBody["error"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, ErrCodeInvalidRule, errObj["code"])
		details, ok := errObj["details"].(map[string]any)
		require.True(t, ok)
		elems, ok := details["elements"].([]any)
		require.True(t, ok)
		require.Len(t, elems, 1)
		entry := elems[0].(map[string]any)
		assert.Equal(t, float64(2), entry["element"])
		assert.Equal(t, "system_one", entry["dialect"])
		assert.Equal(t, "input", entry["category"])
		assert.NotEmpty(t, entry["path"])
	})

	t.Run("prose_s1_body_readable_error_and_no_echo", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		canary := "SECRET_PROSE_CANARY_9911"
		rec := f.doTrigger(t, f.agentAAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "system_one", Expr: "Is this asking about " + canary + "?"},
				},
			},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		assert.NotContains(t, rec.Body.String(), canary, "error response must never echo submitted prose bytes")
		assert.Contains(t, rec.Body.String(), "JSON")
		assert.Contains(t, rec.Body.String(), ErrCodeInvalidRule)
	})

	t.Run("malformed_json_no_echo", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		canary := "SECRET_JSON_CANARY_8822"
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers/validate",
			strings.NewReader(`{"match": `+canary+` not valid json`))
		req = req.WithContext(contextWithIdentity(req.Context(), f.memberAuth))
		rec := httptest.NewRecorder()
		f.srv.handleTriggers(rec, req, f.projectID, "validate")

		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		assert.NotContains(t, rec.Body.String(), canary, "malformed JSON error must not echo request bytes")
	})

	t.Run("unknown_source_kind_names_kind_only", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		ruleCanary := "SECRET_RULE_CANARY_7733"
		rec := f.doTrigger(t, f.memberAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			SourceKind: "bogus_kind",
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: `event.type == "` + ruleCanary + `"`},
				},
			},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "bogus_kind")
		assert.NotContains(t, rec.Body.String(), ruleCanary)
	})

	t.Run("compile_bounds_under_trigger_read", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		// 1. Body cap (> MaxTriggerRequestBodyBytes => 413)
		oversized := bytes.Repeat([]byte(" "), triggerhandlers.MaxTriggerRequestBodyBytes+64)
		reqBig := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers/validate", bytes.NewReader(oversized))
		reqBig = reqBig.WithContext(contextWithIdentity(reqBig.Context(), f.memberAuth))
		recBig := httptest.NewRecorder()
		f.srv.handleTriggers(recBig, reqBig, f.projectID, "validate")
		require.Equal(t, http.StatusRequestEntityTooLarge, recBig.Code, "body=%s", recBig.Body.String())

		// 2. MaxMatchRuleBytes => 400 invalid_rule (category=size)
		longExpr := strings.Repeat("a", triggerrule.MaxMatchRuleBytes+1)
		recLen := f.doTrigger(t, f.memberAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: longExpr},
				},
			},
		})
		require.Equal(t, http.StatusBadRequest, recLen.Code, "body=%s", recLen.Body.String())
		assert.Contains(t, recLen.Body.String(), ErrCodeInvalidRule)
		assert.Contains(t, recLen.Body.String(), `"category":"size"`)

		// 3. Invalid CEL syntax / undeclared identifier => 400 invalid_rule
		recCEL := f.doTrigger(t, f.memberAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: `no_such_var == "x"`},
				},
			},
		})
		require.Equal(t, http.StatusBadRequest, recCEL.Code, "body=%s", recCEL.Body.String())
		assert.Contains(t, recCEL.Body.String(), ErrCodeInvalidRule)

		// 4. System One envelope/input bounds (unknown field & empty inputs => 400 invalid_rule)
		recS1 := f.doTrigger(t, f.memberAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "system_one", Expr: `{"inputs":[],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"ok?"}],"output":{"question":"q1"}}}`},
				},
			},
		})
		require.Equal(t, http.StatusBadRequest, recS1.Code, "body=%s", recS1.Body.String())
		assert.Contains(t, recS1.Body.String(), ErrCodeInvalidRule)
	})

	t.Run("rate_limiter_inherited_from_simulate", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(time.Minute)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		payload := triggerhandlers.ValidateTriggerMatchRequest{
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				},
			},
		}

		// Principal 1 (member): first call succeeds.
		rec1 := f.doTrigger(t, f.memberAuth, "validate", http.MethodPost, payload)
		require.Equal(t, http.StatusOK, rec1.Code, "first call should succeed: %s", rec1.Body.String())

		// Principal 2 (owner) in the same project: allowed within the same window.
		recOther := f.doTrigger(t, f.ownerAuth, "validate", http.MethodPost, payload)
		require.Equal(t, http.StatusOK, recOther.Code, "second principal in same project should succeed: %s", recOther.Body.String())

		// Principal 1 (member) immediate repeat: rate-limited (429), no principal ID in text.
		rec2 := f.doTrigger(t, f.memberAuth, "validate", http.MethodPost, payload)
		require.Equal(t, http.StatusTooManyRequests, rec2.Code, "second immediate call for same principal must be rate limited: %s", rec2.Body.String())
		assert.Equal(t, "1", rec2.Header().Get("Retry-After"))
		assert.Contains(t, rec2.Body.String(), "rate_limited")
		assert.Contains(t, rec2.Body.String(), "trigger validate rate limit exceeded (1 request per 250ms per caller, 10 per 250ms per project)")
		assert.NotContains(t, rec2.Body.String(), f.memberAuth.ID(), "429 text must never contain principal ID")

		// Validate and simulate share ONE dry-run slot per (project, principal):
		// owner already consumed their slot on validate above, so simulate returns 429.
		recSim := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, triggerhandlers.SimulateTriggersRequest{
			EventID: "non-existent-event-id",
		})
		require.Equal(t, http.StatusTooManyRequests, recSim.Code, "simulate must share dry-run slot with validate for same principal: %s", recSim.Body.String())
		assert.Equal(t, "1", recSim.Header().Get("Retry-After"))
		assert.Contains(t, recSim.Body.String(), "rate_limited")
		assert.Contains(t, recSim.Body.String(), "trigger simulate rate limit exceeded (1 request per 250ms per caller, 10 per 250ms per project)")
		assert.NotContains(t, recSim.Body.String(), f.ownerAuth.ID())
	})

	t.Run("authz_matrix_and_cross_project", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		payload := triggerhandlers.ValidateTriggerMatchRequest{
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				},
			},
		}

		// Permitted user (member) => 200
		rec := f.doTrigger(t, f.memberAuth, "validate", http.MethodPost, payload)
		assert.Equal(t, http.StatusOK, rec.Code, "member should be allowed: %s", rec.Body.String())

		// Permitted agent in same project (has project:read) => 200
		rec = f.doTrigger(t, f.agentAAuth, "validate", http.MethodPost, payload)
		assert.Equal(t, http.StatusOK, rec.Code, "same-project agent with project:read should be allowed: %s", rec.Body.String())

		// Agent without project:read scope => 403
		rec = f.doTrigger(t, f.agentNoneJWT, "validate", http.MethodPost, payload)
		assert.Equal(t, http.StatusForbidden, rec.Code, "agent without project:read must be denied: %s", rec.Body.String())

		// Unauthenticated => 401
		rec = f.doTrigger(t, nil, "validate", http.MethodPost, payload)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "unauthenticated must be 401: %s", rec.Body.String())

		// Outsider user (not in project) => 403
		outsider := &store.User{ID: api.NewUUID(), Email: "outsider-validate@example.com", Role: "member"}
		require.NoError(t, f.store.CreateUser(context.Background(), outsider))
		outsiderAuth := NewAuthenticatedUser(outsider.ID, outsider.Email, outsider.DisplayName, outsider.Role, AuthTypeDevToken)
		rec = f.doTrigger(t, outsiderAuth, "validate", http.MethodPost, payload)
		assert.Equal(t, http.StatusForbidden, rec.Code, "outsider must be denied: %s", rec.Body.String())

		// Cross-project agent => 403
		otherProjAgent := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: "other-proj-agent"},
			ProjectID: f.otherProjID,
			Scopes:    []AgentTokenScope{ScopeProjectRead},
		}}
		rec = f.doTrigger(t, otherProjAgent, "validate", http.MethodPost, payload)
		assert.Equal(t, http.StatusForbidden, rec.Code, "cross-project agent must be denied: %s", rec.Body.String())
	})

	t.Run("experiment_off_returns_404", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		enableTriggersExperimentForTest(t, f.srv, false)

		rec := f.doTrigger(t, f.ownerAuth, "validate", http.MethodPost, triggerhandlers.ValidateTriggerMatchRequest{
			Match: &triggerhandlers.TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []triggerhandlers.TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				},
			},
		})
		assert.Equal(t, http.StatusNotFound, rec.Code, "hub.triggers off must return 404: %s", rec.Body.String())
	})

	t.Run("method_not_allowed_and_nil_deps", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		rec := f.doTrigger(t, f.ownerAuth, "validate", http.MethodGet, nil)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers/validate", nil)
		triggerhandlers.Service{}.ValidateTriggerMatch(w, r, "proj-1")
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	})
}
