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

package firepayload

// Mutation types of the schedule lifecycle writes that change no authority.
const (
	MutationTypeSchedulePause        = "schedule_pause"
	MutationTypeScheduleDelete       = "schedule_delete"
	MutationTypeScheduledEventCancel = "scheduled_event_cancel"
)

// Actions of an exec schedule audit record (audit_action
// "schedule.exec.<action>").
const (
	ScheduledExecAuditCreate  = "create"
	ScheduledExecAuditUpdate  = "update"
	ScheduledExecAuditResume  = "resume"
	ScheduledExecAuditPause   = "pause"
	ScheduledExecAuditDelete  = "delete"
	ScheduledExecAuditRefused = "refused"
	ScheduledExecAuditSkipped = "skipped"
	ScheduledExecAuditAdmit   = "admit"
	ScheduledExecAuditOutcome = "outcome"
)
