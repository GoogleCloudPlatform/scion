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

func TestNormalizeSkillURI_MultiProvider(t *testing.T) {
	const sha = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"

	tests := []struct {
		name    string
		input   string
		want    string
		wantErr string
	}{
		// ── GitLab shorthand ────────────────────────────────────────────────
		{
			name:  "gl depth 2 no ref",
			input: "gl://group/project/my-skill",
			want:  "gl://group/project/my-skill",
		},
		{
			name:  "gl depth 2 with explicit double slash canonicalizes",
			input: "gl://group/project//my-skill",
			want:  "gl://group/project/my-skill",
		},
		{
			name:  "gl depth 2 with ref and token",
			input: "gl://group/project/my-skill@v1.0?token=GL_CUSTOM",
			want:  "gl://group/project/my-skill@v1.0?token=GL_CUSTOM",
		},
		{
			name:  "gl nested depth 3 with double slash",
			input: "gl://a/b/c//my-skill@v1",
			want:  "gl://a/b/c//my-skill@v1",
		},
		{
			name:  "gl nested depth 4 with double slash and token",
			input: "gl://org/div/team/repo//my-skill@" + sha + "?token=GL_TEAM",
			want:  "gl://org/div/team/repo//my-skill@" + sha + "?token=GL_TEAM",
		},
		{
			name:  "gl nested with slashed branch ref",
			input: "gl://a/b/c//my-skill@release/v1",
			want:  "gl://a/b/c//my-skill@release/v1",
		},
		{
			name:  "gl spaced and non-ASCII skill name",
			input: "gl://group/project/café skill@main",
			want:  "gl://group/project/café skill@main",
		},
		{
			name:    "gl nested >3 segments without double slash rejected with fixed hint",
			input:   "gl://a/b/c/d",
			wantErr: "nested GitLab groups need '//' before the skill name",
		},
		{
			name:    "gl nested >3 segments with ref without double slash rejected with fixed hint",
			input:   "gl://a/b/c/skill@v1",
			wantErr: "nested GitLab groups need '//' before the skill name",
		},
		{
			name:    "gl too few segments",
			input:   "gl://group/project",
			wantErr: "expected gl://group/project/skill",
		},
		{
			name:    "gl single repo segment before double slash",
			input:   "gl://group//skill",
			wantErr: "expected at least group/project before '//'",
		},
		{
			name:    "gl multiple double slashes",
			input:   "gl://a/b//c//skill",
			wantErr: "multiple '//' delimiters",
		},
		{
			name:    "gl multi-segment skill after double slash",
			input:   "gl://a/b/c//sub/skill",
			wantErr: "single segment",
		},
		{
			name:    "gl invalid repo segment",
			input:   "gl://a/../c//skill",
			wantErr: "invalid repository segment",
		},
		{
			name:    "gl empty ref",
			input:   "gl://a/b/skill@",
			wantErr: "invalid ref",
		},
		{
			name:    "gl fragment rejected",
			input:   "gl://a/b/skill#frag",
			wantErr: "fragments are not supported",
		},
		{
			name:    "gl bad token secret name",
			input:   "gl://a/b/skill?token=glpat-secret",
			wantErr: "must match [A-Z][A-Z0-9_]*",
		},

		// ── GitLab web URLs ─────────────────────────────────────────────────
		{
			name:  "gitlab web URL depth 2 skills/ canonicalizes to gl://",
			input: "https://gitlab.com/group/project/-/tree/main/skills/my-skill",
			want:  "gl://group/project/my-skill@main",
		},
		{
			name:  "gitlab web URL nested skills/ canonicalizes to gl:// with //",
			input: "https://gitlab.com/group/sub/project/-/tree/v2/skills/my-skill?token=GL_TOK",
			want:  "gl://group/sub/project//my-skill@v2?token=GL_TOK",
		},
		{
			name:  "gitlab web URL with ref_type=heads stripped",
			input: "https://gitlab.com/group/project/-/tree/main/skills/my-skill?ref_type=heads",
			want:  "gl://group/project/my-skill@main",
		},
		{
			name:  "gitlab web URL blob strips filename and canonicalizes",
			input: "https://gitlab.com/group/sub/project/-/blob/main/skills/my-skill/SKILL.md",
			want:  "gl://group/sub/project//my-skill@main",
		},
		{
			name:  "gitlab web URL custom path kept as canonical https",
			input: "https://GitLab.com/group/sub/project/-/tree/main/custom/dir/my-skill?token=GL_TOK",
			want:  "https://gitlab.com/group/sub/project/-/tree/main/custom/dir/my-skill?token=GL_TOK",
		},
		{
			name:  "gitlab web URL spaced and non-ASCII skill",
			input: "https://gitlab.com/group/project/-/tree/main/skills/café skill",
			want:  "gl://group/project/café skill@main",
		},
		{
			name:    "gitlab bare repo URL rejected",
			input:   "https://gitlab.com/group/project",
			wantErr: "invalid GitLab URL",
		},
		{
			name:    "gitlab URL with userinfo rejected",
			input:   "https://oauth2:secret@gitlab.com/group/project/-/tree/main/skills/my-skill",
			wantErr: "username or password",
		},

		// ── Azure DevOps shorthand ──────────────────────────────────────────
		{
			name:  "ado depth 3 no ref",
			input: "ado://org/proj/repo/my-skill",
			want:  "ado://org/proj/repo/my-skill",
		},
		{
			name:  "ado depth 3 with explicit double slash canonicalizes",
			input: "ado://org/proj/repo//my-skill@main?token=ADO_TOK",
			want:  "ado://org/proj/repo/my-skill@main?token=ADO_TOK",
		},
		{
			name:    "ado too few segments",
			input:   "ado://org/proj/my-skill",
			wantErr: "expected ado://org/project/repo/skill",
		},
		{
			name:    "ado too many segments",
			input:   "ado://org/proj/repo/extra/my-skill",
			wantErr: "expected ado://org/project/repo/skill",
		},

		// ── Azure DevOps web URLs ───────────────────────────────────────────
		{
			name:  "ado web URL skills/ with GB branch canonicalizes to ado://",
			input: "https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&version=GBmain",
			want:  "ado://org/proj/repo/my-skill@main",
		},
		{
			name:  "ado web URL skills/ without version canonicalizes to ado:// without ref",
			input: "https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&token=ADO_TOK",
			want:  "ado://org/proj/repo/my-skill?token=ADO_TOK",
		},
		{
			name:  "ado web URL skills/ with GT tag and GC sha",
			input: "https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&version=GTv1.2.3",
			want:  "ado://org/proj/repo/my-skill@v1.2.3",
		},
		{
			name:  "ado web URL legacy visualstudio.com canonicalizes to ado://",
			input: "https://myorg.visualstudio.com/DefaultCollection/myproj/_git/myrepo?path=/skills/my-skill&version=GC" + sha,
			want:  "ado://myorg/myproj/myrepo/my-skill@" + sha,
		},
		{
			name:  "ado web URL custom path kept as canonical https",
			input: "https://dev.azure.com/org/proj/_git/repo?path=/custom/dir/my%20skill&version=GBmain&token=ADO_TOK",
			want:  "https://dev.azure.com/org/proj/_git/repo?path=/custom/dir/my%20skill&version=GBmain&token=ADO_TOK",
		},
		{
			name:  "ado web URL spaced and non-ASCII skill in skills/ canonicalizes to ado://",
			input: "https://dev.azure.com/org/proj/_git/repo?path=%2Fskills%2Fcaf%C3%A9+skill&version=GBmain",
			want:  "ado://org/proj/repo/café skill@main",
		},
		{
			name:    "ado web URL missing path rejected",
			input:   "https://dev.azure.com/org/proj/_git/repo?version=GBmain",
			wantErr: "missing required path",
		},
		{
			name:    "ado web URL bad version rejected",
			input:   "https://dev.azure.com/org/proj/_git/repo?path=/skills/a&version=GXmain",
			wantErr: "invalid version",
		},

		// ── Bitbucket shorthand ─────────────────────────────────────────────
		{
			name:  "bb depth 2 no ref",
			input: "bb://ws/repo/my-skill",
			want:  "bb://ws/repo/my-skill",
		},
		{
			name:  "bb depth 2 with explicit double slash canonicalizes",
			input: "bb://ws/repo//my-skill@main?token=BB_TOK",
			want:  "bb://ws/repo/my-skill@main?token=BB_TOK",
		},
		{
			name:    "bb too few segments",
			input:   "bb://ws/my-skill",
			wantErr: "expected bb://workspace/repo/skill",
		},
		{
			name:    "bb too many segments",
			input:   "bb://ws/repo/extra/my-skill",
			wantErr: "expected bb://workspace/repo/skill",
		},

		// ── Bitbucket web URLs ──────────────────────────────────────────────
		{
			name:  "bitbucket web URL skills/ canonicalizes to bb://",
			input: "https://bitbucket.org/ws/repo/src/main/skills/my-skill?token=BB_TOK",
			want:  "bb://ws/repo/my-skill@main?token=BB_TOK",
		},
		{
			name:  "bitbucket web URL custom path kept as canonical https",
			input: "https://Bitbucket.org/ws/repo/src/main/custom/my-skill",
			want:  "https://bitbucket.org/ws/repo/src/main/custom/my-skill",
		},
		{
			name:  "bitbucket web URL spaced and non-ASCII skill",
			input: "https://bitbucket.org/ws/repo/src/main/skills/café skill",
			want:  "bb://ws/repo/café skill@main",
		},
		{
			name:    "bitbucket bare repo URL rejected",
			input:   "https://bitbucket.org/ws/repo",
			wantErr: "invalid Bitbucket URL",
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
					t.Errorf("NormalizeSkillURI(%q) error = %q, want substring %q", tt.input, err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeSkillURI(%q) unexpected error: %v", tt.input, err)
			}
			if got != tt.want {
				t.Errorf("NormalizeSkillURI(%q) = %q, want %q", tt.input, got, tt.want)
			}

			// Idempotency check.
			got2, err2 := NormalizeSkillURI(got)
			if err2 != nil {
				t.Errorf("NormalizeSkillURI(output=%q) round-trip error: %v", got, err2)
			} else if got2 != got {
				t.Errorf("NormalizeSkillURI not idempotent: %q -> %q -> %q", tt.input, got, got2)
			}
		})
	}
}

func TestNormalizeSkillURI_MultiProviderErrorsNeverEchoQueryOrUserinfo(t *testing.T) {
	const secret = "s3cr3tVal99"
	inputs := []string{
		"gl://a/b/skill?token=" + secret,
		"gl://a/b/skill?" + secret + "=1",
		"ado://o/p/r/skill?token=" + secret,
		"bb://w/r/skill?token=" + secret,
		"https://oauth2:" + secret + "@gitlab.com/a/b/-/tree/main/skills/s",
		"https://gitlab.com/a/b/-/tree/main/skills/s?" + secret + "=1",
		"https://dev.azure.com/o/p/_git/r?path=/skills/s&" + secret + "=1",
		"https://dev.azure.com/o/p/_git/r?path=/skills/s&token=" + secret,
		"https://bitbucket.org/w/r/src/main/skills/s?token=" + secret,
	}
	for _, in := range inputs {
		_, err := NormalizeSkillURI(in)
		if err == nil {
			t.Errorf("NormalizeSkillURI(%q) succeeded, want error", in)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("NormalizeSkillURI(%q) error echoed secret: %q", in, err.Error())
		}
	}
}

func TestNormalizeSkillURI_ADQueryEscapingRoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "plus_sign",
			input: "https://dev.azure.com/org/proj/_git/repo?path=/custom/c%2B%2B&version=GBmain",
			want:  "https://dev.azure.com/org/proj/_git/repo?path=/custom/c%2B%2B&version=GBmain",
		},
		{
			name:  "ampersand",
			input: "https://dev.azure.com/org/proj/_git/repo?path=/custom/a%26b&version=GBmain",
			want:  "https://dev.azure.com/org/proj/_git/repo?path=/custom/a%26b&version=GBmain",
		},
		{
			name:  "equals_sign",
			input: "https://dev.azure.com/org/proj/_git/repo?path=/custom/k%3Dv&version=GBmain",
			want:  "https://dev.azure.com/org/proj/_git/repo?path=/custom/k%3Dv&version=GBmain",
		},
		{
			name:  "percent_sign",
			input: "https://dev.azure.com/org/proj/_git/repo?path=/custom/100%25&version=GBmain",
			want:  "https://dev.azure.com/org/proj/_git/repo?path=/custom/100%25&version=GBmain",
		},
		{
			name:  "hash_sign",
			input: "https://dev.azure.com/org/proj/_git/repo?path=/custom/c%23&version=GBmain",
			want:  "https://dev.azure.com/org/proj/_git/repo?path=/custom/c%23&version=GBmain",
		},
		{
			name:  "space_and_non_ascii",
			input: "https://dev.azure.com/org/proj/_git/repo?path=/custom/caf%C3%A9%20c%2B%2B%20%26%20co&version=GBmain&token=ADO_TOK",
			want:  "https://dev.azure.com/org/proj/_git/repo?path=/custom/caf%C3%A9%20c%2B%2B%20%26%20co&version=GBmain&token=ADO_TOK",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeSkillURI(tc.input)
			if err != nil {
				t.Fatalf("NormalizeSkillURI(%q) error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Errorf("NormalizeSkillURI(%q) = %q, want %q", tc.input, got, tc.want)
			}
			got2, err2 := NormalizeSkillURI(got)
			if err2 != nil {
				t.Fatalf("NormalizeSkillURI(output=%q) round-trip error: %v", got, err2)
			}
			if got2 != got {
				t.Errorf("NormalizeSkillURI not idempotent: %q -> %q -> %q", tc.input, got, got2)
			}
		})
	}
}

func TestNormalizeSkillURIWithMultiProvider_DisabledMatchesBaseErrors(t *testing.T) {
	tests := []struct {
		input   string
		wantErr string
	}{
		{"gl://g/p/s", `unsupported scheme "gl"; ` + supportedSkillInputs},
		{"gl://a/b/c//s", `unsupported scheme "gl"; ` + supportedSkillInputs},
		{"ado://o/p/r/s", `unsupported scheme "ado"; ` + supportedSkillInputs},
		{"bb://w/r/s", `unsupported scheme "bb"; ` + supportedSkillInputs},
		{"https://gitlab.com/g/p/-/tree/main/skills/s", `unsupported scheme "https"; ` + supportedSkillInputs},
		{"https://dev.azure.com/o/p/_git/r?path=/skills/s", `unsupported scheme "https"; ` + supportedSkillInputs},
		{"https://bitbucket.org/w/r/src/main/skills/s", `unsupported scheme "https"; ` + supportedSkillInputs},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got, err := NormalizeSkillURIWithMultiProvider(tc.input, false)
			if err == nil {
				t.Fatalf("NormalizeSkillURIWithMultiProvider(%q, false) = %q, want error", tc.input, got)
			}
			if err.Error() != tc.wantErr {
				t.Errorf("error = %q, want %q", err.Error(), tc.wantErr)
			}
		})
	}
}
