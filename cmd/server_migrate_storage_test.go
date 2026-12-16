//go:build !no_sqlite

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
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
)

func setupMigrateStorageSQLiteDB(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "hub.db")
	client, err := entc.OpenSQLite("file:"+dbPath+"?cache=shared", entc.PoolConfig{})
	require.NoError(t, err)
	require.NoError(t, entc.AutoMigrate(context.Background(), client))
	require.NoError(t, client.Close())
	return dbPath
}

func runMigrateStorageForTest(t *testing.T, cfgYAML string, dryRun bool) (string, error) {
	t.Helper()
	clearStartupPreflightEnv(t)
	keepServerConfigPath(t)

	origCfgPath := migrateStorageConfigPath
	origDryRun := migrateStorageDryRun
	origCleanup := migrateStorageCleanupLegacy
	t.Cleanup(func() {
		migrateStorageConfigPath = origCfgPath
		migrateStorageDryRun = origDryRun
		migrateStorageCleanupLegacy = origCleanup
	})

	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(cfgDir, 0o755))
	cfgFile := filepath.Join(cfgDir, "settings.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte(cfgYAML), 0o600))

	migrateStorageConfigPath = cfgFile
	migrateStorageDryRun = dryRun
	migrateStorageCleanupLegacy = false

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)

	err := runMigrateStorage(cmd, nil)
	return out.String(), err
}

func TestRunMigrateStorage(t *testing.T) {
	t.Run("bucket set with unset provider resolves to GCS", func(t *testing.T) {
		dbPath := setupMigrateStorageSQLiteDB(t)
		t.Setenv("STORAGE_EMULATOR_HOST", "http://127.0.0.1:1")

		out, err := runMigrateStorageForTest(t, `schema_version: "1"
server:
  hub:
    hub_id: migrate-hub-1
  database:
    driver: sqlite
    url: `+dbPath+`
  storage:
    bucket: scion-migrate-bucket
`, true)
		require.NoError(t, err)
		require.Contains(t, out, "Hub ID: migrate-hub-1")
		require.Contains(t, out, "Initializing storage: gs://scion-migrate-bucket")
		require.Contains(t, out, "Storage migration for hub \"migrate-hub-1\" (dry run)")
		require.Contains(t, out, "Migration complete: 0 migrated, 0 skipped, 0 failed")
	})

	t.Run("bucket set with unset provider fails on GCS init instead of falling back to local", func(t *testing.T) {
		dbPath := setupMigrateStorageSQLiteDB(t)
		t.Setenv("STORAGE_EMULATOR_HOST", "")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/nonexistent-scion-gcs-creds.json")

		out, err := runMigrateStorageForTest(t, `schema_version: "1"
server:
  hub:
    hub_id: migrate-hub-1
  database:
    driver: sqlite
    url: `+dbPath+`
  storage:
    bucket: scion-migrate-bucket
`, true)
		require.Error(t, err)
		require.Contains(t, out, "Initializing storage: gs://scion-migrate-bucket")
		require.Contains(t, err.Error(), "failed to initialize storage")
	})

	t.Run("explicit s3 provider preserves s3 scheme", func(t *testing.T) {
		dbPath := setupMigrateStorageSQLiteDB(t)

		out, err := runMigrateStorageForTest(t, `schema_version: "1"
server:
  hub:
    hub_id: migrate-hub-s3
  database:
    driver: sqlite
    url: `+dbPath+`
  storage:
    provider: s3
    bucket: my-s3-migrate-bucket
    endpoint: https://minio.internal:9000
    force_path_style: true
`, true)
		require.NoError(t, err)
		require.Contains(t, out, "Initializing storage: s3://my-s3-migrate-bucket")
		require.Contains(t, out, "Migration complete: 0 migrated, 0 skipped, 0 failed")
	})

	t.Run("missing bucket returns error", func(t *testing.T) {
		_, err := runMigrateStorageForTest(t, `schema_version: "1"
server:
  hub:
    hub_id: migrate-hub-1
`, true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "storage bucket is required")
	})
}
