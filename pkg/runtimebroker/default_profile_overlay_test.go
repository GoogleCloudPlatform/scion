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

package runtimebroker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// On a co-located broker with a settings overlay installed, defaultProfile()
// (sent on every heartbeat) reports the overlaid active profile so heartbeats
// match registration and dispatch instead of overwriting DefaultProfile with
// the startup file value (ptone/scion#4887). Remote brokers have no overlay
// and keep reporting ServerConfig.DefaultProfile unchanged.
func TestServerDefaultProfile_OverlayMatchesDispatch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
profiles:
  local:
    runtime: docker
`), 0o644))
	t.Chdir(home)

	prev := config.GetGlobalSettingsOverlay()
	config.SetGlobalSettingsOverlay(nil)
	t.Cleanup(func() { config.SetGlobalSettingsOverlay(prev) })

	startupDefault := "local"
	srv := &Server{config: ServerConfig{DefaultProfile: &startupDefault}}

	// Without an overlay (remote broker), defaultProfile returns the startup value.
	got := srv.defaultProfile()
	require.NotNil(t, got)
	assert.Equal(t, "local", *got)

	// With a co-located overlay holding one stored profile, defaultProfile
	// follows the overlay's single-stored-profile fallback.
	overlay := config.NewSettingsOverlay()
	overlay.Update(
		map[string]config.V1RuntimeConfig{"k8s": {Type: "kubernetes"}},
		map[string]config.V1ProfileConfig{"cluster-prod": {Runtime: "k8s"}},
		nil,
	)
	config.SetGlobalSettingsOverlay(overlay)

	got = srv.defaultProfile()
	require.NotNil(t, got)
	assert.Equal(t, "cluster-prod", *got)

	// When the overlay changes after startup, subsequent heartbeats report
	// the updated overlaid default profile.
	overlay.Update(
		map[string]config.V1RuntimeConfig{"k8s": {Type: "kubernetes"}},
		map[string]config.V1ProfileConfig{"cluster-v2": {Runtime: "k8s"}},
		nil,
	)
	got = srv.defaultProfile()
	require.NotNil(t, got)
	assert.Equal(t, "cluster-v2", *got)
}
