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

package store

import "github.com/GoogleCloudPlatform/scion/pkg/agent/state"

// StatusReportSource identifies which hub handler built a status update
// from a report about an agent's run (AgentStatusUpdate.ReportSource).
type StatusReportSource string

const (
	// StatusReportSourceRuntime is the broker heartbeat handler: the agent
	// runtime's own view of the container.
	StatusReportSourceRuntime StatusReportSource = "runtime"
	// StatusReportSourceAgent is the agent's status endpoint: a report the
	// agent (sciontool, or any holder of its token) sent about itself.
	StatusReportSourceAgent StatusReportSource = "agent"
)

// AgentStatusResult is what UpdateAgentStatus reports back to its caller
// through AgentStatusUpdate.Result. It is filled only on success.
type AgentStatusResult struct {
	// Halted is true when this write moved the agent into phase halted.
	// A halt is written at most once per run, inside the update's
	// transaction, so the caller that sees Halted is the only one that
	// should notify about it.
	Halted bool
	// HaltedFrom is the phase the write would have stored without the halt
	// rule, when that differs from the phase the row had before the write
	// (stopped or error); otherwise "". Callers use it to keep firing the
	// stopped/error notifications and hooks that write would have fired.
	HaltedFrom string
	// Unstalled is true when this write cleared the stalled marker because
	// the container reported stall-suppressing live work
	// (ptone/scion#7855). The activity changed, so the caller publishes it
	// even for a heartbeat-only report.
	Unstalled bool
	// PriorPhase is the phase the locked row had before this write.
	PriorPhase string
	// PriorActivity is the activity the locked row had before this write.
	PriorActivity string
	// PriorAgent is the locked row's pre-write snapshot, populated alongside
	// PriorPhase/PriorActivity with zero extra store reads so callers can
	// compare visible event changes even when no pre-write GetAgent ran.
	PriorAgent *Agent
	// WrittenPhase is the phase this write actually persisted to the row
	// after all store-level guards (delete hold, reincarnation in flight,
	// run check, restart window, sticky suspended/halted, halt upgrade,
	// idle-suspend TOCTOU), or "" when no phase was written.
	WrittenPhase string
	// RunID is the locked row's run ID at the time of this write.
	RunID string
	// IdleSuspendClaimActive reports whether an auto-suspend claim remained
	// active on the locked row after this write (not cleared by the write).
	IdleSuspendClaimActive bool
	// AutoSuspendClaimReason is the effective auto-suspend claim reason
	// ("idle" or "stalled") when IdleSuspendClaimActive is true; otherwise "".
	AutoSuspendClaimReason state.SuspendReason
}

// IsHaltEvidence reports whether an exit reason shows that the platform,
// not the user or the agent, ended the run: a disruption (preempted,
// evicted), an OOM kill, or a container that went missing.
func IsHaltEvidence(reason string) bool {
	switch state.ExitReason(reason) {
	case state.ExitReasonPreempted, state.ExitReasonEvicted:
		return true
	case state.ExitReasonOOMKilled, state.ExitReasonContainerMissing:
		return true
	}
	return false
}

// GuardTerminalSelfReport protects a settled phase from a late explicit
// self-report. A Hub lifecycle write is free to change the phase.
// reportedExit includes a valid exit reason discarded by later write rules.
func GuardTerminalSelfReport(agent *Agent, update *AgentStatusUpdate, reportedExit bool) bool {
	if (agent.Phase == string(state.PhaseStopped) || agent.Phase == string(state.PhaseError)) &&
		update.Phase != "" && update.Phase != agent.Phase {
		// An ambiguous restart's start leg may have reached the runtime.
		// The Hub rests the phase at stopped while retaining its unconfirmed
		// claim and reservation (ptone/scion#5143). Accept the new run's
		// running report so the reaper can settle the claim as running.
		// The provisional start can retain the previous run's exit fields.
		if agent.Phase == string(state.PhaseStopped) && update.Phase == string(state.PhaseRunning) &&
			agent.StartClaimID != "" && agent.StartClaimKind == StartClaimRestart &&
			agent.StartClaimState == StartClaimUnconfirmed && agent.RunIntent == RunIntentRunning &&
			update.ReportAgentToken && update.ReportRunID != "" && update.ReportRunID == agent.RunID &&
			agent.StartClaimAt != nil && agent.RunIDUpdatedAt != nil && !agent.RunIDUpdatedAt.Before(*agent.StartClaimAt) &&
			!reportedExit {
			return false
		}
		DropReportedStatus(update)
		return true
	}
	return false
}

// RecoverStoppedSelfReport recognizes the activity-only recovery of a live
// run prematurely marked stopped by SessionEnd (ptone/scion#10502).
// Only the locked row can decide whether the run is still eligible.
func RecoverStoppedSelfReport(agent *Agent, update *AgentStatusUpdate) {
	if agent.Phase == string(state.PhaseStopped) && update.Phase == "" &&
		state.Activity(update.Activity).ImpliesRunning() && update.ReportAgentToken &&
		update.ReportRunID != "" && update.ReportRunID == agent.RunID &&
		agent.RunIntent == RunIntentRunning && agent.ExitCode == nil && agent.ExitReason == "" &&
		update.ExitCode == nil && update.ExitReason == "" {
		update.Phase = string(state.PhaseRunning)
	}
}

// RequestedSignalStop recognizes a shell signal exit when the Hub requested
// a stop or has already recorded the agent's own graceful shutdown report.
// Platform-observed endings and limits stops keep their existing meaning.
func RequestedSignalStop(agent *Agent, reason string, code *int) bool {
	return (agent.RunIntent == RunIntentStopped || agent.ExitReason == string(state.ExitReasonSignaled)) &&
		code != nil && state.IsGracefulStopExitCode(*code) &&
		!IsHaltEvidence(reason) && !IsHaltEvidence(agent.ExitReason) && reason != string(state.ExitReasonLimitsExceeded)
}

// RuntimeHaltEligible reports whether an agent runtime name (the runtime's
// Name()) is one whose end-of-run evidence the halt rule trusts: docker,
// podman, container (Apple) and kubernetes. Empty, Cloud Run and other
// runtimes never halt; their agents end stopped or error as before.
func RuntimeHaltEligible(runtime string) bool {
	switch runtime {
	case "docker", "podman", "container", "kubernetes":
		return true
	}
	return false
}

// IsTerminalPhase reports whether phase is one in which the agent has no
// running container: stopped, error or halted.
func IsTerminalPhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseStopped, state.PhaseError, state.PhaseHalted:
		return true
	}
	return false
}

// PhaseAtRest reports whether phase has no live container: a terminal phase
// (IsTerminalPhase) or suspended. The hub does not store a heartbeat's live
// container status for an agent at rest, and the store clears the container
// status of a phase write that crosses between at rest and live
// (ptone/scion#3607); both use this one definition.
func PhaseAtRest(phase string) bool {
	return IsTerminalPhase(phase) || state.Phase(phase) == state.PhaseSuspended
}

// IsGenericShutdownMessage reports whether msg is empty or one of the
// boilerplate shutdown strings emitted by sciontool/hooks during graceful
// container teardown ("Agent shutting down", "Agent stopped", "Session ended").
func IsGenericShutdownMessage(msg string) bool {
	switch msg {
	case "", "Agent shutting down", "Agent stopped", "Session ended":
		return true
	default:
		return false
	}
}
