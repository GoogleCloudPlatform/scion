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

package trigger

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Offline message retry queue constants and bounds (Stage 2 §6.1, §6.2).
const (
	FireRetryQueueKind           = "trigger.fire_retry"
	FireRetryQueuePayloadVersion = 1
	FireRetryDedupPrefix         = "fire:"

	FireRetryInitialBackoff = 30 * time.Second
	FireRetryMaxBackoff     = 5 * time.Minute
	FireRetryMaxAge         = 72 * time.Hour
	FireRetryMaxRows        = 50_000

	MaxWaitingFiresPerTarget  = 100
	MaxWaitingFiresPerProject = 1000

	ExecutorKindTriggerRetryDrainer = store.TriggerFireExecutorKindTriggerRetryDrainer
	ExecutorIDPrefixTriggerFire     = "trigger_fire:"

	// Content-free generic error/reason texts for offline queue outcomes (§6.2).
	ErrFireOfflineQueueFull      = "offline queue full"
	ErrFireOfflineQueueExpired   = "offline queue expired"
	ErrFireDroppedByQueueLimits  = "dropped by queue limits"
	ErrFireTriggerChanged        = "trigger changed"
	ErrFireEventDeleted          = "event deleted"
	ErrFireTargetDeleted         = "target deleted"
	ErrFireTargetNotRunning      = "target not running"
	ErrFirePriorDeliveryDetected = "prior_delivery_detected"
)

// FireRetryQueuePayload is the JSON payload stored in durable_queue_items for
// FireRetryQueueKind. Consumers reload the authoritative trigger_fires,
// triggers, and trigger_events rows by ID and trust no other field from the
// queue payload (Stage 2 §6.2).
type FireRetryQueuePayload struct {
	Version int    `json:"v"`
	FireID  string `json:"fire_id"`
}

// RetryTargetState summarizes a target agent's live deliverability state for
// offline message retries and the nudge-while-leased re-check (Stage 2 §6.2).
type RetryTargetState int

const (
	// RetryTargetOffline indicates a transiently undeliverable phase
	// (suspended, stopped, provisioning, starting, created, stopping).
	RetryTargetOffline RetryTargetState = iota
	// RetryTargetDeliverable indicates the target agent is running and can
	// accept messages immediately.
	RetryTargetDeliverable
	// RetryTargetTerminal indicates an error or halted phase that will not
	// recover on its own.
	RetryTargetTerminal
	// RetryTargetDeleted indicates the target agent no longer exists or has
	// been soft-deleted.
	RetryTargetDeleted
)

// RetryTargetChecker is an optional interface Core implementations may satisfy
// so the trigger.fire_retry handler can detect deleted targets before firing
// and re-check live deliverability right before returning RetryAt (closing the
// nudge-while-leased window where a running transition arrived while the retry
// attempt held the queue lease).
type RetryTargetChecker interface {
	CheckRetryTarget(ctx context.Context, agentID string) (RetryTargetState, error)
}

// FireRetryBackoff computes exponential retry backoff for offline message
// fires: 30 s -> 60 s -> 120 s -> 240 s -> 5 min cap (Stage 2 §6.2 item 3).
func FireRetryBackoff(attempts int) time.Duration {
	if attempts <= 1 {
		return FireRetryInitialBackoff
	}
	shift := min(attempts-1, 4)
	d := FireRetryInitialBackoff << shift
	if d > FireRetryMaxBackoff {
		return FireRetryMaxBackoff
	}
	return d
}

// NewFireRetryDrainer constructs the trigger.fire_retry durablequeue.Drainer
// with Stage 2 §6.2 item 6 bounds: MaxAge 72h (>= 48h TTL ceiling), MaxRows
// 50,000, FairByProject, Enabled gated on hub.triggers, and OnDrop marking
// dropped waiting fires expired "dropped by queue limits".
func (d *Dispatcher) NewFireRetryDrainer(opts DrainerOptions) (*durablequeue.Drainer, error) {
	if d == nil {
		return nil, errors.New("trigger: dispatcher is nil")
	}
	if opts.QueueStore == nil {
		return nil, errors.New("trigger: fire retry drainer requires QueueStore")
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	handlerTimeout := opts.HandlerTimeout
	if handlerTimeout <= 0 {
		handlerTimeout = DefaultHandlerTimeout
	}
	leaseDur := opts.LeaseDuration
	if leaseDur <= 0 {
		leaseDur = DefaultLeaseDuration
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	maxRows := opts.MaxRows
	if maxRows <= 0 {
		maxRows = FireRetryMaxRows
	}
	maxPerm := opts.MaxPermanent
	if maxPerm <= 0 {
		maxPerm = DefaultMaxPermanent
	}
	maxAge := opts.MaxAge
	if maxAge <= 0 {
		maxAge = FireRetryMaxAge
	}

	return durablequeue.NewDrainer(durablequeue.DrainerConfig{
		Store:   opts.QueueStore,
		Queue:   opts.Queue,
		Kind:    FireRetryQueueKind,
		Handler: d.HandleFireRetryItem,
		Owner:   opts.Owner,
		Enabled: func() bool {
			return d.core.Experiment(experiments.Triggers)
		},
		PollInterval:        poll,
		LeaseDuration:       leaseDur,
		HandlerTimeout:      handlerTimeout,
		BatchSize:           batchSize,
		FairByProject:       true,
		MaxRows:             maxRows,
		MaxPermanent:        maxPerm,
		MaxAge:              maxAge,
		MaintenanceInterval: opts.MaintenanceInterval,
		ShutdownBudget:      opts.ShutdownBudget,
		OnDrop:              d.onFireRetryDrop,
		Metrics:             opts.Metrics,
		Logger:              d.logger,
		Now:                 d.now,
	})
}

func (d *Dispatcher) onFireRetryDrop(ctx context.Context, dropped []durablequeue.Item, reason string) {
	now := d.now().UTC()
	for _, it := range dropped {
		fireID, ok := strings.CutPrefix(it.DedupKey, FireRetryDedupPrefix)
		if !ok || fireID == "" {
			continue
		}
		finished, err := d.store.FinishWaitingTriggerFire(
			ctx,
			fireID,
			store.TriggerFireStatusExpired,
			"",
			"",
			ErrFireDroppedByQueueLimits,
			now,
			0,
		)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalidInput) {
				d.logger.Warn("trigger: failed to mark dropped waiting fire expired",
					"fireID", fireID, "reason", reason, "error", err)
			}
			continue
		}
		if !finished {
			continue
		}
		fire, gErr := d.store.GetTriggerFire(ctx, fireID)
		if gErr != nil {
			d.logger.Warn("trigger: failed to load dropped waiting fire for accounting",
				"fireID", fireID, "error", gErr)
			continue
		}
		d.recordWaitingFireTerminal(ctx, fire, store.TriggerFireStatusExpired, ErrFireDroppedByQueueLimits, now, fireHistoryMeta{})
	}
}

// HandleFireRetryItem processes one leased trigger.fire_retry queue item
// (Stage 2 §6.2 item 3, §18 S17):
//   - terminal fire -> Done
//   - past wait_until -> CAS waiting -> expired "offline queue expired", Done
//   - trigger deleted, paused, or edited (authorization_revision differs) ->
//     CAS waiting -> skipped "trigger changed", Done
//   - target agent deleted -> CAS waiting -> skipped "target deleted", Done
//   - otherwise rebuild FireRequest from current trigger + event and invoke
//     Core.Fire (full recorded authority, standing, live authz, and wake)
//   - terminal outcome -> CAS waiting -> outcome, Done
//   - waiting again -> re-check live target deliverability before returning
//     RetryAt (closing the nudge-while-leased gap); if deliverable now, return
//     RetryAt = now, otherwise exponential backoff 30s -> 5m bounded by
//     wait_until.
func (d *Dispatcher) HandleFireRetryItem(ctx context.Context, item durablequeue.Item, lease durablequeue.Lease) durablequeue.Result {
	var qp FireRetryQueuePayload
	if err := json.Unmarshal(item.Payload, &qp); err != nil || qp.Version != FireRetryQueuePayloadVersion || qp.FireID == "" {
		return durablequeue.Result{
			Permanent: true,
			Err:       errors.New("trigger: invalid fire retry queue payload"),
		}
	}

	fire, err := d.store.GetTriggerFire(ctx, qp.FireID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return durablequeue.Result{Done: true}
		}
		d.logger.Warn("trigger: failed to load waiting fire", "fireID", qp.FireID, "error", err)
		return durablequeue.Result{Err: errors.New("trigger: load waiting fire failed")}
	}
	now := d.now().UTC()
	if fire.Status == store.TriggerFireStatusFiring {
		return durablequeue.Result{RetryAt: firingLeaseRetryAt(fire.LeaseUntil, now, item.Attempts)}
	}
	if fire.Status != store.TriggerFireStatusWaiting {
		return durablequeue.Result{Done: true}
	}

	if fire.DeliveryStartedAt != nil {
		return d.failWaitingFirePriorDelivery(ctx, fire, now)
	}

	if fire.WaitUntil != nil && !now.Before(*fire.WaitUntil) {
		if err := d.finishWaitingFire(ctx, fire, store.TriggerFireStatusExpired, "", fire.TargetAgentID, ErrFireOfflineQueueExpired, now, fire.Attempts, nil); err != nil {
			return durablequeue.Result{Err: errors.New("trigger: expire waiting fire failed")}
		}
		return durablequeue.Result{Done: true}
	}

	tr, err := d.store.GetTrigger(ctx, fire.TriggerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			if fErr := d.finishWaitingFire(ctx, fire, store.TriggerFireStatusSkipped, "", fire.TargetAgentID, ErrFireTriggerChanged, now, fire.Attempts, nil); fErr != nil {
				return durablequeue.Result{Err: errors.New("trigger: skip waiting fire failed")}
			}
			return durablequeue.Result{Done: true}
		}
		d.logger.Warn("trigger: failed to load trigger for waiting fire", "fireID", fire.ID, "triggerID", fire.TriggerID, "error", err)
		return durablequeue.Result{Err: errors.New("trigger: load trigger failed")}
	}

	if tr.Status != store.TriggerStatusActive || tr.AuthorizationRevision != fire.AuthorizationRevision {
		if fErr := d.finishWaitingFire(ctx, fire, store.TriggerFireStatusSkipped, "", fire.TargetAgentID, ErrFireTriggerChanged, now, fire.Attempts, nil); fErr != nil {
			return durablequeue.Result{Err: errors.New("trigger: skip waiting fire failed")}
		}
		return durablequeue.Result{Done: true}
	}

	actions, actErr := Actions(*tr)
	if actErr != nil || fire.ActionIndex < 0 || fire.ActionIndex >= len(actions) || actions[fire.ActionIndex].Type != fire.ActionType {
		if fErr := d.finishWaitingFire(ctx, fire, store.TriggerFireStatusSkipped, "", fire.TargetAgentID, ErrFireTriggerChanged, now, fire.Attempts, nil); fErr != nil {
			return durablequeue.Result{Err: errors.New("trigger: skip waiting fire failed")}
		}
		return durablequeue.Result{Done: true}
	}
	act := actions[fire.ActionIndex]

	if checker, ok := d.core.(RetryTargetChecker); ok && fire.TargetAgentID != "" {
		targetState, tErr := checker.CheckRetryTarget(ctx, fire.TargetAgentID)
		if tErr != nil {
			if ctx.Err() != nil {
				return durablequeue.Result{Err: errors.New("trigger: fire retry canceled")}
			}
			d.logger.Warn("trigger: failed to check retry target", "fireID", fire.ID, "targetAgentID", fire.TargetAgentID, "error", tErr)
			return durablequeue.Result{Err: errors.New("trigger: check retry target failed")}
		}
		if targetState == RetryTargetDeleted {
			if fErr := d.finishWaitingFire(ctx, fire, store.TriggerFireStatusSkipped, "", fire.TargetAgentID, ErrFireTargetDeleted, now, fire.Attempts, nil); fErr != nil {
				return durablequeue.Result{Err: errors.New("trigger: skip deleted target fire failed")}
			}
			return durablequeue.Result{Done: true}
		}
	}

	ev, err := d.store.GetTriggerEvent(ctx, fire.EventID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			if fErr := d.finishWaitingFire(ctx, fire, store.TriggerFireStatusSkipped, "", fire.TargetAgentID, ErrFireEventDeleted, now, fire.Attempts, nil); fErr != nil {
				return durablequeue.Result{Err: errors.New("trigger: skip waiting fire failed")}
			}
			return durablequeue.Result{Done: true}
		}
		d.logger.Warn("trigger: failed to load event for waiting fire", "fireID", fire.ID, "eventID", fire.EventID, "error", err)
		return durablequeue.Result{Err: errors.New("trigger: load event failed")}
	}

	if lease != nil {
		held, lErr := lease.Renew(ctx)
		if lErr != nil {
			return durablequeue.Result{Err: errors.New("trigger: renew retry queue lease failed")}
		}
		if !held {
			return durablequeue.Result{Err: errors.New("trigger: retry queue lease lost")}
		}
	}

	// Atomically claim the waiting fire (waiting -> firing with lease) BEFORE
	// invoking Core.Fire so a replica crash, lost lease, or transient terminal
	// write failure after delivery can never cause a second delivery (Stage 2
	// §6.2 at-most-once delivery invariant). Any stuck firing row is reaped to
	// failed "hub restarted during fire" once lease_until expires.
	nextAttempts := fire.Attempts + 1
	claimNow := d.now().UTC()
	claimed, cErr := d.store.ClaimWaitingTriggerFire(ctx, fire.ID, nextAttempts, claimNow.Add(FireLeaseHorizon))
	if cErr != nil {
		d.logger.Warn("trigger: failed to claim waiting fire for retry", "fireID", fire.ID, "error", cErr)
		return durablequeue.Result{Err: errors.New("trigger: claim waiting fire failed")}
	}
	if !claimed {
		if cur, gErr := d.store.GetTriggerFire(ctx, fire.ID); gErr == nil {
			if cur.Status == store.TriggerFireStatusWaiting {
				if cur.DeliveryStartedAt != nil {
					return d.failWaitingFirePriorDelivery(ctx, cur, claimNow)
				}
				// Attempts moved between read and CAS (stale snapshot): re-read
				// on the next pass rather than dropping the queue item and
				// stranding the waiting row.
				return durablequeue.Result{RetryAt: claimNow.Add(FireRetryBackoff(item.Attempts))}
			}
			if cur.Status == store.TriggerFireStatusFiring {
				return durablequeue.Result{RetryAt: firingLeaseRetryAt(cur.LeaseUntil, claimNow, item.Attempts)}
			}
		} else if !errors.Is(gErr, store.ErrNotFound) {
			return durablequeue.Result{RetryAt: claimNow.Add(FireRetryBackoff(item.Attempts))}
		}
		return durablequeue.Result{Done: true}
	}

	var rawPayload []byte
	if ev.Payload != "" {
		rawPayload = []byte(ev.Payload)
	}
	var overflowPreview []byte
	if ev.PayloadRef != "" && d.storageFn != nil {
		if stor := d.storageFn(); stor != nil {
			prev, pErr := ReadOverflowPayloadPreview(ctx, stor, ev.ProjectID, ev.PayloadRef, DefaultOverflowDownloadTimeout)
			if pErr != nil {
				d.logger.Warn("trigger: failed to read overflow payload preview for retry delivery",
					"eventID", ev.ID, "fireID", fire.ID, "payloadRef", ev.PayloadRef, "error", pErr)
			} else {
				overflowPreview = prev
			}
		}
	}
	retryMatchRules, matchRulesErr := MatchRules(*tr)
	if matchRulesErr != nil {
		// Fail closed (O3 addendum + #10607 rebase-carry, ptone/scion#10466):
		// a retry-time MatchRules parse error finishes the fire via #10607's
		// fenced N5 claimed-finish after the N1 claim (marker still NULL) with
		// the content-free evaluation-failure class (zero wake, zero provider/
		// credential I/O, no retry).
		finishedAt := d.now().UTC()
		if fErr := d.finishFiringRetryFire(ctx, fire, nextAttempts, store.TriggerFireStatusFailed, "", fire.TargetAgentID, ErrFireRuleEvaluationFailed, finishedAt, nil, fireHistoryMeta{}); fErr != nil {
			d.logger.Warn("trigger: failed to mark corrupt retry fire failed",
				"fireID", fire.ID, "triggerID", tr.ID, "error", fErr)
			return durablequeue.Result{Err: errors.New("trigger: fail corrupt retry fire failed")}
		}
		return durablequeue.Result{Done: true}
	}
	retryHasSystemOne := HasSystemOneMatchRule(retryMatchRules)
	retryRuleProposalsOn := d.core != nil && d.core.Experiment(experiments.RuleProposals)
	tracker := newTriggerFireTracker(ctx, d.core)
	req := hubfire.FireRequest{
		ProjectID: tr.ProjectID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    tr.InitiatorAttribution,
			Ceiling:        tr.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr.ID,
			FireID:         fire.ID,
		},
		ActionType: act.Type,
		Payload:    act.Payload,
		Match:      MatchProvenanceFromStoredTrace(fire.RuleTrace, fire.DecidedDialect),
		Event: &hubfire.FireEvent{
			ID:             ev.ID,
			ProjectID:      ev.ProjectID,
			SourceKind:     ev.SourceKind,
			SourceID:       ev.SourceID,
			Type:           ev.Type,
			Subject:        ev.Subject,
			OccurredAt:     ev.OccurredAt,
			ReceivedAt:     ev.ReceivedAt,
			Attributes:     maps.Clone(ev.Attributes),
			Lists:          cloneStringListMap(ev.Lists),
			Payload:        rawPayload,
			PayloadPreview: overflowPreview,
			PayloadBytes:   ev.PayloadBytes,
			PayloadRef:     ev.PayloadRef,
			FactsJSON:      []byte(ev.Facts),
			MaxFactsBytes:  store.MaxTriggerEventFactsBytes,
			Origin:         ev.Origin,
			Trigger: &hubfire.FireTriggerRef{
				ID:                    tr.ID,
				Name:                  tr.Name,
				ActionIndex:           fire.ActionIndex,
				SubjectMode:           tr.SubjectMode,
				MaxEventAgeSeconds:    tr.MaxEventAgeSeconds,
				FireSubject:           fire.Subject,
				HasSystemOne:          retryHasSystemOne,
				RuleProposalsSnapshot: retryRuleProposalsOn,
			},
		},
		Executor: hubfire.ExecutorContext{
			Kind: ExecutorKindTriggerRetryDrainer,
			ID:   ExecutorIDPrefixTriggerFire + fire.ID,
		},
		FireAt:         ev.ReceivedAt,
		Attempts:       nextAttempts,
		Tracked:        tracker,
		FireAttempts:   &nextAttempts,
		BeforeDelivery: d.beforeDeliveryGate(fire.ID, nextAttempts),
	}

	fireCtx, cancelFire := context.WithTimeout(ctx, d.perFireTimeout)
	var out hubfire.FireOutcome
	var recAuth RecordedAuthorityChecker
	if ra, ok := d.core.(RecordedAuthorityChecker); ok {
		recAuth = ra
	}
	if earlyRefusal, earlyErr := d.earlyRecheckAgentSystemOneBeforeFire(fireCtx, tr, retryHasSystemOne, retryRuleProposalsOn, recAuth); earlyErr != nil {
		cancelFire()
		d.logger.Warn("trigger: retry action-time recorded authority check failed",
			"triggerID", tr.ID, "fireID", fire.ID, "error", earlyErr)
		return durablequeue.Result{Err: errors.New("trigger: retry authority check failed")}
	} else if earlyRefusal != "" {
		out = hubfire.FireOutcome{
			Status: hubfire.FireStatusRefused,
			Error:  earlyRefusal,
		}
	} else {
		out = d.core.Fire(fireCtx, req)
	}
	cancelFire()

	finishedAt := d.now().UTC()
	targetID := out.TargetAgentID
	if targetID == "" {
		targetID = fire.TargetAgentID
	}

	if out.Status == hubfire.FireStatusLeaseLost {
		d.recordFireMetric(act.Type, hubfire.FireStatusLeaseLost.String(), "")
		return d.retryResultAfterFencedOutcome(ctx, fire.ID, finishedAt, nextAttempts, item.Attempts, "trigger: fire lease lost")
	}

	if out.Status == hubfire.FireStatusWaiting {
		// If the deadline passed during the attempt (e.g. a 90s wake), expire
		// immediately instead of scheduling another retry.
		if fire.WaitUntil != nil && !finishedAt.Before(*fire.WaitUntil) {
			if fErr := d.finishFiringRetryFire(ctx, fire, nextAttempts, store.TriggerFireStatusExpired, "", targetID, ErrFireOfflineQueueExpired, finishedAt, nil, fireHistoryMeta{}); fErr != nil {
				return durablequeue.Result{Err: errors.New("trigger: expire waiting fire failed")}
			}
			return durablequeue.Result{Done: true}
		}

		returned, rErr := d.returnFiringFireToWaiting(ctx, fire.ID, nextAttempts, out.Error)
		if rErr != nil {
			d.logger.Warn("trigger: failed to return firing retry to waiting",
				"fireID", fire.ID, "attempts", nextAttempts, "error", rErr)
			return durablequeue.Result{Err: errors.New("trigger: return waiting fire failed")}
		}
		if !returned {
			return d.retryResultAfterFencedOutcome(ctx, fire.ID, finishedAt, nextAttempts, item.Attempts, "trigger: return waiting fire fenced")
		}

		retryAt := finishedAt.Add(FireRetryBackoff(nextAttempts))

		// Close the P2a nudge-while-leased gap: a running status transition
		// that arrived while this attempt held the queue lease could not
		// update the leased queue item. Re-check live deliverability right
		// before returning RetryAt; if the target is deliverable now, schedule
		// an immediate retry instead of sleeping for the backoff.
		if checker, ok := d.core.(RetryTargetChecker); ok && targetID != "" {
			if targetState, tErr := checker.CheckRetryTarget(ctx, targetID); tErr == nil {
				switch targetState {
				case RetryTargetDeliverable:
					retryAt = finishedAt
				case RetryTargetDeleted:
					if fErr := d.finishWaitingFire(ctx, fire, store.TriggerFireStatusSkipped, "", targetID, ErrFireTargetDeleted, finishedAt, nextAttempts, nil); fErr != nil {
						return durablequeue.Result{Err: errors.New("trigger: skip deleted target fire failed")}
					}
					return durablequeue.Result{Done: true}
				case RetryTargetTerminal:
					if fErr := d.finishWaitingFire(ctx, fire, store.TriggerFireStatusSkipped, "", targetID, ErrFireTargetNotRunning, finishedAt, nextAttempts, nil); fErr != nil {
						return durablequeue.Result{Err: errors.New("trigger: skip terminal target fire failed")}
					}
					return durablequeue.Result{Done: true}
				}
			}
		}

		if fire.WaitUntil != nil && retryAt.After(*fire.WaitUntil) {
			retryAt = *fire.WaitUntil
		}
		return durablequeue.Result{
			RetryAt: retryAt,
			Err:     errors.New(ErrFireTargetNotRunning),
		}
	}

	statusStr := normalizeFireStatus(out.Status, out.Error)
	if out.Detached {
		writeCtx, cancelWrite := storeWriteContext(ctx)
		d.recordFireMetric(act.Type, statusStr, out.Error)
		if d.fireAudit != nil {
			d.fireAudit.RecordFire(writeCtx, FireAuditRecord{
				ProjectID:        tr.ProjectID,
				TriggerID:        tr.ID,
				EventID:          ev.ID,
				FireID:           fire.ID,
				ActionIndex:      fire.ActionIndex,
				ActionType:       act.Type,
				Status:           statusStr,
				MatchedThrough:   fire.MatchedThrough,
				DecidedDialect:   fire.DecidedDialect,
				DeliveredVia:     out.DeliveredVia,
				HistoryIncluded:  out.HistoryIncluded,
				HistoryBytes:     out.HistoryBytes,
				HistoryTruncated: out.HistoryTruncated,
			})
		}
		if out.AfterRecord != nil {
			out.AfterRecord(writeCtx)
		}
		cancelWrite()
		return durablequeue.Result{Done: true}
	}
	history := fireHistoryMeta{
		included:  out.HistoryIncluded,
		bytes:     out.HistoryBytes,
		truncated: out.HistoryTruncated,
	}
	if fErr := d.finishFiringRetryFire(ctx, fire, nextAttempts, statusStr, out.ResultRef, targetID, out.Error, finishedAt, out.AfterRecord, history, out.DeliveredVia); fErr != nil {
		return durablequeue.Result{Err: errors.New("trigger: finish waiting fire failed")}
	}
	return durablequeue.Result{Done: true}
}

const (
	// MaxN3Retries=2 in TriggerFireD5Complete.tla -> 1 initial attempt + at most 2 retries (3 total).
	startDeliveryMaxAttempts = 3
	startDeliveryBaseBackoff = 50 * time.Millisecond
)

func (d *Dispatcher) beforeDeliveryGate(fireID string, expectedAttempts int) func(context.Context) error {
	return func(ctx context.Context) error {
		var lastErr error
		for attempt := 0; attempt < startDeliveryMaxAttempts; attempt++ {
			if attempt > 0 {
				if ctx.Err() != nil {
					break
				}
				delay := startDeliveryBaseBackoff << (attempt - 1)
				// Sleep via context.WithTimeout to satisfy TestIngress_NoBackgroundCleanupGoroutinesOrTickersOnBoundedTables.
				delayCtx, cancelDelay := context.WithTimeout(ctx, delay)
				<-delayCtx.Done()
				cancelDelay()
				if ctx.Err() != nil {
					break
				}
			}
			writeCtx, cancelWrite := storeWriteContext(ctx)
			started, err := d.store.StartTriggerFireDelivery(writeCtx, fireID, expectedAttempts, d.now().UTC())
			cancelWrite()
			if err == nil {
				if started {
					return nil
				}
				// 0 rows (lease lost, row moved, or ambiguous prior commit): never retry.
				return hubfire.ErrFireLeaseLost
			}
			lastErr = err
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				break
			}
		}
		d.logger.Warn("trigger: pre-delivery marker CAS failed",
			"fireID", fireID, "attempts", expectedAttempts, "error", lastErr)
		return lastErr
	}
}

func (d *Dispatcher) retryResultAfterFencedOutcome(
	ctx context.Context,
	fireID string,
	now time.Time,
	nextAttempts, itemAttempts int,
	errText string,
) durablequeue.Result {
	cur, gErr := d.store.GetTriggerFire(ctx, fireID)
	if gErr != nil {
		if errors.Is(gErr, store.ErrNotFound) || errors.Is(gErr, store.ErrInvalidInput) {
			return durablequeue.Result{Done: true}
		}
		return durablequeue.Result{Err: errors.New(errText)}
	}
	switch cur.Status {
	case store.TriggerFireStatusWaiting:
		return durablequeue.Result{
			RetryAt: now.Add(FireRetryBackoff(nextAttempts)),
			Err:     errors.New(errText),
		}
	case store.TriggerFireStatusFiring:
		return durablequeue.Result{
			RetryAt: firingLeaseRetryAt(cur.LeaseUntil, now, itemAttempts),
			Err:     errors.New(errText),
		}
	default:
		return durablequeue.Result{Done: true}
	}
}

const (
	returnWaitingMaxAttempts = 4
	returnWaitingBaseBackoff = 50 * time.Millisecond
)

// firingLeaseRetryAt returns the next retry timestamp when a fire is currently
// in status=firing. If leaseUntil is still in the future, retry waits for that
// lease to expire; once leaseUntil is zero or in the past (before the hourly
// reaper runs), retry backs off exponentially instead of returning a past
// timestamp that would spin the durable queue in a hot loop.
func firingLeaseRetryAt(leaseUntil, now time.Time, attempts int) time.Time {
	if leaseUntil.After(now) {
		return leaseUntil
	}
	return now.Add(FireRetryBackoff(attempts))
}

// returnFiringFireToWaiting transitions a claimed retry fire back from firing
// to waiting after Core.Fire returned FireStatusWaiting (confirming no delivery
// occurred). Transient DB errors are retried with short bounded backoff so a
// single blip does not strand the fire in firing until the hourly reaper kills
// it. If a retry sees affected==0, it checks whether a prior attempt already
// committed the waiting transition so the caller does not drop the queue item.
func (d *Dispatcher) returnFiringFireToWaiting(ctx context.Context, fireID string, expectedAttempts int, errMsg string) (bool, error) {
	var lastErr error
	for attempt := 0; attempt < returnWaitingMaxAttempts; attempt++ {
		if attempt > 0 {
			delay := returnWaitingBaseBackoff << (attempt - 1)
			// Sleep via context.WithTimeout to satisfy TestIngress_NoBackgroundCleanupGoroutinesOrTickersOnBoundedTables; the store write always uses writeCtx.
			waitCtx, cancelWait := storeWriteContext(ctx)
			delayCtx, cancelDelay := context.WithTimeout(waitCtx, delay)
			<-delayCtx.Done()
			cancelDelay()
			cancelWait()
		}
		writeCtx, cancelWrite := storeWriteContext(ctx)
		returned, err := d.store.ReturnFiringTriggerFireToWaiting(writeCtx, fireID, expectedAttempts, errMsg)
		if err == nil {
			if returned || attempt == 0 {
				cancelWrite()
				return returned, nil
			}
			cur, gErr := d.store.GetTriggerFire(writeCtx, fireID)
			cancelWrite()
			if gErr == nil {
				return cur.Status == store.TriggerFireStatusWaiting && cur.Attempts == expectedAttempts, nil
			}
			if errors.Is(gErr, store.ErrNotFound) || errors.Is(gErr, store.ErrInvalidInput) {
				return false, nil
			}
			lastErr = gErr
			continue
		}
		cancelWrite()
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return false, err
		}
		lastErr = err
	}
	return false, lastErr
}

type fireHistoryMeta struct {
	included  int
	bytes     int
	truncated bool
}

func (d *Dispatcher) finishFiringRetryFire(
	ctx context.Context,
	fire *store.TriggerFire,
	expectedAttempts int,
	status, resultRef, targetAgentID, errMsg string,
	finishedAt time.Time,
	afterRecord func(context.Context),
	history fireHistoryMeta,
	deliveredVia ...string,
) error {
	writeCtx, cancelWrite := storeWriteContext(ctx)
	defer cancelWrite()

	finished, err := d.store.FinishClaimedTriggerFire(writeCtx, fire.ID, status, resultRef, targetAgentID, errMsg, finishedAt, expectedAttempts, deliveredVia...)
	if err != nil {
		d.logger.Warn("trigger: failed to finish claimed retry fire",
			"fireID", fire.ID, "triggerID", fire.TriggerID, "status", status, "error", err)
		return err
	}
	if !finished {
		return nil
	}
	if history.included > 0 || history.bytes > 0 || history.truncated {
		if hErr := d.store.RecordTriggerFireHistory(writeCtx, fire.ID, history.included, history.bytes, history.truncated); hErr != nil {
			d.logger.Warn("trigger: failed to record retry fire history metadata",
				"fireID", fire.ID, "triggerID", fire.TriggerID, "error", hErr)
		}
	}
	d.recordWaitingFireTerminal(writeCtx, fire, status, errMsg, finishedAt, history, deliveredVia...)
	if afterRecord != nil {
		afterRecord(writeCtx)
	}
	return nil
}

func (d *Dispatcher) failWaitingFirePriorDelivery(ctx context.Context, fire *store.TriggerFire, now time.Time) durablequeue.Result {
	d.logger.Warn("trigger: waiting fire has delivery marker set; refusing re-delivery",
		"fireID", fire.ID, "triggerID", fire.TriggerID, "eventID", fire.EventID)
	if err := d.finishWaitingFire(ctx, fire, store.TriggerFireStatusFailed, "", fire.TargetAgentID, ErrFirePriorDeliveryDetected, now, fire.Attempts, nil); err != nil {
		return durablequeue.Result{Err: errors.New("trigger: fail waiting fire with prior delivery failed")}
	}
	return durablequeue.Result{Done: true}
}

func (d *Dispatcher) finishWaitingFire(
	ctx context.Context,
	fire *store.TriggerFire,
	status, resultRef, targetAgentID, errMsg string,
	finishedAt time.Time,
	attempts int,
	afterRecord func(context.Context),
) error {
	writeCtx, cancelWrite := storeWriteContext(ctx)
	defer cancelWrite()

	finished, err := d.store.FinishWaitingTriggerFire(writeCtx, fire.ID, status, resultRef, targetAgentID, errMsg, finishedAt, attempts)
	if err != nil {
		d.logger.Warn("trigger: failed to finish waiting fire",
			"fireID", fire.ID, "triggerID", fire.TriggerID, "status", status, "error", err)
		return err
	}
	if !finished {
		return nil
	}
	d.recordWaitingFireTerminal(writeCtx, fire, status, errMsg, finishedAt, fireHistoryMeta{})
	if afterRecord != nil {
		afterRecord(writeCtx)
	}
	return nil
}

func (d *Dispatcher) recordWaitingFireTerminal(
	ctx context.Context,
	fire *store.TriggerFire,
	status, errMsg string,
	finishedAt time.Time,
	history fireHistoryMeta,
	deliveredVia ...string,
) {
	d.recordFireMetric(fire.ActionType, status, errMsg)
	if rErr := d.store.FlushTriggerEventCounters(ctx, fire.TriggerID, fire.EventID, finishedAt, status, errMsg); rErr != nil {
		if !errors.Is(rErr, store.ErrNotFound) {
			d.logger.Warn("trigger: failed to update trigger counters for waiting fire",
				"triggerID", fire.TriggerID, "fireID", fire.ID, "error", rErr)
		}
	} else {
		d.afterErrorOutcome(ctx, fire.TriggerID, fire.EventID, fire.ID, status)
	}
	if d.fireAudit != nil {
		dv := ""
		if len(deliveredVia) > 0 {
			dv = deliveredVia[0]
		}
		d.fireAudit.RecordFire(ctx, FireAuditRecord{
			ProjectID:        fire.ProjectID,
			TriggerID:        fire.TriggerID,
			EventID:          fire.EventID,
			FireID:           fire.ID,
			ActionIndex:      fire.ActionIndex,
			ActionType:       fire.ActionType,
			Status:           status,
			MatchedThrough:   fire.MatchedThrough,
			DecidedDialect:   fire.DecidedDialect,
			DeliveredVia:     dv,
			HistoryIncluded:  history.included,
			HistoryBytes:     history.bytes,
			HistoryTruncated: history.truncated,
		})
	}
	d.notifyFireOutcome(ctx, nil, fire, status, errMsg)
}

func (d *Dispatcher) parkWaitingFire(
	ctx context.Context,
	tracker *triggerFireTracker,
	tr *store.Trigger,
	ev *store.TriggerEvent,
	fire *store.TriggerFire,
	act store.TriggerAction,
	out hubfire.FireOutcome,
	finishedAt time.Time,
) error {
	if d.queue == nil || out.TargetAgentID == "" {
		// Defensive fallback when no queue or target agent ID is available.
		var (
			finished  bool
			finishErr error
		)
		tracker.record(func() {
			finished, finishErr = d.store.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusSkipped, "", out.TargetAgentID, ErrFireTargetNotRunning, finishedAt, fire.Attempts)
		})
		if finishErr != nil {
			return finishErr
		}
		if finished {
			d.recordFireMetric(act.Type, store.TriggerFireStatusSkipped, ErrFireTargetNotRunning)
			_ = d.store.FlushTriggerEventCounters(ctx, tr.ID, ev.ID, finishedAt, store.TriggerFireStatusSkipped, ErrFireTargetNotRunning)
			if d.fireAudit != nil {
				d.fireAudit.RecordFire(ctx, FireAuditRecord{
					ProjectID:      tr.ProjectID,
					TriggerID:      tr.ID,
					EventID:        ev.ID,
					FireID:         fire.ID,
					ActionIndex:    fire.ActionIndex,
					ActionType:     act.Type,
					Status:         store.TriggerFireStatusSkipped,
					MatchedThrough: fire.MatchedThrough,
					DecidedDialect: fire.DecidedDialect,
					Reason:         FireSkipReasonTargetNotRunning,
				})
			}
			d.notifyFireOutcome(ctx, tr, fire, store.TriggerFireStatusSkipped, ErrFireTargetNotRunning)
		}
		return nil
	}

	ttl := extractMessageQueueTTL(act.Payload)
	waitUntil := ev.ReceivedAt.UTC().Add(time.Duration(ttl) * time.Second)
	notBefore := finishedAt.Add(FireRetryInitialBackoff)
	if notBefore.After(waitUntil) {
		notBefore = waitUntil
	}
	payloadBytes, err := json.Marshal(FireRetryQueuePayload{
		Version: FireRetryQueuePayloadVersion,
		FireID:  fire.ID,
	})
	if err != nil {
		return err
	}

	var (
		parked      bool
		capExceeded bool
		parkErr     error
	)
	runPark := func(runCtx context.Context, tx store.Tx, ts store.TriggerStore) error {
		p, capHit, pErr := ts.ParkTriggerFireWaiting(
			runCtx,
			fire.ID,
			tr.ProjectID,
			out.TargetAgentID,
			out.Error,
			waitUntil,
			MaxWaitingFiresPerTarget,
			MaxWaitingFiresPerProject,
		)
		if pErr != nil {
			return pErr
		}
		capExceeded = capHit
		if capHit || !p {
			return nil
		}
		_, qErr := d.queue.Enqueue(runCtx, tx, durablequeue.Item{
			Kind:      FireRetryQueueKind,
			DedupKey:  FireRetryDedupPrefix + fire.ID,
			ProjectID: tr.ProjectID,
			Payload:   payloadBytes,
			NotBefore: notBefore,
		})
		if qErr != nil && !errors.Is(qErr, durablequeue.ErrDuplicate) {
			return qErr
		}
		parked = true
		return nil
	}

	tracker.record(func() {
		if d.txRunner != nil {
			parkErr = d.txRunner(ctx, runPark)
		} else {
			parkErr = runPark(ctx, nil, d.store)
		}
	})
	if parkErr != nil {
		return parkErr
	}

	if capExceeded {
		finished, fErr := d.store.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusSkipped, "", out.TargetAgentID, ErrFireOfflineQueueFull, finishedAt, fire.Attempts)
		if fErr != nil {
			return fErr
		}
		if finished {
			d.recordFireMetric(act.Type, store.TriggerFireStatusSkipped, ErrFireOfflineQueueFull)
			if rErr := d.store.FlushTriggerEventCounters(ctx, tr.ID, ev.ID, finishedAt, store.TriggerFireStatusSkipped, ErrFireOfflineQueueFull); rErr != nil {
				d.logger.Warn("trigger: failed to update trigger fire counters on offline queue cap",
					"triggerID", tr.ID, "fireID", fire.ID, "error", rErr)
			}
			if d.fireAudit != nil {
				d.fireAudit.RecordFire(ctx, FireAuditRecord{
					ProjectID:      tr.ProjectID,
					TriggerID:      tr.ID,
					EventID:        ev.ID,
					FireID:         fire.ID,
					ActionIndex:    fire.ActionIndex,
					ActionType:     act.Type,
					Status:         store.TriggerFireStatusSkipped,
					MatchedThrough: fire.MatchedThrough,
					DecidedDialect: fire.DecidedDialect,
					Reason:         FireSkipReasonOfflineQueueFull,
				})
			}
			d.notifyFireOutcome(ctx, tr, fire, store.TriggerFireStatusSkipped, ErrFireOfflineQueueFull)
		}
		return nil
	}

	if parked {
		if !notBefore.After(finishedAt) {
			d.queue.Wake(FireRetryQueueKind)
		}
		if d.fireAudit != nil {
			d.fireAudit.RecordFire(ctx, FireAuditRecord{
				ProjectID:      tr.ProjectID,
				TriggerID:      tr.ID,
				EventID:        ev.ID,
				FireID:         fire.ID,
				ActionIndex:    fire.ActionIndex,
				ActionType:     act.Type,
				Status:         store.TriggerFireStatusWaiting,
				MatchedThrough: fire.MatchedThrough,
				DecidedDialect: fire.DecidedDialect,
			})
		}
	}
	return nil
}

func extractMessageQueueTTL(rawPayload string) int {
	var partial struct {
		QueueTTLSeconds int `json:"queueTtlSeconds"`
	}
	if rawPayload != "" {
		_ = json.Unmarshal([]byte(rawPayload), &partial)
	}
	if partial.QueueTTLSeconds <= 0 {
		return store.DefaultMessageQueueTTLSeconds
	}
	if partial.QueueTTLSeconds < store.MinMessageQueueTTLSeconds {
		return store.MinMessageQueueTTLSeconds
	}
	if partial.QueueTTLSeconds > store.MaxMessageQueueTTLSeconds {
		return store.MaxMessageQueueTTLSeconds
	}
	return partial.QueueTTLSeconds
}
