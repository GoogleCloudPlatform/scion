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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

	t.Run("error and refusal responses (4xx/5xx) omit version headers", func(t *testing.T) {
		mw := VersionHeadersMiddleware(
			func(*http.Request) bool { return true },
			func() string { return "v0.12.0" },
			func(context.Context) bool { return true },
		)
		for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
			rec := httptest.NewRecorder()
			mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil))
			assert.Equal(t, status, rec.Code)
			assert.Empty(t, rec.Header().Get(HeaderHubVersion))
			assert.Empty(t, rec.Header().Get(HeaderCLIHosting))
		}
	})
}

type countingSettingStore struct {
	inner    *memSettingStore
	getCalls atomic.Int32
}

func (c *countingSettingStore) GetHubSetting(ctx context.Context, section string) (*store.HubSetting, error) {
	c.getCalls.Add(1)
	return c.inner.GetHubSetting(ctx, section)
}

func (c *countingSettingStore) UpsertHubSetting(ctx context.Context, section string, value json.RawMessage, updatedBy string, expectedRevision int64, source string) (*store.HubSetting, error) {
	return c.inner.UpsertHubSetting(ctx, section, value, updatedBy, expectedRevision, source)
}

type countingDeps struct {
	*testDeps
	cs    *countingSettingStore
	nowFn func() time.Time
}

func (d *countingDeps) Store() HubSettingStore { return d.cs }
func (d *countingDeps) Now() time.Time         { return d.nowFn() }

func TestIsHostingEnabled_TTLCacheAndImmediateInvalidation(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	cs := &countingSettingStore{inner: newMemSettingStore()}
	deps := &countingDeps{
		testDeps: &testDeps{
			expEnabled: true,
			hubVersion: "v0.12.0",
		},
		cs:    cs,
		nowFn: func() time.Time { return now },
	}
	svc := NewService(deps)

	// 1. Initial call hits the store once and caches false.
	assert.False(t, svc.IsHostingEnabled(context.Background()))
	assert.Equal(t, int32(1), cs.getCalls.Load())

	// 2. Repeated calls within TTL reuse the cached value without hitting store.
	now = now.Add(2 * time.Second)
	assert.False(t, svc.IsHostingEnabled(context.Background()))
	assert.False(t, svc.IsHostingEnabled(context.Background()))
	assert.Equal(t, int32(1), cs.getCalls.Load())

	// 3. UpdateConfig immediately invalidates the cache so toggling takes effect right away.
	enabled := true
	_, _, err := svc.UpdateConfig(context.Background(), UpdateConfigRequest{Enabled: &enabled}, "admin@example.com", "u-1")
	require.NoError(t, err)
	callsAfterUpdate := cs.getCalls.Load()

	assert.True(t, svc.IsHostingEnabled(context.Background()))
	assert.Equal(t, callsAfterUpdate+1, cs.getCalls.Load())

	// 4. Subsequent call within TTL reuses cached true.
	now = now.Add(2 * time.Second)
	assert.True(t, svc.IsHostingEnabled(context.Background()))
	assert.Equal(t, callsAfterUpdate+1, cs.getCalls.Load())

	// 5. After TTL expires, store is queried again.
	now = now.Add(hostingEnabledCacheTTL + time.Second)
	assert.True(t, svc.IsHostingEnabled(context.Background()))
	assert.Equal(t, callsAfterUpdate+2, cs.getCalls.Load())
}
