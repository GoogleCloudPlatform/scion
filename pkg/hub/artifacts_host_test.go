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
	"os"
	"regexp"
	"sort"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifactHostPrincipal(t *testing.T) {
	host := newArtifactHost(&Server{})
	tests := []struct {
		name                       string
		identity                   Identity
		wantKind, wantRef, wantHom string
		wantOK                     bool
	}{
		{name: "no identity"},
		{
			name:     "user maps to its stable id and has no home scope",
			identity: NewAuthenticatedUser("user-uuid-1", "alice@example.com", "Alice", "member", "web"),
			wantKind: artifacts.PrincipalKindUser, wantRef: "user-uuid-1", wantOK: true,
		},
		{
			name:     "scoped user token maps to the underlying user id",
			identity: NewScopedUserIdentity(NewAuthenticatedUser("user-uuid-2", "bob@example.com", "Bob", "member", "api"), "proj-1", []string{"artifact:read"}),
			wantKind: artifacts.PrincipalKindUser, wantRef: "user-uuid-2", wantOK: true,
		},
		{
			name:     "dev user is a user",
			identity: NewDevUser(DevUserConfig{Username: "dev", DisplayName: "Dev", Email: "dev@example.com"}),
			wantKind: artifacts.PrincipalKindUser, wantRef: DevUserID, wantOK: true,
		},
		{
			name:     "agent maps to its id and is homed in its project",
			identity: artifactTestAgent("agent-uuid-1", "proj-1", ScopeProjectRead, ScopeProjectArtifactRead),
			wantKind: artifacts.PrincipalKindAgent, wantRef: "agent-uuid-1", wantHom: "proj-1", wantOK: true,
		},
		{
			name:     "federated agent is not served",
			identity: NewFederatedAgentIdentity("https://other.example.com", "remote-agent", "remote-proj", "remote", "root", nil, nil),
		},
		{name: "broker is not served", identity: NewBrokerIdentity("broker-1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.identity != nil {
				ctx = contextWithIdentity(ctx, tt.identity)
			}
			kind, ref, home, ok := host.Principal(ctx)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantKind, kind)
			assert.Equal(t, tt.wantRef, ref)
			assert.Equal(t, tt.wantHom, home)
		})
	}
}

// TestArtifactHostAuthorizeFailsClosed covers every deny that the adapter
// decides before reaching the authz engine.
func TestArtifactHostAuthorizeFailsClosed(t *testing.T) {
	srv, _ := testServer(t)
	host := newArtifactHost(srv)
	user := contextWithIdentity(context.Background(), NewAuthenticatedUser("u1", "u1@example.com", "U1", "member", "web"))

	assert.False(t, host.Authorize(context.Background(), "proj-1", artifacts.PermissionRead), "no identity")
	assert.False(t, host.Authorize(user, "", artifacts.PermissionRead), "empty scope")
	assert.False(t, host.Authorize(user, "proj-1", "agent.read"), "non-artifact permission")
	assert.False(t, host.Authorize(user, "proj-1", "artifact.nonexistent"), "unknown permission")
	assert.False(t, newArtifactHost(&Server{}).Authorize(user, "proj-1", artifacts.PermissionRead), "no authz service")
	assert.False(t, newArtifactHost(nil).Authorize(user, "proj-1", artifacts.PermissionRead), "no server")
}

// TestArtifactHostAuthorizeAgentScopes checks the adapter's own agent-scope
// gate: an agent needs one of the permission's AgentScopes on its token,
// delete/manage are never agent-callable, and an agent without
// project:artifact:read is not served at all.
func TestArtifactHostAuthorizeAgentScopes(t *testing.T) {
	srv, s := testServer(t)
	host := newArtifactHost(srv)
	// The authz kernel resolves agent principals from the store, so the
	// agents and their projects must exist. createTestAgent makes a fresh
	// project for each agent. Each agent gets a recorded delegation from a
	// user who holds every artifact permission, and the edge backfill is
	// complete, as on any current hub.
	agent := createTestAgent(t, s)
	project := agent.ProjectID
	other := createTestAgent(t, s)
	otherProject := other.ProjectID
	require.NotEqual(t, project, otherProject)
	delegator := createScopeSuperAdmin(t, s, "artifact-delegator")
	addRecordedArtifactEdge(t, s, delegator.ID, agent.ID, project)
	addRecordedArtifactEdge(t, s, delegator.ID, other.ID, otherProject)
	markEdgeBackfillComplete(t, s)

	allScopes := []AgentTokenScope{ScopeProjectRead, ScopeProjectArtifactRead, ScopeProjectArtifactWrite, ScopeAgentLifecycle, ScopeAgentCreate, ScopeProjectTemplateWrite}
	full := contextWithIdentity(context.Background(), artifactTestAgent(agent.ID, project, allScopes...))
	for _, p := range []string{artifacts.PermissionDelete, artifacts.PermissionManage} {
		assert.False(t, host.Authorize(full, project, p), "%s must never be agent-callable", p)
	}

	noScopes := contextWithIdentity(context.Background(), artifactTestAgent(agent.ID, project))
	for _, p := range []string{artifacts.PermissionRead, artifacts.PermissionCreate, artifacts.PermissionUpdate} {
		assert.False(t, host.Authorize(noScopes, project, p), "%s without a scope", p)
	}

	reader := contextWithIdentity(context.Background(), artifactTestAgent(agent.ID, project, ScopeProjectArtifactRead))
	assert.True(t, host.Authorize(reader, project, artifacts.PermissionRead), "project:artifact:read grants artifact.read in the agent's project")
	assert.False(t, host.Authorize(reader, otherProject, artifacts.PermissionRead), "agent scopes apply to its own project only, not to another real project")
	assert.False(t, host.Authorize(reader, project, artifacts.PermissionCreate), "project:artifact:read does not grant artifact.create")

	projectReadOnly := contextWithIdentity(context.Background(), artifactTestAgent(agent.ID, project, ScopeProjectRead))
	assert.False(t, host.Authorize(projectReadOnly, project, artifacts.PermissionRead), "project:read alone does not grant artifact.read")

	writer := contextWithIdentity(context.Background(), artifactTestAgent(agent.ID, project, ScopeProjectArtifactRead, ScopeProjectArtifactWrite))
	assert.True(t, host.Authorize(writer, project, artifacts.PermissionCreate), "project:artifact:write grants artifact.create in the agent's project")
	assert.False(t, host.Authorize(writer, project, artifacts.PermissionUpdate), "artifact.update is Reserved: no agent scope carries it")
	assert.False(t, host.Authorize(writer, otherProject, artifacts.PermissionCreate), "artifact.create in another real project")

	writeOnly := contextWithIdentity(context.Background(), artifactTestAgent(agent.ID, project, ScopeProjectArtifactWrite))
	assert.False(t, host.Authorize(writeOnly, project, artifacts.PermissionRead), "project:artifact:write does not carry artifact.read")
}

// TestArtifactHostAgentWithoutReadScopeIsNotServed pins the invariant that
// the scope decides whether an agent may use the artifact service at all:
// without project:artifact:read, Principal reports no caller, so no artifact
// grant the service holds can reach the agent.
func TestArtifactHostAgentWithoutReadScopeIsNotServed(t *testing.T) {
	host := newArtifactHost(&Server{})
	for name, scopes := range map[string][]AgentTokenScope{
		"no scopes":         nil,
		"project:read only": {ScopeProjectRead},
		"write only":        {ScopeProjectRead, ScopeProjectArtifactWrite},
	} {
		ctx := contextWithIdentity(context.Background(), artifactTestAgent("agent-1", "proj-1", scopes...))
		_, _, _, ok := host.Principal(ctx)
		assert.False(t, ok, name)
	}
}

// TestArtifactHostMissingScope: only an agent that presented a real token
// is told which artifact scopes it lacks, every one of them in order
// (ptone/scion#4571); users, synthetic in-process identities and
// unauthenticated callers are told nothing, and an agent holding the scopes
// is told nothing either. MissingScope reports the first of them.
func TestArtifactHostMissingScope(t *testing.T) {
	host := newArtifactHost(&Server{})
	agentCtx := func(scopes ...AgentTokenScope) context.Context {
		return contextWithIdentity(context.Background(), artifactTestAgent("agent-1", "proj-1", scopes...))
	}
	read, write := string(ScopeProjectArtifactRead), string(ScopeProjectArtifactWrite)
	for name, tc := range map[string]struct {
		ctx        context.Context
		permission string
		want       []string
	}{
		"no scopes":              {agentCtx(), artifacts.PermissionCreate, []string{read, write}},
		"project:read only":      {agentCtx(ScopeProjectRead), artifacts.PermissionCreate, []string{read, write}},
		"write without read":     {agentCtx(ScopeProjectArtifactWrite), artifacts.PermissionCreate, []string{read}},
		"read without write":     {agentCtx(ScopeProjectArtifactRead), artifacts.PermissionCreate, []string{write}},
		"both scopes":            {agentCtx(ScopeProjectArtifactRead, ScopeProjectArtifactWrite), artifacts.PermissionCreate, nil},
		"no scopes, read":        {agentCtx(), artifacts.PermissionRead, []string{read}},
		"read for read":          {agentCtx(ScopeProjectArtifactRead), artifacts.PermissionRead, nil},
		"unknown permission":     {agentCtx(), "agent.read", nil},
		"no identity":            {context.Background(), artifacts.PermissionCreate, nil},
		"user":                   {contextWithIdentity(context.Background(), NewAuthenticatedUser("u1", "u1@example.com", "U1", "member", "web")), artifacts.PermissionCreate, nil},
		"user access token":      {contextWithIdentity(context.Background(), NewScopedUserIdentityWithCeiling(NewAuthenticatedUser("u1", "u1@example.com", "U1", "member", "web"), "proj-1", []string{"agent:read"}, "uat-1", permissions.FrozenPermissionCeiling{Version: permissions.CeilingVersionV1, PermissionIDs: []string{"agent.read"}})), artifacts.PermissionCreate, nil},
		"synthetic agent, no id": {contextWithIdentity(context.Background(), &agentIdentityWrapper{&AgentTokenClaims{Claims: jwt.Claims{Subject: "agent-1"}, ProjectID: "proj-1"}}), artifacts.PermissionCreate, nil},
	} {
		assert.Equal(t, tc.want, host.MissingScopes(tc.ctx, tc.permission), name)
		first := ""
		if len(tc.want) > 0 {
			first = tc.want[0]
		}
		assert.Equal(t, first, host.MissingScope(tc.ctx, tc.permission), name)
	}
}

// TestArtifactHostAuthorizeUsers checks that user decisions come from the
// authz engine against the artifact's home project.
func TestArtifactHostAuthorizeUsers(t *testing.T) {
	srv, s, _, bob, project := setupTemplateAuthzTest(t)
	host := newArtifactHost(srv)

	admin := createScopeSuperAdmin(t, s, "artifact-superadmin")
	adminCtx := contextWithIdentity(context.Background(), NewAuthenticatedUser(admin.ID, admin.Email, admin.DisplayName, admin.Role, "web"))
	for _, p := range []string{artifacts.PermissionRead, artifacts.PermissionCreate, artifacts.PermissionManage} {
		assert.True(t, host.Authorize(adminCtx, project.ID, p), "super-admin holds %s", p)
	}
	for _, p := range []string{artifacts.PermissionUpdate, artifacts.PermissionDelete} {
		assert.False(t, host.Authorize(adminCtx, project.ID, p), "%s is Reserved: no role holds it, super-admin included", p)
	}

	bobCtx := contextWithIdentity(context.Background(), NewAuthenticatedUser(bob.ID, bob.Email, bob.DisplayName, bob.Role, "web"))
	assert.False(t, host.Authorize(bobCtx, project.ID, artifacts.PermissionRead), "a non-member has no access to the project's artifacts")
}

// TestArtifactRoutesMatchService pins the literal artifact registrations in
// server.go to artifacts.RoutePatterns(), and every pattern to a
// routeMetadataTable row with the classification the design gives it.
func TestArtifactRoutesMatchService(t *testing.T) {
	source, err := os.ReadFile("server.go")
	require.NoError(t, err)
	re := regexp.MustCompile(`s\.mux\.Handle(?:Func)?\("(/api/v1/artifacts[^"]*)"`)
	var registered []string
	for _, m := range re.FindAllStringSubmatch(string(source), -1) {
		registered = append(registered, m[1])
	}
	want := artifacts.RoutePatterns()
	sort.Strings(registered)
	sort.Strings(want)
	require.Equal(t, want, registered)

	for _, pattern := range []string{artifacts.RouteCollection, artifacts.RouteByID} {
		meta := routeMetadataTable[pattern]
		assert.Equal(t, RoutePolicy, meta.Classification, pattern)
		assert.Equal(t, artifacts.PermissionRead, meta.Permission, pattern)
		assert.Equal(t, permissions.ResourceArtifact, meta.Resource, pattern)
	}
	assert.Equal(t, RoutePublic, routeMetadataTable[artifacts.RouteShared].Classification)
	assert.Equal(t, RoutePublic, routeMetadataTable[artifacts.RouteView].Classification)
}

// TestIsArtifactViewRequest: only clean GET or HEAD paths under the view
// route pass the authentication middleware without credentials.
func TestIsArtifactViewRequest(t *testing.T) {
	for _, tc := range []struct {
		method, target string
		want           bool
	}{
		{http.MethodGet, "/api/v1/artifacts/view/cap/index.html", true},
		{http.MethodHead, "/api/v1/artifacts/view/cap/img/a.png", true},
		{http.MethodPost, "/api/v1/artifacts/view/cap/index.html", false},
		{http.MethodPut, "/api/v1/artifacts/view/cap/index.html", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/../../x", false},
		{http.MethodGet, "/api/v1/artifacts/view//index.html", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/dir/", false},
		{http.MethodGet, "/api/v1/artifacts/abc/files/index.html", false},
		{http.MethodGet, "/api/v1/artifactsview/cap/index.html", false},
		{http.MethodGet, "/api/v1/agents", false},
		// Escaped forms (the request URL keeps them in RawPath).
		{http.MethodGet, "/api/v1/artifacts/view/cap/a%20b.png", true},
		{http.MethodGet, "/api/v1/artifacts/view%2Fcap/index.html", false},
		{http.MethodGet, "/api/v1%2Fartifacts/view/cap/index.html", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/a%2Fb.png", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/a%2fb.png", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/%2E%2E/x", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/%2e/x", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/a%5Cb", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/a%5cb", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/x%2F%2e%2E/y", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/a%00b.png", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/a%2Eb.png", false},
		{http.MethodGet, "/api/v1/artifacts/view/c%61p/index.html", false},
		{http.MethodGet, "/api/v1/artifacts/%76iew/cap/index.html", false},
	} {
		r := httptest.NewRequest(tc.method, "http://hub"+tc.target, nil)
		assert.Equal(t, tc.want, isArtifactViewRequest(r), "%s %s (path %q raw %q)", tc.method, tc.target, r.URL.Path, r.URL.RawPath)
	}
}

var artifactRequestPaths = []struct{ method, path string }{
	{http.MethodGet, "/api/v1/artifacts"},
	{http.MethodPost, "/api/v1/artifacts"},
	{http.MethodGet, "/api/v1/artifacts/art-1"},
	{http.MethodDelete, "/api/v1/artifacts/art-1"},
	{http.MethodGet, "/api/v1/artifacts/art-1/files/index.html"},
	{http.MethodGet, "/api/v1/artifacts/shared/some-token"},
	{http.MethodGet, "/api/v1/artifacts/view/some-capability/index.html"},
}

func serveArtifactRequests(t *testing.T, mux http.Handler, identity Identity) {
	t.Helper()
	for _, rq := range artifactRequestPaths {
		req := httptest.NewRequest(rq.method, rq.path, nil)
		if identity != nil {
			req = req.WithContext(contextWithIdentity(req.Context(), identity))
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s: %s", rq.method, rq.path, rec.Body.String())
		var body ErrorResponse
		if assert.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "%s %s", rq.method, rq.path) {
			assert.Equal(t, ErrCodeNotFound, body.Error.Code, "%s %s", rq.method, rq.path)
		}
	}
}

// TestArtifactRoutes404WhileExperimentOff covers every pattern through
// the hub's real mux: with hub.artifacts off, every route answers 404,
// for an authenticated caller and an anonymous one alike.
func TestArtifactRoutes404WhileExperimentOff(t *testing.T) {
	srv := &Server{config: DefaultServerConfig(), mux: http.NewServeMux()}
	setServerExperimentDefault(t, srv, experiments.Artifacts, false)
	srv.registerRoutes()
	require.False(t, srv.experimentEnabled("hub.artifacts"))

	serveArtifactRequests(t, srv.mux, NewAuthenticatedUser("u1", "u1@example.com", "U1", "member", "web"))
	serveArtifactRequests(t, srv.mux, nil)
}

// TestArtifactRoutesServedWhileExperimentOn: with hub.artifacts on (via
// operational settings) the requests reach the service, which answers for
// itself: routes it does not serve stay 404, a wrong method is 405, and the
// unconfigured service (no store or storage) is 503.
func TestArtifactRoutesServedWhileExperimentOn(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"hub.artifacts":true}}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	srv := &Server{config: DefaultServerConfig(), mux: http.NewServeMux()}
	srv.SetOperationalSettings(ops)
	srv.registerRoutes()
	require.True(t, srv.experimentEnabled("hub.artifacts"))

	user := NewAuthenticatedUser("u1", "u1@example.com", "U1", "member", "web")
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/api/v1/artifacts/shared/some-token", http.StatusNotFound},
		{http.MethodGet, "/api/v1/artifacts/art-1/unknown", http.StatusNotFound},
		{http.MethodPut, "/api/v1/artifacts", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/v1/artifacts", http.StatusBadRequest},
		{http.MethodGet, "/api/v1/artifacts?mine=1", http.StatusServiceUnavailable},
		{http.MethodPut, "/api/v1/artifacts/00000000-0000-4000-8000-000000000001", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/api/v1/artifacts/00000000-0000-4000-8000-000000000001", http.StatusServiceUnavailable},
		{http.MethodGet, "/api/v1/artifacts/00000000-0000-4000-8000-000000000001", http.StatusServiceUnavailable},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), user))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		assert.Equal(t, tc.status, rec.Code, "%s %s: %s", tc.method, tc.path, rec.Body.String())
	}
}

// TestArtifactsSettingsDisabledAnswers404: the artifacts settings section's
// enabled switch closes every route like the experiment does.
func TestArtifactsSettingsDisabledAnswers404(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(`{"overrides":{"hub.artifacts":true}}`))
	fakeStore.seed("artifacts", json.RawMessage(`{"enabled":false}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	srv := &Server{config: DefaultServerConfig(), mux: http.NewServeMux()}
	srv.SetOperationalSettings(ops)
	srv.registerRoutes()
	serveArtifactRequests(t, srv.mux, NewAuthenticatedUser("u1", "u1@example.com", "U1", "member", "web"))
}

// TestArtifactsGuardViaRegisterRoutes mounts the service the way a
// standalone host would (RegisterRoutes with the hub's guard) and checks the
// same 404-while-off contract holds for every pattern. An unmounted path
// would get ServeMux's plain-text 404, which fails the JSON check.
func TestArtifactsGuardViaRegisterRoutes(t *testing.T) {
	srv := &Server{config: DefaultServerConfig()}
	setServerExperimentDefault(t, srv, experiments.Artifacts, false)
	mux := http.NewServeMux()
	artifacts.NewService(newArtifactHost(srv)).RegisterRoutes(mux, srv.artifactsGuard)
	serveArtifactRequests(t, mux, NewAuthenticatedUser("u1", "u1@example.com", "U1", "member", "web"))
}

// TestArtifactHostNoEdgeAgentDeniedArtifacts: an agent with no delegation
// edge is denied artifact permissions at use, before and after the edge
// backfill, even with the artifact scopes on its token, while it keeps the
// reads it had.
func TestArtifactHostNoEdgeAgentDeniedArtifacts(t *testing.T) {
	srv, s := testServer(t)
	host := newArtifactHost(srv)
	agent := createTestAgent(t, s)
	id := artifactTestAgent(agent.ID, agent.ProjectID, ScopeProjectRead, ScopeProjectArtifactRead, ScopeProjectArtifactWrite)
	ctx := contextWithIdentity(context.Background(), id)
	projectRead := func() bool {
		return srv.authzService.CheckAccess(ctx, id, Resource{Type: "project", ID: agent.ProjectID}, ActionRead).Allowed
	}

	for _, phase := range []string{"before backfill", "after backfill"} {
		if phase == "after backfill" {
			markEdgeBackfillComplete(t, s)
		}
		for _, p := range []string{artifacts.PermissionRead, artifacts.PermissionCreate, artifacts.PermissionUpdate} {
			assert.False(t, host.Authorize(ctx, agent.ProjectID, p), "%s: %s", phase, p)
		}
		assert.True(t, projectRead(), "%s: project reads are kept", phase)

		var cause DenyCause
		allowed, _, err := srv.authzService.walkDelegationChainWithCause(context.Background(),
			Resource{Type: "artifact", ParentType: "project", ParentID: agent.ProjectID}, ActionRead, artifacts.PermissionRead,
			agent.ID, true, store.RoleScopeProject, agent.ProjectID, nil, &cause)
		assert.NoError(t, err)
		assert.False(t, allowed, phase)
		assert.Equal(t, DenyCauseCeilingUnrecorded, cause, phase)
	}
}

func TestArtifactHostMessageRoute(t *testing.T) {
	srv, s := testServer(t)
	wcs, db := hubNewTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck
	srv.webChatStore = wcs
	host := newArtifactHost(srv)

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	projID := "11111111-1111-1111-1111-111111111111"
	topicID := "22222222-2222-2222-2222-222222222222"
	dmKey := "dm:user:33333333-3333-3333-3333-333333333333:user:44444444-4444-4444-4444-444444444444"

	msgTopicID := "10000000-0000-4000-8000-000000000001"
	msgDMThreadID := "10000000-0000-4000-8000-000000000002"
	msgConvDMID := "10000000-0000-4000-8000-000000000003"
	msgConvThreadRefID := "10000000-0000-4000-8000-000000000004"
	msgConvBareGroupID := "10000000-0000-4000-8000-000000000005"
	msgConvSlackID := "10000000-0000-4000-8000-000000000006"

	convDMID := "20000000-0000-4000-8000-000000000001"
	convThreadRefID := "20000000-0000-4000-8000-000000000002"
	convBareGroupID := "20000000-0000-4000-8000-000000000003"
	convSlackID := "20000000-0000-4000-8000-000000000004"

	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "Alpha",
		Slug: "alpha",
	}))
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:        topicID,
		ProjectID: projID,
		Name:      "general",
		CreatedBy: "u1",
		CreatedAt: now,
	}))

	// 1. Topic message (ThreadID -> topic in webChatStore).
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msgTopicID,
		ProjectID:      projID,
		Sender:         "user:u1",
		Recipient:      "project:" + projID,
		Msg:            "hello topic",
		Type:           "instruction",
		ConversationID: testEnsureConvForKey(t, s, projID, topicID),
		CreatedAt:      now,
	}))

	// 2. DM thread message (ThreadID starts with "dm:").
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msgDMThreadID,
		ProjectID:      projID,
		Sender:         "user:u1",
		Recipient:      "user:u2",
		Msg:            "hello dm",
		Type:           "instruction",
		ConversationID: testEnsureConvForKey(t, s, projID, dmKey),
		CreatedAt:      now,
	}))

	// 3. Direct conversation without ThreadID.
	convDM := &store.Conversation{
		ID:          convDMID,
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
		CreatedAt:   now,
	}
	require.NoError(t, s.CreateConversation(ctx, convDM))
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msgConvDMID,
		ProjectID:      projID,
		Sender:         "user:u1",
		Recipient:      "user:u2",
		Msg:            "hello conv dm",
		Type:           "instruction",
		ConversationID: convDM.ID,
		CreatedAt:      now,
	}))

	// 4. thread:-ref group conversation without ThreadID.
	convThreadRef := &store.Conversation{
		ID:          convThreadRefID,
		ProjectID:   &projID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projID + ":" + topicID,
		CreatedAt:   now,
	}
	require.NoError(t, s.CreateConversation(ctx, convThreadRef))
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msgConvThreadRefID,
		ProjectID:      projID,
		Sender:         "user:u1",
		Recipient:      "project:" + projID,
		Msg:            "hello thread ref",
		Type:           "instruction",
		ConversationID: convThreadRef.ID,
		CreatedAt:      now,
	}))

	// 5. Native group conversation with empty ExternalRef (not web-routable -> false).
	convBareGroup := &store.Conversation{
		ID:          convBareGroupID,
		ProjectID:   &projID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "",
		CreatedAt:   now,
	}
	require.NoError(t, s.CreateConversation(ctx, convBareGroup))
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msgConvBareGroupID,
		ProjectID:      projID,
		Sender:         "user:u1",
		Recipient:      "project:" + projID,
		Msg:            "hello bare group",
		Type:           "instruction",
		ConversationID: convBareGroup.ID,
		CreatedAt:      now,
	}))

	// 6. Non-native surface (not web-routable -> false).
	convSlack := &store.Conversation{
		ID:          convSlackID,
		ProjectID:   &projID,
		Kind:        "group",
		Surface:     "slack",
		ExternalRef: "thread:" + projID + ":" + topicID,
		CreatedAt:   now,
	}
	require.NoError(t, s.CreateConversation(ctx, convSlack))
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msgConvSlackID,
		ProjectID:      projID,
		Sender:         "user:u1",
		Recipient:      "project:" + projID,
		Msg:            "hello slack",
		Type:           "instruction",
		ConversationID: convSlack.ID,
		CreatedAt:      now,
	}))

	tests := []struct {
		name   string
		msgID  string
		want   artifacts.SourceMessageRoute
		wantOK bool
	}{
		{
			name:   "topic message without ConversationID returns false",
			msgID:  msgTopicID,
			want:   artifacts.SourceMessageRoute{},
			wantOK: false,
		},
		{
			name:   "dm thread message without ConversationID returns false",
			msgID:  msgDMThreadID,
			want:   artifacts.SourceMessageRoute{},
			wantOK: false,
		},
		{
			name:   "direct conversation without ThreadID",
			msgID:  msgConvDMID,
			want:   artifacts.SourceMessageRoute{ConversationKey: dmKey},
			wantOK: true,
		},
		{
			name:   "thread-ref group conversation without ThreadID",
			msgID:  msgConvThreadRefID,
			want:   artifacts.SourceMessageRoute{ConversationKey: topicID, ProjectID: projID},
			wantOK: true,
		},
		{
			name:   "native group with empty ExternalRef returns false",
			msgID:  msgConvBareGroupID,
			want:   artifacts.SourceMessageRoute{},
			wantOK: false,
		},
		{
			name:   "non-native surface returns false",
			msgID:  msgConvSlackID,
			want:   artifacts.SourceMessageRoute{},
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := host.MessageRoute(ctx, tt.msgID)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
