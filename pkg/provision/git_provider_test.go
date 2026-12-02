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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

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

	t.Run("ssh gitlab remote with CloneSSHIdentity gets no HTTPS token or provider helper (D11)", func(t *testing.T) {
		tmp := t.TempDir()
		envDump := filepath.Join(tmp, "git-ssh-env.txt")
		fakeGit := filepath.Join(tmp, "git")
		script := "#!/bin/sh\nenv | grep -E '^(GIT_SSH_COMMAND|GIT_CONFIG_[^=]*|SCION_SCOPED_GIT_CREDENTIAL)=' > \"" + envDump + "\"\nexit 0\n"
		if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake git: %v", err)
		}
		t.Setenv("PATH", tmp+":"+os.Getenv("PATH"))

		in := ProvisionInput{
			Resolved:       ResolvedWorkspace{HostPath: filepath.Join(tmp, "dest")},
			GitClone:       &api.GitCloneConfig{URL: "git@gitlab.com:grp/repo.git"},
			CloneToken:     "tok-must-not-appear",
			CloneProvider:  scm.GitLab,
			CloneSSHRemote: "gitlab.com/grp/repo",
			CloneSSHIdentity: &util.SSHIdentity{
				PrivateKey: []byte("-----BEGIN OPENSSH PRIVATE KEY-----\ntest\n-----END OPENSSH PRIVATE KEY-----\n"),
				KnownHosts: []byte("gitlab.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAfuCHKVTjquxvt6CM6tdG4SLp1Btn/nOeHHE5UOzRdf\n"),
			},
		}
		if err := runGitClone(context.Background(), in); err != nil {
			t.Fatalf("runGitClone: %v", err)
		}
		data, err := os.ReadFile(envDump)
		if err != nil {
			t.Fatalf("read captured env: %v", err)
		}
		envText := string(data)
		if !strings.Contains(envText, "GIT_SSH_COMMAND=") {
			t.Errorf("expected GIT_SSH_COMMAND in ssh clone env, got:\n%s", envText)
		}
		if strings.Contains(envText, "SCION_SCOPED_GIT_CREDENTIAL") || strings.Contains(envText, "tok-must-not-appear") {
			t.Errorf("HTTPS token leaked into SSH clone env:\n%s", envText)
		}
		if strings.Contains(envText, "username=oauth2") || strings.Contains(envText, "credential.https://") {
			t.Errorf("HTTPS credential helper leaked into SSH clone env:\n%s", envText)
		}
	})
}
