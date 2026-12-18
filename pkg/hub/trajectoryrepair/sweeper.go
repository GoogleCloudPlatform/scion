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
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

const (
	// DefaultIntervalMinutes is the recurring singleton schedule interval.
	DefaultIntervalMinutes = 10
	// DefaultTickTimeout bounds one sweep tick.
	DefaultTickTimeout = 2 * time.Minute
	// DefaultPageSize is the number of candidate rows fetched per page.
	DefaultPageSize = 100
	// DefaultMaxRowsPerTick caps total candidate rows examined per tick.
	DefaultMaxRowsPerTick = 1000
	// DefaultCommitGracePeriod skips recently committed rows whose manifest
	// upload may still be in flight.
	DefaultCommitGracePeriod = 15 * time.Minute
)

// Repair kind labels used in structured logs and metrics.
const (
	KindCommitted     = "committed"
	KindLegacyPending = "legacy_pending"
)

// Repair outcome labels used in structured logs and metrics.
const (
	OutcomeStamped       = "stamped"
	OutcomeRebuilt       = "rebuilt"
	OutcomeReconciled    = "reconciled"
	OutcomeNone          = "none"
	OutcomeUnrecoverable = "unrecoverable"
	OutcomeError         = "error"
)

// Store is the narrow persistence subset required by Sweeper.
type Store interface {
	ListTrajectorySegmentsForManifestRepair(ctx context.Context, afterID string, limit int) ([]*store.TrajectorySegment, error)
	MarkTrajectorySegmentManifestState(ctx context.Context, segmentID, expectedStatus, newState string) (bool, error)
	ReconcileTrajectorySegmentToManifest(ctx context.Context, segmentID string, expect store.TrajectorySegmentCommitExpectation, reconcile store.TrajectorySegmentManifestReconcile) (bool, error)
	GetRunAttribution(ctx context.Context, runID string) (*store.RunAttribution, error)
	GetAgent(ctx context.Context, id string) (*store.Agent, error)
}

// TickStats summarizes the outcomes of a single RunTick invocation.
type TickStats struct {
	Stamped       int
	Rebuilt       int
	Reconciled    int
	None          int
	Unrecoverable int
	Error         int
}

func (ts TickStats) total() int {
	return ts.Stamped + ts.Rebuilt + ts.Reconciled + ts.None + ts.Unrecoverable + ts.Error
}

// Sweeper repairs missing manifests for committed trajectory segments and
// reconciles legacy pending rows in bounded background ticks.
type Sweeper struct {
	store             Store
	storageFn         func() storage.Storage
	now               func() time.Time
	logger            *slog.Logger
	pageSize          int
	maxRowsPerTick    int
	commitGracePeriod time.Duration

	mu      sync.Mutex
	cursor  string
	metrics Metrics
}

// Option configures a Sweeper.
type Option func(*Sweeper)

// WithNow overrides the clock used for commit grace-period checks.
func WithNow(fn func() time.Time) Option {
	return func(s *Sweeper) {
		if fn != nil {
			s.now = fn
		}
	}
}

// WithLogger overrides the slog.Logger used for per-row and tick summary logs.
func WithLogger(l *slog.Logger) Option {
	return func(s *Sweeper) {
		if l != nil {
			s.logger = l
		}
	}
}

// WithPageSize overrides the candidate query page size (default 100).
func WithPageSize(n int) Option {
	return func(s *Sweeper) {
		if n > 0 {
			s.pageSize = n
		}
	}
}

// WithMaxRowsPerTick overrides the per-tick candidate cap (default 1000).
func WithMaxRowsPerTick(n int) Option {
	return func(s *Sweeper) {
		if n > 0 {
			s.maxRowsPerTick = n
		}
	}
}

// WithCommitGracePeriod overrides the minimum age of committed_at before the
// sweeper repairs a committed row (default 15m).
func WithCommitGracePeriod(d time.Duration) Option {
	return func(s *Sweeper) {
		if d >= 0 {
			s.commitGracePeriod = d
		}
	}
}

// WithMetrics installs a Metrics recorder on the Sweeper.
func WithMetrics(m Metrics) Option {
	return func(s *Sweeper) {
		s.metrics = m
	}
}

// SetMetrics installs or replaces the Metrics recorder on the Sweeper.
func (s *Sweeper) SetMetrics(m Metrics) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.metrics = m
	s.mu.Unlock()
}

// NewSweeper creates a new trajectory segment manifest repair Sweeper.
func NewSweeper(st Store, storageFn func() storage.Storage, opts ...Option) *Sweeper {
	s := &Sweeper{
		store:             st,
		storageFn:         storageFn,
		now:               time.Now,
		logger:            slog.Default(),
		pageSize:          DefaultPageSize,
		maxRowsPerTick:    DefaultMaxRowsPerTick,
		commitGracePeriod: DefaultCommitGracePeriod,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// RunTick executes one bounded repair pass, resuming from the per-process
// keyset cursor and wrapping to the beginning at the end of the candidate set.
// Does nothing when hub storage is not configured.
func (s *Sweeper) RunTick(ctx context.Context) TickStats {
	var stats TickStats
	if s == nil || s.store == nil || s.storageFn == nil {
		return stats
	}
	stor := s.storageFn()
	if stor == nil {
		return stats
	}

	s.mu.Lock()
	cursor := s.cursor
	s.mu.Unlock()

	now := s.now().UTC()
	processed := 0
	wrapped := false

	for processed < s.maxRowsPerTick && ctx.Err() == nil {
		limit := s.pageSize
		if rem := s.maxRowsPerTick - processed; rem < limit {
			limit = rem
		}
		rows, err := s.store.ListTrajectorySegmentsForManifestRepair(ctx, cursor, limit)
		if err != nil {
			s.logger.ErrorContext(ctx, "trajectory manifest repair: list candidates failed", "cursor", cursor, "error", err)
			stats.Error++
			break
		}
		if len(rows) == 0 {
			if cursor != "" && !wrapped {
				cursor = ""
				wrapped = true
				continue
			}
			cursor = ""
			break
		}
		for _, seg := range rows {
			if ctx.Err() != nil {
				break
			}
			cursor = seg.ID
			processed++
			s.processSegment(ctx, stor, seg, now, &stats)
		}
		if len(rows) < limit {
			cursor = ""
			break
		}
	}

	s.mu.Lock()
	s.cursor = cursor
	s.mu.Unlock()

	if stats.total() > 0 {
		s.logger.InfoContext(ctx, "trajectory manifest repair tick summary",
			"stamped", stats.Stamped,
			"rebuilt", stats.Rebuilt,
			"reconciled", stats.Reconciled,
			"none", stats.None,
			"unrecoverable", stats.Unrecoverable,
			"errored", stats.Error,
		)
	}
	return stats
}

func (s *Sweeper) processSegment(ctx context.Context, stor storage.Storage, seg *store.TrajectorySegment, now time.Time, stats *TickStats) {
	switch seg.Status {
	case telemetrycontract.TrajectorySegmentStatusCommitted:
		s.processCommitted(ctx, stor, seg, now, stats)
	case telemetrycontract.TrajectorySegmentStatusPending:
		s.processLegacyPending(ctx, stor, seg, stats)
	}
}

func (s *Sweeper) processLegacyPending(ctx context.Context, stor storage.Storage, seg *store.TrajectorySegment, stats *TickStats) {
	manifestPath := seg.ManifestPath
	if manifestPath == "" {
		manifestPath = telemetrycontract.TrajectoryRawManifestPath(seg.ObjectPath)
	}

	exists, err := stor.Exists(ctx, manifestPath)
	if err != nil {
		s.recordOutcome(ctx, seg, KindLegacyPending, OutcomeError, "storage_exists_error", err, stats)
		return
	}
	if !exists {
		updated, merr := s.store.MarkTrajectorySegmentManifestState(ctx, seg.ID, telemetrycontract.TrajectorySegmentStatusPending, store.TrajectoryManifestStateNone)
		if merr != nil {
			s.recordOutcome(ctx, seg, KindLegacyPending, OutcomeError, "store_mark_error", merr, stats)
			return
		}
		if updated {
			s.recordOutcome(ctx, seg, KindLegacyPending, OutcomeNone, "no_manifest", nil, stats)
		}
		return
	}

	m, err := DownloadAndParseManifest(ctx, stor, manifestPath)
	if err != nil {
		if errors.Is(err, ErrObjectConflict) {
			s.markPendingUnrecoverable(ctx, seg, "manifest_invalid", stats)
			return
		}
		s.recordOutcome(ctx, seg, KindLegacyPending, OutcomeError, "manifest_download_error", err, stats)
		return
	}

	// Verify manifest identity matches the pending row's immutable fields.
	if m.ProjectID != seg.ProjectID ||
		m.AgentID != seg.AgentID ||
		m.RunID != seg.RunID ||
		m.Harness != seg.Harness ||
		m.NativeRelativePath != seg.NativeRelativePath ||
		m.ArtifactKind != seg.ArtifactKind ||
		m.Generation != seg.Generation ||
		m.ByteStart != seg.ByteStart ||
		m.ObjectPath != seg.ObjectPath ||
		m.ByteEnd <= m.ByteStart ||
		m.CompressedSize <= 0 ||
		m.RawSHA256 == "" ||
		m.CompressedSHA256 == "" {
		s.markPendingUnrecoverable(ctx, seg, "manifest_identity_mismatch", stats)
		return
	}

	// Verify stored object bytes against M's content fields (full re-hash).
	verifySeg := *seg
	verifySeg.ByteEnd = m.ByteEnd
	verifySeg.RawSHA256 = m.RawSHA256
	verifySeg.CompressedSize = m.CompressedSize
	verifySeg.CompressedSHA256 = m.CompressedSHA256
	if err := VerifyStoredSegment(ctx, stor, &verifySeg); err != nil {
		if errors.Is(err, ErrObjectNotFound) {
			s.markPendingUnrecoverable(ctx, seg, "object_missing", stats)
			return
		}
		if errors.Is(err, ErrObjectConflict) {
			s.markPendingUnrecoverable(ctx, seg, "object_mismatch", stats)
			return
		}
		s.recordOutcome(ctx, seg, KindLegacyPending, OutcomeError, "object_verify_error", err, stats)
		return
	}

	committedAt := seg.CreatedAt.UTC().Truncate(time.Microsecond)
	if m.CommittedAt != "" {
		if ts, perr := time.Parse(time.RFC3339, m.CommittedAt); perr == nil {
			committedAt = ts.UTC().Truncate(time.Microsecond)
		}
	}

	existingCharge := max(seg.ChargedBytes, seg.ByteEnd-seg.ByteStart, seg.CompressedSize)
	manifestCharge := max(m.ByteEnd-m.ByteStart, m.CompressedSize)
	chargedBytes := max(existingCharge, manifestCharge)

	expect := store.TrajectorySegmentCommitExpectation{
		ByteEnd:          seg.ByteEnd,
		RawSHA256:        seg.RawSHA256,
		CompressedSize:   seg.CompressedSize,
		CompressedSHA256: seg.CompressedSHA256,
		IncompleteTail:   seg.IncompleteTail,
		SessionID:        seg.SessionID,
		ArtifactSize:     copyOptionalInt64(seg.ArtifactSize),
		ArtifactSHA256:   seg.ArtifactSHA256,
		SnapshotMethod:   seg.SnapshotMethod,
	}
	reconcile := store.TrajectorySegmentManifestReconcile{
		ByteEnd:          m.ByteEnd,
		RawSHA256:        m.RawSHA256,
		CompressedSize:   m.CompressedSize,
		ChargedBytes:     chargedBytes,
		CompressedSHA256: m.CompressedSHA256,
		IncompleteTail:   m.IncompleteTail,
		SessionID:        m.SessionID,
		ArtifactSize:     copyOptionalInt64(m.ArtifactSize),
		ArtifactSHA256:   m.ArtifactSHA256,
		SnapshotMethod:   m.SnapshotMethod,
		ManifestPath:     manifestPath,
		CommittedAt:      committedAt,
	}

	reconciled, err := s.store.ReconcileTrajectorySegmentToManifest(ctx, seg.ID, expect, reconcile)
	if err != nil {
		s.recordOutcome(ctx, seg, KindLegacyPending, OutcomeError, "store_reconcile_error", err, stats)
		return
	}
	if reconciled {
		s.recordOutcome(ctx, seg, KindLegacyPending, OutcomeReconciled, "manifest_reconciled", nil, stats)
	}
}

func (s *Sweeper) markPendingUnrecoverable(ctx context.Context, seg *store.TrajectorySegment, reason string, stats *TickStats) {
	updated, err := s.store.MarkTrajectorySegmentManifestState(ctx, seg.ID, telemetrycontract.TrajectorySegmentStatusPending, store.TrajectoryManifestStateUnrecoverable)
	if err != nil {
		s.recordOutcome(ctx, seg, KindLegacyPending, OutcomeError, "store_mark_error", err, stats)
		return
	}
	if updated {
		s.recordOutcome(ctx, seg, KindLegacyPending, OutcomeUnrecoverable, reason, nil, stats)
	}
}

func (s *Sweeper) processCommitted(ctx context.Context, stor storage.Storage, seg *store.TrajectorySegment, now time.Time, stats *TickStats) {
	if seg.CommittedAt != nil && now.Sub(*seg.CommittedAt) < s.commitGracePeriod {
		return
	}

	manifestPath := seg.ManifestPath
	if manifestPath == "" {
		manifestPath = telemetrycontract.TrajectoryRawManifestPath(seg.ObjectPath)
	}

	// Rule 1: Exists(manifest) -> written (backfill stamp).
	exists, err := stor.Exists(ctx, manifestPath)
	if err != nil {
		s.recordOutcome(ctx, seg, KindCommitted, OutcomeError, "storage_exists_error", err, stats)
		return
	}
	if exists {
		updated, merr := s.store.MarkTrajectorySegmentManifestState(ctx, seg.ID, telemetrycontract.TrajectorySegmentStatusCommitted, store.TrajectoryManifestStateWritten)
		if merr != nil {
			s.recordOutcome(ctx, seg, KindCommitted, OutcomeError, "store_mark_error", merr, stats)
			return
		}
		if updated {
			s.recordOutcome(ctx, seg, KindCommitted, OutcomeStamped, "manifest_exists", nil, stats)
		}
		return
	}

	// Rule 2: GetObject(object_path). Not found or size mismatch -> unrecoverable.
	obj, err := stor.GetObject(ctx, seg.ObjectPath)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			s.markCommittedUnrecoverable(ctx, seg, "object_missing", stats)
			return
		}
		s.recordOutcome(ctx, seg, KindCommitted, OutcomeError, "storage_stat_error", err, stats)
		return
	}
	if obj.Size != seg.CompressedSize {
		s.markCommittedUnrecoverable(ctx, seg, "object_mismatch", stats)
		return
	}

	// Rule 3: GetRunAttribution(run_id). Not found or agent_id mismatch -> unrecoverable.
	attr, err := s.store.GetRunAttribution(ctx, seg.RunID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.markCommittedUnrecoverable(ctx, seg, "attribution_missing", stats)
			return
		}
		s.recordOutcome(ctx, seg, KindCommitted, OutcomeError, "store_attribution_error", err, stats)
		return
	}
	if attr == nil || attr.AgentID != seg.AgentID {
		s.markCommittedUnrecoverable(ctx, seg, "attribution_missing", stats)
		return
	}

	// Rule 4: GetAgent (includes soft-deleted rows). If purged, rebuild with agent=nil.
	agent, err := s.store.GetAgent(ctx, seg.AgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			agent = nil
		} else {
			s.recordOutcome(ctx, seg, KindCommitted, OutcomeError, "store_agent_error", err, stats)
			return
		}
	}

	// Rule 5: Upload with IfGenerationMatch=0 and committed_at from the row.
	committedAt := seg.CreatedAt.UTC().Truncate(time.Microsecond)
	if seg.CommittedAt != nil && !seg.CommittedAt.IsZero() {
		committedAt = seg.CommittedAt.UTC().Truncate(time.Microsecond)
	}
	if err := UploadManifest(ctx, stor, manifestPath, seg, attr, agent, committedAt); err != nil {
		if errors.Is(err, ErrObjectConflict) {
			s.markCommittedUnrecoverable(ctx, seg, "manifest_conflict", stats)
			return
		}
		s.recordOutcome(ctx, seg, KindCommitted, OutcomeError, "manifest_upload_error", err, stats)
		return
	}

	updated, merr := s.store.MarkTrajectorySegmentManifestState(ctx, seg.ID, telemetrycontract.TrajectorySegmentStatusCommitted, store.TrajectoryManifestStateWritten)
	if merr != nil {
		s.recordOutcome(ctx, seg, KindCommitted, OutcomeError, "store_mark_error", merr, stats)
		return
	}
	if updated {
		s.recordOutcome(ctx, seg, KindCommitted, OutcomeRebuilt, "manifest_uploaded", nil, stats)
	}
}

func (s *Sweeper) markCommittedUnrecoverable(ctx context.Context, seg *store.TrajectorySegment, reason string, stats *TickStats) {
	updated, err := s.store.MarkTrajectorySegmentManifestState(ctx, seg.ID, telemetrycontract.TrajectorySegmentStatusCommitted, store.TrajectoryManifestStateUnrecoverable)
	if err != nil {
		s.recordOutcome(ctx, seg, KindCommitted, OutcomeError, "store_mark_error", err, stats)
		return
	}
	if updated {
		s.recordOutcome(ctx, seg, KindCommitted, OutcomeUnrecoverable, reason, nil, stats)
	}
}

func (s *Sweeper) recordOutcome(ctx context.Context, seg *store.TrajectorySegment, kind, outcome, reason string, err error, stats *TickStats) {
	switch outcome {
	case OutcomeStamped:
		stats.Stamped++
	case OutcomeRebuilt:
		stats.Rebuilt++
	case OutcomeReconciled:
		stats.Reconciled++
	case OutcomeNone:
		stats.None++
	case OutcomeUnrecoverable:
		stats.Unrecoverable++
	case OutcomeError:
		stats.Error++
	}

	s.mu.Lock()
	m := s.metrics
	s.mu.Unlock()
	if m != nil {
		m.RecordRepair(ctx, kind, outcome)
	}

	if outcome == OutcomeError || err != nil {
		s.logger.WarnContext(ctx, "trajectory manifest repair",
			"segment_id", seg.ID,
			"agent_id", seg.AgentID,
			"run_id", seg.RunID,
			"kind", kind,
			"outcome", outcome,
			"reason", reason,
			"error", err,
		)
		return
	}
	s.logger.InfoContext(ctx, "trajectory manifest repair",
		"segment_id", seg.ID,
		"agent_id", seg.AgentID,
		"run_id", seg.RunID,
		"kind", kind,
		"outcome", outcome,
		"reason", reason,
	)
}
