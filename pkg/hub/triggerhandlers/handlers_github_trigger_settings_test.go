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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

	// 5. Agent credentials are refused on both GET and PUT.
	agentAuth := &fakeAgentIdentity{
		id:        hubtestutil.TID("ght-agent"),
		projectID: projID,
		scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead},
		ancestry:  []string{owner.ID},
	}
	rr = doTriggerReq(t, deps, svc, agentAuth, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = doTriggerReq(t, deps, svc, agentAuth, http.MethodPut, path, validPut)
	assert.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())

	// 6. Non-existent project returns 404 to a caller with system-wide read/configure.
	missingPath := "/api/v1/projects/" + hubtestutil.TID("missing-proj") + "/trigger-sources/github"
	rr = doTriggerReq(t, deps, svc, superAuth, http.MethodGet, missingPath, nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)
	rr = doTriggerReq(t, deps, svc, superAuth, http.MethodPut, missingPath, validPut)
	assert.Equal(t, http.StatusNotFound, rr.Code)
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

// TestProjectGitHubTriggerSettings_ScopedTokens pins bearer-token boundary and
// selector enforcement for GET and PUT /api/v1/projects/{id}/trigger-sources/github.
func TestProjectGitHubTriggerSettings_ScopedTokens(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	deps.setGitHubTriggersExperiment(true)
	ctx := context.Background()

	owner, ownerAuth := createUserForTriggerTest(t, s, "ght-tok-owner", store.UserRoleMember)
	projID := hubtestutil.TID("ght-tok-proj")
	otherProjID := hubtestutil.TID("ght-tok-other")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:      projID,
		Name:    "ght-tok-proj",
		Slug:    "ght-tok-proj",
		OwnerID: owner.ID,
		Created: time.Now().UTC(),
		Updated: time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, s, projID, owner.ID, store.ProjectRoleOwner)
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:      otherProjID,
		Name:    "ght-tok-other",
		Slug:    "ght-tok-other",
		OwnerID: owner.ID,
		Created: time.Now().UTC(),
		Updated: time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, s, otherProjID, owner.ID, store.ProjectRoleOwner)

	hubBoundary := principal.TokenBoundary{Kind: principal.BoundaryKindHub}
	projBoundary := principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: projID}
	otherBoundary := principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: otherProjID}

	projReadTok := triggerTestUAT(t, ownerAuth, projBoundary, "project:read")
	projConfigureTok := triggerTestUAT(t, ownerAuth, projBoundary, "github_trigger:configure")
	otherProjBothTok := triggerTestUAT(t, ownerAuth, otherBoundary, "project:read", "github_trigger:configure")
	hubReadTok := triggerTestUAT(t, ownerAuth, hubBoundary, "project:read")
	hubConfigureTok := triggerTestUAT(t, ownerAuth, hubBoundary, "github_trigger:configure")
	hubUnrelatedTok := triggerTestUAT(t, ownerAuth, hubBoundary, "template:read")

	path := "/api/v1/projects/" + projID + "/trigger-sources/github"
	putBody := ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
		UnmatchedCommandText:  "Scoped token update",
	}

	// GET requires project:read on a covering boundary (projID or hub).
	rec := doTriggerReq(t, deps, svc, projReadTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doTriggerReq(t, deps, svc, hubReadTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doTriggerReq(t, deps, svc, projConfigureTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "configure selector without project:read must fail GET: %s", rec.Body.String())

	rec = doTriggerReq(t, deps, svc, otherProjBothTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "other-project boundary must fail GET: %s", rec.Body.String())

	rec = doTriggerReq(t, deps, svc, hubUnrelatedTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "unrelated hub token must fail GET: %s", rec.Body.String())

	// PUT requires github_trigger:configure on a covering boundary (projID or hub).
	rec = doTriggerReq(t, deps, svc, projReadTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "project:read without github_trigger:configure must fail PUT: %s", rec.Body.String())

	rec = doTriggerReq(t, deps, svc, otherProjBothTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "other-project boundary must fail PUT: %s", rec.Body.String())

	rec = doTriggerReq(t, deps, svc, hubUnrelatedTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "unrelated hub token must fail PUT: %s", rec.Body.String())

	rec = doTriggerReq(t, deps, svc, projConfigureTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doTriggerReq(t, deps, svc, hubConfigureTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
