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
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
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

	now := time.Now()
	broker, err := d.store.GetRuntimeBroker(ctx, baseAgent.RuntimeBrokerID)
	require.NoError(t, err)
	broker.Profiles = []store.BrokerProfile{{
		Name:                  "gke",
		Type:                  "kubernetes",
		Available:             true,
		MappingsReported:      true,
		MappingsComplete:      true,
		MappingsReportVersion: api.BrokerSAReportVersion,
		MappingsReportedAt:    &now,
	}}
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

	t.Run("experiment OFF + minted GSA refuses precheck and never sets CreateKSA", func(t *testing.T) {
		enabled = nil
		ag := agentFor(mintedSA)

		_, err := d.gcpIdentityPrecheck(ctx, ag)
		var pre *identityNotMappedPrecheck
		require.ErrorAs(t, err, &pre)

		req, err := d.buildCreateRequest(ctx, ag, "test")
		require.NoError(t, err)
		if req.Config != nil && req.Config.HubAgentDefaults != nil {
			assert.False(t, req.Config.HubAgentDefaults.CreateKSA)
		}
	})

	t.Run("experiment ON + BYO GSA refuses precheck and never sets CreateKSA", func(t *testing.T) {
		enabled = []string{experiments.K8sWorkloadIdentitySetup}
		ag := agentFor(byoSA)

		_, err := d.gcpIdentityPrecheck(ctx, ag)
		var pre *identityNotMappedPrecheck
		require.ErrorAs(t, err, &pre)

		req, err := d.buildCreateRequest(ctx, ag, "test")
		require.NoError(t, err)
		require.NotNil(t, req.Config.HubAgentDefaults)
		assert.False(t, req.Config.HubAgentDefaults.CreateKSA)
	})

	t.Run("experiment ON + minted GSA + broker ksaCreation false refuses precheck", func(t *testing.T) {
		enabled = []string{experiments.K8sWorkloadIdentitySetup}
		broker.WorkloadIdentityTargets = []store.WorkloadIdentityTarget{{
			Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents", KSACreation: false,
		}}
		require.NoError(t, d.store.UpdateRuntimeBroker(ctx, broker))
		ag := agentFor(mintedSA)

		_, err := d.gcpIdentityPrecheck(ctx, ag)
		var pre *identityNotMappedPrecheck
		require.ErrorAs(t, err, &pre)
	})
}
