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
		Profiles:                []store.BrokerProfile{{Name: "create-only", Type: "kubernetes"}},
	}
	plan := WorkloadIdentityMintPlanFor([]*store.RuntimeBroker{broker})
	assert.Empty(t, plan.PlanTargets())
	require.Len(t, plan.PlanMissing(), 1)
	assert.Equal(t, []string{"broker-a/create-only"}, plan.PlanMissing()[0].ProfileNames())
}

func ksaCreatableTestBroker(now time.Time, ksaCreation bool, mappings ...store.BrokerProfileSAMapping) *store.RuntimeBroker {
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
		Profiles: []store.BrokerProfile{{
			Name:                   "gke",
			Type:                   "kubernetes",
			MappingsReported:       true,
			MappingsComplete:       true,
			MappingsReportVersion:  api.BrokerSAReportVersion,
			MappingsReportedAt:     &reportedAt,
			ServiceAccountMappings: mappings,
		}},
	}
}

func TestProfileSAMappingDecision_Creatable(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	const gsa = "scion-worker@hub-proj.iam.gserviceaccount.com"

	t.Run("creatable when complete, fresh, ksaCreation true, and allowCreate true", func(t *testing.T) {
		b := ksaCreatableTestBroker(now, true)
		d := ProfileSAMappingDecisionWithCreate(b, "gke", gsa, true, now)
		assert.Equal(t, SAMappingStateCreatable, d.State)
		assert.Equal(t, "wi-agents", d.Namespace)
		assert.Nil(t, KubernetesIdentityNotMappedWithCreate(b, "gke", &store.GCPIdentityConfig{
			MetadataMode:        store.GCPMetadataModeAssign,
			ServiceAccountEmail: gsa,
		}, true, now))
	})

	t.Run("not_mapped when allowCreate is false (experiment off or BYO GSA)", func(t *testing.T) {
		b := ksaCreatableTestBroker(now, true)
		d := ProfileSAMappingDecisionWithCreate(b, "gke", gsa, false, now)
		assert.Equal(t, SAMappingStateNotMapped, d.State)
		assert.NotNil(t, KubernetesIdentityNotMappedWithCreate(b, "gke", &store.GCPIdentityConfig{
			MetadataMode:        store.GCPMetadataModeAssign,
			ServiceAccountEmail: gsa,
		}, false, now))
	})

	t.Run("not_mapped when broker ksaCreation is false", func(t *testing.T) {
		b := ksaCreatableTestBroker(now, false)
		d := ProfileSAMappingDecisionWithCreate(b, "gke", gsa, true, now)
		assert.Equal(t, SAMappingStateNotMapped, d.State)
	})

	t.Run("mapped wins over creatable when GSA is already in ServiceAccountMappings", func(t *testing.T) {
		b := ksaCreatableTestBroker(now, true, store.BrokerProfileSAMapping{
			GSA: gsa, KSA: "existing-ksa", Namespace: "wi-agents", Source: api.BrokerKSASourceDiscovered,
		})
		d := ProfileSAMappingDecisionWithCreate(b, "gke", gsa, true, now)
		assert.Equal(t, SAMappingStateMapped, d.State)
	})

	t.Run("unknown stays unknown even when ksaCreation and allowCreate are true", func(t *testing.T) {
		b := ksaCreatableTestBroker(now, true)
		b.Profiles[0].MappingsComplete = false
		d := ProfileSAMappingDecisionWithCreate(b, "gke", gsa, true, now)
		assert.Equal(t, SAMappingStateUnknown, d.State)
		assert.Equal(t, SAMappingReasonReportIncomplete, d.Reason)
	})
}

func TestAssignStatusAndStatusViewAndWarnings_Creatable(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	const mintedGSA = "scion-minted@hub-proj.iam.gserviceaccount.com"
	const byoGSA = "byo@other-proj.iam.gserviceaccount.com"

	b := ksaCreatableTestBroker(now, true)
	ab := AssignStatusBrokerFor(b)

	mintedAssign := AssignStatusForWithCreate(ab, "gke", mintedGSA, true, now)
	assert.Equal(t, SAMappingStateCreatable, mintedAssign.State)
	assert.Equal(t, "wi-agents", mintedAssign.Namespace)
	assert.Contains(t, mintedAssign.Message, "KSA created at start:")

	byoAssign := AssignStatusForWithCreate(ab, "gke", byoGSA, false, now)
	assert.Equal(t, SAMappingStateNotMapped, byoAssign.State)

	svc := New(newUnitDeps())
	rows := svc.BrokerKubernetesProfileMappings([]*store.RuntimeBroker{b})
	require.Len(t, rows, 1)

	mappings := GcpSAProfileMappingsFor(mintedGSA, true, rows, now)
	require.Len(t, mappings, 1)
	assert.Equal(t, GCPSAMappingCreatable, mappings[0].State)
	assert.Equal(t, "scion-minted", mappings[0].KubernetesServiceAccount)
	assert.Equal(t, "wi-agents", mappings[0].Namespace)
	assert.Equal(t, api.BrokerKSASourceCreated, mappings[0].Source)

	step := GcpSANextStepForBinding(true, mappings, []GCPServiceAccountDefault{{Kind: GCPSADefaultProfile, Profile: "gke"}}, GCPServiceAccountBinding{
		State:  GCPSABindingUnknown,
		Reason: GCPSABindingReasonNotChecked,
	})
	assert.Equal(t, GCPSANextStepNone, step.Code, "creatable profile must not report a missing mapping nextStep")

	mappedCount, reportedCount, _ := GcpSAMappedCountFor(mintedGSA, true, rows, now)
	assert.Equal(t, 1, mappedCount)
	assert.Equal(t, 1, reportedCount)

	view := ProjectSAMappingViewFrom(rows)
	mintedSA := &store.GCPServiceAccount{Scope: store.ScopeProject, ScopeID: "p1", Email: mintedGSA, Managed: true}
	byoSA := &store.GCPServiceAccount{Scope: store.ScopeProject, ScopeID: "p1", Email: byoGSA, Managed: false}

	warnsOn := view.WarningsAtWithExperiment([]*store.GCPServiceAccount{mintedSA, byoSA}, true, now)
	require.Len(t, warnsOn, 1, "only BYO GSA should warn when experiment is on and profile has ksaCreation")
	assert.Contains(t, warnsOn[0], byoGSA)

	warnsOff := view.WarningsAtWithExperiment([]*store.GCPServiceAccount{mintedSA, byoSA}, false, now)
	assert.Len(t, warnsOff, 2, "both GSAs warn when experiment is off")
}

func TestStatusView_CreatableProfile_WorkloadIdentityBoundAndNotBound(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	withWIBindingClock(t, now)

	const (
		mintedGSA      = "scion-minted@hub-proj.iam.gserviceaccount.com"
		expectedMember = "serviceAccount:cluster-project.svc.id.goog[wi-agents/scion-minted]"
	)

	b := ksaCreatableTestBroker(now, true)
	ab := AssignStatusBrokerFor(b)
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
	defaults := []GCPServiceAccountDefault{{Kind: GCPSADefaultProfile, Profile: "gke"}}

	t.Run("creatable profile with Workload Identity binding bound checks conventional KSA and nextStep is none", func(t *testing.T) {
		admin := &wiReadStubAdmin{
			membersFn: func(int, string, string) ([]string, error) {
				return []string{expectedMember}, nil
			},
		}
		deps := newUnitDeps()
		deps.iamAdmin = admin
		svc := New(deps)
		rows := svc.BrokerKubernetesProfileMappings([]*store.RuntimeBroker{b})
		mappings := GcpSAProfileMappingsFor(mintedGSA, true, rows, now)
		binding := svc.EvaluateWorkloadIdentityStatus(context.Background(), sa, []*store.RuntimeBroker{b}, mappings, now)
		step := GcpSANextStepForBinding(true, mappings, defaults, binding)

		assign := AssignStatusForWithCreate(ab, "gke", mintedGSA, true, now)
		assert.Equal(t, SAMappingStateCreatable, assign.State)
		assert.Contains(t, assign.Message, "KSA created at start:")

		require.Len(t, mappings, 1)
		assert.Equal(t, GCPSAMappingCreatable, mappings[0].State)
		assert.Equal(t, "scion-minted", mappings[0].KubernetesServiceAccount)
		assert.Equal(t, "wi-agents", mappings[0].Namespace)
		assert.Equal(t, api.BrokerKSASourceCreated, mappings[0].Source)
		require.NotNil(t, mappings[0].WorkloadIdentityBinding)
		assert.Equal(t, GCPSABindingBound, mappings[0].WorkloadIdentityBinding.State)
		assert.Equal(t, expectedMember, mappings[0].WorkloadIdentityBinding.Member)
		assert.Empty(t, mappings[0].WorkloadIdentityBinding.ManualStep)

		assert.Equal(t, GCPSABindingBound, binding.State)
		require.Len(t, binding.Targets, 1)
		assert.Equal(t, "scion-minted", binding.Targets[0].KSA)
		assert.Equal(t, expectedMember, binding.Targets[0].Member)
		assert.Equal(t, GCPSABindingBound, binding.Targets[0].State)

		assert.Equal(t, GCPSANextStepNone, step.Code)
		assert.Equal(t, "Nothing missing that the hub can check.", step.Message)
	})

	t.Run("creatable profile with Workload Identity binding not_bound keeps KSA created at start and returns not_bound grant step", func(t *testing.T) {
		admin := &wiReadStubAdmin{
			membersFn: func(int, string, string) ([]string, error) {
				return nil, nil
			},
		}
		deps := newUnitDeps()
		deps.iamAdmin = admin
		svc := New(deps)
		rows := svc.BrokerKubernetesProfileMappings([]*store.RuntimeBroker{b})
		mappings := GcpSAProfileMappingsFor(mintedGSA, true, rows, now)
		binding := svc.EvaluateWorkloadIdentityStatus(context.Background(), sa, []*store.RuntimeBroker{b}, mappings, now)
		step := GcpSANextStepForBinding(true, mappings, defaults, binding)

		assign := AssignStatusForWithCreate(ab, "gke", mintedGSA, true, now)
		assert.Equal(t, SAMappingStateCreatable, assign.State)
		assert.Contains(t, assign.Message, "KSA created at start:")

		require.Len(t, mappings, 1)
		assert.Equal(t, GCPSAMappingCreatable, mappings[0].State)
		assert.Equal(t, "scion-minted", mappings[0].KubernetesServiceAccount)
		require.NotNil(t, mappings[0].WorkloadIdentityBinding)
		assert.Equal(t, GCPSABindingNotBound, mappings[0].WorkloadIdentityBinding.State)
		assert.Equal(t, expectedMember, mappings[0].WorkloadIdentityBinding.Member)
		assert.Contains(t, mappings[0].WorkloadIdentityBinding.ManualStep, expectedMember)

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
