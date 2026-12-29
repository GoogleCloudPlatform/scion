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

// Structural invariant for all usage_budget_state writers (evaluateSpec,
// reevaluateSpec, OverrideBudgetState):
//
//   Every budget-state writer MUST resolve the effective (cap, token_action)
//   FRESH (uncached, via a fresh tokenLimitEvalCache) AFTER reading the
//   usage_budget_state row, on EVERY CAS attempt that writes.
//
//   A per-call tokenLimitEvalCache may ONLY be used to decide to skip (when
//   the cached effective cap <= 0 -> no write), never as the cap persisted
//   into usage_budget_state. This guarantees that neither the create path nor
//   the existing-row update path nor a CAS retry can write a stale cap after a
//   concurrent entitlement/limit change commits.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/usagequota"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// tokenBudgetWarnThresholdPct is the lowest default soft threshold (50%;
	// default soft thresholds are 50% and 80%, hard threshold 100%, per D4).
	tokenBudgetWarnThresholdPct = 50

	// maxBudgetEvalCASRetries bounds optimistic CAS retries when concurrent
	// evaluators contend on the same (limit, scope, window) row.
	maxBudgetEvalCASRetries = 16
)

// BudgetThresholdCrossing describes a monotonic state or threshold transition
// persisted via CAS in usage_budget_state (e.g. "" -> warn at 50%, warn 50% ->
// 80%, warn -> exhausted at 100%, or "" -> exhausted carrying all crossed bits).
// Consumed by P3.2 breach side effects (notifications, suspend sweep, analytics,
// metrics) via BudgetThresholdHook.
type BudgetThresholdCrossing struct {
	StateID        string
	LimitName      string
	LimitDefID     string
	Unit           string // "tokens" | "usd_micros"
	ScopeKind      string // "project" | "user" | "user_project" | "group"
	ScopeID        string
	ProjectScopeID string
	WindowStartUTC time.Time
	WindowEndUTC   time.Time
	PrevState      string // "" when newly created, else "ok" | "warn" | "exhausted"
	NewState       string // "warn" | "exhausted"
	CrossedBits    int64  // bitmask of newly crossed thresholds (UsageBudgetThresholdBit{50,80,100})
	Consumed       int64
	Cap            int64
	TokenAction    string // resolved effective action: "pause_new" | "suspend_and_pause" | "stop_and_pause" | "notify_only"
	StateVersion   int64
}

// BudgetThresholdHook is invoked outside any DB transaction strictly after a
// usage_budget_state create or CAS succeeds and moves the state upward into
// warn or exhausted. Because CAS succeeds for at most one writer per state
// transition, each crossing fires at most once even under concurrent evaluators.
type BudgetThresholdHook func(ctx context.Context, crossing BudgetThresholdCrossing)

// BudgetBlocker describes one exhausted blocking budget rule returned by
// IsAgentScopeExhaustedForAction.
type BudgetBlocker struct {
	LimitName      string
	Unit           string
	ScopeKind      string
	ScopeID        string
	ProjectScopeID string
	Consumed       int64
	Cap            int64
	WindowStartUTC time.Time
	WindowEndUTC   time.Time
	TokenAction    string
	OverrideUntil  *time.Time
}

// BudgetExhaustionStatus is returned by IsScopeExhaustedForAction (Seam 2 for
// P3.2 admission gate; extended in P9.2b for unit and D-unpriced cost budgets,
// and in P3 for all exhausted blocking rules).
type BudgetExhaustionStatus struct {
	Exhausted      bool
	HasActiveCap   bool
	LimitName      string
	Unit           string
	ScopeKind      string
	ScopeID        string
	ProjectScopeID string
	Consumed       int64
	Cap            int64
	WindowStartUTC time.Time
	WindowEndUTC   time.Time
	TokenAction    string
	Blockers       []BudgetBlocker

	// Populated when an active blocking (action-matching, non-overridden, cap > 0)
	// USD cost budget has unpriced metered events (cost_unpriced_events > 0) in
	// its current window. Used by admission under project
	// usage.unmeasured_policy = deny (D-unpriced); unmetered rows alone do not
	// set this flag.
	HasUnpricedCostBudget bool
	UnpricedLimitName     string
	UnpricedScopeKind     string
	UnpricedScopeID       string
	UnpricedEvents        int64
	UnpricedTokens        int64
	UnmeteredEvents       int64
}

// BudgetNoticeStatus describes the highest-severity active warn/exhausted
// budget state applicable to an agent, surfaced on usage ingest responses
// (Tokenomics P3.2 B1).
type BudgetNoticeStatus struct {
	State       string
	LimitName   string
	Unit        string
	ScopeKind   string
	Consumed    int64
	Cap         int64
	WindowEnd   time.Time
	TokenAction string
}

// TokenBudgetEvaluator evaluates raw-token and estimated USD cost consumption
// from usage_scope_counters_daily and usage_group_rollups_daily against
// configured usage budget LimitDefinitions and persists monotonic state
// transitions in usage_budget_state using optimistic CAS on state_version.
type TokenBudgetEvaluator struct {
	store                      store.Store
	quota                      *QuotaService
	pooledGroups               *PooledGroupResolver
	weightedGroups             *usagequota.WeightedGroupResolver
	logger                     *slog.Logger
	enabledFn                  func() bool
	pricingEnabledFn           func() bool
	operationalQuotasEnabledFn func() bool
	nowFn                      func() time.Time

	hookMu        sync.RWMutex
	thresholdHook BudgetThresholdHook

	evalErrors        atomic.Int64
	hookPanics        atomic.Int64
	reevalUnprocessed atomic.Int64
	reevalPageSize    int
	reevalTimeout     time.Duration
	reevalWG          sync.WaitGroup
	metrics           atomic.Pointer[OTelTokenBudgetMetrics]
}

// NewTokenBudgetEvaluator constructs a TokenBudgetEvaluator.
func NewTokenBudgetEvaluator(st store.Store, qs *QuotaService, logger *slog.Logger, enabledFn func() bool) *TokenBudgetEvaluator {
	if logger == nil {
		logger = slog.Default()
	}
	return &TokenBudgetEvaluator{
		store:        st,
		quota:        qs,
		pooledGroups: NewPooledGroupResolver(st),
		logger:       logger,
		enabledFn:    enabledFn,
		nowFn:        func() time.Time { return time.Now().UTC() },
	}
}

// SetPooledGroupResolver wires a shared PooledGroupResolver into the evaluator
// so ingest, admission, and cache invalidation share the same replica cache.
func (e *TokenBudgetEvaluator) SetPooledGroupResolver(r *PooledGroupResolver) {
	if e != nil && r != nil {
		e.pooledGroups = r
	}
}

// SetWeightedGroupResolver wires the independent WeightedGroupResolver into
// the evaluator for operational weighted team pools.
func (e *TokenBudgetEvaluator) SetWeightedGroupResolver(r *usagequota.WeightedGroupResolver) {
	if e != nil && r != nil {
		e.weightedGroups = r
	}
}

// quotaUsageProjectScopeID returns the project_scope_id key stored in
// quota_usage_daily for spec. Agent counters are keyed by (agent, agentID, "")
// in quota_usage_daily while carrying projectID on usage_budget_state for
// project-scoped default resolution and re-evaluation.
func quotaUsageProjectScopeID(spec budgetEvalSpec) string {
	if spec.scopeKind == store.UsageScopeKindAgent {
		return ""
	}
	return spec.projectScopeID
}

// SetThresholdHook installs (or clears when nil) the post-CAS threshold
// crossing callback (Seam 1 for P3.2).
func (e *TokenBudgetEvaluator) SetThresholdHook(hook BudgetThresholdHook) {
	e.hookMu.Lock()
	defer e.hookMu.Unlock()
	e.thresholdHook = hook
}

// EvalErrors returns the cumulative count of evaluation errors encountered by
// EvaluateIngestedEvents (useful for diagnostics and tests).
func (e *TokenBudgetEvaluator) EvalErrors() int64 {
	return e.evalErrors.Load()
}

// HookPanics returns the cumulative count of recovered panics from
// BudgetThresholdHook invocations.
func (e *TokenBudgetEvaluator) HookPanics() int64 {
	return e.hookPanics.Load()
}

func (e *TokenBudgetEvaluator) enabled() bool {
	if e == nil || e.store == nil || e.quota == nil {
		return false
	}
	if e.enabledFn == nil {
		return true
	}
	return e.enabledFn()
}

func (e *TokenBudgetEvaluator) pricingEnabled() bool {
	if !e.enabled() {
		return false
	}
	if e.pricingEnabledFn == nil {
		return true
	}
	return e.pricingEnabledFn()
}

// SetPricingEnabledFunc configures the predicate controlling whether USD cost
// budgets (resource_type = "llm_cost") are evaluated alongside token budgets.
func (e *TokenBudgetEvaluator) SetPricingEnabledFunc(fn func() bool) {
	if e != nil {
		e.pricingEnabledFn = fn
	}
}

func (e *TokenBudgetEvaluator) operationalQuotasEnabled() bool {
	if !e.enabled() {
		return false
	}
	if e.operationalQuotasEnabledFn == nil {
		return false
	}
	return e.operationalQuotasEnabledFn()
}

// SetOperationalQuotasEnabledFunc configures the predicate controlling whether
// operational weighted quotas (resource_type = "llm_units") are evaluated.
func (e *TokenBudgetEvaluator) SetOperationalQuotasEnabledFunc(fn func() bool) {
	if e != nil {
		e.operationalQuotasEnabledFn = fn
	}
}

func budgetConsumedFromSum(counterColumn store.UsageBudgetCounterMetric, sum store.UsageBudgetCounterSum) int64 {
	switch counterColumn {
	case store.UsageBudgetCounterCost:
		return pricing.NanosToMicros(sum.CostUSDNanos)
	default:
		return sum.TokensSummable
	}
}

func (e *TokenBudgetEvaluator) now() time.Time {
	if e != nil && e.nowFn != nil {
		return e.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (e *TokenBudgetEvaluator) fireThresholdHook(ctx context.Context, crossing BudgetThresholdCrossing) {
	e.hookMu.RLock()
	hook := e.thresholdHook
	e.hookMu.RUnlock()
	if hook == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			e.hookPanics.Add(1)
			e.logger.Error("token budget threshold hook panicked; recovered",
				"limit", crossing.LimitName,
				"scope_kind", crossing.ScopeKind,
				"scope_id", crossing.ScopeID,
				"project_scope_id", crossing.ProjectScopeID,
				"new_state", crossing.NewState,
				"panic_type", fmt.Sprintf("%T", r))
		}
	}()
	hook(ctx, crossing)
}

// utcDayWindow returns the half-open UTC day window [00:00, next 00:00) containing ts.
func utcDayWindow(ts time.Time) (start, end time.Time) {
	return store.UTCDayWindow(ts)
}

// utcMonthWindow returns the half-open UTC calendar month window [1st 00:00, next 1st 00:00) containing ts.
func utcMonthWindow(ts time.Time) (start, end time.Time) {
	return store.UTCMonthWindow(ts)
}

// exceedsPercent reports whether consumed/cap >= pct/100 without int64 overflow
// (exact for all int64 values up to math.MaxInt64 via 128-bit unsigned multiply).
func exceedsPercent(consumed, capVal, pct int64) bool {
	if capVal <= 0 {
		return false
	}
	if pct <= 0 {
		return true
	}
	if consumed <= 0 {
		return false
	}
	if pct >= 100 {
		return consumed >= capVal
	}
	hiC, loC := bits.Mul64(uint64(consumed), 100)
	hiT, loT := bits.Mul64(uint64(capVal), uint64(pct))
	return hiC > hiT || (hiC == hiT && loC >= loT)
}

func computeBudgetState(consumed, capVal int64) string {
	if capVal <= 0 {
		return ""
	}
	if consumed >= capVal {
		return store.UsageBudgetStateExhausted
	}
	if exceedsPercent(consumed, capVal, tokenBudgetWarnThresholdPct) {
		return store.UsageBudgetStateWarn
	}
	return store.UsageBudgetStateOK
}

func budgetStateRank(state string) int {
	switch state {
	case store.UsageBudgetStateOK:
		return 0
	case store.UsageBudgetStateWarn:
		return 1
	case store.UsageBudgetStateExhausted:
		return 2
	default:
		return -1
	}
}

func maxBudgetState(a, b string) string {
	if budgetStateRank(b) > budgetStateRank(a) {
		return b
	}
	return a
}

// budgetThresholdBitsForRatio returns the bitmask of thresholds (50%, 80%, 100%)
// currently met by consumed/capVal.
func budgetThresholdBitsForRatio(consumed, capVal int64) int64 {
	if capVal <= 0 {
		return 0
	}
	var bits int64
	if exceedsPercent(consumed, capVal, 50) {
		bits |= store.UsageBudgetThresholdBit50
	}
	if exceedsPercent(consumed, capVal, 80) {
		bits |= store.UsageBudgetThresholdBit80
	}
	if consumed >= capVal {
		bits |= store.UsageBudgetThresholdBit100
	}
	return bits
}

// budgetCrossedThresholdBits computes the newly crossed threshold bitmask for a
// winning create or CAS transition from (prevState, prevConsumed, prevCap) to
// (nextState, nextConsumed, nextCap). Returns 0 when an override is active,
// when nextState is not warn/exhausted, or when no new threshold was crossed.
func budgetCrossedThresholdBits(
	prevState string,
	prevConsumed, prevCap int64,
	nextState string,
	nextConsumed, nextCap int64,
	overrideActive bool,
) int64 {
	if overrideActive {
		return 0
	}
	if nextState != store.UsageBudgetStateWarn && nextState != store.UsageBudgetStateExhausted {
		return 0
	}
	nextBits := budgetThresholdBitsForRatio(nextConsumed, nextCap)
	switch nextState {
	case store.UsageBudgetStateExhausted:
		nextBits |= store.UsageBudgetThresholdBit50 | store.UsageBudgetThresholdBit80 | store.UsageBudgetThresholdBit100
	case store.UsageBudgetStateWarn:
		// Warn state cannot cross 100%; ensure 50% bit is present if warn was entered.
		nextBits &^= store.UsageBudgetThresholdBit100
		if nextBits == 0 {
			nextBits = store.UsageBudgetThresholdBit50
		}
	}

	var prevBits int64
	switch prevState {
	case "", store.UsageBudgetStateOK:
		prevBits = 0
	case store.UsageBudgetStateExhausted:
		prevBits = store.UsageBudgetThresholdBit50 | store.UsageBudgetThresholdBit80 | store.UsageBudgetThresholdBit100
	default: // warn
		prevBits = budgetThresholdBitsForRatio(prevConsumed, prevCap)
		prevBits |= store.UsageBudgetThresholdBit50
		prevBits &^= store.UsageBudgetThresholdBit100
	}
	return nextBits &^ prevBits
}

type budgetEvalSpec struct {
	limitName      string
	resourceType   string
	unit           string
	counterColumn  store.UsageBudgetCounterMetric
	scopeKind      string
	scopeID        string
	projectScopeID string
	counterScopeID string
	bindingSubject string
	bindingScope   string
	bindingScopeID string
	windowStartUTC time.Time
	windowEndUTC   time.Time
}

// EvaluateIngestedEvents evaluates every touched project, user, and
// user_project scope for newly committed usage events against all applicable
// non-zero raw-token caps in open UTC day and month windows (window_end_utc > now).
//
// Errors are logged and counted via EvalErrors; evaluation never fails or
// alters the ingest response (D4).
func (e *TokenBudgetEvaluator) EvaluateIngestedEvents(ctx context.Context, inserted []*store.UsageEvent) {
	_ = e.EvaluateIngestedEventsWithNotice(ctx, inserted)
}

// EvaluateIngestedEventsWithNotice runs EvaluateIngestedEvents and derives the
// highest-severity active non-overridden warn/exhausted notice directly from
// the states evaluated for this batch (zero extra DB queries).
func (e *TokenBudgetEvaluator) EvaluateIngestedEventsWithNotice(ctx context.Context, inserted []*store.UsageEvent) *BudgetNoticeStatus {
	if !e.enabled() || len(inserted) == 0 {
		return nil
	}
	now := e.now()

	type evalDedupeKey struct {
		limitName      string
		scopeKind      string
		scopeID        string
		projectScopeID string
		windowStartUTC time.Time
	}
	seen := make(map[evalDedupeKey]struct{}, len(inserted)*6)
	specs := make([]budgetEvalSpec, 0, len(inserted)*6)

	addIfOpen := func(spec budgetEvalSpec) {
		// Only evaluate windows still open (window_end_utc > now); late events
		// for a closed day or month must not create or mutate state rows.
		if !spec.windowEndUTC.After(now) {
			return
		}
		dk := evalDedupeKey{
			limitName:      spec.limitName,
			scopeKind:      spec.scopeKind,
			scopeID:        spec.scopeID,
			projectScopeID: spec.projectScopeID,
			windowStartUTC: spec.windowStartUTC,
		}
		if _, dup := seen[dk]; dup {
			return
		}
		seen[dk] = struct{}{}
		specs = append(specs, spec)
	}

	includeCost := e.pricingEnabled()
	includeOperationalQuotas := e.operationalQuotasEnabled()
	for _, ev := range inserted {
		if ev == nil || ev.ProjectID == "" {
			continue
		}
		billingUserID := ""
		if ev.BillingUserID != nil {
			billingUserID = *ev.BillingUserID
		}
		for _, spec := range applicableTokenBudgetSpecs(ev.AgentID, ev.ProjectID, billingUserID, ev.ChargedGroupIDs, ev.QuotaGroupIDs, ev.EventTS, includeCost, includeOperationalQuotas) {
			addIfOpen(spec)
		}
	}

	evalCache := newTokenLimitEvalCache(e.quota)
	var bestNotice *BudgetNoticeStatus
	for _, spec := range specs {
		st, action, _, err := e.evaluateSpecWithSum(ctx, spec, evalCache)
		if err != nil {
			e.recordEvalError()
			e.logger.Warn("token budget evaluation failed",
				"limit", spec.limitName,
				"scope_kind", spec.scopeKind,
				"scope_id", spec.scopeID,
				"project_scope_id", spec.projectScopeID,
				"window_start_utc", spec.windowStartUTC,
				"error", err)
			continue
		}
		if st == nil || (st.State != store.UsageBudgetStateWarn && st.State != store.UsageBudgetStateExhausted) {
			continue
		}
		if st.OverrideUntil != nil && st.OverrideUntil.After(now) {
			continue
		}
		bestNotice = pickHigherBudgetNotice(bestNotice, &BudgetNoticeStatus{
			State:       st.State,
			LimitName:   spec.limitName,
			Unit:        spec.unit,
			ScopeKind:   spec.scopeKind,
			Consumed:    st.ConsumedAtEval,
			Cap:         st.CapAtEval,
			WindowEnd:   st.WindowEndUTC,
			TokenAction: action,
		})
	}
	return bestNotice
}

func pickHigherBudgetNotice(best, cand *BudgetNoticeStatus) *BudgetNoticeStatus {
	if cand == nil {
		return best
	}
	if best == nil {
		return cand
	}
	rBest, rCand := budgetStateRank(best.State), budgetStateRank(cand.State)
	if rCand != rBest {
		if rCand > rBest {
			return cand
		}
		return best
	}
	// Tie-break by higher utilization ratio (cand.Consumed/cand.Cap > best.Consumed/best.Cap).
	if cand.Cap > 0 && best.Cap > 0 && cand.Consumed >= 0 && best.Consumed >= 0 {
		hiC, loC := bits.Mul64(uint64(cand.Consumed), uint64(best.Cap))
		hiB, loB := bits.Mul64(uint64(best.Consumed), uint64(cand.Cap))
		if hiC > hiB || (hiC == hiB && loC > loB) {
			return cand
		}
	}
	return best
}

// HighestActiveBudgetNotice reads active usage_budget_state rows for
// (projectID, billingUserID) at the evaluator's clock and returns the
// highest-severity non-overridden warn/exhausted notice, or nil.
// Used only as a fallback on ingest batches that did not run
// EvaluateIngestedEventsWithNotice (e.g. empty heartbeats or all-duplicate batches).
func (e *TokenBudgetEvaluator) HighestActiveBudgetNotice(ctx context.Context, projectID, billingUserID string) *BudgetNoticeStatus {
	if !e.enabled() || projectID == "" {
		return nil
	}
	now := e.now()
	var groupIDs []string
	if billingUserID != "" && e.pooledGroups != nil {
		var err error
		groupIDs, err = e.pooledGroups.ResolveForUser(ctx, billingUserID)
		if err != nil {
			e.logger.Warn("token budget notice: failed to resolve pooled groups",
				"billing_user_id", billingUserID, "error", err)
		}
	}
	var weightedGroupIDs []string
	if e.operationalQuotasEnabled() && billingUserID != "" && e.weightedGroups != nil {
		var err error
		weightedGroupIDs, err = e.weightedGroups.ResolveForUser(ctx, billingUserID)
		if err != nil {
			e.logger.Warn("token budget notice: failed to resolve weighted groups",
				"billing_user_id", billingUserID, "error", err)
		}
	}
	specs := applicableTokenBudgetSpecs("", projectID, billingUserID, groupIDs, weightedGroupIDs, now, e.pricingEnabled(), e.operationalQuotasEnabled())

	type scopeQuery struct {
		scopeKind      string
		scopeID        string
		projectScopeID string
		bindingSubject string
		bindingScope   string
		bindingScopeID string
	}
	type scopeDedupeKey struct {
		scopeKind      string
		scopeID        string
		projectScopeID string
	}
	seenScopes := make(map[scopeDedupeKey]struct{}, len(specs))
	queries := make([]scopeQuery, 0, len(specs))
	for _, spec := range specs {
		dk := scopeDedupeKey{
			scopeKind:      spec.scopeKind,
			scopeID:        spec.scopeID,
			projectScopeID: spec.projectScopeID,
		}
		if _, dup := seenScopes[dk]; dup {
			continue
		}
		seenScopes[dk] = struct{}{}
		queries = append(queries, scopeQuery{
			scopeKind:      spec.scopeKind,
			scopeID:        spec.scopeID,
			projectScopeID: spec.projectScopeID,
			bindingSubject: spec.bindingSubject,
			bindingScope:   spec.bindingScope,
			bindingScopeID: spec.bindingScopeID,
		})
	}

	var bestRow *store.UsageBudgetState
	var bestQuery scopeQuery
	var bestNotice *BudgetNoticeStatus
	for _, q := range queries {
		rows, err := e.store.ListUsageBudgetStatesForScope(ctx, q.scopeKind, q.scopeID, q.projectScopeID, now)
		if err != nil {
			e.logger.Warn("token budget notice lookup failed",
				"scope_kind", q.scopeKind, "scope_id", q.scopeID, "error", err)
			continue
		}
		for _, row := range rows {
			if row == nil || (row.State != store.UsageBudgetStateWarn && row.State != store.UsageBudgetStateExhausted) {
				continue
			}
			if row.OverrideUntil != nil && row.OverrideUntil.After(now) {
				continue
			}
			cand := &BudgetNoticeStatus{
				State:     row.State,
				ScopeKind: row.ScopeKind,
				Consumed:  row.ConsumedAtEval,
				Cap:       row.CapAtEval,
				WindowEnd: row.WindowEndUTC,
			}
			if pickHigherBudgetNotice(bestNotice, cand) == cand {
				bestNotice = cand
				bestRow = row
				bestQuery = q
			}
		}
	}
	if bestNotice == nil || bestRow == nil {
		return nil
	}
	if def, err := e.store.GetLimitDefinition(ctx, bestRow.LimitDefinitionID); err == nil && def != nil {
		bestNotice.LimitName = def.Name
		if limitSpec, ok := store.UsageBudgetLimitSpecByName(def.Name); ok {
			bestNotice.Unit = limitSpec.Unit
		} else {
			bestNotice.Unit = def.Unit
		}
		var action string
		var rerr error
		if bestQuery.scopeKind == store.UsageScopeKindGroup {
			_, action, rerr = e.quota.ResolveEffectiveGroupTokenLimit(
				ctx, def.ID, bestQuery.scopeID, bestQuery.bindingScope, bestQuery.bindingScopeID,
			)
		} else if bestQuery.scopeKind == store.UsageScopeKindAgent {
			_, action, rerr = e.quota.ResolveEffectiveAgentTokenLimit(
				ctx, def.ID, bestQuery.bindingScopeID,
			)
		} else {
			_, action, rerr = e.quota.ResolveEffectiveTokenLimit(
				ctx, def.ID, bestQuery.bindingSubject, bestQuery.bindingScope, bestQuery.bindingScopeID,
			)
		}
		if rerr == nil && action != "" {
			bestNotice.TokenAction = action
		}
	}
	if bestNotice.TokenAction == "" {
		bestNotice.TokenAction = store.TokenActionPauseNew
	}
	return bestNotice
}

func budgetSpecsForScope(
	scopeKind, scopeID, projectScopeID string,
	ts time.Time,
	includeCost, includeOperationalQuotas bool,
) []budgetEvalSpec {
	limitSpecs := store.UsageBudgetLimitSpecsByScopeFiltered(scopeKind, includeCost, includeOperationalQuotas)
	out := make([]budgetEvalSpec, 0, len(limitSpecs))
	for _, ls := range limitSpecs {
		winStart, winEnd, ok := store.ResolveUsageBudgetWindow(ls.WindowKind, ts)
		if !ok {
			continue
		}
		spec := budgetEvalSpec{
			limitName:      ls.Name,
			resourceType:   ls.ResourceType,
			unit:           ls.Unit,
			counterColumn:  ls.CounterColumn,
			scopeKind:      scopeKind,
			scopeID:        scopeID,
			projectScopeID: projectScopeID,
			windowStartUTC: winStart,
			windowEndUTC:   winEnd,
		}
		switch scopeKind {
		case store.UsageScopeKindAgent:
			spec.bindingScope = store.QuotaScopeProject
			spec.bindingScopeID = projectScopeID
		case store.UsageScopeKindProject:
			spec.counterScopeID = scopeID
			spec.bindingScope = store.QuotaScopeProject
			spec.bindingScopeID = scopeID
		case store.UsageScopeKindUser:
			spec.counterScopeID = scopeID
			spec.bindingSubject = scopeID
			spec.bindingScope = store.QuotaScopeSystem
			spec.bindingScopeID = ""
		case store.UsageScopeKindUserProject:
			spec.counterScopeID = scopeID + ":" + projectScopeID
			spec.bindingSubject = scopeID
			spec.bindingScope = store.QuotaScopeProject
			spec.bindingScopeID = projectScopeID
		case store.UsageScopeKindGroup:
			if projectScopeID != "" {
				spec.bindingScope = store.QuotaScopeProject
				spec.bindingScopeID = projectScopeID
			} else {
				spec.bindingScope = store.QuotaScopeSystem
				spec.bindingScopeID = ""
			}
		}
		out = append(out, spec)
	}
	return out
}

func weightedGroupTokenBudgetSpecs(groupID, projectScopeID string, ts time.Time) []budgetEvalSpec {
	limitSpecs := store.UsageBudgetLimitSpecsByScopeFiltered(store.UsageScopeKindGroup, false, true)
	out := make([]budgetEvalSpec, 0, len(limitSpecs))
	for _, ls := range limitSpecs {
		if ls.ResourceType != store.LimitResourceTypeLLMUnits {
			continue
		}
		winStart, winEnd, ok := store.ResolveUsageBudgetWindow(ls.WindowKind, ts)
		if !ok {
			continue
		}
		bindingScope := store.QuotaScopeSystem
		bindingScopeID := ""
		if projectScopeID != "" {
			bindingScope = store.QuotaScopeProject
			bindingScopeID = projectScopeID
		}
		out = append(out, budgetEvalSpec{
			limitName:      ls.Name,
			resourceType:   ls.ResourceType,
			unit:           ls.Unit,
			counterColumn:  ls.CounterColumn,
			scopeKind:      store.UsageScopeKindGroup,
			scopeID:        groupID,
			projectScopeID: projectScopeID,
			bindingScope:   bindingScope,
			bindingScopeID: bindingScopeID,
			windowStartUTC: winStart,
			windowEndUTC:   winEnd,
		})
	}
	return out
}

func applicableTokenBudgetSpecs(agentID, projectID, billingUserID string, legacyGroupIDs, weightedGroupIDs []string, ts time.Time, includeCost, includeOperationalQuotas bool) []budgetEvalSpec {
	specs := make([]budgetEvalSpec, 0, 12)
	if agentID != "" && includeOperationalQuotas {
		specs = append(specs, budgetSpecsForScope(store.UsageScopeKindAgent, agentID, projectID, ts, includeCost, includeOperationalQuotas)...)
	}
	specs = append(specs, budgetSpecsForScope(store.UsageScopeKindProject, projectID, "", ts, includeCost, includeOperationalQuotas)...)
	if billingUserID != "" {
		specs = append(specs, budgetSpecsForScope(store.UsageScopeKindUser, billingUserID, "", ts, includeCost, includeOperationalQuotas)...)
		specs = append(specs, budgetSpecsForScope(store.UsageScopeKindUserProject, billingUserID, projectID, ts, includeCost, includeOperationalQuotas)...)
	}
	// Legacy pooled user-group scopes (raw tokens and USD cost only).
	for _, gid := range legacyGroupIDs {
		if gid == "" {
			continue
		}
		specs = append(specs, groupTokenBudgetSpecs(gid, "", ts, includeCost, false)...)
		specs = append(specs, groupTokenBudgetSpecs(gid, projectID, ts, includeCost, false)...)
	}
	// Independent weighted operational-quota team pools (global and project-scoped).
	if includeOperationalQuotas {
		for _, gid := range weightedGroupIDs {
			if gid == "" {
				continue
			}
			specs = append(specs, weightedGroupTokenBudgetSpecs(gid, "", ts)...)
			specs = append(specs, weightedGroupTokenBudgetSpecs(gid, projectID, ts)...)
		}
	}
	return specs
}

func groupTokenBudgetSpecs(groupID, projectScopeID string, ts time.Time, includeCost, includeOperationalQuotas bool) []budgetEvalSpec {
	return budgetSpecsForScope(store.UsageScopeKindGroup, groupID, projectScopeID, ts, includeCost, includeOperationalQuotas)
}

// EvaluateGroupScope evaluates the active pooled-group budgets for
// (groupID, projectScopeID) at `now`. Called by the pooled-group seeder right
// after writing origin="seed" rows so usage_budget_state reflects newly seeded
// spend immediately.
func (e *TokenBudgetEvaluator) EvaluateGroupScope(ctx context.Context, groupID, projectScopeID string, now time.Time) error {
	if !e.enabled() || groupID == "" {
		return nil
	}
	if now.IsZero() {
		now = e.now()
	} else {
		now = now.UTC()
	}
	specs := groupTokenBudgetSpecs(groupID, projectScopeID, now, e.pricingEnabled(), e.operationalQuotasEnabled())
	evalCache := newTokenLimitEvalCache(e.quota)
	for _, spec := range specs {
		if _, _, err := e.evaluateSpec(ctx, spec, evalCache); err != nil {
			return err
		}
	}
	return nil
}

// IsScopeExhaustedForAction checks whether any applicable non-zero raw-token
// limit for (projectID, billingUserID) in the active UTC day or month window
// at `now` is exhausted (respecting override_until > now) with an effective
// token_action matching `actions` (if actions is empty, any action matches).
//
// `now` is clamped to at least the evaluator's clock so closed windows are
// never evaluated or created. Re-evaluates on demand from
// usage_scope_counters_daily (≤31 rows per window) so a missed post-commit
// evaluation self-heals (D4). Returns Exhausted=false when either
// tokenomics.token_budgets or tokenomics.usage_ledger is disabled.
func (e *TokenBudgetEvaluator) IsScopeExhaustedForAction(
	ctx context.Context,
	projectID string,
	billingUserID string,
	now time.Time,
	actions ...string,
) (*BudgetExhaustionStatus, error) {
	return e.IsAgentScopeExhaustedForAction(ctx, "", projectID, billingUserID, now, actions...)
}

// IsAgentScopeExhaustedForAction checks all applicable independent budget
// scopes — including the per-agent scope (when agentID != "") and independent
// weighted team pools — for exhaustion with an action matching actions.
func (e *TokenBudgetEvaluator) IsAgentScopeExhaustedForAction(
	ctx context.Context,
	agentID string,
	projectID string,
	billingUserID string,
	now time.Time,
	actions ...string,
) (*BudgetExhaustionStatus, error) {
	if !e.enabled() || projectID == "" {
		return &BudgetExhaustionStatus{Exhausted: false}, nil
	}
	evalNow := e.now()
	if now.IsZero() || now.Before(evalNow) {
		now = evalNow
	} else {
		now = now.UTC()
	}

	actionSet := make(map[string]struct{}, len(actions))
	for _, a := range actions {
		if a != "" {
			actionSet[a] = struct{}{}
		}
	}
	matchesAction := func(act string) bool {
		if len(actionSet) == 0 {
			return true
		}
		_, ok := actionSet[act]
		return ok
	}

	var groupIDs []string
	if billingUserID != "" && e.pooledGroups != nil {
		var err error
		groupIDs, err = e.pooledGroups.ResolveForUser(ctx, billingUserID)
		if err != nil {
			return nil, fmt.Errorf("resolve pooled groups for admission check: %w", err)
		}
	}
	var weightedGroupIDs []string
	if e.operationalQuotasEnabled() && billingUserID != "" && e.weightedGroups != nil {
		var err error
		weightedGroupIDs, err = e.weightedGroups.ResolveForUser(ctx, billingUserID)
		if err != nil {
			return nil, fmt.Errorf("resolve weighted groups for admission check: %w", err)
		}
	}
	specs := applicableTokenBudgetSpecs(agentID, projectID, billingUserID, groupIDs, weightedGroupIDs, now, e.pricingEnabled(), e.operationalQuotasEnabled())

	evalCache := newTokenLimitEvalCache(e.quota)
	out := &BudgetExhaustionStatus{Exhausted: false}
	for _, spec := range specs {
		st, action, sum, err := e.evaluateSpecWithSum(ctx, spec, evalCache)
		if err != nil {
			return nil, err
		}
		if st == nil {
			continue
		}
		if !matchesAction(action) {
			continue
		}
		if st.OverrideUntil != nil && st.OverrideUntil.After(now) {
			continue
		}
		// Only blocking (action-matching), non-overridden, >0 caps count as an
		// active cap for usage.unmeasured_policy=deny (D9, D-unpriced).
		out.HasActiveCap = true
		if st.State == store.UsageBudgetStateExhausted {
			blocker := BudgetBlocker{
				LimitName:      spec.limitName,
				Unit:           spec.unit,
				ScopeKind:      spec.scopeKind,
				ScopeID:        spec.scopeID,
				ProjectScopeID: spec.projectScopeID,
				Consumed:       st.ConsumedAtEval,
				Cap:            st.CapAtEval,
				WindowStartUTC: st.WindowStartUTC,
				WindowEndUTC:   st.WindowEndUTC,
				TokenAction:    action,
				OverrideUntil:  st.OverrideUntil,
			}
			out.Blockers = append(out.Blockers, blocker)
			if !out.Exhausted {
				out.Exhausted = true
				out.LimitName = blocker.LimitName
				out.Unit = blocker.Unit
				out.ScopeKind = blocker.ScopeKind
				out.ScopeID = blocker.ScopeID
				out.ProjectScopeID = blocker.ProjectScopeID
				out.Consumed = blocker.Consumed
				out.Cap = blocker.Cap
				out.WindowStartUTC = blocker.WindowStartUTC
				out.WindowEndUTC = blocker.WindowEndUTC
				out.TokenAction = blocker.TokenAction
			}
			continue
		}
		// Deny under usage.unmeasured_policy = deny fires only on unpriced
		// metered events (cost_unpriced_events > 0). Unmetered usage
		// (pre-migration rows or events ingested before pricing was enabled)
		// surfaces partial coverage in read APIs without refusing launches.
		if !out.HasUnpricedCostBudget && spec.counterColumn == store.UsageBudgetCounterCost && sum.CostUnpricedEvents > 0 {
			out.HasUnpricedCostBudget = true
			out.UnpricedLimitName = spec.limitName
			out.UnpricedScopeKind = spec.scopeKind
			out.UnpricedScopeID = spec.scopeID
			out.UnpricedEvents = sum.CostUnpricedEvents
			out.UnpricedTokens = sum.CostUnpricedTokens
			out.UnmeteredEvents = sum.UnmeteredEvents
		}
	}

	return out, nil
}

// evaluateSpec evaluates a single (limit, scope, window) tuple and persists
// any monotonic state transition via optimistic CAS. Returns (nil, action, nil)
// when the limit is not defined or is unlimited (cap <= 0).
func (e *TokenBudgetEvaluator) evaluateSpec(
	ctx context.Context,
	spec budgetEvalSpec,
	evalCache *tokenLimitEvalCache,
) (*store.UsageBudgetState, string, error) {
	st, action, _, err := e.evaluateSpecWithSum(ctx, spec, evalCache)
	return st, action, err
}

func (e *TokenBudgetEvaluator) evaluateSpecWithSum(
	ctx context.Context,
	spec budgetEvalSpec,
	evalCache *tokenLimitEvalCache,
) (*store.UsageBudgetState, string, store.UsageBudgetCounterSum, error) {
	def, err := evalCache.lookupLimitDef(ctx, spec.limitName)
	if err != nil {
		return nil, "", store.UsageBudgetCounterSum{}, err
	}
	if def == nil {
		return nil, "", store.UsageBudgetCounterSum{}, nil
	}

	// Per the structural fresh-cap writer rule, evalCache may ONLY be used to
	// decide to skip (cached cap <= 0 -> no write). Every CAS attempt that
	// actually writes resolves the cap fresh after reading the row (for both
	// project/user/user_project and pooled group scopes).
	if evalCache != nil {
		var cachedCap int64
		var cachedAction string
		if spec.scopeKind == store.UsageScopeKindGroup {
			cachedCap, cachedAction, err = evalCache.resolveGroupForDef(
				ctx, def, spec.scopeID, spec.bindingScope, spec.bindingScopeID,
			)
		} else if spec.scopeKind == store.UsageScopeKindAgent {
			cachedCap, cachedAction, err = evalCache.resolveAgentDefaultForDef(
				ctx, def, spec.bindingScopeID,
			)
		} else {
			cachedCap, cachedAction, err = evalCache.resolveForDef(
				ctx, def, spec.bindingSubject, spec.bindingScope, spec.bindingScopeID,
			)
		}
		if err != nil {
			return nil, "", store.UsageBudgetCounterSum{}, fmt.Errorf("resolve effective token limit %q: %w", spec.limitName, err)
		}
		if cachedCap <= 0 {
			return nil, cachedAction, store.UsageBudgetCounterSum{}, nil
		}
	}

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
			return nil, "", store.UsageBudgetCounterSum{}, fmt.Errorf("get usage budget state: %w", err)
		}

		// Always resolve the effective cap FRESH (uncached) AFTER reading the
		// row on every CAS attempt that may create or update usage_budget_state
		// (applies uniformly to project, user, user_project, and group scopes).
		freshCache := newTokenLimitEvalCache(e.quota)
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
			return nil, "", store.UsageBudgetCounterSum{}, fmt.Errorf("resolve effective token limit %q: %w", spec.limitName, err)
		}
		// Cap <= 0 means unlimited for usage budget limits; no state row is created (D3).
		if capVal <= 0 {
			return nil, action, store.UsageBudgetCounterSum{}, nil
		}

		var sum store.UsageBudgetCounterSum
		var consumed int64
		if spec.counterColumn == store.UsageBudgetCounterQuotaMillis {
			qSum, qErr := e.store.SumQuotaUsageWindow(
				ctx, spec.scopeKind, spec.scopeID, quotaUsageProjectScopeID(spec), spec.windowStartUTC, spec.windowEndUTC,
			)
			if qErr != nil {
				return nil, "", store.UsageBudgetCounterSum{}, fmt.Errorf("sum quota usage window: %w", qErr)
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
				return nil, "", store.UsageBudgetCounterSum{}, fmt.Errorf("sum scope counter window: %w", err)
			}
			consumed = budgetConsumedFromSum(spec.counterColumn, sum)
		}
		computedState := computeBudgetState(consumed, capVal)

		if existing == nil {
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
					// Another concurrent evaluator inserted first; retry via CAS.
					continue
				}
				return nil, "", store.UsageBudgetCounterSum{}, fmt.Errorf("create usage budget state: %w", createErr)
			}
			// Fire threshold hook strictly after successful create (outside any tx).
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
			return created, action, sum, nil
		}

		// Monotonic within window: evaluator never moves state downward (D4).
		// While an admin override is active (override_until > evaluator clock),
		// do not re-raise state above existing.State (ok); state resumes rising
		// once override_until elapses.
		overrideActive := existing.OverrideUntil != nil && existing.OverrideUntil.After(e.now())
		var nextState string
		if overrideActive {
			nextState = existing.State
		} else {
			nextState = maxBudgetState(existing.State, computedState)
		}
		nextConsumed := consumed
		if existing.ConsumedAtEval > nextConsumed {
			nextConsumed = existing.ConsumedAtEval
		}

		if nextState == existing.State && nextConsumed == existing.ConsumedAtEval && capVal == existing.CapAtEval {
			return existing, action, sum, nil
		}

		candidate := *existing
		candidate.State = nextState
		candidate.ConsumedAtEval = nextConsumed
		candidate.CapAtEval = capVal

		swapped, swapErr := e.store.CompareAndSwapUsageBudgetState(ctx, existing.StateVersion, &candidate)
		if swapErr != nil {
			if errors.Is(swapErr, store.ErrBudgetStateConflict) {
				continue
			}
			return nil, "", store.UsageBudgetCounterSum{}, fmt.Errorf("cas usage budget state: %w", swapErr)
		}

		// Fire threshold hook strictly after successful CAS and only on an
		// upward threshold crossing (50%, 80%, 100%).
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
		return swapped, action, sum, nil
	}

	return nil, "", store.UsageBudgetCounterSum{}, fmt.Errorf("usage budget state CAS retries exhausted for %s (%s/%s)",
		spec.limitName, spec.scopeKind, spec.scopeID)
}

// TokenBudgetEvaluator returns (lazily constructing on first call) the Hub's
// raw-token budget evaluator. Uses an RLock fast path so hot-path ingest
// requests never contend on the global write lock after initialization.
func (s *Server) TokenBudgetEvaluator() *TokenBudgetEvaluator {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	eval := s.tokenBudgetEvaluator
	s.mu.RUnlock()
	if eval != nil {
		return eval
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokenBudgetEvaluator == nil && s.store != nil && s.quotaService != nil {
		if s.pooledGroupResolver == nil {
			s.pooledGroupResolver = NewPooledGroupResolver(s.store)
		}
		eval := NewTokenBudgetEvaluator(
			s.store,
			s.quotaService,
			slog.Default(),
			func() bool {
				return s.experimentEnabled(experiments.TokenomicsUsageLedger) &&
					s.experimentEnabled(experiments.TokenomicsTokenBudgets)
			},
		)
		eval.SetPricingEnabledFunc(func() bool {
			return s.experimentEnabled(experiments.TokenomicsPricing)
		})
		eval.SetOperationalQuotasEnabledFunc(s.operationalQuotasEnabled)
		eval.SetPooledGroupResolver(s.pooledGroupResolver)
		eval.SetWeightedGroupResolver(s.usageQuotaArea().WeightedGroups())
		if s.budgetBreachHandler == nil {
			var q durablequeue.Queue
			if s.durableQueue != nil {
				q = s.durableQueue
			}
			s.budgetBreachHandler = NewBudgetBreachHandler(s, q, slog.Default())
		}
		eval.SetThresholdHook(s.budgetBreachHandler.OnThresholdCrossing)
		s.tokenBudgetEvaluator = eval
	}
	return s.tokenBudgetEvaluator
}

// SetBudgetThresholdHook installs the threshold-crossing hook on the server's
// TokenBudgetEvaluator (Seam 1 for P3.2).
func (s *Server) SetBudgetThresholdHook(hook BudgetThresholdHook) {
	if eval := s.TokenBudgetEvaluator(); eval != nil {
		eval.SetThresholdHook(hook)
	}
}

// reconcileTokenBudgets idempotently seeds the raw-token LimitDefinitions when
// tokenomics.token_budgets is enabled, and the estimated USD cost
// LimitDefinitions when tokenomics.pricing is also enabled. Called at Hub
// startup and on live settings ApplySnapshot (D5, C0/C4).
func (s *Server) reconcileTokenBudgets(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	if !s.experimentEnabled(experiments.TokenomicsTokenBudgets) {
		return
	}
	seedTokenBudgetLimitDefinitions(ctx, s.store)
	if s.experimentEnabled(experiments.TokenomicsPricing) {
		seedCostBudgetLimitDefinitions(ctx, s.store)
	}
	if s.experimentEnabled(experiments.TokenomicsOperationalQuotas) {
		seedOperationalQuotaLimitDefinitions(ctx, s.store, s.experimentEnabled(experiments.TokenomicsPricing))
	}
	s.startGroupBudgetSeedDrainer(ctx)
}
