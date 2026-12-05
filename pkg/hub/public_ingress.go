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
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hostguard"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// publicIngressKey marks a request context as having entered through the
// public_ingress role of the Hub's shared host-role guard.
type publicIngressKey struct{}

// IsPublicIngressRequest reports whether ctx belongs to a request admitted
// through the public_ingress role. Auth middlewares check this as a Layer 4
// hard-stop and refuse to execute any user, session, token, or broker
// authentication when true.
func IsPublicIngressRequest(ctx context.Context) bool {
	v, _ := ctx.Value(publicIngressKey{}).(bool)
	return v
}

func withPublicIngressContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicIngressKey{}, true)
}

// publicIngressURLInEffect returns the validated, normalized
// server.hub.public_ingress.url when the hub.public_ingress experiment is
// active and the origin does not conflict with the Hub's public or agent
// endpoint host; otherwise it returns "".
func publicIngressURLInEffect(cfg ServerConfig, public string, experimentOn bool) string {
	rawURL := cfg.PublicIngress.URL
	if rawURL == "" || !experimentOn {
		return ""
	}
	normalized, err := config.ValidatePublicIngressURL(rawURL)
	if err != nil {
		return ""
	}
	if config.ContentURLSameHost(normalized, public) || config.ContentURLSameHost(normalized, cfg.AgentEndpoint) {
		return ""
	}
	if _, ok := hostguard.ParseOrigin(normalized); !ok {
		return ""
	}
	return normalized
}

// publicIngressRole returns the hostguard.Role for server.hub.public_ingress
// when the hub.public_ingress experiment is enabled and a valid, non-conflicting
// public_ingress.url is configured.
func (s *Server) publicIngressRole(public string) (hostguard.Role, bool) {
	normalized := publicIngressURLInEffect(s.config, public, s.experimentEnabled(experiments.HubPublicIngress))
	if normalized == "" {
		return hostguard.Role{}, false
	}
	host, ok := hostguard.ParseOrigin(normalized)
	if !ok {
		return hostguard.Role{}, false
	}
	disabled := make(map[string]bool, len(s.config.PublicIngress.DisabledCategories))
	for _, cat := range s.config.PublicIngress.DisabledCategories {
		disabled[cat] = true
	}
	return hostguard.Role{
		Name: "public_ingress",
		Host: host,
		Match: func(r *http.Request) (any, bool) {
			rt, ok := matchPublicIngressRoute(r, disabled)
			if !ok {
				return nil, false
			}
			return rt, true
		},
		StripHeaders: s.stripPublicIngressHeaders,
		WrapWriter: func(w http.ResponseWriter) http.ResponseWriter {
			return &publicIngressWriter{ResponseWriter: w}
		},
		MarkContext: withPublicIngressContext,
		Refuse:      s.writePublicIngressDenied,
	}, true
}

// WarnPublicIngressNotInEffect logs a startup warning when
// server.hub.public_ingress.url is configured while the hub.public_ingress
// experiment is disabled.
func (s *Server) WarnPublicIngressNotInEffect() {
	if s.config.PublicIngress.URL == "" {
		return
	}
	if !s.experimentEnabled(experiments.HubPublicIngress) {
		slog.Warn(config.HubPublicIngressURLKey+" is configured but the "+experiments.HubPublicIngress+" experiment is disabled; public ingress role is NOT active",
			"experiment", experiments.HubPublicIngress)
	}
}

// isAllowedWebhookScionHeader reports whether header name is one of the four
// webhook signature/metadata headers permitted on routes with
// AllowWebhookScionHeaders: true.
func isAllowedWebhookScionHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "X-Scion-Signature", "X-Scion-Delivery", "X-Scion-Event", "X-Scion-Subject":
		return true
	default:
		return false
	}
}

// stripPublicIngressHeaders removes all identity and credential headers from a
// public-ingress request after hostguard.Guard has removed Cookie and
// Authorization:
//   - all front-proxy identity headers (including Cf-Access-*) and the
//     configured ProxyAuthenticator's AssertionHeaders();
//   - all X-Forwarded-User-* headers;
//   - all X-Scion-* headers except X-Scion-{Signature,Delivery,Event,Subject}
//     only when the matched route sets AllowWebhookScionHeaders: true.
func (s *Server) stripPublicIngressHeaders(h http.Header, matched any) {
	allowWebhookScion := false
	if rt, ok := matched.(publicIngressRoute); ok {
		allowWebhookScion = rt.AllowWebhookScionHeaders
	}
	for name := range h {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-forwarded-user-") {
			delete(h, name)
			continue
		}
		if strings.HasPrefix(lower, "x-scion-") {
			if allowWebhookScion && isAllowedWebhookScionHeader(name) {
				continue
			}
			delete(h, name)
		}
	}
	s.stripFrontProxyIdentityHeaders(h)
}

// publicIngressWriter enforces X-Content-Type-Options: nosniff and
// Referrer-Policy: no-referrer on every public-ingress response without
// overriding Cache-Control or Access-Control-Allow-Origin (so OIDC discovery
// stays cacheable and webhooks do not receive wildcard CORS).
type publicIngressWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *publicIngressWriter) setHeaders() {
	if w.wrote {
		return
	}
	w.wrote = true
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func (w *publicIngressWriter) WriteHeader(code int) {
	w.setHeaders()
	w.ResponseWriter.WriteHeader(code)
}

func (w *publicIngressWriter) Write(b []byte) (int, error) {
	w.setHeaders()
	return w.ResponseWriter.Write(b)
}

// Flush passes a flush through when the wrapped writer supports it.
func (w *publicIngressWriter) Flush() {
	w.setHeaders()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap gives http.ResponseController the wrapped writer.
func (w *publicIngressWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

const (
	publicIngressDeniedCSP        = "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
	publicIngressMaxClickPathSize = 512
)

var publicIngressDeniedTmpl = template.Must(template.New("public_ingress_denied").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Not Found</title>
<style>
body { font-family: system-ui, -apple-system, sans-serif; max-width: 36rem; margin: 4rem auto; padding: 0 1.25rem; color: #1f2937; line-height: 1.5; }
h1 { font-size: 1.25rem; margin-bottom: 0.75rem; }
a { color: #1d4ed8; word-break: break-all; }
</style>
</head>
<body>
<h1>Not Found</h1>
<p>This hostname only serves public webhook, OIDC discovery, and health check endpoints.</p>
{{- if .HubLink}}
<p>Continue to the Hub at <a href="{{.HubLink}}" rel="noopener noreferrer">{{.HubLink}}</a>.</p>
{{- end}}
</body>
</html>
`))

type publicIngressDeniedData struct {
	HubLink string
}

// writePublicIngressDenied implements Option 4D (design note §2.4):
//   - Always responds 404 Not Found with X-Content-Type-Options: nosniff,
//     Referrer-Policy: no-referrer, and Cache-Control: no-store, and logs the
//     denied path via logging.RequestPath.
//   - Browser GET/HEAD requests preferring text/html receive a static HTML
//     click-through page linking to public_url + lightly sanitized path (or
//     without a link if public_url is unset/invalid). Never sets Location,
//     meta refresh, or script.
//   - All other requests receive 404 JSON {"error":"not_found"}.
func (s *Server) writePublicIngressDenied(w http.ResponseWriter, r *http.Request) {
	slog.Info("Public ingress: request refused (route not in public allowlist)",
		slog.String("method", r.Method),
		slog.String("path", logging.RequestPath(r)),
		slog.String("remote_addr", r.RemoteAddr),
	)

	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Del("Location")

	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && acceptPrefersHTML(r.Header.Get("Accept")) {
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", publicIngressDeniedCSP)
		link := buildPublicIngressClickThroughLink(hubEndpointsFromConfig(s.config).Public, r.URL.Path)
		var buf bytes.Buffer
		if err := publicIngressDeniedTmpl.Execute(&buf, publicIngressDeniedData{HubLink: link}); err != nil {
			slog.Error("Public ingress: failed to render denied page", "error", err)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = w.Write(buf.Bytes())
		}
		return
	}

	h.Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(`{"error":"not_found"}` + "\n"))
	}
}

// buildPublicIngressClickThroughLink constructs the Option 4D click-through
// link using fixed origin from publicURL (Rule 1), path-only dropping query
// and fragment (Rule 2), lightly sanitized path (Rule 3), and omitting the
// link when publicURL is unset or not a valid https:// or loopback http://
// origin (Rule 5).
func buildPublicIngressClickThroughLink(publicURL, reqPath string) string {
	pub, ok := parseValidPublicHubOrigin(publicURL)
	if !ok {
		return ""
	}
	sanitized := sanitizePublicIngressClickThroughPath(reqPath)
	return (&url.URL{
		Scheme: pub.Scheme,
		Host:   pub.Host,
		Path:   sanitized,
	}).String()
}

// parseValidPublicHubOrigin validates that raw is an https:// origin (or
// http:// for loopback only) with a non-empty host and no userinfo.
func parseValidPublicHubOrigin(raw string) (*url.URL, bool) {
	if raw == "" {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" || u.User != nil {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return nil, false
	}
	switch scheme {
	case "https":
	case "http":
		if !config.IsLoopbackHost(host) {
			return nil, false
		}
	default:
		return nil, false
	}
	return &url.URL{Scheme: scheme, Host: u.Host}, true
}

// sanitizePublicIngressClickThroughPath applies Option 4D Rule 3:
// accepts rawPath only if it starts with '/', is at most 512 bytes, is valid
// UTF-8, contains no control characters (< 0x20 or 0x7f) and no backslash,
// and has no '.' or '..' segments. Collapses leading repeated slashes to one.
// Otherwise returns "/".
func sanitizePublicIngressClickThroughPath(rawPath string) string {
	if !strings.HasPrefix(rawPath, "/") || len(rawPath) > publicIngressMaxClickPathSize || !utf8.ValidString(rawPath) {
		return "/"
	}
	for i := 0; i < len(rawPath); i++ {
		b := rawPath[i]
		if b < 0x20 || b == 0x7f || b == '\\' {
			return "/"
		}
	}
	p := rawPath
	for strings.HasPrefix(p, "//") {
		p = p[1:]
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return "/"
		}
	}
	return p
}

// acceptPrefersHTML reports whether an HTTP Accept header explicitly includes
// text/html with a positive quality value that is at least as high as any
// explicit application/json quality value.
func acceptPrefersHTML(accept string) bool {
	if accept == "" {
		return false
	}
	htmlQ := -1.0
	jsonQ := -1.0
	for _, part := range strings.Split(accept, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		media, params, _ := strings.Cut(part, ";")
		media = strings.ToLower(strings.TrimSpace(media))
		if media != "text/html" && media != "application/json" {
			continue
		}
		q := 1.0
		for _, p := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
				continue
			}
			if parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && parsed >= 0 && parsed <= 1 {
				q = parsed
			}
		}
		if media == "text/html" && q > htmlQ {
			htmlQ = q
		}
		if media == "application/json" && q > jsonQ {
			jsonQ = q
		}
	}
	return htmlQ > 0 && htmlQ >= jsonQ
}
