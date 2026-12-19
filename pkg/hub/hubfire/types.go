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

// Package hubfire holds the source-neutral data types shared between package
// hub's fire core and package hub/trigger without either importing the other.
// It contains types only and never imports package hub.
package hubfire

import (
	"context"
	"errors"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// DefinitionKind values identify the deferred-execution definition that
// authorized a fire, for audit and AuthorityProvenance records.
const (
	DefinitionKindSchedule       = "schedule"
	DefinitionKindScheduledEvent = "scheduled_event"
	DefinitionKindTrigger        = "trigger"
)

// RecordedAuthority records who authorized a deferred fire, under which
// authorization revision, and with which frozen effect ceiling. Both
// schedules/scheduled events and triggers carry these fields.
type RecordedAuthority struct {
	Attribution store.InitiatorAttribution
	Ceiling     store.EffectCeiling
	// Provenance of the definition, for audit and for AuthorityProvenance rows
	// written by authority-producing actions (dispatch_agent).
	DefinitionKind string // "schedule" | "scheduled_event" | "trigger"
	DefinitionID   string
	FireID         string // scheduled event id, or trigger_fires.id
}

// ExecutorContext aliases principal.ExecutorContext so package hub and package
// hub/trigger share the identical executor attribution type without conversion.
type ExecutorContext = principal.ExecutorContext

// FireTracker coordinates fires that outlive their caller's context and
// shutdown admission.
type FireTracker interface {
	// Detach returns a context that survives the caller's deadline while still
	// observing hub shutdown.
	Detach(ctx context.Context) (context.Context, context.CancelFunc)
	// Admit registers a long-running fire with the hub's shutdown tracking;
	// returns false when shutdown has begun.
	Admit(ctx context.Context) (context.Context, func(), bool)
}

// EventRateDecision caches the per-(trigger, event) rate-limit admission
// decision across all sibling actions of one matched event so siblings never
// disagree on admission under concurrency (action-arrays §3.5).
type EventRateDecision struct {
	Decided bool
	Skipped bool
}

// FireTriggerRef identifies the trigger rule that initiated a FireEvent.
type FireTriggerRef struct {
	ID                      string
	Name                    string
	ActionIndex             int                // 0-based index of the firing action in triggers.actions (action-arrays §1)
	SubjectMode             string             // "new" | "skip" | "reuse" (Stage 2 §5.3, §5.6)
	FireSubject             string             // dispatcher-derived fire subject (subject_rule output or bounded event subject, Stage 1 §6.3 / Stage 2 §5.6)
	MaxFiresPerMinute       int                // per-trigger fire rate cap (0 = unlimited, Stage 2 §7.4)
	MaxConcurrentDispatches int                // per-trigger dispatch_agent concurrency cap (0 = default 5, Stage 2 §7.4)
	MaxEventAgeSeconds      int                // per-trigger max event age for exec/dispatch_agent fires (0 = default 10m)
	RateDecision            *EventRateDecision // optional shared per-(trigger, event) rate-limit decision (action-arrays §3.5)
	// HasSystemOne reports whether the firing trigger contains any system_one
	// match rule so action-time M1/D2 re-checks run for agent-recorded System
	// One triggers without touching CEL-only triggers (ptone/scion#10466).
	HasSystemOne bool
	// RuleProposalsSnapshot records hub.rule_proposals observed at pre-eval so
	// the action-time re-check can never be wider than pre-eval.
	RuleProposalsSnapshot bool
}

// FireScheduleRef identifies the schedule and firing event for a schedule.fired
// FireEvent (§8.4).
type FireScheduleRef struct {
	ID      string
	Name    string
	EventID string
	FireAt  time.Time
}

// FireEvent is the normalised event envelope as seen by the fire core.
type FireEvent struct {
	ID             string
	ProjectID      string
	SourceKind     string
	SourceID       string
	Type           string
	Subject        string
	OccurredAt     time.Time
	ReceivedAt     time.Time
	Attributes     map[string]string
	Lists          map[string][]string
	Payload        []byte           // bounded raw inline JSON (<= 64 KiB) or nil for overflow events
	PayloadPreview []byte           // first 16 KiB preview for overflow events, used only for external_payload
	PayloadBytes   int              // full body size in bytes (used for overflow events)
	PayloadRef     string           // non-empty when the full body is stored out of line in pkg/storage (§8)
	FactsJSON      []byte           // bounded serialized ProjectObjects(trigger_chat) snapshot for chat events (R4-1 [D1])
	MaxFactsBytes  int              // caller-supplied byte cap for FactsJSON unmarshal (0 = uncapped; store.MaxTriggerEventFactsBytes in hub)
	Origin         string           // principal-derived origin ("user" | "agent" | ...) for chat events (R4-1 prefilter)
	Trigger        *FireTriggerRef  // populated when fired by a trigger
	Schedule       *FireScheduleRef // populated when fired by a schedule (§8.4)
}

// MatchProvenance is the content-free summary of the rule element that decided the match.
// nil when the rule had no deciding dialect element (e.g. CEL-only) or provenance was absent.
type MatchProvenance struct {
	Dialect      string   // deciding dialect, e.g. "system_one" (== candidate DecidedDialect)
	ElementIndex int      // RuleTraceElement.Index of the deciding element
	Class        string   // "success" | "uncertain" | "failed" (from provenance "class")
	Answer       string   // choice option id, or "true"/"false" for binary; "" if absent
	PTop         *float64 // provenance "p_top" when present (already rounded to 4 dp)
}

// FireRequest carries everything a fire-core Action needs from an adapter
// (scheduler or trigger dispatcher).
type FireRequest struct {
	ProjectID  string
	Authority  RecordedAuthority
	ActionType string
	Payload    string // the action's JSON payload, as stored
	Event      *FireEvent
	Executor   ExecutorContext
	FireAt     time.Time // nominal fire/receipt time for staleness checks
	Attempts   int       // 1-based delivery attempt count (>1 enables marker-based retry deduplication)
	Tracked    FireTracker
	// BeforeFire, when set by an adapter, runs after action.Authorize succeeds
	// and before action.Fire executes (for example, per-trigger rate, concurrency,
	// and project live-agent caps in Stage 2 §7.4). Returning a non-empty
	// skipReason with err == nil skips the fire without counting an error.
	BeforeFire func(ctx context.Context) (skipReason string, err error)
	// NoWake suppresses all wake paths (both explicit payload wake and
	// auto-wake of hub-suspended agents), used by hub-authored failure
	// notifications (Stage 2 §10).
	NoWake bool
	// FireAttempts, when non-nil, carries the trigger_fires.attempts value of
	// the caller's active claim so detached admission paths (e.g.
	// CreateScheduledExecRun) can fence their firing->fired transition
	// (ptone/scion#10607).
	FireAttempts *int
	// BeforeDelivery, when set by an adapter, commits the pre-delivery marker
	// strictly after offline/waiting checks and strictly before the first
	// irreversible delivery effect (ptone/scion#10607). Returning an error
	// aborts delivery with FireStatusLeaseLost and zero side effects.
	BeforeDelivery func(ctx context.Context) error
	// Match carries the content-free provenance summary of the deciding rule
	// element when a trigger matched with dialect provenance, or nil otherwise
	// (for example, CEL-only rules, schedules, or when provenance was absent).
	Match *MatchProvenance
}

// ErrFireLeaseLost is returned by BeforeDelivery when the pre-delivery marker
// CAS affects 0 rows (lease lost, stale attempts, or row moved).
var ErrFireLeaseLost = errors.New("trigger fire lease lost")

// FireStatus is the terminal outcome classification of a fire.
type FireStatus string

const (
	FireStatusFired     FireStatus = "fired"
	FireStatusWaiting   FireStatus = "waiting"
	FireStatusFailed    FireStatus = "failed"
	FireStatusRefused   FireStatus = "refused"
	FireStatusSkipped   FireStatus = "skipped"
	FireStatusExpired   FireStatus = "expired"
	FireStatusLeaseLost FireStatus = "lease_lost"
)

// String returns the string form of s.
func (s FireStatus) String() string {
	return string(s)
}

// WakeDeferral carries structured metadata when a scheduled message fire
// defers because the target's Runtime Broker is at max_agents_per_broker
// capacity.
type WakeDeferral struct {
	RuntimeBrokerID string
	Reason          string // e.g., store.ScheduledEventFailureReasonBrokerCapacity ("broker_capacity")
	Error           string
}

// FireOutcome is the result returned by the fire core for a single FireRequest.
type FireOutcome struct {
	Status        FireStatus
	Error         string // generic text for the history row; "" when fired
	ResultRef     string // message id, created agent id, or exec run id
	DeliveredVia  string // optional delivery mechanism ("message" | "dispatch_agent")
	TargetAgentID string // optional created/targeted agent UUID (trigger_fires.target_agent_id)
	// Deferral is populated when Status == FireStatusWaiting for a scheduled
	// message fire blocked at max_agents_per_broker capacity.
	Deferral *WakeDeferral
	// Content-free chat history window metrics recorded on trigger_fires (ptone/scion#10794, H1).
	HistoryIncluded  int
	HistoryBytes     int
	HistoryTruncated bool
	// AfterRecord runs after the caller has persisted the fire outcome (and its
	// own audit and notification bookkeeping). It executes on the drainer's
	// queue-item context, so any hook that performs network or blocking work
	// must bound itself with its own timeout.
	AfterRecord func(ctx context.Context)
	// Detached indicates that the action owns the fire's terminal outcome write
	// (for example, an admitted scheduled exec run recorded by its tracker or
	// sweeper); the caller must not record the outcome immediately. A detaching
	// action that returns Detached: true must own the terminal write itself: in
	// runScheduleFire, claiming detachedFireRun with a no-op means a provisional
	// firing event is not recovered by the shutdown abandon sweep.
	Detached bool
}
