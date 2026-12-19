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
	"net/http"
	"time"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/versionskew"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// AgentLaunchReport is the broker->Hub launch report wire type (design
// §3.2), POSTed to
// /api/v1/runtime-brokers/{brokerId}/agents/{agentId}/launch. `claim` and
// `checkpoint` are sent synchronously and gate the launch (§3.8.2); `progress`
// covers step changes and the keepalive. Agent is present only on a
// `succeeded` report; of its fields the hub applies the broker-resolved
// config (template, harness config and auth, image, profile, runtime: see
// store.ApplyBrokerAgentConfig), WorkspacePlacement and RunID (see
// handleAgentLaunchReport). The rest of the echo (phase, activity, container
// status, etc.) is not applied.
type AgentLaunchReport struct {
	LaunchID   string           `json:"launchId"`
	InstanceID string           `json:"instanceId"`
	Seq        int64            `json:"seq"`
	State      string           `json:"state"` // claim | checkpoint | progress | succeeded | failed
	Phase      string           `json:"phase,omitempty"`
	Step       string           `json:"step,omitempty"`
	Message    string           `json:"message,omitempty"`
	ErrorCode  string           `json:"errorCode,omitempty"`
	Cause      string           `json:"cause,omitempty"` // failed runtime_error only: an api.BrokerRuntimeCause code
	RunID      string           `json:"runId,omitempty"` // failed only: the run the launch started (compared, never stored)
	Agent      *RemoteAgentInfo `json:"agent,omitempty"` // succeeded only
	At         time.Time        `json:"at,omitzero"`
}

// agentLaunchReportAppliedResponse is the 200 body (design §3.2).
type agentLaunchReportAppliedResponse struct {
	Result string `json:"result"` // applied | duplicate | completed
}

// agentLaunchReportErrorResponse is the 404/409 body (design §3.2). A 403
// uses the standard API error body, not this shape.
type agentLaunchReportErrorResponse struct {
	Code   string `json:"code"`
	Reason string `json:"reason,omitempty"`
}

// maxInstanceIDBytes and maxPhaseBytes bound the two identifier fields that
// are matched exactly downstream (InstanceID against the stored launch_owner,
// ApplyLaunchReport in pkg/store/entadapter; Phase against a fixed ordinal
// set) rather than stored or displayed as free text. Unlike Step/Message/
// ErrorCode, these must not be rewritten or truncated: silently normalizing
// them could make two distinct instance IDs collapse to the same owner, or
// turn a garbled phase into a valid one. A report with either field too long
// or containing a control character is rejected outright.
const (
	maxInstanceIDBytes = 256
	maxPhaseBytes      = 64
)

// hasControlCharacter reports whether s contains any Unicode control
// character (Cc, including all ASCII control codes).
func hasControlCharacter(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// launchReportCause returns the cause the hub stores for report r
// (ptone/scion#4666): r.Cause when r is a failed report whose code is
// runtime_error (the code a cause qualifies, as on a synchronous create's
// details.cause) and r.Cause is one of the fixed relayable codes
// (relayableRuntimeCause), else "". An older broker sends no cause, and a
// cause this hub does not know is dropped rather than rejected: rejecting
// the terminal report would leave the broker retrying it and skipping its
// cleanup.
func launchReportCause(r AgentLaunchReport) string {
	if r.State != store.LaunchReportStateFailed || r.ErrorCode != ErrCodeRuntimeError {
		return ""
	}
	return relayableRuntimeCause(r.Cause)
}

// handleAgentLaunchReport implements the broker->Hub launch report endpoint
// (design §3.2, §3.7). Authenticated by the broker's HMAC identity only,
// routed next to message-failures.
func (s *Server) handleAgentLaunchReport(w http.ResponseWriter, r *http.Request, brokerID, agentID string) {
	ctx := r.Context()

	brokerIdent := GetBrokerIdentityFromContext(ctx)
	if brokerIdent == nil || brokerIdent.BrokerID() != brokerID {
		logAuthzDenial(r, GetIdentityFromContext(ctx), Resource{Type: permissions.ResourceBroker, ID: brokerID}, ActionUpdate,
			"a launch report may only be sent by the broker itself")
		Forbidden(w)
		return
	}

	// Bound the request body like the sibling message-failures endpoint's
	// stored/echoed string does, so an authenticated-but-misbehaving broker
	// cannot make the Hub buffer an unbounded JSON body.
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)

	var req AgentLaunchReport
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	// InstanceID and Phase are identifiers matched exactly downstream (see
	// maxInstanceIDBytes/maxPhaseBytes above), like LaunchID and State: bad
	// input is rejected, not silently rewritten.
	if len(req.InstanceID) > maxInstanceIDBytes || hasControlCharacter(req.InstanceID) {
		BadRequest(w, "instanceId is too long or contains a control character")
		return
	}
	if len(req.Phase) > maxPhaseBytes || hasControlCharacter(req.Phase) {
		BadRequest(w, "phase is too long or contains a control character")
		return
	}

	// sanitizeFailureReason (message_delivery_failures.go) is reused for the
	// remaining broker-supplied free-text fields, which are stored and (for
	// Message) republished over SSE: the request body's only other bound is
	// the 64 KiB MaxBytesReader above, which would let any one of these
	// through at up to that full size otherwise.
	sr := store.LaunchReport{
		LaunchID:   req.LaunchID,
		InstanceID: req.InstanceID,
		Seq:        req.Seq,
		State:      req.State,
		Phase:      req.Phase,
		Step:       sanitizeFailureReason(req.Step),
		Message:    sanitizeFailureReason(req.Message),
		ErrorCode:  sanitizeFailureReason(req.ErrorCode),
		Cause:      launchReportCause(req),
		RunID:      req.RunID,
	}
	if req.Cause != "" && sr.Cause == "" {
		// The raw cause is untrusted broker text, so only its length is
		// logged, with the sanitized code it came with.
		s.agentLifecycleLog.Debug("Launch report: dropped a cause the hub does not relay",
			"agent_id", agentID, "broker_id", brokerID,
			"error_code", sr.ErrorCode, "cause_len", len(req.Cause))
	}
	if req.Agent != nil {
		// The broker-resolved config is applied in the store's launch
		// transaction with the same rules (and the same conversion) as a
		// synchronous dispatch (ptone/scion#4818), so a report the launch
		// fencing rejects writes none of it.
		sr.AgentConfig = brokerAgentConfigOf(req.Agent)
		if merged, ok := mergeBrokerRuntimeState(req.Agent.ContainerID, req.Agent.RuntimeState); ok {
			sr.RuntimeState = merged
		}
	}

	answer, updated, err := s.store.ApplyLaunchReport(ctx, agentID, brokerID, sr)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if sr.State == store.LaunchReportStateFailed && answer.HTTPStatus == 0 && answer.Result == store.LaunchReportResultApplied &&
		s.wakeRetry != nil && brokerID != "" {
		s.wakeRetry.NudgeForBroker(ctx, brokerID)
	}

	// A succeeded report carries the launch's start echo: record where it
	// placed the agent's workspace (narrow write, see
	// recordWorkspacePlacement), only when the store applied the report.
	if sr.State == store.LaunchReportStateSucceeded && answer.HTTPStatus == 0 && answer.Result == store.LaunchReportResultApplied &&
		req.Agent != nil && validWorkspacePlacementReport(req.Agent.WorkspacePlacement) {
		if err := s.store.SetAgentWorkspacePlacement(ctx, agentID, req.Agent.WorkspacePlacement); err != nil {
			s.agentLifecycleLog.Warn("launch report: failed to record the agent's workspace placement",
				"agent_id", agentID, "error", err)
		} else {
			updated.WorkspacePlacement = req.Agent.WorkspacePlacement
		}
	}
	if sr.State == store.LaunchReportStateSucceeded && answer.HTTPStatus == 0 && answer.Result == store.LaunchReportResultApplied &&
		req.Agent != nil {
		if clean := versionskew.SanitizeImageDigest(req.Agent.ResolvedImageDigest); clean != "" {
			digestRunID := req.Agent.RunID
			if digestRunID == "" {
				digestRunID = updated.RunID
			}
			if err := s.store.SetAgentReportedImageDigest(ctx, agentID, digestRunID, clean); err != nil {
				s.agentLifecycleLog.Warn("launch report: failed to record the agent's reported image digest",
					"agent_id", agentID, "error", err)
			} else {
				updated.ReportedImageDigest = clean
			}
		}
	}

	// A "failed" report the store actually applied (HTTPStatus==0, not a
	// conflict/stale-launch rejection, and Result==Applied rather than
	// Completed) means this launch ended in a broker-confirmed failure — see
	// applyLaunchReportPreRunning/applyLaunchReportActive's Failed branches,
	// the timed_out/lost+phase=error refine case, and the failed report
	// after running_observed in entadapter/launch_report.go. Revoke the
	// credential the Hub minted for this create (ptone/scion#1956). The
	// running_observed case applies only when the report names the agent's
	// current run, the agent is in running or error with no live activity,
	// no start claim for another launch, delete or reincarnation holds it,
	// and the code is not broker_restarted (ptone/scion#5368). This
	// condition is deliberately narrower than "State==failed": any other
	// failed report once the agent is already Running returns
	// Result=Completed (the agent may have started; nothing to revoke), and
	// a failed report arriving during a stop/suspend returns a Conflict
	// HTTPStatus — in both of those cases the agent may still be relying on
	// its current credential. The launch kind decides the rule
	// (launchFailureRevokeReason).
	// settled: the run-intent hook settled this report's start launch and
	// published the settled row (settleFailedProvisionedStart publishes), so
	// the handler's own publish of the pre-settle row is skipped.
	settled := false
	if sr.State == store.LaunchReportStateFailed && answer.HTTPStatus == 0 && answer.Result == store.LaunchReportResultApplied {
		if reason := launchFailureRevokeReason(&updated); reason != "" {
			revokeAgentCredentialsBestEffort(ctx, s.store, agentID, reason)
		}
		// A failed start of a provisioned agent returns it to rest, as a
		// synchronous failed start does (ptone/scion#4669, design D-c "Run
		// intent"). Only on the report that ended the launch (end reason
		// failed): a failed report that refines a launch the reaper had
		// already ended (timed_out/lost, settled then) must not settle
		// again, since a newer start may hold the intent now; it only
		// restores the message shape.
		if updated.LaunchEndReason == store.LaunchEndReasonFailed {
			settled = s.settleFailedStartLaunch(ctx, &updated)
		} else {
			s.reapplyStartLaunchFailureMessage(ctx, &updated)
		}
	}

	// A succeeded report settles the run the launch started
	// (ptone/scion#3176), as a synchronous dispatch that lands does
	// (adoptBrokerRunID): the broker's Start removed every earlier entry of
	// the name that was not running, so the previous runs are cleared. A
	// start that found the agent running keeps that entry and reports its
	// run, which the hub then adopts (ptone/scion#2965), so a later delete
	// names the run the runtime holds. A broker that reports no run ID gets
	// no clear; a later delete then repeats the previous runs as run-scoped
	// 404s.
	//
	// An applied report always settles. A completed answer (the launch had
	// already ended, for example when the agent was observed running before
	// this report, or this is a resend after a settle that failed or never
	// ran) settles only while the row still holds the run this launch
	// dispatched (launch_run_id), and SettleLaunchedRun re-checks that
	// fence in its write (WP1 slice 3b, ptone/scion#5927). A completed
	// report for a launch whose run is unknown, or after a newer run, is
	// not settled.
	if sr.State == store.LaunchReportStateSucceeded && answer.HTTPStatus == 0 &&
		(answer.Result == store.LaunchReportResultApplied || completedReportSettles(answer, &updated)) {
		s.settleLaunchedRun(ctx, &updated, req.Agent, launchSettleReport{Result: answer.Result, LaunchID: sr.LaunchID, BrokerID: brokerID})
	}

	// The broker's effective configuration of the run (WP1 slice 3
	// addendum v12 section 3), after the settle: for every succeeded
	// report the store answered without an error, applied or completed,
	// so a resent report recovers an echo a crash or failure lost (the
	// writer is fenced and idempotent).
	if sr.State == store.LaunchReportStateSucceeded && answer.HTTPStatus == 0 &&
		(answer.Result == store.LaunchReportResultApplied || answer.Result == store.LaunchReportResultCompleted) {
		s.recordLaunchReportEcho(ctx, agentID, brokerID, req.LaunchID, req.Agent)
		s.clearAgentHomeFilesPending(ctx, &updated)
		s.clearAgentProvisionFailed(ctx, &updated)
	}

	// A write that changed the row (applied, or a 409 stale_launch that
	// still ended the launch) may have released the launch's claim (a
	// create, start or restart claim) with the agent already out of a
	// counted phase: an exit observed during the launch skipped its release
	// while the claim was held. Free the slot now if the agent holds no
	// capacity and no start-kind claim; a no-op otherwise (a running agent,
	// or a write that released quota itself).
	if answer.Changed {
		s.releaseSlotIfIdle(ctx, agentID)
		s.releaseProjectSlotIfIdle(ctx, agentID)
	}

	if answer.HTTPStatus != 0 {
		if answer.HTTPStatus == http.StatusForbidden {
			Forbidden(w)
		} else {
			writeJSON(w, answer.HTTPStatus, agentLaunchReportErrorResponse{Code: answer.Code, Reason: answer.Reason})
		}
	} else {
		writeJSON(w, http.StatusOK, agentLaunchReportAppliedResponse{Result: answer.Result})
	}

	// design §3.7 step 7: publish after every applied change to step, phase,
	// message or launch state. Keepalive-only writes (Changed == false) are
	// not published. A settled start launch was published by the settle,
	// with its settled intent and message.
	if answer.Changed && !settled {
		s.events.PublishAgentStatus(ctx, &updated)
	}
}

// completedReportSettles reports whether a succeeded report answered
// Completed may settle the launch's run: the row still holds the run the
// launch dispatched (a known launch_run_id). It is only a pre-filter; the
// store's SettleLaunchedRun fence is the authority.
func completedReportSettles(answer store.LaunchReportAnswer, row *store.Agent) bool {
	return answer.Result == store.LaunchReportResultCompleted &&
		row.LaunchRunID != "" && row.RunID == row.LaunchRunID
}

// launchSettleReport is what settleLaunchedRun needs of the report: the
// store's answer, the report's launch, and the authenticated reporting
// broker (never the row's broker).
type launchSettleReport struct {
	Result   string
	LaunchID string
	BrokerID string
}

// settleLaunchedRun settles the run of a launch whose succeeded report the
// store answered (see the caller). row is the agent as that report's
// transaction left it, so row.RunID is the run the hub recorded for the
// launch when the report was answered. The write is one guarded swap from
// row.RunID to the run the broker reports, which also clears the previous
// runs:
//   - the same run: a same-value swap that only clears the previous runs;
//   - another run: the broker kept a running entry of the name and reports
//     its run (agent.AgentManager.Start returns a running entry when the
//     start has no task), and the hub adopts it (ptone/scion#2965).
//
// An applied report swaps with store.AdoptAgentRunID. A completed report
// swaps with store.SettleLaunchedRun, which also requires the row's
// launch, launch_run_id, broker (the authenticated reporting broker,
// rep.BrokerID) and generation to be unchanged and no reincarnation to be
// in flight. Both are observed as a run_adopt with adoption_source cas:
// the Applied path through the context annotation, set only on the
// context passed to that call.
//
// The swap is checked in the same statement as the write. It never
// overwrites a run recorded after the report was answered (keyed on
// row.RunID, and on row.RunIDUpdatedAt, so a run that changed and changed
// back is not matched either), and it writes nothing while the row is
// soft-deleted or a delete holds it, so a delete's claim snapshot never
// misses the settled run. A row with no RunIDUpdatedAt (its run has not
// changed since the column was added, so no dispatch recorded this
// launch's run) and a report with no run ID change nothing. Best-effort: a
// failed write is logged and leaves the row as it was, which costs a later
// delete only a run-scoped refusal or extra 404s, and a completed resend of
// the report can settle it later. On a swap, row's RunID and
// PreviousRunIDs are updated to match. When canAdoptBrokerRunID refuses a
// different run ID, no swap runs and PreviousRunIDs is left unchanged.
func (s *Server) settleLaunchedRun(ctx context.Context, row *store.Agent, info *RemoteAgentInfo, rep launchSettleReport) {
	if info == nil || info.RunID == "" {
		return
	}
	if row.RunIDUpdatedAt == nil {
		s.agentLifecycleLog.Debug("Launch report: the agent's run has no recorded change time; not settling the launched run",
			"agent_id", row.ID, "run_id", row.RunID, "broker_run_id", info.RunID)
		return
	}
	fromRun := row.RunID
	if rep.Result == store.LaunchReportResultCompleted {
		fromRun = row.LaunchRunID
	}
	if info.RunID != fromRun && !canAdoptBrokerRunID(ctx, s.store, s.agentLifecycleLog, "Launch report", row, fromRun, info) {
		return
	}
	var swapped bool
	var err error
	if rep.Result == store.LaunchReportResultCompleted {
		swapped, err = s.store.SettleLaunchedRun(ctx, row.ID, store.LaunchSettleFence{
			LaunchID:       rep.LaunchID,
			FromRunID:      row.LaunchRunID,
			ToRunID:        info.RunID,
			BrokerID:       rep.BrokerID,
			Generation:     row.Generation,
			UnchangedSince: *row.RunIDUpdatedAt,
		})
	} else {
		swapped, err = s.store.AdoptAgentRunID(store.WithRunAdoptionSource(ctx, store.AdoptionSourceCAS),
			row.ID, row.RunID, info.RunID, *row.RunIDUpdatedAt)
	}
	if err != nil {
		s.agentLifecycleLog.Warn("Launch report: failed to settle the launched run",
			"agent_id", row.ID, "run_id", row.RunID, "broker_run_id", info.RunID, "result", rep.Result, "error", err)
		return
	}
	if !swapped {
		s.agentLifecycleLog.Debug("Launch report: another run, launch or broker is recorded, or a delete or reincarnation holds the agent; not settling the launched run",
			"agent_id", row.ID, "run_id", row.RunID, "broker_run_id", info.RunID, "result", rep.Result)
		return
	}
	minted := row.RunID
	row.RunID = info.RunID
	row.PreviousRunIDs = nil
	if info.RunID != minted {
		s.agentLifecycleLog.Info("Launch report: adopted the broker's run ID",
			"agent_id", row.ID, "agent", row.Slug, "minted_run_id", minted, "run_id", info.RunID, "result", rep.Result)
	}
}

// launchFailureRevokeReason is the credential revoke an applied failed
// launch report triggers, by launch kind (ptone/scion#4669, design D-c L6),
// or "" for none:
//   - a create (or a row from before launch kinds) revokes create_failed,
//     as before;
//   - a start revokes start_failed only when the hub decided so when it
//     began the launch (LaunchRevokeOnFail: the same rule a synchronous
//     DispatchAgentStart failure applies);
//   - a restart never revokes: its stop leg tolerates a "not running" stop,
//     so the hub cannot be sure no old container still holds the
//     credential. This differs on purpose from a synchronous restart of a
//     stopped agent, which can revoke through DispatchAgentStart.
//
// Start and restart launches are used for asynchronous agent starts.
func launchFailureRevokeReason(a *store.Agent) string {
	switch a.LaunchKind {
	case store.LaunchKindStart:
		if a.LaunchRevokeOnFail {
			return agentCredentialRevokeReasonStartFailed
		}
		return ""
	case store.LaunchKindRestart:
		return ""
	default:
		return agentCredentialRevokeReasonCreateFailed
	}
}
