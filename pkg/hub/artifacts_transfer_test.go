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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setArtifactsTransferExperiment(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.ArtifactsTransfer {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.Equal(t, on, srv.experimentEnabled(experiments.ArtifactsTransfer))
}

// TestArtifactTransferRoutes verifies POST /api/v1/artifacts/{id}/transfer and
// GET /api/v1/artifacts/{id}/transfer-targets end-to-end through the real Hub
// authorization stack:
//   - session-only credential enforcement (UAT refused, CLI login Bearer JWT admitted);
//   - RBAC caller roles (delegator, project-owner, super-admin, project-admin,
//     hub-admin, member, agent);
//   - live vs deleted owner rules;
//   - real eligibleTransferTarget and TransferTargets filtering for all five
//     refused target classes (not_controlled, other_project, deleted, held,
//     reincarnating, and no_root) with byte-identical 403 bodies, while
//     admitting suspended caller-controlled targets in the same project;
//   - sponsor_ref re-recording, ownerDeleted clearing, and post-transfer publish.
func TestArtifactTransferRoutes(t *testing.T) {
	f := newReviewGrantFixture(t)
	st, blobs := enableArtifactsForTest(t, f.srv)
	ctx := context.Background()

	setArtifactsTransferExperiment(t, f.srv, true)

	superID := tid("tr-super")
	hubAdminID := tid("tr-hub-admin")
	createRS3SuperAdmin(t, f.s, superID)
	createRS3HubAdmin(t, f.s, hubAdminID)

	// Give f.delegator membership in f.other so an agent in f.other has a valid
	// delegation chain there and is refused ONLY by the same-project guard.
	bindProjectRole(t, f.s, f.other, f.delegator, store.ProjectRoleMember)

	// Helper to create an agent in projectID with an active delegation edge from ownerUserID.
	newDelegatedAgent := func(name, projectID, ownerUserID string, phase state.Phase) *store.Agent {
		t.Helper()
		id := tid("tr-agent-" + name)
		createDCAgent(t, f.s, id, projectID, ownerUserID, AgentRoleFull)
		a, err := f.s.GetAgent(ctx, id)
		require.NoError(t, err)
		if phase != "" && a.Phase != string(phase) {
			a.Phase = string(phase)
			require.NoError(t, f.s.UpdateAgent(ctx, a))
			require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: string(phase)}))
		}
		require.NoError(t, f.s.CreateDelegationEdge(ctx, &store.DelegationEdge{
			DelegatorType:       store.DelegationPrincipalUser,
			DelegatorID:         ownerUserID,
			DelegateType:        store.DelegationPrincipalAgent,
			DelegateID:          id,
			ScopeType:           store.RoleScopeProject,
			ScopeID:             projectID,
			Role:                string(AgentRoleFull),
			Active:              true,
			AuthorityProvenance: recordedProv(store.DelegationPrincipalUser, ownerUserID, store.SourceCredentialSession),
			EffectCeiling:       store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		}))
		return a
	}

	// Eligible target owned by f.delegator (suspended is allowed).
	targetAgent := newDelegatedAgent("target-deleg", f.home, f.delegator, state.PhaseSuspended)
	// Live target owned by f.owner (not controlled by f.delegator).
	ownerAgent := newDelegatedAgent("target-owner", f.home, f.owner, state.PhaseRunning)
	// Caller-controlled agent in another project (f.other).
	otherProjectAgent := newDelegatedAgent("target-other-proj", f.other, f.delegator, state.PhaseRunning)
	// Caller-controlled agent in f.home that is soft-deleted.
	deletedTargetAgent := newDelegatedAgent("target-deleted", f.home, f.delegator, state.PhaseRunning)
	require.NoError(t, f.s.DeleteAgent(ctx, deletedTargetAgent.ID))
	// Caller-controlled agent in f.home with an active hold (agentStanding refusal).
	heldTargetAgent := newDelegatedAgent("target-held", f.home, f.delegator, state.PhaseRunning)
	_, err := f.s.CreateAgentHolds(ctx, []*store.AgentHold{{
		AgentID:           heldTargetAgent.ID,
		ProjectID:         f.home,
		Cause:             store.AgentHoldCauseOwnerAccessEnded,
		RootPrincipalType: store.AgentHoldRootUser,
		RootPrincipalID:   f.delegator,
		Trigger:           store.MembershipLossTriggerMemberRemove,
		ActorKind:         "system",
		ActorID:           "hub",
		CorrelationID:     "test-transfer-hold",
	}})
	require.NoError(t, err)
	// Caller-controlled agent in f.home with reincarnation in flight.
	reincarnatingAgent := newDelegatedAgent("target-reincarnating", f.home, f.delegator, state.PhaseRunning)
	reincarnatingAgent.ReincarnationState = store.ReincarnationStatePending
	require.NoError(t, f.s.UpdateAgent(ctx, reincarnatingAgent))
	// Caller-controlled agent in f.home with no delegation edge (no root): f.noEdge.

	// Create an artifact owned by f.agent with SponsorRef = f.delegator.
	id := reviewGrantArtifact(t, f, st, blobs)
	_, err = st.SetAgentSponsor(ctx, f.agent.ID, f.delegator)
	require.NoError(t, err)

	transferPath := "/api/v1/artifacts/" + id + "/transfer"
	targetsPath := "/api/v1/artifacts/" + id + "/transfer-targets"

	// Helper attaching both Identity and derived CredentialContext (as
	// UnifiedAuthMiddleware does on real HTTP requests).
	doReq := func(ident Identity, method, path string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		reqCtx := contextWithIdentity(req.Context(), ident)
		reqCtx = contextWithCredentialContext(reqCtx, credentialContextForIdentity(ident))
		req = req.WithContext(reqCtx)
		rec := httptest.NewRecorder()
		f.srv.mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Q1 verification: UAT (ScopedUserIdentity) is refused with session-only 403,
	// while a real Bearer user session JWT (as issued by `scion hub auth login`)
	// authenticates as AuthenticatedUser + CredentialKindInteractive and passes.
	delegUser := NewAuthenticatedUser(f.delegator, "rg-delegator@test.com", "delegator", "member", "api")
	uat := artifactTestUAT(t, delegUser, f.home, "artifact:read", "artifact:manage", "artifact:steward")
	recUAT := doReq(uat, http.MethodPost, transferPath,
		[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, targetAgent.ID, f.agent.ID)))
	assert.Equal(t, http.StatusForbidden, recUAT.Code)
	assert.Contains(t, recUAT.Body.String(), "session_required")

	delegStoreUser, err := f.s.GetUser(ctx, f.delegator)
	require.NoError(t, err)
	cliJWT, _, _, err := f.srv.userTokenService.GenerateTokenPair(
		delegStoreUser.ID, delegStoreUser.Email, delegStoreUser.DisplayName, delegStoreUser.Role, ClientTypeCLI)
	require.NoError(t, err)
	cliReq := httptest.NewRequest(http.MethodGet, targetsPath, nil)
	cliReq.Header.Set("Authorization", "Bearer "+cliJWT)
	cliRec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(cliRec, cliReq)
	require.Equal(t, http.StatusOK, cliRec.Code, "CLI session JWT must pass session-only gate: %s", cliRec.Body.String())

	// 2. Caller authorization checks: hub-admin (404), project-admin (403),
	// plain project member (403), agent caller (403).
	recHubAdmin := doReq(f.user(hubAdminID), http.MethodPost, transferPath,
		[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, targetAgent.ID, f.agent.ID)))
	assert.Equal(t, http.StatusNotFound, recHubAdmin.Code)

	for _, tc := range []struct {
		name  string
		ident Identity
	}{
		{"project-admin", f.user(f.admin)},
		{"project-member", f.user(f.member)},
		{"non-owning-agent", artifactTestAgent(f.sibling.ID, f.home, ScopesForRole(AgentRoleFull)...)},
	} {
		rec := doReq(tc.ident, http.MethodPost, transferPath,
			[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, targetAgent.ID, f.agent.ID)))
		assert.Equal(t, http.StatusForbidden, rec.Code, tc.name)
		assert.Contains(t, rec.Body.String(), "transfer_not_allowed", tc.name)
	}
	// Owning agent cannot transfer to a user-created target it did not create.
	recOwnerNotChild := doReq(artifactTestAgent(f.agent.ID, f.home, ScopesForRole(AgentRoleFull)...), http.MethodPost, transferPath,
		[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, targetAgent.ID, f.agent.ID)))
	assert.Equal(t, http.StatusForbidden, recOwnerNotChild.Code, "owning-agent to non-child target")
	assert.Contains(t, recOwnerNotChild.Body.String(), "target_ineligible")

	// 3. Live-owner rule: project-owner and super-admin cannot transfer while
	// f.agent is live because they do not control f.agent.
	for _, tc := range []struct {
		name string
		uid  string
	}{
		{"project-owner", f.owner},
		{"super-admin", superID},
	} {
		rec := doReq(f.user(tc.uid), http.MethodPost, transferPath,
			[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, ownerAgent.ID, f.agent.ID)))
		assert.Equal(t, http.StatusForbidden, rec.Code, tc.name)
		assert.Contains(t, rec.Body.String(), "owner_live", tc.name)
	}

	// 4. GET transfer-targets for delegator: includes suspended targetAgent,
	// excludes current owner and every ineligible target class.
	recTargets := doReq(f.user(f.delegator), http.MethodGet, targetsPath, nil)
	require.Equal(t, http.StatusOK, recTargets.Code, recTargets.Body.String())
	var targetsResp artifacts.TransferTargetsResponse
	require.NoError(t, json.Unmarshal(recTargets.Body.Bytes(), &targetsResp))
	var targetIDs []string
	for _, c := range targetsResp.Agents {
		targetIDs = append(targetIDs, c.ID)
	}
	assert.Contains(t, targetIDs, targetAgent.ID)
	assert.NotContains(t, targetIDs, f.agent.ID, "current owner omitted")
	assert.NotContains(t, targetIDs, ownerAgent.ID, "uncontrolled agent omitted")
	assert.NotContains(t, targetIDs, otherProjectAgent.ID, "other-project agent omitted")
	assert.NotContains(t, targetIDs, deletedTargetAgent.ID, "deleted agent omitted")
	assert.NotContains(t, targetIDs, heldTargetAgent.ID, "held agent omitted")
	assert.NotContains(t, targetIDs, reincarnatingAgent.ID, "reincarnating agent omitted")
	assert.NotContains(t, targetIDs, f.noEdge.ID, "no-root agent omitted")

	// 5. Real hub eligibleTransferTarget (S4): every ineligible target class
	// returns 403 target_ineligible with a byte-identical response body, and
	// each is refused by the exact check it names.
	trHost := newArtifactHost(f.srv)
	delegCtx := contextWithIdentity(ctx, f.user(f.delegator))
	delegCtx = contextWithCredentialContext(delegCtx, credentialContextForIdentity(f.user(f.delegator)))
	ineligibleCases := []struct {
		name       string
		agentID    string
		wantReason string
	}{
		{"not_controlled", ownerAgent.ID, artifacts.TargetReasonNotControlled},
		{"other_project", otherProjectAgent.ID, artifacts.TargetReasonOtherProject},
		{"deleted", deletedTargetAgent.ID, artifacts.TargetReasonNotFound},
		{"held", heldTargetAgent.ID, artifacts.TargetReasonStanding},
		{"reincarnating", reincarnatingAgent.ID, artifacts.TargetReasonStanding},
		{"no_root", f.noEdge.ID, artifacts.TargetReasonNoRoot},
	}
	var wantBody string
	for _, tc := range ineligibleCases {
		_, ok, reason, err := trHost.TransferTarget(delegCtx, tc.agentID, f.home)
		require.NoError(t, err, "TransferTarget %s", tc.name)
		require.False(t, ok, "TransferTarget %s must be ineligible", tc.name)
		assert.Equal(t, tc.wantReason, reason, "TransferTarget %s refusal reason", tc.name)

		rec := doReq(f.user(f.delegator), http.MethodPost, transferPath,
			[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, tc.agentID, f.agent.ID)))
		require.Equal(t, http.StatusForbidden, rec.Code, "target %s: %s", tc.name, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "target_ineligible", "target %s", tc.name)
		if wantBody == "" {
			wantBody = rec.Body.String()
		} else {
			assert.Equal(t, wantBody, rec.Body.String(), "target %s must return byte-identical 403 body", tc.name)
		}
	}

	// 6. Delete f.agent and mark orphaned; now project-owner (and super-admin)
	// CAN transfer to an agent they control.
	require.NoError(t, f.s.DeleteAgent(ctx, f.agent.ID))
	_, err = st.SetOwnerOrphaned(ctx, artifacts.Owner{Kind: artifacts.PrincipalKindAgent, Ref: f.agent.ID}, true, time.Now(), 10)
	require.NoError(t, err)

	// Super-admin reaches steward clause 1 when f.agent is deleted (canTransfer=true).
	recSuperGet := doReq(f.user(superID), http.MethodGet, "/api/v1/artifacts/"+id, nil)
	require.Equal(t, http.StatusOK, recSuperGet.Code)
	var superGetResp artifacts.ArtifactResponse
	require.NoError(t, json.Unmarshal(recSuperGet.Body.Bytes(), &superGetResp))
	assert.True(t, superGetResp.CanTransfer, "super-admin should have canTransfer=true on deleted owner")

	// Verify GET shows ownerDeleted=true and canTransfer=true for project-owner.
	recGet := doReq(f.user(f.owner), http.MethodGet, "/api/v1/artifacts/"+id, nil)
	require.Equal(t, http.StatusOK, recGet.Code)
	var getResp artifacts.ArtifactResponse
	require.NoError(t, json.Unmarshal(recGet.Body.Bytes(), &getResp))
	assert.True(t, getResp.Artifact.OwnerDeleted)
	assert.True(t, getResp.CanTransfer)

	// Project-owner transfers deleted agent's artifact to ownerAgent.
	recTransfer := doReq(f.user(f.owner), http.MethodPost, transferPath,
		[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, ownerAgent.ID, f.agent.ID)))
	require.Equal(t, http.StatusOK, recTransfer.Code, recTransfer.Body.String())
	var trResp artifacts.TransferResponse
	require.NoError(t, json.Unmarshal(recTransfer.Body.Bytes(), &trResp))
	assert.Equal(t, ownerAgent.ID, trResp.Artifact.Artifact.OwnerRef)
	assert.Equal(t, f.agent.ID, trResp.Artifact.Artifact.FormerOwnerRef)
	assert.False(t, trResp.Artifact.Artifact.OwnerDeleted)
	assert.NotNil(t, trResp.Artifact.Artifact.TransferredAt)

	// Verify sponsor_ref was re-recorded to f.owner.
	stored, err := st.GetArtifact(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, f.owner, stored.SponsorRef)

	// Verify new owner (ownerAgent) can create a new version (seq=2).
	ownerAgentToken := artifactTestAgent(ownerAgent.ID, f.home, ScopesForRole(AgentRoleFull)...)
	v2Manifest := `{"entry":"doc.md","files":[{"path":"doc.md","size":2,"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}]}`
	recV2 := doReq(ownerAgentToken, http.MethodPost, "/api/v1/artifacts/"+id+"/versions", []byte(v2Manifest))
	assert.Equal(t, http.StatusCreated, recV2.Code, recV2.Body.String())
}

// TestArtifactTransferNoticeHygiene verifies that notifyArtifactTransfer cleans
// control, ANSI escape, and bidi override characters from DisplayName and falls
// back to "a steward" without leaking raw email or user ID.
func TestArtifactTransferNoticeHygiene(t *testing.T) {
	f := newReviewGrantFixture(t)
	ctx := context.Background()
	dispatcher := &recordingDispatcher{}
	f.srv.SetDispatcher(dispatcher)

	// 1. User with malicious DisplayName containing newline, ANSI CSI, and bidi override.
	dirtyUser, err := f.s.GetUser(ctx, f.owner)
	require.NoError(t, err)
	dirtyUser.DisplayName = "Alice\n\x1b[2J\u202eEvil"
	dirtyUser.Email = "secret-alice@example.com"
	require.NoError(t, f.s.UpdateUser(ctx, dirtyUser))

	res := f.srv.notifyArtifactTransfer(ctx, artifacts.TransferNotice{
		ArtifactID:      tid("tr-notice-art-1"),
		Title:           "Design Doc",
		FromAgentID:     f.agent.ID,
		ToAgentID:       f.sibling.ID,
		ActorUserID:     dirtyUser.ID,
		FormerOwnerLive: true,
	})
	assert.True(t, res.NewOwner)
	assert.True(t, res.FormerOwner)

	// 2. User with empty DisplayName and non-empty Email must fall back to "a steward"
	// and never leak the email or raw user ID.
	emptyNameUser, err := f.s.GetUser(ctx, f.delegator)
	require.NoError(t, err)
	emptyNameUser.DisplayName = ""
	emptyNameUser.Email = "private-delegator@example.com"
	require.NoError(t, f.s.UpdateUser(ctx, emptyNameUser))

	res2 := f.srv.notifyArtifactTransfer(ctx, artifacts.TransferNotice{
		ArtifactID:      tid("tr-notice-art-2"),
		Title:           "Plan",
		FromAgentID:     f.agent.ID,
		ToAgentID:       f.sibling.ID,
		ActorUserID:     emptyNameUser.ID,
		FormerOwnerLive: false,
	})
	assert.True(t, res2.NewOwner)
	assert.False(t, res2.FormerOwner)

	require.GreaterOrEqual(t, len(dispatcher.calls), 3)
	// First two notices are from dirtyUser: no newline, no ANSI escape, no bidi, no email.
	for i := 0; i < 2; i++ {
		msg := dispatcher.calls[i].Message
		assert.NotContains(t, msg, "\n")
		assert.NotContains(t, msg, "\x1b")
		assert.NotContains(t, msg, "\u202e")
		assert.NotContains(t, msg, "secret-alice@example.com")
		assert.Contains(t, msg, "Alice")
	}
	// Third notice is from emptyNameUser: uses "a steward", no email, no raw user ID.
	fallbackMsg := dispatcher.calls[2].Message
	assert.Contains(t, fallbackMsg, "a steward")
	assert.NotContains(t, fallbackMsg, "private-delegator@example.com")
	assert.NotContains(t, fallbackMsg, emptyNameUser.ID)
}

// TestArtifactTransfer_ExcludesDeletingAgent verifies that an agent whose
// DeletionState is non-empty (e.g. DeletionStateDeleting while broker/workspace
// teardown runs and DeletedAt is still zero) is excluded from GET
// /transfer-targets and rejected by POST /transfer with 403 target_ineligible.
func TestArtifactTransfer_ExcludesDeletingAgent(t *testing.T) {
	f := newReviewGrantFixture(t)
	st, blobs := enableArtifactsForTest(t, f.srv)
	ctx := context.Background()

	setArtifactsTransferExperiment(t, f.srv, true)

	deletingID := tid("tr-deleting-target")
	createDCAgent(t, f.s, deletingID, f.home, f.delegator, AgentRoleFull)
	deletingAgent, err := f.s.GetAgent(ctx, deletingID)
	require.NoError(t, err)
	deletingAgent.Phase = string(state.PhaseRunning)
	require.NoError(t, f.s.UpdateAgent(ctx, deletingAgent))
	require.NoError(t, f.s.UpdateAgentStatus(ctx, deletingAgent.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)}))
	require.NoError(t, f.s.CreateDelegationEdge(ctx, &store.DelegationEdge{
		DelegatorType:       store.DelegationPrincipalUser,
		DelegatorID:         f.delegator,
		DelegateType:        store.DelegationPrincipalAgent,
		DelegateID:          deletingID,
		ScopeType:           store.RoleScopeProject,
		ScopeID:             f.home,
		Role:                string(AgentRoleFull),
		Active:              true,
		AuthorityProvenance: recordedProv(store.DelegationPrincipalUser, f.delegator, store.SourceCredentialSession),
		EffectCeiling:       store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}))

	deletingState := store.DeletionStateDeleting
	n, err := f.s.UpdateAgentDeletion(ctx, deletingID,
		store.DeletionPredicate{States: []string{store.DeletionStateNone}},
		store.DeletionFields{State: &deletingState})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	artID := reviewGrantArtifact(t, f, st, blobs)
	_, err = st.SetAgentSponsor(ctx, f.agent.ID, f.delegator)
	require.NoError(t, err)

	delegStoreUser, err := f.s.GetUser(ctx, f.delegator)
	require.NoError(t, err)
	cliJWT, _, _, err := f.srv.userTokenService.GenerateTokenPair(
		delegStoreUser.ID, delegStoreUser.Email, delegStoreUser.DisplayName, delegStoreUser.Role, ClientTypeCLI)
	require.NoError(t, err)

	// 1. GET /transfer-targets omits the deleting agent.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/"+artID+"/transfer-targets", nil)
	getReq.Header.Set("Authorization", "Bearer "+cliJWT)
	getRec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(getRec, getReq)
	require.Equal(t, http.StatusOK, getRec.Code, "GET transfer-targets: %s", getRec.Body.String())

	var targetsResp artifacts.TransferTargetsResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &targetsResp))
	for _, c := range targetsResp.Agents {
		assert.NotEqual(t, deletingID, c.ID, "deleting agent must not be listed in transfer targets")
	}

	// 2. POST /transfer refuses the deleting agent with 403 target_ineligible.
	body := fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, deletingID, f.agent.ID)
	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/transfer", bytes.NewReader([]byte(body)))
	postReq.Header.Set("Authorization", "Bearer "+cliJWT)
	postReq.Header.Set("Content-Type", "application/json")
	postRec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(postRec, postReq)
	require.Equal(t, http.StatusForbidden, postRec.Code, "POST transfer: %s", postRec.Body.String())
	assert.Contains(t, postRec.Body.String(), "target_ineligible")

	art, err := st.GetArtifact(ctx, artID)
	require.NoError(t, err)
	assert.Equal(t, f.agent.ID, art.OwnerRef, "artifact owner must remain unchanged")
}

// TestArtifactTransferNotice_EventTypeDistinctFromReview verifies that
// ownership-transfer notices carry SystemCategoryArtifactOwnershipTransferred /
// EventArtifactOwnershipTransferred (for both new and former owners), while
// review notices continue to carry SystemCategoryArtifactReview /
// EventArtifactReview, and held agents still receive no transfer notice.
func TestArtifactTransferNotice_EventTypeDistinctFromReview(t *testing.T) {
	f := newReviewGrantFixture(t)
	ctx := context.Background()
	dispatcher := &recordingDispatcher{}
	f.srv.SetDispatcher(dispatcher)

	// 1. Transfer notice (new owner + live former owner) emits artifact.ownership-transferred.
	res := f.srv.notifyArtifactTransfer(ctx, artifacts.TransferNotice{
		ArtifactID:      tid("tr-ev-art-1"),
		Title:           "Architecture Spec",
		FromAgentID:     f.agent.ID,
		ToAgentID:       f.sibling.ID,
		ActorUserID:     f.owner,
		FormerOwnerLive: true,
	})
	require.True(t, res.NewOwner)
	require.True(t, res.FormerOwner)

	// 2. Review notice emits artifact.review.
	require.NoError(t, f.srv.deliverArtifactReview(ctx, artifacts.ReviewNotice{
		ArtifactID:   tid("tr-ev-art-2"),
		Seq:          2,
		OwnerKind:    artifacts.PrincipalKindAgent,
		OwnerRef:     f.sibling.ID,
		ReviewerKind: artifacts.PrincipalKindUser,
		ReviewerRef:  f.owner,
	}))

	calls := dispatcher.getCalls()
	require.Len(t, calls, 3)

	parseDeliveryEnvelope := func(t *testing.T, deliveryText string) messaging.DeliveryEnvelope {
		t.Helper()
		const beginMarker = "---BEGIN SCION MESSAGE---\n"
		const endMarker = "\n---END SCION MESSAGE---"
		start := strings.Index(deliveryText, beginMarker)
		require.NotEqual(t, -1, start, "missing begin marker in delivery text: %s", deliveryText)
		rest := deliveryText[start+len(beginMarker):]
		end := strings.Index(rest, endMarker)
		require.NotEqual(t, -1, end, "missing end marker in delivery text: %s", deliveryText)
		var env messaging.DeliveryEnvelope
		require.NoError(t, json.Unmarshal([]byte(rest[:end]), &env))
		return env
	}

	// First two calls are transfer notices (new owner, former owner).
	for i := 0; i < 2; i++ {
		sm := calls[i].StructuredMessage
		require.NotNil(t, sm)
		assert.Equal(t, messages.SystemCategoryArtifactOwnershipTransferred, sm.Metadata["system_category"])
		assert.Equal(t, reservedArtifactTransferChannel, sm.Channel)

		env, _, err := messaging.EnvelopeFromStructured(sm, messaging.PersistedIdentity{MessageID: sm.StoredMessageID})
		require.NoError(t, err)
		require.NotNil(t, env.Event)
		assert.Equal(t, messaging.KindEvent, env.Kind)
		assert.Equal(t, messaging.EventArtifactOwnershipTransferred, env.Event.Type)

		delivered := parseDeliveryEnvelope(t, sm.DeliveryText)
		assert.Equal(t, "event", delivered.Type)
		require.NotNil(t, delivered.Event)
		assert.Equal(t, messaging.EventArtifactOwnershipTransferred, delivered.Event.Type)
	}

	// Third call is the review notice.
	reviewSM := calls[2].StructuredMessage
	require.NotNil(t, reviewSM)
	assert.Equal(t, messages.SystemCategoryArtifactReview, reviewSM.Metadata["system_category"])
	assert.Equal(t, reservedArtifactReviewChannel, reviewSM.Channel)

	reviewEnv, _, err := messaging.EnvelopeFromStructured(reviewSM, messaging.PersistedIdentity{MessageID: reviewSM.StoredMessageID})
	require.NoError(t, err)
	require.NotNil(t, reviewEnv.Event)
	assert.Equal(t, messaging.KindEvent, reviewEnv.Kind)
	assert.Equal(t, messaging.EventArtifactReview, reviewEnv.Event.Type)

	deliveredReview := parseDeliveryEnvelope(t, reviewSM.DeliveryText)
	assert.Equal(t, "event", deliveredReview.Type)
	require.NotNil(t, deliveredReview.Event)
	assert.Equal(t, messaging.EventArtifactReview, deliveredReview.Event.Type)

	// 3. Held-notice withholding remains intact for transfer notices.
	holdAgentFor(t, f.s, f.sibling.ID, f.home, tid("tr-ev-hold-root"))
	resHeld := f.srv.notifyArtifactTransfer(ctx, artifacts.TransferNotice{
		ArtifactID:      tid("tr-ev-art-3"),
		Title:           "Held Spec",
		FromAgentID:     f.agent.ID,
		ToAgentID:       f.sibling.ID,
		ActorUserID:     f.owner,
		FormerOwnerLive: false,
	})
	assert.False(t, resHeld.NewOwner, "held new owner must not receive transfer notice")
	assert.Len(t, dispatcher.getCalls(), 3, "no additional notice dispatched for held recipient")
}

// TestArtifactTransfer_OwningAgentToDirectChild verifies ptone/scion#12576:
//   - an owning agent transfers its artifact to a live direct delegation child
//     in the same project with no human step;
//   - the transfer is audited in both artifact_event and MutationAuditRecord
//     with the initiating agent;
//   - the child receives a transfer notice mentioning the parent agent and the
//     initiating parent does not receive a redundant self-notice;
//   - refused cases: non-owner agent (403 transfer_not_allowed), child of
//     another agent, grandchild (direct children only), target in another
//     project, held target, reincarnating target, and target without an active
//     delegation edge from the caller (all 403 target_ineligible with
//     byte-identical response bodies).
func TestArtifactTransfer_OwningAgentToDirectChild(t *testing.T) {
	f := newReviewGrantFixture(t)
	st, blobs := enableArtifactsForTest(t, f.srv)
	ctx := context.Background()

	setArtifactsTransferExperiment(t, f.srv, true)
	dispatcher := &recordingDispatcher{}
	f.srv.SetDispatcher(dispatcher)

	// Give f.delegator membership in f.other so cross-project targets have a
	// valid provenance root and are refused solely by the same-project check.
	bindProjectRole(t, f.s, f.other, f.delegator, store.ProjectRoleMember)

	// Helper to create an agent created by creatorAgentID with an active
	// delegation edge from creatorAgentID (a direct delegation child).
	newChildAgent := func(name, projectID, creatorAgentID string, withEdge bool) *store.Agent {
		t.Helper()
		id := tid("tr-child-" + name)
		require.NoError(t, f.s.CreateAgent(ctx, &store.Agent{
			ID:        id,
			Slug:      "slug-" + id[:8],
			Name:      "name-" + id[:8],
			ProjectID: projectID,
			Phase:     string(state.PhaseRunning),
			CreatedBy: creatorAgentID,
			OwnerID:   f.delegator,
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole: string(AgentRoleFull),
			},
			Ancestry: []string{f.delegator, creatorAgentID},
		}))
		a, err := f.s.GetAgent(ctx, id)
		require.NoError(t, err)
		require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)}))
		if withEdge {
			require.NoError(t, f.s.CreateDelegationEdge(ctx, &store.DelegationEdge{
				DelegatorType:       store.DelegationPrincipalAgent,
				DelegatorID:         creatorAgentID,
				DelegateType:        store.DelegationPrincipalAgent,
				DelegateID:          id,
				ScopeType:           store.RoleScopeProject,
				ScopeID:             projectID,
				Role:                string(AgentRoleFull),
				Active:              true,
				AuthorityProvenance: recordedProv(store.DelegationPrincipalAgent, creatorAgentID, store.SourceCredentialAgent),
				EffectCeiling:       store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
			}))
		}
		return a
	}

	parentAgent := f.agent
	// Direct eligible child of parentAgent in f.home.
	directChild := newChildAgent("direct", f.home, parentAgent.ID, true)
	// Grandchild (created by directChild, NOT directly by parentAgent).
	grandchild := newChildAgent("grandchild", f.home, directChild.ID, true)
	// Child of another agent (f.sibling).
	otherAgentChild := newChildAgent("other-parent", f.home, f.sibling.ID, true)
	// Soft-deleted direct child of parentAgent in f.home.
	deletedChild := newChildAgent("deleted", f.home, parentAgent.ID, true)
	require.NoError(t, f.s.DeleteAgent(ctx, deletedChild.ID))
	// Held direct child of parentAgent.
	heldChild := newChildAgent("held", f.home, parentAgent.ID, true)
	holdAgentFor(t, f.s, heldChild.ID, f.home, f.delegator)
	// Reincarnating direct child of parentAgent.
	reincarnatingChild := newChildAgent("reincarnating", f.home, parentAgent.ID, true)
	reincarnatingChild.ReincarnationState = store.ReincarnationStatePending
	require.NoError(t, f.s.UpdateAgent(ctx, reincarnatingChild))
	// Direct child without an active delegation edge (no root / broken delegation).
	noEdgeChild := newChildAgent("no-edge", f.home, parentAgent.ID, false)

	// Create an artifact owned by parentAgent homed in f.home.
	artID := reviewGrantArtifact(t, f, st, blobs)
	_, err := st.SetAgentSponsor(ctx, parentAgent.ID, f.delegator)
	require.NoError(t, err)

	// Create a second artifact owned by parentAgent but homed in f.other so
	// transferring it to directChild (live, in good standing, active edge,
	// resolvable delegating user, in f.home) is refused ONLY by the
	// same-project check (TargetReasonOtherProject).
	otherContent := []byte("# other-home")
	otherSum := sha256.Sum256(otherContent)
	otherDigest := hex.EncodeToString(otherSum[:])
	_, err = blobs.Upload(ctx, artifacts.BlobPath(f.srv.HubID(), otherDigest), bytes.NewReader(otherContent), storage.UploadOptions{})
	require.NoError(t, err)
	otherNow := time.Now()
	otherHomeArtID := tid("tr-other-home-art")
	otherHomeVer := &artifacts.Version{
		ID: tid("tr-other-home-ver"), ArtifactID: otherHomeArtID, Seq: 1, Kind: artifacts.VersionKindPublish,
		EntryPath: "doc.md", TotalBytes: int64(len(otherContent)), FileCount: 1, CreatedAt: otherNow, State: artifacts.VersionStateReady,
	}
	require.NoError(t, st.CreatePublished(ctx,
		&artifacts.Artifact{
			ID: otherHomeArtID, ScopeKind: artifacts.ScopeKindProject, ScopeRef: f.other,
			OwnerKind: artifacts.PrincipalKindAgent, OwnerRef: parentAgent.ID, Title: "Other-Home Doc",
			CreatedAt: otherNow, UpdatedAt: otherNow,
		},
		otherHomeVer,
		[]artifacts.File{{VersionID: otherHomeVer.ID, Path: "doc.md", Size: int64(len(otherContent)), SHA256: otherDigest, MediaType: "text/markdown"}},
		[]artifacts.Grant{{ID: tid("tr-other-home-grant"), ArtifactID: otherHomeArtID, SubjectKind: artifacts.SubjectScope,
			SubjectRef: f.other, Permission: artifacts.GrantRead, CreatedAt: otherNow}},
	))

	transferPath := "/api/v1/artifacts/" + artID + "/transfer"
	targetsPath := "/api/v1/artifacts/" + artID + "/transfer-targets"
	otherHomeTransferPath := "/api/v1/artifacts/" + otherHomeArtID + "/transfer"

	parentToken := artifactTestAgent(parentAgent.ID, f.home, ScopesForRole(AgentRoleFull)...)
	nonOwnerToken := artifactTestAgent(f.sibling.ID, f.home, ScopesForRole(AgentRoleFull)...)
	directChildToken := artifactTestAgent(directChild.ID, f.home, ScopesForRole(AgentRoleFull)...)

	doReq := func(ident Identity, method, path string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		reqCtx := contextWithIdentity(req.Context(), ident)
		reqCtx = contextWithCredentialContext(reqCtx, credentialContextForIdentity(ident))
		req = req.WithContext(reqCtx)
		rec := httptest.NewRecorder()
		f.srv.mux.ServeHTTP(rec, req)
		return rec
	}

	// 0. Experiment off: owning agent gets 404 on POST/GET transfer routes and CanTransfer=false.
	setArtifactsTransferExperiment(t, f.srv, false)
	recOffPost := doReq(parentToken, http.MethodPost, transferPath,
		[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, directChild.ID, parentAgent.ID)))
	assert.Equal(t, http.StatusNotFound, recOffPost.Code, "experiment off POST /transfer")
	recOffTargets := doReq(parentToken, http.MethodGet, targetsPath, nil)
	assert.Equal(t, http.StatusNotFound, recOffTargets.Code, "experiment off GET /transfer-targets")
	recOffGet := doReq(parentToken, http.MethodGet, "/api/v1/artifacts/"+artID, nil)
	require.Equal(t, http.StatusOK, recOffGet.Code)
	var offArt artifacts.ArtifactResponse
	require.NoError(t, json.Unmarshal(recOffGet.Body.Bytes(), &offArt))
	assert.False(t, offArt.CanTransfer, "experiment off CanTransfer must be false")
	setArtifactsTransferExperiment(t, f.srv, true)

	// 1. CanTransfer is true for owning agent, false for non-owner agents.
	recGetOwner := doReq(parentToken, http.MethodGet, "/api/v1/artifacts/"+artID, nil)
	require.Equal(t, http.StatusOK, recGetOwner.Code)
	var ownerArt artifacts.ArtifactResponse
	require.NoError(t, json.Unmarshal(recGetOwner.Body.Bytes(), &ownerArt))
	assert.True(t, ownerArt.CanTransfer, "owning agent should see canTransfer=true")

	recGetNonOwner := doReq(nonOwnerToken, http.MethodGet, "/api/v1/artifacts/"+artID, nil)
	require.Equal(t, http.StatusOK, recGetNonOwner.Code)
	var nonOwnerArt artifacts.ArtifactResponse
	require.NoError(t, json.Unmarshal(recGetNonOwner.Body.Bytes(), &nonOwnerArt))
	assert.False(t, nonOwnerArt.CanTransfer, "non-owner agent should see canTransfer=false")

	// 2. Non-owner agent is refused on both GET /transfer-targets and POST /transfer.
	for _, tc := range []struct {
		name  string
		ident Identity
	}{
		{"sibling-agent", nonOwnerToken},
		{"direct-child-before-transfer", directChildToken},
	} {
		recT := doReq(tc.ident, http.MethodGet, targetsPath, nil)
		assert.Equal(t, http.StatusForbidden, recT.Code, tc.name+" GET targets")
		assert.Contains(t, recT.Body.String(), "transfer_not_allowed", tc.name+" GET targets")

		recP := doReq(tc.ident, http.MethodPost, transferPath,
			[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, directChild.ID, parentAgent.ID)))
		assert.Equal(t, http.StatusForbidden, recP.Code, tc.name+" POST transfer")
		assert.Contains(t, recP.Body.String(), "transfer_not_allowed", tc.name+" POST transfer")
	}

	// 3. GET /transfer-targets as owning agent lists ONLY directChild.
	recTargets := doReq(parentToken, http.MethodGet, targetsPath, nil)
	require.Equal(t, http.StatusOK, recTargets.Code, recTargets.Body.String())
	var targetsResp artifacts.TransferTargetsResponse
	require.NoError(t, json.Unmarshal(recTargets.Body.Bytes(), &targetsResp))
	var listedIDs []string
	for _, c := range targetsResp.Agents {
		listedIDs = append(listedIDs, c.ID)
	}
	assert.Equal(t, []string{directChild.ID}, listedIDs, "only eligible direct child should be listed")

	// 4. Refused target classes all return 403 target_ineligible with byte-identical body,
	// and each is refused by the exact check it names (verified via TransferTarget reason).
	host := newArtifactHost(f.srv)
	parentCtx := contextWithIdentity(ctx, parentToken)
	parentCtx = contextWithCredentialContext(parentCtx, credentialContextForIdentity(parentToken))

	// Pin that directChild passes all common checks (standing, deletion, reincarnation, root)
	// so the other_project case below is refused solely by the project-boundary guard.
	commonSponsor, commonOK, commonReason, err := host.eligibleTransferTargetCommon(parentCtx, directChild)
	require.NoError(t, err)
	require.True(t, commonOK, "directChild must pass common eligibility checks (reason=%s)", commonReason)
	require.Equal(t, f.delegator, commonSponsor)

	refusedTargets := []struct {
		name       string
		agentID    string
		homeScope  string
		path       string
		wantReason string
	}{
		{"child_of_another_agent", otherAgentChild.ID, f.home, transferPath, artifacts.TargetReasonNotControlled},
		{"grandchild", grandchild.ID, f.home, transferPath, artifacts.TargetReasonNotControlled},
		{"other_project", directChild.ID, f.other, otherHomeTransferPath, artifacts.TargetReasonOtherProject},
		{"deleted_child", deletedChild.ID, f.home, transferPath, artifacts.TargetReasonNotFound},
		{"held_child", heldChild.ID, f.home, transferPath, artifacts.TargetReasonStanding},
		{"reincarnating_child", reincarnatingChild.ID, f.home, transferPath, artifacts.TargetReasonStanding},
		{"no_edge_child", noEdgeChild.ID, f.home, transferPath, artifacts.TargetReasonNotControlled},
	}
	var wantRefusedBody string
	for _, tc := range refusedTargets {
		_, eligible, reason, err := host.TransferTarget(parentCtx, tc.agentID, tc.homeScope)
		require.NoError(t, err, "TransferTarget %s", tc.name)
		require.False(t, eligible, "TransferTarget %s must be ineligible", tc.name)
		assert.Equal(t, tc.wantReason, reason, "TransferTarget %s refusal reason", tc.name)

		rec := doReq(parentToken, http.MethodPost, tc.path,
			[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, tc.agentID, parentAgent.ID)))
		require.Equal(t, http.StatusForbidden, rec.Code, "target %s: %s", tc.name, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "target_ineligible", "target %s", tc.name)
		if wantRefusedBody == "" {
			wantRefusedBody = rec.Body.String()
		} else {
			assert.Equal(t, wantRefusedBody, rec.Body.String(), "target %s must return byte-identical 403 body", tc.name)
		}
	}

	// 5. Successful transfer from owning agent to direct child.
	recOK := doReq(parentToken, http.MethodPost, transferPath,
		[]byte(fmt.Sprintf(`{"to":"agent:%s","expectOwner":"agent:%s"}`, directChild.ID, parentAgent.ID)))
	require.Equal(t, http.StatusOK, recOK.Code, recOK.Body.String())
	var trResp artifacts.TransferResponse
	require.NoError(t, json.Unmarshal(recOK.Body.Bytes(), &trResp))
	assert.Equal(t, directChild.ID, trResp.Artifact.Artifact.OwnerRef)
	assert.Equal(t, parentAgent.ID, trResp.Artifact.Artifact.FormerOwnerRef)
	assert.NotNil(t, trResp.Artifact.Artifact.TransferredAt)
	assert.True(t, trResp.Notified.NewOwner, "direct child should be notified")
	assert.False(t, trResp.Notified.FormerOwner, "initiating parent should not receive redundant self-notice")

	// Verify sponsor_ref recorded as f.delegator.
	stored, err := st.GetArtifact(ctx, artID)
	require.NoError(t, err)
	assert.Equal(t, f.delegator, stored.SponsorRef)

	// Verify artifact_event records agent actor and owner authority.
	events, err := st.ListEvents(ctx, artID)
	require.NoError(t, err)
	var foundEvent bool
	for _, ev := range events {
		if ev.Action == artifacts.EventOwnerTransferred {
			foundEvent = true
			assert.Equal(t, artifacts.PrincipalKindAgent, ev.ActorKind)
			assert.Equal(t, parentAgent.ID, ev.ActorRef)
			assert.Equal(t, artifacts.AuthorityOwner, ev.Authority)
		}
	}
	assert.True(t, foundEvent, "expected owner_transferred artifact_event")

	// Verify Hub MutationAuditRecord records the initiating agent.
	require.Eventually(t, func() bool {
		audits, _, listErr := f.s.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeArtifactOwnershipTransfer,
			TargetID:     artID,
		})
		if listErr != nil || len(audits) == 0 {
			return false
		}
		rec := audits[0]
		return rec.ActorPrincipalKind == artifacts.PrincipalKindAgent &&
			rec.ActorPrincipalID == parentAgent.ID &&
			strings.Contains(rec.AfterSummary, `"authority":"owner"`) &&
			strings.Contains(rec.AfterSummary, `"initiating_agent":"agent:`+parentAgent.ID+`"`)
	}, 2*time.Second, 10*time.Millisecond, "mutation audit must record initiating agent")

	// Verify new owner (directChild) can publish a new version (seq=2),
	// and former owner (parentAgent) can no longer publish.
	v2Manifest := `{"entry":"doc.md","files":[{"path":"doc.md","size":2,"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}]}`
	recOldV2 := doReq(parentToken, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions", []byte(v2Manifest))
	assert.Equal(t, http.StatusForbidden, recOldV2.Code, "former owner must no longer publish")
	recChildV2 := doReq(directChildToken, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions", []byte(v2Manifest))
	assert.Equal(t, http.StatusCreated, recChildV2.Code, recChildV2.Body.String())
}
