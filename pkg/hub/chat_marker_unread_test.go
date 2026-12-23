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
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatUnread_MembershipMarkerAsNewestItemClearsOnView(t *testing.T) {
	ctx := context.Background()

	type unreadView struct {
		threadHasUnread bool
		lastMessageID   string
		lastReadID      string
		spaceUnread     int
		badgeThreads    int
		badgeTotal      int
	}

	readUnreadView := func(t *testing.T, f *chatFixture, userID, projectID, topicID string) unreadView {
		t.Helper()

		threadsRec := f.session(t, userID, http.MethodGet, "/api/v1/chat/spaces/"+projectID+"/threads", nil)
		require.Equal(t, http.StatusOK, threadsRec.Code, threadsRec.Body.String())
		var threadsResp chatTopicListResponse
		require.NoError(t, json.Unmarshal(threadsRec.Body.Bytes(), &threadsResp))
		var found *chatTopicEntry
		for i := range threadsResp.Threads {
			if threadsResp.Threads[i].ID == topicID {
				found = &threadsResp.Threads[i]
				break
			}
		}
		require.NotNil(t, found, "topic %s not in threads list", topicID)

		spacesRec := f.session(t, userID, http.MethodGet, "/api/v1/chat/spaces", nil)
		require.Equal(t, http.StatusOK, spacesRec.Code, spacesRec.Body.String())
		var spacesResp struct {
			Spaces []struct {
				ProjectID   string `json:"projectId"`
				UnreadCount int    `json:"unreadCount"`
			} `json:"spaces"`
		}
		require.NoError(t, json.Unmarshal(spacesRec.Body.Bytes(), &spacesResp))
		spaceUnread := -1
		for _, sp := range spacesResp.Spaces {
			if sp.ProjectID == projectID {
				spaceUnread = sp.UnreadCount
				break
			}
		}
		require.NotEqual(t, -1, spaceUnread, "project %s not in spaces list", projectID)

		countRec := f.session(t, userID, http.MethodGet, "/api/v1/chat/unread-count", nil)
		require.Equal(t, http.StatusOK, countRec.Code, countRec.Body.String())
		var countResp chatUnreadCountResponse
		require.NoError(t, json.Unmarshal(countRec.Body.Bytes(), &countResp))

		return unreadView{
			threadHasUnread: found.HasUnread,
			lastMessageID:   found.LastMessageID,
			lastReadID:      found.LastReadMessageID,
			spaceUnread:     spaceUnread,
			badgeThreads:    countResp.Threads,
			badgeTotal:      countResp.Conversations,
		}
	}

	newestHistoryMessage := func(t *testing.T, f *chatFixture, userID, topicID string) store.Message {
		t.Helper()
		rec := f.session(t, userID, http.MethodGet, "/api/v1/chat/conversations/"+topicID+"/messages", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var hist chatHistoryResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &hist))
		require.NotEmpty(t, hist.Messages)
		return hist.Messages[0]
	}

	markRead := func(t *testing.T, f *chatFixture, userID, topicID, messageID string) {
		t.Helper()
		rec := f.session(t, userID, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/read", map[string]string{
			"messageId": messageID,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	sendRegularMessage := func(t *testing.T, f *chatFixture, userID, topicID, content string) string {
		t.Helper()
		rec := f.session(t, userID, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages", map[string]string{
			"content": content,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var resp chatMessageResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotEmpty(t, resp.ID)
		return resp.ID
	}

	setupGroupParticipants := func(t *testing.T, f *chatFixture, convID string) {
		t.Helper()
		for _, uid := range []string{f.member, f.owner} {
			require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
				ID:             uuid.NewString(),
				ConversationID: convID,
				PrincipalKind:  "user",
				PrincipalID:    uid,
				Role:           "member",
				JoinedAt:       time.Now().UTC(),
			}))
		}
	}

	t.Run("after_regular_message_and_followup_regular_message", func(t *testing.T) {
		f := newChatFixture(t)
		topic, err := f.wcs.GetTopic(ctx, f.topicA)
		require.NoError(t, err)
		require.NotNil(t, topic)
		convID := topic.ConversationID
		setupGroupParticipants(t, f, convID)

		// 1. Alice sends a regular message M1.
		m1ID := sendRegularMessage(t, f, f.member, f.topicA, "hello team")

		aliceAfterM1 := readUnreadView(t, f, f.member, f.projA, f.topicA)
		assert.False(t, aliceAfterM1.threadHasUnread)
		assert.Equal(t, 0, aliceAfterM1.spaceUnread)
		assert.Equal(t, 0, aliceAfterM1.badgeThreads)

		bobAfterM1 := readUnreadView(t, f, f.owner, f.projA, f.topicA)
		assert.True(t, bobAfterM1.threadHasUnread)
		assert.Equal(t, m1ID, bobAfterM1.lastMessageID)
		assert.Equal(t, 1, bobAfterM1.spaceUnread)
		assert.Equal(t, 1, bobAfterM1.badgeThreads)
		assert.Equal(t, 1, bobAfterM1.badgeTotal)

		// 2. Alice adds agentA so the "added to the conversation" marker is newest.
		addRec := f.session(t, f.member, http.MethodPost, "/api/v1/conversations/"+convID+"/participants", map[string]string{
			"principalKind": "agent",
			"principalId":   f.agentA.ID,
		})
		require.Equal(t, http.StatusCreated, addRec.Code, addRec.Body.String())

		newest := newestHistoryMessage(t, f, f.owner, f.topicA)
		require.Equal(t, messages.TypeSystem, newest.Type)
		require.Contains(t, newest.Msg, "added")

		// Alice was caught up and authored the add, so Alice stays read.
		aliceAfterAdd := readUnreadView(t, f, f.member, f.projA, f.topicA)
		assert.False(t, aliceAfterAdd.threadHasUnread, "caught-up actor should stay read after adding participant")
		assert.Equal(t, 0, aliceAfterAdd.spaceUnread)
		assert.Equal(t, 0, aliceAfterAdd.badgeThreads)

		// 3. Bob opens the conversation and views it to the bottom (marks newest item read).
		markRead(t, f, f.owner, f.topicA, newest.ID)

		bobAfterView := readUnreadView(t, f, f.owner, f.projA, f.topicA)
		assert.False(t, bobAfterView.threadHasUnread, "thread hasUnread must clear after viewing membership marker")
		assert.Equal(t, newest.ID, bobAfterView.lastMessageID, "topic lastMessageId must agree with newest item")
		assert.Equal(t, newest.ID, bobAfterView.lastReadID)
		assert.Equal(t, 0, bobAfterView.spaceUnread, "space unreadCount must clear after viewing membership marker")
		assert.Equal(t, 0, bobAfterView.badgeThreads, "unread-count threads must clear after viewing membership marker")
		assert.Equal(t, 0, bobAfterView.badgeTotal, "unread-count conversations must clear after viewing membership marker")

		// 4. A regular message after the marker behaves as before.
		m2ID := sendRegularMessage(t, f, f.member, f.topicA, "follow-up message")

		aliceAfterM2 := readUnreadView(t, f, f.member, f.projA, f.topicA)
		assert.False(t, aliceAfterM2.threadHasUnread)
		assert.Equal(t, 0, aliceAfterM2.spaceUnread)
		assert.Equal(t, 0, aliceAfterM2.badgeThreads)

		bobAfterM2 := readUnreadView(t, f, f.owner, f.projA, f.topicA)
		assert.True(t, bobAfterM2.threadHasUnread)
		assert.Equal(t, m2ID, bobAfterM2.lastMessageID)
		assert.Equal(t, 1, bobAfterM2.spaceUnread)
		assert.Equal(t, 1, bobAfterM2.badgeThreads)
		assert.Equal(t, 1, bobAfterM2.badgeTotal)

		markRead(t, f, f.owner, f.topicA, m2ID)

		bobAfterViewM2 := readUnreadView(t, f, f.owner, f.projA, f.topicA)
		assert.False(t, bobAfterViewM2.threadHasUnread)
		assert.Equal(t, 0, bobAfterViewM2.spaceUnread)
		assert.Equal(t, 0, bobAfterViewM2.badgeThreads)
		assert.Equal(t, 0, bobAfterViewM2.badgeTotal)
	})

	t.Run("already_read_participant_views_new_marker", func(t *testing.T) {
		f := newChatFixture(t)
		topic, err := f.wcs.GetTopic(ctx, f.topicA)
		require.NoError(t, err)
		convID := topic.ConversationID
		setupGroupParticipants(t, f, convID)

		m1ID := sendRegularMessage(t, f, f.member, f.topicA, "initial message")
		markRead(t, f, f.owner, f.topicA, m1ID)
		require.False(t, readUnreadView(t, f, f.owner, f.projA, f.topicA).threadHasUnread)

		addRec := f.session(t, f.member, http.MethodPost, "/api/v1/conversations/"+convID+"/participants", map[string]string{
			"principalKind": "agent",
			"principalId":   f.agentA.ID,
		})
		require.Equal(t, http.StatusCreated, addRec.Code, addRec.Body.String())

		newest := newestHistoryMessage(t, f, f.owner, f.topicA)
		require.Equal(t, messages.TypeSystem, newest.Type)

		markRead(t, f, f.owner, f.topicA, newest.ID)

		bobAfterView := readUnreadView(t, f, f.owner, f.projA, f.topicA)
		assert.False(t, bobAfterView.threadHasUnread)
		assert.Equal(t, 0, bobAfterView.spaceUnread)
		assert.Equal(t, 0, bobAfterView.badgeThreads)
		assert.Equal(t, 0, bobAfterView.badgeTotal)
	})

	t.Run("empty_conversation_marker_as_first_item", func(t *testing.T) {
		f := newChatFixture(t)
		topic, err := f.wcs.GetTopic(ctx, f.topicA)
		require.NoError(t, err)
		convID := topic.ConversationID
		setupGroupParticipants(t, f, convID)

		addRec := f.session(t, f.member, http.MethodPost, "/api/v1/conversations/"+convID+"/participants", map[string]string{
			"principalKind": "agent",
			"principalId":   f.agentA.ID,
		})
		require.Equal(t, http.StatusCreated, addRec.Code, addRec.Body.String())

		newest := newestHistoryMessage(t, f, f.owner, f.topicA)
		require.Equal(t, messages.TypeSystem, newest.Type)

		aliceView := readUnreadView(t, f, f.member, f.projA, f.topicA)
		assert.False(t, aliceView.threadHasUnread)
		assert.Equal(t, 0, aliceView.spaceUnread)
		assert.Equal(t, 0, aliceView.badgeThreads)

		bobBefore := readUnreadView(t, f, f.owner, f.projA, f.topicA)
		assert.True(t, bobBefore.threadHasUnread)
		assert.Equal(t, 1, bobBefore.spaceUnread)
		assert.Equal(t, 1, bobBefore.badgeThreads)

		markRead(t, f, f.owner, f.topicA, newest.ID)

		bobAfter := readUnreadView(t, f, f.owner, f.projA, f.topicA)
		assert.False(t, bobAfter.threadHasUnread)
		assert.Equal(t, 0, bobAfter.spaceUnread)
		assert.Equal(t, 0, bobAfter.badgeThreads)
		assert.Equal(t, 0, bobAfter.badgeTotal)
	})

	t.Run("remove_participant_marker_as_newest", func(t *testing.T) {
		f := newChatFixture(t)
		topic, err := f.wcs.GetTopic(ctx, f.topicA)
		require.NoError(t, err)
		convID := topic.ConversationID
		setupGroupParticipants(t, f, convID)

		_ = sendRegularMessage(t, f, f.member, f.topicA, "before add and remove")

		addRec := f.session(t, f.member, http.MethodPost, "/api/v1/conversations/"+convID+"/participants", map[string]string{
			"principalKind": "agent",
			"principalId":   f.agentA.ID,
		})
		require.Equal(t, http.StatusCreated, addRec.Code, addRec.Body.String())

		remRec := f.session(t, f.member, http.MethodDelete, "/api/v1/conversations/"+convID+"/participants/agent/"+f.agentA.ID, nil)
		require.Equal(t, http.StatusNoContent, remRec.Code, remRec.Body.String())

		newest := newestHistoryMessage(t, f, f.owner, f.topicA)
		require.Equal(t, messages.TypeSystem, newest.Type)
		require.Contains(t, newest.Msg, "removed")

		aliceView := readUnreadView(t, f, f.member, f.projA, f.topicA)
		assert.False(t, aliceView.threadHasUnread)
		assert.Equal(t, 0, aliceView.spaceUnread)
		assert.Equal(t, 0, aliceView.badgeThreads)

		markRead(t, f, f.owner, f.topicA, newest.ID)

		bobAfter := readUnreadView(t, f, f.owner, f.projA, f.topicA)
		assert.False(t, bobAfter.threadHasUnread)
		assert.Equal(t, newest.ID, bobAfter.lastMessageID)
		assert.Equal(t, 0, bobAfter.spaceUnread)
		assert.Equal(t, 0, bobAfter.badgeThreads)
		assert.Equal(t, 0, bobAfter.badgeTotal)
	})

	t.Run("uncaught_up_actor_stays_unread_until_view", func(t *testing.T) {
		f := newChatFixture(t)
		topic, err := f.wcs.GetTopic(ctx, f.topicA)
		require.NoError(t, err)
		convID := topic.ConversationID
		setupGroupParticipants(t, f, convID)

		// Bob sends a regular message that Alice has not read yet.
		_ = sendRegularMessage(t, f, f.owner, f.topicA, "unread for alice")
		require.True(t, readUnreadView(t, f, f.member, f.projA, f.topicA).threadHasUnread)

		// Alice adds an agent without having read Bob's message.
		addRec := f.session(t, f.member, http.MethodPost, "/api/v1/conversations/"+convID+"/participants", map[string]string{
			"principalKind": "agent",
			"principalId":   f.agentA.ID,
		})
		require.Equal(t, http.StatusCreated, addRec.Code, addRec.Body.String())

		// Alice's earlier unread state must not be silently cleared by adding a participant.
		aliceBeforeView := readUnreadView(t, f, f.member, f.projA, f.topicA)
		assert.True(t, aliceBeforeView.threadHasUnread)
		assert.Equal(t, 1, aliceBeforeView.spaceUnread)
		assert.Equal(t, 1, aliceBeforeView.badgeThreads)

		// Once Alice views the conversation to the newest item (the marker), unread clears.
		newest := newestHistoryMessage(t, f, f.member, f.topicA)
		require.Equal(t, messages.TypeSystem, newest.Type)
		markRead(t, f, f.member, f.topicA, newest.ID)

		aliceAfterView := readUnreadView(t, f, f.member, f.projA, f.topicA)
		assert.False(t, aliceAfterView.threadHasUnread)
		assert.Equal(t, 0, aliceAfterView.spaceUnread)
		assert.Equal(t, 0, aliceAfterView.badgeThreads)
		assert.Equal(t, 0, aliceAfterView.badgeTotal)
	})
}
