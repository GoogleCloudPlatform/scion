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
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
)

// Layer0Prefixes defines the Layer-0 bootstrap key prefixes. These are
// process/infrastructure settings that require a restart and are never written
// to the hub_settings database. Classification matches any key that equals or
// is nested under one of these prefixes (e.g. "server.database" matches
// "server.database.driver").
//
// Owned by pkg/config (pure data, no registry dependency) so both pkg/config
// (fail-closed Layer-1 filtering) and pkg/config/opsettings (ClassifyKeys)
// share one source of truth.
var Layer0Prefixes = []string{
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
	"server.oidc_login",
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
	"server.hub.gcp_ambient_identity",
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
	// Hub project-create clone host allowlist (ptone/scion#5933): read once at
	// startup from the settings file only (no env); the server-config API
	// refuses it in every mode.
	"server.hub.allowed_clone_hosts",
	// Hub-wide remote import fetch concurrency cap (ptone/scion#8787): read
	// once at startup; restart required to change.
	"server.hub.import_fetch_max_concurrent",
	// Hub class (test admin tier gate input). Layer-0 so no DB section can
	// hold it; the server-config API additionally refuses it in every mode,
	// including workstation hubs where other Layer-0 keys are writable.
	"server.hub.class",
	// Explicit multi-instance HA deployment flag. Layer-0 so no DB section
	// can hold it; the server-config API additionally refuses it in every
	// mode.
	"server.hub.ha",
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
	SystemOneSecretNamesKey,
	// Recurring schedule limits — read into ServerConfig at startup.
	"server.hub.schedules",
	// Default message mode of new agents — read into ServerConfig at startup.
	"server.hub.default_message_mode",
	// Deploy-time image digest pinning manifest path — read at startup.
	HubImageDigestsFileKey,
	// Hub-wide egress firewall policy — read into ServerConfig at startup.
	"server.hub.init_firewall",
	// Separate relay process settings (scion server --role relay) — read
	// at startup.
	"server.relay",
	// MCP server bootstrap listener bind settings and standalone hub endpoint
	// (read at startup; server.mcp.hub_endpoint is never API-writable).
	"server.mcp.host",
	"server.mcp.port",
	MCPHubEndpointKey,
}

// IsLayer0Key reports whether key belongs to the Layer-0 bootstrap set.
// Matches exact keys and any nested children.
func IsLayer0Key(key string) bool {
	for _, prefix := range Layer0Prefixes {
		if key == prefix || strings.HasPrefix(key, prefix+".") {
			return true
		}
	}
	return false
}

var (
	layer1ClassifierMu      sync.RWMutex
	layer1Classifier        func(path string) bool
	layer1SeedExcludedByEnv map[string]string
)

// RegisterLayer1Classifier registers the Layer-1 key classifier
// (opsettings.IsLayer1Key) used by SCION_SERVER_* env loaders in pkg/config.
// opsettings calls this from its init(). When no classifier is registered,
// SCION_SERVER_* loaders fail closed and drop every path that does not match a
// known Layer-0 prefix (IsLayer0Key).
func RegisterLayer1Classifier(isLayer1 func(path string) bool) {
	layer1ClassifierMu.Lock()
	layer1Classifier = isLayer1
	layer1ClassifierMu.Unlock()
}

// RegisterLayer1SeedExcludedKeys registers Layer-1 paths that are excluded
// from settings-v1.schema.json (Section.SeedExcludedKeys) so Layer1ServerEnv
// recognizes both their collapsed and underscored SCION_SERVER_* spellings.
func RegisterLayer1SeedExcludedKeys(paths []string) {
	m := make(map[string]string, len(paths)*2)
	for _, p := range paths {
		rel := strings.TrimPrefix(p, "server.")
		m[serverEnvPrefix+collapsedEnvSegments(rel)] = p
		m[serverEnvPrefix+underscoredEnvSegments(rel)] = p
	}
	layer1ClassifierMu.Lock()
	layer1SeedExcludedByEnv = m
	layer1ClassifierMu.Unlock()
}

func lookupLayer1SeedExcludedEnv(upperName string) (string, bool) {
	layer1ClassifierMu.RLock()
	p, ok := layer1SeedExcludedByEnv[upperName]
	layer1ClassifierMu.RUnlock()
	return p, ok
}

// isLayer1KeyForServerEnv reports whether a settings path must be excluded
// from SCION_SERVER_* loaders. Uses the registered opsettings classifier when
// available; otherwise fails closed by excluding every path not matching a
// known Layer-0 prefix.
func isLayer1KeyForServerEnv(path string) bool {
	if path == "" {
		return false
	}
	layer1ClassifierMu.RLock()
	fn := layer1Classifier
	layer1ClassifierMu.RUnlock()
	if fn != nil {
		return fn(path)
	}
	return !IsLayer0Key(path)
}

// Layer1EnvViolation is one SCION_SERVER_* (or legacy direct) environment
// variable that targets a Layer-1 operational setting.
type Layer1EnvViolation struct {
	Name     string // as set, e.g. SCION_SERVER_HUB_ADMIN_EMAILS (alias spelling kept)
	Path     string // settings path, e.g. server.hub.admin_emails; section name for direct vars
	SeedName string // canonical SCION_SEED_* name, "" when the key is not seedable
	Hint     string // extra remediation (admin promote, Web UI path)
}

type layer1DirectEnvSpec struct {
	Section string
	Hint    string
}

// layer1DirectServerEnv lists directly-read SCION_SERVER_* variables that
// overlap DB-only Layer-1 sections (KoanfPaths: nil) and have no seed form.
var layer1DirectServerEnv = map[string]layer1DirectEnvSpec{
	"SCION_SERVER_ADMIN_MODE":          {Section: "maintenance", Hint: "Admin → Maintenance"},
	"SCION_SERVER_MAINTENANCE_MESSAGE": {Section: "maintenance", Hint: "Admin → Maintenance"},
}

// layer1ViolationHint returns an extra remediation hint for specific Layer-1
// settings paths, or "" when none applies.
func layer1ViolationHint(path string) string {
	switch path {
	case "server.hub.admin_emails":
		return "locked out? run `scion admin promote --email <you>`"
	case "server.auth.authorized_domains":
		return "note: a value saved in the Web UI now takes effect"
	default:
		return ""
	}
}

// classifyLayer1ServerEnv resolves a single SCION_SERVER_* variable name (as
// set in environ) and reports whether it targets a Layer-1 operational setting.
// When isLayer1 is nil, falls back to isLayer1KeyForServerEnv (fail-closed).
// When isSeedable is nil, seedability defaults to true for non-direct keys.
func classifyLayer1ServerEnv(name string, isLayer1, isSeedable func(string) bool) (Layer1EnvViolation, bool) {
	up := strings.ToUpper(name)
	if !strings.HasPrefix(up, serverEnvPrefix) {
		return Layer1EnvViolation{}, false
	}
	checkLayer1 := isLayer1
	if checkLayer1 == nil {
		checkLayer1 = isLayer1KeyForServerEnv
	}
	checkSeedable := func(path string) bool {
		if isSeedable == nil {
			return true
		}
		return isSeedable(path)
	}

	// 1. Legacy direct env vars overlapping DB-only Layer-1 sections.
	if spec, ok := layer1DirectServerEnv[up]; ok {
		return Layer1EnvViolation{
			Name: name,
			Path: spec.Section,
			Hint: spec.Hint,
		}, true
	}

	// 2. Inert names that target a Layer-1 key (e.g. SCION_SERVER_HUB_PUBLICURL).
	if path, ok := inertLayer1ServerEnvPaths[up]; ok {
		if checkLayer1(path) {
			seedName := ""
			if checkSeedable(path) {
				if e, _, ok := lookupServerEnv(canonicalServerEnvForPath(path)); ok {
					seedName = seedEnvNameFor(e, e.Canonical)
				}
			}
			return Layer1EnvViolation{
				Name:     name,
				Path:     path,
				SeedName: seedName,
				Hint:     layer1ViolationHint(path),
			}, true
		}
		return Layer1EnvViolation{}, false
	}

	// 2b. Seed-excluded Layer-1 keys (not in settings-v1.schema.json, e.g.
	// telemetry.enforced, telemetry.analytics_export.*).
	if path, ok := lookupLayer1SeedExcludedEnv(up); ok && checkLayer1(path) {
		seedName := ""
		if checkSeedable(path) {
			if strings.HasPrefix(path, "server.") {
				seedName = seedEnvPrefix + "SERVER_" + strings.TrimPrefix(up, serverEnvPrefix)
			} else {
				seedName = seedEnvPrefix + strings.TrimPrefix(up, serverEnvPrefix)
			}
		}
		return Layer1EnvViolation{
			Name:     name,
			Path:     path,
			SeedName: seedName,
			Hint:     layer1ViolationHint(path),
		}, true
	}

	// 3. Env mapping table (canonical and aliases).
	if e, _, ok := lookupServerEnv(up); ok {
		if !checkLayer1(e.Path) {
			return Layer1EnvViolation{}, false
		}
		seedName := ""
		if checkSeedable(e.Path) {
			seedName = seedEnvNameFor(e, e.Canonical)
		}
		return Layer1EnvViolation{
			Name:     name,
			Path:     e.Path,
			SeedName: seedName,
			Hint:     layer1ViolationHint(e.Path),
		}, true
	}

	// 4. Other direct Layer-0 env vars and system_one secret names are Layer-0.
	if directServerEnvNames[up] {
		return Layer1EnvViolation{}, false
	}
	rest := strings.TrimPrefix(up, serverEnvPrefix)
	if rest == "" {
		return Layer1EnvViolation{}, false
	}
	if _, ok := parseSystemOneSecretNamesEnvRest(rest); ok {
		return Layer1EnvViolation{}, false
	}
	if _, inert := knownInertServerEnvNames[up]; inert {
		return Layer1EnvViolation{}, false
	}

	// 5. Residue (e.g. profiles.<name>.*, runtimes.<name>.*, harness_configs.<name>.*,
	// or seed-excluded telemetry keys such as telemetry.enforced and
	// telemetry.analytics_export.*).
	segs := strings.Split(strings.ToLower(rest), "_")
	path := settingsEnvResidue(segs, true, true)
	if !checkLayer1(path) {
		// Also try matching against VersionedSettings struct tags so
		// multi-word seed-excluded keys (e.g. telemetry.analytics_export.batch_size)
		// resolve to their canonical koanf path.
		if p, ok := envSegmentsKoanfPath(reflect.TypeOf(VersionedSettings{}), segs); ok {
			candidate := strings.Join(p, ".")
			if checkLayer1(candidate) {
				path = candidate
			}
		}
	} else if p, ok := envSegmentsKoanfPath(reflect.TypeOf(VersionedSettings{}), segs); ok {
		// Prefer the exact struct koanf path when it also classifies as Layer-1
		// (e.g. telemetry.trajectory.allow_project_opt_out rather than dotted segments).
		candidate := strings.Join(p, ".")
		if checkLayer1(candidate) {
			path = candidate
		}
	}
	if !checkLayer1(path) {
		return Layer1EnvViolation{}, false
	}
	seedName := ""
	if checkSeedable(path) {
		if strings.HasPrefix(path, "server.") {
			seedName = seedEnvPrefix + "SERVER_" + rest
		} else {
			seedName = seedEnvPrefix + rest
		}
	}
	return Layer1EnvViolation{
		Name:     name,
		Path:     path,
		SeedName: seedName,
		Hint:     layer1ViolationHint(path),
	}, true
}

func canonicalServerEnvForPath(path string) string {
	if name, ok := ServerEnvKey(path); ok {
		return name
	}
	return ""
}

// isLayer1ServerEnvName reports whether a SCION_SERVER_* variable name targets
// a Layer-1 setting (and is therefore owned by Layer1ServerEnv rather than
// FindUnmatchedSettingsEnv).
func isLayer1ServerEnvName(name string, isLayer1 func(string) bool) bool {
	_, ok := classifyLayer1ServerEnv(name, isLayer1, nil)
	return ok
}

// Layer1ServerEnv returns every Layer-1 SCION_SERVER_* violation in environ
// (KEY=VALUE pairs, as from os.Environ), sorted by Name. Empty values are
// treated as unset.
//
// Resolution goes through layer1DirectServerEnv, serverEnvInertNames, the env
// mapping table (canonical and aliases), and residue (such as
// profiles.<name>.*, runtimes.<name>.*, harness_configs.<name>.*, and
// seed-excluded telemetry keys). isLayer1 is opsettings.IsLayer1Key;
// isSeedable is opsettings.IsSeedableKey (false for SeedExcludedKeys and
// KoanfPaths:nil sections).
func Layer1ServerEnv(environ []string, isLayer1, isSeedable func(string) bool) []Layer1EnvViolation {
	seen := make(map[string]bool)
	var out []Layer1EnvViolation
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		if value == "" || seen[name] {
			continue
		}
		seen[name] = true
		if v, ok := classifyLayer1ServerEnv(name, isLayer1, isSeedable); ok {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// FormatLayer1EnvError renders an actionable multi-line error describing every
// Layer-1 SCION_SERVER_* violation, including the exact SCION_SEED_*
// replacement for seedable keys, Web UI / Admin API guidance for non-seedable
// keys, and admin promote guidance for admin_emails. Returns nil if v is empty.
func FormatLayer1EnvError(v []Layer1EnvViolation) error {
	if len(v) == 0 {
		return nil
	}
	var b strings.Builder
	noun := "environment variables set"
	if len(v) == 1 {
		noun = "environment variable sets"
	}
	fmt.Fprintf(&b, "hub startup refused: %d %s Hub operational (Layer-1) settings, "+
		"which are managed in the settings database (Admin → Server Config) and cannot be set with SCION_SERVER_*:\n",
		len(v), noun)
	for _, item := range v {
		if item.SeedName != "" {
			fmt.Fprintf(&b, "  %s → rename to %s (initial value only)", item.Name, item.SeedName)
			if item.Hint != "" {
				fmt.Fprintf(&b, "; %s", item.Hint)
			}
			b.WriteByte('\n')
		} else {
			fmt.Fprintf(&b, "  %s → no seed equivalent; set it in the Web UI or Admin API", item.Name)
			if item.Hint != "" {
				fmt.Fprintf(&b, " (%s)", item.Hint)
			}
			b.WriteByte('\n')
		}
	}
	b.WriteString("See https://scion-ai.dev/reference/settings-precedence/")
	return fmt.Errorf("%s", b.String())
}
