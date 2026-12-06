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
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

// vertexGatherFunc answers a reprovision or move-provision gather like a broker
// provisioning an agent onto a vertex-ai harness-config: the first pass
// needs the project and the region (accepting GOOGLE_CLOUD_LOCATION for the
// region, as claude's vertex-ai key group does), and the replay is accepted
// with the reprovision and home-reset echoes when requested.
func vertexGatherFunc() func(context.Context, string, string, *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	return func(_ context.Context, _, _ string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		if req.ResolvedEnv["GOOGLE_CLOUD_PROJECT"] == "" {
			return nil, &RemoteEnvRequirementsResponse{
				AgentID:      req.ID,
				Needs:        []string{"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"},
				Alternatives: map[string][]string{"GOOGLE_CLOUD_REGION": {"CLOUD_ML_REGION", "GOOGLE_CLOUD_LOCATION"}},
			}, nil
		}
		return &RemoteAgentResponse{
			Agent:         &RemoteAgentInfo{ID: req.ID, Slug: req.Slug, Name: req.Name},
			Created:       true,
			Reprovisioned: req.Reprovision,
			HomeReset:     req.ResetHome,
		}, nil, nil
	}
}

// asNeededEnv stores an as_needed env var row for the fixture agent.
func (m *ldFixture) asNeededEnv(t *testing.T, key, value, scope string) {
	t.Helper()
	v := store.EnvVar{
		ID: api.NewUUID(), Key: key, Value: value, Scope: scope, ScopeID: m.scopeID(scope),
		InjectionMode: store.InjectionModeAsNeeded, CreatedBy: m.projectOwnerID,
	}
	require.NoError(t, m.store.CreateEnvVar(context.Background(), &v))
}

// asNeededSecret stores an as_needed environment secret for the fixture agent.
func (m *ldFixture) asNeededSecret(t *testing.T, name, value, scope string) {
	t.Helper()
	_, _, err := m.backend.Set(context.Background(), &secret.SetSecretInput{
		Name: name, Value: value, SecretType: store.SecretTypeEnvironment, Target: name,
		Scope: scope, ScopeID: m.scopeID(scope), InjectionMode: store.InjectionModeAsNeeded,
		CreatedBy: m.projectOwnerID,
	})
	require.NoError(t, err)
}

// reincarnateStart runs a reprovision and its start the way the reincarnate
// worker does, carrying a reprovisionGatheredEnv holder for every
// reincarnation (with or without a home reset).
func reincarnateStart(t *testing.T, m *ldFixture, homeReset bool) {
	t.Helper()
	m.agent.AppliedConfig.HarnessConfig = "claude"
	m.client.createWithGatherFunc = vertexGatherFunc()
	ctx := withReprovisionGatheredEnv(context.Background())
	opts := ReprovisionOptions{}
	if homeReset {
		opts = ReprovisionOptions{ResetHome: true, ResetID: "reset-1"}
	}
	require.NoError(t, m.d.DispatchAgentReprovision(ctx, m.agent, opts))
	require.NoError(t, m.d.DispatchAgentStart(ctx, m.agent, "task", false))
	require.True(t, m.client.startCalled)
}

// reincarnateMoveStart runs a cross-broker move provision and its start the way
// the reincarnate worker does, carrying a reprovisionGatheredEnv holder.
func reincarnateMoveStart(t *testing.T, m *ldFixture) {
	t.Helper()
	m.broker.Capabilities = &store.BrokerCapabilities{AgentMove: true}
	require.NoError(t, m.store.UpdateRuntimeBroker(context.Background(), m.broker))
	m.agent.AppliedConfig.HarnessConfig = "claude"
	m.client.createWithGatherFunc = vertexGatherFunc()
	ctx := withReprovisionGatheredEnv(context.Background())
	require.NoError(t, m.d.DispatchAgentProvisionForMove(ctx, m.agent, "agent-dir", ""))
	require.NoError(t, m.d.DispatchAgentStart(ctx, m.agent, "task", false))
	require.True(t, m.client.startCalled)
}

// TestReincarnateHomeResetStartCarriesReprovisionGatheredEnv is the
// ptone/scion#7757 regression test: after a harness switch, the start that
// follows the home-reset reprovision must carry the as_needed env the
// reprovision gather resolved for the new harness. A start resolves no
// as_needed env itself, and the broker's recorded secrets belong to the old
// harness-config, so without this the new harness starts without its Vertex
// AI project and region and its provisioner fails in the pre-start hook. The
// region is stored under GOOGLE_CLOUD_LOCATION, as on the hub where the
// defect was found, and reaches the start under the canonical key the broker
// asked for.
func TestReincarnateHomeResetStartCarriesReprovisionGatheredEnv(t *testing.T) {
	m := newLDFixture(t, "switch-gathered", ldOptions{})
	m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "vertex-project-value", store.ScopeProject)
	m.asNeededEnv(t, "GOOGLE_CLOUD_LOCATION", "vertex-location-value", store.ScopeProject)

	reincarnateStart(t, m, true)

	env := m.client.lastResolvedEnv
	assert.Equal(t, "vertex-project-value", env["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "vertex-location-value", env["GOOGLE_CLOUD_REGION"], "the alternative name fills the canonical key")
	for _, k := range []string{"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"} {
		kind, ok := api.ClassifyEnvKey(m.client.lastStartExtras.EnvClassifications, k)
		require.True(t, ok, "%s must carry a classification", k)
		assert.Equal(t, api.EnvKindSecretFetchable, kind, "%s is as_needed storage env", k)
	}
	// Nothing is persisted to the applied config.
	testutil.AssertEnvMapNotContainsKey(t, m.agent.AppliedConfig.Env, "GOOGLE_CLOUD_PROJECT")
	testutil.AssertEnvMapNotContainsKey(t, m.agent.AppliedConfig.Env, "GOOGLE_CLOUD_REGION")
}

// TestPlainReincarnateStartCarriesReprovisionGatheredEnv pins ptone/scion#8084:
// an in-place reincarnation without a home reset carries the as_needed env and
// environment secrets its reprovision gather resolved into DispatchAgentStart,
// so reincarnating an agent refreshes hub as_needed credentials and heals an
// already-overwritten broker secrets record.
func TestPlainReincarnateStartCarriesReprovisionGatheredEnv(t *testing.T) {
	m := newLDFixture(t, "plain-gathered", ldOptions{})
	m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "vertex-project-value", store.ScopeProject)
	m.asNeededSecret(t, "GOOGLE_CLOUD_REGION", "vertex-region-value", store.ScopeProject)

	reincarnateStart(t, m, false)

	env := m.client.lastResolvedEnv
	assert.Equal(t, "vertex-project-value", env["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "vertex-region-value", env["GOOGLE_CLOUD_REGION"])
	for _, k := range []string{"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"} {
		kind, ok := api.ClassifyEnvKey(m.client.lastStartExtras.EnvClassifications, k)
		require.True(t, ok, "%s must carry a classification", k)
		assert.Equal(t, api.EnvKindSecretFetchable, kind, "%s is as_needed storage env", k)
	}
	testutil.AssertEnvMapNotContainsKey(t, m.agent.AppliedConfig.Env, "GOOGLE_CLOUD_PROJECT")
	testutil.AssertEnvMapNotContainsKey(t, m.agent.AppliedConfig.Env, "GOOGLE_CLOUD_REGION")
}

// TestReincarnateMoveStartCarriesProvisionGatheredEnv pins ptone/scion#8084
// on the cross-broker move path: DispatchAgentProvisionForMove runs with
// Reprovision=false, yet records its gathered as_needed names into the
// context holder so DispatchAgentStart populates the target broker's empty
// secrets record. A standalone DispatchAgentProvision (no holder in ctx)
// remains a no-op.
func TestReincarnateMoveStartCarriesProvisionGatheredEnv(t *testing.T) {
	t.Run("move provision carries gathered env to start", func(t *testing.T) {
		m := newLDFixture(t, "move-gathered", ldOptions{})
		m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "vertex-project-value", store.ScopeProject)
		m.asNeededSecret(t, "GOOGLE_CLOUD_LOCATION", "vertex-location-value", store.ScopeProject)

		reincarnateMoveStart(t, m)

		env := m.client.lastResolvedEnv
		assert.Equal(t, "vertex-project-value", env["GOOGLE_CLOUD_PROJECT"])
		assert.Equal(t, "vertex-location-value", env["GOOGLE_CLOUD_REGION"], "the alternative secret name fills the canonical key")
		for _, k := range []string{"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"} {
			kind, ok := api.ClassifyEnvKey(m.client.lastStartExtras.EnvClassifications, k)
			require.True(t, ok, "%s must carry a classification", k)
			assert.Equal(t, api.EnvKindSecretFetchable, kind, "%s is as_needed storage env", k)
		}
		testutil.AssertEnvMapNotContainsKey(t, m.agent.AppliedConfig.Env, "GOOGLE_CLOUD_PROJECT")
		testutil.AssertEnvMapNotContainsKey(t, m.agent.AppliedConfig.Env, "GOOGLE_CLOUD_REGION")
	})

	t.Run("plain provision without holder leaves start unchanged", func(t *testing.T) {
		m := newLDFixture(t, "provision-no-holder", ldOptions{})
		m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "vertex-project-value", store.ScopeProject)
		m.asNeededSecret(t, "GOOGLE_CLOUD_REGION", "vertex-region-value", store.ScopeProject)

		m.agent.AppliedConfig.HarnessConfig = "claude"
		m.client.createWithGatherFunc = vertexGatherFunc()
		ctx := context.Background()
		require.NoError(t, m.d.DispatchAgentProvision(ctx, m.agent))
		require.NoError(t, m.d.DispatchAgentStart(ctx, m.agent, "task", false))
		require.True(t, m.client.startCalled)

		testutil.AssertEnvMapNotContainsKey(t, m.client.lastResolvedEnv, "GOOGLE_CLOUD_PROJECT")
		testutil.AssertEnvMapNotContainsKey(t, m.client.lastResolvedEnv, "GOOGLE_CLOUD_REGION")
	})
}

// TestPlainResumeCarriesCreateGatheredAsNeededEnv is the ptone/scion#10706
// regression test: an agent created via DispatchAgentCreateWithGather whose
// two-pass gather admitted as_needed env vars and environment secrets must
// receive that same gathered set (re-resolved live, under canonical keys,
// classified as secret-fetchable) on a later plain suspend -> resume
// (DispatchAgentStart with a plain context after a store round-trip), without
// widening admission to unrelated as_needed items and without persisting
// values into AppliedConfig.Env.
func TestPlainResumeCarriesCreateGatheredAsNeededEnv(t *testing.T) {
	m := newLDFixture(t, "plain-resume-gathered", ldOptions{})
	m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "vertex-project-value", store.ScopeProject)
	m.asNeededSecret(t, "GOOGLE_CLOUD_LOCATION", "vertex-location-value", store.ScopeProject)
	m.asNeededSecret(t, "UNRELATED_AS_NEEDED_SECRET", "must-not-leak", store.ScopeProject)

	m.agent.AppliedConfig.HarnessConfig = "claude"
	m.client.createWithGatherFunc = vertexGatherFunc()

	ctx := context.Background()
	res, err := m.d.DispatchAgentCreateWithGather(ctx, m.agent)
	require.NoError(t, err)
	require.Nil(t, res, "two-pass gather should satisfy all needs without returning partial requirements")

	// Persist and reload the agent to mirror a separate suspend -> resume request.
	require.NoError(t, m.store.UpdateAgent(ctx, m.agent))
	reloaded, err := m.store.GetAgent(ctx, m.agent.ID)
	require.NoError(t, err)

	// Plain resume with a fresh context (no reprovisionGatheredEnv holder).
	require.NoError(t, m.d.DispatchAgentStart(ctx, reloaded, "", true))
	require.True(t, m.client.startCalled)

	env := m.client.lastResolvedEnv
	assert.Equal(t, "vertex-project-value", env["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "vertex-location-value", env["GOOGLE_CLOUD_REGION"], "the alternative secret name fills the canonical key")
	testutil.AssertEnvMapNotContainsKey(t, env, "UNRELATED_AS_NEEDED_SECRET", "unrelated as_needed secrets must not be admitted on resume")
	for _, s := range m.client.lastStartResolvedSecrets {
		assert.NotEqual(t, "UNRELATED_AS_NEEDED_SECRET", s.Target, "unrelated as_needed secret must not be delivered in resolved secrets")
	}
	for _, k := range []string{"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"} {
		kind, ok := api.ClassifyEnvKey(m.client.lastStartExtras.EnvClassifications, k)
		require.True(t, ok, "%s must carry a classification", k)
		assert.Equal(t, api.EnvKindSecretFetchable, kind, "%s is as_needed storage env", k)
	}
	// Values are never persisted to AppliedConfig.Env.
	testutil.AssertEnvMapNotContainsKey(t, reloaded.AppliedConfig.Env, "GOOGLE_CLOUD_PROJECT")
	testutil.AssertEnvMapNotContainsKey(t, reloaded.AppliedConfig.Env, "GOOGLE_CLOUD_REGION")
	testutil.AssertEnvMapNotContainsKey(t, reloaded.AppliedConfig.Env, "GOOGLE_CLOUD_LOCATION")
}

// TestPlainResumeResolvesRotatedAndSkipsDeletedAsNeededEnv pins that because
// only key names are persisted on AppliedConfig.GatheredAsNeededKeys, plain
// resume resolves live values from storage (picking up rotations) and
// gracefully skips a previously gathered secret that has since been deleted.
func TestPlainResumeResolvesRotatedAndSkipsDeletedAsNeededEnv(t *testing.T) {
	t.Run("live value rotation is delivered on plain resume", func(t *testing.T) {
		m := newLDFixture(t, "plain-resume-rotated", ldOptions{})
		m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "project-v1", store.ScopeProject)
		m.asNeededSecret(t, "GOOGLE_CLOUD_LOCATION", "region-v1", store.ScopeProject)

		m.agent.AppliedConfig.HarnessConfig = "claude"
		m.client.createWithGatherFunc = vertexGatherFunc()

		ctx := context.Background()
		res, err := m.d.DispatchAgentCreateWithGather(ctx, m.agent)
		require.NoError(t, err)
		require.Nil(t, res)
		require.NoError(t, m.store.UpdateAgent(ctx, m.agent))
		reloaded, err := m.store.GetAgent(ctx, m.agent.ID)
		require.NoError(t, err)

		// Rotate both the as_needed env var and secret before plain resume.
		_, err = m.store.UpsertEnvVar(ctx, &store.EnvVar{
			ID: api.NewUUID(), Key: "GOOGLE_CLOUD_PROJECT", Value: "project-v2",
			Scope: store.ScopeProject, ScopeID: m.scopeID(store.ScopeProject),
			InjectionMode: store.InjectionModeAsNeeded, CreatedBy: m.projectOwnerID,
		})
		require.NoError(t, err)
		m.asNeededSecret(t, "GOOGLE_CLOUD_LOCATION", "region-v2", store.ScopeProject)

		require.NoError(t, m.d.DispatchAgentStart(ctx, reloaded, "", true))
		require.True(t, m.client.startCalled)
		assert.Equal(t, "project-v2", m.client.lastResolvedEnv["GOOGLE_CLOUD_PROJECT"])
		assert.Equal(t, "region-v2", m.client.lastResolvedEnv["GOOGLE_CLOUD_REGION"])
	})

	t.Run("deleted as_needed secret is gracefully skipped on plain resume", func(t *testing.T) {
		m := newLDFixture(t, "plain-resume-deleted-secret", ldOptions{})
		m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "vertex-project-value", store.ScopeProject)
		m.asNeededSecret(t, "GOOGLE_CLOUD_LOCATION", "vertex-location-value", store.ScopeProject)

		m.agent.AppliedConfig.HarnessConfig = "claude"
		m.client.createWithGatherFunc = vertexGatherFunc()

		ctx := context.Background()
		res, err := m.d.DispatchAgentCreateWithGather(ctx, m.agent)
		require.NoError(t, err)
		require.Nil(t, res)
		require.NoError(t, m.store.UpdateAgent(ctx, m.agent))
		reloaded, err := m.store.GetAgent(ctx, m.agent.ID)
		require.NoError(t, err)

		// Delete the previously gathered secret before plain resume.
		require.NoError(t, m.backend.Delete(ctx, "GOOGLE_CLOUD_LOCATION", store.ScopeProject, m.scopeID(store.ScopeProject)))

		require.NoError(t, m.d.DispatchAgentStart(ctx, reloaded, "", true))
		require.True(t, m.client.startCalled)
		assert.Equal(t, "vertex-project-value", m.client.lastResolvedEnv["GOOGLE_CLOUD_PROJECT"])
		testutil.AssertEnvMapNotContainsKey(t, m.client.lastResolvedEnv, "GOOGLE_CLOUD_REGION")
		for _, s := range m.client.lastStartResolvedSecrets {
			assert.NotEqual(t, "GOOGLE_CLOUD_REGION", s.Target)
		}
	})
}

// TestCrossNodeGatheredAsNeededKeysRoundTrip pins that cross-node durable
// dispatch serializes GatheredAsNeededKeys in both CreateWithGatherResult and
// FinalizeEnvResult on the owner node and merges them back into the requesting
// node's agent.AppliedConfig.
func TestCrossNodeGatheredAsNeededKeysRoundTrip(t *testing.T) {
	wantKeys := map[string]string{
		"GOOGLE_CLOUD_PROJECT":  "GOOGLE_CLOUD_PROJECT",
		"GOOGLE_CLOUD_REGION":   "GOOGLE_CLOUD_REGION",
		"GOOGLE_CLOUD_LOCATION": "GOOGLE_CLOUD_REGION",
		"CLOUD_ML_REGION":       "GOOGLE_CLOUD_REGION",
	}

	runOwnerOnce := func(ctx context.Context, srv *Server, s store.Store, events *ChannelEventPublisher, brokerID string) error {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			pending, err := s.ListPendingDispatch(ctx, brokerID)
			if err != nil {
				return err
			}
			if len(pending) == 0 {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			row := pending[0]
			if _, err := s.ClaimBrokerDispatch(ctx, row.ID, "owner-node"); err != nil {
				return err
			}
			out, execErr := srv.executeDispatch(ctx, row)
			if execErr != nil {
				if ferr := s.FailBrokerDispatch(ctx, row.ID, execErr.Error(), dispatchFailureResult(execErr)); ferr != nil {
					return ferr
				}
				events.PublishDispatchDone(ctx, row.ID)
				return nil
			}
			if err := s.CompleteBrokerDispatch(ctx, row.ID, out); err != nil {
				return err
			}
			events.PublishDispatchDone(ctx, row.ID)
			return nil
		}
		return fmt.Errorf("timed out waiting for pending BrokerDispatch row on broker %s", brokerID)
	}

	setupCrossNode := func(t *testing.T, suffix string) (*Server, *HTTPAgentDispatcher, *store.Agent, store.Store, *ChannelEventPublisher) {
		t.Helper()
		ctx := context.Background()
		srv, s := testServer(t)

		brokerID := tid("xnode-gk-broker-" + suffix)
		projectID := tid("xnode-gk-project-" + suffix)
		agentID := tid("xnode-gk-agent-" + suffix)

		require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
			ID:       brokerID,
			Name:     "xnode-gk-broker-" + suffix,
			Slug:     "xnode-gk-broker-" + suffix,
			Endpoint: "http://localhost:9800",
			Status:   store.BrokerStatusOnline,
		}))
		require.NoError(t, s.CreateProject(ctx, &store.Project{
			ID:   projectID,
			Name: "xnode-gk-project-" + suffix,
			Slug: "xnode-gk-project-" + suffix,
		}))
		for _, kv := range [][2]string{
			{"GOOGLE_CLOUD_PROJECT", "vertex-project-value"},
			{"GOOGLE_CLOUD_LOCATION", "vertex-location-value"},
		} {
			require.NoError(t, s.CreateEnvVar(ctx, &store.EnvVar{
				ID:            api.NewUUID(),
				Key:           kv[0],
				Value:         kv[1],
				Scope:         store.ScopeProject,
				ScopeID:       projectID,
				InjectionMode: store.InjectionModeAsNeeded,
			}))
		}
		agent := &store.Agent{
			ID:              agentID,
			Name:            "xnode-gk-agent-" + suffix,
			Slug:            "xnode-gk-agent-" + suffix,
			ProjectID:       projectID,
			OwnerID:         tid("user-xnode-gk-" + suffix),
			RuntimeBrokerID: brokerID,
			Phase:           string(state.PhaseProvisioning),
			AppliedConfig:   &store.AgentAppliedConfig{HarnessConfig: "claude"},
		}
		require.NoError(t, s.CreateAgent(ctx, agent))

		ownerClient := &mockRuntimeBrokerClient{createWithGatherFunc: vertexGatherFunc()}
		ownerDisp := NewHTTPAgentDispatcherWithClient(s, ownerClient, false, slog.Default())
		srv.SetDispatcher(ownerDisp)

		events := NewChannelEventPublisher()
		t.Cleanup(func() { events.Close() })

		reqClient := &mockRuntimeBrokerClient{
			createWithGatherFunc: func(context.Context, string, string, *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
				return nil, nil, ErrLifecycleDeferred
			},
		}
		reqDisp := NewHTTPAgentDispatcherWithClient(s, reqClient, false, slog.Default())
		reqDisp.SetCrossNodeDeps(events, NoopCommandBus{})

		return srv, reqDisp, agent, s, events
	}

	t.Run("CreateWithGatherResult", func(t *testing.T) {
		ctx := context.Background()
		srv, reqDisp, agent, s, events := setupCrossNode(t, "create")

		ownerDone := make(chan error, 1)
		go func() {
			ownerDone <- runOwnerOnce(ctx, srv, s, events, agent.RuntimeBrokerID)
		}()

		res, err := reqDisp.DispatchAgentCreateWithGather(ctx, agent)
		require.NoError(t, err)
		assert.Nil(t, res)
		require.NoError(t, <-ownerDone)

		assert.Equal(t, wantKeys, agent.AppliedConfig.GatheredAsNeededKeys)
	})

	t.Run("FinalizeEnvResult", func(t *testing.T) {
		ctx := context.Background()
		srv, reqDisp, agent, s, events := setupCrossNode(t, "finalize")

		ownerDone := make(chan error, 1)
		go func() {
			ownerDone <- runOwnerOnce(ctx, srv, s, events, agent.RuntimeBrokerID)
		}()

		res, err := reqDisp.DispatchFinalizeEnv(ctx, agent, map[string]string{"CLI_PROVIDED_KEY": "cli-val"})
		require.NoError(t, err)
		assert.Nil(t, res)
		require.NoError(t, <-ownerDone)

		assert.Equal(t, wantKeys, agent.AppliedConfig.GatheredAsNeededKeys)
	})
}

// TestPlainResumeAuthorizesCreateGatheredAsNeededEnv pins that persisted
// create-time gathered as_needed key names are still subject to start-time
// delivery authorization on plain resume: an item whose delivery decision is
// refused is not delivered on resume, while an admitted item is.
func TestPlainResumeAuthorizesCreateGatheredAsNeededEnv(t *testing.T) {
	assertReincarnateStartAuthorizesGatheredEnv(t, "plain-resume-denied", func(t *testing.T, m *ldFixture) {
		m.agent.AppliedConfig.HarnessConfig = "claude"
		m.client.createWithGatherFunc = vertexGatherFunc()
		ctx := context.Background()
		res, err := m.d.DispatchAgentCreateWithGather(ctx, m.agent)
		require.NoError(t, err)
		require.Nil(t, res)
		require.NoError(t, m.store.UpdateAgent(ctx, m.agent))
		reloaded, err := m.store.GetAgent(ctx, m.agent.ID)
		require.NoError(t, err)
		require.NoError(t, m.d.DispatchAgentStart(ctx, reloaded, "", true))
		require.True(t, m.client.startCalled)
	})
}

// TestReincarnatePersistsGatheredAsNeededKeysForLaterResume pins that a
// reincarnation reprovision persists its gathered as_needed key names on
// AppliedConfig so a subsequent plain suspend -> resume (with no context
// holder) receives them, and a later reprovision that needs no as_needed keys
// clears any previously recorded keys.
func TestReincarnatePersistsGatheredAsNeededKeysForLaterResume(t *testing.T) {
	m := newLDFixture(t, "reincarnate-then-resume", ldOptions{})
	m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "vertex-project-value", store.ScopeProject)
	m.asNeededSecret(t, "GOOGLE_CLOUD_LOCATION", "vertex-location-value", store.ScopeProject)

	reincarnateStart(t, m, false)
	ctx := context.Background()
	require.NoError(t, m.store.UpdateAgent(ctx, m.agent))
	reloaded, err := m.store.GetAgent(ctx, m.agent.ID)
	require.NoError(t, err)

	// Plain resume without a context holder still gets the reincarnated set.
	m.client.startCalled = false
	m.client.lastResolvedEnv = nil
	require.NoError(t, m.d.DispatchAgentStart(ctx, reloaded, "", true))
	require.True(t, m.client.startCalled)
	assert.Equal(t, "vertex-project-value", m.client.lastResolvedEnv["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "vertex-location-value", m.client.lastResolvedEnv["GOOGLE_CLOUD_REGION"])

	// A subsequent reprovision whose broker needs no as_needed env clears the persisted keys.
	m.client.createWithGatherFunc = func(_ context.Context, _, _ string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		return &RemoteAgentResponse{
			Agent:         &RemoteAgentInfo{ID: req.ID, Slug: req.Slug, Name: req.Name},
			Created:       true,
			Reprovisioned: req.Reprovision,
		}, nil, nil
	}
	reprovCtx := withReprovisionGatheredEnv(ctx)
	require.NoError(t, m.d.DispatchAgentReprovision(reprovCtx, reloaded, ReprovisionOptions{}))
	assert.Empty(t, reloaded.AppliedConfig.GatheredAsNeededKeys, "reprovision with no gathered needs clears prior gathered keys")
}

// ldHiddenKeyStore answers not-found for the record of one secret or env
// var key, so the delivery association refuses that item only.
type ldHiddenKeyStore struct {
	store.Store
	hidden string
}

func (s *ldHiddenKeyStore) GetSecret(ctx context.Context, key, scope, scopeID string) (*store.Secret, error) {
	if key == s.hidden {
		return nil, store.ErrNotFound
	}
	return s.Store.GetSecret(ctx, key, scope, scopeID)
}

func (s *ldHiddenKeyStore) GetEnvVar(ctx context.Context, key, scope, scopeID string) (*store.EnvVar, error) {
	if key == s.hidden {
		return nil, store.ErrNotFound
	}
	return s.Store.GetEnvVar(ctx, key, scope, scopeID)
}

func assertReincarnateStartAuthorizesGatheredEnv(t *testing.T, prefix string, run func(t *testing.T, m *ldFixture)) {
	t.Helper()
	for _, tc := range []struct {
		name  string
		store func(m *ldFixture)
	}{
		{name: "secret", store: func(m *ldFixture) {
			m.asNeededSecret(t, "GOOGLE_CLOUD_PROJECT", "vertex-project-value", store.ScopeProject)
			m.asNeededSecret(t, "GOOGLE_CLOUD_REGION", "vertex-region-value", store.ScopeProject)
		}},
		{name: "env var", store: func(m *ldFixture) {
			m.asNeededEnv(t, "GOOGLE_CLOUD_PROJECT", "vertex-project-value", store.ScopeProject)
			m.asNeededEnv(t, "GOOGLE_CLOUD_REGION", "vertex-region-value", store.ScopeProject)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newLDFixture(t, prefix+"-"+strings.ReplaceAll(tc.name, " ", "-"), ldOptions{})
			tc.store(m)
			// The delivery decision refuses the region item only.
			m.setAuthzStore(t, &ldHiddenKeyStore{Store: m.store, hidden: "GOOGLE_CLOUD_REGION"})

			run(t, m)

			assert.Equal(t, "vertex-project-value", m.client.lastResolvedEnv["GOOGLE_CLOUD_PROJECT"], "the admitted item is delivered")
			testutil.AssertEnvMapNotContainsKey(t, m.client.lastResolvedEnv, "GOOGLE_CLOUD_REGION", "the refused item is not delivered")
			for _, s := range m.client.lastStartResolvedSecrets {
				assert.NotEqual(t, "GOOGLE_CLOUD_REGION", s.Target, "the refused item is not delivered as a secret either")
			}
		})
	}
}

// TestReincarnateHomeResetStartAuthorizesGatheredEnv pins that the carried
// names are admitted only through the start's delivery authorization: an
// as_needed project secret the delivery decision refuses is not delivered
// to the switch's start, though the reprovision gather resolved it, while an
// admitted one is. The same holds for an as_needed env var.
func TestReincarnateHomeResetStartAuthorizesGatheredEnv(t *testing.T) {
	assertReincarnateStartAuthorizesGatheredEnv(t, "switch-denied", func(t *testing.T, m *ldFixture) {
		reincarnateStart(t, m, true)
	})
}

// TestPlainReincarnateStartAuthorizesGatheredEnv is the homeReset=false twin
// of TestReincarnateHomeResetStartAuthorizesGatheredEnv: unauthorized
// as_needed secrets and env vars remain denied by deliverySelector on plain
// reincarnate starts.
func TestPlainReincarnateStartAuthorizesGatheredEnv(t *testing.T) {
	assertReincarnateStartAuthorizesGatheredEnv(t, "plain-denied", func(t *testing.T, m *ldFixture) {
		reincarnateStart(t, m, false)
	})
}

// TestReincarnateMoveStartAuthorizesGatheredEnv is the cross-broker move twin
// of TestReincarnateHomeResetStartAuthorizesGatheredEnv: unauthorized
// as_needed secrets and env vars remain denied by deliverySelector when
// DispatchAgentProvisionForMove precedes DispatchAgentStart.
func TestReincarnateMoveStartAuthorizesGatheredEnv(t *testing.T) {
	assertReincarnateStartAuthorizesGatheredEnv(t, "move-denied", reincarnateMoveStart)
}

// TestReprovisionGatheredEnvNames pins the holder: it keeps names only,
// maps alternatives to their canonical key, never lets an alternative
// replace a canonical name, and a nil holder admits nothing.
func TestReprovisionGatheredEnvNames(t *testing.T) {
	ctx := withReprovisionGatheredEnv(context.Background())
	recordReprovisionGatheredEnv(ctx,
		map[string]string{"GOOGLE_CLOUD_PROJECT": "v1", "GOOGLE_CLOUD_REGION": "v2"},
		map[string][]string{
			"GOOGLE_CLOUD_REGION":    {"GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_PROJECT"},
			"NOT_RESOLVED_CANONICAL": {"SOME_ALT"},
		})
	h := reprovisionGatheredEnvFrom(ctx)
	require.NotNil(t, h)
	assert.Equal(t, map[string]string{
		"GOOGLE_CLOUD_PROJECT":  "GOOGLE_CLOUD_PROJECT",
		"GOOGLE_CLOUD_REGION":   "GOOGLE_CLOUD_REGION",
		"GOOGLE_CLOUD_LOCATION": "GOOGLE_CLOUD_REGION",
	}, h.keys)

	plain := context.Background()
	recordReprovisionGatheredEnv(plain, map[string]string{"K": "v"}, nil)
	_, ok := reprovisionGatheredEnvFrom(plain).canonicalKey("K")
	assert.False(t, ok)
}

// TestReincarnateWorker_GatheredEnvHolderForEveryReincarnation pins the worker
// side: every reincarnation — home-reset harness switch, plain in-place
// reincarnation (homeReset=false), and cross-broker move (move!=nil) — hands
// its provision/reprovision leg and its start leg the same fresh
// reprovisionGatheredEnv holder.
func TestReincarnateWorker_GatheredEnvHolderForEveryReincarnation(t *testing.T) {
	t.Run("home reset and plain in-place", func(t *testing.T) {
		f := newHarnessSwitchFixture(t, nil, nil)
		rec := reincarnateAsDev(t, f.srv, f.agent.ID, ReincarnateAgentRequest{HarnessConfig: "codex-hc", Handoff: "HANDOFF-TEXT"})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		r := waitForReincarnationSettled(t, f.s, f.agent.ID)
		require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)

		rec = reincarnateAsDev(t, f.srv, f.agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		waitForGeneration(t, f.s, f.agent.ID, 3)

		f.disp.mu.Lock()
		reprov := append([]*reprovisionGatheredEnv(nil), f.disp.reprovisionGatheredEnvHolders...)
		starts := append([]*reprovisionGatheredEnv(nil), f.disp.startGatheredEnvHolders...)
		f.disp.mu.Unlock()
		require.Len(t, reprov, 2)
		require.Len(t, starts, 2)
		require.NotNil(t, reprov[0], "a home-reset reprovision gets a holder")
		assert.Same(t, reprov[0], starts[0], "the home-reset start gets its reprovision's holder")
		require.NotNil(t, reprov[1], "a plain reincarnation reprovision gets a holder")
		assert.Same(t, reprov[1], starts[1], "the plain reincarnation start gets its reprovision's holder")
		assert.NotSame(t, reprov[0], reprov[1], "each reincarnation gets its own holder")
	})

	t.Run("cross-broker move", func(t *testing.T) {
		f := setupMoveFixture(t, true, nil)
		prepareMoveWorkerFixture(t, f)

		r, _ := startMove(t, f)
		require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)

		f.disp.mu.Lock()
		moveProv := append([]*reprovisionGatheredEnv(nil), f.disp.moveProvisionGatheredEnvHolders...)
		starts := append([]*reprovisionGatheredEnv(nil), f.disp.startGatheredEnvHolders...)
		f.disp.mu.Unlock()
		require.Len(t, moveProv, 1)
		require.Len(t, starts, 1)
		require.NotNil(t, moveProv[0], "a cross-broker move's provision gets a holder")
		assert.Same(t, moveProv[0], starts[0], "the move's start gets its provision's holder")
	})
}
