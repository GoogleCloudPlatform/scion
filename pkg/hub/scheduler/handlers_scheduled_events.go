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

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CreateScheduledEventRequest is the API request for creating a scheduled event.
type CreateScheduledEventRequest struct {
	Name      string `json:"name,omitempty"`    // Optional human-readable label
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

// HandleScheduledEvents routes requests under /api/v1/projects/{projectId}/scheduled-events[/{id}]
func (svc Service) HandleScheduledEvents(w http.ResponseWriter, r *http.Request, projectID, eventPath string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}

	// Require authentication
	identity := svc.identityFromContext(r.Context())
	if identity == nil {
		apierr.Unauthorized(w)
		return
	}

	if !svc.CheckAgentReadScope(w, r) {
		return
	}

	// For agent identities, enforce project isolation
	if agentIdentity := svc.agentIdentityFromContext(r.Context()); agentIdentity != nil {
		if agentIdentity.ProjectID() != projectID {
			apierr.Forbidden(w)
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

	var action authzkernel.Action
	if eventPath == "" {
		switch r.Method {
		case http.MethodGet:
			action = authzkernel.ActionList
		case http.MethodPost:
			action = authzkernel.ActionCreate
		default:
			apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPost)
			return
		}
	} else if subAction != "" {
		if subAction != "output" {
			apierr.NotFound(w, "Scheduled event endpoint")
			return
		}
		if r.Method != http.MethodGet {
			apierr.MethodNotAllowed(w, http.MethodGet)
			return
		}
		action = authzkernel.ActionRead
	} else {
		switch r.Method {
		case http.MethodGet:
			action = authzkernel.ActionRead
		case http.MethodDelete:
			action = authzkernel.ActionDelete
		default:
			apierr.MethodNotAllowed(w, http.MethodGet, http.MethodDelete)
			return
		}
	}

	// Creating a scheduled event authors future work: the credential gate
	// runs before the permission check and before the body is read.
	if action == authzkernel.ActionCreate && !svc.d.AuthorizeScheduleAuthoringCredential(w, r) {
		return
	}

	// Authorize access — fail closed for all identity types.
	if !svc.d.AuthorizeScheduledEventAccess(w, r, projectID, action) {
		return
	}

	// Dispatch to handler — method filtering is done in the authorization
	// block above; only valid methods reach this point.
	if eventPath == "" {
		switch r.Method {
		case http.MethodGet:
			svc.ListScheduledEvents(w, r, projectID)
		case http.MethodPost:
			svc.CreateScheduledEvent(w, r, projectID)
		}
		return
	}

	if subAction == "output" {
		svc.GetScheduledEventOutput(w, r, projectID, eventID)
		return
	}

	// Individual event endpoint
	switch r.Method {
	case http.MethodGet:
		svc.GetScheduledEvent(w, r, projectID, eventID)
	case http.MethodDelete:
		svc.CancelScheduledEvent(w, r, projectID, eventID)
	}
}

// CreateScheduledEvent handles POST /api/v1/projects/{projectId}/scheduled-events
func (svc Service) CreateScheduledEvent(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil || svc.d.Store() == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	var req CreateScheduledEventRequest
	r.Body = http.MaxBytesReader(w, r.Body, firepayload.ScheduleRequestBodyLimit)
	if err := apierr.ReadJSON(r, &req); err != nil {
		apierr.BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	// Validate event type
	if req.EventType == "" {
		apierr.ValidationError(w, "eventType is required", nil)
		return
	}
	if !svc.ScheduledEventTypeSupported(req.EventType) {
		apierr.ValidationError(w, fmt.Sprintf("unsupported event type: %s (supported: %s)", req.EventType, svc.SupportedScheduledEventTypes()), nil)
		return
	}
	if req.NoAuth && req.EventType != "dispatch_agent" {
		apierr.ValidationError(w, "noAuth applies to dispatch_agent events only", nil)
		return
	}
	if req.EventType == firepayload.ScheduledEventTypeExec {
		svc.CreateScheduledExecEvent(w, r, projectID, &req)
		return
	}
	if len(req.Command) > 0 || req.TimeoutSeconds != 0 || req.CaptureOutput != "" {
		apierr.ValidationError(w, "command, timeoutSeconds and captureOutput apply to exec events only", nil)
		return
	}
	if req.Wake && req.EventType != "message" {
		apierr.ValidationError(w, "wake applies to message and exec events only", nil)
		return
	}
	if req.NoAuth && req.Payload != "" {
		apierr.ValidationError(w, "give either payload or noAuth, not both", nil)
		return
	}
	// The payload "raw" tombstone applies to both supported event types:
	// the advanced Payload field is accepted verbatim for "dispatch_agent"
	// too, and neither payload type has a raw field. A "raw" key (any case,
	// any value including false/null) is rejected with 422
	// raw_input_removed before storage and before either event type's own
	// authorization runs. A malformed or non-object payload is rejected
	// first, with a sanitized 400; see validateAndRejectScheduledPayload.
	if !svc.d.ValidateAndRejectScheduledPayload(w, r, req.EventType, req.Payload) {
		return
	}
	if req.EventType == "dispatch_agent" {
		if !svc.d.AuthorizeScheduledDispatchAgentAuthoring(w, r) {
			return
		}
		if !svc.d.AuthorizeAgentCreate(w, r, projectID) {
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
			apierr.ValidationError(w, "agentName is required for dispatch_agent events", nil)
			return
		}
		if !svc.d.TemplateRefAllowed(req.Template) {
			apierr.ValidationError(w, svc.d.TemplateRefRefusal(), nil)
			return
		}
		p := firepayload.DispatchAgentEventPayload{
			AgentName: req.AgentName,
			Template:  req.Template,
			Task:      req.Task,
			Branch:    req.Branch,
			NoAuth:    req.NoAuth,
		}
		payloadBytes, err := json.Marshal(p)
		if err != nil {
			apierr.InternalError(w)
			return
		}
		payload = string(payloadBytes)
	}
	if payload == "" && req.EventType == "message" {
		// Auto-construct payload from convenience fields
		if req.Message == "" {
			apierr.ValidationError(w, "message is required for message events", nil)
			return
		}
		if req.AgentID == "" && req.AgentName == "" {
			apierr.ValidationError(w, "agentId or agentName is required for message events", nil)
			return
		}
		p := firepayload.MessageEventPayload{
			AgentID:   req.AgentID,
			AgentName: req.AgentName,
			Message:   req.Message,
			Interrupt: req.Interrupt,
			Plain:     req.Plain,
			Wake:      req.Wake,
		}
		payloadBytes, err := json.Marshal(p)
		if err != nil {
			apierr.InternalError(w)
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
		if !svc.d.AuthorizeScheduledMessageAuthoring(w, r, projectID, req.Payload, req.AgentID, req.AgentName) {
			return
		}
	}

	// The revision's frozen ceiling is computed before any write.
	ceiling, ok := svc.d.RevisionAuthorityCeiling(w, r, projectID, authzkernel.ActionCreate)
	if !ok {
		return
	}

	// Determine creator identity
	createdBy := ""
	if identity := svc.identityFromContext(r.Context()); identity != nil {
		createdBy = identity.ID()
	}

	evt := store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: projectID,
		Name:      strings.TrimSpace(req.Name),
		EventType: req.EventType,
		FireAt:    fireAt,
		Payload:   payload,
		Status:    store.ScheduledEventPending,
		CreatedBy: createdBy,
		// Record the authoring request's initiator attribution in the same
		// write as the event row (atomic by construction, since
		// ScheduleEvent below issues a single insert), together with the
		// credential's frozen ceiling.
		InitiatorAttribution: svc.d.NewInitiatorAttribution(r.Context()),
		AuthorityCeiling:     ceiling,
	}

	eng := svc.d.Engine()
	if eng == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	if err := eng.ScheduleEvent(r.Context(), evt); err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	svc.WriteCreatedScheduledEvent(w, r, evt)
}

// WriteCreatedScheduledEvent writes the 201 of a created event, read back
// for its full record (CreatedAt etc.), through the response serializer.
func (svc Service) WriteCreatedScheduledEvent(w http.ResponseWriter, r *http.Request, evt store.ScheduledEvent) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	rev := svc.d.NewExecRevealer(r.Context())
	created, err := st.GetScheduledEvent(r.Context(), evt.ID)
	if err != nil {
		// Event was created successfully, but we can't fetch it back — return what we have
		apierr.WriteJSON(w, http.StatusCreated, svc.ScheduledEventResponse(r.Context(), rev, evt))
		return
	}
	apierr.WriteJSON(w, http.StatusCreated, svc.ScheduledEventResponse(r.Context(), rev, *created))
}

// parseScheduledFireTime validates the request's fire time: exactly one of
// FireAt (RFC 3339, in the future) or FireIn (a positive duration). On an
// error it writes the 400 and returns ok=false.
func parseScheduledFireTime(w http.ResponseWriter, req *CreateScheduledEventRequest) (time.Time, bool) {
	if req.FireAt == "" && req.FireIn == "" {
		apierr.ValidationError(w, "either fireAt or fireIn is required", nil)
		return time.Time{}, false
	}
	if req.FireAt != "" && req.FireIn != "" {
		apierr.ValidationError(w, "fireAt and fireIn are mutually exclusive", nil)
		return time.Time{}, false
	}
	if req.FireAt != "" {
		fireAt, err := time.Parse(time.RFC3339, req.FireAt)
		if err != nil {
			apierr.ValidationError(w, "fireAt must be a valid ISO 8601 / RFC 3339 timestamp", nil)
			return time.Time{}, false
		}
		if fireAt.Before(time.Now()) {
			apierr.ValidationError(w, "fireAt must be in the future", nil)
			return time.Time{}, false
		}
		return fireAt, true
	}
	duration, err := time.ParseDuration(req.FireIn)
	if err != nil {
		apierr.ValidationError(w, "fireIn must be a valid Go duration string (e.g. 30m, 1h)", nil)
		return time.Time{}, false
	}
	if duration <= 0 {
		apierr.ValidationError(w, "fireIn must be a positive duration", nil)
		return time.Time{}, false
	}
	return time.Now().Add(duration), true
}

// ListScheduledEvents handles GET /api/v1/projects/{projectId}/scheduled-events
func (svc Service) ListScheduledEvents(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	query := r.URL.Query()
	scope := svc.scheduleListScope(r.Context())

	// An agent caller lists only the events it holds.
	agentID, ok := svc.AgentListFilter(r.Context())
	if !ok {
		apierr.WriteJSON(w, http.StatusOK, ListScheduledEventsResponse{
			Scope:      scope,
			Events:     []ScheduledEventResponse{},
			ServerTime: time.Now().UTC(),
		})
		return
	}
	rawStatus := strings.TrimSpace(query.Get("status"))
	group := query.Get("group")
	if rawStatus != "" && group != "" {
		apierr.ValidationError(w, "cannot specify both status and group", nil)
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
					apierr.ValidationError(w, "status must not be empty", nil)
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
		statusesFilter = []string{store.ScheduledEventPending, store.ScheduledEventFiring, store.ScheduledEventWaiting}
	case "past":
		statusesFilter = []string{
			store.ScheduledEventFired,
			store.ScheduledEventFailed,
			store.ScheduledEventCancelled,
			store.ScheduledEventExpired,
			store.ScheduledEventSkipped,
		}
	default:
		apierr.ValidationError(w, `group must be "pending" or "past"`, nil)
		return
	}

	sortParam := query.Get("sort")
	switch sortParam {
	case "",
		store.ScheduledEventSortCreatedDesc,
		store.ScheduledEventSortFireAtAsc,
		store.ScheduledEventSortCompletedDesc:
	default:
		apierr.ValidationError(w, "sort must be one of created_desc, fire_at_asc, completed_desc", nil)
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
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	events, totalCount := VisibleScheduledRows(r.Context(), svc, projectID, result.Items, result.TotalCount, scheduledEventRowViewOf)
	apierr.WriteJSON(w, http.StatusOK, ListScheduledEventsResponse{
		Scope:      scope,
		Events:     svc.ScheduledEventResponses(r.Context(), svc.d.NewExecRevealer(r.Context()), events),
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
func (svc Service) scheduleListScope(ctx context.Context) string {
	if svc.IsAgentCaller(ctx) {
		return ScheduleListScopeCaller
	}
	return ""
}

// VisibleScheduledRows keeps the rows of one list page that the caller may
// see, each decided by ScheduledEventAccess for ActionList. A user
// caller's decision does not depend on the row, so its page and count are
// returned as listed. An agent caller's list is already narrowed in the
// store to the rows it holds (AgentListFilter); the decision is still made
// per row, and if it drops any row the store's count is omitted.
func VisibleScheduledRows[T any](ctx context.Context, svc Service, projectID string, items []T, totalCount int, rowOf func(*T) firepayload.ScheduledRowView) ([]T, int) {
	if svc.d == nil {
		return []T{}, 0
	}
	if !svc.IsAgentCaller(ctx) {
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
func (svc Service) writeScheduledEventNotFound(w http.ResponseWriter, r *http.Request) {
	if svc.IsAgentCaller(r.Context()) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeNotFound,
			"Scheduled event not found (per-ID scheduled-event endpoints take an event ID; events held by another agent or user are hidden from agent lists and return 403 by ID)", nil)
		return
	}
	apierr.NotFound(w, "Scheduled event")
}

func (svc Service) LoadScheduledEventForProject(w http.ResponseWriter, r *http.Request, projectID, eventID string) (*store.ScheduledEvent, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return nil, false
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return nil, false
	}
	evt, err := st.GetScheduledEvent(r.Context(), eventID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			svc.writeScheduledEventNotFound(w, r)
			return nil, false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return nil, false
	}
	if evt.ProjectID != projectID {
		svc.writeScheduledEventNotFound(w, r)
		return nil, false
	}
	return evt, true
}

// GetScheduledEvent handles GET /api/v1/projects/{projectId}/scheduled-events/{id}
func (svc Service) GetScheduledEvent(w http.ResponseWriter, r *http.Request, projectID, eventID string) {
	evt, ok := svc.LoadScheduledEventForProject(w, r, projectID, eventID)
	if !ok {
		return
	}
	if !svc.d.AuthorizeScheduledEventRow(w, r, projectID, authzkernel.ActionRead, scheduledEventRowViewOf(evt)) {
		return
	}

	apierr.WriteJSON(w, http.StatusOK, svc.ScheduledEventResponse(r.Context(), svc.d.NewExecRevealer(r.Context()), *evt))
}

// CancelScheduledEvent handles DELETE /api/v1/projects/{projectId}/scheduled-events/{id}
func (svc Service) CancelScheduledEvent(w http.ResponseWriter, r *http.Request, projectID, eventID string) {
	evt, ok := svc.LoadScheduledEventForProject(w, r, projectID, eventID)
	if !ok {
		return
	}
	if !svc.d.AuthorizeScheduledEventRow(w, r, projectID, authzkernel.ActionDelete, scheduledEventRowViewOf(evt)) {
		return
	}

	// No future dispatch remains after a cancel, so there is no
	// re-attribution — just a record of who cancelled it, written in the
	// same transaction as the cancel. The in-memory timer is stopped only
	// once the cancel commits, so a failed cancel leaves the event pending
	// and armed.
	audit := svc.d.NewSchedulingAudit(r.Context(), firepayload.MutationTypeScheduledEventCancel, "scheduled_event", eventID)
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	if err := st.WithTx(r.Context(), func(tx store.Store) error {
		if err := tx.CancelScheduledEvent(r.Context(), eventID); err != nil {
			return err
		}
		return tx.CreateMutationAudit(r.Context(), audit)
	}); err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if eng := svc.d.Engine(); eng != nil {
		eng.StopEventTimer(eventID)
	}
	if evt.EventType == firepayload.ScheduledEventTypeExec {
		svc.AuditScheduledExecCancel(r.Context(), *evt)
	}

	w.WriteHeader(http.StatusNoContent)
}
