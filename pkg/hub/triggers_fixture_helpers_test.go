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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type triggersTestFixture struct {
	srv          *Server
	store        store.Store
	projectID    string
	otherProjID  string
	owner        *store.User
	admin        *store.User
	member       *store.User
	viewer       *store.User
	ownerAuth    UserIdentity
	adminAuth    UserIdentity
	memberAuth   UserIdentity
	viewerAuth   UserIdentity
	agentA       *store.Agent
	agentB       *store.Agent
	agentNone    *store.Agent
	targetAgent  *store.Agent
	agentAAuth   AgentIdentity
	agentBAuth   AgentIdentity
	agentNoneJWT AgentIdentity
}

func enableTriggersExperimentForTest(t *testing.T, srv *Server, enabled bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.Triggers {
			e.Default = enabled
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	srv.reconcileTriggerDrainer(context.Background())
}

func setupTriggersTestFixture(t *testing.T) *triggersTestFixture {
	t.Helper()
	srv, s := testServer(t)
	return setupTriggersTestFixtureOnServer(t, srv, s)
}

func setupTriggersTestFixtureOnServer(t *testing.T, srv *Server, s store.Store) *triggersTestFixture {
	t.Helper()
	srv.SetHubID("test-hub-triggers")
	srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher))
	srv.config.HubEndpoint = "https://hub-public.example.com"
	enableTriggersExperimentForTest(t, srv, true)

	ctx := context.Background()
	now := time.Now().UTC()

	mkUser := func(tag string) (*store.User, UserIdentity) {
		u := &store.User{
			ID:          tid("trig-" + tag),
			Email:       tag + "@triggers.example.com",
			DisplayName: "Trig " + tag,
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     now,
		}
		require.NoError(t, s.CreateUser(ctx, u))
		return u, NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "api")
	}

	owner, ownerAuth := mkUser("owner")
	admin, adminAuth := mkUser("admin")
	member, memberAuth := mkUser("member")
	viewer, viewerAuth := mkUser("viewer")

	proj := &store.Project{
		ID:      tid("trig-proj-1"),
		Name:    "Triggers Test Project",
		Slug:    "triggers-test-project",
		OwnerID: owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	otherProj := &store.Project{
		ID:      tid("trig-proj-2"),
		Name:    "Triggers Other Project",
		Slug:    "triggers-other-project",
		OwnerID: owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, otherProj))
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, otherProj.ID, owner.ID))

	bindRole := func(userID, roleName string) {
		rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
			CreatedBy:        owner.ID,
			CreatedAt:        now,
		})
		require.NoError(t, err)
	}
	bindRole(owner.ID, store.ProjectRoleOwner)
	bindRole(admin.ID, store.ProjectRoleAdmin)
	bindRole(member.ID, store.ProjectRoleMember)
	bindRole(viewer.ID, store.ProjectRoleViewer)

	mkAgent := func(slug string, role AgentRole, scopes ...AgentTokenScope) (*store.Agent, AgentIdentity) {
		ag := &store.Agent{
			ID:        tid("trig-agent-" + slug),
			Slug:      slug,
			Name:      slug,
			ProjectID: proj.ID,
			Phase:     string(state.PhaseRunning),
			CreatedBy: owner.ID,
			OwnerID:   owner.ID,
			Ancestry:  []string{owner.ID},
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole: string(role),
			},
		}
		require.NoError(t, s.CreateAgent(ctx, ag))
		require.NoError(t, s.CreateDelegationEdge(ctx, &store.DelegationEdge{
			ID:            api.NewUUID(),
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   owner.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			DelegateID:    ag.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       proj.ID,
			Role:          string(role),
			EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
			Active:        true,
			CreatedAt:     now,
		}))
		jwtID := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: ag.ID},
			ProjectID: proj.ID,
			Scopes:    scopes,
		}}
		return ag, jwtID
	}

	agentA, agentAAuth := mkAgent("agent-a", AgentRoleBaseline, ScopesForRole(AgentRoleBaseline)...)
	agentB, agentBAuth := mkAgent("agent-b", AgentRoleBaseline, ScopesForRole(AgentRoleBaseline)...)
	agentNone, agentNoneJWT := mkAgent("agent-none", AgentRoleNone)
	targetAgent, _ := mkAgent("lead", AgentRoleBaseline, ScopesForRole(AgentRoleBaseline)...)

	return &triggersTestFixture{
		srv:          srv,
		store:        s,
		projectID:    proj.ID,
		otherProjID:  otherProj.ID,
		owner:        owner,
		admin:        admin,
		member:       member,
		viewer:       viewer,
		ownerAuth:    ownerAuth,
		adminAuth:    adminAuth,
		memberAuth:   memberAuth,
		viewerAuth:   viewerAuth,
		agentA:       agentA,
		agentB:       agentB,
		agentNone:    agentNone,
		targetAgent:  targetAgent,
		agentAAuth:   agentAAuth,
		agentBAuth:   agentBAuth,
		agentNoneJWT: agentNoneJWT,
	}
}

func (f *triggersTestFixture) doWebhookEndpoint(t *testing.T, identity Identity, subPath, method string, body any) *httptest.ResponseRecorder {
	t.Helper()
	routeSubPath, query, hasQuery := strings.Cut(subPath, "?")
	path := "/api/v1/projects/" + f.projectID + "/webhook-endpoints"
	if routeSubPath != "" {
		path += "/" + routeSubPath
	}
	if hasQuery {
		path += "?" + query
	}
	req := authoredRequest(t, identity, method, path, body)
	rec := httptest.NewRecorder()
	f.srv.handleWebhookEndpoints(rec, req, f.projectID, routeSubPath)
	return rec
}

func (f *triggersTestFixture) doTriggerWithHeaders(t *testing.T, identity Identity, subPath, method string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	routeSubPath, query, hasQuery := strings.Cut(subPath, "?")
	path := "/api/v1/projects/" + f.projectID + "/triggers"
	if routeSubPath != "" {
		path += "/" + routeSubPath
	}
	if hasQuery {
		path += "?" + query
	}
	req := authoredRequest(t, identity, method, path, body)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.srv.handleTriggers(rec, req, f.projectID, routeSubPath)
	return rec
}

func (f *triggersTestFixture) doTrigger(t *testing.T, identity Identity, subPath, method string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return f.doTriggerWithHeaders(t, identity, subPath, method, body, nil)
}

func (f *triggersTestFixture) doTriggerEvents(t *testing.T, identity Identity, subPath, method string, body any) *httptest.ResponseRecorder {
	t.Helper()
	routeSubPath, query, hasQuery := strings.Cut(subPath, "?")
	path := "/api/v1/projects/" + f.projectID + "/trigger-events"
	if routeSubPath != "" {
		path += "/" + routeSubPath
	}
	if hasQuery {
		path += "?" + query
	}
	req := authoredRequest(t, identity, method, path, body)
	rec := httptest.NewRecorder()
	f.srv.handleTriggerEvents(rec, req, f.projectID, routeSubPath)
	return rec
}

func (f *triggersTestFixture) doTriggerFires(t *testing.T, identity Identity, subPath, method string, body any) *httptest.ResponseRecorder {
	t.Helper()
	routeSubPath, query, hasQuery := strings.Cut(subPath, "?")
	path := "/api/v1/projects/" + f.projectID + "/trigger-fires"
	if routeSubPath != "" {
		path += "/" + routeSubPath
	}
	if hasQuery {
		path += "?" + query
	}
	req := authoredRequest(t, identity, method, path, body)
	rec := httptest.NewRecorder()
	f.srv.handleTriggerFires(rec, req, f.projectID, routeSubPath)
	return rec
}

func (f *triggersTestFixture) mustCreateEndpoint(t *testing.T, auth Identity, name string) WebhookEndpointCreatedResponse {
	t.Helper()
	epRec := f.doWebhookEndpoint(t, auth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: name})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))
	return ep
}

type triggerRuleErrorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

func decodeTriggerRuleError(t *testing.T, rec *httptest.ResponseRecorder) triggerRuleErrorBody {
	t.Helper()
	var env struct {
		Error triggerRuleErrorBody `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body=%s", rec.Body.String())
	return env.Error
}

func setExperimentDefaultForTest(t *testing.T, srv *Server, name string, enabled bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == name {
			e.Default = enabled
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

func assertClosedTriggerDialectShape(t *testing.T, raw []byte) []TriggerDialectCapability {
	t.Helper()
	var rawItems []map[string]any
	require.NoError(t, json.Unmarshal(raw, &rawItems), "response must be a JSON array of objects: %s", string(raw))
	allowedReasons := map[string]bool{
		TriggerDialectReasonNotGranted:       true,
		TriggerDialectReasonExperimentOff:    true,
		TriggerDialectReasonNoUsableInstance: true,
	}
	for i, item := range rawItems {
		for k := range item {
			assert.Contains(t, []string{"dialect", "admitted", "reason"}, k, "unexpected key %q on element %d", k, i)
		}
		admitted, ok := item["admitted"].(bool)
		require.True(t, ok, "element %d admitted must be bool", i)
		dialect, ok := item["dialect"].(string)
		require.True(t, ok && dialect != "", "element %d dialect must be non-empty string", i)
		if admitted {
			_, hasReason := item["reason"]
			assert.False(t, hasReason, "admitted element %d (%s) must omit reason", i, dialect)
		} else {
			reason, ok := item["reason"].(string)
			require.True(t, ok && allowedReasons[reason], "non-admitted element %d (%s) has invalid reason %v", i, dialect, item["reason"])
		}
	}
	var caps []TriggerDialectCapability
	require.NoError(t, json.Unmarshal(raw, &caps))
	return caps
}
