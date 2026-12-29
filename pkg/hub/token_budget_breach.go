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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/usagequota"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

const (
	// usageBudgetSuspendQueueKind is the durablequeue kind for idempotent
	// graceful suspend_and_pause actions keyed by (crossing_id, run_id).
	usageBudgetSuspendQueueKind = "usage.budget_suspend"

	// defaultBudgetSuspendGrace is the grace period between sending the
	// running-agent notice and dispatching the graceful broker suspend.
	defaultBudgetSuspendGrace = 30 * time.Second

	// defaultMaxBudgetGroupNotifyRecipients caps pooled-group 100% fan-out to
	// avoid unbounded notification writes on very large groups (owners + admins
	// are always included first).
	defaultMaxBudgetGroupNotifyRecipients = 1000

	// budgetBreachAsyncConcurrency bounds concurrent async threshold-crossing
	// handlers spawned from BudgetThresholdHook so ingest bursts cannot spawn
	// unbounded goroutines.
	budgetBreachAsyncConcurrency = 32

	// budgetSweepEnqueueTimeout bounds the DB-only sweep enumeration and durable
	// enqueue step (no broker I/O).
	budgetSweepEnqueueTimeout = 15 * time.Second

	// budgetNotifyTaskTimeout bounds the independent thresholds_notified CAS
	// claim and user notification write step.
	budgetNotifyTaskTimeout = 15 * time.Second

	// budgetNoticeDispatchTimeout bounds one best-effort running-agent notice.
	budgetNoticeDispatchTimeout = 5 * time.Second

	// budgetNoticeConcurrency bounds concurrent best-effort running-agent
	// notice dispatches after all durable enqueues have completed.
	budgetNoticeConcurrency = 8

	// budgetAnalyticsEmitTimeout bounds one best-effort usage.budget analytics
	// sink emit.
	budgetAnalyticsEmitTimeout = 5 * time.Second

	// budgetAgentListPageSize bounds each ListAgents page during sweep discovery.
	budgetAgentListPageSize = 200
)

// BudgetSuspendPayload is the JSON payload persisted in durable_queue_items for
// usage.budget_suspend. Keyed by DedupKey = "budget-suspend:<crossing_id>:<run_id>"
// so retries and multi-replica hubs remain idempotent.
type BudgetSuspendPayload struct {
	CrossingID     string    `json:"crossing_id"`
	StateID        string    `json:"state_id"`
	LimitName      string    `json:"limit_name"`
	LimitDefID     string    `json:"limit_def_id"`
	Unit           string    `json:"unit,omitempty"`
	ScopeKind      string    `json:"scope_kind"`
	ScopeID        string    `json:"scope_id"`
	ProjectScopeID string    `json:"project_scope_id,omitempty"`
	WindowStartUTC time.Time `json:"window_start_utc"`
	WindowEndUTC   time.Time `json:"window_end_utc"`
	Cap            int64     `json:"cap"`
	TokenAction    string    `json:"token_action"`
	AgentID        string    `json:"agent_id"`
	RunID          string    `json:"run_id"`
	Generation     int       `json:"generation"`
}

// BudgetBreachHandler consumes TokenBudgetEvaluator's BudgetThresholdHook to
// execute P3.2 breach side effects outside the ingest hot path:
//  1. Deduplicated soft (50%, 80%) and hard (100%) user notifications via
//     CAS on usage_budget_state.thresholds_notified.
//  2. Idempotent suspend_and_pause sweep via durablequeue (with running-agent
//     notice, ~30s grace period, and full pre-dispatch re-verification).
//  3. usage.budget analytics event emission.
type BudgetBreachHandler struct {
	server    *Server
	store     store.Store
	quota     *QuotaService
	queue     durablequeue.Queue
	logger    *slog.Logger
	enabledFn func() bool
	nowFn     func() time.Time

	// gracePeriod is the delay between running-agent notice and suspend
	// dispatch (defaults to 30s; configurable in tests).
	gracePeriod time.Duration

	// noticeTimeout bounds each best-effort per-agent notice dispatch
	// (defaults to budgetNoticeDispatchTimeout; configurable in tests).
	noticeTimeout time.Duration

	// drainerPollInterval overrides the usage.budget_suspend drainer poll
	// interval when > 0 (defaults to 5s; configurable in tests).
	drainerPollInterval time.Duration

	// respectNeverSuspend implements decision D10: when true (and the
	// never_suspend experiment is enabled), agents with suspend_policy=never
	// are skipped during suspend_and_pause sweeps, logged+counted, and listed
	// as "not suspended (never_suspend)" in the exhausted notification.
	// Evaluated through a single helper (neverSuspendEnforced / shouldSkipNeverSuspend)
	// so sweep discovery, dispatch re-check, and store intent guard always agree.
	respectNeverSuspend bool

	// maxGroupNotifyRecipients caps pooled-group 100% notification fan-out.
	maxGroupNotifyRecipients int

	// analyticsSinkFn returns the active scion-analytics telemetryemit.Sink,
	// if configured.
	analyticsSinkFn func() telemetryemit.Sink

	neverSuspendSkipped  atomic.Int64
	cannotSuspendSkipped atomic.Int64
	analyticsErrors      atomic.Int64
	notifyErrors         atomic.Int64

	sem chan struct{}
	wg  sync.WaitGroup

	interventions      *usagequota.InterventionCoordinator
	interventionMu     sync.Mutex
	interventionCancel context.CancelFunc
	interventionDone   chan struct{}
}

// NewBudgetBreachHandler constructs a BudgetBreachHandler wired to srv.
func NewBudgetBreachHandler(srv *Server, q durablequeue.Queue, logger *slog.Logger) *BudgetBreachHandler {
	if logger == nil {
		logger = slog.Default()
	}
	var st store.Store
	var qs *QuotaService
	if srv != nil {
		st = srv.store
		qs = srv.quotaService
	}
	h := &BudgetBreachHandler{
		server:                   srv,
		store:                    st,
		quota:                    qs,
		queue:                    q,
		logger:                   logger,
		gracePeriod:              defaultBudgetSuspendGrace,
		noticeTimeout:            budgetNoticeDispatchTimeout,
		respectNeverSuspend:      true,
		maxGroupNotifyRecipients: defaultMaxBudgetGroupNotifyRecipients,
		enabledFn: func() bool {
			return srv != nil &&
				srv.experimentEnabled(experiments.TokenomicsUsageLedger) &&
				srv.experimentEnabled(experiments.TokenomicsTokenBudgets)
		},
		nowFn: func() time.Time { return time.Now().UTC() },
		analyticsSinkFn: func() telemetryemit.Sink {
			if srv == nil {
				return nil
			}
			srv.lifecycleEvents.mu.Lock()
			sink := srv.lifecycleEvents.sink
			srv.lifecycleEvents.mu.Unlock()
			return sink
		},
		sem: make(chan struct{}, budgetBreachAsyncConcurrency),
	}
	h.interventions = usagequota.NewInterventionCoordinator(&budgetInterventionDeps{h: h})
	return h
}

// Interventions returns the durable running-work intervention coordinator.
func (h *BudgetBreachHandler) Interventions() *usagequota.InterventionCoordinator {
	if h == nil {
		return nil
	}
	return h.interventions
}

func (h *BudgetBreachHandler) enabled() bool {
	if h == nil || h.store == nil || h.server == nil {
		return false
	}
	if h.enabledFn == nil {
		return true
	}
	return h.enabledFn()
}

func (h *BudgetBreachHandler) now() time.Time {
	if h != nil && h.nowFn != nil {
		return h.nowFn().UTC()
	}
	return time.Now().UTC()
}

// neverSuspendEnforced is the single predicate governing D10 across sweep
// discovery, dispatch-time re-check, and the store intent guard.
func (h *BudgetBreachHandler) neverSuspendEnforced() bool {
	return h != nil && h.respectNeverSuspend && h.server != nil && h.server.experimentEnabled(experiments.NeverSuspend)
}

func (h *BudgetBreachHandler) shouldSkipNeverSuspend(agent *store.Agent) bool {
	return h.neverSuspendEnforced() && agent != nil && agent.SuspendPolicy == store.SuspendPolicyNever
}

// NeverSuspendSkipped returns the cumulative count of running agents skipped
// during suspend_and_pause sweeps due to an active never_suspend policy (D10).
func (h *BudgetBreachHandler) NeverSuspendSkipped() int64 {
	if h == nil {
		return 0
	}
	return h.neverSuspendSkipped.Load()
}

// CannotSuspendSkipped returns the cumulative count of running agents skipped
// during suspend_and_pause sweeps because their runtime or harness does not
// support suspend/resume.
func (h *BudgetBreachHandler) CannotSuspendSkipped() int64 {
	if h == nil {
		return 0
	}
	return h.cannotSuspendSkipped.Load()
}

// Wait blocks until all in-flight asynchronous threshold-crossing tasks finish.
func (h *BudgetBreachHandler) Wait() {
	if h == nil {
		return
	}
	h.wg.Wait()
}

// WaitContext blocks until all in-flight asynchronous threshold-crossing tasks
// finish or ctx is cancelled.
func (h *BudgetBreachHandler) WaitContext(ctx context.Context) error {
	if h == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// OnThresholdCrossing is the BudgetThresholdHook callback. It never blocks the
// ingest request: it hands off asynchronously to a bounded background task
// detached from the caller's request cancellation.
func (h *BudgetBreachHandler) OnThresholdCrossing(ctx context.Context, crossing BudgetThresholdCrossing) {
	if !h.enabled() {
		return
	}
	baseCtx := context.Background()
	if h.server != nil {
		baseCtx = h.server.lifetimeCtx()
	}
	if baseCtx.Err() != nil {
		return
	}

	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		select {
		case h.sem <- struct{}{}:
			defer func() { <-h.sem }()
		case <-baseCtx.Done():
			return
		}
		h.handleCrossing(baseCtx, crossing)
	}()
}

func crossingIDFor(c BudgetThresholdCrossing) string {
	if c.StateID != "" {
		return fmt.Sprintf("%s:%d", c.StateID, c.StateVersion)
	}
	return fmt.Sprintf("%s:%s:%s:%s:%d:%d",
		c.LimitDefID, c.ScopeKind, c.ScopeID, c.ProjectScopeID,
		c.WindowStartUTC.UTC().Unix(), c.StateVersion)
}

func highestThresholdPct(bits int64) int {
	switch {
	case bits&store.UsageBudgetThresholdBit100 != 0:
		return 100
	case bits&store.UsageBudgetThresholdBit80 != 0:
		return 80
	case bits&store.UsageBudgetThresholdBit50 != 0:
		return 50
	default:
		return 0
	}
}

func budgetNotificationStatusForPct(pct int) string {
	switch pct {
	case 100:
		return store.NotificationStatusBudgetExhausted
	case 80:
		return store.NotificationStatusBudgetWarn80
	default:
		return store.NotificationStatusBudgetWarn50
	}
}

func (h *BudgetBreachHandler) handleCrossing(baseCtx context.Context, crossing BudgetThresholdCrossing) {
	defer func() {
		if r := recover(); r != nil {
			h.logger.Error("token budget breach handler panicked; recovered",
				"limit", crossing.LimitName,
				"scope_kind", crossing.ScopeKind,
				"scope_id", crossing.ScopeID,
				"panic_type", fmt.Sprintf("%T", r))
		}
	}()

	if !h.enabled() {
		return
	}

	crossedBits := crossing.CrossedBits
	if crossedBits == 0 {
		return
	}
	highestPct := highestThresholdPct(crossedBits)
	if highestPct == 0 {
		return
	}

	// 1. On exhaustion with a running-work action, perform DB-only scope
	// discovery and durably persist interventions BEFORE any broker I/O.
	// Each step gets its own independent timeout derived from baseCtx so a slow
	// or failing step can never consume the budget of the notification claim or
	// durable writes (R1).
	var (
		toNotice                  []store.Agent
		interventionNoticeTargets []usagequota.NoticeTarget
		ivCrossing                usagequota.InterventionCrossing
		skippedNeverSuspendSlugs  []string
		skippedCannotSuspendSlugs []string
	)
	if crossing.NewState == store.UsageBudgetStateExhausted {
		if h.server != nil && h.server.operationalQuotasEnabled() && usagequota.IsRunningWorkAction(crossing.TokenAction) && h.interventions != nil {
			sweepCtx, cancel := context.WithTimeout(baseCtx, budgetSweepEnqueueTimeout)
			ivCrossing = usagequota.InterventionCrossing{
				CrossingID:     crossingIDFor(crossing),
				LimitDefID:     crossing.LimitDefID,
				LimitName:      crossing.LimitName,
				Unit:           crossing.Unit,
				ScopeKind:      crossing.ScopeKind,
				ScopeID:        crossing.ScopeID,
				ProjectScopeID: crossing.ProjectScopeID,
				WindowStartUTC: crossing.WindowStartUTC.UTC(),
				WindowEndUTC:   crossing.WindowEndUTC.UTC(),
				Consumed:       crossing.Consumed,
				Cap:            crossing.Cap,
				Action:         crossing.TokenAction,
			}
			cands, err := h.findRunningAgentsInScope(sweepCtx, crossing)
			if err != nil {
				h.logger.Warn("quota intervention sweep failed to enumerate agents in scope",
					"limit", crossing.LimitName, "scope_kind", crossing.ScopeKind, "scope_id", crossing.ScopeID, "error", err)
			} else if len(cands) > 0 {
				ivCands := make([]usagequota.InterventionCandidate, len(cands))
				for i := range cands {
					ivCands[i] = usagequota.InterventionCandidate{
						Agent:      cands[i].agent,
						Generation: cands[i].generation,
					}
				}
				sched := h.interventions.ScheduleFromCrossing(sweepCtx, ivCrossing, ivCands)
				interventionNoticeTargets = sched.ToNotice
				skippedNeverSuspendSlugs = sched.SkippedNeverSuspend
				skippedCannotSuspendSlugs = sched.SkippedCannotSuspend
			}
			cancel()
		} else if crossing.TokenAction == store.TokenActionSuspendAndPause {
			sweepCtx, cancel := context.WithTimeout(baseCtx, budgetSweepEnqueueTimeout)
			toNotice, skippedNeverSuspendSlugs, skippedCannotSuspendSlugs = h.enqueueSuspendSweep(sweepCtx, crossing)
			cancel()
		}
	}

	// 2. Deduplicated threshold notifications via CAS on thresholds_notified
	// under their own independent timeout (never starved by broker notices).
	// Loss window: because handleCrossing runs in memory after the evaluator's
	// CAS, a process crash or transient DB error before enqueue/claim can lose
	// that crossing's sweep or notifications (durable sweep-level enqueue is
	// tracked as a follow-up), and a crash between CAS-claim and notification
	// write loses that notification.
	notifyCtx, notifyCancel := context.WithTimeout(baseCtx, budgetNotifyTaskTimeout)
	h.claimAndSendNotifications(notifyCtx, crossing, crossedBits, skippedNeverSuspendSlugs, skippedCannotSuspendSlugs)
	notifyCancel()

	// 3. Emit usage.budget analytics event once per crossing under its own timeout.
	analyticsCtx, analyticsCancel := context.WithTimeout(baseCtx, budgetAnalyticsEmitTimeout)
	h.emitUsageBudgetEvent(analyticsCtx, crossing, highestPct)
	analyticsCancel()

	// 4. Send best-effort running-agent notices AFTER all durable enqueues and
	// user notifications have completed, with bounded concurrency and per-agent
	// short timeouts so hanging brokers can never drop enqueues or notifications.
	if len(interventionNoticeTargets) > 0 && h.interventions != nil {
		h.interventions.DispatchNotices(baseCtx, ivCrossing, interventionNoticeTargets)
	}
	if len(toNotice) > 0 {
		h.sendSuspendNotices(baseCtx, crossing, toNotice)
	}
}

func (h *BudgetBreachHandler) emitUsageBudgetEvent(ctx context.Context, crossing BudgetThresholdCrossing, thresholdPct int) {
	if h.analyticsSinkFn == nil {
		return
	}
	sink := h.analyticsSinkFn()
	if sink == nil {
		return
	}

	now := h.now()
	hubID := ""
	if h.server != nil {
		hubID = h.server.HubID()
	}
	producerNS := hubID
	if producerNS == "" {
		producerNS = "scion-hub"
	}
	cid := crossingIDFor(crossing)
	env := telemetrycontract.NewEnvelope(telemetrycontract.EventTypeUsageBudget, cid, producerNS, now, now)
	env.HubID = hubID
	env.ProducerBuild = version.Short()
	switch crossing.ScopeKind {
	case store.UsageScopeKindProject:
		env.ProjectID = crossing.ScopeID
	case store.UsageScopeKindUserProject, store.UsageScopeKindGroup:
		if crossing.ProjectScopeID != "" {
			env.ProjectID = crossing.ProjectScopeID
		}
	}

	ev := &telemetrycontract.UsageBudgetEvent{
		Envelope:       env,
		CrossingID:     cid,
		StateID:        crossing.StateID,
		LimitName:      crossing.LimitName,
		LimitDefID:     crossing.LimitDefID,
		Unit:           crossing.Unit,
		ScopeKind:      crossing.ScopeKind,
		ScopeID:        crossing.ScopeID,
		ProjectScopeID: crossing.ProjectScopeID,
		WindowStartUTC: telemetrycontract.FormatTS(crossing.WindowStartUTC),
		WindowEndUTC:   telemetrycontract.FormatTS(crossing.WindowEndUTC),
		PrevState:      crossing.PrevState,
		NewState:       crossing.NewState,
		ThresholdPct:   thresholdPct,
		Consumed:       crossing.Consumed,
		Cap:            crossing.Cap,
		TokenAction:    crossing.TokenAction,
		StateVersion:   crossing.StateVersion,
	}

	payload, err := telemetrycontract.Marshal(ev)
	if err != nil {
		h.analyticsErrors.Add(1)
		h.logger.Warn("failed to marshal usage.budget analytics event",
			"crossing_id", cid, "error", err)
		return
	}

	emitCtx, cancel := context.WithTimeout(ctx, budgetAnalyticsEmitTimeout)
	defer cancel()
	if err := sink.Emit(emitCtx, payload); err != nil {
		h.analyticsErrors.Add(1)
		h.logger.Warn("failed to emit usage.budget analytics event",
			"crossing_id", cid, "error", err)
	}
}

func (h *BudgetBreachHandler) claimAndSendNotifications(
	ctx context.Context,
	crossing BudgetThresholdCrossing,
	crossedBits int64,
	skippedNeverSuspendSlugs []string,
	skippedCannotSuspendSlugs []string,
) {
	var (
		claimedRow  *store.UsageBudgetState
		bitsToClaim int64
	)

	for attempt := 0; attempt < maxBudgetEvalCASRetries; attempt++ {
		var (
			row *store.UsageBudgetState
			err error
		)
		if crossing.StateID != "" {
			row, err = h.store.GetUsageBudgetStateByID(ctx, crossing.StateID)
		} else {
			row, err = h.store.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
				LimitDefinitionID: crossing.LimitDefID,
				ScopeKind:         crossing.ScopeKind,
				ScopeID:           crossing.ScopeID,
				ProjectScopeID:    crossing.ProjectScopeID,
				WindowStartUTC:    crossing.WindowStartUTC,
			})
		}
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				h.notifyErrors.Add(1)
				h.logger.Warn("failed to load usage_budget_state for notification claim",
					"limit", crossing.LimitName, "scope_kind", crossing.ScopeKind, "scope_id", crossing.ScopeID, "error", err)
			}
			return
		}
		now := h.now()
		if !row.WindowEndUTC.After(now) {
			return
		}
		if row.OverrideUntil != nil && row.OverrideUntil.After(now) {
			return
		}
		// Reject stale async crossings after the budget was re-evaluated
		// (e.g., cap raised or removed) so a delayed goroutine cannot stamp
		// ThresholdsNotified for unmet thresholds or emit a false alert.
		if row.State != store.UsageBudgetStateWarn && row.State != store.UsageBudgetStateExhausted {
			return
		}
		if row.CapAtEval <= 0 {
			return
		}
		stillMetBits := budgetThresholdBitsForRatio(row.ConsumedAtEval, row.CapAtEval)
		if row.State == store.UsageBudgetStateWarn {
			stillMetBits &^= store.UsageBudgetThresholdBit100
		}

		bitsToClaim = (crossedBits & stillMetBits) &^ row.ThresholdsNotified
		if bitsToClaim == 0 {
			// Already notified (another concurrent crossing won, or an override
			// preserved thresholds_notified without clearing bits), or no longer
			// crossed under the current row state.
			return
		}

		candidate := *row
		candidate.ThresholdsNotified = row.ThresholdsNotified | bitsToClaim
		swapped, swapErr := h.store.CompareAndSwapUsageBudgetState(ctx, row.StateVersion, &candidate)
		if swapErr != nil {
			if errors.Is(swapErr, store.ErrBudgetStateConflict) {
				continue
			}
			h.notifyErrors.Add(1)
			h.logger.Warn("failed to CAS thresholds_notified before sending budget notification",
				"state_id", row.ID, "error", swapErr)
			return
		}
		claimedRow = swapped
		break
	}
	if claimedRow == nil || bitsToClaim == 0 {
		return
	}

	pct := highestThresholdPct(bitsToClaim)
	if pct == 0 {
		return
	}

	recipients, err := h.resolveNotificationRecipients(ctx, crossing, pct)
	if err != nil {
		h.notifyErrors.Add(1)
		h.logger.Warn("failed to resolve budget notification recipients",
			"limit", crossing.LimitName, "scope_kind", crossing.ScopeKind, "scope_id", crossing.ScopeID, "error", err)
		return
	}
	if len(recipients) == 0 {
		return
	}

	// Populate Consumed/Cap/WindowEndUTC from the claimed row so the message
	// reflects current values even if the cap or usage changed while the async
	// crossing was in flight.
	msgCrossing := crossing
	msgCrossing.Consumed = claimedRow.ConsumedAtEval
	msgCrossing.Cap = claimedRow.CapAtEval
	if !claimedRow.WindowEndUTC.IsZero() {
		msgCrossing.WindowEndUTC = claimedRow.WindowEndUTC
	}
	msg := formatBudgetThresholdNotificationMessageAt(msgCrossing, pct, h.now(), skippedNeverSuspendSlugs, skippedCannotSuspendSlugs)
	status := budgetNotificationStatusForPct(pct)
	projectID := ""
	switch crossing.ScopeKind {
	case store.UsageScopeKindProject:
		projectID = crossing.ScopeID
	case store.UsageScopeKindUserProject, store.UsageScopeKindGroup:
		projectID = crossing.ProjectScopeID
	}

	for _, uid := range recipients {
		if err := h.server.writeUserNotification(ctx, userNotice{
			Kind:             store.NotificationKindBudgetThreshold,
			ResourceType:     store.NotificationResourceBudget,
			ResourceID:       claimedRow.ID,
			Status:           status,
			ProjectID:        projectID,
			SubscriberUserID: uid,
			Message:          msg,
		}); err != nil {
			h.notifyErrors.Add(1)
			h.logger.Warn("failed to write budget threshold notification",
				"state_id", claimedRow.ID, "subscriber_id", uid, "threshold_pct", pct, "error", err)
		}
	}
}

func (h *BudgetBreachHandler) resolveNotificationRecipients(
	ctx context.Context,
	crossing BudgetThresholdCrossing,
	thresholdPct int,
) ([]string, error) {
	switch crossing.ScopeKind {
	case store.UsageScopeKindUser, store.UsageScopeKindUserProject:
		if crossing.ScopeID == "" {
			return nil, nil
		}
		return []string{crossing.ScopeID}, nil

	case store.UsageScopeKindProject:
		members, err := h.store.ListProjectMembers(ctx, crossing.ScopeID)
		if err != nil {
			return nil, fmt.Errorf("list project members: %w", err)
		}
		seen := make(map[string]struct{}, len(members))
		out := make([]string, 0, len(members))
		for _, m := range members {
			if m == nil || m.UserID == "" {
				continue
			}
			if m.Role != store.ProjectRoleOwner && m.Role != store.ProjectRoleAdmin {
				continue
			}
			if _, dup := seen[m.UserID]; dup {
				continue
			}
			seen[m.UserID] = struct{}{}
			out = append(out, m.UserID)
		}
		sort.Strings(out)
		return out, nil

	case store.UsageScopeKindGroup:
		return h.resolveGroupNotificationRecipients(ctx, crossing.ScopeID, thresholdPct)

	default:
		return nil, nil
	}
}

func (h *BudgetBreachHandler) resolveGroupNotificationRecipients(
	ctx context.Context,
	groupID string,
	thresholdPct int,
) ([]string, error) {
	if groupID == "" {
		return nil, nil
	}
	now := h.now()
	capLimit := h.maxGroupNotifyRecipients
	if capLimit <= 0 {
		capLimit = defaultMaxBudgetGroupNotifyRecipients
	}

	directMembers, err := h.store.GetGroupMembers(ctx, groupID)
	if err != nil {
		return nil, fmt.Errorf("get group members: %w", err)
	}

	// Always include group owner + admins first (for both soft and hard thresholds).
	seen := make(map[string]struct{}, len(directMembers))
	admins := make([]string, 0, len(directMembers))
	plainUsers := make([]string, 0, len(directMembers))
	var childGroups []string

	for _, m := range directMembers {
		if m.ExpiresAt != nil && !m.ExpiresAt.After(now) {
			continue
		}
		switch m.MemberType {
		case store.GroupMemberTypeUser:
			if m.MemberID == "" {
				continue
			}
			if m.Role == store.GroupMemberRoleOwner || m.Role == store.GroupMemberRoleAdmin {
				if _, dup := seen[m.MemberID]; !dup {
					seen[m.MemberID] = struct{}{}
					admins = append(admins, m.MemberID)
				}
			} else if thresholdPct >= 100 {
				plainUsers = append(plainUsers, m.MemberID)
			}
		case store.GroupMemberTypeGroup:
			if thresholdPct >= 100 && m.MemberID != "" {
				childGroups = append(childGroups, m.MemberID)
			}
		}
	}

	sort.Strings(admins)
	if thresholdPct < 100 {
		if len(admins) > capLimit {
			h.logger.Warn("budget group notification recipients truncated at cap",
				"group_id", groupID, "threshold_pct", thresholdPct, "total", len(admins), "cap", capLimit)
			return admins[:capLimit], nil
		}
		return admins, nil
	}

	// At 100%, also include plain direct members and effective user members from
	// nested child groups (cycle-safe BFS, skipping expired memberships).
	visitedGroups := map[string]struct{}{groupID: {}}
	for len(childGroups) > 0 {
		gid := childGroups[0]
		childGroups = childGroups[1:]
		if _, visited := visitedGroups[gid]; visited {
			continue
		}
		visitedGroups[gid] = struct{}{}

		subMembers, subErr := h.store.GetGroupMembers(ctx, gid)
		if subErr != nil {
			h.logger.Warn("failed to load nested group members for budget notification",
				"parent_group_id", groupID, "child_group_id", gid, "error", subErr)
			continue
		}
		for _, sm := range subMembers {
			if sm.ExpiresAt != nil && !sm.ExpiresAt.After(now) {
				continue
			}
			switch sm.MemberType {
			case store.GroupMemberTypeUser:
				if sm.MemberID != "" {
					plainUsers = append(plainUsers, sm.MemberID)
				}
			case store.GroupMemberTypeGroup:
				if sm.MemberID != "" {
					if _, visited := visitedGroups[sm.MemberID]; !visited {
						childGroups = append(childGroups, sm.MemberID)
					}
				}
			}
		}
	}

	dedupPlain := make([]string, 0, len(plainUsers))
	for _, uid := range plainUsers {
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		dedupPlain = append(dedupPlain, uid)
	}
	sort.Strings(dedupPlain)

	out := make([]string, 0, len(admins)+len(dedupPlain))
	out = append(out, admins...)
	out = append(out, dedupPlain...)
	if len(out) > capLimit {
		h.logger.Warn("budget group notification recipients truncated at cap",
			"group_id", groupID, "threshold_pct", thresholdPct, "total", len(out), "cap", capLimit)
		out = out[:capLimit]
	}
	return out, nil
}

func formatBudgetThresholdNotificationMessage(
	crossing BudgetThresholdCrossing,
	thresholdPct int,
	skippedNeverSuspendSlugs []string,
	skippedCannotSuspendSlugs []string,
) string {
	return formatBudgetThresholdNotificationMessageAt(crossing, thresholdPct, time.Now().UTC(), skippedNeverSuspendSlugs, skippedCannotSuspendSlugs)
}

func formatBudgetThresholdNotificationMessageAt(
	crossing BudgetThresholdCrossing,
	thresholdPct int,
	now time.Time,
	skippedNeverSuspendSlugs []string,
	skippedCannotSuspendSlugs []string,
) string {
	scopeLabel := fmt.Sprintf("%s %s", crossing.ScopeKind, crossing.ScopeID)
	if crossing.ProjectScopeID != "" {
		scopeLabel = fmt.Sprintf("%s %s (project %s)", crossing.ScopeKind, crossing.ScopeID, crossing.ProjectScopeID)
	}
	isCost := crossing.Unit == store.LimitUnitUSDMicros
	isQuota := crossing.Unit == store.LimitUnitQuotaMillis
	var msg string
	if isQuota {
		usedPct := 0
		if crossing.Cap > 0 && crossing.Consumed > 0 {
			usedPct = int((float64(crossing.Consumed) / float64(crossing.Cap)) * 100)
		}
		elapsedPct := 0
		if crossing.WindowEndUTC.After(crossing.WindowStartUTC) {
			totalDur := crossing.WindowEndUTC.Sub(crossing.WindowStartUTC)
			elapsed := now.Sub(crossing.WindowStartUTC)
			if elapsed < 0 {
				elapsed = 0
			} else if elapsed > totalDur {
				elapsed = totalDur
			}
			elapsedPct = int((float64(elapsed) / float64(totalDur)) * 100)
		}
		remaining := crossing.Cap - crossing.Consumed
		if remaining < 0 {
			remaining = 0
		}
		if thresholdPct >= 100 {
			msg = fmt.Sprintf(
				"Operational quota exhausted (100%%): %s for %s reached %s/%s units (%d%% used, %d%% of week elapsed, %s left; action: %s, resets %s)",
				crossing.LimitName, scopeLabel,
				usagequota.FormatQuotaUnitsHuman(crossing.Consumed),
				usagequota.FormatQuotaUnitsHuman(crossing.Cap),
				usedPct, elapsedPct,
				usagequota.FormatQuotaUnitsHuman(remaining),
				crossing.TokenAction, crossing.WindowEndUTC.UTC().Format(time.RFC3339),
			)
			if len(skippedNeverSuspendSlugs) > 0 {
				msg += fmt.Sprintf("; not suspended (never_suspend): %s", strings.Join(skippedNeverSuspendSlugs, ", "))
			}
			if len(skippedCannotSuspendSlugs) > 0 {
				msg += fmt.Sprintf("; not suspended (cannot suspend): %s", strings.Join(skippedCannotSuspendSlugs, ", "))
			}
		} else {
			msg = fmt.Sprintf(
				"Operational quota warning (%d%%): %s for %s reached %s/%s units (%d%% used, %d%% of week elapsed, %s left; resets %s)",
				thresholdPct, crossing.LimitName, scopeLabel,
				usagequota.FormatQuotaUnitsHuman(crossing.Consumed),
				usagequota.FormatQuotaUnitsHuman(crossing.Cap),
				usedPct, elapsedPct,
				usagequota.FormatQuotaUnitsHuman(remaining),
				crossing.WindowEndUTC.UTC().Format(time.RFC3339),
			)
		}
		return msg
	}
	if thresholdPct >= 100 {
		if isCost {
			msg = fmt.Sprintf(
				"Estimated cost budget exhausted (100%%): %s for %s reached %s/%s est. (action: %s, resets %s)",
				crossing.LimitName, scopeLabel, pricing.FormatUSDMicros(crossing.Consumed), pricing.FormatUSDMicros(crossing.Cap),
				crossing.TokenAction, crossing.WindowEndUTC.UTC().Format(time.RFC3339),
			)
		} else {
			msg = fmt.Sprintf(
				"Token budget exhausted (100%%): %s for %s reached %d/%d tokens (action: %s, resets %s)",
				crossing.LimitName, scopeLabel, crossing.Consumed, crossing.Cap,
				crossing.TokenAction, crossing.WindowEndUTC.UTC().Format(time.RFC3339),
			)
		}
		if len(skippedNeverSuspendSlugs) > 0 {
			msg += fmt.Sprintf("; not suspended (never_suspend): %s", strings.Join(skippedNeverSuspendSlugs, ", "))
		}
		if len(skippedCannotSuspendSlugs) > 0 {
			msg += fmt.Sprintf("; not suspended (cannot suspend): %s", strings.Join(skippedCannotSuspendSlugs, ", "))
		}
	} else {
		if isCost {
			msg = fmt.Sprintf(
				"Estimated cost budget warning (%d%%): %s for %s reached %s/%s est. (resets %s)",
				thresholdPct, crossing.LimitName, scopeLabel, pricing.FormatUSDMicros(crossing.Consumed), pricing.FormatUSDMicros(crossing.Cap),
				crossing.WindowEndUTC.UTC().Format(time.RFC3339),
			)
		} else {
			msg = fmt.Sprintf(
				"Token budget warning (%d%%): %s for %s reached %d/%d tokens (resets %s)",
				thresholdPct, crossing.LimitName, scopeLabel, crossing.Consumed, crossing.Cap,
				crossing.WindowEndUTC.UTC().Format(time.RFC3339),
			)
		}
	}
	return msg
}

type budgetSuspendCandidate struct {
	agent      store.Agent
	generation int
}

// enqueueSuspendSweep enumerates running agents in scope of an exhausted
// suspend_and_pause budget and enqueues an idempotent durablequeue item keyed
// by (crossing_id, run_id) delayed by h.gracePeriod (~30s). Performs zero
// broker I/O so slow or unreachable brokers can never starve durable enqueues
// or threshold notifications (R1). Returns the agents to receive best-effort
// notices plus sorted slugs of running agents skipped due to never_suspend
// (D10) or non-resumable runtime/harness (R2).
func (h *BudgetBreachHandler) enqueueSuspendSweep(
	ctx context.Context,
	crossing BudgetThresholdCrossing,
) (toNotice []store.Agent, skippedNeverSuspend []string, skippedCannotSuspend []string) {
	now := h.now()
	if !crossing.WindowEndUTC.After(now) {
		return nil, nil, nil
	}

	// Verify the state row is still exhausted and not under an active override
	// before enqueuing suspends.
	if crossing.StateID != "" {
		row, err := h.store.GetUsageBudgetStateByID(ctx, crossing.StateID)
		if err != nil {
			return nil, nil, nil
		}
		if row.State != store.UsageBudgetStateExhausted ||
			(row.OverrideUntil != nil && row.OverrideUntil.After(now)) {
			return nil, nil, nil
		}
	}

	candidates, err := h.findRunningAgentsInScope(ctx, crossing)
	if err != nil {
		h.logger.Warn("token budget suspend sweep failed to enumerate agents in scope",
			"limit", crossing.LimitName, "scope_kind", crossing.ScopeKind, "scope_id", crossing.ScopeID, "error", err)
		return nil, nil, nil
	}
	if len(candidates) == 0 {
		return nil, nil, nil
	}

	cid := crossingIDFor(crossing)
	notBefore := now.Add(h.gracePeriod)

	enqueuedAny := false
	for _, cand := range candidates {
		a := cand.agent
		label := a.Slug
		if label == "" {
			label = a.ID
		}
		if h.shouldSkipNeverSuspend(&a) {
			h.neverSuspendSkipped.Add(1)
			h.logger.Info("token budget suspend sweep: skipping agent with never_suspend policy",
				"agent_id", a.ID, "agent_slug", a.Slug, "run_id", a.RunID,
				"limit", crossing.LimitName, "crossing_id", cid)
			skippedNeverSuspend = append(skippedNeverSuspend, label)
			continue
		}
		if ok, harnessType, skipReason := h.server.harnessSupportsResume(ctx, &a); !ok {
			h.cannotSuspendSkipped.Add(1)
			h.logger.Info("token budget suspend sweep: skipping non-resumable agent",
				"agent_id", a.ID, "agent_slug", a.Slug, "run_id", a.RunID,
				"harness", harnessType, "reason", skipReason,
				"limit", crossing.LimitName, "crossing_id", cid)
			skippedCannotSuspend = append(skippedCannotSuspend, label)
			continue
		}

		if h.queue == nil {
			continue
		}
		toNotice = append(toNotice, a)
		payload := BudgetSuspendPayload{
			CrossingID:     cid,
			StateID:        crossing.StateID,
			LimitName:      crossing.LimitName,
			LimitDefID:     crossing.LimitDefID,
			Unit:           crossing.Unit,
			ScopeKind:      crossing.ScopeKind,
			ScopeID:        crossing.ScopeID,
			ProjectScopeID: crossing.ProjectScopeID,
			WindowStartUTC: crossing.WindowStartUTC.UTC(),
			WindowEndUTC:   crossing.WindowEndUTC.UTC(),
			Cap:            crossing.Cap,
			TokenAction:    crossing.TokenAction,
			AgentID:        a.ID,
			RunID:          a.RunID,
			Generation:     cand.generation,
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			h.logger.Warn("token budget suspend sweep: marshal payload failed",
				"agent_id", a.ID, "error", err)
			continue
		}
		dedupKey := fmt.Sprintf("budget-suspend:%s:%s", cid, a.RunID)
		_, err = h.queue.Enqueue(ctx, nil, durablequeue.Item{
			Kind:      usageBudgetSuspendQueueKind,
			DedupKey:  dedupKey,
			Payload:   raw,
			NotBefore: notBefore,
		})
		if err != nil && !errors.Is(err, durablequeue.ErrDuplicate) {
			h.logger.Warn("token budget suspend sweep: enqueue failed",
				"agent_id", a.ID, "run_id", a.RunID, "dedup_key", dedupKey, "error", err)
			continue
		}
		enqueuedAny = true
	}

	if enqueuedAny && h.queue != nil {
		h.queue.Wake(usageBudgetSuspendQueueKind)
	}
	sort.Strings(skippedNeverSuspend)
	sort.Strings(skippedCannotSuspend)
	return toNotice, skippedNeverSuspend, skippedCannotSuspend
}

// sendSuspendNotices dispatches best-effort running-agent grace-period notices
// concurrently with bounded parallelism and per-agent short timeouts AFTER all
// durable suspend items and user notifications have already been written (R1).
func formatBudgetSuspendNoticeMessage(crossing BudgetThresholdCrossing, gracePeriod time.Duration) string {
	switch crossing.Unit {
	case store.LimitUnitUSDMicros:
		return fmt.Sprintf(
			"Estimated cost budget exhausted (%s: %s/%s est.). This agent will be gracefully suspended shortly (grace period %s); please wrap up and save your work.",
			crossing.LimitName, pricing.FormatUSDMicros(crossing.Consumed), pricing.FormatUSDMicros(crossing.Cap), gracePeriod.Truncate(time.Second),
		)
	case store.LimitUnitQuotaMillis:
		return fmt.Sprintf(
			"Operational quota exhausted (%s: %s/%s units). This agent will be gracefully suspended shortly (grace period %s); please wrap up and save your work.",
			crossing.LimitName, usagequota.FormatQuotaUnitsHuman(crossing.Consumed), usagequota.FormatQuotaUnitsHuman(crossing.Cap), gracePeriod.Truncate(time.Second),
		)
	default:
		return fmt.Sprintf(
			"Token budget exhausted (%s: %d/%d tokens). This agent will be gracefully suspended shortly (grace period %s); please wrap up and save your work.",
			crossing.LimitName, crossing.Consumed, crossing.Cap, gracePeriod.Truncate(time.Second),
		)
	}
}

func (h *BudgetBreachHandler) sendSuspendNotices(
	baseCtx context.Context,
	crossing BudgetThresholdCrossing,
	agents []store.Agent,
) {
	dispatcher := h.server.GetDispatcher()
	if dispatcher == nil || len(agents) == 0 {
		return
	}
	timeout := h.noticeTimeout
	if timeout <= 0 {
		timeout = budgetNoticeDispatchTimeout
	}
	noticeMsg := formatBudgetSuspendNoticeMessage(crossing, h.gracePeriod)

	sem := make(chan struct{}, budgetNoticeConcurrency)
	var wg sync.WaitGroup
	for i := range agents {
		a := agents[i]
		if a.RuntimeBrokerID == "" {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-baseCtx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(agent store.Agent) {
			defer wg.Done()
			defer func() { <-sem }()
			noticeCtx, cancel := context.WithTimeout(baseCtx, timeout)
			defer cancel()
			if err := dispatchWithBrokerRetry(noticeCtx, h.server.deliveryMarker(), h.server.recordLog(), dispatcher, &agent, noticeMsg, false, nil); err != nil {
				h.logger.Warn("token budget suspend sweep: failed to send running-agent notice",
					"agent_id", agent.ID, "run_id", agent.RunID, "error", err)
			}
		}(a)
	}
	wg.Wait()
}

func (h *BudgetBreachHandler) findRunningAgentsInScope(
	ctx context.Context,
	crossing BudgetThresholdCrossing,
) ([]budgetSuspendCandidate, error) {
	if crossing.ScopeKind == store.UsageScopeKindAgent {
		if crossing.ScopeID == "" {
			return nil, nil
		}
		a, err := h.store.GetAgent(ctx, crossing.ScopeID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, nil
			}
			return nil, fmt.Errorf("get agent %s: %w", crossing.ScopeID, err)
		}
		if a == nil || !a.DeletedAt.IsZero() || a.Phase != string(state.PhaseRunning) || isShellAgent(a) || a.RunID == "" {
			return nil, nil
		}
		var generation int
		if attr, attrErr := h.store.GetRunAttribution(ctx, a.RunID); attrErr == nil && attr != nil {
			generation = attr.Generation
		}
		return []budgetSuspendCandidate{{agent: *a, generation: generation}}, nil
	}

	filter := store.AgentFilter{
		Phase: string(state.PhaseRunning),
	}
	switch crossing.ScopeKind {
	case store.UsageScopeKindProject:
		filter.ProjectID = crossing.ScopeID
	case store.UsageScopeKindUserProject:
		filter.ProjectID = crossing.ProjectScopeID
	case store.UsageScopeKindGroup:
		if crossing.ProjectScopeID != "" {
			filter.ProjectID = crossing.ProjectScopeID
		}
	}

	// Cache effective group membership checks per billing user for group scopes.
	groupMatchCache := map[string]bool{}
	var out []budgetSuspendCandidate
	cursor := ""
	for {
		res, err := h.store.ListAgents(ctx, filter, store.ListOptions{
			Limit:          budgetAgentListPageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return nil, fmt.Errorf("list running agents: %w", err)
		}
		for i := range res.Items {
			a := res.Items[i]
			if !a.DeletedAt.IsZero() || a.Phase != string(state.PhaseRunning) {
				continue
			}
			// Shell agents are exempt from token budgets (D8).
			if isShellAgent(&a) {
				continue
			}
			if a.RunID == "" {
				continue
			}

			var billingUserID string
			var generation int
			if attr, attrErr := h.store.GetRunAttribution(ctx, a.RunID); attrErr != nil {
				if !errors.Is(attrErr, store.ErrNotFound) {
					h.logger.Warn("token budget suspend sweep: failed to load run attribution",
						"agent_id", a.ID, "run_id", a.RunID, "error", attrErr)
				}
			} else if attr != nil {
				if attr.BillingUserID != nil {
					billingUserID = *attr.BillingUserID
				}
				generation = attr.Generation
			}

			switch crossing.ScopeKind {
			case store.UsageScopeKindProject:
				// Principal-less agents (billingUserID == "") are in scope ONLY for project budgets.
				if a.ProjectID != crossing.ScopeID {
					continue
				}
			case store.UsageScopeKindUser:
				if billingUserID == "" || billingUserID != crossing.ScopeID {
					continue
				}
			case store.UsageScopeKindUserProject:
				if billingUserID == "" || billingUserID != crossing.ScopeID || a.ProjectID != crossing.ProjectScopeID {
					continue
				}
			case store.UsageScopeKindGroup:
				if billingUserID == "" {
					continue
				}
				if crossing.ProjectScopeID != "" && a.ProjectID != crossing.ProjectScopeID {
					continue
				}
				matched, cached := groupMatchCache[billingUserID]
				if !cached {
					gids, gErr := h.store.GetEffectiveGroups(ctx, billingUserID)
					if gErr != nil {
						h.logger.Warn("token budget suspend sweep: failed to resolve effective groups for user",
							"user_id", billingUserID, "error", gErr)
						continue
					}
					for _, gid := range gids {
						if gid == crossing.ScopeID {
							matched = true
							break
						}
					}
					groupMatchCache[billingUserID] = matched
				}
				if !matched {
					continue
				}
			default:
				continue
			}

			out = append(out, budgetSuspendCandidate{
				agent:      a,
				generation: generation,
			})
		}

		if res.NextCursor == "" || len(res.Items) == 0 {
			break
		}
		cursor = res.NextCursor
	}
	return out, nil
}

// HandleSuspendQueueItem processes one usage.budget_suspend durablequeue item.
// It re-verifies every precondition (experiment, window, policy cap/action,
// budget state & override, agent phase/run_id/generation/shell/never_suspend)
// before dispatching a graceful broker suspend with suspend_reason=budget_exhausted.
func (h *BudgetBreachHandler) HandleSuspendQueueItem(ctx context.Context, item durablequeue.Item) error {
	if !h.enabled() {
		return nil
	}
	var payload BudgetSuspendPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil {
		h.logger.Warn("invalid usage.budget_suspend payload; dropping", "seq", item.Seq, "dedup_key", item.DedupKey, "error", err)
		return nil
	}

	now := h.now()
	// 1. Window still open.
	if !payload.WindowEndUTC.After(now) {
		h.logger.Info("token budget suspend skipped: window closed",
			"agent_id", payload.AgentID, "run_id", payload.RunID, "limit", payload.LimitName)
		return nil
	}

	// 2. Policy revision unchanged: re-resolve effective (cap, action) strictly
	// and confirm cap is unchanged (> 0) and action is still suspend_and_pause.
	if h.quota == nil {
		return nil
	}
	strictCache := newStrictTokenLimitEvalCache(h.quota)
	bindingScope := store.QuotaScopeSystem
	bindingScopeID := ""
	bindingSubject := ""
	switch payload.ScopeKind {
	case store.UsageScopeKindProject:
		bindingScope = store.QuotaScopeProject
		bindingScopeID = payload.ScopeID
	case store.UsageScopeKindUser:
		bindingSubject = payload.ScopeID
		bindingScope = store.QuotaScopeSystem
	case store.UsageScopeKindUserProject:
		bindingSubject = payload.ScopeID
		bindingScope = store.QuotaScopeProject
		bindingScopeID = payload.ProjectScopeID
	case store.UsageScopeKindGroup:
		if payload.ProjectScopeID != "" {
			bindingScope = store.QuotaScopeProject
			bindingScopeID = payload.ProjectScopeID
		}
	default:
		return nil
	}

	var (
		capNow    int64
		actionNow string
		err       error
	)
	if payload.ScopeKind == store.UsageScopeKindGroup {
		capNow, actionNow, err = strictCache.resolveGroupByID(
			ctx, payload.LimitDefID, payload.ScopeID, bindingScope, bindingScopeID,
		)
	} else {
		capNow, actionNow, err = strictCache.resolveByID(
			ctx, payload.LimitDefID, bindingSubject, bindingScope, bindingScopeID,
		)
	}
	if err != nil {
		return fmt.Errorf("re-verify budget policy: %w", err)
	}
	if capNow <= 0 || capNow != payload.Cap || actionNow != store.TokenActionSuspendAndPause {
		h.logger.Info("token budget suspend skipped: policy changed during grace period",
			"agent_id", payload.AgentID, "run_id", payload.RunID,
			"limit", payload.LimitName, "old_cap", payload.Cap, "new_cap", capNow, "new_action", actionNow)
		return nil
	}

	// 3. Budget state still exhausted and no active override.
	var row *store.UsageBudgetState
	if payload.StateID != "" {
		row, err = h.store.GetUsageBudgetStateByID(ctx, payload.StateID)
	} else {
		row, err = h.store.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
			LimitDefinitionID: payload.LimitDefID,
			ScopeKind:         payload.ScopeKind,
			ScopeID:           payload.ScopeID,
			ProjectScopeID:    payload.ProjectScopeID,
			WindowStartUTC:    payload.WindowStartUTC,
		})
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("re-verify budget state: %w", err)
	}
	if row.State != store.UsageBudgetStateExhausted ||
		row.ConsumedAtEval < capNow ||
		(row.OverrideUntil != nil && row.OverrideUntil.After(now)) {
		h.logger.Info("token budget suspend skipped: budget no longer exhausted or overridden",
			"agent_id", payload.AgentID, "run_id", payload.RunID, "state", row.State)
		return nil
	}

	// 4. Agent still exists, running, not shell, not never_suspend, and same run_id/generation.
	agent, err := h.store.GetAgent(ctx, payload.AgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("re-verify agent: %w", err)
	}
	if !agent.DeletedAt.IsZero() || agent.Phase != string(state.PhaseRunning) {
		return nil
	}
	if isShellAgent(agent) {
		return nil
	}
	if h.shouldSkipNeverSuspend(agent) {
		h.neverSuspendSkipped.Add(1)
		h.logger.Info("token budget suspend skipped at dispatch: agent has never_suspend policy",
			"agent_id", agent.ID, "agent_slug", agent.Slug, "run_id", agent.RunID)
		return nil
	}
	if ok, harnessType, skipReason := h.server.harnessSupportsResume(ctx, agent); !ok {
		h.cannotSuspendSkipped.Add(1)
		h.logger.Info("token budget suspend skipped at dispatch: agent runtime/harness does not support suspend",
			"agent_id", agent.ID, "agent_slug", agent.Slug, "run_id", agent.RunID,
			"harness", harnessType, "reason", skipReason)
		return nil
	}
	if agent.RunID != payload.RunID {
		h.logger.Info("token budget suspend skipped: agent run_id changed (replacement run preserved)",
			"agent_id", agent.ID, "expected_run_id", payload.RunID, "current_run_id", agent.RunID)
		return nil
	}
	if payload.Generation > 0 {
		if attr, attrErr := h.store.GetRunAttribution(ctx, agent.RunID); attrErr == nil && attr != nil && attr.Generation != payload.Generation {
			h.logger.Info("token budget suspend skipped: agent generation changed",
				"agent_id", agent.ID, "expected_gen", payload.Generation, "current_gen", attr.Generation)
			return nil
		}
	}

	// 5. Dispatch graceful broker suspend via Hub's existing broker suspend lifecycle.
	// Deliberately skips HasRecentLiveWork and idle/stalled activity checks because
	// suspend_and_pause is hard quota enforcement (after the running-agent grace period).
	return h.server.budgetSuspendAgent(ctx, agent, h.neverSuspendEnforced())
}

// budgetSuspendAgent performs a graceful broker suspend with
// suspend_reason = "budget_exhausted" through the Hub's existing broker suspend
// lifecycle (mirroring Server.autoSuspendAgent in pkg/hub/server.go).
func (s *Server) budgetSuspendAgent(ctx context.Context, agent *store.Agent, respectNeverSuspend bool) error {
	if s == nil || agent == nil {
		return nil
	}
	ctx, cancel := detachStopFromClient(ctx, stopWriteBudget())
	defer cancel()

	if deletionActive(agent) || reincarnationInFlight(agent) {
		slog.Info("Budget suspend: skipping agent with active deletion or reincarnation",
			"agent_id", agent.ID, "agent_name", agent.Name)
		return nil
	}
	endLifecycleOp, ok := s.tryBeginLifecycleOp(agent.ID)
	if !ok {
		return fmt.Errorf("lifecycle operation already in flight for agent %s", agent.ID)
	}
	defer endLifecycleOp()

	dispatcher := s.GetDispatcher()
	var captured *capturedScreen
	if agent.RuntimeBrokerID != "" {
		if dispatcher == nil {
			return fmt.Errorf("cannot budget-suspend agent %s: dispatcher is nil", agent.ID)
		}
		captured = s.preSuspendProbes(ctx, dispatcher, agent, false)
	}

	supersedes := agent.StartClaimID
	preStopRetained := string(state.RetainedSuspendActivity(
		state.Activity(agent.Activity),
		state.Activity(agent.StalledFromActivity),
	))
	preStopMessage := agent.Message

	priorIntent, intentAt, err := s.swapAutoSuspendRunIntent(ctx, agent, store.RunIntentStopped, respectNeverSuspend)
	if errors.Is(err, store.ErrAgentNeverSuspend) {
		s.clearWorkspaceAtStop(ctx, agent)
		slog.Info("Budget suspend: skipping agent with never_suspend policy",
			"agent_id", agent.ID, "agent_name", agent.Name)
		return nil
	}
	if errors.Is(err, store.ErrIdleSuspendPrecondition) {
		s.clearWorkspaceAtStop(ctx, agent)
		return fmt.Errorf("active idle-suspend claim holds agent %s", agent.ID)
	}
	if err != nil {
		s.clearWorkspaceAtStop(ctx, agent)
		return fmt.Errorf("budget suspend intent write failed: %w", err)
	}

	reason := state.SuspendReasonBudgetExhausted
	endAutoSuspend := s.autoSuspending.begin(agent.ID, reason)
	defer endAutoSuspend()
	stopRunID := agent.RunID

	if agent.RuntimeBrokerID != "" {
		if err := syncDispatch(ctx, func(dctx context.Context) error {
			return dispatcher.DispatchAgentStop(dctx, agent)
		}); err != nil {
			s.logStopRunMismatch(agent, "budget-suspend", err)
			s.clearWorkspaceAtStop(ctx, agent)
			if priorIntent == store.RunIntentRunning {
				if _, rerr := s.store.RevertRunIntent(ctx, agent.ID, store.RunIntentStopped, intentAt, store.RunIntentRunning); rerr != nil {
					slog.Error("Budget suspend: intent revert failed",
						"agent_id", agent.ID, "agent_name", agent.Name, "error", rerr)
				}
			}
			return fmt.Errorf("budget suspend dispatch failed: %w", err)
		}
	}

	releaseClaim := func() {
		if agent.RuntimeBrokerID != "" {
			s.releaseSupersededClaim(ctx, agent.ID, supersedes, intentAt)
		}
	}

	var stopResult store.AgentStatusResult
	statusUpdate := store.AgentStatusUpdate{
		Phase:                 string(state.PhaseSuspended),
		ContainerStatus:       "stopped",
		Activity:              "",
		RetainedActivity:      preStopRetained,
		RetainedMessage:       preStopMessage,
		SuspendReason:         string(reason),
		ClearSessionConfirmed: true,
		IfNoActiveIdleClaim:   true,
		Result:                &stopResult,
	}
	recorded, err := s.recordStopStatus(ctx, agent.ID, stopRunID, "budget-suspend", statusUpdate)
	endLifecycleOp()
	if err != nil {
		if s.stopRunStillCurrent(ctx, agent.ID, stopRunID, "budget-suspend (credential revoke)") {
			s.revokeSuspendedCredentials(ctx, agent.ID)
		}
		releaseClaim()
		return fmt.Errorf("budget suspend status update failed: %w", err)
	}
	if !recorded {
		releaseClaim()
		return nil
	}

	s.completeAutoSuspendRecord(ctx, agent, stopRunID, reason)
	s.persistSuspendScreen(ctx, agent.ID, captured)
	releaseClaim()
	endAutoSuspend()
	// Non-blocking in-memory publish; final step of budget suspend so live UIs
	// and NotificationDispatcher watchers receive SUSPENDED with budget_exhausted.
	if s.events != nil {
		s.events.PublishAgentStatus(withPriorAgentActivity(ctx, stopResult.PriorActivity), agent)
	}
	return nil
}

// BudgetBreachHandler returns (lazily constructing on first call) the Hub's
// raw-token budget breach handler.
func (s *Server) BudgetBreachHandler() *BudgetBreachHandler {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	h := s.budgetBreachHandler
	s.mu.RUnlock()
	if h != nil {
		return h
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.budgetBreachHandler == nil && s.store != nil {
		if s.pooledGroupResolver == nil {
			s.pooledGroupResolver = NewPooledGroupResolver(s.store)
		}
		var q durablequeue.Queue
		if s.durableQueue != nil {
			q = s.durableQueue
		}
		s.budgetBreachHandler = NewBudgetBreachHandler(s, q, slog.Default())
	}
	return s.budgetBreachHandler
}

// NewBudgetSuspendDrainer constructs the durablequeue.Drainer for
// usage.budget_suspend items.
func (s *Server) NewBudgetSuspendDrainer() (*durablequeue.Drainer, error) {
	if s == nil || s.durableQueue == nil {
		return nil, nil
	}
	dqs, ok := s.store.(store.DurableQueueStore)
	if !ok || dqs == nil {
		return nil, nil
	}
	h := s.BudgetBreachHandler()
	if h == nil {
		return nil, nil
	}
	pollInterval := 5 * time.Second
	if h.drainerPollInterval > 0 {
		pollInterval = h.drainerPollInterval
	}
	return durablequeue.NewDrainer(durablequeue.DrainerConfig{
		Store: dqs,
		Queue: s.durableQueue,
		Kind:  usageBudgetSuspendQueueKind,
		Handler: func(ctx context.Context, item durablequeue.Item, _ durablequeue.Lease) durablequeue.Result {
			if err := h.HandleSuspendQueueItem(ctx, item); err != nil {
				return durablequeue.Result{Err: err}
			}
			return durablequeue.Result{Done: true}
		},
		Owner:          s.HubID(),
		Enabled:        h.enabled,
		Now:            h.now,
		PollInterval:   pollInterval,
		LeaseDuration:  60 * time.Second,
		HandlerTimeout: 45 * time.Second,
		BatchSize:      10,
	})
}

// startBudgetSuspendDrainer lazily constructs and starts the background
// durablequeue.Drainer for usage.budget_suspend AND the durable
// quota_interventions worker unconditionally. Both check their experiment gates
// live on each tick so enabling or disabling experiments at runtime works
// without restarting the Hub (R3).
func (s *Server) startBudgetSuspendDrainer(ctx context.Context) {
	if s == nil {
		return
	}
	// Ensure evaluator + default breach hook are initialized.
	_ = s.TokenBudgetEvaluator()

	if h := s.BudgetBreachHandler(); h != nil && h.interventions != nil {
		h.interventionMu.Lock()
		if h.interventionCancel == nil {
			ivCtx, ivCancel := context.WithCancel(context.WithoutCancel(ctx))
			ivDone := make(chan struct{})
			h.interventionCancel = ivCancel
			h.interventionDone = ivDone
			go func() {
				defer close(ivDone)
				h.interventions.Run(ivCtx)
			}()
		}
		h.interventionMu.Unlock()
	}

	if s.durableQueue == nil {
		return
	}
	s.mu.Lock()
	if s.budgetSuspendDrainer != nil {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	drainer, err := s.NewBudgetSuspendDrainer()
	if err != nil {
		slog.Warn("failed to construct token budget suspend drainer", "error", err)
		return
	}
	if drainer == nil {
		return
	}

	s.mu.Lock()
	if s.budgetSuspendDrainer != nil {
		s.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	s.budgetSuspendDrainer = drainer
	s.budgetSuspendCancel = cancel
	s.budgetSuspendDone = done
	s.mu.Unlock()

	go func() {
		defer close(done)
		drainer.Run(runCtx)
	}()
}

// stopBudgetSuspendDrainer stops the background usage.budget_suspend drainer
// and quota_interventions worker if started and waits for them to exit within ctx.
func (s *Server) stopBudgetSuspendDrainer(ctx context.Context) {
	if s == nil {
		return
	}
	s.mu.RLock()
	h := s.budgetBreachHandler
	s.mu.RUnlock()
	if h != nil {
		h.interventionMu.Lock()
		ivCancel := h.interventionCancel
		ivDone := h.interventionDone
		h.interventionCancel = nil
		h.interventionDone = nil
		h.interventionMu.Unlock()
		if ivCancel != nil {
			ivCancel()
		}
		if ivDone != nil {
			select {
			case <-ivDone:
			case <-ctx.Done():
			}
		}
	}

	s.mu.Lock()
	cancel := s.budgetSuspendCancel
	done := s.budgetSuspendDone
	s.budgetSuspendDrainer = nil
	s.budgetSuspendCancel = nil
	s.budgetSuspendDone = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
}

// budgetInterventionDeps adapts BudgetBreachHandler / Server to usagequota.InterventionDeps.
type budgetInterventionDeps struct {
	h *BudgetBreachHandler
}

func (d *budgetInterventionDeps) Store() store.Store { return d.h.store }

func (d *budgetInterventionDeps) OperationalQuotasEnabled() bool {
	return d.h != nil && d.h.server != nil && d.h.server.operationalQuotasEnabled()
}

func (d *budgetInterventionDeps) HubID() string {
	if d.h != nil && d.h.server != nil {
		return d.h.server.HubID()
	}
	return ""
}

func (d *budgetInterventionDeps) Now() time.Time { return d.h.now() }

func (d *budgetInterventionDeps) Logger() *slog.Logger { return d.h.logger }

func (d *budgetInterventionDeps) SystemStopBlocked(agent *store.Agent) bool {
	return systemStopBlocked(agent)
}

func (d *budgetInterventionDeps) CanSuspend(ctx context.Context, agent *store.Agent) (bool, string) {
	if d.h.shouldSkipNeverSuspend(agent) {
		d.h.neverSuspendSkipped.Add(1)
		return false, "never_suspend"
	}
	if ok, _, skipReason := d.h.server.harnessSupportsResume(ctx, agent); !ok {
		d.h.cannotSuspendSkipped.Add(1)
		if skipReason == "" {
			skipReason = "cannot_suspend"
		}
		return false, "cannot_suspend: " + skipReason
	}
	return true, ""
}

func (d *budgetInterventionDeps) SendAgentNotice(ctx context.Context, agent *store.Agent, msg string) error {
	dispatcher := d.h.server.GetDispatcher()
	if dispatcher == nil || agent == nil || agent.RuntimeBrokerID == "" {
		return nil
	}
	timeout := d.h.noticeTimeout
	if timeout <= 0 {
		timeout = budgetNoticeDispatchTimeout
	}
	noticeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return dispatchWithBrokerRetry(noticeCtx, d.h.server.deliveryMarker(), d.h.server.recordLog(), dispatcher, agent, msg, false, nil)
}

func (d *budgetInterventionDeps) ExecuteSuspend(ctx context.Context, agent *store.Agent) (usagequota.InterventionExecOutcome, string, error) {
	if err := d.h.server.budgetSuspendAgent(ctx, agent, d.h.neverSuspendEnforced()); err != nil {
		return usagequota.InterventionExecRetryable, "suspend_failed", err
	}
	// Confirm the agent actually reached suspended (never_suspend or deletion/reincarnation
	// returns nil from budgetSuspendAgent without suspending).
	updated, err := d.h.store.GetAgent(ctx, agent.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return usagequota.InterventionExecSkipped, "agent_deleted", nil
		}
		return usagequota.InterventionExecRetryable, "suspend_confirm_failed", err
	}
	if updated.Phase == string(state.PhaseSuspended) {
		return usagequota.InterventionExecDispatched, "suspended", nil
	}
	if d.h.shouldSkipNeverSuspend(updated) {
		return usagequota.InterventionExecSkipped, "never_suspend", nil
	}
	return usagequota.InterventionExecSkipped, "suspend_not_applied:" + updated.Phase, nil
}

func (d *budgetInterventionDeps) ExecuteStop(ctx context.Context, agentID, runID string) (usagequota.InterventionExecOutcome, string, error) {
	res := stopCurrentRunTyped(d.h.server, ctx, agentID, runID, "quota stop_and_pause")
	switch res.Outcome {
	case StopRunOutcomeDispatched:
		return usagequota.InterventionExecDispatched, res.Reason, nil
	case StopRunOutcomeSkipped:
		return usagequota.InterventionExecSkipped, res.Reason, nil
	default:
		return usagequota.InterventionExecRetryable, res.Reason, res.Err
	}
}

// EvaluateStrongestAction recomputes ALL applicable independent rules for
// (agent, billingUserID) at now using LIVE team membership from the store
// (GetEffectiveGroupsForUsers, bypassing any stale pooled/weighted group
// caches), fresh consumption, current caps, window rollover, and active/expired
// overrides.
func (d *budgetInterventionDeps) EvaluateStrongestAction(
	ctx context.Context,
	agent *store.Agent,
	billingUserID string,
	now time.Time,
) (string, []store.QuotaInterventionRuleRef, error) {
	if d.h == nil || d.h.store == nil || d.h.quota == nil || agent == nil {
		return "", nil, nil
	}
	if isShellAgent(agent) {
		return "", nil, nil
	}

	// LIVE team membership query — bypasses both PooledGroupResolver and
	// WeightedGroupResolver caches so a user removed from a team during grace
	// is never intervened on even if a stale cache entry predates removal.
	var liveGroupIDs []string
	if billingUserID != "" {
		effByUser, err := d.h.store.GetEffectiveGroupsForUsers(ctx, []string{billingUserID})
		if err != nil {
			return "", nil, fmt.Errorf("live effective groups lookup: %w", err)
		}
		liveGroupIDs = effByUser[billingUserID]
	}

	includeCost := d.h.server != nil && d.h.server.experimentEnabled(experiments.TokenomicsPricing)
	includeOpQuotas := d.OperationalQuotasEnabled()
	specs := applicableTokenBudgetSpecs(agent.ID, agent.ProjectID, billingUserID, liveGroupIDs, liveGroupIDs, now, includeCost, includeOpQuotas)

	strictCache := newStrictTokenLimitEvalCache(d.h.quota)
	strongest := ""
	var refs []store.QuotaInterventionRuleRef

	for _, spec := range specs {
		if !spec.windowEndUTC.After(now) {
			continue
		}
		def, err := strictCache.lookupLimitDef(ctx, spec.limitName)
		if err != nil {
			return "", nil, err
		}
		if def == nil {
			continue
		}

		var capVal int64
		var action string
		switch spec.scopeKind {
		case store.UsageScopeKindGroup:
			capVal, action, err = strictCache.resolveGroupByID(ctx, def.ID, spec.scopeID, spec.bindingScope, spec.bindingScopeID)
		case store.UsageScopeKindAgent:
			capVal, action, err = strictCache.resolveAgentDefaultByID(ctx, def.ID, spec.bindingScopeID)
		default:
			capVal, action, err = strictCache.resolveByID(ctx, def.ID, spec.bindingSubject, spec.bindingScope, spec.bindingScopeID)
		}
		if err != nil {
			return "", nil, err
		}
		if capVal <= 0 || !usagequota.IsRunningWorkAction(action) {
			continue
		}

		// Check active override on usage_budget_state.
		stRow, stErr := d.h.store.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
			LimitDefinitionID: def.ID,
			ScopeKind:         spec.scopeKind,
			ScopeID:           spec.scopeID,
			ProjectScopeID:    spec.projectScopeID,
			WindowStartUTC:    spec.windowStartUTC,
		})
		if stErr != nil && !errors.Is(stErr, store.ErrNotFound) {
			return "", nil, stErr
		}
		if stRow != nil && stRow.OverrideUntil != nil && stRow.OverrideUntil.After(now) {
			continue
		}

		// Recompute fresh consumption from authoritative counters.
		var consumed int64
		if spec.counterColumn == store.UsageBudgetCounterQuotaMillis {
			qSum, qErr := d.h.store.SumQuotaUsageWindow(
				ctx, spec.scopeKind, spec.scopeID, quotaUsageProjectScopeID(spec), spec.windowStartUTC, spec.windowEndUTC,
			)
			if qErr != nil {
				return "", nil, qErr
			}
			if qSum != nil {
				consumed = qSum.TotalWeightedMillis
			}
		} else if spec.scopeKind == store.UsageScopeKindGroup {
			sum, sErr := d.h.store.SumUsageGroupRollupWindow(ctx, spec.scopeID, spec.projectScopeID, spec.windowStartUTC, spec.windowEndUTC)
			if sErr != nil {
				return "", nil, sErr
			}
			consumed = budgetConsumedFromSum(spec.counterColumn, sum)
		} else {
			sum, sErr := d.h.store.SumUsageScopeCounterWindow(ctx, spec.scopeKind, spec.counterScopeID, spec.windowStartUTC, spec.windowEndUTC)
			if sErr != nil {
				return "", nil, sErr
			}
			consumed = budgetConsumedFromSum(spec.counterColumn, sum)
		}

		if consumed < capVal {
			continue
		}
		if usagequota.ActionStrengthRank(action) > usagequota.ActionStrengthRank(strongest) {
			strongest = action
		}
		refs = append(refs, store.QuotaInterventionRuleRef{
			LimitDefID:     def.ID,
			LimitName:      spec.limitName,
			ScopeKind:      spec.scopeKind,
			ScopeID:        spec.scopeID,
			ProjectScopeID: spec.projectScopeID,
			WindowStartUTC: spec.windowStartUTC.UTC(),
			Action:         action,
		})
	}
	return strongest, refs, nil
}

// ResolveExhaustedScopeCrossing resolves the current effective cap, action,
// and authoritative consumption for an active exhausted usage_budget_state row.
func (d *budgetInterventionDeps) ResolveExhaustedScopeCrossing(
	ctx context.Context,
	row *store.UsageBudgetState,
	now time.Time,
) (*usagequota.InterventionCrossing, error) {
	if d.h == nil || d.h.store == nil || d.h.quota == nil || row == nil {
		return nil, nil
	}
	if !row.WindowEndUTC.After(now) {
		return nil, nil
	}
	if row.OverrideUntil != nil && row.OverrideUntil.After(now) {
		return nil, nil
	}

	def, err := d.h.store.GetLimitDefinition(ctx, row.LimitDefinitionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	spec, ok := store.UsageBudgetLimitSpecByName(def.Name)
	if !ok {
		return nil, nil
	}
	if spec.Unit == store.LimitUnitUSDMicros && (d.h.server == nil || !d.h.server.experimentEnabled(experiments.TokenomicsPricing)) {
		return nil, nil
	}

	strictCache := newStrictTokenLimitEvalCache(d.h.quota)
	var (
		capVal int64
		action string
	)
	switch row.ScopeKind {
	case store.UsageScopeKindAgent:
		capVal, action, err = strictCache.resolveAgentDefaultByID(ctx, def.ID, row.ProjectScopeID)
	case store.UsageScopeKindProject:
		capVal, action, err = strictCache.resolveByID(ctx, def.ID, "", store.QuotaScopeProject, row.ScopeID)
	case store.UsageScopeKindUser:
		capVal, action, err = strictCache.resolveByID(ctx, def.ID, row.ScopeID, store.QuotaScopeSystem, "")
	case store.UsageScopeKindUserProject:
		capVal, action, err = strictCache.resolveByID(ctx, def.ID, row.ScopeID, store.QuotaScopeProject, row.ProjectScopeID)
	case store.UsageScopeKindGroup:
		bindingScope := store.QuotaScopeSystem
		bindingScopeID := ""
		if row.ProjectScopeID != "" {
			bindingScope = store.QuotaScopeProject
			bindingScopeID = row.ProjectScopeID
		}
		capVal, action, err = strictCache.resolveGroupByID(ctx, def.ID, row.ScopeID, bindingScope, bindingScopeID)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if capVal <= 0 || !usagequota.IsRunningWorkAction(action) {
		return nil, nil
	}

	var consumed int64
	if spec.CounterColumn == store.UsageBudgetCounterQuotaMillis {
		projScope := row.ProjectScopeID
		if row.ScopeKind == store.UsageScopeKindAgent {
			projScope = ""
		}
		qSum, qErr := d.h.store.SumQuotaUsageWindow(
			ctx, row.ScopeKind, row.ScopeID, projScope, row.WindowStartUTC, row.WindowEndUTC,
		)
		if qErr != nil {
			return nil, qErr
		}
		if qSum != nil {
			consumed = qSum.TotalWeightedMillis
		}
	} else if row.ScopeKind == store.UsageScopeKindGroup {
		sum, sErr := d.h.store.SumUsageGroupRollupWindow(ctx, row.ScopeID, row.ProjectScopeID, row.WindowStartUTC, row.WindowEndUTC)
		if sErr != nil {
			return nil, sErr
		}
		consumed = budgetConsumedFromSum(spec.CounterColumn, sum)
	} else {
		counterScopeID := row.ScopeID
		if row.ScopeKind == store.UsageScopeKindUserProject {
			counterScopeID = row.ScopeID + ":" + row.ProjectScopeID
		}
		sum, sErr := d.h.store.SumUsageScopeCounterWindow(ctx, row.ScopeKind, counterScopeID, row.WindowStartUTC, row.WindowEndUTC)
		if sErr != nil {
			return nil, sErr
		}
		consumed = budgetConsumedFromSum(spec.CounterColumn, sum)
	}
	if consumed < capVal {
		return nil, nil
	}

	return &usagequota.InterventionCrossing{
		CrossingID:     fmt.Sprintf("reconcile:%s:%d", row.ID, row.StateVersion),
		LimitDefID:     def.ID,
		LimitName:      def.Name,
		Unit:           spec.Unit,
		ScopeKind:      row.ScopeKind,
		ScopeID:        row.ScopeID,
		ProjectScopeID: row.ProjectScopeID,
		WindowStartUTC: row.WindowStartUTC.UTC(),
		WindowEndUTC:   row.WindowEndUTC.UTC(),
		Consumed:       consumed,
		Cap:            capVal,
		Action:         action,
	}, nil
}

// ListRunningAgentsForReconcile performs a single pass over all running
// non-shell agents, resolving each agent's run attribution once and — when
// needGroups is true — batch-resolving effective group memberships for all
// distinct billing users once via GetEffectiveGroupsForUsers.
func (d *budgetInterventionDeps) ListRunningAgentsForReconcile(
	ctx context.Context,
	needGroups bool,
) ([]usagequota.RunningAgentSnapshot, error) {
	if d.h == nil || d.h.store == nil {
		return nil, nil
	}
	var (
		out      []usagequota.RunningAgentSnapshot
		userSeen map[string]struct{}
		userIDs  []string
		cursor   string
	)
	if needGroups {
		userSeen = make(map[string]struct{})
	}
	filter := store.AgentFilter{
		Phase: string(state.PhaseRunning),
	}
	for {
		res, err := d.h.store.ListAgents(ctx, filter, store.ListOptions{
			Limit:          budgetAgentListPageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return nil, fmt.Errorf("list running agents for reconcile: %w", err)
		}
		for i := range res.Items {
			a := res.Items[i]
			if !a.DeletedAt.IsZero() || a.Phase != string(state.PhaseRunning) || isShellAgent(&a) || a.RunID == "" {
				continue
			}
			var (
				billingUserID string
				generation    int
			)
			if attr, attrErr := d.h.store.GetRunAttribution(ctx, a.RunID); attrErr != nil {
				if !errors.Is(attrErr, store.ErrNotFound) {
					d.h.logger.Warn("quota intervention reconciler: failed to load run attribution",
						"agent_id", a.ID, "run_id", a.RunID, "error", attrErr)
				}
			} else if attr != nil {
				if attr.BillingUserID != nil {
					billingUserID = *attr.BillingUserID
				}
				generation = attr.Generation
			}
			if needGroups && billingUserID != "" {
				if _, ok := userSeen[billingUserID]; !ok {
					userSeen[billingUserID] = struct{}{}
					userIDs = append(userIDs, billingUserID)
				}
			}
			out = append(out, usagequota.RunningAgentSnapshot{
				Agent:         a,
				Generation:    generation,
				BillingUserID: billingUserID,
			})
		}
		if res.NextCursor == "" || len(res.Items) == 0 {
			break
		}
		cursor = res.NextCursor
	}
	if needGroups && len(userIDs) > 0 {
		effByUser, err := d.h.store.GetEffectiveGroupsForUsers(ctx, userIDs)
		if err != nil {
			return nil, fmt.Errorf("batch effective groups for reconcile: %w", err)
		}
		for i := range out {
			if out[i].BillingUserID != "" {
				out[i].GroupIDs = effByUser[out[i].BillingUserID]
			}
		}
	}
	return out, nil
}
