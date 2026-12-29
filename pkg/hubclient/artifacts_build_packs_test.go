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

package hubclient

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

func TestArtifactService_BuildPacks_RealHTTP(t *testing.T) {
	wantArchive := []byte{0x1f, 0x8b, 0x08, 0x00, 'p', 'a', 'c', 'k', '-', 'b', 'y', 't', 'e', 's'}
	wantDigest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/proj-1/artifact-build-packs":
			if r.URL.Query().Get("scope") != "hub" || r.URL.Query().Get("kind") != "review" {
				t.Errorf("unexpected query: %s", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"packs":[{"scope":"hub","id":"review-report","version":"1.0.0","title":"Review Report","kind":"review","entry":"index.html","digest":"` + wantDigest + `"}]}`))
		case "/api/v1/projects/proj-1/artifact-build-packs/hub/review-report/1.0.0/source":
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("X-Scion-Pack-Digest", wantDigest)
			w.Header().Set("ETag", `"`+wantDigest+`"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(wantArchive)
		case "/api/v1/projects/proj-1/artifact-build-packs/project/missing/1.0.0/source":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"build pack not found"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx := context.Background()

	listResp, err := client.Artifacts().ListBuildPacks(ctx, "proj-1", &ListArtifactBuildPacksOptions{
		Scope: "hub",
		Kind:  "review",
	})
	if err != nil {
		t.Fatalf("ListBuildPacks: %v", err)
	}
	if len(listResp.Packs) != 1 || listResp.Packs[0].ID != "review-report" {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	raw, digest, err := client.Artifacts().DownloadBuildPackSource(ctx, "proj-1", "hub", "review-report", "1.0.0")
	if err != nil {
		t.Fatalf("DownloadBuildPackSource 200: %v", err)
	}
	if !bytes.Equal(raw, wantArchive) {
		t.Fatalf("archive mismatch: got %x, want %x", raw, wantArchive)
	}
	if digest != wantDigest {
		t.Fatalf("digest mismatch: got %q, want %q", digest, wantDigest)
	}

	_, _, err = client.Artifacts().DownloadBuildPackSource(ctx, "proj-1", "project", "missing", "1.0.0")
	if err == nil {
		t.Fatal("expected error for 404 build-pack source")
	}
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *apiclient.APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("expected status 404, got %d", apiErr.StatusCode)
	}
}
