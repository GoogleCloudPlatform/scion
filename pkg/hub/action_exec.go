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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/router"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// Security inventory for trigger-routed exec (Stage 2 P8, ptone/scion#8241):
//
// A. Every way event data or rule config can influence what runs:
//  1. argv (command): literal []string fixed at authoring (1..64 elements, <=4 KiB
//     each, <=16 KiB total, no NUL). Event data NEVER templates into argv;
//     trigger authoring rejects any "${" in command (400 templating_not_allowed_in_argv),
//     and Fire sends p.Command verbatim, bound by ExecArgvDigest(p.Command) in
//     scheduled_exec_runs.command_sha256 and sciontool's execBinding.
//  2. Environment (env): inherited from the target agent's harness tmux session
//     plus PWD; for trigger-routed runs ONLY the single fixed-name variable
//     SCION_TRIGGER_CONTEXT is added. No arbitrary env var names from rule config
//     or event data.
//  3. Context variable (SCION_TRIGGER_CONTEXT): hub-built JSON object
//     {event_id, trigger_id, fire_id, subject?, attributes?} sent via optional
//     ExecStartRequest.TriggerContext (v=1) ONLY when the agent's Conduit Hello
//     capabilities.features advertises exec_context.v1. If a fire-owned run has
//     trigger context and the session lacks exec_context.v1, the hub refuses the
//     run before sending exec-start (fire failed, "sciontool lacks exec_context.v1")
//     and never starts without context or drops the field. Top-level subject is
//     included ONLY when the rule's contextAttributes allow-list contains the
//     "subject" token, and only keys in contextAttributes are copied into
//     attributes (each value <=4 KiB, valid UTF-8, no NUL; total JSON <=16 KiB;
//     violations refuse the fire without truncation). Bound into sciontool's
//     execBinding sha256 digest and never logged.
//  4. Working directory (workdir): fixed by sciontool (/workspace -> HOME -> /);
//     neither rule config nor event data can influence it.
//  5. Attach target (agentId / launch_id): resolved to authoritative UUID agentId
//     at authoring (never falls back to agentName at fire) and pinned to
//     target.RunID via callAgentControlPinned.
//  6. Overlap & subject claim: overlap_key="trigger:<triggerID>:<actionIndex>"
//     (never schedule_id) in DB + ExecStartRequest.ScheduleID in sciontool
//     (triggerID for actionIndex 0; deterministic UUID v5 derived from overlap_key
//     for actionIndex > 0 so sibling exec actions targeting the same agent do not
//     collide on agent_overlap); subject mode "reuse" refused at authoring;
//     "skip" acquires a trigger_subject_claims row keyed by
//     (trigger_id, action_index, subject), bound to target.ID at admission and
//     held until FinishScheduledExecRun finishes the run in the same transaction.
//
// B. Every authority check:
//  1. Authoring (POST/PATCH /triggers, POST /triggers/{id}/resume):
//     hub.triggers + hub.exec_schedules + hub.conduit; authorizeDeferredAuthoringCredential;
//     trigger.create/update; trigger.SourceReplayProtected (400 source_not_replay_protected);
//     authorizeAgentTargetAction(ActionAttach) (no existence oracle 404; 422 on
//     managed runtime); PATCH authorizeStoredExecTargetForUpdate; EffectCeilingAllows
//     agent.attach; per-principal rate limit and per-trigger-exec authoring caps
//     under LockTriggerQuota.
//  2. Fire-time re-check (Preauthorize, resolveRecordedAuthority, Authorize):
//     strict payload decode; hub.exec_schedules + hub.conduit; reload endpoint
//     and re-check trigger.SourceReplayProtected plus non-hub_token webhook
//     delivery id (M1); resolveRecordedAuthority; frozen ceiling
//     EffectCeilingAllows(agent.attach); live authorizeAgentTargetAction
//     (ActionAttach); fireStanding; target preflight; per-trigger exec fire rate cap.
//  3. Read-time argv redaction (trigger_response.go):
//     command revealed only when the caller holds live agent.attach on the stored
//     target via execRevealer; otherwise omitted with commandRedacted=true, argc,
//     commandSha256 (fail closed on malformed payload).

// execAction implements FireAction, FirePayloadValidator, FirePreauthorizer,
// and FireAuthorityRefusalHandler for deferred "exec" fires executed in a
// running target agent's container over its Conduit session.
type execAction struct {
	srv *Server
}

type execAuthorized struct {
	payload        *scheduledExecPayload
	target         *store.Agent
	auth           FireAuthority
	identity       Identity
	needsWake      bool
	triggerContext string
}

func (a *execAction) Type() string {
	return scheduledEventTypeExec
}

func (a *execAction) Permission() string {
	return scheduledExecPermission
}

func (a *execAction) Detaches(req hubfire.FireRequest) bool {
	if req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule {
		return true
	}
	return req.Authority.DefinitionKind == hubfire.DefinitionKindScheduledEvent && scheduledExecPayloadWakes(req.Payload)
}

// Validate refuses in Stage 1: schedule authoring handlers continue to run
// authorizeScheduledExecAuthoringOpts (rate limiting, HTTP 404/403/422/429
// parity, and per-project locked quota checks), while trigger authoring refuses
// exec actions until Stage 2 addendum P8 / Stage 3 wire trigger exec quotas and
// replay-protected source rules.
func (a *execAction) Validate(_ context.Context, _ Identity, _ string, _ string) (string, error) {
	return "", errors.New("exec action authoring validation is not wired in Stage 1")
}

func unmarshalExecFirePayload(raw string) (*scheduledExecPayload, error) {
	p, err := decodeScheduledExecPayload(raw)
	if err == nil && p.AgentID == "" {
		err = newScheduledExecPayloadError("agentId")
	}
	return p, err
}

func (a *execAction) ValidatePayload(req hubfire.FireRequest) error {
	if _, err := unmarshalExecFirePayload(req.Payload); err != nil {
		// Fail closed on a stored row that no longer validates.
		slog.Warn("Scheduler: exec event payload invalid",
			"subsystem", "scheduler",
			"eventID", req.Authority.FireID,
			"projectID", req.ProjectID,
			"error", err)
		return firepayload.ErrScheduledExecPayloadInvalid
	}
	return nil
}

func (a *execAction) skipExecFire(ctx context.Context, req hubfire.FireRequest, p *scheduledExecPayload, reason, detail string) error {
	if isDryRunPreview(ctx) {
		return skipScheduledFire(reason)
	}
	if a != nil && a.srv != nil {
		auditRec := newExecFireAudit(ctx, ScheduledExecAuditSkipped, req, p)
		auditRec.Reason = detail
		a.srv.auditScheduledExec(ctx, auditRec)
	}
	var agentID string
	if p != nil {
		agentID = p.AgentID
	}
	slog.Info("Scheduler: exec event skipped",
		"subsystem", "scheduler",
		"eventID", req.Authority.FireID,
		"projectID", req.ProjectID,
		"agent_id", agentID,
		"reason", detail)
	return skipScheduledFire(reason)
}

func (a *execAction) refuseExecFire(ctx context.Context, req hubfire.FireRequest, auth FireAuthority, p *scheduledExecPayload, err error) {
	if isDryRunPreview(ctx) {
		return
	}
	if a != nil && a.srv != nil {
		auditRec := newExecFireAudit(ctx, ScheduledExecAuditRefused, req, p)
		auditRec.Reason = err.Error()
		a.srv.auditScheduledExec(ctx, auditRec)
	}
	var agentID string
	if p != nil {
		agentID = p.AgentID
	}
	slog.Warn("Scheduler: exec event refused at fire time",
		"subsystem", "scheduler",
		"eventID", req.Authority.FireID,
		"projectID", req.ProjectID,
		"agent_id", agentID,
		"principal_kind", auth.PrincipalKind,
		"principal_id", auth.PrincipalID,
		"authorization_revision", req.Authority.Attribution.AuthorizationRevision,
		"error", err)
}

func (a *execAction) Preauthorize(ctx context.Context, req hubfire.FireRequest) (*FireRefusal, error) {
	if a == nil || a.srv == nil {
		return nil, errors.New("exec action: server not configured")
	}
	p, err := unmarshalExecFirePayload(req.Payload)
	if err != nil {
		return nil, firepayload.ErrScheduledExecPayloadInvalid
	}
	if !a.srv.execSchedulesEnabled() {
		return nil, a.skipExecFire(ctx, req, p, execReasonDisabled, "experiment_off")
	}
	if req.Authority.DefinitionKind == hubfire.DefinitionKindTrigger {
		if p.Wake {
			a.refuseExecFire(ctx, req, FireAuthority{}, p, errors.New("wake is not supported for exec triggers"))
			return &FireRefusal{Reason: execReasonRefused}, nil
		}
		if req.Event == nil {
			a.refuseExecFire(ctx, req, FireAuthority{}, p, errors.New("missing trigger event"))
			return &FireRefusal{Reason: execReasonRefused}, nil
		}
		if isFirstFireAdmission(req) {
			now := time.Now().UTC()
			if maxAge, tooOld := triggerEventTooOld(0, req.Event, now); tooOld {
				ageSec := int64(now.Sub(req.Event.ReceivedAt) / time.Second)
				maxAgeSec := int64(maxAge / time.Second)
				reason := trigger.FormatEventTooOldError(ageSec, maxAgeSec)
				return nil, a.skipExecFire(ctx, req, p, reason, reason)
			}
		}
		_, replayRefusal, replayErr := a.srv.checkTriggerFireReplaySafety(ctx, req.Event)
		if replayErr != nil {
			return nil, fmt.Errorf("exec trigger fire: %w", replayErr)
		}
		if replayRefusal != nil {
			execReason := execReasonSourceNotReplayProtected
			if replayRefusal.Reason == trigger.FireReplayReasonMissingDeliveryID {
				execReason = execReasonMissingDeliveryID
			}
			a.refuseExecFire(ctx, req, FireAuthority{}, p, errors.New(execReason))
			return &FireRefusal{Reason: execReason}, nil
		}
		return nil, nil
	}
	execKind := req.Executor.Kind
	if execKind == "" {
		if ec, ok := ExecutorContextFromContext(ctx); ok {
			execKind = ec.Kind
		}
	}
	if execKind != scheduler.ExecutorKindSchedulerRetry && !req.FireAt.IsZero() && time.Since(req.FireAt) > scheduledExecMaxWindow {
		return nil, a.skipExecFire(ctx, req, p, execReasonMissedWindow, "missed_window")
	}
	return nil, nil
}

func (a *execAction) OnAuthorityRefused(ctx context.Context, req hubfire.FireRequest, err error) string {
	p, _ := unmarshalExecFirePayload(req.Payload)
	a.refuseExecFire(ctx, req, FireAuthority{}, p, err)
	return execReasonRefused
}

// authorizeExecFire authorizes a deferred exec fire immediately before
// preflight and dispatch under auth and identity: the authority and identity
// resolveRecordedAuthority returned for the fire.
//
//  1. Resolves the target strictly by the stored agentId (never agentName): it
//     must exist, not be deleted, and belong to projectID;
//  2. Requires the revision's frozen ceiling to allow agent.attach (for user
//     and agent principals alike: an agent identity is rebuilt from its current
//     role, so only the frozen ceiling keeps a revision authored without attach
//     authority from running after that role widens);
//  3. Enforces the live rule authorizeAgentTargetAction(identity, target,
//     ActionAttach);
//  4. Enforces standing: target not held and authoring agent(s) in good
//     standing (fireStanding).
//
// Any denial returns an error naming the detailed cause for audit and slog;
// the fire record persists only the generic execReasonRefused.
func (s *Server) authorizeExecFire(
	ctx context.Context,
	projectID string,
	auth FireAuthority,
	identity Identity,
	p *scheduledExecPayload,
) (*store.Agent, error) {
	if p == nil || p.AgentID == "" {
		return nil, newScheduledExecPayloadError("agentId")
	}
	target, err := s.store.GetAgent(ctx, p.AgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, errScheduledExecTargetGone
		}
		return nil, fmt.Errorf("exec target lookup: %w", err)
	}
	if target == nil || !target.DeletedAt.IsZero() || target.ProjectID != projectID {
		return nil, errScheduledExecTargetGone
	}
	if identity == nil {
		return target, fmt.Errorf("%w: no resolved identity", errScheduledAuthorityDenied)
	}
	if !EffectCeilingAllows(auth.Ceiling, scheduledExecPermission, false) {
		return target, fmt.Errorf("%w: revision ceiling does not allow %s", errScheduledAuthorityDenied, scheduledExecPermission)
	}
	if denial := s.authorizeAgentTargetAction(ctx, identity, target, ActionAttach); denial != nil {
		return target, fmt.Errorf("%w: %s", errScheduledAuthorityDenied, denial.Reason())
	}
	if err := s.fireStanding(ctx, auth, target); err != nil {
		return target, fmt.Errorf("%w: standing: %v", errScheduledAuthorityDenied, err)
	}
	return target, nil
}

func (a *execAction) Authorize(
	ctx context.Context,
	req hubfire.FireRequest,
	auth FireAuthority,
	identity Identity,
) (FireAuthorized, *FireRefusal, error) {
	if a == nil || a.srv == nil {
		return nil, nil, errors.New("exec action: server not configured")
	}
	p, err := unmarshalExecFirePayload(req.Payload)
	if err != nil {
		return nil, nil, firepayload.ErrScheduledExecPayloadInvalid
	}
	if req.Authority.DefinitionKind == hubfire.DefinitionKindTrigger && p.Wake {
		a.refuseExecFire(ctx, req, auth, p, errors.New("wake is not supported for exec triggers"))
		return nil, &FireRefusal{Reason: execReasonRefused}, nil
	}
	target, err := a.srv.authorizeExecFire(ctx, req.ProjectID, auth, identity, p)
	if err != nil {
		a.refuseExecFire(ctx, req, auth, p, err)
		return nil, &FireRefusal{Reason: execReasonRefused}, nil
	}

	// Preflight: running targets run directly; when wake is opted in on a
	// scheduled exec fire, suspended (requiring agent.lifecycle), starting,
	// or auto-suspending targets proceed to wakeExecTarget in Fire.
	// Managed runtimes, reincarnating targets, and stopped/error targets
	// always skip with "target not running".
	if isManagedAgentRuntime(target.Runtime) {
		return nil, nil, a.skipExecFire(ctx, req, p, execReasonTargetNotRunning, "managed_runtime")
	}
	if reincarnationInFlight(target) {
		return nil, nil, a.skipExecFire(ctx, req, p, execReasonTargetNotRunning, "reincarnating")
	}
	needsWake := false
	if phaseErr := validateAgentRunning(target); phaseErr != nil {
		if !p.Wake {
			return nil, nil, a.skipExecFire(ctx, req, p, execReasonTargetNotRunning, "phase_"+store.EffectiveRestingPhase(target))
		}
		autoSuspending := a.srv.isHubAutoSuspending(target) || (target.IdleSuspendClaimUntil != nil && !deletionActive(target))
		switch {
		case scheduledWakeNeedsResume(target):
			if err := a.srv.authorizeScheduledWake(ctx, auth, identity, target); err != nil {
				a.refuseExecFire(ctx, req, auth, p, err)
				return nil, &FireRefusal{Reason: execReasonRefused}, nil
			}
			needsWake = true
		case state.Phase(target.Phase) == state.PhaseStarting || autoSuspending:
			needsWake = true
		default:
			return nil, nil, a.skipExecFire(ctx, req, p, execReasonTargetNotRunning, "phase_"+store.EffectiveRestingPhase(target))
		}
	}

	var triggerCtx string
	if req.Authority.DefinitionKind == hubfire.DefinitionKindTrigger {
		built, ctxErr := buildTriggerExecContext(req, p.ContextAttributes)
		if ctxErr != nil {
			a.refuseExecFire(ctx, req, auth, p, ctxErr)
			return nil, &FireRefusal{Reason: execReasonContextInvalid}, nil
		}
		triggerCtx = built

		// Per-trigger exec fire rate cap (cap = 30 exec rows from other events per minute,
		// separate from schedule quotas and from the event-level max_fires_per_minute).
		// Count only exec rows from other events so non-exec siblings and earlier
		// exec actions of the same matched event never rate-limit later exec siblings (O-c).
		if req.Authority.DefinitionID != "" {
			excludeEventID := ""
			if req.Event != nil {
				excludeEventID = req.Event.ID
			}
			recentCount, countErr := a.srv.store.CountTriggerActionFiresSince(
				ctx,
				req.Authority.DefinitionID,
				store.TriggerActionExec,
				excludeEventID,
				time.Now().Add(-time.Minute),
				store.TriggerFireStatusSkipped,
			)
			if countErr != nil {
				return nil, nil, fmt.Errorf("exec trigger fire: count recent fires: %w", countErr)
			}
			if recentCount >= triggerExecMaxFiresPerMinute {
				return nil, nil, a.skipExecFire(ctx, req, p, execReasonRateLimit, "rate_limit")
			}
		}
	}

	return &execAuthorized{
		payload:        p,
		target:         target,
		auth:           auth,
		identity:       identity,
		needsWake:      needsWake,
		triggerContext: triggerCtx,
	}, nil, nil
}

func (a *execAction) Fire(ctx context.Context, req hubfire.FireRequest, authorized FireAuthorized) (hubfire.FireOutcome, error) {
	if a == nil || a.srv == nil {
		return hubfire.FireOutcome{}, errors.New("exec action: server not configured")
	}
	ea, ok := authorized.(*execAuthorized)
	if !ok || ea == nil || ea.payload == nil || ea.target == nil {
		return hubfire.FireOutcome{}, errors.New("exec action: missing authorized state")
	}
	return a.dispatchExecAction(ctx, req, ea)
}

func (a *execAction) dispatchExecAction(ctx context.Context, req hubfire.FireRequest, ea *execAuthorized) (hubfire.FireOutcome, error) {
	s := a.srv
	p := ea.payload
	target := ea.target
	fireID := req.Authority.FireID
	if fireID == "" {
		return hubfire.FireOutcome{}, errors.New("exec action: missing fire ID")
	}
	isTrigger := req.Authority.DefinitionKind == hubfire.DefinitionKindTrigger
	var scheduleID string
	var overlapKey string
	var sciontoolScopeID string
	if isTrigger {
		if req.Authority.DefinitionID != "" {
			actionIdx := 0
			if req.Event != nil && req.Event.Trigger != nil && req.Event.Trigger.ActionIndex >= 0 {
				actionIdx = req.Event.Trigger.ActionIndex
			}
			overlapKey = fmt.Sprintf("trigger:%s:%d", req.Authority.DefinitionID, actionIdx)
			if actionIdx == 0 {
				sciontoolScopeID = req.Authority.DefinitionID
			} else {
				// sciontool requires ScheduleID to be a valid UUID; derive a
				// deterministic per-(trigger, action_index) UUID so sibling exec
				// actions targeting the same agent do not collide on agent_overlap,
				// while repeated fires of the same action index still do (R1).
				sciontoolScopeID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(overlapKey)).String()
			}
		}
	} else if req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule {
		scheduleID = req.Authority.DefinitionID
		if scheduleID != "" {
			overlapKey = "schedule:" + scheduleID
			sciontoolScopeID = scheduleID
		}
	}

	log := slog.With("subsystem", "scheduler", "eventID", fireID, "projectID", req.ProjectID)

	if ea.needsWake {
		tracker := req.Tracked
		if tracker == nil {
			tracker = newScheduledFireTracker(s, fireID)
		}
		trackedCtx, endTracking, admitted := tracker.Admit(ctx)
		if !admitted {
			return hubfire.FireOutcome{}, errors.New(execReasonShuttingDown)
		}
		defer endTracking()
		ctx = trackedCtx
		endWakeDelivery := s.beginWakeDelivery(target.ID)
		defer endWakeDelivery()

		refreshed, wakeErr := wakeExecTarget(ctx, s, fireID, scheduleID, ea.auth, ea.identity, target, p.CaptureOutput != "")
		if wakeErr != nil {
			if scheduledFireAborted(ctx) {
				return hubfire.FireOutcome{}, errors.New(execReasonShuttingDown)
			}
			var capErr *scheduler.WakeCapacityError
			if errors.As(wakeErr, &capErr) {
				return hubfire.FireOutcome{
					Status:        hubfire.FireStatusWaiting,
					Error:         capErr.Error(),
					TargetAgentID: target.ID,
					Deferral: &hubfire.WakeDeferral{
						RuntimeBrokerID: capErr.RuntimeBrokerID,
						Reason:          store.ScheduledEventFailureReasonBrokerCapacity,
						Error:           capErr.Error(),
					},
				}, nil
			}
			var skipErr *execWakeSkipError
			if errors.As(wakeErr, &skipErr) {
				return hubfire.FireOutcome{}, a.skipExecFire(ctx, req, p, execReasonTargetNotRunning, skipErr.detail)
			}
			var refErr *execWakeRefuseError
			if errors.As(wakeErr, &refErr) {
				a.refuseExecFire(ctx, req, ea.auth, p, refErr.err)
				return hubfire.FireOutcome{
					Status:        hubfire.FireStatusRefused,
					Error:         execReasonRefused,
					TargetAgentID: target.ID,
				}, nil
			}
			return hubfire.FireOutcome{}, wakeErr
		}

		// Detach from handlerCtx's 30s deadline (which may have elapsed during
		// the 90s wake) while preserving shutdown cancellation for the
		// post-wake re-check and run admission below.
		postWakeCtx, cancelPostWake := detachKeepFireAbort(ctx)
		defer cancelPostWake()
		recheckCtx, cancelRecheck := context.WithTimeout(postWakeCtx, scheduledEventRecordTimeout)
		latest, getErr := s.store.GetAgent(recheckCtx, p.AgentID)
		if getErr != nil {
			cancelRecheck()
			if errors.Is(getErr, store.ErrNotFound) {
				a.refuseExecFire(ctx, req, ea.auth, p, errScheduledExecTargetGone)
				return hubfire.FireOutcome{
					Status:        hubfire.FireStatusRefused,
					Error:         execReasonRefused,
					TargetAgentID: target.ID,
				}, nil
			}
			return hubfire.FireOutcome{}, errors.New(execReasonDispatchFailed)
		}
		if latest == nil || !latest.DeletedAt.IsZero() || latest.ProjectID != req.ProjectID {
			cancelRecheck()
			a.refuseExecFire(ctx, req, ea.auth, p, errScheduledExecTargetGone)
			return hubfire.FireOutcome{
				Status:        hubfire.FireStatusRefused,
				Error:         execReasonRefused,
				TargetAgentID: target.ID,
			}, nil
		}
		if err := s.fireStanding(recheckCtx, ea.auth, latest); err != nil {
			cancelRecheck()
			a.refuseExecFire(ctx, req, ea.auth, p, fmt.Errorf("%w: standing: %v", errScheduledAuthorityDenied, err))
			return hubfire.FireOutcome{
				Status:        hubfire.FireStatusRefused,
				Error:         execReasonRefused,
				TargetAgentID: latest.ID,
			}, nil
		}
		cancelRecheck()
		if isManagedAgentRuntime(latest.Runtime) || reincarnationInFlight(latest) || state.Phase(latest.Phase) != state.PhaseRunning {
			return hubfire.FireOutcome{}, a.skipExecFire(ctx, req, p, execReasonTargetNotRunning, "post_wake_not_running")
		}
		if latest.RunID == "" && refreshed != nil {
			latest.RunID = refreshed.RunID
		}
		target = latest
		ea.target = latest
		ctx = postWakeCtx
	}

	// Subject policy "skip" for trigger-routed exec: acquire a persistent
	// trigger_subject_claims row before run admission. CreateScheduledExecRun
	// binds it to target.ID atomically with the run insert so it stays held
	// until FinishScheduledExecRun completes the run (P8).
	var heldClaim *store.TriggerSubjectClaim
	if isTrigger && req.Event != nil && req.Event.Trigger != nil && req.Event.Trigger.SubjectMode == store.TriggerSubjectModeSkip {
		fireSubject := req.Event.Trigger.FireSubject
		if fireSubject == "" {
			fireSubject = req.Event.Subject
		}
		claimNow := time.Now().UTC()
		claimed, existing, claimErr := s.store.ClaimTriggerSubject(
			ctx,
			req.Authority.DefinitionID,
			req.Event.Trigger.ActionIndex,
			fireSubject,
			req.Event.ID,
			fireID,
			claimNow,
			claimNow.Add(-store.TriggerSubjectAbandonedClaimTTL),
		)
		if claimErr != nil {
			log.Warn("Scheduler: exec trigger subject claim failed", "error", claimErr)
			return hubfire.FireOutcome{}, errors.New(execReasonDispatchFailed)
		}
		if existing != nil {
			return hubfire.FireOutcome{}, a.skipExecFire(ctx, req, p, execReasonSubjectBusy, "subject_busy")
		}
		heldClaim = claimed
		if heldClaim != nil {
			serverTriggerMetrics{srv: s}.RecordSubjectClaim(SubjectClaimStateActive, 1)
		}
	}
	releaseUnboundClaim := func() {
		if heldClaim == nil {
			return
		}
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
		defer cancel()
		if released, _ := s.store.ReleaseTriggerSubjectClaim(relCtx, heldClaim.ID, heldClaim.FireID, time.Now().UTC()); released {
			m := serverTriggerMetrics{srv: s}
			m.RecordSubjectClaim(SubjectClaimStateActive, -1)
			m.RecordSubjectClaim(SubjectClaimStateReleased, 1)
		}
	}

	// Admission: the replica's tracked-run bound (never waits) and the
	// shutdown gate. The slot and ownership pass to the tracker via
	// FireOutcome.AfterRecord, or are released when no tracker starts.
	if !s.execRuns.acquire(fireID) {
		releaseUnboundClaim()
		return hubfire.FireOutcome{}, a.skipExecFire(ctx, req, p, execReasonCapacity, "tracked_run_capacity")
	}
	handedOff := false
	defer func() {
		if !handedOff {
			s.execRuns.release(fireID)
		}
	}()
	workCtx, endWork, admitted := s.execRuns.work.begin()
	if !admitted {
		releaseUnboundClaim()
		log.Warn("Scheduler: exec event not started: the hub is shutting down")
		return hubfire.FireOutcome{}, errors.New(execReasonShuttingDown)
	}
	defer endWork()

	executor, _ := ExecutorContextFromContext(ctx)
	attr := req.Authority.Attribution
	now := time.Now()
	timeout := p.EffectiveTimeout()
	run := store.ScheduledExecRun{
		ProjectID:               req.ProjectID,
		ScheduleID:              scheduleID,
		OverlapKey:              overlapKey,
		TargetAgentID:           target.ID,
		InitiatorPrincipalKind:  attr.InitiatorPrincipalKind,
		InitiatorPrincipalID:    attr.InitiatorPrincipalID,
		InitiatorCredentialKind: attr.InitiatorCredentialKind,
		InitiatorCredentialID:   attr.InitiatorCredentialID,
		AuthorizationRevision:   attr.AuthorizationRevision,
		ExecutorKind:            executor.Kind,
		ExecutorID:              executor.ID,
		CommandSHA256:           agentcontrol.ExecArgvDigest(p.Command),
		Argc:                    len(p.Command),
		TimeoutSeconds:          timeout,
		StartedAt:               now,
		NotAfter:                now.Add(execSeamDuration(&scheduledExecNotAfter)),
		LeaseUntil:              now.Add(time.Duration(timeout)*time.Second + execSeamDuration(&firepayload.ScheduledExecLeaseGrace)),
		Outcome:                 store.ScheduledExecOutcomeStarting,
		CaptureMode:             p.CaptureOutput,
		Runtime:                 target.Runtime,
		LaunchID:                target.RunID,
	}
	if isTrigger {
		run.FireID = fireID
		run.ExpectedFireAttempts = req.FireAttempts
	} else {
		run.EventID = fireID
	}
	// Q2 binding action-time M1/D2 re-check (ptone/scion#10466): for
	// agent-recorded System One triggers, verify authority in the same tx as
	// CreateScheduledExecRun so revocation rolls back with zero effect.
	var createRunErr error
	if isTrigger && (attr.InitiatorPrincipalKind == store.DelegationPrincipalAgent || attr.InitiatorCredentialKind == store.InitiatorCredentialKindAgent) {
		createRunErr = s.store.WithTx(ctx, func(tx store.Store) error {
			refused, rErr := s.recheckActionSystemOneAuthority(ctx, tx, req)
			if rErr != nil {
				return rErr
			}
			if refused {
				return errActionRecordedAuthorityRefused
			}
			return tx.CreateScheduledExecRun(ctx, &run)
		})
	} else {
		createRunErr = s.store.CreateScheduledExecRun(ctx, &run)
	}
	if createRunErr != nil {
		releaseUnboundClaim()
		if errors.Is(createRunErr, errActionRecordedAuthorityRefused) {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusRefused,
				Error:  trigger.ErrFireRecordedAuthorityRefused,
			}, nil
		}
		if errors.Is(createRunErr, store.ErrScheduledExecOverlap) {
			return hubfire.FireOutcome{}, a.skipExecFire(ctx, req, p, execReasonOverlap, "db_overlap_lease")
		}
		if errors.Is(createRunErr, store.ErrScheduledExecEventClosed) {
			// Unadmitted-event recovery, shutdown, or stale-attempt N10 fence
			// already closed this event/fire; send nothing, do not overwrite
			// the recorded outcome, and report content-free LeaseLost rather
			// than a false Fired (ptone/scion#8210, ptone/scion#10778).
			log.Warn("Scheduler: exec event already closed before run admission; nothing started")
			return hubfire.FireOutcome{
				Status:        hubfire.FireStatusLeaseLost,
				ResultRef:     fireID,
				TargetAgentID: target.ID,
				Detached:      true,
			}, nil
		}
		// Nothing was sent. An existing run means this event was admitted
		// before: it is never started again.
		log.Error("Scheduler: exec run record not written; nothing started", "error", createRunErr)
		return hubfire.FireOutcome{}, errors.New(execReasonDispatchFailed)
	}
	s.auditScheduledExec(ctx, newExecFireAudit(ctx, ScheduledExecAuditAdmit, req, p))
	scheduledExecFireStage(scheduledExecStageAdmitted, fireID)

	// From here on the run row exists, so another replica's sweeper may
	// record the outcome at any moment. Every outcome is therefore recorded
	// here through the run's compare-and-set, with the owning event/fire in
	// the same transaction, and Detached: true tells the caller to write
	// nothing after Fire so a recorded outcome is never overwritten
	// (R1, ptone/scion#7883, em-2 invariant (b)).
	terminal := func(outcome string, res *agentcontrol.ExecResult, eventStatus, reason string, fireStatus hubfire.FireStatus) (hubfire.FireOutcome, error) {
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
		defer cancel()
		if _, err := s.finishScheduledExecRun(recordCtx, run, outcome, res, eventStatus, reason); err != nil {
			// The run stays unfinished; the sweeper resolves it.
			log.Warn("Scheduler: exec run outcome not recorded at fire; left to the sweeper", "error", err)
		}
		return hubfire.FireOutcome{
			Status:        fireStatus,
			Error:         reason,
			ResultRef:     fireID,
			TargetAgentID: target.ID,
			Detached:      true,
		}, nil
	}
	skipRun := func(reason, detail string) (hubfire.FireOutcome, error) {
		_ = a.skipExecFire(ctx, req, p, reason, detail)
		return terminal(store.ScheduledExecOutcomeSkipped, nil, store.ScheduledEventSkipped, reason, hubfire.FireStatusSkipped)
	}
	failRun := func(reason string) (hubfire.FireOutcome, error) {
		return terminal(store.ScheduledExecOutcomeError, nil, store.ScheduledEventFailed, reason, hubfire.FireStatusFailed)
	}
	track := func() (hubfire.FireOutcome, error) {
		handedOff = true
		return hubfire.FireOutcome{
			Status:        hubfire.FireStatusFired,
			ResultRef:     fireID,
			TargetAgentID: target.ID,
			AfterRecord:   func(context.Context) { s.trackScheduledExecRun(run) },
			Detached:      true,
		}, nil
	}

	// Dispatch guard (P3-R1): a fire delayed after the insert must not
	// start a run that recovery has already finished, or whose frozen
	// start deadline has passed. A pause between this check and the send
	// cannot start it late either: exec-start carries the frozen
	// not_after, and sciontool refuses a start received after not_after +
	// tolerance, which is also when recovery treats it as absent.
	checkCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
	current, checkErr := s.store.GetScheduledExecRun(checkCtx, fireID)
	cancelCheck()
	switch {
	case checkErr != nil:
		log.Warn("Scheduler: exec run not re-read before dispatch; nothing sent", "error", checkErr)
		return failRun(execReasonDispatchFailed)
	case current.FinishedAt != nil:
		log.Warn("Scheduler: exec run already finished before dispatch; nothing sent", "outcome", current.Outcome)
		fireStatus, errReason := scheduledExecOutcomeToFireStatus(current.Outcome)
		if errReason == "" {
			reasonCtx, cancelReason := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
			if isTrigger {
				if tf, gErr := s.store.GetTriggerFire(reasonCtx, fireID); gErr == nil && tf != nil {
					errReason = tf.Error
				}
			} else {
				if ev, gErr := s.store.GetScheduledEvent(reasonCtx, fireID); gErr == nil && ev != nil {
					errReason = ev.Error
				}
			}
			cancelReason()
		}
		return hubfire.FireOutcome{
			Status:        fireStatus,
			Error:         errReason,
			ResultRef:     fireID,
			TargetAgentID: target.ID,
			Detached:      true,
		}, nil
	case time.Now().After(run.NotAfter):
		log.Warn("Scheduler: exec run start deadline passed before dispatch; nothing sent")
		return failRun(execReasonStartExpired)
	}
	scheduledExecFireStage(scheduledExecStageChecked, fireID)

	// One exec-start attempt, with the frozen deadline. It runs past the
	// fire handler's deadline on the call's own timeout, and is cancelled
	// only when the shutdown gives up waiting (workCtx); an ambiguous
	// result is only ever polled.
	startCtx, cancelStart := context.WithCancel(context.WithoutCancel(ctx))
	stopStart := context.AfterFunc(workCtx, cancelStart)
	res, startErr := s.StartAgentExecRun(startCtx, execOwnerScheduled, target.ID, target.RunID, agentcontrol.ExecStartRequest{
		RunID:          fireID,
		ScheduleID:     sciontoolScopeID,
		Argv:           p.Command,
		TimeoutS:       timeout,
		NotAfterUnixMS: run.NotAfter.UnixMilli(),
		Capture:        p.CaptureOutput,
		TriggerContext: ea.triggerContext,
	})
	stopStart()
	cancelStart()
	scheduledExecFireStage(scheduledExecStageStarted, fireID)

	if startErr != nil {
		switch {
		case errors.Is(startErr, ErrExecSchedulesDisabled):
			return skipRun(execReasonDisabled, "experiment_off_at_start")
		case errors.Is(startErr, errExecCaptureUnsupported):
			return failRun(execReasonCaptureUnsupported)
		case errors.Is(startErr, ErrAgentExecContextUnsupported):
			return failRun(execReasonContextUnsupported)
		case errors.Is(startErr, router.ErrNoSession), errors.Is(startErr, ErrAgentControlNotAdvertised),
			errors.Is(startErr, ErrAgentExecLaunchChanged), errors.Is(startErr, store.ErrNotFound):
			return skipRun(execReasonUnavailable, "executor_unavailable")
		case isExecFieldError(startErr):
			return failRun(firepayload.ErrScheduledExecPayloadInvalid.Error())
		case errors.Is(startErr, agentcontrol.ErrExecSchema):
			log.Warn("Scheduler: exec-start answer outside the schema", "error", startErr)
			return failRun(execReasonDispatchFailed)
		default:
			// Timeout or transport error after the send: the run may have
			// started. Never resend; the tracker resolves it.
			log.Warn("Scheduler: exec-start result unknown; tracking the run", "error", startErr)
			return track()
		}
	}

	switch res.Status {
	case http.StatusAccepted, http.StatusOK:
		if res.Finished() {
			// For a capture run, a finished exec-start answer (200 replay)
			// never carries output; hand off to the tracker so exec-status
			// fetches outcome plus output before the CAS runs. start_failed
			// has no output and still finishes immediately.
			if run.CaptureMode != "" && res.Outcome != agentcontrol.ExecOutcomeStartFailed {
				return track()
			}
			// start_failed at 202, or a replay of a finished non-capture run.
			outcome, status, reason := scheduledExecFinalOutcome(res, timeout)
			fireStatus := hubfire.FireStatusFired
			if status == store.ScheduledEventFailed {
				fireStatus = hubfire.FireStatusFailed
			}
			return terminal(outcome, &res, status, reason, fireStatus)
		}
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
		if changed, err := s.store.MarkScheduledExecRunRunning(recordCtx, fireID); err != nil {
			slog.Warn("Scheduler: failed to mark scheduled exec run running",
				"eventID", fireID, "scheduleID", scheduleID, "error", err)
		} else if changed {
			run.Outcome = store.ScheduledExecOutcomeRunning
		}
		cancel()
		return track()
	case http.StatusConflict:
		switch res.Outcome {
		case agentcontrol.ExecOutcomeOverlap:
			return skipRun(execReasonOverlap, "agent_overlap")
		case agentcontrol.ExecOutcomeBusy:
			return skipRun(execReasonCapacity, "agent_busy")
		default: // mismatch
			return failRun(execReasonDispatchFailed)
		}
	case http.StatusRequestTimeout:
		return failRun(execReasonStartExpired)
	default: // 400
		return failRun(firepayload.ErrScheduledExecPayloadInvalid.Error())
	}
}

// execWakeSkipError indicates that a wake attempt found the target in a
// non-wakeable phase (e.g. stopped after settling an idle-suspend) and should
// record a skip rather than a failure.
type execWakeSkipError struct {
	detail string
}

func (e *execWakeSkipError) Error() string { return execReasonTargetNotRunning }

// execWakeRefuseError indicates that an authorization or standing check
// refused the wake (e.g. after settling an in-flight idle-suspend).
type execWakeRefuseError struct {
	err error
}

func (e *execWakeRefuseError) Error() string { return e.err.Error() }
func (e *execWakeRefuseError) Unwrap() error { return e.err }

// scheduledExecTargetState maps a refreshed agent row to a Conduit readiness
// polling state for scheduled exec. Unlike command runs, scheduled exec does
// not wait for LLM harness readiness (ActivityInitializing -> Idle): as soon
// as Phase == running with a non-empty RunID and a matching Conduit session
// advertising exec-start/exec-status, the target is ready.
func scheduledExecTargetState(agent *store.Agent) conduitExecTargetState {
	if agent == nil || !agent.DeletedAt.IsZero() || isManagedAgentRuntime(agent.Runtime) || reincarnationInFlight(agent) {
		return conduitExecTargetStopped
	}
	switch state.Phase(agent.Phase) {
	case state.PhaseRunning:
		return conduitExecTargetReady
	case state.PhaseStarting, state.PhaseProvisioning, state.PhaseSuspended:
		return conduitExecTargetStarting
	default:
		return conduitExecTargetStopped
	}
}

// isScheduledExecStartInProgress reports whether a startAgentCore error
// indicates another start of agentID is already in progress elsewhere.
func isScheduledExecStartInProgress(ctx context.Context, s *Server, agentID string, err error) bool {
	if err == nil {
		return false
	}
	var held *store.ClaimHeldError
	if errors.As(err, &held) && held.Kind != store.StartClaimStop {
		return true
	}
	if errors.Is(err, ErrLaunchInFlight) {
		return true
	}
	if errors.Is(err, errStartingWrite) && errors.Is(err, store.ErrPhaseMismatch) {
		if fresh, gerr := s.store.GetAgent(ctx, agentID); gerr == nil && fresh != nil {
			p := state.Phase(fresh.Phase)
			return p == state.PhaseStarting || p == state.PhaseRunning
		}
	}
	return false
}

// wakeExecTarget resumes a suspended target (or awaits an in-progress start /
// settling idle-suspend) and waits for its new incarnation's Conduit session to
// advertise exec-start, exec-status, and (when requireCapture is true)
// exec_capture.v1, all within scheduledWakeBudget (ptone/scion#7887).
//
// It returns the refreshed *store.Agent carrying the post-wake RunID, or an
// error:
//   - *scheduler.WakeCapacityError when broker capacity (max_agents_per_broker)
//     blocks the resume (deferred onto WakeRetryManager under D2);
//   - *execWakeSkipError when the target settled into a non-wakeable phase;
//   - *execWakeRefuseError when post-settle wake authorization or standing fails;
//   - a generic execReason* error for wake/Conduit failure or shutdown.
func wakeExecTarget(
	ctx context.Context,
	s *Server,
	fireID, scheduleID string,
	auth FireAuthority,
	identity Identity,
	target *store.Agent,
	requireCapture bool,
) (*store.Agent, error) {
	detached, cancelDetached := detachKeepFireAbort(ctx)
	defer cancelDetached()
	deadline := time.Now().Add(scheduledWakeBudget)
	wakeCtx, cancel := context.WithDeadline(detached, deadline)
	defer cancel()
	wakeCtx = withWakeResumeCause(wakeCtx, WakeResumeCause{Kind: "a scheduled exec"})

	// Step 1: settle any in-flight hub auto-suspend before attempting resume.
	if s.isHubAutoSuspending(target) || (target.IdleSuspendClaimUntil != nil && !deletionActive(target) && !reincarnationInFlight(target)) {
		if err := s.waitForHubAutoSuspendToSettle(wakeCtx, target); err != nil {
			if scheduledFireAborted(ctx) {
				return nil, errors.New(execReasonShuttingDown)
			}
			slog.Warn("Scheduler: scheduled exec target did not finish suspending in time",
				"eventID", fireID, "scheduleID", scheduleID, "agent_id", target.ID, "error", err)
			return nil, errors.New(execReasonWakeTimeout)
		}
		if !target.DeletedAt.IsZero() || isManagedAgentRuntime(target.Runtime) || reincarnationInFlight(target) {
			return nil, &execWakeSkipError{detail: "post_settle_not_running"}
		}
		if err := s.fireStanding(wakeCtx, auth, target); err != nil {
			return nil, &execWakeRefuseError{err: fmt.Errorf("%w: standing: %v", errScheduledAuthorityDenied, err)}
		}
		if scheduledWakeNeedsResume(target) {
			if err := s.authorizeScheduledWake(wakeCtx, auth, identity, target); err != nil {
				return nil, &execWakeRefuseError{err: err}
			}
		} else if state.Phase(target.Phase) != state.PhaseRunning && state.Phase(target.Phase) != state.PhaseStarting {
			return nil, &execWakeSkipError{detail: "phase_" + store.EffectiveRestingPhase(target)}
		}
	}

	// Step 2: resume if suspended.
	if scheduledWakeNeedsResume(target) {
		startErr := s.startAgentCore(wakeCtx, target, StartOpts{
			Kind:               store.StartClaimWake,
			Resume:             true,
			KeepCallerDeadline: true,
			SyncDispatchBound:  true,
		})
		if startErr != nil {
			if scheduledFireAborted(ctx) {
				return nil, errors.New(execReasonShuttingDown)
			}
			var quotaErr *startQuotaError
			if errors.As(startErr, &quotaErr) && errors.Is(startErr, store.ErrQuotaExceeded) {
				message, details := quotaRefusal(store.LimitMaxAgentsPerBroker, startErr)
				brokerID, _ := details["runtimeBrokerId"].(string)
				if brokerID == "" {
					brokerID = target.RuntimeBrokerID
				}
				count, _ := details["count"].(int)
				limit, _ := details["limit"].(int)
				return nil, &scheduler.WakeCapacityError{
					AgentSlug:       target.Slug,
					RuntimeBrokerID: brokerID,
					Count:           count,
					Limit:           limit,
					Code:            ErrCodeQuotaExceeded,
					Message:         message,
				}
			}
			if !isScheduledExecStartInProgress(wakeCtx, s, target.ID, startErr) {
				slog.Warn("Scheduler: scheduled exec wake resume failed",
					"eventID", fireID, "scheduleID", scheduleID, "agent_id", target.ID, "error", startErr)
				return nil, errors.New(execReasonWakeFailed)
			}
			slog.Info("Scheduler: scheduled exec target already starting; waiting for Conduit readiness",
				"eventID", fireID, "scheduleID", scheduleID, "agent_id", target.ID)
		}
	} else if state.Phase(target.Phase) == state.PhaseStarting {
		slog.Info("Scheduler: scheduled exec target is already starting; waiting for Conduit readiness",
			"eventID", fireID, "scheduleID", scheduleID, "agent_id", target.ID)
	}

	// Step 3: wait for the target's Conduit session on the new incarnation to
	// advertise exec-start, exec-status, and any required features.
	var requiredFeatures []string
	if requireCapture {
		requiredFeatures = []string{agentcontrol.FeatureExecCapture}
	}
	refreshed, _, failReason := waitForConduitExecReadyWith(wakeCtx, s, target.ID, deadline, requiredFeatures, scheduledExecTargetState)
	if scheduledFireAborted(ctx) {
		return nil, errors.New(execReasonShuttingDown)
	}
	switch failReason {
	case "":
		if refreshed == nil {
			return nil, errors.New(execReasonWakeTimeout)
		}
		return refreshed, nil
	case "wake_timeout":
		return nil, errors.New(execReasonWakeTimeout)
	case "feature_unsupported:" + agentcontrol.FeatureExecCapture:
		return nil, errors.New(execReasonCaptureUnsupported)
	case "exec_unsupported":
		return nil, errors.New(execReasonUnavailable)
	case "container_stopped", "container_changed":
		return nil, errors.New(execReasonWakeStopped)
	default:
		return nil, errors.New(execReasonWakeFailed)
	}
}
