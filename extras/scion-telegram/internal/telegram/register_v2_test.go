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

package telegram

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func cancelPendingRegistrations(h *RegistrationHandler) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, reg := range h.pending {
		if reg.pollCancel != nil {
			reg.pollCancel()
		}
	}
}

func TestV2_RegisterLinkURLPrecedence(t *testing.T) {
	tests := []struct {
		name         string
		hubSuffix    string
		publicURL    string
		registerURL  string
		wantBaseLink string
	}{
		{
			name:         "register_url overrides public_url and hub_url",
			publicURL:    "https://public.example.com",
			registerURL:  "https://register.example.com",
			wantBaseLink: "https://register.example.com",
		},
		{
			name:         "public_url used when register_url unset",
			publicURL:    "https://public.example.com",
			registerURL:  "",
			wantBaseLink: "https://public.example.com",
		},
		{
			name:         "public_url used when register_url is whitespace",
			publicURL:    "  https://public.example.com  ",
			registerURL:  "   ",
			wantBaseLink: "https://public.example.com",
		},
		{
			name:         "falls back to hub_url when register_url and public_url unset",
			publicURL:    "",
			registerURL:  "",
			wantBaseLink: "", // filled with hubSrv.URL below
		},
		{
			name:         "trailing slashes normalized on register_url",
			publicURL:    "https://public.example.com/",
			registerURL:  "  https://register.example.com///  ",
			wantBaseLink: "https://register.example.com",
		},
		{
			name:         "trailing slashes normalized on public_url",
			publicURL:    "https://public.example.com///",
			registerURL:  "",
			wantBaseLink: "https://public.example.com",
		},
		{
			name:         "trailing slashes normalized on hub_url fallback",
			hubSuffix:    "///",
			publicURL:    "",
			registerURL:  "",
			wantBaseLink: "", // filled with hubSrv.URL below
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tgSrv := newFakeTGServerV2(t)

			var mu sync.Mutex
			var linkReqCount int
			var lastCode string
			hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/api/v1/telegram/link" {
					var req linkingCodeRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
						mu.Lock()
						linkReqCount++
						lastCode = req.Code
						mu.Unlock()
					}
					w.WriteHeader(http.StatusOK)
					return
				}
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/telegram/link/status" {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(linkingStatusResponse{Status: "pending"})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer hubSrv.Close()

			b := NewV2(slog.Default())
			defer b.Close()

			cfg := map[string]string{
				"bot_token":    "test-token",
				"api_base_url": tgSrv.srv.URL,
				"hub_url":      hubSrv.URL + tc.hubSuffix,
				"db_path":      filepath.Join(t.TempDir(), "test.db"),
			}
			if tc.publicURL != "" {
				cfg["public_url"] = tc.publicURL
			}
			if tc.registerURL != "" {
				cfg["register_url"] = tc.registerURL
			}

			require.NoError(t, b.Configure(cfg))
			t.Cleanup(func() { cancelPendingRegistrations(b.gen.registration) })

			// Trigger /register in a direct message.
			b.gen.registration.HandleRegister(&TGMessage{
				MessageID: 1,
				From:      &TGUser{ID: 4242, Username: "alice"},
				Chat:      TGChat{ID: 4242, Type: "private"},
				Text:      "/register",
			})

			// Internal Hub API call must always hit hub_url (hubSrv).
			mu.Lock()
			gotCount := linkReqCount
			gotCode := lastCode
			mu.Unlock()
			require.Equal(t, 1, gotCount, "expected /api/v1/telegram/link POST to hit hub_url")
			require.Len(t, gotCode, linkingCodeLength)

			tgSrv.mu.Lock()
			require.Len(t, tgSrv.sentMessages, 1)
			sent := tgSrv.sentMessages[0]
			tgSrv.mu.Unlock()

			require.NotNil(t, sent.ReplyMarkup)
			require.Len(t, sent.ReplyMarkup.InlineKeyboard, 1)
			require.Len(t, sent.ReplyMarkup.InlineKeyboard[0], 1)

			wantBase := tc.wantBaseLink
			if wantBase == "" {
				wantBase = hubSrv.URL
			}
			wantURL := wantBase + "/profile/telegram?code=" + gotCode
			gotURL := sent.ReplyMarkup.InlineKeyboard[0][0].URL
			assert.Equal(t, wantURL, gotURL)
			parsed, err := url.Parse(gotURL)
			require.NoError(t, err)
			assert.False(t, strings.Contains(parsed.Path, "//"),
				"registration URL path should not contain double slashes: %s", gotURL)
		})
	}
}

func TestV2_ReconfigureUpdatesRegisterBaseURL(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/telegram/link" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer hubSrv.Close()

	b := NewV2(slog.Default())
	defer b.Close()

	dbPath := filepath.Join(t.TempDir(), "reconfig.db")

	// 1. Initial configure with register_url + public_url + hub_url.
	require.NoError(t, b.Configure(map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tgSrv.srv.URL,
		"hub_url":      hubSrv.URL,
		"public_url":   "https://public.example.com",
		"register_url": "https://custom.example.com",
		"db_path":      dbPath,
	}))
	assert.Equal(t, "https://custom.example.com", b.gen.registration.registerBaseURL)

	// 2. Live reconfigure removing register_url falls back to public_url.
	require.NoError(t, b.Configure(map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tgSrv.srv.URL,
		"hub_url":      hubSrv.URL,
		"public_url":   "https://public.example.com/",
		"db_path":      dbPath,
	}))
	assert.Equal(t, "https://public.example.com/", b.gen.registration.registerBaseURL)

	// 3. Live reconfigure removing both falls back to hub_url.
	require.NoError(t, b.Configure(map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tgSrv.srv.URL,
		"hub_url":      hubSrv.URL,
		"db_path":      dbPath,
	}))
	assert.Equal(t, hubSrv.URL, b.gen.registration.registerBaseURL)
}
