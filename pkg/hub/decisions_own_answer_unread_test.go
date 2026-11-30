//go:build !no_sqlite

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

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type unreadCountSnapshot struct {
	Conversations int `json:"conversations"`
	Threads       int `json:"threads"`
	DMs           int `json:"dms"`
}

func getUnreadCountForUser(t *testing.T, srv *Server, u *store.User) unreadCountSnapshot {
	t.Helper()
	rr := doRequestAsUser(t, srv, u, http.MethodGet, "/api/v1/chat/unread-count", nil)
	require.Equal(t, http.StatusOK, rr.Code, "unread-count body: %s", rr.Body.String())
	var out unreadCountSnapshot
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	return out
}

func getTopicEntryForUser(t *testing.T, srv *Server, u *store.User, projectID, topicID string) chatTopicEntry {
	t.Helper()
	rr := doRequestAsUser(t, srv, u, http.MethodGet, "/api/v1/chat/spaces/"+projectID+"/threads", nil)
	require.Equal(t, http.StatusOK, rr.Code, "threads body: %s", rr.Body.String())
	var out chatTopicListResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	for _, entry := range out.Threads {
		if entry.ID == topicID {
			return entry
		}
	}
	t.Fatalf("topic %s not found in threads response: %s", topicID, rr.Body.String())
	return chatTopicEntry{}
}

func getDMEntryForUser(t *testing.T, srv *Server, u *store.User, dmKey string) chatDMEntry {
	t.Helper()
	rr := doRequestAsUser(t, srv, u, http.MethodGet, "/api/v1/chat/dms", nil)
	require.Equal(t, http.StatusOK, rr.Code, "dms body: %s", rr.Body.String())
	var out chatDMListResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	for _, entry := range out.DMs {
		if entry.ConversationKey == dmKey {
			return entry
		}
	}
	t.Fatalf("dm %s not found in dms response: %s", dmKey, rr.Body.String())
	return chatDMEntry{}
}

func getReadStateForUser(t *testing.T, srv *Server, u *store.User, convKey string) string {
	t.Helper()
	rr := doRequestAsUser(t, srv, u, http.MethodGet, "/api/v1/chat/conversations/"+url.PathEscape(convKey)+"/read", nil)
	require.Equal(t, http.StatusOK, rr.Code, "read-state body: %s", rr.Body.String())
	var out struct {
		LastReadMessageID string `json:"lastReadMessageId"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	return out.LastReadMessageID
}

func markConversationReadForUser(t *testing.T, srv *Server, u *store.User, convKey, msgID string) {
	t.Helper()
	rr := doRequestAsUser(t, srv, u, http.MethodPost, "/api/v1/chat/conversations/"+url.PathEscape(convKey)+"/read",
		map[string]string{"messageId": msgID})
	require.Equal(t, http.StatusOK, rr.Code, "mark-read body: %s", rr.Body.String())
}

// TestDecisionAnswer_OwnAnswerDoesNotMarkConversationUnread verifies that
// answering a single decision advances the answering user's read watermark
// past their own decision-response message (keeping the conversation read for
// them) while leaving the conversation unread for other participants.
func TestDecisionAnswer_OwnAnswerDoesNotMarkConversationUnread(t *testing.T) {
	t.Run("topic", func(t *testing.T) {
		f := newDecisionsFixture(t)
		ctx := context.Background()

		prompt, res := f.topicPrompt(t, oneDecision, false)
		f.srv.touchConversationActivity(ctx, f.topicID, prompt.ID)
		markConversationReadForUser(t, f.srv, f.alice, f.topicID, prompt.ID)
		markConversationReadForUser(t, f.srv, f.bob, f.topicID, prompt.ID)

		require.False(t, getTopicEntryForUser(t, f.srv, f.alice, f.project.ID, f.topicID).HasUnread)
		require.False(t, getTopicEntryForUser(t, f.srv, f.bob, f.project.ID, f.topicID).HasUnread)

		rr := f.answer(t, f.alice, res.Decisions[0].RowID, map[string]interface{}{"choice_id": "1"})
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		var ansResp DecisionAnswerResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &ansResp))
		require.NotEmpty(t, ansResp.ResponseMessageID)

		// Answering user (alice) must see the topic as read.
		aliceTopic := getTopicEntryForUser(t, f.srv, f.alice, f.project.ID, f.topicID)
		assert.False(t, aliceTopic.HasUnread, "answering user should not see own decision-response as unread")
		assert.Equal(t, ansResp.ResponseMessageID, aliceTopic.LastMessageID)
		assert.Equal(t, ansResp.ResponseMessageID, aliceTopic.LastReadMessageID)
		assert.Equal(t, ansResp.ResponseMessageID, getReadStateForUser(t, f.srv, f.alice, f.topicID))
		assert.Equal(t, 0, getUnreadCountForUser(t, f.srv, f.alice).Threads)

		// Other participant (bob) must still see the topic as unread.
		bobTopic := getTopicEntryForUser(t, f.srv, f.bob, f.project.ID, f.topicID)
		assert.True(t, bobTopic.HasUnread, "other participant should see decision-response as unread")
		assert.Equal(t, ansResp.ResponseMessageID, bobTopic.LastMessageID)
		assert.Equal(t, prompt.ID, bobTopic.LastReadMessageID)
		assert.Equal(t, 1, getUnreadCountForUser(t, f.srv, f.bob).Threads)
	})

	t.Run("dm", func(t *testing.T) {
		f := newDecisionsFixture(t)
		resp := f.sendPromptToBob(t, oneDecision, false)
		dmKey, err := messages.DMConversationKey("agent", f.agent.ID, "user", f.bob.ID)
		require.NoError(t, err)
		markConversationReadForUser(t, f.srv, f.bob, dmKey, resp.MessageID)
		require.False(t, getDMEntryForUser(t, f.srv, f.bob, dmKey).HasUnread)

		rr := f.answer(t, f.bob, resp.Decisions[0].RowID, map[string]interface{}{"choice_id": "1"})
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		var ansResp DecisionAnswerResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &ansResp))
		require.NotEmpty(t, ansResp.ResponseMessageID)

		bobDM := getDMEntryForUser(t, f.srv, f.bob, dmKey)
		assert.False(t, bobDM.HasUnread, "answering user should not see own DM decision-response as unread")
		assert.Equal(t, ansResp.ResponseMessageID, bobDM.LastMessageID)
		assert.Equal(t, ansResp.ResponseMessageID, getReadStateForUser(t, f.srv, f.bob, dmKey))
		assert.Equal(t, 0, getUnreadCountForUser(t, f.srv, f.bob).DMs)
	})
}

// TestDecisionSetAnswer_OwnAnswerDoesNotMarkConversationUnread verifies that
// answering a multi-decision set advances the answering user's read watermark
// past their own set decision-response message while leaving it unread for
// other participants.
func TestDecisionSetAnswer_OwnAnswerDoesNotMarkConversationUnread(t *testing.T) {
	t.Run("topic", func(t *testing.T) {
		f := newDecisionsFixture(t)
		ctx := context.Background()

		prompt, res := f.topicPrompt(t, threeDecisions, false)
		require.Len(t, res.Decisions, 3)
		f.srv.touchConversationActivity(ctx, f.topicID, prompt.ID)
		markConversationReadForUser(t, f.srv, f.alice, f.topicID, prompt.ID)
		markConversationReadForUser(t, f.srv, f.bob, f.topicID, prompt.ID)

		rr := f.submitSet(t, f.alice, prompt.ID, "",
			res.Decisions[0].RowID, "1",
			res.Decisions[1].RowID, "a",
			res.Decisions[2].RowID, "1")
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		out := decodeSetResponse(t, rr)
		require.NotEmpty(t, out.ResponseMessageID)

		aliceTopic := getTopicEntryForUser(t, f.srv, f.alice, f.project.ID, f.topicID)
		assert.False(t, aliceTopic.HasUnread, "answering user should not see own set decision-response as unread")
		assert.Equal(t, out.ResponseMessageID, aliceTopic.LastMessageID)
		assert.Equal(t, out.ResponseMessageID, aliceTopic.LastReadMessageID)
		assert.Equal(t, 0, getUnreadCountForUser(t, f.srv, f.alice).Threads)

		bobTopic := getTopicEntryForUser(t, f.srv, f.bob, f.project.ID, f.topicID)
		assert.True(t, bobTopic.HasUnread, "other participant should see set decision-response as unread")
		assert.Equal(t, out.ResponseMessageID, bobTopic.LastMessageID)
		assert.Equal(t, prompt.ID, bobTopic.LastReadMessageID)
		assert.Equal(t, 1, getUnreadCountForUser(t, f.srv, f.bob).Threads)
	})

	t.Run("dm", func(t *testing.T) {
		f := newDecisionsFixture(t)
		resp := f.sendSetToBob(t)
		dmKey, err := messages.DMConversationKey("agent", f.agent.ID, "user", f.bob.ID)
		require.NoError(t, err)
		markConversationReadForUser(t, f.srv, f.bob, dmKey, resp.MessageID)
		require.False(t, getDMEntryForUser(t, f.srv, f.bob, dmKey).HasUnread)

		r := resp.Decisions
		rr := f.submitSet(t, f.bob, resp.MessageID, "", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1")
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		out := decodeSetResponse(t, rr)
		require.NotEmpty(t, out.ResponseMessageID)

		bobDM := getDMEntryForUser(t, f.srv, f.bob, dmKey)
		assert.False(t, bobDM.HasUnread, "answering user should not see own DM set decision-response as unread")
		assert.Equal(t, out.ResponseMessageID, bobDM.LastMessageID)
		assert.Equal(t, out.ResponseMessageID, getReadStateForUser(t, f.srv, f.bob, dmKey))
		assert.Equal(t, 0, getUnreadCountForUser(t, f.srv, f.bob).DMs)
	})
}

// TestDecisionDismiss_OwnDismissDoesNotMarkConversationUnread verifies that
// dismissing a decision prompt advances the dismissing user's read watermark
// while leaving it unread for other participants.
func TestDecisionDismiss_OwnDismissDoesNotMarkConversationUnread(t *testing.T) {
	f := newDecisionsFixture(t)
	ctx := context.Background()
	f.srv.decisionClock = func() time.Time { return time.Now().UTC().Add(10 * time.Minute) }

	prompt, _ := f.topicPrompt(t, oneDecision, false)
	f.srv.touchConversationActivity(ctx, f.topicID, prompt.ID)
	markConversationReadForUser(t, f.srv, f.alice, f.topicID, prompt.ID)
	markConversationReadForUser(t, f.srv, f.bob, f.topicID, prompt.ID)

	rr := doRequestAsUser(t, f.srv, f.alice, http.MethodPost, "/api/v1/decision-prompts/"+prompt.ID+"/dismiss", map[string]string{})
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	var out DismissDecisionPromptResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	require.NotEmpty(t, out.ResponseMessageID)

	aliceTopic := getTopicEntryForUser(t, f.srv, f.alice, f.project.ID, f.topicID)
	assert.False(t, aliceTopic.HasUnread, "dismissing user should not see own dismiss response as unread")
	assert.Equal(t, out.ResponseMessageID, aliceTopic.LastReadMessageID)

	bobTopic := getTopicEntryForUser(t, f.srv, f.bob, f.project.ID, f.topicID)
	assert.True(t, bobTopic.HasUnread, "other participant should see dismiss response as unread")
	assert.Equal(t, prompt.ID, bobTopic.LastReadMessageID)
}

// TestDecisionInterpreted_AgentRecordedRemainsUnreadForUser verifies that an
// agent-recorded interpreted answer (authored by the agent, not directly by
// the user) still marks the conversation unread for the user so they see the
// recorded interpretation and can confirm or override it.
func TestDecisionInterpreted_AgentRecordedRemainsUnreadForUser(t *testing.T) {
	t.Run("single", func(t *testing.T) {
		f := newDecisionsFixture(t)
		ctx := context.Background()

		prompt, res := f.topicPrompt(t, oneDecision, false)
		reply := f.storeUserReply(t, f.alice, f.topicID, prompt.ConversationID, "web", "Yes, ship it.")
		f.srv.touchConversationActivity(ctx, f.topicID, reply.ID)
		markConversationReadForUser(t, f.srv, f.alice, f.topicID, reply.ID)
		markConversationReadForUser(t, f.srv, f.bob, f.topicID, reply.ID)

		rr := f.agentDecisionReq(t, f.agent, http.MethodPost, "/api/v1/agent/decisions/interpreted", RecordInterpretedRequest{
			SourceMessageID: reply.ID,
			Answers: []InterpretedAnswerInput{
				{Key: res.Decisions[0].Key, ChoiceID: "1"},
			},
		})
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		var out RecordInterpretedResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
		require.NotEmpty(t, out.ResponseMessageID)

		aliceTopic := getTopicEntryForUser(t, f.srv, f.alice, f.project.ID, f.topicID)
		assert.True(t, aliceTopic.HasUnread, "agent-recorded interpreted response should remain unread for the user")
		assert.Equal(t, reply.ID, aliceTopic.LastReadMessageID)

		bobTopic := getTopicEntryForUser(t, f.srv, f.bob, f.project.ID, f.topicID)
		assert.True(t, bobTopic.HasUnread, "agent-recorded interpreted response should remain unread for other participants")
	})

	t.Run("set", func(t *testing.T) {
		f := newDecisionsFixture(t)
		ctx := context.Background()

		prompt, res := f.topicPrompt(t, threeDecisions, false)
		require.Len(t, res.Decisions, 3)
		reply := f.storeUserReply(t, f.alice, f.topicID, prompt.ConversationID, "web", "Yes, extend, and yes.")
		f.srv.touchConversationActivity(ctx, f.topicID, reply.ID)
		markConversationReadForUser(t, f.srv, f.alice, f.topicID, reply.ID)
		markConversationReadForUser(t, f.srv, f.bob, f.topicID, reply.ID)

		rr := f.agentDecisionReq(t, f.agent, http.MethodPost, "/api/v1/agent/decisions/interpreted", RecordInterpretedRequest{
			SourceMessageID: reply.ID,
			Answers: []InterpretedAnswerInput{
				{Key: res.Decisions[0].Key, ChoiceID: "1"},
				{Key: res.Decisions[1].Key, ChoiceID: "a"},
				{Key: res.Decisions[2].Key, ChoiceID: "1"},
			},
		})
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		var out RecordInterpretedResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
		require.NotEmpty(t, out.ResponseMessageID)

		aliceTopic := getTopicEntryForUser(t, f.srv, f.alice, f.project.ID, f.topicID)
		assert.True(t, aliceTopic.HasUnread, "agent-recorded interpreted set response should remain unread for the user")
		assert.Equal(t, reply.ID, aliceTopic.LastReadMessageID)

		bobTopic := getTopicEntryForUser(t, f.srv, f.bob, f.project.ID, f.topicID)
		assert.True(t, bobTopic.HasUnread, "agent-recorded interpreted set response should remain unread for other participants")
	})
}
