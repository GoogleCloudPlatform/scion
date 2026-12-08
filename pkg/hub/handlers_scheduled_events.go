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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CreateScheduledEventRequest is the API request for creating a scheduled event.
type CreateScheduledEventRequest struct {
	EventType string `json:"eventType"`         // Required: "message", "dispatch_agent" or "exec"
	FireAt    string `json:"fireAt,omitempty"`  // ISO 8601 absolute time
	FireIn    string `json:"fireIn,omitempty"`  // Duration string (e.g. "30m")
	Payload   string `json:"payload,omitempty"` // Raw JSON payload (advanced)

	// Convenience fields for "message" events — used to auto-construct Payload
	AgentID   string `json:"agentId,omitempty"`
	AgentName string `json:"agentName,omitempty"`
	Message   string `json:"message,omitempty"`
	Interrupt bool   `json:"interrupt,omitempty"`
	Plain     bool   `json:"plain,omitempty"`
	// Wake resumes a suspended target before delivery (ptone/scion#7734).
	Wake bool `json:"wake,omitempty"`

	// There is no top-level raw convenience field. This request surface
	// never accepted one: a "raw" key here is an unknown field that JSON
	// decoding ignores, and the "message" auto-construct path below reads
	// only AgentID/AgentName/Message/Interrupt/Plain. The caller-supplied
	// Payload is different: callers write that JSON directly, so a "raw"
	// key inside it is rejected with raw_input_removed
	// (validateAndRejectScheduledPayload).

	// Convenience fields for "dispatch_agent" events — used to auto-construct Payload
	Template string `json:"template,omitempty"`
	Task     string `json:"task,omitempty"`
	Branch   string `json:"branch,omitempty"`
	NoAuth   bool   `json:"noAuth,omitempty"`

	// Convenience fields for "exec" events (ptone/scion#7883), with
	// AgentID/AgentName: the argv, timeout (0: 60 seconds), and optional
	// captureOutput ("none", "json", or "tail").
	Command        []string `json:"command,omitempty"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty"`
	CaptureOutput  string   `json:"captureOutput,omitempty"`
}

// ListScheduledEventsResponse is the API response for listing scheduled events.
type ListScheduledEventsResponse struct {
	Scope      string                   `json:"scope,omitempty"`
	Events     []ScheduledEventResponse `json:"events"`
	NextCursor string                   `json:"nextCursor,omitempty"`
	TotalCount int                      `json:"totalCount,omitempty"`
	ServerTime time.Time                `json:"serverTime"`
}

// handleScheduledEvents routes requests under /api/v1/projects/{projectId}/scheduled-events[/{id}]
func (s *Server) handleScheduledEvents(w http.ResponseWriter, r *http.Request, projectID, eventPath string) {
	// Require authentication
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return
	}

	if !checkAgentReadScope(w, r) {
		return
	}

	// For agent identities, enforce project isolation
	if agentIdentity := GetAgentIdentityFromContext(r.Context()); agentIdentity != nil {
		if agentIdentity.ProjectID() != projectID {
			Forbidden(w)
			return
		}
	}

	// Determine the action for authorization based on method and path.
	var eventID, subAction string
	if eventPath != "" {
		if idx := strings.IndexByte(eventPath, '/'); idx >= 0 {
			eventID = eventPath[:idx]
			subAction = eventPath[idx+1:]
		} else {
			eventID = eventPath
		}
	}

	var action Action
	if eventPath == "" {
		switch r.Method {
		case http.MethodGet:
			action = ActionList
		case http.MethodPost:
			action = ActionCreate
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodPost)
			return
		}
	} else if subAction != "" {
		if subAction != "output" {
			NotFound(w, "Scheduled event endpoint")
			return
		}
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		action = ActionRead
	} else {
		switch r.Method {
		case http.MethodGet:
			action = ActionRead
		case http.MethodDelete:
			action = ActionDelete
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodDelete)
			return
		}
	}

	// Creating a scheduled event authors future work: the credential gate
	// runs before the permission check and before the body is read.
	if action == ActionCreate && !authorizeScheduleAuthoringCredential(w, r) {
		return
	}

	// Authorize access — fail closed for all identity types.
	if !s.authorizeScheduledEventAccess(w, r, projectID, action) {
		return
	}

	// Dispatch to handler — method filtering is done in the authorization
	// block above; only valid methods reach this point.
	if eventPath == "" {
		switch r.Method {
		case http.MethodGet:
			s.schedSvc().listScheduledEvents(w, r, projectID)
		case http.MethodPost:
			s.createScheduledEvent(w, r, projectID)
		}
		return
	}

	if subAction == "output" {
		s.getScheduledEventOutput(w, r, projectID, eventID)
		return
	}

	// Individual event endpoint
	switch r.Method {
	case http.MethodGet:
		s.schedSvc().getScheduledEvent(w, r, projectID, eventID)
	case http.MethodDelete:
		s.cancelScheduledEvent(w, r, projectID, eventID)
	}
}

// createScheduledEvent handles POST /api/v1/projects/{projectId}/scheduled-events
func (s *Server) createScheduledEvent(w http.ResponseWriter, r *http.Request, projectID string) {
	var req CreateScheduledEventRequest
	r.Body = http.MaxBytesReader(w, r.Body, scheduleRequestBodyLimit)
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	// Validate event type
	if req.EventType == "" {
		ValidationError(w, "eventType is required", nil)
		return
	}
	if !s.scheduledEventTypeSupported(req.EventType) {
		ValidationError(w, fmt.Sprintf("unsupported event type: %s (supported: %s)", req.EventType, s.supportedScheduledEventTypes()), nil)
		return
	}
	if req.NoAuth && req.EventType != "dispatch_agent" {
		ValidationError(w, "noAuth applies to dispatch_agent events only", nil)
		return
	}
	if req.EventType == scheduledEventTypeExec {
		s.createScheduledExecEvent(w, r, projectID, &req)
		return
	}
	if len(req.Command) > 0 || req.TimeoutSeconds != 0 || req.CaptureOutput != "" {
		ValidationError(w, "command, timeoutSeconds and captureOutput apply to exec events only", nil)
		return
	}
	if req.Wake && req.EventType != "message" {
		ValidationError(w, "wake applies to message events only", nil)
		return
	}
	if req.NoAuth && req.Payload != "" {
		ValidationError(w, "give either payload or noAuth, not both", nil)
		return
	}
	// The payload "raw" tombstone applies to both supported event types:
	// the advanced Payload field is accepted verbatim for "dispatch_agent"
	// too, and neither payload type has a raw field. A "raw" key (any case,
	// any value including false/null) is rejected with 422
	// raw_input_removed before storage and before either event type's own
	// authorization runs. A malformed or non-object payload is rejected
	// first, with a sanitized 400; see validateAndRejectScheduledPayload.
	if !s.validateAndRejectScheduledPayload(w, r, req.EventType, req.Payload) {
		return
	}
	if req.EventType == "dispatch_agent" {
		if !s.authorizeScheduledDispatchAgentAuthoring(w, r) {
			return
		}
		if !s.authorizeAgentCreate(w, r, projectID) {
			return
		}
	}
	fireAt, ok := parseScheduledFireTime(w, &req)
	if !ok {
		return
	}

	// Build payload
	payload := req.Payload
	if payload == "" && req.EventType == "dispatch_agent" {
		if req.AgentName == "" {
			ValidationError(w, "agentName is required for dispatch_agent events", nil)
			return
		}
		if !templateRefAllowed(req.Template) {
			ValidationError(w, templateRefRefusal, nil)
			return
		}
		p := DispatchAgentEventPayload{
			AgentName: req.AgentName,
			Template:  req.Template,
			Task:      req.Task,
			Branch:    req.Branch,
			NoAuth:    req.NoAuth,
		}
		payloadBytes, err := json.Marshal(p)
		if err != nil {
			InternalError(w)
			return
		}
		payload = string(payloadBytes)
	}
	if payload == "" && req.EventType == "message" {
		// Auto-construct payload from convenience fields
		if req.Message == "" {
			ValidationError(w, "message is required for message events", nil)
			return
		}
		if req.AgentID == "" && req.AgentName == "" {
			ValidationError(w, "agentId or agentName is required for message events", nil)
			return
		}
		p := MessageEventPayload{
			AgentID:   req.AgentID,
			AgentName: req.AgentName,
			Message:   req.Message,
			Interrupt: req.Interrupt,
			Plain:     req.Plain,
			Wake:      req.Wake,
		}
		payloadBytes, err := json.Marshal(p)
		if err != nil {
			InternalError(w)
			return
		}
		payload = string(payloadBytes)
	}
	// C1 containment: for message events, validate that the target agent
	// resolves, belongs to this project (or cross-project messaging is enabled),
	// and the caller is authorized to message it. Scheduled messages are
	// request-derived (not system-plane) and must pass the same authorization
	// as direct sends — both at authoring and again at fire time.
	if req.EventType == "message" {
		if !s.authorizeScheduledMessageAuthoring(w, r, projectID, req.Payload, req.AgentID, req.AgentName) {
			return
		}
	}

	// The revision's frozen ceiling is computed before any write.
	ceiling, ok := s.revisionAuthorityCeiling(w, r, projectID, ActionCreate)
	if !ok {
		return
	}

	// Determine creator identity
	createdBy := ""
	if identity := GetIdentityFromContext(r.Context()); identity != nil {
		createdBy = identity.ID()
	}

	evt := store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: projectID,
		EventType: req.EventType,
		FireAt:    fireAt,
		Payload:   payload,
		Status:    store.ScheduledEventPending,
		CreatedBy: createdBy,
		// Record the authoring request's initiator attribution in the same
		// write as the event row (atomic by construction, since
		// ScheduleEvent below issues a single insert), together with the
		// credential's frozen ceiling.
		InitiatorAttribution: newInitiatorAttribution(r.Context()),
		AuthorityCeiling:     ceiling,
	}

	if err := s.scheduler.ScheduleEvent(r.Context(), evt); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	s.writeCreatedScheduledEvent(w, r, evt)
}

// writeCreatedScheduledEvent writes the 201 of a created event, read back
// for its full record (CreatedAt etc.), through the response serializer.
func (s *Server) writeCreatedScheduledEvent(w http.ResponseWriter, r *http.Request, evt store.ScheduledEvent) {
	rev := s.newExecRevealer(r.Context())
	created, err := s.store.GetScheduledEvent(r.Context(), evt.ID)
	if err != nil {
		// Event was created successfully, but we can't fetch it back — return what we have
		writeJSON(w, http.StatusCreated, s.scheduledEventResponse(r.Context(), rev, evt))
		return
	}
	writeJSON(w, http.StatusCreated, s.scheduledEventResponse(r.Context(), rev, *created))
}

// parseScheduledFireTime validates the request's fire time: exactly one of
// FireAt (RFC 3339, in the future) or FireIn (a positive duration). On an
// error it writes the 400 and returns ok=false.
func parseScheduledFireTime(w http.ResponseWriter, req *CreateScheduledEventRequest) (time.Time, bool) {
	if req.FireAt == "" && req.FireIn == "" {
		ValidationError(w, "either fireAt or fireIn is required", nil)
		return time.Time{}, false
	}
	if req.FireAt != "" && req.FireIn != "" {
		ValidationError(w, "fireAt and fireIn are mutually exclusive", nil)
		return time.Time{}, false
	}
	if req.FireAt != "" {
		fireAt, err := time.Parse(time.RFC3339, req.FireAt)
		if err != nil {
			ValidationError(w, "fireAt must be a valid ISO 8601 / RFC 3339 timestamp", nil)
			return time.Time{}, false
		}
		if fireAt.Before(time.Now()) {
			ValidationError(w, "fireAt must be in the future", nil)
			return time.Time{}, false
		}
		return fireAt, true
	}
	duration, err := time.ParseDuration(req.FireIn)
	if err != nil {
		ValidationError(w, "fireIn must be a valid Go duration string (e.g. 30m, 1h)", nil)
		return time.Time{}, false
	}
	if duration <= 0 {
		ValidationError(w, "fireIn must be a positive duration", nil)
		return time.Time{}, false
	}
	return time.Now().Add(duration), true
}

// listScheduledEvents handles GET /api/v1/projects/{projectId}/scheduled-events
func (svc schedulerService) listScheduledEvents(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	query := r.URL.Query()
	scope := svc.scheduleListScope(r.Context())

	// An agent caller lists only the events it holds.
	agentID, ok := svc.agentListFilter(r.Context())
	if !ok {
		writeJSON(w, http.StatusOK, ListScheduledEventsResponse{
			Scope:      scope,
			Events:     []ScheduledEventResponse{},
			ServerTime: time.Now().UTC(),
		})
		return
	}
	rawStatus := strings.TrimSpace(query.Get("status"))
	group := query.Get("group")
	if rawStatus != "" && group != "" {
		ValidationError(w, "cannot specify both status and group", nil)
		return
	}

	var (
		statusFilter   string
		statusesFilter []string
	)
	switch group {
	case "":
		if rawStatus != "" {
			if strings.Contains(rawStatus, ",") {
				for _, part := range strings.Split(rawStatus, ",") {
					trimmed := strings.TrimSpace(part)
					if trimmed != "" {
						statusesFilter = append(statusesFilter, trimmed)
					}
				}
				if len(statusesFilter) == 0 {
					ValidationError(w, "status must not be empty", nil)
					return
				}
				if len(statusesFilter) == 1 {
					statusFilter = statusesFilter[0]
					statusesFilter = nil
				}
			} else {
				statusFilter = rawStatus
			}
		}
	case "pending":
		statusesFilter = []string{store.ScheduledEventPending, store.ScheduledEventFiring}
	case "past":
		statusesFilter = []string{
			store.ScheduledEventFired,
			store.ScheduledEventFailed,
			store.ScheduledEventCancelled,
			store.ScheduledEventExpired,
			store.ScheduledEventSkipped,
		}
	default:
		ValidationError(w, `group must be "pending" or "past"`, nil)
		return
	}

	sortParam := query.Get("sort")
	switch sortParam {
	case "",
		store.ScheduledEventSortCreatedDesc,
		store.ScheduledEventSortFireAtAsc,
		store.ScheduledEventSortCompletedDesc:
	default:
		ValidationError(w, "sort must be one of created_desc, fire_at_asc, completed_desc", nil)
		return
	}

	filter := store.ScheduledEventFilter{
		ProjectID:        projectID,
		EventType:        query.Get("eventType"),
		Status:           statusFilter,
		Statuses:         statusesFilter,
		Sort:             sortParam,
		InitiatorAgentID: agentID,
	}

	result, err := st.ListScheduledEvents(r.Context(), filter, svc.d.ListOptionsFromQuery(query))
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	events, totalCount := visibleScheduledRows(r.Context(), svc, projectID, result.Items, result.TotalCount, scheduledEventRowViewOf)
	writeJSON(w, http.StatusOK, ListScheduledEventsResponse{
		Scope:      scope,
		Events:     svc.scheduledEventResponses(r.Context(), svc.d.NewExecRevealer(r.Context()), events),
		NextCursor: result.NextCursor,
		TotalCount: totalCount,
		ServerTime: time.Now().UTC(),
	})
}

func scheduledEventRowViewOf(evt *store.ScheduledEvent) firepayload.ScheduledRowView {
	return firepayload.ScheduledRowView{Attribution: evt.InitiatorAttribution}
}

// scheduleListScope returns ScheduleListScopeCaller when the caller's list is
// narrowed to rows held by the calling agent, and "" otherwise.
func (svc schedulerService) scheduleListScope(ctx context.Context) string {
	if svc.isAgentCaller(ctx) {
		return ScheduleListScopeCaller
	}
	return ""
}

// visibleScheduledRows keeps the rows of one list page that the caller may
// see, each decided by ScheduledEventAccess for ActionList. A user
// caller's decision does not depend on the row, so its page and count are
// returned as listed. An agent caller's list is already narrowed in the
// store to the rows it holds (agentListFilter); the decision is still made
// per row, and if it drops any row the store's count is omitted.
func visibleScheduledRows[T any](ctx context.Context, svc schedulerService, projectID string, items []T, totalCount int, rowOf func(*T) firepayload.ScheduledRowView) ([]T, int) {
	if svc.d == nil {
		return []T{}, 0
	}
	if !svc.isAgentCaller(ctx) {
		return items, totalCount
	}
	visible := make([]T, 0, len(items))
	for i := range items {
		if svc.d.ScheduledEventAccess(ctx, projectID, authzkernel.ActionList, rowOf(&items[i])).Allowed {
			visible = append(visible, items[i])
		}
	}
	if len(visible) != len(items) {
		totalCount = 0
	}
	return visible, totalCount
}

// writeScheduledEventNotFound writes the per-ID 404 response for scheduled
// events. Both missing IDs (including non-UUID names) and cross-project IDs
// go through this helper so the two cases return the exact same body.
func (svc schedulerService) writeScheduledEventNotFound(w http.ResponseWriter, r *http.Request) {
	if svc.isAgentCaller(r.Context()) {
		writeError(w, http.StatusNotFound, ErrCodeNotFound,
			"Scheduled event not found (per-ID scheduled-event endpoints take an event ID; events held by another agent or user are hidden from agent lists and return 403 by ID)", nil)
		return
	}
	NotFound(w, "Scheduled event")
}

func (svc schedulerService) loadScheduledEventForProject(w http.ResponseWriter, r *http.Request, projectID, eventID string) (*store.ScheduledEvent, bool) {
	if svc.d == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return nil, false
	}
	st := svc.d.Store()
	if st == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return nil, false
	}
	evt, err := st.GetScheduledEvent(r.Context(), eventID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			svc.writeScheduledEventNotFound(w, r)
			return nil, false
		}
		writeErrorFromErr(w, err, "")
		return nil, false
	}
	if evt.ProjectID != projectID {
		svc.writeScheduledEventNotFound(w, r)
		return nil, false
	}
	return evt, true
}

// getScheduledEvent handles GET /api/v1/projects/{projectId}/scheduled-events/{id}
func (svc schedulerService) getScheduledEvent(w http.ResponseWriter, r *http.Request, projectID, eventID string) {
	evt, ok := svc.loadScheduledEventForProject(w, r, projectID, eventID)
	if !ok {
		return
	}
	if !svc.d.AuthorizeScheduledEventRow(w, r, projectID, authzkernel.ActionRead, scheduledEventRowViewOf(evt)) {
		return
	}

	writeJSON(w, http.StatusOK, svc.scheduledEventResponse(r.Context(), svc.d.NewExecRevealer(r.Context()), *evt))
}

// cancelScheduledEvent handles DELETE /api/v1/projects/{projectId}/scheduled-events/{id}
func (s *Server) cancelScheduledEvent(w http.ResponseWriter, r *http.Request, projectID, eventID string) {
	evt, ok := s.loadScheduledEventForProject(w, r, projectID, eventID)
	if !ok {
		return
	}
	if !s.authorizeScheduledEventRow(w, r, projectID, ActionDelete, scheduledEventRowOf(evt)) {
		return
	}

	// No future dispatch remains after a cancel, so there is no
	// re-attribution — just a record of who cancelled it, written in the
	// same transaction as the cancel. The in-memory timer is stopped only
	// once the cancel commits, so a failed cancel leaves the event pending
	// and armed.
	audit := newScheduledEventAudit(r.Context(), mutationTypeScheduledEventCancel, eventID)
	if err := s.store.WithTx(r.Context(), func(tx store.Store) error {
		if err := tx.CancelScheduledEvent(r.Context(), eventID); err != nil {
			return err
		}
		return tx.CreateMutationAudit(r.Context(), audit)
	}); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if s.scheduler != nil {
		s.scheduler.StopEventTimer(eventID)
	}
	if evt.EventType == scheduledEventTypeExec {
		s.auditScheduledExecCancel(r.Context(), *evt)
	}

	w.WriteHeader(http.StatusNoContent)
}
