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

// Package jiraapp provides the Atlassian Cloud OAuth 2.0 client_credentials
// token minter, Jira REST v3 identity lookup, Rovo MCP initialize probe, and
// debounced auth-failure status recorder for Hub-pool Atlassian service
// accounts (ptone/scion#10054, §3.6.1, §3.10.8).
//
// Entry points for Step 2 (API routes + CLI) and later phases:
//   - Client.MintToken(ctx, clientID, clientSecret, accessLevel)
//   - Client.GetMyself(ctx, cloudID, accessToken)
//   - Client.ProbeMCP(ctx, apiKey)
//   - Minter.MintForASA(ctx, asaID, accessLevel)
//   - Minter.RecordAuthFailure(ctx, asaID, errorCode)
//   - Minter.Invalidate(asaID)
//   - ErrorCodeOf(err) / IsAuthFailure(err) / IsInvalidScope(err)
package jiraapp

import (
	"errors"
	"fmt"
)

// Stable machine-readable error codes returned in *Error.Code and stored in
// JiraServiceAccountStatus.LastErrorCode / MCPErrorCode. Error messages never
// include secrets, tokens, or raw API keys.
const (
	// ErrCodeASAAuthFailed indicates Atlassian rejected the ASA's OAuth
	// credentials (e.g. 401/400 invalid_client, unauthorized_client, 403).
	ErrCodeASAAuthFailed = "asa_auth_failed"

	// ErrCodeInvalidScope indicates Atlassian rejected the requested OAuth
	// scope (e.g. "invalid_scope" on narrowed read mint).
	ErrCodeInvalidScope = "invalid_scope"

	// ErrCodeTimeout indicates the Atlassian request timed out or was canceled.
	ErrCodeTimeout = "atlassian_timeout"

	// ErrCodeNetwork indicates a transport, DNS, TLS, SSRF, or redirect error.
	ErrCodeNetwork = "atlassian_network_error"

	// ErrCodeUpstreamError indicates an unexpected 5xx or malformed response
	// from Atlassian.
	ErrCodeUpstreamError = "atlassian_upstream_error"

	// ErrCodeInvalidConfig indicates missing or invalid caller/site settings
	// (e.g. missing cloud_id or credentials).
	ErrCodeInvalidConfig = "jira_invalid_config"

	// ErrCodeMCPAuthFailed indicates Rovo MCP answered 401 to initialize,
	// typically because "Authentication via API token" is not enabled in
	// Atlassian Administration -> Rovo -> Rovo MCP server (§3.10.7).
	ErrCodeMCPAuthFailed = "mcp_api_token_auth_disabled"

	// ErrCodeMCPForbidden indicates Rovo MCP answered 403 (insufficient scopes
	// or org policy refusal).
	ErrCodeMCPForbidden = "mcp_forbidden"

	// ErrCodeProjectNotVisible indicates the assigned ASA cannot see the
	// requested Jira project (HTTP 403 or 404 from /rest/api/3/project/{keyOrId}).
	ErrCodeProjectNotVisible = "jira_project_not_visible"

	// ErrCodeSiteNotConfigured indicates the Hub Jira site has no resolved
	// cloud_id yet.
	ErrCodeSiteNotConfigured = "jira_site_not_configured"

	// ErrCodeInvalidProjectKey indicates a malformed Jira project key or ID.
	ErrCodeInvalidProjectKey = "invalid_jira_project_key"

	// ErrCodeAccessLevelNotAllowed indicates access_level=read_write was
	// requested for an ASA whose granted_scopes do not include write:jira-work.
	ErrCodeAccessLevelNotAllowed = "access_level_not_allowed"

	// ErrCodeLinkNotAssigned indicates an operation (such as binding) requires
	// a Scion project to have an assigned Atlassian service account first.
	ErrCodeLinkNotAssigned = "jira_link_not_assigned"

	// ErrCodeASANotFound indicates the body-supplied Atlassian service account ID
	// does not exist in the Hub pool (HTTP 422, distinct from a missing path project's 404).
	ErrCodeASANotFound = "asa_not_found"
)

// Error is a structured, secret-free error returned by Client and Minter.
type Error struct {
	Code       string
	StatusCode int
	Message    string
	Err        error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("jiraapp: %s (HTTP %d): %s", e.Code, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("jiraapp: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ErrorCodeOf extracts the stable jiraapp error code from err, or "" if err is
// not a *jiraapp.Error.
func ErrorCodeOf(err error) string {
	var je *Error
	if errors.As(err, &je) {
		return je.Code
	}
	return ""
}

// IsAuthFailure reports whether err represents an ASA credential failure
// (ErrCodeASAAuthFailed) that should mark the ASA auth_failed.
func IsAuthFailure(err error) bool {
	return ErrorCodeOf(err) == ErrCodeASAAuthFailed
}

// IsInvalidScope reports whether err represents an OAuth invalid_scope error
// (which should be recorded without failing the whole ASA, §3.6.2).
func IsInvalidScope(err error) bool {
	return ErrorCodeOf(err) == ErrCodeInvalidScope
}
