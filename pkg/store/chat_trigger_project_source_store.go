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

// ChatTriggerProjectSource records the project-level singleton switch deciding
// whether a project's group conversations and/or its members' direct
// conversations with project agents are enabled as chat trigger sources
// (ptone/scion#12066 Phase 3 Rev 4). A missing row means both flags are false.
type ChatTriggerProjectSource struct {
	ID            string    `json:"id"`
	ProjectID     string    `json:"projectId"`
	GroupEnabled  bool      `json:"group"`
	DirectEnabled bool      `json:"direct"`
	UpdatedBy     string    `json:"updatedBy,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt,omitempty"`
}

// ChatTriggerProjectSourceStore defines persistence operations for the
// project-level chat trigger source switch and chat trigger data cleanup
// (ptone/scion#12066 Phase 3 Rev 4).
type ChatTriggerProjectSourceStore interface {
	// GetChatTriggerProjectSource returns the project's chat trigger source
	// configuration, or ErrNotFound when no row exists (meaning both flags false).
	GetChatTriggerProjectSource(ctx context.Context, projectID string) (*ChatTriggerProjectSource, error)
	// UpsertChatTriggerProjectSource creates or replaces the project's chat
	// trigger source configuration.
	UpsertChatTriggerProjectSource(ctx context.Context, src *ChatTriggerProjectSource) error
	// DeleteChatTriggerProjectSource idempotently removes the project's chat
	// trigger source row (equivalent to both flags false).
	DeleteChatTriggerProjectSource(ctx context.Context, projectID string) error
	// DeleteChatTriggerDataForConversation idempotently deletes the
	// conversation's chat trigger_events (carrying facts snapshots) and their
	// trigger_fires in its own transaction (R4-1 [D4] + triggers-arch H2 ruling).
	DeleteChatTriggerDataForConversation(ctx context.Context, conversationID string) (events, fires int, err error)
	// DeleteChatTriggerDirectDataForProject idempotently deletes all
	// direct-conversation chat trigger_events (including soft-deleted
	// conversations) and their trigger_fires for projectID in a single
	// transaction, leaving group chat events/fires and the project source row
	// untouched. Returns any non-empty overflow payload_ref paths from deleted
	// events for post-commit object cleanup (ptone/scion#12066 Rev 4 Addendum A).
	DeleteChatTriggerDirectDataForProject(ctx context.Context, projectID string) (events, fires int, payloadRefs []string, err error)
	// DeleteChatTriggerDataForProject idempotently deletes the project's
	// chat_trigger_project_sources row and all chat trigger_events (both group
	// and direct) and their trigger_fires in a single transaction, returning any
	// non-empty overflow payload_ref paths for post-commit object cleanup.
	DeleteChatTriggerDataForProject(ctx context.Context, projectID string) (sources, events, fires int, payloadRefs []string, err error)
}
