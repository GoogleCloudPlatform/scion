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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerService_ChatBindings(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	var seenMethod, seenPath string
	var seenBody map[string]any

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		seenPath = r.URL.Path
		seenBody = nil
		if r.Body != nil && r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&seenBody)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat/bindings":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(ChatTriggerBinding{
				ID:             "bind-1",
				ProjectID:      "proj-1",
				ConversationID: "conv-1",
				BoundBy:        "user-1",
				CreatedAt:      now,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat/bindings":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(ListChatTriggerBindingsResponse{
				Bindings: []ChatTriggerBinding{{
					ID:             "bind-1",
					ProjectID:      "proj-1",
					ConversationID: "conv-1",
					BoundBy:        "user-1",
					CreatedAt:      now,
				}},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/chat/bindings/conv-1":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	c, err := New(ts.URL)
	require.NoError(t, err)
	svc := c.Triggers("proj-1")

	created, err := svc.CreateChatBinding(context.Background(), "conv-1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, seenMethod)
	assert.Equal(t, "/api/v1/projects/proj-1/trigger-sources/chat/bindings", seenPath)
	assert.Equal(t, "conv-1", seenBody["conversationId"])
	assert.Equal(t, "bind-1", created.ID)

	listed, err := svc.ListChatBindings(context.Background())
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, seenMethod)
	require.Len(t, listed.Bindings, 1)
	assert.Equal(t, "conv-1", listed.Bindings[0].ConversationID)

	err = svc.DeleteChatBinding(context.Background(), "conv-1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodDelete, seenMethod)
	assert.Equal(t, "/api/v1/projects/proj-1/trigger-sources/chat/bindings/conv-1", seenPath)
}
