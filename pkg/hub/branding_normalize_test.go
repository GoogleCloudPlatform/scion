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
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	hubbranding "github.com/GoogleCloudPlatform/scion/pkg/hub/branding"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildBrandNormalizeMultipart(t *testing.T, slot, filename, partMIME string, data []byte) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	require.NoError(t, mw.WriteField("slot", slot))
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="file"; filename="`+filename+`"`)
	h.Set("Content-Type", partMIME)
	pw, err := mw.CreatePart(h)
	require.NoError(t, err)
	_, err = pw.Write(data)
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	return &body, mw.FormDataContentType()
}

func makeHubTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 37, G: 99, B: 235, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}))
	return buf.Bytes()
}

func makeHubTestBombPNG(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	writeChunk := func(typ string, data []byte) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(data)))
		buf.Write(l[:])
		buf.WriteString(typ)
		buf.Write(data)
		crc := crc32.NewIEEE()
		_, _ = crc.Write([]byte(typ))
		_, _ = crc.Write(data)
		var c [4]byte
		binary.BigEndian.PutUint32(c[:], crc.Sum32())
		buf.Write(c[:])
	}
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8
	ihdr[9] = 6
	writeChunk("IHDR", ihdr[:])
	writeChunk("IEND", nil)
	return buf.Bytes()
}

func TestBrandingNormalizeAsset_AuthzAndTokenRefused(t *testing.T) {
	srv, st := testServerWithOps(t, nil)
	admin, member := profilingTestUsers(t, st)
	jpegRaw := makeHubTestJPEG(t, 400, 400)

	adminToken, _, _, err := srv.userTokenService.GenerateTokenPair(
		admin.ID, admin.Email, admin.DisplayName, admin.Role, ClientTypeWeb,
	)
	require.NoError(t, err)
	memberToken, _, _, err := srv.userTokenService.GenerateTokenPair(
		member.ID, member.Email, member.DisplayName, member.Role, ClientTypeWeb,
	)
	require.NoError(t, err)

	// 1. Anonymous caller -> 401.
	{
		body, ct := buildBrandNormalizeMultipart(t, config.BrandSlotIcon192, "icon.jpg", "image/jpeg", jpegRaw)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", body)
		req.Header.Set("Content-Type", ct)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	}

	// 2. Non-admin member session -> 403.
	{
		body, ct := buildBrandNormalizeMultipart(t, config.BrandSlotIcon192, "icon.jpg", "image/jpeg", jpegRaw)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", body)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Authorization", "Bearer "+memberToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	}

	// 3. Admin user access token -> 403 with session-only HOST_OPERATIONS reason.
	{
		key := mintHubConfigToken(t, srv, admin.ID, hubBoundary(), "hub_config:read", "hub_config:update")
		body, ct := buildBrandNormalizeMultipart(t, config.BrandSlotIcon192, "icon.jpg", "image/jpeg", jpegRaw)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", body)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		_, details := errorCodeAndDetails(t, rec)
		require.Equal(t, "HOST_OPERATIONS", details["reason"], rec.Body.String())
	}

	// 4. Admin session -> 200 OK with downscaled PNG data: URI.
	{
		body, ct := buildBrandNormalizeMultipart(t, config.BrandSlotIcon192, "icon.jpg", "image/jpeg", jpegRaw)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", body)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp hubbranding.NormalizeAssetResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "image/png", resp.MediaType)
		assert.Equal(t, 192, resp.Width)
		assert.Equal(t, 192, resp.Height)
		assert.True(t, strings.HasPrefix(resp.DataURL, "data:image/png;base64,"))
		assert.LessOrEqual(t, resp.Bytes, config.MaxBrandAssetBytes)
	}

	// 5. Decompression bomb -> 422.
	{
		bomb := makeHubTestBombPNG(20000, 20000)
		body, ct := buildBrandNormalizeMultipart(t, config.BrandSlotLogoLight, "bomb.png", "image/png", bomb)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", body)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	}

	// 6. Oversize raw upload (> 4 MiB) -> 413.
	{
		oversize := make([]byte, config.MaxBrandRawUploadBytes+1024)
		body, ct := buildBrandNormalizeMultipart(t, config.BrandSlotLogoLight, "big.png", "image/png", oversize)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", body)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
	}
}

func TestBrandingServerConfigPut_NormalizesDataURIAndKeepsBodyLimit(t *testing.T) {
	tempSettingsHome(t)
	srv, _ := testServerWithOps(t, nil)
	ops := srv.GetOperationalSettings()
	ops.SetEventPublisher(NewChannelEventPublisher())
	propCtx, stopProp := context.WithCancel(context.Background())
	ops.StartPropagation(propCtx, srv)
	t.Cleanup(func() {
		stopProp()
		ops.StopPropagation()
	})

	// 1. PUT /api/v1/admin/server-config still enforces maxSettingsBodySize (1 MiB).
	{
		require.Equal(t, 1<<20, maxSettingsBodySize)
		oversizeBody := `{"server":{"hub":{"branding":{"name":"` + strings.Repeat("a", maxSettingsBodySize+1024) + `"}}}}`
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/server-config", strings.NewReader(oversizeBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	}

	// 2. PUT with a decompression bomb data: URI returns 422.
	{
		bombURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(makeHubTestBombPNG(15000, 15000))
		putBody := json.RawMessage(`{"server":{"hub":{"branding":{"logo":{"light":"` + bombURI + `"}}}}}`)
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", putBody)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "server.hub.branding.logo.light")
		assert.NotContains(t, rec.Body.String(), "server.hub.branding.server.hub.branding")
	}

	// 3. PUT with a JPEG data: URI normalises it to a downscaled PNG and never fetches https:// URLs.
	{
		var remoteHits atomic.Int32
		remoteSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			remoteHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer remoteSrv.Close()

		jpegURI := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(makeHubTestJPEG(t, 400, 400))
		putBody := json.RawMessage(`{
			"server": {
				"hub": {
					"branding": {
						"logo": {"light": "` + remoteSrv.URL + `/logo.png"},
						"icons": {"icon_192": "` + jpegURI + `"}
					}
				}
			}
		}`)
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", putBody)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Zero(t, remoteHits.Load(), "hub must never fetch remote https:// branding URLs")

		resolved := srv.ResolvedBranding()
		assert.Equal(t, remoteSrv.URL+"/logo.png", resolved.LogoLight)
		asset, ok := resolved.Assets[config.BrandSlotIcon192]
		require.True(t, ok, "icon-192 asset should be stored")
		assert.Equal(t, "image/png", asset.MediaType)
		cfg, format, err := image.DecodeConfig(bytes.NewReader(asset.Data))
		require.NoError(t, err)
		assert.Equal(t, "png", format)
		assert.Equal(t, 192, cfg.Width)
		assert.Equal(t, 192, cfg.Height)
	}
}

func TestBrandingServerConfigPut_PreservesStoredICOAndWebP_DBAndFileModes(t *testing.T) {
	icoBytes := []byte{0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x10, 0x10, 0x00, 0x00, 0x01, 0x00, 0x20, 0x00, 0x00, 0x00, 0x16, 0x00, 0x00, 0x00}
	icoURI := "data:image/x-icon;base64," + base64.StdEncoding.EncodeToString(icoBytes)
	webpRaw, err := base64.StdEncoding.DecodeString("UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA=")
	require.NoError(t, err)
	webpURI := "data:image/webp;base64," + base64.StdEncoding.EncodeToString(webpRaw)

	t.Run("db mode preserves unchanged stored ICO and WebP on unrelated branding edit", func(t *testing.T) {
		tempSettingsHome(t)
		srv, _ := testServerWithOps(t, nil)
		ops := srv.GetOperationalSettings()

		seedDoc, err := json.Marshal(&opsettings.BrandingSettings{
			BrandingConfig: config.BrandingConfig{
				Name:  "Legacy Hub",
				Logo:  &config.BrandingLogoConfig{Light: webpURI},
				Icons: &config.BrandingIconsConfig{Favicon: icoURI},
			},
		})
		require.NoError(t, err)
		_, err = ops.Update(context.Background(), opsettings.BrandingSectionName, json.RawMessage(seedDoc), "test-seed", -1, "managed")
		require.NoError(t, err)

		// Unrelated branding edit (changing name only) must succeed and keep stored ICO/WebP verbatim.
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", json.RawMessage(`{
			"server": {"hub": {"branding": {"name": "Updated Hub"}}}
		}`))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		snap := ops.Snapshot().Branding
		require.NotNil(t, snap)
		assert.Equal(t, "Updated Hub", snap.Name)
		require.NotNil(t, snap.Icons)
		assert.Equal(t, icoURI, snap.Icons.Favicon)
		require.NotNil(t, snap.Logo)
		assert.Equal(t, webpURI, snap.Logo.Light)
	})

	t.Run("file mode preserves unchanged stored ICO and WebP on unrelated branding edit", func(t *testing.T) {
		settingsPath := tempSettingsHome(t)
		seedYAML := "schema_version: \"1\"\nserver:\n  hub:\n    branding:\n      name: Legacy File Hub\n      logo:\n        light: \"" + webpURI + "\"\n      icons:\n        favicon: \"" + icoURI + "\"\n"
		require.NoError(t, os.WriteFile(settingsPath, []byte(seedYAML), 0o600))

		srv, _ := testServer(t)
		rr := httptest.NewRecorder()
		srv.handlePutServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
			`{"server":{"hub":{"branding":{"name":"Updated File Hub"}}}}`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		afterBytes, err := os.ReadFile(settingsPath)
		require.NoError(t, err)
		after := string(afterBytes)
		assert.Contains(t, after, "Updated File Hub")
		assert.Contains(t, after, icoURI)
		assert.Contains(t, after, webpURI)
	})
}

func TestProxyModeWriteGuard_AllowsBrandingNormalizeMultipart(t *testing.T) {
	assert.True(t, isMultipartUploadRoute("/api/v1/admin/branding/normalize-asset"))

	called := false
	mw := proxyModeWriteGuardMiddleware(proxyAuthMode, func(r *http.Request) bool {
		return isStateChangingAPIRequest(r) && !isPortViewRequest(r)
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	// Same-origin browser multipart/form-data POST is admitted (not 415).
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", strings.NewReader("--b\r\n--b--\r\n"))
	req.Host = "hub.example.com"
	req.Header.Set("Origin", "https://hub.example.com")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, called)

	// Cross-site POST is still refused with 403.
	crossReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", strings.NewReader("--b\r\n--b--\r\n"))
	crossReq.Host = "hub.example.com"
	crossReq.Header.Set("Origin", "https://evil.example.net")
	crossReq.Header.Set("Sec-Fetch-Site", "cross-site")
	crossReq.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	crossRec := httptest.NewRecorder()
	mw.ServeHTTP(crossRec, crossReq)
	require.Equal(t, http.StatusForbidden, crossRec.Code)

	// Non-multipart text/plain POST from browser is still refused with 415.
	textReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", strings.NewReader("plain"))
	textReq.Host = "hub.example.com"
	textReq.Header.Set("Origin", "https://hub.example.com")
	textReq.Header.Set("Sec-Fetch-Site", "same-origin")
	textReq.Header.Set("Content-Type", "text/plain")
	textRec := httptest.NewRecorder()
	mw.ServeHTTP(textRec, textReq)
	require.Equal(t, http.StatusUnsupportedMediaType, textRec.Code)
}

func TestBrandingHarnessIcons_NormalizeSavePreserveAndPublicOmission(t *testing.T) {
	webpRaw, err := base64.StdEncoding.DecodeString("UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA=")
	require.NoError(t, err)
	webpURI := "data:image/webp;base64," + base64.StdEncoding.EncodeToString(webpRaw)
	jpegRaw := makeHubTestJPEG(t, 256, 256)
	jpegURI := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegRaw)

	t.Run("normalize-asset endpoint accepts harness-icon slot and resizes to 64x64 PNG", func(t *testing.T) {
		tempSettingsHome(t)
		srv, _ := testServerWithOps(t, nil)

		bodyBuf, contentType := buildBrandNormalizeMultipart(t, "harness-icon", "icon.jpg", "image/jpeg", jpegRaw)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", bodyBuf)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp struct {
			DataURL   string `json:"dataUrl"`
			MediaType string `json:"mediaType"`
			Bytes     int    `json:"bytes"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "image/png", resp.MediaType)
		assert.Equal(t, 64, resp.Width)
		assert.Equal(t, 64, resp.Height)
		assert.True(t, strings.HasPrefix(resp.DataURL, "data:image/png;base64,"))
		assert.Greater(t, resp.Bytes, 0)
	})

	t.Run("db mode normalises new harness icons, preserves unchanged stored icons, and omits from /api/v1/settings/public", func(t *testing.T) {
		tempSettingsHome(t)
		srv, _ := testServerWithOps(t, nil)
		ops := srv.GetOperationalSettings()
		ops.SetEventPublisher(NewChannelEventPublisher())
		propCtx, stopProp := context.WithCancel(context.Background())
		ops.StartPropagation(propCtx, srv)
		t.Cleanup(func() {
			stopProp()
			ops.StopPropagation()
		})

		// Seed an existing WebP custom harness icon directly in opsettings.
		seedDoc, err := json.Marshal(&opsettings.BrandingSettings{
			BrandingConfig: config.BrandingConfig{
				AgentHarnessBadge: config.AgentBadgesOn,
				HarnessIcons:      map[string]string{"claude": webpURI},
			},
		})
		require.NoError(t, err)
		_, err = ops.Update(context.Background(), opsettings.BrandingSectionName, json.RawMessage(seedDoc), "test-seed", -1, "managed")
		require.NoError(t, err)

		// Save a second JPEG harness icon while keeping claude unchanged.
		body, err := json.Marshal(map[string]any{
			"server": map[string]any{
				"hub": map[string]any{
					"branding": map[string]any{
						"harness_icons": map[string]string{
							"claude":     webpURI,
							"my-harness": jpegURI,
						},
					},
				},
			},
		})
		require.NoError(t, err)
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", json.RawMessage(body))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		snap := ops.Snapshot().Branding
		require.NotNil(t, snap)
		assert.Equal(t, webpURI, snap.HarnessIcons["claude"], "unchanged stored harness icon must be preserved")
		assert.True(t, strings.HasPrefix(snap.HarnessIcons["my-harness"], "data:image/png;base64,"), "new JPEG harness icon must be normalised to PNG")

		resolved := srv.ResolvedBranding()
		assert.True(t, strings.HasPrefix(resolved.HarnessIcons["claude"], "/brand/harness/claude?v="))
		assert.True(t, strings.HasPrefix(resolved.HarnessIcons["my-harness"], "/brand/harness/my-harness?v="))

		// Pre-auth GET /api/v1/settings/public must NOT expose harnessIcons.
		pubRec := doRequestNoAuth(t, srv, http.MethodGet, "/api/v1/settings/public", nil)
		require.Equal(t, http.StatusOK, pubRec.Code)
		assert.NotContains(t, pubRec.Body.String(), "harnessIcons")
		assert.NotContains(t, pubRec.Body.String(), "my-harness")
	})

	t.Run("file mode preserves unchanged stored harness icons on unrelated branding edit", func(t *testing.T) {
		settingsPath := tempSettingsHome(t)
		seedYAML := "schema_version: \"1\"\nserver:\n  hub:\n    branding:\n      name: File Harness Hub\n      harness_icons:\n        claude: \"" + webpURI + "\"\n"
		require.NoError(t, os.WriteFile(settingsPath, []byte(seedYAML), 0o600))

		srv, _ := testServer(t)
		rr := httptest.NewRecorder()
		srv.handlePutServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
			`{"server":{"hub":{"branding":{"name":"Renamed File Harness Hub"}}}}`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		afterBytes, err := os.ReadFile(settingsPath)
		require.NoError(t, err)
		assert.Contains(t, string(afterBytes), webpURI)
	})
}
