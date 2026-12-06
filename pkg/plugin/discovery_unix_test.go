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

//go:build unix

package plugin

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiscoverPlugins_RefusesSymlinksAndHardlinks(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	logger := slog.Default()

	outsideBin := filepath.Join(outside, "evil-bin")
	require.NoError(t, os.WriteFile(outsideBin, []byte("#!/bin/sh\n"), 0o755))

	brokerDir := filepath.Join(dir, "broker")
	require.NoError(t, os.MkdirAll(brokerDir, 0o755))

	// Symlinked plugin binary in broker dir.
	require.NoError(t, os.Symlink(outsideBin, filepath.Join(brokerDir, "scion-plugin-linked")))
	// Hard-linked plugin binary in broker dir.
	require.NoError(t, os.Link(outsideBin, filepath.Join(brokerDir, "scion-plugin-hardlinked")))
	// Control: legitimate regular plugin binary.
	realBin := filepath.Join(brokerDir, "scion-plugin-real")
	require.NoError(t, os.WriteFile(realBin, []byte("#!/bin/sh\n"), 0o755))

	// Auto-discovery should only return the regular plugin.
	discovered := DiscoverPlugins(PluginsConfig{}, dir, logger)
	require.Len(t, discovered, 1)
	assert.Equal(t, "real", discovered[0].Name)
	assert.Equal(t, realBin, discovered[0].Path)

	// Configured resolution should refuse symlinked and hardlinked plugins in pluginsDir.
	cfg := PluginsConfig{
		Broker: map[string]PluginEntry{
			"linked":     {},
			"hardlinked": {},
			"real":       {},
		},
	}
	discovered = DiscoverPlugins(cfg, dir, logger)
	require.Len(t, discovered, 1)
	assert.Equal(t, "real", discovered[0].Name)
}

func TestDiscoverPlugins_RefusesSymlinkedTypeDir(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	logger := slog.Default()

	require.NoError(t, os.WriteFile(filepath.Join(outside, "scion-plugin-evil"), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "broker")))

	discovered := DiscoverPlugins(PluginsConfig{
		Broker: map[string]PluginEntry{"evil": {}},
	}, dir, logger)
	assert.Empty(t, discovered)
}
