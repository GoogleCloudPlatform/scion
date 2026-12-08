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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// newGCPMintHandler dispatches the agent GCP token mint routes and falls back
// to the GCP service account management routes from newGCPTestHandler.
func newGCPMintHandler(svc *Service) http.Handler {
	base := newGCPTestHandler(svc)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/gcp-token":
			svc.HandleAgentGCPToken(w, r)
		case "/api/v1/agent/gcp-identity-token":
			svc.HandleAgentGCPIdentityToken(w, r)
		default:
			base.ServeHTTP(w, r)
		}
	})
}

func doGCPMintRequest(t testing.TB, deps *fakeDeps, svc *Service, as principal.Identity, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	req := deps.env.Request(method, target, body, as)
	return hubtest.Serve(t, newGCPMintHandler(svc), req)
}

// t4bMintSeed bundles a minimal migrated-SQLite project, user, verified SA,
// assign-mode agent, and AgentIdentity for T4b unit/fault tests in pkg/hub/gcp.
type t4bMintSeed struct {
	ProjectID string
	UserID    string
	AgentID   string
	SA        *store.GCPServiceAccount
	Agent     principal.AgentIdentity
}

func seedT4bMintAgent(t *testing.T, deps *fakeDeps, name string) *t4bMintSeed {
	t.Helper()
	ctx := context.Background()
	st := deps.Store()

	deps.tokenGenerator = &mockGCPTokenGenerator{email: "hub-sa@test-hub-project.iam.gserviceaccount.com"}
	deps.agentStandingFn = func(context.Context, string) error { return nil }

	userID := hubtestutil.TID("user-" + name)
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       name + "@test.com",
		DisplayName: name,
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}))
	ensureGCPHubMember(t, st, userID)

	project := seedGCPProject(t, st, hubtestutil.TID("project-"+name), name, "proj-"+name, userID)

	saID := hubtestutil.TID("sa-" + name)
	saEmail := name + "-sa@my-gcp-project.iam.gserviceaccount.com"
	sa := &store.GCPServiceAccount{
		ID:                 saID,
		Scope:              store.ScopeProject,
		ScopeID:            project.ID,
		Email:              saEmail,
		ProjectID:          "my-gcp-project",
		Verified:           true,
		VerifiedAt:         time.Now().UTC(),
		VerificationStatus: store.GCPVerificationVerified,
		CreatedBy:          userID,
		CreatedAt:          time.Now().UTC(),
	}
	require.NoError(t, st.CreateGCPServiceAccount(ctx, sa))

	agentID := hubtestutil.TID("agent-" + name)
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{
		ID:           agentID,
		Slug:         "agent-" + name,
		Name:         "Agent " + name,
		ProjectID:    project.ID,
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Ancestry:     []string{userID},
		AppliedConfig: &store.AgentAppliedConfig{
			GCPIdentity: &store.GCPIdentityConfig{
				MetadataMode:        store.GCPMetadataModeAssign,
				ServiceAccountID:    saID,
				ServiceAccountEmail: saEmail,
				ProjectID:           "my-gcp-project",
			},
		},
		Created: time.Now().UTC(),
		Updated: time.Now().UTC(),
	}))

	agentIdent := &fakeAgentIdentity{
		id:        agentID,
		projectID: project.ID,
		scopes:    []principal.AgentTokenScope{principal.GCPTokenScopeForSA(saID)},
		ancestry:  []string{userID},
	}

	return &t4bMintSeed{
		ProjectID: project.ID,
		UserID:    userID,
		AgentID:   agentID,
		SA:        sa,
		Agent:     agentIdent,
	}
}
