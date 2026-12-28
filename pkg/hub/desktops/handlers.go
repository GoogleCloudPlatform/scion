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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokerbudget"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokersettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const maxDesktopJSONBytes = 64 * 1024 // 64 KiB

type desktopDeleteLock struct {
	mu   sync.Mutex
	refs int
}

// Handlers serves all Project Desktops HTTP and WebSocket endpoints.
type Handlers struct {
	// requests holds pending Ask for Control requests per desktop.
	requests controlRequestQueue

	deps Deps

	hookMu               sync.RWMutex
	beforeCommitHook     func()
	afterBudgetAdmitHook func(brokerID, desktopID string)

	deleteMu    sync.Mutex
	deleteLocks map[string]*desktopDeleteLock

	// streamRevalidate overrides defaultStreamRevalidateInterval for this
	// handler set. It is fixed before the first request is served (tests set
	// it right after construction); it is never mutated afterwards.
	streamRevalidate time.Duration
}

func (h *Handlers) lockDesktopDelete(desktopID string) func() {
	h.deleteMu.Lock()
	if h.deleteLocks == nil {
		h.deleteLocks = make(map[string]*desktopDeleteLock)
	}
	dl, ok := h.deleteLocks[desktopID]
	if !ok {
		dl = &desktopDeleteLock{}
		h.deleteLocks[desktopID] = dl
	}
	dl.refs++
	h.deleteMu.Unlock()

	dl.mu.Lock()
	return func() {
		dl.mu.Unlock()
		h.deleteMu.Lock()
		dl.refs--
		if dl.refs == 0 {
			delete(h.deleteLocks, desktopID)
		}
		h.deleteMu.Unlock()
	}
}

// NewHandlers constructs a Desktops Handlers instance and wires host-initiated
// pause synchronization back into the store.
func NewHandlers(deps Deps) *Handlers {
	h := &Handlers{deps: deps}
	if adapter := deps.BrokerAdapter(); adapter != nil {
		adapter.SetOnHostPause(h.syncHostPause)
		adapter.SetOnSessionGeneration(h.syncSessionGeneration)
	}
	return h
}

// SetAfterBudgetAdmitHook installs an optional synchronization hook invoked
// after a desktop's durable budget charge and before the broker allocation
// (for deterministic concurrency testing of that window).
func (h *Handlers) SetAfterBudgetAdmitHook(fn func(brokerID, desktopID string)) {
	h.hookMu.Lock()
	defer h.hookMu.Unlock()
	h.afterBudgetAdmitHook = fn
}

// SetBeforeControlCommitHook installs an optional synchronization hook invoked
// after host activation and before the conditional DB commit (for deterministic
// concurrency testing).
func (h *Handlers) SetBeforeControlCommitHook(fn func()) {
	h.hookMu.Lock()
	defer h.hookMu.Unlock()
	h.beforeCommitHook = fn
}

// CreateDesktopRequest is the JSON payload for POST /api/v1/projects/{projectId}/desktops.
type CreateDesktopRequest struct {
	Name     string `json:"name"`
	BrokerID string `json:"broker_id,omitempty"`
}

// AddParticipantRequest is the JSON payload for POST /api/v1/desktops/{id}/participants.
type AddParticipantRequest struct {
	PrincipalID   string `json:"principal_id"`
	PrincipalKind string `json:"principal_kind"` // "human" or "agent"
	Role          string `json:"role"`           // "owner", "operator", "viewer"
}

// ControlRequest is the optional JSON payload for /control/take, /control/pass,
// and /control/pause.
type ControlRequest struct {
	ExpectedGeneration *int64 `json:"expected_generation,omitempty"`
	AllocationID       string `json:"allocation_id,omitempty"`
	TargetPrincipalID  string `json:"target_principal_id,omitempty"`
	ConnectionID       string `json:"connection_id,omitempty"`
	FromConnectionID   string `json:"from_connection_id,omitempty"`

	// Explicit handoff aliases used by the browser Pass picker and request
	// queue (ptone/scion#12812). Each alias fills its classic field when that
	// field is empty.
	ToPrincipalID             string `json:"to_principal_id,omitempty"`
	ToConnectionID            string `json:"to_connection_id,omitempty"`
	ExpectedAllocationID      string `json:"expected_allocation_id,omitempty"`
	ExpectedSessionGeneration *int64 `json:"expected_session_generation,omitempty"`
	ExpectedControlGeneration *int64 `json:"expected_control_generation,omitempty"`
	// RequestID binds a Pass to one pending Ask for Control request; a stale
	// request is refused with 409 request_stale and dropped.
	RequestID string `json:"request_id,omitempty"`
}

// normalize folds the explicit handoff aliases into the classic fields.
func (c *ControlRequest) normalize() {
	if c.TargetPrincipalID == "" {
		c.TargetPrincipalID = c.ToPrincipalID
	}
	if c.ConnectionID == "" {
		c.ConnectionID = c.ToConnectionID
	}
	if c.AllocationID == "" {
		c.AllocationID = c.ExpectedAllocationID
	}
	if c.ExpectedGeneration == nil {
		c.ExpectedGeneration = c.ExpectedControlGeneration
	}
}

// PassRecipient describes one live, eligible human Owner/Operator tab that can
// receive control via POST /api/v1/desktops/{id}/control/pass.
type PassRecipient struct {
	PrincipalID  string    `json:"principal_id"`
	ConnectionID string    `json:"connection_id"`
	TabLabel     string    `json:"tab_label"`
	DisplayName  string    `json:"display_name"`
	Role         string    `json:"role"`
	ConnectedAt  time.Time `json:"connected_at"`
}

// PassRecipientsResponse is the uncached JSON response for
// GET /api/v1/desktops/{id}/control/recipients.
type PassRecipientsResponse struct {
	DesktopID         string          `json:"desktop_id"`
	AllocationID      string          `json:"allocation_id"`
	ControlGeneration int64           `json:"control_generation"`
	Recipients        []PassRecipient `json:"recipients"`
}

// Confirmed control state values exposed by GET /api/v1/desktops/{id}.
const (
	ControlStateActive       = "active"
	ControlStatePaused       = "paused"
	ControlStateTransferring = "transferring"
	ControlStateUnavailable  = "unavailable"
)

// ConfirmTargetRequest is the JSON payload for POST /api/v1/desktops/{id}/control/confirm-target.
type ConfirmTargetRequest struct {
	TargetID string `json:"target_id"`
}

// AckObservationRequest is the JSON payload for POST /api/v1/desktops/{id}/control/ack-observation.
//
// Browser-render integration gap (Phase 1.1): echoing the negotiated WebSocket
// correlation marker (connection_id + correlation_token + refresh metadata)
// proves authenticated stream delivery correlation on that connection only; it
// does not prove browser canvas decode or visual paint. Phase 1.2 owns browser
// decode/render acknowledgment. Clients that do not negotiate and echo the
// stream correlation marker remain fail-closed with input blocked.
type AckObservationRequest struct {
	ConnectionID      string `json:"connection_id"`
	CorrelationToken  string `json:"correlation_token"`
	ObservationSeq    uint64 `json:"observation_seq"`
	SessionGeneration int64  `json:"session_generation"`
	ControlGeneration int64  `json:"control_generation"`
	Width             uint16 `json:"width"`
	Height            uint16 `json:"height"`
}

// DesktopParticipantResponse is the JSON representation of a DesktopParticipant
// enriched with the principal's human display name or agent slug.
type DesktopParticipantResponse struct {
	ID            string    `json:"id"`
	DesktopID     string    `json:"desktop_id"`
	PrincipalID   string    `json:"principal_id"`
	PrincipalKind string    `json:"principal_kind"`
	DisplayName   string    `json:"display_name,omitempty"`
	Role          string    `json:"role"`
	GrantSource   string    `json:"grant_source,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// DesktopResponse is the sanitized JSON representation of a Desktop.
// It intentionally never exposes raw broker/host URLs or observation
// correlation material.
type DesktopResponse struct {
	ID                        string `json:"id"`
	ProjectID                 string `json:"project_id"`
	Name                      string `json:"name"`
	Status                    string `json:"status"`
	ControlState              string `json:"control_state"`
	BrokerID                  string `json:"broker_id,omitempty"`
	TargetID                  string `json:"target_id,omitempty"`
	AllocationID              string `json:"allocation_id,omitempty"`
	SessionGeneration         int64  `json:"session_generation"`
	ControlGeneration         int64  `json:"control_generation"`
	ActiveOperatorID          string `json:"active_operator_id,omitempty"`
	ActiveOperatorKind        string `json:"active_operator_kind,omitempty"`
	ActiveOperatorDisplayName string `json:"active_operator_display_name,omitempty"`
	ActiveOperatorTabLabel    string `json:"active_operator_tab_label,omitempty"`
	ActiveDrivingConnectionID string `json:"active_driving_connection_id,omitempty"`
	PendingOperatorID         string `json:"pending_operator_id,omitempty"`
	PendingOperatorKind       string `json:"pending_operator_kind,omitempty"`
	ControlPaused             bool   `json:"control_paused"`
	FrameReady                bool   `json:"frame_ready"`
	GrayScreenDetected        bool   `json:"gray_screen_detected"`
	WatchOnly                 bool   `json:"watch_only"`
	// SourceUnverified marks a saved record whose desktop source is an
	// unverified fixed console. Such a record is masked: no broker, target or
	// allocation identifiers, no stream path, no frames, and no control.
	SourceUnverified bool                          `json:"source_unverified,omitempty"`
	ViewerCount      int                           `json:"viewer_count"`
	StreamPath       string                        `json:"stream_path"`
	Participants     []*DesktopParticipantResponse `json:"participants"`
	ControlRequests  []ControlRequestResponse      `json:"control_requests,omitempty"`
	// ControlRequestOutcomes tells the caller why its own recent requests
	// are no longer pending (declined, canceled or expired).
	ControlRequestOutcomes []ControlRequestOutcomeResponse `json:"control_request_outcomes,omitempty"`
	ControlAck             *desktop.ControlAck             `json:"control_ack,omitempty"`
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]apiError{"error": {Code: code, Message: msg}})
}

func decodeBoundedJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxDesktopJSONBytes)
	err := json.NewDecoder(r.Body).Decode(dst)
	if allowEmpty && errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// enforceExperimentAndProjectEligibility enforces:
//  1. Hub-wide `hub.desktops` experiment MUST be enabled (404 when off).
//  2. Project eligibility (`project.Labels["scion.dev/desktops"] == "true"`)
//     is enforced separately from the Hub-wide experiment flag (403 when a
//     project is not eligible, even when `hub.desktops` is on Hub-wide).
func (h *Handlers) enforceExperimentAndProjectEligibility(w http.ResponseWriter, project *store.Project) bool {
	if !h.deps.GlobalDesktopsExperimentEnabled() {
		writeErr(w, http.StatusNotFound, "experiment_disabled", "hub.desktops experiment is not enabled")
		return false
	}
	if project == nil || project.Labels == nil || !strings.EqualFold(project.Labels[ProjectExperimentOptInLabel], "true") {
		writeErr(w, http.StatusForbidden, "project_desktops_not_eligible", "project is not eligible for desktops")
		return false
	}
	return true
}

// syncHostPause propagates host-initiated pauses (such as when the active
// operator's last viewer disconnects) back into the Hub store ONLY when the
// host generation is strictly ahead of the DB generation, converging DB
// directly to ack.ControlGeneration via target-generation CAS.
func (h *Handlers) syncHostPause(desktopID string, ack desktop.ControlAck) {
	h.requests.dropDesktop(desktopID)
	ctx := context.Background()
	for i := 0; i < 8; i++ {
		cur, err := h.deps.Store().GetDesktop(ctx, desktopID)
		if err != nil || cur.DeletedAt != nil {
			return
		}
		if cur.ControlGeneration >= ack.ControlGeneration {
			return
		}
		_, err = h.deps.Store().SyncDesktopControlGeneration(ctx, desktopID, cur.ControlGeneration, ack.ControlGeneration, store.DesktopControlUpdate{
			ControlPaused: true,
			Status:        store.DesktopStatusPaused,
		})
		if err == nil {
			return
		}
		if !errors.Is(err, store.ErrVersionConflict) {
			return
		}
	}
}

// syncSessionGeneration persists a broker-reported capture session generation
// for the allocation. The store applies it only for a live row with a matching
// allocation_id and a strictly higher value, so stale or cross-allocation
// reports are ignored and deletion wins.
func (h *Handlers) syncSessionGeneration(desktopID, allocationID string, sessionGen int64) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, _, err := h.deps.Store().AdvanceDesktopSessionGeneration(ctx, desktopID, allocationID, sessionGen)
		if err == nil || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return
		}
	}
}

// reconcileSessionGeneration converges a stale Hub row to the live broker gate
// when the broker (never a browser) is ahead for the same allocation. It
// repairs a missed push and returns the freshest row available.
func (h *Handlers) reconcileSessionGeneration(ctx context.Context, d *store.Desktop, host desktop.GateStatus) *store.Desktop {
	if d.DeletedAt != nil || d.AllocationID == "" || host.InstanceID != d.AllocationID || host.SessionGeneration <= d.SessionGeneration {
		return d
	}
	cur, _, err := h.deps.Store().AdvanceDesktopSessionGeneration(ctx, d.ID, d.AllocationID, host.SessionGeneration)
	if err != nil {
		return d
	}
	return cur
}

// HandleProjectDesktops handles:
//   - GET  /api/v1/projects/{projectId}/desktops
//   - POST /api/v1/projects/{projectId}/desktops
func (h *Handlers) HandleProjectDesktops(w http.ResponseWriter, r *http.Request, projectID string) {
	caller, ok := h.deps.CallerIdentity(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	project, err := h.deps.Store().GetProject(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "project not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to load project")
		return
	}
	if !h.enforceExperimentAndProjectEligibility(w, project) {
		return
	}

	switch r.Method {
	case http.MethodGet:
		if !h.deps.AuthorizeProjectAccess(w, r, project, false) {
			return
		}
		h.listProjectDesktops(w, r, project.ID, caller)
	case http.MethodPost:
		if !h.deps.AuthorizeProjectAccess(w, r, project, true) {
			return
		}
		h.createProjectDesktop(w, r, project, caller)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

// HandleDesktopByID handles:
//   - GET    /api/v1/desktops/{id}
//   - DELETE /api/v1/desktops/{id}
//   - POST   /api/v1/desktops/{id}/participants
//   - DELETE /api/v1/desktops/{id}/participants/{principalId}
//   - GET    /api/v1/desktops/{id}/control/recipients
//   - POST   /api/v1/desktops/{id}/control/take
//   - POST   /api/v1/desktops/{id}/control/pass
//   - POST   /api/v1/desktops/{id}/control/pause
//   - POST   /api/v1/desktops/{id}/control/confirm-target
//   - POST   /api/v1/desktops/{id}/control/ack-observation
//   - GET    /api/v1/desktops/{id}/stream
func (h *Handlers) HandleDesktopByID(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.deps.CallerIdentity(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/desktops/")
	trimmed = strings.TrimSuffix(trimmed, "/")
	if trimmed == "" {
		writeErr(w, http.StatusNotFound, "not_found", "desktop id required")
		return
	}
	parts := strings.Split(trimmed, "/")
	desktopID := parts[0]

	d, err := h.deps.Store().GetDesktop(r.Context(), desktopID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "desktop not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to load desktop")
		return
	}

	project, err := h.deps.Store().GetProject(r.Context(), d.ProjectID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "desktop project not found")
		return
	}

	// Allow Owner/Admin DELETE even if hub.desktops or project eligibility was
	// turned off so live allocations are never stranded.
	if len(parts) == 1 && r.Method == http.MethodDelete {
		if !h.deps.AuthorizeProjectAccess(w, r, project, true) {
			return
		}
		if !h.requireDesktopOwnerOrAdmin(w, r, project, d, caller) {
			return
		}
		h.deleteDesktop(w, r, d)
		return
	}

	if !h.enforceExperimentAndProjectEligibility(w, project) {
		return
	}

	// Route subpaths.
	if len(parts) == 1 {
		if r.Method == http.MethodGet {
			if d.DeletedAt != nil {
				writeErr(w, http.StatusNotFound, "not_found", "desktop deleted")
				return
			}
			if !h.deps.AuthorizeProjectAccess(w, r, project, false) {
				return
			}
			resp, err := h.buildDesktopResponse(r.Context(), d, caller, nil)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "store_error", "failed to build desktop response")
				return
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}
		w.Header().Set("Allow", "GET, DELETE")
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}

	// Deleted desktops refuse all stream, participant, and control operations.
	if d.DeletedAt != nil {
		writeErr(w, http.StatusGone, "desktop_deleted", "desktop has been deleted")
		return
	}

	switch parts[1] {
	case "participants":
		if len(parts) == 2 && r.Method == http.MethodPost {
			if !h.deps.AuthorizeProjectAccess(w, r, project, true) {
				return
			}
			if !h.requireDesktopOwnerOrAdmin(w, r, project, d, caller) {
				return
			}
			h.addParticipant(w, r, d, caller)
			return
		}
		if len(parts) == 3 && r.Method == http.MethodDelete {
			if !h.deps.AuthorizeProjectAccess(w, r, project, true) {
				return
			}
			if !h.requireDesktopOwnerOrAdmin(w, r, project, d, caller) {
				return
			}
			h.removeParticipant(w, r, d, parts[2])
			return
		}
		w.Header().Set("Allow", "POST, DELETE")
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	case "control":
		if len(parts) >= 3 && parts[2] == "requests" {
			if !h.deps.AuthorizeProjectAccess(w, r, project, false) {
				return
			}
			h.routeControlRequests(w, r, d, caller, parts[3:])
			return
		}
		if len(parts) == 3 {
			switch parts[2] {
			case "recipients":
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", http.MethodGet)
					writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
					return
				}
				if !h.deps.AuthorizeProjectAccess(w, r, project, false) {
					return
				}
				h.handleControlRecipients(w, r, project, d, caller)
				return
			case "take", "pass", "move", "pause", "confirm-target", "ack-observation":
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", http.MethodPost)
					writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
					return
				}
				if !h.deps.AuthorizeProjectAccess(w, r, project, false) {
					return
				}
				switch parts[2] {
				case "take":
					h.handleControlTake(w, r, project, d, caller)
				case "pass":
					h.handleControlPass(w, r, project, d, caller)
				case "move":
					h.handleControlMove(w, r, project, d, caller)
				case "pause":
					h.handleControlPause(w, r, d, caller)
				case "confirm-target":
					h.handleControlConfirmTarget(w, r, d, caller)
				case "ack-observation":
					h.handleControlAckObservation(w, r, d, caller)
				}
				return
			}
		}
		writeErr(w, http.StatusNotFound, "not_found", "unknown control action")
	case "stream":
		if len(parts) == 2 && r.Method == http.MethodGet {
			if !h.deps.AuthorizeProjectAccess(w, r, project, false) {
				return
			}
			h.handleStream(w, r, d, caller)
			return
		}
		w.Header().Set("Allow", "GET")
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	default:
		writeErr(w, http.StatusNotFound, "not_found", "unknown desktop route")
	}
}

// routeControlRequests dispatches /control/requests[/{requestId}[/decline]].
func (h *Handlers) routeControlRequests(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller, rest []string) {
	switch {
	case len(rest) == 0:
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		h.handleControlRequestCreate(w, r, d, caller)
	case len(rest) == 1:
		if r.Method != http.MethodDelete {
			w.Header().Set("Allow", http.MethodDelete)
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		h.handleControlRequestCancel(w, r, d, caller, rest[0])
	case len(rest) == 2 && rest[1] == "decline":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		h.handleControlRequestDecline(w, r, d, caller, rest[0])
	default:
		writeErr(w, http.StatusNotFound, "not_found", "unknown control request route")
	}
}

func (h *Handlers) listProjectDesktops(w http.ResponseWriter, r *http.Request, projectID string, caller Caller) {
	items, err := h.deps.Store().ListDesktopsByProject(r.Context(), projectID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to list desktops")
		return
	}
	out := make([]DesktopResponse, 0, len(items))
	for _, d := range items {
		resp, err := h.buildDesktopResponse(r.Context(), d, caller, nil)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "store_error", "failed to load desktop participants")
			return
		}
		out = append(out, resp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"desktops": out})
}

// ErrCodeIsolatedProviderRequired is the stable refusal code for a placement
// that would run a desktop session on an infrastructure host.
const ErrCodeIsolatedProviderRequired = "desktop_isolated_provider_required"

// ErrCodeSourceUnverified is the stable refusal code for any desktop source
// whose origin is not verified (every fixed console). Nothing is created,
// attached or dialed for it. Any future external attachment must meet the
// identity and local consent requirements of ptone/scion#13123.
const ErrCodeSourceUnverified = "desktop_source_unverified"

const sourceUnverifiedMessage = "this desktop source is unverified; fixed console endpoints are refused and nothing is attached or dialed"

// sourceUnverified reports whether d is pinned to a broker whose desktop
// source is an unverified fixed console.
func (h *Handlers) sourceUnverified(d *store.Desktop) bool {
	rep, ok := h.deps.BrokerAdapter().(SourceVerificationReporter)
	return ok && d.BrokerID != "" && rep.DesktopSourceUnverified(d.BrokerID)
}

func (h *Handlers) createProjectDesktop(w http.ResponseWriter, r *http.Request, project *store.Project, caller Caller) {
	var req CreateDesktopRequest
	if err := decodeBoundedJSON(w, r, &req, false); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeErr(w, http.StatusBadRequest, "invalid_input", "desktop name is required")
		return
	}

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

	desktopID := uuid.NewString()
	targetID := broker.ID
	if broker.RuntimeTarget != nil && broker.RuntimeTarget.Type != "" {
		targetID = broker.RuntimeTarget.Type + ":" + broker.ID
	}

	// Placement readiness is decided before anything is registered,
	// charged, dispatched or persisted: resolveEligibleBroker already
	// refused a broker without an isolated provider for explicit and
	// automatic selection alike, and this re-check at the point of use
	// keeps that order local to the side effects below. No setting or
	// environment variable overrides it.
	if err := adapter.PlacementReady(broker.ID); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, ErrCodeIsolatedProviderRequired, fmt.Sprintf("runtime broker %q has no isolated desktop provider; desktop sessions never run on the Hub or Runtime Broker host", broker.ID))
		return
	}

	// The budget charge, keyed by the desktop ID, precedes the broker
	// allocation. The placement intent registered first, and withdrawn
	// only when this handler returns (after the allocation or its
	// compensation) or once a failed create is being settled, keeps
	// reconciliation from reading the desktop as absent in between
	// (ptone/scion#13027).
	withdrawIntent := func() {}
	if pc, ok := adapter.(PlacementIntentController); ok {
		if withdraw, ok := pc.BeginDesktopPlacement(broker.ID, desktopID); ok {
			withdrawIntent = withdraw
			defer withdraw()
		}
	}
	charged, errCode, errMsg, status := h.admitDesktopBudget(r.Context(), adapter, broker, desktopID)
	if errCode != "" {
		writeErr(w, status, errCode, errMsg)
		return
	}
	releaseCharge := func() {
		if charged {
			h.releaseDesktopBudget(r.Context(), broker.ID, desktopID)
		}
	}
	if charged {
		h.hookMu.RLock()
		hook := h.afterBudgetAdmitHook
		h.hookMu.RUnlock()
		if hook != nil {
			hook(broker.ID, desktopID)
		}
	}

	allocationID, err := adapter.CreateDesktop(r.Context(), broker.ID, targetID, project.ID, desktopID, req.Name, 1, 1)
	if err != nil {
		// The charge is handed back only when no allocation can exist:
		// the broker refused before reserving anything (a typed refusal,
		// preAllocationRefusal), or, once this request's own intent is
		// withdrawn, the adapter positively confirms the desktop settled
		// without an allocation. Any other failure leaves the outcome
		// uncertain (a lost create reply, an unreachable broker): the
		// charge stays, reconciliation reports it unresolved, and only an
		// authoritative inspection settles it (ptone/scion#13120).
		if charged {
			withdrawIntent()
			if preAllocationRefusal(err) || allocationConfirmedAbsent(r.Context(), adapter, broker.ID, desktopID) {
				releaseCharge()
			} else {
				slog.Warn("desktop budget charge retained: allocation outcome uncertain after a failed create",
					"broker_id", broker.ID, "desktop_id", desktopID, "error", err)
			}
		}
		switch {
		case errors.Is(err, desktop.ErrUnverifiedSource):
			writeErr(w, http.StatusUnprocessableEntity, ErrCodeSourceUnverified, sourceUnverifiedMessage)
		case errors.Is(err, desktop.ErrIsolatedProviderRequired):
			writeErr(w, http.StatusUnprocessableEntity, ErrCodeIsolatedProviderRequired, "runtime broker has no isolated desktop provider; desktop sessions never run on the Hub or Runtime Broker host")
		case errors.Is(err, desktop.ErrBrokerDraining):
			writeErr(w, http.StatusServiceUnavailable, "broker_draining", "runtime broker is draining desktops; no new desktop placement")
		case errors.Is(err, desktop.ErrDesktopWorkloadUnsupported):
			writeErr(w, http.StatusUnprocessableEntity, "desktop_workload_unsupported", "runtime broker target does not support desktops workload")
		case errors.Is(err, desktop.ErrDesktopWorkloadDisabled):
			writeErr(w, http.StatusUnprocessableEntity, "desktop_workload_disabled", "runtime broker has not locally opted in to desktops workload")
		case errors.Is(err, desktop.ErrDesktopCapacityExhausted):
			writeErr(w, http.StatusConflict, "desktop_capacity_exhausted", "runtime broker desktop capacity exhausted")
		case errors.Is(err, desktop.ErrProjectBindingMismatch):
			writeErr(w, http.StatusForbidden, "project_binding_mismatch", "runtime broker desktop source is bound to a different project")
		case errors.Is(err, desktop.ErrBindingRetired):
			writeErr(w, http.StatusConflict, "binding_retired", "runtime broker desktop source binding is retired; the operator must reprovision it")
		default:
			writeErr(w, http.StatusBadGateway, "broker_create_failed", "failed to provision desktop on runtime broker")
		}
		return
	}

	d := &store.Desktop{
		ID:                desktopID,
		ProjectID:         project.ID,
		Name:              req.Name,
		Status:            store.DesktopStatusRunning,
		BrokerID:          broker.ID,
		TargetID:          targetID,
		AllocationID:      allocationID,
		SessionGeneration: 1,
		ControlGeneration: 1,
		ControlPaused:     true,
		CreatedByID:       caller.PrincipalID,
	}
	if err := h.deps.Store().CreateDesktop(r.Context(), d); err != nil {
		// The charge follows the allocation: it is handed back only once
		// the broker confirms the teardown; otherwise it stays held until
		// reconciliation confirms the allocation is gone.
		if _, delErr := adapter.DeleteDesktop(r.Context(), broker.ID, allocationID); delErr == nil {
			releaseCharge()
		} else {
			slog.Warn("desktop allocation teardown failed after a failed insert; budget charge kept",
				"broker_id", broker.ID, "desktop_id", desktopID, "error", delErr)
		}
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to persist desktop")
		return
	}

	owner := &store.DesktopParticipant{
		DesktopID:     d.ID,
		PrincipalID:   caller.PrincipalID,
		PrincipalKind: caller.PrincipalKind,
		Role:          store.DesktopRoleOwner,
		GrantSource:   "creator",
	}
	if err := h.deps.Store().UpsertDesktopParticipant(r.Context(), owner); err != nil {
		// Compensate so no ownerless desktop or leaked broker capacity
		// remains. The budget charge follows the capacity: it is handed
		// back once the row says capacity_released, and otherwise stays
		// with the deleting row for a later DELETE or reconciliation.
		_, _ = h.deps.Store().MarkDesktopDeleting(r.Context(), d.ID, h.deps.Now())
		if _, delErr := adapter.DeleteDesktop(r.Context(), broker.ID, allocationID); delErr == nil {
			if _, _, markErr := h.deps.Store().MarkDesktopCapacityReleased(r.Context(), d.ID); markErr == nil {
				releaseCharge()
			}
		}
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to persist desktop owner")
		return
	}

	resp, err := h.buildDesktopResponse(r.Context(), d, caller, nil)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to build desktop response")
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

// resolveEligibleBroker enforces:
// eligibility = target support ∩ local opt-in ∩ project permission ∩ readiness.
func (h *Handlers) resolveEligibleBroker(ctx context.Context, projectID, explicitBrokerID string) (broker *store.RuntimeBroker, errCode, errMsg string, status int) {
	providers, err := h.deps.Store().GetProjectProviders(ctx, projectID)
	if err != nil {
		return nil, "store_error", "failed to load project runtime brokers", http.StatusInternalServerError
	}

	if explicitBrokerID != "" {
		linked := false
		for _, p := range providers {
			if p.BrokerID == explicitBrokerID {
				linked = true
				break
			}
		}
		if !linked {
			return nil, "broker_not_linked", fmt.Sprintf("runtime broker %q is not linked to project", explicitBrokerID), http.StatusForbidden
		}
		b, err := h.deps.Store().GetRuntimeBroker(ctx, explicitBrokerID)
		if err != nil {
			return nil, "broker_not_found", fmt.Sprintf("runtime broker %q not found", explicitBrokerID), http.StatusNotFound
		}
		if code, msg, st := h.checkBrokerPlacement(b); code != "" {
			return nil, code, msg, st
		}
		return b, "", "", http.StatusOK
	}

	var firstReasonCode, firstReasonMsg string
	var firstReasonStatus int
	policy, _ := h.deps.BrokerAdapter().(PlacementPolicy)
	for _, p := range providers {
		// A broker whose source is bound to one project is reachable only by
		// explicit placement, never by generic selection.
		if policy != nil && policy.ExcludedFromAutoPlacement(p.BrokerID) {
			continue
		}
		b, err := h.deps.Store().GetRuntimeBroker(ctx, p.BrokerID)
		if err != nil {
			continue
		}
		if code, msg, st := h.checkBrokerPlacement(b); code != "" {
			if firstReasonCode == "" {
				firstReasonCode, firstReasonMsg, firstReasonStatus = code, msg, st
			}
			continue
		}
		// Generic placement skips a candidate whose settings would refuse
		// (draining, or no usable shared budget) when another may admit;
		// an explicit broker_id above never skips and fails closed.
		settings, err := h.brokerSettings(ctx, b.ID)
		if err != nil {
			return nil, "store_error", "failed to load runtime broker settings", http.StatusInternalServerError
		}
		if code, msg, st := h.budgetPlacementRefusal(settings, b.ID); code != "" {
			if firstReasonCode == "" {
				firstReasonCode, firstReasonMsg, firstReasonStatus = code, msg, st
			}
			continue
		}
		return b, "", "", http.StatusOK
	}

	if firstReasonCode != "" {
		return nil, firstReasonCode, firstReasonMsg, firstReasonStatus
	}
	return nil, "no_eligible_broker", "no runtime broker is linked to this project for desktops", http.StatusUnprocessableEntity
}

// checkBrokerPlacement applies workload eligibility and then requires an
// isolated desktop provider, so a session is never placed on an infrastructure
// host and a broker without a dispatch path fails here rather than as a late 502.
func (h *Handlers) checkBrokerPlacement(b *store.RuntimeBroker) (errCode, errMsg string, status int) {
	if code, msg, st := checkBrokerDesktopEligibility(b); code != "" {
		return code, msg, st
	}
	if adapter := h.deps.BrokerAdapter(); adapter != nil && errors.Is(adapter.PlacementReady(b.ID), desktop.ErrUnverifiedSource) {
		return ErrCodeSourceUnverified, sourceUnverifiedMessage, http.StatusUnprocessableEntity
	}
	if adapter := h.deps.BrokerAdapter(); adapter == nil || adapter.PlacementReady(b.ID) != nil {
		return ErrCodeIsolatedProviderRequired, fmt.Sprintf("runtime broker %q has no isolated desktop provider; desktop sessions never run on the Hub or Runtime Broker host", b.ID), http.StatusUnprocessableEntity
	}
	return "", "", http.StatusOK
}

// preAllocationRefusal reports whether err is a refusal a desktop provider
// raises before it reserves or allocates anything (BrokerDesktopManager.
// ReserveAndCreate checks these ahead of its reservation), so no allocation
// can exist behind it and the desktop's budget charge is handed back at
// once. Every other create error is an uncertain outcome.
func preAllocationRefusal(err error) bool {
	for _, refusal := range []error{
		desktop.ErrIsolatedProviderRequired,
		desktop.ErrBrokerDraining,
		desktop.ErrDesktopWorkloadUnsupported,
		desktop.ErrDesktopWorkloadDisabled,
		desktop.ErrDesktopCapacityExhausted,
		desktop.ErrProjectBindingMismatch,
		desktop.ErrBindingRetired,
	} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return false
}

// allocationConfirmedAbsent reports whether adapter positively confirms
// that brokerID holds no allocation for desktopID (AllocationReporter).
// An adapter without that capability, an error, or "not known" is false:
// the charge stays.
func allocationConfirmedAbsent(ctx context.Context, adapter BrokerAdapter, brokerID, desktopID string) bool {
	reporter, ok := adapter.(AllocationReporter)
	if !ok {
		return false
	}
	absent, err := reporter.DesktopAllocationAbsent(ctx, brokerID, desktopID)
	return err == nil && absent
}

func checkBrokerDesktopEligibility(b *store.RuntimeBroker) (errCode, errMsg string, status int) {
	if b.Status != store.BrokerStatusOnline {
		return "broker_offline", fmt.Sprintf("runtime broker %q is not online (status=%s)", b.ID, b.Status), http.StatusServiceUnavailable
	}
	if !b.Capabilities.SupportsWorkload(store.BrokerWorkloadDesktops) {
		return "desktop_workload_unsupported", fmt.Sprintf("runtime broker %q does not support desktops workload (supported=%v)", b.ID, b.Capabilities.EffectiveSupportedWorkloads()), http.StatusUnprocessableEntity
	}
	if !b.Capabilities.EnablesWorkload(store.BrokerWorkloadDesktops) {
		return "desktop_workload_disabled", fmt.Sprintf("runtime broker %q has not locally opted in to desktops workload (enabled=%v)", b.ID, b.Capabilities.EffectiveEnabledWorkloads()), http.StatusUnprocessableEntity
	}
	return "", "", http.StatusOK
}

// budgetPlacementRefusal is what the broker settings document alone says
// about placing a desktop on brokerID (ptone/scion#12807):
//   - desktopDrain set: broker_draining, for explicit and generic
//     placement alike;
//   - shared budget admission on (hub.desktops_broker_budget): no ledger
//     is desktop_budget_unavailable and no valid desktopBudget is
//     desktop_budget_unknown, both fail closed;
//   - admission off: a broker with a configured desktopBudget refuses
//     (desktop_budget_admission_disabled: its agents are not charged, so a
//     charge could not be trusted), a broker without one keeps slot-count
//     placement.
//
// An empty code means the ledger (or, admission off, the slot count) decides.
func (h *Handlers) budgetPlacementRefusal(settings store.BrokerSettings, brokerID string) (errCode, errMsg string, status int) {
	if settings.DesktopDrain {
		return "broker_draining", fmt.Sprintf("runtime broker %q is draining desktops; no new desktop placement", brokerID), http.StatusServiceUnavailable
	}
	if !h.deps.DesktopBudgetAdmissionEnabled() {
		if settings.DesktopBudget != nil {
			return "desktop_budget_admission_disabled", fmt.Sprintf("runtime broker %q has a shared budget but shared budget admission is disabled (experiment hub.desktops_broker_budget)", brokerID), http.StatusServiceUnavailable
		}
		return "", "", http.StatusOK
	}
	if h.deps.BudgetLedger() == nil {
		return "desktop_budget_unavailable", "shared budget admission is enabled but the budget ledger is unavailable; no desktop placement", http.StatusServiceUnavailable
	}
	if settings.DesktopBudget == nil || brokersettings.ValidateDesktopBudget(settings.DesktopBudget) != nil {
		return "desktop_budget_unknown", fmt.Sprintf("runtime broker %q has no valid shared budget (broker settings desktopBudget); no desktop placement", brokerID), http.StatusServiceUnavailable
	}
	return "", "", http.StatusOK
}

// admitDesktopBudget decides shared-budget placement of desktopID on broker
// from the broker settings document (budgetPlacementRefusal; heartbeats
// never write it), pushes a drain to the local gate, and with admission on
// charges the desktop in the ledger before the broker allocation, mapping
// the ledger's refusals to fail-closed statuses. charged reports whether a
// ledger charge exists for desktopID.
func (h *Handlers) admitDesktopBudget(ctx context.Context, adapter BrokerAdapter, broker *store.RuntimeBroker, desktopID string) (charged bool, errCode, errMsg string, status int) {
	settings, err := h.brokerSettings(ctx, broker.ID)
	if err != nil {
		return false, "store_error", "failed to load runtime broker settings", http.StatusInternalServerError
	}
	if settings.DesktopDrain {
		if dc, ok := adapter.(DrainController); ok {
			dc.SetBrokerDraining(broker.ID, true)
		}
	}
	if code, msg, st := h.budgetPlacementRefusal(settings, broker.ID); code != "" {
		return false, code, msg, st
	}
	ledger := h.deps.BudgetLedger()
	if !h.deps.DesktopBudgetAdmissionEnabled() || ledger == nil {
		return false, "", "", http.StatusOK
	}
	_, err = ledger.Admit(ctx, brokerbudget.AdmitRequest{BrokerID: broker.ID, Kind: budget.KindDesktop, ResourceID: desktopID})
	if err == nil {
		return true, "", "", http.StatusOK
	}
	var exceeded *brokerbudget.ExceededError
	switch {
	case errors.As(err, &exceeded):
		scope := "shared budget"
		if exceeded.Class {
			scope = "desktop class ceiling"
		}
		return false, "desktop_budget_exhausted", fmt.Sprintf("runtime broker %q %s exhausted: %s used %d of %d, requested %d",
			broker.ID, scope, exceeded.Dimension, exceeded.Used, exceeded.Limit, exceeded.Requested), http.StatusConflict
	case errors.Is(err, brokerbudget.ErrBrokerDraining):
		return false, "broker_draining", fmt.Sprintf("runtime broker %q is draining desktops; no new desktop placement", broker.ID), http.StatusServiceUnavailable
	case errors.Is(err, brokerbudget.ErrReservationConflict):
		return false, "desktop_budget_conflict", "desktop budget charge conflicts with an existing charge; retry", http.StatusConflict
	case errors.Is(err, brokerbudget.ErrCapacityUnknown):
		return false, "desktop_budget_unknown", fmt.Sprintf("runtime broker %q has no valid shared budget (broker settings desktopBudget); no desktop placement", broker.ID), http.StatusServiceUnavailable
	case errors.Is(err, brokerbudget.ErrEnforcementDisabled):
		return false, "desktop_budget_admission_disabled", "broker quota enforcement is disabled; shared budget admission refuses rather than admits unchecked", http.StatusServiceUnavailable
	case errors.Is(err, brokerbudget.ErrReconcilePending):
		return false, "desktop_budget_reconciling", "shared budget reconciliation for this runtime broker has not completed; retry", http.StatusServiceUnavailable
	case errors.Is(err, brokerbudget.ErrLimitDefinitionMissing), errors.Is(err, brokerbudget.ErrLimitDefinitionIncompatible):
		return false, "desktop_budget_unavailable", "shared budget limit definitions are missing or incompatible; no desktop placement", http.StatusServiceUnavailable
	default:
		slog.Warn("desktop budget admission failed", "broker_id", broker.ID, "desktop_id", desktopID, "error", err)
		return false, "store_error", "failed to charge the runtime broker shared budget", http.StatusInternalServerError
	}
}

// brokerSettings returns brokerID's settings document, or the zero document
// when the broker has none.
func (h *Handlers) brokerSettings(ctx context.Context, brokerID string) (store.BrokerSettings, error) {
	rec, err := h.deps.Store().GetBrokerSettings(ctx, brokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.BrokerSettings{}, nil
		}
		return store.BrokerSettings{}, err
	}
	return rec.Settings, nil
}

// releaseDesktopBudget hands desktopID's shared budget charge back. It is
// idempotent, runs to completion when the request is already cancelled,
// and on failure leaves the charge to the next DELETE retry or startup
// reconciliation rather than failing the caller.
func (h *Handlers) releaseDesktopBudget(ctx context.Context, brokerID, desktopID string) {
	ledger := h.deps.BudgetLedger()
	if ledger == nil {
		return
	}
	if _, err := ledger.Release(context.WithoutCancel(ctx), brokerID, budget.KindDesktop, desktopID); err != nil {
		slog.Warn("desktop budget charge not released; reconciliation will release it",
			"broker_id", brokerID, "desktop_id", desktopID, "error", err)
	}
}

// deleteDesktop marks the desktop deleting, tears down the broker allocation
// and closes all live streams, and only marks capacity_released=true once
// broker teardown succeeds. Repeat DELETEs safely retry teardown while
// capacity_released==false and are idempotent once released.
func (h *Handlers) deleteDesktop(w http.ResponseWriter, r *http.Request, d *store.Desktop) {
	h.requests.dropDesktop(d.ID)
	unlock := h.lockDesktopDelete(d.ID)
	defer unlock()

	deleting, err := h.deps.Store().MarkDesktopDeleting(r.Context(), d.ID, h.deps.Now())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "desktop not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to mark desktop deleting")
		return
	}

	if deleting.CapacityReleased {
		// Released earlier; the charge release is idempotent and covers a
		// crash between the release mark and the charge release.
		if deleting.BrokerID != "" {
			h.releaseDesktopBudget(r.Context(), deleting.BrokerID, deleting.ID)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":                deleting.ID,
			"status":            deleting.Status,
			"capacity_released": false,
			"already_deleted":   true,
		})
		return
	}

	brokerReleased := false
	if deleting.BrokerID != "" && deleting.AllocationID != "" {
		adapter := h.deps.BrokerAdapter()
		if adapter == nil {
			writeErr(w, http.StatusServiceUnavailable, "broker_teardown_failed", "desktop broker adapter unavailable; retry delete to release capacity")
			return
		}
		rel, delErr := adapter.DeleteDesktop(r.Context(), deleting.BrokerID, deleting.AllocationID)
		if delErr != nil {
			writeErr(w, http.StatusServiceUnavailable, "broker_teardown_failed", "runtime broker unreachable during teardown; retry delete to release capacity")
			return
		}
		brokerReleased = rel
	}

	finalized, newlyReleased, err := h.deps.Store().MarkDesktopCapacityReleased(r.Context(), deleting.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to finalize desktop capacity release")
		return
	}
	if finalized.BrokerID != "" {
		h.releaseDesktopBudget(r.Context(), finalized.BrokerID, finalized.ID)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":                finalized.ID,
		"status":            finalized.Status,
		"capacity_released": newlyReleased && brokerReleased,
		"already_deleted":   !newlyReleased,
	})
}

// pauseControlIfPrincipalActive pauses control via a CAS retry loop against
// the current control_generation whenever principalID is the active or pending
// operator, and acknowledges the paused generation on the host gate. It
// returns an error when the pause could not be confirmed: a store failure, an
// exhausted CAS retry, or a host acknowledgment failure.
func (h *Handlers) pauseControlIfPrincipalActive(ctx context.Context, desktopID, brokerID, principalID string) error {
	for i := 0; i < 8; i++ {
		cur, err := h.deps.Store().GetDesktop(ctx, desktopID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return fmt.Errorf("load desktop: %w", err)
		}
		if cur.DeletedAt != nil {
			return nil
		}
		if cur.ActiveOperatorID != principalID && cur.PendingOperatorID != principalID {
			return nil
		}
		paused, err := h.deps.Store().AdvanceDesktopControl(ctx, desktopID, cur.ControlGeneration, store.DesktopControlUpdate{
			ControlPaused: true,
			Status:        store.DesktopStatusPaused,
		})
		if err == nil {
			h.requests.dropDesktop(desktopID)
			if adapter := h.deps.BrokerAdapter(); adapter != nil {
				if _, ackErr := adapter.PauseAndAckControl(ctx, brokerID, desktopID, paused.AllocationID, paused.ControlGeneration); ackErr != nil {
					return fmt.Errorf("host pause acknowledgment: %w", ackErr)
				}
			}
			return nil
		}
		if !errors.Is(err, store.ErrVersionConflict) {
			return fmt.Errorf("pause control: %w", err)
		}
	}
	return errors.New("pause control: too many concurrent control changes")
}

func (h *Handlers) disconnectPrincipalBefore(ctx context.Context, brokerID, desktopID, principalID string, cutoff time.Time) error {
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		return nil
	}
	if br, ok := adapter.(BoundedRevoker); ok {
		return br.DisconnectPrincipalBefore(ctx, brokerID, desktopID, principalID, cutoff)
	}
	if !cutoff.IsZero() {
		// Adapter does not support bounded disconnect; only disconnect if no
		// newer grant exists in the store.
		if p, err := h.deps.Store().GetDesktopParticipant(ctx, desktopID, principalID); err == nil && p.CreatedAt.After(cutoff) {
			return nil
		}
	}
	return adapter.DisconnectPrincipal(ctx, brokerID, desktopID, principalID)
}

func (h *Handlers) checkLiveViewerGrant(ctx context.Context, brokerID, desktopID, allocationID, connectionID, principalID, expectedGrantID string) error {
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		return nil
	}
	if gc, ok := adapter.(LiveViewerGrantChecker); ok {
		return gc.CheckLiveViewerGrant(ctx, brokerID, desktopID, allocationID, connectionID, principalID, expectedGrantID)
	}
	return adapter.CheckLiveViewer(ctx, brokerID, desktopID, allocationID, connectionID, principalID)
}

// revokePrincipalAccess pauses control when principalID is the active or
// pending operator and then closes all of its live streams on the host. It
// does not touch the participant row. The returned error means the host side
// of the revocation is not confirmed.
func (h *Handlers) revokePrincipalAccess(ctx context.Context, d *store.Desktop, principalID string) error {
	return h.revokePrincipalAccessBefore(ctx, d, principalID, time.Time{})
}

// revokePrincipalAccessBefore closes live streams for principalID whose grant
// predates or equals cutoff (or all streams when cutoff is zero), and pauses
// active/pending control when no fresh post-return grant exists (or when an
// old pre-loss driving connection is unregistered by DisconnectPrincipalBefore).
func (h *Handlers) revokePrincipalAccessBefore(ctx context.Context, d *store.Desktop, principalID string, cutoff time.Time) error {
	h.requests.dropPrincipal(d.ID, principalID)
	var pauseErr error
	hasFreshGrant := false
	if !cutoff.IsZero() {
		if p, pErr := h.deps.Store().GetDesktopParticipant(ctx, d.ID, principalID); pErr == nil && p.CreatedAt.After(cutoff) {
			hasFreshGrant = true
		}
	}
	if !hasFreshGrant {
		pauseErr = h.pauseControlIfPrincipalActive(ctx, d.ID, d.BrokerID, principalID)
	}
	discErr := h.disconnectPrincipalBefore(ctx, d.BrokerID, d.ID, principalID, cutoff)
	err := errors.Join(pauseErr, discErr)
	if err != nil {
		slog.Warn("desktop principal revocation not confirmed on host",
			"desktop_id", d.ID, "broker_id", d.BrokerID, "principal_id", principalID, "error", err)
	}
	return err
}

// DisableAllLiveDesktops immediately pauses control and closes all open viewer
// streams across every broker when hub.desktops is disabled live, leaving
// desktop allocations intact so authorized Owners/Admins can still DELETE them.
func (h *Handlers) DisableAllLiveDesktops(ctx context.Context) error {
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		return nil
	}
	if fencer, ok := adapter.(LiveDesktopFencer); ok {
		return fencer.PauseAndCloseAllLiveDesktops(ctx)
	}
	return nil
}

// RevokeProjectMember immediately revokes every live desktop stream and any
// active or pending control held by principalID in projectID. The Hub calls it
// after a project member is removed so access loss does not wait for a
// periodic recheck. It revokes even when the principal is a desktop's last
// owner; the desktop itself is preserved. The returned error joins every
// desktop whose host-side revocation could not be confirmed.
func (h *Handlers) RevokeProjectMember(ctx context.Context, projectID, principalID string) error {
	return h.RevokeProjectMemberBefore(ctx, projectID, principalID, time.Time{})
}

// RevokeProjectMemberBefore revokes pre-loss desktop grants and connections
// for principalID in projectID created at or before cutoff (or unconditionally
// when cutoff is zero). A delayed or duplicate notification with an older
// cutoff invalidates only pre-loss grants and pre-loss connections, leaving a
// genuinely new post-return explicit grant (CreatedAt > cutoff) and its new
// connections intact.
func (h *Handlers) RevokeProjectMemberBefore(ctx context.Context, projectID, principalID string, cutoff time.Time) error {
	if projectID == "" || principalID == "" {
		return nil
	}
	list, err := h.deps.Store().ListDesktopsByProject(ctx, projectID)
	if err != nil {
		return fmt.Errorf("list project desktops: %w", err)
	}
	var errs []error
	for _, d := range list {
		if d.DeletedAt != nil {
			continue
		}
		// Delete any pre-loss participant row (CreatedAt <= cutoff), bypassing
		// the last-owner guard so project access loss always takes precedence.
		// ErrNotFound is expected when the row was already deleted in-tx at
		// the membership transition OR when a newer post-return grant exists.
		if delErr := h.deps.Store().DeleteDesktopParticipantBefore(ctx, d.ID, principalID, cutoff); delErr != nil && !errors.Is(delErr, store.ErrNotFound) {
			errs = append(errs, fmt.Errorf("desktop %s: %w", d.ID, delErr))
		}
		if rErr := h.revokePrincipalAccessBefore(ctx, d, principalID, cutoff); rErr != nil {
			errs = append(errs, fmt.Errorf("desktop %s: %w", d.ID, rErr))
		}
	}
	return errors.Join(errs...)
}

// loadEligibleParticipant loads principalID's participant row on d and
// re-verifies live project eligibility (covering membership expiry at
// expires_at <= now before any background sweeper runs). If the principal is
// no longer eligible, it immediately invalidates ONLY the observed stale grant
// (bounded to part.CreatedAt) and disconnects pre-loss streams.
// When allowDevCreator is true (workstation dev-auth identity with no DB user
// or role binding) and the row is a creator grant, eligibility passes.
func (h *Handlers) loadEligibleParticipant(ctx context.Context, d *store.Desktop, principalID string, allowDevCreator bool) (*store.DesktopParticipant, bool, error) {
	part, err := h.deps.Store().GetDesktopParticipant(ctx, d.ID, principalID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if allowDevCreator && part.GrantSource == "creator" {
		return part, true, nil
	}
	eligible, err := h.verifyParticipantEligible(ctx, d.ProjectID, part.PrincipalID, part.PrincipalKind)
	if err != nil {
		return nil, false, err
	}
	if eligible && part.PrincipalKind == store.DesktopPrincipalHuman && !part.CreatedAt.IsZero() {
		continuous, cErr := h.deps.HasContinuousProjectMembership(ctx, part.PrincipalID, d.ProjectID, part.CreatedAt)
		if cErr != nil {
			return nil, false, cErr
		}
		if !continuous {
			eligible = false
		}
	}
	if !eligible {
		if delErr := h.deps.Store().DeleteDesktopParticipantBefore(ctx, d.ID, part.PrincipalID, part.CreatedAt); delErr != nil && !errors.Is(delErr, store.ErrNotFound) {
			slog.Warn("desktop stale participant cleanup failed", "desktop_id", d.ID, "principal_id", part.PrincipalID, "error", delErr)
		}
		_ = h.revokePrincipalAccessBefore(ctx, d, part.PrincipalID, part.CreatedAt)
		return nil, false, nil
	}
	return part, true, nil
}

// verifyParticipantEligibleInStore enforces SEC-7 grant eligibility against st
// (which may be a transactional store.Store inside WithTx) without admin
// bypass or generic read-visibility fallback:
//   - human: active user record exists in the authoritative store AND holds
//     effective project membership (owner or direct/group member).
//   - agent: live (non-deleted) agent record exists and is bound to projectID.
func (h *Handlers) verifyParticipantEligibleInStore(ctx context.Context, st store.Store, projectID, principalID, principalKind string) (bool, error) {
	switch principalKind {
	case store.DesktopPrincipalHuman:
		u, err := st.GetUser(ctx, principalID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				return false, nil
			}
			return false, err
		}
		if u.Status != store.UserStatusActive {
			return false, nil
		}
		return h.deps.IsEffectiveProjectMemberInStore(ctx, st, principalID, projectID)
	case store.DesktopPrincipalAgent:
		ag, err := st.GetAgent(ctx, principalID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				return false, nil
			}
			return false, err
		}
		return ag.ProjectID == projectID && ag.DeletedAt.IsZero(), nil
	default:
		return false, nil
	}
}

func (h *Handlers) verifyParticipantEligible(ctx context.Context, projectID, principalID, principalKind string) (bool, error) {
	return h.verifyParticipantEligibleInStore(ctx, h.deps.Store(), projectID, principalID, principalKind)
}

// isEligibleOwnerInStore reports whether an existing Owner participant row on
// projectID is currently eligible and continuous inside st (typically a
// desktop-row-locked transaction). An expired or discontinuous unswept
// co-owner returns false so it cannot satisfy the last-owner guard.
func (h *Handlers) isEligibleOwnerInStore(ctx context.Context, st store.Store, projectID string, p *store.DesktopParticipant) (bool, error) {
	if p == nil || p.Role != store.DesktopRoleOwner {
		return false, nil
	}
	if p.GrantSource == "creator" && h.deps.IsDevUser(p.PrincipalID) {
		return true, nil
	}
	eligible, err := h.verifyParticipantEligibleInStore(ctx, st, projectID, p.PrincipalID, p.PrincipalKind)
	if err != nil || !eligible {
		return false, err
	}
	if p.PrincipalKind == store.DesktopPrincipalHuman && !p.CreatedAt.IsZero() {
		return h.deps.HasContinuousProjectMembershipInStore(ctx, st, p.PrincipalID, projectID, p.CreatedAt)
	}
	return true, nil
}

func (h *Handlers) addParticipant(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller) {
	var req AddParticipantRequest
	if err := decodeBoundedJSON(w, r, &req, false); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
		return
	}
	req.PrincipalID = strings.TrimSpace(req.PrincipalID)
	if req.PrincipalID == "" || !store.IsValidDesktopRole(req.Role) || !store.IsValidDesktopPrincipalKind(req.PrincipalKind) {
		writeErr(w, http.StatusBadRequest, "invalid_input", "valid principal_id, principal_kind (human|agent), and role (owner|operator|viewer) are required")
		return
	}

	callerPart, callerEligible, err := h.loadEligibleParticipant(r.Context(), d, caller.PrincipalID, caller.IsDevUser)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify caller participant eligibility")
		return
	}
	isOwner := callerEligible && callerPart.Role == store.DesktopRoleOwner
	if !isOwner && strings.EqualFold(req.PrincipalID, caller.PrincipalID) {
		writeErr(w, http.StatusForbidden, "admin_self_enroll_forbidden", "administrators cannot self-enroll as desktop participants")
		return
	}

	// SEC-7: verify target principal exists, matches kind, and belongs to this
	// project (no admin bypass, uniform error to avoid an existence oracle).
	eligible, err := h.verifyParticipantEligible(r.Context(), d.ProjectID, req.PrincipalID, req.PrincipalKind)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
		return
	}
	if !eligible {
		writeErr(w, http.StatusForbidden, "participant_not_eligible", "target principal is not an eligible member of this project")
		return
	}

	existingPart, existingErr := h.deps.Store().GetDesktopParticipant(r.Context(), d.ID, req.PrincipalID)
	if existingErr != nil && !errors.Is(existingErr, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to inspect existing participant")
		return
	}
	wasNewGrant := errors.Is(existingErr, store.ErrNotFound)
	if existingErr == nil {
		// If an unswept stale row exists (e.g. human whose project membership
		// expired and was re-added before the sweeper ran, or whose principal
		// kind changed), delete the stale row first so UpsertDesktopParticipant
		// mints a fresh grant ID and CreatedAt and fences pre-loss connections.
		staleExisting := existingPart.PrincipalKind != req.PrincipalKind
		if !staleExisting && existingPart.PrincipalKind == store.DesktopPrincipalHuman && !existingPart.CreatedAt.IsZero() {
			continuous, cErr := h.deps.HasContinuousProjectMembership(r.Context(), existingPart.PrincipalID, d.ProjectID, existingPart.CreatedAt)
			if cErr != nil {
				writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify existing participant continuity")
				return
			}
			if !continuous {
				staleExisting = true
			}
		}
		if staleExisting {
			if delErr := h.deps.Store().DeleteDesktopParticipantBefore(r.Context(), d.ID, existingPart.PrincipalID, existingPart.CreatedAt); delErr != nil && !errors.Is(delErr, store.ErrNotFound) {
				writeErr(w, http.StatusInternalServerError, "store_error", "failed to clear stale participant grant")
				return
			}
			_ = h.revokePrincipalAccessBefore(r.Context(), d, existingPart.PrincipalID, existingPart.CreatedAt)
			wasNewGrant = true
		}
	}

	grantSource := "admin_grant"
	if isOwner {
		grantSource = "owner_grant"
	}
	p := &store.DesktopParticipant{
		DesktopID:     d.ID,
		PrincipalID:   req.PrincipalID,
		PrincipalKind: req.PrincipalKind,
		Role:          req.Role,
		GrantSource:   grantSource,
	}
	err = h.deps.Store().WithTx(r.Context(), func(tx store.Store) error {
		return tx.UpsertDesktopParticipantWithOwnerCheck(r.Context(), p, func(ctx context.Context, owner *store.DesktopParticipant) (bool, error) {
			return h.isEligibleOwnerInStore(ctx, tx, d.ProjectID, owner)
		})
	})
	if err != nil {
		if errors.Is(err, store.ErrLastDesktopOwner) {
			writeErr(w, http.StatusConflict, "last_owner_required", "cannot demote the last remaining desktop owner; assign a successor first")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "desktop not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to save participant")
		return
	}

	// Post-write recheck fences concurrent project member removal vs grant so
	// a grant that raced with removal cannot leave a stale participant row.
	stillEligible, recheckErr := h.verifyParticipantEligible(r.Context(), d.ProjectID, p.PrincipalID, p.PrincipalKind)
	if recheckErr != nil || !stillEligible {
		if !stillEligible || wasNewGrant {
			cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
			defer cancelCleanup()
			if delErr := h.deps.Store().DeleteDesktopParticipantBefore(cleanupCtx, d.ID, p.PrincipalID, p.CreatedAt); delErr != nil && !errors.Is(delErr, store.ErrNotFound) {
				slog.Warn("desktop post-write recheck cleanup delete failed",
					"desktop_id", d.ID, "principal_id", p.PrincipalID, "error", delErr)
			}
			if revErr := h.revokePrincipalAccessBefore(cleanupCtx, d, p.PrincipalID, p.CreatedAt); revErr != nil {
				slog.Warn("desktop post-write recheck cleanup revoke failed",
					"desktop_id", d.ID, "principal_id", p.PrincipalID, "error", revErr)
			}
		}
		if recheckErr != nil {
			writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
			return
		}
		writeErr(w, http.StatusForbidden, "participant_not_eligible", "target principal is not an eligible member of this project")
		return
	}

	// When issuing a brand-new grant (e.g. post-return after membership loss),
	// fence any lingering pre-loss connections whose grant predates p.CreatedAt
	// so an old tab can never inherit the new grant even if a prior removal
	// notification is still in flight.
	if wasNewGrant && !p.CreatedAt.IsZero() {
		preCutoff := p.CreatedAt.Add(-time.Microsecond)
		if discErr := h.disconnectPrincipalBefore(r.Context(), d.BrokerID, d.ID, p.PrincipalID, preCutoff); discErr != nil {
			slog.Warn("desktop pre-grant connection fence failed",
				"desktop_id", d.ID, "broker_id", d.BrokerID, "principal_id", p.PrincipalID, "error", discErr)
		}
	}

	// Propagate role updates to live viewer sessions immediately; if downgraded
	// below operator, pause active/pending control via CAS retry against the
	// current generation.
	var hostErr error
	if adapter := h.deps.BrokerAdapter(); adapter != nil {
		if err := adapter.UpdatePrincipalRole(r.Context(), d.BrokerID, d.ID, p.PrincipalID, p.Role); err != nil {
			slog.Warn("desktop participant role update not applied on host",
				"desktop_id", d.ID, "broker_id", d.BrokerID, "principal_id", p.PrincipalID, "role", p.Role, "error", err)
			hostErr = err
		}
	}
	if !store.DesktopRoleCanOperate(p.Role) {
		// Demotion cancels the principal's outstanding requests before any
		// host round trip so a Pass can never land on a demoted requester.
		h.requests.dropPrincipal(d.ID, p.PrincipalID)
		if err := h.pauseControlIfPrincipalActive(r.Context(), d.ID, d.BrokerID, p.PrincipalID); err != nil {
			slog.Warn("desktop control pause on demotion not confirmed",
				"desktop_id", d.ID, "broker_id", d.BrokerID, "principal_id", p.PrincipalID, "role", p.Role, "error", err)
			hostErr = errors.Join(hostErr, err)
		}
	} else {
		// A stale higher-or-equal cached role on the host is the only risk of
		// a failed update here, and it never exceeds what the Hub granted.
		hostErr = nil
	}
	if hostErr != nil {
		writeErr(w, http.StatusBadGateway, "host_revocation_unconfirmed",
			"participant role was saved but the desktop host did not confirm the demotion; retry the request")
		return
	}

	writeJSON(w, http.StatusOK, h.toParticipantResponse(r.Context(), p, true))
}

func (h *Handlers) removeParticipant(w http.ResponseWriter, r *http.Request, d *store.Desktop, principalID string) {
	err := h.deps.Store().WithTx(r.Context(), func(tx store.Store) error {
		return tx.DeleteDesktopParticipantGuardedWithOwnerCheck(r.Context(), d.ID, principalID, func(ctx context.Context, owner *store.DesktopParticipant) (bool, error) {
			return h.isEligibleOwnerInStore(ctx, tx, d.ProjectID, owner)
		})
	})
	if err != nil {
		if errors.Is(err, store.ErrLastDesktopOwner) {
			writeErr(w, http.StatusConflict, "last_owner_required", "cannot remove the last remaining desktop owner; assign a successor first")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "participant not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to remove participant")
		return
	}

	// Pause control against the latest generation if the revoked participant
	// held or was pending active control, and immediately disconnect any live
	// viewer sessions for this principal. A host failure must never be reported
	// as a confirmed revocation.
	if err := h.revokePrincipalAccess(r.Context(), d, principalID); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": map[string]any{
				"code":    "host_revocation_unconfirmed",
				"message": "participant was removed but the desktop host did not confirm the disconnect; open streams close at the next access recheck",
			},
			"desktop_id":   d.ID,
			"principal_id": principalID,
			"revoked":      false,
			"removed":      true,
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"desktop_id":   d.ID,
		"principal_id": principalID,
		"revoked":      true,
	})
}

type controlTransitionOpts struct {
	caller                  Caller
	project                 *store.Project
	requireUnoccupied       bool
	requireActiveOperatorID string
	requireHumanTarget      bool
}

// rejectIfWatchOnly answers an otherwise authorized Take or Pass on a Watch
// only desktop with 409 watch_only. It runs before any durable reservation,
// so control_generation never changes.
func (h *Handlers) rejectIfWatchOnly(w http.ResponseWriter, r *http.Request, d *store.Desktop) bool {
	rep, ok := h.deps.BrokerAdapter().(WatchOnlyReporter)
	if !ok || !rep.DesktopWatchOnly(r.Context(), d.BrokerID, d.ID) {
		return false
	}
	writeErr(w, http.StatusConflict, "watch_only", "this desktop is watch only; control cannot be taken or passed")
	return true
}

func (h *Handlers) handleControlTake(w http.ResponseWriter, r *http.Request, project *store.Project, d *store.Desktop, caller Caller) {
	var req ControlRequest
	if err := decodeBoundedJSON(w, r, &req, true); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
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
	if h.rejectIfWatchOnly(w, r, d) {
		return
	}
	connID := strings.TrimSpace(req.ConnectionID)
	if connID == "" {
		writeErr(w, http.StatusBadRequest, "invalid_input", "connection_id is required to take control")
		return
	}
	if !d.ControlPaused || d.ActiveOperatorID != "" || d.PendingOperatorID != "" {
		writeErr(w, http.StatusConflict, "control_occupied", "desktop control is currently occupied or transferring")
		return
	}
	if err := h.checkLiveViewerGrant(r.Context(), d.BrokerID, d.ID, d.AllocationID, connID, part.PrincipalID, part.ID); errors.Is(err, desktop.ErrTargetConnectionUnavailable) {
		writeErr(w, http.StatusConflict, "target_connection_unavailable", "target viewer connection is not connected on this desktop")
		return
	}

	expectedGen := d.ControlGeneration
	if req.ExpectedGeneration != nil {
		expectedGen = *req.ExpectedGeneration
	}
	h.executeControlTransition(w, r, d, expectedGen, part.PrincipalID, part.PrincipalKind, connID, false, controlTransitionOpts{
		caller:            caller,
		project:           project,
		requireUnoccupied: true,
	})
}

// handleControlRecipients serves GET /api/v1/desktops/{id}/control/recipients.
// It is an uncached read scoped strictly to the current active driver on a
// controllable (non-watch-only) desktop and returns ONLY live, eligible human
// Owner and Operator tabs currently connected to that desktop, excluding the
// sending tab.
func (h *Handlers) handleControlRecipients(w http.ResponseWriter, r *http.Request, project *store.Project, d *store.Desktop, caller Caller) {
	w.Header().Set("Cache-Control", "no-store")

	if _, eligible, err := h.loadEligibleParticipant(r.Context(), d, caller.PrincipalID, caller.IsDevUser); err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
		return
	} else if !eligible {
		writeErr(w, http.StatusForbidden, "not_a_participant", "caller is not a participant on this desktop")
		return
	}
	if h.rejectIfWatchOnly(w, r, d) {
		return
	}
	if d.PendingOperatorID != "" || d.ControlPaused || d.ActiveOperatorID == "" {
		writeErr(w, http.StatusConflict, "control_not_active", "desktop control is paused or transferring; only an active driver may list pass recipients")
		return
	}
	if d.ActiveOperatorID != caller.PrincipalID {
		writeErr(w, http.StatusForbidden, "not_active_driver", "only the current active driver may list pass recipients")
		return
	}

	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop broker adapter unavailable")
		return
	}
	hostStatus, ok := adapter.StreamStatus(r.Context(), d.BrokerID, d.ID)
	if !ok {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop host is currently unreachable")
		return
	}
	if d.AllocationID != "" && hostStatus.InstanceID != "" && hostStatus.InstanceID != d.AllocationID {
		writeErr(w, http.StatusConflict, "allocation_mismatch", "desktop host allocation does not match current desktop allocation")
		return
	}
	if hostStatus.ControlPaused || hostStatus.ControlGeneration != d.ControlGeneration {
		writeErr(w, http.StatusConflict, "control_not_active", "desktop control is not confirmed active on host")
		return
	}
	if hostStatus.ActiveOperatorID != caller.PrincipalID {
		writeErr(w, http.StatusForbidden, "not_active_driver", "only the current active driver may list pass recipients")
		return
	}

	if reqConnID := strings.TrimSpace(r.URL.Query().Get("connection_id")); reqConnID != "" {
		if hostStatus.DrivingConnID == "" || reqConnID != hostStatus.DrivingConnID {
			writeErr(w, http.StatusForbidden, "not_driving_connection", "only the active driving tab may list pass recipients")
			return
		}
	}
	excludeConnID := strings.TrimSpace(r.URL.Query().Get("exclude_connection_id"))

	live, err := adapter.LiveViewers(r.Context(), d.BrokerID, d.ID, d.AllocationID)
	if err != nil {
		if errors.Is(err, desktop.ErrInstanceMismatch) {
			writeErr(w, http.StatusConflict, "allocation_mismatch", "desktop host allocation does not match current desktop allocation")
			return
		}
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "failed to query live desktop viewers")
		return
	}

	type cachedParticipant struct {
		part     *store.DesktopParticipant
		eligible bool
	}
	partCache := make(map[string]cachedParticipant)
	recipients := make([]PassRecipient, 0, len(live))
	for _, v := range live {
		if v.ConnectionID == hostStatus.DrivingConnID || (excludeConnID != "" && v.ConnectionID == excludeConnID) {
			continue
		}
		if v.PrincipalKind != store.DesktopPrincipalHuman {
			continue
		}
		entry, checked := partCache[v.PrincipalID]
		if !checked {
			part, eligible, eligErr := h.loadEligibleParticipant(r.Context(), d, v.PrincipalID, false)
			if eligErr != nil {
				writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify recipient eligibility")
				return
			}
			entry = cachedParticipant{part: part, eligible: eligible}
			partCache[v.PrincipalID] = entry
		}
		if !entry.eligible || entry.part == nil || entry.part.PrincipalKind != store.DesktopPrincipalHuman || !store.DesktopRoleCanOperate(entry.part.Role) {
			continue
		}
		if err := h.checkLiveViewerGrant(r.Context(), d.BrokerID, d.ID, d.AllocationID, v.ConnectionID, v.PrincipalID, entry.part.ID); err != nil {
			continue
		}
		recipients = append(recipients, PassRecipient{
			PrincipalID:  v.PrincipalID,
			ConnectionID: v.ConnectionID,
			TabLabel:     v.TabLabel,
			DisplayName:  v.DisplayName,
			Role:         entry.part.Role,
			ConnectedAt:  v.ConnectedAt,
		})
	}

	writeJSON(w, http.StatusOK, PassRecipientsResponse{
		DesktopID:         d.ID,
		AllocationID:      d.AllocationID,
		ControlGeneration: d.ControlGeneration,
		Recipients:        recipients,
	})
}

func (h *Handlers) handleControlPass(w http.ResponseWriter, r *http.Request, project *store.Project, d *store.Desktop, caller Caller) {
	var req ControlRequest
	if err := decodeBoundedJSON(w, r, &req, false); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_input", "target_principal_id is required")
		return
	}
	req.normalize()
	if strings.TrimSpace(req.TargetPrincipalID) == "" {
		writeErr(w, http.StatusBadRequest, "invalid_input", "target_principal_id is required")
		return
	}
	if _, eligible, err := h.loadEligibleParticipant(r.Context(), d, caller.PrincipalID, caller.IsDevUser); err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
		return
	} else if !eligible {
		writeErr(w, http.StatusForbidden, "not_a_participant", "caller is not a participant on this desktop")
		return
	}
	if h.rejectIfWatchOnly(w, r, d) {
		return
	}
	if reqAlloc := strings.TrimSpace(req.AllocationID); reqAlloc != "" && reqAlloc != d.AllocationID {
		writeErr(w, http.StatusConflict, "allocation_mismatch", "desktop allocation_id does not match current desktop allocation")
		return
	}
	if d.ControlPaused || d.ActiveOperatorID != caller.PrincipalID || d.PendingOperatorID != "" {
		writeErr(w, http.StatusForbidden, "not_authorized_to_pass", "only the current active operator may pass control")
		return
	}

	targetPart, targetEligible, err := h.loadEligibleParticipant(r.Context(), d, req.TargetPrincipalID, false)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify target participant eligibility")
		return
	}
	if !targetEligible {
		writeErr(w, http.StatusNotFound, "target_not_found", "target participant not found on this desktop")
		return
	}
	if targetPart.PrincipalKind != store.DesktopPrincipalHuman {
		writeErr(w, http.StatusForbidden, "agent_pass_unsupported", "passing control to agent participants is not supported")
		return
	}
	if !store.DesktopRoleCanOperate(targetPart.Role) {
		writeErr(w, http.StatusForbidden, "viewer_cannot_operate", "cannot pass control to a viewer")
		return
	}
	connID := strings.TrimSpace(req.ConnectionID)
	if connID == "" {
		writeErr(w, http.StatusBadRequest, "invalid_input", "connection_id is required to pass control")
		return
	}
	if adapter := h.deps.BrokerAdapter(); adapter != nil {
		var drivingConnID string
		var hostStatus desktop.GateStatus
		var hostOK bool
		if st, ok := adapter.StreamStatus(r.Context(), d.BrokerID, d.ID); ok {
			hostStatus, hostOK = st, true
			d = h.reconcileSessionGeneration(r.Context(), d, st)
			if d.AllocationID != "" && st.InstanceID != "" && st.InstanceID != d.AllocationID {
				writeErr(w, http.StatusConflict, "allocation_mismatch", "desktop host allocation does not match current desktop allocation")
				return
			}
			if st.ControlPaused || st.ActiveOperatorID != caller.PrincipalID {
				writeErr(w, http.StatusForbidden, "not_authorized_to_pass", "only the current active operator may pass control")
				return
			}
			if fromConn := strings.TrimSpace(req.FromConnectionID); fromConn != "" {
				if st.DrivingConnID == "" || fromConn != st.DrivingConnID {
					writeErr(w, http.StatusForbidden, "not_driving_connection", "sending connection_id is not the current driving connection")
					return
				}
			}
			drivingConnID = st.DrivingConnID
		}
		if req.ExpectedSessionGeneration != nil && *req.ExpectedSessionGeneration != d.SessionGeneration {
			writeErr(w, http.StatusConflict, "session_generation_mismatch", "expected_session_generation does not match the current desktop session generation")
			return
		}
		if rid := strings.TrimSpace(req.RequestID); rid != "" {
			if !hostOK || !h.validateRequestForPass(r.Context(), d, hostStatus, rid, caller, drivingConnID, targetPart, connID) {
				writeErr(w, http.StatusConflict, "request_stale", "the control request is no longer valid (withdrawn, disconnected, revoked or superseded); it was removed from the queue")
				return
			}
		}
		if err := h.checkLiveViewerGrant(r.Context(), d.BrokerID, d.ID, d.AllocationID, connID, targetPart.PrincipalID, targetPart.ID); err != nil {
			if errors.Is(err, desktop.ErrTargetConnectionUnavailable) {
				writeErr(w, http.StatusConflict, "target_connection_unavailable", "target viewer connection is not connected on this desktop; reselect a live tab")
				return
			}
			if errors.Is(err, desktop.ErrInstanceMismatch) {
				writeErr(w, http.StatusConflict, "allocation_mismatch", "desktop host allocation does not match current desktop allocation")
				return
			}
		}
		if drivingConnID != "" && connID == drivingConnID {
			writeErr(w, http.StatusConflict, "already_driving_connection", "cannot pass control to the currently driving tab")
			return
		}
	}

	expectedGen := d.ControlGeneration
	if req.ExpectedGeneration != nil {
		expectedGen = *req.ExpectedGeneration
	}
	h.executeControlTransition(w, r, d, expectedGen, targetPart.PrincipalID, targetPart.PrincipalKind, connID, false, controlTransitionOpts{
		caller:                  caller,
		project:                 project,
		requireActiveOperatorID: caller.PrincipalID,
		requireHumanTarget:      true,
	})
}

func (h *Handlers) handleControlPause(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller) {
	var req ControlRequest
	if err := decodeBoundedJSON(w, r, &req, true); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
		return
	}

	callerPart, eligible, err := h.loadEligibleParticipant(r.Context(), d, caller.PrincipalID, caller.IsDevUser)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
		return
	}
	if !eligible {
		writeErr(w, http.StatusForbidden, "not_a_participant", "caller is not a participant on this desktop")
		return
	}
	isActiveDriver := !d.ControlPaused && d.ActiveOperatorID == caller.PrincipalID && d.PendingOperatorID == ""
	if callerPart.Role != store.DesktopRoleOwner && !isActiveDriver {
		writeErr(w, http.StatusForbidden, "not_authorized_to_pause", "only the active operator or desktop owner may pause control")
		return
	}

	expectedGen := d.ControlGeneration
	if req.ExpectedGeneration != nil {
		expectedGen = *req.ExpectedGeneration
	}
	opts := controlTransitionOpts{caller: caller}
	if callerPart.Role != store.DesktopRoleOwner {
		opts.requireActiveOperatorID = caller.PrincipalID
	}
	h.executeControlTransition(w, r, d, expectedGen, "", "", "", true, opts)
}

func (h *Handlers) handleControlConfirmTarget(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller) {
	var req ConfirmTargetRequest
	if err := decodeBoundedJSON(w, r, &req, false); err != nil || strings.TrimSpace(req.TargetID) == "" {
		writeErr(w, http.StatusBadRequest, "invalid_input", "target_id is required")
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
		writeErr(w, http.StatusForbidden, "viewer_cannot_operate", "viewers cannot confirm input targets")
		return
	}
	if caller.PrincipalKind != store.DesktopPrincipalAgent || d.ControlPaused || d.ActiveOperatorID != caller.PrincipalID || d.PendingOperatorID != "" {
		writeErr(w, http.StatusForbidden, "active_agent_driver_required", "only the current active agent driver may confirm target")
		return
	}
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop broker adapter unavailable")
		return
	}
	if err := adapter.ConfirmTarget(r.Context(), d.BrokerID, d.ID, d.AllocationID, caller.PrincipalID, strings.TrimSpace(req.TargetID)); err != nil {
		writeErr(w, http.StatusConflict, "observation_required", "viewer must observe a fresh live frame before confirming target")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"desktop_id":         d.ID,
		"principal_id":       caller.PrincipalID,
		"target_id":          strings.TrimSpace(req.TargetID),
		"control_generation": d.ControlGeneration,
		"confirmed":          true,
	})
}

// handleControlAckObservation validates an authenticated viewer's correlated
// observation acknowledgment bound to the negotiated WebSocket stream marker
// (allocation_id, connection_id, correlation_token, observation_seq,
// session_generation, control_generation, width, height).
//
// Browser-render integration gap (Phase 1.1): this endpoint verifies stream
// delivery correlation on the authenticated viewer WebSocket connection only;
// it does not verify browser canvas decode or visual paint (owned by Phase
// 1.2). Uncorrelated clients fail closed with input blocked; there is no
// fallback to GET polling or RFB incremental requests.
func (h *Handlers) handleControlAckObservation(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller) {
	var req AckObservationRequest
	if err := decodeBoundedJSON(w, r, &req, false); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
		return
	}
	req.ConnectionID = strings.TrimSpace(req.ConnectionID)
	req.CorrelationToken = strings.TrimSpace(req.CorrelationToken)
	if req.ConnectionID == "" || req.CorrelationToken == "" {
		writeErr(w, http.StatusBadRequest, "invalid_input", "connection_id and correlation_token from the viewer stream marker are required")
		return
	}
	if _, eligible, err := h.loadEligibleParticipant(r.Context(), d, caller.PrincipalID, caller.IsDevUser); err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
		return
	} else if !eligible {
		writeErr(w, http.StatusForbidden, "not_a_participant", "caller is not a participant on this desktop")
		return
	}
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop broker adapter unavailable")
		return
	}
	if st, ok := adapter.StreamStatus(r.Context(), d.BrokerID, d.ID); ok {
		d = h.reconcileSessionGeneration(r.Context(), d, st)
	}
	if req.SessionGeneration != d.SessionGeneration {
		writeErr(w, http.StatusConflict, "session_generation_mismatch", "acknowledged session generation does not match the current desktop session generation")
		return
	}
	if err := adapter.AckObservation(r.Context(), d.BrokerID, d.ID, d.AllocationID, req.ConnectionID, caller.PrincipalID, req.CorrelationToken, req.ObservationSeq, req.SessionGeneration, req.ControlGeneration, req.Width, req.Height); err != nil {
		writeErr(w, http.StatusConflict, "observation_not_ready", "refresh write has not completed or correlation marker does not match current observation state")
		return
	}
	isDriving := false
	if st, ok := adapter.StreamStatus(r.Context(), d.BrokerID, d.ID); ok {
		isDriving = st.SessionGeneration == req.SessionGeneration &&
			st.ControlGeneration == req.ControlGeneration &&
			(d.AllocationID == "" || st.InstanceID == "" || st.InstanceID == d.AllocationID) &&
			!st.ControlPaused && st.DrivingConnID != "" && st.DrivingConnID == req.ConnectionID && st.ActiveOperatorID == caller.PrincipalID
	}
	ackResp := map[string]any{
		"desktop_id":            d.ID,
		"principal_id":          caller.PrincipalID,
		"connection_id":         req.ConnectionID,
		"observation_seq":       req.ObservationSeq,
		"session_generation":    req.SessionGeneration,
		"control_generation":    req.ControlGeneration,
		"acknowledged":          true,
		"is_driving_connection": isDriving,
	}
	if viewers, err := adapter.LiveViewers(r.Context(), d.BrokerID, d.ID, d.AllocationID); err == nil {
		for _, v := range viewers {
			if v.ConnectionID == req.ConnectionID && v.PrincipalID == caller.PrincipalID && v.TabLabel != "" {
				ackResp["tab_label"] = v.TabLabel
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, ackResp)
}

// executeControlTransition implements the two-phase host-acknowledged control
// transition with zero input admitted during pending and strict durable-state
// precedence on any failed or ambiguous commit:
//  1. Reserve G = expectedGen + 1 in DB (paused, pending=target).
//  2. Host pause-ack at G (fences prior operator, discards queued input,
//     releases held keys/modifiers).
//  3. Recheck target eligibility/role before conditional DB commit.
//  4. Conditional DB commit (WHERE id, deleted_at IS NULL, control_gen=G,
//     pending_operator_id=target).
//  5. On failed commit: classify authoritative DB row once using strict 5-row
//     precedence (never mutate host on deleting, in-flight pending, active
//     winner, or unreadable/wrong-instance; assist settled pause ONLY if host
//     is strictly behind G without incrementing).
//  6. Host activation at committed G (invalidating observation readiness and
//     scheduling full-frame renewal).
func (h *Handlers) executeControlTransition(w http.ResponseWriter, r *http.Request, d *store.Desktop, expectedGen int64, targetID, targetKind, drivingConnID string, pauseOnly bool, opts controlTransitionOpts) {
	updated, err := h.deps.Store().AdvanceDesktopControl(r.Context(), d.ID, expectedGen, store.DesktopControlUpdate{
		ActiveOperatorID:        "",
		ActiveOperatorKind:      "",
		PendingOperatorID:       targetID,
		PendingOperatorKind:     targetKind,
		ControlPaused:           true,
		Status:                  store.DesktopStatusPaused,
		RequireUnoccupied:       opts.requireUnoccupied,
		RequireActiveOperatorID: opts.requireActiveOperatorID,
	})
	if err != nil {
		if errors.Is(err, store.ErrVersionConflict) {
			if opts.requireUnoccupied {
				writeErr(w, http.StatusConflict, "control_occupied", "desktop control is currently occupied or transferring")
				return
			}
			writeErr(w, http.StatusConflict, "control_generation_conflict", "control generation changed concurrently")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "desktop not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to advance control generation")
		return
	}
	// The generation moved: every pending Ask for Control bound to the
	// previous driver and generation is void.
	h.requests.dropDesktop(d.ID)

	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		if !pauseOnly {
			h.supersedeAbandonedPending(r.Context(), updated, nil)
		}
		writeErr(w, http.StatusServiceUnavailable, "host_ack_failed", "desktop broker adapter unavailable; control remains paused")
		return
	}

	ack, err := adapter.PauseAndAckControl(r.Context(), updated.BrokerID, updated.ID, updated.AllocationID, updated.ControlGeneration)
	if err != nil {
		if !pauseOnly {
			h.supersedeAbandonedPending(r.Context(), updated, adapter)
		}
		writeErr(w, http.StatusServiceUnavailable, "host_ack_failed", "host failed to acknowledge paused control generation")
		return
	}

	if pauseOnly {
		resp, err := h.buildDesktopResponse(r.Context(), updated, opts.caller, &ack)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "store_error", "failed to build desktop response")
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Optional synchronization hook invoked while transition is pending (host
	// paused, zero input admitted) before conditional DB commit.
	h.hookMu.RLock()
	hook := h.beforeCommitHook
	h.hookMu.RUnlock()
	if hook != nil {
		hook()
	}

	// Recheck project access, target participant eligibility, and target viewer
	// liveness immediately before commit.
	if opts.project != nil {
		latestProj, projErr := h.deps.Store().GetProject(r.Context(), opts.project.ID)
		if projErr != nil {
			h.supersedeAbandonedPending(r.Context(), updated, adapter)
			writeErr(w, http.StatusNotFound, "not_found", "desktop project not found")
			return
		}
		if !h.deps.AuthorizeProjectAccess(w, r, latestProj, false) {
			h.supersedeAbandonedPending(r.Context(), updated, adapter)
			return
		}
	}
	allowDevCreator := targetID == opts.caller.PrincipalID && opts.caller.IsDevUser
	targetPart, targetEligible, partErr := h.loadEligibleParticipant(r.Context(), updated, targetID, allowDevCreator)
	if partErr != nil || !targetEligible || !store.DesktopRoleCanOperate(targetPart.Role) {
		h.supersedeAbandonedPending(r.Context(), updated, adapter)
		writeErr(w, http.StatusForbidden, "target_ineligible", "target participant is no longer eligible to operate")
		return
	}
	if opts.requireHumanTarget && targetPart.PrincipalKind != store.DesktopPrincipalHuman {
		h.supersedeAbandonedPending(r.Context(), updated, adapter)
		writeErr(w, http.StatusForbidden, "agent_pass_unsupported", "passing control to agent participants is not supported")
		return
	}
	if liveErr := h.checkLiveViewerGrant(r.Context(), updated.BrokerID, updated.ID, updated.AllocationID, drivingConnID, targetID, targetPart.ID); errors.Is(liveErr, desktop.ErrTargetConnectionUnavailable) {
		h.supersedeAbandonedPending(r.Context(), updated, adapter)
		writeErr(w, http.StatusConflict, "target_connection_unavailable", "target viewer connection disconnected before control activation")
		return
	}

	// Conditional commit: succeeds ONLY if control_generation == updated.ControlGeneration,
	// pending_operator_id == targetID, and deleted_at IS NULL.
	committed, err := h.deps.Store().CommitDesktopControl(r.Context(), updated.ID, updated.ControlGeneration, targetID, store.DesktopControlUpdate{
		ActiveOperatorID:    targetID,
		ActiveOperatorKind:  targetKind,
		PendingOperatorID:   "",
		PendingOperatorKind: "",
		ControlPaused:       false,
		Status:              store.DesktopStatusRunning,
	})
	if err != nil {
		h.handleFailedControlCommit(w, r, d, updated, adapter, opts.caller, targetID, targetKind, drivingConnID, &ack, err)
		return
	}

	// Activate on host ONLY AFTER confirmed DB commit (zero input during pending).
	h.activateCommittedControl(w, r, committed, adapter, opts.caller, targetID, targetKind, drivingConnID, &ack)
}

// supersedeAbandonedPending atomically cancels an abandoned pending grant
// reserved at updated.ControlGeneration by conditionally advancing to a higher
// paused generation G+1 with PendingOperatorID cleared. If CAS fails
// (ErrVersionConflict), a newer transition already took ownership so this
// helper performs zero host mutations.
func (h *Handlers) supersedeAbandonedPending(ctx context.Context, updated *store.Desktop, adapter BrokerAdapter) {
	superseded, err := h.deps.Store().AdvanceDesktopControl(ctx, updated.ID, updated.ControlGeneration, store.DesktopControlUpdate{
		ActiveOperatorID:    "",
		ActiveOperatorKind:  "",
		PendingOperatorID:   "",
		PendingOperatorKind: "",
		ControlPaused:       true,
		Status:              store.DesktopStatusPaused,
	})
	if err != nil {
		return
	}
	if adapter != nil {
		_, _ = adapter.PauseAndAckControl(ctx, superseded.BrokerID, superseded.ID, superseded.AllocationID, superseded.ControlGeneration)
	}
}

// activateCommittedControl activates targetID on the host gate at committed's
// generation. If activation fails after a committed DB row, the reservation
// owner performs one idempotent retry at the same committed generation; if the
// host still fails, it conditionally supersedes the row to a paused generation
// G+1 so the DB never remains stuck durable-active while the host is paused.
func (h *Handlers) activateCommittedControl(w http.ResponseWriter, r *http.Request, committed *store.Desktop, adapter BrokerAdapter, caller Caller, targetID, targetKind, drivingConnID string, ack *desktop.ControlAck) {
	err := adapter.ActivateControl(r.Context(), committed.BrokerID, committed.ID, committed.AllocationID, committed.ControlGeneration, targetID, targetKind, drivingConnID)
	if err != nil && !errors.Is(err, desktop.ErrTargetConnectionUnavailable) {
		// Non-speculative idempotent retry at the same committed generation.
		err = adapter.ActivateControl(r.Context(), committed.BrokerID, committed.ID, committed.AllocationID, committed.ControlGeneration, targetID, targetKind, drivingConnID)
	}
	if err != nil {
		// Host activation failed after commit: conditionally supersede to a
		// higher paused generation so DB and host converge to paused.
		superseded, supErr := h.deps.Store().AdvanceDesktopControl(r.Context(), committed.ID, committed.ControlGeneration, store.DesktopControlUpdate{
			ActiveOperatorID:    "",
			ActiveOperatorKind:  "",
			PendingOperatorID:   "",
			PendingOperatorKind: "",
			ControlPaused:       true,
			Status:              store.DesktopStatusPaused,
		})
		if supErr == nil {
			_, _ = adapter.PauseAndAckControl(r.Context(), superseded.BrokerID, superseded.ID, superseded.AllocationID, superseded.ControlGeneration)
		}
		if errors.Is(err, desktop.ErrTargetConnectionUnavailable) {
			writeErr(w, http.StatusConflict, "target_connection_unavailable", "target viewer connection disconnected before control activation")
			return
		}
		writeErr(w, http.StatusServiceUnavailable, "host_activate_failed", "host failed to activate committed operator; control paused for reconciliation")
		return
	}

	resp, err := h.buildDesktopResponse(r.Context(), committed, caller, ack)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to build desktop response")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleFailedControlCommit reads authoritative DB state once and applies
// strict 5-row durable-state precedence without speculative host mutations.
func (h *Handlers) handleFailedControlCommit(w http.ResponseWriter, r *http.Request, orig, reserved *store.Desktop, adapter BrokerAdapter, caller Caller, targetID, targetKind, drivingConnID string, ack *desktop.ControlAck, commitErr error) {
	cur, getErr := h.deps.Store().GetDesktop(r.Context(), orig.ID)
	// Row 5: missing, unreadable, inconsistent, or wrong instance -> zero host command.
	if getErr != nil || cur == nil || cur.ID != orig.ID || cur.AllocationID != orig.AllocationID {
		if errors.Is(commitErr, store.ErrNotFound) || errors.Is(getErr, store.ErrNotFound) {
			writeErr(w, http.StatusGone, "desktop_deleted", "desktop no longer exists")
			return
		}
		writeErr(w, http.StatusConflict, "control_state_uncertain", "unable to verify authoritative desktop state; reconciliation required")
		return
	}
	// Row 1: deleting or deleted, regardless of other fields -> never activate; leave cleanup to deletion.
	if cur.DeletedAt != nil || cur.Status == store.DesktopStatusDeleting || cur.Status == store.DesktopStatusDeleted {
		writeErr(w, http.StatusGone, "desktop_deleted", "desktop was deleted before commit")
		return
	}
	// Row 2: live, PendingOperatorID non-empty (even if ControlPaused) -> in flight; ZERO host mutation.
	if cur.PendingOperatorID != "" {
		writeErr(w, http.StatusConflict, "control_transition_in_flight", "another control transition is in flight")
		return
	}
	// Row 3: live, no pending, unpaused with active operator -> if this exact
	// reservation already committed despite an ambiguous store error, run the
	// idempotent host activation at G and return its 200 outcome; otherwise
	// preserve the different winner with ZERO host mutation and return 409.
	if !cur.ControlPaused && cur.ActiveOperatorID != "" {
		if cur.ControlGeneration == reserved.ControlGeneration && cur.ActiveOperatorID == targetID {
			h.activateCommittedControl(w, r, cur, adapter, caller, targetID, targetKind, drivingConnID, ack)
			return
		}
		writeErr(w, http.StatusConflict, "control_generation_conflict", "control transition superseded by active operator")
		return
	}
	// Row 4: live, no pending, no active, paused -> settled pause intent;
	// assist ONLY by repeating existing pause at cur.ControlGeneration if host
	// is strictly behind (never increment, never compute G+1).
	if cur.ControlPaused && cur.ActiveOperatorID == "" && cur.PendingOperatorID == "" {
		if st, ok := adapter.StreamStatus(r.Context(), cur.BrokerID, cur.ID); ok && st.ControlGeneration < cur.ControlGeneration {
			_, _ = adapter.PauseAndAckControl(r.Context(), cur.BrokerID, cur.ID, cur.AllocationID, cur.ControlGeneration)
		}
		writeErr(w, http.StatusConflict, "control_generation_conflict", "desktop control is paused")
		return
	}
	// Inconsistent row -> zero host mutation.
	writeErr(w, http.StatusConflict, "control_state_uncertain", "desktop control state changed concurrently")
}

// defaultStreamRevalidateInterval is how often an open stream re-verifies its
// caller's live access. Project-member removal and participant revocation
// close streams immediately through their own hooks; this tick is the
// backstop for access loss with no hook (group membership, hub.desktops being
// turned off, project eligibility changes).
const defaultStreamRevalidateInterval = 15 * time.Second

func (h *Handlers) revalidateInterval() time.Duration {
	if h.streamRevalidate > 0 {
		return h.streamRevalidate
	}
	return defaultStreamRevalidateInterval
}

// streamAccessStillValid reports whether caller may keep an open stream on d:
// hub.desktops still enabled, project still eligible, live project read
// access, live effective project membership (including expiry), and the exact
// desktop participant grant (expectedGrantID, when non-empty) present on a live
// desktop.
func (h *Handlers) streamAccessStillValid(ctx context.Context, d *store.Desktop, caller Caller, expectedGrantID string) bool {
	if !h.deps.GlobalDesktopsExperimentEnabled() || h.sourceUnverified(d) {
		return false
	}
	curProject, err := h.deps.Store().GetProject(ctx, d.ProjectID)
	if err != nil || curProject.Labels == nil || !strings.EqualFold(curProject.Labels[ProjectExperimentOptInLabel], "true") {
		return false
	}
	cur, err := h.deps.Store().GetDesktop(ctx, d.ID)
	if err != nil || cur.DeletedAt != nil {
		return false
	}
	part, eligible, err := h.loadEligibleParticipant(ctx, d, caller.PrincipalID, caller.IsDevUser)
	if err != nil || !eligible {
		return false
	}
	if expectedGrantID != "" && part.ID != expectedGrantID {
		return false
	}
	return h.deps.ProjectAccessAllowed(ctx, curProject)
}

// watchStreamAccess re-verifies access on every tick until done is closed and
// revokes the caller's streams and control as soon as access is lost.
func (h *Handlers) watchStreamAccess(ctx context.Context, done <-chan struct{}, d *store.Desktop, caller Caller, grant *store.DesktopParticipant) {
	ticker := time.NewTicker(h.revalidateInterval())
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}
		if h.streamAccessStillValid(ctx, d, caller, grant.ID) {
			continue
		}
		_ = h.revokePrincipalAccessBefore(ctx, d, caller.PrincipalID, grant.CreatedAt)
	}
}

// resolveViewerDisplayIdentity returns the sanitized display identity used to
// allocate tab labels; it shares resolvePrincipalDisplayName so the receiving
// tab, roster and picker never disagree and never carry raw identifiers.
func (h *Handlers) resolveViewerDisplayIdentity(ctx context.Context, d *store.Desktop, principalID, principalKind string) string {
	if names, err := h.loadRosterDisplayNames(ctx, d); err == nil {
		if name := names[principalID]; name != "" {
			return name
		}
	}
	return h.resolvePrincipalDisplayName(ctx, principalID, principalKind)
}

func (h *Handlers) handleStream(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller) {
	part, eligible, err := h.loadEligibleParticipant(r.Context(), d, caller.PrincipalID, caller.IsDevUser)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify participant eligibility")
		return
	}
	if !eligible {
		writeErr(w, http.StatusForbidden, "not_a_participant", "only authorized desktop participants may open the stream")
		return
	}
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop broker adapter unavailable")
		return
	}
	// Reopen of a saved unverified fixed-console record: refuse before any
	// viewer registration or host lookup.
	if h.sourceUnverified(d) {
		writeErr(w, http.StatusConflict, ErrCodeSourceUnverified, sourceUnverifiedMessage)
		return
	}
	displayName := h.resolveViewerDisplayIdentity(r.Context(), d, part.PrincipalID, part.PrincipalKind)
	// Fence concurrent participant revocation, project access loss, flag-off,
	// or desktop deletion against in-flight WebSocket upgrades by rechecking
	// full live access right before registering the viewer on the multiplexer.
	streamCtx := context.WithoutCancel(r.Context())
	recheck := func() (string, bool) {
		if !h.streamAccessStillValid(streamCtx, d, caller, part.ID) {
			return "", false
		}
		latestPart, pErr := h.deps.Store().GetDesktopParticipant(streamCtx, d.ID, caller.PrincipalID)
		if pErr != nil || latestPart.ID != part.ID {
			return "", false
		}
		return latestPart.Role, true
	}
	// The watcher ends with the stream: the handler does not return until it
	// has stopped, so no goroutine outlives the request.
	done := make(chan struct{})
	watcherExited := make(chan struct{})
	go func() {
		defer close(watcherExited)
		h.watchStreamAccess(streamCtx, done, d, caller, part)
	}()
	defer func() {
		close(done)
		<-watcherExited
	}()
	_ = adapter.ServeStreamAuthorized(w, r, d.BrokerID, d.ID, desktop.ViewerIdentity{
		PrincipalID:    part.PrincipalID,
		PrincipalKind:  part.PrincipalKind,
		Role:           part.Role,
		GrantID:        part.ID,
		GrantCreatedAt: part.CreatedAt,
		DisplayName:    displayName,
	}, h.deps.CheckOrigin, recheck)
}

func (h *Handlers) requireDesktopOwnerOrAdmin(w http.ResponseWriter, r *http.Request, project *store.Project, d *store.Desktop, caller Caller) bool {
	if caller.IsAdmin {
		return true
	}
	part, eligible, err := h.loadEligibleParticipant(r.Context(), d, caller.PrincipalID, caller.IsDevUser)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify desktop owner eligibility")
		return false
	}
	if eligible && part.Role == store.DesktopRoleOwner {
		return true
	}
	writeErr(w, http.StatusForbidden, "owner_required", "desktop owner role is required for this action")
	return false
}

func (h *Handlers) toParticipantResponse(ctx context.Context, p *store.DesktopParticipant, includeGrantSource bool) *DesktopParticipantResponse {
	resp := &DesktopParticipantResponse{
		ID:            p.ID,
		DesktopID:     p.DesktopID,
		PrincipalID:   p.PrincipalID,
		PrincipalKind: p.PrincipalKind,
		DisplayName:   h.resolvePrincipalDisplayName(ctx, p.PrincipalID, p.PrincipalKind),
		Role:          p.Role,
		CreatedAt:     p.CreatedAt,
		UpdatedAt:     p.UpdatedAt,
	}
	if includeGrantSource {
		resp.GrantSource = p.GrantSource
	}
	return resp
}

// sweepIneligibleParticipants filters rawParticipants (grant order) down to
// the eligible ones, deleting and revoking unswept stale grants such as
// expired-then-re-entered humans along the way. It is the only place that
// sweeps; it runs on status reads, never on the stream connect path.
func (h *Handlers) sweepIneligibleParticipants(ctx context.Context, d *store.Desktop, rawParticipants []*store.DesktopParticipant) ([]*store.DesktopParticipant, error) {
	eligibleParticipants := make([]*store.DesktopParticipant, 0, len(rawParticipants))
	for _, p := range rawParticipants {
		if p.GrantSource == "creator" && h.deps.IsDevUser(p.PrincipalID) {
			eligibleParticipants = append(eligibleParticipants, p)
			continue
		}
		eligible, eErr := h.verifyParticipantEligible(ctx, d.ProjectID, p.PrincipalID, p.PrincipalKind)
		if eErr != nil {
			return nil, eErr
		}
		if eligible && p.PrincipalKind == store.DesktopPrincipalHuman && !p.CreatedAt.IsZero() {
			continuous, cErr := h.deps.HasContinuousProjectMembership(ctx, p.PrincipalID, d.ProjectID, p.CreatedAt)
			if cErr != nil {
				return nil, cErr
			}
			if !continuous {
				eligible = false
			}
		}
		if !eligible {
			if delErr := h.deps.Store().DeleteDesktopParticipantBefore(ctx, d.ID, p.PrincipalID, p.CreatedAt); delErr != nil && !errors.Is(delErr, store.ErrNotFound) {
				slog.Warn("desktop stale participant cleanup failed", "desktop_id", d.ID, "principal_id", p.PrincipalID, "error", delErr)
			}
			_ = h.revokePrincipalAccessBefore(ctx, d, p.PrincipalID, p.CreatedAt)
			continue
		}
		eligibleParticipants = append(eligibleParticipants, p)
	}
	return eligibleParticipants, nil
}

func (h *Handlers) buildDesktopResponse(ctx context.Context, d *store.Desktop, caller Caller, ack *desktop.ControlAck) (DesktopResponse, error) {
	rawParticipants, err := h.deps.Store().ListDesktopParticipants(ctx, d.ID)
	if err != nil {
		return DesktopResponse{}, err
	}
	// Number display names over the same raw rows the connect path sees, so
	// the roster agrees with labels allocated before this read's sweep.
	displayByID := h.rosterDisplayNames(ctx, rawParticipants)
	eligibleParticipants, err := h.sweepIneligibleParticipants(ctx, d, rawParticipants)
	if err != nil {
		return DesktopResponse{}, err
	}
	// Retain server-derived grant_source ONLY for authorized desktop Owners
	// and administrators with explicit desktop management authority.
	canSeeGrantSource := caller.IsAdmin
	if !canSeeGrantSource {
		for _, p := range eligibleParticipants {
			if p.PrincipalID == caller.PrincipalID && p.Role == store.DesktopRoleOwner {
				canSeeGrantSource = true
				break
			}
		}
	}
	participants := make([]*DesktopParticipantResponse, 0, len(eligibleParticipants))
	for _, p := range eligibleParticipants {
		pr := h.toParticipantResponse(ctx, p, canSeeGrantSource)
		if name := displayByID[pr.PrincipalID]; name != "" {
			pr.DisplayName = name
		}
		participants = append(participants, pr)
	}
	if h.sourceUnverified(d) {
		// Masked projection: no raw broker/target/allocation, stream path,
		// frames or control for an unverified source, and no host query.
		maskedStatus := ControlStateUnavailable
		if d.Status == store.DesktopStatusDeleting || d.Status == store.DesktopStatusDeleted {
			maskedStatus = d.Status
		}
		return DesktopResponse{
			ID:                 d.ID,
			ProjectID:          d.ProjectID,
			Name:               d.Name,
			Status:             maskedStatus,
			ControlState:       ControlStateUnavailable,
			SessionGeneration:  d.SessionGeneration,
			ControlGeneration:  d.ControlGeneration,
			ControlPaused:      true,
			GrayScreenDetected: true,
			WatchOnly:          true,
			SourceUnverified:   true,
			Participants:       participants,
		}, nil
	}
	var frameReady bool
	grayDetected := true
	var viewerCount int
	var hostStatus desktop.GateStatus
	var hostReachable bool
	if adapter := h.deps.BrokerAdapter(); adapter != nil && d.BrokerID != "" {
		if st, ok := adapter.StreamStatus(ctx, d.BrokerID, d.ID); ok {
			hostStatus = st
			hostReachable = true
			d = h.reconcileSessionGeneration(ctx, d, st)
			frameReady = st.FrameReady
			grayDetected = st.GrayScreenDetected
			viewerCount = st.ViewerCount
		}
	}

	watchOnly := false
	if rep, ok := h.deps.BrokerAdapter().(WatchOnlyReporter); ok && d.BrokerID != "" {
		watchOnly = rep.DesktopWatchOnly(ctx, d.BrokerID, d.ID)
	}

	hostMatched := hostReachable && (d.AllocationID == "" || hostStatus.InstanceID == "" || hostStatus.InstanceID == d.AllocationID)
	status := d.Status
	var controlState string
	activeOpID := ""
	activeOpKind := ""
	controlPaused := true

	switch {
	case !hostMatched:
		controlState = ControlStateUnavailable
		if status != store.DesktopStatusDeleting && status != store.DesktopStatusDeleted {
			status = ControlStateUnavailable
		}
	case d.PendingOperatorID != "":
		controlState = ControlStateTransferring
		status = ControlStateTransferring
	case !d.ControlPaused && d.ActiveOperatorID != "":
		// Report confirmed active ONLY when live host gate matches DB
		// generation, unpaused state, and active operator.
		if hostStatus.ControlGeneration == d.ControlGeneration &&
			!hostStatus.ControlPaused &&
			hostStatus.ActiveOperatorID == d.ActiveOperatorID {
			controlState = ControlStateActive
			activeOpID = d.ActiveOperatorID
			activeOpKind = d.ActiveOperatorKind
			controlPaused = false
		} else {
			controlState = ControlStateTransferring
			status = ControlStateTransferring
		}
	default:
		controlState = ControlStatePaused
		controlPaused = true
	}

	activeOpDisplayName := ""
	activeOpTabLabel := ""
	activeDrivingConnID := ""
	if activeOpID != "" {
		activeOpDisplayName = displayByID[activeOpID]
		if activeOpDisplayName == "" {
			activeOpDisplayName = h.resolvePrincipalDisplayName(ctx, activeOpID, activeOpKind)
		}
		if hostStatus.DrivingConnID != "" {
			if adapter := h.deps.BrokerAdapter(); adapter != nil {
				if live, lErr := adapter.LiveViewers(ctx, d.BrokerID, d.ID, d.AllocationID); lErr == nil {
					for _, v := range live {
						if v.ConnectionID == hostStatus.DrivingConnID && v.PrincipalID == activeOpID {
							activeOpTabLabel = v.TabLabel
							break
						}
					}
				}
			}
			// The driving connection id is disclosed only to the same
			// authenticated human so a sibling tab can bind an explicit
			// Move Control Here to it; other participants never see it.
			if caller.PrincipalID == activeOpID && caller.PrincipalKind == activeOpKind {
				activeDrivingConnID = hostStatus.DrivingConnID
			}
		}
	}

	var controlRequests []ControlRequestResponse
	if controlState == ControlStateActive {
		callerIsDriver := caller.PrincipalID == activeOpID && caller.PrincipalKind == activeOpKind
		controlRequests = h.liveControlRequests(ctx, d, hostStatus, hostMatched, displayByID, caller.PrincipalID, callerIsDriver)
	}

	return DesktopResponse{
		ID:                        d.ID,
		ProjectID:                 d.ProjectID,
		Name:                      d.Name,
		Status:                    status,
		ControlState:              controlState,
		BrokerID:                  d.BrokerID,
		TargetID:                  d.TargetID,
		AllocationID:              d.AllocationID,
		SessionGeneration:         d.SessionGeneration,
		ControlGeneration:         d.ControlGeneration,
		ActiveOperatorID:          activeOpID,
		ActiveOperatorKind:        activeOpKind,
		ActiveOperatorDisplayName: activeOpDisplayName,
		ActiveOperatorTabLabel:    activeOpTabLabel,
		ActiveDrivingConnectionID: activeDrivingConnID,
		PendingOperatorID:         d.PendingOperatorID,
		PendingOperatorKind:       d.PendingOperatorKind,
		ControlPaused:             controlPaused,
		FrameReady:                frameReady,
		GrayScreenDetected:        grayDetected,
		WatchOnly:                 watchOnly,
		ViewerCount:               viewerCount,
		StreamPath:                "/api/v1/desktops/" + d.ID + "/stream",
		Participants:              participants,
		ControlRequests:           controlRequests,
		ControlRequestOutcomes:    h.requests.outcomesFor(d.ID, caller.PrincipalID, time.Now().UTC()),
		ControlAck:                ack,
	}, nil
}
