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

package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPublicSettings_DecodesUploads(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/settings/public", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"telemetryEnabled": true,
			"uploads": map[string]any{
				"maxAttachmentSize":    int64(25 << 20),
				"maxWorkspaceFileSize": int64(50 << 20),
			},
		})
	}))
	t.Cleanup(srv.Close)

	c, err := New(srv.URL)
	require.NoError(t, err)

	reader, ok := c.(PublicSettingsReader)
	require.True(t, ok, "hubclient must implement PublicSettingsReader")

	got, err := reader.PublicSettings(context.Background())
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.Uploads)
	assert.Equal(t, int64(25<<20), got.Uploads.MaxAttachmentSize)
	assert.Equal(t, int64(50<<20), got.Uploads.MaxWorkspaceFileSize)
}

func TestPublicSettings_AbsentUploads(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"telemetryEnabled":false}`))
	}))
	t.Cleanup(srv.Close)

	c, err := New(srv.URL)
	require.NoError(t, err)

	got, err := c.(PublicSettingsReader).PublicSettings(context.Background())
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Nil(t, got.Uploads)
}

func TestPublicSettings_HTTPError(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"error":{"code":"err","message":"boom"}}`))
			}))
			t.Cleanup(srv.Close)

			c, err := New(srv.URL)
			require.NoError(t, err)

			_, err = c.(PublicSettingsReader).PublicSettings(context.Background())
			require.Error(t, err)
			var apiErr *apiclient.APIError
			require.True(t, errors.As(err, &apiErr))
			assert.Equal(t, code, apiErr.StatusCode)
		})
	}
}
