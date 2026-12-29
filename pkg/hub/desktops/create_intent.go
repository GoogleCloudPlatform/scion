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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Stable refusal codes of the managed create path (ptone/scion#13139).
const (
	ErrCodeRequestIDRequired     = "request_id_required"
	ErrCodeInvalidRequestID      = "invalid_request_id"
	ErrCodeRequestIDConflict     = "request_id_conflict"
	ErrCodeDesktopDeleted        = "desktop_deleted"
	ErrCodeBrokerCreateUncertain = "broker_create_uncertain"
)

// maxRequestIDLen bounds the opaque client request ID.
const maxRequestIDLen = 128

// validRequestID accepts a non-empty opaque token of visible ASCII without
// separators that would make log lines or keys ambiguous.
func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.', c == ':', c == '=':
		default:
			return false
		}
	}
	return true
}

// createParams are the normalized requested parameters bound to a request ID.
// They are compared before any placement default is applied, so a changed
// default can never turn a retry into a different request.
type createParams struct {
	Name     string `json:"name"`
	BrokerID string `json:"broker_id"`
}

func (p createParams) canonical() (jsonStr, hash string) {
	b, _ := json.Marshal(p)
	sum := sha256.Sum256(b)
	return string(b), hex.EncodeToString(sum[:])
}

// capacityIntent is the normalized capacity request persisted with the intent.
type capacityIntent struct {
	Kind       string `json:"kind"`
	BrokerID   string `json:"broker_id"`
	ResourceID string `json:"resource_id"`
}

// createProjectDesktop implements the managed Create. Order matters:
//  1. the request ID is required (no side effect without it);
//  2. every attempt is authorized (a request ID confers no authority);
//  3. the durable intent keyed by (project, typed caller, request ID) is
//     consulted and its normalized parameters compared BEFORE placement;
//  4. only the winner of the atomic intent insert reserves capacity and
//     dispatches; every other attempt resumes the same operation.
func (h *Handlers) createProjectDesktop(w http.ResponseWriter, r *http.Request, project *store.Project, caller Caller) {
	var req CreateDesktopRequest
	if err := decodeBoundedJSON(w, r, &req, false); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.BrokerID = strings.TrimSpace(req.BrokerID)
	if req.Name == "" {
		writeErr(w, http.StatusBadRequest, "invalid_input", "desktop name is required")
		return
	}
	if req.RequestID == "" {
		writeErr(w, http.StatusBadRequest, ErrCodeRequestIDRequired, "request_id is required for a managed desktop create")
		return
	}
	if !validRequestID(req.RequestID) {
		writeErr(w, http.StatusBadRequest, ErrCodeInvalidRequestID, "request_id must be 1-128 characters of letters, digits, '-', '_', '.', ':' or '='")
		return
	}

	// Authorize every attempt, including replays, before the intent is read:
	// a revoked caller learns nothing about an earlier result.
	if !caller.IsDevUser {
		eligible, err := h.verifyParticipantEligible(r.Context(), project.ID, caller.PrincipalID, caller.PrincipalKind)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify creator eligibility")
			return
		}
		if !eligible {
			writeErr(w, http.StatusForbidden, "participant_not_eligible", "caller is not an eligible desktop participant in this project")
			return
		}
	}

	params := createParams{Name: req.Name, BrokerID: req.BrokerID}
	paramsJSON, paramsHash := params.canonical()

	intent, err := h.deps.Store().GetDesktopCreateIntent(r.Context(), project.ID, caller.PrincipalKind, caller.PrincipalID, req.RequestID)
	switch {
	case err == nil:
		h.resumeCreate(w, r, project, caller, intent, paramsHash, true)
		return
	case !errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to read create intent")
		return
	}

	broker, errCode, errMsg, status := h.resolveEligibleBroker(r.Context(), project.ID, req.BrokerID)
	if errCode != "" {
		writeErr(w, status, errCode, errMsg)
		return
	}
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop broker adapter is not configured")
		return
	}
	// Placement readiness is decided before anything is registered, charged,
	// dispatched or persisted; no setting or environment variable overrides it.
	if err := adapter.PlacementReady(broker.ID); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, ErrCodeIsolatedProviderRequired, fmt.Sprintf("runtime broker %q has no isolated desktop provider; desktop sessions never run on the Hub or Runtime Broker host", broker.ID))
		return
	}

	targetID := broker.ID
	if broker.RuntimeTarget != nil && broker.RuntimeTarget.Type != "" {
		targetID = broker.RuntimeTarget.Type + ":" + broker.ID
	}
	opID, desktopID, allocationID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	capJSON, _ := json.Marshal(capacityIntent{Kind: "desktop", BrokerID: broker.ID, ResourceID: desktopID})
	in := &store.DesktopCreateIntent{
		ID:             opID,
		ProjectID:      project.ID,
		CallerKind:     caller.PrincipalKind,
		CallerID:       caller.PrincipalID,
		RequestID:      req.RequestID,
		ParamsHash:     paramsHash,
		ParamsJSON:     paramsJSON,
		DesktopID:      desktopID,
		AllocationID:   allocationID,
		Incarnation:    1,
		BrokerID:       broker.ID,
		TargetID:       targetID,
		DesiredState:   store.DesktopIntentDesiredRunning,
		CapacityIntent: string(capJSON),
	}
	d := &store.Desktop{
		ID:                desktopID,
		ProjectID:         project.ID,
		Name:              req.Name,
		Status:            store.DesktopStatusProvisioning,
		BrokerID:          broker.ID,
		TargetID:          targetID,
		AllocationID:      allocationID,
		Incarnation:       1,
		OperationID:       opID,
		SessionGeneration: 1,
		ControlGeneration: 1,
		ControlPaused:     true,
		DispatchState:     store.DesktopDispatchNone,
		CreatedByID:       caller.PrincipalID,
	}
	owner := &store.DesktopParticipant{
		PrincipalID:   caller.PrincipalID,
		PrincipalKind: caller.PrincipalKind,
		Role:          store.DesktopRoleOwner,
		GrantSource:   "creator",
	}
	winner, created, err := h.deps.Store().BeginDesktopCreate(r.Context(), in, d, owner)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to record create intent")
		return
	}
	// A concurrent submission under the same key lost the insert: it resumes
	// the winner's operation instead of reserving or dispatching itself.
	h.resumeCreate(w, r, project, caller, winner, paramsHash, !created)
}

// resumeCreate drives the intent to its current result. Both the winner and
// every replay run it under one per-operation lock, so exactly one attempt at
// a time charges and dispatches, and each later attempt observes the outcome.
func (h *Handlers) resumeCreate(w http.ResponseWriter, r *http.Request, project *store.Project, caller Caller, intent *store.DesktopCreateIntent, paramsHash string, replay bool) {
	unlock := h.lockDesktopDelete("create:" + intent.ID)
	defer unlock()

	ctx := r.Context()
	cur, err := h.deps.Store().GetDesktopCreateIntent(ctx, intent.ProjectID, intent.CallerKind, intent.CallerID, intent.RequestID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to read create intent")
		return
	}
	intent = cur
	d, err := h.deps.Store().GetDesktop(ctx, intent.DesktopID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to load desktop for create intent")
		return
	}

	// A replay is the creator's own operation, but it only continues, and only
	// answers, for a caller who is still an eligible participant of the
	// desktop. A removed participant is denied exactly like any other
	// ineligible caller: no result, no provisioning step, no restored grant.
	if _, ok, perr := h.loadEligibleParticipant(ctx, d, caller.PrincipalID, caller.IsDevUser); perr != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
		return
	} else if !ok {
		writeErr(w, http.StatusForbidden, "participant_not_eligible", "caller is not an eligible desktop participant in this project")
		return
	}

	if intent.ParamsHash != paramsHash {
		writeErr(w, http.StatusConflict, ErrCodeRequestIDConflict, "request_id was already used with different parameters")
		return
	}

	if intent.FailureCode != "" {
		writeErr(w, intent.FailureStatus, intent.FailureCode, "desktop create was refused; replay of the same request returns the same refusal")
		return
	}
	if d.DeletedAt != nil || intent.DesiredState == store.DesktopIntentDesiredDeleted ||
		d.Status == store.DesktopStatusDeleting || d.Status == store.DesktopStatusDeleted {
		// Terminal deduplication evidence: never resurrect.
		writeErr(w, http.StatusGone, ErrCodeDesktopDeleted, "the desktop created by this request was deleted")
		return
	}
	if d.Status == store.DesktopStatusProvisioning {
		var refused bool
		d, refused = h.advanceCreate(ctx, w, d, intent)
		if refused {
			return
		}
	}
	resp, err := h.buildDesktopResponse(ctx, d, caller, nil)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to build desktop response")
		return
	}
	code := http.StatusCreated
	if replay {
		code = http.StatusOK
	}
	writeJSON(w, code, resp)
}

// refusalFor maps a definitive broker refusal (nothing was created) to its
// HTTP answer. ok=false means the outcome is uncertain.
func refusalFor(err error) (status int, code, msg string, ok bool) {
	switch {
	case errors.Is(err, desktop.ErrUnverifiedSource):
		return http.StatusUnprocessableEntity, ErrCodeSourceUnverified, sourceUnverifiedMessage, true
	case errors.Is(err, desktop.ErrIsolatedProviderRequired):
		return http.StatusUnprocessableEntity, ErrCodeIsolatedProviderRequired, "runtime broker has no isolated desktop provider; desktop sessions never run on the Hub or Runtime Broker host", true
	case errors.Is(err, desktop.ErrDesktopWorkloadUnsupported):
		return http.StatusUnprocessableEntity, "desktop_workload_unsupported", "runtime broker target does not support desktops workload", true
	case errors.Is(err, desktop.ErrDesktopWorkloadDisabled):
		return http.StatusUnprocessableEntity, "desktop_workload_disabled", "runtime broker has not locally opted in to desktops workload", true
	case errors.Is(err, desktop.ErrDesktopCapacityExhausted):
		return http.StatusConflict, "desktop_capacity_exhausted", "runtime broker desktop capacity exhausted", true
	case errors.Is(err, desktop.ErrProjectBindingMismatch):
		return http.StatusForbidden, "project_binding_mismatch", "runtime broker desktop source is bound to a different project", true
	case errors.Is(err, desktop.ErrBindingRetired):
		return http.StatusConflict, "binding_retired", "runtime broker desktop source binding is retired; the operator must reprovision it", true
	case errors.Is(err, desktop.ErrAllocationReleased):
		return http.StatusGone, ErrCodeDesktopDeleted, "the broker released or cancelled this allocation", true
	}
	return 0, "", "", false
}

// advanceCreate charges capacity and dispatches the recorded operation to the
// broker, then commits the result with a guarded transition. It returns the
// row to report, or refused=true after writing the HTTP error itself.
func (h *Handlers) advanceCreate(ctx context.Context, w http.ResponseWriter, d *store.Desktop, intent *store.DesktopCreateIntent) (_ *store.Desktop, refused bool) {
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop broker adapter is not configured")
		return d, true
	}

	// The placement intent is held across the charge and the dispatch so a
	// reconciliation pass never reads the desktop as absent in between.
	withdrawIntent := func() {}
	if pc, ok := adapter.(PlacementIntentController); ok {
		if withdraw, ok := pc.BeginDesktopPlacement(d.BrokerID, d.ID); ok {
			withdrawIntent = withdraw
			defer withdraw()
		}
	}

	adm := h.admitAndMarkAttempted(ctx, adapter, d)
	if adm.failCode != "" {
		if adm.definitive {
			// Nothing was charged or dispatched: a definitive refusal.
			h.failCreate(ctx, d, adm.status, adm.failCode)
		}
		writeErr(w, adm.status, adm.failCode, adm.failMsg)
		return d, true
	}
	if adm.superseded {
		h.writeCreateSuperseded(w)
		return d, true
	}
	d = adm.d
	attemptRev := d.Revision

	spec := desktop.CreateSpec{
		OperationID: d.OperationID, AllocationID: d.AllocationID, Incarnation: d.Incarnation,
		ProjectID: d.ProjectID, DesktopID: d.ID, Name: d.Name,
		SessionGen: d.SessionGeneration, ControlGen: d.ControlGeneration, Revision: attemptRev,
	}
	allocID, err := adapter.CreateDesktop(ctx, d.BrokerID, d.TargetID, spec)
	if err == nil && allocID != d.AllocationID {
		err = desktop.ErrOperationMismatch
	}
	if err != nil {
		if errors.Is(err, desktop.ErrBrokerDraining) {
			// A drain is operator-transient and the broker refused before it
			// reserved anything: undo the attempt and hand the charge back, so
			// the same request_id can proceed once the drain is lifted.
			no := false
			if _, terr := h.deps.Store().TransitionDesktop(ctx, d.ID, store.DesktopWriteGuard{
				AllocationID: d.AllocationID, Incarnation: d.Incarnation, OperationID: d.OperationID,
				ExpectedRevision: attemptRev, PermittedStatuses: []string{store.DesktopStatusProvisioning},
				AllowQuarantined: true,
			}, store.DesktopTransition{DispatchState: store.DesktopDispatchNone, Quarantine: &no}); terr == nil {
				h.releaseDesktopBudget(ctx, d.BrokerID, d.ID)
			}
			writeErr(w, http.StatusServiceUnavailable, "broker_draining", "runtime broker is draining desktops; no new desktop placement")
			return d, true
		}
		if status, code, msg, definitive := refusalFor(err); definitive {
			h.failCreateDispatched(ctx, d, attemptRev, status, code)
			writeErr(w, status, code, msg)
			return d, true
		}
		if errors.Is(err, desktop.ErrReconciliationRequired) {
			// The broker admits nothing until provider inventory has been
			// reconciled. Release this request's placement intent, then
			// reconcile; no per-desktop lock is held across the broker calls.
			// The same request ID retries.
			withdrawIntent()
			_, _ = h.ReconcileBroker(ctx, d.BrokerID)
			writeErr(w, http.StatusServiceUnavailable, "broker_reconciling", "the runtime broker is reconciling its provider inventory; retry with the same request_id")
			return d, true
		}
		// Once this request's own intent is withdrawn, a broker that settled
		// the desktop itself (its source failed to start in this incarnation)
		// positively confirms no allocation exists: a definitive failure.
		withdrawIntent()
		if allocationConfirmedAbsent(ctx, adapter, d.BrokerID, d.ID) {
			h.failCreateDispatched(ctx, d, attemptRev, http.StatusBadGateway, "broker_create_failed")
			writeErr(w, http.StatusBadGateway, "broker_create_failed", "the runtime broker could not start the desktop")
			return d, true
		}
		// Uncertain: the broker may hold the allocation. Quarantine it and
		// keep the charge until an authoritative provider answer.
		writeErr(w, http.StatusBadGateway, ErrCodeBrokerCreateUncertain, "the runtime broker create outcome is unknown; retry with the same request_id")
		return d, true
	}

	no := false
	committed, err := h.deps.Store().TransitionDesktop(ctx, d.ID, store.DesktopWriteGuard{
		AllocationID: d.AllocationID, Incarnation: d.Incarnation, OperationID: d.OperationID,
		ExpectedRevision: attemptRev, PermittedStatuses: []string{store.DesktopStatusProvisioning},
		AllowQuarantined: true,
	}, store.DesktopTransition{
		Status: store.DesktopStatusRunning, DispatchState: store.DesktopDispatchConfirmed, Quarantine: &no,
	})
	if err != nil {
		// A stale success: cancellation or deletion committed on this same
		// incarnation first. The terminal state stands; the physical
		// allocation is cleaned up and its capacity released once, or stays
		// retained and quarantined until that is confirmed.
		h.cleanupStaleSuccess(ctx, d.ID)
		h.writeCreateSuperseded(w)
		return d, true
	}
	return committed, false
}

// admission is the outcome of admitAndMarkAttempted.
type admission struct {
	d          *store.Desktop // the attempted row when admitted
	superseded bool           // the create was cancelled before dispatch
	failCode   string         // non-empty: the create stops here with this answer
	failMsg    string
	status     int
	definitive bool // failCode is a final refusal of the recorded intent
}

// admitAndMarkAttempted is the single choke point between the Hub's recorded
// intent and the broker dispatch: it reads the current row, takes the budget
// charge and commits the write-ahead "attempted" fact. It holds the same
// per-desktop lifecycle lock as Delete and teardown, so an in-process delete
// cannot land between the read and the Attempted commit; no provider I/O runs
// under that lock. Another Hub process holds no such lock, so a failed
// Attempted commit re-reads the authoritative row and compensates the charge
// ONLY when the durable row proves that exact operation was cancelled before
// any dispatch (deleted, dispatch none or refused). A failed commit, a 410 or
// a cancelled request alone never releases a charge a competing writer's
// dispatch may still need.
func (h *Handlers) admitAndMarkAttempted(ctx context.Context, adapter BrokerAdapter, d *store.Desktop) admission {
	unlock := h.lockDesktopDelete(d.ID)
	defer unlock()

	cur, err := h.deps.Store().GetDesktop(ctx, d.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return admission{superseded: true}
		}
		return admission{failCode: "store_error", failMsg: "failed to load desktop for create", status: http.StatusInternalServerError}
	}
	if cur.DeletedAt != nil || cur.OperationID != d.OperationID ||
		cur.Status == store.DesktopStatusDeleting || cur.Status == store.DesktopStatusDeleted {
		// Cancelled before any charge was taken.
		return admission{superseded: true}
	}
	if cur.Status != store.DesktopStatusProvisioning {
		// Another Hub process already advanced this create: the retry reads it.
		return admission{failCode: "create_conflict", failMsg: "another attempt is advancing this create; retry the same request_id", status: http.StatusServiceUnavailable}
	}
	d = cur

	// Budget charge on the shared broker ledger, keyed by the desktop ID:
	// Admit replays a held charge, so a recovered operation never charges
	// twice. Placement and budget refusals come back as typed answers.
	broker, err := h.deps.Store().GetRuntimeBroker(ctx, d.BrokerID)
	if err != nil {
		return admission{failCode: "capacity_unavailable", failMsg: "capacity could not be reserved; retry the same request_id", status: http.StatusServiceUnavailable}
	}
	charged, errCode, errMsg, status := h.admitDesktopBudget(ctx, adapter, broker, d.ID)
	if errCode != "" {
		return admission{failCode: errCode, failMsg: errMsg, status: status, definitive: errCode == "desktop_budget_exhausted"}
	}
	if charged {
		h.hookMu.RLock()
		hook := h.afterBudgetAdmitHook
		h.hookMu.RUnlock()
		if hook != nil {
			hook(d.BrokerID, d.ID)
		}
	}

	// Write-ahead dispatch fact: from here a lost reply leaves the row
	// quarantined, never silently "not dispatched".
	yes := true
	guard := store.DesktopWriteGuard{
		AllocationID: d.AllocationID, Incarnation: d.Incarnation, OperationID: d.OperationID,
		ExpectedRevision: d.Revision, PermittedStatuses: []string{store.DesktopStatusProvisioning},
		AllowQuarantined: true,
	}
	attempted, err := h.deps.Store().TransitionDesktop(ctx, d.ID, guard, store.DesktopTransition{
		DispatchState: store.DesktopDispatchAttempted, Quarantine: &yes, QuarantineReason: "broker dispatch outcome unresolved",
	})
	if err == nil {
		return admission{d: attempted}
	}

	// Re-read the authoritative row (another Hub process may have won).
	latest, gerr := h.deps.Store().GetDesktop(ctx, d.ID)
	switch {
	case gerr == nil && latest.OperationID == d.OperationID && latest.DeletedAt != nil &&
		(latest.DispatchState == store.DesktopDispatchNone || latest.DispatchState == store.DesktopDispatchRefused):
		// Durable cancellation of this exact pre-dispatch operation: no
		// dispatch can follow, so the late charge is handed back (idempotent,
		// keyed by the desktop ID). A release failure keeps the charge with
		// the deleting row: the next Delete or reconciliation clears it.
		h.releaseDesktopBudget(ctx, d.BrokerID, d.ID)
		return admission{superseded: true}
	case gerr == nil && latest.DeletedAt != nil:
		// Cancelled after another writer recorded a dispatch: the charge
		// belongs to that dispatch and its teardown. Keep it.
		return admission{superseded: true}
	case errors.Is(err, store.ErrVersionConflict) || errors.Is(err, store.ErrNotFound):
		// A competing writer won (not a cancellation): its charge is the one
		// this create replayed. Keep it and let the client retry.
		return admission{failCode: "create_conflict", failMsg: "another attempt is advancing this create; retry the same request_id", status: http.StatusServiceUnavailable}
	default:
		// A store failure is not a cancellation: keep the charge; a retry
		// of the same request_id replays it and resumes.
		return admission{failCode: "store_error", failMsg: "failed to record the dispatch attempt", status: http.StatusInternalServerError}
	}
}

func (h *Handlers) writeCreateSuperseded(w http.ResponseWriter) {
	writeErr(w, http.StatusGone, ErrCodeDesktopDeleted, "the desktop create was cancelled before it completed")
}

// cleanupStaleSuccess tears down an allocation whose create succeeded after
// the desktop was cancelled. Errors leave the row deleting with its charge
// retained; a later Delete or sweep resumes the same teardown.
func (h *Handlers) cleanupStaleSuccess(ctx context.Context, desktopID string) {
	unlock := h.lockDesktopDelete(desktopID)
	defer unlock()
	cur, err := h.deps.Store().GetDesktop(ctx, desktopID)
	if err != nil || cur.DeletedAt == nil || cur.CapacityReleased {
		return
	}
	_, _ = h.teardown(ctx, cur)
}

// failCreate records a definitive pre-dispatch refusal and releases whatever
// was charged, once.
func (h *Handlers) failCreate(ctx context.Context, d *store.Desktop, status int, code string) {
	_, _ = h.deps.Store().TransitionDesktop(ctx, d.ID, *d.GuardFor(store.DesktopStatusProvisioning), store.DesktopTransition{
		Status: store.DesktopStatusError, FailureCode: code, FailureStatus: status,
	})
	h.finishRefused(ctx, d.ID)
}

// failCreateDispatched is failCreate after a dispatch was attempted and the
// broker definitively refused.
func (h *Handlers) failCreateDispatched(ctx context.Context, d *store.Desktop, rev int64, status int, code string) {
	no := false
	g := d.GuardFor(store.DesktopStatusProvisioning)
	g.AllowQuarantined = true
	g.ExpectedRevision = rev
	_, _ = h.deps.Store().TransitionDesktop(ctx, d.ID, *g, store.DesktopTransition{
		Status: store.DesktopStatusError, DispatchState: store.DesktopDispatchRefused, Quarantine: &no,
		FailureCode: code, FailureStatus: status,
	})
	h.finishRefused(ctx, d.ID)
}

func (h *Handlers) finishRefused(ctx context.Context, desktopID string) {
	unlock := h.lockDesktopDelete(desktopID)
	defer unlock()
	deleting, err := h.deps.Store().MarkDesktopDeleting(ctx, desktopID, h.deps.Now())
	if err != nil {
		return
	}
	h.closeGuestSessions(ctx, deleting)
	if deleting.CapacityReleased {
		return
	}
	_, _ = h.teardown(ctx, deleting)
}

type teardownResult struct {
	Desktop        *store.Desktop
	NewlyReleased  bool
	BrokerReleased bool
}

type teardownError struct {
	status    int
	code, msg string
}

// teardown deletes the broker allocation and releases capacity exactly once.
// Capacity is released only on proof: the broker released a live allocation,
// or it holds its own record that it did, or the Hub never dispatched. An
// empty local manager after a restart, a missing row or a label never prove
// absence, so an unconfirmed teardown keeps the row deleting with its charge
// retained and is retried by the next Delete.
func (h *Handlers) teardown(ctx context.Context, deleting *store.Desktop) (*teardownResult, *teardownError) {
	// Only "none"/"refused" on an intent-created row prove that no broker
	// resource was ever created; rows from before intents have no such fact.
	noResource := deleting.OperationID != "" &&
		(deleting.DispatchState == store.DesktopDispatchNone || deleting.DispatchState == store.DesktopDispatchRefused)

	// When the Hub provably never dispatched (or the broker definitively
	// refused), nothing exists on the broker and it is not contacted: a Delete
	// there would retire a bound source for a desktop that never attached. A
	// dispatch after cancellation is impossible, because the write-ahead
	// "attempted" transition is refused for a deleting row.
	brokerReleased := false
	if !noResource && deleting.BrokerID != "" && deleting.AllocationID != "" {
		adapter := h.deps.BrokerAdapter()
		if adapter == nil {
			return nil, &teardownError{http.StatusServiceUnavailable, "broker_teardown_failed", "desktop broker adapter unavailable; retry delete to release capacity"}
		}
		if mc, ok := adapter.(ManagementClient); ok {
			rel, terr := h.teardownViaManagement(ctx, mc, deleting)
			if terr != nil {
				return nil, terr
			}
			brokerReleased = rel
		} else {
			rel, delErr := adapter.DeleteDesktop(ctx, deleting.BrokerID, deleting.AllocationID)
			if delErr != nil {
				return nil, &teardownError{http.StatusServiceUnavailable, "broker_teardown_failed", "runtime broker unreachable during teardown; retry delete to release capacity"}
			}
			brokerReleased = rel
			// An unverified fixed console is not a managed resource: retiring its
			// local saved record is authorized cleanup that never stops or dials
			// the external machine, so no absence proof exists or is required.
			if !brokerReleased && !h.sourceUnverified(deleting) {
				pres, perr := adapter.InspectAllocation(ctx, deleting.BrokerID, deleting.AllocationID)
				if perr != nil || pres != desktop.AllocationAbsent {
					return nil, &teardownError{http.StatusServiceUnavailable, "broker_absence_unconfirmed", "the broker cannot confirm the allocation is gone; capacity is retained until authoritative reconciliation"}
				}
			}
		}
	}

	finalized, newlyReleased, err := h.deps.Store().MarkDesktopCapacityReleased(ctx, deleting.ID)
	if err != nil {
		return nil, &teardownError{http.StatusInternalServerError, "store_error", "failed to finalize desktop capacity release"}
	}
	// The budget charge follows the confirmed capacity release. Release is
	// idempotent; a failure leaves it to the next Delete or reconciliation.
	if finalized.BrokerID != "" {
		h.releaseDesktopBudget(ctx, finalized.BrokerID, finalized.ID)
	}
	return &teardownResult{Desktop: finalized, NewlyReleased: newlyReleased, BrokerReleased: brokerReleased}, nil
}
