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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConversationRemoveParticipant_AuthzMatrix(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()

	viewer := f.chatViewer(t, f.projA)
	nonParticipant := f.plainUser(t)
	createTestUserWithProjectRole(t, f.s, nonParticipant, nonParticipant+"@test.com", f.projA, store.ProjectRoleMember)
	outsider := f.plainUser(t)

	agentA2 := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "inbox-agent-a2",
		Name:      "Inbox Agent A2",
		ProjectID: f.projA,
		Phase:     string(state.PhaseRunning),
	}
	require.NoError(t, f.s.CreateAgent(ctx, agentA2))

	agentNotInConv := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "inbox-agent-a3",
		Name:      "Inbox Agent A3",
		ProjectID: f.projA,
		Phase:     string(state.PhaseRunning),
	}
	require.NoError(t, f.s.CreateAgent(ctx, agentNotInConv))

	conv := f.group(t, f.projA, viewer, f.member, f.owner)
	addAgentParticipant := func(agentID string) {
		t.Helper()
		require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
			ID:             uuid.NewString(),
			ConversationID: conv.ID,
			PrincipalKind:  "agent",
			PrincipalID:    agentID,
			Role:           "member",
			JoinedAt:       time.Now().UTC(),
		}))
	}
	addAgentParticipant(f.agentA.ID)
	addAgentParticipant(agentA2.ID)

	isActiveAgent := func(agentID string) bool {
		t.Helper()
		ok, err := isConversationParticipant(ctx, f.s, conv.ID, "agent", agentID)
		require.NoError(t, err)
		return ok
	}

	removePath := func(convID, kind, pid string) string {
		return "/api/v1/conversations/" + convID + "/participants/" + kind + "/" + pid
	}

	// 1. Unauthenticated caller -> 401.
	unauthReq := httptest.NewRequest(http.MethodDelete, removePath(conv.ID, "agent", f.agentA.ID), nil)
	unauthRec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(unauthRec, unauthReq)
	assert.Equal(t, http.StatusUnauthorized, unauthRec.Code)
	assert.True(t, isActiveAgent(f.agentA.ID))

	// 2. Agent caller (even when active participant) -> 403.
	agentTok, err := f.srv.GenerateAgentToken(f.agentA.ID, f.agentA.ProjectID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)
	agentRec := f.call(t, agentTok, http.MethodDelete, removePath(conv.ID, "agent", agentA2.ID), nil)
	assert.Equal(t, http.StatusForbidden, agentRec.Code)
	assert.True(t, isActiveAgent(agentA2.ID))

	// 3. Non-participant project member & outsider -> 404 Conversation (matches unknown conversation).
	unknownRec := f.session(t, f.member, http.MethodDelete, removePath(uuid.NewString(), "agent", f.agentA.ID), nil)
	assert.Equal(t, http.StatusNotFound, unknownRec.Code)

	nonPartRec := f.session(t, nonParticipant, http.MethodDelete, removePath(conv.ID, "agent", f.agentA.ID), nil)
	assert.Equal(t, http.StatusNotFound, nonPartRec.Code)
	assert.Equal(t, unknownRec.Body.String(), nonPartRec.Body.String(), "non-participant must match unknown conversation")

	outsiderRec := f.session(t, outsider, http.MethodDelete, removePath(conv.ID, "agent", f.agentA.ID), nil)
	assert.Equal(t, http.StatusNotFound, outsiderRec.Code)
	assert.Equal(t, unknownRec.Body.String(), outsiderRec.Body.String(), "outsider must match unknown conversation")

	// 4. Read-only project viewer (even when active participant) -> 403 chat_post_denied.
	assertChatActionDenied(t,
		f.session(t, viewer, http.MethodDelete, removePath(conv.ID, "agent", f.agentA.ID), nil),
		ChatActionRemoveParticipant,
	)
	assert.True(t, isActiveAgent(f.agentA.ID))

	// Also verify GET /api/v1/conversations/{id} _capabilities matches:
	// member gets remove_participant; viewer omits it.
	var memberGet conversationGetResponse
	memberGetRec := f.session(t, f.member, http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
	require.Equal(t, http.StatusOK, memberGetRec.Code, memberGetRec.Body.String())
	require.NoError(t, json.Unmarshal(memberGetRec.Body.Bytes(), &memberGet))
	require.NotNil(t, memberGet.Capabilities)
	assert.True(t, memberGet.Capabilities.Can(ChatActionRemoveParticipant))

	var viewerGet conversationGetResponse
	viewerGetRec := f.session(t, viewer, http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
	require.Equal(t, http.StatusOK, viewerGetRec.Code, viewerGetRec.Body.String())
	require.NoError(t, json.Unmarshal(viewerGetRec.Body.Bytes(), &viewerGet))
	require.NotNil(t, viewerGet.Capabilities)
	assert.False(t, viewerGet.Capabilities.Can(ChatActionRemoveParticipant))

	// 5. Scoped UAT missing inbox:write -> 403.
	readOnlyUAT := f.mint(t, f.member, projectBoundary(f.projA), "project:read")
	readOnlyRec := f.call(t, readOnlyUAT, http.MethodDelete, removePath(conv.ID, "agent", f.agentA.ID), nil)
	assert.Equal(t, http.StatusForbidden, readOnlyRec.Code)
	assert.True(t, isActiveAgent(f.agentA.ID))

	// 6. Direct conversation -> 400.
	dmKey, err := messages.DMConversationKey("user", f.member, "agent", f.agentA.ID)
	require.NoError(t, err)
	dmConvID := seedConversation(t, f.s, "native", dmKey, "direct")
	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: dmConvID,
		PrincipalKind:  "user",
		PrincipalID:    f.member,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))
	dmRec := f.session(t, f.member, http.MethodDelete, removePath(dmConvID, "agent", f.agentA.ID), nil)
	assert.Equal(t, http.StatusBadRequest, dmRec.Code)

	// 7. Non-agent target kind -> 400 (checked only after conversation authz).
	userKindRec := f.session(t, f.member, http.MethodDelete, removePath(conv.ID, "user", viewer), nil)
	assert.Equal(t, http.StatusBadRequest, userKindRec.Code)

	// 8. Unknown, cross-project, and non-participating agent targets all return identical 404.
	unknownAgentRec := f.session(t, f.member, http.MethodDelete, removePath(conv.ID, "agent", uuid.NewString()), nil)
	assert.Equal(t, http.StatusNotFound, unknownAgentRec.Code)

	crossProjRec := f.session(t, f.member, http.MethodDelete, removePath(conv.ID, "agent", f.agentB.ID), nil)
	assert.Equal(t, http.StatusNotFound, crossProjRec.Code)
	assert.Equal(t, unknownAgentRec.Body.String(), crossProjRec.Body.String(), "cross-project agent must not leak existence")

	nonPartAgentRec := f.session(t, f.member, http.MethodDelete, removePath(conv.ID, "agent", agentNotInConv.ID), nil)
	assert.Equal(t, http.StatusNotFound, nonPartAgentRec.Code)
	assert.Equal(t, unknownAgentRec.Body.String(), nonPartAgentRec.Body.String())

	// 9. Authorized active participant with project.chat_post removes agent -> 204.
	okRec := f.session(t, f.member, http.MethodDelete, removePath(conv.ID, "agent", f.agentA.ID), nil)
	require.Equal(t, http.StatusNoContent, okRec.Code, okRec.Body.String())
	assert.False(t, isActiveAgent(f.agentA.ID))

	// 10. Repeat removal -> 404.
	repeatRec := f.session(t, f.member, http.MethodDelete, removePath(conv.ID, "agent", f.agentA.ID), nil)
	assert.Equal(t, http.StatusNotFound, repeatRec.Code)

	// 11. Re-add after removal works (AddParticipant clears left_at) -> 201.
	reAddRec := f.session(t, f.member, http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", map[string]string{
		"principalKind": "agent",
		"principalId":   f.agentA.ID,
	})
	require.Equal(t, http.StatusCreated, reAddRec.Code, reAddRec.Body.String())
	assert.True(t, isActiveAgent(f.agentA.ID))

	// 12. Scoped UAT with inbox:write + project:read -> 204.
	writeUAT := f.mint(t, f.member, projectBoundary(f.projA), "project:read", "inbox:write")
	uatRec := f.call(t, writeUAT, http.MethodDelete, removePath(conv.ID, "agent", agentA2.ID), nil)
	require.Equal(t, http.StatusNoContent, uatRec.Code, uatRec.Body.String())
	assert.False(t, isActiveAgent(agentA2.ID))
}

func TestConversationRemoveParticipant_ClearsDefaultAgent(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()

	pub := NewChannelEventPublisher()
	defer pub.Close()
	pub.SetConversationResolver(f.srv.resolveConversationForEvent)
	f.srv.events = pub

	agentA2 := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "inbox-agent-a2-def",
		Name:      "Inbox Agent A2 Def",
		ProjectID: f.projA,
		Phase:     string(state.PhaseRunning),
	}
	require.NoError(t, f.s.CreateAgent(ctx, agentA2))

	topic, err := f.wcs.GetTopic(ctx, f.topicA)
	require.NoError(t, err)
	require.NotNil(t, topic)
	convID := topic.ConversationID

	// Seed participants: member user, agentA (default), agentA2 (non-default).
	for _, p := range []struct{ kind, id string }{
		{"user", f.member},
		{"agent", f.agentA.ID},
		{"agent", agentA2.ID},
	} {
		require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
			ID:             uuid.NewString(),
			ConversationID: convID,
			PrincipalKind:  p.kind,
			PrincipalID:    p.id,
			Role:           "member",
			JoinedAt:       time.Now().UTC(),
		}))
	}

	// Set agentA as the group's default agent.
	conv, err := f.s.GetConversation(ctx, convID)
	require.NoError(t, err)
	require.NoError(t, f.srv.setGroupDefaultAgent(ctx, conv, f.agentA))

	topicCh, unsubTopic := pub.Subscribe("project." + f.projA + ".chat.topic")
	defer unsubTopic()

	// Removing non-default agentA2 leaves default_agent untouched.
	rec := f.session(t, f.member, http.MethodDelete, "/api/v1/conversations/"+convID+"/participants/agent/"+agentA2.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	convAfterOther, err := f.s.GetConversation(ctx, convID)
	require.NoError(t, err)
	require.NotNil(t, convAfterOther.DefaultAgentID)
	assert.Equal(t, f.agentA.ID, *convAfterOther.DefaultAgentID)

	_, defSlug, ok := f.topicState(t, f.topicA)
	require.True(t, ok)
	assert.Equal(t, f.agentA.Slug, defSlug)

	// Removing default agentA clears both conversations.default_agent_id and webchat_topic.default_agent.
	rec = f.session(t, f.member, http.MethodDelete, "/api/v1/conversations/"+convID+"/participants/agent/"+f.agentA.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	convAfterDefault, err := f.s.GetConversation(ctx, convID)
	require.NoError(t, err)
	assert.Nil(t, convAfterDefault.DefaultAgentID, "default_agent_id must be cleared when default agent is removed")

	_, defSlugAfter, ok := f.topicState(t, f.topicA)
	require.True(t, ok)
	assert.Empty(t, defSlugAfter, "topic.default_agent must be cleared when default agent is removed")

	// Confirm chat.topic updated SSE event was emitted with empty defaultAgent.
	select {
	case evt := <-topicCh:
		var te TopicEvent
		require.NoError(t, json.Unmarshal(evt.Data, &te))
		assert.Equal(t, "updated", te.Action)
		assert.Empty(t, te.Topic.DefaultAgent)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for chat.topic updated event after clearing default_agent")
	}
}

type failingUpdateTopicWebChatStore struct {
	WebChatStore
	fail bool
}

func (w *failingUpdateTopicWebChatStore) UpdateTopic(ctx context.Context, topicID string, update TopicUpdate) error {
	if w.fail {
		return errors.New("simulated update topic failure")
	}
	return w.WebChatStore.UpdateTopic(ctx, topicID, update)
}

func TestConversationRemoveParticipant_DefaultAgentClearFailureLeavesParticipantActive(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()

	wrappedWCS := &failingUpdateTopicWebChatStore{WebChatStore: f.wcs}
	f.srv.SetWebChatStore(wrappedWCS)

	topic, err := f.wcs.GetTopic(ctx, f.topicA)
	require.NoError(t, err)
	require.NotNil(t, topic)
	convID := topic.ConversationID

	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: convID,
		PrincipalKind:  "user",
		PrincipalID:    f.member,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))
	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: convID,
		PrincipalKind:  "agent",
		PrincipalID:    f.agentA.ID,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))
	conv, err := f.s.GetConversation(ctx, convID)
	require.NoError(t, err)
	require.NoError(t, f.srv.setGroupDefaultAgent(ctx, conv, f.agentA))

	// Fail UpdateTopic so clearing default_agent fails.
	wrappedWCS.fail = true
	rec := f.session(t, f.member, http.MethodDelete, "/api/v1/conversations/"+convID+"/participants/agent/"+f.agentA.ID, nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	// Participant must remain active so the caller can retry cleanly.
	active, err := isConversationParticipant(ctx, f.s, convID, "agent", f.agentA.ID)
	require.NoError(t, err)
	assert.True(t, active, "participant must remain active when clearing default_agent fails")

	// Clear fault and retry -> succeeds cleanly.
	wrappedWCS.fail = false
	retryRec := f.session(t, f.member, http.MethodDelete, "/api/v1/conversations/"+convID+"/participants/agent/"+f.agentA.ID, nil)
	require.Equal(t, http.StatusNoContent, retryRec.Code, retryRec.Body.String())

	active, err = isConversationParticipant(ctx, f.s, convID, "agent", f.agentA.ID)
	require.NoError(t, err)
	assert.False(t, active)

	convAfter, err := f.s.GetConversation(ctx, convID)
	require.NoError(t, err)
	assert.Nil(t, convAfter.DefaultAgentID)
}

func TestConversationParticipantEvents_SSEAndPrivacy(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()

	pub := NewChannelEventPublisher()
	defer pub.Close()
	pub.SetConversationResolver(f.srv.resolveConversationForEvent)
	f.srv.events = pub

	topic, err := f.wcs.GetTopic(ctx, f.topicA)
	require.NoError(t, err)
	require.NotNil(t, topic)
	convID := topic.ConversationID

	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: convID,
		PrincipalKind:  "user",
		PrincipalID:    f.member,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))

	ch, unsub := pub.Subscribe("project." + f.projA + ".chat.participant")
	defer unsub()
	otherCh, unsubOther := pub.Subscribe("project." + f.projB + ".chat.participant")
	defer unsubOther()

	readEvent := func(t *testing.T) ChatParticipantEvent {
		t.Helper()
		select {
		case evt := <-ch:
			assert.Equal(t, "project."+f.projA+".chat.participant", evt.Subject)
			var payload ChatParticipantEvent
			require.NoError(t, json.Unmarshal(evt.Data, &payload))
			return payload
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for chat.participant event")
			return ChatParticipantEvent{}
		}
	}

	// 1. Add participant -> emits "added".
	addRec := f.session(t, f.member, http.MethodPost, "/api/v1/conversations/"+convID+"/participants", map[string]string{
		"principalKind": "agent",
		"principalId":   f.agentA.ID,
	})
	require.Equal(t, http.StatusCreated, addRec.Code, addRec.Body.String())
	added := readEvent(t)
	assert.Equal(t, ChatParticipantActionAdded, added.Action)
	assert.Equal(t, convID, added.ConversationID)
	assert.Equal(t, f.projA, added.ProjectID)
	assert.Equal(t, f.topicA, added.TopicKey)
	assert.Equal(t, "agent", added.PrincipalKind)
	assert.Equal(t, f.agentA.ID, added.PrincipalID)

	// 2. Remove participant -> emits "removed".
	remRec := f.session(t, f.member, http.MethodDelete, "/api/v1/conversations/"+convID+"/participants/agent/"+f.agentA.ID, nil)
	require.Equal(t, http.StatusNoContent, remRec.Code, remRec.Body.String())
	removed := readEvent(t)
	assert.Equal(t, ChatParticipantActionRemoved, removed.Action)
	assert.Equal(t, convID, removed.ConversationID)
	assert.Equal(t, f.projA, removed.ProjectID)
	assert.Equal(t, f.topicA, removed.TopicKey)
	assert.Equal(t, "agent", removed.PrincipalKind)
	assert.Equal(t, f.agentA.ID, removed.PrincipalID)

	// 3. Leave conversation -> emits "left".
	leaveRec := f.session(t, f.member, http.MethodPost, "/api/v1/conversations/"+convID+"/leave", nil)
	require.Equal(t, http.StatusNoContent, leaveRec.Code, leaveRec.Body.String())
	left := readEvent(t)
	assert.Equal(t, ChatParticipantActionLeft, left.Action)
	assert.Equal(t, convID, left.ConversationID)
	assert.Equal(t, f.projA, left.ProjectID)
	assert.Equal(t, f.topicA, left.TopicKey)
	assert.Equal(t, "user", left.PrincipalKind)
	assert.Equal(t, f.member, left.PrincipalID)

	// Other project subscriber receives nothing.
	select {
	case evt := <-otherCh:
		t.Fatalf("unexpected cross-project participant event: %+v", evt)
	default:
	}

	// 4. SSE subject authz: only project readers may subscribe to project.<id>.chat.participant.
	const userID = "user-part-sse"
	ownProject := tid("participant-own-project")
	victimProject := tid("participant-victim-project")
	authStore := &mockAuthzStore{
		projects: []store.Project{
			{ID: ownProject, OwnerID: userID},
			{ID: victimProject, OwnerID: "other-user"},
		},
		projectMemberships: map[string]*store.ProjectMembership{
			ownProject + ":" + userID: {ProjectID: ownProject, UserID: userID, Role: store.ProjectRoleOwner},
		},
	}
	for _, tc := range []struct {
		subject string
		want    int
	}{
		{"project." + ownProject + ".chat.participant", http.StatusOK},
		{"project." + victimProject + ".chat.participant", http.StatusForbidden},
	} {
		t.Run(tc.subject, func(t *testing.T) {
			p := NewChannelEventPublisher()
			defer p.Close()
			ws := &WebServer{store: authStore, events: p, authzService: NewAuthzService(authStore, nil)}
			w := serveSSELive(t, ws, func(ctx context.Context) *http.Request {
				return sseAgentRequest(ctx, userID, "user", tc.subject)
			})
			assert.Equal(t, tc.want, w.Code, "subject %q", tc.subject)
		})
	}
}

func TestConversationParticipantActivityMessages_AddRemoveAndMention(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()

	pub := NewChannelEventPublisher()
	defer pub.Close()
	pub.SetConversationResolver(f.srv.resolveConversationForEvent)
	f.srv.events = pub

	topic, err := f.wcs.GetTopic(ctx, f.topicA)
	require.NoError(t, err)
	require.NotNil(t, topic)
	convID := topic.ConversationID

	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: convID,
		PrincipalKind:  "user",
		PrincipalID:    f.member,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))

	memberUser, err := f.s.GetUser(ctx, f.member)
	require.NoError(t, err)
	memberName := memberUser.DisplayName
	if memberName == "" {
		memberName = memberUser.Email
	}

	convBefore, err := f.s.GetConversation(ctx, convID)
	require.NoError(t, err)
	activityBefore := convBefore.LastActivityAt

	chatMsgCh, unsubChatMsg := pub.Subscribe("project." + f.projA + ".chat.message")
	defer unsubChatMsg()
	agentMsgCh, unsubAgentMsg := pub.Subscribe("agent." + f.agentA.ID + ".message")
	defer unsubAgentMsg()
	partCh, unsubPart := pub.Subscribe("project." + f.projA + ".chat.participant")
	defer unsubPart()

	readChatMsg := func(t *testing.T) UserMessageEvent {
		t.Helper()
		select {
		case evt := <-chatMsgCh:
			var payload UserMessageEvent
			require.NoError(t, json.Unmarshal(evt.Data, &payload))
			return payload
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for chat.message SSE event")
			return UserMessageEvent{}
		}
	}

	// 1. Explicit add participant -> persists and broadcasts system entry.
	addRec := f.session(t, f.member, http.MethodPost, "/api/v1/conversations/"+convID+"/participants", map[string]string{
		"principalKind": "agent",
		"principalId":   f.agentA.ID,
	})
	require.Equal(t, http.StatusCreated, addRec.Code, addRec.Body.String())

	addedEvt := readChatMsg(t)
	assert.Equal(t, messages.TypeSystem, addedEvt.Type)
	assert.Equal(t, "system", addedEvt.Sender)
	assert.Equal(t, f.member, addedEvt.SenderID)
	assert.Equal(t, "participant:added:agent:"+f.agentA.Slug, addedEvt.Recipient)
	assert.Equal(t, f.agentA.ID, addedEvt.RecipientID)
	assert.Empty(t, addedEvt.AgentID)
	assert.Equal(t, memberName+" added "+f.agentA.Name+" to the conversation", addedEvt.Msg)
	assert.Equal(t, store.MessageDispatchNoRecipient, addedEvt.DispatchState)

	// Drain participant SSE event.
	select {
	case <-partCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected chat.participant event on explicit add")
	}

	// Must not fan out to agent.<id>.message.
	select {
	case evt := <-agentMsgCh:
		t.Fatalf("unexpected agent.<id>.message event: %+v", evt)
	default:
	}

	// Must not advance conversation last_activity_at.
	convAfterAdd, err := f.s.GetConversation(ctx, convID)
	require.NoError(t, err)
	assert.Equal(t, activityBefore, convAfterAdd.LastActivityAt)

	// 2. Duplicate explicit add (409) -> no second entry.
	dupAddRec := f.session(t, f.member, http.MethodPost, "/api/v1/conversations/"+convID+"/participants", map[string]string{
		"principalKind": "agent",
		"principalId":   f.agentA.ID,
	})
	assert.Equal(t, http.StatusConflict, dupAddRec.Code)
	select {
	case evt := <-chatMsgCh:
		t.Fatalf("unexpected chat.message event on duplicate add: %+v", evt)
	default:
	}

	// 3. Explicit remove participant -> persists and broadcasts removed entry.
	remRec := f.session(t, f.member, http.MethodDelete, "/api/v1/conversations/"+convID+"/participants/agent/"+f.agentA.ID, nil)
	require.Equal(t, http.StatusNoContent, remRec.Code, remRec.Body.String())

	removedEvt := readChatMsg(t)
	assert.Equal(t, messages.TypeSystem, removedEvt.Type)
	assert.Equal(t, "participant:removed:agent:"+f.agentA.Slug, removedEvt.Recipient)
	assert.Equal(t, f.agentA.ID, removedEvt.RecipientID)
	assert.Equal(t, memberName+" removed "+f.agentA.Name+" from the conversation", removedEvt.Msg)
	select {
	case <-partCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected chat.participant event on explicit remove")
	}

	// Repeat remove (404) -> no second entry.
	dupRemRec := f.session(t, f.member, http.MethodDelete, "/api/v1/conversations/"+convID+"/participants/agent/"+f.agentA.ID, nil)
	assert.Equal(t, http.StatusNotFound, dupRemRec.Code)
	select {
	case evt := <-chatMsgCh:
		t.Fatalf("unexpected chat.message event on duplicate remove: %+v", evt)
	default:
	}

	// 4. Mention-driven re-add via ensureGroupParticipantsWithActor (human actor)
	// re-activates the soft-removed agent and emits once.
	actorIdent := NewAuthenticatedUser(f.member, memberUser.Email, memberName, "member", "web")
	ack := ensureGroupParticipantsWithActor(ctx, f.srv, convID, []*store.Agent{f.agentA}, actorIdent, true)
	assert.Equal(t, []string{f.agentA.ID}, ack)

	reAddedEvt := readChatMsg(t)
	assert.Equal(t, messages.TypeSystem, reAddedEvt.Type)
	assert.Equal(t, "participant:added:agent:"+f.agentA.Slug, reAddedEvt.Recipient)
	assert.Equal(t, f.agentA.ID, reAddedEvt.RecipientID)
	assert.Equal(t, memberName+" added "+f.agentA.Name+" to the conversation", reAddedEvt.Msg)
	select {
	case <-partCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected chat.participant event on mention-driven add")
	}

	// Subsequent mention on already-active agent -> acknowledged, but NO duplicate entry.
	ackRepeat := ensureGroupParticipantsWithActor(ctx, f.srv, convID, []*store.Agent{f.agentA}, actorIdent, true)
	assert.Equal(t, []string{f.agentA.ID}, ackRepeat)
	select {
	case evt := <-chatMsgCh:
		t.Fatalf("unexpected chat.message event on repeat mention of active agent: %+v", evt)
	default:
	}

	// 5. Agent-authored mention add of a second agent -> uses agent actor name.
	agentA2 := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "inbox-agent-a2-mention",
		Name:      "Worker Two",
		ProjectID: f.projA,
		Phase:     string(state.PhaseRunning),
	}
	require.NoError(t, f.s.CreateAgent(ctx, agentA2))
	agentActor := GetAgentIdentityFromContext(agentCtx(ctx, f.agentA))
	ackAgent := ensureGroupParticipantsWithActor(ctx, f.srv, convID, []*store.Agent{agentA2}, agentActor, true)
	assert.Equal(t, []string{agentA2.ID}, ackAgent)

	agentAddedEvt := readChatMsg(t)
	assert.Equal(t, f.agentA.Name+" added "+agentA2.Name+" to the conversation", agentAddedEvt.Msg)
	assert.Equal(t, "participant:added:agent:"+agentA2.Slug, agentAddedEvt.Recipient)
	assert.Equal(t, agentA2.ID, agentAddedEvt.RecipientID)

	// 6. Direct conversations never emit participant activity entries.
	dmKey, err := messages.DMConversationKey("user", f.member, "agent", f.agentA.ID)
	require.NoError(t, err)
	dmConvID := seedConversation(t, f.s, "native", dmKey, "direct")
	dmConv, err := f.s.GetConversation(ctx, dmConvID)
	require.NoError(t, err)
	emitParticipantActivityMessage(ctx, f.srv, dmConv, actorIdent, ChatParticipantActionAdded, "agent", f.agentA.ID, f.agentA)
	dmMsgs, err := f.s.ListMessages(ctx, store.MessageFilter{ConversationID: dmConvID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, dmMsgs.Items)

	// 7. Web chat history API returns all 4 persisted entries in the group topic.
	histRec := f.session(t, f.member, http.MethodGet, "/api/v1/chat/conversations/"+f.topicA+"/messages", nil)
	require.Equal(t, http.StatusOK, histRec.Code, histRec.Body.String())
	var hist chatHistoryResponse
	require.NoError(t, json.Unmarshal(histRec.Body.Bytes(), &hist))
	var systemMsgs []store.Message
	for _, m := range hist.Messages {
		if m.Type == messages.TypeSystem {
			systemMsgs = append(systemMsgs, m)
		}
	}
	require.Len(t, systemMsgs, 4)
}

type noopMessageDispatcher struct {
	AgentDispatcher
}

func (noopMessageDispatcher) DispatchAgentMessage(_ context.Context, _ *store.Agent, _ string, _ bool, _ *messages.StructuredMessage) error {
	return nil
}

func TestHandleAgentMessage_GroupConversationID_DeferredParticipantEntryAndOrdering(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()

	conv := f.group(t, f.projA, f.owner)
	convID := conv.ID

	// 1. When dispatch fails (no dispatcher configured), the send is rejected
	// and must not add the agent or emit a phantom participant-added entry.
	failRec := f.session(t, f.owner, http.MethodPost, "/api/v1/agents/"+f.agentA.ID+"/message", map[string]any{
		"structured_message": &messages.StructuredMessage{
			Version:        messages.Version,
			Msg:            "should fail before adding",
			Type:           messages.TypeInstruction,
			ConversationID: convID,
		},
	})
	assert.GreaterOrEqual(t, failRec.Code, http.StatusBadRequest, "body: %s", failRec.Body.String())

	activeAfterFail, err := isConversationParticipant(ctx, f.s, convID, "agent", f.agentA.ID)
	require.NoError(t, err)
	assert.False(t, activeAfterFail, "rejected send must not register target agent as participant")

	msgsAfterFail, err := f.s.ListMessages(ctx, store.MessageFilter{ConversationID: convID}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	for _, m := range msgsAfterFail.Items {
		assert.NotEqual(t, messages.TypeSystem, m.Type, "rejected send must not emit a participant-added entry")
	}

	// 2. When dispatch succeeds, primary agentA is registered silently (no
	// system entry) while an @-mentioned agentA2 emits a participant-added
	// entry strictly after the triggering message.
	agentA2 := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "group-mention-target",
		Name:            "Group Mention Target",
		ProjectID:       f.projA,
		Phase:           string(state.PhaseRunning),
		RuntimeBrokerID: "broker-test",
	}
	require.NoError(t, f.s.CreateAgent(ctx, agentA2))
	f.agentA.RuntimeBrokerID = "broker-test"
	require.NoError(t, f.s.UpdateAgent(ctx, f.agentA))
	f.srv.SetDispatcher(noopMessageDispatcher{})
	okRec := f.session(t, f.owner, http.MethodPost, "/api/v1/agents/"+f.agentA.ID+"/message", map[string]any{
		"structured_message": &messages.StructuredMessage{
			Version:        messages.Version,
			Msg:            "hello group agent @" + agentA2.Slug,
			Type:           messages.TypeInstruction,
			ConversationID: convID,
		},
		"mentions": []string{agentA2.Slug},
	})
	require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())

	activeAfterOK, err := isConversationParticipant(ctx, f.s, convID, "agent", f.agentA.ID)
	require.NoError(t, err)
	assert.True(t, activeAfterOK)
	activeMentionAfterOK, err := isConversationParticipant(ctx, f.s, convID, "agent", agentA2.ID)
	require.NoError(t, err)
	assert.True(t, activeMentionAfterOK)

	msgsAfterOK, err := f.s.ListMessages(ctx, store.MessageFilter{ConversationID: convID}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	var triggerMsg, systemMsg *store.Message
	var primarySystemMsg *store.Message
	for i := range msgsAfterOK.Items {
		m := &msgsAfterOK.Items[i]
		if m.Msg == "hello group agent @"+agentA2.Slug && m.Type == messages.TypeInstruction {
			triggerMsg = m
		}
		if m.Type == messages.TypeSystem && m.Recipient == "participant:added:agent:"+agentA2.Slug {
			systemMsg = m
		}
		if m.Type == messages.TypeSystem && m.Recipient == "participant:added:agent:"+f.agentA.Slug {
			primarySystemMsg = m
		}
	}
	require.NotNil(t, triggerMsg, "triggering message must be persisted")
	assert.Nil(t, primarySystemMsg, "non-mentioned primary agent must register silently")
	require.NotNil(t, systemMsg, "participant-added system entry for mentioned agent must be persisted")
	assert.Greater(t, systemMsg.ConversationSeq, triggerMsg.ConversationSeq,
		"participant-added entry must appear after the triggering message")
}

func TestWebChatSend_MentionAddsAgentAndEmitsOrderedEntry(t *testing.T) {
	f := newChatFixture(t)
	ctx := context.Background()
	f.srv.SetDispatcher(noopMessageDispatcher{})

	agentA2 := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "mention-added-agent",
		Name:      "Mention Added Agent",
		ProjectID: f.projA,
		Phase:     string(state.PhaseRunning),
	}
	require.NoError(t, f.s.CreateAgent(ctx, agentA2))

	topic, err := f.wcs.GetTopic(ctx, f.topicA)
	require.NoError(t, err)
	require.NotNil(t, topic)
	convID := topic.ConversationID

	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: convID,
		PrincipalKind:  "user",
		PrincipalID:    f.owner,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))
	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: convID,
		PrincipalKind:  "agent",
		PrincipalID:    f.agentA.ID,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))

	// First mention of agentA2 adds it and emits one entry after the user message.
	sendRec := f.session(t, f.owner, http.MethodPost, "/api/v1/chat/conversations/"+f.topicA+"/messages", map[string]any{
		"content": "please review @" + agentA2.Slug,
	})
	require.Equal(t, http.StatusCreated, sendRec.Code, sendRec.Body.String())

	// Second mention of already-active agentA2 emits no duplicate entry.
	sendRec2 := f.session(t, f.owner, http.MethodPost, "/api/v1/chat/conversations/"+f.topicA+"/messages", map[string]any{
		"content": "follow up @" + agentA2.Slug,
	})
	require.Equal(t, http.StatusCreated, sendRec2.Code, sendRec2.Body.String())

	msgs, err := f.s.ListMessages(ctx, store.MessageFilter{Channel: "web", ConversationID: convID}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	var firstUserMsg *store.Message
	var addedEntries []store.Message
	for i := range msgs.Items {
		m := &msgs.Items[i]
		if m.Msg == "please review @"+agentA2.Slug {
			firstUserMsg = m
		}
		if m.Type == messages.TypeSystem && m.Recipient == "participant:added:agent:"+agentA2.Slug {
			addedEntries = append(addedEntries, *m)
		}
	}
	require.NotNil(t, firstUserMsg)
	require.Len(t, addedEntries, 1, "subsequent mention of active agent must not emit a duplicate entry")
	assert.Greater(t, addedEntries[0].ConversationSeq, firstUserMsg.ConversationSeq)
	assert.Equal(t, agentA2.ID, addedEntries[0].RecipientID)
	assert.Equal(t, f.owner, addedEntries[0].SenderID)
}
