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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/maintenanceoperation"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/secret/secretenvelope"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var keysStatusTestNow = time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)

// keysStatusDBFixture creates a migrated SQLite hub database holding one
// secret the keyring at path reads and one it cannot, and returns its path
// and store.
func keysStatusDBFixture(t *testing.T, home, keyringPath string) (string, store.Store) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(home, ".scion", "keys-status.db")
	client, err := entc.OpenSQLite("file:"+dbPath+"?cache=shared", entc.PoolConfig{})
	require.NoError(t, err)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })
	require.NoError(t, migrateHubStore(ctx, cs, false))

	k, err := keyring.LoadFile(keyringPath)
	require.NoError(t, err)
	c, err := secret.NewValueCipher(k)
	require.NoError(t, err)
	readable, err := c.Encrypt("cmd-keys-synthetic-payload")
	require.NoError(t, err)
	foreign, err := secret.NewLegacyValueCipher("test-only-some-other-secret").Encrypt("cmd-keys-synthetic-foreign")
	require.NoError(t, err)
	for _, row := range []*store.Secret{
		{ID: "7c1e3d2a-6b5c-4d4e-9f30-00000000b001", Key: "CMD_KEYS_READABLE", EncryptedValue: readable},
		{ID: "7c1e3d2a-6b5c-4d4e-9f30-00000000b002", Key: "CMD_KEYS_FOREIGN", EncryptedValue: foreign},
	} {
		row.Scope, row.ScopeID, row.SecretType = store.ScopeUser, "cmd-keys-user", store.SecretTypeEnvironment
		_, err := cs.UpsertSecret(ctx, row)
		require.NoError(t, err)
	}
	return dbPath, cs
}

// status --format json prints the versioned report LocalKeyStatus builds
// for the same file and database, field for field, from a read-only
// database, with no key material or record identifier.
func TestServerKeysStatus_JSONMatchesBuilder(t *testing.T) {
	home := keysTestEnv(t)
	path := writeCmdKeyring(t, nil)
	dbPath, st := keysStatusDBFixture(t, home, path)
	old := keysStatusNow
	keysStatusNow = func() time.Time { return keysStatusTestNow }
	t.Cleanup(func() { keysStatusNow = old })
	outputFormat = "json"

	out, stderr, code, err := runKeysSplit(t, "status", "--keyring-file", path, "--db", dbPath)
	require.NoError(t, err, out+stderr)
	require.Equal(t, 0, code)
	assert.Contains(t, stderr, "Warning:")
	assert.Contains(t, stderr, entadapter.SecretHubIDMigrationKey)
	assertNoCmdKRSecret(t, stderr)

	var got hub.KeyStatusReport
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, hub.KeyStatusReportVersion, got.ReportVersion)
	assert.Equal(t, hub.KeyStatusSourceLocal, got.Instance.Source)
	assert.Equal(t, "gen1", got.Signing.ActiveID)
	assert.True(t, got.Audit.Ran)
	assert.Equal(t, 2, got.Audit.Scanned)
	assert.Equal(t, 1, got.Audit.Unreadable)
	assert.Nil(t, got.MaterialDigest)
	assert.Equal(t, hub.KeyStatusAuditFresh, got.Audit.Scope)
	require.NotNil(t, got.Audit.CompletedAt)

	k, err := keyring.LoadFile(path)
	require.NoError(t, err)
	c, err := secret.NewValueCipher(k)
	require.NoError(t, err)
	want, err := hub.LocalKeyStatus(context.Background(), k, c, st, keysStatusTestNow)
	require.NoError(t, err)
	// Each run's audit has its own completion time.
	want.Audit.CompletedAt, got.Audit.CompletedAt = nil, nil
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, string(wantJSON), string(gotJSON))

	assertNoCmdKRSecret(t, out)
	for _, s := range []string{"7c1e3d2a-6b5c-4d4e-9f30-00000000b001", "7c1e3d2a-6b5c-4d4e-9f30-00000000b002", "CMD_KEYS_READABLE", "CMD_KEYS_FOREIGN", "cmd-keys-synthetic"} {
		assert.NotContains(t, out, s)
	}
}

// The text output names the omitted digest; --no-store reports the
// keyring without opening any database.
func TestServerKeysStatus_TextAndNoStore(t *testing.T) {
	keysTestEnv(t)
	path := writeCmdKeyring(t, nil)

	out, code, err := runKeys(t, "status", "--keyring-file", path, "--no-store")
	require.NoError(t, err, out)
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "Keyring: source file, revision cmd-test-rev")
	assert.Contains(t, out, "Audit: not run (no database")
	assert.Contains(t, out, "Encryption policy: none")
	assert.Contains(t, out, "Material digest: omitted (pending_legacy_independence)")
	assertNoCmdKRSecret(t, out)
}

// A missing database is a failure (exit 1) and is never created: the
// database is opened read only.
func TestServerKeysStatus_MissingDatabaseNotCreated(t *testing.T) {
	home := keysTestEnv(t)
	dbPath := filepath.Join(home, ".scion", "absent.db")
	_, code, err := runKeys(t, "status", "--keyring-file", writeCmdKeyring(t, nil), "--db", dbPath)
	require.Error(t, err)
	assert.Equal(t, keysExitFailure, code)
	_, statErr := os.Stat(dbPath)
	assert.True(t, os.IsNotExist(statErr), "the read-only open must not create the database")
}

// An invalid keyring file is exit 2 before any database is opened.
func TestServerKeysStatus_InvalidKeyringIsExit2(t *testing.T) {
	keysTestEnv(t)
	path := writeCmdKeyring(t, func(doc map[string]any) {
		doc["encryption"].(map[string]any)["write_format"] = "v2"
	})
	_, code, err := runKeys(t, "status", "--keyring-file", path, "--no-store")
	require.Error(t, err)
	assert.Equal(t, keysExitInvalid, code)
}

// Status exits 0 whenever it produced a report,
// a NOT READY one included; readiness is report content, not a failure.
func TestServerKeysStatus_NotReadyReportIsExit0(t *testing.T) {
	keysTestEnv(t)
	past := func(d time.Duration) string { return keysStatusTestNow.Add(d).Format(time.RFC3339) }
	path := writeCmdKeyring(t, func(doc map[string]any) {
		doc["signing"].(map[string]any)["keys"].([]any)[1] = map[string]any{
			"id": "gen1", "secret": cmdKRGen1Secret, "sign_until": past(-2 * time.Hour), "verify_until": past(-time.Hour),
		}
	})
	old := keysStatusNow
	keysStatusNow = func() time.Time { return keysStatusTestNow }
	t.Cleanup(func() { keysStatusNow = old })
	outputFormat = "json"

	out, code, err := runKeys(t, "status", "--keyring-file", path, "--no-store")
	require.NoError(t, err, out)
	assert.Equal(t, 0, code)
	var got hub.KeyStatusReport
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, []string{"signing_issuance_closed"}, got.Readiness.Reasons)
}

// In legacy mode status says which secret its audit
// uses; without one it audits as a Hub without a secret does.
func TestServerKeysStatus_LegacyModeAuditNote(t *testing.T) {
	home := keysTestEnv(t)
	dbPath, _ := keysStatusDBFixture(t, home, writeCmdKeyring(t, nil))

	out, code, err := runKeys(t, "status", "--db", dbPath)
	require.NoError(t, err, out)
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "no session secret in this environment")
	assert.Contains(t, out, "this audit assumes the Hub also runs without a session secret; if the Hub was started with --session-secret, counts may differ")
	assert.Contains(t, out, "--session-secret")
	assert.Contains(t, out, "Keyring: source legacy")
	assert.Contains(t, out, "Audit (fresh")

	t.Setenv(sessionSecretEnv, "test-only-cmd-other-legacy-secret")
	out, code, err = runKeys(t, "status", "--db", dbPath)
	require.NoError(t, err, out)
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "the audit uses the session secret from "+sessionSecretEnv)
	assert.Contains(t, out, "Audit (fresh")
	assert.NotContains(t, out, "test-only-cmd-other-legacy-secret")
}

// openKeysTestDB creates a migrated SQLite hub database at dbPath and returns
// its composite store.
func openKeysTestDB(t *testing.T, dbPath string) *entadapter.CompositeStore {
	t.Helper()
	ctx := context.Background()
	client, err := entc.OpenSQLite("file:"+dbPath+"?cache=shared", entc.PoolConfig{})
	require.NoError(t, err)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })
	require.NoError(t, migrateHubStore(ctx, cs, false))
	require.NoError(t, cs.SeedMaintenanceOperations(ctx))
	return cs
}

func setSecretMigrationStatus(t *testing.T, cs *entadapter.CompositeStore, status string) {
	t.Helper()
	ctx := context.Background()
	op, err := cs.GetMaintenanceOperation(ctx, entadapter.SecretHubIDMigrationKey)
	require.NoError(t, err)
	op.Status = status
	require.NoError(t, cs.UpdateMaintenanceOperation(ctx, op))
}

func TestServerKeysCheck_MigrationReaderKeyGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("refuses when v1 reader key is missing and migration is incomplete", func(t *testing.T) {
		home := keysTestEnv(t)
		path := writeCmdKeyring(t, nil)
		dbPath := filepath.Join(home, ".scion", "guard-v1.db")
		cs := openKeysTestDB(t, dbPath)

		foreign, err := secret.NewLegacyValueCipher("test-only-dropped-v1-secret").Encrypt("guard-secret-payload")
		require.NoError(t, err)
		_, err = cs.UpsertSecret(ctx, &store.Secret{
			ID:             "7c1e3d2a-6b5c-4d4e-9f30-00000000c001",
			Key:            "GUARD_DROPPED_V1",
			Scope:          store.ScopeUser,
			ScopeID:        "guard-user",
			SecretType:     store.SecretTypeEnvironment,
			EncryptedValue: foreign,
		})
		require.NoError(t, err)

		out, code, err := runKeys(t, "check", "--keyring-file", path, "--db", dbPath)
		require.Error(t, err)
		assert.Equal(t, keysExitInvalid, code)
		assert.Contains(t, err.Error(), entadapter.SecretHubIDMigrationKey)
		assert.Contains(t, err.Error(), "decrypt_failed=1")
		assert.Contains(t, err.Error(), "keep every reader key")
		assertNoCmdKRSecret(t, out+err.Error())
		for _, forbidden := range []string{"test-only-dropped-v1-secret", "guard-secret-payload", "GUARD_DROPPED_V1", "7c1e3d2a-6b5c-4d4e-9f30-00000000c001"} {
			assert.NotContains(t, out+err.Error(), forbidden)
		}

		// --no-store bypasses the database check.
		out, code, err = runKeys(t, "check", "--keyring-file", path, "--db", dbPath, "--no-store")
		require.NoError(t, err, out)
		assert.Equal(t, 0, code)
		assert.Contains(t, out, "Keyring file is valid")

		// Once migration is marked completed, check passes cleanly.
		setSecretMigrationStatus(t, cs, store.MaintenanceStatusCompleted)
		out, code, err = runKeys(t, "check", "--keyring-file", path, "--db", dbPath)
		require.NoError(t, err, out)
		assert.Equal(t, 0, code)
		assert.Contains(t, out, "Keyring file is valid")
	})

	t.Run("refuses when v2 reader key ID is missing and migration is incomplete", func(t *testing.T) {
		home := keysTestEnv(t)
		path := writeCmdKeyring(t, nil)
		dbPath := filepath.Join(home, ".scion", "guard-v2.db")
		cs := openKeysTestDB(t, dbPath)

		v2Missing := secretenvelope.FormatV2Value("dropped-kid", []byte("0123456789abcdef0123456789abcdef"))
		_, err := cs.UpsertSecret(ctx, &store.Secret{
			ID:             "7c1e3d2a-6b5c-4d4e-9f30-00000000c002",
			Key:            "GUARD_DROPPED_V2",
			Scope:          store.ScopeUser,
			ScopeID:        "guard-user",
			SecretType:     store.SecretTypeEnvironment,
			EncryptedValue: v2Missing,
		})
		require.NoError(t, err)

		out, code, err := runKeys(t, "check", "--keyring-file", path, "--db", dbPath)
		require.Error(t, err)
		assert.Equal(t, keysExitInvalid, code)
		assert.Contains(t, err.Error(), "unknown_key_id=1")
		assert.Contains(t, err.Error(), entadapter.SecretHubIDMigrationKey)
		assertNoCmdKRSecret(t, out+err.Error())
		assert.NotContains(t, out+err.Error(), "GUARD_DROPPED_V2")
	})

	t.Run("passes cleanly when all stored values are readable even if migration is pending", func(t *testing.T) {
		home := keysTestEnv(t)
		path := writeCmdKeyring(t, nil)
		dbPath := filepath.Join(home, ".scion", "guard-clean.db")
		cs := openKeysTestDB(t, dbPath)

		k, err := keyring.LoadFile(path)
		require.NoError(t, err)
		c, err := secret.NewValueCipher(k)
		require.NoError(t, err)
		enc, err := c.Encrypt("readable-payload")
		require.NoError(t, err)
		_, err = cs.UpsertSecret(ctx, &store.Secret{
			ID:             "7c1e3d2a-6b5c-4d4e-9f30-00000000c003",
			Key:            "GUARD_READABLE",
			Scope:          store.ScopeUser,
			ScopeID:        "guard-user",
			SecretType:     store.SecretTypeEnvironment,
			EncryptedValue: enc,
		})
		require.NoError(t, err)

		out, code, err := runKeys(t, "check", "--keyring-file", path, "--db", dbPath)
		require.NoError(t, err, out)
		assert.Equal(t, 0, code)
		assert.Contains(t, out, "Keyring file is valid")
		assert.NotContains(t, out, "Warning:")
	})

	t.Run("auto-checks default hub.db when present on disk", func(t *testing.T) {
		home := keysTestEnv(t)
		path := writeCmdKeyring(t, nil)
		defaultDB := filepath.Join(home, ".scion", "hub.db")
		cs := openKeysTestDB(t, defaultDB)

		foreign, err := secret.NewLegacyValueCipher("test-only-dropped-default-db").Encrypt("payload")
		require.NoError(t, err)
		_, err = cs.UpsertSecret(ctx, &store.Secret{
			ID:             "7c1e3d2a-6b5c-4d4e-9f30-00000000c004",
			Key:            "GUARD_DEFAULT_DB",
			Scope:          store.ScopeUser,
			ScopeID:        "guard-user",
			SecretType:     store.SecretTypeEnvironment,
			EncryptedValue: foreign,
		})
		require.NoError(t, err)

		_, code, err := runKeys(t, "check", "--keyring-file", path)
		require.Error(t, err)
		assert.Equal(t, keysExitInvalid, code)
		assert.Contains(t, err.Error(), entadapter.SecretHubIDMigrationKey)
	})

	t.Run("explicit --db pointing to missing file fails with exit 1 without creating it", func(t *testing.T) {
		home := keysTestEnv(t)
		absentDB := filepath.Join(home, ".scion", "absent-check.db")
		_, code, err := runKeys(t, "check", "--keyring-file", writeCmdKeyring(t, nil), "--db", absentDB)
		require.Error(t, err)
		assert.Equal(t, keysExitFailure, code)
		_, statErr := os.Stat(absentDB)
		assert.True(t, os.IsNotExist(statErr))
	})

	t.Run("treats pre-decode completed secret-hub-id-migration row as incomplete until reopened and completed", func(t *testing.T) {
		home := keysTestEnv(t)
		path := writeCmdKeyring(t, nil)
		dbPath := filepath.Join(home, ".scion", "guard-predecode.db")

		client, err := entc.OpenSQLite("file:"+dbPath+"?cache=shared", entc.PoolConfig{})
		require.NoError(t, err)
		cs := entadapter.NewCompositeStore(client)
		t.Cleanup(func() { _ = cs.Close() })
		require.NoError(t, migrateHubStore(ctx, cs, false))

		// Overwrite the secret-hub-id-migration row to match a pre-decode
		// completed row (simulating an upgraded host before the new Hub starts
		// and runs SeedMaintenanceOperations to reopen it).
		now := time.Now().UTC()
		n, err := client.MaintenanceOperation.Update().
			Where(maintenanceoperation.KeyEQ(entadapter.SecretHubIDMigrationKey)).
			SetDescription(entadapter.SecretHubIDMigrationPreDecodeDescription).
			SetStatus(store.MaintenanceStatusCompleted).
			SetStartedAt(now).
			SetCompletedAt(now).
			SetStartedBy("admin@example.com").
			Save(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, n)

		foreign, err := secret.NewLegacyValueCipher("test-only-predecode-dropped-key").Encrypt("predecode-secret-payload")
		require.NoError(t, err)
		_, err = cs.UpsertSecret(ctx, &store.Secret{
			ID:             "7c1e3d2a-6b5c-4d4e-9f30-00000000c005",
			Key:            "GUARD_PREDECODE",
			Scope:          store.ScopeUser,
			ScopeID:        "guard-user",
			SecretType:     store.SecretTypeEnvironment,
			EncryptedValue: foreign,
		})
		require.NoError(t, err)

		// Read-only check must fail closed (exit 2).
		out, code, err := runKeys(t, "check", "--keyring-file", path, "--db", dbPath)
		require.Error(t, err)
		assert.Equal(t, keysExitInvalid, code)
		assert.Contains(t, err.Error(), entadapter.SecretHubIDMigrationKey)
		assert.Contains(t, err.Error(), "completed (pre-decode)")
		assert.Contains(t, err.Error(), "decrypt_failed=1")
		assertNoCmdKRSecret(t, out+err.Error())

		// Read-only status must emit a warning.
		out, code, err = runKeys(t, "status", "--keyring-file", path, "--db", dbPath)
		require.NoError(t, err, out)
		assert.Equal(t, 0, code)
		assert.Contains(t, out, "Warning:")
		assert.Contains(t, out, entadapter.SecretHubIDMigrationKey)
		assert.Contains(t, out, "completed (pre-decode)")
		assertNoCmdKRSecret(t, out)

		// Once the upgraded Hub runs SeedMaintenanceOperations (replacing the
		// pre-decode marker and reopening the row) and the decoding migration
		// completes, both check and status pass cleanly.
		require.NoError(t, cs.SeedMaintenanceOperations(ctx))
		setSecretMigrationStatus(t, cs, store.MaintenanceStatusCompleted)

		out, code, err = runKeys(t, "check", "--keyring-file", path, "--db", dbPath)
		require.NoError(t, err, out)
		assert.Equal(t, 0, code)
		assert.Contains(t, out, "Keyring file is valid")

		out, code, err = runKeys(t, "status", "--keyring-file", path, "--db", dbPath)
		require.NoError(t, err, out)
		assert.Equal(t, 0, code)
		assert.NotContains(t, out, "Warning:")
	})
}

func TestServerKeysStatus_MigrationReaderKeyGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("warns clearly in text mode when reader key is missing and migration is incomplete", func(t *testing.T) {
		home := keysTestEnv(t)
		path := writeCmdKeyring(t, nil)
		dbPath := filepath.Join(home, ".scion", "status-guard-warn.db")
		cs := openKeysTestDB(t, dbPath)

		foreign, err := secret.NewLegacyValueCipher("test-only-status-dropped-key").Encrypt("status-secret-payload")
		require.NoError(t, err)
		_, err = cs.UpsertSecret(ctx, &store.Secret{
			ID:             "7c1e3d2a-6b5c-4d4e-9f30-00000000d001",
			Key:            "STATUS_DROPPED",
			Scope:          store.ScopeUser,
			ScopeID:        "status-user",
			SecretType:     store.SecretTypeEnvironment,
			EncryptedValue: foreign,
		})
		require.NoError(t, err)

		out, code, err := runKeys(t, "status", "--keyring-file", path, "--db", dbPath)
		require.NoError(t, err, out)
		assert.Equal(t, 0, code)
		assert.Contains(t, out, "Warning:")
		assert.Contains(t, out, entadapter.SecretHubIDMigrationKey)
		assert.Contains(t, out, "decrypt_failed=1")
		assert.Contains(t, out, "keep every reader key")
		assertNoCmdKRSecret(t, out)
		for _, forbidden := range []string{"test-only-status-dropped-key", "status-secret-payload", "STATUS_DROPPED", "7c1e3d2a-6b5c-4d4e-9f30-00000000d001"} {
			assert.NotContains(t, out, forbidden)
		}

		// No warning once migration is marked completed.
		setSecretMigrationStatus(t, cs, store.MaintenanceStatusCompleted)
		out, code, err = runKeys(t, "status", "--keyring-file", path, "--db", dbPath)
		require.NoError(t, err, out)
		assert.Equal(t, 0, code)
		assert.NotContains(t, out, "Warning:")
	})

	t.Run("no false warning when all stored values are readable", func(t *testing.T) {
		home := keysTestEnv(t)
		path := writeCmdKeyring(t, nil)
		dbPath := filepath.Join(home, ".scion", "status-guard-clean.db")
		cs := openKeysTestDB(t, dbPath)

		k, err := keyring.LoadFile(path)
		require.NoError(t, err)
		c, err := secret.NewValueCipher(k)
		require.NoError(t, err)
		enc, err := c.Encrypt("readable-payload")
		require.NoError(t, err)
		_, err = cs.UpsertSecret(ctx, &store.Secret{
			ID:             "7c1e3d2a-6b5c-4d4e-9f30-00000000d002",
			Key:            "STATUS_READABLE",
			Scope:          store.ScopeUser,
			ScopeID:        "status-user",
			SecretType:     store.SecretTypeEnvironment,
			EncryptedValue: enc,
		})
		require.NoError(t, err)

		out, code, err := runKeys(t, "status", "--keyring-file", path, "--db", dbPath)
		require.NoError(t, err, out)
		assert.Equal(t, 0, code)
		assert.NotContains(t, out, "Warning:")
	})
}
