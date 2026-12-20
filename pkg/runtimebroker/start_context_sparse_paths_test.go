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
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartContext_SparsePathsRelayAndScrubbing(t *testing.T) {
	cfg := DefaultServerConfig()
	cfg.StateDir = t.TempDir()
	srv := newTestServerForStartContext(t, cfg)

	t.Run("emits normalized SCION_GIT_SPARSE_PATHS and classifies plain", func(t *testing.T) {
		sc, err := srv.buildStartContext(context.Background(), startContextInputs{
			Name:        "agent-1",
			ProjectPath: "/some/path",
			Config: &CreateAgentConfig{
				GitClone: &api.GitCloneConfig{
					URL:         "https://github.com/example/repo.git",
					Branch:      "main",
					SparsePaths: []string{"services/api/", "pkg/core", "services/api"},
				},
			},
			EnvClassifications: map[string]api.EnvKind{},
			HTTPRequest:        httptest.NewRequest("POST", "/api/v1/agents", nil),
			Operation:          opCreate,
		})
		require.NoError(t, err)
		assert.Equal(t, `["services/api","pkg/core"]`, sc.Opts.Env[api.EnvGitSparsePaths])
		assert.Equal(t, api.EnvKindPlain, sc.EnvClassifications[api.EnvGitSparsePaths])
	})

	t.Run("scrubs untrusted SCION_GIT_SPARSE_PATHS from env when absent in GitClone", func(t *testing.T) {
		sc, err := srv.buildStartContext(context.Background(), startContextInputs{
			Name:        "agent-1",
			ProjectPath: "/some/path",
			ResolvedEnv: map[string]string{
				api.EnvGitSparsePaths: `["-injected"]`,
			},
			Config: &CreateAgentConfig{
				Env: []string{api.EnvGitSparsePaths + `=["-injected"]`},
				GitClone: &api.GitCloneConfig{
					URL:    "https://github.com/example/repo.git",
					Branch: "main",
				},
			},
			EnvClassifications: map[string]api.EnvKind{
				api.EnvGitSparsePaths: api.EnvKindPlain,
			},
			HTTPRequest: httptest.NewRequest("POST", "/api/v1/agents", nil),
			Operation:   opCreate,
		})
		require.NoError(t, err)
		assert.NotContains(t, sc.Opts.Env, api.EnvGitSparsePaths)
		assert.NotContains(t, sc.EnvClassifications, api.EnvGitSparsePaths)
	})

	t.Run("rejects invalid gitClone.sparsePaths with 400", func(t *testing.T) {
		_, err := srv.buildStartContext(context.Background(), startContextInputs{
			Name:        "agent-1",
			ProjectPath: "/some/path",
			Config: &CreateAgentConfig{
				GitClone: &api.GitCloneConfig{
					URL:         "https://github.com/example/repo.git",
					Branch:      "main",
					SparsePaths: []string{"../escape"},
				},
			},
			HTTPRequest: httptest.NewRequest("POST", "/api/v1/agents", nil),
			Operation:   opCreate,
		})
		require.Error(t, err)
		var scErr *startContextError
		require.ErrorAs(t, err, &scErr)
		assert.Equal(t, http.StatusBadRequest, scErr.Status)
		assert.Contains(t, scErr.Message, "sparsePaths")
	})
}
