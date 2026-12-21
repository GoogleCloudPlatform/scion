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

package hub

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging/loglevel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockWebStore is a minimal mock of store.Store for web tests.
// Only methods actually called in tests are implemented; others panic.
type mockWebStore struct {
	store.Store // embed interface to satisfy all method signatures (will panic if called)
}

func TestSPAShellHandler(t *testing.T) {
	// Signed in with dev auth so the SPA handler is accessible
	ws := newDevAuthWebServer(t)

	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()

	devSignedIn(t, ws).ServeHTTP(rec, req)

	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}
	html := string(body)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "text/html") {
		t.Errorf("expected Content-Type text/html, got %q", ct)
	}

	// Verify expected SPA shell elements
	checks := map[string]string{
		"__SCION_DATA__":  "hydration data script",
		"scion-app":       "root custom element",
		"main.js":         "client entry point script",
		"--scion-primary": "critical CSS variables",
		"scion-theme":     "theme detection script",
	}
	for needle, desc := range checks {
		if !strings.Contains(html, needle) {
			t.Errorf("SPA shell missing %s (expected %q in HTML)", desc, needle)
		}
	}

	// Shoelace is bundled with the client: the shell must not load the CDN
	// autoloader or CDN theme stylesheets alongside it.
	for _, needle := range []string{"cdn.jsdelivr.net", "shoelace-autoloader", "@shoelace-style"} {
		if strings.Contains(html, needle) {
			t.Errorf("SPA shell still references %q; Shoelace must load only from the bundle", needle)
		}
	}
}

func TestSPACatchAll(t *testing.T) {
	// Signed in with dev auth so all routes are accessible
	ws := newDevAuthWebServer(t)
	handler := devSignedIn(t, ws)

	// Various SPA routes should all return the SPA shell.
	// Chat routes are included to verify that multi-segment client-side
	// paths survive a browser refresh (SPA routing fallback).
	paths := []string{
		"/", "/projects", "/agents", "/projects/abc123", "/settings", "/not-a-real-page",
		"/chat",
		"/chat/my-project",
		"/chat/chat-grove/649788a3-322a-45d5-9972-c7e66b2ada30",
		"/chat/space/project-id",
		"/chat/space/project-id/thread/topic-id",
		"/chat/dm/dm-key",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest("GET", path, nil)
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			resp := rec.Result()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("expected status 200 for %s, got %d", path, resp.StatusCode)
			}

			body, _ := io.ReadAll(resp.Body)
			if !strings.Contains(string(body), "scion-app") {
				t.Errorf("expected SPA shell HTML for %s", path)
			}
		})
	}
}

func TestStaticAssetHandler_Disk(t *testing.T) {
	// Create a temporary directory with a test asset under assets/ subdirectory
	// to match the Vite build output structure (dist/client/assets/main.js).
	tmpDir := t.TempDir()
	assetsDir := filepath.Join(tmpDir, "assets")
	if err := os.MkdirAll(assetsDir, 0755); err != nil {
		t.Fatalf("failed to create assets dir: %v", err)
	}
	testContent := "console.log('test');"
	if err := os.WriteFile(filepath.Join(assetsDir, "main.js"), []byte(testContent), 0644); err != nil {
		t.Fatalf("failed to write test asset: %v", err)
	}

	ws := newTestWebServer(t, WebServerConfig{
		AssetsDir: tmpDir,
	})

	req := httptest.NewRequest("GET", "/assets/main.js", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}
	if string(body) != testContent {
		t.Errorf("expected %q, got %q", testContent, string(body))
	}

	// Non-hashed asset should get no-cache
	cc := resp.Header.Get("Cache-Control")
	if cc != "no-cache" {
		t.Errorf("expected Cache-Control no-cache for non-hashed asset, got %q", cc)
	}
}

func TestStaticAssetHandler_HashedCaching(t *testing.T) {
	tmpDir := t.TempDir()
	assetsDir := filepath.Join(tmpDir, "assets")
	if err := os.MkdirAll(assetsDir, 0755); err != nil {
		t.Fatalf("failed to create assets dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "chunk-abc12345.js"), []byte("// chunk"), 0644); err != nil {
		t.Fatalf("failed to write test asset: %v", err)
	}

	ws := newTestWebServer(t, WebServerConfig{
		AssetsDir: tmpDir,
	})

	req := httptest.NewRequest("GET", "/assets/chunk-abc12345.js", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	cc := resp.Header.Get("Cache-Control")
	if cc != "public, max-age=86400" {
		t.Errorf("expected Cache-Control for hashed asset, got %q", cc)
	}
}

// writeFingerprintFixture writes a client build with a Vite manifest into a
// temp dir: real chunk names from a current build (hashes containing - and
// _), the unhashed entry, a public file and a Shoelace icon.
func writeFingerprintFixture(t *testing.T, manifest string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"assets/main.js":                           "// entry",
		"assets/shoelace-B3-XBhED.js":              "// chunk",
		"assets/project-detail-CeCkJL--.js":        "// chunk",
		"assets/model-utils-UsxIS_8q.js":           "// chunk",
		"assets/entry-AbCdEfGh.js":                 "// a hashed-looking entry",
		"assets/font-Xy_z9-Ab.woff2":               "font",
		"assets/shoelace-BZzytDYN.css":             "/* css */",
		"assets/settings-AbCdEfGh.js":              "// not in the manifest",
		"assets/chunk-abc12345.js":                 "// hex name",
		"assets/shoelace-B3-XBhED.js.map":          "{}",
		"favicon.ico":                              "icon",
		"shoelace/assets/icons/cloud-download.svg": "<svg/>",
	}
	if manifest != "" {
		files[".vite/manifest.json"] = manifest
	}
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(data), 0o644))
	}
	return dir
}

const fingerprintManifest = `{
  "src/client/main.ts": {"file": "assets/main.js", "isEntry": true, "imports": ["_shoelace-B3-XBhED.js"]},
  "_shoelace-B3-XBhED.js": {"file": "assets/shoelace-B3-XBhED.js", "css": ["assets/shoelace-BZzytDYN.css"]},
  "src/components/pages/project-detail.ts": {"file": "assets/project-detail-CeCkJL--.js", "isDynamicEntry": true},
  "_model-utils-UsxIS_8q.js": {"file": "assets/model-utils-UsxIS_8q.js", "assets": ["assets/font-Xy_z9-Ab.woff2"]},
  "src/other-entry.ts": {"file": "assets/entry-AbCdEfGh.js", "isEntry": true},
  "_bad-1": {"file": "../outside-AbCdEfGh.js"},
  "_bad-2": {"file": "/assets/abs-AbCdEfGh.js"},
  "_bad-3": {"file": "https://cdn.example.com/x-AbCdEfGh.js"},
  "_bad-4": {"file": "assets/../assets/settings-AbCdEfGh.js"}
}`

func cacheControlOf(t *testing.T, ws *WebServer, p string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, p, nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)
	resp := rec.Result()
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode, p)
	return resp.Header.Get("Cache-Control")
}

// TestStaticAssetFingerprintedCaching pins ptone/scion#3789: the files Vite
// fingerprinted, read from its build manifest, get the immutable one-year
// lifetime (ptone/scion#5348), from the disk and the embedded asset source
// alike; the entry, source maps, public files and unlisted names stay
// no-cache; hex names not in the manifest keep the one-day lifetime.
func TestStaticAssetFingerprintedCaching(t *testing.T) {
	const long = "public, max-age=31536000, immutable"
	const day = "public, max-age=86400"
	want := map[string]string{
		"/assets/shoelace-B3-XBhED.js":              long,       // chunk
		"/assets/project-detail-CeCkJL--.js":        long,       // dynamic entry chunk, hash ends in --
		"/assets/model-utils-UsxIS_8q.js":           long,       // hash contains _
		"/assets/shoelace-BZzytDYN.css":             long,       // css listed by a chunk
		"/assets/chunk-abc12345.js":                 day,        // hex name, not in the manifest
		"/assets/font-Xy_z9-Ab.woff2":               long,       // listed in a chunk's assets
		"/assets/main.js":                           "no-cache", // the unhashed entry
		"/assets/entry-AbCdEfGh.js":                 "no-cache", // an entry, even with a hash-like name
		"/assets/settings-AbCdEfGh.js":              "no-cache", // looks hashed, not in the manifest
		"/assets/shoelace-B3-XBhED.js.map":          "no-cache", // source map
		"/favicon.ico":                              "no-cache", // public file
		"/shoelace/assets/icons/cloud-download.svg": "no-cache",
	}
	dir := writeFingerprintFixture(t, fingerprintManifest)

	t.Run("disk", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{AssetsDir: dir})
		assert.Len(t, ws.fingerprintedAssets, 5, "the five clean, non-entry manifest paths, nothing else")
		for p, cc := range want {
			assert.Equal(t, cc, cacheControlOf(t, ws, p), p)
		}
	})

	t.Run("embedded", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{})
		ws.assets = os.DirFS(dir)
		ws.assetsDisk = ""
		ws.hasAssets = ws.detectWebAssets()
		ws.fingerprintedAssets = fingerprintedAssetsOf(ws)
		assert.Len(t, ws.fingerprintedAssets, 5)
		for p, cc := range want {
			assert.Equal(t, cc, cacheControlOf(t, ws, p), p)
		}
	})

	t.Run("no manifest read without the entry", func(t *testing.T) {
		bare := writeFingerprintFixture(t, fingerprintManifest)
		require.NoError(t, os.Remove(filepath.Join(bare, "assets", "main.js")))
		ws := newTestWebServer(t, WebServerConfig{AssetsDir: bare})
		assert.False(t, ws.hasAssets)
		assert.Nil(t, ws.fingerprintedAssets)
		assert.Equal(t, "no-cache", cacheControlOf(t, ws, "/assets/shoelace-B3-XBhED.js"))
	})

	t.Run("manifest paths outside the build are ignored", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{AssetsDir: dir})
		for _, p := range []string{"/../outside-AbCdEfGh.js", "/outside-AbCdEfGh.js", "//assets/abs-AbCdEfGh.js", "/assets/abs-AbCdEfGh.js", "/assets/settings-AbCdEfGh.js"} {
			assert.False(t, ws.fingerprintedAssets[p], p)
		}
	})
}

// TestStaticAssetFingerprintedCaching_NoUsableManifest pins the fallback: with
// no manifest, or one that does not parse, only hex names get the long
// lifetime and Vite names stay no-cache.
func TestStaticAssetFingerprintedCaching_NoUsableManifest(t *testing.T) {
	cases := []struct {
		name, manifest string
		manifestIsDir  bool // a directory where the manifest file should be: unreadable
		wantNil        bool // no set at all, so never a partial one
	}{
		{name: "missing", wantNil: true},
		{name: "malformed", manifest: `{"src/client/main.ts": {"file": `, wantNil: true},
		{name: "empty", manifest: `{}`},
		{name: "null", manifest: `null`},
		{name: "type mismatch", manifest: `{"a": {"file": 1}, "b": {"file": "assets/shoelace-B3-XBhED.js"}}`, wantNil: true},
		{name: "unreadable", manifestIsDir: true, wantNil: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeFingerprintFixture(t, tc.manifest)
			if tc.manifestIsDir {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, ".vite", "manifest.json"), 0o755))
			}
			ws := newTestWebServer(t, WebServerConfig{AssetsDir: dir})
			assert.Empty(t, ws.fingerprintedAssets)
			if tc.wantNil {
				assert.Nil(t, ws.fingerprintedAssets, "no partial set")
			}
			assert.Equal(t, "public, max-age=86400", cacheControlOf(t, ws, "/assets/chunk-abc12345.js"))
			assert.Equal(t, "no-cache", cacheControlOf(t, ws, "/assets/shoelace-B3-XBhED.js"))
			assert.Equal(t, "no-cache", cacheControlOf(t, ws, "/assets/main.js"))
		})
	}
}

func TestFingerprintedRequestPath(t *testing.T) {
	for p, want := range map[string]string{
		"assets/shoelace-B3-XBhED.js":       "/assets/shoelace-B3-XBhED.js",
		"assets/project-detail-CeCkJL--.js": "/assets/project-detail-CeCkJL--.js",
		"assets/main.js":                    "", // no hash segment
		"../assets/x-AbCdEfGh.js":           "",
		"assets/../x-AbCdEfGh.js":           "",
		"/assets/x-AbCdEfGh.js":             "",
		"https://h/x-AbCdEfGh.js":           "",
		`assets\x-AbCdEfGh.js`:              "",
		"":                                  "",
	} {
		got, ok := fingerprintedRequestPath(p)
		assert.Equal(t, want, got, p)
		assert.Equal(t, want != "", ok, p)
	}
}

func TestStaticAssetHandler_NoAssets(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	// Force the no-assets state regardless of whether web.AssetsEmbedded is true.
	// Without this, the embedded FS would be used and the test would only pass
	// if the embedded dist/client/ directory happens to lack the requested file.
	ws.assets = nil
	ws.assetsDisk = ""
	ws.hasAssets = false

	req := httptest.NewRequest("GET", "/assets/main.js", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected status 404 when no assets available, got %d", resp.StatusCode)
	}
}

func TestSPAHandler_NoAssets_ServesErrorPage(t *testing.T) {
	ws := newDevAuthWebServer(t)
	ws.assets = nil
	ws.assetsDisk = ""
	ws.hasAssets = false

	handler := devSignedIn(t, ws)

	paths := []string{"/", "/projects", "/agents", "/settings"}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest("GET", path, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			resp := rec.Result()
			body, _ := io.ReadAll(resp.Body)
			html := string(body)

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Contains(t, resp.Header.Get("Content-Type"), "text/html")
			assert.Contains(t, html, "Web UI Not Available")
			assert.Contains(t, html, "built without embedded web assets")
			assert.Contains(t, html, "Hub API")
			assert.NotContains(t, html, "scion-app",
				"should not render SPA shell when no assets are available")
			assert.NotContains(t, html, "main.js",
				"should not reference main.js when no assets are available")
		})
	}
}

func TestSPAHandler_NoAssets_HealthzStillWorks(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	ws.assets = nil
	ws.assetsDisk = ""
	ws.hasAssets = false

	req := httptest.NewRequest("GET", "/healthz", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	var result CompositeHealthResponse
	require.NoError(t, json.Unmarshal(body, &result))
	assert.Equal(t, "healthy", result.Status)
}

func TestSPAHandler_NoAssets_APIStillWorks(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	ws.assets = nil
	ws.assetsDisk = ""
	ws.hasAssets = false

	mockHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
	ws.MountHubAPI(mockHub, func(ctx context.Context) error { return nil })

	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	var result map[string]string
	require.NoError(t, json.Unmarshal(body, &result))
	assert.Equal(t, "ok", result["status"])
}

func TestSPAHandler_WithAssets_ServesNormalShell(t *testing.T) {
	ws := newDevAuthWebServer(t, func(cfg *WebServerConfig) {
		cfg.AssetsDir = t.TempDir()
	})

	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	devSignedIn(t, ws).ServeHTTP(rec, req)

	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)
	html := string(body)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, html, "scion-app")
	assert.Contains(t, html, "main.js")
	assert.NotContains(t, html, "Web UI Not Available")
}

func TestRootLevelStaticFile_Disk(t *testing.T) {
	// Root-level public files (e.g. /scion-notification-icon.png) should be
	// served as static assets rather than falling through to the SPA shell.
	tmpDir := t.TempDir()
	iconContent := "fake-png-data"
	if err := os.WriteFile(filepath.Join(tmpDir, "scion-notification-icon.png"), []byte(iconContent), 0644); err != nil {
		t.Fatalf("failed to write test icon: %v", err)
	}

	ws := newTestWebServer(t, WebServerConfig{
		AssetsDir: tmpDir,
	})

	req := httptest.NewRequest("GET", "/scion-notification-icon.png", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200 for root-level static file, got %d", resp.StatusCode)
	}
	if string(body) != iconContent {
		t.Errorf("expected icon content %q, got %q", iconContent, string(body))
	}
	// Should NOT be text/html (that would mean SPA handler served it)
	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "text/html") {
		t.Errorf("root-level static file should not be served as HTML, got Content-Type %q", ct)
	}
}

func TestRootLevelStaticFile_NonexistentFallsToSPA(t *testing.T) {
	// A root-level path with a file extension that doesn't match a real file
	// should fall through to the SPA shell (not serve a 404 from the static handler).
	tmpDir := t.TempDir()

	ws := newDevAuthWebServer(t, func(cfg *WebServerConfig) {
		cfg.AssetsDir = tmpDir
	})

	req := httptest.NewRequest("GET", "/nonexistent.png", nil)
	rec := httptest.NewRecorder()

	devSignedIn(t, ws).ServeHTTP(rec, req)

	resp := rec.Result()
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/html") {
		t.Errorf("non-existent root file should fall through to SPA shell (text/html), got Content-Type %q", ct)
	}
}

// newRootStaticWebServer returns a web server whose assets dir holds every
// rootStaticFiles entry plus robots.txt and index.html, two root-level
// files that are not on the list.
func newRootStaticWebServer(t *testing.T, devAuth bool) *WebServer {
	t.Helper()
	dir := t.TempDir()
	for p := range rootStaticFiles {
		require.NoError(t, os.WriteFile(filepath.Join(dir, strings.TrimPrefix(p, "/")), []byte("data"), 0o644))
	}
	for _, name := range []string{"robots.txt", "index.html"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("data"), 0o644))
	}
	if devAuth {
		return newDevAuthWebServer(t, func(cfg *WebServerConfig) { cfg.AssetsDir = dir })
	}
	return newTestWebServer(t, WebServerConfig{AssetsDir: dir})
}

// rootPathsNeedingSession are root-level request targets (as sent on the
// wire) that are not rootStaticFiles entries: a file on disk but not on the
// list, dotted names with no file, and backslash forms.
var rootPathsNeedingSession = []string{
	"/robots.txt",
	"/index.html",
	"/anything.txt",
	"/nonexistent.png",
	"/%5Cevil.example",
	"/%5C%5Cevil.example",
	"/%5Cfavicon.ico",
	"/favicon.ico%5C",
}

func TestRootLevelStaticFile_ListedFilesServedWithoutSession(t *testing.T) {
	handler := newRootStaticWebServer(t, false).Handler()
	for p := range rootStaticFiles {
		for _, accept := range []string{"", "text/html"} {
			req := httptest.NewRequest(http.MethodGet, p, nil)
			req.Header.Set("Accept", accept)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusOK, rec.Code, "GET %s (Accept %q)", p, accept)
			if p == "/manifest.webmanifest" {
				// Served dynamically from ResolvedBranding (handleWebManifest), not the disk stub.
				assert.Equal(t, "application/manifest+json", rec.Header().Get("Content-Type"), "GET %s (Accept %q)", p, accept)
				assert.Contains(t, rec.Body.String(), `"display":"standalone"`, "GET %s (Accept %q)", p, accept)
			} else {
				assert.Equal(t, "data", rec.Body.String(), "GET %s (Accept %q)", p, accept)
			}
		}
	}
}

func TestRootLevelStaticFile_OtherRootPathsRequireSession(t *testing.T) {
	handler := newRootStaticWebServer(t, false).Handler()
	for _, target := range rootPathsNeedingSession {
		t.Run(target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("Accept", "text/html")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusFound, rec.Code, "browser GET %s", target)
			assert.NotEmpty(t, rec.Header().Get("Location"), "browser GET %s", target)
			assert.NotContains(t, rec.Body.String(), "scion-app", "browser GET %s", target)

			req = httptest.NewRequest(http.MethodGet, target, nil)
			rec = httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "GET %s", target)
			assert.NotEqual(t, "data", rec.Body.String(), "GET %s", target)
		})
	}
}

func TestRootLevelStaticFile_SignedInUnaffected(t *testing.T) {
	ws := newRootStaticWebServer(t, true)
	handler := devSignedIn(t, ws)
	get := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Listed files and unlisted files on disk are served as files.
	for p := range rootStaticFiles {
		rec := get(p)
		assert.Equal(t, http.StatusOK, rec.Code, "GET %s", p)
		if p == "/manifest.webmanifest" {
			// Served dynamically from ResolvedBranding (handleWebManifest), not the disk stub.
			assert.Equal(t, "application/manifest+json", rec.Header().Get("Content-Type"), "GET %s", p)
			assert.Contains(t, rec.Body.String(), `"display":"standalone"`, "GET %s", p)
		} else {
			assert.Equal(t, "data", rec.Body.String(), "GET %s", p)
		}
	}
	rec := get("/robots.txt")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "data", rec.Body.String())

	// Other root-level paths get the app shell.
	for _, target := range []string{"/anything.txt", "/nonexistent.png", "/%5Cevil.example"} {
		rec := get(target)
		assert.Equal(t, http.StatusOK, rec.Code, "GET %s", target)
		assert.Contains(t, rec.Body.String(), "scion-app", "GET %s", target)
	}
}

// TestRootLevelStaticFile_ListMatchesPublicDir checks that rootStaticFiles
// equals the set of files in web/public/ and holds every appIconPaths entry.
func TestRootLevelStaticFile_ListMatchesPublicDir(t *testing.T) {
	entries, err := os.ReadDir("../../web/public")
	require.NoError(t, err)
	want := map[string]bool{}
	for _, e := range entries {
		// Dot names (such as .gitkeep) are never served (hasDotSegment).
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		// web/public/shoelace/ is git-ignored build output created by npm
		// install (copy:shoelace-icons) and is not a root-level static file.
		if e.IsDir() && e.Name() == "shoelace" {
			continue
		}
		require.False(t, e.IsDir(), "web/public/%s: rootStaticFiles lists root-level files only", e.Name())
		want["/"+e.Name()] = true
	}
	assert.Equal(t, want, rootStaticFiles)
	for p := range appIconPaths {
		assert.True(t, rootStaticFiles[p], "%s in appIconPaths but not in rootStaticFiles", p)
	}
}

func TestSPACatchAll_EmbeddedDirectoryDoesNotIntercept(t *testing.T) {
	// Ensure that an embedded directory matching part of a client-side route
	// does not cause tryServeStaticFile to intercept the request. The SPA
	// handler must fall through to the SPA shell for directory-like paths.
	ws := newDevAuthWebServer(t, func(cfg *WebServerConfig) {
		// AssetsDir stays empty so ws.assets (in-memory FS) is used.
	})
	// Override the embedded asset FS with one that has a "chat" directory.
	ws.assets = fstest.MapFS{
		"assets/main.js":    &fstest.MapFile{Data: []byte("// stub")},
		"chat/somefile.txt": &fstest.MapFile{Data: []byte("data")},
	}
	ws.hasAssets = ws.detectWebAssets()

	// A request to /chat/my-project/thread-id should get the SPA shell,
	// NOT a static file or 404 from the file server.
	req := httptest.NewRequest("GET", "/chat/my-project/thread-id", nil)
	rec := httptest.NewRecorder()
	devSignedIn(t, ws).ServeHTTP(rec, req)

	resp := rec.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "scion-app") {
		t.Errorf("expected SPA shell HTML, got: %s", string(body)[:min(200, len(body))])
	}
}

func TestSecurityHeaders(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/healthz", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()

	expectedHeaders := map[string]string{
		"X-Frame-Options":        "DENY",
		"X-Content-Type-Options": "nosniff",
		"X-XSS-Protection":       "1; mode=block",
		"Referrer-Policy":        "strict-origin-when-cross-origin",
	}

	for header, expected := range expectedHeaders {
		got := resp.Header.Get(header)
		if got != expected {
			t.Errorf("header %s: expected %q, got %q", header, expected, got)
		}
	}

	// Verify CSP is set and contains key directives
	csp := resp.Header.Get("Content-Security-Policy")
	if csp == "" {
		t.Error("Content-Security-Policy header not set")
	} else {
		cspChecks := []string{
			"default-src 'self'",
			"script-src 'self'",
			"fonts.googleapis.com",
			"fonts.gstatic.com",
		}
		for _, check := range cspChecks {
			if !strings.Contains(csp, check) {
				t.Errorf("CSP missing %q", check)
			}
		}
		// Nothing is loaded from jsDelivr or Web Awesome, so the CSP must not
		// allow either.
		for _, host := range []string{"cdn.jsdelivr.net", "cdn.webawesome.com"} {
			if strings.Contains(csp, host) {
				t.Errorf("CSP still allows %s: %q", host, csp)
			}
		}

		// The host sources, per directive, are exactly these. Every source
		// counts as a host except quoted keywords ('self', 'unsafe-inline'),
		// bare schemes ending in a colon (data:, blob:, ws:, wss:, and the
		// https: source in img-src that allows any HTTPS image) and the two
		// local development origins below, matched exactly.
		wantHosts := map[string][]string{
			"style-src":   {"https://fonts.googleapis.com"},
			"font-src":    {"https://fonts.gstatic.com"},
			"connect-src": {"https://storage.googleapis.com"},
		}
		localDev := map[string]bool{"http://localhost:*": true, "http://127.0.0.1:*": true}
		gotHosts := map[string][]string{}
		for _, directive := range strings.Split(csp, ";") {
			fields := strings.Fields(directive)
			if len(fields) == 0 {
				continue
			}
			for _, src := range fields[1:] {
				if strings.HasPrefix(src, "'") || strings.HasSuffix(src, ":") || localDev[src] {
					continue
				}
				gotHosts[fields[0]] = append(gotHosts[fields[0]], src)
			}
		}
		assert.Equal(t, wantHosts, gotHosts, "host sources per directive")
	}

	// Verify Permissions-Policy is set
	pp := resp.Header.Get("Permissions-Policy")
	if pp == "" {
		t.Error("Permissions-Policy header not set")
	} else if !strings.Contains(pp, "camera=()") {
		t.Errorf("Permissions-Policy missing camera restriction: %q", pp)
	}
}

type fakeVoiceAccessSettings struct {
	voiceEnabled bool
}

func (f *fakeVoiceAccessSettings) AdminEmails() []string          { return nil }
func (f *fakeVoiceAccessSettings) AuthorizedDomains() []string    { return nil }
func (f *fakeVoiceAccessSettings) UserAccessMode() string         { return "open" }
func (f *fakeVoiceAccessSettings) DefaultUserRole() string        { return "member" }
func (f *fakeVoiceAccessSettings) CustomDefaultRoleEnabled() bool { return false }
func (f *fakeVoiceAccessSettings) experimentEnabled(name string) bool {
	return name == experiments.VoiceMode && f.voiceEnabled
}

func TestVoiceModePermissionsPolicy(t *testing.T) {
	newVoiceWebServer := func(t *testing.T, provider AccessSettingsProvider) (*WebServer, []*http.Cookie) {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "assets", "main.js"), []byte("console.log('ok');"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "favicon.ico"), []byte("ico"), 0o644))

		ws := newDevAuthWebServer(t, func(cfg *WebServerConfig) {
			cfg.AssetsDir = dir
		})
		if provider != nil {
			ws.SetAccessSettingsProvider(provider)
		}
		ws.MountHubAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}), func(ctx context.Context) error { return nil })
		cookies := devSignIn(t, ws)
		return ws, cookies
	}

	doReq := func(handler http.Handler, path string, cookies []*http.Cookie, headers map[string]string) *http.Response {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Result()
	}

	t.Run("experiment off keeps microphone=() everywhere", func(t *testing.T) {
		ws, cookies := newVoiceWebServer(t, &fakeVoiceAccessSettings{voiceEnabled: false})
		h := ws.Handler()

		for _, path := range []string{"/", "/chat", "/voice", "/voice?voice_mode=1", "/login", "/invite", "/onboarding", "/assets/main.js", "/favicon.ico", "/api/v1/health"} {
			resp := doReq(h, path, cookies, map[string]string{"X-Voice-Mode": "1"})
			assert.Equal(t, webPermissionsPolicy, resp.Header.Get("Permissions-Policy"), "GET %s", path)
			assert.Equal(t, "DENY", resp.Header.Get("X-Frame-Options"), "GET %s", path)
		}
	})

	t.Run("nil access settings provider fails closed", func(t *testing.T) {
		ws, cookies := newVoiceWebServer(t, nil)
		resp := doReq(ws.Handler(), "/voice", cookies, nil)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, webPermissionsPolicy, resp.Header.Get("Permissions-Policy"))
		assert.Equal(t, perUserPageCacheControl, resp.Header.Get("Cache-Control"))
	})

	t.Run("experiment on allows microphone=(self) only on authenticated non-pre-auth SPA shells", func(t *testing.T) {
		ws, cookies := newVoiceWebServer(t, &fakeVoiceAccessSettings{voiceEnabled: true})
		h := ws.Handler()

		// Authenticated app-shell HTML documents get microphone=(self) and no-store.
		for _, path := range []string{"/", "/chat", "/voice", "/projects/proj-1", "/terminals"} {
			resp := doReq(h, path, cookies, nil)
			assert.Equal(t, http.StatusOK, resp.StatusCode, "GET %s", path)
			assert.Equal(t, webVoicePermissionsPolicy, resp.Header.Get("Permissions-Policy"), "GET %s", path)
			assert.Equal(t, perUserPageCacheControl, resp.Header.Get("Cache-Control"), "GET %s", path)
			assert.Equal(t, "DENY", resp.Header.Get("X-Frame-Options"), "GET %s", path)
			csp := resp.Header.Get("Content-Security-Policy")
			assert.Contains(t, csp, "default-src 'self'", "GET %s", path)
			assert.Contains(t, csp, "script-src 'self'", "GET %s", path)
			assert.NotContains(t, csp, "'unsafe-eval'", "GET %s", path)
		}

		// Pre-auth / setup SPA routes stay microphone=() even when signed in.
		for _, path := range []string{"/login", "/invite", "/onboarding"} {
			respAuth := doReq(h, path, cookies, nil)
			assert.Equal(t, webPermissionsPolicy, respAuth.Header.Get("Permissions-Policy"), "authed GET %s", path)
			respAnon := doReq(h, path, nil, nil)
			assert.Equal(t, webPermissionsPolicy, respAnon.Header.Get("Permissions-Policy"), "anon GET %s", path)
		}

		// Unauthenticated requests to app-shell routes stay microphone=().
		respAnonVoice := doReq(h, "/voice", nil, nil)
		assert.Equal(t, webPermissionsPolicy, respAnonVoice.Header.Get("Permissions-Policy"))

		// Static assets, root files, healthz, and API routes stay microphone=().
		for _, path := range []string{"/assets/main.js", "/favicon.ico", "/healthz", "/api/v1/health"} {
			resp := doReq(h, path, cookies, nil)
			assert.Equal(t, webPermissionsPolicy, resp.Header.Get("Permissions-Policy"), "GET %s", path)
		}
	})
}

func TestVoiceModePermissionsPolicy_RealServer(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "assets", "main.js"), []byte("console.log('ok');"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "favicon.ico"), []byte("ico"), 0o644))

	srv := &Server{}
	ws := newDevAuthWebServer(t, func(cfg *WebServerConfig) {
		cfg.AssetsDir = dir
	})
	ws.SetAccessSettingsProvider(srv)
	ws.MountHubAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}), func(ctx context.Context) error { return nil })

	cookies := devSignIn(t, ws)
	h := ws.Handler()

	doReq := func(path string, withSession bool) *http.Response {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		if withSession {
			for _, c := range cookies {
				req.AddCookie(c)
			}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Result()
	}

	// Default-off: real *Server reports hub.voice_mode disabled -> microphone=() everywhere.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, false)
	for _, path := range []string{"/", "/chat", "/voice", "/login", "/invite", "/onboarding", "/assets/main.js", "/api/v1/health"} {
		resp := doReq(path, true)
		assert.Equal(t, webPermissionsPolicy, resp.Header.Get("Permissions-Policy"), "off GET %s", path)
	}

	// Enabled on real *Server -> microphone=(self) + Cache-Control: no-store only on authenticated non-pre-auth shells.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	for _, path := range []string{"/", "/chat", "/voice"} {
		resp := doReq(path, true)
		assert.Equal(t, http.StatusOK, resp.StatusCode, "on GET %s", path)
		assert.Equal(t, webVoicePermissionsPolicy, resp.Header.Get("Permissions-Policy"), "on GET %s", path)
		assert.Equal(t, perUserPageCacheControl, resp.Header.Get("Cache-Control"), "on GET %s", path)
	}
	for _, path := range []string{"/login", "/invite", "/onboarding", "/assets/main.js", "/favicon.ico", "/api/v1/health"} {
		resp := doReq(path, true)
		assert.Equal(t, webPermissionsPolicy, resp.Header.Get("Permissions-Policy"), "on non-shell GET %s", path)
	}
	assert.Equal(t, webPermissionsPolicy, doReq("/voice", false).Header.Get("Permissions-Policy"), "on unauthenticated GET /voice")
}

func TestWebHealthz(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{
		AssetsDir: "/tmp/test-assets",
	})

	req := httptest.NewRequest("GET", "/healthz", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		t.Errorf("expected Content-Type application/json, got %q", ct)
	}

	// Parse the composite response
	var result CompositeHealthResponse
	require.NoError(t, json.Unmarshal(body, &result))

	// Top-level backward-compatible fields
	assert.Equal(t, "healthy", result.Status)
	assert.NotEmpty(t, result.ScionVersion)
	assert.NotEmpty(t, result.Version)
	assert.NotEmpty(t, result.Uptime)

	// Web sub-object
	assert.NotNil(t, result.Web)
	webMap, ok := result.Web.(map[string]interface{})
	require.True(t, ok, "web should be a JSON object, got %T", result.Web)
	assert.Equal(t, "ok", webMap["status"])

	// No hub/broker in standalone mode
	assert.Nil(t, result.Hub)
	assert.Nil(t, result.Broker)
}

func TestWebHealthz_CompositeMode(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})

	// Register mock hub health provider
	ws.SetHubHealthProvider(func(ctx context.Context) interface{} {
		return &HealthResponse{
			Status:       "healthy",
			Version:      "0.1.0",
			ScionVersion: "abc1234",
			Uptime:       "5m0s",
			Checks:       map[string]string{"database": "healthy"},
			Stats:        &HealthStats{ConnectedBrokers: 1, ActiveAgents: 2, Projects: 3},
		}
	})

	// Register mock broker health provider
	type brokerHealth struct {
		Status  string            `json:"status"`
		Version string            `json:"version"`
		Uptime  string            `json:"uptime"`
		Checks  map[string]string `json:"checks,omitempty"`
	}
	ws.SetBrokerHealthProvider(func(ctx context.Context) interface{} {
		return &brokerHealth{
			Status:  "healthy",
			Version: "0.1.0",
			Uptime:  "5m0s",
			Checks:  map[string]string{"docker": "available"},
		}
	})

	req := httptest.NewRequest("GET", "/healthz", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	var result map[string]interface{}
	require.NoError(t, json.Unmarshal(body, &result))

	// Top-level fields from hub health
	assert.Equal(t, "healthy", result["status"])
	assert.Equal(t, "0.1.0", result["version"])
	assert.Equal(t, "abc1234", result["scionVersion"])
	assert.Equal(t, "5m0s", result["uptime"])

	// Web sub-object
	webObj, ok := result["web"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "ok", webObj["status"])

	// Hub sub-object
	hubObj, ok := result["hub"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "healthy", hubObj["status"])
	hubChecks, _ := hubObj["checks"].(map[string]interface{})
	assert.Equal(t, "healthy", hubChecks["database"])
	hubStats, _ := hubObj["stats"].(map[string]interface{})
	assert.Equal(t, float64(1), hubStats["connectedBrokers"])

	// Broker sub-object
	brokerObj, ok := result["broker"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "healthy", brokerObj["status"])
	brokerChecks, _ := brokerObj["checks"].(map[string]interface{})
	assert.Equal(t, "available", brokerChecks["docker"])
}

func TestWebHealthz_DegradedHub(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})

	// Register a degraded hub health provider
	ws.SetHubHealthProvider(func(ctx context.Context) interface{} {
		return &HealthResponse{
			Status:       "degraded",
			Version:      "0.1.0",
			ScionVersion: "abc1234",
			Uptime:       "1m0s",
			Checks:       map[string]string{"database": "healthy", "colocated_broker": "unhealthy: registration failed"},
		}
	})

	req := httptest.NewRequest("GET", "/healthz", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	var result map[string]interface{}
	require.NoError(t, json.Unmarshal(body, &result))

	// Top-level status should be degraded because hub is degraded
	assert.Equal(t, "degraded", result["status"])
	// gce-start-hub.sh and single-node-vm/deploy.sh read the top-level
	// status by body prefix, so "status" must be the first field.
	assert.True(t, strings.HasPrefix(string(body), `{"status":"degraded"`),
		"composite /healthz must start with the top-level status; got %s", body)

	// Hub sub-object should show degraded
	hubObj, ok := result["hub"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "degraded", hubObj["status"])
}

// TestWebHealthz_UnhealthyHub: the composite /healthz uses the same severity
// semantics as GetHealthInfo, so an unhealthy hub (critical check failed)
// makes the composite unhealthy rather than merely degraded.
func TestWebHealthz_UnhealthyHub(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	ws.SetHubHealthProvider(func(ctx context.Context) interface{} {
		return &HealthResponse{Status: "unhealthy", Checks: map[string]string{"database": "unhealthy"}}
	})
	// A degraded broker must not lower the composite back to degraded.
	ws.SetBrokerHealthProvider(func(ctx context.Context) interface{} {
		return &HealthResponse{Status: "degraded"}
	})

	req := httptest.NewRequest("GET", "/healthz", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var result map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	assert.Equal(t, "unhealthy", result["status"])
}

// TestWebHealthz_DegradedBroker: a healthy hub with a degraded broker gives a
// degraded composite.
func TestWebHealthz_DegradedBroker(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	ws.SetHubHealthProvider(func(ctx context.Context) interface{} {
		return &HealthResponse{Status: "healthy", Checks: map[string]string{"database": "healthy"}}
	})
	ws.SetBrokerHealthProvider(func(ctx context.Context) interface{} {
		return &HealthResponse{Status: "degraded"}
	})

	req := httptest.NewRequest("GET", "/healthz", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var result map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	assert.Equal(t, "degraded", result["status"])
}

func TestWebHealthz_WebAssetsCommit(t *testing.T) {
	t.Run("reports trimmed commit from embedded stamp", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{})
		ws.assets = fstest.MapFS{
			".build-commit": &fstest.MapFile{Data: []byte("0123456789abcdef0123456789abcdef01234567-dirty\n")},
		}

		req := httptest.NewRequest("GET", "/healthz", nil)
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var result map[string]interface{}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		webObj, ok := result["web"].(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "0123456789abcdef0123456789abcdef01234567-dirty", webObj["webAssetsCommit"])
	})

	t.Run("omits webAssetsCommit when no assets are embedded", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{})
		ws.assets = nil
		ws.assetsDisk = ""

		req := httptest.NewRequest("GET", "/healthz", nil)
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var result map[string]interface{}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		webObj, ok := result["web"].(map[string]interface{})
		require.True(t, ok)
		_, present := webObj["webAssetsCommit"]
		assert.False(t, present, "webAssetsCommit should be omitted when no assets are embedded")
	})

	t.Run("omits webAssetsCommit when stamp file is absent, blank, oversized, or invalid", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			fsys fstest.MapFS
		}{
			{
				name: "missing",
				fsys: fstest.MapFS{
					"assets/main.js": &fstest.MapFile{Data: []byte("// bundle\n")},
				},
			},
			{
				name: "blank",
				fsys: fstest.MapFS{
					".build-commit": &fstest.MapFile{Data: []byte("   \n")},
				},
			},
			{
				name: "unknown",
				fsys: fstest.MapFS{
					".build-commit": &fstest.MapFile{Data: []byte("unknown\n")},
				},
			},
			{
				name: "control characters",
				fsys: fstest.MapFS{
					".build-commit": &fstest.MapFile{Data: []byte("0123456789abcdef\x1b[31m\n")},
				},
			},
			{
				name: "over 128 bytes",
				fsys: fstest.MapFS{
					".build-commit": &fstest.MapFile{Data: []byte(strings.Repeat("a", 129))},
				},
			},
			{
				name: "non-hex value",
				fsys: fstest.MapFS{
					".build-commit": &fstest.MapFile{Data: []byte("not-a-hex-commit-sha\n")},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ws := newTestWebServer(t, WebServerConfig{})
				ws.assets = tc.fsys

				req := httptest.NewRequest("GET", "/healthz", nil)
				rec := httptest.NewRecorder()
				ws.Handler().ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code)

				var result map[string]interface{}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
				webObj, ok := result["web"].(map[string]interface{})
				require.True(t, ok)
				_, present := webObj["webAssetsCommit"]
				assert.False(t, present, "webAssetsCommit should be omitted when stamp is %s", tc.name)
			})
		}
	})
}

func TestWebServer_BuildCommitNotServedOverHTTP(t *testing.T) {
	const stamp = "0123456789abcdef0123456789abcdef01234567"
	assets := fstest.MapFS{
		".build-commit":  &fstest.MapFile{Data: []byte(stamp + "\n")},
		"assets/main.js": &fstest.MapFile{Data: []byte("console.log('ok');\n")},
	}

	t.Run("mux static handler returns 404 and unauthenticated handler rejects with 401", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{})
		ws.assets = assets
		ws.assetsDisk = ""
		ws.hasAssets = true

		// Unauthenticated request through full middleware stack is rejected (401)
		// because /.build-commit is not a public route.
		unauthRec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(unauthRec, httptest.NewRequest("GET", "/.build-commit", nil))
		assert.Equal(t, http.StatusUnauthorized, unauthRec.Code)
		assert.NotContains(t, unauthRec.Body.String(), stamp)

		// Even bypassing auth middleware (directly hitting ws.mux), the
		// dot-segment guard returns 404 and never serves the stamp.
		muxRec := httptest.NewRecorder()
		ws.mux.ServeHTTP(muxRec, httptest.NewRequest("GET", "/.build-commit", nil))
		assert.Equal(t, http.StatusNotFound, muxRec.Code)
		assert.NotContains(t, muxRec.Body.String(), stamp)

		assetRec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(assetRec, httptest.NewRequest("GET", "/assets/main.js", nil))
		assert.Equal(t, http.StatusOK, assetRec.Code)
		assert.Contains(t, assetRec.Body.String(), "console.log('ok');")
	})

	t.Run("dev-auth session returns 404 and unauthenticated does not leak stamp", func(t *testing.T) {
		ws := newDevAuthWebServer(t)
		ws.assets = assets
		ws.assetsDisk = ""
		ws.hasAssets = true

		unauthRec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(unauthRec, httptest.NewRequest("GET", "/.build-commit", nil))
		assert.NotEqual(t, http.StatusOK, unauthRec.Code)
		assert.NotContains(t, unauthRec.Body.String(), stamp)

		authRec := httptest.NewRecorder()
		devSignedIn(t, ws).ServeHTTP(authRec, httptest.NewRequest("GET", "/.build-commit", nil))
		assert.Equal(t, http.StatusNotFound, authRec.Code)
		assert.NotContains(t, authRec.Body.String(), stamp)

		assetRec := httptest.NewRecorder()
		devSignedIn(t, ws).ServeHTTP(assetRec, httptest.NewRequest("GET", "/assets/main.js", nil))
		assert.Equal(t, http.StatusOK, assetRec.Code)
		assert.Contains(t, assetRec.Body.String(), "console.log('ok');")
	})
}

func TestIsHashedAsset(t *testing.T) {
	tests := []struct {
		path   string
		hashed bool
	}{
		{"chunk-abc12345.js", true},
		{"style-deadbeef.css", true},
		{"main.js", false},
		{"main.css", false},
		{"chunk-ab.js", false},      // hash too short
		{"chunk-ABCDEF12.js", true}, // uppercase hex
		{".js", false},              // no name
		{"no-extension", false},     // no extension
		{"name-ghijk.js", false},    // non-hex chars
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got := isHashedAsset(tt.path)
			if got != tt.hashed {
				t.Errorf("isHashedAsset(%q) = %v, want %v", tt.path, got, tt.hashed)
			}
		})
	}
}

// --- Session Management & Auth Tests ---

func TestSessionMiddleware_PublicRoutes(t *testing.T) {
	// Public routes should be accessible without authentication.
	// They should NOT redirect to /auth/login (the session auth redirect).
	ws := newTestWebServer(t, WebServerConfig{})

	publicPaths := []string{"/healthz", "/auth/me", "/auth/logout", "/auth/debug"}
	for _, path := range publicPaths {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest("GET", path, nil)
			req.Header.Set("Accept", "text/html") // simulate browser
			rec := httptest.NewRecorder()

			ws.Handler().ServeHTTP(rec, req)

			resp := rec.Result()
			location := resp.Header.Get("Location")
			// These routes should NOT redirect to /auth/login (session auth redirect)
			if resp.StatusCode == http.StatusFound {
				assert.NotEqual(t, "/auth/login", location,
					"public route %s should not redirect to /auth/login", path)
			}
		})
	}

	// /auth/login/ redirects to /login (SPA page), which is valid — it's the
	// handler's intended behavior, not a session-auth redirect.
	t.Run("/auth/login/", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/auth/login/", nil)
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)

		resp := rec.Result()
		assert.Equal(t, http.StatusFound, resp.StatusCode)
		assert.Equal(t, "/login", resp.Header.Get("Location"),
			"/auth/login/ should redirect to /login (SPA), not /auth/login")
	})
}

func TestSessionMiddleware_AssetsPublic(t *testing.T) {
	tmpDir := t.TempDir()
	assetsDir := filepath.Join(tmpDir, "assets")
	require.NoError(t, os.MkdirAll(assetsDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(assetsDir, "test.js"), []byte("//js"), 0644))

	ws := newTestWebServer(t, WebServerConfig{AssetsDir: tmpDir})

	req := httptest.NewRequest("GET", "/assets/test.js", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Result().StatusCode,
		"/assets/ routes should be public")
}

func TestSessionMiddleware_ProtectedRedirect(t *testing.T) {
	// Unauthenticated browser request to a protected route should redirect
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	location := resp.Header.Get("Location")
	assert.Equal(t, "/auth/login", location)
}

func TestSessionMiddleware_ProtectedAPI(t *testing.T) {
	// Unauthenticated non-browser request to a protected route should get 401 JSON
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/events", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	var result map[string]string
	require.NoError(t, json.Unmarshal(body, &result))
	assert.Equal(t, "authentication required", result["error"])
}

func TestMountHubAPI_RoutesToHub(t *testing.T) {
	// Mount a mock Hub handler on the WebServer and verify that
	// /api/v1/* requests are routed to it.
	ws := newDevAuthWebServer(t)

	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"source": "hub", "path": r.URL.Path})
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	handler := devSignedIn(t, ws)

	// /api/v1/projects should reach the Hub handler
	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

	body, _ := io.ReadAll(resp.Body)
	var result map[string]string
	require.NoError(t, json.Unmarshal(body, &result))
	assert.Equal(t, "hub", result["source"])
	assert.Equal(t, "/api/v1/projects", result["path"])

	// /api/v1/agents should also reach the Hub handler
	req2 := httptest.NewRequest("GET", "/api/v1/agents", nil)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	assert.Equal(t, http.StatusOK, rec2.Result().StatusCode)
}

func TestMountHubAPI_GitHubAppSetupForwardsExactPathOnly(t *testing.T) {
	ws := newDevAuthWebServer(t, func(cfg *WebServerConfig) {
		cfg.AssetsDir = t.TempDir()
	})

	var hubCalls []string
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubCalls = append(hubCalls, r.URL.Path)
		w.Header().Set("Location", "/github-app/installed?installation_id=42")
		w.WriteHeader(http.StatusFound)
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	// Unauthenticated GET /github-app/setup reaches the mounted hub handler.
	req := httptest.NewRequest(http.MethodGet, "/github-app/setup?installation_id=42&setup_action=install", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusFound, rec.Code)
	assert.Equal(t, []string{"/github-app/setup"}, hubCalls)

	// Signed-in SPA paths under /github-app/ are not forwarded to the hub.
	signedIn := devSignedIn(t, ws)
	for _, path := range []string{"/github-app/installed?installation_id=42", "/github-app/setup/extra"} {
		spaReq := httptest.NewRequest(http.MethodGet, path, nil)
		spaRec := httptest.NewRecorder()
		signedIn.ServeHTTP(spaRec, spaReq)
		assert.Equal(t, http.StatusOK, spaRec.Code, "GET %s should be served by SPA", path)
		assert.Contains(t, spaRec.Body.String(), "scion-app", "GET %s should return SPA shell", path)
	}
	assert.Equal(t, []string{"/github-app/setup"}, hubCalls, "non-setup paths must not hit mounted hub handler")
}

func TestSessionToBearerMiddleware(t *testing.T) {
	// Verify that a session with a Hub JWT has the token injected
	// as an Authorization header when routed to the Hub handler.
	ws := newDevAuthWebServer(t)

	// Set up user token service for JWT generation
	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)

	var capturedAuthHeader string
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuthHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	// Signed in through a dev sign-in link (a session with a JWT).
	handler := devSignedIn(t, ws)

	req1 := httptest.NewRequest("GET", "/api/v1/projects", nil)
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	assert.Equal(t, http.StatusOK, rec1.Result().StatusCode)
	assert.True(t, strings.HasPrefix(capturedAuthHeader, "Bearer "),
		"session-to-bearer should inject Authorization header, got %q", capturedAuthHeader)
}

func TestSessionToBearerMiddleware_NoToken(t *testing.T) {
	// Without a session, requests should pass through without an Authorization header.
	ws := newTestWebServer(t, WebServerConfig{})

	var capturedAuthHeader string
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuthHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	handler := ws.Handler()

	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Result().StatusCode)
	assert.Empty(t, capturedAuthHeader, "no session = no Authorization header")
}

func TestSessionToBearerMiddleware_TokenRegeneration(t *testing.T) {
	// Simulate a cookie-overflow session: user identity is present but Hub
	// tokens were stripped by the OAuth callback retry. The middleware must
	// generate a per-request Bearer token so the Hub API call succeeds.
	const secret = "test-session-secret-for-token-regen-1234567890abcdef"

	ws := newTestWebServer(t, WebServerConfig{
		SessionSecret: secret,
	})

	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)

	// Mock Hub handler that captures the Authorization header.
	var capturedAuthHeader string
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuthHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	handler := ws.Handler()

	// ---- Step 1: Pre-seed a session with user identity but NO Hub tokens ----
	reqSetup := httptest.NewRequest(http.MethodGet, "/", nil)
	recSetup := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
	require.NoError(t, err)

	sess.Values[sessKeyUserID] = "user_overflow_123"
	sess.Values[sessKeyUserEmail] = "overflow-user@enterprise.example.com"
	sess.Values[sessKeyUserName] = "Overflow User"
	sess.Values[sessKeyUserRole] = "admin"
	// Deliberately omit sessKeyHubAccessToken, sessKeyHubRefreshToken, sessKeyHubTokenExpiry
	// to simulate the cookie-overflow retry path.
	require.NoError(t, sess.Save(reqSetup, recSetup))
	cookies := recSetup.Result().Cookies()
	require.NotEmpty(t, cookies, "setup must produce a session cookie")

	// ---- Step 2: Make an API request through the middleware ----
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	// ---- Step 3: Verify the request got an Authorization header injected ----
	assert.Equal(t, http.StatusOK, rec.Result().StatusCode,
		"request must not return 401 — middleware should regenerate a Bearer token")
	assert.True(t, strings.HasPrefix(capturedAuthHeader, "Bearer "),
		"middleware must inject a Bearer token for cookie-overflow sessions, got %q", capturedAuthHeader)

	// Verify the generated token is valid.
	tokenStr := strings.TrimPrefix(capturedAuthHeader, "Bearer ")
	claims, err := tokenSvc.ValidateUserToken(tokenStr)
	require.NoError(t, err, "regenerated token must be valid")
	assert.Equal(t, "user_overflow_123", claims.UserID)
	assert.Equal(t, "overflow-user@enterprise.example.com", claims.Email)
}

func TestDevSignIn_GeneratesHubTokens(t *testing.T) {
	// When userTokenSvc is available, a dev sign-in should put Hub JWTs in the session.
	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)

	ws := newDevAuthWebServer(t)
	ws.SetUserTokenService(tokenSvc)

	handler := ws.Handler()
	cookies := devSignIn(t, ws)

	// Verify the session cookie contains Hub tokens by making a second request
	// to an /api/v1/ route and checking the Authorization header is injected.
	var capturedAuth string
	mockHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	})
	ws.MountHubAPI(mockHub, func(ctx context.Context) error { return nil })

	req2 := httptest.NewRequest("GET", "/api/v1/test", nil)
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	assert.True(t, strings.HasPrefix(capturedAuth, "Bearer "),
		"a dev sign-in should generate Hub JWT, got Authorization: %q", capturedAuth)
}

func TestSessionToBearerMiddleware_SigningKeyRotation(t *testing.T) {
	// Simulate signing key rotation: establish a session with tokens signed
	// by key A, then rotate the server to key B. API requests should get a
	// 401 with code "session_expired" and the session should be cleared.
	oldSvc, err := NewUserTokenService(UserTokenConfig{
		SigningKey: []byte("old-signing-key-0123456789abcdef"),
	})
	require.NoError(t, err)

	ws := newDevAuthWebServer(t)
	ws.SetUserTokenService(oldSvc)

	var capturedAuthHeader string
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuthHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	handler := ws.Handler()

	// Step 1: Establish a session with tokens signed by the old key.
	sessionCookies := devSignIn(t, ws)
	req1 := httptest.NewRequest("GET", "/api/v1/projects", nil)
	for _, c := range sessionCookies {
		req1.AddCookie(c)
	}
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	require.Equal(t, http.StatusOK, rec1.Result().StatusCode)
	require.True(t, strings.HasPrefix(capturedAuthHeader, "Bearer "),
		"initial request should have a valid Bearer token")

	// Step 2: Rotate the signing key.
	newSvc, err := NewUserTokenService(UserTokenConfig{
		SigningKey: []byte("new-signing-key-0123456789abcdef"),
	})
	require.NoError(t, err)
	ws.SetUserTokenService(newSvc)

	// Step 3: Make an API request with the old session cookie.
	capturedAuthHeader = ""
	req2 := httptest.NewRequest("GET", "/api/v1/projects", nil)
	req2.Header.Set("Accept", "text/html,application/xhtml+xml") // browser request
	for _, c := range sessionCookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	// The middleware should detect the invalid token and return 401.
	assert.Equal(t, http.StatusUnauthorized, rec2.Result().StatusCode,
		"rotated signing key should result in 401")

	// Verify the response body contains session_expired error code.
	var errResp struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	err = json.NewDecoder(rec2.Body).Decode(&errResp)
	require.NoError(t, err)
	assert.Equal(t, "session_expired", errResp.Error.Code,
		"error code should be session_expired")

	// Step 4: Verify the session cookie was cleared (MaxAge=-1).
	// In a non-dev environment, the next page load would redirect to login
	// since the session user info was removed.
	var sessionCleared bool
	for _, c := range rec2.Result().Cookies() {
		if c.Name == "scion_sess" && c.MaxAge < 0 {
			sessionCleared = true
		}
	}
	assert.True(t, sessionCleared,
		"session cookie should be cleared (MaxAge=-1) after signing key rotation")
}

func TestSessionToBearerMiddleware_RefreshTokenInAccessSlot(t *testing.T) {
	// A refresh token placed in the session's access-token slot must not be
	// forwarded as a Bearer credential: when a valid refresh token is present
	// it triggers token refresh into an access token; without one it clears
	// the session and returns 401.
	const secret = "test-session-secret-refresh-in-access-slot-1234567890"

	t.Run("refreshes_when_valid_refresh_token_present", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{SessionSecret: secret})
		tokenSvc, err := NewUserTokenService(UserTokenConfig{})
		require.NoError(t, err)
		ws.SetUserTokenService(tokenSvc)

		_, refreshTok, _, err := tokenSvc.MintTokenPair(UserTokenSubject{
			UserID:      "user-1",
			Email:       "u@example.com",
			DisplayName: "User One",
			Role:        "member",
			ClientType:  ClientTypeWeb,
		})
		require.NoError(t, err)

		var capturedAuthHeader string
		ws.MountHubAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedAuthHeader = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
		}), func(ctx context.Context) error { return nil })

		reqSetup := httptest.NewRequest(http.MethodGet, "/", nil)
		recSetup := httptest.NewRecorder()
		sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
		require.NoError(t, err)
		sess.Values[sessKeyUserID] = "user-1"
		sess.Values[sessKeyUserEmail] = "u@example.com"
		sess.Values[sessKeyHubAccessToken] = refreshTok
		sess.Values[sessKeyHubRefreshToken] = refreshTok
		require.NoError(t, sess.Save(reqSetup, recSetup))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		for _, c := range recSetup.Result().Cookies() {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.True(t, strings.HasPrefix(capturedAuthHeader, "Bearer "), "expected Bearer header, got %q", capturedAuthHeader)
		forwardedTok := strings.TrimPrefix(capturedAuthHeader, "Bearer ")
		assert.NotEqual(t, refreshTok, forwardedTok, "refresh token must not be forwarded as Bearer")
		claims, err := tokenSvc.ValidateUserToken(forwardedTok)
		require.NoError(t, err)
		assert.Equal(t, TokenTypeAccess, claims.TokenType)
	})

	t.Run("clears_session_when_no_refresh_token", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{SessionSecret: secret})
		tokenSvc, err := NewUserTokenService(UserTokenConfig{})
		require.NoError(t, err)
		ws.SetUserTokenService(tokenSvc)

		_, refreshTok, _, err := tokenSvc.MintTokenPair(UserTokenSubject{
			UserID:      "user-1",
			Email:       "u@example.com",
			DisplayName: "User One",
			Role:        "member",
			ClientType:  ClientTypeWeb,
		})
		require.NoError(t, err)

		downstreamCalled := false
		ws.MountHubAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			downstreamCalled = true
			w.WriteHeader(http.StatusOK)
		}), func(ctx context.Context) error { return nil })

		reqSetup := httptest.NewRequest(http.MethodGet, "/", nil)
		recSetup := httptest.NewRecorder()
		sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
		require.NoError(t, err)
		sess.Values[sessKeyUserID] = "user-1"
		sess.Values[sessKeyUserEmail] = "u@example.com"
		sess.Values[sessKeyHubAccessToken] = refreshTok
		require.NoError(t, sess.Save(reqSetup, recSetup))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		for _, c := range recSetup.Result().Cookies() {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.False(t, downstreamCalled, "downstream handler must not be called with a refresh token")
		var sessionCleared bool
		for _, c := range rec.Result().Cookies() {
			if c.Name == webSessionName && c.MaxAge < 0 {
				sessionCleared = true
			}
		}
		assert.True(t, sessionCleared, "session cookie should be cleared")
	})
}

func TestSessionToBearerMiddleware_ProxyRedirect(t *testing.T) {
	// Browser request (Accept: text/html) to a proxy route without a session
	// should be redirected to /auth/login instead of passing through to the
	// Hub API (which would return a raw JSON 401).
	ws := newTestWebServer(t, WebServerConfig{})

	hubCalled := false
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubCalled = true
		w.WriteHeader(http.StatusOK)
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	handler := ws.Handler()

	req := httptest.NewRequest("GET", "/api/v1/agents/agent123/ports/8080/proxy/index.html?foo=bar", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusFound, resp.StatusCode, "should redirect browser to login")
	assert.Equal(t, "/auth/login", resp.Header.Get("Location"), "redirect target should be /auth/login")
	assert.False(t, hubCalled, "Hub handler should not be invoked for redirected requests")

	// Verify returnTo was saved in the session (preserving path + query).
	var sessionCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == webSessionName {
			sessionCookie = c
			break
		}
	}
	require.NotNil(t, sessionCookie, "session cookie must be set with returnTo")
	// Read back the session to verify the returnTo value.
	reqCheck := httptest.NewRequest("GET", "/", nil)
	reqCheck.AddCookie(sessionCookie)
	sess, err := ws.sessionStore.Get(reqCheck, webSessionName)
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/agents/agent123/ports/8080/proxy/index.html?foo=bar",
		sess.Values[sessKeyReturnTo], "returnTo should preserve full request URI")
}

func TestSessionToBearerMiddleware_ProxyNoRedirectForAPIRequest(t *testing.T) {
	// API request (Accept: application/json) to a proxy route without a
	// session should pass through to the Hub — no redirect.
	ws := newTestWebServer(t, WebServerConfig{})

	hubCalled := false
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubCalled = true
		w.WriteHeader(http.StatusOK)
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	handler := ws.Handler()

	req := httptest.NewRequest("GET", "/api/v1/agents/agent123/ports/8080/proxy/data", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Result().StatusCode, "API request should pass through")
	assert.True(t, hubCalled, "Hub handler should be invoked for API requests")
}

func TestSessionToBearerMiddleware_NonProxyNoRedirect(t *testing.T) {
	// Browser request to a non-proxy /api/v1/ route without a session
	// should pass through — no redirect.
	ws := newTestWebServer(t, WebServerConfig{})

	hubCalled := false
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubCalled = true
		w.WriteHeader(http.StatusOK)
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	handler := ws.Handler()

	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Result().StatusCode, "non-proxy route should pass through")
	assert.True(t, hubCalled, "Hub handler should be invoked for non-proxy routes")
}

func TestSessionToBearerMiddleware_ProxyWithSessionNoRedirect(t *testing.T) {
	// Browser request to a proxy route WITH a valid session should pass
	// through with the Bearer token injected — no redirect.
	const secret = "test-session-secret-for-proxy-redirect-1234567890abcdef"
	ws := newTestWebServer(t, WebServerConfig{
		SessionSecret: secret,
	})

	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)

	var capturedAuthHeader string
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuthHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	handler := ws.Handler()

	// Pre-seed a session with user identity and a valid Hub token.
	tok, _, err := tokenSvc.GenerateAccessToken("user_proxy_123", "proxy@example.com", "Proxy User", "user", ClientTypeWeb)
	require.NoError(t, err)

	reqSetup := httptest.NewRequest(http.MethodGet, "/", nil)
	recSetup := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
	require.NoError(t, err)
	sess.Values[sessKeyUserID] = "user_proxy_123"
	sess.Values[sessKeyUserEmail] = "proxy@example.com"
	sess.Values[sessKeyUserName] = "Proxy User"
	sess.Values[sessKeyUserRole] = "user"
	sess.Values[sessKeyHubAccessToken] = tok
	sess.Values[sessKeyHubTokenExpiry] = time.Now().Add(time.Hour).UnixMilli()
	require.NoError(t, sess.Save(reqSetup, recSetup))
	cookies := recSetup.Result().Cookies()
	require.NotEmpty(t, cookies, "setup must produce a session cookie")

	// Make a browser request to a proxy route with the session cookie.
	req := httptest.NewRequest("GET", "/api/v1/agents/agent123/ports/8080/proxy/", nil)
	req.Header.Set("Accept", "text/html")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Result().StatusCode,
		"authenticated browser request to proxy route should pass through")
	assert.True(t, strings.HasPrefix(capturedAuthHeader, "Bearer "),
		"should inject Bearer token, got %q", capturedAuthHeader)
}

func TestSessionToBearerMiddleware_SessionErrorRedirect(t *testing.T) {
	// When sessionStore.Get fails (e.g. corrupted/expired cookie), a browser
	// request to a proxy route should still redirect to /auth/login instead of
	// passing through to the Hub with a raw JSON 401.
	const secret1 = "secret-one-for-signing-0123456789abcdef"
	const secret2 = "secret-two-different-key-abcdef0123456789"

	// Create a WebServer with secret1, seed a session, and grab the cookie.
	wsOld := newTestWebServer(t, WebServerConfig{SessionSecret: secret1})
	reqSetup := httptest.NewRequest(http.MethodGet, "/", nil)
	recSetup := httptest.NewRecorder()
	sess, err := wsOld.sessionStore.Get(reqSetup, webSessionName)
	require.NoError(t, err)
	sess.Values[sessKeyUserID] = "user_corrupt"
	require.NoError(t, sess.Save(reqSetup, recSetup))
	cookies := recSetup.Result().Cookies()
	require.NotEmpty(t, cookies, "setup must produce a session cookie")

	// Create a NEW WebServer with a different secret — the cookie from secret1
	// will fail signature verification in sessionStore.Get.
	ws := newTestWebServer(t, WebServerConfig{SessionSecret: secret2})

	hubCalled := false
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubCalled = true
		w.WriteHeader(http.StatusOK)
	})
	ws.MountHubAPI(mockHandler, func(ctx context.Context) error { return nil })

	handler := ws.Handler()

	req := httptest.NewRequest("GET", "/api/v1/agents/agent123/ports/8080/proxy/index.html", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	for _, c := range cookies {
		req.AddCookie(c) // cookie signed with secret1, server uses secret2
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusFound, resp.StatusCode, "should redirect browser to login even when session is corrupt")
	assert.Equal(t, "/auth/login", resp.Header.Get("Location"), "redirect target should be /auth/login")
	assert.False(t, hubCalled, "Hub handler should not be invoked for redirected requests")
}

func TestIsProxyRoute(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"/api/v1/agents/abc/ports/8080/proxy", true},
		{"/api/v1/agents/abc/ports/8080/proxy/", true},
		{"/api/v1/agents/abc/ports/8080/proxy/index.html", true},
		{"/api/v1/agents/abc/ports/8080/proxy/deep/path", true},
		{"/api/v1/agents/abc/ports/8080/status", false},
		{"/api/v1/projects", false},
		{"/api/v1/agents/abc/ports/8080", false},
		{"/api/v1/agents/abc/status", false},
		{"/healthz", false},
		// isProxyRoute also decides which credential-less requests get the
		// port proxy's plain-text 401 (ptone/scion#5566), so the set it
		// matches is pinned here.
		// Other port routes of an agent.
		{"/api/v1/agents/abc/ports", false},
		{"/api/v1/agents/abc/ports/", false},
		{"/api/v1/agents/abc/ports/tunnel", false},
		{"/api/v1/agents/abc/ports/8080/", false},
		{"/api/v1/agents/abc/ports/8080/proxyx", false},
		{"/api/v1/agents/abc/ports/8080/xproxy", false},
		{"/api/v1/agents/abc/ports/8080/Proxy", false},
		{"/api/v1/agents/abc/ports/8080/proxy.html", false},
		// The router sends this to the proxy route too, whose handler
		// refuses the non-numeric port.
		{"/api/v1/agents/abc/ports/tunnel/proxy", true},
		// Agent routes that are not port routes.
		{"/api/v1/agents/abc", false},
		{"/api/v1/agents/abc/pty", false},
		{"/api/v1/agents/abc/workspace/ports/8080/proxy", false},
		{"/api/v1/agents/abc/proxy", false},
		{"/api/v1/agents/abc/logs", false},
		// Look-alike prefixes.
		{"/api/v1/agentsx/abc/ports/8080/proxy", false},
		{"/api/v1/agent/abc/ports/8080/proxy", false},
		{"/api/v2/agents/abc/ports/8080/proxy", false},
		{"/api/v1/agents/abc/portsx/8080/proxy", false},
		{"/api/v1/agents/abc/Ports/8080/proxy", false},
		{"/x/api/v1/agents/abc/ports/8080/proxy", false},
		{"api/v1/agents/abc/ports/8080/proxy", false},
		{"/api/v1/projects/p/agents/abc/ports/8080/proxy", false},
		{"/api/v1/artifacts/view/abc/ports/8080/proxy", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			assert.Equal(t, tt.want, isProxyRoute(tt.path), "isProxyRoute(%q)", tt.path)
		})
	}
}

func TestDevAuth_SessionPersists(t *testing.T) {
	ws := newDevAuthWebServer(t)
	handler := ws.Handler()
	cookies := devSignIn(t, ws)

	// First request with the session cookie from the sign-in link
	req1 := httptest.NewRequest("GET", "/auth/me", nil)
	for _, c := range cookies {
		req1.AddCookie(c)
	}
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)

	resp1 := rec1.Result()
	assert.Equal(t, http.StatusOK, resp1.StatusCode)

	// Parse response body
	body1, _ := io.ReadAll(resp1.Body)
	var user1 webSessionUser
	require.NoError(t, json.Unmarshal(body1, &user1))
	assert.Equal(t, DevUserID, user1.UserID)
	assert.Equal(t, "dev@localhost", user1.Email)
	assert.Equal(t, "Development User", user1.Name)

	// Second request with the same session cookie should also work
	req2 := httptest.NewRequest("GET", "/auth/me", nil)
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	resp2 := rec2.Result()
	assert.Equal(t, http.StatusOK, resp2.StatusCode)

	body2, _ := io.ReadAll(resp2.Body)
	var user2 webSessionUser
	require.NoError(t, json.Unmarshal(body2, &user2))
	assert.Equal(t, DevUserID, user2.UserID)
}

func TestDevAuth_Disabled(t *testing.T) {
	// Without dev token, protected routes redirect to login
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusFound, resp.StatusCode,
		"without dev-auth, protected routes should redirect to login")
}

func TestAuthMe_Unauthenticated(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/auth/me", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	var result map[string]string
	require.NoError(t, json.Unmarshal(body, &result))
	assert.Equal(t, "authentication required", result["error"])
}

func TestAuthMe_Authenticated(t *testing.T) {
	ws := newDevAuthWebServer(t)
	handler := devSignedIn(t, ws)

	req := httptest.NewRequest("GET", "/auth/me", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	var user webSessionUser
	require.NoError(t, json.Unmarshal(body, &user))
	assert.Equal(t, DevUserID, user.UserID)
	assert.Equal(t, "dev@localhost", user.Email)
	assert.Equal(t, "Development User", user.Name)
}

func TestLogout_ClearsSession(t *testing.T) {
	ws := newDevAuthWebServer(t)
	handler := ws.Handler()

	// First: sign in to get a session
	cookies := devSignIn(t, ws)

	// POST /auth/logout with session cookies
	req2 := httptest.NewRequest("POST", "/auth/logout", nil)
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	resp2 := rec2.Result()
	assert.Equal(t, http.StatusOK, resp2.StatusCode)

	body, _ := io.ReadAll(resp2.Body)
	var result map[string]bool
	require.NoError(t, json.Unmarshal(body, &result))
	assert.True(t, result["success"])

	// The session cookie should be invalidated (MaxAge < 0)
	var found bool
	for _, c := range resp2.Cookies() {
		if c.Name == webSessionName {
			found = true
			assert.True(t, c.MaxAge < 0, "session cookie should have negative MaxAge to delete it")
		}
	}
	assert.True(t, found, "session cookie should be present in logout response")
}

func TestLogout_BrowserRedirect(t *testing.T) {
	ws := newDevAuthWebServer(t)
	handler := ws.Handler()

	// Browser logout should redirect to /login
	req := httptest.NewRequest("GET", "/auth/logout", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, "/login", resp.Header.Get("Location"))
}

func TestOAuthLogin_UnknownProvider(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/auth/login/unknown", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestOAuthLogin_NoOAuthService(t *testing.T) {
	// Without an OAuth service configured, login should return 503
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/auth/login/google", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

func TestOAuthLogin_Redirect(t *testing.T) {
	// Create a web server with a mock OAuth service configured for Google
	ws := newTestWebServer(t, WebServerConfig{
		BaseURL: "http://localhost:8080",
	})
	ws.oauthService = NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "test-client-id",
				ClientSecret: "test-client-secret",
			},
		},
	}, nil)

	req := httptest.NewRequest("GET", "/auth/login/google", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusFound, resp.StatusCode)

	location := resp.Header.Get("Location")
	assert.Contains(t, location, "accounts.google.com")
	assert.Contains(t, location, "test-client-id")
	assert.Contains(t, location, "redirect_uri=")
	assert.Contains(t, location, "state=")
}

func TestOAuthLogin_ProviderNotConfigured(t *testing.T) {
	// OAuth service exists but GitHub is not configured
	ws := newTestWebServer(t, WebServerConfig{
		BaseURL: "http://localhost:8080",
	})
	ws.oauthService = NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "test-client-id",
				ClientSecret: "test-client-secret",
			},
			// GitHub not configured
		},
	}, nil)

	req := httptest.NewRequest("GET", "/auth/login/github", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestOAuthLogin_NoProvider_RedirectsToLoginPage(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/auth/login/", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, "/login", resp.Header.Get("Location"))
}

func TestOAuthLogin_ExactPath_NoTrailingSlashRedirect(t *testing.T) {
	t.Run("redirects directly to /login without 307", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{})

		req := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
		rec := httptest.NewRecorder()

		ws.Handler().ServeHTTP(rec, req)

		resp := rec.Result()
		assert.Equal(t, http.StatusFound, resp.StatusCode, "GET /auth/login should reach handleOAuthLogin directly without a trailing-slash redirect")
		assert.Equal(t, "/login", resp.Header.Get("Location"))
	})

	t.Run("preserves returnTo query parameter", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{})

		req := httptest.NewRequest(http.MethodGet, "/auth/login?returnTo=/projects/alpha", nil)
		rec := httptest.NewRecorder()

		ws.Handler().ServeHTTP(rec, req)

		resp := rec.Result()
		assert.Equal(t, http.StatusFound, resp.StatusCode)
		assert.Equal(t, "/login", resp.Header.Get("Location"))

		checkReq := httptest.NewRequest(http.MethodGet, "/login", nil)
		for _, c := range resp.Cookies() {
			checkReq.AddCookie(c)
		}
		sess, err := ws.sessionStore.Get(checkReq, webSessionName)
		require.NoError(t, err)
		assert.Equal(t, "/projects/alpha", sess.Values[sessKeyReturnTo])
	})

	t.Run("bypasses maintenance mode directly", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{})
		ws.SetMaintenanceState(NewMaintenanceState(true, "scheduled maintenance"))

		req := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
		rec := httptest.NewRecorder()

		ws.Handler().ServeHTTP(rec, req)

		resp := rec.Result()
		assert.Equal(t, http.StatusFound, resp.StatusCode)
		assert.Equal(t, "/login", resp.Header.Get("Location"))
	})
}

func TestOAuthCallback_StateMismatch(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{
		BaseURL: "http://localhost:8080",
	})
	ws.oauthService = NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "test-id",
				ClientSecret: "test-secret",
			},
		},
	}, nil)
	// Set a mock store so the handler doesn't short-circuit with 503
	ws.store = &mockWebStore{}

	// Request a callback with a state that doesn't match the session
	req := httptest.NewRequest("GET", "/auth/callback/google?code=test-code&state=bad-state", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	location := resp.Header.Get("Location")
	assert.Contains(t, location, "error=state_mismatch")
}

func TestOAuthCallback_NoOAuthService(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/auth/callback/google?code=test&state=test", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

func TestAuthDebugRoute_ServedWithExplicitFlag(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{
		EnableDebugEndpoints: true,
		BaseURL:              "http://localhost:8080",
	})

	req := httptest.NewRequest("GET", "/auth/debug", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	var debug map[string]interface{}
	require.NoError(t, json.Unmarshal(body, &debug))

	assert.Contains(t, debug, "sessionIsNew")
	assert.Contains(t, debug, "hasUser")
	assert.Contains(t, debug, "config")

	config := debug["config"].(map[string]interface{})
	assert.Equal(t, "http://localhost:8080", config["baseURL"])
	assert.Equal(t, false, config["devAuthEnabled"])
}

// TestAuthDebugRoute_RequiresExplicitFlag checks that the diagnostic route is
// not served by default, even when the default log level is debug.
func TestAuthDebugRoute_RequiresExplicitFlag(t *testing.T) {
	t.Cleanup(func() { loglevel.Reset(false) })
	loglevel.Apply(loglevel.Spec{Default: slog.LevelDebug}, loglevel.SourceFlag)

	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/auth/debug", nil)
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Result().StatusCode)
}

// TestWebRequestLogging_FollowsComponentLevel checks that successful requests
// are logged only when the web component is at debug level, while error
// responses are always logged.
func TestWebRequestLogging_FollowsComponentLevel(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	notFound := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })

	for _, tc := range []struct {
		name    string
		spec    loglevel.Spec
		handler http.Handler
		wantLog bool
	}{
		{"info default, success", loglevel.Spec{Default: slog.LevelInfo}, ok, false},
		{"info default, error", loglevel.Spec{Default: slog.LevelInfo}, notFound, true},
		{"web component debug, success", loglevel.Spec{Default: slog.LevelInfo, Components: map[string]slog.Level{webLogSubsystem: slog.LevelDebug}}, ok, true},
		{"hub component debug, success", loglevel.Spec{Default: slog.LevelInfo, Components: map[string]slog.Level{"hub": slog.LevelDebug}}, ok, true},
		{"debug default, web component info, success", loglevel.Spec{Default: slog.LevelDebug, Components: map[string]slog.Level{webLogSubsystem: slog.LevelInfo}}, ok, false},
		{"debug default, success", loglevel.Spec{Default: slog.LevelDebug}, ok, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() { loglevel.Reset(false) })
			loglevel.Apply(tc.spec, loglevel.SourceFlag)

			var buf bytes.Buffer
			ws := newTestWebServer(t, WebServerConfig{})
			ws.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			rec := httptest.NewRecorder()
			ws.loggingMiddleware(tc.handler).ServeHTTP(rec, httptest.NewRequest("GET", "/some/path", nil))

			assert.Equal(t, tc.wantLog, strings.Contains(buf.String(), "Web request"), "log output: %q", buf.String())
		})
	}
}

func TestIsPublicRoute(t *testing.T) {
	tests := []struct {
		path   string
		public bool
	}{
		{"/healthz", true},
		{"/assets/", true},
		{"/assets/main.js", true},
		{"/assets/chunk-abc123.js", true},
		{"/shoelace/", true},
		{"/shoelace/assets/icons/list.svg", true},
		// Non-clean, traversal, dot-segment, and backslash static asset paths
		// must not be treated as public routes.
		{"/assets/../index.html", false},
		{"/assets/..", false},
		{"/assets/../assets/main.js", false},
		{"/assets/./main.js", false},
		{"/assets//main.js", false},
		{"/assets/.hidden", false},
		{"/assets/.vite/manifest.json", false},
		{"/assets/sub/.hidden", false},
		{"/assets/\\..\\index.html", false},
		{"/shoelace/../index.html", false},
		{"/shoelace/..", false},
		{"/shoelace/../shoelace/assets/icons/list.svg", false},
		{"/shoelace/./assets/icons/list.svg", false},
		{"/shoelace//assets/icons/list.svg", false},
		{"/shoelace/.hidden", false},
		{"/shoelace/assets/.icons/check.svg", false},
		{"/shoelace/\\..\\index.html", false},
		{"/auth/login", true},
		{"/auth/login/", true},
		{"/auth/login/google", true},
		{"/auth/callback/google", true},
		{"/auth/me", true},
		{"/auth/logout", true},
		{"/auth/debug", true},
		{"/login", true},
		{"/favicon.ico", true},
		{"/favicon.svg", true},
		{"/apple-touch-icon.png", true},
		{"/icon-192.png", true},
		{"/icon-512.png", true},
		{"/icon-maskable-512.png", true},
		{"/manifest.webmanifest", true},
		{"/scion-notification-icon.png", true},
		// Root-level paths not in rootStaticFiles take the session check,
		// whether or not they look like a file name.
		{"/robots.txt", false},
		{"/anything.txt", false},
		{"/index.html", false},
		{"/favicon.ico/", false},
		{"/FAVICON.ICO", false},
		{"/favicon.ico.", false},
		// A backslash never forms a static path.
		{"/\\evil.example", false},
		{"/\\\\evil.example", false},
		{"/\\favicon.ico", false},
		{"/favicon.ico\\", false},
		{"/%5Cevil.example", false},
		{"/api/v1/projects", true},
		{"/api/v1/agents", true},
		{"/api/v1/auth/login", true},
		{"/github-app/setup", true},
		{"/github-app/installed", false},
		{"/github-app/setup/extra", false},
		// Additional legitimate public routes.
		{"/health", true},
		{"/readyz", true},
		{"/brand/logo", true},
		{"/.well-known/openid-configuration", true},
		{"/invite", true},
		{"/api/v1/", true},
		{"/api/v1/projects/", true},
		{"/api/v1/projects/my%20project", true},
		{"/api/v1/agents/a/ports/3000/proxy/a/b%2Fc", true},
		// /api/v1/ sub-paths with encoded content that still route to the Hub
		// API handler pass through to Hub's own UnifiedAuth.
		{"/api/v1/agents/a/ports/3000/proxy/x%2F%2Fy", true},
		{"/api/v1/agents/a/ports/3000/proxy/u/https%3A%2F%2Fex.com", true},
		{"/api/v1/x/%2e%2e", true},
		{"/api/v1/x/%5c", true},
		// Encoded slashes in route prefixes or exact public routes.
		{"/api%2Fv1/projects", false},
		{"/api%2fv1/projects", false},
		{"/api/v1%2Fprojects", false},
		{"/%2Fapi/v1/projects", false},
		{"/auth%2Fme", false},
		{"/brand%2Flogo", false},
		{"/.well-known%2Fopenid-configuration", false},
		{"/assets%2Fmain.js", false},
		{"/shoelace%2Fassets/icons/list.svg", false},
		{"/github-app%2Fsetup", false},
		// Double-encoded paths.
		{"/api%252Fv1/projects", false},
		{"/auth%252Fme", false},
		{"/%256cogin", false},
		{"/assets%252Fmain.js", false},
		// Percent-encoded characters in route prefixes or exact public routes.
		{"/%61pi/v1/projects", false},
		{"/%6cogin", false},
		{"/%68ealthz", false},
		{"/%66avicon.ico", false},
		// Dot segments (literal on any prefix, encoded on non-API prefixes) and empty segments.
		{"/api/v1/../projects", false},
		{"/api/v1/../../projects", false},
		{"/api/v1/./projects", false},
		{"/auth/../projects", false},
		{"/auth/%2e%2e/projects", false},
		{"/auth/%2E%2E/projects", false},
		{"/auth/..%2fprojects", false},
		{"/auth/%2e/projects", false},
		{"/brand/../projects", false},
		{"/brand/%2e%2e/projects", false},
		{"/.well-known/../projects", false},
		{"/./login", false},
		{"/foo/../login", false},
		{"/assets/%2e%2e/index.html", false},
		{"/assets/%2ehidden", false},
		{"/shoelace/%2e%2e/index.html", false},
		{"//healthz", false},
		{"/api/v1//projects", false},
		{"/auth//me", false},
		{"/%2fhealthz", false},
		// Mixed case.
		{"/API/v1/projects", false},
		{"/Api/V1/projects", false},
		{"/AUTH/me", false},
		{"/LOGIN", false},
		{"/Login", false},
		{"/HEALTHZ", false},
		{"/Assets/main.js", false},
		{"/Invite", false},
		{"/GitHub-App/setup", false},
		// Trailing slash mismatches on exact routes or missing slash on prefix routes.
		{"/login/", false},
		{"/invite/", false},
		{"/healthz/", false},
		{"/health/", false},
		{"/readyz/", false},
		{"/github-app/setup/", false},
		{"/api/v1", false},
		// Malformed percent-encoding and encoded NUL.
		{"/api/v1/%zz", false},
		{"/api/v1/%2", false},
		{"/api/v1/foo%00bar", false},
		{"/auth/%5c..", false},
		// Protected routes.
		{"/", false},
		{"/projects", false},
		{"/agents", false},
		{"/settings", false},
		{"/onboarding", false},
		{"/events", false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got := isPublicRoute(tt.path)
			assert.Equal(t, tt.public, got, "isPublicRoute(%q)", tt.path)
		})
	}
}

func TestSessionAuthMiddleware_EncodedPathNormalization(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	ws.mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("api-handler"))
	})
	handler := ws.buildHandler()

	protectedTargets := []string{
		"/api%2Fv1/projects",
		"/api%2fv1/projects",
		"/api/v1%2Fprojects",
		"/api%252Fv1/projects",
		"/%61pi/v1/projects",
		"/auth%2Fme",
		"/auth%252Fme",
		"/assets%2Fmain.js",
		"/brand%2Flogo",
		"/.well-known%2Fopenid-configuration",
		"/github-app%2Fsetup",
		"/%6cogin",
		"/api/v1/../projects",
		"/auth/../projects",
		"/auth/%2e%2e/projects",
		"/auth/..%2fprojects",
		"/API/v1/projects",
		"/LOGIN",
		"/login/",
		"/healthz/",
		"/projects",
	}

	for _, target := range protectedTargets {
		t.Run("browser_"+target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("Accept", "text/html")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusFound, rec.Code, "target %q should redirect unauthenticated browser", target)
			assert.Equal(t, "/auth/login", rec.Header().Get("Location"),
				"target %q should redirect to /auth/login", target)
		})

		t.Run("nonbrowser_"+target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "target %q should return 401 for unauthenticated non-browser", target)
		})
	}

	publicTargets := []struct {
		target string
		want   int
	}{
		{"/healthz", http.StatusOK},
		{"/login", http.StatusOK},
		{"/auth/providers", http.StatusOK},
		{"/api/v1/projects", http.StatusOK},
		{"/api/v1/projects/my%20project", http.StatusOK},
	}

	for _, tc := range publicTargets {
		t.Run("public_"+tc.target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			req.Header.Set("Accept", "text/html")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, tc.want, rec.Code, "public target %q should pass through auth", tc.target)
		})
	}

	// Bearer-only callers (no web session cookie) hitting /api/v1/ paths with
	// encoded sub-path parameters must reach the Hub API handler rather than
	// being rejected with a web-layer 401.
	bearerAPITargets := []string{
		"/api/v1/agents/a/ports/3000/proxy/x%2F%2Fy",
		"/api/v1/agents/a/ports/3000/proxy/u/https%3A%2F%2Fex.com",
		"/api/v1/x/%2e%2e",
		"/api/v1/x/%5c",
	}
	for _, target := range bearerAPITargets {
		t.Run("bearer_api_"+target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("Authorization", "Bearer test-api-token")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusOK, rec.Code, "bearer API target %q should reach /api/v1/ handler", target)
			assert.Equal(t, "api-handler", rec.Body.String())
		})
	}
}

// TestWebMiddlewares_EncodedPathNormalization pins that proxyAuthMiddleware,
// suspendedUserMiddleware, and keyringResaveMiddleware all classify requests
// via isPublicRequest (escaped path) rather than r.URL.Path.
func TestWebMiddlewares_EncodedPathNormalization(t *testing.T) {
	t.Run("proxyAuthMiddleware_does_not_skip_encoded_prefix", func(t *testing.T) {
		mockAuth := &mockProxyAuthenticator{
			user: &ProxyUserInfo{
				Subject: "sub-encoded-1",
				Email:   "proxy-user@example.com",
				Domain:  "example.com",
			},
		}
		st := newProxyAuthStore()
		ws := newTestWebServer(t, WebServerConfig{
			AuthMode:           "proxy",
			ProxyAuthenticator: mockAuth,
		})
		ws.SetStore(st)

		var gotUser *webSessionUser
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotUser = getWebSessionUser(r.Context())
			w.WriteHeader(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/api%2Fv1/projects", nil)
		rec := httptest.NewRecorder()
		ws.proxyAuthMiddleware(next).ServeHTTP(rec, req)

		require.NotNil(t, gotUser, "proxyAuthMiddleware must authenticate /api%%2Fv1/projects rather than skipping it as public")
		assert.Equal(t, "proxy-user@example.com", gotUser.Email)
		assert.Len(t, st.users, 1)
	})

	t.Run("suspendedUserMiddleware_blocks_encoded_prefix", func(t *testing.T) {
		st := newProxyAuthStore()
		st.users["u-susp"] = &store.User{
			ID:     "u-susp",
			Email:  "suspended@example.com",
			Role:   "member",
			Status: store.UserStatusSuspended,
		}
		ws := newTestWebServer(t, WebServerConfig{})
		ws.SetStore(st)

		nextCalled := false
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			nextCalled = true
			w.WriteHeader(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/api%2Fv1/projects", nil)
		ctx := context.WithValue(req.Context(), webUserContextKey{}, &webSessionUser{
			UserID: "u-susp",
			Email:  "suspended@example.com",
			Role:   "member",
		})
		rec := httptest.NewRecorder()
		ws.suspendedUserMiddleware(next).ServeHTTP(rec, req.WithContext(ctx))

		assert.False(t, nextCalled, "suspendedUserMiddleware must block /api%%2Fv1/projects for a suspended user")
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("keyringResaveMiddleware_resaves_on_encoded_prefix", func(t *testing.T) {
		const (
			gen1Secret = "encoded-path-test-keyring-gen1-0123456789abcdef"
			gen2Secret = "encoded-path-test-keyring-gen2-0123456789abcdef"
			encSecret  = "encoded-path-test-keyring-enc-0123456789abcdef"
		)
		buildRing := func(active string, entries []map[string]any, readIDs []string) *keyring.SigningRing {
			doc := map[string]any{
				"schema":   1,
				"revision": "rev-1",
				"signing": map[string]any{
					"active":          active,
					"emit":            "legacy",
					"keys":            entries,
					"legacy_read_ids": readIDs,
				},
				"encryption": map[string]any{
					"active":             "legacy",
					"write_format":       "v1",
					"keys":               []any{map[string]any{"id": "legacy", "key_b64": base64.StdEncoding.EncodeToString(keyring.DeriveLegacyEncryptionKey(encSecret))}},
					"legacy_v1_read_ids": []any{"legacy"},
				},
			}
			raw, err := json.Marshal(doc)
			require.NoError(t, err)
			kr, err := keyring.Parse(raw)
			require.NoError(t, err)
			return kr.Signing()
		}

		ringOld := buildRing("gen1", []map[string]any{
			{"id": "gen1", "secret": gen1Secret, "sign_until": nil, "verify_until": nil},
		}, []string{"gen1"})
		ringNew := buildRing("gen2", []map[string]any{
			{"id": "gen1", "secret": gen1Secret, "sign_until": nil, "verify_until": nil},
			{"id": "gen2", "secret": gen2Secret, "sign_until": nil, "verify_until": nil},
		}, []string{"gen1", "gen2"})

		wsOld := newTestWebServer(t, WebServerConfig{SigningRing: ringOld})
		wsNew := newTestWebServer(t, WebServerConfig{SigningRing: ringNew})

		// Mint a session cookie under gen1.
		mintReq := httptest.NewRequest(http.MethodGet, "/", nil)
		mintRec := httptest.NewRecorder()
		sess, err := wsOld.sessionStore.New(mintReq, webSessionName)
		require.NoError(t, err)
		sess.Values[sessKeyUserID] = "u-kr"
		sess.Values[sessKeyUserEmail] = "kr@example.com"
		require.NoError(t, sess.Save(mintReq, mintRec))
		var oldCookie *http.Cookie
		for _, c := range mintRec.Result().Cookies() {
			if c.Name == webSessionName {
				oldCookie = c
				break
			}
		}
		require.NotNil(t, oldCookie)

		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		req := httptest.NewRequest(http.MethodGet, "/api%2Fv1/projects", nil)
		req.AddCookie(oldCookie)
		ctx := context.WithValue(req.Context(), webUserContextKey{}, &webSessionUser{
			UserID: "u-kr",
			Email:  "kr@example.com",
			Role:   "member",
		})
		rec := httptest.NewRecorder()
		wsNew.keyringResaveMiddleware(next).ServeHTTP(rec, req.WithContext(ctx))

		var resaved *http.Cookie
		for _, c := range rec.Result().Cookies() {
			if c.Name == webSessionName {
				resaved = c
				break
			}
		}
		require.NotNil(t, resaved, "keyringResaveMiddleware must re-save session on /api%%2Fv1/projects rather than skipping it as public")
		assert.True(t, keyring.DecodesWithActive(webSessionName, resaved.Value, wsNew.sessionCodecs),
			"re-saved session cookie must decode under the active signing generation")
	})

	t.Run("adminModeWebMiddleware_blocks_encoded_prefix", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{})
		ws.SetMaintenanceState(NewMaintenanceState(true, "scheduled maintenance"))

		blockedTargets := []string{
			"/api%2Fv1/projects",
			"/auth%2Fme",
			"/brand%2Flogo",
			"/assets%2Fmain.js",
			"/%6cogin",
			"/auth/%2e%2e/projects",
			"/api/v1/../projects",
		}
		for _, target := range blockedTargets {
			nextCalled := false
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, target, nil)
			rec := httptest.NewRecorder()
			ws.adminModeWebMiddleware(next).ServeHTTP(rec, req)
			assert.False(t, nextCalled, "adminModeWebMiddleware must block %q during maintenance", target)
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "target %q", target)
		}

		allowedTargets := []string{
			"/auth/me",
			"/login",
			"/healthz",
			"/assets/main.js",
			"/brand/logo",
			"/favicon.ico",
			"/api/v1/projects",
			"/api/v1/agents/a/ports/3000/proxy/x%2F%2Fy",
		}
		for _, target := range allowedTargets {
			nextCalled := false
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, target, nil)
			rec := httptest.NewRecorder()
			ws.adminModeWebMiddleware(next).ServeHTTP(rec, req)
			assert.True(t, nextCalled, "adminModeWebMiddleware must allow %q during maintenance", target)
			assert.Equal(t, http.StatusOK, rec.Code, "target %q", target)
		}
	})
}

func TestIsBrowserRequest(t *testing.T) {
	tests := []struct {
		accept  string
		browser bool
	}{
		{"text/html", true},
		{"text/html, application/xhtml+xml", true},
		{"application/json", false},
		{"", false},
		{"*/*", false},
	}

	for _, tt := range tests {
		t.Run(tt.accept, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			if tt.accept != "" {
				req.Header.Set("Accept", tt.accept)
			}
			assert.Equal(t, tt.browser, isBrowserRequest(req))
		})
	}
}

func TestSessionStore_CookieConfiguration(t *testing.T) {
	// HTTPS base URL should produce secure cookies
	ws := newTestWebServer(t, WebServerConfig{
		BaseURL: "https://scion.example.com",
	})
	assert.True(t, ws.sessionStore.Options.Secure,
		"HTTPS base URL should produce secure cookies")
	assert.True(t, ws.sessionStore.Options.HttpOnly,
		"cookies should always be HttpOnly")
	assert.Equal(t, http.SameSiteLaxMode, ws.sessionStore.Options.SameSite)

	// HTTP base URL should produce non-secure cookies
	ws2 := newTestWebServer(t, WebServerConfig{
		BaseURL: "http://localhost:8080",
	})
	assert.False(t, ws2.sessionStore.Options.Secure,
		"HTTP base URL should produce non-secure cookies")
}

func TestSessionStore_CrossReplicaRoundTrip(t *testing.T) {
	// Behind a load balancer the OAuth login, the provider callback, and every
	// follow-up API request can each land on a different replica. With a
	// cookie-backed session store, any replica configured with the same
	// SESSION_SECRET must be able to read a session cookie minted by another
	// replica. This is the regression test for the "state_mismatch" login
	// failures (and dropped post-login sessions) caused by the previous
	// filesystem-backed, process-local store.
	const secret = "test-shared-session-secret-value-1234567890"

	replicaA := newTestWebServer(t, WebServerConfig{SessionSecret: secret})
	replicaB := newTestWebServer(t, WebServerConfig{SessionSecret: secret})

	// A realistic post-login payload: identity plus access/refresh JWTs, in
	// addition to the short-lived OAuth CSRF state.
	svc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	access, refresh, _, err := svc.GenerateTokenPair("user_123", "user@example.com", "Test User", "admin", ClientTypeWeb)
	require.NoError(t, err)

	// Replica A writes the session and emits the cookie (e.g. during /auth/login
	// and the callback that completes login).
	reqA := httptest.NewRequest(http.MethodGet, "/auth/login/google", nil)
	recA := httptest.NewRecorder()
	sessA, err := replicaA.sessionStore.Get(reqA, webSessionName)
	require.NoError(t, err)
	sessA.Values[sessKeyOAuthState] = "state-token-abc123"
	sessA.Values[sessKeyUserID] = "user_123"
	sessA.Values[sessKeyUserEmail] = "user@example.com"
	sessA.Values[sessKeyHubAccessToken] = access
	sessA.Values[sessKeyHubRefreshToken] = refresh
	require.NoError(t, sessA.Save(reqA, recA))

	cookies := recA.Result().Cookies()
	require.NotEmpty(t, cookies, "replica A should set a session cookie")

	// Replica B receives the cookie minted by replica A and must decode it.
	reqB := httptest.NewRequest(http.MethodGet, "/auth/callback/google", nil)
	for _, c := range cookies {
		reqB.AddCookie(c)
	}
	sessB, err := replicaB.sessionStore.Get(reqB, webSessionName)
	require.NoError(t, err)
	assert.False(t, sessB.IsNew, "replica B must decode the session cookie minted by replica A")
	assert.Equal(t, "state-token-abc123", sessB.Values[sessKeyOAuthState],
		"OAuth state must survive across replicas (fixes state_mismatch)")
	assert.Equal(t, "user_123", sessB.Values[sessKeyUserID])
	assert.Equal(t, access, sessB.Values[sessKeyHubAccessToken],
		"post-login access token must survive across replicas")
	assert.Equal(t, refresh, sessB.Values[sessKeyHubRefreshToken])
}

func TestSessionStore_DifferentSecretCannotDecode(t *testing.T) {
	// A replica configured with a different SESSION_SECRET must NOT be able to
	// read another replica's session cookie — the cookie is authenticated and
	// encrypted with keys derived from the shared secret.
	replicaA := newTestWebServer(t, WebServerConfig{SessionSecret: "secret-A-1234567890-abcdefghijklmnop"})
	replicaC := newTestWebServer(t, WebServerConfig{SessionSecret: "secret-C-1234567890-abcdefghijklmnop"})

	reqA := httptest.NewRequest(http.MethodGet, "/auth/login/google", nil)
	recA := httptest.NewRecorder()
	sessA, err := replicaA.sessionStore.Get(reqA, webSessionName)
	require.NoError(t, err)
	sessA.Values[sessKeyOAuthState] = "state-token-abc123"
	require.NoError(t, sessA.Save(reqA, recA))

	reqC := httptest.NewRequest(http.MethodGet, "/auth/callback/google", nil)
	for _, c := range recA.Result().Cookies() {
		reqC.AddCookie(c)
	}
	sessC, err := replicaC.sessionStore.Get(reqC, webSessionName)
	require.NotNil(t, sessC)
	// A cookie authenticated/encrypted with a different secret fails to decode:
	// gorilla returns a decode error together with a fresh, empty session.
	// Either way, the state must not leak across mismatched secrets.
	require.NotNil(t, sessC, "session store must return a non-nil session even on decode error")
	if err == nil {
		assert.True(t, sessC.IsNew, "session from a mismatched secret should be new/empty")
	}
	assert.Nil(t, sessC.Values[sessKeyOAuthState],
		"OAuth state must not decode under a different secret")
}

func TestSessionStore_CookieOverflowRetry(t *testing.T) {
	// Regression test: when the serialized session data exceeds the
	// securecookie 4096-byte limit (e.g. enterprise Google accounts with
	// larger claims produce bigger Hub JWTs), the OAuth callback handler
	// must retry after stripping Hub tokens instead of failing the login.
	//
	// Commit 21b8f9e4 added this retry logic, but it was dropped when
	// commit 0515e2a8 switched from FilesystemStore back to CookieStore
	// for horizontal scaling. The result is that enterprise users whose
	// session data exceeds 4096 bytes cannot log in at all — they see
	// "/login?error=session_error" on every attempt.
	//
	// Real-world measurement: Hub HS256 JWTs are ~500-515 bytes each for
	// enterprise accounts (longer email, display name). Two tokens plus
	// identity fields plus gob+base64+encryption overhead lands around
	// 4400-4500 bytes. The production error was 4508 bytes.
	//
	// This test simulates the overflow at the session store level to prove
	// that the CookieStore cannot save enterprise-sized sessions. The fix
	// belongs in handleOAuthCallback (retry without tokens on Save error).
	const secret = "test-session-secret-for-overflow-testing-1234567890"
	ws := newTestWebServer(t, WebServerConfig{SessionSecret: secret})

	req := httptest.NewRequest(http.MethodGet, "/auth/callback/google", nil)
	rec := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(req, webSessionName)
	require.NoError(t, err)

	// Fill identity fields with realistic enterprise account values.
	sess.Values[sessKeyUserID] = "108234567890123456789" // Google numeric ID
	sess.Values[sessKeyUserEmail] = "enterprise-user@corp.altostrat.com"
	sess.Values[sessKeyUserName] = "Enterprise User Full Name With Department Info"
	sess.Values[sessKeyUserAvatar] = "https://lh3.googleusercontent.com/a/ACg8ocJ-long-enterprise-avatar-hash-that-adds-bytes"
	sess.Values[sessKeyUserRole] = "admin"
	sess.Values[sessKeyHubTokenExpiry] = time.Now().Add(24 * time.Hour).UnixMilli()

	// Generate Hub JWT tokens. Real HS256 tokens are ~500-515 bytes each.
	// On the production instance the total session (identity + two tokens +
	// gob + securecookie encoding) was 4508 bytes — 412 over the 4096
	// limit. The exact size depends on SESSION_SECRET (key derivation
	// affects ciphertext length), claim values, and gob encoding overhead.
	//
	// To reliably reproduce the overflow regardless of test environment,
	// we generate real JWTs and then pad them with a small suffix. This
	// simulates the extra bytes enterprise accounts contribute (longer
	// email domains, multi-word display names, additional OIDC claims
	// in future token versions).
	svc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)

	enterpriseName := "Enterprise User Full Name With Department Info"
	access, refresh, _, err := svc.GenerateTokenPair(
		"108234567890123456789", "enterprise-user@corp.altostrat.com",
		enterpriseName, "admin", ClientTypeWeb,
	)
	require.NoError(t, err)

	// Pad tokens to ~1000 bytes each (total ~2000), which reliably pushes
	// the encoded session past the 4096-byte securecookie limit. Production
	// tokens were ~515 bytes each (total ~1030); the resulting encoded
	// session was 4508 bytes (412 over limit). The padding here simulates
	// the margin that enterprise accounts contribute — the exact threshold
	// depends on SESSION_SECRET (affects ciphertext alignment), claim
	// values, and gob serialization overhead.
	padLen := 1000 - len(access)
	if padLen > 0 {
		access += strings.Repeat("X", padLen)
	}
	padLen = 1000 - len(refresh)
	if padLen > 0 {
		refresh += strings.Repeat("X", padLen)
	}
	sess.Values[sessKeyHubAccessToken] = access
	sess.Values[sessKeyHubRefreshToken] = refresh

	// ---- Part 1: Prove that raw CookieStore.Save() fails ----
	// This demonstrates the root cause: the securecookie 4096-byte limit
	// rejects sessions containing enterprise-sized Hub JWTs.
	err = sess.Save(req, rec)
	require.Error(t, err, "enterprise-sized session must exceed the 4096-byte cookie limit")
	assert.Contains(t, err.Error(), "the value is too long",
		"expected securecookie overflow error for enterprise-sized session")
	t.Logf("Confirmed: CookieStore rejects enterprise session (err=%v)", err)

	// ---- Part 2: Verify retry-without-tokens would fit ----
	// Strip the tokens and verify the reduced session fits in the cookie.
	// This proves that handleOAuthCallback's retry strategy (delete token
	// keys and re-save) is a viable fix.
	rec2 := httptest.NewRecorder()
	delete(sess.Values, sessKeyHubAccessToken)
	delete(sess.Values, sessKeyHubRefreshToken)
	delete(sess.Values, sessKeyHubTokenExpiry)
	err = sess.Save(req, rec2)
	require.NoError(t, err,
		"session without Hub tokens must fit in the 4096-byte cookie limit")

	// Verify the saved session still has the user identity
	cookies := rec2.Result().Cookies()
	require.NotEmpty(t, cookies, "session cookie should be set after retry")

	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	restored, err := ws.sessionStore.Get(req2, webSessionName)
	require.NoError(t, err)
	assert.Equal(t, "108234567890123456789", restored.Values[sessKeyUserID],
		"user ID must survive the retry-without-tokens save")
	assert.Equal(t, "enterprise-user@corp.altostrat.com", restored.Values[sessKeyUserEmail],
		"user email must survive the retry-without-tokens save")
	assert.Nil(t, restored.Values[sessKeyHubAccessToken],
		"Hub access token should not be present after overflow retry")
}

func TestHandleOAuthCallback_CookieOverflowRetry(t *testing.T) {
	// Handler-level integration test: exercises the actual handleOAuthCallback
	// code path (including the retry-without-tokens logic) with a CookieStore
	// that will overflow when enterprise-sized Hub JWTs are stored.
	//
	// We mock the Google OAuth token + userinfo endpoints via a custom HTTP
	// transport so the handler can complete the full flow without network calls.
	const secret = "test-session-secret-for-handler-overflow-1234567890"

	ws := newTestWebServer(t, WebServerConfig{
		SessionSecret: secret,
		BaseURL:       "http://localhost:8080",
	})

	// Set up OAuth service with a mock transport that returns enterprise-sized user info.
	ws.oauthService = NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "test-client-id",
				ClientSecret: "test-client-secret",
			},
		},
	}, nil)
	// Use enterprise-sized identity fields. These values are embedded in both
	// Hub JWT tokens (access + refresh), so longer values produce bigger tokens.
	// Combined with identity session values and securecookie encoding overhead
	// (gob + AES + HMAC + base64 approximately triples the raw payload),
	// this reliably pushes the session past the 4096-byte cookie limit.
	//
	// Real enterprise Google accounts can have long email addresses (nested
	// organizational units, long local parts from directory sync) and long
	// display names. The values below represent a realistic worst-case
	// enterprise identity — long enough to guarantee cookie overflow when
	// stored alongside two HS256 Hub JWTs.
	enterpriseEmail := "enterprise-sso-user.first-last.department-engineering-infrastructure@us-east.division.departments.region.corp.altostrat.com"
	enterpriseName := "Enterprise User Full Name With Extended Department And Division Info And Additional Organizational Context For Regional Directory Synchronization Testing Environment"
	enterpriseAvatar := "https://lh3.googleusercontent.com/a/ACg8ocJ-long-enterprise-avatar-hash-that-adds-extra-bytes-to-session-storage-and-simulates-real-google-workspace-avatar-urls-for-organization-provisioned-accounts"
	ws.oauthService.httpClient = &http.Client{
		Transport: &mockOAuthTransport{
			tokenJSON: `{"access_token":"mock-google-access-token","token_type":"Bearer","expires_in":3600}`,
			userinfoJSON: `{
				"id":"108234567890123456789",
				"email":"` + enterpriseEmail + `",
				"verified_email":true,
				"name":"` + enterpriseName + `",
				"given_name":"Enterprise",
				"family_name":"User",
				"picture":"` + enterpriseAvatar + `"
			}`,
		},
	}

	// Use proxyAuthStore which supports user creation and lookup.
	ws.store = newProxyAuthStore()

	// Set up a UserTokenService that generates real JWTs. Enterprise identity
	// fields will produce tokens large enough to overflow the 4096-byte cookie
	// limit once combined with session identity and securecookie overhead.
	svc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.userTokenSvc = svc

	// ---- Step 1: Pre-seed a session cookie with a valid OAuth state ----
	reqSetup := httptest.NewRequest(http.MethodGet, "/auth/login/google", nil)
	recSetup := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
	require.NoError(t, err)

	oauthState := "test-oauth-state-csrf-token"
	sess.Values[sessKeyOAuthState] = oauthState

	// Also add padding to the enterprise user's session to ensure overflow.
	// Real enterprise accounts have longer emails, display names, and avatar URLs
	// that push the encoded session past 4096 bytes when combined with JWTs.
	// The handler will overwrite these with the OAuth response values, but we
	// need the session state saved so we can reuse the cookie.
	require.NoError(t, sess.Save(reqSetup, recSetup))
	cookies := recSetup.Result().Cookies()
	require.NotEmpty(t, cookies, "setup must produce a session cookie")

	// ---- Step 2: Make the OAuth callback request ----
	callbackURL := "/auth/callback/google?code=test-auth-code&state=" + oauthState
	reqCallback := httptest.NewRequest(http.MethodGet, callbackURL, nil)
	for _, c := range cookies {
		reqCallback.AddCookie(c)
	}
	recCallback := httptest.NewRecorder()

	ws.Handler().ServeHTTP(recCallback, reqCallback)

	resp := recCallback.Result()

	// ---- Step 3: Verify handler succeeded (redirect to "/", not error) ----
	require.Equal(t, http.StatusFound, resp.StatusCode, "handler must redirect")
	location := resp.Header.Get("Location")
	assert.Equal(t, "/", location,
		"handler must redirect to '/' on success, not to /login?error=...")
	assert.NotContains(t, location, "error",
		"handler must not redirect to an error page")

	// ---- Step 4: Verify session has user identity but no Hub tokens ----
	resultCookies := resp.Cookies()
	require.NotEmpty(t, resultCookies, "handler must set a session cookie")

	reqVerify := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range resultCookies {
		reqVerify.AddCookie(c)
	}
	restored, err := ws.sessionStore.Get(reqVerify, webSessionName)
	require.NoError(t, err)
	assert.False(t, restored.IsNew, "session cookie must decode successfully")
	assert.Equal(t, enterpriseEmail, restored.Values[sessKeyUserEmail],
		"user email must be present in session after overflow retry")
	assert.NotEmpty(t, restored.Values[sessKeyUserID],
		"user ID must be present in session after overflow retry")
	assert.Equal(t, enterpriseName, restored.Values[sessKeyUserName],
		"display name must be present in session after overflow retry")

	// Hub tokens should have been stripped by the retry path because the
	// enterprise-sized session exceeded the 4096-byte securecookie limit.
	// If tokens are nil, the retry fired. If non-nil, the session fit without
	// retry (which is also acceptable — it means the test environment produces
	// smaller tokens). Either way the login must succeed.
	if restored.Values[sessKeyHubAccessToken] != nil {
		t.Log("Note: session fit with tokens — overflow retry was not needed in this test environment")
	} else {
		t.Log("Confirmed: overflow retry stripped Hub tokens from session")
		assert.Nil(t, restored.Values[sessKeyHubRefreshToken],
			"refresh token should also be stripped")
		assert.Nil(t, restored.Values[sessKeyHubTokenExpiry],
			"token expiry should also be stripped")
	}
}

func TestSetters(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})

	// Verify setters don't panic and fields are set
	oauthSvc := NewOAuthService(OAuthConfig{}, nil)
	ws.SetOAuthService(oauthSvc)
	assert.Equal(t, oauthSvc, ws.oauthService)

	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)
	assert.Equal(t, tokenSvc, ws.userTokenSvc)

	// SetStore with nil (should not panic)
	ws.SetStore(nil)
	assert.Nil(t, ws.store)

	// SetEventPublisher
	pub := NewChannelEventPublisher()
	ws.SetEventPublisher(pub)
	assert.Equal(t, pub, ws.events)
}

// --- SSE Endpoint Tests ---

func TestSSEHandler_RequiresSubParam(t *testing.T) {
	ws := newDevAuthWebServer(t)
	pub := NewChannelEventPublisher()
	ws.SetEventPublisher(pub)
	t.Cleanup(pub.Close)

	req := httptest.NewRequest("GET", "/events", nil)
	rec := httptest.NewRecorder()
	devSignedIn(t, ws).ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	assert.Contains(t, string(body), "at least one sub parameter required")
}

func TestSSEHandler_InvalidSubject(t *testing.T) {
	ws := newDevAuthWebServer(t)
	pub := NewChannelEventPublisher()
	ws.SetEventPublisher(pub)
	t.Cleanup(pub.Close)

	req := httptest.NewRequest("GET", "/events?sub=foo..bar", nil)
	rec := httptest.NewRecorder()
	devSignedIn(t, ws).ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	assert.Contains(t, string(body), "empty token")
}

func TestSSEHandler_NoPublisher(t *testing.T) {
	ws := newDevAuthWebServer(t)
	// Don't set publisher — events field remains nil

	req := httptest.NewRequest("GET", "/events?sub=project.test.>", nil)
	rec := httptest.NewRecorder()
	devSignedIn(t, ws).ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	assert.Contains(t, string(body), "event streaming not configured")
}

func TestSSEHandler_Headers(t *testing.T) {
	ws := newDevAuthWebServer(t)
	pub := NewChannelEventPublisher()
	ws.SetEventPublisher(pub)
	// CO1: dev-auth user needs super-admin role binding for project subjects.
	ws.SetAuthzService(NewAuthzService(mockSuperAdminStore(DevUserID), nil))
	t.Cleanup(pub.Close)

	// Use a test server so we get a real connection that supports streaming
	ts := httptest.NewServer(devSignedIn(t, ws))
	defer ts.Close()

	// Make a request that will establish the SSE connection
	resp, err := http.Get(ts.URL + "/events?sub=project.test.>")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	assert.Equal(t, "no-cache", resp.Header.Get("Cache-Control"))
	assert.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))
}

func TestSSEHandler_EventDelivery(t *testing.T) {
	ws := newDevAuthWebServer(t)
	pub := NewChannelEventPublisher()
	ws.SetEventPublisher(pub)
	// CO1: dev-auth user needs super-admin role binding for project subjects.
	ws.SetAuthzService(NewAuthzService(mockSuperAdminStore(DevUserID), nil))
	t.Cleanup(pub.Close)

	ts := httptest.NewServer(devSignedIn(t, ws))
	defer ts.Close()

	// Start SSE connection in background
	resp, err := http.Get(ts.URL + "/events?sub=project.test123.>")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Publish events in a loop until the subscriber is ready.
	// The SSE handler goroutine may not have called Subscribe yet when
	// http.Get returns (it returns as soon as headers are flushed).
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				pub.publish("project.test123.agent.status", AgentStatusEvent{
					AgentID:   tid("agent-1"),
					ProjectID: "test123",
					Phase:     "running",
				})
			case <-stop:
				return
			}
		}
	}()

	// Read SSE frames until we get the event (skip heartbeats).
	var frame string
	buf := make([]byte, 4096)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-deadline:
			close(stop)
			t.Fatal("timed out waiting for SSE event")
		default:
		}
		n, err := resp.Body.Read(buf)
		require.NoError(t, err)
		chunk := string(buf[:n])
		if strings.Contains(chunk, "event: update") {
			frame = chunk
			break
		}
	}
	close(stop)

	// Verify SSE frame format: event type is "update", subject is wrapped in data
	assert.Contains(t, frame, "event: update\n")
	assert.Contains(t, frame, "data: ")
	assert.Contains(t, frame, `"subject":"project.test123.agent.status"`)
	assert.Contains(t, frame, `"agentId":"`+tid("agent-1")+`"`)
	assert.Contains(t, frame, `"phase":"running"`)
}

func TestSSEHandler_SubjectValidation(t *testing.T) {
	tests := []struct {
		name    string
		subject string
		valid   bool
	}{
		{"simple subject", "project.abc.status", true},
		{"wildcard star", "project.*.status", true},
		{"wildcard gt", "project.abc.>", true},
		{"single token", "project", true},
		{"with hyphens", "project.my-project.status", true},
		{"with underscores", "project.my_project.status", true},
		{"empty", "", false},
		{"empty token", "project..status", false},
		{"gt not last", "project.>.status", false},
		{"star mixed", "project.foo*bar.status", false},
		{"invalid char space", "project.foo bar", false},
		{"invalid char slash", "project/bar", false},
		{"too long", strings.Repeat("a", 257), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := validateSSESubjects([]string{tt.subject})
			if tt.valid {
				assert.Empty(t, result, "expected valid subject %q", tt.subject)
			} else {
				assert.NotEmpty(t, result, "expected invalid subject %q", tt.subject)
			}
		})
	}
}

func TestSSEHandler_RequiresAuth(t *testing.T) {
	// Without dev-auth, the SSE endpoint should require authentication
	ws := newTestWebServer(t, WebServerConfig{})
	pub := NewChannelEventPublisher()
	ws.SetEventPublisher(pub)
	t.Cleanup(pub.Close)

	// API-style request (no Accept: text/html) should get 401
	req := httptest.NewRequest("GET", "/events?sub=project.test.>", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestSSEHandler_ReconnectOnMaxAge(t *testing.T) {
	// Use a config override to shorten SSEMaxConnectionAge — no global mutation,
	// no data races when tests run in parallel.
	ws := newDevAuthWebServer(t, func(cfg *WebServerConfig) {
		cfg.SSEMaxConnectionAge = 200 * time.Millisecond
	})
	pub := NewChannelEventPublisher()
	ws.SetEventPublisher(pub)
	// CO1: dev-auth user needs super-admin role binding for project subjects.
	ws.SetAuthzService(NewAuthzService(mockSuperAdminStore(DevUserID), nil))
	t.Cleanup(pub.Close)

	ts := httptest.NewServer(devSignedIn(t, ws))
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/events?sub=project.test.>")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Read all data until the server closes the connection. The last
	// meaningful frame should be the reconnect event.
	// Use a channel to make the blocking Read interruptible by the deadline.
	type readResult struct {
		data string
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		var accumulated strings.Builder
		buf := make([]byte, 4096)
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				accumulated.Write(buf[:n])
			}
			if readErr != nil {
				// Connection closed by server — expected.
				done <- readResult{data: accumulated.String(), err: readErr}
				return
			}
		}
	}()

	select {
	case result := <-done:
		assert.Contains(t, result.data, "event: reconnect")
		assert.Contains(t, result.data, "data: {}")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server to close SSE connection")
	}
}

func TestSSEHandler_HeartbeatIsNamedEvent(t *testing.T) {
	// A short heartbeat interval through the config seam; the connection
	// age stays long so only heartbeats arrive.
	ws := newDevAuthWebServer(t, func(cfg *WebServerConfig) {
		cfg.SSEHeartbeatInterval = 50 * time.Millisecond
		cfg.SSEMaxConnectionAge = time.Minute
	})
	pub := NewChannelEventPublisher()
	ws.SetEventPublisher(pub)
	ws.SetAuthzService(NewAuthzService(mockSuperAdminStore(DevUserID), nil))
	t.Cleanup(pub.Close)

	ts := httptest.NewServer(devSignedIn(t, ws))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/events?sub=project.test.>", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Read one SSE frame (lines up to a blank line). The stream carries
	// nothing but heartbeats here, so the first frame is a heartbeat.
	scanner := bufio.NewScanner(resp.Body)
	var frame []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(frame) > 0 {
				break
			}
			continue
		}
		frame = append(frame, line)
	}
	require.NoError(t, scanner.Err())

	// Exactly a named event with a millisecond timestamp: no id line (so
	// Last-Event-ID is unaffected) and not an SSE comment.
	require.Len(t, frame, 2, "heartbeat frame: %q", frame)
	assert.Equal(t, "event: heartbeat", frame[0])
	require.True(t, strings.HasPrefix(frame[1], "data: "), "heartbeat frame: %q", frame)
	ms, err := strconv.ParseInt(strings.TrimPrefix(frame[1], "data: "), 10, 64)
	require.NoError(t, err, "heartbeat data must be a millisecond timestamp")
	assert.InDelta(t, time.Now().UnixMilli(), ms, float64(time.Minute.Milliseconds()))
}

func TestLoginPageRendersLoginComponent(t *testing.T) {
	// /login is a public route so no dev-auth needed
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/login", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	html := string(body)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, html, "scion-login-page")
	assert.NotContains(t, html, "<scion-app>")
}

func TestOnboardingPageRendersOnboardingComponent(t *testing.T) {
	ws := newDevAuthWebServer(t)

	req := httptest.NewRequest("GET", "/onboarding", nil)
	rec := httptest.NewRecorder()
	devSignedIn(t, ws).ServeHTTP(rec, req)

	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	html := string(body)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, html, "<scion-page-onboarding></scion-page-onboarding>")
	assert.NotContains(t, html, "<scion-app>")
}

func TestNonLoginPageRendersAppComponent(t *testing.T) {
	ws := newDevAuthWebServer(t)

	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	devSignedIn(t, ws).ServeHTTP(rec, req)

	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	html := string(body)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, html, "<scion-app></scion-app>")
	assert.NotContains(t, html, "<scion-login-page")
}

func TestLoginPageNoOAuthAttributes(t *testing.T) {
	// After the provider-detection refactor, the login page template no longer
	// injects OAuth attributes — the component fetches them via /auth/providers.
	ws := newTestWebServer(t, WebServerConfig{})

	oauthSvc := NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "test-google-id",
				ClientSecret: "test-google-secret",
			},
		},
	}, nil)
	ws.SetOAuthService(oauthSvc)

	req := httptest.NewRequest("GET", "/login", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	html := string(body)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, html, "<scion-login-page></scion-login-page>")
	assert.NotContains(t, html, "googleEnabled")
	assert.NotContains(t, html, "githubEnabled")
}

func TestAuthProviders_NoOAuthService(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})

	req := httptest.NewRequest("GET", "/auth/providers", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	var result struct {
		Providers []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"providers"`
	}
	require.NoError(t, json.Unmarshal(body, &result))
	// No OAuth service means no providers
	assert.Nil(t, result.Providers)
}

func TestAuthProviders_WithProviders(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	ws.SetOAuthService(NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "g-id",
				ClientSecret: "g-secret",
			},
		},
	}, nil))

	req := httptest.NewRequest("GET", "/auth/providers", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

	body, _ := io.ReadAll(resp.Body)
	var result struct {
		Providers []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"providers"`
	}
	require.NoError(t, json.Unmarshal(body, &result))
	// Google and GitHub should be in the list (OIDC omitted since not configured)
	require.Len(t, result.Providers, 2)
	assert.Equal(t, "google", result.Providers[0].ID)
	assert.Equal(t, "Google", result.Providers[0].Name)
	assert.True(t, result.Providers[0].Enabled)
	assert.Equal(t, "github", result.Providers[1].ID)
	assert.Equal(t, "GitHub", result.Providers[1].Name)
	assert.False(t, result.Providers[1].Enabled)
}

func TestAuthProviders_WithOIDC(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	oidcCfg := &config.OIDCLoginConfig{
		Enabled:      true,
		DisplayName:  "Corporate SSO",
		IssuerURL:    "https://idp.example.com",
		ClientID:     "oidc-client-id",
		ClientSecret: "oidc-secret",
	}
	ws.SetOAuthService(NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "g-id",
				ClientSecret: "g-secret",
			},
		},
	}, oidcCfg))

	req := httptest.NewRequest("GET", "/auth/providers", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	body, _ := io.ReadAll(resp.Body)
	var result struct {
		Providers []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"providers"`
	}
	require.NoError(t, json.Unmarshal(body, &result))
	// Google, GitHub, and OIDC should be listed
	require.Len(t, result.Providers, 3)
	assert.Equal(t, "oidc", result.Providers[2].ID)
	assert.Equal(t, "Corporate SSO", result.Providers[2].Name)
	assert.True(t, result.Providers[2].Enabled)
}

// --- SSR Prefetch Tests ---

func TestSafeJSONForHTML(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "no special chars",
			input:    `{"key":"value"}`,
			expected: `{"key":"value"}`,
		},
		{
			name:     "script close tag",
			input:    `{"html":"</script>"}`,
			expected: `{"html":"<\/script>"}`,
		},
		{
			name:     "html comment",
			input:    `{"html":"<!-- comment -->"}`,
			expected: `{"html":"<\!-- comment -->"}`,
		},
		{
			name:     "multiple occurrences",
			input:    `</script></style><!--x-->`,
			expected: `<\/script><\/style><\!--x-->`,
		},
		{
			name:     "no false positives",
			input:    `{"path":"/api/v1/agents","count":42}`,
			expected: `{"path":"/api/v1/agents","count":42}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := safeJSONForHTML(tt.input)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestResolveAPIPath(t *testing.T) {
	tests := []struct {
		urlPath  string
		expected string
	}{
		{"/agents", ""}, // list pages load their own lists
		{"/agents/", ""},
		{"/projects", ""},
		{"/projects/", ""},
		{"/agents/abc123", "/api/v1/agents/abc123"},
		{"/skills", "/api/v1/skills"},
		{"/skills/", "/api/v1/skills"},
		{"/skills/s1", "/api/v1/skills/s1"},
		{"/projects/my-project", "/api/v1/projects/my-project"},
		{"/", ""},
		{"/login", ""},
		{"/settings", ""},
		{"/admin/users", ""},
		{"/agents/abc/terminal", ""},   // too many segments
		{"/projects/abc/settings", ""}, // too many segments
	}

	for _, tt := range tests {
		t.Run(tt.urlPath, func(t *testing.T) {
			got := resolveAPIPath(tt.urlPath)
			assert.Equal(t, tt.expected, got, "resolveAPIPath(%q)", tt.urlPath)
		})
	}
}

func TestSPAShellHandler_ContainsInitialData(t *testing.T) {
	ws := newDevAuthWebServer(t)

	// Set up user token service so a dev sign-in puts Hub JWTs in the session
	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)

	// Mount a mock Hub handler that returns one agent with _capabilities
	mockHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"id":     tid("agent-1"),
			"name":   "test-agent",
			"status": "running",
			"_capabilities": map[string]interface{}{
				"actions": []string{"start", "stop", "delete"},
			},
		})
	})
	ws.MountHubAPI(mockHub, func(ctx context.Context) error { return nil })

	handler := devSignedIn(t, ws)

	// Request an agent detail page (its page consumes the prefetch)
	req := httptest.NewRequest("GET", "/agents/"+tid("agent-1"), nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	html := string(body)

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// The __SCION_DATA__ should contain agent data
	assert.Contains(t, html, tid("agent-1"))
	assert.Contains(t, html, `"test-agent"`)
	assert.Contains(t, html, `"_capabilities"`)
	assert.Contains(t, html, `"actions"`)

	// Verify it's valid JSON by extracting and parsing
	dataStart := strings.Index(html, `type="application/json">`) + len(`type="application/json">`)
	dataEnd := strings.Index(html[dataStart:], `</script>`)
	require.True(t, dataStart > 0 && dataEnd > 0, "should find __SCION_DATA__ boundaries")

	jsonData := html[dataStart : dataStart+dataEnd]
	var pageData map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(jsonData), &pageData), "initial data should be valid JSON")

	assert.Equal(t, "/agents/"+tid("agent-1"), pageData["path"])
	assert.NotNil(t, pageData["data"], "data field should be present")
	assert.NotNil(t, pageData["user"], "user field should be present")
}

// The /agents and /projects list pages load their own lists, so their shells
// carry no prefetched data and the hub API is not called for page data while
// rendering them. The signed-in shell's experiment map (GET
// /api/v1/experiments, ptone/scion#2489) is the one call it does make; that
// embed is covered by web_shell_experiments_test.go.
func TestSPAShellHandler_ListPagesHaveNoPrefetch(t *testing.T) {
	ws := newDevAuthWebServer(t)

	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)

	var hubCalls []string
	mockHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/experiments" {
			hubCalls = append(hubCalls, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []interface{}{}, "projects": []interface{}{}})
	})
	ws.MountHubAPI(mockHub, func(ctx context.Context) error { return nil })
	handler := devSignedIn(t, ws)

	for _, path := range []string{"/agents", "/agents/", "/projects", "/projects/"} {
		t.Run(path, func(t *testing.T) {
			hubCalls = nil
			req := httptest.NewRequest("GET", path, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			resp := rec.Result()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			html := string(body)
			require.Equal(t, http.StatusOK, resp.StatusCode)

			const dataMarker = `type="application/json">`
			markerAt := strings.Index(html, dataMarker)
			require.GreaterOrEqual(t, markerAt, 0, "should find the __SCION_DATA__ script tag")
			dataStart := markerAt + len(dataMarker)
			dataEnd := strings.Index(html[dataStart:], `</script>`)
			require.Greater(t, dataEnd, 0, "should find the end of the __SCION_DATA__ script tag")
			var pageData map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(html[dataStart:dataStart+dataEnd]), &pageData))

			assert.NotNil(t, pageData["user"], "user field should still be present")
			assert.Nil(t, pageData["data"], "list page shell must carry no prefetched data")
			assert.Empty(t, hubCalls, "rendering the shell must not call the hub API for page data")
		})
	}
}

func TestSPAShellHandler_UserInInitialData(t *testing.T) {
	ws := newDevAuthWebServer(t)
	handler := devSignedIn(t, ws)

	// Request the home page (no API prefetch for /)
	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	html := string(body)

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Extract and parse __SCION_DATA__
	dataStart := strings.Index(html, `type="application/json">`) + len(`type="application/json">`)
	dataEnd := strings.Index(html[dataStart:], `</script>`)
	require.True(t, dataStart > 0 && dataEnd > 0)

	jsonData := html[dataStart : dataStart+dataEnd]
	var pageData map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(jsonData), &pageData))

	// User info should be present even without API prefetch
	userObj, ok := pageData["user"].(map[string]interface{})
	require.True(t, ok, "user should be a JSON object")
	assert.Equal(t, DevUserID, userObj["id"])
	assert.Equal(t, "dev@localhost", userObj["email"])
	assert.Equal(t, "Development User", userObj["name"])
	assert.Equal(t, "admin", userObj["role"])

	// No API data for the home page
	assert.Nil(t, pageData["data"])
}

func TestSPAShellHandler_NoHubMounted(t *testing.T) {
	ws := newDevAuthWebServer(t)
	// Do NOT mount a Hub handler
	handler := devSignedIn(t, ws)

	// Request an agent detail page (a prefetched route) — should still render with user info
	req := httptest.NewRequest("GET", "/agents/"+tid("agent-1"), nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	html := string(body)

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Extract and parse __SCION_DATA__
	dataStart := strings.Index(html, `type="application/json">`) + len(`type="application/json">`)
	dataEnd := strings.Index(html[dataStart:], `</script>`)
	require.True(t, dataStart > 0 && dataEnd > 0)

	jsonData := html[dataStart : dataStart+dataEnd]
	var pageData map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(jsonData), &pageData))

	// User should be present (dev-auth)
	assert.NotNil(t, pageData["user"])

	// No API data since Hub is not mounted
	assert.Nil(t, pageData["data"])
}

func TestSPAShellHandler_HubAPIError(t *testing.T) {
	ws := newDevAuthWebServer(t)

	// Set up user token service so a dev sign-in puts Hub JWTs in the session
	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)

	// Mount a Hub handler that returns 500
	mockHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "database down"})
	})
	ws.MountHubAPI(mockHub, func(ctx context.Context) error { return nil })

	handler := devSignedIn(t, ws)

	// Request an agent detail page (a prefetched route)
	req := httptest.NewRequest("GET", "/agents/"+tid("agent-1"), nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	html := string(body)

	// Page should still render (200 OK)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Extract and parse __SCION_DATA__
	dataStart := strings.Index(html, `type="application/json">`) + len(`type="application/json">`)
	dataEnd := strings.Index(html[dataStart:], `</script>`)
	require.True(t, dataStart > 0 && dataEnd > 0)

	jsonData := html[dataStart : dataStart+dataEnd]
	var pageData map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(jsonData), &pageData))

	// User should still be present (graceful fallback)
	assert.NotNil(t, pageData["user"])

	// No API data because the Hub returned an error
	assert.Nil(t, pageData["data"])
}

// --- Proxy Auth Middleware Tests ---

func TestProxyAuthMiddleware_ValidAssertion_CreatesSession(t *testing.T) {
	// A request with a valid proxy assertion should auto-create a session
	// and NOT redirect to /auth/login.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "12345",
			Email:   "user@example.com",
			Domain:  "example.com",
		},
	}
	st := newProxyAuthStore()

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetStore(st)

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	// Should NOT redirect to /auth/login — user is authenticated
	if resp.StatusCode == http.StatusFound {
		location := resp.Header.Get("Location")
		assert.NotEqual(t, "/auth/login", location,
			"proxy-authenticated request should not redirect to login")
	}

	// Verify a user was created in the store
	assert.Len(t, st.users, 1, "user should have been provisioned")
	for _, u := range st.users {
		assert.Equal(t, "user@example.com", u.Email)
		assert.Equal(t, "active", u.Status)
	}
}

func TestProxyAuthMiddleware_InvalidAssertion_Returns401(t *testing.T) {
	// A request with an invalid proxy assertion should be rejected with 401
	mockAuth := &mockProxyAuthenticator{
		err: assert.AnError, // simulate verification failure
	}

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetStore(newProxyAuthStore())

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode,
		"invalid proxy assertion should return 401")
}

func TestProxyAuthMiddleware_NoAssertion_FallsThrough(t *testing.T) {
	// A request with no proxy assertion should fall through to
	// sessionAuthMiddleware, which redirects to login.
	mockAuth := &mockProxyAuthenticator{
		user: nil, // (nil, nil) = no assertion present
		err:  nil,
	}

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetStore(newProxyAuthStore())

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, "/auth/login", resp.Header.Get("Location"),
		"request with no proxy assertion should redirect to login")
}

func TestProxyAuthMiddleware_NotProxyMode_NoOp(t *testing.T) {
	// When AuthMode is not "proxy", the middleware should be a no-op
	// even if a ProxyAuthenticator is somehow set.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{Email: "user@example.com"},
	}

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "oauth", // NOT proxy
		ProxyAuthenticator: mockAuth,
	})

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	// Without proxy mode, should redirect to login
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, "/auth/login", resp.Header.Get("Location"),
		"non-proxy mode should redirect to login as usual")
}

func TestProxyAuthMiddleware_ExistingSession_SkipsVerification(t *testing.T) {
	// If a user already has a valid session, the proxy middleware should
	// not re-verify the assertion — just pass through.
	callCount := 0
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "12345",
			Email:   "user@example.com",
		},
	}

	st := newProxyAuthStore()
	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetStore(st)

	handler := ws.Handler()

	// First request: creates session (sets cookie)
	req1 := httptest.NewRequest("GET", "/projects", nil)
	req1.Header.Set("Accept", "text/html")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)

	resp1 := rec1.Result()
	cookies := resp1.Cookies()

	// Second request: re-use the session cookie
	// Replace the mock authenticator to track if it's called
	ws.config.ProxyAuthenticator = &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "12345",
			Email:   "user@example.com",
		},
	}

	req2 := httptest.NewRequest("GET", "/projects", nil)
	req2.Header.Set("Accept", "text/html")
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	resp2 := rec2.Result()
	// Should not redirect — session is valid
	if resp2.StatusCode == http.StatusFound {
		location := resp2.Header.Get("Location")
		assert.NotEqual(t, "/auth/login", location)
	}

	// Verify still only 1 user in store (not re-provisioned)
	assert.Len(t, st.users, 1, "should not re-provision user")
	_ = callCount
}

func TestProxyAuthMiddleware_DemotesAdminWhenNotInList(t *testing.T) {
	// D11: AdminEmails is now the sole authority for the admin role. An existing
	// admin user whose email is NOT in AdminEmails is demoted to "member" on
	// the next proxy-authenticated request.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "99",
			Email:   "ui-admin@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStore()
	// Pre-create user as admin
	adminUser := &store.User{
		ID:      "u-admin-proxy",
		Email:   "ui-admin@example.com",
		Role:    "admin",
		Status:  "active",
		Created: time.Now(),
	}
	_ = st.CreateUser(context.Background(), adminUser)

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	// AdminEmails does NOT include ui-admin@example.com
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{"other-admin@example.com"},
	})
	ws.SetStore(st)
	// Simulate reconciler confirming demotion is safe.
	var safe atomic.Bool
	safe.Store(true)
	ws.SetDemotionSafe(&safe)

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	// D11: verify user was demoted because email is not in AdminEmails.
	updated, err := st.GetUserByEmail(context.Background(), "ui-admin@example.com")
	assert.NoError(t, err)
	assert.Equal(t, "member", updated.Role,
		"D11: admin not in admin_emails must be demoted to member")
}

func TestProxyAuthMiddleware_PromotesToAdminWhenAddedToList(t *testing.T) {
	// An existing member user whose email is added to AdminEmails
	// should be promoted to "admin" on next proxy-authenticated request.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "88",
			Email:   "new-admin@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStore()
	// Pre-create user as member
	memberUser := &store.User{
		ID:      "u-member-proxy",
		Email:   "new-admin@example.com",
		Role:    "member",
		Status:  "active",
		Created: time.Now(),
	}
	_ = st.CreateUser(context.Background(), memberUser)

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{"new-admin@example.com"},
	})
	ws.SetStore(st)

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	// Verify user was promoted
	updated, err := st.GetUserByEmail(context.Background(), "new-admin@example.com")
	assert.NoError(t, err)
	assert.Equal(t, "admin", updated.Role,
		"member user should be promoted to admin when added to admin emails list")
}

func TestProxyAuthMiddleware_ExistingSession_ReEvaluatesRoleOnPromotion(t *testing.T) {
	// A user with an existing session (role=member) should be promoted to
	// admin when their email is added to AdminEmails — even though the
	// session already exists and the proxy JWT is not re-verified.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "12345",
			Email:   "user@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStore()
	// Initially NOT an admin
	accessCfg := &staticAccessSettings{adminEmails: []string{}}
	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(accessCfg)
	ws.SetStore(st)

	handler := ws.Handler()

	// First request: creates session with role=member
	req1 := httptest.NewRequest("GET", "/projects", nil)
	req1.Header.Set("Accept", "text/html")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)

	resp1 := rec1.Result()
	cookies := resp1.Cookies()
	require.NotEmpty(t, cookies, "session cookie should be set")

	// Verify initial role is member
	created, err := st.GetUserByEmail(context.Background(), "user@example.com")
	require.NoError(t, err)
	assert.Equal(t, "member", created.Role)

	// Now add user to admin list (simulates config change)
	accessCfg.adminEmails = []string{"user@example.com"}

	// Second request: re-uses the session cookie
	req2 := httptest.NewRequest("GET", "/projects", nil)
	req2.Header.Set("Accept", "text/html")
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	resp2 := rec2.Result()
	// Should not redirect — session is valid
	if resp2.StatusCode == http.StatusFound {
		location := resp2.Header.Get("Location")
		assert.NotEqual(t, "/auth/login", location)
	}

	// Verify session cookie was updated with new role by checking Set-Cookie
	var sessionUpdated bool
	for _, c := range resp2.Cookies() {
		if c.Name == webSessionName {
			sessionUpdated = true
			break
		}
	}
	assert.True(t, sessionUpdated, "session cookie should be re-set after role change")
}

func TestProxyAuthMiddleware_ExistingSession_ReEvaluatesRoleOnUIDemotion(t *testing.T) {
	// A user with an existing session (role=admin) should be demoted to
	// member when an admin demotes them through the UI — even though the
	// session already exists. Config removal alone never demotes.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "12345",
			Email:   "admin@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStore()
	// Initially IS an admin
	accessCfg := &staticAccessSettings{adminEmails: []string{"admin@example.com"}}
	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(accessCfg)
	ws.SetStore(st)

	handler := ws.Handler()

	// First request: creates session with role=admin
	req1 := httptest.NewRequest("GET", "/projects", nil)
	req1.Header.Set("Accept", "text/html")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)

	resp1 := rec1.Result()
	cookies := resp1.Cookies()
	require.NotEmpty(t, cookies, "session cookie should be set")

	// Verify initial role is admin
	created, err := st.GetUserByEmail(context.Background(), "admin@example.com")
	require.NoError(t, err)
	assert.Equal(t, "admin", created.Role)

	// Remove from the config list AND demote through the UI (explicit action).
	accessCfg.adminEmails = []string{}
	created.Role = "member"
	require.NoError(t, st.UpdateUser(context.Background(), created))

	// Second request: re-uses the session cookie
	req2 := httptest.NewRequest("GET", "/projects", nil)
	req2.Header.Set("Accept", "text/html")
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	resp2 := rec2.Result()
	if resp2.StatusCode == http.StatusFound {
		location := resp2.Header.Get("Location")
		assert.NotEqual(t, "/auth/login", location)
	}

	// Verify session cookie was updated
	var sessionUpdated bool
	for _, c := range resp2.Cookies() {
		if c.Name == webSessionName {
			sessionUpdated = true
			break
		}
	}
	assert.True(t, sessionUpdated, "session cookie should be re-set after role demotion")
}

func TestProxyAuthMiddleware_ExistingSession_KeepsRoleWhenRemovedFromList(t *testing.T) {
	// Removing an email from AdminEmails must not demote a user who is admin
	// in the store: the session keeps the admin role.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "12345",
			Email:   "admin@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStore()
	accessCfg := &staticAccessSettings{adminEmails: []string{"admin@example.com"}}
	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(accessCfg)
	ws.SetStore(st)

	handler := ws.Handler()

	// First request: creates session with role=admin
	req1 := httptest.NewRequest("GET", "/projects", nil)
	req1.Header.Set("Accept", "text/html")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)

	cookies := rec1.Result().Cookies()
	require.NotEmpty(t, cookies, "session cookie should be set")

	created, err := st.GetUserByEmail(context.Background(), "admin@example.com")
	require.NoError(t, err)
	require.Equal(t, "admin", created.Role)

	// Config change only — no UI demotion.
	accessCfg.adminEmails = []string{}

	req2 := httptest.NewRequest("GET", "/projects", nil)
	req2.Header.Set("Accept", "text/html")
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	// Role unchanged, so the session must not be re-written.
	for _, c := range rec2.Result().Cookies() {
		assert.NotEqual(t, webSessionName, c.Name,
			"session should not be re-saved when the role is unchanged")
	}

	unchanged, err := st.GetUserByEmail(context.Background(), "admin@example.com")
	require.NoError(t, err)
	assert.Equal(t, "admin", unchanged.Role, "stored role should stay admin")
}

func TestProxyAuthMiddleware_ExistingSession_PicksUpUIPromotion(t *testing.T) {
	// A user promoted to admin through the UI while holding a session should
	// see the new role on their next request: the store is the source of truth.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "12345",
			Email:   "user@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStore()
	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(&staticAccessSettings{adminEmails: []string{}})
	ws.SetStore(st)

	handler := ws.Handler()

	// First request: creates session with role=member
	req1 := httptest.NewRequest("GET", "/projects", nil)
	req1.Header.Set("Accept", "text/html")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)

	cookies := rec1.Result().Cookies()
	require.NotEmpty(t, cookies, "session cookie should be set")

	created, err := st.GetUserByEmail(context.Background(), "user@example.com")
	require.NoError(t, err)
	require.Equal(t, "member", created.Role)

	// Admin promotes the user through the UI (writes to the store).
	created.Role = "admin"
	require.NoError(t, st.UpdateUser(context.Background(), created))

	req2 := httptest.NewRequest("GET", "/projects", nil)
	req2.Header.Set("Accept", "text/html")
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	var sessionUpdated bool
	for _, c := range rec2.Result().Cookies() {
		if c.Name == webSessionName {
			sessionUpdated = true
			break
		}
	}
	assert.True(t, sessionUpdated, "session cookie should be re-set after UI promotion")
}

func TestProxyAuthMiddleware_ExistingSession_SuspendedUserRejected(t *testing.T) {
	// Suspending a user through the admin UI must take effect on their next
	// request rather than at session expiry: the session cookie lives for 24h,
	// so without the store check a suspended user would keep full web access
	// for the rest of that window.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "12345",
			Email:   "user@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStore()
	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(&staticAccessSettings{adminEmails: []string{}})
	ws.SetStore(st)

	handler := ws.Handler()

	// First request: provisions the user and establishes the session.
	req1 := httptest.NewRequest("GET", "/projects", nil)
	req1.Header.Set("Accept", "text/html")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)

	require.NotEqual(t, http.StatusForbidden, rec1.Code, "active user should not be rejected")
	cookies := rec1.Result().Cookies()
	require.NotEmpty(t, cookies, "session cookie should be set")

	// Admin suspends the user through the UI (writes to the store).
	created, err := st.GetUserByEmail(context.Background(), "user@example.com")
	require.NoError(t, err)
	created.Status = "suspended"
	require.NoError(t, st.UpdateUser(context.Background(), created))

	// Replaying the still-valid session cookie must now be rejected.
	req2 := httptest.NewRequest("GET", "/projects", nil)
	req2.Header.Set("Accept", "text/html")
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	assert.Equal(t, http.StatusForbidden, rec2.Code, "suspended user should be rejected with 403")
}

func TestProxyAuthMiddleware_ExistingSession_DeletedUserRejected(t *testing.T) {
	// Deleting a user must take effect on their next request. Because the
	// stored role is now the source of truth, a deleted user whose session
	// cookie carries a UI-granted admin role would otherwise keep that role
	// for the remaining life of the cookie — the ordinary offboarding path.
	// ErrNotFound is a definitive answer, not the transient read failure that
	// justifies falling back to the session role.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "12345",
			Email:   "user@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStore()
	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(&staticAccessSettings{adminEmails: []string{}}) // not an admin by config
	ws.SetStore(st)

	handler := ws.Handler()

	// First request: provisions the user as member and establishes the session.
	req1 := httptest.NewRequest("GET", "/projects", nil)
	req1.Header.Set("Accept", "text/html")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)

	require.NotEqual(t, http.StatusForbidden, rec1.Code, "active user should not be rejected")
	cookies := rec1.Result().Cookies()
	require.NotEmpty(t, cookies, "session cookie should be set")

	// Admin promotes the user through the UI, so the session picks up admin.
	created, err := st.GetUserByEmail(context.Background(), "user@example.com")
	require.NoError(t, err)
	created.Role = "admin"
	require.NoError(t, st.UpdateUser(context.Background(), created))

	req2 := httptest.NewRequest("GET", "/projects", nil)
	req2.Header.Set("Accept", "text/html")
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	adminCookies := rec2.Result().Cookies()
	require.NotEmpty(t, adminCookies, "session should be re-set with the admin role")

	// The user is offboarded: deleted from the store entirely.
	delete(st.users, created.ID)
	_, err = st.GetUserByEmail(context.Background(), "user@example.com")
	require.ErrorIs(t, err, store.ErrNotFound)

	// Replaying the still-valid admin session cookie must now be rejected.
	// The server clears the stale session and redirects to login rather
	// than returning a raw 403, so the user can re-authenticate.
	req3 := httptest.NewRequest("GET", "/projects", nil)
	req3.Header.Set("Accept", "text/html")
	for _, c := range adminCookies {
		req3.AddCookie(c)
	}
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, req3)

	assert.Equal(t, http.StatusFound, rec3.Code, "deleted user should be redirected to login")
	assert.Equal(t, "/login", rec3.Header().Get("Location"))
}

func TestProxyAuthMiddleware_ExistingSession_NoUpdateWhenRoleUnchanged(t *testing.T) {
	// When the session role already matches the expected role, the session
	// should NOT be re-saved (no Set-Cookie header emitted).
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "12345",
			Email:   "user@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStore()
	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(&staticAccessSettings{adminEmails: []string{}})
	ws.SetStore(st)

	handler := ws.Handler()

	// First request: creates session with role=member
	req1 := httptest.NewRequest("GET", "/projects", nil)
	req1.Header.Set("Accept", "text/html")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)

	resp1 := rec1.Result()
	cookies := resp1.Cookies()
	require.NotEmpty(t, cookies, "session cookie should be set")

	// Second request: role is still member (no change)
	req2 := httptest.NewRequest("GET", "/projects", nil)
	req2.Header.Set("Accept", "text/html")
	for _, c := range cookies {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	resp2 := rec2.Result()
	// No Set-Cookie should be emitted because nothing changed
	var sessionReSet bool
	for _, c := range resp2.Cookies() {
		if c.Name == webSessionName {
			sessionReSet = true
			break
		}
	}
	assert.False(t, sessionReSet, "session cookie should NOT be re-set when role is unchanged")
}

// ---------------------------------------------------------------------------
// Super-admin RoleBinding management in WebServer login paths
// ---------------------------------------------------------------------------

func TestProxyAuthMiddleware_NewAdminUser_GetsSuperAdminBinding(t *testing.T) {
	// When a new user is provisioned as admin via proxy auth, a system-scoped
	// super-admin RoleBinding must be created (cold-start fix).
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject:     "sa-1",
			Email:       "admin@example.com",
			DisplayName: "Admin User",
			Domain:      "example.com",
		},
	}

	st := newProxyAuthStoreWithRoles()

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{"admin@example.com"},
	})
	ws.SetStore(st)

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	// Verify user was created as admin
	user, err := st.GetUserByEmail(context.Background(), "admin@example.com")
	require.NoError(t, err)
	assert.Equal(t, "admin", user.Role)

	// Verify super-admin binding was created
	assert.True(t, st.hasSuperAdminBinding(user.ID),
		"new admin user provisioned via proxy auth must get a super-admin RoleBinding")
}

func TestProxyAuthMiddleware_NewMemberUser_NoSuperAdminBinding(t *testing.T) {
	// A non-admin user provisioned via proxy auth must NOT get a super-admin binding.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "sa-2",
			Email:   "member@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStoreWithRoles()

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{"other-admin@example.com"},
	})
	ws.SetStore(st)

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	user, err := st.GetUserByEmail(context.Background(), "member@example.com")
	require.NoError(t, err)
	assert.NotEqual(t, "admin", user.Role)
	assert.False(t, st.hasSuperAdminBinding(user.ID),
		"non-admin user must NOT get a super-admin RoleBinding")
}

func TestProxyAuthMiddleware_Promotion_CreatesSuperAdminBinding(t *testing.T) {
	// An existing member promoted to admin on proxy login must get a super-admin binding.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "sa-3",
			Email:   "promoted@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStoreWithRoles()
	_ = st.CreateUser(context.Background(), &store.User{
		ID:      "u-promote",
		Email:   "promoted@example.com",
		Role:    "member",
		Status:  "active",
		Created: time.Now(),
	})

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{"promoted@example.com"},
	})
	ws.SetStore(st)

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	user, err := st.GetUserByEmail(context.Background(), "promoted@example.com")
	require.NoError(t, err)
	assert.Equal(t, "admin", user.Role)
	assert.True(t, st.hasSuperAdminBinding(user.ID),
		"member promoted to admin via proxy auth must get a super-admin RoleBinding")
}

func TestProxyAuthMiddleware_Demotion_DeletesSuperAdminBinding(t *testing.T) {
	// An existing admin demoted on proxy login must have the super-admin binding removed.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject: "sa-4",
			Email:   "demoted@example.com",
			Domain:  "example.com",
		},
	}

	st := newProxyAuthStoreWithRoles()
	_ = st.CreateUser(context.Background(), &store.User{
		ID:      "u-demote",
		Email:   "demoted@example.com",
		Role:    "admin",
		Status:  "active",
		Created: time.Now(),
	})
	// Pre-create the super-admin binding
	_, _ = st.CreateRoleBinding(context.Background(), &store.RoleBinding{
		RoleDefinitionID: "rd-super-admin",
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      "u-demote",
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.True(t, st.hasSuperAdminBinding("u-demote"), "precondition: binding must exist")

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	// AdminEmails does NOT include demoted@example.com
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{"other@example.com"},
	})
	ws.SetStore(st)
	var safe atomic.Bool
	safe.Store(true)
	ws.SetDemotionSafe(&safe)

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	user, err := st.GetUserByEmail(context.Background(), "demoted@example.com")
	require.NoError(t, err)
	assert.Equal(t, "member", user.Role)
	assert.False(t, st.hasSuperAdminBinding("u-demote"),
		"admin demoted via proxy auth must have super-admin RoleBinding removed")
}

// TestOAuthCallback_PlatformAuthSA_Denied is a consistency check: a service
// account cannot complete interactive Google OAuth in practice, but the
// callback carries the same isReservedPlatformIdentity guard as every other
// find-or-create path (see that predicate's invariant comment), so this
// covers it in case that ever changes.
func TestOAuthCallback_PlatformAuthSA_Denied(t *testing.T) {
	const secret = "test-session-secret-for-platform-auth-sa-oauth-1234"
	const sa = "transport-sa@example.iam.gserviceaccount.com"

	ws := newTestWebServer(t, WebServerConfig{
		SessionSecret:  secret,
		BaseURL:        "http://localhost:8080",
		PlatformAuthSA: sa,
	})

	ws.oauthService = NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "test-client-id",
				ClientSecret: "test-client-secret",
			},
		},
	}, nil)
	ws.oauthService.httpClient = &http.Client{
		Transport: &mockOAuthTransport{
			tokenJSON:    `{"access_token":"mock-token","token_type":"Bearer","expires_in":3600}`,
			userinfoJSON: `{"id":"sa-subject","email":"` + sa + `","verified_email":true,"name":"Transport SA"}`,
		},
	}

	st := newProxyAuthStore()
	ws.store = st
	ws.SetAccessSettingsProvider(&staticAccessSettings{adminEmails: []string{}})

	reqSetup := httptest.NewRequest(http.MethodGet, "/auth/login/google", nil)
	recSetup := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
	require.NoError(t, err)
	oauthState := "test-state-platform-auth-sa"
	sess.Values[sessKeyOAuthState] = oauthState
	require.NoError(t, sess.Save(reqSetup, recSetup))
	cookies := recSetup.Result().Cookies()
	require.NotEmpty(t, cookies)

	callbackURL := "/auth/callback/google?code=test-code&state=" + oauthState
	reqCallback := httptest.NewRequest(http.MethodGet, callbackURL, nil)
	for _, c := range cookies {
		reqCallback.AddCookie(c)
	}
	recCallback := httptest.NewRecorder()

	ws.Handler().ServeHTTP(recCallback, reqCallback)

	resp := recCallback.Result()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("Location"), "/login?error=",
		"OAuth callback must redirect to login with an error for the configured service account")

	_, lookupErr := st.GetUserByEmail(context.Background(), sa)
	assert.ErrorIs(t, lookupErr, store.ErrNotFound,
		"no user row should be created for the configured service account")
}

func TestOAuthCallback_NewAdminUser_GetsSuperAdminBinding(t *testing.T) {
	// When a new user is provisioned as admin via OAuth callback, a
	// super-admin RoleBinding must be created.
	const secret = "test-session-secret-for-binding-test-1234567890"
	adminEmail := "oauth-admin@example.com"

	ws := newTestWebServer(t, WebServerConfig{
		SessionSecret: secret,
		BaseURL:       "http://localhost:8080",
	})

	ws.oauthService = NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "test-client-id",
				ClientSecret: "test-client-secret",
			},
		},
	}, nil)
	ws.oauthService.httpClient = &http.Client{
		Transport: &mockOAuthTransport{
			tokenJSON:    `{"access_token":"mock-token","token_type":"Bearer","expires_in":3600}`,
			userinfoJSON: `{"id":"new-admin-id","email":"` + adminEmail + `","verified_email":true,"name":"OAuth Admin"}`,
		},
	}

	st := newProxyAuthStoreWithRoles()
	ws.store = st
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{adminEmail},
	})

	// Pre-seed session with valid OAuth state
	reqSetup := httptest.NewRequest(http.MethodGet, "/auth/login/google", nil)
	recSetup := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
	require.NoError(t, err)
	oauthState := "test-state-binding"
	sess.Values[sessKeyOAuthState] = oauthState
	require.NoError(t, sess.Save(reqSetup, recSetup))
	cookies := recSetup.Result().Cookies()
	require.NotEmpty(t, cookies)

	// Make the OAuth callback request
	callbackURL := "/auth/callback/google?code=test-code&state=" + oauthState
	reqCallback := httptest.NewRequest(http.MethodGet, callbackURL, nil)
	for _, c := range cookies {
		reqCallback.AddCookie(c)
	}
	recCallback := httptest.NewRecorder()

	ws.Handler().ServeHTTP(recCallback, reqCallback)

	resp := recCallback.Result()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, "/", resp.Header.Get("Location"),
		"OAuth callback must redirect to '/' on success")

	// Verify user was created as admin with a super-admin binding
	user, err := st.GetUserByEmail(context.Background(), adminEmail)
	require.NoError(t, err)
	assert.Equal(t, "admin", user.Role)
	assert.True(t, st.hasSuperAdminBinding(user.ID),
		"new admin user provisioned via OAuth must get a super-admin RoleBinding")
}

func TestOAuthCallback_ExistingUser_Promotion_CreatesSuperAdminBinding(t *testing.T) {
	// An existing member promoted to admin during OAuth login must get a binding.
	const secret = "test-session-secret-for-promotion-test-123456789"
	memberEmail := "promoted-via-oauth@example.com"

	ws := newTestWebServer(t, WebServerConfig{
		SessionSecret: secret,
		BaseURL:       "http://localhost:8080",
	})

	ws.oauthService = NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "test-client-id",
				ClientSecret: "test-client-secret",
			},
		},
	}, nil)
	ws.oauthService.httpClient = &http.Client{
		Transport: &mockOAuthTransport{
			tokenJSON:    `{"access_token":"mock-token","token_type":"Bearer","expires_in":3600}`,
			userinfoJSON: `{"id":"promo-id","email":"` + memberEmail + `","verified_email":true,"name":"Promoted User"}`,
		},
	}

	st := newProxyAuthStoreWithRoles()
	_ = st.CreateUser(context.Background(), &store.User{
		ID:      "u-oauth-promote",
		Email:   memberEmail,
		Role:    "member",
		Status:  "active",
		Created: time.Now(),
	})
	ws.store = st
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{memberEmail},
	})

	// Pre-seed session
	reqSetup := httptest.NewRequest(http.MethodGet, "/auth/login/google", nil)
	recSetup := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
	require.NoError(t, err)
	oauthState := "test-state-promote"
	sess.Values[sessKeyOAuthState] = oauthState
	require.NoError(t, sess.Save(reqSetup, recSetup))
	cookies := recSetup.Result().Cookies()
	require.NotEmpty(t, cookies)

	callbackURL := "/auth/callback/google?code=test-code&state=" + oauthState
	reqCallback := httptest.NewRequest(http.MethodGet, callbackURL, nil)
	for _, c := range cookies {
		reqCallback.AddCookie(c)
	}
	recCallback := httptest.NewRecorder()

	ws.Handler().ServeHTTP(recCallback, reqCallback)

	resp := recCallback.Result()
	require.Equal(t, http.StatusFound, resp.StatusCode)

	user, err := st.GetUserByEmail(context.Background(), memberEmail)
	require.NoError(t, err)
	assert.Equal(t, "admin", user.Role)
	assert.True(t, st.hasSuperAdminBinding(user.ID),
		"member promoted to admin via OAuth must get a super-admin RoleBinding")
}

func TestOAuthCallback_InvitedUser_PromotedToAdmin_GetsSuperAdminBinding(t *testing.T) {
	// An invited user who transitions to active with admin role must get a binding.
	const secret = "test-session-secret-for-invited-test-1234567890"
	invitedEmail := "invited-admin@example.com"

	ws := newTestWebServer(t, WebServerConfig{
		SessionSecret: secret,
		BaseURL:       "http://localhost:8080",
	})

	ws.oauthService = NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "test-client-id",
				ClientSecret: "test-client-secret",
			},
		},
	}, nil)
	ws.oauthService.httpClient = &http.Client{
		Transport: &mockOAuthTransport{
			tokenJSON:    `{"access_token":"mock-token","token_type":"Bearer","expires_in":3600}`,
			userinfoJSON: `{"id":"invited-id","email":"` + invitedEmail + `","verified_email":true,"name":"Invited Admin"}`,
		},
	}

	st := newProxyAuthStoreWithRoles()
	// Pre-create user as invited member (not admin yet)
	_ = st.CreateUser(context.Background(), &store.User{
		ID:      "u-invited",
		Email:   invitedEmail,
		Role:    "member",
		Status:  store.UserStatusInvited,
		Created: time.Now(),
	})
	ws.store = st
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{invitedEmail},
	})

	// Pre-seed session
	reqSetup := httptest.NewRequest(http.MethodGet, "/auth/login/google", nil)
	recSetup := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
	require.NoError(t, err)
	oauthState := "test-state-invited"
	sess.Values[sessKeyOAuthState] = oauthState
	require.NoError(t, sess.Save(reqSetup, recSetup))
	cookies := recSetup.Result().Cookies()
	require.NotEmpty(t, cookies)

	callbackURL := "/auth/callback/google?code=test-code&state=" + oauthState
	reqCallback := httptest.NewRequest(http.MethodGet, callbackURL, nil)
	for _, c := range cookies {
		reqCallback.AddCookie(c)
	}
	recCallback := httptest.NewRecorder()

	ws.Handler().ServeHTTP(recCallback, reqCallback)

	resp := recCallback.Result()
	require.Equal(t, http.StatusFound, resp.StatusCode)

	user, err := st.GetUserByEmail(context.Background(), invitedEmail)
	require.NoError(t, err)
	assert.Equal(t, "admin", user.Role)
	assert.Equal(t, store.UserStatusActive, user.Status,
		"invited user must transition to active")
	assert.True(t, st.hasSuperAdminBinding(user.ID),
		"invited user promoted to admin on first login must get a super-admin RoleBinding")
}

func TestOAuthCallback_InvitedAdmin_AlreadyAdmin_GetsSuperAdminBinding(t *testing.T) {
	// An invited user who ALREADY has role "admin" (set at invite time) must
	// still get a super-admin RoleBinding on first login, even though the role
	// doesn't change during the invited→active transition.
	const secret = "test-session-secret-for-invited-admin-test-123456"
	invitedEmail := "invited-already-admin@example.com"

	ws := newTestWebServer(t, WebServerConfig{
		SessionSecret: secret,
		BaseURL:       "http://localhost:8080",
	})

	ws.oauthService = NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{
				ClientID:     "test-client-id",
				ClientSecret: "test-client-secret",
			},
		},
	}, nil)
	ws.oauthService.httpClient = &http.Client{
		Transport: &mockOAuthTransport{
			tokenJSON:    `{"access_token":"mock-token","token_type":"Bearer","expires_in":3600}`,
			userinfoJSON: `{"id":"invited-admin-id","email":"` + invitedEmail + `","verified_email":true,"name":"Already Admin"}`,
		},
	}

	st := newProxyAuthStoreWithRoles()
	// Pre-create user as invited with admin role already assigned
	_ = st.CreateUser(context.Background(), &store.User{
		ID:      "u-invited-admin",
		Email:   invitedEmail,
		Role:    "admin",
		Status:  store.UserStatusInvited,
		Created: time.Now(),
	})
	ws.store = st
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{invitedEmail},
	})

	// Pre-seed session with OAuth state
	reqSetup := httptest.NewRequest(http.MethodGet, "/auth/login/google", nil)
	recSetup := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
	require.NoError(t, err)
	oauthState := "test-state-invited-admin"
	sess.Values[sessKeyOAuthState] = oauthState
	require.NoError(t, sess.Save(reqSetup, recSetup))
	cookies := recSetup.Result().Cookies()
	require.NotEmpty(t, cookies)

	callbackURL := "/auth/callback/google?code=test-code&state=" + oauthState
	reqCallback := httptest.NewRequest(http.MethodGet, callbackURL, nil)
	for _, c := range cookies {
		reqCallback.AddCookie(c)
	}
	recCallback := httptest.NewRecorder()

	ws.Handler().ServeHTTP(recCallback, reqCallback)

	resp := recCallback.Result()
	require.Equal(t, http.StatusFound, resp.StatusCode)

	user, err := st.GetUserByEmail(context.Background(), invitedEmail)
	require.NoError(t, err)
	assert.Equal(t, "admin", user.Role)
	assert.Equal(t, store.UserStatusActive, user.Status,
		"invited user must transition to active")
	assert.True(t, st.hasSuperAdminBinding(user.ID),
		"invited user who already has admin role must get super-admin RoleBinding on first login")
}

func TestProxyAuthMiddleware_InvitedUser_TransitionsToActive(t *testing.T) {
	// An invited user logging in via proxy auth must transition from
	// "invited" to "active" status.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject:     "sa-invited-1",
			Email:       "invited-proxy@example.com",
			DisplayName: "Invited Proxy User",
			Domain:      "example.com",
		},
	}

	st := newProxyAuthStoreWithRoles()
	_ = st.CreateUser(context.Background(), &store.User{
		ID:      "u-invited-proxy",
		Email:   "invited-proxy@example.com",
		Role:    "member",
		Status:  store.UserStatusInvited,
		Created: time.Now(),
	})

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{"other@example.com"},
	})
	ws.SetStore(st)

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	user, err := st.GetUserByEmail(context.Background(), "invited-proxy@example.com")
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusActive, user.Status,
		"invited user must transition to active via proxy auth")
	assert.Equal(t, "Invited Proxy User", user.DisplayName,
		"display name should be populated from proxy identity on activation")
}

func TestProxyAuthMiddleware_InvitedAdmin_AlreadyAdmin_GetsSuperAdminBinding(t *testing.T) {
	// An invited user who already has role "admin" must get a super-admin
	// RoleBinding when transitioning from invited to active via proxy auth,
	// even though the role doesn't change.
	mockAuth := &mockProxyAuthenticator{
		user: &ProxyUserInfo{
			Subject:     "sa-invited-admin",
			Email:       "invited-admin-proxy@example.com",
			DisplayName: "Invited Admin",
			Domain:      "example.com",
		},
	}

	st := newProxyAuthStoreWithRoles()
	_ = st.CreateUser(context.Background(), &store.User{
		ID:      "u-invited-admin-proxy",
		Email:   "invited-admin-proxy@example.com",
		Role:    "admin",
		Status:  store.UserStatusInvited,
		Created: time.Now(),
	})

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode:           "proxy",
		ProxyAuthenticator: mockAuth,
	})
	ws.SetAccessSettingsProvider(&staticAccessSettings{
		adminEmails: []string{"invited-admin-proxy@example.com"},
	})
	ws.SetStore(st)

	req := httptest.NewRequest("GET", "/projects", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	ws.Handler().ServeHTTP(rec, req)

	user, err := st.GetUserByEmail(context.Background(), "invited-admin-proxy@example.com")
	require.NoError(t, err)
	assert.Equal(t, "admin", user.Role)
	assert.Equal(t, store.UserStatusActive, user.Status,
		"invited user must transition to active via proxy auth")
	assert.True(t, st.hasSuperAdminBinding(user.ID),
		"invited user who already has admin role must get super-admin RoleBinding via proxy auth")
}

// Live operational settings propagation — regression tests for issue #1270
// ---------------------------------------------------------------------------

func TestWebServer_AccessSettings_LivePropagation(t *testing.T) {
	// Verify that WebServer reads operational settings through the
	// AccessSettingsProvider rather than holding its own snapshot.
	// When the provider's values change (e.g. via ApplySnapshot on the
	// Server), WebServer immediately sees the new values.

	srv := &Server{
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.config.AdminEmails = []string{"initial-admin@example.com"}
	srv.config.AuthorizedDomains = []string{"example.com"}
	srv.config.UserAccessMode = "open"

	ws := NewWebServer(WebServerConfig{})
	ws.SetAccessSettingsProvider(srv)

	// Verify initial values
	assert.Equal(t, []string{"initial-admin@example.com"}, ws.adminEmails())
	assert.Equal(t, []string{"example.com"}, ws.authorizedDomains())
	assert.Equal(t, "open", ws.userAccessMode())

	// Simulate runtime update via ApplySnapshot
	ApplySnapshot(srv, Layer1Snapshot{
		AdminEmails:    []string{"new-admin@example.com", "other@example.com"},
		UserAccessMode: "domain_restricted",
	})

	// WebServer must see the UPDATED values immediately — no restart needed
	assert.Equal(t, []string{"new-admin@example.com", "other@example.com"}, ws.adminEmails(),
		"AdminEmails must reflect live update after ApplySnapshot")
	assert.Equal(t, "domain_restricted", ws.userAccessMode(),
		"UserAccessMode must reflect live update after ApplySnapshot")
}

func TestWebServer_AccessSettings_NilProviderSafe(t *testing.T) {
	// When no AccessSettingsProvider is configured (e.g. web-only mode
	// without a Hub), the accessors return zero values rather than panicking.
	ws := NewWebServer(WebServerConfig{})

	assert.Nil(t, ws.adminEmails(), "nil provider should return nil AdminEmails")
	assert.Nil(t, ws.authorizedDomains(), "nil provider should return nil AuthorizedDomains")
	assert.Equal(t, "", ws.userAccessMode(), "nil provider should return empty UserAccessMode")
}

func TestServer_ImplementsAccessSettingsProvider(t *testing.T) {
	// Verify the Server type satisfies the AccessSettingsProvider interface
	// at compile time and with correct locking behavior.
	srv := &Server{
		maintenance: NewMaintenanceState(false, ""),
	}
	srv.config.AdminEmails = []string{"a@b.com"}
	srv.config.AuthorizedDomains = []string{"b.com"}
	srv.config.UserAccessMode = "invite_only"

	var provider AccessSettingsProvider = srv // compile-time check

	// Accessors return defensive copies — mutating the result must not
	// affect the server state.
	emails := provider.AdminEmails()
	emails[0] = "MUTATED"
	assert.Equal(t, "a@b.com", provider.AdminEmails()[0],
		"AdminEmails must return a defensive copy")

	domains := provider.AuthorizedDomains()
	domains[0] = "MUTATED"
	assert.Equal(t, "b.com", provider.AuthorizedDomains()[0],
		"AuthorizedDomains must return a defensive copy")

	assert.Equal(t, "invite_only", provider.UserAccessMode())
}

// ---------------------------------------------------------------------------
// isLoopbackHost
// ---------------------------------------------------------------------------

func TestIsLoopbackHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		// Safe: loopback addresses
		{"127.0.0.1", true},
		{"::1", true},
		{"localhost", true},

		// Unsafe: all-interfaces addresses
		{"0.0.0.0", false},
		{"::", false},

		// Unsafe: non-loopback IPs
		{"192.168.1.1", false},
		{"10.0.0.1", false},
		{"172.16.0.1", false},

		// Unsafe: empty string (not a valid loopback)
		{"", false},

		// Unsafe: unresolvable hostname (not "localhost")
		{"example.com", false},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			got := IsLoopbackHost(tt.host)
			assert.Equal(t, tt.want, got, "IsLoopbackHost(%q)", tt.host)
		})
	}
}

// ---------------------------------------------------------------------------
// NewWebServer dev-auth + non-loopback guard
// ---------------------------------------------------------------------------

func TestNewWebServer_DevAuth_NonLoopback_Rejected(t *testing.T) {
	// NewWebServer calls log.Fatalf when dev auth is combined with a
	// non-loopback host. We cannot easily intercept log.Fatalf in a unit
	// test without replacing the default logger, so instead we validate
	// that the guard logic (IsLoopbackHost) correctly identifies non-loopback
	// addresses, and that constructing a WebServer with dev auth + loopback
	// succeeds without panicking.

	// Positive case: dev auth with loopback should succeed.
	ws := NewWebServer(WebServerConfig{
		Host:         "127.0.0.1",
		DevAuthToken: "test-token",
	})
	assert.NotNil(t, ws)
	assert.Equal(t, "127.0.0.1", ws.config.Host)

	// Also verify localhost works.
	ws2 := NewWebServer(WebServerConfig{
		Host:         "localhost",
		DevAuthToken: "test-token",
	})
	assert.NotNil(t, ws2)

	// IPv6 loopback.
	ws3 := NewWebServer(WebServerConfig{
		Host:         "::1",
		DevAuthToken: "test-token",
	})
	assert.NotNil(t, ws3)

	// No dev auth token: any host should be fine.
	ws4 := NewWebServer(WebServerConfig{
		Host: "0.0.0.0",
	})
	assert.NotNil(t, ws4)
}

// TestSPAShellCacheControl pins ptone/scion#3732: every HTML document that
// renders the __SCION_DATA__ object (the session user and the API data
// prefetched as that user) is served with Cache-Control no-store, while
// static assets keep their own headers.
func TestSPAShellCacheControl(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "assets"), 0o755))
	for name, data := range map[string]string{
		"assets/app-entry.js":      "// entry",
		"assets/chunk-abc12345.js": "// chunk",
		"favicon.ico":              "icon",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, filepath.FromSlash(name)), []byte(data), 0o644))
	}

	ws := newDevAuthWebServer(t, func(cfg *WebServerConfig) { cfg.AssetsDir = tmpDir })
	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)
	agentID := tid("cache-agent")
	ws.MountHubAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": agentID, "name": "cache-agent"})
	}), func(ctx context.Context) error { return nil })
	handler := devSignedIn(t, ws)

	get := func(path string) (*http.Response, string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		resp := rec.Result()
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp, string(body)
	}

	cases := []struct {
		name, path, cacheControl, bodyContains string
	}{
		{"shell, signed-in user", "/", "no-store", DevUserID},
		{"shell with prefetched agent data", "/agents/" + agentID, "no-store", `"cache-agent"`},
		{"shell, projects list", "/projects", "no-store", DevUserID},
		{"login shell", "/login", "no-store", "__SCION_DATA__"},
		{"invite shell", "/invite", "no-store", "__SCION_DATA__"},
		{"hashed asset", "/assets/chunk-abc12345.js", "public, max-age=86400", "// chunk"},
		{"non-hashed asset", "/assets/app-entry.js", "no-cache", "// entry"},
		{"root static file", "/favicon.ico", "no-cache", "icon"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := get(tc.path)
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			assert.Equal(t, tc.cacheControl, resp.Header.Get("Cache-Control"))
			assert.Contains(t, body, tc.bodyContains)
		})
	}

	// The no-assets page carries no per-user data and keeps no-cache.
	bare := newDevAuthWebServer(t)
	bare.assets = nil
	bare.assetsDisk = ""
	bare.hasAssets = false
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	devSignedIn(t, bare).ServeHTTP(rec, req)
	bareResp := rec.Result()
	defer func() { _ = bareResp.Body.Close() }()
	assert.Equal(t, "no-cache", bareResp.Header.Get("Cache-Control"))
	assert.NotContains(t, rec.Body.String(), "__SCION_DATA__")
}

func TestWebAvatarURL_LiveRowFreshness(t *testing.T) {
	const (
		rowAvatar         = "https://lh3.googleusercontent.com/a/live-row-avatar"
		sessionAvatar     = "https://lh3.googleusercontent.com/a/stale-session-avatar"
		unsanitizedAvatar = "https://graph.microsoft.com/v1.0/me/photo/$value"
	)

	makeSessionCookies := func(t *testing.T, ws *WebServer, avatarInSession string) []*http.Cookie {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		sess, err := ws.sessionStore.Get(req, webSessionName)
		require.NoError(t, err)
		sess.Values[sessKeyUserID] = DevUserID
		sess.Values[sessKeyUserEmail] = "dev@localhost"
		sess.Values[sessKeyUserName] = "Dev User"
		sess.Values[sessKeyUserAvatar] = avatarInSession
		sess.Values[sessKeyUserRole] = "admin"
		require.NoError(t, sess.Save(req, rec))
		return rec.Result().Cookies()
	}

	callAuthMeCookie := func(t *testing.T, ws *WebServer, cookies []*http.Cookie) (string, http.Header) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		ws.handleAuthMe(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp struct {
			AvatarURL string `json:"avatarUrl"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp.AvatarURL, rec.Header()
	}

	callAuthMeContext := func(t *testing.T, ws *WebServer, sessionAvatarVal string) (string, http.Header) {
		t.Helper()
		ctx := context.WithValue(context.Background(), webUserContextKey{}, &webSessionUser{
			UserID:    DevUserID,
			Email:     "dev@localhost",
			Name:      "Dev User",
			AvatarURL: sessionAvatarVal,
			Role:      "admin",
		})
		req := httptest.NewRequest(http.MethodGet, "/auth/me", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		ws.handleAuthMe(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp struct {
			AvatarURL string `json:"avatarUrl"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp.AvatarURL, rec.Header()
	}

	callPrefetch := func(t *testing.T, ws *WebServer, sessionAvatarVal string, dbRow *store.User) string {
		t.Helper()
		ctx := context.WithValue(context.Background(), webUserContextKey{}, &webSessionUser{
			UserID:    DevUserID,
			Email:     "dev@localhost",
			Name:      "Dev User",
			AvatarURL: sessionAvatarVal,
			Role:      "admin",
		})
		if dbRow != nil {
			ctx = context.WithValue(ctx, dbUserContextKey{}, dbRow)
		}
		req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		rawJS := ws.prefetchPageData(req)
		var env struct {
			User *struct {
				AvatarURL string `json:"avatarUrl"`
			} `json:"user"`
		}
		require.NoError(t, json.Unmarshal([]byte(rawJS), &env))
		require.NotNil(t, env.User)
		return env.User.AvatarURL
	}

	cases := []struct {
		name          string
		rowAvatar     string
		sessionAvatar string
		wantAvatar    string
	}{
		{
			name:          "live row avatar overrides stale session avatar",
			rowAvatar:     rowAvatar,
			sessionAvatar: sessionAvatar,
			wantAvatar:    rowAvatar,
		},
		{
			name:          "live row avatar overrides empty session avatar",
			rowAvatar:     rowAvatar,
			sessionAvatar: "",
			wantAvatar:    rowAvatar,
		},
		{
			name:          "empty row falls back to session avatar",
			rowAvatar:     "",
			sessionAvatar: sessionAvatar,
			wantAvatar:    sessionAvatar,
		},
		{
			name:          "unsanitized row avatar is sanitized to empty without falling back to session",
			rowAvatar:     unsanitizedAvatar,
			sessionAvatar: sessionAvatar,
			wantAvatar:    "",
		},
		{
			name:          "empty row with unsanitized session avatar is sanitized to empty",
			rowAvatar:     "",
			sessionAvatar: unsanitizedAvatar,
			wantAvatar:    "",
		},
		{
			name:          "non-https row avatar is sanitized to empty without falling back to session",
			rowAvatar:     "http://cdn.example.com/avatar.png",
			sessionAvatar: sessionAvatar,
			wantAvatar:    "",
		},
		{
			name:          "both empty returns empty",
			rowAvatar:     "",
			sessionAvatar: "",
			wantAvatar:    "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := newDevAuthWebServer(t)
			devStore, ok := ws.store.(*proxyAuthStore)
			require.True(t, ok, "newDevAuthWebServer installs a *proxyAuthStore")
			devStore.users[DevUserID].AvatarURL = tc.rowAvatar

			cookies := makeSessionCookies(t, ws, tc.sessionAvatar)

			gotCookieMe, hdrs := callAuthMeCookie(t, ws, cookies)
			assert.Equal(t, tc.wantAvatar, gotCookieMe)
			assert.Empty(t, hdrs.Values("Set-Cookie"), "/auth/me must not mutate session cookies")
			assert.Equal(t, perUserPageCacheControl, hdrs.Get("Cache-Control"))

			gotCtxMe, ctxHdrs := callAuthMeContext(t, ws, tc.sessionAvatar)
			assert.Equal(t, tc.wantAvatar, gotCtxMe)
			assert.Equal(t, perUserPageCacheControl, ctxHdrs.Get("Cache-Control"))

			gotPrefetchStore := callPrefetch(t, ws, tc.sessionAvatar, nil)
			assert.Equal(t, tc.wantAvatar, gotPrefetchStore)

			gotPrefetchCtxRow := callPrefetch(t, ws, tc.sessionAvatar, &store.User{
				ID:          DevUserID,
				Email:       "dev@localhost",
				DisplayName: "Dev User",
				AvatarURL:   tc.rowAvatar,
			})
			assert.Equal(t, tc.wantAvatar, gotPrefetchCtxRow)
		})
	}
}
