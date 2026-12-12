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
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReincarnateAgent_TemplateOverrides_ExperimentOffVsOnAndPinning exercises
// Server.reincarnateAgent end to end with project templateOverrides:
//   - when hub.project_template_overrides is off, stored templateOverrides are
//     ignored and project-wide defaults apply;
//   - when hub.project_template_overrides is on, unpinned model and
//     thinkingLevel pick up the project template override while old.HarnessConfig
//     stays pinned (#7918) and PreviousAppliedConfig.CreateInputs is untouched;
//   - when CreateInputs explicitly pinned model and thinkingLevel, those pins
//     continue to beat the project template override.
func TestReincarnateAgent_TemplateOverrides_ExperimentOffVsOnAndPinning(t *testing.T) {
	ctx := context.Background()
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)

	for _, hc := range []*store.HarnessConfig{
		{ID: tid("hc-codex-tov-" + t.Name()), Name: "codex-hc", Slug: "codex-hc", Harness: "codex", ContentHash: "codex-hash"},
		{ID: tid("hc-claude-tov-" + t.Name()), Name: "claude-hc", Slug: "claude-hc", Harness: "claude", ContentHash: "claude-hash"},
	} {
		hc.Scope = store.HarnessConfigScopeGlobal
		hc.Status = store.HarnessConfigStatusActive
		require.NoError(t, s.CreateHarnessConfig(ctx, hc))
	}

	tmplThink := 20
	require.NoError(t, s.CreateTemplate(ctx, &store.Template{
		ID:                   tid("tmpl-dev-tov-" + t.Name()),
		Slug:                 "developer",
		Name:                 "developer",
		Scope:                store.TemplateScopeProject,
		ScopeID:              project.ID,
		DefaultHarnessConfig: "claude-hc",
		AgentConfig: &api.ScionConfig{
			Model:         "tmpl-model",
			ThinkingLevel: &tmplThink,
		},
		Status: store.TemplateStatusActive,
	}))

	project.Annotations = map[string]string{
		projectSettingDefaultModel:         "proj-model",
		projectSettingDefaultThinkingLevel: "30",
		projectSettingTemplateOverrides:    `{"developer":{"harnessConfig":"claude-hc","model":"override-model","thinkingLevel":65}}`,
	}
	require.NoError(t, s.UpdateProject(ctx, project))

	// Case 1: Experiment OFF -> templateOverrides skipped, project-wide default applies.
	agentOff := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.Template = "developer"
		a.AppliedConfig.HarnessConfig = "codex-hc"
		a.AppliedConfig.HarnessConfigHash = "codex-hash"
		a.AppliedConfig.Model = "old-model"
		a.AppliedConfig.CreateInputs = &store.AgentCreateInputs{}
	})
	recOff := reincarnateAsDev(t, srv, agentOff.ID, ReincarnateAgentRequest{})
	require.Equal(t, http.StatusAccepted, recOff.Code, recOff.Body.String())
	rOff := waitForReincarnationSettled(t, s, agentOff.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, rOff.State, rOff.Error)

	gen2Off, err := s.GetAgent(ctx, agentOff.ID)
	require.NoError(t, err)
	assert.Equal(t, "codex-hc", gen2Off.AppliedConfig.HarnessConfig)
	assert.Equal(t, "proj-model", gen2Off.AppliedConfig.Model, "template override must be ignored when experiment is disabled")
	require.NotNil(t, gen2Off.AppliedConfig.ThinkingLevel)
	assert.Equal(t, 30, *gen2Off.AppliedConfig.ThinkingLevel)

	// Enable hub.project_template_overrides for Cases 2 & 3.
	enableProjectTemplateOverrides(t, srv)

	// Case 2: Experiment ON, unpinned agent -> model & thinkingLevel pick up
	// project template override; old.HarnessConfig stays pinned (#7918).
	agentOn := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.ID = tid("ag-tov-on-" + t.Name())
		a.Slug = "ag-tov-on"
		a.Name = "ag-tov-on"
		a.Template = "developer"
		a.AppliedConfig.HarnessConfig = "codex-hc"
		a.AppliedConfig.HarnessConfigHash = "codex-hash"
		a.AppliedConfig.Model = "old-model"
		a.AppliedConfig.CreateInputs = &store.AgentCreateInputs{}
	})
	recOn := reincarnateAsDev(t, srv, agentOn.ID, ReincarnateAgentRequest{})
	require.Equal(t, http.StatusAccepted, recOn.Code, recOn.Body.String())
	rOn := waitForReincarnationSettled(t, s, agentOn.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, rOn.State, rOn.Error)

	gen2On, err := s.GetAgent(ctx, agentOn.ID)
	require.NoError(t, err)
	assert.Equal(t, "codex-hc", gen2On.AppliedConfig.HarnessConfig, "#7918: old HarnessConfig must stay pinned unless --harness-config is passed")
	assert.Equal(t, "override-model", gen2On.AppliedConfig.Model)
	require.NotNil(t, gen2On.AppliedConfig.ThinkingLevel)
	assert.Equal(t, 65, *gen2On.AppliedConfig.ThinkingLevel)
	require.NotNil(t, rOn.PreviousAppliedConfig)
	require.NotNil(t, rOn.PreviousAppliedConfig.CreateInputs)
	assert.Empty(t, rOn.PreviousAppliedConfig.CreateInputs.HarnessConfig, "PreviousAppliedConfig.CreateInputs must not be mutated")

	// Case 3: Experiment ON, explicit CreateInputs pins model & thinkingLevel ->
	// pins beat project template override.
	pinnedThink := 90
	agentPinned := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.ID = tid("ag-tov-pin-" + t.Name())
		a.Slug = "ag-tov-pin"
		a.Name = "ag-tov-pin"
		a.Template = "developer"
		a.AppliedConfig.HarnessConfig = "codex-hc"
		a.AppliedConfig.HarnessConfigHash = "codex-hash"
		a.AppliedConfig.Model = "pinned-model"
		a.AppliedConfig.ThinkingLevel = &pinnedThink
		a.AppliedConfig.CreateInputs = &store.AgentCreateInputs{
			ThinkingLevel: &pinnedThink,
			InlineConfig: &api.ScionConfig{
				Model: "pinned-model",
			},
		}
	})
	recPinned := reincarnateAsDev(t, srv, agentPinned.ID, ReincarnateAgentRequest{})
	require.Equal(t, http.StatusAccepted, recPinned.Code, recPinned.Body.String())
	rPinned := waitForReincarnationSettled(t, s, agentPinned.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, rPinned.State, rPinned.Error)

	gen2Pinned, err := s.GetAgent(ctx, agentPinned.ID)
	require.NoError(t, err)
	assert.Equal(t, "codex-hc", gen2Pinned.AppliedConfig.HarnessConfig)
	assert.Equal(t, "pinned-model", gen2Pinned.AppliedConfig.Model)
	require.NotNil(t, gen2Pinned.AppliedConfig.ThinkingLevel)
	assert.Equal(t, 90, *gen2Pinned.AppliedConfig.ThinkingLevel)
}

// TestReincarnateAgent_TemplateOverrides_ExplicitHarnessSwitchPicksUpOverride
// verifies that when a caller passes an explicit --harness-config patch on
// reincarnate, the harness switches to the requested config, the previous
// harness's pinned explicit model is dropped, and the project per-template
// model and thinkingLevel overrides fill the new generation.
func TestReincarnateAgent_TemplateOverrides_ExplicitHarnessSwitchPicksUpOverride(t *testing.T) {
	ctx := context.Background()
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateOverrides: true,
		experiments.ReincarnateHarnessSwitch: true,
	})

	broker.Capabilities = &store.BrokerCapabilities{
		Reprovision:                  true,
		ReprovisionResetHomeRuntimes: []string{"docker", "podman", "container"},
	}
	require.NoError(t, s.UpdateRuntimeBroker(ctx, broker))

	for _, hc := range []*store.HarnessConfig{
		{ID: tid("hc-codex-sw-" + t.Name()), Name: "codex-hc", Slug: "codex-hc", Harness: "codex", ContentHash: "codex-hash"},
		{ID: tid("hc-claude-sw-" + t.Name()), Name: "claude-hc", Slug: "claude-hc", Harness: "claude", ContentHash: "claude-hash"},
	} {
		hc.Scope = store.HarnessConfigScopeGlobal
		hc.Status = store.HarnessConfigStatusActive
		require.NoError(t, s.CreateHarnessConfig(ctx, hc))
	}

	project.Annotations = map[string]string{
		projectSettingTemplateOverrides: `{"developer":{"harnessConfig":"claude-hc","model":"override-model","thinkingLevel":70}}`,
	}
	require.NoError(t, s.UpdateProject(ctx, project))

	agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.Runtime = "docker"
		a.Template = "developer"
		a.AppliedConfig.HarnessConfig = "codex-hc"
		a.AppliedConfig.HarnessConfigHash = "codex-hash"
		a.AppliedConfig.Model = "codex-pinned-model"
		a.AppliedConfig.CreateInputs = &store.AgentCreateInputs{
			HarnessConfig: "codex-hc",
			InlineConfig: &api.ScionConfig{
				Model: "codex-pinned-model",
			},
		}
	})

	rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{
		HarnessConfig: "claude-hc",
	})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	r := waitForReincarnationSettled(t, s, agent.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)

	gen2, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, "claude-hc", gen2.AppliedConfig.HarnessConfig, "explicit --harness-config must switch harness")
	assert.Equal(t, "override-model", gen2.AppliedConfig.Model, "dropped explicit model from previous harness must fall back to project template override")
	require.NotNil(t, gen2.AppliedConfig.ThinkingLevel)
	assert.Equal(t, 70, *gen2.AppliedConfig.ThinkingLevel)
}
