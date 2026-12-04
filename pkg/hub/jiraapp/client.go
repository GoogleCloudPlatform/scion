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

package jiraapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
)

// Access levels and OAuth scope constants (§3.6.1).
const (
	// AccessLevelRead narrows minted tokens to ReadScopes.
	AccessLevelRead = "read"

	// AccessLevelReadWrite mints an unscoped token carrying all scopes granted
	// to the ASA's OAuth credential.
	AccessLevelReadWrite = "read_write"

	// AccessLevelRegistration is an alias for an unscoped mint used during ASA
	// registration and verification to inspect the credential's full granted_scopes.
	AccessLevelRegistration = ""

	// ReadScopes is the fixed OAuth scope string requested for AccessLevelRead (§3.6.1).
	ReadScopes = "read:jira-work read:jira-user"

	// WriteScopeRequired is the OAuth scope required on an ASA's granted_scopes
	// to allow read_write project assignments (§3.3).
	WriteScopeRequired = "write:jira-work"

	defaultHTTPTimeout    = 10 * time.Second
	defaultMCPTimeout     = 5 * time.Second
	maxResponseBodyBytes  = 256 * 1024
	maxRedirects          = 3
	mcpProtocolVersion    = "2025-03-26"
	defaultTokenExpirySec = 3600
)

// Endpoints holds the Atlassian endpoint URLs for Client. Empty fields fall
// back to opsettings defaults (https://auth.atlassian.com,
// https://api.atlassian.com, https://mcp.atlassian.com/v2/mcp).
type Endpoints struct {
	AuthURL    string
	APIBaseURL string
	MCPURL     string
}

func (e Endpoints) withDefaults() Endpoints {
	resolved := (opsettings.JiraSettings{
		AuthURL:    e.AuthURL,
		APIBaseURL: e.APIBaseURL,
		MCPURL:     e.MCPURL,
	}).WithDefaults()
	return Endpoints{
		AuthURL:    strings.TrimRight(resolved.AuthURL, "/"),
		APIBaseURL: strings.TrimRight(resolved.APIBaseURL, "/"),
		MCPURL:     strings.TrimRight(resolved.MCPURL, "/"),
	}
}

// MintedToken is the result of POST {auth_url}/oauth/token.
// Token must remain in memory only and never be logged.
type MintedToken struct {
	AccessToken   string
	ExpiresAt     time.Time
	GrantedScopes []string
}

// Myself is the Atlassian service account identity returned by
// GET {api_base_url}/ex/jira/{cloud_id}/rest/api/3/myself.
type Myself struct {
	AccountID   string
	DisplayName string
	AccountType string
	Active      bool
}

// JiraProject is the Jira project metadata returned by
// GET {api_base_url}/ex/jira/{cloud_id}/rest/api/3/project/{keyOrId}.
type JiraProject struct {
	ID   string // numeric, stable across key renames
	Key  string // display key, e.g. "ENG"
	Name string
}

// MCPProbeResult is the non-blocking result of probing Rovo MCP initialize
// with an ASA API key.
type MCPProbeResult struct {
	OK         bool
	StatusCode int
	ErrorCode  string
	Message    string
}

// ClientConfig configures a Client.
type ClientConfig struct {
	// Endpoints specifies auth_url, api_base_url, and mcp_url. When
	// EndpointsFunc is set, EndpointsFunc is consulted on every request so
	// opsettings updates take effect without restart (§3.2).
	Endpoints     Endpoints
	EndpointsFunc func() Endpoints

	// HTTPClient overrides the production SSRF-safe HTTP client for tests.
	// When nil, NewProductionHTTPClient(ssrfclient.Config{}) is used.
	HTTPClient *http.Client

	// Timeout overrides the per-request HTTP timeout (default 10s).
	Timeout time.Duration

	// Now overrides time.Now for deterministic expiry computation in tests.
	Now func() time.Time

	// AllowNonAtlassianEndpoints disables the production Atlassian-domain host
	// check on auth_url, api_base_url, and mcp_url (A2 sec M1). This must only
	// be enabled via operator-only server configuration or tests — never via
	// the HTTP API or DB operational settings.
	AllowNonAtlassianEndpoints bool
}

// Client talks to Atlassian Cloud auth, Jira REST v3, and Rovo MCP endpoints.
type Client struct {
	endpoints         Endpoints
	endpointsFunc     func() Endpoints
	httpClient        *http.Client
	timeout           time.Duration
	nowFn             func() time.Time
	allowNonAtlassian bool
}

// NewClient creates a new Atlassian Cloud Client.
func NewClient(cfg ClientConfig) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = NewProductionHTTPClient(ssrfclient.Config{}, timeout)
	} else {
		// Copy caller's client so we can enforce a default timeout and
		// Atlassian redirect guard without mutating the caller's struct.
		copied := *httpClient
		if copied.Timeout <= 0 {
			copied.Timeout = timeout
		}
		if copied.CheckRedirect == nil {
			copied.CheckRedirect = CheckAtlassianRedirect
		}
		httpClient = &copied
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Client{
		endpoints:         cfg.Endpoints,
		endpointsFunc:     cfg.EndpointsFunc,
		httpClient:        httpClient,
		timeout:           timeout,
		nowFn:             nowFn,
		allowNonAtlassian: cfg.AllowNonAtlassianEndpoints,
	}
}

// NewProductionHTTPClient constructs the production SSRF-safe HTTP client used
// by Client: it dials through ssrfclient.NewTransport (blocking loopback,
// private, link-local, multicast, unspecified, and env proxies) and enforces
// CheckAtlassianRedirect so redirects to non-Atlassian or non-HTTPS hosts are
// always refused (§3.10.8).
func NewProductionHTTPClient(ssrfCfg ssrfclient.Config, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &http.Client{
		Transport:     ssrfclient.NewTransport(ssrfCfg),
		Timeout:       timeout,
		CheckRedirect: CheckAtlassianRedirect,
	}
}

// IsAtlassianHost reports whether host is an Atlassian Cloud domain
// (atlassian.com, *.atlassian.com, atlassian.net, or *.atlassian.net).
// Rejects leading/empty labels (e.g. ".atlassian.com", "a..atlassian.com").
func IsAtlassianHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.TrimSuffix(h, ".")
	if h == "" || strings.HasPrefix(h, ".") || strings.Contains(h, "..") {
		return false
	}
	return h == "atlassian.com" ||
		strings.HasSuffix(h, ".atlassian.com") ||
		h == "atlassian.net" ||
		strings.HasSuffix(h, ".atlassian.net")
}

// CheckAtlassianRedirect is the production http.Client.CheckRedirect policy:
// it refuses >3 redirects, refuses non-HTTPS schemes, and refuses redirects to
// any non-Atlassian host (§3.10.8).
func CheckAtlassianRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if !strings.EqualFold(req.URL.Scheme, "https") {
		return errors.New("redirect to non-https scheme refused")
	}
	if !IsAtlassianHost(req.URL.Hostname()) {
		return errors.New("redirect to non-Atlassian host refused")
	}
	return nil
}

func (c *Client) resolvedEndpoints() Endpoints {
	if c.endpointsFunc != nil {
		return c.endpointsFunc().withDefaults()
	}
	return c.endpoints.withDefaults()
}

func (c *Client) now() time.Time {
	return c.nowFn().UTC()
}

// checkEndpoint enforces that outbound Atlassian API requests (which carry
// hub-internal ASA secrets or minted bearer tokens) only target HTTPS
// Atlassian Cloud domains with no URL userinfo unless
// AllowNonAtlassianEndpoints is explicitly set via operator-only server config
// or tests.
func (c *Client) checkEndpoint(raw string) error {
	if c.allowNonAtlassian {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil || !IsAtlassianHost(u.Hostname()) {
		return &Error{
			Code:    ErrCodeInvalidConfig,
			Message: "Jira endpoint host must be an Atlassian domain",
		}
	}
	return nil
}

// ScopeForAccessLevel returns the OAuth scope string for accessLevel:
// ReadScopes for AccessLevelRead, "" (unscoped) for AccessLevelReadWrite or
// AccessLevelRegistration.
func ScopeForAccessLevel(accessLevel string) (string, error) {
	switch accessLevel {
	case AccessLevelRead:
		return ReadScopes, nil
	case AccessLevelReadWrite, AccessLevelRegistration:
		return "", nil
	default:
		return "", &Error{
			Code:    ErrCodeInvalidConfig,
			Message: fmt.Sprintf("unsupported Jira access level %q", accessLevel),
		}
	}
}

// MintToken exchanges OAuth 2.0 client_credentials at POST {auth_url}/oauth/token.
// For AccessLevelRead it requests ReadScopes; for AccessLevelReadWrite or
// AccessLevelRegistration ("") it omits scope to obtain all granted scopes.
// Retries 5xx responses once (§3.6.2). Never includes client_secret or the
// returned access token in errors.
func (c *Client) MintToken(ctx context.Context, clientID, clientSecret, accessLevel string) (MintedToken, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" || clientSecret == "" {
		return MintedToken{}, &Error{
			Code:    ErrCodeInvalidConfig,
			Message: "client_id and client_secret are required",
		}
	}
	scope, err := ScopeForAccessLevel(accessLevel)
	if err != nil {
		return MintedToken{}, err
	}

	ep := c.resolvedEndpoints()
	tokenURL := ep.AuthURL + "/oauth/token"
	if err := c.checkEndpoint(tokenURL); err != nil {
		return MintedToken{}, err
	}

	reqPayload := struct {
		GrantType    string `json:"grant_type"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		Scope        string `json:"scope,omitempty"`
	}{
		GrantType:    "client_credentials",
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Scope:        scope,
	}
	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return MintedToken{}, &Error{
			Code:    ErrCodeInvalidConfig,
			Message: "failed to encode OAuth token request",
			Err:     err,
		}
	}

	respStatus, respBody, err := c.doWithSingle5xxRetry(ctx, http.MethodPost, tokenURL, bodyBytes, map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
	})
	if err != nil {
		return MintedToken{}, err
	}

	if respStatus != http.StatusOK {
		return MintedToken{}, classifyTokenError(respStatus, respBody)
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
		Scope       string `json:"scope"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return MintedToken{}, &Error{
			Code:       ErrCodeUpstreamError,
			StatusCode: respStatus,
			Message:    "Atlassian token endpoint returned invalid JSON",
		}
	}
	if parsed.AccessToken == "" {
		return MintedToken{}, &Error{
			Code:       ErrCodeUpstreamError,
			StatusCode: respStatus,
			Message:    "Atlassian token endpoint returned empty access_token",
		}
	}
	expiresIn := parsed.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = defaultTokenExpirySec
	}

	return MintedToken{
		AccessToken:   parsed.AccessToken,
		ExpiresAt:     c.now().Add(time.Duration(expiresIn) * time.Second),
		GrantedScopes: parseSpaceSeparatedScopes(parsed.Scope),
	}, nil
}

// GetMyself calls GET {api_base_url}/ex/jira/{cloud_id}/rest/api/3/myself with
// the given bearer accessToken to resolve the ASA's account_id and display_name.
func (c *Client) GetMyself(ctx context.Context, cloudID, accessToken string) (Myself, error) {
	cloudID = strings.TrimSpace(cloudID)
	if cloudID == "" {
		return Myself{}, &Error{
			Code:    ErrCodeInvalidConfig,
			Message: "cloud_id is required",
		}
	}
	if accessToken == "" {
		return Myself{}, &Error{
			Code:    ErrCodeInvalidConfig,
			Message: "access_token is required",
		}
	}

	ep := c.resolvedEndpoints()
	myselfURL := fmt.Sprintf("%s/ex/jira/%s/rest/api/3/myself", ep.APIBaseURL, url.PathEscape(cloudID))
	if err := c.checkEndpoint(myselfURL); err != nil {
		return Myself{}, err
	}

	respStatus, respBody, err := c.doWithSingle5xxRetry(ctx, http.MethodGet, myselfURL, nil, map[string]string{
		"Authorization": "Bearer " + accessToken,
		"Accept":        "application/json",
	})
	if err != nil {
		return Myself{}, err
	}

	if respStatus == http.StatusUnauthorized || respStatus == http.StatusForbidden {
		return Myself{}, &Error{
			Code:       ErrCodeASAAuthFailed,
			StatusCode: respStatus,
			Message:    fmt.Sprintf("Atlassian /myself rejected credentials (HTTP %d)", respStatus),
		}
	}
	if respStatus != http.StatusOK {
		return Myself{}, &Error{
			Code:       ErrCodeUpstreamError,
			StatusCode: respStatus,
			Message:    fmt.Sprintf("Atlassian /myself returned HTTP %d", respStatus),
		}
	}

	var parsed struct {
		AccountID   string `json:"accountId"`
		DisplayName string `json:"displayName"`
		AccountType string `json:"accountType"`
		Active      bool   `json:"active"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return Myself{}, &Error{
			Code:       ErrCodeUpstreamError,
			StatusCode: respStatus,
			Message:    "Atlassian /myself returned invalid JSON",
		}
	}
	if strings.TrimSpace(parsed.AccountID) == "" {
		return Myself{}, &Error{
			Code:       ErrCodeUpstreamError,
			StatusCode: respStatus,
			Message:    "Atlassian /myself response missing accountId",
		}
	}

	return Myself{
		AccountID:   strings.TrimSpace(parsed.AccountID),
		DisplayName: strings.TrimSpace(parsed.DisplayName),
		AccountType: strings.TrimSpace(parsed.AccountType),
		Active:      parsed.Active,
	}, nil
}

// ValidateJiraProjectKey validates a Jira project key (ASCII letter followed by
// up to 63 ASCII letters, digits, or underscores) and returns the trimmed key.
func ValidateJiraProjectKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if len(key) == 0 || len(key) > 64 {
		return "", &Error{
			Code:    ErrCodeInvalidProjectKey,
			Message: "Jira project key must be 1 to 64 characters",
		}
	}
	for i := 0; i < len(key); i++ {
		ch := key[i]
		isLetter := (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z')
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 {
			if !isLetter {
				return "", &Error{
					Code:    ErrCodeInvalidProjectKey,
					Message: "Jira project key must start with an ASCII letter",
				}
			}
			continue
		}
		if !isLetter && !isDigit && ch != '_' {
			return "", &Error{
				Code:    ErrCodeInvalidProjectKey,
				Message: "Jira project key may contain only ASCII letters, digits, and underscores",
			}
		}
	}
	return key, nil
}

// ValidateJiraProjectKeyOrID validates either a numeric Jira project ID
// (1-32 ASCII digits) or a Jira project key (ValidateJiraProjectKey).
func ValidateJiraProjectKeyOrID(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if len(v) == 0 || len(v) > 64 {
		return "", &Error{
			Code:    ErrCodeInvalidProjectKey,
			Message: "Jira project key or id is required",
		}
	}
	allDigits := len(v) <= 32
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return v, nil
	}
	return ValidateJiraProjectKey(v)
}

// GetProject calls GET {api_base_url}/ex/jira/{cloud_id}/rest/api/3/project/{keyOrId}
// with the given bearer accessToken to prove the ASA can see the Jira project
// and resolve its stable numeric ID and current key (§3.7).
//
// HTTP 403 and 404 map to ErrCodeProjectNotVisible; HTTP 401 maps to
// ErrCodeASAAuthFailed. Never includes accessToken or raw response bodies in
// errors.
func (c *Client) GetProject(ctx context.Context, cloudID, accessToken, keyOrID string) (JiraProject, error) {
	cloudID = strings.TrimSpace(cloudID)
	if cloudID == "" {
		return JiraProject{}, &Error{
			Code:    ErrCodeSiteNotConfigured,
			Message: "cloud_id is required",
		}
	}
	if accessToken == "" {
		return JiraProject{}, &Error{
			Code:    ErrCodeInvalidConfig,
			Message: "access_token is required",
		}
	}
	validated, err := ValidateJiraProjectKeyOrID(keyOrID)
	if err != nil {
		return JiraProject{}, err
	}

	ep := c.resolvedEndpoints()
	projectURL := fmt.Sprintf("%s/ex/jira/%s/rest/api/3/project/%s",
		ep.APIBaseURL, url.PathEscape(cloudID), url.PathEscape(validated))
	if err := c.checkEndpoint(projectURL); err != nil {
		return JiraProject{}, err
	}

	respStatus, respBody, err := c.doWithSingle5xxRetry(ctx, http.MethodGet, projectURL, nil, map[string]string{
		"Authorization": "Bearer " + accessToken,
		"Accept":        "application/json",
	})
	if err != nil {
		return JiraProject{}, err
	}

	switch respStatus {
	case http.StatusOK:
		// parsed below
	case http.StatusNotFound, http.StatusForbidden:
		return JiraProject{}, &Error{
			Code:       ErrCodeProjectNotVisible,
			StatusCode: respStatus,
			Message:    fmt.Sprintf("Jira project %q is not visible to the assigned Atlassian service account", validated),
		}
	case http.StatusUnauthorized:
		return JiraProject{}, &Error{
			Code:       ErrCodeASAAuthFailed,
			StatusCode: respStatus,
			Message:    "Atlassian Jira API rejected the service account bearer token (HTTP 401)",
		}
	default:
		return JiraProject{}, &Error{
			Code:       ErrCodeUpstreamError,
			StatusCode: respStatus,
			Message:    fmt.Sprintf("Atlassian Jira project lookup returned HTTP %d", respStatus),
		}
	}

	var parsed struct {
		ID   string `json:"id"`
		Key  string `json:"key"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return JiraProject{}, &Error{
			Code:       ErrCodeUpstreamError,
			StatusCode: respStatus,
			Message:    "Atlassian Jira project lookup returned invalid JSON",
		}
	}
	id := strings.TrimSpace(parsed.ID)
	key := strings.TrimSpace(parsed.Key)
	if id == "" || key == "" {
		return JiraProject{}, &Error{
			Code:       ErrCodeUpstreamError,
			StatusCode: respStatus,
			Message:    "Atlassian Jira project lookup response missing id or key",
		}
	}

	return JiraProject{
		ID:   id,
		Key:  key,
		Name: strings.TrimSpace(parsed.Name),
	}, nil
}

// ProbeMCP sends a JSON-RPC 2.0 initialize probe to the configured Rovo MCP
// endpoint with Authorization: Bearer <apiKey>. It is non-blocking by design:
// network, timeout, and HTTP errors are returned inside MCPProbeResult rather
// than as a Go error so callers can record mcp_ok without failing ASA
// registration (§3.7, §3.10.7).
func (c *Client) ProbeMCP(ctx context.Context, apiKey string) MCPProbeResult {
	if apiKey == "" {
		return MCPProbeResult{
			OK:        false,
			ErrorCode: ErrCodeInvalidConfig,
			Message:   "MCP API key is required",
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, defaultMCPTimeout)
	defer cancel()

	ep := c.resolvedEndpoints()
	if err := c.checkEndpoint(ep.MCPURL); err != nil {
		return MCPProbeResult{
			OK:        false,
			ErrorCode: ErrCodeInvalidConfig,
			Message:   err.Error(),
		}
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "scion-hub",
				"version": "1.0",
			},
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return MCPProbeResult{
			OK:        false,
			ErrorCode: ErrCodeInvalidConfig,
			Message:   "failed to encode MCP initialize request",
		}
	}

	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, ep.MCPURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return MCPProbeResult{
			OK:        false,
			ErrorCode: ErrCodeInvalidConfig,
			Message:   "failed to construct MCP initialize request",
		}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		je := classifyTransportError(probeCtx, err)
		return MCPProbeResult{
			OK:        false,
			ErrorCode: je.Code,
			Message:   je.Message,
		}
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))

	switch resp.StatusCode {
	case http.StatusOK:
		// If the response is JSON, confirm it does not contain a JSON-RPC error object.
		var rpcResp struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(respBody, &rpcResp) == nil && rpcResp.Error != nil {
			return MCPProbeResult{
				OK:         false,
				StatusCode: resp.StatusCode,
				ErrorCode:  ErrCodeUpstreamError,
				Message:    fmt.Sprintf("Rovo MCP initialize returned JSON-RPC error %d", rpcResp.Error.Code),
			}
		}
		return MCPProbeResult{
			OK:         true,
			StatusCode: resp.StatusCode,
		}
	case http.StatusUnauthorized:
		return MCPProbeResult{
			OK:         false,
			StatusCode: resp.StatusCode,
			ErrorCode:  ErrCodeMCPAuthFailed,
			Message:    "Rovo MCP rejected the API key (HTTP 401); ensure API token authentication is enabled in Atlassian Administration -> Rovo -> Rovo MCP server",
		}
	case http.StatusForbidden:
		return MCPProbeResult{
			OK:         false,
			StatusCode: resp.StatusCode,
			ErrorCode:  ErrCodeMCPForbidden,
			Message:    "Rovo MCP refused access (HTTP 403); check the API key scopes",
		}
	default:
		return MCPProbeResult{
			OK:         false,
			StatusCode: resp.StatusCode,
			ErrorCode:  ErrCodeUpstreamError,
			Message:    fmt.Sprintf("Rovo MCP initialize returned HTTP %d", resp.StatusCode),
		}
	}
}

func (c *Client) doWithSingle5xxRetry(
	ctx context.Context,
	method, targetURL string,
	body []byte,
	headers map[string]string,
) (int, []byte, error) {
	const maxAttempts = 2
	var lastStatus int
	var lastBody []byte

	for attempt := 0; attempt < maxAttempts; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
		var bodyReader io.Reader
		if body != nil {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(reqCtx, method, targetURL, bodyReader)
		if err != nil {
			cancel()
			return 0, nil, &Error{
				Code:    ErrCodeInvalidConfig,
				Message: "failed to construct Atlassian HTTP request",
			}
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			classified := classifyTransportError(reqCtx, err)
			cancel()
			return 0, nil, classified
		}
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			return 0, nil, &Error{
				Code:       ErrCodeNetwork,
				StatusCode: resp.StatusCode,
				Message:    "failed to read Atlassian response body",
			}
		}

		lastStatus = resp.StatusCode
		lastBody = respBody

		if resp.StatusCode >= 500 && resp.StatusCode <= 599 && attempt+1 < maxAttempts {
			continue
		}
		return lastStatus, lastBody, nil
	}

	return lastStatus, lastBody, nil
}

func classifyTokenError(status int, body []byte) *Error {
	var oauthErr struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &oauthErr)
	errCode := strings.ToLower(strings.TrimSpace(oauthErr.Error))

	if errCode == "invalid_scope" {
		return &Error{
			Code:       ErrCodeInvalidScope,
			StatusCode: status,
			Message:    "Atlassian OAuth token endpoint rejected requested scope (invalid_scope)",
		}
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden ||
		(status == http.StatusBadRequest && (errCode == "invalid_client" || errCode == "unauthorized_client" || errCode == "access_denied" || errCode == "invalid_grant")) {
		msg := "Atlassian OAuth token mint failed"
		switch errCode {
		case "invalid_client", "unauthorized_client", "access_denied", "invalid_grant":
			msg = fmt.Sprintf("Atlassian OAuth token mint failed (%s)", errCode)
		}
		return &Error{
			Code:       ErrCodeASAAuthFailed,
			StatusCode: status,
			Message:    msg,
		}
	}

	return &Error{
		Code:       ErrCodeUpstreamError,
		StatusCode: status,
		Message:    fmt.Sprintf("Atlassian OAuth token endpoint returned HTTP %d", status),
	}
}

func classifyTransportError(ctx context.Context, err error) *Error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &Error{
			Code:    ErrCodeTimeout,
			Message: "Atlassian request timed out",
			Err:     context.DeadlineExceeded,
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return &Error{
			Code:    ErrCodeTimeout,
			Message: "Atlassian request canceled",
			Err:     context.Canceled,
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &Error{
			Code:    ErrCodeTimeout,
			Message: "Atlassian request timed out",
			Err:     err,
		}
	}
	if errors.Is(err, ssrfclient.ErrBlockedAddress) {
		return &Error{
			Code:    ErrCodeNetwork,
			Message: "Atlassian request blocked by SSRF protection",
			Err:     ssrfclient.ErrBlockedAddress,
		}
	}
	// Strip *url.Error URL details if needed, keeping only safe transport error
	// category without ever echoing credentials or headers.
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return &Error{
			Code:    ErrCodeNetwork,
			Message: fmt.Sprintf("Atlassian request failed: %v", urlErr.Err),
			Err:     urlErr.Err,
		}
	}
	return &Error{
		Code:    ErrCodeNetwork,
		Message: "Atlassian request failed",
		Err:     err,
	}
}

func parseSpaceSeparatedScopes(raw string) []string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return []string{}
	}
	return fields
}
