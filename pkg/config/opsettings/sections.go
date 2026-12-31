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

// Package opsettings defines the Layer-1 operational settings section registry
// for the two-tier settings architecture. Each section maps to a Go struct,
// a JSON-schema fragment, and a set of koanf key paths — providing the single
// source of truth for Layer-0 vs Layer-1 classification.
package opsettings

import (
	"encoding/json"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// AccessSettings holds Layer-1 access control settings.
type AccessSettings struct {
	AdminEmails           []string `json:"admin_emails,omitempty"`
	UserAccessMode        string   `json:"user_access_mode,omitempty"`
	DefaultUserRole       string   `json:"default_user_role,omitempty"`
	AuthorizedDomains     []string `json:"authorized_domains,omitempty"`
	AllowSelfServiceMerge *bool    `json:"allow_self_service_merge,omitempty"`
}

// LifecycleSettings holds Layer-1 agent lifecycle settings.
type LifecycleSettings struct {
	AutoSuspendStalled            *bool  `json:"auto_suspend_stalled,omitempty"`
	StalledThreshold              string `json:"stalled_threshold,omitempty"`
	AutoSuspendIdle               *bool  `json:"auto_suspend_idle,omitempty"`
	IdleSuspendAfter              string `json:"idle_suspend_after,omitempty"`
	BackgroundLivenessCapLocal    string `json:"background_liveness_cap_local,omitempty"`
	BackgroundLivenessCapReserved string `json:"background_liveness_cap_reserved,omitempty"`
	SoftDeleteRetention           string `json:"soft_delete_retention,omitempty"`
	SoftDeleteRetainFiles         *bool  `json:"soft_delete_retain_files,omitempty"`
	StartClaimLeaseTTL            string `json:"start_claim_lease_ttl,omitempty"`
	StartMaxDuration              string `json:"start_max_duration,omitempty"`
	StartUnconfirmedHold          string `json:"start_unconfirmed_hold,omitempty"`
	StartCreateUnconfirmedHold    string `json:"start_create_unconfirmed_hold,omitempty"`
}

// MaintenanceSettings holds Layer-1 maintenance/admin-mode settings.
type MaintenanceSettings struct {
	AdminMode          bool   `json:"admin_mode,omitempty"`
	MaintenanceMessage string `json:"maintenance_message,omitempty"`
}

// TelemetryTrajectorySettings holds Hub-level Track 2 trajectory capture
// operational settings (DB-only; not in broker settings.yaml).
type TelemetryTrajectorySettings struct {
	// AllowProjectOptOut controls whether projects may lower
	// telemetry.trajectory.capture to metadata_only or off.
	// Nil (unset) defaults to true.
	AllowProjectOptOut *bool `json:"allow_project_opt_out,omitempty"`
}

// TelemetryAnalyticsExportSettings holds Hub-level analytics export operational
// settings (DB-only; not in broker settings.yaml). Controls the periodic
// singleton batch export under {hub_id}/analytics/v1/ when
// tokenomics.analytics_export is enabled.
type TelemetryAnalyticsExportSettings struct {
	// TickInterval is the minimum interval between export ticks per stream
	// (Go duration string, e.g. "5m"). Default 5m, min 1m, max 24h.
	TickInterval string `json:"tick_interval,omitempty"`
	// BatchSize is the maximum number of rows written per export object.
	// Default 5000, min 500, max 50000.
	BatchSize *int `json:"batch_size,omitempty"`
	// LagWindow is the commit-order safety lag for table-tailed streams
	// (only rows with received_at <= now - lag_window are eligible).
	// Go duration string, e.g. "2m". Default 2m, min 30s, max 1h.
	LagWindow string `json:"lag_window,omitempty"`
}

// TelemetrySettings holds the Layer-1 telemetry configuration.
// It reuses the existing V1TelemetryConfig to preserve full fidelity.
type TelemetrySettings struct {
	config.V1TelemetryConfig
	// Enforced makes telemetry mandatory for every agent this hub dispatches:
	// project policy and requester on/off cannot disable it. Requires Enabled=true.
	Enforced bool `json:"enforced,omitempty"`
	// Trajectory holds Hub-level Track 2 trajectory capture policy settings
	// (DB-only opsettings keys; not in broker settings.yaml).
	Trajectory *TelemetryTrajectorySettings `json:"trajectory,omitempty"`
	// AnalyticsExport holds Hub-level analytics export settings
	// (DB-only opsettings keys; not in broker settings.yaml).
	AnalyticsExport *TelemetryAnalyticsExportSettings `json:"analytics_export,omitempty"`
}

// Resolve validates the telemetry operational settings and returns the resolved
// value. Enforced requires Enabled=true (fail closed).
func (t TelemetrySettings) Resolve() (TelemetrySettings, error) {
	if t.Enforced && (t.Enabled == nil || !*t.Enabled) {
		return TelemetrySettings{}, fmt.Errorf("telemetry.enforced requires telemetry.enabled=true")
	}
	return t, nil
}

// AutoExposePortsSettings holds Layer-1 auto-expose ports configuration.
type AutoExposePortsSettings struct {
	Enabled *bool `json:"enabled,omitempty"`
}

// AgentDefaultsSettings holds Layer-1 default agent configuration.
type AgentDefaultsSettings struct {
	DefaultTemplate              string            `json:"default_template,omitempty"`
	DefaultHarnessConfig         string            `json:"default_harness_config,omitempty"`
	DefaultHarnessAuth           string            `json:"default_harness_auth,omitempty"`
	DefaultMaxTurns              int               `json:"default_max_turns,omitempty"`
	DefaultMaxModelCalls         int               `json:"default_max_model_calls,omitempty"`
	DefaultMaxDuration           string            `json:"default_max_duration,omitempty"`
	DefaultResources             *api.ResourceSpec `json:"default_resources,omitempty"`
	DefaultModel                 string            `json:"default_model,omitempty"`
	DefaultThinkingLevel         *int              `json:"default_thinking_level,omitempty"`
	DefaultMaxAgentRole          string            `json:"default_max_agent_role,omitempty"`
	DefaultAgentRole             string            `json:"default_agent_role,omitempty"`
	DefaultInstallationAgentRole string            `json:"default_installation_agent_role,omitempty"`
	DefaultRuntimeBroker         string            `json:"default_runtime_broker,omitempty"`
	// DefaultTimezone is the hub-level IANA timezone fallback (e.g.
	// "America/Los_Angeles") for agent containers: applied as TZ when the
	// agent has no pinned timezone and no storage-scope TZ environment
	// variable applies.
	DefaultTimezone string `json:"default_timezone,omitempty"`
	// DefaultGCPIdentityMode is the hub-wide fallback GCP metadata mode
	// ("block", "passthrough", or "assign") applied when neither the agent
	// create request nor the project's default GCP identity setting names one.
	DefaultGCPIdentityMode string `json:"default_gcp_identity_mode,omitempty"`
	// DefaultGCPIdentityServiceAccountID is the service account used when
	// DefaultGCPIdentityMode is "assign". Ignored otherwise.
	DefaultGCPIdentityServiceAccountID string `json:"default_gcp_identity_service_account_id,omitempty"`
}

// EndpointsSettings holds Layer-1 endpoint configuration.
type EndpointsSettings struct {
	PublicURL string `json:"public_url,omitempty"`
	HubName   string `json:"hub_name,omitempty"`
	// ContentURL is server.hub.content_url, the hub's content host
	// (config.ValidateContentURL); it applies without a restart.
	ContentURL string `json:"content_url,omitempty"`
	// ContentURLAllowSameSite is server.hub.content_url_allow_same_site, the
	// override that lets ContentURL be on public_url's registrable domain
	// (refused without it); it applies without a restart. A pointer, so a
	// stored false can override a true from settings.yaml or the environment.
	ContentURLAllowSameSite *bool  `json:"content_url_allow_same_site,omitempty"`
	ImageRegistry           string `json:"image_registry,omitempty"`
	// MonitoringDashboardURL is the optional link to an external monitoring
	// dashboard shown on the Health page (config.ValidateMonitoringDashboardURL).
	MonitoringDashboardURL string `json:"monitoring_dashboard_url,omitempty"`
}

// GitHubAppSettings holds the Layer-1 GitHub App configuration.
// Secret material (private_key, webhook_secret) is excluded — stays in secret backend.
type GitHubAppSettings struct {
	AppID                 int64    `json:"app_id,omitempty"`
	APIBaseURL            string   `json:"api_base_url,omitempty"`
	WebhooksEnabled       *bool    `json:"webhooks_enabled,omitempty"`
	InstallationURL       string   `json:"installation_url,omitempty"`
	PrivateKeyPath        string   `json:"private_key_path,omitempty"`
	AppSlug               string   `json:"app_slug,omitempty"`
	CommandMentionAliases []string `json:"command_mention_aliases,omitempty"`
	ExtraReposPolicy      string   `json:"extra_repos_policy,omitempty"`
}

// Compiled defaults for JiraSettings.
const (
	JiraDefaultMCPURL     = "https://mcp.atlassian.com/v2/mcp"
	JiraDefaultAPIBaseURL = "https://api.atlassian.com"
	JiraDefaultAuthURL    = "https://auth.atlassian.com"
)

// JiraSettings holds the Layer-1 Jira Cloud site configuration.
// Secret material (webhook_secret, client_secret, mcp_api_key, mcp_read_api_key)
// is excluded — it stays in the secret backend.
type JiraSettings struct {
	SiteURL         string `json:"site_url,omitempty"`
	CloudID         string `json:"cloud_id,omitempty"`
	WebhooksEnabled *bool  `json:"webhooks_enabled,omitempty"`
	MCPEnabled      *bool  `json:"mcp_enabled,omitempty"`
	MCPURL          string `json:"mcp_url,omitempty"`
	APIBaseURL      string `json:"api_base_url,omitempty"`
	AuthURL         string `json:"auth_url,omitempty"`
}

// WithDefaults returns a copy of j with compiled defaults populated for any
// empty URL fields.
func (j JiraSettings) WithDefaults() JiraSettings {
	if j.MCPURL == "" {
		j.MCPURL = JiraDefaultMCPURL
	}
	if j.APIBaseURL == "" {
		j.APIBaseURL = JiraDefaultAPIBaseURL
	}
	if j.AuthURL == "" {
		j.AuthURL = JiraDefaultAuthURL
	}
	return j
}

// SCIMSectionName is the Layer-1 operational settings section name for SCIM 2.0.
const SCIMSectionName = "scim"

// MCPSectionName is the Layer-1 operational settings section name for the MCP server.
const MCPSectionName = "mcp"

// MCPOAuthSettings holds the Layer-1 MCP OAuth 2.1 Authorization Server settings
// (server.mcp.oauth). Static clients are live-reloadable across replicas via
// OperationalSettings.
type MCPOAuthSettings struct {
	StaticClients []config.V1ServerMCPOAuthStaticClientConfig `json:"static_clients,omitempty"`
}

// MCPSettings holds the Layer-1 MCP server settings (server.mcp).
// Listener bind host/port and standalone hub_endpoint remain Layer-0;
// hub_endpoint is never API-writable.
type MCPSettings struct {
	Enabled                *bool             `json:"enabled,omitempty"`
	Path                   string            `json:"path,omitempty"`
	PublicURL              string            `json:"public_url,omitempty"`
	AllowedOrigins         []string          `json:"allowed_origins,omitempty"`
	MaxStreamsPerPrincipal *int              `json:"max_streams_per_principal,omitempty"`
	StreamWait             string            `json:"stream_wait,omitempty"`
	OAuth                  *MCPOAuthSettings `json:"oauth,omitempty"`
}

// Compiled defaults and bounds for SCIMSettings.
const (
	SCIMDefaultEnabled = false

	SCIMDefaultMaxTokens = 10
	SCIMMinMaxTokens     = 1
	SCIMMaxMaxTokens     = 50

	SCIMDefaultTokenMaxExpiryDays = 365
	SCIMMinTokenMaxExpiryDays     = 1
	SCIMMaxTokenMaxExpiryDays     = 365

	SCIMDefaultRateLimitPerMinute = 120
	SCIMMinRateLimitPerMinute     = 1
	SCIMMaxRateLimitPerMinute     = 10000

	SCIMDefaultDeleteMode    = "deactivate"
	SCIMDeleteModeSafeDelete = "safe_delete"
	SCIMDeleteModeDeactivate = "deactivate"
)

// SCIMSettings holds the Layer-1 SCIM 2.0 provisioning configuration.
// Bearer tokens are never stored here — they live in the scim_tokens table as
// SHA-256 hashes. Provisioned users inherit the hub's default_user_role policy.
type SCIMSettings struct {
	Enabled            *bool  `json:"enabled,omitempty"`
	MaxTokens          *int   `json:"max_tokens,omitempty"`
	TokenMaxExpiryDays *int   `json:"token_max_expiry_days,omitempty"`
	RateLimitPerMinute *int   `json:"rate_limit_per_minute,omitempty"`
	DeleteMode         string `json:"delete_mode,omitempty"`
}

// SCIMConfig holds the resolved effective SCIM 2.0 provisioning configuration
// with all compiled defaults populated.
type SCIMConfig struct {
	Enabled            bool   `json:"enabled"`
	MaxTokens          int    `json:"max_tokens"`
	TokenMaxExpiryDays int    `json:"token_max_expiry_days"`
	RateLimitPerMinute int    `json:"rate_limit_per_minute"`
	DeleteMode         string `json:"delete_mode"`
}

// DefaultSCIMConfig returns the compiled defaults for SCIM 2.0 provisioning.
func DefaultSCIMConfig() SCIMConfig {
	return SCIMConfig{
		Enabled:            SCIMDefaultEnabled,
		MaxTokens:          SCIMDefaultMaxTokens,
		TokenMaxExpiryDays: SCIMDefaultTokenMaxExpiryDays,
		RateLimitPerMinute: SCIMDefaultRateLimitPerMinute,
		DeleteMode:         SCIMDefaultDeleteMode,
	}
}

// Effective returns s resolved against the compiled defaults. It fails safe:
// whatever s holds (a settings.yaml bootstrap value is never validated), the
// result is a configuration a validated document could hold. A delete_mode
// that does not normalize to an allowed value resolves to the default, and
// each number is clamped to its bounds.
func (s SCIMSettings) Effective() SCIMConfig {
	c := DefaultSCIMConfig()
	if s.Enabled != nil {
		c.Enabled = *s.Enabled
	}
	if s.MaxTokens != nil {
		c.MaxTokens = min(max(*s.MaxTokens, SCIMMinMaxTokens), SCIMMaxMaxTokens)
	}
	if s.TokenMaxExpiryDays != nil {
		c.TokenMaxExpiryDays = min(max(*s.TokenMaxExpiryDays, SCIMMinTokenMaxExpiryDays), SCIMMaxTokenMaxExpiryDays)
	}
	if s.RateLimitPerMinute != nil {
		c.RateLimitPerMinute = min(max(*s.RateLimitPerMinute, SCIMMinRateLimitPerMinute), SCIMMaxRateLimitPerMinute)
	}
	if mode, err := NormalizeSCIMDeleteMode(s.DeleteMode); err == nil && mode != "" {
		c.DeleteMode = mode
	}
	return c
}

// WithDefaults returns a copy of s with compiled defaults populated for any
// unset fields.
func (s SCIMSettings) WithDefaults() SCIMSettings {
	eff := s.Effective()
	enabled := eff.Enabled
	maxTokens := eff.MaxTokens
	tokenMaxExpiryDays := eff.TokenMaxExpiryDays
	rateLimit := eff.RateLimitPerMinute
	return SCIMSettings{
		Enabled:            &enabled,
		MaxTokens:          &maxTokens,
		TokenMaxExpiryDays: &tokenMaxExpiryDays,
		RateLimitPerMinute: &rateLimit,
		DeleteMode:         eff.DeleteMode,
	}
}

// NotificationsSettings holds the Layer-1 notification channel configuration.
type NotificationsSettings struct {
	NotificationChannels []config.V1NotificationChannelConfig `json:"notification_channels,omitempty"`
	// SecretVersions records secret-store versions for sensitive params stored
	// in SecretBackend, keyed by channel_id -> param_key -> version (>= 1).
	// DB-only metadata; never exposed in settings.yaml or GET responses.
	SecretVersions map[string]map[string]int `json:"secret_versions,omitempty"`
}

// FederationSettings is the opsettings section struct for federation config.
type FederationSettings struct {
	Enabled          *bool                          `json:"enabled,omitempty"`
	TrustedIssuers   []config.V1TrustedIssuerConfig `json:"trusted_issuers,omitempty"`
	Algorithms       []string                       `json:"algorithms,omitempty"`
	RefreshInterval  string                         `json:"refresh_interval,omitempty"`
	DebounceInterval string                         `json:"debounce_interval,omitempty"`
}

// ArtifactsSettings holds the Layer-1 settings of the artifact service
// (pkg/artifacts). DB-only (runtime state), no settings.yaml
// representation. Every field is optional; an omitted field takes its
// compiled default (see the ArtifactsDefault* constants). Read it through
// Resolve, never field by field, so every reader gets the same validation.
type ArtifactsSettings struct {
	// MaxFileBytes caps the size of one file in an artifact version.
	MaxFileBytes *int64 `json:"max_file_bytes,omitempty"`
	// MaxBundleBytes caps the total size of the files in one version.
	MaxBundleBytes *int64 `json:"max_bundle_bytes,omitempty"`
	// MaxFiles caps the number of files in one version.
	MaxFiles *int `json:"max_files,omitempty"`
	// DefaultRetentionDays is how long an artifact is kept when it has no
	// retention of its own. 0 means forever.
	DefaultRetentionDays *int `json:"default_retention_days,omitempty"`
	// LinkDefaultTTLHours is the lifetime of a share link created without
	// an explicit expiry.
	LinkDefaultTTLHours *int `json:"link_default_ttl_hours,omitempty"`
	// LinkMaxTTLHours is the longest lifetime a share link may be given.
	// Share links always expire.
	LinkMaxTTLHours *int `json:"link_max_ttl_hours,omitempty"`
	// GCGraceHours is how long a blob no live artifact references is kept
	// before the blob sweep deletes it; it is also the window in which a
	// deleted artifact's bytes still exist. At least
	// ArtifactsMinGCGraceHours.
	GCGraceHours *int `json:"gc_grace_hours,omitempty"`
	// RemoteImagesEnabled turns on fetching the remote images a markdown
	// artifact references at publish time.
	RemoteImagesEnabled *bool `json:"remote_images_enabled,omitempty"`
	// RemoteImageMaxCount caps the remote images fetched for one version.
	RemoteImageMaxCount *int `json:"remote_image_max_count,omitempty"`
	// RemoteImageMaxBytes caps the size of one fetched image.
	RemoteImageMaxBytes *int64 `json:"remote_image_max_bytes,omitempty"`
	// RemoteImageFetchTimeoutS is the timeout of one image fetch, in
	// seconds.
	RemoteImageFetchTimeoutS *int `json:"remote_image_fetch_timeout_s,omitempty"`
	// RemoteImageTotalBudgetS bounds the time spent fetching all images of
	// one version, in seconds. At least RemoteImageFetchTimeoutS and at most
	// ArtifactsMaxRemoteImageTotalBudgetS.
	RemoteImageTotalBudgetS *int `json:"remote_image_total_budget_s,omitempty"`
}

// Compiled defaults for ArtifactsSettings.
const (
	ArtifactsDefaultMaxFileBytes    int64 = 32 << 20  // 32 MiB
	ArtifactsDefaultMaxBundleBytes  int64 = 256 << 20 // 256 MiB
	ArtifactsDefaultMaxFiles              = 200
	ArtifactsDefaultRetentionDays         = 0   // never expire
	ArtifactsDefaultLinkTTLHours          = 168 // 7 days
	ArtifactsDefaultLinkMaxTTLHours       = 720 // 30 days
	ArtifactsDefaultGCGraceHours          = 168 // 7 days
	// ArtifactsMinGCGraceHours is the shortest gc_grace_hours accepted.
	ArtifactsMinGCGraceHours = 24

	ArtifactsDefaultRemoteImagesEnabled            = true
	ArtifactsDefaultRemoteImageMaxCount            = 32
	ArtifactsDefaultRemoteImageMaxBytes      int64 = 5 << 20 // 5 MiB
	ArtifactsDefaultRemoteImageFetchTimeoutS       = 10
	ArtifactsDefaultRemoteImageTotalBudgetS        = 30

	// ArtifactsMaxRemoteImageTotalBudgetS caps remote_image_total_budget_s.
	// Remote images are fetched inside the publish request; the publish
	// handler extends its own write deadline by the budget plus a margin, so
	// the hub's server-wide write timeout does not cut the response. The cap
	// bounds how long one publish can hold its request open.
	ArtifactsMaxRemoteImageTotalBudgetS = 60
)

// ArtifactsConfig is the resolved artifact service configuration: every
// field holds its effective value.
type ArtifactsConfig struct {
	MaxFileBytes         int64
	MaxBundleBytes       int64
	MaxFiles             int
	DefaultRetentionDays int
	LinkDefaultTTLHours  int
	LinkMaxTTLHours      int
	GCGraceHours         int

	RemoteImagesEnabled      bool
	RemoteImageMaxCount      int
	RemoteImageMaxBytes      int64
	RemoteImageFetchTimeoutS int
	RemoteImageTotalBudgetS  int
	// RemoteImagesInvalid names the problem when a remote image value is
	// invalid; remote images are then off and the rest of the service runs.
	RemoteImagesInvalid string
	// Malformed is true when the stored document could not be used. The
	// limits are then the compiled defaults and remote images are off.
	Malformed bool
}

// DefaultArtifactsConfig returns the configuration used when the artifacts
// section is absent.
func DefaultArtifactsConfig() ArtifactsConfig {
	return ArtifactsConfig{
		MaxFileBytes:         ArtifactsDefaultMaxFileBytes,
		MaxBundleBytes:       ArtifactsDefaultMaxBundleBytes,
		MaxFiles:             ArtifactsDefaultMaxFiles,
		DefaultRetentionDays: ArtifactsDefaultRetentionDays,
		LinkDefaultTTLHours:  ArtifactsDefaultLinkTTLHours,
		LinkMaxTTLHours:      ArtifactsDefaultLinkMaxTTLHours,
		GCGraceHours:         ArtifactsDefaultGCGraceHours,

		RemoteImagesEnabled:      ArtifactsDefaultRemoteImagesEnabled,
		RemoteImageMaxCount:      ArtifactsDefaultRemoteImageMaxCount,
		RemoteImageMaxBytes:      ArtifactsDefaultRemoteImageMaxBytes,
		RemoteImageFetchTimeoutS: ArtifactsDefaultRemoteImageFetchTimeoutS,
		RemoteImageTotalBudgetS:  ArtifactsDefaultRemoteImageTotalBudgetS,
	}
}

// MalformedArtifactsConfig returns the fail-safe configuration when the
// stored document is unreadable or invalid: compiled-default limits, remote
// images off, and Malformed set.
func MalformedArtifactsConfig() ArtifactsConfig {
	c := DefaultArtifactsConfig()
	c.RemoteImagesEnabled = false
	c.Malformed = true
	return c
}

// Resolve applies compiled defaults to omitted fields and validates the
// result. An invalid service value makes the whole section unusable: it
// returns MalformedArtifactsConfig and an error naming the problem, so the
// service falls back to compiled-default limits rather than running with a
// limit nobody set. An invalid remote image value only turns remote images off
// (RemoteImagesEnabled false, RemoteImagesInvalid set).
//
// Omitted remote image caps default to the smaller of their compiled
// default and the file limits.
//
// Valid service values: every size and count limit and both link TTLs are
// at least 1, retention is at least 0, the blob sweep's grace is at least
// ArtifactsMinGCGraceHours, a file limit does not exceed the
// bundle limit, and the default link TTL does not exceed the maximum.
// Valid remote image values: count, size and both timeouts are at least 1,
// a remote image is no larger than a file, there are no more remote images
// than files, and the budget is at least one fetch timeout and at most
// ArtifactsMaxRemoteImageTotalBudgetS.
func (a ArtifactsSettings) Resolve() (ArtifactsConfig, error) {
	c := DefaultArtifactsConfig()
	if a.MaxFileBytes != nil {
		c.MaxFileBytes = *a.MaxFileBytes
	}
	if a.MaxBundleBytes != nil {
		c.MaxBundleBytes = *a.MaxBundleBytes
	}
	if a.MaxFiles != nil {
		c.MaxFiles = *a.MaxFiles
	}
	if a.DefaultRetentionDays != nil {
		c.DefaultRetentionDays = *a.DefaultRetentionDays
	}
	if a.LinkDefaultTTLHours != nil {
		c.LinkDefaultTTLHours = *a.LinkDefaultTTLHours
	}
	if a.LinkMaxTTLHours != nil {
		c.LinkMaxTTLHours = *a.LinkMaxTTLHours
	}
	if a.GCGraceHours != nil {
		c.GCGraceHours = *a.GCGraceHours
	}
	if a.RemoteImagesEnabled != nil {
		c.RemoteImagesEnabled = *a.RemoteImagesEnabled
	}
	// An absent remote image cap follows a lower file limit, so a document
	// that only lowers max_file_bytes or max_files stays valid.
	if a.RemoteImageMaxCount != nil {
		c.RemoteImageMaxCount = *a.RemoteImageMaxCount
	} else {
		c.RemoteImageMaxCount = min(c.RemoteImageMaxCount, c.MaxFiles)
	}
	if a.RemoteImageMaxBytes != nil {
		c.RemoteImageMaxBytes = *a.RemoteImageMaxBytes
	} else {
		c.RemoteImageMaxBytes = min(c.RemoteImageMaxBytes, c.MaxFileBytes)
	}
	if a.RemoteImageFetchTimeoutS != nil {
		c.RemoteImageFetchTimeoutS = *a.RemoteImageFetchTimeoutS
	}
	if a.RemoteImageTotalBudgetS != nil {
		c.RemoteImageTotalBudgetS = *a.RemoteImageTotalBudgetS
	}

	var err error
	switch {
	case c.MaxFileBytes < 1:
		err = fmt.Errorf("max_file_bytes must be at least 1, got %d", c.MaxFileBytes)
	case c.MaxBundleBytes < 1:
		err = fmt.Errorf("max_bundle_bytes must be at least 1, got %d", c.MaxBundleBytes)
	case c.MaxFiles < 1:
		err = fmt.Errorf("max_files must be at least 1, got %d", c.MaxFiles)
	case c.DefaultRetentionDays < 0:
		err = fmt.Errorf("default_retention_days must be at least 0, got %d", c.DefaultRetentionDays)
	case c.LinkDefaultTTLHours < 1:
		err = fmt.Errorf("link_default_ttl_hours must be at least 1, got %d", c.LinkDefaultTTLHours)
	case c.LinkMaxTTLHours < 1:
		err = fmt.Errorf("link_max_ttl_hours must be at least 1, got %d", c.LinkMaxTTLHours)
	case c.GCGraceHours < ArtifactsMinGCGraceHours:
		err = fmt.Errorf("gc_grace_hours must be at least %d, got %d", ArtifactsMinGCGraceHours, c.GCGraceHours)
	case c.MaxFileBytes > c.MaxBundleBytes:
		err = fmt.Errorf("max_file_bytes (%d) exceeds max_bundle_bytes (%d)", c.MaxFileBytes, c.MaxBundleBytes)
	case c.LinkDefaultTTLHours > c.LinkMaxTTLHours:
		err = fmt.Errorf("link_default_ttl_hours (%d) exceeds link_max_ttl_hours (%d)", c.LinkDefaultTTLHours, c.LinkMaxTTLHours)
	}
	if err != nil {
		return MalformedArtifactsConfig(), fmt.Errorf("artifacts settings: %w", err)
	}

	// An invalid remote image value turns remote images off and leaves the
	// rest of the service running.
	var remoteErr error
	switch {
	case c.RemoteImageMaxCount < 1:
		remoteErr = fmt.Errorf("remote_image_max_count must be at least 1, got %d", c.RemoteImageMaxCount)
	case c.RemoteImageMaxBytes < 1:
		remoteErr = fmt.Errorf("remote_image_max_bytes must be at least 1, got %d", c.RemoteImageMaxBytes)
	case c.RemoteImageFetchTimeoutS < 1:
		remoteErr = fmt.Errorf("remote_image_fetch_timeout_s must be at least 1, got %d", c.RemoteImageFetchTimeoutS)
	case c.RemoteImageTotalBudgetS < 1:
		remoteErr = fmt.Errorf("remote_image_total_budget_s must be at least 1, got %d", c.RemoteImageTotalBudgetS)
	case c.RemoteImageMaxBytes > c.MaxFileBytes:
		remoteErr = fmt.Errorf("remote_image_max_bytes (%d) exceeds max_file_bytes (%d)", c.RemoteImageMaxBytes, c.MaxFileBytes)
	case c.RemoteImageMaxCount > c.MaxFiles:
		remoteErr = fmt.Errorf("remote_image_max_count (%d) exceeds max_files (%d)", c.RemoteImageMaxCount, c.MaxFiles)
	case c.RemoteImageTotalBudgetS < c.RemoteImageFetchTimeoutS:
		remoteErr = fmt.Errorf("remote_image_total_budget_s (%d) is below remote_image_fetch_timeout_s (%d)", c.RemoteImageTotalBudgetS, c.RemoteImageFetchTimeoutS)
	case c.RemoteImageTotalBudgetS > ArtifactsMaxRemoteImageTotalBudgetS:
		remoteErr = fmt.Errorf("remote_image_total_budget_s must be at most %d, got %d", ArtifactsMaxRemoteImageTotalBudgetS, c.RemoteImageTotalBudgetS)
	}
	if remoteErr != nil {
		c.RemoteImagesEnabled = false
		c.RemoteImagesInvalid = remoteErr.Error()
	}
	return c, nil
}

// ParseArtifactsDoc parses and resolves a stored artifacts document. Bytes
// that are not valid JSON, do not unmarshal into ArtifactsSettings, or fail
// Resolve yield MalformedArtifactsConfig and an error. A legacy "enabled" key
// from an older hub is ignored.
func ParseArtifactsDoc(raw json.RawMessage) (ArtifactsConfig, error) {
	if !json.Valid(raw) {
		return MalformedArtifactsConfig(), fmt.Errorf("artifacts settings: invalid JSON")
	}
	var doc ArtifactsSettings
	if err := json.Unmarshal(raw, &doc); err != nil {
		return MalformedArtifactsConfig(), fmt.Errorf("artifacts settings: %w", err)
	}
	return doc.Resolve()
}

// HasLegacyArtifactsEnabledFalse reports whether a stored artifacts JSON
// document carries the retired "enabled" key set to false.
func HasLegacyArtifactsEnabledFalse(raw json.RawMessage) bool {
	var legacy struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return false
	}
	return legacy.Enabled != nil && !*legacy.Enabled
}

// ProjectDefaultsSettings holds Layer-1 project creation defaults.
type ProjectDefaultsSettings struct {
	// DefaultScratchpad controls whether new projects automatically get a
	// "scratchpad" shared directory. When nil (section absent from DB),
	// the compiled default is true (ON).
	DefaultScratchpad *bool `json:"default_scratchpad,omitempty"`
}

// RuntimesSettings holds the Layer-1 runtimes map (map of named runtime configs).
// The entire map is stored as a single JSONB document in hub_settings.
type RuntimesSettings = map[string]config.V1RuntimeConfig

// ProfilesSettings holds the Layer-1 profiles map (map of named profile configs).
// The entire map is stored as a single JSONB document in hub_settings.
type ProfilesSettings = map[string]config.V1ProfileConfig

// HarnessConfigsSettings holds the Layer-1 harness_configs map.
// The entire map is stored as a single JSONB document in hub_settings.
type HarnessConfigsSettings = map[string]config.HarnessConfigEntry

// QuotaSettings holds Layer-1 quota enforcement settings.
type QuotaSettings struct {
	// EnforceBrokerQuotas controls whether max_agents_per_broker is enforced
	// on create. Default true (fail-safe) when absent. When false, usage is
	// still counted (reservations, release, reconcile, backfill all run) —
	// only the reject is skipped (design P1-D5).
	EnforceBrokerQuotas *bool `json:"enforce_broker_quotas,omitempty" koanf:"enforce_broker_quotas"`
}

// HubObservabilitySettings holds the Layer-1 switches for the hub's own
// metrics and trace export (server.hub.observability). A nil switch is
// unset and keeps the rule that applied before the switch existed. Both
// apply at the next hub start.
type HubObservabilitySettings struct {
	MetricsEnabled *bool `json:"metrics_enabled,omitempty"`
	TracingEnabled *bool `json:"tracing_enabled,omitempty"`
}

// GCPIAMSettings holds the Layer-1 GCP service-account permission-check
// settings. Both keys are reloadable: a saved value is applied on every hub
// replica without a restart. Values are validated on save; a stored value
// that is absent or cannot be used resolves to the deploy-time value.
type GCPIAMSettings struct {
	// CheckMode is "off" or "enforce".
	CheckMode string `json:"gcp_iam_check_mode,omitempty"`
	// DenyUnknownPolicy is "fail-open" or "fail-closed".
	DenyUnknownPolicy string `json:"gcp_iam_deny_unknown_policy,omitempty"`
}

// Recognised GCPIAMSettings values.
var (
	GCPIAMCheckModes          = []string{"off", "enforce"}
	GCPIAMDenyUnknownPolicies = []string{"fail-open", "fail-closed"}
)

// AgentSecretsSettings holds Layer-1 hub policy for secrets written by
// agents. UserScopeOnly is nil when unset, meaning agents may write project
// scope as they do today (default false/permissive).
type AgentSecretsSettings struct {
	// UserScopeOnly, when true, restricts agents to writing user (profile)
	// scope secrets only. The hub rejects agent writes at project scope,
	// including harness auth capture. User-originated writes are unaffected
	// (design ptone/scion#2291 §5).
	UserScopeOnly *bool `json:"user_scope_only,omitempty" koanf:"user_scope_only"`
}

// BrokerPolicySettings holds Layer-1 hub policy for Runtime Brokers
// (ptone/scion#7829). AdminManagedOnly is nil when unset (default false).
type BrokerPolicySettings struct {
	// AdminManagedOnly, when true (and experiment hub.admin_managed_brokers is
	// enabled), restricts Runtime Broker registration, attachment, placement,
	// and agent starts to admin-managed brokers.
	AdminManagedOnly *bool `json:"admin_managed_only,omitempty" koanf:"admin_managed_only"`
}

// MessagingSettings holds Layer-1 messaging configuration.
// DB-only (runtime state), no settings.yaml representation.
//
// Stale switch keys (conversation_envelope_switch, conversation_read_switch,
// conversation_write_deny_switch) are ignored on deserialization (Go's
// json.Unmarshal skips unknown fields) and self-clean on first PUT via the
// admin endpoint.
type MessagingSettings struct {
	// CrossProjectMessagingEnabled controls whether agents may communicate
	// across project boundaries on this Hub. Default false (off).
	// This is a security-critical flag requiring revision/ETag concurrency.
	CrossProjectMessagingEnabled *bool `json:"cross_project_messaging_enabled,omitempty"`

	// OffloadThresholdRunes is the rune-count threshold above which an
	// agent-recipient DM body is replaced by a fetch stub at dispatch
	// (ptone/scion#2257, design auto-offload-large-dm §5, §8.1). Compiled
	// default 0 (disabled); negative values are treated as 0. Nothing in
	// Phase 1/2 wires `offload_fetch_by_id` — that setting is added in
	// Phase 3.
	OffloadThresholdRunes *int `json:"offload_threshold_runes,omitempty"`

	// AttachmentDeliveryMaxBytes is the total size of the attachments of one
	// message that has an agent recipient (ptone/scion#4596). A send over it
	// is refused; 0 turns delivery off, and a send with attachments to an
	// agent is then refused. Compiled default 33554432 (32 MiB); negative
	// values are treated as the default.
	AttachmentDeliveryMaxBytes *int64 `json:"attachment_delivery_max_bytes,omitempty"`

	// AttachmentInboxRetentionDays is how long a broker keeps delivered
	// attachments in an agent's ~/.scion/inbox before pruning them
	// (ptone/scion#4596). Compiled default 7; values below 1 are treated
	// as the default.
	AttachmentInboxRetentionDays *int `json:"attachment_inbox_retention_days,omitempty"`

	// FailedMessageRetentionDays is how long a message to an agent whose
	// dispatch failed is kept before the failed-message purge deletes it,
	// with its dependent rows. Compiled default 7; values below 1 are
	// treated as the default.
	FailedMessageRetentionDays *int `json:"failed_message_retention_days,omitempty"`
}

// ProfilingSettings holds the operational switches for in-app profiling.
// DB-only (runtime state), no settings.yaml representation, written through
// PUT /api/v1/admin/profiling. Absent row = everything off.
type ProfilingSettings struct {
	// ReadinessMarks turns on the web client's readiness marks
	// (performance.mark timings for agent data arrival, first visible rows
	// and graph ready). Default false (off).
	ReadinessMarks *bool `json:"readiness_marks,omitempty"`
}

// ExperimentsSettings stores only explicit admin overrides for the
// pkg/experiments registry. An absent key means "use the registry default".
// Absent row = no overrides.
//
// DB-only (runtime state), no settings.yaml representation: experiment names
// contain dots, and koanf uses "." as its key delimiter, so a koanf-backed
// map keyed by experiment name would split "web.agent_edit" into
// nested keys (ptone/scion#2217).
type ExperimentsSettings struct {
	Overrides map[string]bool `json:"overrides,omitempty"`
}

// ParseExperimentsDoc applies exactly the Refresh/Update malformed predicate
// (operational_settings.go): malformed = the raw bytes are not valid JSON, or
// they do not unmarshal into ExperimentsSettings. Schema validity is
// deliberately NOT part of this predicate — a parseable but schema-invalid
// document (e.g. an extra top-level key) is not "malformed" in this sense,
// even though Validate rejects it on write. Refresh and Update keep their
// generic check through sec.New(), which is the same predicate for this
// struct; ReadAuthoritativeExperiments calls this function directly.
func ParseExperimentsDoc(raw json.RawMessage) (doc ExperimentsSettings, malformed bool) {
	if !json.Valid(raw) {
		return ExperimentsSettings{}, true
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ExperimentsSettings{}, true
	}
	return doc, false
}

// BrandingSectionName is the Layer-1 opsettings section name for server.hub.branding.
const BrandingSectionName = "branding"

// UploadsSectionName is the Layer-1 opsettings section name for server.hub.uploads.
const UploadsSectionName = "uploads"

// APIRateLimitsSectionName is the Layer-1 opsettings section name for
// server.hub.api_rate_limits (ptone/scion#302, ptone/scion#13348).
const APIRateLimitsSectionName = "api_rate_limits"

// APIRateLimitsSettings holds Layer-1 per-replica HTTP API rate limits
// (server.hub.api_rate_limits), applied live across replicas via
// OperationalSettings without a Hub restart.
type APIRateLimitsSettings struct {
	HubRequestsPerMinute            *int `json:"hub_requests_per_minute,omitempty"`
	HubBurst                        *int `json:"hub_burst,omitempty"`
	DefaultProjectRequestsPerMinute *int `json:"default_project_requests_per_minute,omitempty"`
	DefaultProjectBurst             *int `json:"default_project_burst,omitempty"`
	MaxProjectRequestsPerMinute     *int `json:"max_project_requests_per_minute,omitempty"`
}

// UploadsSettings holds Layer-1 web upload limits and resumable chunked upload
// settings (server.hub.uploads, ptone/scion#9619 & ptone/scion#8654 §3.11),
// applied live across replicas via OperationalSettings. Every field is
// optional; omitted/nil fields take their compiled defaults.
type UploadsSettings struct {
	MaxAttachmentSize      *int64 `json:"max_attachment_size,omitempty"`
	MaxWorkspaceFileSize   *int64 `json:"max_workspace_file_size,omitempty"`
	ChunkBytes             *int64 `json:"chunk_bytes,omitempty"`
	SessionIdleTTL         string `json:"session_idle_ttl,omitempty"`
	SessionMaxLifetime     string `json:"session_max_lifetime,omitempty"`
	MaxSessionsPerUser     *int   `json:"max_sessions_per_user,omitempty"`
	MaxPendingBytesPerUser *int64 `json:"max_pending_bytes_per_user,omitempty"`
	MaxPendingBytesHub     *int64 `json:"max_pending_bytes_hub,omitempty"`
}

// BrandingSettings holds Layer-1 Hub-wide UI branding configuration
// (server.hub.branding). It embeds config.BrandingConfig to preserve full
// fidelity across settings.yaml, koanf, and the hub_settings DB store.
type BrandingSettings struct {
	config.BrandingConfig
}

// BrandingKoanfPaths lists every koanf path owned by the "branding" section.
var BrandingKoanfPaths = []string{
	"server.hub.branding",
	"server.hub.branding.name",
	"server.hub.branding.short_name",
	"server.hub.branding.subtitle",
	"server.hub.branding.attribution",
	"server.hub.branding.corners",
	"server.hub.branding.font_sans",
	"server.hub.branding.agent_avatars",
	"server.hub.branding.agent_avatar_motion",
	"server.hub.branding.agent_harness_badge",
	"server.hub.branding.agent_model_badge",
	"server.hub.branding.logo",
	"server.hub.branding.logo.light",
	"server.hub.branding.logo.dark",
	"server.hub.branding.icons",
	"server.hub.branding.icons.favicon",
	"server.hub.branding.icons.apple_touch_icon",
	"server.hub.branding.icons.icon_192",
	"server.hub.branding.icons.icon_512",
	"server.hub.branding.icons.icon_maskable_512",
	"server.hub.branding.harness_icons",
	"server.hub.branding.accent_color",
	"server.hub.branding.palette_mode",
	"server.hub.branding.palette",
	"server.hub.branding.palette.primary",
	"server.hub.branding.palette.neutral",
	"server.hub.branding.palette.success",
	"server.hub.branding.palette.warning",
	"server.hub.branding.palette.danger",
	"server.hub.branding.palette.light",
	"server.hub.branding.palette.light.bg",
	"server.hub.branding.palette.light.bg_subtle",
	"server.hub.branding.palette.light.surface",
	"server.hub.branding.palette.light.surface_raised",
	"server.hub.branding.palette.light.text",
	"server.hub.branding.palette.light.text_secondary",
	"server.hub.branding.palette.light.text_muted",
	"server.hub.branding.palette.light.border",
	"server.hub.branding.palette.light.primary",
	"server.hub.branding.palette.light.primary_hover",
	"server.hub.branding.palette.light.primary_active",
	"server.hub.branding.palette.light.primary_text",
	"server.hub.branding.palette.dark",
	"server.hub.branding.palette.dark.bg",
	"server.hub.branding.palette.dark.bg_subtle",
	"server.hub.branding.palette.dark.surface",
	"server.hub.branding.palette.dark.surface_raised",
	"server.hub.branding.palette.dark.text",
	"server.hub.branding.palette.dark.text_secondary",
	"server.hub.branding.palette.dark.text_muted",
	"server.hub.branding.palette.dark.border",
	"server.hub.branding.palette.dark.primary",
	"server.hub.branding.palette.dark.primary_hover",
	"server.hub.branding.palette.dark.primary_active",
	"server.hub.branding.palette.dark.primary_text",
}
