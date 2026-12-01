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

package provision

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

func TestGitTokenEnvAndHelperFor_PerProvider(t *testing.T) {
	cases := []struct {
		provider   scm.Provider
		wantEnv    string
		wantHelper string
	}{
		{
			provider:   scm.GitHub,
			wantEnv:    "GITHUB_TOKEN",
			wantHelper: `!f() { echo "password=${GITHUB_TOKEN}"; echo "username=oauth2"; }; f`,
		},
		{
			provider:   scm.GitLab,
			wantEnv:    "GITLAB_TOKEN",
			wantHelper: `!f() { echo "password=${GITLAB_TOKEN}"; echo "username=oauth2"; }; f`,
		},
		{
			provider:   scm.AzureDevOps,
			wantEnv:    "AZURE_DEVOPS_EXT_PAT",
			wantHelper: `!f() { echo "password=${AZURE_DEVOPS_EXT_PAT}"; echo "username=pat"; }; f`,
		},
		{
			provider:   scm.Bitbucket,
			wantEnv:    "BITBUCKET_TOKEN",
			wantHelper: `!f() { echo "password=${BITBUCKET_TOKEN}"; echo "username=x-token-auth"; }; f`,
		},
		{
			provider:   "",
			wantEnv:    "",
			wantHelper: "",
		},
		{
			provider:   scm.Provider("unknown"),
			wantEnv:    "",
			wantHelper: "",
		},
	}

	for _, tc := range cases {
		t.Run(string(tc.provider), func(t *testing.T) {
			if got := GitTokenEnvFor(tc.provider); got != tc.wantEnv {
				t.Errorf("GitTokenEnvFor(%q) = %q, want %q", tc.provider, got, tc.wantEnv)
			}
			if got := GitTokenCredentialHelperFor(tc.provider); got != tc.wantHelper {
				t.Errorf("GitTokenCredentialHelperFor(%q) = %q, want %q", tc.provider, got, tc.wantHelper)
			}
			if tc.provider.Valid() {
				auth := tc.provider.GitAuth()
				if auth.EnvName != tc.wantEnv {
					t.Errorf("scm.Provider(%q).GitAuth().EnvName = %q, want %q", tc.provider, auth.EnvName, tc.wantEnv)
				}
				if !strings.Contains(tc.wantHelper, "username="+auth.Username) {
					t.Errorf("GitTokenCredentialHelperFor(%q) missing username=%s", tc.provider, auth.Username)
				}
				if !strings.Contains(tc.wantHelper, "password=${"+auth.EnvName+"}") {
					t.Errorf("GitTokenCredentialHelperFor(%q) missing password=${%s}", tc.provider, auth.EnvName)
				}
				if !IsGitTokenEnvName(tc.wantEnv) {
					t.Errorf("IsGitTokenEnvName(%q) = false, want true", tc.wantEnv)
				}
				if !slices.Contains(AllGitTokenEnvNames(), tc.wantEnv) {
					t.Errorf("AllGitTokenEnvNames() missing %q", tc.wantEnv)
				}
				if !slices.Contains(AllGitTokenCredentialHelpers(), tc.wantHelper) {
					t.Errorf("AllGitTokenCredentialHelpers() missing helper for %q", tc.provider)
				}
			}
		})
	}

	// GitHub legacy constants stay byte-identical.
	if GitTokenEnv != GitTokenEnvFor(scm.GitHub) {
		t.Errorf("GitTokenEnv = %q, want %q", GitTokenEnv, GitTokenEnvFor(scm.GitHub))
	}
	if GitTokenCredentialHelper != GitTokenCredentialHelperFor(scm.GitHub) {
		t.Errorf("GitTokenCredentialHelper = %q, want %q", GitTokenCredentialHelper, GitTokenCredentialHelperFor(scm.GitHub))
	}
	if IsGitTokenEnvName("OPENAI_API_KEY") || IsGitTokenEnvName("") {
		t.Error("IsGitTokenEnvName must reject non-git-token env names")
	}
}

func TestGitProviderForRemote(t *testing.T) {
	cases := []struct {
		remote string
		want   scm.Provider
	}{
		{"https://github.com/org/repo.git", scm.GitHub},
		{"github.com/org/repo", scm.GitHub},
		{"git@github.com:org/repo.git", scm.GitHub},
		{"https://gitlab.com/grp/sub/proj.git", scm.GitLab},
		{"gitlab.com/grp/sub/proj", scm.GitLab},
		{"https://dev.azure.com/myorg/myproj/_git/myrepo", scm.AzureDevOps},
		{"dev.azure.com/myorg/myproj/_git/myrepo", scm.AzureDevOps},
		{"https://myorg.visualstudio.com/myproj/_git/myrepo", scm.AzureDevOps},
		{"myorg.visualstudio.com/myproj/_git/myrepo", scm.AzureDevOps},
		{"https://bitbucket.org/ws/repo.git", scm.Bitbucket},
		{"bitbucket.org/ws/repo", scm.Bitbucket},
		{"https://git.example.com/org/repo.git", ""},
		{"git.example.com/org/repo", ""},
		{"", ""},
		{"/local/path/repo", ""},
	}
	for _, tc := range cases {
		t.Run(tc.remote, func(t *testing.T) {
			if got := GitProviderForRemote(tc.remote); got != tc.want {
				t.Errorf("GitProviderForRemote(%q) = %q, want %q", tc.remote, got, tc.want)
			}
		})
	}
}

// TestCloneTokenAllowed_ADOLikeWithLike verifies that remote binding compares
// like-with-like (util.NormalizeGitRemote vs util.NormalizeGitRemote) rather
// than comparing NormalizeGitRemote against scm.Repo.Canonical() across forms.
// For Azure DevOps those two forms intentionally differ (NormalizeGitRemote
// retains "_git", while Repo.Canonical() strips it), so a cross-form
// comparison would silently reject valid ADO clones.
func TestCloneTokenAllowed_ADOLikeWithLike(t *testing.T) {
	const adoURL = "https://dev.azure.com/myorg/myproj/_git/myrepo"
	const adoURLDotGit = "https://dev.azure.com/MyOrg/MyProj/_git/MyRepo.git"
	const adoNormalized = "dev.azure.com/myorg/myproj/_git/myrepo"

	// Pin the precondition: the two representations actually differ for ADO.
	repo, err := scm.ParseRemote(adoURL, nil)
	if err != nil {
		t.Fatalf("scm.ParseRemote(%q) failed: %v", adoURL, err)
	}
	norm := util.NormalizeGitRemote(adoURL)
	if norm == repo.Canonical() {
		t.Fatalf("precondition failed: expected NormalizeGitRemote(%q) == %q to differ from Repo.Canonical() == %q", adoURL, norm, repo.Canonical())
	}

	// Like-with-like binding accepts both URL and normalized TokenRemote forms.
	if !CloneTokenAllowed(adoURL, adoURL) {
		t.Errorf("CloneTokenAllowed(%q, %q) = false, want true", adoURL, adoURL)
	}
	if !CloneTokenAllowed(adoNormalized, adoURLDotGit) {
		t.Errorf("CloneTokenAllowed(%q, %q) = false, want true", adoNormalized, adoURLDotGit)
	}
	if !CloneTokenBound(adoNormalized, adoURL) {
		t.Errorf("CloneTokenBound(%q, %q) = false, want true", adoNormalized, adoURL)
	}

	// Mismatched repo/project/host or cross-form canonical string are rejected.
	if CloneTokenAllowed(adoNormalized, "https://dev.azure.com/myorg/myproj/_git/other") {
		t.Error("CloneTokenAllowed accepted a different ADO repo")
	}
	if CloneTokenAllowed(adoNormalized, "https://github.com/myorg/myrepo.git") {
		t.Error("CloneTokenAllowed accepted a different host")
	}
	if CloneTokenAllowed(repo.Canonical(), adoURL) {
		t.Error("cross-form comparison (Canonical vs NormalizeGitRemote) unexpectedly matched")
	}

	// TokenRemoteCredentialScope works for all four providers including ADO.
	scopes := map[string]string{
		"github.com/org/repo":                     "https://github.com",
		"gitlab.com/grp/sub/proj":                 "https://gitlab.com",
		"dev.azure.com/myorg/myproj/_git/myrepo":  "https://dev.azure.com",
		"myorg.visualstudio.com/proj/_git/myrepo": "https://myorg.visualstudio.com",
		"bitbucket.org/ws/repo":                   "https://bitbucket.org",
	}
	for remote, want := range scopes {
		got, ok := TokenRemoteCredentialScope(remote)
		if !ok || got != want {
			t.Errorf("TokenRemoteCredentialScope(%q) = %q, %v; want %q, true", remote, got, ok, want)
		}
	}
}

func TestRunGitClone_CloneProviderSelectsHelperUsername(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake git requires Unix")
	}

	cases := []struct {
		name         string
		provider     scm.Provider
		remoteURL    string
		wantUsername string
	}{
		{
			name:         "bitbucket uses x-token-auth",
			provider:     scm.Bitbucket,
			remoteURL:    "https://bitbucket.org/ws/repo.git",
			wantUsername: "username=x-token-auth",
		},
		{
			name:         "azuredevops uses pat",
			provider:     scm.AzureDevOps,
			remoteURL:    "https://dev.azure.com/org/proj/_git/repo",
			wantUsername: "username=pat",
		},
		{
			name:         "empty provider (experiment off) stays oauth2",
			provider:     "",
			remoteURL:    "https://bitbucket.org/ws/repo.git",
			wantUsername: "username=oauth2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			envDump := filepath.Join(tmp, "git-env.txt")
			fakeGit := filepath.Join(tmp, "git")
			script := "#!/bin/sh\nenv > \"" + envDump + "\"\nexit 0\n"
			if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
				t.Fatalf("write fake git: %v", err)
			}
			t.Setenv("PATH", tmp+":"+os.Getenv("PATH"))

			in := ProvisionInput{
				Resolved:      ResolvedWorkspace{HostPath: filepath.Join(tmp, "dest")},
				GitClone:      &api.GitCloneConfig{URL: tc.remoteURL},
				CloneToken:    "tok-test-123",
				CloneProvider: tc.provider,
			}
			if err := runGitClone(context.Background(), in); err != nil {
				t.Fatalf("runGitClone: %v", err)
			}
			data, err := os.ReadFile(envDump)
			if err != nil {
				t.Fatalf("read captured env: %v", err)
			}
			envText := string(data)
			if !strings.Contains(envText, tc.wantUsername) {
				t.Errorf("captured git env did not contain %q:\n%s", tc.wantUsername, envText)
			}
		})
	}
}
