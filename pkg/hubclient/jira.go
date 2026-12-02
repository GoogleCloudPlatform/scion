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
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

const (
	jiraConfigPath              = "/api/v1/jira"
	jiraWebhookSecretRotatePath = "/api/v1/jira/webhook-secret/rotate"
	jiraServiceAccountsPath     = "/api/v1/jira/service-accounts"
)

// JiraService provides administrative operations on the Hub's Jira Cloud
// site integration and Atlassian service account pool (ptone/scion#10054).
type JiraService interface {
	// GetConfig retrieves the Hub's Jira Cloud site configuration and readiness
	// (GET /api/v1/jira). Never returns secret values.
	GetConfig(ctx context.Context) (*JiraConfig, error)

	// UpdateConfig updates the Hub's Jira Cloud site configuration
	// (PUT /api/v1/jira). Only non-nil fields in req are sent.
	UpdateConfig(ctx context.Context, req *UpdateJiraConfigRequest, opts *UpdateJiraConfigOptions) (*JiraConfig, error)

	// RotateWebhookSecret generates a new Jira webhook signing secret, keeps
	// the previous secret valid for 24h, and returns the new secret once
	// (POST /api/v1/jira/webhook-secret/rotate).
	RotateWebhookSecret(ctx context.Context) (*JiraWebhookSecretRotateResponse, error)

	// ListServiceAccounts lists all Hub-pool Atlassian service accounts
	// (GET /api/v1/jira/service-accounts). Never returns secret values.
	ListServiceAccounts(ctx context.Context) (*ListJiraServiceAccountsResponse, error)

	// CreateServiceAccount registers a new Atlassian service account in the Hub
	// pool after verifying its OAuth credentials (POST /api/v1/jira/service-accounts).
	CreateServiceAccount(ctx context.Context, req *CreateJiraServiceAccountRequest) (*JiraServiceAccount, error)

	// UpdateServiceAccount renames or rotates credentials for a Hub-pool
	// Atlassian service account (PUT /api/v1/jira/service-accounts/{id}).
	UpdateServiceAccount(ctx context.Context, id string, req *UpdateJiraServiceAccountRequest) (*JiraServiceAccount, error)

	// DeleteServiceAccount removes a Hub-pool Atlassian service account and all
	// of its hub-scoped internal secrets (DELETE /api/v1/jira/service-accounts/{id}).
	DeleteServiceAccount(ctx context.Context, id string, opts *DeleteJiraServiceAccountOptions) error

	// VerifyServiceAccount re-runs OAuth, Jira myself, and Rovo MCP probes for
	// an Atlassian service account (POST /api/v1/jira/service-accounts/{id}/verify).
	VerifyServiceAccount(ctx context.Context, id string) (*JiraServiceAccount, error)
}

type jiraService struct {
	c *client
}

// JiraReadiness reports site readiness metadata on GET/PUT /api/v1/jira.
type JiraReadiness struct {
	CloudIDResolved    bool       `json:"cloud_id_resolved"`
	LastDeliveryAt     *time.Time `json:"last_delivery_at,omitempty"`
	LastDeliveryResult string     `json:"last_delivery_result,omitempty"`
}

// JiraConfig is the response payload for GET/PUT /api/v1/jira.
type JiraConfig struct {
	SiteURL                 string        `json:"site_url"`
	CloudID                 string        `json:"cloud_id"`
	WebhooksEnabled         bool          `json:"webhooks_enabled"`
	MCPEnabled              bool          `json:"mcp_enabled"`
	MCPURL                  string        `json:"mcp_url"`
	APIBaseURL              string        `json:"api_base_url"`
	AuthURL                 string        `json:"auth_url"`
	Configured              bool          `json:"configured"`
	WebhookSecretSet        bool          `json:"webhook_secret_set"`
	PreviousSecretExpiresAt *time.Time    `json:"previous_secret_expires_at,omitempty"`
	WebhookURL              string        `json:"webhook_url"`
	Readiness               JiraReadiness `json:"readiness"`
	CloudIDError            string        `json:"cloud_id_error,omitempty"`
}

// UpdateJiraConfigRequest is the request body for PUT /api/v1/jira.
// Only non-nil fields are serialized and sent.
type UpdateJiraConfigRequest struct {
	SiteURL         *string `json:"site_url,omitempty"`
	CloudID         *string `json:"cloud_id,omitempty"`
	WebhooksEnabled *bool   `json:"webhooks_enabled,omitempty"`
	MCPEnabled      *bool   `json:"mcp_enabled,omitempty"`
	MCPURL          *string `json:"mcp_url,omitempty"`
	APIBaseURL      *string `json:"api_base_url,omitempty"`
	AuthURL         *string `json:"auth_url,omitempty"`
}

// UpdateJiraConfigOptions controls optional query parameters on PUT /api/v1/jira.
type UpdateJiraConfigOptions struct {
	Force bool
}

// JiraWebhookSecretRotateResponse is the one-time response payload for
// POST /api/v1/jira/webhook-secret/rotate.
type JiraWebhookSecretRotateResponse struct {
	Secret                  string     `json:"secret"`
	PreviousSecretExpiresAt *time.Time `json:"previous_secret_expires_at,omitempty"`
}

func (s *jiraService) GetConfig(ctx context.Context) (*JiraConfig, error) {
	resp, err := s.c.get(ctx, jiraConfigPath, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[JiraConfig](resp)
}

func (s *jiraService) UpdateConfig(ctx context.Context, req *UpdateJiraConfigRequest, opts *UpdateJiraConfigOptions) (*JiraConfig, error) {
	if req == nil {
		return nil, errors.New("update jira config request is required")
	}
	path := jiraConfigPath
	if opts != nil && opts.Force {
		path += "?force=true"
	}
	resp, err := s.c.put(ctx, path, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[JiraConfig](resp)
}

func (s *jiraService) RotateWebhookSecret(ctx context.Context) (*JiraWebhookSecretRotateResponse, error) {
	resp, err := s.c.post(ctx, jiraWebhookSecretRotatePath, nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[JiraWebhookSecretRotateResponse](resp)
}

// JiraServiceAccountStatus reports the latest verification/health state of a
// Hub-pool Atlassian service account.
type JiraServiceAccountStatus struct {
	State         string     `json:"state"`
	CheckedAt     *time.Time `json:"checked_at,omitempty"`
	LastErrorCode string     `json:"last_error_code,omitempty"`
	MCPOK         *bool      `json:"mcp_ok,omitempty"`
	MCPReadOK     *bool      `json:"mcp_read_ok,omitempty"`
	MCPErrorCode  string     `json:"mcp_error_code,omitempty"`
}

// JiraServiceAccount is the response payload for an Atlassian service account
// in the Hub pool. Secret values are never returned.
type JiraServiceAccount struct {
	ID                   string                   `json:"id"`
	Name                 string                   `json:"name"`
	ClientID             string                   `json:"client_id"`
	AccountID            string                   `json:"account_id"`
	DisplayName          string                   `json:"display_name"`
	GrantedScopes        []string                 `json:"granted_scopes"`
	MCPKeyPresent        bool                     `json:"mcp_key_present"`
	MCPReadKeyPresent    bool                     `json:"mcp_read_key_present"`
	MCPKeySetAt          *time.Time               `json:"mcp_key_set_at,omitempty"`
	MCPReadKeySetAt      *time.Time               `json:"mcp_read_key_set_at,omitempty"`
	Status               JiraServiceAccountStatus `json:"status"`
	AssignedProjectCount int                      `json:"assigned_project_count"`
	AssignedProjects     []string                 `json:"assigned_projects"`
	CreatedBy            string                   `json:"created_by,omitempty"`
	Created              time.Time                `json:"created"`
	Updated              time.Time                `json:"updated"`
}

// ListJiraServiceAccountsResponse is the response payload for
// GET /api/v1/jira/service-accounts.
type ListJiraServiceAccountsResponse struct {
	ServiceAccounts []JiraServiceAccount `json:"service_accounts"`
	Total           int                  `json:"total"`
}

// CreateJiraServiceAccountRequest is the request body for
// POST /api/v1/jira/service-accounts.
type CreateJiraServiceAccountRequest struct {
	Name          string `json:"name"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"`
	MCPAPIKey     string `json:"mcp_api_key,omitempty"`
	MCPReadAPIKey string `json:"mcp_read_api_key,omitempty"`
}

// UpdateJiraServiceAccountRequest is the request body for
// PUT /api/v1/jira/service-accounts/{id}. Only non-nil fields are serialized.
type UpdateJiraServiceAccountRequest struct {
	Name               *string    `json:"name,omitempty"`
	ClientID           *string    `json:"client_id,omitempty"`
	ClientSecret       *string    `json:"client_secret,omitempty"`
	MCPAPIKey          *string    `json:"mcp_api_key,omitempty"`
	MCPReadAPIKey      *string    `json:"mcp_read_api_key,omitempty"`
	ClearMCPAPIKey     bool       `json:"clear_mcp_api_key,omitempty"`
	ClearMCPReadAPIKey bool       `json:"clear_mcp_read_api_key,omitempty"`
	Updated            *time.Time `json:"updated,omitempty"`
}

// DeleteJiraServiceAccountOptions controls optional query parameters on
// DELETE /api/v1/jira/service-accounts/{id}.
type DeleteJiraServiceAccountOptions struct {
	Force bool
}

func (s *jiraService) ListServiceAccounts(ctx context.Context) (*ListJiraServiceAccountsResponse, error) {
	resp, err := s.c.get(ctx, jiraServiceAccountsPath, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListJiraServiceAccountsResponse](resp)
}

func (s *jiraService) CreateServiceAccount(ctx context.Context, req *CreateJiraServiceAccountRequest) (*JiraServiceAccount, error) {
	if req == nil {
		return nil, errors.New("create Jira Atlassian service account request is required")
	}
	resp, err := s.c.post(ctx, jiraServiceAccountsPath, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[JiraServiceAccount](resp)
}

func (s *jiraService) UpdateServiceAccount(ctx context.Context, id string, req *UpdateJiraServiceAccountRequest) (*JiraServiceAccount, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("jira Atlassian service account id is required")
	}
	if req == nil {
		return nil, errors.New("update Jira Atlassian service account request is required")
	}
	path := jiraServiceAccountsPath + "/" + url.PathEscape(id)
	resp, err := s.c.put(ctx, path, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[JiraServiceAccount](resp)
}

func (s *jiraService) DeleteServiceAccount(ctx context.Context, id string, opts *DeleteJiraServiceAccountOptions) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("jira Atlassian service account id is required")
	}
	path := jiraServiceAccountsPath + "/" + url.PathEscape(id)
	if opts != nil && opts.Force {
		path += "?force=true"
	}
	resp, err := s.c.delete(ctx, path, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

func (s *jiraService) VerifyServiceAccount(ctx context.Context, id string) (*JiraServiceAccount, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("jira Atlassian service account id is required")
	}
	path := jiraServiceAccountsPath + "/" + url.PathEscape(id) + "/verify"
	resp, err := s.c.post(ctx, path, nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[JiraServiceAccount](resp)
}
