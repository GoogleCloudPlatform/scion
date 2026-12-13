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

package hub

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifactsSettings_AbsentRowUsesDefaults(t *testing.T) {
	assert.Equal(t, opsettings.DefaultArtifactsConfig(), artifactsOps(t, "").Artifacts())
}

func TestArtifactsSettings_ExplicitValues(t *testing.T) {
	got := artifactsOps(t, `{"max_files":10,"link_default_ttl_hours":24}`).Artifacts()
	want := opsettings.DefaultArtifactsConfig()
	want.MaxFiles = 10
	want.RemoteImageMaxCount = 10 // the omitted remote cap follows max_files
	want.LinkDefaultTTLHours = 24
	assert.Equal(t, want, got)
}

// Both an unreadable row and a readable row with an invalid value fall back
// to MalformedArtifactsConfig (compiled-default limits, remote images off).
func TestArtifactsSettings_MalformedFailsClosed(t *testing.T) {
	for name, raw := range map[string]string{
		"invalid JSON":           `not valid json`,
		"wrong type":             `{"max_files":"many"}`,
		"invalid value":          `{"max_file_bytes":0}`,
		"file above bundle":      `{"max_file_bytes":2048,"max_bundle_bytes":1024}`,
		"default TTL above max":  `{"link_default_ttl_hours":721}`,
		"negative retention day": `{"default_retention_days":-1}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := artifactsOps(t, raw).Artifacts()
			assert.Equal(t, opsettings.MalformedArtifactsConfig(), got)
			assert.True(t, got.Malformed)
			assert.False(t, got.RemoteImagesEnabled)
		})
	}
}

func TestArtifactsSettings_HotReload(t *testing.T) {
	ops := artifactsOps(t, "")
	require.Equal(t, opsettings.ArtifactsDefaultMaxFiles, ops.Artifacts().MaxFiles)
	_, err := ops.Update(context.Background(), "artifacts", []byte(`{"max_files":42}`), "test", 0, "managed")
	require.NoError(t, err)
	assert.Equal(t, 42, ops.Artifacts().MaxFiles, "Update must take effect without a restart")
}

func TestArtifactsSettings_LegacyEnabledFalseIgnoredAndLoggedOnce(t *testing.T) {
	var logs bytes.Buffer
	prevSlog := slog.Default()
	prevLogWriter, prevLogFlags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevLogWriter)
		log.SetFlags(prevLogFlags)
	})

	ops := artifactsOps(t, `{"enabled":false,"max_files":10}`)
	// Repeated refreshes at the same revision must not repeat the warning.
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)

	got := ops.Artifacts()
	assert.False(t, got.Malformed)
	assert.Equal(t, 10, got.MaxFiles)
	assert.Equal(t, 1, strings.Count(logs.String(), "ignoring retired enabled=false override"), logs.String())
}

// TestArtifactLimitsCarryRemoteImageSettings: the remote image settings
// reach the artifact service's limits, in seconds converted to durations.
func TestArtifactLimitsCarryRemoteImageSettings(t *testing.T) {
	ops := artifactsOps(t, `{"remote_images_enabled":false,"remote_image_max_count":4,"remote_image_max_bytes":2048,"remote_image_fetch_timeout_s":3,"remote_image_total_budget_s":9}`)
	srv := &Server{}
	srv.SetOperationalSettings(ops)
	l := srv.artifactLimits(context.Background())
	assert.Equal(t, artifacts.RemoteImageLimits{
		Enabled: false, MaxCount: 4, MaxBytes: 2048,
		FetchTimeout: 3 * time.Second, TotalBudget: 9 * time.Second,
	}, l.RemoteImages)

	def := (&Server{}).artifactLimits(context.Background()).RemoteImages
	assert.Equal(t, artifacts.RemoteImageLimits{
		Enabled: true, MaxCount: 32, MaxBytes: 5 << 20,
		FetchTimeout: 10 * time.Second, TotalBudget: 30 * time.Second,
	}, def)
}

// TestArtifactsSettings_InvalidRemoteValueRefusedAndLogged: a write that
// would turn remote images off is refused; a stored one is logged once per
// revision and turns remote images off only.
func TestArtifactsSettings_InvalidRemoteValueRefusedAndLogged(t *testing.T) {
	ops := artifactsOps(t, "")
	_, err := ops.Update(context.Background(), "artifacts", []byte(`{"max_files":10,"remote_image_max_count":11}`), "test", 0, "managed")
	require.Error(t, err, "the write must be refused")

	var logs bytes.Buffer
	prev := slog.Default()
	prevLogWriter, prevLogFlags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevLogWriter)
		log.SetFlags(prevLogFlags)
	})
	stored := artifactsOps(t, `{"max_files":10,"remote_image_max_count":11}`)
	for i := 0; i < 3; i++ {
		got := stored.Artifacts()
		assert.False(t, got.Malformed)
		assert.False(t, got.RemoteImagesEnabled)
	}
	assert.Equal(t, 1, strings.Count(logs.String(), "remote images are off"), logs.String())
}
