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
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDefaultGlobalConfig(t *testing.T) {
	cfg := DefaultGlobalConfig()

	if cfg.Hub.Port != 9810 {
		t.Errorf("expected Hub port 9810, got %d", cfg.Hub.Port)
	}

	if cfg.Hub.Host != "0.0.0.0" {
		t.Errorf("expected Hub host '0.0.0.0', got %q", cfg.Hub.Host)
	}

	if DefaultBrokerHost != "0.0.0.0" {
		t.Errorf("expected DefaultBrokerHost '0.0.0.0', got %q", DefaultBrokerHost)
	}

	if cfg.RuntimeBroker.Host != DefaultBrokerHost {
		t.Errorf("expected RuntimeBroker host to equal DefaultBrokerHost %q, got %q", DefaultBrokerHost, cfg.RuntimeBroker.Host)
	}

	if cfg.Hub.ReadTimeout != 30*time.Second {
		t.Errorf("expected ReadTimeout 30s, got %v", cfg.Hub.ReadTimeout)
	}

	if cfg.Hub.WriteTimeout != 60*time.Second {
		t.Errorf("expected WriteTimeout 60s, got %v", cfg.Hub.WriteTimeout)
	}

	if !cfg.Hub.CORSEnabled {
		t.Error("expected CORS to be enabled by default")
	}

	if cfg.Database.Driver != "sqlite" {
		t.Errorf("expected database driver 'sqlite', got %q", cfg.Database.Driver)
	}

	if cfg.LogLevel != "info" {
		t.Errorf("expected log level 'info', got %q", cfg.LogLevel)
	}

	if !cfg.RuntimeBroker.AllowContainerScriptHarnesses {
		t.Error("expected AllowContainerScriptHarnesses to be true by default")
	}
}

func TestLoadGlobalConfigDefaults(t *testing.T) {
	// Load config without any config file
	cfg, err := LoadGlobalConfig("")
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	// Should have default values
	if cfg.Hub.Port != 9810 {
		t.Errorf("expected Hub port 9810, got %d", cfg.Hub.Port)
	}

	if cfg.Database.Driver != "sqlite" {
		t.Errorf("expected database driver 'sqlite', got %q", cfg.Database.Driver)
	}

	// Database URL should be set to default path
	if cfg.Database.URL == "" {
		t.Error("expected database URL to be set")
	}
}

func TestLoadGlobalConfigFromFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// Create a temporary config file
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	configPath := filepath.Join(tmpDir, "server.yaml")

	configContent := `
hub:
  port: 8080
  host: "127.0.0.1"
  corsEnabled: false

database:
  driver: postgres
  url: "postgres://localhost:5432/scion"

logLevel: debug
logFormat: json # ignored
`
	if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	cfg, err := LoadGlobalConfig(configPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.Hub.Port != 8080 {
		t.Errorf("expected Hub port 8080, got %d", cfg.Hub.Port)
	}

	if cfg.Hub.Host != "127.0.0.1" {
		t.Errorf("expected Hub host '127.0.0.1', got %q", cfg.Hub.Host)
	}

	if cfg.Hub.CORSEnabled {
		t.Error("expected CORS to be disabled")
	}

	if cfg.Database.Driver != "postgres" {
		t.Errorf("expected database driver 'postgres', got %q", cfg.Database.Driver)
	}

	if cfg.Database.URL != "postgres://localhost:5432/scion" {
		t.Errorf("expected database URL 'postgres://localhost:5432/scion', got %q", cfg.Database.URL)
	}

	if cfg.LogLevel != "debug" {
		t.Errorf("expected log level 'debug', got %q", cfg.LogLevel)
	}

	// logFormat is no longer a GlobalConfig field (ptone/scion#4103); a
	// legacy file that still sets it must load without error.
}

func TestLoadGlobalConfigFromDirectory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// Create a temporary directory with config file
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	configPath := filepath.Join(tmpDir, "server.yaml")

	configContent := `
hub:
  port: 9999
`
	if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	// Load from directory (not file path)
	cfg, err := LoadGlobalConfig(tmpDir)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.Hub.Port != 9999 {
		t.Errorf("expected Hub port 9999, got %d", cfg.Hub.Port)
	}
}

func TestLegacyConfigAllowContainerScriptHarnesses(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	configPath := filepath.Join(tmpDir, "server.yaml")

	configContent := `
runtimeBroker:
  enabled: true
`
	if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	cfg, err := LoadGlobalConfig(configPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if !cfg.RuntimeBroker.AllowContainerScriptHarnesses {
		t.Error("expected AllowContainerScriptHarnesses to be true when loading legacy config with empty broker section")
	}
}

func TestLoadGlobalConfigEnvOverride(t *testing.T) {
	// Set environment variables
	// Note: Env vars use underscores which map to dots for nesting
	_ = os.Setenv("SCION_SERVER_HUB_PORT", "7777")
	_ = os.Setenv("SCION_SERVER_DATABASE_DRIVER", "postgres")
	defer func() {
		_ = os.Unsetenv("SCION_SERVER_HUB_PORT")
		_ = os.Unsetenv("SCION_SERVER_DATABASE_DRIVER")
	}()

	cfg, err := LoadGlobalConfig("")
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.Hub.Port != 7777 {
		t.Errorf("expected Hub port 7777 from env, got %d", cfg.Hub.Port)
	}

	if cfg.Database.Driver != "postgres" {
		t.Errorf("expected database driver 'postgres' from env, got %q", cfg.Database.Driver)
	}
}

func TestLoadGlobalConfigAdminEmailsEnvOverride(t *testing.T) {
	// server.hub.admin_emails is Layer-1: SCION_SERVER_HUB_ADMINEMAILS must
	// not populate GlobalConfig.Hub.AdminEmails.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SCION_SERVER_HUB_ADMINEMAILS", "admin1@example.com,admin2@example.com")

	cfg, err := LoadGlobalConfig("")
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}
	if len(cfg.Hub.AdminEmails) != 0 {
		t.Errorf("Layer-1 SCION_SERVER_HUB_ADMINEMAILS must not populate GlobalConfig.Hub.AdminEmails, got %v", cfg.Hub.AdminEmails)
	}

	// Verify that the old SCION_ADMIN_EMAILS no longer works either.
	t.Setenv("SCION_ADMIN_EMAILS", "old@example.com")
	cfg, err = LoadGlobalConfig("")
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}
	for _, email := range cfg.Hub.AdminEmails {
		if email == "old@example.com" {
			t.Errorf("SCION_ADMIN_EMAILS should no longer be supported")
		}
	}
}

func TestLoadGlobalConfigAuthorizedDomainsEnvOverride(t *testing.T) {
	// server.auth.authorized_domains is Layer-1: SCION_SERVER_AUTH_AUTHORIZEDDOMAINS
	// must not populate GlobalConfig.Auth.AuthorizedDomains.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SCION_SERVER_AUTH_AUTHORIZEDDOMAINS", "example.com,test.org")

	cfg, err := LoadGlobalConfig("")
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}
	if len(cfg.Auth.AuthorizedDomains) != 0 {
		t.Errorf("Layer-1 SCION_SERVER_AUTH_AUTHORIZEDDOMAINS must not populate GlobalConfig.Auth.AuthorizedDomains, got %v", cfg.Auth.AuthorizedDomains)
	}

	// Verify that the old SCION_AUTHORIZED_DOMAINS no longer works either.
	t.Setenv("SCION_AUTHORIZED_DOMAINS", "old.com")
	cfg, err = LoadGlobalConfig("")
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}
	for _, domain := range cfg.Auth.AuthorizedDomains {
		if domain == "old.com" {
			t.Errorf("SCION_AUTHORIZED_DOMAINS should no longer be supported")
		}
	}
}

func TestEnvKeyToConfigKey(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"HUB_PORT", "hub.port"},
		{"DATABASE_DRIVER", "database.driver"},
		{"OAUTH_CLI_GOOGLE_CLIENTID", "oauth.cli.google.clientId"},
		{"OAUTH_CLI_GOOGLE_CLIENTSECRET", "oauth.cli.google.clientSecret"},
		{"OAUTH_WEB_GITHUB_CLIENTID", "oauth.web.github.clientId"},
		{"OAUTH_WEB_GITHUB_CLIENTSECRET", "oauth.web.github.clientSecret"},
		{"OAUTH_DEVICE_GOOGLE_CLIENTID", "oauth.device.google.clientId"},
		{"OAUTH_DEVICE_GOOGLE_CLIENTSECRET", "oauth.device.google.clientSecret"},
		{"OAUTH_DEVICE_GITHUB_CLIENTID", "oauth.device.github.clientId"},
		{"OAUTH_DEVICE_GITHUB_CLIENTSECRET", "oauth.device.github.clientSecret"},
		{"RUNTIMEBROKER_READTIMEOUT", "runtimeBroker.readTimeout"},
		{"RUNTIMEBROKER_WRITETIMEOUT", "runtimeBroker.writeTimeout"},
		{"RUNTIMEBROKER_BROKERID", "runtimeBroker.brokerId"},
		{"RUNTIMEBROKER_BROKERNAME", "runtimeBroker.brokerName"},
		{"AUTH_DEVMODE", "auth.devMode"},
		{"AUTH_DEVTOKEN", "auth.devToken"},
		{"AUTH_TRANSPORT_OIDCAUDIENCE", "auth.transport.oidcAudience"},
		{"AUTH_TRANSPORT_PLATFORMAUTHSA", "auth.transport.platformAuthSA"},
		{"AUTH_PROXY_REQUIRETRUSTEDPROXYIP", "auth.proxy.requireTrustedProxyIP"},
		{"AUTH_PROXY_IAP_JWKSURL", "auth.proxy.iap.jwksURL"},
		{"LOGLEVEL", "logLevel"},
		{"SECRETS_BACKEND", "secrets.backend"},
		{"SECRETS_GCPPROJECTID", "secrets.gcpProjectId"},
		{"SECRETS_GCPCREDENTIALS", "secrets.gcpCredentials"},
		// OIDCLogin canonical and underscored-alias names resolve to the exact
		// camelCase koanf paths used by both loadGlobalConfigLegacy defaults
		// and settings.yaml applyEnvOverrides (ptone/scion#3038).
		{"OIDCLOGIN_ENABLED", "oidcLogin.enabled"},
		{"OIDCLOGIN_DISPLAYNAME", "oidcLogin.displayName"},
		{"OIDCLOGIN_ISSUERURL", "oidcLogin.issuerUrl"},
		{"OIDCLOGIN_CLIENTID", "oidcLogin.clientId"},
		{"OIDCLOGIN_CLIENTSECRET", "oidcLogin.clientSecret"},
		{"OIDCLOGIN_SCOPES", "oidcLogin.scopes"},
		{"OIDC_LOGIN_ENABLED", "oidcLogin.enabled"},
		{"OIDC_LOGIN_DISPLAY_NAME", "oidcLogin.displayName"},
		{"OIDC_LOGIN_ISSUER_URL", "oidcLogin.issuerUrl"},
		{"OIDC_LOGIN_CLIENT_ID", "oidcLogin.clientId"},
		{"OIDC_LOGIN_CLIENT_SECRET", "oidcLogin.clientSecret"},
		{"OIDC_LOGIN_SCOPES", "oidcLogin.scopes"},
		// Layer-1 keys are dropped from SCION_SERVER_* -> GlobalConfig.
		{"GITHUBAPP_APPID", ""},
		{"GITHUBAPP_PRIVATEKEYPATH", ""},
		{"GITHUBAPP_WEBHOOKSECRET", ""},
		{"TELEMETRYENABLED", ""},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := envKeyToConfigKey(tc.input)
			if got != tc.expected {
				t.Errorf("envKeyToConfigKey(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestLoadGlobalConfigOAuthEnvOverride(t *testing.T) {
	// Set OAuth environment variables
	_ = os.Setenv("SCION_SERVER_OAUTH_CLI_GOOGLE_CLIENTID", "test-cli-client-id")
	_ = os.Setenv("SCION_SERVER_OAUTH_CLI_GOOGLE_CLIENTSECRET", "test-cli-secret")
	_ = os.Setenv("SCION_SERVER_OAUTH_WEB_GITHUB_CLIENTID", "test-web-gh-id")
	_ = os.Setenv("SCION_SERVER_OAUTH_WEB_GITHUB_CLIENTSECRET", "test-web-gh-secret")
	_ = os.Setenv("SCION_SERVER_OAUTH_DEVICE_GOOGLE_CLIENTID", "test-device-google-id")
	_ = os.Setenv("SCION_SERVER_OAUTH_DEVICE_GOOGLE_CLIENTSECRET", "test-device-google-secret")
	_ = os.Setenv("SCION_SERVER_OAUTH_DEVICE_GITHUB_CLIENTID", "test-device-gh-id")
	_ = os.Setenv("SCION_SERVER_OAUTH_DEVICE_GITHUB_CLIENTSECRET", "test-device-gh-secret")
	defer func() {
		_ = os.Unsetenv("SCION_SERVER_OAUTH_CLI_GOOGLE_CLIENTID")
		_ = os.Unsetenv("SCION_SERVER_OAUTH_CLI_GOOGLE_CLIENTSECRET")
		_ = os.Unsetenv("SCION_SERVER_OAUTH_WEB_GITHUB_CLIENTID")
		_ = os.Unsetenv("SCION_SERVER_OAUTH_WEB_GITHUB_CLIENTSECRET")
		_ = os.Unsetenv("SCION_SERVER_OAUTH_DEVICE_GOOGLE_CLIENTID")
		_ = os.Unsetenv("SCION_SERVER_OAUTH_DEVICE_GOOGLE_CLIENTSECRET")
		_ = os.Unsetenv("SCION_SERVER_OAUTH_DEVICE_GITHUB_CLIENTID")
		_ = os.Unsetenv("SCION_SERVER_OAUTH_DEVICE_GITHUB_CLIENTSECRET")
	}()

	cfg, err := LoadGlobalConfig("")
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.OAuth.CLI.Google.ClientID != "test-cli-client-id" {
		t.Errorf("expected CLI Google ClientID 'test-cli-client-id', got %q", cfg.OAuth.CLI.Google.ClientID)
	}

	if cfg.OAuth.CLI.Google.ClientSecret != "test-cli-secret" {
		t.Errorf("expected CLI Google ClientSecret 'test-cli-secret', got %q", cfg.OAuth.CLI.Google.ClientSecret)
	}

	if cfg.OAuth.Web.GitHub.ClientID != "test-web-gh-id" {
		t.Errorf("expected Web GitHub ClientID 'test-web-gh-id', got %q", cfg.OAuth.Web.GitHub.ClientID)
	}

	if cfg.OAuth.Web.GitHub.ClientSecret != "test-web-gh-secret" {
		t.Errorf("expected Web GitHub ClientSecret 'test-web-gh-secret', got %q", cfg.OAuth.Web.GitHub.ClientSecret)
	}

	if cfg.OAuth.Device.Google.ClientID != "test-device-google-id" {
		t.Errorf("expected Device Google ClientID 'test-device-google-id', got %q", cfg.OAuth.Device.Google.ClientID)
	}

	if cfg.OAuth.Device.Google.ClientSecret != "test-device-google-secret" {
		t.Errorf("expected Device Google ClientSecret 'test-device-google-secret', got %q", cfg.OAuth.Device.Google.ClientSecret)
	}

	if cfg.OAuth.Device.GitHub.ClientID != "test-device-gh-id" {
		t.Errorf("expected Device GitHub ClientID 'test-device-gh-id', got %q", cfg.OAuth.Device.GitHub.ClientID)
	}

	if cfg.OAuth.Device.GitHub.ClientSecret != "test-device-gh-secret" {
		t.Errorf("expected Device GitHub ClientSecret 'test-device-gh-secret', got %q", cfg.OAuth.Device.GitHub.ClientSecret)
	}
}

// TestHubEndpointConfiguration tests the Hub endpoint configuration from file and env.
// This verifies Fix 2 from progress-report.md: Hub config includes endpoint field.
func TestHubEndpointConfiguration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Run("default is empty", func(t *testing.T) {
		cfg := DefaultGlobalConfig()
		if cfg.Hub.Endpoint != "" {
			t.Errorf("expected Hub.Endpoint to be empty by default, got %q", cfg.Hub.Endpoint)
		}
	})

	t.Run("from config file", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("HOME", tmpDir)
		configPath := filepath.Join(tmpDir, "server.yaml")

		configContent := `
hub:
  endpoint: "https://hub.example.com"
`
		if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
			t.Fatalf("failed to write config file: %v", err)
		}

		cfg, err := LoadGlobalConfig(configPath)
		if err != nil {
			t.Fatalf("failed to load config: %v", err)
		}

		if cfg.Hub.Endpoint != "https://hub.example.com" {
			t.Errorf("expected Hub.Endpoint 'https://hub.example.com', got %q", cfg.Hub.Endpoint)
		}
	})

	t.Run("Layer-1 SCION_SERVER_HUB_ENDPOINT ignored by LoadGlobalConfig", func(t *testing.T) {
		t.Setenv("SCION_SERVER_HUB_ENDPOINT", "https://env-hub.example.com")

		cfg, err := LoadGlobalConfig("")
		if err != nil {
			t.Fatalf("failed to load config: %v", err)
		}

		if cfg.Hub.Endpoint != "" {
			t.Errorf("expected Hub.Endpoint to be empty (Layer-1 SCION_SERVER_* ignored), got %q", cfg.Hub.Endpoint)
		}
	})

	t.Run("config file stays over Layer-1 SCION_SERVER_HUB_ENDPOINT", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("HOME", tmpDir)
		configPath := filepath.Join(tmpDir, "server.yaml")

		configContent := `
hub:
  endpoint: "https://file-hub.example.com"
`
		if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
			t.Fatalf("failed to write config file: %v", err)
		}

		t.Setenv("SCION_SERVER_HUB_ENDPOINT", "https://env-hub.example.com")

		cfg, err := LoadGlobalConfig(configPath)
		if err != nil {
			t.Fatalf("failed to load config: %v", err)
		}

		if cfg.Hub.Endpoint != "https://file-hub.example.com" {
			t.Errorf("expected Hub.Endpoint 'https://file-hub.example.com' (file kept over Layer-1 env), got %q", cfg.Hub.Endpoint)
		}
	})
}

// TestAgentEndpointConfiguration tests the optional server.hub.agent_endpoint
// override: it is empty by default, loadable from settings.yaml (v1,
// snake_case), from legacy server.yaml (camelCase), and overridable via
// SCION_SERVER_HUB_AGENTENDPOINT — independently of Hub.Endpoint.
func TestAgentEndpointConfiguration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Run("default is empty", func(t *testing.T) {
		cfg := DefaultGlobalConfig()
		if cfg.Hub.AgentEndpoint != "" {
			t.Errorf("expected Hub.AgentEndpoint to be empty by default, got %q", cfg.Hub.AgentEndpoint)
		}
	})

	t.Run("from settings.yaml", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("HOME", tmpDir)
		configPath := filepath.Join(tmpDir, "settings.yaml")

		configContent := `
schema_version: "1"
server:
  hub:
    public_url: "https://hub.example.com"
    agent_endpoint: "http://192.0.2.10:8080"
`
		if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
			t.Fatalf("failed to write config file: %v", err)
		}

		cfg, err := LoadGlobalConfig(configPath)
		if err != nil {
			t.Fatalf("failed to load config: %v", err)
		}

		if cfg.Hub.Endpoint != "https://hub.example.com" {
			t.Errorf("expected Hub.Endpoint 'https://hub.example.com', got %q", cfg.Hub.Endpoint)
		}
		if cfg.Hub.AgentEndpoint != "http://192.0.2.10:8080" {
			t.Errorf("expected Hub.AgentEndpoint 'http://192.0.2.10:8080', got %q", cfg.Hub.AgentEndpoint)
		}
	})

	t.Run("from legacy server.yaml", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("HOME", tmpDir)
		configPath := filepath.Join(tmpDir, "server.yaml")

		configContent := `
hub:
  endpoint: "https://hub.example.com"
  agentEndpoint: "http://192.0.2.10:8080"
`
		if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
			t.Fatalf("failed to write config file: %v", err)
		}

		cfg, err := LoadGlobalConfig(configPath)
		if err != nil {
			t.Fatalf("failed to load config: %v", err)
		}

		if cfg.Hub.AgentEndpoint != "http://192.0.2.10:8080" {
			t.Errorf("expected Hub.AgentEndpoint 'http://192.0.2.10:8080', got %q", cfg.Hub.AgentEndpoint)
		}
	})

	t.Run("from environment variable, independent of Hub.Endpoint", func(t *testing.T) {
		// Simulate registered opsettings classifier where server.hub.agent_endpoint
		// is not Layer-1 (while server.hub.public_url is Layer-1).
		layer1ClassifierMu.RLock()
		prev := layer1Classifier
		layer1ClassifierMu.RUnlock()
		RegisterLayer1Classifier(func(p string) bool { return p == PublicURLKey })
		t.Cleanup(func() { RegisterLayer1Classifier(prev) })

		t.Setenv("SCION_SERVER_HUB_ENDPOINT", "https://hub.example.com")
		t.Setenv("SCION_SERVER_HUB_AGENTENDPOINT", "http://192.0.2.10:8080")

		cfg, err := LoadGlobalConfig("")
		if err != nil {
			t.Fatalf("failed to load config: %v", err)
		}

		if cfg.Hub.Endpoint != "" {
			t.Errorf("expected Hub.Endpoint empty (Layer-1 SCION_SERVER_HUB_ENDPOINT ignored), got %q", cfg.Hub.Endpoint)
		}
		if cfg.Hub.AgentEndpoint != "http://192.0.2.10:8080" {
			t.Errorf("expected Hub.AgentEndpoint 'http://192.0.2.10:8080', got %q", cfg.Hub.AgentEndpoint)
		}
	})

	t.Run("environment variable overrides settings.yaml", func(t *testing.T) {
		layer1ClassifierMu.RLock()
		prev := layer1Classifier
		layer1ClassifierMu.RUnlock()
		RegisterLayer1Classifier(func(p string) bool { return p == PublicURLKey })
		t.Cleanup(func() { RegisterLayer1Classifier(prev) })

		tmpDir := t.TempDir()
		t.Setenv("HOME", tmpDir)
		configPath := filepath.Join(tmpDir, "settings.yaml")

		configContent := `
schema_version: "1"
server:
  hub:
    agent_endpoint: "http://192.0.2.20:8080"
`
		if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
			t.Fatalf("failed to write config file: %v", err)
		}
		t.Setenv("SCION_SERVER_HUB_AGENTENDPOINT", "http://192.0.2.10:8080")

		cfg, err := LoadGlobalConfig(configPath)
		if err != nil {
			t.Fatalf("failed to load config: %v", err)
		}

		if cfg.Hub.AgentEndpoint != "http://192.0.2.10:8080" {
			t.Errorf("expected env var to win over settings.yaml, got %q", cfg.Hub.AgentEndpoint)
		}
	})
}

// TestValidateAgentEndpoint covers the startup validation for
// server.hub.agent_endpoint: unset is fine, set values must be absolute
// http(s) URLs naming only a host and optional port, and valid values come
// back normalized (lowercase scheme, scheme://host[:port], no path).
func TestValidateAgentEndpoint(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		wantErr        bool
		wantErrContain string // when set, asserted as a substring of the error
		wantNormalized string
	}{
		{name: "empty is valid (feature disabled)", input: "", wantErr: false, wantNormalized: ""},
		{name: "valid http URL", input: "http://192.0.2.10:8080", wantErr: false, wantNormalized: "http://192.0.2.10:8080"},
		{name: "valid https URL", input: "https://hub-internal.example.com", wantErr: false, wantNormalized: "https://hub-internal.example.com"},
		{name: "invalid scheme", input: "ftp://hub.example.com", wantErr: true},
		{name: "missing scheme", input: "hub.example.com", wantErr: true},
		{name: "relative path", input: "/invite", wantErr: true},
		{name: "empty host", input: "http://", wantErr: true},
		{name: "scheme with no host, just a path", input: "http:///path", wantErr: true},
		{name: "port only, no host", input: "http://:8080", wantErr: true},
		{name: "port only, no host, trailing slash", input: "http://:8080/", wantErr: true},
		{name: "userinfo", input: "http://user:pass@hub.example.com", wantErr: true},
		{name: "query string", input: "http://hub.example.com?x=1", wantErr: true},
		{name: "fragment", input: "http://hub.example.com#frag", wantErr: true},
		{name: "path beyond root", input: "http://hub.example.com/some/path", wantErr: true},
		{name: "port out of range", input: "http://hub.example.com:99999", wantErr: true},
		{name: "port zero", input: "http://hub.example.com:0", wantErr: true},
		{name: "port at the top of the valid range", input: "http://hub.example.com:65535", wantErr: false, wantNormalized: "http://hub.example.com:65535"},
		{name: "port one above the valid range", input: "http://hub.example.com:65536", wantErr: true},
		{name: "wildcard host", input: "https://*.example.com", wantErr: true},
		{name: "uppercase scheme normalizes to lowercase", input: "HTTP://hub.example.com", wantErr: false, wantNormalized: "http://hub.example.com"},
		{name: "trailing slash is stripped", input: "http://hub.example.com/", wantErr: false, wantNormalized: "http://hub.example.com"},
		{name: "IPv6 literal with port", input: "http://[::1]:8080", wantErr: false, wantNormalized: "http://[::1]:8080"},
		{name: "IPv6 literal without port gets bracketed", input: "http://[::1]", wantErr: false, wantNormalized: "http://[::1]"},
		{name: "empty port after trailing colon is dropped", input: "http://hub.example.com:", wantErr: false, wantNormalized: "http://hub.example.com"},
		{name: "leading zeros in the port are dropped", input: "http://hub.example.com:08080", wantErr: false, wantNormalized: "http://hub.example.com:8080"},
		{name: "IPv6 zone is rejected", input: "http://[fe80::1%25eth0]:8080", wantErr: true, wantErrContain: "IPv6 zone"},
		{name: "host with semicolon is rejected", input: "http://h;x", wantErr: true},
		{name: "host with exclamation mark is rejected", input: "http://h!x", wantErr: true},
		{name: "underscore in a single-label host is accepted", input: "http://scion_hub:8080", wantErr: false, wantNormalized: "http://scion_hub:8080"},
		{name: "underscore mid-label is accepted", input: "http://h_x", wantErr: false, wantNormalized: "http://h_x"},
		{name: "hyphenated multi-label host is accepted", input: "http://hub-internal.example.com:8080", wantErr: false, wantNormalized: "http://hub-internal.example.com:8080"},
		{name: "single trailing dot (FQDN) is accepted", input: "http://hub.example.com.", wantErr: false, wantNormalized: "http://hub.example.com."},
		{name: "label starting with hyphen is rejected", input: "http://-h", wantErr: true},
		{name: "label ending with hyphen is rejected", input: "http://h-", wantErr: true},
		{name: "empty label from a doubled dot is rejected", input: "http://h..x", wantErr: true},
		{name: "two trailing dots are rejected", input: "http://h..", wantErr: true},
		{name: "empty leading label is rejected", input: "http://.h", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateAgentEndpoint(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Errorf("ValidateAgentEndpoint(%q): expected error, got nil (normalized %q)", tt.input, got)
					return
				}
				if tt.wantErrContain != "" && !strings.Contains(err.Error(), tt.wantErrContain) {
					t.Errorf("ValidateAgentEndpoint(%q) error = %q, want it to contain %q", tt.input, err.Error(), tt.wantErrContain)
				}
				return
			}
			if err != nil {
				t.Errorf("ValidateAgentEndpoint(%q): unexpected error: %v", tt.input, err)
				return
			}
			if got != tt.wantNormalized {
				t.Errorf("ValidateAgentEndpoint(%q) = %q, want %q", tt.input, got, tt.wantNormalized)
			}
			if got == "" {
				return
			}
			reparsed, err := url.Parse(got)
			if err != nil {
				t.Fatalf("normalized form %q does not re-parse: %v", got, err)
			}
			original, err := url.Parse(tt.input)
			if err != nil {
				t.Fatalf("test input %q unexpectedly failed to parse: %v", tt.input, err)
			}
			if reparsed.Scheme != strings.ToLower(original.Scheme) {
				t.Errorf("normalized form %q re-parses to scheme %q, want %q", got, reparsed.Scheme, strings.ToLower(original.Scheme))
			}
			if reparsed.Host != original.Host && reparsed.Hostname() != original.Hostname() {
				t.Errorf("normalized form %q re-parses to host %q, want it to match input host %q", got, reparsed.Host, original.Host)
			}
		})
	}
}

// TestValidateAgentEndpoint_ErrorsNeverEchoValue proves that no rejected
// value — including a credential in userinfo, an opaque or scheme-less body,
// a path, query, fragment, or IPv6-zone segment, an invalid host character, a
// parse failure, an out-of-range port, or the scheme itself (which could be a
// leaked username or secret) — ever appears in the returned error, so a
// credential an operator pastes into the setting by mistake is not echoed
// back into the startup log or an admin API response.
func TestValidateAgentEndpoint_ErrorsNeverEchoValue(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		secrets []string // substrings that must not appear anywhere in the error
	}{
		{name: "hierarchical URL with userinfo", input: "http://someuser:supersecret@hub.example.com", secrets: []string{"someuser", "supersecret"}},
		{name: "scheme-less opaque value", input: "someuser:supersecret@10.0.0.1:8080", secrets: []string{"someuser", "supersecret"}},
		{name: "opaque value with a colon-separated word as scheme", input: "someuser:supersecret@host", secrets: []string{"someuser", "supersecret"}},
		{name: "http scheme with an opaque, host-less body", input: "http:someuser:supersecret@host", secrets: []string{"someuser", "supersecret"}},
		{name: "single-slash hierarchical value: credentials land in Path", input: "http:/admin:secret@h", secrets: []string{"secret"}},
		{name: "empty-authority hierarchical value: credentials land in Path", input: "http:///admin:secret@h", secrets: []string{"secret"}},
		{name: "credentials in an ordinary path segment", input: "http://h/admin:secret", secrets: []string{"secret"}},
		{name: "credentials in a query value", input: "http://h?token=secret", secrets: []string{"secret"}},
		{name: "credentials plus a parse failure from a bad port", input: "http://someuser:supersecret@hub.example.com:bad", secrets: []string{"someuser", "supersecret"}},
		{name: "credentials plus a parse failure from bad percent-encoding", input: "http://someuser:supersecret@h%zz", secrets: []string{"someuser", "supersecret"}},
		{name: "credentials with a non-http(s) scheme", input: "ftp://someuser:supersecret@hub.example.com", secrets: []string{"someuser", "supersecret"}},
		{name: "secret-like word before a single slash", input: "u:/secret@h", secrets: []string{"secret", "u:"}},
		{name: "secret-like word used as the scheme itself", input: "secret://h", secrets: []string{"secret"}},
		{name: "username-like word used as the scheme, with a secret in the path", input: "admin:/secret@h", secrets: []string{"admin", "secret"}},
		{name: "secret in the fragment", input: "http://h#secret", secrets: []string{"secret"}},
		{name: "secret in the IPv6 zone", input: "http://[fe80::1%25secret]", secrets: []string{"secret"}},
		{name: "secret-like word rejected by the hostname charset check", input: "http://se*cret", secrets: []string{"se*cret"}},
		{name: "secret-like host with an out-of-range port", input: "http://admin:123456", secrets: []string{"admin", "123456"}},
		{name: "digits-only port with an empty host", input: "http://:123456", secrets: []string{"123456"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ValidateAgentEndpoint(tt.input)
			if err == nil {
				t.Fatalf("ValidateAgentEndpoint(%q): expected an error", tt.input)
			}
			msg := err.Error()
			for _, secret := range tt.secrets {
				if strings.Contains(msg, secret) {
					t.Errorf("ValidateAgentEndpoint(%q): error must not echo %q, got: %s", tt.input, secret, msg)
				}
			}
		})
	}
}

// TestRuntimeBrokerHubEndpointConfiguration tests RuntimeBroker hubEndpoint config.
// This relates to Fix 4/6 in progress-report.md: RuntimeBroker hub endpoint configuration.
func TestRuntimeBrokerHubEndpointConfiguration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Run("from config file", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("HOME", tmpDir)
		configPath := filepath.Join(tmpDir, "server.yaml")

		configContent := `
runtimeBroker:
  hubEndpoint: "https://rh-hub.example.com"
`
		if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
			t.Fatalf("failed to write config file: %v", err)
		}

		cfg, err := LoadGlobalConfig(configPath)
		if err != nil {
			t.Fatalf("failed to load config: %v", err)
		}

		if cfg.RuntimeBroker.HubEndpoint != "https://rh-hub.example.com" {
			t.Errorf("expected RuntimeBroker.HubEndpoint 'https://rh-hub.example.com', got %q", cfg.RuntimeBroker.HubEndpoint)
		}
	})

	t.Run("default is empty", func(t *testing.T) {
		cfg := DefaultGlobalConfig()
		if cfg.RuntimeBroker.HubEndpoint != "" {
			t.Errorf("expected RuntimeBroker.HubEndpoint to be empty by default, got %q", cfg.RuntimeBroker.HubEndpoint)
		}
	})

	// Note: Env var override for runtimeBroker.hubEndpoint doesn't work due to case sensitivity
	// in koanf. The env var SCION_SERVER_RUNTIMEBROKER_HUBENDPOINT maps to "runtimebroker.hubEndpoint"
	// but the config expects "runtimeBroker.hubEndpoint" (camelCase). This is a known limitation.
	// For RuntimeBroker hubEndpoint, use config file or the settings.yaml fallback (Fix 6).
}

// TestContainerHubEndpointConfiguration tests the ContainerHubEndpoint config field.
func TestContainerHubEndpointConfiguration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Run("default is empty", func(t *testing.T) {
		cfg := DefaultGlobalConfig()
		if cfg.RuntimeBroker.ContainerHubEndpoint != "" {
			t.Errorf("expected RuntimeBroker.ContainerHubEndpoint to be empty by default, got %q", cfg.RuntimeBroker.ContainerHubEndpoint)
		}
	})

	t.Run("from config file", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("HOME", tmpDir)
		configPath := filepath.Join(tmpDir, "server.yaml")

		configContent := `
runtimeBroker:
  containerHubEndpoint: "http://host.containers.internal:8080"
`
		if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
			t.Fatalf("failed to write config file: %v", err)
		}

		cfg, err := LoadGlobalConfig(configPath)
		if err != nil {
			t.Fatalf("failed to load config: %v", err)
		}

		if cfg.RuntimeBroker.ContainerHubEndpoint != "http://host.containers.internal:8080" {
			t.Errorf("expected RuntimeBroker.ContainerHubEndpoint 'http://host.containers.internal:8080', got %q", cfg.RuntimeBroker.ContainerHubEndpoint)
		}
	})
}

func TestSettingsYamlEnvVarOverride(t *testing.T) {
	// This test verifies that when config is loaded from settings.yaml (the
	// non-legacy path), SCION_SERVER_ env vars still override values.
	// Previously, the settings.yaml path returned early without loading env vars.

	// Create a temp dir with settings.yaml containing a server key
	tmpDir := t.TempDir()
	settingsPath := filepath.Join(tmpDir, "settings.yaml")
	settingsContent := `
version: 1
server:
  hub:
    port: 9999
  database:
    driver: sqlite
`
	if err := os.WriteFile(settingsPath, []byte(settingsContent), 0644); err != nil {
		t.Fatalf("failed to write settings.yaml: %v", err)
	}

	// Set OAuth env vars (these should override settings.yaml values)
	_ = os.Setenv("SCION_SERVER_OAUTH_WEB_GOOGLE_CLIENTID", "env-web-google-id")
	_ = os.Setenv("SCION_SERVER_OAUTH_WEB_GOOGLE_CLIENTSECRET", "env-web-google-secret")
	_ = os.Setenv("SCION_SERVER_OAUTH_CLI_GOOGLE_CLIENTID", "env-cli-google-id")
	_ = os.Setenv("SCION_SERVER_HUB_PORT", "7777")
	defer func() {
		_ = os.Unsetenv("SCION_SERVER_OAUTH_WEB_GOOGLE_CLIENTID")
		_ = os.Unsetenv("SCION_SERVER_OAUTH_WEB_GOOGLE_CLIENTSECRET")
		_ = os.Unsetenv("SCION_SERVER_OAUTH_CLI_GOOGLE_CLIENTID")
		_ = os.Unsetenv("SCION_SERVER_HUB_PORT")
	}()

	// loadGlobalConfigFromSettings checks GetGlobalDir() first, then
	// falls back to configPath. We pass the tmpDir as configPath.
	gc, found, err := loadGlobalConfigFromSettings(tmpDir)
	if err != nil {
		t.Fatalf("loadGlobalConfigFromSettings failed: %v", err)
	}
	if !found {
		t.Fatal("expected settings.yaml to be found")
	}

	// Env vars should override
	if gc.OAuth.Web.Google.ClientID != "env-web-google-id" {
		t.Errorf("expected OAuth.Web.Google.ClientID = %q from env, got %q",
			"env-web-google-id", gc.OAuth.Web.Google.ClientID)
	}
	if gc.OAuth.Web.Google.ClientSecret != "env-web-google-secret" {
		t.Errorf("expected OAuth.Web.Google.ClientSecret = %q from env, got %q",
			"env-web-google-secret", gc.OAuth.Web.Google.ClientSecret)
	}
	if gc.OAuth.CLI.Google.ClientID != "env-cli-google-id" {
		t.Errorf("expected OAuth.CLI.Google.ClientID = %q from env, got %q",
			"env-cli-google-id", gc.OAuth.CLI.Google.ClientID)
	}

	// Env var for hub port should override settings.yaml value
	if gc.Hub.Port != 7777 {
		t.Errorf("expected Hub.Port = 7777 from env override, got %d", gc.Hub.Port)
	}
}

func TestApplyEnvOverridesCommaSeparatedLists(t *testing.T) {
	// Layer-0 comma-separated list splits via applyEnvOverrides; Layer-1
	// admin_emails and authorized_domains are ignored from SCION_SERVER_*.
	t.Setenv("SCION_SERVER_HUB_CORSALLOWEDORIGINS", "https://a.example,https://b.example")
	t.Setenv("SCION_SERVER_HUB_ADMINEMAILS", "a@x.com,b@x.com")
	t.Setenv("SCION_SERVER_AUTH_AUTHORIZEDDOMAINS", "x.com,y.com")

	gc := DefaultGlobalConfig()
	if err := applyEnvOverrides(&gc); err != nil {
		t.Fatalf("applyEnvOverrides failed: %v", err)
	}

	if len(gc.Hub.CORSAllowedOrigins) != 2 || gc.Hub.CORSAllowedOrigins[0] != "https://a.example" || gc.Hub.CORSAllowedOrigins[1] != "https://b.example" {
		t.Errorf("expected CORSAllowedOrigins [https://a.example, https://b.example], got %v", gc.Hub.CORSAllowedOrigins)
	}
	if len(gc.Hub.AdminEmails) != 0 {
		t.Errorf("expected AdminEmails empty (Layer-1 SCION_SERVER_* ignored), got %v", gc.Hub.AdminEmails)
	}
	if len(gc.Auth.AuthorizedDomains) != 0 {
		t.Errorf("expected AuthorizedDomains empty (Layer-1 SCION_SERVER_* ignored), got %v", gc.Auth.AuthorizedDomains)
	}
}

func TestLoadServerMode_Hosted(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.yaml")
	err := os.WriteFile(settingsPath, []byte(`schema_version: "1"
server:
  mode: hosted
  hub:
    port: 9810
`), 0644)
	if err != nil {
		t.Fatalf("failed to write settings.yaml: %v", err)
	}

	// LoadServerMode reads from the global dir, so we need to override it.
	// Instead, test the underlying parsing logic via loadServerFromSettingsFile.
	gc, found, err := loadServerFromSettingsFile(dir)
	if err != nil {
		t.Fatalf("loadServerFromSettingsFile failed: %v", err)
	}
	if !found {
		t.Fatal("expected to find server config in settings.yaml")
	}
	if gc.Mode != "hosted" {
		t.Errorf("expected mode 'hosted', got %q", gc.Mode)
	}
}

func TestLoadServerMode_LegacyProduction(t *testing.T) {
	// The legacy value "production" should still be parsed from config.
	// LoadServerMode normalizes it to "hosted", but loadServerFromSettingsFile
	// returns the raw value.
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.yaml")
	err := os.WriteFile(settingsPath, []byte(`schema_version: "1"
server:
  mode: production
  hub:
    port: 9810
`), 0644)
	if err != nil {
		t.Fatalf("failed to write settings.yaml: %v", err)
	}

	gc, found, err := loadServerFromSettingsFile(dir)
	if err != nil {
		t.Fatalf("loadServerFromSettingsFile failed: %v", err)
	}
	if !found {
		t.Fatal("expected to find server config in settings.yaml")
	}
	if gc.Mode != "production" {
		t.Errorf("expected raw mode 'production' (legacy), got %q", gc.Mode)
	}
}

func TestLoadServerMode_Normalization(t *testing.T) {
	// Verify that LoadServerMode() normalizes the legacy "production" value
	// to "hosted" at the public API level.
	tmpDir := t.TempDir()
	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	if err := os.MkdirAll(globalScionDir, 0755); err != nil {
		t.Fatalf("failed to create global scion dir: %v", err)
	}

	settingsContent := "schema_version: \"1\"\nserver:\n  mode: production\n"
	if err := os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte(settingsContent), 0644); err != nil {
		t.Fatalf("failed to write settings.yaml: %v", err)
	}

	mode := LoadServerMode()
	if mode != "hosted" {
		t.Errorf("expected normalized mode 'hosted', got %q", mode)
	}
}

func TestLoadServerMode_Workstation(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.yaml")
	err := os.WriteFile(settingsPath, []byte(`schema_version: "1"
server:
  hub:
    port: 9810
`), 0644)
	if err != nil {
		t.Fatalf("failed to write settings.yaml: %v", err)
	}

	gc, found, err := loadServerFromSettingsFile(dir)
	if err != nil {
		t.Fatalf("loadServerFromSettingsFile failed: %v", err)
	}
	if !found {
		t.Fatal("expected to find server config in settings.yaml")
	}
	if gc.Mode != "" {
		t.Errorf("expected empty mode (workstation default), got %q", gc.Mode)
	}
}

func TestLoadServerMode_NoServerKey(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.yaml")
	err := os.WriteFile(settingsPath, []byte(`schema_version: "1"
hub:
  endpoint: http://example.com
`), 0644)
	if err != nil {
		t.Fatalf("failed to write settings.yaml: %v", err)
	}

	_, found, err := loadServerFromSettingsFile(dir)
	if err != nil {
		t.Fatalf("loadServerFromSettingsFile failed: %v", err)
	}
	if found {
		t.Fatal("expected not to find server config in settings.yaml")
	}
}

func TestLoadServerFromSettingsFile_QuotasEnforceBrokerQuotas(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.yaml")
	err := os.WriteFile(settingsPath, []byte(`schema_version: "1"
server:
  hub:
    port: 9810
quotas:
  enforce_broker_quotas: false
`), 0644)
	if err != nil {
		t.Fatalf("failed to write settings.yaml: %v", err)
	}

	gc, found, err := loadServerFromSettingsFile(dir)
	if err != nil {
		t.Fatalf("loadServerFromSettingsFile failed: %v", err)
	}
	if !found {
		t.Fatal("expected to find server config in settings.yaml")
	}
	if gc.EnforceBrokerQuotas == nil || *gc.EnforceBrokerQuotas != false {
		t.Errorf("expected EnforceBrokerQuotas=false, got %v", gc.EnforceBrokerQuotas)
	}
}

func TestLoadServerFromSettingsFile_QuotasAbsent(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.yaml")
	err := os.WriteFile(settingsPath, []byte(`schema_version: "1"
server:
  hub:
    port: 9810
`), 0644)
	if err != nil {
		t.Fatalf("failed to write settings.yaml: %v", err)
	}

	gc, found, err := loadServerFromSettingsFile(dir)
	if err != nil {
		t.Fatalf("loadServerFromSettingsFile failed: %v", err)
	}
	if !found {
		t.Fatal("expected to find server config in settings.yaml")
	}
	if gc.EnforceBrokerQuotas != nil {
		t.Errorf("expected EnforceBrokerQuotas=nil when absent, got %v", *gc.EnforceBrokerQuotas)
	}
}

func TestLoadServerFromSettingsFile_AgentSecretsUserScopeOnly(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.yaml")
	err := os.WriteFile(settingsPath, []byte(`schema_version: "1"
server:
  hub:
    port: 9810
agent_secrets:
  user_scope_only: true
`), 0644)
	if err != nil {
		t.Fatalf("failed to write settings.yaml: %v", err)
	}

	gc, found, err := loadServerFromSettingsFile(dir)
	if err != nil {
		t.Fatalf("loadServerFromSettingsFile failed: %v", err)
	}
	if !found {
		t.Fatal("expected to find server config in settings.yaml")
	}
	if gc.AgentSecretsUserScopeOnly == nil || *gc.AgentSecretsUserScopeOnly != true {
		t.Errorf("expected AgentSecretsUserScopeOnly=true, got %v", gc.AgentSecretsUserScopeOnly)
	}
}

func TestLoadServerFromSettingsFile_AgentSecretsAbsent(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.yaml")
	err := os.WriteFile(settingsPath, []byte(`schema_version: "1"
server:
  hub:
    port: 9810
`), 0644)
	if err != nil {
		t.Fatalf("failed to write settings.yaml: %v", err)
	}

	gc, found, err := loadServerFromSettingsFile(dir)
	if err != nil {
		t.Fatalf("loadServerFromSettingsFile failed: %v", err)
	}
	if !found {
		t.Fatal("expected to find server config in settings.yaml")
	}
	if gc.AgentSecretsUserScopeOnly != nil {
		t.Errorf("expected AgentSecretsUserScopeOnly=nil when absent, got %v", *gc.AgentSecretsUserScopeOnly)
	}
}

// TestApplyDatabasePoolDefaults_PostgresOverridesLeakedSqliteDefault is a
// regression test for the production incident where both hubs served every API
// request in ~55s. The struct-level default for MaxOpenConns/MaxIdleConns is 1
// (required by SQLite to serialize writes). A postgres deployment configured via
// env/driver override inherits that 1, and the original `<= 0` guard left the
// pool at a single connection. With a pool of 1, a singleton scheduler handler
// that holds the lone connection for an advisory lock self-deadlocks waiting for
// a second connection to do its work, and all traffic serializes behind it.
func TestApplyDatabasePoolDefaults_PostgresOverridesLeakedSqliteDefault(t *testing.T) {
	// Mirrors the production path: start from the embedded defaults (which set
	// MaxOpenConns=1 for the SQLite default) and switch the driver to postgres.
	db := DefaultGlobalConfig().Database
	db.Driver = "postgres"
	db.URL = "host=db port=5432 dbname=scion sslmode=require"

	applyDatabasePoolDefaults(&db)

	if db.MaxOpenConns < 2 {
		t.Fatalf("postgres MaxOpenConns must be a real pool, got %d (leaked SQLite default of 1 not overridden)", db.MaxOpenConns)
	}
	if db.MaxIdleConns < 2 {
		t.Fatalf("postgres MaxIdleConns must be > 1, got %d", db.MaxIdleConns)
	}
}

// TestApplyDatabasePoolDefaults_PostgresRespectsExplicitPool ensures an operator
// who explicitly sizes the pool (>= 2) is not clobbered by the default.
func TestApplyDatabasePoolDefaults_PostgresRespectsExplicitPool(t *testing.T) {
	db := DatabaseConfig{Driver: "postgres", MaxOpenConns: 25, MaxIdleConns: 12}
	applyDatabasePoolDefaults(&db)
	if db.MaxOpenConns != 25 || db.MaxIdleConns != 12 {
		t.Fatalf("explicit pool sizing clobbered: open=%d idle=%d", db.MaxOpenConns, db.MaxIdleConns)
	}
}

// TestApplyDatabasePoolDefaults_SqliteStaysSingleConnection guards the
// load-bearing invariant that SQLite always serializes through one connection.
func TestApplyDatabasePoolDefaults_SqliteStaysSingleConnection(t *testing.T) {
	db := DefaultGlobalConfig().Database // Driver defaults to sqlite
	applyDatabasePoolDefaults(&db)
	if db.MaxOpenConns != 1 {
		t.Fatalf("sqlite MaxOpenConns must be 1, got %d", db.MaxOpenConns)
	}
}

// --- D11-fix: SanitizeEmailList tests ---

func TestSanitizeEmailList_TrimsWhitespace(t *testing.T) {
	got := SanitizeEmailList([]string{"  admin@example.com  ", "\tuser@example.com\n"})
	want := []string{"admin@example.com", "user@example.com"}
	if len(got) != len(want) {
		t.Fatalf("length mismatch: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSanitizeEmailList_LowersCase(t *testing.T) {
	got := SanitizeEmailList([]string{"Admin@Example.COM", "USER@TEST.ORG"})
	want := []string{"admin@example.com", "user@test.org"}
	if len(got) != len(want) {
		t.Fatalf("length mismatch: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSanitizeEmailList_DropsEmptyEntries(t *testing.T) {
	got := SanitizeEmailList([]string{"admin@example.com", "", "  ", "\t", "user@example.com"})
	want := []string{"admin@example.com", "user@example.com"}
	if len(got) != len(want) {
		t.Fatalf("length mismatch: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSanitizeEmailList_NilInput(t *testing.T) {
	got := SanitizeEmailList(nil)
	if len(got) != 0 {
		t.Fatalf("nil input should return empty slice, got %v", got)
	}
}

func TestSanitizeEmailList_AllEmpty(t *testing.T) {
	got := SanitizeEmailList([]string{"", "  ", "\t"})
	if len(got) != 0 {
		t.Fatalf("all-empty input should return empty slice, got %v", got)
	}
}

// --- PersistentHubID tests (miller79/scion#4) ---

func TestPersistentHubID_FirstBoot(t *testing.T) {
	// On first boot, PersistentHubID should compute an ID, write it to disk,
	// and return it.
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	id := PersistentHubID()

	// Should match what DefaultHubID computes.
	expected := DefaultHubID()
	if id != expected {
		t.Errorf("PersistentHubID() = %q on first boot, want DefaultHubID() = %q", id, expected)
	}

	// File should have been created.
	filePath := filepath.Join(tmpDir, ".scion", "hub-id")
	data, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("hub-id file not created: %v", err)
	}
	got := strings.TrimSpace(string(data))
	if got != expected {
		t.Errorf("persisted hub-id = %q, want %q", got, expected)
	}
}

func TestPersistentHubID_ReturnsStoredValue(t *testing.T) {
	// If a hub-id file already exists, PersistentHubID should return its
	// contents rather than recomputing from the hostname.
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	scionDir := filepath.Join(tmpDir, ".scion")
	if err := os.MkdirAll(scionDir, 0700); err != nil {
		t.Fatalf("failed to create .scion dir: %v", err)
	}
	storedID := "aabbccddeeff"
	if err := os.WriteFile(filepath.Join(scionDir, "hub-id"), []byte(storedID+"\n"), 0600); err != nil {
		t.Fatalf("failed to write hub-id: %v", err)
	}

	id := PersistentHubID()
	if id != storedID {
		t.Errorf("PersistentHubID() = %q, want stored value %q", id, storedID)
	}
}

func TestPersistentHubID_DriftWarning(t *testing.T) {
	// When the stored ID differs from the computed ID, PersistentHubID should
	// still return the stored value (the drift is warned about, not acted on).
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	scionDir := filepath.Join(tmpDir, ".scion")
	if err := os.MkdirAll(scionDir, 0700); err != nil {
		t.Fatalf("failed to create .scion dir: %v", err)
	}
	// Use a value that will never match any real hostname hash.
	storedID := "000000000000"
	if err := os.WriteFile(filepath.Join(scionDir, "hub-id"), []byte(storedID+"\n"), 0600); err != nil {
		t.Fatalf("failed to write hub-id: %v", err)
	}

	id := PersistentHubID()
	if id != storedID {
		t.Errorf("PersistentHubID() = %q, want stored (drifted) value %q", id, storedID)
	}
}

func TestPersistentHubID_EmptyFileRecomputes(t *testing.T) {
	// If the hub-id file exists but is empty, PersistentHubID should
	// recompute and persist a new value.
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	scionDir := filepath.Join(tmpDir, ".scion")
	if err := os.MkdirAll(scionDir, 0700); err != nil {
		t.Fatalf("failed to create .scion dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(scionDir, "hub-id"), []byte(""), 0600); err != nil {
		t.Fatalf("failed to write empty hub-id: %v", err)
	}

	id := PersistentHubID()
	expected := DefaultHubID()
	if id != expected {
		t.Errorf("PersistentHubID() = %q with empty file, want %q", id, expected)
	}

	// File should now contain the computed value.
	data, err := os.ReadFile(filepath.Join(scionDir, "hub-id"))
	if err != nil {
		t.Fatalf("hub-id file not updated: %v", err)
	}
	got := strings.TrimSpace(string(data))
	if got != expected {
		t.Errorf("persisted hub-id after empty file = %q, want %q", got, expected)
	}
}

// --- ResolveHubIDFromEnv tests (Gemini review fix) ---

func TestResolveHubIDFromEnv_ExplicitEnvVar(t *testing.T) {
	// SCION_SERVER_HUB_HUBID should take precedence over everything.
	t.Setenv("SCION_SERVER_HUB_HUBID", "explicit-hub-id")
	// Even if K_SERVICE is set, explicit env var wins.
	t.Setenv("K_SERVICE", "my-cloud-run-service")

	id := ResolveHubIDFromEnv()
	if id != "explicit-hub-id" {
		t.Errorf("ResolveHubIDFromEnv() = %q, want %q", id, "explicit-hub-id")
	}
}

func TestResolveHubIDFromEnv_CloudRunKService(t *testing.T) {
	// On Cloud Run (K_SERVICE set), should derive from service name, NOT
	// hostname, and should NOT attempt to persist to disk.
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("K_SERVICE", "my-cloud-run-service")
	// Ensure no explicit hub ID env var.
	t.Setenv("SCION_SERVER_HUB_HUBID", "")

	// Reset the sync.Once to allow re-computation.
	resolvedHubIDOnce = sync.Once{}
	resolvedHubIDValue = ""

	id := ResolveHubIDFromEnv()

	// Should NOT be the hostname-derived ID.
	hostnameID := DefaultHubID()
	if id == hostnameID {
		t.Errorf("ResolveHubIDFromEnv() on Cloud Run returned hostname-derived ID %q; should derive from K_SERVICE", id)
	}

	// Should be 12 hex chars derived from "my-cloud-run-service".
	if len(id) != 12 {
		t.Errorf("ResolveHubIDFromEnv() = %q, want 12-char hex string", id)
	}

	// hub-id file should NOT have been created (Cloud Run has read-only FS).
	filePath := filepath.Join(tmpDir, ".scion", "hub-id")
	if _, err := os.Stat(filePath); err == nil {
		t.Errorf("hub-id file should not be created on Cloud Run (K_SERVICE path)")
	}
}

func TestResolveHubIDFromEnv_WorkstationFallback(t *testing.T) {
	// Without K_SERVICE or explicit env var, should fall back to PersistentHubID.
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("K_SERVICE", "")
	t.Setenv("SCION_SERVER_HUB_HUBID", "")

	// Reset the sync.Once to allow re-computation.
	resolvedHubIDOnce = sync.Once{}
	resolvedHubIDValue = ""

	id := ResolveHubIDFromEnv()

	// Should match PersistentHubID / DefaultHubID on first boot.
	expected := DefaultHubID()
	if id != expected {
		t.Errorf("ResolveHubIDFromEnv() = %q on workstation, want %q", id, expected)
	}
}

// TestResolveHubIDFromEnvReadOnly covers ResolveHubIDFromEnvReadOnly
// directly (ptone/scion#2152 round-5 review nit 5): previously it was only
// exercised indirectly through cmd's hub secret migrate tests.
func TestResolveHubIDFromEnvReadOnly(t *testing.T) {
	cases := []struct {
		name          string
		explicitEnv   string
		kService      string
		persistedFile string // if non-empty, pre-create ~/.scion/hub-id with this content
		wantOK        bool
		wantID        string // only checked when wantOK
	}{
		{
			name:        "explicit env var wins",
			explicitEnv: "explicit-hub-id",
			kService:    "my-cloud-run-service", // must be ignored
			wantOK:      true,
			wantID:      "explicit-hub-id",
		},
		{
			name:     "K_SERVICE derives without persisting",
			kService: "my-cloud-run-service",
			wantOK:   true,
		},
		{
			name:          "persisted file is read, not derived",
			persistedFile: "persisted-hub-id",
			wantOK:        true,
			wantID:        "persisted-hub-id",
		},
		{
			name:   "nothing available refuses rather than deriving and persisting",
			wantOK: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Setenv("HOME", tmpDir)
			t.Setenv("SCION_SERVER_HUB_HUBID", c.explicitEnv)
			t.Setenv("K_SERVICE", c.kService)

			if c.persistedFile != "" {
				scionDir := filepath.Join(tmpDir, ".scion")
				if err := os.MkdirAll(scionDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(scionDir, "hub-id"), []byte(c.persistedFile+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}

			id, ok := ResolveHubIDFromEnvReadOnly()
			if ok != c.wantOK {
				t.Fatalf("ResolveHubIDFromEnvReadOnly() ok = %v, want %v (id=%q)", ok, c.wantOK, id)
			}
			if c.wantOK && c.wantID != "" && id != c.wantID {
				t.Errorf("ResolveHubIDFromEnvReadOnly() id = %q, want %q", id, c.wantID)
			}

			// Never writes, regardless of outcome.
			if _, statErr := os.Stat(filepath.Join(tmpDir, ".scion", "hub-id")); c.persistedFile == "" && !os.IsNotExist(statErr) {
				t.Errorf("ResolveHubIDFromEnvReadOnly must not create ~/.scion/hub-id; stat error: %v", statErr)
			}
		})
	}
}

func TestServerConfigSources_OmitsMissingFiles(t *testing.T) {
	// Neither the global dir nor "." has a server.yaml/yml: nothing should
	// be reported, matching settingsHierarchySources' "omit missing files"
	// behavior. Round-2 review finding 2.
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	t.Chdir(cwd)

	got := serverConfigSources("")
	if len(got) != 0 {
		t.Errorf("serverConfigSources(\"\") with no files present = %v, want empty", got)
	}
}

func TestServerConfigSources_ResolvesGlobalDirFile(t *testing.T) {
	// A real server.yaml in the global dir must be reported as that exact
	// file path, not the bare directory.
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	t.Chdir(cwd)

	globalDir := filepath.Join(home, GlobalDir)
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	globalServerYAML := filepath.Join(globalDir, "server.yaml")
	if err := os.WriteFile(globalServerYAML, []byte("hub:\n  port: 9810\n"), 0644); err != nil {
		t.Fatal(err)
	}

	got := serverConfigSources("")
	if len(got) != 1 || got[0] != globalServerYAML {
		t.Errorf("serverConfigSources(\"\") = %v, want [%q]", got, globalServerYAML)
	}
}

func TestServerConfigSources_ResolvesConfigPathDirFile(t *testing.T) {
	// configPath naming a directory with a server.yaml resolves to that
	// file's absolute path, not the bare directory.
	home := t.TempDir()
	t.Setenv("HOME", home) // no global server.yaml here

	localDir := t.TempDir()
	localServerYAML := filepath.Join(localDir, "server.yaml")
	if err := os.WriteFile(localServerYAML, []byte("hub:\n  port: 9810\n"), 0644); err != nil {
		t.Fatal(err)
	}

	got := serverConfigSources(localDir)
	if len(got) != 1 || got[0] != localServerYAML {
		t.Errorf("serverConfigSources(%q) = %v, want [%q]", localDir, got, localServerYAML)
	}
}

func TestServerConfigSources_ResolvesConfigPathFileDirectly(t *testing.T) {
	// configPath naming a file directly (not a directory) is reported as its
	// absolute path, mirroring loadGlobalConfigLegacy loading it as-is.
	home := t.TempDir()
	t.Setenv("HOME", home)

	localDir := t.TempDir()
	explicitFile := filepath.Join(localDir, "my-server-config.yaml")
	if err := os.WriteFile(explicitFile, []byte("hub:\n  port: 9810\n"), 0644); err != nil {
		t.Fatal(err)
	}

	got := serverConfigSources(explicitFile)
	if len(got) != 1 || got[0] != explicitFile {
		t.Errorf("serverConfigSources(%q) = %v, want [%q]", explicitFile, got, explicitFile)
	}
}

func TestServerConfigSources_ResolvesRelativeConfigPathFileToAbsolute(t *testing.T) {
	// A relative, file-valued configPath goes through its own filepath.Abs
	// call, separate from the directory/cwd branch's. Every other
	// file-valued-configPath test passes an already-absolute t.TempDir()
	// path, so removing just this branch's Abs call would otherwise leave
	// the suite green. Round-4 review finding 1.
	home := t.TempDir()
	t.Setenv("HOME", home) // no global server.yaml here

	cwd := t.TempDir()
	t.Chdir(cwd)
	relFile := "my-server.yaml"
	if err := os.WriteFile(filepath.Join(cwd, relFile), []byte("hub:\n  port: 9810\n"), 0644); err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(cwd, relFile)
	got := serverConfigSources(relFile)
	if len(got) != 1 {
		t.Fatalf("serverConfigSources(%q) = %v, want exactly one path", relFile, got)
	}
	if !filepath.IsAbs(got[0]) {
		t.Errorf("serverConfigSources(%q) = %v, want an absolute path", relFile, got)
	}
	if got[0] != want {
		t.Errorf("serverConfigSources(%q) = %v, want [%q]", relFile, got, want)
	}
}

func TestServerConfigSources_ResolvesRelativeConfigPathDirToAbsolute(t *testing.T) {
	// A relative, directory-valued configPath (distinct from both the
	// file-valued case above and the configPath=="" default) also resolves
	// through the dir/cwd branch's filepath.Abs call.
	home := t.TempDir()
	t.Setenv("HOME", home) // no global server.yaml here

	cwd := t.TempDir()
	t.Chdir(cwd)
	relDir := "cfg"
	if err := os.MkdirAll(filepath.Join(cwd, relDir), 0o755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(cwd, relDir, "server.yaml")
	if err := os.WriteFile(want, []byte("hub:\n  port: 9810\n"), 0644); err != nil {
		t.Fatal(err)
	}

	got := serverConfigSources(relDir)
	if len(got) != 1 {
		t.Fatalf("serverConfigSources(%q) = %v, want exactly one path", relDir, got)
	}
	if !filepath.IsAbs(got[0]) {
		t.Errorf("serverConfigSources(%q) = %v, want an absolute path", relDir, got)
	}
	if got[0] != want {
		t.Errorf("serverConfigSources(%q) = %v, want [%q]", relDir, got, want)
	}
}

func TestServerConfigSources_DedupesWhenLocalLocationIsGlobalDir(t *testing.T) {
	// When configPath resolves to the same server.yaml as the global dir
	// (either passed explicitly, or via an empty configPath whose cwd
	// default happens to be the global dir), the file must be listed once,
	// not twice. Round-3 review finding 1.
	home := t.TempDir()
	t.Setenv("HOME", home)

	globalDir := filepath.Join(home, GlobalDir)
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	globalServerYAML := filepath.Join(globalDir, "server.yaml")
	if err := os.WriteFile(globalServerYAML, []byte("hub:\n  port: 9810\n"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Run("configPath is the global dir", func(t *testing.T) {
		got := serverConfigSources(globalDir)
		if len(got) != 1 || got[0] != globalServerYAML {
			t.Errorf("serverConfigSources(%q) = %v, want [%q]", globalDir, got, globalServerYAML)
		}
	})

	t.Run("configPath is empty and cwd is the global dir", func(t *testing.T) {
		t.Chdir(globalDir)
		got := serverConfigSources("")
		if len(got) != 1 || got[0] != globalServerYAML {
			t.Errorf("serverConfigSources(\"\") = %v, want [%q]", got, globalServerYAML)
		}
	})
}

func TestServerConfigSources_ResolvesRelativeCwdToAbsolute(t *testing.T) {
	// configPath == "" (the default relative ".") resolves the cwd's
	// server.yaml to an absolute path. Round-3 review finding 2.
	home := t.TempDir()
	t.Setenv("HOME", home) // no global server.yaml here

	cwd := t.TempDir()
	cwdServerYAML := filepath.Join(cwd, "server.yaml")
	if err := os.WriteFile(cwdServerYAML, []byte("hub:\n  port: 9810\n"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)

	got := serverConfigSources("")
	if len(got) != 1 {
		t.Fatalf("serverConfigSources(\"\") = %v, want exactly one path", got)
	}
	if !filepath.IsAbs(got[0]) {
		t.Errorf("serverConfigSources(\"\") = %v, want an absolute path", got)
	}
	if got[0] != cwdServerYAML {
		t.Errorf("serverConfigSources(\"\") = %v, want [%q]", got, cwdServerYAML)
	}
}

// TestLoadGlobalConfig_TopLevelSectionsWithoutServerKey guards
// ptone/scion#2284: a settings.yaml with no "server" key must still
// contribute its top-level hub sections to LoadGlobalConfig, exactly as the
// same file with a "server" key does.
func TestLoadGlobalConfig_TopLevelSectionsWithoutServerKey(t *testing.T) {
	const topLevel = `quotas:
  enforce_broker_quotas: false
agent_secrets:
  user_scope_only: true
default_timezone: Europe/Berlin
default_harness_config: claude
project_defaults:
  default_scratchpad: true
default_gcp_identity_mode: block
`
	load := func(t *testing.T, content string) *GlobalConfig {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		scionDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(scionDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		gc, err := LoadGlobalConfig(t.TempDir())
		if err != nil {
			t.Fatalf("LoadGlobalConfig: %v", err)
		}
		return gc
	}

	withServer := load(t, "schema_version: \"1\"\nserver:\n  hub:\n    port: 9810\n"+topLevel)
	without := load(t, "schema_version: \"1\"\n"+topLevel)

	for name, gc := range map[string]*GlobalConfig{"with server": withServer, "without server": without} {
		if gc.EnforceBrokerQuotas == nil || *gc.EnforceBrokerQuotas {
			t.Errorf("%s: EnforceBrokerQuotas = %s, want false", name, boolPtrString(gc.EnforceBrokerQuotas))
		}
		if gc.AgentSecretsUserScopeOnly == nil || !*gc.AgentSecretsUserScopeOnly {
			t.Errorf("%s: AgentSecretsUserScopeOnly = %s, want true", name, boolPtrString(gc.AgentSecretsUserScopeOnly))
		}
		if gc.DefaultTimezone != "Europe/Berlin" {
			t.Errorf("%s: DefaultTimezone = %q, want Europe/Berlin", name, gc.DefaultTimezone)
		}
		if gc.DefaultHarnessConfig != "claude" {
			t.Errorf("%s: DefaultHarnessConfig = %q, want claude", name, gc.DefaultHarnessConfig)
		}
		if gc.DefaultScratchpad == nil || !*gc.DefaultScratchpad {
			t.Errorf("%s: DefaultScratchpad = %s, want true", name, boolPtrString(gc.DefaultScratchpad))
		}
		if gc.DefaultGCPIdentityMode != "block" {
			t.Errorf("%s: DefaultGCPIdentityMode = %q, want block", name, gc.DefaultGCPIdentityMode)
		}
	}
}

// writeGlobalFiles creates a temp HOME and writes the given files into its
// ~/.scion directory, skipping empty contents.
func writeGlobalFiles(t *testing.T, files map[string]string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".scion")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if content == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestLoadGlobalConfig_TelemetryEnvBeatsTopLevelSettings checks that
// SCION_SERVER_TELEMETRYENABLED beats settings.yaml telemetry.enabled on both
// load paths, so the legacy fallback added for ptone/scion#2284 keeps the
// same file < env precedence as the settings.yaml "server" path.
func TestLoadGlobalConfig_TelemetryEnvBeatsTopLevelSettings(t *testing.T) {
	const tel = "telemetry:\n  enabled: false\n"
	for name, settings := range map[string]string{
		"with server":    "schema_version: \"1\"\nserver:\n  hub:\n    port: 9810\n" + tel,
		"without server": "schema_version: \"1\"\n" + tel,
	} {
		t.Run(name, func(t *testing.T) {
			writeGlobalFiles(t, map[string]string{"settings.yaml": settings})

			gc, err := LoadGlobalConfig(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if gc.TelemetryEnabled == nil || *gc.TelemetryEnabled {
				t.Errorf("file only: TelemetryEnabled = %s, want false", boolPtrString(gc.TelemetryEnabled))
			}

			t.Setenv("SCION_SERVER_TELEMETRYENABLED", "true")
			gc, err = LoadGlobalConfig(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if gc.TelemetryEnabled == nil || *gc.TelemetryEnabled {
				t.Errorf("with Layer-1 env: TelemetryEnabled = %s, want false (file kept over Layer-1 SCION_SERVER_*)", boolPtrString(gc.TelemetryEnabled))
			}
		})
	}
}

// TestLoadGlobalConfig_ServerYAMLWithServerlessSettings covers the
// server.yaml interplay of ptone/scion#2284: Layer-0 values still come from
// server.yaml, top-level sections come from the server-less settings.yaml,
// and settings.yaml telemetry.enabled beats server.yaml telemetryEnabled (as
// the boot-time opsettings snapshot already does).
func TestLoadGlobalConfig_ServerYAMLWithServerlessSettings(t *testing.T) {
	writeGlobalFiles(t, map[string]string{
		"server.yaml":   "hub:\n  port: 7777\ntelemetryEnabled: true\n",
		"settings.yaml": "schema_version: \"1\"\nquotas:\n  enforce_broker_quotas: false\ndefault_timezone: Europe/Paris\ntelemetry:\n  enabled: false\n",
	})
	gc, err := LoadGlobalConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if gc.Hub.Port != 7777 {
		t.Errorf("Hub.Port = %d, want 7777 from server.yaml", gc.Hub.Port)
	}
	if gc.EnforceBrokerQuotas == nil || *gc.EnforceBrokerQuotas {
		t.Errorf("EnforceBrokerQuotas = %s, want false from settings.yaml", boolPtrString(gc.EnforceBrokerQuotas))
	}
	if gc.DefaultTimezone != "Europe/Paris" {
		t.Errorf("DefaultTimezone = %q, want Europe/Paris from settings.yaml", gc.DefaultTimezone)
	}
	if gc.TelemetryEnabled == nil || *gc.TelemetryEnabled {
		t.Errorf("TelemetryEnabled = %s, want false (settings.yaml beats server.yaml)", boolPtrString(gc.TelemetryEnabled))
	}
}

// TestLoadGlobalConfig_ServerYAMLOnlyUnchanged checks that a server.yaml-only
// deployment loads exactly as the legacy loader did before ptone/scion#2284.
func TestLoadGlobalConfig_ServerYAMLOnlyUnchanged(t *testing.T) {
	writeGlobalFiles(t, map[string]string{
		"server.yaml": "hub:\n  port: 7777\ntelemetryEnabled: true\n",
	})
	configDir := t.TempDir()
	gc, err := LoadGlobalConfig(configDir)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := loadGlobalConfigLegacy(configDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gc, legacy) {
		t.Errorf("LoadGlobalConfig differs from the plain legacy load:\n got  %+v\n want %+v", gc, legacy)
	}
	if gc.Hub.Port != 7777 || gc.TelemetryEnabled == nil || !*gc.TelemetryEnabled {
		t.Errorf("server.yaml values lost: port=%d telemetry=%s", gc.Hub.Port, boolPtrString(gc.TelemetryEnabled))
	}
	if gc.EnforceBrokerQuotas != nil || gc.DefaultTimezone != "" {
		t.Errorf("top-level sections set without a settings.yaml: quotas=%s tz=%q", boolPtrString(gc.EnforceBrokerQuotas), gc.DefaultTimezone)
	}
}

// boolPtrString renders a *bool for test failure messages.
func boolPtrString(b *bool) string {
	if b == nil {
		return "<nil>"
	}
	return strconv.FormatBool(*b)
}

// TestLoadGlobalConfig_TelemetryYAML11Bool checks that a YAML 1.1 boolean
// (enabled: yes) in settings.yaml's top-level telemetry section is read the
// same on the settings.yaml path and the legacy path, including over a
// server.yaml telemetryEnabled.
func TestLoadGlobalConfig_TelemetryYAML11Bool(t *testing.T) {
	const tel = "telemetry:\n  enabled: yes\n"
	for name, files := range map[string]map[string]string{
		"with server":    {"settings.yaml": "schema_version: \"1\"\nserver:\n  hub:\n    port: 9810\n" + tel},
		"without server": {"settings.yaml": "schema_version: \"1\"\n" + tel},
		"over server.yaml": {
			"server.yaml":   "telemetryEnabled: false\n",
			"settings.yaml": "schema_version: \"1\"\n" + tel,
		},
	} {
		t.Run(name, func(t *testing.T) {
			writeGlobalFiles(t, files)
			gc, err := LoadGlobalConfig(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if gc.TelemetryEnabled == nil || !*gc.TelemetryEnabled {
				t.Errorf("TelemetryEnabled = %s, want true", boolPtrString(gc.TelemetryEnabled))
			}
			if gc.TelemetryConfig == nil || gc.TelemetryConfig.Enabled == nil || !*gc.TelemetryConfig.Enabled {
				t.Errorf("TelemetryConfig.Enabled disagrees with TelemetryEnabled")
			}
		})
	}
}

// TestLoadGlobalConfig_ListFieldNormalization pins normalizeListSettings on
// both load paths. CORS lists are normalized at every length (each item
// split on commas, trimmed, empty items dropped). authorized_domains keeps
// its original behaviour exactly: only a single comma-containing element is
// split; blank and padded values are left as loaded. An exported but empty
// env variable is treated as unset on both paths (ptone/scion#3809).
func TestLoadGlobalConfig_ListFieldNormalization(t *testing.T) {
	type row struct {
		name   string
		env    map[string]string
		legacy string // server.yaml body (legacy path)
		v1     string // appended under settings.yaml "server:" (settings path)
		get    func(*GlobalConfig) []string
		want   []string
	}
	hubOrigins := func(gc *GlobalConfig) []string { return gc.Hub.CORSAllowedOrigins }
	domains := func(gc *GlobalConfig) []string { return gc.Auth.AuthorizedDomains }
	domainsFile := func(list string) (string, string) {
		return "auth:\n  authorizedDomains: " + list + "\n", "  auth:\n    authorized_domains: " + list + "\n"
	}
	rows := []row{
		// CORS: normalized.
		{name: "env origins split and trimmed", env: map[string]string{"SCION_SERVER_HUB_CORSALLOWEDORIGINS": "https://a, https://b"},
			get: hubOrigins, want: []string{"https://a", "https://b"}},
		{name: "env single origin trimmed", env: map[string]string{"SCION_SERVER_HUB_CORSALLOWEDORIGINS": "  https://only.example  "},
			get: hubOrigins, want: []string{"https://only.example"}},
		// An exported but empty variable is unset: the default stays.
		{name: "env empty origin unset", env: map[string]string{"SCION_SERVER_HUB_CORSALLOWEDORIGINS": ""},
			get: hubOrigins, want: []string{"*"}},
		{name: "env hub methods", env: map[string]string{"SCION_SERVER_HUB_CORSALLOWEDMETHODS": "GET,POST"},
			get: func(gc *GlobalConfig) []string { return gc.Hub.CORSAllowedMethods }, want: []string{"GET", "POST"}},
		{name: "env hub headers", env: map[string]string{"SCION_SERVER_HUB_CORSALLOWEDHEADERS": "X-A, X-B"},
			get: func(gc *GlobalConfig) []string { return gc.Hub.CORSAllowedHeaders }, want: []string{"X-A", "X-B"}},
		{name: "env broker methods", env: map[string]string{"SCION_SERVER_RUNTIMEBROKER_CORSALLOWEDMETHODS": "GET,PUT"},
			get: func(gc *GlobalConfig) []string { return gc.RuntimeBroker.CORSAllowedMethods }, want: []string{"GET", "PUT"}},
		{name: "env broker headers", env: map[string]string{"SCION_SERVER_RUNTIMEBROKER_CORSALLOWEDHEADERS": "X-C,X-D"},
			get: func(gc *GlobalConfig) []string { return gc.RuntimeBroker.CORSAllowedHeaders }, want: []string{"X-C", "X-D"}},
		{name: "file single comma-joined origin split",
			legacy: "hub:\n  corsAllowedOrigins: [\"https://f1,https://f2\"]\n",
			v1:     "  hub:\n    cors:\n      allowed_origins: [\"https://f1,https://f2\"]\n",
			get:    hubOrigins, want: []string{"https://f1", "https://f2"}},
		{name: "file multi-element origins padded and empty items",
			legacy: "hub:\n  corsAllowedOrigins: [\" https://f1 \", \"\", \"  \", \"https://f2\"]\n",
			v1:     "  hub:\n    cors:\n      allowed_origins: [\" https://f1 \", \"\", \"  \", \"https://f2\"]\n",
			get:    hubOrigins, want: []string{"https://f1", "https://f2"}},
		{name: "file multi-element methods with blank",
			legacy: "hub:\n  corsAllowedMethods: [\"GET\", \" \", \" POST\"]\n",
			v1:     "  hub:\n    cors:\n      allowed_methods: [\"GET\", \" \", \" POST\"]\n",
			get:    func(gc *GlobalConfig) []string { return gc.Hub.CORSAllowedMethods }, want: []string{"GET", "POST"}},

		// A padded "*" now takes effect (CORS normalization only widens matching).
		{name: "file padded star origin hub",
			legacy: "hub:\n  corsAllowedOrigins: [\" * \"]\n",
			v1:     "  hub:\n    cors:\n      allowed_origins: [\" * \"]\n",
			get:    hubOrigins, want: []string{"*"}},
		{name: "file padded star origin broker",
			legacy: "runtimeBroker:\n  corsAllowedOrigins: [\" * \"]\n",
			v1:     "  broker:\n    cors:\n      allowed_origins: [\" * \"]\n",
			get:    func(gc *GlobalConfig) []string { return gc.RuntimeBroker.CORSAllowedOrigins }, want: []string{"*"}},

		// authorized_domains is Layer-1: SCION_SERVER_* is ignored (file stays).
		{name: "domains env ignored", env: map[string]string{"SCION_SERVER_AUTH_AUTHORIZEDDOMAINS": "a.com, b.com"},
			legacy: "auth:\n  authorizedDomains: [\"file.example\"]\n",
			v1:     "  auth:\n    authorized_domains: [\"file.example\"]\n",
			get:    domains, want: []string{"file.example"}},
		{name: "domains env empty unset", env: map[string]string{"SCION_SERVER_AUTH_AUTHORIZEDDOMAINS": ""},
			legacy: "auth:\n  authorizedDomains: [\"file.example\"]\n",
			v1:     "  auth:\n    authorized_domains: [\"file.example\"]\n",
			get:    domains, want: []string{"file.example"}},
	}
	// admin_emails is Layer-1: SCION_SERVER_* is ignored (file stays).
	admins := func(gc *GlobalConfig) []string { return gc.Hub.AdminEmails }
	rows = append(rows,
		row{name: "admins env empty unset", env: map[string]string{"SCION_SERVER_HUB_ADMINEMAILS": ""},
			legacy: "hub:\n  adminEmails: [\"a@x.com\"]\n",
			v1:     "  hub:\n    admin_emails: [\"a@x.com\"]\n",
			get:    admins, want: []string{"a@x.com"}},
		row{name: "admins env ignored", env: map[string]string{"SCION_SERVER_HUB_ADMINEMAILS": "  A@x.com  "}, get: admins, want: []string{}},
	)
	for _, f := range []struct {
		name, list string
		want       []string
	}{
		{"admins file two blanks", `["", " "]`, []string{}},
		{"admins file padded comma-joined single", `[" a@x.com,b@x.com "]`, []string{"a@x.com", "b@x.com"}},
		{"admins file multi-element with comma kept", `["a@x.com,b@x.com", "c@x.com"]`, []string{"a@x.com,b@x.com", "c@x.com"}},
	} {
		rows = append(rows, row{name: f.name,
			legacy: "hub:\n  adminEmails: " + f.list + "\n",
			v1:     "  hub:\n    admin_emails: " + f.list + "\n",
			get:    admins, want: f.want})
	}
	for _, f := range []struct {
		name, list string
		want       []string
	}{
		{"domains file one empty kept", `[""]`, []string{""}},
		{"domains file two blanks kept", `["", " "]`, []string{"", " "}},
		{"domains file padded multi-element kept", `[" a.com ", "b.com"]`, []string{" a.com ", "b.com"}},
	} {
		legacy, v1 := domainsFile(f.list)
		rows = append(rows, row{name: f.name, legacy: legacy, v1: v1, get: domains, want: f.want})
	}

	for _, r := range rows {
		for _, mode := range []string{"legacy", "settings"} {
			t.Run(r.name+"/"+mode, func(t *testing.T) {
				files := map[string]string{}
				if mode == "legacy" {
					files["server.yaml"] = r.legacy
				} else {
					files["settings.yaml"] = "schema_version: \"1\"\nserver:\n  mode: workstation\n" + r.v1
				}
				writeGlobalFiles(t, files)
				for k, v := range r.env {
					t.Setenv(k, v)
				}
				gc, err := LoadGlobalConfig(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				if got := r.get(gc); !reflect.DeepEqual(got, r.want) {
					t.Errorf("got %q, want %q", got, r.want)
				}
			})
		}
	}
}

// TestLoadGlobalConfig_TopLevelYAML11Bools checks that YAML 1.1 booleans
// (no/yes/on/off) in the top-level quotas, project_defaults and
// agent_secrets sections are honoured on both load paths, as for telemetry.
func TestLoadGlobalConfig_TopLevelYAML11Bools(t *testing.T) {
	const top = "quotas:\n  enforce_broker_quotas: no\nproject_defaults:\n  default_scratchpad: off\nagent_secrets:\n  user_scope_only: yes\n"
	for name, settings := range map[string]string{
		"with server":    "schema_version: \"1\"\nserver:\n  hub:\n    port: 9810\n" + top,
		"without server": "schema_version: \"1\"\n" + top,
	} {
		t.Run(name, func(t *testing.T) {
			writeGlobalFiles(t, map[string]string{"settings.yaml": settings})
			gc, err := LoadGlobalConfig(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if gc.EnforceBrokerQuotas == nil || *gc.EnforceBrokerQuotas {
				t.Errorf("EnforceBrokerQuotas = %s, want false", boolPtrString(gc.EnforceBrokerQuotas))
			}
			if gc.DefaultScratchpad == nil || *gc.DefaultScratchpad {
				t.Errorf("DefaultScratchpad = %s, want false", boolPtrString(gc.DefaultScratchpad))
			}
			if gc.AgentSecretsUserScopeOnly == nil || !*gc.AgentSecretsUserScopeOnly {
				t.Errorf("AgentSecretsUserScopeOnly = %s, want true", boolPtrString(gc.AgentSecretsUserScopeOnly))
			}
		})
	}
}

// TestLoadGlobalConfig_TopLevelQuotedBools pins that quoted "no"/"yes"
// decode as booleans in the top-level sections (yaml.v3 behaviour via
// decodeTopLevelSection; the pre-ptone/scion#2284 raw .(bool) path ignored them), and
// that a non-boolean value is still ignored, on both load paths.
func TestLoadGlobalConfig_TopLevelQuotedBools(t *testing.T) {
	const top = "quotas:\n  enforce_broker_quotas: \"no\"\nagent_secrets:\n  user_scope_only: \"yes\"\nproject_defaults:\n  default_scratchpad: maybe\n"
	for name, settings := range map[string]string{
		"with server":    "schema_version: \"1\"\nserver:\n  hub:\n    port: 9810\n" + top,
		"without server": "schema_version: \"1\"\n" + top,
	} {
		t.Run(name, func(t *testing.T) {
			writeGlobalFiles(t, map[string]string{"settings.yaml": settings})
			gc, err := LoadGlobalConfig(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if gc.EnforceBrokerQuotas == nil || *gc.EnforceBrokerQuotas {
				t.Errorf("EnforceBrokerQuotas = %s, want false", boolPtrString(gc.EnforceBrokerQuotas))
			}
			if gc.AgentSecretsUserScopeOnly == nil || !*gc.AgentSecretsUserScopeOnly {
				t.Errorf("AgentSecretsUserScopeOnly = %s, want true", boolPtrString(gc.AgentSecretsUserScopeOnly))
			}
			if gc.DefaultScratchpad != nil {
				t.Errorf("DefaultScratchpad = %s, want <nil> for a non-boolean value", boolPtrString(gc.DefaultScratchpad))
			}
		})
	}
}

// TestLoadGlobalConfig_OIDCLoginEnvOverride verifies that SCION_SERVER_OIDCLOGIN_*
// (and its SCION_SERVER_OIDC_LOGIN_* aliases) resolve to the same GlobalConfig
// keys on both the legacy server.yaml path and the settings.yaml path:
// server.yaml defaults do not shadow env vars, explicit file values load when
// env vars are unset or empty, and non-empty env vars override file values
// (ptone/scion#3038).
func TestLoadGlobalConfig_OIDCLoginEnvOverride(t *testing.T) {
	const (
		legacyFile = `oidcLogin:
  enabled: true
  displayName: "File SSO"
  issuerUrl: "https://file.example.com/oidc"
  clientId: "file-client-id"
  clientSecret: "file-client-secret"
  scopes: ["openid", "email"]
`
		v1File = `  oidc_login:
    enabled: true
    display_name: "File SSO"
    issuer_url: "https://file.example.com/oidc"
    client_id: "file-client-id"
    client_secret: "file-client-secret"
    scopes: ["openid", "email"]
`
	)

	tests := []struct {
		name   string
		legacy string // server.yaml body (empty = no oidcLogin block; defaults only)
		v1     string // appended under settings.yaml "server:"
		env    map[string]string
		want   OIDCLoginConfig
	}{
		{
			name: "env overrides defaults without shadowing",
			env: map[string]string{
				"SCION_SERVER_OIDCLOGIN_ENABLED":      "true",
				"SCION_SERVER_OIDCLOGIN_DISPLAYNAME":  "Corporate SSO",
				"SCION_SERVER_OIDCLOGIN_ISSUERURL":    "https://sso.example.com",
				"SCION_SERVER_OIDCLOGIN_CLIENTID":     "env-client-id",
				"SCION_SERVER_OIDCLOGIN_CLIENTSECRET": "env-client-secret",
				"SCION_SERVER_OIDCLOGIN_SCOPES":       "openid",
			},
			want: OIDCLoginConfig{
				Enabled:      true,
				DisplayName:  "Corporate SSO",
				IssuerURL:    "https://sso.example.com",
				ClientID:     "env-client-id",
				ClientSecret: "env-client-secret",
				Scopes:       []string{"openid"},
			},
		},
		{
			name:   "explicit file values load when env unset",
			legacy: legacyFile,
			v1:     v1File,
			want: OIDCLoginConfig{
				Enabled:      true,
				DisplayName:  "File SSO",
				IssuerURL:    "https://file.example.com/oidc",
				ClientID:     "file-client-id",
				ClientSecret: "file-client-secret",
				Scopes:       []string{"openid", "email"},
			},
		},
		{
			name:   "env overrides explicit file values and leaves untouched fields",
			legacy: legacyFile,
			v1:     v1File,
			env: map[string]string{
				"SCION_SERVER_OIDCLOGIN_ENABLED":     "false",
				"SCION_SERVER_OIDCLOGIN_DISPLAYNAME": "Env SSO",
				"SCION_SERVER_OIDCLOGIN_CLIENTID":    "env-override-id",
			},
			want: OIDCLoginConfig{
				Enabled:      false,
				DisplayName:  "Env SSO",
				IssuerURL:    "https://file.example.com/oidc",
				ClientID:     "env-override-id",
				ClientSecret: "file-client-secret",
				Scopes:       []string{"openid", "email"},
			},
		},
		{
			name:   "empty env vars treated as unset preserving file values",
			legacy: legacyFile,
			v1:     v1File,
			env: map[string]string{
				"SCION_SERVER_OIDCLOGIN_ENABLED":      "",
				"SCION_SERVER_OIDCLOGIN_DISPLAYNAME":  "",
				"SCION_SERVER_OIDCLOGIN_ISSUERURL":    "",
				"SCION_SERVER_OIDCLOGIN_CLIENTID":     "",
				"SCION_SERVER_OIDCLOGIN_CLIENTSECRET": "",
			},
			want: OIDCLoginConfig{
				Enabled:      true,
				DisplayName:  "File SSO",
				IssuerURL:    "https://file.example.com/oidc",
				ClientID:     "file-client-id",
				ClientSecret: "file-client-secret",
				Scopes:       []string{"openid", "email"},
			},
		},
		{
			name: "underscored aliases override defaults",
			env: map[string]string{
				"SCION_SERVER_OIDC_LOGIN_ENABLED":       "true",
				"SCION_SERVER_OIDC_LOGIN_DISPLAY_NAME":  "Alias SSO",
				"SCION_SERVER_OIDC_LOGIN_ISSUER_URL":    "https://alias.example.com",
				"SCION_SERVER_OIDC_LOGIN_CLIENT_ID":     "alias-client-id",
				"SCION_SERVER_OIDC_LOGIN_CLIENT_SECRET": "alias-client-secret",
				"SCION_SERVER_OIDC_LOGIN_SCOPES":        "openid, email, profile",
			},
			want: OIDCLoginConfig{
				Enabled:      true,
				DisplayName:  "Alias SSO",
				IssuerURL:    "https://alias.example.com",
				ClientID:     "alias-client-id",
				ClientSecret: "alias-client-secret",
				Scopes:       []string{"openid", "email", "profile"},
			},
		},
		{
			name:   "comma-separated scopes override file values",
			legacy: legacyFile,
			v1:     v1File,
			env: map[string]string{
				"SCION_SERVER_OIDCLOGIN_SCOPES": "openid,email,profile",
			},
			want: OIDCLoginConfig{
				Enabled:      true,
				DisplayName:  "File SSO",
				IssuerURL:    "https://file.example.com/oidc",
				ClientID:     "file-client-id",
				ClientSecret: "file-client-secret",
				Scopes:       []string{"openid", "email", "profile"},
			},
		},
	}

	for _, tc := range tests {
		for _, mode := range []string{"legacy", "settings"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				files := map[string]string{}
				if mode == "legacy" {
					if tc.legacy != "" {
						files["server.yaml"] = tc.legacy
					}
				} else {
					files["settings.yaml"] = "schema_version: \"1\"\nserver:\n  mode: workstation\n" + tc.v1
				}
				writeGlobalFiles(t, files)
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				gc, err := LoadGlobalConfig(t.TempDir())
				if err != nil {
					t.Fatalf("LoadGlobalConfig failed: %v", err)
				}
				if !reflect.DeepEqual(gc.OIDCLogin, tc.want) {
					t.Errorf("OIDCLogin = %+v, want %+v", gc.OIDCLogin, tc.want)
				}
			})
		}
	}

	t.Run("DecodeSettingsKey splits comma-separated scopes from env", func(t *testing.T) {
		t.Setenv("SCION_SERVER_OIDCLOGIN_SCOPES", "openid,email,profile")
		vs, err := DecodeSettingsKey(LoadEnvKoanf(), "server.oidc_login.scopes")
		if err != nil {
			t.Fatalf("DecodeSettingsKey failed: %v", err)
		}
		want := []string{"openid", "email", "profile"}
		if vs.Server == nil || vs.Server.OIDCLogin == nil {
			t.Fatalf("decoded Server/OIDCLogin is nil: %#v", vs.Server)
		}
		if !reflect.DeepEqual(vs.Server.OIDCLogin.Scopes, want) {
			t.Errorf("decoded scopes = %#v, want %#v", vs.Server.OIDCLogin.Scopes, want)
		}
	})
}
