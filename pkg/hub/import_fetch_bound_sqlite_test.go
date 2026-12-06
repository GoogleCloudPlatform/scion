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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew_ImportFetchMaxConcurrentDefaultAndOverride(t *testing.T) {
	s, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	srvDefault, err := newTestHubServer(t, ServerConfig{}, s)
	require.NoError(t, err)
	assert.Equal(t, DefaultImportFetchMaxConcurrent, srvDefault.config.ImportFetchMaxConcurrent)
	assert.Equal(t, DefaultImportFetchMaxConcurrent, cap(srvDefault.importFetchGateFor().slots))

	srvOverride, err := newTestHubServer(t, ServerConfig{ImportFetchMaxConcurrent: 3}, s)
	require.NoError(t, err)
	assert.Equal(t, 3, srvOverride.config.ImportFetchMaxConcurrent)
	assert.Equal(t, 3, cap(srvOverride.importFetchGateFor().slots))
}

func TestResourcesDiscoverAndImport_HTTPBusyResponseWhenGateFull(t *testing.T) {
	srv, _ := testInstallSourceServer(t)
	allow, err := config.NormalizeAllowedImportSources([]string{"https://artifacts.example.com/"})
	require.NoError(t, err)
	srv.config.AllowedImportSources = allow
	srv.config.ImportFetchMaxConcurrent = 1

	archive := validImportFetchTarGz(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})

	prev := importDownloadOverride
	importDownloadOverride = func(ctx context.Context, rawURL, authorization string) ([]byte, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return archive, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	t.Cleanup(func() { importDownloadOverride = prev })

	// Start one in-flight remote discover request that holds the single slot.
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		body := `{"kind":"template","scope":"global","sourceUrl":"https://artifacts.example.com/bundle.tar.gz"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/resources/discover", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		firstDone <- rec
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first discover to acquire fetch slot")
	}

	// Second concurrent JSON request gets 429 import_fetch_busy + Retry-After.
	{
		body := `{"kind":"template","scope":"global","sourceUrl":"https://artifacts.example.com/other.tar.gz"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/resources/discover", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.Equal(t, "5", rec.Header().Get("Retry-After"))
		var resp struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeImportFetchBusy, resp.Error.Code)
		assert.Contains(t, resp.Error.Message, "retry later")
		assert.NotContains(t, resp.Error.Message, "artifacts.example.com")
	}

	// Second concurrent NDJSON streaming import gets an in-band import_fetch_busy error event.
	{
		body := `{"kind":"template","scope":"global","sourceUrl":"https://artifacts.example.com/stream.tar.gz"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/resources/import", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/x-ndjson")
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var ev ResourceImportEvent
		require.NoError(t, json.Unmarshal(bytes.TrimSpace(rec.Body.Bytes()), &ev), rec.Body.String())
		assert.Equal(t, ImportEventError, ev.Type)
		assert.Equal(t, ErrCodeImportFetchBusy, ev.Code)
		assert.Equal(t, int64(5), ev.RetryAfterSeconds)
		assert.Contains(t, ev.Reason, "retry later")
	}

	// Release the first fetch and confirm both it and a subsequent request succeed.
	close(release)
	firstRec := <-firstDone
	require.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())

	body := `{"kind":"template","scope":"global","sourceUrl":"https://artifacts.example.com/after.tar.gz"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/resources/discover", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
