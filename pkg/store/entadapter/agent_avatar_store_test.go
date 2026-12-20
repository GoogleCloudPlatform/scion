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

package entadapter

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestAgentAvatarStore_CRUDAndUniqueness(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewAgentAvatarStore(client)

	projectID := uuid.NewString()
	agentA := uuid.NewString()
	agentB := uuid.NewString()

	// Create first assignment at slot_rank=0.
	rowA := &store.AgentAvatar{
		AgentID:   agentA,
		ProjectID: projectID,
		Family:    "pocket-bots",
		Version:   "1",
		Body:      "pip",
		Palette:   "jade",
		Source:    store.AgentAvatarSourceAuto,
		SlotRank:  0,
	}
	require.NoError(t, s.CreateAgentAvatar(ctx, rowA))
	assert.NotEmpty(t, rowA.ID)

	// Duplicate (project_id, family, body, palette, slot_rank=0) by another agent fails with ErrAlreadyExists.
	dupCombo := &store.AgentAvatar{
		AgentID:   agentB,
		ProjectID: projectID,
		Family:    "pocket-bots",
		Version:   "1",
		Body:      "pip",
		Palette:   "jade",
		Source:    store.AgentAvatarSourceAuto,
		SlotRank:  0,
	}
	assert.ErrorIs(t, s.CreateAgentAvatar(ctx, dupCombo), store.ErrAlreadyExists)

	// Duplicate (agent_id, family) fails with ErrAlreadyExists even with a different combo.
	dupAgentFamily := &store.AgentAvatar{
		AgentID:   agentA,
		ProjectID: projectID,
		Family:    "pocket-bots",
		Version:   "1",
		Body:      "mox",
		Palette:   "sky",
		Source:    store.AgentAvatarSourceAuto,
		SlotRank:  0,
	}
	assert.ErrorIs(t, s.CreateAgentAvatar(ctx, dupAgentFamily), store.ErrAlreadyExists)

	// Same combo at slot_rank=1 succeeds (exhaustion / explicit reuse).
	dupComboRank1 := &store.AgentAvatar{
		AgentID:   agentB,
		ProjectID: projectID,
		Family:    "pocket-bots",
		Version:   "1",
		Body:      "pip",
		Palette:   "jade",
		Source:    store.AgentAvatarSourceExplicit,
		SlotRank:  1,
	}
	require.NoError(t, s.CreateAgentAvatar(ctx, dupComboRank1))

	// Same agent can hold a second family row simultaneously.
	rowAOtherFam := &store.AgentAvatar{
		AgentID:   agentA,
		ProjectID: projectID,
		Family:    "field-notes",
		Version:   "1",
		Body:      "fern",
		Palette:   "moss",
		Source:    store.AgentAvatarSourceAuto,
		SlotRank:  0,
	}
	require.NoError(t, s.CreateAgentAvatar(ctx, rowAOtherFam))

	// ListAgentAvatarsByAgentIDs returns all rows for requested agents.
	byAgents, err := s.ListAgentAvatarsByAgentIDs(ctx, []string{agentA, agentB})
	require.NoError(t, err)
	assert.Len(t, byAgents, 3)

	// ListAgentAvatarsByProject filters by family when non-empty.
	pbRows, err := s.ListAgentAvatarsByProject(ctx, projectID, "pocket-bots")
	require.NoError(t, err)
	assert.Len(t, pbRows, 2)

	allRows, err := s.ListAgentAvatarsByProject(ctx, projectID, "")
	require.NoError(t, err)
	assert.Len(t, allRows, 3)

	// UpsertAgentAvatar updates agentA's pocket-bots row in place.
	updatedA := &store.AgentAvatar{
		AgentID:   agentA,
		ProjectID: projectID,
		Family:    "pocket-bots",
		Version:   "1",
		Body:      "rover",
		Palette:   "copper",
		Source:    store.AgentAvatarSourceExplicit,
		SlotRank:  0,
	}
	require.NoError(t, s.UpsertAgentAvatar(ctx, updatedA))
	assert.Equal(t, rowA.ID, updatedA.ID)

	// DeleteAgentAvatars removes all rows for agentA only.
	require.NoError(t, s.DeleteAgentAvatars(ctx, agentA))
	remaining, err := s.ListAgentAvatarsByAgentIDs(ctx, []string{agentA, agentB})
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	assert.Equal(t, agentB, remaining[0].AgentID)
}
