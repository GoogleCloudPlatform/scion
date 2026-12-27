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
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// EvalMode selects between live dispatcher evaluation and side-effect-free
// dry-run simulation (test-events-and-simulate-design §3.1).
type EvalMode string

const (
	EvalLive   EvalMode = "live"
	EvalDryRun EvalMode = "dry_run"
)

// Closed CandidateTrace.Outcome values (test-events-and-simulate-design §3.1).
const (
	CandidateOutcomeMatched      = "matched"
	CandidateOutcomeNoMatch      = "no_match"
	CandidateOutcomeSkipped      = "skipped"
	CandidateOutcomeUndetermined = "undetermined"
)

// Closed CandidateTrace.Reason values (test-events-and-simulate-design §3.1).
const (
	CandidateReasonTypes                  = "types"
	CandidateReasonElementFalse           = "element_false"
	CandidateReasonUncertain              = "uncertain"
	CandidateReasonFailed                 = "failed"
	CandidateReasonBudget                 = "budget"
	CandidateReasonPaused                 = "paused"
	CandidateReasonNotEvaluated           = "not_evaluated"
	CandidateReasonSourceUnauthorized     = "source_unauthorized"
	CandidateReasonSourceMismatch         = "source_mismatch"
	CandidateReasonCorruptActions         = "corrupt_actions"
	CandidateReasonAgentNotAllowed        = AuditReasonAgentNotAllowed
	CandidateReasonInitiatorNotAuthorized = AuditReasonInitiatorNotAuthorized
	CandidateReasonSourceKindDisabled     = "source_kind_disabled"
	CandidateReasonAgentMessagesExcluded  = "agent_messages_excluded"
	CandidateReasonDirectExcluded         = "direct_excluded"
	CandidateReasonSelfCause              = "self_cause"
)

type authoringActionsOnlyReactKey struct{}

// WithAuthoringActionsOnlyReact annotates ctx with whether the trigger being
// authored has normalized actions that are exclusively `react`.
func WithAuthoringActionsOnlyReact(ctx context.Context, reactOnly bool) context.Context {
	return context.WithValue(ctx, authoringActionsOnlyReactKey{}, reactOnly)
}

// AuthoringActionsOnlyReact reports whether ctx was annotated with
// react-only authoring actions.
func AuthoringActionsOnlyReact(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(authoringActionsOnlyReactKey{}).(bool)
	return v
}

// DirectChatEventExcluded reports whether tr must not match ev because ev is
// a direct (1:1 DM) chat event and tr is not a user-initiated react-only
// trigger. Decided strictly from the trigger row and the hub-written
// conversation_kind attribute, never from facts.
func DirectChatEventExcluded(tr *store.Trigger, ev *hubfire.FireEvent) bool {
	if ev == nil || ev.SourceKind != store.TriggerSourceKindChat {
		return false
	}
	if strings.TrimSpace(ev.Attributes["conversation_kind"]) != "direct" {
		return false
	}
	if tr == nil || tr.InitiatorPrincipalKind != store.DelegationPrincipalUser {
		return true
	}
	actions, err := Actions(*tr)
	if err != nil || len(actions) == 0 {
		return true
	}
	for _, a := range actions {
		if a.Type != store.TriggerActionReact {
			return true
		}
	}
	return false
}

// ErrFireSelfCause is the content-free skip reason stored on trigger_fires rows
// when a trigger is skipped because its own fire caused the lifecycle event
// (ptone/scion#8606 D3).
const ErrFireSelfCause = "event caused by this trigger"

// Closed CandidateSubjectTrace.Preview values.
const (
	SubjectPreviewFree    = "free"
	SubjectPreviewBusy    = "busy"
	SubjectPreviewReuse   = "reuse"
	SubjectPreviewUnknown = "unknown"
)

// Closed CandidateActionTrace Validate and Authority values.
const (
	ActionCheckOK      = "ok"
	ActionCheckFailed  = "failed"
	ActionCheckRefused = "refused"
	ActionCheckSkipped = "skipped"
	ActionCheckUnknown = "unknown"
)

// Closed CandidateLimitsTrace values.
const (
	LimitPreviewOK        = "ok"
	LimitPreviewWouldSkip = "would_skip"
	LimitPreviewUnknown   = "unknown"
)

// Closed EvalResult.EnrichmentStatus values (test-events-and-simulate-design rev 1.1 §9).
const (
	EnrichmentStatusStored        = "stored"
	EnrichmentStatusRun           = "run"
	EnrichmentStatusFailed        = "failed"
	EnrichmentStatusSkippedBudget = "skipped(budget)"
)

// FireEventFromStored converts a stored store.TriggerEvent into a
// hubfire.FireEvent with an optional FireTriggerRef attached.
func FireEventFromStored(ev *store.TriggerEvent, tr *hubfire.FireTriggerRef) *hubfire.FireEvent {
	if ev == nil {
		return nil
	}
	var rawPayload []byte
	if ev.Payload != "" {
		rawPayload = []byte(ev.Payload)
	}
	var rawFacts []byte
	if ev.Facts != "" {
		rawFacts = []byte(ev.Facts)
	}
	return &hubfire.FireEvent{
		ID:            ev.ID,
		ProjectID:     ev.ProjectID,
		SourceKind:    ev.SourceKind,
		SourceID:      ev.SourceID,
		Type:          ev.Type,
		Subject:       ev.Subject,
		OccurredAt:    ev.OccurredAt,
		ReceivedAt:    ev.ReceivedAt,
		Attributes:    ev.Attributes,
		Lists:         ev.Lists,
		Payload:       rawPayload,
		PayloadBytes:  ev.PayloadBytes,
		PayloadRef:    ev.PayloadRef,
		FactsJSON:     rawFacts,
		MaxFactsBytes: store.MaxTriggerEventFactsBytes,
		Origin:        ev.Origin,
		Trigger:       tr,
	}
}

// CandidateTriggerRef identifies one candidate trigger in a CandidateTrace.
type CandidateTriggerRef struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	Revision       int        `json:"revision"`
	Status         string     `json:"status"`
	CreatedAt      time.Time  `json:"-"`
	UpdatedAt      time.Time  `json:"-"`
	RulesUpdatedAt *time.Time `json:"-"`
}

// CandidateTypesResult reports whether match_types prefiltering matched the event type.
type CandidateTypesResult struct {
	Match bool `json:"match"`
}

// CandidateSubjectTrace reports the derived fire subject and subject-policy
// preview for a matched candidate. Value is omitted when includeValues is false.
type CandidateSubjectTrace struct {
	Value   string `json:"value,omitempty"`
	Mode    string `json:"mode,omitempty"`
	Preview string `json:"preview,omitempty"`
	AgentID string `json:"agent_id,omitempty"`
}

// CandidateActionTrace reports per-action validation and recorded-authority
// checks for a matched candidate in dry-run mode.
type CandidateActionTrace struct {
	Index     int    `json:"index"`
	Type      string `json:"type"`
	Validate  string `json:"validate"`
	Authority string `json:"authority,omitempty"`
	Note      string `json:"note,omitempty"`
}

// CandidateLimitsTrace reports read-only rate and concurrency limit previews
// for a matched candidate in dry-run mode.
type CandidateLimitsTrace struct {
	Rate        string `json:"rate,omitempty"`
	Concurrency string `json:"concurrency,omitempty"`
}

// CandidateTrace is the superset of the persisted content-free rule_trace
// produced for each candidate trigger evaluated against an event
// (test-events-and-simulate-design §3.1).
type CandidateTrace struct {
	Trigger        CandidateTriggerRef            `json:"trigger"`
	Types          CandidateTypesResult           `json:"types"`
	Elements       []triggerrule.RuleTraceElement `json:"elements,omitempty"`
	Unexecuted     []int                          `json:"unexecuted,omitempty"`
	MatchedThrough string                         `json:"matched_through"`
	DecidedDialect string                         `json:"decided_dialect,omitempty"`
	Outcome        string                         `json:"outcome"`
	Reason         string                         `json:"reason,omitempty"`
	Subject        *CandidateSubjectTrace         `json:"subject,omitempty"`
	Actions        []CandidateActionTrace         `json:"actions,omitempty"`
	Limits         *CandidateLimitsTrace          `json:"limits,omitempty"`

	// Live-dispatcher handoff fields (never serialized to JSON).
	TriggerObj            *store.Trigger          `json:"-"`
	RuleTraceJSON         string                  `json:"-"`
	MatchResult           triggerrule.MatchResult `json:"-"`
	RuleTrace             triggerrule.RuleTrace   `json:"-"`
	EvalErr               error                   `json:"-"`
	SkipReason            string                  `json:"-"`
	AuditReason           string                  `json:"-"`
	FireSubject           string                  `json:"-"`
	ResolvedActs          []store.TriggerAction   `json:"-"`
	SourceRefused         bool                    `json:"-"`
	RefusedByAuthority    bool                    `json:"-"`
	CountAsMatch          bool                    `json:"-"`
	HasSystemOne          bool                    `json:"-"`
	RuleProposalsSnapshot bool                    `json:"-"`
}

// ActionPreviewer validates a matched trigger action and checks the trigger's
// recorded authority without firing or mutating state (dry-run only).
type ActionPreviewer interface {
	PreviewAction(ctx context.Context, tr *store.Trigger, actionIdx int, act store.TriggerAction, ev *hubfire.FireEvent) CandidateActionTrace
}

// LimitsPreviewer checks per-trigger rate and concurrency limits read-only
// without taking locks, writing rate decisions, or emitting notifications.
type LimitsPreviewer interface {
	PreviewLimits(ctx context.Context, tr *store.Trigger, actions []store.TriggerAction) *CandidateLimitsTrace
}

// EvalInput carries the event, candidate triggers, budgets, and evaluation mode
// for Evaluate.
type EvalInput struct {
	Event         *hubfire.FireEvent
	StoredEvent   *store.TriggerEvent // optional; used by SourceAuthorizer and stale-event replay check
	Triggers      []*store.Trigger
	Budget        time.Duration
	CompileBudget time.Duration
	Mode          EvalMode
	IncludeValues bool // dry run only: when false, CandidateTrace omits subject values
}

// EvalDeps supplies dependencies and optional live-mode hooks to Evaluate.
//
// Security invariant (dry-run side-effect-free):
// When EvalInput.Mode == EvalDryRun, Evaluate NEVER inserts or updates events,
// NEVER claims/finishes/records fires, NEVER writes or lazily releases subject
// claims (uses ReadOnlySubjectClaims.PeekLive), NEVER enqueues queue items,
// NEVER invokes Core.Fire, and NEVER compiles or evaluates System One / IO
// dialects (triggerrule.WithDryRun).
type EvalDeps struct {
	Rules                    *triggerrule.Rules
	Store                    store.TriggerStore
	SubjectClaims            SubjectClaims
	SourcePolicy             *SourceKindPolicy
	Experiment               func(name string) bool
	SourceAuthorizer         SourceAuthorizer
	SourceEnricher           SourceEnricher
	RecordedAuthorityChecker RecordedAuthorityChecker
	PreFireRefuser           PreFireRefuser
	ActionPreviewer          ActionPreviewer
	LimitsPreviewer          LimitsPreviewer
	Logger                   *slog.Logger
	Now                      func() time.Time
	// RuleNow is a test-only clock override for ruleengine eval/compile timing.
	// Production callers must leave RuleNow nil so ruleengine measures real
	// monotonic wall-clock elapsed time against context deadlines.
	RuleNow func() time.Time

	// Live-mode callbacks (ignored in EvalDryRun).
	OnBeforeIO    func(ctx context.Context) error
	OnEnriched    func(ctx context.Context, attrs map[string]string, lists map[string][]string) error
	OnRuleEval    func(ctx context.Context, dialect, class string, elapsed time.Duration)
	OnCompileMiss func(dialect string)
}

// EvalResult holds the per-candidate traces, total rule budget spent, the
// (possibly in-memory enriched) event, and the content-free enrichment outcome
// from Evaluate.
type EvalResult struct {
	Candidates         []CandidateTrace
	BudgetUsed         time.Duration
	EnrichedEvent      *hubfire.FireEvent
	EnrichmentStatus   string
	SourceKindDisabled bool
}

func isSourceKindPolicyEnabled(ctx context.Context, policy SourceKindPolicy, experiment func(string) bool) bool {
	if policy.Enabled != nil {
		return policy.Enabled(ctx)
	}
	if experiment != nil {
		return policy.CheckExperiments(experiment)
	}
	return true
}

// Evaluate runs the trigger dispatcher's per-event decision logic over
// in.Triggers with no side effects of its own: no fire rows, no claims written,
// no enqueue, no action Fire, no counters.
//
// In EvalLive mode, the Dispatcher passes OnBeforeIO (lease renewal),
// OnEnriched (persisting enriched event attributes), OnRuleEval, and
// OnCompileMiss, and then performs its side effects per candidate unchanged.
// In EvalDryRun mode, foreign/IO dialects (such as system_one) report
// "not_evaluated" without invoking the dialect, subject claims are peeked
// read-only, and action validation/authority/limits are previewed without firing.
func Evaluate(ctx context.Context, in EvalInput, deps EvalDeps) (EvalResult, error) {
	if in.Event == nil {
		return EvalResult{}, errors.New("trigger: evaluate requires Event")
	}
	mode := in.Mode
	if mode == "" {
		mode = EvalDryRun
	}
	isDryRun := mode == EvalDryRun

	ruleBudget := in.Budget
	if ruleBudget <= 0 {
		ruleBudget = DefaultEventRuleBudget
	}
	compileBudget := in.CompileBudget
	if compileBudget <= 0 {
		compileBudget = DefaultEventCompileBudget
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}

	// Work on a shallow copy of the event so in-memory enrichment never mutates
	// the caller's struct unexpectedly.
	baseEvent := *in.Event
	if in.Event.Attributes != nil {
		baseEvent.Attributes = maps.Clone(in.Event.Attributes)
	}
	if in.Event.Lists != nil {
		baseEvent.Lists = cloneStringListMap(in.Event.Lists)
	}

	storedEv := in.StoredEvent
	if storedEv == nil {
		storedEv = &store.TriggerEvent{
			ID:           baseEvent.ID,
			ProjectID:    baseEvent.ProjectID,
			SourceKind:   baseEvent.SourceKind,
			SourceID:     baseEvent.SourceID,
			Type:         baseEvent.Type,
			Subject:      baseEvent.Subject,
			OccurredAt:   baseEvent.OccurredAt,
			ReceivedAt:   baseEvent.ReceivedAt,
			Attributes:   baseEvent.Attributes,
			Lists:        baseEvent.Lists,
			Payload:      string(baseEvent.Payload),
			PayloadBytes: baseEvent.PayloadBytes,
			PayloadRef:   baseEvent.PayloadRef,
			Facts:        string(baseEvent.FactsJSON),
			Origin:       baseEvent.Origin,
		}
	}

	var sourcePolicy SourceKindPolicy
	if deps.SourcePolicy != nil {
		sourcePolicy = *deps.SourcePolicy
	} else {
		p, ok := LookupSourceKind(baseEvent.SourceKind)
		if !ok {
			if !isDryRun {
				logger.Warn("trigger: unregistered source kind",
					"sourceKind", baseEvent.SourceKind, "eventID", baseEvent.ID, "projectID", baseEvent.ProjectID)
			}
			return EvalResult{
				EnrichedEvent: &baseEvent,
			}, errors.New("trigger: unregistered source kind")
		}
		sourcePolicy = p
	}

	// D-R parity with live HandleItem: when the source kind's policy gate is
	// off in dry run, skip every candidate with source_kind_disabled without
	// running association auth, enrichment, rule evaluation, or action preview.
	if isDryRun && !isSourceKindPolicyEnabled(ctx, sourcePolicy, deps.Experiment) {
		results := make([]CandidateTrace, 0, len(in.Triggers))
		for _, tr := range in.Triggers {
			if tr == nil {
				continue
			}
			results = append(results, CandidateTrace{
				Trigger: CandidateTriggerRef{
					ID:             tr.ID,
					Name:           tr.Name,
					Revision:       tr.AuthorizationRevision,
					Status:         tr.Status,
					CreatedAt:      tr.CreatedAt,
					UpdatedAt:      tr.UpdatedAt,
					RulesUpdatedAt: tr.RulesUpdatedAt,
				},
				Outcome:        CandidateOutcomeSkipped,
				Reason:         CandidateReasonSourceKindDisabled,
				MatchedThrough: "0/0",
				TriggerObj:     tr,
			})
		}
		return EvalResult{
			Candidates:         results,
			EnrichedEvent:      &baseEvent,
			SourceKindDisabled: true,
		}, nil
	}

	budget := ruleengine.NewBudgetTracker(ruleBudget)
	// SEC-3b2-01: separate per-event compile budget charged only on cache misses
	// (never charged to eval budget, preserving F2).
	compileTracker := ruleengine.NewBudgetTracker(compileBudget)

	var onCompileMiss func(string)
	if !isDryRun && deps.OnCompileMiss != nil {
		onCompileMiss = deps.OnCompileMiss
	}

	recordRuleEval := func(dialect, class string, elapsed time.Duration) {
		if !isDryRun && deps.OnRuleEval != nil {
			deps.OnRuleEval(ctx, dialect, class, elapsed)
		}
	}

	var (
		sourceAuthChecked bool
		sourceAuthorized  bool
		enrichmentChecked bool
		enrichmentStatus  string
		webhookEPChecked  bool
		webhookEP         *store.WebhookEndpoint
		baseActBuilt      bool
		soInputBuilt      bool
		soInput           systemone.Input
		baseAct           triggerrule.Activation
		actErr            error
	)

	// Snapshot hub.rule_proposals once per fire (ptone/scion#10466, arch item 3)
	// so the action-time re-check is never wider than pre-evaluation.
	ruleProposalsOn := deps.Experiment != nil && deps.Experiment(experiments.RuleProposals)

	results := make([]CandidateTrace, 0, len(in.Triggers))

	for _, tr := range in.Triggers {
		if tr == nil {
			continue
		}
		if ctx.Err() != nil {
			return EvalResult{
				Candidates:    results,
				BudgetUsed:    budget.Spent(),
				EnrichedEvent: &baseEvent,
			}, errors.New("trigger: event handler canceled")
		}

		cand := CandidateTrace{
			Trigger: CandidateTriggerRef{
				ID:             tr.ID,
				Name:           tr.Name,
				Revision:       tr.AuthorizationRevision,
				Status:         tr.Status,
				CreatedAt:      tr.CreatedAt,
				UpdatedAt:      tr.UpdatedAt,
				RulesUpdatedAt: tr.RulesUpdatedAt,
			},
			MatchedThrough: "0/0",
			TriggerObj:     tr,
		}

		// O4: in dry run, skip any candidate whose source does not match the event's source
		// (e.g. an explicit triggerIds entry for a different endpoint or source kind).
		if isDryRun && !triggerMatchesEventSource(tr, &baseEvent, sourcePolicy) {
			cand.Outcome = CandidateOutcomeSkipped
			cand.Reason = CandidateReasonSourceMismatch
			results = append(results, cand)
			continue
		}

		typeStart := nowFn()
		matched := triggerrule.MatchTypes(tr.MatchTypes, baseEvent.Type)
		budget.Charge(max(nowFn().Sub(typeStart), time.Duration(0)))
		cand.Types = CandidateTypesResult{Match: matched}

		if tr.Status != "" && tr.Status != store.TriggerStatusActive {
			cand.Outcome = CandidateOutcomeSkipped
			cand.Reason = CandidateReasonPaused
			results = append(results, cand)
			continue
		}

		if !matched {
			cand.Outcome = CandidateOutcomeNoMatch
			cand.Reason = CandidateReasonTypes
			results = append(results, cand)
			continue
		}

		// R4-1 (convtrig_agent_msgs = opt_in) + sec10048 L1 + R4-2 arch-go-v1 pin (c):
		// user and hub-verified bridge chat events match by default; agent-origin
		// and any empty/unknown Origin (fail closed) are excluded unless the trigger
		// explicitly opted in via include_agent_messages. Decided strictly from
		// principal-derived Origin (never from facts).
		if baseEvent.SourceKind == store.TriggerSourceKindChat && baseEvent.Origin != "user" && baseEvent.Origin != "bridge" && !tr.IncludeAgentMessages {
			cand.Outcome = CandidateOutcomeNoMatch
			cand.Reason = CandidateReasonAgentMessagesExcluded
			results = append(results, cand)
			continue
		}

		// Direct-conversation chat events are candidates only for user-initiated
		// triggers whose normalized actions are exclusively react. Decided strictly
		// from the trigger row and hub-written conversation_kind attribute, never
		// from facts. Returns NoMatch (zero trigger_fires rows) before SourceAuthorizer.
		if DirectChatEventExcluded(tr, &baseEvent) {
			cand.Outcome = CandidateOutcomeNoMatch
			cand.Reason = CandidateReasonDirectExcluded
			results = append(results, cand)
			continue
		}

		// Loop protection (ptone/scion#8606 D3, C4): a trigger never fires on an
		// event whose cause_trigger_id matches its own ID. Skipped before
		// SourceAuthorizer, enrichment, and rule evaluation as a neutral outcome.
		if causeTriggerID := strings.TrimSpace(baseEvent.Attributes["cause_trigger_id"]); causeTriggerID != "" && causeTriggerID == tr.ID {
			cand.Outcome = CandidateOutcomeSkipped
			cand.Reason = CandidateReasonSelfCause
			cand.FireSubject = deriveFireSubject(baseEvent.Subject)
			cand.SkipReason = ErrFireSelfCause
			cand.AuditReason = CandidateReasonSelfCause
			results = append(results, cand)
			continue
		}

		// Before any enrichment, rule evaluation, or fire on a source kind that
		// requires association authorization, verify once per event that the
		// project's source association is authorized now.
		if sourcePolicy.RequiresAssociationAuth {
			if !sourceAuthChecked {
				if !isDryRun && deps.OnBeforeIO != nil {
					if lErr := deps.OnBeforeIO(ctx); lErr != nil {
						return EvalResult{
							Candidates:    results,
							BudgetUsed:    budget.Spent(),
							EnrichedEvent: &baseEvent,
						}, lErr
					}
				}
				sourceAuthChecked = true
				if deps.SourceAuthorizer == nil {
					if !isDryRun {
						logger.Error("trigger: core does not implement SourceAuthorizer for event",
							"sourceKind", baseEvent.SourceKind, "eventID", baseEvent.ID, "projectID", baseEvent.ProjectID, "sourceID", baseEvent.SourceID)
						return EvalResult{
							Candidates:    results,
							BudgetUsed:    budget.Spent(),
							EnrichedEvent: &baseEvent,
						}, errors.New("trigger: source authorizer unavailable")
					}
					sourceAuthorized = false
				} else {
					var saErr error
					sourceAuthorized, saErr = deps.SourceAuthorizer.AuthorizeEventSource(ctx, storedEv)
					if saErr != nil {
						if !isDryRun {
							logger.Warn("trigger: failed to authorize event source",
								"sourceKind", baseEvent.SourceKind, "eventID", baseEvent.ID, "projectID", baseEvent.ProjectID, "sourceID", baseEvent.SourceID, "error", saErr)
						}
						return EvalResult{
							Candidates:    results,
							BudgetUsed:    budget.Spent(),
							EnrichedEvent: &baseEvent,
						}, errors.New("trigger: authorize event source failed")
					}
				}
			}
			if !sourceAuthorized {
				cand.SourceRefused = true
				cand.Outcome = CandidateOutcomeSkipped
				cand.Reason = CandidateReasonSourceUnauthorized
				cand.FireSubject = deriveFireSubject(baseEvent.Subject)
				cand.SkipReason = ErrFireSourceAssociationUnauthorized
				cand.AuditReason = "source_association_unauthorized"
				results = append(results, cand)
				continue
			}
		}

		// Stage 3 §5.5: consult optional SourceEnricher once per event after
		// MatchTypes prefiltering and AuthorizeEventSource succeed.
		// In EvalLive, OnEnriched persists updated attributes/lists on the event
		// row BEFORE any rule is evaluated. In EvalDryRun, enrichment stays in
		// memory only (never written to the store).
		if !enrichmentChecked {
			enrichmentChecked = true
			if deps.SourceEnricher != nil && deps.SourceEnricher.NeedsEnrichment(&baseEvent) {
				if !isDryRun && deps.OnBeforeIO != nil {
					if lErr := deps.OnBeforeIO(ctx); lErr != nil {
						return EvalResult{
							Candidates:       results,
							BudgetUsed:       budget.Spent(),
							EnrichedEvent:    &baseEvent,
							EnrichmentStatus: enrichmentStatus,
						}, lErr
					}
				}
				enrichedAttrs, enrichedLists, enrichErr := deps.SourceEnricher.Enrich(ctx, &baseEvent)
				if ctx.Err() != nil {
					return EvalResult{
						Candidates:       results,
						BudgetUsed:       budget.Spent(),
						EnrichedEvent:    &baseEvent,
						EnrichmentStatus: enrichmentStatus,
					}, errors.New("trigger: event handler canceled")
				}
				if enrichErr != nil {
					if errors.Is(enrichErr, context.DeadlineExceeded) {
						enrichmentStatus = EnrichmentStatusSkippedBudget
					} else {
						enrichmentStatus = EnrichmentStatusFailed
					}
					if !isDryRun {
						logger.Warn("trigger: source enrichment failed",
							"eventID", baseEvent.ID, "projectID", baseEvent.ProjectID, "sourceKind", baseEvent.SourceKind, "error", enrichErr)
					}
					if enrichedAttrs != nil {
						baseEvent.Attributes = enrichedAttrs
						if enrichedLists != nil {
							baseEvent.Lists = enrichedLists
						}
					} else {
						if baseEvent.Attributes == nil {
							baseEvent.Attributes = map[string]string{"enriched": "failed"}
						} else if _, already := baseEvent.Attributes["enriched"]; !already {
							updated := maps.Clone(baseEvent.Attributes)
							updated["enriched"] = "failed"
							baseEvent.Attributes = updated
						}
					}
				} else {
					enrichmentStatus = EnrichmentStatusRun
					if enrichedAttrs != nil {
						baseEvent.Attributes = enrichedAttrs
					}
					if enrichedLists != nil {
						baseEvent.Lists = enrichedLists
					}
				}
				if !isDryRun && deps.OnEnriched != nil {
					if uErr := deps.OnEnriched(ctx, baseEvent.Attributes, baseEvent.Lists); uErr != nil {
						return EvalResult{
							Candidates:       results,
							BudgetUsed:       budget.Spent(),
							EnrichedEvent:    &baseEvent,
							EnrichmentStatus: enrichmentStatus,
						}, uErr
					}
				}
			} else if baseEvent.Attributes["enriched"] != "" {
				enrichmentStatus = EnrichmentStatusStored
			}
		}

		// Parse payload JSON once per event via NewEventActivation (after any
		// enrichment has run) so every candidate trigger rule shares one parsed
		// activation and one aggregate per-event BudgetTracker (§6.3, F5).
		if !baseActBuilt {
			parseStart := nowFn()
			baseAct, actErr = triggerrule.NewEventActivation(baseEvent)
			budget.Charge(max(nowFn().Sub(parseStart), time.Duration(0)))
			baseActBuilt = true
		}

		// SEC-3b1rw-01: fail closed on corrupt stored match_rules before any fire.
		matchRules, normErr := MatchRules(*tr)
		if normErr != nil {
			remMs := budget.Remaining().Milliseconds()
			trace := triggerrule.RuleTrace{
				Elements: []triggerrule.RuleTraceElement{{
					Index:   1,
					Dialect: "unknown",
					Class:   triggerrule.MatchClassFailed,
					Reason:  triggerrule.MatchReasonCorruptRules,
				}},
				BudgetRemainingMs: &remMs,
			}
			traceStr := triggerrule.EncodeRuleTrace(trace)
			recordRuleEval("unknown", triggerrule.MatchClassFailed, 0)
			cand.Elements = trace.Elements
			cand.RuleTrace = trace
			cand.RuleTraceJSON = traceStr
			cand.Outcome = CandidateOutcomeSkipped
			cand.Reason = CandidateReasonFailed
			cand.FireSubject = deriveFireSubject(baseEvent.Subject)
			cand.SkipReason = ErrFireRuleEvaluationFailed
			cand.AuditReason = triggerrule.MatchReasonCorruptRules
			results = append(results, cand)
			continue
		}

		scope := celengine.CacheScope{
			Consumer:  triggerrule.ConsumerName,
			ProjectID: tr.ProjectID,
			ID:        tr.ID,
			Revision:  int64(tr.AuthorizationRevision),
		}
		trigRef := hubfire.FireTriggerRef{
			ID:                      tr.ID,
			Name:                    tr.Name,
			SubjectMode:             tr.SubjectMode,
			MaxFiresPerMinute:       tr.MaxFiresPerMinute,
			MaxConcurrentDispatches: tr.MaxConcurrentDispatches,
			MaxEventAgeSeconds:      tr.MaxEventAgeSeconds,
		}
		trigAct := baseAct.WithTrigger(trigRef)

		if sourcePolicy.AlwaysCheckRecordedAuthority {
			if deps.RecordedAuthorityChecker == nil {
				if isDryRun {
					cand.Outcome = CandidateOutcomeUndetermined
					cand.Reason = CandidateReasonFailed
					results = append(results, cand)
					continue
				}
				logger.Warn("trigger: recorded authority checker unavailable",
					"eventID", baseEvent.ID, "projectID", baseEvent.ProjectID, "triggerID", tr.ID)
				return EvalResult{
					Candidates:    results,
					BudgetUsed:    budget.Spent(),
					EnrichedEvent: &baseEvent,
				}, errors.New("trigger: recorded authority checker unavailable")
			}
			refusal, authErr := deps.RecordedAuthorityChecker.CheckRecordedAuthority(ctx, tr)
			if authErr != nil {
				if isDryRun {
					cand.Outcome = CandidateOutcomeUndetermined
					cand.Reason = CandidateReasonFailed
					results = append(results, cand)
					continue
				}
				logger.Warn("trigger: recorded authority check failed",
					"eventID", baseEvent.ID, "projectID", baseEvent.ProjectID, "triggerID", tr.ID, "error", authErr)
				return EvalResult{
					Candidates:    results,
					BudgetUsed:    budget.Spent(),
					EnrichedEvent: &baseEvent,
				}, errors.New("trigger: authority check failed")
			}
			if refusal != "" {
				cand.Outcome = CandidateOutcomeSkipped
				cand.Reason = CandidateReasonInitiatorNotAuthorized
				cand.RefusedByAuthority = true
				cand.CountAsMatch = true
				cand.FireSubject = deriveFireSubject(baseEvent.Subject)
				cand.SkipReason = refusal
				cand.AuditReason = AuditReasonInitiatorNotAuthorized
				results = append(results, cand)
				continue
			}
		}

		if len(matchRules) == 0 {
			if budget.Exhausted() {
				cand.Outcome = CandidateOutcomeSkipped
				cand.Reason = CandidateReasonBudget
				cand.FireSubject = deriveFireSubject(baseEvent.Subject)
				cand.SkipReason = ErrFireRuleBudgetExhausted
				cand.AuditReason = triggerrule.MatchReasonBudgetExhausted
				results = append(results, cand)
				continue
			}
		} else {
			if deps.Rules == nil || actErr != nil {
				firstDialect := triggerrule.SafeDialectName(matchRules[0].Dialect)
				remMs := budget.Remaining().Milliseconds()
				trace := triggerrule.RuleTrace{
					Elements: []triggerrule.RuleTraceElement{{
						Index:   1,
						Dialect: firstDialect,
						Class:   triggerrule.MatchClassFailed,
						Reason:  triggerrule.MatchReasonEvalFailed,
					}},
					BudgetRemainingMs: &remMs,
				}
				traceStr := triggerrule.EncodeRuleTrace(trace)
				recordRuleEval(firstDialect, triggerrule.MatchClassFailed, 0)
				cand.Elements = trace.Elements
				cand.MatchedThrough = fmt.Sprintf("1/%d", len(matchRules))
				cand.DecidedDialect = firstDialect
				cand.RuleTrace = trace
				cand.RuleTraceJSON = traceStr
				cand.Outcome = CandidateOutcomeSkipped
				cand.Reason = CandidateReasonFailed
				cand.FireSubject = deriveFireSubject(baseEvent.Subject)
				cand.SkipReason = ErrFireRuleEvaluationFailed
				cand.AuditReason = triggerrule.MatchReasonEvalFailed
				results = append(results, cand)
				continue
			}

			// D2 fire-time re-check under recorded principal: when hub.rule_proposals
			// is off, agent-authored triggers may not evaluate System One elements
			// (zero permission lookups, zero provider/credential I/O). When
			// hub.rule_proposals is on, fall through to RecordedAuthorityChecker
			// (M1) which verifies trigger.create + rule.author_direct before I/O.
			hasSystemOne := HasSystemOneMatchRule(matchRules)
			cand.HasSystemOne = hasSystemOne
			cand.RuleProposalsSnapshot = ruleProposalsOn
			if hasSystemOne && IsAgentInitiatedTrigger(tr) && !ruleProposalsOn {
				cand.Outcome = CandidateOutcomeSkipped
				cand.Reason = CandidateReasonAgentNotAllowed
				cand.RefusedByAuthority = true
				cand.FireSubject = deriveFireSubject(baseEvent.Subject)
				cand.SkipReason = ErrFireAgentSystemOneNotAllow
				cand.DecidedDialect = systemone.DialectName
				cand.AuditReason = AuditReasonAgentNotAllowed
				results = append(results, cand)
				continue
			}

			// M1: for System One-bearing triggers, re-verify the recorded user
			// authority before any model evaluation or egress (zero I/O on
			// refusal or transient lookup error). Runs in both EvalLive and
			// EvalDryRun; in EvalDryRun a checker error classifies this candidate
			// as undetermined/failed without aborting the remaining candidates.
			if hasSystemOne && !sourcePolicy.AlwaysCheckRecordedAuthority {
				if deps.RecordedAuthorityChecker == nil {
					if isDryRun {
						cand.Outcome = CandidateOutcomeUndetermined
						cand.Reason = CandidateReasonFailed
						cand.DecidedDialect = systemone.DialectName
						results = append(results, cand)
						continue
					}
					logger.Warn("trigger: recorded authority checker unavailable",
						"eventID", baseEvent.ID, "projectID", baseEvent.ProjectID, "triggerID", tr.ID)
					return EvalResult{
						Candidates:    results,
						BudgetUsed:    budget.Spent(),
						EnrichedEvent: &baseEvent,
					}, errors.New("trigger: recorded authority checker unavailable")
				}
				refusal, authErr := deps.RecordedAuthorityChecker.CheckRecordedAuthority(ctx, tr)
				if authErr != nil {
					if isDryRun {
						cand.Outcome = CandidateOutcomeUndetermined
						cand.Reason = CandidateReasonFailed
						cand.DecidedDialect = systemone.DialectName
						results = append(results, cand)
						continue
					}
					logger.Warn("trigger: recorded authority check failed",
						"eventID", baseEvent.ID, "projectID", baseEvent.ProjectID, "triggerID", tr.ID, "error", authErr)
					return EvalResult{
						Candidates:    results,
						BudgetUsed:    budget.Spent(),
						EnrichedEvent: &baseEvent,
					}, errors.New("trigger: authority check failed")
				}
				if refusal != "" {
					cand.Outcome = CandidateOutcomeSkipped
					cand.Reason = CandidateReasonInitiatorNotAuthorized
					cand.RefusedByAuthority = true
					cand.CountAsMatch = true
					cand.FireSubject = deriveFireSubject(baseEvent.Subject)
					cand.SkipReason = refusal
					cand.DecidedDialect = systemone.DialectName
					cand.AuditReason = AuditReasonInitiatorNotAuthorized
					results = append(results, cand)
					continue
				}
			}

			evalOpts := []triggerrule.EvalOption{
				triggerrule.WithBudget(budget),
				triggerrule.WithCompileBudget(compileTracker),
				triggerrule.WithCompileMissObserver(onCompileMiss),
				triggerrule.WithNow(deps.RuleNow),
				triggerrule.WithEvalSourceKind(tr.SourceKind),
			}
			if isDryRun {
				evalOpts = append(evalOpts, triggerrule.WithDryRun())
			} else if hasSystemOne {
				if !soInputBuilt {
					soInput = BuildSystemOneInput(baseEvent)
					soInputBuilt = true
				}
				evalOpts = append(evalOpts,
					triggerrule.WithPayload(BuildSystemOneRequest(soInput, tr)),
					triggerrule.WithEvalCompileContext(systemone.WithEvalCompile),
					triggerrule.WithErrorProvenance(SystemOneErrorProvenance),
				)
			}

			// SEC-3b1rw-01 & SEC-3b2-01: ALWAYS pass WithBudget(budget) and
			// WithCompileBudget(compileTracker) so evaluation and miss-compiles
			// are each bounded by their separate per-event trackers.
			res, trace, evalErr := deps.Rules.MatchAllWithTrace(
				ctx,
				scope,
				matchRules,
				trigAct,
				evalOpts...,
			)
			for _, el := range trace.Elements {
				recordRuleEval(el.Dialect, el.Class, el.Elapsed)
			}
			cand.Elements = trace.Elements
			cand.Unexecuted = trace.Unexecuted
			cand.MatchedThrough = fmt.Sprintf("%d/%d", res.Through, len(matchRules))
			cand.DecidedDialect = res.Dialect
			cand.MatchResult = res
			cand.RuleTrace = trace
			cand.RuleTraceJSON = triggerrule.EncodeRuleTrace(trace)
			cand.EvalErr = evalErr

			if evalErr != nil {
				skipReason, isSkip := triggerrule.SkipReason(evalErr)
				if !isSkip {
					if ctx.Err() != nil || res.Reason == celengine.ReasonCanceled {
						return EvalResult{
							Candidates:    results,
							BudgetUsed:    budget.Spent(),
							EnrichedEvent: &baseEvent,
						}, errors.New("trigger: event handler canceled")
					}
					skipReason = ErrFireRuleEvaluationFailed
				}
				var ce *celengine.CompileError
				if errors.As(evalErr, &ce) && !isDryRun {
					logger.Warn("trigger: stored match rule no longer compiles",
						"triggerID", tr.ID,
						"eventID", baseEvent.ID,
						"element", res.Through,
						"dialect", res.Dialect,
						"category", ce.Category,
					)
				}
				cand.Outcome = CandidateOutcomeSkipped
				cand.Reason = mapMatchClassToCandidateReason(res.Class)
				cand.FireSubject = deriveFireSubject(baseEvent.Subject)
				cand.SkipReason = skipReason
				cand.AuditReason = res.Reason
				results = append(results, cand)
				continue
			}

			if res.Class == triggerrule.MatchClassNotEvaluated {
				cand.Outcome = CandidateOutcomeUndetermined
				cand.Reason = CandidateReasonNotEvaluated
				results = append(results, cand)
				continue
			}

			if !res.Matched {
				cand.Outcome = CandidateOutcomeNoMatch
				cand.Reason = CandidateReasonElementFalse
				results = append(results, cand)
				continue
			}
		}

		// Derived subject_rule output applies to trigger_fires.subject and coalescing
		// only; FireEvent.Subject for the agent envelope keeps the hub-shaped source
		// event subject so sender-derived text stays inside external_payload framing
		// (stage1-design rev 8.34, ledger L23).
		fireSubject := deriveFireSubject(baseEvent.Subject)
		if strings.TrimSpace(tr.SubjectRule) != "" {
			if deps.Rules == nil || actErr != nil {
				if !isDryRun {
					logger.Warn("trigger subject_rule skipped; falling back to event subject",
						"trigger_id", tr.ID,
						"event_id", baseEvent.ID,
						"reason", "rule_engine_unavailable",
					)
				}
			} else {
				var subjectLogger *slog.Logger
				if !isDryRun {
					subjectLogger = logger
				}
				derived := deps.Rules.DeriveSubject(
					ctx,
					scope,
					triggerrule.Rule{Dialect: tr.SubjectDialect, Expr: tr.SubjectRule},
					trigAct,
					"",
					subjectLogger,
					triggerrule.WithBudget(budget),
					triggerrule.WithCompileBudget(compileTracker),
					triggerrule.WithCompileMissObserver(onCompileMiss),
					triggerrule.WithNow(deps.RuleNow),
				)
				if ctx.Err() != nil {
					return EvalResult{
						Candidates:    results,
						BudgetUsed:    budget.Spent(),
						EnrichedEvent: &baseEvent,
					}, errors.New("trigger: event handler canceled")
				}
				if derived != "" {
					fireSubject = derived
				}
			}
		}
		cand.FireSubject = fireSubject

		actions, actNormErr := Actions(*tr)
		if actNormErr != nil {
			cand.Outcome = CandidateOutcomeSkipped
			cand.Reason = CandidateReasonCorruptActions
			cand.SkipReason = ErrFireRuleEvaluationFailed
			cand.AuditReason = "corrupt_actions"
			results = append(results, cand)
			continue
		}
		cand.ResolvedActs = actions
		cand.Outcome = CandidateOutcomeMatched

		if isDryRun {
			cand.Subject = previewCandidateSubject(ctx, tr, actions, fireSubject, in.IncludeValues, deps, nowFn)
			cand.Actions = previewCandidateActions(ctx, tr, actions, &baseEvent, storedEv, deps, &webhookEPChecked, &webhookEP)
			if deps.LimitsPreviewer != nil {
				cand.Limits = deps.LimitsPreviewer.PreviewLimits(ctx, tr, actions)
			} else {
				// O5: missing LimitsPreviewer in dry run yields "unknown", never "ok".
				cand.Limits = &CandidateLimitsTrace{
					Rate:        LimitPreviewUnknown,
					Concurrency: LimitPreviewUnknown,
				}
			}
		}

		results = append(results, cand)
	}

	return EvalResult{
		Candidates:       results,
		BudgetUsed:       budget.Spent(),
		EnrichedEvent:    &baseEvent,
		EnrichmentStatus: enrichmentStatus,
	}, nil
}

func mapMatchClassToCandidateReason(class string) string {
	switch class {
	case triggerrule.MatchClassBudget:
		return CandidateReasonBudget
	case triggerrule.MatchClassUncertain:
		return CandidateReasonUncertain
	case triggerrule.MatchClassNotEvaluated:
		return CandidateReasonNotEvaluated
	case triggerrule.MatchClassFalse:
		return CandidateReasonElementFalse
	default:
		return CandidateReasonFailed
	}
}

// previewCandidateSubject inspects subject claim / live fire state read-only
// for dry-run simulation without ever writing or releasing a claim.
func previewCandidateSubject(
	ctx context.Context,
	tr *store.Trigger,
	actions []store.TriggerAction,
	fireSubject string,
	includeValues bool,
	deps EvalDeps,
	nowFn func() time.Time,
) *CandidateSubjectTrace {
	mode := tr.SubjectMode
	if mode == "" {
		mode = store.TriggerSubjectModeNew
	}
	sub := &CandidateSubjectTrace{
		Mode:    mode,
		Preview: SubjectPreviewFree,
	}
	if includeValues {
		sub.Value = fireSubject
	}

	if mode == store.TriggerSubjectModeNew || fireSubject == "" {
		return sub
	}

	if deps.SubjectClaims == nil {
		// Nit / G1: never report "free" when SubjectClaims is unavailable in dry run.
		sub.Preview = SubjectPreviewUnknown
		return sub
	}

	// Determine the primary action index to inspect for subject claims:
	// for reuse, reuse applies to dispatch_agent actions; for skip, check
	// the first action (index 0) or first dispatch_agent action.
	actionIdx := 0
	for i, a := range actions {
		if ActionIsDispatchClass(a) {
			actionIdx = i
			break
		}
	}

	now := nowFn().UTC()
	var (
		live      bool
		liveClaim *Claim
	)
	if deps.SubjectClaims != nil {
		ro, ok := deps.SubjectClaims.(ReadOnlySubjectClaims)
		if !ok {
			// G1 invariant: EvalDryRun MUST NEVER call SubjectClaims.Live (which may
			// lazily release terminal claims). Report "unknown" when PeekLive is absent.
			sub.Preview = SubjectPreviewUnknown
			return sub
		}
		if c, err := ro.PeekLive(ctx, tr.ID, actionIdx, fireSubject); err == nil && c != nil {
			live = true
			liveClaim = c
		}
		if !live && deps.Store != nil {
			if activeClaim, err := deps.Store.GetActiveTriggerSubjectClaim(ctx, tr.ID, actionIdx, fireSubject); err == nil &&
				activeClaim != nil && activeClaim.AgentID == "" && !activeClaim.ClaimedAt.Before(now.Add(-AbandonedClaimTTL)) {
				live = true
				liveClaim = activeClaim
			}
		}
	}
	if !live && deps.Store != nil {
		includeFiring := true
		if actionIdx < len(actions) && ActionIsDispatchClass(actions[actionIdx]) {
			includeFiring = false
		}
		if hasLiveFire, err := deps.Store.HasLiveTriggerFireForSubjectExcluding(ctx, tr.ID, actionIdx, fireSubject, "", includeFiring, now); err == nil && hasLiveFire {
			live = true
		}
	}

	if live {
		if liveClaim != nil && liveClaim.AgentID != "" {
			sub.AgentID = liveClaim.AgentID
		}
		if mode == store.TriggerSubjectModeReuse && liveClaim != nil && liveClaim.AgentID != "" {
			sub.Preview = SubjectPreviewReuse
		} else {
			sub.Preview = SubjectPreviewBusy
		}
	}
	return sub
}

func previewCandidateActions(
	ctx context.Context,
	tr *store.Trigger,
	actions []store.TriggerAction,
	baseEvent *hubfire.FireEvent,
	storedEv *store.TriggerEvent,
	deps EvalDeps,
	webhookEPChecked *bool,
	webhookEP **store.WebhookEndpoint,
) []CandidateActionTrace {
	out := make([]CandidateActionTrace, 0, len(actions))
	for actionIdx, act := range actions {
		// Stale event pre-fire guard (Stage 3 §4.4).
		if ActionSubjectToPreFireGuards(act) && baseEvent.Attributes["stale"] == "true" {
			replayProtected, rpErr := checkEventSourceReplayProtected(ctx, deps.Store, storedEv, webhookEPChecked, webhookEP)
			if rpErr == nil && replayProtected {
				out = append(out, CandidateActionTrace{
					Index:     actionIdx,
					Type:      act.Type,
					Validate:  ActionCheckOK,
					Authority: ActionCheckRefused,
					Note:      ErrFireStaleEvent,
				})
				continue
			}
		}

		// Source-specific pre-fire refusal guard (e.g. GitHub own-App bot guard).
		if ActionSubjectToPreFireGuards(act) && deps.PreFireRefuser == nil {
			// O5: missing PreFireRefuser in dry run yields "unknown", never "ok".
			out = append(out, CandidateActionTrace{
				Index:     actionIdx,
				Type:      act.Type,
				Validate:  ActionCheckUnknown,
				Authority: ActionCheckUnknown,
				Note:      "pre-fire guard checker not configured",
			})
			continue
		}
		if deps.PreFireRefuser != nil {
			if reason, _, refused := deps.PreFireRefuser.PreFireRefusal(ctx, tr, act, baseEvent); refused {
				authority := ActionCheckRefused
				if IsEventTooOldReason(reason) {
					authority = ActionCheckSkipped
				}
				out = append(out, CandidateActionTrace{
					Index:     actionIdx,
					Type:      act.Type,
					Validate:  ActionCheckOK,
					Authority: authority,
					Note:      reason,
				})
				continue
			}
		}

		if deps.ActionPreviewer != nil {
			out = append(out, deps.ActionPreviewer.PreviewAction(ctx, tr, actionIdx, act, baseEvent))
			continue
		}

		// O5: missing ActionPreviewer in dry run yields "unknown", never "ok".
		out = append(out, CandidateActionTrace{
			Index:     actionIdx,
			Type:      act.Type,
			Validate:  ActionCheckUnknown,
			Authority: ActionCheckUnknown,
			Note:      "action previewer not configured",
		})
	}
	return out
}

func triggerMatchesEventSource(tr *store.Trigger, ev *hubfire.FireEvent, policy SourceKindPolicy) bool {
	if tr == nil || ev == nil {
		return false
	}
	if tr.SourceKind != ev.SourceKind {
		return false
	}
	if policy.MatchesAnySourceID {
		return tr.SourceID == "" || tr.SourceID == ev.SourceID
	}
	return tr.SourceID == ev.SourceID
}

func checkEventSourceReplayProtected(
	ctx context.Context,
	st store.TriggerStore,
	ev *store.TriggerEvent,
	checked *bool,
	cachedEP **store.WebhookEndpoint,
) (bool, error) {
	if ev == nil {
		return false, nil
	}
	if ev.SourceKind == store.TriggerSourceKindWebhook {
		if !*checked {
			*checked = true
			if ev.SourceID != "" && st != nil {
				ep, err := st.GetWebhookEndpoint(ctx, ev.SourceID)
				if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalidInput) {
					return false, err
				}
				*cachedEP = ep
			}
		}
		return SourceReplayProtected(ev.SourceKind, *cachedEP), nil
	}
	return SourceReplayProtected(ev.SourceKind, nil), nil
}
