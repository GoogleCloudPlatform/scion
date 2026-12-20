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

// Package retention implements periodic bounded-batch retention sweepers for
// Hub database tables.
package retention

import (
	"context"
	"log/slog"
	"time"
)

const (
	// LowVolumeJobName is the scheduler job name for the low-volume table
	// retention sweeper.
	LowVolumeJobName = "low-volume-retention"

	// LowVolumeSweepIntervalMinutes is how often the low-volume retention
	// singleton runs.
	LowVolumeSweepIntervalMinutes = 60

	// DefaultCommandRunRetention is how long terminal command_runs rows
	// (succeeded, failed, unknown, not_started) are retained after finished_at.
	DefaultCommandRunRetention = 30 * 24 * time.Hour

	// DefaultCommandRequestRetention is how long terminal command_requests rows
	// (approved, replaced, withdrawn, dismissed, expired) are retained after
	// resolved_at (once any associated command_runs row has been purged).
	DefaultCommandRequestRetention = 30 * 24 * time.Hour

	// DefaultArtifactEventRetention is how long append-only artifact_event
	// audit rows are retained after their event timestamp (at).
	DefaultArtifactEventRetention = 90 * 24 * time.Hour

	// DefaultBrokerDispatchRetention is how long terminal broker_dispatch rows
	// (done, failed) are retained after updated_at.
	DefaultBrokerDispatchRetention = 7 * 24 * time.Hour

	// DefaultBatchSize is the maximum number of rows deleted per store call.
	DefaultBatchSize = 500

	// DefaultMaxBatchesPerTable bounds the number of batches executed per table
	// during a single hourly pass so one large backlog cannot monopolize the DB.
	DefaultMaxBatchesPerTable = 20

	// LowVolumePassTimeout bounds one full low-volume retention sweep pass.
	LowVolumePassTimeout = 2 * time.Minute
)

// LowVolumeStore is the narrow hub-store subset needed by the low-volume
// retention sweeper.
type LowVolumeStore interface {
	PurgeOldCommandRuns(ctx context.Context, before time.Time, limit int) (int, error)
	PurgeOldCommandRequests(ctx context.Context, before time.Time, limit int) (int, error)
	PurgeTerminalBrokerDispatches(ctx context.Context, before time.Time, limit int) (int, error)
}

// ArtifactEventPurger is the narrow artifact-store subset needed to purge old
// artifact_event audit rows.
type ArtifactEventPurger interface {
	PurgeArtifactEvents(ctx context.Context, before time.Time, limit int) (int, error)
}

// LowVolumeConfig configures retention windows and batching for a
// LowVolumeSweeper. Zero fields fall back to package defaults.
type LowVolumeConfig struct {
	CommandRunRetention     time.Duration
	CommandRequestRetention time.Duration
	ArtifactEventRetention  time.Duration
	BrokerDispatchRetention time.Duration
	BatchSize               int
	MaxBatchesPerTable      int
	PassTimeout             time.Duration
}

func (c LowVolumeConfig) withDefaults() LowVolumeConfig {
	if c.CommandRunRetention <= 0 {
		c.CommandRunRetention = DefaultCommandRunRetention
	}
	if c.CommandRequestRetention <= 0 {
		c.CommandRequestRetention = DefaultCommandRequestRetention
	}
	if c.ArtifactEventRetention <= 0 {
		c.ArtifactEventRetention = DefaultArtifactEventRetention
	}
	if c.BrokerDispatchRetention <= 0 {
		c.BrokerDispatchRetention = DefaultBrokerDispatchRetention
	}
	if c.BatchSize <= 0 {
		c.BatchSize = DefaultBatchSize
	}
	if c.MaxBatchesPerTable <= 0 {
		c.MaxBatchesPerTable = DefaultMaxBatchesPerTable
	}
	if c.PassTimeout <= 0 {
		c.PassTimeout = LowVolumePassTimeout
	}
	return c
}

// LowVolumeDeps supplies dependencies for NewLowVolumeSweeper / NewLowVolumeHandler.
type LowVolumeDeps struct {
	Store         LowVolumeStore
	ArtifactStore func() ArtifactEventPurger
	Now           func() time.Time
	Logger        *slog.Logger
	Config        LowVolumeConfig
}

// LowVolumeResult reports the number of rows deleted per table in one sweep pass.
type LowVolumeResult struct {
	CommandRuns      int
	CommandRequests  int
	ArtifactEvents   int
	BrokerDispatches int
}

// LowVolumeSweeper purges past-retention terminal/audit rows from low-volume
// Hub DB tables in bounded batches.
type LowVolumeSweeper struct {
	store         LowVolumeStore
	artifactStore func() ArtifactEventPurger
	now           func() time.Time
	logger        *slog.Logger
	cfg           LowVolumeConfig
}

// NewLowVolumeSweeper constructs a LowVolumeSweeper with defaults applied.
func NewLowVolumeSweeper(deps LowVolumeDeps) *LowVolumeSweeper {
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &LowVolumeSweeper{
		store:         deps.Store,
		artifactStore: deps.ArtifactStore,
		now:           nowFn,
		logger:        logger,
		cfg:           deps.Config.withDefaults(),
	}
}

// NewLowVolumeHandler returns a scheduler callback suitable for
// RegisterRecurringSingleton.
func NewLowVolumeHandler(deps LowVolumeDeps) func(ctx context.Context) {
	sweeper := NewLowVolumeSweeper(deps)
	return func(ctx context.Context) {
		sweeper.SweepOnce(ctx)
	}
}

// SweepOnce runs one bounded pass across command_runs, command_requests,
// artifact_event, and broker_dispatch. Command runs are purged before command
// requests so newly orphaned terminal command requests can be reclaimed in the
// same pass. A failure in one table is logged and does not prevent the other
// tables from sweeping.
func (s *LowVolumeSweeper) SweepOnce(ctx context.Context) LowVolumeResult {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.PassTimeout)
	defer cancel()

	now := s.now().UTC()
	var res LowVolumeResult

	if s.store != nil {
		res.CommandRuns = s.drainTable(ctx, "command_runs", func(ctx context.Context, limit int) (int, error) {
			return s.store.PurgeOldCommandRuns(ctx, now.Add(-s.cfg.CommandRunRetention), limit)
		})
		res.CommandRequests = s.drainTable(ctx, "command_requests", func(ctx context.Context, limit int) (int, error) {
			return s.store.PurgeOldCommandRequests(ctx, now.Add(-s.cfg.CommandRequestRetention), limit)
		})
		res.BrokerDispatches = s.drainTable(ctx, "broker_dispatch", func(ctx context.Context, limit int) (int, error) {
			return s.store.PurgeTerminalBrokerDispatches(ctx, now.Add(-s.cfg.BrokerDispatchRetention), limit)
		})
	}

	if s.artifactStore != nil {
		if ast := s.artifactStore(); ast != nil {
			res.ArtifactEvents = s.drainTable(ctx, "artifact_event", func(ctx context.Context, limit int) (int, error) {
				return ast.PurgeArtifactEvents(ctx, now.Add(-s.cfg.ArtifactEventRetention), limit)
			})
		}
	}

	if res.CommandRuns > 0 || res.CommandRequests > 0 || res.ArtifactEvents > 0 || res.BrokerDispatches > 0 {
		s.logger.Info("low-volume-retention: purged rows",
			"command_runs", res.CommandRuns,
			"command_requests", res.CommandRequests,
			"artifact_events", res.ArtifactEvents,
			"broker_dispatches", res.BrokerDispatches,
		)
	}
	return res
}

func (s *LowVolumeSweeper) drainTable(ctx context.Context, table string, purge func(ctx context.Context, limit int) (int, error)) int {
	total := 0
	for i := 0; i < s.cfg.MaxBatchesPerTable && ctx.Err() == nil; i++ {
		n, err := purge(ctx, s.cfg.BatchSize)
		if err != nil {
			s.logger.Warn("low-volume-retention: purge failed", "table", table, "error", err)
			break
		}
		total += n
		if n < s.cfg.BatchSize {
			break
		}
	}
	return total
}
