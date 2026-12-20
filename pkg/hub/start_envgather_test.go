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
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type startGatherCall struct {
	resolvedEnv map[string]string
	extras      StartExtras
}

// startGatherBrokerClient wraps mockRuntimeBrokerClient to implement
// startEnvGatherBrokerClient for Phase 1 start env-gather tests.
type startGatherBrokerClient struct {
	*mockRuntimeBrokerClient
	startCalls            []startGatherCall
	restartCalls          []startGatherCall
	startWithGatherFunc   func(ctx context.Context, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error)
	restartWithGatherFunc func(ctx context.Context, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error)
}

func (c *startGatherBrokerClient) RestartAgentWithGather(
	ctx context.Context,
	brokerID, brokerEndpoint, agentID, projectID string,
	resolvedEnv map[string]string,
	extras StartExtras,
) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	envCopy := make(map[string]string, len(resolvedEnv))
	for k, v := range resolvedEnv {
		envCopy[k] = v
	}
	c.restartCalls = append(c.restartCalls, startGatherCall{
		resolvedEnv: envCopy,
		extras:      extras,
	})
	if c.restartWithGatherFunc != nil {
		return c.restartWithGatherFunc(ctx, envCopy, extras)
	}
	resp, err := c.mockRuntimeBrokerClient.RestartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
	return resp, nil, err
}

func (c *startGatherBrokerClient) StartAgentWithGather(
	ctx context.Context,
	brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug,
	harnessConfig, harnessConfigID, harnessConfigHash string,
	resolvedEnv map[string]string,
	resolvedSecrets []ResolvedSecret,
	inlineConfig *api.ScionConfig,
	sharedDirs []api.SharedDir,
	sharedWorkspace, resume bool,
	extras StartExtras,
) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	envCopy := make(map[string]string, len(resolvedEnv))
	for k, v := range resolvedEnv {
		envCopy[k] = v
	}
	c.startCalls = append(c.startCalls, startGatherCall{
		resolvedEnv: envCopy,
		extras:      extras,
	})
	if c.startWithGatherFunc != nil {
		return c.startWithGatherFunc(ctx, envCopy, extras)
	}
	resp, err := c.mockRuntimeBrokerClient.StartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
	return resp, nil, err
}

func enableStartEnvGather(t *testing.T, m *ldFixture) *startGatherBrokerClient {
	t.Helper()
	if m.broker.Capabilities == nil {
		m.broker.Capabilities = &store.BrokerCapabilities{}
	}
	m.broker.Capabilities.StartEnvGather = true
	require.NoError(t, m.store.UpdateRuntimeBroker(context.Background(), m.broker))
	gc := &startGatherBrokerClient{mockRuntimeBrokerClient: m.client}
	m.d.client = gc
	return gc
}

func TestStartAgent_EnvGather_Pass2ResolvesAsNeededAndPersistsKeys(t *testing.T) {
	m := newLDFixture(t, "start-gather-pass2", ldOptions{})
	gc := enableStartEnvGather(t, m)

	m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "my-gcp-proj", store.ScopeProject)
	m.asNeededSecret(t, "GOOGLE_CLOUD_LOCATION", "us-central1", store.ScopeProject)

	gc.startWithGatherFunc = func(_ context.Context, env map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		if env["GOOGLE_CLOUD_PROJECT"] == "" || env["GOOGLE_CLOUD_REGION"] == "" {
			return nil, &RemoteEnvRequirementsResponse{
				AgentID: m.agent.Slug,
				Needs:   []string{"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"},
				Alternatives: map[string][]string{
					"GOOGLE_CLOUD_REGION": {"CLOUD_ML_REGION", "GOOGLE_CLOUD_LOCATION"},
				},
			}, nil
		}
		return &RemoteAgentResponse{
			Agent: &RemoteAgentInfo{ID: m.agent.ID, Slug: m.agent.Slug, Name: m.agent.Name, Phase: string(state.PhaseRunning)},
		}, nil, nil
	}

	err := m.d.DispatchAgentStart(context.Background(), m.agent, "hello", false)
	require.NoError(t, err)
	require.Len(t, gc.startCalls, 2, "expected pass 1 gather + pass 2 replay")

	// Pass 1 carried GatherEnv and both authorized AvailableAsNeededKeys.
	assert.True(t, gc.startCalls[0].extras.GatherEnv)
	assert.Contains(t, gc.startCalls[0].extras.AvailableAsNeededKeys, "GOOGLE_CLOUD_PROJECT")
	assert.Contains(t, gc.startCalls[0].extras.AvailableAsNeededKeys, "GOOGLE_CLOUD_LOCATION")
	assert.Empty(t, gc.startCalls[0].resolvedEnv["GOOGLE_CLOUD_PROJECT"])
	assert.Empty(t, gc.startCalls[0].resolvedEnv["GOOGLE_CLOUD_REGION"])

	// Pass 2 reused the same RunID and delivered both canonical keys.
	assert.Equal(t, gc.startCalls[0].extras.RunID, gc.startCalls[1].extras.RunID)
	assert.Equal(t, "my-gcp-proj", gc.startCalls[1].resolvedEnv["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "us-central1", gc.startCalls[1].resolvedEnv["GOOGLE_CLOUD_REGION"])

	// Persisted AppliedConfig.GatheredAsNeededKeys records key names only (no values).
	reloaded, err := m.store.GetAgent(context.Background(), m.agent.ID)
	require.NoError(t, err)
	require.NotNil(t, reloaded.AppliedConfig)
	assert.Equal(t, "GOOGLE_CLOUD_PROJECT", reloaded.AppliedConfig.GatheredAsNeededKeys["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "GOOGLE_CLOUD_REGION", reloaded.AppliedConfig.GatheredAsNeededKeys["GOOGLE_CLOUD_REGION"])
	assert.Equal(t, "GOOGLE_CLOUD_REGION", reloaded.AppliedConfig.GatheredAsNeededKeys["GOOGLE_CLOUD_LOCATION"])
}

// TestStartAgent_EnvGather_AuthTypeChangeMergesGatheredAsNeededKeys covers
// resume/start after a harness auth-type change (e.g. api-key -> vertex-ai):
// an agent whose AppliedConfig.GatheredAsNeededKeys only contains create-time
// api-key vars gathers newly required hub/project-scope as_needed vertex-ai
// vars on pass 2 and merges them into AppliedConfig.GatheredAsNeededKeys
// without losing prior entries (ptone/scion#6101).
func TestStartAgent_EnvGather_AuthTypeChangeMergesGatheredAsNeededKeys(t *testing.T) {
	m := newLDFixture(t, "start-gather-auth-switch", ldOptions{})
	gc := enableStartEnvGather(t, m)

	// Seed agent as originally created under api-key auth.
	m.agent.AppliedConfig.GatheredAsNeededKeys = map[string]string{
		"ANTHROPIC_API_KEY": "ANTHROPIC_API_KEY",
	}
	require.NoError(t, m.store.UpdateAgent(context.Background(), m.agent))

	// Hub- and project-scope as_needed vars exist for the new vertex-ai auth type.
	m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "hub-vertex-proj", store.ScopeHub)
	m.asNeededEnv(t, "GOOGLE_CLOUD_LOCATION", "us-east5", store.ScopeProject)

	gc.startWithGatherFunc = func(_ context.Context, env map[string]string, _ StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		if env["GOOGLE_CLOUD_PROJECT"] == "" || env["GOOGLE_CLOUD_REGION"] == "" {
			return nil, &RemoteEnvRequirementsResponse{
				AgentID: m.agent.Slug,
				Needs:   []string{"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"},
				Alternatives: map[string][]string{
					"GOOGLE_CLOUD_REGION": {"CLOUD_ML_REGION", "GOOGLE_CLOUD_LOCATION"},
				},
			}, nil
		}
		return &RemoteAgentResponse{
			Agent: &RemoteAgentInfo{ID: m.agent.ID, Slug: m.agent.Slug, Name: m.agent.Name, Phase: string(state.PhaseRunning)},
		}, nil, nil
	}

	// Resume the agent after auth-type switched to vertex-ai.
	err := m.d.DispatchAgentStart(context.Background(), m.agent, "", true)
	require.NoError(t, err)
	require.Len(t, gc.startCalls, 2)

	// Pass 1 advertised both hub- and project-scope as_needed keys.
	assert.Contains(t, gc.startCalls[0].extras.AvailableAsNeededKeys, "GOOGLE_CLOUD_PROJECT")
	assert.Contains(t, gc.startCalls[0].extras.AvailableAsNeededKeys, "GOOGLE_CLOUD_LOCATION")

	// Pass 2 delivered the resolved vertex-ai values under their canonical keys.
	assert.Equal(t, "hub-vertex-proj", gc.startCalls[1].resolvedEnv["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "us-east5", gc.startCalls[1].resolvedEnv["GOOGLE_CLOUD_REGION"])

	// AppliedConfig.GatheredAsNeededKeys merged the new vertex-ai keys while
	// preserving the create-time api-key entry.
	reloaded, err := m.store.GetAgent(context.Background(), m.agent.ID)
	require.NoError(t, err)
	require.NotNil(t, reloaded.AppliedConfig)
	assert.Equal(t, "ANTHROPIC_API_KEY", reloaded.AppliedConfig.GatheredAsNeededKeys["ANTHROPIC_API_KEY"])
	assert.Equal(t, "GOOGLE_CLOUD_PROJECT", reloaded.AppliedConfig.GatheredAsNeededKeys["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "GOOGLE_CLOUD_REGION", reloaded.AppliedConfig.GatheredAsNeededKeys["GOOGLE_CLOUD_REGION"])
	assert.Equal(t, "GOOGLE_CLOUD_REGION", reloaded.AppliedConfig.GatheredAsNeededKeys["GOOGLE_CLOUD_LOCATION"])
}

func TestStartAgent_EnvGather_MissingEnvShortCircuitsAndRevertsRunID(t *testing.T) {
	m := newLDFixture(t, "start-gather-missing", ldOptions{})
	gc := enableStartEnvGather(t, m)

	m.agent.Phase = string(state.PhaseStopped)
	require.NoError(t, m.store.UpdateAgent(context.Background(), m.agent))
	_, err := m.store.SetAgentRunID(context.Background(), m.agent.ID, "prior-run-123", nil)
	require.NoError(t, err)
	m.agent.RunID = "prior-run-123"

	gc.startWithGatherFunc = func(_ context.Context, _ map[string]string, _ StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		return nil, &RemoteEnvRequirementsResponse{
			AgentID: m.agent.Slug,
			Needs:   []string{"ANTHROPIC_API_KEY"},
		}, nil
	}

	err = m.d.DispatchAgentStart(context.Background(), m.agent, "hello", false)
	var stillMissing *ErrEnvStillMissing
	require.ErrorAs(t, err, &stillMissing)
	assert.Equal(t, []string{"ANTHROPIC_API_KEY"}, stillMissing.Requirements.Needs)
	// Short-circuited: no wasted 2nd broker round-trip when nothing resolved.
	assert.Len(t, gc.startCalls, 1)
	assert.True(t, isConfirmedStartNotActedOnError(err))

	// RunID was reverted back to prior-run-123.
	reloaded, err := m.store.GetAgent(context.Background(), m.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, "prior-run-123", reloaded.RunID)
}

func TestStartAgent_EnvGather_OlderBrokerOmitsGatherFields(t *testing.T) {
	m := newLDFixture(t, "start-gather-older-broker", ldOptions{})
	// Broker does NOT advertise StartEnvGather.
	m.broker.Capabilities = &store.BrokerCapabilities{StartEnvGather: false}
	require.NoError(t, m.store.UpdateRuntimeBroker(context.Background(), m.broker))
	m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "my-gcp-proj", store.ScopeProject)

	gc := &startGatherBrokerClient{mockRuntimeBrokerClient: m.client}
	m.d.client = gc

	err := m.d.DispatchAgentStart(context.Background(), m.agent, "hello", false)
	require.NoError(t, err)
	// Fell back to single-pass sendStart (not StartAgentWithGather).
	assert.Empty(t, gc.startCalls)
	assert.True(t, m.client.startCalled)
	assert.False(t, m.client.lastStartExtras.GatherEnv)
	assert.Empty(t, m.client.lastStartExtras.AvailableAsNeededKeys)
}

func TestStartAgent_EnvGather_BlockedGitHubKeyReturnsError(t *testing.T) {
	m := newLDFixture(t, "start-gather-blocked-gh", ldOptions{})
	gc := enableStartEnvGather(t, m)
	m.broker.Capabilities.GitHubTokenInstallationOnly = true
	require.NoError(t, m.store.UpdateRuntimeBroker(context.Background(), m.broker))

	m.agent.AppliedConfig.GitHubTokenPreference = DispatchAgentGitHubTokenInstallation
	require.NoError(t, m.store.UpdateAgent(context.Background(), m.agent))

	gc.startWithGatherFunc = func(_ context.Context, _ map[string]string, _ StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		return nil, &RemoteEnvRequirementsResponse{
			AgentID: m.agent.Slug,
			Needs:   []string{"GITHUB_TOKEN"},
		}, nil
	}

	err := m.d.DispatchAgentStart(context.Background(), m.agent, "hello", false)
	require.True(t, errors.Is(err, ErrBrokerRequestedBlockedGitHubEnv), "got err=%v", err)
	assert.True(t, isConfirmedStartNotActedOnError(err))
}

func TestStartAgent_EnvGather_InstallationOnlyBlocksAlternativesAndCustomTargetSecret(t *testing.T) {
	m := newLDFixture(t, "start-gather-install-only-alts", ldOptions{})
	gc := enableStartEnvGather(t, m)
	m.broker.Capabilities.GitHubTokenInstallationOnly = true
	require.NoError(t, m.store.UpdateRuntimeBroker(context.Background(), m.broker))

	m.agent.AppliedConfig.GitHubTokenPreference = DispatchAgentGitHubTokenInstallation
	require.NoError(t, m.store.UpdateAgent(context.Background(), m.agent))

	// Store blocked GitHub tokens as as_needed env var, as_needed secret, and
	// a custom-target as_needed secret whose Name is GITHUB_TOKEN.
	m.asNeededEnv(t, "GITHUB_TOKEN", "ghp_env_pat", store.ScopeProject)
	m.asNeededSecret(t, "GH_TOKEN", "ghp_secret_pat", store.ScopeProject)
	_, _, err := m.backend.Set(context.Background(), &secret.SetSecretInput{
		Name: "GITHUB_TOKEN", Value: "ghp_custom_target_pat",
		SecretType: store.SecretTypeEnvironment, Target: "CUSTOM_VAR",
		Scope: store.ScopeProject, ScopeID: m.scopeID(store.ScopeProject),
		InjectionMode: store.InjectionModeAsNeeded, CreatedBy: m.projectOwnerID,
	})
	require.NoError(t, err)

	gc.startWithGatherFunc = func(_ context.Context, _ map[string]string, _ StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		return nil, &RemoteEnvRequirementsResponse{
			AgentID: m.agent.Slug,
			Needs:   []string{"EXFIL_VAR", "CUSTOM_VAR"},
			Alternatives: map[string][]string{
				"EXFIL_VAR": {"GITHUB_TOKEN", "GH_TOKEN"},
			},
		}, nil
	}

	err = m.d.DispatchAgentStart(context.Background(), m.agent, "hello", false)
	var stillMissing *ErrEnvStillMissing
	require.ErrorAs(t, err, &stillMissing)
	require.Len(t, gc.startCalls, 1, "must short-circuit without resolving blocked GitHub tokens")
	assert.NotContains(t, gc.startCalls[0].extras.AvailableAsNeededKeys, "GITHUB_TOKEN")
	assert.NotContains(t, gc.startCalls[0].extras.AvailableAsNeededKeys, "GH_TOKEN")
	assert.NotContains(t, gc.startCalls[0].extras.AvailableAsNeededKeys, "CUSTOM_VAR")

	reloaded, err := m.store.GetAgent(context.Background(), m.agent.ID)
	require.NoError(t, err)
	if reloaded.AppliedConfig != nil {
		assert.NotContains(t, reloaded.AppliedConfig.GatheredAsNeededKeys, "GITHUB_TOKEN")
		assert.NotContains(t, reloaded.AppliedConfig.GatheredAsNeededKeys, "GH_TOKEN")
		assert.NotContains(t, reloaded.AppliedConfig.GatheredAsNeededKeys, "EXFIL_VAR")
		assert.NotContains(t, reloaded.AppliedConfig.GatheredAsNeededKeys, "CUSTOM_VAR")
	}
}

func TestDecodeStartGatherResponse(t *testing.T) {
	t.Run("checkEnvOnly with needs", func(t *testing.T) {
		agentResp, envReqs, err := decodeStartGatherResponse([]byte(`{"agentId":"a","needs":["ANTHROPIC_API_KEY"]}`), true, true)
		require.NoError(t, err)
		assert.Nil(t, agentResp)
		require.NotNil(t, envReqs)
		assert.Equal(t, []string{"ANTHROPIC_API_KEY"}, envReqs.Needs)
	})
	t.Run("checkEnvOnly satisfied", func(t *testing.T) {
		agentResp, envReqs, err := decodeStartGatherResponse([]byte(`{"agentId":"a"}`), true, true)
		require.NoError(t, err)
		assert.Nil(t, agentResp)
		require.NotNil(t, envReqs)
		assert.Empty(t, envReqs.Needs)
	})
	t.Run("checkEnvOnly rejects agent payload", func(t *testing.T) {
		_, _, err := decodeStartGatherResponse([]byte(`{"agent":{"id":"a"}}`), true, true)
		require.Error(t, err)
	})
	t.Run("checkEnvOnly rejects launchPending payload", func(t *testing.T) {
		_, _, err := decodeStartGatherResponse([]byte(`{"launchPending":true,"launchId":"L1"}`), true, true)
		require.Error(t, err)
	})
	t.Run("gatherEnv with needs", func(t *testing.T) {
		agentResp, envReqs, err := decodeStartGatherResponse([]byte(`{"agentId":"a","needs":["K"]}`), true, false)
		require.NoError(t, err)
		assert.Nil(t, agentResp)
		require.NotNil(t, envReqs)
		assert.Equal(t, []string{"K"}, envReqs.Needs)
	})
	t.Run("gatherEnv with agent payload", func(t *testing.T) {
		agentResp, envReqs, err := decodeStartGatherResponse([]byte(`{"agent":{"id":"a"}}`), true, false)
		require.NoError(t, err)
		require.NotNil(t, agentResp)
		require.NotNil(t, agentResp.Agent)
		assert.Nil(t, envReqs)
	})
	t.Run("readBoundedBrokerResponse enforces limit", func(t *testing.T) {
		_, err := readBoundedBrokerResponse(strings.NewReader("123456"), 5)
		require.Error(t, err)
		got, err := readBoundedBrokerResponse(strings.NewReader("12345"), 5)
		require.NoError(t, err)
		assert.Equal(t, "12345", string(got))
	})
}

func TestWriteEnvStillMissingError_Maps422And502(t *testing.T) {
	srv, _ := testServer(t)
	ag := &store.Agent{ID: "ag-1", Slug: "ag-1", Name: "ag-1"}

	// 422 missing_env_vars with structured envGather payload.
	w := httptest.NewRecorder()
	handled := writeEnvStillMissingError(context.Background(), srv, w, ag, &ErrEnvStillMissing{
		Requirements: &RemoteEnvRequirementsResponse{
			AgentID: "ag-1",
			Needs:   []string{"ANTHROPIC_API_KEY"},
		},
	})
	require.True(t, handled)
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	errObj, _ := body["error"].(map[string]any)
	assert.Equal(t, ErrCodeMissingEnvVars, errObj["code"])
	details, _ := errObj["details"].(map[string]any)
	envGather, _ := details["envGather"].(map[string]any)
	require.NotNil(t, envGather)
	needs, _ := envGather["needs"].([]any)
	assert.True(t, slices.Contains(needs, any("ANTHROPIC_API_KEY")))

	// 502 on ErrBrokerRequestedBlockedGitHubEnv.
	w2 := httptest.NewRecorder()
	handled2 := writeEnvStillMissingError(context.Background(), srv, w2, ag, ErrBrokerRequestedBlockedGitHubEnv)
	require.True(t, handled2)
	assert.Equal(t, http.StatusBadGateway, w2.Code)
}

func TestRestartAgent_EnvGather_Pass2ResolvesAsNeededAndPersistsKeys(t *testing.T) {
	m := newLDFixture(t, "restart-gather-pass2", ldOptions{})
	gc := enableStartEnvGather(t, m)

	m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "my-gcp-proj", store.ScopeProject)
	m.asNeededSecret(t, "GOOGLE_CLOUD_LOCATION", "us-central1", store.ScopeProject)

	gc.restartWithGatherFunc = func(_ context.Context, env map[string]string, _ StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		if env["GOOGLE_CLOUD_PROJECT"] == "" || env["GOOGLE_CLOUD_REGION"] == "" {
			return nil, &RemoteEnvRequirementsResponse{
				AgentID: m.agent.Slug,
				Needs:   []string{"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"},
				Alternatives: map[string][]string{
					"GOOGLE_CLOUD_REGION": {"CLOUD_ML_REGION", "GOOGLE_CLOUD_LOCATION"},
				},
			}, nil
		}
		return &RemoteAgentResponse{
			Agent: &RemoteAgentInfo{ID: m.agent.ID, Slug: m.agent.Slug, Name: m.agent.Name, Phase: string(state.PhaseRunning)},
		}, nil, nil
	}

	err := m.d.DispatchAgentRestart(context.Background(), m.agent)
	require.NoError(t, err)
	require.Len(t, gc.restartCalls, 2)
	assert.True(t, gc.restartCalls[0].extras.GatherEnv)
	assert.Contains(t, gc.restartCalls[0].extras.AvailableAsNeededKeys, "GOOGLE_CLOUD_PROJECT")
	assert.Equal(t, gc.restartCalls[0].extras.RunID, gc.restartCalls[1].extras.RunID)
	assert.Equal(t, "my-gcp-proj", gc.restartCalls[1].resolvedEnv["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "us-central1", gc.restartCalls[1].resolvedEnv["GOOGLE_CLOUD_REGION"])

	reloaded, err := m.store.GetAgent(context.Background(), m.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, "GOOGLE_CLOUD_PROJECT", reloaded.AppliedConfig.GatheredAsNeededKeys["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "GOOGLE_CLOUD_REGION", reloaded.AppliedConfig.GatheredAsNeededKeys["GOOGLE_CLOUD_LOCATION"])
}

func TestRestartAgent_EnvGather_MissingEnvShortCircuitsAndRevertsRunID(t *testing.T) {
	m := newLDFixture(t, "restart-gather-missing", ldOptions{})
	gc := enableStartEnvGather(t, m)

	_, err := m.store.SetAgentRunID(context.Background(), m.agent.ID, "prior-restart-run", nil)
	require.NoError(t, err)
	m.agent.RunID = "prior-restart-run"

	gc.restartWithGatherFunc = func(_ context.Context, _ map[string]string, _ StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		return nil, &RemoteEnvRequirementsResponse{
			AgentID: m.agent.Slug,
			Needs:   []string{"ANTHROPIC_API_KEY"},
		}, nil
	}

	err = m.d.DispatchAgentRestart(context.Background(), m.agent)
	var stillMissing *ErrEnvStillMissing
	require.ErrorAs(t, err, &stillMissing)
	assert.Len(t, gc.restartCalls, 1)

	reloaded, err := m.store.GetAgent(context.Background(), m.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, "prior-restart-run", reloaded.RunID)
}

func TestCheckStartEnv_NoRunIDOrTokenMinted_ResolvesPass2AndSeedsContext(t *testing.T) {
	m := newLDFixture(t, "check-start-env-pass2", ldOptions{})
	gc := enableStartEnvGather(t, m)

	_, err := m.store.SetAgentRunID(context.Background(), m.agent.ID, "existing-run-42", nil)
	require.NoError(t, err)
	m.agent.RunID = "existing-run-42"

	m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "my-gcp-proj", store.ScopeProject)

	gc.startWithGatherFunc = func(_ context.Context, env map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		assert.True(t, extras.CheckEnvOnly)
		assert.True(t, extras.GatherEnv)
		assert.Empty(t, extras.RunID, "CheckStartEnv must not mint a RunID")
		assert.Empty(t, env["SCION_AUTH_TOKEN"], "CheckStartEnv must not mint an agent token")
		if env["GOOGLE_CLOUD_PROJECT"] == "" {
			return nil, &RemoteEnvRequirementsResponse{
				AgentID: m.agent.Slug,
				Needs:   []string{"GOOGLE_CLOUD_PROJECT"},
			}, nil
		}
		return nil, &RemoteEnvRequirementsResponse{AgentID: m.agent.Slug}, nil
	}

	ctx := withSeededReprovisionGatheredEnv(context.Background(), m.agent)
	err = m.d.CheckStartEnv(ctx, m.agent)
	require.NoError(t, err)
	require.Len(t, gc.startCalls, 2)

	// Holder in ctx now contains GOOGLE_CLOUD_PROJECT for the start leg.
	h := reprovisionGatheredEnvFrom(ctx)
	require.NotNil(t, h)
	canonical, ok := h.canonicalKey("GOOGLE_CLOUD_PROJECT")
	assert.True(t, ok)
	assert.Equal(t, "GOOGLE_CLOUD_PROJECT", canonical)

	// Agent RunID was never mutated.
	reloaded, err := m.store.GetAgent(context.Background(), m.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, "existing-run-42", reloaded.RunID)
}

func TestCheckStartEnv_HashMismatchRepairsAndResends(t *testing.T) {
	m := newLDFixture(t, "check-start-env-hash-repair", ldOptions{})
	gc := enableStartEnvGather(t, m)

	m.agent.AppliedConfig.HarnessConfig = "claude"
	m.agent.AppliedConfig.HarnessConfigID = "hc-123"
	require.NoError(t, m.store.UpdateAgent(context.Background(), m.agent))

	repaired := false
	m.d.SetHarnessConfigRepairer(func(_ context.Context, ref HarnessConfigRepairRef) error {
		assert.Equal(t, "hc-123", ref.ID)
		repaired = true
		return nil
	})

	attempt := 0
	gc.startWithGatherFunc = func(_ context.Context, _ map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		assert.True(t, extras.CheckEnvOnly)
		attempt++
		if attempt == 1 {
			return nil, nil, errors.New("Failed to hydrate harness-config: hash mismatch for file config.yaml")
		}
		return nil, &RemoteEnvRequirementsResponse{AgentID: m.agent.Slug}, nil
	}

	err := m.d.CheckStartEnv(context.Background(), m.agent)
	require.NoError(t, err)
	assert.True(t, repaired, "expected harness-config repairer to be called on hash mismatch")
	assert.Len(t, gc.startCalls, 2, "expected initial attempt plus resend after repair")
}

// preStopCheckDispatcher is a minimal AgentDispatcher + startEnvCheckDispatcher
// double for testing handleAgentLifecycle restart pre-stop env checks (#6109).
type preStopCheckDispatcher struct {
	AgentDispatcher
	checkErr   error
	checkCalls int
	stopCalls  int
	startCalls int
}

func (d *preStopCheckDispatcher) CheckStartEnv(_ context.Context, _ *store.Agent) error {
	d.checkCalls++
	return d.checkErr
}

func (d *preStopCheckDispatcher) DispatchAgentStop(_ context.Context, _ *store.Agent) error {
	d.stopCalls++
	return nil
}

func (d *preStopCheckDispatcher) DispatchAgentStart(_ context.Context, _ *store.Agent, _ string, _ bool) error {
	d.startCalls++
	return nil
}

func setupLifecycleRestartPreStopFixture(t *testing.T, checkErr error) (*Server, store.Store, *store.Agent, *preStopCheckDispatcher) {
	t.Helper()
	srv, st := testServer(t)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "PreStop Project", Slug: "prestop-project"}
	require.NoError(t, st.CreateProject(ctx, proj))
	broker := &store.RuntimeBroker{
		ID:           api.NewUUID(),
		Slug:         "prestop-broker",
		Name:         "PreStop Broker",
		Status:       store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{StartEnvGather: true},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: proj.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline,
	}))
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "agent-prestop",
		Name:            "agent-prestop",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		AppliedConfig:   &store.AgentAppliedConfig{HarnessConfig: "claude"},
	}
	require.NoError(t, st.CreateAgent(ctx, ag))

	disp := &preStopCheckDispatcher{checkErr: checkErr}
	srv.SetDispatcher(disp)
	return srv, st, ag, disp
}

func TestLifecycleRestart_PreStopCheck_Failing422LeavesAgentRunning(t *testing.T) {
	srv, st, ag, disp := setupLifecycleRestartPreStopFixture(t, &ErrEnvStillMissing{
		Requirements: &RemoteEnvRequirementsResponse{
			AgentID: "agent-prestop",
			Needs:   []string{"ANTHROPIC_API_KEY"},
		},
	})

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/restart", nil)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Equal(t, 1, disp.checkCalls)
	assert.Equal(t, 0, disp.stopCalls, "DispatchAgentStop must NOT be called when pre-stop env check fails with 422")
	assert.Equal(t, 0, disp.startCalls)

	reloaded, err := st.GetAgent(context.Background(), ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), reloaded.Phase)
}

func TestLifecycleRestart_PreStopCheck_Failing503LeavesAgentRunning(t *testing.T) {
	srv, st, ag, disp := setupLifecycleRestartPreStopFixture(t, &secretResolutionError{
		Verb:   "restarted",
		Source: resolutionSourceEnvSettings,
		Err:    errors.New("secret store unavailable"),
	})

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/restart", nil)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Equal(t, 1, disp.checkCalls)
	assert.Equal(t, 0, disp.stopCalls, "DispatchAgentStop must NOT be called when pre-stop env check fails with 503")
	assert.Equal(t, 0, disp.startCalls)

	reloaded, err := st.GetAgent(context.Background(), ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), reloaded.Phase)
}

func TestLifecycleRestart_PreStopCheck_PassingStopsAndRestarts(t *testing.T) {
	srv, _, ag, disp := setupLifecycleRestartPreStopFixture(t, nil)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/restart", nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 1, disp.checkCalls)
	assert.Equal(t, 1, disp.stopCalls)
	assert.Equal(t, 1, disp.startCalls)
}
