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

package transportauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type signJWTCall struct {
	sa      string
	auth    string
	payload map[string]any
}

type fakeSignJWTIAM struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []signJWTCall
	status int
	body   string
	mint   func(sa string, payload map[string]any, n int) string
	delay  time.Duration
}

func newFakeSignJWTIAM(t *testing.T) *fakeSignJWTIAM {
	t.Helper()
	f := &fakeSignJWTIAM{status: http.StatusOK}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.delay > 0 {
			time.Sleep(f.delay)
		}
		const prefix = "/v1/projects/-/serviceAccounts/"
		if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, prefix) || !strings.HasSuffix(r.URL.Path, ":signJwt") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		sa := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix), ":signJwt")
		var reqBody struct {
			Payload string `json:"payload"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		var claims map[string]any
		if err := json.Unmarshal([]byte(reqBody.Payload), &claims); err != nil {
			http.Error(w, "bad payload json", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.calls = append(f.calls, signJWTCall{sa: sa, auth: r.Header.Get("Authorization"), payload: claims})
		n := len(f.calls)
		status := f.status
		errBody := f.body
		mintFn := f.mint
		f.mu.Unlock()

		if status != http.StatusOK {
			w.WriteHeader(status)
			if errBody != "" {
				_, _ = w.Write([]byte(errBody))
			} else {
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Permission 'iam.serviceAccounts.signJwt' denied"}}`))
			}
			return
		}
		var tok string
		if mintFn != nil {
			tok = mintFn(sa, claims, n)
		} else {
			signedClaims := make(map[string]any, len(claims)+1)
			for k, v := range claims {
				signedClaims[k] = v
			}
			signedClaims["n"] = n
			tok = fakeJWT(signedClaims)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"keyId":     "key-1",
			"signedJwt": tok,
		})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSignJWTIAM) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeSignJWTIAM) lastCall() signJWTCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

type staticAccessTokenProvider struct {
	tok   string
	err   error
	calls atomic.Int32
}

func (p *staticAccessTokenProvider) AccessToken() (string, error) {
	p.calls.Add(1)
	if p.err != nil {
		return "", p.err
	}
	return p.tok, nil
}

func TestIAMSignJWTSource_Validation(t *testing.T) {
	acc := &staticAccessTokenProvider{tok: "access-1"}
	for _, tc := range []struct {
		name string
		sa   string
		aud  string
		acc  AccessTokenProvider
		want string
	}{
		{"empty sa", "", "https://svc.a.run.app", acc, "invalid target service account"},
		{"no at", "not-an-email", "https://svc.a.run.app", acc, "invalid target service account"},
		{"empty local", "@proj.iam.gserviceaccount.com", "https://svc.a.run.app", acc, "invalid target service account"},
		{"empty domain", "sa@", "https://svc.a.run.app", acc, "invalid target service account"},
		{"double at", "a@b@proj.iam.gserviceaccount.com", "https://svc.a.run.app", acc, "invalid target service account"},
		{"no dot in domain", "sa@localhost", "https://svc.a.run.app", acc, "invalid target service account"},
		{"leading dot domain", "sa@.proj.com", "https://svc.a.run.app", acc, "invalid target service account"},
		{"trailing dot domain", "sa@proj.com.", "https://svc.a.run.app", acc, "invalid target service account"},
		{"path injection", "sa@proj.com/evil", "https://svc.a.run.app", acc, "invalid target service account"},
		{"query injection", "sa@proj.com?x=1", "https://svc.a.run.app", acc, "invalid target service account"},
		{"whitespace sa", "sa @proj.iam.gserviceaccount.com", "https://svc.a.run.app", acc, "invalid target service account"},
		{"empty aud", "sa@proj.iam.gserviceaccount.com", "", acc, "audience is required"},
		{"control char aud", "sa@proj.iam.gserviceaccount.com", "https://svc.a.run.app\nX", acc, "invalid"},
		{"nil access", "sa@proj.iam.gserviceaccount.com", "https://svc.a.run.app", nil, "access token provider is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewIAMSignJWTSource(tc.sa, tc.aud, tc.acc)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestIAMSignJWTSource_MintCacheRefresh(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	iam := newFakeSignJWTIAM(t)
	acc := &staticAccessTokenProvider{tok: "ADC-ACCESS-TOKEN-SECRET"}
	const (
		sa  = "scion-cli@my-proj.iam.gserviceaccount.com"
		aud = "https://scion-hub-my-hub-iap-proxy-abc-uc.a.run.app"
	)

	src, err := NewIAMSignJWTSource(sa, aud, acc,
		WithSignJWTIAMCredentialsURL(iam.srv.URL),
		WithSignJWTClock(clk.now),
	)
	require.NoError(t, err)
	assert.Equal(t, sa, src.TargetServiceAccount())
	assert.Equal(t, aud, src.Audience())
	assert.True(t, src.Expiry().IsZero())

	// First call mints via signJwt with exact claims.
	tok1, err := src.Token()
	require.NoError(t, err)
	require.Equal(t, 1, iam.callCount())

	call := iam.lastCall()
	assert.Equal(t, sa, call.sa)
	assert.Equal(t, "Bearer ADC-ACCESS-TOKEN-SECRET", call.auth)
	assert.Equal(t, sa, call.payload["iss"])
	assert.Equal(t, sa, call.payload["sub"])
	assert.Equal(t, sa, call.payload["email"])
	assert.Equal(t, aud, call.payload["aud"])
	assert.Equal(t, float64(clk.now().Unix()), call.payload["iat"])
	assert.Equal(t, float64(clk.now().Add(DefaultTTL).Unix()), call.payload["exp"])
	assert.Equal(t, clk.now().Add(DefaultTTL), src.Expiry())

	// Still cached well before RefreshMargin.
	clk.advance(50 * time.Minute)
	tok2, err := src.Token()
	require.NoError(t, err)
	assert.Equal(t, tok1, tok2)
	assert.Equal(t, 1, iam.callCount())

	// Enter RefreshMargin (56m elapsed, 4m remaining < 5m margin) -> refreshes.
	clk.advance(6 * time.Minute)
	tok3, err := src.Token()
	require.NoError(t, err)
	assert.NotEqual(t, tok1, tok3)
	assert.Equal(t, 2, iam.callCount())
}

func TestIAMSignJWTSource_ConcurrentSingleRefresh(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	iam := newFakeSignJWTIAM(t)
	iam.delay = 25 * time.Millisecond
	acc := &staticAccessTokenProvider{tok: "adc-tok"}

	src, err := NewIAMSignJWTSource(
		"scion-cli@my-proj.iam.gserviceaccount.com",
		"https://hub.a.run.app",
		acc,
		WithSignJWTIAMCredentialsURL(iam.srv.URL),
		WithSignJWTClock(clk.now),
	)
	require.NoError(t, err)

	const workers = 24
	runBurst := func() []string {
		var wg sync.WaitGroup
		tokens := make([]string, workers)
		errs := make([]error, workers)
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(idx int) {
				defer wg.Done()
				tokens[idx], errs[idx] = src.Token()
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			require.NoError(t, err, "worker %d", i)
		}
		return tokens
	}

	// Cold start: 24 concurrent callers -> exactly 1 signJwt call.
	first := runBurst()
	assert.Equal(t, 1, iam.callCount(), "concurrent cold start must deduplicate signJwt")
	for _, tok := range first {
		assert.Equal(t, first[0], tok)
	}

	// Expire and burst again -> exactly 1 more signJwt call.
	clk.advance(57 * time.Minute)
	second := runBurst()
	assert.Equal(t, 2, iam.callCount(), "concurrent refresh must deduplicate signJwt")
	assert.NotEqual(t, first[0], second[0])
	for _, tok := range second {
		assert.Equal(t, second[0], tok)
	}
}

func TestIAMSignJWTSource_FailClosedOnBadClaims(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	const (
		sa  = "scion-cli@my-proj.iam.gserviceaccount.com"
		aud = "https://hub.a.run.app"
	)

	cases := []struct {
		name string
		mint func(sa string, claims map[string]any, n int) string
		want string
	}{
		{
			name: "wrong audience",
			mint: func(sa string, _ map[string]any, _ int) string {
				return fakeJWT(map[string]any{"iss": sa, "sub": sa, "email": sa, "aud": "https://other.a.run.app", "exp": clk.now().Add(time.Hour).Unix()})
			},
			want: "audience does not match",
		},
		{
			name: "wrong email",
			mint: func(sa string, _ map[string]any, _ int) string {
				return fakeJWT(map[string]any{"iss": sa, "sub": sa, "email": "other@my-proj.iam.gserviceaccount.com", "aud": aud, "exp": clk.now().Add(time.Hour).Unix()})
			},
			want: "email does not match",
		},
		{
			name: "wrong issuer",
			mint: func(sa string, _ map[string]any, _ int) string {
				return fakeJWT(map[string]any{"iss": "https://accounts.google.com", "sub": sa, "email": sa, "aud": aud, "exp": clk.now().Add(time.Hour).Unix()})
			},
			want: "issuer does not match",
		},
		{
			name: "wrong subject",
			mint: func(sa string, _ map[string]any, _ int) string {
				return fakeJWT(map[string]any{"iss": sa, "sub": "other-sub", "email": sa, "aud": aud, "exp": clk.now().Add(time.Hour).Unix()})
			},
			want: "subject does not match",
		},
		{
			name: "expired jwt",
			mint: func(sa string, _ map[string]any, _ int) string {
				return fakeJWT(map[string]any{"iss": sa, "sub": sa, "email": sa, "aud": aud, "exp": clk.now().Add(-time.Minute).Unix()})
			},
			want: "no future expiry",
		},
		{
			name: "empty signedJwt",
			mint: func(_ string, _ map[string]any, _ int) string { return "" },
			want: "malformed response",
		},
		{
			name: "non-jwt",
			mint: func(_ string, _ map[string]any, _ int) string { return "not-a-jwt-secret" },
			want: "token is not a JWT",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			iam := newFakeSignJWTIAM(t)
			iam.mint = tc.mint
			src, err := NewIAMSignJWTSource(sa, aud, &staticAccessTokenProvider{tok: "secret-access"},
				WithSignJWTIAMCredentialsURL(iam.srv.URL),
				WithSignJWTClock(clk.now),
			)
			require.NoError(t, err)
			tok, err := src.Token()
			require.Error(t, err)
			assert.Empty(t, tok)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "secret-access")
			assert.NotContains(t, err.Error(), "not-a-jwt-secret")
		})
	}
}

func TestIAMSignJWTSource_IAMAndAccessErrors(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	iam := newFakeSignJWTIAM(t)
	iam.status = http.StatusForbidden

	src, err := NewIAMSignJWTSource(
		"scion-cli@my-proj.iam.gserviceaccount.com",
		"https://hub.a.run.app",
		&staticAccessTokenProvider{tok: "TOP-SECRET-ACCESS-TOKEN"},
		WithSignJWTIAMCredentialsURL(iam.srv.URL),
		WithSignJWTClock(clk.now),
	)
	require.NoError(t, err)
	_, err = src.Token()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
	assert.Contains(t, err.Error(), "PERMISSION_DENIED")
	assert.NotContains(t, err.Error(), "TOP-SECRET-ACCESS-TOKEN")

	// Access provider error must stop before calling IAM.
	iam2 := newFakeSignJWTIAM(t)
	src2, err := NewIAMSignJWTSource(
		"scion-cli@my-proj.iam.gserviceaccount.com",
		"https://hub.a.run.app",
		&staticAccessTokenProvider{err: errors.New("adc login required")},
		WithSignJWTIAMCredentialsURL(iam2.srv.URL),
		WithSignJWTClock(clk.now),
	)
	require.NoError(t, err)
	_, err = src2.Token()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "adc login required")
	assert.Equal(t, 0, iam2.callCount())
}

func TestResolveIAPMethod(t *testing.T) {
	cases := []struct {
		mode, method, aud string
		want              string
		wantErr           bool
	}{
		{"iap", "", "https://svc.a.run.app", IAPMethodSignJWT, false},
		{"iap", "", "", IAPMethodSignJWT, false},
		{"iap", "", "1234-abc.apps.googleusercontent.com", IAPMethodIDToken, false},
		{"iap", "signjwt", "1234-abc.apps.googleusercontent.com", IAPMethodSignJWT, false},
		{"iap", "SIGNJWT", "", IAPMethodSignJWT, false},
		{"iap", "idtoken", "https://svc.a.run.app", IAPMethodIDToken, false},
		{"cloudrun_invoker", "", "https://svc.a.run.app", IAPMethodIDToken, false},
		{"cloudrun_invoker", "signjwt", "https://svc.a.run.app", "", true},
		{"iap", "bogus", "https://svc.a.run.app", "", true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s/%s/%s", tc.mode, tc.method, tc.aud), func(t *testing.T) {
			got, err := ResolveIAPMethod(tc.mode, tc.method, tc.aud)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDefaultSignJWTAudience(t *testing.T) {
	assert.Equal(t, "https://hub.a.run.app", DefaultSignJWTAudience("https://hub.a.run.app/"))
	assert.Equal(t, "https://hub.a.run.app", DefaultSignJWTAudience("https://HUB.A.RUN.APP:443/"))
	assert.Equal(t, "https://my-hub.a.run.app", DefaultSignJWTAudience("https://My-Hub.a.run.app:443/"))
	assert.Equal(t, "https://hub.a.run.app", DefaultSignJWTAudience("https://hub.a.run.app/?foo=bar#baz"))
	assert.Equal(t, "https://hub.example.com:8443/sub", DefaultSignJWTAudience("https://HUB.Example.Com:8443/sub/"))
	assert.Equal(t, "http://localhost", DefaultSignJWTAudience("http://LOCALHOST:80/"))
	assert.Equal(t, "http://[::1]", DefaultSignJWTAudience("http://[::1]:80/"))
	assert.Equal(t, "http://127.0.0.1:8080", DefaultSignJWTAudience("http://127.0.0.1:8080/"))
	assert.Empty(t, DefaultSignJWTAudience("https://user:pass@hub.a.run.app"))
	assert.Empty(t, DefaultSignJWTAudience("ftp://hub.a.run.app"))
	assert.Empty(t, DefaultSignJWTAudience("not-a-url"))
}

func TestFromEnvAndFromSettingsPreferADC_IAMSignJWTAndIDToken(t *testing.T) {
	stubDefaultAccess := func(t *testing.T) {
		t.Helper()
		orig := DefaultAccessTokenProvider
		DefaultAccessTokenProvider = func() (AccessTokenProvider, error) {
			return &staticAccessTokenProvider{tok: "adc-access"}, nil
		}
		t.Cleanup(func() { DefaultAccessTokenProvider = orig })
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		isolateTransportTokenFile(t)
		for _, k := range []string{
			EnvTransportToken, EnvTransportTokenFile, EnvTransportTokenCmd,
			EnvTransportSA, EnvTransportIAPMethod, EnvTransportAudience,
			EnvHubOIDCAudience, EnvTransportMode, EnvMetadataMode,
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("env SA with URL audience infers IAMSignJWTSource", func(t *testing.T) {
		clearEnv(t)
		stubDefaultAccess(t)
		t.Setenv(EnvTransportMode, "iap")
		t.Setenv(EnvTransportSA, "cli@proj.iam.gserviceaccount.com")
		t.Setenv(EnvTransportAudience, "https://svc.a.run.app")

		src, err := FromEnv()
		require.NoError(t, err)
		signSrc, ok := src.(*IAMSignJWTSource)
		require.True(t, ok, "expected *IAMSignJWTSource, got %T", src)
		assert.Equal(t, "cli@proj.iam.gserviceaccount.com", signSrc.TargetServiceAccount())
		assert.Equal(t, "https://svc.a.run.app", signSrc.Audience())
	})

	t.Run("env SA with OAuth client ID infers IAMIDTokenSource", func(t *testing.T) {
		clearEnv(t)
		stubDefaultAccess(t)
		t.Setenv(EnvTransportMode, "iap")
		t.Setenv(EnvTransportSA, "cli@proj.iam.gserviceaccount.com")
		t.Setenv(EnvTransportAudience, "1234-abc.apps.googleusercontent.com")

		src, err := FromEnv()
		require.NoError(t, err)
		idSrc, ok := src.(*IAMIDTokenSource)
		require.True(t, ok, "expected *IAMIDTokenSource, got %T", src)
		assert.Equal(t, "cli@proj.iam.gserviceaccount.com", idSrc.TargetServiceAccount())
		assert.Equal(t, "1234-abc.apps.googleusercontent.com", idSrc.Audience())
	})

	t.Run("env SA without audience defaults signJwt audience to settings.Endpoint", func(t *testing.T) {
		clearEnv(t)
		stubDefaultAccess(t)
		t.Setenv(EnvTransportMode, "iap")
		t.Setenv(EnvTransportSA, "cli@proj.iam.gserviceaccount.com")

		src, mode, err := FromSettingsPreferADC(&TransportSettings{
			Endpoint: "https://hub-proxy.a.run.app/",
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode)
		signSrc, ok := src.(*IAMSignJWTSource)
		require.True(t, ok, "expected *IAMSignJWTSource, got %T", src)
		assert.Equal(t, "https://hub-proxy.a.run.app", signSrc.Audience())
	})

	t.Run("env SA with explicit idtoken and missing audience fails closed", func(t *testing.T) {
		clearEnv(t)
		stubDefaultAccess(t)
		t.Setenv(EnvTransportMode, "iap")
		t.Setenv(EnvTransportSA, "cli@proj.iam.gserviceaccount.com")
		t.Setenv(EnvTransportIAPMethod, "idtoken")

		_, _, err := FromSettingsPreferADC(&TransportSettings{
			Endpoint: "https://hub-proxy.a.run.app",
		}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "audience")
	})

	t.Run("SCION_TRANSPORT_TOKEN still takes precedence over SCION_TRANSPORT_SA and SCION_TRANSPORT_TOKEN_CMD", func(t *testing.T) {
		clearEnv(t)
		stubDefaultAccess(t)
		t.Setenv(EnvTransportMode, "iap")
		t.Setenv(EnvTransportToken, makeTestJWT(time.Now().Add(time.Hour)))
		t.Setenv(EnvTransportSA, "cli@proj.iam.gserviceaccount.com")
		t.Setenv(EnvTransportTokenCmd, "echo should-not-run")

		src, err := FromEnv()
		require.NoError(t, err)
		_, ok := src.(*FileSource)
		assert.True(t, ok, "injected token must retain highest precedence")
	})

	t.Run("settings ServiceAccount resolves signJwt or idtoken when env unset", func(t *testing.T) {
		clearEnv(t)
		stubDefaultAccess(t)

		src, mode, err := FromSettingsPreferADC(&TransportSettings{
			Mode:           "iap",
			Endpoint:       "https://hub-proxy.a.run.app/",
			ServiceAccount: "cli@proj.iam.gserviceaccount.com",
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode)
		signSrc, ok := src.(*IAMSignJWTSource)
		require.True(t, ok, "expected *IAMSignJWTSource, got %T", src)
		assert.Equal(t, "https://hub-proxy.a.run.app", signSrc.Audience())

		src2, mode2, err := FromSettingsPreferADC(&TransportSettings{
			Mode:           "iap",
			Endpoint:       "https://hub.example.com",
			Audience:       "9999.apps.googleusercontent.com",
			ServiceAccount: "cli@proj.iam.gserviceaccount.com",
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode2)
		idSrc, ok := src2.(*IAMIDTokenSource)
		require.True(t, ok, "expected *IAMIDTokenSource, got %T", src2)
		assert.Equal(t, "9999.apps.googleusercontent.com", idSrc.Audience())
	})

	t.Run("missing DefaultAccessTokenProvider fails closed when SA configured", func(t *testing.T) {
		clearEnv(t)
		orig := DefaultAccessTokenProvider
		DefaultAccessTokenProvider = nil
		t.Cleanup(func() { DefaultAccessTokenProvider = orig })
		t.Setenv(EnvTransportMode, "iap")
		t.Setenv(EnvTransportSA, "cli@proj.iam.gserviceaccount.com")
		t.Setenv(EnvTransportAudience, "https://hub.a.run.app")

		_, err := FromEnv()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ADC")
	})

	t.Run("env SA inherits settings Audience and IAPMethod when unset in env", func(t *testing.T) {
		clearEnv(t)
		stubDefaultAccess(t)
		t.Setenv(EnvTransportSA, "override@proj.iam.gserviceaccount.com")

		src, mode, err := FromSettingsPreferADC(&TransportSettings{
			Mode:           "iap",
			Endpoint:       "https://hub.example.com",
			Audience:       "12345.apps.googleusercontent.com",
			IAPMethod:      IAPMethodIDToken,
			ServiceAccount: "saved@proj.iam.gserviceaccount.com",
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode)
		idSrc, ok := src.(*IAMIDTokenSource)
		require.True(t, ok, "expected *IAMIDTokenSource, got %T", src)
		assert.Equal(t, "override@proj.iam.gserviceaccount.com", idSrc.TargetServiceAccount())
		assert.Equal(t, "12345.apps.googleusercontent.com", idSrc.Audience())
	})

	t.Run("env SA without SCION_TRANSPORT_MODE defaults to Proxy-Authorization (iap)", func(t *testing.T) {
		clearEnv(t)
		stubDefaultAccess(t)
		t.Setenv(EnvTransportSA, "cli@proj.iam.gserviceaccount.com")

		src, mode, err := FromSettingsPreferADC(&TransportSettings{
			Endpoint: "https://hub-proxy.a.run.app",
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode)
		_, ok := src.(*IAMSignJWTSource)
		assert.True(t, ok)

		src2, mode2, err := FromEnvWithDefaultEndpoint("https://hub-proxy.a.run.app")
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode2)
		_, ok = src2.(*IAMSignJWTSource)
		assert.True(t, ok)
	})
}

func TestWrap_FailClosedForIAMSignJWTAndIDToken(t *testing.T) {
	var hits atomic.Int32
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer hubSrv.Close()

	failingAccess := &staticAccessTokenProvider{err: errors.New("adc expired")}

	t.Run("IAMSignJWTSource fails closed without transmitting request", func(t *testing.T) {
		hits.Store(0)
		src, err := NewIAMSignJWTSource("cli@proj.iam.gserviceaccount.com", "https://hub.a.run.app", failingAccess)
		require.NoError(t, err)
		hc := &http.Client{Transport: Wrap(http.DefaultTransport, src, HeaderProxyAuthorization)}
		req, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/v1/agents", nil)
		req.Header.Set("Authorization", "Bearer scion_pat_secret")

		resp, err := hc.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
		assert.Contains(t, err.Error(), "adc expired")
		assert.Equal(t, int32(0), hits.Load(), "must not transmit request or UAT when transport token mint fails")
	})

	t.Run("IAMIDTokenSource fails closed without transmitting request", func(t *testing.T) {
		hits.Store(0)
		src, err := NewIAMIDTokenSource("cli@proj.iam.gserviceaccount.com", "1234.apps.googleusercontent.com", failingAccess)
		require.NoError(t, err)
		hc := &http.Client{Transport: Wrap(http.DefaultTransport, src, HeaderProxyAuthorization)}
		req, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/v1/agents", nil)
		req.Header.Set("Authorization", "Bearer scion_pat_secret")

		resp, err := hc.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
		assert.Contains(t, err.Error(), "adc expired")
		assert.Equal(t, int32(0), hits.Load(), "must not transmit request or UAT when transport token mint fails")
	})
}

func TestIAMSignJWTSource_PostIOClockExpiryCheck(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	iam := newFakeSignJWTIAM(t)
	const (
		sa  = "cli@proj.iam.gserviceaccount.com"
		aud = "https://hub.a.run.app"
	)
	iam.mint = func(sa string, claims map[string]any, _ int) string {
		// Advance clock past exp during the network call.
		clk.advance(2 * time.Hour)
		return fakeJWT(claims)
	}
	src, err := NewIAMSignJWTSource(sa, aud, &staticAccessTokenProvider{tok: "adc"},
		WithSignJWTIAMCredentialsURL(iam.srv.URL),
		WithSignJWTClock(clk.now),
	)
	require.NoError(t, err)
	_, err = src.Token()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no future expiry")
}
