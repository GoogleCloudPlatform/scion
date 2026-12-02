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
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func enableExperimentForRuleProposalTest(t *testing.T, srv *Server, name string, enabled bool) {
	t.Helper()
	var active []experiments.Experiment
	found := false
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == name {
			e.Default = enabled
			found = true
		}
		active = append(active, e)
	}
	require.True(t, found, "experiment %q not registered", name)
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

// TestRuleProposals_ExperimentOffMatchesToday proves that with
// hub.rule_proposals OFF (the default), agent trigger authoring behaves
// identically to before and all /rule-proposals endpoints return 404.
func TestRuleProposals_ExperimentOffMatchesToday(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	assert.False(t, f.srv.experimentEnabled(experiments.RuleProposals), "hub.rule_proposals must default OFF")

	// All /rule-proposals routes return 404 when experiment is off.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/projects/" + f.projectID + "/rule-proposals"},
		{http.MethodGet, "/api/v1/projects/" + f.projectID + "/rule-proposals/some-id"},
		{http.MethodPost, "/api/v1/projects/" + f.projectID + "/rule-proposals/some-id/approve"},
		{http.MethodPost, "/api/v1/projects/" + f.projectID + "/rule-proposals/some-id/reject"},
		{http.MethodPost, "/api/v1/projects/" + f.projectID + "/rule-proposals/some-id/withdraw"},
	} {
		rec := oracleProposalRequest(t, f.srv, f.ownerAuth, tc.method, tc.path, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s must 404 when experiment is off", tc.method, tc.path)
	}

	// Agent A creating a trigger targeting Agent B still goes through the direct
	// path (not 202 proposal) when hub.rule_proposals is off.
	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "exp-off-ep")
	rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "exp-off-direct",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "hi"},
		})
	assert.Equal(t, http.StatusCreated, rec.Code, "direct create must remain 201 when experiment is off: %s", rec.Body.String())

	// Agent PATCH is still refused with 403 when experiment is off.
	tr, err := f.store.GetTriggerByName(context.Background(), f.projectID, "exp-off-direct")
	require.NoError(t, err)
	newDesc := "blocked patch"
	patchRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
		UpdateTriggerRequest{Description: &newDesc})
	assert.Equal(t, http.StatusForbidden, patchRec.Code, "agent PATCH must remain 403 when experiment is off")
}

// TestRuleProposals_ReadAndLifecycle tests read authz, readonly agent proposal
// submission (Q5), pending cap via opsettings, reject, withdraw, proposer
// deleted rendering, and governsProposer heuristic.
func TestRuleProposals_ReadAndLifecycle(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	// Configure opsettings pending cap = 2.
	_, err := f.store.UpsertHubSetting(ctx, opsettings.RuleProposalsSectionName,
		json.RawMessage(`{"max_pending_per_agent":2,"expiry_ttl":"24h"}`), f.owner.ID, 0, "")
	require.NoError(t, err)

	epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "lifecycle-ep")

	// 1. Readonly / none-role agent (lacking baseline authoring floor) CAN
	// submit a proposal (Q5: no baseline floor for submitting proposals).
	roRec := oracleProposalRequest(t, f.srv, f.agentNoneJWT, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "ro-agent-proposal",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "from ro"},
		})
	require.Equal(t, http.StatusAccepted, roRec.Code, "readonly agent must be allowed to propose: %s", roRec.Body.String())

	// 2. Agent A submits 2 proposals (hits cap = 2), 3rd is rejected with 409.
	var prop1ID, prop2ID string
	for i := 1; i <= 2; i++ {
		rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   fmt.Sprintf("cap-prop-%d", i),
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
			})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		var resp oracleProposalSubmitResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		if i == 1 {
			prop1ID = resp.Proposal.ID
		} else {
			prop2ID = resp.Proposal.ID
		}
	}
	capRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "cap-prop-3",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
		})
	assert.Equal(t, http.StatusConflict, capRec.Code, "3rd pending proposal must hit cap=2: %s", capRec.Body.String())
	assert.Contains(t, capRec.Body.String(), ErrCodeTooManyPendingProposals)

	// 3. Read authz: owner & viewer (trigger.read) can list/get; agentA sees only
	// its own; agentB cannot see agentA's proposal (404).
	listOwner := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals", nil)
	require.Equal(t, http.StatusOK, listOwner.Code)
	var ownerList ListRuleProposalsResponse
	require.NoError(t, json.Unmarshal(listOwner.Body.Bytes(), &ownerList))
	assert.Equal(t, 3, ownerList.TotalCount)

	listAgentA := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals", nil)
	require.Equal(t, http.StatusOK, listAgentA.Code)
	var agentAList ListRuleProposalsResponse
	require.NoError(t, json.Unmarshal(listAgentA.Body.Bytes(), &agentAList))
	assert.Equal(t, "caller", agentAList.Scope)
	assert.Equal(t, 2, agentAList.TotalCount)

	getAgentB := oracleProposalRequest(t, f.srv, f.agentBAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+prop1ID, nil)
	assert.Equal(t, http.StatusNotFound, getAgentB.Code, "unrelated agent must get 404")

	// 4. Reject prop1 (owner), withdraw prop2 (agentA); unrelated agent cannot withdraw.
	rejRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+prop1ID+"/reject",
		map[string]any{"reason": "not needed"})
	require.Equal(t, http.StatusOK, rejRec.Code, rejRec.Body.String())
	p1, err := f.store.GetRuleProposal(ctx, prop1ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusRejected, p1.Status)

	badWd := oracleProposalRequest(t, f.srv, f.agentBAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+prop2ID+"/withdraw", nil)
	assert.Equal(t, http.StatusNotFound, badWd.Code)

	wdRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+prop2ID+"/withdraw", nil)
	require.Equal(t, http.StatusOK, wdRec.Code, wdRec.Body.String())
	p2, err := f.store.GetRuleProposal(ctx, prop2ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusWithdrawn, p2.Status)

	// 5. governsProposer heuristic on delete of trigger targeting agentA.
	trRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "governs-a",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "watch A"},
		})
	require.Equal(t, http.StatusCreated, trRec.Code)
	trGov, err := f.store.GetTriggerByName(ctx, f.projectID, "governs-a")
	require.NoError(t, err)

	delPropRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodDelete,
		"/api/v1/projects/"+f.projectID+"/triggers/"+trGov.ID, nil)
	require.Equal(t, http.StatusAccepted, delPropRec.Code, delPropRec.Body.String())
	var delResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(delPropRec.Body.Bytes(), &delResp))
	assert.True(t, delResp.Proposal.GovernsProposer, "deleting a trigger targeting proposer must set governsProposer=true")

	// 6. Delete proposing agent: view shows proposerDeleted=true and approval still succeeds.
	require.NoError(t, f.store.DeleteAgent(ctx, f.agentA.ID))
	getAfterDel := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+delResp.Proposal.ID, nil)
	require.Equal(t, http.StatusOK, getAfterDel.Code)
	var getResp struct {
		Proposal RuleProposalView `json:"proposal"`
	}
	require.NoError(t, json.Unmarshal(getAfterDel.Body.Bytes(), &getResp))
	assert.True(t, getResp.Proposal.ProposerDeleted)
	assert.Equal(t, "proposer deleted", getResp.Proposal.ProposerLabel)

	// Approve delete proposal even after proposer is deleted.
	appDelRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+delResp.Proposal.ID+"/approve",
		map[string]any{"contentDigest": delResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, appDelRec.Code, appDelRec.Body.String())
	_, gerr := f.store.GetTrigger(ctx, trGov.ID)
	assert.ErrorIs(t, gerr, store.ErrNotFound, "approved delete proposal must delete trigger")
}

// TestRuleProposals_StoredBytesVerbatimAndApproverRevocation verifies:
// (a) stored bytes are preserved verbatim and hashed over exact submitted bytes;
// (b) revoking the approver's permission between pre-check and commit refuses
//     the approval with 403 and applies nothing (Q3 mutant killer).
func TestRuleProposals_StoredBytesVerbatimAndApproverRevocation(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "verbatim-ep")

	// Submit non-canonical whitespace JSON so re-serialization would change bytes/digest.
	rawJSON := fmt.Sprintf(`{   "name" : "verbatim-trigger" , "source" : { "kind" : "webhook" , "id" : %q } , "match" : { "types" : [ "webhook.received" ] } , "action" : { "type" : "message" , "agentId" : %q , "message" : "exact" }   }`, epID, f.agentB.ID)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers", bytes.NewBufferString(rawJSON))
	req.Header.Set("Content-Type", "application/json")
	reqCtx := contextWithIdentity(req.Context(), f.agentAAuth)
	reqCtx = contextWithCredentialContext(reqCtx, credentialContextForIdentity(f.agentAAuth))
	req = req.WithContext(reqCtx)
	rec := httptest.NewRecorder()
	f.srv.handleProjectRoutes(rec, req)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	var subResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &subResp))
	assert.Equal(t, rawJSON, subResp.Proposal.Content, "stored content must match exact submitted bytes")
	assert.Equal(t, store.ComputeRuleProposalDigest([]byte(rawJSON)), subResp.Proposal.ContentDigest)

	// Revoke admin's project role binding between pre-check and commit via test hook.
	f.srv.ruleProposalApproveBeforeTxHook = func(hctx context.Context) {
		bindings, err := f.store.ListRoleBindings(hctx, store.RoleBindingFilter{
			PrincipalID: f.admin.ID,
			ScopeID:     f.projectID,
		})
		if err == nil {
			for _, b := range bindings {
				_ = f.store.DeleteRoleBinding(hctx, b.ID)
			}
		}
	}
	defer func() { f.srv.ruleProposalApproveBeforeTxHook = nil }()

	revokedRec := oracleProposalRequest(t, f.srv, f.adminAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+subResp.Proposal.ID+"/approve",
		map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
	assert.Equal(t, http.StatusForbidden, revokedRec.Code, "revoked approver must be refused at commit: %s", revokedRec.Body.String())

	// Proposal must still be pending and trigger must NOT exist.
	prop, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusPending, prop.Status)
	_, gerr := f.store.GetTriggerByName(ctx, f.projectID, "verbatim-trigger")
	assert.ErrorIs(t, gerr, store.ErrNotFound)

	// Now approve as owner (hook cleared) -> succeeds and attributes to owner.
	f.srv.ruleProposalApproveBeforeTxHook = nil
	okRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+subResp.Proposal.ID+"/approve",
		map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())

	tr, err := f.store.GetTriggerByName(ctx, f.projectID, "verbatim-trigger")
	require.NoError(t, err)
	assert.Equal(t, f.owner.ID, tr.CreatedBy)
	assert.Equal(t, f.owner.ID, tr.InitiatorPrincipalID)
}

// TestRuleProposals_ExpirySweeperAndDecisionCardReuse tests the expiry sweeper
// and reusing the Decisions surface (project decisions list + decision answer).
func TestRuleProposals_ExpirySweeperAndDecisionCardReuse(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.Decisions, true)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "card-ep")

	// 1. Submit a proposal; verify decisionRef is populated and linked Decision exists.
	subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "card-approved-trigger",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "via card"},
		})
	require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
	var subResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))
	require.NotEmpty(t, subResp.DecisionRef, "proposal must issue a linked decision card")

	// Answer the decision card via POST /api/v1/decisions/{rowId}/answer with choice_id=approve.
	ansReq := rpAuthoredRequest(t, f.ownerAuth, http.MethodPost,
		"/api/v1/decisions/"+subResp.DecisionRef+"/answer",
		DecisionAnswerRequest{ChoiceID: ruleProposalChoiceApprove})
	ansRec := httptest.NewRecorder()
	f.srv.handleDecisionRoutes(ansRec, ansReq)
	require.Equal(t, http.StatusOK, ansRec.Code, "answering decision card with approve must succeed: %s", ansRec.Body.String())

	tr, err := f.store.GetTriggerByName(ctx, f.projectID, "card-approved-trigger")
	require.NoError(t, err)
	assert.Equal(t, f.owner.ID, tr.CreatedBy)

	prop, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusApproved, prop.Status)

	// 2. Expiry sweeper transitions overdue pending proposals to expired.
	subRec2 := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "expiring-trigger",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "will expire"},
		})
	require.Equal(t, http.StatusAccepted, subRec2.Code)
	var subResp2 RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subRec2.Body.Bytes(), &subResp2))

	swept, err := f.srv.sweepExpiredRuleProposals(ctx, time.Now().UTC().Add(100*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 1, swept)

	prop2, err := f.store.GetRuleProposal(ctx, subResp2.Proposal.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusExpired, prop2.Status)

	// Approving the expired proposal fails with 409.
	expAppRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+subResp2.Proposal.ID+"/approve",
		map[string]any{"contentDigest": subResp2.Proposal.ContentDigest})
	assert.Equal(t, http.StatusConflict, expAppRec.Code)
}
