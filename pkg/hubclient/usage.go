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

package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// UsageService provides read access to Track 1 token usage endpoints.
type UsageService interface {
	// GetProject returns token usage for a project (GET /api/v1/projects/{id}/usage).
	GetProject(ctx context.Context, projectID string, opts *UsageQueryOptions) (*UsageSummaryResponse, error)

	// GetMe returns the calling user's token usage (GET /api/v1/me/usage).
	GetMe(ctx context.Context, opts *UsageQueryOptions) (*UsageSummaryResponse, error)

	// GetUser returns token usage for a specific user (GET /api/v1/users/{id}/usage).
	GetUser(ctx context.Context, userID string, opts *UsageQueryOptions) (*UsageSummaryResponse, error)

	// GetGlobal returns hub-wide token usage (GET /api/v1/usage, hub admin only).
	GetGlobal(ctx context.Context, opts *UsageQueryOptions) (*UsageSummaryResponse, error)

	// GetAgent returns token usage for a single agent (GET /api/v1/agents/{id}/usage).
	GetAgent(ctx context.Context, agentID string, opts *UsageQueryOptions) (*AgentUsageResponse, error)

	// GetProjectBudgets returns active token budgets for a project (GET /api/v1/projects/{id}/usage/budgets).
	GetProjectBudgets(ctx context.Context, projectID string) (*UsageBudgetsResponse, error)

	// GetProjectBudgetsWithOptions returns active budgets for a project with optional explain selectors.
	GetProjectBudgetsWithOptions(ctx context.Context, projectID string, opts *BudgetQueryOptions) (*UsageBudgetsResponse, error)

	// GetMeBudgets returns active token budgets for the calling user (GET /api/v1/me/usage/budgets).
	GetMeBudgets(ctx context.Context) (*UsageBudgetsResponse, error)

	// GetMeBudgetsWithOptions returns active budgets for the calling user with optional context_project_id and explain selectors.
	GetMeBudgetsWithOptions(ctx context.Context, opts *BudgetQueryOptions) (*UsageBudgetsResponse, error)

	// GetUserBudgets returns active token budgets for a user (GET /api/v1/users/{id}/usage/budgets).
	GetUserBudgets(ctx context.Context, userID string) (*UsageBudgetsResponse, error)

	// GetUserBudgetsWithOptions returns active budgets for a user with optional explain selectors.
	GetUserBudgetsWithOptions(ctx context.Context, userID string, opts *BudgetQueryOptions) (*UsageBudgetsResponse, error)

	// GetAgentBudgets returns active operational quota budgets for an agent (GET /api/v1/agents/{id}/usage/budgets).
	GetAgentBudgets(ctx context.Context, agentID string, opts *BudgetQueryOptions) (*UsageBudgetsResponse, error)

	// GetGroupBudgets returns active pooled-group token budgets (GET /api/v1/groups/{id}/usage/budgets).
	GetGroupBudgets(ctx context.Context, groupIDOrSlug string, opts *GroupBudgetsQueryOptions) (*GroupUsageBudgetsResponse, error)

	// OverrideProjectBudget sets or clears override_until on a project or user_project budget
	// (POST /api/v1/projects/{id}/usage/budgets/{budgetId}:override).
	OverrideProjectBudget(ctx context.Context, projectID, budgetID string, req *OverrideUsageBudgetRequest) (*UsageBudgetEntry, error)

	// OverrideUserBudget sets or clears override_until on a user or user_project budget
	// (POST /api/v1/users/{id}/usage/budgets/{budgetId}:override).
	OverrideUserBudget(ctx context.Context, userID, budgetID string, req *OverrideUsageBudgetRequest) (*UsageBudgetEntry, error)
}

type usageService struct {
	c *client
}

// UsageQueryOptions configures query parameters for usage read endpoints.
type UsageQueryOptions struct {
	Since       string
	Until       string
	GroupBy     []string
	Limit       int
	ProjectID   string
	UserID      string
	AgentID     string
	Harness     string
	Model       string
	UsageSource string
}

// UsageBucketUnknownEvents reports per-bucket counts of events in the window
// where that bucket was NULL while other events reported known values.
type UsageBucketUnknownEvents struct {
	Input        int64 `json:"input,omitempty"`
	Output       int64 `json:"output,omitempty"`
	CacheRead    int64 `json:"cache_read,omitempty"`
	CacheWrite   int64 `json:"cache_write,omitempty"`
	CacheWrite1h int64 `json:"cache_write_1h,omitempty"`
	Reasoning    int64 `json:"reasoning,omitempty"`
}

// UsageTokens holds nullable canonical Track 1 token buckets.
type UsageTokens struct {
	Input          *int64                    `json:"input"`
	Output         *int64                    `json:"output"`
	CacheRead      *int64                    `json:"cache_read"`
	CacheWrite     *int64                    `json:"cache_write"`
	CacheWrite1h   *int64                    `json:"cache_write_1h"`
	Reasoning      *int64                    `json:"reasoning"`
	SummableTokens *int64                    `json:"summable_tokens"`
	UnknownEvents  *UsageBucketUnknownEvents `json:"unknown_events,omitempty"`
	Saturated      bool                      `json:"saturated,omitempty"`
}

// UsageScopeRef identifies the scope evaluated by a scoped usage API.
type UsageScopeRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
}

// UsageWindow reports the effective UTC window and optional rollup granularity.
type UsageWindow struct {
	Since       time.Time `json:"since"`
	Until       time.Time `json:"until"`
	Granularity string    `json:"granularity,omitempty"`
}

// UsageCostSummary mirrors hub.UsageCostSummary for estimated USD cost fields
// returned when the Hub's tokenomics.pricing experiment is enabled. Embedded as
// a pointer so absent cost fields leave UsageCostSummary nil.
type UsageCostSummary struct {
	CostUSDMicros               *int64 `json:"cost_usd_micros"`
	CostPricedSubtotalUSDMicros int64  `json:"cost_priced_subtotal_usd_micros"`
	CostUnpricedTokens          int64  `json:"cost_unpriced_tokens"`
	CostUnpricedEvents          int64  `json:"cost_unpriced_events"`
}

// UsageGroupRow is one grouped aggregation row in UsageSummaryResponse.
type UsageGroupRow struct {
	BucketStart     *time.Time  `json:"bucket_start,omitempty"`
	ProjectID       *string     `json:"project_id,omitempty"`
	UserID          *string     `json:"user_id,omitempty"`
	AgentID         *string     `json:"agent_id,omitempty"`
	Harness         *string     `json:"harness,omitempty"`
	Model           *string     `json:"model,omitempty"`
	Calls           int64       `json:"calls"`
	ErrorCalls      int64       `json:"error_calls"`
	Events          int64       `json:"events"`
	NullTokenEvents int64       `json:"null_token_events"`
	Tokens          UsageTokens `json:"tokens"`
	*UsageCostSummary
}

// UsageSummaryResponse mirrors hub.UsageSummaryResponse for scoped usage APIs.
type UsageSummaryResponse struct {
	Scope           UsageScopeRef `json:"scope"`
	Window          UsageWindow   `json:"window"`
	GroupBy         []string      `json:"group_by,omitempty"`
	Calls           int64         `json:"calls"`
	ErrorCalls      int64         `json:"error_calls"`
	Events          int64         `json:"events"`
	NullTokenEvents int64         `json:"null_token_events"`
	Tokens          UsageTokens   `json:"tokens"`
	*UsageCostSummary
	Groups            []UsageGroupRow `json:"groups,omitempty"`
	Truncated         bool            `json:"truncated"`
	MeasurementStatus string          `json:"measurement_status"`
	UnmeasuredAgents  int             `json:"unmeasured_agents"`
	StaleAgents       int             `json:"stale_agents"`
	AsOf              time.Time       `json:"as_of"`
	LastReceiptAt     *time.Time      `json:"last_receipt_at"`

	// Raw is the exact JSON body returned by the Hub for verbatim --json passthrough.
	Raw json.RawMessage `json:"-"`
}

// AgentUsageModelBreakdown reports per-model usage totals on AgentUsageResponse.
type AgentUsageModelBreakdown struct {
	Model           string      `json:"model"`
	Harness         string      `json:"harness,omitempty"`
	UsageSource     string      `json:"usage_source,omitempty"`
	Calls           int64       `json:"calls"`
	ErrorCalls      int64       `json:"error_calls"`
	Events          int64       `json:"events"`
	NullTokenEvents int64       `json:"null_token_events"`
	Tokens          UsageTokens `json:"tokens"`
	*UsageCostSummary
}

// AgentUsageRunSummary is a compact attribution summary for recent agent runs.
type AgentUsageRunSummary struct {
	RunID         string    `json:"run_id"`
	Generation    int       `json:"generation"`
	Harness       string    `json:"harness,omitempty"`
	HarnessConfig string    `json:"harness_config,omitempty"`
	Template      string    `json:"template,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// AgentUsageResponse mirrors hub.AgentUsageResponse for GET /api/v1/agents/{id}/usage.
type AgentUsageResponse struct {
	AgentID         string      `json:"agent_id"`
	ProjectID       string      `json:"project_id"`
	Window          UsageWindow `json:"window"`
	Calls           int64       `json:"calls"`
	ErrorCalls      int64       `json:"error_calls"`
	Events          int64       `json:"events"`
	NullTokenEvents int64       `json:"null_token_events"`
	Tokens          UsageTokens `json:"tokens"`
	*UsageCostSummary
	ByModel           []AgentUsageModelBreakdown `json:"by_model"`
	Runs              []AgentUsageRunSummary     `json:"runs,omitempty"`
	MeasurementStatus string                     `json:"measurement_status"`
	AsOf              time.Time                  `json:"as_of"`
	LastReceiptAt     *time.Time                 `json:"last_receipt_at"`

	// Raw is the exact JSON body returned by the Hub for verbatim --json passthrough.
	Raw json.RawMessage `json:"-"`
}

func (s *usageService) GetProject(ctx context.Context, projectID string, opts *UsageQueryOptions) (*UsageSummaryResponse, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, errors.New("project ID is required")
	}
	path := fmt.Sprintf("/api/v1/projects/%s/usage", url.PathEscape(projectID))
	return s.getSummary(ctx, path, opts)
}

func (s *usageService) GetMe(ctx context.Context, opts *UsageQueryOptions) (*UsageSummaryResponse, error) {
	return s.getSummary(ctx, "/api/v1/me/usage", opts)
}

func (s *usageService) GetUser(ctx context.Context, userID string, opts *UsageQueryOptions) (*UsageSummaryResponse, error) {
	if strings.TrimSpace(userID) == "" {
		return nil, errors.New("user ID is required")
	}
	path := fmt.Sprintf("/api/v1/users/%s/usage", url.PathEscape(userID))
	return s.getSummary(ctx, path, opts)
}

func (s *usageService) GetGlobal(ctx context.Context, opts *UsageQueryOptions) (*UsageSummaryResponse, error) {
	return s.getSummary(ctx, "/api/v1/usage", opts)
}

func (s *usageService) GetAgent(ctx context.Context, agentID string, opts *UsageQueryOptions) (*AgentUsageResponse, error) {
	if strings.TrimSpace(agentID) == "" {
		return nil, errors.New("agent ID is required")
	}
	path := fmt.Sprintf("/api/v1/agents/%s/usage", url.PathEscape(agentID))
	var query url.Values
	if opts != nil {
		query = url.Values{}
		if opts.Since != "" {
			query.Set("since", opts.Since)
		}
		if opts.Until != "" {
			query.Set("until", opts.Until)
		}
		if len(query) == 0 {
			query = nil
		}
	}
	resp, err := s.c.getWithQuery(ctx, path, query, nil)
	if err != nil {
		return nil, err
	}
	raw, err := apiclient.DecodeRequired[json.RawMessage](resp)
	if err != nil {
		return nil, err
	}
	if raw == nil || bytes.Equal(bytes.TrimSpace(*raw), []byte("null")) {
		return nil, errors.New("empty or null agent usage response")
	}
	var out AgentUsageResponse
	if err := json.Unmarshal(*raw, &out); err != nil {
		return nil, fmt.Errorf("failed to decode agent usage response: %w", err)
	}
	out.Raw = *raw
	return &out, nil
}

func (s *usageService) getSummary(ctx context.Context, path string, opts *UsageQueryOptions) (*UsageSummaryResponse, error) {
	query := buildUsageSummaryQuery(opts)
	resp, err := s.c.getWithQuery(ctx, path, query, nil)
	if err != nil {
		return nil, err
	}
	raw, err := apiclient.DecodeRequired[json.RawMessage](resp)
	if err != nil {
		return nil, err
	}
	if raw == nil || bytes.Equal(bytes.TrimSpace(*raw), []byte("null")) {
		return nil, errors.New("empty or null usage summary response")
	}
	var out UsageSummaryResponse
	if err := json.Unmarshal(*raw, &out); err != nil {
		return nil, fmt.Errorf("failed to decode usage summary response: %w", err)
	}
	out.Raw = *raw
	return &out, nil
}

func buildUsageSummaryQuery(opts *UsageQueryOptions) url.Values {
	if opts == nil {
		return nil
	}
	q := url.Values{}
	if opts.Since != "" {
		q.Set("since", opts.Since)
	}
	if opts.Until != "" {
		q.Set("until", opts.Until)
	}
	if len(opts.GroupBy) > 0 {
		q.Set("groupBy", strings.Join(opts.GroupBy, ","))
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.ProjectID != "" {
		q.Set("project_id", opts.ProjectID)
	}
	if opts.UserID != "" {
		q.Set("user_id", opts.UserID)
	}
	if opts.AgentID != "" {
		q.Set("agent_id", opts.AgentID)
	}
	if opts.Harness != "" {
		q.Set("harness", opts.Harness)
	}
	if opts.Model != "" {
		q.Set("model", opts.Model)
	}
	if opts.UsageSource != "" {
		q.Set("usage_source", opts.UsageSource)
	}
	if len(q) == 0 {
		return nil
	}
	return q
}

// QuotaWeightRates mirrors usagequota.QuotaWeightRates for weighted quota breakdowns.
type QuotaWeightRates struct {
	Input      string `json:"input"`
	Output     string `json:"output"`
	CacheRead  string `json:"cache_read"`
	CacheWrite string `json:"cache_write"`
}

// QuotaRawCounts mirrors usagequota.QuotaRawCounts for weighted quota breakdowns.
type QuotaRawCounts struct {
	Input      *int64 `json:"input"`
	Output     *int64 `json:"output"`
	CacheRead  *int64 `json:"cache_read"`
	CacheWrite *int64 `json:"cache_write"`
}

// QuotaWeightedMillis mirrors usagequota.QuotaWeightedMillis for weighted quota breakdowns.
type QuotaWeightedMillis struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
}

// QuotaWeightedMillisExact holds exact decimal-string int64 companions for
// per-bucket weighted contributions (in thousandths of a quota unit).
type QuotaWeightedMillisExact struct {
	Input      string `json:"input"`
	Output     string `json:"output"`
	CacheRead  string `json:"cache_read"`
	CacheWrite string `json:"cache_write"`
}

// QuotaContribution mirrors usagequota.QuotaContribution for per-revision weighted quota breakdowns.
type QuotaContribution struct {
	Revision            int64                     `json:"revision"`
	EffectiveFrom       time.Time                 `json:"effective_from"`
	Weights             QuotaWeightRates          `json:"weights"`
	Raw                 QuotaRawCounts            `json:"raw"`
	WeightedMillis      QuotaWeightedMillis       `json:"weighted_millis"`
	WeightedMillisExact *QuotaWeightedMillisExact `json:"weighted_millis_exact,omitempty"`
	SubtotalMillis      int64                     `json:"subtotal_millis"`
	SubtotalExact       string                    `json:"subtotal_exact,omitempty"`
	EventCount          int64                     `json:"event_count"`
	ExcludedAnomalies   int64                     `json:"excluded_anomalies,omitempty"`
	UnmeteredCalls      int64                     `json:"unmetered_calls,omitempty"`
	Saturated           bool                      `json:"saturated,omitempty"`
}

// BudgetQueryOptions configures optional query parameters for budget read endpoints.
type BudgetQueryOptions struct {
	ContextProjectID string
	ExplainLimit     string
	ExplainProjectID string
}

// UsageBudgetEntry mirrors hub.UsageBudgetEntry for active usage budgets.
type UsageBudgetEntry struct {
	ID                string     `json:"id,omitempty"`
	LimitDefinitionID string     `json:"limit_definition_id"`
	LimitName         string     `json:"limit_name"`
	Unit              string     `json:"unit"`
	ScopeKind         string     `json:"scope_kind"`
	ScopeID           string     `json:"scope_id"`
	GroupName         string     `json:"group_name,omitempty"`
	ProjectScopeID    string     `json:"project_scope_id,omitempty"`
	WindowStartUTC    time.Time  `json:"window_start_utc"`
	WindowEndUTC      time.Time  `json:"window_end_utc"`
	Cap               *int64     `json:"cap"`
	CapExact          *string    `json:"cap_exact,omitempty"`
	TokenAction       string     `json:"token_action"`
	Consumed          int64      `json:"consumed"`
	ConsumedExact     *string    `json:"consumed_exact,omitempty"`
	LastReceiptAt     *time.Time `json:"last_receipt_at,omitempty"`
	Coverage          string     `json:"coverage,omitempty"`
	UnpricedEvents    int64      `json:"unpriced_events,omitempty"`
	UnpricedTokens    int64      `json:"unpriced_tokens,omitempty"`
	// UnmeteredEvents is a lower-bound indicator of events in the window
	// written without cost metering (exact for post-migration rows; a lower
	// bound on merged pre-migration scope-counter buckets).
	UnmeteredEvents      int64               `json:"unmetered_events,omitempty"`
	UnmeteredCalls       int64               `json:"unmetered_calls,omitempty"`
	Saturated            bool                `json:"saturated,omitempty"`
	ObservationStartedAt *time.Time          `json:"observation_started_at,omitempty"`
	CollectionComplete   *bool               `json:"collection_complete,omitempty"`
	HadGap               bool                `json:"had_gap,omitempty"`
	CanBlock             *bool               `json:"can_block,omitempty"`
	Contributions        []QuotaContribution `json:"contributions,omitempty"`
	State                string              `json:"state"`
	ThresholdsNotified   int64               `json:"thresholds_notified"`
	OverrideUntil        *time.Time          `json:"override_until"`
	StateVersion         int64               `json:"state_version"`
	AsOf                 time.Time           `json:"as_of"`

	// Raw is the exact JSON body returned by the Hub on single-entry responses
	// (such as :override) for verbatim --json passthrough.
	Raw json.RawMessage `json:"-"`
}

// QuotaInterventionRuleView mirrors hub.QuotaInterventionRuleView for
// caller-visible rules that triggered a running-work intervention.
type QuotaInterventionRuleView struct {
	LimitDefID     string    `json:"limit_def_id"`
	LimitName      string    `json:"limit_name"`
	ScopeKind      string    `json:"scope_kind"`
	ScopeID        string    `json:"scope_id"`
	ProjectScopeID string    `json:"project_scope_id,omitempty"`
	WindowStartUTC time.Time `json:"window_start_utc"`
	Action         string    `json:"action"`
}

// QuotaInterventionView mirrors hub.QuotaInterventionView for active or recent
// running-work quota interventions on GET /api/v1/agents/{id}/usage/budgets.
type QuotaInterventionView struct {
	ID              string                      `json:"id"`
	RunID           string                      `json:"run_id"`
	Generation      int                         `json:"generation"`
	Action          string                      `json:"action"`
	Status          string                      `json:"status"`
	DueAt           time.Time                   `json:"due_at"`
	NoticedAction   string                      `json:"noticed_action,omitempty"`
	NoticeSentAt    *time.Time                  `json:"notice_sent_at,omitempty"`
	AttemptCount    int                         `json:"attempt_count"`
	Reason          string                      `json:"reason,omitempty"`
	UpdatedAt       time.Time                   `json:"updated_at"`
	Rules           []QuotaInterventionRuleView `json:"rules,omitempty"`
	HasHiddenRules  bool                        `json:"has_hidden_rules,omitempty"`
	HiddenRuleCount int                         `json:"hidden_rule_count,omitempty"`
}

// UsageBudgetsResponse mirrors hub.UsageBudgetsResponse for project, user, agent, and /me budget reads.
type UsageBudgetsResponse struct {
	Scope         UsageScopeRef           `json:"scope"`
	AsOf          time.Time               `json:"as_of"`
	Budgets       []UsageBudgetEntry      `json:"budgets"`
	Interventions []QuotaInterventionView `json:"interventions,omitempty"`

	// Raw is the exact JSON body returned by the Hub for verbatim --json passthrough.
	Raw json.RawMessage `json:"-"`
}

// GroupBudgetMemberView mirrors hub.GroupBudgetMemberView for pooled-group member breakdown.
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

// GroupBudgetItem mirrors hub.GroupBudgetItem for pooled-group usage budgets.
type GroupBudgetItem struct {
	ID                   string                  `json:"id,omitempty"`
	LimitDefinitionID    string                  `json:"limit_definition_id"`
	LimitName            string                  `json:"limit_name"`
	Unit                 string                  `json:"unit"`
	ScopeKind            string                  `json:"scope_kind"`
	ScopeID              string                  `json:"scope_id"`
	ProjectScopeID       string                  `json:"project_scope_id,omitempty"`
	WindowStartUTC       time.Time               `json:"window_start_utc"`
	WindowEndUTC         time.Time               `json:"window_end_utc"`
	Cap                  *int64                  `json:"cap"`
	CapExact             *string                 `json:"cap_exact,omitempty"`
	TokenAction          string                  `json:"token_action"`
	Consumed             int64                   `json:"consumed"`
	ConsumedExact        *string                 `json:"consumed_exact,omitempty"`
	LastReceiptAt        *time.Time              `json:"last_receipt_at,omitempty"`
	Coverage             string                  `json:"coverage,omitempty"`
	UnpricedEvents       int64                   `json:"unpriced_events,omitempty"`
	UnpricedTokens       int64                   `json:"unpriced_tokens,omitempty"`
	UnmeteredEvents      int64                   `json:"unmetered_events,omitempty"`
	UnmeteredCalls       int64                   `json:"unmetered_calls,omitempty"`
	Saturated            bool                    `json:"saturated,omitempty"`
	ObservationStartedAt *time.Time              `json:"observation_started_at,omitempty"`
	CollectionComplete   *bool                   `json:"collection_complete,omitempty"`
	HadGap               bool                    `json:"had_gap,omitempty"`
	CanBlock             *bool                   `json:"can_block,omitempty"`
	Contributions        []QuotaContribution     `json:"contributions,omitempty"`
	State                string                  `json:"state"`
	ThresholdsNotified   int64                   `json:"thresholds_notified"`
	OverrideUntil        *time.Time              `json:"override_until"`
	StateVersion         int64                   `json:"state_version"`
	AsOf                 time.Time               `json:"as_of"`
	NonAdditive          bool                    `json:"non_additive"`
	Members              []GroupBudgetMemberView `json:"members,omitempty"`
}

// GroupUsageBudgetsResponse mirrors hub.GroupUsageBudgetsResponse.
type GroupUsageBudgetsResponse struct {
	Scope       UsageScopeRef     `json:"scope"`
	GroupName   string            `json:"group_name,omitempty"`
	NonAdditive bool              `json:"non_additive"`
	AsOf        time.Time         `json:"as_of"`
	Budgets     []GroupBudgetItem `json:"budgets"`

	// Raw is the exact JSON body returned by the Hub for verbatim --json passthrough.
	Raw json.RawMessage `json:"-"`
}

// GroupBudgetsQueryOptions configures query parameters for GET /api/v1/groups/{id}/usage/budgets.
type GroupBudgetsQueryOptions struct {
	ProjectID        string
	ExplainLimit     string
	ExplainProjectID string
}

// OverrideUsageBudgetRequest is the payload for POST .../usage/budgets/{budgetId}:override.
// OverrideUntil deliberately omits `omitempty` so a nil pointer serializes as
// `"override_until": null` to clear an active override.
type OverrideUsageBudgetRequest struct {
	OverrideUntil *time.Time `json:"override_until"`
	StateVersion  *int64     `json:"state_version,omitempty"`
	Reason        string     `json:"reason,omitempty"`
}

func buildBudgetQuery(opts *BudgetQueryOptions) url.Values {
	if opts == nil {
		return nil
	}
	q := url.Values{}
	if v := strings.TrimSpace(opts.ContextProjectID); v != "" {
		q.Set("context_project_id", v)
	}
	if v := strings.TrimSpace(opts.ExplainLimit); v != "" {
		q.Set("explain_limit", v)
	}
	if v := strings.TrimSpace(opts.ExplainProjectID); v != "" {
		q.Set("explain_project_id", v)
	}
	if len(q) == 0 {
		return nil
	}
	return q
}

func (s *usageService) GetProjectBudgets(ctx context.Context, projectID string) (*UsageBudgetsResponse, error) {
	return s.GetProjectBudgetsWithOptions(ctx, projectID, nil)
}

func (s *usageService) GetProjectBudgetsWithOptions(ctx context.Context, projectID string, opts *BudgetQueryOptions) (*UsageBudgetsResponse, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, errors.New("project ID is required")
	}
	path := fmt.Sprintf("/api/v1/projects/%s/usage/budgets", url.PathEscape(projectID))
	return s.getBudgetsWithQuery(ctx, path, buildBudgetQuery(opts))
}

func (s *usageService) GetMeBudgets(ctx context.Context) (*UsageBudgetsResponse, error) {
	return s.GetMeBudgetsWithOptions(ctx, nil)
}

func (s *usageService) GetMeBudgetsWithOptions(ctx context.Context, opts *BudgetQueryOptions) (*UsageBudgetsResponse, error) {
	return s.getBudgetsWithQuery(ctx, "/api/v1/me/usage/budgets", buildBudgetQuery(opts))
}

func (s *usageService) GetUserBudgets(ctx context.Context, userID string) (*UsageBudgetsResponse, error) {
	return s.GetUserBudgetsWithOptions(ctx, userID, nil)
}

func (s *usageService) GetUserBudgetsWithOptions(ctx context.Context, userID string, opts *BudgetQueryOptions) (*UsageBudgetsResponse, error) {
	if strings.TrimSpace(userID) == "" {
		return nil, errors.New("user ID is required")
	}
	path := fmt.Sprintf("/api/v1/users/%s/usage/budgets", url.PathEscape(userID))
	return s.getBudgetsWithQuery(ctx, path, buildBudgetQuery(opts))
}

func (s *usageService) GetAgentBudgets(ctx context.Context, agentID string, opts *BudgetQueryOptions) (*UsageBudgetsResponse, error) {
	if strings.TrimSpace(agentID) == "" {
		return nil, errors.New("agent ID is required")
	}
	path := fmt.Sprintf("/api/v1/agents/%s/usage/budgets", url.PathEscape(agentID))
	return s.getBudgetsWithQuery(ctx, path, buildBudgetQuery(opts))
}

func (s *usageService) GetGroupBudgets(ctx context.Context, groupIDOrSlug string, opts *GroupBudgetsQueryOptions) (*GroupUsageBudgetsResponse, error) {
	if strings.TrimSpace(groupIDOrSlug) == "" {
		return nil, errors.New("group ID or slug is required")
	}
	path := fmt.Sprintf("/api/v1/groups/%s/usage/budgets", url.PathEscape(groupIDOrSlug))
	var query url.Values
	if opts != nil {
		query = url.Values{}
		if v := strings.TrimSpace(opts.ProjectID); v != "" {
			query.Set("project_id", v)
		}
		if v := strings.TrimSpace(opts.ExplainLimit); v != "" {
			query.Set("explain_limit", v)
		}
		if v := strings.TrimSpace(opts.ExplainProjectID); v != "" {
			query.Set("explain_project_id", v)
		}
		if len(query) == 0 {
			query = nil
		}
	}
	resp, err := s.c.getWithQuery(ctx, path, query, nil)
	if err != nil {
		return nil, err
	}
	raw, err := apiclient.DecodeRequired[json.RawMessage](resp)
	if err != nil {
		return nil, err
	}
	if raw == nil || bytes.Equal(bytes.TrimSpace(*raw), []byte("null")) {
		return nil, errors.New("empty or null group usage budgets response")
	}
	var out GroupUsageBudgetsResponse
	if err := json.Unmarshal(*raw, &out); err != nil {
		return nil, fmt.Errorf("failed to decode group usage budgets response: %w", err)
	}
	out.Raw = *raw
	return &out, nil
}

func (s *usageService) OverrideProjectBudget(ctx context.Context, projectID, budgetID string, req *OverrideUsageBudgetRequest) (*UsageBudgetEntry, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, errors.New("project ID is required")
	}
	if strings.TrimSpace(budgetID) == "" {
		return nil, errors.New("budget ID is required")
	}
	path := fmt.Sprintf("/api/v1/projects/%s/usage/budgets/%s:override", url.PathEscape(projectID), url.PathEscape(budgetID))
	return s.postBudgetOverride(ctx, path, req)
}

func (s *usageService) OverrideUserBudget(ctx context.Context, userID, budgetID string, req *OverrideUsageBudgetRequest) (*UsageBudgetEntry, error) {
	if strings.TrimSpace(userID) == "" {
		return nil, errors.New("user ID is required")
	}
	if strings.TrimSpace(budgetID) == "" {
		return nil, errors.New("budget ID is required")
	}
	path := fmt.Sprintf("/api/v1/users/%s/usage/budgets/%s:override", url.PathEscape(userID), url.PathEscape(budgetID))
	return s.postBudgetOverride(ctx, path, req)
}

func (s *usageService) getBudgetsWithQuery(ctx context.Context, path string, query url.Values) (*UsageBudgetsResponse, error) {
	resp, err := s.c.getWithQuery(ctx, path, query, nil)
	if err != nil {
		return nil, err
	}
	raw, err := apiclient.DecodeRequired[json.RawMessage](resp)
	if err != nil {
		return nil, err
	}
	if raw == nil || bytes.Equal(bytes.TrimSpace(*raw), []byte("null")) {
		return nil, errors.New("empty or null usage budgets response")
	}
	var out UsageBudgetsResponse
	if err := json.Unmarshal(*raw, &out); err != nil {
		return nil, fmt.Errorf("failed to decode usage budgets response: %w", err)
	}
	out.Raw = *raw
	return &out, nil
}

func (s *usageService) postBudgetOverride(ctx context.Context, path string, req *OverrideUsageBudgetRequest) (*UsageBudgetEntry, error) {
	if req == nil {
		return nil, errors.New("override request is required")
	}
	resp, err := s.c.post(ctx, path, req, nil)
	if err != nil {
		return nil, err
	}
	raw, err := apiclient.DecodeRequired[json.RawMessage](resp)
	if err != nil {
		return nil, err
	}
	if raw == nil || bytes.Equal(bytes.TrimSpace(*raw), []byte("null")) {
		return nil, errors.New("empty or null usage budget override response")
	}
	var out UsageBudgetEntry
	if err := json.Unmarshal(*raw, &out); err != nil {
		return nil, fmt.Errorf("failed to decode usage budget override response: %w", err)
	}
	out.Raw = *raw
	return &out, nil
}
