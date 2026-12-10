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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	trigjira "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/jira"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerPresets_NeutralRouteGate_JiraOnly(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()

	_, member := createUserForTriggerTest(t, s, "jira-presets-member", store.UserRoleMember)

	doAsMember := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		return doTriggerReq(t, deps, svc, member, method, path, body)
	}

	// Both GitHub and Jira triggers off -> 404 route not found.
	deps.setJiraTriggersExperiments(false, false)
	rr := doAsMember(http.MethodGet, "/api/v1/trigger-presets", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "jira.status_changed",
		"fields": map[string]any{"status": "Done"},
	})
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// Enable ONLY Jira triggers (GitHub triggers stays off).
	deps.setJiraTriggersExperiments(false, true)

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
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	ctx := context.Background()
	deps.setJiraTriggersExperiments(true, true)

	// Wrap the jira provider with call counters so denied paths can prove no
	// provider hook ran (authz-before-provider ordering).
	var resolveCalls, compileCalls int
	deps.resolveJiraHookFn = func(c context.Context, pid, preset string, f map[string]any) (map[string]any, *TriggerPresetCompileErrorView, error) {
		resolveCalls++
		return deps.defaultResolveJiraPresetFields(c, pid, preset, f)
	}
	deps.compileJiraHookFn = func(preset string, f map[string]any) (any, *TriggerPresetCompileErrorView) {
		compileCalls++
		compiled, err := trigjira.CompilePreset(trigjira.CompilePresetRequest{Preset: preset, Fields: f})
		if err != nil {
			var cErr *trigjira.PresetCompileError
			if errors.As(err, &cErr) {
				return nil, convertJiraCompileErr(cErr)
			}
			return nil, &TriggerPresetCompileErrorView{Message: "preset compilation failed"}
		}
		return compiled, nil
	}

	// Create owner (has ActionRead on projLinked and projUnlinked) and outsider (no access).
	owner, ownerAuth := createUserForTriggerTest(t, s, "jira-preset-owner", store.UserRoleMember)
	_, outsiderAuth := createUserForTriggerTest(t, s, "jira-preset-outsider", store.UserRoleMember)

	projLinkedID := hubtestutil.TID("jira-preset-linked")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projLinkedID, Name: "jira-preset-linked", Slug: "jira-preset-linked",
		CreatedBy: owner.ID, Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, s, projLinkedID, owner.ID, store.ProjectRoleAdmin)

	projUnlinkedID := hubtestutil.TID("jira-preset-unlinked")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projUnlinkedID, Name: "jira-preset-unlinked", Slug: "jira-preset-unlinked",
		CreatedBy: owner.ID, Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, s, projUnlinkedID, owner.ID, store.ProjectRoleAdmin)

	// Register ASA and link projLinked.
	asaID := hubtestutil.TID("jira-preset-asa")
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

	doCompile := func(id principal.Identity, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		return doTriggerReq(t, deps, svc, id, http.MethodPost, "/api/v1/trigger-presets/compile", body)
	}

	// 1. project_id-empty parity: GitHub compile produces byte-identical output with omitted vs empty project_id.
	rrOmitted := doCompile(outsiderAuth, map[string]any{
		"preset": "github.command",
		"fields": map[string]any{"command": "review"},
	})
	require.Equal(t, http.StatusOK, rrOmitted.Code)
	rrEmpty := doCompile(outsiderAuth, map[string]any{
		"preset":     "github.command",
		"project_id": "",
		"fields":     map[string]any{"command": "review"},
	})
	require.Equal(t, http.StatusOK, rrEmpty.Code)
	assert.Equal(t, rrOmitted.Body.String(), rrEmpty.Body.String(), "empty project_id must preserve stateless parity byte-for-byte")

	// 2. Authorized user compiles jira.asa_mentioned with project_id -> resolves ASA account_id.
	rr := doCompile(ownerAuth, map[string]any{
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
	rr = doCompile(outsiderAuth, map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": projLinkedID,
	})
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "712020:asa-resolved-1")
	rrMissing := doCompile(outsiderAuth, map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": "nonexistent-project-id-probe",
	})
	assert.Equal(t, rr.Code, rrMissing.Code)
	assert.Equal(t, rr.Body.String(), rrMissing.Body.String(), "unreadable and nonexistent projects must be indistinguishable")
	assert.Zero(t, resolveCalls, "ResolveFields must not run on 404 paths")
	assert.Zero(t, compileCalls, "Compile must not run on 404 paths")

	// 4. Unlinked project with project_id and no account_id -> 400 content-free validation error on account_id.
	rr = doCompile(ownerAuth, map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": projUnlinkedID,
	})
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "jira_not_linked")
	assert.Contains(t, rr.Body.String(), "account_id")

	// 5. Missing both project_id and account_id -> 400 required on account_id.
	rr = doCompile(ownerAuth, map[string]any{
		"preset": "jira.asa_mentioned",
	})
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "required")
	assert.Contains(t, rr.Body.String(), "account_id")

	// 6. Agent token: same-project succeeds, cross-project (including nonexistent project ID) returns 403 before GetProject.
	agentID := hubtestutil.TID("jira-preset-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID: agentID, Slug: "worker", Name: "worker", ProjectID: projLinkedID, Phase: "running", OwnerID: owner.ID,
	}))
	agentAuth := &fakeAgentIdentity{
		id:        agentID,
		projectID: projLinkedID,
		scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead, principal.ScopeAgentStatusUpdate},
	}

	rr = doCompile(agentAuth, map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": projLinkedID,
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	resolveCalls, compileCalls = 0, 0
	rr = doCompile(agentAuth, map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": projUnlinkedID,
	})
	assert.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.Zero(t, resolveCalls, "ResolveFields must not run on the agent 403 path")
	assert.Zero(t, compileCalls, "Compile must not run on the agent 403 path")

	// A same-project agent token WITHOUT project:read is refused before any
	// project lookup (403, not the 404 an unreadable project gets).
	noReadAgent := &fakeAgentIdentity{
		id:        agentID,
		projectID: projLinkedID,
		scopes:    []principal.AgentTokenScope{principal.ScopeAgentStatusUpdate},
	}
	resolveCalls, compileCalls = 0, 0
	nrRR := doCompile(noReadAgent, map[string]any{"preset": "jira.asa_mentioned", "project_id": projLinkedID})
	assert.Equal(t, http.StatusForbidden, nrRR.Code, nrRR.Body.String())
	assert.Contains(t, nrRR.Body.String(), "project:read")
	assert.Zero(t, resolveCalls, "ResolveFields must not run without project:read")
	assert.Zero(t, compileCalls, "Compile must not run without project:read")

	// Nonexistent project ID from cross-project agent MUST return 403 (not 404), preventing existence probing.
	rr = doCompile(agentAuth, map[string]any{
		"preset":     "jira.asa_mentioned",
		"project_id": "nonexistent-project-id-probe",
	})
	assert.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
}

func TestTriggerPresets_Compile_ResolveFieldsErrorClassification(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	ctx := context.Background()
	deps.setJiraTriggersExperiments(false, true)

	owner, ownerAuth := createUserForTriggerTest(t, s, "resolve-cls-owner", store.UserRoleMember)
	projID := hubtestutil.TID("resolve-cls-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projID, Name: "resolve-cls-proj", Slug: "resolve-cls-proj", CreatedBy: owner.ID,
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, s, projID, owner.ID, store.ProjectRoleAdmin)

	var stubResolve func() (map[string]any, *TriggerPresetCompileErrorView, error)
	var compileCalls int
	var compiledWith map[string]any
	deps.resolveJiraHookFn = func(context.Context, string, string, map[string]any) (map[string]any, *TriggerPresetCompileErrorView, error) {
		return stubResolve()
	}
	deps.compileJiraHookFn = func(_ string, f map[string]any) (any, *TriggerPresetCompileErrorView) {
		compileCalls++
		compiledWith = f
		return map[string]any{"ok": true}, nil
	}

	do := func(projectID string) *httptest.ResponseRecorder {
		t.Helper()
		return doTriggerReq(t, deps, svc, ownerAuth, http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
			"preset":     "jira.asa_mentioned",
			"project_id": projectID,
			"fields":     map[string]any{"k": "v"},
		})
	}

	// Infrastructure error -> 500, generic body, Compile never called.
	stubResolve = func() (map[string]any, *TriggerPresetCompileErrorView, error) {
		return nil, nil, errors.New("db exploded: secret-detail")
	}
	rr := do(projID)
	assert.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "secret-detail")
	assert.Zero(t, compileCalls)

	// Compile error -> 400 with fields, Compile never called.
	stubResolve = func() (map[string]any, *TriggerPresetCompileErrorView, error) {
		return nil, &TriggerPresetCompileErrorView{
			Message: "preset field validation failed",
			Fields:  []TriggerPresetFieldErrorView{{Field: "account_id", Code: "required", Message: "m"}},
		}, nil
	}
	rr = do(projID)
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "account_id")
	assert.Zero(t, compileCalls)

	// Both nil -> Compile once with the resolved map.
	stubResolve = func() (map[string]any, *TriggerPresetCompileErrorView, error) {
		return map[string]any{"resolved": "yes"}, nil, nil
	}
	rr = do(projID)
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 1, compileCalls)
	assert.Equal(t, map[string]any{"resolved": "yes"}, compiledWith)

	// project_id empty: ResolveFields is not consulted (stateless parity).
	stubResolve = func() (map[string]any, *TriggerPresetCompileErrorView, error) {
		t.Fatal("ResolveFields must not run without project_id")
		return nil, nil, nil
	}
	compileCalls = 0
	rr = do("")
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 1, compileCalls)
	assert.Equal(t, map[string]any{"k": "v"}, compiledWith)
}
