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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestReadinessStreakStore_LifecycleAndDedup(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	agentID := uuid.NewString()
	t0 := time.Date(2026, 12, 8, 22, 3, 11, 123456000, time.UTC)

	// Absent row returns (nil, nil).
	got, err := cs.GetReadinessStreak(ctx, agentID)
	require.NoError(t, err)
	assert.Nil(t, got)

	// Reset on absent row is a no-op.
	require.NoError(t, cs.ResetReadinessStreak(ctx, agentID))

	// First RecordNotReady creates row with consecutive=1.
	st1, err := cs.RecordNotReady(ctx, agentID, "run-1", "pane_unmatched", "detail-1", t0)
	require.NoError(t, err)
	assert.Equal(t, agentID, st1.AgentID)
	assert.Equal(t, "run-1", st1.RunID)
	assert.Equal(t, 1, st1.Consecutive)
	assert.Equal(t, "pane_unmatched", st1.LastReason)
	assert.Equal(t, "detail-1", st1.LastDetail)
	assert.True(t, st1.FirstFailureAt.Equal(t0.Truncate(time.Microsecond)))
	assert.True(t, st1.LastFailureAt.Equal(t0.Truncate(time.Microsecond)))

	// Within 10s dedup window with empty diagnostics (e.g. W2 firing right
	// after W1): no increment, existing non-empty reason/detail preserved.
	stDedupEmpty, err := cs.RecordNotReady(ctx, agentID, "run-1", "", "", t0.Add(50*time.Millisecond))
	require.NoError(t, err)
	assert.Equal(t, 1, stDedupEmpty.Consecutive)
	assert.Equal(t, "pane_unmatched", stDedupEmpty.LastReason)
	assert.Equal(t, "detail-1", stDedupEmpty.LastDetail)
	assert.True(t, stDedupEmpty.FirstFailureAt.Equal(st1.FirstFailureAt))
	assert.True(t, stDedupEmpty.LastFailureAt.Equal(st1.LastFailureAt))

	// Within 10s dedup window with non-empty diagnostics: updates reason/detail only, no increment, timestamps preserved.
	tWithin := t0.Add(9 * time.Second)
	stDedup, err := cs.RecordNotReady(ctx, agentID, "run-1", "settling", "detail-2", tWithin)
	require.NoError(t, err)
	assert.Equal(t, 1, stDedup.Consecutive)
	assert.Equal(t, "settling", stDedup.LastReason)
	assert.Equal(t, "detail-2", stDedup.LastDetail)
	assert.True(t, stDedup.FirstFailureAt.Equal(st1.FirstFailureAt))
	assert.True(t, stDedup.LastFailureAt.Equal(st1.LastFailureAt))

	// At >= 10s boundary: increments consecutive, preserves first_failure_at, advances last_failure_at.
	tNext := t0.Add(10 * time.Second)
	st2, err := cs.RecordNotReady(ctx, agentID, "run-1", "pane_unmatched", "detail-3", tNext)
	require.NoError(t, err)
	assert.Equal(t, 2, st2.Consecutive)
	assert.Equal(t, "pane_unmatched", st2.LastReason)
	assert.Equal(t, "detail-3", st2.LastDetail)
	assert.True(t, st2.FirstFailureAt.Equal(st1.FirstFailureAt))
	assert.True(t, st2.LastFailureAt.Equal(tNext.Truncate(time.Microsecond)))

	// Third attempt 30s later increments to 3.
	tThird := tNext.Add(30 * time.Second)
	st3, err := cs.RecordNotReady(ctx, agentID, "run-1", "no_session", "", tThird)
	require.NoError(t, err)
	assert.Equal(t, 3, st3.Consecutive)
	assert.True(t, st3.FirstFailureAt.Equal(st1.FirstFailureAt))
	assert.True(t, st3.LastFailureAt.Equal(tThird.Truncate(time.Microsecond)))

	// GetReadinessStreak matches post-write row.
	fetched, err := cs.GetReadinessStreak(ctx, agentID)
	require.NoError(t, err)
	require.NotNil(t, fetched)
	assert.Equal(t, st3, *fetched)

	// RunID change lazily resets streak to 1 even within 10s of previous failure.
	tRestart := tThird.Add(2 * time.Second)
	stResetRun, err := cs.RecordNotReady(ctx, agentID, "run-2", "settling", "after-restart", tRestart)
	require.NoError(t, err)
	assert.Equal(t, "run-2", stResetRun.RunID)
	assert.Equal(t, 1, stResetRun.Consecutive)
	assert.Equal(t, "settling", stResetRun.LastReason)
	assert.Equal(t, "after-restart", stResetRun.LastDetail)
	assert.True(t, stResetRun.FirstFailureAt.Equal(tRestart.Truncate(time.Microsecond)))
	assert.True(t, stResetRun.LastFailureAt.Equal(tRestart.Truncate(time.Microsecond)))

	// ResetReadinessStreak deletes the row.
	require.NoError(t, cs.ResetReadinessStreak(ctx, agentID))
	afterReset, err := cs.GetReadinessStreak(ctx, agentID)
	require.NoError(t, err)
	assert.Nil(t, afterReset)
}

func TestReadinessStreakStore_ConcurrentRecordNotReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	agentID := uuid.NewString()
	base := time.Date(2026, 12, 8, 23, 0, 0, 0, time.UTC)

	// Phase 1: two goroutines race to insert the first row at timestamps within
	// the dedup window -> exactly one row created, consecutive=1, no errors.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = cs.RecordNotReady(ctx, agentID, "run-c", "pane_unmatched", "d", base.Add(time.Duration(idx)*time.Second))
		}(i)
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	st, err := cs.GetReadinessStreak(ctx, agentID)
	require.NoError(t, err)
	require.NotNil(t, st)
	assert.Equal(t, 1, st.Consecutive)

	// Phase 2: two goroutines concurrently record failures at base+20s and
	// base+40s (both past the 10s dedup window). Both transactions must
	// serialize without error, yielding consecutive=3 if +20s commits first or
	// consecutive=2 if +40s commits first (making +20s fall within the dedup
	// window).
	wg = sync.WaitGroup{}
	errs = make([]error, 2)
	start2 := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start2
			_, errs[idx] = cs.RecordNotReady(ctx, agentID, "run-c", "pane_unmatched", "d2", base.Add(time.Duration(20*(idx+1))*time.Second))
		}(i)
	}
	close(start2)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	st2, err := cs.GetReadinessStreak(ctx, agentID)
	require.NoError(t, err)
	require.NotNil(t, st2)
	assert.GreaterOrEqual(t, st2.Consecutive, 2)
	assert.LessOrEqual(t, st2.Consecutive, 3)
}

func TestReadinessStreakStore_PurgeCascades(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	now := time.Date(2026, 12, 8, 22, 0, 0, 0, time.UTC)

	createProjectAndAgent := func(slug string) (string, string) {
		projectID := uuid.NewString()
		agentID := uuid.NewString()
		require.NoError(t, cs.CreateProject(ctx, &store.Project{
			ID:   projectID,
			Name: "Proj " + slug,
			Slug: "proj-" + slug + "-" + projectID[:8],
		}))
		require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
			ID:        agentID,
			Slug:      slug,
			Name:      slug,
			ProjectID: projectID,
			Phase:     "running",
		}))
		_, err := cs.RecordNotReady(ctx, agentID, "run-1", "pane_unmatched", "d", now)
		require.NoError(t, err)
		return projectID, agentID
	}

	// Site 1: DeleteAgent cascades agent_readiness_streaks.
	_, agentDel := createProjectAndAgent("del-agent")
	require.NoError(t, cs.DeleteAgent(ctx, agentDel))
	st, err := cs.GetReadinessStreak(ctx, agentDel)
	require.NoError(t, err)
	assert.Nil(t, st, "DeleteAgent must cascade-delete agent_readiness_streaks")

	// Site 2: DeleteProject cascades agent_readiness_streaks for its agents only.
	projDel, agentInProj := createProjectAndAgent("proj-agent")
	_, agentOther := createProjectAndAgent("other-agent")
	require.NoError(t, cs.DeleteProject(ctx, projDel))
	st, err = cs.GetReadinessStreak(ctx, agentInProj)
	require.NoError(t, err)
	assert.Nil(t, st, "DeleteProject must cascade-delete agent_readiness_streaks")
	stOther, err := cs.GetReadinessStreak(ctx, agentOther)
	require.NoError(t, err)
	assert.NotNil(t, stOther, "DeleteProject must not touch other projects' streaks")

	// Site 3: PurgeDeletedAgents cascades agent_readiness_streaks for purged agents only.
	_, agentPurge := createProjectAndAgent("purge-agent")
	softDeleteAgentAt(t, ctx, cs, agentPurge, now.Add(-48*time.Hour))
	purged, err := cs.PurgeDeletedAgents(ctx, now.Add(-24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 1, purged)
	st, err = cs.GetReadinessStreak(ctx, agentPurge)
	require.NoError(t, err)
	assert.Nil(t, st, "PurgeDeletedAgents must cascade-delete agent_readiness_streaks")
	stOther2, err := cs.GetReadinessStreak(ctx, agentOther)
	require.NoError(t, err)
	assert.NotNil(t, stOther2, "PurgeDeletedAgents must not touch live agents' streaks")
}

func TestReadinessStreakStore_ListReadinessStreaks(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	base := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)

	recordN := func(agentID, runID, reason string, n int, start time.Time) {
		for i := 0; i < n; i++ {
			_, err := cs.RecordNotReady(ctx, agentID, runID, reason, "detail", start.Add(time.Duration(i)*30*time.Second))
			require.NoError(t, err)
		}
	}

	// Empty table returns empty non-nil slice.
	empty, err := cs.ListReadinessStreaks(ctx, 3, 10)
	require.NoError(t, err)
	assert.Empty(t, empty)

	// Zero or negative limit returns empty without error.
	zeroLim, err := cs.ListReadinessStreaks(ctx, 3, 0)
	require.NoError(t, err)
	assert.Empty(t, zeroLim)

	// Populate streaks: below threshold (2), at threshold (3), above threshold (5),
	// and a tie on last_failure_at to verify deterministic agent_id ASC tie-break.
	recordN("agent-below", "run-1", "pane_unmatched", 2, base)
	recordN("agent-old", "run-1", "settling", 3, base)                                   // last = base + 60s
	recordN("agent-tie-b", "run-1", "composer_extra_lines", 4, base.Add(30*time.Second)) // last = base + 120s
	recordN("agent-tie-a", "run-1", "no_session", 5, base)                               // last = base + 120s

	// Threshold 3 returns only >=3, ordered by last_failure_at DESC, agent_id ASC.
	got, err := cs.ListReadinessStreaks(ctx, 3, 10)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, "agent-tie-a", got[0].AgentID)
	assert.Equal(t, 5, got[0].Consecutive)
	assert.Equal(t, "no_session", got[0].LastReason)
	assert.Equal(t, time.UTC, got[0].FirstFailureAt.Location())
	assert.Equal(t, time.UTC, got[0].LastFailureAt.Location())

	assert.Equal(t, "agent-tie-b", got[1].AgentID)
	assert.Equal(t, 4, got[1].Consecutive)

	assert.Equal(t, "agent-old", got[2].AgentID)
	assert.Equal(t, 3, got[2].Consecutive)

	// Limit bounds the result count.
	limited, err := cs.ListReadinessStreaks(ctx, 3, 2)
	require.NoError(t, err)
	require.Len(t, limited, 2)
	assert.Equal(t, "agent-tie-a", limited[0].AgentID)
	assert.Equal(t, "agent-tie-b", limited[1].AgentID)

	// Resetting a streak removes it from the list.
	require.NoError(t, cs.ResetReadinessStreak(ctx, "agent-tie-a"))
	afterReset, err := cs.ListReadinessStreaks(ctx, 3, 10)
	require.NoError(t, err)
	require.Len(t, afterReset, 2)
	assert.Equal(t, "agent-tie-b", afterReset[0].AgentID)
	assert.Equal(t, "agent-old", afterReset[1].AgentID)
}
