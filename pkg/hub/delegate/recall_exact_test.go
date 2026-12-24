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

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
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

func TestReadRecall_SourceRefReplyIsolationGuards(t *testing.T) {
	env := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	convA := uuid.NewString()
	convB := uuid.NewString()
	projOther, otherAgent := env.agentIn("beta", "builder")

	// Control: matching sender, conversation, and project succeeds.
	parent := env.dispatch(convA, env.designer, now.Add(-10*time.Minute))
	good := env.reply(replySeed{
		conv: convA, body: "Control verified reply.", replyTo: parent,
		agent: env.designer, at: now.Add(-8 * time.Minute),
	})
	factsGood, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: good.MessageID, AgentID: env.designer.ID, Kind: recall.FactReply},
		Exact:     true,
	})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, factsGood.Status)
	require.Len(t, factsGood.Facts, 1)
	assert.Equal(t, good.MessageID, factsGood.Facts[0].MessageID)

	// Case 1: Message row has a different ConversationID than the pending reply row.
	msgBadConv := uuid.NewString()
	require.NoError(t, env.st.CreateMessage(ctx, &store.Message{
		ID: msgBadConv, ProjectID: env.designer.ProjectID, ConversationID: convB,
		Sender: "agent:" + env.designer.Slug, SenderID: env.designer.ID,
		Recipient: PrincipalKind + ":" + env.del.ID, RecipientID: env.del.ID,
		Msg: "Cross-conversation body.", Type: messages.TypeInstruction, AgentID: env.designer.ID,
		DispatchState: store.MessageDispatchDispatched, ReplyToMessageID: parent, CreatedAt: now.Add(-7 * time.Minute),
	}))
	require.NoError(t, env.st.EnqueueDelegateReply(ctx, &store.DelegatePendingReply{
		DelegateID: env.del.ID, OwnerUserID: env.aliceID, ConversationID: convA, MessageID: msgBadConv,
		SenderAgentID: env.designer.ID, SenderAgentSlug: env.designer.Slug, ProjectID: env.designer.ProjectID,
		CreatedAt: now.Add(-7 * time.Minute),
	}, 200))
	factsBadConv, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: msgBadConv, AgentID: env.designer.ID, Kind: recall.FactReply},
		Exact:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsBadConv.Status)
	assert.Empty(t, factsBadConv.Facts)

	// Case 2: Message row has a different ProjectID than the agent's project.
	badProj := env.reply(replySeed{
		conv: convA, body: "Cross-project body.", replyTo: parent,
		agent: env.designer, at: now.Add(-6 * time.Minute), msgProject: projOther.ID,
	})
	factsBadProj, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: badProj.MessageID, AgentID: env.designer.ID, Kind: recall.FactReply},
		Exact:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsBadProj.Status)
	assert.Empty(t, factsBadProj.Facts)

	// Case 3: Message row has a different SenderID than the resolved agent.
	msgBadSender := uuid.NewString()
	require.NoError(t, env.st.CreateMessage(ctx, &store.Message{
		ID: msgBadSender, ProjectID: env.designer.ProjectID, ConversationID: convA,
		Sender: "agent:" + otherAgent.Slug, SenderID: otherAgent.ID,
		Recipient: PrincipalKind + ":" + env.del.ID, RecipientID: env.del.ID,
		Msg: "Mismatched sender body.", Type: messages.TypeInstruction, AgentID: env.designer.ID,
		DispatchState: store.MessageDispatchDispatched, ReplyToMessageID: parent, CreatedAt: now.Add(-5 * time.Minute),
	}))
	require.NoError(t, env.st.EnqueueDelegateReply(ctx, &store.DelegatePendingReply{
		DelegateID: env.del.ID, OwnerUserID: env.aliceID, ConversationID: convA, MessageID: msgBadSender,
		SenderAgentID: env.designer.ID, SenderAgentSlug: env.designer.Slug, ProjectID: env.designer.ProjectID,
		CreatedAt: now.Add(-5 * time.Minute),
	}, 200))
	factsBadSender, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: msgBadSender, AgentID: env.designer.ID, Kind: recall.FactReply},
		Exact:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsBadSender.Status)
	assert.Empty(t, factsBadSender.Facts)
}

func TestReadRecall_SourceRefSentGuards(t *testing.T) {
	env := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	conv := uuid.NewString()
	projOther, otherAgent := env.agentIn("beta", "builder")

	// (a) Happy path: owning delegate's outbound sent message reads cleanly.
	goodSentID := uuid.NewString()
	dispatchedAt := now.Add(-10 * time.Minute)
	require.NoError(t, env.st.CreateMessage(ctx, &store.Message{
		ID: goodSentID, ProjectID: env.designer.ProjectID, ConversationID: conv,
		Sender: PrincipalKind + ":" + env.del.ID, SenderID: env.del.ID,
		Recipient: "agent:" + env.designer.Slug, RecipientID: env.designer.ID,
		Msg: "Please check the release checklist.", Type: messages.TypeInstruction, AgentID: env.designer.ID,
		DispatchState: store.MessageDispatchDispatched, DispatchedAt: &dispatchedAt, CreatedAt: dispatchedAt,
	}))
	factsGood, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindSent, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: goodSentID, AgentID: env.designer.ID, Kind: recall.FactSent},
		Exact:     true,
	})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, factsGood.Status)
	require.Len(t, factsGood.Facts, 1)
	assert.Equal(t, recall.FactSent, factsGood.Facts[0].Kind)
	assert.Equal(t, goodSentID, factsGood.Facts[0].MessageID)
	assert.Equal(t, "Please check the release checklist.", factsGood.Facts[0].QuotedText)
	assert.Equal(t, recall.DeliverySent, factsGood.Facts[0].Delivery)

	// (b) Another delegate's sent message ID must be denied for alice, while readable by its owner bob.
	bobID := uuid.NewString()
	require.NoError(t, env.st.CreateUser(ctx, &store.User{ID: bobID, Email: bobID + "@test.local", DisplayName: "Bob", Status: "active"}))
	bobDel, err := env.st.GetOrCreatePersonalDelegate(ctx, bobID)
	require.NoError(t, err)
	bob := newTestUser(bobID, "member")
	bobSentID := uuid.NewString()
	require.NoError(t, env.st.CreateMessage(ctx, &store.Message{
		ID: bobSentID, ProjectID: env.designer.ProjectID, ConversationID: conv,
		Sender: PrincipalKind + ":" + bobDel.ID, SenderID: bobDel.ID,
		Recipient: "agent:" + env.designer.Slug, RecipientID: env.designer.ID,
		Msg: "Bob private outbound message.", Type: messages.TypeInstruction, AgentID: env.designer.ID,
		DispatchState: store.MessageDispatchDispatched, DispatchedAt: &dispatchedAt, CreatedAt: dispatchedAt,
	}))
	factsAliceForeign, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindSent, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: bobSentID, AgentID: env.designer.ID, Kind: recall.FactSent},
		Exact:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsAliceForeign.Status)
	assert.Empty(t, factsAliceForeign.Facts)
	// Control: bob can read his own sent message.
	factsBobOwn, err := env.h.ReadRecall(ctx, bob, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindSent, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: bobSentID, AgentID: env.designer.ID, Kind: recall.FactSent},
		Exact:     true,
	})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, factsBobOwn.Status)
	require.Len(t, factsBobOwn.Facts, 1)
	assert.Equal(t, bobSentID, factsBobOwn.Facts[0].MessageID)

	// (c) Message addressed to a different agent in the SAME project (RecipientID != ref.AgentID) must be denied.
	sameProjOther := &store.Agent{
		ID: uuid.NewString(), Slug: "reviewer", Name: "reviewer",
		ProjectID: env.projA.ID, MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, env.st.CreateAgent(ctx, sameProjOther))
	factsWrongRecipient, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindSent, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: goodSentID, AgentID: sameProjOther.ID, Kind: recall.FactSent},
		Exact:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsWrongRecipient.Status)
	assert.Empty(t, factsWrongRecipient.Facts)
	_ = otherAgent

	// (d) Cross-project sent message (msg.ProjectID != ag.ProjectID) must be denied.
	crossProjSentID := uuid.NewString()
	require.NoError(t, env.st.CreateMessage(ctx, &store.Message{
		ID: crossProjSentID, ProjectID: projOther.ID, ConversationID: conv,
		Sender: PrincipalKind + ":" + env.del.ID, SenderID: env.del.ID,
		Recipient: "agent:" + env.designer.Slug, RecipientID: env.designer.ID,
		Msg: "Cross-project outbound.", Type: messages.TypeInstruction, AgentID: env.designer.ID,
		DispatchState: store.MessageDispatchDispatched, DispatchedAt: &dispatchedAt, CreatedAt: dispatchedAt,
	}))
	factsCrossProj, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindSent, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: crossProjSentID, AgentID: env.designer.ID, Kind: recall.FactSent},
		Exact:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsCrossProj.Status)
	assert.Empty(t, factsCrossProj.Facts)

	// (e) Sent message past the 7-day retention window must be denied.
	expiredAt := now.Add(-store.DefaultDelegateSettledReplyRetention - time.Hour)
	expiredSentID := uuid.NewString()
	require.NoError(t, env.st.CreateMessage(ctx, &store.Message{
		ID: expiredSentID, ProjectID: env.designer.ProjectID, ConversationID: conv,
		Sender: PrincipalKind + ":" + env.del.ID, SenderID: env.del.ID,
		Recipient: "agent:" + env.designer.Slug, RecipientID: env.designer.ID,
		Msg: "Expired outbound.", Type: messages.TypeInstruction, AgentID: env.designer.ID,
		DispatchState: store.MessageDispatchDispatched, DispatchedAt: &expiredAt, CreatedAt: expiredAt,
	}))
	factsExpired, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindSent, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: expiredSentID, AgentID: env.designer.ID, Kind: recall.FactSent},
		Exact:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsExpired.Status)
	assert.Empty(t, factsExpired.Facts)
}

func TestReadRecall_SourceRefMessageIDOnlyDurableFocus(t *testing.T) {
	env := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	conv := uuid.NewString()
	parent := env.dispatch(conv, env.designer, now.Add(-10*time.Minute))
	rep := env.reply(replySeed{
		conv: conv, body: "Restored card reply body.", replyTo: parent,
		agent: env.designer, at: now.Add(-8 * time.Minute),
	})

	// Authorized durable focus by message_id alone (AgentID omitted) resolves and authorizes.
	factsOK, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}},
		SourceRef: &recall.SourceRef{MessageID: rep.MessageID, Kind: recall.FactReply},
	})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, factsOK.Status)
	require.Len(t, factsOK.Facts, 1)
	assert.Equal(t, rep.MessageID, factsOK.Facts[0].MessageID)
	assert.Equal(t, env.designer.ID, factsOK.Facts[0].AgentID)

	// Unknown message_id returns StatusEmpty.
	factsUnknown, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}},
		SourceRef: &recall.SourceRef{MessageID: "msg-unknown", Kind: recall.FactReply},
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsUnknown.Status)

	// Cross-user caller cannot resolve alice's message_id.
	bobID := uuid.NewString()
	require.NoError(t, env.st.CreateUser(ctx, &store.User{ID: bobID, Email: bobID + "@test.local", DisplayName: "Bob", Status: "active"}))
	bob := newTestUser(bobID, "member")
	factsBob, err := env.h.ReadRecall(ctx, bob, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}},
		SourceRef: &recall.SourceRef{MessageID: rep.MessageID, Kind: recall.FactReply},
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsBob.Status)

	// Revoked agent returns StatusEmpty.
	env.denied[env.designer.ID] = true
	factsRevoked, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:  []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}},
		SourceRef: &recall.SourceRef{MessageID: rep.MessageID, Kind: recall.FactReply},
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsRevoked.Status)
}

func TestReadRecall_ExactFirstTurnTopicResolution(t *testing.T) {
	env := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Seed Holly with an earlier poll reply AND a newer unrelated CSS reply.
	_, holly := env.agentIn("gamma", "holly")
	conv := uuid.NewString()
	p1 := env.dispatch(conv, holly, now.Add(-12*time.Minute))
	repPoll := env.reply(replySeed{
		conv: conv, body: "I voted for Tuesday afternoon on the poll.", replyTo: p1,
		agent: holly, at: now.Add(-10 * time.Minute),
	})
	p2 := env.dispatch(conv, holly, now.Add(-6*time.Minute))
	env.reply(replySeed{
		conv: conv, body: "Finished updating the CSS layout.", replyTo: p2,
		agent: holly, at: now.Add(-4 * time.Minute),
	})

	// 1. Exact read with topic "poll" (even with Limit=1!) selects ONLY the poll reply,
	//    NEVER the newer unrelated CSS reply.
	factsPoll, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:   []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly", Limit: 1, Exact: true}},
		Exact:      true,
		TopicTerms: []string{"poll"},
	})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, factsPoll.Status)
	require.Len(t, factsPoll.Facts, 1)
	assert.Equal(t, repPoll.MessageID, factsPoll.Facts[0].MessageID)
	assert.Contains(t, factsPoll.Facts[0].QuotedText, "Tuesday afternoon")

	// 2. Topic that matches 0 replies ("budget") returns StatusEmpty (never silently newest).
	factsNone, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:   []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly", Limit: 1, Exact: true}},
		Exact:      true,
		TopicTerms: []string{"budget"},
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, factsNone.Status)
	assert.Empty(t, factsNone.Facts)

	// 3. No topic with 2 replies returns StatusAmbiguous (never silently newest).
	factsNoTopic, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly", Limit: 1, Exact: true}},
		Exact:    true,
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusAmbiguous, factsNoTopic.Status)
	assert.Empty(t, factsNoTopic.Facts)

	// 4. Two replies matching topic "poll" returns StatusAmbiguous (clarify, no content).
	p3 := env.dispatch(conv, holly, now.Add(-3*time.Minute))
	env.reply(replySeed{
		conv: conv, body: "Actually Wednesday works on the poll too.", replyTo: p3,
		agent: holly, at: now.Add(-2 * time.Minute),
	})
	factsAmbigPoll, err := env.h.ReadRecall(ctx, env.alice, recall.Query{
		Requests:   []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly", Limit: 1, Exact: true}},
		Exact:      true,
		TopicTerms: []string{"poll"},
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusAmbiguous, factsAmbigPoll.Status)
	assert.Empty(t, factsAmbigPoll.Facts)
}
