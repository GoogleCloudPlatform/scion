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
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch/gitlabfake"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDetectRemoteSource(t *testing.T) {
	tests := []struct {
		name         string
		uri          string
		wantType     RemoteTemplateType
		wantProvider scm.Provider
	}{
		{"github tree URL", "https://github.com/org/repo/tree/main/templates", RemoteTypeSCM, scm.GitHub},
		{"github repo root", "https://github.com/org/repo", RemoteTypeSCM, scm.GitHub},
		{"gitlab tree URL", "https://gitlab.com/grp/sub/repo/-/tree/main/templates", RemoteTypeSCM, scm.GitLab},
		{"gitlab tree URL with ref_type", "https://gitlab.com/grp/sub/repo/-/tree/main/templates?ref_type=heads", RemoteTypeSCM, scm.GitLab},
		{"gitlab repo root", "https://gitlab.com/grp/repo", RemoteTypeSCM, scm.GitLab},
		{"github archive", "https://github.com/org/repo/archive/main.tar.gz", RemoteTypeArchive, ""},
		{"gitlab archive", "https://gitlab.com/grp/repo/-/archive/main/repo-main.tar.gz", RemoteTypeArchive, ""},
		{"ado repo URL", "https://dev.azure.com/org/proj/_git/repo?path=/templates&version=GBmain", RemoteTypeSCM, scm.AzureDevOps},
		{"ado legacy visualstudio host", "https://myorg.visualstudio.com/proj/_git/repo?path=/templates", RemoteTypeSCM, scm.AzureDevOps},
		{"bitbucket tree URL", "https://bitbucket.org/ws/repo/src/main/templates", RemoteTypeSCM, scm.Bitbucket},
		{"bitbucket archive", "https://bitbucket.org/ws/repo/get/main.tar.gz", RemoteTypeArchive, ""},
		{"rclone", ":gcs:bucket/path", RemoteTypeRclone, ""},
		{"unknown host", "https://example.com/folder", RemoteTypeUnknown, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotType, gotProvider := DetectRemoteSource(tt.uri)
			assert.Equal(t, tt.wantType, gotType)
			assert.Equal(t, tt.wantProvider, gotProvider)
		})
	}
}

func TestNormalizeTemplateSourceURL_BareOwnerRepoGitHubOnly(t *testing.T) {
	assert.Equal(t, "https://github.com/org/repo/tree/main/.scion/templates",
		NormalizeTemplateSourceURL("github.com/org/repo"))
	assert.Equal(t, "https://gitlab.com/grp/repo",
		NormalizeTemplateSourceURL("gitlab.com/grp/repo"))
	assert.Equal(t, "https://gitlab.com/grp/repo",
		NormalizeTemplateSourceURL("https://gitlab.com/grp/repo"))
	assert.Equal(t, "https://gitlab.com/grp/sub/repo/-/tree/main/templates",
		NormalizeTemplateSourceURL("git+https://gitlab.com/grp/sub/repo/-/tree/main/templates"))
}

func TestEnvSCMCredential_PrecedenceAndProviderIsolation(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"GH_ACME__REPO", "GH_ACME", "GITHUB_TOKEN",
			"GL_GRP__SUB__REPO", "GL_GRP__SUB", "GL_GRP", "GITLAB_TOKEN",
		} {
			t.Setenv(k, "")
		}
	}

	ghRepo := scm.Repo{Provider: scm.GitHub, Host: "github.com", Path: scm.RepoPath{"acme", "repo"}}
	glRepo := scm.Repo{Provider: scm.GitLab, Host: "gitlab.com", Path: scm.RepoPath{"grp", "sub", "repo"}}

	t.Run("gitlab deepest-first precedence and ignores github keys", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("GH_ACME__REPO", "gh-repo-tok")
		t.Setenv("GITHUB_TOKEN", "gh-default-tok")

		// With only GitHub keys set, GitLab must stay anonymous.
		cred, name := EnvSCMCredentialWithName(glRepo)
		assert.Empty(t, cred.Token)
		assert.Empty(t, name)
		assert.Equal(t, scmfetch.CredAnonymous, cred.Kind)

		// Default key GITLAB_TOKEN.
		t.Setenv("GITLAB_TOKEN", "gl-default-tok")
		cred, name = EnvSCMCredentialWithName(glRepo)
		assert.Equal(t, "gl-default-tok", cred.Token)
		assert.Equal(t, "GITLAB_TOKEN", name)
		assert.True(t, strings.HasPrefix(cred.Scope, "gitlab:env:"))

		// Top-level group beats default.
		t.Setenv("GL_GRP", "gl-grp-tok")
		cred, name = EnvSCMCredentialWithName(glRepo)
		assert.Equal(t, "gl-grp-tok", cred.Token)
		assert.Equal(t, "GL_GRP", name)

		// Subgroup beats top-level group.
		t.Setenv("GL_GRP__SUB", "gl-sub-tok")
		cred, name = EnvSCMCredentialWithName(glRepo)
		assert.Equal(t, "gl-sub-tok", cred.Token)
		assert.Equal(t, "GL_GRP__SUB", name)

		// Full repo key beats subgroup.
		t.Setenv("GL_GRP__SUB__REPO", "gl-repo-tok")
		cred, name = EnvSCMCredentialWithName(glRepo)
		assert.Equal(t, "gl-repo-tok", cred.Token)
		assert.Equal(t, "GL_GRP__SUB__REPO", name)
	})

	t.Run("github keeps unprefixed env scope and ignores gitlab keys", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("GL_GRP__SUB__REPO", "gl-repo-tok")
		t.Setenv("GITLAB_TOKEN", "gl-default-tok")

		cred, name := EnvSCMCredentialWithName(ghRepo)
		assert.Empty(t, cred.Token)
		assert.Empty(t, name)

		t.Setenv("GITHUB_TOKEN", "gh-default-tok")
		cred, name = EnvSCMCredentialWithName(ghRepo)
		assert.Equal(t, "gh-default-tok", cred.Token)
		assert.Equal(t, "GITHUB_TOKEN", name)
		assert.True(t, strings.HasPrefix(cred.Scope, "env:"))
		assert.False(t, strings.HasPrefix(cred.Scope, "github:"))
	})

	t.Run("invalid repo returns anonymous", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("GITHUB_TOKEN", "gh-default-tok")
		t.Setenv("GITLAB_TOKEN", "gl-default-tok")
		cred, name := EnvSCMCredentialWithName(scm.Repo{})
		assert.Empty(t, cred.Token)
		assert.Empty(t, name)
		assert.Equal(t, scmfetch.CredAnonymous, cred.Kind)
	})
}

func TestFindTemplateWithContext_GitLabUsesEnvSCMCredential(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "")
	t.Setenv("GITHUB_TOKEN", "ghp_must_never_be_sent_to_gitlab")
	t.Setenv("GL_GRP__SUB__PRIV", "glpat_env_repo_secret")
	t.Setenv("GITLAB_TOKEN", "glpat_env_default")

	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fake := gitlabfake.New()
	t.Cleanup(fake.Close)
	fake.AddRepo(&gitlabfake.Repo{
		Path:           "grp/sub/priv",
		Private:        true,
		AcceptedTokens: []string{"glpat_env_repo_secret"},
		DefaultBranch:  "main",
		Branches:       map[string]string{"main": sha},
		Commits: map[string]*gitlabfake.Commit{
			sha: {
				SHA: sha,
				Files: map[string]gitlabfake.FileEntry{
					"templates/demo/scion-agent.yaml": {Content: []byte("harness: claude\n")},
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
	t.Cleanup(SetSCMRegistryForTest(reg))

	uri := "https://gitlab.com/grp/sub/priv/-/tree/main/templates/demo?ref_type=heads"
	tpl, err := FindTemplateWithContext(context.Background(), uri)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(tpl.Path) })

	assert.FileExists(t, filepath.Join(tpl.Path, "scion-agent.yaml"))
	data, err := os.ReadFile(filepath.Join(tpl.Path, "scion-agent.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "harness: claude\n", string(data))

	reqs := fake.Requests()
	require.NotEmpty(t, reqs)
	for _, r := range reqs {
		assert.Equal(t, "Bearer glpat_env_repo_secret", r.Authorization)
		assert.NotContains(t, r.Authorization, "ghp_must_never_be_sent_to_gitlab")
	}
}

// stubADOFetcher is a minimal scmfetch.Fetcher verifying that any provider
// registered on an scmfetch.Registry is picked up automatically by pkg/config.
type stubADOFetcher struct {
	gotCred scmfetch.Credential
	commit  string
}

func (s *stubADOFetcher) Provider() scm.Provider { return scm.AzureDevOps }
func (s *stubADOFetcher) AllowedHosts() []string { return []string{"dev.azure.com"} }
func (s *stubADOFetcher) ParseWebURL(raw string) (scmfetch.Source, error) {
	return scmfetch.Source{
		Repo: scm.Repo{Provider: scm.AzureDevOps, Host: "dev.azure.com", Path: scm.RepoPath{"org", "proj", "repo"}},
		Ref:  "main",
		Path: "templates/demo",
	}, nil
}
func (s *stubADOFetcher) ResolveRef(context.Context, scmfetch.Source, scmfetch.Credential) (scmfetch.ResolvedRef, scmfetch.Source, error) {
	return scmfetch.ResolvedRef{}, scmfetch.Source{}, nil
}
func (s *stubADOFetcher) ListTree(context.Context, scmfetch.Source, string, scmfetch.Credential, scmfetch.Limits) (scmfetch.Tree, error) {
	return scmfetch.Tree{}, nil
}
func (s *stubADOFetcher) FetchFile(context.Context, scmfetch.Source, string, scmfetch.File, scmfetch.Credential, io.Writer) error {
	return nil
}
func (s *stubADOFetcher) FetchFolder(_ context.Context, _ scmfetch.Source, c scmfetch.Credential, dst *os.Root, _ scmfetch.Limits) (scmfetch.FolderResult, error) {
	s.gotCred = c
	f, err := dst.OpenFile("scion-agent.yaml", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return scmfetch.FolderResult{}, err
	}
	_, werr := f.Write([]byte("harness: gemini\n"))
	cerr := f.Close()
	if werr != nil {
		return scmfetch.FolderResult{}, werr
	}
	if cerr != nil {
		return scmfetch.FolderResult{}, cerr
	}
	return scmfetch.FolderResult{CommitSHA: s.commit, Files: 1, Bytes: 16}, nil
}

func TestFetchRemoteTemplate_AutomaticallyDispatchesAnyRegisteredProvider(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ADO_ORG__PROJ__REPO", "ado-pat-secret")

	const sha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ado := &stubADOFetcher{commit: sha}
	reg := scmfetch.NewRegistry(nil)
	reg.Register(ado)
	t.Cleanup(SetSCMRegistryForTest(reg))

	uri := "https://dev.azure.com/org/proj/_git/repo"
	typ, prov := DetectRemoteSource(uri)
	assert.Equal(t, RemoteTypeSCM, typ)
	assert.Equal(t, scm.AzureDevOps, prov)

	repo, ok := SCMRepoForURL(uri)
	require.True(t, ok)
	assert.Equal(t, scm.AzureDevOps, repo.Provider)

	res, err := FetchRemoteTemplateWithResult(context.Background(), uri, FetchOptions{
		SCMCredential:   EnvSCMCredential(repo),
		PrivateCacheDir: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(res.Path) })
	assert.Equal(t, sha, res.Commit)
	assert.Equal(t, "ado-pat-secret", ado.gotCred.Token)
	assert.True(t, strings.HasPrefix(ado.gotCred.Scope, "azuredevops:env:"))
	assert.FileExists(t, filepath.Join(res.Path, "scion-agent.yaml"))
}

func TestResolveFetchCredential_LegacyGitHubFieldsDoNotLeakToOtherProviders(t *testing.T) {
	ghCred := scmfetch.Credential{
		Token: "ghp_legacy_secret",
		Scope: "github:env:abc",
		Kind:  scmfetch.CredEnv,
	}

	t.Run("GitHub receives legacy GitHubCredential and AuthToken", func(t *testing.T) {
		for _, prov := range []scm.Provider{scm.GitHub, ""} {
			got := resolveFetchCredential(FetchOptions{GitHubCredential: ghCred}, prov)
			assert.Equal(t, ghCred, got)

			gotToken := resolveFetchCredential(FetchOptions{AuthToken: "ghp_auth_token"}, prov)
			assert.Equal(t, "ghp_auth_token", gotToken.Token)
			assert.Equal(t, scmfetch.CredEnv, gotToken.Kind)
		}
	})

	t.Run("non-GitHub providers ignore legacy GitHubCredential and AuthToken", func(t *testing.T) {
		for _, prov := range []scm.Provider{scm.GitLab, scm.AzureDevOps, scm.Bitbucket} {
			got := resolveFetchCredential(FetchOptions{
				GitHubCredential: ghCred,
				AuthToken:        "ghp_auth_token",
			}, prov)
			assert.Empty(t, got.Token, "provider %s must not receive legacy GitHub token", prov)
			assert.Equal(t, scmfetch.CredAnonymous, got.Kind)
			assert.Equal(t, scmfetch.AnonScope, got.Scope)
		}
	})

	t.Run("explicit SCMCredential still applies to any provider", func(t *testing.T) {
		glCred := scmfetch.Credential{
			Token: "glpat_explicit",
			Scope: "gitlab:env:xyz",
			Kind:  scmfetch.CredEnv,
		}
		got := resolveFetchCredential(FetchOptions{
			SCMCredential:    glCred,
			GitHubCredential: ghCred,
			AuthToken:        "ghp_auth_token",
		}, scm.GitLab)
		assert.Equal(t, glCred, got)
	})

	t.Run("FetchRemoteTemplateWithResult does not pass legacy GitHub fields to non-GitHub fetcher", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		const sha = "cccccccccccccccccccccccccccccccccccccccc"
		ado := &stubADOFetcher{commit: sha}
		reg := scmfetch.NewRegistry(nil)
		reg.Register(ado)

		res, err := FetchRemoteTemplateWithResult(context.Background(), "https://dev.azure.com/org/proj/_git/repo", FetchOptions{
			SCMRegistry:      reg,
			GitHubCredential: ghCred,
			AuthToken:        "ghp_auth_token",
			PrivateCacheDir:  true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(res.Path) })
		assert.Empty(t, ado.gotCred.Token)
		assert.Equal(t, scmfetch.CredAnonymous, ado.gotCred.Kind)
		assert.Equal(t, scmfetch.AnonScope, ado.gotCred.Scope)
	})
}

// TestGitHubCLIErrorWordingByteIdentical pins the exact base error wording for
// invalid GitHub CLI URLs (http scheme, non-443 port, userinfo) across both
// ValidateRemoteURI and FetchRemoteTemplateWithOptions.
func TestGitHubCLIErrorWordingByteIdentical(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cases := []struct {
		name string
		uri  string
		want string
	}{
		{
			name: "http scheme on github.com",
			uri:  "http://github.com/o/r/tree/main/x",
			want: "invalid GitHub source URL (unsupported GitHub source URL)",
		},
		{
			name: "non-443 port on github.com",
			uri:  "https://github.com:8443/o/r/tree/main/x",
			want: "invalid GitHub source URL (unsupported GitHub source URL)",
		},
		{
			name: "userinfo on github.com",
			uri:  "https://user:pw@github.com/o/r/tree/main/x",
			want: "invalid GitHub source URL (source URL must not include a username or password)",
		},
	}

	for _, tc := range cases {
		t.Run("ValidateRemoteURI/"+tc.name, func(t *testing.T) {
			err := ValidateRemoteURI(tc.uri)
			require.Error(t, err)
			assert.Equal(t, tc.want, err.Error())
		})
		t.Run("FetchRemoteTemplateWithOptions/"+tc.name, func(t *testing.T) {
			_, err := FetchRemoteTemplateWithOptions(context.Background(), tc.uri, FetchOptions{PrivateCacheDir: true})
			require.Error(t, err)
			assert.Equal(t, "failed to fetch GitHub folder: "+tc.want, err.Error())
		})
	}

	// Smoke-check unexported registerLocalSCMProvider ignores invalid/nil args.
	registerLocalSCMProvider("", nil)
}
