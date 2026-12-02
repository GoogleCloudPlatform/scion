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

package scmauth_test

import (
	"slices"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/ghauth"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
)

func TestNormalizeName(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"scion-frontiers", "SCION_FRONTIERS"},
		{"my.special.repo", "MY_SPECIAL_REPO"},
		{"a-b.c_d", "A_B_C_D"},
		{"GoogleCloudPlatform", "GOOGLECLOUDPLATFORM"},
	}
	for _, tt := range tests {
		if got := scmauth.NormalizeName(tt.in); got != tt.want {
			t.Errorf("NormalizeName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestDefaultKey(t *testing.T) {
	tests := []struct {
		p    scm.Provider
		want string
	}{
		{scm.GitHub, "GITHUB_TOKEN"},
		{scm.GitLab, "GITLAB_TOKEN"},
		{scm.AzureDevOps, "AZURE_DEVOPS_EXT_PAT"},
		{scm.Bitbucket, "BITBUCKET_TOKEN"},
		{scm.Provider("unknown"), ""},
	}
	for _, tt := range tests {
		if got := scmauth.DefaultKey(tt.p); got != tt.want {
			t.Errorf("DefaultKey(%q) = %q, want %q", tt.p, got, tt.want)
		}
	}
	if ghauth.DefaultKey != scmauth.DefaultKey(scm.GitHub) {
		t.Errorf("ghauth.DefaultKey = %q != scmauth.DefaultKey(GitHub) = %q", ghauth.DefaultKey, scmauth.DefaultKey(scm.GitHub))
	}
}

func TestKeys(t *testing.T) {
	tests := []struct {
		name string
		repo scm.Repo
		want []string
	}{
		{
			name: "github",
			repo: scm.Repo{Provider: scm.GitHub, Host: "github.com", Path: scm.RepoPath{"acme-corp", "api.svc"}},
			want: []string{"GH_ACME_CORP__API_SVC", "GH_ACME_CORP"},
		},
		{
			name: "github .git strip",
			repo: scm.Repo{Provider: scm.GitHub, Host: "github.com", Path: scm.RepoPath{"acme", "templates.git"}},
			want: []string{"GH_ACME__TEMPLATES", "GH_ACME"},
		},
		{
			name: "github literal .git preserved",
			repo: scm.Repo{Provider: scm.GitHub, Host: "github.com", Path: scm.RepoPath{"acme", ".git"}},
			want: []string{"GH_ACME___GIT", "GH_ACME"},
		},
		{
			name: "gitlab nested subgroups",
			repo: scm.Repo{Provider: scm.GitLab, Host: "gitlab.com", Path: scm.RepoPath{"grp-a", "sub.b", "sub-c", "api"}},
			want: []string{
				"GL_GRP_A__SUB_B__SUB_C__API",
				"GL_GRP_A__SUB_B__SUB_C",
				"GL_GRP_A__SUB_B",
				"GL_GRP_A",
			},
		},
		{
			name: "azure devops",
			repo: scm.Repo{Provider: scm.AzureDevOps, Host: "dev.azure.com", Path: scm.RepoPath{"my-org", "my.proj", "api-repo"}},
			want: []string{
				"ADO_MY_ORG__MY_PROJ__API_REPO",
				"ADO_MY_ORG__MY_PROJ",
				"ADO_MY_ORG",
			},
		},
		{
			name: "bitbucket",
			repo: scm.Repo{Provider: scm.Bitbucket, Host: "bitbucket.org", Path: scm.RepoPath{"my-ws", "my.repo"}},
			want: []string{"BB_MY_WS__MY_REPO", "BB_MY_WS"},
		},
		{
			name: "unknown provider",
			repo: scm.Repo{Provider: "", Host: "git.corp.example", Path: scm.RepoPath{"a", "b"}},
			want: nil,
		},
		{
			name: "empty path",
			repo: scm.Repo{Provider: scm.GitLab, Host: "gitlab.com"},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := scmauth.Keys(tt.repo)
			if !slices.Equal(got, tt.want) {
				t.Errorf("Keys(%+v) = %v, want %v", tt.repo, got, tt.want)
			}
		})
	}
}

func TestLookupAndLookupConvention(t *testing.T) {
	glRepo := scm.Repo{
		Provider: scm.GitLab,
		Host:     "gitlab.com",
		Path:     scm.RepoPath{"grp", "sub", "api"},
	}

	t.Run("deepest key wins", func(t *testing.T) {
		vals := map[string]string{
			"GL_GRP__SUB__API": "fake-repo",
			"GL_GRP__SUB":      "fake-sub",
			"GL_GRP":           "fake-grp",
			"GITLAB_TOKEN":     "fake-def",
			"GITHUB_TOKEN":     "fake-gh",
		}
		v, k := scmauth.Lookup(glRepo, func(n string) string { return vals[n] })
		if v != "fake-repo" || k != "GL_GRP__SUB__API" {
			t.Errorf("Lookup = (%q, %q), want (fake-repo, GL_GRP__SUB__API)", v, k)
		}
	})

	t.Run("subgroup ancestor wins over root group and default", func(t *testing.T) {
		vals := map[string]string{
			"GL_GRP__SUB":  "fake-sub",
			"GL_GRP":       "fake-grp",
			"GITLAB_TOKEN": "fake-def",
		}
		v, k := scmauth.Lookup(glRepo, func(n string) string { return vals[n] })
		if v != "fake-sub" || k != "GL_GRP__SUB" {
			t.Errorf("Lookup = (%q, %q), want (fake-sub, GL_GRP__SUB)", v, k)
		}
	})

	t.Run("Lookup falls back to DefaultKey while LookupConvention does not", func(t *testing.T) {
		vals := map[string]string{
			"GITLAB_TOKEN": "fake-def",
			"GITHUB_TOKEN": "fake-gh",
		}
		v, k := scmauth.Lookup(glRepo, func(n string) string { return vals[n] })
		if v != "fake-def" || k != "GITLAB_TOKEN" {
			t.Errorf("Lookup = (%q, %q), want (fake-def, GITLAB_TOKEN)", v, k)
		}
		vc, kc := scmauth.LookupConvention(glRepo, func(n string) string { return vals[n] })
		if vc != "" || kc != "" {
			t.Errorf("LookupConvention = (%q, %q), want empty", vc, kc)
		}
	})

	t.Run("never crosses provider keys", func(t *testing.T) {
		var asked []string
		vals := map[string]string{
			"GH_GRP__SUB__API": "fake-gh",
			"GITHUB_TOKEN":     "fake-gh-def",
		}
		v, k := scmauth.Lookup(glRepo, func(n string) string {
			asked = append(asked, n)
			return vals[n]
		})
		if v != "" || k != "" {
			t.Errorf("Lookup crossed provider: got (%q, %q)", v, k)
		}
		wantAsked := []string{"GL_GRP__SUB__API", "GL_GRP__SUB", "GL_GRP", "GITLAB_TOKEN"}
		if !slices.Equal(asked, wantAsked) {
			t.Errorf("asked keys = %v, want %v", asked, wantAsked)
		}
	})
}

func TestValidSecretName(t *testing.T) {
	valid := []string{"A", "GITHUB_TOKEN", "GL_ACME__REPO", "ADO_123"}
	for _, s := range valid {
		if !scmauth.ValidSecretName(s) {
			t.Errorf("ValidSecretName(%q) = false, want true", s)
		}
	}
	invalid := []string{"", "1ABC", "_ABC", "lowercase", "GL-TOKEN", "GL TOKEN", "GL_TOKEN=1"}
	for _, s := range invalid {
		if scmauth.ValidSecretName(s) {
			t.Errorf("ValidSecretName(%q) = true, want false", s)
		}
	}
}
