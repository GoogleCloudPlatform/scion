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
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/gorilla/sessions"
)

// Dev sign-in (dev auth only). A web session for the dev user is created
// only from a sign-in link: the holder of the dev token (the CLI that
// started the server) asks for a code at devLaunchPath, then opens
// devSignInPath?code=... in the browser. GET renders a minimal confirmation
// page without consuming the code (so link previews and prefetchers cannot
// burn it), and POST redeems the code once for a fresh session cookie. The
// code is random, single use, short lived, kept only as a hash in this
// process's memory and never logged. A request with no session and no code
// gets no dev session: it takes the normal login path.
const (
	// devLaunchPath mints a sign-in code: POST, Authorization: Bearer
	// <dev token>.
	devLaunchPath = "/auth/dev-launch"
	// devSignInPath renders the confirm page on GET (?code=...&next=/path)
	// and exchanges the form-posted code for the session cookie on POST.
	devSignInPath = "/auth/dev-signin"

	// devSignInCodeTTL is how long a code can be used after it is minted.
	devSignInCodeTTL = 2 * time.Minute
	// devSignInMaxPending bounds the codes waiting to be used.
	devSignInMaxPending = 32
	// devSignInCodeBytes is the code's random length.
	devSignInCodeBytes = 32
	// devSignInMaxBody bounds the form-encoded POST body on devSignInPath.
	devSignInMaxBody = 4 << 10
	// devSignInConfirmCSP is the strict zero-script CSP on the confirm page.
	devSignInConfirmCSP = "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
)

// devSignInCodes holds the pending sign-in codes by SHA-256 hash.
type devSignInCodes struct {
	mu      sync.Mutex
	pending map[[sha256.Size]byte]time.Time // hash -> expiry
	now     func() time.Time
}

func newDevSignInCodes() *devSignInCodes {
	return &devSignInCodes{pending: make(map[[sha256.Size]byte]time.Time), now: time.Now}
}

// issue returns a new code and its expiry. ok is false when too many codes
// are pending or no random bytes could be read.
func (c *devSignInCodes) issue() (code string, expiry time.Time, ok bool) {
	b := make([]byte, devSignInCodeBytes)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, false
	}
	code = base64.RawURLEncoding.EncodeToString(b)

	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for h, exp := range c.pending {
		if !now.Before(exp) {
			delete(c.pending, h)
		}
	}
	if len(c.pending) >= devSignInMaxPending {
		return "", time.Time{}, false
	}
	expiry = now.Add(devSignInCodeTTL)
	c.pending[sha256.Sum256([]byte(code))] = expiry
	return code, expiry, true
}

// peek reports whether code is pending and unexpired without consuming or
// mutating it, so GET requests (including chat link previews) never burn a
// single-use code.
func (c *devSignInCodes) peek(code string) bool {
	if code == "" {
		return false
	}
	h := sha256.Sum256([]byte(code))
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, found := c.pending[h]
	if !found {
		return false
	}
	return c.now().Before(exp)
}

// consume reports whether code is pending and unexpired. A known code is
// removed whatever the answer, so it never works twice.
func (c *devSignInCodes) consume(code string) bool {
	if code == "" {
		return false
	}
	h := sha256.Sum256([]byte(code))
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, found := c.pending[h]
	if !found {
		return false
	}
	delete(c.pending, h)
	return c.now().Before(exp)
}

// devLaunchResponse is the body devLaunchPath answers with.
type devLaunchResponse struct {
	// Code is the single-use sign-in code.
	Code string `json:"code"`
	// SignInPath is the path to open in the browser, code included.
	SignInPath string `json:"signInPath"`
	// ExpiresAt is when the code stops working.
	ExpiresAt time.Time `json:"expiresAt"`
}

// handleDevLaunch mints a sign-in code for the holder of the dev token.
// Route: POST /auth/dev-launch
func (ws *WebServer) handleDevLaunch(w http.ResponseWriter, r *http.Request) {
	if ws.config.DevAuthToken == "" || ws.devSignIn == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	token := extractBearerToken(r)
	if token == "" || !apiclient.ValidateDevToken(token, ws.config.DevAuthToken) {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "a valid development token is required", nil)
		return
	}
	code, expiry, ok := ws.devSignIn.issue()
	if !ok {
		w.Header().Set("Retry-After", "10")
		writeError(w, http.StatusTooManyRequests, ErrCodeRateLimited, "too many sign-in links are pending; try again shortly", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(devLaunchResponse{
		Code:       code,
		SignInPath: devSignInPath + "?" + url.Values{"code": {code}}.Encode(),
		ExpiresAt:  expiry.UTC(),
	})
}

// devSignInRefusedText is the body of a refused sign-in link.
const devSignInRefusedText = "This sign-in link is not valid: it was already used or it has expired.\n" +
	"Run 'scion server open' in a terminal to open a new one.\n"

type devSignInConfirmData struct {
	Code string
	Next string
}

// devSignInConfirmTmpl is the minimal, zero-JS confirmation page served on
// GET /auth/dev-signin. html/template auto-escapes Code and Next.
var devSignInConfirmTmpl = template.Must(template.New("dev-signin-confirm").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow">
<title>Sign in to Scion</title>
<style>
body{font-family:system-ui,-apple-system,sans-serif;display:flex;min-height:100vh;margin:0;align-items:center;justify-content:center;background:#f8fafc;color:#0f172a}
main{max-width:24rem;width:100%;padding:2rem;background:#fff;border:1px solid #e2e8f0;border-radius:0.75rem;box-shadow:0 1px 3px rgba(0,0,0,0.08);text-align:center}
h1{margin:0 0 0.75rem;font-size:1.25rem}
p{margin:0 0 1.5rem;font-size:0.9375rem;color:#475569;line-height:1.5}
button{appearance:none;border:0;border-radius:0.5rem;padding:0.75rem 1.25rem;font-size:0.9375rem;font-weight:600;background:#0f172a;color:#fff;cursor:pointer;width:100%}
button:hover{background:#1e293b}
@media (prefers-color-scheme:dark){body{background:#0f172a;color:#f8fafc}main{background:#1e293b;border-color:#334155}p{color:#cbd5e1}button{background:#f8fafc;color:#0f172a}button:hover{background:#e2e8f0}}
</style>
</head>
<body>
<main>
<h1>Sign in to Scion</h1>
<p>Continue to complete sign-in with your single-use link.</p>
<form method="POST" action="/auth/dev-signin">
<input type="hidden" name="code" value="{{.Code}}">
<input type="hidden" name="next" value="{{.Next}}">
<button type="submit">Continue to sign in</button>
</form>
</main>
</body>
</html>
`))

// devSignInOriginAllowed reports whether a POST to /auth/dev-signin came from
// this server's own origin.
//
// When Sec-Fetch-Site is present (all modern browsers), it must be
// "same-origin"; an explicit non-"null" Origin must also match the request
// Host or configured BaseURL. "Origin: null" is permitted only alongside
// "Sec-Fetch-Site: same-origin" because browsers send "Origin: null" on
// same-origin form POSTs from a page served with "Referrer-Policy: no-referrer"
// (while cross-site and sandboxed-iframe POSTs send "Sec-Fetch-Site: cross-site").
//
// When Sec-Fetch-Site is absent (older browsers or non-browser clients), a
// non-empty, non-"null" Origin matching Host or BaseURL is required so
// missing-origin and cross-origin POSTs are refused before consuming the code.
func (ws *WebServer) devSignInOriginAllowed(r *http.Request) bool {
	sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	origin := strings.TrimSpace(r.Header.Get("Origin"))

	originMatchesServer := func() bool {
		if origin == "" || strings.EqualFold(origin, "null") {
			return false
		}
		if originMatchesHost(origin, r.Host) {
			return true
		}
		if ws.config.BaseURL != "" {
			o, oErr := url.Parse(origin)
			b, bErr := url.Parse(ws.config.BaseURL)
			if oErr == nil && bErr == nil && o.Host != "" && b.Host != "" &&
				strings.EqualFold(o.Scheme, b.Scheme) && originMatchesHost(origin, b.Host) {
				return true
			}
		}
		return false
	}

	if sfs != "" {
		if !strings.EqualFold(sfs, "same-origin") {
			return false
		}
		if origin == "" || strings.EqualFold(origin, "null") {
			return true
		}
		return originMatchesServer()
	}
	return originMatchesServer()
}

func (ws *WebServer) writeDevSignInRefused(w http.ResponseWriter) {
	ws.logger().Info("Dev sign-in link refused")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(devSignInRefusedText))
}

// handleDevSignIn handles GET (render zero-JS confirmation page without
// consuming the code) and POST (same-origin check, consume code, set fresh
// dev web session, redirect to local next path) on /auth/dev-signin.
// HEAD and other methods are refused with 405 without consuming the code.
func (ws *WebServer) handleDevSignIn(w http.ResponseWriter, r *http.Request) {
	if ws.config.DevAuthToken == "" || ws.devSignIn == nil {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		ws.handleDevSignInGet(w, r)
	case http.MethodPost:
		ws.handleDevSignInPost(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet+", "+http.MethodPost)
	}
}

func (ws *WebServer) handleDevSignInGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// The link carries the code: keep it out of the Referer of any
	// request the next page makes.
	w.Header().Set("Referrer-Policy", "no-referrer")

	q := r.URL.Query()
	code := q.Get("code")
	if !ws.devSignIn.peek(code) {
		ws.writeDevSignInRefused(w)
		return
	}

	var buf bytes.Buffer
	if err := devSignInConfirmTmpl.Execute(&buf, devSignInConfirmData{
		Code: code,
		Next: localRedirectPath(q.Get("next")),
	}); err != nil {
		ws.logger().Error("Failed to render dev sign-in confirm page", "error", err)
		ws.serveInternalError(w, r)
		return
	}
	w.Header().Set("Content-Security-Policy", devSignInConfirmCSP)
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (ws *WebServer) handleDevSignInPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")

	if !ws.devSignInOriginAllowed(r) {
		ws.logger().Info("Dev sign-in link refused", "reason", "origin_refused")
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "cross-origin sign-in is not allowed", nil)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, devSignInMaxBody)
	if err := r.ParseForm(); err != nil {
		ws.logger().Info("Dev sign-in link refused", "reason", "invalid_form")
		BadRequest(w, "invalid form body")
		return
	}

	code := r.PostForm.Get("code")
	next := localRedirectPath(r.PostForm.Get("next"))
	if !ws.devSignIn.consume(code) {
		ws.writeDevSignInRefused(w)
		return
	}

	// A fresh session: nothing from a cookie the browser already had.
	session, _ := ws.sessionStore.New(r, webSessionName)
	session.Values = make(map[interface{}]interface{})
	session.IsNew = true
	ws.populateDevSession(r.Context(), session)
	// A test identity marker cookie, if any, goes with the old session (its
	// presence only; the classifier is the one reader of its contents).
	if c, err := r.Cookie(testIdentitySessionCookie); err == nil && c.Value != "" {
		ws.expireTestIdentityMarker(w)
	}
	if err := session.Save(r, w); err != nil {
		ws.logger().Error("Failed to save dev sign-in session", "error", err)
		ws.serveInternalError(w, r)
		return
	}
	ws.logger().Info("Dev sign-in link used")
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// populateDevSession writes the dev user's identity into session, with a
// hub token pair when a token service is set, and sets its cookie options
// (applyDevSessionCookieOptions). It returns the user.
func (ws *WebServer) populateDevSession(ctx context.Context, session *sessions.Session) *webSessionUser {
	// Read from the store so any identity set via the onboarding wizard
	// is reflected.
	devEmail := "dev@localhost"
	devName := "Development User"
	// The hub tokens carry the row's session generation. When the row
	// cannot be read they carry 0, which the hub accepts only for a user
	// whose sessions were never revoked.
	var devGen int64
	if ws.store != nil {
		if dbUser, err := ws.store.GetUser(ctx, DevUserID); err == nil {
			devGen = dbUser.SessionGeneration
			if dbUser.Email != "" {
				devEmail = dbUser.Email
			}
			if dbUser.DisplayName != "" {
				devName = dbUser.DisplayName
			}
			// The session generation, as the OAuth sign-in records it, so
			// a revocation (generation bump) ends this session and a new
			// sign-in after one is accepted.
			session.Values[sessKeySessionGeneration] = dbUser.SessionGeneration
			if err := ws.store.UpdateUserLastLogin(ctx, dbUser.ID, time.Now()); err != nil {
				ws.logger().Warn("Failed to update dev-auth last login", "error", err)
			}
		}
	}
	devUser := &webSessionUser{
		UserID: DevUserID,
		Email:  devEmail,
		Name:   devName,
		Role:   "admin",
	}
	delete(session.Values, sessKeyViewAsMember)
	session.Values[sessKeyUserID] = devUser.UserID
	session.Values[sessKeyUserEmail] = devUser.Email
	session.Values[sessKeyUserName] = devUser.Name
	session.Values[sessKeyUserAvatar] = devUser.AvatarURL
	session.Values[sessKeyUserRole] = devUser.Role

	// Hub JWTs so the session-to-bearer middleware can authenticate API
	// requests, mirroring handleOAuthCallback.
	if ws.userTokenSvc != nil {
		accessToken, refreshToken, expiresIn, err := ws.userTokenSvc.MintTokenPair(UserTokenSubject{
			UserID:            devUser.UserID,
			Email:             devUser.Email,
			DisplayName:       devUser.Name,
			Role:              devUser.Role,
			SessionGeneration: devGen,
			ClientType:        ClientTypeWeb,
		})
		if err == nil {
			session.Values[sessKeyHubAccessToken] = accessToken
			session.Values[sessKeyHubRefreshToken] = refreshToken
			session.Values[sessKeyHubTokenExpiry] = time.Now().Add(time.Duration(expiresIn) * time.Second).UnixMilli()
		} else {
			ws.logger().Warn("Failed to generate hub tokens for the dev session", "error", err)
		}
	}
	ws.applyDevSessionCookieOptions(session)
	return devUser
}

// applyDevSessionCookieOptions gives a dev user's session cookie
// SameSite=Strict (and HttpOnly, as every session cookie), so that every
// save of it keeps those attributes. Other sessions are left as they are.
func (ws *WebServer) applyDevSessionCookieOptions(session *sessions.Session) {
	if ws.config.DevAuthToken == "" || session == nil || session.Options == nil {
		return
	}
	if uid, _ := session.Values[sessKeyUserID].(string); uid != DevUserID {
		return
	}
	opts := *session.Options
	opts.HttpOnly = true
	opts.SameSite = http.SameSiteStrictMode
	session.Options = &opts
}

// keepsNoAnonymousSession reports whether an unauthenticated redirect must
// not save a session for r: on a dev sign-in server, a request that carries
// no session cookie. The dev session cookie is SameSite=Strict, so a
// cross-site navigation arrives without it; saving an anonymous session
// there would replace (sign out) the browser's dev session.
func (ws *WebServer) keepsNoAnonymousSession(r *http.Request) bool {
	if ws.devSignIn == nil {
		return false
	}
	_, err := r.Cookie(webSessionName)
	return err != nil
}

// noSessionLoginLocation is the login redirect for a browser request
// without a session cookie on a dev sign-in server (see
// keepsNoAnonymousSession). With web OAuth providers configured, it is the
// sign-in page with the requested path as returnTo, limited to a path on
// this server: the page passes returnTo on when a provider is picked, and
// nothing is saved in a cookie that would replace a dev session. Otherwise
// it is /auth/login.
func (ws *WebServer) noSessionLoginLocation(requested string) string {
	if !ws.webOAuthConfigured() {
		return "/auth/login"
	}
	next := localRedirectPath(requested)
	if next == "/" {
		return "/login"
	}
	return "/login?" + url.Values{"returnTo": {next}}.Encode()
}

// webOAuthConfigured reports whether at least one OAuth provider is
// configured for web sign-in.
func (ws *WebServer) webOAuthConfigured() bool {
	if ws.oauthService == nil || ws.config.AuthMode == "proxy" {
		return false
	}
	for _, pid := range hubclient.OAuthProviderOrder() {
		if ws.oauthService.IsProviderConfiguredForClient(OAuthClientTypeWeb, pid) {
			return true
		}
	}
	return false
}

// hasRelativeDotSegment reports whether any slash-delimited segment in p is "." or "..".
func hasRelativeDotSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// localRedirectPath returns next when it is a same-origin relative path on
// this server, and "/" otherwise (empty, absolute or scheme-relative URLs,
// backslash forms, encoded slash/backslash variants in the path, dot-segments
// including percent-encoded forms, control characters, or the sign-in paths
// themselves).
func localRedirectPath(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.Contains(next, "\\") || hasControlChar(next, false) {
		return "/"
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.Contains(u.Path, "\\") || hasControlChar(u.Path, false) || hasRelativeDotSegment(u.Path) {
		return "/"
	}
	rawPath := next
	if i := strings.IndexAny(rawPath, "?#"); i >= 0 {
		rawPath = rawPath[:i]
	}
	lowerRawPath := strings.ToLower(rawPath)
	if strings.Contains(lowerRawPath, "%2f%2f") || strings.Contains(lowerRawPath, "%5c") {
		return "/"
	}
	if u.Path == devSignInPath || u.Path == devLaunchPath {
		return "/"
	}
	return next
}
