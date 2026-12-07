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
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

const (
	scimConfigPath = "/api/v1/admin/scim/config"
	scimTokensPath = "/api/v1/admin/scim/tokens"
)

// SCIMService provides administrative operations on the Hub's SCIM 2.0
// provisioning configuration and bearer tokens (/api/v1/admin/scim/*).
type SCIMService interface {
	// GetConfig retrieves the Hub's effective SCIM 2.0 configuration
	// (GET /api/v1/admin/scim/config).
	GetConfig(ctx context.Context) (*SCIMConfig, error)

	// UpdateConfig partially updates the Hub's SCIM 2.0 configuration
	// (PUT /api/v1/admin/scim/config). Only non-nil fields in req are sent.
	UpdateConfig(ctx context.Context, req *UpdateSCIMConfigRequest) (*SCIMConfig, error)

	// ListTokens returns paginated SCIM bearer token metadata
	// (GET /api/v1/admin/scim/tokens). Never returns raw token material.
	ListTokens(ctx context.Context, opts *ListSCIMTokensOptions) (*ListSCIMTokensResponse, error)

	// CreateToken mints a new SCIM bearer token and returns the raw bearer
	// value once (POST /api/v1/admin/scim/tokens). Uses a single-attempt
	// non-retrying POST so retries cannot mint duplicate tokens.
	CreateToken(ctx context.Context, req *CreateSCIMTokenRequest) (*CreateSCIMTokenResponse, error)

	// RevokeToken soft-revokes a SCIM bearer token
	// (POST /api/v1/admin/scim/tokens/{id}/revoke).
	RevokeToken(ctx context.Context, id string) error

	// DeleteToken permanently deletes a SCIM bearer token
	// (DELETE /api/v1/admin/scim/tokens/{id}).
	DeleteToken(ctx context.Context, id string) error
}

type scimService struct {
	c *client
}

// SCIMConfig is the API response for GET/PUT /api/v1/admin/scim/config.
type SCIMConfig struct {
	Enabled            bool   `json:"enabled"`
	MaxTokens          int    `json:"max_tokens"`
	TokenMaxExpiryDays int    `json:"token_max_expiry_days"`
	RateLimitPerMinute int    `json:"rate_limit_per_minute"`
	DeleteMode         string `json:"delete_mode"`
}

// UpdateSCIMConfigRequest is the request body for PUT /api/v1/admin/scim/config.
// Only non-nil fields are serialized and modified.
type UpdateSCIMConfigRequest struct {
	Enabled            *bool   `json:"enabled,omitempty"`
	MaxTokens          *int    `json:"max_tokens,omitempty"`
	TokenMaxExpiryDays *int    `json:"token_max_expiry_days,omitempty"`
	RateLimitPerMinute *int    `json:"rate_limit_per_minute,omitempty"`
	DeleteMode         *string `json:"delete_mode,omitempty"`
}

// SCIMToken represents a SCIM bearer token metadata record. Raw token material
// and key hashes are never present here.
type SCIMToken struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Prefix    string     `json:"prefix"`
	CreatedBy string     `json:"created_by,omitempty"`
	Created   time.Time  `json:"created"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	LastUsed  *time.Time `json:"last_used,omitempty"`
	Revoked   bool       `json:"revoked"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	RevokedBy string     `json:"revoked_by,omitempty"`
}

// ListSCIMTokensOptions controls query parameters for GET /api/v1/admin/scim/tokens.
type ListSCIMTokensOptions struct {
	IncludeRevoked bool
	Limit          int
	Cursor         string
}

// ListSCIMTokensResponse is the paginated response for GET /api/v1/admin/scim/tokens.
type ListSCIMTokensResponse struct {
	Items      []SCIMToken `json:"items"`
	NextCursor string      `json:"nextCursor,omitempty"`
	TotalCount int         `json:"totalCount"`
}

// CreateSCIMTokenRequest is the request body for POST /api/v1/admin/scim/tokens.
type CreateSCIMTokenRequest struct {
	Name          string     `json:"name"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	ExpiresInDays *int       `json:"expires_in_days,omitempty"`
}

// CreateSCIMTokenResponse is the one-time response for POST /api/v1/admin/scim/tokens
// containing the raw bearer token.
type CreateSCIMTokenResponse struct {
	SCIMToken
	Token string `json:"token"`
}

// LogValue implements slog.LogValuer so the raw SCIM bearer token can never
// leak into structured logs if a CreateSCIMTokenResponse is logged directly.
func (r CreateSCIMTokenResponse) LogValue() slog.Value {
	attrs := []slog.Attr{
		slog.String("id", r.ID),
		slog.String("name", r.Name),
		slog.String("prefix", r.Prefix),
		slog.String("created_by", r.CreatedBy),
		slog.Time("created", r.Created),
		slog.Bool("revoked", r.Revoked),
		slog.String("token", "[REDACTED]"),
	}
	if r.ExpiresAt != nil {
		attrs = append(attrs, slog.Time("expires_at", *r.ExpiresAt))
	}
	return slog.GroupValue(attrs...)
}

func (s *scimService) GetConfig(ctx context.Context) (*SCIMConfig, error) {
	resp, err := s.c.get(ctx, scimConfigPath, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[SCIMConfig](resp)
}

func (s *scimService) UpdateConfig(ctx context.Context, req *UpdateSCIMConfigRequest) (*SCIMConfig, error) {
	if req == nil {
		return nil, errors.New("update SCIM config request is required")
	}
	resp, err := s.c.put(ctx, scimConfigPath, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[SCIMConfig](resp)
}

func (s *scimService) ListTokens(ctx context.Context, opts *ListSCIMTokensOptions) (*ListSCIMTokensResponse, error) {
	query := url.Values{}
	if opts != nil {
		if opts.IncludeRevoked {
			query.Set("include_revoked", "true")
		}
		if opts.Limit > 0 {
			query.Set("limit", strconv.Itoa(opts.Limit))
		}
		if opts.Cursor != "" {
			query.Set("cursor", opts.Cursor)
		}
	}
	resp, err := s.c.getWithQuery(ctx, scimTokensPath, query, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListSCIMTokensResponse](resp)
}

func (s *scimService) CreateToken(ctx context.Context, req *CreateSCIMTokenRequest) (*CreateSCIMTokenResponse, error) {
	if req == nil {
		return nil, errors.New("create SCIM token request is required")
	}
	resp, err := s.c.postNoRetry(ctx, scimTokensPath, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[CreateSCIMTokenResponse](resp)
}

func (s *scimService) RevokeToken(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("SCIM token id is required")
	}
	path := scimTokensPath + "/" + url.PathEscape(id) + "/revoke"
	resp, err := s.c.post(ctx, path, nil, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

func (s *scimService) DeleteToken(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("SCIM token id is required")
	}
	path := scimTokensPath + "/" + url.PathEscape(id)
	resp, err := s.c.delete(ctx, path, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}
