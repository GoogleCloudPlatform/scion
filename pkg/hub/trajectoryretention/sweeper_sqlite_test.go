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

package trajectoryretention

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func TestSweeper_EndToEnd_DeletesOldConfirmedAndKeepsUnconfirmed(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	now := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)
	oldTime := now.Add(-31 * 24 * time.Hour)
	recentTime := now.Add(-5 * 24 * time.Hour)

	prepAndCommit := func(agentID, runID string, byteStart int64, ts time.Time, commit bool, manifestState string) *store.TrajectorySegment {
		t.Helper()
		seg, err := cs.PrepareTrajectorySegment(ctx, &store.TrajectorySegment{
			HubID:              "hub-1",
			ProjectID:          "proj-1",
			AgentID:            agentID,
			RunID:              runID,
			Harness:            "claude",
			NativeRelativePath: ".claude/projects/p/s.jsonl",
			ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
			Generation:         0,
			ByteStart:          byteStart,
			ByteEnd:            byteStart + 100,
			RawSHA256:          strings.Repeat("a", 64),
			CompressedSize:     60,
			CompressedSHA256:   strings.Repeat("b", 64),
			ObjectPath:         fmt.Sprintf("hub-1/%s/%s/%d.seg.gz", agentID, runID, byteStart),
			CreatedAt:          ts,
			PrepareExpiresAt:   ts.Add(15 * time.Minute),
		})
		require.NoError(t, err)
		if !commit {
			return seg
		}
		committed, err := cs.CommitTrajectorySegment(ctx, seg.ID, seg.ObjectPath+".manifest.json", ts, store.TrajectorySegmentCommitExpectation{
			ByteEnd:          seg.ByteEnd,
			RawSHA256:        seg.RawSHA256,
			CompressedSize:   seg.CompressedSize,
			CompressedSHA256: seg.CompressedSHA256,
		})
		require.NoError(t, err)
		if manifestState != "" {
			ok, merr := cs.MarkTrajectorySegmentManifestState(ctx, committed.ID, telemetrycontract.TrajectorySegmentStatusCommitted, manifestState)
			require.NoError(t, merr)
			require.True(t, ok)
		}
		return committed
	}

	mkHarvest := func(agentID, harvestID, runID, outcome string, ts time.Time) {
		t.Helper()
		_, err := cs.CreateTrajectoryHarvest(ctx, &store.TrajectoryHarvest{
			HarvestID:  harvestID,
			HubID:      "hub-1",
			ProjectID:  "proj-1",
			AgentID:    agentID,
			BrokerID:   "broker-1",
			RunID:      runID,
			Trigger:    telemetrycontract.TrajectoryHarvestTriggerPostExit,
			Outcome:    outcome,
			Trajectory: telemetrycontract.TrajectoryHarvestTrajectoryShipped,
			Usage:      telemetrycontract.TrajectoryHarvestUsageDrained,
			StartedAt:  ts.Add(-time.Second),
			FinishedAt: ts,
			CreatedAt:  ts,
		})
		require.NoError(t, err)
	}

	// Old confirmed run (2 segments + complete harvest) -> both segments and harvest deleted in one tick.
	oldSeg1 := prepAndCommit("agent-old", "run-old", 0, oldTime, true, store.TrajectoryManifestStateWritten)
	oldSeg2 := prepAndCommit("agent-old", "run-old", 100, oldTime, true, store.TrajectoryManifestStateWritten)
	mkHarvest("agent-old", "h-old", "run-old", telemetrycontract.TrajectoryHarvestOutcomeComplete, oldTime)

	// Recent confirmed run -> kept.
	recentSeg := prepAndCommit("agent-recent", "run-recent", 0, recentTime, true, store.TrajectoryManifestStateWritten)
	mkHarvest("agent-recent", "h-recent", "run-recent", telemetrycontract.TrajectoryHarvestOutcomeComplete, recentTime)

	// Old pending segment + failed harvest -> both kept.
	oldPendingSeg := prepAndCommit("agent-pending", "run-pending", 0, oldTime, false, "")
	mkHarvest("agent-pending", "h-failed", "run-pending", telemetrycontract.TrajectoryHarvestOutcomeFailed, oldTime)

	// Old committed segment without manifest confirmation -> kept (and its harvest kept too).
	oldUnconfirmedManifest := prepAndCommit("agent-unman", "run-unman", 0, oldTime, true, store.TrajectoryManifestStateUnknown)
	mkHarvest("agent-unman", "h-unman", "run-unman", telemetrycontract.TrajectoryHarvestOutcomeComplete, oldTime)

	sw := NewSweeper(cs,
		WithNow(func() time.Time { return now }),
		WithRetentionWindow(DefaultRetentionWindow),
		WithBatchSize(1),
		WithMaxBatchesPerTick(10),
		WithBatchYield(0),
	)

	stats := sw.RunTick(ctx)
	require.NoError(t, stats.SegmentErr)
	require.NoError(t, stats.HarvestErr)
	assert.Equal(t, int64(2), stats.SegmentsDeleted)
	assert.Equal(t, 3, stats.SegmentBatches) // 1 + 1 + 0 (drained)
	assert.True(t, stats.SegmentsDrained)
	assert.Equal(t, int64(1), stats.HarvestsDeleted)
	assert.True(t, stats.HarvestsDrained)

	_, err := cs.GetTrajectorySegment(ctx, oldSeg1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetTrajectorySegment(ctx, oldSeg2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.LatestTrajectoryHarvest(ctx, "agent-old", "")
	assert.ErrorIs(t, err, store.ErrNotFound)

	for _, id := range []string{recentSeg.ID, oldPendingSeg.ID, oldUnconfirmedManifest.ID} {
		_, gerr := cs.GetTrajectorySegment(ctx, id)
		assert.NoError(t, gerr, "expected segment %s to be kept", id)
	}
	for _, agentID := range []string{"agent-recent", "agent-pending", "agent-unman"} {
		_, herr := cs.LatestTrajectoryHarvest(ctx, agentID, "")
		assert.NoError(t, herr, "expected harvest for %s to be kept", agentID)
	}
}
