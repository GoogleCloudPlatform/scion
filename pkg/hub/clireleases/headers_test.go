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

package clireleases

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestVersionHeadersMiddleware(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	t.Run("authenticated API request with hosting enabled", func(t *testing.T) {
		mw := VersionHeadersMiddleware(
			func(*http.Request) bool { return true },
			func() string { return "v0.12.0" },
			func(context.Context) bool { return true },
		)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		rec := httptest.NewRecorder()
		mw(okHandler).ServeHTTP(rec, req)

		assert.Equal(t, "v0.12.0", rec.Header().Get(HeaderHubVersion))
		assert.Equal(t, "enabled", rec.Header().Get(HeaderCLIHosting))
	})

	t.Run("authenticated API request with hosting disabled", func(t *testing.T) {
		mw := VersionHeadersMiddleware(
			func(*http.Request) bool { return true },
			func() string { return "v0.12.0" },
			func(context.Context) bool { return false },
		)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		rec := httptest.NewRecorder()
		mw(okHandler).ServeHTTP(rec, req)

		assert.Equal(t, "v0.12.0", rec.Header().Get(HeaderHubVersion))
		assert.Empty(t, rec.Header().Get(HeaderCLIHosting))
	})

	t.Run("unauthenticated or non-API request gets no version headers", func(t *testing.T) {
		mwUnauth := VersionHeadersMiddleware(
			func(*http.Request) bool { return false },
			func() string { return "v0.12.0" },
			func(context.Context) bool { return true },
		)
		rec := httptest.NewRecorder()
		mwUnauth(okHandler).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil))
		assert.Empty(t, rec.Header().Get(HeaderHubVersion))
		assert.Empty(t, rec.Header().Get(HeaderCLIHosting))

		mwAuth := VersionHeadersMiddleware(
			func(*http.Request) bool { return true },
			func() string { return "v0.12.0" },
			func(context.Context) bool { return true },
		)
		rec2 := httptest.NewRecorder()
		mwAuth(okHandler).ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		assert.Empty(t, rec2.Header().Get(HeaderHubVersion))
		assert.Empty(t, rec2.Header().Get(HeaderCLIHosting))
	})
}
