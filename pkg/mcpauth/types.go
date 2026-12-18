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

// Package mcpauth defines the shared wire contract, state machine, error codes,
// and broker client interface for native MCP client OAuth login and health
// checks (ptone/scion#10066).
//
// Security invariant: no raw OAuth URL, state, code, PKCE verifier, token, or
// raw PTY bytes are ever persisted or included in sanitized attempt status
// responses. Authorization links live only in broker memory and are returned
// solely through the dedicated no-store authorization-link endpoint.
package mcpauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// Capability and timing constants (design.md §1–§4).
const (
	// MinClaudeVersion is the minimum Claude Code version supported by the v1
	// native MCP auth adapter (bounded within major version 2: 2.1.332 <= v < 3.0.0).
	MinClaudeVersion = "2.1.332"

	// AttemptTTL is the hard deadline for an MCP auth attempt (300s).
	AttemptTTL = 300 * time.Second

	// BrokerTerminalReceiptRetention is how long the broker retains sanitized
	// terminal receipts in memory so Hub polls can observe terminal outcomes.
	BrokerTerminalReceiptRetention = 10 * time.Minute

	// DBTerminalRetention is how long terminal attempt rows are retained in
	// the Hub database before the purger deletes them.
	DBTerminalRetention = 24 * time.Hour

	// ExpirySweepInterval is the cadence of the Hub's expiry sweeper.
	ExpirySweepInterval = 5 * time.Second

	// MaxServerNameLen is the maximum allowed server_name length.
	MaxServerNameLen = 128
)

// ValidateServerName reports whether name is a safe, valid MCP server name:
// 1..MaxServerNameLen ASCII characters starting and ending with [A-Za-z0-9]
// and interior characters limited to [A-Za-z0-9_-]. Rejects leading '-'
// (CLI flag injection), whitespace, path separators, NUL, and control chars.
func ValidateServerName(name string) bool {
	if len(name) == 0 || len(name) > MaxServerNameLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case (c == '-' || c == '_') && i > 0 && i < len(name)-1:
		default:
			return false
		}
	}
	return true
}

// Mode selects whether an attempt runs native login or a check-only probe.
type Mode string

const (
	ModeLogin Mode = "login"
	ModeCheck Mode = "check"
)

// ValidMode reports whether m is a recognized attempt mode.
func ValidMode(m Mode) bool {
	return m == ModeLogin || m == ModeCheck
}

// State is the lifecycle state of an MCP auth attempt.
type State string

const (
	StateStarting              State = "starting"
	StateAwaitingAuthorization State = "awaiting_authorization"
	StateAuthorized            State = "authorized"
	StateChecking              State = "checking"
	StateVerificationFailed    State = "verification_failed"
	StateReady                 State = "ready"
	StateCancelled             State = "cancelled"
	StateExpired               State = "expired"
	StateFailed                State = "failed"
)

// IsTerminal reports whether s is a terminal attempt state.
// Note: ready is terminal for the attempt (it records verified_at and cannot
// transition further); rechecking creates a new check-only attempt.
func (s State) IsTerminal() bool {
	switch s {
	case StateReady, StateCancelled, StateExpired, StateFailed:
		return true
	default:
		return false
	}
}

// CanCheck reports whether a health check may be triggered from state s.
func (s State) CanCheck() bool {
	return s == StateAuthorized || s == StateVerificationFailed
}

// AllStates lists every valid State value (for Ent enum and validation).
func AllStates() []string {
	return []string{
		string(StateStarting),
		string(StateAwaitingAuthorization),
		string(StateAuthorized),
		string(StateChecking),
		string(StateVerificationFailed),
		string(StateReady),
		string(StateCancelled),
		string(StateExpired),
		string(StateFailed),
	}
}

// ValidTransition reports whether transitioning from -> to is permitted by the
// state machine in design.md §4.
func ValidTransition(from, to State) bool {
	if from.IsTerminal() {
		return false
	}
	if to == StateCancelled || to == StateExpired || to == StateFailed {
		return true
	}
	switch from {
	case StateStarting:
		return to == StateAwaitingAuthorization || to == StateAuthorized
	case StateAwaitingAuthorization:
		return to == StateAuthorized
	case StateAuthorized:
		return to == StateChecking
	case StateChecking:
		return to == StateReady || to == StateVerificationFailed
	case StateVerificationFailed:
		return to == StateChecking
	default:
		return false
	}
}

// ErrorCode is the bounded, stable error vocabulary (design.md §3).
type ErrorCode string

const (
	ErrUnsupportedClient     ErrorCode = "unsupported_client"
	ErrUnsupportedRuntime    ErrorCode = "unsupported_runtime"
	ErrConfigurationMismatch ErrorCode = "configuration_mismatch"
	ErrLoginRequired         ErrorCode = "login_required"
	ErrBusy                  ErrorCode = "busy"
	ErrURLParseFailed        ErrorCode = "url_parse_failed"
	ErrLoginFailed           ErrorCode = "login_failed"
	ErrExpired               ErrorCode = "expired"
	ErrCancelled             ErrorCode = "cancelled"
	ErrPlacementChanged      ErrorCode = "placement_changed"
	ErrPermissionRevoked     ErrorCode = "permission_revoked"
	ErrSessionLost           ErrorCode = "session_lost"
	ErrVerificationFailed    ErrorCode = "verification_failed"
)

// AllErrorCodes lists every valid ErrorCode value.
func AllErrorCodes() []string {
	return []string{
		string(ErrUnsupportedClient),
		string(ErrUnsupportedRuntime),
		string(ErrConfigurationMismatch),
		string(ErrLoginRequired),
		string(ErrBusy),
		string(ErrURLParseFailed),
		string(ErrLoginFailed),
		string(ErrExpired),
		string(ErrCancelled),
		string(ErrPlacementChanged),
		string(ErrPermissionRevoked),
		string(ErrSessionLost),
		string(ErrVerificationFailed),
	}
}

// ValidErrorCode reports whether c is a recognized bounded error code.
func ValidErrorCode(c ErrorCode) bool {
	switch c {
	case ErrUnsupportedClient,
		ErrUnsupportedRuntime,
		ErrConfigurationMismatch,
		ErrLoginRequired,
		ErrBusy,
		ErrURLParseFailed,
		ErrLoginFailed,
		ErrExpired,
		ErrCancelled,
		ErrPlacementChanged,
		ErrPermissionRevoked,
		ErrSessionLost,
		ErrVerificationFailed:
		return true
	default:
		return false
	}
}

// Hub/native MCP configuration normalization constants (ptone/scion#10067).
const (
	// CanonicalHubTransport is the universal Scion transport name for streamable
	// HTTP MCP servers (matching api.MCPTransportStreamableHTTP).
	CanonicalHubTransport = "streamable-http"

	// NativeClaudeHTTPTransport is Claude Code's native transport value for
	// streamable HTTP MCP servers (`claude mcp add --transport http`, `"type": "http"`).
	NativeClaudeHTTPTransport = "http"

	// CanonicalHubScope is the universal Scion scope name for user-level MCP
	// servers (matching api.MCPScopeGlobal).
	CanonicalHubScope = "global"

	// NativeClaudeUserScope is Claude Code's native CLI scope corresponding to
	// CanonicalHubScope (`claude mcp add --scope user`, top-level .claude.json mcpServers).
	NativeClaudeUserScope = "user"
)

// NormalizeHTTPTransport reconciles Hub universal transport ("streamable-http")
// and native Claude CLI transport ("http") into the canonical Hub transport
// ("streamable-http"). Returns ("", false) for any other transport.
func NormalizeHTTPTransport(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case CanonicalHubTransport, NativeClaudeHTTPTransport:
		return CanonicalHubTransport, true
	default:
		return "", false
	}
}

// NativeClaudeTransport maps a universal Scion transport name to Claude Code's
// native `.claude.json` `type` value.
func NativeClaudeTransport(raw string) string {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == CanonicalHubTransport || norm == NativeClaudeHTTPTransport {
		return NativeClaudeHTTPTransport
	}
	return norm
}

// NormalizeMCPAuthScope reconciles Hub universal scope ("" or "global") with
// Claude Code's native user scope ("user"). Project-scoped or unrecognized
// scopes return ("", "", false) because v1 MCP client auth requires native
// user scope (`--scope user`, top-level .claude.json mcpServers).
func NormalizeMCPAuthScope(raw string) (hubScope, nativeScope string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", CanonicalHubScope:
		return CanonicalHubScope, NativeClaudeUserScope, true
	default:
		return "", "", false
	}
}

// ServerFingerprintInput is the canonical representation of an MCP server
// configuration hashed into config_sha256.
type ServerFingerprintInput struct {
	ServerName   string `json:"server_name"`
	Transport    string `json:"transport"`
	URL          string `json:"url"`
	CallbackPort int    `json:"callback_port,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
}

// ComputeConfigSHA256 computes a deterministic lowercase hex SHA-256 over the
// normalized server configuration fields.
func ComputeConfigSHA256(in ServerFingerprintInput) string {
	transport := strings.ToLower(strings.TrimSpace(in.Transport))
	if canon, ok := NormalizeHTTPTransport(transport); ok {
		transport = canon
	}
	norm := ServerFingerprintInput{
		ServerName:   strings.TrimSpace(in.ServerName),
		Transport:    transport,
		URL:          strings.TrimRight(strings.TrimSpace(in.URL), "/"),
		CallbackPort: in.CallbackPort,
		ClientID:     strings.TrimSpace(in.ClientID),
	}
	b, _ := json.Marshal(norm)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ServerSource indicates where an effective MCP server configuration originated.
type ServerSource string

const (
	ServerSourceInline   ServerSource = "inline"
	ServerSourceTemplate ServerSource = "template"
)

// IneligibleReason explains why a configured MCP server cannot use native OAuth sign-in.
type IneligibleReason string

const (
	IneligibleInvalidName               IneligibleReason = "invalid_name"
	IneligibleUnsupportedTransport      IneligibleReason = "unsupported_transport"
	IneligibleMissingURL                IneligibleReason = "missing_url"
	IneligibleInvalidURL                IneligibleReason = "invalid_url"
	IneligibleStaticAuthorizationHeader IneligibleReason = "static_authorization_header"
	IneligibleUnsupportedScope          IneligibleReason = "unsupported_scope"
)

// SanitizedServer describes one effective MCP server on an agent for the
// GET /api/v1/agents/{id}/mcp-auth/servers discovery endpoint.
// Security invariant: never includes headers, env, command, args, or tokens.
type SanitizedServer struct {
	Name             string            `json:"name"`
	Transport        string            `json:"transport"`
	URL              string            `json:"url,omitempty"`
	Scope            string            `json:"scope"`
	Source           ServerSource      `json:"source"`
	Eligible         bool              `json:"eligible"`
	IneligibleReason *IneligibleReason `json:"ineligible_reason,omitempty"`
	CallbackPort     int               `json:"callback_port"`
	LatestAttempt    *SanitizedAttempt `json:"latest_attempt,omitempty"`
}

// ListServersResponse is the response envelope for GET /api/v1/agents/{id}/mcp-auth/servers.
type ListServersResponse struct {
	Servers []SanitizedServer `json:"servers"`
}

// SanitizedAttempt is the public Hub API representation of an MCP auth attempt.
// It strictly omits any raw URL, native output, tokens, callback/query,
// issuer discovery document, or tool output (design.md §3).
type SanitizedAttempt struct {
	ID           string     `json:"id"`
	AgentID      string     `json:"agent_id"`
	ServerName   string     `json:"server_name"`
	State        State      `json:"state"`
	Version      int64      `json:"version"`
	ExpiresAt    time.Time  `json:"expires_at"`
	CallbackPort int        `json:"callback_port"`
	ErrorCode    *ErrorCode `json:"error_code,omitempty"`
	CanCheck     bool       `json:"can_check"`
	VerifiedAt   *time.Time `json:"verified_at,omitempty"`
}

// AuthorizationLinkResponse is returned by POST .../authorization-link with
// Cache-Control: no-store and Referrer-Policy: no-referrer.
type AuthorizationLinkResponse struct {
	URL            string    `json:"url"`
	ExpiresAt      time.Time `json:"expires_at"`
	RequestedScope string    `json:"requested_scope,omitempty"`
	AuthHost       string    `json:"auth_host,omitempty"`
}

// --- Internal Hub <-> Broker control-channel wire types ---

// BrokerBinding binds every internal broker request to exact hub, project,
// agent, container placement, attempt, nonce, and server configuration.
type BrokerBinding struct {
	HubID                string `json:"hub_id"`
	ProjectID            string `json:"project_id"`
	AgentID              string `json:"agent_id"`
	AgentSlug            string `json:"agent_slug"`
	ContainerID          string `json:"container_id"`
	AgentRunID           string `json:"agent_run_id,omitempty"`
	AgentGeneration      int    `json:"agent_generation"`
	AttemptID            string `json:"attempt_id"`
	ProcessNonce         string `json:"process_nonce"`
	ServerName           string `json:"server_name"`
	ExpectedServerURL    string `json:"expected_server_url"`
	ExpectedCallbackPort int    `json:"expected_callback_port,omitempty"`
	ConfigSHA256         string `json:"config_sha256"`
	InitiatingUserID     string `json:"initiating_user_id"`
}

// BrokerStartRequest is sent to POST /api/v1/agents/{id}/mcp-auth/attempts.
type BrokerStartRequest struct {
	Binding  BrokerBinding `json:"binding"`
	Mode     Mode          `json:"mode"`
	Deadline time.Time     `json:"deadline"`
}

// BrokerAttemptReceipt is the sanitized status returned by the broker for
// start, status poll, check, and cancel operations. Never contains raw PTY
// output, OAuth URLs, codes, verifiers, or tokens.
type BrokerAttemptReceipt struct {
	AttemptID    string     `json:"attempt_id"`
	ProcessNonce string     `json:"process_nonce"`
	ContainerID  string     `json:"container_id"`
	State        State      `json:"state"`
	EventSeq     int64      `json:"event_seq"`
	CallbackPort int        `json:"callback_port,omitempty"`
	URLAvailable bool       `json:"url_available,omitempty"`
	ErrorCode    *ErrorCode `json:"error_code,omitempty"`
	VerifiedAt   *time.Time `json:"verified_at,omitempty"`
	ExpiresAt    time.Time  `json:"expires_at"`
}

// BrokerAuthLinkRequest is sent to POST /api/v1/agents/{id}/mcp-auth/attempts/{attempt}/authorization-link.
type BrokerAuthLinkRequest struct {
	Binding BrokerBinding `json:"binding"`
}

// BrokerCheckRequest is sent to POST /api/v1/agents/{id}/mcp-auth/attempts/{attempt}/check.
type BrokerCheckRequest struct {
	Binding  BrokerBinding `json:"binding"`
	Deadline time.Time     `json:"deadline"`
}

// BrokerCancelRequest is sent to DELETE /api/v1/agents/{id}/mcp-auth/attempts/{attempt}.
type BrokerCancelRequest struct {
	Binding BrokerBinding `json:"binding"`
}

// BrokerError is returned when the broker rejects an MCP auth request with a
// structured HTTP status and bounded error code.
type BrokerError struct {
	StatusCode int       `json:"-"`
	ErrorCode  ErrorCode `json:"error_code"`
	Message    string    `json:"message,omitempty"`
}

func (e *BrokerError) Error() string {
	if e.Message != "" {
		return "mcp-auth broker error (" + string(e.ErrorCode) + "): " + e.Message
	}
	return "mcp-auth broker error: " + string(e.ErrorCode)
}

// BrokerClient is the standalone interface implemented by Hub broker clients
// (HTTP, Authenticated, ControlChannel, Hybrid) for MCP auth operations.
type BrokerClient interface {
	StartMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req BrokerStartRequest) (*BrokerAttemptReceipt, error)
	GetMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, binding BrokerBinding) (*BrokerAttemptReceipt, error)
	GetMCPAuthAuthorizationLink(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req BrokerAuthLinkRequest) (*AuthorizationLinkResponse, error)
	CheckMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req BrokerCheckRequest) (*BrokerAttemptReceipt, error)
	CancelMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req BrokerCancelRequest) (*BrokerAttemptReceipt, error)
}
