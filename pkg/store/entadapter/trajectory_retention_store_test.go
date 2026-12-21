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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func mustPrepareTestSegment(
	t *testing.T,
	ctx context.Context,
	cs *CompositeStore,
	agentID, runID, relPath string,
	byteStart int64,
	createdAt time.Time,
) *store.TrajectorySegment {
	t.Helper()
	seg, err := cs.PrepareTrajectorySegment(ctx, &store.TrajectorySegment{
		HubID:              "hub-1",
		ProjectID:          "proj-1",
		AgentID:            agentID,
		RunID:              runID,
		Harness:            "claude",
		NativeRelativePath: relPath,
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          byteStart,
		ByteEnd:            byteStart + 100,
		RawSHA256:          strings.Repeat("a", 64),
		CompressedSize:     60,
		CompressedSHA256:   strings.Repeat("b", 64),
		ObjectPath:         fmt.Sprintf("hub-1/%s/%s/%d.seg.gz", agentID, runID, byteStart),
		CreatedAt:          createdAt,
		PrepareExpiresAt:   createdAt.Add(15 * time.Minute),
	})
	require.NoError(t, err)
	return seg
}

func mustCommitTestSegment(
	t *testing.T,
	ctx context.Context,
	cs *CompositeStore,
	seg *store.TrajectorySegment,
	committedAt time.Time,
	manifestState string,
) *store.TrajectorySegment {
	t.Helper()
	committed, err := cs.CommitTrajectorySegment(ctx, seg.ID, seg.ObjectPath+".manifest.json", committedAt, store.TrajectorySegmentCommitExpectation{
		ByteEnd:          seg.ByteEnd,
		RawSHA256:        seg.RawSHA256,
		CompressedSize:   seg.CompressedSize,
		CompressedSHA256: seg.CompressedSHA256,
	})
	require.NoError(t, err)
	if manifestState != "" {
		ok, err := cs.MarkTrajectorySegmentManifestState(ctx, committed.ID, telemetrycontract.TrajectorySegmentStatusCommitted, manifestState)
		require.NoError(t, err)
		require.True(t, ok)
	}
	return committed
}

func TestTrajectorySegmentStore_SweepConfirmedAndKeepUnconfirmed(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-30 * 24 * time.Hour)
	oldTime := cutoff.Add(-time.Hour)
	recentTime := cutoff.Add(time.Hour)

	// Invalid batchSize fails fast.
	_, err := cs.SweepTrajectorySegmentsBatch(ctx, cutoff, 0)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// 1. Confirmed upload older than cutoff -> MUST be deleted.
	oldConfirmed := mustPrepareTestSegment(t, ctx, cs, "agent-1", "run-1", ".claude/projects/p/s1.jsonl", 0, oldTime)
	oldConfirmed = mustCommitTestSegment(t, ctx, cs, oldConfirmed, oldTime, store.TrajectoryManifestStateWritten)

	// 2. Confirmed upload at exact cutoff (strictly < cutoff) -> MUST be kept.
	atCutoffConfirmed := mustPrepareTestSegment(t, ctx, cs, "agent-1", "run-1", ".claude/projects/p/s1.jsonl", 100, cutoff)
	atCutoffConfirmed = mustCommitTestSegment(t, ctx, cs, atCutoffConfirmed, cutoff, store.TrajectoryManifestStateWritten)

	// 3. Confirmed upload within window -> MUST be kept.
	recentConfirmed := mustPrepareTestSegment(t, ctx, cs, "agent-1", "run-1", ".claude/projects/p/s1.jsonl", 200, recentTime)
	recentConfirmed = mustCommitTestSegment(t, ctx, cs, recentConfirmed, recentTime, store.TrajectoryManifestStateWritten)

	// 4. Pending (unconfirmed) row older than cutoff -> MUST be kept.
	oldPending := mustPrepareTestSegment(t, ctx, cs, "agent-1", "run-1", ".claude/projects/p/s1.jsonl", 300, oldTime)

	// 5. Committed row older than cutoff with manifest_state="" (unconfirmed manifest) -> MUST be kept.
	oldManifestUnknown := mustPrepareTestSegment(t, ctx, cs, "agent-1", "run-1", ".claude/projects/p/s1.jsonl", 400, oldTime)
	oldManifestUnknown = mustCommitTestSegment(t, ctx, cs, oldManifestUnknown, oldTime, store.TrajectoryManifestStateUnknown)

	// 6. Committed row older than cutoff with manifest_state="none" -> MUST be kept.
	oldManifestNone := mustPrepareTestSegment(t, ctx, cs, "agent-1", "run-1", ".claude/projects/p/s1.jsonl", 500, oldTime)
	oldManifestNone = mustCommitTestSegment(t, ctx, cs, oldManifestNone, oldTime, store.TrajectoryManifestStateUnknown)
	_, err = client.TrajectorySegment.UpdateOneID(oldManifestNone.ID).SetManifestState(store.TrajectoryManifestStateNone).Save(ctx)
	require.NoError(t, err)

	// 7. Committed row older than cutoff with manifest_state="unrecoverable" -> MUST be kept.
	oldManifestUnrecoverable := mustPrepareTestSegment(t, ctx, cs, "agent-1", "run-1", ".claude/projects/p/s1.jsonl", 600, oldTime)
	oldManifestUnrecoverable = mustCommitTestSegment(t, ctx, cs, oldManifestUnrecoverable, oldTime, store.TrajectoryManifestStateUnrecoverable)

	deleted, err := cs.SweepTrajectorySegmentsBatch(ctx, cutoff, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)

	_, err = cs.GetTrajectorySegment(ctx, oldConfirmed.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	for _, keepID := range []string{
		atCutoffConfirmed.ID,
		recentConfirmed.ID,
		oldPending.ID,
		oldManifestUnknown.ID,
		oldManifestNone.ID,
		oldManifestUnrecoverable.ID,
	} {
		got, gerr := cs.GetTrajectorySegment(ctx, keepID)
		require.NoError(t, gerr, "expected segment %s to be kept", keepID)
		assert.Equal(t, keepID, got.ID)
	}
}

func TestTrajectorySegmentStore_SweepBoundedBatching(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-30 * 24 * time.Hour)

	ids := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		ts := cutoff.Add(-time.Duration(10-i) * time.Hour)
		seg := mustPrepareTestSegment(t, ctx, cs, "agent-batch", "run-batch", ".claude/projects/p/s.jsonl", int64(i*100), ts)
		seg = mustCommitTestSegment(t, ctx, cs, seg, ts, store.TrajectoryManifestStateWritten)
		ids = append(ids, seg.ID)
	}

	n1, err := cs.SweepTrajectorySegmentsBatch(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n1)

	n2, err := cs.SweepTrajectorySegmentsBatch(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n2)

	n3, err := cs.SweepTrajectorySegmentsBatch(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n3)

	n4, err := cs.SweepTrajectorySegmentsBatch(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n4)

	for _, id := range ids {
		_, gerr := cs.GetTrajectorySegment(ctx, id)
		assert.ErrorIs(t, gerr, store.ErrNotFound)
	}
}

func TestTrajectoryHarvestStore_SweepConfirmedAndKeepUnconfirmed(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-30 * 24 * time.Hour)
	oldTime := cutoff.Add(-time.Hour)
	recentTime := cutoff.Add(time.Hour)

	_, err := cs.SweepTrajectoryHarvestsBatch(ctx, cutoff, 0)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	mkHarvest := func(agentID, harvestID, runID, trigger, outcome string, pendingBytes int64, usagePending int, createdAt time.Time) *store.TrajectoryHarvest {
		t.Helper()
		h, cerr := cs.CreateTrajectoryHarvest(ctx, &store.TrajectoryHarvest{
			HarvestID:          harvestID,
			HubID:              "hub-1",
			ProjectID:          "proj-1",
			AgentID:            agentID,
			BrokerID:           "broker-1",
			RunID:              runID,
			Trigger:            trigger,
			Outcome:            outcome,
			Trajectory:         telemetrycontract.TrajectoryHarvestTrajectoryShipped,
			Usage:              telemetrycontract.TrajectoryHarvestUsageDrained,
			PendingBytes:       pendingBytes,
			UsageEventsPending: usagePending,
			StartedAt:          createdAt.Add(-time.Second),
			FinishedAt:         createdAt,
			CreatedAt:          createdAt,
		})
		require.NoError(t, cerr)
		return h
	}

	// 1. Confirmed complete harvest older than cutoff, no remaining segments -> MUST be deleted.
	hOldComplete := mkHarvest("agent-del-1", "h-complete", "run-gone", telemetrycontract.TrajectoryHarvestTriggerPostExit,
		telemetrycontract.TrajectoryHarvestOutcomeComplete, 0, 0, oldTime)

	// 2. Confirmed nothing_pending harvest older than cutoff with empty run_id,
	// even while agent has a segment on another run -> MUST be deleted.
	mustPrepareTestSegment(t, ctx, cs, "agent-del-2", "run-other", ".claude/projects/p/s.jsonl", 0, recentTime)
	hOldNothingPending := mkHarvest("agent-del-2", "h-nothing", "", telemetrycontract.TrajectoryHarvestTriggerPostExit,
		telemetrycontract.TrajectoryHarvestOutcomeNothingPending, 0, 0, oldTime)

	// 3. Confirmed complete harvest within retention window -> MUST be kept.
	hRecentComplete := mkHarvest("agent-keep-recent", "h-recent", "run-r", telemetrycontract.TrajectoryHarvestTriggerPostExit,
		telemetrycontract.TrajectoryHarvestOutcomeComplete, 0, 0, recentTime)

	// 4. Confirmed complete harvest at exact cutoff -> MUST be kept.
	hAtCutoff := mkHarvest("agent-keep-cutoff", "h-cutoff", "run-c", telemetrycontract.TrajectoryHarvestTriggerPostExit,
		telemetrycontract.TrajectoryHarvestOutcomeComplete, 0, 0, cutoff)

	// 5. Confirmed complete harvest older than cutoff, BUT a segment for (agent_id, run_id) still exists -> MUST be kept.
	blockingSeg := mustPrepareTestSegment(t, ctx, cs, "agent-keep-seg", "run-with-seg", ".claude/projects/p/s.jsonl", 0, oldTime)
	hBlockedBySeg := mkHarvest("agent-keep-seg", "h-blocked", "run-with-seg", telemetrycontract.TrajectoryHarvestTriggerPostExit,
		telemetrycontract.TrajectoryHarvestOutcomeComplete, 0, 0, oldTime)

	// 6. Unconfirmed / failed / partial / unavailable / forced harvests older than cutoff -> MUST be kept.
	hPartial := mkHarvest("agent-keep-partial", "h-partial", "run-p", telemetrycontract.TrajectoryHarvestTriggerPreDelete,
		telemetrycontract.TrajectoryHarvestOutcomePartial, 128, 0, oldTime)
	hFailed := mkHarvest("agent-keep-failed", "h-failed", "run-f", telemetrycontract.TrajectoryHarvestTriggerPreDelete,
		telemetrycontract.TrajectoryHarvestOutcomeFailed, 0, 0, oldTime)
	hUnavailable := mkHarvest("agent-keep-unavail", "h-unavail", "run-u", telemetrycontract.TrajectoryHarvestTriggerPostExit,
		telemetrycontract.TrajectoryHarvestOutcomeUnavailable, 0, 0, oldTime)
	hForced := mkHarvest("agent-keep-forced", "h-forced", "run-gap", telemetrycontract.TrajectoryHarvestTriggerForceDelete,
		telemetrycontract.TrajectoryHarvestOutcomeForced, 0, 0, oldTime)
	hCompleteWithPendingBytes := mkHarvest("agent-keep-pbytes", "h-pbytes", "run-pb", telemetrycontract.TrajectoryHarvestTriggerPostExit,
		telemetrycontract.TrajectoryHarvestOutcomeComplete, 64, 0, oldTime)
	hCompleteWithUsagePending := mkHarvest("agent-keep-upend", "h-upend", "run-up", telemetrycontract.TrajectoryHarvestTriggerPostExit,
		telemetrycontract.TrajectoryHarvestOutcomeComplete, 0, 3, oldTime)

	deleted, err := cs.SweepTrajectoryHarvestsBatch(ctx, cutoff, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(2), deleted)

	_, err = cs.LatestTrajectoryHarvest(ctx, hOldComplete.AgentID, "")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.LatestTrajectoryHarvest(ctx, hOldNothingPending.AgentID, "")
	assert.ErrorIs(t, err, store.ErrNotFound)

	for _, kept := range []*store.TrajectoryHarvest{
		hRecentComplete,
		hAtCutoff,
		hBlockedBySeg,
		hPartial,
		hFailed,
		hUnavailable,
		hForced,
		hCompleteWithPendingBytes,
		hCompleteWithUsagePending,
	} {
		got, gerr := cs.LatestTrajectoryHarvest(ctx, kept.AgentID, "")
		require.NoError(t, gerr, "expected harvest %s to be kept", kept.HarvestID)
		assert.Equal(t, kept.ID, got.ID)
	}

	// Once the blocking segment is confirmed and swept, the blocked harvest becomes eligible and is deleted.
	mustCommitTestSegment(t, ctx, cs, blockingSeg, oldTime, store.TrajectoryManifestStateWritten)
	segDel, err := cs.SweepTrajectorySegmentsBatch(ctx, cutoff, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1), segDel)

	harvDel, err := cs.SweepTrajectoryHarvestsBatch(ctx, cutoff, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1), harvDel)

	_, err = cs.LatestTrajectoryHarvest(ctx, hBlockedBySeg.AgentID, "")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestTrajectoryHarvestStore_SweepBoundedBatching(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-30 * 24 * time.Hour)

	for i := 0; i < 5; i++ {
		ts := cutoff.Add(-time.Duration(10-i) * time.Hour)
		_, err := cs.CreateTrajectoryHarvest(ctx, &store.TrajectoryHarvest{
			HarvestID:  fmt.Sprintf("h-batch-%d", i),
			HubID:      "hub-1",
			ProjectID:  "proj-1",
			AgentID:    "agent-hbatch",
			BrokerID:   "broker-1",
			RunID:      fmt.Sprintf("run-%d", i),
			Trigger:    telemetrycontract.TrajectoryHarvestTriggerPostExit,
			Outcome:    telemetrycontract.TrajectoryHarvestOutcomeComplete,
			Trajectory: telemetrycontract.TrajectoryHarvestTrajectoryShipped,
			Usage:      telemetrycontract.TrajectoryHarvestUsageDrained,
			StartedAt:  ts.Add(-time.Second),
			FinishedAt: ts,
			CreatedAt:  ts,
		})
		require.NoError(t, err)
	}

	n1, err := cs.SweepTrajectoryHarvestsBatch(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n1)

	n2, err := cs.SweepTrajectoryHarvestsBatch(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n2)

	n3, err := cs.SweepTrajectoryHarvestsBatch(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n3)

	n4, err := cs.SweepTrajectoryHarvestsBatch(ctx, cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n4)

	_, err = cs.LatestTrajectoryHarvest(ctx, "agent-hbatch", "")
	assert.ErrorIs(t, err, store.ErrNotFound)
}
