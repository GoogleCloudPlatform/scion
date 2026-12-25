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

package store

import (
	"context"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/google/uuid"
)

const (
	// MCPOAuthAccessTokenPrefix distinguishes opaque MCP OAuth 2.1 access tokens
	// from PATs, dev tokens, delegated agent tokens, and JWTs.
	MCPOAuthAccessTokenPrefix = "scion_oat_"
	// MCPOAuthRefreshTokenPrefix distinguishes opaque MCP OAuth 2.1 refresh tokens.
	MCPOAuthRefreshTokenPrefix = "scion_ort_"

	MCPOAuthClientKindStatic = "static"
	MCPOAuthClientKindDCR    = "dcr"
	MCPOAuthClientKindCIMD   = "cimd"

	// MCPOAuthDCRClientPrefix distinguishes RFC 7591 dynamically registered
	// MCP OAuth 2.1 public clients.
	MCPOAuthDCRClientPrefix = "scion_dcr_"
)

// MCPOAuthClient is a dynamically registered OAuth 2.1 public client (RFC 7591).
type MCPOAuthClient struct {
	ID                 string
	ClientID           string
	ClientName         string
	RedirectURIs       []string
	AllowedScopes      []string
	RegistrationIPHash string
	LastUsedAt         *time.Time
	CreatedAt          time.Time
	ExpiresAt          *time.Time
}

// MCPOAuthAuthRequest is a persisted short-lived pending OAuth 2.1 authorization request.
type MCPOAuthAuthRequest struct {
	ID            string
	ClientID      string
	ClientName    string
	ClientKind    string
	RedirectURI   string
	CodeChallenge string
	Resource      string
	Scopes        []string
	State         string
	ConsumedAt    *time.Time
	ExpiresAt     time.Time
	CreatedAt     time.Time
}

// MCPOAuthGrant is a user's approved OAuth 2.1 consent grant for an MCP client.
type MCPOAuthGrant struct {
	ID                      string
	UserID                  string
	ClientID                string
	ClientName              string
	ClientKind              string
	Resource                string
	BoundaryKind            string
	ProjectID               string
	Scopes                  []string
	CeilingVersion          int
	CeilingPermissionIDs    []string
	CeilingPermissionIDsSet bool
	Revoked                 bool
	RevokedAt               *time.Time
	LastUsedAt              *time.Time
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// ValidateBoundary enforces the boundary_kind / project_id invariant.
func (g *MCPOAuthGrant) ValidateBoundary() error {
	return validateMCPOAuthBoundary(g.BoundaryKind, g.ProjectID)
}

// NormalizedCeiling returns the grant's frozen permission ceiling.
func (g *MCPOAuthGrant) NormalizedCeiling() permissions.FrozenPermissionCeiling {
	if g.CeilingVersion == int(permissions.CeilingVersionV1) && g.CeilingPermissionIDsSet {
		ids := make([]string, len(g.CeilingPermissionIDs))
		copy(ids, g.CeilingPermissionIDs)
		return permissions.FrozenPermissionCeiling{
			Version:       permissions.CeilingVersionV1,
			PermissionIDs: ids,
		}
	}
	// Fail closed for unspecified or unset ceilings on OAuth grants.
	return permissions.FrozenPermissionCeiling{}
}

// MCPOAuthAuthCode is a single-use, short-lived OAuth 2.1 authorization code.
type MCPOAuthAuthCode struct {
	ID            string
	CodeHash      string
	GrantID       string
	UserID        string
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	Resource      string
	Scopes        []string
	ConsumedAt    *time.Time
	ExpiresAt     time.Time
	CreatedAt     time.Time
}

// MCPOAuthAccessToken is an opaque, audience-bound OAuth 2.1 access token (scion_oat_*).
type MCPOAuthAccessToken struct {
	ID                      string
	GrantID                 string
	UserID                  string
	ClientID                string
	KeyHash                 string
	Prefix                  string
	Resource                string
	BoundaryKind            string
	ProjectID               string
	Scopes                  []string
	CeilingVersion          int
	CeilingPermissionIDs    []string
	CeilingPermissionIDsSet bool
	Revoked                 bool
	ExpiresAt               time.Time
	LastUsedAt              *time.Time
	CreatedAt               time.Time
}

// ValidateBoundary enforces the boundary_kind / project_id invariant.
func (t *MCPOAuthAccessToken) ValidateBoundary() error {
	return validateMCPOAuthBoundary(t.BoundaryKind, t.ProjectID)
}

// NormalizedCeiling returns the token's frozen permission ceiling.
func (t *MCPOAuthAccessToken) NormalizedCeiling() permissions.FrozenPermissionCeiling {
	if t.CeilingVersion == int(permissions.CeilingVersionV1) && t.CeilingPermissionIDsSet {
		ids := make([]string, len(t.CeilingPermissionIDs))
		copy(ids, t.CeilingPermissionIDs)
		return permissions.FrozenPermissionCeiling{
			Version:       permissions.CeilingVersionV1,
			PermissionIDs: ids,
		}
	}
	// Fail closed for unspecified or unset ceilings on OAuth tokens.
	return permissions.FrozenPermissionCeiling{}
}

func validateMCPOAuthBoundary(boundaryKind, projectID string) error {
	kind := permissions.BoundaryKind(boundaryKind)
	if !permissions.ValidBoundary(kind, projectID) {
		return fmt.Errorf("%w: kind=%q project_id_set=%v", ErrInvalidUATBoundary, boundaryKind, projectID != "")
	}
	if kind == permissions.BoundaryKindProject {
		id, err := uuid.Parse(projectID)
		if err != nil {
			return fmt.Errorf("%w: project id is not a valid UUID", ErrInvalidUATBoundary)
		}
		if id == uuid.Nil {
			return fmt.Errorf("%w: project id is the nil UUID", ErrInvalidUATBoundary)
		}
	}
	return nil
}

// MCPOAuthRefreshToken is a rotating, revocable OAuth 2.1 refresh token (scion_ort_*).
type MCPOAuthRefreshToken struct {
	ID        string
	GrantID   string
	ParentID  string
	UserID    string
	ClientID  string
	TokenHash string
	Resource  string
	RotatedAt *time.Time
	Revoked   bool
	ExpiresAt time.Time
	CreatedAt time.Time
}

// MCPOAuthSweepCutoffs defines the retention cutoffs for purging past-retention
// expired and terminal MCP OAuth rows. Every cutoff is a strict upper bound.
type MCPOAuthSweepCutoffs struct {
	AuthRequestsExpiresBefore   time.Time
	AuthCodesExpiresBefore      time.Time
	AccessTokensExpiresBefore   time.Time
	RefreshTokensTerminalBefore time.Time
	GrantsRevokedBefore         time.Time
	ClientsExpiresBefore        time.Time
}

// MCPOAuthSweepResult counts rows purged per table during a lifecycle sweep.
type MCPOAuthSweepResult struct {
	AuthRequestsDeleted  int
	AuthCodesDeleted     int
	AccessTokensDeleted  int
	RefreshTokensDeleted int
	GrantsDeleted        int
	ClientsDeleted       int
}

// MCPOAuthStore defines persistence operations for the MCP OAuth 2.1 Authorization Server.
type MCPOAuthStore interface {
	CreateMCPOAuthClient(ctx context.Context, client *MCPOAuthClient) error
	GetMCPOAuthClientByClientID(ctx context.Context, clientID string) (*MCPOAuthClient, error)
	CountActiveMCPOAuthClients(ctx context.Context, now time.Time) (int, error)
	TouchMCPOAuthClientLastUsed(ctx context.Context, id string, usedAt time.Time, expiresAt time.Time) error

	CreateMCPOAuthAuthRequest(ctx context.Context, req *MCPOAuthAuthRequest) error
	GetMCPOAuthAuthRequest(ctx context.Context, id string) (*MCPOAuthAuthRequest, error)
	ConsumeMCPOAuthAuthRequest(ctx context.Context, id string, now time.Time) (bool, error)
	ApproveMCPOAuthConsent(ctx context.Context, requestID string, now time.Time, grant *MCPOAuthGrant, code *MCPOAuthAuthCode) (bool, error)

	GetMCPOAuthAuthCodeByHash(ctx context.Context, codeHash string) (*MCPOAuthAuthCode, error)
	ConsumeMCPOAuthAuthCodeAndMintAccessToken(ctx context.Context, codeID string, now time.Time, token *MCPOAuthAccessToken) (bool, error)
	ConsumeMCPOAuthAuthCodeAndMintTokens(ctx context.Context, codeID string, now time.Time, accessToken *MCPOAuthAccessToken, refreshToken *MCPOAuthRefreshToken) (bool, error)

	GetMCPOAuthGrant(ctx context.Context, id string) (*MCPOAuthGrant, error)
	ListMCPOAuthGrantsByUser(ctx context.Context, userID string) ([]*MCPOAuthGrant, error)
	RevokeMCPOAuthGrantFamily(ctx context.Context, grantID string, now time.Time) error
	RevokeMCPOAuthForUser(ctx context.Context, userID string, now time.Time) (int, error)
	RevokeMCPOAuthGrantFamilyForUser(ctx context.Context, grantID, userID string, now time.Time) (bool, error)

	GetMCPOAuthAccessToken(ctx context.Context, id string) (*MCPOAuthAccessToken, error)
	GetMCPOAuthAccessTokenByHash(ctx context.Context, keyHash string) (*MCPOAuthAccessToken, error)
	RevokeMCPOAuthAccessToken(ctx context.Context, id string) error
	TouchMCPOAuthAccessTokenLastUsed(ctx context.Context, id string, usedAt time.Time) error

	GetMCPOAuthRefreshTokenByHash(ctx context.Context, tokenHash string) (*MCPOAuthRefreshToken, error)
	RotateMCPOAuthRefreshToken(ctx context.Context, oldRefreshTokenID string, now time.Time, newRefreshToken *MCPOAuthRefreshToken, newAccessToken *MCPOAuthAccessToken) (bool, error)

	SweepMCPOAuthExpired(ctx context.Context, cutoffs MCPOAuthSweepCutoffs) (MCPOAuthSweepResult, error)
}
