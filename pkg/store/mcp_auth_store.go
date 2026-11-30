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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
)

// MCPAuthAttempt is the persisted, sanitized lifecycle record for a native MCP
// client OAuth login or health-check attempt (ptone/scion#10066).
// No OAuth URL, state, code, PKCE verifier, token, or PTY output is stored.
type MCPAuthAttempt struct {
	ID              string             `json:"id"`
	ProjectID       string             `json:"projectId"`
	AgentID         string             `json:"agentId"`
	OwnerUserID     string             `json:"ownerUserId"`
	ServerName      string             `json:"serverName"`
	Mode            mcpauth.Mode       `json:"mode"`
	BrokerID        string             `json:"brokerId"`
	ContainerID     string             `json:"containerId"`
	AgentGeneration int                `json:"agentGeneration"`
	ConfigSHA256    string             `json:"configSha256"`
	RequestID       string             `json:"requestId"`
	ProcessNonce    string             `json:"processNonce"`
	State           mcpauth.State      `json:"state"`
	Version         int64              `json:"version"`
	BrokerEventSeq  int64              `json:"brokerEventSeq"`
	CallbackPort    int                `json:"callbackPort"`
	CreatedAt       time.Time          `json:"createdAt"`
	UpdatedAt       time.Time          `json:"updatedAt"`
	ExpiresAt       time.Time          `json:"expiresAt"`
	TerminalAt      *time.Time         `json:"terminalAt,omitempty"`
	VerifiedAt      *time.Time         `json:"verifiedAt,omitempty"`
	ErrorCode       *mcpauth.ErrorCode `json:"errorCode,omitempty"`
}

// ToSanitized converts the stored record to the public API view.
func (a *MCPAuthAttempt) ToSanitized() mcpauth.SanitizedAttempt {
	return mcpauth.SanitizedAttempt{
		ID:           a.ID,
		AgentID:      a.AgentID,
		ServerName:   a.ServerName,
		State:        a.State,
		Version:      a.Version,
		ExpiresAt:    a.ExpiresAt,
		CallbackPort: a.CallbackPort,
		ErrorCode:    a.ErrorCode,
		CanCheck:     a.State.CanCheck(),
		VerifiedAt:   a.VerifiedAt,
	}
}

// MCPAuthAttemptTransition describes a compare-and-swap mutation on an
// MCPAuthAttempt row. Every mutation executes:
//
//	UPDATE mcp_auth_attempts SET ..., version = version + 1
//	WHERE id = ? AND version = ? AND state IN (...) [AND preconditions...]
//
// Returning ErrVersionConflict when the predicate matches 0 rows.
type MCPAuthAttemptTransition struct {
	ID              string
	ExpectedVersion int64
	AllowedFrom     []mcpauth.State
	ToState         mcpauth.State

	// Optional preconditions checked atomically in the SQL WHERE clause.
	ExpectedOwnerUserID  string
	ExpectedProcessNonce string
	ExpectedContainerID  string
	ExpectedConfigSHA256 string

	// RequireSeqGreaterThan, when true, requires NewBrokerEventSeq > stored broker_event_seq.
	RequireSeqGreaterThan bool
	NewBrokerEventSeq     *int64

	// Optional fields to update when non-nil / non-zero.
	NewContainerID string
	CallbackPort   *int
	ErrorCode      *mcpauth.ErrorCode
	ClearError     bool
	VerifiedAt     *time.Time
	TerminalAt     *time.Time
	Now            time.Time
}

// MCPAuthAttemptStore provides CAS-enforced persistence for mcp_auth_attempts.
type MCPAuthAttemptStore interface {
	// CreateMCPAuthAttempt inserts a new attempt in state starting (mode=login)
	// or checking (mode=check). On a unique (owner_user_id, request_id)
	// collision it returns (existingRow, false, nil) without error so the
	// caller can enforce idempotency vs parameter-mismatch 409.
	CreateMCPAuthAttempt(ctx context.Context, attempt *MCPAuthAttempt) (row *MCPAuthAttempt, created bool, err error)

	// GetMCPAuthAttempt returns the attempt by ID, or ErrNotFound.
	GetMCPAuthAttempt(ctx context.Context, id string) (*MCPAuthAttempt, error)

	// GetMCPAuthAttemptByRequestID returns the attempt for (ownerUserID, requestID), or ErrNotFound.
	GetMCPAuthAttemptByRequestID(ctx context.Context, ownerUserID, requestID string) (*MCPAuthAttempt, error)

	// ListActiveMCPAuthAttempts returns nonterminal attempts for agentID (and
	// optional serverName when non-empty), newest first. When agentID is empty,
	// returns up to 200 active attempts across all agents for background sweeps.
	ListActiveMCPAuthAttempts(ctx context.Context, agentID, serverName string) ([]*MCPAuthAttempt, error)

	// ListMCPAuthAttemptsForOwner returns up to limit attempts (active and
	// terminal) owned by ownerUserID for agentID (and optional serverName when
	// non-empty), ordered newest first.
	ListMCPAuthAttemptsForOwner(ctx context.Context, agentID, ownerUserID, serverName string, limit int) ([]*MCPAuthAttempt, error)

	// TransitionMCPAuthAttempt applies a strict CAS state transition.
	// Returns ErrVersionConflict if version, allowed states, or preconditions do not match.
	TransitionMCPAuthAttempt(ctx context.Context, in MCPAuthAttemptTransition) (*MCPAuthAttempt, error)

	// ExpireMCPAuthAttempts CASes up to limit nonterminal rows whose
	// expires_at <= now to state=expired, error_code=expired, terminal_at=now,
	// returning the newly expired rows for best-effort broker cancellation.
	ExpireMCPAuthAttempts(ctx context.Context, now time.Time, limit int) ([]*MCPAuthAttempt, error)

	// PurgeTerminalMCPAuthAttempts deletes up to limit terminal rows whose
	// terminal_at <= olderThan. Never deletes nonterminal rows.
	PurgeTerminalMCPAuthAttempts(ctx context.Context, olderThan time.Time, limit int) (int, error)
}
