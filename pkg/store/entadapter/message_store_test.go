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

package entadapter

import (
	"context"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestMessageStore(t *testing.T) *MessageStore {
	t.Helper()
	client := enttest.NewClient(t)
	return NewMessageStore(client)
}

func newTestMessage(projectID, recipientID string) *store.Message {
	return &store.Message{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		Sender:      "user:alice",
		SenderID:    "sender-1",
		Recipient:   "agent:coder",
		RecipientID: recipientID,
		Msg:         "Please fix the auth module.",
		Type:        "instruction",
		AgentID:     recipientID,
	}
}

func TestMessageCRUD(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()

	msg := newTestMessage(projectID, "agent-1")
	require.NoError(t, s.CreateMessage(ctx, msg))
	assert.False(t, msg.CreatedAt.IsZero())

	got, err := s.GetMessage(ctx, msg.ID)
	require.NoError(t, err)
	assert.Equal(t, msg.ID, got.ID)
	assert.Equal(t, projectID, got.ProjectID)
	assert.Equal(t, "user:alice", got.Sender)
	assert.Equal(t, "Please fix the auth module.", got.Msg)
	assert.Equal(t, "instruction", got.Type)
	assert.False(t, got.Read)
}

func TestMessageGetNotFound(t *testing.T) {
	s := newTestMessageStore(t)
	_, err := s.GetMessage(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestMessageInvalidInput(t *testing.T) {
	s := newTestMessageStore(t)
	err := s.CreateMessage(context.Background(), &store.Message{ID: uuid.NewString()})
	assert.ErrorIs(t, err, store.ErrInvalidInput)
}

// An attachment-only chat message has no text, so the store accepts an
// empty body and reads it back unchanged (ptone/scion#6146). The send
// handlers decide whether a body is required.
func TestCreateMessage_EmptyBodyRoundTrips(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	msg := newTestMessage(uuid.NewString(), "agent-1")
	msg.Msg = ""
	msg.Type = "chat"

	require.NoError(t, s.CreateMessage(ctx, msg))

	got, err := s.GetMessage(ctx, msg.ID)
	require.NoError(t, err)
	assert.Equal(t, "", got.Msg)
	assert.Equal(t, "chat", got.Type)

	// The identifiers stay required.
	noProject := newTestMessage("", "agent-1")
	noProject.Msg = ""
	assert.ErrorIs(t, s.CreateMessage(ctx, noProject), store.ErrInvalidInput)
}

func TestMarkMessageRead(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	msg := newTestMessage(uuid.NewString(), "agent-1")
	require.NoError(t, s.CreateMessage(ctx, msg))

	require.NoError(t, s.MarkMessageRead(ctx, msg.ID))
	got, err := s.GetMessage(ctx, msg.ID)
	require.NoError(t, err)
	assert.True(t, got.Read)

	assert.ErrorIs(t, s.MarkMessageRead(ctx, uuid.NewString()), store.ErrNotFound)
}

func TestMarkAllMessagesRead(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	recipient := "agent-1"

	for i := 0; i < 3; i++ {
		require.NoError(t, s.CreateMessage(ctx, newTestMessage(projectID, recipient)))
	}
	// A message for a different recipient must stay unread.
	other := newTestMessage(projectID, "agent-2")
	require.NoError(t, s.CreateMessage(ctx, other))

	require.NoError(t, s.MarkAllMessagesRead(ctx, recipient))

	res, err := s.ListMessages(ctx, store.MessageFilter{RecipientID: recipient, OnlyUnread: true}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, res.TotalCount)

	got, err := s.GetMessage(ctx, other.ID)
	require.NoError(t, err)
	assert.False(t, got.Read)
}

func TestListMessagesFilters(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()

	m1 := newTestMessage(projectID, "agent-1")
	m1.SenderID = "user-x"
	require.NoError(t, s.CreateMessage(ctx, m1))

	m2 := newTestMessage(projectID, "agent-2")
	m2.SenderID = "user-x"
	require.NoError(t, s.CreateMessage(ctx, m2))

	// Filter by recipient.
	res, err := s.ListMessages(ctx, store.MessageFilter{RecipientID: "agent-1"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, res.TotalCount)

	// ParticipantID matches sender or recipient.
	res, err = s.ListMessages(ctx, store.MessageFilter{ParticipantID: "user-x"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, res.TotalCount)

	res, err = s.ListMessages(ctx, store.MessageFilter{ParticipantID: "agent-2"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, res.TotalCount)
}

func TestListMessagesExcludeTypeAndSkipCount(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	for i, kind := range []string{"chat", "instruction", "mention"} {
		msg := newTestMessage(projectID, "agent-1")
		msg.Type = kind
		msg.CreatedAt = time.Now().Add(time.Duration(i) * time.Second)
		require.NoError(t, s.CreateMessage(ctx, msg))
	}
	filter := store.MessageFilter{ExcludeTypes: []string{"mention"}}
	page, err := s.ListMessages(ctx, filter, store.ListOptions{Limit: 1, SkipTotalCount: true})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, "instruction", page.Items[0].Type)
	assert.Zero(t, page.TotalCount)
	require.NotEmpty(t, page.NextCursor)
	next, err := s.ListMessages(ctx, filter, store.ListOptions{Limit: 1, Cursor: page.NextCursor})
	require.NoError(t, err)
	require.Len(t, next.Items, 1)
	assert.Equal(t, "chat", next.Items[0].Type)
	assert.Equal(t, 2, next.TotalCount)
	assert.Empty(t, next.NextCursor)
}

func TestListMessagesExcludeFanoutCopies(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	rows := []struct {
		body       string
		kind       string
		fanoutCopy bool
	}{
		{"primary-1", "instruction", false},
		{"primary-1-copy", "mention", true},
		{"sole-mention", "mention", false},
		{"primary-2", "reply", false},
		{"primary-2-copy", "mention", true},
	}
	for i, r := range rows {
		msg := newTestMessage(projectID, "agent-1")
		msg.Msg = r.body
		msg.Type = r.kind
		msg.FanoutCopy = r.fanoutCopy
		msg.CreatedAt = base.Add(time.Duration(i) * time.Second)
		require.NoError(t, s.CreateMessage(ctx, msg))
	}

	// Unfiltered returns all 5 rows with FanoutCopy round-tripped.
	all, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: projectID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Equal(t, 5, all.TotalCount)
	require.Len(t, all.Items, 5)
	assert.True(t, all.Items[0].FanoutCopy)
	assert.False(t, all.Items[1].FanoutCopy)

	// ExcludeFanoutCopies hides only fanout_copy=true rows, keeping the sole
	// TypeMention row visible, with stable TotalCount across cursor pages.
	filter := store.MessageFilter{ProjectID: projectID, ExcludeFanoutCopies: true}
	page1, err := s.ListMessages(ctx, filter, store.ListOptions{Limit: 2})
	require.NoError(t, err)
	require.Equal(t, 3, page1.TotalCount)
	require.Len(t, page1.Items, 2)
	assert.Equal(t, "primary-2", page1.Items[0].Msg)
	assert.Equal(t, "sole-mention", page1.Items[1].Msg)
	assert.Equal(t, "mention", page1.Items[1].Type)
	require.NotEmpty(t, page1.NextCursor)

	page2, err := s.ListMessages(ctx, filter, store.ListOptions{Limit: 2, Cursor: page1.NextCursor})
	require.NoError(t, err)
	require.Equal(t, 3, page2.TotalCount)
	require.Len(t, page2.Items, 1)
	assert.Equal(t, "primary-1", page2.Items[0].Msg)
	assert.Empty(t, page2.NextCursor)
}

// fakePublisher records PublishUserMessage calls to verify the LISTEN/NOTIFY
// design-in hook fires on create.
type fakePublisher struct {
	published []*store.Message
}

func (f *fakePublisher) PublishUserMessage(_ context.Context, msg *store.Message) error {
	f.published = append(f.published, msg)
	return nil
}

func TestCreateMessagePublishesEvent(t *testing.T) {
	base := newTestMessageStore(t)
	pub := &fakePublisher{}
	s := base.WithPublisher(pub)
	ctx := context.Background()

	msg := newTestMessage(uuid.NewString(), "agent-1")
	require.NoError(t, s.CreateMessage(ctx, msg))

	require.Len(t, pub.published, 1)
	assert.Equal(t, msg.ID, pub.published[0].ID)
}

// ---------------------------------------------------------------------------
// CountUnbackfilledMessages
// ---------------------------------------------------------------------------

func TestCountUnbackfilledMessages_ZeroWhenAllBackfilled(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	conversationID := uuid.NewString()

	// Create two messages, then backfill both with a conversation_id.
	m1 := newTestMessage(projectID, "agent-1")
	m2 := newTestMessage(projectID, "agent-1")
	require.NoError(t, s.CreateMessage(ctx, m1))
	require.NoError(t, s.CreateMessage(ctx, m2))
	require.NoError(t, s.SetMessageConversationID(ctx, m1.ID, conversationID))
	require.NoError(t, s.SetMessageConversationID(ctx, m2.ID, conversationID))

	count, err := s.CountUnbackfilledMessages(ctx, projectID)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

func TestCountUnbackfilledMessages_SomeUnbackfilled(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	conversationID := uuid.NewString()

	// Create three messages; backfill only one.
	m1 := newTestMessage(projectID, "agent-1")
	m2 := newTestMessage(projectID, "agent-1")
	m3 := newTestMessage(projectID, "agent-1")
	require.NoError(t, s.CreateMessage(ctx, m1))
	require.NoError(t, s.CreateMessage(ctx, m2))
	require.NoError(t, s.CreateMessage(ctx, m3))
	require.NoError(t, s.SetMessageConversationID(ctx, m1.ID, conversationID))

	count, err := s.CountUnbackfilledMessages(ctx, projectID)
	require.NoError(t, err)
	assert.Equal(t, 2, count)
}

func TestCountUnbackfilledMessages_ProjectScopingFilters(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()

	projectA := uuid.NewString()
	projectB := uuid.NewString()
	conversationID := uuid.NewString()

	// Project A: 3 messages, backfill 1 → 2 unbackfilled.
	a1 := newTestMessage(projectA, "agent-1")
	a2 := newTestMessage(projectA, "agent-1")
	a3 := newTestMessage(projectA, "agent-1")
	require.NoError(t, s.CreateMessage(ctx, a1))
	require.NoError(t, s.CreateMessage(ctx, a2))
	require.NoError(t, s.CreateMessage(ctx, a3))
	require.NoError(t, s.SetMessageConversationID(ctx, a1.ID, conversationID))

	// Project B: 2 messages, backfill 0 → 2 unbackfilled.
	b1 := newTestMessage(projectB, "agent-1")
	b2 := newTestMessage(projectB, "agent-1")
	require.NoError(t, s.CreateMessage(ctx, b1))
	require.NoError(t, s.CreateMessage(ctx, b2))

	// Scoped to project A → must return 2, NOT 4.
	countA, err := s.CountUnbackfilledMessages(ctx, projectA)
	require.NoError(t, err)
	assert.Equal(t, 2, countA, "project A should have exactly 2 unbackfilled messages")

	// Scoped to project B → must return 2, NOT 4.
	countB, err := s.CountUnbackfilledMessages(ctx, projectB)
	require.NoError(t, err)
	assert.Equal(t, 2, countB, "project B should have exactly 2 unbackfilled messages")
}

func TestCountUnbackfilledMessages_EmptyProjectIDCountsAll(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()

	projectA := uuid.NewString()
	projectB := uuid.NewString()
	conversationID := uuid.NewString()

	// Project A: 2 messages, backfill 1 → 1 unbackfilled.
	a1 := newTestMessage(projectA, "agent-1")
	a2 := newTestMessage(projectA, "agent-1")
	require.NoError(t, s.CreateMessage(ctx, a1))
	require.NoError(t, s.CreateMessage(ctx, a2))
	require.NoError(t, s.SetMessageConversationID(ctx, a1.ID, conversationID))

	// Project B: 1 message, no backfill → 1 unbackfilled.
	b1 := newTestMessage(projectB, "agent-1")
	require.NoError(t, s.CreateMessage(ctx, b1))

	// Empty projectID → counts all unbackfilled across both projects.
	count, err := s.CountUnbackfilledMessages(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, 2, count, "empty projectID should count unbackfilled messages across all projects")
}

func TestCountUnbackfilledMessages_InvalidProjectIDReturnsError(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()

	count, err := s.CountUnbackfilledMessages(ctx, "not-a-uuid")
	assert.Error(t, err)
	assert.Equal(t, 0, count)
}

// TestMessageProjectProvenanceRoundTrip pins ptone/scion#2282: the
// server-derived SenderProjectID / RecipientProjectID stamps must survive a
// CreateMessage -> read round-trip on every read path, and an absent stamp
// (human sender, legacy row) must read back as nil.
func TestMessageProjectProvenanceRoundTrip(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	senderProj := uuid.NewString()
	recipientProj := projectID

	stamped := newTestMessage(projectID, "agent-1")
	stamped.Sender = "agent:peer"
	stamped.SenderProjectID = &senderProj
	stamped.RecipientProjectID = &recipientProj
	require.NoError(t, s.CreateMessage(ctx, stamped))

	unstamped := newTestMessage(projectID, "agent-1")
	require.NoError(t, s.CreateMessage(ctx, unstamped))

	emptyStr := ""
	emptyStamp := newTestMessage(projectID, "agent-1")
	emptyStamp.SenderProjectID = &emptyStr
	require.NoError(t, s.CreateMessage(ctx, emptyStamp))

	assertStamped := func(t *testing.T, got *store.Message) {
		t.Helper()
		require.NotNil(t, got.SenderProjectID, "SenderProjectID must be persisted")
		require.NotNil(t, got.RecipientProjectID, "RecipientProjectID must be persisted")
		assert.Equal(t, senderProj, *got.SenderProjectID)
		assert.Equal(t, recipientProj, *got.RecipientProjectID)
	}

	t.Run("GetMessage", func(t *testing.T) {
		got, err := s.GetMessage(ctx, stamped.ID)
		require.NoError(t, err)
		assertStamped(t, got)

		got, err = s.GetMessage(ctx, unstamped.ID)
		require.NoError(t, err)
		assert.Nil(t, got.SenderProjectID)
		assert.Nil(t, got.RecipientProjectID)

		got, err = s.GetMessage(ctx, emptyStamp.ID)
		require.NoError(t, err)
		assert.Nil(t, got.SenderProjectID, "an empty stamp persists as NULL")
	})

	t.Run("GetMessagesByIDs", func(t *testing.T) {
		got, err := s.GetMessagesByIDs(ctx, []string{stamped.ID, unstamped.ID})
		require.NoError(t, err)
		require.Contains(t, got, stamped.ID)
		assertStamped(t, got[stamped.ID])
		assert.Nil(t, got[unstamped.ID].SenderProjectID)
	})

	t.Run("ListMessages", func(t *testing.T) {
		res, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: projectID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		var found bool
		for i := range res.Items {
			if res.Items[i].ID == stamped.ID {
				found = true
				assertStamped(t, &res.Items[i])
			}
		}
		assert.True(t, found)
	})
}

func TestMessageProjectProvenanceRejectsMalformedID(t *testing.T) {
	s := newTestMessageStore(t)
	bad := "not-a-uuid"
	msg := newTestMessage(uuid.NewString(), "agent-1")
	msg.RecipientProjectID = &bad
	assert.ErrorIs(t, s.CreateMessage(context.Background(), msg), store.ErrInvalidInput)
}

// TestMessageDelegationAttribution_RoundTrip: the authorizing user and the
// grant of a message sent with an agent delegated credential
// (.design/agent-delegation.md §14.5) are stored and read back; a message
// without them reads back empty. Runs on both backends (enttest).
func TestMessageDelegationAttribution_RoundTrip(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()

	delegated := newTestMessage(projectID, "agent-b")
	delegated.Sender, delegated.SenderID = "agent:agent-a", "agent-a"
	delegated.AuthorizingUserID = uuid.NewString()
	delegated.DelegationGrantID = uuid.NewString()
	require.NoError(t, s.CreateMessage(ctx, delegated))
	plain := newTestMessage(projectID, "agent-b")
	require.NoError(t, s.CreateMessage(ctx, plain))

	got, err := s.GetMessage(ctx, delegated.ID)
	require.NoError(t, err)
	assert.Equal(t, delegated.AuthorizingUserID, got.AuthorizingUserID)
	assert.Equal(t, delegated.DelegationGrantID, got.DelegationGrantID)
	assert.Equal(t, "agent:agent-a", got.Sender, "the sender stays the agent")

	got, err = s.GetMessage(ctx, plain.ID)
	require.NoError(t, err)
	assert.Empty(t, got.AuthorizingUserID)
	assert.Empty(t, got.DelegationGrantID)

	list, err := s.ListMessages(ctx, store.MessageFilter{RecipientID: "agent-b"}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	attributed := 0
	for _, m := range list.Items {
		if m.ID == delegated.ID {
			attributed++
			assert.Equal(t, delegated.AuthorizingUserID, m.AuthorizingUserID)
			assert.Equal(t, delegated.DelegationGrantID, m.DelegationGrantID)
		} else {
			assert.Empty(t, m.AuthorizingUserID)
			assert.Empty(t, m.DelegationGrantID)
		}
	}
	assert.Equal(t, 1, attributed)
}

func TestCreateMessage_BumpsConversationLastActivityAt(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()
	projectID := uuid.NewString()

	base := time.Now().UTC().Truncate(time.Microsecond)
	oldTime := base.Add(-2 * time.Hour)
	newerTime := base.Add(-1 * time.Hour)

	convOld := &store.Conversation{
		ID:             uuid.NewString(),
		ProjectID:      &projectID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    "thread:" + projectID + ":old",
		DisplayName:    "old-thread",
		LastActivityAt: oldTime,
	}
	convNew := &store.Conversation{
		ID:             uuid.NewString(),
		ProjectID:      &projectID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    "thread:" + projectID + ":new",
		DisplayName:    "new-thread",
		LastActivityAt: newerTime,
	}
	require.NoError(t, cs.CreateConversation(ctx, convOld))
	require.NoError(t, cs.CreateConversation(ctx, convNew))

	// Initially convNew sorts ahead of convOld.
	list, err := cs.ListConversations(ctx, store.ConversationFilter{ProjectID: projectID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	assert.Equal(t, convNew.ID, list.Items[0].ID)
	assert.Equal(t, convOld.ID, list.Items[1].ID)

	// Persisting a message into convOld must advance its last_activity_at and move it to the top.
	msg := newTestMessage(projectID, "agent-1")
	msg.ConversationID = convOld.ID
	require.NoError(t, cs.CreateMessage(ctx, msg))

	gotOld, err := cs.GetConversation(ctx, convOld.ID)
	require.NoError(t, err)
	assert.True(t, gotOld.LastActivityAt.After(newerTime),
		"expected convOld.LastActivityAt (%s) to advance past newerTime (%s)", gotOld.LastActivityAt, newerTime)
	assert.False(t, gotOld.LastActivityAt.Before(msg.CreatedAt.Truncate(time.Microsecond)),
		"expected convOld.LastActivityAt (%s) >= msg.CreatedAt (%s)", gotOld.LastActivityAt, msg.CreatedAt)

	list, err = cs.ListConversations(ctx, store.ConversationFilter{ProjectID: projectID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	assert.Equal(t, convOld.ID, list.Items[0].ID, "convOld must now sort first after receiving a message")
	assert.Equal(t, convNew.ID, list.Items[1].ID)

	// A backdated message must not regress last_activity_at backward.
	afterFirst := gotOld.LastActivityAt
	backdated := newTestMessage(projectID, "agent-1")
	backdated.ConversationID = convOld.ID
	backdated.CreatedAt = base.Add(-3 * time.Hour)
	require.NoError(t, cs.CreateMessage(ctx, backdated))

	gotOld, err = cs.GetConversation(ctx, convOld.ID)
	require.NoError(t, err)
	assert.True(t, gotOld.LastActivityAt.Equal(afterFirst),
		"backdated message must not regress last_activity_at: got %s, want %s", gotOld.LastActivityAt, afterFirst)

	// CreateMessage inside WithTx (inTx == true) must also advance last_activity_at.
	futureTime := base.Add(1 * time.Hour)
	err = cs.WithTx(ctx, func(tx store.Store) error {
		txMsg := newTestMessage(projectID, "agent-1")
		txMsg.ConversationID = convOld.ID
		txMsg.CreatedAt = futureTime
		return tx.CreateMessage(ctx, txMsg)
	})
	require.NoError(t, err)

	gotOld, err = cs.GetConversation(ctx, convOld.ID)
	require.NoError(t, err)
	assert.True(t, gotOld.LastActivityAt.Equal(futureTime),
		"in-tx CreateMessage must advance last_activity_at: got %s, want %s", gotOld.LastActivityAt, futureTime)

	// SetMessageConversationID (backfill/migration) must not bump last_activity_at to now.
	unlinked := newTestMessage(projectID, "agent-1")
	unlinked.CreatedAt = base.Add(-4 * time.Hour)
	require.NoError(t, cs.CreateMessage(ctx, unlinked))
	require.NoError(t, cs.SetMessageConversationID(ctx, unlinked.ID, convNew.ID))

	gotNew, err := cs.GetConversation(ctx, convNew.ID)
	require.NoError(t, err)
	assert.True(t, gotNew.LastActivityAt.Equal(newerTime),
		"SetMessageConversationID must not alter last_activity_at: got %s, want %s", gotNew.LastActivityAt, newerTime)
}
