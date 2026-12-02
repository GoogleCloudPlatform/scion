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
	"encoding/json"
	"time"
)

// Agent.DeletionState values (design ptone/scion#2483 §2.1, P6.2 ptone/scion#9254).
const (
	DeletionStateNone       = ""
	DeletionStateDeleting   = "deleting"
	DeletionStateFinalizing = "finalizing"
	DeletionStateFailed     = "failed"
	// DeletionStateHeld: a delete held awaiting trajectory capture harvest
	// on a project with capture_policy=full (Tokenomics P6.2).
	DeletionStateHeld = "held"
)

// Deletion failure codes (design §2.2). DeletionCodeAbandoned is never
// stored by a live engine; it is what the view reports for a lease-expired
// row that has no stored code (a dead engine).
const (
	DeletionCodeRuntimeError   = "runtime_error"
	DeletionCodeConflict       = "conflict"
	DeletionCodeInDoubt        = "in_doubt"
	DeletionCodeAbandoned      = "abandoned"
	DeletionCodeRevokeFailed   = "revoke_failed"
	DeletionCodeFinalizeFailed = "finalize_failed"
	// DeletionCodeRuntimeUnavailable: the broker does not have the agent's
	// runtime available, so the delete did not run there; retryable.
	DeletionCodeRuntimeUnavailable = "runtime_unavailable"
	// DeletionCodePlacementConflict: the agent's saved Runtime Broker placement
	// is inconsistent, so nothing was dispatched and force delete does not
	// override it (ptone/scion#4844).
	DeletionCodePlacementConflict = "placement_conflict"
	// DeletionCodeCapturePending: the broker refused to remove files because
	// pre_delete harvest left harvestable bytes or deliverable usage events
	// after a transient failure (Tokenomics P6.2, ptone/scion#9254).
	DeletionCodeCapturePending = "capture_pending"
)

// DeletionDisplayTTL is how long a failed delete stays visible in the view
// (design §2.1 "Display lifetime"), measured from DeletionFailedAt, or from
// DeletionLeaseAt for a lease-expired deleting row.
const DeletionDisplayTTL = 15 * time.Minute

// DeletionInfo is the client-facing view of an agent's active or failed
// delete (design §2.2). It appears on the REST agent (Agent.Deletion) and on
// every AgentStatusEvent, as an explicit null when no delete is active or
// failed.
//
// Code, Error and Claim are detail for platform admins only: the hub clears
// them for every other caller (pkg/hub redactDeletionForCaller), so all
// three are omitempty and absent from the generic view.
type DeletionInfo struct {
	State          string     `json:"state"`          // "deleting" (incl. finalizing) | "failed"
	Code           string     `json:"code,omitempty"` // runtime_error | conflict | placement_conflict | in_doubt | abandoned | revoke_failed | finalize_failed | runtime_unavailable
	Error          string     `json:"error,omitempty"`
	Soft           bool       `json:"soft"`
	Claim          int64      `json:"claim,omitempty"` // named to avoid confusion with Agent.Generation (reincarnation)
	StartedAt      time.Time  `json:"startedAt"`
	LeaseExpiresAt *time.Time `json:"leaseExpiresAt,omitempty"` // deleting
	ExpiresAt      *time.Time `json:"expiresAt,omitempty"`      // failed, except in_doubt and finalizing
	// Stage is "finalizing" when the row's stored state is finalizing
	// (teardown done, finalize running or interrupted), on both the
	// deleting and the failed view; omitted otherwise. The deleting view
	// otherwise hides finalizing, so without it a client that flips a
	// lapsed lease itself cannot tell that the row never expires from view
	// and blocks start until a retry or force (design note D4, phase 2).
	Stage string `json:"stage,omitempty"`
	// BlocksStart is whether a start of the agent is refused right now
	// because of this delete (the hub's deleteBlocksStart: a live or
	// finalizing delete, or an outstanding broker delete intent). It is set
	// only on the single-agent GET (ptone/scion#3098). List views, the
	// compact view, other agent responses and SSE status events omit it, as
	// does a GET whose check could not be read. Absent means "not computed",
	// never "false": a client that sees no blocksStart infers the block from
	// state and stage as before.
	BlocksStart *bool `json:"blocksStart,omitempty"`
	// CanForceDelete is true when State is "held" and the HTTP caller holds
	// project.trajectory.force_delete on the agent's project (ptone/scion#10611).
	// Set only on caller-scoped HTTP responses (omitted on SSE events and
	// non-held rows).
	CanForceDelete bool `json:"canForceDelete,omitempty"`
}

// DeletionStageFinalizing is the DeletionInfo.Stage value for a row whose
// stored state is finalizing.
const DeletionStageFinalizing = "finalizing"

// DeletionPriorState is the JSON stored in Agent.DeletionPrior: the state a
// failed delete restores (design §2.1 claim; runIntent added in
// ptone/scion#4961).
type DeletionPriorState struct {
	Phase     string `json:"phase,omitempty"`
	Activity  string `json:"activity,omitempty"`
	LaunchID  string `json:"launchId,omitempty"`
	RunIntent string `json:"runIntent,omitempty"`
}

// DeletionRequestInfo is the JSON stored in Agent.DeletionRequest: the
// parameters of the request that started the current delete attempt; a
// finalizing re-claim keeps it (ptone/scion#4183); if it is missing or
// unreadable, the re-claim stores one derived from the current
// configuration (retention; an incomplete create and a hard claim are
// always hard).
type DeletionRequestInfo struct {
	DeleteFiles  bool   `json:"deleteFiles,omitempty"`
	RemoveBranch bool   `json:"removeBranch,omitempty"`
	Soft         bool   `json:"soft,omitempty"`
	Force        bool   `json:"force,omitempty"`
	RequestedBy  string `json:"requestedBy,omitempty"`
}

// ParseDeletionRequest decodes Agent.DeletionRequest. An empty or malformed
// value yields the zero request.
func (a *Agent) ParseDeletionRequest() DeletionRequestInfo {
	var r DeletionRequestInfo
	if a == nil || a.DeletionRequest == "" {
		return r
	}
	_ = json.Unmarshal([]byte(a.DeletionRequest), &r)
	return r
}

// ParseDeletionPrior decodes Agent.DeletionPrior. An empty or malformed value
// yields the zero prior.
func (a *Agent) ParseDeletionPrior() DeletionPriorState {
	var p DeletionPriorState
	if a == nil || a.DeletionPrior == "" {
		return p
	}
	_ = json.Unmarshal([]byte(a.DeletionPrior), &p)
	return p
}

// deletionInProgressState reports whether s is one of the two states a live
// engine holds (deleting, finalizing).
func deletionInProgressState(s string) bool {
	return s == DeletionStateDeleting || s == DeletionStateFinalizing
}

// DeletionActive is the lease-aware active predicate (design §2.1):
// state ∈ {deleting, finalizing} && lease_at > now. A row whose lease has
// passed is not active: it reads as failed everywhere.
func (a *Agent) DeletionActive(now time.Time) bool {
	if a == nil || !deletionInProgressState(a.DeletionState) {
		return false
	}
	return a.DeletionLeaseAt != nil && a.DeletionLeaseAt.After(now)
}

// DeletionHoldsRow reports whether a delete holds the row against a start:
// the row is finalizing (teardown has run, even if the lease expired: only a
// retry or force moves it on), or deleting under a live lease. A deleting row
// whose lease has passed or was never set does not hold it. This is the
// in-flight part of the start gate (the hub's deleteBlocksStart) and the
// rule SetAgentRunID refuses under (entadapter's runIDWritable is its SQL
// form, plus deleted_at IS NULL), so both read one definition
// (ptone/scion#2550 P1).
func DeletionHoldsRow(state string, leaseAt *time.Time, now time.Time) bool {
	switch state {
	case DeletionStateFinalizing, DeletionStateHeld:
		return true
	case DeletionStateDeleting:
		return leaseAt != nil && leaseAt.After(now)
	}
	return false
}

// IsUnderCaptureHold reports whether a is currently under a P6.2 trajectory
// capture custody hold: either visibly held (DeletionStateHeld) or in the
// middle of a retry claim for a capture-pending hold (DeletionStateDeleting
// with DeletionCodeCapturePending).
func (a *Agent) IsUnderCaptureHold() bool {
	if a == nil {
		return false
	}
	return a.DeletionState == DeletionStateHeld ||
		(a.DeletionState == DeletionStateDeleting && a.DeletionCode == DeletionCodeCapturePending)
}

// DeletionHoldsRow is DeletionHoldsRow over the agent's deletion fields.
func (a *Agent) DeletionHoldsRow(now time.Time) bool {
	if a == nil {
		return false
	}
	if a.IsUnderCaptureHold() {
		return true
	}
	return DeletionHoldsRow(a.DeletionState, a.DeletionLeaseAt, now)
}

// DeletionEffectiveCode returns the code a failed or lease-expired delete
// reads as: the stored code if one is set, otherwise "abandoned" for a
// lease-expired deleting/finalizing row (a dead engine). Empty for a row
// whose delete is live or absent.
func (a *Agent) DeletionEffectiveCode(now time.Time) string {
	if a == nil {
		return ""
	}
	switch {
	case a.DeletionState == DeletionStateFailed, a.DeletionState == DeletionStateHeld:
		return a.DeletionCode
	case deletionInProgressState(a.DeletionState) && !a.DeletionActive(now):
		if a.DeletionCode != "" {
			return a.DeletionCode
		}
		return DeletionCodeAbandoned
	}
	return ""
}

// ComputeAgentDeletion builds the client-facing DeletionInfo view from an
// Agent's deletion_* columns (design §2.1, §2.2), or returns nil when no
// delete is active or visible. now is the answering node's wall clock.
//
// Display rules:
//   - a lease-live deleting/finalizing row reads "deleting", with
//     leaseExpiresAt and no expiresAt;
//   - a lease-expired deleting/finalizing row reads "failed", with its stored
//     code or else "abandoned";
//   - expiresAt = (failedAt ?? leaseAt) + 15m for failed rows and
//     lease-expired deleting rows; past it the view is nil (no banner). If
//     both are nil it falls back to startedAt + 15m, so a malformed row
//     still ages out (the engine always sets failedAt on a failed row and
//     leaseAt on a claim, so this fallback is defensive). A row with none of
//     the three has no expiresAt;
//   - lease-expired finalizing rows and in_doubt rows have no expiresAt and
//     never expire from view;
//   - a finalizing row (live or lease-expired) carries stage "finalizing".
//
// A soft-deleted row (DeletedAt set) has no view unless its retained-files
// purge is held awaiting trajectory capture harvest (DeletionStateHeld).
func ComputeAgentDeletion(a *Agent, now time.Time) *DeletionInfo {
	if a == nil || a.DeletionState == DeletionStateNone {
		return nil
	}
	if !a.DeletedAt.IsZero() && !a.IsUnderCaptureHold() {
		return nil
	}
	info := &DeletionInfo{
		Error: a.DeletionError,
		Soft:  a.ParseDeletionRequest().Soft || !a.DeletedAt.IsZero(),
		Claim: a.DeletionClaim,
	}
	if a.DeletionStartedAt != nil {
		info.StartedAt = *a.DeletionStartedAt
	}
	if a.DeletionState == DeletionStateHeld || (a.IsUnderCaptureHold() && !a.DeletionActive(now)) {
		info.State = DeletionStateHeld
		info.Code = a.DeletionCode
		return info // never expires from view
	}
	if a.DeletionState == DeletionStateFinalizing {
		info.Stage = DeletionStageFinalizing
	}
	if a.DeletionActive(now) {
		info.State = DeletionStateDeleting
		lease := *a.DeletionLeaseAt
		info.LeaseExpiresAt = &lease
		return info
	}
	info.State = DeletionStateFailed
	info.Code = a.DeletionEffectiveCode(now)
	if a.DeletionState == DeletionStateFinalizing || info.Code == DeletionCodeInDoubt {
		return info // never expires from view
	}
	var base *time.Time
	switch {
	case a.DeletionFailedAt != nil:
		base = a.DeletionFailedAt
	case a.DeletionLeaseAt != nil:
		base = a.DeletionLeaseAt
	case a.DeletionStartedAt != nil:
		base = a.DeletionStartedAt
	}
	if base != nil {
		exp := base.Add(DeletionDisplayTTL)
		if !now.Before(exp) {
			return nil
		}
		info.ExpiresAt = &exp
	}
	return info
}
