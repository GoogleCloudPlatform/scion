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

package desktop

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newDrainTestManager() *BrokerDesktopManager {
	return NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-drain",
		TargetID:           "linux:broker-drain",
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        4,
		// An isolated provider: without one every allocation is refused
		// before the drain gate is reached (ErrIsolatedProviderRequired).
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (CaptureSource, error) {
			return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
}

// TestBrokerDesktopManager_DrainRefusesNewKeepsExisting covers both
// orderings of reserve vs drain: a desktop accepted before the drain keeps
// its allocation (idempotent retry included) and can be deleted, while a new
// desktop after the drain is refused without consuming a slot; clearing the
// drain admits again.
func TestBrokerDesktopManager_DrainRefusesNewKeepsExisting(t *testing.T) {
	m := newDrainTestManager()
	ctx := context.Background()
	assert.False(t, m.Draining())

	before, err := m.ReserveAndCreate(ctx, "proj", "d-before", "Before", 1, 1)
	require.NoError(t, err)

	m.SetDraining(true)
	assert.True(t, m.Draining())

	_, err = m.ReserveAndCreate(ctx, "proj", "d-after", "After", 1, 1)
	require.ErrorIs(t, err, ErrBrokerDraining)
	used, _, releases := m.CapacitySnapshot()
	assert.Equal(t, 1, used, "a refused reservation consumes no slot")
	assert.Equal(t, 0, releases)

	// Accepted work is honored: the retry returns the same allocation.
	again, err := m.ReserveAndCreate(ctx, "proj", "d-before", "Before", 1, 1)
	require.NoError(t, err)
	assert.Same(t, before, again)
	got, ok := m.GetByDesktopID("d-before")
	assert.True(t, ok)
	assert.Same(t, before, got)

	// Cleanup still works while draining, and releases once.
	released, err := m.DeleteAllocation(before.AllocationID)
	require.NoError(t, err)
	assert.True(t, released)
	released, err = m.DeleteAllocation(before.AllocationID)
	require.NoError(t, err)
	assert.False(t, released)
	used, _, _ = m.CapacitySnapshot()
	assert.Equal(t, 0, used)

	// Still draining: the freed slot admits nothing.
	_, err = m.ReserveAndCreate(ctx, "proj", "d-after", "After", 1, 1)
	require.ErrorIs(t, err, ErrBrokerDraining)

	m.SetDraining(false)
	_, err = m.ReserveAndCreate(ctx, "proj", "d-after", "After", 1, 1)
	require.NoError(t, err)
}

// TestBrokerDesktopManager_DrainBeforeFirstReserve: drain set before any
// reservation refuses the first one; closed still wins over draining.
func TestBrokerDesktopManager_DrainBeforeFirstReserve(t *testing.T) {
	m := newDrainTestManager()
	m.SetDraining(true)
	_, err := m.ReserveAndCreate(context.Background(), "proj", "d1", "D1", 1, 1)
	require.ErrorIs(t, err, ErrBrokerDraining)
	require.NoError(t, m.Close())
	_, err = m.ReserveAndCreate(context.Background(), "proj", "d1", "D1", 1, 1)
	require.ErrorIs(t, err, ErrBrokerDesktopManagerClosed)
}

func TestBrokerDesktopManager_PlacementIntentCoversPreRegistration(t *testing.T) {
	m := newDrainTestManager()
	const id = "desk-intent"
	assert.False(t, m.KnowsDesktop(id))

	withdrawA := m.BeginPlacementIntent(id)
	assert.True(t, m.KnowsDesktop(id), "an intent alone makes the desktop known")

	// A second attempt for the same desktop owns its own token: withdrawing
	// it leaves A's intent in place; withdrawing twice is harmless.
	withdrawB := m.BeginPlacementIntent(id)
	withdrawB()
	withdrawB()
	assert.True(t, m.KnowsDesktop(id), "B's withdrawal does not clear A's intent")

	// Handoff: the allocation registers while A's intent is still held,
	// then the intent is withdrawn; the desktop stays known throughout.
	alloc, err := m.ReserveAndCreate(context.Background(), "proj", id, "A", 1, 1)
	require.NoError(t, err)
	assert.True(t, m.KnowsDesktop(id))
	withdrawA()
	assert.True(t, m.KnowsDesktop(id), "known by its allocation after the intent is gone")

	// An aborted attempt withdraws its intent and leaves nothing behind.
	withdrawC := m.BeginPlacementIntent("desk-aborted")
	withdrawC()
	assert.False(t, m.KnowsDesktop("desk-aborted"))

	released, err := m.DeleteAllocation(alloc.AllocationID)
	require.NoError(t, err)
	assert.True(t, released)
	assert.False(t, m.KnowsDesktop(id))
}

// TestBrokerDesktopManager_PlacementIntentTokensOwnedConcurrently pins token
// ownership under concurrency: many attempts for one desktop each hold their
// own token, a withdrawal removes exactly its own token (twice is harmless),
// the desktop stays known while any token or the allocation remains, and
// nothing is left once every token is withdrawn.
func TestBrokerDesktopManager_PlacementIntentTokensOwnedConcurrently(t *testing.T) {
	m := newDrainTestManager()
	const id = "desk-tokens"
	const n = 32

	withdraws := make([]func(), n)
	var wg sync.WaitGroup
	for i := range withdraws {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			withdraws[i] = m.BeginPlacementIntent(id)
		}(i)
	}
	wg.Wait()
	assert.Equal(t, n, m.PlacementIntents(id))
	assert.True(t, m.KnowsDesktop(id))

	// Half withdraw concurrently, each twice: exactly their tokens go.
	for i := 0; i < n/2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			withdraws[i]()
			withdraws[i]()
		}(i)
	}
	wg.Wait()
	assert.Equal(t, n/2, m.PlacementIntents(id))
	assert.True(t, m.KnowsDesktop(id))

	// The allocation lands while tokens are held; withdrawing the rest
	// leaves the desktop known by its allocation alone.
	alloc, err := m.ReserveAndCreate(context.Background(), "proj", id, "A", 1, 1)
	require.NoError(t, err)
	for i := n / 2; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			withdraws[i]()
		}(i)
	}
	wg.Wait()
	assert.Zero(t, m.PlacementIntents(id))
	assert.True(t, m.KnowsDesktop(id), "known by its allocation")

	released, err := m.DeleteAllocation(alloc.AllocationID)
	require.NoError(t, err)
	assert.True(t, released)
	assert.False(t, m.KnowsDesktop(id))
}
