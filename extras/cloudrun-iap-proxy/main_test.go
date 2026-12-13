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

package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestParseTargetURL(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantErr  bool
		wantHost string
	}{
		{
			name:     "valid http url",
			input:    "http://10.128.0.10:8080",
			wantErr:  false,
			wantHost: "10.128.0.10:8080",
		},
		{
			name:     "valid https url",
			input:    "https://example.internal:8443",
			wantErr:  false,
			wantHost: "example.internal:8443",
		},
		{
			name:     "missing scheme adds http",
			input:    "10.128.0.10:8080",
			wantErr:  false,
			wantHost: "10.128.0.10:8080",
		},
		{
			name:    "empty string fails",
			input:   "",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, err := parseTargetURL(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for input %q, got nil", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for input %q: %v", tc.input, err)
			}
			if u.Host != tc.wantHost {
				t.Errorf("host = %q, want %q", u.Host, tc.wantHost)
			}
		})
	}
}

func TestHealthCheck(t *testing.T) {
	for _, mode := range []string{proxyModeIAP, proxyModePublic} {
		t.Run("mode="+mode, func(t *testing.T) {
			backendHits := 0
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backendHits++
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer backend.Close()
			target, _ := url.Parse(backend.URL)

			handler := newMuxWithConfig(&proxyConfig{
				Mode:        mode,
				TargetURL:   target,
				PublicHost:  "public.example.com",
				TrustGFEXFF: true,
			})

			req := httptest.NewRequest(http.MethodGet, "/proxy-healthz", nil)
			rr := httptest.NewRecorder()

			handler.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
			}
			if backendHits != 0 {
				t.Errorf("backendHits = %d, want 0", backendHits)
			}

			var body map[string]string
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatalf("failed to decode json body: %v", err)
			}
			if body["status"] != "ok" {
				t.Errorf("body status = %q, want 'ok'", body["status"])
			}
			if body["service"] != "cloudrun-iap-proxy" {
				t.Errorf("body service = %q, want 'cloudrun-iap-proxy'", body["service"])
			}
		})
	}
}

func TestProxyForwardingAndIAPHeaders(t *testing.T) {
	type receivedReq struct {
		Host     string
		Path     string
		Query    string
		JWT      string
		Email    string
		UserID   string
		BodyText string
	}

	var received receivedReq
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		received = receivedReq{
			Host:     r.Host,
			Path:     r.URL.Path,
			Query:    r.URL.RawQuery,
			JWT:      r.Header.Get("X-Goog-IAP-JWT-Assertion"),
			Email:    r.Header.Get("X-Goog-Authenticated-User-Email"),
			UserID:   r.Header.Get("X-Goog-Authenticated-User-Id"),
			BodyText: string(bodyBytes),
		}
		w.Header().Set("X-Backend-Reply", "pong")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("backend-response"))
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("failed to parse backend url: %v", err)
	}

	handler := newMux(backendURL)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents?filter=active", strings.NewReader("sample-payload"))
	req.Header.Set("X-Goog-IAP-JWT-Assertion", "test-iap-jwt-token")
	req.Header.Set("X-Goog-Authenticated-User-Email", "accounts.google.com:developer@example.com")
	req.Header.Set("X-Goog-Authenticated-User-Id", "accounts.google.com:123456789")

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	if rr.Header().Get("X-Backend-Reply") != "pong" {
		t.Errorf("expected X-Backend-Reply header 'pong', got %q", rr.Header().Get("X-Backend-Reply"))
	}
	if rr.Body.String() != "backend-response" {
		t.Errorf("body = %q, want 'backend-response'", rr.Body.String())
	}

	if received.Host != backendURL.Host {
		t.Errorf("forwarded Host = %q, want %q", received.Host, backendURL.Host)
	}
	if received.Path != "/api/v1/agents" {
		t.Errorf("forwarded Path = %q, want '/api/v1/agents'", received.Path)
	}
	if received.Query != "filter=active" {
		t.Errorf("forwarded Query = %q, want 'filter=active'", received.Query)
	}
	if received.JWT != "test-iap-jwt-token" {
		t.Errorf("forwarded JWT = %q, want 'test-iap-jwt-token'", received.JWT)
	}
	if received.Email != "accounts.google.com:developer@example.com" {
		t.Errorf("forwarded Email = %q, want 'accounts.google.com:developer@example.com'", received.Email)
	}
	if received.UserID != "accounts.google.com:123456789" {
		t.Errorf("forwarded UserID = %q, want 'accounts.google.com:123456789'", received.UserID)
	}
	if received.BodyText != "sample-payload" {
		t.Errorf("forwarded BodyText = %q, want 'sample-payload'", received.BodyText)
	}
}

func TestProxyErrorReturns502(t *testing.T) {
	// Point to unreachable local port
	target, _ := url.Parse("http://127.0.0.1:54321")
	handler := newMux(target)

	req := httptest.NewRequest(http.MethodGet, "/some-route", nil)
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway, got %d", rr.Code)
	}
}

// Client-supplied Forwarded, X-Forwarded-For, and X-Forwarded-Host are always
// replaced by the proxy, and Connection cannot strip the proxy's headers.
// X-Forwarded-Proto honors a single valid http/https GFE value when
// TrustGFEProto=true (the default), rejects multi-value/invalid headers, and
// reflects only the proxy's own TLS connection when TrustGFEProto=false.
func TestProxyReplacesClientForwardingHeaders(t *testing.T) {
	for name, tc := range map[string]struct {
		trustGFEProto bool
		tls           bool
		inProtos      []string
		want          string
	}{
		"TrustGFEProto=false ignores single client https":        {trustGFEProto: false, inProtos: []string{"https"}, want: "http"},
		"TrustGFEProto=false proxy terminated TLS":               {trustGFEProto: false, tls: true, inProtos: []string{"http"}, want: "https"},
		"TrustGFEProto=true honors single GFE https":             {trustGFEProto: true, inProtos: []string{"https"}, want: "https"},
		"TrustGFEProto=true rejects multi-value XFP (Cloud Run)": {trustGFEProto: true, inProtos: []string{"https", "ftp"}, want: "http"},
		"TrustGFEProto=true proxy terminated TLS":                {trustGFEProto: true, tls: true, inProtos: []string{"https", "ftp"}, want: "https"},
	} {
		t.Run(name, func(t *testing.T) {
			var gotProto, gotForwarded, gotFor, gotHost []string
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotProto = r.Header.Values("X-Forwarded-Proto")
				gotForwarded = r.Header.Values("Forwarded")
				gotFor = r.Header.Values("X-Forwarded-For")
				gotHost = r.Header.Values("X-Forwarded-Host")
				w.WriteHeader(http.StatusOK)
			}))
			defer backend.Close()
			backendURL, err := url.Parse(backend.URL)
			if err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodGet, "/api/v1/brokers/join", nil)
			req.TLS = nil
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			for _, p := range tc.inProtos {
				req.Header.Add("X-Forwarded-Proto", p)
			}
			req.Header.Set("Forwarded", "for=198.51.100.7;proto=https")
			req.Header.Set("X-Forwarded-For", "198.51.100.7")
			req.Header.Set("X-Forwarded-Host", "attacker.example")
			// A client naming the proxy's own headers as hop-by-hop must not
			// be able to strip them.
			req.Header.Set("Connection", "X-Forwarded-Proto, X-Forwarded-Host, X-Forwarded-For")
			req.Host = "hub.example.com"
			req.RemoteAddr = "203.0.113.9:4321"
			rr := httptest.NewRecorder()
			handler := newMuxWithConfig(&proxyConfig{
				Mode:          proxyModeIAP,
				TargetURL:     backendURL,
				TrustGFEProto: tc.trustGFEProto,
			})
			handler.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d", rr.Code)
			}
			if len(gotProto) != 1 || gotProto[0] != tc.want {
				t.Errorf("backend X-Forwarded-Proto = %q, want exactly [%q]", gotProto, tc.want)
			}
			if len(gotForwarded) != 0 {
				t.Errorf("backend Forwarded = %q, want none (client value dropped)", gotForwarded)
			}
			if len(gotFor) != 1 || gotFor[0] != "203.0.113.9" {
				t.Errorf("backend X-Forwarded-For = %q, want exactly the immediate peer [203.0.113.9]", gotFor)
			}
			if len(gotHost) != 1 || gotHost[0] != "hub.example.com" {
				t.Errorf("backend X-Forwarded-Host = %q, want exactly the served host [hub.example.com]", gotHost)
			}
		})
	}
}

func mapGetenv(m map[string]string) func(string) string {
	return func(k string) string {
		return m[k]
	}
}

func TestParseProxyConfig(t *testing.T) {
	tests := []struct {
		name            string
		env             map[string]string
		wantErr         bool
		wantMode        string
		wantPublicHost  string
		wantContentHost string
		wantTrustGFE    bool
	}{
		{
			name:     "default mode is iap",
			env:      map[string]string{"TARGET_URL": "http://10.128.0.10:8080"},
			wantMode: proxyModeIAP,
		},
		{
			name:     "explicit iap mode",
			env:      map[string]string{"PROXY_MODE": "iap", "TARGET_URL": "http://10.128.0.10:8080"},
			wantMode: proxyModeIAP,
		},
		{
			name:    "unknown mode fails closed",
			env:     map[string]string{"PROXY_MODE": "hybrid", "TARGET_URL": "http://10.128.0.10:8080"},
			wantErr: true,
		},
		{
			name:    "public mode requires PUBLIC_HOST",
			env:     map[string]string{"PROXY_MODE": "public", "TARGET_URL": "http://10.128.0.10:8080"},
			wantErr: true,
		},
		{
			name: "public mode valid minimal",
			env: map[string]string{
				"PROXY_MODE":  "public",
				"TARGET_URL":  "http://10.128.0.10:8080",
				"PUBLIC_HOST": "public.example.com",
			},
			wantMode:       proxyModePublic,
			wantPublicHost: "public.example.com",
			wantTrustGFE:   true,
		},
		{
			name: "public mode with port and content host",
			env: map[string]string{
				"PROXY_MODE":    "public",
				"TARGET_URL":    "http://10.128.0.10:8080",
				"PUBLIC_HOST":   "public.example.com:8443",
				"CONTENT_HOST":  "content.example-usercontent.com:8443",
				"TRUST_GFE_XFF": "false",
			},
			wantMode:        proxyModePublic,
			wantPublicHost:  "public.example.com:8443",
			wantContentHost: "content.example-usercontent.com:8443",
			wantTrustGFE:    false,
		},
		{
			name: "public mode rejects scheme in PUBLIC_HOST",
			env: map[string]string{
				"PROXY_MODE":  "public",
				"TARGET_URL":  "http://10.128.0.10:8080",
				"PUBLIC_HOST": "https://public.example.com",
			},
			wantErr: true,
		},
		{
			name: "public mode rejects path in PUBLIC_HOST",
			env: map[string]string{
				"PROXY_MODE":  "public",
				"TARGET_URL":  "http://10.128.0.10:8080",
				"PUBLIC_HOST": "public.example.com/hooks",
			},
			wantErr: true,
		},
		{
			name: "public mode rejects whitespace in PUBLIC_HOST",
			env: map[string]string{
				"PROXY_MODE":  "public",
				"TARGET_URL":  "http://10.128.0.10:8080",
				"PUBLIC_HOST": "public.example.com ",
			},
			wantErr: true,
		},
		{
			name: "public mode rejects empty port in PUBLIC_HOST",
			env: map[string]string{
				"PROXY_MODE":  "public",
				"TARGET_URL":  "http://10.128.0.10:8080",
				"PUBLIC_HOST": "public.example.com:",
			},
			wantErr: true,
		},
		{
			name: "public mode rejects out of range port in PUBLIC_HOST",
			env: map[string]string{
				"PROXY_MODE":  "public",
				"TARGET_URL":  "http://10.128.0.10:8080",
				"PUBLIC_HOST": "public.example.com:70000",
			},
			wantErr: true,
		},
		{
			name: "public mode rejects invalid CONTENT_HOST",
			env: map[string]string{
				"PROXY_MODE":   "public",
				"TARGET_URL":   "http://10.128.0.10:8080",
				"PUBLIC_HOST":  "public.example.com",
				"CONTENT_HOST": "https://content.example-usercontent.com",
			},
			wantErr: true,
		},
		{
			name: "public mode rejects CONTENT_HOST equal to PUBLIC_HOST",
			env: map[string]string{
				"PROXY_MODE":   "public",
				"TARGET_URL":   "http://10.128.0.10:8080",
				"PUBLIC_HOST":  "public.example.com",
				"CONTENT_HOST": "PUBLIC.EXAMPLE.COM",
			},
			wantErr: true,
		},
		{
			name: "public mode rejects invalid TRUST_GFE_XFF",
			env: map[string]string{
				"PROXY_MODE":    "public",
				"TARGET_URL":    "http://10.128.0.10:8080",
				"PUBLIC_HOST":   "public.example.com",
				"TRUST_GFE_XFF": "yes-please",
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parseProxyConfig(mapGetenv(tc.env))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (cfg=%+v)", cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.Mode != tc.wantMode {
				t.Errorf("Mode = %q, want %q", cfg.Mode, tc.wantMode)
			}
			if cfg.PublicHost != tc.wantPublicHost {
				t.Errorf("PublicHost = %q, want %q", cfg.PublicHost, tc.wantPublicHost)
			}
			if cfg.ContentHost != tc.wantContentHost {
				t.Errorf("ContentHost = %q, want %q", cfg.ContentHost, tc.wantContentHost)
			}
			if cfg.TrustGFEXFF != tc.wantTrustGFE {
				t.Errorf("TrustGFEXFF = %v, want %v", cfg.TrustGFEXFF, tc.wantTrustGFE)
			}
		})
	}
}

func TestPublicProxy_HostPinning(t *testing.T) {
	tests := []struct {
		name        string
		publicHost  string
		contentHost string
		inHost      string
		wantHost    string
	}{
		{
			name:       "arbitrary hub host pinned to PUBLIC_HOST",
			publicHost: "public.example.com",
			inHost:     "hub.example.com",
			wantHost:   "public.example.com",
		},
		{
			name:       "content host pinned to PUBLIC_HOST when CONTENT_HOST unset",
			publicHost: "public.example.com",
			inHost:     "content.example-usercontent.com",
			wantHost:   "public.example.com",
		},
		{
			name:        "matching CONTENT_HOST pinned to CONTENT_HOST",
			publicHost:  "public.example.com",
			contentHost: "content.example-usercontent.com",
			inHost:      "content.example-usercontent.com",
			wantHost:    "content.example-usercontent.com",
		},
		{
			name:        "matching CONTENT_HOST case-insensitive",
			publicHost:  "public.example.com",
			contentHost: "content.example-usercontent.com",
			inHost:      "CONTENT.EXAMPLE-USERCONTENT.COM",
			wantHost:    "content.example-usercontent.com",
		},
		{
			name:        "CONTENT_HOST with port requires exact port match",
			publicHost:  "public.example.com",
			contentHost: "content.example-usercontent.com:8443",
			inHost:      "content.example-usercontent.com",
			wantHost:    "public.example.com",
		},
		{
			name:        "CONTENT_HOST with matching port",
			publicHost:  "public.example.com",
			contentHost: "content.example-usercontent.com:8443",
			inHost:      "CONTENT.EXAMPLE-USERCONTENT.COM:8443",
			wantHost:    "content.example-usercontent.com:8443",
		},
		{
			name:        "spoofed hub host still pinned to PUBLIC_HOST when CONTENT_HOST set",
			publicHost:  "public.example.com",
			contentHost: "content.example-usercontent.com",
			inHost:      "hub.example.com",
			wantHost:    "public.example.com",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotHost, gotXFH string
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHost = r.Host
				gotXFH = r.Header.Get("X-Forwarded-Host")
				w.WriteHeader(http.StatusOK)
			}))
			defer backend.Close()

			backendURL, err := url.Parse(backend.URL)
			if err != nil {
				t.Fatal(err)
			}

			cfg := &proxyConfig{
				Mode:        proxyModePublic,
				TargetURL:   backendURL,
				PublicHost:  tc.publicHost,
				ContentHost: tc.contentHost,
				TrustGFEXFF: true,
			}
			handler := newMuxWithConfig(cfg)

			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.Host = tc.inHost
			req.Header.Set("X-Forwarded-Host", "evil.example.com")
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rr.Code)
			}
			if gotHost != tc.wantHost {
				t.Errorf("backend r.Host = %q, want %q", gotHost, tc.wantHost)
			}
			if gotXFH != tc.wantHost {
				t.Errorf("backend X-Forwarded-Host = %q, want %q", gotXFH, tc.wantHost)
			}
		})
	}
}

func TestPublicProxy_HeaderStripping(t *testing.T) {
	var received http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &proxyConfig{
		Mode:        proxyModePublic,
		TargetURL:   backendURL,
		PublicHost:  "public.example.com",
		TrustGFEXFF: true,
	}
	handler := newMuxWithConfig(cfg)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/00000000-0000-0000-0000-000000000001", strings.NewReader(`{"ok":true}`))
	req.Host = "hub.example.com"
	req.RemoteAddr = "10.128.0.5:4321"

	// Canonical identity & credential headers that MUST be stripped
	stripped := map[string]string{
		"X-Goog-IAP-JWT-Assertion":           "forged-iap-jwt",
		"X-Goog-Authenticated-User-Email":    "accounts.google.com:attacker@example.com",
		"X-Goog-Authenticated-User-Id":       "accounts.google.com:99999",
		"X-Auth-Proxy-JWT":                   "forged-proxy-jwt",
		"Cf-Access-Jwt-Assertion":            "forged-cf-jwt",
		"Cf-Access-Authenticated-User-Email": "attacker@example.com",
		"Cookie":                             "scion_session=forged",
		"Authorization":                      "Bearer scion_pat_forged",
		"Proxy-Authorization":                "Bearer forged-iap-oidc",
		"X-Serverless-Authorization":         "Bearer forged-cloudrun-oidc",
		"X-Forwarded-User-Email":             "attacker@example.com",
		"X-Forwarded-User-Id":                "99999",
		"X-Scion-Agent-Token":                "forged-agent-token",
		"X-Scion-Broker-ID":                  "broker-1",
		"X-Scion-Broker-Signature":           "forged-sig",
		"X-Scion-Federation-Token":           "forged-fed-token",
	}
	for k, v := range stripped {
		req.Header.Set(k, v)
	}

	// Non-canonical header map keys that MUST also be stripped
	req.Header["x-goog-iap-jwt-assertion"] = []string{"non-canonical-jwt"}
	req.Header["x-scion-custom-auth"] = []string{"non-canonical-scion"}
	req.Header["x-forwarded-user-groups"] = []string{"admins"}
	req.Header["authorization"] = []string{"Bearer lower-case"}

	// Connection header naming both forbidden and forwarding headers
	req.Header.Set("Connection", "X-Goog-IAP-JWT-Assertion, Authorization, X-Forwarded-For, X-Forwarded-Host")

	// Allowed webhook headers that MUST be preserved
	preserved := map[string]string{
		"X-Scion-Signature":   "t=1700000000,v1=abcdef",
		"X-Scion-Delivery":    "delivery-123",
		"X-Scion-Event":       "push",
		"X-Scion-Subject":     "repo/foo",
		"X-Hub-Signature-256": "sha256=deadbeef",
		"Content-Type":        "application/json",
	}
	for k, v := range preserved {
		req.Header.Set(k, v)
	}

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}

	for k := range stripped {
		if vals := received.Values(k); len(vals) != 0 {
			t.Errorf("header %q was not stripped: got %q", k, vals)
		}
	}
	for k := range received {
		if shouldStripPublicHeader(k) {
			t.Errorf("forbidden header %q leaked to backend: %q", k, received[k])
		}
	}
	for k, want := range preserved {
		if got := received.Get(k); got != want {
			t.Errorf("preserved header %q = %q, want %q", k, got, want)
		}
	}
	if got := received.Get("X-Forwarded-Host"); got != "public.example.com" {
		t.Errorf("X-Forwarded-Host = %q, want %q", got, "public.example.com")
	}
}

func TestPublicProxy_ClientIPAndForwarding(t *testing.T) {
	t.Run("TRUST_GFE_XFF=true preserves rightmost GFE IP and distinguishes callers", func(t *testing.T) {
		var gotXFF, gotProto, gotForwarded []string
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotXFF = r.Header.Values("X-Forwarded-For")
			gotProto = r.Header.Values("X-Forwarded-Proto")
			gotForwarded = r.Header.Values("Forwarded")
			w.WriteHeader(http.StatusOK)
		}))
		defer backend.Close()
		backendURL, _ := url.Parse(backend.URL)

		handler := newMuxWithConfig(&proxyConfig{
			Mode:          proxyModePublic,
			TargetURL:     backendURL,
			PublicHost:    "public.example.com",
			TrustGFEXFF:   true,
			TrustGFEProto: true,
		})

		// Caller 1 with spoofed leftmost IP; GFE appended real client IP 198.51.100.42
		// and set X-Forwarded-Proto: https, which is honored when TrustGFEProto=true.
		req1 := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", nil)
		req1.RemoteAddr = "10.128.0.9:50000"
		req1.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.42")
		req1.Header.Set("X-Forwarded-Proto", "https")
		req1.Header.Set("Forwarded", "for=1.2.3.4;proto=https")
		rr1 := httptest.NewRecorder()
		handler.ServeHTTP(rr1, req1)
		if rr1.Code != http.StatusOK {
			t.Fatalf("req1 status = %d", rr1.Code)
		}
		if len(gotXFF) != 1 || gotXFF[0] != "198.51.100.42" {
			t.Errorf("req1 X-Forwarded-For = %q, want [198.51.100.42]", gotXFF)
		}
		if len(gotProto) != 1 || gotProto[0] != "https" {
			t.Errorf("req1 X-Forwarded-Proto = %q, want [https]", gotProto)
		}
		if len(gotForwarded) != 0 {
			t.Errorf("req1 Forwarded = %q, want empty", gotForwarded)
		}

		// Caller 2 with TLS terminated by proxy produces distinct XFF and https proto.
		req2 := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", nil)
		req2.TLS = &tls.ConnectionState{}
		req2.RemoteAddr = "10.128.0.9:50001"
		req2.Header.Set("X-Forwarded-For", "203.0.113.10")
		req2.Header.Set("X-Forwarded-Proto", "http")
		rr2 := httptest.NewRecorder()
		handler.ServeHTTP(rr2, req2)
		if rr2.Code != http.StatusOK {
			t.Fatalf("req2 status = %d", rr2.Code)
		}
		if len(gotXFF) != 1 || gotXFF[0] != "203.0.113.10" {
			t.Errorf("req2 X-Forwarded-For = %q, want [203.0.113.10]", gotXFF)
		}
		if len(gotProto) != 1 || gotProto[0] != "https" {
			t.Errorf("req2 X-Forwarded-Proto = %q, want [https]", gotProto)
		}

		// Malformed rightmost XFF entry falls back to RemoteAddr.
		req3 := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", nil)
		req3.RemoteAddr = "10.128.0.9:50002"
		req3.Header.Set("X-Forwarded-For", "1.2.3.4, not-an-ip")
		rr3 := httptest.NewRecorder()
		handler.ServeHTTP(rr3, req3)
		if rr3.Code != http.StatusOK {
			t.Fatalf("req3 status = %d", rr3.Code)
		}
		if len(gotXFF) != 1 || gotXFF[0] != "10.128.0.9" {
			t.Errorf("req3 X-Forwarded-For = %q, want fallback [10.128.0.9]", gotXFF)
		}

		// IPv6 literal with zone ID is rejected and falls back to RemoteAddr.
		req4 := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", nil)
		req4.RemoteAddr = "10.128.0.9:50003"
		req4.Header.Set("X-Forwarded-For", "fe80::1%eth0")
		rr4 := httptest.NewRecorder()
		handler.ServeHTTP(rr4, req4)
		if rr4.Code != http.StatusOK {
			t.Fatalf("req4 status = %d", rr4.Code)
		}
		if len(gotXFF) != 1 || gotXFF[0] != "10.128.0.9" {
			t.Errorf("req4 X-Forwarded-For = %q, want fallback [10.128.0.9]", gotXFF)
		}
	})

	t.Run("TRUST_GFE_XFF=false ignores spoofed XFF and uses RemoteAddr", func(t *testing.T) {
		var gotXFF, gotProto, gotForwarded []string
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotXFF = r.Header.Values("X-Forwarded-For")
			gotProto = r.Header.Values("X-Forwarded-Proto")
			gotForwarded = r.Header.Values("Forwarded")
			w.WriteHeader(http.StatusOK)
		}))
		defer backend.Close()
		backendURL, _ := url.Parse(backend.URL)

		handler := newMuxWithConfig(&proxyConfig{
			Mode:          proxyModePublic,
			TargetURL:     backendURL,
			PublicHost:    "public.example.com",
			TrustGFEXFF:   false,
			TrustGFEProto: false,
		})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", nil)
		req.RemoteAddr = "203.0.113.9:4321"
		req.Header.Set("X-Forwarded-For", "198.51.100.42")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Forwarded", "for=198.51.100.42;proto=https")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d", rr.Code)
		}
		if len(gotXFF) != 1 || gotXFF[0] != "203.0.113.9" {
			t.Errorf("X-Forwarded-For = %q, want [203.0.113.9]", gotXFF)
		}
		if len(gotProto) != 1 || gotProto[0] != "http" {
			t.Errorf("X-Forwarded-Proto = %q, want [http]", gotProto)
		}
		if len(gotForwarded) != 0 {
			t.Errorf("Forwarded = %q, want empty", gotForwarded)
		}
	})
}

func TestNewHTTPServer_Timeouts(t *testing.T) {
	pubSrv := newHTTPServer(":8080", http.NewServeMux(), &proxyConfig{Mode: proxyModePublic})
	if pubSrv.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("public ReadHeaderTimeout = %v, want 10s", pubSrv.ReadHeaderTimeout)
	}
	if pubSrv.ReadTimeout != 30*time.Second {
		t.Errorf("public ReadTimeout = %v, want 30s", pubSrv.ReadTimeout)
	}
	if pubSrv.WriteTimeout != 60*time.Second {
		t.Errorf("public WriteTimeout = %v, want 60s", pubSrv.WriteTimeout)
	}

	iapSrv := newHTTPServer(":8080", http.NewServeMux(), &proxyConfig{Mode: proxyModeIAP})
	if iapSrv.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("iap ReadHeaderTimeout = %v, want 10s", iapSrv.ReadHeaderTimeout)
	}
	if iapSrv.ReadTimeout != 60*time.Minute {
		t.Errorf("iap ReadTimeout = %v, want 60m", iapSrv.ReadTimeout)
	}
	if iapSrv.WriteTimeout != 60*time.Minute {
		t.Errorf("iap WriteTimeout = %v, want 60m", iapSrv.WriteTimeout)
	}
	if iapSrv.IdleTimeout != 120*time.Second {
		t.Errorf("iap IdleTimeout = %v, want 120s", iapSrv.IdleTimeout)
	}
}

func TestPublicProxy_DoesNotLogQueryOrSecrets(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	backendURL, _ := url.Parse(backend.URL)

	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	handler := newMuxWithConfig(&proxyConfig{
		Mode:        proxyModePublic,
		TargetURL:   backendURL,
		PublicHost:  "public.example.com",
		TrustGFEXFF: true,
	})

	req := httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json?token=super-secret-query-val", nil)
	req.Header.Set("Authorization", "Bearer super-secret-bearer-val")
	req.Header.Set("X-Goog-IAP-JWT-Assertion", "super-secret-iap-jwt")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	logged := logBuf.String()
	for _, secret := range []string{"super-secret-query-val", "super-secret-bearer-val", "super-secret-iap-jwt"} {
		if strings.Contains(logged, secret) {
			t.Errorf("log output leaked sensitive value %q: %s", secret, logged)
		}
	}
}

func TestProxy_NonCanonicalPathsForwardedUnchanged(t *testing.T) {
	type backendHit struct {
		Method     string
		RequestURI string
		Path       string
		RawPath    string
		RawQuery   string
		Host       string
		Headers    http.Header
	}

	pathCases := []struct {
		name           string
		method         string
		target         string
		wantRequestURI string
		wantPath       string
		wantRawPath    string
		wantQuery      string
		backendStatus  int
		backendBody    string
	}{
		{
			name:           "leading double slash GET",
			method:         http.MethodGet,
			target:         "//healthz?check=1",
			wantRequestURI: "//healthz?check=1",
			wantPath:       "//healthz",
			wantQuery:      "check=1",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-double-slash",
		},
		{
			name:           "leading double slash POST",
			method:         http.MethodPost,
			target:         "//healthz?check=2",
			wantRequestURI: "//healthz?check=2",
			wantPath:       "//healthz",
			wantQuery:      "check=2",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-post-double-slash",
		},
		{
			name:           "internal double slash",
			method:         http.MethodGet,
			target:         "/a//b?x=1&y=2",
			wantRequestURI: "/a//b?x=1&y=2",
			wantPath:       "/a//b",
			wantQuery:      "x=1&y=2",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-internal-double-slash",
		},
		{
			name:           "dot segment current dir",
			method:         http.MethodGet,
			target:         "/./healthz?dot=1",
			wantRequestURI: "/./healthz?dot=1",
			wantPath:       "/./healthz",
			wantQuery:      "dot=1",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-dot",
		},
		{
			name:           "dot-dot segment traversal",
			method:         http.MethodGet,
			target:         "/a/../healthz?up=1",
			wantRequestURI: "/a/../healthz?up=1",
			wantPath:       "/a/../healthz",
			wantQuery:      "up=1",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-dotdot",
		},
		{
			name:           "encoded slash",
			method:         http.MethodPost,
			target:         "/api/v1/hooks/a%2Fb?sig=ok",
			wantRequestURI: "/api/v1/hooks/a%2Fb?sig=ok",
			wantPath:       "/api/v1/hooks/a/b",
			wantRawPath:    "/api/v1/hooks/a%2Fb",
			wantQuery:      "sig=ok",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-encoded-slash",
		},
		{
			name:           "double slash proxy-healthz forwarded to hub",
			method:         http.MethodGet,
			target:         "//proxy-healthz",
			wantRequestURI: "//proxy-healthz",
			wantPath:       "//proxy-healthz",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-double-proxy-healthz",
		},
		{
			name:           "dot-dot from proxy-healthz forwarded to hub",
			method:         http.MethodGet,
			target:         "/proxy-healthz/../api/v1/agents",
			wantRequestURI: "/proxy-healthz/../api/v1/agents",
			wantPath:       "/proxy-healthz/../api/v1/agents",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-proxy-healthz-dotdot",
		},
		{
			name:           "proxy-healthz subpath forwarded to hub",
			method:         http.MethodGet,
			target:         "/proxy-healthz/extra",
			wantRequestURI: "/proxy-healthz/extra",
			wantPath:       "/proxy-healthz/extra",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-proxy-healthz-sub",
		},
		{
			name:           "percent-encoded proxy-healthz forwarded to hub",
			method:         http.MethodGet,
			target:         "/%70roxy-healthz",
			wantRequestURI: "/%70roxy-healthz",
			wantPath:       "/proxy-healthz",
			wantRawPath:    "/%70roxy-healthz",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-encoded-proxy-healthz",
		},
		{
			name:           "percent-encoded trailing proxy-healthz forwarded to hub",
			method:         http.MethodGet,
			target:         "/proxy-health%7A",
			wantRequestURI: "/proxy-health%7A",
			wantPath:       "/proxy-healthz",
			wantRawPath:    "/proxy-health%7A",
			backendStatus:  http.StatusNotFound,
			backendBody:    "hub-404-encoded-trailing-proxy-healthz",
		},
		{
			name:           "canonical path unchanged",
			method:         http.MethodGet,
			target:         "/healthz?ok=1",
			wantRequestURI: "/healthz?ok=1",
			wantPath:       "/healthz",
			wantQuery:      "ok=1",
			backendStatus:  http.StatusOK,
			backendBody:    "hub-ok",
		},
	}

	modes := []string{proxyModeIAP, proxyModePublic}
	for _, mode := range modes {
		t.Run("mode="+mode, func(t *testing.T) {
			for _, tc := range pathCases {
				t.Run(tc.name, func(t *testing.T) {
					var hits []backendHit
					backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						hits = append(hits, backendHit{
							Method:     r.Method,
							RequestURI: r.RequestURI,
							Path:       r.URL.Path,
							RawPath:    r.URL.RawPath,
							RawQuery:   r.URL.RawQuery,
							Host:       r.Host,
							Headers:    r.Header.Clone(),
						})
						w.Header().Set("X-Hub-Handled", "yes")
						w.WriteHeader(tc.backendStatus)
						_, _ = w.Write([]byte(tc.backendBody))
					}))
					defer backend.Close()
					backendURL, err := url.Parse(backend.URL)
					if err != nil {
						t.Fatal(err)
					}

					cfg := &proxyConfig{
						Mode:          mode,
						TargetURL:     backendURL,
						PublicHost:    "public.example.com",
						ContentHost:   "content.example-usercontent.com",
						TrustGFEXFF:   true,
						TrustGFEProto: true,
					}
					handler := newMuxWithConfig(cfg)

					req := httptest.NewRequest(tc.method, "http://hub.example.com"+tc.target, nil)
					req.Host = "hub.example.com"
					req.RemoteAddr = "10.128.0.9:50000"
					req.Header.Set("X-Goog-IAP-JWT-Assertion", "forged-iap-jwt")
					req.Header.Set("X-Goog-Authenticated-User-Email", "accounts.google.com:user@example.com")
					req.Header.Set("Authorization", "Bearer forged-token")
					req.Header.Set("Cookie", "scion_session=forged")
					req.Header.Set("X-Scion-Agent-Token", "forged-agent-token")
					req.Header.Set("X-Scion-Signature", "t=1700000000,v1=valid")
					req.Header.Set("X-Forwarded-Proto", "https")
					req.Header.Set("X-Forwarded-Host", "evil.example.com")
					req.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.42")
					req.Header.Set("Forwarded", "for=1.2.3.4;proto=https")

					rr := httptest.NewRecorder()
					handler.ServeHTTP(rr, req)

					if rr.Code != tc.backendStatus {
						t.Fatalf("status = %d (Location=%q), want %d", rr.Code, rr.Header().Get("Location"), tc.backendStatus)
					}
					if rr.Body.String() != tc.backendBody {
						t.Errorf("body = %q, want %q", rr.Body.String(), tc.backendBody)
					}
					if rr.Header().Get("X-Hub-Handled") != "yes" {
						t.Errorf("expected X-Hub-Handled=yes from backend, got %q", rr.Header().Get("X-Hub-Handled"))
					}
					if len(hits) != 1 {
						t.Fatalf("backend hit count = %d, want 1", len(hits))
					}

					hit := hits[0]
					if hit.Method != tc.method {
						t.Errorf("backend method = %q, want %q", hit.Method, tc.method)
					}
					if hit.RequestURI != tc.wantRequestURI {
						t.Errorf("backend RequestURI = %q, want %q", hit.RequestURI, tc.wantRequestURI)
					}
					if hit.Path != tc.wantPath {
						t.Errorf("backend URL.Path = %q, want %q", hit.Path, tc.wantPath)
					}
					if hit.RawPath != tc.wantRawPath {
						t.Errorf("backend URL.RawPath = %q, want %q", hit.RawPath, tc.wantRawPath)
					}
					if hit.RawQuery != tc.wantQuery {
						t.Errorf("backend URL.RawQuery = %q, want %q", hit.RawQuery, tc.wantQuery)
					}

					// Verify forwarding and auth/allowlist invariants still hold for every non-canonical path.
					if got := hit.Headers.Values("Forwarded"); len(got) != 0 {
						t.Errorf("Forwarded leaked: %q", got)
					}
					if got := hit.Headers.Values("X-Forwarded-Proto"); len(got) != 1 || got[0] != "https" {
						t.Errorf("X-Forwarded-Proto = %q, want [https]", got)
					}

					if mode == proxyModePublic {
						if hit.Host != "public.example.com" {
							t.Errorf("public mode backend Host = %q, want %q", hit.Host, "public.example.com")
						}
						if got := hit.Headers.Get("X-Forwarded-Host"); got != "public.example.com" {
							t.Errorf("public mode X-Forwarded-Host = %q, want %q", got, "public.example.com")
						}
						if got := hit.Headers.Values("X-Forwarded-For"); len(got) != 1 || got[0] != "198.51.100.42" {
							t.Errorf("public mode X-Forwarded-For = %q, want [198.51.100.42]", got)
						}
						for _, forbidden := range []string{
							"X-Goog-IAP-JWT-Assertion",
							"X-Goog-Authenticated-User-Email",
							"Authorization",
							"Cookie",
							"X-Scion-Agent-Token",
						} {
							if vals := hit.Headers.Values(forbidden); len(vals) != 0 {
								t.Errorf("public mode leaked forbidden header %q: %q", forbidden, vals)
							}
						}
						if got := hit.Headers.Get("X-Scion-Signature"); got != "t=1700000000,v1=valid" {
							t.Errorf("public mode dropped allowed header X-Scion-Signature: got %q", got)
						}
					} else {
						if hit.Host != backendURL.Host {
							t.Errorf("iap mode backend Host = %q, want %q", hit.Host, backendURL.Host)
						}
						if got := hit.Headers.Get("X-Forwarded-Host"); got != "hub.example.com" {
							t.Errorf("iap mode X-Forwarded-Host = %q, want %q", got, "hub.example.com")
						}
						if got := hit.Headers.Values("X-Forwarded-For"); len(got) != 1 || got[0] != "10.128.0.9" {
							t.Errorf("iap mode X-Forwarded-For = %q, want [10.128.0.9]", got)
						}
						if got := hit.Headers.Get("X-Goog-IAP-JWT-Assertion"); got != "forged-iap-jwt" {
							t.Errorf("iap mode X-Goog-IAP-JWT-Assertion = %q, want %q", got, "forged-iap-jwt")
						}
					}
				})
			}
		})
	}
}

func TestProxy_PublicContentHostPinningOnNonCanonicalPath(t *testing.T) {
	var gotRequestURI, gotHost, gotXFH string
	var gotAuth []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestURI = r.RequestURI
		gotHost = r.Host
		gotXFH = r.Header.Get("X-Forwarded-Host")
		gotAuth = r.Header.Values("Authorization")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	handler := newMuxWithConfig(&proxyConfig{
		Mode:        proxyModePublic,
		TargetURL:   backendURL,
		PublicHost:  "public.example.com",
		ContentHost: "content.example-usercontent.com",
		TrustGFEXFF: true,
	})

	req := httptest.NewRequest(http.MethodGet, "http://CONTENT.EXAMPLE-USERCONTENT.COM//artifacts/../secret?v=1", nil)
	req.Host = "CONTENT.EXAMPLE-USERCONTENT.COM"
	req.Header.Set("Authorization", "Bearer forged")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d (Location=%q), want 404", rr.Code, rr.Header().Get("Location"))
	}
	if gotRequestURI != "//artifacts/../secret?v=1" {
		t.Errorf("backend RequestURI = %q, want %q", gotRequestURI, "//artifacts/../secret?v=1")
	}
	if gotHost != "content.example-usercontent.com" {
		t.Errorf("backend Host = %q, want %q", gotHost, "content.example-usercontent.com")
	}
	if gotXFH != "content.example-usercontent.com" {
		t.Errorf("backend X-Forwarded-Host = %q, want %q", gotXFH, "content.example-usercontent.com")
	}
	if len(gotAuth) != 0 {
		t.Errorf("Authorization leaked: %q", gotAuth)
	}
}

func TestProxy_WireNonCanonicalPaths(t *testing.T) {
	var gotURI, gotHost string
	var gotAuth []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.RequestURI
		gotHost = r.Host
		gotAuth = r.Header.Values("Authorization")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("hub-wire-404"))
	}))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	proxySrv := httptest.NewServer(newMuxWithConfig(&proxyConfig{
		Mode:        proxyModePublic,
		TargetURL:   backendURL,
		PublicHost:  "public.example.com",
		TrustGFEXFF: true,
	}))
	defer proxySrv.Close()

	targets := []string{
		"//healthz?k=v",
		"/a//b?x=1",
		"/a/../healthz",
		"/api/v1/hooks/a%2Fb",
		"/%70roxy-healthz",
		"/proxy-health%7A",
	}

	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			gotURI, gotHost, gotAuth = "", "", nil

			conn, err := net.Dial("tcp", proxySrv.Listener.Addr().String())
			if err != nil {
				t.Fatalf("dial proxy: %v", err)
			}
			defer func() { _ = conn.Close() }()

			rawReq := fmt.Sprintf(
				"GET %s HTTP/1.1\r\nHost: hub.example.com\r\nAuthorization: Bearer secret\r\nConnection: close\r\n\r\n",
				target,
			)
			if _, err := io.WriteString(conn, rawReq); err != nil {
				t.Fatalf("write raw request: %v", err)
			}

			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)

			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("status = %d (Location=%q), want 404", resp.StatusCode, resp.Header.Get("Location"))
			}
			if string(body) != "hub-wire-404" {
				t.Errorf("body = %q, want %q", string(body), "hub-wire-404")
			}
			if gotURI != target {
				t.Errorf("backend RequestURI = %q, want %q", gotURI, target)
			}
			if gotHost != "public.example.com" {
				t.Errorf("backend Host = %q, want %q", gotHost, "public.example.com")
			}
			if len(gotAuth) != 0 {
				t.Errorf("Authorization leaked on wire: %q", gotAuth)
			}
		})
	}
}

func TestProxy_HonorsGFEForwardedProto(t *testing.T) {
	tests := []struct {
		name          string
		mode          string
		trustGFEProto bool
		tls           bool
		headers       map[string][]string
		wantProto     string
	}{
		{
			name:          "iap mode honors single GFE https",
			mode:          proxyModeIAP,
			trustGFEProto: true,
			headers:       map[string][]string{"X-Forwarded-Proto": {"https"}},
			wantProto:     "https",
		},
		{
			name:          "iap mode honors uppercase trimmed GFE HTTPS",
			mode:          proxyModeIAP,
			trustGFEProto: true,
			headers:       map[string][]string{"X-Forwarded-Proto": {" HTTPS "}},
			wantProto:     "https",
		},
		{
			name:          "iap mode honors single GFE http",
			mode:          proxyModeIAP,
			trustGFEProto: true,
			headers:       map[string][]string{"X-Forwarded-Proto": {"http"}},
			wantProto:     "http",
		},
		{
			name:          "iap mode rejects comma-separated X-Forwarded-Proto",
			mode:          proxyModeIAP,
			trustGFEProto: true,
			headers:       map[string][]string{"X-Forwarded-Proto": {"https, http"}},
			wantProto:     "http",
		},
		{
			name:          "iap mode rejects multiple X-Forwarded-Proto headers",
			mode:          proxyModeIAP,
			trustGFEProto: true,
			headers:       map[string][]string{"X-Forwarded-Proto": {"https", "https"}},
			wantProto:     "http",
		},
		{
			name:          "iap mode rejects non-http scheme",
			mode:          proxyModeIAP,
			trustGFEProto: true,
			headers:       map[string][]string{"X-Forwarded-Proto": {"javascript"}},
			wantProto:     "http",
		},
		{
			name:          "iap mode TLS connection cannot be downgraded to http",
			mode:          proxyModeIAP,
			trustGFEProto: true,
			tls:           true,
			headers:       map[string][]string{"X-Forwarded-Proto": {"http"}},
			wantProto:     "https",
		},
		{
			name:          "iap mode TRUST_GFE_PROTO=false ignores X-Forwarded-Proto",
			mode:          proxyModeIAP,
			trustGFEProto: false,
			headers:       map[string][]string{"X-Forwarded-Proto": {"https"}},
			wantProto:     "http",
		},
		{
			name:          "public mode honors single GFE https when TRUST_GFE_PROTO=true",
			mode:          proxyModePublic,
			trustGFEProto: true,
			headers:       map[string][]string{"X-Forwarded-Proto": {"https"}},
			wantProto:     "https",
		},
		{
			name:          "public mode rejects multiple X-Forwarded-Proto headers",
			mode:          proxyModePublic,
			trustGFEProto: true,
			headers:       map[string][]string{"X-Forwarded-Proto": {"https", "http"}},
			wantProto:     "http",
		},
		{
			name:          "Connection header cannot strip GFE X-Forwarded-Proto",
			mode:          proxyModeIAP,
			trustGFEProto: true,
			headers: map[string][]string{
				"X-Forwarded-Proto": {"https"},
				"Connection":        {"X-Forwarded-Proto, X-Forwarded-Host"},
			},
			wantProto: "https",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotProto, gotForwarded []string
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotProto = r.Header.Values("X-Forwarded-Proto")
				gotForwarded = r.Header.Values("Forwarded")
				w.WriteHeader(http.StatusOK)
			}))
			defer backend.Close()
			backendURL, err := url.Parse(backend.URL)
			if err != nil {
				t.Fatal(err)
			}

			cfg := &proxyConfig{
				Mode:          tc.mode,
				TargetURL:     backendURL,
				PublicHost:    "public.example.com",
				TrustGFEXFF:   true,
				TrustGFEProto: tc.trustGFEProto,
			}
			handler := newMuxWithConfig(cfg)

			req := httptest.NewRequest(http.MethodPost, "/api/v1/templates/t1/upload", nil)
			req.Host = "hub.example.com"
			req.RemoteAddr = "10.128.0.9:50000"
			req.TLS = nil
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			for k, vals := range tc.headers {
				for _, v := range vals {
					req.Header.Add(k, v)
				}
			}
			req.Header.Set("Forwarded", "for=198.51.100.7;proto=https")

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rr.Code)
			}
			if len(gotProto) != 1 || gotProto[0] != tc.wantProto {
				t.Errorf("backend X-Forwarded-Proto = %q, want [%q]", gotProto, tc.wantProto)
			}
			if len(gotForwarded) != 0 {
				t.Errorf("backend Forwarded = %q, want empty", gotForwarded)
			}
		})
	}
}

func TestProxy_DefaultNewMuxHonorsGFEProto(t *testing.T) {
	var gotProto, gotHost string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProto = r.Header.Get("X-Forwarded-Proto")
		gotHost = r.Header.Get("X-Forwarded-Host")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/templates/t1/upload", nil)
	req.Host = "hub.example.com"
	req.Header.Set("X-Forwarded-Proto", "https")

	rr := httptest.NewRecorder()
	newMux(backendURL).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if gotProto != "https" {
		t.Errorf("X-Forwarded-Proto = %q, want %q", gotProto, "https")
	}
	if gotHost != "hub.example.com" {
		t.Errorf("X-Forwarded-Host = %q, want %q", gotHost, "hub.example.com")
	}
}

func TestProxy_PreserveHostInIAPMode(t *testing.T) {
	var gotHost, gotXFH string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotXFH = r.Header.Get("X-Forwarded-Host")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &proxyConfig{
		Mode:          proxyModeIAP,
		TargetURL:     backendURL,
		TrustGFEProto: true,
		PreserveHost:  true,
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/templates/t1/upload", nil)
	req.Host = "hub.example.com"
	req.Header.Set("X-Forwarded-Proto", "https")

	rr := httptest.NewRecorder()
	newMuxWithConfig(cfg).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if gotHost != "hub.example.com" {
		t.Errorf("backend r.Host = %q, want %q", gotHost, "hub.example.com")
	}
	if gotXFH != "hub.example.com" {
		t.Errorf("backend X-Forwarded-Host = %q, want %q", gotXFH, "hub.example.com")
	}
}

func TestParseProxyConfig_TrustGFEProtoAndPreserveHost(t *testing.T) {
	tests := []struct {
		name              string
		env               map[string]string
		wantErr           bool
		wantTrustGFEProto bool
		wantPreserveHost  bool
	}{
		{
			name:              "iap defaults TrustGFEProto=true PreserveHost=false",
			env:               map[string]string{"TARGET_URL": "http://10.128.0.10:8080"},
			wantTrustGFEProto: true,
			wantPreserveHost:  false,
		},
		{
			name: "iap explicit TRUST_GFE_PROTO=false and PRESERVE_HOST=true",
			env: map[string]string{
				"TARGET_URL":      "http://10.128.0.10:8080",
				"TRUST_GFE_PROTO": "false",
				"PRESERVE_HOST":   "true",
			},
			wantTrustGFEProto: false,
			wantPreserveHost:  true,
		},
		{
			name: "public defaults TrustGFEProto=true",
			env: map[string]string{
				"PROXY_MODE":  "public",
				"TARGET_URL":  "http://10.128.0.10:8080",
				"PUBLIC_HOST": "public.example.com",
			},
			wantTrustGFEProto: true,
			wantPreserveHost:  false,
		},
		{
			name: "invalid TRUST_GFE_PROTO fails closed",
			env: map[string]string{
				"TARGET_URL":      "http://10.128.0.10:8080",
				"TRUST_GFE_PROTO": "maybe",
			},
			wantErr: true,
		},
		{
			name: "invalid PRESERVE_HOST fails closed",
			env: map[string]string{
				"TARGET_URL":    "http://10.128.0.10:8080",
				"PRESERVE_HOST": "maybe",
			},
			wantErr: true,
		},
		{
			name: "public mode rejects PRESERVE_HOST=true",
			env: map[string]string{
				"PROXY_MODE":    "public",
				"TARGET_URL":    "http://10.128.0.10:8080",
				"PUBLIC_HOST":   "public.example.com",
				"PRESERVE_HOST": "true",
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parseProxyConfig(mapGetenv(tc.env))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (cfg=%+v)", cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.TrustGFEProto != tc.wantTrustGFEProto {
				t.Errorf("TrustGFEProto = %v, want %v", cfg.TrustGFEProto, tc.wantTrustGFEProto)
			}
			if cfg.PreserveHost != tc.wantPreserveHost {
				t.Errorf("PreserveHost = %v, want %v", cfg.PreserveHost, tc.wantPreserveHost)
			}
		})
	}
}
