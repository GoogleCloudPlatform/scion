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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAgentGet_KubernetesIdentityVisibility verifies server-side redaction of
// effectiveConfig.kubernetesIdentity across privileged and non-privileged
// principals, non-user principals (agent, broker), wrong-project admins,
// list endpoints, and stale runs after restart/resume (ptone/scion#3935).
func TestAgentGet_KubernetesIdentityVisibility(t *testing.T) {
	srv, s, alice, bob, project := setupDemoPolicyTest(t)
	ctx := context.Background()

	// Create a second project where bob is project-owner (wrong-project admin test).
	otherProject := &store.Project{
		ID:      tid("project-other-k8s-id"),
		Slug:    "project-other-k8s-id",
		Name:    "Other Project",
		OwnerID: bob.ID,
	}
	require.NoError(t, s.CreateProject(ctx, otherProject))

	// Create users with each role tier:
	// - projectAdmin: project-admin on project
	// - hubAdmin: system hub-admin (not super-admin)
	// - superAdmin: system super-admin
	// - viewer: project-viewer on project
	projectAdminID := tid("user-proj-admin-k8s")
	createTestUserWithProjectRole(t, s, projectAdminID, "proj-admin-k8s@example.com", project.ID, store.ProjectRoleAdmin)
	projectAdmin, err := s.GetUser(ctx, projectAdminID)
	require.NoError(t, err)

	hubAdminID := tid("user-hub-admin-k8s")
	createTestUserWithRole(t, s, hubAdminID, "hub-admin-k8s@example.com", store.UserRoleMember, store.SystemRoleHubAdmin)
	hubAdmin, err := s.GetUser(ctx, hubAdminID)
	require.NoError(t, err)
	// hub-admin does not hold system-wide agent.read; pair with project-viewer
	// so hub-admin can GET the agent, then verify hub-admin's project.update
	// grants cluster identity visibility (unlike a plain project-viewer).
	createTestUserWithProjectRole(t, s, hubAdmin.ID, hubAdmin.Email, project.ID, store.ProjectRoleViewer)

	superAdminID := tid("user-super-admin-k8s")
	createTestUserWithRole(t, s, superAdminID, "super-admin-k8s@example.com", store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	superAdmin, err := s.GetUser(ctx, superAdminID)
	require.NoError(t, err)

	viewerID := tid("user-proj-viewer-k8s")
	createTestUserWithProjectRole(t, s, viewerID, "proj-viewer-k8s@example.com", project.ID, store.ProjectRoleViewer)
	viewer, err := s.GetUser(ctx, viewerID)
	require.NoError(t, err)

	// Give bob project-member on project (and owner of the agent below, to prove
	// even an agent's own non-admin creator does not see cluster internals,
	// and being owner of otherProject does not grant cluster visibility here).
	createTestUserWithProjectRole(t, s, bob.ID, bob.Email, project.ID, store.ProjectRoleMember)

	// Ensure broker exists.
	broker := &store.RuntimeBroker{
		ID:     tid("broker-k8s-id"),
		Name:   "k8s-broker",
		Slug:   "k8s-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	agent := &store.Agent{
		ID:              tid("agent-k8s-id"),
		Slug:            "agent-k8s-id",
		Name:            "agent-k8s-id",
		ProjectID:       project.ID,
		OwnerID:         bob.ID,
		Runtime:         "kubernetes",
		RuntimeBrokerID: broker.ID,
		RunID:           "run-k8s-1",
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	_, err = s.SetAgentRunID(ctx, agent.ID, "run-k8s-1", nil)
	require.NoError(t, err)

	// Record effective config through the production launch-report echo path.
	srv.recordLaunchReportEcho(ctx, agent.ID, broker.ID, "launch-1", &RemoteAgentInfo{
		RunID:       "run-k8s-1",
		Runtime:     "kubernetes",
		BrokerBuild: "v1.2.3",
		MaxTurns:    40,
		KubernetesIdentity: &api.AgentKubernetesIdentity{
			Namespace:          "scion-prod-ns",
			ServiceAccountName: "agent-worker-ksa",
			GCPServiceAccount:  "worker@prod-proj.iam.gserviceaccount.com",
			MetadataMode:       store.GCPMetadataModeAssign,
		},
	})

	// Verify it was persisted in store.AgentEffectiveConfig.
	stored, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.EffectiveConfig)
	require.NotNil(t, stored.EffectiveConfig.KubernetesIdentity)

	// Privileged viewers MUST see kubernetesIdentity.
	for _, tc := range []struct {
		name string
		user *store.User
	}{
		{"super-admin", superAdmin},
		{"hub-admin", hubAdmin},
		{"project-owner", alice},
		{"project-admin", projectAdmin},
	} {
		t.Run("privileged/"+tc.name, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, tc.user, http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var got AgentWithCapabilities
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			require.NotNil(t, got.EffectiveConfig)
			assert.Equal(t, 40, got.EffectiveConfig.MaxTurns)
			require.NotNil(t, got.EffectiveConfig.KubernetesIdentity, "%s must see kubernetesIdentity", tc.name)
			assert.Equal(t, "scion-prod-ns", got.EffectiveConfig.KubernetesIdentity.Namespace)
			assert.Equal(t, "agent-worker-ksa", got.EffectiveConfig.KubernetesIdentity.ServiceAccountName)
			assert.Equal(t, "worker@prod-proj.iam.gserviceaccount.com", got.EffectiveConfig.KubernetesIdentity.GCPServiceAccount)
			assert.Equal(t, store.GCPMetadataModeAssign, got.EffectiveConfig.KubernetesIdentity.MetadataMode)
		})
	}

	// Non-privileged viewers MUST NOT see kubernetesIdentity (redacted server-side).
	for _, tc := range []struct {
		name string
		user *store.User
	}{
		{"project-member-and-agent-owner-also-other-project-owner", bob},
		{"project-viewer", viewer},
	} {
		t.Run("non-privileged/"+tc.name, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, tc.user, http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			rawBody := rec.Body.String()
			var got AgentWithCapabilities
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			require.NotNil(t, got.EffectiveConfig, "effective limits remain visible")
			assert.Equal(t, 40, got.EffectiveConfig.MaxTurns)
			assert.Nil(t, got.EffectiveConfig.KubernetesIdentity, "%s must not see kubernetesIdentity", tc.name)
			assert.NotContains(t, rawBody, "kubernetesIdentity")
			assert.NotContains(t, rawBody, "scion-prod-ns")
			assert.NotContains(t, rawBody, "agent-worker-ksa")
			assert.NotContains(t, rawBody, "worker@prod-proj.iam.gserviceaccount.com")
		})
	}

	// Non-user principals: AgentIdentity (self) and BrokerIdentity MUST NOT see kubernetesIdentity.
	// Use a read-scoped AgentIdentity (ScopeProjectRead) so GET /api/v1/agents/{id}
	// succeeds with 200 OK and actually executes writeAgentResponse and
	// callerCanViewAgentClusterIdentity (rather than failing at checkAgentReadScope).
	t.Run("agent-principal-self", func(t *testing.T) {
		agentIdent := GetIdentityFromContext(agentContextWithScopes(agent.ID, agent.ProjectID, []AgentTokenScope{ScopeProjectRead}))
		rec := doRequestAsIdentity(t, srv, agentIdent, http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		rawBody := rec.Body.String()
		var got AgentWithCapabilities
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.NotNil(t, got.EffectiveConfig, "effective limits remain visible on self-read")
		assert.Equal(t, 40, got.EffectiveConfig.MaxTurns)
		assert.Nil(t, got.EffectiveConfig.KubernetesIdentity, "agent principal must not see kubernetesIdentity")
		assert.NotContains(t, rawBody, "kubernetesIdentity")
		assert.NotContains(t, rawBody, "scion-prod-ns")
		assert.NotContains(t, rawBody, "agent-worker-ksa")
		assert.NotContains(t, rawBody, "worker@prod-proj.iam.gserviceaccount.com")
	})

	t.Run("broker-principal", func(t *testing.T) {
		brokerIdent := NewBrokerIdentity(broker.ID)
		rec := doRequestAsIdentity(t, srv, brokerIdent, http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		rawBody := rec.Body.String()
		assert.NotContains(t, rawBody, "kubernetesIdentity")
		assert.NotContains(t, rawBody, "scion-prod-ns")
		assert.NotContains(t, rawBody, "agent-worker-ksa")
		assert.NotContains(t, rawBody, "worker@prod-proj.iam.gserviceaccount.com")
		assert.False(t, srv.callerCanViewAgentClusterIdentity(ctx, brokerIdent, stored), "broker identity must fail closed in callerCanViewAgentClusterIdentity")
	})

	// Project-scoped single-agent GET uses the same writeAgentGetResponse gate.
	t.Run("project-scoped-get/privileged/project-owner", func(t *testing.T) {
		rec := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/projects/"+project.ID+"/agents/"+agent.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var got AgentWithCapabilities
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.NotNil(t, got.EffectiveConfig)
		assert.Equal(t, 40, got.EffectiveConfig.MaxTurns)
		require.NotNil(t, got.EffectiveConfig.KubernetesIdentity)
		assert.Equal(t, "scion-prod-ns", got.EffectiveConfig.KubernetesIdentity.Namespace)
		assert.Equal(t, "agent-worker-ksa", got.EffectiveConfig.KubernetesIdentity.ServiceAccountName)
		assert.Equal(t, "worker@prod-proj.iam.gserviceaccount.com", got.EffectiveConfig.KubernetesIdentity.GCPServiceAccount)
		assert.Equal(t, store.GCPMetadataModeAssign, got.EffectiveConfig.KubernetesIdentity.MetadataMode)
	})

	t.Run("project-scoped-get/non-privileged/project-member", func(t *testing.T) {
		rec := doRequestAsUser(t, srv, bob, http.MethodGet, "/api/v1/projects/"+project.ID+"/agents/"+agent.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		rawBody := rec.Body.String()
		var got AgentWithCapabilities
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.NotNil(t, got.EffectiveConfig)
		assert.Equal(t, 40, got.EffectiveConfig.MaxTurns)
		assert.Nil(t, got.EffectiveConfig.KubernetesIdentity)
		assert.NotContains(t, rawBody, "kubernetesIdentity")
		assert.NotContains(t, rawBody, "scion-prod-ns")
		assert.NotContains(t, rawBody, "agent-worker-ksa")
		assert.NotContains(t, rawBody, "worker@prod-proj.iam.gserviceaccount.com")
	})

	// Read-only UAT (ScopedUserIdentity without project:update) held by project-owner
	// must succeed with 200 OK and redact kubernetesIdentity.
	t.Run("read-only-uat/project-owner", func(t *testing.T) {
		readOnlyUAT := NewScopedUserIdentity(authUser(alice), project.ID, []string{"agent:read"})
		rec := doRequestAsIdentity(t, srv, readOnlyUAT, http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		rawBody := rec.Body.String()
		var got AgentWithCapabilities
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.NotNil(t, got.EffectiveConfig)
		assert.Equal(t, 40, got.EffectiveConfig.MaxTurns)
		assert.Nil(t, got.EffectiveConfig.KubernetesIdentity, "read-only UAT without project:update must not see kubernetesIdentity")
		assert.NotContains(t, rawBody, "kubernetesIdentity")
		assert.NotContains(t, rawBody, "scion-prod-ns")
		assert.NotContains(t, rawBody, "agent-worker-ksa")
		assert.NotContains(t, rawBody, "worker@prod-proj.iam.gserviceaccount.com")
	})

	// View-As-Member clamps hub-admin so it retains its project-viewer read access
	// (200 OK) while losing hub-admin project.update and kubernetesIdentity visibility.
	t.Run("view-as-member/hub-admin", func(t *testing.T) {
		vamUser := NewAuthenticatedUser(hubAdmin.ID, hubAdmin.Email, hubAdmin.DisplayName, hubAdmin.Role, string(ClientTypeWeb)).WithViewAsMember()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
		reqCtx := contextWithIdentity(req.Context(), vamUser)
		reqCtx = contextWithViewAsMember(reqCtx, hubAdmin.ID)
		req = req.WithContext(reqCtx)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		rawBody := rec.Body.String()
		var got AgentWithCapabilities
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.NotNil(t, got.EffectiveConfig)
		assert.Equal(t, 40, got.EffectiveConfig.MaxTurns)
		assert.Nil(t, got.EffectiveConfig.KubernetesIdentity, "View-As-Member hub-admin must not see kubernetesIdentity")
		assert.NotContains(t, rawBody, "kubernetesIdentity")
		assert.NotContains(t, rawBody, "scion-prod-ns")
		assert.NotContains(t, rawBody, "agent-worker-ksa")
		assert.NotContains(t, rawBody, "worker@prod-proj.iam.gserviceaccount.com")
	})

	// Unauthenticated caller must receive 401 and no cluster identity leak.
	t.Run("unauthenticated", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		rawBody := rec.Body.String()
		assert.NotContains(t, rawBody, "kubernetesIdentity")
		assert.NotContains(t, rawBody, "scion-prod-ns")
		assert.NotContains(t, rawBody, "agent-worker-ksa")
		assert.NotContains(t, rawBody, "worker@prod-proj.iam.gserviceaccount.com")
	})

	// List endpoints MUST NOT leak kubernetesIdentity even to super-admin (scope: Agent Detail ONLY).
	t.Run("list-endpoints-never-include-kubernetesIdentity", func(t *testing.T) {
		for _, path := range []string{
			"/api/v1/agents",
			"/api/v1/projects/" + project.ID + "/agents",
		} {
			rec := doRequestAsUser(t, srv, superAdmin, http.MethodGet, path, nil)
			require.Equal(t, http.StatusOK, rec.Code, "GET %s: %s", path, rec.Body.String())
			body := rec.Body.String()
			assert.Contains(t, body, agent.ID, "GET %s must include the agent", path)
			assert.NotContains(t, body, "kubernetesIdentity", "GET %s must not expose kubernetesIdentity", path)
			assert.NotContains(t, body, "scion-prod-ns", "GET %s must not expose namespace", path)
			assert.NotContains(t, body, "agent-worker-ksa", "GET %s must not expose KSA", path)
		}
	})

	// Stale run after restart/resume: once agent.RunID advances to a new run
	// whose broker echo has not landed yet, even super-admin must NOT see stale
	// kubernetesIdentity from the previous run.
	t.Run("stale-run-after-restart-omits-kubernetesIdentity", func(t *testing.T) {
		_, err := s.SetAgentRunID(ctx, agent.ID, "run-k8s-2", nil)
		require.NoError(t, err)
		rec := doRequestAsUser(t, srv, superAdmin, http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		rawBody := rec.Body.String()
		var got AgentWithCapabilities
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.NotNil(t, got.EffectiveConfig, "effective limits remain visible")
		assert.Equal(t, 40, got.EffectiveConfig.MaxTurns)
		assert.Nil(t, got.EffectiveConfig.KubernetesIdentity, "stale run must omit kubernetesIdentity")
		assert.NotContains(t, rawBody, "kubernetesIdentity")
		assert.NotContains(t, rawBody, "scion-prod-ns")
		assert.NotContains(t, rawBody, "agent-worker-ksa")
	})
}
