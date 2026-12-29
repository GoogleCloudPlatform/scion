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

package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/artifactpacks"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

type stubBuildPackArtifactService struct {
	hubclient.ArtifactService
	listResp *hubclient.ArtifactBuildPackListResponse
	archive  []byte
	digest   string
	gotScope string
	gotProj  string
}

func (s *stubBuildPackArtifactService) ListBuildPacks(_ context.Context, projectID string, _ *hubclient.ListArtifactBuildPacksOptions) (*hubclient.ArtifactBuildPackListResponse, error) {
	s.gotProj = projectID
	return s.listResp, nil
}

func (s *stubBuildPackArtifactService) DownloadBuildPackSource(_ context.Context, projectID, scope, _, _ string) ([]byte, string, error) {
	s.gotProj = projectID
	s.gotScope = scope
	return s.archive, s.digest, nil
}

func makeCLIHTMLPack(t *testing.T) ([]byte, *artifactpacks.ParsedPack) {
	t.Helper()
	parsed, err := artifactpacks.ValidatePackFiles(map[string][]byte{
		artifactpacks.ManifestFilename: []byte(`{"schemaVersion":1,"id":"field-notes","version":"1.0.0","title":"Field notes","kind":"html","entry":"index.html"}`),
		"source/index.html":            []byte(`<!doctype html><html><body><h1>Notes</h1></body></html>`),
	})
	if err != nil {
		t.Fatalf("ValidatePackFiles: %v", err)
	}
	raw, err := artifactpacks.ExportArchive(parsed)
	if err != nil {
		t.Fatalf("ExportArchive: %v", err)
	}
	return raw, parsed
}

func TestArtifactBuildPackCLI_ListAndGet(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("exclusive directory publish requires linux or darwin")
	}

	raw, parsed := makeCLIHTMLPack(t)
	projID := "11111111-2222-3333-4444-555555555555"
	svc := &stubBuildPackArtifactService{
		listResp: &hubclient.ArtifactBuildPackListResponse{
			Packs: []hubclient.ArtifactBuildPackSummary{
				{Scope: "hub", ID: "field-notes", Version: "1.0.0", Kind: "html", Entry: "index.html", Digest: parsed.Digest, Title: "Field notes"},
				{Scope: "project", ProjectID: projID, ID: "field-notes", Version: "1.0.0", Kind: "html", Entry: "index.html", Digest: parsed.Digest, Title: "Private Field notes"},
			},
		},
		archive: raw,
		digest:  parsed.Digest,
	}

	var listBuf bytes.Buffer
	if err := listArtifactBuildPacks(context.Background(), svc, &listBuf, projID, nil, false); err != nil {
		t.Fatalf("listArtifactBuildPacks: %v", err)
	}
	if !strings.Contains(listBuf.String(), projID) || !strings.Contains(listBuf.String(), "field-notes") {
		t.Fatalf("unexpected list output:\n%s", listBuf.String())
	}

	// Missing --scope must fail even when only one pack exists.
	dest := filepath.Join(t.TempDir(), "out")
	if err := getArtifactBuildPack(context.Background(), svc, &bytes.Buffer{}, projID, "field-notes@1.0.0", "", dest, false); err == nil {
		t.Fatal("expected error when --scope is omitted")
	}

	// Explicit --scope project materializes source/ and prints resolved project UUID + digest.
	var getBuf bytes.Buffer
	if err := getArtifactBuildPack(context.Background(), svc, &getBuf, projID, "field-notes@1.0.0", "project", dest, false); err != nil {
		t.Fatalf("getArtifactBuildPack: %v", err)
	}
	if svc.gotScope != "project" || svc.gotProj != projID {
		t.Fatalf("unexpected scope/proj: %q / %q", svc.gotScope, svc.gotProj)
	}
	if !strings.Contains(getBuf.String(), projID) || !strings.Contains(getBuf.String(), parsed.Digest) {
		t.Fatalf("expected project UUID and digest in output:\n%s", getBuf.String())
	}
	if _, err := os.Stat(filepath.Join(dest, "index.html")); err != nil {
		t.Fatalf("expected index.html in dest: %v", err)
	}

	// Existing destination must fail with os.ErrExist.
	if err := getArtifactBuildPack(context.Background(), svc, &bytes.Buffer{}, projID, "field-notes@1.0.0", "project", dest, false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist on existing destination, got %v", err)
	}

	// Server header digest mismatch must fail before materialization.
	svc.digest = strings.Repeat("0", 64)
	dest2 := filepath.Join(t.TempDir(), "out2")
	if err := getArtifactBuildPack(context.Background(), svc, &bytes.Buffer{}, projID, "field-notes@1.0.0", "hub", dest2, false); err == nil {
		t.Fatal("expected digest mismatch error")
	}
	if _, err := os.Stat(dest2); !os.IsNotExist(err) {
		t.Fatal("dest2 must not be created on digest mismatch")
	}
}

func TestArtifactBuildPackCLI_ModeAndPlatformGates(t *testing.T) {
	for _, path := range []string{"artifact.build-pack", "artifact.build-pack.list", "artifact.build-pack.get"} {
		if !agentAllowed[path] {
			t.Errorf("expected %q in agentAllowed", path)
		}
		if windowsAllowed[path] {
			t.Errorf("expected %q hidden on Windows in v1 (absent from windowsAllowed)", path)
		}
	}
}
