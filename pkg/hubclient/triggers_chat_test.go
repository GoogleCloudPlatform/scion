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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerService_ChatSources(t *testing.T) {
	now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	boolPtr := func(v bool) *bool { return &v }
	var seenMethod, seenPath string
	var seenBody map[string]any

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		seenPath = r.URL.Path
		seenBody = nil
		if r.Body != nil && r.Method == http.MethodPut {
			_ = json.NewDecoder(r.Body).Decode(&seenBody)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(ChatTriggerSources{
				Group:        true,
				Direct:       true,
				DirectActive: false,
				UpdatedBy:    "user-uuid-1",
				UpdatedAt:    &now,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(ChatTriggerSources{
				Group:        true,
				Direct:       true,
				DirectActive: true,
				UpdatedBy:    "user-uuid-2",
				UpdatedAt:    &now,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(ChatTriggerSources{
				Group:        false,
				Direct:       false,
				DirectActive: false,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/projects/proj-exp-off/trigger-sources/chat":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "validation_error",
					"message": "Direct chat triggers require the hub.chat_triggers_direct experiment to be enabled",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	c, err := New(ts.URL)
	require.NoError(t, err)

	ctx := context.Background()

	got, err := c.Triggers("proj-1").GetChatSources(ctx)
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, seenMethod)
	assert.Equal(t, "/api/v1/projects/proj-1/trigger-sources/chat", seenPath)
	assert.True(t, got.Group)
	assert.True(t, got.Direct)
	assert.False(t, got.DirectActive)
	assert.Equal(t, "user-uuid-1", got.UpdatedBy)
	require.NotNil(t, got.UpdatedAt)
	assert.True(t, got.UpdatedAt.Equal(now))

	// Partial PUT sends only the specified field (direct omitted).
	updated, err := c.Triggers("proj-1").PutChatSources(ctx, PutChatTriggerSourcesRequest{
		Group: boolPtr(true),
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, seenMethod)
	assert.Equal(t, "/api/v1/projects/proj-1/trigger-sources/chat", seenPath)
	assert.Equal(t, map[string]any{"group": true}, seenBody)
	assert.True(t, updated.Group)
	assert.True(t, updated.Direct)
	assert.True(t, updated.DirectActive)
	assert.Equal(t, "user-uuid-2", updated.UpdatedBy)

	// Explicit direct=false omits group.
	_, err = c.Triggers("proj-1").PutChatSources(ctx, PutChatTriggerSourcesRequest{
		Direct: boolPtr(false),
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"direct": false}, seenBody)

	cleared, err := c.Triggers("proj-1").DeleteChatSources(ctx)
	require.NoError(t, err)
	assert.Equal(t, http.MethodDelete, seenMethod)
	assert.Equal(t, "/api/v1/projects/proj-1/trigger-sources/chat", seenPath)
	assert.False(t, cleared.Group)
	assert.False(t, cleared.Direct)
	assert.False(t, cleared.DirectActive)
	assert.Empty(t, cleared.UpdatedBy)
	assert.Nil(t, cleared.UpdatedAt)

	_, err = c.Triggers("proj-exp-off").PutChatSources(ctx, PutChatTriggerSourcesRequest{
		Direct: boolPtr(true),
	})
	require.Error(t, err)
	var apiErr *apiclient.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Contains(t, err.Error(), "hub.chat_triggers_direct")
}
