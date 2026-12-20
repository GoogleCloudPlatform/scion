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

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// Agent avatar assignment source constants.
const (
	// AgentAvatarSourceAuto marks an assignment created automatically for a
	// single named family.
	AgentAvatarSourceAuto = "auto"
	// AgentAvatarSourceMix marks an assignment created automatically while the
	// Hub was in "mix" mode.
	AgentAvatarSourceMix = "mix"
	// AgentAvatarSourceExplicit marks an assignment explicitly requested via
	// agent create/edit.
	AgentAvatarSourceExplicit = "explicit"
	// AgentAvatarSourceTemplate marks an assignment resolved from a template's
	// bundled portrait or pinned pack entry.
	AgentAvatarSourceTemplate = "template"
)

// AgentAvatar is a persisted avatar assignment for an agent in one family.
// An agent can hold one row per family so switching families preserves prior
// choices for switching back, and turning avatars off retains all rows.
type AgentAvatar struct {
	ID             string    `json:"id"`
	AgentID        string    `json:"agentId"`
	ProjectID      string    `json:"projectId"`
	Family         string    `json:"family"`
	Version        string    `json:"version"`
	Body           string    `json:"body"`
	Palette        string    `json:"palette"`
	Source         string    `json:"source"`
	SlotRank       int       `json:"slotRank"`
	InlineManifest string    `json:"inlineManifest,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// ResolvedAgentAvatar is the canonical wire representation of an agent's active
// avatar assignment returned on agent detail, list, compact graph, and chat
// member payloads when Hub agent avatars are enabled and the referenced pack is
// available. Manifest is populated only for template-bundled inline portraits
// that are scoped to the agent rather than installed in the global catalog.
type ResolvedAgentAvatar struct {
	Family   string                  `json:"family"`
	Version  string                  `json:"version"`
	Body     string                  `json:"body"`
	Palette  string                  `json:"palette"`
	Manifest *api.AvatarPackManifest `json:"manifest,omitempty"`
}

// AgentAvatarStore defines persistence operations for stable per-agent avatar
// assignments.
type AgentAvatarStore interface {
	// ListAgentAvatarsByAgentIDs returns all stored avatar rows for the given
	// agent IDs, ordered by (created_at ASC, id ASC).
	ListAgentAvatarsByAgentIDs(ctx context.Context, agentIDs []string) ([]*AgentAvatar, error)

	// ListAgentAvatarsByProject returns all stored avatar rows for projectID
	// (optionally filtered to a single family when family != ""), ordered by
	// (created_at ASC, id ASC).
	ListAgentAvatarsByProject(ctx context.Context, projectID, family string) ([]*AgentAvatar, error)

	// CreateAgentAvatar atomically inserts a new avatar assignment row.
	// Returns ErrAlreadyExists when either UNIQUE(agent_id, family) or
	// UNIQUE(project_id, family, body, palette, slot_rank) is violated.
	CreateAgentAvatar(ctx context.Context, avatar *AgentAvatar) error

	// UpsertAgentAvatar atomically inserts or replaces the (agent_id, family)
	// row with the given (version, body, palette, source, slot_rank).
	// Returns ErrAlreadyExists if the target (project_id, family, body,
	// palette, slot_rank) is already held by another agent.
	UpsertAgentAvatar(ctx context.Context, avatar *AgentAvatar) error

	// DeleteAgentAvatars removes all stored avatar rows for agentID. Used on
	// hard delete/purge.
	DeleteAgentAvatars(ctx context.Context, agentID string) error
}
