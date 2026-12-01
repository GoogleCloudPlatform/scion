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
	"testing"
	"time"
)

func sampleManifest(exportedAt *time.Time) *Manifest {
	return &Manifest{
		APIVersion: APIVersionV1Alpha1,
		Kind:       KindProjectTemplateBundle,
		Metadata: Metadata{
			Name:        "web-dev-team",
			DisplayName: "Web Dev Team",
			Version:     "1.0.0",
			Description: "Sample project template bundle",
			ExportedAt:  exportedAt,
		},
		Generator: &Generator{ScionVersion: "v0.42.0"},
		Templates: []TemplateEntry{
			{
				Slug:        "coder",
				Name:        "coder",
				DisplayName: "Coder",
				Description: "Writes code",
				Path:        "templates/coder",
			},
		},
	}
}

func sampleFiles() []FileContent {
	return []FileContent{
		{
			Path: "templates/coder/scion-agent.yaml",
			Data: []byte("harness: claude\nmodel: sonnet\n"),
			Mode: 0o644,
		},
		{
			Path: "templates/coder/system-prompt.md",
			Data: []byte("You are a careful software engineer.\n"),
			Mode: 0o644,
		},
		{
			Path: "templates/coder/scripts/check.sh",
			Data: []byte("#!/bin/sh\necho ok\n"),
			Mode: 0o755,
		},
	}
}

func TestWriteAndRead_RoundTrip(t *testing.T) {
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	digest, err := Write(&buf, sampleManifest(&now), sampleFiles(), HostedLimits())
	if err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if digest == "" {
		t.Fatal("expected non-empty digest")
	}

	b, err := Read(bytes.NewReader(buf.Bytes()), HostedLimits())
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	defer func() { _ = b.Close() }()

	if b.Digest != digest {
		t.Fatalf("digest mismatch: got %q, want %q", b.Digest, digest)
	}
	if b.Manifest.Metadata.Name != "web-dev-team" {
		t.Fatalf("metadata.name = %q, want web-dev-team", b.Manifest.Metadata.Name)
	}
	if len(b.Manifest.Templates) != 1 || b.Manifest.Templates[0].Slug != "coder" {
		t.Fatalf("unexpected templates: %+v", b.Manifest.Templates)
	}
	if len(b.Manifest.Files) != 3 {
		t.Fatalf("expected 3 indexed files, got %d", len(b.Manifest.Files))
	}

	got, err := b.ReadFile("templates/coder/scion-agent.yaml")
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if string(got) != "harness: claude\nmodel: sonnet\n" {
		t.Fatalf("unexpected file content: %q", string(got))
	}
}

func TestWrite_DeterministicBytesAndDigest(t *testing.T) {
	t1 := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)

	filesA := sampleFiles()
	// Reverse order to prove sorting makes output identical.
	filesB := []FileContent{filesA[2], filesA[0], filesA[1]}

	var buf1, buf2, buf3 bytes.Buffer
	d1, err := Write(&buf1, sampleManifest(&t1), filesA, HostedLimits())
	if err != nil {
		t.Fatalf("Write 1 failed: %v", err)
	}
	d2, err := Write(&buf2, sampleManifest(&t1), filesB, HostedLimits())
	if err != nil {
		t.Fatalf("Write 2 failed: %v", err)
	}
	d3, err := Write(&buf3, sampleManifest(&t2), filesB, HostedLimits())
	if err != nil {
		t.Fatalf("Write 3 failed: %v", err)
	}

	if d1 != d2 {
		t.Fatalf("digest differed for reordered files: %s vs %s", d1, d2)
	}
	if !bytes.Equal(buf1.Bytes(), buf2.Bytes()) {
		t.Fatal("tar.gz bytes were not deterministic for identical state")
	}
	if d1 != d3 {
		t.Fatalf("digest must exclude metadata.exportedAt: %s vs %s", d1, d3)
	}
}

func TestShortDigest(t *testing.T) {
	full := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if got := ShortDigest(full); got != "sha256:0123456789ab" {
		t.Fatalf("ShortDigest = %q, want sha256:0123456789ab", got)
	}
}
