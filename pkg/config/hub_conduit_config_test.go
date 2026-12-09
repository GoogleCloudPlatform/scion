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
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHubConduitConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     HubConduitConfig
		wantErr []string // substrings; nil = valid
	}{
		{name: "zero", cfg: HubConduitConfig{}},
		{name: "all valid", cfg: HubConduitConfig{
			GrantKeyActivation: "15m", ReconnectWindow: "10s", TCPAllowedPorts: []int{22, 3000},
			InternalListen: ":9810", InternalAdvertise: "https://10.0.0.5:9810", PeerAuth: "HMAC",
			InternalTLSCertFile: "/tls/tls.crt", InternalTLSKeyFile: "/tls/tls.key", InternalTLSCAFile: "/tls/ca.crt",
			InternalTLSServerName: "scion-relay.internal",
			PeerServiceAccounts:   []string{"hub@p.iam.gserviceaccount.com"}, PeerAudience: "aud",
		}},
		{name: "loopback listen without TLS", cfg: HubConduitConfig{InternalListen: "127.0.0.1:9810", InternalAdvertise: "http://127.0.0.1:9810"}},
		{name: "loopback listen behind a same-host terminator", cfg: HubConduitConfig{InternalListen: "127.0.0.1:9810", InternalAdvertise: "https://10.0.0.5:9443"}},
		{name: "wildcard listen without TLS", cfg: HubConduitConfig{InternalListen: ":9810"}, wantErr: []string{"internal_listen", "not a loopback address", "internal_tls_ca_file"}},
		{name: "unspecified listen without TLS", cfg: HubConduitConfig{InternalListen: "0.0.0.0:9810"}, wantErr: []string{"internal_listen", "not a loopback address"}},
		{name: "network listen without TLS", cfg: HubConduitConfig{InternalListen: "10.0.0.5:9810"}, wantErr: []string{"internal_listen", "not a loopback address"}},
		{name: "localhost listen without TLS", cfg: HubConduitConfig{InternalListen: "localhost:9810"}, wantErr: []string{"internal_listen", "not a loopback address", "not localhost"}},
		{name: "ipv6 loopback listen without TLS", cfg: HubConduitConfig{InternalListen: "[::1]:9810", InternalAdvertise: "http://[::1]:9810"}},
		{name: "listen with cert but no key", cfg: HubConduitConfig{InternalListen: ":9810", InternalTLSCertFile: "/tls/tls.crt"}, wantErr: []string{"internal_tls_cert_file and internal_tls_key_file must be set together", "internal_listen"}},
		{name: "key without cert", cfg: HubConduitConfig{InternalTLSKeyFile: "/tls/tls.key"}, wantErr: []string{"set together"}},
		{name: "advertise plaintext to a network host", cfg: HubConduitConfig{InternalAdvertise: "http://10.0.0.5:9810"}, wantErr: []string{"internal_advertise", "not https:// and not loopback"}},
		{name: "advertise plaintext to localhost", cfg: HubConduitConfig{InternalAdvertise: "http://localhost:9810"}, wantErr: []string{"internal_advertise", "not https:// and not loopback", "not localhost"}},
		{name: "advertise plaintext with TLS listener", cfg: HubConduitConfig{InternalListen: ":9810", InternalTLSCertFile: "c", InternalTLSKeyFile: "k", InternalAdvertise: "http://10.0.0.5:9810"}, wantErr: []string{"internal_advertise"}},
		{name: "server name with scheme", cfg: HubConduitConfig{InternalTLSServerName: "https://relay"}, wantErr: []string{"internal_tls_server_name"}},
		{name: "server name with port", cfg: HubConduitConfig{InternalTLSServerName: "relay:9443"}, wantErr: []string{"internal_tls_server_name"}},
		{name: "activation at minimum", cfg: HubConduitConfig{GrantKeyActivation: "1m"}},
		{name: "activation below minimum", cfg: HubConduitConfig{GrantKeyActivation: "30s"}, wantErr: []string{"grant_key_activation", "at least 1m0s"}},
		{name: "activation malformed", cfg: HubConduitConfig{GrantKeyActivation: "soon"}, wantErr: []string{"grant_key_activation"}},
		{name: "reconnect window zero", cfg: HubConduitConfig{ReconnectWindow: "0s"}},
		{name: "reconnect window at max", cfg: HubConduitConfig{ReconnectWindow: "5m"}},
		{name: "reconnect window above max", cfg: HubConduitConfig{ReconnectWindow: "6m"}, wantErr: []string{"reconnect_window", "between 0s and 5m0s"}},
		{name: "reconnect window negative", cfg: HubConduitConfig{ReconnectWindow: "-1s"}, wantErr: []string{"reconnect_window"}},
		{name: "reconnect window malformed", cfg: HubConduitConfig{ReconnectWindow: "fast"}, wantErr: []string{"reconnect_window"}},
		{name: "authz recheck interval at min", cfg: HubConduitConfig{AuthzRecheckInterval: "1s"}},
		{name: "authz recheck interval at max", cfg: HubConduitConfig{AuthzRecheckInterval: "10m"}},
		{name: "authz recheck interval below min", cfg: HubConduitConfig{AuthzRecheckInterval: "500ms"}, wantErr: []string{"authz_recheck_interval", "between 1s and 10m0s"}},
		{name: "authz recheck interval above max", cfg: HubConduitConfig{AuthzRecheckInterval: "11m"}, wantErr: []string{"authz_recheck_interval"}},
		{name: "authz recheck interval malformed", cfg: HubConduitConfig{AuthzRecheckInterval: "often"}, wantErr: []string{"authz_recheck_interval"}},
		{name: "lifetime cap at min", cfg: HubConduitConfig{LifetimeCap: "90s"}},
		{name: "lifetime cap at max", cfg: HubConduitConfig{LifetimeCap: "24h"}},
		{name: "lifetime cap below min", cfg: HubConduitConfig{LifetimeCap: "89s"}, wantErr: []string{"lifetime_cap", "between 1m30s and 24h0m0s"}},
		{name: "lifetime cap equal to the GoAway lead", cfg: HubConduitConfig{LifetimeCap: "60s"}, wantErr: []string{"lifetime_cap"}},
		{name: "lifetime cap zero", cfg: HubConduitConfig{LifetimeCap: "0s"}, wantErr: []string{"lifetime_cap"}},
		{name: "lifetime cap negative", cfg: HubConduitConfig{LifetimeCap: "-1h"}, wantErr: []string{"lifetime_cap"}},
		{name: "lifetime cap above max", cfg: HubConduitConfig{LifetimeCap: "25h"}, wantErr: []string{"lifetime_cap"}},
		{name: "lifetime cap malformed", cfg: HubConduitConfig{LifetimeCap: "an hour"}, wantErr: []string{"lifetime_cap"}},
		{name: "shutdown grace 10s", cfg: HubConduitConfig{ShutdownGrace: "10s"}},
		{name: "shutdown grace 1s", cfg: HubConduitConfig{ShutdownGrace: "1s"}},
		{name: "shutdown grace zero", cfg: HubConduitConfig{ShutdownGrace: "0s"}, wantErr: []string{"server.hub.conduit.shutdown_grace", "greater than 0"}},
		{name: "shutdown grace negative", cfg: HubConduitConfig{ShutdownGrace: "-10s"}, wantErr: []string{"server.hub.conduit.shutdown_grace", "greater than 0"}},
		{name: "shutdown grace malformed", cfg: HubConduitConfig{ShutdownGrace: "ten seconds"}, wantErr: []string{"server.hub.conduit.shutdown_grace"}},
		{name: "shutdown lame duck 6s", cfg: HubConduitConfig{ShutdownLameDuck: "6s"}},
		{name: "shutdown lame duck zero disables", cfg: HubConduitConfig{ShutdownLameDuck: "0s"}},
		{name: "shutdown lame duck negative", cfg: HubConduitConfig{ShutdownLameDuck: "-1s"}, wantErr: []string{"server.hub.conduit.shutdown_lame_duck", "greater than or equal to 0"}},
		{name: "shutdown lame duck malformed", cfg: HubConduitConfig{ShutdownLameDuck: "six seconds"}, wantErr: []string{"server.hub.conduit.shutdown_lame_duck"}},
		{name: "proxy session max age at min", cfg: HubConduitConfig{ProxySessionMaxAge: "5m"}},
		{name: "proxy session max age at max", cfg: HubConduitConfig{ProxySessionMaxAge: "1h"}},
		{name: "proxy session max age below min", cfg: HubConduitConfig{ProxySessionMaxAge: "4m59s"}, wantErr: []string{"proxy_session_max_age", "between 5m0s and 1h0m0s"}},
		{name: "proxy session max age above max", cfg: HubConduitConfig{ProxySessionMaxAge: "61m"}, wantErr: []string{"proxy_session_max_age"}},
		{name: "proxy session max age zero", cfg: HubConduitConfig{ProxySessionMaxAge: "0s"}, wantErr: []string{"proxy_session_max_age"}},
		{name: "proxy session max age malformed", cfg: HubConduitConfig{ProxySessionMaxAge: "soon"}, wantErr: []string{"proxy_session_max_age"}},
		{name: "stream authz max at min", cfg: HubConduitConfig{StreamAuthzMax: HubConduitStreamAuthzMax{User: "1m", Broker: "1m", Agent: "1m"}}},
		{name: "stream authz max at max", cfg: HubConduitConfig{StreamAuthzMax: HubConduitStreamAuthzMax{User: "168h", Broker: "168h", Agent: "168h"}}},
		{name: "stream authz max user below min", cfg: HubConduitConfig{StreamAuthzMax: HubConduitStreamAuthzMax{User: "59s"}}, wantErr: []string{"stream_authz_max.user", "between 1m0s and 168h0m0s"}},
		{name: "stream authz max user above max", cfg: HubConduitConfig{StreamAuthzMax: HubConduitStreamAuthzMax{User: "169h"}}, wantErr: []string{"stream_authz_max.user"}},
		{name: "stream authz max user malformed", cfg: HubConduitConfig{StreamAuthzMax: HubConduitStreamAuthzMax{User: "a while"}}, wantErr: []string{"stream_authz_max.user"}},
		{name: "stream authz max broker validated", cfg: HubConduitConfig{StreamAuthzMax: HubConduitStreamAuthzMax{Broker: "30s"}}, wantErr: []string{"stream_authz_max.broker"}},
		{name: "stream authz max agent validated", cfg: HubConduitConfig{StreamAuthzMax: HubConduitStreamAuthzMax{Agent: "8d"}}, wantErr: []string{"stream_authz_max.agent"}},
		{name: "stream authz max every field reported", cfg: HubConduitConfig{StreamAuthzMax: HubConduitStreamAuthzMax{User: "0s", Broker: "-1h", Agent: "x"}},
			wantErr: []string{"stream_authz_max.user", "stream_authz_max.broker", "stream_authz_max.agent"}},
		{name: "port out of range", cfg: HubConduitConfig{TCPAllowedPorts: []int{0, 65536}}, wantErr: []string{"port 0 is outside", "port 65536 is outside"}},
		{name: "port duplicated", cfg: HubConduitConfig{TCPAllowedPorts: []int{22, 22}}, wantErr: []string{"port 22 is listed twice"}},
		{name: "deny port out of range", cfg: HubConduitConfig{DenyPorts: []int{0, 65536}}, wantErr: []string{"deny_ports: port 0 is outside", "deny_ports: port 65536 is outside"}},
		{name: "listen without port", cfg: HubConduitConfig{InternalListen: "10.0.0.5", InternalTLSCertFile: "c", InternalTLSKeyFile: "k"}, wantErr: []string{"internal_listen"}},
		{name: "listen bad port", cfg: HubConduitConfig{InternalListen: "10.0.0.5:http", InternalTLSCertFile: "c", InternalTLSKeyFile: "k"}, wantErr: []string{"internal_listen"}},
		{name: "listen port too big", cfg: HubConduitConfig{InternalListen: ":70000", InternalTLSCertFile: "c", InternalTLSKeyFile: "k"}, wantErr: []string{"internal_listen"}},
		{name: "advertise https", cfg: HubConduitConfig{InternalAdvertise: "https://relay.internal:9810/"}},
		{name: "advertise no scheme", cfg: HubConduitConfig{InternalAdvertise: "10.0.0.5:9810"}, wantErr: []string{"internal_advertise"}},
		{name: "advertise ws scheme", cfg: HubConduitConfig{InternalAdvertise: "ws://10.0.0.5:9810"}, wantErr: []string{"internal_advertise"}},
		{name: "advertise with path", cfg: HubConduitConfig{InternalAdvertise: "http://10.0.0.5:9810/x"}, wantErr: []string{"internal_advertise"}},
		{name: "advertise with query", cfg: HubConduitConfig{InternalAdvertise: "http://10.0.0.5:9810?a=b"}, wantErr: []string{"internal_advertise"}},
		{name: "peer auth oidc", cfg: HubConduitConfig{PeerAuth: "oidc"}},
		{name: "peer auth unknown", cfg: HubConduitConfig{PeerAuth: "mtls"}, wantErr: []string{"peer_auth"}},
		{name: "peer SA not an email", cfg: HubConduitConfig{PeerServiceAccounts: []string{"hub"}}, wantErr: []string{"peer_service_accounts"}},
		{name: "peer SA comma list in one entry", cfg: HubConduitConfig{PeerServiceAccounts: []string{"a@p.iam.gserviceaccount.com,b@p.iam.gserviceaccount.com"}}, wantErr: []string{"peer_service_accounts"}},
		{name: "peer SA with inner space", cfg: HubConduitConfig{PeerServiceAccounts: []string{"a@p.iam.gserviceaccount.com b@p"}}, wantErr: []string{"peer_service_accounts"}},
		{name: "peer SA padded", cfg: HubConduitConfig{PeerServiceAccounts: []string{" hub@p.iam.gserviceaccount.com"}}, wantErr: []string{"peer_service_accounts"}},
		{name: "instance id", cfg: HubConduitConfig{InstanceID: "hub-east-1.example_0"}},
		{name: "instance id with space", cfg: HubConduitConfig{InstanceID: "hub 1"}, wantErr: []string{"instance_id"}},
		{name: "instance id non-ascii", cfg: HubConduitConfig{InstanceID: "hüb"}, wantErr: []string{"instance_id"}},
		{name: "instance id too long", cfg: HubConduitConfig{InstanceID: strings.Repeat("a", ConduitMaxInstanceIDLen+1)}, wantErr: []string{"instance_id", "at most 128"}},
		{name: "every problem reported", cfg: HubConduitConfig{GrantKeyActivation: "1s", ReconnectWindow: "1h", PeerAuth: "x"},
			wantErr: []string{"grant_key_activation", "reconnect_window", "peer_auth"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr == nil {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestHubConduitConfig_Durations(t *testing.T) {
	tests := []struct {
		name           string
		cfg            HubConduitConfig
		wantActivation time.Duration
		wantWindow     time.Duration
	}{
		{name: "unset means default", cfg: HubConduitConfig{}},
		{name: "set", cfg: HubConduitConfig{GrantKeyActivation: "20m", ReconnectWindow: "2s"}, wantActivation: 20 * time.Minute, wantWindow: 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := tt.cfg.GrantKeyActivationDuration()
			require.NoError(t, err)
			assert.Equal(t, tt.wantActivation, a)
			w, err := tt.cfg.ReconnectWindowDuration()
			require.NoError(t, err)
			assert.Equal(t, tt.wantWindow, w)
		})
	}
}

// TestHubConduitConfig_StreamAuthzMaxDurations: unset values take the Q6
// defaults (8h for user streams, 24h for broker and agent streams); set
// values are parsed per field.
func TestHubConduitConfig_StreamAuthzMaxDurations(t *testing.T) {
	tests := []struct {
		name string
		cfg  HubConduitStreamAuthzMax
		want ConduitStreamAuthzMax
	}{
		{name: "defaults", want: ConduitStreamAuthzMax{User: 8 * time.Hour, Broker: 24 * time.Hour, Agent: 24 * time.Hour}},
		{name: "user only", cfg: HubConduitStreamAuthzMax{User: "2h"}, want: ConduitStreamAuthzMax{User: 2 * time.Hour, Broker: 24 * time.Hour, Agent: 24 * time.Hour}},
		{name: "all set", cfg: HubConduitStreamAuthzMax{User: "30m", Broker: "12h", Agent: "168h"}, want: ConduitStreamAuthzMax{User: 30 * time.Minute, Broker: 12 * time.Hour, Agent: 168 * time.Hour}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := HubConduitConfig{StreamAuthzMax: tt.cfg}.StreamAuthzMaxDurations()
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
	assert.Equal(t, 8*time.Hour, ConduitDefaultUserStreamAuthzMax)
	assert.Equal(t, 24*time.Hour, ConduitDefaultServiceStreamAuthzMax)
	_, err := HubConduitConfig{StreamAuthzMax: HubConduitStreamAuthzMax{User: "soon"}}.StreamAuthzMaxDurations()
	assert.ErrorContains(t, err, "stream_authz_max.user")
}

// TestHubConduitConfig_StreamAuthzMaxTypoIsUnused: stream_authz_max is a
// typed struct, so a misspelt field is reported as an unrecognized key
// (and the default applies) rather than silently accepted.
func TestHubConduitConfig_StreamAuthzMaxTypoIsUnused(t *testing.T) {
	k := koanf.New(".")
	require.NoError(t, k.Load(confmap.Provider(map[string]interface{}{
		"hub.conduit.streamAuthzMax.users": "2h",
		"hub.conduit.streamAuthzMax.agent": "12h",
	}, "."), nil))
	var gc GlobalConfig
	unused, err := decodeCollectingUnused(k, &gc)
	require.NoError(t, err)
	assert.Contains(t, strings.ToLower(strings.Join(unused, ",")), "streamauthzmax.users")
	assert.Equal(t, HubConduitStreamAuthzMax{Agent: "12h"}, gc.Hub.Conduit.StreamAuthzMax)
}

func TestHubConduitConfig_IsZero(t *testing.T) {
	for name, c := range map[string]HubConduitConfig{
		"activation": {GrantKeyActivation: "1m"},
		"ports":      {TCPAllowedPorts: []int{22}},
		"no ssh":     {DisableSSH: true},
		"deny ports": {DenyPorts: []int{9999}},
		"no sockets": {DisableSSHSocketForwarding: true},
		"listen":     {InternalListen: ":1"},
		"advertise":  {InternalAdvertise: "http://h:1"},
		"tls cert":   {InternalTLSCertFile: "c"},
		"tls key":    {InternalTLSKeyFile: "k"},
		"tls ca":     {InternalTLSCAFile: "ca"},
		"tls name":   {InternalTLSServerName: "n"},
		"peer auth":  {PeerAuth: "hmac"},
		"peer SAs":   {PeerServiceAccounts: []string{"a@b"}},
		"audience":   {PeerAudience: "a"},
		"window":     {ReconnectWindow: "1s"},
		"instance":   {InstanceID: "hub-0"},
		"recheck":    {AuthzRecheckInterval: "30s"},
		"cap":        {LifetimeCap: "1h"},
		"grace":      {ShutdownGrace: "10s"},
		"lameDuck":   {ShutdownLameDuck: "6s"},
		"proxy age":  {ProxySessionMaxAge: "30m"},
		"authz max":  {StreamAuthzMax: HubConduitStreamAuthzMax{Agent: "1h"}},
	} {
		assert.False(t, c.IsZero(), name)
	}
	assert.True(t, HubConduitConfig{}.IsZero())
}

func TestConduitConfig_V1RoundTrip(t *testing.T) {
	gc := &GlobalConfig{}
	gc.Hub.Conduit = HubConduitConfig{
		GrantKeyActivation: "20m", TCPAllowedPorts: []int{22, 8080}, InternalListen: ":9810",
		DisableSSH: true, DenyPorts: []int{9999}, DisableSSHSocketForwarding: true,
		InternalAdvertise: "https://10.0.0.5:9810", PeerAuth: "oidc",
		InternalTLSCertFile: "/tls/tls.crt", InternalTLSKeyFile: "/tls/tls.key", InternalTLSCAFile: "/tls/ca.crt",
		InternalTLSServerName: "scion-relay.internal",
		PeerServiceAccounts:   []string{"hub@p.iam.gserviceaccount.com"}, PeerAudience: "aud", ReconnectWindow: "7s",
		InstanceID: "hub-0", AuthzRecheckInterval: "45s", LifetimeCap: "1800s", ShutdownGrace: "10s",
		ProxySessionMaxAge: "20m", StreamAuthzMax: HubConduitStreamAuthzMax{User: "4h", Broker: "20h", Agent: "22h"},
	}
	v1 := ConvertGlobalToV1ServerConfig(gc)
	require.NotNil(t, v1.Hub)
	require.NotNil(t, v1.Hub.Conduit)
	assert.Equal(t, "7s", v1.Hub.Conduit.ReconnectWindow)
	assert.Equal(t, gc.Hub.Conduit, ConvertV1ServerToGlobalConfig(v1).Hub.Conduit)

	assert.Nil(t, ConvertGlobalToV1ServerConfig(&GlobalConfig{}).Hub.Conduit, "an unset conduit block is omitted")
}

// conduitSchemaEnvVar reads the x-env-var of server.hub.conduit.<field>
// from the v1 settings schema.
func conduitSchemaEnvVar(t *testing.T, field string) string {
	t.Helper()
	data, err := schemasFS.ReadFile(settingsSchemaFiles["1"])
	require.NoError(t, err)
	var root map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &root))
	prop := findSchemaProperty(t, root, "server", "hub", "conduit", field)
	envVar, _ := prop["x-env-var"].(string)
	require.NotEmpty(t, envVar, "schema: server.hub.conduit.%s has no x-env-var", field)
	return envVar
}

func TestLoadGlobalConfig_ConduitSettings(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	configPath := filepath.Join(tmpDir, "settings.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
schema_version: "1"
server:
  hub:
    conduit:
      grant_key_activation: 20m
      tcp_allowed_ports: [22, 3000]
      disable_ssh: true
      deny_ports: [9999]
      disable_ssh_socket_forwarding: true
      internal_listen: ":9810"
      internal_tls_cert_file: /tls/tls.crt
      internal_tls_key_file: /tls/tls.key
      internal_tls_ca_file: /tls/ca.crt
      internal_tls_server_name: scion-relay.internal
      peer_auth: hmac
      reconnect_window: 3s
      authz_recheck_interval: 30s
      lifetime_cap: 1800s
      stream_authz_max:
        user: 4h
        agent: 12h
`), 0644))

	cfg, err := LoadGlobalConfig(configPath)
	require.NoError(t, err)
	c := cfg.Hub.Conduit
	assert.Equal(t, "20m", c.GrantKeyActivation)
	assert.Equal(t, []int{22, 3000}, c.TCPAllowedPorts)
	assert.True(t, c.DisableSSH)
	assert.Equal(t, []int{9999}, c.DenyPorts)
	assert.True(t, c.DisableSSHSocketForwarding)
	assert.Equal(t, ":9810", c.InternalListen)
	assert.Equal(t, "/tls/tls.crt", c.InternalTLSCertFile)
	assert.Equal(t, "/tls/tls.key", c.InternalTLSKeyFile)
	assert.Equal(t, "/tls/ca.crt", c.InternalTLSCAFile)
	assert.Equal(t, "scion-relay.internal", c.InternalTLSServerName)
	assert.True(t, c.InternalTLS())
	assert.Equal(t, "hmac", c.PeerAuth)
	assert.Equal(t, "3s", c.ReconnectWindow)
	assert.Equal(t, "30s", c.AuthzRecheckInterval)
	d, err := c.AuthzRecheckIntervalDuration()
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, d)
	assert.Equal(t, HubConduitStreamAuthzMax{User: "4h", Agent: "12h"}, c.StreamAuthzMax)
	m, err := c.StreamAuthzMaxDurations()
	require.NoError(t, err)
	assert.Equal(t, ConduitStreamAuthzMax{User: 4 * time.Hour, Broker: 24 * time.Hour, Agent: 12 * time.Hour}, m)

	assert.Equal(t, "1800s", c.LifetimeCap)
	capD, err := c.LifetimeCapDuration()
	require.NoError(t, err)
	assert.Equal(t, 30*time.Minute, capD)

	t.Run("lifetime cap env", func(t *testing.T) {
		t.Setenv(conduitSchemaEnvVar(t, "lifetime_cap"), "120s")
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		assert.Equal(t, "120s", cfg.Hub.Conduit.LifetimeCap)
	})

	t.Run("internal tls env", func(t *testing.T) {
		want := map[string]string{
			"internal_tls_cert_file":   "/env/tls.crt",
			"internal_tls_key_file":    "/env/tls.key",
			"internal_tls_ca_file":     "/env/ca.crt",
			"internal_tls_server_name": "relay.env",
		}
		for field, v := range want {
			envVar := conduitSchemaEnvVar(t, field)
			require.Equal(t, "SCION_SERVER_HUB_CONDUIT_"+strings.ToUpper(strings.ReplaceAll(field, "_", "")), envVar)
			t.Setenv(envVar, v)
		}
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		c := cfg.Hub.Conduit
		assert.Equal(t, []string{"/env/tls.crt", "/env/tls.key", "/env/ca.crt", "relay.env"},
			[]string{c.InternalTLSCertFile, c.InternalTLSKeyFile, c.InternalTLSCAFile, c.InternalTLSServerName})
	})

	t.Run("env override", func(t *testing.T) {
		t.Setenv(conduitSchemaEnvVar(t, "reconnect_window"), "9s")
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		assert.Equal(t, "9s", cfg.Hub.Conduit.ReconnectWindow)
	})

	t.Run("list env vars", func(t *testing.T) {
		tests := []struct {
			name, sas, ports string
			wantSAs          []string
			wantPorts        []int
		}{
			{name: "comma lists, trimmed", sas: "a@p.iam.gserviceaccount.com, b@p.iam.gserviceaccount.com ", ports: "22, 3000,",
				wantSAs: []string{"a@p.iam.gserviceaccount.com", "b@p.iam.gserviceaccount.com"}, wantPorts: []int{22, 3000}},
			{name: "single entries", sas: "a@p.iam.gserviceaccount.com", ports: "8080",
				wantSAs: []string{"a@p.iam.gserviceaccount.com"}, wantPorts: []int{8080}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Setenv(conduitSchemaEnvVar(t, "peer_service_accounts"), tt.sas)
				t.Setenv(conduitSchemaEnvVar(t, "tcp_allowed_ports"), tt.ports)
				cfg, err := LoadGlobalConfig(configPath)
				require.NoError(t, err)
				assert.Equal(t, tt.wantSAs, cfg.Hub.Conduit.PeerServiceAccounts)
				assert.Equal(t, tt.wantPorts, cfg.Hub.Conduit.TCPAllowedPorts)
				assert.NoError(t, cfg.Hub.Conduit.Validate())
			})
		}
	})

	t.Run("deny env vars", func(t *testing.T) {
		t.Setenv(conduitSchemaEnvVar(t, "disable_ssh"), "false")
		t.Setenv(conduitSchemaEnvVar(t, "deny_ports"), "9999, 9000")
		t.Setenv(conduitSchemaEnvVar(t, "disable_ssh_socket_forwarding"), "false")
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		assert.False(t, cfg.Hub.Conduit.DisableSSH)
		assert.Equal(t, []int{9999, 9000}, cfg.Hub.Conduit.DenyPorts)
		assert.False(t, cfg.Hub.Conduit.DisableSSHSocketForwarding)
	})

	t.Run("authz recheck interval env", func(t *testing.T) {
		t.Setenv(conduitSchemaEnvVar(t, "authz_recheck_interval"), "15s")
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		assert.Equal(t, "15s", cfg.Hub.Conduit.AuthzRecheckInterval)
	})

	t.Run("stream authz max env", func(t *testing.T) {
		data, err := schemasFS.ReadFile(settingsSchemaFiles["1"])
		require.NoError(t, err)
		var root map[string]interface{}
		require.NoError(t, json.Unmarshal(data, &root))
		want := map[string]string{"user": "3h", "broker": "30h", "agent": "40h"}
		for field, v := range want {
			prop := findSchemaProperty(t, root, "server", "hub", "conduit", "stream_authz_max", field)
			envVar, _ := prop["x-env-var"].(string)
			require.Equal(t, "SCION_SERVER_HUB_CONDUIT_STREAMAUTHZMAX_"+strings.ToUpper(field), envVar)
			t.Setenv(envVar, v)
		}
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		assert.Equal(t, HubConduitStreamAuthzMax{User: "3h", Broker: "30h", Agent: "40h"}, cfg.Hub.Conduit.StreamAuthzMax)
		assert.NoError(t, cfg.Hub.Conduit.Validate())
	})

	t.Run("instance id env", func(t *testing.T) {
		t.Setenv(conduitSchemaEnvVar(t, "instance_id"), "hub-east-1")
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		assert.Equal(t, "hub-east-1", cfg.Hub.Conduit.InstanceID)
	})
}

// TestConduitListKeysSplit: the bootstrap (opsettings) and v1 env paths
// split the conduit list settings' comma-separated env values.
func TestConduitListKeysSplit(t *testing.T) {
	for _, keys := range [][]string{commaSplitKoanfKeys, conduitV1EnvListKeys} {
		k := koanf.New(".")
		require.NoError(t, k.Load(confmap.Provider(map[string]interface{}{
			"server.hub.conduit.peer_service_accounts": "a@p.iam.gserviceaccount.com, b@p.iam.gserviceaccount.com",
			"server.hub.conduit.tcp_allowed_ports":     "22,3000",
			"server.hub.conduit.deny_ports":            "9999,9000",
		}, "."), nil))
		splitKoanfListKeys(k, keys)
		assert.Equal(t, []string{"a@p.iam.gserviceaccount.com", "b@p.iam.gserviceaccount.com"}, k.Strings("server.hub.conduit.peer_service_accounts"))
		assert.Equal(t, []int{22, 3000}, k.Ints("server.hub.conduit.tcp_allowed_ports"))
		assert.Equal(t, []int{9999, 9000}, k.Ints("server.hub.conduit.deny_ports"))
	}
}

// TestConduitLifetimeCap_Default: an unset lifetime_cap is the 3500s
// default and passes validation.
func TestConduitLifetimeCap_Default(t *testing.T) {
	d, err := HubConduitConfig{}.LifetimeCapDuration()
	require.NoError(t, err)
	assert.Equal(t, 3500*time.Second, d)
	assert.Equal(t, ConduitDefaultLifetimeCap, d)
	assert.NoError(t, HubConduitConfig{}.Validate())
}

// TestConduitLifetimeCap_EnvMapping: SCION_SERVER_HUB_CONDUIT_LIFETIMECAP
// is the schema's env var for server.hub.conduit.lifetime_cap and maps to
// that key in both the opsettings keyspace (snake_case) and the hub
// config (camelCase), so the setting can be given by environment.
func TestConduitLifetimeCap_EnvMapping(t *testing.T) {
	const env = "SCION_SERVER_HUB_CONDUIT_LIFETIMECAP"
	assert.Equal(t, env, conduitSchemaEnvVar(t, "lifetime_cap"))
	assert.Equal(t, "server.hub.conduit.lifetime_cap", serverEnvToOpsettingsKey("HUB_CONDUIT_LIFETIMECAP"))

	t.Setenv(env, "600s")
	k := LoadEnvKoanf()
	assert.Equal(t, "600s", k.String("server.hub.conduit.lifetime_cap"), "keys: %v", k.Keys())

	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	configPath := filepath.Join(tmpDir, "settings.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("schema_version: \"1\"\nserver:\n  hub:\n    conduit:\n      lifetime_cap: 1800s\n"), 0644))
	cfg, err := LoadGlobalConfig(configPath)
	require.NoError(t, err)
	assert.Equal(t, "600s", cfg.Hub.Conduit.LifetimeCap, "the env var overrides the file")
	d, err := cfg.Hub.Conduit.LifetimeCapDuration()
	require.NoError(t, err)
	assert.Equal(t, 10*time.Minute, d)
}

// TestConduitShutdownGrace_EnvMapping:
// SCION_SERVER_HUB_CONDUIT_SHUTDOWNGRACE is the schema's env var for
// server.hub.conduit.shutdown_grace and maps to that key in both the
// opsettings keyspace and the hub config. It has no default: unset means
// no cap (the drain is unchanged); an invalid value fails validation.
func TestConduitShutdownGrace_EnvMapping(t *testing.T) {
	const env = "SCION_SERVER_HUB_CONDUIT_SHUTDOWNGRACE"
	assert.Equal(t, env, conduitSchemaEnvVar(t, "shutdown_grace"))
	assert.Equal(t, "server.hub.conduit.shutdown_grace", serverEnvToOpsettingsKey("HUB_CONDUIT_SHUTDOWNGRACE"))

	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	configPath := filepath.Join(tmpDir, "settings.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("schema_version: \"1\"\nserver:\n  hub:\n    conduit:\n      reconnect_window: 3s\n"), 0644))

	t.Run("unset", func(t *testing.T) {
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		assert.Empty(t, cfg.Hub.Conduit.ShutdownGrace)
		d, set, err := cfg.Hub.Conduit.ShutdownGraceDuration()
		require.NoError(t, err)
		assert.False(t, set, "no default: unset means no cap")
		assert.Zero(t, d)
		assert.NoError(t, cfg.Hub.Conduit.Validate())
	})

	t.Run("set", func(t *testing.T) {
		t.Setenv(env, "10s")
		k := LoadEnvKoanf()
		assert.Equal(t, "10s", k.String("server.hub.conduit.shutdown_grace"), "keys: %v", k.Keys())
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		assert.Equal(t, "10s", cfg.Hub.Conduit.ShutdownGrace)
		d, set, err := cfg.Hub.Conduit.ShutdownGraceDuration()
		require.NoError(t, err)
		assert.True(t, set)
		assert.Equal(t, 10*time.Second, d)
	})

	t.Run("invalid", func(t *testing.T) {
		for _, v := range []string{"0s", "-5s", "soon"} {
			t.Setenv(env, v)
			cfg, err := LoadGlobalConfig(configPath)
			require.NoError(t, err)
			assert.Equal(t, v, cfg.Hub.Conduit.ShutdownGrace)
			err = cfg.Hub.Conduit.Validate()
			require.Error(t, err, v)
			assert.Contains(t, err.Error(), "server.hub.conduit.shutdown_grace", v)
		}
	})
}

// TestConduitShutdownLameDuck_EnvMapping:
// SCION_SERVER_HUB_CONDUIT_SHUTDOWNLAMEDUCK is the schema's env var for
// server.hub.conduit.shutdown_lame_duck and maps to that key in both the
// opsettings keyspace and the hub config. "0s" explicitly disables it;
// negative and malformed values fail validation.
func TestConduitShutdownLameDuck_EnvMapping(t *testing.T) {
	const env = "SCION_SERVER_HUB_CONDUIT_SHUTDOWNLAMEDUCK"
	assert.Equal(t, env, conduitSchemaEnvVar(t, "shutdown_lame_duck"))
	assert.Equal(t, "server.hub.conduit.shutdown_lame_duck", serverEnvToOpsettingsKey("HUB_CONDUIT_SHUTDOWNLAMEDUCK"))

	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	configPath := filepath.Join(tmpDir, "settings.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("schema_version: \"1\"\nserver:\n  hub:\n    conduit:\n      reconnect_window: 3s\n"), 0644))

	t.Run("unset", func(t *testing.T) {
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		assert.Empty(t, cfg.Hub.Conduit.ShutdownLameDuck)
		d, set, err := cfg.Hub.Conduit.ShutdownLameDuckDuration()
		require.NoError(t, err)
		assert.False(t, set)
		assert.Zero(t, d)
		assert.NoError(t, cfg.Hub.Conduit.Validate())
	})

	t.Run("set", func(t *testing.T) {
		t.Setenv(env, "8s")
		k := LoadEnvKoanf()
		assert.Equal(t, "8s", k.String("server.hub.conduit.shutdown_lame_duck"), "keys: %v", k.Keys())
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		assert.Equal(t, "8s", cfg.Hub.Conduit.ShutdownLameDuck)
		d, set, err := cfg.Hub.Conduit.ShutdownLameDuckDuration()
		require.NoError(t, err)
		assert.True(t, set)
		assert.Equal(t, 8*time.Second, d)
	})

	t.Run("zero_disables", func(t *testing.T) {
		t.Setenv(env, "0s")
		cfg, err := LoadGlobalConfig(configPath)
		require.NoError(t, err)
		d, set, err := cfg.Hub.Conduit.ShutdownLameDuckDuration()
		require.NoError(t, err)
		assert.True(t, set)
		assert.Zero(t, d)
		assert.NoError(t, cfg.Hub.Conduit.Validate())
	})

	t.Run("invalid", func(t *testing.T) {
		for _, v := range []string{"-1s", "soon"} {
			t.Setenv(env, v)
			cfg, err := LoadGlobalConfig(configPath)
			require.NoError(t, err)
			assert.Equal(t, v, cfg.Hub.Conduit.ShutdownLameDuck)
			err = cfg.Hub.Conduit.Validate()
			require.Error(t, err, v)
			assert.Contains(t, err.Error(), "server.hub.conduit.shutdown_lame_duck", v)
		}
	})
}

// TestConduitProxySessionMaxAge_EnvMapping:
// SCION_SERVER_HUB_CONDUIT_PROXYSESSIONMAXAGE is the schema's env var for
// server.hub.conduit.proxy_session_max_age and maps to that key in both
// the opsettings keyspace and the hub config; the default is 1h.
func TestConduitProxySessionMaxAge_EnvMapping(t *testing.T) {
	const env = "SCION_SERVER_HUB_CONDUIT_PROXYSESSIONMAXAGE"
	assert.Equal(t, env, conduitSchemaEnvVar(t, "proxy_session_max_age"))
	assert.Equal(t, "server.hub.conduit.proxy_session_max_age", serverEnvToOpsettingsKey("HUB_CONDUIT_PROXYSESSIONMAXAGE"))

	d, err := HubConduitConfig{}.ProxySessionMaxAgeDuration()
	require.NoError(t, err)
	assert.Equal(t, time.Hour, d, "default")

	t.Setenv(env, "15m")
	k := LoadEnvKoanf()
	assert.Equal(t, "15m", k.String("server.hub.conduit.proxy_session_max_age"), "keys: %v", k.Keys())

	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	configPath := filepath.Join(tmpDir, "settings.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("schema_version: \"1\"\nserver:\n  hub:\n    conduit:\n      proxy_session_max_age: 30m\n"), 0644))
	cfg, err := LoadGlobalConfig(configPath)
	require.NoError(t, err)
	assert.Equal(t, "15m", cfg.Hub.Conduit.ProxySessionMaxAge, "the env var overrides the file")
	d, err = cfg.Hub.Conduit.ProxySessionMaxAgeDuration()
	require.NoError(t, err)
	assert.Equal(t, 15*time.Minute, d)
}
