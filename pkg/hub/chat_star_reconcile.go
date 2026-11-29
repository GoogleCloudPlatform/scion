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

package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// The operator-invoked star reconciliation (maintenance operation
// chat-star-reconcile). It drives the same store scanner as the periodic
// upkeep (PurgeMessageStarCandidates) over the whole table until a full
// sweep finds nothing to repair or purge. An operator runs it to completion
// after running an older binary, whose DM promotions do not update the
// stored conversation of a star.
//
// It is safe to run on several replicas at once, alongside their upkeep
// passes: each batch repairs and purges in its own transaction, a repair
// writes the current target (repeating it changes nothing) and a purge of
// an already deleted row deletes nothing.

const (
	// messageStarReconcileBatch bounds how many associations one batch
	// examines; the same bound as an upkeep pass.
	messageStarReconcileBatch = messageStarUpkeepBatch
	// messageStarReconcileBatchTimeout bounds one batch.
	messageStarReconcileBatchTimeout = 30 * time.Second
	// messageStarReconcileMaxSweeps bounds the full sweeps of one run. A
	// sweep repairs and purges everything it examines, so the second one
	// normally finds nothing; more are needed only while stars keep
	// becoming stale during the run.
	messageStarReconcileMaxSweeps = 3
	// messageStarReconcileTimeout bounds a whole run
	// (maintenanceRunTimeouts).
	messageStarReconcileTimeout = 30 * time.Minute
)

// defaultMessageStarReconcileLimits are the limits of the maintenance
// operation.
var defaultMessageStarReconcileLimits = messageStarReconcileLimits{
	Batch:        messageStarReconcileBatch,
	BatchTimeout: messageStarReconcileBatchTimeout,
	MaxSweeps:    messageStarReconcileMaxSweeps,
}

// ChatStarReconcileExecutor runs the star reconciliation as a maintenance
// operation. It takes no parameters. The run log lists every sweep and the
// totals; the run completes only when the stars are exhausted.
type ChatStarReconcileExecutor struct {
	srv *Server
	// limits overrides defaultMessageStarReconcileLimits (tests).
	limits *messageStarReconcileLimits
}

// Run implements MaintenanceExecutor.
func (e *ChatStarReconcileExecutor) Run(ctx context.Context, logger io.Writer, _ map[string]string) error {
	stars := e.srv.messageStarStore()
	if stars == nil {
		return errors.New("star reconciliation: the chat store has no starred messages support (native chat is disabled or its store is unavailable)")
	}
	lim := defaultMessageStarReconcileLimits
	if e.limits != nil {
		lim = *e.limits
	}
	_, _ = fmt.Fprintf(logger, "Reconciling starred messages in batches of %d, at most %d sweeps\n", lim.Batch, lim.MaxSweeps)
	report, err := reconcileMessageStars(ctx, stars, lim, func(n int, sw messageStarSweep) {
		_, _ = fmt.Fprintf(logger, "Sweep %d: examined %d, repaired %d, purged %d\n", n, sw.Examined, sw.Repaired, sw.Purged)
	})
	_, _ = fmt.Fprintf(logger, "Total: sweeps %d, examined %d, repaired %d, purged %d\n",
		report.Sweeps, report.Examined, report.Repaired, report.Purged)
	if err != nil {
		return fmt.Errorf("star reconciliation: %w", err)
	}
	_, _ = fmt.Fprintln(logger, "Complete: no star needs repair or purge")
	return nil
}
