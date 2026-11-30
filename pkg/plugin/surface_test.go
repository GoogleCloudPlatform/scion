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
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubGRPCClient struct{}

func (s *stubGRPCClient) Publish(context.Context, string, *messages.StructuredMessage) error {
	return nil
}
func (s *stubGRPCClient) Subscribe(string, eventbus.EventHandler) (eventbus.Subscription, error) {
	return nil, nil
}
func (s *stubGRPCClient) Close() error                      { return nil }
func (s *stubGRPCClient) Configure(map[string]string) error { return nil }
func (s *stubGRPCClient) GetInfo() (*PluginInfo, error)     { return &PluginInfo{Name: "stub"}, nil }
func (s *stubGRPCClient) HealthCheck() (*HealthStatus, error) {
	return &HealthStatus{Status: "healthy"}, nil
}
func (s *stubGRPCClient) OnReconnect(func()) {}

func TestPluginsConfigFromEntries_PreservesSurface(t *testing.T) {
	cfg := PluginsConfigFromEntries(map[string]V1PluginEntryLike{
		"slack-eu": {
			SelfManaged: true,
			Address:     "localhost:9090",
			Surface:     "slack",
		},
		"discord": {
			SelfManaged: true,
			Address:     "localhost:9091",
		},
	})
	assert.Equal(t, "slack", cfg.Broker["slack-eu"].Surface)
	assert.Equal(t, "", cfg.Broker["discord"].Surface)
}

func TestDiscoverPlugins_PreservesSurface(t *testing.T) {
	cfg := PluginsConfig{
		Broker: map[string]PluginEntry{
			"slack-eu": {
				SelfManaged: true,
				Address:     "localhost:9090",
				Surface:     "slack",
			},
		},
	}
	discovered := DiscoverPlugins(cfg, t.TempDir(), slog.Default())
	require.Len(t, discovered, 1)
	assert.Equal(t, "slack-eu", discovered[0].Name)
	assert.Equal(t, "slack", discovered[0].Surface)
}

func TestManager_LoadOne_SurfaceValidation(t *testing.T) {
	mgr := NewManager(slog.Default())
	mgr.NewGRPCBrokerAdapter = func(_ PluginEntry, _ *slog.Logger) (GRPCBrokerClient, error) {
		return &stubGRPCClient{}, nil
	}
	t.Cleanup(mgr.Shutdown)

	t.Run("valid declared surface on custom-named plugin", func(t *testing.T) {
		err := mgr.LoadOne(PluginTypeBroker, "slack-eu", PluginEntry{
			Mode:    "grpc",
			Address: "localhost:9090",
			Surface: "slack",
		}, "")
		require.NoError(t, err)
		assert.Equal(t, "slack", mgr.GetPluginSurface(PluginTypeBroker, "slack-eu"))
	})

	t.Run("omitted surface defaults to empty", func(t *testing.T) {
		err := mgr.LoadOne(PluginTypeBroker, "discord", PluginEntry{
			Mode:    "grpc",
			Address: "localhost:9091",
		}, "")
		require.NoError(t, err)
		assert.Equal(t, "", mgr.GetPluginSurface(PluginTypeBroker, "discord"))
	})

	t.Run("invalid surface rejected for grpc mode", func(t *testing.T) {
		err := mgr.LoadOne(PluginTypeBroker, "bad-grpc", PluginEntry{
			Mode:    "grpc",
			Address: "localhost:9092",
			Surface: "carrier-pigeon",
		}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid surface")
		assert.Contains(t, err.Error(), "carrier-pigeon")
		assert.False(t, mgr.HasPlugin(PluginTypeBroker, "bad-grpc"))
	})

	t.Run("invalid surface rejected for subprocess mode", func(t *testing.T) {
		err := mgr.LoadOne(PluginTypeBroker, "bad-proc", PluginEntry{
			Surface: "carrier-pigeon",
		}, t.TempDir())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid surface")
		assert.False(t, mgr.HasPlugin(PluginTypeBroker, "bad-proc"))
	})

	t.Run("invalid surface rejected for self-managed mode", func(t *testing.T) {
		err := mgr.LoadOne(PluginTypeBroker, "bad-ext", PluginEntry{
			SelfManaged: true,
			Address:     "localhost:9093",
			Surface:     "carrier-pigeon",
		}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid surface")
		assert.False(t, mgr.HasPlugin(PluginTypeBroker, "bad-ext"))
	})
}
