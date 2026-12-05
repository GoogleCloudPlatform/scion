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

package hostguard

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewTable_ConflictValidation(t *testing.T) {
	contentHost, ok := ParseOrigin("https://content.example-usercontent.com")
	require.True(t, ok)
	publicHost, ok := ParseOrigin("https://public.example.com")
	require.True(t, ok)
	hubHost, ok := ParseOrigin("https://hub.example.com")
	require.True(t, ok)
	agentHost, ok := ParseOrigin("https://agent.example.com")
	require.True(t, ok)

	t.Run("valid distinct roles", func(t *testing.T) {
		tbl, err := NewTable("hub.example.com", "agent.example.com",
			Role{Name: "content", Host: contentHost},
			Role{Name: "public_ingress", Host: publicHost},
		)
		require.NoError(t, err)
		r, ok := tbl.Lookup("content.example-usercontent.com")
		require.True(t, ok)
		assert.Equal(t, "content", r.Name)

		r, ok = tbl.Lookup("PUBLIC.EXAMPLE.COM.:443")
		require.True(t, ok)
		assert.Equal(t, "public_ingress", r.Name)

		_, ok = tbl.Lookup("hub.example.com")
		assert.False(t, ok)
	})

	t.Run("unset host rejected", func(t *testing.T) {
		_, err := NewTable("hub.example.com", "", Role{Name: "content"})
		require.ErrorIs(t, err, ErrInvalidHost)
	})

	t.Run("hub host conflict rejected", func(t *testing.T) {
		_, err := NewTable("hub.example.com", "", Role{Name: "content", Host: hubHost})
		require.ErrorIs(t, err, ErrHubHostConflict)
	})

	t.Run("agent host conflict rejected", func(t *testing.T) {
		_, err := NewTable("hub.example.com", "agent.example.com", Role{Name: "public_ingress", Host: agentHost})
		require.ErrorIs(t, err, ErrAgentHostConflict)
	})

	t.Run("duplicate host across roles rejected", func(t *testing.T) {
		sameHostDiffPort, ok := ParseOrigin("https://public.example.com:8443")
		require.True(t, ok)
		_, err := NewTable("hub.example.com", "",
			Role{Name: "content", Host: publicHost},
			Role{Name: "public_ingress", Host: sameHostDiffPort},
		)
		require.ErrorIs(t, err, ErrDuplicateHost)
	})
}

func TestGuard_ConfinesStripsAndMarks(t *testing.T) {
	type ctxKey struct{}
	roleHost, ok := ParseOrigin("https://public.example.com")
	require.True(t, ok)

	var refusedPath string
	tbl, err := NewTable("hub.example.com", "", Role{
		Name: "public_ingress",
		Host: roleHost,
		Match: func(r *http.Request) (any, bool) {
			if r.URL.Path == "/healthz" {
				return "health", true
			}
			return nil, false
		},
		StripHeaders: func(h http.Header, matched any) {
			if matched == "health" {
				h.Del("X-Custom-Secret")
			}
		},
		WrapWriter: func(w http.ResponseWriter) http.ResponseWriter {
			w.Header().Set("X-Guard-Applied", "1")
			return w
		},
		MarkContext: func(ctx context.Context) context.Context {
			return context.WithValue(ctx, ctxKey{}, true)
		},
		Refuse: func(w http.ResponseWriter, r *http.Request) {
			refusedPath = r.URL.Path
			w.WriteHeader(http.StatusNotFound)
		},
	})
	require.NoError(t, err)

	var sawCookie, sawAuth, sawCustom string
	var sawMarked bool
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawCookie = r.Header.Get("Cookie")
		sawAuth = r.Header.Get("Authorization")
		sawCustom = r.Header.Get("X-Custom-Secret")
		sawMarked, _ = r.Context().Value(ctxKey{}).(bool)
		w.WriteHeader(http.StatusOK)
	})

	h := Guard(func(*http.Request) *Table { return tbl })(inner)

	// Admitted request: headers stripped, context marked, writer wrapped.
	req := httptest.NewRequest(http.MethodGet, "https://public.example.com/healthz", nil)
	req.Host = "public.example.com"
	req.Header.Set("Cookie", "sid=1")
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("X-Custom-Secret", "secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "1", rec.Header().Get("X-Guard-Applied"))
	assert.Empty(t, sawCookie)
	assert.Empty(t, sawAuth)
	assert.Empty(t, sawCustom)
	assert.True(t, sawMarked)
	// Caller's original request headers must not be mutated.
	assert.Equal(t, "sid=1", req.Header.Get("Cookie"))

	// Refused request: inner handler not called, Refuse runs with wrapped writer.
	sawMarked = false
	req2 := httptest.NewRequest(http.MethodGet, "https://public.example.com/secret", nil)
	req2.Host = "public.example.com"
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	assert.Equal(t, http.StatusNotFound, rec2.Code)
	assert.Equal(t, "1", rec2.Header().Get("X-Guard-Applied"))
	assert.Equal(t, "/secret", refusedPath)
	assert.False(t, sawMarked)

	// Hub host request: passes through untouched.
	req3 := httptest.NewRequest(http.MethodGet, "https://hub.example.com/secret", nil)
	req3.Host = "hub.example.com"
	req3.Header.Set("Cookie", "sid=1")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	assert.Equal(t, http.StatusOK, rec3.Code)
	assert.Empty(t, rec3.Header().Get("X-Guard-Applied"))
	assert.Equal(t, "sid=1", sawCookie)
	assert.False(t, sawMarked)
}

func TestGuard_StripsNonCanonicalCookieAndAuthorizationKeys(t *testing.T) {
	roleHost, ok := ParseOrigin("https://public.example.com")
	require.True(t, ok)

	tbl, err := NewTable("hub.example.com", "", Role{
		Name: "public_ingress",
		Host: roleHost,
		Match: func(*http.Request) (any, bool) {
			return nil, true
		},
	})
	require.NoError(t, err)

	var gotHeaders http.Header
	h := Guard(func(*http.Request) *Table { return tbl })(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "https://public.example.com/healthz", nil)
	req.Host = "public.example.com"
	rawReq := map[string][]string(req.Header)
	rawReq["cookie"] = []string{"sid=noncanon"}
	rawReq["COOKIE"] = []string{"sid=upper"}
	rawReq["authorization"] = []string{"Bearer noncanon"}
	rawReq["AUTHORIZATION"] = []string{"Bearer upper"}
	rawReq["x-benign"] = []string{"keep"}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	rawGot := map[string][]string(gotHeaders)
	assert.Empty(t, rawGot["cookie"])
	assert.Empty(t, rawGot["COOKIE"])
	assert.Empty(t, rawGot["authorization"])
	assert.Empty(t, rawGot["AUTHORIZATION"])
	assert.Empty(t, gotHeaders.Get("Cookie"))
	assert.Empty(t, gotHeaders.Get("Authorization"))
	assert.Equal(t, []string{"keep"}, rawGot["x-benign"])
}
