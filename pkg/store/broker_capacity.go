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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
)

// ContainerStatusStopQueued is the container status of an agent whose stop
// was queued for an offline Runtime Broker. Its container may still be
// running until the stop is applied or the container is confirmed gone.
const ContainerStatusStopQueued = "stop_queued"

// BrokerQuotaCountedPhase reports whether phase counts toward the agent's
// Runtime Broker's max_agents_per_broker cap. Pre-dispatch phases (created,
// provisioning) and resting/terminal phases (stopped, suspended, error,
// halted) are excluded: a container in any other phase (cloning, starting,
// running, stopping) occupies, or is actively moving toward occupying,
// broker capacity (ptone/scion#2028).
func BrokerQuotaCountedPhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseCreated, state.PhaseProvisioning,
		state.PhaseStopped, state.PhaseSuspended, state.PhaseError, state.PhaseHalted:
		return false
	default:
		return true
	}
}

// isLegacyRunningCreated reports whether a is a legacy never-started row from
// an older hub that wrote Phase=running with ContainerStatus="created" and
// never observed a container heartbeat (LastSeen.IsZero()).
func isLegacyRunningCreated(a *Agent) bool {
	return a.Phase == string(state.PhaseRunning) && a.ContainerStatus == "created" && a.LastSeen.IsZero()
}

// agentHoldsBrokerPhaseCapacityAt reports whether a's phase, launch state,
// queued-stop state, or (during a mixed-version rolling upgrade) pre-dispatch
// phase holds broker capacity at now, intentionally excluding StartClaimID.
// Shared by AgentHoldsBrokerCapacityAt and AgentReleaseCond.NotCountedPhase so
// both apply identical rules for capture-hold, LaunchStateActive,
// ContainerStatusStopQueued, countPreDispatch, and legacyGrace.
func agentHoldsBrokerPhaseCapacityAt(a *Agent, now time.Time, legacyGrace time.Duration, countPreDispatch bool) bool {
	if a == nil || a.IsUnderCaptureHold() {
		return false
	}
	if a.LaunchState == LaunchStateActive || a.ContainerStatus == ContainerStatusStopQueued {
		return true
	}
	if countPreDispatch && (a.Phase == string(state.PhaseCreated) || a.Phase == string(state.PhaseProvisioning)) {
		return true
	}
	if isLegacyRunningCreated(a) {
		return now.IsZero() || legacyGrace <= 0 || a.Created.IsZero() || now.UTC().Sub(a.Created.UTC()) < legacyGrace
	}
	return BrokerQuotaCountedPhase(a.Phase)
}

// AgentHoldsBrokerCapacity reports whether a's broker reservation must be
// kept: it holds a non-stop start claim, has an active async launch, is in a
// counted phase, or its stop is queued for an offline Runtime Broker. Agents
// under a trajectory capture custody hold (IsUnderCaptureHold) are logically
// being deleted and do not hold capacity, even if ContainerStopFailed left
// Phase="stopping"/"running" (ptone/scion#10610). Without a store clock and
// grace duration, legacy running+created+zero-LastSeen rows fail closed (true).
func AgentHoldsBrokerCapacity(a *Agent) bool {
	return AgentHoldsBrokerCapacityAt(a, time.Time{}, 0, false)
}

// AgentHoldsBrokerCapacityAt is AgentHoldsBrokerCapacity evaluated at store
// clock now with an optional legacyGrace for legacy Phase=running +
// ContainerStatus="created" + zero LastSeen rows (failing closed when now,
// legacyGrace, or a.Created is zero, or when a.Created is in the future) and
// countPreDispatch for mixed-version rolling upgrades while any live hub
// replica lacks launch_commit_quota_v1 (ptone/scion#2028).
func AgentHoldsBrokerCapacityAt(a *Agent, now time.Time, legacyGrace time.Duration, countPreDispatch bool) bool {
	if a == nil || a.IsUnderCaptureHold() {
		return false
	}
	if a.StartClaimID != "" && a.StartClaimKind != StartClaimStop {
		return true
	}
	return agentHoldsBrokerPhaseCapacityAt(a, now, legacyGrace, countPreDispatch)
}

// QueuedStopStillIntended reports whether a's queued stop is still what the
// agent should do: container status stop_queued, run intent stopped, no
// claim of any kind, not deleted.
func QueuedStopStillIntended(a *Agent) bool {
	return a.ContainerStatus == ContainerStatusStopQueued && a.RunIntent == RunIntentStopped &&
		a.StartClaimID == "" && a.DeletedAt.IsZero()
}

// AgentReleaseCond is the condition ReleaseReservationIfAgent evaluates on
// the agent row it has locked. Every set field must hold for the release to
// happen.
type AgentReleaseCond struct {
	// ExpectedRunID is the agent's run ID when the caller read the row. It
	// is always checked, an empty value included: the release happens only
	// if the run is unchanged, so a start that minted a run in between keeps
	// the slot.
	ExpectedRunID string
	// NoStartKindClaim requires that the agent holds no claim, or only a
	// stop-kind claim. A stop-kind claim blocks every start, so no start can
	// own the slot while one is held. Mutually exclusive with ExpectedClaimID.
	NoStartKindClaim bool
	// ExpectedClaimID, when non-empty, requires that the agent's active start
	// claim ID equals ExpectedClaimID on the locked row. Used for in-claim
	// quota rollbacks so a holder whose claim expired or was superseded never
	// releases a successor's reservation (ptone/scion#2028). Mutually
	// exclusive with NoStartKindClaim.
	ExpectedClaimID string
	// QueuedStopIntent requires QueuedStopStillIntended with run intent
	// written at exactly QueuedStopRunIntentAt (nil matches only an unset
	// time).
	QueuedStopIntent      bool
	QueuedStopRunIntentAt *time.Time
	// NotCounted requires !AgentHoldsBrokerCapacity on the stored row. Only
	// for callers whose read of the row is current; a caller that acts on a
	// phase observed before it is written must not set it.
	NotCounted bool
	// NotCountedPhase requires that the agent's phase, launch state, and
	// queued-stop state do not hold broker capacity (everything in
	// AgentHoldsBrokerCapacityAt except StartClaimID). Honors
	// LegacyRunningGrace and CountPreDispatch. Safe to combine with
	// ExpectedClaimID because it evaluates the locked DB row's fresh phase
	// without contradicting the caller's own held start claim
	// (ptone/scion#2028).
	NotCountedPhase bool
	// OnlyIfDeleteHeld requires that the locked agent row is soft-deleted
	// (!a.DeletedAt.IsZero()) or currently held by a delete
	// (a.DeletionHoldsRow(now): live deleting lease, finalizing, or capture
	// hold). Fails closed (returns false) for non-soft-deleted rows when now
	// is zero. Used when releasing quota on a delete-claimed PhaseStopping
	// row without an unlocked GetAgent TOCTOU (ptone/scion#11358).
	OnlyIfDeleteHeld bool
	// OnlyIfAgentAbsent requires that no row for agentID exists in the agents
	// table (the row was hard-deleted). Evaluated inside
	// ReleaseReservationIfAgent's transaction: when the row is absent, the
	// reservation is released (instead of returning ErrNotFound); when any
	// row exists (live, delete-held, or soft-deleted), it returns false
	// without releasing. Any store error other than ErrNotFound fails closed.
	// Used on create-rollback paths where a hard-delete commit may have
	// landed before returning an error (ptone/scion#4121).
	OnlyIfAgentAbsent bool
	// LegacyRunningGrace, when > 0, allows NotCounted and NotCountedPhase to
	// treat a legacy Phase=running + ContainerStatus="created" + zero LastSeen
	// row as uncounted once now.UTC().Sub(a.Created.UTC()) >= LegacyRunningGrace
	// (failing closed on zero/future timestamps).
	LegacyRunningGrace time.Duration
	// CountPreDispatch, when true (mixed-version HA rolling upgrade while any
	// live replica lacks launch_commit_quota_v1), causes NotCounted and
	// NotCountedPhase to treat created and provisioning as counted phases.
	CountPreDispatch bool
	// Now is the optional store clock used by Holds / ReleaseReservationIfAgent
	// when evaluating LegacyRunningGrace or OnlyIfDeleteHeld. When zero in
	// ReleaseReservationIfAgent, the store reads the DB transaction clock
	// (entTxStoreNow) under the row lock.
	Now time.Time
	// ReservationID, when set, limits the release to that active row: a
	// caller acting on a reservation it read never releases a newer one.
	ReservationID string
}

// Holds reports whether c holds for the agent row a, using c.Now.
func (c AgentReleaseCond) Holds(a *Agent) bool {
	return c.HoldsAt(a, c.Now)
}

// HoldsAt reports whether c holds for the agent row a at store clock now.
func (c AgentReleaseCond) HoldsAt(a *Agent, now time.Time) bool {
	if c.OnlyIfAgentAbsent {
		return a == nil
	}
	if a == nil {
		return false
	}
	if a.RunID != c.ExpectedRunID {
		return false
	}
	if c.NoStartKindClaim && a.StartClaimID != "" && a.StartClaimKind != StartClaimStop {
		return false
	}
	if c.ExpectedClaimID != "" && a.StartClaimID != c.ExpectedClaimID {
		return false
	}
	if c.QueuedStopIntent && (!QueuedStopStillIntended(a) || !sameOptionalTime(a.RunIntentAt, c.QueuedStopRunIntentAt)) {
		return false
	}
	if c.NotCounted && AgentHoldsBrokerCapacityAt(a, now, c.LegacyRunningGrace, c.CountPreDispatch) {
		return false
	}
	if c.NotCountedPhase && agentHoldsBrokerPhaseCapacityAt(a, now, c.LegacyRunningGrace, c.CountPreDispatch) {
		return false
	}
	if c.OnlyIfDeleteHeld && a.DeletedAt.IsZero() && (now.IsZero() || !a.DeletionHoldsRow(now)) {
		return false
	}
	return true
}

// sameOptionalTime reports whether two optional times are both unset or
// equal.
func sameOptionalTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}
