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
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestYAMLConfigProvider_LoadNonExistent(t *testing.T) {
	p, err := NewYAMLConfigProvider(filepath.Join(t.TempDir(), "nonexistent.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	config, err := p.Load(context.Background())
	if err != nil {
		t.Fatalf("Load() should not error for missing file: %v", err)
	}
	if len(config) != 0 {
		t.Fatalf("expected empty map, got %v", config)
	}
}

func TestYAMLConfigProvider_SaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test-config.yaml")
	p, err := NewYAMLConfigProvider(path)
	if err != nil {
		t.Fatal(err)
	}

	input := map[string]string{
		"bot_token":    "secret-token",
		"inbound_mode": "webhook",
		"webhook_url":  "https://example.com/webhook",
	}

	if err := p.Save(context.Background(), input); err != nil {
		t.Fatalf("Save() failed: %v", err)
	}

	// Verify file was created with restricted permissions
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("config file not created: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("expected 0600 permissions, got %o", info.Mode().Perm())
	}

	loaded, err := p.Load(context.Background())
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	for k, want := range input {
		if got := loaded[k]; got != want {
			t.Errorf("key %q: got %q, want %q", k, got, want)
		}
	}
}

// Save replaces the file as a whole rather than merging into it, so a key
// deleted from the loaded map is gone after the next Save. The integration
// config PUT relies on this for a settings key sent as null
// (ptone/scion#3913).
func TestYAMLConfigProvider_SaveReplacesDeletedKey(t *testing.T) {
	p, err := NewYAMLConfigProvider(filepath.Join(t.TempDir(), "telegram.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := p.Save(ctx, map[string]string{"inbound_mode": "webhook", "db_path": "/var/tg.db"}); err != nil {
		t.Fatalf("first Save() failed: %v", err)
	}
	cfg, err := p.Load(ctx)
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	delete(cfg, "db_path")
	if err := p.Save(ctx, cfg); err != nil {
		t.Fatalf("second Save() failed: %v", err)
	}

	loaded, err := p.Load(ctx)
	if err != nil {
		t.Fatalf("Load() after delete failed: %v", err)
	}
	if len(loaded) != 1 || loaded["inbound_mode"] != "webhook" {
		t.Errorf("expected only inbound_mode=webhook after the delete, got %v", loaded)
	}
}

func TestYAMLConfigProvider_EmptyPath(t *testing.T) {
	_, err := NewYAMLConfigProvider("")
	if err == nil {
		t.Fatal("expected error for empty path")
	}
}

func TestYAMLConfigProvider_TildePath(t *testing.T) {
	p, err := NewYAMLConfigProvider("~/configs/telegram.yaml")
	if err != nil {
		t.Fatal(err)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	expected := filepath.Join(home, "configs", "telegram.yaml")
	if p.Path() != expected {
		t.Errorf("expected path %q, got %q", expected, p.Path())
	}
}

func TestLoadPluginConfigFile_Empty(t *testing.T) {
	inline := map[string]string{"key": "value"}
	result, err := LoadPluginConfigFile("", inline)
	if err != nil {
		t.Fatal(err)
	}
	if result["key"] != "value" {
		t.Errorf("expected inline config passthrough, got %v", result)
	}
}

func TestLoadPluginConfigFile_MergeWithInlineOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugin.yaml")
	p, _ := NewYAMLConfigProvider(path)
	if err := p.Save(context.Background(), map[string]string{
		"inbound_mode": "poll",
		"db_path":      "/tmp/test.db",
	}); err != nil {
		t.Fatal(err)
	}

	inline := map[string]string{
		"inbound_mode": "webhook",
	}

	result, err := LoadPluginConfigFile(path, inline)
	if err != nil {
		t.Fatal(err)
	}

	if result["inbound_mode"] != "webhook" {
		t.Errorf("inline should override file: got %q", result["inbound_mode"])
	}
	if result["db_path"] != "/tmp/test.db" {
		t.Errorf("file config should be included: got %q", result["db_path"])
	}
}

func TestResolvePluginConfig_NoConfigFile_FallbackToInline(t *testing.T) {
	inline := map[string]string{
		"inbound_mode": "webhook",
		"db_path":      "/tmp/test.db",
		"mode":         "plugin",
	}
	result, err := ResolvePluginConfig("", inline)
	if err != nil {
		t.Fatal(err)
	}
	if result["inbound_mode"] != "webhook" {
		t.Errorf("expected inline fallback, got %q", result["inbound_mode"])
	}
	if result["mode"] != "plugin" {
		t.Errorf("expected wiring key preserved, got %q", result["mode"])
	}
}

func TestResolvePluginConfig_FileWinsForNonWiringKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugin.yaml")
	p, _ := NewYAMLConfigProvider(path)
	if err := p.Save(context.Background(), map[string]string{
		"inbound_mode": "poll",
		"db_path":      "/tmp/file.db",
	}); err != nil {
		t.Fatal(err)
	}

	inline := map[string]string{
		"inbound_mode": "webhook",
		"db_path":      "/tmp/inline.db",
		"mode":         "plugin",
		"address":      "localhost:9090",
	}

	result, err := ResolvePluginConfig(path, inline)
	if err != nil {
		t.Fatal(err)
	}

	if result["inbound_mode"] != "poll" {
		t.Errorf("file should win for non-wiring key: got %q, want %q", result["inbound_mode"], "poll")
	}
	if result["db_path"] != "/tmp/file.db" {
		t.Errorf("file should win for non-wiring key: got %q, want %q", result["db_path"], "/tmp/file.db")
	}
	if result["mode"] != "plugin" {
		t.Errorf("wiring key should come from inline: got %q, want %q", result["mode"], "plugin")
	}
	if result["address"] != "localhost:9090" {
		t.Errorf("wiring key should come from inline: got %q, want %q", result["address"], "localhost:9090")
	}
}

func TestResolvePluginConfig_InlineNonWiringIgnoredWithConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugin.yaml")
	p, _ := NewYAMLConfigProvider(path)
	if err := p.Save(context.Background(), map[string]string{
		"db_path": "/tmp/file.db",
	}); err != nil {
		t.Fatal(err)
	}

	inline := map[string]string{
		"custom_setting": "should-be-ignored",
		"mode":           "plugin",
	}

	result, err := ResolvePluginConfig(path, inline)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := result["custom_setting"]; ok {
		t.Error("non-wiring inline key should be ignored when config_file is set")
	}
	if result["mode"] != "plugin" {
		t.Errorf("wiring key should be preserved: got %q", result["mode"])
	}
	if result["db_path"] != "/tmp/file.db" {
		t.Errorf("file key should be present: got %q", result["db_path"])
	}
}

func TestResolvePluginConfig_SecretKeysStrippedFromInline(t *testing.T) {
	inline := map[string]string{
		"bot_token":      "stale-token",
		"signing_secret": "old-secret",
		"inbound_mode":   "webhook",
		"mode":           "plugin",
	}

	result, err := ResolvePluginConfig("", inline)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := result["bot_token"]; ok {
		t.Error("secret config key bot_token should be stripped from inline")
	}
	if _, ok := result["signing_secret"]; ok {
		t.Error("secret config key signing_secret should be stripped from inline")
	}
	if result["inbound_mode"] != "webhook" {
		t.Errorf("non-secret key should be preserved: got %q", result["inbound_mode"])
	}
	if result["mode"] != "plugin" {
		t.Errorf("wiring key should be preserved: got %q", result["mode"])
	}
	// Callers pass live maps (entry.Config from in-memory settings). Stripping
	// the original would erase the credential from settings and risk writing
	// the loss back to settings.yaml.
	if _, ok := inline["bot_token"]; !ok {
		t.Error("ResolvePluginConfig must not mutate the caller's inline map")
	}
}

func TestResolvePluginConfig_SecretKeysStrippedWithConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugin.yaml")
	p, _ := NewYAMLConfigProvider(path)
	if err := p.Save(context.Background(), map[string]string{
		"inbound_mode": "poll",
	}); err != nil {
		t.Fatal(err)
	}

	inline := map[string]string{
		"bot_token": "stale-inline-token",
		"mode":      "plugin",
	}

	result, err := ResolvePluginConfig(path, inline)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := result["bot_token"]; ok {
		t.Error("secret config key bot_token should be stripped from inline even with config_file")
	}
	if result["inbound_mode"] != "poll" {
		t.Errorf("file non-wiring key should be present: got %q", result["inbound_mode"])
	}
}

func TestResolvePluginConfig_SecretKeysStrippedFromConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugin.yaml")
	p, _ := NewYAMLConfigProvider(path)
	if err := p.Save(context.Background(), map[string]string{
		"bot_token":          "secret-from-file",
		"TELEGRAM_BOT_TOKEN": "backend-name-from-file",
		"inbound_mode":       "poll",
	}); err != nil {
		t.Fatal(err)
	}

	result, err := ResolvePluginConfig(path, map[string]string{"mode": "plugin"})
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := result["bot_token"]; ok {
		t.Error("secret config key bot_token should be stripped from config file")
	}
	if _, ok := result["TELEGRAM_BOT_TOKEN"]; ok {
		t.Error("backend secret key name should be stripped from config file")
	}
	if result["inbound_mode"] != "poll" {
		t.Errorf("file non-secret key should be present: got %q", result["inbound_mode"])
	}
}

func TestResolvePluginConfig_SecretKeysStrippedFromConfigFileWarns(t *testing.T) {
	// A credential silently vanishing from the resolved config is the failure
	// mode this warning exists to prevent — assert it actually fires.
	var buf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(oldLogger)

	dir := t.TempDir()
	path := filepath.Join(dir, "plugin.yaml")
	p, _ := NewYAMLConfigProvider(path)
	if err := p.Save(context.Background(), map[string]string{
		"bot_token":    "secret-from-file",
		"inbound_mode": "poll",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := ResolvePluginConfig(path, nil); err != nil {
		t.Fatal(err)
	}

	logged := buf.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "bot_token") {
		t.Errorf("expected a WARN naming the stripped key, got: %s", logged)
	}
	if !strings.Contains(logged, path) {
		t.Errorf("expected the warning to name the config file %q, got: %s", path, logged)
	}
	if strings.Contains(logged, "secret-from-file") {
		t.Errorf("warning must not leak the credential value, got: %s", logged)
	}

	// ResolvePluginConfig runs on request-serving paths; repeat calls must not
	// let a client drive unbounded log volume.
	buf.Reset()
	if _, err := ResolvePluginConfig(path, nil); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Errorf("repeat resolve should not warn again, got: %s", buf.String())
	}
}

func TestResolvePluginConfig_StrippedSecretWarningDedupesByResolvedPath(t *testing.T) {
	// "~/.scion/plugin.yaml", "plugin.yaml" and the absolute path all name the
	// same file; the warning should fire once, against the resolved path.
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, GlobalDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(dir, "plugin.yaml")
	p, _ := NewYAMLConfigProvider(abs)
	if err := p.Save(context.Background(), map[string]string{
		"bot_token": "secret-from-file",
	}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(oldLogger)

	for _, spelling := range []string{abs, "~/" + GlobalDir + "/plugin.yaml", "plugin.yaml"} {
		if _, err := ResolvePluginConfig(spelling, nil); err != nil {
			t.Fatalf("resolve %q: %v", spelling, err)
		}
	}

	if got := strings.Count(buf.String(), "level=WARN"); got != 1 {
		t.Errorf("expected exactly 1 warning across path spellings, got %d: %s", got, buf.String())
	}
	if !strings.Contains(buf.String(), abs) {
		t.Errorf("warning should name the resolved path %q, got: %s", abs, buf.String())
	}
}

func TestResolvePluginConfig_BackendKeyNamesStrippedFromBothSources(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugin.yaml")
	p, _ := NewYAMLConfigProvider(path)
	if err := p.Save(context.Background(), map[string]string{
		"TELEGRAM_BOT_TOKEN": "should-not-survive",
		"inbound_mode":       "poll",
	}); err != nil {
		t.Fatal(err)
	}

	inline := map[string]string{
		"DISCORD_BOT_TOKEN": "should-not-survive",
		"mode":              "plugin",
	}

	result, err := ResolvePluginConfig(path, inline)
	if err != nil {
		t.Fatal(err)
	}

	for _, key := range []string{"TELEGRAM_BOT_TOKEN", "telegram_bot_token", "DISCORD_BOT_TOKEN", "discord_bot_token"} {
		if _, ok := result[key]; ok {
			t.Errorf("backend secret key %q should have been filtered", key)
		}
	}
	if result["inbound_mode"] != "poll" {
		t.Errorf("non-secret file key should survive: got %q", result["inbound_mode"])
	}
}

// setupTestHome sets HOME to a temp dir and creates the .scion subdirectory
// so that GetGlobalDir() returns a predictable path. Returns the .scion dir
// and the settings.yaml path within it.
func setupTestHome(t *testing.T) (globalDir, settingsPath string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir = filepath.Join(home, ".scion")
	if err := os.MkdirAll(globalDir, 0700); err != nil {
		t.Fatal(err)
	}
	settingsPath = filepath.Join(globalDir, "settings.yaml")
	return globalDir, settingsPath
}

func TestAddPluginToMessageBrokerTypes_NewPlugin(t *testing.T) {
	_, settingsPath := setupTestHome(t)

	// Seed a minimal settings.yaml.
	if err := os.WriteFile(settingsPath, []byte("server:\n  plugins: {}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := AddPluginToMessageBrokerTypes("telegram"); err != nil {
		t.Fatalf("AddPluginToMessageBrokerTypes() error: %v", err)
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}

	// Parse back and verify.
	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}

	server := raw["server"].(map[string]interface{})
	mb := server["message_broker"].(map[string]interface{})

	if enabled, ok := mb["enabled"].(bool); !ok || !enabled {
		t.Error("expected message_broker.enabled = true")
	}

	typesRaw, ok := mb["types"].([]interface{})
	if !ok {
		t.Fatal("expected message_broker.types to be a list")
	}
	if len(typesRaw) != 1 || typesRaw[0] != "telegram" {
		t.Errorf("expected types=[telegram], got %v", typesRaw)
	}
}

func TestAddPluginToMessageBrokerTypes_Idempotent(t *testing.T) {
	_, settingsPath := setupTestHome(t)

	if err := os.WriteFile(settingsPath, []byte("server:\n  message_broker:\n    enabled: true\n    types:\n      - telegram\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := AddPluginToMessageBrokerTypes("telegram"); err != nil {
		t.Fatalf("AddPluginToMessageBrokerTypes() error: %v", err)
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}

	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}

	server := raw["server"].(map[string]interface{})
	mb := server["message_broker"].(map[string]interface{})
	typesRaw := mb["types"].([]interface{})
	if len(typesRaw) != 1 {
		t.Errorf("expected types list to remain length 1 (idempotent), got %v", typesRaw)
	}
}

func TestAddPluginToMessageBrokerTypes_PluginPresentButDisabled(t *testing.T) {
	_, settingsPath := setupTestHome(t)

	// Plugin is already in types but enabled is false.
	if err := os.WriteFile(settingsPath, []byte("server:\n  message_broker:\n    enabled: false\n    types:\n      - telegram\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := AddPluginToMessageBrokerTypes("telegram"); err != nil {
		t.Fatalf("AddPluginToMessageBrokerTypes() error: %v", err)
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}

	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}

	server := raw["server"].(map[string]interface{})
	mb := server["message_broker"].(map[string]interface{})

	if enabled, ok := mb["enabled"].(bool); !ok || !enabled {
		t.Error("expected message_broker.enabled = true after re-enabling")
	}

	typesRaw := mb["types"].([]interface{})
	if len(typesRaw) != 1 || typesRaw[0] != "telegram" {
		t.Errorf("expected types=[telegram] (no duplicate), got %v", typesRaw)
	}
}

func TestAddPluginToMessageBrokerTypes_AppendsSecondPlugin(t *testing.T) {
	_, settingsPath := setupTestHome(t)

	if err := os.WriteFile(settingsPath, []byte("server:\n  message_broker:\n    enabled: true\n    types:\n      - telegram\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := AddPluginToMessageBrokerTypes("discord"); err != nil {
		t.Fatalf("AddPluginToMessageBrokerTypes() error: %v", err)
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}

	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}

	server := raw["server"].(map[string]interface{})
	mb := server["message_broker"].(map[string]interface{})
	typesRaw := mb["types"].([]interface{})
	if len(typesRaw) != 2 {
		t.Fatalf("expected 2 types, got %v", typesRaw)
	}
	if typesRaw[0] != "telegram" || typesRaw[1] != "discord" {
		t.Errorf("expected [telegram discord], got %v", typesRaw)
	}
}

func TestAddPluginToMessageBrokerTypes_NoSettingsFile(t *testing.T) {
	_, settingsPath := setupTestHome(t)

	// No settings.yaml exists yet — the function should create one.
	if err := AddPluginToMessageBrokerTypes("slack"); err != nil {
		t.Fatalf("AddPluginToMessageBrokerTypes() error: %v", err)
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}

	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}

	server := raw["server"].(map[string]interface{})
	mb := server["message_broker"].(map[string]interface{})

	if enabled, ok := mb["enabled"].(bool); !ok || !enabled {
		t.Error("expected message_broker.enabled = true")
	}

	typesRaw := mb["types"].([]interface{})
	if len(typesRaw) != 1 || typesRaw[0] != "slack" {
		t.Errorf("expected types=[slack], got %v", typesRaw)
	}
}

func TestSetPluginDisabled_PreservesConfigAndToggles(t *testing.T) {
	globalDir, settingsPath := setupTestHome(t)

	initial := `schema_version: "1"
server:
  plugins:
    broker:
      telegram:
        config_file: ~/.scion/scion-telegram.yaml
        surface: telegram
`
	if err := os.WriteFile(settingsPath, []byte(initial), 0644); err != nil {
		t.Fatal(err)
	}

	if err := SetPluginDisabled("telegram", true); err != nil {
		t.Fatalf("SetPluginDisabled(true) error: %v", err)
	}

	vs, err := LoadSingleFileVersioned(globalDir)
	if err != nil {
		t.Fatalf("LoadSingleFileVersioned() error: %v", err)
	}
	entry, ok := vs.Server.Plugins.Broker["telegram"]
	if !ok {
		t.Fatal("expected telegram plugin entry to remain in settings.yaml")
	}
	if !entry.Disabled {
		t.Error("expected telegram entry.Disabled = true")
	}
	if entry.ConfigFile != "~/.scion/scion-telegram.yaml" {
		t.Errorf("expected config_file preserved, got %q", entry.ConfigFile)
	}
	if entry.Surface != "telegram" {
		t.Errorf("expected surface preserved, got %q", entry.Surface)
	}

	// Re-enabling clears disabled while preserving all other fields.
	if err := SetPluginDisabled("telegram", false); err != nil {
		t.Fatalf("SetPluginDisabled(false) error: %v", err)
	}
	vs, err = LoadSingleFileVersioned(globalDir)
	if err != nil {
		t.Fatalf("LoadSingleFileVersioned() after re-enable error: %v", err)
	}
	entry = vs.Server.Plugins.Broker["telegram"]
	if entry.Disabled {
		t.Error("expected telegram entry.Disabled = false after re-enable")
	}
	if entry.ConfigFile != "~/.scion/scion-telegram.yaml" {
		t.Errorf("expected config_file preserved after re-enable, got %q", entry.ConfigFile)
	}
}

func TestSetPluginDisabled_MissingSettingsFile(t *testing.T) {
	globalDir, _ := setupTestHome(t)

	// No settings.yaml exists yet — SetPluginDisabled should create it cleanly.
	if err := SetPluginDisabled("telegram", true); err != nil {
		t.Fatalf("SetPluginDisabled(true) on missing file error: %v", err)
	}

	vs, err := LoadSingleFileVersioned(globalDir)
	if err != nil {
		t.Fatalf("LoadSingleFileVersioned() error: %v", err)
	}
	entry, ok := vs.Server.Plugins.Broker["telegram"]
	if !ok {
		t.Fatal("expected telegram plugin entry to be created in settings.yaml")
	}
	if !entry.Disabled {
		t.Error("expected telegram entry.Disabled = true")
	}
}

func TestIsSecretConfigKey(t *testing.T) {
	for _, key := range []string{"bot_token", "webhook_secret", "public_key", "app_token", "signing_secret", "signing_key"} {
		if !IsSecretConfigKey(key) {
			t.Errorf("expected %q to be a secret config key", key)
		}
	}
	for _, key := range []string{"inbound_mode", "db_path", "mode", "address"} {
		if IsSecretConfigKey(key) {
			t.Errorf("expected %q to NOT be a secret config key", key)
		}
	}
}

func TestPluginSecretKeyMap_A2ABridge(t *testing.T) {
	mappings, ok := PluginSecretKeyMap["a2a-bridge"]
	if !ok {
		t.Fatal("a2a-bridge not in PluginSecretKeyMap")
	}
	if len(mappings) != 1 {
		t.Fatalf("expected 1 mapping, got %d", len(mappings))
	}
	if mappings[0].SecretKey != SecretA2AAPIKey {
		t.Errorf("expected SecretKey=%q, got %q", SecretA2AAPIKey, mappings[0].SecretKey)
	}
	if mappings[0].ConfigKey != "api_key" {
		t.Errorf("expected ConfigKey=%q, got %q", "api_key", mappings[0].ConfigKey)
	}
}

func TestIsSecretConfigKey_A2AApiKey(t *testing.T) {
	if !IsSecretConfigKey("api_key") {
		t.Error("expected api_key to be a secret config key")
	}
}

func TestHubProducerSecretKeys(t *testing.T) {
	keys := HubProducerSecretKeys()
	if len(keys) == 0 {
		t.Fatal("HubProducerSecretKeys returned empty slice")
	}
	seen := make(map[string]bool, len(keys))
	for i, k := range keys {
		if seen[k] {
			t.Errorf("duplicate key %q in HubProducerSecretKeys", k)
		}
		seen[k] = true
		if i > 0 && keys[i-1] > k {
			t.Errorf("HubProducerSecretKeys not sorted: %q > %q", keys[i-1], k)
		}
	}
	for plugin, mappings := range PluginSecretKeyMap {
		for _, m := range mappings {
			if !seen[m.SecretKey] {
				t.Errorf("PluginSecretKeyMap[%q] key %q missing from HubProducerSecretKeys", plugin, m.SecretKey)
			}
		}
	}
	for _, ghKey := range []string{SecretGitHubAppPrivateKey, SecretGitHubAppWebhookSecret} {
		if !seen[ghKey] {
			t.Errorf("GitHub App key %q missing from HubProducerSecretKeys", ghKey)
		}
	}
}

func TestLoadPluginConfigFile_FiltersSecretKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugin.yaml")
	p, _ := NewYAMLConfigProvider(path)
	if err := p.Save(context.Background(), map[string]string{
		"bot_token":          "should-stay",
		"TELEGRAM_BOT_TOKEN": "should-be-filtered",
		"telegram_bot_token": "should-be-filtered",
		"DISCORD_BOT_TOKEN":  "should-be-filtered",
		"GCHAT_SIGNING_KEY":  "should-be-filtered",
	}); err != nil {
		t.Fatal(err)
	}

	result, err := LoadPluginConfigFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}

	// bot_token is a plugin-level config key, not a well-known secret constant
	if result["bot_token"] != "should-stay" {
		t.Errorf("bot_token should be preserved: got %q", result["bot_token"])
	}

	for _, key := range []string{
		"TELEGRAM_BOT_TOKEN", "telegram_bot_token",
		"DISCORD_BOT_TOKEN", "GCHAT_SIGNING_KEY",
	} {
		if _, ok := result[key]; ok {
			t.Errorf("secret key %q should have been filtered", key)
		}
	}
}

func TestCreatePluginConfigFile_DoesNotWriteDefaults(t *testing.T) {
	for _, pluginName := range []string{"teams", "slack", "discord", "telegram"} {
		t.Run(pluginName, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "scion-"+pluginName+".yaml")
			if err := CreatePluginConfigFile(pluginName, path); err != nil {
				t.Fatalf("CreatePluginConfigFile(%q) failed: %v", pluginName, err)
			}

			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile(%q) failed: %v", path, err)
			}
			wantHeader := "# Scion plugin configuration for " + pluginName + "\n"
			if string(raw) != wantHeader {
				t.Errorf("file content = %q, want %q", string(raw), wantHeader)
			}

			p, err := NewYAMLConfigProvider(path)
			if err != nil {
				t.Fatalf("NewYAMLConfigProvider failed: %v", err)
			}
			loaded, err := p.Load(context.Background())
			if err != nil {
				t.Fatalf("Load() failed: %v", err)
			}
			if len(loaded) != 0 {
				t.Errorf("expected empty config map from newly created file, got %v", loaded)
			}

			merged, err := LoadPluginConfigFile(path, nil)
			if err != nil {
				t.Fatalf("LoadPluginConfigFile() failed: %v", err)
			}
			if len(merged) != 0 {
				t.Errorf("expected empty merged config map, got %v", merged)
			}
		})
	}
}

func TestLoadPluginConfigFile_PreservesExistingStoredDBPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scion-teams.yaml")
	existing := "# Scion plugin configuration for teams\ndb_path: \"~/.scion/scion-teams.db\"\n"
	if err := os.WriteFile(path, []byte(existing), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	got, err := LoadPluginConfigFile(path, nil)
	if err != nil {
		t.Fatalf("LoadPluginConfigFile failed: %v", err)
	}
	if got["db_path"] != "~/.scion/scion-teams.db" {
		t.Errorf("db_path = %q, want %q", got["db_path"], "~/.scion/scion-teams.db")
	}
}

func TestRemovePluginFromSettings_RemovesBrokerEntryAndMessageBrokerType(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(scionDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	if err := AddPluginToSettings("telegram", "~/.scion/scion-telegram.yaml"); err != nil {
		t.Fatalf("AddPluginToSettings(telegram): %v", err)
	}
	if err := AddPluginToSettings("discord", "~/.scion/scion-discord.yaml"); err != nil {
		t.Fatalf("AddPluginToSettings(discord): %v", err)
	}
	if err := AddPluginToMessageBrokerTypes("telegram"); err != nil {
		t.Fatalf("AddPluginToMessageBrokerTypes(telegram): %v", err)
	}
	if err := AddPluginToMessageBrokerTypes("discord"); err != nil {
		t.Fatalf("AddPluginToMessageBrokerTypes(discord): %v", err)
	}

	if err := RemovePluginFromSettings("telegram"); err != nil {
		t.Fatalf("RemovePluginFromSettings(telegram): %v", err)
	}

	vs, err := LoadSingleFileVersioned(scionDir)
	if err != nil {
		t.Fatalf("LoadSingleFileVersioned: %v", err)
	}
	if _, exists := vs.Server.Plugins.Broker["telegram"]; exists {
		t.Error("expected telegram to be removed from server.plugins.broker")
	}
	if _, exists := vs.Server.Plugins.Broker["discord"]; !exists {
		t.Error("expected discord to be preserved in server.plugins.broker")
	}
	for _, typ := range vs.Server.MessageBroker.Types {
		if typ == "telegram" {
			t.Errorf("expected telegram to be stripped from server.message_broker.types, got %v", vs.Server.MessageBroker.Types)
		}
	}
	foundDiscord := false
	for _, typ := range vs.Server.MessageBroker.Types {
		if typ == "discord" {
			foundDiscord = true
		}
	}
	if !foundDiscord {
		t.Errorf("expected discord to remain in server.message_broker.types, got %v", vs.Server.MessageBroker.Types)
	}
}

func TestRemovePluginFromSettings_IdempotentWhenMissing(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(scionDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Missing settings.yaml should succeed without creating the file.
	if err := RemovePluginFromSettings("telegram"); err != nil {
		t.Fatalf("RemovePluginFromSettings on missing file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(scionDir, "settings.yaml")); !os.IsNotExist(err) {
		t.Fatalf("expected settings.yaml not to be created, stat err = %v", err)
	}

	// Removing an absent plugin from an existing settings.yaml should be a no-op.
	if err := AddPluginToSettings("discord", "~/.scion/scion-discord.yaml"); err != nil {
		t.Fatalf("AddPluginToSettings(discord): %v", err)
	}
	if err := RemovePluginFromSettings("telegram"); err != nil {
		t.Fatalf("RemovePluginFromSettings(absent): %v", err)
	}
	vs, err := LoadSingleFileVersioned(scionDir)
	if err != nil {
		t.Fatalf("LoadSingleFileVersioned: %v", err)
	}
	if _, exists := vs.Server.Plugins.Broker["discord"]; !exists {
		t.Error("expected discord to remain intact")
	}
}
