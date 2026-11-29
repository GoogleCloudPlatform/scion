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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
	"github.com/google/uuid"
	yamlv3 "gopkg.in/yaml.v3"
)

// Well-known hub-scoped secret keys for Jira Cloud integration.
const (
	JiraSecretWebhookSecret         = config.SecretJiraWebhookSecret
	JiraSecretWebhookSecretPrevious = config.SecretJiraWebhookSecretPrevious

	jiraPreviousSecretGracePeriod = 24 * time.Hour
	jiraPreviousSecretDescPrefix  = "Jira webhook previous secret (expires_at="
	jiraTenantInfoTimeout         = 5 * time.Second
	jiraTenantInfoMaxBodyBytes    = 64 * 1024
	jiraMaxRedirects              = 3
)

// JiraReadiness reports site readiness metadata on GET/PUT /api/v1/jira.
// LastDeliveryAt and LastDeliveryResult stay nil/empty until Epic B webhook ingress lands.
type JiraReadiness struct {
	CloudIDResolved    bool       `json:"cloud_id_resolved"`
	LastDeliveryAt     *time.Time `json:"last_delivery_at,omitempty"`
	LastDeliveryResult string     `json:"last_delivery_result,omitempty"`
}

// JiraConfigResponse is the API response for GET/PUT /api/v1/jira.
// Secret values are never returned.
type JiraConfigResponse struct {
	SiteURL                 string        `json:"site_url"`
	CloudID                 string        `json:"cloud_id"`
	WebhooksEnabled         bool          `json:"webhooks_enabled"`
	MCPEnabled              bool          `json:"mcp_enabled"`
	MCPURL                  string        `json:"mcp_url"`
	APIBaseURL              string        `json:"api_base_url"`
	AuthURL                 string        `json:"auth_url"`
	Configured              bool          `json:"configured"`
	WebhookSecretSet        bool          `json:"webhook_secret_set"`
	PreviousSecretExpiresAt *time.Time    `json:"previous_secret_expires_at,omitempty"`
	WebhookURL              string        `json:"webhook_url"`
	Readiness               JiraReadiness `json:"readiness"`
	CloudIDError            string        `json:"cloud_id_error,omitempty"`
}

// JiraConfigUpdateRequest is the API request body for PUT /api/v1/jira.
// Only non-nil fields are modified.
type JiraConfigUpdateRequest struct {
	SiteURL         *string `json:"site_url,omitempty"`
	CloudID         *string `json:"cloud_id,omitempty"`
	WebhooksEnabled *bool   `json:"webhooks_enabled,omitempty"`
	MCPEnabled      *bool   `json:"mcp_enabled,omitempty"`
	MCPURL          *string `json:"mcp_url,omitempty"`
	APIBaseURL      *string `json:"api_base_url,omitempty"`
	AuthURL         *string `json:"auth_url,omitempty"`
}

// JiraWebhookSecretRotateResponse is the one-time API response for
// POST /api/v1/jira/webhook-secret/rotate.
type JiraWebhookSecretRotateResponse struct {
	Secret                  string     `json:"secret"`
	PreviousSecretExpiresAt *time.Time `json:"previous_secret_expires_at,omitempty"`
}

func (s *Server) jiraNow() time.Time {
	if s.jiraNowFn != nil {
		return s.jiraNowFn()
	}
	return time.Now()
}

func (s *Server) jiraWebhookURL() string {
	base := strings.TrimRight(strings.TrimSpace(s.HubEndpoints().Public), "/")
	if base == "" {
		return "/api/v1/webhooks/jira"
	}
	return base + "/api/v1/webhooks/jira"
}

func (s *Server) effectiveJiraConfig() JiraServerConfig {
	s.mu.RLock()
	cfg := s.config.JiraConfig
	s.mu.RUnlock()
	if cfg.MCPURL == "" {
		cfg.MCPURL = opsettings.JiraDefaultMCPURL
	}
	if cfg.APIBaseURL == "" {
		cfg.APIBaseURL = opsettings.JiraDefaultAPIBaseURL
	}
	if cfg.AuthURL == "" {
		cfg.AuthURL = opsettings.JiraDefaultAuthURL
	}
	return cfg
}

func (s *Server) buildJiraConfigResponse(ctx context.Context, cfg JiraServerConfig, cloudIDError string) JiraConfigResponse {
	if cfg.MCPURL == "" {
		cfg.MCPURL = opsettings.JiraDefaultMCPURL
	}
	if cfg.APIBaseURL == "" {
		cfg.APIBaseURL = opsettings.JiraDefaultAPIBaseURL
	}
	if cfg.AuthURL == "" {
		cfg.AuthURL = opsettings.JiraDefaultAuthURL
	}
	secretSet := s.hasStoredJiraSecret(ctx, JiraSecretWebhookSecret)
	prevExpiresAt := s.jiraPreviousSecretExpiresAt(ctx)

	return JiraConfigResponse{
		SiteURL:                 cfg.SiteURL,
		CloudID:                 cfg.CloudID,
		WebhooksEnabled:         cfg.WebhooksEnabled,
		MCPEnabled:              cfg.MCPEnabled,
		MCPURL:                  cfg.MCPURL,
		APIBaseURL:              cfg.APIBaseURL,
		AuthURL:                 cfg.AuthURL,
		Configured:              cfg.SiteURL != "",
		WebhookSecretSet:        secretSet,
		PreviousSecretExpiresAt: prevExpiresAt,
		WebhookURL:              s.jiraWebhookURL(),
		Readiness: JiraReadiness{
			CloudIDResolved: cfg.CloudID != "",
		},
		CloudIDError: cloudIDError,
	}
}

func (s *Server) handleGetJira(w http.ResponseWriter, r *http.Request) {
	cfg := s.effectiveJiraConfig()
	writeJSON(w, http.StatusOK, s.buildJiraConfigResponse(r.Context(), cfg, ""))
}

func (s *Server) handleUpdateJira(w http.ResponseWriter, r *http.Request) {
	if rawForce := r.URL.Query().Get("force"); rawForce != "" {
		if _, err := strconv.ParseBool(rawForce); err != nil {
			ValidationError(w, "invalid force query parameter: must be a boolean", map[string]interface{}{
				"field": "force",
			})
			return
		}
	}

	var req JiraConfigUpdateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}

	ctx := r.Context()
	user := GetUserIdentityFromContext(ctx)
	userID := ""
	updatedBy := ""
	if user != nil {
		userID = user.ID()
		updatedBy = user.Email()
	}

	s.mu.RLock()
	next := s.config.JiraConfig
	s.mu.RUnlock()

	prevSiteURL := next.SiteURL
	siteChanged := false
	explicitCloudID := false

	if req.SiteURL != nil {
		norm, err := normalizeJiraSiteURL(*req.SiteURL)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "site_url"})
			return
		}
		if norm != prevSiteURL {
			siteChanged = true
		}
		next.SiteURL = norm
	}

	if req.CloudID != nil {
		norm, err := normalizeJiraCloudID(*req.CloudID)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "cloud_id"})
			return
		}
		next.CloudID = norm
		if norm != "" {
			explicitCloudID = true
		}
	}

	if req.MCPURL != nil {
		norm, err := normalizeJiraHTTPSURL("mcp_url", *req.MCPURL)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "mcp_url"})
			return
		}
		next.MCPURL = norm
	}

	if req.APIBaseURL != nil {
		norm, err := normalizeJiraHTTPSURL("api_base_url", *req.APIBaseURL)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "api_base_url"})
			return
		}
		next.APIBaseURL = norm
	}

	if req.AuthURL != nil {
		norm, err := normalizeJiraHTTPSURL("auth_url", *req.AuthURL)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "auth_url"})
			return
		}
		next.AuthURL = norm
	}

	if req.WebhooksEnabled != nil {
		next.WebhooksEnabled = *req.WebhooksEnabled
	}
	if req.MCPEnabled != nil {
		next.MCPEnabled = *req.MCPEnabled
	}

	// Resolve cloud_id from {site_url}/_edge/tenant_info unless the caller
	// explicitly supplied a cloud_id override.
	var cloudIDError string
	if next.SiteURL == "" {
		if !explicitCloudID {
			next.CloudID = ""
		}
	} else if !explicitCloudID && (siteChanged || next.CloudID == "" || req.CloudID != nil) {
		resolved, err := s.resolveJiraCloudID(ctx, next.SiteURL)
		if err != nil {
			next.CloudID = ""
			cloudIDError = err.Error()
		} else {
			next.CloudID = resolved
		}
	}

	// Persist first when OperationalSettings is wired so a failed DB write
	// does not leave stale in-memory state behind.
	if ops := s.GetOperationalSettings(); ops != nil {
		if err := s.persistJiraConfigToDB(ctx, ops, next, updatedBy); err != nil {
			slog.Error("Failed to persist Jira config to DB", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to persist Jira configuration", nil)
			return
		}
	} else if err := s.persistJiraConfigToYAML(next); err != nil {
		slog.Warn("Failed to persist Jira config to settings.yaml (in-memory config updated successfully)", "error", err)
	}

	s.mu.Lock()
	s.config.JiraConfig = next
	s.mu.Unlock()

	slog.Info("Jira Cloud configuration updated via admin API",
		"user", userID,
		"site_url", next.SiteURL,
		"cloud_id_resolved", next.CloudID != "",
	)

	writeJSON(w, http.StatusOK, s.buildJiraConfigResponse(ctx, next, cloudIDError))
}

func (s *Server) handleRotateJiraWebhookSecret(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := GetUserIdentityFromContext(ctx)
	userID := ""
	if user != nil {
		userID = user.ID()
	}

	newSecret, err := generateWebhookEndpointSecret()
	if err != nil {
		slog.Error("Failed to generate Jira webhook secret", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to generate webhook secret", nil)
		return
	}

	// If a current webhook secret exists, preserve it in JIRA_WEBHOOK_SECRET_PREVIOUS
	// with a 24-hour grace period recorded in its metadata description.
	var prevExpiresAt *time.Time
	oldSecret, err := s.loadJiraHubSecret(ctx, JiraSecretWebhookSecret)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("Failed to read existing Jira webhook secret before rotation", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to read existing webhook secret", nil)
		return
	}
	if err == nil && oldSecret != "" {
		exp := s.jiraNow().UTC().Add(jiraPreviousSecretGracePeriod).Truncate(time.Second)
		desc := formatJiraPreviousSecretDescription(exp)
		if err := s.setHubSecret(ctx, JiraSecretWebhookSecretPrevious, oldSecret, desc, userID); err != nil {
			slog.Error("Failed to store previous Jira webhook secret", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store previous webhook secret", nil)
			return
		}
		prevExpiresAt = &exp
	}

	if err := s.setHubSecret(ctx, JiraSecretWebhookSecret, newSecret, "Jira webhook signing secret", userID); err != nil {
		slog.Error("Failed to store new Jira webhook secret", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to store webhook secret", nil)
		return
	}

	slog.Info("Jira webhook secret rotated via admin API", "user", userID, "has_previous", prevExpiresAt != nil)

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, JiraWebhookSecretRotateResponse{
		Secret:                  newSecret,
		PreviousSecretExpiresAt: prevExpiresAt,
	})
}

func formatJiraPreviousSecretDescription(expiresAt time.Time) string {
	return jiraPreviousSecretDescPrefix + expiresAt.UTC().Format(time.RFC3339) + ")"
}

func parseJiraPreviousSecretExpiresAt(description string) (time.Time, bool) {
	if !strings.HasPrefix(description, jiraPreviousSecretDescPrefix) || !strings.HasSuffix(description, ")") {
		return time.Time{}, false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(description, jiraPreviousSecretDescPrefix), ")")
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false
	}
	return ts.UTC(), true
}

func (s *Server) hasStoredJiraSecret(ctx context.Context, name string) bool {
	if s.secretBackend != nil {
		meta, err := s.secretBackend.GetMeta(ctx, name, store.ScopeHub, s.hubID)
		return err == nil && meta != nil
	}
	if s.store != nil {
		sec, err := s.store.GetSecret(ctx, name, store.ScopeHub, s.hubID)
		return err == nil && sec != nil
	}
	return false
}

func (s *Server) jiraPreviousSecretExpiresAt(ctx context.Context) *time.Time {
	var desc string
	if s.secretBackend != nil {
		meta, err := s.secretBackend.GetMeta(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, s.hubID)
		if err != nil || meta == nil {
			return nil
		}
		desc = meta.Description
	} else if s.store != nil {
		sec, err := s.store.GetSecret(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, s.hubID)
		if err != nil || sec == nil {
			return nil
		}
		desc = sec.Description
	} else {
		return nil
	}

	exp, ok := parseJiraPreviousSecretExpiresAt(desc)
	if !ok || !exp.After(s.jiraNow().UTC()) {
		return nil
	}
	return &exp
}

func (s *Server) loadJiraHubSecret(ctx context.Context, name string) (string, error) {
	if s.secretBackend != nil {
		sv, err := s.secretBackend.Get(ctx, name, store.ScopeHub, s.hubID)
		if err != nil {
			return "", err
		}
		return sv.Value, nil
	}
	if s.store == nil {
		return "", store.ErrNotFound
	}
	stored, err := s.store.GetSecretValue(ctx, name, store.ScopeHub, s.hubID)
	if err != nil {
		return "", err
	}
	return s.openHubSecret(ctx, stored)
}

func (s *Server) persistJiraConfigToDB(ctx context.Context, ops *OperationalSettings, cfg JiraServerConfig, updatedBy string) error {
	wh := cfg.WebhooksEnabled
	mc := cfg.MCPEnabled
	doc := &opsettings.JiraSettings{
		SiteURL:         cfg.SiteURL,
		CloudID:         cfg.CloudID,
		WebhooksEnabled: &wh,
		MCPEnabled:      &mc,
		MCPURL:          cfg.MCPURL,
		APIBaseURL:      cfg.APIBaseURL,
		AuthURL:         cfg.AuthURL,
	}
	docBytes, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("marshal jira section: %w", err)
	}
	if _, err := ops.Update(ctx, "jira", json.RawMessage(docBytes), updatedBy, -1, "managed"); err != nil {
		return fmt.Errorf("update jira section: %w", err)
	}
	return nil
}

// persistJiraConfigToYAML writes the non-sensitive Jira site configuration to
// settings.yaml under server.jira. Used only when OperationalSettings is nil.
func (s *Server) persistJiraConfigToYAML(cfg JiraServerConfig) error {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return fmt.Errorf("failed to resolve settings directory: %w", err)
	}
	settingsPath := filepath.Join(globalDir, "settings.yaml")

	lock, err := config.LockSettingsDir(globalDir)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	var raw map[string]interface{}
	if data, err := os.ReadFile(settingsPath); err == nil {
		if err := yamlv3.Unmarshal(data, &raw); err != nil {
			return fmt.Errorf("failed to parse existing settings: %w", err)
		}
	}
	if raw == nil {
		raw = make(map[string]interface{})
	}

	jiraMap := map[string]interface{}{
		"webhooks_enabled": cfg.WebhooksEnabled,
		"mcp_enabled":      cfg.MCPEnabled,
	}
	if cfg.SiteURL != "" {
		jiraMap["site_url"] = cfg.SiteURL
	}
	if cfg.CloudID != "" {
		jiraMap["cloud_id"] = cfg.CloudID
	}
	if cfg.MCPURL != "" {
		jiraMap["mcp_url"] = cfg.MCPURL
	}
	if cfg.APIBaseURL != "" {
		jiraMap["api_base_url"] = cfg.APIBaseURL
	}
	if cfg.AuthURL != "" {
		jiraMap["auth_url"] = cfg.AuthURL
	}

	serverRaw, _ := raw["server"].(map[string]interface{})
	if serverRaw == nil {
		serverRaw = make(map[string]interface{})
	}
	serverRaw["jira"] = jiraMap
	raw["server"] = serverRaw

	if _, ok := raw["schema_version"]; !ok {
		raw["schema_version"] = "1"
	}

	newData, err := yamlv3.Marshal(raw)
	if err != nil {
		return fmt.Errorf("failed to marshal settings: %w", err)
	}
	return config.WriteSettingsFileLocked(lock, settingsPath, newData)
}

// normalizeJiraSiteURL validates and normalizes a Jira Cloud site URL:
// HTTPS only, host must match *.atlassian.net (custom-domain allowlist is
// deferred), no userinfo or explicit port, and path/query/fragment/trailing
// slash stripped. An empty string clears the site URL.
func normalizeJiraSiteURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid site_url: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("site_url must use https")
	}
	if u.User != nil {
		return "", fmt.Errorf("site_url must not contain userinfo")
	}
	if u.Port() != "" {
		return "", fmt.Errorf("site_url must not specify an explicit port")
	}
	host := strings.ToLower(u.Hostname())
	if !isAllowedAtlassianSiteHost(host) {
		return "", fmt.Errorf("site_url host must match *.atlassian.net")
	}
	return "https://" + host, nil
}

func isAllowedAtlassianSiteHost(host string) bool {
	const suffix = ".atlassian.net"
	if !strings.HasSuffix(host, suffix) {
		return false
	}
	sub := strings.TrimSuffix(host, suffix)
	if sub == "" || strings.Contains(sub, ".") {
		return false
	}
	if sub[0] == '-' || sub[len(sub)-1] == '-' {
		return false
	}
	for i := 0; i < len(sub); i++ {
		c := sub[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

func normalizeJiraHTTPSURL(field, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", field, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("%s must use https", field)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s must not contain userinfo", field)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("%s must include a host", field)
	}
	u.Scheme = "https"
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func normalizeJiraCloudID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	parsed, err := uuid.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("cloud_id must be a valid UUID")
	}
	return parsed.String(), nil
}

func (s *Server) jiraClientForHost(expectedHost string) *http.Client {
	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= jiraMaxRedirects {
			return fmt.Errorf("stopped after %d redirects", jiraMaxRedirects)
		}
		if !strings.EqualFold(req.URL.Scheme, "https") {
			return fmt.Errorf("redirect to non-https scheme refused")
		}
		if !strings.EqualFold(req.URL.Hostname(), expectedHost) {
			return fmt.Errorf("redirect off site host refused")
		}
		return nil
	}
	if s.jiraHTTPClient != nil {
		c := *s.jiraHTTPClient
		if c.Timeout == 0 {
			c.Timeout = jiraTenantInfoTimeout
		}
		if c.CheckRedirect == nil {
			c.CheckRedirect = checkRedirect
		}
		return &c
	}
	return &http.Client{
		Transport:     ssrfclient.NewTransport(ssrfclient.Config{}),
		Timeout:       jiraTenantInfoTimeout,
		CheckRedirect: checkRedirect,
	}
}

func (s *Server) resolveJiraCloudID(ctx context.Context, siteURL string) (string, error) {
	u, err := url.Parse(siteURL)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("invalid site_url for tenant_info lookup")
	}

	reqCtx, cancel := context.WithTimeout(ctx, jiraTenantInfoTimeout)
	defer cancel()

	endpoint := siteURL + "/_edge/tenant_info"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("failed to build tenant_info request")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := s.jiraClientForHost(u.Hostname()).Do(req)
	if err != nil {
		return "", fmt.Errorf("tenant_info request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("tenant_info returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, jiraTenantInfoMaxBodyBytes))
	if err != nil {
		return "", fmt.Errorf("failed to read tenant_info response")
	}

	var payload struct {
		CloudID string `json:"cloudId"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("tenant_info returned invalid JSON")
	}
	cloudID, err := normalizeJiraCloudID(payload.CloudID)
	if err != nil || cloudID == "" {
		return "", fmt.Errorf("tenant_info response missing valid cloudId UUID")
	}
	return cloudID, nil
}
