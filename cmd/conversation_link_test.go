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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestEncodeURIComponent(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain", in: "topic-99", want: "topic-99"},
		{name: "dm key colons", in: "dm:agent:a-1:user:u-1", want: "dm%3Aagent%3Aa-1%3Auser%3Au-1"},
		{name: "js unescaped punctuation", in: "a-b_c.d!e~f*g'h(i)j", want: "a-b_c.d!e~f*g'h(i)j"},
		{name: "reserved and space", in: "p/1?a=b&c=d#frag +@$,;%", want: "p%2F1%3Fa%3Db%26c%3Dd%23frag%20%2B%40%24%2C%3B%25"},
		{name: "utf8 multibyte", in: "café", want: "caf%C3%A9"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, encodeURIComponent(tt.in))
		})
	}
}

func TestBuildConversationPermalink(t *testing.T) {
	tests := []struct {
		name      string
		hubURL    string
		projectID string
		convKey   string
		msgID     string
		want      string
		wantErr   bool
	}{
		{
			name:      "space thread without message",
			hubURL:    "https://scion.example.com",
			projectID: "proj-1",
			convKey:   "topic-99",
			want:      "https://scion.example.com/chat/space/proj-1/thread/topic-99",
		},
		{
			name:      "space thread with message and trailing slash on hub URL",
			hubURL:    "https://scion.example.com/",
			projectID: "proj-1",
			convKey:   "topic-99",
			msgID:     "msg-sr-thread",
			want:      "https://scion.example.com/chat/space/proj-1/thread/topic-99#msg-msg-sr-thread",
		},
		{
			name:    "dm without message",
			hubURL:  "https://scion.example.com",
			convKey: "dm:agent:agent-1:user:user-1",
			want:    "https://scion.example.com/chat/dm/dm%3Aagent%3Aagent-1%3Auser%3Auser-1",
		},
		{
			name:    "dm with message",
			hubURL:  "https://scion.example.com",
			convKey: "dm:agent:agent-1:user:user-1",
			msgID:   "msg-sr-dm",
			want:    "https://scion.example.com/chat/dm/dm%3Aagent%3Aagent-1%3Auser%3Auser-1#msg-msg-sr-dm",
		},
		{
			name:      "special characters in project, key, and message ID",
			hubURL:    "https://hub.example.com/base/",
			projectID: "org/proj 1?x=1",
			convKey:   "topic:a/b#c+d",
			msgID:     "m/1?a=b#c d",
			want:      "https://hub.example.com/base/chat/space/org%2Fproj%201%3Fx%3D1/thread/topic%3Aa%2Fb%23c%2Bd#msg-m%2F1%3Fa%3Db%23c%20d",
		},
		{
			name:      "empty hub URL",
			hubURL:    "",
			projectID: "proj-1",
			convKey:   "topic-1",
			wantErr:   true,
		},
		{
			name:      "empty conversation key",
			hubURL:    "https://scion.example.com",
			projectID: "proj-1",
			convKey:   "",
			wantErr:   true,
		},
		{
			name:      "non-DM missing project ID",
			hubURL:    "https://scion.example.com",
			projectID: "",
			convKey:   "topic-1",
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildConversationPermalink(tt.hubURL, tt.projectID, tt.convKey, tt.msgID)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestExtractConversationLinkTarget(t *testing.T) {
	projID := "proj-1"

	t.Run("native group thread", func(t *testing.T) {
		p, k, err := extractConversationLinkTarget(&hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:          "conv-1",
				Kind:        "group",
				Surface:     "native",
				ProjectID:   &projID,
				ExternalRef: "thread:proj-1:topic-42",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "proj-1", p)
		assert.Equal(t, "topic-42", k)
	})

	t.Run("native direct", func(t *testing.T) {
		p, k, err := extractConversationLinkTarget(&hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:          "conv-2",
				Kind:        "direct",
				Surface:     "native",
				ExternalRef: "dm:agent:a-1:user:u-1",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "", p)
		assert.Equal(t, "dm:agent:a-1:user:u-1", k)
	})

	t.Run("non-native surface rejected", func(t *testing.T) {
		_, _, err := extractConversationLinkTarget(&hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:          "conv-3",
				Kind:        "group",
				Surface:     "discord",
				ExternalRef: "thread:proj-1:topic-42",
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not native")
	})

	t.Run("unlinked native group rejected", func(t *testing.T) {
		_, _, err := extractConversationLinkTarget(&hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:          "conv-4",
				Kind:        "group",
				Surface:     "native",
				ProjectID:   &projID,
				ExternalRef: "",
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not linked")
	})

	t.Run("direct without dm key rejected", func(t *testing.T) {
		_, _, err := extractConversationLinkTarget(&hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:          "conv-5",
				Kind:        "direct",
				Surface:     "native",
				ExternalRef: "not-a-dm-key",
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dm:")
	})
}

func TestExecuteConversationLink_GroupAndDM_TextAndJSON(t *testing.T) {
	const (
		groupConvID = "11111111-1111-4111-8111-111111111111"
		dmConvID    = "22222222-2222-4222-8222-222222222222"
		msgID       = "33333333-3333-4333-8333-333333333333"
	)
	projID := "proj-alpha"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/conversations/" + groupConvID:
			_ = json.NewEncoder(w).Encode(hubclient.ConversationDetail{
				Conversation: store.Conversation{
					ID:          groupConvID,
					Kind:        "group",
					Surface:     "native",
					ProjectID:   &projID,
					ExternalRef: "thread:proj-alpha:topic-release",
				},
			})
		case "/api/v1/conversations/" + dmConvID:
			_ = json.NewEncoder(w).Encode(hubclient.ConversationDetail{
				Conversation: store.Conversation{
					ID:          dmConvID,
					Kind:        "direct",
					Surface:     "native",
					ExternalRef: "dm:agent:a-1:user:u-1",
				},
			})
		case "/api/v1/conversations/" + groupConvID + "/messages/" + msgID:
			_ = json.NewEncoder(w).Encode(store.Message{
				ID:             msgID,
				ConversationID: groupConvID,
				Msg:            "hello",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "not found"},
			})
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	t.Run("group text without message", func(t *testing.T) {
		var buf bytes.Buffer
		err := executeConversationLink(context.Background(), client, "", "https://hub.example.com", "conv:"+groupConvID, "", false, &buf)
		require.NoError(t, err)
		assert.Equal(t, "https://hub.example.com/chat/space/proj-alpha/thread/topic-release\n", buf.String())
	})

	t.Run("group json with message", func(t *testing.T) {
		var buf bytes.Buffer
		err := executeConversationLink(context.Background(), client, "", "https://hub.example.com/", "conv:"+groupConvID, msgID, true, &buf)
		require.NoError(t, err)

		var got conversationLinkResult
		require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
		assert.Equal(t, "https://hub.example.com/chat/space/proj-alpha/thread/topic-release#msg-"+msgID, got.URL)
		assert.Equal(t, "https://hub.example.com", got.HubPublicURL)
		assert.Equal(t, "proj-alpha", got.ProjectID)
		assert.Equal(t, groupConvID, got.ConversationID)
		assert.Equal(t, "topic-release", got.ConversationKey)
		assert.Equal(t, msgID, got.MessageID)
	})

	t.Run("dm json omits projectId and messageId when absent", func(t *testing.T) {
		var buf bytes.Buffer
		err := executeConversationLink(context.Background(), client, "", "https://hub.example.com", dmConvID, "", true, &buf)
		require.NoError(t, err)

		var raw map[string]any
		require.NoError(t, json.Unmarshal(buf.Bytes(), &raw))
		assert.Equal(t, "https://hub.example.com/chat/dm/dm%3Aagent%3Aa-1%3Auser%3Au-1", raw["url"])
		assert.Equal(t, "https://hub.example.com", raw["hubPublicUrl"])
		assert.Equal(t, dmConvID, raw["conversationId"])
		assert.Equal(t, "dm:agent:a-1:user:u-1", raw["conversationKey"])
		_, hasProject := raw["projectId"]
		_, hasMessage := raw["messageId"]
		assert.False(t, hasProject, "projectId should be omitted for DM conversations")
		assert.False(t, hasMessage, "messageId should be omitted when no message ID is provided")
	})

	t.Run("message not in conversation returns not-found error", func(t *testing.T) {
		var buf bytes.Buffer
		err := executeConversationLink(context.Background(), client, "", "https://hub.example.com", "conv:"+groupConvID, "44444444-4444-4444-8444-444444444444", false, &buf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get message")
		assert.Empty(t, buf.String())
	})

	t.Run("truncated message ID gets standard hint", func(t *testing.T) {
		var buf bytes.Buffer
		err := executeConversationLink(context.Background(), client, "", "https://hub.example.com", "conv:"+groupConvID, "33333333", false, &buf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "full 36-character message ID is required")
		assert.Empty(t, buf.String())
	})
}

func TestExecuteConversationLink_InaccessibleAndUnknownConversation(t *testing.T) {
	const (
		forbiddenConvID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		missingConvID   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	)

	var msgHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/conversations/" + forbiddenConvID:
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "forbidden", "message": "access denied"},
			})
		case "/api/v1/conversations/" + missingConvID:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "conversation not found"},
			})
		default:
			msgHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	t.Run("forbidden conversation returns standard access error without extra disclosure", func(t *testing.T) {
		var buf bytes.Buffer
		err := executeConversationLink(context.Background(), client, "", "https://hub.example.com", "conv:"+forbiddenConvID, "msg-1", false, &buf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get conversation: access denied for conversation "+forbiddenConvID)
		assert.Empty(t, buf.String())
		assert.Zero(t, msgHits.Load(), "must not query messages when conversation access is denied")
	})

	t.Run("unknown conversation returns standard not-found error", func(t *testing.T) {
		var buf bytes.Buffer
		err := executeConversationLink(context.Background(), client, "", "https://hub.example.com", "conv:"+missingConvID, "", false, &buf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get conversation:")
		assert.Empty(t, buf.String())
	})
}

func TestConversationLink_AllowedGatesAndRegistration(t *testing.T) {
	assert.True(t, agentAllowed["conversation.link"], "agentAllowed must include conversation.link")
	assert.True(t, windowsAllowed["conversation.link"], "windowsAllowed must include conversation.link")

	found := resolveCommandPath(rootCmd, "conversation.link")
	require.NotNil(t, found, "conversation.link must resolve to a registered command")
	assert.Equal(t, conversationLinkCmd, found)

	// Accepts 1 or 2 positional arguments only.
	assert.Error(t, conversationLinkCmd.Args(conversationLinkCmd, []string{}))
	assert.NoError(t, conversationLinkCmd.Args(conversationLinkCmd, []string{"conv:11111111-1111-4111-8111-111111111111"}))
	assert.NoError(t, conversationLinkCmd.Args(conversationLinkCmd, []string{"conv:11111111-1111-4111-8111-111111111111", "msg-1"}))
	assert.Error(t, conversationLinkCmd.Args(conversationLinkCmd, []string{"a", "b", "c"}))
}
