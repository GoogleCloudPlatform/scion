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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setJiraTriggersExperimentsForPresets(t *testing.T, srv *Server, githubOn, jiraOn bool) {
	t.Helper()
	overrides := map[string]bool{
		experiments.Triggers:        githubOn || jiraOn,
		experiments.GitHubTriggers:  githubOn,
		experiments.JiraIntegration: jiraOn,
		experiments.JiraTriggers:    jiraOn,
	}
	raw, err := json.Marshal(map[string]any{"overrides": overrides})
	require.NoError(t, err)
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(raw))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, err = ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
}

func TestTriggerPresets_NeutralRouteGate_JiraOnly(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	memberID := tid("jira-presets-member")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "jira-presets-member@example.com", DisplayName: "Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now().UTC(),
	}))
	member := NewAuthenticatedUser(memberID, "jira-presets-member@example.com", "Member", store.UserRoleMember, "api")

	doAsMember := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var rdr *bytes.Reader
		if body != nil {
			b, err := json.Marshal(body)
			require.NoError(t, err)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req = req.WithContext(contextWithCredentialContext(
			contextWithIdentity(ctx, member),
			CredentialContext{Kind: CredentialKindInteractive},
		))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		return rr
	}

	// Both GitHub and Jira triggers off -> 404 route not found.
	setJiraTriggersExperimentsForPresets(t, srv, false, false)
	rr := doAsMember(http.MethodGet, "/api/v1/trigger-presets", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "jira.status_changed",
		"fields": map[string]any{"status": "Done"},
	})
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// Enable ONLY Jira triggers (GitHub triggers stays off).
	setJiraTriggersExperimentsForPresets(t, srv, false, true)

	// GET /api/v1/trigger-presets returns only the 4 Jira presets.
	rr = doAsMember(http.MethodGet, "/api/v1/trigger-presets", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var presets []hubclient.TriggerPreset
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &presets))
	require.Len(t, presets, 4)
	for _, p := range presets {
		assert.Equal(t, store.TriggerSourceKindJira, p.Source)
	}

	// Filtered by source=jira returns 4; source=github returns [] because github_triggers is off.
	rr = doAsMember(http.MethodGet, "/api/v1/trigger-presets?source=jira", nil)
	require.Equal(t, http.StatusOK, rr.Code)
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &presets))
	require.Len(t, presets, 4)

	rr = doAsMember(http.MethodGet, "/api/v1/trigger-presets?source=github", nil)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, "[]", rr.Body.String())

	// Compiling a GitHub preset fails with unknown_preset while github_triggers is off.
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "github.command",
		"fields": map[string]any{"command": "review"},
	})
	require.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "unknown_preset")

	// Compiling a Jira preset succeeds statelessly (project_id omitted).
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "jira.status_changed",
		"fields": map[string]any{"status": "In Progress"},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var compiled hubclient.CompiledTriggerPreset
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &compiled))
	assert.Equal(t, []string{"jira.issue.updated"}, compiled.Match.Types)
	require.Len(t, compiled.Match.Rules, 1)
	assert.Contains(t, compiled.Match.Rules[0].Expr, `event.attributes.status_to == 'In Progress'`)
	assert.NotContains(t, rr.Body.String(), "githubToken")
}

func TestTriggerPresets_CompileProjectID_AuthzAndResolveFields(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setJiraTriggersExperimentsForPresets(t, srv, true, true)

	// Wrap the jira provider with call counters so denied paths can prove no
	// provider hook ran (authz-before-provider ordering).
	jiraReg, ok := LookupTriggerSourceHub("jira")
	require.True(t, ok)
	require.NotNil(t, jiraReg.Presets)
	var resolveCalls, compileCalls int
	wrapped := *jiraReg.Presets
	origResolve, origCompile := wrapped.ResolveFields, wrapped.Compile
	wrapped.ResolveFields = func(c context.Context, sv *Server, pid, preset string, f map[string]any) (map[string]any, *TriggerPresetCompileError, error) {
		resolveCalls++
		return origResolve(c, sv, pid, preset, f)
	}
	wrapped.Compile = func(preset string, f map[string]any) (any, *TriggerPresetCompileError) {
		compileCalls++
		return origCompile(preset, f)
	}
	jiraReg.Presets = &wrapped
	RegisterTestTriggerSourceHub(t, "jira", jiraReg)

	// Create owner (has ActionRead on projLinked and projUnlinked) and outsider (no access).
	ownerID := tid("jira-preset-owner")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: ownerID, Email: "jira-preset-owner@example.com", DisplayName: "Owner",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now().UTC(),
	}))
	ownerAuth := NewAuthenticatedUser(ownerID, "jira-preset-owner@example.com", "Owner", store.UserRoleMember, "api")

	outsiderID := tid("jira-preset-outsider")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: outsiderID, Email: "jira-preset-outsider@example.com", DisplayName: "Outsider",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now().UTC(),
	}))
	outsiderAuth := NewAuthenticatedUser(outsiderID, "jira-preset-outsider@example.com", "Outsider", store.UserRoleMember, "api")

	projLinkedID := tid("jira-preset-linked")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projLinkedID, Name: "jira-preset-linked", Slug: "jira-preset-linked",
		CreatedBy: ownerID,
	}))
	projAdminRole, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               tid("jira-preset-owner-rb"),
		RoleDefinitionID: projAdminRole.ID,
		PrincipalType:    "user",
		PrincipalID:      ownerID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projLinkedID,
	})
	require.NoError(t, err)

	projUnlinkedID := tid("jira-preset-unlinked")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projUnlinkedID, Name: "jira-preset-unlinked", Slug: "jira-preset-unlinked",
		CreatedBy: ownerID,
	}))
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               tid("jira-preset-owner-unlinked-rb"),
		RoleDefinitionID: projAdminRole.ID,
		PrincipalType:    "user",
		PrincipalID:      ownerID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projUnlinkedID,
	})
	require.NoError(t, err)

	// Register ASA and link projLinked.
	asaID := tid("jira-preset-asa")
	require.NoError(t, s.CreateJiraServiceAccount(ctx, &store.JiraServiceAccount{
		ID:          asaID,
		Name:        "eng-asa",
		ClientID:    "client-1",
		AccountID:   "712020:asa-resolved-1",
		DisplayName: "Eng ASA",
		Status:      store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		Created:     time.Now().UTC(),
		Updated:     time.Now().UTC(),
	}))
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        projLinkedID,
		ServiceAccountID: asaID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		TriggersEnabled:  true,
		Created:          time.Now().UTC(),
		Updated:          time.Now().UTC(),
	}))

	doCompileAsUser := func(u UserIdentity, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithCredentialContext(
			contextWithIdentity(ctx, u),
			CredentialContext{Kind: CredentialKindInteractive},
		))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		return rr
	}

	// 1. project_id-empty parity: GitHub compile produces byte-identical output with omitted vs empty project_id.
	rrOmitted := doCompileAsUser(outsiderAuth, map[string]any{
		"preset": "github.command",
		"fields": map[string]any{"command": "review"},
	})
	require.Equal(t, http.StatusOK, rrOmitted.Code)
	rrEmpty := doCompileAsUser(outsiderAuth, map[string]any{
		"preset":     "github.command",
		"project_id": "",
		"fields":     map[string]any{"command": "review"},
	})
	require.Equal(t, http.StatusOK, rrEmpty.Code)
	assert.Equal(t, rrOmitted.Body.String(), rrEmpty.Body.String(), "empty project_id must preserve stateless parity byte-for-byte")

	// 2. Authorized user compiles jira.asa_mentioned with project_id -> resolves ASA account_id.
	rr := doCompileAsUser(ownerAuth, map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": projLinkedID,
		"fields":     map[string]any{"project_key": "ENG"},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var compiled hubclient.CompiledTriggerPreset
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &compiled))
	require.Len(t, compiled.Match.Rules, 1)
	assert.Contains(t, compiled.Match.Rules[0].Expr, `'712020:asa-resolved-1' in event.lists.mentions`)
	assert.Equal(t, "712020:asa-resolved-1", compiled.Form.Fields["account_id"])

	// 3. Unreadable project -> 404, identical to a nonexistent project, and no
	// provider hook runs on either path.
	resolveCalls, compileCalls = 0, 0
	rr = doCompileAsUser(outsiderAuth, map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": projLinkedID,
	})
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "712020:asa-resolved-1")
	rrMissing := doCompileAsUser(outsiderAuth, map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": "nonexistent-project-id-probe",
	})
	assert.Equal(t, rr.Code, rrMissing.Code)
	assert.Equal(t, rr.Body.String(), rrMissing.Body.String(), "unreadable and nonexistent projects must be indistinguishable")
	assert.Zero(t, resolveCalls, "ResolveFields must not run on 404 paths")
	assert.Zero(t, compileCalls, "Compile must not run on 404 paths")

	// 4. Unlinked project with project_id and no account_id -> 400 content-free validation error on account_id.
	rr = doCompileAsUser(ownerAuth, map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": projUnlinkedID,
	})
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "jira_not_linked")
	assert.Contains(t, rr.Body.String(), "account_id")

	// 5. Missing both project_id and account_id -> 400 required on account_id.
	rr = doCompileAsUser(ownerAuth, map[string]any{
		"preset": "jira.asa_mentioned",
	})
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "required")
	assert.Contains(t, rr.Body.String(), "account_id")

	// 6. Agent token: same-project succeeds, cross-project (including nonexistent project ID) returns 403 before GetProject.
	agentID := tid("jira-preset-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID: agentID, Slug: "worker", Name: "worker", ProjectID: projLinkedID, Phase: "running", OwnerID: ownerID,
	}))
	agentTok, err := srv.GenerateAgentToken(agentID, projLinkedID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)

	doCompileAsAgent := func(body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		raw, mErr := json.Marshal(body)
		require.NoError(t, mErr)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Scion-Agent-Token", agentTok)
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		return rr
	}

	rr = doCompileAsAgent(map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": projLinkedID,
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	resolveCalls, compileCalls = 0, 0
	rr = doCompileAsAgent(map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": projUnlinkedID,
	})
	assert.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.Zero(t, resolveCalls, "ResolveFields must not run on the agent 403 path")
	assert.Zero(t, compileCalls, "Compile must not run on the agent 403 path")

	// A same-project agent token WITHOUT project:read is refused before any
	// project lookup (403, not the 404 an unreadable project gets).
	srv.mu.RLock()
	tokSvc := srv.agentTokenService
	srv.mu.RUnlock()
	noReadTok, noReadCred, err := tokSvc.SignAgentToken(AgentTokenGrant{
		AgentID: agentID, ProjectID: projLinkedID, Scopes: []AgentTokenScope{ScopeAgentStatusUpdate},
	}, "")
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, noReadCred))
	resolveCalls, compileCalls = 0, 0
	rawNR, err := json.Marshal(map[string]any{"preset": "jira.asa_mentioned", "project_id": projLinkedID})
	require.NoError(t, err)
	nrReq := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", bytes.NewReader(rawNR))
	nrReq.Header.Set("Content-Type", "application/json")
	nrReq.Header.Set("X-Scion-Agent-Token", noReadTok)
	nrRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(nrRR, nrReq)
	assert.Equal(t, http.StatusForbidden, nrRR.Code, nrRR.Body.String())
	assert.Contains(t, nrRR.Body.String(), "project:read")
	assert.Zero(t, resolveCalls, "ResolveFields must not run without project:read")
	assert.Zero(t, compileCalls, "Compile must not run without project:read")

	// Nonexistent project ID from cross-project agent MUST return 403 (not 404), preventing existence probing.
	rr = doCompileAsAgent(map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": "nonexistent-project-id-probe",
	})
	assert.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
}

func TestProjectJiraTriggerSettings_StaleMentionWarningReadOnly(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setJiraTriggersExperimentsForPresets(t, srv, false, true)

	ownerID := tid("jira-stale-owner")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: ownerID, Email: "jira-stale-owner@example.com", DisplayName: "Owner",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now().UTC(),
	}))
	ownerAuth := NewAuthenticatedUser(ownerID, "jira-stale-owner@example.com", "Owner", store.UserRoleMember, "api")

	projID := tid("jira-stale-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projID, Name: "jira-stale-proj", Slug: "jira-stale-proj",
		CreatedBy: ownerID,
	}))
	projAdminRole, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               tid("jira-stale-owner-rb"),
		RoleDefinitionID: projAdminRole.ID,
		PrincipalType:    "user",
		PrincipalID:      ownerID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projID,
	})
	require.NoError(t, err)

	asa1ID := tid("jira-stale-asa-1")
	require.NoError(t, s.CreateJiraServiceAccount(ctx, &store.JiraServiceAccount{
		ID: asa1ID, Name: "asa-old", ClientID: "c1", AccountID: "712020:old-asa",
		DisplayName: "Old ASA", Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))
	asa2ID := tid("jira-stale-asa-2")
	require.NoError(t, s.CreateJiraServiceAccount(ctx, &store.JiraServiceAccount{
		ID: asa2ID, Name: "asa-new", ClientID: "c2", AccountID: "712020:new-asa",
		DisplayName: "New ASA", Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))

	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID: projID, ServiceAccountID: asa1ID, AccessLevel: store.JiraAccessLevelReadWrite,
		TriggersEnabled: true, Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))

	// Seed a jira.asa_mentioned trigger targeting asa-old.
	origForm := `{"preset":"jira.asa_mentioned","version":1,"fields":{"account_id":"712020:old-asa","action_kind":"dispatch_agent","subject_mode":"new"}}`
	trID := tid("jira-stale-tr")
	require.NoError(t, s.CreateTrigger(ctx, &store.Trigger{
		ID:         trID,
		ProjectID:  projID,
		Name:       "mention-agent",
		SourceKind: store.TriggerSourceKindJira,
		SourceID:   "",
		MatchTypes: []string{"jira.comment.created"},
		MatchRules: []store.TriggerMatchRule{{
			Dialect: "cel",
			Expr:    `has(event.lists.mentions) && '712020:old-asa' in event.lists.mentions`,
		}},
		MatchForm:     origForm,
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"message":"hi"}`,
		SubjectMode:   store.TriggerSubjectModeNew,
		Status:        store.TriggerStatusActive,
		CreatedBy:     ownerID,
	}))

	getSettings := func() ProjectJiraTriggerSettingsResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+projID+"/trigger-sources/jira", nil)
		req = req.WithContext(contextWithCredentialContext(
			contextWithIdentity(ctx, ownerAuth),
			CredentialContext{Kind: CredentialKindInteractive},
		))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var resp ProjectJiraTriggerSettingsResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		return resp
	}

	// While linked to asa1 -> no warnings.
	resp := getSettings()
	assert.True(t, resp.Linked)
	assert.True(t, resp.TriggersEnabled)
	assert.Empty(t, resp.Warnings)

	// Reassign link to asa2 -> GET returns stale-mention warning with "recompile preset" and trigger name,
	// and does NOT rewrite the trigger.
	curLink, err := s.GetJiraProjectLink(ctx, projID)
	require.NoError(t, err)
	_, err = s.MutateJiraProjectLink(ctx, projID, store.JiraProjectLinkMutation{
		Kind:             store.JiraLinkMutationAssign,
		ServiceAccountID: asa2ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		ExpectedUpdated:  curLink.Updated,
	})
	require.NoError(t, err)

	resp = getSettings()
	require.Len(t, resp.Warnings, 1)
	assert.Contains(t, resp.Warnings[0], "mention-agent")
	assert.Contains(t, resp.Warnings[0], "recompile preset")

	// Trigger must remain untouched in the store.
	storedTr, err := s.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, origForm, storedTr.MatchForm)

	// PUT returns the same warnings as GET.
	raw, err := json.Marshal(map[string]any{"triggers_enabled": true})
	require.NoError(t, err)
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/projects/"+projID+"/trigger-sources/jira", bytes.NewReader(raw))
	putReq.Header.Set("Content-Type", "application/json")
	putReq = putReq.WithContext(contextWithCredentialContext(
		contextWithIdentity(ctx, ownerAuth),
		CredentialContext{Kind: CredentialKindInteractive},
	))
	putRR := httptest.NewRecorder()
	srv.mux.ServeHTTP(putRR, putReq)
	require.Equal(t, http.StatusOK, putRR.Code, putRR.Body.String())
	var putResp ProjectJiraTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(putRR.Body.Bytes(), &putResp))
	assert.Equal(t, resp.Warnings, putResp.Warnings)
}

func TestTriggerPresets_Compile_ResolveFieldsErrorClassification(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setJiraTriggersExperimentsForPresets(t, srv, false, true)

	ownerID := tid("resolve-cls-owner")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: ownerID, Email: "resolve-cls-owner@example.com", DisplayName: "Owner",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now().UTC(),
	}))
	owner := NewAuthenticatedUser(ownerID, "resolve-cls-owner@example.com", "Owner", store.UserRoleMember, "api")
	projID := tid("resolve-cls-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projID, Name: "resolve-cls-proj", Slug: "resolve-cls-proj", CreatedBy: ownerID,
	}))
	role, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: tid("resolve-cls-rb"), RoleDefinitionID: role.ID, PrincipalType: "user",
		PrincipalID: ownerID, ScopeType: store.RoleScopeProject, ScopeID: projID,
	})
	require.NoError(t, err)

	jiraReg, ok := LookupTriggerSourceHub("jira")
	require.True(t, ok)
	var stubResolve func() (map[string]any, *TriggerPresetCompileError, error)
	var compileCalls int
	var compiledWith map[string]any
	wrapped := *jiraReg.Presets
	wrapped.ResolveFields = func(context.Context, *Server, string, string, map[string]any) (map[string]any, *TriggerPresetCompileError, error) {
		return stubResolve()
	}
	wrapped.Compile = func(_ string, f map[string]any) (any, *TriggerPresetCompileError) {
		compileCalls++
		compiledWith = f
		return map[string]any{"ok": true}, nil
	}
	jiraReg.Presets = &wrapped
	RegisterTestTriggerSourceHub(t, "jira", jiraReg)

	do := func(projectID string) *httptest.ResponseRecorder {
		t.Helper()
		raw, mErr := json.Marshal(map[string]any{"preset": "jira.asa_mentioned", "project_id": projectID, "fields": map[string]any{"k": "v"}})
		require.NoError(t, mErr)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithCredentialContext(contextWithIdentity(ctx, owner), CredentialContext{Kind: CredentialKindInteractive}))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		return rr
	}

	// Infrastructure error -> 500, generic body, Compile never called.
	stubResolve = func() (map[string]any, *TriggerPresetCompileError, error) {
		return nil, nil, errors.New("db exploded: secret-detail")
	}
	rr := do(projID)
	assert.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "secret-detail")
	assert.Zero(t, compileCalls)

	// Compile error -> 400 with fields, Compile never called.
	stubResolve = func() (map[string]any, *TriggerPresetCompileError, error) {
		return nil, &TriggerPresetCompileError{
			Message: "preset field validation failed",
			Fields:  []TriggerPresetFieldError{{Field: "account_id", Code: "required", Message: "m"}},
		}, nil
	}
	rr = do(projID)
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "account_id")
	assert.Zero(t, compileCalls)

	// Both nil -> Compile once with the resolved map.
	stubResolve = func() (map[string]any, *TriggerPresetCompileError, error) {
		return map[string]any{"resolved": "yes"}, nil, nil
	}
	rr = do(projID)
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 1, compileCalls)
	assert.Equal(t, map[string]any{"resolved": "yes"}, compiledWith)

	// project_id empty: ResolveFields is not consulted (stateless parity).
	stubResolve = func() (map[string]any, *TriggerPresetCompileError, error) {
		t.Fatal("ResolveFields must not run without project_id")
		return nil, nil, nil
	}
	compileCalls = 0
	rr = do("")
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 1, compileCalls)
	assert.Equal(t, map[string]any{"k": "v"}, compiledWith)
}

func TestResolveJiraTriggerPresetFields_StoreFaultIsError(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Business state (no link): compile error, not an error.
	fields, cErr, err := resolveJiraTriggerPresetFields(ctx, srv, tid("no-such-project"), "jira.asa_mentioned", nil)
	require.NoError(t, err)
	require.NotNil(t, cErr)
	assert.Nil(t, fields)
	assert.Equal(t, "jira_not_linked", cErr.Fields[0].Code)

	// Infrastructure fault (canceled context against the store): error, no compile error.
	_ = s
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	fields, cErr, err = resolveJiraTriggerPresetFields(canceled, srv, tid("any-project"), "jira.asa_mentioned", nil)
	require.Error(t, err)
	assert.Nil(t, cErr)
	assert.Nil(t, fields)
	assert.False(t, errors.Is(err, store.ErrNotFound))
}
