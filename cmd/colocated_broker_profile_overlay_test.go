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
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func setupGlobalSettingsFile(t *testing.T, yamlContent string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(yamlContent), 0o644))
	t.Chdir(home)
	return globalDir
}

// On co-located hubs, broker registration must build Profiles and
// DefaultProfile from the same overlaid profile view that dispatch resolves
// against (ptone/scion#4887).
func TestColocatedBrokerRegistration_MatchesDispatchOverlay(t *testing.T) {
	t.Run("single stored profile overrides file profiles and default profile", func(t *testing.T) {
		resetGlobalSettingsOverlay(t)
		globalDir := setupGlobalSettingsFile(t, `schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
profiles:
  local:
    runtime: docker
`)

		fileSettings, _ := loadServerSettings()
		require.Equal(t, "local", fileSettings.ActiveProfile)
		require.Contains(t, fileSettings.Profiles, "local")

		cfg := &config.GlobalConfig{}
		cfg.Database.Driver = "sqlite"
		srv := newStoredCatalogTestHub(t,
			`{"cluster-prod":{"runtime":"k8s-prod"}}`,
			`{"k8s-prod":{"type":"kubernetes","context":"gke-prod","namespace":"agents-prod"}}`,
			"managed",
		)
		require.True(t, installColocatedSettingsOverlay(cfg, srv))

		ctx := context.Background()
		s := newTestStore(t)
		rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
		regSettings, regProfileVS := loadColocatedBrokerRegistrationSettings(fileSettings)
		effectiveID, err := registerGlobalProjectAndBroker(ctx, s, tid("colocated-overlay-1"), "colocated-overlay", "http://localhost:9800", rt, true, regSettings, nil, regProfileVS)
		require.NoError(t, err)

		broker, err := s.GetRuntimeBroker(ctx, effectiveID)
		require.NoError(t, err)

		// Compare against what dispatch resolves via LoadEffectiveSettings.
		dispatchVS, _, err := config.LoadEffectiveSettings(globalDir)
		require.NoError(t, err)
		dispatchRT, dispatchType, err := dispatchVS.ResolveRuntime("")
		require.NoError(t, err)

		assert.Equal(t, dispatchVS.ActiveProfile, broker.DefaultProfile)
		assert.Equal(t, "cluster-prod", broker.DefaultProfile)
		require.Len(t, broker.Profiles, 1)
		assert.Equal(t, "cluster-prod", broker.Profiles[0].Name)
		assert.Equal(t, dispatchType, broker.Profiles[0].Type)
		assert.Equal(t, "kubernetes", broker.Profiles[0].Type)
		assert.Equal(t, dispatchRT.Context, broker.Profiles[0].Context)
		assert.Equal(t, dispatchRT.Namespace, broker.Profiles[0].Namespace)
	})

	t.Run("multiple stored profiles keep matching active_profile", func(t *testing.T) {
		resetGlobalSettingsOverlay(t)
		globalDir := setupGlobalSettingsFile(t, `schema_version: "1"
active_profile: gke-b
runtimes:
  docker:
    type: docker
profiles:
  local:
    runtime: docker
`)

		fileSettings, _ := loadServerSettings()
		cfg := &config.GlobalConfig{}
		cfg.Database.Driver = "sqlite"
		srv := newStoredCatalogTestHub(t,
			`{"gke-a":{"runtime":"k8s-a"},"gke-b":{"runtime":"k8s-b"}}`,
			`{"k8s-a":{"type":"kubernetes","namespace":"ns-a"},"k8s-b":{"type":"kubernetes","namespace":"ns-b"}}`,
			"managed",
		)
		require.True(t, installColocatedSettingsOverlay(cfg, srv))

		ctx := context.Background()
		s := newTestStore(t)
		rt := &runtime.MockRuntime{NameFunc: func() string { return "kubernetes" }}
		regSettings, regProfileVS := loadColocatedBrokerRegistrationSettings(fileSettings)
		effectiveID, err := registerGlobalProjectAndBroker(ctx, s, tid("colocated-overlay-2"), "colocated-multi", "http://localhost:9800", rt, true, regSettings, nil, regProfileVS)
		require.NoError(t, err)

		broker, err := s.GetRuntimeBroker(ctx, effectiveID)
		require.NoError(t, err)

		dispatchVS, _, err := config.LoadEffectiveSettings(globalDir)
		require.NoError(t, err)
		assert.Equal(t, dispatchVS.ActiveProfile, broker.DefaultProfile)
		assert.Equal(t, "gke-b", broker.DefaultProfile)
		require.Len(t, broker.Profiles, 2)
		assert.Equal(t, "gke-a", broker.Profiles[0].Name)
		assert.Equal(t, "ns-a", broker.Profiles[0].Namespace)
		assert.Equal(t, "gke-b", broker.Profiles[1].Name)
		assert.Equal(t, "ns-b", broker.Profiles[1].Namespace)
	})

	t.Run("multiple stored profiles with unmatched file active_profile do not register file profile", func(t *testing.T) {
		resetGlobalSettingsOverlay(t)
		globalDir := setupGlobalSettingsFile(t, `schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
profiles:
  local:
    runtime: docker
`)

		fileSettings, _ := loadServerSettings()
		cfg := &config.GlobalConfig{}
		cfg.Database.Driver = "sqlite"
		srv := newStoredCatalogTestHub(t,
			`{"gke-a":{"runtime":"k8s-a"},"gke-b":{"runtime":"k8s-b"}}`,
			`{"k8s-a":{"type":"kubernetes"},"k8s-b":{"type":"kubernetes"}}`,
			"managed",
		)
		require.True(t, installColocatedSettingsOverlay(cfg, srv))

		ctx := context.Background()
		s := newTestStore(t)
		rt := &runtime.MockRuntime{NameFunc: func() string { return "kubernetes" }}
		regSettings, regProfileVS := loadColocatedBrokerRegistrationSettings(fileSettings)
		effectiveID, err := registerGlobalProjectAndBroker(ctx, s, tid("colocated-overlay-3"), "colocated-unmatched", "http://localhost:9800", rt, true, regSettings, nil, regProfileVS)
		require.NoError(t, err)

		broker, err := s.GetRuntimeBroker(ctx, effectiveID)
		require.NoError(t, err)

		// Dispatch fails closed with ActiveProfileError; registered profiles
		// contain only the stored profiles so the Hub also fails closed on
		// DefaultProfile "local" instead of resolving the stale file profile.
		dispatchVS, _, err := config.LoadEffectiveSettings(globalDir)
		require.NoError(t, err)
		_, _, dispatchErr := dispatchVS.ResolveRuntime("")
		var ape *config.ActiveProfileError
		require.ErrorAs(t, dispatchErr, &ape)

		assert.Equal(t, "local", broker.DefaultProfile)
		require.Len(t, broker.Profiles, 2)
		assert.Equal(t, "gke-a", broker.Profiles[0].Name)
		assert.Equal(t, "gke-b", broker.Profiles[1].Name)
	})
}

// When no overlay is installed, or when the overlay has empty seeded catalogs,
// co-located registration falls back to the settings file's profiles and
// active_profile unchanged.
func TestColocatedBrokerRegistration_NoOverlayFallsBackToFile(t *testing.T) {
	settingsYAML := `schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
profiles:
  local:
    runtime: docker
`

	t.Run("no overlay installed", func(t *testing.T) {
		resetGlobalSettingsOverlay(t)
		setupGlobalSettingsFile(t, settingsYAML)
		fileSettings, _ := loadServerSettings()

		ctx := context.Background()
		s := newTestStore(t)
		rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
		regSettings, regProfileVS := loadColocatedBrokerRegistrationSettings(fileSettings)
		effectiveID, err := registerGlobalProjectAndBroker(ctx, s, tid("no-overlay"), "no-overlay-broker", "http://localhost:9800", rt, true, regSettings, nil, regProfileVS)
		require.NoError(t, err)

		broker, err := s.GetRuntimeBroker(ctx, effectiveID)
		require.NoError(t, err)
		assert.Equal(t, "local", broker.DefaultProfile)
		assert.Equal(t, "docker", storeProfileByName(t, broker.Profiles, "local").Type)
	})

	t.Run("seeded empty overlay keeps file profiles", func(t *testing.T) {
		resetGlobalSettingsOverlay(t)
		setupGlobalSettingsFile(t, settingsYAML)
		fileSettings, _ := loadServerSettings()

		cfg := &config.GlobalConfig{}
		cfg.Database.Driver = "sqlite"
		require.True(t, installColocatedSettingsOverlay(cfg, newStoredCatalogTestHub(t, `{}`, `{}`, "seeded")))

		ctx := context.Background()
		s := newTestStore(t)
		rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
		regSettings, regProfileVS := loadColocatedBrokerRegistrationSettings(fileSettings)
		effectiveID, err := registerGlobalProjectAndBroker(ctx, s, tid("empty-overlay"), "empty-overlay-broker", "http://localhost:9800", rt, true, regSettings, nil, regProfileVS)
		require.NoError(t, err)

		broker, err := s.GetRuntimeBroker(ctx, effectiveID)
		require.NoError(t, err)
		assert.Equal(t, "local", broker.DefaultProfile)
		assert.Equal(t, "docker", storeProfileByName(t, broker.Profiles, "local").Type)
	})
}

// Remote (non-co-located) broker join runs without an installed overlay and
// registers the file's profiles and default profile unchanged.
func TestRemoteBrokerRegistration_UnchangedWithoutOverlay(t *testing.T) {
	resetGlobalSettingsOverlay(t)
	setupGlobalSettingsFile(t, `schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
profiles:
  local:
    runtime: docker
`)
	fileSettings, _ := loadServerSettings()

	profiles := buildBrokerProfiles(fileSettings)
	dp := brokerRegistrationDefaultProfile(fileSettings)
	require.NotNil(t, dp)
	assert.Equal(t, "local", *dp)
	assert.Equal(t, "docker", profileByName(t, profiles, "local").Type)
}

// Startup ordering invariant in startRuntimeBroker (cmd/server_foreground.go):
// resolveBrokerDefaultRuntime runs before installColocatedSettingsOverlay,
// installColocatedSettingsOverlay runs before registerGlobalProjectAndBrokerPresence,
// and enableColocatedProfileReferences runs after registration.
func TestStartRuntimeBroker_OverlayInstalledBeforeRegistration(t *testing.T) {
	fset := token.NewFileSet()
	fg, err := parser.ParseFile(fset, "server_foreground.go", nil, 0)
	require.NoError(t, err)

	var body *ast.BlockStmt
	for _, d := range fg.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "startRuntimeBroker" {
			body = fn.Body
			break
		}
	}
	require.NotNil(t, body, "startRuntimeBroker not found")

	posOf := func(name string) token.Pos {
		var found token.Pos
		ast.Inspect(body, func(n ast.Node) bool {
			if found != token.NoPos {
				return false
			}
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == name {
					found = call.Pos()
					return false
				}
			}
			return true
		})
		require.NotEqual(t, token.NoPos, found, "%s call not found in startRuntimeBroker", name)
		return found
	}

	resolvePos := posOf("resolveBrokerDefaultRuntime")
	installPos := posOf("installColocatedSettingsOverlay")
	registerPos := posOf("registerGlobalProjectAndBrokerPresence")
	retainPos := posOf("enableColocatedProfileReferences")

	assert.Less(t, resolvePos, installPos, "resolveBrokerDefaultRuntime must run before installColocatedSettingsOverlay")
	assert.Less(t, installPos, registerPos, "installColocatedSettingsOverlay must run before registerGlobalProjectAndBrokerPresence")
	assert.Less(t, registerPos, retainPos, "enableColocatedProfileReferences must run after registerGlobalProjectAndBrokerPresence")
}
