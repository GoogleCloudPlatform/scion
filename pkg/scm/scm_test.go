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

package scm_test

import (
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

func TestProviderGitAuthAndAPIAuth(t *testing.T) {
	const fakeTok = "fake-test-token-12345"
	tests := []struct {
		provider    scm.Provider
		valid       bool
		displayName string
		wantUser    string
		wantEnv     string
		wantAPIAuth string
	}{
		{
			provider:    scm.GitHub,
			valid:       true,
			displayName: "GitHub",
			wantUser:    "oauth2",
			wantEnv:     "GITHUB_TOKEN",
			wantAPIAuth: "Bearer " + fakeTok,
		},
		{
			provider:    scm.GitLab,
			valid:       true,
			displayName: "GitLab",
			wantUser:    "oauth2",
			wantEnv:     "GITLAB_TOKEN",
			wantAPIAuth: "Bearer " + fakeTok,
		},
		{
			provider:    scm.AzureDevOps,
			valid:       true,
			displayName: "Azure DevOps",
			wantUser:    "pat",
			wantEnv:     "AZURE_DEVOPS_EXT_PAT",
			wantAPIAuth: "Basic " + base64.StdEncoding.EncodeToString([]byte(":"+fakeTok)),
		},
		{
			provider:    scm.Bitbucket,
			valid:       true,
			displayName: "Bitbucket",
			wantUser:    "x-token-auth",
			wantEnv:     "BITBUCKET_TOKEN",
			wantAPIAuth: "Bearer " + fakeTok,
		},
		{
			provider:    scm.Provider("unknown"),
			valid:       false,
			displayName: "SCM",
			wantUser:    "",
			wantEnv:     "",
			wantAPIAuth: "",
		},
	}

	for _, tt := range tests {
		t.Run(string(tt.provider), func(t *testing.T) {
			if got := tt.provider.Valid(); got != tt.valid {
				t.Errorf("Valid() = %v, want %v", got, tt.valid)
			}
			if got := tt.provider.DisplayName(); got != tt.displayName {
				t.Errorf("DisplayName() = %q, want %q", got, tt.displayName)
			}
			ga := tt.provider.GitAuth()
			if ga.Username != tt.wantUser || ga.EnvName != tt.wantEnv {
				t.Errorf("GitAuth() = %+v, want {%q %q}", ga, tt.wantUser, tt.wantEnv)
			}
			if got := tt.provider.APIAuth(fakeTok); got != tt.wantAPIAuth {
				t.Errorf("APIAuth(tok) = %q, want %q", got, tt.wantAPIAuth)
			}
			if got := tt.provider.APIAuth(""); got != "" {
				t.Errorf("APIAuth(\"\") = %q, want empty", got)
			}
		})
	}
}

func TestHostTableLookup(t *testing.T) {
	tbl := scm.DefaultHostTable()
	if len(tbl.Entries()) != 4 {
		t.Fatalf("DefaultHostTable().Entries() len = %d, want 4", len(tbl.Entries()))
	}

	tests := []struct {
		host     string
		wantOK   bool
		wantProv scm.Provider
		wantWeb  string
	}{
		{"github.com", true, scm.GitHub, "github.com"},
		{"GitHub.COM", true, scm.GitHub, "github.com"},
		{"api.github.com", true, scm.GitHub, "github.com"},
		{"codeload.github.com", true, scm.GitHub, "github.com"},
		{"raw.githubusercontent.com", true, scm.GitHub, "github.com"},
		{"ssh.github.com", true, scm.GitHub, "github.com"},
		{"gitlab.com", true, scm.GitLab, "gitlab.com"},
		{"altssh.gitlab.com", true, scm.GitLab, "gitlab.com"},
		{"dev.azure.com", true, scm.AzureDevOps, "dev.azure.com"},
		{"ssh.dev.azure.com", true, scm.AzureDevOps, "dev.azure.com"},
		{"myorg.visualstudio.com", true, scm.AzureDevOps, "dev.azure.com"},
		{"MyOrg.VisualStudio.COM", true, scm.AzureDevOps, "dev.azure.com"},
		{"vs-ssh.visualstudio.com", true, scm.AzureDevOps, "dev.azure.com"},
		{"bitbucket.org", true, scm.Bitbucket, "bitbucket.org"},
		{"api.bitbucket.org", true, scm.Bitbucket, "bitbucket.org"},
		{"altssh.bitbucket.org", true, scm.Bitbucket, "bitbucket.org"},
		// Negative cases
		{"", false, "", ""},
		{"visualstudio.com", false, "", ""},
		{"a.b.visualstudio.com", false, "", ""},
		{"evilgithub.com", false, "", ""},
		{"github.com.evil.example", false, "", ""},
		{"git.corp.example", false, "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			e, ok := tbl.Lookup(tt.host)
			if ok != tt.wantOK {
				t.Fatalf("Lookup(%q) ok = %v, want %v (entry=%+v)", tt.host, ok, tt.wantOK, e)
			}
			if ok && (e.Provider != tt.wantProv || e.WebHost != tt.wantWeb) {
				t.Errorf("Lookup(%q) = {Provider:%q WebHost:%q}, want {%q %q}", tt.host, e.Provider, e.WebHost, tt.wantProv, tt.wantWeb)
			}
		})
	}

	// LookupWebHost matches only web hosts, not API/SSH hosts.
	if e, ok := tbl.LookupWebHost("gitlab.com"); !ok || e.Provider != scm.GitLab {
		t.Errorf("LookupWebHost(gitlab.com) = (%+v, %v), want GitLab", e, ok)
	}
	if _, ok := tbl.LookupWebHost("api.github.com"); ok {
		t.Errorf("LookupWebHost(api.github.com) = true, want false")
	}
	if _, ok := tbl.LookupWebHost("ssh.dev.azure.com"); ok {
		t.Errorf("LookupWebHost(ssh.dev.azure.com) = true, want false")
	}
	if e, ok := tbl.LookupWebHost("dev.azure.com"); !ok || e.Provider != scm.AzureDevOps {
		t.Errorf("LookupWebHost(dev.azure.com) = (%+v, %v), want AzureDevOps", e, ok)
	}
	if e, ok := tbl.LookupWebHost("acme.visualstudio.com"); !ok || e.Provider != scm.AzureDevOps {
		t.Errorf("LookupWebHost(acme.visualstudio.com) = (%+v, %v), want AzureDevOps", e, ok)
	}
	if _, ok := tbl.LookupWebHost("vs-ssh.visualstudio.com"); ok {
		t.Errorf("LookupWebHost(vs-ssh.visualstudio.com) = true, want false")
	}
	if _, ok := tbl.LookupWebHost("a.b.visualstudio.com"); ok {
		t.Errorf("LookupWebHost(a.b.visualstudio.com) = true, want false")
	}

	// Nil receiver falls back to DefaultHostTable.
	var nilTbl *scm.HostTable
	if e, ok := nilTbl.Lookup("github.com"); !ok || e.Provider != scm.GitHub {
		t.Errorf("nil HostTable.Lookup(github.com) = (%+v, %v), want GitHub", e, ok)
	}
}

func TestParseRemote(t *testing.T) {
	tests := []struct {
		name          string
		raw           string
		wantProvider  scm.Provider
		wantHost      string
		wantPath      scm.RepoPath
		wantCanonical string
		wantErr       error
	}{
		// GitHub
		{
			name:          "github https",
			raw:           "https://github.com/Acme/Api.git",
			wantProvider:  scm.GitHub,
			wantHost:      "github.com",
			wantPath:      scm.RepoPath{"Acme", "Api"},
			wantCanonical: "github.com/acme/api",
		},
		{
			name:          "github scp",
			raw:           "git@github.com:acme/api.git",
			wantProvider:  scm.GitHub,
			wantHost:      "github.com",
			wantPath:      scm.RepoPath{"acme", "api"},
			wantCanonical: "github.com/acme/api",
		},
		{
			name:          "github ssh scheme",
			raw:           "ssh://git@github.com/acme/api.git",
			wantProvider:  scm.GitHub,
			wantHost:      "github.com",
			wantPath:      scm.RepoPath{"acme", "api"},
			wantCanonical: "github.com/acme/api",
		},
		{
			name:          "github ssh alt host",
			raw:           "ssh://git@ssh.github.com:443/acme/api.git",
			wantProvider:  scm.GitHub,
			wantHost:      "github.com",
			wantPath:      scm.RepoPath{"acme", "api"},
			wantCanonical: "github.com/acme/api",
		},
		{
			name:    "github too deep",
			raw:     "https://github.com/acme/api/extra",
			wantErr: scm.ErrInvalidRemote,
		},
		{
			name:    "github too shallow",
			raw:     "https://github.com/acme",
			wantErr: scm.ErrInvalidRemote,
		},

		// GitLab
		{
			name:          "gitlab top-level https",
			raw:           "https://gitlab.com/grp/proj.git",
			wantProvider:  scm.GitLab,
			wantHost:      "gitlab.com",
			wantPath:      scm.RepoPath{"grp", "proj"},
			wantCanonical: "gitlab.com/grp/proj",
		},
		{
			name:          "gitlab nested subgroups scp",
			raw:           "git@gitlab.com:grp/sub1/sub2/proj.git",
			wantProvider:  scm.GitLab,
			wantHost:      "gitlab.com",
			wantPath:      scm.RepoPath{"grp", "sub1", "sub2", "proj"},
			wantCanonical: "gitlab.com/grp/sub1/sub2/proj",
		},
		{
			name:          "gitlab web suffix stripped",
			raw:           "https://gitlab.com/grp/sub/proj/-/tree/main/templates/foo",
			wantProvider:  scm.GitLab,
			wantHost:      "gitlab.com",
			wantPath:      scm.RepoPath{"grp", "sub", "proj"},
			wantCanonical: "gitlab.com/grp/sub/proj",
		},
		{
			name:          "gitlab altssh",
			raw:           "ssh://git@altssh.gitlab.com:443/grp/proj.git",
			wantProvider:  scm.GitLab,
			wantHost:      "gitlab.com",
			wantPath:      scm.RepoPath{"grp", "proj"},
			wantCanonical: "gitlab.com/grp/proj",
		},
		{
			name:    "gitlab too shallow",
			raw:     "https://gitlab.com/grp",
			wantErr: scm.ErrInvalidRemote,
		},

		// Azure DevOps
		{
			name:          "ado https with org userinfo",
			raw:           "https://myorg@dev.azure.com/myorg/myproj/_git/myrepo",
			wantProvider:  scm.AzureDevOps,
			wantHost:      "dev.azure.com",
			wantPath:      scm.RepoPath{"myorg", "myproj", "myrepo"},
			wantCanonical: "dev.azure.com/myorg/myproj/myrepo",
		},
		{
			name:          "ado https without userinfo",
			raw:           "https://dev.azure.com/myorg/myproj/_git/myrepo.git",
			wantProvider:  scm.AzureDevOps,
			wantHost:      "dev.azure.com",
			wantPath:      scm.RepoPath{"myorg", "myproj", "myrepo"},
			wantCanonical: "dev.azure.com/myorg/myproj/myrepo",
		},
		{
			name:          "ado https default project",
			raw:           "https://dev.azure.com/myorg/_git/myrepo",
			wantProvider:  scm.AzureDevOps,
			wantHost:      "dev.azure.com",
			wantPath:      scm.RepoPath{"myorg", "myrepo", "myrepo"},
			wantCanonical: "dev.azure.com/myorg/myrepo/myrepo",
		},
		{
			name:          "ado scp ssh.dev.azure.com",
			raw:           "git@ssh.dev.azure.com:v3/myorg/myproj/myrepo",
			wantProvider:  scm.AzureDevOps,
			wantHost:      "dev.azure.com",
			wantPath:      scm.RepoPath{"myorg", "myproj", "myrepo"},
			wantCanonical: "dev.azure.com/myorg/myproj/myrepo",
		},
		{
			name:          "ado ssh scheme ssh.dev.azure.com",
			raw:           "ssh://git@ssh.dev.azure.com/v3/myorg/myproj/myrepo",
			wantProvider:  scm.AzureDevOps,
			wantHost:      "dev.azure.com",
			wantPath:      scm.RepoPath{"myorg", "myproj", "myrepo"},
			wantCanonical: "dev.azure.com/myorg/myproj/myrepo",
		},
		{
			name:          "ado visualstudio.com",
			raw:           "https://myorg.visualstudio.com/myproj/_git/myrepo",
			wantProvider:  scm.AzureDevOps,
			wantHost:      "dev.azure.com",
			wantPath:      scm.RepoPath{"myorg", "myproj", "myrepo"},
			wantCanonical: "dev.azure.com/myorg/myproj/myrepo",
		},
		{
			name:          "ado visualstudio.com DefaultCollection",
			raw:           "https://myorg.visualstudio.com/DefaultCollection/myproj/_git/myrepo",
			wantProvider:  scm.AzureDevOps,
			wantHost:      "dev.azure.com",
			wantPath:      scm.RepoPath{"myorg", "myproj", "myrepo"},
			wantCanonical: "dev.azure.com/myorg/myproj/myrepo",
		},
		{
			name:          "ado visualstudio.com default project",
			raw:           "https://myorg.visualstudio.com/_git/myrepo",
			wantProvider:  scm.AzureDevOps,
			wantHost:      "dev.azure.com",
			wantPath:      scm.RepoPath{"myorg", "myrepo", "myrepo"},
			wantCanonical: "dev.azure.com/myorg/myrepo/myrepo",
		},
		{
			name:    "ado missing _git",
			raw:     "https://dev.azure.com/myorg/myproj/myrepo",
			wantErr: scm.ErrInvalidRemote,
		},
		{
			name:    "ado ssh missing v3",
			raw:     "git@ssh.dev.azure.com:myorg/myproj/myrepo",
			wantErr: scm.ErrInvalidRemote,
		},

		// Bitbucket
		{
			name:          "bitbucket https",
			raw:           "https://bitbucket.org/myws/myrepo.git",
			wantProvider:  scm.Bitbucket,
			wantHost:      "bitbucket.org",
			wantPath:      scm.RepoPath{"myws", "myrepo"},
			wantCanonical: "bitbucket.org/myws/myrepo",
		},
		{
			name:          "bitbucket scp",
			raw:           "git@bitbucket.org:myws/myrepo.git",
			wantProvider:  scm.Bitbucket,
			wantHost:      "bitbucket.org",
			wantPath:      scm.RepoPath{"myws", "myrepo"},
			wantCanonical: "bitbucket.org/myws/myrepo",
		},
		{
			name:          "bitbucket altssh",
			raw:           "ssh://git@altssh.bitbucket.org:443/myws/myrepo.git",
			wantProvider:  scm.Bitbucket,
			wantHost:      "bitbucket.org",
			wantPath:      scm.RepoPath{"myws", "myrepo"},
			wantCanonical: "bitbucket.org/myws/myrepo",
		},
		{
			name:    "bitbucket too deep",
			raw:     "https://bitbucket.org/myws/myrepo/src/main",
			wantErr: scm.ErrInvalidRemote,
		},

		// Unknown host: returns ErrUnknownProvider with Host + Path populated
		{
			name:          "unknown host https",
			raw:           "https://git.corp.example/team/service.git",
			wantProvider:  "",
			wantHost:      "git.corp.example",
			wantPath:      scm.RepoPath{"team", "service"},
			wantCanonical: "git.corp.example/team/service",
			wantErr:       scm.ErrUnknownProvider,
		},
		{
			name:          "unknown host scp",
			raw:           "git@git.corp.example:team/sub/service.git",
			wantProvider:  "",
			wantHost:      "git.corp.example",
			wantPath:      scm.RepoPath{"team", "sub", "service"},
			wantCanonical: "git.corp.example/team/sub/service",
			wantErr:       scm.ErrUnknownProvider,
		},

		// Invalid inputs
		{name: "empty", raw: "", wantErr: scm.ErrInvalidRemote},
		{name: "local abs path", raw: "/tmp/repo", wantErr: scm.ErrInvalidRemote},
		{name: "local rel path", raw: "./repo", wantErr: scm.ErrInvalidRemote},
		{name: "bare string", raw: "github.com/org/repo", wantErr: scm.ErrInvalidRemote},
		{name: "dotdot traversal", raw: "https://github.com/org/../secret", wantErr: scm.ErrInvalidRemote},
		{name: "file scheme", raw: "file:///tmp/repo", wantErr: scm.ErrInvalidRemote},
		{name: "scp password injection", raw: "git@user:SECRET_PW@github.com:org/repo", wantErr: scm.ErrInvalidRemote},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, err := scm.ParseRemote(tt.raw, nil)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ParseRemote(%q) err = %v, want %v", tt.raw, err, tt.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), "SECRET_PW") {
				t.Errorf("error leaked credential: %v", err)
			}
			if tt.wantErr != nil && !errors.Is(tt.wantErr, scm.ErrUnknownProvider) {
				return
			}
			if repo.Provider != tt.wantProvider {
				t.Errorf("Provider = %q, want %q", repo.Provider, tt.wantProvider)
			}
			if repo.Host != tt.wantHost {
				t.Errorf("Host = %q, want %q", repo.Host, tt.wantHost)
			}
			if !slices.Equal(repo.Path, tt.wantPath) {
				t.Errorf("Path = %v, want %v", repo.Path, tt.wantPath)
			}
			if got := repo.Canonical(); got != tt.wantCanonical {
				t.Errorf("Canonical() = %q, want %q", got, tt.wantCanonical)
			}
		})
	}
}

// TestCanonicalAgreesWithNormalizeGitRemote pins design §3.2 "Who uses":
// Repo.Canonical() agrees with util.NormalizeGitRemote on every standard SaaS
// form where NormalizeGitRemote does not have provider-specific path/host
// rewrites (GitHub, GitLab, Bitbucket), and verifies ADO forms canonicalize
// consistently to dev.azure.com/<org>/<project>/<repo>.
func TestCanonicalAgreesWithNormalizeGitRemote(t *testing.T) {
	forms := []string{
		// GitHub
		"https://github.com/org/repo.git",
		"https://github.com/org/repo",
		"https://github.com/Org/Repo/",
		"https://GitHub.COM/Org/Repo.git",
		"https://x-access-token:FAKE_TOKEN@github.com/org/repo.git",
		"git@github.com:org/repo.git",
		"ssh://git@github.com/org/repo.git",
		"git://github.com/org/repo.git",
		// GitLab
		"https://gitlab.com/group/project.git",
		"https://gitlab.com/group/sub/project.git",
		"https://gitlab.com/Group/Sub/Project/",
		"https://oauth2:FAKE_TOKEN@gitlab.com/group/sub/project.git",
		"git@gitlab.com:group/sub/project.git",
		"ssh://git@gitlab.com/group/sub/project.git",
		// Bitbucket
		"https://bitbucket.org/workspace/repo.git",
		"https://bitbucket.org/Workspace/Repo/",
		"https://x-token-auth:FAKE_TOKEN@bitbucket.org/workspace/repo.git",
		"git@bitbucket.org:workspace/repo.git",
		"ssh://git@bitbucket.org/workspace/repo.git",
	}

	for _, raw := range forms {
		t.Run(raw, func(t *testing.T) {
			repo, err := scm.ParseRemote(raw, nil)
			if err != nil {
				t.Fatalf("ParseRemote(%q) unexpected err: %v", raw, err)
			}
			got := repo.Canonical()
			want := util.NormalizeGitRemote(raw)
			if got != want {
				t.Errorf("Repo.Canonical() = %q, util.NormalizeGitRemote() = %q", got, want)
			}
		})
	}

	// All Azure DevOps SaaS forms canonicalize to the same canonical identifier.
	adoForms := []string{
		"https://dev.azure.com/myorg/myproj/_git/myrepo",
		"https://myorg@dev.azure.com/myorg/myproj/_git/myrepo",
		"https://dev.azure.com/MyOrg/MyProj/_git/MyRepo.git",
		"git@ssh.dev.azure.com:v3/myorg/myproj/myrepo",
		"ssh://git@ssh.dev.azure.com/v3/myorg/myproj/myrepo",
		"https://myorg.visualstudio.com/myproj/_git/myrepo",
		"https://myorg.visualstudio.com/DefaultCollection/myproj/_git/myrepo",
	}
	for _, raw := range adoForms {
		t.Run("ado/"+raw, func(t *testing.T) {
			repo, err := scm.ParseRemote(raw, nil)
			if err != nil {
				t.Fatalf("ParseRemote(%q) unexpected err: %v", raw, err)
			}
			if got := repo.Canonical(); got != "dev.azure.com/myorg/myproj/myrepo" {
				t.Errorf("Repo.Canonical() = %q, want %q", got, "dev.azure.com/myorg/myproj/myrepo")
			}
		})
	}
}

func TestValidSegment(t *testing.T) {
	valid := []string{"acme", "my-org", "my_repo.v2", "A1", "a.b-c_d"}
	for _, s := range valid {
		if !scm.ValidSegment(s) {
			t.Errorf("ValidSegment(%q) = false, want true", s)
		}
	}
	invalid := []string{"", ".", "..", "a/b", "a b", "a?b", "a@b", "café"}
	for _, s := range invalid {
		if scm.ValidSegment(s) {
			t.Errorf("ValidSegment(%q) = true, want false", s)
		}
	}
}

func TestSkillSchemeMapping(t *testing.T) {
	cases := []struct {
		provider scm.Provider
		scheme   string
	}{
		{scm.GitHub, "gh"},
		{scm.GitLab, "gl"},
		{scm.AzureDevOps, "ado"},
		{scm.Bitbucket, "bb"},
	}
	for _, tc := range cases {
		if got := tc.provider.SkillScheme(); got != tc.scheme {
			t.Errorf("%s.SkillScheme() = %q, want %q", tc.provider, got, tc.scheme)
		}
		if p, ok := scm.ProviderForSkillScheme(tc.scheme); !ok || p != tc.provider {
			t.Errorf("ProviderForSkillScheme(%q) = (%q, %v), want (%q, true)", tc.scheme, p, ok, tc.provider)
		}
	}
	if got := scm.Provider("unknown").SkillScheme(); got != "" {
		t.Errorf("unknown.SkillScheme() = %q, want empty", got)
	}
	if _, ok := scm.ProviderForSkillScheme("svn"); ok {
		t.Errorf("ProviderForSkillScheme(svn) = true, want false")
	}
}
