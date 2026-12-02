// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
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
	"fmt"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withBatchLookupSize shrinks the IN-list chunk size for one test so small
// inputs exercise the multi-statement path.
func withBatchLookupSize(t *testing.T, n int) {
	t.Helper()
	prev := batchLookupSize
	batchLookupSize = n
	t.Cleanup(func() { batchLookupSize = prev })
}

func TestChunkKeys(t *testing.T) {
	assert.Nil(t, chunkKeys([]string(nil), 2))
	assert.Equal(t, [][]int{{1, 2}, {3, 4}, {5}}, chunkKeys([]int{1, 2, 3, 4, 5}, 2))
	assert.Equal(t, [][]int{{1, 2, 3}}, chunkKeys([]int{1, 2, 3}, 0))
}

// seedLatestMessageMix writes, per group key, a spread of messages that the
// latest-message lookups must tell apart: other channels, mention copies,
// same-instant ties, and groups with nothing visible. key sets ThreadID or
// ConversationID on each message.
func seedLatestMessageMix(t *testing.T, s *MessageStore, keys []string, key func(m *store.Message, k string)) {
	t.Helper()
	ctx := context.Background()
	projectID := uuid.NewString()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	add := func(k, channel, kind string, at time.Time) {
		m := &store.Message{ID: uuid.NewString(), ProjectID: projectID, Sender: "agent:a", Recipient: "user:u",
			RecipientID: "u", Msg: "m", Type: kind, Channel: channel, CreatedAt: at}
		key(m, k)
		require.NoError(t, s.CreateMessage(ctx, m))
	}
	for i, k := range keys {
		at := base.Add(time.Duration(i) * time.Minute)
		switch i % 5 {
		case 0: // visible, then newer on another channel and a newer mention
			add(k, "web", messages.TypeChat, at)
			add(k, "discord", messages.TypeChat, at.Add(time.Second))
			add(k, "web", messages.TypeMention, at.Add(2*time.Second))
		case 1: // several visible, newest wins
			add(k, "web", messages.TypeChat, at)
			add(k, "web", messages.TypeChat, at.Add(time.Second))
			add(k, "web", messages.TypeChat, at.Add(2*time.Second))
		case 2: // same-instant tie, broken by id
			add(k, "web", messages.TypeChat, at)
			add(k, "web", messages.TypeChat, at)
			add(k, "web", messages.TypeChat, at)
		case 3: // nothing visible
			add(k, "web", messages.TypeMention, at)
			add(k, "discord", messages.TypeChat, at)
		case 4: // no messages at all
		}
	}
}

func TestLatestMessagesByConversationIDs_MatchesListMessages(t *testing.T) {
	withBatchLookupSize(t, 3)
	s := newTestMessageStore(t)
	ctx := context.Background()

	keys := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		keys = append(keys, uuid.NewString())
	}
	// A shared thread ID across conversations must not leak between them.
	seedLatestMessageMix(t, s, keys, func(m *store.Message, k string) { m.ConversationID = k; m.ThreadID = "shared" })

	opts := store.LatestMessageOptions{Channel: "web", ExcludeTypes: []string{messages.TypeMention}}
	got, err := s.LatestMessagesByConversationIDs(ctx, keys, opts)
	require.NoError(t, err)
	for _, k := range keys {
		want, err := s.ListMessages(ctx, store.MessageFilter{Channel: opts.Channel,
			ExcludeTypes: opts.ExcludeTypes, ConversationID: k}, store.ListOptions{Limit: 1, SkipTotalCount: true})
		require.NoError(t, err)
		if len(want.Items) == 0 {
			assert.NotContains(t, got, k)
			continue
		}
		require.Contains(t, got, k)
		assert.Equal(t, want.Items[0].ID, got[k].ID, "key %s", k)
		assert.Equal(t, k, got[k].ConversationID)
	}
	assert.Len(t, got, 6)

	_, err = s.LatestMessagesByConversationIDs(ctx, []string{"not-a-uuid"}, opts)
	assert.Error(t, err, "a malformed conversation ID is rejected, as ListMessages rejects it")
}

// TestLatestMessagesByConversationIDs_InterleavedMentions verifies that
// interleaved mention rows (before, between, after, and sharing the exact
// timestamp of non-mention messages) never shadow or displace the latest
// non-mention message in each conversation (ptone/scion#10548).
func TestLatestMessagesByConversationIDs_InterleavedMentions(t *testing.T) {
	s := newTestMessageStore(t)
	ctx := context.Background()
	projectID := uuid.NewString()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	add := func(convID, channel, kind, body string, at time.Time) string {
		m := &store.Message{
			ID:             uuid.NewString(),
			ProjectID:      projectID,
			ConversationID: convID,
			Sender:         "agent:a",
			Recipient:      "user:u",
			RecipientID:    "u",
			Msg:            body,
			Type:           kind,
			Channel:        channel,
			CreatedAt:      at,
		}
		require.NoError(t, s.CreateMessage(ctx, m))
		return m.ID
	}

	// Conversation A: chat -> mention -> chat (expected winner) -> mention -> mention.
	convA := uuid.NewString()
	add(convA, "web", messages.TypeChat, "first", base)
	add(convA, "web", messages.TypeMention, "m1", base.Add(time.Second))
	wantA := add(convA, "web", messages.TypeInstruction, "second-non-mention", base.Add(2*time.Second))
	add(convA, "web", messages.TypeMention, "m2", base.Add(3*time.Second))
	add(convA, "web", messages.TypeMention, "m3", base.Add(4*time.Second))

	// Conversation B: mention and non-mention at the exact same timestamp, plus an older non-mention.
	convB := uuid.NewString()
	add(convB, "web", messages.TypeChat, "older", base)
	add(convB, "web", messages.TypeMention, "same-ts-mention-1", base.Add(5*time.Second))
	wantB := add(convB, "web", messages.TypeChat, "same-ts-chat", base.Add(5*time.Second))
	add(convB, "web", messages.TypeMention, "same-ts-mention-2", base.Add(5*time.Second))

	// Conversation C: only mentions on web -> must be omitted when excluding mentions.
	convC := uuid.NewString()
	add(convC, "web", messages.TypeMention, "only-m1", base)
	add(convC, "web", messages.TypeMention, "only-m2", base.Add(time.Second))

	// Conversation D: mention on web, non-mention on another channel -> omitted for web.
	convD := uuid.NewString()
	add(convD, "web", messages.TypeMention, "web-mention", base)
	add(convD, "discord", messages.TypeChat, "discord-chat", base.Add(time.Second))

	opts := store.LatestMessageOptions{Channel: "web", ExcludeTypes: []string{messages.TypeMention}}
	got, err := s.LatestMessagesByConversationIDs(ctx, []string{convA, convB, convC, convD}, opts)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Contains(t, got, convA)
	assert.Equal(t, wantA, got[convA].ID)
	require.Contains(t, got, convB)
	assert.Equal(t, wantB, got[convB].ID)
	assert.NotContains(t, got, convC)
	assert.NotContains(t, got, convD)

	// Adding a reaction row newer than wantA must not shadow wantA when both
	// mentions and reactions are excluded.
	add(convA, "web", messages.TypeReaction, "reacted 👍", base.Add(10*time.Second))
	gotNoRx, err := s.LatestMessagesByConversationIDs(ctx, []string{convA, convB}, store.LatestMessageOptions{
		Channel:      "web",
		ExcludeTypes: []string{messages.TypeMention, messages.TypeReaction},
	})
	require.NoError(t, err)
	require.Len(t, gotNoRx, 2)
	assert.Equal(t, wantA, gotNoRx[convA].ID)
	assert.Equal(t, wantB, gotNoRx[convB].ID)

	// Without ExcludeTypes, the newest row (reaction on convA, mention on convC) wins.
	allGot, err := s.LatestMessagesByConversationIDs(ctx, []string{convA, convC}, store.LatestMessageOptions{Channel: "web"})
	require.NoError(t, err)
	require.Len(t, allGot, 2)
	assert.Equal(t, "reacted 👍", allGot[convA].Msg)
	assert.Equal(t, "only-m2", allGot[convC].Msg)
}

const (
	messageNonMentionConvChannelCreatedIDIndex = "message_non_mention_conv_channel_created_id"
	messageConvChannelCreatedIDIndex           = "message_conversation_id_channel_created_id"
)

// TestLatestMessagesByConversationIDs_UsesIndexPlan verifies that
// latestMessagesPerGroup resolves each conversation's latest message from the
// message index (the partial non-mention index when ExcludeTypes includes
// "mention", and the full index otherwise) with no full scan of messages on
// SQLite or Postgres (ptone/scion#10548).
func TestLatestMessagesByConversationIDs_UsesIndexPlan(t *testing.T) {
	ctx := context.Background()
	base := enttest.NewClient(t)
	rec := &planRecordingDriver{Driver: base.Driver()}
	client := ent.NewClient(ent.Driver(rec))
	ms := NewMessageStore(client)

	projectID := uuid.NewString()
	baseAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	convIDs := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		cid := uuid.NewString()
		convIDs = append(convIDs, cid)
		for j := 0; j < 20; j++ {
			kind := messages.TypeChat
			if j%3 == 0 {
				kind = messages.TypeMention
			}
			m := &store.Message{
				ID:             uuid.NewString(),
				ProjectID:      projectID,
				ConversationID: cid,
				Sender:         "agent:a",
				Recipient:      "user:u",
				RecipientID:    "u",
				Msg:            fmt.Sprintf("m-%d-%d", i, j),
				Type:           kind,
				Channel:        "web",
				CreatedAt:      baseAt.Add(time.Duration(j) * time.Second),
			}
			require.NoError(t, ms.CreateMessage(ctx, m))
		}
	}

	cases := []struct {
		name      string
		opts      store.LatestMessageOptions
		wantIndex string
	}{
		{
			name:      "exclude_mention_uses_partial_index",
			opts:      store.LatestMessageOptions{Channel: "web", ExcludeTypes: []string{messages.TypeMention}},
			wantIndex: messageNonMentionConvChannelCreatedIDIndex,
		},
		{
			name:      "exclude_mention_and_reaction_uses_partial_index",
			opts:      store.LatestMessageOptions{Channel: "web", ExcludeTypes: []string{messages.TypeMention, messages.TypeReaction}},
			wantIndex: messageNonMentionConvChannelCreatedIDIndex,
		},
		{
			name:      "exclude_mention_reaction_and_notice_uses_partial_index",
			opts:      store.LatestMessageOptions{Channel: "web", ExcludeTypes: []string{messages.TypeMention, messages.TypeReaction, "reaction-notice"}},
			wantIndex: messageNonMentionConvChannelCreatedIDIndex,
		},
		{
			name:      "no_exclude_type_uses_full_index",
			opts:      store.LatestMessageOptions{Channel: "web"},
			wantIndex: messageConvChannelCreatedIDIndex,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec.mu.Lock()
			rec.queries = nil
			rec.mu.Unlock()

			got, err := ms.LatestMessagesByConversationIDs(ctx, convIDs, tc.opts)
			require.NoError(t, err)
			require.Len(t, got, len(convIDs))

			rec.mu.Lock()
			var q *recordedQuery
			for i := range rec.queries {
				if strings.Contains(rec.queries[i].sql, "messages") {
					q = &rec.queries[i]
					break
				}
			}
			rec.mu.Unlock()
			require.NotNil(t, q, "expected a SELECT against messages")

			if base.Driver().Dialect() == dialect.Postgres {
				require.NoError(t, base.Driver().Exec(ctx, "ANALYZE messages", []any{}, nil))
				tx, err := base.Driver().Tx(ctx)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				require.NoError(t, tx.Exec(ctx, "SET LOCAL enable_seqscan = off", []any{}, nil))
				require.NoError(t, tx.Exec(ctx, "SET LOCAL plan_cache_mode = force_generic_plan", []any{}, nil))
				rows := &entsql.Rows{}
				require.NoError(t, tx.Query(ctx, "EXPLAIN "+q.sql, q.args, rows))
				var plan strings.Builder
				for rows.Next() {
					var line string
					require.NoError(t, rows.Scan(&line))
					plan.WriteString(line)
					plan.WriteByte('\n')
				}
				require.NoError(t, rows.Err())
				require.NoError(t, rows.Close())
				t.Logf("Postgres EXPLAIN for %s:\n%s\nSQL: %s", tc.name, plan.String(), q.sql)
				assert.Contains(t, plan.String(), tc.wantIndex)
				assert.NotContains(t, plan.String(), "Seq Scan on messages")
				return
			}

			rows := &entsql.Rows{}
			require.NoError(t, base.Driver().Query(ctx, "EXPLAIN QUERY PLAN "+q.sql, q.args, rows))
			var plan strings.Builder
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				plan.WriteString(detail)
				plan.WriteByte('\n')
			}
			require.NoError(t, rows.Err())
			require.NoError(t, rows.Close())
			t.Logf("SQLite EXPLAIN QUERY PLAN for %s:\n%s\nSQL: %s", tc.name, plan.String(), q.sql)
			assert.Contains(t, plan.String(), "COVERING INDEX "+tc.wantIndex)
			assert.NotContains(t, plan.String(), "SCAN messages")
			assert.NotContains(t, plan.String(), "SCAN latest_message")
			assert.NotContains(t, plan.String(), "TEMP B-TREE")
		})
	}
}

func TestGetConversationsByExternalRefs(t *testing.T) {
	withBatchLookupSize(t, 2)
	s := newTestConversationStore(t)
	ctx := context.Background()

	refs := make([]string, 0, 5)
	ids := map[string]string{}
	for i := 0; i < 5; i++ {
		c := newTestDMConversation("agent", uuid.NewString(), "user", uuid.NewString())
		c.Kind = "direct"
		got, err := s.UpsertConversationByExternalRef(ctx, c)
		require.NoError(t, err)
		refs = append(refs, got.ExternalRef)
		ids[got.ExternalRef] = got.ID
	}
	// Soft-deleted conversations are not returned, as with the single lookup.
	require.NoError(t, s.DeleteConversation(ctx, ids[refs[4]]))
	// Same ref on another surface is not returned.
	other := &store.Conversation{Kind: "direct", Surface: "discord", ExternalRef: refs[0]}
	_, err := s.UpsertConversationByExternalRef(ctx, other)
	require.NoError(t, err)

	got, err := s.GetConversationsByExternalRefs(ctx, "", append(refs, "", "dm:missing"))
	require.NoError(t, err)
	require.Len(t, got, 4)
	for _, ref := range refs[:4] {
		require.Contains(t, got, ref)
		assert.Equal(t, ids[ref], got[ref].ID)
		assert.Equal(t, "native", got[ref].Surface)
		single, err := s.GetConversationByExternalRef(ctx, "native", ref)
		require.NoError(t, err)
		assert.Equal(t, single, got[ref])
	}
	assert.NotContains(t, got, refs[4])

	none, err := s.GetConversationsByExternalRefs(ctx, "native", nil)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestGetUsersByIDs(t *testing.T) {
	withBatchLookupSize(t, 2)
	cs := newTestCompositeStore(t)
	ctx := context.Background()

	var ids []string
	for i := 0; i < 3; i++ {
		u := &store.User{ID: uuid.NewString(), Email: fmt.Sprintf("u%d@example.com", i),
			DisplayName: fmt.Sprintf("User %d", i), Role: store.UserRoleMember, Status: "active", Created: time.Now()}
		require.NoError(t, cs.CreateUser(ctx, u))
		ids = append(ids, u.ID)
	}

	got, err := cs.GetUsersByIDs(ctx, append(ids, uuid.NewString(), "not-a-uuid", ""))
	require.NoError(t, err)
	require.Len(t, got, 3)
	for _, id := range ids {
		single, err := cs.GetUser(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, single, got[id])
	}

	none, err := cs.GetUsersByIDs(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestGetAgentsByIDsIncludingDeleted(t *testing.T) {
	withBatchLookupSize(t, 2)
	s, projectID := newTestAgentStore(t)
	ctx := context.Background()

	var ids []string
	for i := 0; i < 3; i++ {
		a := makeAgent(projectID, fmt.Sprintf("batch-%d", i))
		require.NoError(t, s.CreateAgent(ctx, a))
		ids = append(ids, a.ID)
	}
	deleted, err := s.GetAgent(ctx, ids[2])
	require.NoError(t, err)
	softDeleteAgentAt(t, ctx, s, deleted.ID, time.Now())

	got, err := s.GetAgentsByIDsIncludingDeleted(ctx, append(ids, uuid.NewString(), "not-a-uuid"))
	require.NoError(t, err)
	require.Len(t, got, 3, "soft-deleted agents are included, as GetAgent includes them")
	for _, id := range ids {
		single, err := s.GetAgent(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, single.Name, got[id].Name)
		assert.Equal(t, single.Slug, got[id].Slug)
		assert.Equal(t, single.DeletedAt.IsZero(), got[id].DeletedAt.IsZero())
	}

	live, err := s.GetAgentsByIDs(ctx, ids)
	require.NoError(t, err)
	assert.Len(t, live, 2, "GetAgentsByIDs keeps excluding soft-deleted agents")
}
