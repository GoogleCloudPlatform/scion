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

// Package hub provides a client for sciontool to communicate with the Scion Hub.
// It uses the SCION_AUTH_TOKEN environment variable for authentication.
package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/backoff"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/liveness"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// ErrTokenRefreshUnauthorized indicates the hub rejected the token refresh
// request because the presented token is no longer accepted (HTTP 401/403).
// This typically happens after a hub signing-key rotation invalidates all
// previously-issued agent JWTs. It is terminal for the current token: retrying
// with the same token can never succeed, so recovery requires a fresh token
// injected out-of-band (e.g. via the broker reset-auth path / SIGUSR2).
var ErrTokenRefreshUnauthorized = errors.New("token refresh unauthorized")

const (
	// TokenFile is the canonical token file name. The SCION_AUTH_TOKEN env var
	// bootstraps the initial value into the container; sciontool init writes it
	// here immediately and all consumers read from this file. Token refreshes
	// update the same file.
	TokenFile = "scion-token"
)

const (
	// EnvHubEndpoint is the preferred environment variable for the Hub endpoint.
	EnvHubEndpoint = "SCION_HUB_ENDPOINT"
	// EnvHubURL is the legacy environment variable for the Hub URL.
	EnvHubURL = "SCION_HUB_URL"
	// EnvHubToken is the environment variable for Hub authentication.
	// Generic agent-to-hub auth token (JWT or dev token).
	EnvHubToken = "SCION_AUTH_TOKEN"
	// EnvAgentID is the environment variable for the agent ID.
	EnvAgentID = "SCION_AGENT_ID"
	// EnvLaunchID is the environment variable for the agent's run (launch)
	// id, set by the broker.
	EnvLaunchID = "SCION_LAUNCH_ID"
	// EnvAgentMode is the environment variable for the agent mode.
	EnvAgentMode = "SCION_AGENT_MODE"
	// EnvTokenHome overrides the home directory used to locate the token file
	// (<dir>/.scion/scion-token) and sibling credential files. When unset,
	// sciontool resolves the scion user's home directory (falling back to HOME,
	// then /home/scion). Intended for sandboxing local tests so they do not
	// read or overwrite a live agent's credentials.
	EnvTokenHome = "SCION_TOKEN_HOME"
	// EnvTokenPrecedence overrides token resolution order in NewClient.
	// By default (unset, empty, "file", or any unrecognized value), the
	// canonical token file takes precedence over SCION_AUTH_TOKEN. Set to
	// "env" to prefer SCION_AUTH_TOKEN (falling back to the token file when
	// SCION_AUTH_TOKEN is empty), or "env-only" to read only SCION_AUTH_TOKEN
	// and never consult the token file.
	EnvTokenPrecedence = "SCION_AUTH_TOKEN_PRECEDENCE"

	// TokenPrecedenceFile is the default precedence: token file, then SCION_AUTH_TOKEN.
	TokenPrecedenceFile = "file"
	// TokenPrecedenceEnv prefers SCION_AUTH_TOKEN, falling back to the token file.
	TokenPrecedenceEnv = "env"
	// TokenPrecedenceEnvOnly reads only SCION_AUTH_TOKEN and ignores the token file.
	TokenPrecedenceEnvOnly = "env-only"

	// AgentModeHosted indicates the agent is running in hosted mode.
	AgentModeHosted = "hosted"
)

// Mode represents the operating mode of the sciontool within a container.
type Mode int

const (
	// ModeLocal indicates no hub is configured (SCION_HUB_ENDPOINT not set).
	ModeLocal Mode = iota
	// ModeHubConnected indicates a hub is configured but the agent is not in hosted mode.
	ModeHubConnected
	// ModeHosted indicates a hub is configured and SCION_AGENT_MODE=hosted.
	ModeHosted
)

// String returns a human-readable label for the mode.
func (m Mode) String() string {
	switch m {
	case ModeHubConnected:
		return "hub-connected"
	case ModeHosted:
		return "hosted"
	default:
		return "local"
	}
}

// OperatingMode returns the current operating mode based on environment variables.
// It consolidates the mode detection logic from IsConfigured() and IsHostedMode().
func OperatingMode() Mode {
	hubURL := os.Getenv(EnvHubEndpoint)
	if hubURL == "" {
		hubURL = os.Getenv(EnvHubURL)
	}
	if hubURL == "" {
		return ModeLocal
	}
	if os.Getenv(EnvAgentMode) == AgentModeHosted {
		return ModeHosted
	}
	return ModeHubConnected
}

const (

	// DefaultTimeout is the default HTTP request timeout.
	DefaultTimeout = 30 * time.Second

	// DefaultMaxRetries is the default number of retry attempts for transient failures.
	DefaultMaxRetries = 3
	// DefaultRetryBaseDelay is the base delay for exponential backoff.
	DefaultRetryBaseDelay = 500 * time.Millisecond
	// DefaultRetryMaxDelay is the maximum delay between retries.
	DefaultRetryMaxDelay = 5 * time.Second
)

// StatusUpdate represents a status update request.
// Fields:
// - Phase: Infrastructure lifecycle phase (canonical).
// - Activity: What the agent is doing (canonical).
// - ToolName: Tool name when activity is executing.
// - Status: Backward-compatible flat status string (computed via DisplayStatus).
// - Message: Optional message associated with the status.
// - TaskSummary: Current task description.
// - Heartbeat: If true, only updates last_seen without changing status.
// AgentReportedRuntime aliases api.AgentReportedRuntime for sciontool startup
// status reports.
type AgentReportedRuntime = api.AgentReportedRuntime

type StatusUpdate struct {
	Phase       state.Phase       `json:"phase,omitempty"`
	Activity    state.Activity    `json:"activity,omitempty"`
	ToolName    string            `json:"toolName,omitempty"`
	Status      string            `json:"status,omitempty"`
	Message     string            `json:"message,omitempty"`
	TaskSummary string            `json:"taskSummary,omitempty"`
	Heartbeat   bool              `json:"heartbeat,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	// LiveWork is the live work the heartbeat reports (ptone/scion#7855);
	// nil when there is none, and the field is then omitted.
	LiveWork *liveness.LiveWork `json:"liveWork,omitempty"`
	// BackgroundWork is Tier 3 low-CPU background work (ptone/scion#9751).
	// Carried in its own field (with LiveWork omitted) so older Hubs that do
	// not enforce runtime-tiered caps ignore it as an unknown JSON field.
	BackgroundWork *liveness.LiveWork `json:"backgroundWork,omitempty"`

	// Limits tracking
	CurrentTurns      *int   `json:"currentTurns,omitempty"`
	CurrentModelCalls *int   `json:"currentModelCalls,omitempty"`
	StartedAt         string `json:"startedAt,omitempty"`

	// Exit tracking
	ExitCode *int `json:"exitCode,omitempty"`
	// ExitReason is set to "signaled" on the final stop report when the
	// agent stopped after a termination signal (see state.ExitReason).
	ExitReason string `json:"exitReason,omitempty"`

	// ReadinessFailed / ReadinessReason are sent by watchHarnessReady when a
	// hook-mode harness does not reach SessionStart by ReadyDeadline while the
	// lifecycle.session_start_stall_detection experiment is enabled.
	ReadinessFailed bool   `json:"readinessFailed,omitempty"`
	ReadinessReason string `json:"readinessReason,omitempty"`

	// SSHHostKey is the public key (authorized_keys line) of the agent's
	// conduit SSH server host key. The hub records it with the conduit
	// experiment on; the reported host key is bound to the reporting
	// agent's current run.
	SSHHostKey string `json:"sshHostKey,omitempty"`

	// ReportedRuntime and StartupWarnings are sent only on sciontool init's
	// initial running status report, never on periodic heartbeats.
	ReportedRuntime *AgentReportedRuntime `json:"reportedRuntime,omitempty"`
	StartupWarnings []string              `json:"startupWarnings,omitempty"`
}

// Client is a Hub API client for sciontool.
type Client struct {
	hubURL         string
	token          string
	tokenMu        sync.RWMutex
	agentID        string
	client         *http.Client
	maxRetries     int
	retryBaseDelay time.Duration
	retryMaxDelay  time.Duration
	oidcSource     transportauth.TokenSource // transport-layer OIDC token source (nil = disabled)
	oidcMode       transportauth.HeaderMode  // header carrying the transport token
	// oidcLate is true when oidcSource is the file-backed source installed
	// in proxy mode for an agent that started without a transport token.
	oidcLate bool
	// tokenChownUID and tokenChownGID are the ownership StartTokenRefresh
	// applies (via WriteTokenFile) to the token file after every refresh.
	// Guarded by tokenMu alongside token itself. Set once, before the
	// refresh loop's first iteration; RefreshToken reads them under the
	// same lock it already takes to update token, so a direct RefreshToken
	// call outside StartTokenRefresh (as tests do) sees the zero value and
	// skips the chown, matching WriteTokenFile's own "uid<=0 skips chown"
	// contract.
	tokenChownUID int
	tokenChownGID int
	// runID is the agent's run id (EnvLaunchID), sent as RunIDHeader.
	runID string
	// writes paces status writes after the hub refuses the agent's token.
	writes writeGate
	// refreshKick holds at most one pending KickTokenRefresh for the
	// refresh loop, so kicks coalesce. Created on first use.
	refreshKickOnce sync.Once
	refreshKick     chan struct{}
	// refreshSubs are notified of each refresh attempt the loop makes
	// (SubscribeTokenRefresh), keyed by registration.
	refreshSubsMu sync.Mutex
	refreshSubs   map[uint64]func(TokenRefreshResult)
	refreshSubSeq uint64
	// refreshSeq is the Seq of the last refresh attempt's result.
	refreshSeq atomic.Uint64
	// onKickWait, when set, is called by KickTokenRefreshWait once it has
	// subscribed and kicked (test hook).
	onKickWait func()
	// credChanged is closed, and replaced by a fresh channel, each time the
	// in-memory agent credential changes (see CredentialChanged). Guarded
	// by tokenMu; created on first use.
	credChanged chan struct{}
	// transportFP is the fingerprint of the last transport token value this
	// client wrote to, or adopted from, the transport token file, so a
	// value written there by another process can be told apart from one
	// written here. transportFPSet reports whether it has been recorded.
	// Guarded by tokenMu.
	transportFP    [32]byte
	transportFPSet bool
	// verifiedIAT is the newest issue time among agent credentials the hub
	// has accepted from this client (see VerifiedIssuedAt). It only ever
	// increases. Guarded by tokenMu.
	verifiedIAT time.Time
	// cstate is what this client knows about its own credential, for
	// sciontool doctor (see credential_state.go).
	cstate credState
}

// NewClient creates a new Hub client from environment variables.
// Reads SCION_HUB_ENDPOINT first, falling back to SCION_HUB_URL for legacy compat.
// The token is read from the canonical token file (~/.scion/scion-token), falling
// back to the SCION_AUTH_TOKEN env var for bootstrap (before init has run).
// Returns nil if the required environment variables are not set.
//
// Defense-in-depth: when running under `go test`, refuses to create a client
// that would talk to a non-localhost hub. Tests that need a hub client must
// scrub SCION_* env vars and point at an httptest server (see scrubHubEnv
// in hub_test.go). Without this guard, a test that forgets env sandboxing
// leaks real status updates to the hub under the container's agent identity.
func NewClient() *Client {
	hubURL := os.Getenv(EnvHubEndpoint)
	if hubURL == "" {
		hubURL = os.Getenv(EnvHubURL)
	}
	agentID := os.Getenv(EnvAgentID)

	if testing.Testing() && !hubTestSandboxed && hubURL != "" && !isLocalhostURL(hubURL) {
		return nil
	}

	token := resolveAuthToken()

	if hubURL == "" || token == "" || agentID == "" {
		return nil
	}

	c := &Client{
		hubURL:         hubURL,
		token:          token,
		agentID:        agentID,
		runID:          os.Getenv(EnvLaunchID),
		maxRetries:     DefaultMaxRetries,
		retryBaseDelay: DefaultRetryBaseDelay,
		retryMaxDelay:  DefaultRetryMaxDelay,
		client: apiclient.HubScopedHTTPClient(&http.Client{
			Timeout: DefaultTimeout,
		}, hubURL),
	}
	c.recordCredential(token)
	c.configureOIDCTransport()
	return c
}

// resolveAuthToken resolves the agent Hub auth token according to
// EnvTokenPrecedence. Default (unset, empty, "file", or any unrecognized
// value) preserves production precedence: canonical token file first, falling
// back to SCION_AUTH_TOKEN for bootstrap.
func resolveAuthToken() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvTokenPrecedence))) {
	case TokenPrecedenceEnv:
		if token := os.Getenv(EnvHubToken); token != "" {
			return token
		}
		return ReadTokenFile()
	case TokenPrecedenceEnvOnly:
		return os.Getenv(EnvHubToken)
	default:
		// Prefer the canonical token file; fall back to env var for bootstrap.
		if token := ReadTokenFile(); token != "" {
			return token
		}
		return os.Getenv(EnvHubToken)
	}
}

// NewClientWithConfig creates a new Hub client with explicit configuration.
func NewClientWithConfig(hubURL, token, agentID string) *Client {
	c := &Client{
		hubURL:         hubURL,
		token:          token,
		agentID:        agentID,
		maxRetries:     DefaultMaxRetries,
		retryBaseDelay: DefaultRetryBaseDelay,
		retryMaxDelay:  DefaultRetryMaxDelay,
		client: apiclient.HubScopedHTTPClient(&http.Client{
			Timeout: DefaultTimeout,
		}, hubURL),
	}
	c.recordCredential(c.token)
	return c
}

// do sends req with c.client scoped to c.hubURL so cross-origin redirect hops
// never carry agent or transport credentials, even when a test or internal
// caller constructs Client directly without NewClient.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	return apiclient.HubScopedHTTPClient(c.client, c.hubURL).Do(req)
}

// IsConfigured returns true if the client is properly configured.
// Requires hubURL, token, and agentID to all be set.
func (c *Client) IsConfigured() bool {
	if c == nil {
		return false
	}
	c.tokenMu.RLock()
	token := c.token
	c.tokenMu.RUnlock()
	return c.hubURL != "" && token != "" && c.agentID != ""
}

func (c *Client) HubURL() string {
	if c == nil {
		return ""
	}
	return c.hubURL
}

// HTTPClient returns the client's HTTP client, which carries the hub
// transport settings (timeout and transport credential), so other hub
// callers share them.
func (c *Client) HTTPClient() *http.Client {
	if c == nil {
		return nil
	}
	return c.client
}

func (c *Client) AgentID() string {
	if c == nil {
		return ""
	}
	return c.agentID
}

func (c *Client) AuthToken() string {
	if c == nil {
		return ""
	}
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	return c.token
}

// IsHostedMode returns true if the agent is running in hosted mode.
func IsHostedMode() bool {
	return os.Getenv(EnvAgentMode) == AgentModeHosted
}

// GetAgentID returns the agent ID from environment.
func GetAgentID() string {
	return os.Getenv(EnvAgentID)
}

// UpdateStatus sends a status update to the Hub with automatic retry on transient failures.
func (c *Client) UpdateStatus(ctx context.Context, status StatusUpdate) error {
	_, err := c.updateStatus(ctx, status)
	return err
}

// updateStatus is UpdateStatus that also returns how the final attempt
// went.
func (c *Client) updateStatus(ctx context.Context, status StatusUpdate) (writeResult, error) {
	if !c.IsConfigured() {
		return writeResult{}, fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/status", strings.TrimSuffix(c.hubURL, "/"), c.agentID)

	body, err := json.Marshal(status)
	if err != nil {
		return writeResult{}, fmt.Errorf("failed to marshal status: %w", err)
	}
	return c.postJSONWithRetryResult(ctx, endpoint, body)
}

// ReportSSHHostKey sends the conduit SSH server's public host key
// (authorized_keys line) in a status update carrying nothing else.
func (c *Client) ReportSSHHostKey(ctx context.Context, publicKey string) error {
	return c.UpdateStatus(ctx, StatusUpdate{SSHHostKey: publicKey})
}

func (c *Client) postJSONWithRetry(ctx context.Context, endpoint string, body []byte) error {
	_, err := c.postJSONWithRetryResult(ctx, endpoint, body)
	return err
}

// writeResult describes the final attempt of a status write: its HTTP
// status (0 when none), the short fingerprint of the credential it
// presented and, for a 401 or 403, who refused it.
type writeResult struct {
	status    int
	fp        string
	refusedBy string
}

// postJSONWithRetryResult is postJSONWithRetry that also returns how the
// final attempt went.
func (c *Client) postJSONWithRetryResult(ctx context.Context, endpoint string, body []byte) (res writeResult, err error) {
	if err := c.writes.allow(); err != nil {
		return res, err
	}
	// Read token under lock to avoid data race with concurrent RefreshToken calls.
	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()
	res.fp = shortFP(currentToken)

	var lastErr error
	attempts := c.maxRetries + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			// Calculate exponential backoff delay
			delay := c.calculateBackoff(attempt)
			select {
			case <-ctx.Done():
				return res, fmt.Errorf("context cancelled during retry: %w", ctx.Err())
			case <-time.After(delay):
				// Continue with retry
			}
		}

		// Create a fresh request for each attempt (body reader needs to be recreated)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return res, fmt.Errorf("failed to create request: %w", err)
		}

		req.Header.Set("Content-Type", "application/json")
		c.setAgentAuth(req.Header, currentToken)

		resp, err := c.do(req)
		if err != nil {
			res.status, res.refusedBy = 0, RefusedByNone
			// Check if context was cancelled - don't retry
			if ctx.Err() != nil {
				return res, fmt.Errorf("request failed (context cancelled): %w", ctx.Err())
			}
			// Network error - retry
			lastErr = fmt.Errorf("failed to send request: %w", err)
			continue
		}

		// Read response body
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		res.status = resp.StatusCode
		res.refusedBy = ClassifyRejection(resp, respBody)
		c.writes.observeFrom(resp.StatusCode, res.fp, res.refusedBy)

		// Success
		if resp.StatusCode < 400 {
			return res, nil
		}

		// 4xx errors are client errors - don't retry
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return res, fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
		}

		// 5xx errors are server errors - retry
		lastErr = fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	}

	return res, fmt.Errorf("request failed after %d attempts: %w", attempts, lastErr)
}

// calculateBackoff returns the delay for a retry attempt using exponential backoff.
func (c *Client) calculateBackoff(attempt int) time.Duration {
	// Exponential backoff: baseDelay * 2^(attempt-1)
	delay := c.retryBaseDelay
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay > c.retryMaxDelay {
			delay = c.retryMaxDelay
			break
		}
	}
	return delay
}

// Heartbeat sends a heartbeat to the Hub.
// Note: Heartbeat only updates last_seen timestamp, it does not change the agent's status.
// This allows the actual status (working, busy, etc.) to be preserved between heartbeats.
//
// Its outcome is recorded in the client's credential state, including a
// heartbeat that was not sent because status writes are paused.
func (c *Client) Heartbeat(ctx context.Context) error {
	return c.heartbeat(ctx, nil)
}

// heartbeat sends a heartbeat carrying liveWork (nil for none). Tier 3
// KindBackground is placed in BackgroundWork with LiveWork left nil so older
// Hubs that cannot enforce runtime-tiered caps drop it (ptone/scion#9751).
func (c *Client) heartbeat(ctx context.Context, liveWork *liveness.LiveWork) error {
	su := StatusUpdate{Heartbeat: true}
	if liveWork != nil && liveWork.Kind == liveness.KindBackground {
		su.BackgroundWork = liveWork
	} else {
		su.LiveWork = liveWork
	}
	res, err := c.updateStatus(ctx, su)
	if c != nil && c.IsConfigured() {
		c.recordHeartbeat(res, err)
	}
	return err
}

// ReportState sends a structured phase/activity update to the Hub.
// The backward-compatible Status field is computed automatically via DisplayStatus().
func (c *Client) ReportState(ctx context.Context, phase state.Phase, activity state.Activity, message string) error {
	s := state.AgentState{Phase: phase, Activity: activity}
	return c.UpdateStatus(ctx, StatusUpdate{
		Phase:    phase,
		Activity: activity,
		Status:   s.DisplayStatus(),
		Message:  message,
	})
}

// SetSecretRequest is the request body for agent-initiated secret creation.
type SetSecretRequest struct {
	Value        string `json:"value"`
	Type         string `json:"type,omitempty"`
	Target       string `json:"target,omitempty"`
	Force        bool   `json:"force,omitempty"`
	Scope        string `json:"scope,omitempty"`
	AllowProgeny *bool  `json:"allowProgeny,omitempty"`
}

// SetSecretResponse is the response from the agent secret creation endpoint.
type SetSecretResponse struct {
	Key     string `json:"key"`
	Scope   string `json:"scope"`
	ScopeID string `json:"scopeId"`

	// State is "pending" when the Hub accepted a user-scope write for the
	// owner's approval (202); it is empty for a project-scope write, which
	// is stored directly.
	State            string    `json:"state,omitempty"`
	PendingID        string    `json:"pendingId,omitempty"`
	ExpiresAt        time.Time `json:"expiresAt,omitempty"`
	ReplacesExisting bool      `json:"replacesExisting,omitempty"`
	Message          string    `json:"message,omitempty"`
}

// Pending reports whether the write waits for the owner's approval.
func (r *SetSecretResponse) Pending() bool { return r != nil && r.State == "pending" }

// ErrCodeSecretPendingHeldByOtherAgent is the Hub error code for a write to a
// user secret name that another agent's pending secret holds.
const ErrCodeSecretPendingHeldByOtherAgent = "secret_pending_held_by_other_agent"

// ErrCodeSecretPendingCap is the Hub error code (429) for a user secret
// write over the pending secret caps: too many secrets from this agent, or
// for its owner, await approval.
const ErrCodeSecretPendingCap = "secret_pending_cap"

// secretErrorCode returns the error code of a Hub error response body.
func secretErrorCode(body []byte) string {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return ""
	}
	return env.Error.Code
}

type ExposedPort struct {
	Port      int       `json:"port"`
	Label     string    `json:"label,omitempty"`
	Host      string    `json:"host,omitempty"`
	Mode      string    `json:"mode,omitempty"`
	ExposedAt time.Time `json:"exposedAt"`
	ExposedBy string    `json:"exposedBy"`
	URL       string    `json:"url"`
	BasePath  string    `json:"basePath"`
}

type RegisterPortRequest struct {
	Port  int    `json:"port"`
	Label string `json:"label,omitempty"`
	Host  string `json:"host,omitempty"`
}

type ListPortsResponse struct {
	Ports []ExposedPort `json:"ports"`
}

func (c *Client) RegisterPort(ctx context.Context, req RegisterPortRequest) (*ExposedPort, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured")
	}
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/ports", strings.TrimSuffix(c.hubURL, "/"), c.agentID)
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	c.setAgentAuth(httpReq.Header, c.AuthToken())
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		return nil, &StatusError{StatusCode: resp.StatusCode, Body: string(respBody)}
	}
	var out ExposedPort
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, err
	}
	out.URL = c.absoluteURL(out.URL)
	return &out, nil
}

func (c *Client) ListPorts(ctx context.Context) ([]ExposedPort, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured")
	}
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/ports", strings.TrimSuffix(c.hubURL, "/"), c.agentID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	c.setAgentAuth(httpReq.Header, c.AuthToken())
	resp, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(respBody),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}
	var out ListPortsResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, err
	}
	for i := range out.Ports {
		out.Ports[i].URL = c.absoluteURL(out.Ports[i].URL)
	}
	return out.Ports, nil
}

func (c *Client) DeletePort(ctx context.Context, port int) error {
	if !c.IsConfigured() {
		return fmt.Errorf("hub client not configured")
	}
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/ports/%d", strings.TrimSuffix(c.hubURL, "/"), c.agentID, port)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	c.setAgentAuth(httpReq.Header, c.AuthToken())
	resp, err := c.do(httpReq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		respBody, _ := io.ReadAll(resp.Body)
		return &StatusError{StatusCode: resp.StatusCode, Body: string(respBody)}
	}
	return nil
}

// StatusError is returned by the port API methods and the GCP credential
// fetches when the hub answers with an unexpected HTTP status. Its message
// keeps the "hub returned error <code>: <body>" form used by the other
// methods.
type StatusError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("hub returned error %d: %s", e.StatusCode, e.Body)
}

// HTTPStatusCode returns the hub's HTTP status. Packages that cannot import
// this one (the metadata server) classify hub errors through it.
func (e *StatusError) HTTPStatusCode() int { return e.StatusCode }

// RetryAfterDuration returns the parsed Retry-After duration from the hub's
// response header, or 0 if absent or unparseable.
func (e *StatusError) RetryAfterDuration() time.Duration { return e.RetryAfter }

// IsForbidden reports whether err carries an HTTP 403 from the hub, meaning
// the hub refused the request for this agent.
func IsForbidden(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusForbidden
}

// IsUnauthorized reports whether err carries an HTTP 401 from the hub,
// meaning the hub did not accept the agent's current credential.
func IsUnauthorized(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusUnauthorized
}

// IsTooManyRequests reports whether err carries an HTTP 429 from the hub,
// meaning the agent exceeded the hub's rate limit.
func IsTooManyRequests(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusTooManyRequests
}

// parseRetryAfter parses an HTTP Retry-After header (delta-seconds or
// HTTP-date) into a positive duration, returning 0 if absent, invalid, or
// non-positive.
func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return 0
}

func (c *Client) absoluteURL(path string) string {
	if path == "" || strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	return strings.TrimSuffix(c.hubURL, "/") + path
}

// SetSecret stores a secret via the Hub API.
// The value should already be base64-encoded. Scope selects project (default),
// user, or agent; an empty scope is treated as "project".
func (c *Client) SetSecret(ctx context.Context, key, value, secretType, target, scope string, force bool, allowProgeny *bool) (*SetSecretResponse, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured (is SCION_HUB_ENDPOINT set?)")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/secrets/%s",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID, url.PathEscape(key))

	reqBody := SetSecretRequest{
		Value:        value,
		Type:         secretType,
		Target:       target,
		Force:        force,
		Scope:        scope,
		AllowProgeny: allowProgeny,
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)

	switch resp.StatusCode {
	case http.StatusCreated, http.StatusAccepted:
		var result SetSecretResponse
		if err := json.Unmarshal(respBody, &result); err != nil {
			return nil, fmt.Errorf("failed to parse response: %w", err)
		}
		return &result, nil
	case http.StatusNoContent:
		if scope == "" {
			scope = "project"
		}
		return &SetSecretResponse{Key: key, Scope: scope}, nil
	case http.StatusConflict:
		if secretErrorCode(respBody) == ErrCodeSecretPendingHeldByOtherAgent {
			return nil, fmt.Errorf("secret %q: a pending secret with this name, saved by another agent, is awaiting your approval in Scion; "+
				"approve or reject it before saving this one (%s)", key, ErrCodeSecretPendingHeldByOtherAgent)
		}
		return nil, fmt.Errorf("secret %q already exists (use --force to overwrite)", key)
	case http.StatusTooManyRequests:
		if secretErrorCode(respBody) == ErrCodeSecretPendingCap {
			return nil, fmt.Errorf("secret %q not saved: too many secrets already await your approval in Scion; "+
				"approve or reject them before saving more (%s)", key, ErrCodeSecretPendingCap)
		}
		return nil, fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	case http.StatusBadRequest:
		if scope == "agent" && isAgentScopeUnavailableResponse(scope, respBody) {
			return nil, fmt.Errorf("%w: %s", ErrAgentScopeUnavailable, string(respBody))
		}
		return nil, fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	default:
		return nil, fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	}
}

// AuthRefreshResult holds the response from POST /api/v1/agents/{id}/auth-refresh/{key}.
type AuthRefreshResult struct {
	Key            string    `json:"key"`
	Scope          string    `json:"scope"`
	Version        int       `json:"version"`
	UpdatedAt      time.Time `json:"updated_at"`
	Conflict       bool      `json:"-"`
	CurrentVersion int       `json:"-"`
	StatusCode     int       `json:"-"`
}

// RefreshAuthSecret sends a Layer 2 key-scoped CAS auth-refresh write-back to
// POST /api/v1/agents/{id}/auth-refresh/{key}. Never logs or returns secret values.
func (c *Client) RefreshAuthSecret(ctx context.Context, key, scope string, baseVersion int, rawPayload []byte) (*AuthRefreshResult, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/auth-refresh/%s",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID, url.PathEscape(key))

	reqBody := struct {
		Scope       string `json:"scope"`
		BaseVersion int    `json:"base_version"`
		Value       string `json:"value"`
	}{
		Scope:       scope,
		BaseVersion: baseVersion,
		Value:       base64.StdEncoding.EncodeToString(rawPayload),
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal auth-refresh request: %w", err)
	}

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create auth-refresh request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("auth-refresh request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))

	switch resp.StatusCode {
	case http.StatusOK:
		var result AuthRefreshResult
		if err := json.Unmarshal(respBody, &result); err != nil {
			return nil, fmt.Errorf("failed to parse auth-refresh response: %w", err)
		}
		result.StatusCode = resp.StatusCode
		return &result, nil
	case http.StatusConflict:
		var conflict struct {
			Code           string `json:"code"`
			CurrentVersion int    `json:"current_version"`
		}
		_ = json.Unmarshal(respBody, &conflict)
		return &AuthRefreshResult{
			Key:            key,
			Scope:          scope,
			Conflict:       true,
			CurrentVersion: conflict.CurrentVersion,
			StatusCode:     resp.StatusCode,
		}, nil
	default:
		return &AuthRefreshResult{StatusCode: resp.StatusCode},
			fmt.Errorf("auth-refresh rejected with HTTP %d", resp.StatusCode)
	}
}

// DeleteSecret deletes an agent-scoped secret via the Hub API.
func (c *Client) DeleteSecret(ctx context.Context, key, scope string) error {
	if !c.IsConfigured() {
		return fmt.Errorf("hub client not configured (is SCION_HUB_ENDPOINT set?)")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/secrets/%s",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID, url.PathEscape(key))
	if scope != "" {
		endpoint += "?scope=" + url.QueryEscape(scope)
	}

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)

	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusNotFound:
		return fmt.Errorf("secret %q not found", key)
	case http.StatusBadRequest:
		if scope == "agent" && isAgentScopeUnavailableResponse(scope, respBody) {
			return fmt.Errorf("%w: %s", ErrAgentScopeUnavailable, string(respBody))
		}
		return fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	default:
		return fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	}
}

// GetSecretResponse is the response from the agent secret GET endpoint.
type GetSecretResponse struct {
	Key    string `json:"key"`
	Value  string `json:"value"` // base64-encoded
	Type   string `json:"type"`
	Target string `json:"target"`
	Scope  string `json:"scope,omitempty"`
}

// GetSecret retrieves a secret via the Hub API using the default scope
// resolution (agent scope first when enabled, then project scope).
// Returns the secret key, value (base64-encoded), type, target and scope.
func (c *Client) GetSecret(ctx context.Context, key string) (*GetSecretResponse, error) {
	return c.GetSecretWithScope(ctx, key, "")
}

// GetSecretWithScope retrieves a secret via the Hub API, optionally pinning
// the lookup to a specific scope ("agent", "project", or "user").
func (c *Client) GetSecretWithScope(ctx context.Context, key, scope string) (*GetSecretResponse, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured (is SCION_HUB_ENDPOINT set?)")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/secrets/%s",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID, url.PathEscape(key))
	if scope != "" {
		endpoint += "?scope=" + url.QueryEscape(scope)
	}

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	}

	var result GetSecretResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}
	return &result, nil
}

// ListSecretsSecretMeta is secret metadata returned in list responses.
type ListSecretsSecretMeta struct {
	Key    string `json:"key"`
	Type   string `json:"type"`
	Target string `json:"target"`
	Scope  string `json:"scope,omitempty"`
}

// ListSecretsResponse is the response from the agent secret LIST endpoint.
type ListSecretsResponse struct {
	Secrets []ListSecretsSecretMeta `json:"secrets"`
}

// ListSecrets lists metadata for all secrets accessible to the agent via the Hub API.
func (c *Client) ListSecrets(ctx context.Context) (*ListSecretsResponse, error) {
	return c.ListSecretsWithScope(ctx, "")
}

// ErrAgentScopeUnavailable is returned by ListSecretsWithScope when the Hub
// rejects the requested scope with HTTP 400 (for example, when hub.agent_secrets
// is not enabled on the Hub).
var ErrAgentScopeUnavailable = errors.New("agent secret scope is not enabled on this hub")

// ListSecretsWithScope lists metadata for secrets accessible to the agent,
// optionally filtered by scope ("agent", "project", "user", or "all").
func (c *Client) ListSecretsWithScope(ctx context.Context, scope string) (*ListSecretsResponse, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured (is SCION_HUB_ENDPOINT set?)")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/secrets",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID)
	if scope != "" {
		endpoint += "?scope=" + url.QueryEscape(scope)
	}

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode == http.StatusBadRequest && (scope == "agent" || scope == "all") && isAgentScopeUnavailableResponse(scope, respBody) {
		return nil, fmt.Errorf("%w: %s", ErrAgentScopeUnavailable, string(respBody))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	}

	var result ListSecretsResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}
	return &result, nil
}

// isAgentScopeUnavailableResponse reports whether a 400 response body from
// /api/v1/agents/{id}/secrets is specifically the Hub's invalid-scope error
// returned when hub.agent_secrets is disabled.
func isAgentScopeUnavailableResponse(scope string, body []byte) bool {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return false
	}
	switch scope {
	case "all":
		return env.Error.Code == "validation_error" && env.Error.Message == `scope must be "project" or "user"`
	case "agent":
		return env.Error.Code == "invalid_request" && env.Error.Message == "invalid scope: agent"
	default:
		return false
	}
}

// RefreshTokenEntry represents a single token in the generalized refresh response.
// Mirrors the hub's RefreshTokenEntry type.
type RefreshTokenEntry struct {
	Layer     string `json:"layer"`              // "app" | "transport"
	Type      string `json:"type"`               // "scion_access" | "scion_refresh" | "google_oidc"
	Value     string `json:"value"`              // the token value
	ExpiresIn int    `json:"expiresIn"`          // seconds until expiry
	Audience  string `json:"audience,omitempty"` // only for transport tokens
}

// RefreshTokenResponse is the response from the token refresh endpoint.
// Includes both legacy single-token fields (backward compat) and the
// generalized tokens[] array.
type RefreshTokenResponse struct {
	Token     string              `json:"token"`
	ExpiresAt string              `json:"expires_at"`
	Tokens    []RefreshTokenEntry `json:"tokens,omitempty"`
	// TransportError is set by the hub when it is configured to mint
	// transport tokens but could not mint one for this refresh.
	TransportError string `json:"transportError,omitempty"`
}

// RefreshToken calls the Hub to refresh the agent's authentication token.
// On success, the client's token is updated in-place and persisted to the
// refreshed token file so that child processes (hooks, status commands) can
// pick up the new token.
func (c *Client) RefreshToken(ctx context.Context) (string, time.Time, error) {
	if !c.IsConfigured() {
		return "", time.Time{}, fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/token/refresh",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID)

	// Read current token under lock
	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	// Record the outcome in the credential state, for the credential
	// presented.
	var (
		recStatus    int
		recRefusedBy string
		recOK        bool
	)
	defer func() { c.recordRefresh(shortFP(currentToken), recStatus, recRefusedBy, recOK) }()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to create request: %w", err)
	}

	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("token refresh request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	recStatus = resp.StatusCode
	recRefusedBy = ClassifyRejection(resp, respBody)

	if resp.StatusCode != http.StatusOK {
		// 401/403 mean the presented token is rejected (e.g. after a hub
		// signing-key rotation). Tag these so the refresh loop can distinguish a
		// terminal auth failure from a transient (network/5xx) one. The literal
		// "token refresh failed with status %d" wording is preserved for the
		// non-auth path because existing log-based tooling matches on it.
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			c.writes.refreshRefused()
			return "", time.Time{}, fmt.Errorf("%w: token refresh failed with status %d: %s",
				ErrTokenRefreshUnauthorized, resp.StatusCode, string(respBody))
		}
		return "", time.Time{}, fmt.Errorf("token refresh failed with status %d: %s",
			resp.StatusCode, string(respBody))
	}

	var result RefreshTokenResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to parse refresh response: %w", err)
	}

	expiresAt, err := time.Parse(time.RFC3339, result.ExpiresAt)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to parse expiry time: %w", err)
	}

	// Update the client's token under write lock
	c.tokenMu.Lock()
	c.setTokenLocked(result.Token)
	chownUID, chownGID := c.tokenChownUID, c.tokenChownGID
	c.tokenMu.Unlock()
	c.writes.reset()
	// A credential the hub issued in answer to this request counts as
	// accepted, but only if the hub URL itself answered: resp.Request is
	// the request that produced the response, and its Response field is set
	// only when the client made that request on the hub's instruction to
	// go elsewhere.
	if resp.Request != nil && resp.Request.Response == nil {
		c.noteVerified(result.Token, false)
	}

	// Persist the new token to a file so child processes can read it.
	// Errors are non-fatal — the in-memory token is already updated.
	// Ownership is applied by WriteTokenFile itself (fchown on the open fd,
	// before the rename onto the final path), not by a separate path-based
	// os.Chown call afterwards.
	if err := WriteTokenFile(result.Token, chownUID, chownGID); err != nil {
		// Log will be handled by caller; we don't import log here
		_ = err
	}

	// Process the generalized tokens[] array if present.
	// Apply each entry to the appropriate subsystem by layer/type.
	if len(result.Tokens) > 0 {
		c.applyRefreshTokens(result.Tokens, chownUID, chownGID)
	}
	c.recordTransportRefreshOutcome(result, chownUID, chownGID)

	recOK = true
	return result.Token, expiresAt, nil
}

// DelegatedTokenPrefix is the fixed prefix of a delegated credential
// (.design/agent-delegation.md §9.1).
const DelegatedTokenPrefix = "scion_adt_"

// maxExchangeResponseBytes bounds the exchange response body read.
const maxExchangeResponseBytes = 1 << 20

// DelegatedCredential is a delegated credential returned by exchange. Its
// Token is a bearer: keep it in memory only, and never log, persist or pass
// it to another process. String and GoString redact it, so formatting the
// value with %v or %#v does not print it.
type DelegatedCredential struct {
	Token        string    `json:"token"`
	ExpiresAt    time.Time `json:"expiresAt"`
	GrantID      string    `json:"grantId"`
	CredentialID string    `json:"credentialId"`
	Audience     string    `json:"audience"`
	Permissions  []string  `json:"permissions"`
}

// String describes the credential without its token.
func (d DelegatedCredential) String() string {
	return fmt.Sprintf("delegated credential %s (grant %s, expires %s)",
		d.CredentialID, d.GrantID, d.ExpiresAt.UTC().Format(time.RFC3339))
}

// GoString describes the credential without its token.
func (d DelegatedCredential) GoString() string { return d.String() }

// ExchangeError is a refused delegated credential exchange: the hub's HTTP
// status and the code of its structured error body ("" when the body was
// not one).
type ExchangeError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *ExchangeError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("delegation exchange failed with status %d", e.StatusCode)
	}
	return fmt.Sprintf("delegation exchange failed with status %d (%s): %s", e.StatusCode, e.Code, e.Message)
}

// Reauthenticate reports whether the hub refused the agent credential the
// exchange was made with. Both 401 answers mean this (§8.2 step 2): the
// middleware's unauthorized for a revoked agent credential, and the
// handler's agent_credential_invalid for a missing or expired one. The
// same agent credential must not be retried; exchange again only after the
// agent credential changes.
func (e *ExchangeError) Reauthenticate() bool {
	return e.StatusCode == http.StatusUnauthorized
}

// Retryable reports whether the same exchange may be retried, after a
// backoff, with the same agent credential: the hub answered 5xx (503
// unavailable is a credential-status lookup fault).
func (e *ExchangeError) Retryable() bool {
	return e.StatusCode >= 500
}

// ExchangeDelegation exchanges the delegation grant grantID for a delegated
// credential, authenticated with the agent's current credential
// (POST /api/v1/agents/{agentId}/delegations/{grantId}/exchange). audience
// must be the hub's delegated-credential audience ("scion-hub:<hub ID>",
// or "scion-hub" for a hub without an ID). The request asks for the whole
// grant ceiling and the grant's maximum lifetime.
//
// A refusal is an *ExchangeError. A delegated credential cannot be
// refreshed: to extend it, call ExchangeDelegation again (re-exchange),
// which the hub checks in full each time.
func (c *Client) ExchangeDelegation(ctx context.Context, grantID, audience string) (*DelegatedCredential, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured")
	}
	if grantID == "" {
		return nil, fmt.Errorf("delegation exchange: grant ID is required")
	}
	if audience == "" {
		return nil, fmt.Errorf("delegation exchange: audience is required")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/delegations/%s/exchange",
		strings.TrimSuffix(c.hubURL, "/"), url.PathEscape(c.agentID), url.PathEscape(grantID))
	body, err := json.Marshal(struct {
		Audience string `json:"audience"`
	}{Audience: audience})
	if err != nil {
		return nil, fmt.Errorf("failed to encode exchange request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAgentAuth(req.Header, c.AuthToken())

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("delegation exchange request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxExchangeResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to read exchange response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		xe := &ExchangeError{StatusCode: resp.StatusCode}
		var hubErr struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(respBody, &hubErr) == nil {
			xe.Code = hubErr.Error.Code
			xe.Message = hubErr.Error.Message
		}
		return nil, xe
	}

	var cred DelegatedCredential
	if err := json.Unmarshal(respBody, &cred); err != nil {
		return nil, fmt.Errorf("failed to parse exchange response")
	}
	if !strings.HasPrefix(cred.Token, DelegatedTokenPrefix) || len(cred.Token) == len(DelegatedTokenPrefix) {
		return nil, fmt.Errorf("exchange response carries no delegated credential")
	}
	if cred.GrantID != grantID {
		return nil, fmt.Errorf("exchange response names grant %q, not %q", cred.GrantID, grantID)
	}
	if cred.ExpiresAt.IsZero() {
		return nil, fmt.Errorf("exchange response has no expiry")
	}
	return &cred, nil
}

// applyRefreshTokens processes the tokens[] array from a refresh response,
// applying each entry to the appropriate subsystem. A refreshed transport
// token is also persisted to the transport token file (owned by uid:gid
// when uid > 0) so that every other hub client in the container — hooks,
// sciontool subcommands, the scion CLI — uses it instead of the original
// injected value, which expires after about an hour.
func (c *Client) applyRefreshTokens(tokens []RefreshTokenEntry, uid, gid int) {
	for _, entry := range tokens {
		switch {
		case entry.Layer == "transport" && entry.Type == "google_oidc":
			if entry.Value == "" {
				continue
			}
			entryExpiry := time.Now().Add(time.Duration(entry.ExpiresIn) * time.Second)
			// Update the OIDC transport's token source and, when that
			// source is hub-provided, share the value through the file.
			// Clients without a hub-provided source (none, or the
			// metadata server) leave the file alone.
			if c.oidcSource != nil {
				c.oidcSource.SetToken(entry.Value, entryExpiry)
			}
			if !c.hasHubProvidedTransport() {
				continue
			}
			if err := WriteTransportTokenFile(entry.Value, uid, gid); err != nil {
				log.Error("Failed to persist refreshed transport token: %v", err)
			} else {
				c.noteTransportFile(entry.Value)
			}
			// app/scion_access is already handled via the legacy token field above
		}
	}
}

// HasHubProvidedTransport reports whether the client's transport source is
// a hub-provided token (injected or file-backed), as opposed to none or a
// self-refreshing metadata source.
func (c *Client) HasHubProvidedTransport() bool {
	if c == nil {
		return false
	}
	return c.hasHubProvidedTransport()
}

// hasHubProvidedTransport reports whether the client's transport source is
// a hub-provided token (injected or file-backed), as opposed to none or a
// self-refreshing metadata source.
func (c *Client) hasHubProvidedTransport() bool {
	switch c.oidcSource.(type) {
	case *transportauth.InjectedSource, *transportauth.FileSource:
		return true
	}
	return false
}

// recordTransportRefreshOutcome records whether this refresh delivered a
// transport token, so a hub-side mint failure is visible inside the agent
// (agent log and sciontool doctor) instead of only in hub logs. It records
// only for agents that use a hub-provided transport token: other agents
// (metadata mode, or no transport) ignore transport entries, so neither a
// status nor an error would be meaningful for them.
func (c *Client) recordTransportRefreshOutcome(result RefreshTokenResponse, uid, gid int) {
	if !c.hasHubProvidedTransport() {
		return
	}
	hasEntry := false
	for _, e := range result.Tokens {
		if e.Layer == "transport" && e.Type == "google_oidc" && e.Value != "" {
			hasEntry = true
			break
		}
	}

	st := TransportRefreshStatus{At: time.Now().UTC()}
	switch {
	case hasEntry:
		st.Outcome = TransportRefreshOutcomeRefreshed
	case result.TransportError != "":
		st.Outcome = TransportRefreshOutcomeFailed
		st.Error = result.TransportError
		log.Error("Token refresh succeeded but no transport token was issued: %s", result.TransportError)
	default:
		st.Outcome = TransportRefreshOutcomeAbsent
		log.Error("Token refresh succeeded but the hub returned no transport token; " +
			"the current transport token will not be renewed")
	}
	if err := WriteTransportRefreshStatus(st, uid, gid); err != nil {
		log.Error("Failed to record transport refresh status: %v", err)
	}
}

// adjustRefreshForTransportTokens checks if the OIDC source has a shorter
// expiry than the proposed refresh time and returns the earlier of the two.
// Transport tokens (~1h) use a 5-minute refresh margin vs the app token's
// 2-hour margin.
func (c *Client) adjustRefreshForTransportTokens(proposed time.Time) time.Time {
	if c.oidcSource == nil {
		return proposed
	}

	// MetadataSource self-refreshes; only hub-provided (injected or
	// file-backed) sources need refresh driven from here.
	switch c.oidcSource.(type) {
	case *transportauth.InjectedSource, *transportauth.FileSource:
	default:
		return proposed
	}

	expiry := c.oidcSource.Expiry()
	if !expiry.IsZero() {
		transportRefresh := expiry.Add(-transportauth.RefreshMargin)
		if transportRefresh.Before(proposed) {
			return transportRefresh
		}
	}
	return proposed
}

// TokenRefreshConfig configures the token refresh loop.
type TokenRefreshConfig struct {
	// RefreshAt is the time at which the token should be refreshed.
	RefreshAt time.Time
	// Timeout is the context timeout for each refresh request.
	Timeout time.Duration
	// ChownUID and ChownGID set ownership on the token file after writing.
	// When ChownUID > 0, the file is chowned so non-root users (e.g. the
	// scion container user) can read it. Zero values skip chown.
	ChownUID int
	ChownGID int
	// OnRefreshed is called when the token is successfully refreshed.
	OnRefreshed func(newExpiry time.Time)
	// OnError is called when a refresh attempt fails.
	OnError func(error)
	// OnAuthLost is called when auth is terminally lost (token expired, cannot refresh).
	OnAuthLost func()
	// RetryBaseDelay overrides the initial backoff between failed refresh
	// attempts. Zero uses tokenRefreshRetryBaseDelay.
	RetryBaseDelay time.Duration
	// RetryMaxDelay overrides the cap on backoff between failed refresh attempts.
	// Zero uses tokenRefreshRetryMaxDelay.
	RetryMaxDelay time.Duration

	// clock drives the loop's schedule (tests); nil uses the real clock.
	clock clock.Clock
	// onWait, when set, is called each time the loop starts waiting,
	// with the time it will refresh unless kicked, whether a kick can
	// wake it, and the number of kicks pending (test hook).
	onWait func(refreshAt time.Time, kickable bool, pending int)
}

// KickTokenRefresh queues a refresh request for the loop started by
// StartTokenRefresh. It never blocks and never refreshes itself: kicks
// coalesce into at most one pending request, which the loop serves at
// once while it waits for a scheduled refresh, and only once a failure
// backoff has elapsed while it is backing off. A refresh satisfies every
// kick that arrived before it started. A kick made before the loop
// starts, or while no loop runs (for example when the token's expiry
// cannot be parsed), stays pending until one starts.
func (c *Client) KickTokenRefresh() {
	select {
	case c.refreshKicks() <- struct{}{}:
	default: // a kick is already pending
	}
}

// TokenRefreshResult is the outcome of one refresh attempt made by the
// loop started by StartTokenRefresh.
type TokenRefreshResult struct {
	// Token is the refreshed agent token ("" when Err is set).
	Token string
	// ExpiresAt is the refreshed token's expiry (zero when Err is set).
	ExpiresAt time.Time
	// Err is why the attempt failed (nil on success).
	Err error
	// Seq numbers the client's refresh attempts in the order they
	// completed, from 1. Results reach subscribers in that order, but a
	// subscriber that hands them to other goroutines can use Seq to tell
	// a newer token from an older one (two tokens can share an expiry).
	Seq uint64
}

// SubscribeTokenRefresh registers fn to be called with the result of
// every refresh attempt the refresh loop completes, successful or not,
// until the returned function is called. fn runs on the loop's goroutine
// after the client holds the new token, so it must not block; it is how
// other components learn of a new token without the loop knowing about
// them.
func (c *Client) SubscribeTokenRefresh(fn func(TokenRefreshResult)) (unsubscribe func()) {
	c.refreshSubsMu.Lock()
	defer c.refreshSubsMu.Unlock()
	if c.refreshSubs == nil {
		c.refreshSubs = make(map[uint64]func(TokenRefreshResult))
	}
	c.refreshSubSeq++
	id := c.refreshSubSeq
	c.refreshSubs[id] = fn
	return func() {
		c.refreshSubsMu.Lock()
		delete(c.refreshSubs, id)
		c.refreshSubsMu.Unlock()
	}
}

// notifyTokenRefresh calls every subscriber with r, outside the lock.
func (c *Client) notifyTokenRefresh(r TokenRefreshResult) {
	c.refreshSubsMu.Lock()
	subs := make([]func(TokenRefreshResult), 0, len(c.refreshSubs))
	for _, fn := range c.refreshSubs {
		subs = append(subs, fn)
	}
	c.refreshSubsMu.Unlock()
	for _, fn := range subs {
		fn(r)
	}
}

// ErrTokenRefreshWaitTimeout is returned by KickTokenRefreshWait when no
// refresh attempt completed within its bound.
var ErrTokenRefreshWaitTimeout = errors.New("token refresh did not complete in time")

// KickTokenRefreshWait kicks the refresh loop (KickTokenRefresh) and
// waits, for at most bound, for the result of the next refresh attempt
// the loop completes. A kick that coalesces with a refresh already in
// flight returns that refresh's result. It never refreshes itself, so
// refreshes stay single-flight in the loop. It returns the attempt's
// error, ErrTokenRefreshWaitTimeout when bound elapses first (for
// example while the loop backs off after failures, or when no loop
// runs), or ctx's error.
func (c *Client) KickTokenRefreshWait(ctx context.Context, bound time.Duration) error {
	done := make(chan error, 1)
	unsubscribe := c.SubscribeTokenRefresh(func(r TokenRefreshResult) {
		select {
		case done <- r.Err:
		default: // an earlier attempt already answered
		}
	})
	defer unsubscribe()
	// Subscribed before the kick, so an attempt already in flight answers.
	c.KickTokenRefresh()
	if c.onKickWait != nil {
		c.onKickWait()
	}
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return ErrTokenRefreshWaitTimeout
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) refreshKicks() chan struct{} {
	c.refreshKickOnce.Do(func() { c.refreshKick = make(chan struct{}, 1) })
	return c.refreshKick
}

// DefaultTokenRefreshTimeout is the default timeout for token refresh requests.
const DefaultTokenRefreshTimeout = 30 * time.Second

const (
	// tokenRefreshRetryBaseDelay is the initial delay before retrying a failed
	// token refresh.
	tokenRefreshRetryBaseDelay = 30 * time.Second
	// tokenRefreshRetryMaxDelay caps the backoff between failed refresh attempts.
	// A persistently failing refresh (e.g. after a hub signing-key rotation that
	// invalidates the current token) must not hot-loop, but should still retry
	// often enough to recover promptly once the hub is healthy again or an
	// out-of-band reset-auth injects a fresh token.
	tokenRefreshRetryMaxDelay = 5 * time.Minute
)

// tokenRefreshBackoff returns the delay before the next refresh retry after the
// given number of consecutive failures, using exponential backoff (starting at
// base, doubling each attempt) capped at limit. It is the delay the refresh
// loop gets from the shared backoff helper after that many failures. Unlike
// the helper-free version it replaced, it returns base when limit < base and
// starts from the helper's default base when base <= 0; the loop reaches
// neither case (its base is always positive and its limit at least its base).
func tokenRefreshBackoff(consecutiveFailures int, base, limit time.Duration) time.Duration {
	b := newTokenRefreshBackoff(base, limit)
	d := b.Failure()
	for i := 1; i < consecutiveFailures; i++ {
		d = b.Failure()
	}
	return d
}

// newTokenRefreshBackoff returns the refresh loop's retry policy: doubling
// from base to limit, without jitter.
func newTokenRefreshBackoff(base, limit time.Duration) *backoff.Backoff {
	return &backoff.Backoff{Base: base, Max: limit}
}

// StartTokenRefresh starts a background goroutine that refreshes the agent token
// before it expires. After a successful refresh, the next refresh is scheduled
// based on the new token's expiry (2 hours before expiry for a 10-hour token).
//
// On failure the loop retries with exponential backoff (capped at
// tokenRefreshRetryMaxDelay) instead of exiting, so the agent recovers
// automatically once the hub is healthy again or a fresh token is injected
// out-of-band (e.g. via reset-auth). When the current token has actually expired
// and refresh still fails, OnAuthLost is invoked once for observability; the loop
// keeps retrying so recovery remains possible. The loop only exits when ctx is
// cancelled. Returns a channel that is closed when the loop exits.
func (c *Client) StartTokenRefresh(ctx context.Context, config *TokenRefreshConfig) <-chan struct{} {
	done := make(chan struct{})

	timeout := DefaultTokenRefreshTimeout
	if config != nil && config.Timeout > 0 {
		timeout = config.Timeout
	}

	retryBase := tokenRefreshRetryBaseDelay
	if config != nil && config.RetryBaseDelay > 0 {
		retryBase = config.RetryBaseDelay
	}
	retryMax := tokenRefreshRetryMaxDelay
	if config != nil && config.RetryMaxDelay > 0 {
		retryMax = config.RetryMaxDelay
	}
	if retryMax < retryBase {
		retryMax = retryBase
	}

	clk := clock.Real()
	if config != nil && config.clock != nil {
		clk = config.clock
	}
	kicks := c.refreshKicks()

	if config != nil {
		c.tokenMu.Lock()
		c.tokenChownUID = config.ChownUID
		c.tokenChownGID = config.ChownGID
		c.tokenMu.Unlock()
	}

	go func() {
		defer close(done)

		// tokenExpiry tracks the actual expiry of the token currently held by the
		// client. refreshAt (the scheduled wake time) is rewritten on every retry,
		// so it cannot be used to decide when auth is terminally lost — we must
		// compare against the real expiry instead. Seed it from the current token,
		// falling back to the configured refresh time plus the standard 2h
		// pre-expiry margin when the token is not a parseable JWT.
		tokenExpiry := config.RefreshAt.Add(2 * time.Hour)
		if exp, parseErr := ParseTokenExpiry(c.GetToken()); parseErr == nil {
			tokenExpiry = exp
		}

		refreshAt := config.RefreshAt
		// Adjust the initial schedule for transport tokens. Without this,
		// the first refresh fires based on the app token's ~10h expiry
		// (at T+8h), but the transport (OIDC/IAP) token expires at ~T+1h.
		// adjustRefreshForTransportTokens picks the earlier deadline.
		refreshAt = c.adjustRefreshForTransportTokens(refreshAt)
		consecutiveFailures := 0
		retry := newTokenRefreshBackoff(retryBase, retryMax)
		authLostNotified := false

		for {
			delay := refreshAt.Sub(clk.Now())
			if delay < 0 {
				delay = 0
			}
			timer, stopTimer := clock.After(clk, delay)
			// A kick wakes the loop only while it waits for a scheduled
			// refresh. During a failure backoff it stays pending and is
			// served when the backoff ends.
			var kick <-chan struct{}
			if consecutiveFailures == 0 {
				kick = kicks
			}
			if config != nil && config.onWait != nil {
				config.onWait(refreshAt, kick != nil, len(kicks))
			}

			select {
			case <-ctx.Done():
				stopTimer()
				return
			case <-timer:
			case <-kick:
				stopTimer()
			}
			// This refresh satisfies any kick that arrived before it.
			select {
			case <-kicks:
			default:
			}

			refreshCtx, cancel := context.WithTimeout(ctx, timeout)
			newToken, newExpiry, err := c.RefreshToken(refreshCtx)
			cancel()
			c.notifyTokenRefresh(TokenRefreshResult{Token: newToken, ExpiresAt: newExpiry, Err: err, Seq: c.refreshSeq.Add(1)})

			if err != nil {
				if config != nil && config.OnError != nil {
					config.OnError(err)
				}

				// Once the current token has actually expired and refresh still
				// fails, auth is lost. Surface it once (for observability and to
				// trigger out-of-band recovery such as reset-auth) — but keep
				// retrying with capped backoff rather than exiting, so the agent
				// self-heals if the hub recovers (e.g. its signing key is restored)
				// or a fresh token is injected. The previous implementation reset
				// the expiry estimate on every retry, so OnAuthLost never fired and
				// the loop hot-looped every 30s indefinitely.
				if !authLostNotified && !clk.Now().Before(tokenExpiry) {
					authLostNotified = true
					if config != nil && config.OnAuthLost != nil {
						config.OnAuthLost()
					}
				}

				consecutiveFailures++
				refreshAt = clk.Now().Add(retry.Failure())
				continue
			}

			// Successful refresh: reset failure tracking and clear any prior
			// auth-lost state so a later loss is reported again.
			consecutiveFailures = 0
			retry.Reset()
			authLostNotified = false
			tokenExpiry = newExpiry

			if config != nil && config.OnRefreshed != nil {
				config.OnRefreshed(newExpiry)
			}

			// Schedule next refresh: 2 hours before new expiry for the app token.
			refreshAt = newExpiry.Add(-2 * time.Hour)

			// If transport tokens are present, use the shortest-lived entry
			// to drive refresh timing (transport tokens ~1h need a tighter margin).
			refreshAt = c.adjustRefreshForTransportTokens(refreshAt)

			if refreshAt.Before(clk.Now()) {
				// Token duration is very short; refresh in 1 minute
				refreshAt = clk.Now().Add(1 * time.Minute)
			}
		}
	}()

	return done
}

// GetToken returns the client's current auth token.
func (c *Client) GetToken() string {
	if c == nil {
		return ""
	}
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	return c.token
}

// SetToken updates the client's in-memory auth token. This is used during
// auth reset to inject a freshly-issued token without restarting the client.
func (c *Client) SetToken(token string) {
	c.tokenMu.Lock()
	c.setTokenLocked(token)
	c.tokenMu.Unlock()
	c.writes.reset()
}

// setTokenLocked stores token as the in-memory credential and wakes every
// CredentialChanged waiter. It is the one place the in-memory credential
// changes. The caller holds tokenMu for writing.
func (c *Client) setTokenLocked(token string) {
	c.token = token
	c.recordCredential(token)
	if c.credChanged != nil {
		close(c.credChanged)
	}
	c.credChanged = make(chan struct{})
}

// CredentialChanged returns a channel that is closed the next time the
// in-memory agent credential changes (SetToken, or a successful refresh).
// A loop that backs off after the hub refuses the credential takes the
// channel before its request and also waits on it, so it retries at once
// with a new credential instead of waiting out its backoff. Take a fresh
// channel for each wait: a closed channel stays closed.
func (c *Client) CredentialChanged() <-chan struct{} {
	if c == nil {
		return nil
	}
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.credChanged == nil {
		c.credChanged = make(chan struct{})
	}
	return c.credChanged
}

// Environment variable and file path constants for GitHub App token refresh.
const (
	// EnvGitHubAppEnabled indicates whether GitHub App token refresh is active.
	EnvGitHubAppEnabled = "SCION_GITHUB_APP_ENABLED"
	// EnvGitHubTokenExpiry is the ISO 8601 expiry time of the initial GitHub token.
	EnvGitHubTokenExpiry = "SCION_GITHUB_TOKEN_EXPIRY"
	// EnvGitHubTokenPath is the path to the refreshable GitHub token file.
	EnvGitHubTokenPath = "SCION_GITHUB_TOKEN_PATH"
	// DefaultGitHubTokenPath is the default path for the GitHub token file.
	DefaultGitHubTokenPath = "/tmp/.github-token"
	// EnvUserGitHubToken is set to "true" when the user has explicitly
	// provided their own GITHUB_TOKEN alongside a GitHub App installation.
	// When set, the gh CLI wrapper skips token injection so the user's
	// token takes precedence.
	EnvUserGitHubToken = "SCION_USER_GITHUB_TOKEN"
)

// GitHubTokenRefreshResponse is the response from the GitHub token refresh endpoint.
type GitHubTokenRefreshResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// GitHubExtraReadTokenResponse is the response from the GitHub token refresh
// endpoint when requesting an extra-read scoped token.
type GitHubExtraReadTokenResponse struct {
	Token     string   `json:"token"`
	ExpiresAt string   `json:"expires_at"`
	Purpose   string   `json:"purpose"`
	Repos     []string `json:"repos"`
}

// ErrExtraReadFallback indicates that the Hub did not return an extra_read
// token (for example 404 not_extra_repo, or an older Hub that omitted purpose),
// so the credential helper should fall back to the primary token path.
var ErrExtraReadFallback = errors.New("extra-read token unavailable; fall back to primary")

// RefreshGitHubExtraReadToken calls the Hub refresh-token endpoint with
// {"scope": {"purpose": "extra_read", "repo": repo}}. It accepts the response
// only when the HTTP status is 200 and response.Purpose == "extra_read" with a
// non-empty token. On any other outcome (404, missing/unexpected purpose from
// an older Hub, or transport/server error) it discards the response and returns
// an error without writing anything to disk, env, or logs.
func (c *Client) RefreshGitHubExtraReadToken(ctx context.Context, repo string) (string, error) {
	if !c.IsConfigured() {
		return "", fmt.Errorf("hub client not configured")
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "", fmt.Errorf("%w: empty repository", ErrExtraReadFallback)
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/refresh-token",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID)

	payload, err := json.Marshal(struct {
		Scope struct {
			Purpose string `json:"purpose"`
			Repo    string `json:"repo"`
		} `json:"scope"`
	}{
		Scope: struct {
			Purpose string `json:"purpose"`
			Repo    string `json:"repo"`
		}{
			Purpose: "extra_read",
			Repo:    repo,
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to encode extra-read refresh request: %w", err)
	}

	// Read current Hub auth token under lock
	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return "", fmt.Errorf("GitHub extra-read token request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Bounded read; never include response body in errors or logs so no token can leak.
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: hub returned status %d", ErrExtraReadFallback, resp.StatusCode)
	}

	var result GitHubExtraReadTokenResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("%w: failed to parse response", ErrExtraReadFallback)
	}

	// An older Hub ignores the request body and returns the primary token
	// without a "purpose" field. Require purpose == "extra_read" explicitly.
	if result.Purpose != "extra_read" || result.Token == "" {
		return "", fmt.Errorf("%w: unexpected purpose %q", ErrExtraReadFallback, result.Purpose)
	}

	return result.Token, nil
}

// RefreshGitHubToken calls the Hub to mint a fresh GitHub App installation token.
// Returns the new token, its expiry time, and any error.
func (c *Client) RefreshGitHubToken(ctx context.Context) (string, time.Time, error) {
	if !c.IsConfigured() {
		return "", time.Time{}, fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/refresh-token",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID)

	// Read current Hub auth token under lock
	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to create request: %w", err)
	}

	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("GitHub token refresh request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("GitHub token refresh failed with status %d: %s",
			resp.StatusCode, string(respBody))
	}

	var result GitHubTokenRefreshResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to parse GitHub token refresh response: %w", err)
	}

	expiresAt, err := time.Parse(time.RFC3339, result.ExpiresAt)
	if err != nil {
		// Try ISO 8601 format without timezone name
		expiresAt, err = time.Parse("2006-01-02T15:04:05Z", result.ExpiresAt)
		if err != nil {
			return "", time.Time{}, fmt.Errorf("failed to parse GitHub token expiry: %w", err)
		}
	}

	return result.Token, expiresAt, nil
}

// JiraTokenResponse represents the response from POST /api/v1/agents/{id}/jira-token.
type JiraTokenResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
	CloudID   string `json:"cloud_id"`
	APIBase   string `json:"api_base"`
}

// RefreshJiraToken calls the Hub to mint a fresh Jira Cloud OAuth bearer token
// for the calling agent's project. Returns the response payload, parsed expiry
// time, and any error.
func (c *Client) RefreshJiraToken(ctx context.Context) (*JiraTokenResponse, time.Time, error) {
	if !c.IsConfigured() {
		return nil, time.Time{}, fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/jira-token",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID)

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("failed to create request: %w", err)
	}

	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("jira token refresh request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))

	if resp.StatusCode != http.StatusOK {
		return nil, time.Time{}, fmt.Errorf("jira token refresh failed with status %d: %s",
			resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var result JiraTokenResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, time.Time{}, fmt.Errorf("failed to parse Jira token refresh response: %w", err)
	}
	if strings.TrimSpace(result.Token) == "" {
		return nil, time.Time{}, fmt.Errorf("jira token refresh returned empty token")
	}

	expiresAt, err := time.Parse(time.RFC3339, result.ExpiresAt)
	if err != nil {
		expiresAt, err = time.Parse("2006-01-02T15:04:05Z", result.ExpiresAt)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("failed to parse Jira token expiry: %w", err)
		}
	}

	return &result, expiresAt, nil
}

// GitHubTokenRefreshConfig configures the GitHub token refresh loop.
type GitHubTokenRefreshConfig struct {
	// RefreshAt is the time at which the first refresh should occur.
	RefreshAt time.Time
	// TokenPath is the file path to write the refreshed token to.
	TokenPath string
	// ChownUID and ChownGID set ownership on the token file after writing.
	// When ChownUID > 0, the file is chowned so non-root users (e.g. the
	// scion container user) can read it. Zero values skip chown.
	ChownUID int
	ChownGID int
	// Timeout is the context timeout for each refresh request.
	Timeout time.Duration
	// OnRefreshed is called when the token is successfully refreshed.
	OnRefreshed func(newToken string, newExpiry time.Time)
	// OnError is called when a refresh attempt fails.
	OnError func(error)
}

// DefaultGitHubTokenRefreshTimeout is the default timeout for GitHub token refresh requests.
const DefaultGitHubTokenRefreshTimeout = 30 * time.Second

// StartGitHubTokenRefresh starts a background goroutine that proactively refreshes
// the GitHub App installation token before it expires. The fresh token is written
// to the token file at config.TokenPath so non-git consumers (gh CLI, custom scripts)
// always have a valid token. The GITHUB_TOKEN env var is also updated in-process.
// Returns a channel that is closed when the loop exits.
func (c *Client) StartGitHubTokenRefresh(ctx context.Context, config *GitHubTokenRefreshConfig) <-chan struct{} {
	done := make(chan struct{})

	timeout := DefaultGitHubTokenRefreshTimeout
	if config != nil && config.Timeout > 0 {
		timeout = config.Timeout
	}

	go func() {
		defer close(done)

		refreshAt := config.RefreshAt
		for {
			now := time.Now()
			delay := refreshAt.Sub(now)
			if delay <= 0 {
				delay = 0
			}

			timer := time.NewTimer(delay)

			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			refreshCtx, cancel := context.WithTimeout(ctx, timeout)
			newToken, newExpiry, err := c.RefreshGitHubToken(refreshCtx)
			cancel()

			if err != nil {
				if config != nil && config.OnError != nil {
					config.OnError(err)
				}
				// Retry in 30 seconds
				refreshAt = time.Now().Add(30 * time.Second)
				continue
			}

			// Write the fresh token and expiry to the token file. Ownership
			// is applied by WriteGitHubTokenFile/WriteGitHubTokenExpiry
			// themselves (fchown on the open fd, before the rename) rather
			// than by a separate path-based os.Chown call afterwards.
			if config.TokenPath != "" {
				if writeErr := WriteGitHubTokenFile(config.TokenPath, newToken, config.ChownUID, config.ChownGID); writeErr != nil {
					if config.OnError != nil {
						config.OnError(fmt.Errorf("failed to write GitHub token file: %w", writeErr))
					}
				} else {
					// Write the companion expiry file so the credential helper
					// (a separate process) can detect stale tokens.
					if expiryErr := WriteGitHubTokenExpiry(config.TokenPath, newExpiry, config.ChownUID, config.ChownGID); expiryErr != nil {
						if config.OnError != nil {
							config.OnError(fmt.Errorf("failed to write GitHub token expiry file: %w", expiryErr))
						}
					}
				}
			}

			// Update GITHUB_TOKEN env var in-process
			_ = os.Setenv("GITHUB_TOKEN", newToken)

			if config != nil && config.OnRefreshed != nil {
				config.OnRefreshed(newToken, newExpiry)
			}

			// Schedule next refresh: 10 minutes before expiry (tokens last 1 hour)
			refreshAt = newExpiry.Add(-10 * time.Minute)
			if refreshAt.Before(time.Now()) {
				// Token duration is very short; refresh in 1 minute
				refreshAt = time.Now().Add(1 * time.Minute)
			}
		}
	}()

	return done
}

// githubTokenFileMode is the mode both the token file and its companion
// expiry file are created with. It has not changed by this hardening: only
// how it gets applied has (fchmod on the open fd instead of the mode
// argument to a path-based write).
const githubTokenFileMode = 0600

// fchownFn performs the fd-based ownership change WriteFileNoFollowChown
// uses. It is a package var purely so tests that don't run as root can
// replace it with a fake and still exercise the call site; production code
// never overrides it.
var fchownFn = dirfd.Fchown

// enforceTokenFileOwnerChecks gates the extra "owner is root or the
// containing directory's owner" check that ReadTokenFile and
// ChownTokenFile apply on top of their always-on regular-file/Nlink==1
// checks. Left at its default (false) for a caller that can legitimately
// hand the container a host-written token file whose owner isn't provably
// root or the target uid (see ReadTokenFile's doc comment) — enforcing the
// check there risks treating a valid token as absent. A caller that
// enforces InitRunOptions.RequirePrivilegeDrop always has an actual,
// less-privileged workload user to defend the token file against, and
// calls EnforceTokenFileOwnerChecks(true) once, early, with that same
// value; substrate is the current example (see
// InitRunOptions.RequirePrivilegeDrop). Gating it here, rather than
// proving byte-identical behaviour across every other token-provisioning
// path, makes the default case provably unchanged: the check simply never
// runs unless this is called with true.
var enforceTokenFileOwnerChecks atomic.Bool

// EnforceTokenFileOwnerChecks enables or disables the owner check described
// above. Call once, early in process startup, before any ReadTokenFile or
// ChownTokenFile call — see the variable's doc comment for when to pass
// true.
func EnforceTokenFileOwnerChecks(enabled bool) {
	enforceTokenFileOwnerChecks.Store(enabled)
}

// WriteGitHubTokenFile writes a GitHub token to the specified path
// atomically. When uid > 0, the final file is chowned to uid:gid (the
// scion container user); uid <= 0 leaves ownership as the writing process
// (matching the zero-value "skip chown" contract the caller configs already
// document). See WriteFileNoFollowChown for the symlink/non-regular-file
// handling this relies on.
func WriteGitHubTokenFile(path, token string, uid, gid int) error {
	dir := filepath.Dir(path)
	// dirfd.EnsureDirNoFollow, not os.MkdirAll: this can run as root
	// (sciontool init, before privilege drop) against a world-writable
	// directory (in practice /tmp, DefaultGitHubTokenPath's parent) where
	// the workload can plant a symlink at the leaf. A symlinked dir would
	// make os.MkdirAll's own Stat-based existence check treat "the
	// symlink's target is a directory" as "dir already exists" and
	// silently no-op through it. dirfd.EnsureDirNoFollow only ever creates
	// dir's own leaf (its parent must already exist) and refuses a
	// symlinked leaf outright instead.
	d, err := dirfd.EnsureDirNoFollow(dir, 0700)
	if err != nil {
		return fmt.Errorf("failed to create token file directory: %w", err)
	}
	_ = d.Close()
	if err := WriteFileNoFollowChown(path, []byte(token), githubTokenFileMode, uid, gid); err != nil {
		return fmt.Errorf("failed to write GitHub token file: %w", err)
	}
	return nil
}

// WriteFileNoFollowChown atomically writes data to path without ever
// following a symlink — at path's own leaf or at any directory component
// above it — and without chowning/chmoding by path.
//
// Exported for reuse by any other root-owned writer under a
// workload-writable directory (e.g. cmd/sciontool/commands' scion-env
// writer), not just the token writers in this package that first needed it.
//
// This is a thin wrapper over dirfd.WriteFileNoFollowWithChown, passing
// dirfd.RefuseSymlink: a planted symlink or other non-regular entry at
// path's leaf is refused outright — no write at all — rather than silently
// replaced, since every caller of this specific entry point writes a
// credential or state file (an auth token, a GitHub token's expiry
// companion, scion-env) where that substitution means tampering worth
// reporting, not a stale leaf to overwrite quietly. (Compare
// dirfd.ReplaceLeaf, used for installs into a directory the workload owns
// outright, e.g. agent-limits.json or agent-info.json, where the opposite
// is true.)
// dirfd itself does the actual parent-directory walk, temp-file creation,
// write, fsync, and fd-based chmod/chown/rename — see its own doc comment
// for the full safety argument.
//
// fchownFn is threaded through as the chown callback so this package's own
// tests can intercept the fd-based chown call directly.
func WriteFileNoFollowChown(path string, data []byte, mode os.FileMode, uid, gid int) error {
	if err := dirfd.WriteFileNoFollowWithChown(path, data, mode, uid, gid, dirfd.RefuseSymlink, fchownFn); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// ReadGitHubTokenFile reads a GitHub token from the specified path.
// Returns empty string if the file doesn't exist or can't be read.
func ReadGitHubTokenFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// GitHubTokenExpiryPath returns the companion expiry file path for a token file.
func GitHubTokenExpiryPath(tokenPath string) string {
	return tokenPath + ".expiry"
}

// WriteGitHubTokenExpiry writes the token expiry time to a companion file
// alongside the token file. This allows the credential helper (a separate
// process) to check whether the cached token is still valid. Ownership
// follows the same uid/gid contract as WriteGitHubTokenFile.
func WriteGitHubTokenExpiry(tokenPath string, expiry time.Time, uid, gid int) error {
	expiryPath := GitHubTokenExpiryPath(tokenPath)
	return WriteFileNoFollowChown(expiryPath, []byte(expiry.UTC().Format(time.RFC3339)), githubTokenFileMode, uid, gid)
}

// ReadGitHubTokenExpiry reads the token expiry time from the companion expiry
// file. Returns zero time and an error if the file doesn't exist or can't be
// parsed.
func ReadGitHubTokenExpiry(tokenPath string) (time.Time, error) {
	expiryPath := GitHubTokenExpiryPath(tokenPath)
	data, err := os.ReadFile(expiryPath)
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
}

// IsGitHubTokenExpired checks whether the token at the given path has expired
// by reading the companion expiry file. Returns true if the token is expired
// or if the expiry cannot be determined (missing/corrupt expiry file).
func IsGitHubTokenExpired(tokenPath string) bool {
	expiry, err := ReadGitHubTokenExpiry(tokenPath)
	if err != nil {
		// Can't determine expiry — treat as expired to be safe
		return true
	}
	return time.Now().After(expiry)
}

// GitHubTokenPath returns the configured GitHub token file path from env,
// falling back to the default path.
func GitHubTokenPath() string {
	if p := os.Getenv(EnvGitHubTokenPath); p != "" {
		return p
	}
	return DefaultGitHubTokenPath
}

// IsGitHubAppEnabled returns true if GitHub App token refresh is active.
// The hub sets SCION_GITHUB_APP_ENABLED=true; util.ParseBoolEnv also accepts
// the other boolean spellings so every reader of the variable agrees.
func IsGitHubAppEnabled() bool {
	return util.ParseBoolEnv(EnvGitHubAppEnabled, false)
}

// ParseTokenExpiry extracts the expiry time from a JWT token without
// validating the signature. Delegates to transportauth.ParseTokenExpiry.
func ParseTokenExpiry(tokenString string) (time.Time, error) {
	return transportauth.ParseTokenExpiry(tokenString)
}

// isLocalhostURL returns true if the URL points to localhost or 127.0.0.1,
// indicating a test server rather than a real hub endpoint.
func isLocalhostURL(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	for _, prefix := range []string{
		"http://localhost", "https://localhost",
		"http://127.0.0.1", "https://127.0.0.1",
		"http://[::1]", "https://[::1]",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// HeartbeatConfig configures the heartbeat loop.
type HeartbeatConfig struct {
	// Interval is the time between heartbeats. Default: 30 seconds.
	Interval time.Duration
	// Timeout is the context timeout for each heartbeat request. Default: 10 seconds.
	Timeout time.Duration
	// OnError is called when a heartbeat fails (after retries). Optional.
	OnError func(error)
	// OnSuccess is called when a heartbeat succeeds. Optional.
	OnSuccess func()
	// LiveWork is called before each heartbeat for the container's live
	// work (ptone/scion#7855); a non-nil result is sent as the heartbeat's
	// liveWork. Optional.
	LiveWork func() *liveness.LiveWork
}

// DefaultHeartbeatInterval is the default interval between heartbeats.
const DefaultHeartbeatInterval = 30 * time.Second

// DefaultHeartbeatTimeout is the default timeout for heartbeat requests.
const DefaultHeartbeatTimeout = 10 * time.Second

// tokenHomeResolver returns the home directory to use for the token file.
// Override in tests via SetTokenHome to use a temp directory.
var tokenHomeResolver = resolveTokenHome

var (
	resolvedTokenHome    string
	resolveTokenHomeOnce sync.Once
)

// tokenHomeEnvOverride returns the cleaned SCION_TOKEN_HOME override if set,
// or "" when unset or whitespace-only.
func tokenHomeEnvOverride() string {
	v := strings.TrimSpace(os.Getenv(EnvTokenHome))
	if v == "" {
		return ""
	}
	return filepath.Clean(v)
}

// defaultTokenHome returns the default home directory for the token file:
// the scion user's home, falling back to HOME, then /home/scion.
// The result is cached because user.Lookup is expensive and the home
// directory does not change at runtime.
func defaultTokenHome() string {
	resolveTokenHomeOnce.Do(func() {
		if u, err := user.Lookup("scion"); err == nil && u.HomeDir != "" {
			resolvedTokenHome = u.HomeDir
			return
		}
		resolvedTokenHome = os.Getenv("HOME")
		if resolvedTokenHome == "" {
			resolvedTokenHome = "/home/scion"
		}
	})
	return resolvedTokenHome
}

// resolveTokenHome returns the home directory to use for the token file.
// Inside agent containers, sciontool init runs as root (HOME=/root) while
// child processes run as the scion user (HOME=/home/scion). Both must
// resolve to the same token file path — the scion user's home — unless
// SCION_TOKEN_HOME is explicitly set to sandbox a local run.
func resolveTokenHome() string {
	if dir := tokenHomeEnvOverride(); dir != "" {
		return dir
	}
	return defaultTokenHome()
}

// isTokenHomeIsolated reports whether token storage has been explicitly
// redirected away from the default token home (either via SetTokenHome or via
// SCION_TOKEN_HOME resolving to a different directory than defaultTokenHome).
func isTokenHomeIsolated() bool {
	if tokenHomeOverridden {
		return true
	}
	if dir := tokenHomeEnvOverride(); dir != "" {
		resolved, err1 := filepath.Abs(tokenHomeResolver())
		def, err2 := filepath.Abs(defaultTokenHome())
		if err1 != nil || err2 != nil {
			return false
		}
		return filepath.Clean(resolved) != filepath.Clean(def)
	}
	return false
}

// hubTestSandboxed reports whether the calling test has explicitly declared
// that it has sandboxed the hub environment (e.g. by calling scrubHubEnv and
// setting test values). NewClient refuses to connect to a non-localhost hub
// under `go test` unless this flag is set, preventing accidental leakage of
// status updates to a real hub when tests run inside an agent container.
var hubTestSandboxed bool

// SetHubTestSandboxed marks the current test as having properly sandboxed the
// hub environment. Call this in tests that deliberately set non-localhost hub
// URLs (e.g. for verifying URL preference logic). Returns a cleanup function.
func SetHubTestSandboxed() func() {
	orig := hubTestSandboxed
	hubTestSandboxed = true
	return func() { hubTestSandboxed = orig }
}

// tokenHomeOverridden reports whether SetTokenHome has installed a test
// override. WriteTokenFile refuses to write under `go test` unless this is set,
// so a test that forgets SetTokenHome can never clobber a live
// ~/.scion/scion-token (as happened when the suite was run inside an agent
// container, where resolveTokenHome finds the real scion user).
var tokenHomeOverridden bool

// SetTokenHome overrides the token home directory for testing.
// Returns a cleanup function that restores the original resolver and token
// store configuration.
func SetTokenHome(dir string) func() {
	orig := tokenHomeResolver
	origOverridden := tokenHomeOverridden
	tokenStoreMu.Lock()
	origMode := tokenStoreMode
	origRuntimePath := runtimeTokenPath
	origRuntimeBase := runtimeTokenBase
	origMem := memoryToken
	origMemTransport := memoryTransportToken
	origRuntimeOverridden := runtimeStoreOverridden
	tokenStoreMu.Unlock()

	tokenHomeResolver = func() string { return dir }
	tokenHomeOverridden = true
	return func() {
		tokenHomeResolver = orig
		tokenHomeOverridden = origOverridden
		tokenStoreMu.Lock()
		tokenStoreMode = origMode
		runtimeTokenPath = origRuntimePath
		runtimeTokenBase = origRuntimeBase
		memoryToken = origMem
		memoryTransportToken = origMemTransport
		runtimeStoreOverridden = origRuntimeOverridden
		tokenStoreMu.Unlock()
	}
}

// TokenHomeIsolated reports whether the token home is safe to write under
// `go test`: outside tests always, and in a test only after SetTokenHome or
// when SCION_TOKEN_HOME points away from the default token home.
// Code that creates files next to the token file (for example the
// delegation socket) checks it, so a test never touches a live agent's
// ~/.scion.
func TokenHomeIsolated() bool {
	return !testing.Testing() || isTokenHomeIsolated()
}

// TokenFilePath returns the path to the active agent token file.
// In default TokenStoreHome mode it resolves to <scion home>/.scion/scion-token.
// In TokenStoreRuntimeFile mode it resolves to the configured runtime path
// (e.g. /run/sciontool/auth/scion-token). In TokenStoreMemory mode it returns "".
func TokenFilePath() string {
	mode, rPath, _ := snapshotTokenStore()
	switch mode {
	case TokenStoreRuntimeFile:
		return rPath
	case TokenStoreMemory:
		return ""
	default:
		return filepath.Join(tokenHomeResolver(), ".scion", TokenFile)
	}
}

// tokenFileMode is the mode the agent token file is created with.
const tokenFileMode = 0600

// WriteTokenFile writes the agent token to the active token store. Called
// by sciontool init to seed the initial value and by the refresh loop to
// persist updated tokens. In TokenStoreMemory mode it updates the in-memory
// store and writes nothing to disk. In TokenStoreRuntimeFile mode it writes
// to the runtime path (dir 0700, file 0600, atomic temp+rename). When uid > 0,
// the final file is chowned to uid:gid via WriteFileNoFollowChown — an fchown
// on the open file descriptor, before the rename. uid <= 0 leaves ownership as
// the writing process.
func WriteTokenFile(token string, uid, gid int) error {
	mode, rPath, _ := snapshotTokenStore()
	switch mode {
	case TokenStoreMemory:
		setMemoryToken(token)
		return nil
	case TokenStoreRuntimeFile:
		checkRuntimeStoreTestGuard(rPath, "WriteTokenFile")
		if err := ensureRuntimeTokenDir(rPath); err != nil {
			return fmt.Errorf("failed to prepare runtime token directory: %w", err)
		}
		// Force owner 0:0 inside the runtime store regardless of caller uid/gid
		// so no caller can ever chown the isolated runtime token to a workload UID.
		if err := WriteFileNoFollowChown(rPath, []byte(token), tokenFileMode, 0, 0); err != nil {
			return fmt.Errorf("failed to write runtime token file: %w", err)
		}
		return nil
	}

	// Guardrail: under `go test`, refuse to write the real token file unless a
	// test has explicitly isolated it via SetTokenHome. resolveTokenHome
	// resolves to the live scion user's home inside agent containers, so a test
	// that forgets to isolate would silently overwrite a running agent's token
	// (seen in the wild: a refresh test persisted the literal "refreshed-token",
	// 401-ing the agent). Fail loudly instead of corrupting live state.
	if testing.Testing() && !isTokenHomeIsolated() {
		panic("scion/hub: WriteTokenFile called during a test without SetTokenHome() or SCION_TOKEN_HOME; " +
			"call SetTokenHome(t.TempDir()) or set SCION_TOKEN_HOME so tests never overwrite the real ~/.scion/scion-token")
	}

	path := TokenFilePath()
	dir := filepath.Dir(path)

	// dirfd.EnsureDirNoFollow, not os.MkdirAll: this can run as root
	// (sciontool init, before privilege drop) against ".scion" under the
	// scion user's home, which the workload owns and can replace with a
	// symlink — see WriteGitHubTokenFile's identical reasoning. dir's own
	// parent (the home directory itself) always already exists here, so
	// EnsureDirNoFollow's single-leaf-only creation is not a capability
	// loss versus os.MkdirAll's full recursive create.
	d, err := dirfd.EnsureDirNoFollow(dir, 0700)
	if err != nil {
		return fmt.Errorf("failed to create token file directory: %w", err)
	}
	_ = d.Close()

	if err := WriteFileNoFollowChown(path, []byte(token), tokenFileMode, uid, gid); err != nil {
		return fmt.Errorf("failed to write token file: %w", err)
	}
	return nil
}

// TransportTokenFilePath returns the path of the active transport token file,
// a sibling of the active agent credential file. In default TokenStoreHome
// mode it resolves to <scion home>/.scion/transport-token; in
// TokenStoreRuntimeFile mode it resolves to <runtime dir>/transport-token
// (e.g. /run/sciontool/auth/transport-token); in TokenStoreMemory mode it returns "".
func TransportTokenFilePath() string {
	mode, rPath, _ := snapshotTokenStore()
	switch mode {
	case TokenStoreRuntimeFile:
		return filepath.Join(filepath.Dir(rPath), transportauth.TransportTokenFileName)
	case TokenStoreMemory:
		return ""
	default:
		return filepath.Join(tokenHomeResolver(), ".scion", transportauth.TransportTokenFileName)
	}
}

// NewTransportTokenFileSource returns a file-backed transport source on
// TransportTokenFilePath() that reads with the same guarded, no-follow
// reader as the agent token file. In TokenStoreMemory mode it seeds the
// source's in-memory bootstrap value from the memory transport store and
// reads nothing from disk.
func NewTransportTokenFileSource() *transportauth.FileSource {
	src := transportauth.NewFileSource(TransportTokenFilePath(), ReadTransportTokenFileGuarded)
	if CurrentTokenStoreMode() == TokenStoreMemory {
		if memTok := getMemoryTransportToken(); memTok != "" {
			src.SetBootstrap(memTok)
		}
	}
	return src
}

// WriteTransportTokenFile persists the hub-provided transport token to the
// active transport token store. In TokenStoreMemory mode it stores the value
// in memory only and writes nothing to disk. In TokenStoreRuntimeFile mode it
// writes to the runtime path (dir 0700, file 0600, atomic temp+rename).
// uid <= 0 skips the chown.
func WriteTransportTokenFile(token string, uid, gid int) error {
	mode, _, _ := snapshotTokenStore()
	switch mode {
	case TokenStoreMemory:
		setMemoryTransportToken(token)
		return nil
	case TokenStoreRuntimeFile:
		path := TransportTokenFilePath()
		checkRuntimeStoreTestGuard(path, "WriteTransportTokenFile")
		if err := ensureRuntimeTokenDir(path); err != nil {
			return fmt.Errorf("failed to prepare runtime transport token directory: %w", err)
		}
		// Force owner 0:0 inside the runtime store regardless of caller uid/gid.
		if err := WriteFileNoFollowChown(path, []byte(token), tokenFileMode, 0, 0); err != nil {
			return fmt.Errorf("failed to write runtime transport token file: %w", err)
		}
		return nil
	}

	if testing.Testing() && !isTokenHomeIsolated() {
		panic("scion/hub: WriteTransportTokenFile called during a test without SetTokenHome() or SCION_TOKEN_HOME; " +
			"call SetTokenHome(t.TempDir()) or set SCION_TOKEN_HOME so tests never overwrite the real ~/.scion/transport-token")
	}

	path := TransportTokenFilePath()
	d, err := dirfd.EnsureDirNoFollow(filepath.Dir(path), 0700)
	if err != nil {
		return fmt.Errorf("failed to create transport token file directory: %w", err)
	}
	_ = d.Close()

	if err := WriteFileNoFollowChown(path, []byte(token), tokenFileMode, uid, gid); err != nil {
		return fmt.Errorf("failed to write transport token file: %w", err)
	}
	return nil
}

// SeedTransportTokenFile writes the injected bootstrap transport token to
// the active transport token store unless it already holds a token that
// expires later (for example after an in-place container restart, where
// the bootstrap value is older than the last refresh). Returns the path
// ("" in TokenStoreMemory mode).
func SeedTransportTokenFile(token string, uid, gid int) (string, error) {
	path := TransportTokenFilePath()
	if existing, err := ReadTransportTokenFileGuarded(path); err == nil {
		existing = strings.TrimSpace(existing)
		if existing != "" {
			fileExp, ferr := transportauth.ParseTokenExpiry(existing)
			envExp, eerr := transportauth.ParseTokenExpiry(token)
			if ferr == nil && eerr == nil && fileExp.After(envExp) {
				return path, nil
			}
		}
	}
	return path, WriteTransportTokenFile(token, uid, gid)
}

// AdoptTransportTokenFile re-reads the transport token file after it was
// written from outside this process (reset-auth writes it through the
// broker), rewrites it so its mode and ownership are 0600 and uid:gid
// (uid <= 0 skips the chown), and hands the value to this client's
// transport source. In isolated token-store mode it takes and unconditionally
// unlinks the handoff file (<scion home>/.scion/transport-token), never
// restores an unparseable candidate back to the handoff path, and persists an
// adopted token only to the runtime store (/run/sciontool/auth/transport-token or
// memory) with uid=gid=0. It returns false, with no error, when there is no
// transport token file or the client does not use a hub-provided transport
// token. A value whose expiry cannot be parsed is not adopted: the current
// credential is kept, and an error is returned.
func (c *Client) AdoptTransportTokenFile(uid, gid int) (bool, error) {
	if !c.hasHubProvidedTransport() {
		return false, nil
	}
	isolated := IsIsolatedTokenStore()
	var (
		tok string
		err error
	)
	if isolated {
		tok, err = TakeHandoffTransportToken()
	} else {
		tok, err = ReadTransportTokenFileGuarded(TransportTokenFilePath())
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return false, nil
	}
	if isolated {
		uid, gid = 0, 0
	}
	expiry, err := transportauth.ParseTokenExpiry(tok)
	if err != nil {
		// Not a usable credential: keep the current one in memory. In
		// non-isolated mode restore the shared file so other processes keep
		// using it; in isolated mode the handoff file is already unlinked and
		// the runtime store is untouched.
		if !isolated {
			c.restoreTransportTokenFile(uid, gid)
		}
		st := TransportRefreshStatus{
			At:      time.Now().UTC(),
			Outcome: TransportRefreshOutcomeFailed,
			Error:   transportResetUnparseableMessage,
		}
		if werr := WriteTransportRefreshStatus(st, uid, gid); werr != nil {
			log.Error("Failed to record transport refresh status: %v", werr)
		}
		// Fixed message: the parse error can quote parts of the value.
		return false, errors.New(transportResetUnparseableMessage)
	}
	if err := WriteTransportTokenFile(tok, uid, gid); err != nil {
		return false, err
	}
	c.noteTransportFile(tok)
	c.oidcSource.SetToken(tok, expiry)
	// Record the reset so doctor does not keep showing an earlier failed
	// refresh next to the freshly installed credential.
	st := TransportRefreshStatus{At: time.Now().UTC(), Outcome: TransportRefreshOutcomeReset}
	if err := WriteTransportRefreshStatus(st, uid, gid); err != nil {
		log.Error("Failed to record transport refresh status: %v", err)
	}
	return true, nil
}

// transportResetUnparseableMessage is recorded when reset-auth delivers a
// transport token whose expiry cannot be parsed.
const transportResetUnparseableMessage = "reset-auth delivered a transport token that could not be parsed; kept the current one"

// restoreTransportTokenFile rewrites the transport token file with the
// credential this client currently uses, when that credential parses. The
// source gives an unparseable file value zero expiry, so a valid in-memory
// or bootstrap value is what Token returns here. A client in proxy mode
// that started without a transport token may have no valid credential to
// restore; the unparseable file is then removed, so other processes do not
// pick it up.
func (c *Client) restoreTransportTokenFile(uid, gid int) {
	cur, err := c.oidcSource.Token()
	if err != nil || cur == "" {
		return
	}
	if _, err := transportauth.ParseTokenExpiry(cur); err != nil {
		if c.oidcLate {
			if _, rerr := removeFileNoFollow(TransportTokenFilePath()); rerr != nil {
				log.Error("Failed to remove unusable transport token file: %v", rerr)
			}
		}
		return
	}
	if err := WriteTransportTokenFile(cur, uid, gid); err != nil {
		log.Error("Failed to restore transport token file: %v", err)
		return
	}
	c.noteTransportFile(cur)
}

// RemoveTransportTokenFile removes the active transport token file and its
// refresh status file, resolving parent directories without following
// symlinks. In TokenStoreMemory mode it clears the in-memory transport token.
// A missing file is not an error. It returns true if a file was removed.
func RemoveTransportTokenFile() (bool, error) {
	mode, _, _ := snapshotTokenStore()
	switch mode {
	case TokenStoreMemory:
		had := getMemoryTransportToken() != ""
		setMemoryTransportToken("")
		return had, nil
	case TokenStoreRuntimeFile:
		checkRuntimeStoreTestGuard(TransportTokenFilePath(), "RemoveTransportTokenFile")
	default:
		if testing.Testing() && !isTokenHomeIsolated() {
			panic("scion/hub: RemoveTransportTokenFile called during a test without SetTokenHome() or SCION_TOKEN_HOME")
		}
	}
	removed, err := removeFileNoFollow(TransportTokenFilePath())
	if err != nil {
		return removed, err
	}
	if statusPath := TransportRefreshStatusPath(); statusPath != "" {
		if _, err := removeFileNoFollow(statusPath); err != nil {
			return removed, fmt.Errorf("failed to remove transport refresh status: %w", err)
		}
	}
	return removed, nil
}

// removeFileNoFollow unlinks the leaf of path (never a symlink target),
// resolving parent directories without following symlinks. A missing file
// is not an error; it returns true if a file was removed.
func removeFileNoFollow(path string) (bool, error) {
	dirFd, leaf, err := dirfd.OpenParentNoFollow(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = dirfd.Close(dirFd) }()
	if err := dirfd.UnlinkAt(dirFd, leaf); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Transport refresh outcomes recorded in TransportRefreshStatus.
const (
	// TransportRefreshOutcomeRefreshed: the refresh delivered a transport token.
	TransportRefreshOutcomeRefreshed = "refreshed"
	// TransportRefreshOutcomeFailed: the hub reported it could not mint one.
	TransportRefreshOutcomeFailed = "failed"
	// TransportRefreshOutcomeAbsent: no transport token and no reason given
	// (for example the hub has no transport minter configured).
	TransportRefreshOutcomeAbsent = "absent"
	// TransportRefreshOutcomeReset: reset-auth installed a fresh transport
	// token (recorded by init when it adopts the file).
	TransportRefreshOutcomeReset = "reset"
)

// transportRefreshStatusFileName is written next to the transport token
// file. It never contains token values.
const transportRefreshStatusFileName = transportauth.TransportTokenFileName + ".status"

// TransportRefreshStatus is the outcome of the most recent token refresh
// for the transport layer, persisted for sciontool doctor.
type TransportRefreshStatus struct {
	At      time.Time `json:"at"`
	Outcome string    `json:"outcome"`
	Error   string    `json:"error,omitempty"`
}

// TransportRefreshStatusPath returns the path of the transport refresh
// status file ("" in TokenStoreMemory mode).
func TransportRefreshStatusPath() string {
	mode, rPath, _ := snapshotTokenStore()
	switch mode {
	case TokenStoreRuntimeFile:
		return filepath.Join(filepath.Dir(rPath), transportRefreshStatusFileName)
	case TokenStoreMemory:
		return ""
	default:
		return filepath.Join(tokenHomeResolver(), ".scion", transportRefreshStatusFileName)
	}
}

// WriteTransportRefreshStatus persists st to the transport refresh status
// file (mode 0600, chowned to uid:gid when uid > 0). In TokenStoreMemory mode
// nothing is written to disk.
func WriteTransportRefreshStatus(st TransportRefreshStatus, uid, gid int) error {
	mode, _, _ := snapshotTokenStore()
	if mode == TokenStoreMemory {
		return nil
	}
	path := TransportRefreshStatusPath()
	if mode == TokenStoreRuntimeFile {
		checkRuntimeStoreTestGuard(path, "WriteTransportRefreshStatus")
		uid, gid = 0, 0
	} else if testing.Testing() && !isTokenHomeIsolated() {
		panic("scion/hub: WriteTransportRefreshStatus called during a test without SetTokenHome() or SCION_TOKEN_HOME")
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	d, err := dirfd.EnsureDirNoFollow(filepath.Dir(path), 0700)
	if err != nil {
		return fmt.Errorf("failed to create transport status directory: %w", err)
	}
	_ = d.Close()
	return WriteFileNoFollowChown(path, data, tokenFileMode, uid, gid)
}

// ReadTransportRefreshStatus reads the transport refresh status file.
// ok is false when the file does not exist or cannot be parsed.
func ReadTransportRefreshStatus() (TransportRefreshStatus, bool) {
	var st TransportRefreshStatus
	path := TransportRefreshStatusPath()
	if path == "" {
		return st, false
	}
	data, err := readTokenFileGuarded(path)
	if err != nil {
		return st, false
	}
	if err := json.Unmarshal([]byte(data), &st); err != nil {
		return st, false
	}
	return st, true
}

// ReadTransportTokenFileGuarded reads the transport token file through the
// same symlink-safe, single-link-regular-file guard ReadTokenFile uses,
// since sciontool init (root) reads it from a directory the workload owns.
// It is a transportauth.FileReadFunc; pass it to
// transportauth.FromEnvWithReader from processes that may run as root.
//
// In TokenStoreMemory mode when path is "", it returns the in-memory transport
// token (or fs.ErrNotExist when unset).
//
// Under go test without SetTokenHome it refuses to read the default path,
// because the token home resolves to the real agent user's home (not
// $HOME) and tests must never pick up a live transport token.
func ReadTransportTokenFileGuarded(path string) (string, error) {
	if path == "" && CurrentTokenStoreMode() == TokenStoreMemory {
		tok := getMemoryTransportToken()
		if tok == "" {
			return "", fs.ErrNotExist
		}
		return tok, nil
	}
	if testing.Testing() && !isTokenHomeIsolated() && path == HandoffTransportTokenFilePath() {
		return "", fmt.Errorf("scion/hub: refusing to read %s during a test without SetTokenHome() or SCION_TOKEN_HOME", path)
	}
	return readTokenFileGuarded(path)
}

// tokenFileMaxBytes bounds readTokenFileGuarded's read: the agent token is
// a compact JWT-style string, so anything longer already isn't a token
// this process (or the host-side agent manager) wrote. A longer file is
// refused, not truncated.
const tokenFileMaxBytes = 8192

// warnTokenFile reports a token file that exists but was refused (for
// example because it exceeds tokenFileMaxBytes), so a refusal is visible
// rather than a silent empty token. A package var so tests can observe it.
var warnTokenFile = log.Warn

// ReadTokenFile reads the agent token from the canonical token file.
// Returns empty string if the file doesn't exist or can't be read; a file
// that exceeds the size limit is also refused, with a warning.
//
// This runs inside sciontool init, which is root for its whole life, so
// the read goes through the same symlink-safe path WriteFileNoFollowChown
// and ChownTokenFile use: a workload that owns $HOME/.scion can otherwise
// swap scion-token for a symlink to any root-readable file (or a hardlink
// to one) and have root read that file's contents back and forward them to
// the Hub as if they were the agent's bearer token.
func ReadTokenFile() string {
	mode, _, memTok := snapshotTokenStore()
	if mode == TokenStoreMemory {
		return memTok
	}
	token, err := readTokenFileGuarded(TokenFilePath())
	if err != nil {
		if errors.Is(err, dirfd.ErrTooLarge) {
			// err already names the path.
			warnTokenFile("Ignoring token file: %v", err)
		}
		return ""
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	return token
}

// ReadTokenFileUnder reads an agent token file at base/rel, for a caller
// (the scion CLI) that resolves the file from its own home directory
// rather than from TokenFilePath. base is trusted and opened normally, so
// a home directory reached through a linked prefix still works; every
// component of rel is opened without following a symbolic link. The file
// itself gets exactly the checks ReadTokenFile applies (single-link regular
// file, size limit, and the optional owner check), through the same
// implementation.
//
// It returns the trimmed token, or an error: fs.ErrNotExist (wrapped) when
// the file or a directory on the way to it does not exist, and
// dirfd.ErrTooLarge or dirfd.ErrNotSingleLinkRegular (wrapped) when the
// file is refused.
func ReadTokenFileUnder(base, rel string) (string, error) {
	dirFd, leaf, err := dirfd.OpenParentNoFollowUnder(base, rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = dirfd.Close(dirFd) }()
	token, err := readTokenAt(dirFd, leaf, filepath.Join(base, rel))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(token), nil
}

// readTokenFileGuarded resolves path through the dirfd parent-directory
// chain (so a symlink at any intermediate component, not just the leaf, is
// refused) and refuses to read anything but a single-link regular file — a
// hardlink to some unrelated file (Nlink>1) is refused instead of read.
// This check always applies, on every runtime.
//
// When EnforceTokenFileOwnerChecks(true) has been called (substrate only —
// see its doc comment), it additionally requires the owner to be root or
// the containing directory's own owner, the only two legitimate states for
// the token file: the host-side agent manager writes it before the
// container starts (commonly as root or whatever uid the host process runs
// as), and WriteTokenFile/ChownTokenFile hand it to the scion user
// afterwards. O_NONBLOCK keeps a FIFO planted at the path from blocking
// the open.
func readTokenFileGuarded(path string) (string, error) {
	dirFd, leaf, err := dirfd.OpenParentNoFollow(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = dirfd.Close(dirFd) }()
	return readTokenAt(dirFd, leaf, path)
}

// selfMessageRequest is the payload for delivering a message to the current agent
// via the hub's inbound agent message endpoint (POST /api/v1/agents/{id}/message).
type selfMessageRequest struct {
	StructuredMessage *messages.StructuredMessage `json:"structured_message"`
}

// SendSelfMessage delivers a structured message into the current agent's own
// harness input via the hub's inbound message endpoint.
// No retries — this is a best-effort fire-and-forget call.
func (c *Client) SendSelfMessage(ctx context.Context, msg *messages.StructuredMessage) error {
	if !c.IsConfigured() {
		return fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/message",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID)

	payload := selfMessageRequest{StructuredMessage: msg}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal self message: %w", err)
	}

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return fmt.Errorf("failed to send self message: %w", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	}
	return nil
}

// StartHeartbeat starts a background goroutine that periodically sends heartbeats to the Hub.
// The heartbeat loop runs until the context is cancelled.
// Returns a channel that will be closed when the heartbeat loop exits.
func (c *Client) StartHeartbeat(ctx context.Context, config *HeartbeatConfig) <-chan struct{} {
	done := make(chan struct{})

	// Apply defaults
	interval := DefaultHeartbeatInterval
	timeout := DefaultHeartbeatTimeout
	var onError func(error)
	var onSuccess func()
	var liveWork func() *liveness.LiveWork

	if config != nil {
		if config.Interval > 0 {
			interval = config.Interval
		}
		if config.Timeout > 0 {
			timeout = config.Timeout
		}
		onError = config.OnError
		onSuccess = config.OnSuccess
		liveWork = config.LiveWork
	}

	go func() {
		defer close(done)

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				var lw *liveness.LiveWork
				if liveWork != nil {
					lw = liveWork()
				}
				heartbeatCtx, cancel := context.WithTimeout(ctx, timeout)
				if err := c.heartbeat(heartbeatCtx, lw); err != nil {
					if onError != nil {
						onError(err)
					}
				} else if onSuccess != nil {
					onSuccess()
				}
				cancel()
			}
		}
	}()

	return done
}

// GCPAccessTokenResponse is the Hub's response for a GCP access token request.
type GCPAccessTokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
	TokenType   string `json:"token_type"`
}

// FetchGCPToken obtains a GCP access token from the Hub's /api/v1/agent/gcp-token
// endpoint. Uses the hub client's OIDC transport and X-Scion-Agent-Token auth.
func (c *Client) FetchGCPToken(ctx context.Context, scopes []string) (*GCPAccessTokenResponse, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agent/gcp-token",
		strings.TrimSuffix(c.hubURL, "/"))

	body, _ := json.Marshal(map[string][]string{
		"scopes": scopes,
	})

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("hub request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(respBody),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	var token GCPAccessTokenResponse
	if err := json.Unmarshal(respBody, &token); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}

	return &token, nil
}

// FetchGCPIdentityToken obtains a GCP identity token from the Hub's
// /api/v1/agent/gcp-identity-token endpoint.
func (c *Client) FetchGCPIdentityToken(ctx context.Context, audience string) (string, error) {
	if !c.IsConfigured() {
		return "", fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agent/gcp-identity-token",
		strings.TrimSuffix(c.hubURL, "/"))

	body, _ := json.Marshal(map[string]string{
		"audience": audience,
	})

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return "", fmt.Errorf("hub request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(respBody),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	var result struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("parse response: %w", err)
	}

	return result.Token, nil
}

// IdentityTokenResponse is the Hub's response for an OIDC identity token request.
type IdentityTokenResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// RequestIdentityToken requests an OIDC identity token for the given audience.
// The token is a short-lived RS256-signed JWT that can be used to authenticate
// to external systems supporting OIDC/JWT verification (Vault, GCP WIF, AWS
// IRSA, A2A bridges, etc.).
func (c *Client) RequestIdentityToken(ctx context.Context, audience string) (*IdentityTokenResponse, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agent/identity-token",
		strings.TrimSuffix(c.hubURL, "/"))

	body, _ := json.Marshal(map[string]string{
		"audience": audience,
	})

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("hub request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hub returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result IdentityTokenResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}

	return &result, nil
}

// AgentSelf is the subset of Hub agent fields returned by GetSelf.
// It covers the Tier 2 fields needed by `scion whoami --full`, plus the
// creator attribution the Stop hook uses to address assistant replies.
type AgentSelf struct {
	Phase       string            `json:"phase,omitempty"`
	Activity    string            `json:"activity,omitempty"`
	Image       string            `json:"image,omitempty"`
	Generation  int               `json:"generation,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Ancestry    []string          `json:"ancestry,omitempty"`
	TaskSummary string            `json:"taskSummary,omitempty"`
	// MessageMode is the agent's effective message mode (none, owner,
	// direct, tree, project, hub) as stored on the Hub.
	MessageMode string `json:"messageMode,omitempty"`
	// CreatedBy is the ID of the principal (user or agent) that created
	// this agent.
	CreatedBy string `json:"createdBy,omitempty"`
	// WithheldScopes lists ceiling-optional role scopes that the agent's role
	// grants but its delegation chain ceiling currently withholds from minted
	// tokens.
	WithheldScopes []string `json:"withheldScopes,omitempty"`
	// AppliedConfig carries the subset of appliedConfig fields used as
	// fallbacks when top-level fields are absent.
	AppliedConfig *AgentSelfAppliedConfig `json:"appliedConfig,omitempty"`
}

// AgentSelfAppliedConfig is the subset of appliedConfig fields decoded by GetSelf.
type AgentSelfAppliedConfig struct {
	Image string `json:"image,omitempty"`
}

// GetSelf fetches the current agent's metadata from the Hub API.
// It calls GET /api/v1/agents/{agentID} and decodes only the fields
// in AgentSelf. Returns an error if the Hub is
// unreachable or returns a non-2xx status.
func (c *Client) GetSelf(ctx context.Context) (*AgentSelf, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s",
		strings.TrimSuffix(c.hubURL, "/"), c.agentID)

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	}

	var result AgentSelf
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	return &result, nil
}

// GetExperiments fetches the hub's experiment map, read live from GET
// /api/v1/experiments: every registered web-layer experiment and whether it
// is on now (this includes server-checked ones such as web.decisions). It
// returns the enabled names, sorted. Unlike SCION_HUB_EXPERIMENTS, which is
// fixed at start and lists only the experiments dispatched to the agent,
// the answer is current (ptone/scion#4573).
func (c *Client) GetExperiments(ctx context.Context) ([]string, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured")
	}

	endpoint := strings.TrimSuffix(c.hubURL, "/") + "/api/v1/experiments"

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	}

	var result struct {
		Experiments map[string]bool `json:"experiments"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}
	enabled := []string{}
	for name, on := range result.Experiments {
		if on {
			enabled = append(enabled, name)
		}
	}
	sort.Strings(enabled)
	return enabled, nil
}

// --- Agent secret fetch (P2d, #127) ---

// Per-key status constants returned by POST /api/v1/agent/secrets.
// These are the wire values; the client defines its own constants to
// decouple from pkg/hub. The contract fixture at
// pkg/sciontool/hub/testdata/agent_secret_fetch_response.json pins both sides.
const (
	SecretStatusOK              = "ok"
	SecretStatusUnavailable     = "entitled_but_unavailable"
	SecretStatusAccessWithdrawn = "access_withdrawn"
	SecretStatusNotFound        = "not_found"
)

// SecretFetchRequest is the client-side request body for POST /api/v1/agent/secrets.
type SecretFetchRequest struct {
	Keys []string `json:"keys"`
}

// SecretFetchResponse is the client-side response body from POST /api/v1/agent/secrets.
type SecretFetchResponse struct {
	Secrets []SecretFetchResult `json:"secrets"`
}

// SecretFetchResult is the per-key result in a secret fetch response.
type SecretFetchResult struct {
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// FetchSecrets calls POST /api/v1/agent/secrets to retrieve secret values
// by key name. Returns per-key results with distinct statuses; the caller
// must inspect each result's Status field. Non-ok statuses are not errors
// at the HTTP level — they arrive as 200 with per-key status information.
//
// HTTP-level errors (403 for pre-existing tokens, 500 for backend failures)
// are returned as Go errors.
func (c *Client) FetchSecrets(ctx context.Context, keys []string) (*SecretFetchResponse, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("hub client not configured")
	}

	endpoint := fmt.Sprintf("%s/api/v1/agent/secrets",
		strings.TrimSuffix(c.hubURL, "/"))

	body, err := json.Marshal(SecretFetchRequest{Keys: keys})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("hub request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hub returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result SecretFetchResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}

	return &result, nil
}

// ErrHubInfoUnsupported is returned by GetHubID when the Hub responds with
// HTTP 404 to GET /api/v1/agent/hub, indicating an older Hub that does not
// serve hub metadata on the agent-scoped API yet.
var ErrHubInfoUnsupported = errors.New("hub does not support GET /api/v1/agent/hub")

// GetHubID fetches the Hub's identifier (hub_id) from the agent-scoped
// GET /api/v1/agent/hub endpoint using the agent's credential.
// Returns an error wrapping ErrHubInfoUnsupported only when the Hub responds
// with HTTP 404.
func (c *Client) GetHubID(ctx context.Context) (string, error) {
	if !c.IsConfigured() {
		return "", fmt.Errorf("hub client not configured")
	}

	endpoint := strings.TrimSuffix(c.hubURL, "/") + "/api/v1/agent/hub"

	c.tokenMu.RLock()
	currentToken := c.token
	c.tokenMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	c.setAgentAuth(req.Header, currentToken)

	resp, err := c.do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("hub returned 404: %w", ErrHubInfoUnsupported)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("hub returned error %d: %s", resp.StatusCode, string(respBody))
	}

	var result struct {
		HubID string `json:"hub_id"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}
	id := strings.TrimSpace(result.HubID)
	if id == "" {
		return "", fmt.Errorf("hub /api/v1/agent/hub response does not report hub_id")
	}
	return id, nil
}
