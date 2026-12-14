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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCommandArgs(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    []string
		wantErr string
	}{
		{
			name: "simple gcloud command",
			in:   "gcloud auth print-identity-token --audiences=https://hub.a.run.app --include-email",
			want: []string{"gcloud", "auth", "print-identity-token", "--audiences=https://hub.a.run.app", "--include-email"},
		},
		{
			name: "double and single quotes",
			in:   `"/usr/local/bin/my helper" --flag 'a b; rm -rf /' "c d"`,
			want: []string{"/usr/local/bin/my helper", "--flag", "a b; rm -rf /", "c d"},
		},
		{
			name: "escaped space outside quotes",
			in:   `/path/to/my\ helper --ok`,
			want: []string{"/path/to/my helper", "--ok"},
		},
		{
			name: "windows path preserved",
			in:   `C:\Tools\helper.exe --aud https://hub.a.run.app`,
			want: []string{`C:\Tools\helper.exe`, "--aud", "https://hub.a.run.app"},
		},
		{name: "empty", in: "", wantErr: "empty"},
		{name: "whitespace only", in: "   \t  ", wantErr: "empty"},
		{name: "unclosed single quote", in: "gcloud 'unterminated", wantErr: "unclosed"},
		{name: "unclosed double quote", in: `gcloud "unterminated`, wantErr: "unclosed"},
		{name: "newline rejected", in: "gcloud\nid", wantErr: "control"},
		{name: "nul rejected", in: "gcloud\x00id", wantErr: "control"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseCommandArgs(tc.in)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCommandSource_JWTExpiryCacheAndRefresh(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	var calls atomic.Int32
	src, err := NewCommandSource("helper --jwt",
		WithCommandClock(clk.now),
		WithCommandRunner(func(_ []string) (string, error) {
			n := calls.Add(1)
			return fakeJWT(map[string]any{
				"sub": "helper",
				"exp": clk.now().Add(time.Hour).Unix(),
				"n":   n,
			}), nil
		}),
	)
	require.NoError(t, err)

	tok1, err := src.Token()
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load())
	assert.Equal(t, clk.now().Add(time.Hour), src.Expiry())

	// Cached before RefreshMargin.
	clk.advance(50 * time.Minute)
	tok2, err := src.Token()
	require.NoError(t, err)
	assert.Equal(t, tok1, tok2)
	assert.Equal(t, int32(1), calls.Load())

	// Refreshes within RefreshMargin.
	clk.advance(6 * time.Minute)
	tok3, err := src.Token()
	require.NoError(t, err)
	assert.NotEqual(t, tok1, tok3)
	assert.Equal(t, int32(2), calls.Load())
}

func TestCommandSource_OpaqueTokenCachedByTTL(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	var calls atomic.Int32
	src, err := NewCommandSource("helper --opaque",
		WithCommandClock(clk.now),
		WithCommandOpaqueTTL(3*time.Minute),
		WithCommandRunner(func(_ []string) (string, error) {
			return fmt.Sprintf("opaque-token-%d", calls.Add(1)), nil
		}),
	)
	require.NoError(t, err)

	tok1, err := src.Token()
	require.NoError(t, err)
	assert.Equal(t, "opaque-token-1", tok1)

	clk.advance(2 * time.Minute)
	tok2, err := src.Token()
	require.NoError(t, err)
	assert.Equal(t, tok1, tok2)
	assert.Equal(t, int32(1), calls.Load())

	clk.advance(2 * time.Minute)
	tok3, err := src.Token()
	require.NoError(t, err)
	assert.Equal(t, "opaque-token-2", tok3)
	assert.Equal(t, int32(2), calls.Load())
}

func TestCommandSource_FailClosedCases(t *testing.T) {
	t.Run("no default runner fails closed", func(t *testing.T) {
		orig := DefaultCommandRunner
		DefaultCommandRunner = nil
		t.Cleanup(func() { DefaultCommandRunner = orig })

		src, err := NewCommandSource("helper --arg")
		require.NoError(t, err)
		_, err = src.Token()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not available in this binary")
	})

	t.Run("empty output rejected", func(t *testing.T) {
		src, err := NewCommandSource("helper", WithCommandRunner(func(_ []string) (string, error) {
			return "   \n", nil
		}))
		require.NoError(t, err)
		_, err = src.Token()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty token")
	})

	t.Run("whitespace inside token rejected without leaking token", func(t *testing.T) {
		src, err := NewCommandSource("helper", WithCommandRunner(func(_ []string) (string, error) {
			return "tok with space\n", nil
		}))
		require.NoError(t, err)
		_, err = src.Token()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "whitespace")
		assert.NotContains(t, err.Error(), "tok with space")
	})

	t.Run("expired JWT rejected", func(t *testing.T) {
		clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
		src, err := NewCommandSource("helper",
			WithCommandClock(clk.now),
			WithCommandRunner(func(_ []string) (string, error) {
				return fakeJWT(map[string]any{"sub": "helper", "exp": clk.now().Add(-time.Minute).Unix()}), nil
			}),
		)
		require.NoError(t, err)
		_, err = src.Token()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expired")
	})

	t.Run("JWT with exp=0, exp<0, missing exp, or non-numeric exp fails closed", func(t *testing.T) {
		clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
		badClaims := []struct {
			name   string
			claims map[string]any
			want   string
		}{
			{"exp zero", map[string]any{"sub": "h", "exp": 0}, "non-positive exp"},
			{"exp negative", map[string]any{"sub": "h", "exp": -100}, "non-positive exp"},
			{"exp overflow positive", map[string]any{"sub": "h", "exp": 1e30}, "out of range"},
			{"exp overflow negative", map[string]any{"sub": "h", "exp": -1e30}, "out of range"},
			{"exp null", map[string]any{"sub": "h", "exp": nil}, "non-positive exp"},
			{"exp string", map[string]any{"sub": "h", "exp": "9999999999"}, "invalid exp"},
			{"missing exp", map[string]any{"sub": "h"}, "no exp claim"},
		}
		for _, bc := range badClaims {
			t.Run(bc.name, func(t *testing.T) {
				src, err := NewCommandSource("helper",
					WithCommandClock(clk.now),
					WithCommandRunner(func(_ []string) (string, error) {
						return fakeJWT(bc.claims), nil
					}),
				)
				require.NoError(t, err)
				tok, err := src.Token()
				require.Error(t, err)
				assert.Empty(t, tok)
				assert.Contains(t, err.Error(), bc.want)
			})
		}
	})

	t.Run("JWT with RFC 7519 fractional numeric exp is accepted", func(t *testing.T) {
		clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
		expSec := clk.now().Add(time.Hour).Unix()
		src, err := NewCommandSource("helper",
			WithCommandClock(clk.now),
			WithCommandRunner(func(_ []string) (string, error) {
				return fakeJWT(map[string]any{"sub": "h", "exp": float64(expSec) + 0.75}), nil
			}),
		)
		require.NoError(t, err)
		tok, err := src.Token()
		require.NoError(t, err)
		assert.NotEmpty(t, tok)
		assert.Equal(t, time.Unix(expSec, 0).UTC(), src.Expiry())
	})

	t.Run("post-IO clock check rejects JWT expired during execution", func(t *testing.T) {
		clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
		src, err := NewCommandSource("helper",
			WithCommandClock(clk.now),
			WithCommandRunner(func(_ []string) (string, error) {
				tok := fakeJWT(map[string]any{"sub": "h", "exp": clk.now().Add(10 * time.Second).Unix()})
				clk.advance(30 * time.Second)
				return tok, nil
			}),
		)
		require.NoError(t, err)
		_, err = src.Token()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expired")
	})
}

func TestCommandSource_ConcurrentDedup(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	var calls atomic.Int32
	src, err := NewCommandSource("helper",
		WithCommandClock(clk.now),
		WithCommandRunner(func(_ []string) (string, error) {
			time.Sleep(20 * time.Millisecond)
			return fakeJWT(map[string]any{"sub": "helper", "exp": clk.now().Add(time.Hour).Unix(), "n": calls.Add(1)}), nil
		}),
	)
	require.NoError(t, err)

	const workers = 16
	var wg sync.WaitGroup
	toks := make([]string, workers)
	errs := make([]error, workers)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			toks[idx], errs[idx] = src.Token()
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "worker %d", i)
		assert.Equal(t, toks[0], toks[i])
	}
	assert.Equal(t, int32(1), calls.Load())
}

func TestWrap_FailClosedForCommandSource(t *testing.T) {
	var hits atomic.Int32
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer hubSrv.Close()

	src, err := NewCommandSource("helper", WithCommandRunner(func(_ []string) (string, error) {
		return "", errors.New("helper exited 1")
	}))
	require.NoError(t, err)

	hc := &http.Client{Transport: Wrap(http.DefaultTransport, src, HeaderProxyAuthorization)}
	req, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer scion_pat_secret")

	resp, err := hc.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "helper exited 1")
	assert.Equal(t, int32(0), hits.Load(), "must not transmit request or UAT when command helper fails")
}
