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
	"bytes"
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
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/schedcron"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CreateScheduleRequest is the API request for creating a recurring schedule.
//
// NOTE (O-R2-3): Message targets are specified via AgentName (convenience) or
// raw Payload (advanced). AgentID, Command, and TimeoutSeconds are convenience
// fields for "exec" schedules only (ptone/scion#7884) and are rejected on
// non-exec schedules.
type CreateScheduleRequest struct {
	Name      string `json:"name"`
	CronExpr  string `json:"cronExpr"`
	TimeZone  string `json:"timeZone,omitempty"` // IANA zone for CronExpr; empty or "UTC" means UTC
	EventType string `json:"eventType"`
	Payload   string `json:"payload,omitempty"` // Raw JSON payload (advanced)

	// Convenience fields for "message" events — used to auto-construct Payload
	AgentName string `json:"agentName,omitempty"`
	Message   string `json:"message,omitempty"`
	Interrupt bool   `json:"interrupt,omitempty"`
	// Wake resumes a suspended target before delivery (ptone/scion#7734).
	Wake bool `json:"wake,omitempty"`

	// Convenience fields for "dispatch_agent" events — used to auto-construct Payload
	Template string `json:"template,omitempty"`
	Task     string `json:"task,omitempty"`
	Branch   string `json:"branch,omitempty"`
	NoAuth   bool   `json:"noAuth,omitempty"`

	// Convenience fields for "exec" events (ptone/scion#7884)
	AgentID        string   `json:"agentId,omitempty"`
	Command        []string `json:"command,omitempty"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty"`
	CaptureOutput  string   `json:"captureOutput,omitempty"`

	// Actions is refused on schedules until Stage 4 convergence (action-arrays §1).
	Actions json.RawMessage `json:"actions,omitempty"`
}

// UpdateScheduleRequest is the API request for updating a recurring schedule.
type UpdateScheduleRequest struct {
	Name     string `json:"name,omitempty"`
	CronExpr string `json:"cronExpr,omitempty"`
	// TimeZone is the IANA zone for the cron expression. Absent leaves the
	// stored zone unchanged; "" (or "UTC") sets it back to UTC.
	TimeZone  *string `json:"timeZone,omitempty"`
	EventType string  `json:"eventType,omitempty"`
	Payload   string  `json:"payload,omitempty"`
	Status    string  `json:"status,omitempty"`

	// Convenience fields for "exec" schedules (ptone/scion#7884, ptone/scion#7887).
	AgentID        string   `json:"agentId,omitempty"`
	AgentName      string   `json:"agentName,omitempty"`
	Command        []string `json:"command,omitempty"`
	TimeoutSeconds *int     `json:"timeoutSeconds,omitempty"`
	CaptureOutput  *string  `json:"captureOutput,omitempty"`
	Wake           *bool    `json:"wake,omitempty"`

	// Actions is refused on schedules until Stage 4 convergence (action-arrays §1).
	Actions json.RawMessage `json:"actions,omitempty"`
}

// ScheduleListScopeCaller indicates that a list response is filtered to rows
// held by the calling principal (an agent caller).
const ScheduleListScopeCaller = "caller"

// ListSchedulesResponse is the API response for listing schedules.
type ListSchedulesResponse struct {
	Scope      string             `json:"scope,omitempty"`
	Schedules  []ScheduleResponse `json:"schedules"`
	NextCursor string             `json:"nextCursor,omitempty"`
	TotalCount int                `json:"totalCount,omitempty"`
	ServerTime time.Time          `json:"serverTime"`
}

// HandleSchedules routes requests under /api/v1/projects/{projectId}/schedules[/{id}[/{action}]]
func (svc Service) HandleSchedules(w http.ResponseWriter, r *http.Request, projectID, schedulePath string) {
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

	// Parse schedule ID and optional sub-action once, reused for both
	// authorization and dispatch below.
	pathParts := strings.SplitN(schedulePath, "/", 2)

	// Determine the authorization action from method and path. authoring
	// is set for the routes that author future work (create, update and
	// resume); pause and delete only stop future runs.
	var authzAction authzkernel.Action
	authoring := false
	if schedulePath == "" {
		switch r.Method {
		case http.MethodGet:
			authzAction = authzkernel.ActionList
		case http.MethodPost:
			authzAction = authzkernel.ActionCreate
			authoring = true
		default:
			apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPost)
			return
		}
	} else {
		subAction := ""
		if len(pathParts) > 1 {
			subAction = pathParts[1]
		}

		switch subAction {
		case "":
			switch r.Method {
			case http.MethodGet:
				authzAction = authzkernel.ActionRead
			case http.MethodPatch:
				authzAction = authzkernel.ActionUpdate
				authoring = true
			case http.MethodDelete:
				authzAction = authzkernel.ActionDelete
			default:
				apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPatch, http.MethodDelete)
				return
			}
		case "pause", "resume", "run":
			if r.Method != http.MethodPost {
				apierr.MethodNotAllowed(w, http.MethodPost)
				return
			}
			authzAction = authzkernel.ActionUpdate
			authoring = subAction == "resume" || subAction == "run"
		case "history":
			if r.Method != http.MethodGet {
				apierr.MethodNotAllowed(w, http.MethodGet)
				return
			}
			authzAction = authzkernel.ActionRead
		default:
			apierr.NotFound(w, "Schedule action")
			return
		}
	}

	// The authoring credential gate runs before the permission check and
	// before any schedule lookup or body read.
	if authoring && !svc.d.AuthorizeScheduleAuthoringCredential(w, r) {
		return
	}

	// Pause and delete only stop future runs: when the project-level gate
	// refuses them, the user who created the schedule may still do them
	// (ScheduleCreatorMayStop). The gate is decided once either way;
	// everything else, and every other caller, gets the gate alone.
	stopOnly := schedulePath != "" &&
		(((len(pathParts) == 1 || pathParts[1] == "") && r.Method == http.MethodDelete) ||
			(len(pathParts) > 1 && pathParts[1] == "pause"))
	var creatorStop func() bool
	// creatorRevision is set when the creator path allowed the request: the
	// authorization revision it checked, which the handler compares with the
	// row it reloads.
	var creatorRevision *int
	if stopOnly {
		creatorStop = func() bool {
			rev, ok := svc.ScheduleCreatorMayStop(r, projectID, pathParts[0])
			if ok {
				creatorRevision = &rev
			}
			return ok
		}
	}

	// Authorize access — fail closed for all identity types.
	if !svc.d.AuthorizeScheduledEventAccessOr(w, r, projectID, authzAction, creatorStop) {
		return
	}

	// Dispatch to handler — method filtering is done in the authorization
	// block above; only valid methods reach this point.
	if schedulePath == "" {
		switch r.Method {
		case http.MethodGet:
			svc.ListSchedules(w, r, projectID)
		case http.MethodPost:
			svc.CreateSchedule(w, r, projectID)
		}
		return
	}

	scheduleID := pathParts[0]
	routeAction := ""
	if len(pathParts) > 1 {
		routeAction = pathParts[1]
	}

	switch routeAction {
	case "":
		// Individual schedule endpoint
		switch r.Method {
		case http.MethodGet:
			svc.GetSchedule(w, r, projectID, scheduleID)
		case http.MethodPatch:
			svc.UpdateSchedule(w, r, projectID, scheduleID)
		case http.MethodDelete:
			svc.DeleteSchedule(w, r, projectID, scheduleID, creatorRevision)
		}
	case "pause":
		svc.PauseSchedule(w, r, projectID, scheduleID, creatorRevision)
	case "resume":
		svc.ResumeSchedule(w, r, projectID, scheduleID)
	case "run":
		svc.RunScheduleNow(w, r, projectID, scheduleID)
	case "history":
		svc.GetScheduleHistory(w, r, projectID, scheduleID)
	}
}

// CreateSchedule handles POST /api/v1/projects/{projectId}/schedules
func (svc Service) CreateSchedule(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}

	var req CreateScheduleRequest
	r.Body = http.MaxBytesReader(w, r.Body, firepayload.ScheduleRequestBodyLimit)
	if err := apierr.ReadJSON(r, &req); err != nil {
		apierr.BadRequest(w, "Invalid request body: "+err.Error())
		return
	}
	if len(bytes.TrimSpace(req.Actions)) > 0 && !bytes.Equal(bytes.TrimSpace(req.Actions), []byte("null")) {
		apierr.ValidationError(w, "actions is not supported for schedules", map[string]any{"field": "actions"})
		return
	}

	// Validate required fields
	if req.Name == "" {
		apierr.ValidationError(w, "name is required", nil)
		return
	}
	if req.CronExpr == "" {
		apierr.ValidationError(w, "cronExpr is required", nil)
		return
	}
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
		svc.CreateExecSchedule(w, r, projectID, &req)
		return
	}
	if req.AgentID != "" || req.Command != nil || req.TimeoutSeconds != 0 || req.CaptureOutput != "" {
		apierr.ValidationError(w, "agentId, command, timeoutSeconds and captureOutput apply to exec schedules only", nil)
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
	// Recurring schedules accept (ptone/scion#2200)
	// the same advanced Payload JSON as one-shot scheduled events and must
	// be tombstoned the same way (see CreateScheduledEvent), for both
	// supported event types — not just "message". A malformed or non-object
	// payload is rejected first, with a sanitized 400; see
	// validateAndRejectScheduledPayload for the required order.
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
	// Validate the cron expression (standard 5-field, no zone prefix) and
	// the time zone it is evaluated in (empty means UTC).
	if _, err := schedcron.ParseScheduleCron(req.CronExpr); err != nil {
		writeCronParseError(w, err)
		return
	}
	if !svc.CheckScheduleFrequency(w, req.CronExpr) {
		return
	}
	timeZone, err := schedcron.NormalizeScheduleTimeZone(req.TimeZone)
	if err != nil {
		writeScheduleTimingError(w, err)
		return
	}

	// Build payload
	payload := req.Payload
	if payload == "" && req.EventType == "dispatch_agent" {
		if req.AgentName == "" {
			apierr.ValidationError(w, "agentName is required for dispatch_agent schedules", nil)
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
		payloadBytes, marshalErr := json.Marshal(p)
		if marshalErr != nil {
			apierr.InternalError(w)
			return
		}
		payload = string(payloadBytes)
	}
	if payload == "" && req.EventType == "message" {
		if req.Message == "" {
			apierr.ValidationError(w, "message is required for message schedules (or provide raw payload)", nil)
			return
		}
		if req.AgentName == "" {
			apierr.ValidationError(w, "agentName is required for message schedules", nil)
			return
		}
		p := firepayload.MessageEventPayload{
			AgentName: req.AgentName,
			Message:   req.Message,
			Interrupt: req.Interrupt,
			Wake:      req.Wake,
		}
		payloadBytes, marshalErr := json.Marshal(p)
		if marshalErr != nil {
			apierr.InternalError(w)
			return
		}
		payload = string(payloadBytes)
	}
	// C1 containment: validate target agent resolution and authorization for
	// message schedules.
	if req.EventType == "message" {
		if !svc.d.AuthorizeScheduledMessageAuthoring(w, r, projectID, req.Payload, "", req.AgentName) {
			return
		}
	}

	// The revision's frozen ceiling is computed before any write.
	ceiling, ok := svc.d.RevisionAuthorityCeiling(w, r, projectID, authzkernel.ActionCreate)
	if !ok {
		return
	}

	// Compute next run time
	nextRunAt, err := schedcron.ScheduleNextRun(req.CronExpr, timeZone, time.Now().UTC())
	if err != nil {
		writeScheduleTimingError(w, err)
		return
	}

	// Determine creator identity
	createdBy := ""
	if identity := svc.identityFromContext(r.Context()); identity != nil {
		createdBy = identity.ID()
	}

	schedule := store.Schedule{
		ID:        api.NewUUID(),
		ProjectID: projectID,
		Name:      req.Name,
		CronExpr:  req.CronExpr,
		TimeZone:  timeZone,
		EventType: req.EventType,
		Payload:   payload,
		Status:    store.ScheduleStatusActive,
		NextRunAt: &nextRunAt,
		CreatedBy: createdBy,
		// Record the authoring request's initiator attribution in the same
		// write as the schedule row, together with the credential's frozen
		// ceiling.
		InitiatorAttribution: svc.d.NewInitiatorAttribution(r.Context()),
		AuthorityCeiling:     ceiling,
	}

	// The creation-time provenance stamp comes from the request's
	// principal, never from the request body.
	if err := svc.d.StampSchedule(r.Context(), &schedule); err != nil {
		if !svc.d.WriteFixtureRootError(w, err) {
			apierr.WriteErrorFromErr(w, err, "")
		}
		return
	}

	// The per-project recurring schedule cap is checked in the same
	// transaction as the insert, under the per-project quota lock.
	maxActive := svc.d.Config().ScheduleMaxActivePerProject
	if err := st.CreateScheduleChecked(r.Context(), &schedule, 1, func(snap store.ScheduledExecQuotaSnapshot) error {
		return schedcron.ScheduleQuotaCheck(snap, maxActive)
	}); err != nil {
		if svc.writeScheduleQuotaError(w, err) {
			return
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			svc.writeScheduleNameConflict(w, r, req.Name)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	// Fetch the created schedule to get the full record
	created, err := st.GetSchedule(r.Context(), schedule.ID)
	if err != nil {
		apierr.WriteJSON(w, http.StatusCreated, BuildScheduleResponse(svc.d.NewExecRevealer(r.Context()), schedule))
		return
	}

	apierr.WriteJSON(w, http.StatusCreated, BuildScheduleResponse(svc.d.NewExecRevealer(r.Context()), *created))
}

// writeScheduleNameConflict writes the 409 Conflict response when creating or
// renaming a recurring schedule collides with an existing (project_id, name).
// The message interpolates only the caller's requested name and never loads or
// discloses any field of the conflicting row (ID, holder, cron, status, or
// payload).
func (svc Service) writeScheduleNameConflict(w http.ResponseWriter, r *http.Request, name string) {
	if svc.IsAgentCaller(r.Context()) {
		apierr.Conflict(w, fmt.Sprintf(
			"Schedule %q already exists in this project; if it does not appear in 'scion schedule list', it is held by another principal and not visible to this agent",
			name))
		return
	}
	apierr.Conflict(w, fmt.Sprintf("Schedule %q already exists in this project", name))
}

// writeScheduleNotFound writes the per-ID 404 response for schedules. Both
// missing IDs (including non-UUID names) and cross-project IDs go through this
// helper so the two cases return the exact same body.
func (svc Service) writeScheduleNotFound(w http.ResponseWriter, r *http.Request) {
	if svc.IsAgentCaller(r.Context()) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeNotFound,
			"Schedule not found (per-ID schedule endpoints take a schedule ID, not a name; schedules held by another agent or user are hidden from agent lists and return 403 by ID)", nil)
		return
	}
	apierr.NotFound(w, "Schedule")
}

func (svc Service) LoadScheduleForProject(w http.ResponseWriter, r *http.Request, projectID, scheduleID string) (*store.Schedule, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return nil, false
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return nil, false
	}
	schedule, err := st.GetSchedule(r.Context(), scheduleID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			svc.writeScheduleNotFound(w, r)
			return nil, false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return nil, false
	}
	if schedule.ProjectID != projectID {
		svc.writeScheduleNotFound(w, r)
		return nil, false
	}
	return schedule, true
}

func ScheduleRowView(sc *store.Schedule) firepayload.ScheduledRowView {
	return firepayload.ScheduledRowView{Attribution: sc.InitiatorAttribution}
}

func scheduleEditRowView(sc *store.Schedule) firepayload.ScheduledRowView {
	return firepayload.ScheduledRowView{Attribution: sc.InitiatorAttribution, Edit: true}
}

// scheduleTargetScanPageSize is the batch size used when scanning a project's
// schedules to match payload targets for the targetAgentId list filter.
const scheduleTargetScanPageSize = 200

// ListSchedules handles GET /api/v1/projects/{projectId}/schedules
func (svc Service) ListSchedules(w http.ResponseWriter, r *http.Request, projectID string) {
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

	// An agent caller lists only the schedules it holds.
	agentID, ok := svc.AgentListFilter(r.Context())
	if !ok {
		apierr.WriteJSON(w, http.StatusOK, ListSchedulesResponse{
			Scope:      scope,
			Schedules:  []ScheduleResponse{},
			ServerTime: time.Now().UTC(),
		})
		return
	}
	filter := store.ScheduleFilter{
		ProjectID:        projectID,
		Status:           query.Get("status"),
		Name:             query.Get("name"),
		CreatedBy:        query.Get("createdBy"),
		InitiatorAgentID: agentID,
	}

	targetAgentID := query.Get("targetAgentId")
	if targetAgentID != "" {
		if query.Get("cursor") != "" {
			apierr.ValidationError(w, "cursor cannot be combined with targetAgentId", nil)
			return
		}
		svc.ListSchedulesByTargetAgent(w, r, projectID, scope, filter, targetAgentID)
		return
	}

	result, err := st.ListSchedules(r.Context(), filter, svc.d.ListOptionsFromQuery(query))
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	schedules, totalCount := VisibleScheduledRows(r.Context(), svc, projectID, result.Items, result.TotalCount, ScheduleRowView)
	apierr.WriteJSON(w, http.StatusOK, ListSchedulesResponse{
		Scope:      scope,
		Schedules:  ScheduleResponses(svc.d.NewExecRevealer(r.Context()), schedules),
		NextCursor: result.NextCursor,
		TotalCount: totalCount,
		ServerTime: time.Now().UTC(),
	})
}

// ListSchedulesByTargetAgent filters a project's schedules to those targeting
// targetAgentID (message by agentId or same-project slug, or exec by agentId),
// preserving the same read authorization and exec redaction as ListSchedules.
//
// This filter is unpaginated: because payload targets are stored inside JSON
// rather than an indexed column, it scans the project's schedules in batches
// of scheduleTargetScanPageSize, ignores limit, rejects cursor (handled by the
// caller with 400), and returns every matching schedule in one response with
// NextCursor omitted.
func (svc Service) ListSchedulesByTargetAgent(
	w http.ResponseWriter,
	r *http.Request,
	projectID, scope string,
	filter store.ScheduleFilter,
	targetAgentID string,
) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	ctx := r.Context()
	targetAgent := &store.Agent{ID: targetAgentID, ProjectID: projectID}
	if a, err := st.GetAgent(ctx, targetAgentID); err == nil && a != nil && a.ProjectID == projectID {
		targetAgent = a
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	opts := store.ListOptions{Limit: scheduleTargetScanPageSize, SkipTotalCount: true}
	matched := make([]store.Schedule, 0)
	for {
		page, err := st.ListSchedules(ctx, filter, opts)
		if err != nil {
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
		visible, _ := VisibleScheduledRows(ctx, svc, projectID, page.Items, 0, ScheduleRowView)
		for _, sched := range visible {
			if scheduleTargetsAgent(sched, targetAgent) {
				matched = append(matched, sched)
			}
		}
		if page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}

	apierr.WriteJSON(w, http.StatusOK, ListSchedulesResponse{
		Scope:      scope,
		Schedules:  ScheduleResponses(svc.d.NewExecRevealer(ctx), matched),
		TotalCount: len(matched),
		ServerTime: time.Now().UTC(),
	})
}

// GetSchedule handles GET /api/v1/projects/{projectId}/schedules/{id}
func (svc Service) GetSchedule(w http.ResponseWriter, r *http.Request, projectID, scheduleID string) {
	schedule, ok := svc.LoadScheduleForProject(w, r, projectID, scheduleID)
	if !ok {
		return
	}
	if !svc.d.AuthorizeScheduledEventRow(w, r, projectID, authzkernel.ActionRead, ScheduleRowView(schedule)) {
		return
	}

	apierr.WriteJSON(w, http.StatusOK, BuildScheduleResponse(svc.d.NewExecRevealer(r.Context()), *schedule))
}

// UpdateSchedule handles PATCH /api/v1/projects/{projectId}/schedules/{id}
func (svc Service) UpdateSchedule(w http.ResponseWriter, r *http.Request, projectID, scheduleID string) {
	schedule, ok := svc.LoadScheduleForProject(w, r, projectID, scheduleID)
	if !ok {
		return
	}
	st := svc.d.Store()
	if !svc.d.AuthorizeScheduledEventRow(w, r, projectID, authzkernel.ActionUpdate, scheduleEditRowView(schedule)) {
		return
	}
	originalStatus := schedule.Status
	originalCronExpr := schedule.CronExpr
	originalTimeZone := schedule.TimeZone
	originalEventType := schedule.EventType
	originalPayload := schedule.Payload

	var req UpdateScheduleRequest
	r.Body = http.MaxBytesReader(w, r.Body, firepayload.ScheduleRequestBodyLimit)
	if err := apierr.ReadJSON(r, &req); err != nil {
		apierr.BadRequest(w, "Invalid request body: "+err.Error())
		return
	}
	if len(bytes.TrimSpace(req.Actions)) > 0 && !bytes.Equal(bytes.TrimSpace(req.Actions), []byte("null")) {
		apierr.ValidationError(w, "actions is not supported for schedules", map[string]any{"field": "actions"})
		return
	}
	if req.EventType != "" && !svc.ScheduledEventTypeSupported(req.EventType) {
		apierr.ValidationError(w, fmt.Sprintf("unsupported event type: %s (supported: %s)", req.EventType, svc.SupportedScheduledEventTypes()), nil)
		return
	}
	// effectiveEventType is computed here, ahead of the payload
	// validation block below, so the replacement
	// payload is decoded against whichever event type will actually be
	// stored -- the request's own EventType when it changes it, otherwise
	// the schedule's existing one -- not always re-validated as "message".
	effectiveEventType := schedule.EventType
	if req.EventType != "" {
		effectiveEventType = req.EventType
	}
	hasExecFields := req.AgentID != "" || req.AgentName != "" || req.Command != nil || req.TimeoutSeconds != nil || req.CaptureOutput != nil || req.Wake != nil
	isExecRow := originalEventType == firepayload.ScheduledEventTypeExec || effectiveEventType == firepayload.ScheduledEventTypeExec
	if isExecRow && !svc.d.ExecSchedulesEnabled() {
		apierr.ValidationError(w, fmt.Sprintf("unsupported event type: %s (supported: %s)", firepayload.ScheduledEventTypeExec, svc.SupportedScheduledEventTypes()), nil)
		return
	}
	if req.EventType != "" && req.EventType != originalEventType && isExecRow {
		apierr.ValidationError(w, "eventType cannot be changed to or from exec", nil)
		return
	}
	if effectiveEventType != firepayload.ScheduledEventTypeExec && hasExecFields {
		apierr.ValidationError(w, "agentId, agentName, command, timeoutSeconds, captureOutput and wake apply to exec schedules only", nil)
		return
	}
	// Tombstone a caller-supplied
	// "raw" key in the advanced Payload JSON, for all supported event types
	// — not just "message". Checked whenever the caller supplies a
	// replacement Payload in this request: an update that leaves Payload
	// untouched must not retroactively fail on an existing stored value. A
	// malformed, non-object, or mistyped-for-effectiveEventType replacement
	// payload is rejected first, with a sanitized 400; see
	// validateAndRejectScheduledPayload for the required order.
	if req.Payload != "" {
		if !svc.d.ValidateAndRejectScheduledPayload(w, r, effectiveEventType, req.Payload) {
			return
		}
	} else if req.EventType != "" && req.EventType != schedule.EventType && !hasExecFields {
		// The caller is switching EventType
		// without supplying a new Payload, so the existing stored Payload
		// carries forward unchanged but will be reinterpreted as
		// effectiveEventType's shape at fire time. Validate the existing
		// Payload against the new type now, so an incompatible stored
		// payload (e.g. one with a field only valid for the old type) is
		// caught at authoring time instead of failing silently later.
		if !svc.d.ValidateAndRejectScheduledPayload(w, r, effectiveEventType, schedule.Payload) {
			return
		}
	}
	if schedule.EventType == "dispatch_agent" || req.EventType == "dispatch_agent" {
		if !svc.d.AuthorizeScheduledDispatchAgentAuthoring(w, r) {
			return
		}
		if !svc.d.AuthorizeAgentCreate(w, r, projectID) {
			return
		}
	}

	// fields tracks exactly which columns this request changes. UpdateSchedule
	// writes only these — never the rest of the struct — so a column this
	// request doesn't mention can never be reverted to whatever GetSchedule
	// happened to return above, even if that read has since gone stale.
	var fields store.ScheduleFieldMask
	if req.Name != "" {
		schedule.Name = req.Name
		fields.Name = true
	}
	// CronExpr/EventType/Payload are compared against the stored values, not
	// just checked for presence: a request that resends the current value
	// (e.g. a client round-tripping the full resource on every PATCH) is
	// metadata-only, the same as omitting the field. Only an actual change
	// writes the column, which keeps the field mask consistent with
	// changesFutureDispatch below.
	// The time zone works the same way: absent or equal to the stored
	// value (after normalizing "UTC" to "") is no change. A change to
	// either the expression or the zone recomputes NextRunAt from both.
	cronChanged := req.CronExpr != "" && req.CronExpr != originalCronExpr
	zoneChanged := false
	newTimeZone := originalTimeZone
	if req.TimeZone != nil {
		tz, err := schedcron.NormalizeScheduleTimeZone(*req.TimeZone)
		if err != nil {
			writeScheduleTimingError(w, err)
			return
		}
		newTimeZone = tz
		zoneChanged = tz != originalTimeZone
	}
	if cronChanged || zoneChanged {
		newCronExpr := originalCronExpr
		if cronChanged {
			newCronExpr = req.CronExpr
		}
		nextRunAt, err := schedcron.ScheduleNextRun(newCronExpr, newTimeZone, time.Now().UTC())
		if err != nil {
			writeScheduleTimingError(w, err)
			return
		}
		if cronChanged {
			schedule.CronExpr = newCronExpr
			fields.CronExpr = true
		}
		if zoneChanged {
			schedule.TimeZone = newTimeZone
			fields.TimeZone = true
		}
		schedule.NextRunAt = &nextRunAt
		fields.NextRunAt = true
	}
	if req.EventType != "" && req.EventType != originalEventType {
		schedule.EventType = req.EventType
		fields.EventType = true
	}
	if req.Payload != "" && req.Payload != originalPayload {
		schedule.Payload = req.Payload
		fields.Payload = true
	}
	if req.Status != "" {
		// A status written by a user carries no system reason: the write
		// clears any stored status_reason.
		schedule.Status = req.Status
		schedule.StatusReason = store.ScheduleStatusReasonNone
		fields.Status = true
	}

	// An enable transition (any prior status, e.g. paused, back to active)
	// re-arms future dispatch the same way ResumeSchedule does. If this
	// request didn't already recompute NextRunAt via a real CronExpr or
	// TimeZone change, it must be recomputed here from the stored cron
	// expression and time zone: otherwise a schedule that went stale while
	// paused (or was paused with a next_run_at already in the past) would
	// reactivate carrying that stale time, and the scheduler would treat it
	// as immediately due.
	enabling := req.Status == store.ScheduleStatusActive && originalStatus != store.ScheduleStatusActive
	if enabling && !fields.NextRunAt {
		// A stored expression that no longer parses (for example one with a
		// zone prefix, which is no longer supported) cannot be enabled; the
		// user must edit it first.
		nextRunAt, err := schedcron.ScheduleNextRun(schedule.CronExpr, schedule.TimeZone, time.Now().UTC())
		if err != nil {
			writeScheduleTimingError(w, err)
			return
		}
		schedule.NextRunAt = &nextRunAt
		fields.NextRunAt = true
	}

	// Ruling Q2: a fully reauthorized mutation that changes future dispatch
	// (payload/target/type/timing including the time zone, or an enable
	// transition) replaces the attribution and bumps authorization_revision
	// atomically in the same write. A metadata-only edit (name, an
	// unchanged cron/type/payload resent as-is, or a status change other
	// than an enable, e.g. pause) does not re-attribute, and attribution is
	// passed to the store only when it changed. Deriving this from the field
	// mask itself (rather than from req's presence checks) is what keeps the
	// two in sync: a dispatch field only re-attributes when the field mask
	// also writes it.
	changesFutureDispatch := fields.CronExpr || fields.TimeZone || fields.EventType || fields.Payload || enabling

	// C1 containment / ptone/scion#8588: validate message target resolution and
	// authorization only for dispatch-changing updates (the revision-bump list:
	// cron, time zone, event type, payload, or re-enabling). Metadata-only
	// edits (such as name-only PATCH or pausing) stay accepted regardless of
	// target state.
	if effectiveEventType == "message" && changesFutureDispatch {
		if !svc.d.AuthorizeScheduledMessageAuthoring(w, r, projectID, schedule.Payload, "", "") {
			return
		}
	}

	// Any exec PATCH that supplies payload/exec fields or changes future
	// dispatch runs full exec authoring (live agent.attach, managed runtime,
	// rate limit, and active quota) before comparing encoded payload to
	// originalPayload, so callers without attach get no argv-guessing oracle.
	var execPayload *firepayload.ScheduledExecPayload
	if isExecRow && (req.Payload != "" || hasExecFields || changesFutureDispatch) {
		var encoded string
		var ok bool
		execPayload, encoded, ok = svc.PrepareExecScheduleUpdate(w, r, projectID, schedule, originalEventType, originalPayload, &req, hasExecFields)
		if !ok {
			return
		}
		if encoded != originalPayload {
			schedule.Payload = encoded
			fields.Payload = true
		} else {
			schedule.Payload = originalPayload
			fields.Payload = false
		}
		changesFutureDispatch = fields.CronExpr || fields.TimeZone || fields.EventType || fields.Payload || enabling
	}

	// The write is conditioned on the revision this handler just read,
	// regardless of whether this particular call replaces attribution: a
	// stale read must never be able to apply any field once a newer,
	// revision-bumping write has landed first. prevRevisionKnown is derived
	// from the same field the store predicates on (AuthorizationRevision),
	// not from AttributionVersion — a schedule can carry a revision while its
	// attribution_version is still NULL (e.g. a historical row), and that
	// combination must remain writable, not permanently conflict.
	prevRevision := schedule.AuthorizationRevision
	prevRevisionKnown := schedule.AuthorizationRevision != 0

	var attribution *store.InitiatorAttribution
	if changesFutureDispatch {
		// The store writes this ceiling in the same conditional update as
		// the attribution and the revision bump.
		ceiling, ok := svc.d.RevisionAuthorityCeiling(w, r, projectID, authzkernel.ActionUpdate)
		if !ok {
			return
		}
		schedule.AuthorityCeiling = ceiling
		newAttr := svc.d.ReattributeInitiator(r.Context(), schedule.InitiatorAttribution)
		schedule.InitiatorAttribution = newAttr
		attribution = &newAttr
	}

	// A schedule that is (re)armed with a new or re-enabled cron expression
	// must respect the hub's minimum interval.
	if (fields.CronExpr || enabling) && schedule.Status == store.ScheduleStatusActive &&
		!svc.CheckScheduleFrequency(w, schedule.CronExpr) {
		return
	}

	var updateErr error
	maxActive := svc.d.Config().ScheduleMaxActivePerProject
	if effectiveEventType == firepayload.ScheduledEventTypeExec && schedule.Status == store.ScheduleStatusActive && execPayload != nil {
		targetID := execPayload.AgentID
		scheduleID := schedule.ID
		updateErr = st.UpdateScheduleChecked(r.Context(), schedule, fields, prevRevision, prevRevisionKnown, attribution,
			svc.d.ScheduledExecMaxPerProject()+1, func(snap store.ScheduledExecQuotaSnapshot) error {
				if err := svc.d.CheckScheduledExecQuota(snap, targetID, scheduleID); err != nil {
					return err
				}
				if !enabling {
					return nil
				}
				return schedcron.ScheduleQuotaCheck(snap, maxActive)
			})
	} else if enabling {
		// Re-enabling counts against the per-project recurring cap.
		updateErr = st.UpdateScheduleChecked(r.Context(), schedule, fields, prevRevision, prevRevisionKnown, attribution,
			1, func(snap store.ScheduledExecQuotaSnapshot) error {
				return schedcron.ScheduleQuotaCheck(snap, maxActive)
			})
	} else {
		updateErr = st.UpdateSchedule(r.Context(), schedule, fields, prevRevision, prevRevisionKnown, attribution)
	}
	if updateErr != nil {
		if svc.writeScheduleQuotaError(w, updateErr) {
			return
		}
		if errors.Is(updateErr, store.ErrRevisionConflict) {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeRevisionConflict,
				"schedule was concurrently modified; refresh and retry", nil)
			return
		}
		if errors.Is(updateErr, store.ErrAlreadyExists) {
			svc.writeScheduleNameConflict(w, r, schedule.Name)
			return
		}
		apierr.WriteErrorFromErr(w, updateErr, "")
		return
	}

	if schedule.EventType == firepayload.ScheduledEventTypeExec {
		svc.d.AuditScheduleExecMutation(r.Context(), firepayload.ScheduledExecAuditUpdate, *schedule)
	} else if originalEventType == firepayload.ScheduledEventTypeExec {
		prev := *schedule
		prev.Payload = originalPayload
		svc.d.AuditScheduleExecMutation(r.Context(), firepayload.ScheduledExecAuditUpdate, prev)
	}

	apierr.WriteJSON(w, http.StatusOK, BuildScheduleResponse(svc.d.NewExecRevealer(r.Context()), *schedule))
}

// DeleteSchedule handles DELETE /api/v1/projects/{projectId}/schedules/{id}.
// creatorRevision is non-nil when the creator path allowed it (see
// creatorStopCurrent).
func (svc Service) DeleteSchedule(w http.ResponseWriter, r *http.Request, projectID, scheduleID string, creatorRevision *int) {
	schedule, ok := svc.LoadScheduleForProject(w, r, projectID, scheduleID)
	if !ok {
		return
	}
	st := svc.d.Store()
	if !svc.d.AuthorizeScheduledEventRow(w, r, projectID, authzkernel.ActionDelete, ScheduleRowView(schedule)) {
		return
	}
	if !creatorStopCurrent(w, schedule, creatorRevision) {
		return
	}

	// No future dispatch is created by a delete, so there is no
	// re-attribution — just a record of who deleted it, written in the same
	// transaction as the delete.
	audit := svc.d.NewSchedulingAudit(r.Context(), firepayload.MutationTypeScheduleDelete, "schedule", scheduleID)
	if err := st.WithTx(r.Context(), func(tx store.Store) error {
		if creatorRevision != nil {
			if err := creatorStopGuard(r.Context(), tx, schedule, *creatorRevision); err != nil {
				return err
			}
		}
		if err := tx.DeleteSchedule(r.Context(), scheduleID); err != nil {
			return err
		}
		return tx.CreateMutationAudit(r.Context(), audit)
	}); err != nil {
		if creatorRevision != nil && errors.Is(err, store.ErrRevisionConflict) {
			writeCreatorStopConflict(w)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	if schedule.EventType == firepayload.ScheduledEventTypeExec {
		svc.d.AuditScheduleExecMutation(r.Context(), firepayload.ScheduledExecAuditDelete, *schedule)
	}
	w.WriteHeader(http.StatusNoContent)
}

// PauseSchedule handles POST /api/v1/projects/{projectId}/schedules/{id}/pause.
// creatorRevision is non-nil when the creator path allowed it (see
// creatorStopCurrent).
func (svc Service) PauseSchedule(w http.ResponseWriter, r *http.Request, projectID, scheduleID string, creatorRevision *int) {
	schedule, ok := svc.LoadScheduleForProject(w, r, projectID, scheduleID)
	if !ok {
		return
	}
	st := svc.d.Store()
	if !svc.d.AuthorizeScheduledEventRow(w, r, projectID, authzkernel.ActionUpdate, ScheduleRowView(schedule)) {
		return
	}
	if !creatorStopCurrent(w, schedule, creatorRevision) {
		return
	}
	if schedule.Status != store.ScheduleStatusActive {
		apierr.ValidationError(w, "only active schedules can be paused", nil)
		return
	}

	// No future dispatch is created by a pause, so there is no
	// re-attribution — just a record of who paused it, written in the same
	// transaction as the status change.
	audit := svc.d.NewSchedulingAudit(r.Context(), firepayload.MutationTypeSchedulePause, "schedule", scheduleID)
	if err := st.WithTx(r.Context(), func(tx store.Store) error {
		if creatorRevision != nil {
			// The creator path checked this revision: pause only while it
			// is still current, so a re-authorization since then wins.
			paused := *schedule
			paused.Status, paused.StatusReason = store.ScheduleStatusPaused, store.ScheduleStatusReasonNone
			if err := tx.UpdateSchedule(r.Context(), &paused, store.ScheduleFieldMask{Status: true}, *creatorRevision, true, nil); err != nil {
				return err
			}
		} else if err := tx.UpdateScheduleStatus(r.Context(), scheduleID, store.ScheduleStatusPaused, store.ScheduleStatusReasonNone); err != nil {
			return err
		}
		return tx.CreateMutationAudit(r.Context(), audit)
	}); err != nil {
		if creatorRevision != nil && errors.Is(err, store.ErrRevisionConflict) {
			writeCreatorStopConflict(w)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	schedule.Status, schedule.StatusReason = store.ScheduleStatusPaused, store.ScheduleStatusReasonNone
	if schedule.EventType == firepayload.ScheduledEventTypeExec {
		svc.d.AuditScheduleExecMutation(r.Context(), firepayload.ScheduledExecAuditPause, *schedule)
	}
	apierr.WriteJSON(w, http.StatusOK, BuildScheduleResponse(svc.d.NewExecRevealer(r.Context()), *schedule))
}

// ResumeSchedule handles POST /api/v1/projects/{projectId}/schedules/{id}/resume
func (svc Service) ResumeSchedule(w http.ResponseWriter, r *http.Request, projectID, scheduleID string) {
	schedule, ok := svc.LoadScheduleForProject(w, r, projectID, scheduleID)
	if !ok {
		return
	}
	st := svc.d.Store()
	if !svc.d.AuthorizeScheduledEventRow(w, r, projectID, authzkernel.ActionUpdate, ScheduleRowView(schedule)) {
		return
	}
	// Resuming re-arms future dispatch and records the resumer as the
	// revision's authority, so the resumer is re-authorized as the author
	// of the stored schedule, for every event type, before any write. On a
	// denial the attribution, ceiling and revision are left unchanged.
	var execPayload *firepayload.ScheduledExecPayload
	switch schedule.EventType {
	case "dispatch_agent":
		if !svc.d.AuthorizeScheduledDispatchAgentAuthoring(w, r) {
			return
		}
		if !svc.d.AuthorizeAgentCreate(w, r, projectID) {
			return
		}
	case "message":
		if !svc.d.AuthorizeScheduledMessageAuthoring(w, r, projectID, schedule.Payload, "", "") {
			return
		}
	case firepayload.ScheduledEventTypeExec:
		if !svc.d.ExecSchedulesEnabled() {
			apierr.ValidationError(w, fmt.Sprintf("unsupported event type: %s (supported: %s)", schedule.EventType, svc.SupportedScheduledEventTypes()), nil)
			return
		}
		var err error
		execPayload, err = firepayload.DecodeScheduledExecPayload(schedule.Payload)
		if err != nil {
			apierr.BadRequest(w, err.Error())
			return
		}
		if execPayload.AgentID != "" {
			execPayload.AgentName = ""
		}
		if _, ok := svc.d.AuthorizeScheduledExecAuthoringOpts(w, r, projectID, execPayload, schedule.ID, true); !ok {
			return
		}
	default:
		apierr.ValidationError(w, fmt.Sprintf("unsupported event type: %s (supported: %s)", schedule.EventType, svc.SupportedScheduledEventTypes()), nil)
		return
	}
	if schedule.Status != store.ScheduleStatusPaused {
		apierr.ValidationError(w, "only paused schedules can be resumed", nil)
		return
	}

	// Recompute next run time
	// A stored expression that no longer parses (for example one with a
	// zone prefix, which is no longer supported) cannot be resumed; the user
	// must edit it first.
	nextRunAt, err := schedcron.ScheduleNextRun(schedule.CronExpr, schedule.TimeZone, time.Now().UTC())
	if err != nil {
		writeScheduleTimingError(w, err)
		return
	}
	// A schedule created before the hub's minimum interval (or under a
	// lower one) must be edited before it can be resumed.
	if !svc.CheckScheduleFrequency(w, schedule.CronExpr) {
		return
	}

	ceiling, ok := svc.d.RevisionAuthorityCeiling(w, r, projectID, authzkernel.ActionUpdate)
	if !ok {
		return
	}

	// Status, next_run_at, the re-attribution and its ceiling are one write,
	// not two — a failure here must be reported as an error, never as a 200
	// naming an attribution that was never persisted. prevRevisionKnown
	// comes from AuthorizationRevision, the same field the store predicates
	// on, not from AttributionVersion: a schedule can carry a revision while
	// its attribution_version is still NULL, and that combination must
	// remain resumable.
	prevRevision := schedule.AuthorizationRevision
	prevRevisionKnown := schedule.AuthorizationRevision != 0
	schedule.Status = store.ScheduleStatusActive
	// Resuming clears any system pause reason (for example
	// creator_deleted) in the same write that re-records the authority.
	schedule.StatusReason = store.ScheduleStatusReasonNone
	schedule.NextRunAt = &nextRunAt
	newAttr := svc.d.ReattributeInitiator(r.Context(), schedule.InitiatorAttribution)
	schedule.InitiatorAttribution = newAttr
	schedule.AuthorityCeiling = ceiling

	fields := store.ScheduleFieldMask{Status: true, NextRunAt: true}
	maxActive := svc.d.Config().ScheduleMaxActivePerProject
	var resumeErr error
	if execPayload != nil {
		if encoded, encErr := execPayload.Encode(); encErr == nil && encoded != schedule.Payload {
			schedule.Payload = encoded
			fields.Payload = true
		}
		targetID := execPayload.AgentID
		resumeErr = st.UpdateScheduleChecked(r.Context(), schedule, fields, prevRevision, prevRevisionKnown, &newAttr,
			svc.d.ScheduledExecMaxPerProject()+1, func(snap store.ScheduledExecQuotaSnapshot) error {
				if err := svc.d.CheckScheduledExecQuota(snap, targetID, scheduleID); err != nil {
					return err
				}
				return schedcron.ScheduleQuotaCheck(snap, maxActive)
			})
	} else {
		resumeErr = st.UpdateScheduleChecked(r.Context(), schedule, fields, prevRevision, prevRevisionKnown, &newAttr,
			1, func(snap store.ScheduledExecQuotaSnapshot) error {
				return schedcron.ScheduleQuotaCheck(snap, maxActive)
			})
	}
	if resumeErr != nil {
		if svc.writeScheduleQuotaError(w, resumeErr) {
			return
		}
		if errors.Is(resumeErr, store.ErrRevisionConflict) {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeRevisionConflict,
				"schedule was concurrently modified; refresh and retry", nil)
			return
		}
		apierr.WriteErrorFromErr(w, resumeErr, "")
		return
	}

	if execPayload != nil {
		svc.d.AuditScheduleExecAuthoring(r.Context(), firepayload.ScheduledExecAuditResume, *schedule, execPayload)
	}
	apierr.WriteJSON(w, http.StatusOK, BuildScheduleResponse(svc.d.NewExecRevealer(r.Context()), *schedule))
}

// RunScheduleNow handles POST /api/v1/projects/{projectId}/schedules/{id}/run.
// It fires the recurring schedule once immediately under the caller's live
// authority, records the materialized event with Manual=true, and leaves the
// schedule's cron timing (NextRunAt), status, and stored attribution untouched.
func (svc Service) RunScheduleNow(w http.ResponseWriter, r *http.Request, projectID, scheduleID string) {
	schedule, ok := svc.LoadScheduleForProject(w, r, projectID, scheduleID)
	if !ok {
		return
	}
	if !svc.d.AuthorizeScheduledEventRow(w, r, projectID, authzkernel.ActionUpdate, ScheduleRowView(schedule)) {
		return
	}

	// Re-authorize the caller live for the schedule's event type (same rules as
	// ResumeSchedule, minus active-schedule quota since a manual run does not
	// add an active schedule). This prevents a caller with scheduled_event.update
	// from triggering an exec/message/dispatch_agent run under another author's
	// broader authority.
	var execPayload *firepayload.ScheduledExecPayload
	switch schedule.EventType {
	case "dispatch_agent":
		if !svc.d.AuthorizeScheduledDispatchAgentAuthoring(w, r) {
			return
		}
		if !svc.d.AuthorizeAgentCreate(w, r, projectID) {
			return
		}
	case "message":
		if !svc.d.AuthorizeScheduledMessageAuthoring(w, r, projectID, schedule.Payload, "", "") {
			return
		}
	case firepayload.ScheduledEventTypeExec:
		if !svc.d.ExecSchedulesEnabled() {
			apierr.ValidationError(w, fmt.Sprintf("unsupported event type: %s (supported: %s)", schedule.EventType, svc.SupportedScheduledEventTypes()), nil)
			return
		}
		var err error
		execPayload, err = firepayload.DecodeScheduledExecPayload(schedule.Payload)
		if err != nil {
			apierr.BadRequest(w, err.Error())
			return
		}
		if execPayload.AgentID != "" {
			execPayload.AgentName = ""
		}
		if _, ok := svc.d.AuthorizeScheduledExecAuthoringOpts(w, r, projectID, execPayload, schedule.ID, false); !ok {
			return
		}
	default:
		apierr.ValidationError(w, fmt.Sprintf("unsupported event type: %s (supported: %s)", schedule.EventType, svc.SupportedScheduledEventTypes()), nil)
		return
	}

	ceiling, ok := svc.d.RevisionAuthorityCeiling(w, r, projectID, authzkernel.ActionUpdate)
	if !ok {
		return
	}

	now := time.Now().UTC()
	createdBy := ""
	if identity := svc.identityFromContext(r.Context()); identity != nil {
		createdBy = identity.ID()
	}

	evt := store.ScheduledEvent{
		ID:                   api.NewUUID(),
		ProjectID:            schedule.ProjectID,
		EventType:            schedule.EventType,
		FireAt:               now,
		Payload:              schedule.Payload,
		Status:               store.ScheduledEventPending,
		CreatedBy:            createdBy,
		ScheduleID:           schedule.ID,
		Manual:               true,
		InitiatorAttribution: svc.d.NewInitiatorAttribution(r.Context()),
		AuthorityCeiling:     ceiling,
	}

	detachedFire := svc.d.ScheduleFireDetaches(*schedule, evt)
	if detachedFire {
		if schedule.EventType == firepayload.ScheduledEventTypeExec && !firepayload.ScheduledExecPayloadWakes(schedule.Payload) {
			evt.Status = store.ScheduledEventFired
			firedAt := now
			evt.FiredAt = &firedAt
		} else {
			evt.Status = store.ScheduledEventFiring
			firedAt := now
			evt.FiredAt = &firedAt
		}
	}

	outcome := svc.d.RunScheduleNow(r.Context(), *schedule, evt, detachedFire)
	switch outcome.Status {
	case RunNowStatusConflict:
		apierr.Conflict(w, "a manual run is already in progress for this schedule")
	case RunNowStatusStoreError:
		apierr.WriteErrorFromErr(w, outcome.Err, "")
	case RunNowStatusAccepted:
		apierr.WriteJSON(w, http.StatusAccepted, svc.ScheduledEventResponse(r.Context(), svc.d.NewExecRevealer(r.Context()), outcome.Event))
	case RunNowStatusCompleted:
		fireCtx := context.WithoutCancel(r.Context())
		apierr.WriteJSON(w, http.StatusOK, svc.ScheduledEventResponse(fireCtx, svc.d.NewExecRevealer(fireCtx), outcome.Event))
	default:
		msg := outcome.Message
		if msg == "" {
			msg = "Scheduler service unavailable"
		}
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, msg, nil)
	}
}

// GetScheduleHistory handles GET /api/v1/projects/{projectId}/schedules/{id}/history
func (svc Service) GetScheduleHistory(w http.ResponseWriter, r *http.Request, projectID, scheduleID string) {
	schedule, ok := svc.LoadScheduleForProject(w, r, projectID, scheduleID)
	if !ok {
		return
	}
	if !svc.d.AuthorizeScheduledEventRow(w, r, projectID, authzkernel.ActionRead, ScheduleRowView(schedule)) {
		return
	}

	query := r.URL.Query()

	// List events generated by this schedule
	result, err := svc.d.Store().ListScheduledEvents(r.Context(), store.ScheduledEventFilter{
		ProjectID:  projectID,
		ScheduleID: scheduleID,
	}, svc.d.ListOptionsFromQuery(query))
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	apierr.WriteJSON(w, http.StatusOK, ListScheduledEventsResponse{
		Events:     svc.ScheduledEventResponses(r.Context(), svc.d.NewExecRevealer(r.Context()), result.Items),
		NextCursor: result.NextCursor,
		TotalCount: result.TotalCount,
		ServerTime: time.Now().UTC(),
	})
}
