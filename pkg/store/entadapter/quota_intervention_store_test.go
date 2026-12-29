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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestQuotaInterventionStore_UpsertCoalesceUpgradeLeaseAndSweep(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	agentID := uuid.NewString()
	runID := "run-iv-1"
	winStart := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)

	refSuspend := store.QuotaInterventionRuleRef{
		LimitDefID:     uuid.NewString(),
		LimitName:      store.LimitLLMUnitsPerProjectWeek,
		ScopeKind:      store.UsageScopeKindProject,
		ScopeID:        "proj-atlas",
		WindowStartUTC: winStart,
		Action:         store.TokenActionSuspendAndPause,
		CrossingID:     "cross-1",
	}

	// 1. Initial upsert creates pending row with revision=1 and NeedsNotice=true.
	r1, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID:    agentID,
		RunID:      runID,
		Generation: 1,
		Action:     store.TokenActionSuspendAndPause,
		DueAt:      t0.Add(30 * time.Second),
		Now:        t0,
		RuleRefs:   []store.QuotaInterventionRuleRef{refSuspend},
	})
	require.NoError(t, err)
	require.True(t, r1.Created)
	require.True(t, r1.NeedsNotice)
	require.False(t, r1.Upgraded)
	require.Equal(t, int64(1), r1.Intervention.Revision)
	require.Equal(t, store.QuotaInterventionStatusPending, r1.Intervention.Status)
	require.Len(t, r1.Intervention.RuleRefs, 1)

	// Mark noticed at revision 1; due_at advances to max(existing, sentAt+30s).
	noticed, err := cs.MarkQuotaInterventionNoticed(ctx, r1.Intervention.ID, 1, store.TokenActionSuspendAndPause, t0.Add(1*time.Second), t0.Add(31*time.Second))
	require.NoError(t, err)
	require.Equal(t, store.TokenActionSuspendAndPause, noticed.NoticedAction)
	require.NotNil(t, noticed.NoticeSentAt)
	require.Equal(t, t0.Add(31*time.Second), noticed.DueAt)
	require.Equal(t, int64(2), noticed.Revision)

	// Stale revision fails with ErrVersionConflict.
	_, err = cs.MarkQuotaInterventionNoticed(ctx, r1.Intervention.ID, 1, store.TokenActionSuspendAndPause, t0.Add(2*time.Second), t0.Add(32*time.Second))
	require.ErrorIs(t, err, store.ErrVersionConflict)

	// 2. Simultaneous second suspend_and_pause crossing merges rule_refs without resetting notice or due_at.
	refSuspend2 := store.QuotaInterventionRuleRef{
		LimitDefID:     uuid.NewString(),
		LimitName:      store.LimitLLMUnitsPerUserWeek,
		ScopeKind:      store.UsageScopeKindUser,
		ScopeID:        "user-sam",
		WindowStartUTC: winStart,
		Action:         store.TokenActionSuspendAndPause,
		CrossingID:     "cross-2",
	}
	r2, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID:    agentID,
		RunID:      runID,
		Generation: 1,
		Action:     store.TokenActionSuspendAndPause,
		DueAt:      t0.Add(40 * time.Second),
		Now:        t0.Add(10 * time.Second),
		RuleRefs:   []store.QuotaInterventionRuleRef{refSuspend, refSuspend2},
	})
	require.NoError(t, err)
	require.False(t, r2.Created)
	require.False(t, r2.Upgraded)
	require.False(t, r2.NeedsNotice, "already noticed for suspend_and_pause")
	require.Len(t, r2.Intervention.RuleRefs, 2, "duplicate ref deduplicated, new ref merged")
	require.Equal(t, t0.Add(31*time.Second), r2.Intervention.DueAt, "due_at preserved for same-strength crossing")

	// 3. Stronger action (stop_and_pause) upgrades action, clears notice, resets due_at to at least now+grace.
	refStop := store.QuotaInterventionRuleRef{
		LimitDefID:     uuid.NewString(),
		LimitName:      store.LimitLLMUnitsPerGroupWeek,
		ScopeKind:      store.UsageScopeKindGroup,
		ScopeID:        "grp-research",
		WindowStartUTC: winStart,
		Action:         store.TokenActionStopAndPause,
		CrossingID:     "cross-3",
	}
	t15 := t0.Add(15 * time.Second)
	r3, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID:    agentID,
		RunID:      runID,
		Generation: 1,
		Action:     store.TokenActionStopAndPause,
		DueAt:      t15.Add(30 * time.Second),
		Now:        t15,
		RuleRefs:   []store.QuotaInterventionRuleRef{refStop},
	})
	require.NoError(t, err)
	require.True(t, r3.Upgraded)
	require.True(t, r3.NeedsNotice)
	require.Equal(t, store.TokenActionStopAndPause, r3.Intervention.Action)
	require.Empty(t, r3.Intervention.NoticedAction)
	require.Nil(t, r3.Intervention.NoticeSentAt)
	require.Equal(t, t15.Add(30*time.Second), r3.Intervention.DueAt)
	require.Len(t, r3.Intervention.RuleRefs, 3)

	// 4. Not claimable before due_at.
	claimedEarly, err := cs.ClaimDueQuotaInterventions(ctx, t15.Add(29*time.Second), "replica-a", 60*time.Second, 10)
	require.NoError(t, err)
	require.Empty(t, claimedEarly)

	// Claimable at due_at by replica-a; replica-b gets nothing while leased.
	tDue := t15.Add(30 * time.Second)
	claimedA, err := cs.ClaimDueQuotaInterventions(ctx, tDue, "replica-a", 60*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, claimedA, 1)
	require.Equal(t, "replica-a", claimedA[0].LeaseOwner)
	require.Equal(t, 1, claimedA[0].AttemptCount)

	claimedB, err := cs.ClaimDueQuotaInterventions(ctx, tDue.Add(10*time.Second), "replica-b", 60*time.Second, 10)
	require.NoError(t, err)
	require.Empty(t, claimedB)

	// 5. After lease expiry, replica-b steals the lease; stale replica-a finalize fails with ErrVersionConflict.
	tExpired := tDue.Add(61 * time.Second)
	claimedB2, err := cs.ClaimDueQuotaInterventions(ctx, tExpired, "replica-b", 60*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, claimedB2, 1)
	require.Equal(t, "replica-b", claimedB2[0].LeaseOwner)
	require.Equal(t, 2, claimedB2[0].AttemptCount)

	_, err = cs.FinalizeQuotaIntervention(ctx, claimedA[0].ID, "replica-a", claimedA[0].Revision, store.QuotaInterventionStatusSucceeded, "stale", "", tExpired)
	require.ErrorIs(t, err, store.ErrVersionConflict)

	// Replica-b reschedules on transient failure, then claims again and finalizes as succeeded.
	resched, err := cs.RescheduleQuotaIntervention(ctx, claimedB2[0].ID, "replica-b", claimedB2[0].Revision, tExpired.Add(5*time.Second), "broker timeout", tExpired)
	require.NoError(t, err)
	require.Equal(t, "broker timeout", resched.LastError)
	require.Empty(t, resched.LeaseOwner)

	claimedB3, err := cs.ClaimDueQuotaInterventions(ctx, tExpired.Add(5*time.Second), "replica-b", 60*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, claimedB3, 1)

	doneRow, err := cs.FinalizeQuotaIntervention(ctx, claimedB3[0].ID, "replica-b", claimedB3[0].Revision, store.QuotaInterventionStatusSucceeded, "stopped", "", tExpired.Add(6*time.Second))
	require.NoError(t, err)
	require.Equal(t, store.QuotaInterventionStatusSucceeded, doneRow.Status)
	require.NotNil(t, doneRow.TerminalAt)

	// 6. Terminal succeeded suppresses duplicates for that (agent_id, run_id, generation).
	rDup, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID:    agentID,
		RunID:      runID,
		Generation: 1,
		Action:     store.TokenActionStopAndPause,
		DueAt:      tExpired.Add(60 * time.Second),
		Now:        tExpired.Add(30 * time.Second),
		RuleRefs:   []store.QuotaInterventionRuleRef{refStop},
	})
	require.NoError(t, err)
	require.True(t, rDup.Suppressed)

	// 7. Cancelled row reopens on later qualifying crossing with fresh notice/grace.
	runCancelled := "run-iv-cancelled"
	cUp, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID:    agentID,
		RunID:      runCancelled,
		Generation: 1,
		Action:     store.TokenActionSuspendAndPause,
		DueAt:      t0,
		Now:        t0,
		RuleRefs:   []store.QuotaInterventionRuleRef{refSuspend},
	})
	require.NoError(t, err)
	cClaim, err := cs.ClaimDueQuotaInterventions(ctx, t0, "replica-a", 30*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, cClaim, 1)
	_, err = cs.FinalizeQuotaIntervention(ctx, cUp.Intervention.ID, "replica-a", cClaim[0].Revision, store.QuotaInterventionStatusCancelled, "override_applied", "", t0.Add(1*time.Second))
	require.NoError(t, err)

	reopened, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID:    agentID,
		RunID:      runCancelled,
		Generation: 1,
		Action:     store.TokenActionSuspendAndPause,
		DueAt:      t0.Add(90 * time.Second),
		Now:        t0.Add(60 * time.Second),
		RuleRefs:   []store.QuotaInterventionRuleRef{refSuspend2},
	})
	require.NoError(t, err)
	require.True(t, reopened.Reopened)
	require.True(t, reopened.NeedsNotice)
	require.Equal(t, store.QuotaInterventionStatusPending, reopened.Intervention.Status)
	require.Nil(t, reopened.Intervention.TerminalAt)

	// 8. Skipped suspend_and_pause suppresses repeat suspend_and_pause, but allows explicit stop_and_pause to reopen.
	runSkipped := "run-iv-skipped"
	sUp, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID:    agentID,
		RunID:      runSkipped,
		Generation: 1,
		Action:     store.TokenActionSuspendAndPause,
		DueAt:      t0,
		Now:        t0,
		RuleRefs:   []store.QuotaInterventionRuleRef{refSuspend},
	})
	require.NoError(t, err)
	sClaim, err := cs.ClaimDueQuotaInterventions(ctx, t0, "replica-a", 30*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, sClaim, 1)
	_, err = cs.FinalizeQuotaIntervention(ctx, sUp.Intervention.ID, "replica-a", sClaim[0].Revision, store.QuotaInterventionStatusSkipped, "never_suspend", "", t0.Add(1*time.Second))
	require.NoError(t, err)

	sDup, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID:    agentID,
		RunID:      runSkipped,
		Generation: 1,
		Action:     store.TokenActionSuspendAndPause,
		DueAt:      t0.Add(30 * time.Second),
		Now:        t0.Add(2 * time.Second),
		RuleRefs:   []store.QuotaInterventionRuleRef{refSuspend},
	})
	require.NoError(t, err)
	require.True(t, sDup.Suppressed)

	sUpgrade, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID:    agentID,
		RunID:      runSkipped,
		Generation: 1,
		Action:     store.TokenActionStopAndPause,
		DueAt:      t0.Add(35 * time.Second),
		Now:        t0.Add(5 * time.Second),
		RuleRefs:   []store.QuotaInterventionRuleRef{refStop},
	})
	require.NoError(t, err)
	require.True(t, sUpgrade.Reopened)
	require.True(t, sUpgrade.Upgraded)
	require.Equal(t, store.TokenActionStopAndPause, sUpgrade.Intervention.Action)

	// 9. ListQuotaInterventionsByAgent returns all 3 rows for agentID.
	listed, err := cs.ListQuotaInterventionsByAgent(ctx, agentID, 10)
	require.NoError(t, err)
	require.Len(t, listed, 3)

	// 10. SweepQuotaInterventions deletes terminal rows older than cutoff while keeping pending rows.
	deleted, err := cs.SweepQuotaInterventions(ctx, tExpired.Add(35*24*time.Hour), 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted, "only the 1 terminal succeeded row should be swept; 2 pending rows stay")
}

func TestQuotaInterventionStore_TwoReplicaConcurrentUpsertAndClaim(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	agentID := uuid.NewString()
	runID := "run-iv-concurrent"

	// 6 concurrent upserts across two replicas for the same (agent, run, gen).
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			action := store.TokenActionSuspendAndPause
			if idx%2 == 1 {
				action = store.TokenActionStopAndPause
			}
			_, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
				AgentID:    agentID,
				RunID:      runID,
				Generation: 1,
				Action:     action,
				DueAt:      t0,
				Now:        t0,
				RuleRefs: []store.QuotaInterventionRuleRef{{
					LimitDefID:     uuid.NewString(),
					LimitName:      store.LimitLLMUnitsPerProjectWeek,
					ScopeKind:      store.UsageScopeKindProject,
					ScopeID:        "proj-1",
					WindowStartUTC: t0,
					Action:         action,
					CrossingID:     uuid.NewString(),
				}},
			})
			assert.NoError(t, err)
		}(i)
	}
	wg.Wait()

	rows, err := cs.ListQuotaInterventionsByAgent(ctx, agentID, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1, "all concurrent upserts must coalesce into one row")
	assert.Equal(t, store.TokenActionStopAndPause, rows[0].Action, "strongest action must win")

	// Two replicas race to claim the single due row; exactly one must win.
	var claimWinners atomic.Int32
	for _, owner := range []string{"replica-a", "replica-b"} {
		wg.Add(1)
		go func(o string) {
			defer wg.Done()
			claimed, cErr := cs.ClaimDueQuotaInterventions(ctx, t0.Add(time.Second), o, 60*time.Second, 10)
			if assert.NoError(t, cErr) {
				claimWinners.Add(int32(len(claimed)))
			}
		}(owner)
	}
	wg.Wait()
	assert.Equal(t, int32(1), claimWinners.Load(), "exactly one replica must win the lease")
}
