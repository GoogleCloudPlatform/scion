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

import "github.com/GoogleCloudPlatform/scion/pkg/store"

// TopicEvent is published on project.<id>.chat.topic when a topic is
// created, updated, or deleted. It carries the action and the full
// topic snapshot so subscribers can update their local state without
// a subsequent REST fetch.
type TopicEvent struct {
	Action    string       `json:"action"` // "created", "updated", "deleted"
	Topic     WebChatTopic `json:"topic"`
	ActorKind string       `json:"actorKind,omitempty"`
	ActorID   string       `json:"actorId,omitempty"`
}

// ChatReadStateEvent is published on user.<peerID>.chat.read-state when a DM
// participant advances their read watermark. The peer's client uses it to
// render the "seen" indicator on the messages it sent. It is also published
// on the reader's own user.<userID>.chat.read-state for a mark-unread, a
// normal read, or a mute change, so their other sessions can refresh.
type ChatReadStateEvent struct {
	ConversationKey string `json:"conversationKey"`
	// UserID is the reader — the participant whose watermark moved.
	UserID    string `json:"userId"`
	MessageID string `json:"messageId"`
	ReadAt    string `json:"readAt"`
	// Unread is true only when this event was published by mark-unread
	// (PublishChatOwnReadStateEvent), never by a normal /read advance. It is
	// the sole authority the client uses to decide "this is a mark-unread
	// notification" — NOT the userId match, which is also true for the
	// reader's own read and mute events (PublishChatOwnStateChanged).
	Unread bool `json:"unread,omitempty"`
	// Muted is set only on the caller's own event for a mute or unmute
	// (PublishChatOwnStateChanged); nil on every other read-state event.
	Muted *bool `json:"muted,omitempty"`
}

// ChatMessageEditedEvent is published when a message is edited.
// Published on project.<projectID>.chat.message.edited and
// user.<id>.chat.dm for DM edits.
type ChatMessageEditedEvent struct {
	ConversationKey string `json:"conversationKey"`
	MessageID       string `json:"messageId"`
	Content         string `json:"content"`
	EditedAt        string `json:"editedAt"`
}

// ChatMessageDeletedEvent is published when a message is soft-deleted.
// Published on project.<projectID>.chat.message.deleted and
// user.<id>.chat.dm for DM deletes.
type ChatMessageDeletedEvent struct {
	ConversationKey string `json:"conversationKey"`
	MessageID       string `json:"messageId"`
	DeletedAt       string `json:"deletedAt"`
}

// DMPromotedEvent is published on user.<id>.chat.dm.promoted when a DM
// is promoted to a space thread. The DM participant's client should close
// the DM view and optionally navigate to the new thread.
type DMPromotedEvent struct {
	// OldConversationKey is the DM key that was promoted.
	OldConversationKey string `json:"oldConversationKey"`
	// NewTopic is the created thread.
	NewTopic WebChatTopic `json:"newTopic"`
}

// ChatDMLifecycleEvent is published on user.<id>.chat.dm.lifecycle when a
// native DM conversation is deleted, archived, or unarchived.
type ChatDMLifecycleEvent struct {
	ConversationKey string `json:"conversationKey"`
	ConversationID  string `json:"conversationId"`
	Action          string `json:"action"`
}

// ChatReactionEventActor identifies the principal who triggered a live
// reaction change event (ptone/scion#1039, design §3.5).
type ChatReactionEventActor struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source,omitempty"`
}

// ChatMessageReactionsEvent is published on project.<projectID>.chat.message.reactions
// for project threads and user.<participantID>.chat.message.reactions for each
// user participant of a DM when a message's reactions change (add, remove, or
// clear on soft-delete; ptone/scion#1039, design §3.5).
// Reactions omits per-viewer Mine; clients resolve Mine locally from Actor.ID.
type ChatMessageReactionsEvent struct {
	ConversationKey string                  `json:"conversationKey"`
	ConversationID  string                  `json:"conversationId"`
	MessageID       string                  `json:"messageId"`
	Rev             int64                   `json:"rev"`
	Op              string                  `json:"op"` // "add" | "remove" | "clear"
	Emoji           string                  `json:"emoji,omitempty"`
	Actor           *ChatReactionEventActor `json:"actor,omitempty"`
	Reactions       store.MessageReactions  `json:"reactions"`
}
