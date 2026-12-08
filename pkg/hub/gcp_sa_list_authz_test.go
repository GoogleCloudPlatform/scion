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
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Agent-caller authorization tests for the GCP service-account list endpoints
// (ptone/scion#4019). These stay in pkg/hub because evaluating hub-owned
// AgentIdentity through AuthzService.CheckAccess requires pkg/hub's concrete
// IdentityClassifier seam (C1). The user-caller tests live in
// pkg/hub/gcp/gcp_sa_list_authz_test.go.

type saListAuthzFixture struct {
	srv          *Server
	project      *store.Project
	otherProject *store.Project
	agent        *store.Agent // in project
	otherAgent   *store.Agent // in otherProject
	projectSA    *store.GCPServiceAccount
	hubSA        *store.GCPServiceAccount
}

func newSAListAuthzFixture(t *testing.T) *saListAuthzFixture {
	t.Helper()
	srv, s, owner, _, outsider, project := setupGCPAuthzTest(t)
	ctx := context.Background()
	f := &saListAuthzFixture{srv: srv, project: project}

	f.otherProject = &store.Project{
		ID: tid("project-gcp-list-other"), Name: "GCP List Other", Slug: "gcp-list-other",
		OwnerID: outsider.ID, CreatedBy: outsider.ID, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, f.otherProject))
	srv.seedProjectCreatorMembership(ctx, f.otherProject)

	newAgent := func(id, slug, projectID string) *store.Agent {
		a := &store.Agent{
			ID: tid(id), Slug: slug, Name: slug, ProjectID: projectID,
			Phase: "running", Created: time.Now(), Updated: time.Now(),
		}
		require.NoError(t, s.CreateAgent(ctx, a))
		return a
	}
	f.agent = newAgent("agent-gcp-list", "gcp-list-agent", project.ID)
	f.otherAgent = newAgent("agent-gcp-list-other", "gcp-list-other-agent", f.otherProject.ID)

	f.projectSA, f.hubSA = seedListMixSAs(t, ctx, s, owner, project)
	return f
}

// seedListMixSAs seeds one project-scoped and one hub-scoped account.
func seedListMixSAs(t *testing.T, ctx context.Context, s store.Store, owner *store.User, project *store.Project) (*store.GCPServiceAccount, *store.GCPServiceAccount) {
	t.Helper()
	projectSA := &store.GCPServiceAccount{
		ID: tid("list-authz-project-sa"), Scope: store.ScopeProject, ScopeID: project.ID,
		Email: "list-project@example.iam.gserviceaccount.com", ProjectID: "example",
		CreatedBy: owner.ID, CreatedAt: time.Now(),
	}
	hubSA := &store.GCPServiceAccount{
		ID: tid("list-authz-hub-sa"), Scope: store.ScopeHub, ScopeID: "hub",
		Email: "list-hub@example.iam.gserviceaccount.com", ProjectID: "example",
		CreatedBy: owner.ID, CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(ctx, projectSA))
	require.NoError(t, s.CreateGCPServiceAccount(ctx, hubSA))
	return projectSA, hubSA
}

func (f *saListAuthzFixture) projectListPaths() []string {
	return []string{
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts?includeHubScoped=true", f.project.ID),
		fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s&includeHubScoped=true", f.project.ID),
	}
}

func (f *saListAuthzFixture) asAgent(t *testing.T, agent *store.Agent, path string) (int, string) {
	t.Helper()
	rec := doAgentReadRequest(t, f.srv, agent.ID, agent.ProjectID, path, ScopesForRole(AgentRoleBaseline))
	return rec.Code, rec.Body.String()
}

func listedEmails(t *testing.T, body string) []string {
	t.Helper()
	var resp ListGCPServiceAccountsResponse
	require.NoError(t, json.Unmarshal([]byte(body), &resp))
	emails := make([]string, 0, len(resp.Items))
	for _, item := range resp.Items {
		emails = append(emails, item.Email)
	}
	return emails
}

func TestGCPSAList_ProjectList_AgentOfSameProjectAllowed(t *testing.T) {
	f := newSAListAuthzFixture(t)
	for _, path := range f.projectListPaths() {
		t.Run(path, func(t *testing.T) {
			code, body := f.asAgent(t, f.agent, path)
			require.Equal(t, http.StatusOK, code, body)
			assert.ElementsMatch(t, []string{f.projectSA.Email, f.hubSA.Email}, listedEmails(t, body))
		})
	}
}

func TestGCPSAList_ProjectList_AgentOfOtherProjectDenied(t *testing.T) {
	f := newSAListAuthzFixture(t)
	for _, path := range f.projectListPaths() {
		t.Run(path, func(t *testing.T) {
			code, body := f.asAgent(t, f.otherAgent, path)
			require.Equal(t, http.StatusForbidden, code, body)
			assert.NotContains(t, body, f.projectSA.Email)
			assert.NotContains(t, body, f.hubSA.Email)
		})
	}
}

// An agent is not a hub member. It reaches the hub-scoped accounts it may use
// through its own project's list with includeHubScoped, shown above.
func TestGCPSAList_HubList_AgentDenied(t *testing.T) {
	f := newSAListAuthzFixture(t)
	code, body := f.asAgent(t, f.agent, "/api/v1/gcp-service-accounts?scope=hub")
	require.Equal(t, http.StatusForbidden, code, body)
	assert.NotContains(t, body, f.hubSA.Email)
}
