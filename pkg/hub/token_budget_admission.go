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
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/usagequota"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TokenBudgetAdmissionError is returned by checkTokenBudgetAdmission when a
// launch is refused due to an exhausted raw-token budget (429 budget_exhausted)
// or a project's usage.unmeasured_policy=deny setting (403 budget_unmeasured).
type TokenBudgetAdmissionError struct {
	HTTPStatus int
	Code       string
	Message    string
	Details    map[string]interface{}
}

func (e *TokenBudgetAdmissionError) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// tokenBudgetsEnabled reports whether both tokenomics.usage_ledger and
// tokenomics.token_budgets are enabled on this Hub.
func (s *Server) tokenBudgetsEnabled() bool {
	if s == nil {
		return false
	}
	return s.experimentEnabled(experiments.TokenomicsUsageLedger) &&
		s.experimentEnabled(experiments.TokenomicsTokenBudgets)
}

// resolveAdmissionBillingUserID resolves the billing user for admission.
// When operational quotas are enabled and agent.ID is set, it checks the
// immutable quota_agent_origins record first (preserving explicit nil for
// principal-less parents) before falling back to ResolveBillingUserID.
// Store lookup errors are returned and never silently treated as nil.
func (s *Server) resolveAdmissionBillingUserID(ctx context.Context, agent *store.Agent) (string, error) {
	if s == nil || s.store == nil || agent == nil {
		return "", nil
	}
	if s.operationalQuotasEnabled() && agent.ID != "" {
		origin, err := s.store.GetAgentQuotaOrigin(ctx, agent.ID)
		if err == nil && origin != nil {
			if origin.InheritedUserID == nil {
				return "", nil
			}
			return *origin.InheritedUserID, nil
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("resolve agent quota origin for admission: %w", err)
		}
	}
	uid, err := s.store.ResolveBillingUserID(ctx, agent.OwnerID, agent.CreatedBy, agent.Ancestry)
	if err != nil {
		return "", fmt.Errorf("resolve billing user for admission: %w", err)
	}
	if uid == nil {
		return "", nil
	}
	return *uid, nil
}

// resolveAgentHarnessCoverage resolves the agent's harness config usage.yaml
// live capability and maps it to the P2 measurement_status vocabulary
// ("unknown" when usage.yaml is absent/unparsable, distinct from explicit
// "unmeasured" / source: none). Store/infrastructure lookup errors are returned
// so admission callers can surface a 5xx instead of a misleading 403 policy refusal.
func (s *Server) resolveAgentHarnessCoverage(ctx context.Context, agent *store.Agent) (harnessConfig, coverageStatus string, capKind usageCapabilityKind, err error) {
	if agent == nil {
		return "", "unknown", usageCapUnknown, nil
	}
	harnessConfig = strings.TrimSpace(agent.HarnessConfig)
	if harnessConfig == "" && agent.AppliedConfig != nil {
		harnessConfig = strings.TrimSpace(agent.AppliedConfig.HarnessConfig)
	}
	memo := newUsageCapabilityMemo(ctx, s)
	usageCap, err := memo.resolveWithErr(agent.ProjectID, harnessConfig)
	if err != nil {
		return harnessConfig, "unknown", usageCapUnknown, fmt.Errorf("resolve harness usage capability %q: %w", harnessConfig, err)
	}
	capKind = classifyUsageLiveCapability(usageCap)
	switch capKind {
	case usageCapFull:
		coverageStatus = MeasurementStatusMeasured
	case usageCapPartial:
		coverageStatus = MeasurementStatusPartial
	case usageCapCallsOnly:
		coverageStatus = MeasurementStatusCallsOnly
	case usageCapUnmeasured:
		coverageStatus = MeasurementStatusUnmeasured
	default:
		coverageStatus = "unknown"
	}
	return harnessConfig, coverageStatus, capKind, nil
}

// checkTokenBudgetAdmission enforces raw-token budget admission and
// usage.unmeasured_policy for any launch entry point (create, start, resume,
// restart, wake, scheduled/trigger launch, reincarnate).
//
// No-op when either tokenomics.token_budgets or tokenomics.usage_ledger is off.
// Shell execution containers (isShellAgent) consume no LLM tokens and are
// exempt from both budget_exhausted and budget_unmeasured (D8).
// Never blocks stop, suspend, delete, or message delivery to running agents.
func (s *Server) checkTokenBudgetAdmission(ctx context.Context, agent *store.Agent, project *store.Project) error {
	return s.checkTokenBudgetAdmissionOpts(ctx, agent, project, true)
}

// checkTokenBudgetExhaustionOnly checks only raw-token budget exhaustion
// (skipping the harness-dependent usage.unmeasured_policy check). Used by the
// env-gather Branch-3 pre-teardown gate so a recreate that switches from an
// unmeasured harness to a measured one is not prematurely refused against the
// old provisioning row's harness config; the subsequent create path runs the
// full admission check against the new request's resolved config.
func (s *Server) checkTokenBudgetExhaustionOnly(ctx context.Context, agent *store.Agent, project *store.Project) error {
	return s.checkTokenBudgetAdmissionOpts(ctx, agent, project, false)
}

func (s *Server) checkTokenBudgetAdmissionOpts(ctx context.Context, agent *store.Agent, project *store.Project, checkUnmeasured bool) error {
	if !s.tokenBudgetsEnabled() || agent == nil || agent.ProjectID == "" {
		return nil
	}
	if isShellAgent(agent) {
		return nil
	}
	eval := s.TokenBudgetEvaluator()
	if eval == nil {
		return nil
	}

	billingUserID, err := s.resolveAdmissionBillingUserID(ctx, agent)
	if err != nil {
		return err
	}

	// Pass zero time.Time{} so IsAgentScopeExhaustedForAction uses the evaluator's clock.
	status, err := eval.IsAgentScopeExhaustedForAction(
		ctx,
		agent.ID,
		agent.ProjectID,
		billingUserID,
		time.Time{},
		store.TokenActionPauseNew,
		store.TokenActionSuspendAndPause,
		store.TokenActionStopAndPause,
	)
	if err != nil {
		return err
	}
	if status == nil {
		return nil
	}

	// Check project usage.unmeasured_policy=deny only when not already
	// exhausted and an active blocking (pause_new/suspend_and_pause),
	// non-overridden, >0 token cap applies (D9).
	// A stale meter alone never blocks admission.
	needUnmeasuredCheck := checkUnmeasured && !status.Exhausted && status.HasActiveCap
	if needUnmeasuredCheck {
		if project == nil && s.store != nil {
			if p, perr := s.store.GetProject(ctx, agent.ProjectID); perr == nil {
				project = p
			}
		}
		needUnmeasuredCheck = project != nil && project.Annotations[projectSettingUsageUnmeasuredPolicy] == UsageUnmeasuredPolicyDeny
	}
	if !status.Exhausted && !needUnmeasuredCheck {
		return nil
	}

	harnessConfig, coverageStatus, capKind, covErr := s.resolveAgentHarnessCoverage(ctx, agent)
	if status.Exhausted {
		blockers := status.Blockers
		if len(blockers) == 0 {
			blockers = []BudgetBlocker{{
				LimitName:      status.LimitName,
				Unit:           status.Unit,
				ScopeKind:      status.ScopeKind,
				ScopeID:        status.ScopeID,
				ProjectScopeID: status.ProjectScopeID,
				Consumed:       status.Consumed,
				Cap:            status.Cap,
				WindowStartUTC: status.WindowStartUTC,
				WindowEndUTC:   status.WindowEndUTC,
				TokenAction:    status.TokenAction,
			}}
		}
		visibleBlockers, hiddenCount := filterVisibleBudgetBlockers(ctx, s, agent, blockers)
		formattedBlockers := make([]map[string]interface{}, 0, len(visibleBlockers))
		for _, b := range visibleBlockers {
			bUnit := b.Unit
			if bUnit == "" {
				bUnit = store.LimitUnitTokens
			}
			entry := map[string]interface{}{
				"limit":          b.LimitName,
				"action":         b.TokenAction,
				"unit":           bUnit,
				"scopeKind":      b.ScopeKind,
				"scopeId":        b.ScopeID,
				"consumed":       b.Consumed,
				"consumed_exact": strconv.FormatInt(b.Consumed, 10),
				"max":            b.Cap,
				"cap_exact":      strconv.FormatInt(b.Cap, 10),
				"windowEnd":      b.WindowEndUTC.UTC().Format(time.RFC3339),
			}
			if b.ProjectScopeID != "" {
				entry["projectScopeId"] = b.ProjectScopeID
			}
			if b.OverrideUntil != nil {
				entry["overrideUntil"] = b.OverrideUntil.UTC().Format(time.RFC3339)
			}
			formattedBlockers = append(formattedBlockers, entry)
		}

		// Choose primary fields from the first visible blocker so hidden rules
		// never leak through top-level details. When all blockers are hidden
		// from the caller, report a generic restriction without leaking names
		// or IDs.
		var msg string
		details := map[string]interface{}{
			"coverageStatus":     coverageStatus,
			"blockers":           formattedBlockers,
			"hasHiddenBlockers":  hiddenCount > 0,
			"hiddenBlockerCount": hiddenCount,
		}
		if len(visibleBlockers) > 0 {
			primary := visibleBlockers[0]
			unit := primary.Unit
			if unit == "" {
				unit = store.LimitUnitTokens
			}
			switch unit {
			case store.LimitUnitUSDMicros:
				msg = fmt.Sprintf("the estimated cost budget has been exhausted (%s: %s of %s est. used)",
					primary.LimitName, pricing.FormatUSDMicros(primary.Consumed), pricing.FormatUSDMicros(primary.Cap))
			case store.LimitUnitQuotaMillis:
				msg = fmt.Sprintf("the operational quota has been exhausted (%s: %s of %s units used)",
					primary.LimitName, usagequota.FormatQuotaUnitsHuman(primary.Consumed), usagequota.FormatQuotaUnitsHuman(primary.Cap))
			default:
				msg = fmt.Sprintf("the token budget has been exhausted (%s: %d of %d tokens used)",
					primary.LimitName, primary.Consumed, primary.Cap)
			}
			details["limit"] = primary.LimitName
			details["unit"] = unit
			details["scopeKind"] = primary.ScopeKind
			details["scopeId"] = primary.ScopeID
			details["consumed"] = primary.Consumed
			details["consumed_exact"] = strconv.FormatInt(primary.Consumed, 10)
			details["max"] = primary.Cap
			details["cap_exact"] = strconv.FormatInt(primary.Cap, 10)
			details["windowEnd"] = primary.WindowEndUTC.UTC().Format(time.RFC3339)
		} else {
			msg = "an applicable quota or budget restriction has been exhausted"
			details["limit"] = "hidden"
			details["unit"] = ""
			details["scopeKind"] = "hidden"
			details["scopeId"] = ""
			details["consumed"] = int64(0)
			details["max"] = int64(0)
			details["windowEnd"] = ""
		}

		// coverageStatus is informational on 429 budget_exhausted; keep "unknown"
		// rather than masking a real budget exhaustion refusal with a lookup error.
		return &TokenBudgetAdmissionError{
			HTTPStatus: http.StatusTooManyRequests,
			Code:       api.LaunchCodeBudgetExhausted,
			Message:    msg,
			Details:    details,
		}
	}
	if covErr != nil {
		return covErr
	}
	if capKind == usageCapUnmeasured || capKind == usageCapUnknown || capKind == usageCapCallsOnly {
		return &TokenBudgetAdmissionError{
			HTTPStatus: http.StatusForbidden,
			Code:       api.LaunchCodeBudgetUnmeasured,
			Message:    "the harness is not measured for token usage under this project's policy",
			Details: map[string]interface{}{
				"policy":         UsageUnmeasuredPolicyDeny,
				"harnessConfig":  harnessConfig,
				"coverageStatus": coverageStatus,
			},
		}
	}
	// D-unpriced (Tokenomics P9.2b, contract C4): when project
	// usage.unmeasured_policy=deny, refuse new launches in scope of an active
	// blocking USD cost budget whose current window has unpriced metered events
	// (cost_unpriced_events > 0), reusing the existing budget_unmeasured typed
	// failure semantics. Unmetered rows alone do not trigger deny.
	if status.HasUnpricedCostBudget {
		return &TokenBudgetAdmissionError{
			HTTPStatus: http.StatusForbidden,
			Code:       api.LaunchCodeBudgetUnmeasured,
			Message: fmt.Sprintf("launch denied under project's unmeasured policy: estimated cost budget %s has unpriced usage in the current window",
				status.UnpricedLimitName),
			Details: map[string]interface{}{
				"policy":          UsageUnmeasuredPolicyDeny,
				"harnessConfig":   harnessConfig,
				"coverageStatus":  MeasurementStatusPartial,
				"limit":           status.UnpricedLimitName,
				"unit":            store.LimitUnitUSDMicros,
				"scopeKind":       status.UnpricedScopeKind,
				"scopeId":         status.UnpricedScopeID,
				"unpricedEvents":  status.UnpricedEvents,
				"unpricedTokens":  status.UnpricedTokens,
				"unmeteredEvents": status.UnmeteredEvents,
			},
		}
	}

	return nil
}

// filterVisibleBudgetBlockers partitions exhausted budget blockers into those
// the calling identity is authorized to inspect and a count of hidden blockers.
// Hidden blockers are never named or identified in refusal details.
func filterVisibleBudgetBlockers(
	ctx context.Context,
	s *Server,
	agent *store.Agent,
	blockers []BudgetBlocker,
) (visible []BudgetBlocker, hiddenCount int) {
	if len(blockers) == 0 {
		return nil, 0
	}
	identity := GetIdentityFromContext(ctx)
	if identity == nil || s == nil || s.authzService == nil {
		// Non-HTTP internal/system path (e.g. background scheduler or direct
		// admission unit test without request identity): preserve full details.
		return blockers, 0
	}

	switch ident := identity.(type) {
	case AgentIdentity:
		for _, b := range blockers {
			switch b.ScopeKind {
			case store.UsageScopeKindAgent:
				if ident.ID() == b.ScopeID {
					visible = append(visible, b)
				} else {
					hiddenCount++
				}
			case store.UsageScopeKindProject:
				if ident.ProjectID() == b.ScopeID {
					visible = append(visible, b)
				} else {
					hiddenCount++
				}
			default:
				// Agents never see user-level or team-pool quota identities.
				hiddenCount++
			}
		}
		return visible, hiddenCount

	case UserIdentity:
		boundaryProjectID := ""
		if scoped, ok := identity.(*ScopedUserIdentity); ok && scoped != nil {
			b := scoped.Boundary()
			if b.Kind == BoundaryKindProject {
				boundaryProjectID = b.ProjectID
			}
		}

		// Lazily cached checks per refusal.
		var (
			checkedMetrics bool
			hasMetricsRead bool
			checkedQuota   bool
			hasQuotaRead   bool
			checkedEffGrp  bool
			effGroupSet    map[string]struct{}
			projectRead    = make(map[string]bool)
			projectManage  = make(map[string]bool)
		)
		canMetricsRead := func() bool {
			if !checkedMetrics {
				checkedMetrics = true
				dec := s.authzService.Decide(ctx, AuthzRequest{
					Principal:  principalContextForIdentity(ident),
					Credential: credentialContextForIdentity(ident),
					Resource:   Resource{Type: "hub", ID: "hub"},
					Action:     ActionRead,
					Permission: "hub.metrics.read",
				})
				hasMetricsRead = dec.Allowed
			}
			return hasMetricsRead
		}
		canQuotaRead := func() bool {
			if !checkedQuota {
				checkedQuota = true
				dec := s.authzService.Decide(ctx, AuthzRequest{
					Principal:  principalContextForIdentity(ident),
					Credential: credentialContextForIdentity(ident),
					Resource:   hubScopedResource("quota", "hub"),
					Action:     ActionRead,
					Permission: "quota.read",
				})
				hasQuotaRead = dec.Allowed
			}
			return hasQuotaRead
		}
		canReadProject := func(pid string) bool {
			if pid == "" {
				return false
			}
			if boundaryProjectID != "" && boundaryProjectID != pid {
				return false
			}
			if v, ok := projectRead[pid]; ok {
				return v
			}
			proj, err := s.store.GetProject(ctx, pid)
			if err != nil || proj == nil {
				projectRead[pid] = false
				return false
			}
			dec := s.authzService.CheckAccess(ctx, ident, Resource{
				Type:    "project",
				ID:      proj.ID,
				OwnerID: proj.OwnerID,
			}, ActionRead)
			projectRead[pid] = dec.Allowed
			return dec.Allowed
		}
		canManageProject := func(pid string) bool {
			if pid == "" {
				return false
			}
			if boundaryProjectID != "" && boundaryProjectID != pid {
				return false
			}
			if v, ok := projectManage[pid]; ok {
				return v
			}
			proj, err := s.store.GetProject(ctx, pid)
			if err != nil || proj == nil {
				projectManage[pid] = false
				return false
			}
			dec := s.authzService.Decide(ctx, AuthzRequest{
				Principal:  principalContextForIdentity(ident),
				Credential: credentialContextForIdentity(ident),
				Resource:   projectResource(proj),
				Action:     ActionManage,
				Permission: "project.manage",
			})
			projectManage[pid] = dec.Allowed
			return dec.Allowed
		}
		isEffectiveMember := func(gid string) bool {
			if !checkedEffGrp {
				checkedEffGrp = true
				effGroupSet = make(map[string]struct{})
				if scoped, ok := identity.(*ScopedUserIdentity); ok {
					if scoped == nil || !scoped.Ceiling().Allows("quota.read") {
						return false
					}
					b := scoped.Boundary()
					if !b.Valid() || !permissionEligibleForBoundary("quota.read", b.Kind) {
						return false
					}
				}
				live, liveErr := s.authzService.TestAdminPrincipalLive(ctx, ident.ID())
				if liveErr != nil || !live {
					return false
				}
				if s.store != nil {
					if ids, err := s.store.GetEffectiveGroups(ctx, ident.ID()); err == nil {
						for _, id := range ids {
							effGroupSet[id] = struct{}{}
						}
					}
				}
			}
			_, ok := effGroupSet[gid]
			return ok
		}

		for _, b := range blockers {
			var allowed bool
			switch b.ScopeKind {
			case store.UsageScopeKindAgent:
				pid := b.ProjectScopeID
				if pid == "" && agent != nil {
					pid = agent.ProjectID
				}
				allowed = canReadProject(pid)
			case store.UsageScopeKindProject:
				allowed = canReadProject(b.ScopeID)
			case store.UsageScopeKindUser:
				if ident.ID() == b.ScopeID && boundaryProjectID == "" {
					allowed = true
				} else {
					allowed = canMetricsRead()
				}
			case store.UsageScopeKindUserProject:
				if ident.ID() == b.ScopeID && (boundaryProjectID == "" || boundaryProjectID == b.ProjectScopeID) {
					allowed = true
				} else {
					allowed = canMetricsRead() || canManageProject(b.ProjectScopeID)
				}
			case store.UsageScopeKindGroup:
				if canQuotaRead() {
					allowed = true
				} else if isEffectiveMember(b.ScopeID) && (boundaryProjectID == "" || boundaryProjectID == b.ProjectScopeID) {
					allowed = true
				} else if s.store != nil {
					if grp, err := s.store.GetGroup(ctx, b.ScopeID); err == nil && grp != nil {
						allowed = s.authzService.CheckAccess(ctx, identity, groupResource(grp), ActionUpdate).Allowed
					}
				}
			}
			if allowed {
				visible = append(visible, b)
			} else {
				hiddenCount++
			}
		}
		return visible, hiddenCount

	default:
		return nil, len(blockers)
	}
}

// writeTokenBudgetAdmissionError writes a TokenBudgetAdmissionError as an HTTP
// JSON error response and reports whether err was handled.
func writeTokenBudgetAdmissionError(w http.ResponseWriter, err error) bool {
	var budgetErr *TokenBudgetAdmissionError
	if !errors.As(err, &budgetErr) {
		return false
	}
	writeError(w, budgetErr.HTTPStatus, budgetErr.Code, budgetErr.Message, budgetErr.Details)
	return true
}

// tokenBudgetAdmissionDMError maps a TokenBudgetAdmissionError to an
// *AgentDMError for DM wake / auto-wake paths, or returns nil.
func tokenBudgetAdmissionDMError(err error) *AgentDMError {
	var budgetErr *TokenBudgetAdmissionError
	if !errors.As(err, &budgetErr) {
		return nil
	}
	return &AgentDMError{
		Code:       budgetErr.Code,
		Message:    budgetErr.Message,
		HTTPStatus: budgetErr.HTTPStatus,
		Details:    budgetErr.Details,
	}
}
