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
		unit := status.Unit
		if unit == "" {
			unit = store.LimitUnitTokens
		}
		var msg string
		switch unit {
		case store.LimitUnitUSDMicros:
			msg = fmt.Sprintf("the estimated cost budget has been exhausted (%s: %s of %s est. used)",
				status.LimitName, pricing.FormatUSDMicros(status.Consumed), pricing.FormatUSDMicros(status.Cap))
		case store.LimitUnitQuotaMillis:
			msg = fmt.Sprintf("the operational quota has been exhausted (%s: %s of %s units used)",
				status.LimitName, usagequota.FormatQuotaUnitsHuman(status.Consumed), usagequota.FormatQuotaUnitsHuman(status.Cap))
		default:
			msg = fmt.Sprintf("the token budget has been exhausted (%s: %d of %d tokens used)",
				status.LimitName, status.Consumed, status.Cap)
		}
		// coverageStatus is informational on 429 budget_exhausted; keep "unknown"
		// rather than masking a real budget exhaustion refusal with a lookup error.
		return &TokenBudgetAdmissionError{
			HTTPStatus: http.StatusTooManyRequests,
			Code:       api.LaunchCodeBudgetExhausted,
			Message:    msg,
			Details: map[string]interface{}{
				"limit":          status.LimitName,
				"unit":           unit,
				"scopeKind":      status.ScopeKind,
				"scopeId":        status.ScopeID,
				"consumed":       status.Consumed,
				"max":            status.Cap,
				"windowEnd":      status.WindowEndUTC.UTC().Format(time.RFC3339),
				"coverageStatus": coverageStatus,
			},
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
