package hub

import (
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// proxyModeWriteGuard applies two request checks to state-changing /api/v1
// requests when the hub runs behind an authenticating front proxy
// (AuthMode == "proxy"). It runs before authentication and is a no-op in every
// other auth mode.
//
// First check (every POST, PUT, PATCH and DELETE under /api/v1): the request's
// Sec-Fetch-Site and Origin headers are compared with the request's Host (see
// requestIsCrossSite). A request that does not match gets 403.
//
// Second check (a POST, PUT, or PATCH from a browser with a non-empty body):
// the body must use a content type the route accepts: application/json;
// multipart/form-data on a POST upload route (see isMultipartUploadRoute);
// application/octet-stream on a PUT chunked upload or artifact version-file
// route (see isOctetStreamPutRoute); or a browser policy report type on the
// POST policy report route (see isPolicyReportRoute). Other requests, including
// ones with an absent or unparseable content type, get 415. DELETE is left to
// the first check.
//
// Page view requests (/api/v1/portview/, as isPortViewRequest accepts them) are
// not checked: the route authorizes by capability and serves an agent app's own
// page requests. Any other path, including one that only decodes to that
// prefix, is checked.
func (s *Server) proxyModeWriteGuard(next http.Handler) http.Handler {
	return proxyModeWriteGuardMiddleware(s.authConfig.AuthMode, func(r *http.Request) bool {
		return isStateChangingAPIRequest(r) && !isPortViewRequest(r)
	}, next)
}

// proxyModeWriteGuard applies the same proxy-mode request checks to
// state-changing sign-in and sign-out endpoints served directly by WebServer
// (/auth/* except /auth/test-identity/redeem, plus /api/v1/auth/test-login).
// It runs before authentication and is a no-op outside proxy auth mode.
func (ws *WebServer) proxyModeWriteGuard(next http.Handler) http.Handler {
	return proxyModeWriteGuardMiddleware(ws.config.AuthMode, isStateChangingWebAuthRequest, next)
}

func proxyModeWriteGuardMiddleware(authMode string, match func(*http.Request) bool, next http.Handler) http.Handler {
	if authMode != proxyAuthMode {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !match(r) {
			next.ServeHTTP(w, r)
			return
		}
		// First check: where the request comes from.
		if requestIsCrossSite(r) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"this request is not accepted on this endpoint", nil)
			return
		}
		// Second check: the body content type (browser POST/PUT/PATCH).
		if (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) && requestHasOriginSignal(r) && !acceptableWriteBody(r) {
			writeError(w, http.StatusUnsupportedMediaType, errCodeUnsupportedMediaType,
				"this endpoint requires an application/json request body", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// proxyAuthMode is the AuthMode value for a hub behind an authenticating proxy.
const proxyAuthMode = "proxy"

// errCodeUnsupportedMediaType is the API error code for a refused body content
// type (HTTP 415).
const errCodeUnsupportedMediaType = "unsupported_media_type"

// multipartUploadRoutes are the state-changing /api/v1 routes that receive a
// multipart/form-data body (file and list uploads from the hub's web UI or from
// agents). In proxy auth mode only these accept multipart from a browser; other
// routes take application/json. Each entry is a slash-separated segment pattern
// where "*" matches exactly one path segment (a resource ID or name); a request
// path matches only when its segment count and every literal segment are equal,
// so a pattern never matches a sibling or deeper route. Keep it in sync with the
// router.
var multipartUploadRoutes = []string{
	"/api/v1/admin/allow-list/import",        // allow-list CSV import
	"/api/v1/admin/branding/normalize-asset", // branding image upload normalisation
	"/api/v1/admin/users/invite/bulk",        // bulk/batch invite CSV import
	"/api/v1/chat/attachments",               // message attachment upload (user and agent)
	"/api/v1/templates/*/files",              // template file upload
	"/api/v1/harness-configs/*/files",        // harness-config file upload
	"/api/v1/skills/*/versions",              // skill version publish (multipart)
	"/api/v1/projects/*/workspace/files",     // project workspace file upload
	"/api/v1/projects/*/shared-dirs/*/files", // shared-dir file upload
}

// largeUploadChunkRoutes are the PUT /api/v1 routes that receive raw
// application/octet-stream chunk bodies for resumable large uploads
// (ptone/scion#8654 §3.9). Each "*" matches exactly one non-empty path
// segment. Keep in sync with the router as P2 (chat) and P3 (shared-dir) land.
var largeUploadChunkRoutes = []string{
	"/api/v1/chat/attachments/uploads/*",
	"/api/v1/projects/*/workspace/uploads/*",
	"/api/v1/projects/*/shared-dirs/*/uploads/*",
}

// isLargeUploadChunkRoute reports whether path matches one of the chunked
// upload PUT patterns (see largeUploadChunkRoutes).
func isLargeUploadChunkRoute(path string) bool {
	segs := strings.Split(strings.TrimRight(path, "/"), "/")
	for _, pattern := range largeUploadChunkRoutes {
		if segmentsMatch(strings.Split(pattern, "/"), segs) {
			return true
		}
	}
	return false
}

// isArtifactVersionFileRoute reports whether p matches
// /api/v1/artifacts/{id}/versions/{seq}/files/{path...} where id, seq, and at
// least one file path segment (any depth) are non-empty. Browser artifact
// publishing (web/src/client/artifacts.ts publishFiles) uploads version files
// via PUT with Content-Type: application/octet-stream.
func isArtifactVersionFileRoute(p string) bool {
	segs := strings.Split(strings.TrimRight(p, "/"), "/")
	// ["", "api", "v1", "artifacts", id, "versions", seq, "files", file...]
	if len(segs) < 9 {
		return false
	}
	if segs[0] != "" || segs[1] != "api" || segs[2] != "v1" || segs[3] != "artifacts" ||
		segs[4] == "" || segs[5] != "versions" || segs[6] == "" || segs[7] != "files" {
		return false
	}
	for _, s := range segs[8:] {
		if s == "" {
			return false
		}
	}
	return true
}

// isOctetStreamPutRoute reports whether p is an /api/v1 PUT route that
// legitimately accepts an application/octet-stream body from a browser.
func isOctetStreamPutRoute(p string) bool {
	return isLargeUploadChunkRoute(p) || isArtifactVersionFileRoute(p)
}

// isMultipartUploadRoute reports whether path matches one of the upload-route
// patterns (see multipartUploadRoutes): equal segment count, literal segments
// equal, "*" matching any single non-empty segment.
func isMultipartUploadRoute(path string) bool {
	segs := strings.Split(strings.TrimRight(path, "/"), "/")
	for _, pattern := range multipartUploadRoutes {
		if segmentsMatch(strings.Split(pattern, "/"), segs) {
			return true
		}
	}
	return false
}

// segmentsMatch reports whether path segments match the pattern segments, with
// "*" in the pattern matching exactly one non-empty segment.
func segmentsMatch(pattern, segs []string) bool {
	if len(pattern) != len(segs) {
		return false
	}
	for i, p := range pattern {
		if p == "*" {
			if segs[i] == "" {
				return false
			}
			continue
		}
		if p != segs[i] {
			return false
		}
	}
	return true
}

// isStateChangingMethod reports whether method is one of the state-changing
// HTTP methods checked by proxyModeWriteGuard.
func isStateChangingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// isStateChangingAPIRequest reports whether r targets an /api/v1 route with a
// state-changing method. Both the raw and cleaned paths are checked so
// percent-encoded dot segments that ServeMux still routes under /api/v1/ cannot
// climb out of the prefix via path.Clean.
func isStateChangingAPIRequest(r *http.Request) bool {
	if !isStateChangingMethod(r.Method) {
		return false
	}
	p := r.URL.Path
	return strings.HasPrefix(p, "/api/v1/") || strings.HasPrefix(path.Clean(p), "/api/v1/")
}

// isStateChangingWebAuthRequest reports whether r targets a WebServer sign-in
// or sign-out endpoint (/auth/* or /api/v1/auth/test-login) with a
// state-changing method. Both the raw and cleaned paths are checked so
// percent-encoded dot segments cannot climb out of the /auth/ prefix via
// path.Clean.
//
// /auth/test-identity/redeem is excluded (exact raw path match only):
// handleTestIdentityRedeem already enforces POST, application/json, and origin
// checks itself, and in proxy mode verifies the driver assertion before writing
// an audited origin_refused row carrying the verified assertion email. Running
// the generic guard ahead of it would pre-empt that audit record.
func isStateChangingWebAuthRequest(r *http.Request) bool {
	if !isStateChangingMethod(r.Method) {
		return false
	}
	p := r.URL.Path
	if p == "/auth/test-identity/redeem" {
		return false
	}
	c := path.Clean(p)
	return strings.HasPrefix(p, "/auth/") || p == "/api/v1/auth/test-login" ||
		strings.HasPrefix(c, "/auth/") || c == "/api/v1/auth/test-login"
}

// requestHasOriginSignal reports whether r carries the Sec-Fetch-Site or Origin
// header, which browsers send. A client that is not a browser (an agent,
// broker, CLI or server-to-server webhook) usually sends neither.
func requestHasOriginSignal(r *http.Request) bool {
	return r.Header.Get("Sec-Fetch-Site") != "" || r.Header.Get("Origin") != ""
}

// acceptableWriteBody reports whether a POST, PUT, or PATCH request's body
// content type is allowed: application/json, multipart/form-data on a POST
// upload route, application/octet-stream on a PUT large-upload chunk route, or
// a browser policy report type on the POST policy report route. A request with
// no body is allowed. An absent, empty or unparseable content type on a
// request that has a body is refused.
func acceptableWriteBody(r *http.Request) bool {
	if r.ContentLength == 0 {
		return true // no body to classify
	}
	mt, ok := requestMediaType(r)
	if !ok {
		return false // absent/empty content type with a body, or unparseable
	}
	switch mt {
	case "application/json":
		return true
	case "multipart/form-data":
		return r.Method == http.MethodPost && isMultipartUploadRoute(r.URL.Path)
	case "application/octet-stream":
		return r.Method == http.MethodPut && isOctetStreamPutRoute(r.URL.Path)
	case policyReportMediaType, legacyPolicyReportMediaType:
		return r.Method == http.MethodPost && isPolicyReportRoute(r.URL.Path)
	default:
		return false
	}
}

// Browser policy reports (Server.handleCSPReport) arrive in one of these two
// media types. Browsers choose the type, so the report route accepts both.
const (
	policyReportMediaType       = "application/reports+json"
	legacyPolicyReportMediaType = "application/csp-report"
)

// isPolicyReportRoute reports whether path is exactly the browser policy report
// route (cspReportPath). The report media types are accepted there and nowhere
// else; the route needs no sign-in and only writes log records.
func isPolicyReportRoute(path string) bool { return path == cspReportPath }

// requestMediaType returns the lower-cased media-type essence of r's
// Content-Type (the token before any parameters), and whether it is a
// well-formed "type/subtype". Only the essence is read, the way browsers read
// it, so the result does not depend on the parameters (a missing value, a
// duplicate parameter or an unterminated quote). An absent or empty
// Content-Type returns ("", false).
func requestMediaType(r *http.Request) (string, bool) {
	ct := r.Header.Get("Content-Type")
	essence := strings.ToLower(strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]))
	if essence == "" {
		return "", false
	}
	parts := strings.SplitN(essence, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	return essence, true
}

// requestIsCrossSite is the first check's predicate. It is false when
// Sec-Fetch-Site is same-origin or none; when it is same-site and the Origin
// host equals Host; when it is absent and the Origin host equals Host; and when
// neither header is present. It is true otherwise, including for an
// unrecognized Sec-Fetch-Site value.
func requestIsCrossSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "cross-site":
		return true
	case "same-origin", "none":
		return false
	case "same-site":
		// The same site may be another host: compare the Origin host.
		return !originMatchesHost(r.Header.Get("Origin"), r.Host)
	case "":
		// No Sec-Fetch-Site (an older browser or not a browser): use Origin.
		origin := r.Header.Get("Origin")
		if origin == "" {
			return false // neither header: not a browser
		}
		if strings.EqualFold(origin, "null") {
			return true
		}
		return !originMatchesHost(origin, r.Host)
	default:
		return true // an unrecognized Sec-Fetch-Site value
	}
}

// originMatchesHost reports whether the Origin header value names the same host
// as the request's Host header. "null", an empty value and a malformed Origin
// do not match. Only the host is compared, not the scheme, because a
// TLS-terminating proxy changes the request scheme. An explicit default port
// for the Origin's scheme (443 for https, 80 for http) is treated the same as
// no port, including on bracketed IPv6 hosts; non-default ports must match.
// X-Forwarded-Host is not read, so the front proxy must pass the public Host
// header through.
func originMatchesHost(origin, host string) bool {
	if origin == "" || host == "" || strings.EqualFold(origin, "null") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	originHost, originPort, ok := splitHostAndPort(u.Host)
	if !ok {
		return false
	}
	reqHost, reqPort, ok := splitHostAndPort(host)
	if !ok {
		return false
	}
	if defaultPort := defaultPortForScheme(u.Scheme); defaultPort != "" {
		if originPort == defaultPort {
			originPort = ""
		}
		if reqPort == defaultPort {
			reqPort = ""
		}
	}
	return strings.EqualFold(originHost, reqHost) && originPort == reqPort
}

func defaultPortForScheme(scheme string) string {
	switch strings.ToLower(scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

// splitHostAndPort splits a Host header or URL authority (host or host:port,
// including bracketed IPv6 literals such as "[::1]" or "[::1]:443") into its
// unbracketed host and optional port.
func splitHostAndPort(hostport string) (host, port string, ok bool) {
	if hostport == "" {
		return "", "", false
	}
	if strings.HasPrefix(hostport, "[") {
		if strings.HasSuffix(hostport, "]") {
			h := hostport[1 : len(hostport)-1]
			if h == "" || strings.ContainsAny(h, "[]") {
				return "", "", false
			}
			return h, "", true
		}
		h, p, err := net.SplitHostPort(hostport)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	if strings.Contains(hostport, ":") {
		h, p, err := net.SplitHostPort(hostport)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	return hostport, "", true
}
