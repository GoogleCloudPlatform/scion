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

package entadapter

import (
	"context"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agentavatar"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// AgentAvatarStore implements store.AgentAvatarStore using Ent ORM.
type AgentAvatarStore struct {
	client *ent.Client
}

// NewAgentAvatarStore creates a new Ent-backed AgentAvatarStore.
func NewAgentAvatarStore(client *ent.Client) *AgentAvatarStore {
	return &AgentAvatarStore{client: client}
}

var _ store.AgentAvatarStore = (*AgentAvatarStore)(nil)

func entAgentAvatarToStore(row *ent.AgentAvatar) *store.AgentAvatar {
	return &store.AgentAvatar{
		ID:             row.ID.String(),
		AgentID:        row.AgentID.String(),
		ProjectID:      row.ProjectID.String(),
		Family:         row.Family,
		Version:        row.Version,
		Body:           row.Body,
		Palette:        row.Palette,
		Source:         row.Source,
		SlotRank:       row.SlotRank,
		InlineManifest: row.InlineManifest,
		CreatedAt:      row.CreatedAt.UTC(),
		UpdatedAt:      row.UpdatedAt.UTC(),
	}
}

// ListAgentAvatarsByAgentIDs returns all stored avatar rows for agentIDs,
// ordered deterministically by (created_at ASC, id ASC).
func (s *AgentAvatarStore) ListAgentAvatarsByAgentIDs(ctx context.Context, agentIDs []string) ([]*store.AgentAvatar, error) {
	if len(agentIDs) == 0 {
		return nil, nil
	}
	uids := make([]uuid.UUID, 0, len(agentIDs))
	for _, id := range agentIDs {
		uid, err := parseUUID(id)
		if err != nil {
			continue
		}
		uids = append(uids, uid)
	}
	if len(uids) == 0 {
		return nil, nil
	}
	rows, err := s.client.AgentAvatar.Query().
		Where(agentavatar.AgentIDIn(uids...)).
		Order(
			agentavatar.ByCreatedAt(sql.OrderAsc()),
			agentavatar.ByID(sql.OrderAsc()),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	result := make([]*store.AgentAvatar, len(rows))
	for i, row := range rows {
		result[i] = entAgentAvatarToStore(row)
	}
	return result, nil
}

// ListAgentAvatarsByProject returns all stored avatar rows for projectID
// (optionally filtered to a single family when family != ""), ordered
// deterministically by (created_at ASC, id ASC).
func (s *AgentAvatarStore) ListAgentAvatarsByProject(ctx context.Context, projectID, family string) ([]*store.AgentAvatar, error) {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}
	q := s.client.AgentAvatar.Query().
		Where(agentavatar.ProjectIDEQ(projectUID))
	if family != "" {
		q = q.Where(agentavatar.FamilyEQ(family))
	}
	rows, err := q.
		Order(
			agentavatar.ByCreatedAt(sql.OrderAsc()),
			agentavatar.ByID(sql.OrderAsc()),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	result := make([]*store.AgentAvatar, len(rows))
	for i, row := range rows {
		result[i] = entAgentAvatarToStore(row)
	}
	return result, nil
}

// CreateAgentAvatar atomically inserts a new avatar assignment row.
// Returns store.ErrAlreadyExists when either UNIQUE(agent_id, family) or
// UNIQUE(project_id, family, body, palette, slot_rank) is violated.
func (s *AgentAvatarStore) CreateAgentAvatar(ctx context.Context, avatar *store.AgentAvatar) error {
	agentUID, err := parseUUID(avatar.AgentID)
	if err != nil {
		return err
	}
	projectUID, err := parseUUID(avatar.ProjectID)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	src := avatar.Source
	if src == "" {
		src = store.AgentAvatarSourceAuto
	}
	builder := s.client.AgentAvatar.Create().
		SetAgentID(agentUID).
		SetProjectID(projectUID).
		SetFamily(avatar.Family).
		SetVersion(avatar.Version).
		SetBody(avatar.Body).
		SetPalette(avatar.Palette).
		SetSource(src).
		SetSlotRank(avatar.SlotRank).
		SetInlineManifest(avatar.InlineManifest).
		SetCreatedAt(now).
		SetUpdatedAt(now)
	if avatar.ID != "" {
		uid, err := parseUUID(avatar.ID)
		if err != nil {
			return err
		}
		builder.SetID(uid)
	}
	row, err := builder.Save(ctx)
	if err != nil {
		if isUniqueViolation(err) {
			return store.ErrAlreadyExists
		}
		return mapError(err)
	}
	avatar.ID = row.ID.String()
	avatar.Source = row.Source
	avatar.CreatedAt = row.CreatedAt.UTC()
	avatar.UpdatedAt = row.UpdatedAt.UTC()
	return nil
}

// UpsertAgentAvatar inserts or updates the (agent_id, family) assignment row.
// Returns store.ErrAlreadyExists if the target (project_id, family, body,
// palette, slot_rank) is already held by another agent.
func (s *AgentAvatarStore) UpsertAgentAvatar(ctx context.Context, avatar *store.AgentAvatar) error {
	agentUID, err := parseUUID(avatar.AgentID)
	if err != nil {
		return err
	}
	projectUID, err := parseUUID(avatar.ProjectID)
	if err != nil {
		return err
	}
	existing, err := s.client.AgentAvatar.Query().
		Where(
			agentavatar.AgentIDEQ(agentUID),
			agentavatar.FamilyEQ(avatar.Family),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return s.CreateAgentAvatar(ctx, avatar)
		}
		return mapError(err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	src := avatar.Source
	if src == "" {
		src = existing.Source
	}
	row, err := s.client.AgentAvatar.UpdateOneID(existing.ID).
		SetProjectID(projectUID).
		SetVersion(avatar.Version).
		SetBody(avatar.Body).
		SetPalette(avatar.Palette).
		SetSource(src).
		SetSlotRank(avatar.SlotRank).
		SetInlineManifest(avatar.InlineManifest).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		if isUniqueViolation(err) {
			return store.ErrAlreadyExists
		}
		return mapError(err)
	}
	avatar.ID = row.ID.String()
	avatar.Source = row.Source
	avatar.CreatedAt = row.CreatedAt.UTC()
	avatar.UpdatedAt = row.UpdatedAt.UTC()
	return nil
}

// DeleteAgentAvatars removes all stored avatar rows for agentID.
func (s *AgentAvatarStore) DeleteAgentAvatars(ctx context.Context, agentID string) error {
	agentUID, err := parseUUID(agentID)
	if err != nil {
		return err
	}
	if _, err := s.client.AgentAvatar.Delete().
		Where(agentavatar.AgentIDEQ(agentUID)).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}
