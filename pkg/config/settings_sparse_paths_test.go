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
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sparsePathsSettingsYAML = `schema_version: "1"
active_profile: gke
runtimes:
  k8s:
    type: kubernetes
profiles:
  gke:
    runtime: k8s
    sparse_paths:
      - services/api
      - pkg/shared
  plain:
    runtime: k8s
`

func TestSparsePathsSettings_ParseFromFile_NoUnknownKeyWarning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.yaml")
	require.NoError(t, os.WriteFile(path, []byte(sparsePathsSettingsYAML), 0o644))

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	vs, err := LoadVersionedSettings(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"services/api", "pkg/shared"}, vs.Profiles["gke"].SparsePaths)
	assert.Empty(t, vs.Profiles["plain"].SparsePaths)
	assert.NotContains(t, buf.String(), "sparse_paths",
		"sparse_paths must be recognized, not warned about: %s", buf.String())
}

func TestSparsePathsSettings_JSONRoundTrip(t *testing.T) {
	in := VersionedSettings{
		Profiles: map[string]V1ProfileConfig{
			"gke": {Runtime: "k8s", SparsePaths: []string{"services/api", "pkg/core"}},
		},
	}
	raw, err := json.Marshal(in)
	require.NoError(t, err)

	var out VersionedSettings
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, []string{"services/api", "pkg/core"}, out.Profiles["gke"].SparsePaths)
}

func TestSparsePathsSettings_Schema(t *testing.T) {
	errs, err := ValidateSettings([]byte(sparsePathsSettingsYAML), "1")
	require.NoError(t, err)
	assert.Empty(t, errs)

	for _, bad := range []string{`["-flag"]`, `["/abs"]`, `["services/*"]`, `[""]`, `"not-a-list"`} {
		doc := "schema_version: \"1\"\nprofiles:\n  p:\n    runtime: k8s\n    sparse_paths: " + bad + "\n"
		errs, err := ValidateSettings([]byte(doc), "1")
		require.NoError(t, err)
		assert.NotEmpty(t, errs, "sparse_paths %s must be rejected", bad)
	}
}

func TestSparsePathsAgentSchema(t *testing.T) {
	for _, good := range []string{
		`{"sparse_paths": ["services/api", "pkg/foo/bar"]}`,
		`{"sparse_paths": []}`,
		`{"sparse_paths": null}`,
	} {
		errs, err := ValidateAgentConfig([]byte(good), "1")
		require.NoError(t, err)
		assert.Empty(t, errs, "expected %s to pass agent schema", good)
	}

	for _, bad := range []string{
		`{"sparse_paths": ["-flag"]}`,
		`{"sparse_paths": ["/abs"]}`,
		`{"sparse_paths": ["services/*"]}`,
		`{"sparse_paths": [""]}`,
		`{"sparse_paths": "services/api"}`,
	} {
		errs, err := ValidateAgentConfig([]byte(bad), "1")
		require.NoError(t, err)
		assert.NotEmpty(t, errs, "expected %s to be rejected by agent schema", bad)
	}
}

func TestResolveSparsePathsWithSource(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(sparsePathsSettingsYAML), 0o644))
	vs, err := LoadVersionedSettings(dir)
	require.NoError(t, err)

	got, src := vs.ResolveSparsePathsWithSource("gke")
	assert.Equal(t, []string{"services/api", "pkg/shared"}, got)
	assert.Equal(t, "profiles.gke.sparse_paths", src)

	// Mutating returned slice must not mutate settings.
	got[0] = "mutated"
	got2, _ := vs.ResolveSparsePathsWithSource("gke")
	assert.Equal(t, []string{"services/api", "pkg/shared"}, got2)

	got, src = vs.ResolveSparsePathsWithSource("")
	assert.Equal(t, []string{"services/api", "pkg/shared"}, got)
	assert.Equal(t, "profiles.gke.sparse_paths", src)

	got, src = vs.ResolveSparsePathsWithSource("plain")
	assert.Nil(t, got)
	assert.Equal(t, "", src)

	var nilVS *VersionedSettings
	got, src = nilVS.ResolveSparsePathsWithSource("gke")
	assert.Nil(t, got)
	assert.Equal(t, "", src)
}

func TestMergeScionConfig_SparsePaths(t *testing.T) {
	base := &api.ScionConfig{SparsePaths: []string{"services/api"}}
	merged := MergeScionConfig(base, &api.ScionConfig{SparsePaths: []string{"pkg/core"}})
	assert.Equal(t, []string{"pkg/core"}, merged.SparsePaths)

	inherited := MergeScionConfig(base, &api.ScionConfig{})
	assert.Equal(t, []string{"services/api"}, inherited.SparsePaths)
	// Cloned: mutating inherited must not mutate base.
	inherited.SparsePaths[0] = "mutated"
	assert.Equal(t, []string{"services/api"}, base.SparsePaths)
}

func TestTemplateLoadConfig_SparsePaths(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    []string
		wantErr bool
	}{
		{name: "valid", content: "sparse_paths:\n  - services/api\n  - pkg/foo\n", want: []string{"services/api", "pkg/foo"}},
		{name: "flag rejected", content: "sparse_paths:\n  - -flag\n", wantErr: true},
		{name: "traversal rejected", content: "sparse_paths:\n  - ../escape\n", wantErr: true},
		{name: "glob rejected", content: "sparse_paths:\n  - services/*\n", wantErr: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "scion-agent.yaml"), []byte(tt.content), 0o644))
			tpl := &Template{Name: "test", Path: dir}
			cfg, err := tpl.LoadConfig()
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "sparse_paths")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.SparsePaths)
		})
	}
}

func TestValidateTemplatePreflightBytes_SparsePaths(t *testing.T) {
	findings, err := ValidateTemplatePreflightBytes("scion-agent.yaml", []byte("sparse_paths:\n  - ../escape\n"))
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.Equal(t, "sparse_paths", findings[0].Path)
}

func TestValidateInstanceAgentDefaults_SparsePaths(t *testing.T) {
	errs := validateInstanceAgentDefaults("server.broker.instances[0].agent_defaults", &V1InstanceAgentDefaults{
		SparsePaths: []string{"services/api", "../escape"},
	})
	require.NotEmpty(t, errs)
	assert.Equal(t, "server.broker.instances[0].agent_defaults.sparse_paths", errs[0].Path)
}

func TestValidateSettings_SparsePathsSemanticValidation(t *testing.T) {
	for _, bad := range []string{`["../escape"]`, `[".git"]`, `["services/api /"]`, `["services//api"]`} {
		doc := "schema_version: \"1\"\nprofiles:\n  p:\n    runtime: k8s\n    sparse_paths: " + bad + "\n"
		errs, err := ValidateSettings([]byte(doc), "1")
		require.NoError(t, err)
		require.NotEmpty(t, errs, "ValidateSettings must reject profile sparse_paths %s", bad)
		assert.Equal(t, "profiles.p.sparse_paths", errs[0].Path)
	}

	instDoc := `schema_version: "1"
server:
  broker:
    instances:
      - key: local
        name: local
        runtime_target:
          type: docker
        agent_defaults:
          sparse_paths:
            - ../escape
`
	errs, err := ValidateSettings([]byte(instDoc), "1")
	require.NoError(t, err)
	require.NotEmpty(t, errs, "ValidateSettings must reject instance agent_defaults.sparse_paths traversal")
	found := false
	for _, e := range errs {
		if e.Path == "server.broker.instances[0].agent_defaults.sparse_paths" {
			found = true
			break
		}
	}
	assert.True(t, found, "expected error on server.broker.instances[0].agent_defaults.sparse_paths, got %+v", errs)

	// ValidateAgentConfig also rejects segment-level violations.
	agentErrs, err := ValidateAgentConfig([]byte(`{"sparse_paths": ["../escape"]}`), "1")
	require.NoError(t, err)
	require.NotEmpty(t, agentErrs)
	assert.Equal(t, "sparse_paths", agentErrs[0].Path)
}
