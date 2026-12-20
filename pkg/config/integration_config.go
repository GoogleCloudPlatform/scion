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
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	yamlv3 "gopkg.in/yaml.v3"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

// Well-known secret keys for chat integration credentials stored via the secrets system.
const (
	// Telegram
	SecretTelegramBotToken   = "TELEGRAM_BOT_TOKEN"
	SecretTelegramWebhookKey = "TELEGRAM_WEBHOOK_SECRET"

	// Discord
	SecretDiscordBotToken  = "DISCORD_BOT_TOKEN"
	SecretDiscordPublicKey = "DISCORD_PUBLIC_KEY"

	// Slack
	SecretSlackBotToken      = "SLACK_BOT_TOKEN"
	SecretSlackAppToken      = "SLACK_APP_TOKEN"
	SecretSlackSigningSecret = "SLACK_SIGNING_SECRET"

	// Google Chat
	SecretGChatSigningKey = "GCHAT_SIGNING_KEY"

	// Teams
	SecretTeamsAppSecret = "TEAMS_APP_SECRET"

	// A2A Bridge
	SecretA2AAPIKey = "A2A_API_KEY"

	// GitHub App
	SecretGitHubAppPrivateKey    = "GITHUB_APP_PRIVATE_KEY"
	SecretGitHubAppWebhookSecret = "GITHUB_APP_WEBHOOK_SECRET"

	// Jira Cloud
	SecretJiraWebhookSecret         = "JIRA_WEBHOOK_SECRET"
	SecretJiraWebhookSecretPrevious = "JIRA_WEBHOOK_SECRET_PREVIOUS"
)

// IntegrationConfigProvider defines the interface for reading and writing
// per-integration configuration. Implementations handle only non-sensitive
// settings; secrets are managed separately via SecretBackend.
type IntegrationConfigProvider interface {
	// Load reads the integration configuration and returns its contents as a
	// flat key-value map suitable for merging into a plugin's Config map.
	Load(ctx context.Context) (map[string]string, error)

	// Save writes the given key-value map to the integration configuration store.
	Save(ctx context.Context, config map[string]string) error
}

// YAMLConfigProvider reads and writes per-integration YAML config files.
// The YAML file is a flat map[string]string at the top level.
type YAMLConfigProvider struct {
	path string
}

// NewYAMLConfigProvider creates a new YAMLConfigProvider for the given file path.
// If path is relative, it is resolved relative to the global scion config dir (~/.scion/).
func NewYAMLConfigProvider(path string) (*YAMLConfigProvider, error) {
	if path == "" {
		return nil, fmt.Errorf("config file path is required")
	}

	resolved := path
	if strings.HasPrefix(resolved, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home dir: %w", err)
		}
		resolved = filepath.Join(home, resolved[2:])
	}
	if !filepath.IsAbs(resolved) {
		globalDir, err := GetGlobalDir()
		if err != nil {
			return nil, fmt.Errorf("resolve config dir: %w", err)
		}
		resolved = filepath.Join(globalDir, resolved)
	}

	return &YAMLConfigProvider{path: resolved}, nil
}

// Path returns the resolved absolute path to the config file.
func (p *YAMLConfigProvider) Path() string {
	return p.path
}

// Load reads the YAML config file and returns its contents as a flat key-value map.
// Returns an empty map (not an error) if the file does not exist.
// The context parameter is accepted for interface compliance but unused by
// the file-based provider.
func (p *YAMLConfigProvider) Load(_ context.Context) (map[string]string, error) {
	data, err := os.ReadFile(p.path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]string), nil
		}
		return nil, fmt.Errorf("read config file %s: %w", p.path, err)
	}

	var raw map[string]interface{}
	if err := unmarshalSettingsYAML(data, &raw); err != nil {
		return nil, fmt.Errorf("parse config file %s: %w", p.path, err)
	}

	result := make(map[string]string, len(raw))
	for k, v := range raw {
		result[k] = fmt.Sprintf("%v", v)
	}
	return result, nil
}

// Save writes the given key-value map to the YAML config file.
// The parent directory is created if it does not exist.
// The context parameter is accepted for interface compliance but unused by
// the file-based provider.
func (p *YAMLConfigProvider) Save(_ context.Context, config map[string]string) error {
	data, err := yamlv3.Marshal(config)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	return writePrivateConfigFile(p.path, data)
}

// writePrivateConfigFile writes data to path as a private file in a
// privatefs Tree anchored at path's directory, whose missing components
// are created private (mode 0700; on Windows an owner-only ACL). On unix
// the file is written in place with mode 0600, as before; on Windows it is
// replaced atomically with the owner-only ACL, so a too-open file is
// repaired.
func writePrivateConfigFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return fmt.Errorf("create config dir %s: %w", dir, err)
	}
	defer func() { _ = tree.Close() }()
	return tree.WriteFile(filepath.Base(path), data, privatefs.Private)
}

// IntegrationSecretMapping maps a secret backend key to the config key that a
// plugin's Configure() method expects.
type IntegrationSecretMapping struct {
	SecretKey string
	ConfigKey string
}

// PluginSecretKeyMap maps plugin names to their well-known secret keys and the
// corresponding plugin config keys.
var PluginSecretKeyMap = map[string][]IntegrationSecretMapping{
	"telegram": {
		{SecretTelegramBotToken, "bot_token"},
		{SecretTelegramWebhookKey, "webhook_secret"},
	},
	"discord": {
		{SecretDiscordBotToken, "bot_token"},
		{SecretDiscordPublicKey, "public_key"},
	},
	"slack": {
		{SecretSlackBotToken, "bot_token"},
		{SecretSlackAppToken, "app_token"},
		{SecretSlackSigningSecret, "signing_secret"},
	},
	"chat-app": {
		{SecretGChatSigningKey, "signing_key"},
	},
	"teams": {
		{SecretTeamsAppSecret, "app_secret"},
	},
	"a2a-bridge": {
		{SecretA2AAPIKey, "api_key"},
	},
}

// wiringKeys are config keys that always come from settings.yaml inline config,
// never from the per-plugin YAML file.
var wiringKeys = map[string]bool{
	"mode":            true,
	"path":            true,
	"address":         true,
	"tls_cert_file":   true,
	"tls_key_file":    true,
	"tls_ca_file":     true,
	"tls_skip_verify": true,
	"config_file":     true,
}

// secretConfigKeys collects all config-level key names that map to secret
// backend entries (e.g. "bot_token", "signing_key"). Built once from
// PluginSecretKeyMap.
var secretConfigKeys map[string]bool

func init() {
	secretConfigKeys = make(map[string]bool)
	for _, mappings := range PluginSecretKeyMap {
		for _, m := range mappings {
			secretConfigKeys[m.ConfigKey] = true
		}
	}
}

// IsSecretConfigKey reports whether key is a plugin config key that maps to a
// secret backend entry (e.g. "bot_token", "signing_secret").
func IsSecretConfigKey(key string) bool {
	return secretConfigKeys[key]
}

// HubProducerSecretKeys returns the sorted, deduplicated set of Hub-scoped
// secret keys written by Hub internal producers (chat integrations, GitHub App,
// and plugin secret auto-migration). Built from PluginSecretKeyMap and the
// integration secret constants so any newly registered plugin secret key is
// included automatically.
func HubProducerSecretKeys() []string {
	seen := map[string]struct{}{
		SecretGitHubAppPrivateKey:    {},
		SecretGitHubAppWebhookSecret: {},
	}
	for _, mappings := range PluginSecretKeyMap {
		for _, m := range mappings {
			if m.SecretKey != "" {
				seen[m.SecretKey] = struct{}{}
			}
		}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// backendSecretKeys lists the well-known secret backend key names
// (TELEGRAM_BOT_TOKEN, etc.) for stripping from config maps.
var backendSecretKeys = []string{
	SecretTelegramBotToken, SecretTelegramWebhookKey,
	SecretDiscordBotToken, SecretDiscordPublicKey,
	SecretSlackBotToken, SecretSlackAppToken, SecretSlackSigningSecret,
	SecretGChatSigningKey,
	SecretTeamsAppSecret,
	SecretA2AAPIKey,
}

// stripSecretKeysInPlace removes credential entries from a plugin config map,
// covering both secret config keys ("bot_token") and backend secret key names
// ("TELEGRAM_BOT_TOKEN"), so that the secret backend stays authoritative.
// The map is modified in place; the removed key names are returned sorted.
// Callers holding a map they do not own must pass a copy.
func stripSecretKeysInPlace(cfg map[string]string) []string {
	var stripped []string
	for k := range cfg {
		if secretConfigKeys[k] {
			stripped = append(stripped, k)
			delete(cfg, k)
		}
	}
	for _, sk := range backendSecretKeys {
		for _, k := range []string{sk, strings.ToLower(sk)} {
			if _, ok := cfg[k]; ok {
				stripped = append(stripped, k)
				delete(cfg, k)
			}
		}
	}
	slices.Sort(stripped)
	return stripped
}

// warnedFileSecrets records which (config file, stripped keys) combinations have
// already been warned about. ResolvePluginConfig runs on request-serving paths,
// so warning on every call would let a client drive unbounded log volume.
var warnedFileSecrets sync.Map

// warnStrippedFileSecretsOnce logs the stripped-secret warning the first time a
// given config file yields a given set of stripped keys. A later edit that
// introduces a different secret key warns again. resolvedPath must be the
// provider's resolved path, so that tilde and relative spellings of one file
// share a dedup key and log an unambiguous location.
func warnStrippedFileSecretsOnce(resolvedPath string, stripped []string) {
	key := resolvedPath + "\x00" + strings.Join(stripped, ",")
	if _, seen := warnedFileSecrets.LoadOrStore(key, struct{}{}); seen {
		return
	}
	// Startup migration copies these into the secret backend, which is
	// authoritative — the stale file copy is what needs removing.
	slog.Warn("secret keys in plugin config file are ignored — the secret backend is authoritative; remove them from the config file",
		"keys", stripped, "config_file", resolvedPath)
}

// ResolvePluginConfig builds the config map for a plugin with consistent precedence.
// If configFile is set, the file is the source of truth for non-wiring keys.
// Inline config is only used for wiring keys or as fallback when no config_file exists.
// Secret config keys (bot_token, signing_key, etc.) are always stripped from both
// inline and file config so that the secret backend takes precedence.
func ResolvePluginConfig(configFile string, inlineConfig map[string]string) (map[string]string, error) {
	// Build a clean copy of inline config with secret keys stripped; the
	// caller's map must not be mutated.
	cleanedInline := make(map[string]string, len(inlineConfig))
	for k, v := range inlineConfig {
		cleanedInline[k] = v
	}
	stripSecretKeysInPlace(cleanedInline)

	if configFile == "" {
		return cleanedInline, nil
	}

	provider, err := NewYAMLConfigProvider(configFile)
	if err != nil {
		return nil, err
	}

	fileConfig, err := provider.Load(context.Background())
	if err != nil {
		return nil, err
	}

	// Strip secret keys from file config (same treatment as inline config).
	// Warn so that a credential disappearing from the resolved config is
	// traceable to the strip rather than surfacing as "bot_token is required".
	if stripped := stripSecretKeysInPlace(fileConfig); len(stripped) > 0 {
		// provider.Path() is the resolved path — tilde and relative forms of the
		// same file must not warn twice or log an ambiguous location.
		warnStrippedFileSecretsOnce(provider.Path(), stripped)
	}

	// File is the base for non-wiring keys.
	merged := make(map[string]string, len(fileConfig)+len(cleanedInline))
	for k, v := range fileConfig {
		merged[k] = v
	}

	// Add only wiring keys from inline; log a deprecation warning for
	// any non-wiring keys that would be silently ignored.
	var deprecated []string
	for k, v := range cleanedInline {
		if wiringKeys[k] {
			merged[k] = v
		} else if v != "" {
			deprecated = append(deprecated, k)
		}
	}
	if len(deprecated) > 0 {
		// Resolved path, matching the stripped-secret warning above — two lines
		// about one file should not show two different config_file values.
		slog.Warn("inline config keys ignored because config_file is set — move them to the config file",
			"keys", deprecated, "config_file", provider.Path())
	}

	return merged, nil
}

// SelfManagedPluginEntry holds the parameters for registering a self-managed
// broker plugin in settings.yaml.
type SelfManagedPluginEntry struct {
	Name       string // plugin name (settings.yaml key)
	Address    string // RPC address, e.g. "localhost:9090"
	ConfigFile string // path to the Hub-side admin config file
}

// AddSelfManagedPluginWithBrokerType adds a self-managed broker plugin entry
// (mode, address and config_file) to the global settings.yaml and adds the
// plugin to the message broker types, in a single read-modify-write cycle.
func AddSelfManagedPluginWithBrokerType(entry SelfManagedPluginEntry) error {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return fmt.Errorf("resolve global dir: %w", err)
	}

	settingsPath := filepath.Join(globalDir, "settings.yaml")

	// Held from the read to the write (see LockSettingsDir).
	lock, err := LockSettingsDir(globalDir)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	var raw map[string]interface{}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("read settings file: %w", err)
		}
		raw = make(map[string]interface{})
	} else {
		if err := unmarshalSettingsYAML(data, &raw); err != nil {
			return fmt.Errorf("parse settings file: %w", err)
		}
		if raw == nil {
			raw = make(map[string]interface{})
		}
	}

	server, _ := raw["server"].(map[string]interface{})
	if server == nil {
		server = make(map[string]interface{})
		raw["server"] = server
	}

	// --- Plugin entry ---
	plugins, _ := server["plugins"].(map[string]interface{})
	if plugins == nil {
		plugins = make(map[string]interface{})
		server["plugins"] = plugins
	}

	broker, _ := plugins["broker"].(map[string]interface{})
	if broker == nil {
		broker = make(map[string]interface{})
		plugins["broker"] = broker
	}

	broker[entry.Name] = map[string]interface{}{
		"self_managed": true,
		"mode":         "self-managed",
		"address":      entry.Address,
		"config_file":  entry.ConfigFile,
	}

	// --- Message broker types ---
	mb, _ := server["message_broker"].(map[string]interface{})
	if mb == nil {
		mb = make(map[string]interface{})
		server["message_broker"] = mb
	}

	mb["enabled"] = true

	var types []string
	if existing, ok := mb["types"]; ok {
		if arr, ok := existing.([]interface{}); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok {
					types = append(types, s)
				}
			}
		}
	}

	hasPlugin := false
	for _, t := range types {
		if t == entry.Name {
			hasPlugin = true
			break
		}
	}
	if !hasPlugin {
		types = append(types, entry.Name)
	}

	iface := make([]interface{}, len(types))
	for i, t := range types {
		iface[i] = t
	}
	mb["types"] = iface

	out, err := yamlv3.Marshal(raw)
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}

	return writeSettingsFileAtomic(lock, settingsPath, out)
}

// AddPluginToSettings adds a broker plugin entry to the global settings.yaml.
func AddPluginToSettings(pluginName, configFilePath string) error {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return fmt.Errorf("resolve global dir: %w", err)
	}

	settingsPath := filepath.Join(globalDir, "settings.yaml")

	// Held from the read to the write (see LockSettingsDir).
	lock, err := LockSettingsDir(globalDir)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	var raw map[string]interface{}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("read settings file: %w", err)
		}
		raw = make(map[string]interface{})
	} else {
		if err := unmarshalSettingsYAML(data, &raw); err != nil {
			return fmt.Errorf("parse settings file: %w", err)
		}
		if raw == nil {
			raw = make(map[string]interface{})
		}
	}

	server, _ := raw["server"].(map[string]interface{})
	if server == nil {
		server = make(map[string]interface{})
		raw["server"] = server
	}

	plugins, _ := server["plugins"].(map[string]interface{})
	if plugins == nil {
		plugins = make(map[string]interface{})
		server["plugins"] = plugins
	}

	broker, _ := plugins["broker"].(map[string]interface{})
	if broker == nil {
		broker = make(map[string]interface{})
		plugins["broker"] = broker
	}

	broker[pluginName] = map[string]interface{}{
		"config_file": configFilePath,
	}

	out, err := yamlv3.Marshal(raw)
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}

	return writeSettingsFileAtomic(lock, settingsPath, out)
}

// SetPluginDisabled updates the disabled flag on a broker plugin entry in the
// global settings.yaml, preserving all other fields on the entry (config_file,
// path, self_managed, mode, address, surface, config, etc.). When disabled is
// false, the disabled key is removed so the YAML stays clean.
func SetPluginDisabled(pluginName string, disabled bool) error {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return fmt.Errorf("resolve global dir: %w", err)
	}

	settingsPath := filepath.Join(globalDir, "settings.yaml")

	// Held from the read to the write (see LockSettingsDir).
	lock, err := LockSettingsDir(globalDir)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	var raw map[string]interface{}
	data, err := readSettingsFileSafe(globalDir, settingsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("read settings file: %w", err)
		}
		raw = make(map[string]interface{})
	} else {
		if err := unmarshalSettingsYAML(data, &raw); err != nil {
			return fmt.Errorf("parse settings file: %w", err)
		}
		if raw == nil {
			raw = make(map[string]interface{})
		}
	}

	server, _ := raw["server"].(map[string]interface{})
	if server == nil {
		server = make(map[string]interface{})
		raw["server"] = server
	}

	plugins, _ := server["plugins"].(map[string]interface{})
	if plugins == nil {
		plugins = make(map[string]interface{})
		server["plugins"] = plugins
	}

	broker, _ := plugins["broker"].(map[string]interface{})
	if broker == nil {
		broker = make(map[string]interface{})
		plugins["broker"] = broker
	}

	entry, _ := broker[pluginName].(map[string]interface{})
	if entry == nil {
		entry = make(map[string]interface{})
		broker[pluginName] = entry
	}

	if disabled {
		entry["disabled"] = true
	} else {
		delete(entry, "disabled")
	}

	out, err := yamlv3.Marshal(raw)
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}

	return writeSettingsFileAtomic(lock, settingsPath, out)
}

// AddPluginToMessageBrokerTypes appends pluginName to
// server.message_broker.types in the global settings.yaml if it is not already
// present. It also ensures that message_broker.enabled is true. It holds the
// settings lock (LockSettingsDir) from its read to its write.
func AddPluginToMessageBrokerTypes(pluginName string) error {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return fmt.Errorf("resolve global dir: %w", err)
	}

	settingsPath := filepath.Join(globalDir, "settings.yaml")

	// Held from the read to the write (see LockSettingsDir).
	lock, err := LockSettingsDir(globalDir)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	var raw map[string]interface{}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("read settings file: %w", err)
		}
		raw = make(map[string]interface{})
	} else {
		if err := unmarshalSettingsYAML(data, &raw); err != nil {
			return fmt.Errorf("parse settings file: %w", err)
		}
		if raw == nil {
			raw = make(map[string]interface{})
		}
	}

	server, _ := raw["server"].(map[string]interface{})
	if server == nil {
		server = make(map[string]interface{})
		raw["server"] = server
	}

	mb, _ := server["message_broker"].(map[string]interface{})
	if mb == nil {
		mb = make(map[string]interface{})
		server["message_broker"] = mb
	}

	// Read existing enabled state.
	enabled, _ := mb["enabled"].(bool)

	// Read existing types list.
	var types []string
	if existing, ok := mb["types"]; ok {
		if arr, ok := existing.([]interface{}); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok {
					types = append(types, s)
				}
			}
		}
	}

	// Check if the plugin is already present.
	hasPlugin := false
	for _, t := range types {
		if t == pluginName {
			hasPlugin = true
			break
		}
	}

	// If already enabled and the plugin is present, nothing to do.
	if enabled && hasPlugin {
		return nil
	}

	mb["enabled"] = true
	if !hasPlugin {
		types = append(types, pluginName)
	}

	// Convert back to []interface{} for YAML marshalling.
	iface := make([]interface{}, len(types))
	for i, t := range types {
		iface[i] = t
	}
	mb["types"] = iface

	out, err := yamlv3.Marshal(raw)
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}

	return writeSettingsFileAtomic(lock, settingsPath, out)
}

// RemovePluginFromSettings removes server.plugins.broker.<pluginName> and
// strips pluginName from server.message_broker.types in the global
// settings.yaml in a single locked read-modify-write cycle. It is idempotent:
// if settings.yaml does not exist or does not reference pluginName, it returns
// nil without modifying disk.
func RemovePluginFromSettings(pluginName string) error {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return fmt.Errorf("resolve global dir: %w", err)
	}

	settingsPath := filepath.Join(globalDir, "settings.yaml")

	lock, err := LockSettingsDir(globalDir)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	data, err := readSettingsFileSafe(globalDir, settingsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read settings file: %w", err)
	}

	var raw map[string]interface{}
	if err := unmarshalSettingsYAML(data, &raw); err != nil {
		return fmt.Errorf("parse settings file: %w", err)
	}
	if raw == nil {
		return nil
	}

	server, _ := raw["server"].(map[string]interface{})
	if server == nil {
		return nil
	}

	changed := false

	if plugins, _ := server["plugins"].(map[string]interface{}); plugins != nil {
		if broker, _ := plugins["broker"].(map[string]interface{}); broker != nil {
			if _, exists := broker[pluginName]; exists {
				delete(broker, pluginName)
				changed = true
			}
		}
	}

	if mb, _ := server["message_broker"].(map[string]interface{}); mb != nil {
		if existing, ok := mb["types"]; ok {
			if arr, ok := existing.([]interface{}); ok {
				filtered := make([]interface{}, 0, len(arr))
				for _, v := range arr {
					if s, ok := v.(string); ok && s == pluginName {
						changed = true
						continue
					}
					filtered = append(filtered, v)
				}
				if changed {
					mb["types"] = filtered
				}
			}
		}
	}

	if !changed {
		return nil
	}

	out, err := yamlv3.Marshal(raw)
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}

	return writeSettingsFileAtomic(lock, settingsPath, out)
}

// CreatePluginConfigFile creates an empty config file for a newly installed
// plugin. Plugin defaults live in each plugin itself and are not written into
// the stored config file at install time.
func CreatePluginConfigFile(pluginName, configFilePath string) error {
	resolved := configFilePath
	if strings.HasPrefix(resolved, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("resolve home dir: %w", err)
		}
		resolved = filepath.Join(home, resolved[2:])
	}

	// Write only a header comment: secret keys are managed via the secrets
	// backend, and non-secret defaults come from the plugin itself so stored
	// configs only record explicit operator overrides.
	content := "# Scion plugin configuration for " + pluginName + "\n"

	return writePrivateConfigFile(resolved, []byte(content))
}

// LoadPluginConfigFile reads a standalone YAML config file for a plugin and
// returns its contents merged with any existing inline config. The inline
// config takes precedence (allows overrides). Secret keys are excluded from
// the file-based config to prevent accidental leakage.
func LoadPluginConfigFile(configFile string, inlineConfig map[string]string) (map[string]string, error) {
	if configFile == "" {
		return inlineConfig, nil
	}

	provider, err := NewYAMLConfigProvider(configFile)
	if err != nil {
		return nil, err
	}

	fileConfig, err := provider.Load(context.Background())
	if err != nil {
		return nil, err
	}

	// Filter out secret keys from file-based config
	for _, secretKey := range []string{
		SecretTelegramBotToken, SecretTelegramWebhookKey,
		SecretDiscordBotToken, SecretDiscordPublicKey,
		SecretSlackBotToken, SecretSlackAppToken, SecretSlackSigningSecret,
		SecretGChatSigningKey,
		SecretTeamsAppSecret,
	} {
		delete(fileConfig, strings.ToLower(secretKey))
		delete(fileConfig, secretKey)
	}

	// Merge: file config is the base, inline config overrides
	merged := make(map[string]string, len(fileConfig)+len(inlineConfig))
	for k, v := range fileConfig {
		merged[k] = v
	}
	for k, v := range inlineConfig {
		merged[k] = v
	}

	return merged, nil
}
