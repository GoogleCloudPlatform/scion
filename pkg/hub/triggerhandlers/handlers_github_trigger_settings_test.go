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

package triggerhandlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateUnmatchedCommandText_Unit(t *testing.T) {
	assert.NoError(t, ValidateUnmatchedCommandText(""))
	assert.NoError(t, ValidateUnmatchedCommandText(strings.Repeat("a", MaxGitHubTriggersUnmatchedTextBytes)))
	assert.Error(t, ValidateUnmatchedCommandText(strings.Repeat("a", MaxGitHubTriggersUnmatchedTextBytes+1)))
	assert.Error(t, ValidateUnmatchedCommandText("bad\x00nul"))
	assert.Error(t, ValidateUnmatchedCommandText(string([]byte{0xff, 0xfe})))
}

func TestProjectGitHubTriggerSettings_GatingAndAuthz(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	ctx := context.Background()

	owner, ownerAuth := createUserForTriggerTest(t, s, "ght-auth-owner", store.UserRoleMember)
	admin, adminAuth := createUserForTriggerTest(t, s, "ght-auth-admin", store.UserRoleMember)
	member, memberAuth := createUserForTriggerTest(t, s, "ght-auth-member", store.UserRoleMember)
	viewer, viewerAuth := createUserForTriggerTest(t, s, "ght-auth-viewer", store.UserRoleMember)
	_, outsiderAuth := createUserForTriggerTest(t, s, "ght-auth-outsider", store.UserRoleMember)
	superID := hubtestutil.TID("ght-auth-super")
	hubtestutil.CreateTestUserWithRole(t, s, superID, superID+"@example.com", store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	ensureTriggerHubMember(t, s, superID)
	superUser, err := s.GetUser(ctx, superID)
	require.NoError(t, err)
	superAuth := userIdentityFor(superUser)

	projID := hubtestutil.TID("ght-auth-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:      projID,
		Name:    "auth-proj",
		Slug:    "auth-proj",
		Created: time.Now().UTC(),
		Updated: time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, s, projID, owner.ID, store.ProjectRoleOwner)
	bindProjectRoleForTriggerTest(t, s, projID, admin.ID, store.ProjectRoleAdmin)
	bindProjectRoleForTriggerTest(t, s, projID, member.ID, store.ProjectRoleMember)
	bindProjectRoleForTriggerTest(t, s, projID, viewer.ID, store.ProjectRoleViewer)

	path := "/api/v1/projects/" + projID + "/trigger-sources/github"
	validPut := ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
		UnmatchedCommandText:  "Try /help",
	}

	// 1. Experiment off -> every HTTP method (including POST/DELETE/PATCH) returns 404 without leaking route existence via 405.
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodPatch} {
		rr := doTriggerReq(t, deps, svc, ownerAuth, m, path, nil)
		assert.Equal(t, http.StatusNotFound, rr.Code, "method %s with hub.github_triggers off", m)
		assert.Empty(t, rr.Header().Get("Allow"), "method %s with hub.github_triggers off must not set Allow", m)
	}
	rr := doTriggerReq(t, deps, svc, ownerAuth, http.MethodPut, path, validPut)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// 2. Enable experiment -> unsupported methods answer 405 with Allow: GET, PUT, and unknown trigger-sources subpaths return 404.
	deps.setGitHubTriggersExperiment(true)
	for _, m := range []string{http.MethodPost, http.MethodDelete, http.MethodPatch} {
		rr = doTriggerReq(t, deps, svc, ownerAuth, m, path, nil)
		assert.Equal(t, http.StatusMethodNotAllowed, rr.Code, "method %s with hub.github_triggers on", m)
		assert.Contains(t, rr.Header().Get("Allow"), http.MethodGet)
		assert.Contains(t, rr.Header().Get("Allow"), http.MethodPut)
	}
	for _, unknownPath := range []string{
		"/api/v1/projects/" + projID + "/trigger-sources",
		"/api/v1/projects/" + projID + "/trigger-sources/gitlab",
	} {
		rr = doTriggerReq(t, deps, svc, ownerAuth, http.MethodGet, unknownPath, nil)
		assert.Equal(t, http.StatusNotFound, rr.Code, unknownPath)
		assert.Contains(t, rr.Body.String(), "Trigger source")
	}

	// 4. Role matrix on GET and PUT with experiment enabled.
	for _, tc := range []struct {
		name string
		auth principal.Identity
	}{
		{"owner", ownerAuth},
		{"admin", adminAuth},
	} {
		rr = doTriggerReq(t, deps, svc, tc.auth, http.MethodGet, path, nil)
		assert.Equal(t, http.StatusOK, rr.Code, "GET for %s: %s", tc.name, rr.Body.String())

		rr = doTriggerReq(t, deps, svc, tc.auth, http.MethodPut, path, validPut)
		assert.Equal(t, http.StatusOK, rr.Code, "PUT for %s: %s", tc.name, rr.Body.String())
	}

	for _, tc := range []struct {
		name string
		auth principal.Identity
	}{
		{"member", memberAuth},
		{"viewer", viewerAuth},
	} {
		rr = doTriggerReq(t, deps, svc, tc.auth, http.MethodGet, path, nil)
		assert.Equal(t, http.StatusOK, rr.Code, "GET for %s: %s", tc.name, rr.Body.String())

		rr = doTriggerReq(t, deps, svc, tc.auth, http.MethodPut, path, validPut)
		assert.Equal(t, http.StatusForbidden, rr.Code, "PUT for %s must be 403: %s", tc.name, rr.Body.String())
	}

	rr = doTriggerReq(t, deps, svc, outsiderAuth, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	rr = doTriggerReq(t, deps, svc, outsiderAuth, http.MethodPut, path, validPut)
	assert.Equal(t, http.StatusForbidden, rr.Code)

	// 5. Same-project agent with ScopeProjectRead gets redacted 200 on GET;
	// PUT (including malformed JSON and missing project) is refused 403 before
	// store lookup or body parsing.
	agentID := hubtestutil.TID("ght-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "ght-agent",
		Name:      "ght-agent",
		ProjectID: projID,
		Phase:     "running",
		OwnerID:   owner.ID,
		CreatedBy: owner.ID,
		Ancestry:  []string{owner.ID},
	}))
	agentAuth := &fakeAgentIdentity{
		id:        agentID,
		projectID: projID,
		scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead},
		ancestry:  []string{owner.ID},
	}
	rr = doTriggerReq(t, deps, svc, agentAuth, http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var agentResp ProjectGitHubTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &agentResp))
	assert.Nil(t, agentResp.Routing.PrimaryProject)
	assert.Nil(t, agentResp.Routing.OtherProjects)
	assert.True(t, agentResp.Routing.Redacted)

	rr = doTriggerReq(t, deps, svc, agentAuth, http.MethodPut, path, validPut)
	assert.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = doTriggerRawReq(t, deps, svc, agentAuth, http.MethodPut, path, []byte(`{bad-json`))
	assert.Equal(t, http.StatusForbidden, rr.Code, "agent PUT with malformed JSON must return 403 before body parsing: %s", rr.Body.String())

	// 5b. Delegated-agent identity is refused 403 on PUT (including malformed JSON
	// and direct HandlePutProjectGitHubTriggerSettings call) and fails closed
	// (403 from Authorize) on GET; if a direct handler GET response is built,
	// shouldRedactGitHubTriggerRouting marks it redacted.
	delegatedAuth := authz.NewDelegatedAgentIdentity(
		&store.AgentDelegatedCredential{
			ID:                        hubtestutil.TID("ght-adt-cred"),
			ExchangeAgentCredentialID: hubtestutil.TID("ght-adt-exch"),
			CeilingPermissionIDs:      []string{"project.read", "github_trigger.configure"},
		},
		&store.AgentDelegationGrant{
			ID:                hubtestutil.TID("ght-adt-grant"),
			AgentID:           agentAuth.id,
			AgentProjectID:    projID,
			IssuerUserID:      owner.ID,
			BoundaryKind:      string(principal.BoundaryKindProject),
			BoundaryProjectID: projID,
		},
	)
	rr = doTriggerReq(t, deps, svc, delegatedAuth, http.MethodPut, path, validPut)
	assert.Equal(t, http.StatusForbidden, rr.Code, "delegated-agent PUT must be 403: %s", rr.Body.String())
	rr = doTriggerRawReq(t, deps, svc, delegatedAuth, http.MethodPut, path, []byte(`{bad-json`))
	assert.Equal(t, http.StatusForbidden, rr.Code, "delegated-agent PUT with malformed JSON must be 403 before body parsing: %s", rr.Body.String())
	rr = doTriggerReq(t, deps, svc, delegatedAuth, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rr.Code, "delegated-agent GET must fail closed: %s", rr.Body.String())

	// Direct HandlePutProjectGitHubTriggerSettings call with delegated-agent identity
	// using an allow-all Authorize fake so only the inner non-user deny can produce
	// the 403 before ReadJSON.
	storedProj, err := s.GetProject(ctx, projID)
	require.NoError(t, err)
	allowDeps := &allowAllAuthorizeDeps{fakeDeps: deps}
	allowSvc := New(allowDeps)
	directReq := deps.env.Request(http.MethodPut, path, nil, delegatedAuth)
	directReq.Body = io.NopCloser(strings.NewReader(`{bad-json`))
	directRR := httptest.NewRecorder()
	allowSvc.HandlePutProjectGitHubTriggerSettings(directRR, directReq, storedProj)
	assert.Equal(t, http.StatusForbidden, directRR.Code, "direct HandlePutProjectGitHubTriggerSettings must deny delegated-agent 403 before ReadJSON")
	assert.Zero(t, allowDeps.authorizeCalls.Load(), "inner non-user PUT deny must short-circuit before Authorize")

	// 6. Non-existent project returns 404 to a caller with system-wide read/configure,
	// while agent PUT on a non-existent project still returns uniform 403.
	missingPath := "/api/v1/projects/" + hubtestutil.TID("missing-proj") + "/trigger-sources/github"
	rr = doTriggerReq(t, deps, svc, agentAuth, http.MethodPut, missingPath, validPut)
	assert.Equal(t, http.StatusForbidden, rr.Code, "agent PUT on missing project must return uniform 403")
	rr = doTriggerReq(t, deps, svc, superAuth, http.MethodGet, missingPath, nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)
	rr = doTriggerReq(t, deps, svc, superAuth, http.MethodPut, missingPath, validPut)
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func TestProjectGitHubTriggerSettings_AgentGetPreLookupGuards(t *testing.T) {
	var getProjectCalls atomic.Int64
	deps := newTestDeps(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.OnGetProject = func(ctx context.Context, id string) (*store.Project, error) {
			getProjectCalls.Add(1)
			return h.Store.GetProject(ctx, id)
		}
	}))
	svc := New(deps)
	s := deps.Store()
	deps.setGitHubTriggersExperiment(true)
	ctx := context.Background()

	owner, _ := createUserForTriggerTest(t, s, "ght-prelookup-owner", store.UserRoleMember)
	projA := hubtestutil.TID("ght-prelookup-proj-a")
	projB := hubtestutil.TID("ght-prelookup-proj-b")
	for _, p := range []*store.Project{
		{ID: projA, Name: "prelookup-a", Slug: "prelookup-a", Created: time.Now().UTC(), Updated: time.Now().UTC()},
		{ID: projB, Name: "prelookup-b", Slug: "prelookup-b", Created: time.Now().UTC(), Updated: time.Now().UTC()},
	} {
		require.NoError(t, s.CreateProject(ctx, p))
		bindProjectRoleForTriggerTest(t, s, p.ID, owner.ID, store.ProjectRoleOwner)
	}

	agentID := hubtestutil.TID("ght-prelookup-agent-a")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "ght-prelookup-agent-a",
		Name:      "ght-prelookup-agent-a",
		ProjectID: projA,
		Phase:     "running",
		OwnerID:   owner.ID,
		CreatedBy: owner.ID,
		Ancestry:  []string{owner.ID},
	}))

	agentWithRead := &fakeAgentIdentity{
		id:        agentID,
		projectID: projA,
		scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead},
		ancestry:  []string{owner.ID},
	}
	agentNoRead := &fakeAgentIdentity{
		id:        agentID,
		projectID: projA,
		scopes:    []principal.AgentTokenScope{principal.ScopeAgentStatusUpdate},
		ancestry:  []string{owner.ID},
	}

	pathA := "/api/v1/projects/" + projA + "/trigger-sources/github"
	pathB := "/api/v1/projects/" + projB + "/trigger-sources/github"
	missingPath := "/api/v1/projects/" + hubtestutil.TID("ght-prelookup-missing") + "/trigger-sources/github"

	t.Run("non-existent project UUID returns 403 before GetProject", func(t *testing.T) {
		getProjectCalls.Store(0)
		rr := doTriggerReq(t, deps, svc, agentWithRead, http.MethodGet, missingPath, nil)
		assert.Equal(t, http.StatusForbidden, rr.Code, "expected 403 not 404: %s", rr.Body.String())
		assert.Zero(t, getProjectCalls.Load(), "GetProject must not be called for foreign/missing UUID")
	})

	t.Run("existing foreign project returns 403 before GetProject", func(t *testing.T) {
		getProjectCalls.Store(0)
		rr := doTriggerReq(t, deps, svc, agentWithRead, http.MethodGet, pathB, nil)
		assert.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.Zero(t, getProjectCalls.Load(), "GetProject must not be called for foreign project")
	})

	t.Run("missing ScopeProjectRead on own project returns 403 before GetProject", func(t *testing.T) {
		getProjectCalls.Store(0)
		rr := doTriggerReq(t, deps, svc, agentNoRead, http.MethodGet, pathA, nil)
		assert.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.Zero(t, getProjectCalls.Load(), "GetProject must not be called when ScopeProjectRead is missing")
	})

	t.Run("missing ScopeProjectRead on non-existent project returns 403 before GetProject", func(t *testing.T) {
		getProjectCalls.Store(0)
		rr := doTriggerReq(t, deps, svc, agentNoRead, http.MethodGet, missingPath, nil)
		assert.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.Zero(t, getProjectCalls.Load(), "GetProject must not be called when ScopeProjectRead is missing")
	})

	t.Run("positive control same-project agent with ScopeProjectRead returns 200 and calls GetProject", func(t *testing.T) {
		getProjectCalls.Store(0)
		rr := doTriggerReq(t, deps, svc, agentWithRead, http.MethodGet, pathA, nil)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.GreaterOrEqual(t, getProjectCalls.Load(), int64(1), "GetProject counter hook must observe same-project read")
	})
}

func TestProjectGitHubTriggerSettings_RoundTripValidationAndAudit(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	deps.setGitHubTriggersExperiment(true)
	ctx := context.Background()

	owner, ownerAuth := createUserForTriggerTest(t, s, "ght-rt-owner", store.UserRoleMember)
	admin, adminAuth := createUserForTriggerTest(t, s, "ght-rt-admin", store.UserRoleMember)
	projID := hubtestutil.TID("ght-rt-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:      projID,
		Name:    "rt-proj",
		Slug:    "rt-proj",
		Created: time.Now().UTC(),
		Updated: time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, s, projID, owner.ID, store.ProjectRoleOwner)
	bindProjectRoleForTriggerTest(t, s, projID, admin.ID, store.ProjectRoleAdmin)

	path := "/api/v1/projects/" + projID + "/trigger-sources/github"

	// Initial defaults.
	rr := doTriggerReq(t, deps, svc, ownerAuth, http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp ProjectGitHubTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.False(t, resp.UnmatchedCommandReply)
	assert.Equal(t, "", resp.UnmatchedCommandText)
	assert.Empty(t, resp.Warnings)

	// PUT enables unmatched_command_reply + custom text, stamps updated-by, and audits.
	rr = doTriggerReq(t, deps, svc, ownerAuth, http.MethodPut, path, ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
		UnmatchedCommandText:  "Supported commands: /triage, /fix",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.True(t, resp.UnmatchedCommandReply)
	assert.Equal(t, "Supported commands: /triage, /fix", resp.UnmatchedCommandText)

	stored, err := s.GetProject(ctx, projID)
	require.NoError(t, err)
	assert.Equal(t, "true", stored.Annotations[AnnotationGitHubTriggersUnmatchedReply])
	assert.Equal(t, "Supported commands: /triage, /fix", stored.Annotations[AnnotationGitHubTriggersUnmatchedText])
	assert.Equal(t, owner.ID, stored.Annotations[AnnotationGitHubTriggersUpdatedBy])

	audits, total, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: GithubTriggerSettingsAuditMutation,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, audits, 1)
	assert.Equal(t, projID, audits[0].TargetID)
	assert.Equal(t, owner.ID, audits[0].ActorPrincipalID)
	assert.Equal(t, "unmatched_command_reply=false,unmatched_command_text_bytes=0", audits[0].BeforeSummary)
	assert.Equal(t, "unmatched_command_reply=true,unmatched_command_text_bytes=33", audits[0].AfterSummary)

	// Second PUT by admin clears unmatched_command_text, updates updated-by, and writes a second audit record.
	rr = doTriggerReq(t, deps, svc, adminAuth, http.MethodPut, path, ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: false,
		UnmatchedCommandText:  "",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	stored, err = s.GetProject(ctx, projID)
	require.NoError(t, err)
	assert.Equal(t, "false", stored.Annotations[AnnotationGitHubTriggersUnmatchedReply])
	_, hasTextKey := stored.Annotations[AnnotationGitHubTriggersUnmatchedText]
	assert.False(t, hasTextKey, "empty unmatched_command_text must delete the annotation key")
	assert.Equal(t, admin.ID, stored.Annotations[AnnotationGitHubTriggersUpdatedBy])

	audits, total, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: GithubTriggerSettingsAuditMutation,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	require.Len(t, audits, 2)

	// Validation errors -> 400.
	rr = doTriggerReq(t, deps, svc, ownerAuth, http.MethodPut, path, ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
		UnmatchedCommandText:  strings.Repeat("x", MaxGitHubTriggersUnmatchedTextBytes+1),
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())

	rr = doTriggerRawReq(t, deps, svc, ownerAuth, http.MethodPut, path, []byte(`{"unmatched_command_reply":true,"unmatched_command_text":"bad\u0000nul"}`))
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())

	rr = doTriggerRawReq(t, deps, svc, ownerAuth, http.MethodPut, path, []byte(`{"unmatched_command_reply":"not-a-bool"}`))
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())

	// Empty actor principal on write is refused content-free (500) rather than
	// leaving the previous editor's updated-by stamped on a new mutation.
	emptyPrincipalReq := httptest.NewRequest(http.MethodPut, path, nil)
	emptyPrincipalRR := httptest.NewRecorder()
	svc.PersistProjectGitHubTriggerSettings(emptyPrincipalRR, emptyPrincipalReq, stored, ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
		UnmatchedCommandText:  "must-not-persist-or-echo",
	})
	assert.Equal(t, http.StatusInternalServerError, emptyPrincipalRR.Code, emptyPrincipalRR.Body.String())
	assert.NotContains(t, emptyPrincipalRR.Body.String(), "must-not-persist-or-echo")

	storedAfterRefusal, err := s.GetProject(ctx, projID)
	require.NoError(t, err)
	assert.Equal(t, "false", storedAfterRefusal.Annotations[AnnotationGitHubTriggersUnmatchedReply])
	assert.Equal(t, admin.ID, storedAfterRefusal.Annotations[AnnotationGitHubTriggersUpdatedBy])
	audits, total, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: GithubTriggerSettingsAuditMutation,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	require.Len(t, audits, 2)
}

// allowAllAuthorizeDeps wraps fakeDeps with an Authorize implementation that
// always allows, so direct-call unit tests can pin inner handler guards
// independently of AuthzService decisions.
type allowAllAuthorizeDeps struct {
	*fakeDeps
	authorizeCalls atomic.Int64
}

func (d *allowAllAuthorizeDeps) Authorize(_ http.ResponseWriter, _ *http.Request, _ authzkernel.Resource, _ authzkernel.Action) bool {
	d.authorizeCalls.Add(1)
	return true
}
