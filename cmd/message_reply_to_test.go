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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSendViaConversationRef_ReplyToFlagWirePayload(t *testing.T) {
	var captured []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/outbound-message") {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			var body map[string]any
			require.NoError(t, json.Unmarshal(raw, &body))
			captured = append(captured, body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message_id":      "msg-reply-1",
				"conversation_id": "conv-1234",
				"status":          "sent",
				"recipient":       "delegate:del-1",
				"recipient_id":    "del-1",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-reply-to"}

	t.Setenv("SCION_AGENT_NAME", "builder")
	origReplyTo := msgReplyTo
	t.Cleanup(func() { msgReplyTo = origReplyTo })

	ref := &messaging.Reference{Kind: messaging.RefConversation, Value: "conv-1234", Raw: "conv:conv-1234"}

	// With --reply-to set, reply_to_message_id is sent.
	msgReplyTo = "11111111-1111-1111-1111-111111111111"
	require.NoError(t, sendMessageViaConversation(hubCtx, ref, "All 42 tests passed.", false, false, nil))
	require.Len(t, captured, 1)
	assert.Equal(t, "11111111-1111-1111-1111-111111111111", captured[0]["reply_to_message_id"])

	// With --reply-to omitted, reply_to_message_id is omitted from JSON (old CLI compat).
	msgReplyTo = ""
	require.NoError(t, sendMessageViaConversation(hubCtx, ref, "Standalone update.", false, false, nil))
	require.Len(t, captured, 2)
	_, hasKey := captured[1]["reply_to_message_id"]
	assert.False(t, hasKey, "reply_to_message_id must be omitted when --reply-to is empty")
}

func TestSendViaAgentDM_ReplyToFlagWirePayload(t *testing.T) {
	var captured []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/message") {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			var body map[string]any
			require.NoError(t, json.Unmarshal(raw, &body))
			captured = append(captured, body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message_id":      "msg-dm-reply-1",
				"conversation_id": "conv-dm-1",
				"status":          "dispatched",
				"agent":           "reviewer",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-reply-to"}

	origReplyTo := msgReplyTo
	t.Cleanup(func() { msgReplyTo = origReplyTo })

	parentID := "22222222-2222-4222-8222-222222222222"
	ref := &messaging.Reference{Kind: messaging.RefAgent, Value: "reviewer", Raw: "@reviewer"}

	// Agent context @agent sends reply_to_message_id on /message.
	t.Setenv("SCION_AGENT_NAME", "builder")
	msgReplyTo = parentID
	require.NoError(t, sendMessageViaConversation(hubCtx, ref, "Fixed the lint warning.", false, false, nil))
	require.Len(t, captured, 1)
	assert.Equal(t, parentID, captured[0]["reply_to_message_id"])

	// Agent context @agent without --reply-to omits reply_to_message_id.
	msgReplyTo = ""
	require.NoError(t, sendMessageViaConversation(hubCtx, ref, "Ordinary DM.", false, false, nil))
	require.Len(t, captured, 2)
	assert.NotContains(t, captured[1], "reply_to_message_id")

	// Human context @agent also sends reply_to_message_id when set.
	t.Setenv("SCION_AGENT_NAME", "")
	msgReplyTo = parentID
	require.NoError(t, sendMessageViaConversation(hubCtx, ref, "Human follow-up.", false, false, nil))
	require.Len(t, captured, 3)
	assert.Equal(t, parentID, captured[2]["reply_to_message_id"])

	// Bare agent name via sendMessageViaHub also sends reply_to_message_id.
	t.Setenv("SCION_AGENT_NAME", "builder")
	msgReplyTo = parentID
	require.NoError(t, sendMessageViaHub(hubCtx, "reviewer", "Bare agent reply.", false, false))
	require.Len(t, captured, 4)
	assert.Equal(t, parentID, captured[3]["reply_to_message_id"])
}

func TestMessageCmd_ReplyToRejectedWithGroupRecipients(t *testing.T) {
	origReplyTo := msgReplyTo
	t.Cleanup(func() {
		msgReplyTo = origReplyTo
		rootCmd.SetArgs(nil)
		_ = messageCmd.Flags().Set("reply-to", "")
	})

	rootCmd.SetArgs([]string{"message", "group[agent:a,agent:b]", "hello", "--reply-to", "33333333-3333-4333-8333-333333333333"})
	err := rootCmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--reply-to cannot be used with group[] recipients")
}
