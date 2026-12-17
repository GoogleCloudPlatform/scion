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

package gcp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestNormalizeWorkloadIdentityTargets_KSACreation(t *testing.T) {
	in := []store.WorkloadIdentityTarget{
		{Profile: "both", Pool: "p-project.svc.id.goog", Namespace: "agents", KSACreation: true},
		{Profile: "create-only", Pool: "", Namespace: "agents", KSACreation: true},
		{Profile: "empty-both", Pool: "", Namespace: "agents", KSACreation: false},
		{Profile: "bad-pool", Pool: "not-a-pool", Namespace: "agents", KSACreation: true},
	}
	got, drops := NormalizeWorkloadIdentityTargets(in, false)
	assert.Equal(t, NewWorkloadIdentityTargetDrops(0, 1, 0), drops)
	require.Equal(t, []store.WorkloadIdentityTarget{
		{Profile: "both", Pool: "p-project.svc.id.goog", Namespace: "agents", KSACreation: true},
		{Profile: "create-only", Pool: "", Namespace: "agents", KSACreation: true},
	}, got)

	// A ksaCreation-only target (Pool == "") is still reported as missing a
	// Workload Identity pool at mint.
	broker := &store.RuntimeBroker{
		ID:                      "b1",
		Name:                    "broker-a",
		Capabilities:            &store.BrokerCapabilities{WITargetsV1: true},
		WorkloadIdentityTargets: []store.WorkloadIdentityTarget{{Profile: "create-only", Pool: "", Namespace: "agents", KSACreation: true}},
		RuntimeTarget:           &api.RuntimeTargetDescriptor{ID: "rt-1", Type: "kubernetes", DisplayName: "GKE"},
	}
	plan := WorkloadIdentityMintPlanFor([]*store.RuntimeBroker{broker})
	assert.Empty(t, plan.PlanTargets())
	require.Len(t, plan.PlanMissing(), 1)
	assert.Equal(t, []string{"broker-a"}, plan.PlanMissing()[0].ProfileNames())
}

func ksaCreatableTestBroker(now time.Time, ksaCreation bool, mappings ...store.BrokerProfileSAMapping) *store.RuntimeBroker {
	_ = mappings
	reportedAt := now.Add(-time.Minute)
	var wiTargets []store.WorkloadIdentityTarget
	if ksaCreation {
		wiTargets = []store.WorkloadIdentityTarget{{
			Profile:     "gke",
			Pool:        "cluster-project.svc.id.goog",
			Namespace:   "wi-agents",
			KSACreation: true,
		}}
	}
	return &store.RuntimeBroker{
		ID:                      "b1",
		Name:                    "broker-a",
		LastHeartbeat:           reportedAt,
		Capabilities:            &store.BrokerCapabilities{WITargetsV1: true},
		WorkloadIdentityTargets: wiTargets,
		RuntimeTarget:           &api.RuntimeTargetDescriptor{ID: "rt-1", Type: "kubernetes", DisplayName: "GKE"},
	}
}

func ksaCreatableTestProfile(now time.Time, mappings ...store.BrokerProfileSAMapping) *store.BrokerProfile {
	reportedAt := now.Add(-time.Minute)
	return &store.BrokerProfile{
		Name:                   "gke",
		Type:                   "kubernetes",
		MappingsReported:       true,
		MappingsComplete:       true,
		MappingsReportVersion:  api.BrokerSAReportVersion,
		MappingsReportedAt:     &reportedAt,
		ServiceAccountMappings: mappings,
	}
}

func TestProfileSAMappingDecision_Creatable(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	const gsa = "scion-worker@hub-proj.iam.gserviceaccount.com"

	t.Run("creatable when complete, fresh, ksaCreation true, and allowCreate true", func(t *testing.T) {
		p := ksaCreatableTestProfile(now)
		d := ProfileSAMappingDecisionOnWithCreate("broker-a", p, gsa, true, true, "wi-agents", now)
		assert.Equal(t, SAMappingStateCreatable, d.State)
		assert.Equal(t, "wi-agents", d.Namespace)
	})

	t.Run("not_mapped when allowCreate is false (experiment off or BYO GSA)", func(t *testing.T) {
		p := ksaCreatableTestProfile(now)
		d := ProfileSAMappingDecisionOnWithCreate("broker-a", p, gsa, false, true, "wi-agents", now)
		assert.Equal(t, SAMappingStateNotMapped, d.State)
	})

	t.Run("not_mapped when broker ksaCreation is false", func(t *testing.T) {
		p := ksaCreatableTestProfile(now)
		d := ProfileSAMappingDecisionOnWithCreate("broker-a", p, gsa, true, false, "", now)
		assert.Equal(t, SAMappingStateNotMapped, d.State)
	})

	t.Run("mapped wins over creatable when GSA is already in ServiceAccountMappings", func(t *testing.T) {
		p := ksaCreatableTestProfile(now, store.BrokerProfileSAMapping{
			GSA: gsa, KSA: "existing-ksa", Namespace: "wi-agents", Source: api.BrokerKSASourceDiscovered,
		})
		d := ProfileSAMappingDecisionOnWithCreate("broker-a", p, gsa, true, true, "wi-agents", now)
		assert.Equal(t, SAMappingStateMapped, d.State)
	})

	t.Run("unknown stays unknown even when ksaCreation and allowCreate are true", func(t *testing.T) {
		p := ksaCreatableTestProfile(now)
		p.MappingsComplete = false
		d := ProfileSAMappingDecisionOnWithCreate("broker-a", p, gsa, true, true, "wi-agents", now)
		assert.Equal(t, SAMappingStateUnknown, d.State)
		assert.Equal(t, SAMappingReasonReportIncomplete, d.Reason)
	})
}

func TestStatusView_CreatableFlatBroker_WorkloadIdentityBoundAndNotBound(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	withWIBindingClock(t, now)

	const (
		mintedGSA      = "scion-minted@hub-proj.iam.gserviceaccount.com"
		expectedMember = "serviceAccount:cluster-project.svc.id.goog[wi-agents/scion-minted]"
	)

	b := ksaCreatableTestBroker(now, true)
	sa := &store.GCPServiceAccount{
		ID:                 "sa-minted",
		Scope:              store.ScopeProject,
		ScopeID:            "proj-1",
		Email:              mintedGSA,
		ProjectID:          "hub-proj",
		Verified:           true,
		VerificationStatus: store.GCPVerificationVerified,
		Managed:            true,
	}

	t.Run("Workload Identity binding bound checks conventional KSA and nextStep is none", func(t *testing.T) {
		admin := &wiReadStubAdmin{
			membersFn: func(int, string, string) ([]string, error) {
				return []string{expectedMember}, nil
			},
		}
		deps := newUnitDeps()
		deps.iamAdmin = admin
		svc := New(deps)
		binding := svc.EvaluateWorkloadIdentityStatus(context.Background(), sa, []*store.RuntimeBroker{b}, nil, now)
		step := GcpSANextStepForBinding(true, nil, nil, binding)

		assert.Equal(t, GCPSABindingBound, binding.State)
		require.Len(t, binding.Targets, 1)
		assert.Equal(t, "scion-minted", binding.Targets[0].KSA)
		assert.Equal(t, expectedMember, binding.Targets[0].Member)
		assert.Equal(t, GCPSABindingBound, binding.Targets[0].State)

		assert.Equal(t, GCPSANextStepNone, step.Code)
		assert.Equal(t, "Nothing missing that the hub can check.", step.Message)
	})

	t.Run("Workload Identity binding not_bound returns not_bound grant step", func(t *testing.T) {
		admin := &wiReadStubAdmin{
			membersFn: func(int, string, string) ([]string, error) {
				return nil, nil
			},
		}
		deps := newUnitDeps()
		deps.iamAdmin = admin
		svc := New(deps)
		binding := svc.EvaluateWorkloadIdentityStatus(context.Background(), sa, []*store.RuntimeBroker{b}, nil, now)
		step := GcpSANextStepForBinding(true, nil, nil, binding)

		assert.Equal(t, GCPSABindingNotBound, binding.State)
		require.Len(t, binding.Targets, 1)
		assert.Equal(t, "scion-minted", binding.Targets[0].KSA)
		assert.Equal(t, expectedMember, binding.Targets[0].Member)
		assert.Equal(t, GCPSABindingNotBound, binding.Targets[0].State)
		assert.Contains(t, binding.Targets[0].ManualStep, expectedMember)

		assert.Equal(t, GCPSANextStepNotBound, step.Code)
		assert.Contains(t, step.Message, expectedMember)
		assert.Contains(t, step.Message, "gcloud iam service-accounts add-iam-policy-binding")
	})
}
