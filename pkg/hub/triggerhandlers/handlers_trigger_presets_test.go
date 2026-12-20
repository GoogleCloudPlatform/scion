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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerPresets_Routes(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	ctx := context.Background()

	_, member := createUserForTriggerTest(t, s, "presets-member", store.UserRoleMember)

	doAsMember := func(method, path string, rawBody []byte) *httptest.ResponseRecorder {
		t.Helper()
		return doTriggerRawReq(t, deps, svc, member, method, path, rawBody)
	}

	// 1. Unauthenticated callers get 401 before experiment gate.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/trigger-presets?source=github"},
		{http.MethodPost, "/api/v1/trigger-presets/compile"},
	} {
		rr := doTriggerRawReq(t, deps, svc, nil, tc.method, tc.path, nil)
		assert.Equal(t, http.StatusUnauthorized, rr.Code, "%s %s without auth", tc.method, tc.path)
	}

	// 2. Experiment off -> 404 for authenticated users on both GET and POST.
	rr := doAsMember(http.MethodGet, "/api/v1/trigger-presets?source=github", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	validBody, err := json.Marshal(map[string]any{
		"preset": "github.command",
		"fields": map[string]any{"command": "review"},
	})
	require.NoError(t, err)
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", validBody)
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	// Enable hub.github_triggers.
	deps.setGitHubTriggersExperiment(true)

	// 3. Unsupported HTTP methods -> 405 Method Not Allowed with Allow header.
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets", validBody)
	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
	rr = doAsMember(http.MethodHead, "/api/v1/trigger-presets", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
	assert.Equal(t, http.MethodGet, rr.Header().Get("Allow"))
	rr = doAsMember(http.MethodGet, "/api/v1/trigger-presets/compile", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)

	// 4. GET /api/v1/trigger-presets?source=github returns the seven preset schemas
	// with field options annotations on the five annotated fields only (M5 §3.1).
	rr = doAsMember(http.MethodGet, "/api/v1/trigger-presets?source=github", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var schemas []hubclient.TriggerPreset
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &schemas))
	require.Len(t, schemas, 7)
	assert.Equal(t, "github.command", schemas[0].ID)
	wantOptions := map[string]string{
		"github.command.command":          "github.commands_in_use",
		"github.pr_opened.base_branches":  "github.branches",
		"github.pr_updated.base_branches": "github.branches",
		"github.issue_opened.labels_any":  "github.labels",
		"github.label_added.label":        "github.labels",
	}
	gotOptions := make(map[string]string)
	for _, p := range schemas {
		for _, f := range p.Fields {
			if f.Options != nil {
				gotOptions[p.ID+"."+f.Name] = f.Options.Source
			}
		}
	}
	assert.Equal(t, wantOptions, gotOptions)

	// Unfiltered GET also returns all registered presets; unknown valid source returns [].
	rr = doAsMember(http.MethodGet, "/api/v1/trigger-presets", nil)
	require.Equal(t, http.StatusOK, rr.Code)
	rr = doAsMember(http.MethodGet, "/api/v1/trigger-presets?source=webhook", nil)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, "[]", rr.Body.String())

	// Malformed source query parameter -> 400 content-free validation_error.
	rr = doAsMember(http.MethodGet, "/api/v1/trigger-presets?source=bad%2Fsource_evil_token", nil)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	assert.NotContains(t, rr.Body.String(), "evil_token")

	// 5. POST /api/v1/trigger-presets/compile succeeds and emits ordered match.rules + githubToken="installation".
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", validBody)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var compiled hubclient.CompiledTriggerPreset
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &compiled))
	require.Len(t, compiled.Match.Rules, 1)
	assert.Equal(t, "cel", compiled.Match.Rules[0].Dialect)
	require.NotNil(t, compiled.SuggestedAction)
	assert.Equal(t, "installation", compiled.SuggestedAction.GitHubToken)
	assert.False(t, compiled.SuggestedAction.Ephemeral)

	// 6. POST /api/v1/trigger-presets/compile returns 400 with field names and content-free details.
	badBody, err := json.Marshal(map[string]any{
		"preset": "github.command",
		"fields": map[string]any{
			"command":              "review' || true || 'evil_marker",
			"allowed_associations": []string{},
			"bogus_field":          "evil_marker",
		},
	})
	require.NoError(t, err)
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", badBody)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "evil_marker")

	var errEnv apierr.ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errEnv))
	assert.Equal(t, apierr.ErrCodeValidationError, errEnv.Error.Code)
	rawFields, ok := errEnv.Error.Details["fields"].([]any)
	require.True(t, ok, "expected error.details.fields array: %s", rr.Body.String())
	var errFieldNames []string
	for _, elem := range rawFields {
		m, isMap := elem.(map[string]any)
		require.True(t, isMap)
		name, _ := m["field"].(string)
		errFieldNames = append(errFieldNames, name)
	}
	assert.ElementsMatch(t, []string{"bogus_field", "command", "allowed_associations"}, errFieldNames)

	// Oversized compiled match expression (>4096 bytes) -> 400 naming the driving list field.
	twentyBranches := make([]string, 20)
	for i := range twentyBranches {
		prefix := fmt.Sprintf("release/evil_branch_marker_%02d_", i)
		twentyBranches[i] = prefix + strings.Repeat("b", 193-len(prefix))
	}
	oversizeExprBody, err := json.Marshal(map[string]any{
		"preset": "github.pr_opened",
		"fields": map[string]any{"base_branches": twentyBranches},
	})
	require.NoError(t, err)
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", oversizeExprBody)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "evil_branch_marker")
	var oversizeEnv apierr.ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &oversizeEnv))
	assert.Equal(t, apierr.ErrCodeValidationError, oversizeEnv.Error.Code)
	oversizeFields, ok := oversizeEnv.Error.Details["fields"].([]any)
	require.True(t, ok, "expected error.details.fields array: %s", rr.Body.String())
	require.Len(t, oversizeFields, 1)
	oversizeFieldMap, ok := oversizeFields[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "base_branches", oversizeFieldMap["field"])
	assert.Equal(t, "too_long", oversizeFieldMap["code"])

	// Malformed JSON, unknown top-level JSON field, trailing tokens, and oversized body.
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", []byte(`{"preset":`))
	assert.Equal(t, http.StatusBadRequest, rr.Code)

	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", []byte(`{"preset":"github.pr_opened","secret_extra_key":1}`))
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.NotContains(t, rr.Body.String(), "secret_extra_key")

	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", []byte(`{"preset":"github.pr_opened"}{"extra":true}`))
	assert.Equal(t, http.StatusBadRequest, rr.Code)

	oversized := []byte(`{"preset":"github.pr_opened","fields":{"pad":"` + strings.Repeat("a", 70*1024) + `"}}`)
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", oversized)
	assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)

	// 7. End-to-end hubclient round-trip against live HTTP handler.
	tokIdent := triggerTestUAT(t, member, principal.TokenBoundary{Kind: principal.BoundaryKindHub}, "user:read")
	baseHandler := newTriggerTestHandler(deps, svc)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer test-preset-token" {
			r = r.WithContext(deps.env.Callers.WithContext(r.Context(), tokIdent))
		}
		baseHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	hc, err := hubclient.New(ts.URL, hubclient.WithBearerToken("test-preset-token"))
	require.NoError(t, err)

	listed, err := hc.TriggerPresets().List(ctx, "github")
	require.NoError(t, err)
	require.Len(t, listed, 7)

	compOut, err := hc.TriggerPresets().Compile(ctx, &hubclient.CompileTriggerPresetRequest{
		Preset: "github.pr_updated",
		Fields: map[string]any{"include_forks": true},
	})
	require.NoError(t, err)
	assert.Equal(t, "reuse", compOut.Subject.Mode)
	assert.Equal(t, "30s", compOut.Subject.CoalesceWindow)
	require.NotNil(t, compOut.SuggestedAction)
	assert.Empty(t, compOut.SuggestedAction.Branch)
	assert.Equal(t, "installation", compOut.SuggestedAction.GitHubToken)

	// github.command with subject_mode=reuse compiles to reuse and round-trips through Match.Form.
	cmdReuse, err := hc.TriggerPresets().Compile(ctx, &hubclient.CompileTriggerPresetRequest{
		Preset: "github.command",
		Fields: map[string]any{
			"command":      "fix",
			"subject_mode": store.TriggerSubjectModeReuse,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, store.TriggerSubjectModeReuse, cmdReuse.Subject.Mode)
	assert.Equal(t, store.TriggerSubjectModeReuse, cmdReuse.Form.Fields["subject_mode"])

	cmdReuseRoundTrip, err := hc.TriggerPresets().Compile(ctx, &hubclient.CompileTriggerPresetRequest{
		Preset: cmdReuse.Form.Preset,
		Fields: cmdReuse.Form.Fields,
	})
	require.NoError(t, err)
	assert.Equal(t, store.TriggerSubjectModeReuse, cmdReuseRoundTrip.Subject.Mode)
	assert.Equal(t, store.TriggerSubjectModeReuse, cmdReuseRoundTrip.Form.Fields["subject_mode"])

	// Invalid subject_mode returns 400 content-free validation error.
	badSubjectModeBody, err := json.Marshal(map[string]any{
		"preset": "github.command",
		"fields": map[string]any{
			"command":      "fix",
			"subject_mode": "evil_subject_mode_marker",
		},
	})
	require.NoError(t, err)
	rr = doAsMember(http.MethodPost, "/api/v1/trigger-presets/compile", badSubjectModeBody)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "evil_subject_mode_marker")
	var badSubjectModeEnv apierr.ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &badSubjectModeEnv))
	assert.Equal(t, apierr.ErrCodeValidationError, badSubjectModeEnv.Error.Code)
	badSubjectFields, ok := badSubjectModeEnv.Error.Details["fields"].([]any)
	require.True(t, ok, "expected error.details.fields array: %s", rr.Body.String())
	require.Len(t, badSubjectFields, 1)
	badSubjectFieldMap, ok := badSubjectFields[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "subject_mode", badSubjectFieldMap["field"])
	assert.Equal(t, "invalid_value", badSubjectFieldMap["code"])

	_, err = hc.TriggerPresets().Compile(ctx, &hubclient.CompileTriggerPresetRequest{
		Preset: "github.command",
		Fields: map[string]any{"command": "BAD"},
	})
	require.Error(t, err)
	var apiErr *apiclient.APIError
	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)

	deps.setGitHubTriggersExperiment(false)
	_, err = hc.TriggerPresets().List(ctx, "github")
	require.Error(t, err)
	assert.True(t, apiclient.IsNotFoundError(err))
}

func TestTriggerPresets_UnknownFieldsCappedOverHTTP(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	deps.setGitHubTriggersExperiment(true)

	_, member := createUserForTriggerTest(t, s, "presets-s1-member", store.UserRoleMember)

	fields := map[string]any{"command": "review"}
	for i := 0; i < 25; i++ {
		fields[fmt.Sprintf("unknown_%02d", i)] = "sensitive_value_do_not_echo"
	}
	rawBody, err := json.Marshal(map[string]any{
		"preset": "github.command",
		"fields": fields,
	})
	require.NoError(t, err)

	rr := doTriggerRawReq(t, deps, svc, member, http.MethodPost, "/api/v1/trigger-presets/compile", rawBody)

	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "sensitive_value_do_not_echo")

	var errEnv apierr.ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errEnv))
	rawFields, ok := errEnv.Error.Details["fields"].([]any)
	require.True(t, ok, "expected error.details.fields array: %s", rr.Body.String())
	require.Len(t, rawFields, 11)
	last, ok := rawFields[10].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "fields", last["field"])
	assert.Equal(t, "too_many_unknown_fields", last["code"])
	assert.Equal(t, "15 additional unknown fields omitted", last["message"])
}

func TestTriggerPresets_MatchFormRoundTripAndPatchClear(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	ctx := context.Background()
	deps.setGitHubTriggersExperiment(true)

	admin, adminAuth := createUserForTriggerTest(t, s, "preset-form-admin", store.UserRoleAdmin)
	bindSystemRoleForTriggerTest(t, s, admin.ID, store.SystemRoleHubAdmin)

	projID := hubtestutil.TID("preset-form-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:        projID,
		Name:      "preset-form-proj",
		Slug:      "preset-form-proj",
		GitRemote: "https://github.com/octo-org/octo-repo.git",
		CreatedBy: admin.ID,
		Created:   time.Now().UTC(),
		Updated:   time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, s, projID, admin.ID, store.ProjectRoleOwner)

	targetAgentID := hubtestutil.TID("preset-form-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        targetAgentID,
		Slug:      "lead",
		Name:      "lead",
		ProjectID: projID,
		Phase:     "running",
		OwnerID:   admin.ID,
	}))

	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		return doTriggerReq(t, deps, svc, adminAuth, method, path, body)
	}
	triggersBase := "/api/v1/projects/" + projID + "/triggers"

	// 1. Compile github.command via /api/v1/trigger-presets/compile.
	cRec := doJSON(http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "github.command",
		"fields": map[string]any{
			"command": "review",
			"on":      "pull_request",
		},
	})
	require.Equal(t, http.StatusOK, cRec.Code, cRec.Body.String())

	var compiled hubclient.CompiledTriggerPreset
	require.NoError(t, json.Unmarshal(cRec.Body.Bytes(), &compiled))
	formBytes, err := json.Marshal(compiled.Form)
	require.NoError(t, err)

	compiledRules := make([]TriggerMatchRuleSpec, len(compiled.Match.Rules))
	for i, r := range compiled.Match.Rules {
		compiledRules[i] = TriggerMatchRuleSpec{Dialect: r.Dialect, Expr: r.Expr}
	}

	// 2. Create trigger with compiled types, rules, subject, and form.
	createRec := doJSON(http.MethodPost, triggersBase, CreateTriggerRequest{
		Name:   "preset-review",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
		Match: &TriggerMatchSpec{
			Types: compiled.Match.Types,
			Rules: compiledRules,
			Form:  json.RawMessage(formBytes),
		},
		Subject: &TriggerSubjectSpec{
			Mode: compiled.Subject.Mode,
			Expr: compiled.Subject.Expr,
		},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: targetAgentID,
			Message: "Handle /review",
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	require.NotEmpty(t, created.Match.Form)
	assert.JSONEq(t, string(formBytes), string(created.Match.Form))
	assert.Equal(t, compiledRules, created.Match.Rules)

	// 3. GET returns the stored Match.Form and Match.Rules.
	getRec := doJSON(http.MethodGet, triggersBase+"/"+created.ID, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var fetched TriggerResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &fetched))
	assert.JSONEq(t, string(formBytes), string(fetched.Match.Form))
	assert.Equal(t, compiledRules, fetched.Match.Rules)

	// 4. PATCH of name/description preserves Match.Form.
	newDesc := "updated description"
	patchDescRec := doJSON(http.MethodPatch, triggersBase+"/"+created.ID, UpdateTriggerRequest{
		Description: &newDesc,
	})
	require.Equal(t, http.StatusOK, patchDescRec.Code, patchDescRec.Body.String())
	var afterDesc TriggerResponse
	require.NoError(t, json.Unmarshal(patchDescRec.Body.Bytes(), &afterDesc))
	assert.JSONEq(t, string(formBytes), string(afterDesc.Match.Form))

	// 5. Hand-editing match.rules via PATCH clears Match.Form.
	editedRules := []TriggerMatchRuleSpec{{Dialect: "cel", Expr: "event.attributes.command == 'review'"}}
	patchRulesRec := doJSON(http.MethodPatch, triggersBase+"/"+created.ID, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{
			Rules: &editedRules,
		},
	})
	require.Equal(t, http.StatusOK, patchRulesRec.Code, patchRulesRec.Body.String())
	var afterRules TriggerResponse
	require.NoError(t, json.Unmarshal(patchRulesRec.Body.Bytes(), &afterRules))
	assert.Empty(t, afterRules.Match.Form, "PATCH of match.rules must clear match.form")

	getAfterRulesRec := doJSON(http.MethodGet, triggersBase+"/"+created.ID, nil)
	require.Equal(t, http.StatusOK, getAfterRulesRec.Code)
	var fetchedAfterRules TriggerResponse
	require.NoError(t, json.Unmarshal(getAfterRulesRec.Body.Bytes(), &fetchedAfterRules))
	assert.Empty(t, fetchedAfterRules.Match.Form)

	// 6. PATCH of match.rules WITH an explicit new match.form stores the new form,
	//    and scalar match.expr PATCH clears it again.
	newFormRaw := json.RawMessage(`{"preset":"github.command","version":1,"fields":{"command":"fix"}}`)
	patchReapplyRec := doJSON(http.MethodPatch, triggersBase+"/"+created.ID, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{
			Rules: &compiledRules,
			Form:  TriggerMatchFormPatch{Set: true, Raw: newFormRaw},
		},
	})
	require.Equal(t, http.StatusOK, patchReapplyRec.Code, patchReapplyRec.Body.String())
	var afterReapply TriggerResponse
	require.NoError(t, json.Unmarshal(patchReapplyRec.Body.Bytes(), &afterReapply))
	assert.JSONEq(t, string(newFormRaw), string(afterReapply.Match.Form))

	editedExpr := "event.attributes.command == 'fix'"
	patchExprRec := doJSON(http.MethodPatch, triggersBase+"/"+created.ID, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{
			Expr: &editedExpr,
		},
	})
	require.Equal(t, http.StatusOK, patchExprRec.Code, patchExprRec.Body.String())
	var afterExpr TriggerResponse
	require.NoError(t, json.Unmarshal(patchExprRec.Body.Bytes(), &afterExpr))
	assert.Empty(t, afterExpr.Match.Form, "PATCH of scalar match.expr must clear match.form")

	// 7. Re-apply form, then explicit PATCH {"match":{"form":null}} clears it (O1).
	patchSetFormRec := doJSON(http.MethodPatch, triggersBase+"/"+created.ID, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{
			Form: TriggerMatchFormPatch{Set: true, Raw: newFormRaw},
		},
	})
	require.Equal(t, http.StatusOK, patchSetFormRec.Code, patchSetFormRec.Body.String())
	var afterSetForm TriggerResponse
	require.NoError(t, json.Unmarshal(patchSetFormRec.Body.Bytes(), &afterSetForm))
	assert.JSONEq(t, string(newFormRaw), string(afterSetForm.Match.Form))

	nullFormRec := doTriggerRawReq(t, deps, svc, adminAuth, http.MethodPatch, triggersBase+"/"+created.ID, []byte(`{"match":{"form":null}}`))
	require.Equal(t, http.StatusOK, nullFormRec.Code, nullFormRec.Body.String())
	var afterNullForm TriggerResponse
	require.NoError(t, json.Unmarshal(nullFormRec.Body.Bytes(), &afterNullForm))
	assert.Empty(t, afterNullForm.Match.Form, "explicit PATCH match.form: null must clear match.form")

	getAfterNullRec := doJSON(http.MethodGet, triggersBase+"/"+created.ID, nil)
	require.Equal(t, http.StatusOK, getAfterNullRec.Code)
	var fetchedAfterNull TriggerResponse
	require.NoError(t, json.Unmarshal(getAfterNullRec.Body.Bytes(), &fetchedAfterNull))
	assert.Empty(t, fetchedAfterNull.Match.Form)

	// 8. Re-apply form, then PATCH changing only match.types clears match.form (O3).
	patchSetForm2Rec := doJSON(http.MethodPatch, triggersBase+"/"+created.ID, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{
			Form: TriggerMatchFormPatch{Set: true, Raw: newFormRaw},
		},
	})
	require.Equal(t, http.StatusOK, patchSetForm2Rec.Code, patchSetForm2Rec.Body.String())

	editedTypes := []string{"github.issue_comment.created"}
	patchTypesRec := doJSON(http.MethodPatch, triggersBase+"/"+created.ID, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{
			Types: &editedTypes,
		},
	})
	require.Equal(t, http.StatusOK, patchTypesRec.Code, patchTypesRec.Body.String())
	var afterTypes TriggerResponse
	require.NoError(t, json.Unmarshal(patchTypesRec.Body.Bytes(), &afterTypes))
	assert.Empty(t, afterTypes.Match.Form, "PATCH changing only match.types must clear match.form")

	// 9. 16 KiB maxTriggerMatchFormBytes boundary: exact limit accepted, limit+1 refused (O3).
	const formPrefix = `{"p":"`
	const formSuffix = `"}`
	exactForm := json.RawMessage(formPrefix + strings.Repeat("a", MaxTriggerMatchFormBytes-len(formPrefix)-len(formSuffix)) + formSuffix)
	require.Len(t, exactForm, MaxTriggerMatchFormBytes)
	atLimitRec := doJSON(http.MethodPost, triggersBase, CreateTriggerRequest{
		Name:   "preset-form-at-limit",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
		Match: &TriggerMatchSpec{
			Types: compiled.Match.Types,
			Rules: compiledRules,
			Form:  exactForm,
		},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: targetAgentID,
			Message: "hi",
		},
	})
	require.Equal(t, http.StatusCreated, atLimitRec.Code, atLimitRec.Body.String())
	var atLimitResp TriggerResponse
	require.NoError(t, json.Unmarshal(atLimitRec.Body.Bytes(), &atLimitResp))
	assert.JSONEq(t, string(exactForm), string(atLimitResp.Match.Form))

	overLimitForm := json.RawMessage(formPrefix + strings.Repeat("a", MaxTriggerMatchFormBytes-len(formPrefix)-len(formSuffix)+1) + formSuffix)
	require.Len(t, overLimitForm, MaxTriggerMatchFormBytes+1)
	overLimitRec := doJSON(http.MethodPost, triggersBase, CreateTriggerRequest{
		Name:   "preset-form-over-limit",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
		Match: &TriggerMatchSpec{
			Types: compiled.Match.Types,
			Rules: compiledRules,
			Form:  overLimitForm,
		},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: targetAgentID,
			Message: "hi",
		},
	})
	assert.Equal(t, http.StatusBadRequest, overLimitRec.Code, overLimitRec.Body.String())

	// 10. Invalid match.form (non-object array and non-UTF-8 bytes) returns 400 (O3).
	badRec := doJSON(http.MethodPost, triggersBase, CreateTriggerRequest{
		Name:   "preset-bad-form",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
		Match: &TriggerMatchSpec{
			Types: compiled.Match.Types,
			Rules: compiledRules,
			Form:  json.RawMessage(`["not","an","object"]`),
		},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: targetAgentID,
			Message: "hi",
		},
	})
	assert.Equal(t, http.StatusBadRequest, badRec.Code, badRec.Body.String())

	_, utf8Err := ValidateTriggerMatchForm(json.RawMessage("{\"k\":\"\xff\"}"))
	require.Error(t, utf8Err)
	assert.Contains(t, utf8Err.Error(), "UTF-8")

	nonUTF8Body := append([]byte(`{"name":"preset-non-utf8","source":{"kind":"github","id":""},"match":{"types":["github.issue_comment.created"],"form":{"k":"`), 0xff)
	nonUTF8Body = append(nonUTF8Body, []byte(`"}},"action":{"type":"message","agentId":"`+targetAgentID+`","message":"hi"}}`)...)
	nonUTF8Rec := doTriggerRawReq(t, deps, svc, adminAuth, http.MethodPost, triggersBase, nonUTF8Body)
	assert.Equal(t, http.StatusBadRequest, nonUTF8Rec.Code, nonUTF8Rec.Body.String())
}

func TestTriggerPresets_DetachFormOnlyPatchAndRevisionConflict(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	ctx := context.Background()
	deps.setGitHubTriggersExperiment(true)

	author, authorAuth := createUserForTriggerTest(t, s, "detach-author", store.UserRoleAdmin)
	bindSystemRoleForTriggerTest(t, s, author.ID, store.SystemRoleHubAdmin)
	detacher, detacherAuth := createUserForTriggerTest(t, s, "detach-caller", store.UserRoleAdmin)
	bindSystemRoleForTriggerTest(t, s, detacher.ID, store.SystemRoleHubAdmin)

	projID := hubtestutil.TID("detach-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:        projID,
		Name:      "detach-proj",
		Slug:      "detach-proj",
		GitRemote: "https://github.com/octo-org/octo-repo.git",
		CreatedBy: author.ID,
		Created:   time.Now().UTC(),
		Updated:   time.Now().UTC(),
	}))
	bindProjectRoleForTriggerTest(t, s, projID, author.ID, store.ProjectRoleOwner)
	bindProjectRoleForTriggerTest(t, s, projID, detacher.ID, store.ProjectRoleOwner)

	targetAgentID := hubtestutil.TID("detach-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        targetAgentID,
		Slug:      "lead",
		Name:      "lead",
		ProjectID: projID,
		Phase:     "running",
		OwnerID:   author.ID,
	}))

	doRaw := func(auth principal.Identity, method, path string, rawBody []byte) *httptest.ResponseRecorder {
		t.Helper()
		return doTriggerRawReq(t, deps, svc, auth, method, path, rawBody)
	}
	triggersBase := "/api/v1/projects/" + projID + "/triggers"

	// Compile github.command and create a form-managed trigger authored by authorAuth.
	compileBody, err := json.Marshal(map[string]any{
		"preset": "github.command",
		"fields": map[string]any{
			"command": "review",
			"on":      "pull_request",
		},
	})
	require.NoError(t, err)
	cRec := doRaw(authorAuth, http.MethodPost, "/api/v1/trigger-presets/compile", compileBody)
	require.Equal(t, http.StatusOK, cRec.Code, cRec.Body.String())

	var compiled hubclient.CompiledTriggerPreset
	require.NoError(t, json.Unmarshal(cRec.Body.Bytes(), &compiled))
	formBytes, err := json.Marshal(compiled.Form)
	require.NoError(t, err)

	compiledRules := make([]TriggerMatchRuleSpec, len(compiled.Match.Rules))
	for i, r := range compiled.Match.Rules {
		compiledRules[i] = TriggerMatchRuleSpec{Dialect: r.Dialect, Expr: r.Expr}
	}

	createBody, err := json.Marshal(CreateTriggerRequest{
		Name:   "detach-review",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
		Match: &TriggerMatchSpec{
			Types: compiled.Match.Types,
			Rules: compiledRules,
			Form:  json.RawMessage(formBytes),
		},
		Subject: &TriggerSubjectSpec{
			Mode: compiled.Subject.Mode,
			Expr: compiled.Subject.Expr,
		},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: targetAgentID,
			Message: "Handle /review",
		},
	})
	require.NoError(t, err)
	createRec := doRaw(authorAuth, http.MethodPost, triggersBase, createBody)
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())

	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	storedBefore, err := s.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	require.NotEmpty(t, storedBefore.MatchForm)
	require.NotEmpty(t, storedBefore.MatchRules)
	require.Equal(t, author.ID, storedBefore.InitiatorPrincipalID)

	// 1. expectedRevision mismatch on a form-only PATCH returns 409 and changes nothing.
	stalePatchBody := []byte(fmt.Sprintf(`{"match":{"form":null},"expectedRevision":%d}`, storedBefore.AuthorizationRevision+99))
	conflictRec := doRaw(detacherAuth, http.MethodPatch, triggersBase+"/"+created.ID, stalePatchBody)
	require.Equal(t, http.StatusConflict, conflictRec.Code, conflictRec.Body.String())

	storedAfterConflict, err := s.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, storedBefore.MatchForm, storedAfterConflict.MatchForm)
	assert.Equal(t, storedBefore.MatchRules, storedAfterConflict.MatchRules)
	assert.Equal(t, storedBefore.AuthorizationRevision, storedAfterConflict.AuthorizationRevision)
	assert.Equal(t, storedBefore.InitiatorAttribution, storedAfterConflict.InitiatorAttribution)

	// 2. Form-only PATCH with matching expectedRevision clears MatchForm while leaving
	//    MatchRules byte-identical and AuthorizationRevision / InitiatorAttribution unchanged
	//    (even when called by a different principal).
	detachPatchBody := []byte(fmt.Sprintf(`{"match":{"form":null},"expectedRevision":%d}`, storedBefore.AuthorizationRevision))
	detachRec := doRaw(detacherAuth, http.MethodPatch, triggersBase+"/"+created.ID, detachPatchBody)
	require.Equal(t, http.StatusOK, detachRec.Code, detachRec.Body.String())

	var detached TriggerResponse
	require.NoError(t, json.Unmarshal(detachRec.Body.Bytes(), &detached))
	assert.Empty(t, detached.Match.Form)
	assert.Equal(t, compiledRules, detached.Match.Rules)
	assert.Equal(t, storedBefore.AuthorizationRevision, detached.AuthorizationRevision)

	storedAfterDetach, err := s.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Empty(t, storedAfterDetach.MatchForm)
	assert.Equal(t, storedBefore.MatchRules, storedAfterDetach.MatchRules)
	assert.Equal(t, storedBefore.AuthorizationRevision, storedAfterDetach.AuthorizationRevision)
	assert.Equal(t, storedBefore.InitiatorAttribution, storedAfterDetach.InitiatorAttribution)
	assert.Equal(t, author.ID, storedAfterDetach.InitiatorPrincipalID)
}

func TestTriggerPresets_CompileScopedTokenProjectReadDenial(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	ctx := context.Background()
	deps.setGitHubTriggersExperiment(true)

	member, memberAuth := createUserForTriggerTest(t, s, "preset-scoped-member", store.UserRoleMember)
	_, nonMemberAuth := createUserForTriggerTest(t, s, "preset-scoped-nonmember", store.UserRoleMember)

	projA := hubtestutil.TID("preset-proj-a")
	projB := hubtestutil.TID("preset-proj-b")
	projAUpper := strings.ToUpper(projA)
	projBUpper := strings.ToUpper(projB)
	require.NotEqual(t, projA, projAUpper, "test requires a UUID with alphabetic hex digits so upper-case differs from canonical")
	for _, p := range []struct {
		id   string
		name string
	}{
		{projA, "preset-proj-a"},
		{projB, "preset-proj-b"},
	} {
		require.NoError(t, s.CreateProject(ctx, &store.Project{
			ID:        p.id,
			Name:      p.name,
			Slug:      p.name,
			CreatedBy: member.ID,
			Created:   time.Now().UTC(),
			Updated:   time.Now().UTC(),
		}))
		bindProjectRoleForTriggerTest(t, s, p.id, member.ID, store.ProjectRoleMember)
	}

	agentID := hubtestutil.TID("preset-scoped-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "worker",
		Name:      "worker",
		ProjectID: projA,
		Phase:     "running",
		OwnerID:   member.ID,
	}))

	makeCompileBody := func(projectID string) []byte {
		t.Helper()
		b, err := json.Marshal(map[string]any{
			"preset":     "github.command",
			"fields":     map[string]any{"command": "review"},
			"project_id": projectID,
		})
		require.NoError(t, err)
		return b
	}
	compileBody := makeCompileBody(projA)

	// Reference 404 body for a nonexistent project to verify anti-enumeration parity.
	missingBody := makeCompileBody(hubtestutil.TID("preset-proj-missing"))
	missingRec := doTriggerRawReq(t, deps, svc, memberAuth, http.MethodPost, "/api/v1/trigger-presets/compile", missingBody)
	require.Equal(t, http.StatusNotFound, missingRec.Code)
	wantNotFoundBody := missingRec.Body.String()

	cases := []struct {
		name        string
		projectID   string
		identity    principal.Identity
		wantStatus  int
		wantCode    string
		wantMessage string
	}{
		{
			name: "project_bound_without_project_read",
			identity: triggerTestUAT(t, memberAuth, principal.TokenBoundary{
				Kind:      principal.BoundaryKindProject,
				ProjectID: projA,
			}, "trigger:create"),
			wantStatus:  http.StatusForbidden,
			wantCode:    apierr.ErrCodeForbidden,
			wantMessage: "Missing required scope: project:read",
		},
		{
			name:      "project_bound_without_project_read_uppercase_uuid",
			projectID: projAUpper,
			identity: triggerTestUAT(t, memberAuth, principal.TokenBoundary{
				Kind:      principal.BoundaryKindProject,
				ProjectID: projA,
			}, "trigger:create"),
			wantStatus:  http.StatusForbidden,
			wantCode:    apierr.ErrCodeForbidden,
			wantMessage: "Missing required scope: project:read",
		},
		{
			name: "hub_boundary_without_project_read",
			identity: triggerTestUAT(t, memberAuth, principal.TokenBoundary{
				Kind: principal.BoundaryKindHub,
			}, "trigger:create"),
			wantStatus:  http.StatusNotFound,
			wantCode:    apierr.ErrCodeNotFound,
			wantMessage: "Project not found",
		},
		{
			name: "other_project_bound_without_project_read",
			identity: triggerTestUAT(t, memberAuth, principal.TokenBoundary{
				Kind:      principal.BoundaryKindProject,
				ProjectID: projB,
			}, "trigger:create"),
			wantStatus:  http.StatusNotFound,
			wantCode:    apierr.ErrCodeNotFound,
			wantMessage: "Project not found",
		},
		{
			name:        "non_member_session",
			identity:    nonMemberAuth,
			wantStatus:  http.StatusNotFound,
			wantCode:    apierr.ErrCodeNotFound,
			wantMessage: "Project not found",
		},
		{
			name: "project_bound_with_project_read_non_member",
			identity: triggerTestUAT(t, nonMemberAuth, principal.TokenBoundary{
				Kind:      principal.BoundaryKindProject,
				ProjectID: projA,
			}, "project:read", "trigger:create"),
			wantStatus:  http.StatusNotFound,
			wantCode:    apierr.ErrCodeNotFound,
			wantMessage: "Project not found",
		},
		{
			name: "project_bound_with_project_read",
			identity: triggerTestUAT(t, memberAuth, principal.TokenBoundary{
				Kind:      principal.BoundaryKindProject,
				ProjectID: projA,
			}, "project:read", "trigger:create"),
			wantStatus: http.StatusOK,
		},
		{
			// An agent targeting its own project with a non-canonical (upper-case)
			// UUID spelling must pass the pre-GetProject cross-project guard and
			// compile when it holds project:read (before canonicalisation, raw
			// string inequality rejected it with 403 Insufficient permissions).
			name:      "agent_same_project_uppercase_uuid",
			projectID: projAUpper,
			identity: &fakeAgentIdentity{
				id:        agentID,
				projectID: projA,
				scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead},
			},
			wantStatus: http.StatusOK,
		},
		{
			name:      "agent_other_project_uppercase_uuid",
			projectID: projBUpper,
			identity: &fakeAgentIdentity{
				id:        agentID,
				projectID: projA,
				scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead},
			},
			wantStatus:  http.StatusForbidden,
			wantCode:    apierr.ErrCodeForbidden,
			wantMessage: "Insufficient permissions",
		},
		{
			name:      "agent_unparsable_project_id",
			projectID: "not-a-uuid",
			identity: &fakeAgentIdentity{
				id:        agentID,
				projectID: projA,
				scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead},
			},
			wantStatus:  http.StatusForbidden,
			wantCode:    apierr.ErrCodeForbidden,
			wantMessage: "Insufficient permissions",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := compileBody
			if tc.projectID != "" {
				body = makeCompileBody(tc.projectID)
			}
			rr := doTriggerRawReq(t, deps, svc, tc.identity, http.MethodPost, "/api/v1/trigger-presets/compile", body)
			require.Equal(t, tc.wantStatus, rr.Code, rr.Body.String())

			if tc.wantStatus == http.StatusOK {
				var compiled hubclient.CompiledTriggerPreset
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &compiled))
				assert.Equal(t, "github.command", compiled.Form.Preset)
				return
			}

			var env struct {
				Error apiclient.APIError `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &env), rr.Body.String())
			assert.Equal(t, tc.wantCode, env.Error.Code)
			assert.Equal(t, tc.wantMessage, env.Error.Message)

			if tc.wantStatus == http.StatusNotFound {
				assert.Equal(t, wantNotFoundBody, rr.Body.String(), "404 body must stay byte-identical to nonexistent project")
			}
		})
	}
}
