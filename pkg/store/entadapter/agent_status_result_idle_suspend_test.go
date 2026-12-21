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
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestUpdateAgentStatus_ResultCapturesPriorActivityAndAutoSuspendClaim(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	seedRunningAgent := func(t *testing.T, slug, activity string) *store.Agent {
		t.Helper()
		now := time.Now().UTC()
		actSince := now.Add(-30 * time.Minute)
		a := &store.Agent{
			ID:            uuid.NewString(),
			Slug:          slug,
			Name:          slug,
			Template:      "claude",
			ProjectID:     projectID,
			Phase:         string(state.PhaseRunning),
			Activity:      activity,
			RunID:         "run-" + slug,
			RunIntent:     store.RunIntentRunning,
			ActivitySince: &actSince,
			LastSeen:      now,
		}
		require.NoError(t, s.CreateAgent(ctx, a))
		// Pin activity_since and last_seen directly via ent so ClaimIdleSuspend
		// sees an eligible idle window.
		uid, err := uuid.Parse(a.ID)
		require.NoError(t, err)
		require.NoError(t, s.client.Agent.UpdateOneID(uid).
			SetActivity(activity).
			SetActivitySince(actSince).
			SetLastSeen(now).
			SetRunID(a.RunID).
			SetRunIntent(string(store.RunIntentRunning)).
			Exec(ctx))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		return got
	}

	t.Run("idle suspend claim preserved on agent report even when ActivityIdle is cleared", func(t *testing.T) {
		a := seedRunningAgent(t, "idle-claim-cleared", string(state.ActivityIdle))
		_, _, _, err := s.ClaimIdleSuspend(ctx, a.ID, store.IdleSuspendCondition{
			RunID:            a.RunID,
			Activity:         string(state.ActivityIdle),
			ActivitySince:    *a.ActivitySince,
			IdleSuspendAfter: 15 * time.Minute,
			HeartbeatRecency: 5 * time.Minute,
			ClaimTTL:         2 * time.Minute,
		})
		require.NoError(t, err)

		var res store.AgentStatusResult
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:        string(state.PhaseStopped),
			ReportSource: store.StatusReportSourceAgent,
			ReportRunID:  a.RunID,
			Result:       &res,
		}))

		assert.Equal(t, string(state.PhaseRunning), res.PriorPhase)
		assert.Equal(t, string(state.ActivityIdle), res.PriorActivity)
		assert.Equal(t, string(state.PhaseStopped), res.WrittenPhase)
		assert.True(t, res.IdleSuspendClaimActive)
		assert.Equal(t, state.SuspendReasonIdle, res.AutoSuspendClaimReason)

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase)
		assert.Empty(t, got.Activity, "UpdateAgentStatus clears idle activity on PhaseStopped")
	})

	t.Run("stalled suspend claim reports SuspendReasonStalled", func(t *testing.T) {
		a := seedRunningAgent(t, "stalled-claim", string(state.ActivityStalled))
		_, _, _, err := s.ClaimStalledSuspend(ctx, a.ID, store.StalledSuspendCondition{
			RunID:    a.RunID,
			ClaimTTL: 2 * time.Minute,
		})
		require.NoError(t, err)

		var res store.AgentStatusResult
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:        string(state.PhaseStopped),
			ReportSource: store.StatusReportSourceRuntime,
			ReportRunID:  a.RunID,
			Result:       &res,
		}))

		assert.Equal(t, string(state.ActivityStalled), res.PriorActivity)
		assert.True(t, res.IdleSuspendClaimActive)
		assert.Equal(t, state.SuspendReasonStalled, res.AutoSuspendClaimReason)
	})

	t.Run("hub-authored stop clears idle claim and reports IdleSuspendClaimActive false", func(t *testing.T) {
		a := seedRunningAgent(t, "hub-stop-clears-claim", string(state.ActivityCompleted))
		_, _, _, err := s.ClaimIdleSuspend(ctx, a.ID, store.IdleSuspendCondition{
			RunID:            a.RunID,
			Activity:         string(state.ActivityCompleted),
			ActivitySince:    *a.ActivitySince,
			IdleSuspendAfter: 15 * time.Minute,
			HeartbeatRecency: 5 * time.Minute,
			ClaimTTL:         2 * time.Minute,
		})
		require.NoError(t, err)

		var res store.AgentStatusResult
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:  string(state.PhaseStopped),
			Result: &res,
		}))

		assert.Equal(t, string(state.ActivityCompleted), res.PriorActivity)
		assert.False(t, res.IdleSuspendClaimActive)
		assert.Empty(t, res.AutoSuspendClaimReason)
	})
}
