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

// Package desktops implements the Hub HTTP and WebSocket handlers for Project
// Desktops (ptone/scion#12795): experiment gating, flat Runtime Broker
// eligibility & capacity lifecycle, participant RBAC, transactional
// host-acknowledged control handoff, and authenticated viewer stream proxying.
package desktops

import (
	"context"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokerbudget"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ProjectExperimentOptInLabel is the project label that marks a project as
// eligible for Project Desktops when hub.desktops is enabled Hub-wide.
const ProjectExperimentOptInLabel = "scion.dev/desktops"

// Caller represents the authenticated human or agent principal invoking a
// Desktop API or stream route.
type Caller struct {
	PrincipalID   string
	PrincipalKind string // store.DesktopPrincipalHuman or store.DesktopPrincipalAgent
	IsAdmin       bool
	IsDevUser     bool
}

// BrokerAdapter abstracts the Hub-to-Runtime-Broker desktop lifecycle, control
// acknowledgment, and authenticated viewer stream transport.
type BrokerAdapter interface {
	// PlacementReady returns a non-nil error unless brokerID has an isolated
	// desktop provider reachable from the Hub. It refuses placement before
	// any capacity reservation or dispatch.
	PlacementReady(brokerID string) error
	// CreateDesktop dispatches the Hub-recorded create operation. It is
	// idempotent on (spec.OperationID, spec.AllocationID): the broker
	// coalesces exact retries and refuses mismatched reuse of either
	// identifier with desktop.ErrOperationMismatch.
	CreateDesktop(ctx context.Context, brokerID, targetID string, spec desktop.CreateSpec) (allocationID string, err error)
	// InspectAllocation reports the broker's authoritative knowledge of one
	// allocation. Only desktop.AllocationAbsent proves absence; unknown never
	// does.
	InspectAllocation(ctx context.Context, brokerID, allocationID string) (desktop.AllocationPresence, error)
	DeleteDesktop(ctx context.Context, brokerID, allocationID string) (released bool, err error)
	PauseAndAckControl(ctx context.Context, brokerID, desktopID, allocationID string, newControlGen int64) (desktop.ControlAck, error)
	CheckLiveViewer(ctx context.Context, brokerID, desktopID, allocationID, connectionID, principalID string) error
	LiveViewers(ctx context.Context, brokerID, desktopID, allocationID string) ([]desktop.LiveViewerInfo, error)
	ActivateControl(ctx context.Context, brokerID, desktopID, allocationID string, controlGen int64, principalID, principalKind, drivingConnID string) error
	AckObservation(ctx context.Context, brokerID, desktopID, allocationID, connectionID, principalID, correlationToken string, obsSeq uint64, sessionGen, controlGen int64, width, height uint16) error
	ConfirmTarget(ctx context.Context, brokerID, desktopID, allocationID, principalID, targetID string) error
	RequireFreshObservation(ctx context.Context, brokerID, desktopID string) error
	UpdatePrincipalRole(ctx context.Context, brokerID, desktopID, principalID, newRole string) error
	DisconnectPrincipal(ctx context.Context, brokerID, desktopID, principalID string) error
	StreamStatus(ctx context.Context, brokerID, desktopID string) (desktop.GateStatus, bool)
	ServeStreamAuthorized(w http.ResponseWriter, r *http.Request, brokerID, desktopID string, ident desktop.ViewerIdentity, checkOrigin func(*http.Request) bool, recheck func() (string, bool)) error
	SetOnHostPause(fn func(desktopID string, ack desktop.ControlAck))
	SetOnSessionGeneration(fn func(desktopID, allocationID string, sessionGen int64))
}

// ManagementClient is an optional BrokerAdapter capability: the authenticated,
// scoped Hub-to-broker lifecycle channel (create, inspect, health, inventory,
// stop, start, restart, delete). It carries no media.
type ManagementClient interface {
	Manage(ctx context.Context, brokerID string, cmd desktop.ManagementCommand) (desktop.ManagementResult, error)
}

// PlacementPolicy is an optional BrokerAdapter capability. A broker whose
// desktop source is bound to one project is never chosen by generic
// placement; only an explicit broker_id naming it can attach.
type PlacementPolicy interface {
	ExcludedFromAutoPlacement(brokerID string) bool
}

// SourceVerificationReporter is an optional BrokerAdapter capability
// reporting that brokerID's desktop source is an unverified fixed console.
// Saved records on such a broker are masked and never streamed.
type SourceVerificationReporter interface {
	DesktopSourceUnverified(brokerID string) bool
}

// DrainController is an optional BrokerAdapter capability that pushes the
// Hub's persisted operator drain (broker settings desktopDrain,
// ptone/scion#12807) to a broker's local desktop gate, so the broker
// refuses new reservations under its own lock as well. The settings
// document stays authoritative: placement re-reads it on every create.
type DrainController interface {
	SetBrokerDraining(brokerID string, draining bool)
}

// AllocationReporter is an optional BrokerAdapter capability that
// positively confirms a broker holds no allocation, in-flight create or
// placement intent for a desktop, so the budget ledger may release a
// charge whose desktop row never appeared (ptone/scion#13027). Only
// knowledge the broker gained by handling that desktop itself in its
// current run counts (a create it settled without an allocation, an
// allocation it tore down); a desktop missing from its memory because the
// broker restarted or never received the create is "not known", as is an
// unregistered or unreachable broker: (false, nil), and the charge stays
// pending authoritative inspection (ptone/scion#13120). It is called
// inside the ledger's reconciliation transaction under the broker lock, so
// an implementation must answer from in-process memory and never block on
// I/O.
type AllocationReporter interface {
	DesktopAllocationAbsent(ctx context.Context, brokerID, desktopID string) (bool, error)
}

// PlacementIntentController is an optional BrokerAdapter capability paired
// with AllocationReporter: a Hub request registers its intent to allocate
// a desktop before charging it, holds it across the charge and
// CreateDesktop, and withdraws it only after the allocation is registered
// or the attempt is compensated. While held, DesktopAllocationAbsent is
// false for that desktop, so reconciliation never releases a charge in the
// window between the durable charge and the broker allocation. ok is false
// when the broker has no local provider (nothing to protect: CreateDesktop
// fails there and the charge is handed back).
type PlacementIntentController interface {
	BeginDesktopPlacement(brokerID, desktopID string) (withdraw func(), ok bool)
}

// WatchOnlyReporter is an optional BrokerAdapter capability reporting that a
// live desktop is immutably Watch only (no Take, Pass or input).
type WatchOnlyReporter interface {
	DesktopWatchOnly(ctx context.Context, brokerID, desktopID string) bool
}

// BoundedRevoker is an optional BrokerAdapter capability disconnecting only
// viewer streams whose grant predates or equals cutoff (preserving streams
// opened under a fresh post-return grant).
type BoundedRevoker interface {
	DisconnectPrincipalBefore(ctx context.Context, brokerID, desktopID, principalID string, cutoff time.Time) error
}

// LiveViewerGrantChecker is an optional BrokerAdapter capability verifying
// that a live viewer connection belongs to the current participant grant ID
// so an old pre-loss tab cannot inherit a fresh post-return grant.
type LiveViewerGrantChecker interface {
	CheckLiveViewerGrant(ctx context.Context, brokerID, desktopID, allocationID, connectionID, principalID, expectedGrantID string) error
}

// LiveDesktopFencer is an optional BrokerAdapter capability used when
// hub.desktops is disabled live to immediately pause control and close all
// open viewer streams while preserving allocations for Owner/Admin DELETE.
type LiveDesktopFencer interface {
	PauseAndCloseAllLiveDesktops(ctx context.Context) error
}

// Deps supplies the Hub server capabilities required by pkg/hub/desktops
// without importing pkg/hub (enforced by hack/check-areadag.sh).
type Deps interface {
	Store() store.Store
	Now() time.Time
	GlobalDesktopsExperimentEnabled() bool
	CallerIdentity(ctx context.Context) (Caller, bool)
	AuthorizeProjectAccess(w http.ResponseWriter, r *http.Request, project *store.Project, mutate bool) bool
	// ProjectAccessAllowed reports whether the identity carried by ctx
	// currently holds read access to project. It is the non-HTTP form of
	// AuthorizeProjectAccess used to re-verify open streams.
	ProjectAccessAllowed(ctx context.Context, project *store.Project) bool
	// IsEffectiveProjectMember reports whether userID holds an active
	// Desktops-qualifying project membership role in projectID (direct project
	// binding or timed 1-hop user -> group -> project path, excluding untimed
	// group_child_groups hops), with no Hub-admin bypass or generic read
	// visibility.
	IsEffectiveProjectMember(ctx context.Context, userID, projectID string) (bool, error)
	// IsEffectiveProjectMemberInStore evaluates IsEffectiveProjectMember
	// against st (for example, a transactional store.Store inside WithTx).
	IsEffectiveProjectMemberInStore(ctx context.Context, st store.Store, userID, projectID string) (bool, error)
	// HasContinuousProjectMembership reports whether the interval union of
	// userID's Desktops-qualifying project membership paths in projectID
	// (direct and timed 1-hop group paths) covers [since, now] with zero gap,
	// rejecting pre-loss grants on first use even before any sweeper runs.
	HasContinuousProjectMembership(ctx context.Context, userID, projectID string, since time.Time) (bool, error)
	// HasContinuousProjectMembershipInStore evaluates
	// HasContinuousProjectMembership against st (for example, a transactional
	// store.Store inside WithTx).
	HasContinuousProjectMembershipInStore(ctx context.Context, st store.Store, userID, projectID string, since time.Time) (bool, error)
	// IsDevUser reports whether principalID is the synthetic workstation
	// dev-auth user while DevAuthEnabled is true.
	IsDevUser(principalID string) bool
	CheckOrigin(r *http.Request) bool
	BrokerAdapter() BrokerAdapter
	// BudgetLedger is the shared broker budget ledger (ptone/scion#12807),
	// or nil when the hub has none; a broker with a configured desktopBudget
	// then refuses placement.
	BudgetLedger() *brokerbudget.Ledger
	// DesktopBudgetAdmissionEnabled reports the hub.desktops_broker_budget
	// experiment: ledger-charged placement on brokers with a shared budget.
	// Off, a broker with a configured budget refuses new desktops (its
	// agents are not charged yet, so a charge could not be trusted), and a
	// broker without one keeps slot-count placement.
	DesktopBudgetAdmissionEnabled() bool
}
