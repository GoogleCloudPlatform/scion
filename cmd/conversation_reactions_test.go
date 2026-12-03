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
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestFormatReactionHistoryLine(t *testing.T) {
	addMsg := &store.Message{
		Type:   messages.TypeReaction,
		Sender: "user:alice@example.com",
		Msg:    "alice reacted 👍 (+1)",
		ReactionEvent: &store.ReactionEventView{
			Op:              "add",
			Emoji:           "👍",
			Name:            "+1",
			TargetMessageID: "1a2b3c4d-0000-0000-0000-000000000001",
			TargetSender:    "agent:code-reviewer",
			TargetExcerpt:   "Plan: migrate the database",
		},
	}
	assert.Equal(t,
		`[reaction] alice 👍 (+1) on code-reviewer's message 1a2b3c4d… "Plan: migrate the database"`,
		formatReactionHistoryLine(addMsg),
	)

	rmMsg := &store.Message{
		Type:   messages.TypeReaction,
		Sender: "agent:code-reviewer",
		Msg:    "Code Reviewer removed 👀 (eyes)",
		ReactionEvent: &store.ReactionEventView{
			Op:              "remove",
			Emoji:           "👀",
			Name:            "eyes",
			TargetMessageID: "1a2b3c4d-0000-0000-0000-000000000001",
		},
	}
	assert.Equal(t,
		`[reaction] code-reviewer removed 👀 (eyes) on message 1a2b3c4d…`,
		formatReactionHistoryLine(rmMsg),
	)

	fallbackMsg := &store.Message{
		Type: messages.TypeReaction,
		Msg:  "Alice reacted 👍 (+1)",
	}
	assert.Equal(t, "[reaction] Alice reacted 👍 (+1)", formatReactionHistoryLine(fallbackMsg))
}

func TestFormatReactionSummaryLine(t *testing.T) {
	assert.Equal(t, "", formatReactionSummaryLine(nil))
	assert.Equal(t, "", formatReactionSummaryLine(&store.MessageReactions{Rev: 2, Items: []store.ReactionSummary{}}))

	sum := &store.MessageReactions{
		Rev: 3,
		Items: []store.ReactionSummary{
			{
				Emoji: "👍",
				Name:  "+1",
				Count: 2,
				Actors: []store.ReactionActorView{
					{Kind: "user", ID: "u1", Name: "alice"},
					{Kind: "user", ID: "u2", Name: "bob"},
				},
			},
			{
				Emoji: "👀",
				Name:  "eyes",
				Count: 1,
				Actors: []store.ReactionActorView{
					{Kind: "agent", ID: "a1", Name: "code-reviewer"},
				},
			},
		},
	}
	assert.Equal(t, "reactions: 👍 2 (alice, bob) · 👀 1 (code-reviewer)", formatReactionSummaryLine(sum))

	overflow := &store.MessageReactions{
		Rev: 12,
		Items: []store.ReactionSummary{
			{
				Emoji: "🚀",
				Name:  "rocket",
				Count: 12,
				Actors: []store.ReactionActorView{
					{Kind: "user", ID: "u1", Name: "alice"},
					{Kind: "agent", ID: "a1", Name: "bot"},
				},
			},
		},
	}
	assert.Equal(t, "reactions: 🚀 12 (alice, bot, +10 more)", formatReactionSummaryLine(overflow))
}

func TestConversationMessages_ReactionRenderingAndJSON(t *testing.T) {
	now := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	edited := now.Add(2 * time.Minute)
	items := []store.Message{
		{
			ID:        "1a2b3c4d-0000-0000-0000-000000000001",
			Sender:    "agent:code-reviewer",
			Recipient: "thread:general",
			Msg:       "Plan: migrate the database",
			Type:      messages.TypeChat,
			CreatedAt: now,
			EditedAt:  &edited,
			Reactions: &store.MessageReactions{
				Rev: 1,
				Items: []store.ReactionSummary{
					{
						Emoji: "👍",
						Name:  "+1",
						Count: 1,
						Actors: []store.ReactionActorView{
							{Kind: "user", ID: "u1", Name: "alice", ReactedAt: now.Add(time.Minute)},
						},
					},
				},
			},
		},
		{
			ID:        "2b3c4d5e-0000-0000-0000-000000000002",
			Sender:    "user:alice@example.com",
			Recipient: "thread:general",
			Msg:       "Alice reacted 👍 (+1)",
			Type:      messages.TypeReaction,
			CreatedAt: now.Add(time.Minute),
			ReactionEvent: &store.ReactionEventView{
				Op:              "add",
				Emoji:           "👍",
				Name:            "+1",
				TargetMessageID: "1a2b3c4d-0000-0000-0000-000000000001",
				TargetSender:    "agent:code-reviewer",
				TargetExcerpt:   "Plan: migrate the database",
			},
		},
	}

	var tableBuf bytes.Buffer
	require.NoError(t, writeConversationMessagesTable(&tableBuf, items, func(id string) string { return id }, true))
	tableOut := tableBuf.String()
	assert.Contains(t, tableOut, "reactions: 👍 1 (alice)")
	assert.Contains(t, tableOut, `[reaction] Alice 👍 (+1) on code-reviewer's message 1a2b3c4d… "Plan: migrate the database"`)

	var fullBuf bytes.Buffer
	require.NoError(t, writeConversationMessagesFull(&fullBuf, items, func(id string) string { return id }))
	fullOut := fullBuf.String()
	assert.Contains(t, fullOut, "  reactions: 👍 1 (alice)")
	assert.Contains(t, fullOut, `[reaction] Alice 👍 (+1) on code-reviewer's message 1a2b3c4d… "Plan: migrate the database"`)

	var getBuf bytes.Buffer
	require.NoError(t, writeGetMessageText(context.Background(), nil, &getBuf, &items[0]))
	getOut := getBuf.String()
	assert.Contains(t, getOut, "EDITED AT")
	assert.Contains(t, getOut, "REACTIONS")
	assert.Contains(t, getOut, "👍 1 (alice)")

	var getReactBuf bytes.Buffer
	require.NoError(t, writeGetMessageText(context.Background(), nil, &getReactBuf, &items[1]))
	assert.Contains(t, getReactBuf.String(), "REACTION")
	assert.Contains(t, getReactBuf.String(), `[reaction] Alice 👍 (+1)`)

	var watchBuf bytes.Buffer
	require.NoError(t, writeWatchEventPlain(&watchBuf, hubclient.WatchEvent{
		OccurredAt: now,
		Data:       &items[0],
	}))
	require.NoError(t, writeWatchEventPlain(&watchBuf, hubclient.WatchEvent{
		OccurredAt: now.Add(time.Minute),
		Data:       &items[1],
	}))
	watchOut := watchBuf.String()
	assert.Contains(t, watchOut, "  reactions: 👍 1 (alice)")
	assert.Contains(t, watchOut, `[reaction] Alice 👍 (+1) on code-reviewer's message 1a2b3c4d… "Plan: migrate the database"`)

	// Verify JSON serialization passes reactions, reactionEvent, and editedAt through.
	raw, err := json.Marshal(items)
	require.NoError(t, err)
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Len(t, decoded, 2)
	assert.NotNil(t, decoded[0]["reactions"])
	assert.NotNil(t, decoded[0]["editedAt"])
	assert.NotNil(t, decoded[1]["reactionEvent"])
}

func TestWriteMessageReactionsDetailText(t *testing.T) {
	var emptyBuf bytes.Buffer
	require.NoError(t, writeMessageReactionsDetailText(&emptyBuf, &store.MessageReactions{Items: []store.ReactionSummary{}}))
	assert.Equal(t, "No reactions.\n", emptyBuf.String())

	now := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	require.NoError(t, writeMessageReactionsDetailText(&buf, &store.MessageReactions{
		Rev: 2,
		Items: []store.ReactionSummary{
			{
				Emoji: "👍",
				Name:  "+1",
				Count: 2,
				Mine:  true,
				Actors: []store.ReactionActorView{
					{Kind: "user", ID: "u1", Name: "Alice", ReactedAt: now},
					{Kind: "agent", ID: "a1", Name: "code-reviewer", ReactedAt: now.Add(time.Minute)},
				},
			},
		},
	}))
	out := buf.String()
	assert.Contains(t, out, "👍 (+1) — 2 (including you)")
	assert.Contains(t, out, "Alice")
	assert.Contains(t, out, "code-reviewer")
}

func TestConversationReactAndReactions_AllowedGates(t *testing.T) {
	assert.True(t, agentAllowed["conversation.react"])
	assert.True(t, agentAllowed["conversation.reactions"])
	assert.True(t, windowsAllowed["conversation.react"])
	assert.True(t, windowsAllowed["conversation.reactions"])
}

func TestReactionDisplayEmoji(t *testing.T) {
	assert.Equal(t, "🙏", reactionDisplayEmoji("pray"))
	assert.Equal(t, "🙏", reactionDisplayEmoji("🙏"))
	assert.Equal(t, "👍", reactionDisplayEmoji("+1"))
	assert.Equal(t, "nope", reactionDisplayEmoji("nope"))
}

func TestFormatReactionHistoryLine_TargetSenderDisplayName(t *testing.T) {
	userTarget := &store.Message{
		Type:   messages.TypeReaction,
		Sender: "agent:code-reviewer",
		Msg:    "Code Reviewer reacted 👍 (+1)",
		ReactionEvent: &store.ReactionEventView{
			Op:               "add",
			Emoji:            "👍",
			Name:             "+1",
			TargetMessageID:  "1a2b3c4d-0000-0000-0000-000000000001",
			TargetSender:     "user:alice@example.com",
			TargetSenderName: "Alice",
		},
	}
	assert.Equal(t,
		"[reaction] code-reviewer 👍 (+1) on Alice's message 1a2b3c4d…",
		formatReactionHistoryLine(userTarget),
	)

	// Without a resolved name the handle is shown; an agent keeps its slug.
	userTarget.ReactionEvent.TargetSenderName = ""
	assert.Contains(t, formatReactionHistoryLine(userTarget), "on alice@example.com's message")
}

func TestMessageDeliveryStatus_ReactionHistoryRowHasNone(t *testing.T) {
	reaction := &store.Message{Type: messages.TypeReaction, DispatchState: store.MessageDispatchNoRecipient}
	assert.Empty(t, messageDeliveryStatus(reaction))

	items := []store.Message{
		*reaction,
		{Type: messages.TypeChat, DispatchState: store.MessageDispatchNoRecipient},
	}
	populateDeliveryStatuses(items)
	assert.Empty(t, items[0].DeliveryStatus)
	assert.Equal(t, store.DeliveryStatusFailed, items[1].DeliveryStatus, "other message types keep the mapping")
}
