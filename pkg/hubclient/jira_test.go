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

func TestJiraService_LinksAndProjectEndpoints(t *testing.T) {
	var (
		lastMethod string
		lastPath   string
		lastQuery  string
		lastBody   map[string]any
	)
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		lastBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&lastBody)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == jiraConfigPath:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == jiraLinksPath:
			_ = json.NewEncoder(w).Encode(ListJiraLinksResponse{
				Links: []JiraAdminLinkSummary{{
					ProjectID:          "proj-1",
					ProjectName:        "Alpha",
					ServiceAccountID:   "asa-1",
					ServiceAccountName: "eng-rw",
					AccessLevel:        "read_write",
					Status:             JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
					EffectiveReady:     true,
				}},
				Total: 1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/jira":
			_ = json.NewEncoder(w).Encode(ProjectJiraStatus{
				SiteConfigured:  true,
				CloudIDResolved: true,
				Linked:          true,
				AccessLevel:     "read_write",
				SharedWith:      []string{"Beta"},
				Updated:         &now,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/projects/proj-1/jira":
			_ = json.NewEncoder(w).Encode(ProjectJiraStatus{
				Linked:      true,
				AccessLevel: "read",
				Updated:     &now,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/jira":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/jira/bindings":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(BindProjectJiraResponse{
				Binding: JiraProjectBinding{ID: "b-1", JiraProjectID: "10001", JiraProjectKey: "ENG", VerifiedAt: now},
				Created: true,
				Status:  JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/jira/bindings/10001":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/jira/verify":
			_ = json.NewEncoder(w).Encode(ProjectJiraStatus{
				Linked:         true,
				EffectiveReady: true,
				Status:         &JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	c, err := New(ts.URL)
	require.NoError(t, err)
	ctx := context.Background()

	// DeleteConfig with force
	require.NoError(t, c.Jira().DeleteConfig(ctx, &DeleteJiraConfigOptions{Force: true}))
	assert.Equal(t, http.MethodDelete, lastMethod)
	assert.Equal(t, jiraConfigPath, lastPath)
	assert.Equal(t, "force=true", lastQuery)

	// ListLinks
	links, err := c.Jira().ListLinks(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, links.Total)
	assert.Equal(t, "Alpha", links.Links[0].ProjectName)

	// GetProjectJira
	projStatus, err := c.Jira().GetProjectJira(ctx, "proj-1")
	require.NoError(t, err)
	assert.True(t, projStatus.Linked)
	assert.Equal(t, []string{"Beta"}, projStatus.SharedWith)

	// AssignProjectJira
	assigned, err := c.Jira().AssignProjectJira(ctx, "proj-1", &AssignProjectJiraRequest{
		ServiceAccountID: "asa-1",
		AccessLevel:      "read",
		Updated:          &now,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, lastMethod)
	assert.Equal(t, "read", assigned.AccessLevel)
	assert.Equal(t, "asa-1", lastBody["service_account_id"])

	// BindProjectJira
	bound, err := c.Jira().BindProjectJira(ctx, "proj-1", &BindProjectJiraRequest{JiraProjectKey: "ENG"})
	require.NoError(t, err)
	assert.True(t, bound.Created)
	assert.Equal(t, "10001", bound.Binding.JiraProjectID)

	// VerifyProjectJira
	verified, err := c.Jira().VerifyProjectJira(ctx, "proj-1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, lastMethod)
	assert.True(t, verified.EffectiveReady)

	// UnbindProjectJira
	require.NoError(t, c.Jira().UnbindProjectJira(ctx, "proj-1", "10001"))
	assert.Equal(t, http.MethodDelete, lastMethod)
	assert.Equal(t, "/api/v1/projects/proj-1/jira/bindings/10001", lastPath)

	// UnassignProjectJira
	require.NoError(t, c.Jira().UnassignProjectJira(ctx, "proj-1"))
	assert.Equal(t, http.MethodDelete, lastMethod)
	assert.Equal(t, "/api/v1/projects/proj-1/jira", lastPath)
}

func TestJiraService_ProjectIDPathEscaping(t *testing.T) {
	const (
		rawProjectID = "org/proj%20name"
		escProjectID = "org%2Fproj%2520name"
		rawJiraID    = "100/1%2F2"
		escJiraID    = "100%2F1%252F2"
	)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	var gotPaths []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.Method+" "+r.URL.EscapedPath())
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v1/projects/"+escProjectID+"/jira":
			_ = json.NewEncoder(w).Encode(ProjectJiraStatus{
				Linked: true,
				Status: &JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
				Bindings: []JiraProjectBinding{{
					ID:                       "b-1",
					CloudID:                  "cloud-1",
					JiraProjectID:            "10001",
					JiraProjectKey:           "ENG",
					VerifiedAt:               now,
					VerifiedServiceAccountID: "asa-1",
					CheckedAt:                &now,
					State:                    "reproof_required",
					LastErrorCode:            "jira_project_not_visible",
					ErrorCode:                "jira_project_not_visible",
				}},
			})
		case r.Method == http.MethodPut && r.URL.EscapedPath() == "/api/v1/projects/"+escProjectID+"/jira":
			_ = json.NewEncoder(w).Encode(ProjectJiraStatus{Linked: true})
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/api/v1/projects/"+escProjectID+"/jira/bindings":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(BindProjectJiraResponse{Created: true})
		case r.Method == http.MethodDelete && r.URL.EscapedPath() == "/api/v1/projects/"+escProjectID+"/jira/bindings/"+escJiraID:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/api/v1/projects/"+escProjectID+"/jira/verify":
			_ = json.NewEncoder(w).Encode(ProjectJiraStatus{Linked: true})
		case r.Method == http.MethodDelete && r.URL.EscapedPath() == "/api/v1/projects/"+escProjectID+"/jira":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	c, err := New(ts.URL)
	require.NoError(t, err)
	ctx := context.Background()

	status, err := c.Jira().GetProjectJira(ctx, rawProjectID)
	require.NoError(t, err)
	require.Len(t, status.Bindings, 1)
	assert.Equal(t, "reproof_required", status.Bindings[0].State)
	assert.Equal(t, "jira_project_not_visible", status.Bindings[0].LastErrorCode)
	assert.Equal(t, "asa-1", status.Bindings[0].VerifiedServiceAccountID)
	require.NotNil(t, status.Bindings[0].CheckedAt)

	_, err = c.Jira().AssignProjectJira(ctx, rawProjectID, &AssignProjectJiraRequest{ServiceAccountID: "asa-1", AccessLevel: "read"})
	require.NoError(t, err)

	_, err = c.Jira().BindProjectJira(ctx, rawProjectID, &BindProjectJiraRequest{JiraProjectKey: "ENG"})
	require.NoError(t, err)

	require.NoError(t, c.Jira().UnbindProjectJira(ctx, rawProjectID, rawJiraID))

	_, err = c.Jira().VerifyProjectJira(ctx, rawProjectID)
	require.NoError(t, err)

	require.NoError(t, c.Jira().UnassignProjectJira(ctx, rawProjectID))

	assert.Equal(t, []string{
		"GET /api/v1/projects/" + escProjectID + "/jira",
		"PUT /api/v1/projects/" + escProjectID + "/jira",
		"POST /api/v1/projects/" + escProjectID + "/jira/bindings",
		"DELETE /api/v1/projects/" + escProjectID + "/jira/bindings/" + escJiraID,
		"POST /api/v1/projects/" + escProjectID + "/jira/verify",
		"DELETE /api/v1/projects/" + escProjectID + "/jira",
	}, gotPaths)
}
