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

//go:build !no_sqlite

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitOperationalSettings_StartupExperimentSeeding(t *testing.T) {
	setupEnv := func(t *testing.T) (context.Context, string) {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(config.SeedExperimentsEnvVar, "")
		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(globalDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte("schema_version: \"1\"\n"), 0o600))
		return context.Background(), globalDir
	}

	t.Run("fresh DB seeds from YAML and env with env precedence and idempotent restart", func(t *testing.T) {
		ctx, globalDir := setupEnv(t)
		st := newTestStore(t)
		t.Setenv(config.SeedExperimentsEnvVar, experiments.MCPServer+"=true,"+experiments.Artifacts+"=false")

		cfg := &config.GlobalConfig{}
		cfg.Database.Driver = "sqlite3"
		cfg.Hub.Experiments = map[string]bool{
			experiments.Artifacts:     true, // overridden to false by env
			experiments.ChatRetention: true, // YAML-only
		}

		srv, err := hub.New(hub.ServerConfig{}, st)
		require.NoError(t, err)
		require.NoError(t, initOperationalSettings(ctx, cfg, srv, st, globalDir))

		row, err := st.GetHubSetting(ctx, "experiments")
		require.NoError(t, err)
		assert.Equal(t, opsettings.OriginSeeded, row.Origin)
		assert.Equal(t, "seed", row.UpdatedBy)
		parsed, malformed := opsettings.ParseExperimentsDoc(row.Value)
		require.False(t, malformed)
		want := map[string]bool{
			experiments.Artifacts:     false,
			experiments.ChatRetention: true,
			experiments.MCPServer:     true,
		}
		assert.Equal(t, want, parsed.Overrides)
		assert.Equal(t, want, srv.GetOperationalSettings().ExperimentsSnapshot().Overrides)
		firstRev := row.Revision

		// Idempotent restart: same seeds do not bump revision.
		srv2, err := hub.New(hub.ServerConfig{}, st)
		require.NoError(t, err)
		require.NoError(t, initOperationalSettings(ctx, cfg, srv2, st, globalDir))
		row2, err := st.GetHubSetting(ctx, "experiments")
		require.NoError(t, err)
		assert.Equal(t, firstRev, row2.Revision)

		// Adding a new seed key on a seeded row merges only the absent key,
		// preserving existing seeded values even if YAML/env now differ.
		cfg.Hub.Experiments[experiments.Artifacts] = true
		cfg.Hub.Experiments[experiments.DecisionRetention] = true
		t.Setenv(config.SeedExperimentsEnvVar, "")
		srv3, err := hub.New(hub.ServerConfig{}, st)
		require.NoError(t, err)
		require.NoError(t, initOperationalSettings(ctx, cfg, srv3, st, globalDir))
		row3, err := st.GetHubSetting(ctx, "experiments")
		require.NoError(t, err)
		assert.Equal(t, opsettings.OriginSeeded, row3.Origin)
		parsed3, malformed3 := opsettings.ParseExperimentsDoc(row3.Value)
		require.False(t, malformed3)
		assert.Equal(t, map[string]bool{
			experiments.Artifacts:         false, // existing seeded value preserved
			experiments.ChatRetention:     true,
			experiments.MCPServer:         true,
			experiments.DecisionRetention: true, // absent key added
		}, parsed3.Overrides)
	})

	t.Run("admin-managed row is never modified by startup seeding", func(t *testing.T) {
		ctx, globalDir := setupEnv(t)
		st := newTestStore(t)
		_, err := st.UpsertHubSetting(ctx, "experiments",
			json.RawMessage(`{"overrides":{"hub.mcp_server":false}}`),
			"admin@example.com", 0, opsettings.OriginManaged)
		require.NoError(t, err)

		before, err := st.GetHubSetting(ctx, "experiments")
		require.NoError(t, err)

		cfg := &config.GlobalConfig{}
		cfg.Database.Driver = "sqlite3"
		cfg.Hub.Experiments = map[string]bool{
			experiments.MCPServer:     true,
			experiments.ChatRetention: true, // absent from managed row (e.g. admin reset)
		}
		t.Setenv(config.SeedExperimentsEnvVar, experiments.Artifacts+"=true")

		srv, err := hub.New(hub.ServerConfig{}, st)
		require.NoError(t, err)
		require.NoError(t, initOperationalSettings(ctx, cfg, srv, st, globalDir))

		after, err := st.GetHubSetting(ctx, "experiments")
		require.NoError(t, err)
		assert.Equal(t, before.Revision, after.Revision, "managed row must not be rewritten")
		assert.Equal(t, opsettings.OriginManaged, after.Origin)
		assert.Equal(t, "admin@example.com", after.UpdatedBy)
		parsed, malformed := opsettings.ParseExperimentsDoc(after.Value)
		require.False(t, malformed)
		assert.Equal(t, map[string]bool{experiments.MCPServer: false}, parsed.Overrides)
	})

	t.Run("malformed DB row is left untouched", func(t *testing.T) {
		ctx, globalDir := setupEnv(t)
		st := newTestStore(t)
		_, err := st.UpsertHubSetting(ctx, "experiments",
			json.RawMessage(`{"overrides":"not-a-map"}`),
			"seed", 0, opsettings.OriginSeeded)
		require.NoError(t, err)

		before, err := st.GetHubSetting(ctx, "experiments")
		require.NoError(t, err)

		cfg := &config.GlobalConfig{}
		cfg.Database.Driver = "sqlite3"
		cfg.Hub.Experiments = map[string]bool{experiments.MCPServer: true}

		srv, err := hub.New(hub.ServerConfig{}, st)
		require.NoError(t, err)
		require.NoError(t, initOperationalSettings(ctx, cfg, srv, st, globalDir))

		after, err := st.GetHubSetting(ctx, "experiments")
		require.NoError(t, err)
		assert.Equal(t, before.Revision, after.Revision)
		assert.Equal(t, opsettings.OriginSeeded, after.Origin)
		assert.Equal(t, "seed", after.UpdatedBy)
		assert.Equal(t, before.Value, after.Value)
		assert.True(t, srv.GetOperationalSettings().ExperimentsSnapshot().Malformed)
	})

	t.Run("unknown experiment names warn and skip without creating empty row", func(t *testing.T) {
		ctx, globalDir := setupEnv(t)
		st := newTestStore(t)
		cfg := &config.GlobalConfig{}
		cfg.Database.Driver = "sqlite3"
		cfg.Hub.Experiments = map[string]bool{"hub.does_not_exist": true}
		t.Setenv(config.SeedExperimentsEnvVar, "web.also_unknown=false")

		srv, err := hub.New(hub.ServerConfig{}, st)
		require.NoError(t, err)
		require.NoError(t, initOperationalSettings(ctx, cfg, srv, st, globalDir))

		_, err = st.GetHubSetting(ctx, "experiments")
		assert.ErrorIs(t, err, store.ErrNotFound, "no row created when all seeded names are unknown")
	})

	t.Run("malformed env syntax fails startup", func(t *testing.T) {
		ctx, globalDir := setupEnv(t)
		st := newTestStore(t)
		cfg := &config.GlobalConfig{}
		cfg.Database.Driver = "sqlite3"
		t.Setenv(config.SeedExperimentsEnvVar, experiments.MCPServer+"=notabool")

		srv, err := hub.New(hub.ServerConfig{}, st)
		require.NoError(t, err)
		err = initOperationalSettings(ctx, cfg, srv, st, globalDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), config.SeedExperimentsEnvVar)
	})

	t.Run("composes with external relay hub.conduit bootstrap", func(t *testing.T) {
		ctx, globalDir := setupEnv(t)
		st := newTestStore(t)
		cfg := &config.GlobalConfig{}
		cfg.Database.Driver = "sqlite3"
		cfg.Hub.Conduit = config.HubConduitConfig{
			RelayMode:  config.ConduitRelayModeExternal,
			PeerSecret: relayModeTestPeerSecret,
		}
		cfg.Hub.Experiments = map[string]bool{
			experiments.MCPServer: true,
		}

		srv, err := hub.New(hub.ServerConfig{}, st)
		require.NoError(t, err)
		require.NoError(t, initOperationalSettings(ctx, cfg, srv, st, globalDir))

		row, err := st.GetHubSetting(ctx, "experiments")
		require.NoError(t, err)
		parsed, malformed := opsettings.ParseExperimentsDoc(row.Value)
		require.False(t, malformed)
		assert.Equal(t, map[string]bool{
			experiments.MCPServer: true,
			"hub.conduit":         true,
		}, parsed.Overrides)
	})
}

func TestResolveStartupExperimentSeeds_LogsUnknownWarnings(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	cfg := &config.GlobalConfig{}
	cfg.Hub.Experiments = map[string]bool{
		experiments.MCPServer: true,
		"hub.unknown_yaml":    true,
	}

	got, err := resolveStartupExperimentSeeds(cfg, "web.unknown_env=false,"+experiments.ChatRetention+"=true", experiments.Default(), logger)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{
		experiments.MCPServer:     true,
		experiments.ChatRetention: true,
	}, got)
	logOut := buf.String()
	assert.Contains(t, logOut, "hub.unknown_yaml")
	assert.Contains(t, logOut, "web.unknown_env")
}
