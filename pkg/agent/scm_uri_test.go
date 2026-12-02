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
	"reflect"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

func TestParseSCMSkillURI(t *testing.T) {
	const sha = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"

	tests := []struct {
		name      string
		uri       string
		wantProv  scm.Provider
		wantHost  string
		wantPath  scm.RepoPath
		wantSkill string
		wantRef   string
		wantSPath string
		wantToken string
		wantErr   string
	}{
		{
			name:      "gl depth 2",
			uri:       "gl://grp/proj/my-skill",
			wantProv:  scm.GitLab,
			wantHost:  "gitlab.com",
			wantPath:  scm.RepoPath{"grp", "proj"},
			wantSkill: "my-skill",
			wantSPath: "skills/my-skill",
		},
		{
			name:      "gl nested with double slash, ref, token",
			uri:       "gl://a/b/c//my-skill@v1?token=GL_KEY",
			wantProv:  scm.GitLab,
			wantHost:  "gitlab.com",
			wantPath:  scm.RepoPath{"a", "b", "c"},
			wantSkill: "my-skill",
			wantRef:   "v1",
			wantSPath: "skills/my-skill",
			wantToken: "GL_KEY",
		},
		{
			name:      "gl explicit double slash depth 2",
			uri:       "gl://grp/proj//my-skill@main",
			wantProv:  scm.GitLab,
			wantHost:  "gitlab.com",
			wantPath:  scm.RepoPath{"grp", "proj"},
			wantSkill: "my-skill",
			wantRef:   "main",
			wantSPath: "skills/my-skill",
		},
		{
			name:      "gitlab full web URL custom path",
			uri:       "https://gitlab.com/a/b/c/-/tree/main/custom/dir/my-skill?token=GL_CUSTOM",
			wantProv:  scm.GitLab,
			wantHost:  "gitlab.com",
			wantPath:  scm.RepoPath{"a", "b", "c"},
			wantSkill: "my-skill",
			wantRef:   "main",
			wantSPath: "custom/dir/my-skill",
			wantToken: "GL_CUSTOM",
		},
		{
			name:    "gl nested without double slash rejected with fixed hint",
			uri:     "gl://a/b/c/d",
			wantErr: api.NestedGitLabGroupHint,
		},
		{
			name:      "ado shorthand",
			uri:       "ado://org/proj/repo/my-skill@main?token=ADO_KEY",
			wantProv:  scm.AzureDevOps,
			wantHost:  "dev.azure.com",
			wantPath:  scm.RepoPath{"org", "proj", "repo"},
			wantSkill: "my-skill",
			wantRef:   "main",
			wantSPath: "skills/my-skill",
			wantToken: "ADO_KEY",
		},
		{
			name:      "ado web URL GB branch",
			uri:       "https://dev.azure.com/org/proj/_git/repo?path=/custom/my-skill&version=GBrelease/v1&token=ADO_KEY",
			wantProv:  scm.AzureDevOps,
			wantHost:  "dev.azure.com",
			wantPath:  scm.RepoPath{"org", "proj", "repo"},
			wantSkill: "my-skill",
			wantRef:   "refs/heads/release/v1",
			wantSPath: "custom/my-skill",
			wantToken: "ADO_KEY",
		},
		{
			name:      "ado web URL legacy visualstudio.com GC sha",
			uri:       "https://org.visualstudio.com/proj/_git/repo?path=/skills/s&version=GC" + sha,
			wantProv:  scm.AzureDevOps,
			wantHost:  "dev.azure.com",
			wantPath:  scm.RepoPath{"org", "proj", "repo"},
			wantSkill: "s",
			wantRef:   sha,
			wantSPath: "skills/s",
		},
		{
			name:      "bb shorthand",
			uri:       "bb://ws/repo/my-skill@v2?token=BB_KEY",
			wantProv:  scm.Bitbucket,
			wantHost:  "bitbucket.org",
			wantPath:  scm.RepoPath{"ws", "repo"},
			wantSkill: "my-skill",
			wantRef:   "v2",
			wantSPath: "skills/my-skill",
			wantToken: "BB_KEY",
		},
		{
			name:      "bitbucket web URL",
			uri:       "https://bitbucket.org/ws/repo/src/main/custom/my-skill",
			wantProv:  scm.Bitbucket,
			wantHost:  "bitbucket.org",
			wantPath:  scm.RepoPath{"ws", "repo"},
			wantSkill: "my-skill",
			wantRef:   "main",
			wantSPath: "custom/my-skill",
		},
		{
			name:    "gh scheme rejected by ParseSCMSkillURI",
			uri:     "gh://owner/repo/skill",
			wantErr: "not an SCM skill URI",
		},
		{
			name:    "github web URL rejected by ParseSCMSkillURI",
			uri:     "https://github.com/owner/repo/tree/main/skills/skill",
			wantErr: "not an SCM skill URI",
		},
		{
			name:    "http gitlab URL rejected",
			uri:     "http://gitlab.com/a/b/-/tree/main/skills/s",
			wantErr: "not an SCM skill URI",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref, err := ParseSCMSkillURI(tt.uri)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("ParseSCMSkillURI(%q) = %+v, want error containing %q", tt.uri, ref, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("ParseSCMSkillURI(%q) error = %q, want substring %q", tt.uri, err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSCMSkillURI(%q) unexpected error: %v", tt.uri, err)
			}
			if ref.Provider != tt.wantProv {
				t.Errorf("Provider = %q, want %q", ref.Provider, tt.wantProv)
			}
			if ref.Repo.Host != tt.wantHost {
				t.Errorf("Repo.Host = %q, want %q", ref.Repo.Host, tt.wantHost)
			}
			if !reflect.DeepEqual(ref.Repo.Path, tt.wantPath) {
				t.Errorf("Repo.Path = %v, want %v", ref.Repo.Path, tt.wantPath)
			}
			if ref.SkillName != tt.wantSkill {
				t.Errorf("SkillName = %q, want %q", ref.SkillName, tt.wantSkill)
			}
			if ref.Ref != tt.wantRef {
				t.Errorf("Ref = %q, want %q", ref.Ref, tt.wantRef)
			}
			if ref.SkillPath != tt.wantSPath {
				t.Errorf("SkillPath = %q, want %q", ref.SkillPath, tt.wantSPath)
			}
			if ref.TokenSecretName != tt.wantToken {
				t.Errorf("TokenSecretName = %q, want %q", ref.TokenSecretName, tt.wantToken)
			}
			if ref.Raw != tt.uri {
				t.Errorf("Raw = %q, want %q", ref.Raw, tt.uri)
			}
		})
	}
}

func TestNormalizeThenParseSCMSkillURI_RoundTrip(t *testing.T) {
	inputs := []string{
		"gl://grp/proj/my-skill@main",
		"gl://grp/sub/proj//my-skill@v1?token=GL_TOK",
		"https://gitlab.com/grp/sub/proj/-/tree/main/custom/my skill",
		"https://gitlab.com/grp/proj/-/tree/main/skills/café skill",
		"ado://org/proj/repo/my-skill@main?token=ADO_TOK",
		"https://dev.azure.com/org/proj/_git/repo?path=/custom/my%20skill&version=GBmain",
		"https://dev.azure.com/org/proj/_git/repo?path=/skills/caf%C3%A9%20skill&version=GBmain",
		"bb://ws/repo/my-skill@main?token=BB_TOK",
		"https://bitbucket.org/ws/repo/src/main/custom/my skill",
		"https://bitbucket.org/ws/repo/src/main/skills/café skill",
	}
	for _, in := range inputs {
		norm, err := api.NormalizeSkillURI(in)
		if err != nil {
			t.Fatalf("NormalizeSkillURI(%q) error: %v", in, err)
		}
		ref, err := ParseSCMSkillURI(norm)
		if err != nil {
			t.Fatalf("ParseSCMSkillURI(%q) (from %q) error: %v", norm, in, err)
		}
		if ref.SkillName == "" || ref.SkillPath == "" {
			t.Errorf("ParseSCMSkillURI(%q) returned empty skill fields: %+v", norm, ref)
		}
	}
}

func TestNormalizeThenParseSCMSkillURI_ADOSpecialCharsRoundTrip(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		wantSkillPath string
		wantSkillName string
	}{
		{
			name:          "plus",
			input:         "https://dev.azure.com/org/proj/_git/repo?path=/custom/c%2B%2B&version=GBmain",
			wantSkillPath: "custom/c++",
			wantSkillName: "c++",
		},
		{
			name:          "ampersand",
			input:         "https://dev.azure.com/org/proj/_git/repo?path=/custom/a%26b&version=GBmain",
			wantSkillPath: "custom/a&b",
			wantSkillName: "a&b",
		},
		{
			name:          "equals",
			input:         "https://dev.azure.com/org/proj/_git/repo?path=/custom/k%3Dv&version=GBmain",
			wantSkillPath: "custom/k=v",
			wantSkillName: "k=v",
		},
		{
			name:          "percent",
			input:         "https://dev.azure.com/org/proj/_git/repo?path=/custom/100%25&version=GBmain",
			wantSkillPath: "custom/100%",
			wantSkillName: "100%",
		},
		{
			name:          "hash",
			input:         "https://dev.azure.com/org/proj/_git/repo?path=/custom/c%23&version=GBmain",
			wantSkillPath: "custom/c#",
			wantSkillName: "c#",
		},
		{
			name:          "space_and_non_ascii",
			input:         "https://dev.azure.com/org/proj/_git/repo?path=/custom/caf%C3%A9%20c%2B%2B%20%26%20co&version=GBmain",
			wantSkillPath: "custom/café c++ & co",
			wantSkillName: "café c++ & co",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			norm, err := api.NormalizeSkillURI(tc.input)
			if err != nil {
				t.Fatalf("NormalizeSkillURI(%q) error: %v", tc.input, err)
			}
			norm2, err := api.NormalizeSkillURI(norm)
			if err != nil {
				t.Fatalf("second NormalizeSkillURI(%q) error: %v", norm, err)
			}
			if norm2 != norm {
				t.Fatalf("not idempotent: %q -> %q -> %q", tc.input, norm, norm2)
			}
			ref, err := ParseSCMSkillURI(norm)
			if err != nil {
				t.Fatalf("ParseSCMSkillURI(%q) error: %v", norm, err)
			}
			if ref.SkillPath != tc.wantSkillPath {
				t.Errorf("SkillPath = %q, want %q", ref.SkillPath, tc.wantSkillPath)
			}
			if ref.SkillName != tc.wantSkillName {
				t.Errorf("SkillName = %q, want %q", ref.SkillName, tc.wantSkillName)
			}
		})
	}
}

func TestParseSCMSkillURI_RejectsEncodedDelimitersInPaths(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		forbid []string
	}{
		{
			name:   "gitlab_encoded_question_mark",
			input:  "https://gitlab.com/g/p/-/tree/main/catalog/b%3Ftoken=GL_PROD",
			forbid: []string{"GL_PROD", "b%3F", "b?", "catalog"},
		},
		{
			name:   "gitlab_encoded_hash",
			input:  "https://gitlab.com/g/p/-/tree/main/catalog/b%23frag",
			forbid: []string{"frag", "b%23", "b#", "catalog"},
		},
		{
			name:   "bitbucket_encoded_question_mark",
			input:  "https://bitbucket.org/ws/r/src/main/catalog/b%3Ftoken=BB_PROD",
			forbid: []string{"BB_PROD", "b%3F", "b?", "catalog"},
		},
		{
			name:   "bitbucket_encoded_hash",
			input:  "https://bitbucket.org/ws/r/src/main/catalog/b%23frag",
			forbid: []string{"frag", "b%23", "b#", "catalog"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := ParseSCMSkillURI(tc.input)
			if err == nil {
				t.Fatalf("ParseSCMSkillURI(%q) = %+v, want error", tc.input, ref)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("error %q must not echo input fragment %q", err.Error(), bad)
				}
			}
		})
	}
}
