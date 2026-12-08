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

package gcp

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/googleapi"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestK8sWorkloadIdentitySetupExperiment_Registered(t *testing.T) {
	exp, ok := experiments.Default().Lookup(experiments.K8sWorkloadIdentitySetup)
	require.True(t, ok)
	assert.False(t, exp.Default)
	assert.ElementsMatch(t, []experiments.Layer{experiments.LayerServer, experiments.LayerWeb}, exp.Layers)
}

// Experiment on: the mint grants the Workload Identity role for every
// serving Kubernetes target in one write, reports each target, and leaves
// the required grants unchanged.
func TestMintGCPServiceAccount_WorkloadIdentityBindings(t *testing.T) {
	deps, svc, s, mock, admin, adminIdent := setupWIMintEnv(t)
	audit := &recordingGCPAuditSink{}
	deps.audit = audit
	setWorkloadIdentitySetupExperiment(deps, true)
	projectID := seedGCPProject(t, s, hubtestutil.TID("proj-wi-bindings"), "test-project-sa", "test-project-sa", admin.ID).ID
	a := addProviderBroker(t, s, projectID, "a", k8sProfile("gke", false), k8sProfile("gke-dev", false))
	setWorkloadIdentityTargets(t, s, a.ID, true, []store.WorkloadIdentityTarget{
		{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"},
	})
	old := addProviderBroker(t, s, projectID, "old", k8sProfile("k8s", false))
	_ = old

	resp, _ := mintForWI(t, deps, svc, adminIdent, projectID)
	assert.True(t, resp.Verified)
	assert.Equal(t, "scion-wi-test@test-hub-project.iam.gserviceaccount.com", resp.Email)

	require.Len(t, mock.addMembersCalls, 1, "one policy write")
	assert.Equal(t, mockAddRoleMembersCall{
		SAEmail: resp.Email, Role: "roles/iam.workloadIdentityUser",
		Members: []string{"serviceAccount:cluster-project.svc.id.goog[agents/scion-wi-test]"},
	}, mock.addMembersCalls[0])
	require.Len(t, mock.iamPolicies, 2, "the required grants are unchanged")

	require.Len(t, resp.WorkloadIdentityBindings, 3)
	assert.Equal(t, api.WorkloadIdentityBinding{
		Pool: "cluster-project.svc.id.goog", Namespace: "agents", KSA: "scion-wi-test",
		Member:   "serviceAccount:cluster-project.svc.id.goog[agents/scion-wi-test]",
		Profiles: []string{"a/gke"}, State: api.WorkloadIdentityBindingBound,
	}, resp.WorkloadIdentityBindings[0])
	assert.Equal(t, []string{"a/gke-dev"}, resp.WorkloadIdentityBindings[1].Profiles)
	assert.Equal(t, api.WorkloadIdentityReasonNoPool, resp.WorkloadIdentityBindings[1].Reason)
	assert.Equal(t, []string{"old/k8s"}, resp.WorkloadIdentityBindings[2].Profiles)
	assert.Contains(t, resp.WorkloadIdentityBindings[2].Detail, "does not report", "a broker without wi_targets_v1")

	wiEvents := wiAuditEvents(audit.tokenEvents)
	require.Len(t, wiEvents, 3)
	assert.True(t, wiEvents[0].Success)
	assert.Equal(t, projectID, wiEvents[0].ProjectID)
	assert.Equal(t, "serviceAccount:cluster-project.svc.id.goog[agents/scion-wi-test]", wiEvents[0].Member)
	assert.Empty(t, wiEvents[0].FailReason)
	assert.False(t, wiEvents[1].Success)
	assert.Equal(t, "no_workload_identity_pool a/gke-dev", wiEvents[1].FailReason)
}

// A failed grant never fails the mint: the account is stored verified and
// the entry says why and how to fix it.
func TestMintGCPServiceAccount_WorkloadIdentityGrantFailureKeepsMint(t *testing.T) {
	deps, svc, s, mock, admin, adminIdent := setupWIMintEnv(t)
	setWorkloadIdentitySetupExperiment(deps, true)
	mock.addMembersErr = func(int, []string) error {
		return &googleapi.Error{Code: http.StatusForbidden, Message: "denied"}
	}
	projectID := seedGCPProject(t, s, hubtestutil.TID("proj-wi-grant-fail"), "test-project-sa", "test-project-sa", admin.ID).ID
	a := addProviderBroker(t, s, projectID, "a", k8sProfile("gke", false))
	setWorkloadIdentityTargets(t, s, a.ID, true, []store.WorkloadIdentityTarget{
		{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"},
	})

	resp, _ := mintForWI(t, deps, svc, adminIdent, projectID)
	assert.True(t, resp.Verified)
	assert.Empty(t, mock.deletedSAs, "the account is not cleaned up")
	stored, err := s.GetGCPServiceAccount(context.Background(), resp.ID)
	require.NoError(t, err)
	assert.True(t, stored.Verified)
	require.Len(t, resp.WorkloadIdentityBindings, 1)
	b := resp.WorkloadIdentityBindings[0]
	assert.Equal(t, api.WorkloadIdentityBindingSkipped, b.State)
	assert.Equal(t, api.WorkloadIdentityReasonPermissionDenied, b.Reason)
	assert.Contains(t, b.ManualStep, "gcloud iam service-accounts add-iam-policy-binding '"+resp.Email+"'")
}

// Experiment off: no Workload Identity call and no response field, exactly
// as before.
func TestMintGCPServiceAccount_WorkloadIdentityExperimentOff(t *testing.T) {
	deps, svc, s, mock, admin, adminIdent := setupWIMintEnv(t)
	setWorkloadIdentitySetupExperiment(deps, false)
	projectID := seedGCPProject(t, s, hubtestutil.TID("proj-wi-off"), "test-project-sa", "test-project-sa", admin.ID).ID
	a := addProviderBroker(t, s, projectID, "a", k8sProfile("gke", false))
	setWorkloadIdentityTargets(t, s, a.ID, true, []store.WorkloadIdentityTarget{
		{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"},
	})

	_, body := mintForWI(t, deps, svc, adminIdent, projectID)
	assert.Empty(t, mock.addMembersCalls)
	assert.NotContains(t, body, "workloadIdentityBindings")
}

// Experiment on, but no Kubernetes target: no call and no field.
func TestMintGCPServiceAccount_WorkloadIdentityNoKubernetesTargets(t *testing.T) {
	deps, svc, s, mock, admin, adminIdent := setupWIMintEnv(t)
	setWorkloadIdentitySetupExperiment(deps, true)
	projectID := seedGCPProject(t, s, hubtestutil.TID("proj-wi-no-k8s"), "test-project-sa", "test-project-sa", admin.ID).ID
	addProviderBroker(t, s, projectID, "a", store.BrokerProfile{Name: "local", Type: "docker"})

	_, body := mintForWI(t, deps, svc, adminIdent, projectID)
	assert.Empty(t, mock.addMembersCalls)
	assert.NotContains(t, body, "workloadIdentityBindings")
}

func TestMintHubScopedGCPServiceAccount_WorkloadIdentityGrantFailureKeepsMint(t *testing.T) {
	deps, svc, s, mock, _, adminIdent := setupWIMintEnv(t)
	setWorkloadIdentitySetupExperiment(deps, true)
	mock.addMembersErr = func(int, []string) error {
		return &googleapi.Error{Code: http.StatusForbidden, Message: "denied"}
	}
	b := addStandaloneBroker(t, s, "a", k8sProfile("gke", false))
	setWorkloadIdentityTargets(t, s, b.ID, true, []store.WorkloadIdentityTarget{
		{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"},
	})

	resp, _ := mintHubForWI(t, deps, svc, adminIdent)
	assert.True(t, resp.Verified)
	assert.True(t, resp.Managed)
	assert.Equal(t, store.ScopeHub, resp.Scope)
	assert.Empty(t, mock.deletedSAs, "the account is not cleaned up")
	stored, err := s.GetGCPServiceAccount(context.Background(), resp.ID)
	require.NoError(t, err)
	assert.True(t, stored.Verified)
	require.Len(t, resp.WorkloadIdentityBindings, 1)
	entry := resp.WorkloadIdentityBindings[0]
	assert.Equal(t, api.WorkloadIdentityBindingSkipped, entry.State)
	assert.Equal(t, api.WorkloadIdentityReasonPermissionDenied, entry.Reason)
	assert.Contains(t, entry.ManualStep, "gcloud iam service-accounts add-iam-policy-binding '"+resp.Email+"'")
}

func TestMintHubScopedGCPServiceAccount_WorkloadIdentityExperimentOff(t *testing.T) {
	deps, svc, s, mock, _, adminIdent := setupWIMintEnv(t)
	setWorkloadIdentitySetupExperiment(deps, false)
	b := addStandaloneBroker(t, s, "a", k8sProfile("gke", false))
	setWorkloadIdentityTargets(t, s, b.ID, true, []store.WorkloadIdentityTarget{
		{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"},
	})

	_, body := mintHubForWI(t, deps, svc, adminIdent)
	assert.Empty(t, mock.addMembersCalls)
	assert.NotContains(t, body, "workloadIdentityBindings")
}

func TestMintHubScopedGCPServiceAccount_WorkloadIdentityNoKubernetesTargets(t *testing.T) {
	deps, svc, s, mock, _, adminIdent := setupWIMintEnv(t)
	setWorkloadIdentitySetupExperiment(deps, true)
	addStandaloneBroker(t, s, "a", store.BrokerProfile{Name: "local", Type: "docker"})

	_, body := mintHubForWI(t, deps, svc, adminIdent)
	assert.Empty(t, mock.addMembersCalls)
	assert.NotContains(t, body, "workloadIdentityBindings")
}

// Each mint reads its broker set once and reuses it for both the Workload
// Identity plan and the SA mapping warnings.
func TestMintGCPServiceAccount_BrokerListReusedForWarnings(t *testing.T) {
	t.Run("project scope", func(t *testing.T) {
		var providersReads, brokerGets atomic.Int32
		deps, svc, s, mock, admin, adminIdent, fault := setupWIMintEnvWithFault(t, func(h *hubstorefakes.HookStore) {
			h.OnGetProjectProviders = func(ctx context.Context, projectID string) ([]store.ProjectProvider, error) {
				providersReads.Add(1)
				return h.Store.GetProjectProviders(ctx, projectID)
			}
			h.OnGetRuntimeBroker = func(ctx context.Context, id string) (*store.RuntimeBroker, error) {
				brokerGets.Add(1)
				return h.Store.GetRuntimeBroker(ctx, id)
			}
		})
		setWorkloadIdentitySetupExperiment(deps, true)
		projectID := seedGCPProject(t, s, hubtestutil.TID("proj-wi-reuse"), "test-project-sa", "test-project-sa", admin.ID).ID
		b := addProviderBroker(t, s, projectID, "a", authoritativeProfile("gke", mappedGSA))
		setWorkloadIdentityTargets(t, s, b.ID, true, []store.WorkloadIdentityTarget{
			{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"},
		})

		fault.Arm()
		resp, _ := mintForWI(t, deps, svc, adminIdent, projectID)
		assert.Len(t, mock.addMembersCalls, 1)
		require.Len(t, resp.WorkloadIdentityBindings, 1)
		assert.Equal(t, api.WorkloadIdentityBindingBound, resp.WorkloadIdentityBindings[0].State)
		require.Len(t, resp.Warnings, 1, "unmapped warning still produced from the reused broker list")
		assert.Contains(t, resp.Warnings[0], resp.Email)
		assert.Equal(t, int32(1), providersReads.Load(), "GetProjectProviders called once")
		assert.Equal(t, int32(1), brokerGets.Load(), "GetRuntimeBroker called once")
	})

	t.Run("hub scope", func(t *testing.T) {
		var brokerLists atomic.Int32
		deps, svc, s, mock, _, adminIdent, fault := setupWIMintEnvWithFault(t, func(h *hubstorefakes.HookStore) {
			h.OnListRuntimeBrokers = func(ctx context.Context, filter store.RuntimeBrokerFilter, opts store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
				brokerLists.Add(1)
				return h.Store.ListRuntimeBrokers(ctx, filter, opts)
			}
		})
		setWorkloadIdentitySetupExperiment(deps, true)
		b := addStandaloneBroker(t, s, "a", authoritativeProfile("gke", mappedGSA))
		setWorkloadIdentityTargets(t, s, b.ID, true, []store.WorkloadIdentityTarget{
			{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"},
		})

		fault.Arm()
		resp, _ := mintHubForWI(t, deps, svc, adminIdent)
		assert.Len(t, mock.addMembersCalls, 1)
		require.Len(t, resp.WorkloadIdentityBindings, 1)
		assert.Equal(t, api.WorkloadIdentityBindingBound, resp.WorkloadIdentityBindings[0].State)
		require.Len(t, resp.Warnings, 1, "unmapped hub warning still produced from the reused broker list")
		assert.Contains(t, resp.Warnings[0], "of this hub")
		assert.Equal(t, int32(1), brokerLists.Load(), "ListRuntimeBrokers called once")
	})

	t.Run("hub scope broker list failure still mints", func(t *testing.T) {
		var failListBrokers atomic.Bool
		deps, svc, s, _, _, adminIdent, fault := setupWIMintEnvWithFault(t, func(h *hubstorefakes.HookStore) {
			h.OnListRuntimeBrokers = func(ctx context.Context, filter store.RuntimeBrokerFilter, opts store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
				if failListBrokers.Load() {
					return nil, errors.New("broker listing failed")
				}
				return h.Store.ListRuntimeBrokers(ctx, filter, opts)
			}
		})
		setWorkloadIdentitySetupExperiment(deps, true)
		addStandaloneBroker(t, s, "a", authoritativeProfile("gke", mappedGSA))

		failListBrokers.Store(true)
		fault.Arm()
		resp, _ := mintHubForWI(t, deps, svc, adminIdent)
		assert.True(t, resp.Verified)
	})
}
