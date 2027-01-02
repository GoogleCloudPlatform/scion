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

package desktops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Lifecycle errors. The callers of these service methods (routes, sweepers)
// own caller authorization; these methods own ordering, fencing and charges.
var (
	ErrLifecycleUnavailable = errors.New("desktop broker management channel is not available")
	ErrLifecycleState       = errors.New("desktop is not in a state that permits this lifecycle command")
	ErrReportWrongBroker    = errors.New("broker report names a different broker than the one assigned to the desktop")
	ErrReportStale          = errors.New("broker report is stale for the desktop's current run or revision")
)

const (
	quarantineStopPending  = "stop outcome unresolved"
	quarantineStartPending = "start outcome unresolved"
	quarantineLostReply    = "broker dispatch outcome unresolved"
)

func (h *Handlers) managementClient() (ManagementClient, error) {
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		return nil, ErrLifecycleUnavailable
	}
	mc, ok := adapter.(ManagementClient)
	if !ok {
		return nil, ErrLifecycleUnavailable
	}
	return mc, nil
}

// managementOperationIdentitySelector is an optional package-private
// BrokerAdapter capability selecting the management-only signed command shape
// (OperationID populated on ExpectedAllocation and Delete) explicitly per
// broker. It takes precedence over the mode a pinning adapter derives.
// ManagementClient alone, a nonempty desktop OperationID, and
// SourceVerified=false are each insufficient to opt in; with neither this nor
// managementRegistrationPinner, legacy command bytes are unchanged with no
// automatic fallback on rejection.
type managementOperationIdentitySelector interface {
	UsesManagementOperationIdentity(brokerID string) bool
}

// managementRegistrationPinner is an optional package-private BrokerAdapter
// capability deriving the command shape from the broker's registration and
// binding the send to that same registration.
type managementRegistrationPinner interface {
	pinManagementRegistration(ctx context.Context, brokerID string) (managementDispatch, error)
}

// managementDispatch is how one mode-dependent command must be built and sent.
type managementDispatch struct {
	ctx         context.Context // pass to Manage for this command
	includeOpID bool
	current     func() bool // false once the reply is out of date
}

func dispatchFor(ctx context.Context, mc ManagementClient, brokerID string) (managementDispatch, error) {
	d := managementDispatch{ctx: ctx, current: func() bool { return true }}
	if p, ok := mc.(managementRegistrationPinner); ok {
		var err error
		if d, err = p.pinManagementRegistration(ctx, brokerID); err != nil {
			return managementDispatch{}, err
		}
	}
	if sel, ok := mc.(managementOperationIdentitySelector); ok {
		d.includeOpID = sel.UsesManagementOperationIdentity(brokerID)
	}
	return d, nil
}

func writeAheadGuard(d *store.Desktop, statuses ...string) store.DesktopWriteGuard {
	g := d.GuardFor(statuses...)
	g.ExpectedRevision = d.Revision
	g.AllowQuarantined = true
	return *g
}

func (h *Handlers) fenceControl(ctx context.Context, desktopID string) {
	for i := 0; i < 4; i++ {
		cur, err := h.deps.Store().GetDesktop(ctx, desktopID)
		if err != nil || cur.DeletedAt != nil {
			return
		}
		_, err = h.deps.Store().AdvanceDesktopControl(ctx, desktopID, cur.ControlGeneration, store.DesktopControlUpdate{ControlPaused: true})
		if !errors.Is(err, store.ErrVersionConflict) {
			return
		}
	}
}

// StopDesktop ends the desktop's run. The Hub records an unresolved stop
// before the broker is asked, so a lost reply leaves a quarantined row that
// reconciliation resolves against the provider.
func (h *Handlers) StopDesktop(ctx context.Context, desktopID string) (*store.Desktop, error) {
	mc, err := h.managementClient()
	if err != nil {
		return nil, err
	}
	unlock := h.lockDesktopDelete(desktopID)
	defer unlock()
	d, err := h.deps.Store().GetDesktop(ctx, desktopID)
	if err != nil {
		return nil, err
	}
	if d.DeletedAt != nil || d.Quarantined && d.QuarantineReason != quarantineStopPending ||
		(d.Status != store.DesktopStatusRunning && d.Status != store.DesktopStatusPaused) {
		if d.Status == store.DesktopStatusStopped {
			return d, nil
		}
		return d, ErrLifecycleState
	}
	if !d.Quarantined {
		yes := true
		d, err = h.deps.Store().TransitionDesktop(ctx, d.ID, writeAheadGuard(d, d.Status), store.DesktopTransition{
			Quarantine: &yes, QuarantineReason: quarantineStopPending,
		})
		if err != nil {
			return nil, err
		}
	}
	h.fenceControl(ctx, d.ID)
	if _, err := mc.Manage(ctx, d.BrokerID, desktop.ManagementCommand{
		Verb: desktop.VerbStop, ProjectID: d.ProjectID, DesktopID: d.ID,
		AllocationID: d.AllocationID, Incarnation: d.Incarnation, Revision: d.Revision,
	}); err != nil {
		return d, err
	}
	no := false
	return h.deps.Store().TransitionDesktop(ctx, d.ID, writeAheadGuard(d, d.Status), store.DesktopTransition{
		Status: store.DesktopStatusStopped, Quarantine: &no,
	})
}

// StartDesktop starts a stopped desktop as the next incarnation. The new
// incarnation is committed before the broker is asked, so a reply from the old
// run, or a retry, can never be applied to the new one.
func (h *Handlers) StartDesktop(ctx context.Context, desktopID string) (*store.Desktop, error) {
	return h.startOrRestart(ctx, desktopID, desktop.VerbStart)
}

// RestartDesktop stops and starts the desktop as the next incarnation in one
// broker command.
func (h *Handlers) RestartDesktop(ctx context.Context, desktopID string) (*store.Desktop, error) {
	return h.startOrRestart(ctx, desktopID, desktop.VerbRestart)
}

func (h *Handlers) startOrRestart(ctx context.Context, desktopID string, verb desktop.ManagementVerb) (*store.Desktop, error) {
	mc, err := h.managementClient()
	if err != nil {
		return nil, err
	}
	unlock := h.lockDesktopDelete(desktopID)
	defer unlock()
	d, err := h.deps.Store().GetDesktop(ctx, desktopID)
	if err != nil {
		return nil, err
	}
	permitted := store.DesktopStatusStopped
	if verb == desktop.VerbRestart {
		permitted = d.Status
		if d.Status != store.DesktopStatusRunning && d.Status != store.DesktopStatusPaused && d.Status != store.DesktopStatusStopped {
			return d, ErrLifecycleState
		}
	}
	if d.DeletedAt != nil || d.Status != permitted && verb == desktop.VerbStart || d.Quarantined && d.QuarantineReason != quarantineStartPending {
		return d, ErrLifecycleState
	}
	if !d.Quarantined {
		// Rotate the run identity and fix this operation's target session
		// generation in the same write that records it as unresolved. Every
		// completion of the operation, direct or recovered, converges on this
		// one target; nothing increments from a later row.
		yes := true
		d, err = h.deps.Store().TransitionDesktop(ctx, d.ID, writeAheadGuard(d, d.Status), store.DesktopTransition{
			NewIncarnation: d.Incarnation + 1, NewSessionGeneration: d.SessionGeneration + 1,
			Quarantine: &yes, QuarantineReason: quarantineStartPending,
		})
		if err != nil {
			return nil, err
		}
	}
	h.fenceControl(ctx, d.ID)
	spec := desktop.CreateSpec{
		OperationID: d.OperationID, AllocationID: d.AllocationID, Incarnation: d.Incarnation,
		ProjectID: d.ProjectID, DesktopID: d.ID, Name: d.Name,
		SessionGen: d.SessionGeneration, ControlGen: d.ControlGeneration, Revision: d.Revision,
	}
	if _, err := mc.Manage(ctx, d.BrokerID, desktop.ManagementCommand{
		Verb: verb, ProjectID: d.ProjectID, DesktopID: d.ID,
		AllocationID: d.AllocationID, Incarnation: d.Incarnation, Revision: d.Revision, Launch: &spec,
	}); err != nil {
		return d, err
	}
	no := false
	return h.deps.Store().TransitionDesktop(ctx, d.ID, writeAheadGuard(d, d.Status), store.DesktopTransition{
		Status: store.DesktopStatusRunning, Quarantine: &no,
	})
}

// BrokerReport is one broker observation of one allocation, authenticated by
// the channel it arrived on (BrokerID is that channel's identity, never a
// claim in the payload). Revision is the Hub row revision of the command the
// observation answers.
type BrokerReport struct {
	BrokerID     string
	DesktopID    string
	AllocationID string
	Incarnation  int64
	Revision     int64
	State        string
	// ProviderConfirmed marks State as established by the provider itself.
	ProviderConfirmed bool
}

// ApplyBrokerReport applies a broker observation if and only if it comes from
// the assigned broker and matches the desktop's current allocation,
// incarnation and revision. Anything else is rejected without effect.
func (h *Handlers) ApplyBrokerReport(ctx context.Context, rep BrokerReport) error {
	unlock := h.lockDesktopDelete(rep.DesktopID)
	defer unlock()
	d, err := h.deps.Store().GetDesktop(ctx, rep.DesktopID)
	if err != nil {
		return err
	}
	if d.BrokerID != rep.BrokerID {
		return ErrReportWrongBroker
	}
	if d.AllocationID != rep.AllocationID || d.Incarnation != rep.Incarnation || d.Revision != rep.Revision {
		return ErrReportStale
	}
	return h.applyObservation(ctx, d, rep.State, rep.Incarnation, rep.ProviderConfirmed, "")
}

// pendingOperation is the Hub operation whose outcome is still unresolved on a
// row. It is selected before the stable status is interpreted: a stable
// status can coexist with a pending operation.
type pendingOperation int

const (
	opNone pendingOperation = iota
	opCreate
	opStart // Start or Restart: the next incarnation is committed on the row
	opStop
)

func pendingOf(d *store.Desktop) pendingOperation {
	switch {
	case d.Quarantined && d.QuarantineReason == quarantineStartPending:
		return opStart
	case d.Quarantined && d.QuarantineReason == quarantineStopPending:
		return opStop
	case d.Status == store.DesktopStatusProvisioning && d.DispatchState == store.DesktopDispatchAttempted:
		return opCreate
	}
	return opNone
}

// observationTransition is the closed-set reconciliation contract. It maps
// (pending operation, stable status, provider state, observed incarnation
// against the row's) to the single transition permitted, or nil for none.
// Provider facts alone never advance readiness for a wrong run, release
// capacity or reinstate a grant, and an unconfirmed or unknown observation
// never changes a pending operation.
func observationTransition(d *store.Desktop, state string, obsInc int64, confirmed bool, reason string) *store.DesktopTransition {
	yes, no := true, false
	quarantine := func(why string) *store.DesktopTransition {
		if d.Quarantined {
			return nil // keeps whichever pending operation or reason it carries
		}
		return &store.DesktopTransition{Quarantine: &yes, QuarantineReason: why}
	}
	lost := &store.DesktopTransition{Status: store.DesktopStatusLost, Quarantine: &no}
	op := pendingOf(d)

	switch state {
	case desktop.StateAbsent:
		if !confirmed {
			return nil
		}
		switch op {
		case opCreate:
			return nil // retry only under the original operation
		case opStart, opStop:
			return lost
		}
		switch d.Status {
		case store.DesktopStatusRunning, store.DesktopStatusPaused, store.DesktopStatusStopped:
			return lost
		}
		return nil
	case desktop.StateLive, desktop.StateStopped:
	default: // quarantined or unknown at the broker
		if reason == "" {
			reason = "broker could not attribute the allocation"
		}
		return quarantine(reason)
	}

	live := state == desktop.StateLive
	if obsInc > d.Incarnation {
		return quarantine("provider workload is labelled with a newer incarnation than the Hub committed")
	}
	sameRun := obsInc == d.Incarnation

	switch op {
	case opCreate:
		if live && sameRun {
			return &store.DesktopTransition{Status: store.DesktopStatusRunning, DispatchState: store.DesktopDispatchConfirmed, Quarantine: &no}
		}
		return nil
	case opStart:
		if live && sameRun {
			// Completes the original transition. Its session generation was
			// committed with the incarnation before dispatch.
			return &store.DesktopTransition{Status: store.DesktopStatusRunning, Quarantine: &no}
		}
		return nil // an older run, or not yet started: stays pending and fenced
	case opStop:
		if !live && sameRun {
			return &store.DesktopTransition{Status: store.DesktopStatusStopped, Quarantine: &no}
		}
		return nil
	}

	// No pending operation: the stable status decides.
	if !sameRun {
		return quarantine("provider workload belongs to another run than the Hub's")
	}
	switch d.Status {
	case store.DesktopStatusStopped:
		if live {
			return quarantine("provider reports a running workload for a stopped desktop")
		}
	case store.DesktopStatusRunning, store.DesktopStatusPaused:
		if !live {
			return quarantine("provider reports a stopped workload the Hub did not stop")
		}
	}
	return nil
}

// applyObservation applies one provider observation to a durable row under the
// row's revision. A concurrent writer wins: the observation is dropped as
// stale rather than retried against fresher state. Deletion dominates.
func (h *Handlers) applyObservation(ctx context.Context, d *store.Desktop, state string, obsInc int64, confirmed bool, reason string) error {
	if d.DeletedAt != nil {
		if state == desktop.StateAbsent && confirmed && !d.CapacityReleased {
			return h.finalizeConfirmedAbsence(ctx, d)
		}
		return nil
	}
	tr := observationTransition(d, state, obsInc, confirmed, reason)
	if tr == nil {
		return nil
	}
	_, err := h.deps.Store().TransitionDesktop(ctx, d.ID, writeAheadGuard(d, d.Status), *tr)
	if errors.Is(err, store.ErrVersionConflict) || errors.Is(err, store.ErrNotFound) {
		return ErrReportStale
	}
	return err
}

// finalizeConfirmedAbsence releases a deleting desktop's capacity once the
// provider has proved its allocation gone. Both the ledger and the row make
// the release idempotent, so repeating it never double-releases.
func (h *Handlers) finalizeConfirmedAbsence(ctx context.Context, d *store.Desktop) error {
	finalized, _, err := h.deps.Store().MarkDesktopCapacityReleased(ctx, d.ID)
	if err != nil {
		return err
	}
	// The budget charge follows the confirmed capacity release; Release is
	// idempotent per desktop, so repeating this never releases twice.
	if finalized.BrokerID != "" {
		h.releaseDesktopBudget(ctx, finalized.BrokerID, finalized.ID)
	}
	return nil
}

// ReconcileOutcome is one desktop's result of a broker reconciliation.
type ReconcileOutcome struct {
	DesktopID string
	State     string
	Err       error
}

// ReconcileReport is the result of reconciling one broker.
type ReconcileReport struct {
	BrokerID string
	Outcomes []ReconcileOutcome
	// Unattributed lists provider workloads the Hub has no record of. They stay
	// quarantined on the broker; nothing is deleted on their account.
	Unattributed []string
}

// ReconcileBroker compares the Hub's durable records for brokerID with the
// provider's authoritative inventory, and applies each observation under the
// row's revision. It must run after a broker restart before that broker
// admits anything.
func (h *Handlers) ReconcileBroker(ctx context.Context, brokerID string) (*ReconcileReport, error) {
	mc, err := h.managementClient()
	if err != nil {
		return nil, err
	}
	dispatch, err := dispatchFor(ctx, mc, brokerID)
	if err != nil {
		return nil, err
	}
	rows, err := h.deps.Store().ListDesktopsByBroker(ctx, brokerID)
	if err != nil {
		return nil, err
	}
	var expected []desktop.ExpectedAllocation
	byAlloc := map[string]*store.Desktop{}
	for _, d := range rows {
		if d.AllocationID == "" || d.OperationID == "" ||
			d.DispatchState == store.DesktopDispatchNone || d.DispatchState == store.DesktopDispatchRefused {
			continue
		}
		byAlloc[d.AllocationID] = d
		exp := desktop.ExpectedAllocation{
			AllocationID: d.AllocationID, DesktopID: d.ID, ProjectID: d.ProjectID,
			Incarnation: d.Incarnation, Revision: d.Revision, Name: d.Name,
			SessionGen: d.SessionGeneration, ControlGen: d.ControlGeneration,
			Deleting: d.DeletedAt != nil,
		}
		if dispatch.includeOpID {
			exp.OperationID = d.OperationID
		}
		expected = append(expected, exp)
	}
	res, err := mc.Manage(dispatch.ctx, brokerID, desktop.ManagementCommand{Verb: desktop.VerbInventory, Expected: expected})
	if err != nil {
		return nil, err
	}
	rep := &ReconcileReport{BrokerID: brokerID}
	for _, e := range res.Inventory {
		d, ok := byAlloc[e.AllocationID]
		if !ok {
			if e.State == desktop.StateQuarantined {
				rep.Unattributed = append(rep.Unattributed, e.AllocationID)
			}
			continue
		}
		out := ReconcileOutcome{DesktopID: d.ID, State: e.State}
		func() {
			unlock := h.lockDesktopDelete(d.ID)
			defer unlock()
			cur, gerr := h.deps.Store().GetDesktop(ctx, d.ID)
			if gerr != nil {
				out.Err = gerr
				return
			}
			// Waiting for the delete lock can outlast the registration that
			// answered.
			if !dispatch.current() {
				out.Err = ErrReportStale
				return
			}
			// Recheck full durable identity under the delete lock before
			// applying a management observation.
			if cur.ProjectID != d.ProjectID ||
				cur.ID != d.ID ||
				cur.BrokerID != d.BrokerID ||
				cur.AllocationID != d.AllocationID ||
				cur.OperationID != d.OperationID ||
				cur.Incarnation != d.Incarnation ||
				cur.Revision != d.Revision ||
				(e.ProjectID != "" && e.ProjectID != cur.ProjectID) ||
				(e.DesktopID != "" && e.DesktopID != cur.ID) {
				out.Err = ErrReportStale
				return
			}
			out.Err = h.applyObservation(ctx, cur, e.State, e.Incarnation, res.ProviderConfirmed, e.Reason)
		}()
		rep.Outcomes = append(rep.Outcomes, out)
	}
	return rep, nil
}

// teardownViaManagement deletes the allocation over the authenticated channel
// and reports whether the broker released its slot. Capacity is released only
// when the broker returns definitive absence: the provider's own inventory, or
// this broker's record of a release it performed. An allocation the broker
// knows nothing about is unknown, never absent.
func (h *Handlers) teardownViaManagement(ctx context.Context, mc ManagementClient, deleting *store.Desktop) (brokerReleased bool, terr *teardownError) {
	cmd := desktop.ManagementCommand{
		Verb: desktop.VerbDelete, ProjectID: deleting.ProjectID, DesktopID: deleting.ID,
		AllocationID: deleting.AllocationID, Incarnation: deleting.Incarnation, Revision: deleting.Revision,
	}
	var res desktop.ManagementResult
	dispatch, err := dispatchFor(ctx, mc, deleting.BrokerID)
	if err == nil {
		if dispatch.includeOpID {
			cmd.OperationID = deleting.OperationID
		}
		res, err = mc.Manage(dispatch.ctx, deleting.BrokerID, cmd)
	}
	if err != nil {
		return false, &teardownError{503, "broker_teardown_failed", "runtime broker could not confirm teardown; retry delete to release capacity"}
	}
	// An unverified fixed console is not a managed resource: retiring its saved
	// record never stops or dials the external machine, so no absence proof
	// exists or is required (same rule as the in-process teardown).
	if res.State != desktop.StateAbsent && !h.sourceUnverified(deleting) {
		return false, &teardownError{503, "broker_absence_unconfirmed", "the broker cannot confirm the allocation is gone; capacity is retained until authoritative reconciliation"}
	}
	return res.Released, nil
}

func (r ReconcileReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "broker=%s outcomes=%d unattributed=%d", r.BrokerID, len(r.Outcomes), len(r.Unattributed))
	return b.String()
}
