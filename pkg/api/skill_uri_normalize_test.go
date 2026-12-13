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

func TestNormalizeSkillURI(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string // empty means error expected
		wantErr string // substring that must appear in the error
	}{
		// ── gh:// passthrough / validation ──────────────────────────────────
		{
			name:  "gh shorthand no ref",
			input: "gh://org/repo/my-skill",
			want:  "gh://org/repo/my-skill",
		},
		{
			name:  "gh shorthand with ref",
			input: "gh://org/repo/my-skill@main",
			want:  "gh://org/repo/my-skill@main",
		},
		{
			name:  "gh shorthand with sha ref",
			input: "gh://org/repo/my-skill@a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
			want:  "gh://org/repo/my-skill@a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
		},
		{
			name:  "gh shorthand with token",
			input: "gh://org/repo/my-skill?token=SKILLS_TOKEN",
			want:  "gh://org/repo/my-skill?token=SKILLS_TOKEN",
		},
		{
			name:  "gh shorthand with ref and token",
			input: "gh://org/repo/my-skill@v1.2.3?token=PARTNER_TOKEN",
			want:  "gh://org/repo/my-skill@v1.2.3?token=PARTNER_TOKEN",
		},
		{
			name:    "gh shorthand too few segments",
			input:   "gh://org/repo",
			wantErr: "expected gh://owner/repo/skill-name",
		},
		{
			name:  "gh shorthand explicit skills subpath canonicalized",
			input: "gh://org/repo/skills/my-skill",
			want:  "gh://org/repo/my-skill",
		},
		{
			name:  "gh shorthand explicit skills subpath with ref and token canonicalized",
			input: "gh://org/repo/skills/my-skill@main?token=SKILLS_TOKEN",
			want:  "gh://org/repo/my-skill@main?token=SKILLS_TOKEN",
		},
		{
			name:  "gh shorthand uppercase Skills subpath preserved",
			input: "gh://org/repo/Skills/my-skill@main",
			want:  "gh://org/repo/Skills/my-skill@main",
		},
		{
			name:  "gh shorthand nested skills subpath preserved",
			input: "gh://org/repo/skills/nested/my-skill@main",
			want:  "gh://org/repo/skills/nested/my-skill@main",
		},
		{
			name:  "gh shorthand dot-prefixed subpath with sha",
			input: "gh://org/repo/.claude/skills/triage@a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
			want:  "gh://org/repo/.claude/skills/triage@a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
		},
		{
			name:  "gh shorthand dot-prefixed subpath with slashed ref",
			input: "gh://org/repo/.claude/skills/triage@release/v1.2",
			want:  "gh://org/repo/.claude/skills/triage@release/v1.2",
		},
		{
			name:  "gh shorthand dot-prefixed subpath with ref and token",
			input: "gh://org/repo/.agents/skills/triage@v1.0.0?token=PARTNER_TOKEN",
			want:  "gh://org/repo/.agents/skills/triage@v1.0.0?token=PARTNER_TOKEN",
		},
		{
			name:  "gh shorthand deep multi-segment subpath",
			input: "gh://org/repo/a/b/c/my-skill@main",
			want:  "gh://org/repo/a/b/c/my-skill@main",
		},
		{
			name:    "gh shorthand double slash rejected",
			input:   "gh://org/repo//my-skill",
			wantErr: "empty path component",
		},
		{
			name:    "gh shorthand empty subpath segment rejected",
			input:   "gh://org/repo/.claude//skills/triage",
			wantErr: "empty path component",
		},
		{
			name:    "gh shorthand trailing slash rejected",
			input:   "gh://org/repo/.claude/skills/triage/",
			wantErr: "empty path component",
		},
		{
			name:    "gh shorthand dotdot in subpath rejected",
			input:   "gh://org/repo/.claude/../secret",
			wantErr: "invalid path segment",
		},
		{
			name:    "gh shorthand single dot in subpath rejected",
			input:   "gh://org/repo/./skills/triage",
			wantErr: "invalid path segment",
		},
		{
			name:    "gh shorthand backslash in subpath rejected",
			input:   "gh://org/repo/.claude\\skills/triage",
			wantErr: "invalid path segment",
		},
		{
			name:    "gh shorthand at-sign in path segment rejected",
			input:   "gh://org/repo/a@b/skills/triage@main",
			wantErr: "invalid path segment",
		},
		{
			name:    "gh shorthand multiple at-signs rejected",
			input:   "gh://org/repo/foo@bar@baz",
			wantErr: "invalid skill name",
		},
		{
			name:    "gh shorthand colon in path segment rejected",
			input:   "gh://org/repo/.claude:bad/skills/triage",
			wantErr: "invalid path segment",
		},
		{
			name:    "gh shorthand colon in skill name rejected",
			input:   "gh://org/repo/bad:skill",
			wantErr: "invalid skill name",
		},
		{
			name:    "gh shorthand leading space in segment rejected",
			input:   "gh://org/repo/ .claude/skills/triage",
			wantErr: "invalid path segment",
		},
		{
			name:    "gh shorthand trailing space in intermediate segment rejected",
			input:   "gh://org/repo/.claude /skills/triage",
			wantErr: "invalid path segment",
		},
		{
			name:    "gh shorthand segment exceeding 255 bytes rejected",
			input:   "gh://org/repo/" + strings.Repeat("a", 256),
			wantErr: "exceeds maximum length",
		},
		{
			name:    "gh shorthand path exceeding max depth rejected",
			input:   "gh://org/repo/" + strings.Repeat("a/", 16) + "skill",
			wantErr: "exceeds maximum depth",
		},
		{
			name:    "gh shorthand path exceeding 1024 bytes rejected",
			input:   "gh://org/repo/" + strings.Repeat(strings.Repeat("a", 200)+"/", 5) + strings.Repeat("b", 30),
			wantErr: "exceeds maximum length",
		},
		{
			name:    "gh shorthand null byte in subpath rejected",
			input:   "gh://org/repo/.claude/skills/triage\x00",
			wantErr: "invalid skill name",
		},
		{
			name:    "gh shorthand control char in subpath rejected",
			input:   "gh://org/repo/.claude\x1f/skills/triage",
			wantErr: "invalid path segment",
		},
		{
			name:    "gh shorthand colon in ref rejected",
			input:   "gh://org/repo/.claude/skills/triage@main:bad",
			wantErr: "invalid ref",
		},
		{
			name:    "gh shorthand fragment in ref rejected",
			input:   "gh://org/repo/.claude/skills/triage@main#frag",
			wantErr: "invalid ref",
		},
		{
			name:    "gh shorthand empty skill name",
			input:   "gh://org/repo/@main",
			wantErr: "empty path component",
		},
		{
			name:    "gh shorthand invalid owner chars",
			input:   "gh://org name/repo/skill",
			wantErr: "invalid owner",
		},
		{
			name:    "gh shorthand dot as owner rejected",
			input:   "gh://./repo/skill",
			wantErr: "invalid owner",
		},
		{
			name:    "gh shorthand dotdot as owner rejected",
			input:   "gh://../repo/skill",
			wantErr: "invalid owner",
		},
		{
			name:    "gh shorthand dot as repo rejected",
			input:   "gh://org/./skill",
			wantErr: "invalid repo",
		},
		{
			name:    "gh shorthand dotdot as repo rejected",
			input:   "gh://org/../skill",
			wantErr: "invalid repo",
		},
		{
			name:    "gh shorthand dotdot in skill",
			input:   "gh://org/repo/..evil",
			wantErr: "invalid skill name",
		},
		{
			name:    "gh shorthand bad token name",
			input:   "gh://org/repo/skill?token=lowercase",
			wantErr: "must match [A-Z][A-Z0-9_]*",
		},
		{
			name:    "gh shorthand empty token value",
			input:   "gh://org/repo/skill?token=",
			wantErr: "empty ?token= value",
		},
		{
			name:    "gh shorthand unsupported query param",
			input:   "gh://org/repo/skill?foo=bar",
			wantErr: "unsupported query parameter",
		},
		{
			name:    "gh shorthand empty ref after @",
			input:   "gh://org/repo/skill@",
			wantErr: "invalid ref",
		},
		{
			name:    "gh shorthand dot as ref rejected",
			input:   "gh://org/repo/skill@.",
			wantErr: "invalid ref",
		},
		{
			name:    "gh shorthand dotdot as ref rejected",
			input:   "gh://org/repo/skill@..",
			wantErr: "invalid ref",
		},
		{
			name:    "gh shorthand single-dot skill name rejected",
			input:   "gh://org/repo/.",
			wantErr: "invalid skill name",
		},

		// ── GitHub tree URL → gh:// shorthand ───────────────────────────────
		{
			name:  "github tree skills/skill-name",
			input: "https://github.com/scion-frontiers/scion-repo-contrib/tree/main/skills/harness-qa",
			want:  "gh://scion-frontiers/scion-repo-contrib/harness-qa@main",
		},
		{
			name:  "github tree with sha ref",
			input: "https://github.com/org/repo/tree/a1b2c3d/skills/my-skill",
			want:  "gh://org/repo/my-skill@a1b2c3d",
		},
		{
			name:  "github tree with token param",
			input: "https://github.com/org/repo/tree/main/skills/my-skill?token=SKILLS_TOKEN",
			want:  "gh://org/repo/my-skill@main?token=SKILLS_TOKEN",
		},
		{
			name:  "github tree http scheme normalized to https",
			input: "http://github.com/org/repo/tree/main/skills/my-skill",
			want:  "gh://org/repo/my-skill@main",
		},

		// ── GitHub tree URL, non-standard path → full URL kept ───────────────
		{
			name:  "github tree non-skills prefix kept as full url",
			input: "https://github.com/org/repo/tree/main/contrib/deep/my-skill",
			want:  "https://github.com/org/repo/tree/main/contrib/deep/my-skill",
		},
		{
			name:  "github tree single-segment non-skills path kept",
			input: "https://github.com/org/repo/tree/main/my-skill",
			want:  "https://github.com/org/repo/tree/main/my-skill",
		},

		// ── GitHub blob URL → strip filename → apply tree rules ─────────────
		{
			name:  "github blob skills SKILL.md",
			input: "https://github.com/org/repo/blob/main/skills/my-skill/SKILL.md",
			want:  "gh://org/repo/my-skill@main",
		},
		{
			name:  "github blob skills README.md",
			input: "https://github.com/org/repo/blob/main/skills/my-skill/README.md",
			want:  "gh://org/repo/my-skill@main",
		},
		{
			name:  "github blob skills Makefile (no extension — still strips)",
			input: "https://github.com/org/repo/blob/main/skills/my-skill/Makefile",
			want:  "gh://org/repo/my-skill@main",
		},
		{
			name:  "github blob non-standard path kept as tree url",
			input: "https://github.com/org/repo/blob/main/contrib/my-skill/SKILL.md",
			want:  "https://github.com/org/repo/tree/main/contrib/my-skill",
		},
		{
			name:    "github blob root-level file (no parent dir)",
			input:   "https://github.com/org/repo/blob/main/SKILL.md",
			wantErr: "cannot determine skill directory",
		},

		// ── GitHub URL error cases ───────────────────────────────────────────
		{
			name:    "github bare repo URL",
			input:   "https://github.com/org/repo",
			wantErr: "expected https://github.com/owner/repo/tree/ref/path",
		},
		{
			name:    "github repo with ref but no skill path",
			input:   "https://github.com/org/repo/tree/main",
			wantErr: "missing skill path",
		},
		{
			name:    "github unsupported path segment",
			input:   "https://github.com/org/repo/issues/123",
			wantErr: "expected /tree/ or /blob/",
		},
		{
			name:    "github pull request URL",
			input:   "https://github.com/org/repo/pull/42",
			wantErr: "expected /tree/ or /blob/",
		},
		{
			name:    "github dotdot path traversal",
			input:   "https://github.com/org/repo/tree/main/skills/../secret",
			wantErr: "must not contain '..'",
		},
		{
			name:    "github dot as owner rejected",
			input:   "https://github.com/./repo/tree/main/skills/my-skill",
			wantErr: "invalid owner",
		},
		{
			name:    "github dotdot as owner rejected",
			input:   "https://github.com/../repo/tree/main/skills/my-skill",
			wantErr: "invalid owner",
		},
		{
			name:    "github dot as repo rejected",
			input:   "https://github.com/org/./tree/main/skills/my-skill",
			wantErr: "invalid repo",
		},
		{
			name:    "github dotdot as repo rejected",
			input:   "https://github.com/org/../tree/main/skills/my-skill",
			wantErr: "invalid repo",
		},
		{
			name:    "github dot as ref rejected",
			input:   "https://github.com/org/repo/tree/./skills/my-skill",
			wantErr: "invalid ref",
		},
		{
			name:    "github dotdot as ref rejected",
			input:   "https://github.com/org/repo/tree/../skills/my-skill",
			wantErr: "invalid ref",
		},

		// ── scion:// rejected ────────────────────────────────────────────────
		{
			name:    "scion scheme rejected",
			input:   "scion://my-skill",
			wantErr: "scion:// is not a supported scheme",
		},
		{
			name:    "scion scheme with path rejected",
			input:   "scion://core/my-skill",
			wantErr: "scion:// is not a supported scheme",
		},

		// ── skill:// passthrough ─────────────────────────────────────────────
		{
			name:  "skill with registry and scope",
			input: "skill://scion/global/my-skill",
			want:  "skill://scion/global/my-skill",
		},
		{
			name:  "skill global alias form",
			input: "skill://global/my-skill",
			want:  "skill://global/my-skill",
		},
		{
			name:  "skill alias form",
			input: "skill://project/my-skill",
			want:  "skill://project/my-skill",
		},
		{
			name:  "skill:// with only one segment accepted as skill name (AC #5)",
			input: "skill://my-skill",
			want:  "skill://my-skill",
		},

		// ── bare name passthrough ────────────────────────────────────────────
		{
			name:  "bare skill name",
			input: "my-skill",
			want:  "my-skill",
		},
		{
			name:  "bare skill name with digits",
			input: "security-audit-v2",
			want:  "security-audit-v2",
		},
		{
			name:    "bare name with uppercase rejected",
			input:   "MySkill",
			wantErr: "kebab-case",
		},

		// ── unknown schemes ──────────────────────────────────────────────────
		{
			name:    "gcp-skill scheme rejected",
			input:   "gcp-skill://something",
			wantErr: "unsupported scheme",
		},
		{
			name:    "ftp scheme rejected",
			input:   "ftp://example.com/something",
			wantErr: "unsupported scheme",
		},

		// ── whitespace trimming ──────────────────────────────────────────────
		{
			name:  "leading/trailing whitespace trimmed",
			input: "  gh://org/repo/skill@main  ",
			want:  "gh://org/repo/skill@main",
		},
		{
			name:    "empty string",
			input:   "",
			wantErr: "must not be empty",
		},
		{
			name:    "whitespace only",
			input:   "   ",
			wantErr: "must not be empty",
		},

		// ── idempotency ──────────────────────────────────────────────────────
		{
			name:  "canonical gh:// is idempotent",
			input: "gh://org/repo/skill@main",
			want:  "gh://org/repo/skill@main",
		},
		{
			name:  "canonical skill:// is idempotent",
			input: "skill://scion/global/my-skill",
			want:  "skill://scion/global/my-skill",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeSkillURI(tt.input)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("NormalizeSkillURI(%q) = %q, want error containing %q", tt.input, got, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("NormalizeSkillURI(%q) error = %q, want it to contain %q", tt.input, err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeSkillURI(%q) unexpected error: %v", tt.input, err)
			}
			if got != tt.want {
				t.Errorf("NormalizeSkillURI(%q) = %q, want %q", tt.input, got, tt.want)
			}

			// Idempotency check: normalizing the output again must produce the same result.
			got2, err2 := NormalizeSkillURI(got)
			if err2 != nil {
				t.Errorf("NormalizeSkillURI(output=%q) round-trip error: %v", got, err2)
			} else if got2 != got {
				t.Errorf("NormalizeSkillURI is not idempotent: NormalizeSkillURI(%q) = %q, then NormalizeSkillURI(%q) = %q", tt.input, got, got, got2)
			}
		})
	}
}

// The unsupported-scheme error quotes the text before "://" only when it
// is a scheme name. The whole error text is pinned. Every value is made up.
func TestNormalizeSkillURI_UnsupportedSchemeText(t *testing.T) {
	const supported = "supported inputs: gh://owner/repo/skill, skill://name, or a GitHub URL (https://github.com/...)"
	for _, tc := range []struct{ in, want, secret string }{
		{"ftp://example.com/something", `unsupported scheme "ftp"; ` + supported, ""},
		{"git+ssh://example.com/x", `unsupported scheme "git+ssh"; ` + supported, ""},
		{"x?token=Rw5nYp2c://y", "unsupported scheme; " + supported, "Rw5nYp2c"},
		{"alice:Vb8kTq3m@host://y", "unsupported scheme; " + supported, "Vb8kTq3m"},
		{"x#Rw5nYp2c://y", "unsupported scheme; " + supported, "Rw5nYp2c"},
	} {
		got, err := NormalizeSkillURI(tc.in)
		if err == nil {
			t.Errorf("NormalizeSkillURI(%q) = %q, want an error", tc.in, got)
			continue
		}
		if err.Error() != tc.want {
			t.Errorf("NormalizeSkillURI(%q) error = %q, want %q", tc.in, err.Error(), tc.want)
		}
		for i := 0; i+4 <= len(tc.secret); i++ {
			if strings.Contains(err.Error(), tc.secret[i:i+4]) {
				t.Errorf("NormalizeSkillURI(%q) error = %q shows %q", tc.in, err.Error(), tc.secret[i:i+4])
			}
		}
	}
}

func TestNormalizeSkillURI_RejectsEncodedDelimitersInSCMPaths(t *testing.T) {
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
			name:   "gitlab_encoded_question_and_equals",
			input:  "https://gitlab.com/g/p/-/tree/main/catalog/b%3Ftoken%3DGL_PROD",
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
			got, err := NormalizeSkillURIWithMultiProvider(tc.input, true)
			if err == nil {
				t.Fatalf("NormalizeSkillURIWithMultiProvider(%q, true) = %q, want error", tc.input, got)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("error %q must not echo input fragment %q", err.Error(), bad)
				}
			}
		})
	}
}

func TestNormalizeAgentSkillURI(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		multiProvider bool
		want          string
		wantErr       string
	}{
		{
			name:  "gcp-skill valid without version",
			input: "gcp-skill://team-skills/code-review",
			want:  "gcp-skill://team-skills/code-review",
		},
		{
			name:  "gcp-skill valid with version and whitespace",
			input: "  gcp-skill://team_1/my.skill-2@v1.0  ",
			want:  "gcp-skill://team_1/my.skill-2@v1.0",
		},
		{
			name:  "gcp-skill uppercase scheme normalized",
			input: "GCP-SKILL://team/my-skill",
			want:  "gcp-skill://team/my-skill",
		},
		{
			name:    "gcp-skill missing skill ID",
			input:   "gcp-skill://team",
			wantErr: "expected gcp-skill://alias/SKILL_ID",
		},
		{
			name:    "gcp-skill empty version after @",
			input:   "gcp-skill://team/skill@",
			wantErr: "empty version after @",
		},
		{
			name:    "gcp-skill extra slash in skill ID",
			input:   "gcp-skill://team/a/b",
			wantErr: "must not contain slashes",
		},
		{
			name:    "gcp-skill invalid alias leading dash",
			input:   "gcp-skill://-team/skill",
			wantErr: "invalid alias",
		},
		{
			name:    "gcp-skill invalid skill ID leading dot",
			input:   "gcp-skill://team/.skill",
			wantErr: "invalid skill ID",
		},
		{
			name:  "gh shorthand normalized",
			input: "gh://owner/repo/skills/my-skill@main",
			want:  "gh://owner/repo/my-skill@main",
		},
		{
			name:  "github web URL normalized",
			input: "https://github.com/owner/repo/tree/main/skills/my-skill",
			want:  "gh://owner/repo/my-skill@main",
		},
		{
			name:  "skill URI accepted",
			input: "skill://scion/global/my-skill@^1.0",
			want:  "skill://scion/global/my-skill@^1.0",
		},
		{
			name:  "bare kebab-case name accepted",
			input: "my-skill",
			want:  "my-skill",
		},
		{
			name:          "gitlab accepted when multiProvider enabled",
			input:         "gl://group/project/my-skill@main",
			multiProvider: true,
			want:          "gl://group/project/my-skill@main",
		},
		{
			name:          "gitlab rejected when multiProvider disabled",
			input:         "gl://group/project/my-skill@main",
			multiProvider: false,
			wantErr:       "unsupported scheme",
		},
		{
			name:    "file scheme rejected",
			input:   "file:///tmp/my-skill",
			wantErr: "unsupported scheme",
		},
		{
			name:    "arbitrary https URL rejected",
			input:   "https://example.com/skill",
			wantErr: "unsupported scheme",
		},
		{
			name:    "scion scheme rejected",
			input:   "scion://foo",
			wantErr: "scion:// is not a supported scheme",
		},
		{
			name:    "empty string rejected",
			input:   "   ",
			wantErr: "must not be empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeAgentSkillURI(tt.input, tt.multiProvider)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("NormalizeAgentSkillURI(%q, %v) = %q, want error containing %q", tt.input, tt.multiProvider, got, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("NormalizeAgentSkillURI(%q, %v) error = %q, want it to contain %q", tt.input, tt.multiProvider, err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeAgentSkillURI(%q, %v) unexpected error: %v", tt.input, tt.multiProvider, err)
			}
			if got != tt.want {
				t.Errorf("NormalizeAgentSkillURI(%q, %v) = %q, want %q", tt.input, tt.multiProvider, got, tt.want)
			}
		})
	}
}

func TestDedupeSkillReferences(t *testing.T) {
	t.Run("empty and single slices returned unchanged", func(t *testing.T) {
		if got := DedupeSkillReferences(nil); got != nil {
			t.Fatalf("expected nil, got %v", got)
		}
		single := []SkillReference{{URI: "my-skill"}}
		if got := DedupeSkillReferences(single); len(got) != 1 || got[0].URI != "my-skill" {
			t.Fatalf("unexpected single result: %+v", got)
		}
	})

	t.Run("same base URI keeps last version and preserves relative order", func(t *testing.T) {
		in := []SkillReference{
			{URI: "gh://org/repo/alpha@v1", Scope: "template"},
			{URI: "skill://scion/global/beta@1.0", Scope: "template"},
			{URI: "gh://org/repo/alpha@v2", Optional: true, Scope: "template"},
		}
		got := DedupeSkillReferences(in)
		if len(got) != 2 {
			t.Fatalf("expected 2 entries, got %d: %+v", len(got), got)
		}
		if got[0].URI != "skill://scion/global/beta@1.0" {
			t.Errorf("got[0] = %+v, want beta", got[0])
		}
		if got[1].URI != "gh://org/repo/alpha@v2" || !got[1].Optional {
			t.Errorf("got[1] = %+v, want alpha@v2 optional", got[1])
		}
	})

	t.Run("same base URI with different As kept separate", func(t *testing.T) {
		in := []SkillReference{
			{URI: "gh://org/repo/alpha@v1", As: "alpha-one"},
			{URI: "gh://org/repo/alpha@v2", As: "alpha-two"},
		}
		got := DedupeSkillReferences(in)
		if len(got) != 2 {
			t.Fatalf("expected 2 entries, got %d: %+v", len(got), got)
		}
	})
}
