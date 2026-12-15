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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
)

func TestDockerCheckSingleUse(t *testing.T) {
	ctx := t.Context()
	disp := newReincarnateTestDispatcher()
	srv, st, project, broker := setupReincarnateTestServer(t, disp)
	owner := setupScopedDispatchAgentOwner(t, srv, st, project.ID, tid("check-owner"))
	agent := newReincarnateTestAgent(t, st, project, broker, func(a *store.Agent) {
		a.AppliedConfig.DockerCheck = true
		a.AppliedConfig.AgentRole = string(AgentRoleReadOnly)
	})
	_, err := st.SetRunIntent(ctx, agent.ID, store.RunIntentRunning)
	require.NoError(t, err)
	before, err := st.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	require.True(t, before.IsDockerCheck())
	_, err = srv.AuthorizeAgentToken(ctx, before)
	require.ErrorIs(t, err, errDockerCheckCredentials)
	_, err = authorizeAgentTokenAt(ctx, nil, st, before, "")
	require.ErrorIs(t, err, errDockerCheckCredentials)
	_, err = srv.runScopeReissue(ctx, before, reissueOperator{}, false, "")
	require.ErrorIs(t, err, errDockerCheckCredentials)
	dispatcher := NewHTTPAgentDispatcher(st, false, nil)
	require.ErrorIs(t, dispatcher.DispatchAgentResetAuth(ctx, before), errDockerCheckCredentials)
	require.ErrorContains(t, dispatcher.DispatchAgentMessage(ctx, before, "fixture", false, nil), "Docker checks")
	_, _, err = dispatcher.DispatchAgentExec(ctx, before, []string{"unused"}, 0)
	require.ErrorContains(t, err, "Docker checks")
	// There is no container to look up in this fixture.
	logs := requestAsIdentity(t, srv, owner, http.MethodGet, "/api/v1/agents/"+agent.ID+"/logs", nil)
	require.Equal(t, http.StatusNotImplemented, logs.Code)
	require.Contains(t, logs.Body.String(), brokerCodeRuntimeLogsUnsupported)
	for _, action := range []string{api.AgentActionStart, api.AgentActionRestart, api.AgentActionReincarnate} {
		rec := requestAsIdentity(t, srv, owner, http.MethodPost, "/api/v1/agents/"+agent.ID+"/"+action, struct{}{})
		require.Equal(t, http.StatusConflict, rec.Code, action)
		require.Contains(t, rec.Body.String(), "single-use")
		after, err := st.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		require.Equal(t, before, after, action)
	}
	base := "/api/v1/agents/" + agent.ID
	rec := requestAsIdentity(t, srv, owner, http.MethodPost, base+"/suspend", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "Docker checks do not support suspend")
	require.Equal(t, before, mustGetAgent(t, st, agent.ID))
	records, err := st.ListAgentReincarnations(ctx, agent.ID)
	require.NoError(t, err)
	require.Empty(t, records)
	disp.mu.Lock()
	calls := disp.startCalls + disp.stopCalls + disp.reprovisionCalls
	disp.mu.Unlock()
	require.Zero(t, calls)
	_, _, err = srv.buildFreshAppliedConfig(ctx, before, project, "")
	require.ErrorContains(t, err, "cannot be rebuilt")

	_, err = st.SetRunIntent(ctx, agent.ID, store.RunIntentStopped)
	require.NoError(t, err)
	require.NoError(t, st.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{Phase: "stopped"}))
	stopped := mustGetAgent(t, st, agent.ID)
	self := agentIdentityFor(agent.ID, project.ID, ScopeAgentStatusUpdate)
	for _, caller := range []Identity{owner, self} {
		for _, body := range []map[string]any{
			{"phase": "running"}, {"sshHostKey": "invalid"}, {"heartbeat": true},
			{"taskSummary": "changed"}, {"metadata": map[string]string{"state": "active"}},
		} {
			rec := requestAsIdentity(t, srv, caller, http.MethodPost, base+"/status", body)
			require.Equal(t, http.StatusConflict, rec.Code)
			require.Contains(t, rec.Body.String(), "Docker checks do not accept agent status reports")
			require.Equal(t, stopped, mustGetAgent(t, st, agent.ID))
		}
	}
	srv.config.SoftDeleteRetention = time.Hour
	softDeleteForTest(t, srv, agent.ID)
	deleted := mustGetAgent(t, st, agent.ID)
	require.False(t, deleted.DeletedAt.IsZero())
	require.Equal(t, retainedPurgeRemove, srv.settleRetainedFiles(ctx, deleted, time.Now()))
	require.False(t, srv.shouldCaptureHold(ctx, deleted, false))
	rec = restoreForTest(t, srv, agent.ID)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Contains(t, rec.Body.String(), "single-use")
	require.Equal(t, deleted, mustGetAgent(t, st, agent.ID))
}

func TestDockerCheckEnv(t *testing.T) {
	ctx := t.Context()
	srv, st, project, broker := setupReincarnateTestServer(t, newReincarnateTestDispatcher())
	projectOwner := setupScopedDispatchAgentOwner(t, srv, st, project.ID, tid("check-owner"))
	a := newReincarnateTestAgent(t, st, project, broker, func(a *store.Agent) {
		a.AppliedConfig.DockerCheck = true
		a.AppliedConfig.AgentRole = string(AgentRoleReadOnly)
		a.Phase = "created"
	})
	owner, err := st.GetUser(ctx, a.OwnerID)
	require.NoError(t, err)
	runID := tid("check-run")
	_, err = st.SetAgentRunID(ctx, a.ID, runID, nil)
	require.NoError(t, err)
	before := mustGetAgent(t, st, a.ID)
	require.Empty(t, before.StartClaimID)
	require.Equal(t, runID, before.RunID)
	env := map[string]string{"FIXTURE": "test"}
	for _, route := range []string{"/api/v1/agents/" + a.ID + "/env", "/api/v1/projects/" + project.ID + "/agents/" + a.Slug + "/env"} {
		// Only the agent owner has agent.attach here. Authorize before
		// revealing whether the target is a check.
		resp := requestAsIdentity(t, srv, projectOwner, http.MethodPost, route, SubmitEnvRequest{Env: env})
		require.Equal(t, http.StatusForbidden, resp.Code, route)
		require.NotContains(t, resp.Body.String(), "Docker checks")
		resp = requestAsIdentity(t, srv, authUser(owner), http.MethodPost, route, SubmitEnvRequest{Env: env})
		require.Equal(t, http.StatusConflict, resp.Code, route)
		require.Contains(t, resp.Body.String(), "Docker checks")
		require.Equal(t, before, mustGetAgent(t, st, a.ID))
	}
	disp := NewHTTPAgentDispatcher(st, false, nil)
	_, err = disp.DispatchFinalizeEnv(ctx, before, env)
	require.ErrorIs(t, err, errDockerCheckEnv)
	_, err = disp.DispatchAgentCreateWithGather(ctx, before)
	require.ErrorIs(t, err, errDockerCheckEnv)
	// A delayed dispatch must also be refused before reading its arguments
	// or refreshing a workspace, even with a different dispatcher.
	d := store.BrokerDispatch{AgentID: a.ID, Args: "invalid"}
	_, err = srv.execDispatchFinalizeEnv(ctx, d)
	require.ErrorIs(t, err, errDockerCheckEnv)
	_, err = srv.execDispatchCreate(ctx, d)
	require.ErrorIs(t, err, errDockerCheckEnv)
	require.Equal(t, before, mustGetAgent(t, st, a.ID))
}

func TestDockerCheckIdentityHTTP(t *testing.T) {
	ctx := t.Context()
	srv, st, project, broker := setupReincarnateTestServer(t, newReincarnateTestDispatcher())
	owner := setupScopedDispatchAgentOwner(t, srv, st, project.ID, tid("check-owner"))
	viewerID := tid("check-viewer")
	createTestUserWithProjectRole(t, st, viewerID, "check-viewer@example.com", project.ID, store.ProjectRoleViewer)
	viewer := NewAuthenticatedUser(viewerID, "check-viewer@example.com", "Viewer", "member", "cli")
	image, hash, id := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64), strings.Repeat("c", 64)
	a := newReincarnateTestAgent(t, st, project, broker, func(a *store.Agent) {
		a.Runtime, a.RunID = "docker", "check-run"
		a.RuntimeState = "container:" + id // persisted by an earlier dispatcher
		a.AppliedConfig = &store.AgentAppliedConfig{DockerCheck: true, AgentRole: "readonly", Profile: "checks", Image: image, HarnessConfig: "check", HarnessConfigHash: hash}
	})
	_, err := st.SetAgentRunID(ctx, a.ID, a.RunID, nil)
	require.NoError(t, err)
	_, err = st.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
	require.NoError(t, err)
	_, err = st.(effectiveConfigWriter).SetAgentEffectiveConfig(ctx, a.ID, a.RunID, store.AgentEffectiveConfig{
		RunID: a.RunID, BrokerID: broker.ID, Runtime: a.Runtime, Source: store.EffectiveConfigSourceSync,
		Profile: "checks", Image: image, HarnessConfig: "check", DockerCheckHash: hash, DockerCheckContainerID: id,
		MaxDuration: "1m", RunDeadline: time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	get := func(user Identity, visible bool) {
		t.Helper()
		rec := requestAsIdentity(t, srv, user, http.MethodGet, "/api/v1/agents/"+a.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var got AgentWithCapabilities
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.NotNil(t, got.EffectiveConfig)
		require.Equal(t, "1m", got.EffectiveConfig.MaxDuration)
		require.Empty(t, got.RuntimeState)
		require.NotNil(t, got.HarnessCapabilities)
		require.Equal(t, api.SupportNo, got.HarnessCapabilities.Resume.Support)
		if visible {
			require.NotNil(t, got.EffectiveConfig.DockerCheck)
			require.Equal(t, id, got.EffectiveConfig.DockerCheck.ContainerID)
		} else {
			require.Nil(t, got.EffectiveConfig.DockerCheck)
			require.NotContains(t, rec.Body.String(), id)
		}
	}
	srv.SetEmbeddedBrokerID(broker.ID)
	setExperimentOverrides(t, srv, map[string]bool{experiments.DockerCheck: true})
	get(owner, true)
	get(viewer, false)
	for _, path := range []string{"/api/v1/agents", "/api/v1/projects/" + project.ID + "/agents"} {
		rec := requestAsIdentity(t, srv, viewer, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), a.ID)
		require.NotContains(t, rec.Body.String(), id)
	}
	setExperimentOverrides(t, srv, map[string]bool{experiments.DockerCheck: false})
	get(owner, false)
	setExperimentOverrides(t, srv, map[string]bool{experiments.DockerCheck: true})
	srv.SetEmbeddedBrokerID(tid("other-broker"))
	get(owner, false)
}

func TestDockerCheckExistingAgent(t *testing.T) {
	srv, st, project, broker := setupReincarnateTestServer(t, newReincarnateTestDispatcher())
	owner := setupScopedDispatchAgentOwner(t, srv, st, project.ID, tid("check-owner"))
	agent := newReincarnateTestAgent(t, st, project, broker, nil)
	ctx := contextWithIdentity(t.Context(), owner)
	require.True(t, srv.agentLifecycleAllowed(ctx, GetIdentityFromContext(ctx), agent))
	for _, saved := range []bool{false, true} {
		for _, inFlight := range []bool{false, true} {
			agent.AppliedConfig.DockerCheck = saved
			agent.Phase, agent.LaunchState = "created", ""
			if inFlight {
				agent.Phase, agent.LaunchState = "starting", "active"
				require.True(t, agent.IsInFlight())
			}
			req := CreateAgentRequest{Name: agent.Name, DockerCheck: !saved}
			rec := httptest.NewRecorder()
			got := srv.handleExistingAgent(ctx, rec, agent, project, broker.ID, req, "", "", agent.CreatedBy, nil, nil)
			require.Equal(t, existingAgentConflict, got)
			require.Empty(t, rec.Body.String())
		}
	}
}

func TestDockerCheckCreateAdmission(t *testing.T) {
	srv, st, project, broker := setupReincarnateTestServer(t, newReincarnateTestDispatcher())
	owner := setupScopedDispatchAgentOwner(t, srv, st, project.ID, tid("check-owner"))
	srv.SetEmbeddedBrokerID(broker.ID)
	setExperimentOverrides(t, srv, map[string]bool{experiments.DockerCheck: true})
	req := CreateAgentRequest{Name: "probe", DockerCheck: true, RuntimeBrokerID: broker.ID, Profile: "checks",
		HarnessConfig: "unsynced", AgentRole: string(AgentRoleReadOnly),
		Config: &api.ScionConfig{Image: "sha256:" + strings.Repeat("a", 64), MaxDuration: "1m"}}
	check := func(projectID string, user Identity, want int, reason string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/agents", nil)
		r = r.WithContext(contextWithIdentity(r.Context(), user))
		rec := httptest.NewRecorder()
		srv.createAgentInProject(rec, r, req, projectID, user.ID(), "", nil, "", "")
		require.Equal(t, want, rec.Code)
		if reason != "" {
			require.Contains(t, rec.Body.String(), reason)
		}
		_, err := st.GetAgentBySlug(t.Context(), projectID, req.Name)
		require.ErrorIs(t, err, store.ErrNotFound)
	}
	memberID := tid("check-member")
	createTestUserWithProjectRole(t, st, memberID, "check-member@example.com", project.ID, store.ProjectRoleMember)
	member := NewAuthenticatedUser(memberID, "check-member@example.com", "Member", "member", "cli")
	for _, id := range []string{broker.ID, tid("other-broker")} {
		bad := req
		bad.RuntimeBrokerID = id
		rec := requestAsIdentity(t, srv, member, http.MethodPost, "/api/v1/projects/"+project.ID+"/agents", bad)
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.NotContains(t, rec.Body.String(), "embedded Runtime Broker")
	}
	check(tid("missing"), owner, http.StatusNotFound, "Project")
	check(project.ID, NewAuthenticatedUser(tid("reader"), "reader@example.com", "Reader", "member", "cli"), http.StatusForbidden, "")
	req.Template = "custom"
	check(project.ID, owner, http.StatusBadRequest, "cannot use templates")
	req.Template = "default"
	pin := req.Config
	req.Config = nil
	check(project.ID, owner, http.StatusBadRequest, "pinned image")
	req.Config = &api.ScionConfig{Image: pin.Image, MaxDuration: "1h0m1s"}
	check(project.ID, owner, http.StatusBadRequest, "one hour")
	req.Config = pin
	check(project.ID, owner, http.StatusBadRequest, "per-agent workspaces")
	project.Labels = map[string]string{store.LabelWorkspaceMode: string(store.SharingModeEmptyPerAgent)}
	require.NoError(t, st.UpdateProject(t.Context(), project))
	check(project.ID, owner, http.StatusPreconditionFailed, "empty-per-agent")
	broker.Capabilities.EmptyPerAgentWorkspace = true
	require.NoError(t, st.UpdateRuntimeBroker(t.Context(), broker))
	check(project.ID, owner, http.StatusBadRequest, "synced harness-config")
}

// Every message path refuses a Docker check before it stores, holds or
// dispatches anything, as it refuses a shell execution container.
func TestDockerCheckRefusesMessages(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	project, broker := seedShellTestProjectAndBroker(t, s)
	owner := seedShellTestUser(t, s, "owner-check-msg@test.com", "Owner Check Msg")
	bindProjectRole(t, s, project.ID, owner.ID, "project-owner")
	seed := func(slug string, phase state.Phase, check bool) *store.Agent {
		t.Helper()
		a := &store.Agent{
			ID: api.NewUUID(), Slug: slug, Name: slug, ProjectID: project.ID,
			RuntimeBrokerID: broker.ID, OwnerID: owner.ID, CreatedBy: owner.ID,
			Ancestry: []string{owner.ID}, Phase: string(phase), Activity: string(state.ActivityIdle),
			MessageMode:   store.MessageModeProject,
			AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "claude", DockerCheck: check},
		}
		require.NoError(t, s.CreateAgent(ctx, a))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.Equal(t, check, got.IsDockerCheck())
		return got
	}
	normal := seed("msg-normal", state.PhaseRunning, false)
	check := seed("msg-check", state.PhaseRunning, true)
	requireRefusal := func(t *testing.T, dmErr *AgentDMError) {
		t.Helper()
		require.NotNil(t, dmErr)
		require.Equal(t, ErrCodeAgentNotMessageable, dmErr.Code)
		require.Contains(t, dmErr.Message, "Docker check")
	}
	disp := &recordingBroadcastDispatcher{}
	srv.SetDispatcher(disp)

	require.Nil(t, validateAgentDeliverable(normal))
	requireRefusal(t, validateAgentDeliverable(check))
	requireRefusal(t, srv.validateAgentDeliverable(check))
	// An in-flight hub auto-suspend answers "suspending" for any other agent.
	done := srv.autoSuspending.begin(normal.ID, state.SuspendReasonIdle)
	require.Equal(t, ErrCodeAgentNotRunning, srv.validateAgentDeliverable(normal).Code)
	done()
	done = srv.autoSuspending.begin(check.ID, state.SuspendReasonIdle)
	requireRefusal(t, srv.validateAgentDeliverable(check))
	done()

	// Hold queues accept a suspended or starting agent but never a check.
	for _, phase := range []state.Phase{state.PhaseSuspended, state.PhaseStarting} {
		other := seed("msg-normal-"+string(phase), phase, false)
		held := seed("msg-check-"+string(phase), phase, true)
		canQueue := srv.canQueueForSuspendedAgent
		if phase == state.PhaseStarting {
			canQueue = func(ctx context.Context, a *store.Agent) bool { return canQueueForStartingAgent(ctx, srv, a) }
		}
		require.True(t, canQueue(ctx, other), phase)
		require.False(t, canQueue(ctx, held), phase)
		if phase == state.PhaseSuspended {
			_, dmErr := srv.wakeAgentForDMAuthorized(ctx, held, nil)
			requireRefusal(t, dmErr)
		}
	}

	_, dmErr := srv.ExecuteAgentDM(ctx, &AgentDMInput{
		ProjectID:   project.ID,
		SenderAgent: normal,
		SenderIdentity: &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: normal.ID},
			ProjectID: project.ID,
			Ancestry:  []string{owner.ID, normal.ID},
			Scopes:    []AgentTokenScope{ScopeProjectRead},
		}},
		TargetAgent: check,
		Msg:         "agent dm to check",
		Type:        messages.TypeInstruction,
	})
	requireRefusal(t, dmErr)

	ownerIdent := NewAuthenticatedUser(owner.ID, owner.Email, owner.DisplayName, owner.Role, "session")
	payload, err := json.Marshal(MessageEventPayload{AgentID: check.ID, Message: "scheduled hi"})
	require.NoError(t, err)
	for _, caller := range []messageAuthoringCaller{messageAuthoringCallerSchedule, messageAuthoringCallerTrigger} {
		_, err := srv.validateMessageAuthoringTarget(ctx, ownerIdent, project.ID, caller, string(payload), check.ID, check.Slug)
		var authErr *messageAuthoringError
		require.ErrorAs(t, err, &authErr)
		require.Equal(t, ErrCodeAgentNotMessageable, authErr.code)
	}
	_, refusal, err := (&messageAction{srv: srv}).Authorize(ctx, hubfire.FireRequest{
		ProjectID: project.ID,
		Payload:   string(payload),
		FireAt:    time.Now(),
		Authority: hubfire.RecordedAuthority{FireID: "check-fire"},
	}, FireAuthority{Ceiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, PrincipalKind: "user", PrincipalID: owner.ID}, ownerIdent)
	require.NoError(t, err)
	require.NotNil(t, refusal)
	require.Contains(t, refusal.Reason, "Docker check")

	err = dispatchWithBrokerRetry(ctx, srv.deliveryMarker(), nil, disp, check, "must not paste", false, nil)
	var notMessageable *errAgentNotMessageable
	require.ErrorAs(t, err, &notMessageable)
	require.True(t, isPreDispatchDeliveryError(err))
	require.Contains(t, err.Error(), "Docker check")
	// A stored dispatch failure keeps the label.
	stored := dispatchFailureError(&store.BrokerDispatch{Op: brokerDispatchOpMessage, Error: err.Error(),
		Result: dispatchFailureResultForOp(brokerDispatchOpMessage, err)})
	require.ErrorAs(t, stored, &notMessageable)
	require.Contains(t, stored.Error(), "Docker check")

	userCtx := contextWithIdentity(ctx, ownerIdent)
	mention := messages.NewInstruction("user:"+owner.Email, "agent:"+normal.Slug, "hello @"+check.Slug)
	mention.SenderID = owner.ID
	results := srv.processMentions(userCtx, []string{check.Slug}, normal, mention, "")
	require.Len(t, results, 1)
	require.Equal(t, "skipped", results[0].Status)
	require.Contains(t, results[0].Error, "Docker check")

	_, sendErr := srv.sendAgentRouted(userCtx, "topic:"+project.ID, project.ID, ownerIdent, "hello", owner.Email,
		[]*store.Agent{check}, nil, nil, nil, time.Now(), "", nil, chatSendOptions{})
	require.NotNil(t, sendErr)
	require.Equal(t, ErrCodeAgentNotMessageable, sendErr.Code)
	// A check routed with another agent is skipped.
	for _, routed := range [][]*store.Agent{{normal, check}, {check, normal}} {
		_, sendErr := srv.sendAgentRouted(userCtx, "topic:"+project.ID, project.ID, ownerIdent, "hello both", owner.Email,
			routed, nil, nil, nil, time.Now(), "", nil, chatSendOptions{})
		require.Nil(t, sendErr)
	}

	// An agent mention of a check writes no conversation for it. Agent DM
	// conversations have no project, so look the pair up by its key.
	other := seed("msg-other", state.PhaseRunning, false)
	copies := srv.fanOutAgentMentions(ctx, agentMentionFanoutInput{
		Sender: normal, SenderIdent: GetAgentIdentityFromContext(agentCtx(ctx, normal)), Primary: other,
		Msg: "please review @" + check.Slug, Type: messages.TypeInstruction, ParentMessageID: api.NewUUID(),
	})
	require.Len(t, copies, 1)
	require.Equal(t, "error", copies[0].Status)
	require.Contains(t, copies[0].Error, "Docker check")
	dmKey, err := messages.DMConversationKey("agent", normal.ID, "agent", check.ID)
	require.NoError(t, err)
	_, err = s.GetConversationByExternalRef(ctx, "native", dmKey)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Direct and group sends over HTTP.
	rec := doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/agents/"+check.ID+"/message", map[string]any{"message": "hello check"})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), ErrCodeAgentNotMessageable)
	require.Contains(t, rec.Body.String(), "Docker check")
	// A chat integration's reference resolves a conversation for the
	// recipient. The check is refused before that conversation exists.
	const threadRef = "C0CHECK:1.1"
	asIntegration := func(c context.Context) context.Context {
		return contextWithIdentity(contextWithBrokerIdentity(c, NewBrokerIdentity("test-broker")), ownerIdent)
	}
	ref := postAgentMessageAs(t, srv, asIntegration, check, externalRefMessage(check, "slack", threadRef, ""))
	require.Equal(t, http.StatusUnprocessableEntity, ref.status, ref.body)
	require.Contains(t, ref.body, ErrCodeAgentNotMessageable)
	threadKey, err := deriveBrokerInboundThreadKey(project.ID, threadRef)
	require.NoError(t, err)
	_, err = s.GetConversationByExternalRef(ctx, "slack", threadKey)
	require.ErrorIs(t, err, store.ErrNotFound)
	groupSend := func(anchor *store.Agent) *httptest.ResponseRecorder {
		return doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/agents/"+anchor.ID+"/message", MessageRequest{
			StructuredMessage: &messages.StructuredMessage{
				Version: messages.Version, Timestamp: time.Now().UTC().Format(time.RFC3339), Type: messages.TypeInstruction,
				Sender: "user:" + owner.Email, Recipient: "group[agent:" + normal.Slug + ",agent:" + check.Slug + "]", Msg: "group hello",
			},
		})
	}
	rec = groupSend(check)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), ErrCodeAgentNotMessageable)
	rec = groupSend(normal)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "is a Docker check and cannot receive messages")

	postBroker := func(path string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Scion-Plugin-Name", "test-plugin")
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), testPluginBrokerIdentity(t, srv, "slack")))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		return rec
	}
	inbound := func(recipient string) *messages.StructuredMessage {
		return &messages.StructuredMessage{
			Version: messages.Version, Timestamp: time.Now().UTC().Format(time.RFC3339), Channel: "slack",
			Sender: "user:" + owner.Email, Recipient: recipient, Msg: "hello from slack", Type: messages.TypeInstruction,
		}
	}
	rec = postBroker("/api/v1/broker/inbound", inboundMessageRequest{
		Surface: "slack",
		Topic:   "scion.project." + project.ID + ".agent." + check.Slug + ".messages",
		Message: inbound("agent:" + check.Slug),
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), ErrCodeAgentNotMessageable)
	rec = postBroker("/api/v1/broker/inbound/routed", routedInboundRequest{
		Surface: "slack", ProjectID: project.ID, DefaultAgent: check.Slug, Message: inbound(""),
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), routedStatusNotMessageable)

	require.NotContains(t, disp.deliveredSlugs, check.Slug)
	rows, err := s.ListMessages(ctx, store.MessageFilter{AgentID: check.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, rows.Items)
}

// A chat DM with a Docker check is refused before anything is stored, live
// or scheduled, even when the message mentions another agent.
func TestDockerCheckRefusesChatDMs(t *testing.T) {
	f := newScheduledSendFixture(t)
	ctx := context.Background()
	check := &store.Agent{
		ID: tid("chat-check"), ProjectID: f.project.ID, Name: "chat-check", Slug: "chat-check",
		Phase: "running", OwnerID: f.bob.ID, CreatedBy: f.bob.ID,
		AppliedConfig: &store.AgentAppliedConfig{DockerCheck: true},
	}
	require.NoError(t, f.store.CreateAgent(ctx, check))

	// The same DM to an ordinary agent is accepted.
	ordinary := doRequestAsUser(t, f.srv, f.bob, http.MethodPost,
		"/api/v1/chat/conversations/"+scheduledDMKey(t, "agent", f.agent.ID, "user", f.bob.ID)+"/messages",
		map[string]string{"content": "hello"})
	require.Equal(t, http.StatusCreated, ordinary.Code, ordinary.Body.String())
	delivered := len(f.dispatcher.getMessages())

	key := scheduledDMKey(t, "agent", check.ID, "user", f.bob.ID)
	content := "@" + f.agent.Slug + " hello"
	requireRefused := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), ErrCodeAgentNotMessageable)
		require.Contains(t, rec.Body.String(), "Docker check")
	}
	requireRefused(doRequestAsUser(t, f.srv, f.bob, http.MethodPost,
		"/api/v1/chat/conversations/"+key+"/messages", map[string]string{"content": content}))
	user := NewAuthenticatedUser(f.bob.ID, f.bob.Email, f.bob.DisplayName, f.bob.Role, scheduledSendClientType)
	direct := httptest.NewRecorder()
	writeChatSendOutcome(direct)(f.srv.sendChatMessage(ctx, user, key, chatSendInput{Content: content}))
	requireRefused(direct)
	requireRefused(doRequestAsUser(t, f.srv, f.bob, http.MethodPost, scheduledConversationPath(key), map[string]any{
		"content": content, "fire_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}))

	require.Empty(t, f.threadMessages(t, key))
	_, err := f.store.GetConversationByExternalRef(ctx, "native", key)
	require.ErrorIs(t, err, store.ErrNotFound)
	dms, err := f.wcs.ListDMs(ctx, f.bob.ID)
	require.NoError(t, err)
	for _, dm := range dms {
		require.NotEqual(t, key, dm.ConversationKey)
	}
	n, err := f.sms.CountActiveScheduledMessages(ctx, f.bob.ID)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Len(t, f.dispatcher.getMessages(), delivered)
}

// A pub/sub message to a Docker check is refused before it is stored, and an
// agent sender is told why.
func TestDockerCheckBrokerDeliveryRefused(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	sender := setupBrokerTestAgent(t, s, projectID, "check-sender", "running")
	target := setupBrokerTestAgent(t, s, projectID, "check-target", "running")
	target.AppliedConfig = &store.AgentAppliedConfig{DockerCheck: true}
	require.NoError(t, s.UpdateAgent(context.Background(), target))

	events := NewChannelEventPublisher()
	defer events.Close()
	bus := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = bus.Close() }()
	dispatcher := &brokerMockDispatcher{}
	proxy := NewMessageBrokerProxy(bus, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())

	broadcast := messages.NewInstruction("agent:"+sender.Slug, "agent:"+target.Slug, "broadcast to check")
	broadcast.SenderID = sender.ID
	broadcast.RecipientID = target.ID
	broadcast.Broadcasted = true
	proxy.deliverToAgent(context.Background(), projectID, target.Slug, broadcast)
	require.Empty(t, dispatcher.getMessages(), "a broadcast to a check is dropped without a notice")

	msg := messages.NewInstruction("agent:"+sender.Slug, "agent:"+target.Slug, "hello check")
	msg.SenderID = sender.ID
	msg.RecipientID = target.ID
	proxy.deliverToAgent(context.Background(), projectID, target.Slug, msg)

	var notices []brokerDispatchedMsg
	for _, d := range dispatcher.getMessages() {
		require.NotEqual(t, target.Slug, d.agentSlug)
		notices = append(notices, d)
	}
	require.Len(t, notices, 1)
	require.Equal(t, sender.Slug, notices[0].agentSlug)
	require.Contains(t, notices[0].msg, "Docker check")
	rows, err := s.ListMessages(context.Background(), store.MessageFilter{AgentID: target.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, rows.Items)
}
