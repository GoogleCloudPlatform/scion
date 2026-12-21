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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedCreatedAgentForHarnessTest(t *testing.T, s store.Store, id, harnessConfig string) *store.Agent {
	t.Helper()
	ctx := context.Background()

	project := &store.Project{ID: tid("project-" + id), Name: "Project " + id, Slug: "project-" + id}
	require.NoError(t, s.CreateProject(ctx, project))

	agent := &store.Agent{
		ID:        tid("agent-" + id),
		Slug:      "agent-" + id,
		Name:      "Agent " + id,
		ProjectID: project.ID,
		Phase:     string(state.PhaseCreated),
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: harnessConfig,
		},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	return agent
}

func TestGetAgent_ExposesHarnessCapabilities(t *testing.T) {
	srv, s := testServer(t)
	agent := seedCreatedAgentForHarnessTest(t, s, "caps", "claude")

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	var got AgentWithCapabilities
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.NotNil(t, got.HarnessCapabilities)
	assert.Equal(t, "claude", got.ResolvedHarness)
	assert.Equal(t, "claude", got.HarnessCapabilities.Harness)
	assert.Equal(t, api.SupportNo, got.HarnessCapabilities.Limits.MaxModelCalls.Support)
}

func TestUpdateAgent_RejectsUnsupportedMaxModelCallsForGeneric(t *testing.T) {
	srv, s := testServer(t)
	agent := seedCreatedAgentForHarnessTest(t, s, "claude-update", "generic")

	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
		"config": map[string]interface{}{
			"max_model_calls": 2,
		},
	})
	require.Equal(t, http.StatusBadRequest, rec.Code)

	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)
	require.NotNil(t, errResp.Error.Details)
	fields, ok := errResp.Error.Details["fields"].(map[string]interface{})
	require.True(t, ok)
	_, has := fields["max_model_calls"]
	assert.True(t, has)
}

func TestUpdateAgent_AllowsGeminiMaxModelCalls(t *testing.T) {
	srv, s := testServer(t)
	agent := seedCreatedAgentForHarnessTest(t, s, "gemini-update", "gemini-cli")

	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
		"config": map[string]interface{}{
			"max_model_calls": 3,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code)

	updated, err := s.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.AppliedConfig)
	require.NotNil(t, updated.AppliedConfig.InlineConfig)
	assert.Equal(t, api.IntPtr(3), updated.AppliedConfig.InlineConfig.MaxModelCalls)
}

func TestUpdateAgent_AllowsMaxDurationForAllHarnesses(t *testing.T) {
	srv, s := testServer(t)
	agent := seedCreatedAgentForHarnessTest(t, s, "duration-update", "gemini")

	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
		"config": map[string]interface{}{
			"max_duration": "10m",
		},
	})
	require.Equal(t, http.StatusOK, rec.Code)

	updated, err := s.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.AppliedConfig)
	require.NotNil(t, updated.AppliedConfig.InlineConfig)
	assert.Equal(t, "10m", updated.AppliedConfig.InlineConfig.MaxDuration)
}

func TestGetAgent_CustomHarnessTypeFromHarnessConfig(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	hc := &store.HarnessConfig{
		ID:      tid("hc-custom"),
		Name:    "custom-harness",
		Slug:    "custom-harness",
		Harness: "custom-harness",
		Scope:   store.HarnessConfigScopeGlobal,
		Status:  store.HarnessConfigStatusActive,
	}
	require.NoError(t, s.CreateHarnessConfig(ctx, hc))

	agent := seedCreatedAgentForHarnessTest(t, s, "custom-type", "custom-harness")

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	var got AgentWithCapabilities
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "custom-harness", got.ResolvedHarness, "custom harness type should pass through from Hub DB harness config")
}

// TestResolveModelAliasForAgent_FallsBackToBuiltinTable is a regression test
// for ptone/scion#1869: on resume, the hub's stored harness config for an
// agent can lack a model_aliases map (e.g. it predates aliases being added,
// or the config entry never had one), and resolveModelAliasForAgent used to
// pass the raw size alias (e.g. "large") straight through. It must instead
// fall back to the harness's own built-in model_aliases table declared in
// harnesses/<name>/config.yaml, so a resumed agent never receives an
// unresolved alias as ANTHROPIC_MODEL (or the equivalent for other harnesses).
func TestResolveModelAliasForAgent_FallsBackToBuiltinTable(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Stored harness config exists (by slug) but carries no model_aliases.
	hc := &store.HarnessConfig{
		ID:      tid("hc-no-aliases"),
		Name:    "claude-no-aliases",
		Slug:    "claude-no-aliases",
		Harness: "claude",
		Scope:   store.HarnessConfigScopeGlobal,
		Status:  store.HarnessConfigStatusActive,
		Config:  &store.HarnessConfigData{Harness: "claude"},
	}
	require.NoError(t, s.CreateHarnessConfig(ctx, hc))

	agent := seedCreatedAgentForHarnessTest(t, s, "no-aliases", "claude-no-aliases")

	got := srv.resolveModelAliasForAgent(ctx, agent, "large")
	assert.NotEqual(t, "large", got, "must not pass the unresolved size alias through to the harness")
	assert.Equal(t, "claude-opus-5-5", got, "should resolve via the claude harness's built-in model_aliases table")
}

// TestResolveModelAliasForAgent_NoHarnessConfigAtAllFallsBackToBuiltinTable
// covers the more common resume/restart shape from #1869: the agent's
// applied config references no harness-config at all (e.g. an inline
// harness name), so there is nothing to look up by ID or slug. The built-in
// fallback must still resolve the alias using the resolved harness type.
func TestResolveModelAliasForAgent_NoHarnessConfigAtAllFallsBackToBuiltinTable(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("project-inline"), Name: "Project inline", Slug: "project-inline"}
	require.NoError(t, s.CreateProject(ctx, project))

	agent := &store.Agent{
		ID:        tid("agent-inline"),
		Slug:      "agent-inline",
		Name:      "Agent inline",
		ProjectID: project.ID,
		Phase:     string(state.PhaseCreated),
		AppliedConfig: &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{Harness: "claude"},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	got := srv.resolveModelAliasForAgent(ctx, agent, "large")
	assert.NotEqual(t, "large", got, "must not pass the unresolved size alias through to the harness")
	assert.Equal(t, "claude-opus-5-5", got, "should resolve via the claude harness's built-in model_aliases table")
}

// TestResolveModelAliasForAgent_UsesSyncedAliasesOverBuiltinTable is the
// end-to-end regression test for ptone/scion#2365: once a harness-config's
// config.yaml is synced into the hub (via BootstrapHarnessConfigsFromDir,
// which routes through resource_store.go's Create/Update -> extractModelConfig),
// resolveModelAliasForAgent must resolve using the *synced* model_aliases,
// not the table compiled into the hub binary from harnesses/<name>/config.yaml
// at build time. Before the fix, the stored record never carried
// model_aliases at all, so this always fell through to the built-in table.
func TestResolveModelAliasForAgent_UsesSyncedAliasesOverBuiltinTable(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	dir := makeHarnessConfigDir(t, "codex-custom", map[string]string{
		"config.yaml": "harness: codex\n" +
			"model_aliases:\n  small: tiny-model\n  large: totally-custom-large-model\n",
	})
	require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

	hc, err := s.GetHarnessConfigBySlug(ctx, "codex-custom", store.HarnessConfigScopeGlobal, "")
	require.NoError(t, err)
	require.NotNil(t, hc.Config)
	require.Equal(t, "totally-custom-large-model", hc.Config.ModelAliases["large"], "sync must have persisted the synced aliases")

	agent := seedCreatedAgentForHarnessTest(t, s, "synced-aliases", "codex-custom")
	agent.AppliedConfig.HarnessConfigID = hc.ID
	require.NoError(t, s.UpdateAgent(ctx, agent))

	got := srv.resolveModelAliasForAgent(ctx, agent, "large")
	assert.Equal(t, "totally-custom-large-model", got, "must resolve using the synced model_aliases, not the built-in codex table")
}

// TestResolveModelAliasForAgent_BackfillsFromStorageWhenRecordPredatesSync
// covers a harness-config record persisted before model_aliases extraction
// existed (or otherwise never re-synced since): the DB record's Config has
// no ModelAliases, but its config.yaml is still present in storage.
// resolveModelAliasForAgent must re-derive the aliases from that stored
// config.yaml at read time rather than immediately falling back to the
// built-in table — this is the "backfill" behavior described in the fix
// (self-heals without waiting for the next sync/migration).
func TestResolveModelAliasForAgent_BackfillsFromStorageWhenRecordPredatesSync(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	dir := makeHarnessConfigDir(t, "codex-legacy", map[string]string{
		"config.yaml": "harness: codex\n" +
			"model_aliases:\n  small: tiny-model\n  large: stored-large-model\n",
	})
	require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

	hc, err := s.GetHarnessConfigBySlug(ctx, "codex-legacy", store.HarnessConfigScopeGlobal, "")
	require.NoError(t, err)
	require.NotNil(t, hc.Config)
	require.NotEmpty(t, hc.Config.ModelAliases)

	// Simulate a record that predates this fix: config.yaml is still in
	// storage (untouched), but the DB record's Config carries no aliases.
	hc.Config = &store.HarnessConfigData{Harness: "codex"}
	require.NoError(t, setHarnessConfigContentForTest(ctx, s, hc))

	agent := seedCreatedAgentForHarnessTest(t, s, "backfill-aliases", "codex-legacy")
	agent.AppliedConfig.HarnessConfigID = hc.ID
	require.NoError(t, s.UpdateAgent(ctx, agent))

	got := srv.resolveModelAliasForAgent(ctx, agent, "large")
	assert.Equal(t, "stored-large-model", got, "must backfill aliases from the record's own stored config.yaml rather than the built-in codex table")
}

// TestResolveModelAliasWithLevelForAgent_PairingRule pins §3.2's pairing rule:
// (1) A stored record that has ModelAliases without ModelAliasThinkingLevels
//
//	(e.g. a pre-slice-2 antigravity record with suffixed IDs) must NOT borrow
//	built-in levels from harnesses/antigravity/model-alias-thinking-levels.yaml.
//
// (2) A stored record with no ModelAliases backfills BOTH maps together from
//
//	storage.
//
// (3) A record with neither falls back to the built-in paired table.
func TestResolveModelAliasWithLevelForAgent_PairingRule(t *testing.T) {
	t.Run("stored_aliases_without_levels_does_not_borrow_builtin_levels", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()

		hc := &store.HarnessConfig{
			ID:          api.NewUUID(),
			Slug:        "antigravity",
			Name:        "antigravity",
			Harness:     "antigravity",
			Scope:       store.HarnessConfigScopeGlobal,
			Status:      store.HarnessConfigStatusActive,
			ContentHash: "legacy-hash",
			Config: &store.HarnessConfigData{
				Harness: "antigravity",
				ModelAliases: map[string]string{
					"extra-large": "gemini-4-neon-high",
				},
			},
		}
		require.NoError(t, s.CreateHarnessConfig(ctx, hc))

		agent := seedCreatedAgentForHarnessTest(t, s, "agy-legacy-agent", "antigravity")
		agent.AppliedConfig.HarnessConfigID = hc.ID
		require.NoError(t, s.UpdateAgent(ctx, agent))

		res := srv.resolveModelAliasWithLevelForAgent(ctx, agent, "xl")
		assert.Equal(t, "gemini-4-neon-high", res.Model)
		assert.Nil(t, res.ThinkingLevel, "must not mix stored suffixed aliases with built-in levels")
	})

	t.Run("storage_backfill_loads_paired_aliases_and_levels", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()

		dir := makeHarnessConfigDir(t, "antigravity-backfill", map[string]string{
			"config.yaml": "harness: antigravity\n" +
				"model_aliases:\n  extra-large: gemini-4-neon\n",
			"model-alias-thinking-levels.yaml": "schema_version: 1\n" +
				"levels:\n  extra-large: 80\n",
		})
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

		hc, err := s.GetHarnessConfigBySlug(ctx, "antigravity-backfill", store.HarnessConfigScopeGlobal, "")
		require.NoError(t, err)
		require.NotNil(t, hc.Config)
		require.Equal(t, 80, hc.Config.ModelAliasThinkingLevels["extra-large"], "bootstrap must stamp sidecar levels")

		// Clear Config to simulate a pre-stamp row; storage still holds both files.
		hc.Config = &store.HarnessConfigData{Harness: "antigravity"}
		require.NoError(t, setHarnessConfigContentForTest(ctx, s, hc))

		agent := seedCreatedAgentForHarnessTest(t, s, "agy-backfill-agent", "antigravity-backfill")
		agent.AppliedConfig.HarnessConfigID = hc.ID
		require.NoError(t, s.UpdateAgent(ctx, agent))

		res := srv.resolveModelAliasWithLevelForAgent(ctx, agent, "xl")
		assert.Equal(t, "gemini-4-neon", res.Model)
		require.NotNil(t, res.ThinkingLevel)
		assert.Equal(t, 80, *res.ThinkingLevel)
	})

	t.Run("builtin_fallback_returns_paired_antigravity_table", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()

		agent := seedCreatedAgentForHarnessTest(t, s, "agy-builtin-agent", "antigravity")
		res := srv.resolveModelAliasWithLevelForAgent(ctx, agent, "xl")
		assert.Equal(t, "gemini-4-neon", res.Model)
		require.NotNil(t, res.ThinkingLevel)
		assert.Equal(t, 75, *res.ThinkingLevel)
	})

	t.Run("stale_stored_table_without_auto_preserves_builtin_native_auto", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()

		for _, tc := range []struct {
			harness string
			medium  string
		}{
			{harness: "gemini-cli", medium: "gemini-3.6-flash"},
			{harness: "copilot", medium: "claude-sonnet-5.5"},
		} {
			hc := &store.HarnessConfig{
				ID:          api.NewUUID(),
				Slug:        tc.harness + "-stale",
				Name:        tc.harness + "-stale",
				Harness:     tc.harness,
				Scope:       store.HarnessConfigScopeGlobal,
				Status:      store.HarnessConfigStatusActive,
				ContentHash: "stale-hash-" + tc.harness,
				Config: &store.HarnessConfigData{
					Harness: tc.harness,
					ModelAliases: map[string]string{
						"small":  "s-model",
						"medium": tc.medium,
						"large":  "l-model",
					},
				},
			}
			require.NoError(t, s.CreateHarnessConfig(ctx, hc))

			agent := seedCreatedAgentForHarnessTest(t, s, tc.harness+"-stale-agent", hc.Slug)
			agent.AppliedConfig.HarnessConfigID = hc.ID
			agent.AppliedConfig.Harness = tc.harness
			require.NoError(t, s.UpdateAgent(ctx, agent))

			res := srv.resolveModelAliasWithLevelForAgent(ctx, agent, "auto")
			assert.Equal(t, "auto", res.Model, "%s stale stored table must not pre-empt built-in native auto", tc.harness)
			assert.Nil(t, res.ThinkingLevel)
		}
	})

	t.Run("stale_stored_table_without_auto_falls_back_to_stored_medium_on_non_native_harnesses", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()

		hc := &store.HarnessConfig{
			ID:          api.NewUUID(),
			Slug:        "antigravity-stale",
			Name:        "antigravity-stale",
			Harness:     "antigravity",
			Scope:       store.HarnessConfigScopeGlobal,
			Status:      store.HarnessConfigStatusActive,
			ContentHash: "stale-agy-hash",
			Config: &store.HarnessConfigData{
				Harness: "antigravity",
				ModelAliases: map[string]string{
					"medium": "custom-agy-medium",
				},
				ModelAliasThinkingLevels: map[string]int{
					"medium": 45,
				},
			},
		}
		require.NoError(t, s.CreateHarnessConfig(ctx, hc))

		agent := seedCreatedAgentForHarnessTest(t, s, "agy-stale-agent", hc.Slug)
		agent.AppliedConfig.HarnessConfigID = hc.ID
		agent.AppliedConfig.Harness = "antigravity"
		require.NoError(t, s.UpdateAgent(ctx, agent))

		res := srv.resolveModelAliasWithLevelForAgent(ctx, agent, "auto")
		assert.Equal(t, "custom-agy-medium", res.Model)
		require.NotNil(t, res.ThinkingLevel)
		assert.Equal(t, 45, *res.ThinkingLevel)
	})

	t.Run("explicit_stored_auto_override_wins_over_builtin", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()

		hc := &store.HarnessConfig{
			ID:          api.NewUUID(),
			Slug:        "gemini-custom-auto",
			Name:        "gemini-custom-auto",
			Harness:     "gemini-cli",
			Scope:       store.HarnessConfigScopeGlobal,
			Status:      store.HarnessConfigStatusActive,
			ContentHash: "custom-auto-hash",
			Config: &store.HarnessConfigData{
				Harness: "gemini-cli",
				ModelAliases: map[string]string{
					"auto":   "custom-router",
					"medium": "gemini-3.6-flash",
				},
			},
		}
		require.NoError(t, s.CreateHarnessConfig(ctx, hc))

		agent := seedCreatedAgentForHarnessTest(t, s, "gemini-custom-auto-agent", hc.Slug)
		agent.AppliedConfig.HarnessConfigID = hc.ID
		agent.AppliedConfig.Harness = "gemini-cli"
		require.NoError(t, s.UpdateAgent(ctx, agent))

		res := srv.resolveModelAliasWithLevelForAgent(ctx, agent, "auto")
		assert.Equal(t, "custom-router", res.Model)
		assert.Nil(t, res.ThinkingLevel)
	})
}

func TestUpdateAgent_AllowsConfigUpdateWhenStoppedAndRejectsWhenRunning(t *testing.T) {
	t.Run("stopped agent allows config model update", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		agent := seedCreatedAgentForHarnessTest(t, s, "stopped-model-update", "claude")
		agent.Phase = string(state.PhaseStopped)
		require.NoError(t, s.UpdateAgent(ctx, agent))
		require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))

		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
			"config": map[string]interface{}{
				"model": "claude-opus-4-8",
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		updated, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		require.NotNil(t, updated.AppliedConfig)
		assert.Equal(t, "claude-opus-4-8", updated.AppliedConfig.Model)
		require.NotNil(t, updated.AppliedConfig.InlineConfig)
		assert.Equal(t, "claude-opus-4-8", updated.AppliedConfig.InlineConfig.Model)
	})

	t.Run("running agent rejects config update with 409 Conflict", func(t *testing.T) {
		srv, s := testServer(t)
		setServerExperimentDefault(t, srv, experiments.AgentEditHeld, false)
		ctx := context.Background()

		agent := seedCreatedAgentForHarnessTest(t, s, "running-model-update", "claude")
		agent.Phase = string(state.PhaseRunning)
		require.NoError(t, s.UpdateAgent(ctx, agent))
		require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)}))

		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
			"config": map[string]interface{}{
				"model": "claude-opus-4-8",
			},
		})
		require.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
	})

	t.Run("soft-deleted agent rejects config update with 409 Conflict", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		agent := seedCreatedAgentForHarnessTest(t, s, "deleted-model-update", "claude")
		dbAgent, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		dbAgent.Phase = string(state.PhaseStopped)
		markAgentSoftDeletedAt(t, ctx, s, dbAgent.ID, dbAgent.Created)

		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
			"config": map[string]interface{}{
				"model": "claude-opus-4-8",
			},
		})
		require.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
	})
}

// TestGetAgent_HarnessCapabilitiesMatchSuspendWhenCatalogDrifts is a regression
// test for ptone/scion#8227: GET /api/v1/agents/{id} must compute
// resolvedHarness and harnessCapabilities with the same stamped-first resolver
// that manual and automatic suspend use, so catalog changes after agent
// creation cannot cause the API capability and suspend decision to disagree.
func TestGetAgent_HarnessCapabilitiesMatchSuspendWhenCatalogDrifts(t *testing.T) {
	cases := []struct {
		name                string
		stampedHarness      string
		configSlug          string
		catalogHarness      string // "" means harness config was deleted from the catalog
		wantHarness         string
		wantResumeSupport   api.SupportLevel
		wantSuspendHTTPCode int
		wantFinalPhase      state.Phase
	}{
		{
			name:                "stamped claude with catalog changed to generic stays resumable",
			stampedHarness:      "claude",
			configSlug:          "team-reviewer",
			catalogHarness:      "generic",
			wantHarness:         "claude",
			wantResumeSupport:   api.SupportYes,
			wantSuspendHTTPCode: http.StatusOK,
			wantFinalPhase:      state.PhaseSuspended,
		},
		{
			name:                "stamped claude with deleted catalog config stays resumable",
			stampedHarness:      "claude",
			configSlug:          "deleted-reviewer",
			catalogHarness:      "",
			wantHarness:         "claude",
			wantResumeSupport:   api.SupportYes,
			wantSuspendHTTPCode: http.StatusOK,
			wantFinalPhase:      state.PhaseSuspended,
		},
		{
			name:                "stamped generic with catalog changed to claude stays non-resumable",
			stampedHarness:      "generic",
			configSlug:          "team-shell",
			catalogHarness:      "claude",
			wantHarness:         "generic",
			wantResumeSupport:   api.SupportNo,
			wantSuspendHTTPCode: http.StatusBadRequest,
			wantFinalPhase:      state.PhaseRunning,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			srv, s := testServer(t)
			srv.SetDispatcher(&runIntentDispatcher{})

			if tc.catalogHarness != "" {
				require.NoError(t, s.CreateHarnessConfig(ctx, &store.HarnessConfig{
					ID:      tid("hc-8227-" + tc.configSlug),
					Name:    tc.configSlug,
					Slug:    tc.configSlug,
					Harness: tc.catalogHarness,
					Scope:   store.HarnessConfigScopeGlobal,
					Status:  store.HarnessConfigStatusActive,
					Config:  &store.HarnessConfigData{Harness: tc.catalogHarness},
				}))
			}

			_, _, agent := setupOnlineBrokerAgent(t, s, "8227-"+tc.configSlug)
			agent.AppliedConfig = &store.AgentAppliedConfig{
				Harness:       tc.stampedHarness,
				HarnessConfig: tc.configSlug,
			}
			require.NoError(t, s.UpdateAgent(ctx, agent))

			getRec := doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
			require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())

			var got AgentWithCapabilities
			require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &got))
			require.NotNil(t, got.HarnessCapabilities)
			assert.Equal(t, tc.wantHarness, got.ResolvedHarness)
			assert.Equal(t, tc.wantHarness, got.HarnessCapabilities.Harness)
			assert.Equal(t, tc.wantResumeSupport, got.HarnessCapabilities.Resume.Support)
			if tc.wantResumeSupport == api.SupportNo {
				assert.NotEmpty(t, got.HarnessCapabilities.Resume.Reason)
			}

			suspRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/suspend", nil)
			assert.Equal(t, tc.wantSuspendHTTPCode, suspRec.Code, suspRec.Body.String())

			reloaded, err := s.GetAgent(ctx, agent.ID)
			require.NoError(t, err)
			assert.Equal(t, string(tc.wantFinalPhase), reloaded.Phase)
		})
	}
}

// TestListAgents_FullViewExposesHarnessCapabilities verifies that full-view
// agent list endpoints populate resolvedHarness and harnessCapabilities using
// the stamped-first resolver (so scion list --format json can report resume
// TestListAgents_FullViewExposesHarnessCapabilities verifies that Hub agent
// list endpoints omit resolvedHarness and harnessCapabilities by default (and
// on unknown/other include tokens), populate both on full-view responses when
// include=capabilities is passed (composing with include=authority and ignoring
// unknown tokens), and always omit both on view=compact (ptone/scion#8227).
func TestListAgents_FullViewExposesHarnessCapabilities(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	// Seed catalog harness configs that disagree with the stamped harnesses to
	// prove list resolution uses the shared stamped-first resolver too.
	for _, hc := range []*store.HarnessConfig{
		{
			ID: tid("hc-list-8227-1"), Name: "drifted-to-generic", Slug: "drifted-to-generic",
			Harness: "generic", Scope: store.HarnessConfigScopeGlobal, Status: store.HarnessConfigStatusActive,
			Config: &store.HarnessConfigData{Harness: "generic"},
		},
		{
			ID: tid("hc-list-8227-2"), Name: "drifted-to-claude", Slug: "drifted-to-claude",
			Harness: "claude", Scope: store.HarnessConfigScopeGlobal, Status: store.HarnessConfigStatusActive,
			Config: &store.HarnessConfigData{Harness: "claude"},
		},
	} {
		require.NoError(t, s.CreateHarnessConfig(ctx, hc))
	}

	proj, _, resumable := setupOnlineBrokerAgent(t, s, "8227-list-resumable")
	resumable.AppliedConfig = &store.AgentAppliedConfig{
		Harness:       "claude",
		HarnessConfig: "drifted-to-generic",
	}
	require.NoError(t, s.UpdateAgent(ctx, resumable))

	nonResumable := &store.Agent{
		ID:        tid("8227-list-nonresumable"),
		Slug:      "8227-list-nonresumable",
		Name:      "8227-list-nonresumable",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "generic",
			HarnessConfig: "drifted-to-claude",
		},
	}
	require.NoError(t, s.CreateAgent(ctx, nonResumable))

	endpoints := []string{
		"/api/v1/agents",
		"/api/v1/projects/" + proj.ID + "/agents",
	}
	modes := []string{"", "sort=updated&fit=500"}

	withQuery := func(base, mode, extra string) string {
		var parts []string
		if mode != "" {
			parts = append(parts, mode)
		}
		if extra != "" {
			parts = append(parts, extra)
		}
		if len(parts) == 0 {
			return base
		}
		return base + "?" + strings.Join(parts, "&")
	}

	assertOmitsCapabilities := func(path string) {
		t.Helper()
		rec := doRequest(t, srv, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", path, rec.Body.String())
		var raw struct {
			Agents []map[string]json.RawMessage `json:"agents"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		require.NotEmpty(t, raw.Agents, path)
		for _, item := range raw.Agents {
			_, hasResolved := item["resolvedHarness"]
			_, hasCaps := item["harnessCapabilities"]
			assert.False(t, hasResolved, "%s: must omit resolvedHarness", path)
			assert.False(t, hasCaps, "%s: must omit harnessCapabilities", path)
		}
	}

	for _, base := range endpoints {
		for _, mode := range modes {
			// Default full-view list, include=authority alone, and unknown
			// include values must all omit capability fields.
			for _, extra := range []string{"", "include=authority", "include=bogus", "include=capabilitiesx"} {
				assertOmitsCapabilities(withQuery(base, mode, extra))
			}

			// Opt-in include=capabilities (alone, composed with authority, or
			// alongside unknown tokens) populates resolvedHarness and
			// harnessCapabilities matching suspend.
			for _, tc := range []struct {
				query         string
				wantAuthority bool
			}{
				{query: "include=capabilities"},
				{query: "include=authority,capabilities", wantAuthority: true},
				{query: "include=bogus,%20capabilities"},
				{query: "include=authority&include=capabilities", wantAuthority: true},
			} {
				fullPath := withQuery(base, mode, tc.query)
				rec := doRequest(t, srv, http.MethodGet, fullPath, nil)
				require.Equal(t, http.StatusOK, rec.Code, "%s: %s", fullPath, rec.Body.String())

				var resp ListAgentsResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				byID := map[string]AgentWithCapabilities{}
				for _, a := range resp.Agents {
					byID[a.ID] = a
				}

				gotRes, ok := byID[resumable.ID]
				require.True(t, ok, "%s: expected resumable agent", fullPath)
				assert.Equal(t, "claude", gotRes.ResolvedHarness, fullPath)
				require.NotNil(t, gotRes.HarnessCapabilities, fullPath)
				assert.Equal(t, api.SupportYes, gotRes.HarnessCapabilities.Resume.Support, fullPath)
				assert.Empty(t, gotRes.HarnessCapabilities.Resume.Reason, fullPath)
				if tc.wantAuthority {
					assert.NotNil(t, gotRes.Authority, "%s: include=authority must compose with capabilities", fullPath)
				} else {
					assert.Nil(t, gotRes.Authority, fullPath)
				}

				gotNon, ok := byID[nonResumable.ID]
				require.True(t, ok, "%s: expected non-resumable agent", fullPath)
				assert.Equal(t, "generic", gotNon.ResolvedHarness, fullPath)
				require.NotNil(t, gotNon.HarnessCapabilities, fullPath)
				assert.Equal(t, api.SupportNo, gotNon.HarnessCapabilities.Resume.Support, fullPath)
				assert.NotEmpty(t, gotNon.HarnessCapabilities.Resume.Reason, fullPath)
			}

			// Compact view never populates capability fields, even when
			// include=capabilities is supplied.
			assertOmitsCapabilities(withQuery(base, mode, "view=compact"))
			assertOmitsCapabilities(withQuery(base, mode, "view=compact&include=capabilities"))
		}
	}
}

// TestAgentWithoutConfiguredHarness_APICapabilitiesMatchSuspend ensures that an
// agent whose record names no harness and no harness-config at all reports
// resume.support = "yes" on single-agent GET and on full-view list endpoints
// with include=capabilities, matching manual/auto suspend (which allows
// suspending unnamed agents) without contaminating named "generic" agents in
// the same list (ptone/scion#8227).
func TestAgentWithoutConfiguredHarness_APICapabilitiesMatchSuspend(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	srv.SetDispatcher(&runIntentDispatcher{})

	proj, _, unnamed := setupOnlineBrokerAgent(t, s, "8227-unnamed-harness")
	require.Nil(t, unnamed.AppliedConfig)
	require.Empty(t, unnamed.HarnessConfig)

	namedGeneric := &store.Agent{
		ID:            tid("8227-named-generic"),
		Slug:          "8227-named-generic",
		Name:          "8227-named-generic",
		ProjectID:     proj.ID,
		Phase:         string(state.PhaseRunning),
		AppliedConfig: &store.AgentAppliedConfig{Harness: "generic"},
	}
	require.NoError(t, s.CreateAgent(ctx, namedGeneric))

	getRec := doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+unnamed.ID, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var gotGet AgentWithCapabilities
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &gotGet))
	require.NotNil(t, gotGet.HarnessCapabilities)
	assert.Equal(t, api.SupportYes, gotGet.HarnessCapabilities.Resume.Support)
	assert.Empty(t, gotGet.HarnessCapabilities.Resume.Reason)

	for _, basePath := range []string{"/api/v1/agents", "/api/v1/projects/" + proj.ID + "/agents"} {
		listPath := basePath + "?include=capabilities"
		listRec := doRequest(t, srv, http.MethodGet, listPath, nil)
		require.Equal(t, http.StatusOK, listRec.Code, "%s: %s", listPath, listRec.Body.String())
		var listResp ListAgentsResponse
		require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
		byID := map[string]AgentWithCapabilities{}
		for _, a := range listResp.Agents {
			byID[a.ID] = a
		}

		gotUnnamed, ok := byID[unnamed.ID]
		require.True(t, ok, listPath)
		require.NotNil(t, gotUnnamed.HarnessCapabilities, listPath)
		assert.Equal(t, api.SupportYes, gotUnnamed.HarnessCapabilities.Resume.Support, listPath)
		assert.Empty(t, gotUnnamed.HarnessCapabilities.Resume.Reason, listPath)

		gotNamed, ok := byID[namedGeneric.ID]
		require.True(t, ok, listPath)
		require.NotNil(t, gotNamed.HarnessCapabilities, listPath)
		assert.Equal(t, api.SupportNo, gotNamed.HarnessCapabilities.Resume.Support, listPath)
		assert.NotEmpty(t, gotNamed.HarnessCapabilities.Resume.Reason, listPath)
	}

	suspRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+unnamed.ID+"/suspend", nil)
	assert.Equal(t, http.StatusOK, suspRec.Code, suspRec.Body.String())
	reloaded, err := s.GetAgent(ctx, unnamed.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseSuspended), reloaded.Phase)
}

func TestStoredAgentHarness_CanonicalizesStampedNames(t *testing.T) {
	assert.Equal(t, "", storedAgentHarness(nil))
	assert.Equal(t, "", storedAgentHarness(&store.Agent{}))
	assert.Equal(t, "claude", storedAgentHarness(&store.Agent{AppliedConfig: &store.AgentAppliedConfig{Harness: "Claude"}}))
	assert.Equal(t, "gemini-cli", storedAgentHarness(&store.Agent{AppliedConfig: &store.AgentAppliedConfig{Harness: "gemini"}}))
	assert.Equal(t, "custom-runner", storedAgentHarness(&store.Agent{AppliedConfig: &store.AgentAppliedConfig{Harness: "custom-runner"}}))

	srv := &Server{}
	resolved, caps := srv.resolveAgentHarnessCapabilities(context.Background(), &store.Agent{
		AppliedConfig: &store.AgentAppliedConfig{Harness: "gemini"},
	})
	assert.Equal(t, "gemini-cli", resolved)
	assert.Equal(t, api.SupportYes, caps.Resume.Support)
}

func TestSetAgentListCapabilities_IsolatesPerAgentCopies(t *testing.T) {
	agents := []AgentWithCapabilities{
		{
			Agent:           store.Agent{ID: "a1", AppliedConfig: &store.AgentAppliedConfig{Harness: "claude"}},
			ResolvedHarness: "claude",
		},
		{
			Agent:           store.Agent{ID: "a2", AppliedConfig: &store.AgentAppliedConfig{Harness: "claude"}},
			ResolvedHarness: "claude",
		},
	}
	setAgentListCapabilities(agents)
	require.NotNil(t, agents[0].HarnessCapabilities)
	require.NotNil(t, agents[1].HarnessCapabilities)
	assert.NotSame(t, agents[0].HarnessCapabilities, agents[1].HarnessCapabilities)

	agents[0].HarnessCapabilities.Resume.Reason = "mutated"
	assert.Empty(t, agents[1].HarnessCapabilities.Resume.Reason)
}
