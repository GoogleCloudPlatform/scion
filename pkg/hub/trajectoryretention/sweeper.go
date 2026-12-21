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

package trajectoryretention

import (
	"context"
	"log/slog"
	"time"
)

const (
	// DefaultIntervalMinutes is the recurring singleton schedule interval.
	DefaultIntervalMinutes = 60
	// DefaultTickTimeout bounds one hourly sweep tick safely below the
	// scheduler's per-tick handler timeout.
	DefaultTickTimeout = 45 * time.Second
	// DefaultRetentionDays is the default retention window for confirmed
	// trajectory_segments and trajectory_harvests rows after upload
	// confirmation.
	DefaultRetentionDays = 30
	// DefaultRetentionWindow is DefaultRetentionDays expressed as a duration.
	DefaultRetentionWindow = DefaultRetentionDays * 24 * time.Hour
	// DefaultBatchSize bounds rows deleted per store transaction.
	DefaultBatchSize = 500
	// DefaultMaxBatchesPerTick caps batches per table in one tick (500 * 20 =
	// 10,000 rows per table per hourly tick).
	DefaultMaxBatchesPerTick = 20
	// DefaultBatchYield pauses briefly between consecutive full batches to
	// avoid monopolizing DB connections or locks.
	DefaultBatchYield = 10 * time.Millisecond
)

// Store is the narrow persistence subset required by Sweeper.
type Store interface {
	SweepTrajectorySegmentsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
	SweepTrajectoryHarvestsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
}

// TickStats summarizes one RunTick execution.
type TickStats struct {
	SegmentsDeleted int64
	SegmentBatches  int
	SegmentsDrained bool
	HarvestsDeleted int64
	HarvestBatches  int
	HarvestsDrained bool
	Cutoff          time.Time
	SegmentErr      error
	HarvestErr      error
}

// Sweeper periodically purges confirmed trajectory_segments and
// trajectory_harvests rows older than the configured retention window in
// bounded batches. Unconfirmed, pending, failed, and unrecoverable rows are
// preserved by the store predicates regardless of age.
type Sweeper struct {
	store             Store
	now               func() time.Time
	logger            *slog.Logger
	retentionWindow   time.Duration
	batchSize         int
	maxBatchesPerTick int
	batchYield        time.Duration
}

// Option configures a Sweeper.
type Option func(*Sweeper)

// WithNow overrides the clock used to compute the retention cutoff.
func WithNow(fn func() time.Time) Option {
	return func(s *Sweeper) {
		if fn != nil {
			s.now = fn
		}
	}
}

// WithLogger overrides the slog.Logger used for tick summaries and errors.
func WithLogger(l *slog.Logger) Option {
	return func(s *Sweeper) {
		if l != nil {
			s.logger = l
		}
	}
}

// WithRetentionWindow overrides how long confirmed rows are retained before
// deletion. A non-positive duration disables deletion (RunTick becomes a no-op).
func WithRetentionWindow(d time.Duration) Option {
	return func(s *Sweeper) {
		s.retentionWindow = d
	}
}

// WithBatchSize overrides the per-transaction row delete limit (default 500).
func WithBatchSize(n int) Option {
	return func(s *Sweeper) {
		if n > 0 {
			s.batchSize = n
		}
	}
}

// WithMaxBatchesPerTick overrides the maximum batches per table per tick
// (default 20).
func WithMaxBatchesPerTick(n int) Option {
	return func(s *Sweeper) {
		if n > 0 {
			s.maxBatchesPerTick = n
		}
	}
}

// WithBatchYield overrides the pause between consecutive full batches
// (default 10ms). A non-positive duration disables yielding.
func WithBatchYield(d time.Duration) Option {
	return func(s *Sweeper) {
		s.batchYield = d
	}
}

// NewSweeper constructs a trajectory retention Sweeper with defaults.
func NewSweeper(st Store, opts ...Option) *Sweeper {
	s := &Sweeper{
		store:             st,
		now:               time.Now,
		logger:            slog.Default(),
		retentionWindow:   DefaultRetentionWindow,
		batchSize:         DefaultBatchSize,
		maxBatchesPerTick: DefaultMaxBatchesPerTick,
		batchYield:        DefaultBatchYield,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// RunTick executes one bounded retention pass: committed+written
// trajectory_segments older than the retention window are swept first, followed
// by confirmed trajectory_harvests whose segments have been cleared.
func (s *Sweeper) RunTick(ctx context.Context) TickStats {
	var stats TickStats
	if s == nil || s.store == nil || s.retentionWindow <= 0 {
		return stats
	}

	cutoff := s.now().UTC().Add(-s.retentionWindow)
	stats.Cutoff = cutoff

	stats.SegmentsDeleted, stats.SegmentBatches, stats.SegmentsDrained, stats.SegmentErr =
		s.sweepTable(ctx, cutoff, s.store.SweepTrajectorySegmentsBatch)

	if ctx.Err() == nil {
		stats.HarvestsDeleted, stats.HarvestBatches, stats.HarvestsDrained, stats.HarvestErr =
			s.sweepTable(ctx, cutoff, s.store.SweepTrajectoryHarvestsBatch)
	}

	if stats.SegmentErr != nil || stats.HarvestErr != nil {
		s.logger.WarnContext(ctx, "trajectory retention sweep tick completed with errors",
			"cutoff", cutoff.Format(time.RFC3339),
			"segments_deleted", stats.SegmentsDeleted,
			"segment_batches", stats.SegmentBatches,
			"segments_drained", stats.SegmentsDrained,
			"segment_error", stats.SegmentErr,
			"harvests_deleted", stats.HarvestsDeleted,
			"harvest_batches", stats.HarvestBatches,
			"harvests_drained", stats.HarvestsDrained,
			"harvest_error", stats.HarvestErr,
		)
	} else if stats.SegmentsDeleted > 0 || stats.HarvestsDeleted > 0 {
		s.logger.InfoContext(ctx, "trajectory retention sweep tick completed",
			"cutoff", cutoff.Format(time.RFC3339),
			"segments_deleted", stats.SegmentsDeleted,
			"segment_batches", stats.SegmentBatches,
			"segments_drained", stats.SegmentsDrained,
			"harvests_deleted", stats.HarvestsDeleted,
			"harvest_batches", stats.HarvestBatches,
			"harvests_drained", stats.HarvestsDrained,
		)
	}

	return stats
}

func (s *Sweeper) sweepTable(
	ctx context.Context,
	cutoff time.Time,
	fn func(ctx context.Context, cutoff time.Time, batchSize int) (int64, error),
) (deleted int64, batches int, drained bool, err error) {
	for batches < s.maxBatchesPerTick {
		if ctx.Err() != nil {
			return deleted, batches, false, ctx.Err()
		}
		n, serr := fn(ctx, cutoff, s.batchSize)
		if serr != nil {
			return deleted, batches, false, serr
		}
		deleted += n
		batches++
		if n < int64(s.batchSize) {
			return deleted, batches, true, nil
		}
		if batches < s.maxBatchesPerTick && s.batchYield > 0 {
			timer := time.NewTimer(s.batchYield)
			select {
			case <-ctx.Done():
				timer.Stop()
				return deleted, batches, false, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return deleted, batches, false, nil
}
