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

// MCPGrantService handles user-owned MCP OAuth 2.1 connected-app grants.
type MCPGrantService interface {
	// List returns the authenticated user's active MCP OAuth 2.1 grants.
	List(ctx context.Context) (*ListMCPGrantsResponse, error)

	// Revoke atomically revokes the specified grant and all its access and
	// refresh tokens.
	Revoke(ctx context.Context, id string) error
}

type mcpGrantService struct {
	c *client
}

// MCPGrantInfo is the sanitized grant projection returned by
// GET /api/v1/users/me/oauth-grants.
type MCPGrantInfo struct {
	ID           string     `json:"id"`
	ClientID     string     `json:"client_id"`
	ClientName   string     `json:"client_name"`
	ClientKind   string     `json:"client_kind"`
	Scopes       []string   `json:"scopes"`
	BoundaryKind string     `json:"boundary_kind"`
	ProjectID    string     `json:"project_id,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	LastUsedAt   *time.Time `json:"last_used_at,omitempty"`
}

// ListMCPGrantsResponse is the response envelope for GET /api/v1/users/me/oauth-grants.
type ListMCPGrantsResponse struct {
	Grants []MCPGrantInfo `json:"grants"`
}

func (s *mcpGrantService) List(ctx context.Context) (*ListMCPGrantsResponse, error) {
	resp, err := s.c.transport.Get(ctx, "/api/v1/users/me/oauth-grants", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListMCPGrantsResponse](resp)
}

func (s *mcpGrantService) Revoke(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("grant ID is required")
	}
	resp, err := s.c.transport.Delete(ctx, "/api/v1/users/me/oauth-grants/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}
