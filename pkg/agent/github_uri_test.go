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
	"strings"
	"testing"
)

func TestParseGHShorthand(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		want      *GitHubSkillRef
		wantError bool
	}{
		{
			name: "basic without ref",
			uri:  "gh://addyosmani/agent-skills/code-simplification",
			want: &GitHubSkillRef{
				Owner:     "addyosmani",
				Repo:      "agent-skills",
				SkillName: "code-simplification",
				Ref:       "",
				SkillPath: "skills/code-simplification",
			},
		},
		{
			name: "with branch ref",
			uri:  "gh://addyosmani/agent-skills/code-simplification@main",
			want: &GitHubSkillRef{
				Owner:     "addyosmani",
				Repo:      "agent-skills",
				SkillName: "code-simplification",
				Ref:       "main",
				SkillPath: "skills/code-simplification",
			},
		},
		{
			name: "with tag ref",
			uri:  "gh://addyosmani/agent-skills/code-simplification@v1.0.0",
			want: &GitHubSkillRef{
				Owner:     "addyosmani",
				Repo:      "agent-skills",
				SkillName: "code-simplification",
				Ref:       "v1.0.0",
				SkillPath: "skills/code-simplification",
			},
		},
		{
			name: "with commit SHA ref",
			uri:  "gh://addyosmani/agent-skills/code-simplification@abc123f",
			want: &GitHubSkillRef{
				Owner:     "addyosmani",
				Repo:      "agent-skills",
				SkillName: "code-simplification",
				Ref:       "abc123f",
				SkillPath: "skills/code-simplification",
			},
		},
		{
			name:      "missing skill name",
			uri:       "gh://owner/repo",
			wantError: true,
		},
		{
			name: "explicit subpath with dot-prefixed dir and sha",
			uri:  "gh://owner/repo/.claude/skills/triage@0123456789abcdef0123456789abcdef01234567",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "triage",
				Ref:       "0123456789abcdef0123456789abcdef01234567",
				SkillPath: ".claude/skills/triage",
			},
		},
		{
			name: "explicit subpath with dot-prefixed dir without ref",
			uri:  "gh://owner/repo/.claude/skills/triage",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "triage",
				Ref:       "",
				SkillPath: ".claude/skills/triage",
			},
		},
		{
			name: "explicit subpath with .agents dir and token",
			uri:  "gh://owner/repo/.agents/skills/review@v1.2.3?token=MY_TOKEN",
			want: &GitHubSkillRef{
				Owner:           "owner",
				Repo:            "repo",
				SkillName:       "review",
				Ref:             "v1.2.3",
				SkillPath:       ".agents/skills/review",
				TokenSecretName: "MY_TOKEN",
			},
		},
		{
			name: "explicit subpath with .github dir",
			uri:  "gh://owner/repo/.github/skills/release@main",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "release",
				Ref:       "main",
				SkillPath: ".github/skills/release",
			},
		},
		{
			name: "explicit skills/ subpath does not double-prefix",
			uri:  "gh://owner/repo/skills/triage",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "triage",
				Ref:       "",
				SkillPath: "skills/triage",
			},
		},
		{
			name: "deep multi-segment subpath with branch ref",
			uri:  "gh://owner/repo/a/b/c/my-skill@main",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "my-skill",
				Ref:       "main",
				SkillPath: "a/b/c/my-skill",
			},
		},
		{
			name: "multi-segment subpath with slashed branch ref",
			uri:  "gh://owner/repo/.claude/skills/triage@release/v1.2",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "triage",
				Ref:       "release/v1.2",
				SkillPath: ".claude/skills/triage",
			},
		},
		{
			name:      "empty segment double slash",
			uri:       "gh://owner/repo//name",
			wantError: true,
		},
		{
			name:      "empty segment inside subpath",
			uri:       "gh://owner/repo/.claude//skills/triage",
			wantError: true,
		},
		{
			name:      "trailing slash rejected",
			uri:       "gh://owner/repo/.claude/skills/triage/",
			wantError: true,
		},
		{
			name:      "trailing slash before ref rejected",
			uri:       "gh://owner/repo/.claude/skills/@main",
			wantError: true,
		},
		{
			name:      "dotdot traversal in subpath rejected",
			uri:       "gh://owner/repo/.claude/../secret",
			wantError: true,
		},
		{
			name:      "dotdot at start of subpath rejected",
			uri:       "gh://owner/repo/../secret",
			wantError: true,
		},
		{
			name:      "embedded dotdot in subpath segment rejected",
			uri:       "gh://owner/repo/a..b/skill",
			wantError: true,
		},
		{
			name:      "single dot segment in subpath rejected",
			uri:       "gh://owner/repo/./skills/triage",
			wantError: true,
		},
		{
			name:      "single dot final segment rejected",
			uri:       "gh://owner/repo/.claude/skills/.",
			wantError: true,
		},
		{
			name:      "backslash in subpath rejected",
			uri:       "gh://owner/repo/.claude\\skills/triage",
			wantError: true,
		},
		{
			name:      "backslash in single segment rejected",
			uri:       "gh://owner/repo/bad\\skill",
			wantError: true,
		},
		{
			name:      "null byte in subpath rejected",
			uri:       "gh://owner/repo/.claude/skills/triage\x00",
			wantError: true,
		},
		{
			name:      "control char in subpath rejected",
			uri:       "gh://owner/repo/.claude\n/skills/triage",
			wantError: true,
		},
		{
			name:      "fragment in subpath rejected",
			uri:       "gh://owner/repo/.claude/skills/triage#frag",
			wantError: true,
		},
		{
			name:      "fragment in ref rejected",
			uri:       "gh://owner/repo/.claude/skills/triage@main#frag",
			wantError: true,
		},
		{
			name:      "equals in intermediate segment rejected",
			uri:       "gh://owner/repo/a=b/triage",
			wantError: true,
		},
		{
			name:      "ampersand in intermediate segment rejected",
			uri:       "gh://owner/repo/a&b/triage",
			wantError: true,
		},
		{
			name:      "dotdot in ref rejected",
			uri:       "gh://owner/repo/.claude/skills/triage@a..b",
			wantError: true,
		},
		{
			name:      "at-sign in intermediate path segment rejected",
			uri:       "gh://owner/repo/a@b/skills/triage@main",
			wantError: true,
		},
		{
			name:      "multiple at-signs rejected",
			uri:       "gh://owner/repo/foo@bar@baz",
			wantError: true,
		},
		{
			name:      "colon in intermediate path segment rejected",
			uri:       "gh://owner/repo/.claude:bad/skills/triage",
			wantError: true,
		},
		{
			name:      "colon in single skill name rejected",
			uri:       "gh://owner/repo/bad:skill",
			wantError: true,
		},
		{
			name:      "leading whitespace in segment rejected",
			uri:       "gh://owner/repo/ .claude/skills/triage",
			wantError: true,
		},
		{
			name:      "trailing whitespace in skill name rejected",
			uri:       "gh://owner/repo/.claude/skills/triage ",
			wantError: true,
		},
		{
			name:      "segment exceeding 255 bytes rejected",
			uri:       "gh://owner/repo/" + strings.Repeat("a", 256),
			wantError: true,
		},
		{
			name:      "path exceeding 16 segments rejected",
			uri:       "gh://owner/repo/" + strings.Repeat("a/", 16) + "triage",
			wantError: true,
		},
		{
			name:      "path exceeding 1024 bytes rejected",
			uri:       "gh://owner/repo/" + strings.Repeat(strings.Repeat("a", 200)+"/", 5) + strings.Repeat("b", 30),
			wantError: true,
		},
		{
			name:      "control char in ref rejected",
			uri:       "gh://owner/repo/.claude/skills/triage@main\x00",
			wantError: true,
		},
		{
			name:      "empty ref after @",
			uri:       "gh://owner/repo/skill@",
			wantError: true,
		},
		{
			name:      "empty owner",
			uri:       "gh:///repo/skill",
			wantError: true,
		},
		{
			name:      "not a gh URI",
			uri:       "skill://my-skill",
			wantError: true,
		},
		{
			name: "uppercase scheme GH://",
			uri:  "GH://owner/repo/skill",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "skill",
				Ref:       "",
				SkillPath: "skills/skill",
			},
		},
		{
			name: "mixed-case scheme Gh:// with ref",
			uri:  "Gh://owner/repo/skill@main",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "skill",
				Ref:       "main",
				SkillPath: "skills/skill",
			},
		},
		{
			name: "with ?token= param",
			uri:  "gh://owner/repo/skill?token=MY_TOKEN",
			want: &GitHubSkillRef{
				Owner:           "owner",
				Repo:            "repo",
				SkillName:       "skill",
				Ref:             "",
				SkillPath:       "skills/skill",
				TokenSecretName: "MY_TOKEN",
			},
		},
		{
			name: "with @ref and ?token= param",
			uri:  "gh://owner/repo/skill@main?token=MY_TOKEN",
			want: &GitHubSkillRef{
				Owner:           "owner",
				Repo:            "repo",
				SkillName:       "skill",
				Ref:             "main",
				SkillPath:       "skills/skill",
				TokenSecretName: "MY_TOKEN",
			},
		},
		{
			name: "no ?token= param — TokenSecretName empty",
			uri:  "gh://owner/repo/skill",
			want: &GitHubSkillRef{
				Owner:           "owner",
				Repo:            "repo",
				SkillName:       "skill",
				Ref:             "",
				SkillPath:       "skills/skill",
				TokenSecretName: "",
			},
		},
		{
			name:      "?token= with invalid lowercase name",
			uri:       "gh://owner/repo/skill?token=invalid-name",
			wantError: true,
		},
		{
			name:      "?token= with empty value",
			uri:       "gh://owner/repo/skill?token=",
			wantError: true,
		},
		{
			name:      "unsupported query parameter",
			uri:       "gh://owner/repo/skill?foo=bar",
			wantError: true,
		},
		{
			name:      "ref containing colon is rejected",
			uri:       "gh://owner/repo/skill@main:skills/other",
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseGitHubSkillURI(tt.uri)
			if tt.wantError {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Owner != tt.want.Owner {
				t.Errorf("Owner = %q, want %q", got.Owner, tt.want.Owner)
			}
			if got.Repo != tt.want.Repo {
				t.Errorf("Repo = %q, want %q", got.Repo, tt.want.Repo)
			}
			if got.SkillName != tt.want.SkillName {
				t.Errorf("SkillName = %q, want %q", got.SkillName, tt.want.SkillName)
			}
			if got.Ref != tt.want.Ref {
				t.Errorf("Ref = %q, want %q", got.Ref, tt.want.Ref)
			}
			if got.SkillPath != tt.want.SkillPath {
				t.Errorf("SkillPath = %q, want %q", got.SkillPath, tt.want.SkillPath)
			}
			if got.TokenSecretName != tt.want.TokenSecretName {
				t.Errorf("TokenSecretName = %q, want %q", got.TokenSecretName, tt.want.TokenSecretName)
			}
			if got.Raw != tt.uri {
				t.Errorf("Raw = %q, want %q", got.Raw, tt.uri)
			}
		})
	}
}

func TestParseGitHubFullURL(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		want      *GitHubSkillRef
		wantError bool
	}{
		{
			name: "standard skills path",
			uri:  "https://github.com/owner/repo/tree/main/skills/my-skill",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "my-skill",
				Ref:       "main",
				SkillPath: "skills/my-skill",
			},
		},
		{
			name: "with tag ref",
			uri:  "https://github.com/owner/repo/tree/v1.0/skills/my-skill",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "my-skill",
				Ref:       "v1.0",
				SkillPath: "skills/my-skill",
			},
		},
		{
			name: "custom path",
			uri:  "https://github.com/owner/repo/tree/abc123/custom/path/skill",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "skill",
				Ref:       "abc123",
				SkillPath: "custom/path/skill",
			},
		},
		{
			name:      "missing tree segment",
			uri:       "https://github.com/owner/repo",
			wantError: true,
		},
		{
			name:      "blob instead of tree",
			uri:       "https://github.com/owner/repo/blob/main/file.go",
			wantError: true,
		},
		{
			name:      "ref containing colon is rejected",
			uri:       "https://github.com/owner/repo/tree/main:bad/skills/skill",
			wantError: true,
		},
		{
			name: "uppercase HTTPS scheme and host",
			uri:  "HTTPS://GITHUB.COM/owner/repo/tree/main/skills/skill",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "skill",
				Ref:       "main",
				SkillPath: "skills/skill",
			},
		},
		{
			name: "mixed-case Http scheme and host",
			uri:  "Http://GitHub.Com/owner/repo/tree/main/skills/skill",
			want: &GitHubSkillRef{
				Owner:     "owner",
				Repo:      "repo",
				SkillName: "skill",
				Ref:       "main",
				SkillPath: "skills/skill",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseGitHubSkillURI(tt.uri)
			if tt.wantError {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Owner != tt.want.Owner {
				t.Errorf("Owner = %q, want %q", got.Owner, tt.want.Owner)
			}
			if got.Repo != tt.want.Repo {
				t.Errorf("Repo = %q, want %q", got.Repo, tt.want.Repo)
			}
			if got.SkillName != tt.want.SkillName {
				t.Errorf("SkillName = %q, want %q", got.SkillName, tt.want.SkillName)
			}
			if got.Ref != tt.want.Ref {
				t.Errorf("Ref = %q, want %q", got.Ref, tt.want.Ref)
			}
			if got.SkillPath != tt.want.SkillPath {
				t.Errorf("SkillPath = %q, want %q", got.SkillPath, tt.want.SkillPath)
			}
			if got.Raw != tt.uri {
				t.Errorf("Raw = %q, want %q", got.Raw, tt.uri)
			}
		})
	}
}
