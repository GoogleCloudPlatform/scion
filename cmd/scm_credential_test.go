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
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch/gitlabfake"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging/loglevel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	glCredRepoKey  = "GL_ACME_GRP__SUB__PRIVATE_CONFIGS"
	glCredSubKey   = "GL_ACME_GRP__SUB"
	glCredGroupKey = "GL_ACME_GRP"
	glCredSource   = "https://gitlab.com/acme-grp/sub/private.configs/-/tree/main/harness-configs/custom?ref_type=heads"
)

func clearGitLabCredentialEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		glCredRepoKey, glCredSubKey, glCredGroupKey, "GITLAB_TOKEN",
		"GL_OTHER_GRP", "GITHUB_TOKEN", "GH_ACME_GRP",
	} {
		t.Setenv(name, "")
	}
}

func TestRemoteFetchCredential_GitLab(t *testing.T) {
	t.Cleanup(func() { loglevel.Reset(false) })
	loglevel.Apply(loglevel.Spec{Default: slog.LevelDebug}, loglevel.SourceFlag)
	require.True(t, util.DebugEnabled(), "debug output must be on for the log assertions")

	tests := []struct {
		name     string
		env      map[string]string
		want     string
		wantName string
	}{
		{
			"repo key beats subgroup, group, and default",
			map[string]string{glCredRepoKey: "fake-gl-repo", glCredSubKey: "fake-gl-sub", glCredGroupKey: "fake-gl-grp", "GITLAB_TOKEN": "fake-gl-def"},
			"fake-gl-repo", glCredRepoKey,
		},
		{
			"subgroup key beats group and default",
			map[string]string{glCredSubKey: "fake-gl-sub", glCredGroupKey: "fake-gl-grp", "GITLAB_TOKEN": "fake-gl-def"},
			"fake-gl-sub", glCredSubKey,
		},
		{
			"group key beats default",
			map[string]string{glCredGroupKey: "fake-gl-grp", "GITLAB_TOKEN": "fake-gl-def"},
			"fake-gl-grp", glCredGroupKey,
		},
		{
			"default when no convention key",
			map[string]string{"GITLAB_TOKEN": "fake-gl-def"},
			"fake-gl-def", "GITLAB_TOKEN",
		},
		{
			"github tokens are never offered to gitlab",
			map[string]string{"GITHUB_TOKEN": "fake-gh-tok", "GH_ACME_GRP": "fake-gh-grp"},
			"", "",
		},
		{
			"keys for another group are ignored",
			map[string]string{"GL_OTHER_GRP": "fake-other-gl"},
			"", "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearGitLabCredentialEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			var got scmfetch.Credential
			stderr := captureStderr(t, func() { got = remoteFetchCredential(glCredSource) })
			assert.Equal(t, tt.want, got.Token)
			if tt.want == "" {
				assert.Equal(t, scmfetch.CredAnonymous, got.Kind)
				assert.Equal(t, scmfetch.AnonScope, got.Scope)
			} else {
				assert.Equal(t, scmfetch.CredEnv, got.Kind)
				assert.True(t, strings.HasPrefix(got.Scope, "gitlab:env:"))
			}
			if tt.wantName != "" {
				assert.Contains(t, stderr, "gitlab: using credential "+tt.wantName)
			}
			for k, v := range tt.env {
				assert.NotContains(t, stderr, v, "log contains the value of %s", k)
			}
		})
	}
}

func stubGitLabFetch(t *testing.T, repoPath, token, filePath, body string) *gitlabfake.Server {
	t.Helper()
	const sha = "cccccccccccccccccccccccccccccccccccccccc"

	fake := gitlabfake.New()
	t.Cleanup(fake.Close)
	fake.AddRepo(&gitlabfake.Repo{
		Path:           repoPath,
		Private:        true,
		AcceptedTokens: []string{token},
		DefaultBranch:  "main",
		Branches:       map[string]string{"main": sha},
		Commits: map[string]*gitlabfake.Commit{
			sha: {
				SHA: sha,
				Files: map[string]gitlabfake.FileEntry{
					filePath: {Content: []byte(body)},
				},
			},
		},
	})

	glClient := gitlabfetch.New(gitlabfetch.Options{
		Endpoint: gitlabfetch.DefaultEndpoint(),
		Doer:     fake.Doer(),
		Cooldown: scmfetch.NewCooldown(nil),
	})
	reg := scmfetch.NewRegistry(nil)
	gitlabfetch.Register(reg, glClient)
	t.Cleanup(config.SetSCMRegistryForTest(reg))
	return fake
}

func TestResolveInstallSource_GitLabSendsCredential(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "")
	clearGitLabCredentialEnv(t)
	t.Setenv("GITHUB_TOKEN", "ghp_must_not_leak")
	t.Setenv(glCredSubKey, "fake-gl-sub-cred")
	t.Setenv("GITLAB_TOKEN", "fake-gl-def-cred")

	fake := stubGitLabFetch(t, "acme-grp/sub/private.configs", "fake-gl-sub-cred",
		"harness-configs/custom/config.yaml", "harness: claude\n")

	localPath, cleanup, err := resolveInstallSource(glCredSource)
	require.NoError(t, err)
	require.NotNil(t, cleanup)
	defer cleanup()

	assert.FileExists(t, filepath.Join(localPath, "config.yaml"))
	reqs := fake.Requests()
	require.NotEmpty(t, reqs)
	for _, r := range reqs {
		assert.Equal(t, "Bearer fake-gl-sub-cred", r.Authorization)
	}
}

func TestRunTemplateImport_GitLabSendsCredential(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "")
	t.Chdir(t.TempDir())
	clearGitLabCredentialEnv(t)
	t.Setenv("GITHUB_TOKEN", "ghp_must_not_leak")
	t.Setenv("GL_ACME_GRP__SUB__PRIVATE_TEMPLATES", "fake-gl-repo-cred")
	t.Setenv(glCredSubKey, "fake-gl-sub-cred")

	fake := stubGitLabFetch(t, "acme-grp/sub/private.templates", "fake-gl-repo-cred",
		".scion/templates/reviewer/scion-agent.yaml", "harness: claude\n")

	cmd := newTemplateImportTestCmd(t)
	require.NoError(t, cmd.Flags().Set("dry-run", "true"))
	var runErr error
	stdout := captureStdout(t, func() {
		runErr = runTemplateImport(cmd, []string{
			"https://gitlab.com/acme-grp/sub/private.templates/-/tree/main/.scion/templates/reviewer?ref_type=heads",
		})
	})
	require.NoError(t, runErr)
	assert.Contains(t, stdout, "claude", "dry run should report the fetched template")

	reqs := fake.Requests()
	require.NotEmpty(t, reqs)
	for _, r := range reqs {
		assert.Equal(t, "Bearer fake-gl-repo-cred", r.Authorization)
	}
}

// TestCLI_GitLabUsesHTTPSProxyWithoutGit mirrors TestCLI_UsesHTTPSProxyWithoutGit
// for GitLab, proving that the default CLI GitLab fetch path uses
// remotefetch.NetworkSystem (honouring HTTPS_PROXY) without git on PATH.
func TestCLI_GitLabUsesHTTPSProxyWithoutGit(t *testing.T) {
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(probeSrv.Close)
	probeResp, err := http.DefaultClient.Get(probeSrv.URL)
	require.NoError(t, err)
	_ = probeResp.Body.Close()

	var proxyHit bool
	var mu sync.Mutex
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		proxyHit = true
		mu.Unlock()
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	t.Cleanup(proxySrv.Close)

	exe, err := os.Executable()
	require.NoError(t, err)

	sub := exec.Command(exe, "-test.run=^TestCLI_GitLabUsesHTTPSProxyWithoutGitHelper$")
	var filteredEnv []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "HTTPS_PROXY=") ||
			strings.HasPrefix(upper, "HTTP_PROXY=") ||
			strings.HasPrefix(upper, "NO_PROXY=") ||
			strings.HasPrefix(upper, "PATH=") ||
			strings.HasPrefix(upper, "HOME=") {
			continue
		}
		filteredEnv = append(filteredEnv, kv)
	}
	sub.Env = append(filteredEnv,
		"GO_WANT_HELPER_PROCESS=1",
		"HOME="+t.TempDir(),
		"PATH=",
		"HTTPS_PROXY="+proxySrv.URL,
		"NO_PROXY=",
	)
	out, err := sub.CombinedOutput()
	require.NoError(t, err, "helper subprocess failed: %s", string(out))

	mu.Lock()
	gotHit := proxyHit
	mu.Unlock()
	assert.True(t, gotHit, "CLI GitLab NetworkSystem transport must route through HTTPS_PROXY")
}

func TestCLI_GitLabUsesHTTPSProxyWithoutGitHelper(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	lim := scmfetch.ImportLocalLimits()
	lim.MaxDownload = 1 << 20
	_, err := config.FetchRemoteTemplateWithOptions(context.Background(),
		"https://gitlab.com/acme/repo/-/tree/main/templates/demo",
		config.FetchOptions{SCMLimits: &lim})
	require.Error(t, err)
}
