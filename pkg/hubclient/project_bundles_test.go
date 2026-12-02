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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProjectService_ExportAndImport(t *testing.T) {
	wantBytes := []byte("fake-tgz-bytes")
	wantDigest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/proj-1/export":
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("Content-Disposition", `attachment; filename="demo.scion-project.tgz"`)
			w.Header().Set("X-Scion-Bundle-Digest", wantDigest)
			_, _ = w.Write(wantBytes)
		case "/api/v1/projects/import":
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var req ImportProjectBundleRequest
			var gotBundle []byte
			for {
				p, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				b, _ := io.ReadAll(p)
				switch p.FormName() {
				case "request":
					_ = json.Unmarshal(b, &req)
				case "bundle":
					gotBundle = b
				}
			}
			if !bytes.Equal(gotBundle, wantBytes) {
				http.Error(w, "bundle mismatch", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if req.DryRun {
				_ = json.NewEncoder(w).Encode(ImportProjectBundlePlan{
					Digest: wantDigest,
					Name:   "Demo",
					Slug:   "demo",
					Items:  []ImportProjectBundleItem{{ID: "template/coder", Kind: "template", Slug: "coder"}},
				})
				return
			}
			if req.ExpectedDigest != wantDigest {
				http.Error(w, "digest mismatch", http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(ImportProjectBundleResponse{
				Project: &Project{ID: "proj-2", Name: "Demo", Slug: "demo"},
				Digest:  wantDigest,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New client: %v", err)
	}

	exp, err := c.Projects().Export(context.Background(), "proj-1", nil)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if !bytes.Equal(exp.Data, wantBytes) || exp.Digest != wantDigest || exp.Filename != "demo.scion-project.tgz" {
		t.Fatalf("unexpected export result: %+v", exp)
	}

	plan, err := c.Projects().ImportDryRun(context.Background(), ImportProjectBundleRequest{Name: "Demo"}, bytes.NewReader(exp.Data))
	if err != nil {
		t.Fatalf("ImportDryRun: %v", err)
	}
	if plan.Digest != wantDigest || len(plan.Items) != 1 {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	imp, err := c.Projects().Import(context.Background(), ImportProjectBundleRequest{
		Name:           "Demo",
		ExpectedDigest: plan.Digest,
	}, bytes.NewReader(exp.Data))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if imp.Project == nil || imp.Project.ID != "proj-2" {
		t.Fatalf("unexpected import response: %+v", imp)
	}
}
