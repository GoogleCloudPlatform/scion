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
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type oracleWorkerPhase int

const (
	workerPhaseClaimed oracleWorkerPhase = iota
	workerPhaseMarkerSet
	workerPhaseDelivered
	workerPhasePendingAmbiguousStart
	workerPhasePendingAmbiguousReturn
	workerPhasePendingAmbiguousFinish
	workerPhaseDone
)

type oracleWorker struct {
	id      int
	attempt int
	phase   oracleWorkerPhase
}

// TestTriggerFireD5Reclaim_InterleavingPropertyOracle implements v2 §6's
// single-version Go interleaving property oracle over claim / start / fire /
// return (with ambiguous commits) / crash / reap interleavings against the real
// SQLite store with ReclaimUndelivered enabled.
//
// Invariants checked after every step:
//  1. AtMostOnceDelivery: deliveredCount <= 1.
//  2. WaitingWithMarkerNeverClaimed: under single-version execution, a waiting
//     row never carries delivery_started_at != nil.
//
// End-of-trace liveness check:
//  3. NoStrandedRetryDrainerFiring: advancing past lease_until and running the
//     reaper leaves no firing row; an undelivered live-TTL retry row is
//     reclaimed to waiting (D5 liveness).
func TestTriggerFireD5Reclaim_InterleavingPropertyOracle(t *testing.T) {
	ctx := context.Background()
	const numSeeds = 60
	const stepsPerSeed = 36

	cs := newTestCompositeStore(t)
	reclaimOpts := store.ReapTriggerFiresOptions{ReclaimUndelivered: true}

	for seed := int64(1); seed <= numSeeds; seed++ {
		rng := rand.New(rand.NewSource(seed * 9973))
		base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		now := base
		waitUntil := base.Add(8 * time.Hour)
		_, _, _, targetID, fire := seedD5ReclaimFixture(t, cs, base, waitUntil)

		var (
			workers        []*oracleWorker
			nextWorkerID   = 1
			deliveredCount = 0
			seenAttempts   = make(map[int]int) // attempt -> workerID
			staleSnapshots = []int{1}
			trace          []string
		)

		assertInvariants := func(stepDesc string) {
			t.Helper()
			trace = append(trace, stepDesc)
			if deliveredCount > 1 {
				t.Fatalf("seed=%d AtMostOnceDelivery violated (delivered=%d)\ntrace:\n%v", seed, deliveredCount, trace)
			}
			row, err := cs.GetTriggerFire(ctx, fire.ID)
			require.NoError(t, err)
			if row.Status == store.TriggerFireStatusWaiting && row.DeliveryStartedAt != nil {
				t.Fatalf("seed=%d WaitingWithMarkerNeverClaimed violated: waiting row has delivery_started_at=%v\ntrace:\n%v",
					seed, row.DeliveryStartedAt, trace)
			}
		}

		assertInvariants("init:parked_waiting")

		for step := 0; step < stepsPerSeed; step++ {
			row, err := cs.GetTriggerFire(ctx, fire.ID)
			require.NoError(t, err)
			if row.Status == store.TriggerFireStatusFired ||
				row.Status == store.TriggerFireStatusFailed ||
				row.Status == store.TriggerFireStatusExpired ||
				row.Status == store.TriggerFireStatusSkipped {
				break
			}

			action := rng.Intn(8)
			switch action {
			case 0: // Claim waiting from fresh snapshot (and record snapshot for later stale claims)
				if row.Status == store.TriggerFireStatusWaiting {
					staleSnapshots = append(staleSnapshots, row.Attempts)
				}
				nextAtt := row.Attempts + 1
				ok, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, nextAtt, now.Add(10*time.Minute))
				require.NoError(t, err)
				if ok {
					if prev, dup := seenAttempts[nextAtt]; dup {
						t.Fatalf("seed=%d UniqueAttemptPerClaim violated: attempt=%d claimed by w=%d and w=%d\ntrace:\n%v",
							seed, nextAtt, prev, nextWorkerID, trace)
					}
					w := &oracleWorker{id: nextWorkerID, attempt: nextAtt, phase: workerPhaseClaimed}
					seenAttempts[nextAtt] = w.id
					nextWorkerID++
					workers = append(workers, w)
					assertInvariants(fmt.Sprintf("step=%d claim(w=%d,att=%d)", step, w.id, nextAtt))
				}

			case 7: // Stale-snapshot claim (R1): attempt to claim using a previously observed snapshot
				snap := staleSnapshots[rng.Intn(len(staleSnapshots))]
				candAtt := snap + 1
				ok, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, candAtt, now.Add(10*time.Minute))
				require.NoError(t, err)
				if ok {
					if prev, dup := seenAttempts[candAtt]; dup {
						t.Fatalf("seed=%d UniqueAttemptPerClaim violated via stale snapshot (snap=%d): attempt=%d claimed by w=%d and w=%d\ntrace:\n%v",
							seed, snap, candAtt, prev, nextWorkerID, trace)
					}
					w := &oracleWorker{id: nextWorkerID, attempt: candAtt, phase: workerPhaseClaimed}
					seenAttempts[candAtt] = w.id
					nextWorkerID++
					workers = append(workers, w)
					assertInvariants(fmt.Sprintf("step=%d stale_snap_claim_won(w=%d,snap=%d,att=%d)", step, w.id, snap, candAtt))
				}

			case 1, 2: // Advance an active worker one step (start / deliver / finish / ambiguous retries)
				var active []*oracleWorker
				for _, w := range workers {
					if w.phase != workerPhaseDone {
						active = append(active, w)
					}
				}
				if len(active) == 0 {
					continue
				}
				w := active[rng.Intn(len(active))]
				switch w.phase {
				case workerPhaseClaimed:
					started, err := cs.StartTriggerFireDelivery(ctx, fire.ID, w.attempt, now)
					require.NoError(t, err)
					if started {
						if rng.Intn(100) < 25 {
							// Ambiguous-commit StartDelivery: committed in DB, worker retries or aborts.
							w.phase = workerPhasePendingAmbiguousStart
							assertInvariants(fmt.Sprintf("step=%d start_delivery_ambiguous(w=%d,att=%d)", step, w.id, w.attempt))
						} else {
							w.phase = workerPhaseMarkerSet
							assertInvariants(fmt.Sprintf("step=%d start_delivery(w=%d,att=%d)", step, w.id, w.attempt))
						}
					} else {
						w.phase = workerPhaseDone
						assertInvariants(fmt.Sprintf("step=%d start_lease_lost(w=%d,att=%d)", step, w.id, w.attempt))
					}
				case workerPhasePendingAmbiguousStart:
					// Retry of already-committed StartDelivery must see 0 rows (marker already set) and abort.
					started2, err := cs.StartTriggerFireDelivery(ctx, fire.ID, w.attempt, now)
					require.NoError(t, err)
					require.False(t, started2, "seed=%d ambiguous StartDelivery retry must affect 0 rows\ntrace:\n%v", seed, trace)
					w.phase = workerPhaseDone
					assertInvariants(fmt.Sprintf("step=%d ambiguous_start_retry_aborted(w=%d,att=%d)", step, w.id, w.attempt))
				case workerPhaseMarkerSet:
					deliveredCount++
					w.phase = workerPhaseDelivered
					assertInvariants(fmt.Sprintf("step=%d deliver(w=%d,att=%d)", step, w.id, w.attempt))
				case workerPhaseDelivered:
					ok, err := cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-once", targetID, "", now, w.attempt)
					require.NoError(t, err)
					if ok && rng.Intn(100) < 25 {
						w.phase = workerPhasePendingAmbiguousFinish
						assertInvariants(fmt.Sprintf("step=%d finish_ambiguous(w=%d,att=%d)", step, w.id, w.attempt))
					} else {
						w.phase = workerPhaseDone
						assertInvariants(fmt.Sprintf("step=%d finish(w=%d,att=%d,ok=%v)", step, w.id, w.attempt, ok))
					}
				case workerPhasePendingAmbiguousFinish:
					ok2, err := cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-once", targetID, "", now, w.attempt)
					require.NoError(t, err)
					require.False(t, ok2, "seed=%d ambiguous Finish retry must affect 0 rows\ntrace:\n%v", seed, trace)
					w.phase = workerPhaseDone
					assertInvariants(fmt.Sprintf("step=%d ambiguous_finish_retry(w=%d,att=%d,ok=%v)", step, w.id, w.attempt, ok2))
				case workerPhasePendingAmbiguousReturn:
					ok, err := cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, w.attempt, "target not running")
					require.NoError(t, err)
					w.phase = workerPhaseDone
					assertInvariants(fmt.Sprintf("step=%d ambiguous_return_retry(w=%d,att=%d,ok=%v)", step, w.id, w.attempt, ok))
				}

			case 3: // Offline return to waiting (including 35% ambiguous-commit retry)
				var claimed []*oracleWorker
				for _, w := range workers {
					if w.phase == workerPhaseClaimed {
						claimed = append(claimed, w)
					}
				}
				if len(claimed) == 0 {
					continue
				}
				w := claimed[rng.Intn(len(claimed))]
				ok, err := cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, w.attempt, "target not running")
				require.NoError(t, err)
				if ok && rng.Intn(100) < 35 {
					w.phase = workerPhasePendingAmbiguousReturn
					assertInvariants(fmt.Sprintf("step=%d return_ambiguous(w=%d,att=%d)", step, w.id, w.attempt))
				} else {
					w.phase = workerPhaseDone
					assertInvariants(fmt.Sprintf("step=%d return(w=%d,att=%d,ok=%v)", step, w.id, w.attempt, ok))
				}

			case 4: // Worker crash at any point
				var active []*oracleWorker
				for _, w := range workers {
					if w.phase != workerPhaseDone {
						active = append(active, w)
					}
				}
				if len(active) == 0 {
					continue
				}
				w := active[rng.Intn(len(active))]
				prevPhase := w.phase
				w.phase = workerPhaseDone
				assertInvariants(fmt.Sprintf("step=%d crash(w=%d,att=%d,phase=%d)", step, w.id, w.attempt, prevPhase))

			case 5: // Advance clock (small or past lease)
				if rng.Intn(2) == 0 {
					now = now.Add(2 * time.Minute)
				} else {
					now = now.Add(11 * time.Minute)
				}

			case 6: // Reaper runs with gate ON
				reaped, err := cs.ReapExpiredTriggerFiresWithOptions(ctx, now, 100, reclaimOpts)
				require.NoError(t, err)
				if reaped > 0 {
					after, gErr := cs.GetTriggerFire(ctx, fire.ID)
					require.NoError(t, gErr)
					assertInvariants(fmt.Sprintf("step=%d reap(n=%d,status=%s)", step, reaped, after.Status))
				}
			}
		}

		// End-of-trace liveness check: no retry-drainer firing row may remain
		// stranded beyond lease_until + reaper.
		finalRow, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		if finalRow.Status == store.TriggerFireStatusFiring {
			reapTime := finalRow.LeaseUntil.Add(time.Minute)
			if reapTime.Before(now) {
				reapTime = now.Add(time.Minute)
			}
			wasMarked := finalRow.DeliveryStartedAt != nil
			liveTTL := finalRow.WaitUntil == nil || finalRow.WaitUntil.After(reapTime)

			_, err := cs.ReapExpiredTriggerFiresWithOptions(ctx, reapTime, 100, reclaimOpts)
			require.NoError(t, err)

			afterReap, err := cs.GetTriggerFire(ctx, fire.ID)
			require.NoError(t, err)
			require.NotEqual(t, store.TriggerFireStatusFiring, afterReap.Status,
				"seed=%d stranded retry-drainer firing row after lease expiry + reap\ntrace:\n%v", seed, trace)
			if !wasMarked && liveTTL {
				require.Equal(t, store.TriggerFireStatusWaiting, afterReap.Status,
					"seed=%d undelivered live-TTL retry row must be reclaimed to waiting\ntrace:\n%v", seed, trace)
			}
		}
	}
}
