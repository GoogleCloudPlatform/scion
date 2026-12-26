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
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func installMockMessagePolicyPresetServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	hc, err := hubclient.New(srv.URL, hubclient.WithBearerToken("test-token"))
	require.NoError(t, err)

	origClient := messagePolicyClientLoader
	origPresets := messagePolicyPresetsClientLoader
	origSysOne := messagePolicySystemOneLoader

	messagePolicyClientLoader = func(*cobra.Command) (hubclient.MessagePolicyService, error) {
		return hc.ProjectMessagePolicies("proj-1"), nil
	}
	messagePolicyPresetsClientLoader = func(*cobra.Command) (hubclient.MessagePolicyService, error) {
		return hc.ProjectMessagePolicies(""), nil
	}
	messagePolicySystemOneLoader = func(*cobra.Command) (hubclient.SystemOneService, string, error) {
		return hc.SystemOne(), "proj-1", nil
	}

	t.Cleanup(func() {
		messagePolicyClientLoader = origClient
		messagePolicyPresetsClientLoader = origPresets
		messagePolicySystemOneLoader = origSysOne
	})
}

func TestMessagePolicyCLI_PresetsAgentModeAllowed(t *testing.T) {
	assert.True(t, agentAllowed["message-policy.presets"], "message-policy.presets must be in agentAllowed")
	assert.False(t, agentAllowed["message-policy.create"], "message-policy.create must remain human-only")
}

func TestMessagePolicyCLI_PresetsListAndInspect(t *testing.T) {
	installMockMessagePolicyPresetServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/message-policy-presets" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.ListMessagePolicyPresetsResponse{
				Presets: messagepolicy.Presets(),
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	// List in text mode.
	out, err := runMessagePolicyCLI(t, "presets")
	require.NoError(t, err)
	assert.Contains(t, out, messagepolicy.PresetIDUseDecisionsForChoices)
	assert.Contains(t, out, "Use decisions for choices")
	assert.Contains(t, out, "enforce")
	assert.Contains(t, out, "required")

	// List in JSON mode.
	out, err = runMessagePolicyCLI(t, "presets", "--json")
	require.NoError(t, err)
	var listResp hubclient.ListMessagePolicyPresetsResponse
	require.NoError(t, json.Unmarshal([]byte(out), &listResp))
	require.NotEmpty(t, listResp.Presets)
	assert.Equal(t, messagepolicy.PresetIDUseDecisionsForChoices, listResp.Presets[0].ID)

	// Inspect one preset by ID (text).
	out, err = runMessagePolicyCLI(t, "presets", messagepolicy.PresetIDUseDecisionsForChoices)
	require.NoError(t, err)
	assert.Contains(t, out, "no_decisions_card")
	assert.Contains(t, out, "asks_choice")
	assert.Contains(t, out, "p_top >= 0.8 -> reject")

	// Inspect one preset by ID (JSON).
	out, err = runMessagePolicyCLI(t, "presets", messagepolicy.PresetIDUseDecisionsForChoices, "--json")
	require.NoError(t, err)
	var single messagepolicy.Preset
	require.NoError(t, json.Unmarshal([]byte(out), &single))
	assert.Equal(t, messagepolicy.PresetIDUseDecisionsForChoices, single.ID)

	// Unknown preset ID returns clear error listing available IDs.
	_, err = runMessagePolicyCLI(t, "presets", "does-not-exist")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown message policy preset")
	assert.Contains(t, err.Error(), messagepolicy.PresetIDUseDecisionsForChoices)
}

func TestMessagePolicyCLI_CreateFromPreset_AutoSelectsSingleInstance(t *testing.T) {
	var captured hubclient.CreateMessagePolicyRequest
	installMockMessagePolicyPresetServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/message-policy-presets":
			_ = json.NewEncoder(w).Encode(hubclient.ListMessagePolicyPresetsResponse{
				Presets: messagepolicy.Presets(),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/system-one/available-instances":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectSystemOneAvailableInstancesResponse{
				ProjectID: "proj-1",
				Instances: []hubclient.ProjectSystemOneAvailableInstanceSummary{
					{
						Name:                     "disabled-inst",
						Enabled:                  false,
						QuestionTypes:            []string{"binary"},
						DistributionCompleteness: map[string]string{"binary": "complete"},
					},
					{
						Name:                     "no-dist-inst",
						Enabled:                  true,
						QuestionTypes:            []string{"binary"},
						DistributionCompleteness: map[string]string{"binary": "none"},
					},
					{
						Name:                     "gemini-sole",
						Enabled:                  true,
						QuestionTypes:            []string{"binary", "choice"},
						DistributionCompleteness: map[string]string{"binary": "complete"},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/system-one/instances":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectSystemOneInstancesResponse{
				ProjectID: "proj-1",
				Instances: []string{"disabled-inst", "no-dist-inst", "gemini-sole"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/message-policies":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&captured))
			_ = json.NewEncoder(w).Encode(hubclient.MessagePolicyResponse{
				MessagePolicy: store.MessagePolicy{
					ID:       "pol-1",
					Name:     captured.Name,
					Mode:     captured.Mode,
					Enabled:  true,
					Scope:    captured.Scope,
					OnFailed: captured.OnFailed,
					Revision: 1,
				},
				Steps: captured.Steps,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, err := runMessagePolicyCLI(t, "create", "--preset", messagepolicy.PresetIDUseDecisionsForChoices)
	require.NoError(t, err)
	assert.Contains(t, out, `Using System One instance "gemini-sole"`)
	assert.Equal(t, messagepolicy.PresetIDUseDecisionsForChoices, captured.Name)
	assert.Equal(t, messagepolicy.ModeEnforce, captured.Mode)
	assert.Equal(t, []string{messagepolicy.SurfaceAgentToConversation, messagepolicy.SurfaceAgentToUser}, captured.Scope.Surfaces)
	assert.True(t, captured.Scope.Sender.AllAgents)
	require.Len(t, captured.Steps, 2)

	var env struct {
		Spec struct {
			Binding struct {
				Instance string `json:"instance"`
			} `json:"binding"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal(captured.Steps[1].SystemOne, &env))
	assert.Equal(t, "gemini-sole", env.Spec.Binding.Instance)
}

func TestMessagePolicyCLI_CreateFromPreset_OverridesAndExplicitInstance(t *testing.T) {
	var captured hubclient.CreateMessagePolicyRequest
	availableCalled := false
	installMockMessagePolicyPresetServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/message-policy-presets":
			_ = json.NewEncoder(w).Encode(hubclient.ListMessagePolicyPresetsResponse{
				Presets: messagepolicy.Presets(),
			})
		case r.URL.Path == "/api/v1/projects/proj-1/system-one/available-instances":
			availableCalled = true
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/message-policies":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&captured))
			_ = json.NewEncoder(w).Encode(hubclient.MessagePolicyResponse{
				MessagePolicy: store.MessagePolicy{
					ID:       "pol-2",
					Name:     captured.Name,
					Mode:     captured.Mode,
					Enabled:  true,
					Scope:    captured.Scope,
					OnFailed: captured.OnFailed,
					Revision: 1,
				},
				Steps: captured.Steps,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	_, err := runMessagePolicyCLI(t,
		"create", "custom-decisions",
		"--preset", messagepolicy.PresetIDUseDecisionsForChoices,
		"--system-one-instance", "explicit-inst",
		"--mode", "shadow",
		"--surface", "agent_to_user",
	)
	require.NoError(t, err)
	assert.False(t, availableCalled, "explicit --system-one-instance should not query available-instances")
	assert.Equal(t, "custom-decisions", captured.Name)
	assert.Equal(t, "shadow", captured.Mode)
	assert.Equal(t, []string{"agent_to_user"}, captured.Scope.Surfaces)

	var env struct {
		Spec struct {
			Binding struct {
				Instance string `json:"instance"`
			} `json:"binding"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal(captured.Steps[1].SystemOne, &env))
	assert.Equal(t, "explicit-inst", env.Spec.Binding.Instance)
}

func TestMessagePolicyCLI_CreateFromPreset_AmbiguousAndZeroInstances(t *testing.T) {
	// 2+ eligible instances -> clear error listing both candidates.
	installMockMessagePolicyPresetServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/message-policy-presets":
			_ = json.NewEncoder(w).Encode(hubclient.ListMessagePolicyPresetsResponse{Presets: messagepolicy.Presets()})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/system-one/available-instances":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectSystemOneAvailableInstancesResponse{
				ProjectID: "proj-1",
				Instances: []hubclient.ProjectSystemOneAvailableInstanceSummary{
					{Name: "inst-b", Enabled: true, QuestionTypes: []string{"binary"}, DistributionCompleteness: map[string]string{"binary": "complete"}},
					{Name: "inst-a", Enabled: true, QuestionTypes: []string{"binary"}, DistributionCompleteness: map[string]string{"binary": "complete"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/system-one/instances":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectSystemOneInstancesResponse{
				ProjectID: "proj-1",
				Instances: []string{"inst-a", "inst-b"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	_, err := runMessagePolicyCLI(t, "create", "--preset", messagepolicy.PresetIDUseDecisionsForChoices)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inst-a, inst-b")
	assert.Contains(t, err.Error(), "--system-one-instance")

	// 0 eligible instances -> clear setup error hinting scion project system-one add.
	installMockMessagePolicyPresetServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/message-policy-presets":
			_ = json.NewEncoder(w).Encode(hubclient.ListMessagePolicyPresetsResponse{Presets: messagepolicy.Presets()})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/system-one/available-instances":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectSystemOneAvailableInstancesResponse{ProjectID: "proj-1", Instances: nil})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/system-one/instances":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectSystemOneInstancesResponse{ProjectID: "proj-1", Instances: nil})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	_, err = runMessagePolicyCLI(t, "create", "--preset", messagepolicy.PresetIDUseDecisionsForChoices)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "scion project system-one add")

	// 404 (hub.system_one disabled) -> clear setup error.
	installMockMessagePolicyPresetServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/message-policy-presets" {
			_ = json.NewEncoder(w).Encode(hubclient.ListMessagePolicyPresetsResponse{Presets: messagepolicy.Presets()})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	_, err = runMessagePolicyCLI(t, "create", "--preset", messagepolicy.PresetIDUseDecisionsForChoices)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub.system_one")
}

func TestMessagePolicyCLI_CreateFromPreset_SenderAgentClearsAllAgents(t *testing.T) {
	var captured hubclient.CreateMessagePolicyRequest
	installMockMessagePolicyPresetServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/message-policy-presets":
			_ = json.NewEncoder(w).Encode(hubclient.ListMessagePolicyPresetsResponse{
				Presets: messagepolicy.Presets(),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/message-policies":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&captured))
			_ = json.NewEncoder(w).Encode(hubclient.MessagePolicyResponse{
				MessagePolicy: store.MessagePolicy{
					ID:       "pol-sender",
					Name:     captured.Name,
					Mode:     captured.Mode,
					Enabled:  true,
					Scope:    captured.Scope,
					OnFailed: captured.OnFailed,
					Revision: 1,
				},
				Steps: captured.Steps,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	_, err := runMessagePolicyCLI(t,
		"create",
		"--preset", messagepolicy.PresetIDUseDecisionsForChoices,
		"--system-one-instance", "explicit-inst",
		"--sender-agent", "agent-uuid-a",
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"agent-uuid-a"}, captured.Scope.Sender.AgentIDs)
	assert.False(t, captured.Scope.Sender.AllAgents, "explicit --sender-agent must clear preset all_agents")
}

func TestMessagePolicyCLI_CreateFromPreset_FlagValidation(t *testing.T) {
	_, err := runMessagePolicyCLI(t, "create", "p", "--system-one-instance", "inst-a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--system-one-instance requires --preset")

	_, err = runMessagePolicyCLI(t, "create", "--preset", messagepolicy.PresetIDUseDecisionsForChoices, "--rule", "true")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")

	_, err = runMessagePolicyCLI(t, "create", "--preset", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--preset must not be empty")

	_, err = runMessagePolicyCLI(t, "create", "--preset", messagepolicy.PresetIDUseDecisionsForChoices, "--sender-agent", "agent-uuid-a", "--all-agents")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--sender-agent and --all-agents are mutually exclusive")
}
