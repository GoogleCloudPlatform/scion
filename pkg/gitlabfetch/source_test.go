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

package gitlabfetch_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

func TestParseWebURL_Valid(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"

	cases := []struct {
		name          string
		raw           string
		wantCanonical string
		wantRef       string
		wantPath      string
		wantAmbiguous []string
	}{
		{
			name:          "root two-segment repo",
			raw:           "https://gitlab.com/acme/templates",
			wantCanonical: "gitlab.com/acme/templates",
		},
		{
			name:          "nested group with .git suffix and port 443",
			raw:           "https://gitlab.com:443/grp/sub/deep/repo.git",
			wantCanonical: "gitlab.com/grp/sub/deep/repo",
		},
		{
			name:          "tree single ref",
			raw:           "https://gitlab.com/grp/sub/repo/-/tree/main",
			wantCanonical: "gitlab.com/grp/sub/repo",
			wantRef:       "main",
		},
		{
			name:          "tree ref and subpath ambiguous",
			raw:           "https://gitlab.com/grp/sub/repo/-/tree/feature/x/tmpl/app",
			wantCanonical: "gitlab.com/grp/sub/repo",
			wantRef:       "feature",
			wantPath:      "x/tmpl/app",
			wantAmbiguous: []string{"feature", "x", "tmpl", "app"},
		},
		{
			name:          "tree full 40-hex sha not ambiguous",
			raw:           "https://gitlab.com/grp/sub/repo/-/tree/" + sha + "/tmpl/app",
			wantCanonical: "gitlab.com/grp/sub/repo",
			wantRef:       sha,
			wantPath:      "tmpl/app",
		},
		{
			name:          "blob url with nested group and .git",
			raw:           "https://gitlab.com/grp/sub/repo.git/-/blob/main/skills/lint/SKILL.md",
			wantCanonical: "gitlab.com/grp/sub/repo",
			wantRef:       "main",
			wantPath:      "skills/lint/SKILL.md",
			wantAmbiguous: []string{"main", "skills", "lint", "SKILL.md"},
		},
		{
			name:          "blob url with full sha not ambiguous",
			raw:           "https://gitlab.com/grp/repo/-/blob/" + sha + "/README.md",
			wantCanonical: "gitlab.com/grp/repo",
			wantRef:       sha,
			wantPath:      "README.md",
		},
		{
			name:          "tree url with ref_type=heads canonicalized away",
			raw:           "https://gitlab.com/grp/sub/repo/-/tree/main/tmpl?ref_type=heads",
			wantCanonical: "gitlab.com/grp/sub/repo",
			wantRef:       "main",
			wantPath:      "tmpl",
			wantAmbiguous: []string{"main", "tmpl"},
		},
		{
			name:          "tree url with ref_type=tags canonicalized away",
			raw:           "https://gitlab.com/grp/repo/-/tree/v1.2.3/skills?ref_type=tags",
			wantCanonical: "gitlab.com/grp/repo",
			wantRef:       "v1.2.3",
			wantPath:      "skills",
			wantAmbiguous: []string{"v1.2.3", "skills"},
		},
		{
			name:          "blob url with ref_type=heads canonicalized away",
			raw:           "https://gitlab.com/grp/repo/-/blob/main/README.md?ref_type=heads",
			wantCanonical: "gitlab.com/grp/repo",
			wantRef:       "main",
			wantPath:      "README.md",
			wantAmbiguous: []string{"main", "README.md"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, err := gitlabfetch.ParseWebURL(tc.raw)
			if err != nil {
				t.Fatalf("ParseWebURL(%q) unexpected error: %v", tc.raw, err)
			}
			if src.Repo.Provider != scm.GitLab {
				t.Errorf("Provider = %q, want gitlab", src.Repo.Provider)
			}
			if src.Repo.Canonical() != tc.wantCanonical {
				t.Errorf("Canonical = %q, want %q", src.Repo.Canonical(), tc.wantCanonical)
			}
			if src.Ref != tc.wantRef {
				t.Errorf("Ref = %q, want %q", src.Ref, tc.wantRef)
			}
			if src.Path != tc.wantPath {
				t.Errorf("Path = %q, want %q", src.Path, tc.wantPath)
			}
			if !slices.Equal(src.RefAmbiguous, tc.wantAmbiguous) {
				t.Errorf("RefAmbiguous = %v, want %v", src.RefAmbiguous, tc.wantAmbiguous)
			}
		})
	}
}

func TestParseWebURL_InvalidAndNoLeak(t *testing.T) {
	const secret = "glpat-super-secret-leak-check"
	const secretQuery = "private_token=glpat-query-secret"

	cases := []struct {
		name string
		raw  string
	}{
		{"http scheme", "http://gitlab.com/grp/repo"},
		{"ssh scheme", "ssh://gitlab.com/grp/repo"},
		{"userinfo with secret", "https://oauth2:" + secret + "@gitlab.com/grp/repo"},
		{"non-443 port", "https://gitlab.com:8443/grp/repo"},
		{"wrong host", "https://github.com/grp/repo"},
		{"query string with secret", "https://gitlab.com/grp/repo?" + secretQuery},
		{"ref_type with extra key", "https://gitlab.com/grp/repo/-/tree/main/tmpl?ref_type=heads&x=1"},
		{"duplicate ref_type keys", "https://gitlab.com/grp/repo/-/tree/main/tmpl?ref_type=heads&ref_type=tags"},
		{"ref_type invalid value", "https://gitlab.com/grp/repo/-/tree/main/tmpl?ref_type=commits"},
		{"ref_type empty value", "https://gitlab.com/grp/repo/-/tree/main/tmpl?ref_type="},
		{"trailing question mark", "https://gitlab.com/grp/repo/-/tree/main/tmpl?"},
		{"ref_type with fragment", "https://gitlab.com/grp/repo/-/tree/main/tmpl?ref_type=heads#L10"},
		{"fragment", "https://gitlab.com/grp/repo#L10"},
		{"single segment", "https://gitlab.com/grp"},
		{"empty path", "https://gitlab.com/"},
		{"unsupported dash action", "https://gitlab.com/grp/repo/-/issues/1"},
		{"tree missing ref", "https://gitlab.com/grp/repo/-/tree"},
		{"blob missing path", "https://gitlab.com/grp/repo/-/blob/main"},
		{"dotdot in path", "https://gitlab.com/grp/repo/-/tree/main/../etc"},
		{"backslash in path", "https://gitlab.com/grp/repo/-/tree/main/a\\b"},
		{"double slash", "https://gitlab.com/grp//repo"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := gitlabfetch.ParseWebURL(tc.raw)
			if err == nil {
				t.Fatalf("ParseWebURL(%q) = nil, want error", tc.raw)
			}
			var se *scmfetch.Error
			if !errors.As(err, &se) || se.Kind != scmfetch.KindInvalidSource {
				t.Fatalf("err = %v, want KindInvalidSource", err)
			}
			msg := err.Error()
			if strings.Contains(msg, secret) || strings.Contains(msg, secretQuery) || strings.Contains(msg, "gitlab.com/") {
				t.Errorf("error message leaked sensitive/raw URL content: %q", msg)
			}
		})
	}
}
