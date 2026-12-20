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
	"errors"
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

// ScheduledEventTypeSupported reports whether one-shot scheduled events and
// recurring schedules of eventType may be authored. exec is supported only
// while exec schedules are enabled (hub.exec_schedules and hub.conduit, D8);
// otherwise it is answered exactly like any unknown type.
func (svc Service) ScheduledEventTypeSupported(eventType string) bool {
	switch eventType {
	case "message", "dispatch_agent":
		return true
	case firepayload.ScheduledEventTypeExec:
		if svc.d == nil {
			return false
		}
		return svc.d.ExecSchedulesEnabled()
	}
	return false
}

// SupportedScheduledEventTypes names the supported event types for the
// unsupported-type message.
func (svc Service) SupportedScheduledEventTypes() string {
	if svc.d != nil && svc.d.ExecSchedulesEnabled() {
		return "message, dispatch_agent, exec"
	}
	return "message, dispatch_agent"
}

// CreateScheduledExecEvent creates a one-shot exec event (ptone/scion#7883).
// The router has already run the authoring credential gate and the
// scheduled_event.create check; this adds the exec payload validation and
// the exec authoring decision (authorizeScheduledExecAuthoring), records the
// revision's ceiling, and audits the create. Nothing is stored on a refusal.
func (svc Service) CreateScheduledExecEvent(w http.ResponseWriter, r *http.Request, projectID string, req *CreateScheduledEventRequest) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	if req.Message != "" || req.Interrupt || req.Plain || req.Template != "" || req.Task != "" || req.Branch != "" {
		apierr.ValidationError(w, "exec events take agentId or agentName, command, timeoutSeconds, captureOutput and wake only", nil)
		return
	}

	var p *firepayload.ScheduledExecPayload
	if req.Payload != "" {
		if len(req.Command) > 0 || req.TimeoutSeconds != 0 || req.CaptureOutput != "" || req.Wake || req.AgentID != "" || req.AgentName != "" {
			apierr.ValidationError(w, "give either payload or the exec convenience fields, not both", nil)
			return
		}
		if !svc.d.ValidateAndRejectScheduledPayload(w, r, req.EventType, req.Payload) {
			return
		}
		var err error
		if p, err = firepayload.DecodeScheduledExecPayload(req.Payload); err != nil {
			apierr.BadRequest(w, err.Error())
			return
		}
		if len(p.ContextAttributes) > 0 {
			apierr.ValidationError(w, "contextAttributes is not supported for schedules", nil)
			return
		}
	} else {
		p = &firepayload.ScheduledExecPayload{
			AgentID:        req.AgentID,
			AgentName:      req.AgentName,
			Command:        req.Command,
			TimeoutSeconds: req.TimeoutSeconds,
			CaptureOutput:  req.CaptureOutput,
			Wake:           req.Wake,
		}
		if err := p.Validate(); err != nil {
			apierr.ValidationError(w, err.Error(), nil)
			return
		}
	}

	fireAt, ok := parseScheduledFireTime(w, req)
	if !ok {
		return
	}

	if _, ok := svc.d.AuthorizeScheduledExecAuthoring(w, r, projectID, p); !ok {
		return
	}

	payload, err := p.Encode()
	if err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return
	}

	ceiling, ok := svc.d.RevisionAuthorityCeiling(w, r, projectID, authzkernel.ActionCreate)
	if !ok {
		return
	}

	createdBy := ""
	if identity := svc.identityFromContext(r.Context()); identity != nil {
		createdBy = identity.ID()
	}
	evt := store.ScheduledEvent{
		ID:                   api.NewUUID(),
		ProjectID:            projectID,
		Name:                 strings.TrimSpace(req.Name),
		EventType:            firepayload.ScheduledEventTypeExec,
		FireAt:               fireAt,
		Payload:              payload,
		Status:               store.ScheduledEventPending,
		CreatedBy:            createdBy,
		InitiatorAttribution: svc.d.NewInitiatorAttribution(r.Context()),
		AuthorityCeiling:     ceiling,
	}
	eng := svc.d.Engine()
	if eng == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	// The quota is checked again atomically with the insert, under the
	// per-project lock (R4): concurrent authors on any replica cannot
	// exceed it.
	targetID := p.AgentID
	if err := eng.ScheduleEventVia(r.Context(), evt, func(ctx context.Context, e *store.ScheduledEvent) error {
		return st.CreateScheduledEventChecked(ctx, e, svc.d.ScheduledExecMaxPerProject()+1, func(snap store.ScheduledExecQuotaSnapshot) error {
			return svc.d.CheckScheduledExecQuota(snap, targetID, "")
		})
	}); err != nil {
		if svc.d.IsScheduledExecQuotaError(err) {
			apierr.WriteError(w, http.StatusTooManyRequests, apierr.ErrCodeQuotaExceeded, err.Error(), nil)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	svc.d.AuditScheduledEventExecAuthoring(r.Context(), "create", projectID, evt.ID, p, "")
	svc.WriteCreatedScheduledEvent(w, r, evt)
}

// AuditScheduledExecCancel records the cancel of a one-shot exec event by
// the request in ctx. A payload that no longer decodes is audited without
// its command fields.
func (svc Service) AuditScheduledExecCancel(ctx context.Context, evt store.ScheduledEvent) {
	if svc.d == nil {
		return
	}
	p, err := firepayload.DecodeScheduledExecPayload(evt.Payload)
	if err != nil {
		svc.d.AuditScheduledEventExecAuthoring(ctx, "delete", evt.ProjectID, evt.ID, nil, firepayload.ExecPayloadTarget(evt.Payload))
		return
	}
	svc.d.AuditScheduledEventExecAuthoring(ctx, "delete", evt.ProjectID, evt.ID, p, "")
}

// CreateExecSchedule creates a recurring exec schedule (ptone/scion#7884).
// The router has already enforced the authoring credential gate and
// scheduled_event.create; this validates the exec payload and cron timing,
// authorizes live agent.attach on the target, checks active exec quotas
// atomically under the per-project quota lock, and emits schedule.exec.create.
func (svc Service) CreateExecSchedule(w http.ResponseWriter, r *http.Request, projectID string, req *CreateScheduleRequest) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return
	}
	if req.Message != "" || req.Interrupt || req.Template != "" || req.Task != "" || req.Branch != "" {
		apierr.ValidationError(w, "exec schedules take agentId or agentName, command, timeoutSeconds, captureOutput and wake only", nil)
		return
	}

	var p *firepayload.ScheduledExecPayload
	if req.Payload != "" {
		if req.Command != nil || req.TimeoutSeconds != 0 || req.CaptureOutput != "" || req.Wake || req.AgentID != "" || req.AgentName != "" {
			apierr.ValidationError(w, "give either payload or the exec convenience fields, not both", nil)
			return
		}
		if !svc.d.ValidateAndRejectScheduledPayload(w, r, req.EventType, req.Payload) {
			return
		}
		var err error
		if p, err = firepayload.DecodeScheduledExecPayload(req.Payload); err != nil {
			apierr.BadRequest(w, err.Error())
			return
		}
		if len(p.ContextAttributes) > 0 {
			apierr.ValidationError(w, "contextAttributes is not supported for schedules", nil)
			return
		}
	} else {
		p = &firepayload.ScheduledExecPayload{
			AgentID:        req.AgentID,
			AgentName:      req.AgentName,
			Command:        req.Command,
			TimeoutSeconds: req.TimeoutSeconds,
			CaptureOutput:  req.CaptureOutput,
			Wake:           req.Wake,
		}
		if err := p.Validate(); err != nil {
			apierr.ValidationError(w, err.Error(), nil)
			return
		}
	}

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
	nextRunAt, err := schedcron.ScheduleNextRun(req.CronExpr, timeZone, time.Now().UTC())
	if err != nil {
		writeScheduleTimingError(w, err)
		return
	}

	if _, ok := svc.d.AuthorizeScheduledExecAuthoringOpts(w, r, projectID, p, "", true); !ok {
		return
	}
	payload, err := p.Encode()
	if err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return
	}
	ceiling, ok := svc.d.RevisionAuthorityCeiling(w, r, projectID, authzkernel.ActionCreate)
	if !ok {
		return
	}

	createdBy := ""
	if identity := svc.identityFromContext(r.Context()); identity != nil {
		createdBy = identity.ID()
	}
	schedule := store.Schedule{
		ID:                   api.NewUUID(),
		ProjectID:            projectID,
		Name:                 req.Name,
		CronExpr:             req.CronExpr,
		TimeZone:             timeZone,
		EventType:            firepayload.ScheduledEventTypeExec,
		Payload:              payload,
		Status:               store.ScheduleStatusActive,
		NextRunAt:            &nextRunAt,
		CreatedBy:            createdBy,
		InitiatorAttribution: svc.d.NewInitiatorAttribution(r.Context()),
		AuthorityCeiling:     ceiling,
	}
	if err := svc.d.StampSchedule(r.Context(), &schedule); err != nil {
		if !svc.d.WriteFixtureRootError(w, err) {
			apierr.WriteErrorFromErr(w, err, "")
		}
		return
	}

	targetID := p.AgentID
	maxActive := svc.d.Config().ScheduleMaxActivePerProject
	if err := st.CreateScheduleChecked(r.Context(), &schedule, svc.d.ScheduledExecMaxPerProject()+1, func(snap store.ScheduledExecQuotaSnapshot) error {
		if err := svc.d.CheckScheduledExecQuota(snap, targetID, ""); err != nil {
			return err
		}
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

	out := schedule
	if created, err := st.GetSchedule(r.Context(), schedule.ID); err == nil {
		out = *created
	}
	svc.d.AuditScheduleExecAuthoring(r.Context(), firepayload.ScheduledExecAuditCreate, out, p)
	apierr.WriteJSON(w, http.StatusCreated, BuildScheduleResponse(svc.d.NewExecRevealer(r.Context()), out))
}

// PrepareExecScheduleUpdate validates and authorizes an exec schedule PATCH
// that supplies exec fields/payload or changes future dispatch, returning the
// resolved payload and its canonical JSON encoding.
func (svc Service) PrepareExecScheduleUpdate(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	schedule *store.Schedule,
	originalEventType, originalPayload string,
	req *UpdateScheduleRequest,
	hasExecFields bool,
) (*firepayload.ScheduledExecPayload, string, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return nil, "", false
	}
	prevLive, ok := svc.d.AuthorizeStoredExecTargetForUpdate(w, r, projectID, firepayload.ExecPayloadTarget(originalPayload))
	if !ok {
		return nil, "", false
	}
	if !prevLive && req.Payload == "" && req.Command == nil && (req.AgentID != "" || req.AgentName != "") {
		apierr.ValidationError(w, "retargeting an exec schedule whose previous target was deleted requires command or payload", nil)
		return nil, "", false
	}

	var p *firepayload.ScheduledExecPayload
	switch {
	case req.Payload != "":
		if hasExecFields {
			apierr.ValidationError(w, "give either payload or the exec convenience fields, not both", nil)
			return nil, "", false
		}
		decoded, err := firepayload.DecodeScheduledExecPayload(req.Payload)
		if err != nil {
			apierr.BadRequest(w, err.Error())
			return nil, "", false
		}
		if len(decoded.ContextAttributes) > 0 {
			apierr.ValidationError(w, "contextAttributes is not supported for schedules", nil)
			return nil, "", false
		}
		p = decoded
	case hasExecFields:
		var base firepayload.ScheduledExecPayload
		if prevLive && originalEventType == firepayload.ScheduledEventTypeExec && originalPayload != "" {
			if prev, err := firepayload.DecodeScheduledExecPayload(originalPayload); err == nil {
				base = *prev
				if base.AgentID != "" {
					base.AgentName = ""
				}
			}
		}
		if req.AgentID != "" || req.AgentName != "" {
			base.AgentID = req.AgentID
			base.AgentName = req.AgentName
		}
		if req.Command != nil {
			base.Command = req.Command
		}
		if req.TimeoutSeconds != nil {
			base.TimeoutSeconds = *req.TimeoutSeconds
		}
		if req.CaptureOutput != nil {
			base.CaptureOutput = *req.CaptureOutput
		}
		if req.Wake != nil {
			base.Wake = *req.Wake
		}
		if err := base.Validate(); err != nil {
			apierr.ValidationError(w, err.Error(), nil)
			return nil, "", false
		}
		p = &base
	default:
		decoded, err := firepayload.DecodeScheduledExecPayload(originalPayload)
		if err != nil {
			apierr.BadRequest(w, err.Error())
			return nil, "", false
		}
		if decoded.AgentID != "" {
			decoded.AgentName = ""
		}
		p = decoded
	}

	checkQuota := schedule.Status == store.ScheduleStatusActive
	if _, ok := svc.d.AuthorizeScheduledExecAuthoringOpts(w, r, projectID, p, schedule.ID, checkQuota); !ok {
		return nil, "", false
	}
	encoded, err := p.Encode()
	if err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return nil, "", false
	}
	return p, encoded, true
}
