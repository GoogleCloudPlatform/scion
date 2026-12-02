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
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/managedagent"
	"github.com/GoogleCloudPlatform/scion/pkg/managedagent/google"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// ManagedAgentsProfile is the bounded legacy CreateAgentRequest.Profile
	// wire sentinel for managed-agent creation. At the Hub create entry boundary
	// (normalizeManagedAgentCreateRequest), it is normalized to
	// CreateAgentRequest.ManagedAgent = true and cleared from Profile so no
	// downstream hosted create path, flat Runtime Broker check, or profile
	// resolver inspects it. Scheduled for removal in P6 (ptone/scion#3292).
	ManagedAgentsProfile = "managed-agents"
	ManagedRuntimePrefix = "managed:"

	annotationCloudProvider = "scion.dev/cloud-provider"
	annotationInteractionID = "scion.dev/interaction-id"
	annotationEnvironmentID = "scion.dev/environment-id"
)

// normalizeManagedAgentCreateRequest validates and normalizes managed-agent
// selection on an incoming CreateAgentRequest at the Hub create entry boundary,
// before Runtime Broker resolution, flat Runtime Broker placement checks, or
// profile resolution run.
//
// Legacy callers that pass req.Profile == ManagedAgentsProfile ("managed-agents")
// are normalized here to req.ManagedAgent = true with req.Profile cleared to "",
// so no downstream create path, flat Runtime Broker check, or profile resolver
// inspects ManagedAgentsProfile. Contradictory combinations with Runtime Broker
// placement fields (profile, runtimeBrokerId, expectedRuntimeTargetId) are
// rejected with a 400 validation_error before any side effects.
func normalizeManagedAgentCreateRequest(w http.ResponseWriter, req *CreateAgentRequest) bool {
	if req == nil {
		return true
	}
	if req.Profile == ManagedAgentsProfile {
		req.ManagedAgent = true
		req.Profile = ""
	}
	if !req.ManagedAgent {
		return true
	}
	if req.Profile != "" {
		ValidationError(w, fmt.Sprintf("managedAgent cannot be combined with runtime broker profile %q", req.Profile), map[string]interface{}{"field": "profile"})
		return false
	}
	if req.RuntimeBrokerID != "" {
		ValidationError(w, "managedAgent cannot be combined with runtimeBrokerId: managed agents run directly on the Hub without a Runtime Broker", map[string]interface{}{"field": "runtimeBrokerId"})
		return false
	}
	if req.ExpectedRuntimeTargetID != "" {
		ValidationError(w, "managedAgent cannot be combined with expectedRuntimeTargetId: managed agents run directly on the Hub without a Runtime Broker", map[string]interface{}{"field": "expectedRuntimeTargetId"})
		return false
	}
	return true
}

var (
	managedBackendMu   sync.Mutex
	managedBackendInst managedagent.ManagedAgentBackend
)

// getManagedBackend returns the lazily-initialized managed agent backend.
// It reads settings from the global settings file on first call.
// Transient init failures are not cached so subsequent calls can retry.
func getManagedBackend() (managedagent.ManagedAgentBackend, error) {
	managedBackendMu.Lock()
	defer managedBackendMu.Unlock()

	if managedBackendInst != nil {
		return managedBackendInst, nil
	}

	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return nil, fmt.Errorf("resolving global dir: %w", err)
	}

	vs, err := config.LoadSingleFileVersioned(globalDir)
	if err != nil {
		return nil, fmt.Errorf("loading settings: %w", err)
	}

	if vs.ManagedAgents == nil || vs.ManagedAgents.Google == nil {
		return nil, fmt.Errorf("managed_agents.google configuration not found in settings")
	}

	cfg := vs.ManagedAgents.Google
	backend, err := google.NewBackend(google.BackendConfig{
		APIKey:    cfg.APIKey,
		BaseAgent: cfg.BaseAgent,
		Model:     cfg.Model,
	})
	if err != nil {
		return nil, fmt.Errorf("creating managed agent backend: %w", err)
	}

	managedBackendInst = backend
	return managedBackendInst, nil
}

// isManagedAgentRuntime returns true if the runtime string indicates a managed agent.
func isManagedAgentRuntime(runtime string) bool {
	return strings.HasPrefix(runtime, ManagedRuntimePrefix)
}

// managedAgentCreate handles hub-direct managed agent creation (CreateAgentRequest.ManagedAgent).
// It creates the cloud agent via the backend and stores the cloud agent ID
// in the agent's annotations.
func (s *Server) managedAgentCreate(ctx context.Context, agent *store.Agent, task string) error {
	backend, err := getManagedBackend()
	if err != nil {
		return fmt.Errorf("managed agent backend: %w", err)
	}

	agent.Runtime = ManagedRuntimePrefix + backend.Name()

	if agent.Annotations == nil {
		agent.Annotations = make(map[string]string)
	}
	agent.Annotations[annotationCloudProvider] = backend.Name()

	// Skip the /v1beta/agents CRUD endpoint — it may not be generally
	// available. Go directly to creating an interaction via
	// /v1beta/interactions, which works with built-in agent names.
	if task != "" {
		var systemInstruction string
		if agent.AppliedConfig != nil && agent.AppliedConfig.InlineConfig != nil {
			systemInstruction = agent.AppliedConfig.InlineConfig.SystemPrompt
			if systemInstruction == "" {
				systemInstruction = agent.AppliedConfig.InlineConfig.AgentInstructions
			}
		}
		handle, err := backend.CreateInteraction(ctx, managedagent.InteractionRequest{
			Input:             task,
			SystemInstruction: systemInstruction,
			Environment:       &managedagent.EnvironmentConfig{Type: "remote"},
			Background:        true,
		})
		if err != nil {
			return fmt.Errorf("creating initial interaction: %w", err)
		}
		agent.Annotations[annotationInteractionID] = handle.InteractionID
		if handle.EnvironmentID != "" {
			agent.Annotations[annotationEnvironmentID] = handle.EnvironmentID
		}
	}

	return nil
}

// managedInterruptCancelTimeout bounds the best-effort cancel of the running
// interaction before an interrupt send. ExecuteAgentDM gives the whole
// managed send agentDMDispatchTimeout (30s); 5s is ample for one small cancel
// call, and with no shorter caller deadline it leaves the create at least
// 25s. A variable so tests can shrink it.
var managedInterruptCancelTimeout = 5 * time.Second

// managedAgentMessage sends a message to a managed agent by creating a new interaction.
func (s *Server) managedAgentMessage(ctx context.Context, agent *store.Agent, message string, interrupt bool) error {
	backend, err := getManagedBackend()
	if err != nil {
		return fmt.Errorf("managed agent backend: %w", err)
	}

	if interrupt {
		if interactionID := agent.Annotations[annotationInteractionID]; interactionID != "" {
			// The cancel is best effort and gets its own short bound, so a slow
			// cancel cannot spend the send budget the create needs
			// (ptone/scion#4827).
			cancelCtx, cancelCancel := context.WithTimeout(ctx, managedInterruptCancelTimeout)
			cancelErr := backend.CancelInteraction(cancelCtx, interactionID)
			cancelCancel()
			if cancelErr != nil {
				slog.Warn("failed to cancel interaction for interrupt", "agent_id", agent.ID, "err", cancelErr)
			}
		}
	}

	if message == "" {
		return nil
	}

	req := managedagent.InteractionRequest{
		Input:                 message,
		PreviousInteractionID: agent.Annotations[annotationInteractionID],
		EnvironmentID:         agent.Annotations[annotationEnvironmentID],
		Background:            true,
	}

	handle, err := backend.CreateInteraction(ctx, req)
	if err != nil {
		return fmt.Errorf("creating interaction: %w", err)
	}

	if agent.Annotations == nil {
		agent.Annotations = make(map[string]string)
	}
	agent.Annotations[annotationInteractionID] = handle.InteractionID
	if handle.EnvironmentID != "" {
		agent.Annotations[annotationEnvironmentID] = handle.EnvironmentID
	}

	// The interaction exists now: record its ID on a detached finalization
	// context, so a send deadline that expires right after the create
	// cannot lose the annotation that chains the next interaction.
	finCtx, finCancel := finalizationContext(ctx)
	defer finCancel()
	if err := s.store.UpdateAgent(finCtx, agent); err != nil {
		slog.Warn("failed to persist interaction annotations", "agent_id", agent.ID, "err", err)
	}

	return nil
}

// managedAgentStop stops a managed agent by cancelling the active interaction.
func (s *Server) managedAgentStop(ctx context.Context, agent *store.Agent) error {
	if _, err := getManagedBackend(); err != nil {
		return fmt.Errorf("managed agent backend: %w", err)
	}

	// Best-effort: a failed read or cancel is logged, not returned.
	if interactionID := agent.Annotations[annotationInteractionID]; interactionID != "" {
		if err := stopManagedInteraction(ctx, interactionID); err != nil {
			slog.Warn("managed agent stop: failed to stop interaction", "agent_id", agent.ID, "err", err)
		}
	}

	return nil
}

// managedAgentDelete deletes a managed agent's cloud resources: it cancels
// the active interaction, if any. Unlike managedAgentStop it returns every
// failure, including a hub with no managed backend configured, so the delete
// engine can fail the delete instead of finalizing over a running interaction
// (ptone/scion#2883); force=true still removes the record.
func (s *Server) managedAgentDelete(ctx context.Context, agent *store.Agent) error {
	if _, err := getManagedBackend(); err != nil {
		return fmt.Errorf("managed agent backend: %w", err)
	}
	if interactionID := agent.Annotations[annotationInteractionID]; interactionID != "" {
		if err := stopManagedInteraction(ctx, interactionID); err != nil {
			return err
		}
	}
	return nil
}

// Warnings a managed create that lost to a delete reports in the 409's
// details.warnings (managedCreateDeleteWon).
const (
	managedCreateCompensatedWarning      = "agent was deleted while it was being created; its managed-agent interaction was stopped"
	managedCreateCompensateFailedWarning = "agent was deleted while it was being created; stopping its managed-agent interaction failed: "
)

// Warnings a managed create whose post-create write failed reports in the
// error's details.warnings (writeManagedCreateUnrecorded, ptone/scion#3557).
const (
	managedCreateUnrecordedStoppedWarning    = "the managed agent could not be recorded; its managed-agent interaction was stopped"
	managedCreateUnrecordedStopFailedWarning = "the managed agent could not be recorded; stopping its managed-agent interaction failed: "
)

// managedCreateCompensation words a managed create's interaction stop
// (managedCreateStop.warnings) by why the create failed.
type managedCreateCompensation struct {
	stoppedWarning    string
	stopFailedWarning string // prefix; the error follows
	// namesIDs appends the agent ID and the interaction ID to the
	// warnings. The unrecorded rollback deletes the row, so after a failed
	// stop the warning is the only record of what an operator must stop by
	// hand.
	namesIDs bool
}

var (
	// managedCreateDeleteWon: a delete won the race (ptone/scion#3454).
	managedCreateDeleteWon = managedCreateCompensation{
		stoppedWarning:    managedCreateCompensatedWarning,
		stopFailedWarning: managedCreateCompensateFailedWarning,
	}
	// managedCreateUnrecorded: the post-create write failed and the create
	// is rolled back (ptone/scion#3557).
	managedCreateUnrecorded = managedCreateCompensation{
		stoppedWarning:    managedCreateUnrecordedStoppedWarning,
		stopFailedWarning: managedCreateUnrecordedStopFailedWarning,
		namesIDs:          true,
	}
)

// compensateManagedCreate cleans up the cloud side of a managed (hub-direct)
// create whose delete won the race (ptone/scion#3454), and returns the
// warnings for the 409.
//
// The delete engine already calls managedAgentDelete, but only when the row
// it read right after its claim has the managed Runtime, and it can only
// stop an interaction that row names. managedAgentCreate sets both in
// memory, and only the create's post-create write persists them. So
// whether the engine stops this create's interaction depends on whether
// that write landed first:
//
//   - recorded (the write succeeded): it landed before the claim, since a
//     claim bumps state_version and a later write would have conflicted. The
//     engine's row carries the managed Runtime and the interaction ID, and
//     the engine stops it, so nothing is done here; this avoids a second
//     stop.
//   - not recorded: the claim may have come first, so the engine's row has
//     neither the managed Runtime nor the interaction ID, and the engine
//     cannot stop it. This create holds the only copy of the ID, so it stops
//     the interaction itself.
//
// A create with no task started no interaction: nothing to clean up.
//
// The stop runs detached from the request with its own budget, as
// compensateLandedRun's delete does: a client that goes away must not leave
// an interaction running that nothing else can stop. Unlike
// managedAgentStop, which is best-effort, a failure is reported
// (stopManagedInteraction).
func (s *Server) compensateManagedCreate(ctx context.Context, agent *store.Agent, recorded bool) []string {
	return s.stopManagedCreateInteraction(ctx, agent, recorded).warnings(managedCreateDeleteWon)
}

// managedCreateStop is the outcome of stopManagedCreateInteraction.
type managedCreateStop struct {
	// interactionID is the interaction a stop was tried for; "" when none
	// was tried.
	interactionID string
	agentID       string
	err           error
}

// warnings returns the warnings for stop, in why's words; nil when no stop
// was tried.
func (stop managedCreateStop) warnings(why managedCreateCompensation) []string {
	if stop.interactionID == "" {
		return nil
	}
	ids := ""
	if why.namesIDs {
		ids = fmt.Sprintf(" (agent %s, interaction %s)", stop.agentID, stop.interactionID)
	}
	if stop.err != nil {
		return []string{why.stopFailedWarning + stop.err.Error() + ids}
	}
	return []string{why.stoppedWarning + ids}
}

// stopManagedCreateInteraction applies compensateManagedCreate's rule and
// stop (detached, with its own budget), logs a failure, and returns the
// outcome unworded. A create whose post-create write failed
// (ptone/scion#3557) only learns whether a delete won after its rollback
// ran, so it words the outcome afterwards (managedCreateStop.warnings).
func (s *Server) stopManagedCreateInteraction(ctx context.Context, agent *store.Agent, recorded bool) managedCreateStop {
	interactionID := agent.Annotations[annotationInteractionID]
	if recorded || interactionID == "" {
		return managedCreateStop{}
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensatingDeleteTimeout)
	defer cancel()
	stop := managedCreateStop{interactionID: interactionID, agentID: agent.ID}
	if err := stopManagedInteraction(cctx, interactionID); err != nil {
		s.agentLifecycleLog.Warn("Failed to stop the managed agent interaction of a managed create (failed, deleted or stopped during create)",
			"agent_id", agent.ID, "interaction_id", interactionID, "error", err)
		stop.err = err
	}
	return stop
}

// managedCreateUnrecordedMessage is the message of the 500 a managed create
// answers when its post-create write failed and the create was rolled back
// (ptone/scion#3557).
const managedCreateUnrecordedMessage = "The managed agent was created but could not be recorded; the create was rolled back"

// writeManagedCreateUnrecorded writes the 500 internal_error answer to a
// managed create whose post-create write failed (ptone/scion#3557). The
// outcome of stopping its interaction goes in details.warnings. When the
// rollback of its records did not complete (correlationID != ""), the
// message says so and details.correlation_id carries the ID, as
// writeCreateFailure does.
func writeManagedCreateUnrecorded(w http.ResponseWriter, agentID, correlationID string, warnings []string) {
	message := managedCreateUnrecordedMessage
	details := map[string]interface{}{"agentId": agentID}
	if correlationID != "" {
		message = "The managed agent was created but could not be recorded, and rolling back its records did not complete; report the correlation ID to an administrator"
		details["correlation_id"] = correlationID
	}
	if len(warnings) > 0 {
		details["warnings"] = warnings
	}
	writeError(w, http.StatusInternalServerError, ErrCodeInternalError, message, details)
}

// stopManagedInteraction cancels interactionID if it is still in progress,
// and returns any backend error, including a failed read of the
// interaction (its state is then unknown). An interaction that has already
// ended needs no cancel. A read that returns no state is an error too: the
// state is unknown. managedAgentStop calls it best-effort, logging and
// swallowing these errors; managedAgentDelete returns them.
func stopManagedInteraction(ctx context.Context, interactionID string) error {
	backend, err := getManagedBackend()
	if err != nil {
		return fmt.Errorf("managed agent backend: %w", err)
	}
	st, err := backend.GetInteraction(ctx, interactionID)
	if err != nil {
		return fmt.Errorf("reading interaction: %w", err)
	}
	if st == nil {
		return errors.New("reading interaction: no state returned")
	}
	if st.Status != managedagent.StatusInProgress {
		return nil
	}
	if err := backend.CancelInteraction(ctx, interactionID); err != nil {
		return fmt.Errorf("cancelling interaction: %w", err)
	}
	return nil
}

// handleManagedAgentLifecycle handles lifecycle actions (start, stop, restart) for managed agents.
func (s *Server) handleManagedAgentLifecycle(w http.ResponseWriter, r *http.Request, agent *store.Agent, action string) {
	ctx := r.Context()
	preActionPhase, preActionSuspendReason := agent.Phase, agent.SuspendReason

	var newPhase string
	var actionErr error

	// A managed start or restart requires good standing (ptone/scion#3433).
	// startGate already refused it on the shared path; this keeps the
	// managed branch closed on its own.
	if action == "start" || action == "restart" {
		if refusal := standingStartRefusal(agent.ID, s.agentStanding(ctx, agent.ID)); refusal != nil {
			refusal.write(w)
			return
		}
	}

	// Record the run intent before acting, as the broker-backed lifecycle
	// paths do. A stop whose action fails keeps intent stopped.
	var intent store.RunIntent
	switch action {
	case api.AgentActionStart, api.AgentActionRestart:
		intent = store.RunIntentRunning
	case api.AgentActionStop:
		intent = store.RunIntentStopped
	}
	if intent != "" {
		if _, err := s.recordRunIntent(ctx, agent, intent); err != nil {
			writeRunIntentError(w, err, agent.ID)
			return
		}
	}

	switch action {
	case api.AgentActionStart:
		newPhase = string("running")
	case api.AgentActionStop:
		newPhase = string("stopped")
		// Clear exposed ports — agent is stopping, ports are unreachable
		s.clearExposedPortsForAgent(ctx, agent.ID)
		actionErr = s.managedAgentStop(ctx, agent)
	case api.AgentActionRestart:
		_ = s.managedAgentStop(ctx, agent)
		newPhase = string("running")
	case api.AgentActionSuspend:
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			"Suspend is not supported for managed agents — use stop instead.", nil)
		return
	default:
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			fmt.Sprintf("Unknown lifecycle action %q for managed agent", action), nil)
		return
	}

	if actionErr != nil {
		RuntimeError(w, "Failed managed agent lifecycle action: "+actionErr.Error())
		return
	}

	statusUpdate := store.AgentStatusUpdate{
		Phase: newPhase,
	}
	if action == api.AgentActionStop {
		statusUpdate.Activity = ""
	}
	starting := action == api.AgentActionStart || action == api.AgentActionRestart
	if err := s.store.UpdateAgentStatus(ctx, agent.ID, statusUpdate); err != nil {
		// A start or restart whose row was hard-deleted before this write
		// answers 409 delete_in_progress, as the lifecycle start does
		// (ptone/scion#3697, ptone/scion#3705), not 404. Any other write
		// error is not a delete and answers as before.
		if starting && deleteWonOnRead(nil, err) {
			writeDeleteWon(w, agent.ID, deletedWhileStartingMessage, nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// A successful start/stop/restart clears a failed delete marker
	// (design ptone/scion#2483 §2.1); publish and respond from the stored
	// row, which a racing delete claim may have kept off newPhase.
	reloadErr := s.settleLifecycleWrite(ctx, agent, newPhase)
	// A start or restart whose row a delete holds, or that is gone, by the
	// reload answers 409 delete_in_progress with no agent body, as the
	// lifecycle start does (ptone/scion#3546, ptone/scion#3705), rather
	// than 200 with the delete's phase. The check uses
	// deleteWonAfterLanding's rule (deleteWonOnRead): a failed delete, or
	// a deleting row whose lease expired, is a live agent and still
	// answers 200. Nothing is published: the delete engine owns the row.
	// Any other reload error (logged inside settleLifecycleWrite) cannot
	// tell whether a delete won, so it answers 200 from the requested
	// phase as before, as the lifecycle start does; a stop is unchanged.
	if starting && deleteWonOnRead(agent, reloadErr) {
		writeDeleteWon(w, agent.ID, deletedWhileStartingMessage, nil)
		return
	}
	if !heldMessageTargetPhaseEligible(agent.Phase) {
		s.expireHeldMessagesForAgent(ctx, agent.ID, holdFailReasonAgentStopped)
	}
	if action == api.AgentActionStop && agent.DeletedAt.IsZero() &&
		isRealThirdPartyLifecycleTransition(preActionPhase, preActionSuspendReason, api.AgentActionStop) {
		s.notifyThirdPartyLifecycleAction(ctx, agent, api.AgentActionStop, lifecycleStopReasonFromContext(ctx))
	}
	s.events.PublishAgentStatus(ctx, agent)

	respAgent := *agent
	respAgent.AppliedConfig, respAgent.PendingConfig = s.redactAgentConfigsForResponse(agent.AppliedConfig, agent.PendingConfig, canViewAgentEnv(ctx, s, agent))
	respAgent.Deletion = s.agentDeletionViewForCaller(ctx, agent, time.Now(), callerSeesDeletionDetail(ctx))
	writeJSON(w, http.StatusOK, &respAgent)
}

// formatManagedAgentLook returns the latest interaction formatted as structured text.
func formatManagedAgentLook(ctx context.Context, agent *store.Agent) (string, error) {
	state, err := managedAgentGetInteraction(ctx, agent)
	if err != nil {
		return fmt.Sprintf("[status] %s (no active interaction)\n", agent.Phase), nil
	}

	// TODO: add per-step timestamps ([HH:MM:SS] prefix) once the backend
	// API exposes them on managedagent.Step — see design doc section 4.5.
	var b strings.Builder
	for _, step := range state.Steps {
		stepType := step.Type
		if stepType == "" {
			stepType = "output"
		}
		text := step.Text
		if text == "" && step.Arguments != "" {
			text = step.ToolName + "(" + step.Arguments + ")"
		}
		fmt.Fprintf(&b, "[%s] %s\n", stepType, text)
	}

	statusLine := string(state.Status)
	if state.Usage != nil {
		statusLine += fmt.Sprintf(" (%d input / %d output tokens)",
			state.Usage.TotalInputTokens, state.Usage.TotalOutputTokens)
	}
	fmt.Fprintf(&b, "[status] %s\n", statusLine)

	return b.String(), nil
}

// managedAgentGetInteraction retrieves the latest interaction state for a managed agent.
func managedAgentGetInteraction(ctx context.Context, agent *store.Agent) (*managedagent.InteractionState, error) {
	backend, err := getManagedBackend()
	if err != nil {
		return nil, fmt.Errorf("managed agent backend: %w", err)
	}

	interactionID := agent.Annotations[annotationInteractionID]
	if interactionID == "" {
		return nil, fmt.Errorf("no active interaction for agent %s", agent.Slug)
	}

	return backend.GetInteraction(ctx, interactionID)
}
