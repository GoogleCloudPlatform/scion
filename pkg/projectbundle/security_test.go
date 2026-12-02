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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

type rawTarEntry struct {
	name     string
	typeflag byte
	body     []byte
	linkname string
	mode     int64
}

func buildRawTarGz(t *testing.T, entries []rawTarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: tf,
			Mode:     mode,
			Size:     int64(len(e.body)),
			Linkname: e.linkname,
			ModTime:  time.Unix(0, 0).UTC(),
		}
		if tf != tar.TypeReg && tf != tar.TypeRegA { //nolint:staticcheck // test helper
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%s): %v", e.name, err)
		}
		if len(e.body) > 0 && (tf == tar.TypeReg || tf == tar.TypeRegA) { //nolint:staticcheck // test helper
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("Write(%s): %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validManifestYAML(fileData []byte, mode string) []byte {
	sum := sha256.Sum256(fileData)
	return []byte(fmt.Sprintf(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
templates:
  - slug: coder
    path: templates/coder
files:
  - path: templates/coder/scion-agent.yaml
    sha256: %s
    size: %d
    mode: "%s"
`, hex.EncodeToString(sum[:]), len(fileData), mode))
}

func TestRead_SecurityRejections(t *testing.T) {
	agentFile := []byte("harness: claude\n")
	validManifest := validManifestYAML(agentFile, "0644")

	cases := []struct {
		name     string
		entries  []rawTarEntry
		wantCode string
	}{
		{
			name: "dotdot traversal path",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/../escape.txt", body: []byte("bad")},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "absolute path",
			entries: []rawTarEntry{
				{name: "/etc/passwd", body: []byte("root:x:0:0")},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "symlink entry",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
				{name: "bundle/templates/coder/evil", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "hardlink entry",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
				{name: "bundle/templates/coder/hard", typeflag: tar.TypeLink, linkname: "bundle/scion-project.yaml"},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "device entry",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/devnull", typeflag: tar.TypeChar},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "fifo entry",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/pipe", typeflag: tar.TypeFifo},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "dotgit entry at root",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
				{name: "bundle/.git/config", body: []byte("[core]\n")},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "dotgit entry nested",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
				{name: "bundle/templates/coder/.git/HEAD", body: []byte("ref: refs/heads/main\n")},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "multiple top-level dirs",
			entries: []rawTarEntry{
				{name: "bundle-a/scion-project.yaml", body: validManifest},
				{name: "bundle-b/templates/coder/scion-agent.yaml", body: agentFile},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "unlisted file in archive",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
				{name: "bundle/templates/coder/extra.txt", body: []byte("sneaky")},
			},
			wantCode: ErrCodeIntegrityMismatch,
		},
		{
			name: "missing file from index",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
			},
			wantCode: ErrCodeIntegrityMismatch,
		},
		{
			name: "sha256 mismatch",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/templates/coder/scion-agent.yaml", body: []byte("harness: gemini\n")},
			},
			wantCode: ErrCodeIntegrityMismatch,
		},
		{
			name: "size mismatch",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/templates/coder/scion-agent.yaml", body: []byte("harness: claude\nextra: true\n")},
			},
			wantCode: ErrCodeIntegrityMismatch,
		},
		{
			name: "YAML anchor and alias",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: &n test-bundle
  displayName: *n
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "YAML merge key",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
  <<: {displayName: merged}
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "YAML custom tag",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: !custom test-bundle
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "multi-document YAML",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: append(append([]byte{}, validManifest...), []byte("\n---\napiVersion: scion.dev/v1alpha1\n")...)},
				{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "unknown manifest field",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
unknownTopLevelField: true
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "unknown apiVersion",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v99
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
requirements:
  minScionVersion: v99.0.0
futureField: true
`)},
			},
			wantCode: ErrCodeUnsupportedVersion,
		},
		{
			name: "template name with path traversal",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(fmt.Sprintf(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
templates:
  - slug: coder
    name: ../../evil
    path: templates/coder
files:
  - path: templates/coder/scion-agent.yaml
    sha256: %s
    size: %d
    mode: "0644"
`, sha256Hex(agentFile), len(agentFile)))},
				{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "preStartHook missing file in bundle",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
preStartHook:
  slug: setup
  path: hooks/pre-start/setup.sh
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "preStartHook empty script",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(fmt.Sprintf(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
preStartHook:
  slug: setup
  path: hooks/pre-start/setup.sh
files:
  - path: hooks/pre-start/setup.sh
    sha256: %s
    size: 0
    mode: "0755"
`, sha256Hex(nil)))},
				{name: "bundle/hooks/pre-start/setup.sh", body: nil, mode: 0o755},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "envVar reserved SCION_ key",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
envVars:
  - key: SCION_HUB_TOKEN
    value: stolen
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "sensitive envVar with value",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
envVars:
  - key: API_SECRET
    value: leaked
    sensitive: true
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "harnessConfig missing files",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
harnessConfigs:
  - slug: claude
    path: harness-configs/claude
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "skill without versions",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
skills:
  - slug: lint
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "skill with invalid name",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(fmt.Sprintf(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
skills:
  - slug: lint
    name: "Not A Valid Name"
    versions:
      - version: 1.0.0
        path: skills/lint/1.0.0
files:
  - path: skills/lint/1.0.0/SKILL.md
    sha256: %s
    size: %d
    mode: "0644"
`, sha256Hex([]byte("# Lint\n")), 7))},
				{name: "bundle/skills/lint/1.0.0/SKILL.md", body: []byte("# Lint\n")},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "skill with mismatched name and slug",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(fmt.Sprintf(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
skills:
  - slug: lint
    name: other-name
    versions:
      - version: 1.0.0
        path: skills/lint/1.0.0
files:
  - path: skills/lint/1.0.0/SKILL.md
    sha256: %s
    size: %d
    mode: "0644"
`, sha256Hex([]byte("# Lint\n")), 7))},
				{name: "bundle/skills/lint/1.0.0/SKILL.md", body: []byte("# Lint\n")},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "skill with non-semver version",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(fmt.Sprintf(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
skills:
  - slug: lint
    name: lint
    versions:
      - version: notsemver
        path: skills/lint/notsemver
files:
  - path: skills/lint/notsemver/SKILL.md
    sha256: %s
    size: %d
    mode: "0644"
`, sha256Hex([]byte("# Lint\n")), 7))},
				{name: "bundle/skills/lint/notsemver/SKILL.md", body: []byte("# Lint\n")},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "duplicate skillInjection URI",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
skillInjections:
  - uri: skill://scion/global/scion@^1.0
  - uri: skill://scion/global/scion@^1.0
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "invalid skillInjection URI",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
skillInjections:
  - uri: http://evil.example/skill
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "scion-platform skillInjection URI required",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
skillInjections:
  - uri: scion-platform://scion/builtin
    optional: false
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "scion-platform skillInjection URI optional",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
skillInjections:
  - uri: scion-platform://scion/builtin
    optional: true
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "malformed scion-platform skillInjection URI",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
skillInjections:
  - uri: "scion-platform://../../ anything goes ?token=x#frag"
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "file requiredSecret with dotdot target",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
requiredSecrets:
  - key: DEPLOY_KEY
    type: file
    target: ~/.ssh/../etc/passwd
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "file requiredSecret with relative target",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
requiredSecrets:
  - key: DEPLOY_KEY
    type: file
    target: relative/path/key
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "project labels with scion.io prefix",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
project:
  labels:
    scion.io/template: "true"
`)},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "duplicate tar entry",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: validManifest},
				{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
				{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "template path mismatch with slug",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(fmt.Sprintf(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
templates:
  - slug: coder
    path: templates/other
files:
  - path: templates/other/scion-agent.yaml
    sha256: %s
    size: %d
    mode: "0644"
`, sha256Hex(agentFile), len(agentFile)))},
				{name: "bundle/templates/other/scion-agent.yaml", body: agentFile},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "orphan indexed file outside declared templates",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(fmt.Sprintf(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
templates:
  - slug: coder
    path: templates/coder
files:
  - path: orphan/sneaky.txt
    sha256: %s
    size: %d
    mode: "0644"
  - path: templates/coder/scion-agent.yaml
    sha256: %s
    size: %d
    mode: "0644"
`, sha256Hex([]byte("x")), 1, sha256Hex(agentFile), len(agentFile)))},
				{name: "bundle/orphan/sneaky.txt", body: []byte("x")},
				{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
			},
			wantCode: ErrCodeInvalidBundle,
		},
		{
			name: "unsorted files index",
			entries: []rawTarEntry{
				{name: "bundle/scion-project.yaml", body: []byte(fmt.Sprintf(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
templates:
  - slug: coder
    path: templates/coder
files:
  - path: templates/coder/z-prompt.md
    sha256: %s
    size: %d
    mode: "0644"
  - path: templates/coder/a-agent.yaml
    sha256: %s
    size: %d
    mode: "0644"
`, sha256Hex([]byte("prompt")), 6, sha256Hex(agentFile), len(agentFile)))},
				{name: "bundle/templates/coder/a-agent.yaml", body: agentFile},
				{name: "bundle/templates/coder/z-prompt.md", body: []byte("prompt")},
			},
			wantCode: ErrCodeInvalidBundle,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := buildRawTarGz(t, tc.entries)
			b, err := Read(bytes.NewReader(data), HostedLimits())
			if b != nil {
				_ = b.Close()
			}
			if err == nil {
				t.Fatalf("expected error with code %q, got nil", tc.wantCode)
			}
			if got := ErrorCode(err); got != tc.wantCode {
				t.Fatalf("ErrorCode = %q (err=%v), want %q", got, err, tc.wantCode)
			}
		})
	}
}

func TestRead_ModeMismatchOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX execute bits are not preserved on Windows")
	}
	agentFile := []byte("harness: claude\n")
	manifest := validManifestYAML(agentFile, "0644")
	data := buildRawTarGz(t, []rawTarEntry{
		{name: "bundle/scion-project.yaml", body: manifest},
		{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile, mode: 0o755},
	})
	b, err := Read(bytes.NewReader(data), HostedLimits())
	if b != nil {
		_ = b.Close()
	}
	if ErrorCode(err) != ErrCodeIntegrityMismatch {
		t.Fatalf("expected %s, got %v", ErrCodeIntegrityMismatch, err)
	}
}

func TestRead_Limits(t *testing.T) {
	agentFile := []byte("harness: claude\n")
	validManifest := validManifestYAML(agentFile, "0644")
	validArchive := buildRawTarGz(t, []rawTarEntry{
		{name: "bundle/scion-project.yaml", body: validManifest},
		{name: "bundle/templates/coder/scion-agent.yaml", body: agentFile},
	})

	t.Run("compressed size limit", func(t *testing.T) {
		l := HostedLimits()
		l.MaxCompressedBytes = 10
		b, err := Read(bytes.NewReader(validArchive), l)
		if b != nil {
			_ = b.Close()
		}
		if ErrorCode(err) != ErrCodeBundleTooLarge {
			t.Fatalf("expected %s, got %v", ErrCodeBundleTooLarge, err)
		}
	})

	t.Run("unpacked size limit", func(t *testing.T) {
		l := HostedLimits()
		l.MaxUnpackedBytes = 32
		b, err := Read(bytes.NewReader(validArchive), l)
		if b != nil {
			_ = b.Close()
		}
		if ErrorCode(err) != ErrCodeBundleTooLarge {
			t.Fatalf("expected %s, got %v", ErrCodeBundleTooLarge, err)
		}
	})

	t.Run("file count limit", func(t *testing.T) {
		f1 := []byte("a")
		f2 := []byte("b")
		s1 := sha256.Sum256(f1)
		s2 := sha256.Sum256(f2)
		m := []byte(fmt.Sprintf(`apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: test-bundle
templates:
  - slug: coder
    path: templates/coder
files:
  - path: templates/coder/a.txt
    sha256: %s
    size: 1
    mode: "0644"
  - path: templates/coder/b.txt
    sha256: %s
    size: 1
    mode: "0644"
`, hex.EncodeToString(s1[:]), hex.EncodeToString(s2[:])))
		arc := buildRawTarGz(t, []rawTarEntry{
			{name: "bundle/scion-project.yaml", body: m},
			{name: "bundle/templates/coder/a.txt", body: f1},
			{name: "bundle/templates/coder/b.txt", body: f2},
		})
		l := HostedLimits()
		l.MaxFiles = 1
		b, err := Read(bytes.NewReader(arc), l)
		if b != nil {
			_ = b.Close()
		}
		if ErrorCode(err) != ErrCodeBundleTooLarge {
			t.Fatalf("expected %s, got %v", ErrCodeBundleTooLarge, err)
		}
	})

	t.Run("path length limit", func(t *testing.T) {
		l := HostedLimits()
		l.MaxPathBytes = 20
		b, err := Read(bytes.NewReader(validArchive), l)
		if b != nil {
			_ = b.Close()
		}
		if ErrorCode(err) != ErrCodeBundleTooLarge {
			t.Fatalf("expected %s, got %v", ErrCodeBundleTooLarge, err)
		}
	})

	t.Run("template per-file limit", func(t *testing.T) {
		l := HostedLimits()
		l.MaxTemplateFileBytes = 5
		b, err := Read(bytes.NewReader(validArchive), l)
		if b != nil {
			_ = b.Close()
		}
		if ErrorCode(err) != ErrCodeBundleTooLarge {
			t.Fatalf("expected %s, got %v", ErrCodeBundleTooLarge, err)
		}
	})

	t.Run("manifest size limit", func(t *testing.T) {
		l := HostedLimits()
		l.MaxManifestBytes = 10
		b, err := Read(bytes.NewReader(validArchive), l)
		if b != nil {
			_ = b.Close()
		}
		if ErrorCode(err) != ErrCodeBundleTooLarge {
			t.Fatalf("expected %s, got %v", ErrCodeBundleTooLarge, err)
		}
	})

	t.Run("YAML node count limit", func(t *testing.T) {
		l := HostedLimits()
		l.MaxYAMLNodes = 5
		b, err := Read(bytes.NewReader(validArchive), l)
		if b != nil {
			_ = b.Close()
		}
		if ErrorCode(err) != ErrCodeBundleTooLarge {
			t.Fatalf("expected %s, got %v", ErrCodeBundleTooLarge, err)
		}
	})

	t.Run("YAML nesting depth limit", func(t *testing.T) {
		var nested strings.Builder
		nested.WriteString("apiVersion: scion.dev/v1alpha1\nkind: ProjectTemplateBundle\nmetadata:\n  name: deep\nsettings:\n")
		for i := 0; i < 40; i++ {
			nested.WriteString(strings.Repeat("  ", i+1) + "a:\n")
		}
		nested.WriteString(strings.Repeat("  ", 41) + "leaf: 1\n")
		_, err := DecodeManifest([]byte(nested.String()), HostedLimits())
		if ErrorCode(err) != ErrCodeBundleTooLarge {
			t.Fatalf("expected %s for deep YAML, got %v", ErrCodeBundleTooLarge, err)
		}
	})
}

func FuzzRead(f *testing.F) {
	var valid bytes.Buffer
	now := time.Unix(0, 0).UTC()
	if _, err := Write(&valid, sampleManifest(&now), sampleFiles(), HostedLimits()); err == nil {
		f.Add(valid.Bytes())
	}
	f.Add([]byte("not-a-gzip-stream"))
	f.Add([]byte{})

	limits := HostedLimits()
	limits.MaxCompressedBytes = 256 * 1024
	limits.MaxUnpackedBytes = 512 * 1024
	limits.MaxFiles = 64

	f.Fuzz(func(t *testing.T, data []byte) {
		b, err := Read(bytes.NewReader(data), limits)
		if b != nil {
			_ = b.Close()
		}
		if err == nil && b == nil {
			t.Fatal("Read returned nil bundle with nil error")
		}
	})
}
