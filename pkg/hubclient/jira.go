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
	jiraLinksPath               = "/api/v1/jira/links"
)

// JiraService provides administrative and project-scoped operations on the
// Hub's Jira Cloud site integration, Atlassian service account pool, and
// project links/bindings (ptone/scion#10054).
type JiraService interface {
	// GetConfig retrieves the Hub's Jira Cloud site configuration and readiness
	// (GET /api/v1/jira). Never returns secret values.
	GetConfig(ctx context.Context) (*JiraConfig, error)

	// UpdateConfig updates the Hub's Jira Cloud site configuration
	// (PUT /api/v1/jira). Only non-nil fields in req are sent.
	UpdateConfig(ctx context.Context, req *UpdateJiraConfigRequest, opts *UpdateJiraConfigOptions) (*JiraConfig, error)

	// DeleteConfig disconnects the Hub's Jira Cloud site configuration
	// (DELETE /api/v1/jira[?force=true]).
	DeleteConfig(ctx context.Context, opts *DeleteJiraConfigOptions) error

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

	// ListLinks lists all Jira-linked Scion projects for the Hub admin overview
	// (GET /api/v1/jira/links).
	ListLinks(ctx context.Context) (*ListJiraLinksResponse, error)

	// GetProjectJira retrieves the unified Jira read model for a Scion project
	// (GET /api/v1/projects/{id}/jira).
	GetProjectJira(ctx context.Context, projectID string) (*ProjectJiraStatus, error)

	// AssignProjectJira assigns or reassigns a Hub-pool Atlassian service
	// account and access level to a Scion project (PUT /api/v1/projects/{id}/jira).
	AssignProjectJira(ctx context.Context, projectID string, req *AssignProjectJiraRequest) (*ProjectJiraStatus, error)

	// UnassignProjectJira removes a Scion project's Jira link and cascaded
	// bindings (DELETE /api/v1/projects/{id}/jira).
	UnassignProjectJira(ctx context.Context, projectID string) error

	// BindProjectJira proves access and binds a Jira Cloud project key to a
	// Scion project (POST /api/v1/projects/{id}/jira/bindings).
	BindProjectJira(ctx context.Context, projectID string, req *BindProjectJiraRequest) (*BindProjectJiraResponse, error)

	// UnbindProjectJira removes a Jira project binding from a Scion project
	// (DELETE /api/v1/projects/{id}/jira/bindings/{jira_project_id}).
	UnbindProjectJira(ctx context.Context, projectID, jiraProjectID string) error

	// VerifyProjectJira re-proves all Jira project bindings for a Scion project
	// (POST /api/v1/projects/{id}/jira/verify).
	VerifyProjectJira(ctx context.Context, projectID string) (*ProjectJiraStatus, error)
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

// DeleteJiraConfigOptions controls optional query parameters on DELETE /api/v1/jira.
type DeleteJiraConfigOptions struct {
	Force bool
}

func (s *jiraService) DeleteConfig(ctx context.Context, opts *DeleteJiraConfigOptions) error {
	path := jiraConfigPath
	if opts != nil && opts.Force {
		path += "?force=true"
	}
	resp, err := s.c.delete(ctx, path, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// JiraProjectLinkStatus mirrors store.JiraProjectLinkStatus for Hub API responses.
type JiraProjectLinkStatus struct {
	State     string            `json:"state"`
	CheckedAt *time.Time        `json:"checked_at,omitempty"`
	Bindings  map[string]string `json:"bindings,omitempty"`
}

// JiraAssignedASASummary is the non-secret ASA summary exposed on project-scoped
// Jira read models (never includes client_id or secrets).
type JiraAssignedASASummary struct {
	ID          string                   `json:"id"`
	Name        string                   `json:"name"`
	DisplayName string                   `json:"display_name"`
	AccountID   string                   `json:"account_id"`
	Status      JiraServiceAccountStatus `json:"status"`
}

// JiraProjectBinding is a Jira Cloud project binding returned by the Hub API.
type JiraProjectBinding struct {
	ID                       string     `json:"id"`
	CloudID                  string     `json:"cloud_id"`
	JiraProjectID            string     `json:"jira_project_id"`
	JiraProjectKey           string     `json:"jira_project_key"`
	VerifiedAt               time.Time  `json:"verified_at"`
	VerifiedServiceAccountID string     `json:"verified_service_account_id,omitempty"`
	CheckedAt                *time.Time `json:"checked_at,omitempty"`
	State                    string     `json:"state,omitempty"`
	LastErrorCode            string     `json:"last_error_code,omitempty"`
	ErrorCode                string     `json:"error_code,omitempty"`
	SiteMismatch             bool       `json:"site_mismatch,omitempty"`
}

// JiraAdminLinkSummary is one row in GET /api/v1/jira/links.
type JiraAdminLinkSummary struct {
	ProjectID                 string                `json:"project_id"`
	ProjectName               string                `json:"project_name"`
	ProjectSlug               string                `json:"project_slug,omitempty"`
	ServiceAccountID          string                `json:"service_account_id"`
	ServiceAccountName        string                `json:"service_account_name"`
	ServiceAccountDisplayName string                `json:"service_account_display_name"`
	ServiceAccountAccountID   string                `json:"service_account_account_id"`
	ServiceAccountState       string                `json:"service_account_state"`
	AccessLevel               string                `json:"access_level"`
	TriggersEnabled           bool                  `json:"triggers_enabled"`
	Status                    JiraProjectLinkStatus `json:"status"`
	// EffectiveReady reports delivery/configuration readiness (site configured,
	// ASA ok, and either at least one ok binding or no bindings yet — not
	// webhook fan-out readiness, which requires at least one ok binding).
	EffectiveReady bool                 `json:"effective_ready"`
	Bindings       []JiraProjectBinding `json:"bindings"`
	Created        time.Time            `json:"created"`
	Updated        time.Time            `json:"updated"`
}

// ListJiraLinksResponse is the response payload for GET /api/v1/jira/links.
type ListJiraLinksResponse struct {
	Links []JiraAdminLinkSummary `json:"links"`
	Total int                    `json:"total"`
}

// ProjectJiraStatus is the unified read model returned by
// GET/PUT /api/v1/projects/{id}/jira and POST /api/v1/projects/{id}/jira/verify.
type ProjectJiraStatus struct {
	SiteConfigured  bool                    `json:"site_configured"`
	CloudIDResolved bool                    `json:"cloud_id_resolved"`
	SiteURL         string                  `json:"site_url,omitempty"`
	CloudID         string                  `json:"cloud_id,omitempty"`
	Linked          bool                    `json:"linked"`
	ServiceAccount  *JiraAssignedASASummary `json:"service_account,omitempty"`
	AccessLevel     string                  `json:"access_level,omitempty"`
	MCPAvailable    bool                    `json:"mcp_available"`
	TriggersEnabled bool                    `json:"triggers_enabled"`
	Status          *JiraProjectLinkStatus  `json:"status,omitempty"`
	// EffectiveReady reports delivery/configuration readiness (site configured,
	// ASA ok, and either at least one ok binding or no bindings yet — not
	// webhook fan-out readiness, which requires at least one ok binding).
	EffectiveReady        bool                 `json:"effective_ready"`
	Bindings              []JiraProjectBinding `json:"bindings"`
	SharedWith            []string             `json:"shared_with"`
	SharedWithHiddenCount int                  `json:"shared_with_hidden_count"`
	CanBind               bool                 `json:"can_bind"`
	CanAssign             bool                 `json:"can_assign"`
	Updated               *time.Time           `json:"updated,omitempty"`
}

// AssignProjectJiraRequest is the request body for PUT /api/v1/projects/{id}/jira.
type AssignProjectJiraRequest struct {
	ServiceAccountID string     `json:"service_account_id"`
	AccessLevel      string     `json:"access_level"`
	Updated          *time.Time `json:"updated,omitempty"`
}

// BindProjectJiraRequest is the request body for POST /api/v1/projects/{id}/jira/bindings.
type BindProjectJiraRequest struct {
	JiraProjectKey string `json:"jira_project_key"`
}

// BindProjectJiraResponse is the response body for POST /api/v1/projects/{id}/jira/bindings.
type BindProjectJiraResponse struct {
	Binding JiraProjectBinding    `json:"binding"`
	Created bool                  `json:"created"`
	Updated bool                  `json:"updated"`
	Status  JiraProjectLinkStatus `json:"status"`
}

func projectJiraPath(projectID string) string {
	return "/api/v1/projects/" + url.PathEscape(projectID) + "/jira"
}

func (s *jiraService) ListLinks(ctx context.Context) (*ListJiraLinksResponse, error) {
	resp, err := s.c.get(ctx, jiraLinksPath, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListJiraLinksResponse](resp)
}

func (s *jiraService) GetProjectJira(ctx context.Context, projectID string) (*ProjectJiraStatus, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, errors.New("project id is required")
	}
	resp, err := s.c.get(ctx, projectJiraPath(projectID), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectJiraStatus](resp)
}

func (s *jiraService) AssignProjectJira(ctx context.Context, projectID string, req *AssignProjectJiraRequest) (*ProjectJiraStatus, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, errors.New("project id is required")
	}
	if req == nil {
		return nil, errors.New("assign project Jira request is required")
	}
	resp, err := s.c.put(ctx, projectJiraPath(projectID), req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectJiraStatus](resp)
}

func (s *jiraService) UnassignProjectJira(ctx context.Context, projectID string) error {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return errors.New("project id is required")
	}
	resp, err := s.c.delete(ctx, projectJiraPath(projectID), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

func (s *jiraService) BindProjectJira(ctx context.Context, projectID string, req *BindProjectJiraRequest) (*BindProjectJiraResponse, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, errors.New("project id is required")
	}
	if req == nil {
		return nil, errors.New("bind project Jira request is required")
	}
	resp, err := s.c.post(ctx, projectJiraPath(projectID)+"/bindings", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[BindProjectJiraResponse](resp)
}

func (s *jiraService) UnbindProjectJira(ctx context.Context, projectID, jiraProjectID string) error {
	projectID = strings.TrimSpace(projectID)
	jiraProjectID = strings.TrimSpace(jiraProjectID)
	if projectID == "" {
		return errors.New("project id is required")
	}
	if jiraProjectID == "" {
		return errors.New("jira project id is required")
	}
	path := projectJiraPath(projectID) + "/bindings/" + url.PathEscape(jiraProjectID)
	resp, err := s.c.delete(ctx, path, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

func (s *jiraService) VerifyProjectJira(ctx context.Context, projectID string) (*ProjectJiraStatus, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, errors.New("project id is required")
	}
	resp, err := s.c.post(ctx, projectJiraPath(projectID)+"/verify", nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectJiraStatus](resp)
}
