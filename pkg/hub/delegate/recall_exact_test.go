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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func TestReadRecall_SourceRefBindsStrictlyDespiteNewerReplies(t *testing.T) {
	env := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	const threeEvents = "First, I requested clarification. Second, I shared an earlier riddle. Third, I chose teal."
	conv1 := uuid.NewString()
	conv2 := uuid.NewString()
	parent1 := env.dispatch(conv1, env.designer, now.Add(-10*time.Minute))
	rep1 := env.reply(replySeed{
		conv: conv1, body: threeEvents, replyTo: parent1,
		agent: env.designer, at: now.Add(-8 * time.Minute),
	})

	// Newer reply from the same agent and a newer reply from another agent.
	parent2 := env.dispatch(conv1, env.designer, now.Add(-5*time.Minute))
	env.reply(replySeed{
		conv: conv1, body: "Newer designer reply.", replyTo: parent2,
		agent: env.designer, at: now.Add(-3 * time.Minute),
	})
	_, other := env.agentIn("beta", "builder")
	parent3 := env.dispatch(conv2, other, now.Add(-2*time.Minute))
	env.reply(replySeed{
		conv: conv2, body: "Newer unrelated builder reply.", replyTo: parent3,
		agent: other, at: now.Add(-1 * time.Minute),
	})

	facts, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{
			MessageID: rep1.MessageID,
			AgentID:   env.designer.ID,
			Kind:      recall.FactReply,
		},
		Exact: true,
	})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, facts.Status)
	require.Len(t, facts.Facts, 1)
	assert.Equal(t, rep1.MessageID, facts.Facts[0].MessageID)
	assert.Equal(t, threeEvents, facts.Facts[0].QuotedText)
	assert.True(t, facts.Facts[0].Verified)

	// Strictly read-only: pending reply row must remain pending (not acked).
	rows, err := env.st.ListDelegateRepliesForRecall(ctx, env.del.ID, env.designer.ID, now.Add(-time.Hour), 10)
	require.NoError(t, err)
	for _, r := range rows {
		if r.MessageID == rep1.MessageID {
			assert.Equal(t, store.DelegateReplyStatePending, r.State)
		}
	}
}

func TestReadRecall_SourceRefAccessRevokedOwnerAndMissingParent(t *testing.T) {
	env := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Seed one verified reply and one missing-parent reply.
	conv1 := uuid.NewString()
	parent := env.dispatch(conv1, env.designer, now.Add(-10*time.Minute))
	repVerified := env.reply(replySeed{
		conv: conv1, body: "Verified source reply.", replyTo: parent,
		agent: env.designer, at: now.Add(-8 * time.Minute),
	})
	repNoParent := env.reply(replySeed{
		conv: conv1, body: "Orphan reply without parent.", replyTo: "",
		agent: env.designer, at: now.Add(-6 * time.Minute),
	})

	// Missing parent: Hub returns Verified=false so Session refuses exact quote.
	factsNoParent, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{
			MessageID: repNoParent.MessageID,
			AgentID:   env.designer.ID,
			Kind:      recall.FactReply,
		},
		Exact: true,
	})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, factsNoParent.Status)
	require.Len(t, factsNoParent.Facts, 1)
	assert.False(t, factsNoParent.Facts[0].Verified)

	// Missing/unknown message_id must return StatusEmpty (never fall back to newer reply).
	factsMissing, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{
			MessageID: "msg-does-not-exist",
			AgentID:   env.designer.ID,
			Kind:      recall.FactReply,
		},
		Exact: true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsMissing.Status)
	assert.Empty(t, factsMissing.Facts)

	// Wrong owner (bob) cannot read alice's focused SourceRef.
	bobID := uuid.NewString()
	require.NoError(t, env.st.CreateUser(ctx, &store.User{ID: bobID, Email: bobID + "@test.local", DisplayName: "Bob", Status: "active"}))
	bob := newTestUser(bobID, "member")
	factsBob, err := env.h.ReadRecall(ctx, bob, recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{
			MessageID: repVerified.MessageID,
			AgentID:   env.designer.ID,
			Kind:      recall.FactReply,
		},
		Exact: true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsBob.Status)
	assert.Empty(t, factsBob.Facts)

	// Revoked agent access returns StatusEmpty (non-enumerating, zero content).
	env.denied[env.designer.ID] = true
	factsRevoked, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{
			MessageID: repVerified.MessageID,
			AgentID:   env.designer.ID,
			Kind:      recall.FactReply,
		},
		Exact: true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsRevoked.Status)
	assert.Empty(t, factsRevoked.Facts)
}
