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
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

// pluginNameRE limits the <name> of scion-plugin-<name> to a valid identifier
// (matching pkg/hub/maintenance's pluginNameRE). It rejects backup suffixes
// such as .bak / .bak.<timestamp>, dots, tildes, and leading punctuation.
var pluginNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// IsValidPluginName reports whether name is a valid plugin identifier.
func IsValidPluginName(name string) bool {
	return pluginNameRE.MatchString(name)
}

// DiscoveredPlugin represents a plugin found during discovery.
type DiscoveredPlugin struct {
	Name         string
	Type         string // "broker" (additional types may be added in future)
	Path         string // absolute path to the binary (empty for self-managed plugins)
	ExplicitPath bool   // true when Path came from an explicit PluginEntry.Path setting
	Config       map[string]string
	FromConfig   bool     // true if found via settings, false if auto-discovered
	SelfManaged  bool     // true if the plugin manages its own process lifecycle
	Address      string   // RPC address for self-managed plugins
	Surface      string   // optional declared conversation surface (e.g. "slack")
	EnvAllowlist []string // additional Hub env var names passed to hub-managed subprocesses
}

// DiscoverPlugins finds all available plugins from settings configuration and
// filesystem scanning. Discovery order:
//  1. Explicit path in settings
//  2. Scan ~/.scion/plugins/<type>/ directory
//  3. Search $PATH for scion-plugin-<name> (lower priority)
func DiscoverPlugins(cfg PluginsConfig, pluginsDir string, logger *slog.Logger) []DiscoveredPlugin {
	var discovered []DiscoveredPlugin

	// 1. From settings configuration
	configuredNames := make(map[string]bool, len(cfg.Broker))
	for name, entry := range cfg.Broker {
		configuredNames[PluginTypeBroker+":"+name] = true
		if entry.Disabled {
			logger.Info("Skipping disabled plugin", "type", PluginTypeBroker, "name", name)
			continue
		}
		if entry.ConfigFile != "" {
			if entry.Config == nil {
				entry.Config = make(map[string]string)
			}
			entry.Config["config_file"] = entry.ConfigFile
		}
		if entry.SelfManaged {
			discovered = append(discovered, DiscoveredPlugin{
				Name:        name,
				Type:        PluginTypeBroker,
				Config:      entry.Config,
				FromConfig:  true,
				SelfManaged: true,
				Address:     entry.Address,
				Surface:     entry.Surface,
			})
			continue
		}
		path, explicit := resolvePluginPath(name, PluginTypeBroker, entry.Path, pluginsDir, logger)
		if path == "" {
			logger.Warn("Plugin binary not found", "type", PluginTypeBroker, "name", name)
			continue
		}
		discovered = append(discovered, DiscoveredPlugin{
			Name:         name,
			Type:         PluginTypeBroker,
			Path:         path,
			ExplicitPath: explicit,
			Config:       entry.Config,
			FromConfig:   true,
			Surface:      entry.Surface,
			EnvAllowlist: slices.Clone(entry.EnvAllowlist),
		})
	}

	// 2. Scan filesystem for plugins not already in settings
	for _, d := range discovered {
		configuredNames[d.Type+":"+d.Name] = true
	}

	for _, pluginType := range []string{PluginTypeBroker} {
		scanDir := filepath.Join(pluginsDir, pluginType)
		scanned := scanPluginDir(scanDir, pluginType, logger)
		for _, sd := range scanned {
			key := sd.Type + ":" + sd.Name
			if !configuredNames[key] {
				discovered = append(discovered, sd)
				configuredNames[key] = true
			}
		}
	}

	return discovered
}

// resolvePluginPath resolves the absolute path to a plugin binary and reports
// whether it came from explicitPath. It checks: explicit path → plugins dir → $PATH.
func resolvePluginPath(name, pluginType, explicitPath, pluginsDir string, logger *slog.Logger) (string, bool) {
	binaryName := PluginBinaryPrefix + name

	// 1. Explicit path from settings
	if explicitPath != "" {
		expanded := expandPath(explicitPath)
		if _, err := os.Stat(expanded); err == nil {
			return expanded, true
		}
		logger.Warn("Explicit plugin path not found", "path", explicitPath, "name", name)
	}

	// 2. Scan ~/.scion/plugins/<type>/ directory (symlink-safe via scionfs)
	if pluginsDir != "" {
		typeDir, err := scionfs.OpenBelow(pluginsDir, pluginType, pluginDirOptions())
		if err == nil {
			defer func() { _ = typeDir.Close() }()
			if f, info, openErr := typeDir.OpenRead(binaryName); openErr == nil {
				_ = f.Close()
				if info.Mode().IsRegular() {
					return filepath.Join(pluginsDir, pluginType, binaryName), false
				}
			} else if !errors.Is(openErr, fs.ErrNotExist) {
				logger.Warn("Refusing unsafe plugin binary", "type", pluginType, "name", name, "error", openErr)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			logger.Warn("Refusing unsafe plugin directory", "dir", filepath.Join(pluginsDir, pluginType), "error", err)
		}
	}

	// 3. Search $PATH
	if path, err := exec.LookPath(binaryName); err == nil {
		return path, false
	}

	return "", false
}

func pluginDirOptions() scionfs.Options {
	return scionfs.Options{
		Policy:       scionfs.PolicyPrivateState,
		MaxReadBytes: math.MaxInt64,
	}
}

// scanPluginDir scans a directory for plugin binaries matching the naming convention.
func scanPluginDir(dir, pluginType string, logger *slog.Logger) []DiscoveredPlugin {
	d, err := scionfs.Open(dir, pluginDirOptions())
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logger.Debug("Failed to open plugin directory", "dir", dir, "error", err)
		}
		return nil
	}
	defer func() { _ = d.Close() }()

	entries, err := d.ReadDir(".")
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logger.Debug("Failed to scan plugin directory", "dir", dir, "error", err)
		}
		return nil
	}

	var discovered []DiscoveredPlugin
	for _, entry := range entries {
		if entry.IsDir() || scionfs.IsSymlinkOrReparse(entry.Type()) {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, PluginBinaryPrefix) {
			continue
		}

		pluginName := strings.TrimPrefix(name, PluginBinaryPrefix)
		if pluginName == "" {
			continue
		}

		fullPath := filepath.Join(dir, name)
		f, info, err := d.OpenRead(name)
		if err != nil {
			logger.Warn("Refusing unsafe plugin file", "path", fullPath, "error", err)
			continue
		}
		_ = f.Close()

		// Check if executable
		if info.Mode()&0111 == 0 {
			logger.Debug("Plugin file is not executable", "path", fullPath)
			continue
		}

		if !IsValidPluginName(pluginName) {
			logger.Warn("Skipping plugin file with invalid name", "type", pluginType, "name", pluginName, "path", fullPath)
			continue
		}

		discovered = append(discovered, DiscoveredPlugin{
			Name:       pluginName,
			Type:       pluginType,
			Path:       fullPath,
			FromConfig: false,
		})

		logger.Debug("Discovered plugin", "type", pluginType, "name", pluginName, "path", fullPath)
	}

	return discovered
}

// DefaultPluginsDir returns the default plugins directory path (~/.scion/plugins).
func DefaultPluginsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get user home directory: %w", err)
	}
	return filepath.Join(home, ".scion", "plugins"), nil
}

// expandPath expands ~ to the user's home directory.
func expandPath(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		return filepath.Join(home, path[2:])
	}
	return path
}
