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

// Aliases for symbols moved to
// github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
)

type (
	DispatchAgentAckComment   = firepayload.DispatchAgentAckComment
	DispatchAgentEventPayload = firepayload.DispatchAgentEventPayload
	ExecSummary               = firepayload.ExecSummary
	MessageEventPayload       = firepayload.MessageEventPayload
	MessageHistorySpec        = firepayload.MessageHistorySpec
	Revealer                  = firepayload.Revealer
	ScheduledAccessView       = firepayload.ScheduledAccessView
	ScheduledInitiator        = firepayload.ScheduledInitiator
	ScheduledRowView          = firepayload.ScheduledRowView
	scheduledExecPayload      = firepayload.ScheduledExecPayload
)

const (
	execReasonAgentRestarted           = firepayload.ExecReasonAgentRestarted
	execReasonAgentStopped             = firepayload.ExecReasonAgentStopped
	execReasonCapacity                 = firepayload.ExecReasonCapacity
	execReasonCaptureUnsupported       = firepayload.ExecReasonCaptureUnsupported
	execReasonContextInvalid           = firepayload.ExecReasonContextInvalid
	execReasonContextUnsupported       = firepayload.ExecReasonContextUnsupported
	execReasonDisabled                 = firepayload.ExecReasonDisabled
	execReasonDispatchFailed           = firepayload.ExecReasonDispatchFailed
	execReasonMissedWindow             = firepayload.ExecReasonMissedWindow
	execReasonMissingDeliveryID        = firepayload.ExecReasonMissingDeliveryID
	execReasonNotDispatched            = firepayload.ExecReasonNotDispatched
	execReasonOutcomeUnknown           = firepayload.ExecReasonOutcomeUnknown
	execReasonOverlap                  = firepayload.ExecReasonOverlap
	execReasonRateLimit                = firepayload.ExecReasonRateLimit
	execReasonRefused                  = firepayload.ExecReasonRefused
	execReasonShuttingDown             = firepayload.ExecReasonShuttingDown
	execReasonSourceNotReplayProtected = firepayload.ExecReasonSourceNotReplayProtected
	execReasonStartExpired             = firepayload.ExecReasonStartExpired
	execReasonStartFailed              = firepayload.ExecReasonStartFailed
	execReasonSubjectBusy              = firepayload.ExecReasonSubjectBusy
	execReasonTargetNotRunning         = firepayload.ExecReasonTargetNotRunning
	execReasonUnavailable              = firepayload.ExecReasonUnavailable
	execReasonWakeFailed               = firepayload.ExecReasonWakeFailed
	execReasonWakeStopped              = firepayload.ExecReasonWakeStopped
	execReasonWakeTimeout              = firepayload.ExecReasonWakeTimeout
	scheduleRequestBodyLimit           = firepayload.ScheduleRequestBodyLimit
	scheduledEventTypeExec             = firepayload.ScheduledEventTypeExec
	scheduledExecMaxWindow             = firepayload.ScheduledExecMaxWindow
	scheduledExecPermission            = firepayload.ScheduledExecPermission
	triggerExecMaxActivePerProject     = firepayload.TriggerExecMaxActivePerProject
	triggerExecMaxActivePerTarget      = firepayload.TriggerExecMaxActivePerTarget
	triggerExecMaxFiresPerMinute       = firepayload.TriggerExecMaxFiresPerMinute
)

func buildTriggerExecContext(p0 hubfire.FireRequest, p1 []string) (string, error) {
	return firepayload.BuildTriggerExecContext(p0, p1)
}

func decodeScheduledExecPayload(p0 string) (*firepayload.ScheduledExecPayload, error) {
	return firepayload.DecodeScheduledExecPayload(p0)
}

func execPayloadTarget(p0 string) string {
	return firepayload.ExecPayloadTarget(p0)
}

func execReasonExitStatus(p0 int) string {
	return firepayload.ExecReasonExitStatus(p0)
}

func execReasonTimedOut(p0 int) string {
	return firepayload.ExecReasonTimedOut(p0)
}

func newScheduledExecPayloadError(p0 string) *firepayload.ScheduledExecPayloadError {
	return firepayload.NewScheduledExecPayloadError(p0)
}

func payloadHasExecContent(p0 string) bool {
	return firepayload.PayloadHasExecContent(p0)
}

func redactExecPayload(p0 string) string {
	return firepayload.RedactExecPayload(p0)
}

func scheduledExecArgv0(p0 []string) string {
	return firepayload.ScheduledExecArgv0(p0)
}

func scheduledExecPayloadWakes(p0 string) bool {
	return firepayload.ScheduledExecPayloadWakes(p0)
}

func scheduledExecShellForm(p0 []string) bool {
	return firepayload.ScheduledExecShellForm(p0)
}

func validateTriggerExecCommandNoTemplates(p0 []string) (int, bool) {
	return firepayload.ValidateTriggerExecCommandNoTemplates(p0)
}
