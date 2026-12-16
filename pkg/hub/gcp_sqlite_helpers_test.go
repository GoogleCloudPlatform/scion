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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

const (
	mappedGSA   = "mapped@p.iam.gserviceaccount.com"
	unmappedGSA = "unmapped@p.iam.gserviceaccount.com"
)

// addProviderBroker creates a broker with profiles and links it to projectID.
func addProviderBroker(t *testing.T, s store.Store, projectID, name string, profiles ...store.BrokerProfile) *store.RuntimeBroker {
	t.Helper()
	ctx := context.Background()
	b := &store.RuntimeBroker{
		ID:       tid("map-broker-" + name + t.Name()),
		Name:     name,
		Slug:     "map-broker-" + name + "-" + tidSlugSafe(t.Name()),
		Endpoint: "http://localhost:9800",
		Status:   store.BrokerStatusOnline,
	}
	if len(profiles) > 0 && profiles[0].Type != "" {
		b.RuntimeTarget = &api.RuntimeTargetDescriptor{ID: tid("rt-" + name + t.Name()), Type: profiles[0].Type, DisplayName: name}
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, b))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projectID, BrokerID: b.ID, BrokerName: b.Name, Status: b.Status,
	}))
	return b
}

func k8sProfile(name string, reported bool, gsas ...string) store.BrokerProfile {
	p := store.BrokerProfile{Name: name, Type: "kubernetes", Available: true, MappingsReported: reported}
	for _, g := range gsas {
		p.ServiceAccountMappings = append(p.ServiceAccountMappings, store.BrokerProfileSAMapping{GSA: g})
	}
	return p
}

// authoritativeProfile is a reported Kubernetes profile whose report is
// complete and fresh, so an account it does not map shows as not mapped.
func authoritativeProfile(name string, gsas ...string) store.BrokerProfile {
	p := k8sProfile(name, true, gsas...)
	p.MappingsComplete = true
	p.MappingsReportVersion = api.BrokerSAReportVersion
	at := time.Now().Add(-time.Minute)
	p.MappingsReportedAt = &at
	return p
}

func mappingTestSA(t *testing.T, s store.Store, projectID, email string) *store.GCPServiceAccount {
	t.Helper()
	sa := &store.GCPServiceAccount{
		ID: tid("map-sa-" + email + t.Name()), Scope: store.ScopeProject, ScopeID: projectID,
		Email: email, ProjectID: "p", Verified: true, CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(context.Background(), sa))
	return sa
}

func newMappingProject(t *testing.T) (*Server, store.Store, string) {
	t.Helper()
	srv, s := testServer(t)
	projectID := createTestProjectForSA(t, srv, s)
	return srv, s, projectID
}

func createSAStatusAgent(t *testing.T, s store.Store, projectID, name, saID string) *store.Agent {
	t.Helper()
	a := &store.Agent{
		ID: tid("sa-status-agent-" + name + t.Name()), Slug: name, Name: name, ProjectID: projectID,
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

// setupHubMintTest creates a test server with minting configured, an admin user
// (super-admin role binding, so gcp_service_account.create is granted), and a
// regular hub member who should be denied. Kept in pkg/hub for staying tests
// (e.g. gcp_sa_workload_identity_sqlite_test.go).
func setupHubMintTest(t *testing.T) (*Server, store.Store, *mockGCPServiceAccountAdmin, *store.User, *store.User) {
	t.Helper()

	srv, s := testServer(t)
	mock := &mockGCPServiceAccountAdmin{}
	srv.SetGCPServiceAccountAdmin(mock)
	srv.SetGCPProjectID("test-hub-project")
	srv.SetGCPTokenGenerator(&mockGCPTokenGenerator{email: "hub-sa@test-hub-project.iam.gserviceaccount.com"})

	ctx := context.Background()

	admin := &store.User{
		ID:          tid("user-hub-admin"),
		Email:       "hub-admin@test.com",
		DisplayName: "Hub Admin",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	member := &store.User{
		ID:          tid("user-hub-member"),
		Email:       "hub-member@test.com",
		DisplayName: "Hub Member",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	for _, u := range []*store.User{admin, member} {
		require.NoError(t, s.CreateUser(ctx, u))
		ensureHubMembership(ctx, s, u.ID)
	}

	grantSuperAdminRole(t, s, admin.ID)

	return srv, s, mock, admin, member
}
