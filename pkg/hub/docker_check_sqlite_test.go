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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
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
