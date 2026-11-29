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

package webchat

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrMessageStarReconcileNotExhausted reports a run that stopped at its
// sweep bound while sweeps were still changing stars.
var ErrMessageStarReconcileNotExhausted = errors.New("stars still needed repair or purge after the last sweep; run the operation again")

// MessageStarReconcileLimits bounds a reconciliation.
type MessageStarReconcileLimits struct {
	Batch        int
	BatchTimeout time.Duration
	MaxSweeps    int
}

// MessageStarSweep counts what one full sweep did.
type MessageStarSweep struct {
	Examined int
	Repaired int64
	Purged   int64
}

// changed reports whether the sweep repaired or purged a star.
func (s MessageStarSweep) changed() bool { return s.Repaired > 0 || s.Purged > 0 }

// MessageStarReconcileReport counts what a reconciliation did.
type MessageStarReconcileReport struct {
	Sweeps   int
	Examined int
	Repaired int64
	Purged   int64
	// Exhausted is set once a full sweep repaired and purged nothing.
	Exhausted bool
}

// ReconcileMessageStars sweeps the star table from the start, in batches,
// until a full sweep repairs and purges nothing (the report is Exhausted)
// or lim.MaxSweeps sweeps ran (ErrMessageStarReconcileNotExhausted).
// onSweep, if set, is called after every completed sweep. A store error or
// the end of ctx stops it with the counts so far; a later run starts over,
// so nothing is lost.
func ReconcileMessageStars(ctx context.Context, stars MessageStarStore, lim MessageStarReconcileLimits,
	onSweep func(n int, sw MessageStarSweep)) (MessageStarReconcileReport, error) {
	var report MessageStarReconcileReport
	if lim.Batch < 1 || lim.MaxSweeps < 1 || lim.BatchTimeout <= 0 {
		return report, fmt.Errorf("star reconciliation: invalid limits %+v", lim)
	}
	for report.Sweeps < lim.MaxSweeps {
		sw, err := sweepMessageStars(ctx, stars, lim)
		report.Examined += sw.Examined
		report.Repaired += sw.Repaired
		report.Purged += sw.Purged
		if err != nil {
			if ctx.Err() != nil {
				return report, messageStarReconcileStopped(ctx, report)
			}
			return report, err
		}
		report.Sweeps++
		if onSweep != nil {
			onSweep(report.Sweeps, sw)
		}
		if !sw.changed() {
			report.Exhausted = true
			return report, nil
		}
	}
	return report, ErrMessageStarReconcileNotExhausted
}

// messageStarReconcileStopped is the error of a run that ctx stopped (its
// time limit, or the hub shutting down): it says so, gives the totals so
// far and asks for another run, which starts over. It wraps ctx's error.
func messageStarReconcileStopped(ctx context.Context, report MessageStarReconcileReport) error {
	why := "the run was stopped"
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		why = "the run hit its time limit"
	}
	return fmt.Errorf("%s after examining %d stars (repaired %d, purged %d); run the operation again: %w",
		why, report.Examined, report.Repaired, report.Purged, ctx.Err())
}

// sweepMessageStars runs the scanner from the start of the table until it
// wraps, one bounded batch at a time.
func sweepMessageStars(ctx context.Context, stars MessageStarStore, lim MessageStarReconcileLimits) (MessageStarSweep, error) {
	var sw MessageStarSweep
	var pos StarCleanupPosition
	for {
		if err := ctx.Err(); err != nil {
			return sw, err
		}
		batchCtx, cancel := context.WithTimeout(ctx, lim.BatchTimeout)
		res, err := stars.PurgeMessageStarCandidates(batchCtx, pos, lim.Batch)
		cancel()
		if err != nil {
			return sw, err
		}
		sw.Examined += res.Examined
		sw.Repaired += res.Repaired
		sw.Purged += res.Purged
		if res.Next == (StarCleanupPosition{}) {
			return sw, nil
		}
		pos = res.Next
	}
}
