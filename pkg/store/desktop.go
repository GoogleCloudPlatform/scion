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
	"sync/atomic"
	"time"
)

var lastDesktopMonotonicMicro atomic.Int64

// NextMonotonicTimestamp returns a UTC timestamp truncated to microseconds that
// is strictly greater than every previously returned timestamp in this Hub
// process. Both SQLite and Postgres TIMESTAMPTZ preserve microsecond precision
// losslessly, so desktop participant grant creation and post-commit
// membership-loss cutoffs are strictly ordered even when grant, loss, re-entry,
// and re-grant occur within the same wall-clock microsecond.
//
// Topology scope: this monotonic counter is process-local and targets the
// supported single-Hub-process / LocalBrokerAdapter pilot topology. Multi-replica
// Hub HA coordination across independent process clocks is outside pilot scope
// and tracked separately in ptone/scion#12816.
func NextMonotonicTimestamp() time.Time {
	nowMicro := time.Now().UTC().UnixMicro()
	for {
		prev := lastDesktopMonotonicMicro.Load()
		next := nowMicro
		if next <= prev {
			next = prev + 1
		}
		if lastDesktopMonotonicMicro.CompareAndSwap(prev, next) {
			return time.UnixMicro(next).UTC()
		}
	}
}

// ErrLastDesktopOwner is returned when an explicit participant removal or
// role demotion would leave a Desktop with no remaining Owner.
var ErrLastDesktopOwner = errors.New("last desktop owner required")

// DesktopOwnerEligibilityFunc reports whether an existing Owner participant
// row on a Desktop is currently eligible and continuous to satisfy the
// last-owner guard inside a desktop-row-locked transaction. When nil, any
// stored Owner row satisfies the guard.
type DesktopOwnerEligibilityFunc func(ctx context.Context, owner *DesktopParticipant) (bool, error)

// Desktop status values.
const (
	DesktopStatusProvisioning = "provisioning"
	DesktopStatusRunning      = "running"
	DesktopStatusPaused       = "paused"
	DesktopStatusDeleting     = "deleting"
	DesktopStatusDeleted      = "deleted"
	DesktopStatusError        = "error"
)

// Desktop participant roles.
const (
	DesktopRoleOwner    = "owner"
	DesktopRoleOperator = "operator"
	DesktopRoleViewer   = "viewer"
)

// Desktop participant principal kinds.
const (
	DesktopPrincipalHuman = "human"
	DesktopPrincipalAgent = "agent"
)

// DesktopRoleCanOperate reports whether role is eligible to hold active
// operator control (Owner or Operator, never Viewer).
func DesktopRoleCanOperate(role string) bool {
	return role == DesktopRoleOwner || role == DesktopRoleOperator
}

// IsValidDesktopRole reports whether role is a recognized DesktopParticipant role.
func IsValidDesktopRole(role string) bool {
	return role == DesktopRoleOwner || role == DesktopRoleOperator || role == DesktopRoleViewer
}

// IsValidDesktopPrincipalKind reports whether kind is a recognized principal kind.
func IsValidDesktopPrincipalKind(kind string) bool {
	return kind == DesktopPrincipalHuman || kind == DesktopPrincipalAgent
}

// Desktop represents a project-scoped desktop session pinned to one flat
// Runtime Broker allocation (ptone/scion#12795).
type Desktop struct {
	ID                  string     `json:"id"`
	ProjectID           string     `json:"project_id"`
	Name                string     `json:"name"`
	Status              string     `json:"status"`
	BrokerID            string     `json:"broker_id,omitempty"`
	TargetID            string     `json:"target_id,omitempty"`
	AllocationID        string     `json:"allocation_id,omitempty"`
	SessionGeneration   int64      `json:"session_generation"`
	ControlGeneration   int64      `json:"control_generation"`
	ActiveOperatorID    string     `json:"active_operator_id,omitempty"`
	ActiveOperatorKind  string     `json:"active_operator_kind,omitempty"`
	PendingOperatorID   string     `json:"pending_operator_id,omitempty"`
	PendingOperatorKind string     `json:"pending_operator_kind,omitempty"`
	ControlPaused       bool       `json:"control_paused"`
	CapacityReleased    bool       `json:"capacity_released"`
	CreatedByID         string     `json:"created_by_id,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
	DeletedAt           *time.Time `json:"deleted_at,omitempty"`
}

// DesktopParticipant represents one principal's role and grant source on a Desktop.
type DesktopParticipant struct {
	ID            string    `json:"id"`
	DesktopID     string    `json:"desktop_id"`
	PrincipalID   string    `json:"principal_id"`
	PrincipalKind string    `json:"principal_kind"`
	Role          string    `json:"role"`
	GrantSource   string    `json:"grant_source,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// DesktopControlUpdate describes the target control state for an atomic
// compare-and-swap transition on Desktop.ControlGeneration.
type DesktopControlUpdate struct {
	ActiveOperatorID    string
	ActiveOperatorKind  string
	PendingOperatorID   string
	PendingOperatorKind string
	ControlPaused       bool
	Status              string

	// Optional CAS preconditions enforced atomically in AdvanceDesktopControl:
	//   - RequireUnoccupied requires control_paused==true, active_operator_id=="",
	//     and pending_operator_id=="" (used by /control/take).
	//   - RequireActiveOperatorID (when non-empty) requires control_paused==false,
	//     active_operator_id==RequireActiveOperatorID, and pending_operator_id==""
	//     (used by /control/pass and non-owner driver /control/pause).
	RequireUnoccupied       bool
	RequireActiveOperatorID string
}

// DesktopStore defines persistence operations for Project Desktops and their
// participants (ptone/scion#12795).
type DesktopStore interface {
	CreateDesktop(ctx context.Context, d *Desktop) error
	GetDesktop(ctx context.Context, id string) (*Desktop, error)
	ListDesktopsByProject(ctx context.Context, projectID string) ([]*Desktop, error)
	// ListDesktopsByBroker returns the desktops pinned to brokerID that
	// still hold broker capacity (capacity_released = false), in any
	// status and whether or not deleted_at is set, ordered by created_at
	// ascending. It is the restart-reconcile view of the shared broker
	// budget ledger (ptone/scion#12807). Safe to call on the store passed
	// to WithTx.
	ListDesktopsByBroker(ctx context.Context, brokerID string) ([]*Desktop, error)

	// AdvanceDesktopControl atomically checks that the desktop is not deleted
	// and has control_generation == expectedGen, increments control_generation
	// by 1, and applies update. Returns ErrVersionConflict if the generation
	// moved concurrently, or ErrNotFound if missing/deleted.
	AdvanceDesktopControl(ctx context.Context, id string, expectedGen int64, update DesktopControlUpdate) (*Desktop, error)

	// CommitDesktopControl atomically commits control fields ONLY when
	// control_generation == expectedGen, pending_operator_id == expectedPending,
	// and deleted_at IS NULL, without modifying deleted_at or control_generation.
	// Returns ErrVersionConflict if another transition won concurrently, or
	// ErrNotFound if deleted.
	CommitDesktopControl(ctx context.Context, id string, expectedGen int64, expectedPending string, update DesktopControlUpdate) (*Desktop, error)

	// SyncDesktopControlGeneration atomically advances control_generation from
	// expectedGen directly to targetGen (requiring targetGen > expectedGen and
	// deleted_at IS NULL) and applies update. Used to converge DB state to a
	// strictly ahead host generation without overwriting newer DB generations.
	SyncDesktopControlGeneration(ctx context.Context, id string, expectedGen, targetGen int64, update DesktopControlUpdate) (*Desktop, error)

	// AdvanceDesktopSessionGeneration persists a broker-reported capture
	// session generation for the allocation. It advances session_generation
	// only when the row is not deleted, allocation_id equals allocationID and
	// newGen is strictly greater than the stored value. It returns the current
	// row and whether the value advanced; stale reports, mismatched
	// allocations and deleted rows are not applied (ErrNotFound for a missing
	// or deleted desktop). Never moves the generation backward.
	AdvanceDesktopSessionGeneration(ctx context.Context, id, allocationID string, newGen int64) (*Desktop, bool, error)

	// MarkDesktopDeleting atomically transitions a desktop into deleting state
	// (setting deleted_at if unset, clearing active/pending operators, and
	// pausing control) while leaving capacity_released unchanged so broker
	// teardown can be retried until confirmed.
	MarkDesktopDeleting(ctx context.Context, id string, deletedAt time.Time) (*Desktop, error)

	// MarkDesktopCapacityReleased atomically marks status=deleted and
	// capacity_released=true once broker teardown has succeeded. Returns
	// newlyReleased=true for the single transition from false to true.
	MarkDesktopCapacityReleased(ctx context.Context, id string) (desktop *Desktop, newlyReleased bool, err error)

	// UpsertDesktopParticipant atomically creates or updates a participant's
	// role on a Desktop, serializing on the desktop row. Demoting the final
	// remaining Owner returns ErrLastDesktopOwner without mutating state.
	UpsertDesktopParticipant(ctx context.Context, p *DesktopParticipant) error
	// UpsertDesktopParticipantWithOwnerCheck behaves like
	// UpsertDesktopParticipant, additionally verifying while holding the
	// desktop row lock that at least one other Owner participant satisfies
	// isEligibleOwner (when non-nil) before permitting an Owner demotion.
	UpsertDesktopParticipantWithOwnerCheck(ctx context.Context, p *DesktopParticipant, isEligibleOwner DesktopOwnerEligibilityFunc) error
	GetDesktopParticipant(ctx context.Context, desktopID, principalID string) (*DesktopParticipant, error)
	ListDesktopParticipants(ctx context.Context, desktopID string) ([]*DesktopParticipant, error)
	// DeleteDesktopParticipantGuarded atomically removes a participant from
	// desktopID, serializing on the desktop row and returning
	// ErrLastDesktopOwner without mutating state if the target is the final
	// remaining Owner.
	DeleteDesktopParticipantGuarded(ctx context.Context, desktopID, principalID string) error
	// DeleteDesktopParticipantGuardedWithOwnerCheck behaves like
	// DeleteDesktopParticipantGuarded, additionally verifying while holding
	// the desktop row lock that at least one other Owner participant satisfies
	// isEligibleOwner (when non-nil) before permitting an Owner removal.
	DeleteDesktopParticipantGuardedWithOwnerCheck(ctx context.Context, desktopID, principalID string, isEligibleOwner DesktopOwnerEligibilityFunc) error
	// DeleteDesktopParticipant unconditionally removes a participant from
	// desktopID, even if they are the sole remaining Owner (used for project
	// access loss and principal deletion).
	DeleteDesktopParticipant(ctx context.Context, desktopID, principalID string) error
	// DeleteDesktopParticipantBefore removes a participant from desktopID only
	// when its CreatedAt <= cutoff (or unconditionally when cutoff is zero),
	// serializing on the desktop row without the last-owner guard. Returns
	// ErrNotFound when no matching row exists or the current grant was created
	// strictly after cutoff.
	DeleteDesktopParticipantBefore(ctx context.Context, desktopID, principalID string, cutoff time.Time) error
	// ListDesktopParticipantProjects returns the sorted, deduplicated project
	// IDs of live desktops on which principalID currently holds a participant
	// row. Safe to call inside WithTx.
	ListDesktopParticipantProjects(ctx context.Context, principalID string) ([]string, error)
	// DeleteDesktopParticipantsForPrincipal removes participant rows for
	// principalID across live desktops in projectID (or all projects when
	// projectID is empty), bounded to CreatedAt <= cutoff when cutoff is
	// non-zero. Returns the deleted row count and sorted affected project IDs.
	// Safe to call inside WithTx.
	DeleteDesktopParticipantsForPrincipal(ctx context.Context, projectID, principalID string, cutoff time.Time) (int, []string, error)
}
