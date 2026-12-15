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
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type snapshotRecordingBroker struct {
	server *httptest.Server

	mu          sync.Mutex
	calls       []string
	lastQuery   url.Values
	lastHeaders http.Header
	lastBody    []byte
	statusCode  int
	respBody    string
}

func newSnapshotRecordingBroker(t *testing.T, statusCode int, respBody string) *snapshotRecordingBroker {
	t.Helper()
	b := &snapshotRecordingBroker{
		statusCode: statusCode,
		respBody:   respBody,
	}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.calls = append(b.calls, r.Method+" "+r.URL.Path)
		b.lastQuery = r.URL.Query()
		b.lastHeaders = r.Header.Clone()
		b.lastBody = body
		code := b.statusCode
		out := b.respBody
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(out))
	}))
	t.Cleanup(b.server.Close)
	return b
}

func (b *snapshotRecordingBroker) setReply(code int, body string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.statusCode = code
	b.respBody = body
}

func (b *snapshotRecordingBroker) recordedCalls() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.calls...)
}

func TestSubstrateSnapshots_AuthzAndExperimentGate(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	broker := newSnapshotRecordingBroker(t, http.StatusOK, `{"atespace":"scion-p1","name":"warm-v1","published":false,"state":"SNAPSHOT_STORAGE_STATE_COMPLETED"}`)
	rb, project := newQuotaTestBrokerAndProject(t, s, "snap-authz")
	rb.Endpoint = broker.server.URL
	require.NoError(t, s.UpdateRuntimeBroker(ctx, rb))
	srv.SetDispatcher(NewHTTPAgentDispatcherWithClient(s, NewHTTPRuntimeBrokerClient(), false, nil))

	mkUser := func(id, email, sysRole string) *store.User {
		u := &store.User{
			ID:          tid(id),
			Email:       email,
			DisplayName: id,
			Role:        sysRole,
			Status:      "active",
			Created:     time.Now(),
		}
		require.NoError(t, s.CreateUser(ctx, u))
		ensureHubMembership(ctx, s, u.ID)
		return u
	}
	bindProjectRole := func(u *store.User, projectID, roleName string) {
		rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        "test",
		})
		require.NoError(t, err)
	}

	otherProject := &store.Project{
		ID:      tid("other-proj-snap"),
		Name:    "Other Snap Project",
		Slug:    "other-snap-project",
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, otherProject))

	hubAdmin := mkUser("snap-hadmin", "snap-hadmin@test.com", store.UserRoleMember)
	grantSystemRole(t, s, hubAdmin.ID, store.SystemRoleHubAdmin)
	projAdmin := mkUser("snap-padmin", "snap-padmin@test.com", store.UserRoleMember)
	owner := mkUser("snap-owner", "snap-owner@test.com", store.UserRoleMember)
	viewer := mkUser("snap-viewer", "snap-viewer@test.com", store.UserRoleMember)
	outsider := mkUser("snap-outsider", "snap-outsider@test.com", store.UserRoleMember)
	bindProjectRole(hubAdmin, project.ID, store.ProjectRoleOwner)
	bindProjectRole(projAdmin, project.ID, store.ProjectRoleOwner)
	bindProjectRole(projAdmin, otherProject.ID, store.ProjectRoleOwner)
	bindProjectRole(owner, project.ID, store.ProjectRoleMember)
	bindProjectRole(viewer, project.ID, store.ProjectRoleViewer)

	agent := &store.Agent{
		ID:              tid("agent-snap-1"),
		Slug:            "snap-1",
		Name:            "snap-1",
		ProjectID:       project.ID,
		OwnerID:         owner.ID,
		CreatedBy:       owner.ID,
		RuntimeBrokerID: rb.ID,
		Runtime:         "substrate",
		Phase:           string(state.PhaseRunning),
		RunID:           "run-snap-1",
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	paths := []struct {
		path string
		body any
	}{
		{"/api/v1/agents/" + agent.ID + "/snapshot-tag", SnapshotTagRequest{Name: "warm-v1"}},
		{"/api/v1/agents/" + agent.ID + "/revert", nil},
		{"/api/v1/projects/" + project.ID + "/agents/" + agent.Slug + "/snapshot-tag", SnapshotTagRequest{Name: "warm-v1"}},
		{"/api/v1/projects/" + project.ID + "/agents/" + agent.Slug + "/revert", nil},
	}

	// Experiment OFF (default):
	// - GET gets 405 Method Not Allowed
	// - Authorized POST gets 404 experiment_disabled
	// - Unauthorized POST gets 403
	// - Create agent with config.substrate.source_tag gets 412 experiment_disabled
	for _, p := range paths {
		rec := doRequestAsUser(t, srv, owner, http.MethodGet, p.path, nil)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "GET %s: %s", p.path, rec.Body.String())

		rec = doRequestAsUser(t, srv, owner, http.MethodPost, p.path, p.body)
		requireAPIError(t, rec, http.StatusNotFound, ErrCodeExperimentDisabled)

		rec = doRequestAsUser(t, srv, outsider, http.MethodPost, p.path, p.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "outsider POST %s: %s", p.path, rec.Body.String())
	}

	createBody := map[string]any{
		"name":            "forked-off",
		"projectId":       project.ID,
		"runtimeBrokerId": rb.ID,
		"provisionOnly":   true,
		"config": map[string]any{
			"substrate": map[string]any{"source_tag": "warm-v1"},
		},
	}
	rec := doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/agents", createBody)
	requireAPIError(t, rec, http.StatusPreconditionFailed, ErrCodeExperimentDisabled)

	// Enable hub.substrate_snapshots.
	setExperimentOverrides(t, srv, map[string]bool{experiments.SubstrateSnapshots: true})

	// Invalid source_tag rejected with 400 validation_error.
	badCreateBody := map[string]any{
		"name":            "forked-bad-tag",
		"projectId":       project.ID,
		"runtimeBrokerId": rb.ID,
		"provisionOnly":   true,
		"config": map[string]any{
			"substrate": map[string]any{"source_tag": "../escape/tag"},
		},
	}
	rec = doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/agents", badCreateBody)
	requireAPIError(t, rec, http.StatusBadRequest, ErrCodeValidationError)

	// Viewer and outsider denied 403 on all four routes.
	for _, u := range []*store.User{viewer, outsider} {
		for _, p := range paths {
			rec = doRequestAsUser(t, srv, u, http.MethodPost, p.path, p.body)
			assert.Equal(t, http.StatusForbidden, rec.Code, "%s POST %s: %s", u.Email, p.path, rec.Body.String())
		}
	}

	// Scoped UAT without agent:lifecycle is denied 403; UAT with agent:lifecycle
	// bound to this project succeeds; UAT bound to another project is denied 403.
	noLifecycleUAT := mintScopedUAT(t, srv, projAdmin.ID, project.ID, []string{"agent:read"})
	lifecycleUAT := mintScopedUAT(t, srv, projAdmin.ID, project.ID, []string{"agent:lifecycle"})
	otherProjUAT := mintScopedUAT(t, srv, projAdmin.ID, otherProject.ID, []string{"agent:lifecycle"})

	// Session owner can also drive all four routes directly once enabled.
	for _, p := range paths {
		rec = doRequestAsUser(t, srv, owner, http.MethodPost, p.path, p.body)
		assert.Equal(t, http.StatusOK, rec.Code, "owner session POST %s: %s", p.path, rec.Body.String())

		rec = doRequestWithToken(t, srv, noLifecycleUAT, http.MethodPost, p.path, p.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "no-lifecycle UAT POST %s: %s", p.path, rec.Body.String())

		rec = doRequestWithToken(t, srv, otherProjUAT, http.MethodPost, p.path, p.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "other-project UAT POST %s: %s", p.path, rec.Body.String())

		rec = doRequestWithToken(t, srv, lifecycleUAT, http.MethodPost, p.path, p.body)
		assert.Equal(t, http.StatusOK, rec.Code, "lifecycle UAT POST %s: %s", p.path, rec.Body.String())
	}

	// Published cross-atespace tags require hub.config.update from a human principal.
	pubBody := SnapshotTagRequest{Name: "warm-pub", Published: true}
	rec = doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", pubBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "non-admin published tag must be forbidden: %s", rec.Body.String())

	// Agent principal with lifecycle scope can create private tag, but CANNOT create published tag.
	agentTok := mintRecordedMaterialToken(t, srv, s, agent.ID, project.ID, []AgentTokenScope{ScopeAgentLifecycle}, []string{owner.ID})
	rec = doRequestWithToken(t, srv, agentTok, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", pubBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "agent principal published tag must be forbidden: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, agentTok, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", SnapshotTagRequest{Name: "agent-priv"})
	assert.Equal(t, http.StatusOK, rec.Code, "agent principal private tag should succeed: %s", rec.Body.String())

	// Hub admin with hub.config.update CAN create published tag, and UAT
	// boundaries are enforced:
	//   - project-bounded UAT for hubAdmin: denied 403 for published: true
	//   - hub-bounded UAT for hubAdmin missing hub_config:update: denied 403
	//   - hub-bounded UAT for hubAdmin carrying hub_config:update: allowed 200
	broker.setReply(http.StatusOK, `{"atespace":"scion-p1","name":"warm-pub","published":true,"state":"SNAPSHOT_STORAGE_STATE_COMPLETED"}`)
	projAdminUAT := mintScopedUAT(t, srv, hubAdmin.ID, project.ID, []string{"agent:lifecycle"})
	hubNoCfgUAT := mintHubConfigToken(t, srv, hubAdmin.ID, hubBoundary(), "agent:lifecycle")
	hubWithCfgUAT := mintHubConfigToken(t, srv, hubAdmin.ID, hubBoundary(), "agent:lifecycle", "hub_config:update")

	rec = doRequestWithToken(t, srv, projAdminUAT, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", pubBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "project-bounded UAT published tag must be forbidden: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, hubNoCfgUAT, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", pubBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "hub UAT without hub_config:update must be forbidden: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, hubWithCfgUAT, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", pubBody)
	require.Equal(t, http.StatusOK, rec.Code, "hub UAT with hub_config:update should succeed: %s", rec.Body.String())

	rec = doRequestAsUser(t, srv, hubAdmin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", pubBody)
	require.Equal(t, http.StatusOK, rec.Code, "hub admin published tag: %s", rec.Body.String())
	var tagResp SnapshotTagResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tagResp))
	require.NotNil(t, tagResp.Tag)
	assert.True(t, tagResp.Tag.Published)
	assert.Equal(t, "warm-pub", tagResp.Tag.Name)
}

func TestSubstrateSnapshots_DispatchStateTransitionAndErrors(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.SubstrateSnapshots: true})

	broker := newSnapshotRecordingBroker(t, http.StatusOK, `{"atespace":"scion-p1","name":"warm-v1","published":false,"template":"tmpl-uid-1","state":"SNAPSHOT_STORAGE_STATE_COMPLETED"}`)
	_, rb, agent := setupOnlineBrokerAgent(t, s, "snap-dispatch")
	rb.Endpoint = broker.server.URL
	require.NoError(t, s.UpdateRuntimeBroker(ctx, rb))
	require.NoError(t, s.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  rb.ID,
		SecretKey: []byte("test-secret-key-32-bytes-long!!!"),
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		Status:    store.BrokerSecretStatusActive,
		CreatedAt: time.Now(),
	}))
	_, err := s.SetAgentRunID(ctx, agent.ID, "run-snap-dispatch", nil)
	require.NoError(t, err)
	agent, err = s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)

	srv.SetDispatcher(NewHTTPAgentDispatcherWithClient(s, NewAuthenticatedBrokerClient(s, false), false, nil))

	admin := &store.User{
		ID:          tid("snap-disp-admin"),
		Email:       "snap-disp-admin@test.com",
		DisplayName: "admin",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, admin))
	ensureHubMembership(ctx, s, admin.ID)
	grantSystemRole(t, s, admin.ID, store.SystemRoleHubAdmin)
	ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      admin.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          agent.ProjectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	// Record RunIntentRunning before error-mapping checks so we prove failed
	// dispatches restore RunIntentRunning rather than leaving RunIntentStopped
	// for intent_stop_backstop to kill the still-running agent (P0-2).
	_, _, err = s.SwapRunIntent(ctx, agent.ID, store.RunIntentRunning)
	require.NoError(t, err)

	// A Docker check is refused before its run intent changes or the broker
	// is called. The ordinary agent is restored for the cases below.
	check, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	ordinary := check.AppliedConfig
	check.AppliedConfig = &store.AgentAppliedConfig{DockerCheck: true}
	require.NoError(t, s.UpdateAgent(ctx, check))
	for _, refused := range []*httptest.ResponseRecorder{
		doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", SnapshotTagRequest{Name: "warm-v1"}),
		doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/revert", nil),
	} {
		requireAPIError(t, refused, http.StatusConflict, ErrCodeConflict)
		assert.Contains(t, refused.Body.String(), "Docker checks")
	}
	check, err = s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RunIntentRunning, check.RunIntent, "a refused check must keep its run intent")
	assert.Empty(t, broker.recordedCalls(), "a refused check must not reach the broker")
	check.AppliedConfig = ordinary
	require.NoError(t, s.UpdateAgent(ctx, check))

	broker.setReply(http.StatusConflict, `{"error":{"code":"conflict","message":"tag already exists"}}`)
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", SnapshotTagRequest{Name: "warm-v1"})
	requireAPIError(t, rec, http.StatusConflict, ErrCodeConflict)
	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RunIntentRunning, got.RunIntent, "failed snapshot-tag must restore prior RunIntentRunning")

	broker.setReply(http.StatusNotImplemented, `{"error":{"code":"snapshot_not_implemented","message":"unsupported"}}`)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/revert", nil)
	requireAPIError(t, rec, http.StatusNotImplemented, ErrCodeNotImplemented)
	got, err = s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RunIntentRunning, got.RunIntent, "failed revert must restore prior RunIntentRunning")

	// Non-JSON 409 broker error must not leak raw gRPC/internal text in body.
	broker.setReply(http.StatusConflict, `rpc error: code = FailedPrecondition desc = worker-pod-7f8a gs://internal-substrate-bucket/snaps/abc`)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/revert", nil)
	requireAPIError(t, rec, http.StatusConflict, ErrCodeConflict)
	assert.NotContains(t, rec.Body.String(), "worker-pod-7f8a")
	assert.NotContains(t, rec.Body.String(), "gs://internal-substrate-bucket")
	assert.NotContains(t, rec.Body.String(), "FailedPrecondition")

	// 500 broker error must not leak internal Go/broker transport details in body (P1-7).
	broker.setReply(http.StatusInternalServerError, `{"error":{"code":"runtime_error","message":"internal-secret-backend-detail"}}`)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/revert", nil)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.NotContains(t, rec.Body.String(), "internal-secret-backend-detail")

	broker.setReply(http.StatusNotFound, `{"error":{"code":"`+api.BrokerErrorCodeRunMismatch+`","message":"run changed"}}`)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/revert", nil)
	requireAPIError(t, rec, http.StatusConflict, ErrCodeConflict)

	// Restore phase=running and verify SnapshotTag dispatches to broker with
	// runId, signs with HMAC, and transitions agent to suspended.
	broker.setReply(http.StatusOK, `{"atespace":"scion-p1","name":"warm-v1","published":false,"template":"tmpl-uid-1","state":"SNAPSHOT_STORAGE_STATE_COMPLETED"}`)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", SnapshotTagRequest{Name: "warm-v1"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var tagResp SnapshotTagResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tagResp))
	require.NotNil(t, tagResp.Agent)
	require.NotNil(t, tagResp.Tag)
	assert.Equal(t, string(state.PhaseSuspended), tagResp.Agent.Phase)
	assert.Equal(t, "warm-v1", tagResp.Tag.Name)
	assert.Equal(t, "tmpl-uid-1", tagResp.Tag.Template)
	assert.Contains(t, broker.recordedCalls(), "POST /api/v1/agents/"+agent.Slug+"/snapshot-tag")
	assert.Equal(t, "run-snap-dispatch", broker.lastQuery.Get("runId"))
	assert.NotEmpty(t, broker.lastHeaders.Get(apiclient.HeaderSignature), "broker call should carry HMAC signature")

	got, err = s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseSuspended), got.Phase)
	assert.Equal(t, string(state.SuspendReasonUser), got.SuspendReason)

	// Revert dispatches to broker and transitions agent to suspended.
	broker.setReply(http.StatusOK, `{"reverted":true}`)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/revert", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var revResp RevertAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &revResp))
	assert.True(t, revResp.Reverted)
	require.NotNil(t, revResp.Agent)
	assert.Equal(t, string(state.PhaseSuspended), revResp.Agent.Phase)
	assert.Contains(t, broker.recordedCalls(), "POST /api/v1/agents/"+agent.Slug+"/revert")
	assert.NotEmpty(t, broker.lastHeaders.Get(apiclient.HeaderSignature), "broker revert call should carry HMAC signature")

	// Never-suspend policy enforcement on snapshot-tag and revert (P1-1).
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SubstrateSnapshots: true,
		experiments.NeverSuspend:       true,
	})
	rec = doRequestAsUser(t, srv, admin, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]any{
		"suspendPolicy": store.SuspendPolicyNever,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Human without force=true is rejected with 409 agent_never_suspend.
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", SnapshotTagRequest{Name: "warm-ns"})
	requireAPIError(t, rec, http.StatusConflict, ErrCodeAgentNeverSuspend)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/revert", nil)
	requireAPIError(t, rec, http.StatusConflict, ErrCodeAgentNeverSuspend)

	// Agent principal even with force=true is denied with 403 force_suspend_forbidden.
	agentTok := mintRecordedMaterialToken(t, srv, s, agent.ID, agent.ProjectID, []AgentTokenScope{ScopeAgentLifecycle}, []string{admin.ID})
	rec = doRequestWithToken(t, srv, agentTok, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", SnapshotTagRequest{Name: "warm-ns", Force: true})
	requireAPIError(t, rec, http.StatusForbidden, ErrCodeForceSuspendForbidden)

	// Human with force=true succeeds, and Force is NOT forwarded on broker wire body.
	broker.setReply(http.StatusOK, `{"atespace":"scion-p1","name":"warm-ns","published":false,"state":"SNAPSHOT_STORAGE_STATE_COMPLETED"}`)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", SnapshotTagRequest{Name: "warm-ns", Force: true})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, string(broker.lastBody), "force")

	broker.setReply(http.StatusOK, `{"reverted":true}`)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/revert", RevertAgentRequest{Force: true})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// PhaseError revert must clear stale crash Message, ExitCode, and ExitReason
	// in both the HTTP response and the persisted store row.
	rec = doRequestAsUser(t, srv, admin, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]any{
		"suspendPolicy": store.SuspendPolicyAuto,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	crashCode := 137
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseError),
		Message:    "Agent crashed with exit code 137",
		ExitCode:   &crashCode,
		ExitReason: "oom",
	}))
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/revert", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var errRevertResp RevertAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errRevertResp))
	require.NotNil(t, errRevertResp.Agent)
	assert.Equal(t, string(state.PhaseSuspended), errRevertResp.Agent.Phase)
	assert.Empty(t, errRevertResp.Agent.Message)
	assert.Nil(t, errRevertResp.Agent.ExitCode)
	assert.Empty(t, errRevertResp.Agent.ExitReason)
	got, err = s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseSuspended), got.Phase)
	assert.Empty(t, got.Message)
	assert.Nil(t, got.ExitCode)
	assert.Empty(t, got.ExitReason)

	// Phase guard: stopped agents cannot be snapshot-tagged or reverted.
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseStopped),
	}))
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/snapshot-tag", SnapshotTagRequest{Name: "warm-stopped"})
	requireAPIError(t, rec, http.StatusBadRequest, ErrCodeValidationError)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agent.ID+"/revert", nil)
	requireAPIError(t, rec, http.StatusBadRequest, ErrCodeValidationError)
}

func TestSubstrateSnapshots_HybridAndControlChannelRouting(t *testing.T) {
	ctx := context.Background()
	broker := newSnapshotRecordingBroker(t, http.StatusOK, `{"atespace":"scion-p1","name":"hybrid-v1","published":false,"state":"SNAPSHOT_STORAGE_STATE_COMPLETED"}`)

	mgr := NewControlChannelManager(DefaultControlChannelConfig(), slog.Default())
	hybrid := NewHybridBrokerClient(mgr, NewHTTPRuntimeBrokerClient(), nil, false)

	// No local control channel and no HTTP endpoint -> ErrLifecycleDeferred.
	_, err := hybrid.SnapshotTagAgent(ctx, "broker-remote", "", "slug-1", "proj-1", "run-1", SnapshotTagRequest{Name: "hybrid-v1"})
	assert.ErrorIs(t, err, ErrLifecycleDeferred)
	err = hybrid.RevertAgent(ctx, "broker-remote", "", "slug-1", "proj-1", "run-1")
	assert.ErrorIs(t, err, ErrLifecycleDeferred)

	// HTTP endpoint route delegates cleanly to HTTP client.
	info, err := hybrid.SnapshotTagAgent(ctx, "broker-http", broker.server.URL, "slug-1", "proj-1", "run-1", SnapshotTagRequest{Name: "hybrid-v1", Force: true})
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, "hybrid-v1", info.Name)
	assert.NotContains(t, string(broker.lastBody), "force")

	broker.setReply(http.StatusOK, `{"reverted":true}`)
	require.NoError(t, hybrid.RevertAgent(ctx, "broker-http", broker.server.URL, "slug-1", "proj-1", "run-1"))

	// ControlChannelBrokerClient directly with no connected broker returns error.
	cc := NewControlChannelBrokerClient(mgr, nil, false)
	_, err = cc.SnapshotTagAgent(ctx, "broker-absent", "", "slug-1", "proj-1", "run-1", SnapshotTagRequest{Name: "cc-v1"})
	require.Error(t, err)
	err = cc.RevertAgent(ctx, "broker-absent", "", "slug-1", "proj-1", "run-1")
	require.Error(t, err)
}

type hubTestSnapshotRuntime struct {
	*scionrt.MockRuntime
	createTagErr error
	revertErr    error
}

func (r *hubTestSnapshotRuntime) SnapshotTagSupported() bool { return true }
func (r *hubTestSnapshotRuntime) RevertSupported() bool      { return true }
func (r *hubTestSnapshotRuntime) CreateTag(context.Context, scionrt.RunRef, scionrt.CreateSnapshotTagOptions) (*scionrt.SnapshotTagInfo, error) {
	return nil, r.createTagErr
}
func (r *hubTestSnapshotRuntime) GetTag(context.Context, string, string) (*scionrt.SnapshotTagInfo, error) {
	return nil, nil
}
func (r *hubTestSnapshotRuntime) ListTags(context.Context, string) ([]scionrt.SnapshotTagInfo, error) {
	return nil, nil
}
func (r *hubTestSnapshotRuntime) DeleteTag(context.Context, string, string) error { return nil }
func (r *hubTestSnapshotRuntime) Revert(context.Context, scionrt.RunRef) error    { return r.revertErr }

// TestSubstrateSnapshots_BrokerToHubConflictMasking verifies end-to-end across
// runtimebroker and Hub WriteSnapshotDispatchError that raw Substrate gRPC
// FailedPrecondition details and internal <atespace>/<actor> IDs are masked
// before reaching external HTTP 409 callers.
func TestSubstrateSnapshots_BrokerToHubConflictMasking(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setExperimentOverrides(t, srv, map[string]bool{experiments.SubstrateSnapshots: true})

	project := &store.Project{ID: tid("proj-snap-mask"), Name: "SnapMask", Slug: "snap-mask"}
	require.NoError(t, s.CreateProject(ctx, project))

	rawGRPC := status.Error(codes.FailedPrecondition, "worker-pod-7f8a: no local snapshot at gs://internal-substrate-bucket/snaps/abc")
	rt := &hubTestSnapshotRuntime{
		MockRuntime: &scionrt.MockRuntime{
			NameFunc: func() string { return "substrate" },
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{{
					ID:              "scion-proj/dev-mask",
					ContainerID:     "scion-proj/dev-mask",
					Name:            "dev-mask",
					Slug:            "dev-mask",
					Project:         project.Slug,
					ContainerStatus: "running",
					Runtime:         "substrate",
					Labels: map[string]string{
						"scion.name":               "dev-mask",
						projectkeys.LabelProjectID: project.ID,
						api.LabelRunID:             "run-mask-1",
					},
				}}, nil
			},
		},
		createTagErr: fmt.Errorf("substrate: tag scion-proj/warm-v1: %w (worker-pod-9a1b gs://internal-snap-bucket/tags/warm-v1)", scionrt.ErrTagAlreadyExists),
		revertErr:    fmt.Errorf("substrate: revert actor scion-proj/dev-mask: %w (%v)", scionrt.ErrRevertPrecondition, rawGRPC),
	}

	brokerCfg := runtimebroker.DefaultServerConfig()
	brokerCfg.BrokerAuthEnabled = false
	brokerSrv := runtimebroker.New(brokerCfg, agent.NewManager(rt), rt, config.RuntimeBuildRecord{})
	brokerHTTP := httptest.NewServer(brokerSrv.Handler())
	defer brokerHTTP.Close()

	brokerID := tid("broker-snap-mask")
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:       brokerID,
		Name:     "snap-mask-broker",
		Slug:     "snap-mask-broker",
		Status:   store.BrokerStatusOnline,
		Endpoint: brokerHTTP.URL,
	}))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   brokerID,
		BrokerName: "snap-mask-broker",
		Status:     store.BrokerStatusOnline,
	}))

	ag := &store.Agent{
		ID:              tid("agent-snap-mask"),
		Slug:            "dev-mask",
		Name:            "dev-mask",
		ProjectID:       project.ID,
		RuntimeBrokerID: brokerID,
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	_, err := s.SetAgentRunID(ctx, ag.ID, "run-mask-1", nil)
	require.NoError(t, err)
	srv.SetDispatcher(NewHTTPAgentDispatcherWithClient(s, NewHTTPRuntimeBrokerClient(), false, nil))

	admin := &store.User{
		ID:          tid("snap-mask-admin"),
		Email:       "snap-mask-admin@test.com",
		DisplayName: "admin",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, admin))
	ensureHubMembership(ctx, s, admin.ID)
	grantSystemRole(t, s, admin.ID, store.SystemRoleHubAdmin)
	ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      admin.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          project.ID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	// Revert 409 must return curated precondition message without leaking gRPC or internal ID details.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+ag.ID+"/revert", nil)
	requireAPIError(t, rec, http.StatusConflict, ErrCodeConflict)
	assert.Contains(t, rec.Body.String(), scionrt.ErrRevertPrecondition.Error())
	assert.NotContains(t, rec.Body.String(), "worker-pod-7f8a")
	assert.NotContains(t, rec.Body.String(), "gs://internal-substrate-bucket")
	assert.NotContains(t, rec.Body.String(), "FailedPrecondition")
	assert.NotContains(t, rec.Body.String(), "scion-proj/dev-mask")

	// Snapshot-tag 409 must return curated tag-exists message without leaking internal details.
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+ag.ID+"/snapshot-tag", SnapshotTagRequest{Name: "warm-v1"})
	requireAPIError(t, rec, http.StatusConflict, ErrCodeConflict)
	assert.Contains(t, rec.Body.String(), `snapshot tag \"warm-v1\" already exists`)
	assert.NotContains(t, rec.Body.String(), "worker-pod-9a1b")
	assert.NotContains(t, rec.Body.String(), "gs://internal-snap-bucket")
	assert.NotContains(t, rec.Body.String(), "scion-proj")
}
