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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	hubbranding "github.com/GoogleCloudPlatform/scion/pkg/hub/branding"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testLogoSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func makeTestSafeSVG(fill string) []byte {
	return []byte(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><circle cx="8" cy="8" r="6" fill="%s"/></svg>`, fill))
}

func commitTestHarnessConfigWithFiles(
	t *testing.T,
	srv *Server,
	name, slug, harnessName, scope, scopeID string,
	files map[string][]byte,
	budget *importLogoBudget,
) (*store.HarnessConfig, error) {
	t.Helper()
	ctx := context.Background()
	hc := &store.HarnessConfig{
		ID:      uuid.New().String(),
		Name:    name,
		Slug:    slug,
		Harness: harnessName,
		Scope:   scope,
		ScopeID: scopeID,
		Status:  store.HarnessConfigStatusActive,
		Layout:  store.HarnessConfigLayoutBlobs,
	}
	hc.StoragePath = srv.harnessConfigBlobStoragePath(hc)
	stor := srv.GetStorage()
	require.NotNil(t, stor)
	hc.StorageBucket = stor.Bucket()
	hc.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), hc.StorageBucket, hc.StoragePath)

	manifest := make([]store.TemplateFile, 0, len(files))
	written := make(map[string]bool, len(files))
	base := srv.harnessConfigContentBase(hc)
	for p, data := range files {
		h := testLogoSHA256(data)
		hexPart, ok := templateBlobHex(h)
		require.True(t, ok)
		blobObj := templateBlobPath(base, hexPart)
		_, err := stor.Upload(ctx, blobObj, bytes.NewReader(data), storage.UploadOptions{})
		require.NoError(t, err)
		written[blobObj] = true
		manifest = append(manifest, store.TemplateFile{
			Path: p,
			Size: int64(len(data)),
			Hash: h,
			Mode: "0644",
		})
	}
	err := srv.commitHarnessConfigFiles(ctx, hc, manifest, harnessConfigCommitOpts{
		create:     true,
		content:    files,
		written:    written,
		logoBudget: budget,
	})
	return hc, err
}

func TestHarnessConfigLogo_LocalConfinementAndSymlinkRejection(t *testing.T) {
	svgBytes := makeTestSafeSVG("#123456")

	t.Run("accepts conventional root logo and explicit relative logo", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: mycustom\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "logo.svg"), svgBytes, 0o644))
		hcDir, err := loadLocalHarnessConfigDir(dir)
		require.NoError(t, err)
		assert.Equal(t, "mycustom", hcDir.Config.Harness)

		dir2 := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir2, "assets"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir2, "config.yaml"), []byte("harness: mycustom\nlogo: assets/badge.svg\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir2, "assets", "badge.svg"), svgBytes, 0o644))
		hcDir2, err := loadLocalHarnessConfigDir(dir2)
		require.NoError(t, err)
		assert.Equal(t, "assets/badge.svg", hcDir2.Config.Logo)
	})

	t.Run("rejects symlinked conventional logo.svg", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "secret.svg")
		require.NoError(t, os.WriteFile(outside, svgBytes, 0o644))
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: mycustom\n"), 0o644))
		require.NoError(t, os.Symlink(outside, filepath.Join(dir, "logo.svg")))

		_, err := loadLocalHarnessConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "regular file")
	})

	t.Run("rejects symlinked explicit logo path", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "secret.png")
		require.NoError(t, os.WriteFile(outside, makeHubTestJPEG(t, 16, 16), 0o644))
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: mycustom\nlogo: icon.png\n"), 0o644))
		require.NoError(t, os.Symlink(outside, filepath.Join(dir, "icon.png")))

		_, err := loadLocalHarnessConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "regular file")
	})

	t.Run("rejects directory at conventional logo.svg", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: mycustom\n"), 0o644))
		require.NoError(t, os.Mkdir(filepath.Join(dir, "logo.svg"), 0o755))

		_, err := loadLocalHarnessConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "regular file")
	})

	t.Run("rejects missing explicit logo target", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: mycustom\nlogo: missing.png\n"), 0o644))

		_, err := loadLocalHarnessConfigDir(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not exist")
	})

	t.Run("rejects remote URL and path traversal in config.yaml", func(t *testing.T) {
		badValues := []string{
			"https://example.com/logo.png",
			"http://169.254.169.254/latest/meta-data",
			"file:///etc/passwd.png",
			"gs://bucket/logo.png",
			"../outside.png",
			"/etc/logo.png",
		}
		for _, val := range badValues {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: mycustom\nlogo: "+val+"\n"), 0o644))
			_, err := loadLocalHarnessConfigDir(dir)
			require.Error(t, err, "expected error for logo=%q", val)
		}
	})
}

func TestHarnessConfigLogo_CommitNormalizationScopeAndPrecedence(t *testing.T) {
	srv, _ := testServerWithOps(t, nil)
	srv.SetStorage(&copyingMockStorage{mockStorage: newMockStorage("test-bucket")})

	ws := newTestWebServer(t, WebServerConfig{})
	ws.SetBrandingSettingsProvider(srv)

	t.Run("global config normalizes raster JPEG to PNG and serves with sandbox headers", func(t *testing.T) {
		jpegBytes := makeHubTestJPEG(t, 256, 256)
		hc, err := commitTestHarnessConfigWithFiles(t, srv, "acme", "acme", "acme", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: acme\n"),
			"logo.jpg":    jpegBytes,
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, "logo.jpg", hc.BadgeLogoPath)
		assert.True(t, strings.HasPrefix(hc.BadgeLogoDataURI, "data:image/png;base64,"))

		// Verify BadgeLogoDataURI is never serialised in HarnessConfig JSON.
		rawJSON, mErr := json.Marshal(hc)
		require.NoError(t, mErr)
		assert.NotContains(t, string(rawJSON), "data:image/png;base64,")
		assert.Contains(t, string(rawJSON), `"badgeLogoPath":"logo.jpg"`)

		// Verify ResolvedBranding serves it and pre-auth Public() omits harnessIcons.
		resolved := srv.ResolvedBranding()
		url, ok := resolved.HarnessIcons["acme"]
		require.True(t, ok)
		assert.True(t, strings.HasPrefix(url, "/brand/harness/acme?v="))
		assert.Nil(t, resolved.Public())
		require.NotNil(t, resolved.PublicAuthenticated())
		assert.Equal(t, url, resolved.PublicAuthenticated().HarnessIcons["acme"])

		// Verify GET /brand/harness/acme serves with full sandbox headers.
		req := httptest.NewRequest(http.MethodGet, url, nil)
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "image/png", rec.Header().Get("Content-Type"))
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
		assert.Contains(t, rec.Header().Get("Content-Security-Policy"), "sandbox")
	})

	t.Run("conventional priority picks logo.svg over logo.png", func(t *testing.T) {
		hc, err := commitTestHarnessConfigWithFiles(t, srv, "prio", "prio", "prio", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: prio\n"),
			"logo.png":    makeHubTestJPEG(t, 32, 32), // would fail MIME check if picked instead of logo.svg
			"logo.svg":    makeTestSafeSVG("#abcdef"),
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, "logo.svg", hc.BadgeLogoPath)
		assert.True(t, strings.HasPrefix(hc.BadgeLogoDataURI, "data:image/svg+xml;base64,"))
	})

	t.Run("rejects decompression bomb, mismatched MIME, active SVG, and remote URL on commit", func(t *testing.T) {
		_, err := commitTestHarnessConfigWithFiles(t, srv, "bomb", "bomb", "bomb", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: bomb\n"),
			"logo.png":    makeHubTestBombPNG(5000, 5000),
		}, nil)
		require.Error(t, err)

		_, err = commitTestHarnessConfigWithFiles(t, srv, "mismatch", "mismatch", "mismatch", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: mismatch\n"),
			"logo.png":    makeHubTestJPEG(t, 32, 32),
		}, nil)
		require.Error(t, err)

		_, err = commitTestHarnessConfigWithFiles(t, srv, "xss", "xss", "xss", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: xss\n"),
			"logo.svg":    []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		}, nil)
		require.Error(t, err)

		_, err = commitTestHarnessConfigWithFiles(t, srv, "remote", "remote", "remote", store.HarnessConfigScopeProject, uuid.New().String(), map[string][]byte{
			"config.yaml": []byte("harness: remote\nlogo: https://evil.example/logo.svg\n"),
		}, nil)
		require.Error(t, err)
	})

	t.Run("project and user scopes never populate global branding", func(t *testing.T) {
		projHC, err := commitTestHarnessConfigWithFiles(t, srv, "proj-only", "proj-only", "proj-only", store.HarnessConfigScopeProject, uuid.New().String(), map[string][]byte{
			"config.yaml": []byte("harness: proj-only\n"),
			"logo.svg":    makeTestSafeSVG("#111111"),
		}, nil)
		require.NoError(t, err)
		assert.Empty(t, projHC.BadgeLogoPath)
		assert.Empty(t, projHC.BadgeLogoDataURI)
		assert.NotContains(t, srv.ResolvedBranding().HarnessIcons, "proj-only")

		userHC, err := commitTestHarnessConfigWithFiles(t, srv, "user-only", "user-only", "user-only", store.HarnessConfigScopeUser, uuid.New().String(), map[string][]byte{
			"config.yaml": []byte("harness: user-only\n"),
			"logo.svg":    makeTestSafeSVG("#222222"),
		}, nil)
		require.NoError(t, err)
		assert.Empty(t, userHC.BadgeLogoPath)
		assert.Empty(t, userHC.BadgeLogoDataURI)
		assert.NotContains(t, srv.ResolvedBranding().HarnessIcons, "user-only")
	})

	t.Run("built-in harness variant cannot hijack built-in badge", func(t *testing.T) {
		_, err := commitTestHarnessConfigWithFiles(t, srv, "my-claude-wrapper", "my-claude-wrapper", "claude", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: claude\n"),
			"logo.svg":    makeTestSafeSVG("#ff0000"),
		}, nil)
		require.NoError(t, err)
		assert.NotContains(t, srv.ResolvedBranding().HarnessIcons, "claude")
	})

	t.Run("custom harness collision prefers slug == key else lowest slug", func(t *testing.T) {
		svgZ := makeTestSafeSVG("#0000ff")
		svgA := makeTestSafeSVG("#00ff00")
		svgCanon := makeTestSafeSVG("#ff00ff")

		_, err := commitTestHarnessConfigWithFiles(t, srv, "z-wrap", "z-wrap", "sharedh", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: sharedh\n"),
			"logo.svg":    svgZ,
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, svgZ, srv.ResolvedBranding().HarnessAssets["sharedh"].Data)

		_, err = commitTestHarnessConfigWithFiles(t, srv, "a-wrap", "a-wrap", "sharedh", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: sharedh\n"),
			"logo.svg":    svgA,
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, svgA, srv.ResolvedBranding().HarnessAssets["sharedh"].Data)

		_, err = commitTestHarnessConfigWithFiles(t, srv, "sharedh", "sharedh", "sharedh", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: sharedh\n"),
			"logo.svg":    svgCanon,
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, svgCanon, srv.ResolvedBranding().HarnessAssets["sharedh"].Data)
	})

	t.Run("per-import logo budget enforces maxNormalizations cap", func(t *testing.T) {
		budget := &importLogoBudget{maxNormalizations: 1, maxTotalRawBytes: 1 << 20}
		_, err := commitTestHarnessConfigWithFiles(t, srv, "bud-1", "bud-1", "bud-1", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: bud-1\n"),
			"logo.svg":    makeTestSafeSVG("#101010"),
		}, budget)
		require.NoError(t, err)

		_, err = commitTestHarnessConfigWithFiles(t, srv, "bud-2", "bud-2", "bud-2", store.HarnessConfigScopeGlobal, "", map[string][]byte{
			"config.yaml": []byte("harness: bud-2\n"),
			"logo.svg":    makeTestSafeSVG("#202020"),
		}, budget)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "maximum")
	})
}

func TestHarnessIconsAdminEndpoints_AuthzAndPrecedence(t *testing.T) {
	srv, st := testServerWithOps(t, nil)
	srv.SetStorage(&copyingMockStorage{mockStorage: newMockStorage("test-bucket")})

	admin, member := profilingTestUsers(t, st)
	adminToken, _, _, err := srv.userTokenService.GenerateTokenPair(
		admin.ID, admin.Email, admin.DisplayName, admin.Role, ClientTypeWeb,
	)
	require.NoError(t, err)
	memberToken, _, _, err := srv.userTokenService.GenerateTokenPair(
		member.ID, member.Email, member.DisplayName, member.Role, ClientTypeWeb,
	)
	require.NoError(t, err)
	uatKey := mintHubConfigToken(t, srv, admin.ID, hubBoundary(), "hub_config:read", "hub_config:update")

	// Seed a global package default for harness "custom-x".
	pkgSVG := makeTestSafeSVG("#336699")
	_, err = commitTestHarnessConfigWithFiles(t, srv, "custom-x", "custom-x", "custom-x", store.HarnessConfigScopeGlobal, "", map[string][]byte{
		"config.yaml": []byte("harness: custom-x\n"),
		"logo.svg":    pkgSVG,
	}, nil)
	require.NoError(t, err)

	overrideSVG := makeTestSafeSVG("#993366")
	overrideDataURI := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(overrideSVG)
	putBody, _ := json.Marshal(map[string]string{"dataUrl": overrideDataURI})

	// 1. Non-admin member receives 403 on GET, PUT, DELETE.
	for _, tc := range []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/admin/branding/harness-icons", nil},
		{http.MethodGet, "/api/v1/admin/branding/harness-icons/custom-x", nil},
		{http.MethodPut, "/api/v1/admin/branding/harness-icons/custom-x", putBody},
		{http.MethodDelete, "/api/v1/admin/branding/harness-icons/custom-x", nil},
	} {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+memberToken)
		if tc.body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s: %s", tc.method, tc.path, rec.Body.String())
	}

	// 2. Admin user access token (UAT) is refused (SessionOnly).
	for _, tc := range []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/admin/branding/harness-icons", nil},
		{http.MethodPut, "/api/v1/admin/branding/harness-icons/custom-x", putBody},
		{http.MethodDelete, "/api/v1/admin/branding/harness-icons/custom-x", nil},
	} {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+uatKey)
		if tc.body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, "UAT %s %s: %s", tc.method, tc.path, rec.Body.String())
	}

	// 3. Hub admin session sees package default initially.
	{
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/branding/harness-icons/custom-x", nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp hubbranding.HarnessIconByKeyResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "package", resp.EffectiveSource)
		assert.Equal(t, pkgSVG, srv.ResolvedBranding().HarnessAssets["custom-x"].Data)
	}

	// 4. Hub admin session PUTs override -> override wins over package default.
	{
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/branding/harness-icons/custom-x", bytes.NewReader(putBody))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp hubbranding.HarnessIconByKeyResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "override", resp.EffectiveSource)
		require.NotNil(t, resp.Override)
		require.NotNil(t, resp.PackageDefault)
		assert.Equal(t, overrideSVG, srv.ResolvedBranding().HarnessAssets["custom-x"].Data)
	}

	// 5. Hub admin session DELETEs override -> package default is immediately revealed.
	{
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/branding/harness-icons/custom-x", nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp hubbranding.HarnessIconByKeyResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "package", resp.EffectiveSource)
		assert.Nil(t, resp.Override)
		require.NotNil(t, resp.PackageDefault)
		assert.Equal(t, pkgSVG, srv.ResolvedBranding().HarnessAssets["custom-x"].Data)
	}
}

func TestHarnessIconsAdminEndpoints_ConcurrentWritesPreserveAllUpdates(t *testing.T) {
	srv, st := testServerWithOps(t, nil)
	admin, _ := profilingTestUsers(t, st)
	adminToken, _, _, err := srv.userTokenService.GenerateTokenPair(
		admin.ID, admin.Email, admin.DisplayName, admin.Role, ClientTypeWeb,
	)
	require.NoError(t, err)

	svgA := makeTestSafeSVG("#aa1111")
	svgB := makeTestSafeSVG("#11aa11")
	svgC := makeTestSafeSVG("#1111aa")
	dataA := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(svgA)
	dataB := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(svgB)
	dataC := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(svgC)

	t.Run("two concurrent icon PUTs for different keys both persist", func(t *testing.T) {
		var wg sync.WaitGroup
		codes := make([]int, 2)
		start := make(chan struct{})

		putKey := func(idx int, key, dataURI string) {
			defer wg.Done()
			<-start
			body, _ := json.Marshal(map[string]string{"dataUrl": dataURI})
			req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/branding/harness-icons/"+key, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+adminToken)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			codes[idx] = rec.Code
		}

		wg.Add(2)
		go putKey(0, "conc-a", dataA)
		go putKey(1, "conc-b", dataB)
		close(start)
		wg.Wait()

		assert.Equal(t, http.StatusOK, codes[0])
		assert.Equal(t, http.StatusOK, codes[1])

		resolved := srv.ResolvedBranding()
		assert.Equal(t, svgA, resolved.HarnessAssets["conc-a"].Data)
		assert.Equal(t, svgB, resolved.HarnessAssets["conc-b"].Data)
	})

	t.Run("icon PUT racing a branding-section update retries CAS and preserves both", func(t *testing.T) {
		attempts := 0
		prevHook := testHookBeforeBrandingIconUpsert
		t.Cleanup(func() { testHookBeforeBrandingIconUpsert = prevHook })

		testHookBeforeBrandingIconUpsert = func(attempt int) {
			attempts++
			if attempt == 0 {
				// Inject a concurrent branding-section PUT between the icon
				// handler's CAS read and its upsert.
				secBody := []byte(`{"server":{"hub":{"branding":{"name":"Acme Cloud"}}}}`)
				secReq := httptest.NewRequest(http.MethodPut, "/api/v1/admin/server-config", bytes.NewReader(secBody))
				secReq.Header.Set("Authorization", "Bearer "+adminToken)
				secReq.Header.Set("Content-Type", "application/json")
				secRec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(secRec, secReq)
				require.Equal(t, http.StatusOK, secRec.Code, secRec.Body.String())
			}
		}

		body, _ := json.Marshal(map[string]string{"dataUrl": dataC})
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/branding/harness-icons/conc-c", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.GreaterOrEqual(t, attempts, 2, "expected CAS conflict retry after racing branding update")

		resolved := srv.ResolvedBranding()
		assert.Equal(t, "Acme Cloud", resolved.Name)
		assert.Equal(t, svgC, resolved.HarnessAssets["conc-c"].Data)
		assert.Equal(t, svgA, resolved.HarnessAssets["conc-a"].Data)
		assert.Equal(t, svgB, resolved.HarnessAssets["conc-b"].Data)
	})
}
