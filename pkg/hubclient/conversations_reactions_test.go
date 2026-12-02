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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestConversationService_Reactions(t *testing.T) {
	reactedAt := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)

	var lastMethod, lastRawPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastRawPath = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPut:
			_ = json.NewEncoder(w).Encode(ReactionChangeResponse{
				Changed:          true,
				HistoryMessageID: "hist-1",
				Reactions: store.MessageReactions{
					Rev: 1,
					Items: []store.ReactionSummary{
						{
							Emoji: "👍",
							Name:  "+1",
							Count: 1,
							Mine:  true,
							Actors: []store.ReactionActorView{
								{Kind: "agent", ID: "ag-1", Name: "code-reviewer", ReactedAt: reactedAt},
							},
						},
					},
				},
				Pushed: []ReactionPushedEntry{},
			})
		case http.MethodDelete:
			_ = json.NewEncoder(w).Encode(ReactionChangeResponse{
				Changed: true,
				Reactions: store.MessageReactions{
					Rev:   2,
					Items: []store.ReactionSummary{},
				},
				Pushed: []ReactionPushedEntry{},
			})
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(store.MessageReactions{
				Rev: 3,
				Items: []store.ReactionSummary{
					{
						Emoji: "👀",
						Name:  "eyes",
						Count: 2,
						Mine:  false,
						Actors: []store.ReactionActorView{
							{Kind: "user", ID: "u-1", Name: "Alice", ReactedAt: reactedAt},
							{Kind: "agent", ID: "ag-1", Name: "code-reviewer", ReactedAt: reactedAt.Add(time.Minute)},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)
	ctx := context.Background()

	// AddReaction with glyph percent-encodes the emoji segment.
	addResp, err := c.Conversations().AddReaction(ctx, "conv-1", "msg-1", "👍")
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, lastMethod)
	assert.Equal(t, "/api/v1/conversations/conv-1/messages/msg-1/reactions/%F0%9F%91%8D", lastRawPath)
	assert.True(t, addResp.Changed)
	assert.Equal(t, "hist-1", addResp.HistoryMessageID)
	require.Len(t, addResp.Reactions.Items, 1)
	assert.Equal(t, "👍", addResp.Reactions.Items[0].Emoji)

	// RemoveReaction with shortcode.
	rmResp, err := c.Conversations().RemoveReaction(ctx, "conv-1", "msg-1", "+1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodDelete, lastMethod)
	assert.Equal(t, "/api/v1/conversations/conv-1/messages/msg-1/reactions/+1", lastRawPath)
	assert.True(t, rmResp.Changed)
	assert.Equal(t, int64(2), rmResp.Reactions.Rev)
	assert.Empty(t, rmResp.Reactions.Items)

	// ListReactions GET detail route.
	detail, err := c.Conversations().ListReactions(ctx, "conv-1", "msg-1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, lastMethod)
	assert.Equal(t, "/api/v1/conversations/conv-1/messages/msg-1/reactions", lastRawPath)
	assert.Equal(t, int64(3), detail.Rev)
	require.Len(t, detail.Items, 1)
	assert.Equal(t, "👀", detail.Items[0].Emoji)
	assert.Len(t, detail.Items[0].Actors, 2)
}
