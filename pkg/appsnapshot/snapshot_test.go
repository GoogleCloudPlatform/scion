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

package appsnapshot

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

func TestManifestDigestDeterministic(t *testing.T) {
	m1 := &Manifest{
		Format:    FormatVersion,
		Name:      "demo-app",
		Version:   "1.0.0",
		MountName: "demo-app",
		Entries: []Entry{
			{Path: "files/a.txt", Mode: 0o644, Size: 3, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			{Path: "bin/hello", Mode: 0o755, Size: 12, SHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		},
	}
	m2 := &Manifest{
		Format:    FormatVersion,
		Name:      "demo-app",
		Version:   "1.0.0",
		MountName: "demo-app",
		Entries: []Entry{
			{Path: "bin/hello", Mode: 0o755, Size: 12, SHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			{Path: "files/a.txt", Mode: 0o644, Size: 3, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
	}
	d1, d2 := m1.Digest(), m2.Digest()
	if d1 != d2 {
		t.Fatalf("expected deterministic digest independent of entry order: %s != %s", d1, d2)
	}
	if err := ValidateDigest(d1); err != nil {
		t.Fatalf("ValidateDigest(%q): %v", d1, err)
	}
}

func TestIsBinaryHeader(t *testing.T) {
	cases := []struct {
		name string
		hdr  []byte
		want bool
	}{
		{"elf", []byte{0x7f, 'E', 'L', 'F', 2, 1}, true},
		{"macho64-le", []byte{0xcf, 0xfa, 0xed, 0xfe}, true},
		{"macho64-be", []byte{0xfe, 0xed, 0xfa, 0xcf}, true},
		{"macho-fat", []byte{0xca, 0xfe, 0xba, 0xbe}, true},
		{"shell", []byte("#!/bin/sh\necho hi\n"), false},
		{"short", []byte{0x7f, 'E'}, false},
	}
	for _, tc := range cases {
		if got := IsBinaryHeader(tc.hdr); got != tc.want {
			t.Errorf("%s: IsBinaryHeader = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBuildAndStoreRoundTrip(t *testing.T) {
	srcDir := t.TempDir()
	mustWrite := func(rel string, data []byte, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, mode); err != nil {
			t.Fatal(err)
		}
	}

	manifestYAML := `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: hello-app
  version: 0.1.0
application:
  mountName: hello-app
templates:
  - slug: worker
    path: templates/worker
`
	mustWrite("scion-project.yaml", []byte(manifestYAML), 0o644)
	mustWrite("templates/worker/scion-agent.yaml", []byte("harness: claude\n"), 0o644)
	mustWrite("bin/hello", []byte("#!/bin/sh\necho hello\n"), 0o755)
	mustWrite("bin/tool", []byte{0x7f, 'E', 'L', 'F', 0x02, 0x01, 0x01, 0x00}, 0o755)
	mustWrite("files/data.txt", []byte("readonly data\n"), 0o644)

	bundle, idx, err := projectbundle.ReadSourceDir(srcDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	res, err := BuildAndStore(context.Background(), stor, "hub-1", bundle, idx)
	if err != nil {
		t.Fatalf("BuildAndStore: %v", err)
	}
	if !res.HasBinaries || len(res.BinaryPaths) != 1 || res.BinaryPaths[0] != "bin/tool" {
		t.Fatalf("expected bin/tool detected as binary, got hasBinaries=%v paths=%v", res.HasBinaries, res.BinaryPaths)
	}
	if res.FileCount != 5 { // scion-project.yaml, templates/worker/scion-agent.yaml, bin/hello, bin/tool, files/data.txt
		t.Fatalf("FileCount = %d, want 5", res.FileCount)
	}

	loaded, err := LoadManifest(context.Background(), stor, "hub-1", res.Digest)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if loaded.Digest() != res.Digest {
		t.Fatalf("loaded digest %s != %s", loaded.Digest(), res.Digest)
	}
}

func TestManifest_ResolvedTemplates_BackwardCompatAndSorting(t *testing.T) {
	baseEntries := []Entry{
		{Path: "scion-project.yaml", Mode: 0o644, Size: 10, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	}
	mNil := &Manifest{
		Format:    FormatVersion,
		Name:      "demo-app",
		Version:   "1.0.0",
		MountName: "demo-app",
		Entries:   baseEntries,
	}
	mEmpty := &Manifest{
		Format:            FormatVersion,
		Name:              "demo-app",
		Version:           "1.0.0",
		MountName:         "demo-app",
		Entries:           baseEntries,
		ResolvedTemplates: []ResolvedTemplate{},
	}

	jNil, err := mNil.CanonicalJSON()
	if err != nil {
		t.Fatalf("mNil.CanonicalJSON: %v", err)
	}
	jEmpty, err := mEmpty.CanonicalJSON()
	if err != nil {
		t.Fatalf("mEmpty.CanonicalJSON: %v", err)
	}
	if string(jNil) != string(jEmpty) {
		t.Fatalf("empty ResolvedTemplates changed CanonicalJSON:\n  nil:   %s\n  empty: %s", jNil, jEmpty)
	}
	if mNil.Digest() != mEmpty.Digest() {
		t.Fatalf("empty ResolvedTemplates changed Digest: %s != %s", mNil.Digest(), mEmpty.Digest())
	}

	const shaA = "1111111111111111111111111111111111111111"
	const shaB = "2222222222222222222222222222222222222222"
	mSorted := &Manifest{
		Format:    FormatVersion,
		Name:      "demo-app",
		Version:   "1.0.0",
		MountName: "demo-app",
		Entries:   baseEntries,
		ResolvedTemplates: []ResolvedTemplate{
			{Slug: "alpha", URI: "gh://acme/shared/templates/alpha@v1", Commit: shaA, ContentHash: "sha256:aaaa"},
			{Slug: "beta", URI: "https://github.com/acme/shared/tree/v2/templates/beta", Commit: shaB},
		},
	}
	mUnsorted := &Manifest{
		Format:    FormatVersion,
		Name:      "demo-app",
		Version:   "1.0.0",
		MountName: "demo-app",
		Entries:   baseEntries,
		ResolvedTemplates: []ResolvedTemplate{
			{Slug: "beta", URI: "https://github.com/acme/shared/tree/v2/templates/beta", Commit: shaB},
			{Slug: "alpha", URI: "gh://acme/shared/templates/alpha@v1", Commit: shaA, ContentHash: "sha256:aaaa"},
		},
	}
	if mSorted.Digest() != mUnsorted.Digest() {
		t.Fatalf("CanonicalJSON must sort ResolvedTemplates by Slug: %s != %s", mSorted.Digest(), mUnsorted.Digest())
	}
	if mSorted.Digest() == mNil.Digest() {
		t.Fatalf("Digest must change when ResolvedTemplates is populated")
	}
	if err := mSorted.Validate(); err != nil {
		t.Fatalf("mSorted.Validate: %v", err)
	}
	if err := mUnsorted.Validate(); err == nil {
		t.Fatalf("expected mUnsorted.Validate to reject out-of-order ResolvedTemplates")
	}
}

func TestManifest_ResolvedTemplates_ValidateErrors(t *testing.T) {
	const validSHA = "0123456789abcdef0123456789abcdef01234567"
	base := func(rts []ResolvedTemplate) *Manifest {
		return &Manifest{
			Format:            FormatVersion,
			Name:              "demo-app",
			MountName:         "demo-app",
			Entries:           []Entry{{Path: "scion-project.yaml", Mode: 0o644, Size: 1, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
			ResolvedTemplates: rts,
		}
	}

	cases := []struct {
		name string
		rts  []ResolvedTemplate
	}{
		{"empty slug", []ResolvedTemplate{{Slug: "", URI: "gh://a/b/c", Commit: validSHA}}},
		{"invalid slug", []ResolvedTemplate{{Slug: "Bad Slug!", URI: "gh://a/b/c", Commit: validSHA}}},
		{"duplicate slug", []ResolvedTemplate{{Slug: "rev", URI: "gh://a/b/c", Commit: validSHA}, {Slug: "rev", URI: "gh://a/b/d", Commit: validSHA}}},
		{"empty uri", []ResolvedTemplate{{Slug: "rev", URI: "", Commit: validSHA}}},
		{"short commit", []ResolvedTemplate{{Slug: "rev", URI: "gh://a/b/c", Commit: "deadbeef"}}},
		{"uppercase commit", []ResolvedTemplate{{Slug: "rev", URI: "gh://a/b/c", Commit: "0123456789ABCDEF0123456789ABCDEF01234567"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := base(tc.rts).Validate(); err == nil {
				t.Fatalf("expected Validate error for %s", tc.name)
			}
		})
	}
}

func TestBuildWithResolvedTemplates_ExtractRoundTrip(t *testing.T) {
	srcDir := t.TempDir()
	mustWrite := func(rel string, data []byte, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, mode); err != nil {
			t.Fatal(err)
		}
	}

	manifestYAML := `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: uri-app
  version: 0.2.0
application:
  mountName: uri-app
templates:
  - slug: reviewer
    uri: gh://acme/shared/templates/reviewer@v1
`
	mustWrite("scion-project.yaml", []byte(manifestYAML), 0o644)
	mustWrite("templates/reviewer/scion-agent.yaml", []byte("default_harness_config: claude\n"), 0o644)

	bundle, idx, err := projectbundle.ReadSourceDirWithOptions(
		srcDir,
		projectbundle.DefaultSourceLimits(),
		projectbundle.SourceReadOptions{MaterializedURITemplates: true},
	)
	if err != nil {
		t.Fatalf("ReadSourceDirWithOptions: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	const commitSHA = "abcdef0123456789abcdef0123456789abcdef01"
	resolved := []ResolvedTemplate{
		{
			Slug:        "reviewer",
			URI:         "gh://acme/shared/templates/reviewer@v1",
			Commit:      commitSHA,
			ContentHash: "sha256:1234",
		},
	}

	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	res, err := BuildWithResolvedTemplates(bundle, idx, resolved)
	if err != nil {
		t.Fatalf("BuildWithResolvedTemplates: %v", err)
	}
	if err := res.Store(context.Background(), stor, "hub-1", bundle); err != nil {
		t.Fatalf("Store: %v", err)
	}

	extractDir := t.TempDir()
	extracted, err := ExtractToDir(context.Background(), stor, "hub-1", res.Digest, extractDir)
	if err != nil {
		t.Fatalf("ExtractToDir: %v", err)
	}
	if len(extracted.ResolvedTemplates) != 1 || extracted.ResolvedTemplates[0].Commit != commitSHA {
		t.Fatalf("unexpected extracted ResolvedTemplates: %+v", extracted.ResolvedTemplates)
	}

	// Re-read extracted snapshot offline with MaterializedURITemplates: true.
	b2, _, err := projectbundle.ReadSourceDirWithOptions(
		extractDir,
		projectbundle.DefaultSourceLimits(),
		projectbundle.SourceReadOptions{MaterializedURITemplates: true},
	)
	if err != nil {
		t.Fatalf("offline ReadSourceDirWithOptions: %v", err)
	}
	_ = b2.Close()
}
