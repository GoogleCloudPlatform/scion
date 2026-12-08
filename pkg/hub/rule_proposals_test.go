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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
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

	// Agent A creating a non-keep_direct trigger targeting Agent B still goes
	// through the direct path (201, not 202 proposal) when hub.rule_proposals is off.
	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "exp-off-ep")
	rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "exp-off-direct",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi B"},
		})
	require.Equal(t, http.StatusCreated, rec.Code, "direct create targeting agent B must remain 201 when experiment is off: %s", rec.Body.String())

	// Agent PATCH is still refused with 403 when experiment is off.
	tr, err := f.store.GetTriggerByName(context.Background(), f.projectID, "exp-off-direct")
	require.NoError(t, err)
	newDesc := "blocked patch"
	patchRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
		UpdateTriggerRequest{Description: &newDesc})
	assert.Equal(t, http.StatusForbidden, patchRec.Code, "agent PATCH must remain 403 when experiment is off")

	// Flag-off pause, resume, and delete of a non-keep_direct held trigger stay direct (200/200/204).
	pauseRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil)
	assert.Equal(t, http.StatusOK, pauseRec.Code, "flag-off pause must remain 200: %s", pauseRec.Body.String())

	resumeRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/resume", nil)
	assert.Equal(t, http.StatusOK, resumeRec.Code, "flag-off resume must remain 200: %s", resumeRec.Body.String())

	delRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodDelete,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, nil)
	assert.Equal(t, http.StatusNoContent, delRec.Code, "flag-off delete must remain 204: %s", delRec.Body.String())

	// R-A: with experiment OFF, PATCH /webhook-endpoints/{id} carrying
	// defaultTrigger/trigger silently ignores it (200, applies other fields,
	// creates 0 triggers) for BOTH users and agents — identical to base.
	userEpID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "exp-off-user-ep")
	patchUserEp := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/webhook-endpoints/"+userEpID,
		map[string]any{"description": "user-updated-flag-off", "defaultTrigger": map[string]any{"message": "ignored"}})
	require.Equal(t, http.StatusOK, patchUserEp.Code, "flag-off user webhook PATCH with defaultTrigger must stay 200: %s", patchUserEp.Body.String())
	epU, err := f.store.GetWebhookEndpoint(context.Background(), userEpID)
	require.NoError(t, err)
	assert.Equal(t, "user-updated-flag-off", epU.Description)

	patchAgentEp := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/webhook-endpoints/"+epID,
		map[string]any{"description": "agent-updated-flag-off", "defaultTrigger": map[string]any{"message": "ignored"}})
	require.Equal(t, http.StatusOK, patchAgentEp.Code, "flag-off agent webhook PATCH with defaultTrigger must stay 200: %s", patchAgentEp.Body.String())
	epA, err := f.store.GetWebhookEndpoint(context.Background(), epID)
	require.NoError(t, err)
	assert.Equal(t, "agent-updated-flag-off", epA.Description)

	// Confirm no trigger was created by the ignored defaultTrigger.
	allTrs, err := f.store.ListTriggers(context.Background(), store.TriggerFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, allTrs.Items, "ignored defaultTrigger must create 0 triggers")

	// Also verify user PATCH with defaultTrigger stays 200 even when experiment is ON (R-A).
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	patchUserEpOn := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/webhook-endpoints/"+userEpID,
		map[string]any{"description": "user-updated-flag-on", "defaultTrigger": map[string]any{"message": "ignored"}})
	require.Equal(t, http.StatusOK, patchUserEpOn.Code, "flag-on user webhook PATCH with defaultTrigger must stay 200: %s", patchUserEpOn.Body.String())
	epU2, err := f.store.GetWebhookEndpoint(context.Background(), userEpID)
	require.NoError(t, err)
	assert.Equal(t, "user-updated-flag-on", epU2.Description)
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

	// 5. governsProposer heuristic on delete of a trigger held by agentA that
	// targets agentA + agentB (non-keep_direct, readable by agentA per R2).
	agentEpID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "lifecycle-agent-ep")
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, false)
	trRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "governs-a",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: agentEpID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Actions: &[]TriggerActionSpec{
				{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "watch A"},
				{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "watch B"},
			},
		})
	require.Equal(t, http.StatusCreated, trRec.Code, trRec.Body.String())
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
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
//
//	the approval with 403 and applies nothing (Q3 mutant killer).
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
		_ = f.store.DeleteRoleBinding(hctx, f.adminBindingID)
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

// TestRuleProposals_WebhookDefaultTriggerAndEntryPointSweep covers R1:
//   - Webhook-endpoint create defaultTrigger/trigger escape is defeated for
//     baseline, readonly, and delegated agents across agentId, agentName, and
//     boundAgentId (target omitted), leaving 0 live triggers; non-delegated
//     toSelf stays direct; endpoint without defaultTrigger still creates.
//   - Entry-point sweep: every trigger write entry point with experiment ON +
//     agent results in proposal | carve-out direct | refusal, never a silent write.
func TestRuleProposals_WebhookDefaultTriggerAndEntryPointSweep(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	// Create a delegated agent identity (delegated agents never satisfy keep_direct).
	delegatedAuth := NewDelegatedAgentIdentity(
		&store.AgentDelegatedCredential{ID: "cred-test-1"},
		&store.AgentDelegationGrant{
			ID:                "grant-test-1",
			AgentID:           f.agentA.ID,
			AgentProjectID:    f.projectID,
			IssuerUserID:      f.owner.ID,
			BoundaryKind:      string(BoundaryKindProject),
			BoundaryProjectID: f.projectID,
		},
	)

	countTriggers := func() int {
		t.Helper()
		res, err := f.store.ListTriggers(ctx, store.TriggerFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		return len(res.Items)
	}

	// 1. Webhook-endpoint create with non-self / delegated defaultTrigger MUST be refused.
	escapeCases := []struct {
		name       string
		caller     Identity
		wantStatus int
		req        CreateWebhookEndpointRequest
	}{
		{
			name:       "baseline_agent_defaultTrigger_agentId_other",
			caller:     f.agentAAuth,
			wantStatus: http.StatusBadRequest,
			req: CreateWebhookEndpointRequest{
				Name:           "esc-base-id",
				AuthMode:       store.WebhookAuthModeHubToken,
				DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{AgentID: f.agentB.ID, Message: "hi B"},
			},
		},
		{
			name:       "baseline_agent_defaultTrigger_agentName_other",
			caller:     f.agentAAuth,
			wantStatus: http.StatusBadRequest,
			req: CreateWebhookEndpointRequest{
				Name:           "esc-base-name",
				AuthMode:       store.WebhookAuthModeHubToken,
				DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{AgentName: f.agentB.Slug, Message: "hi B"},
			},
		},
		{
			name:       "baseline_agent_trigger_alias_other",
			caller:     f.agentAAuth,
			wantStatus: http.StatusBadRequest,
			req: CreateWebhookEndpointRequest{
				Name:     "esc-base-alias",
				AuthMode: store.WebhookAuthModeHubToken,
				Trigger:  &WebhookEndpointDefaultTriggerSpec{AgentID: f.agentB.ID, Message: "hi B"},
			},
		},
		{
			name:       "baseline_agent_boundAgentId_other_refused_by_bind_self_only",
			caller:     f.agentAAuth,
			wantStatus: http.StatusForbidden,
			req: CreateWebhookEndpointRequest{
				Name:           "esc-base-bound",
				AuthMode:       store.WebhookAuthModeHubToken,
				BoundAgentID:   f.agentB.ID,
				BoundLifetime:  store.WebhookBoundLifetimeAgent,
				DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{Message: "hi bound B"},
			},
		},
		{
			name:       "delegated_agent_defaultTrigger_toSelf_refused_by_delegated_cred_gate",
			caller:     delegatedAuth,
			wantStatus: http.StatusForbidden,
			req: CreateWebhookEndpointRequest{
				Name:           "esc-del-self",
				AuthMode:       store.WebhookAuthModeHubToken,
				DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{ToSelf: true, Message: "delegated self"},
			},
		},
		{
			name:       "delegated_agent_defaultTrigger_agentId_other_refused_by_delegated_cred_gate",
			caller:     delegatedAuth,
			wantStatus: http.StatusForbidden,
			req: CreateWebhookEndpointRequest{
				Name:           "esc-del-id",
				AuthMode:       store.WebhookAuthModeHubToken,
				DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{AgentID: f.agentB.ID, Message: "delegated B"},
			},
		},
		{
			name:       "delegated_agent_boundAgentId_other_refused_by_delegated_cred_gate",
			caller:     delegatedAuth,
			wantStatus: http.StatusForbidden,
			req: CreateWebhookEndpointRequest{
				Name:           "esc-del-bound",
				AuthMode:       store.WebhookAuthModeHubToken,
				BoundAgentID:   f.agentB.ID,
				BoundLifetime:  store.WebhookBoundLifetimeAgent,
				DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{Message: "delegated bound"},
			},
		},
		{
			name:       "readonly_agent_defaultTrigger_agentId_other_refused_by_authoring_floor",
			caller:     f.agentNoneJWT,
			wantStatus: http.StatusForbidden,
			req: CreateWebhookEndpointRequest{
				Name:           "esc-ro-id",
				AuthMode:       store.WebhookAuthModeHubToken,
				DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{AgentID: f.agentB.ID, Message: "ro B"},
			},
		},
		{
			name:       "readonly_agent_defaultTrigger_agentName_other_refused_by_authoring_floor",
			caller:     f.agentNoneJWT,
			wantStatus: http.StatusForbidden,
			req: CreateWebhookEndpointRequest{
				Name:           "esc-ro-name",
				AuthMode:       store.WebhookAuthModeHubToken,
				DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{AgentName: f.agentB.Slug, Message: "ro B"},
			},
		},
		{
			name:       "readonly_agent_boundAgentId_other_refused_by_authoring_floor",
			caller:     f.agentNoneJWT,
			wantStatus: http.StatusForbidden,
			req: CreateWebhookEndpointRequest{
				Name:           "esc-ro-bound",
				AuthMode:       store.WebhookAuthModeHubToken,
				BoundAgentID:   f.agentB.ID,
				BoundLifetime:  store.WebhookBoundLifetimeAgent,
				DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{Message: "ro bound"},
			},
		},
	}

	for _, tc := range escapeCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := oracleProposalRequest(t, f.srv, tc.caller, http.MethodPost,
				"/api/v1/projects/"+f.projectID+"/webhook-endpoints", tc.req)
			assert.Equal(t, tc.wantStatus, rec.Code, "body=%s", rec.Body.String())
			if tc.wantStatus == http.StatusBadRequest {
				assert.Contains(t, rec.Body.String(), "submit the trigger as a proposal via POST /triggers")
				assert.Contains(t, rec.Body.String(), "defaultTrigger")
			}
			assert.Equal(t, 0, countTriggers(), "refused webhook-endpoint defaultTrigger must leave 0 live triggers")
		})
	}

	// 2. Endpoint WITHOUT defaultTrigger can still be created by baseline agent.
	epOnlyRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/webhook-endpoints",
		CreateWebhookEndpointRequest{Name: "agent-ep-only", AuthMode: store.WebhookAuthModeHubToken})
	require.Equal(t, http.StatusCreated, epOnlyRec.Code, epOnlyRec.Body.String())
	assert.Equal(t, 0, countTriggers())
	var epOnlyResp WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epOnlyRec.Body.Bytes(), &epOnlyResp))

	// 3. PATCH /webhook-endpoints/{id} with defaultTrigger by an agent when
	// experiment is ON is refused with 400 validation_error (0 triggers).
	patchEpRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/webhook-endpoints/"+epOnlyResp.ID,
		map[string]any{"defaultTrigger": map[string]any{"agentId": f.agentB.ID, "message": "sneak"}})
	assert.Equal(t, http.StatusBadRequest, patchEpRec.Code, "PATCH webhook-endpoint with defaultTrigger must be refused: %s", patchEpRec.Body.String())
	assert.Equal(t, 0, countTriggers())

	// 4. Non-delegated baseline agent with defaultTrigger.toSelf=true stays direct (carve-out).
	toSelfRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/webhook-endpoints",
		CreateWebhookEndpointRequest{
			Name:           "agent-ep-toself",
			AuthMode:       store.WebhookAuthModeHubToken,
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{ToSelf: true, Message: "to self"},
		})
	require.Equal(t, http.StatusCreated, toSelfRec.Code, toSelfRec.Body.String())
	assert.Equal(t, 1, countTriggers(), "non-delegated toSelf defaultTrigger satisfies keep_direct")

	// 5. Entry-point sweep: POST /triggers (preset form + non-self => 202 proposal, 0 new live triggers).
	presetRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "sweep-preset-create",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epOnlyResp.ID},
			Match: &TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Form:  json.RawMessage(`{"preset":"custom","version":1}`),
			},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "preset to B"},
		})
	require.Equal(t, http.StatusAccepted, presetRec.Code, presetRec.Body.String())
	assert.Equal(t, 1, countTriggers(), "preset create targeting another agent must propose, not write")

	// 6. Entry-point sweep: GitHub source POST /triggers (non-self => 202 proposal, never silent write).
	ghRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "sweep-github-create",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub},
			Match:  &TriggerMatchSpec{Types: []string{"github.pull_request.opened"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "gh to B"},
		})
	require.Equal(t, http.StatusAccepted, ghRec.Code, ghRec.Body.String())
	assert.Equal(t, 1, countTriggers(), "github create targeting another agent must propose, not write")

	// 7. Entry-point sweep: PATCH, pause, resume, delete on held keep_direct trigger.
	trSelf, err := f.store.GetTriggerByName(ctx, f.projectID, "agent-ep-toself")
	require.NoError(t, err)
	newName := "renamed-via-proposal"
	patchSelfRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+trSelf.ID, UpdateTriggerRequest{Name: &newName})
	require.Equal(t, http.StatusAccepted, patchSelfRec.Code, "PATCH always proposes: %s", patchSelfRec.Body.String())

	pauseSelfRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers/"+trSelf.ID+"/pause", nil)
	require.Equal(t, http.StatusOK, pauseSelfRec.Code, "pause of held keep_direct stays direct: %s", pauseSelfRec.Body.String())

	resumeSelfRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers/"+trSelf.ID+"/resume", nil)
	require.Equal(t, http.StatusOK, resumeSelfRec.Code, "resume of held keep_direct stays direct: %s", resumeSelfRec.Body.String())

	delSelfRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodDelete,
		"/api/v1/projects/"+f.projectID+"/triggers/"+trSelf.ID, nil)
	require.Equal(t, http.StatusNoContent, delSelfRec.Code, "delete of held keep_direct stays direct: %s", delSelfRec.Body.String())
	assert.Equal(t, 0, countTriggers())

	// 8. Holder rows (ptone/scion#10466, arch item 5): an agent holding
	// rule.author_direct + the operation's trigger permission creates/updates/
	// pauses/resumes/deletes directly across every entry point (including
	// POST /webhook-endpoints {defaultTrigger} targeting another agent), while
	// non-holder agentB still proposes/is refused.
	holderRD := createTestRoleDefinition(t, f.store, "sweep-holder-role", store.RoleScopeProject, []string{
		"rule.author_direct", "trigger.create", "trigger.update", "trigger.delete",
	})
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: holderRD.ID,
		PrincipalType:    store.RoleBindingPrincipalAgent,
		PrincipalID:      f.agentA.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projectID,
		CreatedBy:        f.owner.ID,
		CreatedAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	// 8a. Holder POST /webhook-endpoints {defaultTrigger} targeting agentB -> 201 direct (live trigger created).
	holderEPDefRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/webhook-endpoints",
		CreateWebhookEndpointRequest{
			Name:           "holder-ep-default-other",
			AuthMode:       store.WebhookAuthModeHubToken,
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{AgentID: f.agentB.ID, Message: "holder direct to B"},
		})
	require.Equal(t, http.StatusCreated, holderEPDefRec.Code, "holder defaultTrigger must create directly: %s", holderEPDefRec.Body.String())
	assert.Equal(t, 1, countTriggers(), "holder defaultTrigger must write a live trigger")

	// 8b. Non-holder agentB on the same entry point is still refused 400.
	nonHolderEPDefRec := oracleProposalRequest(t, f.srv, f.agentBAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/webhook-endpoints",
		CreateWebhookEndpointRequest{
			Name:           "nonholder-ep-default-other",
			AuthMode:       store.WebhookAuthModeHubToken,
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{AgentID: f.agentA.ID, Message: "nonholder to A"},
		})
	assert.Equal(t, http.StatusBadRequest, nonHolderEPDefRec.Code, "non-holder defaultTrigger must remain refused: %s", nonHolderEPDefRec.Body.String())

	// 8c. Holder POST /triggers (non-self) -> 201 direct.
	holderTrigRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "holder-direct-create",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epOnlyResp.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "direct to B"},
		})
	require.Equal(t, http.StatusCreated, holderTrigRec.Code, "holder POST /triggers must create directly: %s", holderTrigRec.Body.String())
	var holderTrig TriggerResponse
	require.NoError(t, json.Unmarshal(holderTrigRec.Body.Bytes(), &holderTrig))
	assert.Equal(t, 2, countTriggers())

	// 8d. Holder PATCH, pause, resume, delete -> direct (200/200/200/204).
	holderRename := "holder-direct-renamed"
	holderPatchRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+holderTrig.ID, UpdateTriggerRequest{Name: &holderRename})
	require.Equal(t, http.StatusOK, holderPatchRec.Code, "holder PATCH must apply directly: %s", holderPatchRec.Body.String())

	holderPauseRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers/"+holderTrig.ID+"/pause", nil)
	require.Equal(t, http.StatusOK, holderPauseRec.Code, "holder pause must apply directly: %s", holderPauseRec.Body.String())

	holderResumeRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers/"+holderTrig.ID+"/resume", nil)
	require.Equal(t, http.StatusOK, holderResumeRec.Code, "holder resume must apply directly: %s", holderResumeRec.Body.String())

	holderDelRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodDelete,
		"/api/v1/projects/"+f.projectID+"/triggers/"+holderTrig.ID, nil)
	require.Equal(t, http.StatusNoContent, holderDelRec.Code, "holder delete must apply directly: %s", holderDelRec.Body.String())
	assert.Equal(t, 1, countTriggers())
}

// TestRuleProposals_UnreadableTargetRefused verifies R2: an agent without read
// access to an existing trigger gets the exact GET-equivalent 403 on PATCH,
// pause, resume, and delete, with 0 proposal rows and no leaked target fields.
func TestRuleProposals_UnreadableTargetRefused(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "r2-ep")
	rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:        "owner-secret-name",
			Description: "owner-secret-description-xyz",
			Source:      TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:       &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action:      TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "hi"},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	tr, err := f.store.GetTriggerByName(ctx, f.projectID, "owner-secret-name")
	require.NoError(t, err)

	getRec := oracleProposalRequest(t, f.srv, f.agentBAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, nil)
	require.Equal(t, http.StatusForbidden, getRec.Code)

	n := "hijack"
	ops := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"patch", http.MethodPatch, "/api/v1/projects/" + f.projectID + "/triggers/" + tr.ID, UpdateTriggerRequest{Name: &n}},
		{"pause", http.MethodPost, "/api/v1/projects/" + f.projectID + "/triggers/" + tr.ID + "/pause", nil},
		{"resume", http.MethodPost, "/api/v1/projects/" + f.projectID + "/triggers/" + tr.ID + "/resume", nil},
		{"delete", http.MethodDelete, "/api/v1/projects/" + f.projectID + "/triggers/" + tr.ID, nil},
	}
	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			r := oracleProposalRequest(t, f.srv, f.agentBAuth, op.method, op.path, op.body)
			assert.Equal(t, getRec.Code, r.Code, "must match GET refusal: %s", r.Body.String())
			assert.NotContains(t, r.Body.String(), "owner-secret-name")
			assert.NotContains(t, r.Body.String(), "owner-secret-description-xyz")
		})
	}
	cnt, err := f.store.CountPendingRuleProposalsByProposer(ctx, f.projectID, f.agentB.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, cnt, "no proposal row may be created for unreadable targets")
}

// TestRuleProposals_SharedCoresAttributionAndAudits covers R3 and R4:
//   - Name-only update approval keeps prior principal & revision (no silent
//     re-attribution without re-authorizing actions).
//   - Approved pause emits trigger_pause mutation audit with approver as actor
//     and proposal_id + decision_ref in AfterSummary.
//   - Approved delete emits trigger_delete mutation audit with approver as actor
//     and proposal_id + decision_ref in BeforeSummary.
func TestRuleProposals_SharedCoresAttributionAndAudits(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "r3r4-ep")

	// Create a non-keep_direct trigger held by agentA (flag off briefly) so
	// agentA can propose PATCH, pause, and delete against it.
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, false)
	rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "r3r4-trigger",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "initial"},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)

	tr, err := f.store.GetTriggerByName(ctx, f.projectID, "r3r4-trigger")
	require.NoError(t, err)
	origKind := tr.InitiatorPrincipalKind
	origID := tr.InitiatorPrincipalID
	origRev := tr.AuthorizationRevision

	// 1. Name-only update proposal approved by admin -> keeps prior principal & rev (R3).
	renamed := "r3r4-trigger-renamed"
	pRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, UpdateTriggerRequest{Name: &renamed})
	require.Equal(t, http.StatusAccepted, pRec.Code, pRec.Body.String())
	var pResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(pRec.Body.Bytes(), &pResp))

	apRec := oracleProposalRequest(t, f.srv, f.adminAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+pResp.Proposal.ID+"/approve",
		map[string]any{"contentDigest": pResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, apRec.Code, apRec.Body.String())

	afterName, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, renamed, afterName.Name)
	assert.Equal(t, origKind, afterName.InitiatorPrincipalKind, "name-only approval must NOT re-attribute")
	assert.Equal(t, origID, afterName.InitiatorPrincipalID, "name-only approval must NOT re-attribute")
	assert.Equal(t, origRev, afterName.AuthorizationRevision, "name-only approval must NOT bump revision")

	// 2. Pause proposal approved by admin -> emits trigger_pause audit with admin actor & proposal_id/decision_ref (R4).
	pausePropRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil)
	require.Equal(t, http.StatusAccepted, pausePropRec.Code, pausePropRec.Body.String())
	var pauseResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(pausePropRec.Body.Bytes(), &pauseResp))

	apPause := oracleProposalRequest(t, f.srv, f.adminAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+pauseResp.Proposal.ID+"/approve",
		map[string]any{"contentDigest": pauseResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, apPause.Code, apPause.Body.String())

	pauseAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID:     tr.ID,
		MutationType: mutationTypeTriggerPause,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, pauseAudits, 1, "approved pause must emit trigger_pause mutation audit")
	assert.Equal(t, f.admin.ID, pauseAudits[0].ActorPrincipalID)
	assert.Contains(t, pauseAudits[0].AfterSummary, pauseResp.Proposal.ID)
	if pauseResp.DecisionRef != "" {
		assert.Contains(t, pauseAudits[0].AfterSummary, pauseResp.DecisionRef)
	}

	// 3. Delete proposal approved by owner -> emits trigger_delete audit with owner actor & proposal_id/decision_ref (R4).
	delPropRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodDelete,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, nil)
	require.Equal(t, http.StatusAccepted, delPropRec.Code, delPropRec.Body.String())
	var delResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(delPropRec.Body.Bytes(), &delResp))

	apDel := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+delResp.Proposal.ID+"/approve",
		map[string]any{"contentDigest": delResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, apDel.Code, apDel.Body.String())

	delAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID:     tr.ID,
		MutationType: mutationTypeTriggerDelete,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, delAudits, 1, "approved delete must emit trigger_delete mutation audit")
	assert.Equal(t, f.owner.ID, delAudits[0].ActorPrincipalID)
	assert.Contains(t, delAudits[0].BeforeSummary, delResp.Proposal.ID)
	if delResp.DecisionRef != "" {
		assert.Contains(t, delAudits[0].BeforeSummary, delResp.DecisionRef)
	}

	// 4. Dispatch-agent role-change update proposal approved by owner -> emits
	// trigger_agent_role_change audit row via the shared updateTriggerCore (R4).
	epHmacID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "r4-dispatch-ep")
	daPayload, err := json.Marshal(DispatchAgentEventPayload{
		AgentName:       "worker",
		Task:            "do work",
		AgentRole:       string(AgentRoleReadOnly),
		AgentRoleSource: "explicit",
	})
	require.NoError(t, err)
	trDA := &store.Trigger{
		ID:         tid("r4-dispatch-tr"),
		ProjectID:  f.projectID,
		Name:       "r4-dispatch-role",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epHmacID,
		MatchTypes: []string{"webhook.received"},
		Actions: []store.TriggerAction{{
			Type:    store.TriggerActionDispatchAgent,
			Payload: string(daPayload),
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
	require.NoError(t, f.store.CreateTrigger(ctx, trDA))

	rolePatch := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+trDA.ID,
		UpdateTriggerRequest{
			Action: &TriggerActionSpec{
				Type:      store.TriggerActionDispatchAgent,
				AgentName: "worker",
				Task:      "do work",
				AgentRole: string(AgentRoleBaseline),
			},
		})
	require.Equal(t, http.StatusAccepted, rolePatch.Code, rolePatch.Body.String())
	var rolePropResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(rolePatch.Body.Bytes(), &rolePropResp))

	apRole := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+rolePropResp.Proposal.ID+"/approve",
		map[string]any{"contentDigest": rolePropResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, apRole.Code, apRole.Body.String())

	roleAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID:     trDA.ID,
		MutationType: mutationTypeTriggerAgentRoleChange,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, roleAudits, 1, "approved dispatch_agent role-change update must emit trigger_agent_role_change audit")
	assert.Equal(t, f.owner.ID, roleAudits[0].ActorPrincipalID)
}

// TestRuleProposals_ExecArgvRedaction verifies R5: proposal views and decision
// cards redact exec argv unless the caller holds live agent.attach on the
// target, while keeping stored bytes and contentDigest verbatim.
func TestRuleProposals_ExecArgvRedaction(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "r5-ep")
	secretArg := "super-secret-exec-token-9948"
	subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "r5-exec-proposal",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{
				Type:    store.TriggerActionExec,
				AgentID: f.agentB.ID,
				Command: []string{"/bin/echo", secretArg},
			},
		})
	require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
	var subResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))

	// Stored bytes in DB must remain verbatim with matching digest.
	rawProp, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
	require.NoError(t, err)
	assert.Contains(t, rawProp.Content, secretArg, "stored bytes must remain verbatim")
	assert.Equal(t, store.ComputeRuleProposalDigest([]byte(rawProp.Content)), rawProp.ContentDigest)

	// Shared decision card message must redact exec argv.
	if subResp.DecisionRef != "" {
		dec, derr := f.store.GetDecision(ctx, subResp.DecisionRef)
		require.NoError(t, derr)
		msg, merr := f.store.GetMessage(ctx, dec.MessageID)
		require.NoError(t, merr)
		assert.NotContains(t, msg.Msg, secretArg, "decision card intro must redact exec argv")
		assert.Contains(t, msg.Msg, "commandRedacted")
	}

	// Create a user with trigger.create ONLY (scoped UAT without agent.attach).
	uatNoAttach := NewScopedUserIdentityWithCeiling(
		f.adminAuth,
		f.projectID,
		[]string{"trigger:create", "trigger:read"},
		"uat-no-attach",
		permissions.FrozenPermissionCeiling{
			Version:       permissions.CeilingVersionV1,
			PermissionIDs: []string{"trigger.create", "trigger.read"},
		},
	)
	getNoAttach := oracleProposalRequest(t, f.srv, uatNoAttach, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+subResp.Proposal.ID, nil)
	require.Equal(t, http.StatusOK, getNoAttach.Code, getNoAttach.Body.String())
	assert.NotContains(t, getNoAttach.Body.String(), secretArg, "caller without agent.attach must not see exec argv on GET")
	assert.Contains(t, getNoAttach.Body.String(), "commandRedacted")

	listNoAttach := oracleProposalRequest(t, f.srv, uatNoAttach, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals", nil)
	require.Equal(t, http.StatusOK, listNoAttach.Code, listNoAttach.Body.String())
	assert.NotContains(t, listNoAttach.Body.String(), secretArg, "caller without agent.attach must not see exec argv on LIST")

	// Owner/admin with full session (holds agent.attach) sees exec argv on GET.
	getWithAttach := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+subResp.Proposal.ID, nil)
	require.Equal(t, http.StatusOK, getWithAttach.Code, getWithAttach.Body.String())
	assert.Contains(t, getWithAttach.Body.String(), secretArg, "caller with agent.attach must see exec argv")
}

// TestRuleProposals_ReaderDeniedAndCardCapAndCASZeroRows covers O6, O3, and O4:
//   - O6: project viewer (trigger.read only, no trigger.create) gets 403 on
//     GET /rule-proposals and GET /rule-proposals/{id}, and 404 on the card.
//   - O3: hitting ErrTooManyPendingDecisions refuses submission with 409 and
//     stores 0 proposals (never a card-less proposal).
//   - O4: in-tx GetRuleProposal returns pending but CAS returns 0 rows => 409
//     and trigger is NOT applied (kills M4b).
func TestRuleProposals_ReaderDeniedAndCardCapAndCASZeroRows(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.Decisions, true)
	ctx := context.Background()

	// Install the fault wrapper once right after the server is built (before
	// any audited HTTP setup) so srv.store is never reassigned mid-test.
	// faultMode selects the active phase: 0 = none, 1 = O3 cap error, 2 = O4 CAS 0 rows.
	var faultMode atomic.Int32
	_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		wrap := func(s store.Store) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: s,
				Fault: sw,
				OnCreateDecisionPrompt: func(ctx context.Context, in *store.DecisionPromptInput) (*store.DecisionPromptResult, error) {
					if faultMode.Load() == 1 {
						return nil, store.ErrTooManyPendingDecisions
					}
					return s.CreateDecisionPrompt(ctx, in)
				},
				OnTransitionRuleProposalStatus: func(ctx context.Context, id, fromStatus, toStatus string, tr store.RuleProposalTransition) (*store.RuleProposal, bool, error) {
					if faultMode.Load() == 2 && fromStatus == store.RuleProposalStatusPending && toStatus == store.RuleProposalStatusApproved {
						return nil, false, nil
					}
					return s.TransitionRuleProposalStatus(ctx, id, fromStatus, toStatus, tr)
				},
			}
		}
		outer := wrap(inner)
		outer.OnWithTx = func(ctx context.Context, fn func(store.Store) error) error {
			return inner.WithTx(ctx, func(tx store.Store) error {
				return fn(wrap(tx))
			})
		}
		return outer
	})

	epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "o3o4o6-ep")

	// 1. O3: ErrTooManyPendingDecisions refuses submission with 409 and leaves 0 proposals.
	faultMode.Store(1)
	fault.Arm()
	capRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "o3-card-cap",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
		})
	faultMode.Store(0)
	assert.Equal(t, http.StatusConflict, capRec.Code, "decisions cap must refuse proposal with 409: %s", capRec.Body.String())
	cnt, err := f.store.CountPendingRuleProposalsByProposer(ctx, f.projectID, f.agentA.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, cnt, "no card-less proposal may be stored when decisions cap is hit")

	// 2. Submit a real proposal with its linked card.
	subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "o4-cas-zero",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
		})
	require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
	var subResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))

	// 3. O6: project viewer (trigger.read only, no trigger.create) cannot read
	// proposals or view the decision card.
	vList := oracleProposalRequest(t, f.srv, f.viewerAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals", nil)
	assert.Equal(t, http.StatusForbidden, vList.Code, "reader without trigger.create must get 403 on list")
	vGet := oracleProposalRequest(t, f.srv, f.viewerAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+subResp.Proposal.ID, nil)
	assert.Equal(t, http.StatusForbidden, vGet.Code, "reader without trigger.create must get 403 on get")
	if subResp.DecisionRef != "" {
		decReq := httptest.NewRequest(http.MethodGet, "/api/v1/decisions/"+subResp.DecisionRef, nil)
		decCtx := contextWithIdentity(decReq.Context(), f.viewerAuth)
		decCtx = contextWithCredentialContext(decCtx, credentialContextForIdentity(f.viewerAuth))
		decRec := httptest.NewRecorder()
		f.srv.handleDecisionRoutes(decRec, decReq.WithContext(decCtx))
		assert.Equal(t, http.StatusNotFound, decRec.Code, "reader without trigger.create must not see rule-proposal card")
	}

	// 4. O4 (kills M4b): in-tx GetRuleProposal returns pending, but CAS returns
	// (nil, false, nil) => 409 and trigger is NOT applied (tx rolled back).
	faultMode.Store(2)
	casRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+subResp.Proposal.ID+"/approve",
		map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
	faultMode.Store(0)
	assert.Equal(t, http.StatusConflict, casRec.Code, "CAS 0 rows must return 409: %s", casRec.Body.String())
	_, gerr := f.store.GetTriggerByName(ctx, f.projectID, "o4-cas-zero")
	assert.ErrorIs(t, gerr, store.ErrNotFound, "trigger must NOT be applied when CAS returns 0 rows")
}

// TestRuleProposals_DecisionCardSidePathsRefused covers R-B and O-5:
//   - R-B: POST /api/v1/decision-prompts/{msg}/answers and /dismiss on a
//     rule-proposal card are refused with 409 (card stays pending, proposal
//     stays pending, no trigger created).
//   - O-5: POST /api/v1/agent/decisions/withdraw and /interpreted on a
//     rule-proposal card are refused with 409 (card & proposal stay pending).
//   - Control: POST /api/v1/decisions/{rowID}/answer applies atomically via
//     approveRuleProposalCore.
func TestRuleProposals_DecisionCardSidePathsRefused(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.Decisions, true)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "rb-o5-ep")
	subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "rb-o5-trigger",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
		})
	require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
	var subResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))
	require.NotEmpty(t, subResp.DecisionRef, "expected linked decision card")

	dec, err := f.store.GetDecision(ctx, subResp.DecisionRef)
	require.NoError(t, err)
	require.NotEmpty(t, dec.MessageID)

	doUserDecisionPrompt := func(method, path string, body any) *httptest.ResponseRecorder {
		var rBody *bytes.Reader
		if body != nil {
			b, merr := json.Marshal(body)
			require.NoError(t, merr)
			rBody = bytes.NewReader(b)
		} else {
			rBody = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rBody)
		req.Header.Set("Content-Type", "application/json")
		reqCtx := contextWithIdentity(req.Context(), f.ownerAuth)
		reqCtx = contextWithCredentialContext(reqCtx, credentialContextForIdentity(f.ownerAuth))
		rec := httptest.NewRecorder()
		f.srv.handleDecisionPromptRoutes(rec, req.WithContext(reqCtx))
		return rec
	}

	doAgentDecision := func(method, path string, body any) *httptest.ResponseRecorder {
		b, merr := json.Marshal(body)
		require.NoError(t, merr)
		req := httptest.NewRequest(method, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		reqCtx := contextWithIdentity(req.Context(), f.agentAAuth)
		reqCtx = contextWithCredentialContext(reqCtx, credentialContextForIdentity(f.agentAAuth))
		rec := httptest.NewRecorder()
		f.srv.handleAgentDecisionRoutes(rec, req.WithContext(reqCtx))
		return rec
	}

	assertStillOpen := func(stage string) {
		t.Helper()
		dNow, derr := f.store.GetDecision(ctx, dec.ID)
		require.NoError(t, derr)
		assert.Equal(t, store.DecisionStatusPending, dNow.Status, "%s: card must stay pending", stage)
		pNow, perr := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
		require.NoError(t, perr)
		assert.Equal(t, store.RuleProposalStatusPending, pNow.Status, "%s: proposal must stay pending", stage)
		_, terr := f.store.GetTriggerByName(ctx, f.projectID, "rb-o5-trigger")
		assert.ErrorIs(t, terr, store.ErrNotFound, "%s: trigger must not exist yet", stage)
	}

	// 1. R-B: POST /api/v1/decision-prompts/{msgID}/answers -> 409 Conflict.
	setAnsRec := doUserDecisionPrompt(http.MethodPost,
		"/api/v1/decision-prompts/"+dec.MessageID+"/answers",
		map[string]any{
			"answers": []map[string]any{
				{"decision_row_id": dec.ID, "choice_id": ruleProposalChoiceApprove},
			},
		})
	assert.Equal(t, http.StatusConflict, setAnsRec.Code, "set-answer on rule-proposal card must be refused: %s", setAnsRec.Body.String())
	assertStillOpen("after decision-prompts/answers")

	// 2. R-B: POST /api/v1/decision-prompts/{msgID}/dismiss -> 409 Conflict.
	dismissRec := doUserDecisionPrompt(http.MethodPost,
		"/api/v1/decision-prompts/"+dec.MessageID+"/dismiss",
		map[string]any{"reason": "trying to dismiss"})
	assert.Equal(t, http.StatusConflict, dismissRec.Code, "dismiss on rule-proposal card must be refused: %s", dismissRec.Body.String())
	assertStillOpen("after decision-prompts/dismiss")

	// 3. O-5: POST /api/v1/agent/decisions/withdraw -> 409 Conflict.
	wdRec := doAgentDecision(http.MethodPost, "/api/v1/agent/decisions/withdraw",
		WithdrawDecisionsRequest{Keys: []string{dec.Key}, Reason: "agent orphan attempt"})
	assert.Equal(t, http.StatusConflict, wdRec.Code, "agent withdraw on rule-proposal card must be refused: %s", wdRec.Body.String())
	assertStillOpen("after agent/decisions/withdraw")

	// 4. O-5: POST /api/v1/agent/decisions/interpreted -> 409 Conflict.
	interpRec := doAgentDecision(http.MethodPost, "/api/v1/agent/decisions/interpreted",
		RecordInterpretedRequest{
			SourceMessageID: "some-user-msg",
			Answers:         []InterpretedAnswerInput{{Key: dec.Key, ChoiceID: ruleProposalChoiceApprove}},
		})
	assert.Equal(t, http.StatusConflict, interpRec.Code, "agent interpreted on rule-proposal card must be refused: %s", interpRec.Body.String())
	assertStillOpen("after agent/decisions/interpreted")

	// 5. Control: single-row POST /api/v1/decisions/{rowID}/answer -> 200 and applies atomically.
	ansBody, _ := json.Marshal(map[string]any{"choice_id": ruleProposalChoiceApprove})
	ansReq := httptest.NewRequest(http.MethodPost, "/api/v1/decisions/"+dec.ID+"/answer", bytes.NewReader(ansBody))
	ansReq.Header.Set("Content-Type", "application/json")
	ansCtx := contextWithIdentity(ansReq.Context(), f.ownerAuth)
	ansCtx = contextWithCredentialContext(ansCtx, credentialContextForIdentity(f.ownerAuth))
	ansRec := httptest.NewRecorder()
	f.srv.handleDecisionRoutes(ansRec, ansReq.WithContext(ansCtx))
	require.Equal(t, http.StatusOK, ansRec.Code, "single-row decision answer must apply proposal: %s", ansRec.Body.String())

	pAfter, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusApproved, pAfter.Status)
	trAfter, err := f.store.GetTriggerByName(ctx, f.projectID, "rb-o5-trigger")
	require.NoError(t, err)
	assert.Equal(t, f.owner.ID, trAfter.InitiatorPrincipalID)
}

// TestRuleProposals_ConsumerFiltering covers O-6: list, get, reject, and
// withdraw enforce prop.Consumer == "trigger" consistently with approve.
func TestRuleProposals_ConsumerFiltering(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Microsecond)
	otherContent := `{"policy":"example"}`
	otherProp := &store.RuleProposal{
		ID:                    tid("o6-policy-prop"),
		ProjectID:             f.projectID,
		Consumer:              store.RuleProposalConsumerMessagePolicy,
		Verb:                  store.RuleProposalVerbCreate,
		Content:               otherContent,
		ContentDigest:         store.ComputeRuleProposalDigest([]byte(otherContent)),
		ProposerPrincipalKind: store.DelegationPrincipalAgent,
		ProposerPrincipalID:   f.agentA.ID,
		Status:                store.RuleProposalStatusPending,
		CreatedAt:             now,
		ExpiresAt:             now.Add(24 * time.Hour),
	}
	require.NoError(t, f.store.CreateRuleProposal(ctx, otherProp))

	// List omits non-trigger consumer proposals.
	listRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals", nil)
	require.Equal(t, http.StatusOK, listRec.Code)
	var listResp ListRuleProposalsResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	assert.Empty(t, listResp.Proposals, "list must only return trigger proposals")

	// Get, reject, and withdraw return 404 for non-trigger consumer proposals.
	getRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+otherProp.ID, nil)
	assert.Equal(t, http.StatusNotFound, getRec.Code)

	rejRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+otherProp.ID+"/reject", nil)
	assert.Equal(t, http.StatusNotFound, rejRec.Code)

	wdRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+otherProp.ID+"/withdraw", nil)
	assert.Equal(t, http.StatusNotFound, wdRec.Code)
}

// TestRuleProposals_CanonicalJSONEnforcement covers security review M-1 and L-1:
//   - Rejects duplicate JSON object keys at top level and nested depths (400 validation_error).
//   - Rejects case-variant keys ("ACTIONS", "Actions", "Command") and unknown fields (400 validation_error),
//     closing both card-vs-applied mismatch (M-1) and exec redaction bypass (L-1).
//   - Defense-in-depth at approval: non-canonical stored bytes return 409 proposal_stale
//     and are never applied.
//   - Positive control: canonical create and update payloads are accepted (202) and approved (200).
func TestRuleProposals_CanonicalJSONEnforcement(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "m1-canon-ep")

	badCreateCases := []struct {
		name string
		raw  string
	}{
		{
			name: "duplicate_actions_key",
			raw: fmt.Sprintf(`{"name":"dup-1","source":{"kind":"webhook","id":%q},"match":{"types":["webhook.received"]},`+
				`"actions":[{"type":"message","agentId":%q,"message":"benign self"}],`+
				`"actions":[{"type":"message","agentId":%q,"message":"to B"}]}`, epID, f.agentA.ID, f.agentB.ID),
		},
		{
			name: "case_variant_actions_ACTIONS",
			raw: fmt.Sprintf(`{"name":"dup-2","source":{"kind":"webhook","id":%q},"match":{"types":["webhook.received"]},`+
				`"actions":[{"type":"message","agentId":%q,"message":"benign self"}],`+
				`"ACTIONS":[{"type":"message","agentId":%q,"message":"to B"}]}`, epID, f.agentA.ID, f.agentB.ID),
		},
		{
			name: "nested_duplicate_source_kind",
			raw: fmt.Sprintf(`{"name":"dup-3","source":{"kind":"webhook","kind":"webhook","id":%q},"match":{"types":["webhook.received"]},`+
				`"action":{"type":"message","agentId":%q,"message":"to B"}}`, epID, f.agentB.ID),
		},
		{
			name: "nested_duplicate_in_match_form",
			raw: fmt.Sprintf(`{"name":"dup-4","source":{"kind":"webhook","id":%q},"match":{"types":["webhook.received"],"form":{"k":1,"k":2}},`+
				`"action":{"type":"message","agentId":%q,"message":"to B"}}`, epID, f.agentB.ID),
		},
		{
			name: "case_variant_exec_Actions_L1",
			raw: fmt.Sprintf(`{"name":"cv-exec-1","source":{"kind":"webhook","id":%q},"match":{"types":["webhook.received"]},`+
				`"Actions":[{"type":"exec","agentId":%q,"command":["/bin/echo","secret-l1"]}]}`, epID, f.agentB.ID),
		},
		{
			name: "case_variant_exec_Command_L1",
			raw: fmt.Sprintf(`{"name":"cv-exec-2","source":{"kind":"webhook","id":%q},"match":{"types":["webhook.received"]},`+
				`"actions":[{"type":"exec","agentId":%q,"Command":["/bin/echo","secret-l1"]}]}`, epID, f.agentB.ID),
		},
		{
			name: "unknown_top_level_field",
			raw: fmt.Sprintf(`{"name":"unk-1","extraField":true,"source":{"kind":"webhook","id":%q},"match":{"types":["webhook.received"]},`+
				`"action":{"type":"message","agentId":%q,"message":"to B"}}`, epID, f.agentB.ID),
		},
	}

	for _, tc := range badCreateCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
				"/api/v1/projects/"+f.projectID+"/triggers", json.RawMessage(tc.raw))
			assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 validation_error: %s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), "validation_error")
		})
	}

	cnt, err := f.store.CountPendingRuleProposalsByProposer(ctx, f.projectID, f.agentA.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, cnt, "rejected non-canonical submissions must store 0 proposals")

	// Also reject non-canonical PATCH proposals (duplicate + case-variant).
	selfRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   "m1-self-target",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "self"},
		})
	require.Equal(t, http.StatusCreated, selfRec.Code, selfRec.Body.String())
	selfTr, err := f.store.GetTriggerByName(ctx, f.projectID, "m1-self-target")
	require.NoError(t, err)

	patchDup := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+selfTr.ID,
		json.RawMessage(`{"description":"first","description":"second"}`))
	assert.Equal(t, http.StatusBadRequest, patchDup.Code, patchDup.Body.String())

	patchCase := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+selfTr.ID,
		json.RawMessage(`{"Description":"case-folded"}`))
	assert.Equal(t, http.StatusBadRequest, patchCase.Code, patchCase.Body.String())

	// Defense-in-depth at approval: non-canonical bytes stored directly in DB
	// must be refused with 409 proposal_stale and never applied.
	now := time.Now().UTC().Truncate(time.Microsecond)
	poisoned := fmt.Sprintf(`{"name":"poisoned-db","source":{"kind":"webhook","id":%q},"match":{"types":["webhook.received"]},`+
		`"actions":[{"type":"message","agentId":%q,"message":"first"}],`+
		`"actions":[{"type":"message","agentId":%q,"message":"second"}]}`, epID, f.agentA.ID, f.agentB.ID)
	poisonProp := &store.RuleProposal{
		ID:                    tid("m1-poison-prop"),
		ProjectID:             f.projectID,
		Consumer:              store.RuleProposalConsumerTrigger,
		Verb:                  store.RuleProposalVerbCreate,
		Content:               poisoned,
		ContentDigest:         store.ComputeRuleProposalDigest([]byte(poisoned)),
		ProposerPrincipalKind: store.DelegationPrincipalAgent,
		ProposerPrincipalID:   f.agentA.ID,
		Status:                store.RuleProposalStatusPending,
		CreatedAt:             now,
		ExpiresAt:             now.Add(24 * time.Hour),
	}
	require.NoError(t, f.store.CreateRuleProposal(ctx, poisonProp))

	apPoison := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+poisonProp.ID+"/approve",
		map[string]any{"contentDigest": poisonProp.ContentDigest})
	require.Equal(t, http.StatusConflict, apPoison.Code, "non-canonical stored proposal must be rejected with 409 stale: %s", apPoison.Body.String())
	assert.Contains(t, apPoison.Body.String(), ErrCodeProposalStale)
	afterPoison, err := f.store.GetRuleProposal(ctx, poisonProp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusStale, afterPoison.Status)
	_, gerr := f.store.GetTriggerByName(ctx, f.projectID, "poisoned-db")
	assert.ErrorIs(t, gerr, store.ErrNotFound, "non-canonical stored proposal must never be applied")

	// O-2 / I-1: deeply nested JSON is rejected by the depth cap before exhausting
	// goroutine stack. Pin both the exact boundary (128 accepted, 129 rejected)
	// and the HTTP 400 error text mentioning "nesting depth".
	depth128 := []byte(strings.Repeat("[", maxProposalJSONNestingDepth) + "0" + strings.Repeat("]", maxProposalJSONNestingDepth))
	require.NoError(t, rejectDuplicateJSONKeys(depth128), "nesting depth %d must be accepted", maxProposalJSONNestingDepth)
	depth129 := []byte(strings.Repeat("[", maxProposalJSONNestingDepth+1) + "0" + strings.Repeat("]", maxProposalJSONNestingDepth+1))
	errDepth129 := rejectDuplicateJSONKeys(depth129)
	require.Error(t, errDepth129, "nesting depth %d must be rejected", maxProposalJSONNestingDepth+1)
	assert.Contains(t, errDepth129.Error(), "nesting depth")

	deepNest := `{"name":"m1-deep","source":{"kind":"webhook","id":"` + epID + `"},` +
		`"match":{"types":["webhook.received"],"form":` + strings.Repeat("[", 200) + `0` + strings.Repeat("]", 200) + `},` +
		`"actions":[{"type":"message","agentId":"` + f.agentB.ID + `","message":"hi"}]}`
	deepRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers", json.RawMessage(deepNest))
	assert.Equal(t, http.StatusBadRequest, deepRec.Code, "deeply nested JSON must be rejected with 400: %s", deepRec.Body.String())
	assert.Contains(t, deepRec.Body.String(), ErrCodeValidationError)
	assert.Contains(t, deepRec.Body.String(), "nesting depth")

	// Positive control: canonical create (with match.form) is accepted (202)
	// and approved (200).
	canonRaw := fmt.Sprintf(`{"name":"m1-canon-ok","source":{"kind":"webhook","id":%q},`+
		`"match":{"types":["webhook.received"],"form":{"preset":"custom","version":1}},`+
		`"actions":[{"type":"message","agentId":%q,"message":"canonical to B"}]}`, epID, f.agentB.ID)
	okSub := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers", json.RawMessage(canonRaw))
	require.Equal(t, http.StatusAccepted, okSub.Code, okSub.Body.String())
	var okResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(okSub.Body.Bytes(), &okResp))

	okApp := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+okResp.Proposal.ID+"/approve",
		map[string]any{"contentDigest": okResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, okApp.Code, okApp.Body.String())
	created, err := f.store.GetTriggerByName(ctx, f.projectID, "m1-canon-ok")
	require.NoError(t, err)
	assert.Equal(t, f.owner.ID, created.InitiatorPrincipalID)
}

// TestRuleProposals_ApproveRejectRefusalMatrix covers the flag-on refusal
// matrix, agent read-scope gate, and 405 method-not-allowed checks through
// srv.Handler() with real minted UATs and Agent JWTs (pinned by
// bearerMatrixExclusions and controlCheckExclusions):
//   - UAT without trigger:create => 403 on list/get/approve/reject/withdraw;
//   - other-project UAT with trigger:create => 403 on list/get/approve/reject/withdraw;
//   - project viewer (real session JWT) => 403 on list/get/approve/reject;
//   - proposer agent and another agent JWT => 403 on approve/reject (proposal stays pending);
//   - agent JWT without project:read scope => 403 on list/get/withdraw (kills checkAgentReadScope removal);
//   - agent JWT addressing another project => 403;
//   - undeclared HTTP methods on all /rule-proposals routes with flag on => 405;
//   - positive controls for admitting project/hub UATs and scoped agent JWTs.
func TestRuleProposals_ApproveRejectRefusalMatrix(t *testing.T) {
	m := newBearerMatrixFixture(t)
	enableExperimentForRuleProposalTest(t, m.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	p := m.ids.project
	base := "/api/v1/projects/" + p + "/rule-proposals"
	createTestUserWithProjectRole(t, m.store, m.adminID, m.adminID+"@test.com", p, store.ProjectRoleOwner)

	// Create a second agent in the same project to test another-agent approve/reject refusal.
	otherAgentID := tid("rp-matrix-other-agent")
	require.NoError(t, m.store.CreateAgent(ctx, &store.Agent{
		ID:        otherAgentID,
		Slug:      "rp-matrix-other-agent",
		Name:      "RP Matrix Other Agent",
		ProjectID: p,
		Phase:     "running",
	}))

	// Create a project viewer user + real session JWT to prove project-role
	// RBAC denies viewers on read/approve/reject through srv.Handler().
	viewerID := tid("rp-matrix-viewer")
	createTestUserWithProjectRole(t, m.store, viewerID, viewerID+"@test.com", p, store.ProjectRoleViewer)
	viewerKey, _, _, err := m.srv.userTokenService.GenerateTokenPair(
		viewerID, viewerID+"@test.com", "RP Matrix Viewer", store.UserRoleMember, ClientTypeWeb)
	require.NoError(t, err)

	doBearer := func(key, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		var rdr *bytes.Reader
		if body != "" {
			rdr = bytes.NewReader([]byte(body))
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		m.srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	seedProp := func(name string) string {
		t.Helper()
		now := time.Now().UTC().Truncate(time.Microsecond)
		id := tid("rp-matrix-" + name)
		content := `{"name":"` + name + `","source":{"kind":"webhook","id":"x"},"match":{"types":["webhook.received"]},"action":{"type":"message","agentId":"` + m.ids.agent + `","message":"hi"}}`
		require.NoError(t, m.store.CreateRuleProposal(ctx, &store.RuleProposal{
			ID:                    id,
			ProjectID:             p,
			Consumer:              store.RuleProposalConsumerTrigger,
			Verb:                  store.RuleProposalVerbCreate,
			Content:               content,
			ContentDigest:         store.ComputeRuleProposalDigest([]byte(content)),
			ProposerPrincipalKind: store.DelegationPrincipalAgent,
			ProposerPrincipalID:   m.ids.agent,
			Status:                store.RuleProposalStatusPending,
			CreatedAt:             now,
			UpdatedAt:             now,
			ExpiresAt:             now.Add(time.Hour),
		}))
		return id
	}

	assertStillPending := func(id, label string) {
		t.Helper()
		prop, gerr := m.store.GetRuleProposal(ctx, id)
		require.NoError(t, gerr, label)
		assert.Equal(t, store.RuleProposalStatusPending, prop.Status, "%s: proposal must remain pending", label)
	}

	propA := seedProp("a")
	propB := seedProp("b")
	propC := seedProp("c")

	type call struct{ method, path, body string }
	allCalls := map[string]call{
		"list":     {http.MethodGet, base, ""},
		"get":      {http.MethodGet, base + "/" + propA, ""},
		"approve":  {http.MethodPost, base + "/" + propA + "/approve", `{"contentDigest":"sha256:wrong"}`},
		"reject":   {http.MethodPost, base + "/" + propA + "/reject", `{}`},
		"withdraw": {http.MethodPost, base + "/" + propA + "/withdraw", `{}`},
	}

	// 1. UAT without trigger:create (ceiling) and other-project UAT (boundary) => 403 on all 5 routes.
	unrelatedHub := m.mint(t, hubBoundary(), []string{"project:read"})
	otherProjUAT := m.mint(t, projectBoundary(m.otherProject), []string{"trigger:create"})
	posProjUAT := m.mint(t, projectBoundary(p), []string{"trigger:create"})
	posHubUAT := m.mint(t, hubBoundary(), []string{"trigger:create"})

	for _, op := range []string{"list", "get", "approve", "reject", "withdraw"} {
		c := allCalls[op]
		r1 := doBearer(unrelatedHub, c.method, c.path, c.body)
		assert.Equal(t, http.StatusForbidden, r1.Code, "UAT without trigger:create %s: %s", op, r1.Body.String())
		r2 := doBearer(otherProjUAT, c.method, c.path, c.body)
		assert.Equal(t, http.StatusForbidden, r2.Code, "other-project UAT %s: %s", op, r2.Body.String())
	}
	assertStillPending(propA, "uat_ceiling_and_boundary")

	// 2. Project viewer => 403 on list/get/approve/reject.
	for _, op := range []string{"list", "get", "approve", "reject"} {
		c := allCalls[op]
		rv := doBearer(viewerKey, c.method, c.path, c.body)
		assert.Equal(t, http.StatusForbidden, rv.Code, "viewer %s: %s", op, rv.Body.String())
	}
	assertStillPending(propA, "viewer")

	// 3. Admitting UATs (project- and hub-boundary): list/get 200, withdraw 403 (non_user),
	// approve reaches handler (not 401/403/404), reject 200.
	for _, key := range []struct{ n, k string }{{"project", posProjUAT}, {"hub", posHubUAT}} {
		assert.Equal(t, http.StatusOK, doBearer(key.k, http.MethodGet, base, "").Code, "UAT %s list", key.n)
		assert.Equal(t, http.StatusOK, doBearer(key.k, http.MethodGet, base+"/"+propA, "").Code, "UAT %s get", key.n)
		assert.Equal(t, http.StatusForbidden, doBearer(key.k, http.MethodPost, base+"/"+propA+"/withdraw", `{}`).Code, "UAT %s withdraw", key.n)
	}
	rApprove := doBearer(posProjUAT, http.MethodPost, base+"/"+propA+"/approve", `{"contentDigest":"sha256:wrong"}`)
	assert.NotContains(t, []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound}, rApprove.Code, "UAT project approve reaches handler: %s", rApprove.Body.String())
	assert.Equal(t, http.StatusOK, doBearer(posHubUAT, http.MethodPost, base+"/"+propB+"/reject", `{}`).Code)

	// 4. Agent JWTs:
	//    - without project:read scope => 403 on list, get, and withdraw (exercises checkAgentReadScope);
	//    - with full scopes: list/get 200, approve/reject 403 (both proposer and another agent),
	//      other-project path 403, withdraw own 200.
	full := ScopesForRole(AgentRoleFull)
	var noRead []AgentTokenScope
	for _, sc := range full {
		if sc != ScopeProjectRead {
			noRead = append(noRead, sc)
		}
	}
	agentProposerFull := m.mintAgentTokenWithScopes(t, m.ids.agent, p, full)
	agentOtherFull := m.mintAgentTokenWithScopes(t, otherAgentID, p, full)
	agentNoRead := m.mintAgentTokenWithScopes(t, m.ids.agent, p, noRead)

	for _, tc := range []struct {
		name string
		path string
	}{
		{"list", base},
		{"get", base + "/" + propC},
	} {
		rNoRead := doBearer(agentNoRead, http.MethodGet, tc.path, "")
		assert.Equal(t, http.StatusForbidden, rNoRead.Code, "agent without project:read %s: %s", tc.name, rNoRead.Body.String())
		rFull := doBearer(agentProposerFull, http.MethodGet, tc.path, "")
		assert.Equal(t, http.StatusOK, rFull.Code, "agent full %s: %s", tc.name, rFull.Body.String())
	}
	assert.Equal(t, http.StatusForbidden, doBearer(agentNoRead, http.MethodPost, base+"/"+propC+"/withdraw", `{}`).Code, "agent without project:read withdraw")

	for _, ag := range []struct{ name, tok string }{
		{"proposer_agent", agentProposerFull},
		{"other_agent", agentOtherFull},
	} {
		for _, op := range []struct {
			verb    string
			wantMsg string
		}{
			{"approve", "Agents cannot approve rule proposals"},
			{"reject", "Agents cannot reject rule proposals"},
		} {
			rr := doBearer(ag.tok, http.MethodPost, base+"/"+propC+"/"+op.verb, `{}`)
			assert.Equal(t, http.StatusForbidden, rr.Code, "%s %s: %s", ag.name, op.verb, rr.Body.String())
			assert.Contains(t, rr.Body.String(), op.wantMsg, "%s %s must return specific agent refusal message", ag.name, op.verb)
		}
		assertStillPending(propC, ag.name)
	}

	// Agent addressing another project => 403.
	assert.Equal(t, http.StatusForbidden, doBearer(agentProposerFull, http.MethodGet, "/api/v1/projects/"+m.otherProject+"/rule-proposals", "").Code)
	assert.Equal(t, http.StatusForbidden, doBearer(agentProposerFull, http.MethodGet, "/api/v1/projects/"+m.otherProject+"/rule-proposals/"+propC, "").Code)
	assert.Equal(t, http.StatusForbidden, doBearer(agentProposerFull, http.MethodPost, "/api/v1/projects/"+m.otherProject+"/rule-proposals/"+propC+"/withdraw", `{}`).Code)

	// Proposer agent with full scopes can withdraw its own pending proposal => 200.
	assert.Equal(t, http.StatusOK, doBearer(agentProposerFull, http.MethodPost, base+"/"+propC+"/withdraw", `{}`).Code)

	// 5. Undeclared HTTP methods with flag on => 405 Method Not Allowed on every /rule-proposals route.
	for _, c := range []call{
		{http.MethodPut, base, ""},
		{http.MethodDelete, base, ""},
		{http.MethodPost, base + "/" + propA, `{}`},
		{http.MethodGet, base + "/" + propA + "/approve", ""},
		{http.MethodDelete, base + "/" + propA + "/approve", ""},
		{http.MethodGet, base + "/" + propA + "/reject", ""},
		{http.MethodGet, base + "/" + propA + "/withdraw", ""},
	} {
		rr := doBearer(posProjUAT, c.method, c.path, c.body)
		assert.Equal(t, http.StatusMethodNotAllowed, rr.Code, "flag-on 405 %s %s: %s", c.method, c.path, rr.Body.String())
	}
}

// TestRuleProposals_PrivilegedTestIdentityApprovalParity pins ptone/scion#10735:
// an admin-tier test identity (whose trigger.create and agent.message authority
// comes solely from its SystemRoleSuperAdmin binding gated by the server's
// TestFixtureGrantClamp and TestAdminTierHooks) must be evaluated identically
// inside the approval transaction as it is outside the transaction — succeeding
// when the admin tier is enabled and refusing when disabled.
func TestRuleProposals_PrivilegedTestIdentityApprovalParity(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	future := now.Add(time.Hour)

	setupCase := func(t *testing.T, adminTierEnabled bool) (*ruleProposalTestFixture, UserIdentity, string, string) {
		t.Helper()
		f := setupRuleProposalTestFixture(t)
		enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
		f.srv.setTestAdminTier(t, func(string) bool { return adminTierEnabled }, func() time.Time { return now })

		superAdminRD, err := f.store.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
		require.NoError(t, err)

		issuedBy := f.owner.ID
		issuanceID := tid("rp-ta-issuance")
		purpose := "rule proposal approval parity test"
		testAdmin := &store.User{
			ID:          tid("rp-ta-user"),
			Email:       "rp-ta@" + store.TestSuperAdminEmailDomain,
			DisplayName: "RP Test Super Admin",
			Role:        store.TestAdminRole(store.UserKindTestSuperAdmin),
			Status:      store.UserStatusActive,
			Kind:        store.UserKindTestSuperAdmin,
			IssuedBy:    &issuedBy,
			IssuanceID:  &issuanceID,
			Purpose:     &purpose,
			ExpiresAt:   &future,
			Created:     now,
		}
		_, err = f.store.CreateTestAdminUser(ctx, testAdmin, superAdminRD.ID)
		require.NoError(t, err)

		testAdminAuth := NewAuthenticatedUser(testAdmin.ID, testAdmin.Email, testAdmin.DisplayName, testAdmin.Role, string(ClientTypeAPI))

		epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "rp-ta-ep")
		subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   "rp-ta-trigger",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi B"},
			})
		require.Equal(t, http.StatusAccepted, subRec.Code, "agent proposal submit failed: %s", subRec.Body.String())
		var subResp oracleProposalSubmitResp
		require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))
		return f, testAdminAuth, subResp.Proposal.ID, subResp.Proposal.ContentDigest
	}

	t.Run("admin_tier_enabled_approves_in_tx", func(t *testing.T) {
		f, testAdminAuth, propID, digest := setupCase(t, true)

		outsideCtx := contextWithIdentity(ctx, testAdminAuth)
		outsideCtx = contextWithCredentialContext(outsideCtx, credentialContextForIdentity(testAdminAuth))
		require.True(t, f.srv.triggerAccessDecision(outsideCtx, f.projectID, ActionCreate, nil).allowed,
			"control: admin-tier test identity must be allowed trigger.create outside the transaction")

		appRec := oracleProposalRequest(t, f.srv, testAdminAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/rule-proposals/"+propID+"/approve",
			ApproveRuleProposalRequest{ContentDigest: digest})
		require.Equal(t, http.StatusOK, appRec.Code,
			"admin-tier test identity must be evaluated identically inside the approval transaction: %s", appRec.Body.String())

		prop, err := f.store.GetRuleProposal(ctx, propID)
		require.NoError(t, err)
		assert.Equal(t, store.RuleProposalStatusApproved, prop.Status)

		tr, err := f.store.GetTriggerByName(ctx, f.projectID, "rp-ta-trigger")
		require.NoError(t, err)
		assert.Equal(t, "rp-ta-trigger", tr.Name)
	})

	t.Run("admin_tier_disabled_refuses_outside_and_in_tx", func(t *testing.T) {
		f, testAdminAuth, propID, digest := setupCase(t, false)

		outsideCtx := contextWithIdentity(ctx, testAdminAuth)
		outsideCtx = contextWithCredentialContext(outsideCtx, credentialContextForIdentity(testAdminAuth))
		assert.False(t, f.srv.triggerAccessDecision(outsideCtx, f.projectID, ActionCreate, nil).allowed,
			"disabled admin-tier test identity must be refused trigger.create outside the transaction")
		assert.False(t, f.srv.checkApproverPermissionsInTx(outsideCtx, f.store, f.projectID, store.RuleProposalVerbCreate, testAdminAuth),
			"disabled admin-tier test identity must be refused identically inside checkApproverPermissionsInTx")

		appRec := oracleProposalRequest(t, f.srv, testAdminAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/rule-proposals/"+propID+"/approve",
			ApproveRuleProposalRequest{ContentDigest: digest})
		assert.Equal(t, http.StatusForbidden, appRec.Code, "disabled admin-tier test identity must receive 403: %s", appRec.Body.String())

		prop, err := f.store.GetRuleProposal(ctx, propID)
		require.NoError(t, err)
		assert.Equal(t, store.RuleProposalStatusPending, prop.Status, "refused approval must leave proposal pending")
	})
}
