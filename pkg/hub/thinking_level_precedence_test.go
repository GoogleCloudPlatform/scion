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
	"net/http"
	"strconv"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover Gap 1 end to end on the hub side: a thinking level set by
// the scion.io/default-thinking-level project annotation, or by the create
// request, must leave the hub as SCION_THINKING_LEVEL in the dispatch
// request's ResolvedEnv.
//
// Scope, stated plainly: these assert the **hub-side terminal hop only** — the
// value the hub hands to the runtime broker. The broker-side hop from opts.Env
// into the container is pkg/agent/run.go's existing guarded read of
// SCION_THINKING_LEVEL and cannot be exercised without a container runtime, so
// no test here is entitled to claim the value "reaches the harness".

// TestCreateAgent_ProjectThinkingLevelAnnotation_ReachesDispatch is the Gap 1A
// regression test: before injectThinkingLevelEnv existed, a project's
// scion.io/default-thinking-level annotation landed in
// AppliedConfig.ThinkingLevel and stopped there — there is no
// RemoteAgentConfig wire field for it and no argv path, so the hub dropped it
// at the dispatch boundary.
//
// The name says ReachesDispatch, not ReachesHarness, and it means it: this
// asserts only that the hub puts SCION_THINKING_LEVEL into the dispatch
// request's ResolvedEnv. Delivery from there into the container is
// pkg/agent/run.go's existing behaviour (it reads SCION_THINKING_LEVEL from
// opts.Env under an "if not already set" guard) and is not covered here — it
// would need a container runtime. Do not rename this test to imply otherwise.
func TestCreateAgent_ProjectThinkingLevelAnnotation_ReachesDispatch(t *testing.T) {
	srv, s, project, mockClient := setupThinkingLevelDispatch(t)

	setProjectAnnotations(t, s, project, map[string]string{
		projectSettingDefaultThinkingLevel: "7",
	})

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:      "thinking-annotation-agent",
		ProjectID: project.ID,
		Task:      "do something",
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	require.True(t, mockClient.createCalled, "agent should have been dispatched to the broker")
	require.NotNil(t, mockClient.lastCreateReq)
	require.NotNil(t, mockClient.lastCreateReq.ResolvedEnv, "ResolvedEnv should be non-nil")
	assert.Equal(t, "7", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"],
		"the project's default-thinking-level annotation must reach the dispatch request's env")
}

// TestCreateAgent_RequestThinkingLevelBeatsAnnotation pins the precedence:
// an explicit thinking level on the create request outranks the project
// annotation.
//
// This guards the `ac.ThinkingLevel == nil` condition in applyProjectDefaults
// (project_settings_handlers.go) against being turned into an unconditional
// write. It is not redundant with the annotation-only test above: that one
// passes whether or not the guard exists, and only this one fails if the
// project tier starts clobbering the request tier. Do not delete it as a
// duplicate.
func TestCreateAgent_RequestThinkingLevelBeatsAnnotation(t *testing.T) {
	srv, s, project, mockClient := setupThinkingLevelDispatch(t)

	setProjectAnnotations(t, s, project, map[string]string{
		projectSettingDefaultThinkingLevel: "9",
	})

	requested := 7
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:      "thinking-request-agent",
		ProjectID: project.ID,
		Task:      "do something",
		Config:    &api.ScionConfig{ThinkingLevel: &requested},
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	require.True(t, mockClient.createCalled, "agent should have been dispatched to the broker")
	require.NotNil(t, mockClient.lastCreateReq)
	require.NotNil(t, mockClient.lastCreateReq.ResolvedEnv, "ResolvedEnv should be non-nil")
	assert.Equal(t, "7", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"],
		"the request's thinking level must outrank the project annotation (9)")
}

// TestCreateAgent_ThinkingLevelNamedShorthands verifies that POST /api/v1/agents
// and POST /api/v1/projects/{id}/agents accept case-insensitive thinking_level
// shorthands (low, medium, high, max), store the corresponding integer, and
// forward it in ResolvedEnv (ptone/scion#3461).
func TestCreateAgent_ThinkingLevelNamedShorthands(t *testing.T) {
	srv, s, project, mockClient := setupThinkingLevelDispatch(t)
	ctx := context.Background()

	cases := []struct {
		name  string
		path  string
		input string
		want  int
	}{
		{name: "tl-low", path: "/api/v1/agents", input: "low", want: 25},
		{name: "tl-medium", path: "/api/v1/agents", input: "medium", want: 50},
		{name: "tl-high", path: "/api/v1/agents", input: "high", want: 75},
		{name: "tl-max", path: "/api/v1/agents", input: "max", want: 100},
		{name: "tl-upper-low", path: "/api/v1/agents", input: "LOW", want: 25},
		{name: "tl-mixed-medium", path: "/api/v1/agents", input: "Medium", want: 50},
		{name: "tl-mixed-high", path: "/api/v1/agents", input: "HiGh", want: 75},
		{name: "tl-upper-max", path: "/api/v1/agents", input: "MAX", want: 100},
		{name: "tl-trimmed-high", path: "/api/v1/agents", input: " high ", want: 75},
		{name: "tl-project-route", path: "/api/v1/projects/" + project.ID + "/agents", input: "High", want: 75},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockClient.createCalled = false
			mockClient.lastCreateReq = nil

			body := fmt.Sprintf(
				`{"name":%q,"projectId":%q,"task":"do something","config":{"thinking_level":%q}}`,
				tc.name, project.ID, tc.input,
			)
			rec := doRequestRaw(t, srv, http.MethodPost, tc.path, []byte(body), "application/json")
			require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

			var resp CreateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.NotNil(t, resp.Agent)

			stored, err := s.GetAgent(ctx, resp.Agent.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.AppliedConfig)
			require.NotNil(t, stored.AppliedConfig.ThinkingLevel)
			assert.Equal(t, tc.want, *stored.AppliedConfig.ThinkingLevel)

			require.True(t, mockClient.createCalled)
			require.NotNil(t, mockClient.lastCreateReq)
			assert.Equal(t, strconv.Itoa(tc.want), mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])
		})
	}
}

// TestCreateAgent_ThinkingLevelInvalidNameReturns400 verifies that unknown
// string thinking_level values are rejected with HTTP 400 listing all accepted
// shorthand names on both create endpoints (ptone/scion#3461).
func TestCreateAgent_ThinkingLevelInvalidNameReturns400(t *testing.T) {
	srv, _, project, _ := setupThinkingLevelDispatch(t)

	routes := []struct {
		label string
		path  string
	}{
		{label: "agents", path: "/api/v1/agents"},
		{label: "project-agents", path: "/api/v1/projects/" + project.ID + "/agents"},
	}

	for _, rt := range routes {
		for _, bad := range []string{"ultra", "xhigh", "minimal", "", "50"} {
			t.Run(rt.label+"_"+bad, func(t *testing.T) {
				body := fmt.Sprintf(
					`{"name":"bad-tl-agent","projectId":%q,"task":"do something","config":{"thinking_level":%q}}`,
					project.ID, bad,
				)
				rec := doRequestRaw(t, srv, http.MethodPost, rt.path, []byte(body), "application/json")
				require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
				for _, accepted := range []string{"low", "medium", "high", "max"} {
					assert.Contains(t, rec.Body.String(), accepted,
						"400 error body should list accepted name %q", accepted)
				}
			})
		}
	}
}

// TestCreateAgent_ThinkingLevelIntegerValidationUnchanged verifies that
// numeric thinking_level values keep existing 0-100 validation and null
// leaves the field unset (ptone/scion#3461).
func TestCreateAgent_ThinkingLevelIntegerValidationUnchanged(t *testing.T) {
	srv, s, project, _ := setupThinkingLevelDispatch(t)
	ctx := context.Background()

	for _, valid := range []int{0, 50, 100} {
		t.Run(fmt.Sprintf("valid_%d", valid), func(t *testing.T) {
			name := fmt.Sprintf("tl-int-%d", valid)
			body := fmt.Sprintf(
				`{"name":%q,"projectId":%q,"task":"do something","config":{"thinking_level":%d}}`,
				name, project.ID, valid,
			)
			rec := doRequestRaw(t, srv, http.MethodPost, "/api/v1/agents", []byte(body), "application/json")
			require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

			var resp CreateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.NotNil(t, resp.Agent)

			stored, err := s.GetAgent(ctx, resp.Agent.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.AppliedConfig)
			require.NotNil(t, stored.AppliedConfig.ThinkingLevel)
			assert.Equal(t, valid, *stored.AppliedConfig.ThinkingLevel)
		})
	}

	for _, invalid := range []int{-1, 101} {
		t.Run(fmt.Sprintf("invalid_%d", invalid), func(t *testing.T) {
			body := fmt.Sprintf(
				`{"name":"tl-int-bad","projectId":%q,"task":"do something","config":{"thinking_level":%d}}`,
				project.ID, invalid,
			)
			rec := doRequestRaw(t, srv, http.MethodPost, "/api/v1/agents", []byte(body), "application/json")
			require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), "thinking_level must be between 0 and 100")
		})
	}

	t.Run("null_unset", func(t *testing.T) {
		body := fmt.Sprintf(
			`{"name":"tl-null","projectId":%q,"task":"do something","config":{"thinking_level":null}}`,
			project.ID,
		)
		rec := doRequestRaw(t, srv, http.MethodPost, "/api/v1/agents", []byte(body), "application/json")
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)

		stored, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		require.NotNil(t, stored.AppliedConfig)
		assert.Nil(t, stored.AppliedConfig.ThinkingLevel)
	})
}

// TestCreateAgent_AliasThinkingLevelPrecedenceP2 pins P2 precedence on the
// create path (ptone/scion#10674):
//
//	explicit request thinking level > alias thinking level > project/template/hub default
//
// Covers antigravity (declares alias levels in model-alias-thinking-levels.yaml),
// concrete model IDs (no alias level), and claude (no alias levels; unchanged).
func TestCreateAgent_AliasThinkingLevelPrecedenceP2(t *testing.T) {
	ctx := context.Background()

	t.Run("alias_beats_hub_default_thinking_level", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		hubDefault := 50
		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultThinkingLevel: &hubDefault})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-xl-hub-default",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "xl"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		stored, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		require.NotNil(t, stored.AppliedConfig)
		assert.Equal(t, "gemini-4-neon", stored.AppliedConfig.Model)
		require.NotNil(t, stored.AppliedConfig.ThinkingLevel)
		assert.Equal(t, 50, *stored.AppliedConfig.ThinkingLevel, "ladder default stays on ThinkingLevel")
		require.NotNil(t, stored.AppliedConfig.ModelThinkingLevel)
		assert.Equal(t, 75, *stored.AppliedConfig.ModelThinkingLevel)

		require.True(t, mockClient.createCalled)
		assert.Equal(t, "gemini-4-neon", mockClient.lastCreateReq.ResolvedEnv["SCION_MODEL"])
		assert.Equal(t, "75", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])

		// Also verify the second dispatch site (DispatchAgentStart) injects 75.
		require.NoError(t, srv.dispatcher.DispatchAgentStart(ctx, stored, "", false))
		require.True(t, mockClient.startCalled)
		assert.Equal(t, "75", mockClient.lastResolvedEnv["SCION_THINKING_LEVEL"])
	})

	t.Run("alias_beats_project_default_thinking_level", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		setProjectAnnotations(t, s, project, map[string]string{
			projectSettingDefaultThinkingLevel: "50",
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-xl-project-default",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "xl"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		require.True(t, mockClient.createCalled)
		assert.Equal(t, "gemini-4-neon", mockClient.lastCreateReq.ResolvedEnv["SCION_MODEL"])
		assert.Equal(t, "75", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])
	})

	t.Run("alias_beats_template_default_thinking_level", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		tplLevel := 50
		tpl := &store.Template{
			ID:                   api.NewUUID(),
			Slug:                 "agy-tl-tpl",
			Name:                 "agy-tl-tpl",
			Scope:                store.TemplateScopeGlobal,
			Status:               store.TemplateStatusActive,
			Harness:              "antigravity",
			DefaultHarnessConfig: "antigravity",
			ContentHash:          "h1",
			Files: []store.TemplateFile{
				{Path: "scion-agent.yaml", Size: 10, Hash: "h1"},
			},
			AgentConfig: &api.ScionConfig{
				ThinkingLevel: &tplLevel,
			},
		}
		require.NoError(t, s.CreateTemplate(ctx, tpl))

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "agy-xl-tpl-default",
			ProjectID: project.ID,
			Template:  tpl.Slug,
			Task:      "do something",
			Config:    &api.ScionConfig{Model: "xl"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		require.True(t, mockClient.createCalled)
		assert.Equal(t, "gemini-4-neon", mockClient.lastCreateReq.ResolvedEnv["SCION_MODEL"])
		assert.Equal(t, "75", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])
	})

	t.Run("explicit_request_thinking_level_beats_alias", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		setProjectAnnotations(t, s, project, map[string]string{
			projectSettingDefaultThinkingLevel: "50",
		})
		explicit := 25

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-xl-explicit-low",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "xl", ThinkingLevel: &explicit},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		require.True(t, mockClient.createCalled)
		assert.Equal(t, "gemini-4-neon", mockClient.lastCreateReq.ResolvedEnv["SCION_MODEL"])
		assert.Equal(t, "25", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])
	})

	t.Run("concrete_model_has_no_alias_level_and_uses_default", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		setProjectAnnotations(t, s, project, map[string]string{
			projectSettingDefaultThinkingLevel: "50",
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-concrete-model",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "gemini-4-neon-high"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		stored, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		assert.Nil(t, stored.AppliedConfig.ModelThinkingLevel)
		require.True(t, mockClient.createCalled)
		assert.Equal(t, "gemini-4-neon-high", mockClient.lastCreateReq.ResolvedEnv["SCION_MODEL"])
		assert.Equal(t, "50", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])
	})

	t.Run("claude_without_alias_levels_is_unchanged", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		setProjectAnnotations(t, s, project, map[string]string{
			projectSettingDefaultThinkingLevel: "50",
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "claude-xl-unchanged",
			ProjectID:     project.ID,
			HarnessConfig: "claude",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "xl"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		stored, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		assert.Nil(t, stored.AppliedConfig.ModelThinkingLevel)
		require.True(t, mockClient.createCalled)
		assert.Equal(t, "50", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])
	})
}

// TestPatchAgent_ModelAliasThinkingLevel verifies PATCH semantics per §3.4:
// (1) PATCH model alias -> concrete clears ModelThinkingLevel (falls back to default ladder).
// (2) PATCH model concrete -> alias sets ModelThinkingLevel (beats default ladder).
// (3) PATCH thinking_level: null clears explicitness so effectiveThinkingLevel returns to alias level.
func TestPatchAgent_ModelAliasThinkingLevel(t *testing.T) {
	ctx := context.Background()

	t.Run("patch_alias_to_concrete_drops_alias_level", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		setProjectAnnotations(t, s, project, map[string]string{
			projectSettingDefaultThinkingLevel: "50",
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-patch-concrete",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "xl"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

		ag, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		require.NotNil(t, ag.AppliedConfig.ModelThinkingLevel)
		assert.Equal(t, 75, *ag.AppliedConfig.ModelThinkingLevel)
		ag.Phase = string(state.PhaseStopped)
		require.NoError(t, s.UpdateAgent(ctx, ag))
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))

		patchRec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID, map[string]interface{}{
			"config": map[string]interface{}{
				"model": "gemini-4-neon",
			},
		})
		require.Equal(t, http.StatusOK, patchRec.Code, "body: %s", patchRec.Body.String())

		updated, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, "gemini-4-neon", updated.AppliedConfig.Model)
		assert.Empty(t, updated.AppliedConfig.ModelSize)
		assert.Nil(t, updated.AppliedConfig.ModelThinkingLevel, "concrete model PATCH must clear ModelThinkingLevel")

		require.NoError(t, srv.dispatcher.DispatchAgentStart(ctx, updated, "", false))
		assert.Equal(t, "50", mockClient.lastResolvedEnv["SCION_THINKING_LEVEL"], "dispatch falls back to project default 50")
	})

	t.Run("patch_concrete_to_alias_sets_alias_level", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		setProjectAnnotations(t, s, project, map[string]string{
			projectSettingDefaultThinkingLevel: "50",
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-patch-alias",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "gemini-4-neon"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

		ag, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		assert.Nil(t, ag.AppliedConfig.ModelThinkingLevel)
		ag.Phase = string(state.PhaseStopped)
		require.NoError(t, s.UpdateAgent(ctx, ag))
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))

		patchRec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID, map[string]interface{}{
			"config": map[string]interface{}{
				"model": "small",
			},
		})
		require.Equal(t, http.StatusOK, patchRec.Code, "body: %s", patchRec.Body.String())

		updated, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, "gemini-4-hydrogen", updated.AppliedConfig.Model)
		assert.Equal(t, "small", updated.AppliedConfig.ModelSize)
		require.NotNil(t, updated.AppliedConfig.ModelThinkingLevel)
		assert.Equal(t, 25, *updated.AppliedConfig.ModelThinkingLevel)

		require.NoError(t, srv.dispatcher.DispatchAgentStart(ctx, updated, "", false))
		assert.Equal(t, "25", mockClient.lastResolvedEnv["SCION_THINKING_LEVEL"])
	})

	t.Run("patch_thinking_level_null_returns_to_alias_level", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		explicit := 25

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-patch-null-tl",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "xl", ThinkingLevel: &explicit},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "25", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])

		ag, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		ag.Phase = string(state.PhaseStopped)
		require.NoError(t, s.UpdateAgent(ctx, ag))
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))

		patchRec := doRequestRaw(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID,
			[]byte(`{"config":{"thinking_level":null}}`), "application/json")
		require.Equal(t, http.StatusOK, patchRec.Code, "body: %s", patchRec.Body.String())

		updated, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Nil(t, updated.AppliedConfig.ThinkingLevel)
		assert.Nil(t, updated.AppliedConfig.CreateInputs.ThinkingLevel)
		require.NotNil(t, updated.AppliedConfig.ModelThinkingLevel)
		assert.Equal(t, 75, *updated.AppliedConfig.ModelThinkingLevel)

		require.NoError(t, srv.dispatcher.DispatchAgentStart(ctx, updated, "", false))
		assert.Equal(t, "75", mockClient.lastResolvedEnv["SCION_THINKING_LEVEL"], "clearing explicit thinking_level must return to alias level 75")
	})
}

// TestPendingFold_ModelAliasThinkingLevel verifies that folding a held model
// edit writes ModelThinkingLevel by the same rule as live PATCH.
func TestPendingFold_ModelAliasThinkingLevel(t *testing.T) {
	srv, s, project, _ := setupThinkingLevelDispatch(t)
	ctx := context.Background()
	defLevel := 50

	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "agy-pending-fold",
		Name:      "agy-pending-fold",
		ProjectID: project.ID,
		Phase:     string(state.PhaseStopped),
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "antigravity",
			HarnessConfig: "antigravity",
			Model:         "gemini-4-neon",
			ThinkingLevel: &defLevel,
			CreateInputs:  &store.AgentCreateInputs{},
		},
		PendingConfig: &store.AgentPendingConfig{
			Config: map[string]json.RawMessage{
				"model": json.RawMessage(`"small"`),
			},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	plan := pendingFoldPlan{
		keep: func(agentEditField) bool { return true },
	}
	folded, unappliable := srv.foldPendingConfig(ctx, agent, plan)
	assert.Empty(t, unappliable)
	assert.Contains(t, folded, "config.model")
	assert.Equal(t, "gemini-4-hydrogen", agent.AppliedConfig.Model)
	assert.Equal(t, "small", agent.AppliedConfig.ModelSize)
	require.NotNil(t, agent.AppliedConfig.ModelThinkingLevel)
	assert.Equal(t, 25, *agent.AppliedConfig.ModelThinkingLevel)
	eff := effectiveThinkingLevel(agent.AppliedConfig)
	require.NotNil(t, eff)
	assert.Equal(t, 25, *eff)
}

// TestCreateAgent_EmptyModelHarnessDefaultThinkingLevelD2 verifies decision D2:
// when no rung sets a model, the harness config's default `model:` alias
// contributes its thinking level while AppliedConfig.Model stays empty.
func TestCreateAgent_EmptyModelHarnessDefaultThinkingLevelD2(t *testing.T) {
	ctx := context.Background()

	t.Run("antigravity_empty_model_no_defaults_gets_medium_level_50", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-d2-empty",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		stored, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		assert.Empty(t, stored.AppliedConfig.Model, "AppliedConfig.Model must stay empty under D2")
		require.NotNil(t, stored.AppliedConfig.ModelThinkingLevel)
		assert.Equal(t, 50, *stored.AppliedConfig.ModelThinkingLevel, "antigravity default model: medium -> 50")
		assert.Equal(t, "50", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])
	})

	t.Run("antigravity_empty_model_alias_default_beats_hub_default", func(t *testing.T) {
		srv, _, project, mockClient := setupThinkingLevelDispatch(t)
		hubDefault := 25
		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultThinkingLevel: &hubDefault})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-d2-beats-hub",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		assert.Equal(t, "50", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])
	})

	t.Run("antigravity_empty_model_explicit_request_beats_alias_default", func(t *testing.T) {
		srv, _, project, mockClient := setupThinkingLevelDispatch(t)
		explicit := 25

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-d2-explicit-wins",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
			Config:        &api.ScionConfig{ThinkingLevel: &explicit},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		assert.Equal(t, "25", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])
	})

	t.Run("claude_empty_model_unchanged", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "claude-d2-empty",
			ProjectID:     project.ID,
			HarnessConfig: "claude",
			Task:          "do something",
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		stored, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		assert.Nil(t, stored.AppliedConfig.ModelThinkingLevel)
		testutil.AssertEnvMapNotContainsKey(t, mockClient.lastCreateReq.ResolvedEnv, "SCION_THINKING_LEVEL")
	})
}

// TestReincarnateAgent_RecomputesModelThinkingLevel verifies that reincarnating
// an agent recomputes ModelThinkingLevel via deriveAgentConfig / populateAgentConfig.
func TestReincarnateAgent_RecomputesModelThinkingLevel(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	cases := []struct {
		name           string
		inline         *api.ScionConfig
		projectDefault string
		wantLevel      *int
	}{
		{
			name:      "create-time alias replayed",
			inline:    &api.ScionConfig{Harness: "antigravity", Model: "xl"},
			wantLevel: intPtr(75),
		},
		{
			name:           "alias from project default",
			inline:         &api.ScionConfig{Harness: "antigravity"},
			projectDefault: "small",
			wantLevel:      intPtr(25),
		},
		{
			name:           "concrete ID clears alias level",
			inline:         &api.ScionConfig{Harness: "antigravity"},
			projectDefault: "gemini-4-neon",
			wantLevel:      nil,
		},
		{
			name:      "empty model falls back to D2 harness default",
			inline:    &api.ScionConfig{Harness: "antigravity"},
			wantLevel: intPtr(50),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disp := newReincarnateTestDispatcher()
			srv, s, project, broker := setupReincarnateTestServer(t, disp)
			ctx := context.Background()
			if tc.projectDefault != "" {
				project.Annotations = map[string]string{projectSettingDefaultModel: tc.projectDefault}
				require.NoError(t, s.UpdateProject(ctx, project))
			}
			stale := 99
			agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
				a.AppliedConfig.HarnessConfig = "antigravity"
				a.AppliedConfig.CreateInputs.HarnessConfig = "antigravity"
				a.AppliedConfig.ModelThinkingLevel = &stale
				live, explicit := *tc.inline, *tc.inline
				a.AppliedConfig.InlineConfig = &live
				a.AppliedConfig.CreateInputs.InlineConfig = &explicit
			})

			fresh, _, err := srv.buildFreshAppliedConfig(ctx, agent, project, "")
			require.NoError(t, err)
			if tc.wantLevel == nil {
				assert.Nil(t, fresh.ModelThinkingLevel)
			} else {
				require.NotNil(t, fresh.ModelThinkingLevel)
				assert.Equal(t, *tc.wantLevel, *fresh.ModelThinkingLevel)
			}
		})
	}
}

// TestPatchAgent_ExplicitThinkingLevelEqualToLadderBeatsAlias is the R1
// regression test: an explicit PATCH thinking_level whose value happens to
// equal the current default-ladder value (AppliedConfig.ThinkingLevel) must
// still be recorded as explicit when an alias thinking level is active, on
// both the live (stopped) and held (running) PATCH paths, while remaining a
// no-op for non-alias agents and preserving PATCH null -> alias fallback.
func TestPatchAgent_ExplicitThinkingLevelEqualToLadderBeatsAlias(t *testing.T) {
	ctx := context.Background()

	t.Run("live_patch_equal_to_ladder_beats_alias_and_null_restores_alias", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		setProjectAnnotations(t, s, project, map[string]string{
			projectSettingDefaultThinkingLevel: "50",
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-r1-live",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "xl"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "75", mockClient.lastCreateReq.ResolvedEnv["SCION_THINKING_LEVEL"])

		ag, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		ag.Phase = string(state.PhaseStopped)
		require.NoError(t, s.UpdateAgent(ctx, ag))
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))

		// Explicit PATCH thinking_level=50 equals the project default (50) while
		// the agent currently runs at alias level 75.
		pRec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID, map[string]interface{}{
			"config": map[string]interface{}{"thinking_level": 50},
		})
		require.Equal(t, http.StatusOK, pRec.Code, "body: %s", pRec.Body.String())
		var pResp struct {
			Disposition AgentUpdateDisposition `json:"disposition"`
		}
		require.NoError(t, json.Unmarshal(pRec.Body.Bytes(), &pResp))
		assert.Contains(t, pResp.Disposition.Applied, "config.thinking_level")

		updated, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		require.NotNil(t, updated.AppliedConfig.CreateInputs)
		require.NotNil(t, updated.AppliedConfig.CreateInputs.ThinkingLevel)
		assert.Equal(t, 50, *updated.AppliedConfig.CreateInputs.ThinkingLevel)

		require.NoError(t, srv.dispatcher.DispatchAgentStart(ctx, updated, "", false))
		assert.Equal(t, "50", mockClient.lastResolvedEnv["SCION_THINKING_LEVEL"], "explicit PATCH 50 must beat alias 75")

		// PATCH null must still return to alias level 75.
		nullRec := doRequestRaw(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID,
			[]byte(`{"config":{"thinking_level":null}}`), "application/json")
		require.Equal(t, http.StatusOK, nullRec.Code, "body: %s", nullRec.Body.String())
		afterNull, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Nil(t, afterNull.AppliedConfig.CreateInputs.ThinkingLevel)
		require.NoError(t, srv.dispatcher.DispatchAgentStart(ctx, afterNull, "", false))
		assert.Equal(t, "75", mockClient.lastResolvedEnv["SCION_THINKING_LEVEL"])
	})

	t.Run("live_patch_equal_to_ladder_on_non_alias_agent_remains_noop", func(t *testing.T) {
		srv, s, project, _ := setupThinkingLevelDispatch(t)
		setProjectAnnotations(t, s, project, map[string]string{
			projectSettingDefaultThinkingLevel: "50",
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "claude-r1-noop",
			ProjectID:     project.ID,
			HarnessConfig: "claude",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "xl"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

		ag, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		ag.Phase = string(state.PhaseStopped)
		require.NoError(t, s.UpdateAgent(ctx, ag))
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))

		pRec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID, map[string]interface{}{
			"config": map[string]interface{}{"thinking_level": 50},
		})
		require.Equal(t, http.StatusOK, pRec.Code, "body: %s", pRec.Body.String())

		updated, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		require.NotNil(t, updated.AppliedConfig.ThinkingLevel)
		assert.Equal(t, 50, *updated.AppliedConfig.ThinkingLevel)
		assert.Nil(t, updated.AppliedConfig.CreateInputs.ThinkingLevel, "redundant PATCH on non-alias agent must not freeze project default into CreateInputs")
	})

	t.Run("held_patch_equal_to_ladder_beats_alias_after_stop_start", func(t *testing.T) {
		srv, s, project, mockClient := setupThinkingLevelDispatch(t)
		setHeldEditsExperiment(t, srv, true)
		setProjectAnnotations(t, s, project, map[string]string{
			projectSettingDefaultThinkingLevel: "50",
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "agy-r1-held",
			ProjectID:     project.ID,
			HarnessConfig: "antigravity",
			Task:          "do something",
			Config:        &api.ScionConfig{Model: "xl"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

		ag, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		ag.Phase = string(state.PhaseRunning)
		require.NoError(t, s.UpdateAgent(ctx, ag))
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)}))

		pRec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID, map[string]interface{}{
			"config":       map[string]interface{}{"thinking_level": 50},
			"stateVersion": ag.StateVersion,
		})
		require.Equal(t, http.StatusOK, pRec.Code, "body: %s", pRec.Body.String())
		var pResp struct {
			Disposition AgentUpdateDisposition `json:"disposition"`
		}
		require.NoError(t, json.Unmarshal(pRec.Body.Bytes(), &pResp))
		assert.Equal(t, []string{"config.thinking_level"}, pResp.Disposition.Held)

		pendingLifecycleWarnings(t, srv, ag.ID, "stop")
		pendingLifecycleWarnings(t, srv, ag.ID, "start")

		after, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		require.NotNil(t, after.AppliedConfig.CreateInputs)
		require.NotNil(t, after.AppliedConfig.CreateInputs.ThinkingLevel)
		assert.Equal(t, 50, *after.AppliedConfig.CreateInputs.ThinkingLevel)
		assert.Equal(t, "50", mockClient.lastResolvedEnv["SCION_THINKING_LEVEL"])
	})
}

// TestHeldPatch_ModelAliasSameBaseModel is the R2 regression test: with
// hub.agent_edit_held enabled, a running-agent PATCH between antigravity size
// aliases that share a base model ID (xl -> large on gemini-4-neon, small ->
// medium on gemini-4-hydrogen) must be held as config.model and applied on
// stop/start with the new ModelSize, ModelThinkingLevel, and dispatched
// SCION_THINKING_LEVEL.
func TestHeldPatch_ModelAliasSameBaseModel(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name          string
		initialAlias  string
		patchAlias    string
		wantBaseModel string
		wantSize      string
		wantLevel     int
	}{
		{
			name:          "xl_to_large_on_gemini_4_neon",
			initialAlias:  "xl",
			patchAlias:    "large",
			wantBaseModel: "gemini-4-neon",
			wantSize:      "large",
			wantLevel:     50,
		},
		{
			name:          "small_to_medium_on_gemini_4_hydrogen",
			initialAlias:  "small",
			patchAlias:    "medium",
			wantBaseModel: "gemini-4-hydrogen",
			wantSize:      "medium",
			wantLevel:     50,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, project, mockClient := setupThinkingLevelDispatch(t)
			setHeldEditsExperiment(t, srv, true)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
				Name:          "agy-r2-" + tc.patchAlias,
				ProjectID:     project.ID,
				HarnessConfig: "antigravity",
				Task:          "do something",
				Config:        &api.ScionConfig{Model: tc.initialAlias},
			})
			require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
			var resp CreateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

			ag, err := s.GetAgent(ctx, resp.Agent.ID)
			require.NoError(t, err)
			ag.Phase = string(state.PhaseRunning)
			require.NoError(t, s.UpdateAgent(ctx, ag))
			require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)}))

			pRec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID, map[string]interface{}{
				"config":       map[string]interface{}{"model": tc.patchAlias},
				"stateVersion": ag.StateVersion,
			})
			require.Equal(t, http.StatusOK, pRec.Code, "body: %s", pRec.Body.String())
			var pResp struct {
				Disposition AgentUpdateDisposition `json:"disposition"`
			}
			require.NoError(t, json.Unmarshal(pRec.Body.Bytes(), &pResp))
			assert.Equal(t, []string{"config.model"}, pResp.Disposition.Held)
			assert.Empty(t, pResp.Disposition.HeldForReincarnate)

			pendingLifecycleWarnings(t, srv, ag.ID, "stop")
			pendingLifecycleWarnings(t, srv, ag.ID, "start")

			after, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantBaseModel, after.AppliedConfig.Model)
			assert.Equal(t, tc.wantSize, after.AppliedConfig.ModelSize)
			require.NotNil(t, after.AppliedConfig.ModelThinkingLevel)
			assert.Equal(t, tc.wantLevel, *after.AppliedConfig.ModelThinkingLevel)
			assert.Equal(t, strconv.Itoa(tc.wantLevel), mockClient.lastResolvedEnv["SCION_THINKING_LEVEL"])
		})
	}
}

// TestPatchAgent_AliasThinkingLevelMatrix exercises the full PATCH matrix
// across both live (stopped) and held (running with hub.agent_edit_held on)
// paths: model-only, level-only, and combined model+level PATCH; alias->alias,
// concrete->alias, and alias->concrete transitions; level equal to ladder (50),
// different from ladder (25), null, and omitted. Includes the R1b regression
// case: concrete-model agent with ladder 50 receiving a single PATCH
// {model: "xl", thinking_level: 50} must dispatch 50, not 75.
func TestPatchAgent_AliasThinkingLevelMatrix(t *testing.T) {
	ctx := context.Background()
	intPtr := func(v int) *int { return &v }

	type matrixCase struct {
		name            string
		initialModel    string
		initialExplicit *int // optional explicit thinking_level at create
		patchBody       string
		wantModel       string
		wantSize        string
		wantMTL         *int
		wantExplicitTL  *int // expected CreateInputs.ThinkingLevel after apply/fold
		wantDispatched  string
	}

	cases := []matrixCase{
		// R1b exact case: concrete -> alias + explicit level equal to ladder (50)
		{
			name:           "R1b_concrete_to_alias_with_level_equal_to_ladder",
			initialModel:   "gemini-4-neon",
			patchBody:      `{"config":{"model":"xl","thinking_level":50}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "extra-large",
			wantMTL:        intPtr(75),
			wantExplicitTL: intPtr(50),
			wantDispatched: "50",
		},
		// concrete -> alias + explicit level different from ladder (25)
		{
			name:           "concrete_to_alias_with_level_not_equal_to_ladder",
			initialModel:   "gemini-4-neon",
			patchBody:      `{"config":{"model":"xl","thinking_level":25}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "extra-large",
			wantMTL:        intPtr(75),
			wantExplicitTL: intPtr(25),
			wantDispatched: "25",
		},
		// concrete -> alias (model-only) -> alias level 75 beats ladder 50
		{
			name:           "concrete_to_alias_model_only",
			initialModel:   "gemini-4-neon",
			patchBody:      `{"config":{"model":"xl"}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "extra-large",
			wantMTL:        intPtr(75),
			wantExplicitTL: nil,
			wantDispatched: "75",
		},
		// concrete -> alias + null level -> alias level 75
		{
			name:            "concrete_to_alias_with_null_level_clears_explicit",
			initialModel:    "gemini-4-neon",
			initialExplicit: intPtr(25),
			patchBody:       `{"config":{"model":"xl","thinking_level":null}}`,
			wantModel:       "gemini-4-neon",
			wantSize:        "extra-large",
			wantMTL:         intPtr(75),
			wantExplicitTL:  nil,
			wantDispatched:  "75",
		},
		// alias -> alias (model-only, same base model) -> new alias level 50
		{
			name:           "alias_to_alias_same_base_model_only",
			initialModel:   "xl",
			patchBody:      `{"config":{"model":"large"}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "large",
			wantMTL:        intPtr(50),
			wantExplicitTL: nil,
			wantDispatched: "50",
		},
		// alias -> alias + explicit level equal to ladder (50) -> explicit 50
		{
			name:           "alias_to_alias_with_level_equal_to_ladder",
			initialModel:   "small",
			patchBody:      `{"config":{"model":"xl","thinking_level":50}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "extra-large",
			wantMTL:        intPtr(75),
			wantExplicitTL: intPtr(50),
			wantDispatched: "50",
		},
		// alias -> alias + explicit level different from ladder (25) -> explicit 25
		{
			name:           "alias_to_alias_with_level_not_equal_to_ladder",
			initialModel:   "xl",
			patchBody:      `{"config":{"model":"large","thinking_level":25}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "large",
			wantMTL:        intPtr(50),
			wantExplicitTL: intPtr(25),
			wantDispatched: "25",
		},
		// alias -> concrete (model-only) -> clears alias level, falls back to ladder 50
		{
			name:           "alias_to_concrete_model_only",
			initialModel:   "xl",
			patchBody:      `{"config":{"model":"gemini-4-neon"}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "",
			wantMTL:        nil,
			wantExplicitTL: nil,
			wantDispatched: "50",
		},
		// alias -> concrete + level equal to ladder (50) -> no alias level, ladder 50 stays non-explicit
		{
			name:           "alias_to_concrete_with_level_equal_to_ladder",
			initialModel:   "xl",
			patchBody:      `{"config":{"model":"gemini-4-neon","thinking_level":50}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "",
			wantMTL:        nil,
			wantExplicitTL: nil,
			wantDispatched: "50",
		},
		// alias -> concrete + level different from ladder (25) -> explicit 25
		{
			name:           "alias_to_concrete_with_level_not_equal_to_ladder",
			initialModel:   "xl",
			patchBody:      `{"config":{"model":"gemini-4-neon","thinking_level":25}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "",
			wantMTL:        nil,
			wantExplicitTL: intPtr(25),
			wantDispatched: "25",
		},
		// alias -> concrete + null level -> no alias level, no thinking level
		{
			name:            "alias_to_concrete_with_null_level",
			initialModel:    "xl",
			initialExplicit: intPtr(25),
			patchBody:       `{"config":{"model":"gemini-4-neon","thinking_level":null}}`,
			wantModel:       "gemini-4-neon",
			wantSize:        "",
			wantMTL:         nil,
			wantExplicitTL:  nil,
			wantDispatched:  "",
		},
		// level-only equal to ladder (50) on alias agent -> explicit 50 beats alias 75
		{
			name:           "level_only_equal_to_ladder_on_alias",
			initialModel:   "xl",
			patchBody:      `{"config":{"thinking_level":50}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "extra-large",
			wantMTL:        intPtr(75),
			wantExplicitTL: intPtr(50),
			wantDispatched: "50",
		},
		// level-only not equal to ladder (25) on alias agent -> explicit 25
		{
			name:           "level_only_not_equal_to_ladder_on_alias",
			initialModel:   "xl",
			patchBody:      `{"config":{"thinking_level":25}}`,
			wantModel:      "gemini-4-neon",
			wantSize:       "extra-large",
			wantMTL:        intPtr(75),
			wantExplicitTL: intPtr(25),
			wantDispatched: "25",
		},
		// level-only null on explicit alias agent -> returns to alias level 75
		{
			name:            "level_only_null_returns_to_alias",
			initialModel:    "xl",
			initialExplicit: intPtr(25),
			patchBody:       `{"config":{"thinking_level":null}}`,
			wantModel:       "gemini-4-neon",
			wantSize:        "extra-large",
			wantMTL:         intPtr(75),
			wantExplicitTL:  nil,
			wantDispatched:  "75",
		},
	}

	for _, mode := range []string{"live", "held"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					srv, s, project, mockClient := setupThinkingLevelDispatch(t)
					if mode == "held" {
						setHeldEditsExperiment(t, srv, true)
					}
					setProjectAnnotations(t, s, project, map[string]string{
						projectSettingDefaultThinkingLevel: "50",
					})

					createCfg := &api.ScionConfig{Model: tc.initialModel}
					if tc.initialExplicit != nil {
						v := *tc.initialExplicit
						createCfg.ThinkingLevel = &v
					}
					rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
						Name:          "agy-m-" + mode,
						ProjectID:     project.ID,
						HarnessConfig: "antigravity",
						Task:          "do something",
						Config:        createCfg,
					})
					require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
					var resp CreateAgentResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

					ag, err := s.GetAgent(ctx, resp.Agent.ID)
					require.NoError(t, err)
					if mode == "live" {
						ag.Phase = string(state.PhaseStopped)
					} else {
						ag.Phase = string(state.PhaseRunning)
						// Advertise ClearedFields so held thinking_level: null clears
						// fold at start instead of waiting for reincarnation.
						setBrokerCapabilities(t, s, ag.RuntimeBrokerID, &store.BrokerCapabilities{ClearedFields: true})
					}
					require.NoError(t, s.UpdateAgent(ctx, ag))
					require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: ag.Phase}))

					// Inject stateVersion into held PATCH body when needed.
					var bodyMap map[string]interface{}
					require.NoError(t, json.Unmarshal([]byte(tc.patchBody), &bodyMap))
					if mode == "held" {
						bodyMap["stateVersion"] = ag.StateVersion
					}
					bodyBytes, err := json.Marshal(bodyMap)
					require.NoError(t, err)

					pRec := doRequestRaw(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID, bodyBytes, "application/json")
					require.Equal(t, http.StatusOK, pRec.Code, "body: %s", pRec.Body.String())

					if mode == "held" {
						pendingLifecycleWarnings(t, srv, ag.ID, "stop")
						pendingLifecycleWarnings(t, srv, ag.ID, "start")
					} else {
						updated, err := s.GetAgent(ctx, ag.ID)
						require.NoError(t, err)
						require.NoError(t, srv.dispatcher.DispatchAgentStart(ctx, updated, "", false))
					}

					after, err := s.GetAgent(ctx, ag.ID)
					require.NoError(t, err)
					assert.Equal(t, tc.wantModel, after.AppliedConfig.Model)
					assert.Equal(t, tc.wantSize, after.AppliedConfig.ModelSize)
					if tc.wantMTL == nil {
						assert.Nil(t, after.AppliedConfig.ModelThinkingLevel)
					} else {
						require.NotNil(t, after.AppliedConfig.ModelThinkingLevel)
						assert.Equal(t, *tc.wantMTL, *after.AppliedConfig.ModelThinkingLevel)
					}
					if tc.wantExplicitTL == nil {
						assert.Nil(t, after.AppliedConfig.CreateInputs.ThinkingLevel)
					} else {
						require.NotNil(t, after.AppliedConfig.CreateInputs.ThinkingLevel)
						assert.Equal(t, *tc.wantExplicitTL, *after.AppliedConfig.CreateInputs.ThinkingLevel)
					}
					if tc.wantDispatched == "" {
						testutil.AssertEnvMapNotContainsKey(t, mockClient.lastResolvedEnv, "SCION_THINKING_LEVEL")
					} else {
						assert.Equal(t, tc.wantDispatched, mockClient.lastResolvedEnv["SCION_THINKING_LEVEL"])
					}
				})
			}
		})
	}
}

func TestCreateAgent_SparsePathsValidation(t *testing.T) {
	srv, s, project, _ := setupThinkingLevelDispatch(t)
	ctx := context.Background()

	for _, bad := range []string{`["../escape"]`, `["-flag"]`, `["services/api /"]`, `[".git"]`} {
		t.Run("reject_"+bad, func(t *testing.T) {
			body := fmt.Sprintf(
				`{"name":"sp-bad","projectId":%q,"task":"do something","config":{"sparse_paths":%s}}`,
				project.ID, bad,
			)
			rec := doRequestRaw(t, srv, http.MethodPost, "/api/v1/agents", []byte(body), "application/json")
			require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), "sparse_paths")

			// Verify nothing was persisted to the store.
			_, err := s.GetAgentBySlug(ctx, project.ID, "sp-bad")
			assert.Error(t, err)
		})
	}

	t.Run("accept_valid", func(t *testing.T) {
		body := fmt.Sprintf(
			`{"name":"sp-good","projectId":%q,"task":"do something","config":{"sparse_paths":["services/api","pkg/core"]}}`,
			project.ID,
		)
		rec := doRequestRaw(t, srv, http.MethodPost, "/api/v1/agents", []byte(body), "application/json")
		require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	})
}
