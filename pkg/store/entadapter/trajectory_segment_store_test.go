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
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func TestTrajectorySegmentStore_PrepareCommitAndIdentityUniqueness(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	now := time.Now().UTC().Truncate(time.Microsecond)
	rawHashA := strings.Repeat("a", 64)
	rawHashB := strings.Repeat("b", 64)
	compHashA := strings.Repeat("c", 64)

	base := &store.TrajectorySegment{
		HubID:              "hub-1",
		OriginHubID:        "hub-1",
		ProjectID:          "proj-1",
		AgentID:            "agent-1",
		RunID:              "run-1",
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-workspace/sess-1.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		ByteEnd:            1024,
		RawSHA256:          rawHashA,
		CompressedSize:     256,
		CompressedSHA256:   compHashA,
		IncompleteTail:     false,
		SessionID:          "sess-1",
		ObjectPath:         "hub-1/trajectories/v1/raw/project=proj-1/agent=agent-1/run=run-1/claude/.claude/projects/-workspace/sess-1.jsonl/g0-0000000000000000.seg.gz",
		CreatedAt:          now,
		PrepareExpiresAt:   now.Add(15 * time.Minute),
	}

	// Initial prepare inserts a pending row.
	prepared, err := cs.PrepareTrajectorySegment(ctx, base)
	require.NoError(t, err)
	require.NotEmpty(t, prepared.ID)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusPending, prepared.Status)
	assert.Equal(t, telemetrycontract.TrajectoryNormalizeStatusPending, prepared.NormalizeStatus)

	// Re-prepare of the same pending identity refreshes TTL and keeps the same ID.
	laterExp := now.Add(30 * time.Minute)
	retry := *base
	retry.ID = ""
	retry.PrepareExpiresAt = laterExp
	reprepared, err := cs.PrepareTrajectorySegment(ctx, &retry)
	require.NoError(t, err)
	assert.Equal(t, prepared.ID, reprepared.ID)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusPending, reprepared.Status)
	assert.Equal(t, laterExp, reprepared.PrepareExpiresAt)

	// Per-run raw byte sum includes pending segment (regardless of expiry),
	// excluding self when excludeID is passed so re-prepares/probes reuse the
	// row without double-counting.
	sumAll, err := cs.SumTrajectoryRunRawBytes(ctx, "agent-1", "run-1", "")
	require.NoError(t, err)
	assert.Equal(t, int64(1024), sumAll)

	sumExcludingSelf, err := cs.SumTrajectoryRunRawBytes(ctx, "agent-1", "run-1", prepared.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), sumExcludingSelf)

	// Expired pending segment STILL counts toward run raw bytes (charging
	// MAX(raw, compressed) so compressed_size > raw_size is charged in full)
	// and toward the per-run segment row count.
	expiredPending := *base
	expiredPending.ID = ""
	expiredPending.ByteStart = 1024
	expiredPending.ByteEnd = 1025 // 1 raw byte
	expiredPending.CompressedSize = 4096
	expiredPending.ObjectPath = "hub-1/trajectories/v1/raw/project=proj-1/agent=agent-1/run=run-1/claude/.claude/projects/-workspace/sess-1.jsonl/g0-0000000000001024.seg.gz"
	expiredPending.PrepareExpiresAt = now.Add(-time.Hour)
	expiredRow, err := cs.PrepareTrajectorySegment(ctx, &expiredPending)
	require.NoError(t, err)

	sumWithExpired, err := cs.SumTrajectoryRunRawBytes(ctx, "agent-1", "run-1", "")
	require.NoError(t, err)
	assert.Equal(t, int64(1024+4096), sumWithExpired)

	countWithExpired, err := cs.CountTrajectoryRunSegments(ctx, "agent-1", "run-1", "")
	require.NoError(t, err)
	assert.Equal(t, int64(2), countWithExpired)

	// Excluding the expired row itself during a re-prepare of that identity
	// does not double-count its bytes or row count.
	sumExcludingExpired, err := cs.SumTrajectoryRunRawBytes(ctx, "agent-1", "run-1", expiredRow.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1024), sumExcludingExpired)

	countExcludingExpired, err := cs.CountTrajectoryRunSegments(ctx, "agent-1", "run-1", expiredRow.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), countExcludingExpired)

	// Commit transitions pending -> committed with manifest_path and committed_at.
	manifestPath := base.ObjectPath + ".manifest.json"
	commitTime := now.Add(2 * time.Minute)
	expectA := store.TrajectorySegmentCommitExpectation{
		ByteEnd:          base.ByteEnd,
		RawSHA256:        base.RawSHA256,
		CompressedSize:   base.CompressedSize,
		CompressedSHA256: base.CompressedSHA256,
		IncompleteTail:   base.IncompleteTail,
		SessionID:        base.SessionID,
	}
	committed, err := cs.CommitTrajectorySegment(ctx, prepared.ID, manifestPath, commitTime, expectA)
	require.NoError(t, err)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusCommitted, committed.Status)
	assert.Equal(t, manifestPath, committed.ManifestPath)
	require.NotNil(t, committed.CommittedAt)
	assert.Equal(t, commitTime, *committed.CommittedAt)

	// Repeating commit with matching expectation is idempotent.
	committedAgain, err := cs.CommitTrajectorySegment(ctx, prepared.ID, manifestPath, commitTime.Add(time.Minute), expectA)
	require.NoError(t, err)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusCommitted, committedAgain.Status)
	assert.Equal(t, prepared.ID, committedAgain.ID)

	// Repeating commit with different expectation returns ErrTrajectorySegmentConflict.
	expectWrong := expectA
	expectWrong.RawSHA256 = rawHashB
	_, err = cs.CommitTrajectorySegment(ctx, prepared.ID, manifestPath, commitTime.Add(time.Minute), expectWrong)
	require.ErrorIs(t, err, store.ErrTrajectorySegmentConflict)

	// Re-prepare of committed identity with the same raw_sha256 returns committed (idempotent replay).
	replay, err := cs.PrepareTrajectorySegment(ctx, base)
	require.NoError(t, err)
	assert.Equal(t, prepared.ID, replay.ID)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusCommitted, replay.Status)

	// Re-prepare of committed identity with a different raw_sha256 fails with ErrTrajectorySegmentConflict.
	conflict := *base
	conflict.RawSHA256 = rawHashB
	_, err = cs.PrepareTrajectorySegment(ctx, &conflict)
	require.ErrorIs(t, err, store.ErrTrajectorySegmentConflict)

	// Committed segment + expired pending segment are both counted in run charged bytes.
	sumCommitted, err := cs.SumTrajectoryRunRawBytes(ctx, "agent-1", "run-1", "")
	require.NoError(t, err)
	assert.Equal(t, int64(1024+4096), sumCommitted)

	// Bumping generation creates a distinct segment identity.
	gen1 := *base
	gen1.Generation = 1
	gen1.RawSHA256 = rawHashB
	gen1.ObjectPath = "hub-1/trajectories/v1/raw/project=proj-1/agent=agent-1/run=run-1/claude/.claude/projects/-workspace/sess-1.jsonl/g1-0000000000000000.seg.gz"
	preparedGen1, err := cs.PrepareTrajectorySegment(ctx, &gen1)
	require.NoError(t, err)
	assert.NotEqual(t, prepared.ID, preparedGen1.ID)

	// R2 TOCTOU guard: Prepare A -> Prepare B (refresh same pending identity) ->
	// Commit with A's expectation must fail with ErrTrajectorySegmentModified
	// and leave the row pending (never committed with B's unverified hashes).
	gen1Refresh := gen1
	gen1Refresh.ID = ""
	gen1Refresh.ByteEnd = 2048
	gen1Refresh.RawSHA256 = strings.Repeat("d", 64)
	gen1Refresh.CompressedSize = 512
	gen1Refresh.CompressedSHA256 = strings.Repeat("e", 64)
	refreshedGen1, err := cs.PrepareTrajectorySegment(ctx, &gen1Refresh)
	require.NoError(t, err)
	assert.Equal(t, preparedGen1.ID, refreshedGen1.ID)

	_, err = cs.CommitTrajectorySegment(ctx, preparedGen1.ID, gen1.ObjectPath+".manifest.json", now.Add(3*time.Minute), store.TrajectorySegmentCommitExpectation{
		ByteEnd:          gen1.ByteEnd,
		RawSHA256:        gen1.RawSHA256,
		CompressedSize:   gen1.CompressedSize,
		CompressedSHA256: gen1.CompressedSHA256,
		IncompleteTail:   gen1.IncompleteTail,
		SessionID:        gen1.SessionID,
	})
	require.ErrorIs(t, err, store.ErrTrajectorySegmentModified)

	stillPending, err := cs.GetTrajectorySegment(ctx, preparedGen1.ID)
	require.NoError(t, err)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusPending, stillPending.Status)
	assert.Equal(t, gen1Refresh.RawSHA256, stillPending.RawSHA256)

	// N1 TOCTOU guard: refreshing only incomplete_tail or session_id on a pending
	// row must also cause Commit with the prior expectation to fail with
	// ErrTrajectorySegmentModified so the DB row and manifest never disagree.
	gen2 := *base
	gen2.Generation = 2
	gen2.IncompleteTail = false
	gen2.SessionID = "sess-before"
	gen2.ObjectPath = "hub-1/trajectories/v1/raw/project=proj-1/agent=agent-1/run=run-1/claude/.claude/projects/-workspace/sess-1.jsonl/g2-0000000000000000.seg.gz"
	preparedGen2, err := cs.PrepareTrajectorySegment(ctx, &gen2)
	require.NoError(t, err)

	// Flip incomplete_tail only.
	gen2TailFlip := gen2
	gen2TailFlip.ID = ""
	gen2TailFlip.IncompleteTail = true
	_, err = cs.PrepareTrajectorySegment(ctx, &gen2TailFlip)
	require.NoError(t, err)

	_, err = cs.CommitTrajectorySegment(ctx, preparedGen2.ID, gen2.ObjectPath+".manifest.json", now.Add(4*time.Minute), store.TrajectorySegmentCommitExpectation{
		ByteEnd:          gen2.ByteEnd,
		RawSHA256:        gen2.RawSHA256,
		CompressedSize:   gen2.CompressedSize,
		CompressedSHA256: gen2.CompressedSHA256,
		IncompleteTail:   false,
		SessionID:        "sess-before",
	})
	require.ErrorIs(t, err, store.ErrTrajectorySegmentModified)

	// Change session_id only.
	gen2SessFlip := gen2TailFlip
	gen2SessFlip.SessionID = "sess-after"
	_, err = cs.PrepareTrajectorySegment(ctx, &gen2SessFlip)
	require.NoError(t, err)

	_, err = cs.CommitTrajectorySegment(ctx, preparedGen2.ID, gen2.ObjectPath+".manifest.json", now.Add(4*time.Minute), store.TrajectorySegmentCommitExpectation{
		ByteEnd:          gen2.ByteEnd,
		RawSHA256:        gen2.RawSHA256,
		CompressedSize:   gen2.CompressedSize,
		CompressedSHA256: gen2.CompressedSHA256,
		IncompleteTail:   true,
		SessionID:        "sess-before",
	})
	require.ErrorIs(t, err, store.ErrTrajectorySegmentModified)

	stillPendingGen2, err := cs.GetTrajectorySegment(ctx, preparedGen2.ID)
	require.NoError(t, err)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusPending, stillPendingGen2.Status)
	assert.True(t, stillPendingGen2.IncompleteTail)
	assert.Equal(t, "sess-after", stillPendingGen2.SessionID)

	// R1 monotonic charged_bytes high-water mark: refreshing a pending row to
	// smaller byte_end / compressed_size never decreases charged_bytes or the
	// sum reported by SumTrajectoryRunRawBytes.
	gen3 := *base
	gen3.Generation = 3
	gen3.ByteStart = 0
	gen3.ByteEnd = 8192
	gen3.CompressedSize = 4096
	gen3.ObjectPath = "hub-1/trajectories/v1/raw/project=proj-1/agent=agent-1/run=run-1/claude/.claude/projects/-workspace/sess-1.jsonl/g3-0000000000000000.seg.gz"
	preparedGen3, err := cs.PrepareTrajectorySegment(ctx, &gen3)
	require.NoError(t, err)
	assert.Equal(t, int64(8192), preparedGen3.ChargedBytes)

	sumBeforeShrink, err := cs.SumTrajectoryRunRawBytes(ctx, "agent-1", "run-1", "")
	require.NoError(t, err)

	gen3Shrink := gen3
	gen3Shrink.ID = ""
	gen3Shrink.ByteEnd = 1
	gen3Shrink.CompressedSize = 25
	gen3Shrink.ChargedBytes = 0
	refreshedGen3, err := cs.PrepareTrajectorySegment(ctx, &gen3Shrink)
	require.NoError(t, err)
	assert.Equal(t, preparedGen3.ID, refreshedGen3.ID)
	assert.Equal(t, int64(8192), refreshedGen3.ChargedBytes, "charged_bytes must be monotonic and never decrease")

	sumAfterShrink, err := cs.SumTrajectoryRunRawBytes(ctx, "agent-1", "run-1", "")
	require.NoError(t, err)
	assert.Equal(t, sumBeforeShrink, sumAfterShrink, "SumTrajectoryRunRawBytes must not decrease after shrinking a pending row")
}

func TestTrajectorySegmentStore_ListCommittedFiltersAndPaging(t *testing.T) {
	cs := newTestCompositeStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	makeCommitted := func(runID, relPath string, gen int, byteStart, byteEnd int64, hashChar string) *store.TrajectorySegment {
		t.Helper()
		rawHash := strings.Repeat(hashChar, 64)
		compHash := strings.Repeat("f", 64)
		objPath := telemetrycontract.TrajectoryRawObjectPath("hub-1", "proj-1", "agent-1", runID, "claude", relPath, gen, byteStart)
		prep, err := cs.PrepareTrajectorySegment(ctx, &store.TrajectorySegment{
			HubID:              "hub-1",
			OriginHubID:        "hub-1",
			ProjectID:          "proj-1",
			AgentID:            "agent-1",
			RunID:              runID,
			Harness:            "claude",
			NativeRelativePath: relPath,
			ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
			Generation:         gen,
			ByteStart:          byteStart,
			ByteEnd:            byteEnd,
			RawSHA256:          rawHash,
			CompressedSize:     128,
			CompressedSHA256:   compHash,
			ObjectPath:         objPath,
			CreatedAt:          now,
			PrepareExpiresAt:   now.Add(15 * time.Minute),
		})
		require.NoError(t, err)
		committed, err := cs.CommitTrajectorySegment(ctx, prep.ID, telemetrycontract.TrajectoryRawManifestPath(objPath), now.Add(time.Second), store.TrajectorySegmentCommitExpectation{
			ByteEnd:          byteEnd,
			RawSHA256:        rawHash,
			CompressedSize:   128,
			CompressedSHA256: compHash,
		})
		require.NoError(t, err)
		return committed
	}

	s1 := makeCommitted("run-1", ".claude/projects/-workspace/a.jsonl", 0, 0, 100, "1")
	s2 := makeCommitted("run-1", ".claude/projects/-workspace/a.jsonl", 0, 100, 250, "2")
	s3 := makeCommitted("run-1", ".claude/projects/-workspace/a.jsonl", 1, 0, 300, "3")
	s4 := makeCommitted("run-2", ".claude/projects/-workspace/b.jsonl", 0, 0, 400, "4")

	// Pending segment must never appear in ListCommittedTrajectorySegments.
	_, err := cs.PrepareTrajectorySegment(ctx, &store.TrajectorySegment{
		HubID:              "hub-1",
		ProjectID:          "proj-1",
		AgentID:            "agent-1",
		RunID:              "run-2",
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-workspace/b.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          400,
		ByteEnd:            500,
		RawSHA256:          strings.Repeat("5", 64),
		CompressedSize:     64,
		CompressedSHA256:   strings.Repeat("6", 64),
		ObjectPath:         "hub-1/pending.seg.gz",
		CreatedAt:          now,
		PrepareExpiresAt:   now.Add(15 * time.Minute),
	})
	require.NoError(t, err)

	// Unfiltered list returns all 4 committed segments in deterministic order.
	all, hasMore, err := cs.ListCommittedTrajectorySegments(ctx, store.TrajectorySegmentListFilter{
		AgentID: "agent-1",
		Limit:   10,
	})
	require.NoError(t, err)
	assert.False(t, hasMore)
	require.Len(t, all, 4)
	assert.Equal(t, []string{s1.ID, s2.ID, s3.ID, s4.ID}, []string{all[0].ID, all[1].ID, all[2].ID, all[3].ID})

	// Pagination with limit=2.
	page1, more1, err := cs.ListCommittedTrajectorySegments(ctx, store.TrajectorySegmentListFilter{
		AgentID: "agent-1",
		Limit:   2,
		Offset:  0,
	})
	require.NoError(t, err)
	assert.True(t, more1)
	require.Len(t, page1, 2)
	assert.Equal(t, s1.ID, page1[0].ID)
	assert.Equal(t, s2.ID, page1[1].ID)

	page2, more2, err := cs.ListCommittedTrajectorySegments(ctx, store.TrajectorySegmentListFilter{
		AgentID: "agent-1",
		Limit:   2,
		Offset:  2,
	})
	require.NoError(t, err)
	assert.False(t, more2)
	require.Len(t, page2, 2)
	assert.Equal(t, s3.ID, page2[0].ID)
	assert.Equal(t, s4.ID, page2[1].ID)

	// Filters by project_id, run_id, generation, native_relative_path.
	gen1 := 1
	filtered, moreF, err := cs.ListCommittedTrajectorySegments(ctx, store.TrajectorySegmentListFilter{
		ProjectID:          "proj-1",
		AgentID:            "agent-1",
		RunID:              "run-1",
		Generation:         &gen1,
		NativeRelativePath: ".claude/projects/-workspace/a.jsonl",
		Limit:              10,
	})
	require.NoError(t, err)
	assert.False(t, moreF)
	require.Len(t, filtered, 1)
	assert.Equal(t, s3.ID, filtered[0].ID)

	// Mismatched ProjectID returns empty.
	wrongProj, moreWP, err := cs.ListCommittedTrajectorySegments(ctx, store.TrajectorySegmentListFilter{
		ProjectID: "proj-other",
		AgentID:   "agent-1",
		Limit:     10,
	})
	require.NoError(t, err)
	assert.False(t, moreWP)
	assert.Empty(t, wrongProj)
}

func TestTrajectorySegmentStore_ListCommittedTrajectoryRuns(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	now := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)

	commit := func(runID, harness, relPath string, byteStart, byteEnd int64, commitAt time.Time, tag byte) {
		t.Helper()
		seg, err := cs.PrepareTrajectorySegment(ctx, &store.TrajectorySegment{
			HubID:              "hub-1",
			OriginHubID:        "hub-1",
			ProjectID:          "proj-1",
			AgentID:            "agent-1",
			RunID:              runID,
			Harness:            harness,
			NativeRelativePath: relPath,
			ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
			Generation:         0,
			ByteStart:          byteStart,
			ByteEnd:            byteEnd,
			RawSHA256:          strings.Repeat(string(tag), 64),
			CompressedSize:     64,
			CompressedSHA256:   strings.Repeat(string(tag), 64),
			ObjectPath:         "hub-1/" + runID + "/" + string(tag) + ".seg.gz",
			CreatedAt:          now,
			PrepareExpiresAt:   now.Add(15 * time.Minute),
		})
		require.NoError(t, err)
		_, err = cs.CommitTrajectorySegment(ctx, seg.ID, seg.ObjectPath+".manifest.json", commitAt, store.TrajectorySegmentCommitExpectation{
			ByteEnd:          byteEnd,
			RawSHA256:        seg.RawSHA256,
			CompressedSize:   64,
			CompressedSHA256: seg.CompressedSHA256,
		})
		require.NoError(t, err)
	}

	commit("run-older", "claude", ".claude/projects/-w/a.jsonl", 0, 100, now.Add(1*time.Minute), 'a')
	commit("run-older", "claude", ".claude/projects/-w/a.jsonl", 100, 350, now.Add(2*time.Minute), 'b')
	commit("run-newer", "codex", ".codex/sessions/b.jsonl", 0, 500, now.Add(5*time.Minute), 'c')

	// Pending-only run must not appear.
	_, err := cs.PrepareTrajectorySegment(ctx, &store.TrajectorySegment{
		HubID:              "hub-1",
		OriginHubID:        "hub-1",
		ProjectID:          "proj-1",
		AgentID:            "agent-1",
		RunID:              "run-pending",
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-w/p.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		ByteEnd:            50,
		RawSHA256:          strings.Repeat("d", 64),
		CompressedSize:     32,
		CompressedSHA256:   strings.Repeat("d", 64),
		ObjectPath:         "hub-1/run-pending/d.seg.gz",
		CreatedAt:          now,
		PrepareExpiresAt:   now.Add(15 * time.Minute),
	})
	require.NoError(t, err)

	runs, hasMore, err := cs.ListCommittedTrajectoryRuns(ctx, "proj-1", "agent-1", "", 10)
	require.NoError(t, err)
	assert.False(t, hasMore)
	require.Len(t, runs, 2)

	// Stable run_id ASC order: run-newer < run-older.
	assert.Equal(t, "run-newer", runs[0].RunID)
	assert.Equal(t, "codex", runs[0].Harness)
	assert.Equal(t, int64(1), runs[0].SegmentCount)
	assert.Equal(t, int64(500), runs[0].RawBytes)
	require.NotNil(t, runs[0].LastCommittedAt)
	assert.True(t, runs[0].LastCommittedAt.Equal(now.Add(5*time.Minute)))

	assert.Equal(t, "run-older", runs[1].RunID)
	assert.Equal(t, "claude", runs[1].Harness)
	assert.Equal(t, int64(2), runs[1].SegmentCount)
	assert.Equal(t, int64(350), runs[1].RawBytes)
	require.NotNil(t, runs[1].LastCommittedAt)
	assert.True(t, runs[1].LastCommittedAt.Equal(now.Add(2*time.Minute)))

	// Keyset pagination.
	p1, more1, err := cs.ListCommittedTrajectoryRuns(ctx, "proj-1", "agent-1", "", 1)
	require.NoError(t, err)
	assert.True(t, more1)
	require.Len(t, p1, 1)
	assert.Equal(t, "run-newer", p1[0].RunID)

	p2, more2, err := cs.ListCommittedTrajectoryRuns(ctx, "proj-1", "agent-1", p1[0].RunID, 1)
	require.NoError(t, err)
	assert.False(t, more2)
	require.Len(t, p2, 1)
	assert.Equal(t, "run-older", p2[0].RunID)

	// Mismatched project returns empty.
	other, moreOther, err := cs.ListCommittedTrajectoryRuns(ctx, "proj-other", "agent-1", "", 10)
	require.NoError(t, err)
	assert.False(t, moreOther)
	assert.Empty(t, other)
}

func TestTrajectorySegmentStore_GenerationMetadataConsistency(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)

	sizeA := int64(8192)
	sizeB := int64(16384)
	shaA := strings.Repeat("a", 64)
	shaB := strings.Repeat("b", 64)

	makeSnapSeg := func(gen int, byteStart, byteEnd int64, artSize int64, artSHA, method, objSuffix string) *store.TrajectorySegment {
		sz := artSize
		return &store.TrajectorySegment{
			HubID:              "hub-1",
			OriginHubID:        "hub-1",
			ProjectID:          "proj-1",
			AgentID:            "agent-1",
			RunID:              "run-snap-1",
			Harness:            "opencode",
			NativeRelativePath: ".local/share/opencode/opencode.db",
			ArtifactKind:       telemetrycontract.TrajectoryArtifactKindSnapshot,
			Generation:         gen,
			ByteStart:          byteStart,
			ByteEnd:            byteEnd,
			RawSHA256:          strings.Repeat("1", 64),
			CompressedSize:     100,
			CompressedSHA256:   strings.Repeat("2", 64),
			ArtifactSize:       &sz,
			ArtifactSHA256:     artSHA,
			SnapshotMethod:     method,
			ObjectPath:         "hub-1/run-snap-1/" + objSuffix + ".seg.gz",
			CreatedAt:          now,
			PrepareExpiresAt:   now.Add(15 * time.Minute),
		}
	}

	// Sole pending segment in generation 0 can be refreshed freely.
	seg0, err := cs.PrepareTrajectorySegment(ctx, makeSnapSeg(0, 0, 4096, sizeA, shaA, telemetrycontract.TrajectorySnapshotMethodVacuumInto, "g0-0"))
	require.NoError(t, err)
	require.NotNil(t, seg0)

	seg0Refreshed, err := cs.PrepareTrajectorySegment(ctx, makeSnapSeg(0, 0, 4096, sizeB, shaB, telemetrycontract.TrajectorySnapshotMethodVacuumInto, "g0-0"))
	require.NoError(t, err)
	require.NotNil(t, seg0Refreshed.ArtifactSize)
	assert.Equal(t, sizeB, *seg0Refreshed.ArtifactSize)
	assert.Equal(t, shaB, seg0Refreshed.ArtifactSHA256)

	// Sibling segment in generation 0 with matching metadata succeeds.
	seg1, err := cs.PrepareTrajectorySegment(ctx, makeSnapSeg(0, 4096, 8192, sizeB, shaB, telemetrycontract.TrajectorySnapshotMethodVacuumInto, "g0-1"))
	require.NoError(t, err)
	require.NotNil(t, seg1)

	// Sibling segment with mismatched artifact_size, artifact_sha256, or snapshot_method is rejected.
	_, err = cs.PrepareTrajectorySegment(ctx, makeSnapSeg(0, 8192, 12288, sizeA, shaB, telemetrycontract.TrajectorySnapshotMethodVacuumInto, "g0-2a"))
	assert.ErrorIs(t, err, store.ErrTrajectoryGenerationMismatch)

	_, err = cs.PrepareTrajectorySegment(ctx, makeSnapSeg(0, 8192, 12288, sizeB, shaA, telemetrycontract.TrajectorySnapshotMethodVacuumInto, "g0-2b"))
	assert.ErrorIs(t, err, store.ErrTrajectoryGenerationMismatch)

	_, err = cs.PrepareTrajectorySegment(ctx, makeSnapSeg(0, 8192, 12288, sizeB, shaB, telemetrycontract.TrajectorySnapshotMethodRawCopy, "g0-2c"))
	assert.ErrorIs(t, err, store.ErrTrajectoryGenerationMismatch)

	// Refreshing seg0 with different metadata while sibling seg1 exists is also rejected.
	_, err = cs.PrepareTrajectorySegment(ctx, makeSnapSeg(0, 0, 4096, sizeA, shaA, telemetrycontract.TrajectorySnapshotMethodVacuumInto, "g0-0"))
	assert.ErrorIs(t, err, store.ErrTrajectoryGenerationMismatch)

	// Concurrent prepares for a brand-new generation with conflicting metadata:
	// exactly one wins and the other fails with ErrTrajectoryGenerationMismatch.
	const workers = 2
	errs := make([]error, workers)
	start := make(chan struct{})
	done := make(chan int, workers)
	go func() {
		<-start
		_, errs[0] = cs.PrepareTrajectorySegment(ctx, makeSnapSeg(1, 0, 4096, sizeA, shaA, telemetrycontract.TrajectorySnapshotMethodVacuumInto, "g1-0"))
		done <- 0
	}()
	go func() {
		<-start
		_, errs[1] = cs.PrepareTrajectorySegment(ctx, makeSnapSeg(1, 4096, 8192, sizeB, shaB, telemetrycontract.TrajectorySnapshotMethodVacuumInto, "g1-1"))
		done <- 1
	}()
	close(start)
	for range workers {
		<-done
	}

	var okCount, mismatchCount int
	for _, e := range errs {
		switch {
		case e == nil:
			okCount++
		case errors.Is(e, store.ErrTrajectoryGenerationMismatch):
			mismatchCount++
		default:
			t.Fatalf("unexpected concurrent prepare error: %v", e)
		}
	}
	assert.Equal(t, 1, okCount, "exactly one conflicting concurrent prepare should succeed")
	assert.Equal(t, 1, mismatchCount, "the losing conflicting concurrent prepare should return ErrTrajectoryGenerationMismatch")
}

func TestTrajectorySegmentStore_ManifestStateAndRepairCandidates(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)

	makeSeg := func(id string, byteStart int64) *store.TrajectorySegment {
		return &store.TrajectorySegment{
			ID:                 id,
			HubID:              "hub-1",
			OriginHubID:        "hub-1",
			ProjectID:          "proj-1",
			AgentID:            "agent-1",
			RunID:              "run-repair-1",
			Harness:            "claude",
			NativeRelativePath: ".claude/projects/x/session.jsonl",
			ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
			Generation:         0,
			ByteStart:          byteStart,
			ByteEnd:            byteStart + 100,
			RawSHA256:          strings.Repeat("a", 64),
			CompressedSize:     50,
			CompressedSHA256:   strings.Repeat("b", 64),
			ObjectPath:         "hub-1/run-repair-1/" + id + ".seg.gz",
			CreatedAt:          now,
			PrepareExpiresAt:   now.Add(15 * time.Minute),
		}
	}

	// 1. Prepare sets manifest_state = "none".
	p1, err := cs.PrepareTrajectorySegment(ctx, makeSeg("seg-1", 0))
	require.NoError(t, err)
	assert.Equal(t, store.TrajectoryManifestStateNone, p1.ManifestState)

	// Pending refresh does not overwrite manifest_state (simulate legacy pending row with "").
	_, err = client.TrajectorySegment.UpdateOneID(p1.ID).SetManifestState(store.TrajectoryManifestStateUnknown).Save(ctx)
	require.NoError(t, err)
	p1RefreshIn := makeSeg("seg-1", 0)
	p1RefreshIn.ByteEnd = 150
	p1Refreshed, err := cs.PrepareTrajectorySegment(ctx, p1RefreshIn)
	require.NoError(t, err)
	assert.Equal(t, store.TrajectoryManifestStateUnknown, p1Refreshed.ManifestState)

	// 2. Commit CAS sets manifest_state = "".
	p2, err := cs.PrepareTrajectorySegment(ctx, makeSeg("seg-2", 100))
	require.NoError(t, err)
	assert.Equal(t, store.TrajectoryManifestStateNone, p2.ManifestState)
	expect2 := store.TrajectorySegmentCommitExpectation{
		ByteEnd:          p2.ByteEnd,
		RawSHA256:        p2.RawSHA256,
		CompressedSize:   p2.CompressedSize,
		CompressedSHA256: p2.CompressedSHA256,
	}
	c2, err := cs.CommitTrajectorySegment(ctx, p2.ID, p2.ObjectPath+".manifest.json", now.Add(time.Second), expect2)
	require.NoError(t, err)
	assert.Equal(t, store.TrajectoryManifestStateUnknown, c2.ManifestState)

	// Mark c2 written, then replay CommitTrajectorySegment (n==0 idempotent path) -> must NOT clear "written".
	ok, err := cs.MarkTrajectorySegmentManifestState(ctx, c2.ID, telemetrycontract.TrajectorySegmentStatusCommitted, store.TrajectoryManifestStateWritten)
	require.NoError(t, err)
	assert.True(t, ok)
	c2Replay, err := cs.CommitTrajectorySegment(ctx, p2.ID, p2.ObjectPath+".manifest.json", now.Add(2*time.Second), expect2)
	require.NoError(t, err)
	assert.Equal(t, store.TrajectoryManifestStateWritten, c2Replay.ManifestState)

	// Precedence: committed "written" cannot be overwritten with "unrecoverable".
	ok, err = cs.MarkTrajectorySegmentManifestState(ctx, c2.ID, telemetrycontract.TrajectorySegmentStatusCommitted, store.TrajectoryManifestStateUnrecoverable)
	require.NoError(t, err)
	assert.False(t, ok)
	gotC2, err := cs.GetTrajectorySegment(ctx, c2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TrajectoryManifestStateWritten, gotC2.ManifestState)

	// 3. Committed with "" (seg-3), committed with "none" (seg-4, downgrade sim),
	//    committed with "unrecoverable" (seg-5), pending with "none" (seg-6).
	p3, err := cs.PrepareTrajectorySegment(ctx, makeSeg("seg-3", 200))
	require.NoError(t, err)
	_, err = cs.CommitTrajectorySegment(ctx, p3.ID, p3.ObjectPath+".manifest.json", now.Add(time.Second), store.TrajectorySegmentCommitExpectation{
		ByteEnd: p3.ByteEnd, RawSHA256: p3.RawSHA256, CompressedSize: p3.CompressedSize, CompressedSHA256: p3.CompressedSHA256,
	})
	require.NoError(t, err)

	p4, err := cs.PrepareTrajectorySegment(ctx, makeSeg("seg-4", 300))
	require.NoError(t, err)
	_, err = cs.CommitTrajectorySegment(ctx, p4.ID, p4.ObjectPath+".manifest.json", now.Add(time.Second), store.TrajectorySegmentCommitExpectation{
		ByteEnd: p4.ByteEnd, RawSHA256: p4.RawSHA256, CompressedSize: p4.CompressedSize, CompressedSHA256: p4.CompressedSHA256,
	})
	require.NoError(t, err)
	_, err = client.TrajectorySegment.UpdateOneID(p4.ID).SetManifestState(store.TrajectoryManifestStateNone).Save(ctx)
	require.NoError(t, err)

	p5, err := cs.PrepareTrajectorySegment(ctx, makeSeg("seg-5", 400))
	require.NoError(t, err)
	_, err = cs.CommitTrajectorySegment(ctx, p5.ID, p5.ObjectPath+".manifest.json", now.Add(time.Second), store.TrajectorySegmentCommitExpectation{
		ByteEnd: p5.ByteEnd, RawSHA256: p5.RawSHA256, CompressedSize: p5.CompressedSize, CompressedSHA256: p5.CompressedSHA256,
	})
	require.NoError(t, err)
	ok, err = cs.MarkTrajectorySegmentManifestState(ctx, p5.ID, telemetrycontract.TrajectorySegmentStatusCommitted, store.TrajectoryManifestStateUnrecoverable)
	require.NoError(t, err)
	assert.True(t, ok)
	// Precedence: committed "unrecoverable" cannot be overwritten with "written".
	ok, err = cs.MarkTrajectorySegmentManifestState(ctx, p5.ID, telemetrycontract.TrajectorySegmentStatusCommitted, store.TrajectoryManifestStateWritten)
	require.NoError(t, err)
	assert.False(t, ok)

	_, err = cs.PrepareTrajectorySegment(ctx, makeSeg("seg-6", 500))
	require.NoError(t, err)

	// Candidate query returns seg-1 (pending ""), seg-3 (committed ""), seg-4 (committed "none") in ID order.
	cands, err := cs.ListTrajectorySegmentsForManifestRepair(ctx, "", 10)
	require.NoError(t, err)
	var ids []string
	for _, c := range cands {
		ids = append(ids, c.ID)
	}
	assert.Equal(t, []string{"seg-1", "seg-3", "seg-4"}, ids)

	// Keyset pagination works.
	page1, err := cs.ListTrajectorySegmentsForManifestRepair(ctx, "", 2)
	require.NoError(t, err)
	require.Len(t, page1, 2)
	assert.Equal(t, "seg-1", page1[0].ID)
	assert.Equal(t, "seg-3", page1[1].ID)

	page2, err := cs.ListTrajectorySegmentsForManifestRepair(ctx, page1[1].ID, 2)
	require.NoError(t, err)
	require.Len(t, page2, 1)
	assert.Equal(t, "seg-4", page2[0].ID)
}

func TestTrajectorySegmentStore_ReconcileToManifestCAS(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)

	prep, err := cs.PrepareTrajectorySegment(ctx, &store.TrajectorySegment{
		ID:                 "seg-rec-1",
		HubID:              "hub-1",
		OriginHubID:        "hub-1",
		ProjectID:          "proj-1",
		AgentID:            "agent-1",
		RunID:              "run-rec-1",
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/x/session.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		ByteEnd:            200,
		RawSHA256:          strings.Repeat("a", 64),
		CompressedSize:     80,
		ChargedBytes:       250,
		CompressedSHA256:   strings.Repeat("b", 64),
		IncompleteTail:     true,
		SessionID:          "sess-refreshed",
		ObjectPath:         "hub-1/run-rec-1/seg-rec-1.seg.gz",
		CreatedAt:          now,
		PrepareExpiresAt:   now.Add(15 * time.Minute),
	})
	require.NoError(t, err)

	// Simulate pre-migration legacy pending row (manifest_state="").
	_, err = client.TrajectorySegment.UpdateOneID(prep.ID).SetManifestState(store.TrajectoryManifestStateUnknown).Save(ctx)
	require.NoError(t, err)

	manifestCommitAt := now.Add(-10 * time.Minute)
	reconcilePayload := store.TrajectorySegmentManifestReconcile{
		ByteEnd:          100,
		RawSHA256:        strings.Repeat("c", 64),
		CompressedSize:   60,
		ChargedBytes:     250,
		CompressedSHA256: strings.Repeat("d", 64),
		IncompleteTail:   false,
		SessionID:        "sess-manifest",
		ManifestPath:     prep.ObjectPath + ".manifest.json",
		CommittedAt:      manifestCommitAt,
	}

	// Each guarded content field must independently reject a mismatched CAS
	// (simulating a concurrent pending refresh changing only that field) and
	// leave the row pending with manifest_state="".
	baseExpect := store.TrajectorySegmentCommitExpectation{
		ByteEnd:          200,
		RawSHA256:        prep.RawSHA256,
		CompressedSize:   80,
		CompressedSHA256: prep.CompressedSHA256,
		IncompleteTail:   true,
		SessionID:        "sess-refreshed",
	}
	artSize := int64(4096)
	mismatchCases := []struct {
		name   string
		mutate func(e *store.TrajectorySegmentCommitExpectation)
	}{
		{"byte_end", func(e *store.TrajectorySegmentCommitExpectation) { e.ByteEnd = 201 }},
		{"raw_sha256", func(e *store.TrajectorySegmentCommitExpectation) { e.RawSHA256 = strings.Repeat("e", 64) }},
		{"compressed_size", func(e *store.TrajectorySegmentCommitExpectation) { e.CompressedSize = 81 }},
		{"compressed_sha256", func(e *store.TrajectorySegmentCommitExpectation) { e.CompressedSHA256 = strings.Repeat("f", 64) }},
		{"incomplete_tail", func(e *store.TrajectorySegmentCommitExpectation) { e.IncompleteTail = false }},
		{"session_id", func(e *store.TrajectorySegmentCommitExpectation) { e.SessionID = "sess-other" }},
		{"artifact_size", func(e *store.TrajectorySegmentCommitExpectation) { e.ArtifactSize = &artSize }},
		{"artifact_sha256", func(e *store.TrajectorySegmentCommitExpectation) { e.ArtifactSHA256 = strings.Repeat("1", 64) }},
		{"snapshot_method", func(e *store.TrajectorySegmentCommitExpectation) {
			e.SnapshotMethod = telemetrycontract.TrajectorySnapshotMethodVacuumInto
		}},
	}
	for _, tc := range mismatchCases {
		t.Run("mismatch_"+tc.name, func(t *testing.T) {
			exp := baseExpect
			tc.mutate(&exp)
			ok, err := cs.ReconcileTrajectorySegmentToManifest(ctx, prep.ID, exp, reconcilePayload)
			require.NoError(t, err)
			assert.False(t, ok, "CAS must reject mismatch on %s", tc.name)

			unchanged, err := cs.GetTrajectorySegment(ctx, prep.ID)
			require.NoError(t, err)
			assert.Equal(t, telemetrycontract.TrajectorySegmentStatusPending, unchanged.Status)
			assert.Equal(t, store.TrajectoryManifestStateUnknown, unchanged.ManifestState)
		})
	}

	// Matching expectation succeeds and converges row onto manifest.
	ok, err := cs.ReconcileTrajectorySegmentToManifest(ctx, prep.ID, baseExpect, reconcilePayload)
	require.NoError(t, err)
	assert.True(t, ok)

	got, err := cs.GetTrajectorySegment(ctx, prep.ID)
	require.NoError(t, err)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusCommitted, got.Status)
	assert.Equal(t, store.TrajectoryManifestStateWritten, got.ManifestState)
	assert.Equal(t, int64(100), got.ByteEnd)
	assert.Equal(t, int64(250), got.ChargedBytes)
	assert.Equal(t, strings.Repeat("c", 64), got.RawSHA256)
	assert.Equal(t, strings.Repeat("d", 64), got.CompressedSHA256)
	assert.False(t, got.IncompleteTail)
	assert.Equal(t, "sess-manifest", got.SessionID)
	assert.Equal(t, prep.ObjectPath+".manifest.json", got.ManifestPath)
	require.NotNil(t, got.CommittedAt)
	assert.Equal(t, manifestCommitAt, got.CommittedAt.UTC())
}

func TestTrajectorySegmentStore_ListExcludesUnrecoverable(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)

	commitSeg := func(id, runID string, byteStart, byteEnd int64) *store.TrajectorySegment {
		p, err := cs.PrepareTrajectorySegment(ctx, &store.TrajectorySegment{
			ID:                 id,
			HubID:              "hub-1",
			OriginHubID:        "hub-1",
			ProjectID:          "proj-1",
			AgentID:            "agent-1",
			RunID:              runID,
			Harness:            "claude",
			NativeRelativePath: ".claude/projects/x/session.jsonl",
			ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
			Generation:         0,
			ByteStart:          byteStart,
			ByteEnd:            byteEnd,
			RawSHA256:          strings.Repeat("a", 64),
			CompressedSize:     50,
			CompressedSHA256:   strings.Repeat("b", 64),
			ObjectPath:         "hub-1/" + runID + "/" + id + ".seg.gz",
			CreatedAt:          now,
			PrepareExpiresAt:   now.Add(15 * time.Minute),
		})
		require.NoError(t, err)
		c, err := cs.CommitTrajectorySegment(ctx, p.ID, p.ObjectPath+".manifest.json", now.Add(time.Second), store.TrajectorySegmentCommitExpectation{
			ByteEnd:          p.ByteEnd,
			RawSHA256:        p.RawSHA256,
			CompressedSize:   p.CompressedSize,
			CompressedSHA256: p.CompressedSHA256,
		})
		require.NoError(t, err)
		return c
	}

	cGood := commitSeg("seg-good", "run-1", 0, 100)
	cBad1 := commitSeg("seg-bad-1", "run-1", 100, 300)
	cBad2 := commitSeg("seg-bad-2", "run-2", 0, 400)

	ok, err := cs.MarkTrajectorySegmentManifestState(ctx, cGood.ID, telemetrycontract.TrajectorySegmentStatusCommitted, store.TrajectoryManifestStateWritten)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = cs.MarkTrajectorySegmentManifestState(ctx, cBad1.ID, telemetrycontract.TrajectorySegmentStatusCommitted, store.TrajectoryManifestStateUnrecoverable)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = cs.MarkTrajectorySegmentManifestState(ctx, cBad2.ID, telemetrycontract.TrajectorySegmentStatusCommitted, store.TrajectoryManifestStateUnrecoverable)
	require.NoError(t, err)
	assert.True(t, ok)

	segs, hasMore, err := cs.ListCommittedTrajectorySegments(ctx, store.TrajectorySegmentListFilter{
		ProjectID: "proj-1",
		AgentID:   "agent-1",
		Limit:     10,
	})
	require.NoError(t, err)
	assert.False(t, hasMore)
	require.Len(t, segs, 1)
	assert.Equal(t, cGood.ID, segs[0].ID)

	runs, hasMoreRuns, err := cs.ListCommittedTrajectoryRuns(ctx, "proj-1", "agent-1", "", 10)
	require.NoError(t, err)
	assert.False(t, hasMoreRuns)
	require.Len(t, runs, 1)
	assert.Equal(t, "run-1", runs[0].RunID)
	assert.Equal(t, int64(1), runs[0].SegmentCount)
	assert.Equal(t, int64(100), runs[0].RawBytes)
}
