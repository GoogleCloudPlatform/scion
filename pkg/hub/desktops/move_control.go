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
	"errors"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// MoveControlRequest is the JSON payload for
// POST /api/v1/desktops/{id}/control/move (design.md § Move Control Here).
// Every field is required: the move is an explicit intent bound to the
// observed allocation, session generation, control generation and the exact
// source and destination connections of the same authenticated human.
type MoveControlRequest struct {
	FromConnectionID          string `json:"from_connection_id"`
	ToConnectionID            string `json:"to_connection_id"`
	ExpectedAllocationID      string `json:"expected_allocation_id"`
	ExpectedSessionGeneration *int64 `json:"expected_session_generation"`
	ExpectedControlGeneration *int64 `json:"expected_control_generation"`
}

// handleControlMove serves POST /api/v1/desktops/{id}/control/move: a
// deliberate same-human move of the active driver's input from one of their
// tabs to another. Ordinary occupied Take stays denied; this is the only
// extension of the Gate 1 occupied-control rule. The move never falls back
// to Take and never selects a sibling tab: it fails closed on any stale or
// mismatched binding, serializes with Take, Pass, Release and revoke through
// executeControlTransition (which fences the old tab and releases held keys
// and buttons before the new tab may drive), and leaves control paused if
// the transfer fails after fencing.
func (h *Handlers) handleControlMove(w http.ResponseWriter, r *http.Request, project *store.Project, d *store.Desktop, caller Caller) {
	var req MoveControlRequest
	if err := decodeBoundedJSON(w, r, &req, false); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
		return
	}
	req.FromConnectionID = strings.TrimSpace(req.FromConnectionID)
	req.ToConnectionID = strings.TrimSpace(req.ToConnectionID)
	req.ExpectedAllocationID = strings.TrimSpace(req.ExpectedAllocationID)
	if req.FromConnectionID == "" || req.ToConnectionID == "" || req.ExpectedAllocationID == "" ||
		req.ExpectedSessionGeneration == nil || req.ExpectedControlGeneration == nil {
		writeErr(w, http.StatusBadRequest, "invalid_input", "from_connection_id, to_connection_id, expected_allocation_id, expected_session_generation and expected_control_generation are required to move control")
		return
	}
	if req.FromConnectionID == req.ToConnectionID {
		writeErr(w, http.StatusBadRequest, "invalid_input", "destination tab must differ from the driving tab")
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
	if !store.DesktopRoleCanOperate(part.Role) {
		writeErr(w, http.StatusForbidden, "viewer_cannot_operate", "viewers cannot hold active control")
		return
	}
	if caller.PrincipalKind != store.DesktopPrincipalHuman || part.PrincipalKind != store.DesktopPrincipalHuman {
		writeErr(w, http.StatusForbidden, "agent_move_unsupported", "moving control between tabs is supported for human participants only")
		return
	}
	if h.rejectIfWatchOnly(w, r, d) {
		return
	}
	if req.ExpectedAllocationID != d.AllocationID {
		writeErr(w, http.StatusConflict, "allocation_mismatch", "expected_allocation_id does not match the current desktop allocation")
		return
	}
	if d.PendingOperatorID != "" {
		writeErr(w, http.StatusConflict, "control_transition_in_flight", "another control transition is in flight")
		return
	}
	if d.ControlPaused || d.ActiveOperatorID != caller.PrincipalID {
		writeErr(w, http.StatusConflict, "not_active_driver", "only the current active driver may move control between their tabs")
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
	if *req.ExpectedSessionGeneration != d.SessionGeneration || st.SessionGeneration != d.SessionGeneration {
		writeErr(w, http.StatusConflict, "session_generation_mismatch", "expected_session_generation does not match the current desktop session generation")
		return
	}
	if *req.ExpectedControlGeneration != d.ControlGeneration || st.ControlGeneration != d.ControlGeneration {
		writeErr(w, http.StatusConflict, "control_generation_conflict", "expected_control_generation does not match the current control generation")
		return
	}
	if st.ControlPaused || st.ActiveOperatorID != caller.PrincipalID {
		writeErr(w, http.StatusConflict, "not_active_driver", "desktop control is not confirmed active for the caller on the host")
		return
	}
	if st.DrivingConnID == "" || req.FromConnectionID != st.DrivingConnID {
		writeErr(w, http.StatusForbidden, "not_driving_connection", "from_connection_id is not the current driving connection")
		return
	}
	// The destination must be a live connection of the same authenticated
	// human under the same current grant; a sibling owned by anyone else, a
	// closed tab, or a tab opened under a superseded grant is rejected.
	if err := h.checkLiveViewerGrant(r.Context(), d.BrokerID, d.ID, d.AllocationID, req.ToConnectionID, caller.PrincipalID, part.ID); err != nil {
		if errors.Is(err, desktop.ErrInstanceMismatch) {
			writeErr(w, http.StatusConflict, "allocation_mismatch", "desktop host allocation does not match current desktop allocation")
			return
		}
		writeErr(w, http.StatusConflict, "target_connection_unavailable", "to_connection_id is not a live connection of the caller on this desktop")
		return
	}

	h.executeControlTransition(w, r, d, d.ControlGeneration, caller.PrincipalID, store.DesktopPrincipalHuman, req.ToConnectionID, false, controlTransitionOpts{
		caller:                  caller,
		project:                 project,
		requireActiveOperatorID: caller.PrincipalID,
		requireHumanTarget:      true,
	})
}
