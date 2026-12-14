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
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func openFileSQLiteStore(t *testing.T, dbPath string) store.Store {
	t.Helper()
	client, err := entc.OpenSQLite("file:"+dbPath+"?cache=shared", entc.PoolConfig{})
	require.NoError(t, err)
	st := entadapter.NewCompositeStore(client)
	require.NoError(t, st.Migrate(context.Background()))
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// TestInitOperationalSettings_NotificationSecrets_LegacyMigrationAndPreflight
// starts from a pre-upgrade legacy hub_settings["notifications"] row on SQLite
// (no channel IDs, plaintext secrets across all 5 channel types), verifies
// preflight flags it as a warning without leaking secret values, runs
// initOperationalSettings to migrate into LocalBackend, verifies ChannelRegistry
// loads all 5 channels, verifies reboot idempotency, and verifies preflight is
// clean after migration.
func TestInitOperationalSettings_NotificationSecrets_LegacyMigrationAndPreflight(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	prevConfigPath := serverConfigPath
	serverConfigPath = ""
	t.Cleanup(func() { serverConfigPath = prevConfigPath })

	dbPath := filepath.Join(globalDir, "hub.db")
	st := openFileSQLiteStore(t, dbPath)
	settingStore := st.(store.HubSettingStore)

	secrets := []string{
		"https://hooks.slack.com/services/T00/B00/SQLITELEGACYSLACK",
		"https://discord.com/api/webhooks/123/SQLITELEGACYDISCORD",
		"https://example.invalid/webhook/SQLITELEGACYURL",
		"Authorization: Bearer SQLITELEGACYHDR",
		"sqlite-legacy-teams-secret",
		"sqlite-legacy-smtp-password",
	}
	legacyDoc := opsettings.NotificationsSettings{
		NotificationChannels: []config.V1NotificationChannelConfig{
			{Type: "slack", Params: map[string]string{"channel": "#ops", "webhook_url": secrets[0]}},
			{Type: "discord", Params: map[string]string{"username": "scion", "webhook_url": secrets[1]}},
			{Type: "webhook", Params: map[string]string{"method": "POST", "url": secrets[2], "headers": secrets[3]}},
			{Type: "teams", Params: map[string]string{"app_id": "app-1", "tenant_id": "t-1", "conversation_id": "c-1", "service_url": "https://smba.trafficmanager.net/amer/", "app_secret": secrets[4]}},
			{Type: "email", Params: map[string]string{"host": "smtp.example.test", "port": "587", "from": "a@example.test", "to": "b@example.test", "password": secrets[5]}},
		},
	}
	legacyRaw, err := json.Marshal(legacyDoc)
	require.NoError(t, err)
	_, err = settingStore.UpsertHubSetting(ctx, "notifications", legacyRaw, "admin", -1, opsettings.OriginManaged)
	require.NoError(t, err)

	// Step 1: Preflight before upgrade flags unmigrated plaintext (warning, non-blocking, zero secret values).
	repBefore, err := preflightRun(ctx, preflightOptions{dbFlag: dbPath})
	require.NoError(t, err)
	assert.Equal(t, 0, repBefore.Blocking)
	var foundPlaintext bool
	for _, f := range repBefore.Findings {
		if f.Code == preflight.NotificationSecretsCheckName+".plaintext_params" {
			foundPlaintext = true
			assert.Equal(t, preflight.SeverityWarn, f.Severity)
			assert.Len(t, f.Subjects, 6)
		}
	}
	require.True(t, foundPlaintext, "expected preflight plaintext_params warning before migration; findings=%+v", repBefore.Findings)
	repBeforeJSON, err := json.Marshal(repBefore)
	require.NoError(t, err)
	for _, sv := range secrets {
		assert.NotContains(t, string(repBeforeJSON), sv, "preflight report must never leak secret values")
	}

	// Step 2: Hub boot 1 runs startup migration before ApplySnapshot.
	const hubID = "hub-sqlite-legacy"
	lb := secret.NewLocalBackend(st, hubID, "")
	srv1, err := hub.New(hub.ServerConfig{HubID: hubID, SecretBackend: lb}, st)
	require.NoError(t, err)
	require.NoError(t, initOperationalSettings(ctx, &config.GlobalConfig{}, srv1, st, globalDir))

	rowAfter1, err := settingStore.GetHubSetting(ctx, "notifications")
	require.NoError(t, err)
	assert.Equal(t, opsettings.OriginManaged, rowAfter1.Origin, "managed origin must be preserved")
	for _, sv := range secrets {
		assert.NotContains(t, string(rowAfter1.Value), sv, "migrated hub_settings must not retain plaintext secret")
	}

	var migratedDoc opsettings.NotificationsSettings
	require.NoError(t, json.Unmarshal(rowAfter1.Value, &migratedDoc))
	require.Len(t, migratedDoc.NotificationChannels, 5)
	for _, ch := range migratedDoc.NotificationChannels {
		assert.NotEmpty(t, ch.ID)
	}
	assert.Equal(t, "#ops", migratedDoc.NotificationChannels[0].Params["channel"])
	assert.Equal(t, "POST", migratedDoc.NotificationChannels[2].Params["method"])

	// OperationalSettings snapshot reflects all 5 migrated channels and their secret versions.
	snap1 := srv1.GetOperationalSettings().Snapshot()
	require.Len(t, snap1.NotificationChannels, 5)
	assert.Len(t, snap1.NotificationSecretVersions, 5)
	slackMeta, err := lb.GetMeta(ctx, "notif_channel__"+migratedDoc.NotificationChannels[0].ID+"__webhook_url", store.ScopeHub, hubID)
	require.NoError(t, err)
	assert.Equal(t, store.SecretTypeInternal, slackMeta.SecretType)

	// Step 3: Hub boot 2 (reboot) is an idempotent no-op (revision unchanged).
	revAfter1 := rowAfter1.Revision
	srv2, err := hub.New(hub.ServerConfig{HubID: hubID, SecretBackend: lb}, st)
	require.NoError(t, err)
	require.NoError(t, initOperationalSettings(ctx, &config.GlobalConfig{}, srv2, st, globalDir))
	rowAfter2, err := settingStore.GetHubSetting(ctx, "notifications")
	require.NoError(t, err)
	assert.Equal(t, revAfter1, rowAfter2.Revision, "second boot must be a no-op")
	assert.Len(t, srv2.GetOperationalSettings().Snapshot().NotificationChannels, 5)

	// Step 4: Preflight after migration reports zero notification_secrets findings.
	repAfter, err := preflightRun(ctx, preflightOptions{dbFlag: dbPath})
	require.NoError(t, err)
	for _, f := range repAfter.Findings {
		assert.NotEqual(t, preflight.NotificationSecretsCheckName, f.Check, "unexpected post-migration finding: %+v", f)
	}
}

// TestInitOperationalSettings_NotificationSecrets_SeedThenRebootIdempotent
// verifies that seeding notification channels from settings.yaml extracts
// sensitive params into SecretBackend before writing hub_settings, produces
// deterministic channel IDs so subsequent restarts with the same settings.yaml
// are a true no-op (zero revision bump and zero secret version churn), and
// never overwrites an admin-managed row.
func TestInitOperationalSettings_NotificationSecrets_SeedThenRebootIdempotent(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	const slackSecret = "https://hooks.slack.com/services/T99/B99/SEEDSETTINGSYAML"
	settingsPath := filepath.Join(globalDir, "settings.yaml")
	require.NoError(t, os.WriteFile(settingsPath, []byte(`schema_version: "1"
server:
  notification_channels:
    - type: slack
      params:
        channel: "#seed-ops"
        webhook_url: "`+slackSecret+`"
`), 0o600))

	prevConfigPath := serverConfigPath
	serverConfigPath = settingsPath
	t.Cleanup(func() { serverConfigPath = prevConfigPath })

	st := newTestStore(t)
	settingStore := st.(store.HubSettingStore)
	const hubID = "hub-sqlite-seed"
	lb := secret.NewLocalBackend(st, hubID, "")

	// Boot 1: seeds stripped notifications row + extracts secret into LocalBackend.
	srv1, err := hub.New(hub.ServerConfig{HubID: hubID, SecretBackend: lb}, st)
	require.NoError(t, err)
	require.NoError(t, initOperationalSettings(ctx, &config.GlobalConfig{}, srv1, st, globalDir))

	row1, err := settingStore.GetHubSetting(ctx, "notifications")
	require.NoError(t, err)
	assert.Equal(t, opsettings.OriginSeeded, row1.Origin)
	assert.NotContains(t, string(row1.Value), slackSecret, "plaintext must never land in hub_settings")

	var doc1 opsettings.NotificationsSettings
	require.NoError(t, json.Unmarshal(row1.Value, &doc1))
	require.Len(t, doc1.NotificationChannels, 1)
	assert.Equal(t, "seed-0-slack", doc1.NotificationChannels[0].ID)
	assert.Equal(t, "#seed-ops", doc1.NotificationChannels[0].Params["channel"])
	assert.NotContains(t, doc1.NotificationChannels[0].Params, "webhook_url")
	assert.Equal(t, 1, doc1.SecretVersions["seed-0-slack"]["webhook_url"])
	assert.Len(t, srv1.GetOperationalSettings().Snapshot().NotificationChannels, 1)

	// Boot 2 (unchanged settings.yaml): revision and secret version stay 1 (no-op).
	srv2, err := hub.New(hub.ServerConfig{HubID: hubID, SecretBackend: lb}, st)
	require.NoError(t, err)
	require.NoError(t, initOperationalSettings(ctx, &config.GlobalConfig{}, srv2, st, globalDir))

	row2, err := settingStore.GetHubSetting(ctx, "notifications")
	require.NoError(t, err)
	assert.Equal(t, row1.Revision, row2.Revision, "unchanged settings.yaml must not rewrite hub_settings")
	meta, err := lb.GetMeta(ctx, "notif_channel__seed-0-slack__webhook_url", store.ScopeHub, hubID)
	require.NoError(t, err)
	assert.Equal(t, 1, meta.Version, "unchanged settings.yaml must not churn secret versions")

	// Boot 3 (row becomes admin-managed): seed extraction must not overwrite managed row or secret.
	managedDoc, err := json.Marshal(opsettings.NotificationsSettings{
		NotificationChannels: []config.V1NotificationChannelConfig{
			{ID: "admin-slack", Type: "slack", Params: map[string]string{"channel": "#admin"}},
		},
		SecretVersions: map[string]map[string]int{
			"admin-slack": {"webhook_url": 1},
		},
	})
	require.NoError(t, err)
	_, err = settingStore.UpsertHubSetting(ctx, "notifications", managedDoc, "admin", row2.Revision, opsettings.OriginManaged)
	require.NoError(t, err)

	srv3, err := hub.New(hub.ServerConfig{HubID: hubID, SecretBackend: lb}, st)
	require.NoError(t, err)
	require.NoError(t, initOperationalSettings(ctx, &config.GlobalConfig{}, srv3, st, globalDir))

	row3, err := settingStore.GetHubSetting(ctx, "notifications")
	require.NoError(t, err)
	assert.Equal(t, opsettings.OriginManaged, row3.Origin)
	assert.JSONEq(t, string(managedDoc), string(row3.Value))
}
