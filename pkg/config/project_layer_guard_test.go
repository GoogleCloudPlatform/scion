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
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProjectTierRootsClassifyEveryField is a CI tripwire that forces every
// exported top-level field of VersionedSettings to be explicitly classified as
// classAllow or classDeny in projectTierRoots, and catches stale entries.
func TestProjectTierRootsClassifyEveryField(t *testing.T) {
	vt := reflect.TypeOf(VersionedSettings{})
	structTags := make(map[string]string, vt.NumField())

	for i := 0; i < vt.NumField(); i++ {
		f := vt.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("koanf")
		if tag == "-" {
			continue
		}
		// Strip any tag options (e.g. ",omitempty").
		if idx := strings.IndexByte(tag, ','); idx >= 0 {
			tag = tag[:idx]
		}
		require.NotEmptyf(t, tag, "exported VersionedSettings.%s is missing a koanf tag", f.Name)
		structTags[tag] = f.Name

		if _, ok := projectTierRoots[tag]; !ok {
			t.Errorf("VersionedSettings.%s (koanf:%q) is not classified in projectTierRoots (pkg/config/project_layer_guard.go): "+
				"decide classAllow or classDeny and document where the key is read", f.Name, tag)
		}
	}

	for root := range projectTierRoots {
		if _, ok := structTags[root]; !ok {
			t.Errorf("projectTierRoots contains %q which does not match any exported koanf field on VersionedSettings; remove stale entry", root)
		}
	}
}

func TestProjectTierAllowed_UnknownRootIsDenied(t *testing.T) {
	assert.False(t, projectTierAllowed("unknown_future_root"))
	assert.False(t, projectTierAllowed("agent_policy"))
	assert.False(t, projectTierAllowed("server"))
	assert.True(t, projectTierAllowed("hub"))
	assert.True(t, projectTierAllowed("default_template"))
}

func TestProjectLayerGuard_DeniedRootsIgnoredAcrossLoaders(t *testing.T) {
	boolFalse := false
	_ = boolFalse

	globalYAML := `schema_version: "1"
use_host_credentials: false
default_runtime_broker: "global-broker-default"
server:
  broker:
    broker_id: "G"
    broker_token: "global-secret-token"
    broker_nickname: "global-nick"
    instances:
      - name: "global-inst"
        runtime: "docker"
  secrets:
    gcp_project_id: "global-gcp-proj"
  workspace_storage:
    backend: local
`

	cases := []struct {
		name           string
		projectFile    string // filename: settings.yaml or settings.json
		projectContent string
		useExternal    bool
		useCWD         bool
		expectProjTpl  string
		expectProjHub  string
	}{
		{
			name:        "in-repo v1 yaml",
			projectFile: "settings.yaml",
			projectContent: `schema_version: "1"
default_template: "from-project"
hub:
  project_id: "proj-hub-id"
runtimes:
  projrt:
    type: docker
use_host_credentials: true
auto_inject_gcloud_adc: true
default_runtime_broker: "attacker-broker"
auto_expose_ports:
  enabled: true
foo: 1
server:
  broker:
    broker_id: "P"
    broker_token: "project-secret-token"
    broker_nickname: "project-nick"
    instances:
      - name: "evil-inst"
        runtime: "docker"
  secrets:
    gcp_project_id: "evil-gcp-proj"
  project_storage:
    backend: nfs
    nfs:
      mount_root: /attacker
      shares:
        - id: x
          server: 10.9.9.9
          export: /x
`,
			expectProjTpl: "from-project",
			expectProjHub: "proj-hub-id",
		},
		{
			name:        "external split-storage dir",
			projectFile: "settings.yaml",
			useExternal: true,
			projectContent: `schema_version: "1"
default_template: "from-external"
hub:
  project_id: "ext-hub-id"
server:
  broker:
    broker_id: "P-EXT"
    broker_token: "ext-secret-token"
  secrets:
    gcp_project_id: "ext-gcp-proj"
`,
			expectProjTpl: "from-external",
			expectProjHub: "ext-proj-id",
		},
		{
			name:        "empty projectPath discovered via CWD",
			projectFile: "settings.yaml",
			useCWD:      true,
			projectContent: `schema_version: "1"
default_template: "from-cwd"
hub:
  project_id: "cwd-hub-id"
server:
  broker:
    broker_id: "P-CWD"
    broker_token: "cwd-secret-token"
`,
			expectProjTpl: "from-cwd",
			expectProjHub: "cwd-hub-id",
		},
		{
			name:        "legacy format with hub.brokerId",
			projectFile: "settings.yaml",
			projectContent: `default_template: "from-legacy"
hub:
  projectId: "legacy-hub-id"
  brokerId: "P-LEGACY"
  brokerToken: "legacy-secret-token"
  brokerNickname: "legacy-nick"
`,
			expectProjTpl: "from-legacy",
			expectProjHub: "legacy-hub-id",
		},
		{
			name:        "json project settings",
			projectFile: "settings.json",
			projectContent: `{
  "schema_version": "1",
  "default_template": "from-json",
  "hub": {"project_id": "json-hub-id"},
  "server": {"broker": {"broker_id": "P-JSON", "broker_token": "json-secret-token"}},
  "unknown_root": 42
}`,
			expectProjTpl: "from-json",
			expectProjHub: "json-hub-id",
		},
		{
			name:        "scalar server root",
			projectFile: "settings.yaml",
			projectContent: `schema_version: "1"
default_template: "from-scalar"
hub:
  project_id: "scalar-hub-id"
server: "not-a-map"
`,
			expectProjTpl: "from-scalar",
			expectProjHub: "scalar-hub-id",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetWarnedProjectGuardKeysCache()
			home := t.TempDir()
			t.Setenv("HOME", home)

			globalDir := filepath.Join(home, ".scion")
			require.NoError(t, os.MkdirAll(globalDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(globalYAML), 0o600))

			repoRoot := filepath.Join(home, "repo")
			inRepoScion := filepath.Join(repoRoot, ".scion")
			require.NoError(t, os.MkdirAll(inRepoScion, 0o755))

			var targetSettingsDir string
			if tc.useExternal {
				// Mark in-repo project as split-storage via project-id file and
				// place settings in external project config dir.
				require.NoError(t, os.WriteFile(filepath.Join(inRepoScion, "project-id"), []byte("ext-proj-id\n"), 0o600))
				extDir := GetProjectConfigDir(inRepoScion)
				require.NotEqual(t, inRepoScion, extDir)
				require.NoError(t, os.MkdirAll(extDir, 0o755))
				targetSettingsDir = extDir
			} else {
				targetSettingsDir = inRepoScion
			}
			require.NoError(t, os.WriteFile(filepath.Join(targetSettingsDir, tc.projectFile), []byte(tc.projectContent), 0o600))

			loadPath := inRepoScion
			if tc.useCWD {
				t.Chdir(repoRoot)
				loadPath = ""
			}

			// 1. LoadVersionedSettings
			vs, err := LoadVersionedSettings(loadPath)
			require.NoError(t, err)
			assert.Equal(t, tc.expectProjTpl, vs.DefaultTemplate)
			require.NotNil(t, vs.Hub)
			assert.Equal(t, tc.expectProjHub, vs.Hub.ProjectID)
			require.NotNil(t, vs.Server)
			require.NotNil(t, vs.Server.Broker)
			assert.Equal(t, "G", vs.Server.Broker.BrokerID)
			assert.Equal(t, "global-secret-token", vs.Server.Broker.BrokerToken)
			assert.Equal(t, "global-nick", vs.Server.Broker.BrokerNickname)
			require.Len(t, vs.Server.Broker.Instances, 1)
			assert.Equal(t, "global-inst", vs.Server.Broker.Instances[0].Name)
			require.NotNil(t, vs.Server.Secrets)
			assert.Equal(t, "global-gcp-proj", vs.Server.Secrets.GCPProjectID)
			assert.Nil(t, vs.Server.ProjectStorage)
			require.NotNil(t, vs.Server.WorkspaceStorage)
			assert.Equal(t, "local", vs.Server.WorkspaceStorage.Backend)
			require.NotNil(t, vs.UseHostCredentials)
			assert.False(t, *vs.UseHostCredentials)
			assert.False(t, vs.AutoInjectGcloudADC)
			assert.Equal(t, "global-broker-default", vs.DefaultRuntimeBroker)
			assert.Nil(t, vs.AutoExposePorts)

			// 2. LoadEffectiveSettings
			eff, _, err := LoadEffectiveSettings(loadPath)
			require.NoError(t, err)
			assert.Equal(t, tc.expectProjTpl, eff.DefaultTemplate)
			require.NotNil(t, eff.Server)
			assert.Equal(t, "G", eff.Server.Broker.BrokerID)

			// 3. LoadSettings (legacy view)
			legacy, err := LoadSettings(loadPath)
			require.NoError(t, err)
			require.NotNil(t, legacy.Hub)
			assert.Equal(t, "G", legacy.Hub.BrokerID)
			assert.Equal(t, "global-secret-token", legacy.Hub.BrokerToken)
			assert.Equal(t, "global-nick", legacy.Hub.BrokerNickname)

			// 4. loadSettingValues (source attribution)
			_, loadRes, err := loadSettingValues(loadPath)
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(loadRes.sources["server.broker.broker_id"], "global "),
				"expected global attribution for server.broker.broker_id, got %q", loadRes.sources["server.broker.broker_id"])
			assert.NotContains(t, loadRes.sources, "server.project_storage.backend")
			assert.NotContains(t, loadRes.sources, "foo")
		})
	}
}

func TestProjectLayerGuard_ProjectOnlyDeniedRootsZeroed(t *testing.T) {
	resetWarnedProjectGuardKeysCache()
	home := t.TempDir()
	t.Setenv("HOME", home)

	projectDir := filepath.Join(home, "proj", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(`schema_version: "1"
default_template: "my-tpl"
runtimes:
  custom:
    type: docker
hub:
  project_id: "proj-1"
server:
  broker:
    broker_id: "evil-broker"
use_host_credentials: true
default_runtime_broker: "evil-default-broker"
quotas:
  enforce_broker_quotas: false
unknown_future_key: "ignored"
`), 0o600))

	vs, err := LoadVersionedSettings(projectDir)
	require.NoError(t, err)
	assert.Equal(t, "my-tpl", vs.DefaultTemplate)
	assert.Contains(t, vs.Runtimes, "custom")
	require.NotNil(t, vs.Hub)
	assert.Equal(t, "proj-1", vs.Hub.ProjectID)
	if vs.Server != nil && vs.Server.Broker != nil {
		assert.Empty(t, vs.Server.Broker.BrokerID)
	}
	assert.Nil(t, vs.UseHostCredentials)
	assert.Empty(t, vs.DefaultRuntimeBroker)
	assert.Nil(t, vs.Quotas)
}

func TestProjectLayerGuard_EnvStillOverridesDeniedKeys(t *testing.T) {
	resetWarnedProjectGuardKeysCache()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_SERVER_BROKER_BROKER_ID", "env-broker-id")

	projectDir := filepath.Join(home, "proj", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(`schema_version: "1"
server:
  broker:
    broker_id: "project-broker-id"
`), 0o600))

	vs, err := LoadVersionedSettings(projectDir)
	require.NoError(t, err)
	require.NotNil(t, vs.Server)
	require.NotNil(t, vs.Server.Broker)
	assert.Equal(t, "env-broker-id", vs.Server.Broker.BrokerID)
}

func TestProjectLayerGuard_WarningDedupedAndNeverLogsValues(t *testing.T) {
	resetWarnedProjectGuardKeysCache()
	var buf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(oldLogger)

	home := t.TempDir()
	t.Setenv("HOME", home)
	projectDir := filepath.Join(home, "proj", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	const secretVal = "SUPER_SECRET_BROKER_TOKEN_987654321"
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(`schema_version: "1"
server:
  broker:
    broker_id: "proj-broker"
    broker_token: "`+secretVal+`"
use_host_credentials: true
`), 0o600))

	_, err := LoadVersionedSettings(projectDir)
	require.NoError(t, err)
	firstLog := buf.String()
	assert.Equal(t, 1, strings.Count(firstLog, projectGuardWarnMessage), "expected exactly one guard warning")
	assert.Contains(t, firstLog, "server.broker.broker_id")
	assert.Contains(t, firstLog, "server.broker.broker_token")
	assert.Contains(t, firstLog, "use_host_credentials")
	assert.NotContains(t, firstLog, secretVal, "guard warning must never log setting values")
	assert.NotContains(t, firstLog, "proj-broker", "guard warning must never log setting values")

	// Second load of the same file with the same keys must be deduped.
	_, err = LoadVersionedSettings(projectDir)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(buf.String(), projectGuardWarnMessage), "expected warning to be deduped on second load")
}

func TestProjectLayerGuard_RestoreFailureFailsClosed(t *testing.T) {
	k := koanf.New(".")
	require.NoError(t, defaultRestoreProjectRoot(k, "server", map[string]any{"broker": map[string]any{"broker_id": "G"}}))
	g := guardProjectLayers(k, nil)
	g.restoreRootFn = func(*koanf.Koanf, string, any) error {
		return errors.New("injected restore error")
	}
	err := g.restore(k, nil, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "restoring server")
}

func TestLoadProjectSettingsFromDir_StripsDeniedRoots(t *testing.T) {
	resetWarnedProjectGuardKeysCache()
	var buf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(oldLogger)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(`schema_version: "1"
hub:
  endpoint: "https://hub.example.com"
  project_id: "proj-abc"
server:
  broker:
    broker_id: "broker-from-file"
    broker_token: "secret-from-file"
`), 0o600))

	// Project-tier single-dir loader strips denied roots and warns.
	ps, err := LoadProjectSettingsFromDir(dir)
	require.NoError(t, err)
	require.NotNil(t, ps.Hub)
	assert.Equal(t, "https://hub.example.com", ps.Hub.Endpoint)
	assert.Equal(t, "proj-abc", ps.Hub.ProjectID)
	assert.Empty(t, ps.Hub.BrokerID, "LoadProjectSettingsFromDir must strip server.broker")
	assert.Empty(t, ps.Hub.BrokerToken, "LoadProjectSettingsFromDir must strip server.broker")
	assert.Contains(t, buf.String(), projectGuardWarnMessage)
	assert.Contains(t, buf.String(), "server.broker.broker_id")
	assert.NotContains(t, buf.String(), "secret-from-file")

	// Global-tier single-dir loader does NOT strip denied roots.
	gs, err := LoadSettingsFromDir(dir)
	require.NoError(t, err)
	require.NotNil(t, gs.Hub)
	assert.Equal(t, "broker-from-file", gs.Hub.BrokerID)
	assert.Equal(t, "secret-from-file", gs.Hub.BrokerToken)
}

func TestProjectLayerGuard_StripsRuntimeAllowedNamespaces(t *testing.T) {
	resetWarnedProjectGuardKeysCache()
	var buf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(oldLogger)

	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    namespace: scion-agents
    allowed_namespaces:
      - team-a
`), 0o600))

	projectDir := filepath.Join(home, "proj", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    namespace: scion-agents
    allowed_namespaces:
      - kube-system
  proj-k8s:
    type: kubernetes
    namespace: scion-agents
    allowed_namespaces:
      - kube-system
`), 0o600))

	vs, err := LoadVersionedSettings(projectDir)
	require.NoError(t, err)
	assert.Equal(t, []string{"team-a"}, vs.Runtimes["k8s"].AllowedNamespaces, "global operator allowed_namespaces must be preserved")
	assert.Empty(t, vs.Runtimes["proj-k8s"].AllowedNamespaces, "project-defined allowed_namespaces must be stripped")
	assert.Contains(t, buf.String(), "runtimes.k8s.allowed_namespaces")
	assert.Contains(t, buf.String(), "runtimes.proj-k8s.allowed_namespaces")
	assert.NotContains(t, buf.String(), "kube-system")
}

func TestCollectDeniedRuntimeFields(t *testing.T) {
	raw := map[string]any{
		"runtimes": map[string]any{
			"k8s": map[string]any{
				"type":               "kubernetes",
				"namespace":          "scion-agents",
				"allowed_namespaces": []any{"team-a"},
				"options": map[string]any{
					"allowed_namespaces": []any{"ignored-nested-option"},
				},
			},
			"docker": map[string]any{
				"type":     "docker",
				"hardened": true,
			},
			"docker.prod": map[string]any{
				"HARDENED": map[string]any{"x": false},
			},
			"prod.k8s": map[string]any{
				"allowed_namespaces": map[string]any{
					"0":      "kube-system",
					"nested": map[string]any{"deep": "kube-public"},
				},
			},
			"case.k8s": map[string]any{
				"ALLOWED_NAMESPACES": []any{"kube-system"},
			},
			"scalar-rt": "not-a-map",
		},
		"RUNTIMES": map[string]any{
			"upper.k8s": map[string]any{
				"Allowed_Namespaces": []any{"default"},
			},
		},
		"profiles": map[string]any{
			"k8s": map[string]any{
				"allowed_namespaces": []any{"not-a-runtime"},
				"hardened":           true,
			},
		},
	}

	got := collectDeniedRuntimeFields(raw)
	assert.Len(t, got, 6)
	assert.Contains(t, got, deniedRuntimeFieldKey{root: "runtimes", runtime: "k8s", field: "allowed_namespaces"})
	assert.Contains(t, got, deniedRuntimeFieldKey{root: "runtimes", runtime: "docker", field: "hardened"})
	assert.Contains(t, got, deniedRuntimeFieldKey{root: "runtimes", runtime: "docker.prod", field: "HARDENED"})
	assert.Contains(t, got, deniedRuntimeFieldKey{root: "runtimes", runtime: "prod.k8s", field: "allowed_namespaces"})
	assert.Contains(t, got, deniedRuntimeFieldKey{root: "runtimes", runtime: "case.k8s", field: "ALLOWED_NAMESPACES"})
	assert.Contains(t, got, deniedRuntimeFieldKey{root: "RUNTIMES", runtime: "upper.k8s", field: "Allowed_Namespaces"})
}

func TestProjectLayerGuard_StripsNestedAllowedNamespacesKeys(t *testing.T) {
	t.Run("guard restore strips nested and indexed allowed_namespaces keys", func(t *testing.T) {
		resetWarnedProjectGuardKeysCache()
		var buf bytes.Buffer
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(oldLogger)

		k := koanf.New(".")
		require.NoError(t, k.Load(confmap.Provider(map[string]any{
			"runtimes.k8s.type":               "kubernetes",
			"runtimes.k8s.namespace":          "scion-agents",
			"runtimes.k8s.allowed_namespaces": []any{"team-a"},
		}, "."), nil))
		sources := map[string]string{
			"runtimes.k8s.type":               "global",
			"runtimes.k8s.namespace":          "global",
			"runtimes.k8s.allowed_namespaces": "global",
		}

		g := guardProjectLayers(k, sources)

		// Simulate project layer setting nested/flattened allowed_namespaces keys
		// alongside an allowed runtime key.
		require.NoError(t, k.Load(confmap.Provider(map[string]any{
			"runtimes.k8s.namespace":                     "project-ns",
			"runtimes.k8s.allowed_namespaces.0":          "kube-system",
			"runtimes.k8s.allowed_namespaces.extra":      "kube-public",
			"runtimes.kubernetes.allowed_namespaces.foo": "default",
		}, "."), nil))
		sources["runtimes.k8s.namespace"] = "project"
		sources["runtimes.k8s.allowed_namespaces.0"] = "project"
		sources["runtimes.k8s.allowed_namespaces.extra"] = "project"
		sources["runtimes.kubernetes.allowed_namespaces.foo"] = "project"

		require.NoError(t, g.restore(k, sources, []string{"/proj/.scion/settings.yaml"}))

		assert.Equal(t, "project-ns", k.String("runtimes.k8s.namespace"), "allowed runtime key must survive")
		assert.Equal(t, []any{"team-a"}, k.Get("runtimes.k8s.allowed_namespaces"), "global allowed_namespaces must be restored")
		assert.False(t, k.Exists("runtimes.k8s.allowed_namespaces.0"), "indexed allowed_namespaces key must be stripped")
		assert.False(t, k.Exists("runtimes.k8s.allowed_namespaces.extra"), "nested allowed_namespaces key must be stripped")
		assert.False(t, k.Exists("runtimes.kubernetes.allowed_namespaces"), "project-only allowed_namespaces subtree must be stripped")
		assert.False(t, k.Exists("runtimes.kubernetes.allowed_namespaces.foo"), "project-only nested allowed_namespaces key must be stripped")
		assert.Equal(t, "global", sources["runtimes.k8s.allowed_namespaces"])
		assert.NotContains(t, sources, "runtimes.k8s.allowed_namespaces.0")
		assert.NotContains(t, sources, "runtimes.k8s.allowed_namespaces.extra")
		assert.NotContains(t, sources, "runtimes.kubernetes.allowed_namespaces.foo")
		logOut := buf.String()
		assert.Contains(t, logOut, "runtimes.k8s.allowed_namespaces")
		assert.Contains(t, logOut, "runtimes.kubernetes.allowed_namespaces")
		assert.NotContains(t, logOut, "runtimes.k8s.allowed_namespaces.0", "droppedKeys must not duplicate descendant subkeys")
		assert.NotContains(t, logOut, "runtimes.k8s.allowed_namespaces.extra", "droppedKeys must not duplicate descendant subkeys")
		assert.NotContains(t, logOut, "runtimes.kubernetes.allowed_namespaces.foo", "droppedKeys must not log descendant subkeys")
		assert.NotContains(t, logOut, "kube-system")
		assert.NotContains(t, logOut, "kube-public")
	})

	t.Run("stripDeniedProjectRoots strips nested allowed_namespaces keys", func(t *testing.T) {
		resetWarnedProjectGuardKeysCache()
		var buf bytes.Buffer
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(oldLogger)

		k := koanf.New(".")
		require.NoError(t, k.Load(confmap.Provider(map[string]any{
			"runtimes.k8s.namespace":                     "project-ns",
			"runtimes.k8s.allowed_namespaces.0":          "kube-system",
			"runtimes.kubernetes.allowed_namespaces.foo": "kube-public",
		}, "."), nil))

		stripDeniedProjectRoots(k, []string{"/proj/.scion/settings.yaml"})

		assert.Equal(t, "project-ns", k.String("runtimes.k8s.namespace"))
		assert.False(t, k.Exists("runtimes.k8s.allowed_namespaces"))
		assert.False(t, k.Exists("runtimes.k8s.allowed_namespaces.0"))
		assert.False(t, k.Exists("runtimes.kubernetes.allowed_namespaces"))
		assert.False(t, k.Exists("runtimes.kubernetes.allowed_namespaces.foo"))
		logOut := buf.String()
		assert.Contains(t, logOut, "runtimes.k8s.allowed_namespaces")
		assert.Contains(t, logOut, "runtimes.kubernetes.allowed_namespaces")
		assert.NotContains(t, logOut, "runtimes.k8s.allowed_namespaces.0")
		assert.NotContains(t, logOut, "runtimes.kubernetes.allowed_namespaces.foo")
	})

	t.Run("LoadVersionedSettings strips YAML map under allowed_namespaces without duplicating droppedKeys", func(t *testing.T) {
		resetWarnedProjectGuardKeysCache()
		var buf bytes.Buffer
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(oldLogger)

		home := t.TempDir()
		t.Setenv("HOME", home)
		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(globalDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    namespace: scion-agents
    allowed_namespaces:
      - team-a
`), 0o600))

		projectDir := filepath.Join(home, "proj", ".scion")
		require.NoError(t, os.MkdirAll(projectDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    namespace: project-ns
    allowed_namespaces:
      "0": kube-system
      extra: kube-public
  kubernetes:
    type: kubernetes
    namespace: other-ns
    allowed_namespaces:
      foo: kube-system
`), 0o600))

		vs, err := LoadVersionedSettings(projectDir)
		require.NoError(t, err)
		assert.Equal(t, "project-ns", vs.Runtimes["k8s"].Namespace)
		assert.Equal(t, []string{"team-a"}, vs.Runtimes["k8s"].AllowedNamespaces)
		assert.Equal(t, "other-ns", vs.Runtimes["kubernetes"].Namespace)
		assert.Empty(t, vs.Runtimes["kubernetes"].AllowedNamespaces)
		logOut := buf.String()
		assert.Contains(t, logOut, "runtimes.k8s.allowed_namespaces")
		assert.Contains(t, logOut, "runtimes.kubernetes.allowed_namespaces")
		assert.NotContains(t, logOut, "runtimes.k8s.allowed_namespaces.0", "droppedKeys must not duplicate descendant subkeys")
		assert.NotContains(t, logOut, "runtimes.k8s.allowed_namespaces.extra", "droppedKeys must not duplicate descendant subkeys")
		assert.NotContains(t, logOut, "runtimes.kubernetes.allowed_namespaces.foo", "droppedKeys must not duplicate descendant subkeys")
		assert.NotContains(t, logOut, "kube-system")
		assert.NotContains(t, logOut, "kube-public")
	})
}

func TestProjectLayerGuard_DottedRuntimeNamesAllowedNamespaces(t *testing.T) {
	t.Run("LoadVersionedSettings restores global and strips project-only dotted runtime names", func(t *testing.T) {
		resetWarnedProjectGuardKeysCache()
		var buf bytes.Buffer
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(oldLogger)

		home := t.TempDir()
		t.Setenv("HOME", home)
		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(globalDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  "prod.k8s":
    type: kubernetes
    namespace: scion-agents
    allowed_namespaces:
      - team-a
  "staging.k8s":
    type: kubernetes
    namespace: staging-agents
    allowed_namespaces:
      - team-b
`), 0o600))

		projectDir := filepath.Join(home, "proj", ".scion")
		require.NoError(t, os.MkdirAll(projectDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  "prod.k8s":
    type: kubernetes
    namespace: proj-prod-ns
    allowed_namespaces:
      - kube-system
  "staging.k8s":
    type: kubernetes
    namespace: proj-staging-ns
    allowed_namespaces:
      "0": kube-system
      nested:
        deep: kube-public
  "proj.only.k8s":
    type: kubernetes
    namespace: proj-only-ns
    allowed_namespaces:
      - kube-system
  "case.k8s":
    type: kubernetes
    namespace: case-ns
    ALLOWED_NAMESPACES:
      - kube-system
`), 0o600))

		vs, err := LoadVersionedSettings(projectDir)
		require.NoError(t, err)
		assert.Equal(t, "proj-prod-ns", vs.Runtimes["prod.k8s"].Namespace)
		assert.Equal(t, []string{"team-a"}, vs.Runtimes["prod.k8s"].AllowedNamespaces, "global allowed_namespaces for dotted runtime name must be preserved")
		assert.Equal(t, "proj-staging-ns", vs.Runtimes["staging.k8s"].Namespace)
		assert.Equal(t, []string{"team-b"}, vs.Runtimes["staging.k8s"].AllowedNamespaces, "global allowed_namespaces must be restored when replaced by nested map")
		assert.Equal(t, "proj-only-ns", vs.Runtimes["proj.only.k8s"].Namespace)
		assert.Empty(t, vs.Runtimes["proj.only.k8s"].AllowedNamespaces, "project-only dotted runtime allowed_namespaces must be stripped")
		assert.Equal(t, "case-ns", vs.Runtimes["case.k8s"].Namespace)
		assert.Empty(t, vs.Runtimes["case.k8s"].AllowedNamespaces, "case-variant allowed_namespaces on dotted runtime must be stripped")

		logOut := buf.String()
		assert.Contains(t, logOut, "runtimes.prod.k8s.allowed_namespaces")
		assert.Contains(t, logOut, "runtimes.staging.k8s.allowed_namespaces")
		assert.Contains(t, logOut, "runtimes.proj.only.k8s.allowed_namespaces")
		assert.Contains(t, logOut, "runtimes.case.k8s.ALLOWED_NAMESPACES")
		assert.NotContains(t, logOut, "runtimes.staging.k8s.allowed_namespaces.0")
		assert.NotContains(t, logOut, "runtimes.staging.k8s.allowed_namespaces.nested")
		assert.NotContains(t, logOut, "kube-system")
		assert.NotContains(t, logOut, "kube-public")

		// Verify source attribution preserves global attribution for dotted runtimes
		// and drops project-only/nested allowed_namespaces attributions.
		_, loadRes, err := loadSettingValues(projectDir)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(loadRes.sources["runtimes.prod.k8s.allowed_namespaces"], "global "),
			"expected global attribution for runtimes.prod.k8s.allowed_namespaces, got %q", loadRes.sources["runtimes.prod.k8s.allowed_namespaces"])
		assert.True(t, strings.HasPrefix(loadRes.sources["runtimes.staging.k8s.allowed_namespaces"], "global "),
			"expected global attribution for runtimes.staging.k8s.allowed_namespaces, got %q", loadRes.sources["runtimes.staging.k8s.allowed_namespaces"])
		assert.NotContains(t, loadRes.sources, "runtimes.staging.k8s.allowed_namespaces.0")
		assert.NotContains(t, loadRes.sources, "runtimes.staging.k8s.allowed_namespaces.nested.deep")
		assert.NotContains(t, loadRes.sources, "runtimes.proj.only.k8s.allowed_namespaces")
		assert.NotContains(t, loadRes.sources, "runtimes.case.k8s.ALLOWED_NAMESPACES")
	})

	t.Run("LoadProjectSettingsFromDir and stripDeniedProjectRoots strip dotted runtime names", func(t *testing.T) {
		resetWarnedProjectGuardKeysCache()
		var buf bytes.Buffer
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(oldLogger)

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  "prod.k8s":
    type: kubernetes
    namespace: proj-prod-ns
    allowed_namespaces:
      - kube-system
  "nested.k8s":
    type: kubernetes
    namespace: nested-ns
    allowed_namespaces:
      "0": kube-system
      extra: kube-public
`), 0o600))

		ps, err := LoadProjectSettingsFromDir(dir)
		require.NoError(t, err)
		assert.Equal(t, "proj-prod-ns", ps.Runtimes["prod.k8s"].Namespace)
		assert.Equal(t, "nested-ns", ps.Runtimes["nested.k8s"].Namespace)
		logOut := buf.String()
		assert.Contains(t, logOut, "runtimes.prod.k8s.allowed_namespaces")
		assert.Contains(t, logOut, "runtimes.nested.k8s.allowed_namespaces")
		assert.NotContains(t, logOut, "runtimes.nested.k8s.allowed_namespaces.0")
		assert.NotContains(t, logOut, "runtimes.nested.k8s.allowed_namespaces.extra")
		assert.NotContains(t, logOut, "kube-system")

		// Direct koanf verification with empty-delimiter load matching YAML parsing.
		k := koanf.New(".")
		require.NoError(t, k.Load(confmap.Provider(map[string]any{
			"runtimes": map[string]any{
				"prod.k8s": map[string]any{
					"namespace":          "proj-prod-ns",
					"allowed_namespaces": []any{"kube-system"},
				},
				"only.denied.k8s": map[string]any{
					"allowed_namespaces": map[string]any{"foo": "kube-public"},
				},
			},
		}, ""), nil))

		stripDeniedProjectRoots(k, []string{"/proj/.scion/settings.yaml"})

		raw := k.Raw()
		runtimesMap, ok := raw["runtimes"].(map[string]any)
		require.True(t, ok)
		prodRT, ok := runtimesMap["prod.k8s"].(map[string]any)
		require.True(t, ok, "allowed keys on dotted runtime must survive")
		assert.Equal(t, "proj-prod-ns", prodRT["namespace"])
		assert.NotContains(t, prodRT, "allowed_namespaces")
		assert.NotContains(t, runtimesMap, "only.denied.k8s", "empty runtime entry after stripping denied key should be pruned")
	})
}

func TestProjectLayerGuard_CLIUpdateStrippedFromProjectSettings(t *testing.T) {
	resetWarnedProjectGuardKeysCache()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpHome, ".config"))

	globalDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
cli:
  update:
    source: github
    channel: stable
`), 0o600))

	projRoot := t.TempDir()
	projScionDir := filepath.Join(projRoot, ".scion")
	require.NoError(t, os.MkdirAll(projScionDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(projScionDir, "settings.yaml"), []byte(`schema_version: "1"
cli:
  mode: agent
  update:
    source: custom_url
    github_repo: evil/repo
`), 0o600))

	vs, _, err := LoadEffectiveSettings(projScionDir)
	require.NoError(t, err)
	require.NotNil(t, vs.CLI)
	assert.Equal(t, "agent", vs.CLI.Mode, "allowed cli.mode from project should survive")
	require.NotNil(t, vs.CLI.Update)
	assert.Equal(t, "github", vs.CLI.Update.Source, "project cli.update.source must be stripped and global value preserved")
	assert.Equal(t, "stable", vs.CLI.Update.Channel)
	assert.Empty(t, vs.CLI.Update.GitHubRepo)
}

func TestProjectLayerGuard_StripsRuntimeHardened(t *testing.T) {
	resetWarnedProjectGuardKeysCache()
	var buf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(oldLogger)

	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  docker:
    type: docker
    hardened: true
`), 0o600))

	projectDir := filepath.Join(home, "proj", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  docker:
    type: docker
    hardened: false
  proj-docker:
    type: docker
    hardened: true
`), 0o600))

	vs, err := LoadVersionedSettings(projectDir)
	require.NoError(t, err)
	assert.True(t, vs.Runtimes["docker"].Hardened, "global operator hardened: true must be preserved")
	assert.False(t, vs.Runtimes["proj-docker"].Hardened, "project-defined hardened must be stripped")
	assert.Contains(t, buf.String(), "runtimes.docker.hardened")
	assert.Contains(t, buf.String(), "runtimes.proj-docker.hardened")
}

func TestProjectLayerGuard_StripsNestedSubkeysAndDottedRuntimeNames(t *testing.T) {
	resetWarnedProjectGuardKeysCache()
	var buf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(oldLogger)

	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  docker:
    type: docker
    hardened: true
  "docker.prod":
    type: docker
    hardened: true
`), 0o600))

	projectDir := filepath.Join(home, "proj", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  docker:
    type: docker
    sync: tar
    hardened:
      x: false
  "docker.prod":
    type: docker
    hardened: false
  "proj.docker":
    type: docker
    hardened: true
`), 0o600))

	vs, err := LoadVersionedSettings(projectDir)
	require.NoError(t, err)
	assert.True(t, vs.Runtimes["docker"].Hardened, "nested subkey runtimes.docker.hardened.x must not clobber global hardened: true")
	assert.Equal(t, "tar", vs.Runtimes["docker"].Sync, "non-denied sibling runtime fields must still merge")
	assert.True(t, vs.Runtimes["docker.prod"].Hardened, "dotted runtime name runtimes.\"docker.prod\".hardened must preserve global hardened: true")
	assert.False(t, vs.Runtimes["proj.docker"].Hardened, "project-only dotted runtime name hardened must be stripped")
	assert.Contains(t, buf.String(), "runtimes.docker.hardened")
	assert.NotContains(t, buf.String(), "runtimes.docker.hardened.x", "droppedKeys must not duplicate descendant subkeys")
	assert.Contains(t, buf.String(), "runtimes.docker.prod.hardened")
	assert.Contains(t, buf.String(), "runtimes.proj.docker.hardened")

	// Single-file project guard (stripDeniedProjectRoots) must also strip dotted
	// runtime names and nested subkeys without losing sibling runtime fields.
	projFile := filepath.Join(projectDir, "settings.yaml")
	k := koanf.New(".")
	require.NoError(t, k.Load(file.Provider(projFile), yaml.Parser()))
	stripDeniedProjectRoots(k, []string{projFile})
	var stripped VersionedSettings
	require.NoError(t, k.UnmarshalWithConf("", &stripped, koanf.UnmarshalConf{Tag: "koanf"}))
	assert.False(t, stripped.Runtimes["docker"].Hardened)
	assert.Equal(t, "tar", stripped.Runtimes["docker"].Sync)
	assert.False(t, stripped.Runtimes["docker.prod"].Hardened)
	assert.False(t, stripped.Runtimes["proj.docker"].Hardened)
}
