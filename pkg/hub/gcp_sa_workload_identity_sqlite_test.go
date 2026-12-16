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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// setWorkloadIdentitySetupExperiment turns hub.k8s_workload_identity_setup
// on or off on srv by replacing its registry; every other experiment keeps
// its registered default.
func setWorkloadIdentitySetupExperiment(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.K8sWorkloadIdentitySetup {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.Equal(t, on, srv.experimentEnabled(experiments.K8sWorkloadIdentitySetup))
}

func setWorkloadIdentityTargets(t *testing.T, s store.Store, brokerID string, caps bool, targets []store.WorkloadIdentityTarget) {
	t.Helper()
	require.NoError(t, s.RefreshRuntimeBrokerState(context.Background(), brokerID, func(b *store.RuntimeBroker) bool {
		b.WorkloadIdentityTargets = targets
		if caps {
			b.Capabilities = &store.BrokerCapabilities{WITargetsV1: true}
		}
		return true
	}))
}

type wiMintResponse struct {
	store.GCPServiceAccount
	Warnings                 []string                      `json:"warnings"`
	WorkloadIdentityBindings []api.WorkloadIdentityBinding `json:"workloadIdentityBindings"`
}

func mintHubForWI(t *testing.T, srv *Server, admin *store.User) (wiMintResponse, string) {
	t.Helper()
	rec := doRequestAsUser(t, srv, admin, http.MethodPost,
		"/api/v1/gcp-service-accounts/mint?scope=hub",
		map[string]string{"account_id": "wi-hub"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var resp wiMintResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp, rec.Body.String()
}

func addStandaloneBroker(t *testing.T, s store.Store, name string, profiles ...store.BrokerProfile) *store.RuntimeBroker {
	t.Helper()
	b := &store.RuntimeBroker{
		ID:       tid("wi-hub-" + name + "-" + t.Name()),
		Name:     name,
		Slug:     "wi-hub-" + name + "-" + tidSlugSafe(t.Name()),
		Endpoint: "http://localhost:9800",
		Status:   store.BrokerStatusOnline,
	}
	if len(profiles) > 0 && profiles[0].Type != "" {
		b.RuntimeTarget = &api.RuntimeTargetDescriptor{ID: tid("rt-wi-hub-" + name + "-" + t.Name()), Type: profiles[0].Type, DisplayName: name}
	}
	require.NoError(t, s.CreateRuntimeBroker(context.Background(), b))
	return b
}

func wiAuditEvents(events []*GCPTokenEvent) []*GCPTokenEvent {
	var out []*GCPTokenEvent
	for _, e := range events {
		if e.EventType == GCPTokenEventWIBinding {
			out = append(out, e)
		}
	}
	return out
}

// End to end through the heartbeat handler: the targets and the capability
// are stored, a heartbeat without the field keeps them, an empty list
// replaces them, and a flat row keeps its targets without a profile.
func TestBrokerHeartbeat_WorkloadIdentityTargetsPersisted(t *testing.T) {
	srv, s, projectID := newMappingProject(t)
	b := addProviderBroker(t, s, projectID, "b", k8sProfile("gke", false))
	load := func(id string) *store.RuntimeBroker {
		t.Helper()
		got, err := s.GetRuntimeBroker(context.Background(), id)
		require.NoError(t, err)
		return got
	}
	assert.Nil(t, load(b.ID).WorkloadIdentityTargets, "never reported")

	targets := []store.WorkloadIdentityTarget{{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"}}
	wiHeartbeatAsBroker(t, srv, b.ID, brokerHeartbeatRequest{
		Status:                  "online",
		Capabilities:            &store.BrokerCapabilities{WITargetsV1: true},
		WorkloadIdentityTargets: &targets,
	})
	got := load(b.ID)
	assert.Equal(t, targets, got.WorkloadIdentityTargets)
	require.NotNil(t, got.Capabilities)
	assert.True(t, got.Capabilities.WITargetsV1)

	wiHeartbeatAsBroker(t, srv, b.ID, brokerHeartbeatRequest{Status: "online"})
	assert.Equal(t, targets, load(b.ID).WorkloadIdentityTargets, "an omitted field keeps the stored list")

	none := []store.WorkloadIdentityTarget{}
	wiHeartbeatAsBroker(t, srv, b.ID, brokerHeartbeatRequest{Status: "online", WorkloadIdentityTargets: &none})
	got = load(b.ID)
	require.NotNil(t, got.WorkloadIdentityTargets, "an empty report is stored as empty, not as never reported")
	assert.Empty(t, got.WorkloadIdentityTargets)

	// Malformed entries are not stored; the valid one is.
	mixed := []store.WorkloadIdentityTarget{
		{Profile: "gke", Pool: "$(curl x|sh).svc.id.goog", Namespace: "agents"},
		{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "a$(id)"},
		{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"},
	}
	wiHeartbeatAsBroker(t, srv, b.ID, brokerHeartbeatRequest{Status: "online", WorkloadIdentityTargets: &mixed})
	assert.Equal(t, []store.WorkloadIdentityTarget{{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"}},
		load(b.ID).WorkloadIdentityTargets, "malformed pool and namespace are dropped at ingest")

	// A null field (unreadable settings) keeps the stored list too.
	wiHeartbeatAsBroker(t, srv, b.ID, json.RawMessage(`{"status":"online","workloadIdentityTargets":null}`))
	assert.NotNil(t, load(b.ID).WorkloadIdentityTargets)
}

// Workload Identity targets come only from the broker's own credentials: a
// user heartbeat (the dev user holds broker.update here and is admitted)
// leaves the stored targets unchanged, so a hub user cannot choose the pool
// or namespace a mint binds.
func TestBrokerHeartbeat_WorkloadIdentityTargetsIgnoredFromUser(t *testing.T) {
	srv, s, projectID := newMappingProject(t)
	b := addProviderBroker(t, s, projectID, "b", k8sProfile("gke", false))
	targets := []store.WorkloadIdentityTarget{{Profile: "gke", Pool: "cluster-project.svc.id.goog", Namespace: "agents"}}
	wiHeartbeatAsBroker(t, srv, b.ID, brokerHeartbeatRequest{Status: "online", WorkloadIdentityTargets: &targets})

	hostile := []store.WorkloadIdentityTarget{{Profile: "gke", Pool: "attacker-proj.svc.id.goog", Namespace: "x"}}
	postHeartbeat(t, srv, b.ID, brokerHeartbeatRequest{Status: "online", WorkloadIdentityTargets: &hostile})
	assert.Equal(t, targets, wiLoadBroker(t, s, b.ID).WorkloadIdentityTargets, "a user heartbeat does not change the stored targets")

	none := []store.WorkloadIdentityTarget{}
	postHeartbeat(t, srv, b.ID, brokerHeartbeatRequest{Status: "online", WorkloadIdentityTargets: &none})
	assert.Equal(t, targets, wiLoadBroker(t, s, b.ID).WorkloadIdentityTargets, "nor clear them")

	// A row that never received targets stays never-reported.
	c := addProviderBroker(t, s, projectID, "c", k8sProfile("gke", false))
	postHeartbeat(t, srv, c.ID, brokerHeartbeatRequest{Status: "online", WorkloadIdentityTargets: &hostile})
	assert.Nil(t, wiLoadBroker(t, s, c.ID).WorkloadIdentityTargets)
}

func TestBrokerHeartbeat_WorkloadIdentityTargetsFlatRowDropsProfile(t *testing.T) {
	srv, s, projectID := newMappingProject(t)
	ctx := context.Background()
	b := &store.RuntimeBroker{
		ID: tid("wi-flat" + t.Name()), Name: "flat-wi", Slug: "flat-wi-" + tidSlugSafe(t.Name()),
		Endpoint: "http://localhost:9800", Status: store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-flat-wi", Type: "kubernetes", DisplayName: "gke"},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, b))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{ProjectID: projectID, BrokerID: b.ID, BrokerName: b.Name, Status: b.Status}))
	require.True(t, wiLoadBroker(t, s, b.ID).IsFlat())

	targets := []store.WorkloadIdentityTarget{{Profile: "ignored", Pool: "cluster-project.svc.id.goog", Namespace: "agents"}}
	wiHeartbeatAsBroker(t, srv, b.ID, brokerHeartbeatRequest{Status: "online", WorkloadIdentityTargets: &targets})
	got := wiLoadBroker(t, s, b.ID)
	assert.Equal(t, []store.WorkloadIdentityTarget{{Pool: "cluster-project.svc.id.goog", Namespace: "agents"}},
		got.WorkloadIdentityTargets, "kept on a flat row, profile dropped")

	// The flat row is a mint target like a legacy profile.
	plan := workloadIdentityMintPlanFor([]*store.RuntimeBroker{got})
	require.Len(t, plan.PlanTargets(), 1)
	assert.Equal(t, []string{"flat-wi"}, plan.PlanTargets()[0].ProfileNames())
}

// wiHeartbeatAsBroker posts a heartbeat whose request identity is the
// broker itself.
func wiHeartbeatAsBroker(t *testing.T, srv *Server, brokerID string, body interface{}) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+brokerID+"/heartbeat", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	ident := NewBrokerIdentity(brokerID)
	req = req.WithContext(contextWithIdentity(contextWithBrokerIdentity(req.Context(), ident), ident))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func wiLoadBroker(t *testing.T, s store.Store, id string) *store.RuntimeBroker {
	t.Helper()
	got, err := s.GetRuntimeBroker(context.Background(), id)
	require.NoError(t, err)
	return got
}

// Hub-scoped mint with the experiment on: binds over every Runtime Broker on
// the hub (whether linked to a project or standalone, legacy or flat),
// merges duplicate (pool, namespace) pairs into one write, audits the bound
// member, and uses only brokerSelf-reported, validated targets.
func TestMintHubScopedGCPServiceAccount_WorkloadIdentityBindings(t *testing.T) {
	srv, s, mock, admin, _ := setupHubMintTest(t)
	audit := &mockAuditLogger{}
	srv.auditLogger = audit
	setWorkloadIdentitySetupExperiment(t, srv, true)

	projectID := createTestProjectForSA(t, srv, nil)
	a := addProviderBroker(t, s, projectID, "a", k8sProfile("gke", false), k8sProfile("gke-dev", false))
	setWorkloadIdentityTargets(t, s, a.ID, true, []store.WorkloadIdentityTarget{
		{Profile: "gke", Pool: "cluster-one.svc.id.goog", Namespace: "agents"},
	})

	// A broker linked to no project at all still receives bindings at hub
	// scope, and shares the (cluster-one, agents) entry with a/gke.
	standalone := addStandaloneBroker(t, s, "standalone", k8sProfile("prod", false), k8sProfile("staging", false))
	standaloneTargets := []store.WorkloadIdentityTarget{
		{Profile: "prod", Pool: "cluster-one.svc.id.goog", Namespace: "agents"},
		{Profile: "staging", Pool: "cluster-two.svc.id.goog", Namespace: "team"},
		{Profile: "staging", Pool: "$(evil).svc.id.goog", Namespace: "team"},
	}
	wiHeartbeatAsBroker(t, srv, standalone.ID, brokerHeartbeatRequest{
		Status:                  "online",
		Capabilities:            &store.BrokerCapabilities{WITargetsV1: true},
		WorkloadIdentityTargets: &standaloneTargets,
	})

	// A user-authenticated heartbeat cannot plant targets on a broker for a
	// hub-scoped mint either.
	untrusted := addStandaloneBroker(t, s, "old", k8sProfile("k8s", false))
	hostile := []store.WorkloadIdentityTarget{{Profile: "k8s", Pool: "attacker-proj.svc.id.goog", Namespace: "agents"}}
	postHeartbeat(t, srv, untrusted.ID, brokerHeartbeatRequest{Status: "online", WorkloadIdentityTargets: &hostile})

	// Non-Kubernetes brokers are ignored.
	addStandaloneBroker(t, s, "docker-only", store.BrokerProfile{Name: "local", Type: "docker"})

	resp, _ := mintHubForWI(t, srv, admin)
	assert.True(t, resp.Verified)
	assert.True(t, resp.Managed)
	assert.Equal(t, store.ScopeHub, resp.Scope)
	assert.Equal(t, "scion-wi-hub@test-hub-project.iam.gserviceaccount.com", resp.Email)

	require.Len(t, mock.addMembersCalls, 1, "one batched policy write across all brokers")
	assert.Equal(t, mockAddRoleMembersCall{
		SAEmail: resp.Email,
		Role:    "roles/iam.workloadIdentityUser",
		Members: []string{
			"serviceAccount:cluster-one.svc.id.goog[agents/scion-wi-hub]",
			"serviceAccount:cluster-two.svc.id.goog[team/scion-wi-hub]",
		},
	}, mock.addMembersCalls[0])
	require.Len(t, mock.iamPolicies, 2, "the required grants are unchanged")

	require.Len(t, resp.WorkloadIdentityBindings, 4)
	assert.Equal(t, api.WorkloadIdentityBinding{
		Pool: "cluster-one.svc.id.goog", Namespace: "agents", KSA: "scion-wi-hub",
		Member:   "serviceAccount:cluster-one.svc.id.goog[agents/scion-wi-hub]",
		Profiles: []string{"a/gke", "standalone/prod"}, State: api.WorkloadIdentityBindingBound,
	}, resp.WorkloadIdentityBindings[0])
	assert.Equal(t, api.WorkloadIdentityBinding{
		Pool: "cluster-two.svc.id.goog", Namespace: "team", KSA: "scion-wi-hub",
		Member:   "serviceAccount:cluster-two.svc.id.goog[team/scion-wi-hub]",
		Profiles: []string{"standalone/staging"}, State: api.WorkloadIdentityBindingBound,
	}, resp.WorkloadIdentityBindings[1])
	assert.Equal(t, []string{"a/gke-dev"}, resp.WorkloadIdentityBindings[2].Profiles)
	assert.Equal(t, api.WorkloadIdentityReasonNoPool, resp.WorkloadIdentityBindings[2].Reason)
	assert.Equal(t, []string{"old/k8s"}, resp.WorkloadIdentityBindings[3].Profiles)
	assert.Equal(t, api.WorkloadIdentityReasonNoPool, resp.WorkloadIdentityBindings[3].Reason)
	assert.Contains(t, resp.WorkloadIdentityBindings[3].Detail, "does not report")

	wiEvents := wiAuditEvents(audit.gcpEvents)
	require.Len(t, wiEvents, 4)
	assert.True(t, wiEvents[0].Success)
	assert.Empty(t, wiEvents[0].ProjectID, "hub-scoped mint carries empty projectId")
	assert.Equal(t, "serviceAccount:cluster-one.svc.id.goog[agents/scion-wi-hub]", wiEvents[0].Member)
	assert.True(t, wiEvents[1].Success)
	assert.Equal(t, "serviceAccount:cluster-two.svc.id.goog[team/scion-wi-hub]", wiEvents[1].Member)
	assert.False(t, wiEvents[2].Success)
	assert.Equal(t, "no_workload_identity_pool a/gke-dev", wiEvents[2].FailReason)
}
