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

package webchat

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

// webChannelBus is a real broker spoke for the "web" channel. It follows the
// same contract every plugin adapter follows:
//
//   - Subscribe — records the pattern and DISCARDS the handler. Inbound web
//     messages arrive via the hub's own HTTP handlers, exactly as plugin
//     inbound arrives via POST /api/v1/broker/inbound. Installing a real
//     handler here would double-persist and double-stream every message,
//     because FanOut hands the SAME handler to every spoke (F7/F8, #944).
//
//   - Publish — does real work: owns webchat_* state. It does NOT persist the
//     message and does NOT emit the core SSE frame; deliverToUser already
//     does both on the inprocess path. One persistence path remains the
//     invariant.
//
//   - Close — releases the store handle. Returns nil.
//
// Registered as Observer: true, so a webchat_* write failure degrades the
// rail rather than failing the user's message.
type webChannelBus struct {
	log   *slog.Logger
	store WebChatStore
}

// NewWebChannelBus creates a web channel spoke backed by the given store.
func NewWebChannelBus(log *slog.Logger, store WebChatStore) eventbus.EventBus {
	if log == nil {
		log = slog.Default()
	}
	if store == nil {
		panic("webchannel: store cannot be nil")
	}
	return &webChannelBus{
		log:   log,
		store: store,
	}
}

// Publish does real work — updates webchat_* state. It does NOT persist
// the canonical message row or emit the core SSE frame (deliverToUser
// handles both on the inprocess path).
//
// Wave-2 re-key: when Conversation.Kind == "direct" the spoke derives the
// canonical DM key and updates TouchDMActivity; otherwise when ConversationID
// is present it updates TouchTopicActivity for space/group threads. The legacy
// (userID, projectID, agentID) path via TouchThread is kept as a fallback when
// neither conversation path applies. Reply affinity (RecordChannel) still uses
// identityFromTopic.
func (b *webChannelBus) Publish(ctx context.Context, topic string, msg *messages.StructuredMessage) error {
	if msg == nil || msg.ObserverOnly {
		return nil
	}

	// --- Wave-2 conversation-based path ---
	//
	// StructuredMessage has no ID field — the store-assigned ID is only
	// available after deliverToUser persists the message on the inprocess
	// spoke, which runs concurrently. TouchTopicActivity / TouchDMActivity
	// accept empty messageID gracefully (update only last_activity_at);
	// deliverToUser re-touches the DM watermark with the real message ID
	// once the row exists, which is what drives the unread indicator.
	threadHandled := false
	isDirect := msg.Conversation != nil && msg.Conversation.Kind == "direct"
	if isDirect {
		if sKind, sOK := messages.PrincipalKindFromAddress(msg.Sender); sOK {
			if rKind, rOK := messages.PrincipalKindFromAddress(msg.Recipient); rOK && msg.SenderID != "" && msg.RecipientID != "" {
				if dmKey, kind, _, err := messaging.DeriveConversationKey(messaging.KeyInputs{
					SenderKind:    sKind,
					SenderID:      msg.SenderID,
					RecipientKind: rKind,
					RecipientID:   msg.RecipientID,
				}); err == nil && kind == "direct" && strings.HasPrefix(dmKey, "dm:") {
					// Registry rows may not exist yet when the agent speaks first in
					// a DM. TouchDMActivity is a plain UPDATE, so register the
					// participants before touching or the write is a silent no-op.
					RegisterDMParticipants(ctx, b.store, dmKey)

					// DM thread — update both participant rows.
					if err := b.store.TouchDMActivity(ctx, dmKey, ""); err != nil {
						b.log.Error("Failed to update DM activity",
							"conversation_key", dmKey, "error", err)
						return err
					}
					threadHandled = true
				}
			}
		}
	} else if msg.ConversationID != "" {
		// Topic thread (matched by topic ID or conversation_id).
		if err := b.store.TouchTopicActivity(ctx, msg.ConversationID, ""); err != nil {
			b.log.Error("Failed to update topic activity",
				"conversation_id", msg.ConversationID, "error", err)
			return err
		}
		threadHandled = true
	}

	// --- Legacy path: (userID, projectID, agentID) ---
	userID, projectID, agentID, ok := identityFromTopic(topic, msg)
	if !ok {
		// Not a conversation-scoped message; if we handled a thread_id
		// above, that's enough — otherwise nothing to record.
		return nil
	}

	// DEPRECATED(wave-1): Wave-1 thread watermark — writes to webchat_thread.
	// Only fires for legacy agent:<slug> thread_ids (wave-1 messages). V2
	// conversations always set ThreadID to a topic UUID or dm:... key, so
	// they take the threadHandled=true path above and never reach here.
	// This write-stop is architectural: when the v2 flag is ON the frontend
	// uses v2 endpoints exclusively, and all new messages carry v2 thread_ids.
	// Remove this block after wave-1 is permanently retired.
	if !threadHandled {
		now := time.Now().UTC()
		if err := b.store.TouchThread(ctx, userID, projectID, agentID, "", now); err != nil {
			b.log.Error("Failed to update thread watermark",
				"user_id", userID, "project_id", projectID, "agent_id", agentID, "error", err)
			return err
		}
	}

	// Reply affinity — only record "web" affinity when the message is explicitly tagged
	// for the web channel (not during untagged fan-out across all broker spokes).
	// Only the user's own messages count: an agent's outbound reply says nothing
	// about where the user last wrote from and must not overwrite e.g. "telegram".
	if msg.Channel == "web" && strings.HasPrefix(msg.Sender, "user:") {
		if err := b.store.RecordChannel(ctx, userID, projectID, agentID, "web", time.Now().UTC()); err != nil {
			b.log.Error("Failed to record conversation context",
				"user_id", userID, "project_id", projectID, "agent_id", agentID, "error", err)
			return err
		}
	}

	return nil
}

// Subscribe DISCARDS the handler. This is not a shortcut — it is the same
// contract every plugin adapter follows (F7). A real handler causes
// double-persist plus double-SSE (F8, issue #944). Unlike plugin adapters
// that track activeSubs for reconnect replay, the web spoke has no
// reconnect path, so patterns are not retained.
func (b *webChannelBus) Subscribe(_ string, _ eventbus.EventHandler) (eventbus.Subscription, error) {
	return webNoopSubscription{}, nil
}

// InProcessSpoke marks the web spoke as in-process: the fan-out always
// waits for its state writes, so they never outlive the Publish call.
func (b *webChannelBus) InProcessSpoke() {}

// Close releases resources. The store handle is owned by the caller.
func (b *webChannelBus) Close() error {
	return nil
}

// webNoopSubscription is a subscription that does nothing on unsubscribe.
type webNoopSubscription struct{}

func (webNoopSubscription) Unsubscribe() error { return nil }

// identityFromTopic extracts the user, project, and agent IDs from the
// topic and message. Returns false if the message is not a conversation-
// scoped user message (e.g., broadcasts, global messages).
func identityFromTopic(topic string, msg *messages.StructuredMessage) (userID, projectID, agentID string, ok bool) {
	if msg == nil {
		return "", "", "", false
	}
	parsed, err := projectkeys.ParseTopic(topic)
	if err != nil {
		return "", "", "", false
	}

	projectID = parsed.ProjectID

	switch parsed.Kind {
	case projectkeys.TopicKindUser:
		// Agent → user message: topic has the user ID, sender is the agent.
		userID = parsed.Actor
		if strings.HasPrefix(msg.Sender, "agent:") {
			agentID = msg.SenderID
			if agentID == "" {
				agentID = strings.TrimPrefix(msg.Sender, "agent:")
			}
		}
	case projectkeys.TopicKindAgent:
		// User → agent message: topic has the agent slug, recipient is the agent.
		// Phase 6 fix (O1): prefer msg.RecipientID (UUID) over the slug from
		// the topic so that both directions use the same identifier form
		// and webchat_thread / webchat_conversation_context rows are not
		// duplicated for the same conversation.
		agentID = msg.RecipientID
		if agentID == "" {
			agentID = parsed.Actor // fallback to slug when RecipientID is absent
		}
		if strings.HasPrefix(msg.Sender, "user:") {
			userID = msg.SenderID
		}
	default:
		// Broadcast or other — not conversation-scoped.
		return "", "", "", false
	}

	if userID == "" || projectID == "" || agentID == "" {
		return "", "", "", false
	}

	return userID, projectID, agentID, true
}

// RegisterDMParticipants upserts one webchat_dm row per participant of a DM
// conversation key (dm:<kind1>:<id1>:<kind2>:<id2>). It is a no-op for a nil
// store or a malformed key.
//
// Registration must happen before any TouchDMActivity call: TouchDMActivity is
// a plain UPDATE and silently affects zero rows when the registry rows do not
// exist yet — which is the case when an agent is the first to speak in a DM.
func RegisterDMParticipants(ctx context.Context, wcs WebChatStore, key string) {
	if wcs == nil {
		return
	}

	parts := strings.Split(key, ":")
	if len(parts) < 5 {
		return
	}

	kind1, id1 := parts[1], parts[2]
	kind2, id2 := parts[3], parts[4]

	// Ordinary Chat DM lists are strictly scoped to user/agent pairs. Personal
	// delegate DMs (dm:agent:<aid>:delegate:<did>) must never be coerced to
	// "user" or registered in webchat_dm (ptone/scion#12181).
	if (kind1 != "user" && kind1 != "agent") || (kind2 != "user" && kind2 != "agent") {
		return
	}

	// Upsert two rows — one per participant.
	now := time.Now().UTC()

	// Participant 1 → Peer 2.
	peerKind2 := kind2
	if peerKind2 != "agent" {
		peerKind2 = "user"
	}
	_ = wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: key,
		ParticipantID:   id1,
		PeerID:          id2,
		PeerKind:        peerKind2,
		LastActivityAt:  now,
	})

	// Participant 2 → Peer 1.
	peerKind1 := kind1
	if peerKind1 != "agent" {
		peerKind1 = "user"
	}
	_ = wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: key,
		ParticipantID:   id2,
		PeerID:          id1,
		PeerKind:        peerKind1,
		LastActivityAt:  now,
	})
}
