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

package delegate

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// TestReadRecall_SourceRefAfterMessageRowDeleteIsEmpty pins the store semantics the
// voice post-synthesis source check relies on: once a cited message row is
// hard-deleted from the store, the exact source-ref read of that message returns
// StatusEmpty while a second message from the same, still authorized sender
// stays readable. Deleting only a reply's parent row keeps the reply readable
// with unchanged text but Verified=false.
func TestReadRecall_SourceRefAfterMessageRowDeleteIsEmpty(t *testing.T) {
	env := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	conv := uuid.NewString()
	parentA := env.dispatch(conv, env.designer, now.Add(-10*time.Minute))
	repA := env.reply(replySeed{conv: conv, body: "First designer reply.", replyTo: parentA, agent: env.designer, at: now.Add(-9 * time.Minute)})
	parentB := env.dispatch(conv, env.designer, now.Add(-8*time.Minute))
	repB := env.reply(replySeed{conv: conv, body: "Second designer reply.", replyTo: parentB, agent: env.designer, at: now.Add(-7 * time.Minute)})
	sentID := env.seedOutbound(conv, env.designer, "Please send the plan.", store.MessageDispatchDispatched, now.Add(-6*time.Minute), "", nil)

	readRef := func(kind recall.FactKind, messageID string) recall.Facts {
		t.Helper()
		reqKind := recall.KindReplies
		if kind == recall.FactSent {
			reqKind = recall.KindSent
		}
		facts, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
			Requests:  []recall.FactRequest{{Kind: reqKind, Limit: 1, Exact: true}},
			SourceRef: &recall.SourceRef{MessageID: messageID, AgentID: env.designer.ID, Kind: kind},
			Exact:     true,
		})
		require.NoError(t, err)
		return facts
	}
	requireOne := func(facts recall.Facts, kind recall.FactKind, messageID string) {
		t.Helper()
		require.Equal(t, recall.StatusOK, facts.Status)
		require.Len(t, facts.Facts, 1)
		assert.Equal(t, kind, facts.Facts[0].Kind)
		assert.Equal(t, messageID, facts.Facts[0].MessageID)
		assert.Equal(t, env.designer.ID, facts.Facts[0].AgentID)
	}

	requireOne(readRef(recall.FactReply, repA.MessageID), recall.FactReply, repA.MessageID)
	requireOne(readRef(recall.FactReply, repB.MessageID), recall.FactReply, repB.MessageID)
	requireOne(readRef(recall.FactSent, sentID), recall.FactSent, sentID)

	// Hard-delete the rows the way the chat retention purge does
	// (PurgeChatMessages: message_addressees, then messages). The purge itself
	// also clears hand-migrated webchat_* tables that this ent test schema does
	// not create, so its two ent-table statements are run directly.
	db, ok := env.st.(interface{ DB() *sql.DB })
	require.True(t, ok, "test store exposes DB")
	for _, q := range []string{
		"DELETE FROM message_addressees WHERE message_id IN (?, ?)",
		"DELETE FROM messages WHERE id IN (?, ?)",
	} {
		_, err := db.DB().ExecContext(ctx, q, repB.MessageID, sentID)
		require.NoError(t, err, q)
	}

	_, err := env.st.GetMessage(ctx, repB.MessageID)
	require.ErrorIs(t, err, store.ErrNotFound)

	// The purged reply and sent message read as empty: no fallback to another
	// message, no content.
	for _, tc := range []struct {
		kind recall.FactKind
		id   string
	}{{recall.FactReply, repB.MessageID}, {recall.FactSent, sentID}} {
		facts := readRef(tc.kind, tc.id)
		assert.Equal(t, recall.StatusEmpty, facts.Status, "%s %s", tc.kind, tc.id)
		assert.Empty(t, facts.Facts, "%s %s", tc.kind, tc.id)
	}

	// The other message from the same sender is unaffected; the sender's
	// authorization alone would not have caught the purge.
	before := readRef(recall.FactReply, repA.MessageID)
	requireOne(before, recall.FactReply, repA.MessageID)
	require.True(t, before.Facts[0].Verified)

	// Losing only the parent row keeps the reply readable with the same text
	// but drops the verified parent link, which the voice release check
	// compares against the cited fact.
	_, err = db.DB().ExecContext(ctx, "DELETE FROM message_addressees WHERE message_id = ?", parentA)
	require.NoError(t, err)
	_, err = db.DB().ExecContext(ctx, "DELETE FROM messages WHERE id = ?", parentA)
	require.NoError(t, err)
	after := readRef(recall.FactReply, repA.MessageID)
	requireOne(after, recall.FactReply, repA.MessageID)
	assert.False(t, after.Facts[0].Verified)
	assert.Equal(t, before.Facts[0].QuotedText, after.Facts[0].QuotedText)
	assert.Equal(t, before.Facts[0].Truncated, after.Facts[0].Truncated)
}
