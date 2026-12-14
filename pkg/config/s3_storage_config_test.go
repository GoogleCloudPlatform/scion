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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestV1StorageConfig_S3RoundTrip(t *testing.T) {
	v1 := &V1ServerConfig{
		Storage: &V1StorageConfig{
			Provider:       "s3",
			Bucket:         "my-s3-bucket",
			Region:         "us-west-2",
			Endpoint:       "https://minio.internal:9000",
			ForcePathStyle: true,
		},
	}

	gc := ConvertV1ServerToGlobalConfig(v1)
	assert.Equal(t, "s3", gc.Storage.Provider)
	assert.Equal(t, "my-s3-bucket", gc.Storage.Bucket)
	assert.Equal(t, "us-west-2", gc.Storage.Region)
	assert.Equal(t, "https://minio.internal:9000", gc.Storage.Endpoint)
	assert.True(t, gc.Storage.ForcePathStyle)

	roundTripped := ConvertGlobalToV1ServerConfig(gc)
	require.NotNil(t, roundTripped.Storage)
	assert.Equal(t, "s3", roundTripped.Storage.Provider)
	assert.Equal(t, "my-s3-bucket", roundTripped.Storage.Bucket)
	assert.Equal(t, "us-west-2", roundTripped.Storage.Region)
	assert.Equal(t, "https://minio.internal:9000", roundTripped.Storage.Endpoint)
	assert.True(t, roundTripped.Storage.ForcePathStyle)
}

func TestS3StorageEnvMappings(t *testing.T) {
	cases := []struct {
		envKey    string
		wantGC    string
		wantOpset string
	}{
		{"STORAGE_PROVIDER", "storage.provider", "server.storage.provider"},
		{"STORAGE_BUCKET", "storage.bucket", "server.storage.bucket"},
		{"STORAGE_REGION", "storage.region", "server.storage.region"},
		{"STORAGE_ENDPOINT", "storage.endpoint", "server.storage.endpoint"},
		{"STORAGE_FORCEPATHSTYLE", "storage.forcePathStyle", "server.storage.force_path_style"},
		{"STORAGE_FORCE_PATH_STYLE", "storage.forcePathStyle", "server.storage.force_path_style"},
	}

	for _, tc := range cases {
		t.Run(tc.envKey, func(t *testing.T) {
			assert.Equal(t, tc.wantGC, envKeyToConfigKey(tc.envKey))
			assert.Equal(t, tc.wantOpset, serverEnvToOpsettingsKey(tc.envKey))
		})
	}
}

func TestV1Schema_AllowsS3Storage(t *testing.T) {
	yamlData := []byte(`
schema_version: "1"
server:
  storage:
    provider: s3
    bucket: scion-s3-bucket
    region: auto
    endpoint: https://123456.r2.cloudflarestorage.com
    force_path_style: true
`)
	errs, err := ValidateSettings(yamlData, "1")
	require.NoError(t, err)
	assert.Empty(t, errs)
}
