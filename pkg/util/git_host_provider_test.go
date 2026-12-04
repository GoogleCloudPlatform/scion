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

package util

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

func TestScopedCredentialHelperEnv_PerProvider(t *testing.T) {
	const tok = "fake-tok-val"
	cases := []struct {
		name       string
		provider   scm.Provider
		url        string
		wantKey    string
		wantHelper string
	}{
		{
			name:       "github",
			provider:   scm.GitHub,
			url:        "https://github.com/acme/repo.git",
			wantKey:    "credential.https://github.com.helper",
			wantHelper: `!f() { echo username=oauth2; echo "password=${SCION_SCOPED_GIT_CREDENTIAL}"; }; f`,
		},
		{
			name:       "gitlab",
			provider:   scm.GitLab,
			url:        "https://gitlab.com/grp/sub/proj.git",
			wantKey:    "credential.https://gitlab.com.helper",
			wantHelper: `!f() { echo username=oauth2; echo "password=${SCION_SCOPED_GIT_CREDENTIAL}"; }; f`,
		},
		{
			name:       "azuredevops",
			provider:   scm.AzureDevOps,
			url:        "https://dev.azure.com/myorg/myproj/_git/myrepo",
			wantKey:    "credential.https://dev.azure.com.helper",
			wantHelper: `!f() { echo username=pat; echo "password=${SCION_SCOPED_GIT_CREDENTIAL}"; }; f`,
		},
		{
			name:       "bitbucket",
			provider:   scm.Bitbucket,
			url:        "https://bitbucket.org/ws/repo.git",
			wantKey:    "credential.https://bitbucket.org.helper",
			wantHelper: `!f() { echo username=x-token-auth; echo "password=${SCION_SCOPED_GIT_CREDENTIAL}"; }; f`,
		},
		{
			name:       "empty_defaults_oauth2",
			provider:   "",
			url:        "https://git.example.test/org/repo.git",
			wantKey:    "credential.https://git.example.test.helper",
			wantHelper: `!f() { echo username=oauth2; echo "password=${SCION_SCOPED_GIT_CREDENTIAL}"; }; f`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, ok := ScopedCredentialHelperEnv(nil, tc.url, tok, tc.provider)
			if !ok {
				t.Fatalf("ScopedCredentialHelperEnv(%q, %q) returned ok=false", tc.url, tc.provider)
			}
			helpers := effectiveHelpers(t, env)
			want := tc.wantKey + "=" + tc.wantHelper
			if len(helpers) != 1 || helpers[0] != want {
				t.Fatalf("effective helpers = %q, want [%q]", helpers, want)
			}
			for _, kv := range env {
				if strings.HasPrefix(kv, "GIT_CONFIG_VALUE_") && strings.Contains(kv, tok) {
					t.Errorf("token leaked into config value %q", kv)
				}
			}
			if got := envValues(env, scopedGitCredentialEnv); len(got) != 1 || got[0] != tok {
				t.Errorf("%s = %q, want [%q]", scopedGitCredentialEnv, got, tok)
			}
		})
	}

	t.Run("unknown_non_empty_provider_refused", func(t *testing.T) {
		base := []string{"FOO=bar"}
		env, ok := ScopedCredentialHelperEnv(base, "https://github.com/acme/repo.git", tok, scm.Provider("bogus"))
		if ok {
			t.Fatal("expected ok=false for unrecognized provider")
		}
		if len(env) != 1 || env[0] != "FOO=bar" {
			t.Errorf("expected base returned unchanged, got %s", testutil.FormatEnvSlice(env))
		}
	})
}

func TestScopedCredentialHelperTable_MatchesSCMGitAuth(t *testing.T) {
	for _, p := range []scm.Provider{scm.GitHub, scm.GitLab, scm.AzureDevOps, scm.Bitbucket} {
		auth := p.GitAuth()
		helper, ok := scopedCredentialHelperFor(p)
		if !ok {
			t.Fatalf("scopedCredentialHelperFor(%q) returned ok=false", p)
		}
		wantUser := "username=" + auth.Username
		if !strings.Contains(helper, wantUser) {
			t.Errorf("scopedCredentialHelperFor(%q) = %q, missing %q", p, helper, wantUser)
		}
	}
}

func TestHostGitRemoteEnv_PerProviderHelperAndDrops(t *testing.T) {
	const tok = "fake-remote-tok"
	cases := []struct {
		name       string
		provider   scm.Provider
		url        string
		wantKey    string
		wantHelper string
	}{
		{
			name:       "github",
			provider:   scm.GitHub,
			url:        "https://github.com/acme/repo.git",
			wantKey:    "credential.https://github.com.helper",
			wantHelper: scopedCredentialHelperOAuth2,
		},
		{
			name:       "gitlab",
			provider:   scm.GitLab,
			url:        "https://gitlab.com/grp/sub/proj.git",
			wantKey:    "credential.https://gitlab.com.helper",
			wantHelper: scopedCredentialHelperOAuth2,
		},
		{
			name:       "azuredevops_dev_azure",
			provider:   scm.AzureDevOps,
			url:        "https://dev.azure.com/myorg/myproj/_git/myrepo",
			wantKey:    "credential.https://dev.azure.com.helper",
			wantHelper: scopedCredentialHelperPAT,
		},
		{
			name:       "azuredevops_visualstudio",
			provider:   scm.AzureDevOps,
			url:        "https://myorg.visualstudio.com/myproj/_git/myrepo",
			wantKey:    "credential.https://myorg.visualstudio.com.helper",
			wantHelper: scopedCredentialHelperPAT,
		},
		{
			name:       "bitbucket",
			provider:   scm.Bitbucket,
			url:        "https://bitbucket.org/ws/repo.git",
			wantKey:    "credential.https://bitbucket.org.helper",
			wantHelper: scopedCredentialHelperXTokenAuth,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := HostGitRemoteEnvForProvider(hostAuthEnv(), tc.url, tok, tc.provider)
			for _, dropped := range []string{"GITHUB_TOKEN", "GITLAB_TOKEN", "AZURE_DEVOPS_EXT_PAT", "BITBUCKET_TOKEN"} {
				if got := envValues(env, dropped); len(got) != 0 {
					t.Errorf("%s was not dropped by HostGitRemoteEnvForProvider", dropped)
				}
			}
			helpers := effectiveHelpers(t, env)
			want := tc.wantKey + "=" + tc.wantHelper
			if len(helpers) != 1 || helpers[0] != want {
				t.Errorf("helpers = %q, want [%q]", helpers, want)
			}
			// Without an explicit provider (experiment off), HostGitRemoteEnv
			// stays byte-identical to legacy oauth2 for every host.
			legacyEnv := HostGitRemoteEnv(hostAuthEnv(), tc.url, tok)
			legacyHelpers := effectiveHelpers(t, legacyEnv)
			wantLegacy := tc.wantKey + "=" + scopedCredentialHelperOAuth2
			if len(legacyHelpers) != 1 || legacyHelpers[0] != wantLegacy {
				t.Errorf("legacy HostGitRemoteEnv helpers = %q, want [%q]", legacyHelpers, wantLegacy)
			}
		})
	}
}

// TestScopedCredentialHelper_ExchangePerProviderAndHostIsolation runs a real
// `git credential fill` exchange for each provider and verifies:
//   - the bound host receives the provider's exact fixed username and token;
//   - any other host (another forge or an attacker host) receives neither.
func TestScopedCredentialHelper_ExchangePerProviderAndHostIsolation(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	const tok = `fake-tok-$;&|'quote`
	cases := []struct {
		provider   scm.Provider
		url        string
		boundHost  string
		otherHosts []string
		wantUser   string
	}{
		{
			provider:   scm.GitHub,
			url:        "https://github.com/acme/repo.git",
			boundHost:  "github.com",
			otherHosts: []string{"gitlab.com", "evil.example.test"},
			wantUser:   "oauth2",
		},
		{
			provider:   scm.GitLab,
			url:        "https://gitlab.com/grp/sub/proj.git",
			boundHost:  "gitlab.com",
			otherHosts: []string{"github.com", "evil.example.test"},
			wantUser:   "oauth2",
		},
		{
			provider:   scm.AzureDevOps,
			url:        "https://dev.azure.com/myorg/myproj/_git/myrepo",
			boundHost:  "dev.azure.com",
			otherHosts: []string{"github.com", "evil.example.test"},
			wantUser:   "pat",
		},
		{
			provider:   scm.Bitbucket,
			url:        "https://bitbucket.org/ws/repo.git",
			boundHost:  "bitbucket.org",
			otherHosts: []string{"github.com", "gitlab.com", "evil.example.test"},
			wantUser:   "x-token-auth",
		},
	}

	dir := t.TempDir()
	base := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	}

	fill := func(env []string, host string) string {
		cmd := exec.Command("git", "credential", "fill")
		cmd.Dir = dir
		cmd.Env = env
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\n\n")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		_ = cmd.Run() // non-zero exit expected when no credential is offered and prompt is off
		return stdout.String()
	}

	for _, tc := range cases {
		t.Run(string(tc.provider), func(t *testing.T) {
			env := HostGitRemoteEnvForProvider(HostGitEnv(base), tc.url, tok, tc.provider)

			got := fill(env, tc.boundHost)
			if !strings.Contains(got, "username="+tc.wantUser+"\n") {
				t.Errorf("bound host %s: missing username=%s in output %q", tc.boundHost, tc.wantUser, got)
			}
			if !strings.Contains(got, "password="+tok+"\n") {
				t.Errorf("bound host %s: missing expected password in output %q", tc.boundHost, got)
			}

			for _, other := range tc.otherHosts {
				otherOut := fill(env, other)
				if strings.Contains(otherOut, tok) {
					t.Errorf("token leaked to unrelated host %s: output %q", other, otherOut)
				}
				if strings.Contains(otherOut, "password=") || strings.Contains(otherOut, "username=") {
					t.Errorf("credential offered to unrelated host %s: output %q", other, otherOut)
				}
			}
		})
	}
}

// TestCloneAndPullSharedWorkspaceHardened_ProviderReachesGit verifies that
// HostGitHardening.Provider reaches the effective git process environment at
// both host-side sinks:
//   - CloneSharedWorkspaceHardened (cloneSharedWorkspace)
//   - PullSharedWorkspaceHardened (NewHostGitRemoteWithProvider -> HostGitCommand)
//
// Asserting per-provider helper usernames (GitLab oauth2, Azure DevOps pat,
// Bitbucket x-token-auth) ensures Azure DevOps and Bitbucket cannot silently
// regress to oauth2.
func TestCloneAndPullSharedWorkspaceHardened_ProviderReachesGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake git requires Unix")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary not installed")
	}

	const tok = "tok-sink-test-123"
	cases := []struct {
		name         string
		provider     scm.Provider
		remoteURL    string
		wantUsername string
	}{
		{
			name:         "gitlab uses oauth2",
			provider:     scm.GitLab,
			remoteURL:    "https://gitlab.com/grp/repo.git",
			wantUsername: "username=oauth2",
		},
		{
			name:         "azuredevops uses pat",
			provider:     scm.AzureDevOps,
			remoteURL:    "https://dev.azure.com/org/proj/_git/repo",
			wantUsername: "username=pat",
		},
		{
			name:         "bitbucket uses x-token-auth",
			provider:     scm.Bitbucket,
			remoteURL:    "https://bitbucket.org/ws/repo.git",
			wantUsername: "username=x-token-auth",
		},
	}

	for _, tc := range cases {
		t.Run("clone/"+tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			binDir := filepath.Join(tmp, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatalf("mkdir bin: %v", err)
			}
			envDump := filepath.Join(tmp, "clone-env.txt")
			fakeGit := filepath.Join(binDir, "git")
			script := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"clone\" ]; then\n    env | grep -E '^(GIT_CONFIG_[^=]*|SCION_SCOPED_GIT_CREDENTIAL)=' > \"" + envDump + "\"\n    exit 1\n  fi\ndone\nexit 0\n"
			if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
				t.Fatalf("write fake git: %v", err)
			}
			t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

			dest := filepath.Join(tmp, "ws")
			// Expected to fail because fake git exits 1 after capturing clone env.
			_ = CloneSharedWorkspaceHardened(dest, tc.remoteURL, "", tok, HostGitHardening{Provider: tc.provider})
			data, err := os.ReadFile(envDump)
			if err != nil {
				t.Fatalf("read captured clone env (git clone was not reached): %v", err)
			}
			envText := string(data)
			if !strings.Contains(envText, tc.wantUsername) {
				t.Errorf("clone git env missing %q:\n%s", tc.wantUsername, envText)
			}
			if !strings.Contains(envText, scopedGitCredentialEnv+"="+tok) {
				t.Errorf("clone git env missing %s=%s", scopedGitCredentialEnv, tok)
			}
		})

		t.Run("pull/"+tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			repoDir := filepath.Join(tmp, "repo")
			if err := os.MkdirAll(repoDir, 0o755); err != nil {
				t.Fatalf("mkdir repo: %v", err)
			}
			runRealGit := func(args ...string) {
				t.Helper()
				cmd := exec.Command(realGit, args...)
				cmd.Dir = repoDir
				cmd.Env = append(os.Environ(),
					"GIT_AUTHOR_NAME=Test",
					"GIT_AUTHOR_EMAIL=test@example.com",
					"GIT_COMMITTER_NAME=Test",
					"GIT_COMMITTER_EMAIL=test@example.com",
				)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, string(out))
				}
			}
			runRealGit("init", "-b", "main")
			if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hi\n"), 0o644); err != nil {
				t.Fatalf("write README: %v", err)
			}
			runRealGit("add", "README.md")
			runRealGit("commit", "-m", "init")

			binDir := filepath.Join(tmp, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatalf("mkdir bin: %v", err)
			}
			envDump := filepath.Join(tmp, "fetch-env.txt")
			fakeGit := filepath.Join(binDir, "git")
			script := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"fetch\" ]; then\n    env | grep -E '^(GIT_CONFIG_[^=]*|SCION_SCOPED_GIT_CREDENTIAL)=' > \"" + envDump + "\"\n    exit 1\n  fi\ndone\nexec \"" + realGit + "\" \"$@\"\n"
			if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
				t.Fatalf("write wrapper git: %v", err)
			}
			t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

			// PullSharedWorkspaceHardened is expected to fail because the wrapper
			// exits 1 after capturing the fetch environment.
			_, _ = PullSharedWorkspaceHardened(repoDir, tc.remoteURL, tok, HostGitHardening{Provider: tc.provider})

			data, err := os.ReadFile(envDump)
			if err != nil {
				t.Fatalf("read captured fetch env (git fetch was not reached): %v", err)
			}
			envText := string(data)
			if !strings.Contains(envText, tc.wantUsername) {
				t.Errorf("pull fetch git env missing %q:\n%s", tc.wantUsername, envText)
			}
			if !strings.Contains(envText, scopedGitCredentialEnv+"="+tok) {
				t.Errorf("pull fetch git env missing %s=%s", scopedGitCredentialEnv, tok)
			}
		})
	}
}
