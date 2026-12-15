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
	"log"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

func TestStorageProviderResolution_BucketDefaultsToGCS(t *testing.T) {
	t.Run("hosted settings with bucket and unset provider resolves to GCS through loadAndReconcileConfig and initHubStorage", func(t *testing.T) {
		resetServerFlags()
		t.Cleanup(resetServerFlags)
		t.Setenv("STORAGE_EMULATOR_HOST", "http://127.0.0.1:1")
		writeServerSettings(t, `schema_version: "1"
server:
  mode: hosted
  storage:
    bucket: scion-demo-hub
`)

		cfg, err := loadAndReconcileConfig(serverStartCmd)
		require.NoError(t, err)
		require.True(t, hostedMode)
		require.Equal(t, "gcs", cfg.Storage.Provider)
		require.Equal(t, "gcs", storageProvider, "package-level storageProvider must match defaulted cfg.Storage.Provider")
		require.Equal(t, "scion-demo-hub", storageBucket)

		srv := &hub.Server{}
		globalDir := filepath.Join(t.TempDir(), ".scion")
		err = initHubStorage(context.Background(), srv, cfg, globalDir)
		require.NoError(t, err)
		require.NotNil(t, srv.GetStorage())
		t.Cleanup(func() { _ = srv.GetStorage().Close() })
		require.Equal(t, storage.ProviderGCS, srv.GetStorage().Provider())
		require.Equal(t, "scion-demo-hub", srv.GetStorage().Bucket())
	})

	t.Run("hosted legacy SCION_HUB_STORAGE_BUCKET with unset provider resolves to GCS", func(t *testing.T) {
		resetServerFlags()
		t.Cleanup(resetServerFlags)
		t.Setenv("STORAGE_EMULATOR_HOST", "http://127.0.0.1:1")
		t.Setenv("SCION_HUB_STORAGE_BUCKET", "legacy-demo-bucket")
		writeServerSettings(t, `schema_version: "1"
server:
  mode: hosted
`)

		cfg, err := loadAndReconcileConfig(serverStartCmd)
		require.NoError(t, err)
		require.Equal(t, "gcs", cfg.Storage.Provider)
		require.Equal(t, "gcs", storageProvider)
		require.Equal(t, "legacy-demo-bucket", storageBucket)

		srv := &hub.Server{}
		err = initHubStorage(context.Background(), srv, cfg, t.TempDir())
		require.NoError(t, err)
		require.NotNil(t, srv.GetStorage())
		t.Cleanup(func() { _ = srv.GetStorage().Close() })
		require.Equal(t, storage.ProviderGCS, srv.GetStorage().Provider())
		require.Equal(t, "legacy-demo-bucket", srv.GetStorage().Bucket())
	})

	t.Run("initHubStorage with bucket set and provider empty defaults to GCS", func(t *testing.T) {
		resetServerFlags()
		t.Cleanup(resetServerFlags)
		t.Setenv("STORAGE_EMULATOR_HOST", "http://127.0.0.1:1")

		cfg := config.DefaultGlobalConfig()
		cfg.Storage.Provider = ""
		cfg.Storage.Bucket = "unset-provider-bucket"

		srv := &hub.Server{}
		err := initHubStorage(context.Background(), srv, &cfg, t.TempDir())
		require.NoError(t, err)
		require.NotNil(t, srv.GetStorage())
		t.Cleanup(func() { _ = srv.GetStorage().Close() })
		require.Equal(t, storage.ProviderGCS, srv.GetStorage().Provider())
		require.Equal(t, "unset-provider-bucket", srv.GetStorage().Bucket())
	})

	t.Run("initHubStorage with bucket set and provider defaulted to local resolves to GCS even with stale storageProvider", func(t *testing.T) {
		resetServerFlags()
		t.Cleanup(resetServerFlags)
		t.Setenv("STORAGE_EMULATOR_HOST", "http://127.0.0.1:1")

		cfg := config.DefaultGlobalConfig()
		require.Equal(t, "local", cfg.Storage.Provider, "DefaultGlobalConfig should default provider to local")
		cfg.Storage.Bucket = "defaulted-local-bucket"
		storageProvider = "local"
		storageBucket = cfg.Storage.Bucket

		srv := &hub.Server{}
		err := initHubStorage(context.Background(), srv, &cfg, t.TempDir())
		require.NoError(t, err)
		require.NotNil(t, srv.GetStorage())
		t.Cleanup(func() { _ = srv.GetStorage().Close() })
		require.Equal(t, storage.ProviderGCS, srv.GetStorage().Provider())
		require.Equal(t, "defaulted-local-bucket", srv.GetStorage().Bucket())
	})

	t.Run("hosted settings with explicit s3 provider preserves s3", func(t *testing.T) {
		resetServerFlags()
		t.Cleanup(resetServerFlags)
		writeServerSettings(t, `schema_version: "1"
server:
  mode: hosted
  storage:
    provider: s3
    bucket: my-s3-bucket
    endpoint: https://minio.internal:9000
    force_path_style: true
`)

		cfg, err := loadAndReconcileConfig(serverStartCmd)
		require.NoError(t, err)
		require.Equal(t, "s3", cfg.Storage.Provider)
		require.Equal(t, "s3", storageProvider)
		require.Equal(t, "my-s3-bucket", storageBucket)

		srv := &hub.Server{}
		err = initHubStorage(context.Background(), srv, cfg, t.TempDir())
		require.NoError(t, err)
		require.NotNil(t, srv.GetStorage())
		t.Cleanup(func() { _ = srv.GetStorage().Close() })
		require.Equal(t, storage.ProviderS3, srv.GetStorage().Provider())
		require.Equal(t, "my-s3-bucket", srv.GetStorage().Bucket())
	})

	t.Run("resolveStorageProvider table", func(t *testing.T) {
		cases := []struct {
			name string
			sc   config.StorageConfig
			want storage.Provider
		}{
			{"bucket with unset provider", config.StorageConfig{Bucket: "b"}, storage.ProviderGCS},
			{"bucket with default local provider", config.StorageConfig{Provider: "local", Bucket: "b"}, storage.ProviderGCS},
			{"bucket with mixed-case Local provider", config.StorageConfig{Provider: " Local ", Bucket: "b"}, storage.ProviderGCS},
			{"bucket with explicit s3", config.StorageConfig{Provider: "s3", Bucket: "b"}, storage.ProviderS3},
			{"bucket with explicit gcs", config.StorageConfig{Provider: "gcs", Bucket: "b"}, storage.ProviderGCS},
			{"bucket with unknown provider preserved", config.StorageConfig{Provider: "bogus", Bucket: "b"}, storage.Provider("bogus")},
			{"empty bucket with local stays local", config.StorageConfig{Provider: "local"}, storage.ProviderLocal},
			{"whitespace bucket with local stays local", config.StorageConfig{Provider: "local", Bucket: "   "}, storage.ProviderLocal},
			{"empty bucket with empty provider stays empty", config.StorageConfig{}, ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				require.Equal(t, tc.want, resolveStorageProvider(tc.sc))
			})
		}
	})
}

func TestInitHubStorage_BucketNeverSilentlyFallsBackToLocal(t *testing.T) {
	t.Run("hosted non-HA mode fails closed when remote storage init fails for configured bucket", func(t *testing.T) {
		resetServerFlags()
		t.Cleanup(resetServerFlags)
		hostedMode = true
		enableHub = true
		t.Setenv("STORAGE_EMULATOR_HOST", "")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/nonexistent-scion-gcs-creds.json")

		cfg := config.DefaultGlobalConfig()
		cfg.Mode = "hosted"
		cfg.Storage.Bucket = "scion-demo-hub"
		// Provider left at default "local" -> resolves to gcs; GCS client creation
		// fails because GOOGLE_APPLICATION_CREDENTIALS points at a missing file.

		srv := &hub.Server{}
		err := initHubStorage(context.Background(), srv, &cfg, t.TempDir())
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to initialize required gcs storage")
		require.Nil(t, srv.GetStorage())
	})

	t.Run("hosted non-HA mode fails closed on unsupported provider when bucket is configured", func(t *testing.T) {
		resetServerFlags()
		t.Cleanup(resetServerFlags)
		hostedMode = true
		enableHub = true

		cfg := config.DefaultGlobalConfig()
		cfg.Mode = "hosted"
		cfg.Storage.Provider = "bogus"
		cfg.Storage.Bucket = "scion-demo-hub"

		srv := &hub.Server{}
		err := initHubStorage(context.Background(), srv, &cfg, t.TempDir())
		require.Error(t, err)
		require.Contains(t, err.Error(), `unsupported storage provider "bogus"`)
		require.Nil(t, srv.GetStorage())
	})

	t.Run("non-hosted fallback with bucket configured emits loud slog warning", func(t *testing.T) {
		resetServerFlags()
		t.Cleanup(resetServerFlags)
		t.Setenv("AWS_REGION", "")
		t.Setenv("AWS_DEFAULT_REGION", "")
		t.Setenv("AWS_CONFIG_FILE", "/nonexistent-aws-config")

		var slogBuf bytes.Buffer
		origSlog := slog.Default()
		origLogWriter := log.Writer()
		origLogFlags := log.Flags()
		slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		t.Cleanup(func() {
			slog.SetDefault(origSlog)
			log.SetOutput(origLogWriter)
			log.SetFlags(origLogFlags)
		})

		cfg := config.DefaultGlobalConfig()
		cfg.Storage.Provider = "s3"
		cfg.Storage.Bucket = "workstation-bucket"

		srv := &hub.Server{}
		err := initHubStorage(context.Background(), srv, &cfg, t.TempDir())
		require.NoError(t, err)
		require.NotNil(t, srv.GetStorage())
		require.Equal(t, storage.ProviderLocal, srv.GetStorage().Provider())
		require.Contains(t, slogBuf.String(), "workstation-bucket")
		require.Contains(t, slogBuf.String(), "falling back to local storage")
	})
}
