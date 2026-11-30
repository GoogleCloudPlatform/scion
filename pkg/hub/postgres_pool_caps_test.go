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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestBuildEventPoolConfig_MaxConns(t *testing.T) {
	const dsn = "postgres://user:pass@localhost:5432/scion?sslmode=disable"

	t.Run("default cap applied when zero or negative", func(t *testing.T) {
		for _, in := range []int{0, -5} {
			cfg, err := buildEventPoolConfig(dsn, in)
			require.NoError(t, err)
			assert.Equal(t, int32(config.DefaultPostgresEventPoolMaxConns), cfg.MaxConns)
			assert.Equal(t, "60", cfg.ConnConfig.RuntimeParams["tcp_keepalives_idle"])
		}
	})

	t.Run("explicit positive cap overrides default", func(t *testing.T) {
		cfg, err := buildEventPoolConfig(dsn, 9)
		require.NoError(t, err)
		assert.Equal(t, int32(9), cfg.MaxConns)
	})

	t.Run("option sets maxConns", func(t *testing.T) {
		var o pgEventPublisherOptions
		WithEventPoolMaxConns(7)(&o)
		assert.Equal(t, 7, o.maxConns)
	})
}

func TestBuildCommandBusPoolConfig_MaxConns(t *testing.T) {
	const dsn = "postgres://user:pass@localhost:5432/scion?sslmode=disable"

	t.Run("default cap applied when zero or negative", func(t *testing.T) {
		for _, in := range []int{0, -1} {
			cfg, err := buildCommandBusPoolConfig(dsn, in)
			require.NoError(t, err)
			assert.Equal(t, int32(config.DefaultPostgresCommandBusMaxConns), cfg.MaxConns)
			assert.Equal(t, "60", cfg.ConnConfig.RuntimeParams["tcp_keepalives_idle"])
		}
	})

	t.Run("explicit positive cap overrides default", func(t *testing.T) {
		cfg, err := buildCommandBusPoolConfig(dsn, 6)
		require.NoError(t, err)
		assert.Equal(t, int32(6), cfg.MaxConns)
	})

	t.Run("option sets maxConns", func(t *testing.T) {
		var o pgCommandBusOptions
		WithCommandBusMaxConns(3)(&o)
		assert.Equal(t, 3, o.maxConns)
		assert.Equal(t, 3, ResolveCommandBusMaxConns(WithCommandBusMaxConns(3)))
		assert.Equal(t, config.DefaultPostgresCommandBusMaxConns, ResolveCommandBusMaxConns())
	})
}

func TestGetPluginHubCredsChecked_DatabaseMaxOpenConns(t *testing.T) {
	t.Run("postgres emits database_max_open_conns when configured", func(t *testing.T) {
		s := &Server{
			dbDriver:    "postgres",
			databaseDSN: "postgres://user:pass@localhost:5432/scion",
		}
		s.SetPluginDBMaxOpenConns(7)

		creds, _ := s.getPluginHubCredsChecked(context.Background(), "discord")
		assert.Equal(t, "postgres", creds["database_driver"])
		assert.Equal(t, "postgres://user:pass@localhost:5432/scion", creds["database_url"])
		assert.Equal(t, "7", creds["database_max_open_conns"])
	})

	t.Run("postgres omits database_max_open_conns when unset", func(t *testing.T) {
		s := &Server{
			dbDriver:    "postgres",
			databaseDSN: "postgres://user:pass@localhost:5432/scion",
		}

		creds, _ := s.getPluginHubCredsChecked(context.Background(), "discord")
		assert.Equal(t, "postgres", creds["database_driver"])
		assert.Equal(t, "postgres://user:pass@localhost:5432/scion", creds["database_url"])
		_, hasCap := creds["database_max_open_conns"]
		assert.False(t, hasCap)
	})

	t.Run("sqlite emits no database keys", func(t *testing.T) {
		s := &Server{
			dbDriver:    "sqlite",
			databaseDSN: "/tmp/hub.db",
		}
		s.SetPluginDBMaxOpenConns(7)

		creds, _ := s.getPluginHubCredsChecked(context.Background(), "discord")
		_, hasDriver := creds["database_driver"]
		_, hasURL := creds["database_url"]
		_, hasCap := creds["database_max_open_conns"]
		assert.False(t, hasDriver)
		assert.False(t, hasURL)
		assert.False(t, hasCap)
	})
}
