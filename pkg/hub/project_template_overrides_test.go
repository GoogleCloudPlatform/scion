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
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func enableProjectTemplateOverrides(t *testing.T, srv *Server) {
	t.Helper()
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateOverrides: true,
	})
}

func TestProjectSettings_TemplateOverrides_ExperimentDisabledFailClosed(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	// Pre-populate stored annotation directly to simulate toggling the experiment off.
	project.Annotations = map[string]string{
		projectSettingTemplateOverrides: `{"developer":{"harnessConfig":"antigravity","model":"large","thinkingLevel":70}}`,
		projectSettingDefaultModel:      "medium",
	}
	require.NoError(t, s.UpdateProject(t.Context(), project))

	// GET /settings must blank templateOverrides when experiment is off.
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got hubclient.ProjectSettings
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Nil(t, got.TemplateOverrides)
	assert.Equal(t, "medium", got.DefaultModel)

	// GET /settings/resolved must also hide templateOverrides when experiment is off.
	recRes := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings/resolved", nil)
	require.Equal(t, http.StatusOK, recRes.Code, recRes.Body.String())
	var resolved ResolvedProjectSettings
	require.NoError(t, json.Unmarshal(recRes.Body.Bytes(), &resolved))
	assert.Nil(t, resolved.Project.TemplateOverrides)
	entry, ok := resolved.Settings[projectSettingTemplateOverrides]
	require.True(t, ok)
	assert.False(t, entry.ProjectSet)
	assert.Nil(t, entry.ProjectValue)
	assert.Equal(t, ResolvedHubDefaultAbsent, entry.HubDefault)

	// PUT mutating templateOverrides (adding/modifying) must return 412 experiment_disabled.
	code, body := putProjectSettingsRaw(t, srv, project.ID, map[string]any{
		"templateOverrides": map[string]any{
			"developer": map[string]any{"model": "extra-large"},
		},
	})
	assert.Equal(t, http.StatusPreconditionFailed, code, "body: %v", body)
	errObj, _ := body["error"].(map[string]any)
	require.NotNil(t, errObj)
	assert.Equal(t, ErrCodeExperimentDisabled, errObj["code"])

	// PUT clearing non-empty stored templateOverrides with {} while disabled must also return 412.
	code, body = putProjectSettingsRaw(t, srv, project.ID, map[string]any{
		"templateOverrides": map[string]any{},
	})
	assert.Equal(t, http.StatusPreconditionFailed, code, "body: %v", body)

	// PUT omitting templateOverrides (unrelated setting change) must succeed and preserve stored annotation.
	code, body = putProjectSettingsRaw(t, srv, project.ID, map[string]any{
		"defaultModel": "small",
	})
	require.Equal(t, http.StatusOK, code, "body: %v", body)

	stored, err := s.GetProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, "small", stored.Annotations[projectSettingDefaultModel])
	assert.Contains(t, stored.Annotations[projectSettingTemplateOverrides], "antigravity")

	// deriveAgentConfig must skip per-template overrides when experiment is off.
	agent := &store.Agent{
		ID:            "ag-exp-off",
		Name:          "ag-exp-off",
		ProjectID:     stored.ID,
		Template:      "developer",
		AppliedConfig: &store.AgentAppliedConfig{},
	}
	require.NoError(t, srv.deriveAgentConfig(t.Context(), agent, stored, nil))
	assert.Equal(t, "small", agent.AppliedConfig.Model, "project-wide default applies, not template override")
	assert.Empty(t, agent.AppliedConfig.HarnessConfig)
	assert.Nil(t, agent.AppliedConfig.ThinkingLevel)
}

func TestProjectSettings_TemplateOverrides_PutGetValidatePruneAndCAS(t *testing.T) {
	srv, s := testServer(t)
	enableProjectTemplateOverrides(t, srv)
	project := createTestProjectForSettings(t, s)

	// Valid PUT with mixed-case slug, whitespace, and an empty entry to be pruned.
	code, body := putProjectSettingsRaw(t, srv, project.ID, map[string]any{
		"templateOverrides": map[string]any{
			" Developer ": map[string]any{
				"harnessConfig": " antigravity ",
				"model":         " large ",
				"thinkingLevel": 60,
			},
			"coordinator": map[string]any{
				"model": "medium",
			},
			"pruned-empty": map[string]any{
				"harnessConfig": "",
				"model":         "",
			},
		},
	})
	require.Equal(t, http.StatusOK, code, "body: %v", body)

	// GET /settings returns normalized overrides and revision.
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var getResp struct {
		hubclient.ProjectSettings
		Revision int64 `json:"revision"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &getResp))
	require.Len(t, getResp.TemplateOverrides, 2)
	assert.Equal(t, "antigravity", getResp.TemplateOverrides["developer"].HarnessConfig)
	assert.Equal(t, "large", getResp.TemplateOverrides["developer"].Model)
	require.NotNil(t, getResp.TemplateOverrides["developer"].ThinkingLevel)
	assert.Equal(t, 60, *getResp.TemplateOverrides["developer"].ThinkingLevel)
	assert.Equal(t, "medium", getResp.TemplateOverrides["coordinator"].Model)
	assert.NotContains(t, getResp.TemplateOverrides, "pruned-empty")

	// Partial PUT omitting templateOverrides preserves stored overrides.
	code, body = putProjectSettingsRaw(t, srv, project.ID, map[string]any{
		"defaultModel":      "small",
		"expected_revision": getResp.Revision,
	})
	require.Equal(t, http.StatusOK, code, "body: %v", body)
	var afterPartial struct {
		hubclient.ProjectSettings
		Revision int64 `json:"revision"`
	}
	b, _ := json.Marshal(body)
	require.NoError(t, json.Unmarshal(b, &afterPartial))
	require.Len(t, afterPartial.TemplateOverrides, 2)
	assert.Equal(t, getResp.Revision+1, afterPartial.Revision)

	// Stale expected_revision returns 409 Conflict.
	code, _ = putProjectSettingsRaw(t, srv, project.ID, map[string]any{
		"templateOverrides": map[string]any{},
		"expected_revision": getResp.Revision, // stale
	})
	assert.Equal(t, http.StatusConflict, code)

	// Explicit {} clears all overrides and deletes the annotation key.
	code, body = putProjectSettingsRaw(t, srv, project.ID, map[string]any{
		"templateOverrides": map[string]any{},
		"expected_revision": afterPartial.Revision,
	})
	require.Equal(t, http.StatusOK, code, "body: %v", body)
	stored, err := s.GetProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.NotContains(t, stored.Annotations, projectSettingTemplateOverrides)
}

func TestProjectSettings_TemplateOverrides_ValidationErrors(t *testing.T) {
	srv, s := testServer(t)
	enableProjectTemplateOverrides(t, srv)
	project := createTestProjectForSettings(t, s)

	tooMany := make(map[string]any, 101)
	for i := 0; i < 101; i++ {
		tooMany[fmt.Sprintf("tmpl-%03d", i)] = map[string]any{"model": "large"}
	}

	cases := []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "reserved shell harnessConfig",
			payload: map[string]any{
				"developer": map[string]any{"harnessConfig": "shell"},
			},
		},
		{
			name: "reserved SHELL harnessConfig case-insensitive",
			payload: map[string]any{
				"developer": map[string]any{"harnessConfig": "SHELL"},
			},
		},
		{
			name: "unknown disallowed field env",
			payload: map[string]any{
				"developer": map[string]any{"env": map[string]any{"FOO": "bar"}},
			},
		},
		{
			name: "unknown typo field harness_config",
			payload: map[string]any{
				"developer": map[string]any{"harness_config": "antigravity"},
			},
		},
		{
			name: "invalid slug",
			payload: map[string]any{
				"../escape": map[string]any{"model": "large"},
			},
		},
		{
			name: "case folding slug collision",
			payload: map[string]any{
				"Developer": map[string]any{"model": "large"},
				"developer": map[string]any{"model": "medium"},
			},
		},
		{
			name: "model leading dash",
			payload: map[string]any{
				"developer": map[string]any{"model": "--dangerously-skip-permissions"},
			},
		},
		{
			name: "model with whitespace",
			payload: map[string]any{
				"developer": map[string]any{"model": "claude sonnet"},
			},
		},
		{
			name: "thinkingLevel out of range 0",
			payload: map[string]any{
				"developer": map[string]any{"thinkingLevel": 0},
			},
		},
		{
			name: "thinkingLevel out of range 101",
			payload: map[string]any{
				"developer": map[string]any{"thinkingLevel": 101},
			},
		},
		{
			name:    "exceeds 100 entries",
			payload: tooMany,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := putProjectSettingsRaw(t, srv, project.ID, map[string]any{
				"templateOverrides": tc.payload,
			})
			assert.Equal(t, http.StatusUnprocessableEntity, code, "body: %v", body)
			errObj, _ := body["error"].(map[string]any)
			require.NotNil(t, errObj)
			assert.Equal(t, ErrCodeValidationError, errObj["code"])
		})
	}
}

func TestProjectSettings_TemplateOverrides_AgentIdentityForbidden(t *testing.T) {
	srv, s := testServer(t)
	enableProjectTemplateOverrides(t, srv)
	project := createTestProjectForSettings(t, s)

	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "ag-put-refused",
		Name:      "ag-put-refused",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(t.Context(), agent))
	token, err := srv.GenerateAgentToken(agent.ID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	rec := doRequestWithAgentToken(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", map[string]any{
		"templateOverrides": map[string]any{
			"developer": map[string]any{"model": "extra-large"},
		},
	}, token)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

func TestDeriveAgentConfig_TemplateOverridesPrecedenceMatrix(t *testing.T) {
	ctx := t.Context()
	srv, s := testServer(t)
	enableProjectTemplateOverrides(t, srv)
	project := createTestProjectForSettings(t, s)

	// Configure hub operational defaults (lowest Hub tier).
	hubThink := 10
	srv.config.AgentDefaults = opsettings.AgentDefaultsSettings{
		DefaultHarnessConfig: "hub-hc",
		DefaultModel:         "hub-model",
		DefaultThinkingLevel: &hubThink,
	}

	// Seed harness configs so resolveDerivedConfig can resolve them cleanly.
	hcIDs := make(map[string]string)
	for _, slug := range []string{"req-hc", "ov-hc", "proj-hc", "tmpl-hc", "hub-hc"} {
		id := api.NewUUID()
		hcIDs[slug] = id
		require.NoError(t, s.CreateHarnessConfig(ctx, &store.HarnessConfig{
			ID:      id,
			Slug:    slug,
			Name:    slug,
			Harness: "claude",
			Scope:   store.HarnessConfigScopeProject,
			ScopeID: project.ID,
			Status:  store.HarnessConfigStatusActive,
		}))
	}

	tmplThink := 20
	resolvedTmpl := &store.Template{
		ID:                   "tmpl-uuid-dev",
		Slug:                 "developer",
		Name:                 "developer",
		Scope:                store.TemplateScopeProject,
		ScopeID:              project.ID,
		DefaultHarnessConfig: "tmpl-hc",
		AgentConfig: &api.ScionConfig{
			Model:         "tmpl-model",
			ThinkingLevel: &tmplThink,
		},
		Status: store.TemplateStatusActive,
	}

	project.Annotations = map[string]string{
		projectSettingDefaultHarnessConfig: "proj-hc",
		projectSettingDefaultModel:         "proj-model",
		projectSettingDefaultThinkingLevel: "30",
		projectSettingTemplateOverrides:    `{"developer":{"harnessConfig":"ov-hc","model":"ov-model","thinkingLevel":40},"partial":{"model":"partial-model"},"shell-bad":{"harnessConfig":"SHELL","model":"safe-model"}}`,
	}
	require.NoError(t, s.UpdateProject(ctx, project))

	t.Run("explicit request beats template override", func(t *testing.T) {
		reqThink := 90
		ag := &store.Agent{
			ID:        "ag-1",
			Name:      "ag-1",
			ProjectID: project.ID,
			Template:  "tmpl-uuid-dev", // UUID lookup matches resolvedTmpl.Slug ("developer")
			AppliedConfig: &store.AgentAppliedConfig{
				HarnessConfig: "req-hc",
				Model:         "req-model",
				ThinkingLevel: &reqThink,
			},
		}
		require.NoError(t, srv.deriveAgentConfig(ctx, ag, project, resolvedTmpl))
		assert.Equal(t, "req-hc", ag.AppliedConfig.HarnessConfig)
		assert.Equal(t, "req-model", ag.AppliedConfig.Model)
		require.NotNil(t, ag.AppliedConfig.ThinkingLevel)
		assert.Equal(t, 90, *ag.AppliedConfig.ThinkingLevel)
	})

	t.Run("template override beats project-wide, template, and hub defaults (matched by resolvedTemplate.Slug)", func(t *testing.T) {
		ag := &store.Agent{
			ID:            "ag-2",
			Name:          "ag-2",
			ProjectID:     project.ID,
			Template:      "tmpl-uuid-dev",
			AppliedConfig: &store.AgentAppliedConfig{},
		}
		require.NoError(t, srv.deriveAgentConfig(ctx, ag, project, resolvedTmpl))
		assert.Equal(t, "ov-hc", ag.AppliedConfig.HarnessConfig)
		assert.Equal(t, hcIDs["ov-hc"], ag.AppliedConfig.HarnessConfigID)
		assert.Equal(t, "ov-model", ag.AppliedConfig.Model)
		require.NotNil(t, ag.AppliedConfig.ThinkingLevel)
		assert.Equal(t, 40, *ag.AppliedConfig.ThinkingLevel)
	})

	t.Run("partial template override inherits other fields from project-wide default", func(t *testing.T) {
		ag := &store.Agent{
			ID:            "ag-3",
			Name:          "ag-3",
			ProjectID:     project.ID,
			Template:      "partial", // broker-local fallback (resolvedTemplate == nil)
			AppliedConfig: &store.AgentAppliedConfig{},
		}
		require.NoError(t, srv.deriveAgentConfig(ctx, ag, project, nil))
		assert.Equal(t, "proj-hc", ag.AppliedConfig.HarnessConfig)
		assert.Equal(t, "partial-model", ag.AppliedConfig.Model)
		require.NotNil(t, ag.AppliedConfig.ThinkingLevel)
		assert.Equal(t, 30, *ag.AppliedConfig.ThinkingLevel)
	})

	t.Run("unmatched template falls through to project-wide default", func(t *testing.T) {
		ag := &store.Agent{
			ID:            "ag-4",
			Name:          "ag-4",
			ProjectID:     project.ID,
			Template:      "other-template",
			AppliedConfig: &store.AgentAppliedConfig{},
		}
		require.NoError(t, srv.deriveAgentConfig(ctx, ag, project, nil))
		assert.Equal(t, "proj-hc", ag.AppliedConfig.HarnessConfig)
		assert.Equal(t, "proj-model", ag.AppliedConfig.Model)
		require.NotNil(t, ag.AppliedConfig.ThinkingLevel)
		assert.Equal(t, 30, *ag.AppliedConfig.ThinkingLevel)
	})

	t.Run("defense in depth ignores stored reserved shell harnessConfig", func(t *testing.T) {
		ag := &store.Agent{
			ID:            "ag-5",
			Name:          "ag-5",
			ProjectID:     project.ID,
			Template:      "shell-bad",
			AppliedConfig: &store.AgentAppliedConfig{},
		}
		require.NoError(t, srv.deriveAgentConfig(ctx, ag, project, nil))
		assert.Equal(t, "proj-hc", ag.AppliedConfig.HarnessConfig, "SHELL override must be ignored and fall through")
		assert.Equal(t, "safe-model", ag.AppliedConfig.Model, "non-shell fields in same override still apply")
	})

	t.Run("corrupt stored JSON degrades gracefully without failing create", func(t *testing.T) {
		badProj := &store.Project{
			ID: project.ID,
			Annotations: map[string]string{
				projectSettingDefaultModel:      "proj-model",
				projectSettingTemplateOverrides: "{corrupt-json",
			},
		}
		ag := &store.Agent{
			ID:            "ag-6",
			Name:          "ag-6",
			ProjectID:     project.ID,
			Template:      "developer",
			AppliedConfig: &store.AgentAppliedConfig{},
		}
		require.NoError(t, srv.deriveAgentConfig(ctx, ag, badProj, resolvedTmpl))
		assert.Equal(t, "proj-model", ag.AppliedConfig.Model)
	})

	t.Run("unknown harnessConfig from project template override logs WARN with from_project_template_override", func(t *testing.T) {
		var buf bytes.Buffer
		origLog := srv.agentLifecycleLog
		srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		t.Cleanup(func() { srv.agentLifecycleLog = origLog })

		warnProj := &store.Project{
			ID: project.ID,
			Annotations: map[string]string{
				projectSettingTemplateOverrides: `{"developer":{"harnessConfig":"missing-hc"}}`,
			},
		}
		ag := &store.Agent{
			ID:            "ag-7",
			Name:          "ag-7",
			ProjectID:     project.ID,
			Template:      "developer",
			AppliedConfig: &store.AgentAppliedConfig{},
		}
		require.NoError(t, srv.deriveAgentConfig(ctx, ag, warnProj, resolvedTmpl))
		assert.Equal(t, "missing-hc", ag.AppliedConfig.HarnessConfig)
		logOut := buf.String()
		assert.Contains(t, logOut, "level=WARN")
		assert.Contains(t, logOut, "from_project_template_override=true")
	})

	t.Run("template beats hub when project-wide and override are absent", func(t *testing.T) {
		noProjDefaults := &store.Project{
			ID:          project.ID,
			Annotations: map[string]string{},
		}
		ag := &store.Agent{
			ID:            "ag-8",
			Name:          "ag-8",
			ProjectID:     project.ID,
			Template:      "tmpl-uuid-dev",
			AppliedConfig: &store.AgentAppliedConfig{},
		}
		require.NoError(t, srv.deriveAgentConfig(ctx, ag, noProjDefaults, resolvedTmpl))
		assert.Equal(t, "tmpl-hc", ag.AppliedConfig.HarnessConfig)
		assert.Equal(t, "tmpl-model", ag.AppliedConfig.Model)
		require.NotNil(t, ag.AppliedConfig.ThinkingLevel)
		assert.Equal(t, 20, *ag.AppliedConfig.ThinkingLevel)
	})

	t.Run("hub default applies when request, override, project-wide, and template are absent", func(t *testing.T) {
		noProjDefaults := &store.Project{
			ID:          project.ID,
			Annotations: map[string]string{},
		}
		ag := &store.Agent{
			ID:            "ag-9",
			Name:          "ag-9",
			ProjectID:     project.ID,
			Template:      "unmatched-local",
			AppliedConfig: &store.AgentAppliedConfig{},
		}
		require.NoError(t, srv.deriveAgentConfig(ctx, ag, noProjDefaults, nil))
		assert.Equal(t, "hub-hc", ag.AppliedConfig.HarnessConfig)
		assert.Equal(t, "hub-model", ag.AppliedConfig.Model)
		require.NotNil(t, ag.AppliedConfig.ThinkingLevel)
		assert.Equal(t, 10, *ag.AppliedConfig.ThinkingLevel)
	})

	t.Run("partial template override inherits remaining fields from template when project-wide is absent", func(t *testing.T) {
		onlyOverrideProj := &store.Project{
			ID: project.ID,
			Annotations: map[string]string{
				projectSettingTemplateOverrides: `{"developer":{"model":"ov-only-model"}}`,
			},
		}
		ag := &store.Agent{
			ID:            "ag-10",
			Name:          "ag-10",
			ProjectID:     project.ID,
			Template:      "tmpl-uuid-dev",
			AppliedConfig: &store.AgentAppliedConfig{},
		}
		require.NoError(t, srv.deriveAgentConfig(ctx, ag, onlyOverrideProj, resolvedTmpl))
		assert.Equal(t, "tmpl-hc", ag.AppliedConfig.HarnessConfig, "unoverridden harnessConfig falls through to template")
		assert.Equal(t, "ov-only-model", ag.AppliedConfig.Model, "overridden model wins over template")
		require.NotNil(t, ag.AppliedConfig.ThinkingLevel)
		assert.Equal(t, 20, *ag.AppliedConfig.ThinkingLevel, "unoverridden thinkingLevel falls through to template")
	})

	t.Run("experiment off skips project template override rung and falls through to project-wide default", func(t *testing.T) {
		srvOff, sOff := testServer(t)
		projOff := createTestProjectForSettings(t, sOff)
		projOff.Annotations = map[string]string{
			projectSettingDefaultHarnessConfig: "proj-hc",
			projectSettingDefaultModel:         "proj-model",
			projectSettingDefaultThinkingLevel: "30",
			projectSettingTemplateOverrides:    `{"developer":{"harnessConfig":"ov-hc","model":"ov-model","thinkingLevel":40}}`,
		}
		require.NoError(t, sOff.UpdateProject(ctx, projOff))
		ag := &store.Agent{
			ID:            "ag-off",
			Name:          "ag-off",
			ProjectID:     projOff.ID,
			Template:      "developer",
			AppliedConfig: &store.AgentAppliedConfig{},
		}
		require.NoError(t, srvOff.deriveAgentConfig(ctx, ag, projOff, resolvedTmpl))
		assert.Equal(t, "proj-hc", ag.AppliedConfig.HarnessConfig)
		assert.Equal(t, "proj-model", ag.AppliedConfig.Model)
		require.NotNil(t, ag.AppliedConfig.ThinkingLevel)
		assert.Equal(t, 30, *ag.AppliedConfig.ThinkingLevel)
	})
}

func TestReincarnate_TemplateOverrides_PinsHarnessConfigAndUpdatesModelAndThinking(t *testing.T) {
	ctx := t.Context()
	srv, s := testServer(t)
	enableProjectTemplateOverrides(t, srv)
	project := createTestProjectForSettings(t, s)

	project.Annotations = map[string]string{
		projectSettingTemplateOverrides: `{"broker-local-dev":{"harnessConfig":"antigravity","model":"custom-override-model","thinkingLevel":65}}`,
	}
	require.NoError(t, s.UpdateProject(ctx, project))

	// Existing agent on a broker-local template (not in Hub template store) with
	// HarnessConfig pinned to "claude" and no explicit model/thinking in CreateInputs.
	oldAgent := &store.Agent{
		ID:        "ag-reinc-1",
		Name:      "ag-reinc-1",
		ProjectID: project.ID,
		Template:  "broker-local-dev",
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
			Model:         "old-model",
			CreateInputs:  &store.AgentCreateInputs{
				// Neither model nor thinkingLevel was explicitly pinned by the requester.
			},
		},
	}

	noRegistry := func(string) string { return "" }
	patched, _, err := srv.buildPatchedAppliedConfig(ctx, oldAgent, project, noRegistry, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "claude", patched.HarnessConfig, "#7918: old HarnessConfig must stay pinned on routine reincarnate")
	assert.Equal(t, "custom-override-model", patched.Model, "per-template model override should be picked up live on reincarnate")
	require.NotNil(t, patched.ThinkingLevel)
	assert.Equal(t, 65, *patched.ThinkingLevel, "per-template thinkingLevel override should be picked up live on reincarnate")

	// When CreateInputs pinned an explicit model, it must beat the template override.
	oldAgentPinnedModel := &store.Agent{
		ID:        "ag-reinc-2",
		Name:      "ag-reinc-2",
		ProjectID: project.ID,
		Template:  "broker-local-dev",
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
			Model:         "pinned-model",
			CreateInputs: &store.AgentCreateInputs{
				InlineConfig: &api.ScionConfig{
					Model: "pinned-model",
				},
			},
		},
	}
	patchedPinned, _, err := srv.buildPatchedAppliedConfig(ctx, oldAgentPinnedModel, project, noRegistry, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "claude", patchedPinned.HarnessConfig)
	assert.Equal(t, "pinned-model", patchedPinned.Model)
}

func TestProjectTransfer_ValidateAndPrepareImportedSettings_TemplateOverrides(t *testing.T) {
	srv, _ := testServer(t)

	// Experiment disabled -> violation.
	planOff := &projecttransfer.ImportPlan{
		Settings: map[string]any{
			"templateOverrides": map[string]any{
				"developer": map[string]any{"harnessConfig": "antigravity", "model": "large"},
			},
		},
	}
	srv.validateAndPrepareImportedSettings(planOff)
	require.NotEmpty(t, planOff.Violations)
	assert.Contains(t, planOff.Violations[0].Message, experiments.ProjectTemplateOverrides)

	// Experiment enabled -> valid accepted, invalid ("shell") rejected.
	enableProjectTemplateOverrides(t, srv)

	planValid := &projecttransfer.ImportPlan{
		Settings: map[string]any{
			"templateOverrides": map[string]any{
				"Developer": map[string]any{"harnessConfig": "antigravity", "model": "large", "thinkingLevel": 50},
			},
		},
	}
	ps := srv.validateAndPrepareImportedSettings(planValid)
	require.Empty(t, planValid.Violations)
	require.NotNil(t, ps)
	require.Contains(t, ps.TemplateOverrides, "developer")
	assert.Equal(t, "antigravity", ps.TemplateOverrides["developer"].HarnessConfig)
	assert.Equal(t, "large", ps.TemplateOverrides["developer"].Model)
	require.NotNil(t, ps.TemplateOverrides["developer"].ThinkingLevel)
	assert.Equal(t, 50, *ps.TemplateOverrides["developer"].ThinkingLevel)

	planShell := &projecttransfer.ImportPlan{
		Settings: map[string]any{
			"templateOverrides": map[string]any{
				"developer": map[string]any{"harnessConfig": "shell"},
			},
		},
	}
	srv.validateAndPrepareImportedSettings(planShell)
	require.NotEmpty(t, planShell.Violations)
	assert.Contains(t, planShell.Violations[0].Message, "reserved")
}

func TestProjectTransfer_TemplateOverrides_CollectWriteReadPlanValidateRoundTrip(t *testing.T) {
	ctx := t.Context()
	srv, s := testServer(t)
	enableProjectTemplateOverrides(t, srv)
	project := createTestProjectForSettings(t, s)

	project.Annotations = map[string]string{
		projectSettingTemplateOverrides: `{"developer":{"harnessConfig":"antigravity","model":"large","thinkingLevel":60},"reviewer":{"model":"medium"}}`,
	}
	require.NoError(t, s.UpdateProject(ctx, project))

	collector := &projecttransfer.Collector{}
	exported, err := collector.Collect(ctx, &hubExportSource{s: srv}, project.ID, nil)
	require.NoError(t, err)

	var archiveBuf bytes.Buffer
	_, err = projectbundle.Write(&archiveBuf, exported.Manifest, exported.Files, projectbundle.HostedLimits())
	require.NoError(t, err)

	bundle, err := projectbundle.Read(bytes.NewReader(archiveBuf.Bytes()), projectbundle.HostedLimits())
	require.NoError(t, err)
	defer func() { _ = bundle.Close() }()

	plan, err := projecttransfer.Plan(bundle, projecttransfer.ImportRequest{}, projecttransfer.TargetFacts{})
	require.NoError(t, err)
	require.Empty(t, plan.Violations)

	ps := srv.validateAndPrepareImportedSettings(plan)
	require.Empty(t, plan.Violations)
	require.NotNil(t, ps)
	require.Len(t, ps.TemplateOverrides, 2)
	assert.Equal(t, "antigravity", ps.TemplateOverrides["developer"].HarnessConfig)
	assert.Equal(t, "large", ps.TemplateOverrides["developer"].Model)
	require.NotNil(t, ps.TemplateOverrides["developer"].ThinkingLevel)
	assert.Equal(t, 60, *ps.TemplateOverrides["developer"].ThinkingLevel)
	assert.Equal(t, hubclient.ProjectTemplateOverride{Model: "medium"}, ps.TemplateOverrides["reviewer"])
}
