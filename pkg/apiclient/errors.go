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

package apiclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// APIError represents a structured error response from the API.
type APIError struct {
	StatusCode int                    // HTTP status code
	Code       string                 // Machine-readable error code
	Message    string                 // Human-readable message
	Details    map[string]interface{} // Additional context
	RequestID  string                 // Request tracking ID
	// RetryAfterSeconds is the response's Retry-After header, in seconds,
	// when present and parseable as a non-negative integer (the only form
	// the Hub's rate-limited/keys-unavailable responses send — see contract
	// C§2.4a). 0 means the header was absent or not a plain integer (e.g.
	// an HTTP-date form, which this field does not parse); callers must not
	// treat 0 as "retry immediately."
	RetryAfterSeconds int
	// NonJSONBody is true when the error response body did not decode as the
	// Hub's structured JSON error envelope (for example an HTML or plain-text
	// 401/403 returned by IAP or Cloud Run invoker IAM before reaching the Hub).
	NonJSONBody bool
}

// Error implements the error interface.
func (e *APIError) Error() string {
	msg := e.Message + e.messageDeniedSuffix() + e.messagePolicyRejectedSuffix()
	if e.RequestID != "" {
		return fmt.Sprintf("%s: %s (status: %d, request: %s)",
			e.Code, msg, e.StatusCode, e.RequestID)
	}
	return fmt.Sprintf("%s: %s (status: %d)", e.Code, msg, e.StatusCode)
}

// messageDeniedSuffix returns the server's denial reason and the two
// message modes for a message_denied error, e.g.
// " [reason: mode_direct_no_edge, sender mode: direct, recipient mode:
// direct]". The reason is the Hub's API-safe denial code. The Hub sends these as details on every message_denied
// response; without them the CLI could only say "Message delivery denied"
// (ptone/scion#4411). It returns "" for any other error, or when the
// details carry none of the fields.
func (e *APIError) messageDeniedSuffix() string {
	if e.Code != ErrCodeMessageDenied || len(e.Details) == 0 {
		return ""
	}
	var parts []string
	for _, f := range []struct{ key, label string }{
		{"reason", "reason"},
		{"senderMode", "sender mode"},
		{"recipientMode", "recipient mode"},
	} {
		if v, ok := e.Details[f.key].(string); ok && v != "" {
			parts = append(parts, f.label+": "+v)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " [" + strings.Join(parts, ", ") + "]"
}

// messagePolicyRejectedSuffix returns the rejecting policy name and advisory
// remediation for a 422 message_policy_rejected response (ptone/scion#8047), so
// an agent or CLI caller reading err.Error() sees which policy rejected the
// outbound message and how to revise it rather than retrying verbatim.
func (e *APIError) messagePolicyRejectedSuffix() string {
	if e.Code != ErrCodeMessagePolicyRejected || len(e.Details) == 0 {
		return ""
	}
	var parts []string
	if v, ok := e.Details["policy"].(string); ok && v != "" {
		parts = append(parts, "policy: "+v)
	}
	if v, ok := e.Details["remediation"].(string); ok && v != "" {
		parts = append(parts, "remediation: "+v)
	}
	if len(parts) == 0 {
		return ""
	}
	return " [" + strings.Join(parts, "; ") + "]"
}

// IsNotFound returns true if the error is a 404 Not Found.
func (e *APIError) IsNotFound() bool {
	return e.StatusCode == http.StatusNotFound
}

// IsConflict returns true if the error is a 409 Conflict.
func (e *APIError) IsConflict() bool {
	return e.StatusCode == http.StatusConflict
}

// IsUnauthorized returns true if the error is a 401 Unauthorized.
func (e *APIError) IsUnauthorized() bool {
	return e.StatusCode == http.StatusUnauthorized
}

// IsForbidden returns true if the error is a 403 Forbidden.
func (e *APIError) IsForbidden() bool {
	return e.StatusCode == http.StatusForbidden
}

// IsRateLimited returns true if the error is a 429 Too Many Requests.
func (e *APIError) IsRateLimited() bool {
	return e.StatusCode == http.StatusTooManyRequests
}

// IsServerError returns true if the error is a 5xx error.
func (e *APIError) IsServerError() bool {
	return e.StatusCode >= 500 && e.StatusCode < 600
}

// IsBadRequest returns true if the error is a 400 Bad Request.
func (e *APIError) IsBadRequest() bool {
	return e.StatusCode == http.StatusBadRequest
}

// Standard error codes (matching API specification)
const (
	ErrCodeInvalidRequest  = "invalid_request"
	ErrCodeValidationError = "validation_error"
	ErrCodeUnauthorized    = "unauthorized"
	ErrCodeForbidden       = "forbidden"
	ErrCodeNotFound        = "not_found"
	ErrCodeConflict        = "conflict"
	ErrCodeVersionConflict = "version_conflict"
	ErrCodeUnprocessable   = "unprocessable"
	ErrCodeRateLimited     = "rate_limited"
	ErrCodeInternalError   = "internal_error"
	ErrCodeRuntimeError    = "runtime_error"
	ErrCodeUnavailable     = "unavailable"

	// ErrCodeAgentNotFound is the hub's code for a 404 caused specifically by
	// an unknown agent (pkg/hub/errors.go ErrCodeAgentNotFound), as opposed
	// to a generic not_found (e.g. "Project not found").
	ErrCodeAgentNotFound = "agent_not_found"

	// ErrCodeDeleteInProgress is the hub's 409 code for a request that lost
	// to a delete of the same agent (pkg/hub/errors.go
	// ErrCodeDeleteInProgress). The answer may carry details.warnings, which
	// reports the outcome of the hub's removal of a container the broker had
	// already started.
	ErrCodeDeleteInProgress = "delete_in_progress"
	// ErrCodeAgentHasLiveDescendants is the hub's 409 code when deleting an
	// agent without force=true would break the authority chain of live
	// descendant agents. Details carry agentId, descendants, descendantCount,
	// and truncated.
	ErrCodeAgentHasLiveDescendants = "agent_has_live_descendants"
	// ErrCodeStartOutcomeUnknown is the hub's 504 code for a create or env
	// submit whose dispatch to the runtime broker ended without an answer.
	// The agent was kept and may still be starting (pkg/hub/apierr).
	ErrCodeStartOutcomeUnknown = "start_outcome_unknown"
	// ErrCodeOutcomeUnknown is the hub's 502 code for an exec whose request
	// reached the runtime broker without a result coming back: it may have
	// executed. The hub does not retry it, and neither should the client.
	ErrCodeOutcomeUnknown = "outcome_unknown"
	// ErrCodeMessageDenied is returned when message-send authorization
	// denies a delivery. Details carry reason, senderMode and recipientMode.
	ErrCodeMessageDenied = "message_denied"
	// ErrCodeMessagePolicyRejected is returned (HTTP 422) when an enforced
	// project message policy rejects an outbound agent send (ptone/scion#8047).
	// Details carry policy, policy_revision, class, and optional remediation.
	ErrCodeMessagePolicyRejected = "message_policy_rejected"
	// ErrCodeBrokerDeregistered is returned (HTTP 401) when a broker presents a
	// broker ID that has no active registration on the Hub (e.g. after the
	// broker was deregistered). Brokers treat this as a terminal response and
	// stop retrying until re-registered.
	ErrCodeBrokerDeregistered = "broker_deregistered"
	// ErrCodeBrokerOnline is returned (HTTP 409) when a broker re-registration
	// matches an existing broker that is currently online and force was not
	// set. Details carry brokerId, brokerName, and status.
	ErrCodeBrokerOnline = "broker_online"
	// ErrCodeMissingScope is the hub's 403 code when an agent credential
	// lacks one or more ceiling-optional scopes required for an operation.
	// Details carry every missing scope under "scopes" (and the first under
	// "scope").
	ErrCodeMissingScope = "missing_scope"
	// ErrCodeAgentNeverSuspend is the hub's 409 code when a manual suspend
	// targets an agent with an active never-suspend policy without force=true.
	ErrCodeAgentNeverSuspend = "agent_never_suspend"
	// ErrCodeForceSuspendForbidden is the hub's 403 code when an agent
	// principal attempts a forced suspend of a never-suspend agent.
	ErrCodeForceSuspendForbidden = "force_suspend_forbidden"
)

// errorResponse matches the API error response format.
type errorResponse struct {
	Error struct {
		Code      string                 `json:"code"`
		Message   string                 `json:"message"`
		Details   map[string]interface{} `json:"details,omitempty"`
		RequestID string                 `json:"requestId,omitempty"`
	} `json:"error"`
}

// maxErrorResponseBodyBytes bounds how much of an error response body
// ParseErrorResponse reads to avoid unbounded memory allocation.
const maxErrorResponseBodyBytes = 64 * 1024

// ParseErrorResponse parses an API error response body.
func ParseErrorResponse(resp *http.Response) *APIError {
	if resp == nil {
		return &APIError{
			Code:    ErrCodeInternalError,
			Message: "nil response",
		}
	}

	apiErr := &APIError{
		StatusCode: resp.StatusCode,
		Code:       statusToCode(resp.StatusCode),
		Message:    http.StatusText(resp.StatusCode),
	}

	// Try to get the request ID from the header
	if resp.Header != nil {
		apiErr.RequestID = resp.Header.Get("X-Request-ID")

		// Retry-After (RFC 7231 §7.1.3): the Hub only ever sends the
		// delta-seconds form on 429/503 keys responses, never the HTTP-date
		// form, so a plain non-negative integer is the only shape parsed here.
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs >= 0 {
				apiErr.RetryAfterSeconds = secs
			}
		}
	}

	if resp.Body == nil {
		apiErr.NonJSONBody = true
		return apiErr
	}

	// Try to parse the response body
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBodyBytes))
	if err != nil {
		apiErr.NonJSONBody = true
		return apiErr
	}

	var errResp errorResponse
	if err := json.Unmarshal(body, &errResp); err != nil {
		apiErr.NonJSONBody = true
		// If we can't parse the error, use the body as the message
		if len(body) > 0 && len(body) < 500 {
			apiErr.Message = string(body)
		}
		return apiErr
	}

	if errResp.Error.Code == "" && errResp.Error.Message == "" {
		apiErr.NonJSONBody = true
	}

	if errResp.Error.Code != "" {
		apiErr.Code = errResp.Error.Code
	}
	if errResp.Error.Message != "" {
		apiErr.Message = errResp.Error.Message
	}
	if errResp.Error.Details != nil {
		apiErr.Details = errResp.Error.Details
	}
	if errResp.Error.RequestID != "" {
		apiErr.RequestID = errResp.Error.RequestID
	}

	return apiErr
}

// statusToCode maps HTTP status codes to error codes.
func statusToCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return ErrCodeInvalidRequest
	case http.StatusUnauthorized:
		return ErrCodeUnauthorized
	case http.StatusForbidden:
		return ErrCodeForbidden
	case http.StatusNotFound:
		return ErrCodeNotFound
	case http.StatusConflict:
		return ErrCodeConflict
	case http.StatusUnprocessableEntity:
		return ErrCodeUnprocessable
	case http.StatusTooManyRequests:
		return ErrCodeRateLimited
	case http.StatusServiceUnavailable:
		return ErrCodeUnavailable
	default:
		if status >= 500 {
			return ErrCodeInternalError
		}
		return ErrCodeInvalidRequest
	}
}

// IsNotFoundError checks if an error is a not found API error.
func IsNotFoundError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsNotFound()
	}
	return false
}

// IsUnauthorizedError checks if an error is an unauthorized API error.
func IsUnauthorizedError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsUnauthorized()
	}
	return false
}

// IsForbiddenError checks if an error is a forbidden (403) API error.
// Note this is distinct from IsUnauthorizedError, which matches 401 only:
// an authenticated caller who lacks the required role gets 403.
func IsForbiddenError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsForbidden()
	}
	return false
}

// IsBrokerDeregisteredError reports whether err is a Hub refusal stating that
// the broker is deregistered and must stop retrying.
func IsBrokerDeregisteredError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code == ErrCodeBrokerDeregistered
	}
	return false
}

// IsConflictError checks if an error is a conflict API error.
func IsConflictError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsConflict()
	}
	return false
}

// IsAgentNeverSuspendError reports whether err is a Hub 409 refusal stating
// that the agent has an active never-suspend policy and requires force=true.
func IsAgentNeverSuspendError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusConflict && apiErr.Code == ErrCodeAgentNeverSuspend
	}
	return false
}

// IsForceSuspendForbiddenError reports whether err is a Hub 403 refusal stating
// that only human principals may force-suspend a never-suspend agent.
func IsForceSuspendForbiddenError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusForbidden && apiErr.Code == ErrCodeForceSuspendForbidden
	}
	return false
}
