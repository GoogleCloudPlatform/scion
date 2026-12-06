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
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
	yamlv3 "gopkg.in/yaml.v3"
)

// Well-known hub-scoped secret keys for Jira Cloud integration.
const (
	JiraSecretWebhookSecret         = config.SecretJiraWebhookSecret
	JiraSecretWebhookSecretPrevious = config.SecretJiraWebhookSecretPrevious

	// ErrCodeJiraSiteHasLinks is returned (HTTP 409) when changing or
	// disconnecting the Jira site while Scion projects are linked without
	// ?force=true.
	ErrCodeJiraSiteHasLinks = "jira_site_has_links"

	jiraPreviousSecretGracePeriod = 24 * time.Hour
	jiraPreviousSecretDescPrefix  = "Jira webhook previous secret (expires_at="
	jiraTenantInfoTimeout         = 5 * time.Second
	jiraTenantInfoMaxBodyBytes    = 64 * 1024
	jiraMaxRedirects              = 3
)

// JiraReadiness reports site readiness metadata on GET/PUT /api/v1/jira.
// LastDeliveryAt and LastDeliveryResult are populated from in-memory webhook
// ingress state (jira_webhook_ingress.go) after verified deliveries.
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
	base := strings.TrimRight(strings.TrimSpace(s.HubEndpointFor(HubEndpointForWebhooks)), "/")
	if base == "" {
		return "/api/v1/webhooks/jira"
	}
	return base + "/api/v1/webhooks/jira"
}

func withJiraDefaults(cfg JiraServerConfig) JiraServerConfig {
	resolved := (opsettings.JiraSettings{
		MCPURL:     cfg.MCPURL,
		APIBaseURL: cfg.APIBaseURL,
		AuthURL:    cfg.AuthURL,
	}).WithDefaults()
	cfg.MCPURL = resolved.MCPURL
	cfg.APIBaseURL = resolved.APIBaseURL
	cfg.AuthURL = resolved.AuthURL
	return cfg
}

func normalizeJiraServerConfig(cfg *JiraServerConfig) (string, error) {
	if norm, err := opsettings.NormalizeJiraSiteURL(cfg.SiteURL); err != nil {
		return "site_url", err
	} else {
		cfg.SiteURL = norm
	}
	if norm, err := opsettings.NormalizeJiraCloudID(cfg.CloudID); err != nil {
		return "cloud_id", err
	} else {
		cfg.CloudID = norm
	}
	if norm, err := opsettings.NormalizeJiraHTTPSURL("mcp_url", cfg.MCPURL); err != nil {
		return "mcp_url", err
	} else {
		cfg.MCPURL = norm
	}
	if norm, err := opsettings.NormalizeJiraHTTPSURL("api_base_url", cfg.APIBaseURL); err != nil {
		return "api_base_url", err
	} else {
		cfg.APIBaseURL = norm
	}
	if norm, err := opsettings.NormalizeJiraHTTPSURL("auth_url", cfg.AuthURL); err != nil {
		return "auth_url", err
	} else {
		cfg.AuthURL = norm
	}
	return "", nil
}

func (s *Server) effectiveJiraConfig() JiraServerConfig {
	s.mu.RLock()
	cfg := s.config.JiraConfig
	s.mu.RUnlock()
	return withJiraDefaults(cfg)
}

func (s *Server) jiraAllowNonAtlassianEndpoints() bool {
	s.mu.RLock()
	allow := s.config.JiraConfig.AllowNonAtlassianEndpoints
	s.mu.RUnlock()
	return allow
}

func validateJiraEndpointAtlassianHost(field, normalizedURL string) error {
	if normalizedURL == "" {
		return nil
	}
	u, err := url.Parse(normalizedURL)
	if err != nil || !jiraapp.IsAtlassianHost(u.Hostname()) {
		return fmt.Errorf("%s host must be an Atlassian domain", field)
	}
	return nil
}

// authoritativeJiraConfigWithRevision returns the authoritative Jira Cloud site
// configuration together with the hub_settings revision for compare-and-swap
// writes (rev5-O1).
//
//   - DB-backed OperationalSettings active, row exists: returns (cfg, setting.Revision, nil).
//   - DB-backed OperationalSettings active, row absent (ErrNotFound): returns (in-memory cfg, 0, nil)
//     so the first write uses create-only CAS (expectedRevision=0).
//   - DB-backed OperationalSettings active, DB/parse error: returns an empty
//     fail-closed config and a non-nil error so write paths fail closed (500)
//     instead of persisting from a blank base.
//   - YAML mode (OperationalSettings == nil): returns (in-memory cfg, -1, nil).
//     YAML mode has no hub_settings revision counter; persistJiraConfigToYAML
//     serializes file writes with config.LockSettingsDir on the single-node hub.
func (s *Server) authoritativeJiraConfigWithRevision(ctx context.Context) (JiraServerConfig, int64, error) {
	ops := s.GetOperationalSettings()
	if ops == nil {
		return s.effectiveJiraConfig(), -1, nil
	}
	hsStore := ops.store
	if hsStore == nil {
		hsStore = s.store
	}
	if hsStore == nil {
		return s.effectiveJiraConfig(), -1, nil
	}
	setting, err := hsStore.GetHubSetting(ctx, "jira")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return s.effectiveJiraConfig(), 0, nil
		}
		return withJiraDefaults(JiraServerConfig{}), -1, fmt.Errorf("read persisted jira settings: %w", err)
	}
	var js opsettings.JiraSettings
	if err := json.Unmarshal(setting.Value, &js); err != nil {
		return withJiraDefaults(JiraServerConfig{}), -1, fmt.Errorf("parse persisted jira settings: %w", err)
	}
	cloudID, err := opsettings.NormalizeJiraCloudID(js.CloudID)
	if err != nil {
		slog.Warn("authoritativeJiraConfig: invalid persisted cloud_id, failing closed", "error", err)
		cloudID = ""
	}
	cfg := s.effectiveJiraConfig()
	cfg.SiteURL = strings.TrimSpace(js.SiteURL)
	cfg.CloudID = cloudID
	if js.WebhooksEnabled != nil {
		cfg.WebhooksEnabled = *js.WebhooksEnabled
	}
	if js.MCPEnabled != nil {
		cfg.MCPEnabled = *js.MCPEnabled
	}
	if js.MCPURL != "" {
		cfg.MCPURL = js.MCPURL
	}
	if js.APIBaseURL != "" {
		cfg.APIBaseURL = js.APIBaseURL
	}
	if js.AuthURL != "" {
		cfg.AuthURL = js.AuthURL
	}
	return withJiraDefaults(cfg), setting.Revision, nil
}

// authoritativeJiraConfig returns the authoritative Jira Cloud site
// configuration for security decisions (bind commit, derived site_mismatch in
// read models, and future delivery/Authorizer checks, §3.3). On DB or parse
// failure it logs and fails closed with an empty site/cloud_id.
func (s *Server) authoritativeJiraConfig(ctx context.Context) JiraServerConfig {
	cfg, _, err := s.authoritativeJiraConfigWithRevision(ctx)
	if err != nil {
		slog.Warn("authoritativeJiraConfig: failing closed", "error", err)
	}
	return cfg
}

func (s *Server) buildJiraConfigResponse(ctx context.Context, cfg JiraServerConfig, cloudIDError string) JiraConfigResponse {
	cfg = withJiraDefaults(cfg)
	secretSet := s.hasStoredJiraSecret(ctx, JiraSecretWebhookSecret)
	prevExpiresAt := s.jiraPreviousSecretExpiresAt(ctx)
	lastDeliveryAt, lastDeliveryResult := s.jiraWebhookIngress.lastDelivery()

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
			CloudIDResolved:    cfg.CloudID != "",
			LastDeliveryAt:     lastDeliveryAt,
			LastDeliveryResult: lastDeliveryResult,
		},
		CloudIDError: cloudIDError,
	}
}

func (s *Server) handleGetJira(w http.ResponseWriter, r *http.Request) {
	cfg := s.effectiveJiraConfig()
	writeJSON(w, http.StatusOK, s.buildJiraConfigResponse(r.Context(), cfg, ""))
}

func (s *Server) handleUpdateJira(w http.ResponseWriter, r *http.Request) {
	force := false
	if rawForce := r.URL.Query().Get("force"); rawForce != "" {
		parsed, err := strconv.ParseBool(rawForce)
		if err != nil {
			ValidationError(w, "invalid force query parameter: must be a boolean", map[string]interface{}{
				"field": "force",
			})
			return
		}
		force = parsed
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

	// Read authoritative persisted site config + hub_settings revision
	// (rev4-O1, rev5-O1) so a stale read cannot silently overwrite a concurrent
	// forced site change or revert other persisted Jira settings.
	next, expectedRev, err := s.authoritativeJiraConfigWithRevision(ctx)
	if err != nil {
		slog.Error("Failed to read authoritative Jira config for update", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to read Jira configuration", nil)
		return
	}

	prevSiteURL := next.SiteURL
	if normPrev, err := opsettings.NormalizeJiraSiteURL(prevSiteURL); err == nil {
		prevSiteURL = normPrev
	}
	prevCloudID := strings.TrimSpace(next.CloudID)
	siteChanged := false
	explicitCloudID := false

	if req.SiteURL != nil {
		norm, err := opsettings.NormalizeJiraSiteURL(*req.SiteURL)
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
		norm, err := opsettings.NormalizeJiraCloudID(*req.CloudID)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "cloud_id"})
			return
		}
		next.CloudID = norm
		if norm != "" {
			explicitCloudID = true
		}
	}

	allowNonAtlassian := s.jiraAllowNonAtlassianEndpoints()

	if req.MCPURL != nil {
		norm, err := opsettings.NormalizeJiraHTTPSURL("mcp_url", *req.MCPURL)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "mcp_url"})
			return
		}
		if !allowNonAtlassian {
			if err := validateJiraEndpointAtlassianHost("mcp_url", norm); err != nil {
				ValidationError(w, err.Error(), map[string]interface{}{"field": "mcp_url"})
				return
			}
		}
		next.MCPURL = norm
	}

	if req.APIBaseURL != nil {
		norm, err := opsettings.NormalizeJiraHTTPSURL("api_base_url", *req.APIBaseURL)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "api_base_url"})
			return
		}
		if !allowNonAtlassian {
			if err := validateJiraEndpointAtlassianHost("api_base_url", norm); err != nil {
				ValidationError(w, err.Error(), map[string]interface{}{"field": "api_base_url"})
				return
			}
		}
		next.APIBaseURL = norm
	}

	if req.AuthURL != nil {
		norm, err := opsettings.NormalizeJiraHTTPSURL("auth_url", *req.AuthURL)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "auth_url"})
			return
		}
		if !allowNonAtlassian {
			if err := validateJiraEndpointAtlassianHost("auth_url", norm); err != nil {
				ValidationError(w, err.Error(), map[string]interface{}{"field": "auth_url"})
				return
			}
		}
		next.AuthURL = norm
	}

	if req.WebhooksEnabled != nil {
		next.WebhooksEnabled = *req.WebhooksEnabled
	}
	if req.MCPEnabled != nil {
		next.MCPEnabled = *req.MCPEnabled
	}

	// Normalize all fields of next before persisting so pre-existing
	// non-canonical stored values self-heal, while truly invalid stored values
	// fail with 422 naming the offending field rather than a 500.
	if errField, err := normalizeJiraServerConfig(&next); err != nil {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, err.Error(), map[string]interface{}{"field": errField})
		return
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

	// Enforce 409 / ?force=true when changing the configured Jira site or
	// cloud_id while Scion projects hold Jira links (§3.2, §3.3, §3.7).
	// Under the derived site-mismatch model (Option B), persisting the new
	// site config writes no link or binding state; old-cloud bindings become
	// site-mismatched by derivation at read time.
	prevSiteConfigured := prevSiteURL != "" || prevCloudID != ""
	siteOrCloudChanged := prevSiteConfigured && (next.SiteURL != prevSiteURL || (prevCloudID != "" && next.CloudID != prevCloudID))
	if siteOrCloudChanged && s.store != nil {
		linkedProjects, err := s.JiraLinkService().ListAllLinkedProjects(ctx)
		if err != nil {
			slog.Error("Failed to check linked Jira projects before site change", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to check linked Jira projects", nil)
			return
		}
		if len(linkedProjects) > 0 && !force {
			writeError(w, http.StatusConflict, ErrCodeJiraSiteHasLinks,
				"changing the Jira Cloud site while Scion projects are linked requires ?force=true",
				map[string]interface{}{
					"linked_project_count": len(linkedProjects),
					"linked_projects":      linkedProjects,
				})
			return
		}
	}

	// Serialize in-process site changes; cross-replica writes serialize via
	// hub_settings revision CAS (DB mode) or config.LockSettingsDir (YAML mode).
	if siteOrCloudChanged {
		releaseLock, err := s.acquireJiraSiteConfigLock(ctx)
		if err != nil {
			slog.Error("Failed to acquire Jira site config lock for site change", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to lock Jira site config for site change", nil)
			return
		}
		defer releaseLock()
	}

	// Persist first when OperationalSettings is wired so a failed DB write
	// does not leave stale in-memory state behind. Passes expectedRev as CAS so
	// a concurrent site PUT/DELETE fails this write with 409 version_conflict
	// instead of reverting the site from a stale base (rev5-O1).
	// In YAML mode (OperationalSettings == nil), there is no hub_settings
	// revision counter; persistJiraConfigToYAML serializes file writes under
	// config.LockSettingsDir on the single-node workstation hub.
	if ops := s.GetOperationalSettings(); ops != nil {
		if err := s.persistJiraConfigToDB(ctx, ops, next, updatedBy, expectedRev); err != nil {
			if errors.Is(err, store.ErrRevisionConflict) || errors.Is(err, store.ErrVersionConflict) {
				writeError(w, http.StatusConflict, ErrCodeJiraASAVersionConflict,
					"Jira site configuration was modified concurrently; refresh and retry", nil)
				return
			}
			if errors.Is(err, ErrSectionValidation) {
				writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, err.Error(), nil)
				return
			}
			slog.Error("Failed to persist Jira config to DB", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to persist Jira configuration", nil)
			return
		}
	} else if err := s.persistJiraConfigToYAML(next); err != nil {
		slog.Warn("Failed to persist Jira config to settings.yaml (in-memory config updated successfully)", "error", err)
	}

	s.mu.Lock()
	next.AllowNonAtlassianEndpoints = s.config.JiraConfig.AllowNonAtlassianEndpoints
	s.config.JiraConfig = next
	s.mu.Unlock()

	s.syncJiraHealthCheckSchedule()
	if (siteOrCloudChanged || !prevSiteConfigured || prevCloudID == "") && next.SiteURL != "" && next.CloudID != "" {
		s.triggerJiraHealthSweepPrompt()
	}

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
	ok, err := s.hasStoredJiraSecretChecked(ctx, name)
	return err == nil && ok
}

// hasStoredJiraSecretChecked reports whether a hub-scoped SecretTypeInternal
// secret exists under name, returning transient backend/store errors so
// security-critical ingress paths can answer 500 (retryable) instead of
// treating a transient outage as "not configured".
func (s *Server) hasStoredJiraSecretChecked(ctx context.Context, name string) (bool, error) {
	if s.secretBackend != nil {
		meta, err := s.secretBackend.GetMeta(ctx, name, store.ScopeHub, s.hubID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		return meta != nil && meta.SecretType == store.SecretTypeInternal, nil
	}
	if s.store != nil {
		sec, err := s.store.GetSecret(ctx, name, store.ScopeHub, s.hubID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		return sec != nil && sec.SecretType == store.SecretTypeInternal, nil
	}
	return false, nil
}

func (s *Server) jiraPreviousSecretExpiresAt(ctx context.Context) *time.Time {
	var desc string
	if s.secretBackend != nil {
		meta, err := s.secretBackend.GetMeta(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, s.hubID)
		if err != nil || meta == nil || meta.SecretType != store.SecretTypeInternal {
			return nil
		}
		desc = meta.Description
	} else if s.store != nil {
		sec, err := s.store.GetSecret(ctx, JiraSecretWebhookSecretPrevious, store.ScopeHub, s.hubID)
		if err != nil || sec == nil || sec.SecretType != store.SecretTypeInternal {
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
		meta, err := s.secretBackend.GetMeta(ctx, name, store.ScopeHub, s.hubID)
		if err != nil {
			return "", err
		}
		if meta == nil || meta.SecretType != store.SecretTypeInternal {
			return "", store.ErrNotFound
		}
		sv, err := s.secretBackend.Get(ctx, name, store.ScopeHub, s.hubID)
		if err != nil {
			return "", err
		}
		return sv.Value, nil
	}
	if s.store == nil {
		return "", store.ErrNotFound
	}
	sec, err := s.store.GetSecret(ctx, name, store.ScopeHub, s.hubID)
	if err != nil {
		return "", err
	}
	if sec == nil || sec.SecretType != store.SecretTypeInternal {
		return "", store.ErrNotFound
	}
	stored, err := s.store.GetSecretValue(ctx, name, store.ScopeHub, s.hubID)
	if err != nil {
		return "", err
	}
	return s.openHubSecret(ctx, stored)
}

func (s *Server) persistJiraConfigToDB(ctx context.Context, ops *OperationalSettings, cfg JiraServerConfig, updatedBy string, expectedRevision int64) error {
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
	if _, err := ops.Update(ctx, "jira", json.RawMessage(docBytes), updatedBy, expectedRevision, "managed"); err != nil {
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
	// Preserve operator-configured allow_non_atlassian_endpoints in file mode
	// across PUT/DELETE /api/v1/jira writes while keeping it non-writable via
	// the HTTP API and DB opsettings.
	preserveAllowNonAtlassian := cfg.AllowNonAtlassianEndpoints
	if !preserveAllowNonAtlassian {
		if existingJira, ok := serverRaw["jira"].(map[string]interface{}); ok {
			if allow, ok := existingJira["allow_non_atlassian_endpoints"].(bool); ok && allow {
				preserveAllowNonAtlassian = true
			}
		}
	}
	if preserveAllowNonAtlassian {
		jiraMap["allow_non_atlassian_endpoints"] = true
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
	cloudID, err := opsettings.NormalizeJiraCloudID(payload.CloudID)
	if err != nil || cloudID == "" {
		return "", fmt.Errorf("tenant_info response missing valid cloudId UUID")
	}
	return cloudID, nil
}
