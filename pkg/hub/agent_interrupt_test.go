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
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/agentinterrupt"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type interruptRecordingDispatcher struct {
	*brokerMockDispatcher
	calls  []interruptDispatchCall
	retErr error
}

type interruptDispatchCall struct {
	agentID           string
	cancelStatusRelay bool
}

func (d *interruptRecordingDispatcher) DispatchAgentInterrupt(_ context.Context, agent *store.Agent, cancelStatusRelay bool) error {
	d.calls = append(d.calls, interruptDispatchCall{
		agentID:           agent.ID,
		cancelStatusRelay: cancelStatusRelay,
	})
	return d.retErr
}

func TestAgentInterruptRoute_EndToEndAndAuthzParity(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	disp := &interruptRecordingDispatcher{brokerMockDispatcher: &brokerMockDispatcher{}}
	srv.SetDispatcher(disp)

	proj := &store.Project{
		ID:   tid("proj-int-1"),
		Name: "Interrupt Project",
		Slug: "interrupt-project",
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	runningAgent := &store.Agent{
		ID:        tid("agent-int-running"),
		Name:      "Worker",
		Slug:      "worker",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		Activity:  string(state.ActivityWorking),
		ToolName:  "bash",
		RunID:     "run-1",
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
		},
	}
	require.NoError(t, s.CreateAgent(ctx, runningAgent))

	shellAgent := &store.Agent{
		ID:        tid("agent-int-shell"),
		Name:      "ShellBox",
		Slug:      "shell-box",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		Activity:  string(state.ActivityWorking),
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "shell",
		},
	}
	require.NoError(t, s.CreateAgent(ctx, shellAgent))

	stoppedAgent := &store.Agent{
		ID:        tid("agent-int-stopped"),
		Name:      "StoppedWorker",
		Slug:      "stopped-worker",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseStopped),
		Activity:  string(state.ActivityIdle),
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
		},
	}
	require.NoError(t, s.CreateAgent(ctx, stoppedAgent))

	// 1. Authorized top-level POST /api/v1/agents/{id}/interrupt forces idle by default.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/interrupt", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp agentinterrupt.Response
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "interrupted", resp.Status)
	assert.Equal(t, runningAgent.ID, resp.AgentID)
	assert.Equal(t, string(state.ActivityIdle), resp.Activity)
	assert.True(t, resp.ActivityUpdated)
	require.Len(t, disp.calls, 1)
	assert.Equal(t, runningAgent.ID, disp.calls[0].agentID)
	assert.True(t, disp.calls[0].cancelStatusRelay)

	updated, err := s.GetAgent(ctx, runningAgent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityIdle), updated.Activity)
	assert.Empty(t, updated.ToolName)

	// 2. Project-scoped route with forceIdle=false preserves activity.
	require.NoError(t, s.UpdateAgentStatus(ctx, runningAgent.ID, store.AgentStatusUpdate{
		Activity: string(state.ActivityThinking),
	}))
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+runningAgent.ID+"/interrupt", map[string]any{
		"forceIdle": false,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.False(t, resp.ActivityUpdated)
	assert.Equal(t, string(state.ActivityThinking), resp.Activity)
	require.Len(t, disp.calls, 2)
	assert.False(t, disp.calls[1].cancelStatusRelay)

	// 3. Shell harness returns 422 interrupt_unsupported.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+shellAgent.ID+"/interrupt", map[string]any{})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())

	// 4. Stopped agent returns 409 agent_not_running.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+stoppedAgent.ID+"/interrupt", map[string]any{})
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// 5. Unknown JSON field returns 400 invalid_request.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/interrupt", map[string]any{
		"keys": "C-c",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 6. Unauthenticated request returns 401.
	rec = doRequestNoAuth(t, srv, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/interrupt", nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())

	// 7. Unauthorized non-member user receives 403 (parity with /message).
	outsider := &store.User{
		ID:          tid("user-outsider-int"),
		Email:       "outsider-int@example.com",
		DisplayName: "Outsider",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, outsider))
	rec = doRequestAsUser(t, srv, outsider, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/interrupt", map[string]any{})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	recMsg := doRequestAsUser(t, srv, outsider, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/message", map[string]any{"message": "hi"})
	assert.Equal(t, recMsg.Code, rec.Code, "interrupt authz status must match /message")

	// 8. Sticky/error activity is preserved (not overwritten to idle) on interrupt.
	require.NoError(t, s.UpdateAgentStatus(ctx, runningAgent.ID, store.AgentStatusUpdate{
		Activity: string(state.ActivityCompleted),
	}))
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/interrupt", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.False(t, resp.ActivityUpdated)
	assert.Equal(t, string(state.ActivityCompleted), resp.Activity)
	require.Len(t, disp.calls, 3)
	assert.False(t, disp.calls[2].cancelStatusRelay)
	stillCompleted, err := s.GetAgent(ctx, runningAgent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityCompleted), stillCompleted.Activity)

	// 9. Federation visitors are rejected on both top-level and project-scoped interrupt routes
	// (both at routeGuard via srv.mux and defense-in-depth in handleAgentAction/handleProjectAgentAction).
	visitor := NewVisitorIdentity(tid("visitor-int"), "https://issuer.example.com", "sub-vis-int", "vis@example.com", "Visitor")
	for _, path := range []string{
		"/api/v1/agents/" + runningAgent.ID + "/interrupt",
		"/api/v1/projects/" + proj.ID + "/agents/" + runningAgent.ID + "/interrupt",
	} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req = req.WithContext(contextWithIdentity(req.Context(), visitor))
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code, "visitor must be rejected by routeGuard on %s: %s", path, w.Body.String())
	}
	{
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/interrupt", strings.NewReader("{}"))
		req = req.WithContext(contextWithIdentity(req.Context(), visitor))
		w := httptest.NewRecorder()
		srv.handleAgentAction(w, req, runningAgent.ID, api.AgentActionInterrupt)
		assert.Equal(t, http.StatusForbidden, w.Code, "visitor must be rejected by handleAgentAction: %s", w.Body.String())
	}
	{
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+runningAgent.ID+"/interrupt", strings.NewReader("{}"))
		req = req.WithContext(contextWithIdentity(req.Context(), visitor))
		w := httptest.NewRecorder()
		srv.handleProjectAgentAction(w, req, proj.ID, runningAgent.ID, api.AgentActionInterrupt)
		assert.Equal(t, http.StatusForbidden, w.Code, "visitor must be rejected by handleProjectAgentAction: %s", w.Body.String())
	}
	assert.Len(t, disp.calls, 3, "visitor requests must never dispatch interrupt")

	// 10. Delegated agent credentials are rejected on both top-level and project-scoped interrupt routes
	// (both at routeGuard via srv.mux and defense-in-depth in handleAgentAction/handleProjectAgentAction).
	delegated := NewDelegatedAgentIdentity(
		&store.AgentDelegatedCredential{
			ID:                        tid("cred-int"),
			ExchangeAgentCredentialID: "agent-cred-int",
			CeilingPermissionIDs:      []string{"agent.message"},
		},
		&store.AgentDelegationGrant{
			ID:             tid("grant-int"),
			AgentID:        runningAgent.ID,
			AgentProjectID: proj.ID,
			IssuerUserID:   tid("issuer-int"),
			BoundaryKind:   string(BoundaryKindHub),
		},
	)
	for _, path := range []string{
		"/api/v1/agents/" + runningAgent.ID + "/interrupt",
		"/api/v1/projects/" + proj.ID + "/agents/" + runningAgent.ID + "/interrupt",
	} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req = req.WithContext(contextWithIdentity(req.Context(), delegated))
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code, "delegated agent must be rejected by routeGuard on %s: %s", path, w.Body.String())
	}
	{
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/interrupt", strings.NewReader("{}"))
		req = req.WithContext(contextWithIdentity(req.Context(), delegated))
		w := httptest.NewRecorder()
		srv.handleAgentAction(w, req, runningAgent.ID, api.AgentActionInterrupt)
		assert.Equal(t, http.StatusForbidden, w.Code, "delegated agent must be rejected by handleAgentAction: %s", w.Body.String())
	}
	{
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+runningAgent.ID+"/interrupt", strings.NewReader("{}"))
		req = req.WithContext(contextWithIdentity(req.Context(), delegated))
		w := httptest.NewRecorder()
		srv.handleProjectAgentAction(w, req, proj.ID, runningAgent.ID, api.AgentActionInterrupt)
		assert.Equal(t, http.StatusForbidden, w.Code, "delegated agent must be rejected by handleProjectAgentAction: %s", w.Body.String())
	}
	assert.Len(t, disp.calls, 3, "delegated agent requests must never dispatch interrupt")

	// Verify both routes are absent from visitor and delegated-agent admission tables.
	_, byIDDelegated := agentDelegationAdmissionFor(http.MethodPost, DelegatedRouteID(AgentRouteActionInterrupt))
	assert.False(t, byIDDelegated)
	_, projDelegated := agentDelegationAdmissionFor(http.MethodPost, DelegatedRouteID(ProjectAgentRouteActionInterrupt))
	assert.False(t, projDelegated)

	// 11. Structured Hub audit record is persisted for interrupt invocations.
	assert.GreaterOrEqual(t, countAudits(t, s, "agent_interrupted", runningAgent.ID), 1,
		"expected agent_interrupted mutation audit record")

	// 12. Per-caller rate limiting returns 429 without dispatching to broker.
	require.NoError(t, s.UpdateAgentStatus(ctx, runningAgent.ID, store.AgentStatusUpdate{
		Activity: string(state.ActivityWorking),
	}))
	srv.chatSendLimiter = newChatSendLimiterWithRates(map[chatSenderClass]float64{
		chatSenderHuman: 1,
		chatSenderAgent: 1,
	}, nil)
	beforeRL := len(disp.calls)
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/interrupt", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, disp.calls, beforeRL+1)

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/interrupt", map[string]any{})
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	assert.Len(t, disp.calls, beforeRL+1, "rate-limited interrupt must not dispatch to broker")
}

func TestSpaceMembers_CanInterruptSerialization(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID:   tid("proj-members-int"),
		Name: "Members Int Project",
		Slug: "members-int-project",
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	claudeAgent := &store.Agent{
		ID:        tid("agent-members-claude"),
		Name:      "Claude",
		Slug:      "claude-agent",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		Activity:  string(state.ActivityWorking),
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
		},
	}
	require.NoError(t, s.CreateAgent(ctx, claudeAgent))

	shellAgent := &store.Agent{
		ID:        tid("agent-members-shell"),
		Name:      "Shell",
		Slug:      "shell-agent",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		Activity:  string(state.ActivityWorking),
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "shell",
		},
	}
	require.NoError(t, s.CreateAgent(ctx, shellAgent))

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/spaces/"+proj.ID+"/members", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Verify explicit non-omitempty serialization in raw JSON.
	rawBody := rec.Body.String()
	assert.True(t, strings.Contains(rawBody, `"canInterrupt":true`), "expected explicit canInterrupt:true in %s", rawBody)
	assert.True(t, strings.Contains(rawBody, `"canInterrupt":false`), "expected explicit canInterrupt:false in %s", rawBody)

	var parsed struct {
		Agents []struct {
			ID           string `json:"id"`
			CanInterrupt *bool  `json:"canInterrupt"`
		} `json:"agents"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &parsed))
	byID := map[string]*bool{}
	for _, a := range parsed.Agents {
		byID[a.ID] = a.CanInterrupt
	}
	require.NotNil(t, byID[claudeAgent.ID])
	assert.True(t, *byID[claudeAgent.ID])
	require.NotNil(t, byID[shellAgent.ID])
	assert.False(t, *byID[shellAgent.ID])
}
