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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// These tests cover listing the human user who posts through a chat bridge
// (broker inbound, routed and legacy) as a participant of the group
// conversation the post lands in, mirroring the native group path.

// countParticipants returns the number of active participant rows for the
// given principal in a conversation.
func countParticipants(t *testing.T, s store.Store, conversationID, kind, principalID string) int {
	t.Helper()
	parts, err := s.ListParticipants(context.Background(), conversationID)
	require.NoError(t, err)
	n := 0
	for _, p := range parts {
		if p.PrincipalKind == kind && p.PrincipalID == principalID && p.LeftAt == nil {
			n++
		}
	}
	return n
}

// latestConversationID returns the conversation ID of the most recent
// persisted message for the agent.
func latestConversationID(t *testing.T, s store.Store, agentID string) string {
	t.Helper()
	msgs, err := s.ListMessages(context.Background(), store.MessageFilter{AgentID: agentID}, store.ListOptions{Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, msgs.Items, "the message must be persisted")
	require.NotEmpty(t, msgs.Items[0].ConversationID)
	return msgs.Items[0].ConversationID
}

func routedThreadPost(env routedTestEnv, threadID, text string) routedInboundRequest {
	return routedInboundRequest{
		ProjectID:    env.project.ID,
		DefaultAgent: "alpha",
		Surface:      "discord",
		ExternalRef:  threadID,
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			Channel:   "discord",
			Sender:    "user:" + env.user.Email,
			Msg:       text,
			Type:      messages.TypeInstruction,
		},
	}
}

func TestBrokerInboundRouted_GroupPost_ListsUserAsParticipant(t *testing.T) {
	t.Parallel()
	env := setupRoutedTestEnv(t)

	rec := env.doRoutedRequest(t, routedThreadPost(env, "group-user-thread-1", "hello @beta"))
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	convID := latestConversationID(t, env.store, env.agent1.ID)
	conv, err := env.store.GetConversation(context.Background(), convID)
	require.NoError(t, err)
	require.Equal(t, "group", conv.Kind)

	require.Equal(t, 1, countParticipants(t, env.store, convID, "user", env.user.ID),
		"the posting user must be listed once, even with two recipients")
	require.Equal(t, 1, countParticipants(t, env.store, convID, "agent", env.agent1.ID))
	require.Equal(t, 1, countParticipants(t, env.store, convID, "agent", env.agent2.ID))

	require.Contains(t, listConversationIDsAsUser(t, env.srv, env.user), convID,
		"the group conversation must appear in the posting user's conversation list")

	// Verify participant-added entry is emitted for the @-mentioned agent (beta)
	// and attributed to the human sender, while the unmentioned default agent
	// (alpha) is registered silently without a thread entry.
	msgs, err := env.store.ListMessages(context.Background(), store.MessageFilter{ConversationID: convID}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	expectedActor := env.user.DisplayName
	if expectedActor == "" {
		expectedActor = env.user.Email
	}
	var addedByTarget = map[string]store.Message{}
	for _, m := range msgs.Items {
		if m.Type == messages.TypeSystem && m.Sender == "system" {
			addedByTarget[m.RecipientID] = m
		}
	}
	require.Len(t, addedByTarget, 1)
	m, ok := addedByTarget[env.agent2.ID]
	require.True(t, ok, "expected participant-added entry for mentioned agent %s", env.agent2.Slug)
	require.Equal(t, env.user.ID, m.SenderID)
	require.Equal(t, expectedActor+" added "+env.agent2.Name+" to the conversation", m.Msg)
	require.Equal(t, "participant:added:agent:"+env.agent2.Slug, m.Recipient)
}

func TestBrokerInboundRouted_GroupRepeatPost_DoesNotDuplicateUser(t *testing.T) {
	t.Parallel()
	env := setupRoutedTestEnv(t)

	for _, text := range []string{"first", "second"} {
		rec := env.doRoutedRequest(t, routedThreadPost(env, "group-user-thread-2", text))
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	}

	convID := latestConversationID(t, env.store, env.agent1.ID)
	require.Equal(t, 1, countParticipants(t, env.store, convID, "user", env.user.ID))
}

func TestBrokerInboundRouted_GroupParticipantFailure_StillDelivers(t *testing.T) {
	t.Parallel()
	env := setupRoutedTestEnv(t)
	env.srv.store = newFailingParticipantStore(env.store)

	rec := env.doRoutedRequest(t, routedThreadPost(env, "group-user-thread-3", "hello"))
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp routedInboundResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.True(t, resp.Delivered)
	require.Len(t, resp.Results, 1)
	require.Equal(t, "delivered", resp.Results[0].Status)
}

// createMessageFailCaptureStore fails every CreateMessage call and records
// the conversation ID of the last message it was asked to store, so a test
// can find the conversation even though no message row exists.
type createMessageFailCaptureStore struct {
	store.Store
	conversationID string
}

func (s *createMessageFailCaptureStore) CreateMessage(_ context.Context, msg *store.Message) error {
	s.conversationID = msg.ConversationID
	return errors.New("injected CreateMessage failure")
}

func TestBrokerInboundRouted_GroupPostNotStored_DoesNotListUser(t *testing.T) {
	t.Parallel()
	env := setupRoutedTestEnv(t)
	failing := &createMessageFailCaptureStore{Store: env.store}
	env.srv.store = failing

	rec := env.doRoutedRequest(t, routedThreadPost(env, "group-user-thread-4", "hello"))
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp routedInboundResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.Len(t, resp.Results, 1)
	require.Equal(t, "delivered", resp.Results[0].Status)
	require.NotEmpty(t, resp.Results[0].PersistenceWarning,
		"the response must report that the message was not stored")

	convID := failing.conversationID
	require.NotEmpty(t, convID, "the message must be attributed to a conversation")
	conv, err := env.store.GetConversation(context.Background(), convID)
	require.NoError(t, err)
	require.Equal(t, "group", conv.Kind)

	parts, err := env.store.ListParticipants(context.Background(), convID)
	require.NoError(t, err)
	for _, p := range parts {
		require.NotEqual(t, "user", p.PrincipalKind,
			"the posting user is listed only once their message is stored")
	}
	require.Equal(t, 1, countParticipants(t, env.store, convID, "agent", env.agent1.ID),
		"sanity: the group listing step still ran for the dispatched agent")
}

func TestBrokerInboundRouted_DirectConversation_ParticipantsUnchanged(t *testing.T) {
	t.Parallel()
	env := setupRoutedTestEnv(t)

	req := routedThreadPost(env, "", "hello direct")
	rec := env.doRoutedRequest(t, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	convID := latestConversationID(t, env.store, env.agent1.ID)
	conv, err := env.store.GetConversation(context.Background(), convID)
	require.NoError(t, err)
	require.Equal(t, "direct", conv.Kind)

	parts, err := env.store.ListParticipants(context.Background(), convID)
	require.NoError(t, err)
	require.Len(t, parts, 2, "a direct conversation keeps exactly its two principals")
	require.Equal(t, 1, countParticipants(t, env.store, convID, "user", env.user.ID))
	require.Equal(t, 1, countParticipants(t, env.store, convID, "agent", env.agent1.ID))
}

func legacyThreadPost(f def135Fixture, threadID, text string) *messages.StructuredMessage {
	_ = threadID
	return &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Channel:   "discord",
		Sender:    f.senderRef,
		Recipient: "agent:" + f.agent.Slug,
		Msg:       text,
		Type:      messages.TypeInstruction,
	}
}

func TestBrokerInbound_GroupPost_ListsUserAndAgentAsParticipants(t *testing.T) {
	t.Parallel()
	f := setupDEF135(t)

	for _, text := range []string{"first", "second"} {
		rec := f.sendBrokerInbound(t, legacyThreadPost(f, "legacy-group-thread-1", text), "discord", "legacy-group-thread-1", "")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	}

	convID := latestConversationID(t, f.store, f.agent.ID)
	conv, err := f.store.GetConversation(context.Background(), convID)
	require.NoError(t, err)
	require.Equal(t, "group", conv.Kind)

	require.Equal(t, 1, countParticipants(t, f.store, convID, "user", f.user.ID),
		"the posting user must be listed exactly once across repeat posts")
	require.Equal(t, 1, countParticipants(t, f.store, convID, "agent", f.agent.ID),
		"the delivered-to agent must be listed exactly once across repeat posts")

	require.Contains(t, listConversationIDsAsUser(t, f.srv, f.user), convID,
		"the group conversation must appear in the posting user's conversation list")

	// Plain instruction posts to the primary agent register silently (no system entry).
	msgs, err := f.store.ListMessages(context.Background(), store.MessageFilter{ConversationID: convID}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	for _, m := range msgs.Items {
		require.NotEqual(t, messages.TypeSystem, m.Type, "non-mention primary post must not emit participant-added entry")
	}

	// Mention-driven legacy broker-inbound post on a new thread emits once,
	// attributed to the human sender.
	for _, text := range []string{"ping @def135-agent", "ping again @def135-agent"} {
		mentionMsg := legacyThreadPost(f, "legacy-group-thread-mention", text)
		mentionMsg.Type = messages.TypeMention
		rec := f.sendBrokerInbound(t, mentionMsg, "discord", "legacy-group-thread-mention", "")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	}
	mentionConvID := latestConversationID(t, f.store, f.agent.ID)
	msgsAfter, err := f.store.ListMessages(context.Background(), store.MessageFilter{ConversationID: mentionConvID}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	expectedActor := f.user.DisplayName
	if expectedActor == "" {
		expectedActor = f.user.Email
	}
	var systemEntries []store.Message
	for _, m := range msgsAfter.Items {
		if m.Type == messages.TypeSystem && m.Sender == "system" {
			systemEntries = append(systemEntries, m)
		}
	}
	require.Len(t, systemEntries, 1, "repeat mention posts must emit participant-added entry exactly once")
	require.Equal(t, f.user.ID, systemEntries[0].SenderID)
	require.Equal(t, expectedActor+" added "+f.agent.Name+" to the conversation", systemEntries[0].Msg)
	require.Equal(t, "participant:added:agent:"+f.agent.Slug, systemEntries[0].Recipient)
}

func TestBrokerInbound_GroupPost_DeferredAgent_ListsOnlyUser(t *testing.T) {
	t.Parallel()
	f := setupDEF135(t)
	ctx := context.Background()

	f.agent.ReincarnationState = store.ReincarnationStatePending
	require.NoError(t, f.store.UpdateAgent(ctx, f.agent))

	rec := f.sendBrokerInbound(t, legacyThreadPost(f, "legacy-group-thread-2", "while reincarnating"), "discord", "legacy-group-thread-2", "")
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp map[string]interface{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.Equal(t, false, resp["delivered"], "sanity: the message is deferred, not delivered")

	convID := latestConversationID(t, f.store, f.agent.ID)
	require.Equal(t, 1, countParticipants(t, f.store, convID, "user", f.user.ID))
	require.Equal(t, 0, countParticipants(t, f.store, convID, "agent", f.agent.ID),
		"an agent whose message was deferred must not be listed as a participant")
}

func TestBrokerInbound_GroupParticipantFailure_StillDelivers(t *testing.T) {
	t.Parallel()
	f := setupDEF135(t)
	f.srv.store = newFailingParticipantStore(f.store)

	rec := f.sendBrokerInbound(t, legacyThreadPost(f, "legacy-group-thread-3", "hello"), "discord", "legacy-group-thread-3", "")
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp map[string]interface{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.Equal(t, true, resp["delivered"])
	require.Len(t, f.dispatcher.getCalls(), 1)
}

// TestConversationList_ChatBridgePosterSeesGroupWhileMember: a chat user who
// is a member of the project sees the group their post created in their
// conversation list.
func TestConversationList_ChatBridgePosterSeesGroupWhileMember(t *testing.T) {
	t.Parallel()
	env := setupRoutedTestEnv(t)

	rec := env.doRoutedRequest(t, routedThreadPost(env, "list-member-thread", "hello"))
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	convID := latestConversationID(t, env.store, env.agent1.ID)

	require.Contains(t, listConversationIDsAsUser(t, env.srv, env.user), convID)
}

// TestConversationList_ChatBridgePosterWithoutProjectReadNotListed: a chat
// user whose message the project accepts, but who cannot read the project,
// is recorded as a participant, and the group is still not listed for them.
func TestConversationList_ChatBridgePosterWithoutProjectReadNotListed(t *testing.T) {
	t.Parallel()
	env := setupRoutedTestEnv(t)
	ctx := context.Background()

	poster := &store.User{
		ID:          tid("user-routed-poster-no-read"),
		Email:       "poster-no-read@example.com",
		DisplayName: "Poster Without Read",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, env.store.CreateUser(ctx, poster))
	ensureHubMembership(ctx, env.store, poster.ID)
	msgAuthzGrantAgentMessage(t, env.store, poster.ID, env.project.ID)
	posterIdent := NewAuthenticatedUser(poster.ID, poster.Email, poster.DisplayName, poster.Role, "web")
	require.False(t, env.srv.canReadProject(ctx, posterIdent, env.project.ID),
		"precondition: the poster cannot read the project")

	post := routedThreadPost(env, "list-no-read-thread", "hello")
	post.Message.Sender = "user:" + poster.Email
	rec := env.doRoutedRequest(t, post)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	convID := latestConversationID(t, env.store, env.agent1.ID)
	require.Equal(t, 1, countParticipants(t, env.store, convID, "user", poster.ID),
		"the poster is recorded as a participant")

	require.NotContains(t, listConversationIDsAsUser(t, env.srv, poster), convID,
		"the group is not listed for a caller who cannot read its project")
	// A project member who takes part in the conversation still sees it.
	require.NoError(t, env.store.EnsureParticipant(ctx, &store.ConversationParticipant{
		ConversationID: convID, PrincipalKind: "user", PrincipalID: env.user.ID, Role: "member",
	}))
	require.Contains(t, listConversationIDsAsUser(t, env.srv, env.user), convID,
		"a project member still sees it")
}
