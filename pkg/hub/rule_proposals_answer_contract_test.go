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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupRuleProposalAnswerContractFixture(t *testing.T) (*ruleProposalTestFixture, string) {
	t.Helper()
	f := setupRuleProposalTestFixture(t)
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.Decisions, true)
	epID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "rp-contract-ep")
	return f, epID
}

func submitCreateRuleProposalForContract(t *testing.T, f *ruleProposalTestFixture, epID, name string) RuleProposalSubmitResponse {
	t.Helper()
	rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:   name,
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi from " + name},
		})
	require.Equal(t, http.StatusAccepted, rec.Code, "proposal submit must return 202: %s", rec.Body.String())
	var subResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &subResp))
	require.NotEmpty(t, subResp.DecisionRef, "proposal must create a linked decision row")
	return subResp
}

func postDecisionAnswer(t *testing.T, f *ruleProposalTestFixture, auth Identity, rowID string, reqBody DecisionAnswerRequest) *httptest.ResponseRecorder {
	t.Helper()
	req := rpAuthoredRequest(t, auth, http.MethodPost, "/api/v1/decisions/"+rowID+"/answer", reqBody)
	rec := httptest.NewRecorder()
	f.srv.handleDecisionRoutes(rec, req)
	return rec
}

func drainDecisionUpdatedEvents(ch <-chan Event) []Event {
	var out []Event
	deadline := time.After(50 * time.Millisecond)
	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, evt)
		case <-deadline:
			return out
		}
	}
}

func decodeConflictDecisionView(t *testing.T, body []byte) (ErrorResponse, DecisionView, map[string]any) {
	t.Helper()
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(body, &errResp))
	require.NotNil(t, errResp.Error.Details, "409 error must include details: %s", string(body))
	rawDec, ok := errResp.Error.Details["decision"]
	require.True(t, ok, "409 error details must include decision: %s", string(body))
	decBytes, err := json.Marshal(rawDec)
	require.NoError(t, err)
	var view DecisionView
	require.NoError(t, json.Unmarshal(decBytes, &view))
	var rawMap map[string]any
	require.NoError(t, json.Unmarshal(decBytes, &rawMap))
	return errResp, view, rawMap
}

// TestRuleProposalDecisionAnswer_ApproveAndRejectReturnDecisionAnswerResponse
// verifies that POST /api/v1/decisions/{rowId}/answer returns the standard
// DecisionAnswerResponse with a closed DecisionView on both approve and reject,
// and that a second approve returns 409 proposal_not_pending with
// details.decision carrying no fields beyond the 200 DecisionView.
func TestRuleProposalDecisionAnswer_ApproveAndRejectReturnDecisionAnswerResponse(t *testing.T) {
	f, epID := setupRuleProposalAnswerContractFixture(t)
	ctx := context.Background()

	// 1. Approve via decision card -> 200 DecisionAnswerResponse + trigger created.
	subApprove := submitCreateRuleProposalForContract(t, f, epID, "contract-approve-trigger")
	appRec := postDecisionAnswer(t, f, f.ownerAuth, subApprove.DecisionRef, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceApprove,
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusOK, appRec.Code, "approve via decision answer must return 200: %s", appRec.Body.String())

	var appResp DecisionAnswerResponse
	require.NoError(t, json.Unmarshal(appRec.Body.Bytes(), &appResp))
	assert.Equal(t, subApprove.DecisionRef, appResp.Decision.RowID)
	assert.Equal(t, store.DecisionStatusWithdrawn, appResp.Decision.Status, "approved card must return closed DecisionView")
	require.NotNil(t, appResp.Decision.Withdrawn, "closed DecisionView must include withdrawn metadata")

	// Capture exact top-level JSON keys of the 200 decision view for parity check.
	var okRaw struct {
		Decision map[string]any `json:"decision"`
	}
	require.NoError(t, json.Unmarshal(appRec.Body.Bytes(), &okRaw))
	require.NotEmpty(t, okRaw.Decision)

	tr, err := f.store.GetTriggerByName(ctx, f.projectID, "contract-approve-trigger")
	require.NoError(t, err)
	assert.Equal(t, f.owner.ID, tr.CreatedBy)

	// 2. Second approve -> 409 proposal_not_pending with details.decision carrying
	// no fields beyond the 200 view.
	secondRec := postDecisionAnswer(t, f, f.ownerAuth, subApprove.DecisionRef, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceApprove,
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusConflict, secondRec.Code, "second approve must return 409: %s", secondRec.Body.String())
	errResp, conflictDec, conflictDecMap := decodeConflictDecisionView(t, secondRec.Body.Bytes())
	assert.Equal(t, ErrCodeProposalNotPending, errResp.Error.Code)
	assert.Equal(t, subApprove.DecisionRef, conflictDec.RowID)
	assert.Equal(t, store.DecisionStatusWithdrawn, conflictDec.Status)
	for k := range conflictDecMap {
		assert.Contains(t, okRaw.Decision, k, "409 details.decision must not expose field %q absent from 200 decision view", k)
	}

	// 3. Reject via decision card -> 200 DecisionAnswerResponse with closed decision.
	subReject := submitCreateRuleProposalForContract(t, f, epID, "contract-reject-trigger")
	rejRec := postDecisionAnswer(t, f, f.ownerAuth, subReject.DecisionRef, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceReject,
		Comment:  "not needed",
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusOK, rejRec.Code, "reject via decision answer must return 200: %s", rejRec.Body.String())

	var rejResp DecisionAnswerResponse
	require.NoError(t, json.Unmarshal(rejRec.Body.Bytes(), &rejResp))
	assert.Equal(t, subReject.DecisionRef, rejResp.Decision.RowID)
	assert.Equal(t, store.DecisionStatusWithdrawn, rejResp.Decision.Status, "rejected card must return closed DecisionView")
	require.NotNil(t, rejResp.Decision.Withdrawn)

	propRej, err := f.store.GetRuleProposal(ctx, subReject.Proposal.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusRejected, propRej.Status)
}

// TestRuleProposalDecisionAnswer_ConflictStaleAndExpiredCarryDecision verifies
// that 409 proposal_stale and 409 proposal_expired on the decision answer
// endpoint include details.decision with the closed DecisionView.
func TestRuleProposalDecisionAnswer_ConflictStaleAndExpiredCarryDecision(t *testing.T) {
	f, _ := setupRuleProposalAnswerContractFixture(t)
	ctx := context.Background()

	// 1. Create a trigger held by agentA (keep_direct self-target), have agentA
	// propose an update (202), then have owner mutate the trigger so the
	// proposal becomes stale on approval.
	agentEpID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "stale-agent-ep")
	createRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:        "stale-target-trigger",
			Description: "v1",
			Source:      TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: agentEpID},
			Match:       &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action:      TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "v1"},
		})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	tr, err := f.store.GetTriggerByName(ctx, f.projectID, "stale-target-trigger")
	require.NoError(t, err)

	proposedDesc := "agent-proposed-v2"
	subStaleRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
		UpdateTriggerRequest{Description: &proposedDesc})
	require.Equal(t, http.StatusAccepted, subStaleRec.Code, subStaleRec.Body.String())
	var subStale RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subStaleRec.Body.Bytes(), &subStale))
	require.NotEmpty(t, subStale.DecisionRef)

	// Owner modifies the trigger directly so the proposal's base revision drifts.
	ownerDesc := "owner-modified-v2"
	patchRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
		UpdateTriggerRequest{Description: &ownerDesc})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())

	staleAnsRec := postDecisionAnswer(t, f, f.ownerAuth, subStale.DecisionRef, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceApprove,
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusConflict, staleAnsRec.Code, staleAnsRec.Body.String())
	staleErr, staleDec, _ := decodeConflictDecisionView(t, staleAnsRec.Body.Bytes())
	assert.Equal(t, ErrCodeProposalStale, staleErr.Error.Code)
	assert.Equal(t, subStale.DecisionRef, staleDec.RowID)
	assert.Equal(t, store.DecisionStatusWithdrawn, staleDec.Status)

	// 2. Expired proposal -> 409 proposal_expired with details.decision.
	now := time.Now().UTC().Truncate(time.Microsecond)
	expPropID := api.NewUUID()
	expContent := `{"name":"expired-contract-trigger"}`
	expIntro := "Expired proposal test card"
	expMsg := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     f.projectID,
		Sender:        "agent:" + f.agentA.Slug,
		SenderID:      f.agentA.ID,
		Recipient:     "project:" + f.projectID,
		Msg:           expIntro,
		Type:          messages.TypeDecisionPrompt,
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     now.Add(-2 * time.Hour),
	}
	expDecs, err := messages.NormalizeDecisions("decisions", []messages.DecisionInput{{
		ID:       ruleProposalDecisionKey(expPropID),
		Question: "Approve create proposal for trigger?",
		Choices: []messages.ChoiceInput{
			{ID: ruleProposalChoiceApprove, Label: "Approve"},
			{ID: ruleProposalChoiceReject, Label: "Reject"},
		},
	}})
	require.NoError(t, err)
	dpRes, err := f.store.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message:        expMsg,
		ChatKey:        ruleProposalChatKey(f.projectID),
		Intro:          expIntro,
		AskerAgentID:   f.agentA.ID,
		AskerAgentName: f.agentA.Slug,
		Decisions:      expDecs,
	})
	require.NoError(t, err)
	require.Len(t, dpRes.Decisions, 1)
	expRowID := dpRes.Decisions[0].RowID

	expProp := &store.RuleProposal{
		ID:                    expPropID,
		ProjectID:             f.projectID,
		Consumer:              store.RuleProposalConsumerTrigger,
		Verb:                  store.RuleProposalVerbCreate,
		ProposerPrincipalKind: store.DelegationPrincipalAgent,
		ProposerPrincipalID:   f.agentA.ID,
		Content:               expContent,
		ContentDigest:         store.ComputeRuleProposalDigest([]byte(expContent)),
		Status:                store.RuleProposalStatusPending,
		DecisionRef:           &expRowID,
		CreatedAt:             now.Add(-2 * time.Hour),
		ExpiresAt:             now.Add(-time.Minute),
	}
	require.NoError(t, f.store.CreateRuleProposal(ctx, expProp))

	expAnsRec := postDecisionAnswer(t, f, f.ownerAuth, expRowID, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceApprove,
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusConflict, expAnsRec.Code, expAnsRec.Body.String())
	expErr, expDec, _ := decodeConflictDecisionView(t, expAnsRec.Body.Bytes())
	assert.Equal(t, ErrCodeProposalExpired, expErr.Error.Code)
	assert.Equal(t, expRowID, expDec.RowID)
	assert.Equal(t, store.DecisionStatusWithdrawn, expDec.Status)
}

// TestRuleProposalClosurePaths_EmitSingleDecisionUpdatedEvent verifies that
// each closure path (approve, reject, withdraw, expiry sweep) publishes
// exactly one chat.decision.updated SSE event on project.<id>.chat.decision.updated.
func TestRuleProposalClosurePaths_EmitSingleDecisionUpdatedEvent(t *testing.T) {
	f, epID := setupRuleProposalAnswerContractFixture(t)
	ctx := context.Background()

	subject := "project." + f.projectID + ".chat.decision.updated"
	rpChatKey := ruleProposalChatKey(f.projectID)

	assertSingleClosedEvent := func(t *testing.T, ch <-chan Event, wantRowID string) {
		t.Helper()
		evts := drainDecisionUpdatedEvents(ch)
		require.Len(t, evts, 1, "closure must emit exactly one chat.decision.updated event")
		var payload struct {
			Decision  DecisionView `json:"decision"`
			MessageID string       `json:"messageId"`
			ThreadID  string       `json:"threadId"`
		}
		require.NoError(t, json.Unmarshal(evts[0].Data, &payload))
		assert.Equal(t, wantRowID, payload.Decision.RowID)
		assert.Equal(t, store.DecisionStatusWithdrawn, payload.Decision.Status)
		assert.Equal(t, rpChatKey, payload.ThreadID)
		assert.NotEmpty(t, payload.MessageID)
	}

	t.Run("approve", func(t *testing.T) {
		sub := submitCreateRuleProposalForContract(t, f, epID, "sse-approve-trigger")
		ch, unsub := f.srv.events.Subscribe(subject)
		defer unsub()

		rec := postDecisionAnswer(t, f, f.ownerAuth, sub.DecisionRef, DecisionAnswerRequest{
			ChoiceID: ruleProposalChoiceApprove,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertSingleClosedEvent(t, ch, sub.DecisionRef)

		// Re-closing an already-withdrawn decision card (or retrying approve)
		// must emit 0 additional chat.decision.updated events (kills mutant h).
		prop, err := f.store.GetRuleProposal(ctx, sub.Proposal.ID)
		require.NoError(t, err)
		f.srv.closeRuleProposalDecisionCard(ctx, prop, "duplicate close")
		secondRec := postDecisionAnswer(t, f, f.ownerAuth, sub.DecisionRef, DecisionAnswerRequest{
			ChoiceID: ruleProposalChoiceApprove,
		})
		require.Equal(t, http.StatusConflict, secondRec.Code)
		assert.Empty(t, drainDecisionUpdatedEvents(ch), "already-withdrawn card must not emit duplicate chat.decision.updated events")
	})

	t.Run("reject", func(t *testing.T) {
		sub := submitCreateRuleProposalForContract(t, f, epID, "sse-reject-trigger")
		ch, unsub := f.srv.events.Subscribe(subject)
		defer unsub()

		rec := postDecisionAnswer(t, f, f.ownerAuth, sub.DecisionRef, DecisionAnswerRequest{
			ChoiceID: ruleProposalChoiceReject,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertSingleClosedEvent(t, ch, sub.DecisionRef)
	})

	t.Run("withdraw", func(t *testing.T) {
		sub := submitCreateRuleProposalForContract(t, f, epID, "sse-withdraw-trigger")
		ch, unsub := f.srv.events.Subscribe(subject)
		defer unsub()

		rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/rule-proposals/"+sub.Proposal.ID+"/withdraw",
			map[string]any{"reason": "no longer needed"})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertSingleClosedEvent(t, ch, sub.DecisionRef)
	})

	t.Run("expiry_sweep", func(t *testing.T) {
		sub := submitCreateRuleProposalForContract(t, f, epID, "sse-expiry-trigger")
		ch, unsub := f.srv.events.Subscribe(subject)
		defer unsub()

		swept, err := f.srv.sweepExpiredRuleProposals(ctx, time.Now().UTC().Add(100*time.Hour))
		require.NoError(t, err)
		require.Equal(t, 1, swept)
		assertSingleClosedEvent(t, ch, sub.DecisionRef)
	})
}

// TestRuleProposalProjectDecisionsView_IntroVisibilityAndD2MessageMode verifies:
//   - conversationAvailable=false and intro present for an authorized reader;
//   - a caller who cannot read the chat card cannot get intro;
//   - D2: a proposer with MessageMode=none does not block the card for an approver
//     with trigger.create.
func TestRuleProposalProjectDecisionsView_IntroVisibilityAndD2MessageMode(t *testing.T) {
	f, epID := setupRuleProposalAnswerContractFixture(t)
	ctx := context.Background()

	// Set proposing agentA's MessageMode to "none" (restrictive) before proposing.
	f.agentA.MessageMode = store.MessageModeNone
	require.NoError(t, f.store.UpdateAgent(ctx, f.agentA))

	sub := submitCreateRuleProposalForContract(t, f, epID, "d2-and-intro-trigger")
	rpChatKey := ruleProposalChatKey(f.projectID)

	// 1. Authorized reader (owner, holds trigger.create) sees the card with:
	//    - conversationAvailable == false
	//    - intro present (contains proposal digest and trigger name)
	//    - canAnswer == true, waitingOnYou == true (D2: MessageMode=none does not block)
	ownerRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/decisions?tab=pending", nil)
	require.Equal(t, http.StatusOK, ownerRec.Code, ownerRec.Body.String())

	var ownerResp ProjectPendingDecisionsResponse
	require.NoError(t, json.Unmarshal(ownerRec.Body.Bytes(), &ownerResp))
	var ownerRaw struct {
		Prompts []struct {
			ChatKey string `json:"chatKey"`
			Intro   string `json:"intro"`
		} `json:"prompts"`
	}
	require.NoError(t, json.Unmarshal(ownerRec.Body.Bytes(), &ownerRaw))

	var found *ProjectDecisionPromptView
	var foundIntro string
	for i := range ownerResp.Prompts {
		if ownerResp.Prompts[i].ChatKey == rpChatKey {
			found = &ownerResp.Prompts[i]
			if i < len(ownerRaw.Prompts) {
				foundIntro = ownerRaw.Prompts[i].Intro
			}
			break
		}
	}
	require.NotNil(t, found, "authorized reader must see rule-proposal prompt in project decisions")
	assert.False(t, found.ConversationAvailable, "rule-proposals synthetic channel must have conversationAvailable=false")
	assert.NotEmpty(t, foundIntro, "authorized reader must receive stored card intro text")
	assert.Equal(t, foundIntro, found.Intro, "typed ProjectDecisionPromptView.Intro must match wire intro")
	assert.Contains(t, foundIntro, sub.Proposal.ContentDigest, "intro must contain proposal content digest")
	assert.Contains(t, foundIntro, "d2-and-intro-trigger", "intro must contain stored proposal payload")
	assert.True(t, found.CanAnswer, "D2: MessageMode=none on proposer must not disable approval card")
	assert.True(t, found.WaitingOnYou, "D2: MessageMode=none on proposer must keep card waitingOnYou=true")
	assert.Empty(t, found.DisabledReason, "D2: disabledReason must be empty")
	assert.NotEqual(t, WaitingReasonMessageDenied, found.WaitingReasons[sub.DecisionRef], "D2: must not set message_denied")

	// 2. Unauthorized reader (project viewer: lacks trigger.create):
	//    - Cannot read the chat card via GET /api/v1/decisions/{rowId} (404)
	//    - Cannot get the rule-proposal prompt or its intro via project decisions.
	decGetReq := rpAuthoredRequest(t, f.viewerAuth, http.MethodGet, "/api/v1/decisions/"+sub.DecisionRef, nil)
	decGetRec := httptest.NewRecorder()
	f.srv.handleDecisionRoutes(decGetRec, decGetReq)
	require.Equal(t, http.StatusNotFound, decGetRec.Code, "viewer without trigger.create must not read chat card")

	viewerRec := oracleProposalRequest(t, f.srv, f.viewerAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/decisions?tab=pending", nil)
	require.Equal(t, http.StatusOK, viewerRec.Code, viewerRec.Body.String())
	assert.NotContains(t, viewerRec.Body.String(), sub.Proposal.ContentDigest, "caller who cannot read chat card must not receive intro digest")
	assert.NotContains(t, viewerRec.Body.String(), "d2-and-intro-trigger", "caller who cannot read chat card must not receive intro payload")

	var viewerResp ProjectPendingDecisionsResponse
	require.NoError(t, json.Unmarshal(viewerRec.Body.Bytes(), &viewerResp))
	for _, p := range viewerResp.Prompts {
		assert.NotEqual(t, rpChatKey, p.ChatKey, "caller without trigger.create must not see rule-proposals prompt")
	}
}

// TestRuleProposalDecisionAnswer_VerbPermissionEnforcedServerSide verifies that
// a user holding trigger.create only (without trigger.update) receives 403 when
// approving an update proposal via POST /api/v1/decisions/{rowId}/answer.
func TestRuleProposalDecisionAnswer_VerbPermissionEnforcedServerSide(t *testing.T) {
	f, _ := setupRuleProposalAnswerContractFixture(t)
	ctx := context.Background()

	// Create a target trigger held by agentA (keep_direct self-target) so agentA
	// can submit an update proposal for it.
	agentEpID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "verb-perm-agent-ep")
	createRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:        "verb-perm-target",
			Description: "original",
			Source:      TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: agentEpID},
			Match:       &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action:      TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "orig"},
		})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	tr, err := f.store.GetTriggerByName(ctx, f.projectID, "verb-perm-target")
	require.NoError(t, err)

	// Agent A submits an update proposal.
	newDesc := "should-not-apply"
	subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
		UpdateTriggerRequest{Description: &newDesc})
	require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
	var sub RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &sub))
	require.NotEmpty(t, sub.DecisionRef)

	// Create a session user with trigger.create (and project.read/trigger.read)
	// ONLY — explicitly NO trigger.update.
	createOnlyUser := &store.User{
		ID:          tid("rp-create-only"),
		Email:       "create-only@rp.example.com",
		DisplayName: "Create Only",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateUser(ctx, createOnlyUser))
	rd, err := f.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "rp-trigger-create-only",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "trigger.create", "trigger.read"},
	})
	require.NoError(t, err)
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      createOnlyUser.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projectID,
		CreatedBy:        f.owner.ID,
		CreatedAt:        time.Now().UTC(),
	})
	require.NoError(t, err)
	createOnlyAuth := NewAuthenticatedUser(createOnlyUser.ID, createOnlyUser.Email, createOnlyUser.DisplayName, createOnlyUser.Role, "session")

	// Attempting to approve the update proposal via the decision card must 403.
	ansRec := postDecisionAnswer(t, f, createOnlyAuth, sub.DecisionRef, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceApprove,
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusForbidden, ansRec.Code, "trigger.create-only approving update proposal must return 403: %s", ansRec.Body.String())

	// Proposal must still be pending and trigger unchanged.
	prop, err := f.store.GetRuleProposal(ctx, sub.Proposal.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusPending, prop.Status)
	trAfter, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, "original", trAfter.Description)
}

// TestRuleProposalProjectDecisionsView_NonRuleProposalNeverGetsIntro verifies
// that decision prompts on non-rule-proposal chat keys (e.g. DMs) never gain
// an intro field from the rule-proposal intro path.
func TestRuleProposalProjectDecisionsView_NonRuleProposalNeverGetsIntro(t *testing.T) {
	f, _ := setupRuleProposalAnswerContractFixture(t)
	ctx := context.Background()

	dmKey, err := messages.DMConversationKey("agent", f.agentA.ID, "user", f.owner.ID)
	require.NoError(t, err)
	const secretDMIntro = "private-dm-intro-must-not-appear-on-project-decisions"
	dmMsg := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     f.projectID,
		Sender:        "agent:" + f.agentA.Slug,
		SenderID:      f.agentA.ID,
		Recipient:     "user:" + f.owner.ID,
		Msg:           secretDMIntro,
		Type:          messages.TypeDecisionPrompt,
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     time.Now().UTC(),
	}
	dmDecs, err := messages.NormalizeDecisions("decisions", []messages.DecisionInput{{
		ID:       "dm-choice",
		Question: "Continue deploy?",
		Choices: []messages.ChoiceInput{
			{ID: "yes", Label: "Yes"},
			{ID: "no", Label: "No"},
		},
	}})
	require.NoError(t, err)
	_, err = f.store.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message:        dmMsg,
		ChatKey:        dmKey,
		Intro:          secretDMIntro,
		AskerAgentID:   f.agentA.ID,
		AskerAgentName: f.agentA.Slug,
		Decisions:      dmDecs,
	})
	require.NoError(t, err)

	rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodGet,
		"/api/v1/projects/"+f.projectID+"/decisions?tab=pending", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), secretDMIntro, "non-rule-proposal prompt must never expose intro")

	var resp ProjectPendingDecisionsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	var foundDM *ProjectDecisionPromptView
	for i := range resp.Prompts {
		if resp.Prompts[i].ChatKey == dmKey {
			foundDM = &resp.Prompts[i]
			break
		}
	}
	require.NotNil(t, foundDM, "DM prompt must appear in owner's project decisions")
	assert.Empty(t, foundDM.Intro, "non-rule-proposal prompt must have empty Intro")
}

// TestRuleProposalProjectDecisionsView_IntroReCheckGateEnforced verifies that
// buildProjectDecisionPromptViews enforces the ruleProposalsEnabled +
// trigger.create read check directly, not solely relying on scope.readable
// admission (kills mutant g).
func TestRuleProposalProjectDecisionsView_IntroReCheckGateEnforced(t *testing.T) {
	f, epID := setupRuleProposalAnswerContractFixture(t)
	ctx := context.Background()

	sub := submitCreateRuleProposalForContract(t, f, epID, "intro-recheck-trigger")
	rpChatKey := ruleProposalChatKey(f.projectID)

	openPrompts, err := f.store.ListOpenPrompts(ctx, []string{f.projectID}, []string{rpChatKey})
	require.NoError(t, err)
	require.Len(t, openPrompts, 1)

	proj, err := f.store.GetProject(ctx, f.projectID)
	require.NoError(t, err)
	forgedSet := &decisionScopeSet{
		projectReadableScope: &projectReadableScope{
			project:               proj,
			chatKeys:              []string{rpChatKey},
			conversationLabel:     map[string]string{rpChatKey: "Rule proposals"},
			conversationAvailable: map[string]bool{rpChatKey: false},
			userCanPost:           map[string]bool{rpChatKey: true},
			agentNames:            map[string]string{f.agentA.ID: f.agentA.Slug},
		},
		projectIDs: []string{f.projectID},
		projects:   map[string]*store.Project{f.projectID: proj},
		readable:   map[string]bool{rpChatKey: true},
		keyProject: map[string]string{rpChatKey: f.projectID},
	}
	page := []classifiedOpenPrompt{{raw: openPrompts[0], promptAvail: true}}

	// Viewer lacks trigger.create: even with readable[rpChatKey]=true in the
	// scope set, buildProjectDecisionPromptViews must NOT populate Intro.
	viewerCtx := rpAuthoredRequest(t, f.viewerAuth, http.MethodGet, "/api/v1/projects/"+f.projectID+"/decisions", nil).Context()
	viewerViews := f.srv.buildProjectDecisionPromptViews(viewerCtx, forgedSet, page)
	require.Len(t, viewerViews, 1)
	assert.Empty(t, viewerViews[0].Intro, "caller without trigger.create must not receive Intro even if scope.readable is true")

	// Control: owner with trigger.create receives Intro.
	ownerCtx := rpAuthoredRequest(t, f.ownerAuth, http.MethodGet, "/api/v1/projects/"+f.projectID+"/decisions", nil).Context()
	ownerViews := f.srv.buildProjectDecisionPromptViews(ownerCtx, forgedSet, page)
	require.Len(t, ownerViews, 1)
	assert.Contains(t, ownerViews[0].Intro, sub.Proposal.ContentDigest)
}

// TestRuleProposalDecisionAnswer_InvalidRule400PassThrough verifies that a 400
// invalid_rule error from approveRuleProposalCore passes through POST
// /api/v1/decisions/{rowId}/answer unchanged (status and body) while leaving
// both proposal and decision row pending.
func TestRuleProposalDecisionAnswer_InvalidRule400PassThrough(t *testing.T) {
	f, epID := setupRuleProposalAnswerContractFixture(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Microsecond)
	mkInvalidProposal := func(name string) (*store.RuleProposal, string) {
		propID := api.NewUUID()
		payload := CreateTriggerRequest{
			Name:   name,
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match: &TriggerMatchSpec{
				Types:   []string{"webhook.received"},
				Dialect: "system_one",
				Expr:    `event.message.body == "hi"`,
			},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
		}
		rawBytes, err := json.Marshal(payload)
		require.NoError(t, err)
		intro := "Invalid rule proposal " + name
		msg := &store.Message{
			ID:            api.NewUUID(),
			ProjectID:     f.projectID,
			Sender:        "agent:" + f.agentA.Slug,
			SenderID:      f.agentA.ID,
			Recipient:     "project:" + f.projectID,
			Msg:           intro,
			Type:          messages.TypeDecisionPrompt,
			DispatchState: store.MessageDispatchDispatched,
			CreatedAt:     now,
		}
		decs, err := messages.NormalizeDecisions("decisions", []messages.DecisionInput{{
			ID:       ruleProposalDecisionKey(propID),
			Question: "Approve create proposal for trigger?",
			Choices: []messages.ChoiceInput{
				{ID: ruleProposalChoiceApprove, Label: "Approve"},
				{ID: ruleProposalChoiceReject, Label: "Reject"},
			},
		}})
		require.NoError(t, err)
		dpRes, err := f.store.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
			Message:        msg,
			ChatKey:        ruleProposalChatKey(f.projectID),
			Intro:          intro,
			AskerAgentID:   f.agentA.ID,
			AskerAgentName: f.agentA.Slug,
			Decisions:      decs,
		})
		require.NoError(t, err)
		rowID := dpRes.Decisions[0].RowID
		prop := &store.RuleProposal{
			ID:                    propID,
			ProjectID:             f.projectID,
			Consumer:              store.RuleProposalConsumerTrigger,
			Verb:                  store.RuleProposalVerbCreate,
			ProposerPrincipalKind: store.DelegationPrincipalAgent,
			ProposerPrincipalID:   f.agentA.ID,
			Content:               string(rawBytes),
			ContentDigest:         store.ComputeRuleProposalDigest(rawBytes),
			Status:                store.RuleProposalStatusPending,
			DecisionRef:           &rowID,
			CreatedAt:             now,
			ExpiresAt:             now.Add(24 * time.Hour),
		}
		require.NoError(t, f.store.CreateRuleProposal(ctx, prop))
		return prop, rowID
	}

	propDirect, _ := mkInvalidProposal("invalid-rule-direct")
	directRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+propDirect.ID+"/approve",
		ApproveRuleProposalRequest{ContentDigest: propDirect.ContentDigest})
	require.Equal(t, http.StatusBadRequest, directRec.Code, directRec.Body.String())

	propCard, cardRowID := mkInvalidProposal("invalid-rule-card")
	cardRec := postDecisionAnswer(t, f, f.ownerAuth, cardRowID, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceApprove,
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusBadRequest, cardRec.Code, cardRec.Body.String())
	assert.Equal(t, directRec.Body.String(), cardRec.Body.String(), "400 invalid_rule body must pass through unchanged")

	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(cardRec.Body.Bytes(), &errResp))
	assert.Equal(t, "invalid_rule", errResp.Error.Code)

	propAfter, err := f.store.GetRuleProposal(ctx, propCard.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusPending, propAfter.Status)
	decAfter, err := f.store.GetDecision(ctx, cardRowID)
	require.NoError(t, err)
	assert.Equal(t, store.DecisionStatusPending, decAfter.Status)
}

type rpSSEStreamRecorder struct {
	mu      sync.Mutex
	header  http.Header
	body    bytes.Buffer
	code    int
	flushed bool
}

func newRPSSEStreamRecorder() *rpSSEStreamRecorder {
	return &rpSSEStreamRecorder{header: http.Header{}}
}

func (r *rpSSEStreamRecorder) Header() http.Header { return r.header }

func (r *rpSSEStreamRecorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.code == 0 {
		r.code = code
	}
}

func (r *rpSSEStreamRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.body.Write(p)
}

func (r *rpSSEStreamRecorder) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.code == 0 {
		r.code = http.StatusOK
	}
	r.flushed = true
}

func (r *rpSSEStreamRecorder) isFlushed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flushed
}

func (r *rpSSEStreamRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.String()
}

type rpSSEStream struct {
	rec    *rpSSEStreamRecorder
	done   chan struct{}
	cancel context.CancelFunc
}

func (s *rpSSEStream) closed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func openRPSSEStream(t *testing.T, ws *WebServer, userID, subject string) *rpSSEStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &rpSSEStream{rec: newRPSSEStreamRecorder(), done: make(chan struct{}), cancel: cancel}
	t.Cleanup(func() { cancel(); <-s.done })
	go func() {
		defer close(s.done)
		ws.handleSSE(s.rec, sseAgentRequest(ctx, userID, "user", subject))
	}()
	require.Eventually(t, func() bool { return s.rec.isFlushed() || s.closed() }, 5*time.Second, 10*time.Millisecond)
	require.False(t, s.closed(), "SSE stream was refused: %s", s.rec.String())
	return s
}

func parseSSEDecisionUpdatedFrames(t *testing.T, raw string) []struct {
	Subject string `json:"subject"`
	Data    struct {
		ThreadID  string       `json:"threadId"`
		MessageID string       `json:"messageId"`
		Decision  DecisionView `json:"decision"`
	} `json:"data"`
} {
	t.Helper()
	var out []struct {
		Subject string `json:"subject"`
		Data    struct {
			ThreadID  string       `json:"threadId"`
			MessageID string       `json:"messageId"`
			Decision  DecisionView `json:"decision"`
		} `json:"data"`
	}
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(line, "data: {") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var frame struct {
			Subject string `json:"subject"`
			Data    struct {
				ThreadID  string       `json:"threadId"`
				MessageID string       `json:"messageId"`
				Decision  DecisionView `json:"decision"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(payload), &frame); err != nil {
			continue
		}
		if strings.HasSuffix(frame.Subject, ".chat.decision.updated") {
			out = append(out, frame)
		}
	}
	return out
}

// TestRuleProposalSSE_DecisionUpdatedFilteredByRuleProposalReadAccess verifies
// that on project.<pid>.chat.decision.updated:
//   - a project-viewer SSE stream receives nothing on rule-proposal creation,
//     approve, reject, withdraw, or expiry;
//   - a trigger.create holder receives one pending event on creation and one
//     withdrawn event per closure;
//   - non-rule-proposal decision events are delivered unchanged to both;
//   - unparseable payloads and mismatched project threadIds fail closed.
func TestRuleProposalSSE_DecisionUpdatedFilteredByRuleProposalReadAccess(t *testing.T) {
	f, epID := setupRuleProposalAnswerContractFixture(t)
	ctx := context.Background()

	ws := &WebServer{
		store:        f.store,
		events:       f.srv.events,
		authzService: f.srv.authzService,
	}
	ws.SetAccessSettingsProvider(f.srv)

	subject := "project." + f.projectID + ".chat.decision.updated"
	viewerStream := openRPSSEStream(t, ws, f.viewer.ID, subject)
	ownerStream := openRPSSEStream(t, ws, f.owner.ID, subject)

	// 1. Approve closure.
	subApprove := submitCreateRuleProposalForContract(t, f, epID, "sse-approve-trigger")
	appRec := postDecisionAnswer(t, f, f.ownerAuth, subApprove.DecisionRef, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceApprove,
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusOK, appRec.Code, appRec.Body.String())

	// 2. Reject closure.
	subReject := submitCreateRuleProposalForContract(t, f, epID, "sse-reject-trigger")
	rejRec := postDecisionAnswer(t, f, f.ownerAuth, subReject.DecisionRef, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceReject,
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusOK, rejRec.Code, rejRec.Body.String())

	// 3. Withdraw closure.
	subWithdraw := submitCreateRuleProposalForContract(t, f, epID, "sse-withdraw-trigger")
	wdRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/rule-proposals/"+subWithdraw.Proposal.ID+"/withdraw", nil)
	require.Equal(t, http.StatusOK, wdRec.Code, wdRec.Body.String())

	// 4. Expiry closure.
	subExpire := submitCreateRuleProposalForContract(t, f, epID, "sse-expire-trigger")
	swept, err := f.srv.sweepExpiredRuleProposals(ctx, time.Now().UTC().Add(100*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, swept)

	// 5. Non-rule-proposal decision event on the same project subject (sentinel).
	nonRPKey := "non-rp-sentinel-key"
	f.srv.publishActionUpdated("decision", f.projectID, "msg-non-rp", "topic:general", DecisionView{
		RowID:  "row-non-rp",
		Key:    nonRPKey,
		Status: store.DecisionStatusDecided,
	})

	require.Eventually(t, func() bool {
		return strings.Contains(ownerStream.rec.String(), nonRPKey) &&
			strings.Contains(viewerStream.rec.String(), nonRPKey)
	}, 5*time.Second, 10*time.Millisecond)

	// Owner receives 1 pending event on creation + 1 withdrawn event per closure + 1 non-RP event.
	ownerFrames := parseSSEDecisionUpdatedFrames(t, ownerStream.rec.String())
	rpPendingCounts := map[string]int{}
	rpWithdrawnCounts := map[string]int{}
	rpOtherCounts := map[string]int{}
	nonRPCount := 0
	for _, fr := range ownerFrames {
		if _, isRP := isRuleProposalChatKey(fr.Data.ThreadID); isRP {
			switch fr.Data.Decision.Status {
			case store.DecisionStatusPending:
				rpPendingCounts[fr.Data.Decision.RowID]++
			case store.DecisionStatusWithdrawn:
				rpWithdrawnCounts[fr.Data.Decision.RowID]++
			default:
				rpOtherCounts[fr.Data.Decision.RowID]++
			}
		} else if fr.Data.Decision.Key == nonRPKey {
			nonRPCount++
		}
	}
	assert.Equal(t, 1, nonRPCount, "owner must receive the non-RP decision event")
	assert.Empty(t, rpOtherCounts, "unexpected rule-proposal decision status on SSE")
	for label, rowID := range map[string]string{
		"approve":  subApprove.DecisionRef,
		"reject":   subReject.DecisionRef,
		"withdraw": subWithdraw.DecisionRef,
		"expiry":   subExpire.DecisionRef,
	} {
		assert.Equal(t, 1, rpPendingCounts[rowID], "owner must receive exactly one pending SSE event on %s creation", label)
		assert.Equal(t, 1, rpWithdrawnCounts[rowID], "owner must receive exactly one withdrawn SSE event on %s closure", label)
	}
	assert.Len(t, rpPendingCounts, 4, "owner must receive exactly 4 distinct RP creation events")
	assert.Len(t, rpWithdrawnCounts, 4, "owner must receive exactly 4 distinct RP closure events")

	// Project-viewer receives 0 RP closure events and 1 non-RP event.
	viewerFrames := parseSSEDecisionUpdatedFrames(t, viewerStream.rec.String())
	viewerNonRPCount := 0
	for _, fr := range viewerFrames {
		_, isRP := isRuleProposalChatKey(fr.Data.ThreadID)
		assert.False(t, isRP, "project-viewer must not receive rule-proposal decision.updated events (got row=%s)", fr.Data.Decision.RowID)
		if fr.Data.Decision.Key == nonRPKey {
			viewerNonRPCount++
		}
	}
	assert.Equal(t, 1, viewerNonRPCount, "project-viewer must still receive non-RP decision events")

	// Fail closed on unparseable payload and mismatched project threadId.
	ownerViewer := ws.newSSEMessageViewer(sseAgentRequest(ctx, f.owner.ID, "user", subject))
	assert.False(t, ownerViewer.visible(Event{Subject: subject, Data: []byte("{not-json")}),
		"unparseable payload on chat.decision.updated must fail closed")
	assert.False(t, ownerViewer.visible(Event{
		Subject: subject,
		Data:    []byte(`{"threadId":"rule-proposals:other-project"}`),
	}), "mismatched rule-proposal project threadId must fail closed")
}

// TestRuleProposalSSE_MembershipRevocationMidStreamStopsDelivery verifies that
// revoking trigger.create mid-stream (while retaining project.read so the SSE
// stream remains open) clears the viewer's cached rule-proposal decision on
// membershipCh and stops subsequent rule-proposal event delivery.
func TestRuleProposalSSE_MembershipRevocationMidStreamStopsDelivery(t *testing.T) {
	f, epID := setupRuleProposalAnswerContractFixture(t)
	ctx := context.Background()

	ws := &WebServer{
		store:        f.store,
		events:       f.srv.events,
		authzService: f.srv.authzService,
	}
	ws.SetAccessSettingsProvider(f.srv)

	subject := "project." + f.projectID + ".chat.decision.updated"
	// f.admin starts with ProjectRoleAdmin (holds project.read + trigger.create).
	adminStream := openRPSSEStream(t, ws, f.admin.ID, subject)

	// 1. First RP closure populates viewer.rpAllowed[projectID] = true.
	subBefore := submitCreateRuleProposalForContract(t, f, epID, "sse-revoke-before")
	rec1 := postDecisionAnswer(t, f, f.ownerAuth, subBefore.DecisionRef, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceApprove,
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	require.Eventually(t, func() bool {
		return strings.Contains(adminStream.rec.String(), subBefore.DecisionRef)
	}, 5*time.Second, 10*time.Millisecond, "admin must receive RP closure before revocation")

	// 2. Downgrade f.admin to ProjectRoleViewer (keeps project.read so stream
	// stays open, loses trigger.create) and publish membership changed.
	require.NoError(t, f.store.DeleteRoleBinding(ctx, f.adminBindingID))
	viewerRole, err := f.store.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: viewerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      f.admin.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projectID,
		CreatedBy:        f.owner.ID,
		CreatedAt:        time.Now().UTC(),
	})
	require.NoError(t, err)
	f.srv.publishMembershipChanged(f.admin.ID, f.projectID)

	// 3. Second RP closure + non-RP sentinel after revocation.
	subAfter := submitCreateRuleProposalForContract(t, f, epID, "sse-revoke-after")
	rec2 := postDecisionAnswer(t, f, f.ownerAuth, subAfter.DecisionRef, DecisionAnswerRequest{
		ChoiceID: ruleProposalChoiceApprove,
		Surface:  store.DecisionSurfaceDecisionsPage,
	})
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())

	sentinelKey := "post-revoke-sentinel"
	f.srv.publishActionUpdated("decision", f.projectID, "msg-post-revoke", "topic:general", DecisionView{
		RowID:  "row-post-revoke",
		Key:    sentinelKey,
		Status: store.DecisionStatusDecided,
	})

	require.Eventually(t, func() bool {
		return strings.Contains(adminStream.rec.String(), sentinelKey)
	}, 5*time.Second, 10*time.Millisecond, "downgraded viewer stream must remain open and receive non-RP sentinel")
	assert.False(t, adminStream.closed(), "stream must remain open while project.read is still held")
	assert.NotContains(t, adminStream.rec.String(), subAfter.DecisionRef,
		"after trigger.create revocation and membershipCh notification, RP closure must not be delivered")
}

// TestWriteRuleProposalDecisionAnswerResponse_Unparseable409PassThrough verifies
// that a 409 response whose body is not valid JSON passes through verbatim
// (status, headers, and raw body) without invoking currentDecisionView.
func TestWriteRuleProposalDecisionAnswerResponse_Unparseable409PassThrough(t *testing.T) {
	rec := newBufferedResponseWriter()
	rec.Header().Set("Content-Type", "text/plain; charset=utf-8")
	rec.Header().Set("X-Custom-Header", "keep-me")
	rec.WriteHeader(http.StatusConflict)
	rawBody := "not valid json: conflict upstream"
	_, err := rec.Write([]byte(rawBody))
	require.NoError(t, err)

	out := httptest.NewRecorder()
	// A nil *Server proves currentDecisionView / s.store is never consulted on
	// an unparseable 409 body; it falls through verbatim.
	var srv *Server
	srv.writeRuleProposalDecisionAnswerResponse(out, context.Background(), &store.Decision{ID: "unused"}, rec)

	assert.Equal(t, http.StatusConflict, out.Code)
	assert.Equal(t, "text/plain; charset=utf-8", out.Header().Get("Content-Type"))
	assert.Equal(t, "keep-me", out.Header().Get("X-Custom-Header"))
	assert.Equal(t, rawBody, out.Body.String())
}
