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

package plugin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	goplugin "github.com/hashicorp/go-plugin"
	"github.com/hashicorp/go-plugin/runner"
)

// ensurePluginTypeDir creates <pluginsDir>/<pluginType> through scionfs under
// PolicyPrivateState (matching plugin discovery's trust policy).
func ensurePluginTypeDir(pluginsDir, pluginType string) error {
	cleanPlugins := filepath.Clean(pluginsDir)
	parent := filepath.Dir(cleanPlugins)
	if _, err := os.Lstat(parent); errors.Is(err, fs.ErrNotExist) {
		grandParent := filepath.Dir(parent)
		d, err := scionfs.OpenCreate(
			grandParent,
			path.Join(filepath.Base(parent), filepath.Base(cleanPlugins), pluginType),
			0o755,
			pluginDirOptions(),
		)
		if err != nil {
			return err
		}
		return d.Close()
	}
	d, err := scionfs.OpenCreate(
		parent,
		path.Join(filepath.Base(cleanPlugins), pluginType),
		0o755,
		pluginDirOptions(),
	)
	if err != nil {
		return err
	}
	return d.Close()
}

// Manager owns the lifecycle of all loaded plugins.
// It handles discovery, loading, dispensing, and shutdown of plugin processes.
type Manager struct {
	clients         map[string]*goplugin.Client // "type:name" -> client
	dispensed       map[string]interface{}      // "type:name" -> dispensed interface (cached)
	selfManaged     map[string]bool             // "type:name" -> true if self-managed
	grpcAdapters    map[string]GRPCBrokerClient // "type:name" -> gRPC adapter
	configs         map[string]DiscoveredPlugin // "type:name" -> original config (for reconnection)
	configFiles     map[string]string           // "type:name" -> config file path (immutable after load)
	pluginEntries   map[string]PluginEntry      // "type:name" -> original PluginEntry (for mode resolution)
	pluginsDir      string                      // user plugins directory passed to LoadAll/LoadOne
	mu              sync.RWMutex
	logger          *slog.Logger
	brokerCallbacks *HostCallbacksForwarder // lazily-wired host callbacks for broker plugins

	// stopping is set once the owner starts shutting down (BeginShutdown or
	// Shutdown). From then on a plugin process exit is expected and is not
	// logged as an error (ptone/scion#4869).
	stopping atomic.Bool

	// sup supervises the loaded broker plugins (see StartSupervisor).
	sup *supervisor
	// restartLocks holds a *sync.Mutex per "type:name" that serializes
	// supervisor restarts with the admin restart and update paths.
	restartLocks sync.Map

	// NewGRPCBrokerAdapter creates a GRPCBrokerClient for a given plugin entry.
	// Injected at startup to avoid an import cycle with pkg/plugin/grpcbroker.
	NewGRPCBrokerAdapter func(entry PluginEntry, logger *slog.Logger) (GRPCBrokerClient, error)
}

// NewManager creates a new plugin manager.
func NewManager(logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		clients:         make(map[string]*goplugin.Client),
		dispensed:       make(map[string]interface{}),
		selfManaged:     make(map[string]bool),
		grpcAdapters:    make(map[string]GRPCBrokerClient),
		configs:         make(map[string]DiscoveredPlugin),
		configFiles:     make(map[string]string),
		pluginEntries:   make(map[string]PluginEntry),
		logger:          logger,
		brokerCallbacks: &HostCallbacksForwarder{},
		sup:             newSupervisor(),
	}
}

// SetBrokerHostCallbacks sets the HostCallbacks implementation that broker
// plugins can use to request/cancel subscriptions. Typically called after the
// MessageBrokerProxy is created, which implements HostCallbacks.
func (m *Manager) SetBrokerHostCallbacks(cb HostCallbacks) {
	m.brokerCallbacks.Set(cb)
}

// HostCallbacksForwarder lazily forwards HostCallbacks calls to a target
// implementation. It is created immediately with the Manager but the target
// is set later (after the MessageBrokerProxy is created). Calls made before
// the target is set return an error.
type HostCallbacksForwarder struct {
	mu sync.RWMutex
	cb HostCallbacks
}

// Set wires the forwarder to the real HostCallbacks implementation.
func (f *HostCallbacksForwarder) Set(cb HostCallbacks) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cb = cb
}

func (f *HostCallbacksForwarder) RequestSubscription(pattern string) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.cb == nil {
		return fmt.Errorf("host callbacks not yet available")
	}
	return f.cb.RequestSubscription(pattern)
}

func (f *HostCallbacksForwarder) CancelSubscription(pattern string) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.cb == nil {
		return fmt.Errorf("host callbacks not yet available")
	}
	return f.cb.CancelSubscription(pattern)
}

// LoadAll discovers and loads all plugins from the given configuration and plugins directory.
func (m *Manager) LoadAll(cfg PluginsConfig, pluginsDir string) error {
	if pluginsDir != "" {
		m.mu.Lock()
		m.pluginsDir = pluginsDir
		m.mu.Unlock()
	}

	// Handle gRPC mode entries before standard discovery.
	for name, entry := range cfg.Broker {
		if entry.Disabled {
			continue
		}
		if entry.ResolvedDeploymentMode() == DeploymentModeHA {
			if err := m.loadGRPCPlugin(PluginTypeBroker, name, entry); err != nil {
				m.logger.Error("Failed to load gRPC plugin",
					"name", name,
					"address", entry.Address,
					"error", err,
				)
			}
		}
	}

	discovered := DiscoverPlugins(cfg, pluginsDir, m.logger)

	for _, dp := range discovered {
		// Skip entries already loaded as gRPC plugins.
		key := dp.Type + ":" + dp.Name
		m.mu.RLock()
		_, isGRPC := m.grpcAdapters[key]
		m.mu.RUnlock()
		if isGRPC {
			continue
		}

		if err := m.loadPlugin(dp); err != nil {
			m.logger.Error("Failed to load plugin",
				"type", dp.Type,
				"name", dp.Name,
				"path", dp.Path,
				"error", err,
			)
			continue
		}
		m.logger.Info("Loaded plugin",
			"type", dp.Type,
			"name", dp.Name,
			"path", dp.Path,
		)
	}

	return nil
}

// LoadOne loads a single plugin by type and name from the given configuration.
func (m *Manager) LoadOne(pluginType, name string, entry PluginEntry, pluginsDir string) error {
	if entry.Surface != "" {
		if err := messaging.ValidateSurface(entry.Surface); err != nil {
			return fmt.Errorf("plugin %s/%s: %w", pluginType, name, err)
		}
	}
	lock := m.restartLock(pluginType + ":" + name)
	lock.Lock()
	defer lock.Unlock()
	if pluginsDir != "" {
		m.mu.Lock()
		m.pluginsDir = pluginsDir
		m.mu.Unlock()
	}
	if entry.ConfigFile != "" {
		if entry.Config == nil {
			entry.Config = make(map[string]string)
		}
		entry.Config["config_file"] = entry.ConfigFile
	}
	if entry.ResolvedDeploymentMode() == DeploymentModeHA {
		return m.loadGRPCPlugin(pluginType, name, entry)
	}
	if entry.SelfManaged || entry.ResolvedDeploymentMode() == DeploymentModeExternal {
		return m.loadPlugin(DiscoveredPlugin{
			Name:        name,
			Type:        pluginType,
			Config:      entry.Config,
			FromConfig:  true,
			SelfManaged: true,
			Address:     entry.Address,
			Surface:     entry.Surface,
		})
	}
	path, explicit := resolvePluginPath(name, pluginType, entry.Path, pluginsDir, m.logger)
	if path == "" {
		return fmt.Errorf("plugin binary not found: %s/%s", pluginType, name)
	}
	return m.loadPlugin(DiscoveredPlugin{
		Name:         name,
		Type:         pluginType,
		Path:         path,
		ExplicitPath: explicit,
		Config:       entry.Config,
		FromConfig:   true,
		Surface:      entry.Surface,
		EnvAllowlist: slices.Clone(entry.EnvAllowlist),
	})
}

// loadGRPCPlugin creates a GRPCBrokerClient for a plugin configured with mode: grpc.
func (m *Manager) loadGRPCPlugin(pluginType, name string, entry PluginEntry) error {
	if entry.Surface != "" {
		if err := messaging.ValidateSurface(entry.Surface); err != nil {
			return fmt.Errorf("plugin %s/%s: %w", pluginType, name, err)
		}
	}
	if entry.Address == "" {
		return fmt.Errorf("address is required for gRPC mode plugin %s/%s", pluginType, name)
	}
	if m.NewGRPCBrokerAdapter == nil {
		return fmt.Errorf("gRPC broker adapter factory not configured")
	}

	adapter, err := m.NewGRPCBrokerAdapter(entry, m.logger)
	if err != nil {
		return fmt.Errorf("create gRPC adapter for %s/%s: %w", pluginType, name, err)
	}

	key := pluginType + ":" + name
	m.mu.Lock()
	if old, ok := m.grpcAdapters[key]; ok {
		_ = old.Close()
	}
	m.grpcAdapters[key] = adapter
	m.pluginEntries[key] = entry
	if entry.ConfigFile != "" {
		m.configFiles[key] = entry.ConfigFile
	} else {
		delete(m.configFiles, key)
	}
	m.mu.Unlock()

	m.logger.Info("Loaded gRPC plugin",
		"type", pluginType, "name", name, "address", entry.Address)
	return nil
}

// loadPlugin starts a plugin process (or connects to a self-managed one),
// configures it with dp.Config and stores its client. A loaded broker
// plugin is supervised as running.
func (m *Manager) loadPlugin(dp DiscoveredPlugin) error {
	if err := m.loadPluginWithConfig(dp, dp.Config); err != nil {
		return err
	}
	if dp.Type == PluginTypeBroker {
		m.supervisedLoaded(dp.Type + ":" + dp.Name)
	}
	return nil
}

// loadPluginWithConfig is loadPlugin, except that the plugin is configured
// with cfg while dp (with its own Config) is what is stored for the key.
// It does not update the supervision state.
func (m *Manager) loadPluginWithConfig(dp DiscoveredPlugin, cfg map[string]string) error {
	if dp.Surface != "" {
		if err := messaging.ValidateSurface(dp.Surface); err != nil {
			return fmt.Errorf("plugin %s/%s: %w", dp.Type, dp.Name, err)
		}
	}
	var protocolVersion uint
	var pluginMap map[string]goplugin.Plugin

	switch dp.Type {
	case PluginTypeBroker:
		protocolVersion = BrokerPluginProtocolVersion
		pluginMap = map[string]goplugin.Plugin{
			BrokerPluginName: &BrokerPlugin{HostCallbacks: m.brokerCallbacks},
		}
	default:
		return fmt.Errorf("unknown plugin type: %s", dp.Type)
	}

	var client *goplugin.Client
	if dp.SelfManaged {
		client = m.loadSelfManagedPlugin(dp, protocolVersion, pluginMap)
	} else {
		cmd := exec.Command(dp.Path)
		cmd.Env = buildPluginEnv(dp.Name, dp.EnvAllowlist, os.LookupEnv, m.logger)
		client = goplugin.NewClient(&goplugin.ClientConfig{
			HandshakeConfig: goplugin.HandshakeConfig{
				ProtocolVersion:  protocolVersion,
				MagicCookieKey:   MagicCookieKey,
				MagicCookieValue: MagicCookieValue,
			},
			Plugins:     pluginMap,
			Cmd:         cmd,
			SkipHostEnv: true,
			Logger:      newHclogAdapter(m.logger, m.stopping.Load),
		})
	}

	// Connect to the plugin and dispense its interface, bounded so that a
	// session that hangs right after the dial cannot block the caller (a
	// restart attempt holds the plugin's restart lock).
	var dispenseName string
	switch dp.Type {
	case PluginTypeBroker:
		dispenseName = BrokerPluginName
	}
	type dispenseResult struct {
		raw interface{}
		err error
	}
	res := make(chan dispenseResult, 1)
	go func() {
		rpcClient, err := client.Client()
		if err != nil {
			res <- dispenseResult{err: fmt.Errorf("failed to connect to plugin %s/%s: %w", dp.Type, dp.Name, err)}
			return
		}
		raw, err := rpcClient.Dispense(dispenseName)
		if err != nil {
			res <- dispenseResult{err: fmt.Errorf("failed to dispense plugin %s/%s: %w", dp.Type, dp.Name, err)}
			return
		}
		res <- dispenseResult{raw: raw}
	}()
	var raw interface{}
	timer := time.NewTimer(restartStepTimeout)
	select {
	case r := <-res:
		timer.Stop()
		if r.err != nil {
			m.discardClient(dp.Type+":"+dp.Name, client, nil, dp.SelfManaged, false)
			return r.err
		}
		raw = r.raw
	case <-timer.C:
		m.discardClient(dp.Type+":"+dp.Name, client, nil, dp.SelfManaged, false)
		// A connect that succeeds later must not leave a live dispensed
		// connection behind.
		go func() {
			if r := <-res; r.raw != nil {
				if bc, ok := r.raw.(*BrokerRPCClient); ok {
					bc.discard()
				}
			}
		}()
		return fmt.Errorf("plugin %s/%s did not connect within %v", dp.Type, dp.Name, restartStepTimeout)
	}

	// For broker plugins, configure them immediately
	if dp.Type == PluginTypeBroker {
		if brokerClient, ok := raw.(*BrokerRPCClient); ok {
			brokerClient.onTransportError = m.transportErrorHandler(dp.Type + ":" + dp.Name)
			config := cfg
			if config == nil {
				config = make(map[string]string)
			}
			if brokerClient.hostCallbacksAvailable {
				config[hostCallbacksConfigKey] = "true"
			}
			if err := brokerClient.configureWithin(config, restartStepTimeout); err != nil {
				m.discardClient(dp.Type+":"+dp.Name, client, raw, dp.SelfManaged, false)
				return fmt.Errorf("failed to configure broker plugin %s: %w", dp.Name, err)
			}
		}
	}

	key := dp.Type + ":" + dp.Name
	m.mu.Lock()
	if m.stopping.Load() {
		// Shutdown has begun (and may already have reset the maps): do
		// not store a client it will never stop.
		m.mu.Unlock()
		m.discardClient(dp.Type+":"+dp.Name, client, raw, dp.SelfManaged, false)
		return fmt.Errorf("plugin manager is shutting down; not storing plugin %s/%s", dp.Type, dp.Name)
	}
	// Take out any existing client with the same key; it is discarded
	// below, outside the lock.
	existing, existingRaw := m.clients[key], m.dispensed[key]
	existingSelf := m.selfManaged[key]
	m.clients[key] = client
	m.selfManaged[key] = dp.SelfManaged
	m.configs[key] = dp
	if cf := dp.Config["config_file"]; cf != "" {
		m.configFiles[key] = cf
	} else {
		delete(m.configFiles, key)
	}
	// Cache the dispensed interface so subsequent Get() calls don't
	// trigger a second Dispense (which would start another AcceptAndServe
	// on the same MuxBroker stream ID, causing a timeout).
	m.dispensed[key] = raw
	m.mu.Unlock()

	if existing != nil {
		m.discardClient(key, existing, existingRaw, existingSelf, true)
	}
	return nil
}

// loadSelfManagedPlugin creates a go-plugin client that connects to an
// already-running plugin process at the configured address. The Hub does not
// own the process — Kill() will not terminate it.
func (m *Manager) loadSelfManagedPlugin(dp DiscoveredPlugin, protocolVersion uint, pluginMap map[string]goplugin.Plugin) *goplugin.Client {
	addr, err := net.ResolveTCPAddr("tcp", dp.Address)
	if err != nil {
		addr = &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0}
		m.logger.Warn("Failed to resolve self-managed plugin address",
			"address", dp.Address, "error", err)
	}

	pluginAddr := addr // capture for closure
	return goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig: goplugin.HandshakeConfig{
			ProtocolVersion:  protocolVersion,
			MagicCookieKey:   MagicCookieKey,
			MagicCookieValue: MagicCookieValue,
		},
		Plugins: pluginMap,
		Reattach: &goplugin.ReattachConfig{
			Protocol:        goplugin.ProtocolNetRPC,
			ProtocolVersion: int(protocolVersion),
			Addr:            pluginAddr,
			Test:            true, // Prevents Kill() from terminating the process
			ReattachFunc: func() (runner.AttachedRunner, error) {
				return &selfManagedRunner{id: dp.Name}, nil
			},
		},
		Logger: newHclogAdapter(m.logger, m.stopping.Load),
	})
}

// selfManagedRunner implements runner.AttachedRunner for self-managed plugins.
// It is a no-op runner that does not own or manage the plugin process.
type selfManagedRunner struct {
	id string
}

func (r *selfManagedRunner) Wait(_ context.Context) error { return nil }
func (r *selfManagedRunner) Kill(_ context.Context) error { return nil }
func (r *selfManagedRunner) ID() string                   { return r.id }

func (r *selfManagedRunner) PluginToHost(pluginNet, pluginAddr string) (string, string, error) {
	return pluginNet, pluginAddr, nil
}

func (r *selfManagedRunner) HostToPlugin(hostNet, hostAddr string) (string, string, error) {
	return hostNet, hostAddr, nil
}

// Get returns the dispensed plugin interface for the given type and name.
// It returns a cached instance from loadPlugin if available, avoiding a
// second Dispense call that would create a duplicate MuxBroker AcceptAndServe.
func (m *Manager) Get(pluginType, name string) (interface{}, error) {
	key := pluginType + ":" + name
	m.mu.RLock()
	cached, hasCached := m.dispensed[key]
	_, ok := m.clients[key]
	m.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("plugin not loaded: %s/%s", pluginType, name)
	}

	if hasCached {
		return cached, nil
	}

	// Fallback: dispense fresh (should not normally happen since loadPlugin
	// always caches, but keeps the API robust).
	m.logger.Warn("dispensing plugin without cache (unexpected)",
		"type", pluginType, "name", name)

	client := m.clients[key]
	rpcClient, err := client.Client()
	if err != nil {
		return nil, fmt.Errorf("failed to get RPC client for %s/%s: %w", pluginType, name, err)
	}

	var dispenseName string
	switch pluginType {
	case PluginTypeBroker:
		dispenseName = BrokerPluginName
	default:
		return nil, fmt.Errorf("unknown plugin type: %s", pluginType)
	}

	return rpcClient.Dispense(dispenseName)
}

// Reconnect reloads a self-managed plugin by establishing a fresh connection
// to its RPC address. This is used when a self-managed plugin process restarts
// and the existing connection is dead. The plugin is configured with the
// config from the BrokerConfigProvider when one is set (otherwise its stored
// config), and the restart hooks run afterwards so the fan-out spoke uses
// the new connection.
func (m *Manager) Reconnect(pluginType, name string) error {
	key := pluginType + ":" + name
	lock := m.restartLock(key)
	lock.Lock()
	defer lock.Unlock()

	m.mu.RLock()
	dp, ok := m.configs[key]
	old := m.clients[key]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("no stored config for plugin %s/%s (not self-managed?)", pluginType, name)
	}
	cfg := dp.Config
	m.sup.mu.Lock()
	provider := m.sup.provider
	m.sup.mu.Unlock()
	if provider != nil {
		pctx, cancel := context.WithTimeout(context.Background(), restartStepTimeout)
		resolved, err := provider(pctx, name)
		cancel()
		if err != nil {
			return fmt.Errorf("resolve config for plugin %s/%s: %w", pluginType, name, err)
		}
		cfg = resolved
	}
	m.logger.Info("Reconnecting to self-managed plugin",
		"type", pluginType, "name", name, "address", dp.Address)
	m.replaceClient(key, old, true)
	if err := m.loadPluginWithConfig(dp, cfg); err != nil {
		return err
	}
	if m.stopping.Load() {
		return fmt.Errorf("plugin manager is shutting down")
	}
	if err := m.runRestartHooksWithin(name, restartStepTimeout); err != nil {
		// The new connection is up but its spoke is not refreshed: leave
		// it to the supervisor, which replaces it with backoff.
		// Counted as an attempt, like a supervisor attempt.
		m.sup.mu.Lock()
		attempt := 0
		if sp, ok := m.sup.plugins[key]; ok {
			sp.status.Attempt++
			attempt = sp.status.Attempt
		}
		m.sup.mu.Unlock()
		m.attemptFailed(key, attempt, fmt.Errorf("restart hook: %w", err))
		return err
	}
	m.supervisedLoaded(key)
	return nil
}

// GetBroker returns an eventbus.EventBus backed by the named broker plugin.
// A lost connection to a hub-managed or self-managed plugin is recovered by
// the supervisor (see StartSupervisor), whose restart hooks replace the
// fan-out spoke. For gRPC mode plugins, it returns the GRPCBrokerAdapter
// directly (which has its own reconnection logic).
func (m *Manager) GetBroker(name string) (eventbus.EventBus, error) {
	key := PluginTypeBroker + ":" + name
	m.mu.RLock()
	adapter, isGRPC := m.grpcAdapters[key]
	m.mu.RUnlock()

	if isGRPC {
		return adapter, nil
	}

	raw, err := m.Get(PluginTypeBroker, name)
	if err != nil {
		return nil, err
	}

	rpcClient, ok := raw.(*BrokerRPCClient)
	if !ok {
		return nil, fmt.Errorf("plugin %s is not a broker plugin", name)
	}

	return NewBrokerPluginAdapter(rpcClient), nil
}

// ConfigureBroker re-configures a loaded broker plugin by merging extra
// key-value pairs into the plugin's original settings.yaml config. This
// is used to inject runtime credentials (hub_url, hmac_key, broker_id)
// that are not available at initial plugin load time.
func (m *Manager) ConfigureBroker(name string, extra map[string]string) error {
	key := PluginTypeBroker + ":" + name

	// Check for gRPC adapter first.
	m.mu.RLock()
	adapter, isGRPC := m.grpcAdapters[key]
	m.mu.RUnlock()

	if isGRPC {
		return adapter.Configure(extra)
	}

	m.mu.RLock()
	raw, ok := m.dispensed[key]
	dp, hasDP := m.configs[key]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("broker plugin not loaded: %s", name)
	}

	rpcClient, ok := raw.(*BrokerRPCClient)
	if !ok {
		return fmt.Errorf("plugin %s is not a broker RPC client", name)
	}

	// Start from the original plugin config and layer the extra values on top.
	persisted := make(map[string]string, len(dp.Config)+len(extra))
	if hasDP {
		for k, v := range dp.Config {
			persisted[k] = v
		}
	}
	for k, v := range extra {
		persisted[k] = v
	}

	merged := make(map[string]string, len(persisted)+1)
	for k, v := range persisted {
		merged[k] = v
	}
	if rpcClient.hostCallbacksAvailable {
		merged[hostCallbacksConfigKey] = "true"
	}

	if err := rpcClient.Configure(merged); err != nil {
		return err
	}

	// Persist the layered config (without the internal hostCallbacksConfigKey)
	// so subsequent reloads such as UpdatePlugin retain hub wiring keys like hub_url.
	m.mu.Lock()
	if cur, exists := m.configs[key]; exists {
		cur.Config = persisted
		m.configs[key] = cur
	}
	m.mu.Unlock()

	return nil
}

// RestartBrokerPlugin kills a running hub-managed broker plugin process and
// relaunches it with the given config. This ensures a fresh go-plugin handshake
// and new MuxBroker connections for host callbacks, fixing stale callback issues
// that arise when a plugin was initially started with incomplete config (e.g.
// first-time install before the user configures required fields like bot_token).
//
// For self-managed plugins, this performs a reconnect instead (the hub does not
// own their process). For gRPC/HA adapters, it pushes the config directly.
func (m *Manager) RestartBrokerPlugin(name string, cfg map[string]string) error {
	key := PluginTypeBroker + ":" + name
	lock := m.restartLock(key)
	lock.Lock()
	defer lock.Unlock()

	m.mu.Lock()
	dp, ok := m.configs[key]
	adapter, isGRPC := m.grpcAdapters[key]
	if isGRPC {
		m.mu.Unlock()
		return adapter.Configure(cfg)
	}
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("broker plugin not loaded: %s", name)
	}

	m.mu.Unlock()

	// Replace the old client first to avoid port/database/resource
	// conflicts when the new process starts up and runs its Configure
	// phase (a self-managed plugin's old connection is discarded so it can
	// never close the plugin instance; see discardClient).
	m.replaceClient(key, nil, true)

	// Update the stored config so the new process starts with it.
	dp.Config = cfg

	return m.loadPlugin(dp)
}

// ReplaceBrokerConfig updates the stored config for a broker plugin and pushes
// the exact cfg to the running plugin, with no underlay from boot-time config.
func (m *Manager) ReplaceBrokerConfig(name string, cfg map[string]string) error {
	key := PluginTypeBroker + ":" + name
	m.mu.Lock()
	if dp, ok := m.configs[key]; ok {
		dp.Config = cfg
		m.configs[key] = dp
	}
	m.mu.Unlock()

	m.mu.RLock()
	adapter, isGRPC := m.grpcAdapters[key]
	m.mu.RUnlock()

	if isGRPC {
		return adapter.Configure(cfg)
	}

	m.mu.RLock()
	raw, ok := m.dispensed[key]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("broker plugin not loaded: %s", name)
	}

	rpcClient, ok := raw.(*BrokerRPCClient)
	if !ok {
		return fmt.Errorf("plugin %s is not a broker RPC client", name)
	}

	merged := make(map[string]string, len(cfg)+1)
	for k, v := range cfg {
		merged[k] = v
	}
	if rpcClient.hostCallbacksAvailable {
		merged[hostCallbacksConfigKey] = "true"
	}

	return rpcClient.Configure(merged)
}

// GetPluginConfig returns a copy of the stored config map for the named plugin,
// or nil if the plugin is not loaded. The returned map is safe to read without
// affecting the manager's internal state.
func (m *Manager) GetPluginConfig(pluginType, name string) map[string]string {
	key := pluginType + ":" + name
	m.mu.RLock()
	dp, ok := m.configs[key]
	entry, hasEntry := m.pluginEntries[key]
	m.mu.RUnlock()

	if ok {
		out := make(map[string]string, len(dp.Config))
		for k, v := range dp.Config {
			out[k] = v
		}
		return out
	}
	if hasEntry {
		out := make(map[string]string, len(entry.Config))
		for k, v := range entry.Config {
			out[k] = v
		}
		return out
	}
	return nil
}

// GetPluginConfigFile returns the config file path for the named plugin.
// Unlike GetPluginConfig, this value is set once at load time and is not
// affected by ReplaceBrokerConfig overwrites.
func (m *Manager) GetPluginConfigFile(pluginType, name string) string {
	key := pluginType + ":" + name
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.configFiles[key]
}

// GetPluginSurface returns the explicitly declared conversation surface for
// the named plugin, or "" if none was declared.
func (m *Manager) GetPluginSurface(pluginType, name string) string {
	key := pluginType + ":" + name
	m.mu.RLock()
	dp, ok := m.configs[key]
	entry, hasEntry := m.pluginEntries[key]
	m.mu.RUnlock()

	if ok && dp.Surface != "" {
		return dp.Surface
	}
	if hasEntry {
		return entry.Surface
	}
	return ""
}

// HasPlugin returns true if a plugin with the given type and name is loaded
// or registered (has config). A plugin may be registered via settings.yaml
// but not yet active if its binary failed to load or the connection dropped.
func (m *Manager) HasPlugin(pluginType, name string) bool {
	key := pluginType + ":" + name
	m.mu.RLock()
	_, ok := m.clients[key]
	if !ok {
		_, ok = m.grpcAdapters[key]
	}
	if !ok {
		_, ok = m.configs[key]
	}
	if !ok {
		_, ok = m.pluginEntries[key]
	}
	m.mu.RUnlock()
	return ok
}

// IsSelfManaged returns true if the named plugin is loaded in self-managed mode.
func (m *Manager) IsSelfManaged(pluginType, name string) bool {
	key := pluginType + ":" + name
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.selfManaged[key]
}

// ListPlugins returns a list of all loaded or registered plugin keys ("type:name").
// This includes plugins whose config was registered but whose process is not
// currently active (e.g. binary failed to load).
func (m *Manager) ListPlugins() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	seen := make(map[string]bool, len(m.clients)+len(m.grpcAdapters)+len(m.configs)+len(m.pluginEntries))
	keys := make([]string, 0, len(m.clients)+len(m.grpcAdapters))
	for k := range m.clients {
		if !seen[k] {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	for k := range m.grpcAdapters {
		if !seen[k] {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	for k := range m.configs {
		if !seen[k] {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	for k := range m.pluginEntries {
		if !seen[k] {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	return keys
}

// GetDeploymentMode returns the deployment mode for a loaded plugin.
func (m *Manager) GetDeploymentMode(pluginType, name string) DeploymentMode {
	key := pluginType + ":" + name
	m.mu.RLock()
	defer m.mu.RUnlock()

	if _, ok := m.grpcAdapters[key]; ok {
		return DeploymentModeHA
	}
	if m.selfManaged[key] {
		return DeploymentModeExternal
	}
	if _, ok := m.clients[key]; ok {
		return DeploymentModePlugin
	}
	return DeploymentModePlugin
}

// GetGRPCBrokerAdapter returns the GRPCBrokerClient for the named broker if it
// is running in gRPC/HA mode, or nil otherwise.
func (m *Manager) GetGRPCBrokerAdapter(name string) GRPCBrokerClient {
	key := PluginTypeBroker + ":" + name
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.grpcAdapters[key]
}

// BrokerHealthCheck returns the health status of a named broker plugin as
// primitive types so callers need not import plugin-package structs.
func (m *Manager) BrokerHealthCheck(name string) (status, message string, details map[string]string, err error) {
	key := PluginTypeBroker + ":" + name
	m.mu.RLock()
	adapter, isGRPC := m.grpcAdapters[key]
	m.mu.RUnlock()

	if isGRPC {
		hs, hErr := adapter.HealthCheck()
		if hErr != nil {
			return "", "", nil, hErr
		}
		if hs == nil {
			return "unknown", "", nil, nil
		}
		return hs.Status, hs.Message, hs.Details, nil
	}

	raw, err := m.Get(PluginTypeBroker, name)
	if err != nil {
		return "", "", nil, err
	}
	rpcClient, ok := raw.(*BrokerRPCClient)
	if !ok {
		return "", "", nil, fmt.Errorf("plugin %s is not a broker RPC client", name)
	}
	hs, err := rpcClient.HealthCheck()
	if err != nil {
		return "", "", nil, err
	}
	if hs == nil {
		return "unknown", "", nil, nil
	}
	return hs.Status, hs.Message, hs.Details, nil
}

// BrokerPluginInfo returns the full PluginInfo metadata for a named broker
// plugin.
func (m *Manager) BrokerPluginInfo(name string) (*PluginInfo, error) {
	key := PluginTypeBroker + ":" + name
	m.mu.RLock()
	adapter, isGRPC := m.grpcAdapters[key]
	m.mu.RUnlock()

	if isGRPC {
		return adapter.GetInfo()
	}

	raw, err := m.Get(PluginTypeBroker, name)
	if err != nil {
		return nil, err
	}
	rpcClient, ok := raw.(*BrokerRPCClient)
	if !ok {
		return nil, fmt.Errorf("plugin %s is not a broker RPC client", name)
	}
	return rpcClient.GetInfo()
}

// BrokerInfo returns plugin metadata for a named broker plugin as primitive
// types so callers need not import plugin-package structs.
func (m *Manager) BrokerInfo(name string) (version, channelID string, capabilities []string, err error) {
	info, err := m.BrokerPluginInfo(name)
	if err != nil || info == nil {
		return "", "", nil, err
	}
	return info.Version, info.ChannelID, info.Capabilities, nil
}

// mkdirTemp creates a temporary directory; overridden in tests to simulate
// read-only mounts (EROFS) without requiring mount privileges.
var mkdirTemp = os.MkdirTemp

func isUnwritable(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// UpdateResult describes the binary placement after Manager.UpdatePlugin succeeds.
type UpdateResult struct {
	BinaryPath   string
	PreviousPath string
	Relocated    bool
}

// PermissionError reports that the Hub process lacks filesystem permission to
// stage or install a rebuilt plugin binary at BinaryPath.
type PermissionError struct {
	Plugin       string
	BinaryPath   string
	PluginsDir   string
	ExplicitPath bool
	Err          error
}

func (e *PermissionError) Error() string {
	return fmt.Sprintf("permission denied installing plugin %q at %s: %v", e.Plugin, e.BinaryPath, e.Err)
}

func (e *PermissionError) Unwrap() error {
	return e.Err
}

// UserMessage returns a concise, human-readable summary suitable for the Admin UI.
func (e *PermissionError) UserMessage() string {
	if e.ExplicitPath {
		return fmt.Sprintf("Cannot update plugin %q: configured binary path %s is in a directory not writable by the Hub process", e.Plugin, e.BinaryPath)
	}
	return fmt.Sprintf("Cannot update plugin %q: plugins directory %s is not writable by the Hub process", e.Plugin, filepath.Dir(e.BinaryPath))
}

// Guidance returns actionable operator instructions (including exact commands)
// for resolving the permission error without privilege escalation in the Hub.
func (e *PermissionError) Guidance(repoPath string) string {
	if e.ExplicitPath {
		binaryName := PluginBinaryPrefix + e.Plugin
		sourceDir := filepath.Join(repoPath, "extras", "scion-"+e.Plugin)
		brokerDir := "~/.scion/plugins/broker"
		if e.PluginsDir != "" {
			brokerDir = filepath.Join(e.PluginsDir, PluginTypeBroker)
		}
		return fmt.Sprintf(
			"Remove server.plugins.broker.%s.path from settings.yaml and restart the Hub server (`scion server restart` or your service manager) so Scion can manage updates in %s — then retry Update (or use Install if %s is not on the Hub's PATH). Alternatively, rebuild manually (`tmp=$(mktemp -d) && go -C %s build -o \"$tmp/%s\" ./cmd/%s && sudo install -m 0755 \"$tmp/%s\" %s && rm -rf \"$tmp\"`) and click Restart.",
			e.Plugin, brokerDir, binaryName, sourceDir, binaryName, binaryName, binaryName, e.BinaryPath,
		)
	}
	dir := filepath.Dir(e.BinaryPath)
	return fmt.Sprintf(
		"Ensure %s is owned and writable by the Hub service user (for example: `sudo install -d -m 0755 -o <hub-user> %s`), then retry Update.",
		dir, dir,
	)
}

func (m *Manager) effectivePluginsDir() (string, error) {
	m.mu.RLock()
	dir := m.pluginsDir
	m.mu.RUnlock()
	if dir != "" {
		return dir, nil
	}
	return DefaultPluginsDir()
}

// preparePluginBuildTarget selects the destination binary path and creates a
// staging directory on the same filesystem so os.Rename is atomic and any
// directory-permission failure is caught before compiling or stopping the
// running plugin. When the current binary lives in an unwritable directory
// (such as /usr/local/bin owned by root or on a read-only mount) and no
// explicit path was pinned in settings, it relocates the updated binary to
// <pluginsDir>/broker/ (the same location InstallPlugin uses and
// resolvePluginPath prefers over $PATH).
func (m *Manager) preparePluginBuildTarget(name string, dp DiscoveredPlugin) (binaryPath, tmpDir string, relocated bool, err error) {
	binaryPath = dp.Path
	if binaryPath == "" {
		pluginsDir, dirErr := m.effectivePluginsDir()
		if dirErr != nil {
			return "", "", false, dirErr
		}
		targetDir := filepath.Join(pluginsDir, PluginTypeBroker)
		binaryPath = filepath.Join(targetDir, PluginBinaryPrefix+name)
		if mkErr := ensurePluginTypeDir(pluginsDir, PluginTypeBroker); mkErr != nil {
			if isUnwritable(mkErr) {
				return "", "", false, &PermissionError{
					Plugin:       name,
					BinaryPath:   binaryPath,
					PluginsDir:   pluginsDir,
					ExplicitPath: false,
					Err:          mkErr,
				}
			}
			return "", "", false, fmt.Errorf("failed to create plugins directory %s: %w", targetDir, mkErr)
		}
	}

	tmpDir, err = mkdirTemp(filepath.Dir(binaryPath), ".scion-plugin-build-*")
	if err == nil {
		return binaryPath, tmpDir, false, nil
	}
	if !isUnwritable(err) {
		return "", "", false, fmt.Errorf("failed to prepare staging directory for plugin %q: %w", name, err)
	}
	if dp.ExplicitPath {
		pluginsDir, _ := m.effectivePluginsDir()
		return "", "", false, &PermissionError{
			Plugin:       name,
			BinaryPath:   binaryPath,
			PluginsDir:   pluginsDir,
			ExplicitPath: true,
			Err:          err,
		}
	}

	pluginsDir, dirErr := m.effectivePluginsDir()
	if dirErr != nil {
		return "", "", false, dirErr
	}
	fallbackDir := filepath.Join(pluginsDir, PluginTypeBroker)
	fallbackPath := filepath.Join(fallbackDir, PluginBinaryPrefix+name)
	if mkErr := ensurePluginTypeDir(pluginsDir, PluginTypeBroker); mkErr != nil {
		if isUnwritable(mkErr) {
			return "", "", false, &PermissionError{
				Plugin:       name,
				BinaryPath:   fallbackPath,
				PluginsDir:   pluginsDir,
				ExplicitPath: false,
				Err:          mkErr,
			}
		}
		return "", "", false, fmt.Errorf("failed to create plugins directory %s: %w", fallbackDir, mkErr)
	}
	tmpDir, err = mkdirTemp(fallbackDir, ".scion-plugin-build-*")
	if err != nil {
		if isUnwritable(err) {
			return "", "", false, &PermissionError{
				Plugin:       name,
				BinaryPath:   fallbackPath,
				PluginsDir:   pluginsDir,
				ExplicitPath: false,
				Err:          err,
			}
		}
		return "", "", false, fmt.Errorf("failed to prepare staging directory in %s: %w", fallbackDir, err)
	}
	m.logger.Warn("Plugin directory is not writable; installing updated binary to user plugins directory (previous binary remains on disk)",
		"name", name, "previous_binary", binaryPath, "binary", fallbackPath)
	return fallbackPath, tmpDir, true, nil
}

// UpdatePlugin rebuilds a hub-managed (non-self-managed) plugin binary from
// source and restarts it. Self-managed plugins cannot be updated this way.
func (m *Manager) UpdatePlugin(name string, repoPath string) (UpdateResult, error) {
	key := PluginTypeBroker + ":" + name
	m.mu.RLock()
	dp, ok := m.configs[key]
	isSelf := m.selfManaged[key]
	m.mu.RUnlock()

	if !ok {
		return UpdateResult{}, fmt.Errorf("plugin %q is not loaded", name)
	}
	if isSelf {
		return UpdateResult{}, fmt.Errorf("plugin %q is self-managed and cannot be updated this way", name)
	}

	sourceDir := filepath.Join(repoPath, "extras", "scion-"+name)
	if _, err := os.Stat(sourceDir); err != nil {
		return UpdateResult{}, fmt.Errorf("plugin source directory not found: %s", sourceDir)
	}

	previousPath := dp.Path
	binaryPath, tmpDir, relocated, err := m.preparePluginBuildTarget(name, dp)
	if err != nil {
		return UpdateResult{}, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	tmpBinaryPath := filepath.Join(tmpDir, PluginBinaryPrefix+name)

	m.logger.Info("Building plugin from source",
		"name", name, "source", sourceDir, "binary", binaryPath)

	tidyCmd := exec.Command("go", "mod", "tidy")
	tidyCmd.Dir = sourceDir
	if output, err := tidyCmd.CombinedOutput(); err != nil {
		return UpdateResult{}, fmt.Errorf("go mod tidy failed for plugin %q: %w\n%s", name, err, string(output))
	}

	buildCmd := exec.Command("go", "build", "-o", tmpBinaryPath, "./cmd/scion-plugin-"+name)
	buildCmd.Dir = sourceDir
	if output, err := buildCmd.CombinedOutput(); err != nil {
		return UpdateResult{}, fmt.Errorf("go build failed for plugin %q: %w\n%s", name, err, string(output))
	}

	lock := m.restartLock(key)
	lock.Lock()
	defer lock.Unlock()

	m.mu.RLock()
	_, stillLoaded := m.configs[key]
	stopping := m.stopping.Load()
	m.mu.RUnlock()
	if stopping {
		return UpdateResult{}, fmt.Errorf("plugin manager is shutting down; aborting update for plugin %q", name)
	}
	if !stillLoaded {
		return UpdateResult{}, fmt.Errorf("plugin %q was unloaded during update", name)
	}

	if err := os.Rename(tmpBinaryPath, binaryPath); err != nil {
		if isUnwritable(err) {
			pluginsDir, _ := m.effectivePluginsDir()
			return UpdateResult{}, &PermissionError{
				Plugin:       name,
				BinaryPath:   binaryPath,
				PluginsDir:   pluginsDir,
				ExplicitPath: dp.ExplicitPath && !relocated,
				Err:          err,
			}
		}
		return UpdateResult{}, fmt.Errorf("failed to move new binary into place for plugin %q: %w", name, err)
	}

	m.mu.Lock()
	latest, exists := m.configs[key]
	if stoppingNow := m.stopping.Load(); stoppingNow || !exists {
		m.mu.Unlock()
		if relocated {
			_ = os.Remove(binaryPath)
		}
		if stoppingNow {
			return UpdateResult{}, fmt.Errorf("plugin manager is shutting down; aborting update for plugin %q", name)
		}
		return UpdateResult{}, fmt.Errorf("plugin %q was unloaded during update", name)
	}
	dp = latest
	dp.Path = binaryPath
	if relocated {
		dp.ExplicitPath = false
	}
	m.configs[key] = dp
	m.mu.Unlock()

	m.replaceClient(key, nil, true)

	if err := m.loadPlugin(dp); err != nil {
		return UpdateResult{}, err
	}
	res := UpdateResult{BinaryPath: binaryPath}
	if relocated {
		res.Relocated = true
		res.PreviousPath = previousPath
	}
	return res, nil
}

// InstallPlugin builds a plugin binary from source and loads it into the manager.
// Used for first-time installation of plugins not yet present on the system.
func (m *Manager) InstallPlugin(name, repoPath, pluginsDir, configFile string) error {
	key := PluginTypeBroker + ":" + name
	m.mu.RLock()
	_, alreadyLoaded := m.clients[key]
	m.mu.RUnlock()

	if alreadyLoaded {
		return fmt.Errorf("plugin %q is already installed", name)
	}

	sourceDir := filepath.Join(repoPath, "extras", "scion-"+name)
	if _, err := os.Stat(sourceDir); err != nil {
		return fmt.Errorf("plugin source directory not found: %s", sourceDir)
	}

	targetDir := filepath.Join(pluginsDir, PluginTypeBroker)
	if err := ensurePluginTypeDir(pluginsDir, PluginTypeBroker); err != nil {
		return fmt.Errorf("failed to create plugins directory %s: %w", targetDir, err)
	}

	targetPath := filepath.Join(targetDir, PluginBinaryPrefix+name)

	m.logger.Info("Building plugin from source (first-time install)",
		"name", name, "source", sourceDir, "binary", targetPath)

	tidyCmd := exec.Command("go", "mod", "tidy")
	tidyCmd.Dir = sourceDir
	if output, err := tidyCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go mod tidy failed for plugin %q: %w\n%s", name, err, string(output))
	}

	buildCmd := exec.Command("go", "build", "-o", targetPath, "./cmd/scion-plugin-"+name)
	buildCmd.Dir = sourceDir
	if output, err := buildCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build failed for plugin %q: %w\n%s", name, err, string(output))
	}

	return m.LoadOne(PluginTypeBroker, name, PluginEntry{ConfigFile: configFile}, pluginsDir)
}

// UnloadPlugin stops a single loaded plugin (or disconnects a self-managed or
// gRPC adapter) and removes it from the manager and supervisor without
// deleting its on-disk configuration. It is idempotent if the plugin is not
// currently loaded.
func (m *Manager) UnloadPlugin(pluginType, name string) error {
	key := pluginType + ":" + name
	lock := m.restartLock(key)
	lock.Lock()
	defer lock.Unlock()

	// Remove from supervision first so teardown is never treated as a crash
	// that triggers an automatic respawn.
	m.sup.mu.Lock()
	delete(m.sup.plugins, key)
	m.sup.mu.Unlock()

	m.mu.Lock()
	client, hasClient := m.clients[key]
	raw := m.dispensed[key]
	self := m.selfManaged[key]
	adapter, hasGRPC := m.grpcAdapters[key]

	delete(m.clients, key)
	delete(m.dispensed, key)
	delete(m.selfManaged, key)
	delete(m.grpcAdapters, key)
	delete(m.configs, key)
	delete(m.configFiles, key)
	delete(m.pluginEntries, key)
	m.mu.Unlock()

	if hasClient {
		m.discardClient(key, client, raw, self, true)
	}
	if hasGRPC {
		if err := adapter.Close(); err != nil {
			m.logger.Warn("Error closing gRPC plugin adapter during unload", "plugin", key, "error", err)
		}
	}
	return nil
}

// BeginShutdown records that the owner has started shutting down, before
// Shutdown runs. From then on a plugin process exit, for example from the
// SIGTERM that a service manager sends to every process of the service,
// is expected and logs at INFO instead of ERROR (ptone/scion#4869). It is
// safe to call more than once and from any goroutine.
func (m *Manager) BeginShutdown() {
	m.stopping.Store(true)
}

// Shutdown kills all plugin processes gracefully.
// Self-managed plugins are disconnected but their processes are not terminated.
// gRPC adapters are closed (connection terminated, remote process unaffected).
func (m *Manager) Shutdown() {
	m.stopping.Store(true)
	// Let the supervisor see the stop, and wait (bounded) for an attempt in
	// progress: a client it loads now is discarded when it would be stored,
	// so its plugin process does not outlive the hub.
	m.kickSupervisor()
	supDone := make(chan struct{})
	go func() {
		m.waitSupervisorStopped()
		close(supDone)
	}()
	select {
	case <-supDone:
	case <-time.After(2 * gracefulStopTimeout):
		m.logger.Warn("Plugin supervisor still busy at shutdown; continuing", "waited", 2*gracefulStopTimeout)
	}

	type held struct {
		key    string
		client *goplugin.Client
		raw    interface{}
		self   bool
	}
	m.mu.Lock()
	clients := make([]held, 0, len(m.clients))
	for key, client := range m.clients {
		clients = append(clients, held{key: key, client: client, raw: m.dispensed[key], self: m.selfManaged[key]})
	}
	adapters := m.grpcAdapters

	m.clients = make(map[string]*goplugin.Client)
	m.dispensed = make(map[string]interface{})
	m.selfManaged = make(map[string]bool)
	m.grpcAdapters = make(map[string]GRPCBrokerClient)
	m.configs = make(map[string]DiscoveredPlugin)
	m.configFiles = make(map[string]string)
	m.pluginEntries = make(map[string]PluginEntry)
	m.mu.Unlock()

	m.sup.mu.Lock()
	m.sup.plugins = make(map[string]*supervised)
	m.sup.mu.Unlock()

	// Outside the lock, all at once: each graceful stop is bounded.
	var stops sync.WaitGroup
	for _, h := range clients {
		if h.self {
			m.logger.Info("Disconnecting self-managed plugin", "plugin", h.key)
		} else {
			m.logger.Info("Shutting down plugin", "plugin", h.key)
		}
		stops.Add(1)
		go func() {
			defer stops.Done()
			m.discardClient(h.key, h.client, h.raw, h.self, true)
		}()
	}
	stops.Wait()

	for key, adapter := range adapters {
		m.logger.Info("Closing gRPC broker adapter", "plugin", key)
		if err := adapter.Close(); err != nil {
			m.logger.Error("Failed to close gRPC adapter", "plugin", key, "error", err)
		}
	}

	goplugin.CleanupClients()
}
