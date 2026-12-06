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

package opsettings

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
)

// layer0Prefixes defines the Layer-0 bootstrap key prefixes from design §3.1.
// These are settings that require a restart and MUST NOT be written to the DB.
// The classification logic matches any key that equals or is nested under these
// prefixes (e.g. "server.database" matches "server.database.driver").
//
// See design §3.1 "Two tiers" table for the full rationale.
var layer0Prefixes = []string{
	// Server keyring file path (ptone/scion#1530): read once at startup.
	"server.keyring_file",
	// Operator override for a world-readable keyring file: restart-bound.
	"server.keyring_file_allow_world_readable",
	// TLS-terminating proxy allowlist for the hub-broker transport check:
	// operator-only and read once at startup.
	"server.trusted_proxies",
	// Database
	"server.database",
	// Listeners
	"server.hub.port",
	"server.hub.host",
	"server.hub.read_timeout",
	"server.hub.write_timeout",
	"server.broker",
	// Auth stack
	"server.auth.mode",
	"server.auth.dev_mode",
	"server.auth.dev_token",
	// N4: dev_token_file was missing — added per design §3.1 "auth.dev_*".
	"server.auth.dev_token_file",
	"server.auth.proxy",
	"server.auth.transport",
	"server.oauth",
	// Secrets/storage
	"server.secrets",
	"server.storage",
	"server.project_storage",
	"server.workspace_storage",
	"server.shared_dir_storage",
	"server.home_storage",
	// Identity/mode
	"server.mode",
	"server.env",
	"server.hub.hub_id",
	"server.hub.gcp_project_id",
	// Plugin hub_url (ptone/scion#555): read once at startup and handed to
	// broker plugins; the server-config API refuses it in every mode.
	"server.hub.internal_url",
	// Public unauthenticated ingress origin (ptone/scion#11037): read once
	// at startup from file or environment; the server-config API refuses
	// writes in every mode and blanks it on GET.
	"server.hub.public_ingress",
	// Hosted Hub import source allowlist (ptone/scion#8651): read once at
	// startup from the settings file only (no env); the server-config API
	// refuses it in every mode.
	"server.hub.allowed_import_sources",
	// Hub-wide remote import fetch concurrency cap (ptone/scion#8787): read
	// once at startup; restart required to change.
	"server.hub.import_fetch_max_concurrent",
	// Hub class (test admin tier gate input). Layer-0 so no DB section can
	// hold it; the server-config API additionally refuses it in every mode,
	// including workstation hubs where other Layer-0 keys are writable.
	"server.hub.class",
	// Test identity workload issuers (ptone/scion#4240, phase X2): the
	// startup allowlist of workload subjects that may hold an issuer
	// delegation. Layer-0 so no DB section can hold it; the server-config
	// API additionally refuses it in every mode.
	"server.hub.test_identities",
	// Logging
	"server.log_level",
	"server.log_format",
	// CORS
	"server.hub.cors",
	// Messaging/plugins
	"server.message_broker",
	"server.plugins",
	// Native chat — routes are registered at startup, so toggling it needs a restart.
	"server.native_chat",
	// Async agent create (design §3.7) — the reaper's dedicated scheduler
	// ticker and the clamp on LaunchTimeout are both established at startup.
	"server.hub.launch_timeout",
	"server.hub.launch_keepalive_seconds",
	// Audit record retention — read into ServerConfig at startup (ptone/scion#2232).
	"server.hub.audit_retention_days",
	// Request performance tracing — the middleware and the authorization
	// store and audit-emitter decorators are installed at startup.
	"server.hub.perf_trace",
	// Browser policy report samples — the report handler is built at
	// startup.
	"server.hub.csp_report_raw_samples",
	// Membership-standing sweep report-only mode — the sweep reads it from
	// ServerConfig, set at startup.
	"server.hub.membership_sweep_report_only",
	// Missing-container reconcile grace — read into ServerConfig at startup.
	"server.hub.missing_agent_grace",
	// Ready-hold TTL for messages awaiting harness readiness — read into ServerConfig at startup.
	"server.hub.message_ready_hold",
	// Conduit relay and grant settings — the relay, its internal listener and
	// peer auth are built at startup.
	"server.hub.conduit",
	// Agent port proxy settings — the response header bound is read into
	// ServerConfig at startup.
	"server.hub.port_proxy",
	// Events stream bounds and the declared platform request timeout — the
	// web server and the conduit relay read them at startup.
	"server.hub.sse",
	"server.hub.platform_request_timeout",
	// Web chat search limits (timeout, hub-wide cap) — read into
	// ServerConfig at startup (ptone/scion#7586).
	"server.hub.chat",
	// System One rule evaluation ceiling (max_eval_time) and operator-only
	// provider named-secret extras (secret_names) — read into ServerConfig at
	// startup (ptone/scion#8044, ptone/scion#8414).
	"server.hub.system_one",
	config.SystemOneSecretNamesKey,
	// Recurring schedule limits — read into ServerConfig at startup.
	"server.hub.schedules",
	// Default message mode of new agents — read into ServerConfig at startup.
	"server.hub.default_message_mode",
	// Hub-wide egress firewall policy — read into ServerConfig at startup.
	"server.hub.init_firewall",
	// Separate relay process settings (scion server --role relay) — read
	// at startup.
	"server.relay",
	// MCP server listener settings (server.mcp) — read at startup.
	"server.mcp",
}

// isLayer0Key reports whether the given koanf key belongs to the Layer-0
// bootstrap set (design §3.1). Matches exact keys and any nested children.
func isLayer0Key(key string) bool {
	for _, prefix := range layer0Prefixes {
		if key == prefix || strings.HasPrefix(key, prefix+".") {
			return true
		}
	}
	return false
}

// koanfPathToJSONField maps a koanf path to the JSON field name used in the
// section document. For most paths the last segment is the field name, but some
// sections aggregate fields from multiple koanf subtrees, requiring explicit
// mapping.
var koanfPathToJSONField = map[string]map[string]string{
	"access": {
		"server.hub.admin_emails":        "admin_emails",
		"server.auth.user_access_mode":   "user_access_mode",
		"server.auth.default_user_role":  "default_user_role",
		"server.auth.authorized_domains": "authorized_domains",
	},
	"lifecycle": {
		"server.hub.auto_suspend_stalled":             "auto_suspend_stalled",
		"server.hub.stalled_threshold":                "stalled_threshold",
		"server.hub.auto_suspend_idle":                "auto_suspend_idle",
		"server.hub.idle_suspend_after":               "idle_suspend_after",
		"server.hub.background_liveness_cap_local":    "background_liveness_cap_local",
		"server.hub.background_liveness_cap_reserved": "background_liveness_cap_reserved",
		"server.hub.soft_delete_retention":            "soft_delete_retention",
		"server.hub.soft_delete_retain_files":         "soft_delete_retain_files",
		"server.hub.start_claim_lease_ttl":            "start_claim_lease_ttl",
		"server.hub.start_max_duration":               "start_max_duration",
		"server.hub.start_unconfirmed_hold":           "start_unconfirmed_hold",
		"server.hub.start_create_unconfirmed_hold":    "start_create_unconfirmed_hold",
	},
	"endpoints": {
		"server.hub.public_url":                  "public_url",
		"server.hub.hub_name":                    "hub_name",
		"server.hub.content_url":                 "content_url",
		"server.hub.content_url_allow_same_site": "content_url_allow_same_site",
		"image_registry":                         "image_registry",
		"server.hub.monitoring_dashboard_url":    "monitoring_dashboard_url",
	},
	"github_app": {
		"server.github_app.app_id":                  "app_id",
		"server.github_app.api_base_url":            "api_base_url",
		"server.github_app.webhooks_enabled":        "webhooks_enabled",
		"server.github_app.installation_url":        "installation_url",
		"server.github_app.private_key_path":        "private_key_path",
		"server.github_app.app_slug":                "app_slug",
		"server.github_app.command_mention_aliases": "command_mention_aliases",
		"server.github_app.extra_repos_policy":      "extra_repos_policy",
	},
	"jira": {
		"server.jira.site_url":         "site_url",
		"server.jira.cloud_id":         "cloud_id",
		"server.jira.webhooks_enabled": "webhooks_enabled",
		"server.jira.mcp_enabled":      "mcp_enabled",
		"server.jira.mcp_url":          "mcp_url",
		"server.jira.api_base_url":     "api_base_url",
		"server.jira.auth_url":         "auth_url",
	},
	SCIMSectionName: {
		"server.scim.enabled":               "enabled",
		"server.scim.default_role":          "default_role",
		"server.scim.max_tokens":            "max_tokens",
		"server.scim.token_max_expiry_days": "token_max_expiry_days",
		"server.scim.rate_limit_per_minute": "rate_limit_per_minute",
		"server.scim.delete_mode":           "delete_mode",
	},
	"auto_expose_ports": {
		"auto_expose_ports.enabled": "enabled",
	},
	"quotas": {
		"quotas.enforce_broker_quotas": "enforce_broker_quotas",
	},
	"gcp_iam": {
		"server.hub.gcp_iam_check_mode":          "gcp_iam_check_mode",
		"server.hub.gcp_iam_deny_unknown_policy": "gcp_iam_deny_unknown_policy",
	},
	"hub_observability": {
		config.HubMetricsEnabledKey: "metrics_enabled",
		config.HubTracingEnabledKey: "tracing_enabled",
	},
	UploadsSectionName: {
		config.HubUploadsMaxAttachmentSizeKey:      "max_attachment_size",
		config.HubUploadsMaxWorkspaceFileSizeKey:   "max_workspace_file_size",
		config.HubUploadsChunkBytesKey:             "chunk_bytes",
		config.HubUploadsSessionIdleTTLKey:         "session_idle_ttl",
		config.HubUploadsSessionMaxLifetimeKey:     "session_max_lifetime",
		config.HubUploadsMaxSessionsPerUserKey:     "max_sessions_per_user",
		config.HubUploadsMaxPendingBytesPerUserKey: "max_pending_bytes_per_user",
		config.HubUploadsMaxPendingBytesHubKey:     "max_pending_bytes_hub",
	},
	"agent_secrets": {
		"agent_secrets.user_scope_only": "user_scope_only",
	},
	"broker_policy": {
		"broker_policy.admin_managed_only": "admin_managed_only",
	},
	"project_defaults": {
		"project_defaults.default_scratchpad": "default_scratchpad",
	},
	"federation": {
		"server.federation.enabled":           "enabled",
		"server.federation.trusted_issuers":   "trusted_issuers",
		"server.federation.algorithms":        "algorithms",
		"server.federation.refresh_interval":  "refresh_interval",
		"server.federation.debounce_interval": "debounce_interval",
	},
	"notifications": {
		"server.notification_channels": "notification_channels",
	},
}

// jsonFieldToKoanfPaths maps section name → json field → koanf path for the
// reverse direction (section doc → koanf keyspace).
var jsonFieldToKoanfPaths = map[string]map[string]string{
	"access": {
		"admin_emails":       "server.hub.admin_emails",
		"user_access_mode":   "server.auth.user_access_mode",
		"default_user_role":  "server.auth.default_user_role",
		"authorized_domains": "server.auth.authorized_domains",
	},
	"lifecycle": {
		"auto_suspend_stalled":             "server.hub.auto_suspend_stalled",
		"stalled_threshold":                "server.hub.stalled_threshold",
		"auto_suspend_idle":                "server.hub.auto_suspend_idle",
		"idle_suspend_after":               "server.hub.idle_suspend_after",
		"background_liveness_cap_local":    "server.hub.background_liveness_cap_local",
		"background_liveness_cap_reserved": "server.hub.background_liveness_cap_reserved",
		"soft_delete_retention":            "server.hub.soft_delete_retention",
		"soft_delete_retain_files":         "server.hub.soft_delete_retain_files",
		"start_claim_lease_ttl":            "server.hub.start_claim_lease_ttl",
		"start_max_duration":               "server.hub.start_max_duration",
		"start_unconfirmed_hold":           "server.hub.start_unconfirmed_hold",
		"start_create_unconfirmed_hold":    "server.hub.start_create_unconfirmed_hold",
	},
	"endpoints": {
		"public_url":                  "server.hub.public_url",
		"hub_name":                    "server.hub.hub_name",
		"content_url":                 "server.hub.content_url",
		"content_url_allow_same_site": "server.hub.content_url_allow_same_site",
		"image_registry":              "image_registry",
		"monitoring_dashboard_url":    "server.hub.monitoring_dashboard_url",
	},
	"github_app": {
		"app_id":                  "server.github_app.app_id",
		"api_base_url":            "server.github_app.api_base_url",
		"webhooks_enabled":        "server.github_app.webhooks_enabled",
		"installation_url":        "server.github_app.installation_url",
		"private_key_path":        "server.github_app.private_key_path",
		"app_slug":                "server.github_app.app_slug",
		"command_mention_aliases": "server.github_app.command_mention_aliases",
		"extra_repos_policy":      "server.github_app.extra_repos_policy",
	},
	"jira": {
		"site_url":         "server.jira.site_url",
		"cloud_id":         "server.jira.cloud_id",
		"webhooks_enabled": "server.jira.webhooks_enabled",
		"mcp_enabled":      "server.jira.mcp_enabled",
		"mcp_url":          "server.jira.mcp_url",
		"api_base_url":     "server.jira.api_base_url",
		"auth_url":         "server.jira.auth_url",
	},
	SCIMSectionName: {
		"enabled":               "server.scim.enabled",
		"default_role":          "server.scim.default_role",
		"max_tokens":            "server.scim.max_tokens",
		"token_max_expiry_days": "server.scim.token_max_expiry_days",
		"rate_limit_per_minute": "server.scim.rate_limit_per_minute",
		"delete_mode":           "server.scim.delete_mode",
	},
	"auto_expose_ports": {
		"enabled": "auto_expose_ports.enabled",
	},
	"quotas": {
		"enforce_broker_quotas": "quotas.enforce_broker_quotas",
	},
	"gcp_iam": {
		"gcp_iam_check_mode":          "server.hub.gcp_iam_check_mode",
		"gcp_iam_deny_unknown_policy": "server.hub.gcp_iam_deny_unknown_policy",
	},
	"hub_observability": {
		"metrics_enabled": config.HubMetricsEnabledKey,
		"tracing_enabled": config.HubTracingEnabledKey,
	},
	UploadsSectionName: {
		"max_attachment_size":        config.HubUploadsMaxAttachmentSizeKey,
		"max_workspace_file_size":    config.HubUploadsMaxWorkspaceFileSizeKey,
		"chunk_bytes":                config.HubUploadsChunkBytesKey,
		"session_idle_ttl":           config.HubUploadsSessionIdleTTLKey,
		"session_max_lifetime":       config.HubUploadsSessionMaxLifetimeKey,
		"max_sessions_per_user":      config.HubUploadsMaxSessionsPerUserKey,
		"max_pending_bytes_per_user": config.HubUploadsMaxPendingBytesPerUserKey,
		"max_pending_bytes_hub":      config.HubUploadsMaxPendingBytesHubKey,
	},
	"agent_secrets": {
		"user_scope_only": "agent_secrets.user_scope_only",
	},
	"broker_policy": {
		"admin_managed_only": "broker_policy.admin_managed_only",
	},
	"project_defaults": {
		"default_scratchpad": "project_defaults.default_scratchpad",
	},
	"federation": {
		"enabled":           "server.federation.enabled",
		"trusted_issuers":   "server.federation.trusted_issuers",
		"algorithms":        "server.federation.algorithms",
		"refresh_interval":  "server.federation.refresh_interval",
		"debounce_interval": "server.federation.debounce_interval",
	},
	"notifications": {
		"notification_channels": "server.notification_channels",
	},
}

// ExtractSectionFromKoanf extracts a section's JSON document from a koanf
// instance that has the full file-based settings loaded. This is used for
// startup seeding: file values → section documents.
func ExtractSectionFromKoanf(k *koanf.Koanf, sectionName string) (json.RawMessage, error) {
	sec := SectionByName(sectionName)
	if sec == nil {
		return nil, fmt.Errorf("unknown section %q", sectionName)
	}

	if len(sec.KoanfPaths) == 0 {
		return json.Marshal(map[string]interface{}{})
	}

	switch sectionName {
	case "telemetry":
		return extractSubtreeExcluding(k, "telemetry", sec.DBOnlyKeys)
	case BrandingSectionName:
		return extractSubtree(k, config.BrandingSectionKey)
	case "runtimes":
		return extractSubtree(k, "runtimes")
	case "profiles":
		return extractSubtree(k, "profiles")
	case "harness_configs":
		return extractSubtree(k, "harness_configs")
	case "agent_defaults":
		return extractAgentDefaults(k)
	case "github_app":
		return extractGitHubApp(k)
	default:
		return extractMappedSection(k, sectionName)
	}
}

func extractSubtree(k *koanf.Koanf, prefix string) (json.RawMessage, error) {
	return extractSubtreeExcluding(k, prefix, nil)
}

// extractSubtreeExcluding extracts the koanf subtree under prefix as JSON,
// omitting any top-level keys of that subtree listed in excludePaths (DB-only
// keys are flat today).
func extractSubtreeExcluding(k *koanf.Koanf, prefix string, excludePaths []string) (json.RawMessage, error) {
	sub := k.Cut(prefix)
	raw := sub.Raw()
	if raw == nil || len(sub.Keys()) == 0 {
		return json.Marshal(map[string]interface{}{})
	}
	if len(excludePaths) > 0 {
		cleaned := make(map[string]interface{}, len(raw))
		for key, val := range raw {
			cleaned[key] = val
		}
		dotPrefix := prefix + "."
		for _, ep := range excludePaths {
			if rel, ok := strings.CutPrefix(ep, dotPrefix); ok {
				delete(cleaned, rel)
			}
		}
		raw = cleaned
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func extractAgentDefaults(k *koanf.Koanf) (json.RawMessage, error) {
	doc := make(map[string]interface{})
	fields := []string{"default_template", "default_harness_config", "default_max_turns",
		"default_max_model_calls", "default_max_duration", "default_resources",
		"default_model", "default_thinking_level",
		"default_max_agent_role", "default_agent_role", "default_installation_agent_role",
		"default_runtime_broker", "default_timezone",
		"default_gcp_identity_mode", "default_gcp_identity_service_account_id"}
	for _, f := range fields {
		if k.Exists(f) {
			doc[f] = k.Get(f)
		}
	}
	return json.Marshal(doc)
}

func extractGitHubApp(k *koanf.Koanf) (json.RawMessage, error) {
	return extractMappedSection(k, "github_app")
}

func extractMappedSection(k *koanf.Koanf, sectionName string) (json.RawMessage, error) {
	mapping, ok := koanfPathToJSONField[sectionName]
	if !ok {
		return json.Marshal(map[string]interface{}{})
	}
	doc := make(map[string]interface{})
	for koanfPath, jsonField := range mapping {
		if k.Exists(koanfPath) {
			doc[jsonField] = k.Get(koanfPath)
		}
	}
	return json.Marshal(doc)
}

// LoadSectionsIntoKoanf loads a set of section documents into a new koanf
// instance using the same keyspace as the file-based config. The resulting
// koanf can be merged between the file and env providers using koanf.Merge().
//
// sections maps section name → JSON document.
func LoadSectionsIntoKoanf(sections map[string]json.RawMessage) (*koanf.Koanf, error) {
	k := koanf.New(".")

	for sectionName, doc := range sections {
		if err := loadSectionIntoKoanf(k, sectionName, doc); err != nil {
			return nil, fmt.Errorf("loading section %q: %w", sectionName, err)
		}
	}
	return k, nil
}

func loadSectionIntoKoanf(k *koanf.Koanf, sectionName string, doc json.RawMessage) error {
	sec := SectionByName(sectionName)
	if sec != nil && len(sec.KoanfPaths) == 0 {
		return nil
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(doc, &raw); err != nil {
		return err
	}

	switch sectionName {
	case "telemetry":
		return loadPrefixed(k, "telemetry", raw)
	case BrandingSectionName:
		return loadPrefixed(k, config.BrandingSectionKey, raw)
	case "runtimes":
		return loadPrefixed(k, "runtimes", raw)
	case "profiles":
		return loadPrefixed(k, "profiles", raw)
	case "harness_configs":
		return loadPrefixed(k, "harness_configs", raw)
	case "agent_defaults":
		return k.Load(confmap.Provider(raw, "."), nil)
	case "github_app":
		return loadMappedSection(k, "github_app", raw)
	default:
		return loadMappedSection(k, sectionName, raw)
	}
}

// loadPrefixed loads a section document under prefix as a nested map.
//
// The document is not flattened into "." delimited paths: koanf splits such
// paths on every ".", so a free-form map key that contains a dot (for
// example the telemetry.resource key "service.namespace", or an event name
// in telemetry.filter.sampling.rates) would turn into nested maps and no
// longer decode into its map[string]string field (ptone/scion#4108).
// Loading the nested map with an empty delimiter keeps each key whole;
// koanf still indexes every leaf path, so lookups such as
// "telemetry.cloud.endpoint" work as before.
//
// Empty maps are left out, as the flattened load did, so an empty document
// (or an empty nested object) adds no keys.
func loadPrefixed(k *koanf.Koanf, prefix string, raw map[string]interface{}) error {
	pruned := withoutEmptyMaps(raw)
	if len(pruned) == 0 {
		return nil
	}
	wrapped := pruned
	segs := strings.Split(prefix, ".")
	for i := len(segs) - 1; i >= 0; i-- {
		wrapped = map[string]interface{}{segs[i]: wrapped}
	}
	return k.Load(confmap.Provider(wrapped, ""), nil)
}

// withoutEmptyMaps returns a copy of m without nested maps that are empty,
// or that hold only empty maps. Map keys are kept as they are.
func withoutEmptyMaps(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for key, val := range m {
		if sub, ok := val.(map[string]interface{}); ok {
			if p := withoutEmptyMaps(sub); len(p) > 0 {
				out[key] = p
			}
			continue
		}
		out[key] = val
	}
	return out
}

func loadMappedSection(k *koanf.Koanf, sectionName string, raw map[string]interface{}) error {
	mapping, ok := jsonFieldToKoanfPaths[sectionName]
	if !ok {
		return nil
	}
	flat := make(map[string]interface{})
	for jsonField, koanfPath := range mapping {
		if val, exists := raw[jsonField]; exists {
			flat[koanfPath] = val
		}
	}
	return k.Load(confmap.Provider(flat, "."), nil)
}

// EnvOverriddenLayer1Keys returns the set of Layer-1 koanf keys that are
// present in the env provider's keyspace. These keys indicate per-node drift
// from the shared DB values.
func EnvOverriddenLayer1Keys(envKeys []string) []string {
	var overridden []string
	for _, ek := range envKeys {
		if IsLayer1Key(ek) && !IsDBOnlyKey(ek) {
			overridden = append(overridden, ek)
		}
	}
	return overridden
}

// DetectEnvOverrides returns all koanf keys present in the SCION_SERVER_*
// env koanf. This includes Layer-0 and Layer-1 keys alike — the caller
// uses the list to show which fields are env-pinned in the admin UI
// (both file-mode and DB-mode).
func DetectEnvOverrides(envKoanf *koanf.Koanf) []string {
	keys := envKoanf.Keys()
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if IsDBOnlyKey(k) {
			continue
		}
		out = append(out, k)
	}
	return out
}

// ExtractAllSections extracts all registered section documents from a fully
// loaded koanf instance. Returns a map of section name → JSON document.
func ExtractAllSections(k *koanf.Koanf) (map[string]json.RawMessage, error) {
	result := make(map[string]json.RawMessage, len(Registry))
	for _, sec := range Registry {
		doc, err := ExtractSectionFromKoanf(k, sec.Name)
		if err != nil {
			return nil, fmt.Errorf("extracting section %q: %w", sec.Name, err)
		}
		result[sec.Name] = doc
	}
	return result, nil
}

// MergeSectionsIntoKoanf is a convenience that calls LoadSectionsIntoKoanf and
// then merges the result into the target koanf instance. This places DB values
// above file values but below env values in the precedence chain.
func MergeSectionsIntoKoanf(target *koanf.Koanf, sections map[string]json.RawMessage) error {
	overlay, err := LoadSectionsIntoKoanf(sections)
	if err != nil {
		return err
	}
	return target.Merge(overlay)
}

// Layer1KoanfKeys returns all koanf keys that belong to Layer-1 sections,
// sorted by section. Useful for classifying incoming PUT payloads.
func Layer1KoanfKeys() map[string][]string {
	result := make(map[string][]string, len(Registry))
	for _, sec := range Registry {
		result[sec.Name] = sec.KoanfPaths
	}
	return result
}

// ClassifyKeys partitions a set of koanf keys into three groups:
//   - layer1: keys owned by a Layer-1 section, grouped by section name
//   - layer0: keys explicitly in the Layer-0 bootstrap set (design §3.1) — must be rejected
//   - unclassified: keys not in any Layer-1 section and not explicitly Layer-0 — should be ignored
//
// Used by PUT partitioning: Layer-1 → write to DB, Layer-0 → 422 reject,
// unclassified → ignore with warning.
func ClassifyKeys(keys []string) (layer1 map[string][]string, layer0 []string, unclassified []string) {
	layer1 = make(map[string][]string)
	for _, key := range keys {
		sec := OwningSection(key)
		if sec != "" {
			layer1[sec] = append(layer1[sec], key)
		} else if isLayer0Key(key) {
			layer0 = append(layer0, key)
		} else {
			unclassified = append(unclassified, key)
		}
	}
	return layer1, layer0, unclassified
}

// koanfPathToJSONKey is the reverse of jsonFieldToKoanfPaths: koanf path → JSON field name.
var koanfPathToJSONKey map[string]string

func init() {
	koanfPathToJSONKey = make(map[string]string)
	for _, fields := range jsonFieldToKoanfPaths {
		for jsonKey, kp := range fields {
			koanfPathToJSONKey[kp] = jsonKey
		}
	}
}

// subtreeSectionPrefixes maps subtree-extracted sections whose koanf prefix is
// not "<section>." to their koanf root prefix.
var subtreeSectionPrefixes = map[string]string{
	BrandingSectionName: config.BrandingSectionKey,
}

// SectionKeyFromKoanfPath returns the JSON field name (section-level key) for a
// given koanf path, or empty string if the path is not in the registry.
func SectionKeyFromKoanfPath(koanfPath string) string {
	if k := koanfPathToJSONKey[koanfPath]; k != "" {
		return k
	}
	for secName, prefix := range subtreeSectionPrefixes {
		if rest, ok := strings.CutPrefix(koanfPath, prefix+"."); ok && !strings.Contains(rest, ".") {
			if OwningSection(koanfPath) == secName {
				return rest
			}
		}
	}
	return ""
}

// KoanfPathFromSectionKey returns the full koanf path for a section-level JSON
// key, or empty string if no mapping exists for the given section/key pair.
func KoanfPathFromSectionKey(sectionName, jsonKey string) string {
	if mapping, ok := jsonFieldToKoanfPaths[sectionName]; ok {
		return mapping[jsonKey]
	}
	if prefix, ok := subtreeSectionPrefixes[sectionName]; ok && jsonKey != "" && !strings.Contains(jsonKey, ".") {
		kp := prefix + "." + jsonKey
		if OwningSection(kp) == sectionName {
			return kp
		}
	}
	return ""
}

// DeprecatedEnvVar describes a SCION_SERVER_* environment variable that targets
// a Layer-1 key and should be migrated to SCION_SEED_*.
type DeprecatedEnvVar struct {
	EnvVar         string // e.g. "SCION_SERVER_HUB_ADMINEMAILS"
	KoanfKey       string // e.g. "server.hub.admin_emails"
	SeedEquivalent string // e.g. "SCION_SEED_SERVER_HUB_ADMINEMAILS"
}

// DetectDeprecatedServerEnv inspects a koanf instance loaded from SCION_SERVER_*
// env vars and returns entries for any that resolve to Layer-1 keys. These vars
// should be migrated to SCION_SEED_*. The caller is responsible for logging
// the returned entries (typically once at startup).
//
// envVarPrefix is the raw env prefix used (e.g. "SCION_SERVER_").
func DetectDeprecatedServerEnv(serverEnvKoanf *koanf.Koanf) []DeprecatedEnvVar {
	var deprecated []DeprecatedEnvVar
	for _, key := range serverEnvKoanf.Keys() {
		if !IsLayer1Key(key) || envPinnedLayer1Keys[key] {
			continue
		}
		// koanfKeyToEnvSuffix strips the "server." prefix, so the suffix
		// is e.g. "HUB_ADMINEMAILS" for key "server.hub.admin_emails".
		envSuffix := koanfKeyToEnvSuffix(key)

		// SEED prefix depends on whether the key lives under server.*:
		// - server.hub.admin_emails → SCION_SEED_SERVER_HUB_ADMINEMAILS
		//   (strips SCION_SEED_ → SERVER_HUB_ADMINEMAILS → server.hub.admin_emails)
		// - telemetry.enabled → SCION_SEED_TELEMETRY_ENABLED
		//   (strips SCION_SEED_ → TELEMETRY_ENABLED → telemetry.enabled)
		var seedPrefix string
		if strings.HasPrefix(key, "server.") {
			seedPrefix = "SCION_SEED_SERVER_"
		} else {
			seedPrefix = "SCION_SEED_"
		}
		deprecated = append(deprecated, DeprecatedEnvVar{
			EnvVar:         "SCION_SERVER_" + envSuffix,
			KoanfKey:       key,
			SeedEquivalent: seedPrefix + envSuffix,
		})
	}
	return deprecated
}

// envPinnedLayer1Keys lists the Layer-1 keys for which a SCION_SERVER_*
// variable is the supported way to pin the value on a node, not a
// deprecated seed input. server.hub.public_url resolves env first, then the
// database, then settings.yaml (ptone/scion#3905).
// server.auth.authorized_domains resolves the same way (ptone/scion#6000):
// a node that restricts sign-in through SCION_SERVER_* keeps that list
// whatever is saved. This differs on purpose from the other access keys,
// where a saved value wins over SCION_SERVER_*.
var envPinnedLayer1Keys = map[string]bool{
	"server.hub.public_url":          true,
	"server.auth.authorized_domains": true,
}

// IsEnvPinnedLayer1Key reports whether a SCION_SERVER_* variable pins the
// Layer-1 key on a node (envPinnedLayer1Keys), so the saved value does not
// apply where the variable is set.
func IsEnvPinnedLayer1Key(key string) bool {
	return envPinnedLayer1Keys[key]
}

// koanfKeyToEnvSuffix converts a koanf key back to the env var suffix form:
// the canonical name from the env mapping table (config.ServerEnvKey), else
// the derived spelling, e.g. "server.hub.admin_emails" → "HUB_ADMINEMAILS".
// The "server." prefix is stripped because it corresponds to the SCION_SERVER_
// env prefix that was already removed during key mapping. Without stripping,
// the output would produce double-SERVER var names (SCION_SERVER_SERVER_HUB_...).
func koanfKeyToEnvSuffix(key string) string {
	if name, ok := config.ServerEnvKey(key); ok {
		return strings.TrimPrefix(name, "SCION_SERVER_")
	}
	key = strings.TrimPrefix(key, "server.")
	parts := strings.Split(key, ".")
	for i, part := range parts {
		parts[i] = strings.ToUpper(strings.ReplaceAll(part, "_", ""))
	}
	return strings.Join(parts, "_")
}

// LogDeprecatedServerEnv logs a warning for each deprecated SCION_SERVER_* var
// targeting a Layer-1 key. Call once at startup.
func LogDeprecatedServerEnv(serverEnvKoanf *koanf.Koanf, logger *slog.Logger) {
	deprecated := DetectDeprecatedServerEnv(serverEnvKoanf)
	for _, d := range deprecated {
		logger.Warn("SCION_SERVER_* is deprecated for operational settings; use SCION_SEED_*",
			"env_var", d.EnvVar,
			"koanf_key", d.KoanfKey,
			"seed_equivalent", d.SeedEquivalent,
		)
	}
}
