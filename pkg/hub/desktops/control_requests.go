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
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CreateControlRequestRequest is the JSON payload for
// POST /api/v1/desktops/{id}/control/requests (Ask for Control).
type CreateControlRequestRequest struct {
	ConnectionID              string `json:"connection_id"`
	AllocationID              string `json:"allocation_id,omitempty"`
	ExpectedSessionGeneration *int64 `json:"expected_session_generation,omitempty"`
	ExpectedControlGeneration *int64 `json:"expected_control_generation,omitempty"`
}

// DeclineControlRequestRequest is the optional JSON payload for
// POST /api/v1/desktops/{id}/control/requests/{requestId}/decline.
type DeclineControlRequestRequest struct {
	ConnectionID string `json:"connection_id,omitempty"`
}

// ControlRequestResponse is the sanitized projection of one pending Ask for
// Control request. Display labels never carry raw identifiers or private
// contact data; the requester connection id is the exact Pass destination.
type ControlRequestResponse struct {
	RequestID             string    `json:"request_id"`
	RequesterPrincipalID  string    `json:"requester_principal_id"`
	RequesterConnectionID string    `json:"requester_connection_id,omitempty"`
	RequesterDisplayName  string    `json:"requester_display_name"`
	RequesterTabLabel     string    `json:"requester_tab_label"`
	RequesterRole         string    `json:"requester_role"`
	SessionGeneration     int64     `json:"session_generation"`
	ControlGeneration     int64     `json:"control_generation"`
	CreatedAt             time.Time `json:"created_at"`
}

// Control request outcome reasons surfaced to the requester. They carry no
// identifiers beyond the requester's own request and tab.
const (
	ControlRequestOutcomeDeclined = "declined" // the active driver declined
	ControlRequestOutcomeCanceled = "canceled" // the requester withdrew it
	ControlRequestOutcomeExpired  = "expired"  // a binding stopped matching
)

// controlRequestOutcomeTTL bounds how long a settled request outcome stays
// readable by its requester.
const controlRequestOutcomeTTL = 2 * time.Minute

// ControlRequestOutcomeResponse tells a requester why one of its own requests
// is no longer pending. It is projected only to the requesting principal.
type ControlRequestOutcomeResponse struct {
	RequestID             string    `json:"request_id"`
	RequesterConnectionID string    `json:"requester_connection_id"`
	Reason                string    `json:"reason"`
	At                    time.Time `json:"at"`
}

type controlRequestOutcome struct {
	requestID   string
	principalID string
	reason      string
	at          time.Time
}

// controlRequest is one tab-specific Ask for Control bound to the requester's
// exact connection and grant and to the driver, allocation and generations
// observed when it was made. It lives only in Hub memory for the single-Hub
// pilot: a request is meaningful only while its requester connection is live
// on this Hub's broker adapter, so nothing durable is needed and nothing can
// outlive the bindings that make it valid.
type controlRequest struct {
	ID                    string
	DesktopID             string
	RequesterPrincipalID  string
	RequesterKind         string
	RequesterConnectionID string
	RequesterGrantID      string
	RequesterTabLabel     string
	RequesterRole         string
	AllocationID          string
	SessionGeneration     int64
	ControlGeneration     int64
	DriverPrincipalID     string
	DriverConnectionID    string
	CreatedAt             time.Time
}

// controlRequestQueue holds pending requests per desktop. All invalidation
// is fail-closed: a request is dropped the moment any binding stops matching
// (withdrawal, requester disconnect, requester demotion, revocation or
// authority loss, or a driver, control or session generation change). There
// is no timeout and no automatic takeover.
type controlRequestQueue struct {
	mu        sync.Mutex
	byDesktop map[string][]*controlRequest
	// outcomes holds the latest settled outcome per desktop and requester
	// connection id, in memory only and expired after controlRequestOutcomeTTL.
	outcomes map[string]map[string]controlRequestOutcome
}

// maxPendingControlRequestsPerDesktop bounds Hub memory per desktop: live
// connections are already capped by the multiplexer, but an entry whose tab
// has since closed is only pruned lazily, so a churning requester could
// otherwise accumulate stale entries between status reads. The oldest entry
// is dropped when the cap is exceeded.
const maxPendingControlRequestsPerDesktop = 32

func (q *controlRequestQueue) add(r *controlRequest) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.byDesktop == nil {
		q.byDesktop = make(map[string][]*controlRequest)
	}
	delete(q.outcomes[r.DesktopID], r.RequesterConnectionID)
	kept := q.byDesktop[r.DesktopID][:0]
	for _, cur := range q.byDesktop[r.DesktopID] {
		if cur.RequesterConnectionID != r.RequesterConnectionID {
			kept = append(kept, cur)
		}
	}
	kept = append(kept, r)
	if excess := len(kept) - maxPendingControlRequestsPerDesktop; excess > 0 {
		for i := 0; i < excess; i++ {
			kept[i] = nil
		}
		kept = append(kept[:0], kept[excess:]...)
	}
	q.byDesktop[r.DesktopID] = kept
}

func (q *controlRequestQueue) list(desktopID string) []*controlRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	src := q.byDesktop[desktopID]
	out := make([]*controlRequest, len(src))
	copy(out, src)
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (q *controlRequestQueue) get(desktopID, id string) *controlRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range q.byDesktop[desktopID] {
		if r.ID == id {
			return r
		}
	}
	return nil
}

func (q *controlRequestQueue) remove(desktopID, id, reason string) bool {
	return q.retain(desktopID, reason, func(r *controlRequest) bool { return r.ID != id }) > 0
}

func (q *controlRequestQueue) dropDesktop(desktopID string) {
	q.retain(desktopID, ControlRequestOutcomeExpired, func(*controlRequest) bool { return false })
}

func (q *controlRequestQueue) dropPrincipal(desktopID, principalID string) {
	q.retain(desktopID, ControlRequestOutcomeExpired, func(r *controlRequest) bool { return r.RequesterPrincipalID != principalID })
}

// outcomesFor returns the unexpired settled outcomes of principalID's own
// requests on desktopID, oldest first.
func (q *controlRequestQueue) outcomesFor(desktopID, principalID string, now time.Time) []ControlRequestOutcomeResponse {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []ControlRequestOutcomeResponse
	for connID, o := range q.outcomes[desktopID] {
		if now.Sub(o.at) > controlRequestOutcomeTTL {
			delete(q.outcomes[desktopID], connID)
			continue
		}
		if o.principalID != principalID {
			continue
		}
		out = append(out, ControlRequestOutcomeResponse{RequestID: o.requestID, RequesterConnectionID: connID, Reason: o.reason, At: o.at})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// retain keeps only requests for which keep returns true, records reason as
// the outcome of each dropped request, and reports how many were dropped.
func (q *controlRequestQueue) retain(desktopID, reason string, keep func(*controlRequest) bool) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	src := q.byDesktop[desktopID]
	if len(src) == 0 {
		return 0
	}
	kept := src[:0]
	dropped := 0
	for _, r := range src {
		if keep(r) {
			kept = append(kept, r)
		} else {
			dropped++
			if q.outcomes == nil {
				q.outcomes = make(map[string]map[string]controlRequestOutcome)
			}
			if q.outcomes[desktopID] == nil {
				q.outcomes[desktopID] = make(map[string]controlRequestOutcome)
			}
			q.outcomes[desktopID][r.RequesterConnectionID] = controlRequestOutcome{
				requestID: r.ID, principalID: r.RequesterPrincipalID, reason: reason, at: time.Now().UTC(),
			}
		}
	}
	if len(kept) == 0 {
		delete(q.byDesktop, desktopID)
	} else {
		q.byDesktop[desktopID] = kept
	}
	return dropped
}

// controlRequestStillValid re-verifies every binding of r against the
// authoritative desktop row, the live host gate and the requester's current
// grant. Any mismatch means the request must be dropped.
func (h *Handlers) controlRequestStillValid(ctx context.Context, d *store.Desktop, st desktop.GateStatus, r *controlRequest) bool {
	if r.AllocationID != d.AllocationID || (st.InstanceID != "" && st.InstanceID != d.AllocationID) {
		return false
	}
	if r.ControlGeneration != d.ControlGeneration || st.ControlGeneration != d.ControlGeneration {
		return false
	}
	if r.SessionGeneration != d.SessionGeneration || st.SessionGeneration != d.SessionGeneration {
		return false
	}
	if d.ControlPaused || d.PendingOperatorID != "" || d.ActiveOperatorID != r.DriverPrincipalID {
		return false
	}
	if st.ControlPaused || st.ActiveOperatorID != r.DriverPrincipalID || st.DrivingConnID != r.DriverConnectionID {
		return false
	}
	if err := h.checkLiveViewerGrant(ctx, d.BrokerID, d.ID, d.AllocationID, r.RequesterConnectionID, r.RequesterPrincipalID, r.RequesterGrantID); err != nil {
		return false
	}
	part, eligible, err := h.loadEligibleParticipant(ctx, d, r.RequesterPrincipalID, false)
	if err != nil || !eligible || part.ID != r.RequesterGrantID || !store.DesktopRoleCanOperate(part.Role) {
		return false
	}
	return true
}

// liveControlRequests prunes stale requests for d and returns the sanitized
// projection of those still valid. hostOK=false (host unreachable or on a
// different allocation) returns no requests without pruning: nothing can be
// verified, and control is unavailable anyway.
// The requester connection id is projected only to the audience that acts on
// it: the current driver (who binds a Pass to it) and the requester's own
// entry; unrelated viewers and administrators see the entry without it.
func (h *Handlers) liveControlRequests(ctx context.Context, d *store.Desktop, st desktop.GateStatus, hostOK bool, displayByID map[string]string, callerID string, callerIsDriver bool) []ControlRequestResponse {
	pending := h.requests.list(d.ID)
	if len(pending) == 0 || !hostOK {
		return nil
	}
	out := make([]ControlRequestResponse, 0, len(pending))
	for _, r := range pending {
		if !h.controlRequestStillValid(ctx, d, st, r) {
			h.requests.remove(d.ID, r.ID, ControlRequestOutcomeExpired)
			continue
		}
		name := displayByID[r.RequesterPrincipalID]
		if name == "" {
			name = h.resolvePrincipalDisplayName(ctx, r.RequesterPrincipalID, r.RequesterKind)
		}
		connID := ""
		if callerIsDriver || callerID == r.RequesterPrincipalID {
			connID = r.RequesterConnectionID
		}
		out = append(out, ControlRequestResponse{
			RequestID:             r.ID,
			RequesterPrincipalID:  r.RequesterPrincipalID,
			RequesterConnectionID: connID,
			RequesterDisplayName:  name,
			RequesterTabLabel:     r.RequesterTabLabel,
			RequesterRole:         r.RequesterRole,
			SessionGeneration:     r.SessionGeneration,
			ControlGeneration:     r.ControlGeneration,
			CreatedAt:             r.CreatedAt,
		})
	}
	return out
}

// validateRequestForPass checks that request id names a still-valid request
// from exactly target on targetConnID addressed to the calling driver at the
// current bindings. A stale or mismatched request is dropped and false is
// returned so the caller refuses the Pass without substituting anything.
func (h *Handlers) validateRequestForPass(ctx context.Context, d *store.Desktop, st desktop.GateStatus, id string, caller Caller, drivingConnID string, target *store.DesktopParticipant, targetConnID string) bool {
	r := h.requests.get(d.ID, id)
	if r == nil {
		return false
	}
	ok := r.RequesterPrincipalID == target.PrincipalID &&
		r.RequesterConnectionID == targetConnID &&
		r.RequesterGrantID == target.ID &&
		r.DriverPrincipalID == caller.PrincipalID &&
		(drivingConnID == "" || r.DriverConnectionID == drivingConnID) &&
		h.controlRequestStillValid(ctx, d, st, r)
	if !ok {
		h.requests.remove(d.ID, id, ControlRequestOutcomeExpired)
	}
	return ok
}

// handleControlRequestCreate serves POST /api/v1/desktops/{id}/control/requests.
// An eligible, connected human Owner or Operator tab asks the current human
// driver for control. The request is tab-specific and bound to the observed
// driver connection, allocation and generations. It is refused when the
// desktop is free (Take instead), when another tab of the same human drives
// (Move Control Here instead), when an agent drives (takeover is not
// supported), on Watch-only desktops, and for viewers and agents.
func (h *Handlers) handleControlRequestCreate(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller) {
	var req CreateControlRequestRequest
	if err := decodeBoundedJSON(w, r, &req, false); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
		return
	}
	req.ConnectionID = strings.TrimSpace(req.ConnectionID)
	if req.ConnectionID == "" {
		writeErr(w, http.StatusBadRequest, "invalid_input", "connection_id is required to ask for control")
		return
	}
	part, eligible, err := h.loadEligibleParticipant(r.Context(), d, caller.PrincipalID, caller.IsDevUser)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
		return
	}
	if !eligible {
		writeErr(w, http.StatusForbidden, "not_a_participant", "caller is not a participant on this desktop")
		return
	}
	if caller.PrincipalKind != store.DesktopPrincipalHuman || part.PrincipalKind != store.DesktopPrincipalHuman {
		writeErr(w, http.StatusForbidden, "agent_request_unsupported", "control requests are supported for human participants only")
		return
	}
	if !store.DesktopRoleCanOperate(part.Role) {
		writeErr(w, http.StatusForbidden, "viewer_cannot_request", "viewers cannot ask for control")
		return
	}
	if h.rejectIfWatchOnly(w, r, d) {
		return
	}
	if reqAlloc := strings.TrimSpace(req.AllocationID); reqAlloc != "" && reqAlloc != d.AllocationID {
		writeErr(w, http.StatusConflict, "allocation_mismatch", "allocation_id does not match the current desktop allocation")
		return
	}
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop broker adapter unavailable")
		return
	}
	st, ok := adapter.StreamStatus(r.Context(), d.BrokerID, d.ID)
	if !ok {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop host is currently unreachable")
		return
	}
	d = h.reconcileSessionGeneration(r.Context(), d, st)
	if st.InstanceID != "" && st.InstanceID != d.AllocationID {
		writeErr(w, http.StatusConflict, "allocation_mismatch", "desktop host allocation does not match current desktop allocation")
		return
	}
	if d.PendingOperatorID != "" {
		writeErr(w, http.StatusConflict, "control_transition_in_flight", "another control transition is in flight; try again once it settles")
		return
	}
	if d.ControlPaused || d.ActiveOperatorID == "" || st.ControlPaused || st.ActiveOperatorID == "" || st.DrivingConnID == "" {
		writeErr(w, http.StatusConflict, "control_free", "no one is driving this desktop; take control directly")
		return
	}
	if st.ControlGeneration != d.ControlGeneration || st.ActiveOperatorID != d.ActiveOperatorID {
		writeErr(w, http.StatusConflict, "control_not_active", "desktop control is not confirmed active on host")
		return
	}
	if d.ActiveOperatorID == caller.PrincipalID {
		writeErr(w, http.StatusConflict, "same_human_driver", "another tab of yours is driving this desktop; use Move Control Here")
		return
	}
	if d.ActiveOperatorKind != store.DesktopPrincipalHuman {
		writeErr(w, http.StatusConflict, "agent_driver_request_unsupported", "an agent is driving this desktop; asking it for control is not supported")
		return
	}
	if req.ExpectedSessionGeneration != nil && *req.ExpectedSessionGeneration != d.SessionGeneration {
		writeErr(w, http.StatusConflict, "session_generation_mismatch", "expected_session_generation does not match the current desktop session generation")
		return
	}
	if req.ExpectedControlGeneration != nil && *req.ExpectedControlGeneration != d.ControlGeneration {
		writeErr(w, http.StatusConflict, "control_generation_conflict", "expected_control_generation does not match the current control generation")
		return
	}
	if err := h.checkLiveViewerGrant(r.Context(), d.BrokerID, d.ID, d.AllocationID, req.ConnectionID, caller.PrincipalID, part.ID); err != nil {
		writeErr(w, http.StatusConflict, "target_connection_unavailable", "connection_id is not a live connection of the caller on this desktop")
		return
	}
	tabLabel := ""
	if live, lErr := adapter.LiveViewers(r.Context(), d.BrokerID, d.ID, d.AllocationID); lErr == nil {
		for _, v := range live {
			if v.ConnectionID == req.ConnectionID && v.PrincipalID == caller.PrincipalID {
				tabLabel = v.TabLabel
				break
			}
		}
	}
	if tabLabel == "" {
		writeErr(w, http.StatusConflict, "target_connection_unavailable", "connection_id is not a live connection of the caller on this desktop")
		return
	}

	// One pending request per tab: an identical re-ask returns the existing
	// request; a changed binding replaces it.
	status := http.StatusCreated
	var cr *controlRequest
	for _, existing := range h.requests.list(d.ID) {
		if existing.RequesterConnectionID == req.ConnectionID && h.controlRequestStillValid(r.Context(), d, st, existing) {
			cr = existing
			status = http.StatusOK
			break
		}
	}
	if cr == nil {
		cr = &controlRequest{
			ID:                    uuid.NewString(),
			DesktopID:             d.ID,
			RequesterPrincipalID:  caller.PrincipalID,
			RequesterKind:         store.DesktopPrincipalHuman,
			RequesterConnectionID: req.ConnectionID,
			RequesterGrantID:      part.ID,
			RequesterTabLabel:     tabLabel,
			RequesterRole:         part.Role,
			AllocationID:          d.AllocationID,
			SessionGeneration:     d.SessionGeneration,
			ControlGeneration:     d.ControlGeneration,
			DriverPrincipalID:     d.ActiveOperatorID,
			DriverConnectionID:    st.DrivingConnID,
			CreatedAt:             h.deps.Now().UTC(),
		}
		h.requests.add(cr)
	}
	requesterName := ""
	if names, nErr := h.loadRosterDisplayNames(r.Context(), d); nErr == nil {
		requesterName = names[cr.RequesterPrincipalID]
	}
	if requesterName == "" {
		requesterName = h.resolvePrincipalDisplayName(r.Context(), cr.RequesterPrincipalID, cr.RequesterKind)
	}
	writeJSON(w, status, ControlRequestResponse{
		RequestID:             cr.ID,
		RequesterPrincipalID:  cr.RequesterPrincipalID,
		RequesterConnectionID: cr.RequesterConnectionID,
		RequesterDisplayName:  requesterName,
		RequesterTabLabel:     cr.RequesterTabLabel,
		RequesterRole:         cr.RequesterRole,
		SessionGeneration:     cr.SessionGeneration,
		ControlGeneration:     cr.ControlGeneration,
		CreatedAt:             cr.CreatedAt,
	})
}

// handleControlRequestCancel serves
// DELETE /api/v1/desktops/{id}/control/requests/{requestId}: the requester
// withdraws their own pending request.
func (h *Handlers) handleControlRequestCancel(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller, requestID string) {
	if _, eligible, err := h.loadEligibleParticipant(r.Context(), d, caller.PrincipalID, caller.IsDevUser); err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
		return
	} else if !eligible {
		writeErr(w, http.StatusForbidden, "not_a_participant", "caller is not a participant on this desktop")
		return
	}
	cr := h.requests.get(d.ID, requestID)
	if cr == nil {
		writeErr(w, http.StatusNotFound, "request_not_found", "control request not found or no longer pending")
		return
	}
	if cr.RequesterPrincipalID != caller.PrincipalID {
		writeErr(w, http.StatusForbidden, "not_requester", "only the requester may cancel a control request")
		return
	}
	h.requests.remove(d.ID, requestID, ControlRequestOutcomeCanceled)
	writeJSON(w, http.StatusOK, map[string]any{
		"desktop_id": d.ID,
		"request_id": requestID,
		"canceled":   true,
	})
}

// handleControlRequestDecline serves
// POST /api/v1/desktops/{id}/control/requests/{requestId}/decline: the
// current active driver declines a pending request. An optional
// connection_id must be the driving tab.
func (h *Handlers) handleControlRequestDecline(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller, requestID string) {
	var req DeclineControlRequestRequest
	if err := decodeBoundedJSON(w, r, &req, true); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
		return
	}
	if _, eligible, err := h.loadEligibleParticipant(r.Context(), d, caller.PrincipalID, caller.IsDevUser); err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
		return
	} else if !eligible {
		writeErr(w, http.StatusForbidden, "not_a_participant", "caller is not a participant on this desktop")
		return
	}
	if d.ControlPaused || d.PendingOperatorID != "" || d.ActiveOperatorID != caller.PrincipalID {
		writeErr(w, http.StatusForbidden, "not_active_driver", "only the current active driver may decline a control request")
		return
	}
	if connID := strings.TrimSpace(req.ConnectionID); connID != "" {
		if adapter := h.deps.BrokerAdapter(); adapter != nil {
			if st, ok := adapter.StreamStatus(r.Context(), d.BrokerID, d.ID); ok && (st.DrivingConnID == "" || st.DrivingConnID != connID) {
				writeErr(w, http.StatusForbidden, "not_driving_connection", "only the active driving tab may decline a control request")
				return
			}
		}
	}
	cr := h.requests.get(d.ID, requestID)
	if cr == nil {
		writeErr(w, http.StatusNotFound, "request_not_found", "control request not found or no longer pending")
		return
	}
	h.requests.remove(d.ID, requestID, ControlRequestOutcomeDeclined)
	writeJSON(w, http.StatusOK, map[string]any{
		"desktop_id": d.ID,
		"request_id": requestID,
		"declined":   true,
	})
}
