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

package entadapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/trajectorysegment"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// TrajectorySegmentStore implements store.TrajectorySegmentStore using Ent.
type TrajectorySegmentStore struct {
	client *ent.Client
	inTx   bool
}

// NewTrajectorySegmentStore creates a new Ent-backed TrajectorySegmentStore.
func NewTrajectorySegmentStore(client *ent.Client) *TrajectorySegmentStore {
	return &TrajectorySegmentStore{client: client}
}

var _ store.TrajectorySegmentStore = (*TrajectorySegmentStore)(nil)
var _ store.TrajectorySegmentStore = (*CompositeStore)(nil)

func entTrajectorySegmentToStore(row *ent.TrajectorySegment) *store.TrajectorySegment {
	if row == nil {
		return nil
	}
	var committedAt *time.Time
	if row.CommittedAt != nil {
		t := row.CommittedAt.UTC()
		committedAt = &t
	}
	var artifactSize *int64
	if row.ArtifactSize != nil {
		v := *row.ArtifactSize
		artifactSize = &v
	}
	var artifactSHA256 string
	if row.ArtifactSha256 != nil {
		artifactSHA256 = *row.ArtifactSha256
	}
	var snapshotMethod string
	if row.SnapshotMethod != nil {
		snapshotMethod = *row.SnapshotMethod
	}
	return &store.TrajectorySegment{
		ID:                 row.ID,
		HubID:              row.HubID,
		OriginHubID:        row.OriginHubID,
		ProjectID:          row.ProjectID,
		AgentID:            row.AgentID,
		RunID:              row.RunID,
		Harness:            row.Harness,
		NativeRelativePath: row.NativeRelativePath,
		ArtifactKind:       row.ArtifactKind,
		Generation:         row.Generation,
		ByteStart:          row.ByteStart,
		ByteEnd:            row.ByteEnd,
		RawSHA256:          row.RawSha256,
		CompressedSize:     row.CompressedSize,
		ChargedBytes:       row.ChargedBytes,
		CompressedSHA256:   row.CompressedSha256,
		IncompleteTail:     row.IncompleteTail,
		SessionID:          row.SessionID,
		ArtifactSize:       artifactSize,
		ArtifactSHA256:     artifactSHA256,
		SnapshotMethod:     snapshotMethod,
		UploadSource:       row.UploadSource,
		ObjectPath:         row.ObjectPath,
		ManifestPath:       row.ManifestPath,
		ManifestState:      row.ManifestState,
		Status:             row.Status,
		NormalizeStatus:    row.NormalizeStatus,
		CreatedAt:          row.CreatedAt.UTC(),
		CommittedAt:        committedAt,
		PrepareExpiresAt:   row.PrepareExpiresAt.UTC(),
	}
}

// PrepareTrajectorySegment implements store.TrajectorySegmentStore.
// Uses INSERT ... ON CONFLICT (agent_id, run_id, harness, native_relative_path,
// generation, byte_start) DO NOTHING so concurrent prepares are safe on both
// SQLite and Postgres. For snapshot/export artifact kinds, runs inside a
// transaction (serialized per generation with pg_advisory_xact_lock on
// Postgres) to atomically enforce per-generation artifact_size,
// artifact_sha256, and snapshot_method consistency across concurrent prepares.
func (s *TrajectorySegmentStore) PrepareTrajectorySegment(ctx context.Context, seg *store.TrajectorySegment) (*store.TrajectorySegment, error) {
	if seg == nil || seg.AgentID == "" || seg.RunID == "" || seg.Harness == "" || seg.NativeRelativePath == "" || seg.ObjectPath == "" {
		return nil, fmt.Errorf("%w: segment identity and object_path are required", store.ErrInvalidInput)
	}
	if seg.ByteStart < 0 || seg.ByteEnd <= seg.ByteStart {
		return nil, fmt.Errorf("%w: invalid byte range [%d, %d)", store.ErrInvalidInput, seg.ByteStart, seg.ByteEnd)
	}
	if seg.CompressedSize <= 0 || seg.RawSHA256 == "" || seg.CompressedSHA256 == "" {
		return nil, fmt.Errorf("%w: compressed_size and sha256 hashes are required", store.ErrInvalidInput)
	}

	needsGenCheck := seg.ArtifactKind == telemetrycontract.TrajectoryArtifactKindSnapshot ||
		seg.ArtifactKind == telemetrycontract.TrajectoryArtifactKindExport
	if !needsGenCheck || s.inTx {
		return s.prepareTrajectorySegmentLocked(ctx, seg, needsGenCheck)
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	txStore := &TrajectorySegmentStore{client: tx.Client(), inTx: true}
	out, err := txStore.prepareTrajectorySegmentLocked(ctx, seg, true)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	committed = true
	return out, nil
}

func (s *TrajectorySegmentStore) prepareTrajectorySegmentLocked(ctx context.Context, seg *store.TrajectorySegment, checkGeneration bool) (*store.TrajectorySegment, error) {
	if checkGeneration {
		if s.client.Driver().Dialect() == dialect.Postgres {
			genKey := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d",
				seg.AgentID, seg.RunID, seg.Harness, seg.NativeRelativePath, seg.Generation)
			var lockRes sql.Result
			if err := s.client.Driver().Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)",
				[]any{int32(store.LockTrajectoryGeneration), store.StableProjectHash(genKey)}, &lockRes); err != nil {
				return nil, fmt.Errorf("lock trajectory generation: %w", mapError(err))
			}
		}
		sibling, err := s.client.TrajectorySegment.Query().
			Where(
				trajectorysegment.AgentIDEQ(seg.AgentID),
				trajectorysegment.RunIDEQ(seg.RunID),
				trajectorysegment.HarnessEQ(seg.Harness),
				trajectorysegment.NativeRelativePathEQ(seg.NativeRelativePath),
				trajectorysegment.GenerationEQ(seg.Generation),
				trajectorysegment.ByteStartNEQ(seg.ByteStart),
			).
			Order(
				ent.Asc(trajectorysegment.FieldStatus), // "committed" < "pending"
				ent.Asc(trajectorysegment.FieldByteStart),
				ent.Asc(trajectorysegment.FieldID),
			).
			First(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return nil, mapError(err)
		}
		if sibling != nil {
			sibStore := entTrajectorySegmentToStore(sibling)
			if !equalOptionalInt64Ptr(sibStore.ArtifactSize, seg.ArtifactSize) ||
				sibStore.ArtifactSHA256 != seg.ArtifactSHA256 ||
				sibStore.SnapshotMethod != seg.SnapshotMethod {
				return nil, store.ErrTrajectoryGenerationMismatch
			}
		}
	}

	id := seg.ID
	if id == "" {
		id = api.NewUUID()
	}
	now := seg.CreatedAt
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	expiresAt := seg.PrepareExpiresAt
	if expiresAt.IsZero() {
		expiresAt = now.Add(telemetrycontract.DefaultTrajectoryPrepareTTL)
	}
	expiresAt = expiresAt.UTC().Truncate(time.Microsecond)

	status := seg.Status
	if status == "" {
		status = telemetrycontract.TrajectorySegmentStatusPending
	}
	normStatus := seg.NormalizeStatus
	if normStatus == "" {
		normStatus = telemetrycontract.TrajectoryNormalizeStatusPending
	}
	uploadSource := seg.UploadSource
	if uploadSource == "" {
		uploadSource = telemetrycontract.TrajectoryUploadSourceAgent
	}

	reqCharged := max(seg.ByteEnd-seg.ByteStart, seg.CompressedSize)
	if seg.ChargedBytes > reqCharged {
		reqCharged = seg.ChargedBytes
	}

	drv := s.client.Driver()
	query, args := entsql.Dialect(drv.Dialect()).
		Insert(trajectorysegment.Table).
		Columns(
			trajectorysegment.FieldID,
			trajectorysegment.FieldHubID,
			trajectorysegment.FieldOriginHubID,
			trajectorysegment.FieldProjectID,
			trajectorysegment.FieldAgentID,
			trajectorysegment.FieldRunID,
			trajectorysegment.FieldHarness,
			trajectorysegment.FieldNativeRelativePath,
			trajectorysegment.FieldArtifactKind,
			trajectorysegment.FieldGeneration,
			trajectorysegment.FieldByteStart,
			trajectorysegment.FieldByteEnd,
			trajectorysegment.FieldRawSha256,
			trajectorysegment.FieldCompressedSize,
			trajectorysegment.FieldChargedBytes,
			trajectorysegment.FieldCompressedSha256,
			trajectorysegment.FieldIncompleteTail,
			trajectorysegment.FieldSessionID,
			trajectorysegment.FieldArtifactSize,
			trajectorysegment.FieldArtifactSha256,
			trajectorysegment.FieldSnapshotMethod,
			trajectorysegment.FieldUploadSource,
			trajectorysegment.FieldObjectPath,
			trajectorysegment.FieldManifestPath,
			trajectorysegment.FieldManifestState,
			trajectorysegment.FieldStatus,
			trajectorysegment.FieldNormalizeStatus,
			trajectorysegment.FieldCreatedAt,
			trajectorysegment.FieldPrepareExpiresAt,
		).
		Values(
			id,
			seg.HubID,
			seg.OriginHubID,
			seg.ProjectID,
			seg.AgentID,
			seg.RunID,
			seg.Harness,
			seg.NativeRelativePath,
			seg.ArtifactKind,
			seg.Generation,
			seg.ByteStart,
			seg.ByteEnd,
			seg.RawSHA256,
			seg.CompressedSize,
			reqCharged,
			seg.CompressedSHA256,
			seg.IncompleteTail,
			seg.SessionID,
			nullableTrajectoryInt64(seg.ArtifactSize),
			nullableTrajectoryString(seg.ArtifactSHA256),
			nullableTrajectoryString(seg.SnapshotMethod),
			uploadSource,
			seg.ObjectPath,
			"",
			store.TrajectoryManifestStateNone,
			status,
			normStatus,
			now,
			expiresAt,
		).
		OnConflict(
			entsql.ConflictColumns(
				trajectorysegment.FieldAgentID,
				trajectorysegment.FieldRunID,
				trajectorysegment.FieldHarness,
				trajectorysegment.FieldNativeRelativePath,
				trajectorysegment.FieldGeneration,
				trajectorysegment.FieldByteStart,
			),
			entsql.DoNothing(),
		).
		Query()

	var res sql.Result
	if err := drv.Exec(ctx, query, args, &res); err != nil {
		return nil, mapError(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, mapError(err)
	}
	if affected > 0 {
		out := *seg
		out.ID = id
		out.ChargedBytes = reqCharged
		out.UploadSource = uploadSource
		out.Status = status
		out.NormalizeStatus = normStatus
		out.CreatedAt = now
		out.PrepareExpiresAt = expiresAt
		out.ManifestPath = ""
		out.ManifestState = store.TrajectoryManifestStateNone
		out.CommittedAt = nil
		return &out, nil
	}

	// Row already exists for this identity; inspect it.
	existing, err := s.GetTrajectorySegmentByIdentity(ctx, store.TrajectorySegmentIdentity{
		AgentID:            seg.AgentID,
		RunID:              seg.RunID,
		Harness:            seg.Harness,
		NativeRelativePath: seg.NativeRelativePath,
		Generation:         seg.Generation,
		ByteStart:          seg.ByteStart,
	})
	if err != nil {
		return nil, err
	}

	if existing.Status == telemetrycontract.TrajectorySegmentStatusCommitted {
		if existing.RawSHA256 == seg.RawSHA256 &&
			existing.ByteEnd == seg.ByteEnd &&
			equalOptionalInt64Ptr(existing.ArtifactSize, seg.ArtifactSize) &&
			existing.ArtifactSHA256 == seg.ArtifactSHA256 &&
			existing.SnapshotMethod == seg.SnapshotMethod {
			return existing, nil
		}
		return nil, store.ErrTrajectorySegmentConflict
	}

	// Existing row is still pending: refresh pending metadata & TTL only while
	// status remains pending so we never overwrite a concurrent commit.
	// charged_bytes is strictly monotonic (high-water mark) so a pending
	// refresh can never shrink a row's contribution to the per-run cap.
	highWater := max(existing.ChargedBytes, max(existing.ByteEnd-existing.ByteStart, existing.CompressedSize), reqCharged)
	upd := s.client.TrajectorySegment.Update().
		Where(
			trajectorysegment.IDEQ(existing.ID),
			trajectorysegment.StatusEQ(telemetrycontract.TrajectorySegmentStatusPending),
		).
		SetByteEnd(seg.ByteEnd).
		SetRawSha256(seg.RawSHA256).
		SetCompressedSize(seg.CompressedSize).
		SetChargedBytes(highWater).
		SetCompressedSha256(seg.CompressedSHA256).
		SetIncompleteTail(seg.IncompleteTail).
		SetSessionID(seg.SessionID).
		SetUploadSource(uploadSource).
		SetOriginHubID(seg.OriginHubID).
		SetPrepareExpiresAt(expiresAt)
	if seg.ArtifactSize != nil {
		upd.SetArtifactSize(*seg.ArtifactSize)
	} else {
		upd.ClearArtifactSize()
	}
	if seg.ArtifactSHA256 != "" {
		upd.SetArtifactSha256(seg.ArtifactSHA256)
	} else {
		upd.ClearArtifactSha256()
	}
	if seg.SnapshotMethod != "" {
		upd.SetSnapshotMethod(seg.SnapshotMethod)
	} else {
		upd.ClearSnapshotMethod()
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	refreshed, err := s.GetTrajectorySegment(ctx, existing.ID)
	if err != nil {
		return nil, err
	}
	if n == 0 && refreshed.Status == telemetrycontract.TrajectorySegmentStatusCommitted {
		// Committed concurrently between read and update.
		if refreshed.RawSHA256 == seg.RawSHA256 &&
			refreshed.ByteEnd == seg.ByteEnd &&
			equalOptionalInt64Ptr(refreshed.ArtifactSize, seg.ArtifactSize) &&
			refreshed.ArtifactSHA256 == seg.ArtifactSHA256 &&
			refreshed.SnapshotMethod == seg.SnapshotMethod {
			return refreshed, nil
		}
		return nil, store.ErrTrajectorySegmentConflict
	}
	return refreshed, nil
}

// GetTrajectorySegment implements store.TrajectorySegmentStore.
func (s *TrajectorySegmentStore) GetTrajectorySegment(ctx context.Context, segmentID string) (*store.TrajectorySegment, error) {
	if segmentID == "" {
		return nil, store.ErrNotFound
	}
	row, err := s.client.TrajectorySegment.Query().
		Where(trajectorysegment.IDEQ(segmentID)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entTrajectorySegmentToStore(row), nil
}

// GetTrajectorySegmentByIdentity implements store.TrajectorySegmentStore.
func (s *TrajectorySegmentStore) GetTrajectorySegmentByIdentity(ctx context.Context, id store.TrajectorySegmentIdentity) (*store.TrajectorySegment, error) {
	row, err := s.client.TrajectorySegment.Query().
		Where(
			trajectorysegment.AgentIDEQ(id.AgentID),
			trajectorysegment.RunIDEQ(id.RunID),
			trajectorysegment.HarnessEQ(id.Harness),
			trajectorysegment.NativeRelativePathEQ(id.NativeRelativePath),
			trajectorysegment.GenerationEQ(id.Generation),
			trajectorysegment.ByteStartEQ(id.ByteStart),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entTrajectorySegmentToStore(row), nil
}

// GetTrajectorySegmentForGeneration implements store.TrajectorySegmentStore.
func (s *TrajectorySegmentStore) GetTrajectorySegmentForGeneration(ctx context.Context, agentID, runID, harness, nativeRelativePath string, generation int) (*store.TrajectorySegment, error) {
	row, err := s.client.TrajectorySegment.Query().
		Where(
			trajectorysegment.AgentIDEQ(agentID),
			trajectorysegment.RunIDEQ(runID),
			trajectorysegment.HarnessEQ(harness),
			trajectorysegment.NativeRelativePathEQ(nativeRelativePath),
			trajectorysegment.GenerationEQ(generation),
		).
		Order(
			ent.Asc(trajectorysegment.FieldStatus), // "committed" < "pending"
			ent.Asc(trajectorysegment.FieldByteStart),
			ent.Asc(trajectorysegment.FieldID),
		).
		First(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entTrajectorySegmentToStore(row), nil
}

// CommitTrajectorySegment implements store.TrajectorySegmentStore.
func (s *TrajectorySegmentStore) CommitTrajectorySegment(ctx context.Context, segmentID, manifestPath string, committedAt time.Time, expect store.TrajectorySegmentCommitExpectation) (*store.TrajectorySegment, error) {
	if segmentID == "" {
		return nil, store.ErrNotFound
	}
	if committedAt.IsZero() {
		committedAt = time.Now()
	}
	committedAt = committedAt.UTC().Truncate(time.Microsecond)

	upd := s.client.TrajectorySegment.Update().
		Where(
			trajectorysegment.IDEQ(segmentID),
			trajectorysegment.StatusEQ(telemetrycontract.TrajectorySegmentStatusPending),
			trajectorysegment.ByteEndEQ(expect.ByteEnd),
			trajectorysegment.RawSha256EQ(expect.RawSHA256),
			trajectorysegment.CompressedSizeEQ(expect.CompressedSize),
			trajectorysegment.CompressedSha256EQ(expect.CompressedSHA256),
			trajectorysegment.IncompleteTailEQ(expect.IncompleteTail),
			trajectorysegment.SessionIDEQ(expect.SessionID),
		)
	if expect.ArtifactSize != nil {
		upd.Where(trajectorysegment.ArtifactSizeEQ(*expect.ArtifactSize))
	} else {
		upd.Where(trajectorysegment.ArtifactSizeIsNil())
	}
	if expect.ArtifactSHA256 != "" {
		upd.Where(trajectorysegment.ArtifactSha256EQ(expect.ArtifactSHA256))
	} else {
		upd.Where(trajectorysegment.ArtifactSha256IsNil())
	}
	if expect.SnapshotMethod != "" {
		upd.Where(trajectorysegment.SnapshotMethodEQ(expect.SnapshotMethod))
	} else {
		upd.Where(trajectorysegment.SnapshotMethodIsNil())
	}
	n, err := upd.
		SetStatus(telemetrycontract.TrajectorySegmentStatusCommitted).
		SetManifestPath(manifestPath).
		SetManifestState(store.TrajectoryManifestStateUnknown).
		SetCommittedAt(committedAt).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	row, err := s.GetTrajectorySegment(ctx, segmentID)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		if row.Status == telemetrycontract.TrajectorySegmentStatusCommitted {
			if row.ByteEnd == expect.ByteEnd &&
				row.RawSHA256 == expect.RawSHA256 &&
				row.CompressedSize == expect.CompressedSize &&
				row.CompressedSHA256 == expect.CompressedSHA256 &&
				row.IncompleteTail == expect.IncompleteTail &&
				row.SessionID == expect.SessionID &&
				equalOptionalInt64Ptr(row.ArtifactSize, expect.ArtifactSize) &&
				row.ArtifactSHA256 == expect.ArtifactSHA256 &&
				row.SnapshotMethod == expect.SnapshotMethod {
				return row, nil
			}
			return nil, store.ErrTrajectorySegmentConflict
		}
		if row.Status == telemetrycontract.TrajectorySegmentStatusPending {
			return nil, store.ErrTrajectorySegmentModified
		}
		return nil, fmt.Errorf("unexpected trajectory segment status %q", row.Status)
	}
	return row, nil
}

func nullableTrajectoryInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableTrajectoryString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func equalOptionalInt64Ptr(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// SumTrajectoryRunRawBytes implements store.TrajectorySegmentStore using a
// single SQL aggregate of MAX(charged_bytes, byte_end - byte_start,
// compressed_size) over all committed and pending segments (including expired
// pending rows) so orphaned uncommitted uploads cannot bypass the per-run
// storage cap by declaring a tiny raw range with a large compressed_size or by
// shrinking a pending row after upload. Uses ANSI CASE WHEN for SQLite and
// Postgres parity. Re-prepares of the same identity reuse the existing row and
// exclude it via excludeID.
func (s *TrajectorySegmentStore) SumTrajectoryRunRawBytes(ctx context.Context, agentID, runID, excludeID string) (int64, error) {
	if agentID == "" || runID == "" {
		return 0, nil
	}

	rawExpr := "(" + trajectorysegment.FieldByteEnd + " - " + trajectorysegment.FieldByteStart + ")"
	cb := trajectorysegment.FieldChargedBytes
	cs := trajectorysegment.FieldCompressedSize
	chargedExpr := "CASE WHEN " + cb + " >= " + rawExpr + " AND " + cb + " >= " + cs +
		" THEN " + cb +
		" WHEN " + rawExpr + " >= " + cs +
		" THEN " + rawExpr +
		" ELSE " + cs + " END"

	drv := s.client.Driver()
	sb := entsql.Dialect(drv.Dialect()).
		Select("COALESCE(SUM(" + chargedExpr + "), 0)").
		From(entsql.Table(trajectorysegment.Table)).
		Where(entsql.And(
			entsql.EQ(trajectorysegment.FieldAgentID, agentID),
			entsql.EQ(trajectorysegment.FieldRunID, runID),
			entsql.In(trajectorysegment.FieldStatus,
				telemetrycontract.TrajectorySegmentStatusCommitted,
				telemetrycontract.TrajectorySegmentStatusPending,
			),
		))
	if excludeID != "" {
		sb.Where(entsql.NEQ(trajectorysegment.FieldID, excludeID))
	}
	query, args := sb.Query()

	var rows entsql.Rows
	if err := drv.Query(ctx, query, args, &rows); err != nil {
		if errors.Is(mapError(err), store.ErrNotFound) {
			return 0, nil
		}
		return 0, mapError(err)
	}
	defer func() { _ = rows.Close() }()

	var total int64
	if rows.Next() {
		if err := rows.Scan(&total); err != nil {
			return 0, mapError(err)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, mapError(err)
	}
	return total, nil
}

// CountTrajectoryRunSegments implements store.TrajectorySegmentStore using a
// single SQL COUNT(*) over all committed and pending segments (including
// expired pending rows) for (agentID, runID), excluding excludeID if non-empty.
func (s *TrajectorySegmentStore) CountTrajectoryRunSegments(ctx context.Context, agentID, runID, excludeID string) (int64, error) {
	if agentID == "" || runID == "" {
		return 0, nil
	}

	drv := s.client.Driver()
	sb := entsql.Dialect(drv.Dialect()).
		Select("COUNT(*)").
		From(entsql.Table(trajectorysegment.Table)).
		Where(entsql.And(
			entsql.EQ(trajectorysegment.FieldAgentID, agentID),
			entsql.EQ(trajectorysegment.FieldRunID, runID),
			entsql.In(trajectorysegment.FieldStatus,
				telemetrycontract.TrajectorySegmentStatusCommitted,
				telemetrycontract.TrajectorySegmentStatusPending,
			),
		))
	if excludeID != "" {
		sb.Where(entsql.NEQ(trajectorysegment.FieldID, excludeID))
	}
	query, args := sb.Query()

	var rows entsql.Rows
	if err := drv.Query(ctx, query, args, &rows); err != nil {
		if errors.Is(mapError(err), store.ErrNotFound) {
			return 0, nil
		}
		return 0, mapError(err)
	}
	defer func() { _ = rows.Close() }()

	var count int64
	if rows.Next() {
		if err := rows.Scan(&count); err != nil {
			return 0, mapError(err)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, mapError(err)
	}
	return count, nil
}

// ListCommittedTrajectorySegments implements store.TrajectorySegmentStore.
func (s *TrajectorySegmentStore) ListCommittedTrajectorySegments(ctx context.Context, filter store.TrajectorySegmentListFilter) ([]*store.TrajectorySegment, bool, error) {
	if filter.AgentID == "" {
		return nil, false, fmt.Errorf("%w: agent_id is required", store.ErrInvalidInput)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	q := s.client.TrajectorySegment.Query().
		Where(
			trajectorysegment.AgentIDEQ(filter.AgentID),
			trajectorysegment.StatusEQ(telemetrycontract.TrajectorySegmentStatusCommitted),
			trajectorysegment.ManifestStateNEQ(store.TrajectoryManifestStateUnrecoverable),
		)
	if filter.ProjectID != "" {
		q = q.Where(trajectorysegment.ProjectIDEQ(filter.ProjectID))
	}
	if filter.RunID != "" {
		q = q.Where(trajectorysegment.RunIDEQ(filter.RunID))
	}
	if filter.Generation != nil {
		q = q.Where(trajectorysegment.GenerationEQ(*filter.Generation))
	}
	if filter.NativeRelativePath != "" {
		q = q.Where(trajectorysegment.NativeRelativePathEQ(filter.NativeRelativePath))
	}

	rows, err := q.
		Order(
			ent.Asc(trajectorysegment.FieldRunID),
			ent.Asc(trajectorysegment.FieldNativeRelativePath),
			ent.Asc(trajectorysegment.FieldGeneration),
			ent.Asc(trajectorysegment.FieldByteStart),
			ent.Asc(trajectorysegment.FieldID),
		).
		Offset(offset).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}

	hasMore := false
	if len(rows) > limit {
		hasMore = true
		rows = rows[:limit]
	}

	out := make([]*store.TrajectorySegment, 0, len(rows))
	for _, row := range rows {
		out = append(out, entTrajectorySegmentToStore(row))
	}
	return out, hasMore, nil
}

// ListCommittedTrajectoryRuns implements store.TrajectorySegmentStore using a
// single ANSI GROUP BY query over committed segments for (projectID, agentID)
// ordered by run_id ASC with keyset pagination (afterRunID).
func (s *TrajectorySegmentStore) ListCommittedTrajectoryRuns(ctx context.Context, projectID, agentID, afterRunID string, limit int) ([]*store.TrajectoryRunAggregate, bool, error) {
	if agentID == "" {
		return nil, false, fmt.Errorf("%w: agent_id is required", store.ErrInvalidInput)
	}
	if limit <= 0 {
		limit = 500
	}

	drv := s.client.Driver()
	rawExpr := "(" + trajectorysegment.FieldByteEnd + " - " + trajectorysegment.FieldByteStart + ")"
	sb := entsql.Dialect(drv.Dialect()).
		Select(
			trajectorysegment.FieldRunID,
			"MIN("+trajectorysegment.FieldHarness+")",
			"COUNT(*)",
			sqlBigIntSumExpr(drv.Dialect(), rawExpr),
			"MAX("+trajectorysegment.FieldCommittedAt+")",
		).
		From(entsql.Table(trajectorysegment.Table)).
		Where(entsql.And(
			entsql.EQ(trajectorysegment.FieldAgentID, agentID),
			entsql.EQ(trajectorysegment.FieldStatus, telemetrycontract.TrajectorySegmentStatusCommitted),
			entsql.NEQ(trajectorysegment.FieldManifestState, store.TrajectoryManifestStateUnrecoverable),
		)).
		GroupBy(trajectorysegment.FieldRunID).
		OrderBy(entsql.Asc(trajectorysegment.FieldRunID)).
		Limit(limit + 1)
	if projectID != "" {
		sb.Where(entsql.EQ(trajectorysegment.FieldProjectID, projectID))
	}
	if afterRunID != "" {
		sb.Where(entsql.GT(trajectorysegment.FieldRunID, afterRunID))
	}

	query, args := sb.Query()
	var rows entsql.Rows
	if err := drv.Query(ctx, query, args, &rows); err != nil {
		if errors.Is(mapError(err), store.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, mapError(err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]*store.TrajectoryRunAggregate, 0)
	for rows.Next() {
		var (
			agg             store.TrajectoryRunAggregate
			lastCommittedAt sql.NullString
		)
		if err := rows.Scan(&agg.RunID, &agg.Harness, &agg.SegmentCount, &agg.RawBytes, &lastCommittedAt); err != nil {
			return nil, false, mapError(err)
		}
		if lastCommittedAt.Valid && lastCommittedAt.String != "" {
			if t := parseAggregateTime(lastCommittedAt.String); !t.IsZero() {
				utc := t.UTC()
				agg.LastCommittedAt = &utc
			}
		}
		out = append(out, &agg)
	}
	if err := rows.Err(); err != nil {
		return nil, false, mapError(err)
	}

	hasMore := false
	if len(out) > limit {
		hasMore = true
		out = out[:limit]
	}
	return out, hasMore, nil
}

// ListTrajectorySegmentsForManifestRepair implements store.TrajectorySegmentStore.
// Returns candidates matching:
//
//	(status='committed' AND manifest_state IN ('','none'))
//	OR (status='pending' AND manifest_state='')
//
// ordered by id ASC with keyset pagination (id > afterID).
func (s *TrajectorySegmentStore) ListTrajectorySegmentsForManifestRepair(ctx context.Context, afterID string, limit int) ([]*store.TrajectorySegment, error) {
	if limit <= 0 {
		limit = 100
	}
	q := s.client.TrajectorySegment.Query().
		Where(
			trajectorysegment.Or(
				trajectorysegment.And(
					trajectorysegment.ManifestStateIn(
						store.TrajectoryManifestStateUnknown,
						store.TrajectoryManifestStateNone,
					),
					trajectorysegment.StatusEQ(telemetrycontract.TrajectorySegmentStatusCommitted),
				),
				trajectorysegment.And(
					trajectorysegment.ManifestStateEQ(store.TrajectoryManifestStateUnknown),
					trajectorysegment.StatusEQ(telemetrycontract.TrajectorySegmentStatusPending),
				),
			),
		)
	if afterID != "" {
		q = q.Where(trajectorysegment.IDGT(afterID))
	}
	rows, err := q.
		Order(ent.Asc(trajectorysegment.FieldID)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.TrajectorySegment, 0, len(rows))
	for _, row := range rows {
		out = append(out, entTrajectorySegmentToStore(row))
	}
	return out, nil
}

// MarkTrajectorySegmentManifestState implements store.TrajectorySegmentStore.
func (s *TrajectorySegmentStore) MarkTrajectorySegmentManifestState(ctx context.Context, segmentID, expectedStatus, newState string) (bool, error) {
	if segmentID == "" {
		return false, fmt.Errorf("%w: segment_id is required", store.ErrInvalidInput)
	}
	upd := s.client.TrajectorySegment.Update().
		Where(trajectorysegment.IDEQ(segmentID))

	switch expectedStatus {
	case telemetrycontract.TrajectorySegmentStatusCommitted:
		switch newState {
		case store.TrajectoryManifestStateWritten:
			upd = upd.Where(
				trajectorysegment.StatusEQ(telemetrycontract.TrajectorySegmentStatusCommitted),
				trajectorysegment.ManifestStateNEQ(store.TrajectoryManifestStateUnrecoverable),
			)
		case store.TrajectoryManifestStateUnrecoverable:
			upd = upd.Where(
				trajectorysegment.StatusEQ(telemetrycontract.TrajectorySegmentStatusCommitted),
				trajectorysegment.ManifestStateIn(
					store.TrajectoryManifestStateUnknown,
					store.TrajectoryManifestStateNone,
				),
			)
		default:
			return false, fmt.Errorf("%w: invalid manifest_state %q for committed segment", store.ErrInvalidInput, newState)
		}
	case telemetrycontract.TrajectorySegmentStatusPending:
		switch newState {
		case store.TrajectoryManifestStateNone, store.TrajectoryManifestStateUnrecoverable:
			upd = upd.Where(
				trajectorysegment.StatusEQ(telemetrycontract.TrajectorySegmentStatusPending),
				trajectorysegment.ManifestStateEQ(store.TrajectoryManifestStateUnknown),
			)
		default:
			return false, fmt.Errorf("%w: invalid manifest_state %q for pending segment", store.ErrInvalidInput, newState)
		}
	default:
		return false, fmt.Errorf("%w: invalid expected status %q", store.ErrInvalidInput, expectedStatus)
	}

	n, err := upd.SetManifestState(newState).Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n > 0, nil
}

// ReconcileTrajectorySegmentToManifest implements store.TrajectorySegmentStore.
func (s *TrajectorySegmentStore) ReconcileTrajectorySegmentToManifest(
	ctx context.Context,
	segmentID string,
	expect store.TrajectorySegmentCommitExpectation,
	reconcile store.TrajectorySegmentManifestReconcile,
) (bool, error) {
	if segmentID == "" {
		return false, fmt.Errorf("%w: segment_id is required", store.ErrInvalidInput)
	}
	if reconcile.CompressedSize <= 0 || reconcile.RawSHA256 == "" || reconcile.CompressedSHA256 == "" || reconcile.ManifestPath == "" {
		return false, fmt.Errorf("%w: manifest content fields and manifest_path are required", store.ErrInvalidInput)
	}
	committedAt := reconcile.CommittedAt
	if committedAt.IsZero() {
		committedAt = time.Now()
	}
	committedAt = committedAt.UTC().Truncate(time.Microsecond)

	upd := s.client.TrajectorySegment.Update().
		Where(
			trajectorysegment.IDEQ(segmentID),
			trajectorysegment.StatusEQ(telemetrycontract.TrajectorySegmentStatusPending),
			trajectorysegment.ManifestStateEQ(store.TrajectoryManifestStateUnknown),
			trajectorysegment.ByteEndEQ(expect.ByteEnd),
			trajectorysegment.RawSha256EQ(expect.RawSHA256),
			trajectorysegment.CompressedSizeEQ(expect.CompressedSize),
			trajectorysegment.CompressedSha256EQ(expect.CompressedSHA256),
			trajectorysegment.IncompleteTailEQ(expect.IncompleteTail),
			trajectorysegment.SessionIDEQ(expect.SessionID),
		)
	if expect.ArtifactSize != nil {
		upd.Where(trajectorysegment.ArtifactSizeEQ(*expect.ArtifactSize))
	} else {
		upd.Where(trajectorysegment.ArtifactSizeIsNil())
	}
	if expect.ArtifactSHA256 != "" {
		upd.Where(trajectorysegment.ArtifactSha256EQ(expect.ArtifactSHA256))
	} else {
		upd.Where(trajectorysegment.ArtifactSha256IsNil())
	}
	if expect.SnapshotMethod != "" {
		upd.Where(trajectorysegment.SnapshotMethodEQ(expect.SnapshotMethod))
	} else {
		upd.Where(trajectorysegment.SnapshotMethodIsNil())
	}

	upd = upd.
		SetByteEnd(reconcile.ByteEnd).
		SetRawSha256(reconcile.RawSHA256).
		SetCompressedSize(reconcile.CompressedSize).
		SetChargedBytes(reconcile.ChargedBytes).
		SetCompressedSha256(reconcile.CompressedSHA256).
		SetIncompleteTail(reconcile.IncompleteTail).
		SetSessionID(reconcile.SessionID).
		SetStatus(telemetrycontract.TrajectorySegmentStatusCommitted).
		SetCommittedAt(committedAt).
		SetManifestPath(reconcile.ManifestPath).
		SetManifestState(store.TrajectoryManifestStateWritten)

	if reconcile.ArtifactSize != nil {
		upd.SetArtifactSize(*reconcile.ArtifactSize)
	} else {
		upd.ClearArtifactSize()
	}
	if reconcile.ArtifactSHA256 != "" {
		upd.SetArtifactSha256(reconcile.ArtifactSHA256)
	} else {
		upd.ClearArtifactSha256()
	}
	if reconcile.SnapshotMethod != "" {
		upd.SetSnapshotMethod(reconcile.SnapshotMethod)
	} else {
		upd.ClearSnapshotMethod()
	}

	n, err := upd.Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n > 0, nil
}

// SweepTrajectorySegmentsBatch implements store.TrajectorySegmentStore.
// Deletes up to batchSize confirmed-upload trajectory_segments rows
// (status='committed', manifest_state='written', committed_at IS NOT NULL)
// with committed_at < cutoff inside a single transaction.
func (s *TrajectorySegmentStore) SweepTrajectorySegmentsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		return 0, fmt.Errorf("%w: batch_size must be positive, got %d", store.ErrInvalidInput, batchSize)
	}
	const query = `
DELETE FROM trajectory_segments
WHERE id IN (
	SELECT id FROM trajectory_segments
	WHERE status = ?
	  AND manifest_state = ?
	  AND committed_at IS NOT NULL
	  AND committed_at < ?
	ORDER BY committed_at ASC, id ASC
	LIMIT ?
)`
	args := []any{
		telemetrycontract.TrajectorySegmentStatusCommitted,
		store.TrajectoryManifestStateWritten,
		cutoff.UTC(),
		batchSize,
	}
	run := func(client *ent.Client) (int64, error) {
		drv := client.Driver()
		rebound := usageRebindSQL(drv.Dialect(), query)
		var res sql.Result
		if err := drv.Exec(ctx, rebound, args, &res); err != nil {
			return 0, mapError(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, mapError(err)
		}
		return n, nil
	}
	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	n, err := run(tx.Client())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, mapError(err)
	}
	return n, nil
}
