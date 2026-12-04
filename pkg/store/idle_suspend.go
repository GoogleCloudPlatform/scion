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
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
)

// ErrIdleSuspendPrecondition is returned by ClaimIdleSuspend (when the agent
// no longer satisfies the idle-suspend guards on the locked row) and by
// UpdateAgentStatus (when IfIdleSuspendCommit is set and the claimed run is no
// longer eligible to record the idle suspension).
var ErrIdleSuspendPrecondition = fmt.Errorf("agent no longer eligible for idle suspend: %w", ErrVersionConflict)

// IdleSuspendPreconditionError wraps ErrIdleSuspendPrecondition with the
// specific predicate that failed during ClaimIdleSuspend and structured
// key/value attributes (snapshot vs current row values) for diagnostics.
type IdleSuspendPreconditionError struct {
	Predicate string // stable snake_case name for log grouping
	Attrs     []any  // alternating key/value slog pairs (snapshot vs current)
}

func (e *IdleSuspendPreconditionError) Error() string {
	if e == nil || e.Predicate == "" {
		return ErrIdleSuspendPrecondition.Error()
	}
	return fmt.Sprintf("%s (%s)", ErrIdleSuspendPrecondition.Error(), e.Predicate)
}

func (e *IdleSuspendPreconditionError) Unwrap() error { return ErrIdleSuspendPrecondition }

// ErrAgentNeverSuspend is returned by SwapAutoSuspendRunIntent when
// requireSuspendPolicyAuto is true and the locked agent row has
// suspend_policy == "never".
var ErrAgentNeverSuspend = fmt.Errorf("agent has never-suspend policy: %w", ErrVersionConflict)

// IdleSuspendCursor positions a keyset page strictly after (ActivitySince, ID)
// in ListIdleSuspendCandidates's (activity_since ASC, id ASC) ordering.
type IdleSuspendCursor struct {
	ActivitySince time.Time
	ID            string
}

// IdleSuspendCondition captures the snapshot and staleness preconditions that
// must still hold on the locked agent row for ClaimIdleSuspend to commit.
type IdleSuspendCondition struct {
	RunID            string
	Activity         string
	ActivitySince    time.Time
	IdleSuspendAfter time.Duration
	HeartbeatRecency time.Duration
	ClaimTTL         time.Duration
	// ClaimBackoff, when positive, makes ClaimIdleSuspend refuse a row whose
	// idle_suspend_claim_until is less than ClaimBackoff in the past (the
	// marker an abandoned idle suspend leaves).
	ClaimBackoff time.Duration
	// RequireSuspendPolicyAuto, when true (lifecycle.never_suspend is on),
	// makes ClaimIdleSuspend exempt a row whose suspend_policy is "never".
	RequireSuspendPolicyAuto bool
}

// StalledSuspendCondition captures the snapshot and staleness preconditions
// that must still hold on the locked agent row for ClaimStalledSuspend to
// commit (ptone/scion#9593).
type StalledSuspendCondition struct {
	RunID    string
	ClaimTTL time.Duration
	// AllowedStartClaimID, when non-empty, permits ClaimStalledSuspend to
	// proceed when the row holds that exact start claim ID (captured by the
	// caller as the superseded claim to release via ReleaseSupersededStart
	// after recording suspension and revoking delegation grants). Any other
	// held start claim is still refused with start_claim_held.
	AllowedStartClaimID string
	// RequireSuspendPolicyAuto, when true (lifecycle.never_suspend is on),
	// makes ClaimStalledSuspend exempt a row whose suspend_policy is "never".
	RequireSuspendPolicyAuto bool
}

// EffectiveAutoSuspendClaimReason returns the suspend reason recorded for an
// active auto-suspend claim, defaulting empty (NULL from older replicas) to
// state.SuspendReasonIdle.
func (a *Agent) EffectiveAutoSuspendClaimReason() state.SuspendReason {
	if a != nil && a.AutoSuspendClaimReason != "" {
		return state.SuspendReason(a.AutoSuspendClaimReason)
	}
	return state.SuspendReasonIdle
}

// HasActiveIdleSuspendClaim reports whether an idle-suspend claim lease is
// currently active on a at now.
func (a *Agent) HasActiveIdleSuspendClaim(now time.Time) bool {
	return a != nil && a.IdleSuspendClaimUntil != nil && now.Before(*a.IdleSuspendClaimUntil)
}

// SetIdleSuspendFlags populates IdleSuspendClaimLeaseActive and
// IdleSuspendClaimActive on a from IdleSuspendClaimUntil, RunIntent, RunIntentAt
// and Phase against the store-clock now. A row without a claim stamp has both
// false.
//
// IdleSuspendClaimActive means "an idle suspend is in progress": the lease is
// unexpired, or, when extended is true, the stamp is still set with
// run_intent=stopped written by the claim itself (IdleSuspendIntentIsOwn) on a
// row in a phase the idle machinery can settle (running, stopping, stopped,
// error). Every user or hub lifecycle write clears the stamp, so such a row is
// an idle stop whose record (worker commit or sweep recovery) has not landed
// yet, expired or not. A newer system stop intent (a membership hold, a stalled
// auto-suspend) is not the claim's: the idle machinery leaves that row alone.
// extended is false while lifecycle.idle_suspend is off: nothing records the
// suspension then, so an expired stamp is inert and no claim check applies
// beyond the lease.
func (a *Agent) SetIdleSuspendFlags(now time.Time, extended bool) {
	if a == nil {
		return
	}
	a.IdleSuspendClaimLeaseActive = false
	a.IdleSuspendClaimActive = false
	if a.IdleSuspendClaimUntil == nil {
		return
	}
	a.IdleSuspendClaimLeaseActive = now.Before(*a.IdleSuspendClaimUntil)
	a.IdleSuspendClaimActive = a.IdleSuspendClaimLeaseActive ||
		(extended && a.RunIntent == RunIntentStopped && a.IdleSuspendIntentIsOwn() && IdleSuspendSettlablePhase(a.Phase))
}

// IdleSuspendIntentIsOwn reports whether a's run_intent was written by the idle
// claim that set IdleSuspendClaimUntil. ClaimIdleSuspend writes the intent
// (run_intent_at = now) and the stamp (now + lease) in one write, and while the
// lease is active no system writer may write an intent (they yield to it), so
// an intent time at or before the stamp is the claim's own. Any later system
// stop intent (written after the lease expired) is newer than the stamp.
func (a *Agent) IdleSuspendIntentIsOwn() bool {
	return a != nil && a.RunIntentAt != nil && a.IdleSuspendClaimUntil != nil &&
		!a.RunIntentAt.After(*a.IdleSuspendClaimUntil)
}

// IdleSuspendSettlablePhase reports whether phase is one an in-progress idle
// suspend can be in and end from: running (the stop may not have landed; the
// abandon bounds it), or stopping, stopped, error (the stop landed; recovery
// records it).
func IdleSuspendSettlablePhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseRunning, state.PhaseStopping, state.PhaseStopped, state.PhaseError:
		return true
	}
	return false
}
