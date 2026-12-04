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
)

// JiraServiceAccount status states (§3.3).
const (
	JiraASAStateOK         = "ok"
	JiraASAStateAuthFailed = "auth_failed"
	JiraASAStateUnverified = "unverified"
)

// Typed uniqueness conflict errors for JiraServiceAccount writes. Both wrap
// ErrAlreadyExists so generic conflict checks match, while API handlers can
// distinguish name vs Atlassian account_id collisions for 409 responses.
var (
	ErrJiraServiceAccountNameConflict      = fmt.Errorf("%w: jira service account name already exists", ErrAlreadyExists)
	ErrJiraServiceAccountAccountIDConflict = fmt.Errorf("%w: jira service account account_id already exists", ErrAlreadyExists)
)

// JiraServiceAccountStatus records the latest verification/health state of a
// hub-pool Atlassian service account.
type JiraServiceAccountStatus struct {
	State         string     `json:"state"`
	CheckedAt     *time.Time `json:"checked_at,omitempty"`
	LastErrorCode string     `json:"last_error_code,omitempty"`
	MCPOK         *bool      `json:"mcp_ok,omitempty"`
	MCPReadOK     *bool      `json:"mcp_read_ok,omitempty"`
	MCPErrorCode  string     `json:"mcp_error_code,omitempty"`
}

// JiraServiceAccount represents an Atlassian service account (ASA) registered
// in the Hub's pool (§3.3). Secret material (client_secret, mcp_api_key,
// mcp_read_api_key) is never stored on this row; it lives in hub-scoped
// SecretTypeInternal secret rows under "jira.asa.<id>.*".
type JiraServiceAccount struct {
	ID                string                   `json:"id"`
	Name              string                   `json:"name"`
	ClientID          string                   `json:"client_id"`
	AccountID         string                   `json:"account_id"`
	DisplayName       string                   `json:"display_name"`
	GrantedScopes     []string                 `json:"granted_scopes"`
	MCPKeyPresent     bool                     `json:"mcp_key_present"`
	MCPReadKeyPresent bool                     `json:"mcp_read_key_present"`
	MCPKeySetAt       *time.Time               `json:"mcp_key_set_at,omitempty"`
	MCPReadKeySetAt   *time.Time               `json:"mcp_read_key_set_at,omitempty"`
	Status            JiraServiceAccountStatus `json:"status"`
	CreatedBy         string                   `json:"created_by,omitempty"`
	Created           time.Time                `json:"created"`
	Updated           time.Time                `json:"updated"`
}

// JiraServiceAccountStatusUpdate describes a status-only update (plus optional
// refreshed DisplayName / GrantedScopes) guarded by a monotonic CheckedAt check.
type JiraServiceAccountStatusUpdate struct {
	Status        JiraServiceAccountStatus
	CheckedAt     time.Time
	DisplayName   *string
	GrantedScopes *[]string

	// PreserveMCPStatus copies MCPOK, MCPReadOK, and MCPErrorCode from the live
	// locked row inside UpdateJiraServiceAccountStatus instead of overwriting
	// them from Status. Background writers that do not probe MCP keys set this
	// so they cannot revert concurrent MCP key rotations or clears.
	PreserveMCPStatus bool

	// PreserveState copies State from the live locked row inside
	// UpdateJiraServiceAccountStatus instead of overwriting it from Status.State
	// (e.g. when recording invalid_scope without failing the whole ASA).
	PreserveState bool
}

// JiraServiceAccountStore defines persistence operations for the Hub pool of
// Atlassian service accounts (§3.3).
type JiraServiceAccountStore interface {
	// CreateJiraServiceAccount inserts a new pool Atlassian service account.
	// Returns ErrJiraServiceAccountNameConflict or
	// ErrJiraServiceAccountAccountIDConflict on uniqueness violation.
	CreateJiraServiceAccount(ctx context.Context, sa *JiraServiceAccount) error

	// GetJiraServiceAccount retrieves a pool Atlassian service account by UUID.
	// Returns ErrNotFound if absent.
	GetJiraServiceAccount(ctx context.Context, id string) (*JiraServiceAccount, error)

	// GetJiraServiceAccountByName retrieves a pool Atlassian service account by
	// its unique admin label. Returns ErrNotFound if absent.
	GetJiraServiceAccountByName(ctx context.Context, name string) (*JiraServiceAccount, error)

	// GetJiraServiceAccountByAccountID retrieves a pool Atlassian service
	// account by its unique Atlassian accountId. Returns ErrNotFound if absent.
	GetJiraServiceAccountByAccountID(ctx context.Context, accountID string) (*JiraServiceAccount, error)

	// ListJiraServiceAccounts returns all pool Atlassian service accounts
	// ordered by name ascending.
	ListJiraServiceAccounts(ctx context.Context) ([]JiraServiceAccount, error)

	// UpdateJiraServiceAccount updates admin-owned configuration fields
	// (name, client_id, mcp_key_present, mcp_read_key_present, mcp_key_set_at,
	// mcp_read_key_set_at) of an existing pool Atlassian service account using
	// optimistic concurrency on expectedUpdated (must match the stored Updated
	// timestamp). Status, display_name, and granted_scopes are owned by
	// UpdateJiraServiceAccountStatus under its monotonic checked_at guard and
	// are never overwritten here. Returns ErrNotFound if absent,
	// ErrVersionConflict if the row was modified concurrently, or
	// ErrJiraServiceAccountNameConflict on uniqueness violation.
	UpdateJiraServiceAccount(ctx context.Context, sa *JiraServiceAccount, expectedUpdated time.Time) error

	// UpdateJiraServiceAccountStatus applies a status-only update (plus optional
	// DisplayName / GrantedScopes refresh) iff update.CheckedAt is strictly
	// newer than the stored status.checked_at (or stored checked_at is nil).
	// Returns applied=false, err=nil when skipped because stored checked_at is
	// newer or equal. Does not advance the row's Updated timestamp so background
	// status writes do not cause optimistic-concurrency conflicts with admin
	// config updates. Returns ErrNotFound if the ASA does not exist.
	UpdateJiraServiceAccountStatus(ctx context.Context, id string, update JiraServiceAccountStatusUpdate) (applied bool, err error)

	// DeleteJiraServiceAccount deletes a pool Atlassian service account by UUID.
	// Returns ErrNotFound if absent.
	DeleteJiraServiceAccount(ctx context.Context, id string) error
}
