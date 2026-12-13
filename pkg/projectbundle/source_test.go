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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadSource_ValidAppAndDataPlane(t *testing.T) {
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
  name: my-app
  version: 1.0.0
application:
  mountName: my-app
  platforms:
    - linux/amd64
templates:
  - slug: dev
    path: templates/dev
skills:
  - slug: helper
`, 0o644)
	writeFile("templates/dev/scion-agent.yaml", "harness: claude\n", 0o644)
	writeFile("skills/helper/SKILL.md", "---\nname: helper\nversion: 1.2.3\n---\n# Helper\n", 0o644)
	writeFile("bin/hello", "#!/bin/sh\necho hi\n", 0o755)
	writeFile("scripts/setup.sh", "#!/bin/sh\n", 0o755)
	writeFile("files/config.json", "{}\n", 0o644)
	// .git must be skipped cleanly in source mode.
	writeFile(".git/HEAD", "ref: refs/heads/main\n", 0o644)

	b, idx, err := ReadSourceDir(dir, DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = b.Close() }()

	if b.Manifest.APIVersion != APIVersionV1Alpha2 {
		t.Fatalf("apiVersion = %q, want %q", b.Manifest.APIVersion, APIVersionV1Alpha2)
	}
	if !b.Manifest.Application.PathEnabled() {
		t.Fatalf("expected Application.PathEnabled() default true")
	}
	if len(b.Manifest.Skills) != 1 || len(b.Manifest.Skills[0].Versions) != 1 || b.Manifest.Skills[0].Versions[0].Version != "1.2.3" {
		t.Fatalf("unexpected skill version resolution: %+v", b.Manifest.Skills)
	}
	if len(idx.ControlPlane) != 2 {
		t.Fatalf("ControlPlane count = %d, want 2: %+v", len(idx.ControlPlane), idx.ControlPlane)
	}
	if len(idx.DataPlane) != 3 {
		t.Fatalf("DataPlane count = %d, want 3: %+v", len(idx.DataPlane), idx.DataPlane)
	}
}

func TestReadSource_RejectsForbiddenFieldsAndV1Alpha1Application(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
		wantErr  string
	}{
		{
			name: "v1alpha1 with application",
			manifest: `apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: bad-app
application:
  mountName: bad-app
`,
			wantErr: "requires apiVersion",
		},
		{
			name: "files forbidden in source mode",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: bad-app
application: {}
files:
  - path: bin/hello
    sha256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    size: 1
    mode: "0755"
`,
			wantErr: "files index is forbidden in source mode",
		},
		{
			name: "gitRemote forbidden in source mode",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: bad-app
application: {}
project:
  workspace:
    gitRemote: https://github.com/org/repo.git
`,
			wantErr: "gitRemote is forbidden in source mode",
		},
		{
			name: "defaultBranch forbidden in source mode",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: bad-app
application: {}
project:
  workspace:
    defaultBranch: main
`,
			wantErr: "defaultBranch is forbidden in source mode",
		},
		{
			name: "application.source forbidden in source mode",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: bad-app
application:
  source:
    url: https://github.com/org/app/tree/main
    ref: main
    commit: 0123456789abcdef0123456789abcdef01234567
    digest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
`,
			wantErr: "application.source is forbidden in source mode",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ManifestFilename), []byte(tc.manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, err := ReadSourceDir(dir, DefaultSourceLimits())
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestApplicationSource_ArchiveRoundTripAndValidation(t *testing.T) {
	validDigest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	m := &Manifest{
		APIVersion: APIVersionV1Alpha2,
		Kind:       KindProjectTemplateBundle,
		Metadata:   Metadata{Name: "ref-project", Version: "1.0.0"},
		Application: &Application{
			MountName: "my-app",
			Source: &ApplicationSource{
				URL:    "https://github.com/org/my-app/tree/v1.0.0",
				Ref:    "v1.0.0",
				Commit: "0123456789abcdef0123456789abcdef01234567",
				Digest: validDigest,
			},
		},
	}

	limits := Limits{}
	yamlBytes, _, err := RenderManifestYAML(m, nil, limits)
	if err != nil {
		t.Fatalf("RenderManifestYAML: %v", err)
	}
	parsed, err := DecodeManifest(yamlBytes, limits)
	if err != nil {
		t.Fatalf("DecodeManifestYAML: %v", err)
	}
	if parsed.APIVersion != APIVersionV1Alpha2 || parsed.Application == nil || parsed.Application.Source == nil {
		t.Fatalf("expected v1alpha2 application.source, got %+v", parsed)
	}
	if parsed.Application.Source.Digest != validDigest {
		t.Fatalf("digest = %q, want %q", parsed.Application.Source.Digest, validDigest)
	}

	// Reject embedded credentials in application.source.url.
	badCred := *m.Application.Source
	badCred.URL = "https://user:secret@github.com/org/my-app/tree/main"
	if err := validateApplicationSource(&badCred); err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("expected credential error, got: %v", err)
	}
}
