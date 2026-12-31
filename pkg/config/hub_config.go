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

package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/cloudrunenv"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
	yamlv3 "gopkg.in/yaml.v3"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
)

// HubServerConfig holds configuration for the Hub API server.
type HubServerConfig struct {
	Port         int           `json:"port" yaml:"port" koanf:"port"`
	Host         string        `json:"host" yaml:"host" koanf:"host"`
	ReadTimeout  time.Duration `json:"readTimeout" yaml:"readTimeout" koanf:"readTimeout"`
	WriteTimeout time.Duration `json:"writeTimeout" yaml:"writeTimeout" koanf:"writeTimeout"`

	// Endpoint is the public-facing URL for this Hub (e.g., "https://hub.example.com").
	// This is passed to agents so they know where to report status updates.
	// If empty, agents won't be able to call back to the Hub.
	Endpoint string `json:"endpoint" yaml:"endpoint" koanf:"endpoint"`

	// AgentEndpoint optionally overrides Endpoint for the sole purpose of the
	// SCION_HUB_ENDPOINT value injected into dispatched agents. Use this when
	// agents must reach the Hub on a different address than users (e.g. an
	// internal VPC URL), while invite links, chat-bridge links, the OIDC
	// issuer default, and the cloudrun_invoker audience default continue to
	// use Endpoint. It is injected into agents on every runtime broker
	// attached to this Hub, including remote brokers — see the settings
	// reference before setting it. When unset, agents receive the Hub's
	// regular endpoint (Endpoint, or the endpoint the Hub resolves when
	// Endpoint is unset). When set, it must be scheme://host[:port] only —
	// see ValidateAgentEndpoint, which also returns the normalized form that
	// should be stored back into this field.
	AgentEndpoint string `json:"agentEndpoint,omitempty" yaml:"agentEndpoint,omitempty" koanf:"agentEndpoint"`

	// InternalURL (server.hub.internal_url) optionally sets the Hub URL
	// that hub-managed broker plugins call the Hub API on (their hub_url),
	// for deployments where the public URL (Endpoint) goes through an auth
	// or reverse proxy the plugins cannot pass. Plugins keep building
	// user-facing links from the public URL, handed to them as public_url.
	// It is not a public endpoint and no other use reads it. When unset,
	// hub_url is the public URL. Operator-only (file or environment); see
	// ValidateHubInternalURL for the accepted form (ptone/scion#555).
	InternalURL string `json:"internalUrl,omitempty" yaml:"internalUrl,omitempty" koanf:"internalUrl"`

	// CORS settings
	CORSEnabled        bool     `json:"corsEnabled" yaml:"corsEnabled" koanf:"corsEnabled"`
	CORSAllowedOrigins []string `json:"corsAllowedOrigins" yaml:"corsAllowedOrigins" koanf:"corsAllowedOrigins"`
	CORSAllowedMethods []string `json:"corsAllowedMethods" yaml:"corsAllowedMethods" koanf:"corsAllowedMethods"`
	CORSAllowedHeaders []string `json:"corsAllowedHeaders" yaml:"corsAllowedHeaders" koanf:"corsAllowedHeaders"`
	CORSMaxAge         int      `json:"corsMaxAge" yaml:"corsMaxAge" koanf:"corsMaxAge"`

	// AdminEmails is a list of email addresses to auto-promote to admin role.
	AdminEmails []string `json:"adminEmails" yaml:"adminEmails" koanf:"adminEmails"`

	// AllowedImportSources (server.hub.allowed_import_sources) lists the
	// sources, beyond https://github.com URLs, that a hosted Hub may fetch when
	// it imports or discovers templates and harness-configs: https:// URL
	// prefixes and Cloud Storage prefixes (gs://<bucket>/<prefix>). See
	// CheckHubImportSource and NormalizeAllowedImportSources. Operator-only
	// (settings file only, no env); read once at startup.
	AllowedImportSources []string `json:"allowedImportSources,omitempty" yaml:"allowedImportSources,omitempty" koanf:"allowedImportSources"`

	// AllowedCloneHosts (server.hub.allowed_clone_hosts) optionally restricts
	// which Git hosts (and optionally owner/group prefixes) the Hub may clone
	// from at project create. Unset/empty preserves the default behaviour (all
	// https, ssh, and git hosts accepted by provision.CheckHostCloneURL).
	// See CheckCloneHostAllowed and NormalizeAllowedCloneHosts. Operator-only
	// (settings file only, no env); read once at startup.
	AllowedCloneHosts []string `json:"allowedCloneHosts,omitempty" yaml:"allowedCloneHosts,omitempty" koanf:"allowedCloneHosts"`

	// ImportFetchMaxConcurrent (server.hub.import_fetch_max_concurrent) caps
	// concurrent remote import fetches running hub-wide at once (0 = hub default).
	// Read once at startup.
	ImportFetchMaxConcurrent int `json:"importFetchMaxConcurrent,omitempty" yaml:"importFetchMaxConcurrent,omitempty" koanf:"importFetchMaxConcurrent"`

	// Experiments (server.hub.experiments) seeds initial hub-wide experiment
	// overrides into the Hub database at startup when no admin-managed
	// overrides exist. Merged with SCION_SEED_SERVER_HUB_EXPERIMENTS (env wins
	// over YAML). Uses koanf:"-" because experiment names contain dots and
	// settings.yaml decodes directly via yaml.v3.
	Experiments map[string]bool `json:"experiments,omitempty" yaml:"experiments,omitempty" koanf:"-"`

	// SoftDeleteRetention is how long soft-deleted agents are retained before purging.
	// Zero means soft-delete is disabled (hard-delete immediately).
	SoftDeleteRetention time.Duration `json:"softDeleteRetention" yaml:"softDeleteRetention" koanf:"softDeleteRetention"`

	// SoftDeleteRetainFiles controls whether workspace files are preserved during soft-delete.
	// When true, the broker skips file cleanup for soft-deleted agents.
	SoftDeleteRetainFiles bool `json:"softDeleteRetainFiles" yaml:"softDeleteRetainFiles" koanf:"softDeleteRetainFiles"`

	// AuditRetentionDays is the number of days to retain mutation audit records
	// in the Hub database. Nil means unset (Hub defaults to 90 days); explicit
	// 0 disables automatic cleanup (retain indefinitely); negative values are
	// rejected at Hub startup.
	AuditRetentionDays *int `json:"auditRetentionDays,omitempty" yaml:"auditRetentionDays,omitempty" koanf:"auditRetentionDays"`

	// Chat holds web chat server limits (settings server.hub.chat).
	Chat HubChatConfig `json:"chat" yaml:"chat" koanf:"chat"`

	// Uploads holds web upload limits (settings server.hub.uploads).
	Uploads HubUploadsConfig `json:"uploads" yaml:"uploads" koanf:"uploads"`

	// HubID is a unique identifier for this hub instance.
	// Used to namespace secrets and other hub-scoped resources in shared GCP projects.
	// Defaults to sha256(hostname)[:12] if not set.
	HubID string `json:"hubId" yaml:"hubId" koanf:"hubId"`

	// HubName names this hub in HA deployments: a lowercase DNS label
	// (HubNamePattern) used in log labels, telemetry and secret labels.
	// All nodes in a cluster should share the same hub_name.
	// Defaults to os.Hostname() if not set.
	HubName string `json:"hubName,omitempty" yaml:"hubName,omitempty" koanf:"hubName"`

	// HubClass is server.hub.class: the deploy-time class of this hub. The
	// only recognised value is HubClassTest; empty (the default) means the
	// hub is not a test hub. It is read once at startup by the test admin
	// tier gate and is never writable through the settings API in any mode
	// (see pkg/hub neverAPIWritableSettingsKeys).
	HubClass string `json:"class,omitempty" yaml:"class,omitempty" koanf:"class"`

	// HA is server.hub.ha (HubHAKey): explicitly marks this hub as a
	// multi-instance HA deployment, enabling hosted-HA startup guards and
	// Conduit HA requirements regardless of database driver. Read once at
	// startup from the settings file or environment (SCION_SERVER_HUB_HA);
	// default false, never writable through the settings API in any mode.
	HA bool `json:"ha,omitempty" yaml:"ha,omitempty" koanf:"ha"`

	// TestIdentities is server.hub.test_identities: startup-only settings of
	// hub-issued test identities, such as the workload issuer allowlist
	// (ptone/scion#4240, phase X2). Like HubClass it is never writable
	// through the settings API in any mode.
	TestIdentities *TestIdentitiesConfig `json:"testIdentities,omitempty" yaml:"testIdentities,omitempty" koanf:"testIdentities"`

	// ContentURL is server.hub.content_url (ContentURLKey): the hub's content
	// host, a second public origin on which shared artifacts are served.
	// Empty serves them on the hub endpoint. See ValidateContentURL.
	ContentURL string `json:"contentUrl,omitempty" yaml:"contentUrl,omitempty" koanf:"contentUrl"`

	// ContentURLAllowSameSite is server.hub.content_url_allow_same_site
	// (ContentURLAllowSameSiteKey): the override that lets ContentURL be on
	// the hub endpoint's registrable domain, which is refused without it.
	ContentURLAllowSameSite bool `json:"contentUrlAllowSameSite,omitempty" yaml:"contentUrlAllowSameSite,omitempty" koanf:"contentUrlAllowSameSite"`

	// PublicIngress is server.hub.public_ingress (HubPublicIngressKey):
	// operator-only configuration for the public unauthenticated ingress
	// origin on the shared :8080 listener (ptone/scion#11037).
	PublicIngress PublicIngressConfig `json:"publicIngress,omitempty" yaml:"publicIngress,omitempty" koanf:"publicIngress"`

	// MonitoringDashboardURL is an optional absolute http(s) URL of an
	// external monitoring dashboard for this hub. The Health page links to
	// it when set. See ValidateMonitoringDashboardURL.
	MonitoringDashboardURL string `json:"monitoringDashboardUrl,omitempty" yaml:"monitoringDashboardUrl,omitempty" koanf:"monitoringDashboardUrl"`

	// GCPProjectID is the GCP project ID used for minting service accounts.
	// If empty, auto-detected from the metadata server when running on GCE/Cloud Run.
	GCPProjectID string `json:"gcpProjectId,omitempty" yaml:"gcpProjectId,omitempty" koanf:"gcpProjectId"`

	// GCPAmbientIdentity is server.hub.gcp_ambient_identity
	// (HubGCPAmbientIdentityKey): controls whether the Hub probes ambient GCP
	// Application Default Credentials at startup for GCP agent identity
	// features (token generation, service-account minting, and Policy
	// Troubleshooter actAs checks). Nil means unset (defaults to false on
	// workstation and test-class hubs, true on other hosted hubs). Explicit
	// true or false overrides the default in every mode. Read once at startup
	// from the settings file or environment (SCION_SERVER_HUB_GCPAMBIENTIDENTITY);
	// never writable through the settings API in any mode.
	GCPAmbientIdentity *bool `json:"gcpAmbientIdentity,omitempty" yaml:"gcpAmbientIdentity,omitempty" koanf:"gcpAmbientIdentity"`

	// GCPIAMCheckMode controls whether IAM actAs permission is checked when
	// binding a GCP service account to an agent.
	//
	// "off"     — no check; any member who can see the SA can assign it (default)
	// "enforce" — Policy Troubleshooter checks actAs; denials are enforced
	//
	// Default is "off" per Q1. When set to "enforce", the Hub SA must have
	// roles/iam.securityReviewer on the org or project containing any SA
	// that will be assigned. See the release notes for group-binding limitations.
	GCPIAMCheckMode string `json:"gcpIamCheckMode,omitempty" yaml:"gcpIamCheckMode,omitempty" koanf:"gcpIamCheckMode"`

	// GCPIAMDenyUnknownPolicy controls behavior when the Policy Troubleshooter
	// cannot evaluate deny policies (e.g., Hub SA lacks org-level permissions).
	// "fail-open" (default): if allow is granted and deny is unknown, treat as
	// allowed. "fail-closed": treat as indeterminate (denied).
	GCPIAMDenyUnknownPolicy string `json:"gcpIamDenyUnknownPolicy,omitempty" yaml:"gcpIamDenyUnknownPolicy,omitempty" koanf:"gcpIamDenyUnknownPolicy"`

	// AutoSuspendStalled controls whether stalled agents are automatically
	// suspended (container stopped, phase set to "suspended"). Default: false.
	AutoSuspendStalled bool `json:"autoSuspendStalled" yaml:"autoSuspendStalled" koanf:"autoSuspendStalled"`

	// StalledThreshold is how long an agent can go without activity events
	// before being marked as stalled. Default: 5 minutes.
	StalledThreshold time.Duration `json:"stalledThreshold" yaml:"stalledThreshold" koanf:"stalledThreshold"`

	// AutoSuspendIdle controls whether agents holding a suspend-eligible
	// activity (idle, completed, harness_error) are automatically suspended
	// once IdleSuspendAfter has elapsed. Default: false.
	AutoSuspendIdle bool `json:"autoSuspendIdle" yaml:"autoSuspendIdle" koanf:"autoSuspendIdle"`

	// IdleSuspendAfter is how long an agent must hold a suspend-eligible
	// activity before idle auto-suspend applies. Default: 15 minutes
	// (minimum 5 minutes).
	IdleSuspendAfter time.Duration `json:"idleSuspendAfter" yaml:"idleSuspendAfter" koanf:"idleSuspendAfter"`

	// AutoShutoffEnabled controls whether running agents are automatically
	// stopped once per local day at AutoShutoffTime in AutoShutoffTimezone.
	// Stop-only (agents do not auto-wake). Default: false.
	AutoShutoffEnabled bool `json:"autoShutoffEnabled" yaml:"autoShutoffEnabled" koanf:"autoShutoffEnabled"`

	// AutoShutoffTime is the local 24-hour HH:MM time (00:00..23:59) at which
	// automatic end-of-day agent shut-off runs.
	AutoShutoffTime string `json:"autoShutoffTime" yaml:"autoShutoffTime" koanf:"autoShutoffTime"`

	// AutoShutoffTimezone is the portable IANA timezone name (e.g.
	// "America/Edmonton", "UTC") for AutoShutoffTime.
	AutoShutoffTimezone string `json:"autoShutoffTimezone" yaml:"autoShutoffTimezone" koanf:"autoShutoffTimezone"`

	// AutoShutoffExemptProjects lists project IDs exempted from automatic
	// end-of-day agent shut-off.
	AutoShutoffExemptProjects []string `json:"autoShutoffExemptProjects" yaml:"autoShutoffExemptProjects" koanf:"autoShutoffExemptProjects"`

	// BackgroundLivenessCapLocal caps how long a low-CPU post-startup
	// background process keeps a local-runtime agent (docker, podman,
	// container) from auto-suspending after its last activity/CPU work.
	// Nil means default (2h); 0 disables.
	BackgroundLivenessCapLocal *time.Duration `json:"backgroundLivenessCapLocal,omitempty" yaml:"backgroundLivenessCapLocal,omitempty" koanf:"backgroundLivenessCapLocal"`

	// BackgroundLivenessCapReserved caps how long a low-CPU post-startup
	// background process keeps a reserving/billed-runtime agent (kubernetes,
	// cloudrun, substrate) from auto-suspending after its last activity/CPU
	// work. Nil means default (30m); 0 disables.
	BackgroundLivenessCapReserved *time.Duration `json:"backgroundLivenessCapReserved,omitempty" yaml:"backgroundLivenessCapReserved,omitempty" koanf:"backgroundLivenessCapReserved"`

	// MissingAgentGrace is how long a running agent must be continuously
	// absent from its runtime broker's complete heartbeat inventory before
	// the Hub marks it phase=error with exit reason container_missing.
	// Default: 3 minutes (minimum 1 minute).
	MissingAgentGrace time.Duration `json:"missingAgentGrace" yaml:"missingAgentGrace" koanf:"missingAgentGrace"`

	// MessageReadyHold bounds how long a message held awaiting agent harness
	// readiness (hold_kind=ready) waits before expiring to failed.
	// Default: 5 minutes (ptone/scion#10319).
	MessageReadyHold time.Duration `json:"messageReadyHold" yaml:"messageReadyHold" koanf:"messageReadyHold"`

	// --- Start claim (every agent start runs under an owned, leased claim) ---

	// StartClaimLeaseTTL is the claim lease; renewed every third of it.
	// Default 90s (30s to 5m).
	StartClaimLeaseTTL time.Duration `json:"startClaimLeaseTtl" yaml:"startClaimLeaseTtl" koanf:"startClaimLeaseTtl"`
	// StartMaxDuration is the hard deadline on any start. Default 12m
	// (minimum 11m).
	StartMaxDuration time.Duration `json:"startMaxDuration" yaml:"startMaxDuration" koanf:"startMaxDuration"`
	// StartUnconfirmedHold bounds how long a start with an unknown outcome
	// blocks other starts. Default 17m (minimum 16m).
	StartUnconfirmedHold time.Duration `json:"startUnconfirmedHold" yaml:"startUnconfirmedHold" koanf:"startUnconfirmedHold"`
	// StartCreateUnconfirmedHold is StartUnconfirmedHold for a new agent's
	// create-and-start. Default 16m (16m up to StartUnconfirmedHold).
	StartCreateUnconfirmedHold time.Duration `json:"startCreateUnconfirmedHold" yaml:"startCreateUnconfirmedHold" koanf:"startCreateUnconfirmedHold"`

	// DisableLegacyStorageFallback disables the legacy un-namespaced storage
	// path fallback introduced during GCS namespace migration. When true,
	// only hub-scoped paths are checked; legacy paths are never consulted.
	// Enable this after all resources have been migrated to namespaced paths.
	DisableLegacyStorageFallback bool `json:"disableLegacyStorageFallback" yaml:"disableLegacyStorageFallback" koanf:"disableLegacyStorageFallback"`

	// --- Async agent create (design §3.7) ---

	// PerfTrace turns on per-request performance tracing (phase timings,
	// authorization store-call and decision-audit counts, DB pool waits).
	// Off by default; observe only; read at startup.
	PerfTrace bool `json:"perfTrace" yaml:"perfTrace" koanf:"perfTrace"`

	// CSPReportRawSamples adds each browser policy report's sample to its
	// csp_violation log record. Off by default (a sample can hold page
	// content); for diagnosis; read at startup.
	CSPReportRawSamples bool `json:"cspReportRawSamples" yaml:"cspReportRawSamples" koanf:"cspReportRawSamples"`

	// MembershipSweepReportOnly puts the membership-standing sweep in
	// report-only mode: it logs and audits the agents it would hold and
	// stop, and holds and stops none of them. Off by default (the sweep
	// enforces); read at startup. Meant for the first boot after an upgrade.
	MembershipSweepReportOnly bool `json:"membershipSweepReportOnly" yaml:"membershipSweepReportOnly" koanf:"membershipSweepReportOnly"`

	// LaunchTimeout is the whole-launch budget from BeginLaunch (design
	// §3.10). Default 5 minutes. The Hub reaper ends every in-flight launch
	// between this deadline and +15s; the broker aborts 20s before it. The
	// API advertises the remaining budget (`launch.remainingSeconds`, design
	// §3.2), and the CLI sizes its default launch wait from it.
	LaunchTimeout time.Duration `json:"launchTimeout" yaml:"launchTimeout" koanf:"launchTimeout"`

	// LaunchKeepaliveSeconds is the broker keepalive interval, in seconds
	// (design §3.7). It is sent to the broker as launchKeepaliveSeconds in
	// each asynchronous create request, and sets the reaper's staleness
	// window (8x this value). Default 15.
	LaunchKeepaliveSeconds int `json:"launchKeepaliveSeconds" yaml:"launchKeepaliveSeconds" koanf:"launchKeepaliveSeconds"`

	// Conduit holds the conduit relay and grant settings (validated by
	// HubConduitConfig.Validate at startup).
	Conduit HubConduitConfig `json:"conduit" yaml:"conduit" koanf:"conduit"`

	// PortProxy holds the agent port proxy settings (validated by
	// HubPortProxyConfig.Validate at startup).
	PortProxy HubPortProxyConfig `json:"portProxy" yaml:"portProxy" koanf:"portProxy"`

	// SSE holds the browser events stream settings (validated by
	// HubSSEConfig.Validate at startup; ptone/scion#5230).
	SSE HubSSEConfig `json:"sse" yaml:"sse" koanf:"sse"`

	// PlatformRequestTimeout is the request timeout of the platform in
	// front of the hub, for example the Cloud Run service timeout ("" =
	// none declared). When set it clamps the events stream maximum age and
	// the conduit session lifetime cap to PlatformTimeoutShare of it
	// (validated by ValidatePlatformRequestTimeout at startup;
	// ptone/scion#5230, ptone/scion#5245).
	PlatformRequestTimeout string `json:"platformRequestTimeout,omitempty" yaml:"platformRequestTimeout,omitempty" koanf:"platformRequestTimeout"`

	// Observability holds the hub's own metrics and trace export switches
	// (server.hub.observability). Read at startup; changes need a restart.
	Observability HubObservabilityConfig `json:"observability" yaml:"observability" koanf:"observability"`

	// SystemOne holds Hub-wide System One rule evaluation settings
	// (server.hub.system_one).
	SystemOne HubSystemOneConfig `json:"systemOne" yaml:"systemOne" koanf:"systemOne"`

	// Branding holds Hub-wide UI branding settings (server.hub.branding).
	// Reloadable at runtime via OperationalSettings.
	Branding BrandingConfig `json:"branding,omitempty" yaml:"branding,omitempty" koanf:"branding"`

	// Schedules holds the limits on recurring schedules
	// (server.hub.schedules). Read at startup.
	Schedules HubSchedulesConfig `json:"schedules" yaml:"schedules" koanf:"schedules"`

	// ProjectBundles holds Hub-configurable size, count, and timeout limits
	// for project template bundle export and import (server.hub.project_bundles
	// / server.hub.projectBundles). Read at startup.
	ProjectBundles HubProjectBundlesConfig `json:"projectBundles" yaml:"projectBundles" koanf:"projectBundles"`

	// DefaultMessageMode is server.hub.default_message_mode: the message
	// mode of a new agent when neither the create request, its template nor
	// its parent agent sets one. Empty means "project", the built-in
	// default. See ValidateDefaultMessageMode for the accepted values.
	DefaultMessageMode string `json:"defaultMessageMode,omitempty" yaml:"defaultMessageMode,omitempty" koanf:"defaultMessageMode"`

	// ImageDigestsFile is server.hub.image_digests_file: path to the
	// deploy-time JSON manifest of pinned bundled scion-* image digests
	// (ptone/scion#6858 Phase 4). Read once at startup; overridden by
	// SCION_IMAGE_DIGESTS_FILE. Operator-only (never API-writable).
	ImageDigestsFile string `json:"imageDigestsFile,omitempty" yaml:"imageDigestsFile,omitempty" koanf:"imageDigestsFile"`

	// InitFirewall configures the hub-wide operator-authoritative egress
	// firewall policy sent on every broker dispatch and unioned with the
	// broker's own policy when an agent opts into SCION_INIT_FIREWALL.
	InitFirewall *InitFirewallConfig `json:"initFirewall,omitempty" yaml:"initFirewall,omitempty" koanf:"initFirewall"`
}

// defaultMessageModeValues are the values server.hub.default_message_mode
// accepts. "hub" is not one of them: hub mode reaches agents in other
// projects and must be granted per agent, never by a hub-wide default.
var defaultMessageModeValues = []string{"none", "owner", "direct", "tree", "project"}

// ValidateDefaultMessageMode checks server.hub.default_message_mode. Empty
// (unset) is valid and means "project".
func ValidateDefaultMessageMode(mode string) error {
	if mode == "" {
		return nil
	}
	for _, v := range defaultMessageModeValues {
		if mode == v {
			return nil
		}
	}
	if repl, retired := api.RetiredMessageModeHint(mode); retired {
		return fmt.Errorf("invalid server.hub.default_message_mode %q (%q was renamed to %q): must be one of %s",
			mode, mode, repl, strings.Join(defaultMessageModeValues, ", "))
	}
	return fmt.Errorf("invalid server.hub.default_message_mode %q: must be one of %s", mode, strings.Join(defaultMessageModeValues, ", "))
}

// DefaultHubID generates a deterministic hub instance ID from the machine hostname.
// The ID is a 12-character hex string derived from SHA-256 of the hostname.
func DefaultHubID() string {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}
	h := sha256.Sum256([]byte(hostname))
	return hex.EncodeToString(h[:6]) // 12 hex chars
}

// hubIDFileName is the name of the file used to persist the derived hub ID
// across restarts in workstation mode.
const hubIDFileName = "hub-id"

// ReadPersistedHubID returns the hub ID persisted in the global directory's
// hub-id file (what PersistentHubID reads and writes), or "" when there is
// none or it cannot be read. It never writes.
func ReadPersistedHubID() string {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(globalDir, hubIDFileName))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// PersistentHubID returns the hub instance ID, persisting the derived value to
// disk on first call so that subsequent startups use the same ID even if the
// machine hostname changes (e.g. DHCP, OS update, migration). The file is
// stored at ~/.scion/hub-id.
//
// If the file already exists the stored ID is returned and a drift check is
// performed: when the current hostname-derived ID differs from the stored
// value, a warning is logged with both values so the operator can decide
// whether to update the persisted file.
//
// If the global config directory cannot be resolved, or the file cannot be
// read/written, the function falls back to DefaultHubID() (the prior behavior)
// and logs a warning.
//
// A call that persists the id (the first one, with no id file yet) takes the
// settings lock for the global directory (LockSettingsDir), which is not
// re-entrant: it must not run while the caller holds that lock, or it fails
// after the lock's wait and falls back as above.
func PersistentHubID() string {
	globalDir, err := GetGlobalDir()
	if err != nil {
		slog.Warn("hub_id: cannot resolve global config directory; falling back to hostname-derived ID",
			"error", err)
		return DefaultHubID()
	}

	filePath := filepath.Join(globalDir, hubIDFileName)

	// Try to read the persisted ID.
	data, err := os.ReadFile(filePath)
	if err == nil {
		stored := strings.TrimSpace(string(data))
		if stored != "" {
			// Drift check: warn if the hostname-derived ID no longer matches.
			current := DefaultHubID()
			if current != stored {
				hostname, _ := os.Hostname()
				slog.Warn("hub_id: hostname-derived ID differs from persisted ID; "+
					"using persisted value — if this host was intentionally renamed, "+
					"update or remove "+filePath,
					"persisted_hub_id", stored,
					"computed_hub_id", current,
					"hostname", hostname,
				)
			}
			return stored
		}
	}

	// First boot (or file missing/empty): compute, persist, and return.
	id := DefaultHubID()

	// Ensure the directory exists: missing components are created private
	// (mode 0700; on Windows an owner-only ACL). An existing directory is
	// left as it is.
	tree, err := privatefs.OpenTree(globalDir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		slog.Warn("hub_id: cannot create config directory; hub_id will not be persisted",
			"dir", globalDir, "error", err)
		return id
	}
	_ = tree.Close()

	if stored, err := persistHubIDOnce(filePath, id); err != nil {
		slog.Warn("hub_id: failed to persist hub_id; future hostname changes may re-namespace secrets",
			"path", filePath, "error", err)
	} else if stored != id {
		// Another process persisted an id first; use it.
		return stored
	} else {
		slog.Info("hub_id: persisted auto-generated hub_id for workstation stability",
			"hub_id", id, "path", filePath)
	}

	return id
}

// persistHubIDOnce writes id to path unless another process has already
// written a non-empty id there, and returns the id that is now persisted.
// It runs under the settings lock for path's directory (LockSettingsDir), so
// two first runs agree on one id even where hard links are not supported or
// an earlier interrupted write left an empty file. The content is written
// to a temporary file and then linked into place (where hard links are not
// supported, the file is created exclusively instead), so a reader never
// sees a partial file in the usual case; an existing empty file is replaced
// atomically. PersistentHubID, its only caller, never holds the settings
// lock.
func persistHubIDOnce(path, id string) (string, error) {
	dir := filepath.Dir(path)
	lock, err := LockSettingsDir(dir)
	if err != nil {
		return "", err
	}
	defer lock.Unlock()

	if stored, err := readStoredHubID(path); err != nil || stored != "" {
		return stored, err
	}
	data := []byte(id + "\n")
	if _, err := os.Lstat(path); err == nil {
		// An empty file from an earlier interrupted write: replace it.
		if err := writeFileAtomicMode(path, data, 0600); err != nil {
			return "", err
		}
		return id, nil
	}
	// The temporary file is created private (mode 0600; on Windows an
	// owner-only ACL set at creation) and linked into place while it is
	// still open; the link shares its protection. The temporary name is
	// then deleted through the handle, never by name.
	tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{})
	if err != nil {
		return "", err
	}
	defer func() { _ = tree.Close() }()
	tmp, _, err := tree.CreateTemp("", "."+filepath.Base(path)+".tmp-*", privatefs.Private)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = tree.RemoveOpen(tmp)
		_ = tmp.Close()
	}()
	if _, err := tmp.Write(data); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	err = linkFile(tmp.Name(), path)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		// No hard links here: create the file exclusively instead.
		err = createFileExclusive(tree, path, data, 0600)
	}
	if errors.Is(err, fs.ErrExist) {
		// Written meanwhile by a writer outside the lock (a hand edit):
		// keep what is there.
		return readStoredHubID(path)
	}
	if err != nil {
		return "", err
	}
	return id, syncDir(dir)
}

// readStoredHubID returns the trimmed id in the hub id file at path, or ""
// when the file is missing or empty.
func readStoredHubID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// linkFile is os.Link. It is a variable so tests can simulate a file
// system without hard links.
var linkFile = os.Link

// createFileExclusive writes data to a new file at path, in tree (anchored
// at path's directory), failing with an error wrapping fs.ErrExist if path
// already exists. The file gets the protection of mode (privatefs.ForMode):
// for 0600, mode 0600 even under a umask stricter than 077, and on Windows
// an owner-only ACL set at creation. A partial
// file is deleted through its own handle.
func createFileExclusive(tree *privatefs.Tree, path string, data []byte, mode os.FileMode) error {
	f, err := tree.Create(filepath.Base(path), true, privatefs.ForMode(mode))
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = tree.RemoveOpen(f)
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = tree.RemoveOpen(f)
		_ = f.Close()
		return err
	}
	return f.Close()
}

// HubIDEnvVar is the environment equivalent of server.hub.hub_id. Set, it
// pins the hub id like the settings key does (ResolveHubIDFromEnv reads it
// directly, and the SCION_SERVER_ overlay also maps it onto HubServerConfig.HubID).
const HubIDEnvVar = "SCION_SERVER_HUB_HUBID"

// resolvedHubIDOnce guards the one-time computation of the fallback hub ID
// (from K_SERVICE or hostname). The result is cached because ResolveHubIDFromEnv
// is called multiple times during startup and the inputs (hostname, K_SERVICE)
// do not change within a process lifetime.
var (
	resolvedHubIDOnce  sync.Once
	resolvedHubIDValue string
)

// ResolveHubIDFromEnv resolves the hub instance ID from environment variables
// without requiring a loaded config struct. It checks, in order:
//  1. SCION_SERVER_HUB_HUBID env var (explicit override)
//  2. K_SERVICE env var (Cloud Run — derives a stable ID from the service name
//     instead of the hostname, which changes per instance/revision)
//  3. PersistentHubID() fallback (workstation — hostname-derived, persisted to disk)
//
// The derived fallback (steps 2–3) is cached after first computation to avoid
// redundant os.Hostname() + SHA256 calls on repeated invocations during startup.
//
// This function is safe to call during early startup before the full config is
// loaded. For post-config resolution, use HubServerConfig.ResolveHubID() which
// additionally checks the struct-level HubID field.
//
// Its first call can persist the id through PersistentHubID, which takes the
// settings lock for the global directory: it must not run while the caller
// holds that lock (see PersistentHubID).
func ResolveHubIDFromEnv() string {
	// Explicit env var takes precedence and is not cached (it's a cheap lookup).
	if v := os.Getenv(HubIDEnvVar); v != "" {
		return v
	}
	resolvedHubIDOnce.Do(func() {
		if kService := cloudrunenv.ServiceName(); kService != "" {
			slog.Warn("hub_id not explicitly configured on Cloud Run; deriving from K_SERVICE — set server.hub.hub_id in settings.yaml for stability",
				"k_service", kService)
			h := sha256.Sum256([]byte(kService))
			resolvedHubIDValue = hex.EncodeToString(h[:6])
		} else {
			resolvedHubIDValue = PersistentHubID()
		}
	})
	return resolvedHubIDValue
}

// ResolveHubID returns the configured HubID if set, otherwise delegates to
// ResolveHubIDFromEnv for environment-aware fallback (K_SERVICE on Cloud Run,
// PersistentHubID on workstations).
func (c *HubServerConfig) ResolveHubID() string {
	if c.HubID != "" {
		return c.HubID
	}
	return ResolveHubIDFromEnv()
}

// ResolveHubIDFromEnvReadOnly mirrors ResolveHubIDFromEnv's environment
// fallback precedence (SCION_SERVER_HUB_HUBID, then K_SERVICE, then the
// persisted workstation ID) but never derives-and-persists a fresh ID to
// disk (ptone/scion#2152 round-3 review finding 1). It reports ok=false when
// the only way to resolve an ID would be to create ~/.scion/hub-id for the
// first time via PersistentHubID — a write a read-only caller (e.g.
// `hub secret migrate --dry-run`) must not perform, since a value
// derived-but-not-persisted here could disagree with whatever a later real
// run ends up persisting.
//
// This does not use or populate ResolveHubIDFromEnv's process-lifetime
// cache: the two are expected to disagree on the first-boot, no-file-yet
// case, for exactly the reason above.
func ResolveHubIDFromEnvReadOnly() (id string, ok bool) {
	if v := os.Getenv(HubIDEnvVar); v != "" {
		return v, true
	}
	if kService := cloudrunenv.ServiceName(); kService != "" {
		h := sha256.Sum256([]byte(kService))
		return hex.EncodeToString(h[:6]), true
	}
	globalDir, err := GetGlobalDir()
	if err != nil {
		return "", false
	}
	data, err := os.ReadFile(filepath.Join(globalDir, hubIDFileName))
	if err != nil {
		return "", false
	}
	stored := strings.TrimSpace(string(data))
	if stored == "" {
		return "", false
	}
	return stored, true
}

// IsHubIDUnconfigured returns true when hub_id was not explicitly set in
// config. On Cloud Run, ResolveHubID() will still produce a stable ID via
// K_SERVICE, but this method checks whether the operator explicitly pinned
// the value — which is what HA preflight validation requires.
func (c *HubServerConfig) IsHubIDUnconfigured() bool {
	return c.HubID == ""
}

// ResolveHubName returns the configured HubName if set, otherwise falls back to os.Hostname().
func (c *HubServerConfig) ResolveHubName() string {
	return ResolveHubNameOrDefault(c.HubName)
}

// ResolveHubNameOrDefault returns name when it is set, otherwise the
// default hub name: os.Hostname(), or "unknown" if that fails. Startup
// (ResolveHubName) uses it, and the hub returns to that startup-resolved
// name when a configured hub_name is cleared.
func ResolveHubNameOrDefault(name string) string {
	if name != "" {
		return name
	}
	hostname, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return hostname
}

// HubNamePattern is the server.hub.hub_name pattern in
// settings-v1.schema.json (a lowercase DNS-label style name, usable as a GCP
// label value). Bootstrap does not enforce it; see HubNameMatchesSchema.
const HubNamePattern = `^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`

var hubNameRE = regexp.MustCompile(HubNamePattern)

// HubNameMatchesSchema reports whether name matches HubNamePattern. The hub
// only warns at startup on a mismatch (the name still loads), but the admin
// server-config API rejects a non-matching value as a new hub_name.
func HubNameMatchesSchema(name string) bool {
	return hubNameRE.MatchString(name)
}

// validAgentEndpointLabelRE matches one DNS label made only of letters,
// digits, '_', and '-', each dot-separated label matched individually so that
// a leading or trailing '-' is rejected per label rather than only at the
// ends of the whole host. Underscore is accepted because Docker's embedded
// DNS and Compose-style service names commonly use it (e.g. "scion_hub").
// IP literals are checked separately with net.ParseIP and never reach this
// pattern.
var validAgentEndpointLabelRE = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9_-]*[A-Za-z0-9_])?$`)

// isValidAgentEndpointHostname reports whether host is a syntactically valid
// hostname for server.hub.agent_endpoint: one or more non-empty
// dot-separated labels, each matching validAgentEndpointLabelRE, with at
// most one trailing dot for a fully-qualified name.
func isValidAgentEndpointHostname(host string) bool {
	h := strings.TrimSuffix(host, ".")
	if h == "" {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if !validAgentEndpointLabelRE.MatchString(label) {
			return false
		}
	}
	return true
}

// ValidateAgentEndpoint checks server.hub.agent_endpoint and returns its
// normalized form. An empty string is valid (the override is optional and
// unused) and returns "". A non-empty value must be an absolute http(s) URL
// naming only a host and, optionally, a port: no userinfo, query, fragment,
// out-of-range port, or path other than "" or "/". The host must be an IP
// literal or a hostname of letters, digits, '_', '-', and '.'; an IPv6 zone
// (e.g. "%eth0") is rejected because it cannot be stamped into a URL that
// agents can re-parse. Rejecting all of this at startup means the Hub fails
// fast with a clear error instead of silently injecting a broken or
// credential-carrying endpoint into every dispatched agent.
//
// On success, the returned string is the normalized form — lowercase scheme,
// "scheme://host[:port]" rebuilt from the parsed host and port (so an empty
// port is dropped and an IPv6 host is bracketed), no path — that callers
// should store in place of raw and use everywhere the value is read. The
// normalized form always re-parses to the same scheme and host.
//
// No error message from ValidateAgentEndpoint ever echoes any part of the
// configured value — not raw, not u.Redacted(), not any individual component
// such as the scheme, host, path, or query: every rejected value is, by
// definition, a value this function has not finished validating, so no
// substring of it can be assumed safe to print. The scheme itself could be a
// leaked secret or username (e.g. "secret://h" or "u:/secret@h"), so even
// the scheme-mismatch message is a fixed string, and the host could be a
// leaked secret too (e.g. "http://admin:123456" with an out-of-range port),
// so the port-range message does not name the host either. This holds even
// for a hierarchical URL with no "//" authority — e.g. "http:/admin:secret@h"
// parses with an empty host and a Path of "/admin:secret@h", and
// "http://h?token=secret" carries the secret in RawQuery — so every message
// states the rule without echoing anything.
func ValidateAgentEndpoint(raw string) (string, error) {
	return validateHubOriginURL(AgentEndpointKey, raw)
}

// AgentEndpointKey is the settings key of HubServerConfig.AgentEndpoint.
const AgentEndpointKey = "server.hub.agent_endpoint"

// HubInternalURLKey is the settings key of HubServerConfig.InternalURL. It
// is set only in the settings file or the environment
// (SCION_SERVER_HUB_INTERNALURL): the server-config API refuses it in every
// mode, so a web session cannot redirect the HMAC-signed plugin API traffic
// to another host.
const HubInternalURLKey = "server.hub.internal_url"

// ValidateHubInternalURL checks server.hub.internal_url by the rules of
// ValidateAgentEndpoint and returns its normalized form ("" when unset).
func ValidateHubInternalURL(raw string) (string, error) {
	return validateHubOriginURL(HubInternalURLKey, raw)
}

// MCPHubEndpointKey is the settings key of MCPServerConfig.HubEndpoint. It is
// set only in the settings file or the environment
// (SCION_SERVER_MCP_HUBENDPOINT): the server-config API refuses it in every
// mode so a web session cannot redirect standalone MCP traffic (which carries
// caller credentials and transport auth) to an arbitrary host.
const MCPHubEndpointKey = "server.mcp.hub_endpoint"

// ValidateMCPHubEndpoint checks server.mcp.hub_endpoint by the rules of
// ValidateAgentEndpoint and returns its normalized form ("" when unset).
func ValidateMCPHubEndpoint(raw string) (string, error) {
	return validateHubOriginURL(MCPHubEndpointKey, raw)
}

// validateHubOriginURL implements ValidateAgentEndpoint for the settings
// key named key, which prefixes every error message.
func validateHubOriginURL(key, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%s: invalid URL", key)
	}
	if u.Opaque != "" {
		return "", fmt.Errorf("%s: must be an absolute http(s) URL of the form scheme://host[:port]", key)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s: must not contain user credentials", key)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%s: must be an absolute http(s) URL", key)
	}
	if u.RawQuery != "" {
		return "", fmt.Errorf("%s: must not contain a query string", key)
	}
	if u.Fragment != "" {
		return "", fmt.Errorf("%s: must not contain a fragment", key)
	}
	if u.Path != "" && u.Path != "/" {
		return "", fmt.Errorf("%s: must not contain a path", key)
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("%s: must include a host", key)
	}
	if strings.Contains(host, "%") {
		return "", fmt.Errorf("%s: host must not contain an IPv6 zone", key)
	}
	if net.ParseIP(host) == nil && !isValidAgentEndpointHostname(host) {
		return "", fmt.Errorf("%s: host must be an IP address or a hostname of letters, digits, '_', '-', and '.'", key)
	}
	authority := host
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return "", fmt.Errorf("%s: port must be between 1 and 65535", key)
		}
		authority = net.JoinHostPort(host, strconv.Itoa(port))
	} else if strings.Contains(host, ":") {
		// A bare IPv6 literal still needs brackets even without a port.
		authority = "[" + host + "]"
	}
	return scheme + "://" + authority, nil
}

// RuntimeBrokerConfig holds configuration for the Runtime Broker API server.
type RuntimeBrokerConfig struct {
	// Enabled indicates whether the Runtime Broker API is enabled
	Enabled bool `json:"enabled" yaml:"enabled" koanf:"enabled"`
	// Port is the HTTP port to listen on (default 9800)
	Port int `json:"port" yaml:"port" koanf:"port"`
	// Host is the address to bind to (e.g., "0.0.0.0" or "127.0.0.1")
	Host string `json:"host" yaml:"host" koanf:"host"`
	// ReadTimeout is the maximum duration for reading the entire request
	ReadTimeout time.Duration `json:"readTimeout" yaml:"readTimeout" koanf:"readTimeout"`
	// WriteTimeout is the maximum duration before timing out writes
	WriteTimeout time.Duration `json:"writeTimeout" yaml:"writeTimeout" koanf:"writeTimeout"`

	// HubEndpoint is the Hub API endpoint for status reporting (when Hub not co-located)
	HubEndpoint string `json:"hubEndpoint" yaml:"hubEndpoint" koanf:"hubEndpoint"`

	// ContainerHubEndpoint overrides HubEndpoint when injecting the Hub URL
	// into agent containers. Use this when agents inside containers cannot
	// reach the Hub at the same address as the broker (e.g. localhost vs
	// host.containers.internal for local development).
	ContainerHubEndpoint string `json:"containerHubEndpoint" yaml:"containerHubEndpoint" koanf:"containerHubEndpoint"`

	// StateDir is the base directory of the broker's runtime state
	// (settings server.broker.state_dir); the broker uses
	// <StateDir>/<broker-id>. Empty means ~/.scion/runtime-broker-state.
	StateDir string `json:"stateDir" yaml:"stateDir" koanf:"stateDir"`

	// BrokerID is a unique identifier for this runtime broker (auto-generated if empty)
	BrokerID string `json:"brokerId" yaml:"brokerId" koanf:"brokerId"`
	// BrokerName is a human-readable name for this runtime broker
	BrokerName string `json:"brokerName" yaml:"brokerName" koanf:"brokerName"`

	// CORS settings
	CORSEnabled        bool     `json:"corsEnabled" yaml:"corsEnabled" koanf:"corsEnabled"`
	CORSAllowedOrigins []string `json:"corsAllowedOrigins" yaml:"corsAllowedOrigins" koanf:"corsAllowedOrigins"`
	CORSAllowedMethods []string `json:"corsAllowedMethods" yaml:"corsAllowedMethods" koanf:"corsAllowedMethods"`
	CORSAllowedHeaders []string `json:"corsAllowedHeaders" yaml:"corsAllowedHeaders" koanf:"corsAllowedHeaders"`
	CORSMaxAge         int      `json:"corsMaxAge" yaml:"corsMaxAge" koanf:"corsMaxAge"`

	// AllowContainerScriptHarnesses controls whether the broker accepts
	// dispatches whose harness-config declares a provisioner block. Defaults
	// to true; set false to block provisioner-based dispatches on this broker.
	AllowContainerScriptHarnesses bool `json:"allowContainerScriptHarnesses" yaml:"allowContainerScriptHarnesses" koanf:"allowContainerScriptHarnesses"`

	// InitFirewall configures the operator-authoritative egress firewall
	// policy (server.broker.init_firewall) applied when an agent opts into
	// SCION_INIT_FIREWALL.
	InitFirewall *InitFirewallConfig `json:"initFirewall,omitempty" yaml:"initFirewall,omitempty" koanf:"initFirewall"`

	// AppCacheMaxBytes is the maximum size of the broker-local Scion
	// Application snapshot cache in bytes (default 2 GiB).
	AppCacheMaxBytes int64 `json:"app_cache_max_bytes,omitempty" yaml:"app_cache_max_bytes,omitempty" koanf:"app_cache_max_bytes"`

	// ConduitDeliverRuntimes lists the runtime names whose agents may deliver
	// messages over Conduit when the hub enables hub.conduit_deliver
	// (server.broker.conduit_deliver_runtimes). When nil (unset), defaults to
	// cloudrun, kubernetes, and docker; an explicit empty slice disables
	// Conduit delivery on all runtimes. Brokers connected to several hubs
	// always use exec regardless of this setting.
	ConduitDeliverRuntimes []string `json:"conduitDeliverRuntimes,omitempty" yaml:"conduitDeliverRuntimes,omitempty" koanf:"conduitDeliverRuntimes"`

	// Instances mirrors settings server.broker.instances (flat Runtime Broker
	// instances). Only settings.yaml may set it; a legacy server.yaml that
	// does is rejected by LoadGlobalConfig.
	Instances []RuntimeBrokerInstanceConfig `json:"instances,omitempty" yaml:"instances,omitempty" koanf:"instances"`
}

// InitFirewallConfig is the GlobalConfig form of V1InitFirewallConfig
// (server.broker.init_firewall).
type InitFirewallConfig struct {
	AllowDomains []string `json:"allowDomains,omitempty" yaml:"allowDomains,omitempty" koanf:"allowDomains"`
	AllowSSH     bool     `json:"allowSsh,omitempty" yaml:"allowSsh,omitempty" koanf:"allowSsh"`
}

// Normalize validates and canonicalizes the configured init-firewall policy.
// A nil receiver returns an empty policy with no error.
func (c *InitFirewallConfig) Normalize() (firewallpolicy.Policy, error) {
	if c == nil {
		return firewallpolicy.Policy{}, nil
	}
	return firewallpolicy.Normalize(c.AllowDomains, c.AllowSSH)
}

// RuntimeBrokerInstanceConfig is the server-config form of
// V1RuntimeBrokerInstanceConfig.
type RuntimeBrokerInstanceConfig struct {
	Key           string               `json:"key" yaml:"key" koanf:"key"`
	Name          string               `json:"name" yaml:"name" koanf:"name"`
	RuntimeTarget *RuntimeTargetConfig `json:"runtimeTarget,omitempty" yaml:"runtimeTarget,omitempty" koanf:"runtimeTarget"`
	// AgentDefaults mirrors V1RuntimeBrokerInstanceConfig.AgentDefaults.
	AgentDefaults *InstanceAgentDefaultsConfig `json:"agentDefaults,omitempty" yaml:"agentDefaults,omitempty" koanf:"agentDefaults"`
}

// InstanceAgentDefaultsConfig is the server-config form of
// V1InstanceAgentDefaults.
type InstanceAgentDefaultsConfig struct {
	DefaultHarnessConfig string                       `json:"defaultHarnessConfig,omitempty" yaml:"defaultHarnessConfig,omitempty" koanf:"defaultHarnessConfig"`
	ImageRegistry        string                       `json:"imageRegistry,omitempty" yaml:"imageRegistry,omitempty" koanf:"imageRegistry"`
	Volumes              []api.VolumeMount            `json:"volumes,omitempty" yaml:"volumes,omitempty" koanf:"volumes"`
	Resources            *api.ResourceSpec            `json:"resources,omitempty" yaml:"resources,omitempty" koanf:"resources"`
	HarnessOverrides     map[string]V1HarnessOverride `json:"harnessOverrides,omitempty" yaml:"harnessOverrides,omitempty" koanf:"harnessOverrides"`
	Secrets              []api.RequiredSecret         `json:"secrets,omitempty" yaml:"secrets,omitempty" koanf:"secrets"`
	CloneDepth           api.CloneDepth               `json:"cloneDepth,omitempty" yaml:"cloneDepth,omitempty" koanf:"cloneDepth"`
	SparsePaths          []string                     `json:"sparsePaths,omitempty" yaml:"sparsePaths,omitempty" koanf:"sparsePaths"`
}

// RuntimeTargetConfig is the server-config form of V1RuntimeTargetConfig.
type RuntimeTargetConfig struct {
	Type        string `json:"type" yaml:"type" koanf:"type"`
	DisplayName string `json:"displayName,omitempty" yaml:"displayName,omitempty" koanf:"displayName"`
	// Docker only. See V1RuntimeTargetConfig.
	Hardened   bool   `json:"hardened,omitempty" yaml:"hardened,omitempty" koanf:"hardened"`
	Context    string `json:"context,omitempty" yaml:"context,omitempty" koanf:"context"`
	Namespace  string `json:"namespace,omitempty" yaml:"namespace,omitempty" koanf:"namespace"`
	Kubeconfig string `json:"kubeconfig,omitempty" yaml:"kubeconfig,omitempty" koanf:"kubeconfig"`
	// See V1RuntimeTargetConfig.
	KubernetesBlockServiceAccount    string              `json:"kubernetesBlockServiceAccount,omitempty" yaml:"kubernetesBlockServiceAccount,omitempty" koanf:"kubernetesBlockServiceAccount"`
	KubernetesServiceAccountMappings map[string]string   `json:"kubernetesServiceAccountMappings,omitempty" yaml:"kubernetesServiceAccountMappings,omitempty" koanf:"kubernetesServiceAccountMappings"`
	WorkloadIdentityPool             string              `json:"workloadIdentityPool,omitempty" yaml:"workloadIdentityPool,omitempty" koanf:"workloadIdentityPool"`
	CreateServiceAccounts            bool                `json:"createServiceAccounts,omitempty" yaml:"createServiceAccounts,omitempty" koanf:"createServiceAccounts"`
	SharedDirStorageClass            string              `json:"sharedDirStorageClass,omitempty" yaml:"sharedDirStorageClass,omitempty" koanf:"sharedDirStorageClass"`
	SharedDirSize                    string              `json:"sharedDirSize,omitempty" yaml:"sharedDirSize,omitempty" koanf:"sharedDirSize"`
	GKE                              bool                `json:"gke,omitempty" yaml:"gke,omitempty" koanf:"gke"`
	PriorityClassName                string              `json:"priorityClassName,omitempty" yaml:"priorityClassName,omitempty" koanf:"priorityClassName"`
	SafeToEvict                      *bool               `json:"safeToEvict,omitempty" yaml:"safeToEvict,omitempty" koanf:"safeToEvict"`
	NodeSelector                     map[string]string   `json:"nodeSelector,omitempty" yaml:"nodeSelector,omitempty" koanf:"nodeSelector"`
	Tolerations                      []api.K8sToleration `json:"tolerations,omitempty" yaml:"tolerations,omitempty" koanf:"tolerations"`
	RuntimeClassName                 string              `json:"runtimeClassName,omitempty" yaml:"runtimeClassName,omitempty" koanf:"runtimeClassName"`
	SharedDirStorageBackend          string              `json:"sharedDirStorageBackend,omitempty" yaml:"sharedDirStorageBackend,omitempty" koanf:"sharedDirStorageBackend"`
	SharedDirStorageBackends         map[string]string   `json:"sharedDirStorageBackends,omitempty" yaml:"sharedDirStorageBackends,omitempty" koanf:"sharedDirStorageBackends"`
	HomeStorageBackend               string              `json:"homeStorageBackend,omitempty" yaml:"homeStorageBackend,omitempty" koanf:"homeStorageBackend"`
	HomeStorageLeaf                  string              `json:"homeStorageLeaf,omitempty" yaml:"homeStorageLeaf,omitempty" koanf:"homeStorageLeaf"`
	// Cloud Run only. See V1RuntimeTargetConfig.
	ProjectID                 string   `json:"projectId,omitempty" yaml:"projectId,omitempty" koanf:"projectId"`
	Region                    string   `json:"region,omitempty" yaml:"region,omitempty" koanf:"region"`
	ServiceAccount            string   `json:"serviceAccount,omitempty" yaml:"serviceAccount,omitempty" koanf:"serviceAccount"`
	BlockServiceAccount       string   `json:"blockServiceAccount,omitempty" yaml:"blockServiceAccount,omitempty" koanf:"blockServiceAccount"`
	AssignableServiceAccounts []string `json:"assignableServiceAccounts,omitempty" yaml:"assignableServiceAccounts,omitempty" koanf:"assignableServiceAccounts"`
	Network                   string   `json:"network,omitempty" yaml:"network,omitempty" koanf:"network"`
	Subnetwork                string   `json:"subnetwork,omitempty" yaml:"subnetwork,omitempty" koanf:"subnetwork"`
	CredentialsFile           string   `json:"credentialsFile,omitempty" yaml:"credentialsFile,omitempty" koanf:"credentialsFile"`
}

// Default Postgres connection pool caps for auxiliary Hub pools and plugins.
// Sized conservatively so multiple HA Hub replicas and co-deployed plugins
// stay comfortably within a modest Cloud SQL max_connections budget (e.g. 100).
const (
	DefaultPostgresEventPoolMaxConns  = 4
	DefaultPostgresCommandBusMaxConns = 2
	DefaultPostgresPluginMaxOpenConns = 5
)

// DatabaseConfig holds database connection settings.
type DatabaseConfig struct {
	Driver string `json:"driver" yaml:"driver" koanf:"driver"` // sqlite, postgres
	URL    string `json:"url" yaml:"url" koanf:"url"`          // Connection URL/path

	// Connection pool settings (applied to the underlying *sql.DB).
	// MaxOpenConns is the maximum number of open connections to the database.
	// For sqlite this MUST be 1 to serialize writes (load-bearing).
	MaxOpenConns int `json:"max_open_conns" yaml:"max_open_conns" koanf:"max_open_conns"`
	// MaxIdleConns is the maximum number of idle connections in the pool.
	MaxIdleConns int `json:"max_idle_conns" yaml:"max_idle_conns" koanf:"max_idle_conns"`
	// EventPoolMaxConns caps pgxpool.Config.MaxConns for the Postgres
	// LISTEN/NOTIFY event publisher pool (default 4 on Postgres; ignored on
	// SQLite). The dedicated LISTEN connection is outside this pool.
	EventPoolMaxConns int `json:"event_pool_max_conns,omitempty" yaml:"event_pool_max_conns,omitempty" koanf:"event_pool_max_conns"`
	// CommandBusMaxConns caps pgxpool.Config.MaxConns for the Postgres
	// command bus pool (default 2 on Postgres; ignored on SQLite). The
	// dedicated LISTEN connection is outside this pool.
	CommandBusMaxConns int `json:"command_bus_max_conns,omitempty" yaml:"command_bus_max_conns,omitempty" koanf:"command_bus_max_conns"`
	// PluginMaxOpenConns caps database/sql MaxOpenConns for hub-managed
	// Postgres broker plugins (default 5 on Postgres; ignored on SQLite).
	// Injected into plugins as database_max_open_conns alongside database_url.
	PluginMaxOpenConns int `json:"plugin_max_open_conns,omitempty" yaml:"plugin_max_open_conns,omitempty" koanf:"plugin_max_open_conns"`
	// ConnMaxLifetime is the maximum amount of time a connection may be
	// reused, parsed as a Go duration string (e.g. "30m"). Empty means unlimited.
	ConnMaxLifetime string `json:"conn_max_lifetime" yaml:"conn_max_lifetime" koanf:"conn_max_lifetime"`
	// ConnMaxIdleTime is the maximum amount of time a connection may sit idle
	// in the pool before being closed, parsed as a Go duration string (e.g.
	// "5m"). This must be shorter than the server-side / proxy idle timeout
	// (CloudSQL drops idle connections after ~10m) so the pool recycles a
	// connection before the remote silently closes it — otherwise the first
	// request after an idle period stalls waiting for a dead connection to time
	// out. Empty means no idle limit.
	ConnMaxIdleTime string `json:"conn_max_idle_time" yaml:"conn_max_idle_time" koanf:"conn_max_idle_time"`

	// AllowShadowedSchema lets the hub start, and the maintenance commands
	// that migrate the hub database run, on PostgreSQL when
	// current_schema() has no hub tables but a later schema on the
	// connection's search_path does. The migration would then create a new,
	// empty table set that hides the existing one, so by default the hub
	// refuses to start (and those commands refuse to migrate); with this set
	// it logs a warning and continues.
	AllowShadowedSchema bool `json:"allowShadowedSchema" yaml:"allowShadowedSchema" koanf:"allowShadowedSchema"`

	// RelayRole is an optional PostgreSQL role name (for example "<hub>-relay")
	// granted the minimum privileges needed by `scion server --role relay`
	// after schema migration runs (CONNECT on current_database() and USAGE on
	// current_schema() when absent, plus table privileges on relay_instances,
	// conduit_sessions, conduit_principal_epochs and SELECT on hub_settings).
	// Ignored on SQLite and on `--role relay`.
	RelayRole string `json:"relayRole,omitempty" yaml:"relayRole,omitempty" koanf:"relayRole"`

	// TxDiagnostics configures the hub's transaction-hold and lock-wait
	// diagnostics (WARN lines and metrics). See TxDiagnosticsSettings.
	TxDiagnostics TxDiagnosticsConfig `json:"tx_diagnostics" yaml:"tx_diagnostics" koanf:"tx_diagnostics"`
}

// TxDiagnosticsConfig configures the hub database's transaction-hold and
// lock-wait diagnostics. Durations are Go duration strings; empty takes the
// default and "0" turns that WARN off (metrics are still recorded).
type TxDiagnosticsConfig struct {
	// Enabled installs the diagnostics. Nil means true. False leaves the
	// database open path exactly as without diagnostics.
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	// HoldWarnThreshold logs a transaction or connection held this long
	// (default "2s").
	HoldWarnThreshold string `json:"hold_warn_threshold,omitempty" yaml:"hold_warn_threshold,omitempty" koanf:"hold_warn_threshold"`
	// LockWaitWarnThreshold logs a request that waited this long for a
	// connection (default "1s").
	LockWaitWarnThreshold string `json:"lock_wait_warn_threshold,omitempty" yaml:"lock_wait_warn_threshold,omitempty" koanf:"lock_wait_warn_threshold"`
	// WarnInterval is the rate-limit window: at most one line per call site
	// and kind per interval (default "1m").
	WarnInterval string `json:"warn_interval,omitempty" yaml:"warn_interval,omitempty" koanf:"warn_interval"`
}

// Defaults of TxDiagnosticsConfig.
const (
	DefaultTxHoldWarnThreshold     = 2 * time.Second
	DefaultTxLockWaitWarnThreshold = time.Second
	DefaultTxWarnInterval          = time.Minute
)

// TxDiagnosticsSettings are the parsed TxDiagnosticsConfig values.
type TxDiagnosticsSettings struct {
	Enabled               bool
	HoldWarnThreshold     time.Duration
	LockWaitWarnThreshold time.Duration
	WarnInterval          time.Duration
}

// Settings parses c, applying the defaults. A malformed or negative
// duration, or a zero warn_interval, returns an error.
func (c TxDiagnosticsConfig) Settings() (TxDiagnosticsSettings, error) {
	s := TxDiagnosticsSettings{Enabled: c.Enabled == nil || *c.Enabled}
	var err error
	if s.HoldWarnThreshold, err = parseTxDiagDuration("hold_warn_threshold", c.HoldWarnThreshold, DefaultTxHoldWarnThreshold); err != nil {
		return s, err
	}
	if s.LockWaitWarnThreshold, err = parseTxDiagDuration("lock_wait_warn_threshold", c.LockWaitWarnThreshold, DefaultTxLockWaitWarnThreshold); err != nil {
		return s, err
	}
	if s.WarnInterval, err = parseTxDiagDuration("warn_interval", c.WarnInterval, DefaultTxWarnInterval); err != nil {
		return s, err
	}
	if s.WarnInterval == 0 {
		return s, fmt.Errorf("invalid tx_diagnostics.warn_interval %q: must be positive", c.WarnInterval)
	}
	return s, nil
}

func parseTxDiagDuration(key, v string, def time.Duration) (time.Duration, error) {
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid tx_diagnostics.%s %q: %w", key, v, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("invalid tx_diagnostics.%s %q: must not be negative", key, v)
	}
	return d, nil
}

// ConnMaxLifetimeDuration parses ConnMaxLifetime into a time.Duration.
// An empty value yields 0 (unlimited). A malformed value returns an error.
func (d DatabaseConfig) ConnMaxLifetimeDuration() (time.Duration, error) {
	if d.ConnMaxLifetime == "" {
		return 0, nil
	}
	dur, err := time.ParseDuration(d.ConnMaxLifetime)
	if err != nil {
		return 0, fmt.Errorf("invalid conn_max_lifetime %q: %w", d.ConnMaxLifetime, err)
	}
	return dur, nil
}

// ConnMaxIdleTimeDuration parses ConnMaxIdleTime into a time.Duration.
// An empty value yields 0 (no idle limit). A malformed value returns an error.
func (d DatabaseConfig) ConnMaxIdleTimeDuration() (time.Duration, error) {
	if d.ConnMaxIdleTime == "" {
		return 0, nil
	}
	dur, err := time.ParseDuration(d.ConnMaxIdleTime)
	if err != nil {
		return 0, fmt.Errorf("invalid conn_max_idle_time %q: %w", d.ConnMaxIdleTime, err)
	}
	return dur, nil
}

// DevAuthConfig holds authentication settings.
type DevAuthConfig struct {
	// Mode selects the human auth mode. "proxy" is the only value the code
	// checks: the server then uses the configured proxy authenticator and
	// offers no OAuth providers. Any other value, including "" (the
	// default), "oauth" and "dev", leaves the hub handling authentication
	// itself. Dev auth is enabled by Enabled (the --dev-auth flag or the
	// server.auth.dev_mode setting), not by Mode.
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty" koanf:"mode"`
	// Enabled indicates whether development authentication is enabled.
	// WARNING: Not for production use.
	Enabled bool `json:"devMode" yaml:"devMode" koanf:"devMode"`
	// Token is an explicitly configured development token.
	// If empty and Enabled=true, a token is auto-generated and persisted.
	Token string `json:"devToken" yaml:"devToken" koanf:"devToken"`
	// TokenFile is the path to the token file (default: ~/.scion/dev-token).
	TokenFile string `json:"devTokenFile" yaml:"devTokenFile" koanf:"devTokenFile"`
	// AuthorizedDomains is a list of email domains allowed to authenticate.
	// If empty, all domains are allowed.
	AuthorizedDomains []string `json:"authorizedDomains" yaml:"authorizedDomains" koanf:"authorizedDomains"`
	// UserAccessMode controls how user access is evaluated at login time.
	// Values: "open" (default), "domain_restricted", "invite_only".
	UserAccessMode string `json:"userAccessMode" yaml:"userAccessMode" koanf:"userAccessMode"`
	// DefaultUserRole is the role assigned to new users who are not in the
	// admin_emails list. Values: "member" (default), "viewer". "admin" is
	// blocked — admin promotion is handled exclusively by admin_emails.
	DefaultUserRole string `json:"defaultUserRole" yaml:"defaultUserRole" koanf:"defaultUserRole"`
	// AgentRunScope selects how the hub treats the run an agent token was
	// issued for: "off" (default) or "observe".
	AgentRunScope string `json:"agentRunScope,omitempty" yaml:"agentRunScope,omitempty" koanf:"agentRunScope"`
	// AgentRunScopeLegacyUntil (RFC 3339) is when tokens issued without a
	// run stop being accepted by run-scope checks.
	AgentRunScopeLegacyUntil string `json:"agentRunScopeLegacyUntil,omitempty" yaml:"agentRunScopeLegacyUntil,omitempty" koanf:"agentRunScopeLegacyUntil"`
	// Proxy holds proxy authentication settings (consulted when Mode == "proxy").
	Proxy *ProxyAuthConfig `json:"proxy,omitempty" yaml:"proxy,omitempty" koanf:"proxy"`
	// Transport holds transport-layer auth settings for agent outbound requests.
	// Controls which transport tokens the hub issues to agents (dispatch + refresh).
	Transport *TransportAuthConfig `json:"transport,omitempty" yaml:"transport,omitempty" koanf:"transport"`
	// Username is the dev user's login name (defaults to OS username).
	Username string `json:"username,omitempty" yaml:"username,omitempty" koanf:"username"`
	// DisplayName is the dev user's display name (defaults to OS full name).
	DisplayName string `json:"displayName,omitempty" yaml:"displayName,omitempty" koanf:"displayName"`
	// Email is the dev user's email (defaults to <username>@localhost).
	Email string `json:"email,omitempty" yaml:"email,omitempty" koanf:"email"`
}

// TransportAuthConfig holds transport-layer (outer/platform) auth settings.
// This controls how agents authenticate to the platform guard (IAP or Cloud Run invoker)
// when making outbound requests to the hub.
type TransportAuthConfig struct {
	// Mode selects the transport auth mode: "none" (default), "cloudrun_invoker", or "iap".
	Mode string `json:"mode" yaml:"mode" koanf:"mode"`
	// OIDCAudience is the OIDC audience for the transport token.
	// For IAP: the IAP OAuth client ID. For cloudrun_invoker: the hub URL.
	// Empty means derive from hub endpoint (cloudrun_invoker only).
	OIDCAudience string `json:"oidcAudience" yaml:"oidcAudience" koanf:"oidcAudience"`
	// PlatformAuthSA is the email of the dedicated service account used for
	// transport-layer auth. The hub's runtime SA must hold serviceAccountTokenCreator
	// on this SA to impersonate it via the IAM Credentials API.
	PlatformAuthSA string `json:"platformAuthSA" yaml:"platformAuthSA" koanf:"platformAuthSA"`
}

// ProxyAuthConfig holds proxy authentication settings.
type ProxyAuthConfig struct {
	// Provider selects the proxy auth provider: "iap" or "jwt".
	Provider string `json:"provider" yaml:"provider" koanf:"provider"`
	// IAP holds Google IAP-specific settings.
	IAP *IAPAuthConfig `json:"iap,omitempty" yaml:"iap,omitempty" koanf:"iap"`
	// JWT holds settings for the generic JWT proxy auth provider.
	JWT *JWTAuthConfig `json:"jwt,omitempty" yaml:"jwt,omitempty" koanf:"jwt"`
	// RequireTrustedProxyIP enables defense-in-depth IP allowlisting.
	RequireTrustedProxyIP bool `json:"requireTrustedProxyIP,omitempty" yaml:"requireTrustedProxyIP,omitempty" koanf:"requireTrustedProxyIP"`
	// DriverPrincipals lists the exact emails of the browser drivers that
	// may carry test identity web sessions through the proxy
	// (ProxyDriverPrincipalsKey). Startup config only; never API-writable.
	DriverPrincipals []string `json:"driverPrincipals,omitempty" yaml:"driverPrincipals,omitempty" koanf:"driverPrincipals"`
	// DriverTokenAudience is the audience (the IAP OAuth client ID) of a
	// driver's Google ID token (ProxyDriverTokenAudienceKey). Startup config
	// only; never API-writable.
	DriverTokenAudience string `json:"driverTokenAudience,omitempty" yaml:"driverTokenAudience,omitempty" koanf:"driverTokenAudience"`
}

// IAPAuthConfig holds Google IAP-specific settings.
type IAPAuthConfig struct {
	// Audience is the expected audience claim — MANDATORY for IAP.
	Audience string `json:"audience" yaml:"audience" koanf:"audience"`
	// Issuer overrides the default IAP issuer (for testing).
	Issuer string `json:"issuer,omitempty" yaml:"issuer,omitempty" koanf:"issuer"`
	// JWKSURL overrides the default IAP JWKS URL (for testing).
	JWKSURL string `json:"jwksURL,omitempty" yaml:"jwksURL,omitempty" koanf:"jwksURL"`
}

// JWTAuthConfig holds settings for the generic JWT proxy auth provider.
// Unlike IAPAuthConfig (which is hardcoded to Google's conventions), this
// provider is fully configurable so operators running bespoke auth proxies
// can plug in their own JWT contract.
type JWTAuthConfig struct {
	// Header is the HTTP header containing the JWT assertion.
	// Default: "X-Auth-Proxy-JWT"
	Header string `json:"header,omitempty" yaml:"header,omitempty" koanf:"header"`

	// IdentityHeaders lists additional HTTP headers the front proxy sets with
	// user identity information (for example email or ID headers). They are
	// stripped alongside the assertion header when proxying requests to an
	// agent's exposed port.
	IdentityHeaders []string `json:"identityHeaders,omitempty" yaml:"identityHeaders,omitempty" koanf:"identityHeaders"`

	// Algorithm is the expected JWT signing algorithm (MANDATORY).
	// Must be an asymmetric algorithm: RS256, RS384, RS512, ES256, ES384, ES512,
	// PS256, PS384, PS512.
	Algorithm string `json:"algorithm" yaml:"algorithm" koanf:"algorithm"`

	// Issuer, if set, is validated against the JWT "iss" claim. Optional.
	Issuer string `json:"issuer,omitempty" yaml:"issuer,omitempty" koanf:"issuer"`

	// Audience, if set, is validated against the JWT "aud" claim. Optional.
	Audience string `json:"audience,omitempty" yaml:"audience,omitempty" koanf:"audience"`

	// Key source — exactly one of the following three must be set.
	// Phase 1 supports only PublicKeyFile; JWKSURL and JWKSFile are reserved
	// for Phase 2.

	// JWKSURL is a remote JWKS endpoint URL. Not yet supported (Phase 2).
	JWKSURL string `json:"jwksURL,omitempty" yaml:"jwksURL,omitempty" koanf:"jwksURL"`

	// JWKSFile is a local filesystem path to a JWKS JSON file. Not yet
	// supported (Phase 2).
	JWKSFile string `json:"jwksFile,omitempty" yaml:"jwksFile,omitempty" koanf:"jwksFile"`

	// PublicKeyFile is a local filesystem path to a PEM-encoded public key.
	// This is the only key source implemented in Phase 1.
	PublicKeyFile string `json:"publicKeyFile,omitempty" yaml:"publicKeyFile,omitempty" koanf:"publicKeyFile"`

	// Claims configures which JWT claims map to user identity fields.
	Claims *JWTClaimsConfig `json:"claims,omitempty" yaml:"claims,omitempty" koanf:"claims"`
}

// JWTClaimsConfig maps JWT claim names to identity fields.
// All fields have sensible defaults matching standard OIDC claim names.
type JWTClaimsConfig struct {
	// Email is the claim containing the user's email. Default: "email".
	Email string `json:"email,omitempty" yaml:"email,omitempty" koanf:"email"`

	// Subject is the claim containing the stable user identifier. Default: "sub".
	Subject string `json:"subject,omitempty" yaml:"subject,omitempty" koanf:"subject"`

	// DisplayName is the claim containing the user's display name. Default: "name".
	// Optional — if the claim is absent in the JWT, DisplayName is left empty.
	DisplayName string `json:"displayName,omitempty" yaml:"displayName,omitempty" koanf:"displayName"`

	// Domain is the claim containing the user's domain (hosted domain). Default: "hd".
	// Optional — if the claim is absent in the JWT, Domain is left empty.
	Domain string `json:"domain,omitempty" yaml:"domain,omitempty" koanf:"domain"`
}

// OAuthProviderConfig holds OAuth credentials for a single provider.
type OAuthProviderConfig struct {
	// ClientID is the OAuth application client ID.
	ClientID string `json:"clientId" yaml:"clientId" koanf:"clientId"`
	// ClientSecret is the OAuth application client secret.
	ClientSecret string `json:"clientSecret" yaml:"clientSecret" koanf:"clientSecret"`
}

// OAuthClientConfig holds OAuth provider configurations for a specific client type.
type OAuthClientConfig struct {
	// Google OAuth settings for this client type.
	Google OAuthProviderConfig `json:"google" yaml:"google" koanf:"google"`
	// GitHub OAuth settings for this client type.
	GitHub OAuthProviderConfig `json:"github" yaml:"github" koanf:"github"`
}

// OAuthConfig holds OAuth provider configurations.
// Web, CLI, and Device use separate OAuth clients due to different redirect URI requirements.
type OAuthConfig struct {
	// Web OAuth client settings (for web frontend flows).
	Web OAuthClientConfig `json:"web" yaml:"web" koanf:"web"`
	// CLI OAuth client settings (for CLI localhost callback flows).
	CLI OAuthClientConfig `json:"cli" yaml:"cli" koanf:"cli"`
	// Device OAuth client settings (for device authorization grant / headless flows).
	Device OAuthClientConfig `json:"device" yaml:"device" koanf:"device"`
}

// OIDCLoginConfig holds configuration for an external OIDC provider used
// for web login (the Hub is the Relying Party, not the IdP).
// This is distinct from OIDCProviderConfig, which configures the Hub as an IdP.
type OIDCLoginConfig struct {
	// Enabled controls whether OIDC login is active. Default: false.
	Enabled bool `json:"enabled" yaml:"enabled" koanf:"enabled"`
	// DisplayName is the human-readable label shown on the login button
	// (e.g. "Corporate SSO", "JB Hunt SSO").
	DisplayName string `json:"displayName" yaml:"displayName" koanf:"displayName"`
	// IssuerURL is the OIDC issuer. The Hub will fetch
	// {IssuerURL}/.well-known/openid-configuration to discover endpoints.
	IssuerURL string `json:"issuerUrl" yaml:"issuerUrl" koanf:"issuerUrl"`
	// ClientID is the OAuth2 client ID registered with the OIDC provider.
	ClientID string `json:"clientId" yaml:"clientId" koanf:"clientId"`
	// ClientSecret is the OAuth2 client secret.
	ClientSecret string `json:"clientSecret" yaml:"clientSecret" koanf:"clientSecret"`
	// Scopes overrides the default OIDC scopes. Default: ["openid", "email", "profile"].
	Scopes []string `json:"scopes,omitempty" yaml:"scopes,omitempty" koanf:"scopes"`
}

// OIDCProviderConfig holds configuration for the OIDC Identity Provider feature.
// When enabled, the Hub acts as a minimal OIDC IdP, issuing RS256-signed identity
// tokens that agents can use to authenticate to external systems (Vault, GCP WIF, etc.).
type OIDCProviderConfig struct {
	// IssuerURL is the OIDC issuer URL (the "iss" claim in identity tokens).
	// Must be a valid HTTPS URL in hosted mode (HTTP allowed in workstation mode).
	// Defaults to the Hub endpoint if empty.
	//
	// When server.hub.public_ingress.url is active, /.well-known/openid-configuration
	// advertises jwks_uri on the public-ingress origin while keeping issuer as
	// public_url by default (preserving existing token "iss" claims). Strict OIDC
	// relying parties (RFC 8414 / OIDC Discovery 1.0 §4.3, such as GCP Workload
	// Identity Federation, AWS IAM OIDC, Kubernetes, and go-oidc) reject discovery
	// documents where issuer != discovery origin; set issuer_url to
	// server.hub.public_ingress.url when integrating strict relying parties.
	IssuerURL string `json:"issuer_url,omitempty" yaml:"issuer_url,omitempty" koanf:"issuer_url"`
	// Enabled controls whether the OIDC IdP feature is active. Default: false.
	Enabled bool `json:"enabled" yaml:"enabled" koanf:"enabled"`
	// TokenLifetime is the validity duration of issued identity tokens. Default: 15m.
	TokenLifetime time.Duration `json:"token_lifetime,omitempty" yaml:"token_lifetime,omitempty" koanf:"token_lifetime"`
	// AgentIdentityTokens adds the agent:identity:token scope to the
	// candidate scopes of every agent token the Hub mints, so agents can call
	// POST /api/v1/agent/identity-token. The agent's chain ceiling still
	// decides whether the scope is issued: it needs recorded provenance that
	// allows agent.identity_token. Has no effect unless Enabled is true.
	// Default: false. Read at startup; a change needs a restart.
	AgentIdentityTokens bool `json:"agent_identity_tokens,omitempty" yaml:"agent_identity_tokens,omitempty" koanf:"agent_identity_tokens"`
	// UserTokenAudiences lists the peer hub issuer URLs for which this hub
	// issues user access credentials to its own users (POST
	// /api/v1/auth/federation-token). Empty, the default, means none are
	// issued. Read at startup; a change needs a restart.
	UserTokenAudiences []string `json:"user_token_audiences,omitempty" yaml:"user_token_audiences,omitempty" koanf:"user_token_audiences"`
	// UserTokenLifetime is the validity of those credentials. Zero means
	// DefaultUserTokenLifetime; otherwise it must be a whole number of
	// seconds and may not exceed MaxUserTokenLifetime.
	UserTokenLifetime time.Duration `json:"user_token_lifetime,omitempty" yaml:"user_token_lifetime,omitempty" koanf:"user_token_lifetime"`
}

const (
	// DefaultUserTokenLifetime is the validity of an issued user access
	// credential for a peer hub when UserTokenLifetime is zero.
	DefaultUserTokenLifetime = 15 * time.Minute
	// MaxUserTokenLifetime is the longest UserTokenLifetime accepted.
	MaxUserTokenLifetime = time.Hour
)

// EffectiveUserTokenLifetime returns UserTokenLifetime, or
// DefaultUserTokenLifetime when it is zero.
func (c OIDCProviderConfig) EffectiveUserTokenLifetime() time.Duration {
	if c.UserTokenLifetime == 0 {
		return DefaultUserTokenLifetime
	}
	return c.UserTokenLifetime
}

// NormalizeUserTokenAudience returns aud without surrounding whitespace or
// trailing slashes, the form in which audiences are compared.
func NormalizeUserTokenAudience(aud string) string {
	return strings.TrimRight(strings.TrimSpace(aud), "/")
}

// ValidateUserTokens checks UserTokenAudiences and UserTokenLifetime: the
// lifetime must be a whole number of seconds between zero and
// MaxUserTokenLifetime (credential times are whole seconds), and each audience
// must be a distinct http(s) URL with a host and no user info, query or
// fragment.
func (c OIDCProviderConfig) ValidateUserTokens() error {
	var errs []error
	if c.UserTokenLifetime < 0 {
		errs = append(errs, fmt.Errorf("user_token_lifetime %s must not be negative", c.UserTokenLifetime))
	} else if c.UserTokenLifetime > MaxUserTokenLifetime {
		errs = append(errs, fmt.Errorf("user_token_lifetime %s exceeds the maximum of %s", c.UserTokenLifetime, MaxUserTokenLifetime))
	} else if c.UserTokenLifetime%time.Second != 0 {
		errs = append(errs, fmt.Errorf("user_token_lifetime %s must be a whole number of seconds", c.UserTokenLifetime))
	}
	seen := make(map[string]bool)
	for i, aud := range c.UserTokenAudiences {
		norm := NormalizeUserTokenAudience(aud)
		if norm == "" {
			errs = append(errs, fmt.Errorf("user_token_audiences[%d]: must not be empty", i))
			continue
		}
		u, err := url.Parse(norm)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("user_token_audiences[%d]: invalid URL %q: %v", i, aud, err))
			continue
		case u.Scheme != "https" && u.Scheme != "http":
			errs = append(errs, fmt.Errorf("user_token_audiences[%d]: %q must use https or http scheme", i, aud))
			continue
		case u.Host == "":
			errs = append(errs, fmt.Errorf("user_token_audiences[%d]: %q has no host", i, aud))
			continue
		case u.User != nil || u.RawQuery != "" || u.Fragment != "":
			errs = append(errs, fmt.Errorf("user_token_audiences[%d]: %q must be an issuer URL without user info, query or fragment", i, aud))
			continue
		}
		if seen[norm] {
			errs = append(errs, fmt.Errorf("user_token_audiences[%d]: duplicate audience %q", i, aud))
		}
		seen[norm] = true
	}
	return errors.Join(errs...)
}

// AllowsUserTokenAudience reports whether aud, normalized, is one of
// UserTokenAudiences. It is false for an empty aud or an empty list.
func (c OIDCProviderConfig) AllowsUserTokenAudience(aud string) bool {
	norm := NormalizeUserTokenAudience(aud)
	if norm == "" {
		return false
	}
	for _, allowed := range c.UserTokenAudiences {
		if NormalizeUserTokenAudience(allowed) == norm {
			return true
		}
	}
	return false
}

// GlobalConfig holds the complete server configuration.
// This is distinct from hub.ServerConfig which only holds HTTP server settings.
type GlobalConfig struct {
	// Mode selects the server operating mode: "workstation" (default) or "hosted".
	// When set to "hosted" in settings.yaml, the server behaves as if --hosted were passed.
	// The legacy value "production" is also accepted for backward compatibility.
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty" koanf:"mode"`

	// Hub API server settings
	Hub HubServerConfig `json:"hub" yaml:"hub" koanf:"hub"`

	// Relay holds the settings of a separate relay process (scion server
	// --role relay; server.relay).
	Relay RelayServerConfig `json:"relay,omitzero" yaml:"relay,omitempty" koanf:"relay"`

	// MCP holds settings for the MCP server listener (server.mcp).
	MCP MCPServerConfig `json:"mcp,omitzero" yaml:"mcp,omitempty" koanf:"mcp"`

	// Runtime Broker API server settings
	RuntimeBroker RuntimeBrokerConfig `json:"runtimeBroker" yaml:"runtimeBroker" koanf:"runtimeBroker"`

	// Database settings
	Database DatabaseConfig `json:"database" yaml:"database" koanf:"database"`

	// Authentication settings
	Auth DevAuthConfig `json:"auth" yaml:"auth" koanf:"auth"`

	// OAuth provider settings
	OAuth OAuthConfig `json:"oauth" yaml:"oauth" koanf:"oauth"`

	// OIDCLogin configures an external OIDC provider for web login.
	OIDCLogin OIDCLoginConfig `json:"oidcLogin,omitempty" yaml:"oidcLogin,omitempty" koanf:"oidcLogin"`

	// Storage settings
	Storage StorageConfig `json:"storage" yaml:"storage" koanf:"storage"`

	// Secrets backend settings
	Secrets SecretsConfig `json:"secrets" yaml:"secrets" koanf:"secrets"`

	// Logging settings
	LogLevel string `json:"logLevel" yaml:"logLevel" koanf:"logLevel"`

	// KeyringFile is the path of the server keyring file
	// (server.keyring_file; --keyring-file; SCION_SERVER_KEYRING_FILE): a
	// version-1 JSON keyring (pkg/keyring) read once at startup by the server
	// process, never by the relay role. Only the path lives in settings; the
	// file holds key material and is mounted through the operator's secret
	// delivery. Requires the server.secret_rotation experiment. Never
	// returned or accepted by the server-config API (ptone/scion#1530).
	KeyringFile string `json:"keyringFile,omitempty" yaml:"keyringFile,omitempty" koanf:"keyringFile"`

	// KeyringFileAllowWorldReadable admits a keyring file whose world-read
	// bit is set, with a WARN (server.keyring_file_allow_world_readable;
	// --keyring-file-allow-world-readable;
	// SCION_SERVER_KEYRING_FILE_ALLOW_WORLD_READABLE). Default false: a
	// world-readable keyring file refuses startup. World write or execute is
	// always refused. Operator-controlled only: never returned or accepted by
	// the settings API.
	KeyringFileAllowWorldReadable bool `json:"keyringFileAllowWorldReadable,omitempty" yaml:"keyringFileAllowWorldReadable,omitempty" koanf:"keyringFileAllowWorldReadable"`

	// TrustedProxies lists the IPs or CIDRs of the TLS-terminating proxies
	// in front of the hub (server.trusted_proxies;
	// SCION_SERVER_TRUSTEDPROXIES, comma-separated). The hub trusts
	// X-Forwarded-Proto: https only from a peer in this list, and only for
	// its hub-broker transport check. When the setting is not set at all
	// (TrustedProxiesSet false) a proxy on this host is trusted
	// (TransportTrustedProxies); set to an empty list, no proxy is.
	// Validated at startup (ParseTrustedProxies). Operator-controlled only:
	// never returned or accepted by the settings API.
	TrustedProxies []string `json:"trustedProxies,omitempty" yaml:"trustedProxies,omitempty" koanf:"trustedProxies"`
	// TrustedProxiesSet reports whether any source names
	// server.trusted_proxies, even as an empty list or an empty env value
	// (see markTrustedProxiesSet). LoadGlobalConfig sets it, through
	// ConvertV1ServerToGlobalConfig for settings.yaml (a non-nil
	// V1ServerConfig.TrustedProxies), and ConvertGlobalToV1ServerConfig
	// writes a set but empty list back as trusted_proxies: [].
	TrustedProxiesSet bool `json:"-" yaml:"-" koanf:"-"`

	// Admin mode settings
	AdminMode          bool   `json:"adminMode" yaml:"adminMode" koanf:"adminMode"`
	MaintenanceMessage string `json:"maintenanceMessage" yaml:"maintenanceMessage" koanf:"maintenanceMessage"`

	// DefaultScratchpad controls whether new projects automatically get a
	// "scratchpad" shared directory. Populated from settings.yaml
	// project_defaults.default_scratchpad in file/SQLite mode.
	DefaultScratchpad *bool `json:"-" yaml:"-" koanf:"-"`

	// EnforceBrokerQuotas controls whether the per-broker agent quota cap
	// (max_agents_per_broker) is enforced on create. Populated from
	// settings.yaml quotas.enforce_broker_quotas in file/SQLite mode, so a
	// file-mode admin save takes effect without a restart. nil means
	// unset — the fail-safe default (enforced) applies.
	EnforceBrokerQuotas *bool `json:"-" yaml:"-" koanf:"-"`

	// AgentSecretsUserScopeOnly controls whether agents are restricted to
	// writing user (profile) scope secrets only. Populated from
	// settings.yaml agent_secrets.user_scope_only in file/SQLite mode, so a
	// file-mode admin save takes effect without a restart. nil means
	// unset — the permissive default (agents may write project scope)
	// applies.
	AgentSecretsUserScopeOnly *bool `json:"-" yaml:"-" koanf:"-"`

	// BrokerPolicyAdminManagedOnly controls whether Runtime Broker
	// registration, attachment, placement, and starts are restricted to
	// admin-managed brokers (gated by experiment hub.admin_managed_brokers;
	// ptone/scion#7829). Populated from settings.yaml
	// broker_policy.admin_managed_only in file/SQLite mode. nil means unset
	// (default false).
	BrokerPolicyAdminManagedOnly *bool `json:"-" yaml:"-" koanf:"-"`

	// DefaultHarnessConfig is the hub-level default harness config name.
	// Populated from the top-level default_harness_config key in settings.yaml
	// in file/SQLite mode.
	DefaultHarnessConfig string `json:"-" yaml:"-" koanf:"-"`

	// DefaultRuntimeBroker is the hub-level default runtime broker ID/name/slug.
	// Populated from the top-level default_runtime_broker key in settings.yaml
	// in file/SQLite mode, so a file-mode admin save or broker-deletion clear
	// reaches hubAgentDefaults() without a restart.
	DefaultRuntimeBroker string `json:"-" yaml:"-" koanf:"-"`

	// DefaultTimezone is the hub-level IANA timezone fallback for agent
	// containers with no pinned timezone and no TZ environment variable.
	// Populated from the top-level default_timezone key in settings.yaml in
	// file/SQLite mode, so a file-mode admin save reaches
	// hubAgentDefaults() (and therefore agent create) without a restart.
	DefaultTimezone string `json:"-" yaml:"-" koanf:"-"`

	// DefaultGCPIdentityMode and DefaultGCPIdentityServiceAccountID are the
	// hub-level default GCP identity for new agents. Populated from the
	// top-level keys of the same name in settings.yaml in file/SQLite mode,
	// so a file-mode admin save reaches hubAgentDefaults() without a restart.
	DefaultGCPIdentityMode             string `json:"-" yaml:"-" koanf:"-"`
	DefaultGCPIdentityServiceAccountID string `json:"-" yaml:"-" koanf:"-"`

	// Telemetry default — when set, the Hub exposes this as the default telemetry opt-in
	// state for new agents via GET /api/v1/settings/public.
	TelemetryEnabled *bool `json:"telemetryEnabled,omitempty" yaml:"telemetryEnabled,omitempty" koanf:"telemetryEnabled"`

	// TelemetryConfig holds the full telemetry configuration from settings.yaml.
	// Used to populate default telemetry config on new agents.
	TelemetryConfig *V1TelemetryConfig `json:"-" yaml:"-" koanf:"-"`

	// GitHub App settings
	GitHubApp GitHubAppConfig `json:"githubApp" yaml:"githubApp" koanf:"githubApp"`

	// Jira Cloud site settings
	Jira JiraConfig `json:"jira" yaml:"jira" koanf:"jira"`

	// SCIM 2.0 provisioning settings
	SCIM SCIMConfig `json:"scim" yaml:"scim" koanf:"scim"`

	// Scheduler settings
	Scheduler SchedulerConfig `json:"scheduler" yaml:"scheduler" koanf:"scheduler"`

	// Reincarnate settings (server.reincarnate)
	Reincarnate ReincarnateConfig `json:"reincarnate,omitempty" yaml:"reincarnate,omitempty" koanf:"reincarnate"`

	// OIDC Identity Provider settings
	OIDC OIDCProviderConfig `json:"oidc,omitempty" yaml:"oidc,omitempty" koanf:"oidc"`

	// WorkspaceStorage selects the workspace storage backend for hub-managed
	// project workspaces. Nil or Backend=="" / "local" preserves the legacy
	// node-local behavior. Populated from server.workspace_storage in settings.yaml.
	WorkspaceStorage *V1WorkspaceStorageConfig `json:"-" yaml:"-" koanf:"-"`

	// ProjectStorage is server.project_storage as written (file, then
	// SCION_SERVER_PROJECT_STORAGE_* env). SharedDirStorage and HomeStorage
	// are server.shared_dir_storage and server.home_storage from the file
	// only. ResolveProjectStorage turns the four blocks into the one block
	// the hub uses.
	ProjectStorage   *V1ProjectStorageConfig   `json:"-" yaml:"-" koanf:"-"`
	SharedDirStorage *V1SharedDirStorageConfig `json:"-" yaml:"-" koanf:"-"`
	HomeStorage      *V1HomeStorageConfig      `json:"-" yaml:"-" koanf:"-"`
	// EffectiveProjectStorage is the block ResolveGlobalProjectStorage
	// returned at hub startup; nil means the local backend.
	EffectiveProjectStorage *V1ProjectStorageConfig `json:"-" yaml:"-" koanf:"-"`
	// EffectiveProjectStorageWarnings are that resolution's warnings.
	EffectiveProjectStorageWarnings []string `json:"-" yaml:"-" koanf:"-"`
	// RemovedStorageOverridesFileError is the public message of the removed
	// per-runtime or per-profile storage overrides the global settings file
	// carries, set at hub startup (config.RemovedStorageOverridesError), or
	// "". It is reported, never a refused start (ptone/scion#6371).
	RemovedStorageOverridesFileError string `json:"-" yaml:"-" koanf:"-"`

	// NativeChat controls the built-in chat feature. Nil (absent) means
	// enabled. Populated from server.native_chat in settings.yaml.
	NativeChat *V1NativeChatConfig `json:"-" yaml:"-" koanf:"-"`

	// Federation settings for hub-hub authentication
	Federation FederationConfig `json:"federation,omitempty" yaml:"federation,omitempty" koanf:"federation"`

	// SlowRequestThreshold is the duration after which an HTTP request is
	// logged as slow. Default: 10s when unset/zero.
	SlowRequestThreshold time.Duration `json:"slowRequestThreshold,omitempty" yaml:"slowRequestThreshold,omitempty" koanf:"slowRequestThreshold"`
}

// SchedulerConfig holds configuration for the Hub background task scheduler.
type SchedulerConfig struct {
	// IntervalSeconds is the root ticker interval in seconds. Default: 60.
	IntervalSeconds int `json:"intervalSeconds,omitempty" yaml:"intervalSeconds,omitempty" koanf:"intervalSeconds"`
	// MaxConcurrency limits simultaneous recurring handlers per tick.
	// When nil (unset), the scheduler uses its built-in default of 2.
	// Set to 0 for unlimited (pre-fix behavior).
	MaxConcurrency *int `json:"maxConcurrency,omitempty" yaml:"maxConcurrency,omitempty" koanf:"maxConcurrency"`
}

// ReincarnateConfig holds Hub-side reincarnation settings (server.reincarnate).
type ReincarnateConfig struct {
	MoveBundle MoveBundleConfig `json:"moveBundle,omitempty" yaml:"moveBundle,omitempty" koanf:"moveBundle"`
}

// MoveBundleConfig holds Hub-configured bounds and timeouts for cross-broker
// bundle moves (server.reincarnate.move_bundle, design §3.7). Zero fields fall
// back to the §3.7 defaults when converted to api.MoveBundleLimits.
type MoveBundleConfig struct {
	WorkspaceMaxBytes   int64         `json:"workspaceMaxBytes,omitempty" yaml:"workspaceMaxBytes,omitempty" koanf:"workspaceMaxBytes"`
	WorkspaceMaxEntries int64         `json:"workspaceMaxEntries,omitempty" yaml:"workspaceMaxEntries,omitempty" koanf:"workspaceMaxEntries"`
	HomeMaxBytes        int64         `json:"homeMaxBytes,omitempty" yaml:"homeMaxBytes,omitempty" koanf:"homeMaxBytes"`
	HomeMaxEntries      int64         `json:"homeMaxEntries,omitempty" yaml:"homeMaxEntries,omitempty" koanf:"homeMaxEntries"`
	MaxDepth            int           `json:"maxDepth,omitempty" yaml:"maxDepth,omitempty" koanf:"maxDepth"`
	MaxPathLen          int           `json:"maxPathLen,omitempty" yaml:"maxPathLen,omitempty" koanf:"maxPathLen"`
	PartSize            int64         `json:"partSize,omitempty" yaml:"partSize,omitempty" koanf:"partSize"`
	ExportTimeout       time.Duration `json:"exportTimeout,omitempty" yaml:"exportTimeout,omitempty" koanf:"exportTimeout"`
	ImportTimeout       time.Duration `json:"importTimeout,omitempty" yaml:"importTimeout,omitempty" koanf:"importTimeout"`
	PartStallTimeout    time.Duration `json:"partStallTimeout,omitempty" yaml:"partStallTimeout,omitempty" koanf:"partStallTimeout"`
}

// Default MoveBundleConfig values from design §3.7 (decision D7).
const (
	DefaultMoveBundleWorkspaceMaxBytes   int64 = 4 << 30 // 4 GiB
	DefaultMoveBundleWorkspaceMaxEntries int64 = 250_000
	DefaultMoveBundleHomeMaxBytes        int64 = 1 << 30 // 1 GiB
	DefaultMoveBundleHomeMaxEntries      int64 = 100_000
	DefaultMoveBundleMaxDepth            int   = 64
	DefaultMoveBundleMaxPathLen          int   = 4096
	DefaultMoveBundlePartSize            int64 = 64 << 20 // 64 MiB
	DefaultMoveBundleExportTimeout             = 20 * time.Minute
	DefaultMoveBundleImportTimeout             = 20 * time.Minute
	DefaultMoveBundlePartStallTimeout          = 2 * time.Minute
)

// DefaultMoveBundleConfig returns MoveBundleConfig populated with design §3.7 defaults.
func DefaultMoveBundleConfig() MoveBundleConfig {
	return MoveBundleConfig{
		WorkspaceMaxBytes:   DefaultMoveBundleWorkspaceMaxBytes,
		WorkspaceMaxEntries: DefaultMoveBundleWorkspaceMaxEntries,
		HomeMaxBytes:        DefaultMoveBundleHomeMaxBytes,
		HomeMaxEntries:      DefaultMoveBundleHomeMaxEntries,
		MaxDepth:            DefaultMoveBundleMaxDepth,
		MaxPathLen:          DefaultMoveBundleMaxPathLen,
		PartSize:            DefaultMoveBundlePartSize,
		ExportTimeout:       DefaultMoveBundleExportTimeout,
		ImportTimeout:       DefaultMoveBundleImportTimeout,
		PartStallTimeout:    DefaultMoveBundlePartStallTimeout,
	}
}

// IsZero reports whether all fields of c are unset.
func (c MoveBundleConfig) IsZero() bool {
	return c == (MoveBundleConfig{})
}

// durationToPositiveSeconds converts a positive duration to whole seconds,
// rounding sub-second remainders up to at least 1 so MoveBundleLimits.Validate
// never rejects a positive sub-second config duration as 0.
func durationToPositiveSeconds(d time.Duration) int {
	secs := int((d + time.Second - 1) / time.Second)
	if secs < 1 {
		return 1
	}
	return secs
}

func (c MoveBundleConfig) toAPILimits(jobTimeout time.Duration) api.MoveBundleLimits {
	lim := api.MoveBundleLimits{
		WorkspaceMaxBytes:   DefaultMoveBundleWorkspaceMaxBytes,
		WorkspaceMaxEntries: DefaultMoveBundleWorkspaceMaxEntries,
		HomeMaxBytes:        DefaultMoveBundleHomeMaxBytes,
		HomeMaxEntries:      DefaultMoveBundleHomeMaxEntries,
		MaxDepth:            DefaultMoveBundleMaxDepth,
		MaxPathLen:          DefaultMoveBundleMaxPathLen,
		PartSize:            DefaultMoveBundlePartSize,
		TimeoutSeconds:      durationToPositiveSeconds(jobTimeout),
		PartStallSeconds:    durationToPositiveSeconds(DefaultMoveBundlePartStallTimeout),
	}
	if c.WorkspaceMaxBytes > 0 {
		lim.WorkspaceMaxBytes = c.WorkspaceMaxBytes
	}
	if c.WorkspaceMaxEntries > 0 {
		lim.WorkspaceMaxEntries = c.WorkspaceMaxEntries
	}
	if c.HomeMaxBytes > 0 {
		lim.HomeMaxBytes = c.HomeMaxBytes
	}
	if c.HomeMaxEntries > 0 {
		lim.HomeMaxEntries = c.HomeMaxEntries
	}
	if c.MaxDepth > 0 {
		lim.MaxDepth = c.MaxDepth
	}
	if c.MaxPathLen > 0 {
		lim.MaxPathLen = c.MaxPathLen
	}
	if c.PartSize > 0 {
		lim.PartSize = c.PartSize
	}
	if c.PartStallTimeout > 0 {
		lim.PartStallSeconds = durationToPositiveSeconds(c.PartStallTimeout)
	}
	return lim
}

// ExportLimits converts c into api.MoveBundleLimits for precheck and export
// requests, applying design §3.7 defaults for any unset fields.
func (c MoveBundleConfig) ExportLimits() api.MoveBundleLimits {
	timeout := DefaultMoveBundleExportTimeout
	if c.ExportTimeout > 0 {
		timeout = c.ExportTimeout
	}
	return c.toAPILimits(timeout)
}

// ImportLimits converts c into api.MoveBundleLimits for import requests,
// applying design §3.7 defaults for any unset fields.
func (c MoveBundleConfig) ImportLimits() api.MoveBundleLimits {
	timeout := DefaultMoveBundleImportTimeout
	if c.ImportTimeout > 0 {
		timeout = c.ImportTimeout
	}
	return c.toAPILimits(timeout)
}

// Allowed values for GitHubAppConfig.ExtraReposPolicy.
const (
	GitHubExtraReposPolicyProjectAdmin = "project_admin"
	GitHubExtraReposPolicyHubAdmin     = "hub_admin"
	GitHubExtraReposPolicyOff          = "off"
)

// NormalizeGitHubExtraReposPolicy returns the effective extra-repos policy,
// defaulting to project_admin when empty.
func NormalizeGitHubExtraReposPolicy(v string) string {
	switch v {
	case GitHubExtraReposPolicyProjectAdmin, GitHubExtraReposPolicyHubAdmin, GitHubExtraReposPolicyOff:
		return v
	case "":
		return GitHubExtraReposPolicyProjectAdmin
	default:
		return v
	}
}

// ValidGitHubExtraReposPolicy reports whether v is an explicit valid
// extra-repos policy value ("project_admin", "hub_admin", or "off").
// Empty strings and unknown values are rejected so API writes match the
// opsettings schema enum and cannot cause in-memory/DB divergence.
func ValidGitHubExtraReposPolicy(v string) bool {
	switch v {
	case GitHubExtraReposPolicyProjectAdmin, GitHubExtraReposPolicyHubAdmin, GitHubExtraReposPolicyOff:
		return true
	default:
		return false
	}
}

// GitHubAppConfig holds configuration for the Hub's GitHub App integration.
type GitHubAppConfig struct {
	AppID                 int64    `json:"appId" yaml:"appId" koanf:"appId"`
	PrivateKeyPath        string   `json:"privateKeyPath,omitempty" yaml:"privateKeyPath,omitempty" koanf:"privateKeyPath"`
	PrivateKey            string   `json:"privateKey,omitempty" yaml:"privateKey,omitempty" koanf:"privateKey"`
	WebhookSecret         string   `json:"webhookSecret,omitempty" yaml:"webhookSecret,omitempty" koanf:"webhookSecret"`
	APIBaseURL            string   `json:"apiBaseUrl,omitempty" yaml:"apiBaseUrl,omitempty" koanf:"apiBaseUrl"`
	WebhooksEnabled       bool     `json:"webhooksEnabled,omitempty" yaml:"webhooksEnabled,omitempty" koanf:"webhooksEnabled"`
	InstallationURL       string   `json:"installationUrl,omitempty" yaml:"installationUrl,omitempty" koanf:"installationUrl"`
	AppSlug               string   `json:"appSlug,omitempty" yaml:"appSlug,omitempty" koanf:"appSlug"`
	CommandMentionAliases []string `json:"commandMentionAliases,omitempty" yaml:"commandMentionAliases,omitempty" koanf:"commandMentionAliases"`
	ExtraReposPolicy      string   `json:"extraReposPolicy,omitempty" yaml:"extraReposPolicy,omitempty" koanf:"extraReposPolicy"`
}

// JiraConfig holds configuration for the Hub's Jira Cloud site integration.
type JiraConfig struct {
	SiteURL         string `json:"siteUrl,omitempty" yaml:"siteUrl,omitempty" koanf:"siteUrl"`
	CloudID         string `json:"cloudId,omitempty" yaml:"cloudId,omitempty" koanf:"cloudId"`
	WebhooksEnabled bool   `json:"webhooksEnabled,omitempty" yaml:"webhooksEnabled,omitempty" koanf:"webhooksEnabled"`
	MCPEnabled      bool   `json:"mcpEnabled,omitempty" yaml:"mcpEnabled,omitempty" koanf:"mcpEnabled"`
	MCPURL          string `json:"mcpUrl,omitempty" yaml:"mcpUrl,omitempty" koanf:"mcpUrl"`
	APIBaseURL      string `json:"apiBaseUrl,omitempty" yaml:"apiBaseUrl,omitempty" koanf:"apiBaseUrl"`
	AuthURL         string `json:"authUrl,omitempty" yaml:"authUrl,omitempty" koanf:"authUrl"`
	// AllowNonAtlassianEndpoints is an operator-only server override permitting
	// auth_url, api_base_url, and mcp_url to target non-Atlassian hosts (for
	// local staging/testing). Never writable via the HTTP API or DB opsettings.
	AllowNonAtlassianEndpoints bool `json:"allowNonAtlassianEndpoints,omitempty" yaml:"allowNonAtlassianEndpoints,omitempty" koanf:"allowNonAtlassianEndpoints"`
}

// SCIMConfig holds non-secret configuration for the Hub's SCIM 2.0 provisioning surface.
type SCIMConfig struct {
	Enabled            bool   `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	MaxTokens          int    `json:"maxTokens,omitempty" yaml:"maxTokens,omitempty" koanf:"maxTokens"`
	TokenMaxExpiryDays int    `json:"tokenMaxExpiryDays,omitempty" yaml:"tokenMaxExpiryDays,omitempty" koanf:"tokenMaxExpiryDays"`
	RateLimitPerMinute int    `json:"rateLimitPerMinute,omitempty" yaml:"rateLimitPerMinute,omitempty" koanf:"rateLimitPerMinute"`
	DeleteMode         string `json:"deleteMode,omitempty" yaml:"deleteMode,omitempty" koanf:"deleteMode"`
}

// SecretsConfig holds configuration for the secrets backend.
type SecretsConfig struct {
	// Backend selects the secret storage backend: "local" (default) or "gcpsm".
	Backend string `json:"backend" yaml:"backend" koanf:"backend"`
	// GCPProjectID is the GCP project ID for the GCP Secret Manager backend.
	GCPProjectID string `json:"gcpProjectId" yaml:"gcpProjectId" koanf:"gcpProjectId"`
	// GCPCredentials is the path to GCP credentials JSON or the JSON itself.
	GCPCredentials string `json:"gcpCredentials" yaml:"gcpCredentials" koanf:"gcpCredentials"`
	// GCPReplicationLocations, if non-empty, switches Secret Manager from automatic
	// (global) to user-managed regional replication. Required when org policy
	// constraints/gcp.resourceLocations restricts global resources.
	GCPReplicationLocations []string `json:"gcpReplicationLocations" yaml:"gcpReplicationLocations" koanf:"gcpReplicationLocations"`
}

// StorageConfig holds storage settings.
type StorageConfig struct {
	Provider       string `json:"provider" yaml:"provider" koanf:"provider"`
	Bucket         string `json:"bucket" yaml:"bucket" koanf:"bucket"`
	LocalPath      string `json:"localPath" yaml:"localPath" koanf:"localPath"`
	Region         string `json:"region,omitempty" yaml:"region,omitempty" koanf:"region"`
	Endpoint       string `json:"endpoint,omitempty" yaml:"endpoint,omitempty" koanf:"endpoint"`
	ForcePathStyle bool   `json:"forcePathStyle,omitempty" yaml:"forcePathStyle,omitempty" koanf:"forcePathStyle"`
}

// MCPOAuthStaticClientConfig configures a preregistered public OAuth 2.1 client.
type MCPOAuthStaticClientConfig struct {
	ClientID      string   `json:"clientId,omitempty" yaml:"client_id,omitempty" koanf:"client_id"`
	ClientName    string   `json:"clientName,omitempty" yaml:"client_name,omitempty" koanf:"client_name"`
	RedirectURIs  []string `json:"redirectUris,omitempty" yaml:"redirect_uris,omitempty" koanf:"redirect_uris"`
	AllowedScopes []string `json:"allowedScopes,omitempty" yaml:"allowed_scopes,omitempty" koanf:"allowed_scopes"`
}

// MCPOAuthConfig holds MCP OAuth 2.1 Authorization Server settings.
type MCPOAuthConfig struct {
	StaticClients []MCPOAuthStaticClientConfig `json:"staticClients,omitempty" yaml:"static_clients,omitempty" koanf:"static_clients"`
}

// IsZero reports whether MCPOAuthConfig has no fields set.
func (c MCPOAuthConfig) IsZero() bool {
	return len(c.StaticClients) == 0
}

// MCPServerConfig holds settings for the Scion MCP server listener (server.mcp).
type MCPServerConfig struct {
	Enabled                bool           `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	Host                   string         `json:"host,omitempty" yaml:"host,omitempty" koanf:"host"`
	Port                   int            `json:"port,omitempty" yaml:"port,omitempty" koanf:"port"`
	Path                   string         `json:"path,omitempty" yaml:"path,omitempty" koanf:"path"`
	PublicURL              string         `json:"publicUrl,omitempty" yaml:"publicUrl,omitempty" koanf:"publicUrl"`
	HubEndpoint            string         `json:"hubEndpoint,omitempty" yaml:"hubEndpoint,omitempty" koanf:"hubEndpoint"`
	AllowedOrigins         []string       `json:"allowedOrigins,omitempty" yaml:"allowedOrigins,omitempty" koanf:"allowedOrigins"`
	MaxStreamsPerPrincipal int            `json:"maxStreamsPerPrincipal,omitempty" yaml:"maxStreamsPerPrincipal,omitempty" koanf:"maxStreamsPerPrincipal"`
	StreamWait             time.Duration  `json:"streamWait,omitempty" yaml:"streamWait,omitempty" koanf:"streamWait"`
	OAuth                  MCPOAuthConfig `json:"oauth,omitzero" yaml:"oauth,omitempty" koanf:"oauth"`
}

// IsZero reports whether MCPServerConfig has no non-default fields set.
func (c MCPServerConfig) IsZero() bool {
	return !c.Enabled &&
		c.Host == "" &&
		c.Port == 0 &&
		c.Path == "" &&
		c.PublicURL == "" &&
		c.HubEndpoint == "" &&
		len(c.AllowedOrigins) == 0 &&
		c.MaxStreamsPerPrincipal == 0 &&
		c.StreamWait == 0 &&
		c.OAuth.IsZero()
}

// MaxMCPStreamWait is the maximum allowed server.mcp.stream_wait duration,
// matching the Hub's DefaultMaxWait of 55s (design §4.4).
const MaxMCPStreamWait = 55 * time.Second

// ValidateV1MCPConfig validates raw server.mcp settings from settings.yaml,
// rejecting unparseable, non-positive, or above-ceiling (>55s) stream_wait
// values and negative stream caps at config load time rather than silently
// ignoring them.
func ValidateV1MCPConfig(m *V1ServerMCPConfig) error {
	if m == nil {
		return nil
	}
	if m.StreamWait != "" {
		d, err := time.ParseDuration(m.StreamWait)
		if err != nil {
			return fmt.Errorf("server.mcp.stream_wait: invalid duration %q: %w", m.StreamWait, err)
		}
		if d <= 0 {
			return fmt.Errorf("server.mcp.stream_wait: must be positive, got %q", m.StreamWait)
		}
		if d > MaxMCPStreamWait {
			return fmt.Errorf("server.mcp.stream_wait: must not exceed %s (Hub maximum), got %q", MaxMCPStreamWait, m.StreamWait)
		}
	}
	if m.MaxStreamsPerPrincipal < 0 {
		return fmt.Errorf("server.mcp.max_streams_per_principal: must be non-negative, got %d", m.MaxStreamsPerPrincipal)
	}
	return nil
}

func validateMCPGlobalConfig(gc *GlobalConfig) error {
	if gc == nil {
		return nil
	}
	if gc.MCP.MaxStreamsPerPrincipal < 0 {
		return fmt.Errorf("server.mcp.max_streams_per_principal: must be non-negative, got %d", gc.MCP.MaxStreamsPerPrincipal)
	}
	if gc.MCP.StreamWait < 0 {
		return fmt.Errorf("server.mcp.stream_wait: must be non-negative, got %s", gc.MCP.StreamWait)
	}
	if gc.MCP.StreamWait > MaxMCPStreamWait {
		return fmt.Errorf("server.mcp.stream_wait: must not exceed %s (Hub maximum), got %s", MaxMCPStreamWait, gc.MCP.StreamWait)
	}
	return nil
}

// DefaultBrokerHost is the built-in runtime broker listen host
// (server.broker.host) used when settings do not set one.
const DefaultBrokerHost = "0.0.0.0"

// DefaultBrokerCORSAllowedHeaders returns a fresh copy of the default CORS
// allowed headers for the Runtime Broker, including the broker HMAC signing
// headers. Both DefaultGlobalConfig and runtimebroker.DefaultServerConfig use
// this so the two defaults cannot drift.
func DefaultBrokerCORSAllowedHeaders() []string {
	return []string{
		"Authorization",
		"Content-Type",
		"X-Scion-Broker-Token",
		"X-API-Key",
		"X-Scion-Broker-ID",
		"X-Scion-Timestamp",
		"X-Scion-Nonce",
		"X-Scion-Signature",
		"X-Scion-Signed-Headers",
	}
}

// DefaultGlobalConfig returns the default global configuration.
func DefaultGlobalConfig() GlobalConfig {
	return GlobalConfig{
		Hub: HubServerConfig{
			Port:               9810,
			Host:               "0.0.0.0",
			ReadTimeout:        30 * time.Second,
			WriteTimeout:       60 * time.Second,
			CORSEnabled:        true,
			CORSAllowedOrigins: []string{"*"},
			CORSAllowedMethods: []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
			CORSAllowedHeaders: []string{"Authorization", "Content-Type", "X-Scion-Broker-Token", "X-Scion-Agent-Token", "X-API-Key"},
			CORSMaxAge:         3600,
			AdminEmails:        []string{},
		},
		RuntimeBroker: RuntimeBrokerConfig{
			Enabled:                       false,
			Port:                          9800,
			Host:                          DefaultBrokerHost,
			ReadTimeout:                   30 * time.Second,
			WriteTimeout:                  210 * time.Second, // Outlasts the hub's 180s broker request limit (ptone/scion#6829)
			CORSEnabled:                   false,             // off by default with no origins: nothing calls the broker from a browser (opt in with server.broker.cors)
			CORSAllowedOrigins:            []string{},
			CORSAllowedMethods:            []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
			CORSAllowedHeaders:            DefaultBrokerCORSAllowedHeaders(),
			CORSMaxAge:                    3600,
			AllowContainerScriptHarnesses: true,
		},
		Database: DatabaseConfig{
			Driver: "sqlite",
			URL:    "", // Will be set to default path if empty
			// SQLite pool defaults. MaxOpenConns MUST stay 1 to serialize
			// writes; postgres pool defaults are applied in
			// applyDatabasePoolDefaults when Driver == "postgres".
			MaxOpenConns:    1,
			MaxIdleConns:    1,
			ConnMaxLifetime: "0",
			ConnMaxIdleTime: "0",
		},
		Auth: DevAuthConfig{
			Enabled:   false,
			Token:     "",
			TokenFile: "", // Will default to ~/.scion/dev-token
		},
		Storage: StorageConfig{
			Provider: "local",
		},
		Secrets: SecretsConfig{
			Backend: "local",
		},
		LogLevel: "info",
	}
}

// applyDatabasePoolDefaults fills in driver-appropriate connection pool
// defaults for any pool field left unset. It is applied after config loading
// so that postgres deployments get sensible pool sizing without requiring
// every config file to specify it.
//
// For sqlite, MaxOpenConns is forced to 1: more than one open connection
// breaks write serialization and causes "database is locked" errors.
func applyDatabasePoolDefaults(db *DatabaseConfig) {
	switch db.Driver {
	case "postgres":
		// NOTE: the struct-level default for these fields is 1 (the value SQLite
		// REQUIRES to serialize writes — see DefaultGlobalConfig). For a postgres
		// deployment configured purely via env/driver override, that 1 leaks
		// through unchanged, and a plain `<= 0` guard would leave the pool at a
		// single connection. A pool of 1 is pathological for postgres: a
		// singleton scheduler handler that checks out the lone connection to hold
		// an advisory lock then self-deadlocks waiting for a second connection to
		// do its work, and every API request serializes behind it (~55s context
		// deadlines). Treat the leaked SQLite default (<= 1) as "unset" so
		// postgres always gets a real pool. An operator who genuinely wants a
		// tiny pool can still request 2+.
		if db.MaxOpenConns <= 1 {
			// Conservative per-replica default so several replicas fit within a
			// modest Postgres connection budget. The connection ceiling for N
			// replicas is roughly N × (MaxOpenConns + event pool + 1 listener +
			// brokers); see CONNECTION-BUDGET.md. With 2+ Cloud Run min-instances
			// and a CloudSQL db-g1-small limit of ~25 connections, 5 per replica
			// keeps the total (2×5 + overhead) safely under the limit.
			db.MaxOpenConns = 5
		}
		if db.MaxIdleConns <= 1 {
			db.MaxIdleConns = 2
		}
		if db.EventPoolMaxConns <= 0 {
			db.EventPoolMaxConns = DefaultPostgresEventPoolMaxConns
		}
		if db.CommandBusMaxConns <= 0 {
			db.CommandBusMaxConns = DefaultPostgresCommandBusMaxConns
		}
		if db.PluginMaxOpenConns <= 1 {
			// A single-connection pool self-deadlocks Postgres HA plugins that
			// pin one connection for an advisory lock while serving queries.
			db.PluginMaxOpenConns = DefaultPostgresPluginMaxOpenConns
		}
		if db.ConnMaxLifetime == "" {
			db.ConnMaxLifetime = "30m"
		}
		if db.ConnMaxIdleTime == "" {
			// Shorter than CloudSQL's ~10m idle timeout so the pool recycles a
			// connection before the remote silently drops it.
			db.ConnMaxIdleTime = "5m"
		}
	case "sqlite":
		// Load-bearing: SQLite must use a single open connection.
		db.MaxOpenConns = 1
		if db.MaxIdleConns <= 0 {
			db.MaxIdleConns = 1
		}
		// No idle recycling for the single local SQLite connection.
		if db.ConnMaxIdleTime == "" {
			db.ConnMaxIdleTime = "0"
		}
	}
}

// LoadGlobalConfig loads global configuration using Koanf with priority:
// 1. Embedded defaults
// 2. Global config: settings.yaml (server key) OR server.yaml (~/.scion/)
// 3. Local config: settings.yaml (server key) OR server.yaml (./server.yaml or specified path)
// 4. Environment variables (SCION_SERVER_ prefix)
//
// If settings.yaml contains a "server" key, it is preferred over server.yaml.
// If both exist in the same directory, a deprecation warning is emitted to stderr.
func LoadGlobalConfig(configPath string) (*GlobalConfig, error) {
	// Try loading from settings.yaml first (versioned path)
	gc, ok, err := loadGlobalConfigFromSettings(configPath)
	if err != nil {
		return nil, err
	}
	if ok {
		if err := validateInitFirewallConfigs(gc); err != nil {
			return nil, err
		}
		if err := validateConduitDeliverRuntimesConfig(gc); err != nil {
			return nil, err
		}
		if err := validateMCPGlobalConfig(gc); err != nil {
			return nil, err
		}
		markTrustedProxiesSet(gc, nil)
		return gc, nil
	}

	// Fall back to legacy server.yaml path. No settings.yaml had a "server"
	// key, but a settings.yaml may still carry top-level hub sections
	// (quotas, agent_secrets, default_timezone, ...); honour them so a
	// file-mode reload does not reset those live values (ptone/scion#2284).
	gc, err = loadGlobalConfigLegacy(configPath, findTopLevelSettingsRaw(configPath))
	if err != nil {
		return nil, err
	}
	if err := validateInitFirewallConfigs(gc); err != nil {
		return nil, err
	}
	if err := validateConduitDeliverRuntimesConfig(gc); err != nil {
		return nil, err
	}
	if err := validateMCPGlobalConfig(gc); err != nil {
		return nil, err
	}
	markTrustedProxiesSet(gc, nil)
	return gc, nil
}

func validateConduitDeliverRuntimesConfig(gc *GlobalConfig) error {
	if gc == nil || gc.RuntimeBroker.ConduitDeliverRuntimes == nil {
		return nil
	}
	normalized, err := NormalizeConduitDeliverRuntimes(gc.RuntimeBroker.ConduitDeliverRuntimes)
	if err != nil {
		return fmt.Errorf("invalid server.broker.conduit_deliver_runtimes: %w", err)
	}
	gc.RuntimeBroker.ConduitDeliverRuntimes = normalized
	return nil
}

func validateInitFirewallConfigs(gc *GlobalConfig) error {
	if gc == nil {
		return nil
	}
	if gc.RuntimeBroker.InitFirewall != nil {
		policy, err := gc.RuntimeBroker.InitFirewall.Normalize()
		if err != nil {
			return fmt.Errorf("invalid server.broker.init_firewall: %w", err)
		}
		gc.RuntimeBroker.InitFirewall.AllowDomains = policy.AllowDomains
		gc.RuntimeBroker.InitFirewall.AllowSSH = policy.AllowSSH
	}
	if gc.Hub.InitFirewall != nil {
		policy, err := gc.Hub.InitFirewall.Normalize()
		if err != nil {
			return fmt.Errorf("invalid server.hub.init_firewall: %w", err)
		}
		gc.Hub.InitFirewall.AllowDomains = policy.AllowDomains
		gc.Hub.InitFirewall.AllowSSH = policy.AllowSSH
	}
	return nil
}

// markTrustedProxiesSet sets gc.TrustedProxiesSet when server.trusted_proxies
// has a value or any of its SCION_SERVER_* names is defined, even as an
// empty string (lookupEnv, os.LookupEnv when nil). The file sources mark it
// themselves when they hold the key, even as an empty list.
func markTrustedProxiesSet(gc *GlobalConfig, lookupEnv func(string) (string, bool)) {
	if len(gc.TrustedProxies) > 0 {
		gc.TrustedProxiesSet = true
		return
	}
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	for _, name := range trustedProxiesEnvNames() {
		if _, ok := lookupEnv(name); ok {
			gc.TrustedProxiesSet = true
			return
		}
	}
}

// trustedProxiesEnvNames returns the SCION_SERVER_* names that set
// server.trusted_proxies: the canonical name and its aliases.
func trustedProxiesEnvNames() []string {
	for _, e := range ServerEnvEntries() {
		if e.Path == TrustedProxiesKey {
			return append([]string{e.Canonical}, e.Aliases...)
		}
	}
	return []string{"SCION_SERVER_TRUSTEDPROXIES"}
}

// loadGlobalConfigFromSettings attempts to load server config from settings.yaml files.
// Returns (config, true, nil) if settings.yaml had a valid server key,
// (nil, false, err) on a settings.yaml or server-section decode error, and
// (nil, false, nil) when no settings.yaml has a server key.
func loadGlobalConfigFromSettings(configPath string) (*GlobalConfig, bool, error) {
	src := resolveServerSettingsSource(configPath)
	if src.err != nil {
		return nil, false, src.err
	}
	if src.globalDir == "" || src.legacy {
		return nil, false, nil
	}
	globalDir := src.globalDir
	gc := src.gc

	// Emit deprecation warning if server.yaml also exists
	if hasServerYAML(globalDir) {
		fmt.Fprintf(os.Stderr, "Warning: Both settings.yaml (server key) and server.yaml exist in %s. Using settings.yaml. server.yaml is deprecated; move its contents under the server key in settings.yaml and remove it (ptone/scion#3116).\n", globalDir)
	}
	if dir := src.configDir; dir != "" && !sameDir(dir, globalDir) && hasServerYAML(dir) {
		fmt.Fprintf(os.Stderr, "Warning: Both settings.yaml (server key) and server.yaml exist in %s. Using settings.yaml. server.yaml is deprecated.\n", dir)
	}

	// Apply environment variable overrides (SCION_SERVER_ prefix).
	// Without this, env vars are ignored when config comes from settings.yaml.
	if err := applyEnvOverrides(gc); err != nil {
		return nil, false, err
	}

	// Apply database URL default if needed
	if gc.Database.URL == "" && gc.Database.Driver == "sqlite" {
		gc.Database.URL = filepath.Join(globalDir, "hub.db")
	}
	applyDatabasePoolDefaults(&gc.Database)

	return gc, true, nil
}

// serverSettingsSource is where the server's settings come from for a given
// --config path. resolveServerSettingsSource is the single rule shared by
// LoadGlobalConfig (startup and file-mode reload) and
// LoadBootstrapKoanfWithConfigPath (DB-tier bootstrap), so both take the
// server block and the top-level hub sections from the same settings.yaml
// (ptone/scion#3070).
type serverSettingsSource struct {
	globalDir string // "" when the global dir cannot be resolved
	configDir string // directory of configPath ("" when unset or missing)
	// configFile is configPath when it names a file, else "".
	configFile string
	// settingsDir is the directory whose settings.yaml supplies the server
	// block and the top-level hub sections: the global dir when its
	// settings.yaml has a server key, else configDir when its settings.yaml
	// has one. In legacy mode (no server key in either) it is the first of
	// the two with a readable settings.yaml, as findTopLevelSettingsRaw
	// reads it, or "" when neither has one.
	settingsDir string
	// legacy reports that neither settings.yaml has a server key, so the
	// server block comes from server.yaml (loadGlobalConfigLegacy).
	legacy bool
	// gc is the server config parsed from settingsDir (nil in legacy mode or
	// when err != nil).
	gc *GlobalConfig
	// err is non-nil when a candidate settings.yaml cannot be read/parsed or
	// its server section fails to decode; resolution stops without falling
	// back to --config or legacy server.yaml (ptone/scion#6187).
	err error
}

// configPathDir returns the directory of configPath (configPath itself when
// it is a directory) and, when configPath names a file, that file. Both are
// "" when configPath is empty or does not exist.
func configPathDir(configPath string) (dir, file string) {
	if configPath == "" {
		return "", ""
	}
	info, err := os.Stat(configPath)
	if err != nil {
		return "", ""
	}
	if info.IsDir() {
		return configPath, ""
	}
	return filepath.Dir(configPath), configPath
}

// resolveServerSettingsSource applies the --config resolution rule: the
// global settings.yaml wins when it has a server key; the --config
// directory's settings.yaml is used only when the global one has none.
func resolveServerSettingsSource(configPath string) serverSettingsSource {
	var src serverSettingsSource
	if globalDir, err := GetGlobalDir(); err == nil {
		src.globalDir = globalDir
	}
	src.configDir, src.configFile = configPathDir(configPath)

	if src.globalDir != "" {
		gc, found, err := loadServerFromSettingsFile(src.globalDir)
		if err != nil {
			src.settingsDir, src.err = src.globalDir, err
			return src
		}
		if found {
			src.settingsDir, src.gc = src.globalDir, gc
			return src
		}
	}
	if src.configDir != "" && (src.globalDir == "" || !sameDir(src.configDir, src.globalDir)) {
		gc, found, err := loadServerFromSettingsFile(src.configDir)
		if err != nil {
			src.settingsDir, src.err = src.configDir, err
			return src
		}
		if found {
			src.settingsDir, src.gc = src.configDir, gc
			return src
		}
	}

	src.legacy = true
	for _, dir := range []string{src.globalDir, src.configDir} {
		if dir == "" {
			continue
		}
		if _, ok := readSettingsFileRaw(dir); ok {
			src.settingsDir = dir
			break
		}
	}
	return src
}

// LegacyServerConfigSources returns the legacy server.yaml files the server
// config would be loaded from when no settings.yaml has a server key (the
// global dir, the --config path or file, else ./server.yaml), as
// loadGlobalConfigLegacy resolves them.
func LegacyServerConfigSources(configPath string) []string {
	return serverConfigSources(configPath)
}

// serverConfigSources resolves the actual server.yaml/server.yml file path(s)
// loadGlobalConfigLegacy reads (global dir plus the effective local config
// location) for the unused-keys warning's dedup key and log message. This
// mirrors what that function actually loads (step 2 and step 3 below,
// including loadServerConfigFile's own yaml/yml lookup), not just the
// directories it looks in: a directory with no server config file is
// omitted, matching settingsHierarchySources, and a relative configPath (or
// the default ".") is resolved to an absolute path so it isn't ambiguous in
// a hub or broker log where the process's cwd isn't obvious. Like
// settingsHierarchySources, a resolved path already seen (e.g. configPath, or
// the cwd it defaults to, is the global dir itself) is not listed twice.
func serverConfigSources(configPath string) []string {
	add := func(out []string, path string) []string {
		for _, seen := range out {
			if sameDir(seen, path) {
				return out
			}
		}
		return append(out, path)
	}

	var out []string
	if globalDir, err := GetGlobalDir(); err == nil && globalDir != "" {
		if path := GetServerConfigPath(globalDir); path != "" {
			out = add(out, path)
		}
	}

	dir := configPath
	if dir == "" {
		dir = "."
	}
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		// configPath names a file directly; loadGlobalConfigLegacy loads it
		// as-is in that case (see step 3 below).
		path := dir
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		out = add(out, path)
	} else if path := GetServerConfigPath(dir); path != "" {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		out = add(out, path)
	}

	return out
}

// loadGlobalConfigLegacy loads global configuration from server.yaml files using the legacy path.
// topLevel, when non-nil, is a parsed settings.yaml without a "server" key
// whose top-level hub sections are applied on top of server.yaml and below
// SCION_SERVER_* env vars, matching the precedence of the settings.yaml path.
func loadGlobalConfigLegacy(configPath string, topLevel map[string]interface{}) (*GlobalConfig, error) {
	k := koanf.New(".")

	// 1. Load embedded defaults
	defaults := DefaultGlobalConfig()
	if err := k.Load(confmap.Provider(map[string]interface{}{
		"hub.port":               defaults.Hub.Port,
		"hub.host":               defaults.Hub.Host,
		"hub.readTimeout":        defaults.Hub.ReadTimeout,
		"hub.writeTimeout":       defaults.Hub.WriteTimeout,
		"hub.corsEnabled":        defaults.Hub.CORSEnabled,
		"hub.corsAllowedOrigins": defaults.Hub.CORSAllowedOrigins,
		"hub.corsAllowedMethods": defaults.Hub.CORSAllowedMethods,
		"hub.corsAllowedHeaders": defaults.Hub.CORSAllowedHeaders,
		"hub.corsMaxAge":         defaults.Hub.CORSMaxAge,
		// RuntimeBroker defaults
		"runtimeBroker.enabled":                       defaults.RuntimeBroker.Enabled,
		"runtimeBroker.port":                          defaults.RuntimeBroker.Port,
		"runtimeBroker.host":                          defaults.RuntimeBroker.Host,
		"runtimeBroker.readTimeout":                   defaults.RuntimeBroker.ReadTimeout,
		"runtimeBroker.writeTimeout":                  defaults.RuntimeBroker.WriteTimeout,
		"runtimeBroker.corsEnabled":                   defaults.RuntimeBroker.CORSEnabled,
		"runtimeBroker.corsAllowedOrigins":            defaults.RuntimeBroker.CORSAllowedOrigins,
		"runtimeBroker.corsAllowedMethods":            defaults.RuntimeBroker.CORSAllowedMethods,
		"runtimeBroker.corsAllowedHeaders":            defaults.RuntimeBroker.CORSAllowedHeaders,
		"runtimeBroker.corsMaxAge":                    defaults.RuntimeBroker.CORSMaxAge,
		"runtimeBroker.allowContainerScriptHarnesses": defaults.RuntimeBroker.AllowContainerScriptHarnesses,
		// Database defaults
		"database.driver": defaults.Database.Driver,
		"database.url":    defaults.Database.URL,
		// Auth defaults
		"auth.devMode":           defaults.Auth.Enabled,
		"auth.devToken":          defaults.Auth.Token,
		"auth.devTokenFile":      defaults.Auth.TokenFile,
		"auth.authorizedDomains": []string{},
		// OAuth defaults (empty by default, loaded from env/config)
		// Web OAuth client config
		"oauth.web.google.clientId":     "",
		"oauth.web.google.clientSecret": "",
		"oauth.web.github.clientId":     "",
		"oauth.web.github.clientSecret": "",
		// CLI OAuth client config
		"oauth.cli.google.clientId":     "",
		"oauth.cli.google.clientSecret": "",
		"oauth.cli.github.clientId":     "",
		"oauth.cli.github.clientSecret": "",
		// Device OAuth client config
		"oauth.device.google.clientId":     "",
		"oauth.device.google.clientSecret": "",
		"oauth.device.github.clientId":     "",
		"oauth.device.github.clientSecret": "",
		// OIDC Login defaults (external OIDC provider for web login)
		"oidcLogin.enabled":      false,
		"oidcLogin.displayName":  "",
		"oidcLogin.issuerUrl":    "",
		"oidcLogin.clientId":     "",
		"oidcLogin.clientSecret": "",
		// Storage defaults
		"storage.provider":       defaults.Storage.Provider,
		"storage.bucket":         defaults.Storage.Bucket,
		"storage.localPath":      defaults.Storage.LocalPath,
		"storage.region":         defaults.Storage.Region,
		"storage.endpoint":       defaults.Storage.Endpoint,
		"storage.forcePathStyle": defaults.Storage.ForcePathStyle,
		// Secrets backend defaults
		"secrets.backend":        defaults.Secrets.Backend,
		"secrets.gcpProjectId":   defaults.Secrets.GCPProjectID,
		"secrets.gcpCredentials": defaults.Secrets.GCPCredentials,
		"logLevel":               defaults.LogLevel,
		"adminMode":              defaults.AdminMode,
		"maintenanceMessage":     defaults.MaintenanceMessage,
	}, "."), nil); err != nil {
		return nil, err
	}

	// 2. Load global config (~/.scion/server.yaml)
	if globalDir, err := GetGlobalDir(); err == nil {
		loadServerConfigFile(k, globalDir)
	}

	// 3. Load local config
	if configPath != "" {
		// Check if configPath is a file or directory
		info, err := os.Stat(configPath)
		if err == nil {
			if info.IsDir() {
				loadServerConfigFile(k, configPath)
			} else {
				_ = k.Load(file.Provider(configPath), yaml.Parser())
			}
		}
	} else {
		// Try current directory
		loadServerConfigFile(k, ".")
	}

	// Check for unrecognized keys BEFORE environment variables are loaded.
	// SCION_SERVER_* env vars that do not map to GlobalConfig fields would
	// produce false-positive warnings if the check ran after merging env vars.
	{
		var probe GlobalConfig
		_ = unmarshalWithUnusedKeyCheck(k, &probe, "server config", serverConfigSources(configPath))
	}
	// server.yaml names trustedProxies with a non-null value, even as an
	// empty list: the operator chose a list (GlobalConfig.TrustedProxiesSet).
	// A YAML null is treated as unset, matching settings.yaml.
	trustedProxiesInFile := k.Exists("trustedProxies") && k.Get("trustedProxies") != nil

	// 3b. settings.yaml top-level telemetry.enabled. Of the top-level
	// sections only telemetryEnabled is env-overridable (the rest are
	// koanf:"-"), so it is merged here, above server.yaml's telemetryEnabled
	// and below env. The remaining sections are applied after Unmarshal.
	if enabled := topLevelTelemetryEnabled(topLevel); enabled != nil {
		_ = k.Set("telemetryEnabled", *enabled)
	}

	// 4. Load environment variables (SCION_SERVER_ prefix) through the env
	// mapping table (envKeyToConfigKey):
	//       SCION_SERVER_HUB_PORT -> hub.port
	//       SCION_SERVER_LOGLEVEL -> logLevel
	//       SCION_SERVER_OAUTH_CLI_GOOGLE_CLIENTID -> oauth.cli.google.clientId
	_ = k.Load(nonEmptyEnvProvider("SCION_SERVER_", envKeyToConfigKey), nil)
	splitKoanfListKeys(k, envListConfigKeys)

	// Unmarshal into GlobalConfig struct
	config := &GlobalConfig{
		Hub: HubServerConfig{
			CORSAllowedOrigins: make([]string, 0),
			CORSAllowedMethods: make([]string, 0),
			CORSAllowedHeaders: make([]string, 0),
		},
		RuntimeBroker: RuntimeBrokerConfig{
			CORSAllowedOrigins: make([]string, 0),
			CORSAllowedMethods: make([]string, 0),
			CORSAllowedHeaders: make([]string, 0),
		},
	}

	if err := k.Unmarshal("", config); err != nil {
		return nil, err
	}

	// Flat Runtime Broker instances are configured only under
	// server.broker.instances in settings.yaml, never in legacy server.yaml.
	if len(config.RuntimeBroker.Instances) > 0 {
		return nil, ErrRuntimeBrokerInstancesInServerYAML
	}

	if topLevel != nil {
		// TelemetryEnabled already holds server.yaml < settings.yaml < env
		// (step 3b); keep it rather than let the file value win over env.
		telemetryEnabled := config.TelemetryEnabled
		applyTopLevelSettingsSections(config, topLevel)
		config.TelemetryEnabled = telemetryEnabled
	}
	// The env overrides the koanf:"-" settings too, above their file values.
	if err := applyEnvToOutsideKoanfFields(config); err != nil {
		return nil, err
	}
	config.TrustedProxiesSet = trustedProxiesInFile

	// Apply defaults for database path if not set
	if config.Database.URL == "" && config.Database.Driver == "sqlite" {
		if globalDir, err := GetGlobalDir(); err == nil {
			config.Database.URL = filepath.Join(globalDir, "hub.db")
		} else {
			config.Database.URL = "hub.db"
		}
	}
	applyDatabasePoolDefaults(&config.Database)

	// Normalize list settings (see normalizeListSettings).
	normalizeListSettings(config)

	// D11-fix: normalize AdminEmails for ALL list shapes (YAML list, env-var,
	// comma-separated). Apply TrimSpace + ToLower and drop empty entries so
	// that both matchers (determineUserRole, ReconcileSuperAdminBindings)
	// compare against the same normalization the user store uses.
	config.Hub.AdminEmails = SanitizeEmailList(config.Hub.AdminEmails)

	return config, nil
}

// SanitizeEmailList normalizes an email list by trimming whitespace, lowering
// case, and dropping empty entries. This ensures matchers (determineUserRole,
// ReconcileSuperAdminBindings) compare against the same normalization the user
// store uses (normalizeEmail: TrimSpace + ToLower). Exported so the hub server
// can reuse it wherever AdminEmails enters the system (config load, operational
// settings propagation, CLI flag parsing).
func SanitizeEmailList(emails []string) []string {
	result := make([]string, 0, len(emails))
	for _, e := range emails {
		e = strings.ToLower(strings.TrimSpace(e))
		if e != "" {
			result = append(result, e)
		}
	}
	return result
}

// parseCommaSeparatedList parses a comma-separated string into a slice.
func parseCommaSeparatedList(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}

// envKeyToConfigKey maps a Layer-0 SCION_SERVER_* env name (after the prefix)
// to its GlobalConfig koanf path through the env mapping table
// (server_env_table.go): Layer-1 operational settings are dropped.
// A canonical name or an alias of a Layer-0 setting lands on the entry's
// GlobalConfig path, and "" (dropped) when GlobalConfig has no koanf field
// for the setting or the alias is overridden (resolveServerEnv). A name read
// directly with os.Getenv (directServerEnvNames) is dropped. Any other name
// resolves against GlobalConfig's koanf tags one segment per field (also
// dropped if its settings path is Layer-1), else to its lower-case segments
// joined with ".".
// Example: HUB_PORT -> hub.port
func envKeyToConfigKey(envKey string) string {
	name := serverEnvPrefix + envKey
	if isServerEnvInert(name) {
		return ""
	}
	if e, _, ok := lookupServerEnv(name); ok {
		if isLayer1KeyForServerEnv(e.Path) {
			return ""
		}
		if e, ok := resolveServerEnv(name, false); ok {
			return e.GlobalConfig
		}
		return "" // an alias the canonical name (or an earlier alias) overrides
	}
	if directServerEnvNames[strings.ToUpper(name)] {
		return "" // read directly with os.Getenv, never a GlobalConfig field
	}
	if _, ok := lookupLayer1SeedExcludedEnv(strings.ToUpper(name)); ok {
		return ""
	}
	if _, ok := parseSystemOneSecretNamesEnvRest(envKey); ok {
		return "" // decoded by applySystemOneSecretNamesEnv after file load
	}
	// The residue takes one segment per GlobalConfig field (the collapsed
	// spelling, as before the table): SCION_SERVER_ADMIN_MODE does not
	// become adminMode.
	segs := strings.Split(strings.ToLower(envKey), "_")
	if isLayer1KeyForServerEnv(settingsEnvResidue(segs, true, true)) {
		return ""
	}
	if p, end, ok := koanfTagPathEnd(reflect.TypeOf(GlobalConfig{}), segs); ok && !isObjectListType(end) &&
		derefType(end).Kind() != reflect.Map &&
		!ownsGlobalConfigEnvPath(strings.Join(p, ".")) {
		return strings.Join(p, ".")
	}
	return strings.Join(segs, ".")
}

// serverEnvToOpsettingsKey maps a Layer-0 SCION_SERVER_* env name (after the
// prefix) to the opsettings koanf keyspace (settings paths) through the env
// mapping table: HUB_PORT -> server.hub.port. Layer-1 operational settings
// are dropped so LoadEnvKoanf yields Layer-0 paths only.
func serverEnvToOpsettingsKey(envKey string) string {
	name := serverEnvPrefix + envKey
	if isServerEnvInert(name) {
		return ""
	}
	if e, _, ok := lookupServerEnv(name); ok {
		if isLayer1KeyForServerEnv(e.Path) {
			return ""
		}
		if e, ok := resolveServerEnv(name, false); ok {
			return e.Path
		}
		return ""
	}
	if directServerEnvNames[strings.ToUpper(name)] {
		return ""
	}
	if _, ok := lookupLayer1SeedExcludedEnv(strings.ToUpper(name)); ok {
		return ""
	}
	if adapter, ok := parseSystemOneSecretNamesEnvRest(envKey); ok {
		if adapter == "" {
			return SystemOneSecretNamesKey
		}
		return SystemOneSecretNamesKey + "." + adapter
	}
	path := settingsEnvResidue(strings.Split(strings.ToLower(envKey), "_"), true, true)
	if isLayer1KeyForServerEnv(path) {
		return ""
	}
	return path
}

// seedEnvToOpsettingsKey maps a SCION_SEED_* env name (after the prefix) to
// the opsettings koanf keyspace. A server setting carries an explicit
// SERVER_ segment in front of its SCION_SERVER_* name
// (SCION_SEED_SERVER_HUB_ADMINEMAILS); any other setting takes its
// SCION_SERVER_* name with SCION_SERVER_ replaced by SCION_SEED_
// (SCION_SEED_DEFAULTMODEL).
func seedEnvToOpsettingsKey(envKey string) string {
	up := strings.ToUpper(envKey)
	if rest, ok := strings.CutPrefix(up, "SERVER_"); ok {
		name := serverEnvPrefix + rest
		if isServerEnvInert(name) {
			return ""
		}
		if e, _, ok := lookupServerEnv(name); ok && strings.HasPrefix(e.Path, "server.") {
			if e, ok := resolveServerEnv(seedEnvPrefix+up, true); ok {
				return e.Path
			}
			return ""
		}
		return settingsEnvResidue(strings.Split(strings.ToLower(rest), "_"), true, false)
	}
	if e, _, ok := lookupServerEnv(serverEnvPrefix + up); ok && !strings.HasPrefix(e.Path, "server.") {
		if e, ok := resolveServerEnv(seedEnvPrefix+up, true); ok {
			return e.Path
		}
		return ""
	}
	return settingsEnvResidue(strings.Split(strings.ToLower(envKey), "_"), false, true)
}

// settingsEnvResidue maps the env segments of a name the table does not
// hold to a settings path. With server true it tries V1ServerConfig (the
// result goes under server.); with topLevel true it tries the map-valued
// top-level settings (profiles, runtimes, harness_configs). A full match
// (envSegmentsKoanfPath) wins; else the longest matched prefix plus the
// rest of the segments (SHAREDDIRSTORAGE -> server.shared_dir_storage,
// HARNESSCONFIGS_CLAUDE_ENV_X -> harness_configs.claude.env.x). With server
// true and topLevel false the result is always under server. A result that
// would be a table path or a whole list of objects falls back to the
// segments joined with ".", so a misspelt name never reaches a table
// setting.
func settingsEnvResidue(segs []string, server, topLevel bool) string {
	key := strings.Join(segs, ".")
	serverType := reflect.TypeOf(V1ServerConfig{})
	rootType := reflect.TypeOf(VersionedSettings{})
	mapRoot := false
	if f, _, ok := fieldByNormTag(rootType, normEnvKey(segs[0])); ok && derefType(f.Type).Kind() == reflect.Map {
		mapRoot = topLevel
	}
	if server {
		owned := func(p string) bool { return ownsServerEnvPath("server." + p) }
		if p, ok := serverEnvResidue(serverType, segs, owned); ok {
			return "server." + p
		}
	}
	if mapRoot {
		if p, ok := serverEnvResidue(rootType, segs, ownsServerEnvPath); ok {
			return p
		}
	}
	// unusable reports a prefix match that must not be used: none, a
	// table path, or a whole list of objects.
	unusable := func(tags, rest []string, end reflect.Type, path string) bool {
		return len(tags) == 0 || ownsServerEnvPath(path) || (len(rest) == 0 && isObjectListType(end))
	}
	if server {
		tags, rest, end := envSegmentsKoanfPrefix(serverType, segs)
		if len(tags) > 0 || !topLevel {
			p := strings.Join(append(tags, rest...), ".")
			if unusable(tags, rest, end, "server."+p) {
				p = key
			}
			return "server." + p
		}
	}
	if mapRoot {
		tags, rest, end := envSegmentsKoanfPrefix(rootType, segs)
		if p := strings.Join(append(tags, rest...), "."); !unusable(tags, rest, end, p) {
			return p
		}
	}
	return key
}

// nonEmptyEnvProvider returns a koanf env provider for the variables with the
// given prefix. mapKey receives the name with the prefix stripped and returns
// the koanf key. An exported but empty variable is treated as unset, so it
// never replaces a value from a lower layer with an empty string or list.
// This matches the settings overlay (see LoadVersionedSettings).
func nonEmptyEnvProvider(prefix string, mapKey func(string) string) *env.Env {
	return env.ProviderWithValue(prefix, ".", func(name, value string) (string, interface{}) {
		if value == "" {
			return "", nil
		}
		return mapKey(strings.TrimPrefix(name, prefix)), value
	})
}

// LoadEnvKoanf returns a koanf instance loaded with only Layer-0
// SCION_SERVER_* environment variables (no file, no defaults, no Layer-1
// operational settings). Keys are mapped to the opsettings registry keyspace
// (snake_case with server.* prefix where appropriate).
func LoadEnvKoanf() *koanf.Koanf {
	k := koanf.New(".")
	_ = k.Load(nonEmptyTypedEnvProvider("SCION_SERVER_", serverEnvToOpsettingsKey), nil)
	return k
}

// LoadSeedEnvKoanf returns a koanf instance loaded with only the SCION_SEED_*
// environment variables (no file, no defaults). Uses seedEnvToOpsettingsKey to
// produce snake_case keys matching the opsettings registry and settings.yaml.
// e.g. SCION_SEED_SERVER_HUB_ADMINEMAILS → server.hub.admin_emails
func LoadSeedEnvKoanf() *koanf.Koanf {
	k := koanf.New(".")
	_ = k.Load(nonEmptyTypedEnvProvider("SCION_SEED_", seedEnvToOpsettingsKey), nil)
	return k
}

// LoadFileBootstrapKoanf builds the unseeded bootstrap merge: coded defaults
// and settings.yaml (plus legacy server.yaml and the --config location), with
// no SCION_SEED_* and no SCION_SERVER_* layer. Used for admin view provenance
// hints and startup fallback (ptone/scion#4826).
func LoadFileBootstrapKoanf(configPath string) *koanf.Koanf {
	return loadBootstrapKoanf(configPath, false, true)
}

// LoadFileOnlyKoanf builds the file-only bootstrap merge: settings.yaml (plus
// legacy server.yaml and the --config location), without coded defaults,
// SCION_SEED_*, or SCION_SERVER_*. A key it has gets its bootstrap value from
// settings files, so the admin view can tell a file value apart from a coded
// default or a seed value equal to the default (ptone/scion#4983).
func LoadFileOnlyKoanf(configPath string) *koanf.Koanf {
	return loadBootstrapKoanf(configPath, false, false)
}

// loadBootstrapKoanf builds the seed bootstrap merge:
//
//	coded defaults (when withDefaults) → SCION_SEED_* (when withSeed) → settings.yaml / --config
//
// SCION_SERVER_* is never merged into the seed bootstrap.
func loadBootstrapKoanf(configPath string, withSeed, withDefaults bool) *koanf.Koanf {
	return loadBootstrapKoanfWithSeedAdminEmails(configPath, withSeed, withDefaults, nil)
}

func loadBootstrapKoanfWithSeedAdminEmails(configPath string, withSeed, withDefaults bool, seedAdminEmails []string) *koanf.Koanf {
	k := koanf.New(".")
	if withDefaults {
		loadBootstrapDefaults(k)
	}

	// 2. SCION_SEED_* environment variables (snake_case via seedEnvToOpsettingsKey).
	if withSeed {
		seedK := LoadSeedEnvKoanf()
		_ = k.Merge(seedK)
		// 2b. --admin-emails CLI flag (D4a): merged directly above SCION_SEED_*
		// and below settings.yaml / --config so it acts as a seed input only.
		if cleaned := SanitizeEmailList(seedAdminEmails); len(cleaned) > 0 {
			_ = k.Load(confmap.Provider(map[string]interface{}{
				"server.hub.admin_emails": cleaned,
			}, "."), nil)
		}
	}

	// 3. settings.yaml (+ legacy server.yaml).
	globalDir, err := GetGlobalDir()
	if err != nil {
		slog.Warn("loadBootstrapKoanf: failed to resolve global settings directory", "error", err)
	}
	src := resolveServerSettingsSource(configPath)
	if globalDir != "" {
		globalK := koanf.New(".")
		if _, err := loadSettingsFile(globalK, globalDir); err != nil {
			slog.Warn("loadBootstrapKoanf: failed to load settings file", "dir", globalDir, "error", sanitizeSettingsDirLoadError(globalDir, err))
		}
		if configSettingsWin(src, globalDir) {
			// LoadGlobalConfig reads these only from the --config file.
			globalK.Delete("server")
			for _, key := range topLevelSettingsSectionKeys {
				globalK.Delete(key)
			}
		}
		_ = k.Merge(globalK)
		loadServerConfigFile(k, globalDir)
	}
	loadConfigPathFiles(k, src, globalDir)

	// 4. Split comma-separated list values from SCION_SEED_* env vars. Koanf's
	// env provider loads everything as strings; list fields need explicit
	// splitting so ExtractSectionFromKoanf produces JSON arrays, not bare strings.
	splitCommaSeparatedKoanfKeys(k)

	return k
}

// loadBootstrapDefaults loads the coded defaults of the bootstrap merge into k.
func loadBootstrapDefaults(k *koanf.Koanf) {
	// 1. Coded defaults in the opsettings keyspace (server.* snake_case).
	// NOTE: This is a manually maintained subset of GlobalConfig defaults.
	// If new defaulted keys are added to GlobalConfig (or its nested structs),
	// they must be added here too, otherwise bootstrap material will be
	// incomplete for sections that rely on them during initial seeding.
	defaults := DefaultGlobalConfig()
	_ = k.Load(confmap.Provider(map[string]interface{}{
		"server.hub.port":         defaults.Hub.Port,
		"server.hub.host":         defaults.Hub.Host,
		"server.hub.admin_emails": defaults.Hub.AdminEmails,
		"server.database.driver":  defaults.Database.Driver,
		"server.database.url":     defaults.Database.URL,
		"server.auth.dev_mode":    defaults.Auth.Enabled,
		"server.auth.dev_token":   defaults.Auth.Token,
		"server.storage.provider": defaults.Storage.Provider,
		"server.secrets.backend":  defaults.Secrets.Backend,
		"server.log_level":        defaults.LogLevel,
	}, "."), nil)

	// 1b. Embedded agent-defaults (embeds/default_settings.yaml, or the
	// tier-specific variant — see GetDefaultSettingsDataYAML). This is the
	// "coded defaults" layer for default_template/default_harness_config:
	// without it, an un-seeded instance (no settings.yaml on disk, no
	// SCION_SEED_* / SCION_SERVER_* env vars) has these keys entirely absent
	// from bootstrap material, so agent-create requests that omit
	// harnessConfig resolve to an empty name instead of the product default
	// (ptone/scion#1306).
	if agentDefaults := embeddedAgentDefaultsKoanfMap(); len(agentDefaults) > 0 {
		_ = k.Load(confmap.Provider(agentDefaults, "."), nil)
	}
}

// loadConfigPathFiles layers the --config location over k using the same
// resolution rule as LoadGlobalConfig (resolveServerSettingsSource), so the
// DB-tier bootstrap takes the server block and topLevelSettingsSectionKeys
// from the same settings.yaml as the startup/file-mode load:
//   - The global settings.yaml has a server key: it wins, and the --config
//     location adds nothing.
//   - The global settings.yaml has no server key and the --config
//     directory's has one: that file is layered over the global one, from
//     which the caller has removed the server block and the
//     topLevelSettingsSectionKeys (see configSettingsWin).
//   - Neither has a server key (legacy server.yaml): the --config
//     directory's settings.yaml is layered only when there is no global
//     settings.yaml (as findTopLevelSettingsRaw picks it), then the --config
//     server.yaml, or the named file itself, as loadGlobalConfigLegacy
//     layers it over the global server.yaml.
//
// When the --config directory is globalDir (sameDir, so symlinked spellings
// count), its directory-level files are already loaded and are skipped; a
// named legacy file inside it is still layered, as loadGlobalConfigLegacy
// does.
func loadConfigPathFiles(k *koanf.Koanf, src serverSettingsSource, globalDir string) {
	if src.configDir == "" {
		return
	}
	dirIsGlobal := globalDir != "" && sameDir(src.configDir, globalDir)
	loadSettings := func() {
		if _, err := loadSettingsFile(k, src.configDir); err != nil {
			slog.Warn("loadBootstrapKoanf: failed to load settings file", "dir", src.configDir, "error", sanitizeSettingsDirLoadError(src.configDir, err))
		}
	}
	if !src.legacy {
		if !dirIsGlobal && src.settingsDir == src.configDir {
			loadSettings()
		}
		return
	}
	if !dirIsGlobal && src.settingsDir == src.configDir {
		loadSettings()
	}
	if src.configFile == "" {
		if !dirIsGlobal {
			loadServerConfigFile(k, src.configDir)
		}
		return
	}
	switch filepath.Base(src.configFile) {
	case "settings.yaml", "settings.yml", "settings.json":
		// A settings file is never a legacy server config.
	default:
		if err := k.Load(file.Provider(src.configFile), yaml.Parser()); err != nil {
			slog.Warn("loadBootstrapKoanf: failed to load config file", "path", src.configFile, "error", sanitizeYAMLFileLoadError(src.configFile, err))
		}
	}
}

// configSettingsWin reports whether the --config directory's settings.yaml
// supplies the server block and top-level hub sections instead of the global
// one: the global file has no server key and the --config file has one.
func configSettingsWin(src serverSettingsSource, globalDir string) bool {
	return !src.legacy && src.configDir != "" && src.settingsDir == src.configDir &&
		(globalDir == "" || !sameDir(src.configDir, globalDir))
}

// sameDir reports whether a and b name the same directory (or file): the
// same file per os.SameFile when both exist (so a symlinked path matches its
// target), else the same cleaned absolute path.
func sameDir(a, b string) bool {
	if fiA, errA := os.Stat(a); errA == nil {
		if fiB, errB := os.Stat(b); errB == nil {
			return os.SameFile(fiA, fiB)
		}
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return absA == absB
}

// embeddedAgentDefaultsKoanfMap extracts default_template and
// default_harness_config from the embedded default settings YAML
// (GetDefaultSettingsDataYAML — tier-aware: the Cloud Run sandbox tier gets
// its own embedded file) for use as the lowest-precedence "coded defaults"
// layer in loadBootstrapKoanf.
//
// This deliberately reads only those two scalar keys: the embedded file also
// carries runtime/profile sections that are meaningful for the CLI's local
// settings.yaml materialization (config/init.go) but have no equivalent in
// the opsettings agent_defaults section, and pulling them in here would just
// be dead weight in the bootstrap koanf.
//
// Failure to read or parse the embedded file is logged and treated as "no
// embedded agent defaults" rather than a fatal error — bootstrap material
// must still be produced even if this best-effort layer comes up empty.
func embeddedAgentDefaultsKoanfMap() map[string]interface{} {
	data, err := GetDefaultSettingsDataYAML()
	if err != nil {
		slog.Warn("loadBootstrapKoanf: failed to read embedded default settings", "error", err)
		return nil
	}

	var raw map[string]interface{}
	if err := yamlv3.Unmarshal(data, &raw); err != nil {
		slog.Warn("loadBootstrapKoanf: failed to parse embedded default settings", "error", err)
		return nil
	}

	out := make(map[string]interface{}, 2)
	if v, ok := raw["default_template"].(string); ok && v != "" {
		out["default_template"] = v
	}
	if v, ok := raw["default_harness_config"].(string); ok && v != "" {
		out["default_harness_config"] = v
	}
	return out
}

// corsListKoanfKeys lists the six CORS list settings whose string values are
// always normalized with parseCommaSeparatedList (split on commas, trimmed,
// empty entries dropped) even when no comma is present, matching
// normalizeCORSList in the startup loader.
var corsListKoanfKeys = []string{
	"server.hub.cors.allowed_origins",
	"server.hub.cors.allowed_methods",
	"server.hub.cors.allowed_headers",
	"server.broker.cors.allowed_origins",
	"server.broker.cors.allowed_methods",
	"server.broker.cors.allowed_headers",
}

// alwaysNormalizeListKoanfKeys lists koanf list settings whose string values
// are always normalized with parseCommaSeparatedList (split on commas, trimmed,
// empty entries dropped) even when no comma is present.
var alwaysNormalizeListKoanfKeys = append(
	append([]string(nil), corsListKoanfKeys...),
	"server.hub.auto_shutoff_exempt_projects",
)

// commaSplitBaseKoanfKeys lists non-CORS koanf paths that represent list values
// and may arrive as comma-separated strings from environment variables.
var commaSplitBaseKoanfKeys = []string{
	"server.hub.admin_emails",
	"server.auth.authorized_domains",
	"server.hub.conduit.peer_service_accounts",
	"server.hub.conduit.tcp_allowed_ports",
	"server.hub.conduit.deny_ports",
	"server.federation.algorithms",
	"server.oidc_login.scopes",
}

// commaSplitKoanfKeys lists all koanf paths that represent list values and may
// arrive as comma-separated strings from environment variables. Built from
// commaSplitBaseKoanfKeys and alwaysNormalizeListKoanfKeys so the keys are
// defined in one place and cannot drift.
var commaSplitKoanfKeys = append(append([]string(nil), commaSplitBaseKoanfKeys...), alwaysNormalizeListKoanfKeys...)

// envListConfigKeys are the GlobalConfig koanf keys (as mapped by
// envKeyToConfigKey) of list settings whose SCION_SERVER_* env var holds a
// comma-separated list.
var envListConfigKeys = []string{
	"hub.conduit.peerServiceAccounts",
	"hub.conduit.tcpAllowedPorts",
	"hub.conduit.denyPorts",
	"hub.initFirewall.allowDomains",
	"runtimeBroker.initFirewall.allowDomains",
	"runtimeBroker.conduitDeliverRuntimes",
	"oidcLogin.scopes",
}

// splitCommaSeparatedKoanfKeys splits comma-separated string values into slices
// for known list keys. Koanf's env provider loads all values as strings, but
// list fields must be slices for correct JSON serialization by ExtractSectionFromKoanf.
func splitCommaSeparatedKoanfKeys(k *koanf.Koanf) {
	splitKoanfListKeys(k, commaSplitBaseKoanfKeys)
	splitKoanfListKeysWithMode(k, alwaysNormalizeListKoanfKeys, true)
}

// splitKoanfListKeys replaces a string value of each listed key with the
// comma-separated list it holds (entries trimmed, empty entries dropped).
func splitKoanfListKeys(k *koanf.Koanf, keys []string) {
	splitKoanfListKeysWithMode(k, keys, false)
}

func splitKoanfListKeysWithMode(k *koanf.Koanf, keys []string, alwaysNormalize bool) {
	for _, key := range keys {
		if !k.Exists(key) {
			continue
		}
		val := k.Get(key)
		s, ok := val.(string)
		if !ok {
			continue
		}
		if alwaysNormalize || strings.Contains(s, ",") {
			parts := parseCommaSeparatedList(s)
			sliceVal := make([]interface{}, len(parts))
			for i, p := range parts {
				sliceVal[i] = p
			}
			_ = k.Load(confmap.Provider(map[string]interface{}{key: sliceVal}, "."), nil)
		} else {
			_ = k.Load(confmap.Provider(map[string]interface{}{key: []interface{}{s}}, "."), nil)
		}
	}
}

// applyEnvOverrides loads SCION_SERVER_ environment variables and merges them
// into an existing GlobalConfig. This ensures env vars override config file
// values regardless of which config loading path was used (settings.yaml or
// legacy server.yaml).
func applyEnvOverrides(gc *GlobalConfig) error {
	k := koanf.New(".")
	_ = k.Load(nonEmptyEnvProvider("SCION_SERVER_", envKeyToConfigKey), nil)
	splitKoanfListKeys(k, envListConfigKeys)

	if err := k.Unmarshal("", gc); err != nil {
		return err
	}

	// Normalize list settings (see normalizeListSettings).
	normalizeListSettings(gc)

	// D11-fix: normalize AdminEmails (same as primary config load path).
	gc.Hub.AdminEmails = SanitizeEmailList(gc.Hub.AdminEmails)

	return applyEnvToOutsideKoanfFields(gc)
}

// globalConfigEnvOverlay holds the GlobalConfig settings kept in koanf:"-"
// fields (filled from settings.yaml by applyTopLevelSettingsSections and
// ConvertV1ServerToGlobalConfig), keyed by their settings paths. Keep it in
// step with globalConfigOutsideKoanf in the opsettings env contract test.
type globalConfigEnvOverlay struct {
	Telemetry       *V1TelemetryConfig `koanf:"telemetry"`
	ProjectDefaults struct {
		DefaultScratchpad *bool `koanf:"default_scratchpad"`
	} `koanf:"project_defaults"`
	Quotas struct {
		EnforceBrokerQuotas *bool `koanf:"enforce_broker_quotas"`
	} `koanf:"quotas"`
	AgentSecrets struct {
		UserScopeOnly *bool `koanf:"user_scope_only"`
	} `koanf:"agent_secrets"`
	BrokerPolicy struct {
		AdminManagedOnly *bool `koanf:"admin_managed_only"`
	} `koanf:"broker_policy"`
	DefaultHarnessConfig               *string `koanf:"default_harness_config"`
	DefaultRuntimeBroker               *string `koanf:"default_runtime_broker"`
	DefaultTimezone                    *string `koanf:"default_timezone"`
	DefaultGCPIdentityMode             *string `koanf:"default_gcp_identity_mode"`
	DefaultGCPIdentityServiceAccountID *string `koanf:"default_gcp_identity_service_account_id"`
	Server                             struct {
		WorkspaceStorage *V1WorkspaceStorageConfig `koanf:"workspace_storage"`
		ProjectStorage   *V1ProjectStorageConfig   `koanf:"project_storage"`
		NativeChat       *V1NativeChatConfig       `koanf:"native_chat"`
	} `koanf:"server"`
}

// applyEnvToOutsideKoanfFields applies the SCION_SERVER_* variables of the
// settings GlobalConfig holds in koanf:"-" fields (globalConfigEnvOverlay)
// on top of their file values, so the env overrides those settings as it
// does every koanf field. A variable leaves the rest of its section in
// place. It runs after the file values are applied.
func applyEnvToOutsideKoanfFields(gc *GlobalConfig) error {
	if err := applySystemOneSecretNamesEnv(gc); err != nil {
		return err
	}
	k := koanf.New(".")
	_ = k.Load(nonEmptyEnvProvider(serverEnvPrefix, func(rest string) string {
		if e, ok := resolveServerEnv(serverEnvPrefix+rest, false); ok {
			if isLayer1KeyForServerEnv(e.Path) {
				return ""
			}
			return e.Path
		}
		return ""
	}), nil)
	if len(k.Keys()) == 0 {
		return nil
	}
	var ov globalConfigEnvOverlay
	ov.Telemetry = gc.TelemetryConfig
	ov.Server.WorkspaceStorage = gc.WorkspaceStorage
	ov.Server.ProjectStorage = gc.ProjectStorage
	ov.Server.NativeChat = gc.NativeChat
	if err := k.Unmarshal("", &ov); err != nil {
		return fmt.Errorf("SCION_SERVER_* environment: %w", err)
	}
	gc.TelemetryConfig = ov.Telemetry
	gc.WorkspaceStorage = ov.Server.WorkspaceStorage
	gc.ProjectStorage = ov.Server.ProjectStorage
	gc.NativeChat = ov.Server.NativeChat
	if v := ov.ProjectDefaults.DefaultScratchpad; v != nil {
		gc.DefaultScratchpad = v
	}
	if v := ov.Quotas.EnforceBrokerQuotas; v != nil {
		gc.EnforceBrokerQuotas = v
	}
	if v := ov.AgentSecrets.UserScopeOnly; v != nil {
		gc.AgentSecretsUserScopeOnly = v
	}
	if v := ov.BrokerPolicy.AdminManagedOnly; v != nil {
		gc.BrokerPolicyAdminManagedOnly = v
	}
	for dst, src := range map[*string]*string{
		&gc.DefaultHarnessConfig:               ov.DefaultHarnessConfig,
		&gc.DefaultRuntimeBroker:               ov.DefaultRuntimeBroker,
		&gc.DefaultTimezone:                    ov.DefaultTimezone,
		&gc.DefaultGCPIdentityMode:             ov.DefaultGCPIdentityMode,
		&gc.DefaultGCPIdentityServiceAccountID: ov.DefaultGCPIdentityServiceAccountID,
	} {
		if src != nil {
			*dst = *src
		}
	}
	return nil
}

// normalizeListSettings normalizes list settings after load (from env or
// file). koanf's env provider loads a list env var as one string (it does
// not split slices), e.g. SCION_SERVER_HUB_CORSALLOWEDORIGINS=https://a,https://b.
//
//   - admin_emails and authorized_domains keep their original rule: a
//     single-element list containing a comma is split (trimmed, empty items
//     dropped); anything else is left as loaded. authorized_domains is
//     authorization-relevant (an empty list allows every domain), so its
//     handling is deliberately unchanged; admin_emails is then cleaned by
//     SanitizeEmailList.
//   - The hub and broker CORS origins, methods and headers lists are
//     normalized at every length: each item is split on commas and trimmed,
//     and empty items are dropped. An empty CORS list behaves like a list of
//     blank entries (no origin matches; methods/headers join to ""), so this
//     only widens matching: a padded or comma-joined entry, including " * ",
//     now takes effect.
func normalizeListSettings(gc *GlobalConfig) {
	for _, list := range []*[]string{&gc.Hub.AdminEmails, &gc.Auth.AuthorizedDomains} {
		if len(*list) == 1 && strings.Contains((*list)[0], ",") {
			*list = parseCommaSeparatedList((*list)[0])
		}
	}
	for _, list := range []*[]string{
		&gc.Hub.CORSAllowedOrigins, &gc.Hub.CORSAllowedMethods, &gc.Hub.CORSAllowedHeaders,
		&gc.RuntimeBroker.CORSAllowedOrigins, &gc.RuntimeBroker.CORSAllowedMethods, &gc.RuntimeBroker.CORSAllowedHeaders,
	} {
		*list = normalizeCORSList(*list)
	}
	// server.trusted_proxies: each item split on commas and trimmed, as the
	// CORS lists are, so a comma-separated env value or file entry works.
	// ParseTrustedProxies checks the result at startup.
	gc.TrustedProxies = normalizeCORSList(gc.TrustedProxies)
	gc.Hub.AutoShutoffExemptProjects = normalizeCORSList(gc.Hub.AutoShutoffExemptProjects)
}

// normalizeCORSList splits every item on commas, trims it and drops empty
// items. A nil or empty list is returned unchanged.
func normalizeCORSList(list []string) []string {
	if len(list) == 0 {
		return list
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, parseCommaSeparatedList(item)...)
	}
	return out
}

// validServerModes are the server.mode values the settings schema allows.
// "" means workstation; "production" is the legacy spelling of "hosted".
var validServerModes = []string{"", "workstation", "hosted", "production"}

// ValidateServerMode returns an error naming the valid values when mode is
// not one of them. An unknown value (a typo such as "Hosted" or "prod") used
// to mean workstation silently, which enables dev-auth defaults and lets the
// admin API write Layer-0 settings to settings.yaml.
func ValidateServerMode(mode string) error {
	for _, m := range validServerModes {
		if mode == m {
			return nil
		}
	}
	return fmt.Errorf("invalid server.mode %q: must be one of \"\" (workstation), \"workstation\", \"hosted\" or \"production\" (legacy for hosted), case-sensitive; fix server.mode (settings.yaml or SCION_SERVER_MODE); use --hosted to select hosted mode", mode)
}

// LoadServerMode reads just the server mode from settings.yaml without loading the full config.
// Returns "hosted" if mode is set to "hosted" (or legacy "production"), empty string otherwise.
func LoadServerMode() string {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return ""
	}

	settingsPath := filepath.Join(globalDir, "settings.yaml")
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		return ""
	}

	var raw map[string]interface{}
	if err := unmarshalSettingsYAML(data, &raw); err != nil {
		return ""
	}

	serverRaw, ok := raw["server"]
	if !ok || serverRaw == nil {
		return ""
	}

	serverMap, ok := serverRaw.(map[string]interface{})
	if !ok {
		return ""
	}

	mode, _ := serverMap["mode"].(string)
	// Normalize legacy "production" value to "hosted".
	if mode == "production" {
		return "hosted"
	}
	return mode
}

// GetServerConfigPath returns the path to server.yaml (or server.yml) in the given directory,
// or empty string if neither exists.
func GetServerConfigPath(dir string) string {
	yamlPath := filepath.Join(dir, "server.yaml")
	if _, err := os.Stat(yamlPath); err == nil {
		return yamlPath
	}
	ymlPath := filepath.Join(dir, "server.yml")
	if _, err := os.Stat(ymlPath); err == nil {
		return ymlPath
	}
	return ""
}

// MarshalV1ServerConfig marshals a V1ServerConfig to YAML bytes.
func MarshalV1ServerConfig(v1 *V1ServerConfig) ([]byte, error) {
	return yamlv3.Marshal(v1)
}

// loadServerConfigFile loads server config from a directory's server.yaml file.
func loadServerConfigFile(k *koanf.Koanf, dir string) {
	yamlPath := filepath.Join(dir, "server.yaml")
	ymlPath := filepath.Join(dir, "server.yml")

	if _, err := os.Stat(yamlPath); err == nil {
		_ = k.Load(file.Provider(yamlPath), yaml.Parser())
		return
	}
	if _, err := os.Stat(ymlPath); err == nil {
		_ = k.Load(file.Provider(ymlPath), yaml.Parser())
	}
}

// loadServerFromSettingsFile checks if settings.yaml in the given directory
// contains a "server" key. If found, it loads the server section as a
// V1ServerConfig and converts it to a GlobalConfig.
// Returns (config, true, nil) if settings.yaml had a valid server key,
// (nil, true, err) if settings.yaml had a server key that failed to parse or
// decode, (nil, false, err) if settings.yaml existed and could not be read,
// and (nil, false, nil) if settings.yaml was absent or had no server key.
func loadServerFromSettingsFile(dir string) (*GlobalConfig, bool, error) {
	settingsPath := filepath.Join(dir, "settings.yaml")
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("reading %s: %w", settingsPath, err)
	}

	var doc yamlv3.Node
	if err := unmarshalSettingsYAML(data, &doc); err != nil {
		if hasTopLevelServerKey(data) {
			return nil, true, formatSettingsYAMLParseError(settingsPath, err)
		}
		return nil, false, nil
	}
	root := &doc
	if root.Kind == yamlv3.DocumentNode {
		if len(root.Content) == 0 {
			return nil, false, nil
		}
		root = root.Content[0]
	}
	root = unwrapYAMLAlias(root)
	if root == nil || root.Kind != yamlv3.MappingNode || !mappingHasServerOrMergeKey(root) {
		return nil, false, nil
	}

	var env struct {
		Server yamlv3.Node `yaml:"server"`
	}
	if err := decodeSettingsYAMLNode(root, &env); err != nil {
		return nil, true, formatSettingsYAMLNodeDecodeError(settingsPath, root)
	}
	serverNode := unwrapYAMLAlias(&env.Server)
	if serverNode == nil || serverNode.Kind == 0 || (serverNode.Kind == yamlv3.ScalarNode && serverNode.ShortTag() == "!!null") {
		return nil, false, nil
	}

	var v1Server V1ServerConfig
	if err := decodeSettingsYAMLNode(serverNode, &v1Server); err != nil {
		return nil, true, formatServerDecodeError(settingsPath, serverNode)
	}
	if err := ValidateV1MCPConfig(v1Server.MCP); err != nil {
		return nil, true, fmt.Errorf("invalid settings in %s: %w", settingsPath, err)
	}

	var raw map[string]interface{}
	if err := decodeSettingsYAMLNode(root, &raw); err != nil {
		return nil, true, formatSettingsYAMLNodeDecodeError(settingsPath, root)
	}
	if server, ok := raw["server"].(map[string]any); ok {
		if broker, ok := server["broker"].(map[string]any); ok {
			applyImageVolumeReadOnlyDefaults(v1Server.Broker.Instances, broker["instances"])
		}
	}

	// ConvertV1ServerToGlobalConfig sets TrustedProxiesSet when the file
	// holds trusted_proxies as a list, even an empty one. A null value is
	// not set, as it is after the hub rewrites the file (omitempty).
	gc := ConvertV1ServerToGlobalConfig(&v1Server)
	applyTopLevelSettingsSections(gc, raw)

	return gc, true, nil
}

// mappingHasServerOrMergeKey reports whether a top-level YAML MappingNode
// defines a non-null "server" key, repeated "server" keys (which yaml.v3
// rejects as duplicate mapping keys), or a "<<" merge key (which could expand a
// "server" section). Every entry is inspected and aliases are unwrapped so a
// leading null "server:" placeholder cannot mask a later "server:" or "<<"
// entry and an aliased "server" key or value is honored.
func mappingHasServerOrMergeKey(root *yamlv3.Node) bool {
	serverKeys := 0
	for i := 0; i+1 < len(root.Content); i += 2 {
		rawKey, rawVal := root.Content[i], root.Content[i+1]
		if isYAMLMergeKey(rawKey) {
			return true
		}
		kNode := unwrapYAMLAlias(rawKey)
		vNode := unwrapYAMLAlias(rawVal)
		if kNode == nil {
			continue
		}
		switch kNode.Value {
		case "server":
			serverKeys++
			if serverKeys > 1 || vNode == nil || vNode.Kind != yamlv3.ScalarNode || vNode.ShortTag() != "!!null" {
				return true
			}
		case "<<":
			return true
		}
	}
	return false
}

func isYAMLMergeKey(node *yamlv3.Node) bool {
	return node != nil && node.Kind == yamlv3.ScalarNode && node.Value == "<<" &&
		(node.Tag == "" || node.Tag == "!" || node.ShortTag() == "!!merge")
}

// hasTopLevelServerKey reports whether unparseable YAML text plausibly declares
// a top-level "server" key (at column 0, or as a JSON top-level "server": key),
// so syntax errors in a server-bearing settings.yaml fail closed while
// syntax errors in a server-less settings.yaml leave LoadGlobalConfig on the
// legacy/default server path (allowing `scion server preflight` to inspect the
// broken non-server sections).
func hasTopLevelServerKey(data []byte) bool {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if rest, ok := strings.CutPrefix(line, "server:"); ok {
			if rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '#' {
				return true
			}
		}
		trimmed := strings.TrimLeft(line, " \t{")
		if strings.HasPrefix(trimmed, `"server"`) {
			after := strings.TrimLeft(strings.TrimPrefix(trimmed, `"server"`), " \t")
			if strings.HasPrefix(after, ":") {
				return true
			}
		}
	}
	return false
}

// unwrapYAMLAlias dereferences AliasNode hops with a fixed bound so malformed
// cyclic aliases cannot spin indefinitely.
func unwrapYAMLAlias(node *yamlv3.Node) *yamlv3.Node {
	for hops := 0; node != nil && node.Kind == yamlv3.AliasNode && hops < 64; hops++ {
		node = node.Alias
	}
	if node != nil && node.Kind == yamlv3.AliasNode {
		return nil
	}
	return node
}

// formatSettingsYAMLParseError formats a YAML syntax/parser error from
// unmarshalSettingsYAML(data, &doc) without echoing any scalar or anchor name
// from settings.yaml. Scanner/parser messages carry only line numbers and
// static grammar descriptions; unknown-anchor errors quote the alias token
// (for example an unquoted leading-* secret) and are replaced with a static
// message.
func formatSettingsYAMLParseError(settingsPath string, err error) error {
	msg := err.Error()
	if strings.Contains(msg, "unknown anchor") {
		return fmt.Errorf("parsing %s: yaml: unknown anchor referenced", settingsPath)
	}
	if !isValueFreeYAMLParserMessage(msg) {
		return fmt.Errorf("parsing %s: invalid YAML syntax", settingsPath)
	}
	return fmt.Errorf("parsing %s: %s", settingsPath, msg)
}

// sanitizeSettingsDirLoadError converts a koanf settings-file load error into a
// structural diagnostic that never quotes raw scalar values, map keys, tags, or
// anchor/alias names from settings.yaml / settings.yml.
func sanitizeSettingsDirLoadError(dir string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) || errors.Is(err, ErrSettingsFileRefused) {
		return err
	}
	for _, name := range []string{"settings.yaml", "settings.yml"} {
		p := filepath.Join(dir, name)
		if _, statErr := os.Stat(p); statErr == nil {
			return sanitizeYAMLFileLoadError(p, err)
		}
	}
	if isValueFreeYAMLParserMessage(err.Error()) {
		return err
	}
	return fmt.Errorf("parsing settings in %s: invalid settings syntax or structure", dir)
}

func sanitizeYAMLFileLoadError(path string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) || errors.Is(err, ErrSettingsFileRefused) {
		return err
	}
	if data, readErr := os.ReadFile(path); readErr == nil {
		var doc yamlv3.Node
		if parseErr := unmarshalSettingsYAML(data, &doc); parseErr != nil {
			return formatSettingsYAMLParseError(path, parseErr)
		}
		return formatSettingsYAMLNodeDecodeError(path, &doc)
	}
	if isValueFreeYAMLParserMessage(err.Error()) {
		return err
	}
	return fmt.Errorf("parsing %s: invalid YAML value or structure", path)
}

// isValueFreeYAMLParserMessage reports whether msg is a static libyaml
// scanner/parser diagnostic (which never contains backticks, double quotes, or
// multi-character single-quoted spans).
func isValueFreeYAMLParserMessage(msg string) bool {
	if !strings.HasPrefix(msg, "yaml: ") {
		return false
	}
	if strings.ContainsAny(msg, "`\"") {
		return false
	}
	for rest := msg; ; {
		start := strings.IndexByte(rest, '\'')
		if start < 0 {
			return true
		}
		rest = rest[start+1:]
		end := strings.IndexByte(rest, '\'')
		if end < 0 || end > 1 {
			return false
		}
		rest = rest[end+1:]
	}
}

// formatSettingsYAMLNodeDecodeError formats a non-server YAML node decode
// failure without consulting yaml.v3's raw decoder error string (which quotes
// scalar values and map keys verbatim) or interpolating any node.Value.
func formatSettingsYAMLNodeDecodeError(settingsPath string, root *yamlv3.Node) error {
	visited := make(map[*yamlv3.Node]bool)
	if detail := findSettingsYAMLNodeDecodeError(root, visited); detail != "" {
		return fmt.Errorf("parsing %s: %s", settingsPath, detail)
	}
	return fmt.Errorf("parsing %s: invalid YAML value or structure", settingsPath)
}

func findSettingsYAMLNodeDecodeError(node *yamlv3.Node, visited map[*yamlv3.Node]bool) string {
	node = unwrapYAMLAlias(node)
	if node == nil || visited[node] {
		return ""
	}
	visited[node] = true

	switch node.Kind {
	case yamlv3.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			rawKey, rawVal := node.Content[i], node.Content[i+1]
			kNode := unwrapYAMLAlias(rawKey)
			vNode := unwrapYAMLAlias(rawVal)
			if kNode == nil {
				return fmt.Sprintf("line %d: cyclic YAML alias", rawKey.Line)
			}
			if kNode.Kind == yamlv3.SequenceNode || kNode.Kind == yamlv3.MappingNode {
				return fmt.Sprintf("line %d: invalid non-scalar mapping key (%s)", kNode.Line, yamlNodeKindName(kNode))
			}
			if isYAMLMergeKey(rawKey) {
				if !isValidYAMLMergeTarget(vNode) {
					return fmt.Sprintf("line %d: map merge requires mapping or sequence of mappings", rawVal.Line)
				}
			}
			for j := i + 2; j+1 < len(node.Content); j += 2 {
				rawKeyJ := node.Content[j]
				nj := unwrapYAMLAlias(rawKeyJ)
				if nj != nil && kNode.Kind == nj.Kind && kNode.Value == nj.Value {
					return fmt.Sprintf("line %d: duplicate mapping key (already defined at line %d)", rawKeyJ.Line, rawKey.Line)
				}
			}
			if detail := findSettingsYAMLNodeDecodeError(rawKey, visited); detail != "" {
				return detail
			}
			if detail := findSettingsYAMLNodeDecodeError(rawVal, visited); detail != "" {
				return detail
			}
		}
	case yamlv3.SequenceNode:
		for _, elem := range node.Content {
			if detail := findSettingsYAMLNodeDecodeError(elem, visited); detail != "" {
				return detail
			}
		}
	case yamlv3.ScalarNode:
		var v interface{}
		if decodeSettingsYAMLNode(node, &v) != nil {
			return fmt.Sprintf("line %d: cannot decode scalar value as %s", node.Line, yamlNodeKindName(node))
		}
	}
	return ""
}

func isValidYAMLMergeTarget(node *yamlv3.Node) bool {
	if node == nil {
		return false
	}
	if node.Kind == yamlv3.MappingNode {
		return true
	}
	if node.Kind == yamlv3.SequenceNode {
		for _, elem := range node.Content {
			e := unwrapYAMLAlias(elem)
			if e == nil || e.Kind != yamlv3.MappingNode {
				return false
			}
		}
		return true
	}
	return false
}

const maxServerDecodeWalkDepth = 64

// formatServerDecodeError locates the mistyped field(s) in serverNode by
// walking the YAML node against V1ServerConfig and formats an error naming
// each entry strictly by compile-time struct field path or integer index, never
// by user-supplied key, scalar, tag, or anchor/alias name.
func formatServerDecodeError(settingsPath string, serverNode *yamlv3.Node) error {
	if details := findServerDecodeErrors(serverNode, reflect.TypeOf(V1ServerConfig{}), "server", 0); len(details) > 0 {
		return fmt.Errorf("invalid server configuration in %s: %s", settingsPath, strings.Join(details, "; "))
	}
	return fmt.Errorf("invalid server configuration in %s: server: values do not decode into the server configuration structure", settingsPath)
}

type yamlStructField struct {
	name string
	typ  reflect.Type
}

// findServerDecodeErrors walks rawNode alongside Go type typ at dotted settings
// path (starting at "server") and returns one structural diagnostic per failing
// leaf or mapping. Path segments come exclusively from Go struct YAML tags and
// integer slice/map-entry indices so untrusted keys and scalars are never echoed.
func findServerDecodeErrors(rawNode *yamlv3.Node, typ reflect.Type, path string, depth int) []string {
	if rawNode == nil {
		return nil
	}
	if depth >= maxServerDecodeWalkDepth {
		return []string{fmt.Sprintf("%s: cyclic YAML structure", path)}
	}
	node := unwrapYAMLAlias(rawNode)
	if node == nil {
		return []string{fmt.Sprintf("%s: cyclic YAML alias", path)}
	}
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if decodeSettingsYAMLNode(node, reflect.New(typ).Interface()) == nil {
		return nil
	}

	switch {
	case typ.Kind() == reflect.Struct && typ != reflect.TypeOf(time.Time{}) && node.Kind == yamlv3.MappingNode:
		fields := yamlStructFieldTypes(typ)
		var out []string
		var mergeNodes []*yamlv3.Node
		for i := 0; i+1 < len(node.Content); i += 2 {
			rawKey, vNode := node.Content[i], node.Content[i+1]
			if isYAMLMergeKey(rawKey) {
				mergeNodes = append(mergeNodes, vNode)
				continue
			}
			kNode := unwrapYAMLAlias(rawKey)
			if kNode == nil || kNode.Kind != yamlv3.ScalarNode {
				continue
			}
			if field, ok := fields[kNode.Value]; ok {
				out = append(out, findServerDecodeErrors(vNode, field.typ, path+"."+field.name, depth+1)...)
			}
		}
		if len(out) == 0 {
			for _, mn := range mergeNodes {
				out = append(out, findMergedMappingDecodeErrors(mn, typ, path, depth+1)...)
			}
		}
		if len(out) > 0 {
			return out
		}
	case (typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array) && node.Kind == yamlv3.SequenceNode:
		var out []string
		for idx, elem := range node.Content {
			out = append(out, findServerDecodeErrors(elem, typ.Elem(), fmt.Sprintf("%s[%d]", path, idx), depth+1)...)
		}
		if len(out) > 0 {
			return out
		}
	case typ.Kind() == reflect.Map && node.Kind == yamlv3.MappingNode:
		var out []string
		var mergeNodes []*yamlv3.Node
		for i := 0; i+1 < len(node.Content); i += 2 {
			rawKey, vNode := node.Content[i], node.Content[i+1]
			if isYAMLMergeKey(rawKey) {
				mergeNodes = append(mergeNodes, vNode)
				continue
			}
			entryPath := fmt.Sprintf("%s[entry %d]", path, i/2)
			kNode := unwrapYAMLAlias(rawKey)
			if kNode == nil || decodeSettingsYAMLNode(kNode, reflect.New(typ.Key()).Interface()) != nil {
				out = append(out, fmt.Sprintf("%s: cannot decode map key %s into %s", entryPath, yamlNodeKindName(kNode), expectedYAMLTypeName(typ.Key())))
				continue
			}
			out = append(out, findServerDecodeErrors(vNode, typ.Elem(), entryPath, depth+1)...)
		}
		if len(out) == 0 {
			for _, mn := range mergeNodes {
				out = append(out, findMergedMappingDecodeErrors(mn, typ, path, depth+1)...)
			}
		}
		if len(out) > 0 {
			return out
		}
	}

	if node.Kind == yamlv3.MappingNode && expectedYAMLTypeName(typ) == "mapping" {
		if detail := findSettingsYAMLNodeDecodeError(node, make(map[*yamlv3.Node]bool)); detail != "" {
			return []string{fmt.Sprintf("%s: %s", path, detail)}
		}
	}

	return []string{fmt.Sprintf("%s: cannot decode %s into %s", path, yamlNodeKindName(node), expectedYAMLTypeName(typ))}
}

func findMergedMappingDecodeErrors(mergeNode *yamlv3.Node, typ reflect.Type, path string, depth int) []string {
	mn := unwrapYAMLAlias(mergeNode)
	if !isValidYAMLMergeTarget(mn) {
		return nil
	}
	if mn.Kind == yamlv3.MappingNode {
		return findServerDecodeErrors(mn, typ, path, depth)
	}
	var out []string
	for _, elem := range mn.Content {
		out = append(out, findServerDecodeErrors(elem, typ, path, depth)...)
	}
	return out
}

// yamlStructFieldTypes maps each exported YAML field name on struct typ to its
// compile-time tag name and Go reflect.Type, expanding inline struct fields.
func yamlStructFieldTypes(typ reflect.Type) map[string]yamlStructField {
	fields := make(map[string]yamlStructField, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		sf := typ.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag := sf.Tag.Get("yaml")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if strings.Contains(","+opts+",", ",inline,") {
			ft := sf.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				for k, v := range yamlStructFieldTypes(ft) {
					if _, exists := fields[k]; !exists {
						fields[k] = v
					}
				}
			}
			continue
		}
		if name == "" {
			name = strings.ToLower(sf.Name)
		}
		fields[name] = yamlStructField{name: name, typ: sf.Type}
	}
	return fields
}

func yamlNodeKindName(node *yamlv3.Node) string {
	node = unwrapYAMLAlias(node)
	if node == nil {
		return "null"
	}
	switch node.Kind {
	case yamlv3.MappingNode:
		return "mapping"
	case yamlv3.SequenceNode:
		return "sequence"
	case yamlv3.ScalarNode:
		switch node.ShortTag() {
		case "!!str":
			return "string"
		case "!!int":
			return "integer"
		case "!!float":
			return "number"
		case "!!bool":
			return "boolean"
		case "!!null":
			return "null"
		case "!!timestamp":
			return "timestamp"
		case "!!binary":
			return "binary"
		default:
			return "scalar"
		}
	default:
		return "value"
	}
}

func expectedYAMLTypeName(typ reflect.Type) string {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ == reflect.TypeOf(time.Duration(0)) {
		return "duration"
	}
	switch typ.Kind() {
	case reflect.Struct, reflect.Map:
		return "mapping"
	case reflect.Slice, reflect.Array:
		elem := typ.Elem()
		for elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		switch elem.Kind() {
		case reflect.String:
			return "list of strings"
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return "list of integers"
		case reflect.Struct, reflect.Map:
			return "list of mappings"
		default:
			return "list"
		}
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "integer"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "unsigned integer"
	case reflect.Float32, reflect.Float64:
		return "number"
	default:
		return typ.String()
	}
}

// readSettingsFileRaw reads settings.yaml in dir and parses it into a generic
// map. Returns (nil, false) when the file is missing or unparseable.
func readSettingsFileRaw(dir string) (map[string]interface{}, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "settings.yaml"))
	if err != nil {
		return nil, false
	}
	var raw map[string]interface{}
	if err := unmarshalSettingsYAML(data, &raw); err != nil {
		return nil, false
	}
	return raw, true
}

// findTopLevelSettingsRaw returns the parsed contents of the first
// settings.yaml found, in the same search order loadGlobalConfigFromSettings
// uses for the server key: the global dir, then the configPath directory, or
// nil if there is none. It is used when no settings.yaml has a "server" key
// and config therefore comes from the legacy server.yaml path, so a
// server-less settings.yaml still contributes its top-level hub sections
// (quotas, agent_secrets, default_timezone, ...; ptone/scion#2284).
func findTopLevelSettingsRaw(configPath string) map[string]interface{} {
	src := resolveServerSettingsSource(configPath)
	if src.settingsDir == "" {
		return nil
	}
	raw, _ := readSettingsFileRaw(src.settingsDir)
	return raw
}

// decodeTopLevelSection decodes raw[key] into out (a pointer to a small
// typed struct) through yaml.v3, so typed fields accept the same spellings
// as a direct settings.yaml decode (e.g. YAML 1.1 booleans yes/no/on/off).
// Because the section is re-marshalled first, yaml.v3's YAML 1.1 bool
// compatibility also applies to quoted strings: enforce_broker_quotas: "no"
// decodes as false. The previous raw .(bool) assertion accepted neither
// unquoted yes/no nor quoted strings (both were ignored). A value that is
// not a boolean (e.g. maybe, 1) still makes the decode fail and is ignored.
// It reports whether the section was present and decoded.
func decodeTopLevelSection(raw map[string]interface{}, key string, out interface{}) bool {
	section, ok := raw[key]
	if !ok || section == nil {
		return false
	}
	data, err := yamlv3.Marshal(section)
	if err != nil {
		return false
	}
	return yamlv3.Unmarshal(data, out) == nil
}

// topLevelTelemetryEnabled returns settings.yaml's top-level
// telemetry.enabled, or nil when unset. It decodes through V1TelemetryConfig
// like applyTopLevelSettingsSections, so YAML 1.1 booleans (yes/no/on/off)
// are read the same way on both load paths.
func topLevelTelemetryEnabled(raw map[string]interface{}) *bool {
	var tel V1TelemetryConfig
	if !decodeTopLevelSection(raw, "telemetry", &tel) {
		return nil
	}
	return tel.Enabled
}

// topLevelSettingsSectionKeys are the top-level settings.yaml keys (outside
// "server") that applyTopLevelSettingsSections reads. It sees only these keys,
// so a key it reads must be listed here; LoadBootstrapKoanfWithConfigPath
// uses the same list to take them from the --config file when that file wins.
var topLevelSettingsSectionKeys = []string{
	"telemetry",
	"project_defaults",
	"quotas",
	"agent_secrets",
	"broker_policy",
	"default_harness_config",
	"default_runtime_broker",
	"default_timezone",
	"default_gcp_identity_mode",
	"default_gcp_identity_service_account_id",
}

// applyTopLevelSettingsSections copies the hub-level settings that live at
// the top level of settings.yaml (outside "server") onto gc: the keys in
// topLevelSettingsSectionKeys. It runs whether or not the file has a
// "server" key, so LoadGlobalConfig agrees with LoadBootstrapKoanf, which
// loads the whole file.
func applyTopLevelSettingsSections(gc *GlobalConfig, raw map[string]interface{}) {
	listed := make(map[string]interface{}, len(topLevelSettingsSectionKeys))
	for _, key := range topLevelSettingsSectionKeys {
		if v, ok := raw[key]; ok {
			listed[key] = v
		}
	}
	raw = listed

	// Also check for top-level "telemetry" section — it lives outside "server"
	// in settings.yaml but controls the default telemetry opt-in for the Hub.
	if telRaw, ok := raw["telemetry"]; ok && telRaw != nil {
		telData, err := yamlv3.Marshal(telRaw)
		if err == nil {
			var telCfg V1TelemetryConfig
			if err := yamlv3.Unmarshal(telData, &telCfg); err == nil {
				if telCfg.Enabled != nil {
					gc.TelemetryEnabled = telCfg.Enabled
				}
				gc.TelemetryConfig = &telCfg
			}
		}
	}

	// Check for top-level "project_defaults" section — it lives outside
	// "server" in settings.yaml and controls hub-level project creation defaults.
	var pd struct {
		DefaultScratchpad *bool `yaml:"default_scratchpad"`
	}
	if decodeTopLevelSection(raw, "project_defaults", &pd) && pd.DefaultScratchpad != nil {
		gc.DefaultScratchpad = pd.DefaultScratchpad
	}

	// Check for top-level "quotas" section — it lives outside "server" in
	// settings.yaml and controls hub-level quota enforcement toggles.
	var q struct {
		EnforceBrokerQuotas *bool `yaml:"enforce_broker_quotas"`
	}
	if decodeTopLevelSection(raw, "quotas", &q) && q.EnforceBrokerQuotas != nil {
		gc.EnforceBrokerQuotas = q.EnforceBrokerQuotas
	}

	// Check for top-level "agent_secrets" section — it lives outside
	// "server" in settings.yaml and controls hub-level policy for secrets
	// written by agents.
	var as struct {
		UserScopeOnly *bool `yaml:"user_scope_only"`
	}
	if decodeTopLevelSection(raw, "agent_secrets", &as) && as.UserScopeOnly != nil {
		gc.AgentSecretsUserScopeOnly = as.UserScopeOnly
	}

	// Check for top-level "broker_policy" section — it lives outside
	// "server" in settings.yaml and controls hub-level policy for Runtime
	// Brokers (ptone/scion#7829).
	var bp struct {
		AdminManagedOnly *bool `yaml:"admin_managed_only"`
	}
	if decodeTopLevelSection(raw, "broker_policy", &bp) && bp.AdminManagedOnly != nil {
		gc.BrokerPolicyAdminManagedOnly = bp.AdminManagedOnly
	}

	// Top-level default_harness_config — read from raw YAML.
	if dhc, ok := raw["default_harness_config"]; ok && dhc != nil {
		if s, ok := dhc.(string); ok {
			gc.DefaultHarnessConfig = s
		}
	}

	// Top-level default_runtime_broker — read from raw YAML.
	if drb, ok := raw["default_runtime_broker"]; ok && drb != nil {
		if s, ok := drb.(string); ok {
			gc.DefaultRuntimeBroker = s
		}
	}

	// Top-level default_timezone — read from raw YAML.
	if dtz, ok := raw["default_timezone"]; ok && dtz != nil {
		if s, ok := dtz.(string); ok {
			gc.DefaultTimezone = s
		}
	}

	// Top-level hub default GCP identity — read from raw YAML.
	if v, ok := raw["default_gcp_identity_mode"].(string); ok {
		gc.DefaultGCPIdentityMode = v
	}
	if v, ok := raw["default_gcp_identity_service_account_id"].(string); ok {
		gc.DefaultGCPIdentityServiceAccountID = v
	}
}

// hasServerYAML checks if a directory has a server.yaml or server.yml file.
func hasServerYAML(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "server.yaml")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, "server.yml")); err == nil {
		return true
	}
	return false
}

// KeyringFileKey is the settings key of the server keyring file path
// (GlobalConfig.KeyringFile). No settings API reads or writes it.
const KeyringFileKey = "server.keyring_file"

// KeyringFileAllowWorldReadableKey is the settings key of the world-readable
// keyring file override (GlobalConfig.KeyringFileAllowWorldReadable). No
// settings API reads or writes it.
const KeyringFileAllowWorldReadableKey = "server.keyring_file_allow_world_readable"

// TrustedProxiesKey is the settings key of the TLS-terminating proxy
// allowlist (GlobalConfig.TrustedProxies). No settings API reads or writes
// it.
const TrustedProxiesKey = "server.trusted_proxies"
