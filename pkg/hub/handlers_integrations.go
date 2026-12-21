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
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/pgprovider"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/chatlinkcode"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/integrationupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/secretmigration"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

// reconfigureRuntimeKeys lists keys that are injected at runtime/wiring time
// and must be carried over during reconfigure (they are not in config files).
var pluginBrokerNS = uuid.MustParse("5c104390-a1d0-5e9a-9b1e-5c104390a1d0")

// hubKeys lists every hub wiring key that getPluginHubCreds supplies,
// including the transport settings (transport_mode, transport_audience).
// It has two uses: resolveIntegrationMergedConfig keeps these keys out of
// the cached-config carry-over (the live hub values override them), and
// filterSensitiveConfig omits them from integration settings responses.
var hubKeys = map[string]bool{
	"hub_url": true, "public_url": true, "broker_id": true, "hmac_key": true,
	"plugin_name": true, "project_slug_map": true,
	"transport_mode": true, "transport_audience": true,
	"database_driver": true, "database_url": true, "database_max_open_conns": true,
	plugin.ConfigKeyHubInboundConversation: true,
}

var reconfigureRuntimeKeys = map[string]bool{
	"config_file":                          true,
	"hub_url":                              true,
	"public_url":                           true,
	"hmac_key":                             true,
	"broker_id":                            true,
	"plugin_name":                          true,
	"project_slug_map":                     true,
	"database_url":                         true,
	"database_driver":                      true,
	"database_max_open_conns":              true,
	plugin.ConfigKeyHubInboundConversation: true,
	"bot_id":                               true,
	"mode":                                 true,
	"path":                                 true,
	"address":                              true,
	"tls_cert_file":                        true,
	"tls_key_file":                         true,
	"tls_ca_file":                          true,
	"tls_skip_verify":                      true,
}

// IntegrationManager is the narrow interface satisfied by *plugin.Manager.
// It lets the hub query and control broker plugins without importing the
// plugin package directly.
type IntegrationManager interface {
	ListPlugins() []string
	HasPlugin(pluginType, name string) bool
	GetPluginConfig(pluginType, name string) map[string]string
	GetPluginConfigFile(pluginType, name string) string
	GetPluginSurface(pluginType, name string) string
	IsSelfManaged(pluginType, name string) bool
	GetDeploymentMode(pluginType, name string) plugin.DeploymentMode
	ConfigureBroker(name string, extra map[string]string) error
	ReplaceBrokerConfig(name string, cfg map[string]string) error
	RestartBrokerPlugin(name string, cfg map[string]string) error
	Reconnect(pluginType, name string) error
	BrokerHealthCheck(name string) (status, message string, details map[string]string, err error)
	BrokerInfo(name string) (version, channelID string, capabilities []string, err error)
	UpdatePlugin(name string, repoPath string) (plugin.UpdateResult, error)
	InstallPlugin(name, repoPath, pluginsDir, configFile string) error
	LoadOne(pluginType, name string, entry plugin.PluginEntry, pluginsDir string) error
	UnloadPlugin(pluginType, name string) error
	GetBroker(name string) (eventbus.EventBus, error)
	GetGRPCBrokerAdapter(name string) plugin.GRPCBrokerClient
}

// --- Response types ---

// IntegrationSummary is the response element for the list endpoint.
type IntegrationSummary struct {
	Name           string             `json:"name"`
	Platform       string             `json:"platform"`
	SelfManaged    bool               `json:"self_managed"`
	DeploymentMode string             `json:"deployment_mode"`
	Disabled       bool               `json:"disabled,omitempty"`
	HasSecrets     map[string]bool    `json:"has_secrets"`
	Status         *IntegrationStatus `json:"status,omitempty"`
}

// IntegrationDetail is the response for the single-integration GET endpoint.
type IntegrationDetail struct {
	Name           string             `json:"name"`
	Platform       string             `json:"platform"`
	SelfManaged    bool               `json:"self_managed"`
	DeploymentMode string             `json:"deployment_mode"`
	Disabled       bool               `json:"disabled,omitempty"`
	Settings       map[string]string  `json:"settings"`
	HasSecrets     map[string]bool    `json:"has_secrets"`
	Status         *IntegrationStatus `json:"status,omitempty"`
}

// IntegrationStatus holds runtime status information from a broker plugin.
type IntegrationStatus struct {
	Connected       bool              `json:"connected"`
	Version         string            `json:"version,omitempty"`
	MinScionVersion string            `json:"min_scion_version,omitempty"`
	ChannelID       string            `json:"channel_id,omitempty"`
	Capabilities    []string          `json:"capabilities,omitempty"`
	Health          string            `json:"health,omitempty"`
	Message         string            `json:"message,omitempty"`
	Details         map[string]string `json:"details,omitempty"`
}

// IntegrationConfigUpdateRequest is the request body for the PUT config endpoint.
//
// Settings is merged key by key into the stored config: a key the body
// omits keeps its stored value, a key with a string value (including "")
// replaces it, and a key sent as JSON null is deleted from the stored
// config, so the plugin's own default applies again (ptone/scion#3913).
type IntegrationConfigUpdateRequest struct {
	Settings map[string]*string `json:"settings"`
	Secrets  map[string]string  `json:"secrets"`
}

// AvailableIntegration represents a plugin that could be installed.
type AvailableIntegration struct {
	Name        string `json:"name"`
	Platform    string `json:"platform"`
	Description string `json:"description,omitempty"`
}

// IntegrationUpdateResponse is returned by POST update for HA integrations (202)
// and by GET update/{id}.
type IntegrationUpdateResponse struct {
	ID          string `json:"id"`
	Integration string `json:"integration"`
	State       string `json:"state"`
	Detail      string `json:"detail,omitempty"`
	NewVersion  string `json:"new_version,omitempty"`
	RequestedBy string `json:"requested_by,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// KnownPlugin describes a plugin that can be discovered for installation.
// The catalog replaces the former knownPlugins string list so that per-plugin
// metadata (binary name, source directory, self-managed flag) is explicit
// rather than derived from naming conventions.
type KnownPlugin struct {
	Name        string // settings.yaml key: "a2a-bridge"
	Platform    string // platform identifier: "a2a"
	BinaryName  string // binary name, default "scion-plugin-<name>"
	SourceDir   string // source directory, default "extras/scion-<name>"
	SelfManaged bool   // true = register+instruct, never build/launch
	Description string // human-readable description for the available-integrations list
}

var knownPluginCatalog = []KnownPlugin{
	{Name: "telegram", Platform: "telegram", BinaryName: "scion-plugin-telegram", SourceDir: "extras/scion-telegram", Description: "Chat integration — built and managed by the Hub"},
	{Name: "discord", Platform: "discord", BinaryName: "scion-plugin-discord", SourceDir: "extras/scion-discord", Description: "Chat integration — built and managed by the Hub"},
	{Name: "slack", Platform: "slack", BinaryName: "scion-plugin-slack", SourceDir: "extras/scion-slack", Description: "Chat integration — built and managed by the Hub"},
	{Name: "a2a-bridge", Platform: "a2a", BinaryName: "scion-a2a-bridge", SourceDir: "extras/scion-a2a-bridge", SelfManaged: true, Description: "External service — installed separately, managed via admin UI"},
	{Name: "chat-app", Platform: "gchat", BinaryName: "scion-chat-app", SourceDir: "extras/scion-chat-app", SelfManaged: true, Description: "Google Chat integration — installed separately, managed via admin UI"},
	{Name: "teams", Platform: "teams", BinaryName: "scion-plugin-teams", SourceDir: "extras/scion-teams", Description: "Chat integration — built and managed by the Hub"},
}

var knownPluginSet = func() map[string]bool {
	s := make(map[string]bool, len(knownPluginCatalog))
	for _, p := range knownPluginCatalog {
		s[p.Name] = true
	}
	return s
}()

// lookupKnownPlugin returns the catalog entry for the named plugin, or nil.
func lookupKnownPlugin(name string) *KnownPlugin {
	for i := range knownPluginCatalog {
		if knownPluginCatalog[i].Name == name {
			return &knownPluginCatalog[i]
		}
	}
	return nil
}

// pluginBuildMu guards concurrent build operations per plugin name.
var pluginBuildMu sync.Map

// integrationLifecycleMu serializes runtime lifecycle operations (disable,
// enable, restart, config update) per integration name so settings.yaml,
// pluginManager state, and FanOutEventBus spokes stay consistent.
var integrationLifecycleMu sync.Map

func lockIntegrationLifecycle(name string) func() {
	mu, _ := integrationLifecycleMu.LoadOrStore(name, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// --- Route dispatchers ---

// handleAdminIntegrations dispatches GET /api/v1/admin/integrations.
// Authorization: route guard checks hub.integrations.read for GET.
func (s *Server) handleAdminIntegrations(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleListIntegrations(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet)
	}
}

// handleAdminIntegrationByName dispatches requests under
// /api/v1/admin/integrations/{name}[/config|/restart|/disable|/enable|/health|/update|/install].
// Authorization: route guard checks hub.integrations.read for every method.
// Write operations (PUT/POST/DELETE) require hub.integrations.update via
// inline Decide. Install and starting an update build and install code on
// the hub host, so they also require an interactive session
// (HOST_OPERATIONS) before any permission check.
func (s *Server) handleAdminIntegrationByName(w http.ResponseWriter, r *http.Request) {
	// Parse: /api/v1/admin/integrations/{name}[/{action}[/{sub}]]
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/integrations/")
	path = strings.TrimSuffix(path, "/")
	parts := strings.SplitN(path, "/", 3)
	name := parts[0]

	action := ""
	if len(parts) >= 2 {
		action = parts[1]
	}
	actionSub := ""
	if len(parts) >= 3 {
		actionSub = parts[2]
	}

	// Inline authorization for write operations — the route guard only
	// checks the read permission. Writes need hub.integrations.update.
	// Install, starting an update, and deleting/unregistering an integration
	// modify host files or hub-scoped credentials/secrets, so they also
	// require an interactive session (HOST_OPERATIONS).
	switch r.Method {
	case http.MethodPut, http.MethodPost, http.MethodDelete:
		if action == "install" || action == "update" || (action == "" && r.Method == http.MethodDelete) {
			if _, ok := s.requireSessionCredentialFor(w, r.Context(), authzop.ReasonHostOperations); !ok {
				return
			}
		}
		if _, ok := s.requireWritePermission(w, r, "hub.integrations.update"); !ok {
			return
		}
	}

	if name == "" {
		NotFound(w, "integration")
		return
	}

	// Special-case: "available" as a name with no action is the available-integrations list.
	if name == "available" && action == "" {
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleListAvailableIntegrations(w, r)
		return
	}

	switch action {
	case "":
		switch r.Method {
		case http.MethodGet:
			s.handleGetIntegration(w, r, name)
		case http.MethodDelete:
			handleDeleteIntegration(s, w, r, name)
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodDelete)
		}
	case "config":
		if r.Method != http.MethodPut {
			MethodNotAllowed(w, http.MethodPut)
			return
		}
		s.handleUpdateIntegrationConfig(w, r, name)
	case "restart":
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleRestartIntegration(w, r, name)
	case "disable":
		if actionSub != "" {
			NotFound(w, "integration endpoint")
			return
		}
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		handleDisableIntegration(s, w, r, name)
	case "enable":
		if actionSub != "" {
			NotFound(w, "integration endpoint")
			return
		}
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		handleEnableIntegration(s, w, r, name)
	case "health":
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleIntegrationHealth(w, r, name)
	case "update":
		// .../update/{id} is the status lookup and accepts only GET; only a
		// POST to the bare .../update starts an update (ptone/scion#2422).
		if actionSub != "" {
			if r.Method != http.MethodGet {
				MethodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleGetUpdateStatus(w, r, name, actionSub)
			return
		}
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleUpdateIntegration(w, r, name)
	case "install":
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleInstallIntegration(w, r, name)
	default:
		NotFound(w, "integration endpoint")
	}
}

// --- Handlers ---

func (s *Server) handleListIntegrations(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	if mgr == nil {
		writeJSON(w, http.StatusOK, []IntegrationSummary{})
		return
	}

	plugins := mgr.ListPlugins()
	summaries := make([]IntegrationSummary, 0, len(plugins))
	seen := make(map[string]bool, len(plugins))
	for _, key := range plugins {
		name := pluginNameFromKey(key)
		if name == "" {
			continue
		}
		seen[name] = true

		summary := IntegrationSummary{
			Name:           name,
			Platform:       resolvePlatform(name),
			SelfManaged:    mgr.IsSelfManaged("broker", name),
			DeploymentMode: string(mgr.GetDeploymentMode("broker", name)),
			HasSecrets:     s.checkIntegrationSecrets(r.Context(), name),
			Status:         getIntegrationStatus(mgr, name),
		}
		summaries = append(summaries, summary)
	}

	// Union-merge installed-but-unloaded plugins from settings.yaml
	// (either disabled by an admin, or freshly installed where LoadOne
	// failed because required fields like bot_token were missing).
	globalDir, err := config.GetGlobalDir()
	if err == nil {
		if vs, err := config.LoadSingleFileVersioned(globalDir); err == nil {
			if vs.Server != nil && vs.Server.Plugins != nil {
				for name, entry := range vs.Server.Plugins.Broker {
					if seen[name] {
						continue
					}
					if entry.Disabled {
						pe := plugin.PluginEntry{SelfManaged: entry.SelfManaged, Mode: entry.Mode}
						summaries = append(summaries, IntegrationSummary{
							Name:           name,
							Platform:       resolvePlatform(name),
							SelfManaged:    entry.SelfManaged,
							DeploymentMode: string(pe.ResolvedDeploymentMode()),
							Disabled:       true,
							Status: &IntegrationStatus{
								Connected: false,
								Health:    "disabled",
								Message:   "Integration is disabled",
							},
							HasSecrets: s.checkIntegrationSecrets(r.Context(), name),
						})
						continue
					}
					summaries = append(summaries, IntegrationSummary{
						Name:     name,
						Platform: resolvePlatform(name),
						Status: &IntegrationStatus{
							Connected: false,
							Message:   "Plugin installed — configure bot_token to activate",
						},
						HasSecrets: s.checkIntegrationSecrets(r.Context(), name),
					})
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, summaries)
}

func (s *Server) handleGetIntegration(w http.ResponseWriter, r *http.Request, name string) {
	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	if mgr == nil || !mgr.HasPlugin("broker", name) {
		// Fallback: plugin may be in settings.yaml but not loaded (either
		// disabled by an admin, or freshly installed before required fields
		// like bot_token were configured). Return its preserved configuration
		// so the UI can display and edit it.
		if entry := installedPluginSettingsEntry(name); entry != nil {
			pe := plugin.PluginEntry{SelfManaged: entry.SelfManaged, Mode: entry.Mode}
			cfg := resolveIntegrationSettingsForEntry(s, r.Context(), name, entry)
			status := &IntegrationStatus{
				Connected: false,
				Message:   "Plugin installed — configure required fields to activate",
			}
			if entry.Disabled {
				status = &IntegrationStatus{
					Connected: false,
					Health:    "disabled",
					Message:   "Integration is disabled",
				}
			}
			writeJSON(w, http.StatusOK, IntegrationDetail{
				Name:           name,
				Platform:       resolvePlatform(name),
				SelfManaged:    entry.SelfManaged,
				DeploymentMode: string(pe.ResolvedDeploymentMode()),
				Disabled:       entry.Disabled,
				Settings:       filterSensitiveConfig(name, cfg),
				HasSecrets:     s.checkIntegrationSecrets(r.Context(), name),
				Status:         status,
			})
			return
		}
		NotFound(w, "integration")
		return
	}

	runtimeCfg := mgr.GetPluginConfig("broker", name)
	if runtimeCfg == nil {
		runtimeCfg = make(map[string]string)
	}

	// Resolve settings from the same provider that PUT writes to, so
	// GET reflects the latest saved state rather than the boot-time map.
	cfg := s.resolveIntegrationSettings(r.Context(), mgr, name, runtimeCfg)

	detail := IntegrationDetail{
		Name:           name,
		Platform:       resolvePlatform(name),
		SelfManaged:    mgr.IsSelfManaged("broker", name),
		DeploymentMode: string(mgr.GetDeploymentMode("broker", name)),
		Settings:       filterSensitiveConfig(name, cfg),
		HasSecrets:     s.checkIntegrationSecrets(r.Context(), name),
		Status:         getIntegrationStatus(mgr, name),
	}

	writeJSON(w, http.StatusOK, detail)
}

// resolveIntegrationSettings returns the current settings for a plugin by
// reading from the appropriate config provider (Postgres for HA, YAML file for
// non-HA). Runtime/wiring keys from the manager map are merged as an underlay.
func (s *Server) resolveIntegrationSettings(ctx context.Context, mgr IntegrationManager, name string, runtimeCfg map[string]string) map[string]string {
	if s.isHAIntegration(mgr, name) {
		if s.entClient != nil {
			provider := pgprovider.NewPostgresConfigProvider(s.entClient, name)
			if settings, err := provider.Load(ctx); err == nil {
				// Merge runtime keys as underlay — provider values win.
				for k, v := range runtimeCfg {
					if _, ok := settings[k]; !ok {
						settings[k] = v
					}
				}
				return settings
			}
			slog.Warn("Failed to load HA config for GET, falling back to manager map", "plugin", name)
		}
		return runtimeCfg
	}

	configFile := mgr.GetPluginConfigFile("broker", name)
	if configFile == "" {
		configFile = runtimeCfg["config_file"]
	}
	if configFile != "" {
		if settings, err := config.ResolvePluginConfig(configFile, nil); err == nil {
			for k, v := range runtimeCfg {
				if _, ok := settings[k]; !ok {
					settings[k] = v
				}
			}
			return settings
		}
		slog.Warn("Failed to reload config file for GET, falling back to manager map", "plugin", name)
	}

	return runtimeCfg
}

func (s *Server) handleUpdateIntegrationConfig(w http.ResponseWriter, r *http.Request, name string) {
	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	// handleUpdateIntegrationConfig fast-path existence check before taking the
	// per-integration lifecycle lock (avoiding unbounded map entries for unknown
	// names); re-checked under the lock.
	if mgr == nil {
		NotFound(w, "integration")
		return
	}
	if !mgr.HasPlugin("broker", name) && installedPluginSettingsEntry(name) == nil {
		NotFound(w, "integration")
		return
	}

	defer lockIntegrationLifecycle(name)()

	loaded := mgr.HasPlugin("broker", name)
	var settingsEntry *config.V1PluginEntry
	if !loaded {
		// Mirror handleGetIntegration's fallback: the plugin may be registered
		// in settings.yaml but not loaded — on a fresh install LoadOne fails
		// because required fields (e.g. bot_token) don't exist yet. GET already
		// returns a stub so the UI can show the config form; PUT must accept
		// that form's submission, otherwise the required fields can never be
		// saved and the integration can never activate.
		settingsEntry = installedPluginSettingsEntry(name)
		if settingsEntry == nil {
			NotFound(w, "integration")
			return
		}
	}

	isHA := false
	if loaded {
		isHA = s.isHAIntegration(mgr, name)
	} else {
		pe := plugin.PluginEntry{SelfManaged: settingsEntry.SelfManaged, Mode: settingsEntry.Mode}
		isHA = pe.ResolvedDeploymentMode() == plugin.DeploymentModeHA
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req IntegrationConfigUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	ctx := r.Context()

	// A credential other than an interactive session writes configuration
	// settings keys only (integration_token_settings.go). Checked on the
	// decoded request, which is what is written, before any write.
	if writeTokenRefusedIntegrationKeys(w, ctx, tokenRefusedIntegrationConfigKeys(name, req)) {
		return
	}
	user := GetUserIdentityFromContext(ctx)
	userID := ""
	if user != nil {
		userID = user.ID()
	}

	// Store secrets via secret backend (never written to YAML).
	if len(req.Secrets) > 0 {
		mappings := config.PluginSecretKeyMap[name]
		allowedSecrets := make(map[string]string, len(mappings))
		for _, m := range mappings {
			allowedSecrets[m.ConfigKey] = m.SecretKey
		}

		// Every unknown key is refused before any secret is stored.
		var unknown []settingsFieldError
		for _, configKey := range slices.Sorted(maps.Keys(req.Secrets)) {
			if _, ok := allowedSecrets[configKey]; !ok {
				unknown = append(unknown, settingsFieldError{Field: "secrets." + configKey, Message: "unknown secret key: " + configKey})
			}
		}
		if len(unknown) > 0 {
			writeSettingsValidation(w, unknown[0].Message, unknown, nil)
			return
		}
		for configKey, value := range req.Secrets {
			secretKey := allowedSecrets[configKey]
			if err := s.SetChatIntegrationSecret(ctx, secretKey, value, ChatSecretDescription(secretKey), userID); err != nil {
				slog.Error("Failed to store integration secret", "plugin", name, "key", configKey, "error", err)
				InternalError(w)
				return
			}
		}
	}

	// Write non-sensitive settings: HA mode uses PostgresConfigProvider,
	// non-HA mode uses YAML config file.
	if len(req.Settings) > 0 {
		var provider config.IntegrationConfigProvider
		var haConfigTx *ent.Tx

		if isHA {
			if !s.requirePostgres(w) {
				return
			}
			if s.entClient == nil {
				InternalError(w)
				return
			}
			haTx, txErr := s.entClient.Tx(ctx)
			if txErr != nil {
				slog.Error("Failed to begin transaction for config update", "plugin", name, "error", txErr)
				InternalError(w)
				return
			}
			defer func() { _ = haTx.Rollback() }()
			pgProvider := pgprovider.NewPostgresConfigProvider(haTx.Client(), name)
			pgProvider.SetUpdatedBy(userID)
			provider = pgProvider
			haConfigTx = haTx
		} else {
			configFile := ""
			if loaded {
				configFile = mgr.GetPluginConfigFile("broker", name)
				if configFile == "" {
					pluginCfg := mgr.GetPluginConfig("broker", name)
					if pluginCfg != nil {
						configFile = pluginCfg["config_file"]
					}
				}
			} else {
				configFile = settingsEntry.ConfigFile
			}

			if configFile == "" {
				BadRequest(w, "integration has no config file configured")
				return
			}

			yamlProvider, err := config.NewYAMLConfigProvider(configFile)
			if err != nil {
				slog.Error("Failed to create config provider", "plugin", name, "error", err)
				InternalError(w)
				return
			}
			provider = yamlProvider
		}

		existing, err := provider.Load(ctx)
		if err != nil {
			slog.Error("Failed to load existing config", "plugin", name, "error", err)
			InternalError(w)
			return
		}
		// A stored Postgres row whose config is JSON null loads as a nil
		// map; start from an empty map so the merge below cannot panic.
		if existing == nil {
			existing = make(map[string]string)
		}

		// Merge new settings into existing, filtering out any secret keys.
		// A null value deletes the stored key.
		secretKeys := allSecretConfigKeys(name)
		for k, v := range req.Settings {
			if secretKeys[k] {
				continue
			}
			if v == nil {
				delete(existing, k)
				continue
			}
			existing[k] = *v
		}

		if err := provider.Save(ctx, existing); err != nil {
			slog.Error("Failed to save config", "plugin", name, "error", err)
			InternalError(w)
			return
		}

		// For HA mode, NOTIFY within the same transaction as the config write.
		if haConfigTx != nil {
			signal := AdminSignal{
				Integration: name,
				Kind:        "config",
			}
			if err := publishAdminSignalTx(ctx, haConfigTx, signal); err != nil {
				slog.Warn("Failed to NOTIFY config change", "integration", name, "error", err)
			}
			if err := haConfigTx.Commit(); err != nil {
				slog.Error("Failed to commit config update transaction", "plugin", name, "error", err)
				InternalError(w)
				return
			}
		}
	}

	// Ensure the plugin is listed in message_broker.types on disk so it
	// survives future restarts/rebuilds that re-read settings.yaml (skip while
	// disabled so editing a disabled integration's config does not re-add it).
	if loaded || settingsEntry == nil || !settingsEntry.Disabled {
		if err := config.AddPluginToMessageBrokerTypes(name); err != nil {
			slog.Warn("Failed to ensure plugin in message_broker.types", "plugin", name, "error", err)
			// Non-fatal — continue with the config update.
		}
	}

	// Reconfigure the running integration with updated config.
	// For HA integrations the DB write + NOTIFY is the reconfigure path —
	// pushing a hub-side merge over gRPC would race with the DB-backed reload.
	var activationWarnings []string
	if loaded {
		if !isHA {
			if err := s.reconfigureIntegration(r.Context(), mgr, name); err != nil {
				slog.Error("Failed to reconfigure integration after config update", "plugin", name, "error", err)
				InternalError(w)
				return
			}
			// The plugin may have been installed mid-session and never wired
			// into the FanOut at startup. Reconcile spoke state against settings.yaml.
			_ = reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeEnsure)
		}
	} else if !settingsEntry.Disabled {
		// The plugin was installed but never loaded (required fields were
		// missing at install/startup). Now that config and secrets are saved,
		// try to activate it. Failure is non-fatal: the config is persisted,
		// and the plugin will load on the next server restart once all its
		// required fields are present.
		if err := s.activateInstalledIntegration(ctx, mgr, name, settingsEntry); err != nil {
			slog.Warn("Config saved but plugin activation failed (likely still missing required fields)",
				"plugin", name, "error", err)
		} else {
			if err := reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeRefresh); err != nil { // also logged inside
				activationWarnings = append(activationWarnings, fmt.Sprintf("plugin %q activated, but its message routing was not fully restored: %v", name, err))
			}
			slog.Info("Plugin activated after config update", "plugin", name)
		}
	} else {
		_ = reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeNone)
	}

	resp := map[string]interface{}{"status": "ok"}
	if len(activationWarnings) > 0 {
		resp["warnings"] = activationWarnings
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRestartIntegration(w http.ResponseWriter, r *http.Request, name string) {
	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	if mgr == nil || (!mgr.HasPlugin("broker", name) && installedPluginSettingsEntry(name) == nil) {
		NotFound(w, "integration")
		return
	}

	defer lockIntegrationLifecycle(name)()

	if entry := installedPluginSettingsEntry(name); entry != nil && entry.Disabled {
		_ = reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeNone)
		BadRequest(w, "integration is disabled; enable it before restarting")
		return
	}
	if !mgr.HasPlugin("broker", name) {
		NotFound(w, "integration")
		return
	}

	// Ensure the plugin is listed in message_broker.types on disk so it
	// survives future restarts/rebuilds that re-read settings.yaml.
	if err := config.AddPluginToMessageBrokerTypes(name); err != nil {
		slog.Warn("Failed to ensure plugin in message_broker.types", "plugin", name, "error", err)
		// Non-fatal — continue with the restart.
	}

	// Resolve the latest config from file + secrets + hub wiring creds.
	merged, configErr := s.resolveIntegrationMergedConfigChecked(r.Context(), mgr, name)
	if configErr != nil {
		slog.WarnContext(r.Context(), "Restarting integration with incomplete resolved config",
			"plugin", name, "error", configErr)
	}

	// Full process restart: kill the old plugin process and start a new one
	// with the resolved config. This ensures a fresh go-plugin handshake and
	// new MuxBroker connections for host callbacks, fixing stale callback
	// issues that arise when a plugin was initially started with incomplete
	// config (e.g. first-time install before the user configures bot_token).
	if err := mgr.RestartBrokerPlugin(name, merged); err != nil {
		slog.Error("Failed to restart integration", "plugin", name, "error", err)
		InternalError(w)
		return
	}

	// Replace the FanOut spoke with a fresh RPC connection to the restarted
	// plugin process. The old spoke wraps a dead connection from the killed
	// process. reconcileIntegrationRuntimeLocked replaces an existing spoke or
	// adds a new one if enabled (or tears down if disabled).
	refreshErr := reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeRefresh) // also logged inside

	// Post-restart validation: check that the plugin is wired into the FanOut.
	warnings := s.validateIntegrationWiring(name)
	if configErr != nil {
		warnings = append(warnings, formatIntegrationConfigWarning(name, configErr))
	}
	if refreshErr != nil {
		warnings = append(warnings, fmt.Sprintf("plugin %q restarted, but its message routing was not fully restored: %v", name, refreshErr))
	}

	response := map[string]interface{}{
		"status": "ok",
	}
	if len(warnings) > 0 {
		response["warnings"] = warnings
	}

	writeJSON(w, http.StatusOK, response)
}

// validateIntegrationWiring checks that the named plugin is wired into the
// FanOut event bus as a spoke. Returns warnings for any issues found.
func (s *Server) validateIntegrationWiring(name string) []string {
	var warnings []string

	proxy := s.GetMessageBrokerProxy()
	if proxy == nil {
		warnings = append(warnings, "message broker not initialized")
		return warnings
	}
	fanout, ok := proxy.bus.(*eventbus.FanOutEventBus)
	if !ok {
		return warnings
	}
	if !fanout.HasSpoke(name) {
		warnings = append(warnings, fmt.Sprintf("plugin %q is not wired into the FanOut event bus — messages will not be routed", name))
	}

	return warnings
}

func (s *Server) handleIntegrationHealth(w http.ResponseWriter, r *http.Request, name string) {
	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	if mgr == nil || !mgr.HasPlugin("broker", name) {
		if entry := installedPluginSettingsEntry(name); entry != nil && entry.Disabled {
			writeJSON(w, http.StatusOK, &IntegrationStatus{
				Connected: false,
				Health:    "disabled",
				Message:   "Integration is disabled",
			})
			return
		}
		NotFound(w, "integration")
		return
	}

	status := getIntegrationStatus(mgr, name)
	if status == nil {
		status = &IntegrationStatus{Health: "unknown", Message: "unable to query plugin status"}
	}

	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleUpdateIntegration(w http.ResponseWriter, r *http.Request, name string) {
	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	if mgr == nil || !mgr.HasPlugin("broker", name) {
		if entry := installedPluginSettingsEntry(name); entry != nil && entry.Disabled {
			BadRequest(w, "integration is disabled; enable it before updating")
			return
		}
		NotFound(w, "integration")
		return
	}

	// Self-managed plugins: in dev mode (RepoPath set), offer a binary rebuild
	// but do NOT restart the bridge process. Otherwise reject with guidance.
	if kp := lookupKnownPlugin(name); kp != nil && kp.SelfManaged {
		repoPath := s.config.MaintenanceConfig.RepoPath
		if repoPath == "" {
			BadRequest(w, "self-managed integrations cannot be updated via the Hub — update the binary manually and click Reconnect")
			return
		}
		s.handleRebuildSelfManaged(w, r, kp, repoPath)
		return
	}

	// HA (Mode 3) integrations: insert an update request row + NOTIFY.
	if s.isHAIntegration(mgr, name) {
		s.handleUpdateIntegrationHA(w, r, name)
		return
	}

	repoPath := s.config.MaintenanceConfig.RepoPath
	if repoPath == "" {
		slog.Error("No repository path configured for plugin update")
		InternalError(w)
		return
	}

	mu := acquirePluginBuildLock(name)
	if mu == nil {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "a build is already in progress for this integration",
		})
		return
	}
	defer releasePluginBuildLock(name)

	// Ensure the plugin is listed in message_broker.types on disk so it
	// survives future restarts/rebuilds that re-read settings.yaml.
	if err := config.AddPluginToMessageBrokerTypes(name); err != nil {
		slog.Warn("Failed to ensure plugin in message_broker.types", "plugin", name, "error", err)
		// Non-fatal — continue with the update.
	}

	updateRes, err := mgr.UpdatePlugin(name, repoPath)
	if err != nil {
		var permErr *plugin.PermissionError
		if errors.As(err, &permErr) {
			slog.Warn("Failed to update integration due to permissions", "plugin", name, "binary", permErr.BinaryPath, "error", err)
			writeError(w, http.StatusUnprocessableEntity, ErrCodeUnprocessable,
				permErr.UserMessage(), map[string]interface{}{
					"guidance": permErr.Guidance(repoPath),
				})
			return
		}
		slog.Error("Failed to update integration", "plugin", name, "error", err)
		InternalError(w)
		return
	}

	resp := map[string]interface{}{"status": "ok"}
	var warnings []string
	if updateRes.Relocated {
		slog.Warn("Integration binary relocated during update",
			"plugin", name, "previous_binary", updateRes.PreviousPath, "binary", updateRes.BinaryPath)
		resp["relocated_from"] = updateRes.PreviousPath
		resp["binary_path"] = updateRes.BinaryPath
		warnings = append(warnings, fmt.Sprintf(
			"plugin %q binary in %s could not be overwritten; installed updated binary to %s (stale copy at %s was left untouched)",
			name, filepath.Dir(updateRes.PreviousPath), updateRes.BinaryPath, updateRes.PreviousPath,
		))
	}
	unlock := lockIntegrationLifecycle(name)
	if entry := installedPluginSettingsEntry(name); entry == nil || !entry.Disabled {
		if err := s.reconfigureIntegration(r.Context(), mgr, name); err != nil {
			slog.Warn("Plugin rebuilt but reconfigure failed", "plugin", name, "error", err)
		}
	}
	reconcileErr := reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeRefresh)
	unlock()
	if reconcileErr != nil { // also logged inside
		warnings = append(warnings, fmt.Sprintf("plugin %q updated, but its message routing was not fully restored: %v", name, reconcileErr))
	}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleInstallIntegration(w http.ResponseWriter, r *http.Request, name string) {
	if !knownPluginSet[name] {
		BadRequest(w, "unknown integration: "+name)
		return
	}

	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	if mgr == nil {
		slog.Error("Plugin manager not initialized")
		InternalError(w)
		return
	}

	defer lockIntegrationLifecycle(name)()

	if mgr.HasPlugin("broker", name) || installedPluginSettingsEntry(name) != nil {
		BadRequest(w, "integration is already installed")
		return
	}

	// Look up the catalog entry for this plugin.
	kp := lookupKnownPlugin(name)
	if kp == nil {
		BadRequest(w, "unknown integration: "+name)
		return
	}

	// Self-managed plugins have a distinct install flow: register + scaffold
	// + instruct, no build or process launch.
	if kp.SelfManaged {
		s.handleInstallSelfManaged(w, r, mgr, kp)
		return
	}

	repoPath := s.config.MaintenanceConfig.RepoPath
	binaryName := kp.BinaryName
	_, lookPathErr := exec.LookPath(binaryName)
	binaryOnPath := lookPathErr == nil

	if repoPath == "" && !binaryOnPath {
		slog.Error("No repository path configured and plugin binary not found on PATH",
			"plugin", name, "binary", binaryName)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Plugin installation requires either a repository path or the plugin binary on PATH", nil)
		return
	}

	// Source-dir check and build lock only apply when building from source.
	if repoPath != "" {
		sourceDir := filepath.Join(repoPath, kp.SourceDir)
		if _, err := os.Stat(sourceDir); err != nil {
			NotFound(w, "plugin source")
			return
		}

		mu := acquirePluginBuildLock(name)
		if mu == nil {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "a build is already in progress for this integration",
			})
			return
		}
		defer releasePluginBuildLock(name)
	}

	pluginsDir, err := plugin.DefaultPluginsDir()
	if err != nil {
		slog.Error("Failed to resolve plugins directory", "error", err)
		InternalError(w)
		return
	}

	configFilePath := "~/.scion/scion-" + name + ".yaml"
	resolvedConfigPath, err := resolveTilde(configFilePath)
	if err != nil {
		slog.Error("Failed to resolve config file path", "plugin", name, "error", err)
		InternalError(w)
		return
	}
	exists, err := integrationConfigFileExists(resolvedConfigPath)
	if err != nil {
		slog.Error("Failed to check plugin config file", "plugin", name, "path", resolvedConfigPath, "error", err)
		InternalError(w)
		return
	}
	if !exists {
		if err := config.CreatePluginConfigFile(name, configFilePath); err != nil {
			slog.Error("Failed to create plugin config file", "plugin", name, "error", err)
			InternalError(w)
			return
		}
	} else {
		slog.Info("Plugin config file already exists, preserving", "plugin", name, "path", resolvedConfigPath)
	}

	err = config.AddPluginToSettings(name, configFilePath)
	if err == nil {
		err = config.AddPluginToMessageBrokerTypes(name)
	}
	if err != nil {
		slog.Error("Failed to add plugin to settings.yaml", "plugin", name, "error", err)
		InternalError(w)
		return
	}

	if repoPath != "" {
		// Build from source (dev mode).
		if err := mgr.InstallPlugin(name, repoPath, pluginsDir, configFilePath); err != nil {
			slog.Error("Failed to install integration", "plugin", name, "error", err)
			// Use a sanitized message — raw error may contain compiler output and host paths.
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Plugin installation failed — check server logs for details", nil)
			return
		}
	} else {
		// Binary is already on PATH (Homebrew/package-manager install).
		// Config file and settings.yaml were written above — no build needed.
		slog.Info("Plugin binary found on PATH, skipping build", "plugin", name, "binary", binaryName)

		if err := mgr.LoadOne(plugin.PluginTypeBroker, name, plugin.PluginEntry{ConfigFile: configFilePath}, pluginsDir); err != nil {
			// LoadOne failing due to missing required config (e.g. bot_token) is
			// expected on first install — the plugin is installed but not yet
			// configured. Log a warning and continue; the operator must configure
			// the plugin via the admin UI before it becomes active.
			slog.Warn("Plugin installed but not yet configured (LoadOne failed, likely missing required fields)",
				"plugin", name, "error", err)
		}
	}

	if err := s.reconfigureIntegration(r.Context(), mgr, name); err != nil {
		// Plugin is already written to disk and registered in settings.yaml.
		// Returning 500 would leave an inconsistent state (installed on disk,
		// error reported to client). Treat as a non-fatal warning; the operator
		// can reconfigure via the admin UI.
		slog.Warn("Plugin installed but initial reconfigure failed", "plugin", name, "error", err)
	}

	// Wire the newly installed plugin into the FanOut so it receives
	// Subscribe() calls (and can start its gateway).
	_ = reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeEnsure)

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleInstallSelfManaged implements the install flow for self-managed plugins
// (e.g. A2A bridge): create the Hub-side admin config file, register in
// settings.yaml with self_managed/mode/address/config_file, attempt LoadOne
// (non-fatal if the bridge process is not running), and return setup
// instructions.
func (s *Server) handleInstallSelfManaged(w http.ResponseWriter, r *http.Request, mgr IntegrationManager, kp *KnownPlugin) {
	name := kp.Name

	// Also reject if already registered in settings.yaml but not loaded.
	if entry := installedPluginSettingsEntry(name); entry != nil {
		BadRequest(w, "integration is already installed")
		return
	}

	// 1. Create the Hub-side flat admin config file (if absent).
	adminConfigPath := "~/.scion/scion-" + name + "-admin.yaml"
	resolvedAdminPath, err := resolveTilde(adminConfigPath)
	if err != nil {
		slog.Error("Failed to resolve admin config path", "plugin", name, "error", err)
		InternalError(w)
		return
	}
	adminExists, err := integrationConfigFileExists(resolvedAdminPath)
	if err != nil {
		slog.Error("Failed to check admin config file", "plugin", name, "path", resolvedAdminPath, "error", err)
		InternalError(w)
		return
	}
	if !adminExists {
		if err := createSelfManagedAdminConfig(name, adminConfigPath); err != nil {
			slog.Error("Failed to create admin config file", "plugin", name, "error", err)
			InternalError(w)
			return
		}
	} else {
		slog.Info("Admin config file already exists, preserving", "plugin", name, "path", resolvedAdminPath)
	}

	// 2. Create bridge bootstrap config template (if absent).
	bridgeConfigPath := "~/.scion/scion-" + name + ".yaml"
	resolvedBridgePath, err := resolveTilde(bridgeConfigPath)
	if err != nil {
		slog.Error("Failed to resolve bridge config path", "plugin", name, "error", err)
		InternalError(w)
		return
	}
	bridgeExists, err := integrationConfigFileExists(resolvedBridgePath)
	if err != nil {
		slog.Error("Failed to check bridge config file", "plugin", name, "path", resolvedBridgePath, "error", err)
		InternalError(w)
		return
	}
	if !bridgeExists {
		if err := createBridgeConfigTemplate(name, bridgeConfigPath, s.HubEndpointFor(HubEndpointForChatBridge)); err != nil {
			slog.Error("Failed to create bridge config template", "plugin", name, "error", err)
			InternalError(w)
			return
		}
	} else {
		slog.Info("Bridge config file already exists, preserving", "plugin", name, "path", resolvedBridgePath)
	}

	// 3. Register in settings.yaml with self-managed fields and broker type
	//    in a single read-modify-write cycle.
	err = config.AddSelfManagedPluginWithBrokerType(config.SelfManagedPluginEntry{
		Name:       name,
		Address:    "localhost:9090",
		ConfigFile: adminConfigPath,
	})
	if err != nil {
		slog.Error("Failed to add self-managed plugin to settings.yaml", "plugin", name, "error", err)
		InternalError(w)
		return
	}

	// 4. Attempt LoadOne — non-fatal if the bridge is not running.
	pluginsDir, err := plugin.DefaultPluginsDir()
	if err != nil {
		slog.Warn("Failed to resolve plugins directory, continuing without it", "plugin", name, "error", err)
	}
	if err := mgr.LoadOne(plugin.PluginTypeBroker, name, plugin.PluginEntry{
		SelfManaged: true,
		Mode:        "self-managed",
		Address:     "localhost:9090",
		ConfigFile:  adminConfigPath,
	}, pluginsDir); err != nil {
		slog.Warn("Self-managed plugin installed but bridge not reachable (expected for fresh installs)",
			"plugin", name, "error", err)
	} else {
		// If LoadOne succeeded, wire up the spoke and reconfigure.
		if err := s.reconfigureIntegration(r.Context(), mgr, name); err != nil {
			slog.Warn("Self-managed plugin reconfigure failed after LoadOne", "plugin", name, "error", err)
		}
		_ = reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeEnsure)
	}

	// 5. Return setup instructions.
	configFile := "~/.scion/scion-" + name + ".yaml"
	startCommand := kp.BinaryName + " -config " + configFile

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status": "installed",
		"setup": map[string]string{
			"binary":        kp.BinaryName,
			"config_file":   configFile,
			"start_command": startCommand,
			"notes":         "Start the bridge process, then click Reconnect to activate.",
		},
	})
}

// integrationConfigFileExists checks whether an integration config file under
// its parent directory exists as a regular file without following symlinks.
// Returns (false, nil) when either the parent directory or file does not exist;
// fails closed on symlinks, non-regular files, or policy violations.
func integrationConfigFileExists(resolvedPath string) (bool, error) {
	dir, err := scionfs.Open(filepath.Dir(resolvedPath), scionfs.Options{
		Policy: scionfs.PolicyPrivateState,
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = dir.Close() }()

	info, err := dir.Lstat(filepath.Base(resolvedPath))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if scionfs.IsSymlinkOrReparse(info.Mode()) {
		return false, fmt.Errorf("%w: %s", scionfs.ErrSymlink, filepath.Base(resolvedPath))
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%w: %s", scionfs.ErrNotRegular, filepath.Base(resolvedPath))
	}
	return true, nil
}

// writeIntegrationConfigFile creates the parent directory (0700) if absent and
// atomically writes content to resolvedPath (0600) through scionfs, refusing
// symlinks, hard links, non-regular files, and policy violations.
func writeIntegrationConfigFile(resolvedPath, content string) error {
	dirPath := filepath.Dir(resolvedPath)
	base := filepath.Base(resolvedPath)
	scDir, err := scionfs.OpenCreate(filepath.Dir(dirPath), filepath.Base(dirPath), 0o700, scionfs.Options{
		Policy:     scionfs.PolicyPrivateState,
		Protection: privatefs.Private,
	})
	if err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	defer func() { _ = scDir.Close() }()

	return scDir.WriteFileAtomic(base, []byte(content), 0o600)
}

// createSelfManagedAdminConfig creates a default Hub-side flat admin config
// file for a self-managed plugin.
func createSelfManagedAdminConfig(pluginName, configFilePath string) error {
	resolved, err := resolveTilde(configFilePath)
	if err != nil {
		return err
	}

	content := "# Scion admin configuration for " + pluginName + "\n"
	switch pluginName {
	case "a2a-bridge":
		content += "external_url: \"\"\n"
		content += "auth_scheme: \"none\"\n"
		content += "uat_cache_ttl: \"60s\"\n"
		content += "rate_limit_enabled: \"false\"\n"
		content += "rate_limit_rps: \"10\"\n"
		content += "rate_limit_burst: \"20\"\n"
		content += "send_message_timeout: \"120s\"\n"
		content += "sse_keepalive: \"30s\"\n"
		content += "push_retry_max: \"3\"\n"
		content += "provider_org: \"\"\n"
		content += "provider_url: \"\"\n"
		content += "projects_json: \"[]\"\n"
	case "chat-app":
		content += "project_id: \"\"\n"
		content += "credentials: \"\"\n"
		content += "listen_address: \":8443\"\n"
		content += "external_url: \"\"\n"
		content += "service_account_email: \"\"\n"
	}

	return writeIntegrationConfigFile(resolved, content)
}

// createBridgeConfigTemplate creates a bridge bootstrap config template file
// pre-filled with the Hub endpoint and default plugin listen address. The
// template gives operators a working starting point for the bridge's own
// nested YAML configuration.
func createBridgeConfigTemplate(name, configFilePath, hubEndpoint string) error {
	resolved, err := resolveTilde(configFilePath)
	if err != nil {
		return err
	}

	var content string
	switch name {
	case "chat-app":
		content = "# Scion Google Chat app bootstrap configuration\n"
		content += "# This file is operator-managed. Edit it to configure listen addresses,\n"
		content += "# GCP credentials, and state database settings.\n"
		content += "hub:\n"
		content += "  endpoint: \"" + hubEndpoint + "\"\n"
		content += "plugin:\n"
		content += "  listen_address: \"localhost:9090\"\n"
		content += "platforms:\n"
		content += "  google_chat:\n"
		content += "    enabled: true\n"
		content += "    project_id: \"\"\n"
		content += "    credentials: \"\"\n"
		content += "    listen_address: \":8443\"\n"
		content += "    external_url: \"\"\n"
		content += "    service_account_email: \"\"\n"
		content += "# state:\n"
		content += "#   database: \"~/.scion/scion-chat-app.db\"\n"
		content += "# logging:\n"
		content += "#   level: \"info\"\n"
	default:
		content = "# Scion A2A bridge bootstrap configuration\n"
		content += "# This file is operator-managed. Edit it to configure listen addresses,\n"
		content += "# TLS, state database, and signing key settings.\n"
		content += "hub:\n"
		content += "  endpoint: \"" + hubEndpoint + "\"\n"
		content += "plugin:\n"
		content += "  listen_address: \"localhost:9090\"\n"
		content += "# bridge:\n"
		content += "#   listen_address: \":8081\"\n"
		content += "# state:\n"
		content += "#   database: \"~/.scion/scion-a2a-bridge.db\"\n"
		content += "# logging:\n"
		content += "#   level: \"info\"\n"
	}

	return writeIntegrationConfigFile(resolved, content)
}

// handleRebuildSelfManaged builds a self-managed plugin binary from source
// (dev mode only). Unlike regular plugin updates, this does NOT restart the
// bridge process — the response instructs the operator to restart manually.
func (s *Server) handleRebuildSelfManaged(w http.ResponseWriter, _ *http.Request, kp *KnownPlugin, repoPath string) {
	sourceDir := filepath.Join(repoPath, kp.SourceDir)
	if _, err := os.Stat(sourceDir); err != nil {
		NotFound(w, "plugin source directory")
		return
	}

	mu := acquirePluginBuildLock(kp.Name)
	if mu == nil {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "a build is already in progress for this integration",
		})
		return
	}
	defer releasePluginBuildLock(kp.Name)

	// Build the binary into the repo's bin/ directory using the same pattern
	// as the Makefile target: go build -o bin/<binary> ./<source>/cmd/<binary>/
	binDir := filepath.Join(repoPath, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		slog.Error("Failed to create bin directory", "path", binDir, "error", err)
		InternalError(w)
		return
	}

	binaryPath := filepath.Join(binDir, kp.BinaryName)
	buildPkg := "./" + kp.SourceDir + "/cmd/" + kp.BinaryName + "/"

	slog.Info("Rebuilding self-managed plugin binary",
		"plugin", kp.Name, "source", sourceDir, "binary", binaryPath)

	buildCmd := exec.Command("go", "build", "-o", binaryPath, buildPkg)
	buildCmd.Dir = repoPath
	output, err := buildCmd.CombinedOutput()
	if err != nil {
		slog.Error("Build failed for self-managed plugin", "plugin", kp.Name, "error", err, "output", string(output))
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Build failed — check server logs for details", nil)
		return
	}

	slog.Info("Self-managed plugin binary rebuilt successfully",
		"plugin", kp.Name, "binary", binaryPath)

	// Ensure the plugin is listed in message_broker.types on disk so it
	// survives future restarts/rebuilds that re-read settings.yaml.
	if err := config.AddPluginToMessageBrokerTypes(kp.Name); err != nil {
		slog.Warn("Failed to ensure plugin in message_broker.types", "plugin", kp.Name, "error", err)
		// Non-fatal — continue with the rebuild response.
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":      "rebuilt",
		"binary_path": binaryPath,
		"notes":       "Binary rebuilt successfully. Restart the bridge process to use the new binary.",
	})
}

func (s *Server) handleListAvailableIntegrations(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	repoPath := s.config.MaintenanceConfig.RepoPath

	// Load settings.yaml once so we can skip plugins that are registered there
	// (installed but unconfigured — LoadOne failed so they're not in mgr).
	var settingsBroker map[string]struct{}
	if globalDir, err := config.GetGlobalDir(); err == nil {
		if vs, err := config.LoadSingleFileVersioned(globalDir); err == nil {
			if vs.Server != nil && vs.Server.Plugins != nil {
				settingsBroker = make(map[string]struct{}, len(vs.Server.Plugins.Broker))
				for k := range vs.Server.Plugins.Broker {
					settingsBroker[k] = struct{}{}
				}
			}
		}
	}

	var available []AvailableIntegration
	for _, kp := range knownPluginCatalog {
		if mgr != nil && mgr.HasPlugin("broker", kp.Name) {
			continue
		}
		// Also skip if registered in settings.yaml (installed but not yet loaded).
		if _, ok := settingsBroker[kp.Name]; ok {
			continue
		}

		// Check 1: binary is on $PATH (covers Homebrew / package-manager installs).
		_, onPathErr := exec.LookPath(kp.BinaryName)

		// Check 2: source checkout exists (covers development installs).
		inSourceCheckout := false
		if repoPath != "" {
			sourceDir := filepath.Join(repoPath, kp.SourceDir)
			if _, err := os.Stat(sourceDir); err == nil {
				inSourceCheckout = true
			}
		}

		if onPathErr != nil && !inSourceCheckout {
			continue // neither binary on PATH nor source checkout found
		}

		available = append(available, AvailableIntegration{
			Name:        kp.Name,
			Platform:    kp.Platform,
			Description: kp.Description,
		})
	}

	if available == nil {
		available = []AvailableIntegration{}
	}
	writeJSON(w, http.StatusOK, available)
}

// --- Helpers ---

// resolveTilde expands a leading "~/" in path to the user's home directory.
// If the path does not start with "~/", it is returned unchanged.
func resolveTilde(path string) (string, error) {
	if !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return filepath.Join(home, path[2:]), nil
}

// installedPluginSettingsEntry returns the settings.yaml broker entry for the
// named plugin, or nil if the plugin is not registered there. Used as the
// fallback identity check for plugins that are installed (present in
// settings.yaml) but not loaded into the manager (LoadOne failed because
// required fields were missing).
func installedPluginSettingsEntry(name string) *config.V1PluginEntry {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return nil
	}
	vs, err := config.LoadSingleFileVersioned(globalDir)
	if err != nil || vs.Server == nil || vs.Server.Plugins == nil {
		return nil
	}
	entry, ok := vs.Server.Plugins.Broker[name]
	if !ok {
		return nil
	}
	return &entry
}

// activateInstalledIntegration loads a plugin that is registered in
// settings.yaml but not yet running. It builds the same fully-resolved config
// map that server startup builds — file settings, secret-backend secrets, and
// hub wiring credentials — so the plugin's Configure call succeeds on load.
func (s *Server) activateInstalledIntegration(ctx context.Context, mgr IntegrationManager, name string, entry *config.V1PluginEntry) error {
	// Every current caller checks entry before calling, but the signature
	// accepts a pointer, so fail loudly rather than panicking deep inside the
	// activation sequence if a future one forgets.
	if entry == nil {
		return fmt.Errorf("cannot activate integration %q: entry is nil", name)
	}

	// Migrate raw credentials into the secret backend before
	// ResolvePluginConfig strips them, mirroring what the server boot path
	// does in initPluginManager. Without this, a plugin installed and
	// activated without a restart loses any secret its operator put in
	// settings.yaml. A nil backend is a no-op.
	secretmigration.MigratePluginSecrets(ctx, s.GetSecretBackend(), name, entry.Config, entry.ConfigFile)

	merged, err := config.ResolvePluginConfig(entry.ConfigFile, entry.Config)
	if err != nil {
		slog.Warn("Failed to resolve config file for plugin activation", "plugin", name, "error", err)
		merged = make(map[string]string)
	}

	for _, m := range config.PluginSecretKeyMap[name] {
		if merged[m.ConfigKey] != "" {
			continue
		}
		if val, err := s.LoadChatIntegrationSecret(ctx, m.SecretKey); err == nil && val != "" {
			merged[m.ConfigKey] = val
		}
	}

	for k, v := range s.getPluginHubCreds(ctx, name) {
		if v != "" {
			merged[k] = v
		}
	}

	pluginsDir, err := plugin.DefaultPluginsDir()
	if err != nil {
		return err
	}

	return mgr.LoadOne(plugin.PluginTypeBroker, name, plugin.PluginEntry{
		Path:          entry.Path,
		Config:        merged,
		ConfigFile:    entry.ConfigFile,
		SelfManaged:   entry.SelfManaged,
		Mode:          entry.Mode,
		Address:       entry.Address,
		TLSCertFile:   entry.TLSCertFile,
		TLSKeyFile:    entry.TLSKeyFile,
		TLSCAFile:     entry.TLSCAFile,
		TLSSkipVerify: entry.TLSSkipVerify,
		AuthType:      entry.AuthType,
		AuthAudience:  entry.AuthAudience,
		Surface:       entry.Surface,
		EnvAllowlist:  entry.EnvAllowlist,
	}, pluginsDir)
}

// pluginNameFromKey extracts the plugin name from a "type:name" key,
// returning only broker plugin names.
func pluginNameFromKey(key string) string {
	parts := strings.SplitN(key, ":", 2)
	if len(parts) != 2 || parts[0] != "broker" {
		return ""
	}
	return parts[1]
}

// resolvePlatform maps a plugin name to its user-facing platform name.
func resolvePlatform(name string) string {
	switch name {
	case "telegram":
		return "telegram"
	case "discord":
		return "discord"
	case "slack":
		return "slack"
	case "chat-app":
		return "gchat"
	case "a2a-bridge":
		return "a2a"
	case "teams":
		return "teams"
	default:
		return name
	}
}

// checkIntegrationSecrets returns a map of config_key → bool indicating
// whether each expected secret for the integration is present.
func (s *Server) checkIntegrationSecrets(ctx context.Context, name string) map[string]bool {
	mappings := config.PluginSecretKeyMap[name]
	result := make(map[string]bool, len(mappings))
	for _, m := range mappings {
		result[m.ConfigKey] = s.HasChatIntegrationSecret(ctx, m.SecretKey)
	}
	return result
}

// filterSensitiveConfig returns a copy of the config map with secret values,
// hub wiring keys (hubKeys) and internal runtime keys removed.
func filterSensitiveConfig(name string, cfg map[string]string) map[string]string {
	filtered := make(map[string]string, len(cfg))

	secretKeys := allSecretConfigKeys(name)
	internalKeys := map[string]bool{
		"bot_id":      true,
		"config_file": true,
	}

	for k, v := range cfg {
		if secretKeys[k] || hubKeys[k] || internalKeys[k] {
			continue
		}
		filtered[k] = v
	}
	return filtered
}

// allSecretConfigKeys returns the set of config keys that correspond to
// secrets for the named plugin.
func allSecretConfigKeys(name string) map[string]bool {
	mappings := config.PluginSecretKeyMap[name]
	keys := make(map[string]bool, len(mappings))
	for _, m := range mappings {
		keys[m.ConfigKey] = true
	}
	return keys
}

// PluginTransportAuth returns the transport auth mode and the resolved OIDC
// audience that broker plugins use to call IAP-protected hub endpoints, or
// empty strings when transport auth is not configured. Startup credential
// injection and the plugin restart paths both use it, so a restarted
// plugin gets the same values it got at boot. Both are set at
// construction, together with the transport minter, which startup creates
// whenever a transport mode other than "none" is configured.
func (s *Server) PluginTransportAuth() (mode, audience string) {
	return s.transportMode, s.transportAudience
}

// brokerSupervisionWiring is implemented by plugin managers that supervise
// broker plugin sessions (*plugin.Manager).
type brokerSupervisionWiring interface {
	SetBrokerConfigProvider(plugin.BrokerConfigProvider)
	OnBrokerRestart(plugin.BrokerRestartHook)
}

// registerBrokerSupervision wires the plugin supervisor to the hub: a
// restarted or re-dialled broker plugin is configured with the same merged
// config an admin restart uses (file config, secrets, hub credentials),
// and its fan-out spoke is then replaced, which replays the subscriptions.
func (s *Server) registerBrokerSupervision(m IntegrationManager) {
	w, ok := m.(brokerSupervisionWiring)
	if !ok {
		return
	}
	w.SetBrokerConfigProvider(func(ctx context.Context, name string) (map[string]string, error) {
		if entry := installedPluginSettingsEntry(name); entry != nil && entry.Disabled {
			return nil, errIntegrationDisabled
		}
		return s.resolveIntegrationMergedConfigChecked(ctx, m, name)
	})
	w.OnBrokerRestart(func(name string) error {
		if entry := installedPluginSettingsEntry(name); entry != nil && entry.Disabled {
			removeBrokerSpoke(s, name)
			return nil
		}
		return s.refreshBrokerSpoke(m, name)
	})
}

// brokerSupervisionReader is implemented by plugin managers that supervise
// broker plugin sessions (*plugin.Manager).
type brokerSupervisionReader interface {
	BrokerSupervision(name string) (plugin.SupervisionStatus, bool)
}

// brokerPluginInfoReader is implemented by plugin managers that expose full
// PluginInfo (including MinScionVersion) in a single RPC call (*plugin.Manager).
type brokerPluginInfoReader interface {
	BrokerPluginInfo(name string) (*plugin.PluginInfo, error)
}

// getIntegrationStatus queries health and info from the plugin manager.
// A plugin whose session the supervisor reports lost is degraded (while a
// restart is pending) or unhealthy (after repeated failed attempts) and not
// connected, without calling the plugin.
func getIntegrationStatus(mgr IntegrationManager, name string) *IntegrationStatus {
	status := &IntegrationStatus{}

	if sr, ok := mgr.(brokerSupervisionReader); ok {
		if sup, ok := sr.BrokerSupervision(name); ok && sup.State != plugin.SupervisionRunning {
			status.Health = HealthStatusDegraded
			if sup.State == plugin.SupervisionFailing {
				status.Health = HealthStatusUnhealthy
			}
			status.Connected = false
			status.Message = fmt.Sprintf("plugin session lost; restarting (attempt %d, %d messages dropped this outage)",
				sup.Attempt, sup.DroppedThisOutage)
			if sup.State == plugin.SupervisionFailing {
				status.Message = fmt.Sprintf("plugin session lost; repeatedly failing to restart (attempt %d, %d messages dropped this outage)",
					sup.Attempt, sup.DroppedThisOutage)
			}
			return status
		}
	}

	if ir, ok := mgr.(brokerPluginInfoReader); ok {
		info, err := ir.BrokerPluginInfo(name)
		if err != nil {
			status.Health = "unknown"
			status.Message = "failed to query plugin info"
			return status
		}
		if info != nil {
			status.Version = info.Version
			status.MinScionVersion = info.MinScionVersion
			status.ChannelID = info.ChannelID
			status.Capabilities = info.Capabilities
		}
	} else {
		version, channelID, capabilities, err := mgr.BrokerInfo(name)
		if err != nil {
			status.Health = "unknown"
			status.Message = "failed to query plugin info"
			return status
		}
		status.Version = version
		status.ChannelID = channelID
		status.Capabilities = capabilities
	}
	status.Connected = true

	health, message, details, err := mgr.BrokerHealthCheck(name)
	if err != nil {
		status.Health = "unknown"
		status.Message = "failed to query health"
		return status
	}
	// Normalise casing once here, so the Integrations page, the health
	// summary and the hub all compare the same words.
	health = strings.ToLower(strings.TrimSpace(health))
	status.Health = health
	status.Message = message
	status.Details = details

	if health == "unhealthy" {
		status.Connected = false
	}

	return status
}

// acquirePluginBuildLock tries to acquire a per-plugin build lock. Returns a
// non-nil *sync.Mutex if acquired, nil if another build is already in progress.
func acquirePluginBuildLock(name string) *sync.Mutex {
	mu := &sync.Mutex{}
	mu.Lock()
	actual, loaded := pluginBuildMu.LoadOrStore(name, mu)
	if loaded {
		existing := actual.(*sync.Mutex)
		if !existing.TryLock() {
			return nil
		}
		return existing
	}
	return mu
}

func releasePluginBuildLock(name string) {
	if actual, ok := pluginBuildMu.Load(name); ok {
		actual.(*sync.Mutex).Unlock()
	}
}

// errPluginBrokerRow marks a failure to confirm the plugin's runtime broker
// row. The error text is fixed: store errors are not carried, so neither the
// returned error nor the log echoes store internals.
var errPluginBrokerRow = errors.New("plugin broker row")

// Sentinel errors marking which step of resolveIntegrationMergedConfigChecked
// failed, so HTTP callers can report the failed step without leaking raw store
// or filesystem error details.
var (
	errIntegrationConfigFile     = errors.New("resolve config file")
	errIntegrationSecret         = errors.New("load secret")
	errIntegrationHMACKey        = errors.New("hmac key")
	errIntegrationProjectSlugMap = errors.New("project slug map")
)

// formatIntegrationConfigWarning maps a resolveIntegrationMergedConfigChecked
// error to an operator-facing warning naming only the failed step(s), without
// echoing wrapped store or filesystem internals.
func formatIntegrationConfigWarning(name string, err error) string {
	var steps []string
	if errors.Is(err, errIntegrationConfigFile) {
		steps = append(steps, "config file")
	}
	if errors.Is(err, errIntegrationSecret) {
		steps = append(steps, "secrets")
	}
	if errors.Is(err, errPluginBrokerRow) {
		steps = append(steps, "plugin broker row")
	} else if errors.Is(err, errIntegrationHMACKey) {
		steps = append(steps, "HMAC key")
	}
	if errors.Is(err, errIntegrationProjectSlugMap) {
		steps = append(steps, "project slug map")
	}
	if len(steps) == 0 {
		steps = append(steps, "configuration")
	}
	return fmt.Sprintf("plugin %q restarted with incomplete configuration (failed: %s)", name, strings.Join(steps, ", "))
}

// ensurePluginBroker creates the runtime broker row for the named broker
// plugin when it does not exist, with the same fields server startup
// (cmd/server_foreground.go) uses, and verifies that an existing row at the
// deterministic UUIDv5 actually belongs to this plugin
// (Labels[pluginBrokerLabel] == name) so a pre-registered non-plugin row can
// never be adopted (ptone/scion#7625).
// A plugin activated or reconfigured without a restart, or whose row was
// deleted, then has the live row its HMAC secret authenticates against. It
// reports a failed look-up (other than not found), label mismatch, or create
// (other than already exists with matching label), wrapping errPluginBrokerRow.
func (s *Server) ensurePluginBroker(ctx context.Context, name, brokerID string) error {
	if s.store == nil {
		return nil
	}
	existing, err := s.store.GetRuntimeBroker(ctx, brokerID)
	if err == nil {
		if existing.Labels[pluginBrokerLabel] != name {
			slog.WarnContext(ctx, "Refusing non-plugin broker row at deterministic plugin broker ID",
				"plugin", name, "brokerId", brokerID)
			return fmt.Errorf("%w label mismatch", errPluginBrokerRow)
		}
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		slog.WarnContext(ctx, "Failed to look up plugin broker row", "plugin", name, "brokerId", brokerID)
		return fmt.Errorf("%w look-up failed", errPluginBrokerRow)
	}
	now := time.Now()
	b := &store.RuntimeBroker{
		ID:              brokerID,
		Name:            "plugin-" + name,
		Slug:            api.Slugify("plugin-" + name),
		Version:         "0.1.0",
		Status:          store.BrokerStatusOnline,
		ConnectionState: "embedded",
		Labels:          map[string]string{pluginBrokerLabel: name},
		Created:         now,
		Updated:         now,
	}
	if err := s.store.CreateRuntimeBrokerClearingCredentials(ctx, b); err != nil {
		if !errors.Is(err, store.ErrAlreadyExists) {
			slog.WarnContext(ctx, "Failed to create plugin broker row", "plugin", name, "brokerId", brokerID)
			return fmt.Errorf("%w create failed", errPluginBrokerRow)
		}
		reread, rerr := s.store.GetRuntimeBroker(ctx, brokerID)
		if rerr != nil || reread.Labels[pluginBrokerLabel] != name {
			slog.WarnContext(ctx, "Refusing concurrent non-plugin broker row at deterministic plugin broker ID",
				"plugin", name, "brokerId", brokerID)
			return fmt.Errorf("%w label mismatch", errPluginBrokerRow)
		}
	}
	return nil
}

// getPluginHubCreds reconstructs the hub wiring credentials for a broker
// plugin from live, authoritative sources — the same values that
// server_foreground.go injects via ConfigureBroker at startup. This avoids
// relying on the plugin manager's config map, which may be stale or empty
// after a process restart.
func (s *Server) getPluginHubCreds(ctx context.Context, name string) map[string]string {
	creds, _ := s.getPluginHubCredsChecked(ctx, name)
	return creds
}

// getPluginHubCredsChecked is getPluginHubCreds that also reports a failure
// to confirm the plugin's broker row, read the HMAC key or read the project
// list (the map then lacks hmac_key or project_slug_map).
func (s *Server) getPluginHubCredsChecked(ctx context.Context, name string) (map[string]string, error) {
	var credsErr error
	creds := make(map[string]string)

	// hub_url and public_url: from the server config (the same values that
	// startup resolves; see PluginHubURLs).
	hubURL, publicURL := s.PluginHubURLs()
	if hubURL != "" {
		creds["hub_url"] = hubURL
	}
	if publicURL != "" {
		creds["public_url"] = publicURL
	}

	// broker_id: deterministic UUIDv5 — same namespace and seed as startup.
	legacyID := "plugin-broker-" + name
	brokerID := uuid.NewSHA1(pluginBrokerNS, []byte(legacyID)).String()
	creds["broker_id"] = brokerID

	// hmac_key: from BrokerAuthService (idempotent — returns existing key;
	// audited in ptone/scion#7625). Intentionally retains GenerateAndStoreSecret:
	//   1. getPluginHubCredsChecked is called mid-session during live
	//      reconfiguration, restart, activation, and supervisor reconnects
	//      (including self-managed standalone bridges dialed across Hub
	//      replicas that share one hmac_key), before ReplaceBrokerConfig or
	//      RestartBrokerPlugin pushes the merged config; rotating here would
	//      desynchronize replicas or brick a running plugin if the RPC push
	//      subsequently failed.
	//   2. Pre-registered non-plugin rows and orphaned secrets are prevented
	//      because both server startup (provisionInProcessPluginBrokerSecret)
	//      and ensurePluginBroker verify Labels[pluginBrokerLabel] == name, and
	//      row creation clears orphaned credentials via
	//      CreateRuntimeBrokerClearingCredentials.
	if authSvc := s.GetBrokerAuthService(); authSvc != nil {
		if err := s.ensurePluginBroker(ctx, name, brokerID); err != nil {
			credsErr = fmt.Errorf("%w: %w", errIntegrationHMACKey, err)
		} else if secretKey, err := authSvc.GenerateAndStoreSecret(ctx, brokerID); err != nil {
			slog.ErrorContext(ctx, "Failed to generate or retrieve HMAC key", "plugin", name, "error", err)
			credsErr = fmt.Errorf("%w: %w", errIntegrationHMACKey, err)
		} else {
			creds["hmac_key"] = secretKey
		}
	}

	// plugin_name: the plugin's own name.
	creds["plugin_name"] = name
	// hub_inbound_conversation: advertise Phase 11 inbound conversation key
	// alignment support so upgraded plugins safely gate top-level
	// surface/external_ref against older hubs.
	creds[plugin.ConfigKeyHubInboundConversation] = "1"

	// project_slug_map: from the store.
	if s.store != nil {
		if projects, err := s.store.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 500}); err != nil {
			slog.Warn("Failed to list projects for plugin slug map", "plugin", name, "error", err)
			credsErr = errors.Join(credsErr, fmt.Errorf("%w: %w", errIntegrationProjectSlugMap, err))
		} else {
			slugMap := make(map[string]string, len(projects.Items))
			for _, p := range projects.Items {
				if p.Slug != "" {
					slugMap[p.ID] = p.Slug
				} else {
					slugMap[p.ID] = p.Name
				}
			}
			if jsonBytes, err := json.Marshal(slugMap); err == nil {
				creds["project_slug_map"] = string(jsonBytes)
			}
		}
	}

	// transport_mode + transport_audience: so plugins can authenticate
	// with IAP-protected hub endpoints; the same values startup injects.
	if mode, audience := s.PluginTransportAuth(); mode != "" {
		creds["transport_mode"] = mode
		if audience != "" {
			creds["transport_audience"] = audience
		}
	}

	// database_driver + database_url + database_max_open_conns: only for Postgres backends.
	if s.dbDriver != "" && s.dbDriver != "sqlite" {
		creds["database_driver"] = s.dbDriver
		creds["database_url"] = s.databaseDSN
		if s.pluginDBMaxOpenConns > 0 {
			creds["database_max_open_conns"] = strconv.Itoa(s.pluginDBMaxOpenConns)
		}
	}

	return creds, credsErr
}

// resolveIntegrationMergedConfig builds the full merged config map for a plugin
// by reading the config file, injecting secrets from the secret backend,
// carrying over runtime keys, and applying hub wiring credentials. The returned
// map is ready to be pushed to the plugin via ReplaceBrokerConfig or
// RestartBrokerPlugin.
func (s *Server) resolveIntegrationMergedConfig(ctx context.Context, mgr IntegrationManager, name string) map[string]string {
	merged, _ := s.resolveIntegrationMergedConfigChecked(ctx, mgr, name)
	return merged
}

// resolveIntegrationMergedConfigChecked is resolveIntegrationMergedConfig
// that also reports the inputs it could not read: the config file, a
// mapped secret (a missing secret is not an error), the HMAC key or the
// project list. The map is the same either way; it is complete only when
// the error is nil. The plugin supervisor and Reconnect use it (through the
// plugin manager's config provider), so an unattended restart retries, and
// a self-managed plugin's reconnect reports the error, rather than starting
// the plugin with a partial config.
func (s *Server) resolveIntegrationMergedConfigChecked(ctx context.Context, mgr IntegrationManager, name string) (map[string]string, error) {
	var errs []error
	pluginCfg := mgr.GetPluginConfig("broker", name)

	// Re-read config file if one is configured. Prefer the immutable
	// configFiles store over the mutable runtime config map.
	configFile := mgr.GetPluginConfigFile("broker", name)
	if configFile == "" && pluginCfg != nil {
		configFile = pluginCfg["config_file"]
	}

	// When a config file is set, resolve from file only — do NOT pass the
	// manager's boot-resolved map as "inline" config, because it contains
	// the file's own keys and would trigger spurious deprecation warnings (B2).
	// When no config file exists, pass the manager map as inline config so
	// that inline-only deployments retain their configuration keys, but drop
	// hub-supplied keys so they come only from live hub state below.
	var inlineToPass map[string]string
	if configFile == "" && len(pluginCfg) > 0 {
		inlineToPass = make(map[string]string, len(pluginCfg))
		for k, v := range pluginCfg {
			if !hubKeys[k] {
				inlineToPass[k] = v
			}
		}
	}
	merged, err := config.ResolvePluginConfig(configFile, inlineToPass)
	if err != nil {
		slog.Error("Failed to resolve config for integration", "plugin", name, "error", err)
		errs = append(errs, fmt.Errorf("%w: %w", errIntegrationConfigFile, err))
		merged = make(map[string]string)
	}

	// Inject secrets from the secret backend.
	mappings := config.PluginSecretKeyMap[name]
	for _, m := range mappings {
		if existing := merged[m.ConfigKey]; existing != "" {
			continue
		}
		val, err := s.LoadChatIntegrationSecret(ctx, m.SecretKey)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			errs = append(errs, fmt.Errorf("%w for %s: %w", errIntegrationSecret, m.ConfigKey, err))
		}
		if err != nil || val == "" {
			continue
		}
		merged[m.ConfigKey] = val
	}

	// Carry over non-hub runtime keys (config_file, mode, path, address,
	// TLS) from the manager's cached config as underlay.
	for k, v := range pluginCfg {
		if reconfigureRuntimeKeys[k] && !hubKeys[k] && v != "" {
			if merged[k] == "" {
				merged[k] = v
			}
		}
	}

	// Reconstruct hub wiring credentials from authoritative live sources
	// and apply as OVERRIDE. The manager's cached config may be stale or
	// empty (e.g. after process restart), so we recompute these values the
	// same way server_foreground.go does at startup.
	hubCreds, credsErr := s.getPluginHubCredsChecked(ctx, name)
	if credsErr != nil {
		errs = append(errs, credsErr)
	}
	for k, v := range hubCreds {
		if v != "" {
			merged[k] = v
		}
	}

	// Preserve the config_file path in the merged map so that
	// ReplaceBrokerConfig doesn't overwrite dp.Config with a map that
	// lacks the key, which would cause subsequent reloads to lose it.
	if configFile != "" {
		merged["config_file"] = configFile
	}

	return merged, errors.Join(errs...)
}

// reconfigureIntegration reloads config for a plugin and calls ReplaceBrokerConfig
// to push new config to the running process without restarting it.
// For self-managed plugins, it falls back to Reconnect on failure.
func (s *Server) reconfigureIntegration(ctx context.Context, mgr IntegrationManager, name string) error {
	merged := s.resolveIntegrationMergedConfig(ctx, mgr, name)

	if err := mgr.ReplaceBrokerConfig(name, merged); err != nil {
		if mgr.IsSelfManaged("broker", name) {
			slog.Warn("ReplaceBrokerConfig failed for self-managed plugin, trying Reconnect",
				"plugin", name, "error", err)
			return mgr.Reconnect("broker", name)
		}
		return err
	}

	return nil
}

// ensureBrokerSpoke adds the plugin as a FanOut spoke if it is not already
// registered. Unlike refreshBrokerSpoke it never calls ReplaceSpoke, so it
// is safe to call on a running plugin — existing connections are preserved.
// This fills the gap where handleInstallIntegration, handleRestartIntegration,
// and handleUpdateIntegrationConfig (loaded-branch) all call
// reconfigureIntegration but never wire the plugin into the FanOut, causing
// Subscribe() (and therefore startGateway()) to never fire.
func (s *Server) ensureBrokerSpoke(mgr IntegrationManager, name string) {
	proxy := s.GetMessageBrokerProxy()
	if proxy == nil {
		return
	}
	fanout, ok := proxy.bus.(*eventbus.FanOutEventBus)
	if !ok {
		return
	}
	if fanout.HasSpoke(name) {
		return // already wired — nothing to do
	}

	newBus, err := mgr.GetBroker(name)
	if err != nil {
		slog.Warn("ensureBrokerSpoke: cannot get broker, skipping spoke add",
			"plugin", name, "error", err)
		return
	}
	if newBus == nil {
		slog.Warn("ensureBrokerSpoke: broker is nil, skipping spoke add", "plugin", name)
		return
	}

	var observer bool
	var channelID string
	if _, cID, caps, infoErr := mgr.BrokerInfo(name); infoErr == nil {
		channelID = cID
		for _, cap := range caps {
			if strings.EqualFold(cap, "observer") {
				observer = true
				break
			}
		}
	}

	spoke := eventbus.NamedEventBus{
		Name:      name,
		Bus:       newBus,
		Observer:  observer,
		ChannelID: channelID,
		Surface:   mgr.GetPluginSurface(plugin.PluginTypeBroker, name),
	}
	if err := fanout.AddSpoke(spoke); err != nil {
		// Either the spoke already exists, or it was added and replaying
		// subscriptions onto it failed.
		slog.Error("ensureBrokerSpoke: adding spoke failed or was incomplete", "plugin", name, "error", err)
	} else {
		slog.Info("Wired broker plugin as FanOut spoke after admin operation", "plugin", name)
	}
}

// refreshBrokerSpoke replaces the stale fan-out eventbus spoke for a broker
// plugin after its process has been restarted (e.g. UpdatePlugin, or the
// plugin supervisor after a lost session). The old spoke wraps a dead RPC
// connection; this swaps in a fresh one and replays the fan-out
// subscriptions onto it, which is what starts a chat plugin's gateway or
// polling again. A replay failure is returned (and logged at ERROR); the
// spoke is replaced either way.
func (s *Server) refreshBrokerSpoke(mgr IntegrationManager, name string) error {
	proxy := s.GetMessageBrokerProxy()
	if proxy == nil {
		return nil
	}
	fanout, ok := proxy.bus.(*eventbus.FanOutEventBus)
	if !ok {
		return nil
	}

	newBus, err := mgr.GetBroker(name)
	if err != nil {
		slog.Error("Failed to get broker for spoke refresh", "plugin", name, "error", err)
		return fmt.Errorf("get broker %q: %w", name, err)
	}

	var observer bool
	var channelID string
	if _, cID, caps, infoErr := mgr.BrokerInfo(name); infoErr == nil {
		channelID = cID
		for _, cap := range caps {
			if strings.EqualFold(cap, "observer") {
				observer = true
				break
			}
		}
	}

	spoke := eventbus.NamedEventBus{
		Name:      name,
		Bus:       newBus,
		Observer:  observer,
		ChannelID: channelID,
		Surface:   mgr.GetPluginSurface(plugin.PluginTypeBroker, name),
	}
	err = fanout.ReplaceSpoke(name, spoke)
	if errors.Is(err, eventbus.ErrSpokeNotFound) {
		// No existing spoke — the plugin was activated after startup (e.g. it
		// failed to load at boot and was configured via the admin UI). Add it.
		if addErr := fanout.AddSpoke(spoke); addErr != nil {
			slog.Error("Failed to add broker spoke", "plugin", name,
				"replace_error", err, "add_error", addErr)
			return fmt.Errorf("add spoke %q: %w", name, addErr)
		}
		slog.Info("Added broker spoke for newly activated plugin", "plugin", name)
		return nil
	}
	if err != nil {
		slog.Error("Broker spoke replaced, but replaying subscriptions failed", "plugin", name, "error", err)
		return err
	}
	slog.Info("Replaced broker spoke after plugin restart", "plugin", name)
	return nil
}

// removeBrokerSpoke removes the named plugin's spoke from the FanOut event bus
// if present. A missing spoke is ignored so teardown is idempotent.
func removeBrokerSpoke(s *Server, name string) {
	proxy := s.GetMessageBrokerProxy()
	if proxy == nil {
		return
	}
	fanout, ok := proxy.bus.(*eventbus.FanOutEventBus)
	if !ok {
		return
	}
	if err := fanout.RemoveSpoke(name); err != nil && !errors.Is(err, eventbus.ErrSpokeNotFound) {
		slog.Warn("Failed to remove broker spoke", "plugin", name, "error", err)
	}
}

// hasBrokerSpoke reports whether the Hub's message broker is a FanOutEventBus
// and whether it currently holds a spoke for name.
func hasBrokerSpoke(s *Server, name string) (bool, bool) {
	proxy := s.GetMessageBrokerProxy()
	if proxy == nil {
		return false, false
	}
	fanout, ok := proxy.bus.(*eventbus.FanOutEventBus)
	if !ok {
		return false, false
	}
	return true, fanout.HasSpoke(name)
}

// resolveIntegrationSettingsForEntry loads persisted settings for an unloaded
// plugin entry (e.g. disabled or awaiting initial secrets) without modifying
// any state.
func resolveIntegrationSettingsForEntry(s *Server, ctx context.Context, name string, entry *config.V1PluginEntry) map[string]string {
	if entry == nil {
		return map[string]string{}
	}
	pe := plugin.PluginEntry{SelfManaged: entry.SelfManaged, Mode: entry.Mode}
	if pe.ResolvedDeploymentMode() == plugin.DeploymentModeHA {
		if s.entClient != nil {
			provider := pgprovider.NewPostgresConfigProvider(s.entClient, name)
			if settings, err := provider.Load(ctx); err == nil && settings != nil {
				return settings
			}
		}
		if entry.Config != nil {
			return maps.Clone(entry.Config)
		}
		return map[string]string{}
	}
	if entry.ConfigFile != "" || len(entry.Config) > 0 {
		if settings, err := config.ResolvePluginConfig(entry.ConfigFile, entry.Config); err == nil && settings != nil {
			return settings
		}
	}
	return map[string]string{}
}

type integrationSpokeAction int

const (
	integrationSpokeNone integrationSpokeAction = iota
	integrationSpokeEnsure
	integrationSpokeRefresh
)

var errIntegrationDisabled = errors.New("integration is disabled")

// reconcileIntegrationRuntimeLocked aligns the running plugin process and its
// FanOutEventBus spoke with the persisted disabled flag in settings.yaml.
// Callers must hold lockIntegrationLifecycle(name).
//
// When settings.yaml marks the integration disabled, it removes any spoke,
// unloads the plugin (which serializes on the manager's per-plugin restart
// lock and removes supervisor tracking), and removes any spoke a second time
// so a concurrent supervisor restart hook that ran before UnloadPlugin
// acquired the restart lock cannot leave a dead spoke behind.
func reconcileIntegrationRuntimeLocked(s *Server, mgr IntegrationManager, name string, action integrationSpokeAction) error {
	if entry := installedPluginSettingsEntry(name); entry != nil && entry.Disabled {
		removeBrokerSpoke(s, name)
		err := mgr.UnloadPlugin(plugin.PluginTypeBroker, name)
		removeBrokerSpoke(s, name)
		return err
	}
	switch action {
	case integrationSpokeEnsure:
		s.ensureBrokerSpoke(mgr, name)
	case integrationSpokeRefresh:
		return s.refreshBrokerSpoke(mgr, name)
	}
	return nil
}

// handleDisableIntegration handles POST /api/v1/admin/integrations/{name}/disable.
// It persists disabled: true in settings.yaml (preserving the plugin's config
// file and secrets), removes its FanOut spoke, and stops/unloads the plugin
// process without requiring a Hub restart.
func handleDisableIntegration(s *Server, w http.ResponseWriter, r *http.Request, name string) {
	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	if mgr == nil || (!mgr.HasPlugin(plugin.PluginTypeBroker, name) && installedPluginSettingsEntry(name) == nil) {
		NotFound(w, "integration")
		return
	}

	defer lockIntegrationLifecycle(name)()

	loaded := mgr.HasPlugin(plugin.PluginTypeBroker, name)
	entry := installedPluginSettingsEntry(name)
	if !loaded && entry == nil {
		NotFound(w, "integration")
		return
	}

	// Already disabled and unloaded — reconcile any stray spoke and return idempotently.
	if !loaded && entry != nil && entry.Disabled {
		_ = reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeNone)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status":   "ok",
			"disabled": true,
		})
		return
	}

	// If the plugin was loaded without a settings.yaml entry (e.g.
	// auto-discovered from pluginsDir) and has a config_file, record that
	// config_file first so re-enabling can restore it.
	if entry == nil {
		if configFile := mgr.GetPluginConfigFile(plugin.PluginTypeBroker, name); configFile != "" {
			if err := config.AddPluginToSettings(name, configFile); err != nil {
				slog.Error("Failed to persist plugin config_file before disable", "plugin", name, "error", err)
				InternalError(w)
				return
			}
		}
	}

	// Persist disabled state before tearing down the live process so a disk
	// error leaves the running integration untouched.
	if err := config.SetPluginDisabled(name, true); err != nil {
		slog.Error("Failed to persist disabled state for integration", "plugin", name, "error", err)
		InternalError(w)
		return
	}

	if err := reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeNone); err != nil {
		slog.Error("Failed to unload integration during disable", "plugin", name, "error", err)
		InternalError(w)
		return
	}

	slog.Info("Disabled integration at runtime", "plugin", name)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":   "ok",
		"disabled": true,
	})
}

// handleEnableIntegration handles POST /api/v1/admin/integrations/{name}/enable.
// It clears disabled in settings.yaml, starts/loads the plugin using its
// preserved configuration and secrets, and wires its FanOut spoke without
// requiring a Hub restart. On startup or spoke-wiring failure it rolls back
// to the disabled state.
func handleEnableIntegration(s *Server, w http.ResponseWriter, r *http.Request, name string) {
	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	if mgr == nil || (!mgr.HasPlugin(plugin.PluginTypeBroker, name) && installedPluginSettingsEntry(name) == nil) {
		NotFound(w, "integration")
		return
	}

	defer lockIntegrationLifecycle(name)()

	loaded := mgr.HasPlugin(plugin.PluginTypeBroker, name)
	entry := installedPluginSettingsEntry(name)
	if !loaded && entry == nil {
		NotFound(w, "integration")
		return
	}

	// Already enabled and running — ensure spoke is wired and return idempotently.
	if loaded && (entry == nil || !entry.Disabled) {
		_ = reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeEnsure)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status":   "ok",
			"disabled": false,
		})
		return
	}

	wasDisabled := entry != nil && entry.Disabled
	if err := config.SetPluginDisabled(name, false); err != nil {
		slog.Error("Failed to clear disabled state for integration", "plugin", name, "error", err)
		InternalError(w)
		return
	}

	if err := config.AddPluginToMessageBrokerTypes(name); err != nil {
		slog.Warn("Failed to ensure plugin in message_broker.types", "plugin", name, "error", err)
	}

	rollback := func() {
		if wasDisabled {
			if rbErr := config.SetPluginDisabled(name, true); rbErr != nil {
				slog.Error("Failed to roll back disabled state for integration", "plugin", name, "error", rbErr)
			}
		}
		removeBrokerSpoke(s, name)
		_ = mgr.UnloadPlugin(plugin.PluginTypeBroker, name)
		removeBrokerSpoke(s, name)
	}

	if !loaded {
		// Re-read entry after clearing disabled so activateInstalledIntegration
		// sees the up-to-date settings entry.
		enableEntry := installedPluginSettingsEntry(name)
		if enableEntry == nil {
			enableEntry = entry
		}
		if err := s.activateInstalledIntegration(r.Context(), mgr, name, enableEntry); err != nil {
			slog.Error("Failed to start integration during enable; rolling back", "plugin", name, "error", err)
			rollback()
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to enable integration — check server logs for details", nil)
			return
		}
	}

	refreshErr := reconcileIntegrationRuntimeLocked(s, mgr, name, integrationSpokeRefresh)
	if refreshErr != nil {
		if hasFanOut, wired := hasBrokerSpoke(s, name); hasFanOut && !wired {
			slog.Error("Failed to wire broker spoke during enable; rolling back", "plugin", name, "error", refreshErr)
			rollback()
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to wire integration into event bus — check server logs for details", nil)
			return
		}
	}

	warnings := s.validateIntegrationWiring(name)
	if refreshErr != nil {
		warnings = append(warnings, fmt.Sprintf("plugin %q enabled, but its message routing was not fully restored: %v", name, refreshErr))
	}

	slog.Info("Enabled integration at runtime", "plugin", name)
	resp := map[string]interface{}{
		"status":   "ok",
		"disabled": false,
	}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	writeJSON(w, http.StatusOK, resp)
}

type boundIntegrationState struct {
	ActiveConversations int
	TriggerSources      int
}

func integrationSurface(name string, entry *config.V1PluginEntry) string {
	if kp := lookupKnownPlugin(name); kp != nil && kp.Platform != "" {
		return kp.Platform
	}
	if entry != nil && entry.Surface != "" {
		return entry.Surface
	}
	return name
}

func isExternalConversationSurface(surface string) bool {
	switch surface {
	case "discord", "slack", "telegram", "gchat", "teams":
		return true
	default:
		return false
	}
}

func chatLinkProviderForPlugin(name string) (chatlinkcode.Provider, bool) {
	switch name {
	case "telegram":
		return chatlinkcode.ProviderTelegram, true
	case "discord":
		return chatlinkcode.ProviderDiscord, true
	case "teams":
		return chatlinkcode.ProviderTeams, true
	case "slack":
		return chatlinkcode.ProviderSlack, true
	default:
		return "", false
	}
}

// countBoundIntegrationState counts active Hub conversations and enabled
// project-level chat trigger sources associated with an external chat surface.
// Active conversations are non-deleted, non-archived rows with
// drift_state == "active" (or empty). Trigger sources count distinct projects
// that have an active conversation on this surface whose kind (group/direct)
// is enabled in chat_trigger_project_sources.
func countBoundIntegrationState(ctx context.Context, s *Server, surface string) (boundIntegrationState, error) {
	var state boundIntegrationState
	if s.store == nil || !isExternalConversationSurface(surface) {
		return state, nil
	}

	projectSources := make(map[string]*store.ChatTriggerProjectSource)
	boundTriggerProjects := make(map[string]struct{})

	opts := store.ListOptions{Limit: 200, SkipTotalCount: true}
	for {
		page, err := s.store.ListConversations(ctx, store.ConversationFilter{
			Surface:  surface,
			Archived: store.ArchivedInclude,
		}, opts)
		if err != nil {
			return state, err
		}
		for i := range page.Items {
			conv := &page.Items[i]
			isActive := conv.ArchivedAt == nil && (conv.DriftState == "" || conv.DriftState == "active")
			if !isActive {
				continue
			}
			state.ActiveConversations++
			if conv.ProjectID == nil || *conv.ProjectID == "" {
				continue
			}
			projID := *conv.ProjectID
			if _, alreadyCounted := boundTriggerProjects[projID]; alreadyCounted {
				continue
			}
			src, cached := projectSources[projID]
			if !cached {
				var sErr error
				src, sErr = s.store.GetChatTriggerProjectSource(ctx, projID)
				if sErr != nil {
					if errors.Is(sErr, store.ErrNotFound) {
						projectSources[projID] = nil
						continue
					}
					return state, sErr
				}
				projectSources[projID] = src
			}
			if src == nil {
				continue
			}
			if (conv.Kind == "group" && src.GroupEnabled) || (conv.Kind == "direct" && src.DirectEnabled) {
				boundTriggerProjects[projID] = struct{}{}
			}
		}
		if page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}
	state.TriggerSources = len(boundTriggerProjects)
	return state, nil
}

// deletePluginBrokerRow revokes the deterministic plugin-<name> runtime broker
// row and its associated broker_secrets HMAC key if it belongs to this plugin.
func deletePluginBrokerRow(ctx context.Context, s *Server, name string) (bool, error) {
	if s.store == nil {
		return false, nil
	}
	brokerID := uuid.NewSHA1(pluginBrokerNS, []byte("plugin-broker-"+name)).String()
	existing, err := s.store.GetRuntimeBroker(ctx, brokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if existing.Labels[pluginBrokerLabel] != name {
		slog.WarnContext(ctx, "Refusing to delete non-plugin broker row at deterministic plugin broker ID",
			"plugin", name, "brokerId", brokerID)
		return false, nil
	}
	if err := s.store.DeleteRuntimeBroker(ctx, brokerID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// removeIntegrationRegularFile deletes a single regular file directly inside
// dirPath using scionfs (refusing symlinks, reparse points, and directories).
// Returns (false, nil) if the directory or file does not exist.
func removeIntegrationRegularFile(dirPath, fileName string) (bool, error) {
	dir, err := scionfs.Open(dirPath, scionfs.Options{
		Policy: scionfs.PolicyPrivateState,
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = dir.Close() }()

	if err := dir.RemoveRegularFile(fileName); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// handleDeleteIntegration handles DELETE /api/v1/admin/integrations/{name}.
//
// It removes (or unregisters, for self-managed integrations) an installed chat
// integration: stops/unloads the plugin and removes its FanOut spoke, deletes
// Hub-scoped integration secrets, revokes the plugin-<name> broker/HMAC row,
// evicts pending chat_link_codes, deletes HA integration_configs if Postgres,
// removes Hub-managed host files (config file and ~/.scion/plugins/broker
// binary, never $PATH binaries or self-managed bootstrap configs), and removes
// the settings.yaml + message_broker.types entries last so any partial failure
// remains retryable via DELETE.
//
// If active Hub conversations or enabled project chat trigger sources exist
// for the integration's surface and ?force=true is not set, it returns
// 409 Conflict describing the bound state. With ?force=true, the integration is
// removed while preserving bound conversations, messages, and chat trigger
// project source configuration.
func handleDeleteIntegration(s *Server, w http.ResponseWriter, r *http.Request, name string) {
	if !plugin.IsValidPluginName(name) {
		NotFound(w, "integration")
		return
	}

	force := false
	if rawForce := strings.TrimSpace(r.URL.Query().Get("force")); rawForce != "" {
		parsed, err := strconv.ParseBool(rawForce)
		if err != nil {
			ValidationError(w, "invalid force query parameter: must be a boolean", map[string]interface{}{
				"field": "force",
			})
			return
		}
		force = parsed
	}

	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	defer lockIntegrationLifecycle(name)()

	pluginsDir, pluginsDirErr := plugin.DefaultPluginsDir()
	loaded := mgr != nil && mgr.HasPlugin(plugin.PluginTypeBroker, name)
	entry := installedPluginSettingsEntry(name)
	hasBinary := pluginsDirErr == nil && hasValidPluginBinary(pluginsDir, name)

	if !loaded && entry == nil && !hasBinary {
		NotFound(w, "integration")
		return
	}

	mu := acquirePluginBuildLock(name)
	if mu == nil {
		writeError(w, http.StatusConflict, ErrCodeConflict,
			"a build is already in progress for this integration", nil)
		return
	}
	defer releasePluginBuildLock(name)

	kp := lookupKnownPlugin(name)
	selfManaged := (kp != nil && kp.SelfManaged) ||
		(entry != nil && (entry.SelfManaged || entry.Mode == "self-managed")) ||
		(mgr != nil && mgr.IsSelfManaged(plugin.PluginTypeBroker, name))
	surface := integrationSurface(name, entry)

	ctx := r.Context()
	bound, err := countBoundIntegrationState(ctx, s, surface)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to check bound chat state before removing integration",
			"plugin", name, "surface", surface, "error", err)
		InternalError(w)
		return
	}

	if (bound.ActiveConversations > 0 || bound.TriggerSources > 0) && !force {
		writeError(w, http.StatusConflict, ErrCodeConflict,
			fmt.Sprintf("Integration %q has active bound chat state (%d active conversation(s), %d chat trigger source(s)); pass ?force=true to remove the integration while preserving chat history and chat trigger sources",
				name, bound.ActiveConversations, bound.TriggerSources),
			map[string]interface{}{
				"integration":          name,
				"surface":              surface,
				"active_conversations": bound.ActiveConversations,
				"trigger_sources":      bound.TriggerSources,
				"force_required":       true,
			})
		return
	}

	// Step 1: Stop and unload runtime + FanOut spoke first so no live plugin
	// process continues authenticating or writing config during cleanup.
	removeBrokerSpoke(s, name)
	if mgr != nil {
		if err := mgr.UnloadPlugin(plugin.PluginTypeBroker, name); err != nil {
			slog.ErrorContext(ctx, "Failed to unload integration during removal", "plugin", name, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to stop and unload integration; the integration remains registered so retrying DELETE will complete cleanup", nil)
			return
		}
	}
	removeBrokerSpoke(s, name)

	// Step 2: Revoke Hub-scoped secrets, broker HMAC identity, pending link
	// codes, and HA Postgres config rows (all idempotent).
	secretsDeleted, err := deleteChatIntegrationSecrets(ctx, s, name)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete integration secrets during removal", "plugin", name, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to delete integration secrets; the integration remains registered so retrying DELETE will complete cleanup", nil)
		return
	}

	brokerRevoked, err := deletePluginBrokerRow(ctx, s, name)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to revoke plugin broker identity during removal", "plugin", name, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to revoke integration broker credentials; the integration remains registered so retrying DELETE will complete cleanup", nil)
		return
	}

	if provider, ok := chatLinkProviderForPlugin(name); ok && s.entClient != nil {
		if _, err := NewChatLinkStore(s.entClient).DeletePendingByProvider(ctx, provider); err != nil {
			slog.ErrorContext(ctx, "Failed to evict pending chat link codes during removal", "plugin", name, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to clear pending chat link codes; the integration remains registered so retrying DELETE will complete cleanup", nil)
			return
		}
	}

	if s.IsPostgres() && s.entClient != nil {
		if err := pgprovider.NewPostgresConfigProvider(s.entClient, name).Delete(ctx); err != nil {
			slog.ErrorContext(ctx, "Failed to delete HA integration config row during removal", "plugin", name, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to delete integration database configuration; the integration remains registered so retrying DELETE will complete cleanup", nil)
			return
		}
	}

	// Step 3: Remove Hub-managed host files before removing settings.yaml so
	// an unreferenced binary in ~/.scion/plugins/broker cannot be
	// auto-discovered on restart if binary deletion fails.
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		slog.ErrorContext(ctx, "Failed to resolve global config directory during removal", "plugin", name, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to resolve Hub configuration directory; retrying DELETE will complete cleanup", nil)
		return
	}

	configFileName := "scion-" + name + ".yaml"
	if selfManaged {
		// Preserve operator-managed bootstrap config (~/.scion/scion-<name>.yaml);
		// remove only the Hub-managed flat admin config.
		configFileName = "scion-" + name + "-admin.yaml"
	}
	configRemoved, err := removeIntegrationRegularFile(globalDir, configFileName)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to remove integration config file", "plugin", name, "file", configFileName, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to remove Hub-managed integration config file; the integration remains registered so retrying DELETE will complete cleanup", nil)
		return
	}

	binaryRemoved := false
	if !selfManaged && pluginsDirErr == nil && pluginsDir != "" {
		brokerBinDir := filepath.Join(pluginsDir, plugin.PluginTypeBroker)
		binaryFileName := plugin.PluginBinaryPrefix + name
		binaryRemoved, err = removeIntegrationRegularFile(brokerBinDir, binaryFileName)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to remove Hub-managed plugin binary", "plugin", name, "file", binaryFileName, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to remove Hub-managed plugin binary; the integration remains registered so retrying DELETE will complete cleanup", nil)
			return
		}
	}

	// Step 4: Remove settings.yaml and message_broker.types entries last so
	// any earlier failure leaves the integration discoverable and retryable.
	if err := config.RemovePluginFromSettings(name); err != nil {
		slog.ErrorContext(ctx, "Failed to remove integration from settings.yaml", "plugin", name, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to remove integration from settings.yaml; retrying DELETE will complete cleanup", nil)
		return
	}

	mutationType := "integration.delete"
	if selfManaged {
		mutationType = "integration.unregister"
	}
	beforeSummary, _ := json.Marshal(map[string]any{
		"name":                 name,
		"self_managed":         selfManaged,
		"force":                force,
		"active_conversations": bound.ActiveConversations,
		"trigger_sources":      bound.TriggerSources,
		"secrets_deleted":      secretsDeleted,
		"broker_revoked":       brokerRevoked,
		"config_removed":       configRemoved,
		"binary_removed":       binaryRemoved,
	})
	s.emitMutationAuditSync(ctx, &store.MutationAuditRecord{
		MutationType:  mutationType,
		TargetType:    "integration",
		TargetID:      name,
		BeforeSummary: string(beforeSummary),
	})

	slog.InfoContext(ctx, "Removed integration",
		"plugin", name,
		"self_managed", selfManaged,
		"force", force,
		"secrets_deleted", secretsDeleted,
		"broker_revoked", brokerRevoked,
		"config_removed", configRemoved,
		"binary_removed", binaryRemoved,
	)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":       "ok",
		"name":         name,
		"self_managed": selfManaged,
		"forced":       force,
		"preserved": map[string]int{
			"active_conversations": bound.ActiveConversations,
			"trigger_sources":      bound.TriggerSources,
		},
	})
}

// requirePostgres is a feature gate for Mode 3 (HA) endpoints that require
// Postgres. Returns true if the check passed and the handler can proceed.
// Returns false if the response has been written (409).
func (s *Server) requirePostgres(w http.ResponseWriter) bool {
	if s.IsPostgres() {
		return true
	}
	writeJSON(w, http.StatusConflict, map[string]string{
		"error": "Mode 3 (HA) features require PostgreSQL. Configure database.driver: postgres in settings.",
	})
	return false
}

// isHAIntegration reports whether the named integration is running in HA
// (Mode 3) deployment mode.
func (s *Server) isHAIntegration(mgr IntegrationManager, name string) bool {
	return mgr.GetDeploymentMode("broker", name) == plugin.DeploymentModeHA
}

// handleGetUpdateStatus handles GET .../update/{id} and GET .../update/latest.
func (s *Server) handleGetUpdateStatus(w http.ResponseWriter, r *http.Request, name, updateRef string) {
	if !s.requirePostgres(w) {
		return
	}

	client := s.entClient
	if client == nil {
		InternalError(w)
		return
	}

	ctx := r.Context()
	var row *ent.IntegrationUpdate
	var err error

	if updateRef == "latest" {
		row, err = client.IntegrationUpdate.
			Query().
			Where(integrationupdate.IntegrationEQ(name)).
			Order(integrationupdate.ByCreateTime(entsql.OrderDesc())).
			First(ctx)
	} else {
		uid, parseErr := uuid.Parse(updateRef)
		if parseErr != nil {
			BadRequest(w, "invalid update id")
			return
		}
		row, err = client.IntegrationUpdate.
			Query().
			Where(
				integrationupdate.IDEQ(uid),
				integrationupdate.IntegrationEQ(name),
			).
			Only(ctx)
	}

	if err != nil {
		if ent.IsNotFound(err) {
			NotFound(w, "update")
			return
		}
		slog.Error("Failed to query integration update", "integration", name, "ref", updateRef, "error", err)
		InternalError(w)
		return
	}

	writeJSON(w, http.StatusOK, integrationUpdateToResponse(row))
}

func integrationUpdateToResponse(row *ent.IntegrationUpdate) IntegrationUpdateResponse {
	return IntegrationUpdateResponse{
		ID:          row.ID.String(),
		Integration: row.Integration,
		State:       string(row.State),
		Detail:      row.Detail,
		NewVersion:  row.NewVersion,
		RequestedBy: row.RequestedBy,
		CreatedAt:   row.CreateTime.UTC().Format("2006-01-02T15:04:05Z"),
		UpdatedAt:   row.UpdateTime.UTC().Format("2006-01-02T15:04:05Z"),
	}
}

// handleUpdateIntegrationHA handles POST .../update for HA integrations.
// It inserts an integration_updates row in "requested" state, fires a NOTIFY,
// and returns 202 with the update_id for polling.
func (s *Server) handleUpdateIntegrationHA(w http.ResponseWriter, r *http.Request, name string) {
	if !s.requirePostgres(w) {
		return
	}

	client := s.entClient
	if client == nil {
		InternalError(w)
		return
	}

	// Reject if a non-terminal update already exists for this integration.
	ctx := r.Context()
	existingCount, err := client.IntegrationUpdate.Query().
		Where(
			integrationupdate.IntegrationEQ(name),
			integrationupdate.StateNotIn(
				integrationupdate.StateCompleted,
				integrationupdate.StateFailed,
			),
		).
		Count(ctx)
	if err != nil {
		slog.Error("Failed to check for pending updates", "integration", name, "error", err)
		InternalError(w)
		return
	}
	if existingCount > 0 {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "An update is already in progress for this integration",
		})
		return
	}

	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()

	// Capture pre-update version so completion detection can compare.
	preUpdateVersion := ""
	if mgr != nil {
		if version, _, _, err := mgr.BrokerInfo(name); err == nil {
			preUpdateVersion = version
		}
	}

	user := GetUserIdentityFromContext(ctx)
	requestedBy := ""
	if user != nil {
		requestedBy = user.ID()
	}

	tx, err := client.Tx(ctx)
	if err != nil {
		slog.Error("Failed to begin transaction for integration update", "integration", name, "error", err)
		InternalError(w)
		return
	}
	defer func() { _ = tx.Rollback() }()

	create := tx.IntegrationUpdate.
		Create().
		SetIntegration(name).
		SetState(integrationupdate.StateRequested).
		SetRequestedBy(requestedBy)
	if preUpdateVersion != "" {
		create = create.SetDetail("pre_update_version=" + preUpdateVersion)
	}

	row, err := create.Save(ctx)
	if err != nil {
		slog.Error("Failed to create integration update request", "integration", name, "error", err)
		InternalError(w)
		return
	}

	signal := AdminSignal{
		Integration: name,
		Kind:        "update",
		ID:          row.ID.String(),
	}
	if err := publishAdminSignalTx(ctx, tx, signal); err != nil {
		slog.Warn("Failed to NOTIFY integration update", "integration", name, "error", err)
	}

	if err := tx.Commit(); err != nil {
		slog.Error("Failed to commit integration update transaction", "integration", name, "error", err)
		InternalError(w)
		return
	}

	// Start poll-based completion detection.
	s.startUpdateTracking(name, row.ID.String(), preUpdateVersion)

	writeJSON(w, http.StatusAccepted, map[string]string{
		"update_id": row.ID.String(),
	})
}
