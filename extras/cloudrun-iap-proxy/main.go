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
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

const (
	proxyModeIAP    = "iap"
	proxyModePublic = "public"
)

type proxyConfig struct {
	Mode          string
	TargetURL     *url.URL
	Port          string
	PublicHost    string
	ContentHost   string
	TrustGFEXFF   bool
	TrustGFEProto bool
	PreserveHost  bool
}

// validateHost validates that raw is a plain host or host:port with no scheme,
// path, query, fragment, userinfo, whitespace, or control characters.
func validateHost(raw string) error {
	if raw == "" {
		return fmt.Errorf("host must not be empty")
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			return fmt.Errorf("host %q contains whitespace or control characters", raw)
		}
	}
	if strings.ContainsAny(raw, "/?#@\\") {
		return fmt.Errorf("host %q must be host or host:port without scheme, path, query, fragment, or userinfo", raw)
	}
	if strings.HasSuffix(raw, ":") {
		return fmt.Errorf("host %q has empty port", raw)
	}
	u, err := url.Parse("http://" + raw)
	if err != nil {
		return fmt.Errorf("invalid host %q: %w", raw, err)
	}
	if u.Host != raw || u.Hostname() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("host %q must be a valid host or host:port", raw)
	}
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != portStr {
			return fmt.Errorf("host %q has invalid port %q", raw, portStr)
		}
	} else if !strings.HasPrefix(raw, "[") && strings.Contains(raw, ":") {
		return fmt.Errorf("host %q has invalid port", raw)
	}
	return nil
}

// parseProxyConfig reads and validates proxy configuration from getenv.
// Startup fails closed on unknown PROXY_MODE, missing/invalid PUBLIC_HOST in
// public mode, invalid CONTENT_HOST, CONTENT_HOST == PUBLIC_HOST, or invalid
// TRUST_GFE_XFF.
func parseProxyConfig(getenv func(string) string) (*proxyConfig, error) {
	mode := getenv("PROXY_MODE")
	if mode == "" {
		mode = proxyModeIAP
	}
	if mode != proxyModeIAP && mode != proxyModePublic {
		return nil, fmt.Errorf("unsupported PROXY_MODE %q (expected %q or %q)", mode, proxyModeIAP, proxyModePublic)
	}

	targetURL, err := parseTargetURL(getenv("TARGET_URL"))
	if err != nil {
		return nil, err
	}

	port := getenv("PORT")
	if port == "" {
		port = "8080"
	}

	trustGFEProto := true
	if trustGFEProtoStr := getenv("TRUST_GFE_PROTO"); trustGFEProtoStr != "" {
		v, err := strconv.ParseBool(trustGFEProtoStr)
		if err != nil {
			return nil, fmt.Errorf("invalid TRUST_GFE_PROTO %q: %w", trustGFEProtoStr, err)
		}
		trustGFEProto = v
	}

	preserveHost := false
	if preserveHostStr := getenv("PRESERVE_HOST"); preserveHostStr != "" {
		v, err := strconv.ParseBool(preserveHostStr)
		if err != nil {
			return nil, fmt.Errorf("invalid PRESERVE_HOST %q: %w", preserveHostStr, err)
		}
		preserveHost = v
	}
	if mode == proxyModePublic && preserveHost {
		return nil, fmt.Errorf("PRESERVE_HOST=true is not permitted when PROXY_MODE=public (Host is pinned to PUBLIC_HOST)")
	}

	cfg := &proxyConfig{
		Mode:          mode,
		TargetURL:     targetURL,
		Port:          port,
		TrustGFEProto: trustGFEProto,
		PreserveHost:  preserveHost,
	}

	if mode == proxyModePublic {
		publicHost := getenv("PUBLIC_HOST")
		if publicHost == "" {
			return nil, fmt.Errorf("PUBLIC_HOST is required when PROXY_MODE=public")
		}
		if err := validateHost(publicHost); err != nil {
			return nil, fmt.Errorf("invalid PUBLIC_HOST: %w", err)
		}
		cfg.PublicHost = publicHost

		contentHost := getenv("CONTENT_HOST")
		if contentHost != "" {
			if err := validateHost(contentHost); err != nil {
				return nil, fmt.Errorf("invalid CONTENT_HOST: %w", err)
			}
			if strings.EqualFold(contentHost, publicHost) {
				return nil, fmt.Errorf("CONTENT_HOST %q must not equal PUBLIC_HOST %q", contentHost, publicHost)
			}
			cfg.ContentHost = contentHost
		}

		trustGFEXFFStr := getenv("TRUST_GFE_XFF")
		if trustGFEXFFStr == "" {
			cfg.TrustGFEXFF = true
		} else {
			v, err := strconv.ParseBool(trustGFEXFFStr)
			if err != nil {
				return nil, fmt.Errorf("invalid TRUST_GFE_XFF %q: %w", trustGFEXFFStr, err)
			}
			cfg.TrustGFEXFF = v
		}
	}

	return cfg, nil
}

// shouldStripPublicHeader reports whether header name k must be stripped in
// PROXY_MODE=public. Comparison is case-insensitive so both canonical and
// non-canonical header map keys are removed.
func shouldStripPublicHeader(k string) bool {
	lower := strings.ToLower(k)
	switch lower {
	case "x-goog-iap-jwt-assertion",
		"x-goog-authenticated-user-email",
		"x-goog-authenticated-user-id",
		"x-auth-proxy-jwt",
		"cf-access-jwt-assertion",
		"cf-access-authenticated-user-email",
		"cookie",
		"authorization",
		"proxy-authorization",
		"x-serverless-authorization":
		return true
	}
	if strings.HasPrefix(lower, "x-forwarded-user-") {
		return true
	}
	if strings.HasPrefix(lower, "x-scion-") {
		switch lower {
		case "x-scion-signature",
			"x-scion-delivery",
			"x-scion-event",
			"x-scion-subject":
			return false
		default:
			return true
		}
	}
	return false
}

// stripPublicHeaders removes all identity and credential headers from h using
// case-insensitive map-key deletion.
func stripPublicHeaders(h http.Header) {
	for k := range h {
		if shouldStripPublicHeader(k) {
			delete(h, k)
		}
	}
}

// gfeClientIP extracts the rightmost valid IP literal (without an IPv6 zone
// ID) from X-Forwarded-For, which Google Front End (GFE) appends for the
// connecting client. Returns "" if no valid IP is present.
func gfeClientIP(in *http.Request) string {
	vals := in.Header.Values("X-Forwarded-For")
	for i := len(vals) - 1; i >= 0; i-- {
		parts := strings.Split(vals[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			candidate := strings.TrimSpace(parts[j])
			if candidate == "" {
				continue
			}
			if addr, err := netip.ParseAddr(candidate); err == nil && addr.Zone() == "" {
				return addr.String()
			}
			return ""
		}
	}
	return ""
}

// pinnedHostFor returns CONTENT_HOST when configured and matched by in.Host
// (case-insensitive, matching exact port if specified), otherwise PUBLIC_HOST.
func pinnedHostFor(inHost string, cfg *proxyConfig) string {
	if cfg.ContentHost != "" && strings.EqualFold(inHost, cfg.ContentHost) {
		return cfg.ContentHost
	}
	return cfg.PublicHost
}

// setPublicForwardingHeaders sets forwarding headers for PROXY_MODE=public.
// It unconditionally strips Forwarded and existing X-Forwarded-* headers, pins
// X-Forwarded-Host to pinnedHost, sets X-Forwarded-Proto via forwardedProtoFor
// (honoring a single valid GFE X-Forwarded-Proto when cfg.TrustGFEProto is
// true, which is the default, or reflecting only this proxy's TLS connection
// when false), and propagates GFE's client IP in X-Forwarded-For when
// cfg.TrustGFEXFF is true (or immediate peer IP when false).
func setPublicForwardingHeaders(out, in *http.Request, pinnedHost string, cfg *proxyConfig) {
	for k := range out.Header {
		switch strings.ToLower(k) {
		case "forwarded", "x-forwarded-proto", "x-forwarded-for", "x-forwarded-host":
			delete(out.Header, k)
		}
	}
	out.Header.Set("X-Forwarded-Proto", forwardedProtoFor(in, cfg.TrustGFEProto))
	out.Header.Set("X-Forwarded-Host", pinnedHost)

	var clientIP string
	if cfg.TrustGFEXFF {
		clientIP = gfeClientIP(in)
	}
	if clientIP == "" {
		if peer, _, err := net.SplitHostPort(in.RemoteAddr); err == nil && peer != "" {
			clientIP = peer
		}
	}
	if clientIP != "" {
		out.Header.Set("X-Forwarded-For", clientIP)
	}
}

// forwardedProtoFor returns the external scheme reported in X-Forwarded-Proto.
// When the proxy terminated TLS itself (req.TLS != nil), it always reports
// "https" and cannot be downgraded by an incoming header. Otherwise, when
// trustGFEProto is true (the default on Cloud Run, where Google Front End
// terminates TLS and overwrites X-Forwarded-Proto), a single incoming
// X-Forwarded-Proto header whose value is strictly "http" or "https" (no
// commas or multiple header lines) is honored. Any other value, or any
// request when trustGFEProto is false, falls back to "http".
func forwardedProtoFor(req *http.Request, trustGFEProto bool) string {
	if req.TLS != nil {
		return "https"
	}
	if trustGFEProto {
		vals := req.Header.Values("X-Forwarded-Proto")
		if len(vals) == 1 {
			switch p := strings.ToLower(strings.TrimSpace(vals[0])); p {
			case "http", "https":
				return p
			}
		}
	}
	return "http"
}

// setForwardingHeaders makes the proxy a clean trust boundary on out, the
// outbound request, from in, the request the proxy received. Every forwarding
// header on out is removed before setting canonical values:
//   - Forwarded, X-Forwarded-Proto, X-Forwarded-For and X-Forwarded-Host are
//     removed from out (case-insensitively), whatever their number or form.
//   - X-Forwarded-Proto is set to forwardedProtoFor(in, trustGFEProto).
//   - X-Forwarded-Host is set to in.Host, the host this request arrived with.
//   - X-Forwarded-For is set to the immediate peer's address alone.
//
// It runs in ReverseProxy.Rewrite, which runs after the hop-by-hop headers
// (including those a client names in Connection) are removed from out, so a
// client cannot strip the values set here.
func setForwardingHeaders(out, in *http.Request, trustGFEProto bool) {
	for k := range out.Header {
		switch strings.ToLower(k) {
		case "forwarded", "x-forwarded-proto", "x-forwarded-for", "x-forwarded-host":
			delete(out.Header, k)
		}
	}
	out.Header.Set("X-Forwarded-Proto", forwardedProtoFor(in, trustGFEProto))
	if in.Host != "" {
		out.Header.Set("X-Forwarded-Host", in.Host)
	}
	if peer, _, err := net.SplitHostPort(in.RemoteAddr); err == nil && peer != "" {
		out.Header.Set("X-Forwarded-For", peer)
	}
}

// newProxy creates an IAP-mode ReverseProxy configured by cfg, preserving and
// logging Google Identity-Aware Proxy (IAP) headers and setting clean
// forwarding headers.
func newProxy(cfg *proxyConfig) *httputil.ReverseProxy {
	targetURL := cfg.TargetURL
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme = targetURL.Scheme
			out.URL.Host = targetURL.Host
			if cfg.PreserveHost && pr.In.Host != "" {
				out.Host = pr.In.Host
			} else {
				out.Host = targetURL.Host
			}
			setForwardingHeaders(out, pr.In, cfg.TrustGFEProto)

			// IAP headers pass through unchanged (Rewrite keeps every
			// non-hop-by-hop header); log whether they are present.
			iapJWT := out.Header.Get("X-Goog-IAP-JWT-Assertion")
			iapEmail := out.Header.Get("X-Goog-Authenticated-User-Email")
			if iapJWT != "" || iapEmail != "" {
				log.Printf("[Proxy] %s %s | IAP Auth Header Present | Email: %q | JWT Len: %d", out.Method, out.URL.Path, iapEmail, len(iapJWT))
			} else {
				log.Printf("[Proxy] %s %s | No IAP Auth Header Present", out.Method, out.URL.Path)
			}
		},
		FlushInterval: 100 * time.Millisecond,
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			log.Printf("[Proxy Error] %s %s: %v", req.Method, req.URL.Path, err)
			http.Error(w, "Bad Gateway (Proxy Failure)", http.StatusBadGateway)
		},
	}
}

// newPublicProxy creates a ReverseProxy for PROXY_MODE=public that pins
// out.Host to PUBLIC_HOST (or CONTENT_HOST when matched), strips identity and
// credential headers, and sets clean forwarding headers without duplicating
// any Hub route allowlist.
func newPublicProxy(cfg *proxyConfig) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme = cfg.TargetURL.Scheme
			out.URL.Host = cfg.TargetURL.Host
			pinnedHost := pinnedHostFor(pr.In.Host, cfg)
			out.Host = pinnedHost
			setPublicForwardingHeaders(out, pr.In, pinnedHost, cfg)
			stripPublicHeaders(out.Header)

			// Never log sensitive header values or query strings.
			log.Printf("[Public Proxy] %s %s -> host=%s", out.Method, out.URL.Path, pinnedHost)
		},
		FlushInterval: 100 * time.Millisecond,
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			log.Printf("[Public Proxy Error] %s %s: %v", req.Method, req.URL.Path, err)
			http.Error(w, "Bad Gateway (Proxy Failure)", http.StatusBadGateway)
		},
	}
}

// newMux returns an http.Handler configured with the health check probe and
// IAP reverse proxy. It does not use http.ServeMux so non-canonical paths are
// forwarded to the backend unchanged instead of being answered with redirects.
func newMux(targetURL *url.URL) http.Handler {
	return newMuxWithConfig(&proxyConfig{
		Mode:          proxyModeIAP,
		TargetURL:     targetURL,
		TrustGFEProto: true,
	})
}

// newMuxWithConfig returns an http.Handler configured for cfg.Mode without
// http.ServeMux path cleaning.
func newMuxWithConfig(cfg *proxyConfig) http.Handler {
	var proxy *httputil.ReverseProxy
	if cfg.Mode == proxyModePublic {
		proxy = newPublicProxy(cfg)
	} else {
		proxy = newProxy(cfg)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cloud Run health check probe (exact canonical path only; non-canonical
		// variants such as //proxy-healthz or /proxy-healthz/.. pass through).
		if r.URL.Path == "/proxy-healthz" && r.URL.RawPath == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok","service":"cloudrun-iap-proxy"}`))
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// newHTTPServer builds the http.Server with mode-appropriate timeouts.
// In IAP mode, ReadTimeout and WriteTimeout are set to 60 minutes to align with
// Cloud Run's 3600s request timeout ceiling for long-lived WebSocket and SSE
// connections.
func newHTTPServer(addr string, handler http.Handler, cfg *proxyConfig) *http.Server {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Minute,
		WriteTimeout:      60 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
	if cfg.Mode == proxyModePublic {
		srv.ReadHeaderTimeout = 10 * time.Second
		srv.ReadTimeout = 30 * time.Second
		srv.WriteTimeout = 60 * time.Second
	}
	return srv
}

// parseTargetURL validates and parses the TARGET_URL string.
func parseTargetURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("TARGET_URL is required (e.g. http://10.128.0.10:8080)")
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid TARGET_URL %q: %w", raw, err)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("TARGET_URL %q must specify a host", raw)
	}
	return u, nil
}

func main() {
	cfg, err := parseProxyConfig(os.Getenv)
	if err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	if cfg.Mode == proxyModePublic {
		log.Printf("Starting Cloud Run Public Reverse Proxy (PROXY_MODE=public)...")
		log.Printf("  Listening on port: %s", cfg.Port)
		log.Printf("  Proxying to:       %s", cfg.TargetURL.String())
		log.Printf("  Pinned PublicHost: %s", cfg.PublicHost)
		if cfg.ContentHost != "" {
			log.Printf("  ContentHost:       %s", cfg.ContentHost)
		}
		log.Printf("  TRUST_GFE_XFF:     %v", cfg.TrustGFEXFF)
		log.Printf("  TRUST_GFE_PROTO:   %v", cfg.TrustGFEProto)
	} else {
		log.Printf("Starting Cloud Run IAP Reverse Proxy...")
		log.Printf("  Listening on port: %s", cfg.Port)
		log.Printf("  Proxying to:       %s", cfg.TargetURL.String())
		log.Printf("  TRUST_GFE_PROTO:   %v", cfg.TrustGFEProto)
		log.Printf("  PRESERVE_HOST:     %v", cfg.PreserveHost)
	}

	mux := newMuxWithConfig(cfg)

	// Wrap handler with h2c for HTTP/2 cleartext support on Cloud Run
	h2s := &http2.Server{}
	h2cHandler := h2c.NewHandler(mux, h2s)

	server := newHTTPServer(":"+cfg.Port, h2cHandler, cfg)

	log.Printf("Proxy server active with H2C support on :%s", cfg.Port)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Server stopped: %v", err)
	}
}
