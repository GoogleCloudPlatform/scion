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
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Per-account status view (ptone/scion#4018).

func newStatusMappingProject(t *testing.T) (*fakeDeps, *Service, store.Store, *principal.AuthenticatedUser, string) {
	t.Helper()
	deps := newTestDeps(t)
	s := deps.Store()
	svc := New(deps)
	adminUser, adminIdent := seedGCPAdminUser(t, s)
	proj := seedGCPProject(t, s, hubtestutil.TID("sa-status-proj-"+t.Name()), "SA Status Project", "sa-status-"+hubtestutil.TIDSlugSafe(t.Name()), adminUser.ID)
	return deps, &svc, s, adminIdent, proj.ID
}

func createSAStatusAgent(t *testing.T, s store.Store, projectID, name, saID string) *store.Agent {
	t.Helper()
	a := &store.Agent{
		ID: hubtestutil.TID("sa-status-agent-" + name + t.Name()), Slug: name, Name: name, ProjectID: projectID,
		Phase: string(state.PhaseRunning), StateVersion: 1, Created: time.Now(), Updated: time.Now(),
	}
	if saID != "" {
		a.AppliedConfig = &store.AgentAppliedConfig{GCPIdentity: &store.GCPIdentityConfig{
			MetadataMode: store.GCPMetadataModeAssign, ServiceAccountID: saID,
		}}
	}
	require.NoError(t, s.CreateAgent(context.Background(), a))
	return a
}

func TestGCPSAStatus_AllSections(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newStatusMappingProject(t)
	ctx := context.Background()
	addProviderBroker(t, s, projectID, "b",
		authoritativeProfile("k8s-a", mappedGSA),
		authoritativeProfile("k8s-b"),
		k8sProfile("k8s-c", false),
		store.BrokerProfile{Name: "local", Type: "docker"})
	sa := mappingTestSA(t, s, projectID, mappedGSA)
	sa.DisplayName = "Worker"
	sa.VerificationStatus = store.GCPVerificationVerified
	sa.VerifiedAt = time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, s.UpdateGCPServiceAccount(ctx, sa))

	project, err := s.GetProject(ctx, projectID)
	require.NoError(t, err)
	if project.Annotations == nil {
		project.Annotations = map[string]string{}
	}
	project.Annotations[GcpAnnotationDefaultIdentityMode] = store.GCPMetadataModeAssign
	project.Annotations[GcpAnnotationDefaultIdentitySAID] = sa.ID
	SetProfileDefaultSAIDsAnnotation(project.Annotations, map[string]string{"k8s-b": sa.ID, "other": "x"})
	require.NoError(t, s.UpdateProject(ctx, project))
	deps.hubAgentDefaults.DefaultGCPIdentityMode = store.GCPMetadataModeAssign
	deps.hubAgentDefaults.DefaultGCPIdentityServiceAccountID = sa.ID

	createSAStatusAgent(t, s, projectID, "uses-one", sa.ID)
	createSAStatusAgent(t, s, projectID, "uses-two", sa.ID)
	createSAStatusAgent(t, s, projectID, "uses-other", hubtestutil.TID("some-other-sa"))
	createSAStatusAgent(t, s, projectID, "uses-none", "")

	st := getSAStatus(t, deps, svc, adminIdent, projectID, sa.ID)

	assert.Equal(t, GCPServiceAccountStatusIdentity{ID: sa.ID, DisplayName: "Worker", Scope: store.ScopeProject, Email: mappedGSA}, st.Account)

	assert.True(t, st.Verification.Verified)
	assert.Equal(t, store.GCPVerificationVerified, st.Verification.Status)
	require.NotNil(t, st.Verification.VerifiedAt)
	assert.True(t, st.Verification.VerifiedAt.Equal(sa.VerifiedAt))

	assert.Empty(t, st.Mappings)

	assert.Equal(t, GCPServiceAccountBinding{State: GCPSABindingUnknown, Reason: "not checked"}, st.WorkloadIdentityBinding,
		"the binding is never reported as bound without evidence")

	assert.Equal(t, []GCPServiceAccountDefault{
		{Kind: GCPSADefaultProject},
		{Kind: GCPSADefaultProfile, Profile: "k8s-b"},
		{Kind: GCPSADefaultHub},
	}, st.DefaultFor)

	assert.Equal(t, 2, st.Agents.Count)
	assert.Equal(t, []string{"uses-one", "uses-two"}, st.Agents.Names)

	assert.Equal(t, GCPSANextStepNone, st.NextStep.Code)
}

func TestGCPSAStatus_EmptySectionsAreEmptyNotNull(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newStatusMappingProject(t)
	sa := mappingTestSA(t, s, projectID, unmappedGSA)

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodGet, statusPath(projectID, sa.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	assert.Contains(t, body, `"mappings":[]`)
	assert.Contains(t, body, `"defaultFor":[]`)
	assert.Contains(t, body, `"names":[]`)
}

func TestGCPSAStatus_ResolvesEmailAndName(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newStatusMappingProject(t)
	sa := mappingTestSA(t, s, projectID, mappedGSA)
	sa.DisplayName = "Worker SA"
	require.NoError(t, s.UpdateGCPServiceAccount(context.Background(), sa))

	assert.Equal(t, sa.ID, getSAStatus(t, deps, svc, adminIdent, projectID, "MAPPED@p.iam.gserviceaccount.com").Account.ID,
		"email matches ignoring case")
	assert.Equal(t, sa.ID, getSAStatus(t, deps, svc, adminIdent, projectID, "Worker SA").Account.ID)
}

func TestGCPSAStatus_NotFound(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newStatusMappingProject(t)
	ctx := context.Background()
	other := &store.Project{ID: hubtestutil.TID("sa-status-other-project"), Name: "other", Slug: "sa-status-other"}
	require.NoError(t, s.CreateProject(ctx, other))
	foreign := mappingTestSA(t, s, other.ID, "foreign@p.iam.gserviceaccount.com")

	for name, ref := range map[string]string{
		"unknown id":    hubtestutil.TID("no-such-sa"),
		"unknown email": "nobody@p.iam.gserviceaccount.com",
		"other project": foreign.ID,
	} {
		t.Run(name, func(t *testing.T) {
			rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodGet, statusPath(projectID, ref), nil)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		})
	}
}

func TestGCPSAStatus_AgentOnlyInOwnProject(t *testing.T) {
	deps, svc, s, _, projectID := newStatusMappingProject(t)
	ctx := context.Background()
	sa := mappingTestSA(t, s, projectID, mappedGSA)
	agent := createSAStatusAgent(t, s, projectID, "reader", sa.ID)

	other := &store.Project{ID: hubtestutil.TID("sa-status-agent-other"), Name: "other", Slug: "sa-status-agent-other"}
	require.NoError(t, s.CreateProject(ctx, other))
	otherAgent := createSAStatusAgent(t, s, other.ID, "outsider", "")

	ownIdent := &fakeAgentIdentity{id: agent.ID, projectID: projectID, scopes: []principal.AgentTokenScope{principal.ScopeProjectRead}}
	rec := doGCPRequest(t, deps, svc, ownIdent, http.MethodGet, statusPath(projectID, sa.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), mappedGSA, "project agents may see the account email")

	otherIdent := &fakeAgentIdentity{id: otherAgent.ID, projectID: other.ID, scopes: []principal.AgentTokenScope{principal.ScopeProjectRead}}
	rec = doGCPRequest(t, deps, svc, otherIdent, http.MethodGet, statusPath(projectID, sa.ID), nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestGCPSANextStep(t *testing.T) {
	m := func(profile, state string) GCPServiceAccountProfileMapping {
		return GCPServiceAccountProfileMapping{BrokerName: "b", Profile: profile, State: state}
	}
	cases := []struct {
		name        string
		verified    bool
		mappings    []GCPServiceAccountProfileMapping
		defaults    []GCPServiceAccountDefault
		wantCode    string
		wantProfile string
		wantMessage string
	}{
		{name: "not verified wins", verified: false,
			mappings: []GCPServiceAccountProfileMapping{m("a", GCPSAMappingNotMapped)}, wantCode: GCPSANextStepNotVerified},
		{name: "no kubernetes profiles", verified: true, wantCode: GCPSANextStepNone},
		{name: "none map it", verified: true,
			mappings: []GCPServiceAccountProfileMapping{m("a", GCPSAMappingNotReported), m("b", GCPSAMappingNotMapped), m("c", GCPSAMappingNotMapped)},
			wantCode: GCPSANextStepNotMapped, wantProfile: "b"},
		{name: "mapped on one profile", verified: true,
			mappings: []GCPServiceAccountProfileMapping{m("a", GCPSAMappingMapped), m("b", GCPSAMappingNotMapped)},
			wantCode: GCPSANextStepNone},
		{name: "profile default not mapped", verified: true,
			mappings: []GCPServiceAccountProfileMapping{m("a", GCPSAMappingMapped), m("b", GCPSAMappingNotMapped)},
			defaults: []GCPServiceAccountDefault{{Kind: GCPSADefaultProfile, Profile: "b"}},
			wantCode: GCPSANextStepNotMapped, wantProfile: "b"},
		{name: "only unreported", verified: true,
			mappings: []GCPServiceAccountProfileMapping{m("a", GCPSAMappingNotReported)}, wantCode: GCPSANextStepNone},
		{name: "ambiguous on the only profile", verified: true,
			mappings: []GCPServiceAccountProfileMapping{{BrokerName: "b", Profile: "a", State: GCPSAMappingUnknown,
				UnknownReason: SAMappingReasonAmbiguousMapping, Ambiguous: true}},
			wantCode: GCPSANextStepNotMapped, wantProfile: "a", wantMessage: "annotated"},
		{name: "unknown is not a known missing link", verified: true,
			mappings: []GCPServiceAccountProfileMapping{m("a", GCPSAMappingUnknown)},
			defaults: []GCPServiceAccountDefault{{Kind: GCPSADefaultProfile, Profile: "a"}},
			wantCode: GCPSANextStepNone},
	}
	notCheckedBinding := GCPServiceAccountBinding{
		State:  GCPSABindingUnknown,
		Reason: GCPSABindingReasonNotChecked,
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := GcpSANextStepForBinding(tc.verified, tc.mappings, tc.defaults, notCheckedBinding)
			assert.Equal(t, tc.wantCode, got.Code)
			assert.Equal(t, tc.wantProfile, got.Profile)
			assert.NotEmpty(t, got.Message)
			assert.Contains(t, got.Message, tc.wantMessage)
		})
	}

	t.Run("not_bound returns not_bound code and manual step (R1)", func(t *testing.T) {
		manual := WorkloadIdentityManualStep(mappedGSA, "serviceAccount:pool-a.svc.id.goog[agents/scion-worker]")
		got := GcpSANextStepForBinding(true, []GCPServiceAccountProfileMapping{m("a", GCPSAMappingMapped)}, nil, GCPServiceAccountBinding{
			State: GCPSABindingNotBound,
			Targets: []GCPServiceAccountBindingTarget{
				{State: GCPSABindingBound, Member: "serviceAccount:pool-ok.svc.id.goog[agents/scion-worker]", Profiles: []string{"b/ok"}},
				{State: GCPSABindingNotBound, Member: "serviceAccount:pool-a.svc.id.goog[agents/scion-worker]", Profiles: []string{"b/a"}, ManualStep: manual},
			},
		})
		assert.Equal(t, GCPSANextStepNotBound, got.Code)
		assert.Contains(t, got.Message, "b/a")
		assert.Contains(t, got.Message, manual)
	})

	t.Run("experiment-off unknown keeps exact legacy message", func(t *testing.T) {
		got := GcpSANextStepForBinding(true, []GCPServiceAccountProfileMapping{m("a", GCPSAMappingMapped)}, nil, GCPServiceAccountBinding{
			State:  GCPSABindingUnknown,
			Reason: "not checked",
		})
		assert.Equal(t, GCPSANextStepNone, got.Code)
		assert.Equal(t, "Nothing missing that the hub can check. The Workload Identity binding is not checked.", got.Message)
	})

	t.Run("IAM read failure says could not be checked (O5)", func(t *testing.T) {
		got := GcpSANextStepForBinding(true, []GCPServiceAccountProfileMapping{m("a", GCPSAMappingMapped)}, nil, GCPServiceAccountBinding{
			State:  GCPSABindingUnknown,
			Reason: GCPSABindingReasonIAMReadFailed,
		})
		assert.Equal(t, GCPSANextStepNone, got.Code)
		assert.Contains(t, got.Message, "could not be checked")
		assert.NotContains(t, got.Message, "is not checked")
	})
}

// The list's mapping summary counts with the shared decision, like the status
// view and the warnings in the same response: a stale report that lists the
// account is reported but not mapped, and a profile whose runtime needs no
// mapping is not counted at all, even with a leftover report that lists it.
// An agent token without project:read is refused by the status route and
// receives no agents from gcpServiceAccountAgents; an agent token carrying
// project:read is admitted.
func TestGCPSAStatus_AgentRequiresProjectReadScope(t *testing.T) {
	deps, svc, s, _, projectID := newStatusMappingProject(t)
	sa := mappingTestSA(t, s, projectID, mappedGSA)
	agent := createSAStatusAgent(t, s, projectID, "no-read", sa.ID)
	createSAStatusAgent(t, s, projectID, "sibling", sa.ID)

	noReadIdent := &fakeAgentIdentity{
		id:        agent.ID,
		projectID: projectID,
		scopes:    []principal.AgentTokenScope{principal.ScopeAgentStatusUpdate},
	}

	// Section level: the gate itself, independent of the route's project
	// read check.
	ctx := deps.env.Callers.WithContext(context.Background(), noReadIdent)
	got := svc.GcpServiceAccountAgents(ctx, projectID, sa.ID)
	assert.Equal(t, GCPServiceAccountAgents{Names: []string{}}, got)

	// Route level: agent token without project:read is refused with 403.
	rec := doGCPRequest(t, deps, svc, noReadIdent, http.MethodGet, statusPath(projectID, sa.ID), nil)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// Positive control: same-project agent token with project:read is admitted.
	withReadIdent := &fakeAgentIdentity{
		id:        agent.ID,
		projectID: projectID,
		scopes:    []principal.AgentTokenScope{principal.ScopeAgentStatusUpdate, principal.ScopeProjectRead},
	}
	recOK := doGCPRequest(t, deps, svc, withReadIdent, http.MethodGet, statusPath(projectID, sa.ID), nil)
	require.Equal(t, http.StatusOK, recOK.Code, recOK.Body.String())
	var st GCPServiceAccountStatus
	require.NoError(t, json.Unmarshal(recOK.Body.Bytes(), &st))
	assert.Equal(t, sa.ID, st.Account.ID)
}

// A user who may not list the project's agents gets the other sections but
// no agents.
func TestGCPSAStatus_UserWithoutAgentListSeesNoAgents(t *testing.T) {
	deps := newTestDeps(t)
	s := deps.Store()
	svc := New(deps)
	owner, _, outsider, project := setupGCPAuthzFixture(t, s)
	sa := mappingTestSA(t, s, project.ID, mappedGSA)
	createSAStatusAgent(t, s, project.ID, "hidden-agent", sa.ID)

	// Positive control: the project owner sees the agent.
	rec := doGCPRequest(t, deps, &svc, userIdentityFor(owner), http.MethodGet, statusPath(project.ID, sa.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var ownerView GCPServiceAccountStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ownerView))
	require.Equal(t, 1, ownerView.Agents.Count)

	rec = doGCPRequest(t, deps, &svc, userIdentityFor(outsider), http.MethodGet, statusPath(project.ID, sa.ID), nil)
	assert.NotContains(t, rec.Body.String(), "hidden-agent")
	if rec.Code == http.StatusOK {
		var st GCPServiceAccountStatus
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
		assert.Equal(t, 0, st.Agents.Count)
		assert.Equal(t, sa.ID, st.Account.ID, "the other sections still return")
	} else {
		assert.Equal(t, http.StatusForbidden, rec.Code, "the project read gate refuses: %s", rec.Body.String())
	}
}

func TestGCPSAStatus_HubScopedAccount(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newStatusMappingProject(t)
	addProviderBroker(t, s, projectID, "b", authoritativeProfile("k8s", "hubwide@p.iam.gserviceaccount.com"))
	hubSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("sa-status-hub"), Scope: store.ScopeHub, ScopeID: "hub",
		Email: "hubwide@p.iam.gserviceaccount.com", ProjectID: "p",
		Verified: true, VerificationStatus: store.GCPVerificationVerified, CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(context.Background(), hubSA))

	st := getSAStatus(t, deps, svc, adminIdent, projectID, hubSA.ID)
	assert.Equal(t, store.ScopeHub, st.Account.Scope)
	assert.Empty(t, st.Mappings)
	assert.Equal(t, GCPSANextStepNone, st.NextStep.Code)

	// Same read gate as the plain nested GET: a caller with no user identity
	// (an agent) is refused hub-scoped accounts on both routes alike.
	agent := createSAStatusAgent(t, s, projectID, "hub-reader", "")
	agentIdent := &fakeAgentIdentity{id: agent.ID, projectID: projectID}
	plain := doGCPRequest(t, deps, svc, agentIdent, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s", projectID, hubSA.ID), nil)
	status := doGCPRequest(t, deps, svc, agentIdent, http.MethodGet, statusPath(projectID, hubSA.ID), nil)
	assert.Equal(t, plain.Code, status.Code, "plain %s / status %s", plain.Body.String(), status.Body.String())
}

func TestGCPSAStatus_AmbiguousName(t *testing.T) {
	deps, svc, s, adminIdent, projectID := newStatusMappingProject(t)
	ctx := context.Background()
	a := mappingTestSA(t, s, projectID, "a@p.iam.gserviceaccount.com")
	b := mappingTestSA(t, s, projectID, "b@p.iam.gserviceaccount.com")
	for _, sa := range []*store.GCPServiceAccount{a, b} {
		sa.DisplayName = "Shared Name"
		require.NoError(t, s.UpdateGCPServiceAccount(ctx, sa))
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodGet, statusPath(projectID, "Shared Name"), nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), apierr.ErrCodeIdentityAmbiguous)
	assert.Contains(t, rec.Body.String(), a.ID)
	assert.Contains(t, rec.Body.String(), b.ID)
}
