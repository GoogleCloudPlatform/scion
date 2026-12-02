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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	tc "github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// TestLifecycleActivityChanged_TaskCompleted verifies end-to-end through the
// real Ent store that a task_completed status write on a running agent
// produces exactly one activity_changed outbox row with activity="completed",
// and that repeated or non-running writes produce none.
func TestLifecycleActivityChanged_TaskCompleted(t *testing.T) {
	ctx := context.Background()
	f, a := newS2Fixture(t)

	f.mint(a.ID, "R1")
	f.startWrite(a.ID)

	// Non-milestone activity updates produce no lifecycle events.
	f.status(ctx, a.ID, store.AgentStatusUpdate{
		Activity:     string(state.ActivityWorking),
		ReportSource: store.StatusReportSourceAgent,
		ReportRunID:  "R1",
	})
	f.status(ctx, a.ID, store.AgentStatusUpdate{
		Activity:     string(state.ActivityIdle),
		ReportSource: store.StatusReportSourceAgent,
		ReportRunID:  "R1",
	})
	f.status(ctx, a.ID, store.AgentStatusUpdate{
		Activity:     string(state.ActivityWorking),
		ReportSource: store.StatusReportSourceAgent,
		ReportRunID:  "R1",
	})
	require.Len(t, f.events(a.ID), 2, "only created and started before task_completed")

	// task_completed status write (mirrors ReportTaskCompleted -> UpdateAgentStatus).
	f.status(ctx, a.ID, store.AgentStatusUpdate{
		Activity:     string(state.ActivityCompleted),
		TaskSummary:  "finished task",
		ReportSource: store.StatusReportSourceAgent,
		ReportRunID:  "R1",
	})

	evs := f.events(a.ID)
	require.Len(t, evs, 3, "task_completed must append exactly one outbox row")
	ev := evs[2]
	assert.Equal(t, tc.TransitionActivityChanged, ev.Transition)
	assert.Equal(t, int64(3), ev.TransitionRevision)
	assert.Equal(t, string(state.ActivityCompleted), ev.Activity)
	assert.Equal(t, string(state.ActivityWorking), ev.PreviousActivity)
	assert.Equal(t, "R1", ev.LaunchID)
	assert.Equal(t, "1", ev.IncarnationID)
	assert.Nil(t, ev.Metadata)

	// Duplicate task_completed write while already completed produces zero new rows.
	f.status(ctx, a.ID, store.AgentStatusUpdate{
		Activity:     string(state.ActivityCompleted),
		TaskSummary:  "finished task again",
		ReportSource: store.StatusReportSourceAgent,
		ReportRunID:  "R1",
	})
	assert.Len(t, f.events(a.ID), 3, "unchanged completed activity must not emit again")

	// Non-running agent status write with ActivityCompleted produces no
	// activity_changed. Move back to working before stopping so the stopped
	// row's activity is not already "completed" (making the assertion depend
	// on the running-phase gate rather than BeforeActivity == AfterActivity).
	f.status(ctx, a.ID, store.AgentStatusUpdate{
		Activity:     string(state.ActivityWorking),
		ReportSource: store.StatusReportSourceAgent,
		ReportRunID:  "R1",
	})
	f.stopRecord(a.ID, "R1", string(state.PhaseStopped))
	require.Len(t, f.events(a.ID), 4)
	f.status(ctx, a.ID, store.AgentStatusUpdate{
		Activity:     string(state.ActivityCompleted),
		ReportSource: store.StatusReportSourceAgent,
		ReportRunID:  "R1",
	})
	assert.Len(t, f.events(a.ID), 4, "stopped agent must not emit activity_changed")
}

// TestLifecycleActivityChanged_DisabledObserverProducesNoOutbox verifies that
// when lifecycle events are disabled (no observer installed), a task_completed
// status write produces zero outbox rows.
func TestLifecycleActivityChanged_DisabledObserverProducesNoOutbox(t *testing.T) {
	ctx := context.Background()
	f, a := newS2Fixture(t)

	f.mint(a.ID, "R1")
	f.startWrite(a.ID)
	beforeCount := len(f.events(a.ID))
	require.Equal(t, 2, beforeCount)

	// Disable lifecycle observer.
	f.cs.SetAgentWriteObserver(nil)
	f.status(ctx, a.ID, store.AgentStatusUpdate{
		Activity:     string(state.ActivityCompleted),
		TaskSummary:  "done while disabled",
		ReportSource: store.StatusReportSourceAgent,
		ReportRunID:  "R1",
	})
	assert.Len(t, f.events(a.ID), beforeCount, "no outbox row when observer is disabled")
}
