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

package cmd

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/dbmetrics"
)

func TestNewEventPublisher_PassesConfiguredMaxConns(t *testing.T) {
	orig := startPostgresEventPublisher
	t.Cleanup(func() { startPostgresEventPublisher = orig })

	var gotMaxConns int
	startPostgresEventPublisher = func(_ context.Context, _ string, _ dbmetrics.Recorder, _ *slog.Logger, opts ...hub.PostgresEventPublisherOption) (hub.EventPublisher, error) {
		gotMaxConns = hub.ResolveEventPoolMaxConns(opts...)
		return hub.NewChannelEventPublisher(), nil
	}

	cfg := &config.GlobalConfig{}
	cfg.Database.Driver = "postgres"
	cfg.Database.URL = "postgres://user:pass@localhost:5432/scion?sslmode=disable"
	cfg.Database.EventPoolMaxConns = 9

	pub, err := newEventPublisher(context.Background(), cfg, dbmetrics.NewDisabled())
	require.NoError(t, err)
	require.NotNil(t, pub)
	assert.Equal(t, 9, gotMaxConns)
}

func TestNewCommandBus_PassesConfiguredMaxConns(t *testing.T) {
	orig := startPostgresCommandBus
	t.Cleanup(func() { startPostgresCommandBus = orig })

	var gotMaxConns int
	startPostgresCommandBus = func(_ context.Context, _ string, _ func(string) bool, _ func(context.Context, string), _ *slog.Logger, opts ...hub.PostgresCommandBusOption) (hub.CommandBus, error) {
		gotMaxConns = hub.ResolveCommandBusMaxConns(opts...)
		return hub.NoopCommandBus{}, nil
	}

	cfg := &config.GlobalConfig{}
	cfg.Database.Driver = "postgres"
	cfg.Database.URL = "postgres://user:pass@localhost:5432/scion?sslmode=disable"
	cfg.Database.CommandBusMaxConns = 7

	bus, err := newCommandBus(context.Background(), cfg, &hub.Server{})
	require.NoError(t, err)
	require.NotNil(t, bus)
	assert.Equal(t, 7, gotMaxConns)
}

func TestInjectPluginDatabaseCreds(t *testing.T) {
	t.Run("postgres injects driver, url, and max open conns", func(t *testing.T) {
		creds := map[string]string{}
		injectPluginDatabaseCreds(creds, config.DatabaseConfig{
			Driver:             "postgres",
			URL:                "postgres://user:pass@localhost:5432/scion",
			PluginMaxOpenConns: 8,
		})
		assert.Equal(t, "postgres", creds["database_driver"])
		assert.Equal(t, "postgres://user:pass@localhost:5432/scion", creds["database_url"])
		assert.Equal(t, "8", creds["database_max_open_conns"])
	})

	t.Run("sqlite injects no database keys", func(t *testing.T) {
		creds := map[string]string{}
		injectPluginDatabaseCreds(creds, config.DatabaseConfig{
			Driver:             "sqlite",
			URL:                "/tmp/hub.db",
			PluginMaxOpenConns: 8,
		})
		assert.Empty(t, creds)
	})
}
