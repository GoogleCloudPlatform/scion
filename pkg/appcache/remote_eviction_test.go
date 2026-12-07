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

package appcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

func buildTestAppSnapshot(t *testing.T, stor storage.Storage, hubID, appName string, extraFiles map[string]struct {
	content string
	mode    os.FileMode
}) *appsnapshot.BuildResult {
	t.Helper()
	srcDir := t.TempDir()
	mustWrite := func(rel, content string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("scion-project.yaml", fmt.Sprintf(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: %s
  version: 0.1.0
application:
  mountName: %s
`, appName, appName), 0o644)
	for rel, f := range extraFiles {
		mustWrite(rel, f.content, f.mode)
	}
	bundle, idx, err := projectbundle.ReadSourceDir(srcDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	built, err := appsnapshot.BuildAndStore(context.Background(), stor, hubID, bundle, idx)
	if err != nil {
		t.Fatalf("BuildAndStore: %v", err)
	}
	return built
}

type pagedTestFetcher struct {
	manifest  *appsnapshot.Manifest
	blobURLs  map[string]string
	pageCalls atomic.Int32
}

func (f *pagedTestFetcher) GetSnapshotManifestPage(_ context.Context, digest string, page, pageSize int) (*RemoteManifestPage, error) {
	f.pageCalls.Add(1)
	seen := make(map[string]bool)
	var hashes []string
	for _, e := range f.manifest.Entries {
		if !seen[e.SHA256] {
			seen[e.SHA256] = true
			hashes = append(hashes, e.SHA256)
		}
	}
	sort.Strings(hashes)

	total := len(hashes)
	totalPages := (total + pageSize - 1) / pageSize
	if totalPages == 0 {
		totalPages = 1
	}
	start := (page - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	blobs := make([]RemoteBlobInfo, 0, end-start)
	for _, h := range hashes[start:end] {
		blobs = append(blobs, RemoteBlobInfo{
			SHA256: h,
			URL:    f.blobURLs[h],
		})
	}
	return &RemoteManifestPage{
		Digest:     digest,
		Manifest:   f.manifest,
		Blobs:      blobs,
		Page:       page,
		PageSize:   pageSize,
		TotalBlobs: total,
		TotalPages: totalPages,
		HasMore:    page < totalPages,
	}, nil
}

// TestRemoteSource_AC2_MultiBrokerByteIdenticalTrees verifies AC-2: two
// independent brokers hydrating the same snapshot over HTTP using paginated
// download URLs produce the exact same digest and byte-identical trees.
func TestRemoteSource_AC2_MultiBrokerByteIdenticalTrees(t *testing.T) {
	ctx := context.Background()
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	built := buildTestAppSnapshot(t, stor, "hub-ac2", "multi-broker-app", map[string]struct {
		content string
		mode    os.FileMode
	}{
		"bin/tool":         {content: "#!/bin/sh\necho hi\n", mode: 0o755},
		"scripts/setup.sh": {content: "#!/bin/sh\nexit 0\n", mode: 0o755},
		"files/a.txt":      {content: "alpha payload\n", mode: 0o644},
		"files/b.txt":      {content: "beta payload\n", mode: 0o644},
		"files/c.txt":      {content: "gamma payload\n", mode: 0o644},
	})

	// Serve blobs over HTTP to simulate remote signed URLs / Hub proxy URLs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sha := strings.TrimPrefix(r.URL.Path, "/blobs/")
		rc, _, dlErr := stor.Download(r.Context(), appsnapshot.BlobStoragePath("hub-ac2", sha))
		if dlErr != nil {
			http.NotFound(w, r)
			return
		}
		defer func() { _ = rc.Close() }()
		_, _ = io.Copy(w, rc)
	}))
	defer srv.Close()

	blobURLs := make(map[string]string)
	for _, e := range built.Manifest.Entries {
		blobURLs[e.SHA256] = srv.URL + "/blobs/" + e.SHA256
	}

	hydrateBroker := func(t *testing.T) (string, int32) {
		t.Helper()
		cache, err := New(filepath.Join(t.TempDir(), "apps"), DefaultMaxBytes)
		if err != nil {
			t.Fatalf("New cache: %v", err)
		}
		t.Cleanup(func() { _ = makeTreeWritable(cache.BaseDir()) })

		fetcher := &pagedTestFetcher{manifest: built.Manifest, blobURLs: blobURLs}
		src := &RemoteSource{
			Fetcher:         fetcher,
			PageSize:        2, // force pagination across multiple pages
			PlainHTTPClient: srv.Client(),
		}
		dir, err := cache.EnsureSnapshot(ctx, built.Digest, "agent-1", src)
		if err != nil {
			t.Fatalf("EnsureSnapshot: %v", err)
		}
		return dir, fetcher.pageCalls.Load()
	}

	dir1, pages1 := hydrateBroker(t)
	dir2, pages2 := hydrateBroker(t)
	if pages1 < 2 || pages2 < 2 {
		t.Fatalf("expected multi-page fetch (pages1=%d, pages2=%d)", pages1, pages2)
	}

	// Compare both materialized trees file-for-file and byte-for-byte.
	treeSnapshot := func(root string) map[string][]byte {
		out := make(map[string][]byte)
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return walkErr
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[filepath.ToSlash(rel)] = data
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
		return out
	}

	t1 := treeSnapshot(dir1)
	t2 := treeSnapshot(dir2)
	if len(t1) != len(t2) || len(t1) < 5 {
		t.Fatalf("tree file counts differ or too small: %d vs %d", len(t1), len(t2))
	}
	for k, v1 := range t1 {
		v2, ok := t2[k]
		if !ok {
			t.Fatalf("broker 2 missing file %q", k)
		}
		if !bytes.Equal(v1, v2) {
			t.Fatalf("file %q differs between broker 1 and broker 2", k)
		}
	}
}

// TestCache_AC11_EvictionNeverEvictsLeasedAndReturnsCacheFull verifies AC-11:
// LRU eviction drops unleased snapshots and their unreferenced blobs, never
// evicts leased snapshots, and returns ErrCacheFull when full.
func TestCache_AC11_EvictionNeverEvictsLeasedAndReturnsCacheFull(t *testing.T) {
	ctx := context.Background()
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	// Three snapshots each ~4 KiB.
	pad := func(ch byte, n int) string { return strings.Repeat(string(ch), n) }
	snap1 := buildTestAppSnapshot(t, stor, "hub-evict", "app-one", map[string]struct {
		content string
		mode    os.FileMode
	}{"files/data.bin": {content: pad('A', 4096), mode: 0o644}})
	snap2 := buildTestAppSnapshot(t, stor, "hub-evict", "app-two", map[string]struct {
		content string
		mode    os.FileMode
	}{"files/data.bin": {content: pad('B', 4096), mode: 0o644}})
	snap3 := buildTestAppSnapshot(t, stor, "hub-evict", "app-three", map[string]struct {
		content string
		mode    os.FileMode
	}{"files/data.bin": {content: pad('C', 4096), mode: 0o644}})

	// Budget fits ~2 snapshots (~9 KiB), not 3 (~13 KiB).
	cache, err := New(filepath.Join(t.TempDir(), "apps"), 9*1024)
	if err != nil {
		t.Fatalf("New cache: %v", err)
	}
	t.Cleanup(func() { _ = makeTreeWritable(cache.BaseDir()) })

	src := &LocalStorageSource{Storage: stor, HubID: "hub-evict"}

	dir1, err := cache.EnsureSnapshot(ctx, snap1.Digest, "agent-1", src)
	if err != nil {
		t.Fatalf("EnsureSnapshot(snap1): %v", err)
	}
	// Make snap1 strictly older than snap2 for deterministic LRU ordering.
	oldTime := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(dir1, oldTime, oldTime)

	dir2, err := cache.EnsureSnapshot(ctx, snap2.Digest, "agent-2", src)
	if err != nil {
		t.Fatalf("EnsureSnapshot(snap2): %v", err)
	}

	// Both snap1 and snap2 are leased -> snap3 MUST fail with ErrCacheFull and
	// MUST NOT evict either leased snapshot.
	if _, err := cache.EnsureSnapshot(ctx, snap3.Digest, "agent-3", src); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("EnsureSnapshot(snap3) while full & leased = %v, want ErrCacheFull", err)
	}
	if _, err := os.Stat(dir1); err != nil {
		t.Fatalf("leased snap1 was evicted: %v", err)
	}
	if _, err := os.Stat(dir2); err != nil {
		t.Fatalf("leased snap2 was evicted: %v", err)
	}

	// Reconcile leases: agent-1 is dead, agent-2 is still live.
	dropped, err := cache.ReconcileLeases(map[string]bool{"agent-2": true})
	if err != nil {
		t.Fatalf("ReconcileLeases: %v", err)
	}
	if dropped != 1 {
		t.Fatalf("ReconcileLeases dropped = %d, want 1", dropped)
	}
	if cache.IsLeased(snap1.Digest) {
		t.Fatal("snap1 should be unleased after reconcile")
	}
	if !cache.IsLeased(snap2.Digest) {
		t.Fatal("snap2 should remain leased after reconcile")
	}

	// Now snap3 succeeds by evicting unleased snap1 (and its unreferenced blob),
	// while keeping leased snap2 intact!
	dir3, err := cache.EnsureSnapshot(ctx, snap3.Digest, "agent-3", src)
	if err != nil {
		t.Fatalf("EnsureSnapshot(snap3) after releasing snap1: %v", err)
	}
	if _, err := os.Stat(dir3); err != nil {
		t.Fatalf("snap3 not materialized: %v", err)
	}
	if _, err := os.Stat(dir1); !os.IsNotExist(err) {
		t.Fatalf("expected unleased snap1 to be evicted, stat err=%v", err)
	}
	if _, err := os.Stat(dir2); err != nil {
		t.Fatalf("leased snap2 should not have been evicted: %v", err)
	}

	// Verify snap1's unique data blob was also swept.
	sumA := sha256.Sum256([]byte(pad('A', 4096)))
	if _, err := os.Stat(cache.blobPath(hex.EncodeToString(sumA[:]))); !os.IsNotExist(err) {
		t.Fatalf("expected unreferenced blob of evicted snap1 to be swept, stat err=%v", err)
	}
}

// TestEnsureBlob_RejectsOversizedOrTamperedStream verifies that io.LimitReader
// and SHA-256 verification reject corrupted or oversized remote blob streams.
func TestEnsureBlob_RejectsOversizedOrTamperedStream(t *testing.T) {
	ctx := context.Background()
	cache, err := New(filepath.Join(t.TempDir(), "apps"), DefaultMaxBytes)
	if err != nil {
		t.Fatalf("New cache: %v", err)
	}
	t.Cleanup(func() { _ = makeTreeWritable(cache.BaseDir()) })

	wantData := []byte("expected content")
	sum := sha256.Sum256(wantData)
	shaHex := hex.EncodeToString(sum[:])

	oversized := &stubBlobSource{data: append(append([]byte{}, wantData...), []byte("EXTRA-BYTES")...)}
	cache.mu.Lock()
	err = cache.ensureBlobLocked(ctx, shaHex, int64(len(wantData)), oversized)
	cache.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("expected size mismatch for oversized stream, got %v", err)
	}
	if _, statErr := os.Stat(cache.blobPath(shaHex)); !os.IsNotExist(statErr) {
		t.Fatalf("tampered blob must not be committed to blobs/")
	}

	tampered := &stubBlobSource{data: []byte("corruptedconten!")}
	cache.mu.Lock()
	err = cache.ensureBlobLocked(ctx, shaHex, int64(len(wantData)), tampered)
	cache.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch for tampered stream, got %v", err)
	}
}

type stubBlobSource struct {
	data []byte
}

func (s *stubBlobSource) FetchManifest(context.Context, string) (*appsnapshot.Manifest, error) {
	return nil, errors.New("unused")
}

func (s *stubBlobSource) OpenBlob(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

type headerInjectRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h *headerInjectRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	for k, v := range h.headers {
		cloned.Header.Set(k, v)
	}
	return h.base.RoundTrip(cloned)
}

type staticPageFetcher struct {
	pages map[int]*RemoteManifestPage
	calls atomic.Int32
}

func (f *staticPageFetcher) GetSnapshotManifestPage(_ context.Context, _ string, page, _ int) (*RemoteManifestPage, error) {
	f.calls.Add(1)
	return f.pages[page], nil
}

// TestRemoteSource_OriginIsolationSchemeAndPaginationBounds verifies:
//   - sameOrigin normalizes default HTTP/HTTPS ports and requires http(s) schemes.
//   - Hub-origin blob proxy URLs use AuthHTTPClient while external signed URLs
//     use PlainHTTPClient and never receive Hub Authorization / X-Scion-* headers.
//   - Non-http(s) blob URL schemes are rejected.
//   - Empty/stuck HasMore pages terminate with an error.
func TestRemoteSource_OriginIsolationSchemeAndPaginationBounds(t *testing.T) {
	t.Run("sameOrigin default ports and schemes", func(t *testing.T) {
		if !sameOrigin("http://hub.example.com", "http://hub.example.com:80/api/v1/apps/snapshots/x") {
			t.Fatal("expected http default port :80 equivalence")
		}
		if !sameOrigin("https://hub.example.com:443", "https://hub.example.com/api/v1/apps/snapshots/x") {
			t.Fatal("expected https default port :443 equivalence")
		}
		if sameOrigin("https://hub.example.com", "http://hub.example.com/x") {
			t.Fatal("different schemes must not match")
		}
		if sameOrigin("https://hub.example.com", "https://storage.googleapis.com/bucket/blob") {
			t.Fatal("different hosts must not match")
		}
		if sameOrigin("file:///tmp/hub", "file:///tmp/hub/blob") {
			t.Fatal("non-http(s) schemes must not match")
		}
	})

	t.Run("auth isolation between hub proxy and external signed URL", func(t *testing.T) {
		ctx := context.Background()
		blobData := []byte("blob-payload")
		sum := sha256.Sum256(blobData)
		shaHex := hex.EncodeToString(sum[:])

		var hubSawAuth, hubSawScion bool
		hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hubSawAuth = r.Header.Get("Authorization") == "Bearer hub-secret"
			hubSawScion = r.Header.Get("X-Scion-Broker-ID") == "broker-1"
			_, _ = w.Write(blobData)
		}))
		defer hubSrv.Close()

		var extSawAuth, extSawScion bool
		extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			extSawAuth = r.Header.Get("Authorization") != ""
			extSawScion = r.Header.Get("X-Scion-Broker-ID") != ""
			_, _ = w.Write(blobData)
		}))
		defer extSrv.Close()

		authClient := &http.Client{
			Transport: &headerInjectRoundTripper{
				base: hubSrv.Client().Transport,
				headers: map[string]string{
					"Authorization":     "Bearer hub-secret",
					"X-Scion-Broker-ID": "broker-1",
				},
			},
		}

		// Hub-origin proxy URL receives AuthHTTPClient headers.
		srcHub := &RemoteSource{
			HubOrigin:       hubSrv.URL,
			AuthHTTPClient:  authClient,
			PlainHTTPClient: extSrv.Client(),
			blobURLs:        map[string]string{shaHex: hubSrv.URL + "/proxy"},
		}
		rc, err := srcHub.OpenBlob(ctx, shaHex)
		if err != nil {
			t.Fatalf("OpenBlob(hub): %v", err)
		}
		_, _ = io.ReadAll(rc)
		_ = rc.Close()
		if !hubSawAuth || !hubSawScion {
			t.Fatalf("expected AuthHTTPClient headers on hub origin (auth=%v, scion=%v)", hubSawAuth, hubSawScion)
		}

		// External signed URL uses PlainHTTPClient and never receives Hub auth headers.
		srcExt := &RemoteSource{
			HubOrigin:       hubSrv.URL,
			AuthHTTPClient:  authClient,
			PlainHTTPClient: extSrv.Client(),
			blobURLs:        map[string]string{shaHex: extSrv.URL + "/signed"},
		}
		rc, err = srcExt.OpenBlob(ctx, shaHex)
		if err != nil {
			t.Fatalf("OpenBlob(ext): %v", err)
		}
		_, _ = io.ReadAll(rc)
		_ = rc.Close()
		if extSawAuth || extSawScion {
			t.Fatalf("Hub credentials leaked to external signed URL (auth=%v, scion=%v)", extSawAuth, extSawScion)
		}
	})

	t.Run("non-http(s) blob URL rejected", func(t *testing.T) {
		ctx := context.Background()
		shaHex := strings.Repeat("a", 64)
		for _, badURL := range []string{"file:///etc/passwd", "ftp://example.com/blob", "http:///missing-host"} {
			src := &RemoteSource{
				blobURLs: map[string]string{shaHex: badURL},
			}
			if _, err := src.OpenBlob(ctx, shaHex); err == nil {
				t.Fatalf("expected OpenBlob(%q) to fail", badURL)
			}
		}
	})

	t.Run("stuck empty HasMore page terminates with error", func(t *testing.T) {
		ctx := context.Background()
		shaHex := strings.Repeat("b", 64)
		fetcher := &staticPageFetcher{
			pages: map[int]*RemoteManifestPage{
				2: {Blobs: nil, Page: 2, HasMore: true},
			},
		}
		src := &RemoteSource{
			Fetcher:  fetcher,
			digest:   "sha256:" + strings.Repeat("c", 64),
			blobURLs: map[string]string{},
			nextPage: 2,
			hasMore:  true,
		}
		if _, err := src.OpenBlob(ctx, shaHex); err == nil {
			t.Fatal("expected error when pagination returns empty page with HasMore=true")
		}
		if calls := fetcher.calls.Load(); calls != 1 {
			t.Fatalf("expected pagination to terminate after 1 empty page, got %d calls", calls)
		}
	})
}
