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

package runtimebroker

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOwnershipStore_SeedAndRemoveAdopted(t *testing.T) {
	store := NewOwnershipStore(t.TempDir(), "flat-broker-1")

	// Seed an adopted suspended agent.
	require.NoError(t, store.SeedAdopted("proj-1", "agent-1", "worker-1"))

	rec, ok, err := store.Get("proj-1", "agent-1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, OwnershipStateActive, rec.State)
	assert.Empty(t, rec.Runs)
	assert.Equal(t, "worker-1", rec.AgentSlug)

	holder, err := store.SlugHolder("proj-1", "worker-1")
	require.NoError(t, err)
	assert.Equal(t, "agent-1", holder)

	// Seeding again is idempotent (crash-resume).
	require.NoError(t, store.SeedAdopted("proj-1", "agent-1", "worker-1"))

	// Slug conflict with another agent ID is refused.
	err = store.SeedAdopted("proj-1", "agent-2", "worker-1")
	assert.ErrorIs(t, err, ErrOwnershipSlugHeld)

	// RemoveAdopted removes the record and releases the slug when no runs exist.
	require.NoError(t, store.RemoveAdopted("proj-1", "agent-1"))
	_, ok, err = store.Get("proj-1", "agent-1")
	require.NoError(t, err)
	assert.False(t, ok)
	holder, err = store.SlugHolder("proj-1", "worker-1")
	require.NoError(t, err)
	assert.Empty(t, holder)

	// Second RemoveAdopted is idempotent.
	require.NoError(t, store.RemoveAdopted("proj-1", "agent-1"))
}

func TestOwnershipStore_SeedAdopted_ResumeCompatibleAndBlocksRollbackAfterRun(t *testing.T) {
	store := NewOwnershipStore(t.TempDir(), "flat-broker-1")
	srv := &Server{ownership: store}

	// Without SeedAdopted, opStart (create=false) fails with ErrOwnershipNotRecorded.
	_, err := srv.beginOwnedRunInfo("proj-1", "agent-1", "worker-1", "run-1", false)
	assert.ErrorIs(t, err, ErrOwnershipNotRecorded)

	// After SeedAdopted, opStart (create=false) succeeds cleanly!
	require.NoError(t, store.SeedAdopted("proj-1", "agent-1", "worker-1"))
	began, err := srv.beginOwnedRunInfo("proj-1", "agent-1", "worker-1", "run-1", false)
	require.NoError(t, err)
	assert.False(t, began.created)

	// Once a run is recorded, RemoveAdopted must refuse with ErrOwnershipHasRuns.
	err = store.RemoveAdopted("proj-1", "agent-1")
	assert.ErrorIs(t, err, ErrOwnershipHasRuns)
}
