//go:build !no_sqlite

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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

func TestUploadURLs_TLSProxyRespectsPublicURLScheme(t *testing.T) {
	srv, s := testServer(t)
	stor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(stor)

	ctx := context.Background()
	now := time.Now()

	tmpl := &store.Template{
		ID:          tid("tmpl_proxy_url"),
		Name:        "proxy-url-template",
		Slug:        "proxy-url-template",
		Harness:     "claude",
		Scope:       store.TemplateScopeGlobal,
		StoragePath: "templates/global/proxy-url-template",
		Status:      store.TemplateStatusActive,
		Created:     now,
		Updated:     now,
	}
	require.NoError(t, s.CreateTemplate(ctx, tmpl))

	skill := &store.Skill{
		ID:          tid("skill_proxy_url"),
		Name:        "proxy-url-skill",
		Slug:        "proxy-url-skill",
		Scope:       store.SkillScopeGlobal,
		StoragePath: "skills/global/proxy-url-skill",
		Status:      "active",
		Created:     now,
		Updated:     now,
	}
	require.NoError(t, s.CreateSkill(ctx, skill))

	hc := &store.HarnessConfig{
		ID:          tid("hc_proxy_url"),
		Name:        "proxy-url-hc",
		Slug:        "proxy-url-hc",
		Harness:     "claude",
		Scope:       store.HarnessConfigScopeGlobal,
		StoragePath: "harness-configs/global/proxy-url-hc",
		Status:      store.HarnessConfigStatusActive,
		Created:     now,
		Updated:     now,
	}
	require.NoError(t, s.CreateHarnessConfig(ctx, hc))

	_, trustedNet, err := net.ParseCIDR("10.0.0.0/8")
	require.NoError(t, err)

	doProxied := func(t *testing.T, method, path string, body any, host, remoteAddr, xfh, xfp string) *httptest.ResponseRecorder {
		t.Helper()
		b, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		req.Host = host
		if remoteAddr != "" {
			req.RemoteAddr = remoteAddr
		}
		if xfh != "" {
			req.Header.Set("X-Forwarded-Host", xfh)
		}
		if xfp != "" {
			req.Header.Set("X-Forwarded-Proto", xfp)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	cases := []struct {
		name        string
		publicURL   string
		trustedNets []*net.IPNet
		remoteAddr  string
		host        string
		xfh         string
		xfp         string
		wantBase    string
	}{
		{
			name:        "trusted proxy sends X-Forwarded-Proto http with public_url https",
			publicURL:   "https://hub.example.com",
			trustedNets: []*net.IPNet{trustedNet},
			remoteAddr:  "10.0.0.5:12345",
			host:        "hub-internal:8080",
			xfh:         "hub.example.com",
			xfp:         "http",
			wantBase:    "https://hub.example.com",
		},
		{
			name:        "plain http request matching public_url host without trusted_proxies",
			publicURL:   "https://hub.example.com",
			trustedNets: nil,
			remoteAddr:  "192.0.2.10:12345",
			host:        "hub.example.com",
			xfp:         "http",
			wantBase:    "https://hub.example.com",
		},
		{
			name:        "trusted Cloud Run proxy sends X-Forwarded-Proto https with public_url unset",
			publicURL:   "",
			trustedNets: []*net.IPNet{trustedNet},
			remoteAddr:  "10.0.0.5:12345",
			host:        "hub-internal:8080",
			xfh:         "hub.example.com",
			xfp:         "https",
			wantBase:    "https://hub.example.com",
		},
		{
			name:        "public_url unset keeps request-derived http scheme",
			publicURL:   "",
			trustedNets: []*net.IPNet{trustedNet},
			remoteAddr:  "10.0.0.5:12345",
			host:        "hub-internal:8080",
			xfh:         "hub.example.com",
			xfp:         "http",
			wantBase:    "http://hub.example.com",
		},
		{
			name:        "untrusted forged X-Forwarded-Host is ignored even when public_url is set",
			publicURL:   "https://hub.example.com",
			trustedNets: []*net.IPNet{trustedNet},
			remoteAddr:  "192.0.2.10:12345",
			host:        "hub-internal:8080",
			xfh:         "hub.example.com",
			xfp:         "https",
			wantBase:    "http://hub-internal:8080",
		},
	}

	files := []FileUploadRequest{{Path: "scion-agent.json", Size: 16}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv.config.HubEndpoint = tc.publicURL
			srv.config.HubEndpoints = nil
			srv.transportTrustedNets = tc.trustedNets

			t.Run("template upload", func(t *testing.T) {
				rec := doProxied(t, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/upload",
					UploadRequest{Files: files}, tc.host, tc.remoteAddr, tc.xfh, tc.xfp)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var resp UploadResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				require.Len(t, resp.UploadURLs, 1)
				wantPrefix := tc.wantBase + "/api/v1/templates/" + tmpl.ID + "/files/"
				assert.True(t, strings.HasPrefix(resp.UploadURLs[0].URL, wantPrefix),
					"got %q, want prefix %q", resp.UploadURLs[0].URL, wantPrefix)
			})

			t.Run("skill upload", func(t *testing.T) {
				rec := doProxied(t, http.MethodPost, "/api/v1/skills/"+skill.ID+"/upload",
					map[string]any{"version": "1.0.0", "files": files}, tc.host, tc.remoteAddr, tc.xfh, tc.xfp)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var resp UploadResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				require.Len(t, resp.UploadURLs, 1)
				wantPrefix := tc.wantBase + "/api/v1/skills/" + skill.ID + "/files/"
				assert.True(t, strings.HasPrefix(resp.UploadURLs[0].URL, wantPrefix),
					"got %q, want prefix %q", resp.UploadURLs[0].URL, wantPrefix)
				assert.False(t, strings.HasPrefix(resp.ManifestURL, "file://"),
					"skill upload leaked local file:// manifestUrl: %q", resp.ManifestURL)
			})

			t.Run("harness-config upload", func(t *testing.T) {
				rec := doProxied(t, http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/upload",
					UploadRequest{Files: files}, tc.host, tc.remoteAddr, tc.xfh, tc.xfp)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var resp UploadResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				require.Len(t, resp.UploadURLs, 1)
				wantPrefix := tc.wantBase + "/api/v1/harness-configs/" + hc.ID + "/files/"
				assert.True(t, strings.HasPrefix(resp.UploadURLs[0].URL, wantPrefix),
					"got %q, want prefix %q", resp.UploadURLs[0].URL, wantPrefix)
			})
		})
	}
}

func TestDownloadURLs_TLSProxyRespectsExternalHTTPSAndClearsLocalManifestURL(t *testing.T) {
	srv, s := testServer(t)
	stor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(stor)

	ctx := context.Background()
	now := time.Now()
	fileBytes := []byte(`{"harness":"claude"}`)
	fileHash := transfer.HashBytes(fileBytes)

	tmpl := &store.Template{
		ID:          tid("tmpl_dl_proxy"),
		Name:        "dl-proxy-template",
		Slug:        "dl-proxy-template",
		Harness:     "claude",
		Scope:       store.TemplateScopeGlobal,
		StoragePath: "templates/global/dl-proxy-template",
		Status:      store.TemplateStatusActive,
		Files:       []store.TemplateFile{{Path: "scion-agent.json", Size: int64(len(fileBytes)), Hash: fileHash}},
		Created:     now,
		Updated:     now,
	}
	require.NoError(t, s.CreateTemplate(ctx, tmpl))
	_, err = stor.Upload(ctx, tmpl.StoragePath+"/scion-agent.json", bytes.NewReader(fileBytes), storage.UploadOptions{})
	require.NoError(t, err)
	_, err = stor.Upload(ctx, tmpl.StoragePath+"/manifest.json", strings.NewReader("{}"), storage.UploadOptions{})
	require.NoError(t, err)

	skill := &store.Skill{
		ID:          tid("skill_dl_proxy"),
		Name:        "dl-proxy-skill",
		Slug:        "dl-proxy-skill",
		Scope:       store.SkillScopeGlobal,
		StoragePath: "skills/global/dl-proxy-skill",
		Status:      "active",
		Created:     now,
		Updated:     now,
	}
	require.NoError(t, s.CreateSkill(ctx, skill))
	sv := &store.SkillVersion{
		ID:      tid("sv_dl_proxy"),
		SkillID: skill.ID,
		Version: "1.0.0",
		Status:  store.SkillVersionStatusPublished,
		Files:   []store.TemplateFile{{Path: "SKILL.md", Size: int64(len(fileBytes)), Hash: fileHash}},
		Created: now,
	}
	require.NoError(t, s.CreateSkillVersion(ctx, sv))
	_, err = stor.Upload(ctx, skill.StoragePath+"/1.0.0/SKILL.md", bytes.NewReader(fileBytes), storage.UploadOptions{})
	require.NoError(t, err)
	_, err = stor.Upload(ctx, skill.StoragePath+"/1.0.0/manifest.json", strings.NewReader("{}"), storage.UploadOptions{})
	require.NoError(t, err)

	hc := &store.HarnessConfig{
		ID:          tid("hc_dl_proxy"),
		Name:        "dl-proxy-hc",
		Slug:        "dl-proxy-hc",
		Harness:     "claude",
		Scope:       store.HarnessConfigScopeGlobal,
		StoragePath: "harness-configs/global/dl-proxy-hc",
		Status:      store.HarnessConfigStatusActive,
		Files:       []store.TemplateFile{{Path: "config.yaml", Size: int64(len(fileBytes)), Hash: fileHash}},
		Created:     now,
		Updated:     now,
	}
	require.NoError(t, s.CreateHarnessConfig(ctx, hc))
	_, err = stor.Upload(ctx, hc.StoragePath+"/config.yaml", bytes.NewReader(fileBytes), storage.UploadOptions{})
	require.NoError(t, err)
	_, err = stor.Upload(ctx, hc.StoragePath+"/manifest.json", strings.NewReader("{}"), storage.UploadOptions{})
	require.NoError(t, err)

	_, trustedNet, err := net.ParseCIDR("10.0.0.0/8")
	require.NoError(t, err)
	srv.transportTrustedNets = []*net.IPNet{trustedNet}
	srv.config.HubEndpoint = ""
	srv.config.HubEndpoints = nil

	for _, ep := range []struct {
		name       string
		path       string
		wantPrefix string
	}{
		{"template download", "/api/v1/templates/" + tmpl.ID + "/download", "https://hub.example.com/api/v1/templates/" + tmpl.ID + "/files/"},
		{"skill download", "/api/v1/skills/" + skill.ID + "/download?version=1.0.0", "https://hub.example.com/api/v1/skills/" + skill.ID + "/files/"},
		{"harness-config download", "/api/v1/harness-configs/" + hc.ID + "/download", "https://hub.example.com/api/v1/harness-configs/" + hc.ID + "/files/"},
	} {
		t.Run(ep.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, ep.path, nil)
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			req.Host = "10.128.0.10:8080"
			req.RemoteAddr = "10.0.0.5:12345"
			req.Header.Set("X-Forwarded-Host", "hub.example.com")
			req.Header.Set("X-Forwarded-Proto", "https")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var resp DownloadResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Len(t, resp.Files, 1)
			assert.True(t, strings.HasPrefix(resp.Files[0].URL, ep.wantPrefix),
				"got %q, want prefix %q", resp.Files[0].URL, ep.wantPrefix)
			assert.Empty(t, resp.ManifestURL, "local-storage download must not leak file:// manifestUrl")
		})
	}
}

func TestLocalStorageTransfer_ProxyAuthorizationThroughIAPGate(t *testing.T) {
	srv, s := testServer(t)
	stor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(stor)

	_, loopbackNet, err := net.ParseCIDR("127.0.0.0/8")
	require.NoError(t, err)
	srv.transportTrustedNets = []*net.IPNet{loopbackNet}

	ctx := context.Background()
	now := time.Now()
	tmpl := &store.Template{
		ID:          tid("tmpl_iap_xfer"),
		Name:        "iap-xfer-template",
		Slug:        "iap-xfer-template",
		Harness:     "claude",
		Scope:       store.TemplateScopeGlobal,
		StoragePath: "templates/global/iap-xfer-template",
		Status:      store.TemplateStatusActive,
		Created:     now,
		Updated:     now,
	}
	require.NoError(t, s.CreateTemplate(ctx, tmpl))

	const expectedProxyAuth = "Bearer iap-oidc-token-123"
	var proxyAuthChecks atomic.Int32

	// Simulate an IAP-gated reverse proxy in front of the Hub.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != expectedProxyAuth {
			http.Error(w, "IAP auth required", http.StatusUnauthorized)
			return
		}
		proxyAuthChecks.Add(1)
		// Strip Proxy-Authorization as IAP does and forward with X-Forwarded-Host.
		r2 := r.Clone(r.Context())
		r2.Header.Del("Proxy-Authorization")
		r2.Header.Set("X-Forwarded-Host", r.Host)
		r2.Header.Set("X-Forwarded-Proto", "http")
		r2.RemoteAddr = "127.0.0.1:45678"
		srv.Handler().ServeHTTP(w, r2)
	}))
	defer proxy.Close()

	payload := []byte("hello from iap transfer\n")
	payloadHash := transfer.HashBytes(payload)

	// 1. Request upload URLs through the IAP-gated proxy.
	uploadReqBody, err := json.Marshal(UploadRequest{
		Files: []FileUploadRequest{{Path: "README.md", Size: int64(len(payload))}},
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL+"/api/v1/templates/"+tmpl.ID+"/upload", bytes.NewReader(uploadReqBody))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.Header.Set("Proxy-Authorization", expectedProxyAuth)
	resp, err := proxy.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var upResp UploadResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&upResp))
	require.Len(t, upResp.UploadURLs, 1)
	assert.True(t, strings.HasPrefix(upResp.UploadURLs[0].URL, proxy.URL+"/api/v1/templates/"+tmpl.ID+"/files/"))

	// 2. Upload file bytes via transfer.Client with same-origin Proxy-Authorization.
	tc := transfer.NewClient(proxy.Client()).WithTransportAuth(&transfer.TransportAuth{
		Origin: proxy.URL,
		Value:  expectedProxyAuth,
	})
	headers := map[string]string{"Authorization": "Bearer " + testDevToken}
	for k, v := range upResp.UploadURLs[0].Headers {
		headers[k] = v
	}
	require.NoError(t, tc.UploadFileWithMethod(ctx, upResp.UploadURLs[0].URL, upResp.UploadURLs[0].Method, headers, bytes.NewReader(payload)))

	// 3. Finalize template so download serves the uploaded file.
	finalizeBody, err := json.Marshal(FinalizeRequest{
		UploadID: upResp.UploadID,
		Manifest: &TemplateManifest{
			Version: "1.0",
			Files:   []store.TemplateFile{{Path: "README.md", Size: int64(len(payload)), Hash: payloadHash}},
		},
	})
	require.NoError(t, err)
	finReq, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL+"/api/v1/templates/"+tmpl.ID+"/finalize", bytes.NewReader(finalizeBody))
	require.NoError(t, err)
	finReq.Header.Set("Content-Type", "application/json")
	finReq.Header.Set("Authorization", "Bearer "+testDevToken)
	finReq.Header.Set("Proxy-Authorization", expectedProxyAuth)
	finResp, err := proxy.Client().Do(finReq)
	require.NoError(t, err)
	defer func() { _ = finResp.Body.Close() }()
	bodyBytes, _ := io.ReadAll(finResp.Body)
	require.Equal(t, http.StatusOK, finResp.StatusCode, string(bodyBytes))

	// 4. Request download URLs and download bytes via transfer.Client with Proxy-Authorization.
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, proxy.URL+"/api/v1/templates/"+tmpl.ID+"/download", nil)
	require.NoError(t, err)
	dlReq.Header.Set("Authorization", "Bearer "+testDevToken)
	dlReq.Header.Set("Proxy-Authorization", expectedProxyAuth)
	dlResp, err := proxy.Client().Do(dlReq)
	require.NoError(t, err)
	defer func() { _ = dlResp.Body.Close() }()
	require.Equal(t, http.StatusOK, dlResp.StatusCode)
	var dlBody DownloadResponse
	require.NoError(t, json.NewDecoder(dlResp.Body).Decode(&dlBody))
	require.Len(t, dlBody.Files, 1)
	assert.Empty(t, dlBody.ManifestURL)

	// Attach Bearer auth on the HTTP client for Hub app-layer auth while
	// transfer.Client attaches same-origin Proxy-Authorization for IAP.
	authClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			clone := r.Clone(r.Context())
			clone.Header.Set("Authorization", "Bearer "+testDevToken)
			return proxy.Client().Transport.RoundTrip(clone)
		}),
	}
	dlTransfer := transfer.NewClient(authClient).WithTransportAuth(&transfer.TransportAuth{
		Origin: proxy.URL,
		Value:  expectedProxyAuth,
	})
	gotBytes, err := dlTransfer.DownloadFile(ctx, dlBody.Files[0].URL)
	require.NoError(t, err)
	assert.Equal(t, payload, gotBytes)

	assert.GreaterOrEqual(t, proxyAuthChecks.Load(), int32(5), "upload URL, file PUT, finalize, download URL, and file GET must all pass IAP Proxy-Authorization gate")
}
