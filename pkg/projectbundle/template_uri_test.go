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

package projectbundle

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTemplateEntry_EffectivePath(t *testing.T) {
	local := TemplateEntry{Slug: "dev", Path: "templates/dev"}
	if got := local.EffectivePath(); got != "templates/dev" {
		t.Fatalf("local EffectivePath() = %q, want %q", got, "templates/dev")
	}

	uriOnly := TemplateEntry{Slug: "reviewer", URI: "gh://acme/shared/templates/reviewer@v1"}
	if got := uriOnly.EffectivePath(); got != "templates/reviewer" {
		t.Fatalf("uriOnly EffectivePath() = %q, want %q", got, "templates/reviewer")
	}

	renamed := TemplateEntry{Slug: "reviewer-2", Path: "templates/reviewer", URI: "gh://acme/shared/templates/reviewer@v1"}
	if got := renamed.EffectivePath(); got != "templates/reviewer" {
		t.Fatalf("renamed EffectivePath() = %q, want %q", got, "templates/reviewer")
	}
}

func TestParseTemplateURI_Valid(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		name         string
		raw          string
		wantOwner    string
		wantRepo     string
		wantRef      string
		wantPath     string
		wantAmb      []string
		wantNorm     string
		wantDedupKey string
	}{
		{
			name:         "gh single-segment literal path (no skills shorthand)",
			raw:          "gh://acme/shared/reviewer",
			wantOwner:    "acme",
			wantRepo:     "shared",
			wantRef:      "",
			wantPath:     "reviewer",
			wantNorm:     "gh://acme/shared/reviewer",
			wantDedupKey: "gh://acme/shared/reviewer",
		},
		{
			name:         "gh multi-segment path without ref",
			raw:          "gh://acme/shared/templates/reviewer",
			wantOwner:    "acme",
			wantRepo:     "shared",
			wantRef:      "",
			wantPath:     "templates/reviewer",
			wantNorm:     "gh://acme/shared/templates/reviewer",
			wantDedupKey: "gh://acme/shared/templates/reviewer",
		},
		{
			name:         "gh uppercase scheme and mixed-case owner/repo with tag ref",
			raw:          "GH://Acme-Org/Shared.Templates/templates/Reviewer@v1.2.3",
			wantOwner:    "Acme-Org",
			wantRepo:     "Shared.Templates",
			wantRef:      "v1.2.3",
			wantPath:     "templates/Reviewer",
			wantNorm:     "gh://Acme-Org/Shared.Templates/templates/Reviewer@v1.2.3",
			wantDedupKey: "gh://acme-org/shared.templates/templates/Reviewer@v1.2.3",
		},
		{
			name:         "gh slashed branch ref",
			raw:          "gh://acme/shared/roles/dev@release/v1",
			wantOwner:    "acme",
			wantRepo:     "shared",
			wantRef:      "release/v1",
			wantPath:     "roles/dev",
			wantNorm:     "gh://acme/shared/roles/dev@release/v1",
			wantDedupKey: "gh://acme/shared/roles/dev@release/v1",
		},
		{
			name:         "gh full 40-hex commit SHA",
			raw:          "gh://acme/shared/templates/coder@" + sha,
			wantOwner:    "acme",
			wantRepo:     "shared",
			wantRef:      sha,
			wantPath:     "templates/coder",
			wantNorm:     "gh://acme/shared/templates/coder@" + sha,
			wantDedupKey: "gh://acme/shared/templates/coder@" + sha,
		},
		{
			name:         "https folder URL with branch ref",
			raw:          "https://github.com/acme/shared/tree/v1/templates/reviewer",
			wantOwner:    "acme",
			wantRepo:     "shared",
			wantRef:      "v1",
			wantPath:     "templates/reviewer",
			wantAmb:      []string{"v1", "templates", "reviewer"},
			wantNorm:     "https://github.com/acme/shared/tree/v1/templates/reviewer",
			wantDedupKey: "gh://acme/shared/templates/reviewer@v1",
		},
		{
			name:         "https folder URL with full 40-hex commit SHA",
			raw:          "https://github.com/acme/shared/tree/" + sha + "/templates/reviewer",
			wantOwner:    "acme",
			wantRepo:     "shared",
			wantRef:      sha,
			wantPath:     "templates/reviewer",
			wantAmb:      nil,
			wantNorm:     "https://github.com/acme/shared/tree/" + sha + "/templates/reviewer",
			wantDedupKey: "gh://acme/shared/templates/reviewer@" + sha,
		},
		{
			name:         "https folder URL with slashed ref",
			raw:          "https://github.com/acme/shared/tree/release/v1/templates/reviewer",
			wantOwner:    "acme",
			wantRepo:     "shared",
			wantRef:      "release",
			wantPath:     "v1/templates/reviewer",
			wantAmb:      []string{"release", "v1", "templates", "reviewer"},
			wantNorm:     "https://github.com/acme/shared/tree/release/v1/templates/reviewer",
			wantDedupKey: "gh://acme/shared/v1/templates/reviewer@release",
		},
		{
			name:         "gh .git suffix normalized identically to https",
			raw:          "gh://Acme/Shared.git/coder@main",
			wantOwner:    "Acme",
			wantRepo:     "Shared",
			wantRef:      "main",
			wantPath:     "coder",
			wantNorm:     "gh://Acme/Shared/coder@main",
			wantDedupKey: "gh://acme/shared/coder@main",
		},
		{
			name:         "https explicit port 443 and .git suffix",
			raw:          "HTTPS://GitHub.com:443/Acme/Shared.git/tree/main/coder",
			wantOwner:    "Acme",
			wantRepo:     "Shared",
			wantRef:      "main",
			wantPath:     "coder",
			wantAmb:      []string{"main", "coder"},
			wantNorm:     "https://github.com/Acme/Shared/tree/main/coder",
			wantDedupKey: "gh://acme/shared/coder@main",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseTemplateURI(tc.raw)
			if err != nil {
				t.Fatalf("ParseTemplateURI(%q) unexpected error: %v", tc.raw, err)
			}
			if got.Source.Owner != tc.wantOwner {
				t.Errorf("Owner = %q, want %q", got.Source.Owner, tc.wantOwner)
			}
			if got.Source.Repo != tc.wantRepo {
				t.Errorf("Repo = %q, want %q", got.Source.Repo, tc.wantRepo)
			}
			if got.Source.Ref != tc.wantRef {
				t.Errorf("Ref = %q, want %q", got.Source.Ref, tc.wantRef)
			}
			if got.Source.Path != tc.wantPath {
				t.Errorf("Path = %q, want %q", got.Source.Path, tc.wantPath)
			}
			if !reflect.DeepEqual(got.Source.RefAmbiguous, tc.wantAmb) {
				t.Errorf("RefAmbiguous = %#v, want %#v", got.Source.RefAmbiguous, tc.wantAmb)
			}
			if got.Normalized != tc.wantNorm {
				t.Errorf("Normalized = %q, want %q", got.Normalized, tc.wantNorm)
			}
			if got.DedupKey() != tc.wantDedupKey {
				t.Errorf("DedupKey() = %q, want %q", got.DedupKey(), tc.wantDedupKey)
			}
		})
	}
}

func TestParseTemplateURI_DedupKeyEquivalence(t *testing.T) {
	ghParsed, err := ParseTemplateURI("gh://Acme/Shared/templates/reviewer@v1")
	if err != nil {
		t.Fatalf("ParseTemplateURI(gh): %v", err)
	}
	httpsParsed, err := ParseTemplateURI("https://github.com/acme/shared/tree/v1/templates/reviewer")
	if err != nil {
		t.Fatalf("ParseTemplateURI(https): %v", err)
	}
	if ghParsed.DedupKey() != httpsParsed.DedupKey() {
		t.Fatalf("DedupKey mismatch: gh=%q vs https=%q", ghParsed.DedupKey(), httpsParsed.DedupKey())
	}

	// Post-ResolveRef slashed-ref canonical key matches gh:// form.
	slashedGH, err := ParseTemplateURI("gh://acme/shared/templates/reviewer@release/v1")
	if err != nil {
		t.Fatalf("ParseTemplateURI(slashed gh): %v", err)
	}
	resolvedKey := CanonicalTemplateURIKey("ACME", "SHARED", "release/v1", "templates/reviewer")
	if slashedGH.DedupKey() != resolvedKey {
		t.Fatalf("slashed DedupKey mismatch: %q vs %q", slashedGH.DedupKey(), resolvedKey)
	}
}

func TestParseTemplateURI_Invalid(t *testing.T) {
	deepPath := strings.Repeat("a/", MaxTemplateURIPathDepth) + "z"
	longPath := strings.Repeat("a", 200) + "/" + strings.Repeat("b", 200) + "/" +
		strings.Repeat("c", 200) + "/" + strings.Repeat("d", 200) + "/" + strings.Repeat("e", 250)
	longSeg := strings.Repeat("x", MaxTemplateURISegmentBytes+1)
	longRef := strings.Repeat("r", MaxTemplateURIRefBytes+1)

	cases := []struct {
		name      string
		raw       string
		neverEcho []string // substrings that must never appear in the error message
	}{
		{name: "empty", raw: ""},
		{name: "leading space", raw: " gh://acme/shared/coder"},
		{name: "trailing space", raw: "gh://acme/shared/coder "},
		{name: "control char NUL", raw: "gh://acme/shared/coder\x00"},
		{name: "control char newline", raw: "gh://acme/shared/coder\n"},
		{name: "gh with token query", raw: "gh://acme/shared/coder?token=MY_SECRET_PAT", neverEcho: []string{"MY_SECRET_PAT", "token=", "acme/shared"}},
		{name: "https with token query", raw: "https://github.com/acme/shared/tree/main/coder?token=ghp_supersecret", neverEcho: []string{"ghp_supersecret", "token=", "acme/shared"}},
		{name: "bare question mark", raw: "https://github.com/acme/shared/tree/main/coder?"},
		{name: "gh with fragment", raw: "gh://acme/shared/coder#frag", neverEcho: []string{"#frag"}},
		{name: "https with fragment", raw: "https://github.com/acme/shared/tree/main/coder#frag", neverEcho: []string{"#frag"}},
		{name: "https with userinfo", raw: "https://alice:s3cr3t@github.com/acme/shared/tree/main/coder", neverEcho: []string{"alice", "s3cr3t"}},
		{name: "gh with userinfo-like @", raw: "gh://alice:s3cr3t@acme/shared/coder", neverEcho: []string{"alice", "s3cr3t"}},
		{name: "http non-https", raw: "http://github.com/acme/shared/tree/main/coder"},
		{name: "non-github host", raw: "https://gitlab.com/acme/shared/tree/main/coder"},
		{name: "non-443 port", raw: "https://github.com:8443/acme/shared/tree/main/coder"},
		{name: "unsupported scheme gl", raw: "gl://acme/shared/coder"},
		{name: "gh bare repo root", raw: "gh://acme/shared"},
		{name: "gh bare repo root with ref", raw: "gh://acme/shared@main"},
		{name: "https bare repo root", raw: "https://github.com/acme/shared"},
		{name: "https ref-only tree", raw: "https://github.com/acme/shared/tree/main"},
		{name: "https missing tree segment", raw: "https://github.com/acme/shared/templates/coder"},
		{name: "https blob URL", raw: "https://github.com/acme/shared/blob/main/templates/coder/scion-agent.yaml"},
		{name: "https archive URL", raw: "https://github.com/acme/shared/archive/refs/heads/main.tar.gz"},
		{name: "https releases URL", raw: "https://github.com/acme/shared/releases/tag/v1.0.0"},
		{name: "gh dot segment", raw: "gh://acme/shared/./coder"},
		{name: "gh dotdot segment", raw: "gh://acme/shared/../coder"},
		{name: "gh embedded dotdot", raw: "gh://acme/shared/a..b"},
		{name: "gh .git segment", raw: "gh://acme/shared/.git/hooks"},
		{name: "gh .GIT segment", raw: "gh://acme/shared/templates/.GIT"},
		{name: "https .git segment", raw: "https://github.com/acme/shared/tree/main/templates/.git"},
		{name: "https dotdot segment", raw: "https://github.com/acme/shared/tree/main/templates/../secret"},
		{name: "gh backslash in path", raw: `gh://acme/shared/templates\coder`},
		{name: "gh ampersand in path", raw: "gh://acme/shared/templates/a&b"},
		{name: "gh colon in path", raw: "gh://acme/shared/templates/a:b"},
		{name: "gh multiple @", raw: "gh://acme/shared/a@b@main"},
		{name: "gh empty ref", raw: "gh://acme/shared/coder@"},
		{name: "gh ref leading slash", raw: "gh://acme/shared/coder@/main"},
		{name: "gh ref trailing slash", raw: "gh://acme/shared/coder@main/"},
		{name: "gh ref dotdot", raw: "gh://acme/shared/coder@a/../b"},
		{name: "gh ref space", raw: "gh://acme/shared/coder@my branch"},
		{name: "gh trailing slash", raw: "gh://acme/shared/coder/"},
		{name: "https trailing slash", raw: "https://github.com/acme/shared/tree/main/coder/"},
		{name: "gh empty segment", raw: "gh://acme/shared//coder"},
		{name: "https empty segment", raw: "https://github.com/acme/shared/tree/main//coder"},
		{name: "gh invalid owner leading hyphen", raw: "gh://-acme/shared/coder"},
		{name: "gh invalid repo .git", raw: "gh://acme/.git/coder"},
		{name: "gh invalid repo dotdot", raw: "gh://acme/foo..bar/coder"},
		{name: "https invalid repo dotdot", raw: "https://github.com/acme/foo..bar/tree/main/coder"},
		{name: "gh percent in path", raw: "gh://acme/shared/templates/foo%20bar@main"},
		{name: "https percent in path", raw: "https://github.com/acme/shared/tree/main/templates/foo%25bar"},
		{name: "gh interior whitespace in path", raw: "gh://acme/shared/templates/my coder@main"},
		{name: "gh unicode format char in path", raw: "gh://acme/shared/templates/co\u200bder@main"},
		{name: "gh unicode control char in path", raw: "gh://acme/shared/templates/co\u0085der@main"},
		{name: "gh percent in ref", raw: "gh://acme/shared/coder@v1%2f2"},
		{name: "gh path too deep", raw: "gh://acme/shared/" + deepPath},
		{name: "https path too deep", raw: "https://github.com/acme/shared/tree/main/" + deepPath},
		{name: "gh path too long", raw: "gh://acme/shared/" + longPath},
		{name: "gh segment too long", raw: "gh://acme/shared/" + longSeg},
		{name: "gh ref too long", raw: "gh://acme/shared/coder@" + longRef},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseTemplateURI(tc.raw)
			if err == nil {
				t.Fatalf("ParseTemplateURI(%q) succeeded, expected error", tc.raw)
			}
			msg := err.Error()
			for _, secret := range tc.neverEcho {
				if strings.Contains(msg, secret) {
					t.Errorf("error message must not echo %q, got: %q", secret, msg)
				}
			}
		})
	}
}

func TestReadSource_TemplateURIs_MixedAndOfflineValidation(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(rel, content string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("scion-project.yaml", `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: uri-app
  version: 1.0.0
application:
  mountName: uri-app
templates:
  - slug: local-dev
    path: templates/local-dev
  - slug: ext-reviewer
    uri: gh://acme/shared/templates/reviewer@v1
  - slug: ext-auditor
    uri: https://github.com/acme/shared/tree/main/templates/auditor
`, 0o644)
	writeFile("templates/local-dev/scion-agent.yaml", "harness: claude\n", 0o644)

	b, idx, err := ReadSourceDir(dir, DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = b.Close() }()

	if len(b.Manifest.Templates) != 3 {
		t.Fatalf("Templates len = %d, want 3", len(b.Manifest.Templates))
	}
	if len(idx.ControlPlane) != 1 || idx.ControlPlane[0].Path != "templates/local-dev/scion-agent.yaml" {
		t.Fatalf("ControlPlane = %+v, want only templates/local-dev/scion-agent.yaml", idx.ControlPlane)
	}
	if b.Digest == "" {
		t.Fatalf("expected non-empty Digest")
	}
}

func TestReadSource_TemplateURI_ValidationErrors(t *testing.T) {
	cases := []struct {
		name      string
		manifest  string
		extraFile string
		extraDir  string
		wantErr   string
	}{
		{
			name: "both path and uri set",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: bad-app
templates:
  - slug: dev
    path: templates/dev
    uri: gh://acme/shared/templates/dev@v1
`,
			extraFile: "templates/dev/scion-agent.yaml",
			wantErr:   "mutually exclusive",
		},
		{
			name: "neither path nor uri set",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: bad-app
templates:
  - slug: dev
`,
			wantErr: "must set exactly one of path or uri",
		},
		{
			name: "v1alpha1 rejects uri",
			manifest: `apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: bad-app
templates:
  - slug: dev
    uri: gh://acme/shared/templates/dev@v1
`,
			wantErr: "requires apiVersion",
		},
		{
			name: "invalid uri syntax",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: bad-app
templates:
  - slug: dev
    uri: gh://acme/shared/dev?token=SECRET_PAT
`,
			wantErr: "has invalid uri",
		},
		{
			name: "local directory with file conflicts with uri",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: bad-app
templates:
  - slug: ext-dev
    uri: gh://acme/shared/templates/dev@v1
`,
			extraFile: "templates/ext-dev/scion-agent.yaml",
			wantErr:   "local directory templates/ext-dev/ also exists",
		},
		{
			name: "empty local directory conflicts with uri",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: bad-app
templates:
  - slug: ext-dev
    uri: gh://acme/shared/templates/dev@v1
`,
			extraDir: "templates/ext-dev",
			wantErr:  "local directory templates/ext-dev/ also exists",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ManifestFilename), []byte(tc.manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.extraFile != "" {
				full := filepath.Join(dir, filepath.FromSlash(tc.extraFile))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte("harness: claude\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.extraDir != "" {
				if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(tc.extraDir)), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			_, _, err := ReadSourceDir(dir, DefaultSourceLimits())
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			var bErr *Error
			if !errors.As(err, &bErr) || bErr.Code != ErrCodeInvalidBundle {
				t.Fatalf("expected *Error with %s, got %v", ErrCodeInvalidBundle, err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if strings.Contains(err.Error(), "SECRET_PAT") {
				t.Fatalf("error leaked secret token: %q", err.Error())
			}
		})
	}
}

func TestReadSourceDirWithOptions_MaterializedURITemplates(t *testing.T) {
	dir := t.TempDir()
	manifest := `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: staged-app
  version: 1.0.0
application:
  mountName: staged-app
templates:
  - slug: ext-reviewer
    uri: gh://acme/shared/templates/reviewer@v1
`
	if err := os.WriteFile(filepath.Join(dir, ManifestFilename), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	// Missing materialized files fails in MaterializedURITemplates mode.
	_, _, err := ReadSourceDirWithOptions(dir, DefaultSourceLimits(), SourceReadOptions{
		MaterializedURITemplates: true,
	})
	if err == nil || !strings.Contains(err.Error(), "has no files under templates/ext-reviewer/") {
		t.Fatalf("expected missing files error, got: %v", err)
	}

	// Once materialized under templates/ext-reviewer/, MaterializedURITemplates succeeds
	// and indexes the files into ControlPlane while preserving the uri: declaration.
	tmplFile := filepath.Join(dir, "templates", "ext-reviewer", "scion-agent.yaml")
	if err := os.MkdirAll(filepath.Dir(tmplFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmplFile, []byte("harness: claude\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	b, idx, err := ReadSourceDirWithOptions(dir, DefaultSourceLimits(), SourceReadOptions{
		MaterializedURITemplates: true,
	})
	if err != nil {
		t.Fatalf("ReadSourceDirWithOptions(MaterializedURITemplates: true): %v", err)
	}
	defer func() { _ = b.Close() }()

	if len(idx.ControlPlane) != 1 || idx.ControlPlane[0].Path != "templates/ext-reviewer/scion-agent.yaml" {
		t.Fatalf("ControlPlane = %+v, want templates/ext-reviewer/scion-agent.yaml", idx.ControlPlane)
	}
	if b.Manifest.Templates[0].URI != "gh://acme/shared/templates/reviewer@v1" || b.Manifest.Templates[0].Path != "" {
		t.Fatalf("expected manifest template entry to preserve uri and empty path, got %+v", b.Manifest.Templates[0])
	}
}

func TestArchiveMode_RejectsTemplateURI(t *testing.T) {
	manifestYAML := []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: archive-with-uri
templates:
  - slug: ext-reviewer
    uri: gh://acme/shared/templates/reviewer@v1
`)
	_, err := DecodeManifest(manifestYAML, WorkstationLimits())
	if err == nil {
		t.Fatal("DecodeManifest succeeded for uri template in archive mode, expected error")
	}
	var bErr *Error
	if !errors.As(err, &bErr) || bErr.Code != ErrCodeInvalidBundle {
		t.Fatalf("expected *Error(%s), got %v", ErrCodeInvalidBundle, err)
	}
	if !strings.Contains(err.Error(), "self-contained") {
		t.Fatalf("expected self-contained archive error message, got %q", err.Error())
	}

	// Write must also reject uri: entries.
	var buf bytes.Buffer
	m := &Manifest{
		APIVersion: APIVersionV1Alpha2,
		Kind:       KindProjectTemplateBundle,
		Metadata:   Metadata{Name: "archive-with-uri"},
		Templates: []TemplateEntry{
			{Slug: "ext-reviewer", URI: "gh://acme/shared/templates/reviewer@v1"},
		},
	}
	_, err = Write(&buf, m, []FileContent{
		{Path: "templates/ext-reviewer/scion-agent.yaml", Data: []byte("harness: claude\n"), Mode: 0o644},
	}, WorkstationLimits())
	if err == nil || !strings.Contains(err.Error(), "self-contained") {
		t.Fatalf("Write expected self-contained archive error, got %v", err)
	}
}
