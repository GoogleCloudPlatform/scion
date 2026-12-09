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
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// The response serializer of schedules and scheduled events
// (ptone/scion#7883, design "Read API and redaction", D3, SEC-P1, SEC-P5).
// Every handler that writes a schedule or scheduled-event body (the
// /schedules and /scheduled-events routes and /admin/scheduler) builds it
// here. For an exec row the payload is redacted by default and revealed
// only to a caller whose current credential holds live agent.attach on the
// target; the revision's principal (the creator) is not exempt.
// TestScheduledResponses_RouteEnumerationGuard holds every route to it.

// ScheduledEventResponse is the API form of one scheduled event.
type ScheduledEventResponse struct {
	store.ScheduledEvent
	// Payload shadows the stored payload: the stored one for non-exec
	// events, and for an exec event the stored one only when revealed,
	// otherwise its redacted form.
	Payload string `json:"payload"`
	// ExecSummary is the non-secret summary of an exec event's run, for
	// every scheduled_event.read holder. Absent until the run is admitted.
	ExecSummary *firepayload.ExecSummary `json:"execSummary,omitempty"`
}

// ScheduleResponse is the API form of one recurring schedule.
type ScheduleResponse struct {
	store.Schedule
	// Payload shadows the stored payload as ScheduledEventResponse's does.
	Payload string `json:"payload"`
	// CreatedByName is the resolved human-readable identifier for CreatedBy
	// (user display name or email, or agent slug), omitted when unresolvable
	// or when the caller is not authorized to read the creator principal.
	CreatedByName string `json:"createdByName,omitempty"`
	// CreatedByType is the principal kind of CreatedBy ("user" or "agent")
	// when CreatedByName is populated.
	CreatedByType string `json:"createdByType,omitempty"`
}

// ScheduledEventResponses serializes events for the caller of rev. The run
// summaries of exec events are read in one lookup; a failed lookup omits
// them.
func (svc Service) ScheduledEventResponses(ctx context.Context, rev firepayload.Revealer, events []store.ScheduledEvent) []ScheduledEventResponse {
	var execIDs []string
	for i := range events {
		if events[i].EventType == firepayload.ScheduledEventTypeExec || firepayload.PayloadHasExecContent(events[i].Payload) {
			execIDs = append(execIDs, events[i].ID)
		}
	}
	var runs map[string]store.ScheduledExecRun
	var st store.Store
	if svc.d != nil {
		st = svc.d.Store()
	}
	if len(execIDs) > 0 && st != nil {
		var err error
		if runs, err = st.ListScheduledExecRunsByEvent(ctx, execIDs); err != nil {
			slog.WarnContext(ctx, "scheduled event response: exec run lookup failed", "error", err)
		}
	}
	out := make([]ScheduledEventResponse, 0, len(events))
	for i := range events {
		out = append(out, BuildScheduledEventResponse(rev, events[i], runs))
	}
	return out
}

// ScheduledEventResponse serializes one event for the caller of rev.
func (svc Service) ScheduledEventResponse(ctx context.Context, rev firepayload.Revealer, evt store.ScheduledEvent) ScheduledEventResponse {
	return svc.ScheduledEventResponses(ctx, rev, []store.ScheduledEvent{evt})[0]
}

// revealPayloadFailClosed returns rev.PayloadFor(eventType, raw), or redacts
// exec payloads fail-closed when rev is nil.
func revealPayloadFailClosed(rev firepayload.Revealer, eventType, raw string) string {
	if rev != nil {
		return rev.PayloadFor(eventType, raw)
	}
	if eventType != firepayload.ScheduledEventTypeExec && !firepayload.PayloadHasExecContent(raw) {
		return raw
	}
	return firepayload.RedactExecPayload(raw)
}

func BuildScheduledEventResponse(rev firepayload.Revealer, evt store.ScheduledEvent, runs map[string]store.ScheduledExecRun) ScheduledEventResponse {
	payload := revealPayloadFailClosed(rev, evt.EventType, evt.Payload)
	// The embedded copy never carries the stored payload, so no encoder
	// path can emit it.
	evt.Payload = ""
	resp := ScheduledEventResponse{ScheduledEvent: evt, Payload: payload}
	if run, ok := runs[evt.ID]; ok && evt.EventType == firepayload.ScheduledEventTypeExec {
		resp.ExecSummary = &firepayload.ExecSummary{
			Outcome:      run.Outcome,
			ExitCode:     run.ExitCode,
			DurationMS:   run.DurationMS,
			OutputBytes:  run.OutputBytes,
			CaptureMode:  run.CaptureMode,
			OutputStatus: run.OutputStatus,
			StartedAt:    run.StartedAt,
			FinishedAt:   run.FinishedAt,
		}
	}
	return resp
}

// ScheduleResponses serializes schedules for the caller of rev.
func ScheduleResponses(rev firepayload.Revealer, schedules []store.Schedule) []ScheduleResponse {
	if rev != nil {
		rev.PreloadCreators(schedules)
	}
	out := make([]ScheduleResponse, 0, len(schedules))
	for i := range schedules {
		out = append(out, BuildScheduleResponse(rev, schedules[i]))
	}
	return out
}

// BuildScheduleResponse serializes one schedule for the caller of rev.
func BuildScheduleResponse(rev firepayload.Revealer, sc store.Schedule) ScheduleResponse {
	payload := revealPayloadFailClosed(rev, sc.EventType, sc.Payload)
	sc.Payload = ""
	var createdByName, createdByType string
	if rev != nil {
		createdByName, createdByType = rev.ResolveCreator(sc.CreatedBy)
	}
	return ScheduleResponse{
		Schedule:      sc,
		Payload:       payload,
		CreatedByName: createdByName,
		CreatedByType: createdByType,
	}
}
