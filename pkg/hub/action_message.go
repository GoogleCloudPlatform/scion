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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sessionstall"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Message action offline policy constants (Stage 2 §6.1, ptone/scion#10795).
const (
	MessageOfflineSkip  = "skip"
	MessageOfflineQueue = "queue"
	MessageOfflineStart = "start"
)

// messageAction implements FireAction and FirePayloadValidator for deferred
// "message" fires dispatched to agents through the AgentDispatcher.
//
// Each fire runs under the recorded authorization revision: payload validation
// runs first, recorded authority is resolved by fireAction before Authorize is
// entered, and Authorize resolves the target agent, checks live send
// authorization through authorizeAgentMessage (isSystemPlane=false), enforces
// standing, gates in-flight reincarnations, and authorizes explicit wake
// requests before Fire executes any wake or delivery.
type messageAction struct {
	srv *Server
}

func (*messageAction) OwnsBeforeDelivery() bool { return true }

type messageAuthorized struct {
	payload      MessageEventPayload
	agent        *store.Agent
	auth         FireAuthority
	autoWake     bool
	wake         bool
	SelfDelivery bool
	Delegated    bool
	offlineStart bool
	dispatchAuth *dispatchAgentAuthorized
}

// isOfflineStartTarget reports whether agent qualifies for offline: start
// fallback (ptone/scion#10795): only when the target is absent (nil or
// soft-deleted) or in the stopped phase (never when suspended or under an
// active idle-suspend claim, where wake semantics remain unchanged).
func isOfflineStartTarget(agent *store.Agent) bool {
	if agent == nil || !agent.DeletedAt.IsZero() {
		return true
	}
	if agent.IdleSuspendClaimActive {
		return false
	}
	return state.Phase(store.EffectiveRestingPhase(agent)) == state.PhaseStopped
}

func marshalOfflineStartDispatchPayload(payload MessageEventPayload, target *store.Agent) ([]byte, error) {
	agentName := payload.AgentName
	if target != nil && target.Slug != "" {
		agentName = target.Slug
	}
	// Forward the stored, authoring-resolved AgentRole/AgentRoleSource verbatim
	// into the wire JSON for dispatchAgentAction.Authorize at fire time.
	return json.Marshal(struct {
		AgentName       string   `json:"agentName,omitempty"`
		Template        string   `json:"template"`
		Task            string   `json:"task,omitempty"`
		GithubToken     string   `json:"githubToken,omitempty"`
		AgentRole       string   `json:"agentRole,omitempty"`
		AgentRoleSource string   `json:"agentRoleSource,omitempty"`
		NoAuth          bool     `json:"noAuth,omitempty"`
		UntrustedVars   []string `json:"untrustedVars,omitempty"`
	}{
		AgentName:       agentName,
		Template:        payload.Template,
		Task:            payload.Message,
		GithubToken:     payload.GithubToken,
		AgentRole:       payload.AgentRole,
		AgentRoleSource: payload.AgentRoleSource,
		NoAuth:          payload.NoAuth,
		UntrustedVars:   payload.UntrustedVars,
	})
}

func (a *messageAction) authorizeOfflineStart(
	ctx context.Context,
	req hubfire.FireRequest,
	auth FireAuthority,
	identity Identity,
	payload MessageEventPayload,
	target *store.Agent,
) (FireAuthorized, *FireRefusal, error) {
	if strings.TrimSpace(payload.Template) == "" {
		return nil, &FireRefusal{Reason: "dispatch_agent refused"}, nil
	}
	rawDispatch, err := marshalOfflineStartDispatchPayload(payload, target)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal offline start dispatch payload: %w", err)
	}
	dispatchReq := req
	dispatchReq.ActionType = store.TriggerActionDispatchAgent
	dispatchReq.Payload = string(rawDispatch)

	dispatchAct := &dispatchAgentAction{srv: a.srv}
	if preRefusal, preErr := dispatchAct.Preauthorize(ctx, dispatchReq); preErr != nil || preRefusal != nil {
		return nil, preRefusal, preErr
	}
	authorized, refusal, err := dispatchAct.Authorize(ctx, dispatchReq, auth, identity)
	if err != nil || refusal != nil {
		return nil, refusal, err
	}
	da, ok := authorized.(*dispatchAgentAuthorized)
	if !ok || da == nil {
		return nil, nil, errors.New("message offline start: missing dispatch_agent authorized state")
	}
	return &messageAuthorized{
		payload:      payload,
		agent:        target,
		auth:         auth,
		offlineStart: true,
		dispatchAuth: da,
	}, nil, nil
}

// scheduledMessageSelfDelivery classifies a deferred message fire as
// self-delivery strictly via its RECORDED principal (never the scheduler
// identity, CreatedBy history, or payload contents; CLI-SH §3.7,
// ptone/scion#9950).
func scheduledMessageSelfDelivery(auth FireAuthority, identity Identity, target *store.Agent) bool {
	if target == nil || target.ID == "" {
		return false
	}
	if auth.PrincipalKind != store.DelegationPrincipalAgent || auth.PrincipalID == "" {
		return false
	}
	if identity == nil || isDelegatedAgentIdentity(identity) {
		return false
	}
	agentIdent, ok := identity.(AgentIdentity)
	if !ok || agentIdent.ID() != auth.PrincipalID {
		return false
	}
	return messaging.IsSelfDelivery(
		messaging.AgentPrincipalRef(auth.PrincipalID),
		messaging.AgentPrincipalRef(target.ID),
		false,
	)
}

func (a *messageAction) Type() string {
	return "message"
}

func (a *messageAction) Permission() string {
	return scheduledMessagePermission
}

func (a *messageAction) Detaches(req hubfire.FireRequest) bool {
	if req.NoWake {
		return false
	}
	if scheduledPayloadWakes(req.Payload) {
		return true
	}
	if a == nil || a.srv == nil || !a.srv.experimentEnabled(experiments.IdleSuspend) {
		return false
	}
	// When lifecycle.idle_suspend is enabled, a wake:false message can still
	// enter the detached wake path via hub auto-wake (at Authorize time or
	// mid-dispatch via withSyncAutoWakeHook). Claim provisional "firing"
	// status so shutdown abandonment cannot leave an undelivered fire "fired".
	_, err := unmarshalMessageFirePayload(req.Payload)
	return err == nil
}

// Validate runs the shared HTTP-free message authoring target rule in strict
// trigger mode (Stage 1 §5.3, rev 8.24 / rev 8.32): unresolved or unreadable
// targets return 404 (masked identically to nonexistent), cross-project
// targets are audited, and the returned payload carries authoritative AgentID
// and display AgentName.
func (a *messageAction) Validate(ctx context.Context, caller Identity, projectID string, payload string) (string, error) {
	if a == nil || a.srv == nil {
		return "", errors.New("message action: server not configured")
	}
	return a.srv.validateMessageAuthoringTarget(ctx, caller, projectID, messageAuthoringCallerTrigger, payload, "", "")
}

func (a *messageAction) ValidatePayload(req hubfire.FireRequest) error {
	payload, err := unmarshalMessageFirePayload(req.Payload)
	if err != nil {
		return err
	}

	// Log staleness for fires that ran late (e.g. after server downtime).
	staleness := time.Since(req.FireAt)
	if !req.FireAt.IsZero() && staleness > 1*time.Minute {
		slog.Warn("Scheduler: firing stale message event",
			"eventID", req.Authority.FireID,
			"agentName", payload.AgentName,
			"agent_id", payload.AgentID,
			"scheduledFor", req.FireAt.UTC().Format(time.RFC3339),
			"staleness", staleness.Truncate(time.Second).String())
	}

	if payload.AgentID == "" && (payload.AgentName == "" || req.ProjectID == "") {
		return fmt.Errorf("message payload must include agentId or agentName")
	}
	return nil
}

func unmarshalMessageFirePayload(raw string) (MessageEventPayload, error) {
	var payload MessageEventPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return MessageEventPayload{}, fmt.Errorf("invalid message payload: %w", err)
	}
	if payload.Message == "" {
		return MessageEventPayload{}, fmt.Errorf("message payload is empty")
	}
	return payload, nil
}

func (a *messageAction) Authorize(
	ctx context.Context,
	req hubfire.FireRequest,
	auth FireAuthority,
	identity Identity,
) (FireAuthorized, *FireRefusal, error) {
	if a == nil || a.srv == nil {
		return nil, nil, errors.New("message action: server not configured")
	}
	s := a.srv
	payload, err := unmarshalMessageFirePayload(req.Payload)
	if err != nil {
		return nil, nil, err
	}
	if payload.AgentID == "" && (payload.AgentName == "" || req.ProjectID == "") {
		return nil, nil, fmt.Errorf("message payload must include agentId or agentName")
	}

	targetName := payload.AgentName
	if targetName == "" {
		targetName = payload.AgentID
	}
	fireID := req.Authority.FireID

	isOfflineStart := isDispatchedEventFire(req) && payload.Offline == MessageOfflineStart

	var agent *store.Agent
	if payload.AgentID != "" {
		agent, err = s.store.GetAgent(ctx, payload.AgentID)
		if isOfflineStart && payload.AgentName != "" && req.ProjectID != "" &&
			((err != nil && errors.Is(err, store.ErrNotFound)) ||
				(err == nil && (agent == nil || !agent.DeletedAt.IsZero()))) {
			// Bound agent ID is absent or soft-deleted (ptone/scion#10795 R5):
			// re-resolve by slug in the trigger's project before starting so a
			// running agent with that slug (e.g. started by an earlier event)
			// receives the message instead of colliding on name.
			agent, err = s.store.GetAgentBySlug(ctx, req.ProjectID, payload.AgentName)
		}
	} else {
		agent, err = s.store.GetAgentBySlug(ctx, req.ProjectID, payload.AgentName)
	}
	if err != nil {
		if isOfflineStart && errors.Is(err, store.ErrNotFound) {
			return a.authorizeOfflineStart(ctx, req, auth, identity, payload, nil)
		}
		// The returned refusal text is persisted on the fire record, which
		// project readers can see. A missing target, a lookup failure, and an
		// authorization refusal below all record errScheduledMessageRefused;
		// the specific cause is logged here.
		if !isDryRunPreview(ctx) {
			if errors.Is(err, store.ErrNotFound) {
				slog.Warn("Scheduler: target agent no longer exists",
					"eventID", fireID,
					"agentName", payload.AgentName,
					"agent_id", payload.AgentID,
					"projectID", req.ProjectID,
					"cause", "target agent deleted")
			} else {
				slog.Warn("Scheduler: target agent lookup failed",
					"eventID", fireID,
					"agentName", targetName,
					"projectID", req.ProjectID,
					"error", err)
			}
		}
		return nil, &FireRefusal{Reason: errScheduledMessageRefused.Error()}, nil
	}
	if agent == nil || !agent.DeletedAt.IsZero() {
		if isOfflineStart {
			return a.authorizeOfflineStart(ctx, req, auth, identity, payload, nil)
		}
		if !isDryRunPreview(ctx) {
			slog.Warn("Scheduler: target agent no longer exists",
				"eventID", fireID,
				"agentName", payload.AgentName,
				"agent_id", payload.AgentID,
				"projectID", req.ProjectID,
				"cause", "target agent deleted")
		}
		return nil, &FireRefusal{Reason: errScheduledMessageRefused.Error()}, nil
	}

	// ---- Fire-time authorization ----
	// Authorize the send for the revision's identity through the production
	// choke point (authorizeAgentMessage, isSystemPlane=false). No external
	// effect occurs on denial.
	if authErr := s.authorizeMessageFire(ctx, req.ProjectID, auth, identity, agent); authErr != nil {
		if !isDryRunPreview(ctx) {
			slog.Warn("Scheduler: scheduled message refused at fire time",
				"eventID", fireID,
				"agent_id", agent.ID,
				"projectID", req.ProjectID,
				"principal_kind", auth.PrincipalKind,
				"principal_id", auth.PrincipalID,
				"authorization_revision", auth.Revision,
				"error", authErr)
		}
		return nil, &FireRefusal{Reason: errScheduledMessageRefused.Error()}, nil
	}
	if err := s.fireStanding(ctx, auth, agent); err != nil {
		return nil, &FireRefusal{Reason: err.Error()}, nil
	}

	// Shell execution containers cannot receive messages (ptone/scion#8812 §3.4 S5).
	if isShellAgent(agent) {
		return nil, &FireRefusal{Reason: shellAgentNotMessageableError(agent).Message}, nil
	}

	// Migration gate (design agent-reincarnate §3.7, R3 p2a-r1 review).
	// O-a (p2a-r2 review): checked AFTER send authorization and standing, not
	// before — a denied caller must learn nothing about the recipient's
	// migration state — and BEFORE wake authorization so an in-flight
	// reincarnation fails loudly rather than entering wake permission or
	// resume handling.
	if reincarnationInFlight(agent) {
		return nil, nil, fmt.Errorf("target agent is reincarnating")
	}

	// Offline start fallback (ptone/scion#10795): applies ONLY when the target
	// is stopped or absent. A suspended target falls through to wake unchanged.
	if isOfflineStart && isOfflineStartTarget(agent) {
		return a.authorizeOfflineStart(ctx, req, auth, identity, payload, agent)
	}

	// Wake (ptone/scion#7734): after authorization, standing, and the migration
	// gate, so a refused or migrating fire resumes nothing. A target the hub
	// suspended (ptone/scion#7826) wakes without the payload's wake flag and
	// without the wake permission: the send authorization above suffices.
	// When req.NoWake is set (e.g. failure notifications, Stage 2 §10), all
	// wake paths are suppressed.
	autoWake := !req.NoWake && s.autoWakeModeOf(agent) != autoWakeNone
	wake := !req.NoWake && (payload.Wake || autoWake)
	if wake && !autoWake {
		if wakeErr := s.authorizeScheduledWake(ctx, auth, identity, agent); wakeErr != nil {
			if !isDryRunPreview(ctx) {
				slog.Warn("Scheduler: scheduled message wake refused at fire time",
					"eventID", fireID,
					"agent_id", agent.ID,
					"projectID", req.ProjectID,
					"principal_kind", auth.PrincipalKind,
					"principal_id", auth.PrincipalID,
					"authorization_revision", auth.Revision,
					"error", wakeErr)
			}
			return nil, &FireRefusal{Reason: errScheduledMessageRefused.Error()}, nil
		}
	}

	return &messageAuthorized{
		payload:  payload,
		agent:    agent,
		auth:     auth,
		autoWake: autoWake,
		wake:     wake,
		// Scheduled self-delivery: classification exposed for R4; no policy
		// gate exists to skip on this path.
		SelfDelivery: scheduledMessageSelfDelivery(auth, identity, agent),
		Delegated:    identity != nil && isDelegatedAgentIdentity(identity),
	}, nil, nil
}

// revalidateHeldScheduledMessageAuthority re-checks a held deferred message's
// standing, recorded authority, and live message authorization before re-drive.
// Kept in action_message.go with source-neutral arguments so neither
// resolveRecordedAuthority/fireStanding nor store.ScheduledEvent leak across
// the fire-core boundary (§16.4).
func (s *Server) revalidateHeldScheduledMessageAuthority(
	ctx context.Context,
	projectID string,
	rec hubfire.RecordedAuthority,
	createdBy string,
	target *store.Agent,
) (bool, error) {
	standingAuth := FireAuthority{
		ProjectID:      projectID,
		Recorded:       rec,
		historyCreator: createdBy,
	}
	if err := s.fireStanding(ctx, standingAuth, target); err != nil {
		if errors.Is(err, errScheduledMessageRefused) {
			// Probe whether target hold or authoring agent standing lookup had a
			// transient store error (R3) vs a definite standing refusal.
			if _, herr := s.agentHeld(ctx, target.ID); herr != nil {
				return false, fmt.Errorf("scheduled target hold lookup: %w", herr)
			}
			var authors []string
			if init := s.scheduledInitiator(rec.Attribution); !init.LegacyUnknown &&
				init.PrincipalKind == store.DelegationPrincipalAgent && init.PrincipalID != "" {
				authors = append(authors, init.PrincipalID)
			}
			if createdBy != "" {
				authors = append(authors, createdBy)
			}
			for _, id := range authors {
				creator, gerr := s.store.GetAgent(ctx, id)
				if gerr != nil && !errors.Is(gerr, store.ErrNotFound) {
					return false, fmt.Errorf("scheduled author lookup: %w", gerr)
				}
				if creator != nil {
					if serr := s.agentStanding(ctx, creator.ID); serr != nil && !errors.Is(serr, authz.ErrAgentNotInStanding) {
						return false, fmt.Errorf("scheduled author standing lookup: %w", serr)
					}
				}
			}
		}
		return false, nil
	}

	auth, identity, err := s.resolveRecordedAuthority(
		withFireHistoryCreator(ctx, createdBy),
		rec,
		projectID,
		scheduledMessagePermission,
	)
	if err != nil {
		if errors.Is(err, errScheduledAuthorityDenied) || errors.Is(err, errScheduledAuthorityUnrecorded) {
			return false, nil
		}
		return false, fmt.Errorf("scheduled authority lookup: %w", err)
	}
	// Pre-check transient lookup faults on identity -> target before
	// authorizeMessageFire evaluates policy.
	allowed, terr := s.revalidateIdentityToAgent(ctx, identity, target)
	if terr != nil {
		return false, terr
	}
	if !allowed {
		return false, nil
	}
	if err := s.authorizeMessageFire(ctx, projectID, auth, identity, target); err != nil {
		return false, nil
	}
	return true, nil
}

func (a *messageAction) Fire(ctx context.Context, req hubfire.FireRequest, authorized FireAuthorized) (hubfire.FireOutcome, error) {
	if a == nil || a.srv == nil {
		return hubfire.FireOutcome{}, errors.New("message action: server not configured")
	}
	ma, ok := authorized.(*messageAuthorized)
	if !ok || ma == nil {
		return hubfire.FireOutcome{}, errors.New("message action: missing authorized state")
	}
	return a.srv.deliverMessageAction(ctx, req, ma)
}

func buildMessageActionMessage(agent *store.Agent, payload MessageEventPayload, req hubfire.FireRequest, templatedVars ...string) (*messages.StructuredMessage, error) {
	structuredMsg := messages.NewSystemMessage("scheduler", "agent:"+agent.Slug, payload.Message, messages.SystemCategoryScheduler)
	structuredMsg.SenderID = "SCHEDULER"
	structuredMsg.RecipientID = agent.ID
	structuredMsg.Plain = payload.Plain
	structuredMsg.Urgent = payload.Interrupt
	if req.Event != nil {
		if err := ApplyDispatchedEventEnvelope(structuredMsg, req, templatedVars...); err != nil {
			return nil, err
		}
	}
	return structuredMsg, nil
}

// classifyOfflineTargetPhase categorizes a non-deliverable agent's phase for
// offline: queue message fires (Stage 2 §6.2 item 1):
//   - wait=true: suspended, stopped, provisioning, starting, created, stopping,
//     or an active idle-suspend claim.
//   - skip=true: error or halted (requires user intervention).
func classifyOfflineTargetPhase(agent *store.Agent) (wait bool, skip bool) {
	if agent == nil {
		return false, false
	}
	if agent.IdleSuspendClaimActive {
		return true, false
	}
	switch state.Phase(store.EffectiveRestingPhase(agent)) {
	case state.PhaseSuspended, state.PhaseStopped, state.PhaseProvisioning, state.PhaseStarting, state.PhaseCreated, state.PhaseStopping:
		return true, false
	case state.PhaseError, state.PhaseHalted:
		return false, true
	default:
		return false, false
	}
}

func (s *Server) offlineQueueOutcomeForAgent(ctx context.Context, agent *store.Agent, reload bool) (hubfire.FireOutcome, bool) {
	if agent == nil {
		return hubfire.FireOutcome{}, false
	}
	target := agent
	if reload {
		fresh, err := s.store.GetAgent(ctx, agent.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return hubfire.FireOutcome{
					Status:        hubfire.FireStatusSkipped,
					Error:         "target deleted",
					TargetAgentID: agent.ID,
				}, true
			}
			return hubfire.FireOutcome{}, false
		}
		if fresh == nil || !fresh.DeletedAt.IsZero() {
			return hubfire.FireOutcome{
				Status:        hubfire.FireStatusSkipped,
				Error:         "target deleted",
				TargetAgentID: agent.ID,
			}, true
		}
		target = fresh
	}
	wait, skip := classifyOfflineTargetPhase(target)
	if wait {
		return hubfire.FireOutcome{
			Status:        hubfire.FireStatusWaiting,
			Error:         "target not running",
			TargetAgentID: target.ID,
		}, true
	}
	if skip {
		return hubfire.FireOutcome{
			Status:        hubfire.FireStatusSkipped,
			Error:         "target not running",
			TargetAgentID: target.ID,
		}, true
	}
	return hubfire.FireOutcome{}, false
}

func (s *Server) deliverMessageAction(ctx context.Context, req hubfire.FireRequest, ma *messageAuthorized) (hubfire.FireOutcome, error) {
	if ma.offlineStart && ma.dispatchAuth != nil {
		dispatchReq := req
		dispatchReq.ActionType = store.TriggerActionDispatchAgent
		dispatchAct := &dispatchAgentAction{srv: s}
		out, err := dispatchAct.fireTriggerDispatchAgent(ctx, dispatchReq, ma.dispatchAuth, req.BeforeDelivery)
		if err == nil && out.Status == hubfire.FireStatusFired {
			targetID := out.TargetAgentID
			if targetID == "" && ma.agent != nil {
				targetID = ma.agent.ID
			}
			auditOfflineStartHistoryDenied(ctx, ma.payload, req, targetID)
		}
		return out, err
	}
	payload := ma.payload
	agent := ma.agent
	auth := ma.auth
	fireID := req.Authority.FireID
	var scheduleID string
	if req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule {
		scheduleID = req.Authority.DefinitionID
	}
	isEventFire := isDispatchedEventFire(req)
	isScheduledFire := req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule ||
		req.Authority.DefinitionKind == hubfire.DefinitionKindScheduledEvent
	isOfflineQueue := isEventFire && payload.Offline == MessageOfflineQueue

	// Render message-slot template for event fires before waking or queueing so
	// template errors refuse the fire immediately without waking an offline
	// target or parking a doomed fire (Stage 2 §5.7).
	// Hub-authored failure notifications (ExecutorKindTriggerNotify) carry
	// verbatim hub text (not a user-authored template) and must not be parsed
	// as templates (ptone/scion#9804).
	var templatedVars []string
	if isEventFire && req.Event != nil && req.Executor.Kind != ExecutorKindTriggerNotify {
		rendered, vars, refusal := renderDispatchedMessageTemplate(ctx, s, req, payload)
		if refusal != nil {
			refusal.TargetAgentID = agent.ID
			return *refusal, nil
		}
		payload.Message = rendered
		templatedVars = vars
	}

	// Authorize checks reincarnationInFlight before wake authorization; re-check
	// here to guard a Fire called with stale Authorized state.
	if reincarnationInFlight(agent) {
		return hubfire.FireOutcome{}, fmt.Errorf("target agent is reincarnating")
	}

	// Q2 addendum (ptone/scion#10466, arch BINDING): a wake is an authority-bearing
	// effect, so run the live, uncached M1/D2 re-check BEFORE wakeFireTarget.
	// Refusal -> refused, zero wake, zero send. The same live check is repeated
	// immediately before persistence/dispatch below.
	if refused, rErr := s.recheckActionSystemOneAuthority(ctx, nil, req); rErr != nil {
		return hubfire.FireOutcome{}, rErr
	} else if refused {
		return hubfire.FireOutcome{
			Status:        hubfire.FireStatusRefused,
			Error:         trigger.ErrFireRecordedAuthorityRefused,
			TargetAgentID: agent.ID,
		}, nil
	}

	var wakeStillInitializing bool
	if ma.wake {
		if ma.autoWake {
			slog.Info("Scheduler: waking a hub-suspended target for a scheduled message",
				"eventID", fireID, "agent_id", agent.ID, "suspend_reason", agent.SuspendReason)
		}
		tracker := req.Tracked
		if tracker == nil {
			tracker = newScheduledFireTracker(s, fireID)
		}
		trackedCtx, endTracking, admitted := tracker.Admit(ctx)
		if !admitted {
			return hubfire.FireOutcome{}, errScheduledWakeShuttingDown
		}
		defer endTracking()
		ctx = trackedCtx
		endWakeDelivery := s.beginWakeDelivery(agent.ID)
		defer endWakeDelivery()
		var wakeErr error
		wakeStillInitializing, wakeErr = s.wakeFireTarget(ctx, fireID, scheduleID, agent)
		if wakeErr != nil {
			if scheduledFireAborted(ctx) {
				return hubfire.FireOutcome{}, errScheduledWakeShutdown
			}
			if s.experimentEnabled(experiments.SessionStartStallDetection) && errors.Is(wakeErr, errAgentSessionStalled) {
				slog.Warn("Scheduler: woken message target stalled during initialization before SessionStart",
					"eventID", fireID, "scheduleID", scheduleID, "agent_id", agent.ID, "agentName", agent.Name)
				return hubfire.FireOutcome{
					Status:        hubfire.FireStatusFailed,
					Error:         sessionstall.ErrTargetSessionStalledMessage,
					TargetAgentID: agent.ID,
				}, nil
			}
			if isOfflineQueue {
				if out, ok := s.offlineQueueOutcomeForAgent(ctx, agent, true); ok {
					return out, nil
				}
			}
			var capErr *scheduler.WakeCapacityError
			if isScheduledFire && errors.As(wakeErr, &capErr) {
				return hubfire.FireOutcome{
					Status:        hubfire.FireStatusWaiting,
					Error:         capErr.Error(),
					TargetAgentID: agent.ID,
					Deferral: &hubfire.WakeDeferral{
						RuntimeBrokerID: capErr.RuntimeBrokerID,
						Reason:          store.ScheduledEventFailureReasonBrokerCapacity,
						Error:           capErr.Error(),
					},
				}, nil
			}
			return hubfire.FireOutcome{}, wakeErr
		}
	} else if s.experimentEnabled(experiments.SessionStartStallDetection) && sessionstall.IsSessionStalled(agent) {
		slog.Warn("Scheduler: scheduled message target is stalled during initialization before SessionStart",
			"eventID", fireID,
			"scheduleID", scheduleID,
			"agent_id", agent.ID,
			"agentName", agent.Name)
		return hubfire.FireOutcome{
			Status:        hubfire.FireStatusFailed,
			Error:         sessionstall.ErrTargetSessionStalledMessage,
			TargetAgentID: agent.ID,
		}, nil
	} else if phaseErr := s.validateAgentDeliverable(agent); phaseErr != nil {
		if isOfflineQueue {
			if out, ok := s.offlineQueueOutcomeForAgent(ctx, agent, false); ok {
				return out, nil
			}
		}
		if req.NoWake {
			return hubfire.FireOutcome{
				Status:        hubfire.FireStatusSkipped,
				Error:         "target not running",
				TargetAgentID: agent.ID,
			}, nil
		}
		slog.Warn("Scheduler: scheduled message target is not running",
			"eventID", fireID,
			"scheduleID", scheduleID,
			"agent_id", agent.ID,
			"agentName", agent.Name,
			"phase", store.EffectiveRestingPhase(agent),
			"error", phaseErr.Message)
		return hubfire.FireOutcome{}, errors.New(phaseErr.Message)
	}

	dispatcher := waitForDispatcher(ctx, s)
	if dispatcher == nil {
		return hubfire.FireOutcome{}, fmt.Errorf("no dispatcher available to deliver message")
	}

	// Reconstruct structured message from payload to preserve traits like Plain.
	structuredMsg, err := buildMessageActionMessage(agent, payload, req, templatedVars...)
	if err != nil {
		return hubfire.FireOutcome{}, err
	}
	historyIncluded, historyBytes, historyTruncated := attachDispatchedChatHistory(ctx, s, agent, payload, req, structuredMsg)

	// A wake fire may have spent the handler's deadline on the resume
	// (wakeFireTarget runs on its own budget); its authority re-check,
	// pre-delivery marker, persist, and dispatch get a fresh bound, keeping
	// the handler's values.
	var deferredEndTracking func()
	defer func() {
		if deferredEndTracking != nil {
			deferredEndTracking()
		}
	}()
	woke := ma.wake
	dispatchBase := ctx
	if woke {
		tracker := req.Tracked
		if tracker == nil {
			tracker = newScheduledFireTracker(s, fireID)
		}
		detached, cancelDetached := tracker.Detach(ctx)
		defer cancelDetached()
		dispatchBase = detached
	}
	retryCtx, retryCancel := context.WithTimeout(dispatchBase, scheduledMessageDispatchTimeout)
	defer retryCancel()

	// Q2 binding action-time M1/D2 re-check (ptone/scion#10466, #10607
	// rebase-carry): immediately after wake and offline/FireStatusWaiting
	// checks, and strictly BEFORE #10607's BeforeDelivery marker and
	// persistence/dispatch, re-verify agent-recorded System One authority.
	if refused, rErr := s.recheckActionSystemOneAuthority(retryCtx, nil, req); rErr != nil {
		return hubfire.FireOutcome{}, rErr
	} else if refused {
		return hubfire.FireOutcome{
			Status:        hubfire.FireStatusRefused,
			Error:         trigger.ErrFireRecordedAuthorityRefused,
			TargetAgentID: agent.ID,
		}, nil
	}

	// Commit the pre-delivery marker strictly after template rendering, wake,
	// offline/FireStatusWaiting checks, and authority re-check, and strictly
	// before the first irreversible delivery effect (store.Message persistence
	// or dispatch). A wake without delivery (since wake runs before the marker)
	// is the accepted cost on a lost lease.
	// On CAS failure/error, abort with content-free FireStatusLeaseLost.
	if req.BeforeDelivery != nil {
		if bdErr := req.BeforeDelivery(retryCtx); bdErr != nil {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusLeaseLost,
			}, nil
		}
	}

	// Persist a store.Message row before dispatch when hub.conduit_deliver is
	// enabled or when a wake timed out while the agent was still initializing
	// (so the message can be held with hold_kind=ready and redriven once the
	// agent reports ready, ptone/scion#10319). When neither applies, preserve
	// exact Phase A no-row / omitted-message_id behavior.
	var storeMsg *store.Message
	holdMsgID := ""
	renderMessageID := ""
	renderCreatedAt := time.Now().UTC()
	dispatchCtx := retryCtx
	if s.conduitDeliverEnabled() || wakeStillInitializing {
		var persistErr error
		storeMsg, persistErr = s.persistDispatchedMessageEvent(retryCtx, req, agent, payload, structuredMsg)
		if persistErr != nil {
			if errors.Is(persistErr, errDispatchedEventDuplicateRow) {
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusLeaseLost,
				}, nil
			}
			return hubfire.FireOutcome{}, persistErr
		}
		holdMsgID = storeMsg.ID
		renderMessageID = storeMsg.ID
		renderCreatedAt = storeMsg.CreatedAt
		dispatchCtx = withDispatchMessageID(retryCtx, storeMsg.ID)
		// R4-2 (arch-go-v1 pin (a)) + ptone/scion#11120: pre-wired no-op while
		// scheduled messages carry ConversationID == "". Both ma.SelfDelivery
		// and ma.Delegated MUST remain on the delivery unit if scheduled
		// messages ever gain a conversation and emit, so #9950 self-delivery
		// filtering (and Delivery.Delegated) stay accurate before any store read.
		if req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule {
			senderKind := auth.PrincipalKind
			if senderKind != "user" && senderKind != "agent" {
				senderKind = ""
			}
			s.emitChatTriggerEvent(retryCtx, chatTriggerEmitInput{
				ProjectID:      agent.ProjectID,
				ConversationID: storeMsg.ConversationID,
				MessageID:      storeMsg.ID,
				CreatedAt:      storeMsg.CreatedAt,
				MessageType:    storeMsg.Type,
				Body:           storeMsg.Msg,
				Urgent:         storeMsg.Urgent,
				SenderKind:     senderKind,
				SenderID:       auth.PrincipalID,
				RecipientKind:  "agent",
				RecipientID:    agent.ID,
				RecipientAgent: agent,
				Delegated:      ma.Delegated,
				SelfDelivery:   ma.SelfDelivery,
			})
		}
	}
	structuredMsg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
		MessageID:     renderMessageID,
		ConvResult:    nil,
		Msg:           structuredMsg,
		CreatedAt:     renderCreatedAt,
		FirstDelivery: isFirstDeliveryForAgent(retryCtx, s.store, agent, renderMessageID),
	})

	var fireHeld bool
	var fireDispatchErr error
	if wakeStillInitializing && holdMsgID != "" {
		fireHeld, fireDispatchErr = s.holdMessageAwaitingReady(dispatchCtx, agent, holdMsgID, storeMsg)
	}
	if !fireHeld && fireDispatchErr == nil {
		var heldByDispatch bool
		heldByDispatch, fireDispatchErr = s.holdOrDispatch(dispatchCtx, agent, holdMsgID, storeMsg, func() error {
			return dispatchWithBrokerRetry(
				dispatchCtx,
				s.deliveryMarker(),
				s.recordLog(),
				dispatcher,
				agent,
				payload.Message,
				payload.Interrupt,
				structuredMsg,
				withSyncAutoWakeHook(func(_ context.Context, target *store.Agent) (context.Context, context.CancelFunc, error) {
					if s != nil && s.store != nil && target != nil {
						if fresh, err := s.store.GetAgent(ctx, target.ID); err == nil && fresh != nil {
							*target = *fresh
						}
					}
					if s.autoWakeModeOf(target) == autoWakeNone {
						if dmErr := s.validateAgentDeliverable(target); dmErr != nil {
							return nil, nil, &errAutoWakeRefused{dmErr: dmErr}
						}
						return nil, nil, errNoWakeRecovery
					}
					if dmErr := s.heldTargetRefusal(ctx, target); dmErr != nil {
						return nil, nil, &errAutoWakeRefused{dmErr: dmErr}
					}
					tracker := req.Tracked
					if tracker == nil {
						tracker = newScheduledFireTracker(s, fireID)
					}
					if !woke {
						trackedCtx, endTracking, admitted := tracker.Admit(ctx)
						if !admitted {
							return nil, nil, errScheduledWakeShuttingDown
						}
						deferredEndTracking = endTracking
						ctx = trackedCtx
						woke = true
					}
					endWakeDelivery := s.beginWakeDelivery(target.ID)
					stillInit, werr := s.wakeFireTarget(ctx, fireID, scheduleID, target)
					if werr != nil {
						endWakeDelivery()
						if scheduledFireAborted(ctx) {
							return nil, nil, errScheduledWakeShutdown
						}
						return nil, nil, werr
					}
					detached, cancelDetached := tracker.Detach(ctx)
					if holdMsgID != "" {
						detached = withDispatchMessageID(detached, holdMsgID)
					}
					newCtx, cancelRetry := context.WithTimeout(detached, scheduledMessageDispatchTimeout)
					cleanup := func() {
						cancelRetry()
						cancelDetached()
						endWakeDelivery()
					}
					// Q2 addendum (ptone/scion#10466, R-A): every wake must be followed by
					// a live, uncached M1/D2 authority re-check before persisting, holding,
					// or retrying the send.
					if refused, rErr := s.recheckActionSystemOneAuthority(newCtx, nil, req); rErr != nil {
						cleanup()
						return nil, nil, rErr
					} else if refused {
						cleanup()
						return nil, nil, errActionRecordedAuthorityRefused
					}
					if stillInit {
						if holdMsgID == "" {
							var persistErr error
							storeMsg, persistErr = s.persistDispatchedMessageEvent(newCtx, req, target, payload, structuredMsg)
							if persistErr != nil {
								cleanup()
								return nil, nil, persistErr
							}
							holdMsgID = storeMsg.ID
						}
						if holdMsgID != "" {
							heldAfterWake, holdErr := s.holdMessageAwaitingReady(newCtx, target, holdMsgID, storeMsg)
							if holdErr != nil {
								cleanup()
								return nil, nil, holdErr
							}
							if heldAfterWake {
								cleanup()
								return nil, nil, errHeldAfterAutoWake
							}
						}
					}
					if err := s.refreshHoldLaunchAfterWake(newCtx, target, holdMsgID, storeMsg); err != nil {
						cleanup()
						return nil, nil, err
					}
					return newCtx, cleanup, nil
				}),
			)
		})
		if heldByDispatch {
			fireHeld = true
		}
	}
	if err := fireDispatchErr; err != nil {
		if errors.Is(err, errDispatchedEventDuplicateRow) {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusLeaseLost,
			}, nil
		}
		if errors.Is(err, errActionRecordedAuthorityRefused) {
			if storeMsg != nil {
				_ = s.markFailed(retryCtx, storeMsg.ID, trigger.ErrFireRecordedAuthorityRefused)
			}
			return hubfire.FireOutcome{
				Status:        hubfire.FireStatusRefused,
				Error:         trigger.ErrFireRecordedAuthorityRefused,
				TargetAgentID: agent.ID,
			}, nil
		}
		var wakeRefused *errAutoWakeRefused
		if errors.As(err, &wakeRefused) && wakeRefused.dmErr != nil {
			if storeMsg != nil {
				_ = s.markFailed(retryCtx, storeMsg.ID, wakeRefused.dmErr.Message)
			}
			if isOfflineQueue {
				if out, ok := s.offlineQueueOutcomeForAgent(retryCtx, agent, true); ok {
					return out, nil
				}
			}
			return hubfire.FireOutcome{}, errors.New(wakeRefused.dmErr.Message)
		}
		if storeMsg != nil {
			_ = s.markFailed(retryCtx, storeMsg.ID, err.Error())
		}
		if s.experimentEnabled(experiments.SessionStartStallDetection) && errors.Is(err, errAgentSessionStalled) {
			return hubfire.FireOutcome{
				Status:        hubfire.FireStatusFailed,
				Error:         sessionstall.ErrTargetSessionStalledMessage,
				TargetAgentID: agent.ID,
			}, nil
		}
		var capErr *scheduler.WakeCapacityError
		if isScheduledFire && errors.As(err, &capErr) {
			return hubfire.FireOutcome{
				Status:        hubfire.FireStatusWaiting,
				Error:         capErr.Error(),
				TargetAgentID: agent.ID,
				Deferral: &hubfire.WakeDeferral{
					RuntimeBrokerID: capErr.RuntimeBrokerID,
					Reason:          store.ScheduledEventFailureReasonBrokerCapacity,
					Error:           capErr.Error(),
				},
			}, nil
		}
		if errors.Is(err, errScheduledWakeShuttingDown) || errors.Is(err, errScheduledWakeShutdown) || errors.Is(err, errScheduledWakeNotReady) {
			return hubfire.FireOutcome{}, err
		}
		if woke && scheduledFireAborted(ctx) {
			return hubfire.FireOutcome{}, errScheduledWakeShutdown
		}
		if isBrokerAgentNotFound(err) {
			logArgs := []any{
				"eventID", fireID,
				"scheduleID", scheduleID,
				"agent_id", agent.ID,
				"agentName", agent.Name,
				"wake", woke,
				"error", err,
			}
			var se *brokerStatusError
			if errors.As(err, &se) {
				logArgs = append(logArgs,
					"broker_status", se.StatusCode,
					"broker_body_len", len(se.Body),
					"broker_body", brokerBodyForLog(se.Body),
				)
			}
			slog.Warn("Scheduler: broker reported agent not found on message dispatch", logArgs...)
			if isOfflineQueue {
				if out, ok := s.offlineQueueOutcomeForAgent(retryCtx, agent, true); ok {
					return out, nil
				}
			}
			if !woke {
				if fresh, gerr := s.store.GetAgent(retryCtx, agent.ID); gerr == nil && fresh != nil {
					if phaseErr := s.validateAgentDeliverable(fresh); phaseErr != nil {
						return hubfire.FireOutcome{}, errors.New(phaseErr.Message)
					}
				}
			}
			return hubfire.FireOutcome{}, fmt.Errorf("agent %q has no running container; message was not delivered", agentTargetLabel(agent))
		}
		return hubfire.FireOutcome{}, fmt.Errorf("failed to dispatch message to agent %s: %w", agent.Name, err)
	}

	// Log the revision authority the send ran under alongside the executor
	// context set by the caller so a deferred message is distinguishable in
	// logs from a live send.
	executor, _ := ExecutorContextFromContext(ctx)
	logMsg := "Scheduler: message dispatched to agent"
	if fireHeld {
		logMsg = "Scheduler: message held awaiting harness readiness"
	}
	slog.Info(logMsg,
		"eventID", fireID, "agent_id", agent.ID, "agentName", agent.Name,
		"initiator_principal_kind", auth.PrincipalKind,
		"initiator_credential_kind", auth.CredentialKind,
		"initiator_credential_id", auth.CredentialID,
		"authorization_revision", auth.Revision,
		"executor_kind", executor.Kind,
		"executor_id", executor.ID)
	return hubfire.FireOutcome{
		Status:           hubfire.FireStatusFired,
		ResultRef:        holdMsgID,
		DeliveredVia:     store.TriggerFireDeliveredViaMessage,
		TargetAgentID:    agent.ID,
		HistoryIncluded:  historyIncluded,
		HistoryBytes:     historyBytes,
		HistoryTruncated: historyTruncated,
	}, nil
}
