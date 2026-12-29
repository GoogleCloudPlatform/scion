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

package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Budget state values for usage_budget_state.state (Tokenomics design §4.2, §4.3).
// States are monotonic within a window through the evaluator: ok -> warn -> exhausted.
const (
	UsageBudgetStateOK        = "ok"
	UsageBudgetStateWarn      = "warn"
	UsageBudgetStateExhausted = "exhausted"

	// Threshold notification bitmask positions for UsageBudgetState.ThresholdsNotified.
	// Used to deduplicate soft (50%, 80%) and hard (100%) threshold alerts and to
	// selectively clear bits when a cap raise lowers consumption below a threshold.
	UsageBudgetThresholdBit50  int64 = 1 << 0
	UsageBudgetThresholdBit80  int64 = 1 << 1
	UsageBudgetThresholdBit100 int64 = 1 << 2
)

// ErrBudgetStateConflict is returned by CompareAndSwapUsageBudgetState when
// the stored state_version no longer matches expectedVersion.
var ErrBudgetStateConflict = errors.New("usage budget state version conflict")

// ErrStaleParentRun is returned by CreateAgentWithQuotaOrigin when the
// authenticated parent agent's presented run ID or credential no longer matches
// the locked parent row's active run or lacks authoritative run attribution.
var ErrStaleParentRun = errors.New("stale or mismatched parent run")

// ErrInvalidParentOrigin is returned by CreateAgentWithQuotaOrigin when the
// trusted Hub-internal origin request is malformed (e.g. missing parent ID or
// invalid UUID).
var ErrInvalidParentOrigin = fmt.Errorf("%w: invalid parent quota origin", ErrInvalidInput)

// Starter Hub-wide weighted quota schedule in thousandths of one quota unit,
// and valid inclusive bounds for editable schedule weights (0.001–1000.000).
const (
	DefaultQuotaWeightInputMillis      int64 = 1000
	DefaultQuotaWeightOutputMillis     int64 = 5000
	DefaultQuotaWeightCacheReadMillis  int64 = 50
	DefaultQuotaWeightCacheWriteMillis int64 = 1250

	MinQuotaWeightMillis int64 = 1
	MaxQuotaWeightMillis int64 = 1_000_000
)

// QuotaWeightRevision represents one immutable Hub-wide weighted quota schedule
// revision in quota_weight_revisions.
type QuotaWeightRevision struct {
	Revision               int64     `json:"revision"`
	EffectiveFrom          time.Time `json:"effectiveFrom"`
	InputWeightMillis      int64     `json:"inputWeightMillis"`
	OutputWeightMillis     int64     `json:"outputWeightMillis"`
	CacheReadWeightMillis  int64     `json:"cacheReadWeightMillis"`
	CacheWriteWeightMillis int64     `json:"cacheWriteWeightMillis"`
	CreatedBy              string    `json:"createdBy,omitempty"`
}

// QuotaUsageRevisionSubtotal holds the aggregated raw counts, weights, and
// weighted contributions (in thousandths of one quota unit) for a single
// weight_revision within a summed quota window.
type QuotaUsageRevisionSubtotal struct {
	WeightRevision           int64     `json:"weightRevision"`
	EffectiveFrom            time.Time `json:"effectiveFrom"`
	InputWeightMillis        int64     `json:"inputWeightMillis"`
	OutputWeightMillis       int64     `json:"outputWeightMillis"`
	CacheReadWeightMillis    int64     `json:"cacheReadWeightMillis"`
	CacheWriteWeightMillis   int64     `json:"cacheWriteWeightMillis"`
	InputTokens              int64     `json:"inputTokens"`
	OutputTokens             int64     `json:"outputTokens"`
	CacheReadTokens          int64     `json:"cacheReadTokens"`
	CacheWriteTokens         int64     `json:"cacheWriteTokens"`
	InputWeightedMillis      int64     `json:"inputWeightedMillis"`
	OutputWeightedMillis     int64     `json:"outputWeightedMillis"`
	CacheReadWeightedMillis  int64     `json:"cacheReadWeightedMillis"`
	CacheWriteWeightedMillis int64     `json:"cacheWriteWeightedMillis"`
	SubtotalMillis           int64     `json:"subtotalMillis"`
	EventCount               int64     `json:"eventCount"`
	InputKnownEvents         int64     `json:"inputKnownEvents"`
	OutputKnownEvents        int64     `json:"outputKnownEvents"`
	CacheReadKnownEvents     int64     `json:"cacheReadKnownEvents"`
	CacheWriteKnownEvents    int64     `json:"cacheWriteKnownEvents"`
	ExcludedAnomalies        int64     `json:"excludedAnomalies"`
	UnmeteredCalls           int64     `json:"unmeteredCalls"`
	Saturated                bool      `json:"saturated"`
}

// QuotaUsageWindowKey uniquely identifies one weighted quota window query
// inside SumQuotaUsageWindowBatch.
type QuotaUsageWindowKey struct {
	ScopeKind      string
	ScopeID        string
	ProjectScopeID string
	StartUTC       time.Time
	EndUTC         time.Time
}

// QuotaUsageWindowSum holds the saturating weighted quota sum, coverage
// counters, and per-revision subtotals over a UTC window from quota_usage_daily.
type QuotaUsageWindowSum struct {
	TotalWeightedMillis   int64                        `json:"totalWeightedMillis"`
	Saturated             bool                         `json:"saturated"`
	LastReceiptAt         *time.Time                   `json:"lastReceiptAt,omitempty"`
	EventCount            int64                        `json:"eventCount"`
	InputKnownEvents      int64                        `json:"inputKnownEvents"`
	OutputKnownEvents     int64                        `json:"outputKnownEvents"`
	CacheReadKnownEvents  int64                        `json:"cacheReadKnownEvents"`
	CacheWriteKnownEvents int64                        `json:"cacheWriteKnownEvents"`
	ExcludedAnomalies     int64                        `json:"excludedAnomalies"`
	UnmeteredCalls        int64                        `json:"unmeteredCalls"`
	Revisions             []QuotaUsageRevisionSubtotal `json:"revisions,omitempty"`
}

// AgentQuotaOrigin is the immutable Hub-only billing origin record for an
// agent-spawned child agent. Never projected onto store.Agent JSON or
// credential claims.
type AgentQuotaOrigin struct {
	ChildAgentID    string    `json:"-"`
	ParentAgentID   string    `json:"-"`
	ParentRunID     string    `json:"-"`
	InheritedUserID *string   `json:"-"`
	CreatedAt       time.Time `json:"-"`
}

// AgentQuotaOriginRequest is the trusted Hub-internal input for atomic child
// agent creation with quota origin binding. Never JSON-unmarshaled from client
// requests.
type AgentQuotaOriginRequest struct {
	ParentAgentID         string `json:"-"`
	PresentedRunID        string `json:"-"`
	PresentedCredentialID string `json:"-"`
}

// QuotaPoolObservation tracks an observation episode for a weighted pooled
// group quota keyed by (GroupID, ProjectScopeID, WindowKind).
type QuotaPoolObservation struct {
	GroupID        string     `json:"groupId"`
	ProjectScopeID string     `json:"projectScopeId"`
	WindowKind     string     `json:"windowKind"`
	StartedAt      time.Time  `json:"startedAt"`
	EndedAt        *time.Time `json:"endedAt,omitempty"`
	HadGap         bool       `json:"hadGap"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

// UsageBudgetStateKey uniquely identifies a usage_budget_state row.
// For ScopeKind == "user_project", ScopeID is the user ID and ProjectScopeID
// is the project ID. For ScopeKind == "project" or "user", ProjectScopeID is "".
type UsageBudgetStateKey struct {
	LimitDefinitionID string
	ScopeKind         string
	ScopeID           string
	ProjectScopeID    string
	WindowStartUTC    time.Time
}

// UsageBudgetState represents one row in usage_budget_state.
type UsageBudgetState struct {
	ID                  string     `json:"id"`
	LimitDefinitionID   string     `json:"limitDefinitionId"`
	ScopeKind           string     `json:"scopeKind"`
	ScopeID             string     `json:"scopeId"`
	ProjectScopeID      string     `json:"projectScopeId"`
	WindowStartUTC      time.Time  `json:"windowStartUtc"`
	WindowEndUTC        time.Time  `json:"windowEndUtc"`
	State               string     `json:"state"`
	ConsumedAtEval      int64      `json:"consumedAtEval"`
	CapAtEval           int64      `json:"capAtEval"`
	ThresholdsNotified  int64      `json:"thresholdsNotified"`
	AckAnomalousThrough *time.Time `json:"ackAnomalousThrough,omitempty"`
	OverrideUntil       *time.Time `json:"overrideUntil,omitempty"`
	StateVersion        int64      `json:"stateVersion"`
	CreatedAt           time.Time  `json:"createdAt"`
	UpdatedAt           time.Time  `json:"updatedAt"`
}

// UsageGroupSeedEpisode tracks one group charging episode in
// usage_group_budget_seeds (Tokenomics P3.3, D6a).
//
// An episode starts when a group's first active pooled binding (any scope, any
// window kind) activates, and ends (EndedAt set) when its last active pooled
// binding deactivates. Seed rows written for this episode are tagged with
// origin="seed:<ID>" in usage_group_rollups_daily so episodes never overwrite
// each other.
type UsageGroupSeedEpisode struct {
	ID                string     `json:"id"`
	GroupID           string     `json:"group_id"`
	ActivatedAt       time.Time  `json:"activated_at"`
	SeedFromUTC       time.Time  `json:"seed_from_utc"`
	CutoffAt          time.Time  `json:"cutoff_at"`
	EndedAt           *time.Time `json:"ended_at,omitempty"`
	FrozenMemberIDs   []string   `json:"frozen_member_ids,omitempty"`
	MemberSnapshotSet bool       `json:"member_snapshot_set"`
	Finalized         bool       `json:"finalized"`
	StateVersion      int64      `json:"state_version"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// UsageGroupEpisodeSeedPassInput carries parameters for
// ExecuteUsageGroupEpisodeSeedPass.
type UsageGroupEpisodeSeedPassInput struct {
	EpisodeID             string
	GroupID               string
	LedgerRetentionCutoff time.Time // zero means no retention clamp
	Now                   time.Time
	IsFinalPass           bool
}

// UsageGroupEpisodeSeedPassResult reports the outcome of one atomic episode
// seed pass.
type UsageGroupEpisodeSeedPassResult struct {
	Episode             *UsageGroupSeedEpisode
	DidMutate           bool
	TouchedProjectScope []string
}

// UsageGroupMemberBreakdown holds one user's attributed consumption within a
// pooled group budget window.
type UsageGroupMemberBreakdown struct {
	UserID             string `json:"userId"`
	TokensSummable     int64  `json:"tokensSummable"`
	Calls              int64  `json:"calls"`
	Events             int64  `json:"events"`
	CostUSDNanos       int64  `json:"costUsdNanos"`
	CostUnpricedEvents int64  `json:"costUnpricedEvents"`
	CostUnpricedTokens int64  `json:"costUnpricedTokens"`
	UnmeteredEvents    int64  `json:"unmeteredEvents"`
}

// UsageBudgetCounterSum holds saturating daily-counter sums for one scope or
// group budget window across both raw-token and estimated USD cost counters
// (Tokenomics P9.2b, contract C4).
type UsageBudgetCounterSum struct {
	TokensSummable     int64
	CostUSDNanos       int64
	CostUnpricedEvents int64
	CostUnpricedTokens int64
	// UnmeteredEvents is a lower-bound indicator of events written without cost
	// metering (exact for post-migration rows; a lower bound on merged
	// pre-migration usage_scope_counters_daily buckets).
	UnmeteredEvents int64
	Saturated       bool
}

// HasUnpricedOrUnmeteredCost reports whether any event in the window was
// unpriced or written without cost metering (e.g. pre-migration counter rows
// or events ingested while tokenomics.pricing was disabled).
func (s UsageBudgetCounterSum) HasUnpricedOrUnmeteredCost() bool {
	return s.CostUnpricedEvents > 0 || s.UnmeteredEvents > 0
}

// UsageBudgetStateCount holds the count of open-window usage_budget_state rows
// for one (limit, scope_kind, state) tuple (used by scion_hub_budget_state).
type UsageBudgetStateCount struct {
	LimitName string
	ScopeKind string
	State     string
	Count     int64
}

// UsageBudgetStore defines persistence operations for raw-token budget state
// and scope-counter window sums (Tokenomics P3.1, P3.3).
type UsageBudgetStore interface {
	// SumUsageScopeCounterWindow returns saturating token and USD cost counter
	// sums (plus unpriced/unmetered counts) from usage_scope_counters_daily for
	// (scopeKind, counterScopeID) over [fromDayUTC, toDayUTC).
	SumUsageScopeCounterWindow(ctx context.Context, scopeKind, counterScopeID string, fromDayUTC, toDayUTC time.Time) (UsageBudgetCounterSum, error)

	// SumUsageGroupRollupWindow returns saturating token and USD cost sums
	// (plus unpriced/unmetered counts) from usage_group_rollups_daily across all
	// origins for (groupID, projectScopeID) over [fromDayUTC, toDayUTC).
	SumUsageGroupRollupWindow(ctx context.Context, groupID, projectScopeID string, fromDayUTC, toDayUTC time.Time) (UsageBudgetCounterSum, error)

	// OpenUsageGroupChargingEpisode ensures an open charging episode exists for
	// groupID under a single per-group advisory lock. If an open episode
	// (ended_at IS NULL) already exists, returns (existing, opened=false, nil)
	// and triggers no seed (D6a). Otherwise creates a new episode with
	// seed_from_utc = max(utcMonthStart(activatedAt), prev.ended_at) and
	// cutoff_at = activatedAt + 2m, returning (created, opened=true, nil).
	OpenUsageGroupChargingEpisode(ctx context.Context, groupID string, activatedAt time.Time) (*UsageGroupSeedEpisode, bool, error)

	// CloseUsageGroupChargingEpisodeIfInactive checks inside the per-group
	// locked transaction whether groupID still has any active pooled binding
	// (value > 0 on day or month, any scope). If none remain and an open
	// episode exists, sets ended_at = endedAt and returns (closedEp, true, nil).
	CloseUsageGroupChargingEpisodeIfInactive(ctx context.Context, groupID string, endedAt time.Time) (*UsageGroupSeedEpisode, bool, error)

	// ExecuteUsageGroupEpisodeSeedPass atomically executes one D6a episode seed
	// pass under the per-group advisory lock: load episode -> snapshot
	// effective members if unset -> compute uncharged events in
	// [max(seed_from_utc, retentionCutoff), cutoff_at) grouped by (day, project)
	// -> replace ONLY origin="seed:<episode_id>" rows for both (day, G, "") and
	// (day, G, <project>) -> finalize if IsFinalPass || now >= cutoff_at -> CAS
	// save episode.
	ExecuteUsageGroupEpisodeSeedPass(ctx context.Context, in UsageGroupEpisodeSeedPassInput) (*UsageGroupEpisodeSeedPassResult, error)

	// GetUsageGroupSeedEpisode returns an episode by ID or ErrNotFound.
	GetUsageGroupSeedEpisode(ctx context.Context, episodeID string) (*UsageGroupSeedEpisode, error)

	// GetOpenUsageGroupChargingEpisode returns the currently open episode
	// (ended_at IS NULL) for groupID, or ErrNotFound.
	GetOpenUsageGroupChargingEpisode(ctx context.Context, groupID string) (*UsageGroupSeedEpisode, error)

	// ListIncompleteUsageGroupSeedEpisodes returns all non-finalized episodes
	// (finalized = false).
	ListIncompleteUsageGroupSeedEpisodes(ctx context.Context) ([]*UsageGroupSeedEpisode, error)

	// ListUsageGroupSeedEpisodesOverlapping returns all episodes for groupID
	// whose [seed_from_utc, cutoff_at) overlaps [windowStartUTC, windowEndUTC)
	// and whose member snapshot has been recorded.
	ListUsageGroupSeedEpisodesOverlapping(ctx context.Context, groupID string, windowStartUTC, windowEndUTC time.Time) ([]*UsageGroupSeedEpisode, error)

	// QueryGroupMemberUsageBreakdown aggregates per-member consumption in SQL
	// (GROUP BY billing_user_id) from usage_events over [windowStartUTC,
	// windowEndUTC) for (groupID, projectScopeID), covering both ingest-charged
	// events (groupID in charged_group_ids) and pre-activation seeded events
	// from the overlapping episodes (each event counted at most once).
	QueryGroupMemberUsageBreakdown(ctx context.Context, groupID, projectScopeID string, episodes []*UsageGroupSeedEpisode, windowStartUTC, windowEndUTC time.Time) ([]UsageGroupMemberBreakdown, error)

	// SumUsageScopeCounterWindowByPrefix returns a map of counterScopeID ->
	// UsageBudgetCounterSum from usage_scope_counters_daily for scopeKind over
	// [fromDayUTC, toDayUTC) whose scope_id starts with scopeIDPrefix.
	SumUsageScopeCounterWindowByPrefix(ctx context.Context, scopeKind, scopeIDPrefix string, fromDayUTC, toDayUTC time.Time) (map[string]UsageBudgetCounterSum, error)

	// GetUsageBudgetState returns the usage_budget_state row for key, or
	// ErrNotFound if no row exists yet.
	GetUsageBudgetState(ctx context.Context, key UsageBudgetStateKey) (*UsageBudgetState, error)

	// GetUsageBudgetStateByID returns the usage_budget_state row with the given
	// UUID, or ErrNotFound if no such row exists.
	GetUsageBudgetStateByID(ctx context.Context, id string) (*UsageBudgetState, error)

	// ListUsageBudgetStatesForScope returns all usage_budget_state rows for
	// (scopeKind, scopeID, projectScopeID) whose window is active at activeAt
	// (window_start_utc <= activeAt < window_end_utc).
	ListUsageBudgetStatesForScope(ctx context.Context, scopeKind, scopeID, projectScopeID string, activeAt time.Time) ([]*UsageBudgetState, error)

	// ListOpenUsageBudgetStatesByLimit returns up to limit open-window
	// usage_budget_state rows (window_end_utc > activeAt) for limitDefinitionID,
	// keyset-paginated by id > afterID (when afterID is non-empty) and ordered
	// by id ASC. When projectID is non-empty, only rows belonging to that
	// project are returned ((scope_kind = "project" AND scope_id = projectID)
	// OR (scope_kind IN ("user_project", "group") AND project_scope_id = projectID)).
	// When limit <= 0, no explicit cap is applied.
	ListOpenUsageBudgetStatesByLimit(ctx context.Context, limitDefinitionID string, activeAt time.Time, projectID, afterID string, limit int) ([]*UsageBudgetState, error)

	// ListOpenUsageBudgetStatesForUser returns all open-window
	// usage_budget_state rows (window_end_utc > activeAt) for userID across
	// scope_kind IN ("user", "user_project"), ordered by window_start_utc ASC,
	// id ASC.
	ListOpenUsageBudgetStatesForUser(ctx context.Context, userID string, activeAt time.Time) ([]*UsageBudgetState, error)

	// CreateUsageBudgetState inserts a new usage_budget_state row with
	// state_version = 1 (or st.StateVersion if >= 1). Returns ErrAlreadyExists
	// if a row with the same composite key already exists.
	CreateUsageBudgetState(ctx context.Context, st *UsageBudgetState) (*UsageBudgetState, error)

	// CompareAndSwapUsageBudgetState updates an existing usage_budget_state row
	// only if its stored state_version equals expectedVersion, atomically
	// incrementing state_version by 1. Returns ErrBudgetStateConflict if 0 rows
	// were updated (version mismatch or row missing).
	CompareAndSwapUsageBudgetState(ctx context.Context, expectedVersion int64, next *UsageBudgetState) (*UsageBudgetState, error)

	// CountOpenUsageBudgetStates returns counts of open-window
	// usage_budget_state rows (window_start_utc <= activeAt < window_end_utc)
	// grouped by (limit_name, scope_kind, state) for the scion_hub_budget_state
	// OTel gauge (D11).
	CountOpenUsageBudgetStates(ctx context.Context, activeAt time.Time) ([]UsageBudgetStateCount, error)

	// GetCurrentQuotaWeights reads the committed Hub-wide weighted quota
	// schedule pointed to by quota_weight_head. If the singleton head has not
	// been seeded yet, atomically seeds revision 1 with starter weights via a
	// unique insert in a transaction.
	GetCurrentQuotaWeights(ctx context.Context) (*QuotaWeightRevision, error)

	// UpdateQuotaWeightsCAS validates that all four weights are in
	// [MinQuotaWeightMillis, MaxQuotaWeightMillis], atomically compare-and-swaps
	// quota_weight_head from expectedRevision to expectedRevision+1, and inserts
	// the new immutable revision row. Returns ErrVersionConflict if
	// expectedRevision is stale or ErrInvalidInput if any weight is out of range.
	UpdateQuotaWeightsCAS(ctx context.Context, expectedRevision int64, input, output, cacheRead, cacheWrite int64, createdBy string) (*QuotaWeightRevision, error)

	// SumQuotaUsageWindow sums quota_usage_daily rows for exact
	// (scopeKind, scopeID, projectScopeID) over [startUTC, endUTC) UTC days
	// using saturating int64 arithmetic, joining quota_weight_revisions for
	// per-revision subtotals ordered by weight_revision ASC.
	SumQuotaUsageWindow(ctx context.Context, scopeKind, scopeID, projectScopeID string, startUTC, endUTC time.Time) (*QuotaUsageWindowSum, error)

	// SumQuotaUsageWindowBatch batches multiple SumQuotaUsageWindow lookups
	// into O(1) store queries (one quota_usage_daily query + one
	// quota_weight_revisions query), returning one QuotaUsageWindowSum per
	// distinct key.
	SumQuotaUsageWindowBatch(ctx context.Context, keys []QuotaUsageWindowKey) (map[QuotaUsageWindowKey]*QuotaUsageWindowSum, error)

	// SweepQuotaUsageDaily deletes up to limit closed quota_usage_daily rows
	// strictly older than cutoffDayUTC (day_utc < utcDayStart(cutoffDayUTC)).
	SweepQuotaUsageDaily(ctx context.Context, cutoffDayUTC time.Time, limit int) (int64, error)

	// RecordQuotaPoolObservationStart atomically records or preserves an active
	// observation episode for (groupID, projectScopeID, windowKind). If no row
	// exists, inserts with started_at=now, ended_at=nil, had_gap=false. If an
	// active row exists (ended_at == nil), preserves started_at unchanged so cap
	// edits never reset observation. If a previous episode ended (ended_at != nil),
	// starts a fresh episode with started_at=now, ended_at=nil, had_gap=true.
	RecordQuotaPoolObservationStart(ctx context.Context, groupID, projectScopeID, windowKind string, now time.Time) (*QuotaPoolObservation, error)

	// EndQuotaPoolObservation sets ended_at=now on an active observation episode
	// (ended_at IS NULL) for (groupID, projectScopeID, windowKind). Never touches
	// quota_usage_daily.
	EndQuotaPoolObservation(ctx context.Context, groupID, projectScopeID, windowKind string, now time.Time) error

	// GetQuotaPoolObservation returns the observation record for
	// (groupID, projectScopeID, windowKind), or ErrNotFound if never observed.
	GetQuotaPoolObservation(ctx context.Context, groupID, projectScopeID, windowKind string) (*QuotaPoolObservation, error)

	// ListQuotaPoolObservations returns all observation records for the given
	// group IDs in a single query.
	ListQuotaPoolObservations(ctx context.Context, groupIDs []string) ([]*QuotaPoolObservation, error)
}
