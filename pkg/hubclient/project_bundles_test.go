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

func TestProjectService_ExportInventoryAndImportChecklist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/proj-1/export-inventory":
			if r.Method != http.MethodGet {
				http.Error(w, "wrong method", http.StatusMethodNotAllowed)
				return
			}
			excludes := r.URL.Query()["exclude"]
			if len(excludes) != 1 || excludes[0] != "template/coder" {
				http.Error(w, "missing exclude query param", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ExportProjectBundleInventory{
				MetadataDefaults: ExportProjectBundleMetadataDefaults{Name: "demo", DisplayName: "Demo"},
				Items: []ExportProjectBundleInventoryItem{
					{ID: "template/coder", Kind: "template", Slug: "coder", Mode: "full", DefaultSelected: true, Selected: false},
				},
				Warnings: []string{"deselecting template/coder clears setting/defaultTemplate"},
			})
		case "/api/v1/projects/proj-1/import-checklist":
			if r.Method != http.MethodGet {
				http.Error(w, "wrong method", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ImportProjectBundleChecklistResponse{
				Checklist: []ImportProjectBundleChecklistItem{
					{Kind: "secret", Key: "OPENAI_API_KEY", SecretType: "environment"},
				},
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

	inv, err := c.Projects().ExportInventory(context.Background(), "proj-1", &ProjectBundleSelection{
		Exclude: []string{"template/coder"},
	})
	if err != nil {
		t.Fatalf("ExportInventory: %v", err)
	}
	if inv.MetadataDefaults.Name != "demo" || len(inv.Items) != 1 || len(inv.Warnings) != 1 {
		t.Fatalf("unexpected inventory: %+v", inv)
	}

	cl, err := c.Projects().ImportChecklist(context.Background(), "proj-1")
	if err != nil {
		t.Fatalf("ImportChecklist: %v", err)
	}
	if cl.Checklist[0].Key != "OPENAI_API_KEY" {
		t.Fatalf("unexpected checklist: %+v", cl)
	}
}

func TestProjectService_ImportRemoteURL(t *testing.T) {
	wantURL := "https://github.com/acme/bundles/tree/main/web-team"
	wantDigest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	wantCommit := "1111111111111111111111111111111111111111"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/projects/import" {
			http.NotFound(w, r)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			http.Error(w, "expected application/json, got "+ct, http.StatusBadRequest)
			return
		}
		var req ImportProjectBundleRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.SourceURL != wantURL {
			http.Error(w, "unexpected sourceUrl: "+req.SourceURL, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.DryRun {
			_ = json.NewEncoder(w).Encode(ImportProjectBundlePlan{
				Digest:       wantDigest,
				SourceCommit: wantCommit,
				Name:         "Web Team",
				Slug:         "web-team",
				Items:        []ImportProjectBundleItem{{ID: "template/coder", Kind: "template", Slug: "coder"}},
			})
			return
		}
		if req.ExpectedDigest != wantDigest || req.ExpectedSourceCommit != wantCommit {
			http.Error(w, "pin mismatch", http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ImportProjectBundleResponse{
			Project:      &Project{ID: "proj-remote", Name: "Web Team", Slug: "web-team"},
			Digest:       wantDigest,
			SourceCommit: wantCommit,
		})
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New client: %v", err)
	}

	plan, err := c.Projects().ImportDryRun(context.Background(), ImportProjectBundleRequest{
		SourceURL: wantURL,
	}, nil)
	if err != nil {
		t.Fatalf("ImportDryRun(sourceUrl): %v", err)
	}
	if plan.Digest != wantDigest || plan.SourceCommit != wantCommit {
		t.Fatalf("unexpected remote plan: %+v", plan)
	}

	imp, err := c.Projects().Import(context.Background(), ImportProjectBundleRequest{
		SourceURL:            wantURL,
		ExpectedDigest:       plan.Digest,
		ExpectedSourceCommit: plan.SourceCommit,
	}, nil)
	if err != nil {
		t.Fatalf("Import(sourceUrl): %v", err)
	}
	if imp.Project == nil || imp.Project.ID != "proj-remote" || imp.SourceCommit != wantCommit {
		t.Fatalf("unexpected remote import response: %+v", imp)
	}

	if _, err := c.Projects().ImportDryRun(context.Background(), ImportProjectBundleRequest{
		SourceURL: wantURL,
	}, bytes.NewReader([]byte("nope"))); err == nil {
		t.Fatal("expected error when both sourceUrl and bundle reader are passed")
	}

	if _, err := c.Projects().ImportDryRun(context.Background(), ImportProjectBundleRequest{}, nil); err == nil {
		t.Fatal("expected error when neither sourceUrl nor bundle reader is passed")
	}
}
