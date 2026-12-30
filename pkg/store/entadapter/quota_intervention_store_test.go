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

func TestQuotaInterventionStore_AttemptCountResetOnReopenAndUpgrade(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	agentID := uuid.NewString()
	refSusp := store.QuotaInterventionRuleRef{
		LimitDefID: uuid.NewString(), LimitName: store.LimitLLMUnitsPerProjectWeek,
		ScopeKind: store.UsageScopeKindProject, ScopeID: "proj-1",
		WindowStartUTC: t0, Action: store.TokenActionSuspendAndPause, CrossingID: "c-susp",
	}
	refStop := store.QuotaInterventionRuleRef{
		LimitDefID: uuid.NewString(), LimitName: store.LimitLLMUnitsPerGroupWeek,
		ScopeKind: store.UsageScopeKindGroup, ScopeID: "grp-1",
		WindowStartUTC: t0, Action: store.TokenActionStopAndPause, CrossingID: "c-stop",
	}

	// 1. Pending row with prior attempts upgraded to stronger action resets attempt_count to 0.
	u1, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: agentID, RunID: "run-upgrade-pending", Generation: 1,
		Action: store.TokenActionSuspendAndPause, DueAt: t0, Now: t0, RuleRefs: []store.QuotaInterventionRuleRef{refSusp},
	})
	require.NoError(t, err)
	c1, err := cs.ClaimDueQuotaInterventions(ctx, t0, "hub-a", 30*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, c1, 1)
	require.Equal(t, 1, c1[0].AttemptCount)
	_, err = cs.RescheduleQuotaIntervention(ctx, u1.Intervention.ID, "hub-a", c1[0].Revision, t0.Add(5*time.Second), "transient", t0)
	require.NoError(t, err)
	c2, err := cs.ClaimDueQuotaInterventions(ctx, t0.Add(5*time.Second), "hub-a", 30*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, c2, 1)
	require.Equal(t, 2, c2[0].AttemptCount)

	up1, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: agentID, RunID: "run-upgrade-pending", Generation: 1,
		Action: store.TokenActionStopAndPause, DueAt: t0.Add(40 * time.Second), Now: t0.Add(10 * time.Second), RuleRefs: []store.QuotaInterventionRuleRef{refStop},
	})
	require.NoError(t, err)
	assert.True(t, up1.Upgraded)
	assert.Equal(t, 0, up1.Intervention.AttemptCount, "upgrading pending row must reset attempt_count")

	// 2. Cancelled row with prior attempts reopened resets attempt_count to 0.
	u2, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: agentID, RunID: "run-reopen-cancelled", Generation: 1,
		Action: store.TokenActionSuspendAndPause, DueAt: t0, Now: t0, RuleRefs: []store.QuotaInterventionRuleRef{refSusp},
	})
	require.NoError(t, err)
	cc, err := cs.ClaimDueQuotaInterventions(ctx, t0, "hub-a", 30*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, cc, 1)
	require.Equal(t, 1, cc[0].AttemptCount)
	_, err = cs.FinalizeQuotaIntervention(ctx, u2.Intervention.ID, "hub-a", cc[0].Revision, store.QuotaInterventionStatusCancelled, "override", "", t0.Add(time.Second))
	require.NoError(t, err)

	re2, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: agentID, RunID: "run-reopen-cancelled", Generation: 1,
		Action: store.TokenActionSuspendAndPause, DueAt: t0.Add(50 * time.Second), Now: t0.Add(20 * time.Second), RuleRefs: []store.QuotaInterventionRuleRef{refSusp},
	})
	require.NoError(t, err)
	assert.True(t, re2.Reopened)
	assert.Equal(t, 0, re2.Intervention.AttemptCount, "reopening cancelled row must reset attempt_count")

	// 3. Failed row with prior attempts upgraded to stronger action resets attempt_count to 0.
	u3, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: agentID, RunID: "run-reopen-failed", Generation: 1,
		Action: store.TokenActionSuspendAndPause, DueAt: t0, Now: t0, RuleRefs: []store.QuotaInterventionRuleRef{refSusp},
	})
	require.NoError(t, err)
	cf, err := cs.ClaimDueQuotaInterventions(ctx, t0, "hub-a", 30*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, cf, 1)
	require.Equal(t, 1, cf[0].AttemptCount)
	_, err = cs.FinalizeQuotaIntervention(ctx, u3.Intervention.ID, "hub-a", cf[0].Revision, store.QuotaInterventionStatusFailed, "suspend_failed", "err", t0.Add(time.Second))
	require.NoError(t, err)

	re3, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: agentID, RunID: "run-reopen-failed", Generation: 1,
		Action: store.TokenActionStopAndPause, DueAt: t0.Add(50 * time.Second), Now: t0.Add(20 * time.Second), RuleRefs: []store.QuotaInterventionRuleRef{refStop},
	})
	require.NoError(t, err)
	assert.True(t, re3.Reopened)
	assert.True(t, re3.Upgraded)
	assert.Equal(t, 0, re3.Intervention.AttemptCount, "reopening/upgrading failed row must reset attempt_count")

	// 4. Skipped row with prior attempts upgraded to stronger action resets attempt_count to 0.
	u4, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: agentID, RunID: "run-reopen-skipped", Generation: 1,
		Action: store.TokenActionSuspendAndPause, DueAt: t0, Now: t0, RuleRefs: []store.QuotaInterventionRuleRef{refSusp},
	})
	require.NoError(t, err)
	cs4, err := cs.ClaimDueQuotaInterventions(ctx, t0, "hub-a", 30*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, cs4, 1)
	require.Equal(t, 1, cs4[0].AttemptCount)
	_, err = cs.FinalizeQuotaIntervention(ctx, u4.Intervention.ID, "hub-a", cs4[0].Revision, store.QuotaInterventionStatusSkipped, "never_suspend", "", t0.Add(time.Second))
	require.NoError(t, err)

	re4, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: agentID, RunID: "run-reopen-skipped", Generation: 1,
		Action: store.TokenActionStopAndPause, DueAt: t0.Add(50 * time.Second), Now: t0.Add(20 * time.Second), RuleRefs: []store.QuotaInterventionRuleRef{refStop},
	})
	require.NoError(t, err)
	assert.True(t, re4.Reopened)
	assert.True(t, re4.Upgraded)
	assert.Equal(t, 0, re4.Intervention.AttemptCount, "reopening/upgrading skipped row must reset attempt_count")
}

func TestQuotaInterventionStore_ListActiveExhaustedBudgetStates(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	def, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		ID:           uuid.NewString(),
		Name:         "test_exhausted_list_limit",
		ResourceType: "llm_units",
		Unit:         store.LimitUnitQuotaMillis,
	})
	require.NoError(t, err)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	pastOverride := t0.Add(-5 * time.Minute)
	futureOverride := t0.Add(30 * time.Minute)

	// 1. Active exhausted, no override -> included.
	r1, err := cs.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
		LimitDefinitionID: def.ID,
		ScopeKind:         store.UsageScopeKindProject,
		ScopeID:           "proj-active-1",
		WindowStartUTC:    t0.Add(-24 * time.Hour),
		WindowEndUTC:      t0.Add(24 * time.Hour),
		State:             store.UsageBudgetStateExhausted,
		ConsumedAtEval:    100,
		CapAtEval:         100,
	})
	require.NoError(t, err)

	// 2. Active exhausted, expired override -> included.
	r2, err := cs.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
		LimitDefinitionID: def.ID,
		ScopeKind:         store.UsageScopeKindProject,
		ScopeID:           "proj-active-expired-override",
		WindowStartUTC:    t0.Add(-24 * time.Hour),
		WindowEndUTC:      t0.Add(24 * time.Hour),
		State:             store.UsageBudgetStateExhausted,
		ConsumedAtEval:    100,
		CapAtEval:         100,
		OverrideUntil:     &pastOverride,
	})
	require.NoError(t, err)

	// 3. Active exhausted, active override -> excluded.
	_, err = cs.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
		LimitDefinitionID: def.ID,
		ScopeKind:         store.UsageScopeKindProject,
		ScopeID:           "proj-overridden",
		WindowStartUTC:    t0.Add(-24 * time.Hour),
		WindowEndUTC:      t0.Add(24 * time.Hour),
		State:             store.UsageBudgetStateExhausted,
		ConsumedAtEval:    100,
		CapAtEval:         100,
		OverrideUntil:     &futureOverride,
	})
	require.NoError(t, err)

	// 4. Expired window exhausted -> excluded.
	_, err = cs.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
		LimitDefinitionID: def.ID,
		ScopeKind:         store.UsageScopeKindProject,
		ScopeID:           "proj-closed-window",
		WindowStartUTC:    t0.Add(-48 * time.Hour),
		WindowEndUTC:      t0.Add(-1 * time.Second),
		State:             store.UsageBudgetStateExhausted,
		ConsumedAtEval:    100,
		CapAtEval:         100,
	})
	require.NoError(t, err)

	// 5. Open window warn -> excluded.
	_, err = cs.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
		LimitDefinitionID: def.ID,
		ScopeKind:         store.UsageScopeKindProject,
		ScopeID:           "proj-warn",
		WindowStartUTC:    t0.Add(-24 * time.Hour),
		WindowEndUTC:      t0.Add(24 * time.Hour),
		State:             store.UsageBudgetStateWarn,
		ConsumedAtEval:    80,
		CapAtEval:         100,
	})
	require.NoError(t, err)

	got, err := cs.ListActiveExhaustedBudgetStates(ctx, t0, nil, "", 50)
	require.NoError(t, err)
	require.Len(t, got, 2)
	gotIDs := []string{got[0].ID, got[1].ID}
	assert.ElementsMatch(t, []string{r1.ID, r2.ID}, gotIDs)

	page1, err := cs.ListActiveExhaustedBudgetStates(ctx, t0, nil, "", 1)
	require.NoError(t, err)
	require.Len(t, page1, 1)
	cursorAt := page1[0].UpdatedAt
	page2, err := cs.ListActiveExhaustedBudgetStates(ctx, t0, &cursorAt, page1[0].ID, 1)
	require.NoError(t, err)
	require.Len(t, page2, 1)
	assert.NotEqual(t, page1[0].ID, page2[0].ID)
	assert.ElementsMatch(t, []string{r1.ID, r2.ID}, []string{page1[0].ID, page2[0].ID})
	cursorAt2 := page2[0].UpdatedAt
	page3, err := cs.ListActiveExhaustedBudgetStates(ctx, t0, &cursorAt2, page2[0].ID, 1)
	require.NoError(t, err)
	assert.Empty(t, page3)
}

func TestQuotaInterventionStore_NoOpPendingUpsertDoesNotBumpRevision(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	agentID := uuid.NewString()
	runID := "run-noop-rev"
	limitDefID := uuid.NewString()

	ref1 := store.QuotaInterventionRuleRef{
		LimitDefID: limitDefID, LimitName: store.LimitLLMUnitsPerProjectWeek,
		ScopeKind: store.UsageScopeKindProject, ScopeID: "proj-1",
		WindowStartUTC: t0.Add(-time.Hour), Action: store.TokenActionStopAndPause,
		CrossingID: "reconcile:state-1:1",
	}
	created, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: agentID, RunID: runID, Generation: 1,
		Action: store.TokenActionStopAndPause, DueAt: t0.Add(30 * time.Second), Now: t0,
		RuleRefs: []store.QuotaInterventionRuleRef{ref1},
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), created.Intervention.Revision)

	noticed, err := cs.MarkQuotaInterventionNoticed(ctx, created.Intervention.ID, 1, store.TokenActionStopAndPause, t0.Add(time.Second), t0.Add(31*time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(2), noticed.Revision)

	// Repeated upserts for the same logical rule with different crossing_id values must NOT bump revision.
	for i := 2; i <= 5; i++ {
		refDup := ref1
		refDup.CrossingID = "reconcile:state-1:" + uuid.NewString()
		res, uErr := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
			AgentID: agentID, RunID: runID, Generation: 1,
			Action: store.TokenActionStopAndPause, DueAt: t0.Add(60 * time.Second), Now: t0.Add(time.Duration(i) * time.Second),
			RuleRefs: []store.QuotaInterventionRuleRef{refDup},
		})
		require.NoError(t, uErr)
		assert.False(t, res.Upgraded)
		assert.False(t, res.NeedsNotice)
		assert.Equal(t, int64(2), res.Intervention.Revision, "no-op pending upsert must not bump revision")
		assert.Len(t, res.Intervention.RuleRefs, 1)
	}

	// A genuinely new logical rule DOES merge and bump revision.
	refNew := store.QuotaInterventionRuleRef{
		LimitDefID: uuid.NewString(), LimitName: store.LimitLLMUnitsPerUserWeek,
		ScopeKind: store.UsageScopeKindUser, ScopeID: "user-1",
		WindowStartUTC: t0.Add(-time.Hour), Action: store.TokenActionStopAndPause,
		CrossingID: "reconcile:state-2:1",
	}
	merged, err := cs.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID: agentID, RunID: runID, Generation: 1,
		Action: store.TokenActionStopAndPause, DueAt: t0.Add(60 * time.Second), Now: t0.Add(10 * time.Second),
		RuleRefs: []store.QuotaInterventionRuleRef{refNew},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(3), merged.Intervention.Revision, "new logical rule ref must merge and bump revision")
	assert.Len(t, merged.Intervention.RuleRefs, 2)
}

func TestQuotaInterventionStore_ListActiveExhaustedBudgetStates_NanosecondCursor(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })

	def, err := cs.CreateLimitDefinition(ctx, &store.LimitDefinition{
		ID:           uuid.NewString(),
		Name:         "test_exhausted_ns_cursor",
		ResourceType: "llm_units",
		Unit:         store.LimitUnitQuotaMillis,
	})
	require.NoError(t, err)
	defUID, err := uuid.Parse(def.ID)
	require.NoError(t, err)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	ts1 := t0.Add(123 * time.Nanosecond)
	ts2 := t0.Add(456 * time.Nanosecond)
	ts3 := t0.Add(789 * time.Nanosecond)

	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	timestamps := []time.Time{ts1, ts2, ts3}
	for i, id := range ids {
		_, err = client.UsageBudgetState.Create().
			SetID(id).
			SetLimitDefinitionID(defUID).
			SetScopeKind(store.UsageScopeKindProject).
			SetScopeID("proj-ns-" + id.String()[:8]).
			SetProjectScopeID("").
			SetWindowStartUtc(t0.Add(-24 * time.Hour)).
			SetWindowEndUtc(t0.Add(24 * time.Hour)).
			SetState(store.UsageBudgetStateExhausted).
			SetConsumedAtEval(100).
			SetCapAtEval(100).
			SetStateVersion(1).
			SetCreatedAt(timestamps[i]).
			SetUpdatedAt(timestamps[i]).
			Save(ctx)
		require.NoError(t, err)
	}

	var (
		seen           = make(map[string]int)
		afterUpdatedAt *time.Time
		afterID        string
	)
	for step := 0; step < 5; step++ {
		page, lErr := cs.ListActiveExhaustedBudgetStates(ctx, t0.Add(time.Second), afterUpdatedAt, afterID, 1)
		require.NoError(t, lErr)
		if len(page) == 0 {
			break
		}
		require.Len(t, page, 1)
		row := page[0]
		seen[row.ID]++
		assert.Equal(t, 1, seen[row.ID], "row %s must not be repeated across keyset pages", row.ID)
		cur := row.UpdatedAt.UTC()
		afterUpdatedAt = &cur
		afterID = row.ID
	}
	assert.Len(t, seen, 3, "all 3 nanosecond-precision rows must be visited exactly once")
}
