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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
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
