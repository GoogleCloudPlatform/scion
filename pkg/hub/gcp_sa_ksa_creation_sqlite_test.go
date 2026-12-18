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
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestK8sWorkloadIdentitySetupExperiment_Dispatched(t *testing.T) {
	on := dispatchExperimentsServer(t, `{"overrides":{"hub.k8s_workload_identity_setup":true}}`)
	assert.True(t, slices.Contains(on.dispatchExperiments(), experiments.K8sWorkloadIdentitySetup))

	off := dispatchExperimentsServer(t, "")
	assert.False(t, slices.Contains(off.dispatchExperiments(), experiments.K8sWorkloadIdentitySetup))
}

func TestDispatcher_CreateKSA_MintedAndExperimentMatrix(t *testing.T) {
	ctx := context.Background()
	d, client, baseAgent := autoExposeDispatchFixture(t)

	broker, err := d.store.GetRuntimeBroker(ctx, baseAgent.RuntimeBrokerID)
	require.NoError(t, err)
	broker.WorkloadIdentityTargets = []store.WorkloadIdentityTarget{{
		Profile:     "gke",
		Pool:        "cluster-project.svc.id.goog",
		Namespace:   "agents",
		KSACreation: true,
	}}
	require.NoError(t, d.store.UpdateRuntimeBroker(ctx, broker))

	mintedSA := &store.GCPServiceAccount{
		ID:                 "44444444-4444-4444-8444-444444444444",
		Scope:              store.ScopeProject,
		ScopeID:            baseAgent.ProjectID,
		Email:              "scion-minted@hub-proj.iam.gserviceaccount.com",
		ProjectID:          "hub-proj",
		Verified:           true,
		VerificationStatus: store.GCPVerificationVerified,
		Managed:            true,
		ManagedBy:          "scion-hub",
	}
	byoSA := &store.GCPServiceAccount{
		ID:                 "55555555-5555-4555-8555-555555555555",
		Scope:              store.ScopeProject,
		ScopeID:            baseAgent.ProjectID,
		Email:              "byo-worker@other-proj.iam.gserviceaccount.com",
		ProjectID:          "other-proj",
		Verified:           true,
		VerificationStatus: store.GCPVerificationVerified,
		Managed:            false,
	}
	require.NoError(t, d.store.CreateGCPServiceAccount(ctx, mintedSA))
	require.NoError(t, d.store.CreateGCPServiceAccount(ctx, byoSA))

	agentFor := func(sa *store.GCPServiceAccount) *store.Agent {
		cp := *baseAgent
		cp.AppliedConfig = &store.AgentAppliedConfig{
			Profile: "gke",
			GCPIdentity: &store.GCPIdentityConfig{
				MetadataMode:        store.GCPMetadataModeAssign,
				ServiceAccountID:    sa.ID,
				ServiceAccountEmail: sa.Email,
				ProjectID:           sa.ProjectID,
			},
		}
		return &cp
	}

	var enabled []string
	d.SetDispatchExperimentsProvider(func() []string { return enabled })

	t.Run("experiment ON + minted GSA passes precheck and sets CreateKSA on create, start, and restart", func(t *testing.T) {
		enabled = []string{experiments.K8sWorkloadIdentitySetup}
		ag := agentFor(mintedSA)

		_, err := d.gcpIdentityPrecheck(ctx, ag)
		require.NoError(t, err, "precheck must treat minted GSA on ksaCreation profile as creatable")

		req, err := d.buildCreateRequest(ctx, ag, "test")
		require.NoError(t, err)
		require.NotNil(t, req.Config)
		require.NotNil(t, req.Config.HubAgentDefaults)
		assert.True(t, req.Config.HubAgentDefaults.CreateKSA)

		require.NoError(t, d.DispatchAgentStart(ctx, ag, "", false))
		require.NotNil(t, client.lastStartExtras.HubAgentDefaults)
		assert.True(t, client.lastStartExtras.HubAgentDefaults.CreateKSA)

		require.NoError(t, d.DispatchAgentRestart(ctx, ag))
		require.NotNil(t, client.lastRestartExtras.HubAgentDefaults)
		assert.True(t, client.lastRestartExtras.HubAgentDefaults.CreateKSA)
	})

	t.Run("experiment OFF + minted GSA never sets CreateKSA", func(t *testing.T) {
		enabled = nil
		ag := agentFor(mintedSA)

		req, err := d.buildCreateRequest(ctx, ag, "test")
		require.NoError(t, err)
		if req.Config != nil && req.Config.HubAgentDefaults != nil {
			assert.False(t, req.Config.HubAgentDefaults.CreateKSA)
		}
	})

	t.Run("experiment ON + BYO GSA never sets CreateKSA", func(t *testing.T) {
		enabled = []string{experiments.K8sWorkloadIdentitySetup}
		ag := agentFor(byoSA)

		req, err := d.buildCreateRequest(ctx, ag, "test")
		require.NoError(t, err)
		require.NotNil(t, req.Config.HubAgentDefaults)
		assert.False(t, req.Config.HubAgentDefaults.CreateKSA)
	})
}

func TestDispatcher_MappedKubernetesServiceAccount_DispatchMatrix(t *testing.T) {
	ctx := context.Background()
	d, client, baseAgent := autoExposeDispatchFixture(t)

	const (
		gsaEmail = "worker@my-proj.iam.gserviceaccount.com"
		ksaName  = "worker-hub-ksa"
	)

	origBroker, err := d.store.GetRuntimeBroker(ctx, baseAgent.RuntimeBrokerID)
	require.NoError(t, err)
	broker := &store.RuntimeBroker{
		ID:            tid("k8s-dispatch-broker"),
		Name:          "K8s Dispatch Broker",
		Slug:          "k8s-dispatch-broker",
		Status:        store.BrokerStatusOnline,
		Endpoint:      origBroker.Endpoint,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-k8s-dispatch", Type: config.RuntimeTargetTypeKubernetes},
	}
	require.NoError(t, d.store.CreateRuntimeBroker(ctx, broker))

	_, err = d.store.PutBrokerSettings(ctx, broker.ID, store.BrokerSettings{
		KubernetesServiceAccountMappings: map[string]string{gsaEmail: ksaName},
	}, 0, "admin")
	require.NoError(t, err)

	makeAssignAgent := func(email, mode string) *store.Agent {
		cp := *baseAgent
		cp.RuntimeBrokerID = broker.ID
		cp.PinnedRuntimeBrokerID = broker.ID
		cp.PinnedRuntimeTargetID = broker.RuntimeTarget.ID
		cp.PinnedRuntimeTargetType = broker.RuntimeTarget.Type
		cp.AppliedConfig = &store.AgentAppliedConfig{
			GCPIdentity: &store.GCPIdentityConfig{
				MetadataMode:        mode,
				ServiceAccountEmail: email,
				ProjectID:           "my-proj",
			},
		}
		return &cp
	}

	t.Run("K8s broker + assign mode attaches MappedKubernetesServiceAccount on create, start, and restart", func(t *testing.T) {
		// Mixed-case email with surrounding whitespace must normalize on lookup.
		ag := makeAssignAgent("  Worker@My-Proj.iam.gserviceaccount.com ", store.GCPMetadataModeAssign)

		req, err := d.buildCreateRequest(ctx, ag, "test")
		require.NoError(t, err)
		require.NotNil(t, req.Config)
		require.NotNil(t, req.Config.HubAgentDefaults)
		assert.Equal(t, ksaName, req.Config.HubAgentDefaults.MappedKubernetesServiceAccount)

		require.NoError(t, d.DispatchAgentStart(ctx, ag, "", false))
		require.NotNil(t, client.lastStartExtras.HubAgentDefaults)
		assert.Equal(t, ksaName, client.lastStartExtras.HubAgentDefaults.MappedKubernetesServiceAccount)

		require.NoError(t, d.DispatchAgentRestart(ctx, ag))
		require.NotNil(t, client.lastRestartExtras.HubAgentDefaults)
		assert.Equal(t, ksaName, client.lastRestartExtras.HubAgentDefaults.MappedKubernetesServiceAccount)
	})

	t.Run("unmapped GSA omits MappedKubernetesServiceAccount", func(t *testing.T) {
		ag := makeAssignAgent("unmapped@my-proj.iam.gserviceaccount.com", store.GCPMetadataModeAssign)
		req, err := d.buildCreateRequest(ctx, ag, "test")
		require.NoError(t, err)
		if req.Config != nil && req.Config.HubAgentDefaults != nil {
			assert.Empty(t, req.Config.HubAgentDefaults.MappedKubernetesServiceAccount)
		}
	})

	t.Run("non-assign mode short-circuits and omits MappedKubernetesServiceAccount", func(t *testing.T) {
		for _, mode := range []string{store.GCPMetadataModeBlock, store.GCPMetadataModePassthrough} {
			ag := makeAssignAgent(gsaEmail, mode)
			assert.Empty(t, d.dispatchMappedKSA(ctx, ag, broker))
		}
	})

	t.Run("Docker broker omits MappedKubernetesServiceAccount", func(t *testing.T) {
		dockerBroker := *broker
		dockerBroker.RuntimeTarget = &api.RuntimeTargetDescriptor{ID: "rt-docker-dispatch", Type: config.RuntimeTargetTypeDocker}
		ag := makeAssignAgent(gsaEmail, store.GCPMetadataModeAssign)
		assert.Empty(t, d.dispatchMappedKSA(ctx, ag, &dockerBroker))
	})

	t.Run("transient GetBrokerSettings error fails closed to empty string", func(t *testing.T) {
		faulted := &HTTPAgentDispatcher{
			store: &hubstorefakes.HookStore{
				Store: d.store,
				OnGetBrokerSettings: func(context.Context, string) (*store.BrokerSettingsRecord, error) {
					return nil, errors.New("db unavailable")
				},
			},
			log: d.log,
		}
		ag := makeAssignAgent(gsaEmail, store.GCPMetadataModeAssign)
		assert.Empty(t, faulted.dispatchMappedKSA(ctx, ag, broker))
	})
}
