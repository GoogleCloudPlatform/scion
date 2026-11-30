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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

const (
	jiraConfigPath              = "/api/v1/jira"
	jiraWebhookSecretRotatePath = "/api/v1/jira/webhook-secret/rotate"
)

// JiraService provides administrative operations on the Hub's Jira Cloud
// site integration (ptone/scion#10054, Phase A1).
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
