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
