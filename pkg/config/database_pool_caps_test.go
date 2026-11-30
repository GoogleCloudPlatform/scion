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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplyDatabasePoolDefaults_PostgresPoolCaps(t *testing.T) {
	t.Run("defaults applied on postgres when unset or non-positive", func(t *testing.T) {
		db := DefaultGlobalConfig().Database
		db.Driver = "postgres"
		db.EventPoolMaxConns = 0
		db.CommandBusMaxConns = -1
		db.PluginMaxOpenConns = 0

		applyDatabasePoolDefaults(&db)

		assert.Equal(t, DefaultPostgresEventPoolMaxConns, db.EventPoolMaxConns)
		assert.Equal(t, DefaultPostgresCommandBusMaxConns, db.CommandBusMaxConns)
		assert.Equal(t, DefaultPostgresPluginMaxOpenConns, db.PluginMaxOpenConns)
	})

	t.Run("plugin cap of 1 falls back to default to avoid HA advisory-lock deadlock", func(t *testing.T) {
		db := DatabaseConfig{
			Driver:             "postgres",
			EventPoolMaxConns:  1,
			CommandBusMaxConns: 1,
			PluginMaxOpenConns: 1,
		}

		applyDatabasePoolDefaults(&db)

		assert.Equal(t, 1, db.EventPoolMaxConns)
		assert.Equal(t, 1, db.CommandBusMaxConns)
		assert.Equal(t, DefaultPostgresPluginMaxOpenConns, db.PluginMaxOpenConns)
	})

	t.Run("explicit positive caps preserved on postgres", func(t *testing.T) {
		db := DatabaseConfig{
			Driver:             "postgres",
			MaxOpenConns:       12,
			MaxIdleConns:       4,
			EventPoolMaxConns:  8,
			CommandBusMaxConns: 3,
			PluginMaxOpenConns: 7,
		}

		applyDatabasePoolDefaults(&db)

		assert.Equal(t, 8, db.EventPoolMaxConns)
		assert.Equal(t, 3, db.CommandBusMaxConns)
		assert.Equal(t, 7, db.PluginMaxOpenConns)
	})

	t.Run("sqlite leaves postgres pool caps untouched", func(t *testing.T) {
		db := DefaultGlobalConfig().Database
		assert.Equal(t, "sqlite", db.Driver)

		applyDatabasePoolDefaults(&db)

		assert.Equal(t, 1, db.MaxOpenConns)
		assert.Equal(t, 0, db.EventPoolMaxConns)
		assert.Equal(t, 0, db.CommandBusMaxConns)
		assert.Equal(t, 0, db.PluginMaxOpenConns)
	})
}

func TestLoadGlobalConfig_PostgresPoolCaps(t *testing.T) {
	writeSettings := func(t *testing.T, dir, database string) string {
		t.Helper()
		path := filepath.Join(dir, "settings.yaml")
		content := "schema_version: \"1\"\nserver:\n  database:\n" + database
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		return path
	}

	t.Run("postgres defaults when omitted in settings.yaml", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("HOME", tmp)
		cfg, err := LoadGlobalConfig(writeSettings(t, tmp, "    driver: postgres\n"))
		require.NoError(t, err)
		assert.Equal(t, DefaultPostgresEventPoolMaxConns, cfg.Database.EventPoolMaxConns)
		assert.Equal(t, DefaultPostgresCommandBusMaxConns, cfg.Database.CommandBusMaxConns)
		assert.Equal(t, DefaultPostgresPluginMaxOpenConns, cfg.Database.PluginMaxOpenConns)
	})

	t.Run("explicit values parsed from settings.yaml", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("HOME", tmp)
		cfg, err := LoadGlobalConfig(writeSettings(t, tmp,
			"    driver: postgres\n"+
				"    event_pool_max_conns: 6\n"+
				"    command_bus_max_conns: 3\n"+
				"    plugin_max_open_conns: 9\n"))
		require.NoError(t, err)
		assert.Equal(t, 6, cfg.Database.EventPoolMaxConns)
		assert.Equal(t, 3, cfg.Database.CommandBusMaxConns)
		assert.Equal(t, 9, cfg.Database.PluginMaxOpenConns)
	})

	t.Run("v1 round trip preserves pool caps", func(t *testing.T) {
		gc := ConvertV1ServerToGlobalConfig(&V1ServerConfig{
			Database: &V1DatabaseConfig{
				Driver:             "postgres",
				EventPoolMaxConns:  7,
				CommandBusMaxConns: 4,
				PluginMaxOpenConns: 8,
			},
		})
		assert.Equal(t, 7, gc.Database.EventPoolMaxConns)
		assert.Equal(t, 4, gc.Database.CommandBusMaxConns)
		assert.Equal(t, 8, gc.Database.PluginMaxOpenConns)

		v1 := ConvertGlobalToV1ServerConfig(gc)
		require.NotNil(t, v1.Database)
		assert.Equal(t, 7, v1.Database.EventPoolMaxConns)
		assert.Equal(t, 4, v1.Database.CommandBusMaxConns)
		assert.Equal(t, 8, v1.Database.PluginMaxOpenConns)
	})
}
