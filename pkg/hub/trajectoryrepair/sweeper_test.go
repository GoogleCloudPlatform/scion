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

package trajectoryrepair

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

type fakeRepairStore struct {
	mu            sync.Mutex
	segments      map[string]*store.TrajectorySegment
	attributions  map[string]*store.RunAttribution
	agents        map[string]*store.Agent
	onReconcileFn func(segID string)
}

func newFakeRepairStore() *fakeRepairStore {
	return &fakeRepairStore{
		segments:     make(map[string]*store.TrajectorySegment),
		attributions: make(map[string]*store.RunAttribution),
		agents:       make(map[string]*store.Agent),
	}
}

func (f *fakeRepairStore) putSegment(seg *store.TrajectorySegment) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *seg
	f.segments[seg.ID] = &cp
}

func (f *fakeRepairStore) getSegment(id string) *store.TrajectorySegment {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *f.segments[id]
	return &cp
}

func (f *fakeRepairStore) ListTrajectorySegmentsForManifestRepair(_ context.Context, afterID string, limit int) ([]*store.TrajectorySegment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit <= 0 {
		limit = 100
	}
	var ids []string
	for id, seg := range f.segments {
		if id <= afterID {
			continue
		}
		isCommittedCand := seg.Status == telemetrycontract.TrajectorySegmentStatusCommitted &&
			(seg.ManifestState == store.TrajectoryManifestStateUnknown || seg.ManifestState == store.TrajectoryManifestStateNone)
		isPendingCand := seg.Status == telemetrycontract.TrajectorySegmentStatusPending &&
			seg.ManifestState == store.TrajectoryManifestStateUnknown
		if isCommittedCand || isPendingCand {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	out := make([]*store.TrajectorySegment, 0, len(ids))
	for _, id := range ids {
		cp := *f.segments[id]
		out = append(out, &cp)
	}
	return out, nil
}

func (f *fakeRepairStore) MarkTrajectorySegmentManifestState(_ context.Context, segmentID, expectedStatus, newState string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seg, ok := f.segments[segmentID]
	if !ok || seg.Status != expectedStatus {
		return false, nil
	}
	switch expectedStatus {
	case telemetrycontract.TrajectorySegmentStatusCommitted:
		switch newState {
		case store.TrajectoryManifestStateWritten:
			if seg.ManifestState == store.TrajectoryManifestStateUnrecoverable {
				return false, nil
			}
		case store.TrajectoryManifestStateUnrecoverable:
			if seg.ManifestState != store.TrajectoryManifestStateUnknown && seg.ManifestState != store.TrajectoryManifestStateNone {
				return false, nil
			}
		default:
			return false, store.ErrInvalidInput
		}
	case telemetrycontract.TrajectorySegmentStatusPending:
		if seg.ManifestState != store.TrajectoryManifestStateUnknown {
			return false, nil
		}
	default:
		return false, store.ErrInvalidInput
	}
	seg.ManifestState = newState
	return true, nil
}

func (f *fakeRepairStore) ReconcileTrajectorySegmentToManifest(_ context.Context, segmentID string, expect store.TrajectorySegmentCommitExpectation, reconcile store.TrajectorySegmentManifestReconcile) (bool, error) {
	f.mu.Lock()
	hook := f.onReconcileFn
	f.mu.Unlock()
	if hook != nil {
		hook(segmentID)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	seg, ok := f.segments[segmentID]
	if !ok || seg.Status != telemetrycontract.TrajectorySegmentStatusPending || seg.ManifestState != store.TrajectoryManifestStateUnknown {
		return false, nil
	}
	if seg.ByteEnd != expect.ByteEnd ||
		seg.RawSHA256 != expect.RawSHA256 ||
		seg.CompressedSize != expect.CompressedSize ||
		seg.CompressedSHA256 != expect.CompressedSHA256 ||
		seg.IncompleteTail != expect.IncompleteTail ||
		seg.SessionID != expect.SessionID ||
		!equalOptionalInt64(seg.ArtifactSize, expect.ArtifactSize) ||
		seg.ArtifactSHA256 != expect.ArtifactSHA256 ||
		seg.SnapshotMethod != expect.SnapshotMethod {
		return false, nil
	}
	seg.ByteEnd = reconcile.ByteEnd
	seg.RawSHA256 = reconcile.RawSHA256
	seg.CompressedSize = reconcile.CompressedSize
	seg.ChargedBytes = reconcile.ChargedBytes
	seg.CompressedSHA256 = reconcile.CompressedSHA256
	seg.IncompleteTail = reconcile.IncompleteTail
	seg.SessionID = reconcile.SessionID
	seg.ArtifactSize = copyOptionalInt64(reconcile.ArtifactSize)
	seg.ArtifactSHA256 = reconcile.ArtifactSHA256
	seg.SnapshotMethod = reconcile.SnapshotMethod
	seg.Status = telemetrycontract.TrajectorySegmentStatusCommitted
	cAt := reconcile.CommittedAt.UTC().Truncate(time.Microsecond)
	seg.CommittedAt = &cAt
	seg.ManifestPath = reconcile.ManifestPath
	seg.ManifestState = store.TrajectoryManifestStateWritten
	return true, nil
}

func (f *fakeRepairStore) GetRunAttribution(_ context.Context, runID string) (*store.RunAttribution, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	attr, ok := f.attributions[runID]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *attr
	return &cp, nil
}

func (f *fakeRepairStore) GetAgent(_ context.Context, id string) (*store.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ag, ok := f.agents[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *ag
	return &cp, nil
}

type faultStorage struct {
	storage.Storage
	mu        sync.Mutex
	existsErr map[string]error
	getObjErr map[string]error
	uploadErr map[string]error
	onUpload  func(path string) error
}

func (fs *faultStorage) Exists(ctx context.Context, objectPath string) (bool, error) {
	fs.mu.Lock()
	err := fs.existsErr[objectPath]
	fs.mu.Unlock()
	if err != nil {
		return false, err
	}
	return fs.Storage.Exists(ctx, objectPath)
}

func (fs *faultStorage) GetObject(ctx context.Context, objectPath string) (*storage.Object, error) {
	fs.mu.Lock()
	err := fs.getObjErr[objectPath]
	fs.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return fs.Storage.GetObject(ctx, objectPath)
}

func (fs *faultStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	fs.mu.Lock()
	err := fs.uploadErr[objectPath]
	hook := fs.onUpload
	fs.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if hook != nil {
		if herr := hook(objectPath); herr != nil {
			return nil, herr
		}
	}
	return fs.Storage.Upload(ctx, objectPath, reader, opts)
}

func makeGzipPayload(t *testing.T, raw []byte) (compressed []byte, rawSHA, compSHA string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write(raw)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	compressed = buf.Bytes()
	rh := sha256.Sum256(raw)
	ch := sha256.Sum256(compressed)
	return compressed, hex.EncodeToString(rh[:]), hex.EncodeToString(ch[:])
}

func makeCommittedFixture(t *testing.T, id, agentID, runID string, raw []byte, committedAt time.Time, manifestState string) (*store.TrajectorySegment, *store.RunAttribution, []byte) {
	t.Helper()
	comp, rawSHA, compSHA := makeGzipPayload(t, raw)
	objPath := telemetrycontract.TrajectoryRawObjectPath("hub-1", "proj-1", agentID, runID, "claude", ".claude/projects/x/session.jsonl", 0, 0)
	manifestPath := telemetrycontract.TrajectoryRawManifestPath(objPath)
	cAt := committedAt.UTC().Truncate(time.Microsecond)
	seg := &store.TrajectorySegment{
		ID:                 id,
		HubID:              "hub-1",
		OriginHubID:        "hub-1",
		ProjectID:          "proj-1",
		AgentID:            agentID,
		RunID:              runID,
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/x/session.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		ByteEnd:            int64(len(raw)),
		RawSHA256:          rawSHA,
		CompressedSize:     int64(len(comp)),
		ChargedBytes:       int64(len(raw)),
		CompressedSHA256:   compSHA,
		UploadSource:       telemetrycontract.TrajectoryUploadSourceAgent,
		ObjectPath:         objPath,
		ManifestPath:       manifestPath,
		ManifestState:      manifestState,
		Status:             telemetrycontract.TrajectorySegmentStatusCommitted,
		NormalizeStatus:    telemetrycontract.TrajectoryNormalizeStatusPending,
		CreatedAt:          cAt.Add(-time.Minute),
		CommittedAt:        &cAt,
		PrepareExpiresAt:   cAt.Add(15 * time.Minute),
	}
	attr := &store.RunAttribution{
		RunID:         runID,
		LaunchID:      "launch-" + runID,
		ProjectID:     "proj-1",
		AgentID:       agentID,
		AgentSlug:     "slug-" + agentID,
		Harness:       "claude",
		HarnessConfig: "claude-default",
		Template:      "developer",
	}
	return seg, attr, comp
}

func TestSweeper_CommittedRebuildPurgedAgentAndIdempotentSecondTick(t *testing.T) {
	ctx := context.Background()
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	fs := newFakeRepairStore()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	committedAt := now.Add(-20 * time.Minute)
	seg, attr, comp := makeCommittedFixture(t, "seg-01", "agent-purged", "run-1", []byte(`{"event":"hello"}`+"\n"), committedAt, store.TrajectoryManifestStateUnknown)

	// Upload raw segment object, but do NOT upload manifest. Agent is purged (not in fs.agents).
	_, err = localStor.Upload(ctx, seg.ObjectPath, bytes.NewReader(comp), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	fs.putSegment(seg)
	fs.attributions[attr.RunID] = attr

	sw := NewSweeper(fs, func() storage.Storage { return localStor }, WithNow(func() time.Time { return now }), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))

	stats := sw.RunTick(ctx)
	assert.Equal(t, TickStats{Rebuilt: 1}, stats)
	assert.Equal(t, store.TrajectoryManifestStateWritten, fs.getSegment(seg.ID).ManifestState)

	// Verify manifest exists in storage and has DB committed_at, agent_slug from attribution, empty parent_agent_id.
	m, err := DownloadAndParseManifest(ctx, localStor, seg.ManifestPath)
	require.NoError(t, err)
	assert.Equal(t, committedAt.Format(time.RFC3339), m.CommittedAt)
	assert.Equal(t, attr.AgentSlug, m.AgentSlug)
	assert.Empty(t, m.ParentAgentID)
	assert.Equal(t, seg.RawSHA256, m.RawSHA256)
	assert.NotEmpty(t, m.ManifestDigest)

	// Verify storage listing discovers the manifest (as convjob does).
	listed, err := localStor.List(ctx, storage.ListOptions{Prefix: "hub-1/"})
	require.NoError(t, err)
	var foundManifest bool
	for _, obj := range listed.Objects {
		if obj.Name == seg.ManifestPath {
			foundManifest = true
		}
	}
	assert.True(t, foundManifest, "storage listing should find rebuilt manifest")

	// Second tick is a no-op.
	stats2 := sw.RunTick(ctx)
	assert.Equal(t, TickStats{}, stats2)
}

func TestSweeper_CommittedSoftDeletedAgentPreservesParentAndBackfillStamp(t *testing.T) {
	ctx := context.Background()
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	fs := newFakeRepairStore()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	committedAt := now.Add(-30 * time.Minute)

	// Segment 1: soft-deleted agent, missing manifest -> rebuilt with parent_agent_id.
	seg1, attr1, comp1 := makeCommittedFixture(t, "seg-01", "agent-soft", "run-1", []byte(`{"a":1}`+"\n"), committedAt, store.TrajectoryManifestStateNone) // also tests downgrade simulation (committed + none)
	_, err = localStor.Upload(ctx, seg1.ObjectPath, bytes.NewReader(comp1), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	fs.putSegment(seg1)
	fs.attributions[attr1.RunID] = attr1
	fs.agents[seg1.AgentID] = &store.Agent{
		ID:        seg1.AgentID,
		Slug:      "soft-slug",
		Ancestry:  []string{"user:1", "parent-agent-9"},
		DeletedAt: now.Add(-10 * time.Minute),
	}

	// Segment 2: manifest already exists -> stamped written without rewriting.
	seg2, attr2, comp2 := makeCommittedFixture(t, "seg-02", "agent-live", "run-2", []byte(`{"b":2}`+"\n"), committedAt, store.TrajectoryManifestStateUnknown)
	_, err = localStor.Upload(ctx, seg2.ObjectPath, bytes.NewReader(comp2), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	require.NoError(t, UploadManifest(ctx, localStor, seg2.ManifestPath, seg2, attr2, nil, committedAt))
	fs.putSegment(seg2)
	fs.attributions[attr2.RunID] = attr2

	// Segment 3: committed 5m ago (inside 15m grace period) -> skipped.
	seg3, attr3, _ := makeCommittedFixture(t, "seg-03", "agent-recent", "run-3", []byte(`{"c":3}`+"\n"), now.Add(-5*time.Minute), store.TrajectoryManifestStateUnknown)
	fs.putSegment(seg3)
	fs.attributions[attr3.RunID] = attr3

	sw := NewSweeper(fs, func() storage.Storage { return localStor }, WithNow(func() time.Time { return now }), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))

	stats := sw.RunTick(ctx)
	assert.Equal(t, TickStats{Stamped: 1, Rebuilt: 1}, stats)
	assert.Equal(t, store.TrajectoryManifestStateWritten, fs.getSegment(seg1.ID).ManifestState)
	assert.Equal(t, store.TrajectoryManifestStateWritten, fs.getSegment(seg2.ID).ManifestState)
	assert.Equal(t, store.TrajectoryManifestStateUnknown, fs.getSegment(seg3.ID).ManifestState)

	m1, err := DownloadAndParseManifest(ctx, localStor, seg1.ManifestPath)
	require.NoError(t, err)
	assert.Equal(t, "parent-agent-9", m1.ParentAgentID)
}

func TestSweeper_CommittedUnrecoverableCases(t *testing.T) {
	ctx := context.Background()
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	fs := newFakeRepairStore()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	committedAt := now.Add(-30 * time.Minute)

	// 1. Object missing -> unrecoverable, no manifest written.
	segMissing, attrMissing, _ := makeCommittedFixture(t, "seg-01", "agent-1", "run-1", []byte("missing\n"), committedAt, store.TrajectoryManifestStateUnknown)
	fs.putSegment(segMissing)
	fs.attributions[attrMissing.RunID] = attrMissing

	// 2. Object size mismatch -> unrecoverable, no manifest written.
	segMismatch, attrMismatch, compMismatch := makeCommittedFixture(t, "seg-02", "agent-2", "run-2", []byte("mismatch\n"), committedAt, store.TrajectoryManifestStateUnknown)
	_, err = localStor.Upload(ctx, segMismatch.ObjectPath, bytes.NewReader(append(compMismatch, 'x')), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	fs.putSegment(segMismatch)
	fs.attributions[attrMismatch.RunID] = attrMismatch

	// 3. Run attribution missing -> unrecoverable.
	segNoAttr, _, compNoAttr := makeCommittedFixture(t, "seg-03", "agent-3", "run-3", []byte("no-attr\n"), committedAt, store.TrajectoryManifestStateUnknown)
	_, err = localStor.Upload(ctx, segNoAttr.ObjectPath, bytes.NewReader(compNoAttr), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	fs.putSegment(segNoAttr)

	// 4. Run attribution belongs to different agent -> unrecoverable.
	segWrongAgent, attrWrongAgent, compWrongAgent := makeCommittedFixture(t, "seg-04", "agent-4", "run-4", []byte("wrong-agent\n"), committedAt, store.TrajectoryManifestStateUnknown)
	attrWrongAgent.AgentID = "other-agent"
	_, err = localStor.Upload(ctx, segWrongAgent.ObjectPath, bytes.NewReader(compWrongAgent), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	fs.putSegment(segWrongAgent)
	fs.attributions[attrWrongAgent.RunID] = attrWrongAgent

	sw := NewSweeper(fs, func() storage.Storage { return localStor }, WithNow(func() time.Time { return now }), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))

	stats := sw.RunTick(ctx)
	assert.Equal(t, TickStats{Unrecoverable: 4}, stats)
	for _, id := range []string{"seg-01", "seg-02", "seg-03", "seg-04"} {
		seg := fs.getSegment(id)
		assert.Equal(t, store.TrajectoryManifestStateUnrecoverable, seg.ManifestState, "segment %s", id)
		exists, err := localStor.Exists(ctx, seg.ManifestPath)
		require.NoError(t, err)
		assert.False(t, exists, "no manifest should be written for %s", id)
	}
}

func TestSweeper_CommittedUploadRacePreconditionFallback(t *testing.T) {
	ctx := context.Background()
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	fs := newFakeRepairStore()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	committedAt := now.Add(-30 * time.Minute)

	// Case A: concurrent commit writes matching manifest between Exists() and Upload() -> succeeds as rebuilt/written.
	segMatch, attrMatch, compMatch := makeCommittedFixture(t, "seg-01", "agent-1", "run-1", []byte("match-race\n"), committedAt, store.TrajectoryManifestStateUnknown)
	_, err = localStor.Upload(ctx, segMatch.ObjectPath, bytes.NewReader(compMatch), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	fs.putSegment(segMatch)
	fs.attributions[attrMatch.RunID] = attrMatch

	// Case B: conflicting manifest written between Exists() and Upload() -> unrecoverable (manifest_conflict).
	segConflict, attrConflict, compConflict := makeCommittedFixture(t, "seg-02", "agent-2", "run-2", []byte("conflict-race\n"), committedAt, store.TrajectoryManifestStateUnknown)
	_, err = localStor.Upload(ctx, segConflict.ObjectPath, bytes.NewReader(compConflict), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	fs.putSegment(segConflict)
	fs.attributions[attrConflict.RunID] = attrConflict

	faultStor := &faultStorage{
		Storage: localStor,
		onUpload: func(path string) error {
			if path == segMatch.ManifestPath {
				// Simulate concurrent commit uploading the matching manifest first.
				require.NoError(t, UploadManifest(ctx, localStor, segMatch.ManifestPath, segMatch, attrMatch, nil, committedAt))
			}
			if path == segConflict.ManifestPath {
				badManifest, _ := json.Marshal(telemetrycontract.TrajectorySegmentManifest{
					SchemaVersion: "2",
					ProjectID:     "wrong-project",
				})
				_, uerr := localStor.Upload(ctx, segConflict.ManifestPath, bytes.NewReader(badManifest), storage.UploadOptions{ContentType: "application/json"})
				require.NoError(t, uerr)
			}
			return nil
		},
	}

	sw := NewSweeper(fs, func() storage.Storage { return faultStor }, WithNow(func() time.Time { return now }), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	stats := sw.RunTick(ctx)
	assert.Equal(t, TickStats{Rebuilt: 1, Unrecoverable: 1}, stats)
	assert.Equal(t, store.TrajectoryManifestStateWritten, fs.getSegment(segMatch.ID).ManifestState)
	assert.Equal(t, store.TrajectoryManifestStateUnrecoverable, fs.getSegment(segConflict.ID).ManifestState)
}

func TestSweeper_TransientErrorsAndCursorDoesNotStarve(t *testing.T) {
	ctx := context.Background()
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	fs := newFakeRepairStore()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	committedAt := now.Add(-30 * time.Minute)

	seg1, attr1, comp1 := makeCommittedFixture(t, "seg-01", "agent-1", "run-1", []byte("one\n"), committedAt, store.TrajectoryManifestStateUnknown)
	seg2, attr2, comp2 := makeCommittedFixture(t, "seg-02", "agent-2", "run-2", []byte("two\n"), committedAt, store.TrajectoryManifestStateUnknown)
	seg3, attr3, comp3 := makeCommittedFixture(t, "seg-03", "agent-3", "run-3", []byte("three\n"), committedAt, store.TrajectoryManifestStateUnknown)
	for _, item := range []struct {
		s *store.TrajectorySegment
		a *store.RunAttribution
		c []byte
	}{{seg1, attr1, comp1}, {seg2, attr2, comp2}, {seg3, attr3, comp3}} {
		_, err = localStor.Upload(ctx, item.s.ObjectPath, bytes.NewReader(item.c), storage.UploadOptions{ContentType: "application/gzip"})
		require.NoError(t, err)
		fs.putSegment(item.s)
		fs.attributions[item.a.RunID] = item.a
	}

	faultStor := &faultStorage{
		Storage:   localStor,
		existsErr: map[string]error{seg1.ManifestPath: errors.New("transient 503")},
	}

	// Cap at 1 row per tick so seg-01 fails on tick 1, cursor advances to seg-01,
	// tick 2 repairs seg-02, tick 3 repairs seg-03, and after clearing fault tick 4 repairs seg-01.
	sw := NewSweeper(
		fs,
		func() storage.Storage { return faultStor },
		WithNow(func() time.Time { return now }),
		WithPageSize(1),
		WithMaxRowsPerTick(1),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)

	assert.Equal(t, TickStats{Error: 1}, sw.RunTick(ctx))
	assert.Equal(t, store.TrajectoryManifestStateUnknown, fs.getSegment(seg1.ID).ManifestState)

	assert.Equal(t, TickStats{Rebuilt: 1}, sw.RunTick(ctx))
	assert.Equal(t, store.TrajectoryManifestStateWritten, fs.getSegment(seg2.ID).ManifestState)

	assert.Equal(t, TickStats{Rebuilt: 1}, sw.RunTick(ctx))
	assert.Equal(t, store.TrajectoryManifestStateWritten, fs.getSegment(seg3.ID).ManifestState)

	// Clear transient error; cursor wraps and repairs seg-01.
	faultStor.mu.Lock()
	delete(faultStor.existsErr, seg1.ManifestPath)
	faultStor.mu.Unlock()

	assert.Equal(t, TickStats{Rebuilt: 1}, sw.RunTick(ctx))
	assert.Equal(t, store.TrajectoryManifestStateWritten, fs.getSegment(seg1.ID).ManifestState)
}

func TestSweeper_NilStorageIsNoOp(t *testing.T) {
	fs := newFakeRepairStore()
	sw := NewSweeper(fs, func() storage.Storage { return nil })
	assert.Equal(t, TickStats{}, sw.RunTick(context.Background()))
}

func TestSweeper_LegacyPendingNoManifestMarksNone(t *testing.T) {
	ctx := context.Background()
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	fs := newFakeRepairStore()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	seg, _, _ := makeCommittedFixture(t, "seg-pend-1", "agent-1", "run-1", []byte("pending\n"), now, store.TrajectoryManifestStateUnknown)
	seg.Status = telemetrycontract.TrajectorySegmentStatusPending
	seg.CommittedAt = nil
	seg.ManifestPath = ""
	fs.putSegment(seg)

	sw := NewSweeper(fs, func() storage.Storage { return localStor }, WithNow(func() time.Time { return now }), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	assert.Equal(t, TickStats{None: 1}, sw.RunTick(ctx))

	got := fs.getSegment(seg.ID)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusPending, got.Status)
	assert.Equal(t, store.TrajectoryManifestStateNone, got.ManifestState)

	// 2nd tick is a no-op.
	assert.Equal(t, TickStats{}, sw.RunTick(ctx))
}

func TestSweeper_LegacyPendingReconcileMatchesManifest(t *testing.T) {
	ctx := context.Background()
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	fs := newFakeRepairStore()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	manifestCommittedAt := now.Add(-1 * time.Hour)

	// Original bytes uploaded + manifest M written by pre-#6413 code.
	origRaw := []byte(`{"type":"assistant","text":"original"}` + "\n")
	origSeg, attr, origComp := makeCommittedFixture(t, "seg-legacy-1", "agent-1", "run-1", origRaw, manifestCommittedAt, store.TrajectoryManifestStateUnknown)
	origSeg.IncompleteTail = false
	origSeg.SessionID = "sess-orig"
	_, err = localStor.Upload(ctx, origSeg.ObjectPath, bytes.NewReader(origComp), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	require.NoError(t, UploadManifest(ctx, localStor, origSeg.ManifestPath, origSeg, attr, nil, manifestCommittedAt))

	// Pending DB row was later refreshed with different incomplete_tail and larger charged_bytes.
	pendingRow := *origSeg
	pendingRow.Status = telemetrycontract.TrajectorySegmentStatusPending
	pendingRow.CommittedAt = nil
	pendingRow.ManifestPath = ""
	pendingRow.ManifestState = store.TrajectoryManifestStateUnknown
	pendingRow.IncompleteTail = true
	pendingRow.ChargedBytes = int64(len(origRaw)) + 500
	fs.putSegment(&pendingRow)

	sw := NewSweeper(fs, func() storage.Storage { return localStor }, WithNow(func() time.Time { return now }), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	assert.Equal(t, TickStats{Reconciled: 1}, sw.RunTick(ctx))

	got := fs.getSegment(pendingRow.ID)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusCommitted, got.Status)
	assert.Equal(t, store.TrajectoryManifestStateWritten, got.ManifestState)
	assert.Equal(t, origSeg.ManifestPath, got.ManifestPath)
	assert.False(t, got.IncompleteTail, "reconcile must adopt manifest's incomplete_tail")
	assert.Equal(t, "sess-orig", got.SessionID)
	assert.Equal(t, int64(len(origRaw))+500, got.ChargedBytes, "charged_bytes must be max(existing, M)")
	require.NotNil(t, got.CommittedAt)
	assert.Equal(t, manifestCommittedAt.UTC().Format(time.RFC3339), got.CommittedAt.UTC().Format(time.RFC3339))

	// 2nd tick is a no-op.
	assert.Equal(t, TickStats{}, sw.RunTick(ctx))
}

func TestSweeper_LegacyPendingUnrecoverableObjectOrIdentityMismatch(t *testing.T) {
	ctx := context.Background()
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	fs := newFakeRepairStore()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	// 1. Object bytes do not match manifest M -> unrecoverable, stays pending.
	seg1, attr1, _ := makeCommittedFixture(t, "seg-bad-obj", "agent-1", "run-1", []byte("expected\n"), now, store.TrajectoryManifestStateUnknown)
	wrongComp, _, _ := makeGzipPayload(t, []byte("different-bytes\n"))
	_, err = localStor.Upload(ctx, seg1.ObjectPath, bytes.NewReader(wrongComp), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	require.NoError(t, UploadManifest(ctx, localStor, seg1.ManifestPath, seg1, attr1, nil, now))
	seg1.Status = telemetrycontract.TrajectorySegmentStatusPending
	seg1.CommittedAt = nil
	seg1.ManifestPath = ""
	fs.putSegment(seg1)

	// 2. Manifest identity does not match row's immutable fields -> unrecoverable, stays pending.
	seg2, _, comp2 := makeCommittedFixture(t, "seg-bad-id", "agent-2", "run-2", []byte("good-obj\n"), now, store.TrajectoryManifestStateUnknown)
	_, err = localStor.Upload(ctx, seg2.ObjectPath, bytes.NewReader(comp2), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	wrongAttr := &store.RunAttribution{RunID: "run-other", ProjectID: "proj-1", AgentID: "agent-2"}
	require.NoError(t, UploadManifest(ctx, localStor, seg2.ManifestPath, seg2, wrongAttr, nil, now))
	seg2.Status = telemetrycontract.TrajectorySegmentStatusPending
	seg2.CommittedAt = nil
	seg2.ManifestPath = ""
	fs.putSegment(seg2)

	sw := NewSweeper(fs, func() storage.Storage { return localStor }, WithNow(func() time.Time { return now }), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	assert.Equal(t, TickStats{Unrecoverable: 2}, sw.RunTick(ctx))

	for _, id := range []string{"seg-bad-obj", "seg-bad-id"} {
		got := fs.getSegment(id)
		assert.Equal(t, telemetrycontract.TrajectorySegmentStatusPending, got.Status, "row %s must stay pending", id)
		assert.Equal(t, store.TrajectoryManifestStateUnrecoverable, got.ManifestState, "row %s must be unrecoverable", id)
	}
}

func TestSweeper_LegacyPendingReconcileCASLosesToConcurrentRefreshThenRetries(t *testing.T) {
	ctx := context.Background()
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	fs := newFakeRepairStore()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	seg, attr, comp := makeCommittedFixture(t, "seg-race-1", "agent-1", "run-1", []byte("race-data\n"), now, store.TrajectoryManifestStateUnknown)
	_, err = localStor.Upload(ctx, seg.ObjectPath, bytes.NewReader(comp), storage.UploadOptions{ContentType: "application/gzip"})
	require.NoError(t, err)
	require.NoError(t, UploadManifest(ctx, localStor, seg.ManifestPath, seg, attr, nil, now))

	pending := *seg
	pending.Status = telemetrycontract.TrajectorySegmentStatusPending
	pending.CommittedAt = nil
	pending.ManifestPath = ""
	pending.IncompleteTail = false
	fs.putSegment(&pending)

	// Simulate a concurrent pending refresh flipping IncompleteTail right before CAS.
	fired := false
	fs.onReconcileFn = func(segID string) {
		if !fired {
			fired = true
			fs.mu.Lock()
			fs.segments[segID].IncompleteTail = true
			fs.mu.Unlock()
		}
	}

	sw := NewSweeper(fs, func() storage.Storage { return localStor }, WithNow(func() time.Time { return now }), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	// Tick 1: CAS loses, row stays pending with manifest_state="".
	assert.Equal(t, TickStats{}, sw.RunTick(ctx))
	got1 := fs.getSegment(pending.ID)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusPending, got1.Status)
	assert.Equal(t, store.TrajectoryManifestStateUnknown, got1.ManifestState)

	// Tick 2: retries with updated expectation and succeeds.
	assert.Equal(t, TickStats{Reconciled: 1}, sw.RunTick(ctx))
	got2 := fs.getSegment(pending.ID)
	assert.Equal(t, telemetrycontract.TrajectorySegmentStatusCommitted, got2.Status)
	assert.Equal(t, store.TrajectoryManifestStateWritten, got2.ManifestState)
	assert.False(t, got2.IncompleteTail)
}
