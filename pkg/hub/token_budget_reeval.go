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
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// defaultReevalPageSize is the keyset pagination page size used when
	// re-evaluating existing open-window usage_budget_state rows after a
	// system-wide, group, or project-default limit change.
	defaultReevalPageSize = 500

	// defaultReevalTimeout bounds asynchronous detached limit-change
	// re-evaluation so it survives client HTTP disconnects without running
	// unboundedly (O1).
	defaultReevalTimeout = 5 * time.Minute
)

// OTelTokenBudgetMetrics exports operational counters for raw-token budget
// evaluation and limit-change re-evaluation:
//   - scion.hub.budget.eval_errors: total evaluation/re-evaluation errors.
//   - scion.hub.budget.reeval_unprocessed: lower-bound count of open-window
//     rows left unprocessed by limit-change re-evaluation due to timeout or
//     store errors (an interruption at a page boundary or list error adds 1 as
//     a lower bound because the exact remaining count is unknown).
type OTelTokenBudgetMetrics struct {
	evalErrors        metric.Int64Counter
	reevalUnprocessed metric.Int64Counter
}

// NewOTelTokenBudgetMetrics constructs OTelTokenBudgetMetrics on mp.
func NewOTelTokenBudgetMetrics(mp metric.MeterProvider) (*OTelTokenBudgetMetrics, error) {
	if mp == nil {
		return nil, errors.New("otel token budget metrics: nil MeterProvider")
	}
	meter := mp.Meter(instrumentationScope)
	evalErrs, err := meter.Int64Counter(
		"scion.hub.budget.eval_errors",
		metric.WithUnit("{error}"),
		metric.WithDescription("Total raw-token budget evaluation and re-evaluation errors"),
	)
	if err != nil {
		return nil, err
	}
	unproc, err := meter.Int64Counter(
		"scion.hub.budget.reeval_unprocessed",
		metric.WithUnit("{row}"),
		metric.WithDescription("Lower-bound count of open-window budget state rows left unprocessed by limit-change re-evaluation"),
	)
	if err != nil {
		return nil, err
	}
	return &OTelTokenBudgetMetrics{
		evalErrors:        evalErrs,
		reevalUnprocessed: unproc,
	}, nil
}

// SetTokenBudgetMetrics wires OTelTokenBudgetMetrics onto the server's
// TokenBudgetEvaluator.
func (s *Server) SetTokenBudgetMetrics(m *OTelTokenBudgetMetrics) {
	if eval := s.TokenBudgetEvaluator(); eval != nil {
		eval.metrics.Store(m)
	}
}

func (e *TokenBudgetEvaluator) recordEvalError() {
	if e == nil {
		return
	}
	e.evalErrors.Add(1)
	if m := e.metrics.Load(); m != nil && m.evalErrors != nil {
		m.evalErrors.Add(context.Background(), 1)
	}
}

func (e *TokenBudgetEvaluator) recordReevalUnprocessed(n int64) {
	if e == nil || n <= 0 {
		return
	}
	e.reevalUnprocessed.Add(n)
	if m := e.metrics.Load(); m != nil && m.reevalUnprocessed != nil {
		m.reevalUnprocessed.Add(context.Background(), n)
	}
}

// ReevalUnprocessed returns the cumulative lower-bound count of open-window
// rows that could not be processed during limit-change re-evaluation (e.g. due
// to timeout or store errors). Note: a page-boundary timeout or list failure
// adds 1 as a lower bound because the exact remaining count is unknown.
func (e *TokenBudgetEvaluator) ReevalUnprocessed() int64 {
	if e == nil {
		return 0
	}
	return e.reevalUnprocessed.Load()
}

// WaitReeval blocks until all asynchronously scheduled limit-change
// re-evaluation goroutines have finished (used by tests).
func (e *TokenBudgetEvaluator) WaitReeval() {
	if e == nil {
		return
	}
	e.reevalWG.Wait()
}

// WaitReevalContext blocks until all asynchronously scheduled limit-change
// re-evaluation goroutines finish or ctx is cancelled. If ctx expires before
// in-flight re-evaluations drain, it logs a warning, increments the lower-bound
// reeval_unprocessed counter, and returns ctx.Err().
func (e *TokenBudgetEvaluator) WaitReevalContext(ctx context.Context) error {
	if e == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		e.reevalWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		e.recordReevalUnprocessed(1)
		e.logger.Warn("shutdown context expired while waiting for in-flight token budget re-evaluations",
			"error", ctx.Err())
		return ctx.Err()
	}
}

func (e *TokenBudgetEvaluator) budgetResourceEnabled(def *store.LimitDefinition) bool {
	if def == nil || !e.enabled() || !store.IsUsageBudgetResourceType(def.ResourceType) {
		return false
	}
	if store.UsageBudgetResourceRequiresPricing(def.ResourceType) && !e.pricingEnabled() {
		return false
	}
	if store.UsageBudgetResourceRequiresOperationalQuotas(def.ResourceType) && !e.operationalQuotasEnabled() {
		return false
	}
	if spec, ok := store.UsageBudgetLimitSpecByName(def.Name); ok && spec.RequiresOperationalQuotas && !e.operationalQuotasEnabled() {
		return false
	}
	return true
}

// ScheduleReevaluateAfterEntitlementChange dispatches
// ReevaluateAfterEntitlementChange asynchronously on a detached context so
// admin HTTP writes return immediately without blocking on large re-evaluations.
func (e *TokenBudgetEvaluator) ScheduleReevaluateAfterEntitlementChange(
	ctx context.Context,
	def *store.LimitDefinition,
	binding *store.EntitlementBinding,
) {
	if def == nil || binding == nil || !e.budgetResourceEnabled(def) {
		return
	}
	defCopy := *def
	bindingCopy := *binding
	detached := context.WithoutCancel(ctx)
	e.reevalWG.Add(1)
	go func() {
		defer e.reevalWG.Done()
		defer func() {
			if r := recover(); r != nil {
				e.recordEvalError()
				e.recordReevalUnprocessed(1)
				e.logger.Error("panic in async token budget entitlement re-evaluation",
					"limit", defCopy.Name, "panic_type", fmt.Sprintf("%T", r))
			}
		}()
		e.ReevaluateAfterEntitlementChange(detached, &defCopy, &bindingCopy)
	}()
}

// ScheduleReevaluateAfterLimitDefaultChange dispatches
// ReevaluateAfterLimitDefaultChange asynchronously on a detached context so
// admin HTTP writes return immediately without blocking on large re-evaluations.
func (e *TokenBudgetEvaluator) ScheduleReevaluateAfterLimitDefaultChange(
	ctx context.Context,
	def *store.LimitDefinition,
) {
	if def == nil || !e.budgetResourceEnabled(def) {
		return
	}
	defCopy := *def
	detached := context.WithoutCancel(ctx)
	e.reevalWG.Add(1)
	go func() {
		defer e.reevalWG.Done()
		defer func() {
			if r := recover(); r != nil {
				e.recordEvalError()
				e.recordReevalUnprocessed(1)
				e.logger.Error("panic in async token budget limit-default re-evaluation",
					"limit", defCopy.Name, "panic_type", fmt.Sprintf("%T", r))
			}
		}()
		e.ReevaluateAfterLimitDefaultChange(detached, &defCopy)
	}()
}

func (e *TokenBudgetEvaluator) getReevalPageSize() int {
	if e != nil && e.reevalPageSize > 0 {
		return e.reevalPageSize
	}
	return defaultReevalPageSize
}

func (e *TokenBudgetEvaluator) getReevalTimeout() time.Duration {
	if e != nil && e.reevalTimeout > 0 {
		return e.reevalTimeout
	}
	return defaultReevalTimeout
}

var (
	// ErrBudgetWindowClosed is returned when an override targets a closed window.
	ErrBudgetWindowClosed = errors.New("budget window is already closed")
	// ErrBudgetOverrideInvalidRange is returned when override_until is outside
	// (now, window_end_utc].
	ErrBudgetOverrideInvalidRange = errors.New("override_until must be after now and at or before window_end_utc")
)

// clearUnmetThresholdBits clears threshold notification bits whose thresholds
// are no longer met after a cap is raised or removed, so a subsequent
// re-crossing notifies again.
//
// IMPORTANT:
//   - Limit-change re-evaluation calls this when a cap is raised or removed
//     (lowering consumption below previously-notified thresholds).
//   - Admin overrides do NOT clear thresholds_notified bits.
func clearUnmetThresholdBits(notified, consumed, capVal int64) int64 {
	if capVal <= 0 {
		// Unlimited: no threshold is met.
		return notified &^ (store.UsageBudgetThresholdBit50 | store.UsageBudgetThresholdBit80 | store.UsageBudgetThresholdBit100)
	}
	out := notified
	if !exceedsPercent(consumed, capVal, 50) {
		out &^= store.UsageBudgetThresholdBit50
	}
	if !exceedsPercent(consumed, capVal, 80) {
		out &^= store.UsageBudgetThresholdBit80
	}
	if consumed < capVal {
		out &^= store.UsageBudgetThresholdBit100
	}
	return out
}

// budgetWindowForLimit returns the current open UTC window [start, end) at now
// for a usage budget LimitDefinition name from the canonical spec table, or
// ok=false if the limit name is not in the table.
func budgetWindowForLimit(limitName string, now time.Time) (start, end time.Time, ok bool) {
	spec, found := store.UsageBudgetLimitSpecByName(limitName)
	if !found {
		return time.Time{}, time.Time{}, false
	}
	return store.ResolveUsageBudgetWindow(spec.WindowKind, now)
}

// budgetEvalSpecFromRow reconstructs a budgetEvalSpec from an existing
// usage_budget_state row and its LimitDefinition.
func budgetEvalSpecFromRow(def *store.LimitDefinition, row *store.UsageBudgetState) (budgetEvalSpec, bool) {
	if def == nil || row == nil {
		return budgetEvalSpec{}, false
	}
	limitSpec, ok := store.UsageBudgetLimitSpecByName(def.Name)
	if !ok {
		return budgetEvalSpec{}, false
	}
	spec := budgetEvalSpec{
		limitName:      def.Name,
		resourceType:   limitSpec.ResourceType,
		unit:           limitSpec.Unit,
		counterColumn:  limitSpec.CounterColumn,
		scopeKind:      row.ScopeKind,
		scopeID:        row.ScopeID,
		projectScopeID: row.ProjectScopeID,
		windowStartUTC: row.WindowStartUTC,
		windowEndUTC:   row.WindowEndUTC,
	}
	switch row.ScopeKind {
	case store.UsageScopeKindAgent:
		spec.bindingScope = store.QuotaScopeProject
		spec.bindingScopeID = row.ProjectScopeID
	case store.UsageScopeKindProject:
		spec.counterScopeID = row.ScopeID
		spec.bindingScope = store.QuotaScopeProject
		spec.bindingScopeID = row.ScopeID
	case store.UsageScopeKindUser:
		spec.counterScopeID = row.ScopeID
		spec.bindingSubject = row.ScopeID
		spec.bindingScope = store.QuotaScopeSystem
		spec.bindingScopeID = ""
	case store.UsageScopeKindUserProject:
		spec.counterScopeID = row.ScopeID + ":" + row.ProjectScopeID
		spec.bindingSubject = row.ScopeID
		spec.bindingScope = store.QuotaScopeProject
		spec.bindingScopeID = row.ProjectScopeID
	case store.UsageScopeKindGroup:
		if row.ProjectScopeID != "" {
			spec.bindingScope = store.QuotaScopeProject
			spec.bindingScopeID = row.ProjectScopeID
		} else {
			spec.bindingScope = store.QuotaScopeSystem
			spec.bindingScopeID = ""
		}
	default:
		return budgetEvalSpec{}, false
	}
	return spec, true
}

// OverrideBudgetResult captures the before/after state and live view returned
// by OverrideBudgetState.
type OverrideBudgetResult struct {
	Before    *store.UsageBudgetState
	After     *store.UsageBudgetState
	LimitName string
	Unit      string
	Consumed  int64
	Cap       int64
	Action    string
	Sum       store.UsageBudgetCounterSum
}

// OverrideBudgetState sets or clears override_until on an open usage_budget_state
// row using optimistic CAS on state_version.
//
// Semantics:
//   - Setting override_until (non-nil): requires now < override_until <= window_end_utc;
//     moves exhausted|warn -> ok, preserves thresholds_notified (override does NOT
//     clear notification bits), and bumps state_version.
//   - Clearing override_until (nil): clears override_until, recomputes state from
//     live consumption vs effective cap (so consumed >= cap returns to exhausted,
//     >= 50% to warn, else ok), preserves thresholds_notified, and bumps state_version.
func (e *TokenBudgetEvaluator) OverrideBudgetState(
	ctx context.Context,
	row *store.UsageBudgetState,
	overrideUntil *time.Time,
	expectedVersion int64,
) (*OverrideBudgetResult, error) {
	if row == nil {
		return nil, store.ErrNotFound
	}
	// Re-read the row inside the CAS attempt so the CAS candidate is built from
	// the authoritative row at expectedVersion rather than the handler's earlier
	// snapshot (O2). If the version already moved, reject immediately with 412.
	current, err := e.store.GetUsageBudgetStateByID(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	if current.StateVersion != expectedVersion {
		return nil, store.ErrBudgetStateConflict
	}

	now := e.now()
	if !current.WindowEndUTC.After(now) {
		return nil, ErrBudgetWindowClosed
	}

	var nextOverride *time.Time
	if overrideUntil != nil {
		t := overrideUntil.UTC().Truncate(time.Microsecond)
		if !t.After(now) || t.After(current.WindowEndUTC) {
			return nil, ErrBudgetOverrideInvalidRange
		}
		nextOverride = &t
	}

	def, err := e.store.GetLimitDefinition(ctx, current.LimitDefinitionID)
	if err != nil {
		return nil, fmt.Errorf("get limit definition: %w", err)
	}
	spec, ok := budgetEvalSpecFromRow(def, current)
	if !ok {
		return nil, fmt.Errorf("%w: unsupported budget scope kind %q", store.ErrInvalidInput, current.ScopeKind)
	}

	// Structural fresh-cap writer rule (strict): construct a fresh uncached
	// strict cache AFTER reading current so binding-load errors are never
	// mistaken for cap 0 (unlimited) on an override-clear lowering path (O1).
	freshCache := newStrictTokenLimitEvalCache(e.quota)
	var capVal int64
	var action string
	if spec.scopeKind == store.UsageScopeKindGroup {
		capVal, action, err = freshCache.resolveGroupByID(
			ctx, def.ID, spec.scopeID, spec.bindingScope, spec.bindingScopeID,
		)
	} else if spec.scopeKind == store.UsageScopeKindAgent {
		capVal, action, err = freshCache.resolveAgentDefaultByID(
			ctx, def.ID, spec.bindingScopeID,
		)
	} else {
		capVal, action, err = freshCache.resolveByID(
			ctx, def.ID, spec.bindingSubject, spec.bindingScope, spec.bindingScopeID,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("resolve effective token limit: %w", err)
	}

	var sum store.UsageBudgetCounterSum
	var consumed int64
	if spec.counterColumn == store.UsageBudgetCounterQuotaMillis {
		qSum, qErr := e.store.SumQuotaUsageWindow(
			ctx, spec.scopeKind, spec.scopeID, quotaUsageProjectScopeID(spec), spec.windowStartUTC, spec.windowEndUTC,
		)
		if qErr != nil {
			return nil, fmt.Errorf("sum quota usage window: %w", qErr)
		}
		if qSum != nil {
			consumed = qSum.TotalWeightedMillis
			sum.Saturated = qSum.Saturated
		}
	} else {
		if spec.scopeKind == store.UsageScopeKindGroup {
			sum, err = e.store.SumUsageGroupRollupWindow(
				ctx, spec.scopeID, spec.projectScopeID, spec.windowStartUTC, spec.windowEndUTC,
			)
		} else {
			sum, err = e.store.SumUsageScopeCounterWindow(
				ctx, spec.scopeKind, spec.counterScopeID, spec.windowStartUTC, spec.windowEndUTC,
			)
		}
		if err != nil {
			return nil, fmt.Errorf("sum scope counter window: %w", err)
		}
		consumed = budgetConsumedFromSum(spec.counterColumn, sum)
	}

	var nextState string
	if nextOverride != nil {
		// Active override lowers exhausted|warn -> ok for the override period.
		// Override intentionally does NOT clear thresholds_notified bits.
		nextState = store.UsageBudgetStateOK
	} else {
		// Clearing override re-evaluates against live consumption and effective cap.
		if capVal <= 0 {
			nextState = store.UsageBudgetStateOK
		} else {
			nextState = computeBudgetState(consumed, capVal)
		}
	}

	beforeCopy := *current
	candidate := *current
	candidate.State = nextState
	candidate.ConsumedAtEval = consumed
	candidate.CapAtEval = capVal
	candidate.OverrideUntil = nextOverride
	// Override does NOT clear ThresholdsNotified.

	swapped, err := e.store.CompareAndSwapUsageBudgetState(ctx, expectedVersion, &candidate)
	if err != nil {
		return nil, err
	}

	// Fire threshold hook strictly after successful CAS on any upward transition
	// (e.g., clearing an override early when consumption crossed warn/exhausted
	// while the override was active). Downward transitions (setting an override)
	// never fire the hook.
	if crossed := budgetCrossedThresholdBits(beforeCopy.State, beforeCopy.ConsumedAtEval, beforeCopy.CapAtEval, swapped.State, swapped.ConsumedAtEval, swapped.CapAtEval, nextOverride != nil); crossed != 0 {
		e.fireThresholdHook(ctx, BudgetThresholdCrossing{
			StateID:        swapped.ID,
			LimitName:      def.Name,
			LimitDefID:     def.ID,
			Unit:           spec.unit,
			ScopeKind:      swapped.ScopeKind,
			ScopeID:        swapped.ScopeID,
			ProjectScopeID: swapped.ProjectScopeID,
			WindowStartUTC: swapped.WindowStartUTC,
			WindowEndUTC:   swapped.WindowEndUTC,
			PrevState:      beforeCopy.State,
			NewState:       swapped.State,
			CrossedBits:    crossed,
			Consumed:       swapped.ConsumedAtEval,
			Cap:            swapped.CapAtEval,
			TokenAction:    action,
			StateVersion:   swapped.StateVersion,
		})
	}

	return &OverrideBudgetResult{
		Before:    &beforeCopy,
		After:     swapped,
		LimitName: def.Name,
		Unit:      spec.unit,
		Consumed:  consumed,
		Cap:       capVal,
		Action:    action,
		Sum:       sum,
	}, nil
}

// ReevaluateAfterEntitlementChange re-evaluates affected open-window budget
// states after an llm_tokens EntitlementBinding is created, updated, or deleted.
// Runs on a context detached from client HTTP cancellation with a bounded
// timeout so a client disconnect does not abandon remaining open rows. Errors
// are logged and counted via evalErrors / reevalUnprocessed; they never fail
// the already-committed admin write.
func (e *TokenBudgetEvaluator) ReevaluateAfterEntitlementChange(
	ctx context.Context,
	def *store.LimitDefinition,
	binding *store.EntitlementBinding,
) {
	if def == nil || binding == nil || !e.budgetResourceEnabled(def) {
		return
	}
	reevalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.getReevalTimeout())
	defer cancel()

	limitSpec, ok := store.UsageBudgetLimitSpecByName(def.Name)
	if !ok {
		return
	}
	now := e.now()
	winStart, winEnd, ok := budgetWindowForLimit(def.Name, now)
	if !ok {
		return
	}

	// Targeted single-scope re-evaluation for direct user or project bindings
	// (including creating a state row when a newly added/lowered cap is already
	// exceeded by current-window consumption).
	switch {
	case binding.SubjectType == store.EntitlementSubjectSystemDefault &&
		binding.ScopeType == store.QuotaScopeProject &&
		binding.ScopeID != "" &&
		limitSpec.ScopeKind == store.UsageScopeKindProject:
		spec := budgetEvalSpec{
			limitName:      def.Name,
			resourceType:   limitSpec.ResourceType,
			unit:           limitSpec.Unit,
			counterColumn:  limitSpec.CounterColumn,
			scopeKind:      store.UsageScopeKindProject,
			scopeID:        binding.ScopeID,
			counterScopeID: binding.ScopeID,
			bindingScope:   store.QuotaScopeProject,
			bindingScopeID: binding.ScopeID,
			windowStartUTC: winStart,
			windowEndUTC:   winEnd,
		}
		if err := e.reevaluateSpec(reevalCtx, spec, def, now); err != nil {
			e.recordReevalUnprocessed(1)
			e.recordReevalError(spec, err)
		}
		return

	case binding.SubjectType == store.EntitlementSubjectUser &&
		binding.SubjectID != "" &&
		limitSpec.ScopeKind == store.UsageScopeKindUser:
		spec := budgetEvalSpec{
			limitName:      def.Name,
			resourceType:   limitSpec.ResourceType,
			unit:           limitSpec.Unit,
			counterColumn:  limitSpec.CounterColumn,
			scopeKind:      store.UsageScopeKindUser,
			scopeID:        binding.SubjectID,
			counterScopeID: binding.SubjectID,
			bindingSubject: binding.SubjectID,
			bindingScope:   store.QuotaScopeSystem,
			bindingScopeID: "",
			windowStartUTC: winStart,
			windowEndUTC:   winEnd,
		}
		if err := e.reevaluateSpec(reevalCtx, spec, def, now); err != nil {
			e.recordReevalUnprocessed(1)
			e.recordReevalError(spec, err)
		}
		return

	case binding.SubjectType == store.EntitlementSubjectUser &&
		binding.SubjectID != "" &&
		binding.ScopeType == store.QuotaScopeProject &&
		binding.ScopeID != "" &&
		limitSpec.ScopeKind == store.UsageScopeKindUserProject:
		spec := budgetEvalSpec{
			limitName:      def.Name,
			resourceType:   limitSpec.ResourceType,
			unit:           limitSpec.Unit,
			counterColumn:  limitSpec.CounterColumn,
			scopeKind:      store.UsageScopeKindUserProject,
			scopeID:        binding.SubjectID,
			projectScopeID: binding.ScopeID,
			counterScopeID: binding.SubjectID + ":" + binding.ScopeID,
			bindingSubject: binding.SubjectID,
			bindingScope:   store.QuotaScopeProject,
			bindingScopeID: binding.ScopeID,
			windowStartUTC: winStart,
			windowEndUTC:   winEnd,
		}
		if err := e.reevaluateSpec(reevalCtx, spec, def, now); err != nil {
			e.recordReevalUnprocessed(1)
			e.recordReevalError(spec, err)
		}
		return

	case binding.SubjectType == store.EntitlementSubjectGroup &&
		binding.SubjectID != "" &&
		(limitSpec.PooledGroup || store.IsWeightedPooledGroupBudgetLimit(def.Name)):
		projectScopeID := ""
		bindingScope := store.QuotaScopeSystem
		bindingScopeID := ""
		if binding.ScopeType == store.QuotaScopeProject && binding.ScopeID != "" {
			projectScopeID = binding.ScopeID
			bindingScope = store.QuotaScopeProject
			bindingScopeID = binding.ScopeID
		}
		spec := budgetEvalSpec{
			limitName:      def.Name,
			resourceType:   limitSpec.ResourceType,
			unit:           limitSpec.Unit,
			counterColumn:  limitSpec.CounterColumn,
			scopeKind:      store.UsageScopeKindGroup,
			scopeID:        binding.SubjectID,
			projectScopeID: projectScopeID,
			bindingScope:   bindingScope,
			bindingScopeID: bindingScopeID,
			windowStartUTC: winStart,
			windowEndUTC:   winEnd,
		}
		if err := e.reevaluateSpec(reevalCtx, spec, def, now); err != nil {
			e.recordReevalUnprocessed(1)
			e.recordReevalError(spec, err)
		}
		return
	}

	// System-wide, project-default-for-user_project, or group bindings:
	// keyset-paginate through all existing open-window state rows for this
	// limit (pushing any project scope filter into the DB query).
	projectFilter := ""
	if binding.ScopeType == store.QuotaScopeProject && binding.ScopeID != "" {
		projectFilter = binding.ScopeID
	}
	e.reevaluateOpenRowsForLimit(reevalCtx, def, projectFilter, now)
}

// ReevaluateAfterLimitDefaultChange re-evaluates all existing open-window
// budget states for an llm_tokens LimitDefinition after its default_value
// changes. Runs on a context detached from client HTTP cancellation with a
// bounded timeout and keyset-paginates over every open row for the limit.
// Scopes with no state row yet are evaluated on their next ingest or admission.
func (e *TokenBudgetEvaluator) ReevaluateAfterLimitDefaultChange(ctx context.Context, def *store.LimitDefinition) {
	if def == nil || !e.budgetResourceEnabled(def) {
		return
	}
	reevalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.getReevalTimeout())
	defer cancel()

	e.reevaluateOpenRowsForLimit(reevalCtx, def, "", e.now())
}

func (e *TokenBudgetEvaluator) reevaluateOpenRowsForLimit(
	ctx context.Context,
	def *store.LimitDefinition,
	projectFilter string,
	now time.Time,
) {
	pageSize := e.getReevalPageSize()
	afterID := ""
	var processed int

	for {
		if err := ctx.Err(); err != nil {
			e.recordEvalError()
			e.recordReevalUnprocessed(1)
			e.logger.Warn("token budget re-evaluation interrupted before completing all open rows",
				"limit", def.Name,
				"limit_id", def.ID,
				"project_filter", projectFilter,
				"processed", processed,
				"after_id", afterID,
				"error", err)
			return
		}

		rows, err := e.store.ListOpenUsageBudgetStatesByLimit(ctx, def.ID, now, projectFilter, afterID, pageSize)
		if err != nil {
			e.recordEvalError()
			e.recordReevalUnprocessed(1)
			e.logger.Warn("token budget re-evaluation failed to list open rows",
				"limit", def.Name,
				"limit_id", def.ID,
				"project_filter", projectFilter,
				"processed", processed,
				"after_id", afterID,
				"error", err)
			return
		}
		if len(rows) == 0 {
			return
		}

		for i, row := range rows {
			if err := ctx.Err(); err != nil {
				remaining := int64(len(rows) - i)
				e.recordEvalError()
				e.recordReevalUnprocessed(remaining)
				e.logger.Warn("token budget re-evaluation timed out with unprocessed rows in page",
					"limit", def.Name,
					"limit_id", def.ID,
					"project_filter", projectFilter,
					"processed", processed,
					"unprocessed_in_page", remaining,
					"error", err)
				return
			}
			spec, ok := budgetEvalSpecFromRow(def, row)
			if !ok {
				continue
			}
			if err := e.reevaluateSpec(ctx, spec, def, now); err != nil {
				e.recordReevalUnprocessed(1)
				e.recordReevalError(spec, err)
			}
			processed++
		}

		if len(rows) < pageSize {
			return
		}
		afterID = rows[len(rows)-1].ID
	}
}

func (e *TokenBudgetEvaluator) recordReevalError(spec budgetEvalSpec, err error) {
	e.recordEvalError()
	e.logger.Warn("token budget re-evaluation failed",
		"limit", spec.limitName,
		"scope_kind", spec.scopeKind,
		"scope_id", spec.scopeID,
		"project_scope_id", spec.projectScopeID,
		"window_start_utc", spec.windowStartUTC,
		"error", err)
}

// reevaluateSpec recomputes the effective cap and live consumption for spec and
// updates usage_budget_state via CAS. Unlike evaluateSpec (which is strictly
// monotonic upward), reevaluateSpec is permitted to lower state (exhausted ->
// warn|ok, warn -> ok) when a cap is raised or removed, and clears
// thresholds_notified bits for thresholds no longer met.
//
// Obeys the structural fresh-cap writer rule: reads existing first and resolves
// the effective (cap, action) FRESH (uncached) on every CAS attempt.
func (e *TokenBudgetEvaluator) reevaluateSpec(
	ctx context.Context,
	spec budgetEvalSpec,
	def *store.LimitDefinition,
	now time.Time,
) error {
	key := store.UsageBudgetStateKey{
		LimitDefinitionID: def.ID,
		ScopeKind:         spec.scopeKind,
		ScopeID:           spec.scopeID,
		ProjectScopeID:    spec.projectScopeID,
		WindowStartUTC:    spec.windowStartUTC,
	}

	for attempt := 0; attempt < maxBudgetEvalCASRetries; attempt++ {
		existing, err := e.store.GetUsageBudgetState(ctx, key)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("get usage budget state: %w", err)
		}

		// Structural fresh-cap writer rule (strict): resolve cap FRESH (uncached,
		// propagating binding-load errors) AFTER reading existing on every CAS
		// attempt so concurrent binding edits cannot write an outdated cap on
		// retry and transient store errors are never treated as cap 0 (unlimited).
		freshCache := newStrictTokenLimitEvalCache(e.quota)
		var capVal int64
		var action string
		if spec.scopeKind == store.UsageScopeKindGroup {
			capVal, action, err = freshCache.resolveGroupByID(
				ctx, def.ID, spec.scopeID, spec.bindingScope, spec.bindingScopeID,
			)
		} else if spec.scopeKind == store.UsageScopeKindAgent {
			capVal, action, err = freshCache.resolveAgentDefaultByID(
				ctx, def.ID, spec.bindingScopeID,
			)
		} else {
			capVal, action, err = freshCache.resolveByID(
				ctx, def.ID, spec.bindingSubject, spec.bindingScope, spec.bindingScopeID,
			)
		}
		if err != nil {
			return fmt.Errorf("resolve effective token limit %q: %w", spec.limitName, err)
		}

		var consumed int64
		if spec.counterColumn == store.UsageBudgetCounterQuotaMillis {
			qSum, qErr := e.store.SumQuotaUsageWindow(
				ctx, spec.scopeKind, spec.scopeID, quotaUsageProjectScopeID(spec), spec.windowStartUTC, spec.windowEndUTC,
			)
			if qErr != nil {
				return fmt.Errorf("sum quota usage window: %w", qErr)
			}
			if qSum != nil {
				consumed = qSum.TotalWeightedMillis
			}
		} else {
			var sum store.UsageBudgetCounterSum
			if spec.scopeKind == store.UsageScopeKindGroup {
				sum, err = e.store.SumUsageGroupRollupWindow(
					ctx, spec.scopeID, spec.projectScopeID, spec.windowStartUTC, spec.windowEndUTC,
				)
			} else {
				sum, err = e.store.SumUsageScopeCounterWindow(
					ctx, spec.scopeKind, spec.counterScopeID, spec.windowStartUTC, spec.windowEndUTC,
				)
			}
			if err != nil {
				return fmt.Errorf("sum scope counter window: %w", err)
			}
			consumed = budgetConsumedFromSum(spec.counterColumn, sum)
		}

		if existing == nil {
			// No row exists yet. Only create one if a finite cap applies and
			// consumption is already non-zero (so lowering/adding a cap below
			// existing consumption immediately records warn/exhausted).
			if capVal <= 0 || consumed <= 0 {
				return nil
			}
			computedState := computeBudgetState(consumed, capVal)
			created, createErr := e.store.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
				LimitDefinitionID: def.ID,
				ScopeKind:         spec.scopeKind,
				ScopeID:           spec.scopeID,
				ProjectScopeID:    spec.projectScopeID,
				WindowStartUTC:    spec.windowStartUTC,
				WindowEndUTC:      spec.windowEndUTC,
				State:             computedState,
				ConsumedAtEval:    consumed,
				CapAtEval:         capVal,
				StateVersion:      1,
			})
			if createErr != nil {
				if errors.Is(createErr, store.ErrAlreadyExists) {
					continue
				}
				return fmt.Errorf("create usage budget state: %w", createErr)
			}
			if crossed := budgetCrossedThresholdBits("", 0, 0, computedState, created.ConsumedAtEval, created.CapAtEval, false); crossed != 0 {
				e.fireThresholdHook(ctx, BudgetThresholdCrossing{
					StateID:        created.ID,
					LimitName:      spec.limitName,
					LimitDefID:     def.ID,
					Unit:           spec.unit,
					ScopeKind:      spec.scopeKind,
					ScopeID:        spec.scopeID,
					ProjectScopeID: spec.projectScopeID,
					WindowStartUTC: created.WindowStartUTC,
					WindowEndUTC:   created.WindowEndUTC,
					PrevState:      "",
					NewState:       computedState,
					CrossedBits:    crossed,
					Consumed:       created.ConsumedAtEval,
					Cap:            created.CapAtEval,
					TokenAction:    action,
					StateVersion:   created.StateVersion,
				})
			}
			return nil
		}

		overrideActive := existing.OverrideUntil != nil && existing.OverrideUntil.After(now)
		var nextState string
		if overrideActive {
			// Active override keeps state at ok until override_until elapses.
			nextState = existing.State
		} else if capVal <= 0 {
			// Cap removed (unlimited): lower state to ok.
			nextState = store.UsageBudgetStateOK
		} else {
			nextState = computeBudgetState(consumed, capVal)
		}

		// Clear thresholds_notified bits for any threshold no longer met under
		// the current effective cap (including when an ingest between the
		// binding commit and re-evaluation already updated CapAtEval). Because
		// consumption never decreases within a window, an unmet previously-set
		// bit can only result from a cap raise or removal.
		// Admin overrides do NOT call reevaluateSpec and preserve bits.
		nextNotified := clearUnmetThresholdBits(existing.ThresholdsNotified, consumed, capVal)

		if nextState == existing.State &&
			consumed == existing.ConsumedAtEval &&
			capVal == existing.CapAtEval &&
			nextNotified == existing.ThresholdsNotified {
			return nil
		}

		candidate := *existing
		candidate.State = nextState
		candidate.ConsumedAtEval = consumed
		candidate.CapAtEval = capVal
		candidate.ThresholdsNotified = nextNotified

		swapped, swapErr := e.store.CompareAndSwapUsageBudgetState(ctx, existing.StateVersion, &candidate)
		if swapErr != nil {
			if errors.Is(swapErr, store.ErrBudgetStateConflict) {
				continue
			}
			return fmt.Errorf("cas usage budget state: %w", swapErr)
		}

		if crossed := budgetCrossedThresholdBits(existing.State, existing.ConsumedAtEval, existing.CapAtEval, nextState, swapped.ConsumedAtEval, swapped.CapAtEval, overrideActive); crossed != 0 {
			e.fireThresholdHook(ctx, BudgetThresholdCrossing{
				StateID:        swapped.ID,
				LimitName:      spec.limitName,
				LimitDefID:     def.ID,
				Unit:           spec.unit,
				ScopeKind:      spec.scopeKind,
				ScopeID:        spec.scopeID,
				ProjectScopeID: spec.projectScopeID,
				WindowStartUTC: swapped.WindowStartUTC,
				WindowEndUTC:   swapped.WindowEndUTC,
				PrevState:      existing.State,
				NewState:       nextState,
				CrossedBits:    crossed,
				Consumed:       swapped.ConsumedAtEval,
				Cap:            swapped.CapAtEval,
				TokenAction:    action,
				StateVersion:   swapped.StateVersion,
			})
		}
		return nil
	}

	return fmt.Errorf("usage budget state CAS retries exhausted during re-evaluation for %s (%s/%s)",
		spec.limitName, spec.scopeKind, spec.scopeID)
}
