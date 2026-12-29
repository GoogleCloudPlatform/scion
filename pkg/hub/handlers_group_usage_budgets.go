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
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/usagequota"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// GroupBudgetMemberView describes one user's attributed spend inside a pooled
// group budget window. Only returned to hub admins and group owners/admins;
// omitted for regular group members (Tokenomics P3.3, P9.2b).
type GroupBudgetMemberView struct {
	UserID             string `json:"user_id"`
	Email              string `json:"email,omitempty"`
	DisplayName        string `json:"display_name,omitempty"`
	TokensSummable     int64  `json:"tokens_summable"`
	Calls              int64  `json:"calls"`
	Events             int64  `json:"events"`
	CostUSDMicros      *int64 `json:"cost_usd_micros,omitempty"`
	CostUnpricedEvents int64  `json:"cost_unpriced_events,omitempty"`
	UnmeteredEvents    int64  `json:"unmetered_events,omitempty"`
}

// GroupBudgetItem describes one active pooled-group usage budget window
// (system-wide or project-scoped, day or month, tokens or usd_micros),
// matching A2's budget item JSON shape plus group-specific non_additive and
// optional members fields.
type GroupBudgetItem struct {
	ID                   string                         `json:"id,omitempty"`
	LimitDefinitionID    string                         `json:"limit_definition_id"`
	LimitName            string                         `json:"limit_name"`
	Unit                 string                         `json:"unit"`
	ScopeKind            string                         `json:"scope_kind"`
	ScopeID              string                         `json:"scope_id"`
	ProjectScopeID       string                         `json:"project_scope_id,omitempty"`
	WindowStartUTC       time.Time                      `json:"window_start_utc"`
	WindowEndUTC         time.Time                      `json:"window_end_utc"`
	Cap                  *int64                         `json:"cap"`
	CapExact             *string                        `json:"cap_exact,omitempty"`
	TokenAction          string                         `json:"token_action"`
	Consumed             int64                          `json:"consumed"`
	ConsumedExact        *string                        `json:"consumed_exact,omitempty"`
	LastReceiptAt        *time.Time                     `json:"last_receipt_at,omitempty"`
	Coverage             string                         `json:"coverage,omitempty"`
	UnpricedEvents       int64                          `json:"unpriced_events,omitempty"`
	UnpricedTokens       int64                          `json:"unpriced_tokens,omitempty"`
	UnmeteredEvents      int64                          `json:"unmetered_events,omitempty"`
	UnmeteredCalls       int64                          `json:"unmetered_calls,omitempty"`
	Saturated            bool                           `json:"saturated,omitempty"`
	ObservationStartedAt *time.Time                     `json:"observation_started_at,omitempty"`
	CollectionComplete   *bool                          `json:"collection_complete,omitempty"`
	HadGap               bool                           `json:"had_gap,omitempty"`
	CanBlock             *bool                          `json:"can_block,omitempty"`
	Contributions        []usagequota.QuotaContribution `json:"contributions,omitempty"`
	State                string                         `json:"state"`
	ThresholdsNotified   int64                          `json:"thresholds_notified"`
	OverrideUntil        *time.Time                     `json:"override_until"`
	StateVersion         int64                          `json:"state_version"`
	AsOf                 time.Time                      `json:"as_of"`
	NonAdditive          bool                           `json:"non_additive"`
	Members              []GroupBudgetMemberView        `json:"members,omitempty"`
}

// GroupUsageBudgetsResponse is returned by GET /api/v1/groups/{id}/usage/budgets.
type GroupUsageBudgetsResponse struct {
	Scope       UsageScopeRef     `json:"scope"`
	GroupName   string            `json:"group_name,omitempty"`
	NonAdditive bool              `json:"non_additive"`
	AsOf        time.Time         `json:"as_of"`
	Budgets     []GroupBudgetItem `json:"budgets"`
}

// handleGroupUsageBudgets serves GET /api/v1/groups/{id}/usage/budgets.
//
// Experiment gate: requires both tokenomics.usage_ledger and
// tokenomics.token_budgets (returns 404 when either is disabled).
//
// Authorization (Tokenomics P3.3):
//   - Hub admins (quota.read or group.update on the group) and group
//     owners/admins receive pool totals PLUS per-member breakdown.
//   - Regular effective group members receive pool totals ONLY (members omitted).
//   - Non-members without admin permission receive 403 Forbidden (or 404 when
//     the group is not visible).
func (s *Server) handleGroupUsageBudgets(w http.ResponseWriter, r *http.Request, groupIDOrSlug string) {
	if !s.experimentEnabled(experiments.TokenomicsUsageLedger) ||
		!s.experimentEnabled(experiments.TokenomicsTokenBudgets) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	user := GetUserIdentityFromContext(ctx)
	if identity == nil || user == nil {
		Forbidden(w)
		return
	}

	group, err := s.resolveVisibleGroupByIDOrSlug(ctx, identity, groupIDOrSlug)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	includeBreakdown, allowed, err := s.authorizeGroupUsageBudgets(ctx, identity, user, group)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if !allowed {
		Forbidden(w)
		return
	}

	explainLimit, explainProjectID, errMsg := parseExplainSelectors(r)
	if errMsg != "" {
		BadRequest(w, errMsg)
		return
	}

	projectFilter := strings.TrimSpace(r.URL.Query().Get("project_id"))

	now := time.Now().UTC()
	if eval := s.TokenBudgetEvaluator(); eval != nil {
		now = eval.now()
	}

	// Collect active pooled bindings for this group across day, week, and month
	// limits from the single spec table (tokens, usd_micros when pricing is on,
	// and weighted llm_units when operational_quotas is on).
	includeCost := s.experimentEnabled(experiments.TokenomicsPricing)
	includeOperationalQuotas := s.operationalQuotasEnabled()
	groupLimitSpecs := store.UsageBudgetLimitSpecsByScopeFiltered(store.UsageScopeKindGroup, includeCost, includeOperationalQuotas)

	defsByID := make(map[string]struct {
		def  *store.LimitDefinition
		spec store.UsageBudgetLimitSpec
	}, len(groupLimitSpecs))
	for _, ls := range groupLimitSpecs {
		def, err := s.store.GetLimitDefinitionByName(ctx, ls.Name)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			writeErrorFromErr(w, err, "")
			return
		}
		if def != nil {
			defsByID[def.ID] = struct {
				def  *store.LimitDefinition
				spec store.UsageBudgetLimitSpec
			}{def: def, spec: ls}
		}
	}

	bindings, err := s.store.ListEntitlementBindingsForSubject(ctx, store.EntitlementSubjectGroup, group.ID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Group bindings by (limitDefID, projectScopeID), including explicit
	// unlimited (value == 0) bindings so they are emitted with cap: null (O4).
	type poolKey struct {
		limitDefID     string
		projectScopeID string
	}
	seenPools := make(map[poolKey]struct{})
	poolOrder := make([]poolKey, 0)
	for _, b := range bindings {
		if b == nil {
			continue
		}
		if _, ok := defsByID[b.LimitDefinitionID]; !ok {
			continue
		}
		projScope := ""
		if b.ScopeType == store.QuotaScopeProject {
			projScope = b.ScopeID
		}
		if projectFilter != "" && projScope != projectFilter {
			continue
		}
		pk := poolKey{limitDefID: b.LimitDefinitionID, projectScopeID: projScope}
		if _, dup := seenPools[pk]; !dup {
			seenPools[pk] = struct{}{}
			poolOrder = append(poolOrder, pk)
		}
	}

	sort.Slice(poolOrder, func(i, j int) bool {
		di := defsByID[poolOrder[i].limitDefID]
		dj := defsByID[poolOrder[j].limitDefID]
		if di.def.Name != dj.def.Name {
			return di.def.Name < dj.def.Name
		}
		return poolOrder[i].projectScopeID < poolOrder[j].projectScopeID
	})

	userCache := make(map[string]*store.User)
	lookupUser := func(uid string) *store.User {
		if uid == "" {
			return nil
		}
		if u, ok := userCache[uid]; ok {
			return u
		}
		u, err := s.store.GetUser(ctx, uid)
		if err != nil {
			userCache[uid] = nil
			return nil
		}
		userCache[uid] = u
		return u
	}

	items := make([]GroupBudgetItem, 0, len(poolOrder))
	evalCache := newTokenLimitEvalCache(s.quotaService)

	// Batch-load weighted quota window sums and pool observations for all
	// weighted pools of this group in O(1) store queries.
	var quotaKeys []store.QuotaUsageWindowKey
	seenQuotaKeys := make(map[store.QuotaUsageWindowKey]struct{})
	hasWeightedPool := false
	for _, pk := range poolOrder {
		info := defsByID[pk.limitDefID]
		if info.spec.CounterColumn != store.UsageBudgetCounterQuotaMillis {
			continue
		}
		hasWeightedPool = true
		winStart, winEnd, ok := store.ResolveUsageBudgetWindow(info.spec.WindowKind, now)
		if !ok {
			continue
		}
		qk := store.QuotaUsageWindowKey{
			ScopeKind:      store.UsageScopeKindGroup,
			ScopeID:        group.ID,
			ProjectScopeID: pk.projectScopeID,
			StartUTC:       winStart,
			EndUTC:         winEnd,
		}
		if _, dup := seenQuotaKeys[qk]; !dup {
			seenQuotaKeys[qk] = struct{}{}
			quotaKeys = append(quotaKeys, qk)
		}
	}
	var batchQuotaSums map[store.QuotaUsageWindowKey]*store.QuotaUsageWindowSum
	if len(quotaKeys) > 0 {
		var qErr error
		batchQuotaSums, qErr = s.store.SumQuotaUsageWindowBatch(ctx, quotaKeys)
		if qErr != nil {
			writeErrorFromErr(w, qErr, "")
			return
		}
	}
	type groupObsKey struct {
		projectScopeID string
		windowKind     string
	}
	obsByKey := make(map[groupObsKey]*store.QuotaPoolObservation)
	if hasWeightedPool {
		obsList, oErr := s.store.ListQuotaPoolObservations(ctx, []string{group.ID})
		if oErr != nil {
			writeErrorFromErr(w, oErr, "")
			return
		}
		for _, obs := range obsList {
			if obs == nil {
				continue
			}
			obsByKey[groupObsKey{
				projectScopeID: obs.ProjectScopeID,
				windowKind:     obs.WindowKind,
			}] = obs
		}
	}

	for _, pk := range poolOrder {
		info := defsByID[pk.limitDefID]
		scopeType := store.QuotaScopeSystem
		if pk.projectScopeID != "" {
			scopeType = store.QuotaScopeProject
		}
		capVal, action, err := evalCache.resolveGroupForDef(ctx, info.def, group.ID, scopeType, pk.projectScopeID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}

		winStart, winEnd, ok := store.ResolveUsageBudgetWindow(info.spec.WindowKind, now)
		if !ok {
			continue
		}

		stRow, stErr := s.store.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
			LimitDefinitionID: info.def.ID,
			ScopeKind:         store.UsageScopeKindGroup,
			ScopeID:           group.ID,
			ProjectScopeID:    pk.projectScopeID,
			WindowStartUTC:    winStart,
		})
		if stErr != nil && !errors.Is(stErr, store.ErrNotFound) {
			writeErrorFromErr(w, stErr, "")
			return
		}

		var capPtr *int64
		if capVal > 0 {
			capCopy := capVal
			capPtr = &capCopy
		}
		var overrideUntil *time.Time
		if stRow != nil {
			overrideUntil = stRow.OverrideUntil
		}

		var (
			consumed       int64
			consumedExact  *string
			capExact       *string
			lastReceiptAt  *time.Time
			coverage       string
			unpricedEv     int64
			unpricedTok    int64
			unmeteredEv    int64
			unmeteredCalls int64
			saturated      bool
			obsStartedAt   *time.Time
			collComplete   *bool
			hadGap         bool
			canBlock       *bool
			contributions  []usagequota.QuotaContribution
		)
		if info.spec.CounterColumn == store.UsageBudgetCounterQuotaMillis {
			qk := store.QuotaUsageWindowKey{
				ScopeKind:      store.UsageScopeKindGroup,
				ScopeID:        group.ID,
				ProjectScopeID: pk.projectScopeID,
				StartUTC:       winStart,
				EndUTC:         winEnd,
			}
			qSum := batchQuotaSums[qk]
			if qSum != nil {
				consumed = qSum.TotalWeightedMillis
				lastReceiptAt = qSum.LastReceiptAt
				unmeteredCalls = qSum.UnmeteredCalls
				saturated = qSum.Saturated
			}
			ce := strconv.FormatInt(consumed, 10)
			consumedExact = &ce
			if capVal > 0 {
				cape := strconv.FormatInt(capVal, 10)
				capExact = &cape
			}
			coverage = usagequota.WeightedCoverage(qSum)
			cb := usagequota.RuleCanBlock(capPtr, action, overrideUntil, now)
			canBlock = &cb

			obs := obsByKey[groupObsKey{
				projectScopeID: pk.projectScopeID,
				windowKind:     string(info.spec.WindowKind),
			}]
			stAt, cc, hg := usagequota.EvaluatePoolObservation(obs, winStart)
			obsStartedAt = stAt
			collComplete = &cc
			hadGap = hg

			if explainLimit != "" && info.def.Name == explainLimit && pk.projectScopeID == explainProjectID {
				contributions = usagequota.BuildContributions(qSum)
			}
		} else {
			sum, err := s.store.SumUsageGroupRollupWindow(ctx, group.ID, pk.projectScopeID, winStart, winEnd)
			if err != nil {
				writeErrorFromErr(w, err, "")
				return
			}
			consumed = budgetConsumedFromSum(info.spec.CounterColumn, sum)
			coverage, unpricedEv, unpricedTok, unmeteredEv, saturated = applyBudgetCostCoverage(info.spec.Unit, sum)
		}

		stateStr := store.UsageBudgetStateOK
		if capVal > 0 {
			stateStr = computeBudgetState(consumed, capVal)
		}
		item := GroupBudgetItem{
			LimitDefinitionID:    info.def.ID,
			LimitName:            info.def.Name,
			Unit:                 info.spec.Unit,
			ScopeKind:            store.UsageScopeKindGroup,
			ScopeID:              group.ID,
			ProjectScopeID:       pk.projectScopeID,
			WindowStartUTC:       winStart,
			WindowEndUTC:         winEnd,
			Cap:                  capPtr,
			CapExact:             capExact,
			TokenAction:          action,
			Consumed:             consumed,
			ConsumedExact:        consumedExact,
			LastReceiptAt:        lastReceiptAt,
			Coverage:             coverage,
			UnpricedEvents:       unpricedEv,
			UnpricedTokens:       unpricedTok,
			UnmeteredEvents:      unmeteredEv,
			UnmeteredCalls:       unmeteredCalls,
			Saturated:            saturated,
			ObservationStartedAt: obsStartedAt,
			CollectionComplete:   collComplete,
			HadGap:               hadGap,
			CanBlock:             canBlock,
			Contributions:        contributions,
			State:                stateStr,
			AsOf:                 now,
			NonAdditive:          true,
		}
		if stRow != nil {
			item.ID = stRow.ID
			// O2: match A2 semantics — while an override is active, report the
			// stored state rather than overwriting it with computed exhausted.
			if stRow.OverrideUntil != nil && stRow.OverrideUntil.After(now) {
				item.State = stRow.State
			} else {
				item.State = maxBudgetState(stRow.State, stateStr)
			}
			item.ThresholdsNotified = stRow.ThresholdsNotified
			item.OverrideUntil = stRow.OverrideUntil
			item.StateVersion = stRow.StateVersion
		}

		if includeBreakdown && info.spec.CounterColumn != store.UsageBudgetCounterQuotaMillis {
			episodes, epErr := s.store.ListUsageGroupSeedEpisodesOverlapping(ctx, group.ID, winStart, winEnd)
			if epErr != nil {
				writeErrorFromErr(w, epErr, "")
				return
			}
			rawMembers, err := s.store.QueryGroupMemberUsageBreakdown(
				ctx, group.ID, pk.projectScopeID, episodes, winStart, winEnd,
			)
			if err != nil {
				writeErrorFromErr(w, err, "")
				return
			}
			members := make([]GroupBudgetMemberView, 0, len(rawMembers))
			for _, rm := range rawMembers {
				mv := GroupBudgetMemberView{
					UserID:         rm.UserID,
					TokensSummable: rm.TokensSummable,
					Calls:          rm.Calls,
					Events:         rm.Events,
				}
				if info.spec.Unit == store.LimitUnitUSDMicros {
					micros := pricing.NanosToMicros(rm.CostUSDNanos)
					mv.CostUSDMicros = &micros
					mv.CostUnpricedEvents = rm.CostUnpricedEvents
					mv.UnmeteredEvents = rm.UnmeteredEvents
				}
				if u := lookupUser(rm.UserID); u != nil {
					mv.Email = u.Email
					mv.DisplayName = u.DisplayName
				}
				members = append(members, mv)
			}
			item.Members = members
		}

		items = append(items, item)
	}

	writeJSON(w, http.StatusOK, GroupUsageBudgetsResponse{
		Scope: UsageScopeRef{
			Kind: store.UsageScopeKindGroup,
			ID:   group.ID,
		},
		GroupName:   group.Name,
		NonAdditive: true,
		AsOf:        now,
		Budgets:     items,
	})
}

// authorizeGroupUsageBudgets returns (includeBreakdown, allowed, err):
//   - Hub admins (quota.read on system) or callers with ActionUpdate on the
//     group, or direct group owners/admins: (true, true, nil)
//   - Effective group members (direct or via nested child group): (false, true, nil)
//   - Everyone else: (false, false, nil)
func (s *Server) authorizeGroupUsageBudgets(
	ctx context.Context,
	identity Identity,
	user UserIdentity,
	group *store.Group,
) (includeBreakdown bool, allowed bool, err error) {
	// 1. Hub admins with quota.read on system scope get full breakdown.
	quotaDec := s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   hubScopedResource("quota", "hub"),
		Action:     ActionRead,
		Permission: "quota.read",
	})
	if quotaDec.Allowed {
		return true, true, nil
	}

	// R4 / O4: All non-quota.read fallback branches below (group.update and
	// membership-based branches) must honor the scoped-UAT ceiling and boundary
	// for the route's base permission ("quota.read").
	if scoped, ok := identity.(*ScopedUserIdentity); ok {
		if scoped == nil || !scoped.Ceiling().Allows("quota.read") {
			return false, false, nil
		}
		boundary := scoped.Boundary()
		if !boundary.Valid() || !permissionEligibleForBoundary("quota.read", boundary.Kind) {
			return false, false, nil
		}
	}

	// 2. Callers with group.update on this group get full breakdown.
	if updDec := s.authzService.CheckAccess(ctx, identity, groupResource(group), ActionUpdate); updDec.Allowed {
		return true, true, nil
	}

	// R3: Apply the admin-kind test-identity decide-time clamp before trusting
	// direct or effective group membership.
	live, err := s.authzService.TestAdminPrincipalLive(ctx, user.ID())
	if err != nil {
		return false, false, err
	}
	if !live {
		return false, false, nil
	}

	// 3. Direct group owner/admin membership gets full breakdown.
	membership, mErr := s.store.GetGroupMembership(ctx, group.ID, store.GroupMemberTypeUser, user.ID())
	if mErr != nil && !errors.Is(mErr, store.ErrNotFound) {
		return false, false, mErr
	}
	if membership != nil &&
		(membership.Role == store.GroupMemberRoleOwner || membership.Role == store.GroupMemberRoleAdmin) {
		return true, true, nil
	}

	// 4. Effective group members (direct or nested) see pool totals only.
	effGroups, err := s.store.GetEffectiveGroups(ctx, user.ID())
	if err != nil {
		return false, false, err
	}
	for _, gid := range effGroups {
		if gid == group.ID {
			return false, true, nil
		}
	}

	return false, false, nil
}
