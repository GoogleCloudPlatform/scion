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
	"log/slog"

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
	ExecSummary *ExecSummary `json:"execSummary,omitempty"`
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

// scheduledEventResponses serializes events for the caller of rev. The run
// summaries of exec events are read in one lookup; a failed lookup omits
// them.
func (s *Server) scheduledEventResponses(ctx context.Context, rev *execRevealer, events []store.ScheduledEvent) []ScheduledEventResponse {
	var execIDs []string
	for i := range events {
		if events[i].EventType == scheduledEventTypeExec || payloadHasExecContent(events[i].Payload) {
			execIDs = append(execIDs, events[i].ID)
		}
	}
	var runs map[string]store.ScheduledExecRun
	if len(execIDs) > 0 && s.store != nil {
		var err error
		if runs, err = s.store.ListScheduledExecRunsByEvent(ctx, execIDs); err != nil {
			slog.WarnContext(ctx, "scheduled event response: exec run lookup failed", "error", err)
		}
	}
	out := make([]ScheduledEventResponse, 0, len(events))
	for i := range events {
		out = append(out, buildScheduledEventResponse(rev, events[i], runs))
	}
	return out
}

// scheduledEventResponse serializes one event for the caller of rev.
func (s *Server) scheduledEventResponse(ctx context.Context, rev *execRevealer, evt store.ScheduledEvent) ScheduledEventResponse {
	return s.scheduledEventResponses(ctx, rev, []store.ScheduledEvent{evt})[0]
}

func buildScheduledEventResponse(rev *execRevealer, evt store.ScheduledEvent, runs map[string]store.ScheduledExecRun) ScheduledEventResponse {
	payload := rev.payloadFor(evt.EventType, evt.Payload)
	// The embedded copy never carries the stored payload, so no encoder
	// path can emit it.
	evt.Payload = ""
	resp := ScheduledEventResponse{ScheduledEvent: evt, Payload: payload}
	if run, ok := runs[evt.ID]; ok && evt.EventType == scheduledEventTypeExec {
		resp.ExecSummary = &ExecSummary{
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

// scheduleResponses serializes schedules for the caller of rev.
func scheduleResponses(rev *execRevealer, schedules []store.Schedule) []ScheduleResponse {
	rev.preloadCreators(schedules)
	out := make([]ScheduleResponse, 0, len(schedules))
	for i := range schedules {
		out = append(out, scheduleResponse(rev, schedules[i]))
	}
	return out
}

// scheduleResponse serializes one schedule for the caller of rev.
func scheduleResponse(rev *execRevealer, sc store.Schedule) ScheduleResponse {
	payload := rev.payloadFor(sc.EventType, sc.Payload)
	sc.Payload = ""
	createdByName, createdByType := rev.resolveCreator(sc.CreatedBy)
	return ScheduleResponse{
		Schedule:      sc,
		Payload:       payload,
		CreatedByName: createdByName,
		CreatedByType: createdByType,
	}
}
