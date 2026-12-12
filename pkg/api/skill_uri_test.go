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

package api

import (
	"strings"
	"testing"
)

func TestValidateSkillName(t *testing.T) {
	valid := []string{
		"a",
		"scion",
		"security-audit",
		"my-skill-123",
		"a1",
		"abc",
		"a-b",
	}
	for _, name := range valid {
		if err := ValidateSkillName(name); err != nil {
			t.Errorf("ValidateSkillName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []struct {
		name string
		desc string
	}{
		{"", "empty"},
		{"-leading", "leading hyphen"},
		{"trailing-", "trailing hyphen"},
		{"My_Skill", "uppercase and underscore"},
		{"UPPER", "all uppercase"},
		{"has space", "contains space"},
		{"has.dot", "contains dot"},
		{"has/slash", "contains slash"},
		{strings.Repeat("a", 65), "too long"},
	}
	for _, tc := range invalid {
		if err := ValidateSkillName(tc.name); err == nil {
			t.Errorf("ValidateSkillName(%q) [%s] expected error, got nil", tc.name, tc.desc)
		}
	}
}

func TestParseSkillURI_ValidForms(t *testing.T) {
	tests := []struct {
		input    string
		registry string
		scope    string
		scopeID  string
		name     string
		version  string
	}{
		// Full canonical
		{"skill://scion/global/scion@^1.0", "scion", "global", "", "scion", "^1.0"},
		// No registry (empty → default scion)
		{"skill:///global/scion@^1.0", "scion", "global", "", "scion", "^1.0"},
		// No version → latest
		{"skill://scion/global/scion", "scion", "global", "", "scion", "latest"},
		// With scope ID
		{"skill://scion/project/my-proj/my-skill@1.0.0", "scion", "project", "my-proj", "my-skill", "1.0.0"},
		// User scope
		{"skill://scion/user/alice/my-skill@latest", "scion", "user", "alice", "my-skill", "latest"},
		// Global scope
		{"skill://scion/global/shared-tool@~1.2", "scion", "global", "", "shared-tool", "~1.2"},
		// No scope (search order)
		{"skill://scion/my-skill@latest", "scion", "", "", "my-skill", "latest"},
		// Registry alias: global
		{"skill://global/my-skill", "scion", "global", "", "my-skill", "latest"},
		{"skill://global/my-skill@^1.0", "scion", "global", "", "my-skill", "^1.0"},
		// Registry alias: project
		{"skill://project/my-skill@latest", "scion", "project", "", "my-skill", "latest"},
		// Registry alias: user
		{"skill://user/my-skill@1.0", "scion", "user", "", "my-skill", "1.0"},
		// Registry alias: project with scope ID
		{"skill://project/my-proj-id/my-skill@1.0", "scion", "project", "my-proj-id", "my-skill", "1.0"},
		// Bare name
		{"scion", "scion", "", "", "scion", "latest"},
		{"security-audit", "scion", "", "", "security-audit", "latest"},
		{"my-skill-123", "scion", "", "", "my-skill-123", "latest"},
		// Version: exact semver
		{"skill://scion/global/scion@1.2.3", "scion", "global", "", "scion", "1.2.3"},
		// Version: caret
		{"skill://scion/global/scion@^1.0", "scion", "global", "", "scion", "^1.0"},
		// Version: tilde
		{"skill://scion/global/scion@~1.2", "scion", "global", "", "scion", "~1.2"},
		// Version: sha256
		{"skill://scion/global/scion@sha256:abc123", "scion", "global", "", "scion", "sha256:abc123"},
		// Version: v prefix stripped
		{"skill://scion/global/scion@v1.2.3", "scion", "global", "", "scion", "1.2.3"},
		// Custom registry hostname
		{"skill://registry.example.com/global/my-skill@1.0", "registry.example.com", "global", "", "my-skill", "1.0"},
		// No scope, no version
		{"skill://scion/my-skill", "scion", "", "", "my-skill", "latest"},
		// Single name after skill:// — equivalent to skill://scion/<name> (AC #5)
		{"skill://my-skill", "scion", "", "", "my-skill", "latest"},
		{"skill://my-skill@1.2", "scion", "", "", "my-skill", "1.2"},
		{"skill://security-audit-v2", "scion", "", "", "security-audit-v2", "latest"},
		// Single name "core" after skill:// — skill named "core", not retired scope
		{"skill://core", "scion", "", "", "core", "latest"},
		{"skill://core@1.0", "scion", "", "", "core", "1.0"},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got, err := ParseSkillURI(tc.input)
			if err != nil {
				t.Fatalf("ParseSkillURI(%q) unexpected error: %v", tc.input, err)
			}
			if got.Registry != tc.registry {
				t.Errorf("Registry = %q, want %q", got.Registry, tc.registry)
			}
			if got.Scope != tc.scope {
				t.Errorf("Scope = %q, want %q", got.Scope, tc.scope)
			}
			if got.ScopeID != tc.scopeID {
				t.Errorf("ScopeID = %q, want %q", got.ScopeID, tc.scopeID)
			}
			if got.Name != tc.name {
				t.Errorf("Name = %q, want %q", got.Name, tc.name)
			}
			if got.Version != tc.version {
				t.Errorf("Version = %q, want %q", got.Version, tc.version)
			}
			if got.Raw != tc.input {
				t.Errorf("Raw = %q, want %q", got.Raw, tc.input)
			}
		})
	}
}

func TestParseSkillURI_InvalidForms(t *testing.T) {
	tests := []struct {
		input string
		desc  string
	}{
		{"", "empty URI"},
		{"skill://scion/global/@^1.0", "empty name"},
		{"skill://scion/global/My_Skill@1.0", "name not kebab-case"},
		{"skill://scion/invalid-scope/team/name@1.0", "invalid-scope is not a valid scope"},
		{"skill://scion/global/name@", "empty version after @"},
		{"skill://scion/unknown-scope/name@1.0", "unrecognized scope keyword"},
		{"../traversal", "path traversal in bare name"},
		{"path/name", "slash in bare name"},
		{"http://example.com/skill", "wrong scheme"},
		{"skill://scion/a/b/c/d@1.0", "too many segments"},
		{"UPPER", "uppercase bare name"},
		{"-leading-hyphen", "leading hyphen in bare name"},
		{"skill://scion/global/" + strings.Repeat("a", 65) + "@1.0", "name too long"},
		// Alias forms with no skill name still error (alias branch wins over single-segment rule)
		{"skill://global", "alias global with no skill name"},
		{"skill://global/some-id/my-skill", "alias global with scope ID"},
		{"skill://project", "alias project with no skill name"},
		{"skill://user", "alias user with no skill name"},
		// Empty URI after skill://
		{"skill://", "empty after skill://"},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			_, err := ParseSkillURI(tc.input)
			if err == nil {
				t.Errorf("ParseSkillURI(%q) expected error for %s, got nil", tc.input, tc.desc)
			}
		})
	}
}

func TestParseSkillURI_CoreScopeRejected(t *testing.T) {
	tests := []struct {
		input           string
		wantReplacement string
	}{
		{"skill://core/my-skill", "skill://scion/global/my-skill"},
		{"skill://core/my-skill@^1.0", "skill://scion/global/my-skill@^1.0"},
		{"skill://core/some-id/my-skill", "skill://scion/global/my-skill"},
		{"skill://scion/core/my-skill", "skill://scion/global/my-skill"},
		{"skill://scion/core/my-skill@v1.2.3", "skill://scion/global/my-skill@1.2.3"},
		{"skill:///core/my-skill@^1.0", "skill://scion/global/my-skill@^1.0"},
		{"skill://registry.example.com/core/my-skill@1.0", "skill://registry.example.com/global/my-skill@1.0"},
		{"skill://registry.example.com/core/some-id/my-skill", "skill://registry.example.com/global/my-skill"},
		{"skill://registry.example.com/core/INVALID_NAME", "skill://registry.example.com/global/<name>"},
		{"skill://scion/core/some-id/my-skill", "skill://scion/global/my-skill"},
		{"skill://core/", "skill://scion/global/<name>"},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			_, err := ParseSkillURI(tc.input)
			if err == nil {
				t.Fatalf("ParseSkillURI(%q) expected error, got nil", tc.input)
			}
			if !strings.Contains(err.Error(), `"core" skill scope is no longer supported`) {
				t.Errorf("ParseSkillURI(%q) error = %q, want retired core message", tc.input, err.Error())
			}
			if !strings.Contains(err.Error(), tc.wantReplacement) {
				t.Errorf("ParseSkillURI(%q) error = %q, want replacement %q", tc.input, err.Error(), tc.wantReplacement)
			}

			// NormalizeSkillURI delegates skill:// inputs to ParseSkillURI and surfaces the same clear error.
			if _, nerr := NormalizeSkillURI(tc.input); nerr == nil || !strings.Contains(nerr.Error(), tc.wantReplacement) {
				t.Errorf("NormalizeSkillURI(%q) error = %v, want replacement %q", tc.input, nerr, tc.wantReplacement)
			}
		})
	}
}

func TestSkillURIScheme(t *testing.T) {
	tests := []struct {
		uri    string
		scheme string
	}{
		{"skill://scion/global/my-skill", "skill"},
		{"gh://owner/repo/name", "gh"},
		{"gcp-skill://alias/ID", "gcp-skill"},
		{"https://github.com/owner/repo/tree/main/skills/s", "https"},
		{"my-skill", "skill"},
	}
	for _, tt := range tests {
		t.Run(tt.uri, func(t *testing.T) {
			if got := SkillURIScheme(tt.uri); got != tt.scheme {
				t.Errorf("SkillURIScheme(%q) = %q, want %q", tt.uri, got, tt.scheme)
			}
		})
	}
}

func TestSkillBaseURI(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"bare", "my-skill", "my-skill"},
		{"bare versioned", "my-skill@1.0", "my-skill"},
		{"plain", "scion://my-skill", "scion://my-skill"},
		{"versioned", "scion://my-skill@1.0", "scion://my-skill"},
		{"versioned latest", "scion://my-skill@latest", "scion://my-skill"},
		{"scoped versioned", "skill://scion/global/x@2.0", "skill://scion/global/x"},
		{"scoped unversioned", "skill://scion/global/no-at-tail", "skill://scion/global/no-at-tail"},
		{"https versioned", "https://example.com/skills/my-skill@1.0", "https://example.com/skills/my-skill"},
		{"https unversioned", "https://example.com/skills/my-skill", "https://example.com/skills/my-skill"},
		{"userinfo", "skill://u@host/a", "skill://u@host/a"},
		{"userinfo versioned", "skill://u:p@host/a@1.0", "skill://u:p@host/a"},
		{"userinfo with @", "skill://u@x:p@host/a", "skill://u@x:p@host/a"},
		{"userinfo with @ versioned", "skill://u@x:p@host/a@1.0", "skill://u@x:p@host/a"},
		{"query", "gh://o/r/s?token=X", "gh://o/r/s?token=X"},
		{"query versioned", "gh://o/r/s@v1?token=X", "gh://o/r/s?token=X"},
		{"query with @ and /", "gh://o/r/s@v1?token=a@b/c", "gh://o/r/s?token=a@b/c"},
		{"query with @ unversioned", "gh://o/r/s?token=a@b", "gh://o/r/s?token=a@b"},
		{"gh slashed ref", "gh://o/r/s@release/v1.2", "gh://o/r/s"},
		{"gh subpath slashed ref", "gh://o/r/.claude/skills/triage@release/v1.2", "gh://o/r/.claude/skills/triage"},
		{"gh subpath slashed ref with query", "gh://o/r/.claude/skills/triage@release/v1.2?token=X", "gh://o/r/.claude/skills/triage?token=X"},
		{"gh uppercase scheme slashed ref", "GH://o/r/.claude/skills/triage@feat/a/b", "GH://o/r/.claude/skills/triage"},
		{"gl slashed ref", "gl://g/p/s@release/v1.2", "gl://g/p/s"},
		{"ado slashed ref", "ado://o/p/r/s@release/v1.2", "ado://o/p/r/s"},
		{"bb slashed ref", "bb://w/r/s@release/v1.2", "bb://w/r/s"},
		{"fragment versioned", "gh://o/r/s@v1#frag", "gh://o/r/s#frag"},
		{"fragment with @", "gh://o/r/s#a@b", "gh://o/r/s#a@b"},
		{"deep path versioned", "gcp-skill://bucket/path/s@3", "gcp-skill://bucket/path/s"},
		{"trailing slash", "gcp-skill://bucket/path/s/", "gcp-skill://bucket/path/s/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SkillBaseURI(tt.in); got != tt.want {
				t.Errorf("SkillBaseURI(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
