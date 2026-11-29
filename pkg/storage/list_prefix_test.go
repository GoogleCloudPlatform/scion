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

package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestLocalStorage_ListPrefixAndCreateIfAbsent(t *testing.T) {
	loc, err := NewLocal(Config{
		Provider:  ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	ctx := context.Background()
	zero := int64(0)
	paths := []string{
		"hub-1/trajectories/v1/raw/project=p1/agent=a1/run=r1/claude/s.jsonl/g0-0000000000000000.seg.gz",
		"hub-1/trajectories/v1/raw/project=p1/agent=a1/run=r1/claude/s.jsonl/g0-0000000000000000.seg.gz.manifest.json",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s1.json",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s2.json",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/abc123.pclaude-1.s1.atif.json.gz",
	}
	for _, p := range paths {
		if _, err := loc.Upload(ctx, p, strings.NewReader("payload:"+p), UploadOptions{IfGenerationMatch: &zero}); err != nil {
			t.Fatalf("Upload(%q): %v", p, err)
		}
	}

	// Directory prefix list.
	res, err := loc.List(ctx, ListOptions{Prefix: "hub-1/trajectories/v1/raw/"})
	if err != nil {
		t.Fatalf("List dir prefix: %v", err)
	}
	if len(res.Objects) != 2 {
		t.Fatalf("dir prefix count = %d, want 2: %+v", len(res.Objects), res.Objects)
	}

	// Partial filename prefix list (matching GCS string-prefix semantics).
	res, err = loc.List(ctx, ListOptions{Prefix: "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.p"})
	if err != nil {
		t.Fatalf("List partial prefix: %v", err)
	}
	if len(res.Objects) != 2 {
		t.Fatalf("partial prefix count = %d, want 2: %+v", len(res.Objects), res.Objects)
	}

	// Dir-named prefix without trailing slash must match both the directory and
	// sibling directories sharing that prefix (matching GCS string-prefix semantics).
	if _, err := loc.Upload(ctx, "sib/foo/a.txt", strings.NewReader("a"), UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("Upload sib/foo/a.txt: %v", err)
	}
	if _, err := loc.Upload(ctx, "sib/foobar/b.txt", strings.NewReader("b"), UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("Upload sib/foobar/b.txt: %v", err)
	}
	sibRes, err := loc.List(ctx, ListOptions{Prefix: "sib/foo"})
	if err != nil {
		t.Fatalf("List sib/foo: %v", err)
	}
	if len(sibRes.Objects) != 2 {
		t.Fatalf("List(sib/foo) count = %d, want 2: %+v", len(sibRes.Objects), sibRes.Objects)
	}
	sibDirRes, err := loc.List(ctx, ListOptions{Prefix: "sib/foo/"})
	if err != nil {
		t.Fatalf("List sib/foo/: %v", err)
	}
	if len(sibDirRes.Objects) != 1 || sibDirRes.Objects[0].Name != "sib/foo/a.txt" {
		t.Fatalf("List(sib/foo/) = %+v, want only sib/foo/a.txt", sibDirRes.Objects)
	}

	// Pagination across partial prefix.
	page1, err := loc.List(ctx, ListOptions{
		Prefix:     "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.p",
		MaxResults: 1,
	})
	if err != nil {
		t.Fatalf("List page 1: %v", err)
	}
	if len(page1.Objects) != 1 || page1.NextOffset == "" {
		t.Fatalf("page1 = %+v, want 1 object and NextOffset", page1)
	}
	page2, err := loc.List(ctx, ListOptions{
		Prefix:      "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.p",
		MaxResults:  1,
		StartOffset: page1.NextOffset,
	})
	if err != nil {
		t.Fatalf("List page 2: %v", err)
	}
	if len(page2.Objects) != 1 || page2.NextOffset != "" {
		t.Fatalf("page2 = %+v, want 1 object and empty NextOffset", page2)
	}

	// Create-if-absent conflict + read-existing hash verification.
	target := paths[2]
	_, err = loc.Upload(ctx, target, strings.NewReader("different"), UploadOptions{IfGenerationMatch: &zero})
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("duplicate Upload err = %v, want ErrPreconditionFailed", err)
	}
	rc, _, err := loc.Download(ctx, target)
	if err != nil {
		t.Fatalf("Download existing: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	wantHash := sha256.Sum256([]byte("payload:" + target))
	gotHash := sha256.Sum256(got)
	if hex.EncodeToString(gotHash[:]) != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("existing hash mismatch: got %x want %x", gotHash, wantHash)
	}
}

// TestLocalStorage_ListLexicalFullPathOrderPagination verifies that
// LocalStorage.List returns objects and delimiter prefixes in strict UTF-8
// lexicographic full-path order (matching GCS) before applying StartOffset and
// MaxResults, including sibling-prefix layouts where filepath.Walk order
// diverges from lexical order (e.g. "-workspace" vs "-workspace-sub",
// "<sess>/subagents/..." vs "<sess>.jsonl", and "p" vs "p-2" vs "p.3").
func TestLocalStorage_ListLexicalFullPathOrderPagination(t *testing.T) {
	loc, err := NewLocal(Config{
		Provider:  ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	ctx := context.Background()
	zero := int64(0)
	paths := []string{
		"hub/trajectories/v1/raw/project=p/agent=dev/run=r/claude/-workspace/s1.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p/agent=dev/run=r/claude/-workspace/s1/subagents/a.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p/agent=dev/run=r/claude/-workspace-sub/s2.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p/agent=dev-2/run=r-2/claude/-workspace/s1.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p/agent=dev.x/run=r.3/claude/-workspace/s1.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p-2/agent=dev/run=r/claude/-workspace/s1.jsonl/g0-0000000000000000.seg.gz",
		"hub/trajectories/v1/raw/project=p.3/agent=dev/run=r/claude/-workspace/s1.jsonl/g0-0000000000000000.seg.gz",
	}
	for _, p := range paths {
		if _, err := loc.Upload(ctx, p, strings.NewReader("x"), UploadOptions{IfGenerationMatch: &zero}); err != nil {
			t.Fatalf("Upload(%q): %v", p, err)
		}
	}

	wantFlat := append([]string(nil), paths...)
	sort.Strings(wantFlat)

	for pageSize := 1; pageSize <= len(wantFlat)+1; pageSize++ {
		var got []string
		startOffset := ""
		for {
			res, err := loc.List(ctx, ListOptions{
				Prefix:      "hub/trajectories/v1/raw/",
				MaxResults:  pageSize,
				StartOffset: startOffset,
			})
			if err != nil {
				t.Fatalf("flat List(pageSize=%d, startOffset=%q): %v", pageSize, startOffset, err)
			}
			for _, obj := range res.Objects {
				got = append(got, obj.Name)
			}
			if res.NextOffset == "" {
				break
			}
			if res.NextOffset == startOffset {
				t.Fatalf("flat List(pageSize=%d) stalled at StartOffset=%q", pageSize, startOffset)
			}
			startOffset = res.NextOffset
		}
		if len(got) != len(wantFlat) {
			t.Fatalf("flat pageSize=%d: got %d objects, want %d\ngot:  %v\nwant: %v", pageSize, len(got), len(wantFlat), got, wantFlat)
		}
		for i := range wantFlat {
			if got[i] != wantFlat[i] {
				t.Fatalf("flat pageSize=%d idx=%d: got %q, want %q", pageSize, i, got[i], wantFlat[i])
			}
		}
	}

	wantPrefixes := []string{
		"hub/trajectories/v1/raw/project=p-2/",
		"hub/trajectories/v1/raw/project=p.3/",
		"hub/trajectories/v1/raw/project=p/",
	}
	for pageSize := 1; pageSize <= len(wantPrefixes)+1; pageSize++ {
		var got []string
		startOffset := ""
		for {
			res, err := loc.List(ctx, ListOptions{
				Prefix:      "hub/trajectories/v1/raw/",
				Delimiter:   "/",
				MaxResults:  pageSize,
				StartOffset: startOffset,
			})
			if err != nil {
				t.Fatalf("delim List(pageSize=%d, startOffset=%q): %v", pageSize, startOffset, err)
			}
			got = append(got, res.Prefixes...)
			if res.NextOffset == "" {
				break
			}
			if res.NextOffset == startOffset {
				t.Fatalf("delim List(pageSize=%d) stalled at StartOffset=%q", pageSize, startOffset)
			}
			startOffset = res.NextOffset
		}
		if len(got) != len(wantPrefixes) {
			t.Fatalf("delim pageSize=%d: got %v, want %v", pageSize, got, wantPrefixes)
		}
		for i := range wantPrefixes {
			if got[i] != wantPrefixes[i] {
				t.Fatalf("delim pageSize=%d idx=%d: got %q, want %q", pageSize, i, got[i], wantPrefixes[i])
			}
		}
	}
}

func TestGCSStorage_ListPrefixAndCreateIfAbsentReadExisting(t *testing.T) {
	var (
		mu      sync.Mutex
		objects = map[string][]byte{
			"hub-1/trajectories/v1/raw/project=p1/agent=a1/run=r1/claude/s.jsonl/g0-0000000000000000.seg.gz":               []byte("seg-bytes"),
			"hub-1/trajectories/v1/raw/project=p1/agent=a1/run=r1/claude/s.jsonl/g0-0000000000000000.seg.gz.manifest.json": []byte(`{"schema_version":"1"}`),
			"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s1.json":                             []byte(`{"schema_version":1}`),
		}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		// List objects: GET /storage/v1/b/{bucket}/o
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/o") {
			prefix := r.URL.Query().Get("prefix")
			startOffset := r.URL.Query().Get("startOffset")
			var names []string
			for name := range objects {
				if prefix != "" && !strings.HasPrefix(name, prefix) {
					continue
				}
				if startOffset != "" && name < startOffset {
					continue
				}
				names = append(names, name)
			}
			sort.Strings(names)
			type gcsItem struct {
				Name       string `json:"name"`
				Size       string `json:"size"`
				Generation string `json:"generation"`
			}
			items := make([]gcsItem, 0, len(names))
			for _, n := range names {
				items = append(items, gcsItem{
					Name:       n,
					Size:       strconv.Itoa(len(objects[n])),
					Generation: "1",
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Upload with ifGenerationMatch=0: POST /upload/storage/v1/b/{bucket}/o
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/upload/") {
			name := r.URL.Query().Get("name")
			ifGen := r.URL.Query().Get("ifGenerationMatch")
			if ifGen == "0" {
				if _, exists := objects[name]; exists {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = w.Write([]byte(`{"error":{"code":412,"message":"Precondition Failed"}}`))
					return
				}
			}
			body, _ := io.ReadAll(r.Body)
			objects[name] = body
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":       name,
				"size":       strconv.Itoa(len(body)),
				"generation": "1",
			})
			return
		}

		// Object metadata or media GET.
		if r.Method == http.MethodGet {
			var objName string
			isMedia := r.URL.Query().Get("alt") == "media"
			if idx := strings.Index(r.URL.Path, "/o/"); idx >= 0 {
				raw := r.URL.Path[idx+3:]
				decoded, err := url.PathUnescape(raw)
				if err == nil {
					objName = decoded
				}
			} else if strings.HasPrefix(r.URL.Path, "/") {
				// XML API read path: /<bucket>/<object-name>
				trimmed := strings.TrimPrefix(r.URL.Path, "/")
				if _, rest, ok := strings.Cut(trimmed, "/"); ok {
					objName = rest
					isMedia = true
				}
			}
			data, ok := objects[objName]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if isMedia {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				_, _ = w.Write(data)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":       objName,
				"size":       strconv.Itoa(len(data)),
				"generation": "1",
			})
			return
		}

		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)

	gcs := newFakeGCS(t, srv)
	ctx := context.Background()

	// List by prefix.
	res, err := gcs.List(ctx, ListOptions{Prefix: "hub-1/trajectories/v1/raw/"})
	if err != nil {
		t.Fatalf("GCS List: %v", err)
	}
	if len(res.Objects) != 2 {
		t.Fatalf("GCS List count = %d, want 2", len(res.Objects))
	}

	// Create-if-absent returns ErrPreconditionFailed on existing object.
	zero := int64(0)
	const existingPath = "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s1.json"
	_, err = gcs.Upload(ctx, existingPath, bytes.NewReader([]byte(`{"different":true}`)), UploadOptions{
		ContentType:       "application/json",
		IfGenerationMatch: &zero,
		Idempotent:        true,
	})
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("GCS create-if-absent err = %v, want ErrPreconditionFailed", err)
	}

	// Read-existing succeeds and returns original bytes for hash comparison.
	rc, _, err := gcs.Download(ctx, existingPath)
	if err != nil {
		t.Fatalf("GCS Download existing: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != `{"schema_version":1}` {
		t.Fatalf("existing bytes = %q, want %q", string(got), `{"schema_version":1}`)
	}
}
