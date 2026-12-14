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

package cmd

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerCreate_LifecycleFlagAndHelp(t *testing.T) {
	origName, origWebhook, origGitHub, origChat, origLifecycle := triggerName, triggerWebhookRef, triggerGitHubSource, triggerChatRef, triggerLifecycleSource
	origTypes, origWhere := triggerMatchTypes, triggerWhereRules
	origAgent, origMsg, origAction, origWake := triggerAgent, triggerMessage, triggerAction, triggerWake
	t.Cleanup(func() {
		triggerName, triggerWebhookRef, triggerGitHubSource, triggerChatRef, triggerLifecycleSource = origName, origWebhook, origGitHub, origChat, origLifecycle
		triggerMatchTypes, triggerWhereRules = origTypes, origWhere
		triggerAgent, triggerMessage, triggerAction, triggerWake = origAgent, origMsg, origAction, origWake
	})

	reset := func() {
		triggerName = "worker-stalled"
		triggerWebhookRef = ""
		triggerGitHubSource = false
		triggerChatRef = ""
		triggerLifecycleSource = false
		triggerMatchTypes = nil
		triggerWhereRules = nil
		triggerAction = "message"
		triggerAgent = "lead"
		triggerMessage = "Agent stalled"
		triggerWake = true
		createActionCollector.reset()
	}

	t.Run("help surfaces document agent_lifecycle and --lifecycle", func(t *testing.T) {
		assert.Contains(t, triggerCreateCmd.Long, "--lifecycle")
		assert.Contains(t, triggerCreateCmd.Long, "agent_lifecycle")
		assert.Contains(t, triggerListCmd.Flags().Lookup("source").Usage, "agent_lifecycle")
		assert.Contains(t, triggerEventListCmd.Flags().Lookup("source").Usage, "agent_lifecycle")
		assert.Contains(t, triggerValidateCmd.Flags().Lookup("source-kind").Usage, "agent_lifecycle")
		assert.Contains(t, triggerPresetListCmd.Long, "agent_lifecycle")
		assert.Contains(t, triggerPresetApplyCmd.Long, "agent_lifecycle.agent_stalled")
	})

	t.Run("--lifecycle requires --type", func(t *testing.T) {
		reset()
		triggerLifecycleSource = true
		_, err := buildCreateTriggerRequest()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--type is required when --lifecycle is set")
	})

	t.Run("--lifecycle is mutually exclusive with --webhook, --github, --chat", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			set  func()
		}{
			{"webhook", func() { triggerWebhookRef = "ep-1" }},
			{"github", func() { triggerGitHubSource = true }},
			{"chat", func() { triggerChatRef = "11111111-1111-4111-8111-111111111111" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reset()
				triggerLifecycleSource = true
				triggerMatchTypes = []string{"agent.stalled"}
				tc.set()
				_, err := buildCreateTriggerRequest()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "mutually exclusive")
			})
		}
	})

	t.Run("--lifecycle builds agent_lifecycle CreateTriggerRequest", func(t *testing.T) {
		reset()
		triggerLifecycleSource = true
		triggerMatchTypes = []string{"agent.stalled"}
		triggerWhereRules = []string{`event.attributes["stage"] == "stalled"`}
		req, err := buildCreateTriggerRequest()
		require.NoError(t, err)
		assert.Equal(t, "agent_lifecycle", req.Source.Kind)
		assert.Empty(t, req.Source.ID)
		require.NotNil(t, req.Match)
		assert.Equal(t, []string{"agent.stalled"}, req.Match.Types)
		require.Len(t, req.Match.Rules, 1)
		assert.Equal(t, "cel", req.Match.Rules[0].Dialect)
	})
}

func TestTriggerPresetCLI_ApplyAgentLifecyclePreset(t *testing.T) {
	resetTriggerPresetFlags(t)

	schema := hubclient.TriggerPreset{
		ID:          "agent_lifecycle.agent_stalled",
		Source:      "agent_lifecycle",
		Version:     1,
		Title:       "Agent Stalled",
		Description: "Fire when an agent stalls.",
		ActionKinds: []string{"message", "dispatch_agent"},
		Fields: []hubclient.TriggerPresetField{
			{Name: "agent_slug", Type: "string", Required: false},
			{Name: "label", Type: "string", Required: false},
		},
	}
	compiledResp := hubclient.CompiledTriggerPreset{
		Match: hubclient.CompiledTriggerMatch{
			Types: []string{"agent.stalled"},
			Rules: []hubclient.CompiledTriggerRule{{
				Dialect: "cel",
				Expr:    `event.attributes["stage"] == "stalled" && has(event.attributes.agent_slug) && event.attributes["agent_slug"] == "worker-1" && has(event.lists.labels) && "team=triggers" in event.lists.labels`,
			}},
		},
		Subject: hubclient.CompiledTriggerSubject{Mode: "reuse", Expr: "event.subject"},
		Form: hubclient.CompiledTriggerForm{
			Preset:  "agent_lifecycle.agent_stalled",
			Version: 1,
			Fields:  map[string]any{"agent_slug": "worker-1", "label": "team=triggers"},
		},
	}

	var seenCreate hubclient.CreateTriggerRequest
	withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
			_ = json.NewEncoder(w).Encode([]hubclient.TriggerPreset{schema})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
			_ = json.NewEncoder(w).Encode(compiledResp)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&seenCreate))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(hubclient.Trigger{
				ID:     "tr-lc-1",
				Name:   seenCreate.Name,
				Status: "active",
				Source: seenCreate.Source,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, hubsync.CredentialKindOAuth)

	triggerPresetApplyName = "worker-stalled"
	triggerPresetApplyFields = []string{"agent_slug=worker-1", "label=team=triggers"}
	triggerPresetApplyAction = "message"
	triggerPresetApplyAgent = "lead"
	triggerPresetApplyMessage = "Agent ${event.attributes.agent_slug?} stalled"
	triggerPresetApplyWake = true

	out := captureStdout(t, func() {
		require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{"agent_lifecycle.agent_stalled"}))
	})
	assert.Contains(t, out, "Trigger created: tr-lc-1")
	assert.Equal(t, "agent_lifecycle", seenCreate.Source.Kind)
	assert.Empty(t, seenCreate.Source.ID)
	require.NotNil(t, seenCreate.Match)
	assert.Equal(t, []string{"agent.stalled"}, seenCreate.Match.Types)
}
