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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
)

func TestServer_JiraClientCachedAndHonorsTestInjection(t *testing.T) {
	srv, _ := testServer(t)

	c1 := srv.JiraClient()
	c2 := srv.JiraClient()
	assert.Same(t, c1, c2, "JiraClient should cache and reuse the same *jiraapp.Client")

	injected := &http.Client{}
	srv.jiraHTTPClient = injected
	c3 := srv.JiraClient()
	assert.NotSame(t, c1, c3, "JiraClient should rebuild when a test swaps jiraHTTPClient")
	c4 := srv.JiraClient()
	assert.Same(t, c3, c4, "JiraClient should cache the client built for the injected http.Client")
}

func TestServer_JiraMinter_RotationInvalidatesCacheAndUsesNewSecret(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher))
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.JiraIntegration: true,
	})

	var mu sync.Mutex
	var mintSecrets []string

	fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			var req struct {
				ClientID     string `json:"client_id"`
				ClientSecret string `json:"client_secret"`
				Scope        string `json:"scope"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			mu.Lock()
			mintSecrets = append(mintSecrets, req.ClientSecret)
			mu.Unlock()

			scope := "read:jira-work write:jira-work read:jira-user"
			if req.Scope != "" {
				scope = req.Scope
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok-for-" + req.ClientSecret,
				"token_type":   "Bearer",
				"expires_in":   3600,
				"scope":        scope,
			})
		case "/ex/jira/11111111-2222-3333-4444-555555555555/rest/api/3/myself":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accountId":   "712020:asa-minter-wire",
				"displayName": "Minter Wire Bot",
				"accountType": "app",
				"active":      true,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeAtlassian.Close()

	srv.jiraHTTPClient = jiraRedirectClientToTestServer(fakeAtlassian)
	srv.mu.Lock()
	srv.config.JiraConfig = JiraServerConfig{
		SiteURL:    "https://acme.atlassian.net",
		CloudID:    "11111111-2222-3333-4444-555555555555",
		AuthURL:    "https://auth.atlassian.com",
		APIBaseURL: "https://api.atlassian.com",
	}
	srv.mu.Unlock()

	// Register ASA with initial client_secret.
	createRec := doRequest(t, srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "minter-wire-asa",
		"client_id":     "cid-wire",
		"client_secret": "secret-v1",
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created struct {
		ID      string `json:"id"`
		Updated string `json:"updated"`
	}
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	require.NotEmpty(t, created.ID)

	// Mint via srv.JiraMinter() -> uses secret-v1 and caches the token.
	minter := srv.JiraMinter()
	tok1, err := minter.MintForASA(ctx, created.ID, jiraapp.AccessLevelRead)
	require.NoError(t, err)
	assert.Equal(t, "tok-for-secret-v1", tok1.AccessToken)

	// Second call hits cache (still tok-for-secret-v1).
	tok1Cached, err := minter.MintForASA(ctx, created.ID, jiraapp.AccessLevelRead)
	require.NoError(t, err)
	assert.Equal(t, "tok-for-secret-v1", tok1Cached.AccessToken)

	// Rotate client_secret via PUT /api/v1/jira/service-accounts/{id}.
	putRec := doRequest(t, srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"client_secret": "secret-v2",
		"updated":       created.Updated,
	})
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	// Next MintForASA must miss the invalidated cache and mint with secret-v2.
	tok2, err := minter.MintForASA(ctx, created.ID, jiraapp.AccessLevelRead)
	require.NoError(t, err)
	assert.Equal(t, "tok-for-secret-v2", tok2.AccessToken)

	mu.Lock()
	defer mu.Unlock()
	// Expected sequence: create(v1), MintForASA(v1), put(v2), MintForASA(v2).
	assert.Equal(t, []string{"secret-v1", "secret-v1", "secret-v2", "secret-v2"}, mintSecrets)
}
