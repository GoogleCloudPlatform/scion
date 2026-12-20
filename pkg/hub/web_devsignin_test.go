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
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// devSignInEnv is a dev-auth web server with a token service and a mock hub
// that records the Authorization and agent token headers it receives.
type devSignInEnv struct {
	ws      *WebServer
	handler http.Handler
	logs    *streamLogCapture

	mu        sync.Mutex
	hubCalls  int
	hubAuth   string
	hubAgent  string
	hubCookie string
}

func newDevSignInEnv(t *testing.T, overrides ...func(*WebServerConfig)) *devSignInEnv {
	t.Helper()
	ws := newDevAuthWebServer(t, overrides...)
	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)
	e := &devSignInEnv{ws: ws, logs: &streamLogCapture{}}
	ws.log = slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ws.MountHubAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.hubCalls++
		e.hubAuth = r.Header.Get("Authorization")
		e.hubAgent = r.Header.Get("X-Scion-Agent-Token")
		e.hubCookie = r.Header.Get("Cookie")
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}), func(context.Context) error { return nil })
	e.handler = ws.Handler()
	return e
}

func (e *devSignInEnv) serve(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

// mint asks for a sign-in code with the given Authorization header value.
func (e *devSignInEnv) mint(t *testing.T, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, devLaunchPath, nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	return e.serve(req)
}

// mintCode mints a code with the dev token and returns the launch answer.
func (e *devSignInEnv) mintCode(t *testing.T) devLaunchResponse {
	t.Helper()
	rec := e.mint(t, "Bearer "+e.ws.config.DevAuthToken)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var resp devLaunchResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

func (e *devSignInEnv) signInPage(path string) *httptest.ResponseRecorder {
	return e.serve(httptest.NewRequest(http.MethodGet, path, nil))
}

func (e *devSignInEnv) signInPost(code, next string, headers map[string]string) *httptest.ResponseRecorder {
	form := url.Values{}
	if code != "" {
		form.Set("code", code)
	}
	if next != "" {
		form.Set("next", next)
	}
	req := httptest.NewRequest(http.MethodPost, devSignInPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return e.serve(req)
}

func (e *devSignInEnv) signIn(path string) *httptest.ResponseRecorder {
	u, err := url.Parse(path)
	if err != nil {
		return e.signInPost("", "", map[string]string{
			"Origin":         "http://example.com",
			"Sec-Fetch-Site": "same-origin",
		})
	}
	q := u.Query()
	return e.signInPost(q.Get("code"), q.Get("next"), map[string]string{
		"Origin":         "http://example.com",
		"Sec-Fetch-Site": "same-origin",
	})
}

func (e *devSignInEnv) lastHub() (calls int, auth, agent, cookie string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hubCalls, e.hubAuth, e.hubAgent, e.hubCookie
}

func sessionCookieOf(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == webSessionName {
			return c
		}
	}
	return nil
}

func withCookies(req *http.Request, cookies ...*http.Cookie) *http.Request {
	for _, c := range cookies {
		req.AddCookie(c)
	}
	return req
}

// A request with no session and no sign-in code gets no session: a page
// goes to the login page, /auth/me answers 401, and /api/v1 reaches the hub
// with no Authorization header. No session cookie is set on any of them,
// whatever Host the request names.
func TestDevAuth_NoSessionNoCodeGetsNoSession(t *testing.T) {
	for _, host := range []string{"127.0.0.1:8080", "localhost:8080", "host.docker.internal:8080"} {
		t.Run(host, func(t *testing.T) {
			e := newDevSignInEnv(t)

			page := httptest.NewRequest(http.MethodGet, "/projects", nil)
			page.Host = host
			page.Header.Set("Accept", "text/html")
			rec := e.serve(page)
			assert.Equal(t, http.StatusFound, rec.Code)
			assert.Equal(t, "/auth/login", rec.Header().Get("Location"), "the normal login path")
			assert.NotContains(t, rec.Body.String(), "__SCION_DATA__")
			assert.Nil(t, sessionCookieOf(rec), "no session cookie for a page")

			me := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
			me.Host = host
			rec = e.serve(me)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.NotContains(t, rec.Body.String(), DevUserID)
			assert.Nil(t, sessionCookieOf(rec), "no session cookie for /auth/me")

			api := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
			api.Host = host
			rec = e.serve(api)
			calls, auth, _, _ := e.lastHub()
			require.Equal(t, 1, calls)
			assert.Empty(t, auth, "no Authorization forwarded to the hub API")
			assert.Nil(t, sessionCookieOf(rec), "no session cookie for /api/v1")
			assert.Empty(t, rec.Result().Cookies())
		})
	}
}

// A valid code gives exactly one session: the link sets an HttpOnly,
// SameSite=Strict session cookie and redirects; the session then reaches
// the hub API as the dev user. The same code cannot be used again.
func TestDevSignIn_ValidCodeOnceThenRefused(t *testing.T) {
	e := newDevSignInEnv(t)
	launch := e.mintCode(t)
	require.NotEmpty(t, launch.Code)
	assert.Equal(t, devSignInPath+"?code="+url.QueryEscape(launch.Code), launch.SignInPath)
	assert.WithinDuration(t, time.Now().Add(devSignInCodeTTL), launch.ExpiresAt, 5*time.Second)

	rec := e.signIn(launch.SignInPath)
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	assert.Equal(t, "/", rec.Header().Get("Location"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
	sess := sessionCookieOf(rec)
	require.NotNil(t, sess, "the link sets the session cookie")
	assert.True(t, sess.HttpOnly)
	assert.Equal(t, http.SameSiteStrictMode, sess.SameSite)
	assert.Equal(t, "/", sess.Path)

	rec = e.serve(withCookies(httptest.NewRequest(http.MethodGet, "/auth/me", nil), sess))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var me webSessionUser
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &me))
	assert.Equal(t, DevUserID, me.UserID)
	assert.Equal(t, "admin", me.Role)

	e.serve(withCookies(httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil), sess))
	_, auth, _, _ := e.lastHub()
	require.True(t, strings.HasPrefix(auth, "Bearer "), "the session reaches the hub API with its token")
	claims, err := e.ws.userTokenSvc.ValidateUserToken(strings.TrimPrefix(auth, "Bearer "))
	require.NoError(t, err)
	assert.Equal(t, DevUserID, claims.UserID)

	again := e.signIn(launch.SignInPath)
	assert.Equal(t, http.StatusUnauthorized, again.Code)
	assert.Contains(t, again.Body.String(), "already used or it has expired")
	assert.Nil(t, sessionCookieOf(again), "a used code sets no cookie")
}

// An expired code is refused and sets no cookie, and it is gone afterwards.
func TestDevSignIn_ExpiredCodeRefused(t *testing.T) {
	e := newDevSignInEnv(t)
	now := time.Now()
	e.ws.devSignIn.now = func() time.Time { return now }
	launch := e.mintCode(t)

	now = now.Add(devSignInCodeTTL)
	rec := e.signIn(launch.SignInPath)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Nil(t, sessionCookieOf(rec))

	now = now.Add(-time.Minute) // even back inside the window: removed on use
	rec = e.signIn(launch.SignInPath)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Nil(t, sessionCookieOf(rec))
}

// A missing, unknown or tampered code is refused with no cookie.
func TestDevSignIn_UnknownCodesRefused(t *testing.T) {
	e := newDevSignInEnv(t)
	launch := e.mintCode(t)
	for _, path := range []string{
		devSignInPath,
		devSignInPath + "?code=",
		devSignInPath + "?code=not-a-code",
		devSignInPath + "?code=" + url.QueryEscape(launch.Code+"x"),
	} {
		rec := e.signIn(path)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, path)
		assert.Nil(t, sessionCookieOf(rec), path)
	}
	// The real code still works once.
	assert.Equal(t, http.StatusSeeOther, e.signIn(launch.SignInPath).Code)
}

// A navigation that arrives without the SameSite=Strict dev cookie (a link
// followed from another site) is sent to the login path with no session
// cookie, so the browser keeps its dev session: the original cookie still
// works afterwards. The same holds for a browser request to an agent port
// proxy route, which redirects to login from the hub API side.
func TestDevSignIn_CrossSiteNavigationKeepsSession(t *testing.T) {
	e := newDevSignInEnv(t)
	sess := sessionCookieOf(e.signIn(e.mintCode(t).SignInPath))
	require.NotNil(t, sess)

	for _, path := range []string{"/projects/p1/agents/a1", "/api/v1/agents/a1/ports/8080/proxy/"} {
		nav := httptest.NewRequest(http.MethodGet, path, nil)
		nav.Header.Set("Accept", "text/html")
		nav.Header.Set("Sec-Fetch-Site", "cross-site")
		nav.Header.Set("Sec-Fetch-Mode", "navigate")
		rec := e.serve(nav)
		assert.Equal(t, http.StatusFound, rec.Code, path)
		assert.Equal(t, "/auth/login", rec.Header().Get("Location"), path)
		assert.Nil(t, sessionCookieOf(rec), "%s: no session cookie that would replace the dev session", path)
	}

	rec := e.serve(withCookies(httptest.NewRequest(http.MethodGet, "/auth/me", nil), sess))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var me webSessionUser
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &me))
	assert.Equal(t, DevUserID, me.UserID)
}

// Without dev auth the login redirect still keeps the return path in the
// session cookie.
func TestLoginRedirect_KeepsReturnPathWithoutDevAuth(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	page := httptest.NewRequest(http.MethodGet, "/projects", nil)
	page.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, page)
	assert.Equal(t, http.StatusFound, rec.Code)
	assert.NotNil(t, sessionCookieOf(rec), "the return path cookie is kept outside dev sign-in")
}

// A HEAD request (a link prefetcher or unfurler) does not use up the code.
func TestDevSignIn_HeadDoesNotUseCode(t *testing.T) {
	e := newDevSignInEnv(t)
	launch := e.mintCode(t)
	rec := e.serve(httptest.NewRequest(http.MethodHead, launch.SignInPath, nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Nil(t, sessionCookieOf(rec))
	assert.Equal(t, http.StatusSeeOther, e.signIn(launch.SignInPath).Code, "the code still works after a HEAD")
}

// An existing session cookie keeps working without a new code, on pages,
// /auth/me and the hub API.
func TestDevSignIn_ExistingSessionStillWorks(t *testing.T) {
	e := newDevSignInEnv(t)
	sess := sessionCookieOf(e.signIn(e.mintCode(t).SignInPath))
	require.NotNil(t, sess)

	for i := 0; i < 3; i++ {
		page := withCookies(httptest.NewRequest(http.MethodGet, "/projects", nil), sess)
		page.Header.Set("Accept", "text/html")
		rec := e.serve(page)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), "__SCION_DATA__")

		rec = e.serve(withCookies(httptest.NewRequest(http.MethodGet, "/auth/me", nil), sess))
		assert.Equal(t, http.StatusOK, rec.Code)

		e.serve(withCookies(httptest.NewRequest(http.MethodGet, "/api/v1/agents", nil), sess))
		_, auth, _, _ := e.lastHub()
		assert.True(t, strings.HasPrefix(auth, "Bearer "))
	}
}

// Requests that carry their own credential pass through the web listener
// unchanged and get no session: an agent token header reaches the hub API
// with no Authorization added, and a Bearer token reaches it as sent.
func TestDevAuth_CredentialRequestsPassWithoutSession(t *testing.T) {
	e := newDevSignInEnv(t)

	agentReq := httptest.NewRequest(http.MethodGet, "/api/v1/agents/a1", nil)
	agentReq.Header.Set("X-Scion-Agent-Token", "agent-token-value")
	rec := e.serve(agentReq)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	calls, auth, agent, cookie := e.lastHub()
	assert.Equal(t, 1, calls)
	assert.Equal(t, "agent-token-value", agent)
	assert.Empty(t, auth, "no Authorization added to an agent token request")
	assert.Empty(t, cookie)
	assert.Empty(t, rec.Result().Cookies(), "no cookie set for an agent token request")

	bearerReq := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
	bearerReq.Header.Set("Authorization", "Bearer some-hub-token")
	rec = e.serve(bearerReq)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	calls, auth, _, _ = e.lastHub()
	assert.Equal(t, 2, calls)
	assert.Equal(t, "Bearer some-hub-token", auth, "the Bearer token is passed through as sent")
	assert.Empty(t, rec.Result().Cookies(), "no cookie set for a Bearer request")

	devReq := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
	devReq.Header.Set("Authorization", "Bearer "+e.ws.config.DevAuthToken)
	rec = e.serve(devReq)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Result().Cookies(), "no cookie set for a dev token request")
}

// Minting a code needs the dev token as a Bearer, on POST.
func TestDevLaunch_RequiresDevToken(t *testing.T) {
	e := newDevSignInEnv(t)
	for name, authz := range map[string]string{
		"none":         "",
		"wrong token":  "Bearer not-the-dev-token",
		"not bearer":   "Basic " + e.ws.config.DevAuthToken,
		"token prefix": "Bearer " + e.ws.config.DevAuthToken[:len(e.ws.config.DevAuthToken)-1],
	} {
		rec := e.mint(t, authz)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, name)
		assert.NotContains(t, rec.Body.String(), "signInPath", name)
		assert.Empty(t, rec.Result().Cookies(), name)
	}

	get := httptest.NewRequest(http.MethodGet, devLaunchPath, nil)
	get.Header.Set("Authorization", "Bearer "+e.ws.config.DevAuthToken)
	assert.Equal(t, http.StatusMethodNotAllowed, e.serve(get).Code)

	// A session cookie is not a substitute for the dev token.
	sess := sessionCookieOf(e.signIn(e.mintCode(t).SignInPath))
	require.NotNil(t, sess)
	rec := e.serve(withCookies(httptest.NewRequest(http.MethodPost, devLaunchPath, nil), sess))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

// Pending codes are bounded; used and expired codes free their place.
func TestDevLaunch_PendingCodesBounded(t *testing.T) {
	e := newDevSignInEnv(t)
	now := time.Now()
	e.ws.devSignIn.now = func() time.Time { return now }
	var last devLaunchResponse
	for i := 0; i < devSignInMaxPending; i++ {
		last = e.mintCode(t)
	}
	rec := e.mint(t, "Bearer "+e.ws.config.DevAuthToken)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)

	require.Equal(t, http.StatusSeeOther, e.signIn(last.SignInPath).Code)
	e.mintCode(t)

	now = now.Add(devSignInCodeTTL)
	for i := 0; i < devSignInMaxPending; i++ {
		e.mintCode(t)
	}
}

// Without dev auth neither route exists and nothing signs a browser in.
func TestDevSignIn_NotServedWithoutDevAuth(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	assert.Nil(t, ws.devSignIn)
	h := ws.Handler()

	mint := httptest.NewRequest(http.MethodPost, devLaunchPath, nil)
	mint.Header.Set("Authorization", "Bearer anything")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, mint)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, devSignInPath+"?code=x", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Empty(t, rec.Result().Cookies())

	rec = httptest.NewRecorder()
	postReq := httptest.NewRequest(http.MethodPost, devSignInPath, strings.NewReader("code=x"))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set("Origin", "http://example.com")
	postReq.Header.Set("Sec-Fetch-Site", "same-origin")
	h.ServeHTTP(rec, postReq)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Empty(t, rec.Result().Cookies())

	page := httptest.NewRequest(http.MethodGet, "/projects", nil)
	page.Header.Set("Accept", "text/html")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, page)
	assert.Equal(t, http.StatusFound, rec.Code)
	assert.Equal(t, "/auth/login", rec.Header().Get("Location"))

	// Session cookies keep the store's defaults outside dev auth.
	cookies := loginSession(t, ws, "user-1", "u@example.com", "member")
	require.NotEmpty(t, cookies)
	assert.Equal(t, http.SameSiteLaxMode, cookies[0].SameSite)
}

// The sign-in link lands on a local path only.
func TestDevSignIn_NextIsLocalOnly(t *testing.T) {
	e := newDevSignInEnv(t)
	launch := e.mintCode(t)
	rec := e.signIn(launch.SignInPath + "&next=" + url.QueryEscape("/onboarding"))
	require.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/onboarding", rec.Header().Get("Location"))

	launch = e.mintCode(t)
	rec = e.signIn(launch.SignInPath + "&next=" + url.QueryEscape("https://evil.example/"))
	require.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/", rec.Header().Get("Location"))
}

func TestLocalRedirectPath(t *testing.T) {
	for in, want := range map[string]string{
		"":                             "/",
		"/":                            "/",
		"/onboarding":                  "/onboarding",
		"/projects/p1?tab=agents":      "/projects/p1?tab=agents",
		"/projects/p1?tab=agents#logs": "/projects/p1?tab=agents#logs",
		"/projects/p1/agents/a1?tab=logs&q=a%2Fb": "/projects/p1/agents/a1?tab=logs&q=a%2Fb",
		"/projects/my%20project?tab=1#sec":        "/projects/my%20project?tab=1#sec",
		"/profile/tokens?boundary=project&project=my-app&scopes=agent%3Alist%2Cagent%3Aread&name=ci-reader&expiry=30&label=env%3Dstaging": "/profile/tokens?boundary=project&project=my-app&scopes=agent%3Alist%2Cagent%3Aread&name=ci-reader&expiry=30&label=env%3Dstaging",
		"//evil.example/":                          "/",
		"/\\evil.example":                          "/",
		"https://evil.example/":                    "/",
		"http://evil.example/path":                 "/",
		"evil.example":                             "/",
		"javascript:alert(1)":                      "/",
		"data:text/html,<script>alert(1)</script>": "/",
		"/ok\r\nSet-Cookie: x=1":                   "/",
		devSignInPath + "?code=abc":                "/",
		"/auth/./dev-signin":                       "/",
		"/auth/../auth/dev-signin":                 "/",
		devLaunchPath:                              "/",
		"\\evil.example":                           "/",
		"/\t/evil.example":                         "/",
		"/ok\x00":                                  "/",
		"https:/evil.example":                      "/",
		"/%2F%2Fevil.example/x":                    "/",
		"/%2f%2fevil.example/x":                    "/",
		"/%2fevil.example":                         "/",
		"%2F%2Fevil.example/x":                     "/",
		"/%5Cevil.example":                         "/",
		"/%5cevil.example":                         "/",
		"/projects/%2F%2Fevil.example?tab=a":       "/",
		"/projects/%5Cevil.example?tab=a":          "/",
		"/ok%0d%0aSet-Cookie:%20x=1":               "/",
		"/%00":                                     "/",
		"//user@evil.example/":                     "/",
		" /evil.example":                           "/",
		" //evil.example":                          "/",
		"/\x7f/evil.example":                       "/",
		"/\uFF0Fevil.example":                      "/\uFF0Fevil.example",
		"/\u2215evil.example":                      "/\u2215evil.example",
		"/\u2044evil.example":                      "/\u2044evil.example",
		"/\uFF3Cevil.example":                      "/\uFF3Cevil.example",
	} {
		assert.Equal(t, want, localRedirectPath(in), in)
	}
}

// TestLocalRedirectPath_SameOriginParityVectors verifies that server-side
// localRedirectPath produces the exact same accept/reject decisions as the
// mirrored table in web/src/client/navigation.test.ts.
func TestLocalRedirectPath_SameOriginParityVectors(t *testing.T) {
	vectors := []struct {
		label  string
		input  string
		accept bool
	}{
		{"root path", "/", true},
		{"simple app path", "/projects/p1", true},
		{"path with trailing slash", "/api/v1/agents/a1/ports/8080/proxy/", true},
		{"path with query", "/projects/p1?tab=agents", true},
		{"path with query and fragment", "/projects/p1?tab=agents#logs", true},
		{"path with encoded slash in query", "/projects/p1/agents/a1?tab=logs&q=a%2Fb#sec", true},
		{"path with encoded space", "/projects/my%20project?next=%2Fagents#top", true},
		{"path with dots in segment names", "/projects/.hidden/v1.2/a..b/...", true},
		{"path with dot-segments only in query and fragment", "/projects/p1?path=../foo#..", true},
		{"base-prefixed path", "/scion/projects/p1?tab=agents#logs", true},
		{"empty string", "", false},
		{"relative without leading slash", "projects/p1", false},
		{"leading space", " /projects/p1", false},
		{"https absolute URL", "https://evil.example/path", false},
		{"http absolute URL", "http://evil.example/path", false},
		{"scheme with single slash", "https:/evil.example", false},
		{"scheme-relative //host", "//evil.example/path", false},
		{"scheme-relative with userinfo", "//user@evil.example/", false},
		{"backslash after slash", "/\\evil.example", false},
		{"leading backslash", "\\evil.example", false},
		{"encoded double slash lowercase", "/%2f%2fevil.example/x", false},
		{"encoded double slash uppercase", "/%2F%2Fevil.example/x", false},
		{"encoded single slash after leading slash", "/%2fevil.example", false},
		{"encoded double slash mid-path", "/projects/%2F%2Fevil.example?tab=a", false},
		{"encoded double slash without leading slash", "%2f%2fevil.example", false},
		{"encoded backslash lowercase", "/%5cevil.example", false},
		{"encoded backslash uppercase", "/%5Cevil.example", false},
		{"encoded backslash mid-path", "/projects/%5Cevil.example?tab=a", false},
		{"javascript scheme", "javascript:alert(1)", false},
		{"data scheme", "data:text/html,<script>alert(1)</script>", false},
		{"CRLF control chars", "/ok\r\nSet-Cookie: x=1", false},
		{"LF control char", "/projects/p1\n/bad", false},
		{"tab control char", "/\t/evil.example", false},
		{"NUL control char", "/ok\x00", false},
		{"DEL control char", "/\x7f/evil.example", false},
		{"encoded CRLF in path", "/ok%0d%0aSet-Cookie:%20x=1", false},
		{"encoded NUL in path", "/%00", false},
		{"malformed percent encoding", "/%ZZ", false},
		{"single dot segment root", "/.", false},
		{"double dot segment root", "/..", false},
		{"single dot segment leading", "/./projects", false},
		{"single dot segment middle", "/a/./b", false},
		{"single dot segment trailing", "/a/.", false},
		{"double dot segment leading", "/../projects", false},
		{"double dot segment middle", "/a/../b", false},
		{"double dot segment trailing", "/a/..", false},
		{"double dot segment with query and fragment", "/a/../b?tab=1#top", false},
		{"double dot segment scheme-relative", "/..//evil.example", false},
		{"double dot segment mid-path scheme-relative", "/a/..//evil.example", false},
		{"encoded single dot lowercase", "/a/%2e/b", false},
		{"encoded single dot uppercase", "/a/%2E/b", false},
		{"encoded single dot trailing", "/a/%2e", false},
		{"encoded double dot lowercase", "/a/%2e%2e/b", false},
		{"encoded double dot uppercase", "/a/%2E%2E/b", false},
		{"mixed encoded double dot leading", "/a/%2e./b", false},
		{"mixed encoded double dot trailing", "/a/.%2e/b", false},
		{"encoded double dot root", "/%2e%2e", false},
		{"encoded double dot with encoded slash", "/a/%2e%2e%2fb", false},
		{"encoded double dot scheme-relative", "/%2e%2e//evil.example", false},
	}

	for _, tc := range vectors {
		want := "/"
		if tc.accept {
			want = tc.input
		}
		assert.Equal(t, want, localRedirectPath(tc.input), "%s (%q)", tc.label, tc.input)
	}
}

// Signing in records the dev user's last login; using the session does
// not. A failed write does not stop the sign-in.
func TestDevSignIn_RecordsLastLogin(t *testing.T) {
	e := newDevSignInEnv(t)
	s := newFakeUserStore()
	require.NoError(t, s.CreateUser(context.Background(), &store.User{
		ID: DevUserID, Email: "dev@localhost", Status: store.UserStatusActive, Role: "admin",
	}))
	e.ws.store = s.asStore()

	before := time.Now()
	sess := sessionCookieOf(e.signIn(e.mintCode(t).SignInPath))
	require.NotNil(t, sess)
	user, err := s.GetUser(context.Background(), DevUserID)
	require.NoError(t, err)
	assert.False(t, user.LastLogin.Before(before))
	assert.Equal(t, 1, s.lastLoginUpdateCalls)
	assert.Zero(t, s.updateCalls, "sign-in must not write the full user record")

	reuse := e.ws.devAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	reuse.ServeHTTP(rec, withCookies(httptest.NewRequest(http.MethodGet, "/", nil), sess))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 1, s.lastLoginUpdateCalls, "using a session is not a login")

	s.lastLoginUpdateErr = errors.New("last login write failed")
	rec = e.signIn(e.mintCode(t).SignInPath)
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	assert.NotNil(t, sessionCookieOf(rec))
}

// The code never appears in the web server's logs, for a confirm page, a
// used link, a refused link, or an origin-refused POST.
func TestDevSignIn_CodeNotLogged(t *testing.T) {
	e := newDevSignInEnv(t)
	launch := e.mintCode(t)
	require.Equal(t, http.StatusOK, e.signInPage(launch.SignInPath).Code)
	require.Equal(t, http.StatusForbidden, e.signInPost(launch.Code, "/", map[string]string{
		"Origin":         "https://evil.example",
		"Sec-Fetch-Site": "cross-site",
	}).Code)
	require.Equal(t, http.StatusSeeOther, e.signIn(launch.SignInPath).Code)
	require.Equal(t, http.StatusUnauthorized, e.signInPage(launch.SignInPath).Code)
	require.Equal(t, http.StatusUnauthorized, e.signIn(launch.SignInPath).Code)

	e.logs.mu.Lock()
	logged := e.logs.buf.String()
	e.logs.mu.Unlock()
	assert.NotEmpty(t, logged, "the refusal is logged")
	assert.NotContains(t, logged, launch.Code)
}

// /auth/providers tells the login page that this server signs in from a
// dev sign-in link.
func TestAuthProviders_DevSignInFlag(t *testing.T) {
	read := func(ws *WebServer) map[string]any {
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/providers", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return body
	}
	assert.Equal(t, true, read(newDevAuthWebServer(t))["devSignIn"])
	_, present := read(newTestWebServer(t, WebServerConfig{}))["devSignIn"]
	assert.False(t, present)
}

// A failed last-login write is logged and does not stop the sign-in: the
// link still sets the dev session, the row's last login stays unset, and
// the full user record is never written.
func TestDevSignIn_LastLoginWriteFailure(t *testing.T) {
	e := newDevSignInEnv(t)
	s := newFakeUserStore()
	require.NoError(t, s.CreateUser(context.Background(), &store.User{
		ID: DevUserID, Email: "dev@localhost", Status: store.UserStatusActive, Role: "admin",
	}))
	s.lastLoginUpdateErr = errors.New("last login write failed")
	e.ws.store = s.asStore()

	rec := e.signIn(e.mintCode(t).SignInPath)
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	assert.NotNil(t, sessionCookieOf(rec), "sign-in succeeds despite the write failure")

	user, err := s.GetUser(context.Background(), DevUserID)
	require.NoError(t, err)
	assert.True(t, user.LastLogin.IsZero())
	assert.Equal(t, 1, s.lastLoginUpdateCalls)
	assert.Zero(t, s.updateCalls, "sign-in must not write the full user record")

	e.logs.mu.Lock()
	logged := e.logs.buf.String()
	e.logs.mu.Unlock()
	assert.Contains(t, logged, "Failed to update dev-auth last login", "the write failure is logged")
}

// configureWebGitHubOAuth gives ws a GitHub OAuth provider for web sign-in.
func configureWebGitHubOAuth(ws *WebServer) {
	ws.oauthService = NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			GitHub: OAuthProviderConfig{
				ClientID:     "test-client-id",
				ClientSecret: "test-client-secret",
			},
		},
	}, nil)
}

// With dev sign-in and an OAuth provider both configured, a signed-out
// deep link goes to the sign-in page with the requested path as returnTo,
// and no session cookie is set. An existing dev session is served.
func TestDevAuthWithOAuth_SignedOutDeepLinkCarriesReturnPath(t *testing.T) {
	e := newDevSignInEnv(t)
	configureWebGitHubOAuth(e.ws)
	sess := sessionCookieOf(e.signIn(e.mintCode(t).SignInPath))
	require.NotNil(t, sess)

	for path, want := range map[string]string{
		"/projects/p1/agents/a1":                    "/login?returnTo=%2Fprojects%2Fp1%2Fagents%2Fa1",
		"/projects/p1?tab=agents":                   "/login?returnTo=%2Fprojects%2Fp1%3Ftab%3Dagents",
		"/api/v1/agents/a1/ports/8080/proxy/?tab=x": "/login?returnTo=%2Fapi%2Fv1%2Fagents%2Fa1%2Fports%2F8080%2Fproxy%2F%3Ftab%3Dx",
	} {
		nav := httptest.NewRequest(http.MethodGet, path, nil)
		nav.Header.Set("Accept", "text/html")
		rec := e.serve(nav)
		assert.Equal(t, http.StatusFound, rec.Code, path)
		assert.Equal(t, want, rec.Header().Get("Location"), path)
		assert.Empty(t, rec.Result().Cookies(), "%s: no cookie that would replace the dev session", path)
	}

	page := withCookies(httptest.NewRequest(http.MethodGet, "/projects", nil), sess)
	page.Header.Set("Accept", "text/html")
	rec := e.serve(page)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "__SCION_DATA__")

	rec = e.serve(withCookies(httptest.NewRequest(http.MethodGet, "/auth/me", nil), sess))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var me webSessionUser
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &me))
	assert.Equal(t, DevUserID, me.UserID)
}

// A signed-out page request is returned to after sign-in with its query:
// sessionAuthMiddleware stores the request URI (path and query) as the
// session's returnTo, and on a dev sign-in server without a session cookie
// carries it in /login?returnTo=. Both go through localRedirectPath, so a
// request URI that is not a plain path on this server ends at /.
func TestSessionAuthMiddleware_ReturnPathKeepsQuery(t *testing.T) {
	cases := map[string]string{
		"/projects/p1":                               "/projects/p1",
		"/projects/p1?tab=agents":                    "/projects/p1?tab=agents",
		"/projects/p1/agents/a1?tab=logs&q=a%2Fb":    "/projects/p1/agents/a1?tab=logs&q=a%2Fb",
		"/projects/p1?next=https://evil.example/x":   "/projects/p1?next=https://evil.example/x",
		"/projects/p1?x=%0d%0aSet-Cookie:%20a=1":     "/projects/p1?x=%0d%0aSet-Cookie:%20a=1",
		"http://evil.example/projects/p1?tab=agents": "/projects/p1?tab=agents",
		"/%2F%2Fevil.example/x?tab=a":                "/",
		"/projects/%2F%2Fevil.example?tab=a":         "/",
		"/projects/%5Cevil.example?tab=a":            "/",
		"/ok%0d%0aSet-Cookie:%20a=1":                 "/",
		"//evil.example/x?tab=a":                     "/",
		"/projects/p1?next=\\evil.example":           "/",
		"/projects/p1?next=/\\evil.example":          "/",
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("%s: protected handler reached without a session", r.URL.RequestURI())
	})

	t.Run("session returnTo", func(t *testing.T) {
		ws := newTestWebServer(t, WebServerConfig{SessionSecret: "test-session-secret-for-return-path-query-1234"})
		h := ws.sessionAuthMiddleware(next)
		for target, want := range cases {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("Accept", "text/html")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			require.Equal(t, http.StatusFound, rec.Code, target)
			assert.Equal(t, "/auth/login", rec.Header().Get("Location"), target)

			cookie := sessionCookieOf(rec)
			require.NotNil(t, cookie, target)
			sess, err := ws.sessionStore.Get(withCookies(httptest.NewRequest(http.MethodGet, "/", nil), cookie), webSessionName)
			require.NoError(t, err, target)
			assert.Equal(t, want, sess.Values[sessKeyReturnTo], target)
		}
	})

	t.Run("dev sign-in login returnTo", func(t *testing.T) {
		ws := newDevAuthWebServer(t)
		configureWebGitHubOAuth(ws)
		h := ws.sessionAuthMiddleware(next)
		for target, want := range cases {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("Accept", "text/html")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			wantLocation := "/login"
			if want != "/" {
				wantLocation = "/login?" + url.Values{"returnTo": {want}}.Encode()
			}
			require.Equal(t, http.StatusFound, rec.Code, target)
			assert.Equal(t, wantLocation, rec.Header().Get("Location"), target)
			assert.Nil(t, sessionCookieOf(rec), target)
		}
	})
}

// The returnTo carried in the redirect is a path on this server only; an
// off-site, absolute or sign-in path is never echoed. Without a web OAuth
// provider, or in proxy mode, the redirect is /auth/login.
func TestNoSessionLoginLocation(t *testing.T) {
	ws := newDevAuthWebServer(t)
	configureWebGitHubOAuth(ws)
	for in, want := range map[string]string{
		"/projects/p1":              "/login?returnTo=%2Fprojects%2Fp1",
		"/projects/p1?tab=agents":   "/login?returnTo=%2Fprojects%2Fp1%3Ftab%3Dagents",
		"/":                         "/login",
		"":                          "/login",
		"//evil.example/x":          "/login",
		"/\\evil.example":           "/login",
		"https://evil.example/x":    "/login",
		"evil.example":              "/login",
		"/ok\r\nSet-Cookie: x=1":    "/login",
		devSignInPath + "?code=abc": "/login",
	} {
		assert.Equal(t, want, ws.noSessionLoginLocation(in), in)
	}

	assert.Equal(t, "/auth/login", newDevAuthWebServer(t).noSessionLoginLocation("/projects/p1"), "no OAuth provider")

	proxy := newDevAuthWebServer(t, func(c *WebServerConfig) { c.AuthMode = "proxy" })
	configureWebGitHubOAuth(proxy)
	assert.Equal(t, "/auth/login", proxy.noSessionLoginLocation("/projects/p1"), "proxy mode")
}

// Picking a provider on the sign-in page stores its returnTo for the OAuth
// callback, limited to a path on this server.
func TestOAuthLogin_ProviderStoresLocalReturnTo(t *testing.T) {
	ws := newDevAuthWebServer(t)
	configureWebGitHubOAuth(ws)
	h := ws.Handler()

	for returnTo, want := range map[string]string{
		"/projects/p1/agents/a1":  "/projects/p1/agents/a1",
		"https://evil.example/x":  "/",
		"//evil.example/x":        "/",
		"/%2f%2fevil.example/x":   "/",
		"/%5cevil.example/x":      "/",
		"javascript:alert(1)":     "/",
		devSignInPath + "?code=a": "/",
	} {
		req := httptest.NewRequest(http.MethodGet, "/auth/login/github?returnTo="+url.QueryEscape(returnTo), nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusFound, rec.Code, returnTo)
		assert.True(t, strings.HasPrefix(rec.Header().Get("Location"), "https://github.com/login/oauth/authorize?"), rec.Header().Get("Location"))

		cookie := sessionCookieOf(rec)
		require.NotNil(t, cookie, returnTo)
		sess, err := ws.sessionStore.Get(withCookies(httptest.NewRequest(http.MethodGet, "/", nil), cookie), webSessionName)
		require.NoError(t, err)
		assert.Equal(t, want, sess.Values[sessKeyReturnTo], returnTo)
	}
}

// GET /auth/dev-signin renders a minimal zero-JS confirmation page without
// consuming the code: repeated GETs (including link-preview bot user agents)
// and HEAD leave the code valid for a subsequent POST, which redeems it once.
func TestDevSignIn_GetConfirmPageDoesNotConsume(t *testing.T) {
	e := newDevSignInEnv(t)
	launch := e.mintCode(t)
	path := launch.SignInPath + "&next=" + url.QueryEscape("/projects")

	const wantCSP = "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

	for i, ua := range []string{"Slackbot-LinkExpanding 1.0 (+https://api.slack.com/robots)", "Mozilla/5.0"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("User-Agent", ua)
		rec := e.serve(req)
		require.Equal(t, http.StatusOK, rec.Code, "GET #%d (%s): %s", i+1, ua, rec.Body.String())
		assert.Equal(t, "text/html; charset=utf-8", rec.Header().Get("Content-Type"))
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
		assert.Equal(t, wantCSP, rec.Header().Get("Content-Security-Policy"))
		assert.Equal(t, "noindex, nofollow", rec.Header().Get("X-Robots-Tag"))
		assert.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
		assert.Nil(t, sessionCookieOf(rec), "GET must never set a session cookie")

		body := rec.Body.String()
		assert.Contains(t, body, `<form method="POST" action="/auth/dev-signin">`)
		assert.Contains(t, body, `<input type="hidden" name="code" value="`+launch.Code+`">`)
		assert.Contains(t, body, `<input type="hidden" name="next" value="/projects">`)
		assert.Contains(t, body, "Continue to sign in")
		assert.NotContains(t, strings.ToLower(body), "<script")
	}

	// HEAD also does not consume.
	headRec := e.serve(httptest.NewRequest(http.MethodHead, path, nil))
	assert.Equal(t, http.StatusMethodNotAllowed, headRec.Code)
	assert.Nil(t, sessionCookieOf(headRec))

	// POST now consumes once and signs in.
	postRec := e.signIn(path)
	require.Equal(t, http.StatusSeeOther, postRec.Code, postRec.Body.String())
	assert.Equal(t, "/projects", postRec.Header().Get("Location"))
	sess := sessionCookieOf(postRec)
	require.NotNil(t, sess)
	assert.True(t, sess.HttpOnly)
	assert.Equal(t, http.SameSiteStrictMode, sess.SameSite)

	// After POST consumption, both GET and POST refuse with 401.
	getAfter := e.signInPage(path)
	assert.Equal(t, http.StatusUnauthorized, getAfter.Code)
	assert.Contains(t, getAfter.Body.String(), "already used or it has expired")
	assert.Equal(t, "no-store", getAfter.Header().Get("Cache-Control"))
	assert.Equal(t, "no-referrer", getAfter.Header().Get("Referrer-Policy"))
	assert.Nil(t, sessionCookieOf(getAfter))

	postAfter := e.signIn(path)
	assert.Equal(t, http.StatusUnauthorized, postAfter.Code)
	assert.Contains(t, postAfter.Body.String(), "already used or it has expired")
	assert.Nil(t, sessionCookieOf(postAfter))
}

// GET /auth/dev-signin refuses missing, unknown, tampered, and expired codes
// immediately without rendering the confirm form or affecting valid codes.
func TestDevSignIn_GetInvalidAndExpiredRefused(t *testing.T) {
	e := newDevSignInEnv(t)
	now := time.Now()
	e.ws.devSignIn.now = func() time.Time { return now }

	valid := e.mintCode(t)
	for _, path := range []string{
		devSignInPath,
		devSignInPath + "?code=",
		devSignInPath + "?code=not-a-code",
		devSignInPath + "?code=" + url.QueryEscape(valid.Code+"x"),
	} {
		rec := e.signInPage(path)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, path)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"), path)
		assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"), path)
		assert.NotContains(t, rec.Body.String(), "<form", path)
		assert.Nil(t, sessionCookieOf(rec), path)
	}

	// Valid code still renders confirm page.
	assert.Equal(t, http.StatusOK, e.signInPage(valid.SignInPath).Code)

	// Once expired, GET refuses with 401.
	now = now.Add(devSignInCodeTTL)
	rec := e.signInPage(valid.SignInPath)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Body.String(), "already used or it has expired")
	assert.NotContains(t, rec.Body.String(), "<form")
	assert.Nil(t, sessionCookieOf(rec))
}

// Cross-origin, same-site, sandboxed (Origin: null), and missing-origin POSTs
// to /auth/dev-signin are refused with 403 before consuming the code.
func TestDevSignIn_PostOriginCheckRefusesWithoutConsuming(t *testing.T) {
	e := newDevSignInEnv(t)
	launch := e.mintCode(t)

	refusedCases := []struct {
		name    string
		headers map[string]string
	}{
		{"cross-site sec-fetch and evil origin", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}},
		{"cross-site sec-fetch with matching origin", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "http://example.com"}},
		{"cross-site sec-fetch with null origin (sandboxed iframe)", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "null"}},
		{"same-site sec-fetch", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "http://sub.example.com"}},
		{"same-site sec-fetch with null origin", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "null"}},
		{"same-site sec-fetch without origin", map[string]string{"Sec-Fetch-Site": "same-site"}},
		{"evil origin without sec-fetch", map[string]string{"Origin": "https://evil.example"}},
		{"null origin without sec-fetch", map[string]string{"Origin": "null"}},
		{"missing origin and sec-fetch", map[string]string{}},
		{"same-origin sec-fetch with evil origin", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://evil.example"}},
		{"unrecognized sec-fetch with matching origin", map[string]string{"Sec-Fetch-Site": "weird", "Origin": "http://example.com"}},
	}

	for _, tc := range refusedCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := e.signInPost(launch.Code, "/", tc.headers)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
			assert.Nil(t, sessionCookieOf(rec))
		})
	}

	// None of the refused POSTs consumed the code; a same-origin POST with
	// Origin: null (what browsers send from a Referrer-Policy: no-referrer
	// confirm page) still succeeds.
	okRec := e.signInPost(launch.Code, "/", map[string]string{
		"Origin":         "null",
		"Sec-Fetch-Site": "same-origin",
	})
	require.Equal(t, http.StatusSeeOther, okRec.Code, okRec.Body.String())
	assert.NotNil(t, sessionCookieOf(okRec))
}

// TLS-terminating tunnels (https Origin matching Host) and configured BaseURL
// work for same-origin POSTs, while scheme downgrades against https BaseURL
// are refused.
func TestDevSignIn_PostOriginMatchesTunnelAndBaseURL(t *testing.T) {
	t.Run("tls tunnel matching host", func(t *testing.T) {
		e := newDevSignInEnv(t)
		launch := e.mintCode(t)
		form := url.Values{"code": {launch.Code}, "next": {"/"}}
		req := httptest.NewRequest(http.MethodPost, devSignInPath, strings.NewReader(form.Encode()))
		req.Host = "try.example.com"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://try.example.com")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := e.serve(req)
		require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
		assert.NotNil(t, sessionCookieOf(rec))
	})

	t.Run("configured https BaseURL allows exact match and refuses http downgrade", func(t *testing.T) {
		e := newDevSignInEnv(t, func(cfg *WebServerConfig) {
			cfg.BaseURL = "https://try.example.com"
		})
		launch := e.mintCode(t)

		// HTTP downgrade refused without consuming.
		form := url.Values{"code": {launch.Code}, "next": {"/"}}
		bad := httptest.NewRequest(http.MethodPost, devSignInPath, strings.NewReader(form.Encode()))
		bad.Host = "127.0.0.1:8080"
		bad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		bad.Header.Set("Origin", "http://try.example.com")
		bad.Header.Set("Sec-Fetch-Site", "same-origin")
		badRec := e.serve(bad)
		assert.Equal(t, http.StatusForbidden, badRec.Code)
		assert.Nil(t, sessionCookieOf(badRec))

		// Exact HTTPS BaseURL match succeeds.
		good := httptest.NewRequest(http.MethodPost, devSignInPath, strings.NewReader(form.Encode()))
		good.Host = "127.0.0.1:8080"
		good.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		good.Header.Set("Origin", "https://try.example.com")
		good.Header.Set("Sec-Fetch-Site", "same-origin")
		goodRec := e.serve(good)
		require.Equal(t, http.StatusSeeOther, goodRec.Code, goodRec.Body.String())
		assert.NotNil(t, sessionCookieOf(goodRec))
	})
}

// POST /auth/dev-signin reads the code from the form body only, never from
// query parameters.
func TestDevSignIn_PostIgnoresQueryCode(t *testing.T) {
	e := newDevSignInEnv(t)
	launch := e.mintCode(t)

	req := httptest.NewRequest(http.MethodPost, launch.SignInPath, strings.NewReader(""))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := e.serve(req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Nil(t, sessionCookieOf(rec))

	// Code is still unconsumed and redeemable via form body.
	okRec := e.signIn(launch.SignInPath)
	require.Equal(t, http.StatusSeeOther, okRec.Code)
	assert.NotNil(t, sessionCookieOf(okRec))
}

// POST /auth/dev-signin rejects form bodies larger than devSignInMaxBody (4 KiB)
// with 400 Bad Request before consuming the code.
func TestDevSignIn_PostRejectsOversizedBodyWithoutConsuming(t *testing.T) {
	e := newDevSignInEnv(t)
	launch := e.mintCode(t)

	form := url.Values{
		"code": {launch.Code},
		"pad":  {strings.Repeat("a", devSignInMaxBody+1024)},
	}
	req := httptest.NewRequest(http.MethodPost, devSignInPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := e.serve(req)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
	assert.Nil(t, sessionCookieOf(rec))

	// Oversized POST did not consume the code; a normal POST still redeems it.
	okRec := e.signIn(launch.SignInPath)
	require.Equal(t, http.StatusSeeOther, okRec.Code, okRec.Body.String())
	assert.NotNil(t, sessionCookieOf(okRec))
}

// Open-redirect attempts on next are neutralized on both the GET confirm page
// hidden field and the POST redirect, and special characters in next are HTML
// escaped on the confirm page.
func TestDevSignIn_OpenRedirectAndEscapingOnConfirmPage(t *testing.T) {
	e := newDevSignInEnv(t)
	launch := e.mintCode(t)

	for _, badNext := range []string{"https://evil.example/", "//evil.example/", "/\\evil.example", "/%2f%2fevil.example/", "/%5cevil.example", "javascript:alert(1)", devSignInPath + "?code=x"} {
		rec := e.signInPage(launch.SignInPath + "&next=" + url.QueryEscape(badNext))
		require.Equal(t, http.StatusOK, rec.Code, badNext)
		body := rec.Body.String()
		assert.Contains(t, body, `<input type="hidden" name="next" value="/">`, badNext)
		assert.NotContains(t, body, "evil.example", badNext)
	}

	// Special characters in a valid local next path are HTML-escaped.
	xssNext := `/projects?a=1&b="><script>alert(1)</script>`
	rec := e.signInPage(launch.SignInPath + "&next=" + url.QueryEscape(xssNext))
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.NotContains(t, body, "<script>alert(1)</script>")
	assert.Contains(t, body, "&lt;script&gt;")

	// Open-redirect attempt on POST is also neutralized to "/".
	postRec := e.signInPost(launch.Code, "https://evil.example/", map[string]string{
		"Origin":         "http://example.com",
		"Sec-Fetch-Site": "same-origin",
	})
	require.Equal(t, http.StatusSeeOther, postRec.Code)
	assert.Equal(t, "/", postRec.Header().Get("Location"))
}

// Outside dev sign-in, an OAuth server stores the return path in the
// session cookie and redirects to /auth/login. Only a path on this server
// is stored; any other value is stored as /.
func TestLoginRedirect_OAuthWithoutDevAuthUsesSessionReturnPath(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	configureWebGitHubOAuth(ws)
	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)
	ws.MountHubAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), func(context.Context) error { return nil })
	h := ws.Handler()

	for path, want := range map[string]string{
		"/projects/p1/agents/a1":                                  "/projects/p1/agents/a1",
		"/api/v1/agents/a1/ports/8080/proxy/?tab=x":               "/api/v1/agents/a1/ports/8080/proxy/?tab=x",
		"//evil.example/x":                                        "/",
		"/api/v1/agents/a1/ports/8080/proxy/?next=\\evil.example": "/",
	} {
		page := httptest.NewRequest(http.MethodGet, path, nil)
		page.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, page)
		assert.Equal(t, http.StatusFound, rec.Code, path)
		assert.Equal(t, "/auth/login", rec.Header().Get("Location"), path)

		cookie := sessionCookieOf(rec)
		require.NotNil(t, cookie, path)
		sess, err := ws.sessionStore.Get(withCookies(httptest.NewRequest(http.MethodGet, "/", nil), cookie), webSessionName)
		require.NoError(t, err)
		assert.Equal(t, want, sess.Values[sessKeyReturnTo], path)
	}
}

// Both /auth/login?returnTo= and /auth/login/?returnTo= reach handleOAuthLogin
// directly without a trailing-slash redirect, store the return path only when
// it is a path on this server (and / otherwise), and redirect to /login.
func TestOAuthLogin_ProviderlessStoresLocalReturnTo(t *testing.T) {
	ws := newTestWebServer(t, WebServerConfig{})
	h := ws.Handler()

	for _, basePath := range []string{"/auth/login", "/auth/login/"} {
		for returnTo, want := range map[string]string{
			"/projects/p1/agents/a1":  "/projects/p1/agents/a1",
			"/projects/p1?tab=agents": "/projects/p1?tab=agents",
			"https://evil.example/x":  "/",
			"//evil.example/x":        "/",
			"/\\evil.example/x":       "/",
			"/%2f%2fevil.example/x":   "/",
			"/%5cevil.example/x":      "/",
			"/\t/evil.example/x":      "/",
			"javascript:alert(1)":     "/",
			"evil.example/x":          "/",
		} {
			query := "?returnTo=" + url.QueryEscape(returnTo)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, basePath+query, nil))
			require.Equal(t, http.StatusFound, rec.Code, "%s%s", basePath, query)
			assert.Equal(t, "/login", rec.Header().Get("Location"), "%s%s", basePath, query)

			cookie := sessionCookieOf(rec)
			require.NotNil(t, cookie, "%s%s", basePath, query)
			sess, err := ws.sessionStore.Get(withCookies(httptest.NewRequest(http.MethodGet, "/", nil), cookie), webSessionName)
			require.NoError(t, err)
			assert.Equal(t, want, sess.Values[sessKeyReturnTo], "%s%s", basePath, query)
		}
	}
}
