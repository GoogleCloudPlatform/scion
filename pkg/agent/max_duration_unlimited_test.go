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

package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A max_duration of "0" is how the hub and the web Edit page give an agent
// no duration limit (ptone/scion#3972). These tests pin the broker side of
// that: provisioning keeps "0" instead of filling in a default, and the
// start passes it to the container, where sciontool sets no timer for it
// (cmd/sciontool/commands maxDurationLimit).

// TestProvision_UnlimitedDurationBeatsDefaults: a "0" from the template is a
// set value, so neither the hub's agent defaults nor the broker's
// settings.yaml default replaces it. Max turns of 0 is likewise an explicit
// "no limit" (ptone/scion#5605; before, a template's 0 meant unset and got
// the default).
func TestProvision_UnlimitedDurationBeatsDefaults(t *testing.T) {
	const settingsYAML = `schema_version: "1"
default_harness_config: test-harness
default_max_turns: 10
default_max_duration: 10m
harness_configs:
  test-harness:
    harness: test-harness
`
	const templateJSON = `{
		"default_harness_config": "test-harness",
		"max_turns": 0,
		"max_duration": "0"
	}`

	for _, tc := range []struct {
		name string
		hub  *api.HubAgentDefaults
	}{
		{name: "hub default and settings default", hub: &api.HubAgentDefaults{MaxTurns: 50, MaxDuration: "50m"}},
		{name: "settings default only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectScionDir := hubDefaultsFixture(t, settingsYAML, templateJSON)
			ctx := context.Background()
			if tc.hub != nil {
				ctx = api.ContextWithHubAgentDefaults(ctx, tc.hub)
			}
			_, _, cfg, err := ProvisionAgent(ctx, "unlimited-agent", "limits-tpl", "", "test-harness",
				projectScionDir, "", "", "", "")
			require.NoError(t, err)
			require.NotNil(t, cfg)
			assert.Equal(t, "0", cfg.MaxDuration, "a duration of \"0\" (no limit) must not be replaced by a default")
			// A template's max_turns of 0 is an explicit "no limit"
			// (ptone/scion#5605): no default fills it.
			assert.Equal(t, api.IntPtr(0), cfg.MaxTurns, "max turns of 0 is no limit, so no default fills it")
		})
	}
}

// TestProvision_InlineUnlimitedCountBeatsTemplate: an inline max_turns of 0
// (the requester's Unlimited, as replayed from an agent's create inputs at
// reincarnation) overrides the template's limit, and neither default fills
// it (ptone/scion#5605). An inline value still beats the template, and an
// unset inline count leaves the template's value.
func TestProvision_InlineUnlimitedCountBeatsTemplate(t *testing.T) {
	const settingsYAML = `schema_version: "1"
default_harness_config: test-harness
default_max_turns: 10
default_max_model_calls: 11
harness_configs:
  test-harness:
    harness: test-harness
`
	const templateJSON = `{"default_harness_config": "test-harness", "max_turns": 5, "max_model_calls": 6}`
	ctx := api.ContextWithHubAgentDefaults(context.Background(), &api.HubAgentDefaults{MaxTurns: 50, MaxModelCalls: 51})
	for _, tc := range []struct {
		name      string
		inline    *api.ScionConfig
		wantTurns *int
		wantCalls *int
	}{
		{name: "inline unlimited", inline: &api.ScionConfig{MaxTurns: api.IntPtr(0), MaxModelCalls: api.IntPtr(0)}, wantTurns: api.IntPtr(0), wantCalls: api.IntPtr(0)},
		{name: "inline value", inline: &api.ScionConfig{MaxTurns: api.IntPtr(3)}, wantTurns: api.IntPtr(3), wantCalls: api.IntPtr(6)},
		{name: "inline unset", inline: &api.ScionConfig{}, wantTurns: api.IntPtr(5), wantCalls: api.IntPtr(6)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectScionDir := hubDefaultsFixture(t, settingsYAML, templateJSON)
			_, _, cfg, err := ProvisionAgent(ctx, "unlimited-count-agent", "limits-tpl", "", "test-harness",
				projectScionDir, "", "", "", "", tc.inline)
			require.NoError(t, err)
			require.NotNil(t, cfg)
			assert.Equal(t, tc.wantTurns, cfg.MaxTurns)
			assert.Equal(t, tc.wantCalls, cfg.MaxModelCalls)
		})
	}
}

// TestStart_UnlimitedDurationReachesContainerEnv: the start sends a
// max_duration of "0" to the container as SCION_MAX_DURATION=0 (so sciontool
// sees no limit), sends none for an unset duration, and sends no
// SCION_MAX_TURNS for max turns of 0.
func TestStart_UnlimitedDurationReachesContainerEnv(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agentJSON string
		want      string
		wantSet   bool
	}{
		{name: "no limit", agentJSON: `{"harness": "generic", "max_duration": "0", "max_turns": 0}`, want: "0", wantSet: true},
		{name: "unset", agentJSON: `{"harness": "generic"}`, wantSet: false},
		{name: "a limit", agentJSON: `{"harness": "generic", "max_duration": "2h"}`, want: "2h", wantSet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SCION_MAX_DURATION", "")
			tmpDir := t.TempDir()
			t.Chdir(tmpDir)
			t.Setenv("HOME", tmpDir)

			globalScionDir := filepath.Join(tmpDir, ".scion")
			hcDir := filepath.Join(globalScionDir, "harness-configs", "test-harness")
			require.NoError(t, os.MkdirAll(hcDir, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: gemini\nuser: scion\nimage: test-image:latest\n"), 0644))
			tplDir := filepath.Join(globalScionDir, "templates", "default")
			require.NoError(t, os.MkdirAll(tplDir, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config": "test-harness"}`), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: local\nprofiles:\n  local:\n    runtime: docker\n"), 0644))

			projectScionDir := filepath.Join(tmpDir, "project", ".scion")
			agentDir := filepath.Join(projectScionDir, "agents", "dur-test")
			require.NoError(t, os.MkdirAll(filepath.Join(agentDir, "home"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(tc.agentJSON), 0644))

			var capturedEnv []string
			mockRT := &runtime.MockRuntime{
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
				RunFunc: func(_ context.Context, config runtime.RunConfig) (string, error) {
					capturedEnv = config.Env
					return "mock-id", nil
				},
			}
			_, err := NewManager(mockRT).Start(context.Background(), api.StartOptions{
				Name: "dur-test", ProjectPath: projectScionDir, BrokerMode: true, NoAuth: true,
			})
			require.NoError(t, err)

			got, set := envValue(capturedEnv, "SCION_MAX_DURATION")
			assert.Equal(t, tc.wantSet, set, "SCION_MAX_DURATION present")
			assert.Equal(t, tc.want, got)
			_, turnsSet := envValue(capturedEnv, "SCION_MAX_TURNS")
			assert.False(t, turnsSet, "max turns of 0 sends no SCION_MAX_TURNS")
		})
	}
}

// TestStart_InvalidMaxDurationRefused verifies that the broker refuses to
// launch an agent whose resolved max_duration fails api.ParseDuration (e.g.,
// from a local template or stored scion-agent.json bypassing the hub) rather
// than dropping it to unlimited or starting a container that exits at init.
func TestStart_InvalidMaxDurationRefused(t *testing.T) {
	for _, bad := range []string{"1d", "90", "bogus", " 5m", "   ", "-5m"} {
		t.Run(bad, func(t *testing.T) {
			t.Setenv("SCION_MAX_DURATION", "")
			tmpDir := t.TempDir()
			t.Chdir(tmpDir)
			t.Setenv("HOME", tmpDir)

			globalScionDir := filepath.Join(tmpDir, ".scion")
			hcDir := filepath.Join(globalScionDir, "harness-configs", "test-harness")
			require.NoError(t, os.MkdirAll(hcDir, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: gemini\nuser: scion\nimage: test-image:latest\n"), 0644))
			tplDir := filepath.Join(globalScionDir, "templates", "default")
			require.NoError(t, os.MkdirAll(tplDir, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config": "test-harness"}`), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: local\nprofiles:\n  local:\n    runtime: docker\n"), 0644))

			projectScionDir := filepath.Join(tmpDir, "project", ".scion")
			agentDir := filepath.Join(projectScionDir, "agents", "dur-bad")
			require.NoError(t, os.MkdirAll(filepath.Join(agentDir, "home"), 0755))
			agentJSON := `{"harness": "generic", "max_duration": "` + bad + `"}`
			require.NoError(t, os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(agentJSON), 0644))

			ran := false
			mockRT := &runtime.MockRuntime{
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
				RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
					ran = true
					return "mock-id", nil
				},
			}
			info, err := NewManager(mockRT).Start(context.Background(), api.StartOptions{
				Name: "dur-bad", ProjectPath: projectScionDir, BrokerMode: true, NoAuth: true,
			})
			require.Error(t, err, "expected broker start to refuse invalid max_duration %q", bad)
			assert.ErrorIs(t, err, ErrInvalidMaxDuration)
			assert.Nil(t, info, "refused start must not return AgentInfo")
			assert.False(t, ran, "runtime.Run must not be called for invalid max_duration %q", bad)
			assert.Contains(t, err.Error(), "max_duration")
		})
	}
}

// TestStart_InvalidMaxDurationFromTemplateAndHubDefault verifies that an
// invalid max_duration sourced from a template ("1d") or a stored hub
// default_max_duration ("-5m") is refused with ErrInvalidMaxDuration before
// runtime.Run is called.
func TestStart_InvalidMaxDurationFromTemplateAndHubDefault(t *testing.T) {
	t.Run("template max_duration 1d", func(t *testing.T) {
		t.Setenv("SCION_MAX_DURATION", "")
		tmpDir := t.TempDir()
		t.Chdir(tmpDir)
		t.Setenv("HOME", tmpDir)

		globalScionDir := filepath.Join(tmpDir, ".scion")
		hcDir := filepath.Join(globalScionDir, "harness-configs", "test-harness")
		require.NoError(t, os.MkdirAll(hcDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: gemini\nuser: scion\nimage: test-image:latest\n"), 0644))
		tplDir := filepath.Join(globalScionDir, "templates", "bad-dur-tpl")
		require.NoError(t, os.MkdirAll(tplDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config": "test-harness", "max_duration": "1d"}`), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: local\nprofiles:\n  local:\n    runtime: docker\n"), 0644))

		projectScionDir := filepath.Join(tmpDir, "project", ".scion")
		require.NoError(t, os.MkdirAll(projectScionDir, 0755))

		ran := false
		mockRT := &runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				ran = true
				return "mock-id", nil
			},
		}
		info, err := NewManager(mockRT).Start(context.Background(), api.StartOptions{
			Name: "tpl-bad", Template: "bad-dur-tpl", ProjectPath: projectScionDir, BrokerMode: true, NoAuth: true,
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrInvalidMaxDuration)
		assert.Nil(t, info)
		assert.False(t, ran, "runtime.Run must not be called")
	})

	t.Run("hub default_max_duration -5m", func(t *testing.T) {
		t.Setenv("SCION_MAX_DURATION", "")
		tmpDir := t.TempDir()
		t.Chdir(tmpDir)
		t.Setenv("HOME", tmpDir)

		globalScionDir := filepath.Join(tmpDir, ".scion")
		hcDir := filepath.Join(globalScionDir, "harness-configs", "test-harness")
		require.NoError(t, os.MkdirAll(hcDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: gemini\nuser: scion\nimage: test-image:latest\n"), 0644))
		tplDir := filepath.Join(globalScionDir, "templates", "default")
		require.NoError(t, os.MkdirAll(tplDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config": "test-harness"}`), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: local\nprofiles:\n  local:\n    runtime: docker\n"), 0644))

		projectScionDir := filepath.Join(tmpDir, "project", ".scion")
		agentDir := filepath.Join(projectScionDir, "agents", "hub-def-bad")
		require.NoError(t, os.MkdirAll(filepath.Join(agentDir, "home"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(`{"harness": "generic"}`), 0644))

		ran := false
		mockRT := &runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				ran = true
				return "mock-id", nil
			},
		}
		ctx := api.ContextWithHubAgentDefaults(context.Background(), &api.HubAgentDefaults{MaxDuration: "-5m"})
		info, err := NewManager(mockRT).Start(ctx, api.StartOptions{
			Name: "hub-def-bad", ProjectPath: projectScionDir, BrokerMode: true, NoAuth: true,
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrInvalidMaxDuration)
		assert.Nil(t, info)
		assert.False(t, ran, "runtime.Run must not be called")
	})
}
