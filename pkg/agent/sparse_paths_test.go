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

package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplySparsePaths(t *testing.T) {
	tests := []struct {
		name      string
		gc        *api.GitCloneConfig
		in        sparsePathsInput
		wantPaths []string
		wantEnv   string
	}{
		{
			name: "unset leaves gc and env untouched",
			gc:   &api.GitCloneConfig{URL: "https://example.com/r.git"},
		},
		{
			name:      "request gc sparsePaths normalized and exported",
			gc:        &api.GitCloneConfig{URL: "https://example.com/r.git", SparsePaths: []string{"services/api/", "services/api"}},
			wantPaths: []string{"services/api"},
			wantEnv:   `["services/api"]`,
		},
		{
			name:      "profile sparse_paths applies when template unset",
			gc:        &api.GitCloneConfig{URL: "https://example.com/r.git"},
			in:        sparsePathsInput{Profile: []string{"pkg/core", "docs/"}, ProfileSource: "profiles.gke.sparse_paths"},
			wantPaths: []string{"pkg/core", "docs"},
			wantEnv:   `["pkg/core","docs"]`,
		},
		{
			name:      "template wins over profile and request",
			gc:        &api.GitCloneConfig{URL: "https://example.com/r.git", SparsePaths: []string{"req/path"}},
			in:        sparsePathsInput{Template: []string{"services/api"}, Profile: []string{"pkg/core"}, ProfileSource: "profiles.gke.sparse_paths"},
			wantPaths: []string{"services/api"},
			wantEnv:   `["services/api"]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := *tt.gc
			orig.SparsePaths = append([]string(nil), tt.gc.SparsePaths...)
			env := map[string]string{}

			got, err := applySparsePaths(tt.gc, env, tt.in)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.wantPaths, got.SparsePaths)
			assert.Equal(t, tt.wantEnv, env[api.EnvGitSparsePaths])
			// Original gc must not be mutated.
			assert.Equal(t, orig.SparsePaths, tt.gc.SparsePaths)
		})
	}
}

func TestApplySparsePaths_NoGitClone(t *testing.T) {
	env := map[string]string{}
	got, err := applySparsePaths(nil, env, sparsePathsInput{Template: []string{"services/api"}})
	require.NoError(t, err)
	assert.Nil(t, got)
	assert.Empty(t, env)
}

func TestApplySparsePaths_InvalidNamesSource(t *testing.T) {
	_, err := applySparsePaths(&api.GitCloneConfig{URL: "https://example.com/r.git"}, map[string]string{},
		sparsePathsInput{Profile: []string{"../escape"}, ProfileSource: "profiles.gke.sparse_paths"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "profiles.gke.sparse_paths")

	_, err = applySparsePaths(&api.GitCloneConfig{URL: "https://example.com/r.git"}, map[string]string{},
		sparsePathsInput{Template: []string{"-flag"}, Profile: []string{"pkg/ok"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sparse_paths in the agent or template config")

	_, err = applySparsePaths(&api.GitCloneConfig{URL: "https://example.com/r.git", SparsePaths: []string{"/abs"}}, map[string]string{},
		sparsePathsInput{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gitClone.sparsePaths")
}

func TestApplySparsePaths_FlatInstanceRung(t *testing.T) {
	vs := &config.VersionedSettings{
		ActiveProfile: "batch",
		Profiles:      map[string]config.V1ProfileConfig{"batch": {Runtime: "docker", SparsePaths: []string{"legacy/path"}}},
	}
	view := agentDefaultsView(vs, &config.V1InstanceAgentDefaults{SparsePaths: []string{"services/api"}})

	var in sparsePathsInput
	in.Profile, in.ProfileSource = view.ResolveSparsePathsWithSource("")
	env := map[string]string{}
	gc, err := applySparsePaths(&api.GitCloneConfig{URL: "https://example.com/r.git"}, env, in)
	require.NoError(t, err)
	assert.Equal(t, []string{"services/api"}, gc.SparsePaths)
	assert.Equal(t, `["services/api"]`, env[api.EnvGitSparsePaths])

	in.Template = []string{"pkg/override"}
	gc, err = applySparsePaths(&api.GitCloneConfig{URL: "https://example.com/r.git"}, env, in)
	require.NoError(t, err)
	assert.Equal(t, []string{"pkg/override"}, gc.SparsePaths)
	assert.Equal(t, `["pkg/override"]`, env[api.EnvGitSparsePaths])

	badView := agentDefaultsView(vs, &config.V1InstanceAgentDefaults{SparsePaths: []string{"../escape"}})
	in = sparsePathsInput{}
	in.Profile, in.ProfileSource = badView.ResolveSparsePathsWithSource("")
	_, err = applySparsePaths(&api.GitCloneConfig{URL: "https://example.com/r.git"}, nil, in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server.broker.instances[docker-1].agent_defaults.sparse_paths")
}

func TestStartSparsePaths_Precedence(t *testing.T) {
	settingsYAML := `schema_version: "1"
active_profile: sparse-prof
runtimes:
  k8s:
    type: kubernetes
profiles:
  sparse-prof:
    runtime: k8s
    sparse_paths:
      - services/profile
  plain:
    runtime: k8s
`
	startWith := func(t *testing.T, templateJSON string, opts api.StartOptions) runtime.RunConfig {
		t.Helper()
		f := newSharedDirStorageRunFixture(t)
		require.NoError(t, os.WriteFile(filepath.Join(f.globalScionDir, "settings.yaml"),
			[]byte(settingsYAML), 0o644))
		if templateJSON != "" {
			require.NoError(t, os.WriteFile(filepath.Join(f.globalScionDir, "templates", "default", "scion-agent.json"),
				[]byte(templateJSON), 0o644))
		}
		var captured runtime.RunConfig
		mockRT := &runtime.MockRuntime{
			NameFunc: func() string { return "kubernetes" },
			RunFunc: func(ctx context.Context, config runtime.RunConfig) (string, error) {
				captured = config
				return "mock-id", nil
			},
		}
		opts.Name = "sp-agent"
		opts.ProjectPath = f.projectScionDir
		opts.NoAuth = true
		if opts.GitClone == nil {
			opts.GitClone = &api.GitCloneConfig{URL: "https://example.com/repo.git", Branch: "main"}
		}
		opts.Env = map[string]string{
			"SCION_AGENT_ID":      "agent-sp",
			"SCION_PROJECT_ID":    "pid-sp",
			"SCION_GIT_CLONE_URL": opts.GitClone.URL,
			gitDepthEnvKey:        "1",
		}
		_, err := NewManager(mockRT).Start(context.Background(), opts)
		require.NoError(t, err)
		return captured
	}

	t.Run("profile sparse_paths reaches container env", func(t *testing.T) {
		cfg := startWith(t, "", api.StartOptions{Profile: "sparse-prof"})
		got, ok := runEnvValue(cfg, api.EnvGitSparsePaths)
		require.True(t, ok)
		assert.Equal(t, `["services/profile"]`, got)
	})

	t.Run("template sparse_paths overrides profile", func(t *testing.T) {
		cfg := startWith(t, `{"default_harness_config": "test-harness", "sparse_paths": ["services/tpl/", "pkg/shared"]}`,
			api.StartOptions{Profile: "sparse-prof"})
		got, ok := runEnvValue(cfg, api.EnvGitSparsePaths)
		require.True(t, ok)
		assert.Equal(t, `["services/tpl","pkg/shared"]`, got)
	})

	t.Run("inline config sparse_paths overrides template and profile", func(t *testing.T) {
		cfg := startWith(t, `{"default_harness_config": "test-harness", "sparse_paths": ["services/tpl"]}`,
			api.StartOptions{Profile: "sparse-prof", InlineConfig: &api.ScionConfig{SparsePaths: []string{"services/inline"}}})
		got, ok := runEnvValue(cfg, api.EnvGitSparsePaths)
		require.True(t, ok)
		assert.Equal(t, `["services/inline"]`, got)
	})

	t.Run("unset leaves SCION_GIT_SPARSE_PATHS absent", func(t *testing.T) {
		cfg := startWith(t, "", api.StartOptions{Profile: "plain"})
		_, ok := runEnvValue(cfg, api.EnvGitSparsePaths)
		assert.False(t, ok)
	})
}

func TestApplySparsePaths_ClearsStaleEnvWhenUnset(t *testing.T) {
	env := map[string]string{api.EnvGitSparsePaths: `["injected/path"]`}
	got, err := applySparsePaths(&api.GitCloneConfig{URL: "https://example.com/r.git"}, env, sparsePathsInput{})
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.NotContains(t, env, api.EnvGitSparsePaths)

	env2 := map[string]string{api.EnvGitSparsePaths: `["injected/path"]`}
	got, err = applySparsePaths(nil, env2, sparsePathsInput{})
	require.NoError(t, err)
	assert.Nil(t, got)
	assert.NotContains(t, env2, api.EnvGitSparsePaths)
}

func TestBuildTrackedAgentEnv_DropsUntrustedSparsePathsEnv(t *testing.T) {
	assert.True(t, config.IsReservedLifecycleEnvKey(api.EnvGitSparsePaths))
	assert.True(t, config.IsHubOnlyEnvKey(api.EnvGitSparsePaths))

	scionCfg := &api.ScionConfig{
		Env: map[string]string{
			api.EnvGitSparsePaths: `["-injected"]`,
			"NORMAL_VAR":          "ok",
		},
	}
	tracked, _, _, _ := buildTrackedAgentEnv(nil, scionCfg, nil, nil, nil, nil, nil, false)
	assert.NotContains(t, tracked.entries, api.EnvGitSparsePaths, "must drop untrusted %s from agent config env", api.EnvGitSparsePaths)
	assert.Contains(t, tracked.entries, "NORMAL_VAR")
}
