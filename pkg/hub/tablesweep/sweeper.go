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

// Package tablesweep runs bounded periodic retention sweeps for Hub DB tables
// whose rows accumulate without a live-object delete path:
//   - agent_service_account_assignments (inactive rows past retention, excluding
//     live soft-deleted agents and in-flight reincarnations)
//   - usage_reservations (released rows past retention)
//   - agent_session_metrics (converted rows past retention; never deletes
//     unconverted rows or rows on agent deletion)
//   - delegation_edges (bottom-up leaf pruning of inactive terminal agent edges
//     past retention, preserving transitive descendant bridges and adoption links)
package tablesweep

import (
	"context"
	"log/slog"
	"time"
)

const (
	// JobName is the Scheduler recurring-singleton name for this sweeper.
	JobName = "table-retention-sweep"

	// SweepIntervalMinutes is the default hourly cadence of the sweeper.
	SweepIntervalMinutes = 60

	// DefaultSAAssignmentRetention is the retention window for deactivated
	// agent_service_account_assignments rows.
	DefaultSAAssignmentRetention = 30 * 24 * time.Hour

	// DefaultUsageReservationRetention is the retention window for released
	// usage_reservations rows.
	DefaultUsageReservationRetention = 7 * 24 * time.Hour

	// DefaultSessionMetricsRetentionDays is the fallback retention window (in
	// days) for converted agent_session_metrics rows when no telemetry
	// retention provider is configured. Aligns with DailyRollupsDays (365d).
	DefaultSessionMetricsRetentionDays = 365

	// DefaultDelegationEdgeRetention is the retention window for inactive
	// terminal leaf delegation_edges rows.
	DefaultDelegationEdgeRetention = 30 * 24 * time.Hour

	// DefaultBatchSize bounds each DELETE statement per table.
	DefaultBatchSize = 500

	// DefaultMaxBatchesPerTick bounds the number of batches deleted per table
	// on a single hourly tick so large backlogs drain smoothly without holding
	// database resources indefinitely.
	DefaultMaxBatchesPerTick = 20
)

// Store is the narrow persistence contract required by the table retention
// sweeper. It is satisfied by store.Store.
type Store interface {
	PurgeInactiveAgentServiceAccountAssignments(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
	PurgeReleasedUsageReservations(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
	PurgeConvertedAgentSessionMetrics(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
	PurgeInactiveDelegationEdges(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
}

// Config configures retention windows and batch bounds for the sweeper. Zero
// values fall back to the package defaults (except SessionMetricsRetentionDays
// returning 0, which explicitly disables agent_session_metrics deletion to
// honor telemetry.retention unlimited mode).
type Config struct {
	SAAssignmentRetention       time.Duration
	UsageReservationRetention   time.Duration
	DelegationEdgeRetention     time.Duration
	SessionMetricsRetentionDays func() int
	BatchSize                   int
	MaxBatchesPerTick           int
}

// TickResult summarizes one execution of RunTick across all four tables.
type TickResult struct {
	SAAssignmentsDeleted     int64
	UsageReservationsDeleted int64
	SessionMetricsDeleted    int64
	DelegationEdgesDeleted   int64
	Errors                   int
}

// TotalDeleted returns the sum of deleted rows across all four tables.
func (r TickResult) TotalDeleted() int64 {
	return r.SAAssignmentsDeleted +
		r.UsageReservationsDeleted +
		r.SessionMetricsDeleted +
		r.DelegationEdgesDeleted
}

// NewHandler returns a recurring singleton handler suitable for registration
// with Scheduler.RegisterRecurringSingleton under store.LockTableRetentionSweep.
func NewHandler(st Store, clock func() time.Time, cfg Config) func(ctx context.Context) {
	if clock == nil {
		clock = time.Now
	}
	return func(ctx context.Context) {
		if st == nil {
			return
		}
		res := RunTick(ctx, st, clock(), cfg)
		if res.TotalDeleted() > 0 {
			slog.InfoContext(ctx, "table retention sweep completed",
				"sa_assignments_deleted", res.SAAssignmentsDeleted,
				"usage_reservations_deleted", res.UsageReservationsDeleted,
				"session_metrics_deleted", res.SessionMetricsDeleted,
				"delegation_edges_deleted", res.DelegationEdgesDeleted,
				"errors", res.Errors,
			)
		}
	}
}

// RunTick executes one bounded retention sweep across all four tables. An error
// on one table is logged and counted in TickResult.Errors without skipping the
// remaining tables.
func RunTick(ctx context.Context, st Store, now time.Time, cfg Config) TickResult {
	var res TickResult
	if st == nil {
		return res
	}
	nowUTC := now.UTC()

	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	maxBatches := cfg.MaxBatchesPerTick
	if maxBatches <= 0 {
		maxBatches = DefaultMaxBatchesPerTick
	}

	saRetention := cfg.SAAssignmentRetention
	if saRetention <= 0 {
		saRetention = DefaultSAAssignmentRetention
	}
	if n, err := drainTable(ctx, batchSize, maxBatches, func(ctx context.Context, limit int) (int64, error) {
		return st.PurgeInactiveAgentServiceAccountAssignments(ctx, nowUTC.Add(-saRetention), limit)
	}); err != nil {
		res.Errors++
		slog.ErrorContext(ctx, "table retention sweep: agent_service_account_assignments failed", "error", err)
	} else {
		res.SAAssignmentsDeleted = n
	}

	resRetention := cfg.UsageReservationRetention
	if resRetention <= 0 {
		resRetention = DefaultUsageReservationRetention
	}
	if n, err := drainTable(ctx, batchSize, maxBatches, func(ctx context.Context, limit int) (int64, error) {
		return st.PurgeReleasedUsageReservations(ctx, nowUTC.Add(-resRetention), limit)
	}); err != nil {
		res.Errors++
		slog.ErrorContext(ctx, "table retention sweep: usage_reservations failed", "error", err)
	} else {
		res.UsageReservationsDeleted = n
	}

	sessionDays := DefaultSessionMetricsRetentionDays
	if cfg.SessionMetricsRetentionDays != nil {
		sessionDays = cfg.SessionMetricsRetentionDays()
	}
	if sessionDays > 0 {
		cutoff := nowUTC.AddDate(0, 0, -sessionDays)
		if n, err := drainTable(ctx, batchSize, maxBatches, func(ctx context.Context, limit int) (int64, error) {
			return st.PurgeConvertedAgentSessionMetrics(ctx, cutoff, limit)
		}); err != nil {
			res.Errors++
			slog.ErrorContext(ctx, "table retention sweep: agent_session_metrics failed", "error", err)
		} else {
			res.SessionMetricsDeleted = n
		}
	}

	edgeRetention := cfg.DelegationEdgeRetention
	if edgeRetention <= 0 {
		edgeRetention = DefaultDelegationEdgeRetention
	}
	if n, err := drainTable(ctx, batchSize, maxBatches, func(ctx context.Context, limit int) (int64, error) {
		return st.PurgeInactiveDelegationEdges(ctx, nowUTC.Add(-edgeRetention), limit)
	}); err != nil {
		res.Errors++
		slog.ErrorContext(ctx, "table retention sweep: delegation_edges failed", "error", err)
	} else {
		res.DelegationEdgesDeleted = n
	}

	return res
}

func drainTable(ctx context.Context, batchSize, maxBatches int, purge func(ctx context.Context, limit int) (int64, error)) (int64, error) {
	var total int64
	for i := 0; i < maxBatches; i++ {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := purge(ctx, batchSize)
		total += n
		if err != nil {
			return total, err
		}
		if n < int64(batchSize) {
			break
		}
	}
	return total, nil
}
