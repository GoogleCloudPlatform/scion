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
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Section describes a single Layer-1 operational settings section.
type Section struct {
	Name       string
	Schema     *jsonschema.Schema
	KoanfPaths []string
	// SeedExcludedKeys are dotted key paths owned by this section in
	// database-backed operational settings only (excluded from
	// ExtractSectionFromKoanf seeding and settings-v1.schema.json, while
	// PUT /api/v1/admin/server-config still accepts them as Layer-1 keys).
	SeedExcludedKeys []string
	New              func() any

	// RestartRequired lists the koanf paths of this section whose saved
	// value takes effect only after a hub restart. Every other key is
	// applied to the running hub when it is saved (ptone/scion#3904). A
	// save reports a changed restart-required key as pending a restart.
	// Each entry must also be listed in KoanfPaths.
	RestartRequired []string

	// Durations lists the koanf paths of this section whose value is a Go
	// duration string. A DB-tier save rejects a value of one of these keys
	// that does not parse as a duration; "" or null clears the key. Each
	// entry must also be listed in KoanfPaths and be a top-level key of the
	// section document (see DurationKeys).
	Durations []string

	// NestedDurations lists duration-valued keys below the top level of
	// the section document, as koanf paths that begin with the section
	// name. A "*" segment matches every key of a map (for example each
	// named runtime). A DB-tier save validates them as for Durations.
	NestedDurations []string
}

// DurationKey is a duration-valued key of a section (Section.Durations).
type DurationKey struct {
	// KoanfPath is the key's koanf path, e.g. server.hub.stalled_threshold.
	KoanfPath string
	// SectionKey is the key's JSON field in the section document.
	SectionKey string
}

// DurationKeys returns the duration-valued keys of the named section, or
// nil if it has none. A koanf path without a section-level mapping (the
// agent_defaults keys are top-level) is its own section key.
func DurationKeys(section string) []DurationKey {
	sec := SectionByName(section)
	if sec == nil || len(sec.Durations) == 0 {
		return nil
	}
	out := make([]DurationKey, 0, len(sec.Durations))
	for _, kp := range sec.Durations {
		key := SectionKeyFromKoanfPath(kp)
		if key == "" {
			key = kp
		}
		out = append(out, DurationKey{KoanfPath: kp, SectionKey: key})
	}
	return out
}

// dns1123LabelOrEmptyPattern mirrors the runtime namespace pattern in
// settings-v1.schema.json: a DNS-1123 label (the Kubernetes namespace name
// format, at most 63 characters), or the empty string for the runtime's
// default namespace.
const dns1123LabelOrEmptyPattern = `^$|^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`

// kubernetesServiceAccountMappingsSchema is the JSON type of
// kubernetes_service_account_mappings (an object of string values). The
// value rules of settings-v1.schema.json (lowercase GCP service account
// email keys, Kubernetes ServiceAccount name values) are checked on save
// by config.RuntimeSaveChecks, which refuses a value the save sets and only
// warns about one already stored (ptone/scion#6580), so they are not in
// the section schema: there they would refuse every save that carries a
// stored invalid value.
func kubernetesServiceAccountMappingsSchema() map[string]interface{} {
	return map[string]interface{}{
		"type":                 "object",
		"additionalProperties": map[string]interface{}{"type": "string"},
	}
}

// kubernetesBlockServiceAccountSchema is the JSON type of
// kubernetes_block_service_account; its name rule is a save check, as for
// kubernetesServiceAccountMappingsSchema.
func kubernetesBlockServiceAccountSchema() map[string]interface{} {
	return map[string]interface{}{"type": "string"}
}

// profileCloneDepthSchema returns profileConfig.clone_depth from the
// settings schema $defs, so the profiles section validates clone_depth
// with the same rule as settings-v1.schema.json. It returns nil when the
// definition is missing.
func profileCloneDepthSchema(defs map[string]interface{}) map[string]interface{} {
	profile, _ := defs["profileConfig"].(map[string]interface{})
	props, _ := profile["properties"].(map[string]interface{})
	cd, _ := props["clone_depth"].(map[string]interface{})
	return cd
}

// sharedDirStorageBackendsSchema mirrors shared_dir_storage_backends in
// settings-v1.schema.json: shared dir name keys (lowercase letters, digits
// and hyphens, as api.ValidateSharedDirs requires) mapped to local or nfs.
func sharedDirStorageBackendsSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"propertyNames": map[string]interface{}{
			"pattern": config.SharedDirNamePattern,
		},
		"additionalProperties": map[string]interface{}{"type": "string", "enum": []string{"local", "nfs"}},
	}
}

// Registry is the single source of truth for Layer-0 vs Layer-1 classification.
// Every Layer-1 section is listed here; any koanf key not owned by a section is
// Layer-0 (bootstrap) and must not be written via the admin API.
var Registry []Section

// sectionIndex maps section name → *Section for O(1) lookup.
var sectionIndex map[string]*Section

// keyIndex maps koanf path → section name for ownership lookup.
var keyIndex map[string]string

// seedExcludedKeyIndex tracks keys registered in Section.SeedExcludedKeys
// (excluded from startup seeding and settings-v1.schema.json).
var seedExcludedKeyIndex map[string]bool

func init() {
	Registry = []Section{
		{
			Name:       "access",
			KoanfPaths: []string{"server.hub.admin_emails", "server.auth.user_access_mode", "server.auth.default_user_role", "server.auth.authorized_domains"},
			New:        func() any { return &AccessSettings{} },
		},
		{
			Name:       "lifecycle",
			KoanfPaths: []string{"server.hub.auto_suspend_stalled", "server.hub.stalled_threshold", "server.hub.auto_suspend_idle", "server.hub.idle_suspend_after", "server.hub.background_liveness_cap_local", "server.hub.background_liveness_cap_reserved", "server.hub.soft_delete_retention", "server.hub.soft_delete_retain_files", "server.hub.start_claim_lease_ttl", "server.hub.start_max_duration", "server.hub.start_unconfirmed_hold", "server.hub.start_create_unconfirmed_hold"},
			New:        func() any { return &LifecycleSettings{} },
			Durations:  []string{"server.hub.stalled_threshold", "server.hub.idle_suspend_after", "server.hub.background_liveness_cap_local", "server.hub.background_liveness_cap_reserved", "server.hub.soft_delete_retention", "server.hub.start_claim_lease_ttl", "server.hub.start_max_duration", "server.hub.start_unconfirmed_hold", "server.hub.start_create_unconfirmed_hold"},
		},
		{
			// maintenance is durable via DB but has no settings.yaml representation.
			// It is runtime/API-owned state: absent DB row = compiled defaults
			// (admin_mode=false). Seeding skips this section.
			Name:       "maintenance",
			KoanfPaths: nil,
			New:        func() any { return &MaintenanceSettings{} },
		},
		{
			// messaging is durable via DB but has no settings.yaml representation.
			// It is runtime/API-owned state: absent DB row = compiled defaults
			// (both switches OFF). Seeding skips this section (KoanfPaths nil).
			Name:       "messaging",
			KoanfPaths: nil,
			New:        func() any { return &MessagingSettings{} },
		},
		{
			Name: "telemetry",
			KoanfPaths: []string{
				"telemetry.enabled",
				"telemetry.cloud", "telemetry.cloud.enabled", "telemetry.cloud.endpoint",
				"telemetry.cloud.protocol", "telemetry.cloud.headers", "telemetry.cloud.provider",
				"telemetry.cloud.gcp_project_id",
				"telemetry.cloud.tls", "telemetry.cloud.tls.enabled", "telemetry.cloud.tls.insecure_skip_verify", "telemetry.cloud.tls.ca_file",
				"telemetry.cloud.tls.cert_file", "telemetry.cloud.tls.key_file",
				"telemetry.cloud.batch", "telemetry.cloud.batch.max_size", "telemetry.cloud.batch.timeout",
				"telemetry.hub", "telemetry.hub.enabled", "telemetry.hub.report_interval",
				"telemetry.local", "telemetry.local.enabled", "telemetry.local.file", "telemetry.local.console",
				"telemetry.filter", "telemetry.filter.enabled", "telemetry.filter.respect_debug_mode",
				"telemetry.filter.events", "telemetry.filter.events.include", "telemetry.filter.events.exclude",
				"telemetry.filter.attributes", "telemetry.filter.attributes.redact", "telemetry.filter.attributes.hash",
				"telemetry.filter.sampling", "telemetry.filter.sampling.default", "telemetry.filter.sampling.rates",
				"telemetry.retention", "telemetry.retention.usage_events_days", "telemetry.retention.hourly_rollups_days",
				"telemetry.retention.daily_rollups_days", "telemetry.retention.scope_counters_days",
				"telemetry.retention.group_rollups_days", "telemetry.retention.budget_state_days",
				"telemetry.retention.meter_health_days", "telemetry.retention.sweep_interval", "telemetry.retention.batch_size",
				"telemetry.resource",
			},
			SeedExcludedKeys: []string{
				"telemetry.enforced",
				"telemetry.trajectory", "telemetry.trajectory.allow_project_opt_out",
				"telemetry.analytics_export", "telemetry.analytics_export.tick_interval",
				"telemetry.analytics_export.batch_size", "telemetry.analytics_export.lag_window",
			},
			New:             func() any { return &TelemetrySettings{} },
			NestedDurations: []string{"telemetry.cloud.batch.timeout", "telemetry.hub.report_interval", "telemetry.retention.sweep_interval"},
		},
		{
			Name: "auto_expose_ports",
			KoanfPaths: []string{
				"auto_expose_ports.enabled",
			},
			New: func() any { return &AutoExposePortsSettings{} },
		},
		{
			Name: "quotas",
			KoanfPaths: []string{
				"quotas.enforce_broker_quotas",
			},
			New: func() any { return &QuotaSettings{} },
		},
		{
			// gcp_iam holds the GCP service-account permission-check
			// settings (reloadable; see GCPIAMSettings).
			Name: "gcp_iam",
			KoanfPaths: []string{
				"server.hub.gcp_iam_check_mode",
				"server.hub.gcp_iam_deny_unknown_policy",
			},
			New: func() any { return &GCPIAMSettings{} },
		},
		{
			// hub_observability holds the switches for the hub's own
			// metrics and trace export. The exporters are created once at
			// startup, so both keys apply after a restart.
			Name:            "hub_observability",
			KoanfPaths:      []string{config.HubMetricsEnabledKey, config.HubTracingEnabledKey},
			New:             func() any { return &HubObservabilitySettings{} },
			RestartRequired: []string{config.HubMetricsEnabledKey, config.HubTracingEnabledKey},
		},
		{
			// branding holds Hub-wide UI branding settings (server.hub.branding),
			// applied live across replicas via OperationalSettings.
			Name:       BrandingSectionName,
			KoanfPaths: BrandingKoanfPaths,
			New:        func() any { return &BrandingSettings{} },
		},
		{
			// uploads holds web upload limits (server.hub.uploads), applied live
			// across replicas via OperationalSettings.
			Name: UploadsSectionName,
			KoanfPaths: []string{
				config.HubUploadsMaxAttachmentSizeKey,
				config.HubUploadsMaxWorkspaceFileSizeKey,
				config.HubUploadsChunkBytesKey,
				config.HubUploadsSessionIdleTTLKey,
				config.HubUploadsSessionMaxLifetimeKey,
				config.HubUploadsMaxSessionsPerUserKey,
				config.HubUploadsMaxPendingBytesPerUserKey,
				config.HubUploadsMaxPendingBytesHubKey,
			},
			New: func() any { return &UploadsSettings{} },
		},
		{
			Name: "agent_secrets",
			KoanfPaths: []string{
				"agent_secrets.user_scope_only",
			},
			New: func() any { return &AgentSecretsSettings{} },
		},
		{
			Name: "broker_policy",
			KoanfPaths: []string{
				"broker_policy.admin_managed_only",
			},
			New: func() any { return &BrokerPolicySettings{} },
		},
		{
			Name: "agent_defaults",
			KoanfPaths: []string{
				"default_template", "default_harness_config", "default_harness_auth",
				"default_max_turns", "default_max_model_calls",
				"default_max_duration", "default_resources",
				"default_model", "default_thinking_level",
				"default_max_agent_role", "default_agent_role", "default_installation_agent_role",
				"default_runtime_broker",
				"default_timezone",
				"default_gcp_identity_mode",
				"default_gcp_identity_service_account_id",
			},
			New:       func() any { return &AgentDefaultsSettings{} },
			Durations: []string{"default_max_duration"},
		},
		{
			Name:       "endpoints",
			KoanfPaths: []string{"server.hub.public_url", "server.hub.hub_name", "server.hub.content_url", "server.hub.content_url_allow_same_site", "image_registry", "server.hub.monitoring_dashboard_url"},
			New:        func() any { return &EndpointsSettings{} },
			// public_url is resolved into the hub endpoint at startup.
			RestartRequired: []string{"server.hub.public_url"},
		},
		{
			Name: "github_app",
			KoanfPaths: []string{
				"server.github_app", "server.github_app.app_id", "server.github_app.api_base_url",
				"server.github_app.webhooks_enabled", "server.github_app.installation_url",
				"server.github_app.private_key_path", "server.github_app.app_slug",
				"server.github_app.command_mention_aliases",
				"server.github_app.extra_repos_policy",
			},
			New: func() any { return &GitHubAppSettings{} },
			// The agent dispatcher sets up its GitHub App token minter at
			// startup, and only when an app_id is configured then.
			RestartRequired: []string{"server.github_app.app_id"},
		},
		{
			Name: "jira",
			KoanfPaths: []string{
				"server.jira",
				"server.jira.site_url",
				"server.jira.cloud_id",
				"server.jira.webhooks_enabled",
				"server.jira.mcp_enabled",
				"server.jira.mcp_url",
				"server.jira.api_base_url",
				"server.jira.auth_url",
			},
			New: func() any { return &JiraSettings{} },
		},
		{
			Name: SCIMSectionName,
			KoanfPaths: []string{
				"server.scim",
				"server.scim.enabled",
				"server.scim.max_tokens",
				"server.scim.token_max_expiry_days",
				"server.scim.rate_limit_per_minute",
				"server.scim.delete_mode",
			},
			New: func() any { return &SCIMSettings{} },
		},
		{
			Name:       "notifications",
			KoanfPaths: []string{"server.notification_channels"},
			New:        func() any { return &NotificationsSettings{} },
		},
		{
			// project_defaults controls hub-level defaults applied at
			// project creation time (e.g. default scratchpad shared dir).
			// Absent DB row = compiled defaults (default_scratchpad=true).
			Name: "project_defaults",
			KoanfPaths: []string{
				"project_defaults.default_scratchpad",
			},
			New: func() any { return &ProjectDefaultsSettings{} },
		},
		{
			Name: "federation",
			KoanfPaths: []string{
				"server.federation.enabled",
				"server.federation.trusted_issuers",
				"server.federation.algorithms",
				"server.federation.refresh_interval",
				"server.federation.debounce_interval",
			},
			New:       func() any { return &FederationSettings{} },
			Durations: []string{"server.federation.refresh_interval", "server.federation.debounce_interval"},
		},
		{
			// runtimes is a map-of-objects section: one hub_settings row stores
			// the entire map as JSONB. Prefix-only KoanfPath ("runtimes") means
			// OwningSection walks up from any nested key (e.g. "runtimes.docker.type")
			// and hits this entry.
			Name:       "runtimes",
			KoanfPaths: []string{"runtimes"},
			New:        func() any { m := make(RuntimesSettings); return &m },
			NestedDurations: []string{
				"runtimes.*.substrate.template_ready_timeout",
				"runtimes.*.substrate.image_digest_cache_ttl",
				"runtimes.*.substrate.template_gc_interval",
				"runtimes.*.substrate.template_gc_ttl",
			},
		},
		{
			// profiles is a map-of-objects section, same pattern as runtimes.
			Name:       "profiles",
			KoanfPaths: []string{"profiles"},
			New:        func() any { m := make(ProfilesSettings); return &m },
		},
		{
			// harness_configs is a map-of-objects section, same pattern as runtimes.
			Name:       "harness_configs",
			KoanfPaths: []string{"harness_configs"},
			New:        func() any { m := make(HarnessConfigsSettings); return &m },
			NestedDurations: []string{
				"harness_configs.*.provisioner.timeout",
				"harness_configs.*.ready.settle",
				"harness_configs.*.ready.timeout",
				"harness_configs.*.delivery.extra_submit_delay",
				"harness_configs.*.delivery.verify_timeout",
			},
		},
		{
			// experiments is durable via DB but has no settings.yaml
			// representation. It is runtime/API-owned state: absent DB
			// row = compiled registry defaults for every experiment.
			// Seeding skips this section (KoanfPaths nil) -- experiment
			// names contain dots, which koanf would otherwise split on.
			Name:       "experiments",
			KoanfPaths: nil,
			New:        func() any { return &ExperimentsSettings{} },
		},
		{
			// artifacts is durable via DB but has no settings.yaml
			// representation. Absent DB row = compiled defaults (see
			// ArtifactsSettings). Seeding skips this section (KoanfPaths nil).
			Name:       "artifacts",
			KoanfPaths: nil,
			New:        func() any { return &ArtifactsSettings{} },
		},
		{
			// profiling is durable via DB but has no settings.yaml
			// representation; it is written through PUT
			// /api/v1/admin/profiling. Absent DB row = everything off.
			// Seeding skips this section (KoanfPaths nil).
			Name:       "profiling",
			KoanfPaths: nil,
			New:        func() any { return &ProfilingSettings{} },
		},
		{
			// agent_delegation_policy is durable via DB but has no
			// settings.yaml representation. It only narrows the code-owned
			// hub agent-delegation policy. Absent DB row = no narrowing.
			// Seeding skips this section (KoanfPaths nil).
			Name:       AgentDelegationPolicySectionName,
			KoanfPaths: nil,
			New:        func() any { return &AgentDelegationPolicySettings{} },
		},
		{
			// chat_retention is durable via DB but has no settings.yaml
			// representation; it is written through PUT
			// /api/v1/admin/chat-retention. Absent DB row = retention off,
			// no window. Seeding skips this section (KoanfPaths nil).
			Name:       ChatRetentionSectionName,
			KoanfPaths: nil,
			New:        func() any { return &ChatRetentionSettings{} },
		},
		{
			// decision_retention is durable via DB but has no settings.yaml
			// representation; it is written through PUT
			// /api/v1/admin/decision-retention. Absent DB row = retention off,
			// no window. Seeding skips this section (KoanfPaths nil).
			Name:       DecisionRetentionSectionName,
			KoanfPaths: nil,
			New:        func() any { return &DecisionRetentionSettings{} },
		},
		{
			// agent_limits is durable via DB but has no settings.yaml
			// representation. Absent DB row = no ceilings. Seeding skips this
			// section (KoanfPaths nil).
			Name:       AgentLimitsSectionName,
			KoanfPaths: nil,
			New:        func() any { return &AgentLimitsSettings{} },
		},
		{
			// rule_proposals is durable via DB but has no settings.yaml
			// representation. Absent DB row = defaults (10 pending, 72h TTL).
			// Seeding skips this section (KoanfPaths nil).
			Name:       RuleProposalsSectionName,
			KoanfPaths: nil,
			New:        func() any { return &RuleProposalsSettings{} },
		},
	}

	ensureIndexes()
	config.RegisterLayer1Classifier(IsLayer1Key)
	var seedExcluded []string
	for k := range seedExcludedKeyIndex {
		seedExcluded = append(seedExcluded, k)
	}
	config.RegisterLayer1SeedExcludedKeys(seedExcluded)
	compileSchemas()
}

func ensureIndexes() {
	sectionIndex = make(map[string]*Section, len(Registry))
	keyIndex = make(map[string]string)
	seedExcludedKeyIndex = make(map[string]bool)
	for i := range Registry {
		s := &Registry[i]
		sectionIndex[s.Name] = s
		for _, kp := range s.KoanfPaths {
			keyIndex[kp] = s.Name
		}
		for _, kp := range s.SeedExcludedKeys {
			keyIndex[kp] = s.Name
			seedExcludedKeyIndex[kp] = true
		}
	}
}

// IsSeedableKey reports whether path is a Layer-1 key that can be seeded via
// SCION_SEED_* or settings.yaml. Returns false for Layer-0/unclassified keys,
// sections with KoanfPaths == nil (DB-only sections), and keys matching or
// nested under Section.SeedExcludedKeys.
func IsSeedableKey(path string) bool {
	secName := OwningSection(path)
	if secName == "" {
		return false
	}
	sec := SectionByName(secName)
	if sec == nil || len(sec.KoanfPaths) == 0 {
		return false
	}
	if seedExcludedKeyIndex[path] {
		return false
	}
	for prefix := path; prefix != ""; {
		idx := strings.LastIndex(prefix, ".")
		if idx < 0 {
			break
		}
		prefix = prefix[:idx]
		if seedExcludedKeyIndex[prefix] {
			return false
		}
	}
	return true
}

// SectionByName returns the Section with the given name, or nil if not found.
func SectionByName(name string) *Section {
	return sectionIndex[name]
}

// SectionNames returns the names of all registered sections.
func SectionNames() []string {
	names := make([]string, len(Registry))
	for i, s := range Registry {
		names[i] = s.Name
	}
	return names
}

// OwningSection returns the section name that owns the given koanf key,
// or "" if no section owns it (i.e. it is a Layer-0 key).
func OwningSection(koanfKey string) string {
	if sec, ok := keyIndex[koanfKey]; ok {
		return sec
	}
	for prefix := koanfKey; prefix != ""; {
		idx := strings.LastIndex(prefix, ".")
		if idx < 0 {
			break
		}
		prefix = prefix[:idx]
		if sec, ok := keyIndex[prefix]; ok {
			return sec
		}
	}
	return ""
}

// IsLayer1Key reports whether the given koanf key belongs to a Layer-1 section.
func IsLayer1Key(koanfKey string) bool {
	return OwningSection(koanfKey) != ""
}

// IsRestartRequired reports whether a saved value of the given Layer-1 koanf
// key takes effect only after a hub restart (Section.RestartRequired). A key
// nested under a restart-required path is restart-required too.
func IsRestartRequired(koanfKey string) bool {
	sec := SectionByName(OwningSection(koanfKey))
	if sec == nil {
		return false
	}
	for _, p := range sec.RestartRequired {
		if koanfKey == p || strings.HasPrefix(koanfKey, p+".") {
			return true
		}
	}
	return false
}

// --- Schema compilation and validation ---

var schemaCompileErr error

// rawSchemas stores the raw JSON-schema definitions per section, populated
// during compileSchemas(). Used by SchemaInfo() for the schema endpoint.
// Concurrency: written once during init() and read-only thereafter — safe
// for concurrent access without synchronization.
var rawSchemas map[string]map[string]interface{}

// SectionSchemaInfo holds the raw schema definition and koanf paths for a
// section, intended for the GET /admin/server-config/schema endpoint.
type SectionSchemaInfo struct {
	Schema     interface{} `json:"schema"`
	KoanfPaths []string    `json:"koanf_paths"`
	// RestartRequired lists the koanf paths whose saved value applies only
	// after a hub restart (Section.RestartRequired).
	RestartRequired []string `json:"restart_required,omitempty"`
}

// SchemaInfo returns the raw JSON-schema fragment and koanf paths for every
// registered section. The result is safe to serialize as JSON for the schema
// endpoint. Returns nil if schemas failed to compile.
func SchemaInfo() map[string]SectionSchemaInfo {
	if rawSchemas == nil {
		if schemaCompileErr != nil {
			slog.Error("Schema compilation failed during init; schema endpoint unavailable", "error", schemaCompileErr)
		}
		return nil
	}
	result := make(map[string]SectionSchemaInfo, len(Registry))
	for _, s := range Registry {
		info := SectionSchemaInfo{
			KoanfPaths:      s.KoanfPaths,
			RestartRequired: s.RestartRequired,
		}
		if info.KoanfPaths == nil {
			info.KoanfPaths = []string{}
		}
		if schema, ok := rawSchemas[s.Name]; ok {
			info.Schema = schema
		}
		result[s.Name] = info
	}
	return result
}

func compileSchemas() {
	schemaData, err := config.GetSettingsSchemaJSON("1")
	if err != nil {
		schemaCompileErr = fmt.Errorf("opsettings: loading settings schema: %w", err)
		return
	}

	var root map[string]interface{}
	if err := json.Unmarshal(schemaData, &root); err != nil {
		schemaCompileErr = fmt.Errorf("opsettings: parsing settings schema: %w", err)
		return
	}

	defs, _ := root["$defs"].(map[string]interface{})

	cloneDepthSchema := profileCloneDepthSchema(defs)
	if cloneDepthSchema == nil {
		schemaCompileErr = fmt.Errorf("opsettings: settings schema has no profileConfig.clone_depth")
		return
	}

	sectionSchemaMap := map[string]map[string]interface{}{
		"access": {
			"type": "object",
			"properties": map[string]interface{}{
				"admin_emails":       getSchemaProperty(root, "server", "hub", "admin_emails"),
				"user_access_mode":   getSchemaProperty(root, "server", "auth", "user_access_mode"),
				"default_user_role":  getSchemaProperty(root, "server", "auth", "default_user_role"),
				"authorized_domains": getSchemaProperty(root, "server", "auth", "authorized_domains"),
			},
			"additionalProperties": false,
		},
		"lifecycle": {
			"type": "object",
			"properties": map[string]interface{}{
				"auto_suspend_stalled":             getSchemaProperty(root, "server", "hub", "auto_suspend_stalled"),
				"stalled_threshold":                getSchemaProperty(root, "server", "hub", "stalled_threshold"),
				"auto_suspend_idle":                getSchemaProperty(root, "server", "hub", "auto_suspend_idle"),
				"idle_suspend_after":               getSchemaProperty(root, "server", "hub", "idle_suspend_after"),
				"background_liveness_cap_local":    getSchemaProperty(root, "server", "hub", "background_liveness_cap_local"),
				"background_liveness_cap_reserved": getSchemaProperty(root, "server", "hub", "background_liveness_cap_reserved"),
				"soft_delete_retention":            getSchemaProperty(root, "server", "hub", "soft_delete_retention"),
				"soft_delete_retain_files":         getSchemaProperty(root, "server", "hub", "soft_delete_retain_files"),
				"start_claim_lease_ttl":            getSchemaProperty(root, "server", "hub", "start_claim_lease_ttl"),
				"start_max_duration":               getSchemaProperty(root, "server", "hub", "start_max_duration"),
				"start_unconfirmed_hold":           getSchemaProperty(root, "server", "hub", "start_unconfirmed_hold"),
				"start_create_unconfirmed_hold":    getSchemaProperty(root, "server", "hub", "start_create_unconfirmed_hold"),
			},
			"additionalProperties": false,
		},
		// Tech debt: maintenance schema is hand-written — admin_mode and
		// maintenance_message have no $defs in settings-v1.schema.json because
		// they are runtime state, not file config. If they are ever added to
		// the canonical schema, unify here.
		"maintenance": {
			"type": "object",
			"properties": map[string]interface{}{
				"admin_mode":          map[string]interface{}{"type": "boolean"},
				"maintenance_message": map[string]interface{}{"type": "string"},
			},
			"additionalProperties": false,
		},
		// messaging schema is hand-written — runtime/DB state with no $defs in
		// settings-v1.schema.json. Stale switch keys (conversation_envelope_switch,
		// conversation_read_switch, conversation_write_deny_switch) are
		// deliberately absent: additionalProperties:false rejects them on
		// write, and existing rows carrying them are never validated (Validate
		// runs only on write paths). They self-clean on first PUT.
		"messaging": {
			"type": "object",
			"properties": map[string]interface{}{
				"cross_project_messaging_enabled": map[string]interface{}{"type": "boolean"},
				"offload_threshold_runes":         map[string]interface{}{"type": "integer", "minimum": 0},
				"attachment_delivery_max_bytes":   map[string]interface{}{"type": "integer", "minimum": 0},
				"attachment_inbox_retention_days": map[string]interface{}{"type": "integer", "minimum": 1},
				"failed_message_retention_days":   map[string]interface{}{"type": "integer", "minimum": 1},
			},
			"additionalProperties": false,
		},
		// auto_expose_ports, quotas, agent_secrets, project_defaults,
		// github_app and federation are derived from settings-v1.schema.json
		// so the section schema and the settings file schema cannot drift
		// apart (the $defs are attached to every section at compile time).
		"auto_expose_ports": schemaObject(getSchemaProperty(root, "auto_expose_ports")),
		// hub_observability is derived from settings-v1.schema.json
		// (server.hub.observability) like the sections above.
		"hub_observability": schemaObject(getSchemaProperty(root, "server", "hub", "observability")),
		// branding is derived from settings-v1.schema.json (server.hub.branding).
		BrandingSectionName: schemaObject(getSchemaProperty(root, "server", "hub", "branding")),
		// uploads is derived from settings-v1.schema.json (server.hub.uploads).
		UploadsSectionName: schemaObject(getSchemaProperty(root, "server", "hub", "uploads")),
		"quotas":           schemaObject(getSchemaProperty(root, "quotas")),
		"agent_secrets":    schemaObject(getSchemaProperty(root, "agent_secrets")),
		"broker_policy":    schemaObject(getSchemaProperty(root, "broker_policy")),
		// gcp_iam schema is hand-written -- the keys have no definition in
		// settings-v1.schema.json. An empty string is not a valid value:
		// clearing a key is done by resetting the section.
		"gcp_iam": {
			"type": "object",
			"properties": map[string]interface{}{
				"gcp_iam_check_mode":          map[string]interface{}{"type": "string", "enum": GCPIAMCheckModes},
				"gcp_iam_deny_unknown_policy": map[string]interface{}{"type": "string", "enum": GCPIAMDenyUnknownPolicies},
			},
			"additionalProperties": false,
		},
		// experiments schema is hand-written -- it is runtime/API-owned
		// state with no $defs in settings-v1.schema.json (like maintenance
		// and messaging). overrides is a map of experiment name -> bool;
		// the pattern is the single definition in experiments.NamePattern
		// (pkg/experiments), so this schema cannot drift from NewRegistry's
		// own name validation.
		"experiments": {
			"type": "object",
			"properties": map[string]interface{}{
				"overrides": map[string]interface{}{
					"type": "object",
					"patternProperties": map[string]interface{}{
						experiments.NamePattern: map[string]interface{}{"type": "boolean"},
					},
					"additionalProperties": false,
				},
			},
			"additionalProperties": false,
		},
		// artifacts schema is hand-written -- it is runtime/API-owned state
		// with no $defs in settings-v1.schema.json. The per-field bounds
		// match ArtifactsSettings.Resolve; the cross-field rules (file limit
		// <= bundle limit, default TTL <= max TTL, remote image limits
		// against the file limits, budget >= fetch timeout) are not
		// expressible here: writes are refused by validateCrossField, and a
		// stored document that breaks them is handled by Resolve (an invalid
		// remote image value turns remote images off; any other invalid
		// value falls back to compiled defaults with remote images off).
		// profiling schema is hand-written -- it is runtime/API-owned state
		// with no $defs in settings-v1.schema.json (like messaging).
		"profiling": {
			"type": "object",
			"properties": map[string]interface{}{
				"readiness_marks": map[string]interface{}{"type": "boolean"},
			},
			"additionalProperties": false,
		},
		// agent_delegation_policy schema is hand-written -- runtime state
		// with no $defs in settings-v1.schema.json.
		AgentDelegationPolicySectionName: agentDelegationPolicySchema(),
		// chat_retention schema is hand-written -- runtime state with no
		// $defs in settings-v1.schema.json.
		ChatRetentionSectionName: chatRetentionSchema(),
		// decision_retention schema is hand-written -- runtime state with no
		// $defs in settings-v1.schema.json.
		DecisionRetentionSectionName: decisionRetentionSchema(),
		// agent_limits schema is hand-written -- runtime state with no
		// $defs in settings-v1.schema.json.
		AgentLimitsSectionName: agentLimitsSchema(),
		// rule_proposals schema is hand-written -- runtime state with no
		// $defs in settings-v1.schema.json.
		RuleProposalsSectionName: ruleProposalsSchema(),
		"artifacts": {
			"type": "object",
			"properties": map[string]interface{}{
				"max_file_bytes":               map[string]interface{}{"type": "integer", "minimum": 1},
				"max_bundle_bytes":             map[string]interface{}{"type": "integer", "minimum": 1},
				"max_files":                    map[string]interface{}{"type": "integer", "minimum": 1},
				"default_retention_days":       map[string]interface{}{"type": "integer", "minimum": 0},
				"link_default_ttl_hours":       map[string]interface{}{"type": "integer", "minimum": 1},
				"link_max_ttl_hours":           map[string]interface{}{"type": "integer", "minimum": 1},
				"gc_grace_hours":               map[string]interface{}{"type": "integer", "minimum": ArtifactsMinGCGraceHours},
				"remote_images_enabled":        map[string]interface{}{"type": "boolean"},
				"remote_image_max_count":       map[string]interface{}{"type": "integer", "minimum": 1},
				"remote_image_max_bytes":       map[string]interface{}{"type": "integer", "minimum": 1},
				"remote_image_fetch_timeout_s": map[string]interface{}{"type": "integer", "minimum": 1, "maximum": ArtifactsMaxRemoteImageTotalBudgetS},
				"remote_image_total_budget_s":  map[string]interface{}{"type": "integer", "minimum": 1, "maximum": ArtifactsMaxRemoteImageTotalBudgetS},
			},
			"additionalProperties": false,
		},
		"telemetry": buildTelemetrySchema(defs),
		"agent_defaults": {
			"type": "object",
			"properties": map[string]interface{}{
				"default_template":                        getSchemaProperty(root, "default_template"),
				"default_harness_config":                  getSchemaProperty(root, "default_harness_config"),
				"default_harness_auth":                    getSchemaProperty(root, "default_harness_auth"),
				"default_max_turns":                       getSchemaProperty(root, "default_max_turns"),
				"default_max_model_calls":                 getSchemaProperty(root, "default_max_model_calls"),
				"default_max_duration":                    getSchemaProperty(root, "default_max_duration"),
				"default_resources":                       getSchemaProperty(root, "default_resources"),
				"default_model":                           map[string]interface{}{"type": "string"},
				"default_thinking_level":                  getSchemaProperty(root, "default_thinking_level"),
				"default_max_agent_role":                  getSchemaProperty(root, "default_max_agent_role"),
				"default_agent_role":                      getSchemaProperty(root, "default_agent_role"),
				"default_installation_agent_role":         getSchemaProperty(root, "default_installation_agent_role"),
				"default_runtime_broker":                  getSchemaProperty(root, "default_runtime_broker"),
				"default_timezone":                        getSchemaProperty(root, "default_timezone"),
				"default_gcp_identity_mode":               getSchemaProperty(root, "default_gcp_identity_mode"),
				"default_gcp_identity_service_account_id": getSchemaProperty(root, "default_gcp_identity_service_account_id"),
			},
			"additionalProperties": false,
		},
		"endpoints": {
			"type": "object",
			"properties": map[string]interface{}{
				"public_url":                  getSchemaProperty(root, "server", "hub", "public_url"),
				"hub_name":                    getSchemaProperty(root, "server", "hub", "hub_name"),
				"content_url":                 getSchemaProperty(root, "server", "hub", "content_url"),
				"content_url_allow_same_site": getSchemaProperty(root, "server", "hub", "content_url_allow_same_site"),
				"image_registry":              getSchemaProperty(root, "image_registry"),
				"monitoring_dashboard_url":    getSchemaProperty(root, "server", "hub", "monitoring_dashboard_url"),
			},
			"additionalProperties": false,
		},
		// github_app omits private_key and webhook_secret: secret material
		// stays in the secret backend and is never stored in the DB section.
		"github_app": withoutProperties(schemaObject(getSchemaProperty(root, "server", "github_app")), "private_key", "webhook_secret"),
		// jira has no secret fields; strip known secret names defensively and
		// strip operator-only allow_non_atlassian_endpoints (A2 sec M1) so no
		// DB opsettings write can enable non-Atlassian credential targets.
		"jira": withoutProperties(schemaObject(getSchemaProperty(root, "server", "jira")), "webhook_secret", "client_secret", "mcp_api_key", "mcp_read_api_key", "allow_non_atlassian_endpoints"),
		// scim has no secret fields; bearer tokens live in scim_tokens. Strip
		// common secret names defensively so secrets can never surface here.
		SCIMSectionName:    withoutProperties(schemaObject(getSchemaProperty(root, "server", "scim")), "token", "bearer_token", "api_key", "secret"),
		"notifications":    buildNotificationsSchema(),
		"project_defaults": schemaObject(getSchemaProperty(root, "project_defaults")),
		// runtimes: map-of-objects — keys are runtime names, values are
		// runtime config objects. additionalProperties validates each entry.
		"runtimes": {
			"type": "object",
			"additionalProperties": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"type":                map[string]interface{}{"type": "string"},
					"host":                map[string]interface{}{"type": "string"},
					"context":             map[string]interface{}{"type": "string"},
					"namespace":           map[string]interface{}{"type": "string", "maxLength": 63, "pattern": dns1123LabelOrEmptyPattern},
					"env":                 map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"type": "string"}},
					"sync":                map[string]interface{}{"type": "string"},
					"gke":                 map[string]interface{}{"type": "boolean"},
					"list_all_namespaces": map[string]interface{}{"type": "boolean"},
					"allowed_namespaces": map[string]interface{}{
						"type": "array",
						"items": map[string]interface{}{
							"type":      "string",
							"minLength": 1,
							"maxLength": 63,
							"pattern":   `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`,
						},
					},
					"priority_class_name":         map[string]interface{}{"type": "string"}, // name rule: config.RuntimeSaveChecks
					"cloudrun":                    map[string]interface{}{"type": "object"},
					"cloudrun_instances":          map[string]interface{}{"type": "object"},
					"cloudrun_sandbox":            map[string]interface{}{"type": "object"},
					"substrate":                   map[string]interface{}{"type": "object"},
					"shared_dir_storage_class":    map[string]interface{}{"type": "string"},
					"shared_dir_size":             map[string]interface{}{"type": "string"},
					"safe_to_evict":               map[string]interface{}{"type": "boolean"},
					"shared_dir_storage_backend":  map[string]interface{}{"type": "string", "enum": []string{"", "local", "nfs"}},
					"shared_dir_storage_backends": sharedDirStorageBackendsSchema(),
					"home_storage_backend":        map[string]interface{}{"type": "string", "enum": []string{"", "local", "nfs"}},
					"home_storage_leaf":           map[string]interface{}{"type": "string", "enum": []string{"", "pod", "broker"}},

					// GCP identity "assign" on Kubernetes.
					"kubernetes_service_account_mappings": kubernetesServiceAccountMappingsSchema(),

					// Kubernetes placement and identity (ptone/scion#6580): the
					// JSON types of settings-v1.schema.json's runtimeConfig
					// (pinned by TestRuntimesSectionSchema_KubernetesFieldTypes).
					// The value rules (label syntax, toleration operators and
					// effects, DNS-1123 names) are checked on save by
					// config.RuntimeSaveChecks, which refuses a value the save
					// sets and only warns about one already stored, so a stored
					// value never blocks an unrelated save.
					"node_selector":                    map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"type": "string"}},
					"tolerations":                      map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "object"}},
					"runtime_class_name":               map[string]interface{}{"type": "string"},
					"kubernetes_block_service_account": map[string]interface{}{"type": "string"},

					// Workload Identity pool reported to the hub for binding
					// at mint (ptone/scion#3329 phase 5). Value rule:
					// config.ValidateWorkloadIdentityPool.
					"workload_identity_pool": map[string]interface{}{"type": "string", "pattern": config.WorkloadIdentityPoolPattern},

					// Opt-in broker creation of conventional Kubernetes
					// ServiceAccounts for Hub-minted GSAs (ptone/scion#7966).
					"create_service_accounts": map[string]interface{}{"type": "boolean"},
				},
				// Each property is a V1RuntimeConfig field (pinned by
				// TestRuntimesSectionSchema_MatchesRuntimeConfig). A key the
				// struct has no field for must be rejected instead of silently
				// stored with no effect.
				"additionalProperties": false,
			},
		},
		// profiles: map-of-objects — keys are profile names, values are
		// profile config objects.
		"profiles": {
			"type": "object",
			"additionalProperties": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"runtime":                map[string]interface{}{"type": "string"},
					"default_template":       map[string]interface{}{"type": "string"},
					"default_harness_config": map[string]interface{}{"type": "string"},
					"image_registry":         map[string]interface{}{"type": "string"},
					"image_tag":              map[string]interface{}{"type": "string", "pattern": config.ImageTagSettingPattern},
					"volumes":                map[string]interface{}{"type": "array"},
					"resources":              map[string]interface{}{"type": "object"},
					"harness_overrides": map[string]interface{}{
						"type": "object",
						"additionalProperties": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"image":              map[string]interface{}{"type": "string"},
								"image_pull_policy":  map[string]interface{}{"type": "string", "enum": []string{"Always", "IfNotPresent", "Never"}},
								"user":               map[string]interface{}{"type": "string"},
								"env":                map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"type": "string"}},
								"volumes":            map[string]interface{}{"type": "array"},
								"resources":          map[string]interface{}{"type": "object"},
								"auth_selected_type": map[string]interface{}{"type": "string"},
							},
						},
					},
					"secrets":                     map[string]interface{}{"type": "array"},
					"clone_depth":                 cloneDepthSchema,
					"shared_dir_storage_class":    map[string]interface{}{"type": "string"},
					"shared_dir_size":             map[string]interface{}{"type": "string"},
					"safe_to_evict":               map[string]interface{}{"type": "boolean"},
					"shared_dir_storage_backend":  map[string]interface{}{"type": "string", "enum": []string{"", "local", "nfs"}},
					"shared_dir_storage_backends": sharedDirStorageBackendsSchema(),
					"home_storage_backend":        map[string]interface{}{"type": "string", "enum": []string{"", "local", "nfs"}},
					"home_storage_leaf":           map[string]interface{}{"type": "string", "enum": []string{"", "pod", "broker"}},

					// GCP identity "assign" on Kubernetes.
					"kubernetes_service_account_mappings": kubernetesServiceAccountMappingsSchema(),
					// GCP identity "block" on Kubernetes.
					"kubernetes_block_service_account": kubernetesBlockServiceAccountSchema(),

					// Kubernetes placement defaults (ptone/scion#5085); shapes
					// only.
					"node_selector":        map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"type": "string"}},
					"tolerations":          map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "object"}},
					"runtime_class_name":   map[string]interface{}{"type": "string"},
					"substrate_source_tag": map[string]interface{}{"type": "string"},

					// Operator pins for a profile reserved for restricted
					// Docker checks; the same rules as settings-v1.schema.json.
					"docker_check": map[string]interface{}{
						"type":     "object",
						"required": []string{"image_id", "harness_config_hash"},
						"properties": map[string]interface{}{
							"image_id":            map[string]interface{}{"type": "string", "pattern": `^sha256:[0-9a-f]{64}$`},
							"harness_config_hash": map[string]interface{}{"type": "string", "pattern": `^sha256:[0-9a-f]{64}$`},
						},
						"additionalProperties": false,
					},
				},
				// Each property is a V1ProfileConfig field (pinned by
				// TestProfilesSectionSchema_MatchesProfileConfig). A key the
				// struct has no field for would pass validation and then be
				// dropped on decode, as profiles.<name>.env was
				// (ptone/scion#3048).
				"additionalProperties": false,
			},
		},
		// harness_configs: map-of-objects — keys are harness config names,
		// values are harness config entry objects.
		"harness_configs": {
			"type": "object",
			"additionalProperties": map[string]interface{}{
				"type":     "object",
				"required": []string{"harness"},
				"properties": map[string]interface{}{
					"name":               map[string]interface{}{"type": "string"},
					"harness":            map[string]interface{}{"type": "string"},
					"image":              map[string]interface{}{"type": "string"},
					"image_pull_policy":  map[string]interface{}{"type": "string", "enum": []string{"Always", "IfNotPresent", "Never"}},
					"user":               map[string]interface{}{"type": "string"},
					"model":              map[string]interface{}{"type": "string"},
					"task_flag":          map[string]interface{}{"type": "string"},
					"args":               map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"env":                map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"type": "string"}},
					"volumes":            map[string]interface{}{"type": "array"},
					"auth_selected_type": map[string]interface{}{"type": "string"},
					"secrets":            map[string]interface{}{"type": "array"},
					"model_aliases":      map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"type": "string"}},
				},
			},
		},
		// federation: a DB section doc decodes strictly into
		// FederationSettings, so the intervals keep only the string branch
		// of the root anyOf (the file loader also takes an unquoted 0).
		"federation": withStringOnlyIntervals(schemaObject(getSchemaProperty(root, "server", "federation"))),
	}

	// SchemaInfo serves self-contained schemas: inline every local $ref so
	// a client does not need the root $defs. Compilation below still uses
	// sectionSchemaMap with the $defs attached.
	rawSchemas = make(map[string]map[string]interface{}, len(sectionSchemaMap))
	for name, def := range sectionSchemaMap {
		inlined, _ := inlineRefs(root, def, nil).(map[string]interface{})
		rawSchemas[name] = inlined
	}

	for i := range Registry {
		s := &Registry[i]
		schemaDef, ok := sectionSchemaMap[s.Name]
		if !ok {
			continue
		}
		schemaBytes, err := json.Marshal(schemaDef)
		if err != nil {
			schemaCompileErr = fmt.Errorf("opsettings: marshaling schema for %s: %w", s.Name, err)
			return
		}
		var schemaDoc interface{}
		if err := json.Unmarshal(schemaBytes, &schemaDoc); err != nil {
			schemaCompileErr = fmt.Errorf("opsettings: unmarshaling schema for %s: %w", s.Name, err)
			return
		}

		c := jsonschema.NewCompiler()
		resourceURI := fmt.Sprintf("opsettings/%s.schema.json", s.Name)

		if defs != nil {
			fullSchema := map[string]interface{}{
				"$defs": defs,
			}
			for k, v := range schemaDef {
				fullSchema[k] = v
			}
			var fullDoc interface{}
			fullBytes, _ := json.Marshal(fullSchema)
			if err := json.Unmarshal(fullBytes, &fullDoc); err != nil {
				schemaCompileErr = fmt.Errorf("opsettings: unmarshalling schema for %s: %w", s.Name, err)
				return
			}
			schemaDoc = fullDoc
		}

		if err := c.AddResource(resourceURI, schemaDoc); err != nil {
			schemaCompileErr = fmt.Errorf("opsettings: adding schema resource for %s: %w", s.Name, err)
			return
		}
		compiled, err := c.Compile(resourceURI)
		if err != nil {
			schemaCompileErr = fmt.Errorf("opsettings: compiling schema for %s: %w", s.Name, err)
			return
		}
		s.Schema = compiled
	}
}

// getSchemaProperty traverses the root schema to find a property definition.
// The path segments are: property → $ref resolution → nested property.
func getSchemaProperty(root map[string]interface{}, path ...string) interface{} {
	current := root
	for i, seg := range path {
		props, ok := current["properties"].(map[string]interface{})
		if !ok {
			return map[string]interface{}{}
		}
		val, ok := props[seg]
		if !ok {
			return map[string]interface{}{}
		}

		if i == len(path)-1 {
			valMap, ok := val.(map[string]interface{})
			if !ok {
				return val
			}
			if ref, ok := valMap["$ref"].(string); ok {
				return resolveRef(root, ref)
			}
			return val
		}

		valMap, ok := val.(map[string]interface{})
		if !ok {
			return map[string]interface{}{}
		}
		if ref, ok := valMap["$ref"].(string); ok {
			resolved := resolveRef(root, ref)
			resolvedMap, ok := resolved.(map[string]interface{})
			if !ok {
				return map[string]interface{}{}
			}
			current = resolvedMap
		} else {
			current = valMap
		}
	}
	return map[string]interface{}{}
}

// withStringOnlyIntervals returns a copy of the federation schema whose
// refresh_interval and debounce_interval keep only their string anyOf
// branch, with the parent's description carried over. The copy is shallow:
// only the top-level map, the properties map and the two new interval maps
// are new; everything else is shared with the root schema and must not be
// modified.
func withStringOnlyIntervals(node map[string]interface{}) map[string]interface{} {
	out := withoutProperties(node)
	props, ok := out["properties"].(map[string]interface{})
	if !ok || props == nil {
		return out // unexpected shape: leave the schema as it is
	}
	for _, key := range []string{"refresh_interval", "debounce_interval"} {
		prop, ok := props[key].(map[string]interface{})
		if !ok || prop == nil {
			continue
		}
		branches, _ := prop["anyOf"].([]interface{})
		for _, b := range branches {
			bm, ok := b.(map[string]interface{})
			if !ok || bm["type"] != "string" {
				continue
			}
			repl := make(map[string]interface{}, len(bm)+1)
			for k, v := range bm {
				repl[k] = v
			}
			if desc, ok := prop["description"]; ok {
				repl["description"] = desc
			}
			props[key] = repl
		}
	}
	return out
}

// inlineRefs returns a deep copy of v with every local "#/$defs/..." $ref
// replaced by the referenced definition (sibling keywords such as
// description are kept, and win over the definition's). stack holds the
// definitions being expanded; a recursive reference is left as a $ref
// rather than expanded forever.
func inlineRefs(root map[string]interface{}, v interface{}, stack []string) interface{} {
	switch node := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(node))
		if ref, ok := node["$ref"].(string); ok && strings.HasPrefix(ref, "#/$defs/") {
			recursive := false
			for _, s := range stack {
				if s == ref {
					recursive = true
				}
			}
			if def, ok := resolveRef(root, ref).(map[string]interface{}); ok && !recursive {
				expanded, _ := inlineRefs(root, def, append(stack, ref)).(map[string]interface{})
				for k, val := range expanded {
					out[k] = val
				}
				for k, val := range node {
					if k != "$ref" {
						out[k] = inlineRefs(root, val, stack)
					}
				}
				return out
			}
		}
		for k, val := range node {
			out[k] = inlineRefs(root, val, stack)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(node))
		for i, val := range node {
			out[i] = inlineRefs(root, val, stack)
		}
		return out
	default:
		return v
	}
}

// schemaObject asserts a getSchemaProperty result is a schema object. A
// missing property yields an empty object, which
// TestSectionSchemas_MatchRootSchema reports.
func schemaObject(v interface{}) map[string]interface{} {
	m, _ := v.(map[string]interface{})
	if m == nil {
		return map[string]interface{}{}
	}
	return m
}

// withoutProperties returns a copy of an object schema with the named
// properties removed. The root schema maps are shared, so they are copied
// rather than modified.
func withoutProperties(node map[string]interface{}, names ...string) map[string]interface{} {
	out := make(map[string]interface{}, len(node))
	for k, v := range node {
		out[k] = v
	}
	if props, ok := node["properties"].(map[string]interface{}); ok {
		cp := make(map[string]interface{}, len(props))
		for k, v := range props {
			cp[k] = v
		}
		for _, n := range names {
			delete(cp, n)
		}
		out["properties"] = cp
	}
	return out
}

func resolveRef(root map[string]interface{}, ref string) interface{} {
	if !strings.HasPrefix(ref, "#/$defs/") {
		return map[string]interface{}{}
	}
	defName := strings.TrimPrefix(ref, "#/$defs/")
	defs, ok := root["$defs"].(map[string]interface{})
	if !ok {
		return map[string]interface{}{}
	}
	return defs[defName]
}

func buildTelemetrySchema(defs map[string]interface{}) map[string]interface{} {
	if tc, ok := defs["telemetryConfig"].(map[string]interface{}); ok {
		cloned := make(map[string]interface{}, len(tc))
		for k, v := range tc {
			cloned[k] = v
		}
		if props, ok := tc["properties"].(map[string]interface{}); ok {
			clonedProps := make(map[string]interface{}, len(props)+2)
			for k, v := range props {
				clonedProps[k] = v
			}
			clonedProps["enforced"] = map[string]interface{}{
				"type":        "boolean",
				"description": "Make telemetry mandatory for every agent this hub dispatches. Requires enabled=true.",
			}
			clonedProps["trajectory"] = map[string]interface{}{
				"type":        "object",
				"description": "Hub-level Track 2 trajectory capture policy settings.",
				"properties": map[string]interface{}{
					"allow_project_opt_out": map[string]interface{}{
						"type":        "boolean",
						"description": "Allow projects to lower telemetry.trajectory.capture to metadata_only or off. Defaults to true.",
					},
				},
				"additionalProperties": false,
			}
			clonedProps["analytics_export"] = map[string]interface{}{
				"type":        "object",
				"description": "Hub-level analytics export settings (gated by tokenomics.analytics_export).",
				"properties": map[string]interface{}{
					"tick_interval": map[string]interface{}{
						"type":        "string",
						"description": "Minimum interval between export ticks per stream (Go duration, e.g. 5m). Default 5m, min 1m, max 24h.",
					},
					"batch_size": map[string]interface{}{
						"type":        "integer",
						"description": "Maximum rows written per export object. Default 5000, min 500, max 50000.",
					},
					"lag_window": map[string]interface{}{
						"type":        "string",
						"description": "Commit-order safety lag for table-tailed streams (Go duration, e.g. 2m). Default 2m, min 30s, max 1h.",
					},
				},
				"additionalProperties": false,
			}
			cloned["properties"] = clonedProps
		}
		return cloned
	}
	return map[string]interface{}{
		"type":                 "object",
		"additionalProperties": true,
	}
}

func buildNotificationsSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"notification_channels": map[string]interface{}{
				"type": "array",
				"items": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"id":                 map[string]interface{}{"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{0,62}$"},
						"type":               map[string]interface{}{"type": "string"},
						"params":             map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"type": "string"}},
						"filter_types":       map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
						"filter_urgent_only": map[string]interface{}{"type": "boolean"},
					},
					"required": []interface{}{"type"},
				},
			},
			"secret_versions": map[string]interface{}{
				"type": "object",
				"additionalProperties": map[string]interface{}{
					"type": "object",
					"additionalProperties": map[string]interface{}{
						"type":    "integer",
						"minimum": 1,
					},
				},
			},
		},
		"additionalProperties": false,
	}
}

// ValidateSchema validates a section document (JSON) against the section's
// JSON schema only, without cross-field semantic rules. Used when checking
// carried-forward keys individually during partial deep-merge updates.
func ValidateSchema(section string, doc json.RawMessage) []config.ValidationError {
	if schemaCompileErr != nil {
		return []config.ValidationError{{Message: schemaCompileErr.Error()}}
	}

	sec := SectionByName(section)
	if sec == nil {
		return []config.ValidationError{{Message: fmt.Sprintf("unknown section %q", section)}}
	}
	if sec.Schema == nil {
		return nil
	}

	var parsed interface{}
	if err := json.Unmarshal(doc, &parsed); err != nil {
		return []config.ValidationError{{Message: fmt.Sprintf("invalid JSON: %v", err)}}
	}

	err := sec.Schema.Validate(parsed)
	if err != nil {
		return config.ExtractValidationErrors(err)
	}
	return nil
}

// Validate validates a section document (JSON) against the section's schema
// and any cross-field semantic rules. Returns nil if valid, or a list of
// ValidationErrors on failure.
func Validate(section string, doc json.RawMessage) []config.ValidationError {
	if errs := ValidateSchema(section, doc); len(errs) > 0 {
		return errs
	}
	return validateCrossField(section, doc)
}

// validateCrossField applies the rules a JSON schema cannot express, so a
// write that would leave a section unusable is refused instead of stored.
func validateCrossField(section string, doc json.RawMessage) []config.ValidationError {
	switch section {
	case "artifacts":
		cfg, err := ParseArtifactsDoc(doc)
		if err != nil {
			return []config.ValidationError{{Message: err.Error()}}
		}
		if cfg.RemoteImagesInvalid != "" {
			return []config.ValidationError{{Message: "artifacts settings: " + cfg.RemoteImagesInvalid}}
		}
		return nil
	case BrandingSectionName:
		var cfg config.BrandingConfig
		if err := json.Unmarshal(doc, &cfg); err != nil {
			return []config.ValidationError{{Message: fmt.Sprintf("invalid branding JSON: %v", err)}}
		}
		errs := config.ValidateBranding(&cfg)
		prefix := config.BrandingSectionKey + "."
		for i := range errs {
			if errs[i].Path == config.BrandingSectionKey {
				errs[i].Path = ""
			} else {
				errs[i].Path = strings.TrimPrefix(errs[i].Path, prefix)
			}
		}
		return errs
	case UploadsSectionName:
		if _, err := ParseUploadsDoc(doc); err != nil {
			return []config.ValidationError{{Message: err.Error()}}
		}
		return nil
	case AgentLimitsSectionName:
		if _, err := ParseAgentLimitsDoc(doc); err != nil {
			return []config.ValidationError{{Message: err.Error()}}
		}
		return nil
	case "telemetry":
		var ts TelemetrySettings
		if err := json.Unmarshal(doc, &ts); err != nil {
			// ValidateSchema already reported any JSON or field-type error.
			return nil
		}
		if _, err := ts.Resolve(); err != nil {
			return []config.ValidationError{{Path: "enforced", Message: err.Error()}}
		}
		return nil
	case "jira":
		var js JiraSettings
		if err := json.Unmarshal(doc, &js); err != nil {
			// ValidateSchema already reported any JSON or field-type error.
			return nil
		}
		return js.Validate()
	case SCIMSectionName:
		var ss SCIMSettings
		if err := json.Unmarshal(doc, &ss); err != nil {
			// ValidateSchema already reported any JSON or field-type error.
			return nil
		}
		return ss.Validate()
	default:
		return nil
	}
}
