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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProbeAttachmentUploads_MaxFileBytes(t *testing.T) {
	t.Run("artifact with max_file_bytes and delivery_max_bytes", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, chatAttachmentsPath, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uploads":            "artifact",
				"delivery_max_bytes": int64(32 << 20),
				"max_file_bytes":     int64(32 << 20),
			})
		}))
		t.Cleanup(srv.Close)

		c, err := New(srv.URL)
		require.NoError(t, err)
		got, err := c.(AttachmentUploader).ProbeAttachmentUploads(context.Background())
		require.NoError(t, err)
		assert.Equal(t, AttachmentUploadsArtifact, got.Uploads)
		require.NotNil(t, got.DeliveryMaxBytes)
		assert.Equal(t, int64(32<<20), *got.DeliveryMaxBytes)
		assert.Equal(t, int64(32<<20), got.MaxFileBytes)
	})

	t.Run("legacy with max_file_bytes", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uploads":        "legacy",
				"max_file_bytes": int64(10 << 20),
			})
		}))
		t.Cleanup(srv.Close)

		c, err := New(srv.URL)
		require.NoError(t, err)
		got, err := c.(AttachmentUploader).ProbeAttachmentUploads(context.Background())
		require.NoError(t, err)
		assert.Equal(t, AttachmentUploadsLegacy, got.Uploads)
		assert.Nil(t, got.DeliveryMaxBytes)
		assert.Equal(t, int64(10<<20), got.MaxFileBytes)
	})

	t.Run("old hub omitting max_file_bytes decodes zero", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"uploads":"legacy"}`))
		}))
		t.Cleanup(srv.Close)

		c, err := New(srv.URL)
		require.NoError(t, err)
		got, err := c.(AttachmentUploader).ProbeAttachmentUploads(context.Background())
		require.NoError(t, err)
		assert.Equal(t, AttachmentUploadsLegacy, got.Uploads)
		assert.Equal(t, int64(0), got.MaxFileBytes)
	})
}
