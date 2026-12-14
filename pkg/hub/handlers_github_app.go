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
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/knadh/koanf/v2"
	yamlv3 "gopkg.in/yaml.v3"
)

// Well-known secret keys for GitHub App credentials stored via the secrets system.
const (
	GitHubAppSecretPrivateKey    = config.SecretGitHubAppPrivateKey
	GitHubAppSecretWebhookSecret = config.SecretGitHubAppWebhookSecret
)

// GitHubAppConfigResponse is the API response for GitHub App configuration.
// Sensitive fields (private key, webhook secret) are never returned.
type GitHubAppConfigResponse struct {
	AppID           int64  `json:"app_id"`
	APIBaseURL      string `json:"api_base_url,omitempty"`
	WebhooksEnabled bool   `json:"webhooks_enabled"`
	Configured      bool   `json:"configured"`
	HasPrivateKey   bool   `json:"has_private_key"`
	// PrivateKeySource reports which private key source is active: "config", "file", or "secret".
	PrivateKeySource string `json:"private_key_source,omitempty"`
	// PrivateKeyOverridesSecret is true when a configured private key or private_key_path
	// takes precedence over a stored GITHUB_APP_PRIVATE_KEY hub secret.
	PrivateKeyOverridesSecret bool                     `json:"private_key_overrides_secret,omitempty"`
	HasWebhookSecret          bool                     `json:"has_webhook_secret"`
	InstallationURL           string                   `json:"installation_url,omitempty"`
	WebhookURL                string                   `json:"webhook_url,omitempty"`
	SetupURL                  string                   `json:"setup_url,omitempty"`
	ExtraReposPolicy          string                   `json:"extra_repos_policy,omitempty"`
	RateLimit                 *githubapp.RateLimitInfo `json:"rate_limit,omitempty"`
	Triggers                  *GitHubTriggersReadiness `json:"triggers,omitempty"`
	// FieldSources reports the active provenance of each non-secret field
	// ("app_id", "api_base_url", "installation_url", "webhooks_enabled"):
	// "database", "env", "file", or "default".
	FieldSources map[string]string `json:"field_sources,omitempty"`
}

const (
	githubAppFieldSourceDatabase = "database"
	githubAppFieldSourceEnv      = "env"
	githubAppFieldSourceFile     = "file"
	githubAppFieldSourceDefault  = "default"
)

const githubAppHealthCheckName = "github-app-health-check"

// syncGitHubAppHealthCheckSchedule registers, reschedules, or unregisters the
// periodic GitHub App health check on the scheduler to match the current
// GitHubAppConfig (AppID and WebhooksEnabled). Safe to call at startup and on
// live config updates without creating duplicate registrations.
//
// githubAppScheduleMu is held across the config read and scheduler mutation
// (and acquired before s.mu) so concurrent updates cannot apply a stale state.
func (s *Server) syncGitHubAppHealthCheckSchedule() {
	s.githubAppScheduleMu.Lock()
	defer s.githubAppScheduleMu.Unlock()

	s.mu.RLock()
	sched := s.scheduler
	appConfigured := s.config.GitHubAppConfig.AppID != 0
	webhooksEnabled := s.config.GitHubAppConfig.WebhooksEnabled
	s.mu.RUnlock()

	if sched == nil {
		return
	}
	if !appConfigured {
		sched.UnregisterRecurring(githubAppHealthCheckName)
		return
	}
	interval := 360 // 6 hours in minutes when webhooks are disabled
	if webhooksEnabled {
		interval = 1440 // 24 hours when webhooks are enabled
	}
	sched.UpsertRecurringSingleton(githubAppHealthCheckName, interval, store.LockGitHubAppHealthCheck, s.githubAppHealthCheckHandler())
}

// GitHubAppConfigUpdateRequest is the API request to update GitHub App configuration.
type GitHubAppConfigUpdateRequest struct {
	AppID            *int64  `json:"app_id,omitempty"`
	PrivateKey       *string `json:"private_key,omitempty"`
	WebhookSecret    *string `json:"webhook_secret,omitempty"`
	APIBaseURL       *string `json:"api_base_url,omitempty"`
	WebhooksEnabled  *bool   `json:"webhooks_enabled,omitempty"`
	InstallationURL  *string `json:"installation_url,omitempty"`
	ExtraReposPolicy *string `json:"extra_repos_policy,omitempty"`
}

func (s *Server) handleGetGitHubApp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cfg, keyStatus := s.githubAppPrivateKeyStatus(ctx)
	hasPrivateKey := keyStatus.hasPrivateKey
	hasWebhookSecret := cfg.WebhookSecret != ""
	if !hasWebhookSecret {
		hasWebhookSecret = s.hasStoredGitHubAppSecret(ctx, GitHubAppSecretWebhookSecret)
	}

	var triggers *GitHubTriggersReadiness
	if s.githubTriggersEnabled() {
		readiness := s.computeGitHubTriggersReadiness(ctx, cfg, hasWebhookSecret)
		triggers = &readiness
	}

	s.mu.RLock()
	rateLimit := s.githubAppRateLimit
	s.mu.RUnlock()

	writeJSON(w, http.StatusOK, GitHubAppConfigResponse{
		AppID:                     cfg.AppID,
		APIBaseURL:                cfg.APIBaseURL,
		WebhooksEnabled:           cfg.WebhooksEnabled,
		Configured:                cfg.AppID != 0 && hasPrivateKey,
		HasPrivateKey:             hasPrivateKey,
		PrivateKeySource:          keyStatus.source,
		PrivateKeyOverridesSecret: keyStatus.overridesSecret,
		HasWebhookSecret:          hasWebhookSecret,
		InstallationURL:           cfg.InstallationURL,
		WebhookURL:                githubAppWebhookURL(s.HubEndpointFor(HubEndpointForWebhooks)),
		SetupURL:                  githubAppSetupURL(s.HubEndpoints()),
		ExtraReposPolicy:          config.NormalizeGitHubExtraReposPolicy(cfg.ExtraReposPolicy),
		RateLimit:                 rateLimit,
		Triggers:                  triggers,
		FieldSources:              githubAppFieldSources(s, cfg),
	})
}

func (s *Server) handleUpdateGitHubApp(w http.ResponseWriter, r *http.Request) {
	var req GitHubAppConfigUpdateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}
	if req.ExtraReposPolicy != nil && !config.ValidGitHubExtraReposPolicy(*req.ExtraReposPolicy) {
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			"extra_repos_policy must be one of \"project_admin\", \"hub_admin\", or \"off\"", nil)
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

	// Store sensitive fields via secrets backend
	if req.PrivateKey != nil && *req.PrivateKey != "" {
		if err := s.setGitHubAppSecret(ctx, GitHubAppSecretPrivateKey, *req.PrivateKey, "GitHub App private key (PEM)", userID); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, fmt.Sprintf("failed to store private key: %v", err), nil)
			return
		}
		// Update in-memory config so it's immediately available
		s.mu.Lock()
		s.config.GitHubAppConfig.PrivateKey = *req.PrivateKey
		s.githubAppPrivateKeyFromSecret = true
		overrideSource := ""
		if s.startupGitHubAppPrivateKey {
			overrideSource = GitHubAppPrivateKeySourceConfig
		} else if s.config.GitHubAppConfig.PrivateKeyPath != "" {
			overrideSource = GitHubAppPrivateKeySourceFile
		}
		s.githubAppIdentity.reset()
		s.mu.Unlock()
		if overrideSource != "" {
			slog.Warn("GitHub App private key saved to hub secrets, but a configured private key or private_key_path will take precedence after restart",
				"override_source", overrideSource,
				"secret_name", GitHubAppSecretPrivateKey,
			)
		}
	}

	if req.WebhookSecret != nil && *req.WebhookSecret != "" {
		if err := s.setGitHubAppSecret(ctx, GitHubAppSecretWebhookSecret, *req.WebhookSecret, "GitHub App webhook secret", userID); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, fmt.Sprintf("failed to store webhook secret: %v", err), nil)
			return
		}
		s.mu.Lock()
		s.config.GitHubAppConfig.WebhookSecret = *req.WebhookSecret
		s.mu.Unlock()
	}

	// Update non-sensitive fields in-memory
	s.mu.Lock()
	if req.AppID != nil {
		s.config.GitHubAppConfig.AppID = *req.AppID
	}
	if req.APIBaseURL != nil {
		s.config.GitHubAppConfig.APIBaseURL = *req.APIBaseURL
	}
	if req.WebhooksEnabled != nil {
		s.config.GitHubAppConfig.WebhooksEnabled = *req.WebhooksEnabled
	}
	if req.InstallationURL != nil {
		s.config.GitHubAppConfig.InstallationURL = *req.InstallationURL
	}
	if req.ExtraReposPolicy != nil {
		s.config.GitHubAppConfig.ExtraReposPolicy = *req.ExtraReposPolicy
	}
	if req.AppID != nil || req.APIBaseURL != nil {
		s.githubAppIdentity.reset()
	}
	cfg := s.config.GitHubAppConfig
	s.mu.Unlock()

	if req.AppID != nil || req.WebhooksEnabled != nil {
		s.syncGitHubAppHealthCheckSchedule()
	}

	// Persist the non-sensitive config. Whenever OperationalSettings is wired
	// (every DB driver, SQLite included, since #1432) the durable home for
	// these fields is the DB-owned `github_app` opsettings section: writing
	// only to settings.yaml loses the change on restart (ephemeral
	// filesystems) and lets the next ops.Update / ApplySnapshot revert it to
	// the stale DB value (ptone/scion#1091). Only a hub with no OperationalSettings
	// service keeps settings.yaml as the durable home (best-effort write).
	if ops := s.GetOperationalSettings(); ops != nil {
		// A failed DB write is fatal to the request even though the in-memory
		// config and the secrets are already committed: the DB is the sole
		// durable store, so the next refreshAndApply reverts the value. Reporting
		// 200 here would re-create the very bug this path exists to fix.
		if err := s.persistGitHubAppConfigToDB(ctx, ops, cfg, updatedBy); err != nil {
			slog.Error("Failed to persist GitHub App config to DB", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to persist GitHub App configuration", nil)
			return
		}
	} else if err := s.persistGitHubAppConfig(cfg); err != nil {
		slog.Warn("Failed to persist GitHub App config to settings.yaml (in-memory config updated successfully)", "error", err)
	}

	cfg, keyStatus := s.githubAppPrivateKeyStatus(ctx)
	hasPrivateKey := keyStatus.hasPrivateKey
	hasWebhookSecret := cfg.WebhookSecret != ""
	if !hasWebhookSecret {
		hasWebhookSecret = s.hasStoredGitHubAppSecret(ctx, GitHubAppSecretWebhookSecret)
	}

	slog.Info("GitHub App configuration updated via admin API", "user", userID, "app_id", cfg.AppID)

	writeJSON(w, http.StatusOK, GitHubAppConfigResponse{
		AppID:                     cfg.AppID,
		APIBaseURL:                cfg.APIBaseURL,
		WebhooksEnabled:           cfg.WebhooksEnabled,
		Configured:                cfg.AppID != 0 && hasPrivateKey,
		HasPrivateKey:             hasPrivateKey,
		PrivateKeySource:          keyStatus.source,
		PrivateKeyOverridesSecret: keyStatus.overridesSecret,
		HasWebhookSecret:          hasWebhookSecret,
		InstallationURL:           cfg.InstallationURL,
		WebhookURL:                githubAppWebhookURL(s.HubEndpointFor(HubEndpointForWebhooks)),
		SetupURL:                  githubAppSetupURL(s.HubEndpoints()),
		ExtraReposPolicy:          config.NormalizeGitHubExtraReposPolicy(cfg.ExtraReposPolicy),
		FieldSources:              githubAppFieldSources(s, cfg),
	})
}

// githubAppFieldSources computes the active provenance ("database", "env",
// "file", or "default") for each non-secret GitHub App field returned by
// GET/PUT /api/v1/github-app. Secret values are never inspected or exposed.
func githubAppFieldSources(s *Server, cfg GitHubAppServerConfig) map[string]string {
	ops := s.GetOperationalSettings()
	var (
		inDB       bool
		snap       Layer1Snapshot
		bootK      *koanf.Koanf
		aboveSeedK *koanf.Koanf
		unseededK  *koanf.Koanf
		opsEnvK    *koanf.Koanf
	)
	if ops != nil {
		snap = ops.Snapshot()
		ops.mu.RLock()
		_, inDB = ops.cache["github_app"]
		bootK = ops.bootstrapKoanf
		aboveSeedK = ops.aboveSeedKoanf
		unseededK = ops.unseededKoanf
		opsEnvK = ops.envKoanf
		ops.mu.RUnlock()
	}

	// When a persisted github_app DB row has a non-zero app_id, ApplySnapshot
	// owns all four fields from the DB row; cleared optional URLs stay empty
	// ("default") and do not fall back to startup layers.
	if inDB && snap.GitHubAppID != 0 {
		apiBaseSource := githubAppFieldSourceDefault
		if cfg.APIBaseURL != "" {
			apiBaseSource = githubAppFieldSourceDatabase
		}
		installURLSource := githubAppFieldSourceDefault
		if cfg.InstallationURL != "" {
			installURLSource = githubAppFieldSourceDatabase
		}
		return map[string]string{
			"app_id":           githubAppFieldSourceDatabase,
			"api_base_url":     apiBaseSource,
			"installation_url": installURLSource,
			"webhooks_enabled": githubAppFieldSourceDatabase,
		}
	}

	// Fallback / bootstrap / file-only mode: attribute each active field via
	// the koanf layers with precedence server_env > yaml > seed_env.
	serverEnvK := config.LoadEnvKoanf()
	seedEnvK := config.LoadSeedEnvKoanf()

	resolveStartup := func(key string, hasNonZeroValue bool) string {
		kp := "server.github_app." + key
		inServerEnv := (serverEnvK != nil && serverEnvK.Exists(kp)) || (opsEnvK != nil && opsEnvK.Exists(kp))
		inAboveSeed := (aboveSeedK != nil && aboveSeedK.Exists(kp)) || (unseededK != nil && unseededK.Exists(kp))
		inSeedEnv := seedEnvK != nil && seedEnvK.Exists(kp)
		inBoot := bootK != nil && bootK.Exists(kp)

		if !hasNonZeroValue && key != "webhooks_enabled" {
			return githubAppFieldSourceDefault
		}
		if !hasNonZeroValue && !inServerEnv && !inAboveSeed && !inSeedEnv && !inBoot {
			return githubAppFieldSourceDefault
		}
		if inServerEnv {
			return githubAppFieldSourceEnv
		}
		if inAboveSeed {
			return githubAppFieldSourceFile
		}
		if inSeedEnv {
			return githubAppFieldSourceEnv
		}
		if inBoot || hasNonZeroValue {
			return githubAppFieldSourceFile
		}
		return githubAppFieldSourceDefault
	}

	return map[string]string{
		"app_id":           resolveStartup("app_id", cfg.AppID != 0),
		"api_base_url":     resolveStartup("api_base_url", cfg.APIBaseURL != ""),
		"installation_url": resolveStartup("installation_url", cfg.InstallationURL != ""),
		"webhooks_enabled": resolveStartup("webhooks_enabled", cfg.WebhooksEnabled),
	}
}

// githubAppWebhookURL returns the externally reachable GitHub App webhook URL
// (/api/v1/webhooks/github). base is resolved via HubEndpointForWebhooks
// (PublicIngress when active, falling back to Public).
func githubAppWebhookURL(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return "/api/v1/webhooks/github"
	}
	return base + "/api/v1/webhooks/github"
}

// githubAppSetupURL returns the GitHub App post-installation Setup URL
// (/github-app/setup). Setup is an interactive browser redirect and always
// stays on the authenticated Hub origin (Public, falling back to Operator),
// never PublicIngress.
func githubAppSetupURL(eps HubEndpoints) string {
	base := eps.Public
	if base == "" {
		base = eps.Operator
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return "/github-app/setup"
	}
	return base + "/github-app/setup"
}

// setGitHubAppSecret stores a GitHub App secret via the secrets backend,
// falling back to direct store if the backend is unavailable.
func (s *Server) setGitHubAppSecret(ctx context.Context, name, value, description, userID string) error {
	return s.setHubSecret(ctx, name, value, description, userID)
}

// loadGitHubAppSecret loads a GitHub App secret from the secrets backend,
// falling back to direct store lookup.
func (s *Server) loadGitHubAppSecret(ctx context.Context, name string) (string, error) {
	if s.secretBackend != nil {
		sv, err := s.secretBackend.Get(ctx, name, store.ScopeHub, s.hubID)
		if err != nil {
			return "", err
		}
		return sv.Value, nil
	}

	// Fallback: read directly from the database
	stored, err := s.store.GetSecretValue(ctx, name, store.ScopeHub, s.hubID)
	if err != nil {
		return "", err
	}
	return s.openHubSecret(ctx, stored)
}

// persistGitHubAppConfigToDB writes the non-sensitive GitHub App configuration
// to the DB-owned `github_app` opsettings section (any DB driver with
// OperationalSettings). The error is returned rather than swallowed: the DB is
// the only durable store for these fields, so a failed write silently loses
// the change at the next refresh and the caller must be told.
func (s *Server) persistGitHubAppConfigToDB(ctx context.Context, ops *OperationalSettings, cfg GitHubAppServerConfig, updatedBy string) error {
	// WebhooksEnabled is a *bool in the section so an explicit false is
	// distinguishable from an omitted field; cfg always carries a resolved value.
	webhooksEnabled := cfg.WebhooksEnabled

	// The update request has no private_key_path field, so the in-memory value
	// is the only source for it — and it is empty until ApplySnapshot loads the
	// github_app block, which it skips entirely while app_id is 0. An operator
	// who pre-staged the path in settings.yaml before creating the App would
	// otherwise have it overwritten with "" by this first write. Fall back to
	// the merged snapshot, which sees the path regardless of app_id.
	snap := ops.Snapshot()
	privateKeyPath := cfg.PrivateKeyPath
	if privateKeyPath == "" {
		privateKeyPath = snap.GitHubPrivateKeyPath
	}
	appSlug := cfg.AppSlug
	if appSlug == "" {
		appSlug = snap.GitHubAppSlug
	}
	aliases := slices.Clone(cfg.CommandMentionAliases)
	if len(aliases) == 0 {
		aliases = slices.Clone(snap.GitHubCommandMentionAliases)
	}
	extraReposPolicy := cfg.ExtraReposPolicy
	if extraReposPolicy == "" {
		extraReposPolicy = snap.GitHubExtraReposPolicy
	}

	doc := &opsettings.GitHubAppSettings{
		AppID:                 cfg.AppID,
		APIBaseURL:            cfg.APIBaseURL,
		WebhooksEnabled:       &webhooksEnabled,
		InstallationURL:       cfg.InstallationURL,
		PrivateKeyPath:        privateKeyPath,
		AppSlug:               appSlug,
		CommandMentionAliases: aliases,
		ExtraReposPolicy:      extraReposPolicy,
	}

	docBytes, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("marshal github_app section: %w", err)
	}

	// expectedRevision -1 is last-writer-wins: this endpoint takes a partial
	// update and carries no revision from the client.
	if _, err := ops.Update(ctx, "github_app", json.RawMessage(docBytes), updatedBy, -1, "managed"); err != nil {
		return fmt.Errorf("update github_app section: %w", err)
	}
	return nil
}

// persistGitHubAppConfig writes the non-sensitive GitHub App configuration
// fields to settings.yaml. Used only when the hub has no OperationalSettings.
// Sensitive values (private key, webhook secret) are stored via the secrets
// system and are NOT written to settings.yaml.
func (s *Server) persistGitHubAppConfig(cfg GitHubAppServerConfig) error {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return fmt.Errorf("failed to resolve settings directory: %w", err)
	}

	settingsPath := filepath.Join(globalDir, "settings.yaml")

	// Held from the read to the write (see config.LockSettingsDir).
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

	// Build the github_app section with only non-sensitive fields.
	// This must be nested under "server" to match the V1ServerConfig schema
	// that loadServerFromSettingsFile expects.
	ghApp := map[string]interface{}{}
	if cfg.AppID != 0 {
		ghApp["app_id"] = cfg.AppID
	}
	if cfg.APIBaseURL != "" {
		ghApp["api_base_url"] = cfg.APIBaseURL
	}
	ghApp["webhooks_enabled"] = cfg.WebhooksEnabled
	// Preserve existing private_key_path if it was set via settings.yaml directly
	if cfg.PrivateKeyPath != "" {
		ghApp["private_key_path"] = cfg.PrivateKeyPath
	}
	if cfg.InstallationURL != "" {
		ghApp["installation_url"] = cfg.InstallationURL
	}
	if cfg.AppSlug != "" {
		ghApp["app_slug"] = cfg.AppSlug
	}
	if len(cfg.CommandMentionAliases) > 0 {
		ghApp["command_mention_aliases"] = slices.Clone(cfg.CommandMentionAliases)
	}
	if cfg.ExtraReposPolicy != "" {
		ghApp["extra_repos_policy"] = cfg.ExtraReposPolicy
	}

	if len(ghApp) > 0 {
		serverRaw, _ := raw["server"].(map[string]interface{})
		if serverRaw == nil {
			serverRaw = make(map[string]interface{})
		}
		serverRaw["github_app"] = ghApp
		raw["server"] = serverRaw
	}

	// Clean up any stale top-level github_app key from older versions
	delete(raw, "github_app")

	// Ensure schema_version is set
	if _, ok := raw["schema_version"]; !ok {
		raw["schema_version"] = "1"
	}

	newData, err := yamlv3.Marshal(raw)
	if err != nil {
		return fmt.Errorf("failed to marshal settings: %w", err)
	}

	return config.WriteSettingsFileLocked(lock, settingsPath, newData)
}

func (s *Server) handleListGitHubAppInstallations(w http.ResponseWriter, r *http.Request) {
	filter := store.GitHubInstallationFilter{
		AccountLogin: r.URL.Query().Get("account_login"),
		Status:       r.URL.Query().Get("status"),
	}

	installations, err := s.store.ListGitHubInstallations(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to list installations", nil)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"installations": installations,
		"total":         len(installations),
	})
}

func (s *Server) handleCreateGitHubAppInstallation(w http.ResponseWriter, r *http.Request) {
	var installation store.GitHubInstallation
	if err := readJSON(r, &installation); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}

	var missing []settingsFieldError
	if installation.InstallationID == 0 {
		missing = append(missing, settingsFieldError{Field: "installation_id", Message: "installation_id is required"})
	}
	if installation.AccountLogin == "" {
		missing = append(missing, settingsFieldError{Field: "account_login", Message: "account_login is required"})
	}
	if len(missing) > 0 {
		writeSettingsValidation(w, missing[0].Message, missing, nil)
		return
	}

	// Set app_id from server config if not provided
	if installation.AppID == 0 {
		s.mu.RLock()
		installation.AppID = s.config.GitHubAppConfig.AppID
		s.mu.RUnlock()
	}

	if err := s.store.CreateGitHubInstallation(r.Context(), &installation); err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to create installation", nil)
		return
	}

	writeJSON(w, http.StatusCreated, installation)
}

// parseInstallationIDFromPath extracts the numeric installation ID from the
// URL path suffix after /api/v1/github-app/installations/.
func parseInstallationIDFromPath(r *http.Request) (int64, error) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/github-app/installations/")
	path = strings.TrimSuffix(path, "/")
	return strconv.ParseInt(path, 10, 64)
}

// handleGitHubAssociationReport serves the cached admin association report
// (githubAssociationReport). ?refresh=true asks for a full rebuild, which is
// refused with 429 and Retry-After inside the rebuild interval.
func (s *Server) handleGitHubAssociationReport(w http.ResponseWriter, r *http.Request) {
	refresh := false
	if v := r.URL.Query().Get("refresh"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "refresh must be true or false", nil)
			return
		}
		refresh = b
	}
	report, retryAfter, err := s.githubAssociationReport(r.Context(), refresh)
	if errors.Is(err, errGitHubAssociationReportRateLimited) {
		seconds := int((retryAfter + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeError(w, http.StatusTooManyRequests, ErrCodeRateLimited,
			"the association report was rebuilt recently; retry later", map[string]interface{}{"retry_after_seconds": seconds})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to build association report", nil)
		return
	}
	unauthorized := 0
	for _, e := range report.Entries {
		if !e.Authorized {
			unauthorized++
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"associations": report.Entries,
		"total":        len(report.Entries),
		"unauthorized": unauthorized,
		"generated_at": report.GeneratedAt.UTC().Format(time.RFC3339),
		"truncated":    report.Truncated,
	})
}

// handleGitHubAppInstallationByIDRead handles GET /api/v1/github-app/installations/{id}
// and the read-only association report at
// GET /api/v1/github-app/installations/association-report (same hub-admin
// route guard: hub.github_app.read).
func (s *Server) handleGitHubAppInstallationByIDRead(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/github-app/installations/"), "/") == githubAssociationReportPath {
		s.handleGitHubAssociationReport(w, r)
		return
	}
	installationID, err := parseInstallationIDFromPath(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid installation ID", nil)
		return
	}
	installation, err := s.store.GetGitHubInstallation(r.Context(), installationID)
	if err != nil {
		if err == store.ErrNotFound {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "installation not found", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to get installation", nil)
		return
	}
	writeJSON(w, http.StatusOK, installation)
}

// handleGitHubAppInstallationByIDWrite handles PUT and DELETE /api/v1/github-app/installations/{id}.
func (s *Server) handleGitHubAppInstallationByIDWrite(w http.ResponseWriter, r *http.Request) {
	installationID, err := parseInstallationIDFromPath(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid installation ID", nil)
		return
	}
	s.handleGitHubAppInstallationByID(w, r, installationID)
}

func (s *Server) handleGitHubAppInstallationByID(w http.ResponseWriter, r *http.Request, installationID int64) {
	switch r.Method {
	case http.MethodGet:
		installation, err := s.store.GetGitHubInstallation(r.Context(), installationID)
		if err != nil {
			if err == store.ErrNotFound {
				writeError(w, http.StatusNotFound, ErrCodeNotFound, "installation not found", nil)
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to get installation", nil)
			return
		}
		writeJSON(w, http.StatusOK, installation)

	case http.MethodPut:
		var installation store.GitHubInstallation
		if err := readJSON(r, &installation); err != nil {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
			return
		}
		installation.InstallationID = installationID

		if err := s.store.UpdateGitHubInstallation(r.Context(), &installation); err != nil {
			if err == store.ErrNotFound {
				writeError(w, http.StatusNotFound, ErrCodeNotFound, "installation not found", nil)
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update installation", nil)
			return
		}
		writeJSON(w, http.StatusOK, installation)

	case http.MethodDelete:
		if err := s.store.DeleteGitHubInstallation(r.Context(), installationID); err != nil {
			if err == store.ErrNotFound {
				writeError(w, http.StatusNotFound, ErrCodeNotFound, "installation not found", nil)
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to delete installation", nil)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

// handleProjectGitHubRoutes dispatches the project GitHub App and git identity
// settings subtrees (github-installation, github-status, github-permissions,
// git-identity). The project is loaded and authorized once here; the leaf
// handlers receive the authorized project.
func (s *Server) handleProjectGitHubRoutes(w http.ResponseWriter, r *http.Request, projectID, subPath string) {
	// Preset field options route has its own experiment gate (requireGitHubTriggers)
	// and authorization (trigger.create, not project.read; agents refused).
	if subPath == "github/options" {
		s.handleProjectGitHubOptions(w, r, projectID)
		return
	}

	// Experiment gate runs before project lookup and authorization so a
	// disabled route always answers 404 without revealing existence.
	if subPath == "github-extra-repos" && !s.experimentEnabled(experiments.GitHubExtraRepos) {
		NotFound(w, "route")
		return
	}

	project, err := s.store.GetProject(r.Context(), projectID)
	if err != nil {
		if err == store.ErrNotFound {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "project not found", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to get project", nil)
		return
	}

	// SECURITY-GATE: CheckAccess — reads need project read access; every
	// other method (including the github-status POST check, which refreshes
	// stored status) needs project update access.
	if !s.authorize(w, r, projectResource(project), projectGitHubRouteAction(r.Method)) {
		return
	}

	switch subPath {
	case "github":
		s.handleProjectGitHub(w, r, project)
	case "github-installation":
		s.handleProjectGitHubInstallation(w, r, project)
	case "github-status":
		s.handleProjectGitHubStatus(w, r, project)
	case "github-permissions":
		s.handleProjectGitHubPermissions(w, r, project)
	case "github-extra-repos":
		s.handleProjectGitHubExtraRepos(w, r, project)
	case "git-identity":
		s.handleProjectGitIdentity(w, r, project)
	default:
		NotFound(w, "Project resource")
	}
}

// projectGitHubRouteAction maps an HTTP method on the project GitHub settings
// routes to the action required on the project.
func projectGitHubRouteAction(method string) Action {
	switch method {
	case http.MethodGet, http.MethodHead:
		return ActionRead
	default:
		return ActionUpdate
	}
}

// githubInstallationBindPermission is the permission a caller needs to bind
// a GitHub App installation to a project: the same hub GitHub App update
// permission the hub-admin GitHub App routes require. Binding is admin-only;
// a non-admin project gets an installation token only through the
// creator-access proof (authorizeGitHubAppAssociation).
var githubInstallationBindPermission = RouteMetadata{
	RouteID:    "projects.githubInstallation.bind",
	Permission: "hub.github_app.update",
	Resource:   "hub",
	Action:     "update",
}

// handleProjectGitHubInstallation handles PUT and DELETE /api/v1/projects/{id}/github-installation.
//
// PUT is an explicit admin binding: the caller must hold
// githubInstallationBindPermission (in addition to project update, checked
// by the router), the project's remote must be on the configured GitHub
// host, and the installation must be active and belong to the remote's
// owner. The binding is recorded in githubInstallationBindingAnnotation and
// re-validated at every token mint. DELETE removes the association and any
// binding; it needs only project update access.
func (s *Server) handleProjectGitHubInstallation(w http.ResponseWriter, r *http.Request, project *store.Project) {
	switch r.Method {
	case http.MethodPut:
		if !s.enforceRoutePermission(w, r, githubInstallationBindPermission) {
			return
		}
		boundBy := ""
		if user := GetUserIdentityFromContext(r.Context()); user != nil {
			boundBy = user.ID()
		}
		if boundBy == "" {
			Forbidden(w)
			return
		}
		var req struct {
			InstallationID int64 `json:"installation_id"`
		}
		if err := readJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
			return
		}
		if req.InstallationID == 0 {
			writeSettingsFieldError(w, "installation_id", "installation_id is required")
			return
		}

		// Verify installation exists
		inst, err := s.store.GetGitHubInstallation(r.Context(), req.InstallationID)
		if err != nil {
			if err == store.ErrNotFound {
				writeError(w, http.StatusNotFound, ErrCodeNotFound, "installation not found", nil)
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to verify installation", nil)
			return
		}

		// An admin binding still has to name the right host and the
		// installation of the repository's owner.
		host := s.githubAppWebHost()
		owner, _, ok := githubapp.RemoteOwnerRepo(project.GitRemote, host)
		if !ok {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
				fmt.Sprintf("project git remote is not an owner/repo on the configured GitHub host %q", host), nil)
			return
		}
		if inst.Status != store.GitHubInstallationStatusActive {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, "installation is not active", nil)
			return
		}
		if inst.AccountLogin == "" || !strings.EqualFold(inst.AccountLogin, owner) {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
				fmt.Sprintf("installation belongs to account %q, not the repository owner %q", inst.AccountLogin, owner), nil)
			return
		}

		binding, err := json.Marshal(githubInstallationBinding{
			InstallationID: req.InstallationID,
			Remote:         util.NormalizeGitRemote(project.GitRemote),
			BoundBy:        boundBy,
			BoundAt:        timeNow().UTC(),
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to record binding", nil)
			return
		}
		if project.Annotations == nil {
			project.Annotations = make(map[string]string)
		}
		project.Annotations[githubInstallationBindingAnnotation] = string(binding)
		s.setGitHubInstallationAssociation(project, req.InstallationID)

		if err := s.store.UpdateProject(r.Context(), project); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update project", nil)
			return
		}
		// Again after the write, so a report read between the two cannot
		// keep the pre-change outcome.
		s.invalidateGitHubAssociation(project.ID)
		s.events.PublishProjectUpdated(r.Context(), project)

		writeJSON(w, http.StatusOK, map[string]interface{}{
			"project_id":      project.ID,
			"installation_id": req.InstallationID,
			"status":          "associated",
		})

	case http.MethodDelete:
		project.GitHubInstallationID = nil
		project.GitHubAppStatus = nil
		// When the binding is present the map stays non-nil (possibly
		// empty), so the store writes it, clearing the binding; delete is a
		// no-op on a nil map.
		delete(project.Annotations, githubInstallationBindingAnnotation)
		s.invalidateGitHubAssociation(project.ID)

		if err := s.store.UpdateProject(r.Context(), project); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update project", nil)
			return
		}
		s.invalidateGitHubAssociation(project.ID)
		s.events.PublishProjectUpdated(r.Context(), project)

		w.WriteHeader(http.StatusNoContent)

	default:
		MethodNotAllowed(w, http.MethodPut, http.MethodDelete)
	}
}

// handleProjectGitHubStatus handles GET and POST /api/v1/projects/{id}/github-status.
// GET returns the current status. POST actively verifies the installation by
// checking with GitHub and attempting a token mint, then returns the updated status.
func (s *Server) handleProjectGitHubStatus(w http.ResponseWriter, r *http.Request, project *store.Project) {
	switch r.Method {
	case http.MethodGet:
		s.handleGetProjectGitHubStatus(w, r, project)
	case http.MethodPost:
		s.handleCheckProjectGitHubStatus(w, r, project)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (s *Server) handleGetProjectGitHubStatus(w http.ResponseWriter, r *http.Request, project *store.Project) {
	resp := map[string]interface{}{
		"project_id":      project.ID,
		"installation_id": project.GitHubInstallationID,
		"status":          project.GitHubAppStatus,
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleCheckProjectGitHubStatus actively verifies the project's GitHub App
// installation by checking the installation on GitHub and attempting to mint
// a token. The project's status is updated to reflect the result.
func (s *Server) handleCheckProjectGitHubStatus(w http.ResponseWriter, r *http.Request, project *store.Project) {
	ctx := r.Context()

	if project.GitHubInstallationID == nil {
		writeError(w, http.StatusBadRequest, ErrCodeValidationError, "project has no GitHub App installation", nil)
		return
	}

	// Try minting a token — this validates the installation, permissions, and
	// repo access in one shot, and updates the project's status accordingly.
	_, _, mintErr := s.mintGitHubAppToken(ctx, project)

	// Re-read the project to get the updated status (mintGitHubAppToken updates it)
	project, err := s.store.GetProject(ctx, project.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to re-read project after check", nil)
		return
	}

	resp := map[string]interface{}{
		"project_id":      project.ID,
		"installation_id": project.GitHubInstallationID,
		"status":          project.GitHubAppStatus,
		"permissions":     project.GitHubPermissions,
	}
	if mintErr != nil {
		resp["check_error"] = mintErr.Error()
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleProjectGitHubPermissions handles GET, PUT, DELETE /api/v1/projects/{id}/github-permissions.
func (s *Server) handleProjectGitHubPermissions(w http.ResponseWriter, r *http.Request, project *store.Project) {
	switch r.Method {
	case http.MethodGet:
		perms := project.GitHubPermissions
		if !hasUsableStoredGitHubPermissions(perms) {
			// Return the same defaults token minting falls back to, capped at
			// the App's granted permissions when App identity is available.
			effective := githubapp.DefaultTokenPermissions()
			if id, ok := s.GitHubAppIdentity(r.Context()); ok && id != nil {
				effective = githubapp.IntersectTokenPermissions(effective, id.Permissions)
			}
			defaults := store.GitHubTokenPermissions(effective)
			perms = &defaults
		}
		writeJSON(w, http.StatusOK, perms)

	case http.MethodPut:
		// Only the known fields, each "", "read" or "write" (workflows only ""
		// or "write"), with at least one non-empty permission. Use DELETE to
		// reset to default permissions.
		var perms store.GitHubTokenPermissions
		if err := readJSONStrict(w, r, &perms); err != nil {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body: only contents, pull_requests, issues, metadata, checks, actions and workflows are accepted", nil)
			return
		}
		if msg, ok := validateGitHubTokenPermissions(perms); !ok {
			writeError(w, http.StatusBadRequest, ErrCodeValidationError, msg, nil)
			return
		}
		if perms == (store.GitHubTokenPermissions{}) {
			writeError(w, http.StatusBadRequest, ErrCodeValidationError,
				"at least one permission must be set; use DELETE to reset to default permissions", nil)
			return
		}

		project.GitHubPermissions = &perms
		if err := s.store.UpdateProject(r.Context(), project); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update project", nil)
			return
		}
		s.githubTokenCache.invalidateProject(project.ID)

		writeJSON(w, http.StatusOK, perms)

	case http.MethodDelete:
		project.GitHubPermissions = nil
		if err := s.store.UpdateProject(r.Context(), project); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update project", nil)
			return
		}
		s.githubTokenCache.invalidateProject(project.ID)

		w.WriteHeader(http.StatusNoContent)

	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

// handleProjectGitIdentity handles GET, PUT, DELETE /api/v1/projects/{id}/git-identity.
func (s *Server) handleProjectGitIdentity(w http.ResponseWriter, r *http.Request, project *store.Project) {
	switch r.Method {
	case http.MethodGet:
		identity := project.GitIdentity
		if identity == nil {
			identity = &store.GitIdentityConfig{Mode: "bot"}
		}
		writeJSON(w, http.StatusOK, identity)

	case http.MethodPut:
		var identity store.GitIdentityConfig
		if err := readJSON(r, &identity); err != nil {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
			return
		}
		switch identity.Mode {
		case "bot", "custom", "co-authored":
		default:
			writeSettingsFieldError(w, "mode", "mode must be 'bot', 'custom', or 'co-authored'")
			return
		}
		if identity.Mode == "custom" && (identity.Name == "" || identity.Email == "") {
			const msg = "name and email are required when mode is 'custom'"
			var missing []settingsFieldError
			if identity.Name == "" {
				missing = append(missing, settingsFieldError{Field: "name", Message: msg})
			}
			if identity.Email == "" {
				missing = append(missing, settingsFieldError{Field: "email", Message: msg})
			}
			writeSettingsValidation(w, msg, missing, nil)
			return
		}
		project.GitIdentity = &identity
		if err := s.store.UpdateProject(r.Context(), project); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update project", nil)
			return
		}
		writeJSON(w, http.StatusOK, identity)

	case http.MethodDelete:
		project.GitIdentity = nil
		if err := s.store.UpdateProject(r.Context(), project); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update project", nil)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

// timeNow is a helper that returns the current time. Can be overridden in tests.
var timeNow = func() time.Time { return time.Now() }

// handleGitHubAppSyncPermissions handles POST /api/v1/github-app/sync-permissions.
// It fetches the GitHub App's current permissions and compares them against each
// project's requested permissions, marking projects as degraded if they request
// permissions the app no longer has.
func (s *Server) handleGitHubAppSyncPermissions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	appPermissions, affectedProjects, err := s.syncAppPermissions(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "GitHub App permission sync failed", "error", upstreamText(err.Error()))
		writeError(w, http.StatusBadGateway, ErrCodeInternalError, githubAppIdentityErrorMessage(err), nil)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"app_permissions":   appPermissions,
		"affected_projects": affectedProjects,
		"affected_count":    len(affectedProjects),
	})
}

// syncAppPermissions fetches the GitHub App's current permissions from the API
// and compares them against each project's requested permissions. Projects requesting
// permissions the app no longer has are set to degraded state.
// Returns the app's current permissions and a list of affected projects.
func (s *Server) syncAppPermissions(ctx context.Context) (map[string]string, []map[string]interface{}, error) {
	identity, err := s.refreshGitHubAppIdentity(ctx)
	if err != nil {
		return nil, nil, err
	}

	appPermissions := identity.Permissions

	slog.Info("Synced GitHub App permissions",
		"permission_count", len(appPermissions),
	)

	// Page through all projects and check their requested permissions against the app's permissions
	var affectedProjects []map[string]interface{}
	now := timeNow()
	defaults := githubapp.DefaultTokenPermissions()
	defaultsStore := store.GitHubTokenPermissions(defaults)
	defaultIntersectionEmpty := githubapp.IntersectTokenPermissions(defaults, appPermissions) == (githubapp.TokenPermissions{})

	if err := s.forEachGitHubAppProject(ctx, func(project *store.Project) {
		if project.GitHubInstallationID == nil {
			return
		}

		var missingPerms []string
		if hasUsableStoredGitHubPermissions(project.GitHubPermissions) {
			missingPerms = comparePermissions(project.GitHubPermissions, appPermissions)
		} else if defaultIntersectionEmpty {
			// No stored permissions: minting intersects defaults with the App's
			// grant, so a non-empty intersection is healthy. Only mark degraded
			// when the App grants none of the defaults and minting fails closed.
			missingPerms = comparePermissions(&defaultsStore, appPermissions)
		}
		if len(missingPerms) == 0 {
			return
		}

		// Project requests permissions the app doesn't have — mark as degraded
		msg := formatMissingPermissionsMessage(missingPerms)

		project.GitHubAppStatus = &store.GitHubAppProjectStatus{
			State:        store.GitHubAppStateDegraded,
			ErrorCode:    githubapp.ErrCodePermissionDenied,
			ErrorMessage: msg,
			LastChecked:  now,
			LastError:    &now,
		}

		if err := s.store.UpdateProjectGitHubAppStatus(ctx, project.ID, project.GitHubAppStatus); err != nil {
			slog.ErrorContext(ctx, "Failed to update project after permission sync",
				"project_id", project.ID, "error", err)
			return
		}

		affectedProjects = append(affectedProjects, map[string]interface{}{
			"project_id":          project.ID,
			"project_name":        project.Name,
			"missing_permissions": missingPerms,
		})

		slog.Warn("Project marked as degraded due to missing app permissions",
			"project_id", project.ID, "project_name", project.Name,
			"missing_permissions", missingPerms,
		)
	}); err != nil {
		return appPermissions, nil, fmt.Errorf("failed to list projects: %w", err)
	}

	return appPermissions, affectedProjects, nil
}

// formatMissingPermissionsMessage builds a fixed-format, user-safe degraded
// status message from validated permission labels returned by comparePermissions.
func formatMissingPermissionsMessage(missingPerms []string) string {
	return fmt.Sprintf("App is missing permissions requested by this project: %s. Update the GitHub App's permissions in the app settings.", strings.Join(missingPerms, ", "))
}

// comparePermissions checks each non-empty permission in the project's requested
// permissions against the app's available permissions. Returns a list of
// permission names that the project requests but the app does not have (or has
// at a lower level). Never includes raw/unknown upstream level strings.
func comparePermissions(projectPerms *store.GitHubTokenPermissions, appPerms map[string]string) []string {
	if projectPerms == nil {
		return nil
	}
	var missing []string

	checks := []struct {
		name  string
		level string
	}{
		{"contents", projectPerms.Contents},
		{"pull_requests", projectPerms.PullRequests},
		{"issues", projectPerms.Issues},
		{"metadata", projectPerms.Metadata},
		{"checks", projectPerms.Checks},
		{"actions", projectPerms.Actions},
		{"workflows", projectPerms.Workflows},
	}

	for _, check := range checks {
		if check.level == "" {
			continue
		}

		appLevel, ok := appPerms[check.name]
		if !ok || !githubPermissionSatisfies(appLevel, check.level) {
			if check.level == "write" && appLevel == "read" {
				missing = append(missing, fmt.Sprintf("%s:%s (app has read)", check.name, check.level))
			} else {
				missing = append(missing, fmt.Sprintf("%s:%s", check.name, check.level))
			}
		}
	}

	return missing
}

// githubAppHealthCheckHandler returns a function suitable for RegisterRecurring
// that performs periodic health checks on GitHub App installations and syncs
// app-level permissions.
func (s *Server) githubAppHealthCheckHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		slog.Info("GitHub App health check starting")

		client, err := s.getGitHubAppClient()
		if err != nil {
			slog.Error("GitHub App health check: client not available", "error", err)
			return
		}

		// Step 1: Check all active installations
		installations, err := s.store.ListGitHubInstallations(ctx, store.GitHubInstallationFilter{
			Status: store.GitHubInstallationStatusActive,
		})
		if err != nil {
			slog.Error("GitHub App health check: failed to list installations", "error", err)
			return
		}

		var checked, deleted, suspended int
		for _, inst := range installations {
			ghInst, err := client.GetInstallation(ctx, inst.InstallationID)
			if err != nil {
				// Check if this is a classified GitHub error
				if mintErr, ok := err.(*githubapp.TokenMintError); ok {
					switch mintErr.ErrorCode {
					case githubapp.ErrCodeInstallationRevoked:
						// Installation no longer exists on GitHub
						inst.Status = store.GitHubInstallationStatusDeleted
						if updateErr := s.store.UpdateGitHubInstallation(ctx, &inst); updateErr != nil {
							slog.Error("GitHub App health check: failed to mark installation as deleted",
								"installation_id", inst.InstallationID, "error", updateErr)
						}
						s.updateProjectsForInstallation(ctx, inst.InstallationID, store.GitHubAppStateError,
							githubapp.ErrCodeInstallationRevoked,
							"Installation was revoked on GitHub. Reinstall the GitHub App for this org/account.")
						deleted++
						slog.Warn("GitHub App health check: installation revoked",
							"installation_id", inst.InstallationID,
							"account", inst.AccountLogin,
						)

					case githubapp.ErrCodeInstallationSuspended:
						inst.Status = store.GitHubInstallationStatusSuspended
						if updateErr := s.store.UpdateGitHubInstallation(ctx, &inst); updateErr != nil {
							slog.Error("GitHub App health check: failed to mark installation as suspended",
								"installation_id", inst.InstallationID, "error", updateErr)
						}
						s.updateProjectsForInstallation(ctx, inst.InstallationID, store.GitHubAppStateError,
							githubapp.ErrCodeInstallationSuspended,
							"Installation is suspended. Contact org admin to unsuspend.")
						suspended++
						slog.Warn("GitHub App health check: installation suspended",
							"installation_id", inst.InstallationID,
							"account", inst.AccountLogin,
						)

					default:
						slog.Warn("GitHub App health check: failed to verify installation",
							"installation_id", inst.InstallationID,
							"error", err,
						)
					}
				} else {
					slog.Warn("GitHub App health check: failed to verify installation",
						"installation_id", inst.InstallationID,
						"error", err,
					)
				}
				continue
			}

			// Installation exists — check if it became suspended
			if ghInst.SuspendedAt != nil {
				inst.Status = store.GitHubInstallationStatusSuspended
				if updateErr := s.store.UpdateGitHubInstallation(ctx, &inst); updateErr != nil {
					slog.Error("GitHub App health check: failed to update suspended installation",
						"installation_id", inst.InstallationID, "error", updateErr)
				}
				s.updateProjectsForInstallation(ctx, inst.InstallationID, store.GitHubAppStateError,
					githubapp.ErrCodeInstallationSuspended,
					"Installation is suspended. Contact org admin to unsuspend.")
				suspended++
			}

			checked++
		}

		slog.Info("GitHub App health check: installations verified",
			"checked", checked, "deleted", deleted, "suspended", suspended,
		)

		// Step 2: Sync app-level permissions
		_, affectedProjects, err := s.syncAppPermissions(ctx)
		if err != nil {
			slog.Error("GitHub App health check: permission sync failed", "error", err)
			return
		}

		slog.Info("GitHub App health check completed",
			"installations_checked", checked+deleted+suspended,
			"installations_deleted", deleted,
			"installations_suspended", suspended,
			"permission_affected_projects", len(affectedProjects),
		)
	}
}
