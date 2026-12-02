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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSCMProviders_Routes(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	memberID := tid("scm-providers-member")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "scm-providers-member@example.com", DisplayName: "Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	member := NewAuthenticatedUser(memberID, "scm-providers-member@example.com", "Member", store.UserRoleMember, "api")

	doAsMember := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req = req.WithContext(contextWithCredentialContext(
			contextWithIdentity(ctx, member),
			CredentialContext{Kind: CredentialKindInteractive},
		))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		return rr
	}

	// 1. Unauthenticated callers get 401 before experiment gate.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/scm/providers", nil)
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusUnauthorized, rr.Code, "GET /api/v1/scm/providers without auth")

	// 2. Experiment off -> 404 for authenticated users.
	rr = doAsMember(http.MethodGet, "/api/v1/scm/providers")
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	// Enable scm.multi_provider.
	setServerExperimentDefault(t, srv, experiments.SCMMultiProvider, true)

	// 3. Unauthenticated callers still get 401 when experiment is enabled.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/scm/providers", nil)
	rr = httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusUnauthorized, rr.Code, "GET /api/v1/scm/providers without auth when enabled")

	// 4. Unsupported HTTP methods -> 405 Method Not Allowed.
	rr = doAsMember(http.MethodPost, "/api/v1/scm/providers")
	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)

	// 5. GET /api/v1/scm/providers returns the built-in SaaS host table from pkg/scm.
	rr = doAsMember(http.MethodGet, "/api/v1/scm/providers")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// Ensure internal APIHosts are not exposed in the JSON payload.
	assert.NotContains(t, rr.Body.String(), "api_hosts")
	assert.NotContains(t, rr.Body.String(), "api.github.com")

	var resp SCMProvidersResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))

	wantEntries := scm.DefaultHostTable().Entries()
	require.Len(t, resp.Providers, len(wantEntries))
	for i, want := range wantEntries {
		got := resp.Providers[i]
		assert.Equal(t, string(want.Provider), got.Provider)
		assert.Equal(t, want.Provider.DisplayName(), got.DisplayName)
		assert.Equal(t, want.WebHost, got.WebHost)
		assert.Equal(t, want.WebHostAliases, got.WebHostAliases)
		assert.Equal(t, want.GitHosts, got.GitHosts)
	}
}

func TestSCMProviders_AnyTokenReads(t *testing.T) {
	srv, s := testServer(t)
	setServerExperimentDefault(t, srv, experiments.SCMMultiProvider, true)
	ctx := context.Background()

	userID := tid("scm-providers-uat-user")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "scm-providers-uat@example.com", DisplayName: "UAT User",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	user := NewAuthenticatedUser(userID, "scm-providers-uat@example.com", "UAT User", store.UserRoleMember, "api")

	t.Run("scoped UAT", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/scm/providers", nil)
		req = req.WithContext(contextWithCredentialContext(
			contextWithIdentity(ctx, user),
			CredentialContext{Kind: CredentialKindScopedUAT, Scopes: []string{string(store.UATScopeProjectRead)}},
		))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	})

	t.Run("agent token", func(t *testing.T) {
		agent := NewAuthenticatedAgent(&AgentTokenClaims{
			AgentID:   tid("scm-providers-agent"),
			ProjectID: tid("scm-providers-proj"),
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/scm/providers", nil)
		req = req.WithContext(contextWithIdentity(ctx, agent))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	})

	t.Run("broker token", func(t *testing.T) {
		broker := NewAuthenticatedBroker(tid("scm-providers-broker"), "broker")
		req := httptest.NewRequest(http.MethodGet, "/api/v1/scm/providers", nil)
		req = req.WithContext(contextWithIdentity(ctx, broker))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	})
}
