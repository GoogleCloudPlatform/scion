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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJiraService_GetUpdateRotate(t *testing.T) {
	expTime := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	var lastMethod, lastPath, lastQuery string
	var lastPutBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == jiraConfigPath:
			_ = json.NewEncoder(w).Encode(JiraConfig{
				SiteURL:          "https://acme.atlassian.net",
				CloudID:          "11111111-2222-3333-4444-555555555555",
				WebhooksEnabled:  true,
				MCPEnabled:       true,
				MCPURL:           "https://mcp.atlassian.com/v2/mcp",
				Configured:       true,
				WebhookSecretSet: true,
				WebhookURL:       "https://hub.example.com/api/v1/webhooks/jira",
				Readiness:        JiraReadiness{CloudIDResolved: true},
			})
		case r.Method == http.MethodPut && r.URL.Path == jiraConfigPath:
			lastPutBody = nil
			require.NoError(t, json.NewDecoder(r.Body).Decode(&lastPutBody))
			_ = json.NewEncoder(w).Encode(JiraConfig{
				SiteURL:         "https://acme.atlassian.net",
				CloudID:         "11111111-2222-3333-4444-555555555555",
				WebhooksEnabled: false,
				Configured:      true,
				Readiness:       JiraReadiness{CloudIDResolved: true},
			})
		case r.Method == http.MethodPost && r.URL.Path == jiraWebhookSecretRotatePath:
			_ = json.NewEncoder(w).Encode(JiraWebhookSecretRotateResponse{
				Secret:                  "secret-once-value",
				PreviousSecretExpiresAt: &expTime,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)
	ctx := context.Background()

	// GetConfig
	cfg, err := c.Jira().GetConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, lastMethod)
	assert.Equal(t, "https://acme.atlassian.net", cfg.SiteURL)
	assert.True(t, cfg.Readiness.CloudIDResolved)
	assert.True(t, cfg.WebhookSecretSet)

	// UpdateConfig sends only set fields and ?force=true
	site := "https://acme.atlassian.net"
	wh := false
	updated, err := c.Jira().UpdateConfig(ctx, &UpdateJiraConfigRequest{
		SiteURL:         &site,
		WebhooksEnabled: &wh,
	}, &UpdateJiraConfigOptions{Force: true})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, lastMethod)
	assert.Equal(t, "force=true", lastQuery)
	assert.Equal(t, map[string]any{"site_url": site, "webhooks_enabled": false}, lastPutBody)
	assert.Equal(t, site, updated.SiteURL)

	// RotateWebhookSecret
	rot, err := c.Jira().RotateWebhookSecret(ctx)
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, lastMethod)
	assert.Equal(t, jiraWebhookSecretRotatePath, lastPath)
	assert.Equal(t, "secret-once-value", rot.Secret)
	require.NotNil(t, rot.PreviousSecretExpiresAt)
	assert.True(t, rot.PreviousSecretExpiresAt.Equal(expTime))
}

func TestJiraService_ServiceAccountsCRUDAndVerify(t *testing.T) {
	now := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
	mcpOK := true

	var lastMethod, lastPath, lastQuery string
	var lastBody map[string]any

	sample := JiraServiceAccount{
		ID:                   "asa-1",
		Name:                 "eng-agents",
		ClientID:             "cid-eng",
		AccountID:            "712020:asa-eng-1",
		DisplayName:          "Scion Eng ASA",
		GrantedScopes:        []string{"read:jira-work", "write:jira-work"},
		MCPKeyPresent:        true,
		MCPKeySetAt:          &now,
		Status:               JiraServiceAccountStatus{State: "ok", CheckedAt: &now, MCPOK: &mcpOK},
		AssignedProjectCount: 0,
		AssignedProjects:     []string{},
		Created:              now,
		Updated:              now,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		lastBody = nil
		if r.Body != nil && r.ContentLength != 0 {
			_ = json.NewDecoder(r.Body).Decode(&lastBody)
		}
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == jiraServiceAccountsPath:
			_ = json.NewEncoder(w).Encode(ListJiraServiceAccountsResponse{
				ServiceAccounts: []JiraServiceAccount{sample},
				Total:           1,
			})
		case r.Method == http.MethodPost && r.URL.Path == jiraServiceAccountsPath:
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(sample)
		case r.Method == http.MethodPut && r.URL.Path == jiraServiceAccountsPath+"/asa-1":
			updated := sample
			updated.Name = "eng-agents-v2"
			_ = json.NewEncoder(w).Encode(updated)
		case r.Method == http.MethodPost && r.URL.Path == jiraServiceAccountsPath+"/asa-1/verify":
			_ = json.NewEncoder(w).Encode(sample)
		case r.Method == http.MethodDelete && r.URL.Path == jiraServiceAccountsPath+"/asa-1":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)
	ctx := context.Background()

	// List
	list, err := c.Jira().ListServiceAccounts(ctx)
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, lastMethod)
	assert.Equal(t, 1, list.Total)
	require.Len(t, list.ServiceAccounts, 1)
	assert.Equal(t, "eng-agents", list.ServiceAccounts[0].Name)

	// Create
	created, err := c.Jira().CreateServiceAccount(ctx, &CreateJiraServiceAccountRequest{
		Name:         "eng-agents",
		ClientID:     "cid-eng",
		ClientSecret: "secret-1",
		MCPAPIKey:    "mcp-1",
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, lastMethod)
	assert.Equal(t, "asa-1", created.ID)
	assert.Equal(t, "secret-1", lastBody["client_secret"])

	// Update
	newName := "eng-agents-v2"
	updated, err := c.Jira().UpdateServiceAccount(ctx, "asa-1", &UpdateJiraServiceAccountRequest{
		Name:           &newName,
		ClearMCPAPIKey: true,
		Updated:        &now,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, lastMethod)
	assert.Equal(t, jiraServiceAccountsPath+"/asa-1", lastPath)
	assert.Equal(t, "eng-agents-v2", updated.Name)
	assert.Equal(t, true, lastBody["clear_mcp_api_key"])

	// Verify
	verified, err := c.Jira().VerifyServiceAccount(ctx, "asa-1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, lastMethod)
	assert.Equal(t, jiraServiceAccountsPath+"/asa-1/verify", lastPath)
	assert.Equal(t, "ok", verified.Status.State)

	// Delete with force
	require.NoError(t, c.Jira().DeleteServiceAccount(ctx, "asa-1", &DeleteJiraServiceAccountOptions{Force: true}))
	assert.Equal(t, http.MethodDelete, lastMethod)
	assert.Equal(t, jiraServiceAccountsPath+"/asa-1", lastPath)
	assert.Equal(t, "force=true", lastQuery)
}
