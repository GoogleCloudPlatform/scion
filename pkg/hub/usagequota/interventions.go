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

package usagequota

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// DefaultInterventionGracePeriod is the minimum grace period between
	// sending a running-agent notice and dispatching a stop or suspend.
	DefaultInterventionGracePeriod = 30 * time.Second

	// DefaultInterventionLeaseDuration bounds one replica's exclusive claim
	// over a due intervention while rechecking and dispatching.
	DefaultInterventionLeaseDuration = 60 * time.Second

	// DefaultInterventionPollInterval is the background worker poll interval.
	DefaultInterventionPollInterval = 2 * time.Second

	// DefaultInterventionRetryBackoff is the delay before retrying a transient
	// broker or store failure.
	DefaultInterventionRetryBackoff = 5 * time.Second

	// DefaultInterventionMaxAttempts bounds retries before marking an
	// intervention failed (never escalating a failed suspend to a stop).
	DefaultInterventionMaxAttempts = 5

	// DefaultInterventionBatchSize is the max due interventions claimed per tick.
	DefaultInterventionBatchSize = 10

	// DefaultInterventionReconcileInterval is how often the background worker
	// sweeps active exhausted usage_budget_state rows to schedule interventions
	// for running agents that missed an in-process threshold-crossing hook.
	DefaultInterventionReconcileInterval = 15 * time.Second

	// defaultInterventionReconcileBatchSize bounds the number of active
	// exhausted budget states fetched per keyset page during a reconciler sweep.
	defaultInterventionReconcileBatchSize = 200

	// maxInterventionReconcilePages is a safety bound on keyset pages inspected
	// in a single reconciler sweep (500 * 200 = 100,000 rows).
	maxInterventionReconcilePages = 500

	// defaultInterventionNoticeConcurrency bounds concurrent best-effort
	// running-agent notice dispatches so slow brokers do not starve later agents.
	defaultInterventionNoticeConcurrency = 8
)

// InterventionExecOutcome classifies one broker execution attempt.
type InterventionExecOutcome string

const (
	InterventionExecDispatched InterventionExecOutcome = "dispatched"
	InterventionExecSkipped    InterventionExecOutcome = "skipped"
	InterventionExecRetryable  InterventionExecOutcome = "retryable"
)

// InterventionCrossing describes an exhausted rule crossing that may schedule
// or upgrade running-work interventions.
type InterventionCrossing struct {
	CrossingID     string
	LimitDefID     string
	LimitName      string
	Unit           string
	ScopeKind      string
	ScopeID        string
	ProjectScopeID string
	WindowStartUTC time.Time
	WindowEndUTC   time.Time
	Consumed       int64
	Cap            int64
	Action         string
}

// InterventionCandidate is a running agent in scope of an exhausted rule.
type InterventionCandidate struct {
	Agent      store.Agent
	Generation int
}

// RunningAgentSnapshot is a single-pass snapshot of one eligible running
// (non-shell, non-deleted, non-empty RunID) agent with its resolved run
// attribution and (when requested) effective group memberships.
type RunningAgentSnapshot struct {
	Agent         store.Agent
	Generation    int
	BillingUserID string
	GroupIDs      []string
}

// InterventionScheduleResult summarizes what ScheduleFromCrossing scheduled or skipped.
type InterventionScheduleResult struct {
	ToNotice             []NoticeTarget
	SkippedNeverSuspend  []string
	SkippedCannotSuspend []string
}

// NoticeTarget pairs a running agent with the persisted intervention row whose
// notice should be sent and stamped.
type NoticeTarget struct {
	Agent        store.Agent
	Intervention *store.QuotaIntervention
}

// InterventionDeps supplies Hub callbacks needed by InterventionCoordinator.
// Implemented by thin adapters in package hub so pkg/hub/usagequota holds the
// scheduling, coalescing, leasing, and recheck state machine.
type InterventionDeps interface {
	Store() store.Store
	OperationalQuotasEnabled() bool
	HubID() string
	Now() time.Time
	Logger() *slog.Logger

	// EvaluateStrongestAction recomputes ALL applicable independent rules for
	// (agent, billingUserID) at now using LIVE team membership (bypassing any
	// stale pooled/weighted group cache), fresh consumption, current caps,
	// window rollover, and active/expired overrides. Returns the strongest
	// currently authorized running-work action (stop_and_pause > suspend_and_pause,
	// or "" if no running-work intervention is authorized) plus the exhausted
	// rule references.
	EvaluateStrongestAction(ctx context.Context, agent *store.Agent, billingUserID string, now time.Time) (strongestAction string, ruleRefs []store.QuotaInterventionRuleRef, err error)

	// ResolveExhaustedScopeCrossing resolves the current effective cap, action,
	// and authoritative consumption for an active exhausted usage_budget_state
	// row. Returns (nil, nil) if the rule is no longer exhausted, no longer
	// configured with a running-work action, or otherwise inapplicable.
	ResolveExhaustedScopeCrossing(ctx context.Context, row *store.UsageBudgetState, now time.Time) (*InterventionCrossing, error)

	// ListRunningAgentsForReconcile performs a single pass over running agents
	// (skipping deleted, non-running, shell, and empty-RunID agents), resolving
	// each agent's run attribution once and — only when needGroups is true —
	// batch-resolving effective group memberships for distinct billing users
	// once via GetEffectiveGroupsForUsers.
	ListRunningAgentsForReconcile(ctx context.Context, needGroups bool) ([]RunningAgentSnapshot, error)

	// CanSuspend checks whether agent is eligible for suspend_and_pause
	// (never_suspend policy and runtime/harness resume capability). Never
	// consulted for explicit stop_and_pause.
	CanSuspend(ctx context.Context, agent *store.Agent) (ok bool, skipReason string)

	// SystemStopBlocked reports whether system stop must not run on agent
	// (already stopped/suspended/halted, being deleted, or reincarnating).
	SystemStopBlocked(agent *store.Agent) bool

	// SendAgentNotice sends a best-effort running-agent grace-period notice.
	SendAgentNotice(ctx context.Context, agent *store.Agent, message string) error

	// ExecuteSuspend dispatches a graceful broker suspend (budgetSuspendAgent).
	ExecuteSuspend(ctx context.Context, agent *store.Agent) (InterventionExecOutcome, string, error)

	// ExecuteStop dispatches the run-fenced system stop (stopCurrentRunTyped).
	ExecuteStop(ctx context.Context, agentID, runID string) (InterventionExecOutcome, string, error)
}

// InterventionCoordinator schedules, coalesces, leases, rechecks, and executes
// durable running-work quota interventions across multiple Hub replicas.
type InterventionCoordinator struct {
	deps InterventionDeps

	mu                sync.RWMutex
	gracePeriod       time.Duration
	leaseDuration     time.Duration
	pollInterval      time.Duration
	reconcileInterval time.Duration
	retryBackoff      time.Duration
	maxAttempts       int
	batchSize         int
	nowOverride       func() time.Time
	wakeCh            chan struct{}
}

// NewInterventionCoordinator constructs an InterventionCoordinator with
// production defaults (30s grace, 60s lease, 2s poll, 15s reconcile, 5 attempts).
func NewInterventionCoordinator(deps InterventionDeps) *InterventionCoordinator {
	return &InterventionCoordinator{
		deps:              deps,
		gracePeriod:       DefaultInterventionGracePeriod,
		leaseDuration:     DefaultInterventionLeaseDuration,
		pollInterval:      DefaultInterventionPollInterval,
		reconcileInterval: DefaultInterventionReconcileInterval,
		retryBackoff:      DefaultInterventionRetryBackoff,
		maxAttempts:       DefaultInterventionMaxAttempts,
		batchSize:         DefaultInterventionBatchSize,
		wakeCh:            make(chan struct{}, 1),
	}
}

// SetGracePeriod overrides the notice-to-dispatch grace period (used by tests).
func (c *InterventionCoordinator) SetGracePeriod(d time.Duration) {
	c.mu.Lock()
	c.gracePeriod = d
	c.mu.Unlock()
}

// SetPollInterval overrides the worker poll interval (used by tests).
func (c *InterventionCoordinator) SetPollInterval(d time.Duration) {
	c.mu.Lock()
	c.pollInterval = d
	c.mu.Unlock()
}

// SetReconcileInterval overrides the periodic exhausted-scope reconciler
// sweep interval (used by tests).
func (c *InterventionCoordinator) SetReconcileInterval(d time.Duration) {
	c.mu.Lock()
	c.reconcileInterval = d
	c.mu.Unlock()
}

// SetLeaseDuration overrides the worker lease duration (used by tests).
func (c *InterventionCoordinator) SetLeaseDuration(d time.Duration) {
	c.mu.Lock()
	c.leaseDuration = d
	c.mu.Unlock()
}

// SetRetryBackoff overrides the transient-failure retry backoff (used by tests).
func (c *InterventionCoordinator) SetRetryBackoff(d time.Duration) {
	c.mu.Lock()
	c.retryBackoff = d
	c.mu.Unlock()
}

// SetMaxAttempts overrides the maximum retry attempts before marking failed.
func (c *InterventionCoordinator) SetMaxAttempts(n int) {
	c.mu.Lock()
	c.maxAttempts = n
	c.mu.Unlock()
}

// SetNowFunc overrides the coordinator's clock (used by tests).
func (c *InterventionCoordinator) SetNowFunc(fn func() time.Time) {
	c.mu.Lock()
	c.nowOverride = fn
	c.mu.Unlock()
}

func (c *InterventionCoordinator) now() time.Time {
	c.mu.RLock()
	fn := c.nowOverride
	c.mu.RUnlock()
	if fn != nil {
		return fn().UTC()
	}
	if c.deps != nil {
		return c.deps.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *InterventionCoordinator) grace() time.Duration {
	c.mu.RLock()
	d := c.gracePeriod
	c.mu.RUnlock()
	if d < 0 {
		return DefaultInterventionGracePeriod
	}
	return d
}

func (c *InterventionCoordinator) logger() *slog.Logger {
	if c.deps != nil && c.deps.Logger() != nil {
		return c.deps.Logger()
	}
	return slog.Default()
}

func (c *InterventionCoordinator) ownerID() string {
	if c.deps != nil && c.deps.HubID() != "" {
		return c.deps.HubID()
	}
	return "hub-local"
}

// Wake nudges the background worker loop to check for due interventions.
func (c *InterventionCoordinator) Wake() {
	if c == nil || c.wakeCh == nil {
		return
	}
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

// FormatInterventionNotice builds an action-specific running-agent grace
// notice that explicitly distinguishes a graceful stop (loss of in-memory
// state) from a resumable suspend. When cap is unavailable (<= 0), the
// consumed/cap parenthetical is omitted so notices never render "0/0".
func FormatInterventionNotice(crossing InterventionCrossing, action string, gracePeriod time.Duration) string {
	graceStr := gracePeriod.Truncate(time.Second).String()
	var amountDesc string
	if crossing.Cap > 0 {
		switch crossing.Unit {
		case store.LimitUnitUSDMicros:
			amountDesc = fmt.Sprintf("Estimated cost budget exhausted (%s: %s/%s est.)",
				crossing.LimitName, pricing.FormatUSDMicros(crossing.Consumed), pricing.FormatUSDMicros(crossing.Cap))
		case store.LimitUnitQuotaMillis:
			amountDesc = fmt.Sprintf("Operational quota exhausted (%s: %s/%s units)",
				crossing.LimitName, FormatQuotaUnitsHuman(crossing.Consumed), FormatQuotaUnitsHuman(crossing.Cap))
		default:
			amountDesc = fmt.Sprintf("Token budget exhausted (%s: %d/%d tokens)",
				crossing.LimitName, crossing.Consumed, crossing.Cap)
		}
	} else {
		switch crossing.Unit {
		case store.LimitUnitUSDMicros:
			amountDesc = fmt.Sprintf("Estimated cost budget exhausted (%s)", crossing.LimitName)
		case store.LimitUnitQuotaMillis:
			amountDesc = fmt.Sprintf("Operational quota exhausted (%s)", crossing.LimitName)
		default:
			amountDesc = fmt.Sprintf("Token budget exhausted (%s)", crossing.LimitName)
		}
	}
	if action == store.TokenActionStopAndPause {
		return fmt.Sprintf(
			"%s. This agent will be gracefully stopped shortly (grace period %s; in-memory state will not be resumed); please wrap up and persist your work.",
			amountDesc, graceStr,
		)
	}
	return fmt.Sprintf(
		"%s. This agent will be gracefully suspended shortly (grace period %s; resumable once quota clears); please wrap up and save your work.",
		amountDesc, graceStr,
	)
}

// ScheduleFromCrossing upserts coalesced quota_interventions rows for all
// candidate running agents in scope of an exhausted rule crossing. Performs
// zero broker I/O; callers send notices from the returned ToNotice slice via
// DispatchNotices after user notifications are persisted.
func (c *InterventionCoordinator) ScheduleFromCrossing(
	ctx context.Context,
	crossing InterventionCrossing,
	candidates []InterventionCandidate,
) InterventionScheduleResult {
	var res InterventionScheduleResult
	if c == nil || c.deps == nil || !c.deps.OperationalQuotasEnabled() {
		return res
	}
	if !IsRunningWorkAction(crossing.Action) {
		return res
	}
	now := c.now()
	if !crossing.WindowEndUTC.IsZero() && !crossing.WindowEndUTC.After(now) {
		return res
	}
	st := c.deps.Store()
	if st == nil || len(candidates) == 0 {
		return res
	}

	ruleRef := store.QuotaInterventionRuleRef{
		LimitDefID:     crossing.LimitDefID,
		LimitName:      crossing.LimitName,
		ScopeKind:      crossing.ScopeKind,
		ScopeID:        crossing.ScopeID,
		ProjectScopeID: crossing.ProjectScopeID,
		WindowStartUTC: crossing.WindowStartUTC.UTC(),
		Action:         crossing.Action,
		CrossingID:     crossing.CrossingID,
	}
	grace := c.grace()
	dueAt := now.Add(grace)

	for _, cand := range candidates {
		a := cand.Agent
		if a.ID == "" || a.RunID == "" {
			continue
		}
		label := a.Slug
		if label == "" {
			label = a.ID
		}

		// For suspend_and_pause, check exclusions before scheduling a notice so
		// exempt agents do not receive misleading "will be suspended" notices
		// and are recorded as skipped with their reason. Explicit stop_and_pause
		// is never blocked by never_suspend or non-resumable harness status.
		if crossing.Action == store.TokenActionSuspendAndPause {
			if ok, skipReason := c.deps.CanSuspend(ctx, &a); !ok {
				if skipReason == "never_suspend" {
					res.SkippedNeverSuspend = append(res.SkippedNeverSuspend, label)
				} else {
					res.SkippedCannotSuspend = append(res.SkippedCannotSuspend, label)
				}
				c.recordSkippedAtSchedule(ctx, st, a.ID, a.RunID, cand.Generation, crossing.Action, ruleRef, skipReason, now)
				continue
			}
		}

		upsertRes, err := st.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
			AgentID:    a.ID,
			RunID:      a.RunID,
			Generation: cand.Generation,
			Action:     crossing.Action,
			DueAt:      dueAt,
			Now:        now,
			RuleRefs:   []store.QuotaInterventionRuleRef{ruleRef},
		})
		if err != nil {
			c.logger().Warn("quota intervention upsert failed",
				"agent_id", a.ID, "run_id", a.RunID, "action", crossing.Action, "error", err)
			continue
		}
		if upsertRes == nil || upsertRes.Suppressed || upsertRes.Intervention == nil {
			continue
		}
		if upsertRes.NeedsNotice {
			res.ToNotice = append(res.ToNotice, NoticeTarget{
				Agent:        a,
				Intervention: upsertRes.Intervention,
			})
		}
	}

	sort.Strings(res.SkippedNeverSuspend)
	sort.Strings(res.SkippedCannotSuspend)
	if len(res.ToNotice) > 0 {
		c.Wake()
	}
	return res
}

func (c *InterventionCoordinator) recordSkippedAtSchedule(
	ctx context.Context,
	st store.Store,
	agentID, runID string,
	generation int,
	action string,
	ruleRef store.QuotaInterventionRuleRef,
	skipReason string,
	now time.Time,
) {
	if _, err := st.RecordSkippedQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
		AgentID:    agentID,
		RunID:      runID,
		Generation: generation,
		Action:     action,
		DueAt:      now,
		Now:        now,
		RuleRefs:   []store.QuotaInterventionRuleRef{ruleRef},
	}, skipReason); err != nil {
		c.logger().Warn("quota intervention skip record failed",
			"agent_id", agentID, "run_id", runID, "action", action, "reason", skipReason, "error", err)
	}
}

// DispatchNotices sends best-effort action-specific running-agent notices with
// bounded concurrency and records noticed_action / notice_sent_at while
// advancing due_at to at least notice_sent_at + grace on each intervention row.
func (c *InterventionCoordinator) DispatchNotices(ctx context.Context, crossing InterventionCrossing, targets []NoticeTarget) {
	if c == nil || c.deps == nil || len(targets) == 0 {
		return
	}
	st := c.deps.Store()
	grace := c.grace()
	sem := make(chan struct{}, defaultInterventionNoticeConcurrency)
	var wg sync.WaitGroup

	for i := range targets {
		t := targets[i]
		if t.Intervention == nil || t.Agent.RuntimeBrokerID == "" {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(target NoticeTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			action := target.Intervention.Action
			msg := FormatInterventionNotice(crossing, action, grace)
			if err := c.deps.SendAgentNotice(ctx, &target.Agent, msg); err != nil {
				c.logger().Warn("quota intervention notice dispatch failed",
					"intervention_id", target.Intervention.ID, "agent_id", target.Agent.ID, "action", action, "error", err)
				return
			}
			if st != nil {
				sentAt := c.now()
				if _, err := st.MarkQuotaInterventionNoticed(ctx, target.Intervention.ID, target.Intervention.Revision, action, sentAt, sentAt.Add(grace)); err != nil && !errors.Is(err, store.ErrVersionConflict) {
					c.logger().Warn("quota intervention mark noticed failed",
						"intervention_id", target.Intervention.ID, "agent_id", target.Agent.ID, "action", action, "error", err)
				}
			}
		}(t)
	}
	wg.Wait()
}

// ProcessDue claims due pending interventions and executes strict pre-dispatch
// rechecks and broker actions (with no DB lock held across broker calls).
// Returns the number of claimed interventions processed in this pass.
func (c *InterventionCoordinator) ProcessDue(ctx context.Context, limit int) (int, error) {
	if c == nil || c.deps == nil || !c.deps.OperationalQuotasEnabled() {
		return 0, nil
	}
	st := c.deps.Store()
	if st == nil {
		return 0, nil
	}
	c.mu.RLock()
	leaseDur := c.leaseDuration
	batchSize := c.batchSize
	c.mu.RUnlock()
	if limit <= 0 {
		limit = batchSize
	}
	if limit <= 0 {
		limit = DefaultInterventionBatchSize
	}

	now := c.now()
	owner := c.ownerID()
	claimed, err := st.ClaimDueQuotaInterventions(ctx, now, owner, leaseDur, limit)
	if err != nil {
		return 0, err
	}
	for _, iv := range claimed {
		c.processClaimed(ctx, iv, owner)
	}
	return len(claimed), nil
}

func (c *InterventionCoordinator) processClaimed(ctx context.Context, iv *store.QuotaIntervention, owner string) {
	st := c.deps.Store()
	now := c.now()

	c.mu.RLock()
	retryBackoff := c.retryBackoff
	maxAttempts := c.maxAttempts
	c.mu.RUnlock()
	if retryBackoff <= 0 {
		retryBackoff = DefaultInterventionRetryBackoff
	}
	if maxAttempts <= 0 {
		maxAttempts = DefaultInterventionMaxAttempts
	}

	finalize := func(status, reason, lastErr string) {
		if _, err := st.FinalizeQuotaIntervention(ctx, iv.ID, owner, iv.Revision, status, reason, lastErr, c.now()); err != nil && !errors.Is(err, store.ErrVersionConflict) {
			c.logger().Warn("quota intervention finalize failed",
				"intervention_id", iv.ID, "status", status, "reason", reason, "error", err)
		}
	}
	rescheduleOrFail := func(reason string, cause error) {
		errStr := ""
		if cause != nil {
			errStr = cause.Error()
		}
		if iv.AttemptCount >= maxAttempts {
			finalize(store.QuotaInterventionStatusFailed, reason, errStr)
			return
		}
		if _, err := st.RescheduleQuotaIntervention(ctx, iv.ID, owner, iv.Revision, c.now().Add(retryBackoff), errStr, c.now()); err != nil && !errors.Is(err, store.ErrVersionConflict) {
			c.logger().Warn("quota intervention reschedule failed",
				"intervention_id", iv.ID, "reason", reason, "error", err)
		}
	}

	// 1. Recheck feature gates before doing any work.
	if !c.deps.OperationalQuotasEnabled() {
		finalize(store.QuotaInterventionStatusCancelled, "feature_disabled", "")
		return
	}

	// 2. Reload agent and verify existence, run_id, generation, and lost-ack terminal state.
	agent, err := st.GetAgent(ctx, iv.AgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			finalize(store.QuotaInterventionStatusCancelled, "agent_deleted", "")
			return
		}
		rescheduleOrFail("agent_lookup_failed", err)
		return
	}
	if !agent.DeletedAt.IsZero() {
		finalize(store.QuotaInterventionStatusCancelled, "agent_deleted", "")
		return
	}
	if agent.RunID != iv.RunID {
		finalize(store.QuotaInterventionStatusCancelled, "run_changed", "")
		return
	}

	var billingUserID string
	attr, attrErr := st.GetRunAttribution(ctx, iv.RunID)
	if attrErr != nil && !errors.Is(attrErr, store.ErrNotFound) {
		rescheduleOrFail("run_attribution_lookup_failed", attrErr)
		return
	}
	if attr != nil {
		if iv.Generation > 0 && attr.Generation != iv.Generation {
			finalize(store.QuotaInterventionStatusCancelled, "generation_changed", "")
			return
		}
		if attr.BillingUserID != nil {
			billingUserID = *attr.BillingUserID
		}
	}

	// Lost acknowledgement recovery: if a previous attempt dispatched the stop
	// or suspend and the agent already reached the target terminal state for
	// this exact run_id, mark succeeded instead of double-dispatching.
	if iv.Action == store.TokenActionSuspendAndPause && agent.Phase == string(state.PhaseSuspended) {
		finalize(store.QuotaInterventionStatusSucceeded, "already_suspended", "")
		return
	}
	if iv.Action == store.TokenActionStopAndPause && agent.Phase == string(state.PhaseStopped) {
		finalize(store.QuotaInterventionStatusSucceeded, "already_stopped", "")
		return
	}

	if agent.Phase != string(state.PhaseRunning) {
		finalize(store.QuotaInterventionStatusCancelled, "agent_not_running:"+agent.Phase, "")
		return
	}
	if c.deps.SystemStopBlocked(agent) {
		finalize(store.QuotaInterventionStatusCancelled, "system_stop_blocked", "")
		return
	}

	// 3. Recompute exhaustion across ALL applicable independent rules using
	// live membership (bypassing stale caches), fresh consumption, current caps,
	// window rollover, and active/expired overrides.
	strongestAction, ruleRefs, evalErr := c.deps.EvaluateStrongestAction(ctx, agent, billingUserID, now)
	if evalErr != nil {
		rescheduleOrFail("policy_recheck_failed", evalErr)
		return
	}
	if !IsRunningWorkAction(strongestAction) {
		finalize(store.QuotaInterventionStatusCancelled, "no_longer_applicable", "")
		return
	}

	// If a stronger action (stop_and_pause) became active without its own
	// notice and full grace, upgrade the pending row and wait a fresh grace.
	if ActionStrengthRank(strongestAction) > ActionStrengthRank(iv.Action) {
		grace := c.grace()
		upsertRes, uErr := st.UpsertQuotaIntervention(ctx, store.QuotaInterventionUpsertRequest{
			AgentID:    iv.AgentID,
			RunID:      iv.RunID,
			Generation: iv.Generation,
			Action:     strongestAction,
			DueAt:      now.Add(grace),
			Now:        now,
			RuleRefs:   ruleRefs,
		})
		if uErr != nil {
			rescheduleOrFail("upgrade_upsert_failed", uErr)
			return
		}
		if upsertRes != nil && upsertRes.NeedsNotice && upsertRes.Intervention != nil {
			crossing := buildNoticeCrossingFromRefs(ruleRefs, strongestAction)
			c.DispatchNotices(ctx, crossing, []NoticeTarget{{Agent: *agent, Intervention: upsertRes.Intervention}})
		}
		return
	}

	// Never execute an action stronger than what is currently authorized.
	effectiveAction := iv.Action
	if ActionStrengthRank(strongestAction) < ActionStrengthRank(effectiveAction) {
		effectiveAction = strongestAction
	}

	// Enforce notice delivery and full grace before dispatching any broker stop
	// or suspend (protects against failed initial notice or Hub crash between
	// upsert and notice dispatch).
	grace := c.grace()
	if iv.NoticedAction != effectiveAction || iv.NoticeSentAt == nil {
		if effectiveAction == store.TokenActionSuspendAndPause {
			if ok, skipReason := c.deps.CanSuspend(ctx, agent); !ok {
				finalize(store.QuotaInterventionStatusSkipped, skipReason, "")
				return
			}
		}
		crossing := buildNoticeCrossingFromRefs(ruleRefs, effectiveAction)
		if crossing.LimitName == "operational_quota" && len(iv.RuleRefs) > 0 {
			crossing = buildNoticeCrossingFromRefs(iv.RuleRefs, effectiveAction)
		}
		msg := FormatInterventionNotice(crossing, effectiveAction, grace)
		if nErr := c.deps.SendAgentNotice(ctx, agent, msg); nErr != nil {
			rescheduleOrFail("notice_delivery_failed", nErr)
			return
		}
		sentAt := c.now()
		if _, mErr := st.MarkQuotaInterventionNoticed(ctx, iv.ID, iv.Revision, effectiveAction, sentAt, sentAt.Add(grace)); mErr != nil && !errors.Is(mErr, store.ErrVersionConflict) {
			rescheduleOrFail("notice_record_failed", mErr)
			return
		}
		return
	}
	if minDue := iv.NoticeSentAt.Add(grace); now.Before(minDue) {
		if _, rErr := st.RescheduleQuotaIntervention(ctx, iv.ID, owner, iv.Revision, minDue, "", now); rErr != nil && !errors.Is(rErr, store.ErrVersionConflict) {
			c.logger().Warn("quota intervention grace reschedule failed",
				"intervention_id", iv.ID, "error", rErr)
		}
		return
	}

	// 4. Final gate recheck right before broker dispatch (no DB lock held).
	if !c.deps.OperationalQuotasEnabled() {
		finalize(store.QuotaInterventionStatusCancelled, "feature_disabled", "")
		return
	}

	// 5. Execute the authorized action.
	switch effectiveAction {
	case store.TokenActionSuspendAndPause:
		if ok, skipReason := c.deps.CanSuspend(ctx, agent); !ok {
			// Never escalate a skipped suspension to a stop!
			finalize(store.QuotaInterventionStatusSkipped, skipReason, "")
			return
		}
		outcome, reason, execErr := c.deps.ExecuteSuspend(ctx, agent)
		switch outcome {
		case InterventionExecDispatched:
			finalize(store.QuotaInterventionStatusSucceeded, reason, "")
		case InterventionExecSkipped:
			finalize(store.QuotaInterventionStatusSkipped, reason, "")
		default:
			// Never escalate a failed suspension to a stop!
			rescheduleOrFail(reason, execErr)
		}

	case store.TokenActionStopAndPause:
		outcome, reason, execErr := c.deps.ExecuteStop(ctx, agent.ID, iv.RunID)
		switch outcome {
		case InterventionExecDispatched:
			finalize(store.QuotaInterventionStatusSucceeded, reason, "")
		case InterventionExecSkipped:
			finalize(store.QuotaInterventionStatusSkipped, reason, "")
		default:
			rescheduleOrFail(reason, execErr)
		}

	default:
		finalize(store.QuotaInterventionStatusCancelled, "unsupported_action", "")
	}
}

func buildNoticeCrossingFromRefs(refs []store.QuotaInterventionRuleRef, action string) InterventionCrossing {
	crossing := InterventionCrossing{
		LimitName: "operational_quota",
		Unit:      store.LimitUnitQuotaMillis,
		Action:    action,
	}
	for _, ref := range refs {
		if ref.Action == action {
			crossing.LimitName = ref.LimitName
			if spec, ok := store.UsageBudgetLimitSpecByName(ref.LimitName); ok {
				crossing.Unit = spec.Unit
			}
			return crossing
		}
	}
	if len(refs) > 0 {
		crossing.LimitName = refs[0].LimitName
		if spec, ok := store.UsageBudgetLimitSpecByName(refs[0].LimitName); ok {
			crossing.Unit = spec.Unit
		}
	}
	return crossing
}

type scopePairKey struct {
	first  string
	second string
}

// ReconcileExhaustedScopes sweeps active exhausted usage_budget_state rows
// (unexpired window, no active override) and schedules/notices interventions
// for any running agents in scope that were not yet scheduled (e.g., due to a
// transient error or Hub crash between the budget-state CAS and the in-process
// threshold-crossing hook). Runs in O(exhausted_rows + running_agents) via a
// two-phase sweep: first indexing actionable running-work scopes, then doing
// at most one pass over running agents (zero agent queries when no actionable
// scopes exist). Repeated runs are idempotent via the unique
// (agent_id, run_id, generation) key and terminal-row suppression.
func (c *InterventionCoordinator) ReconcileExhaustedScopes(ctx context.Context) (int, error) {
	if c == nil || c.deps == nil || !c.deps.OperationalQuotasEnabled() {
		return 0, nil
	}
	st := c.deps.Store()
	if st == nil {
		return 0, nil
	}

	now := c.now()

	// Phase 1: collect and index actionable running-work exhausted scopes in O(E).
	var (
		afterUpdatedAt *time.Time
		afterID        string
		crossings      []InterventionCrossing
		byAgent        = make(map[string][]int)
		byProject      = make(map[string][]int)
		byUser         = make(map[string][]int)
		byUserProject  = make(map[scopePairKey][]int)
		byGroup        = make(map[string][]int)
		byGroupProject = make(map[scopePairKey][]int)
	)
	for page := 0; page < maxInterventionReconcilePages; page++ {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		rows, err := st.ListActiveExhaustedBudgetStates(ctx, now, afterUpdatedAt, afterID, defaultInterventionReconcileBatchSize)
		if err != nil {
			return 0, err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			crossing, rErr := c.deps.ResolveExhaustedScopeCrossing(ctx, row, now)
			if rErr != nil {
				c.logger().Warn("quota intervention reconciler failed to resolve exhausted scope",
					"state_id", row.ID, "scope_kind", row.ScopeKind, "scope_id", row.ScopeID, "error", rErr)
				continue
			}
			if crossing == nil || !IsRunningWorkAction(crossing.Action) {
				continue
			}
			idx := len(crossings)
			crossings = append(crossings, *crossing)
			switch crossing.ScopeKind {
			case store.UsageScopeKindAgent:
				if crossing.ScopeID != "" {
					byAgent[crossing.ScopeID] = append(byAgent[crossing.ScopeID], idx)
				}
			case store.UsageScopeKindProject:
				if crossing.ScopeID != "" {
					byProject[crossing.ScopeID] = append(byProject[crossing.ScopeID], idx)
				}
			case store.UsageScopeKindUser:
				if crossing.ScopeID != "" {
					byUser[crossing.ScopeID] = append(byUser[crossing.ScopeID], idx)
				}
			case store.UsageScopeKindUserProject:
				if crossing.ScopeID != "" && crossing.ProjectScopeID != "" {
					k := scopePairKey{first: crossing.ScopeID, second: crossing.ProjectScopeID}
					byUserProject[k] = append(byUserProject[k], idx)
				}
			case store.UsageScopeKindGroup:
				if crossing.ScopeID != "" {
					if crossing.ProjectScopeID != "" {
						k := scopePairKey{first: crossing.ScopeID, second: crossing.ProjectScopeID}
						byGroupProject[k] = append(byGroupProject[k], idx)
					} else {
						byGroup[crossing.ScopeID] = append(byGroup[crossing.ScopeID], idx)
					}
				}
			}
		}
		if len(rows) < defaultInterventionReconcileBatchSize {
			break
		}
		last := rows[len(rows)-1]
		t := last.UpdatedAt.UTC()
		afterUpdatedAt = &t
		afterID = last.ID
	}

	// Short-circuit: zero actionable running-work scopes => zero agent/attribution queries.
	if len(crossings) == 0 {
		return 0, nil
	}

	// Phase 2: single pass over running agents in O(A), matching in memory.
	needGroups := len(byGroup) > 0 || len(byGroupProject) > 0
	snapshots, err := c.deps.ListRunningAgentsForReconcile(ctx, needGroups)
	if err != nil {
		return 0, err
	}
	if len(snapshots) == 0 {
		return 0, nil
	}

	matchedByCrossing := make(map[int][]InterventionCandidate)
	addMatches := func(indices []int, cand InterventionCandidate) {
		for _, idx := range indices {
			matchedByCrossing[idx] = append(matchedByCrossing[idx], cand)
		}
	}

	for _, snap := range snapshots {
		if snap.Agent.ID == "" || snap.Agent.RunID == "" {
			continue
		}
		cand := InterventionCandidate{
			Agent:      snap.Agent,
			Generation: snap.Generation,
		}
		if indices := byAgent[snap.Agent.ID]; len(indices) > 0 {
			addMatches(indices, cand)
		}
		if indices := byProject[snap.Agent.ProjectID]; len(indices) > 0 {
			addMatches(indices, cand)
		}
		if snap.BillingUserID == "" {
			continue
		}
		if indices := byUser[snap.BillingUserID]; len(indices) > 0 {
			addMatches(indices, cand)
		}
		if indices := byUserProject[scopePairKey{first: snap.BillingUserID, second: snap.Agent.ProjectID}]; len(indices) > 0 {
			addMatches(indices, cand)
		}
		if needGroups && len(snap.GroupIDs) > 0 {
			var seenGroups map[string]struct{}
			if len(snap.GroupIDs) > 1 {
				seenGroups = make(map[string]struct{}, len(snap.GroupIDs))
			}
			for _, gid := range snap.GroupIDs {
				if gid == "" {
					continue
				}
				if seenGroups != nil {
					if _, dup := seenGroups[gid]; dup {
						continue
					}
					seenGroups[gid] = struct{}{}
				}
				if indices := byGroup[gid]; len(indices) > 0 {
					addMatches(indices, cand)
				}
				if indices := byGroupProject[scopePairKey{first: gid, second: snap.Agent.ProjectID}]; len(indices) > 0 {
					addMatches(indices, cand)
				}
			}
		}
	}

	scheduled := 0
	for idx, crossing := range crossings {
		if ctx.Err() != nil {
			return scheduled, ctx.Err()
		}
		cands := matchedByCrossing[idx]
		if len(cands) == 0 {
			continue
		}
		sched := c.ScheduleFromCrossing(ctx, crossing, cands)
		if len(sched.ToNotice) > 0 {
			scheduled += len(sched.ToNotice)
			c.DispatchNotices(ctx, crossing, sched.ToNotice)
		}
	}
	return scheduled, nil
}

// Run runs the background intervention worker loop until ctx is cancelled.
// Also acts as the periodic reconciler for missed/delayed transitions and
// expired leases.
func (c *InterventionCoordinator) Run(ctx context.Context) {
	if c == nil {
		return
	}
	c.mu.RLock()
	interval := c.pollInterval
	reconcileInterval := c.reconcileInterval
	c.mu.RUnlock()
	if interval <= 0 {
		interval = DefaultInterventionPollInterval
	}
	if reconcileInterval <= 0 {
		reconcileInterval = DefaultInterventionReconcileInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var lastReconcile time.Time
	for {
		isTick := false
		select {
		case <-ctx.Done():
			return
		case <-c.wakeCh:
		case <-ticker.C:
			isTick = true
		}
		if ctx.Err() != nil {
			return
		}
		if isTick && (lastReconcile.IsZero() || c.now().Sub(lastReconcile) >= reconcileInterval) {
			lastReconcile = c.now()
			if _, err := c.ReconcileExhaustedScopes(ctx); err != nil {
				c.logger().Warn("quota intervention reconciler sweep failed", "error", err)
			}
		}
		if _, err := c.ProcessDue(ctx, 0); err != nil {
			c.logger().Warn("quota intervention worker pass failed", "error", err)
		}
	}
}
