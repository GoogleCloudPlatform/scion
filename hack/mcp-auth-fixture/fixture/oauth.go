package fixture

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	sessionCookieName   = "mcp_fixture_session"
	loginCSRFCookieName = "mcp_fixture_login_csrf"
)

type protectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

type authServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	ScopesSupported                   []string `json:"scopes_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
}

func (f *Fixture) handleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	meta := protectedResourceMetadata{
		Resource:               f.cfg.Resource(),
		AuthorizationServers:   []string{f.cfg.Issuer()},
		ScopesSupported:        []string{DefaultScope},
		BearerMethodsSupported: []string{"header"},
	}
	writeJSONNoStore(w, http.StatusOK, meta)
}

func (f *Fixture) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	meta := authServerMetadata{
		Issuer:                            f.cfg.Issuer(),
		AuthorizationEndpoint:             f.cfg.Issuer() + "/authorize",
		TokenEndpoint:                     f.cfg.Issuer() + "/token",
		ResponseTypesSupported:            []string{"code"},
		GrantTypesSupported:               []string{"authorization_code"},
		CodeChallengeMethodsSupported:     []string{"S256"},
		ScopesSupported:                   []string{DefaultScope},
		TokenEndpointAuthMethodsSupported: []string{"none"},
	}
	writeJSONNoStore(w, http.StatusOK, meta)
}

func (f *Fixture) validateAuthorizeQuery(q url.Values) (authRequest, string, error) {
	clientID := q.Get("client_id")
	if clientID != f.cfg.ClientID {
		return authRequest{}, "invalid_client", errors.New("unknown or mismatched client_id")
	}
	redirectURI := q.Get("redirect_uri")
	if redirectURI != f.cfg.RedirectURI() {
		return authRequest{}, "invalid_request", errors.New("redirect_uri does not match preregistered callback")
	}
	responseType := q.Get("response_type")
	if responseType != "code" {
		return authRequest{}, "unsupported_response_type", errors.New("response_type must be code")
	}
	resource := q.Get("resource")
	if resource != f.cfg.Resource() {
		return authRequest{}, "invalid_target", errors.New("resource does not match protected MCP resource")
	}
	scope := strings.TrimSpace(q.Get("scope"))
	if scope != DefaultScope {
		return authRequest{}, "invalid_scope", errors.New("scope must be exactly " + DefaultScope)
	}
	method := q.Get("code_challenge_method")
	if method != "S256" {
		return authRequest{}, "invalid_request", errors.New("code_challenge_method must be S256")
	}
	challenge := q.Get("code_challenge")
	if !isValidS256Challenge(challenge) {
		return authRequest{}, "invalid_request", errors.New("code_challenge must be a valid S256 base64url digest")
	}
	state := q.Get("state")
	if strings.TrimSpace(state) == "" {
		return authRequest{}, "invalid_request", errors.New("state must be non-empty")
	}
	return authRequest{
		ClientID:            clientID,
		RedirectURI:         redirectURI,
		Resource:            resource,
		Scope:               scope,
		CodeChallenge:       challenge,
		CodeChallengeMethod: method,
		State:               state,
	}, "", nil
}

func isValidS256Challenge(s string) bool {
	if len(s) != 43 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil && len(raw) == 32
}

func (f *Fixture) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	setAuthSecurityHeaders(w)
	if r.Method != http.MethodGet {
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "GET required")
		return
	}

	req, errCode, err := f.validateAuthorizeQuery(r.URL.Query())
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, errCode, err.Error())
		return
	}

	loginCSRF, err := randomToken(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	req.LoginCSRF = loginCSRF

	now := f.cfg.Clock()
	reqID, err := f.store.createAuthRequest(req, now)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if sess, ok := f.sessionFromRequest(r, now); ok {
		f.renderConsentPage(w, http.StatusOK, reqID, &req, sess)
		return
	}

	f.setCookie(w, loginCSRFCookieName, loginCSRF, int(DefaultAuthReqTTL.Seconds()))
	f.renderLoginPage(w, http.StatusOK, reqID, loginCSRF, "")
}

func (f *Fixture) handleLogin(w http.ResponseWriter, r *http.Request) {
	setAuthSecurityHeaders(w)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	reqID := r.PostForm.Get("req")
	formCSRF := r.PostForm.Get("csrf_token")
	now := f.cfg.Clock()

	authReq, ok := f.store.getAuthRequest(reqID, now)
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "authorization request expired or unknown")
		return
	}

	csrfCookie, err := r.Cookie(loginCSRFCookieName)
	if err != nil ||
		subtle.ConstantTimeCompare([]byte(csrfCookie.Value), []byte(authReq.LoginCSRF)) != 1 ||
		subtle.ConstantTimeCompare([]byte(formCSRF), []byte(authReq.LoginCSRF)) != 1 {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}

	username := strings.TrimSpace(r.PostForm.Get("username"))
	password := r.PostForm.Get("password")
	subject, ok := f.store.authenticateUser(username, password)
	if !ok {
		f.renderLoginPage(w, http.StatusUnauthorized, reqID, authReq.LoginCSRF, "Invalid synthetic user credentials.")
		return
	}

	sessID, _, err := f.store.createSession(username, subject, now)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	f.clearCookie(w, loginCSRFCookieName)
	f.setCookie(w, sessionCookieName, sessID, int(DefaultSessionTTL.Seconds()))
	http.Redirect(w, r, f.cfg.Issuer()+"/consent?req="+url.QueryEscape(reqID), http.StatusSeeOther)
}

func (f *Fixture) handleConsent(w http.ResponseWriter, r *http.Request) {
	setAuthSecurityHeaders(w)
	now := f.cfg.Clock()

	switch r.Method {
	case http.MethodGet:
		reqID := r.URL.Query().Get("req")
		authReq, ok := f.store.getAuthRequest(reqID, now)
		if !ok {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "authorization request expired or unknown")
			return
		}
		sess, ok := f.sessionFromRequest(r, now)
		if !ok {
			f.setCookie(w, loginCSRFCookieName, authReq.LoginCSRF, int(DefaultAuthReqTTL.Seconds()))
			f.renderLoginPage(w, http.StatusOK, reqID, authReq.LoginCSRF, "")
			return
		}
		f.renderConsentPage(w, http.StatusOK, reqID, authReq, sess)

	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		sess, ok := f.sessionFromRequest(r, now)
		if !ok {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		formCSRF := r.PostForm.Get("csrf_token")
		if subtle.ConstantTimeCompare([]byte(formCSRF), []byte(sess.CSRFToken)) != 1 {
			http.Error(w, "invalid CSRF token", http.StatusForbidden)
			return
		}
		reqID := r.PostForm.Get("req")
		authReq, ok := f.store.consumeAuthRequest(reqID, now)
		if !ok {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "authorization request expired or already used")
			return
		}

		decision := r.PostForm.Get("decision")
		switch decision {
		case "deny":
			redir := buildCallbackRedirect(authReq.RedirectURI, url.Values{
				"error":             {"access_denied"},
				"error_description": {"user denied authorization"},
				"state":             {authReq.State},
			})
			http.Redirect(w, r, redir, http.StatusFound)

		case "approve":
			code, err := f.store.issueAuthCode(authCode{
				Subject:       sess.Subject,
				ClientID:      authReq.ClientID,
				RedirectURI:   authReq.RedirectURI,
				Resource:      authReq.Resource,
				Scope:         authReq.Scope,
				CodeChallenge: authReq.CodeChallenge,
			}, f.cfg.CodeTTL, now)
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			redir := buildCallbackRedirect(authReq.RedirectURI, url.Values{
				"code":  {code},
				"state": {authReq.State},
			})
			http.Redirect(w, r, redir, http.StatusFound)

		default:
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "decision must be approve or deny")
		}

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (f *Fixture) handleLogout(w http.ResponseWriter, r *http.Request) {
	setAuthSecurityHeaders(w)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	now := f.cfg.Clock()
	sess, ok := f.sessionFromRequest(r, now)
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf_token")), []byte(sess.CSRFToken)) != 1 {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	if c, err := r.Cookie(sessionCookieName); err == nil {
		f.store.deleteSession(c.Value)
	}
	f.clearCookie(w, sessionCookieName)

	reqID := r.PostForm.Get("req")
	if authReq, ok := f.store.getAuthRequest(reqID, now); ok {
		f.setCookie(w, loginCSRFCookieName, authReq.LoginCSRF, int(DefaultAuthReqTTL.Seconds()))
		f.renderLoginPage(w, http.StatusOK, reqID, authReq.LoginCSRF, "Signed out. Sign in with another synthetic account.")
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("signed out"))
}

func (f *Fixture) handleToken(w http.ResponseWriter, r *http.Request) {
	setAuthSecurityHeaders(w)
	if r.Method != http.MethodPost {
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST required")
		return
	}
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	grantType := r.PostForm.Get("grant_type")
	if grantType != "authorization_code" {
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code grant is supported")
		return
	}

	code := r.PostForm.Get("code")
	clientID := r.PostForm.Get("client_id")
	redirectURI := r.PostForm.Get("redirect_uri")
	resource := r.PostForm.Get("resource")
	codeVerifier := r.PostForm.Get("code_verifier")

	tok, scope, expiresIn, err := f.store.redeemAuthCode(
		code, clientID, redirectURI, resource, codeVerifier,
		f.cfg.TokenTTL, f.cfg.Clock(),
	)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code invalid, expired, replayed, or mismatched")
		return
	}

	writeJSONNoStore(w, http.StatusOK, map[string]any{
		"access_token": tok,
		"token_type":   "Bearer",
		"expires_in":   expiresIn,
		"scope":        scope,
	})
}

func (f *Fixture) sessionFromRequest(r *http.Request, now time.Time) (*browserSession, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return nil, false
	}
	return f.store.getSession(c.Value, now)
}

func (f *Fixture) cookiePath() string {
	bp := f.cfg.BasePath()
	if bp == "" {
		return "/auth"
	}
	return bp + "/auth"
}

func (f *Fixture) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     f.cookiePath(),
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   *f.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}

func (f *Fixture) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     f.cookiePath(),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   *f.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}

func buildCallbackRedirect(redirectURI string, params url.Values) string {
	u, _ := url.Parse(redirectURI)
	q := u.Query()
	for k, vals := range params {
		for _, v := range vals {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func setAuthSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func writeJSONNoStore(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeOAuthError(w http.ResponseWriter, status int, errCode, desc string) {
	writeJSONNoStore(w, status, map[string]string{
		"error":             errCode,
		"error_description": desc,
	})
}

type loginPageData struct {
	ActionURL string
	ReqID     string
	CSRFToken string
	Error     string
	RunID     string
}

type consentPageData struct {
	ConsentURL  string
	LogoutURL   string
	ReqID       string
	CSRFToken   string
	Username    string
	Subject     string
	ClientID    string
	Resource    string
	Scope       string
	RedirectURI string
	RunID       string
}

var loginTmpl = template.Must(template.New("login").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>MCP Auth Fixture — Synthetic Sign In</title>
  <style>
    body { font-family: system-ui, sans-serif; max-width: 440px; margin: 3rem auto; padding: 0 1rem; }
    .card { border: 1px solid #ccc; border-radius: 8px; padding: 1.5rem; }
    .err { color: #b00020; margin-bottom: 1rem; }
    label { display: block; margin-top: 0.75rem; font-weight: 600; }
    input[type=text], input[type=password] { width: 100%; padding: 0.5rem; margin-top: 0.25rem; box-sizing: border-box; }
    button { margin-top: 1rem; padding: 0.6rem 1.2rem; cursor: pointer; }
    .meta { color: #555; font-size: 0.85rem; }
  </style>
</head>
<body>
  <div class="card">
    <h1>Synthetic Test Sign In</h1>
    <p class="meta">Self-hosted OAuth 2.1 test fixture (run <code>{{.RunID}}</code>).</p>
    {{if .Error}}<p class="err">{{.Error}}</p>{{end}}
    <form method="POST" action="{{.ActionURL}}">
      <input type="hidden" name="req" value="{{.ReqID}}">
      <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
      <label for="username">Synthetic Username</label>
      <input id="username" name="username" type="text" autocomplete="username" required>
      <label for="password">Run-Generated Password</label>
      <input id="password" name="password" type="password" autocomplete="current-password" required>
      <button type="submit">Sign In</button>
    </form>
  </div>
</body>
</html>
`))

var consentTmpl = template.Must(template.New("consent").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>MCP Auth Fixture — Authorize Client</title>
  <style>
    body { font-family: system-ui, sans-serif; max-width: 520px; margin: 3rem auto; padding: 0 1rem; }
    .card { border: 1px solid #ccc; border-radius: 8px; padding: 1.5rem; }
    dt { font-weight: 600; margin-top: 0.5rem; }
    dd { margin: 0.15rem 0 0.5rem 0; font-family: monospace; word-break: break-all; }
    .actions { display: flex; gap: 0.75rem; margin-top: 1.25rem; }
    button { padding: 0.6rem 1.2rem; cursor: pointer; }
    .meta { color: #555; font-size: 0.85rem; }
  </style>
</head>
<body>
  <div class="card">
    <h1>Authorize MCP Client</h1>
    <p class="meta">Signed in as <strong>{{.Username}}</strong> (<code>{{.Subject}}</code>) — run <code>{{.RunID}}</code>.</p>
    <dl>
      <dt>Client</dt><dd>{{.ClientID}}</dd>
      <dt>Resource</dt><dd>{{.Resource}}</dd>
      <dt>Scope</dt><dd>{{.Scope}}</dd>
      <dt>Redirect URI</dt><dd>{{.RedirectURI}}</dd>
    </dl>
    <form method="POST" action="{{.ConsentURL}}">
      <input type="hidden" name="req" value="{{.ReqID}}">
      <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
      <div class="actions">
        <button type="submit" name="decision" value="approve">Approve</button>
        <button type="submit" name="decision" value="deny">Deny</button>
      </div>
    </form>
    <form method="POST" action="{{.LogoutURL}}" style="margin-top: 1rem;">
      <input type="hidden" name="req" value="{{.ReqID}}">
      <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
      <button type="submit">Sign out / switch user</button>
    </form>
  </div>
</body>
</html>
`))

func (f *Fixture) renderLoginPage(w http.ResponseWriter, status int, reqID, csrfToken, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = loginTmpl.Execute(w, loginPageData{
		ActionURL: f.cfg.Issuer() + "/login",
		ReqID:     reqID,
		CSRFToken: csrfToken,
		Error:     errMsg,
		RunID:     f.store.currentRunID(),
	})
}

func (f *Fixture) renderConsentPage(w http.ResponseWriter, status int, reqID string, req *authRequest, sess *browserSession) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = consentTmpl.Execute(w, consentPageData{
		ConsentURL:  f.cfg.Issuer() + "/consent",
		LogoutURL:   f.cfg.Issuer() + "/logout",
		ReqID:       reqID,
		CSRFToken:   sess.CSRFToken,
		Username:    sess.Username,
		Subject:     sess.Subject,
		ClientID:    req.ClientID,
		Resource:    req.Resource,
		Scope:       req.Scope,
		RedirectURI: req.RedirectURI,
		RunID:       f.store.currentRunID(),
	})
}
