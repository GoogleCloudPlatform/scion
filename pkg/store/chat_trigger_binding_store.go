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

package store

import (
	"context"
	"time"
)

// ChatTriggerBinding records an opt-in binding of a group/topic conversation
// as a `chat` trigger source for its project (ptone/scion#10048, R4-1 §3.4).
type ChatTriggerBinding struct {
	ID             string    `json:"id"`
	ProjectID      string    `json:"projectId"`
	ConversationID string    `json:"conversationId"`
	BoundBy        string    `json:"boundBy"`
	CreatedAt      time.Time `json:"createdAt"`
}

// ChatTriggerDirectOptIn records a project-wide opt-in allowing native direct
// (user <-> agent) conversations for agents in ProjectID to emit chat trigger
// events when hub.chat_triggers_direct is enabled (ptone/scion#12066).
type ChatTriggerDirectOptIn struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"projectId"`
	EnabledBy string    `json:"enabledBy"`
	CreatedAt time.Time `json:"createdAt"`
}

// ChatTriggerBindingStore defines persistence operations for conversation
// trigger bindings and project-wide direct-conversation opt-ins
// (ptone/scion#10048, ptone/scion#12066).
type ChatTriggerBindingStore interface {
	CreateChatTriggerBinding(ctx context.Context, b *ChatTriggerBinding) error
	GetChatTriggerBinding(ctx context.Context, projectID, idOrConversationID string) (*ChatTriggerBinding, error)
	GetChatTriggerBindingByConversation(ctx context.Context, conversationID string) (*ChatTriggerBinding, error)
	ListChatTriggerBindings(ctx context.Context, projectID string) ([]ChatTriggerBinding, error)
	DeleteChatTriggerBinding(ctx context.Context, projectID, idOrConversationID string) error
	// DeleteChatTriggerDataForConversation idempotently deletes the conversation's
	// chat_trigger_bindings, chat trigger_events (and facts snapshots), and their
	// trigger_fires in its own transaction (R4-1 [D4] + triggers-arch H2 ruling).
	DeleteChatTriggerDataForConversation(ctx context.Context, conversationID string) (bindings, events, fires int, err error)
	// ListOrphanChatTriggerBindingConversationIDs returns distinct conversation IDs
	// that still have a chat_trigger_bindings row whose conversation is missing or
	// soft-deleted, for retention-sweep reconciliation (triggers-arch H2 ruling).
	ListOrphanChatTriggerBindingConversationIDs(ctx context.Context) ([]string, error)

	// CreateChatTriggerDirectOptIn records a project-wide direct-conversation
	// opt-in. Returns ErrAlreadyExists when ProjectID is already opted in.
	CreateChatTriggerDirectOptIn(ctx context.Context, optIn *ChatTriggerDirectOptIn) error
	// GetChatTriggerDirectOptIn returns the active direct-conversation opt-in
	// for ProjectID, or ErrNotFound when the project is not opted in.
	GetChatTriggerDirectOptIn(ctx context.Context, projectID string) (*ChatTriggerDirectOptIn, error)
	// DeleteChatTriggerDirectDataForProject idempotently deletes the project's
	// chat_trigger_direct_opt_ins row and all direct-conversation chat
	// trigger_events (including soft-deleted conversations) and their
	// trigger_fires in a single transaction, leaving bound group conversations'
	// bindings, events, and fires untouched. Returns any non-empty overflow
	// payload_ref paths from deleted events for post-commit object cleanup.
	DeleteChatTriggerDirectDataForProject(ctx context.Context, projectID string) (optIns, events, fires int, payloadRefs []string, err error)
	// ListOrphanChatTriggerDirectOptInProjectIDs returns distinct project IDs
	// that still have a chat_trigger_direct_opt_ins row whose project no longer
	// exists, for retention-sweep reconciliation.
	ListOrphanChatTriggerDirectOptInProjectIDs(ctx context.Context) ([]string, error)
}

// ChatTriggerBindingStoreProvider is an optional capability accessor for store
// wrappers (for example partial test doubles that embed a nil store.Store) to
// explicitly declare whether a backing ChatTriggerBindingStore is available.
// Trigger maintenance prefers this accessor over a direct type assertion so a
// missing capability is observed as an explicit skip rather than a nil panic.
type ChatTriggerBindingStoreProvider interface {
	ChatTriggerBindingStore() ChatTriggerBindingStore
}
