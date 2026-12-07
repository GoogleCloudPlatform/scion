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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegisterLayer1Classifier_FailClosedWhenUnregistered(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	// Save and clear the classifier so we test the unregistered fail-closed path.
	layer1ClassifierMu.RLock()
	prev := layer1Classifier
	layer1ClassifierMu.RUnlock()
	RegisterLayer1Classifier(nil)
	t.Cleanup(func() { RegisterLayer1Classifier(prev) })

	// Layer-0 keys must still load.
	t.Setenv("SCION_SERVER_HUB_PORT", "9123")
	t.Setenv("SCION_SERVER_MODE", "hosted")
	t.Setenv("SCION_SERVER_LOG_LEVEL", "debug")

	// Layer-1 keys must be dropped.
	t.Setenv("SCION_SERVER_HUB_ADMINEMAILS", "admin@example.com")
	t.Setenv("SCION_SERVER_DEFAULTMODEL", "gemini-2.5-pro")
	t.Setenv("SCION_SERVER_TELEMETRY_ENABLED", "true")
	t.Setenv("SCION_SERVER_AUTH_DEFAULTUSERROLE", "viewer")

	// Unknown / unclassified keys must also be dropped (fail closed).
	t.Setenv("SCION_SERVER_UNKNOWN_SETTING", "secret")

	envK := LoadEnvKoanf()
	assert.Equal(t, int64(9123), envK.Get("server.hub.port"))
	assert.Equal(t, "hosted", envK.String("server.mode"))
	assert.Equal(t, "debug", envK.String("server.log_level"))
	assert.False(t, envK.Exists("server.hub.admin_emails"))
	assert.False(t, envK.Exists("default_model"))
	assert.False(t, envK.Exists("telemetry.enabled"))
	assert.False(t, envK.Exists("server.auth.default_user_role"))
	assert.False(t, envK.Exists("server.unknown.setting"))

	gc, err := LoadGlobalConfig(t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, 9123, gc.Hub.Port)
	assert.Equal(t, "hosted", gc.Mode)
	assert.Equal(t, "debug", gc.LogLevel)
	assert.Empty(t, gc.Hub.AdminEmails)
	assert.Empty(t, gc.Auth.DefaultUserRole)
	assert.Nil(t, gc.TelemetryConfig)

	assert.Equal(t, "server.hub.port", serverEnvToVersionedKey("SCION_SERVER_HUB_PORT"))
	assert.Empty(t, serverEnvToVersionedKey("SCION_SERVER_HUB_ADMINEMAILS"))
	assert.Empty(t, serverEnvToVersionedKey("SCION_SERVER_UNKNOWN_SETTING"))
}

func TestLayer1ServerEnv_DirectInertAndFormatting(t *testing.T) {
	isLayer1 := func(p string) bool { return !IsLayer0Key(p) }
	isSeedable := func(p string) bool {
		return p != "telemetry.enforced"
	}

	environ := []string{
		"SCION_SERVER_HUB_PORT=8080",                         // Layer-0: allowed
		"SCION_SERVER_BASE_URL=https://hub.example.com",      // Layer-0 direct: allowed
		"SCION_SERVER_HUB_ADMINEMAILS=",                      // empty: treated as unset
		"SCION_SERVER_HUB_ADMIN_EMAILS=a@example.com",        // Layer-1 alias
		"SCION_SERVER_AUTH_AUTHORIZEDDOMAINS=example.com",    // Layer-1 canonical
		"SCION_SERVER_HUB_PUBLICURL=https://pub.example.com", // Layer-1 inert
		"SCION_SERVER_ADMIN_MODE=true",                       // Layer-1 direct
		"SCION_SERVER_MAINTENANCE_MESSAGE=back soon",         // Layer-1 direct
		"SCION_SERVER_TELEMETRY_ENFORCED=true",               // Layer-1 non-seedable
		"SCION_SERVER_PROFILES_FOO_IMAGE=img:latest",         // Layer-1 residue
		"HOME=/tmp",
	}

	got := Layer1ServerEnv(environ, isLayer1, isSeedable)
	require.Len(t, got, 7)

	byName := make(map[string]Layer1EnvViolation, len(got))
	for _, v := range got {
		byName[v.Name] = v
	}

	assert.Equal(t, Layer1EnvViolation{
		Name:     "SCION_SERVER_ADMIN_MODE",
		Path:     "maintenance",
		SeedName: "",
		Hint:     "Admin → Maintenance",
	}, byName["SCION_SERVER_ADMIN_MODE"])

	assert.Equal(t, Layer1EnvViolation{
		Name:     "SCION_SERVER_MAINTENANCE_MESSAGE",
		Path:     "maintenance",
		SeedName: "",
		Hint:     "Admin → Maintenance",
	}, byName["SCION_SERVER_MAINTENANCE_MESSAGE"])

	assert.Equal(t, Layer1EnvViolation{
		Name:     "SCION_SERVER_HUB_ADMIN_EMAILS",
		Path:     "server.hub.admin_emails",
		SeedName: "SCION_SEED_SERVER_HUB_ADMINEMAILS",
		Hint:     "locked out? run `scion admin promote --email <you>`",
	}, byName["SCION_SERVER_HUB_ADMIN_EMAILS"])

	assert.Equal(t, Layer1EnvViolation{
		Name:     "SCION_SERVER_AUTH_AUTHORIZEDDOMAINS",
		Path:     "server.auth.authorized_domains",
		SeedName: "SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS",
		Hint:     "note: a value saved in the Web UI now takes effect",
	}, byName["SCION_SERVER_AUTH_AUTHORIZEDDOMAINS"])

	assert.Equal(t, Layer1EnvViolation{
		Name:     "SCION_SERVER_HUB_PUBLICURL",
		Path:     PublicURLKey,
		SeedName: "SCION_SEED_SERVER_HUB_ENDPOINT",
	}, byName["SCION_SERVER_HUB_PUBLICURL"])

	assert.Equal(t, Layer1EnvViolation{
		Name:     "SCION_SERVER_TELEMETRY_ENFORCED",
		Path:     "telemetry.enforced",
		SeedName: "",
	}, byName["SCION_SERVER_TELEMETRY_ENFORCED"])

	assert.Equal(t, Layer1EnvViolation{
		Name:     "SCION_SERVER_PROFILES_FOO_IMAGE",
		Path:     "profiles.foo.image",
		SeedName: "SCION_SEED_PROFILES_FOO_IMAGE",
	}, byName["SCION_SERVER_PROFILES_FOO_IMAGE"])

	assert.Nil(t, FormatLayer1EnvError(nil))

	err := FormatLayer1EnvError(got)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "7 environment variables set Hub operational (Layer-1) settings")
	assert.Contains(t, msg, "SCION_SERVER_HUB_ADMIN_EMAILS → rename to SCION_SEED_SERVER_HUB_ADMINEMAILS")
	assert.Contains(t, msg, "scion admin promote --email <you>")
	assert.Contains(t, msg, "SCION_SERVER_AUTH_AUTHORIZEDDOMAINS → rename to SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS")
	assert.Contains(t, msg, "SCION_SERVER_TELEMETRY_ENFORCED → no seed equivalent; set it in the Web UI or Admin API")
	assert.Contains(t, msg, "SCION_SERVER_ADMIN_MODE → no seed equivalent; set it in the Web UI or Admin API (Admin → Maintenance)")
	// Never leak env var values.
	for _, secret := range []string{"a@example.com", "back soon", "img:latest", "https://pub.example.com"} {
		assert.False(t, strings.Contains(msg, secret), "error must not leak value %q", secret)
	}
}

func TestServerEnvToVersionedKey_DropsSeedExcludedAndTopLevelLayer1(t *testing.T) {
	// Register a Layer-1 classifier and seed-excluded keys (mirroring opsettings.init)
	// to verify serverEnvToVersionedKey drops both top-level Layer-1 table entries
	// and multi-word seed-excluded keys rather than falling through to residue.
	RegisterLayer1Classifier(func(path string) bool {
		return path == "default_model" ||
			path == "telemetry.enabled" ||
			path == "telemetry.enforced" ||
			strings.HasPrefix(path, "telemetry.analytics_export")
	})
	RegisterLayer1SeedExcludedKeys([]string{
		"telemetry.enforced",
		"telemetry.analytics_export",
		"telemetry.analytics_export.batch_size",
	})
	t.Cleanup(func() {
		RegisterLayer1Classifier(nil)
		RegisterLayer1SeedExcludedKeys(nil)
	})

	assert.Equal(t, "server.hub.port", serverEnvToVersionedKey("SCION_SERVER_HUB_PORT"))
	for _, name := range []string{
		"SCION_SERVER_DEFAULTMODEL",
		"SCION_SERVER_TELEMETRY_ENABLED",
		"SCION_SERVER_TELEMETRY_ENFORCED",
		"SCION_SERVER_TELEMETRY_ANALYTICS_EXPORT",
		"SCION_SERVER_TELEMETRY_ANALYTICS_EXPORT_BATCH_SIZE",
		"SCION_SERVER_TELEMETRY_ANALYTICSEXPORT_BATCHSIZE",
	} {
		assert.Empty(t, serverEnvToVersionedKey(name), "serverEnvToVersionedKey(%s) must be empty", name)
		rest := strings.TrimPrefix(name, serverEnvPrefix)
		assert.Empty(t, serverEnvToOpsettingsKey(rest), "serverEnvToOpsettingsKey(%s) must be empty", rest)
		assert.Empty(t, envKeyToConfigKey(rest), "envKeyToConfigKey(%s) must be empty", rest)
	}
}
