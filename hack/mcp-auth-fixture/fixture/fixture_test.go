package fixture

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Now().UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func pkcePair(verifier string) (string, string) {
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

var hiddenInputRe = regexp.MustCompile(`name="([^"]+)"\s+value="([^"]*)"`)

func extractHiddenInputs(body string) map[string]string {
	out := make(map[string]string)
	for _, m := range hiddenInputRe.FindAllStringSubmatch(body, -1) {
		out[m[1]] = m[2]
	}
	return out
}

type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (b *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r2 := req.Clone(req.Context())
	if b.token != "" {
		r2.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.base.RoundTrip(r2)
}

func newTestClientNoRedirect(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// runOAuthFlow executes GET /auth/authorize -> POST /auth/login -> POST /auth/consent
// and returns the authorization code from the callback redirect.
func runOAuthFlow(
	t *testing.T,
	client *http.Client,
	baseURL string,
	cred SyntheticCredential,
	challenge string,
	state string,
	decision string,
) (redirectLoc *url.URL) {
	t.Helper()

	authURL := baseURL + "/auth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {DefaultClientID},
		"redirect_uri":          {"http://localhost:18541/callback"},
		"resource":              {baseURL + "/mcp"},
		"scope":                 {DefaultScope},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {state},
	}.Encode()

	resp, err := client.Get(authURL)
	if err != nil {
		t.Fatalf("GET authorize: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET authorize status = %d, want 200; body=%s", resp.StatusCode, string(bodyBytes))
	}

	fields := extractHiddenInputs(string(bodyBytes))
	reqID := fields["req"]
	csrf := fields["csrf_token"]
	if reqID == "" || csrf == "" {
		t.Fatalf("missing hidden req/csrf fields in authorize response")
	}

	// If not already logged in, submit login form.
	if strings.Contains(string(bodyBytes), "Synthetic Test Sign In") {
		loginResp, err := client.PostForm(baseURL+"/auth/login", url.Values{
			"req":        {reqID},
			"csrf_token": {csrf},
			"username":   {cred.Username},
			"password":   {cred.Password},
		})
		if err != nil {
			t.Fatalf("POST login: %v", err)
		}
		loginResp.Body.Close()
		if loginResp.StatusCode != http.StatusSeeOther {
			t.Fatalf("POST login status = %d, want 303", loginResp.StatusCode)
		}

		consentGet, err := client.Get(loginResp.Header.Get("Location"))
		if err != nil {
			t.Fatalf("GET consent: %v", err)
		}
		bodyBytes, _ = io.ReadAll(consentGet.Body)
		consentGet.Body.Close()
		if consentGet.StatusCode != http.StatusOK {
			t.Fatalf("GET consent status = %d, want 200", consentGet.StatusCode)
		}
		fields = extractHiddenInputs(string(bodyBytes))
		reqID = fields["req"]
		csrf = fields["csrf_token"]
	}

	consentResp, err := client.PostForm(baseURL+"/auth/consent", url.Values{
		"req":        {reqID},
		"csrf_token": {csrf},
		"decision":   {decision},
	})
	if err != nil {
		t.Fatalf("POST consent: %v", err)
	}
	consentResp.Body.Close()
	if consentResp.StatusCode != http.StatusFound {
		t.Fatalf("POST consent status = %d, want 302", consentResp.StatusCode)
	}
	loc, err := url.Parse(consentResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse consent redirect: %v", err)
	}
	return loc
}

func TestMetadataDiscovery_PrefixedHTTPSBaseURL(t *testing.T) {
	base := "https://ii2.example/run-prefix"
	fx, err := New(Config{
		BaseURL:      base,
		CallbackPort: 18541,
		RunID:        "run-meta-1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := fx.Handler()

	// Both prefixed and stripped well-known paths should work.
	for _, path := range []string{
		"/run-prefix/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
		var meta protectedResourceMetadata
		if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
			t.Fatalf("unmarshal resource metadata: %v", err)
		}
		if meta.Resource != base+"/mcp" {
			t.Errorf("resource = %q, want %q", meta.Resource, base+"/mcp")
		}
		if len(meta.AuthorizationServers) != 1 || meta.AuthorizationServers[0] != base+"/auth" {
			t.Errorf("authorization_servers = %v, want [%s/auth]", meta.AuthorizationServers, base)
		}
		if len(meta.ScopesSupported) != 1 || meta.ScopesSupported[0] != DefaultScope {
			t.Errorf("scopes_supported = %v, want [%s]", meta.ScopesSupported, DefaultScope)
		}
	}

	for _, path := range []string{
		"/run-prefix/.well-known/oauth-authorization-server/auth",
		"/.well-known/oauth-authorization-server/auth",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal AS metadata: %v", err)
		}
		if _, hasDCR := raw["registration_endpoint"]; hasDCR {
			t.Errorf("AS metadata must not advertise registration_endpoint")
		}
		var meta authServerMetadata
		_ = json.Unmarshal(rec.Body.Bytes(), &meta)
		if meta.Issuer != base+"/auth" {
			t.Errorf("issuer = %q, want %q", meta.Issuer, base+"/auth")
		}
		if meta.AuthorizationEndpoint != base+"/auth/authorize" {
			t.Errorf("authorization_endpoint = %q", meta.AuthorizationEndpoint)
		}
		if meta.TokenEndpoint != base+"/auth/token" {
			t.Errorf("token_endpoint = %q", meta.TokenEndpoint)
		}
		if len(meta.TokenEndpointAuthMethodsSupported) != 1 || meta.TokenEndpointAuthMethodsSupported[0] != "none" {
			t.Errorf("token_endpoint_auth_methods_supported = %v", meta.TokenEndpointAuthMethodsSupported)
		}
		if len(meta.CodeChallengeMethodsSupported) != 1 || meta.CodeChallengeMethodsSupported[0] != "S256" {
			t.Errorf("code_challenge_methods_supported = %v", meta.CodeChallengeMethodsSupported)
		}
	}

	// Verify cookies set for an https:// base URL carry Secure, HttpOnly, and SameSite=Lax.
	_, challenge := pkcePair("verifier-abcdefghijklmnopqrstuvwxyz0123456789-ABCDEF")
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {DefaultClientID},
		"redirect_uri":          {"http://localhost:18541/callback"},
		"resource":              {base + "/mcp"},
		"scope":                 {DefaultScope},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"state-xyz"},
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/run-prefix/auth/authorize?"+q.Encode(), nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET authorize status = %d, want 200", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected login CSRF cookie")
	}
	c := cookies[0]
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie attrs = Secure:%v HttpOnly:%v SameSite:%v, want Secure:true HttpOnly:true SameSite:Lax",
			c.Secure, c.HttpOnly, c.SameSite)
	}
}

func TestEndToEnd_HappyPath_And_SanitizedReceipts(t *testing.T) {
	tmpDir := t.TempDir()
	receiptsFile := filepath.Join(tmpDir, "receipts.jsonl")
	credsFile := filepath.Join(tmpDir, "credentials.json")
	clock := newFakeClock()

	var fx *Fixture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	var err error
	fx, err = New(Config{
		BaseURL:         srv.URL,
		CallbackPort:    18541,
		RunID:           "run-e2e-1",
		Clock:           clock.Now,
		ReceiptsFile:    receiptsFile,
		CredentialsFile: credsFile,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Verify credentials file permissions (0600) and contents.
	info, err := os.Stat(credsFile)
	if err != nil {
		t.Fatalf("stat credentials file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("credentials file mode = %o, want 0600", info.Mode().Perm())
	}

	// 1. Unauthenticated request to /mcp must return 401 with resource_metadata challenge.
	unauthResp, err := http.Post(srv.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if err != nil {
		t.Fatalf("unauth POST /mcp: %v", err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}
	wwwAuth := unauthResp.Header.Get("WWW-Authenticate")
	wantMeta := `resource_metadata="` + srv.URL + `/.well-known/oauth-protected-resource"`
	if !strings.Contains(wwwAuth, wantMeta) {
		t.Errorf("WWW-Authenticate = %q, want substring %q", wwwAuth, wantMeta)
	}

	// 2. Full browser OAuth 2.1 flow as synthetic user-a.
	creds := fx.SyntheticCredentials()
	if len(creds) != 2 {
		t.Fatalf("expected 2 synthetic users, got %d", len(creds))
	}
	userA := creds[0]

	verifier, challenge := pkcePair("e2e-verifier-0123456789-abcdefghijklmnopqrstuvwxyz")
	state := "state-e2e-123"
	browser := newTestClientNoRedirect(t)
	redir := runOAuthFlow(t, browser, srv.URL, userA, challenge, state, "approve")

	if redir.Scheme != "http" || redir.Host != "localhost:18541" || redir.Path != "/callback" {
		t.Fatalf("unexpected callback redirect: %s", redir.String())
	}
	if redir.Query().Get("state") != state {
		t.Fatalf("callback state = %q, want %q", redir.Query().Get("state"), state)
	}
	code := redir.Query().Get("code")
	if len(code) < 43 {
		t.Fatalf("authorization code too short (%d chars); must be >=256 bits", len(code))
	}

	// 3. Exchange code for access token.
	tokResp, err := http.PostForm(srv.URL+"/auth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {"http://localhost:18541/callback"},
		"client_id":     {DefaultClientID},
		"resource":      {srv.URL + "/mcp"},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatalf("POST /auth/token: %v", err)
	}
	defer tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(tokResp.Body)
		t.Fatalf("token status = %d, want 200; body=%s", tokResp.StatusCode, string(b))
	}
	var tokBody map[string]any
	if err := json.NewDecoder(tokResp.Body).Decode(&tokBody); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if _, hasRefresh := tokBody["refresh_token"]; hasRefresh {
		t.Errorf("initial fixture must not issue refresh_token")
	}
	accessToken, _ := tokBody["access_token"].(string)
	if len(accessToken) < 43 {
		t.Fatalf("access_token too short (%d chars); must be >=256 bits", len(accessToken))
	}
	if tokBody["token_type"] != "Bearer" || tokBody["scope"] != DefaultScope {
		t.Errorf("unexpected token metadata: %v", tokBody)
	}

	// 4. Connect with the official MCP Go SDK StreamableClientTransport.
	mcpHTTPClient := &http.Client{
		Transport: &bearerRoundTripper{
			base:  http.DefaultTransport,
			token: accessToken,
		},
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := mcpClient.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             srv.URL + "/mcp",
		HTTPClient:           mcpHTTPClient,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("MCP Connect: %v", err)
	}
	defer session.Close()

	// 5. tools/list must return ONLY auth_probe (read-only).
	toolsRes, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(toolsRes.Tools) != 1 || toolsRes.Tools[0].Name != "auth_probe" {
		t.Fatalf("ListTools = %+v, want only auth_probe", toolsRes.Tools)
	}
	if toolsRes.Tools[0].Annotations == nil || !toolsRes.Tools[0].Annotations.ReadOnlyHint {
		t.Errorf("auth_probe must have ReadOnlyHint=true")
	}

	// 6. tools/call auth_probe with non-secret random challenge.
	probeChallenge := "probe-nonce-9f8e7d6c"
	callRes, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "auth_probe",
		Arguments: map[string]any{"challenge": probeChallenge},
	})
	if err != nil {
		t.Fatalf("CallTool auth_probe: %v", err)
	}
	if callRes.IsError {
		t.Fatalf("CallTool returned tool error: %+v", callRes.Content)
	}
	if len(callRes.Content) == 0 {
		t.Fatalf("CallTool returned empty content")
	}
	txt, ok := callRes.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", callRes.Content[0])
	}
	var out AuthProbeOutput
	if err := json.Unmarshal([]byte(txt.Text), &out); err != nil {
		t.Fatalf("unmarshal auth_probe output: %v", err)
	}
	if out.Challenge != probeChallenge || out.Subject != userA.Subject || out.RunID != "run-e2e-1" {
		t.Errorf("auth_probe output = %+v, want challenge=%q subject=%q run_id=%q",
			out, probeChallenge, userA.Subject, "run-e2e-1")
	}

	// 7. Verify sanitized evidence receipts in memory, admin endpoint, and JSONL file.
	rawFileBytes, err := os.ReadFile(receiptsFile)
	if err != nil {
		t.Fatalf("read receipts file: %v", err)
	}
	rawFileText := string(rawFileBytes)

	// Ensure zero secret material leaked into receipts.
	for _, secret := range []string{accessToken, hashSecret(accessToken), code, verifier, userA.Password, "Bearer "} {
		if strings.Contains(rawFileText, secret) {
			t.Errorf("receipts file leaked sensitive value %q", secret)
		}
	}

	// Check admin endpoint returns matching receipts.
	adminRec := httptest.NewRecorder()
	fx.AdminHandler().ServeHTTP(adminRec, httptest.NewRequest(http.MethodGet, "/receipts", nil))
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin GET /receipts status = %d, want 200", adminRec.Code)
	}
	var adminPayload struct {
		RunID    string    `json:"run_id"`
		Receipts []Receipt `json:"receipts"`
	}
	if err := json.Unmarshal(adminRec.Body.Bytes(), &adminPayload); err != nil {
		t.Fatalf("decode admin receipts: %v", err)
	}

	seen := map[string]bool{}
	foundProbeReceipt := false
	for _, r := range adminPayload.Receipts {
		seen[r.Method+":"+r.Outcome] = true
		if r.Method == "tools/call" && r.Outcome == "ok" && r.Challenge == probeChallenge && r.Subject == userA.Subject && r.RunID == "run-e2e-1" {
			foundProbeReceipt = true
		}
	}
	for _, want := range []string{"http:POST:unauthorized", "initialize:ok", "tools/list:ok", "tools/call:ok"} {
		if !seen[want] {
			t.Errorf("missing expected receipt %q; got receipts: %+v", want, adminPayload.Receipts)
		}
	}
	if !foundProbeReceipt {
		t.Errorf("missing matching auth_probe receipt for subject=%q challenge=%q", userA.Subject, probeChallenge)
	}
}

func TestAuthorize_RejectsInvalidParameters(t *testing.T) {
	base := "http://127.0.0.1:18540"
	fx, err := New(Config{BaseURL: base, CallbackPort: 18541})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, validChallenge := pkcePair("valid-verifier-0123456789-abcdefghijklmnopqrstuvwxyz")

	validParams := func() url.Values {
		return url.Values{
			"response_type":         {"code"},
			"client_id":             {DefaultClientID},
			"redirect_uri":          {"http://localhost:18541/callback"},
			"resource":              {base + "/mcp"},
			"scope":                 {DefaultScope},
			"code_challenge":        {validChallenge},
			"code_challenge_method": {"S256"},
			"state":                 {"non-empty-state"},
		}
	}

	cases := []struct {
		name   string
		mutate func(url.Values)
	}{
		{"wrong_client_id", func(q url.Values) { q.Set("client_id", "other-client") }},
		{"wrong_redirect_uri", func(q url.Values) { q.Set("redirect_uri", "http://localhost:19999/callback") }},
		{"wrong_redirect_path", func(q url.Values) { q.Set("redirect_uri", "http://localhost:18541/other") }},
		{"wrong_resource", func(q url.Values) { q.Set("resource", base+"/other") }},
		{"missing_resource", func(q url.Values) { q.Del("resource") }},
		{"wrong_scope", func(q url.Values) { q.Set("scope", "admin:write") }},
		{"extra_scope", func(q url.Values) { q.Set("scope", "probe:read extra") }},
		{"plain_pkce", func(q url.Values) { q.Set("code_challenge_method", "plain") }},
		{"missing_pkce_method", func(q url.Values) { q.Del("code_challenge_method") }},
		{"short_challenge", func(q url.Values) { q.Set("code_challenge", "tooshort") }},
		{"empty_state", func(q url.Values) { q.Set("state", "") }},
		{"wrong_response_type", func(q url.Values) { q.Set("response_type", "token") }},
	}

	h := fx.Handler()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := validParams()
			tc.mutate(q)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/authorize?"+q.Encode(), nil))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Errorf("must not redirect on invalid authorize param, got Location=%q", loc)
			}
		})
	}
}

func TestAuthorize_ConsentDeny_And_CSRFProtection(t *testing.T) {
	var fx *Fixture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	var err error
	fx, err = New(Config{BaseURL: srv.URL, CallbackPort: 18541})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	userA := fx.SyntheticCredentials()[0]
	_, challenge := pkcePair("deny-verifier-0123456789-abcdefghijklmnopqrstuvwxyz")

	// 1. CSRF rejection on login.
	client := newTestClientNoRedirect(t)
	authURL := srv.URL + "/auth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {DefaultClientID},
		"redirect_uri":          {"http://localhost:18541/callback"},
		"resource":              {srv.URL + "/mcp"},
		"scope":                 {DefaultScope},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"state-csrf"},
	}.Encode()
	resp, err := client.Get(authURL)
	if err != nil {
		t.Fatalf("GET authorize: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	fields := extractHiddenInputs(string(body))

	badCSRFResp, err := client.PostForm(srv.URL+"/auth/login", url.Values{
		"req":        {fields["req"]},
		"csrf_token": {"wrong-csrf"},
		"username":   {userA.Username},
		"password":   {userA.Password},
	})
	if err != nil {
		t.Fatalf("POST login bad CSRF: %v", err)
	}
	badCSRFResp.Body.Close()
	if badCSRFResp.StatusCode != http.StatusForbidden {
		t.Errorf("login bad CSRF status = %d, want 403", badCSRFResp.StatusCode)
	}

	// 2. Wrong password returns 401.
	badPwResp, err := client.PostForm(srv.URL+"/auth/login", url.Values{
		"req":        {fields["req"]},
		"csrf_token": {fields["csrf_token"]},
		"username":   {userA.Username},
		"password":   {"wrong-password"},
	})
	if err != nil {
		t.Fatalf("POST login bad pw: %v", err)
	}
	badPwResp.Body.Close()
	if badPwResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("login bad password status = %d, want 401", badPwResp.StatusCode)
	}

	// 3. Valid login, then bad CSRF on consent -> 403.
	okLogin, err := client.PostForm(srv.URL+"/auth/login", url.Values{
		"req":        {fields["req"]},
		"csrf_token": {fields["csrf_token"]},
		"username":   {userA.Username},
		"password":   {userA.Password},
	})
	if err != nil {
		t.Fatalf("POST login: %v", err)
	}
	okLogin.Body.Close()
	if okLogin.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST login status = %d, want 303", okLogin.StatusCode)
	}

	badConsentCSRF, err := client.PostForm(srv.URL+"/auth/consent", url.Values{
		"req":        {fields["req"]},
		"csrf_token": {"forged-csrf"},
		"decision":   {"approve"},
	})
	if err != nil {
		t.Fatalf("POST consent bad CSRF: %v", err)
	}
	badConsentCSRF.Body.Close()
	if badConsentCSRF.StatusCode != http.StatusForbidden {
		t.Errorf("consent bad CSRF status = %d, want 403", badConsentCSRF.StatusCode)
	}

	// 4. Consent deny redirects with error=access_denied and no code.
	denyRedir := runOAuthFlow(t, client, srv.URL, userA, challenge, "state-deny-1", "deny")
	if denyRedir.Query().Get("error") != "access_denied" {
		t.Errorf("deny redirect error = %q, want access_denied", denyRedir.Query().Get("error"))
	}
	if denyRedir.Query().Get("code") != "" {
		t.Errorf("deny redirect must not include code")
	}
	if denyRedir.Query().Get("state") != "state-deny-1" {
		t.Errorf("deny redirect state = %q, want state-deny-1", denyRedir.Query().Get("state"))
	}
}

func TestToken_Validation_Replay_Concurrency_And_Expiry(t *testing.T) {
	clock := newFakeClock()
	var fx *Fixture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	var err error
	fx, err = New(Config{
		BaseURL:      srv.URL,
		CallbackPort: 18541,
		Clock:        clock.Now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	userA := fx.SyntheticCredentials()[0]
	verifier, challenge := pkcePair("token-verifier-0123456789-abcdefghijklmnopqrstuvwxyz")

	browser := newTestClientNoRedirect(t)
	redir := runOAuthFlow(t, browser, srv.URL, userA, challenge, "state-tok-1", "approve")
	code := redir.Query().Get("code")

	postToken := func(form url.Values) *http.Response {
		resp, err := http.PostForm(srv.URL+"/auth/token", form)
		if err != nil {
			t.Fatalf("POST /auth/token: %v", err)
		}
		return resp
	}

	// Negative checks before consumption: must fail AND leave code unconsumed.
	negCases := []struct {
		name string
		form url.Values
	}{
		{"wrong_client_id", url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"http://localhost:18541/callback"},
			"client_id": {"wrong-client"}, "code_verifier": {verifier},
		}},
		{"wrong_redirect_uri", url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"http://localhost:19999/callback"},
			"client_id": {DefaultClientID}, "code_verifier": {verifier},
		}},
		{"wrong_resource", url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"http://localhost:18541/callback"},
			"client_id": {DefaultClientID}, "resource": {srv.URL + "/wrong"}, "code_verifier": {verifier},
		}},
		{"wrong_verifier", url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"http://localhost:18541/callback"},
			"client_id": {DefaultClientID}, "code_verifier": {"wrong-verifier-0123456789-abcdefghijklmnopqrstuvwxyz"},
		}},
		{"unsupported_refresh_grant", url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"fake"},
		}},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := postToken(tc.form)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s status = %d, want 400", tc.name, resp.StatusCode)
			}
		})
	}

	// Concurrent redemption race: 16 goroutines race on the same valid code -> exactly 1 succeeds.
	const workers = 16
	var (
		succeeded   atomic.Int32
		failed      atomic.Int32
		issuedTokMu sync.Mutex
		issuedTok   string
		wg          sync.WaitGroup
	)
	wg.Add(workers)
	start := make(chan struct{})
	for range workers {
		go func() {
			defer wg.Done()
			<-start
			resp := postToken(url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"redirect_uri":  {"http://localhost:18541/callback"},
				"client_id":     {DefaultClientID},
				"code_verifier": {verifier},
			})
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var body map[string]any
				_ = json.NewDecoder(resp.Body).Decode(&body)
				issuedTokMu.Lock()
				issuedTok, _ = body["access_token"].(string)
				issuedTokMu.Unlock()
				succeeded.Add(1)
			} else {
				failed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if succeeded.Load() != 1 || failed.Load() != workers-1 {
		t.Fatalf("concurrent redemption: succeeded=%d failed=%d, want 1 and %d", succeeded.Load(), failed.Load(), workers-1)
	}

	// Replay attempt must fail and revoke previously issued access token.
	replayResp := postToken(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {"http://localhost:18541/callback"},
		"client_id":     {DefaultClientID},
		"code_verifier": {verifier},
	})
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusBadRequest {
		t.Errorf("replay status = %d, want 400", replayResp.StatusCode)
	}

	// Previously issued token must now be rejected due to code replay revocation.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	req.Header.Set("Authorization", "Bearer "+issuedTok)
	req.Header.Set("Content-Type", "application/json")
	revokedResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("revoked token check: %v", err)
	}
	revokedResp.Body.Close()
	if revokedResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("replayed code's token status = %d, want 401", revokedResp.StatusCode)
	}

	// Expired code (>60s TTL) must fail.
	redir2 := runOAuthFlow(t, browser, srv.URL, userA, challenge, "state-exp-1", "approve")
	expCode := redir2.Query().Get("code")
	clock.Advance(61 * time.Second)
	expResp := postToken(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {expCode},
		"redirect_uri":  {"http://localhost:18541/callback"},
		"client_id":     {DefaultClientID},
		"code_verifier": {verifier},
	})
	expResp.Body.Close()
	if expResp.StatusCode != http.StatusBadRequest {
		t.Errorf("expired code status = %d, want 400", expResp.StatusCode)
	}
}

func TestMCP_AuthEnforcement_Expiry_Resource_Scope_And_ChallengeValidation(t *testing.T) {
	clock := newFakeClock()
	var fx *Fixture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	var err error
	fx, err = New(Config{
		BaseURL:      srv.URL,
		CallbackPort: 18541,
		Clock:        clock.Now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Wrong-resource token -> 401.
	wrongResTok, err := fx.store.issueCustomToken(accessToken{
		Subject:   "synth:user-a",
		ClientID:  DefaultClientID,
		Resource:  srv.URL + "/other-mcp",
		Scope:     DefaultScope,
		ExpiresAt: clock.Now().Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("issueCustomToken: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+wrongResTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("wrong resource request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong-resource status = %d, want 401", resp.StatusCode)
	}

	// Wrong-scope token -> 403 insufficient_scope with resource_metadata.
	wrongScopeTok, err := fx.store.issueCustomToken(accessToken{
		Subject:   "synth:user-a",
		ClientID:  DefaultClientID,
		Resource:  srv.URL + "/mcp",
		Scope:     "other:read",
		ExpiresAt: clock.Now().Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("issueCustomToken: %v", err)
	}
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+wrongScopeTok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("wrong scope request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("wrong-scope status = %d, want 403", resp.StatusCode)
	}
	wwwAuthScope := resp.Header.Get("WWW-Authenticate")
	if !strings.Contains(wwwAuthScope, "resource_metadata=") || !strings.Contains(wwwAuthScope, `scope="probe:read"`) {
		t.Errorf("wrong-scope WWW-Authenticate = %q, want resource_metadata and scope=\"probe:read\"", wwwAuthScope)
	}

	// Valid token: verify challenge validation (>64 chars, empty, unknown tool).
	validTok, err := fx.store.issueCustomToken(accessToken{
		Subject:   "synth:user-a",
		ClientID:  DefaultClientID,
		Resource:  srv.URL + "/mcp",
		Scope:     DefaultScope,
		ExpiresAt: clock.Now().Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("issueCustomToken: %v", err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := mcpClient.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: srv.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &bearerRoundTripper{base: http.DefaultTransport, token: validTok},
		},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("MCP Connect: %v", err)
	}
	defer session.Close()

	// Empty challenge -> tool error.
	resEmpty, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "auth_probe",
		Arguments: map[string]any{"challenge": ""},
	})
	if err == nil && !resEmpty.IsError {
		t.Errorf("expected error for empty challenge")
	}

	// >64 char challenge -> tool error.
	resLong, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "auth_probe",
		Arguments: map[string]any{"challenge": strings.Repeat("a", 65)},
	})
	if err == nil && !resLong.IsError {
		t.Errorf("expected error for >64 char challenge")
	}

	// Unknown tool -> protocol/call error.
	if _, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "mutating_tool",
		Arguments: map[string]any{},
	}); err == nil {
		t.Errorf("expected error for unknown tool")
	}

	// Advance clock past 5m TTL -> expired token must return 401.
	clock.Advance(5*time.Minute + time.Second)
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+validTok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("expired token request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expired token status = %d, want 401", resp.StatusCode)
	}
}

func TestWrongUserIsolation_And_Reset(t *testing.T) {
	tmpDir := t.TempDir()
	credsFile := filepath.Join(tmpDir, "credentials.json")
	clock := newFakeClock()

	var fx *Fixture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	var err error
	fx, err = New(Config{
		BaseURL:         srv.URL,
		CallbackPort:    18541,
		RunID:           "run-iso-1",
		Clock:           clock.Now,
		CredentialsFile: credsFile,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	creds := fx.SyntheticCredentials()
	userA, userB := creds[0], creds[1]
	if userA.Password == userB.Password {
		t.Fatalf("synthetic users must have distinct run-generated passwords")
	}

	mintToken := func(cred SyntheticCredential, verifier string) string {
		_, challenge := pkcePair(verifier)
		browser := newTestClientNoRedirect(t)
		redir := runOAuthFlow(t, browser, srv.URL, cred, challenge, "state-"+cred.Username, "approve")
		code := redir.Query().Get("code")
		resp, err := http.PostForm(srv.URL+"/auth/token", url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"redirect_uri":  {"http://localhost:18541/callback"},
			"client_id":     {DefaultClientID},
			"code_verifier": {verifier},
		})
		if err != nil {
			t.Fatalf("token exchange for %s: %v", cred.Username, err)
		}
		defer resp.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		tok, _ := body["access_token"].(string)
		if tok == "" {
			t.Fatalf("empty token for %s", cred.Username)
		}
		return tok
	}

	tokA := mintToken(userA, "verifier-user-a-0123456789-abcdefghijklmnopqrstuvwxyz")
	tokB := mintToken(userB, "verifier-user-b-0123456789-abcdefghijklmnopqrstuvwxyz")

	// User A initializes an MCP session directly to capture Mcp-Session-Id.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"iso-test","version":"1.0"}}}`
	initReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(initBody))
	initReq.Header.Set("Authorization", "Bearer "+tokA)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatalf("user-a initialize: %v", err)
	}
	initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("user-a initialize status = %d, want 200", initResp.StatusCode)
	}
	sessionIDA := initResp.Header.Get("Mcp-Session-Id")
	if sessionIDA == "" {
		t.Fatalf("expected Mcp-Session-Id header from stateful StreamableHTTPHandler")
	}

	// User B attempts to hijack User A's MCP session using User B's valid token.
	hijackBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"auth_probe","arguments":{"challenge":"hijack"}}}`
	hijackReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(hijackBody))
	hijackReq.Header.Set("Authorization", "Bearer "+tokB)
	hijackReq.Header.Set("Content-Type", "application/json")
	hijackReq.Header.Set("Accept", "application/json, text/event-stream")
	hijackReq.Header.Set("Mcp-Session-Id", sessionIDA)
	hijackResp, err := http.DefaultClient.Do(hijackReq)
	if err != nil {
		t.Fatalf("hijack request: %v", err)
	}
	hijackResp.Body.Close()
	if hijackResp.StatusCode == http.StatusOK {
		t.Fatalf("user-b must NOT be able to use user-a's MCP session (got 200)")
	}

	// User B in its own session gets subject synth:user-b (not synth:user-a).
	clientB := mcp.NewClient(&mcp.Implementation{Name: "client-b", Version: "1.0.0"}, nil)
	sessB, err := clientB.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: srv.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &bearerRoundTripper{base: http.DefaultTransport, token: tokB},
		},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("client-b connect: %v", err)
	}
	defer sessB.Close()
	resB, err := sessB.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "auth_probe",
		Arguments: map[string]any{"challenge": "user-b-check"},
	})
	if err != nil {
		t.Fatalf("user-b auth_probe: %v", err)
	}
	var outB AuthProbeOutput
	_ = json.Unmarshal([]byte(resB.Content[0].(*mcp.TextContent).Text), &outB)
	if outB.Subject != userB.Subject {
		t.Errorf("user-b subject = %q, want %q", outB.Subject, userB.Subject)
	}

	// Reset via admin endpoint invalidates all existing tokens and rotates passwords & run_id.
	resetRec := httptest.NewRecorder()
	fx.AdminHandler().ServeHTTP(resetRec, httptest.NewRequest(http.MethodPost, "/reset?run_id=run-iso-2", nil))
	if resetRec.Code != http.StatusOK {
		t.Fatalf("POST /reset status = %d, want 200", resetRec.Code)
	}
	if fx.RunID() != "run-iso-2" {
		t.Errorf("RunID after reset = %q, want run-iso-2", fx.RunID())
	}
	newCreds := fx.SyntheticCredentials()
	if newCreds[0].Password == userA.Password {
		t.Errorf("reset must rotate synthetic passwords")
	}

	for _, oldTok := range []string{tokA, tokB} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+oldTok)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post-reset token check: %v", err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusUnauthorized {
			t.Errorf("post-reset token status = %d, want 401", r.StatusCode)
		}
	}
}

func TestUserAPasswordOverride_And_UserBRemainsRandom(t *testing.T) {
	const customPW = "p23-chosen-user-a-password-99!"
	var srv *httptest.Server
	var fx *Fixture
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	var err error
	fx, err = New(Config{
		BaseURL:       srv.URL,
		RunID:         "run-override-1",
		UserAPassword: customPW,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	creds := fx.SyntheticCredentials()
	if len(creds) != 2 {
		t.Fatalf("expected 2 synthetic credentials, got %d", len(creds))
	}
	userA, userB := creds[0], creds[1]
	if userA.Username != "user-a" || userA.Password != customPW {
		t.Fatalf("user-a password = %q, want %q", userA.Password, customPW)
	}
	if userB.Username != "user-b" || userB.Password == "" || userB.Password == customPW {
		t.Fatalf("user-b must receive an independent random password, got %q", userB.Password)
	}

	// Verify user-a authenticates with customPW, fails with wrong password, and user-b works independently.
	if subj, ok := fx.store.authenticateUser("user-a", customPW); !ok || subj != "synth:user-a" {
		t.Fatalf("authenticateUser(user-a, customPW) = (%q, %v), want (synth:user-a, true)", subj, ok)
	}
	if _, ok := fx.store.authenticateUser("user-a", "wrong-password"); ok {
		t.Fatalf("authenticateUser(user-a, wrong-password) unexpectedly succeeded")
	}
	if subj, ok := fx.store.authenticateUser("user-b", userB.Password); !ok || subj != "synth:user-b" {
		t.Fatalf("authenticateUser(user-b, userB.Password) = (%q, %v), want (synth:user-b, true)", subj, ok)
	}

	// End-to-end authorize + token exchange with supplied user-a password succeeds.
	verifier, challenge := pkcePair("override-verifier-0123456789abcdefghijklmnopqrstuvwxyz")
	client := newTestClientNoRedirect(t)
	loc := runOAuthFlow(t, client, srv.URL, userA, challenge, "state-override", "approve")
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatal("expected authorization code")
	}
	tokResp, err := http.PostForm(srv.URL+"/auth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {DefaultClientID},
		"redirect_uri":  {fx.Config().RedirectURI()},
		"code":          {code},
		"code_verifier": {verifier},
		"resource":      {fx.Config().Resource()},
	})
	if err != nil {
		t.Fatalf("POST /auth/token: %v", err)
	}
	defer tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /auth/token status = %d, want 200", tokResp.StatusCode)
	}

	// Reset preserves configured UserAPassword while rotating user-b's random password.
	if err := fx.Reset("run-override-2"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	afterCreds := fx.SyntheticCredentials()
	if afterCreds[0].Password != customPW {
		t.Errorf("user-a password after reset = %q, want %q", afterCreds[0].Password, customPW)
	}
	if afterCreds[1].Password == userB.Password {
		t.Errorf("user-b password must rotate on reset")
	}
}

func TestNegativeProtocolCases_InvalidStateTokenErrorsAndUnauthorized(t *testing.T) {
	var srv *httptest.Server
	var fx *Fixture
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	var err error
	fx, err = New(Config{
		BaseURL: srv.URL,
		RunID:   "run-neg-1",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	userA := fx.SyntheticCredentials()[0]

	// 1. Missing/empty state on /auth/authorize is rejected with 400.
	_, negChallenge := pkcePair("neg-verifier-0123456789abcdefghijklmnopqrstuvwxyz")
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {fx.Config().ClientID},
		"redirect_uri":          {fx.Config().RedirectURI()},
		"scope":                 {DefaultScope},
		"resource":              {fx.Config().Resource()},
		"code_challenge":        {negChallenge},
		"code_challenge_method": {"S256"},
		"state":                 {"   "},
	}
	resp, err := http.Get(srv.URL + "/auth/authorize?" + q.Encode())
	if err != nil {
		t.Fatalf("GET authorize empty state: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("empty state status = %d, want 400", resp.StatusCode)
	}

	// 2. Non-POST to /auth/token is rejected with 405.
	resp, err = http.Get(srv.URL + "/auth/token")
	if err != nil {
		t.Fatalf("GET /auth/token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /auth/token status = %d, want 405", resp.StatusCode)
	}

	// 3. Token endpoint negative cases: unsupported grant_type, unknown code, missing code_verifier.
	tokenCases := []struct {
		name     string
		form     url.Values
		wantCode string
	}{
		{
			name: "unsupported_grant_type",
			form: url.Values{
				"grant_type":    {"client_credentials"},
				"client_id":     {fx.Config().ClientID},
				"redirect_uri":  {fx.Config().RedirectURI()},
				"code":          {"fake-code"},
				"code_verifier": {"fake-verifier"},
			},
			wantCode: "unsupported_grant_type",
		},
		{
			name: "missing_code_verifier",
			form: url.Values{
				"grant_type":   {"authorization_code"},
				"client_id":    {fx.Config().ClientID},
				"redirect_uri": {fx.Config().RedirectURI()},
				"code":         {"fake-code"},
			},
			wantCode: "invalid_grant",
		},
		{
			name: "unknown_code",
			form: url.Values{
				"grant_type":    {"authorization_code"},
				"client_id":     {fx.Config().ClientID},
				"redirect_uri":  {fx.Config().RedirectURI()},
				"code":          {"definitely-not-a-valid-code"},
				"code_verifier": {"neg-verifier-0123456789abcdefghijklmnopqrstuvwxyz"},
			},
			wantCode: "invalid_grant",
		},
	}
	for _, tc := range tokenCases {
		r, err := http.PostForm(srv.URL+"/auth/token", tc.form)
		if err != nil {
			t.Fatalf("%s POST /auth/token: %v", tc.name, err)
		}
		var errBody map[string]string
		_ = json.NewDecoder(r.Body).Decode(&errBody)
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400", tc.name, r.StatusCode)
		}
		if errBody["error"] != tc.wantCode {
			t.Errorf("%s error = %q, want %q", tc.name, errBody["error"], tc.wantCode)
		}
	}

	// 4. Wrong resource on token exchange fails with invalid_grant and does NOT mint a token.
	verifier, challenge := pkcePair("neg-res-verifier-0123456789abcdefghijklmnopqrstuvwxyz")
	client := newTestClientNoRedirect(t)
	loc := runOAuthFlow(t, client, srv.URL, userA, challenge, "neg-res-state", "approve")
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatal("expected authorization code")
	}

	badResResp, err := http.PostForm(srv.URL+"/auth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {fx.Config().ClientID},
		"redirect_uri":  {fx.Config().RedirectURI()},
		"code":          {code},
		"code_verifier": {verifier},
		"resource":      {"https://evil.example/mcp"},
	})
	if err != nil {
		t.Fatalf("POST /auth/token wrong resource: %v", err)
	}
	badResResp.Body.Close()
	if badResResp.StatusCode != http.StatusBadRequest {
		t.Errorf("wrong resource token exchange status = %d, want 400", badResResp.StatusCode)
	}

	// 5. Malformed Authorization header on /mcp returns 401 with WWW-Authenticate challenge.
	for _, hdr := range []string{"", "Basic dXNlcjpwYXNz", "Bearer ", "Bearer unknown-token-value"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp (%q): %v", hdr, err)
		}
		wwwAuth := r.Header.Get("WWW-Authenticate")
		r.Body.Close()
		if r.StatusCode != http.StatusUnauthorized {
			t.Errorf("POST /mcp (%q) status = %d, want 401", hdr, r.StatusCode)
		}
		if !strings.Contains(wwwAuth, "resource_metadata=") {
			t.Errorf("POST /mcp (%q) missing resource_metadata in WWW-Authenticate: %q", hdr, wwwAuth)
		}
	}
}
