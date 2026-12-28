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
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newSettledTestManager builds a manager whose source fails to start for
// every desktop ID prefixed "fail-" and starts a synthetic source otherwise.
func newSettledTestManager() *BrokerDesktopManager {
	return NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-settled",
		TargetID:           "linux:broker-settled",
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        4,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (CaptureSource, error) {
			if strings.HasPrefix(desktopID, "fail-") {
				return nil, errors.New("injected source start failure")
			}
			return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
}

// TestBrokerDesktopManager_SettledAbsenceIsPositiveKnowledgeOnly pins the
// absence contract the budget ledger relies on: a manager confirms a desktop
// absent only when it settled that desktop itself in its current run (its
// source failed to start, or its allocation was torn down) and holds nothing
// for it now. A desktop it never handled is unknown, not absent: a fresh
// manager after a restart confirms nothing, and neither does an intent that
// was merely withdrawn.
func TestBrokerDesktopManager_SettledAbsenceIsPositiveKnowledgeOnly(t *testing.T) {
	ctx := context.Background()
	m := newSettledTestManager()

	assert.False(t, m.DesktopSettledAbsent("never-seen"), "a desktop this manager never handled is unknown, not absent")

	// An intent, held or withdrawn, settles nothing.
	withdraw := m.BeginPlacementIntent("desk-a")
	assert.True(t, m.KnowsDesktop("desk-a"))
	assert.False(t, m.DesktopSettledAbsent("desk-a"), "a held intent is not an absence")
	withdraw()
	assert.False(t, m.KnowsDesktop("desk-a"))
	assert.False(t, m.DesktopSettledAbsent("desk-a"), "a withdrawn intent leaves the desktop unknown, not absent")

	// A reservation whose source failed to start is settled: the slot was
	// handed back and no allocation exists.
	_, err := m.ReserveAndCreate(ctx, "proj", "fail-1", "F", 1, 1)
	require.Error(t, err)
	used, _, _ := m.CapacitySnapshot()
	assert.Zero(t, used)
	assert.True(t, m.DesktopSettledAbsent("fail-1"), "a failed source start settles the desktop as absent")

	// A live allocation is present, not absent; tearing it down settles it.
	alloc, err := m.ReserveAndCreate(ctx, "proj", "desk-a", "A", 1, 1)
	require.NoError(t, err)
	assert.False(t, m.DesktopSettledAbsent("desk-a"))
	released, err := m.DeleteAllocation(alloc.AllocationID)
	require.NoError(t, err)
	require.True(t, released)
	assert.False(t, m.KnowsDesktop("desk-a"))
	assert.True(t, m.DesktopSettledAbsent("desk-a"), "a torn-down allocation settles the desktop as absent")

	// A later allocation for the same desktop clears the settlement.
	alloc2, err := m.ReserveAndCreate(ctx, "proj", "desk-a", "A", 2, 2)
	require.NoError(t, err)
	assert.NotEqual(t, alloc.AllocationID, alloc2.AllocationID)
	assert.False(t, m.DesktopSettledAbsent("desk-a"), "a new allocation is present again")

	// A restarted manager (new incarnation, empty memory) knows nothing
	// about any of them: none is absent.
	fresh := newSettledTestManager()
	for _, id := range []string{"fail-1", "desk-a", "never-seen"} {
		assert.False(t, fresh.KnowsDesktop(id))
		assert.False(t, fresh.DesktopSettledAbsent(id), "an empty restarted manager confirms no absence (%s)", id)
	}
}

// TestBrokerDesktopManager_SettledSetIsBounded pins the bound on the settled
// set: beyond maxSettledDesktops the oldest settlement is forgotten, which
// only turns a confirmed absence back into "not known".
func TestBrokerDesktopManager_SettledSetIsBounded(t *testing.T) {
	ctx := context.Background()
	m := newSettledTestManager()
	first := "fail-0"
	for i := 0; i <= maxSettledDesktops; i++ {
		_, err := m.ReserveAndCreate(ctx, "proj", fmt.Sprintf("fail-%d", i), "F", 1, 1)
		require.Error(t, err)
	}
	assert.False(t, m.DesktopSettledAbsent(first), "the oldest settlement is forgotten")
	assert.True(t, m.DesktopSettledAbsent("fail-1"))
	assert.True(t, m.DesktopSettledAbsent(fmt.Sprintf("fail-%d", maxSettledDesktops)))
	assert.Len(t, m.settled, maxSettledDesktops)
	assert.Len(t, m.settledOrder, maxSettledDesktops)
}
