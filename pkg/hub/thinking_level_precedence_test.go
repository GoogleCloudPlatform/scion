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

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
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
