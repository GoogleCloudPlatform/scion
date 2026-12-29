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
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/substratesnapshots"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// substrateSnapshotsDeps implements substratesnapshots.Deps as a live view over
// *Server so hot-reloaded settings and test overrides take effect immediately.
type substrateSnapshotsDeps struct {
	s *Server
}

var _ substratesnapshots.Deps = substrateSnapshotsDeps{}

func (d substrateSnapshotsDeps) ExperimentEnabled(name string) bool {
	return d.s.experimentEnabled(name)
}

// AuthorizePublishedSnapshotTag requires a human principal holding
// hub.config.update before creating a cross-atespace published Tag
// (TAG_SCOPE_PUBLISHED). Agent principals and non-admin users are denied.
func (d substrateSnapshotsDeps) AuthorizePublishedSnapshotTag(ctx context.Context) bool {
	user, ok := GetIdentityFromContext(ctx).(UserIdentity)
	if !ok || user == nil {
		return false
	}
	if d.s.authzService == nil {
		return false
	}
	decision := d.s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   Resource{Type: "hub", ID: "hub"},
		Action:     Action("update"),
		Permission: "hub.config.update",
	})
	return decision.Allowed
}

func (d substrateSnapshotsDeps) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	return d.s.store.GetAgent(ctx, id)
}

func (d substrateSnapshotsDeps) DeleteStopNoop(agent *store.Agent) bool {
	return deleteStopNoop(agent)
}

func (d substrateSnapshotsDeps) ReincarnationInFlight(agent *store.Agent) bool {
	return reincarnationInFlight(agent)
}

func (d substrateSnapshotsDeps) IsManagedAgentRuntime(runtime string) bool {
	return isManagedAgentRuntime(runtime)
}

func (d substrateSnapshotsDeps) WithLifecycleSuspendForce(ctx context.Context) context.Context {
	return withLifecycleSuspendForce(ctx)
}

func (d substrateSnapshotsDeps) NeverSuspendOverride(ctx context.Context, agent *store.Agent) (context.Context, bool, error) {
	return d.s.neverSuspendOverride(ctx, agent)
}

func (d substrateSnapshotsDeps) WriteNeverSuspendError(w http.ResponseWriter, agentID string, err error) bool {
	return writeNeverSuspendError(w, agentID, err)
}

func (d substrateSnapshotsDeps) CheckPinnedPlacementBroker(ctx context.Context, w http.ResponseWriter, agent *store.Agent) bool {
	if _, err := d.s.pinnedPlacementBroker(ctx, agent); err != nil {
		if !writeRuntimeTargetRefusal(w, err) {
			writeErrorFromErr(w, err, "")
		}
		return false
	}
	return true
}

func (d substrateSnapshotsDeps) CheckBrokerAvailability(w http.ResponseWriter, r *http.Request, agent *store.Agent) bool {
	return d.s.checkBrokerAvailability(w, r, agent)
}

func (d substrateSnapshotsDeps) HasDispatcher() bool {
	return d.s.GetDispatcher() != nil
}

func (d substrateSnapshotsDeps) SnapshotDispatcher() substratesnapshots.Dispatcher {
	disp := d.s.GetDispatcher()
	if sd, ok := disp.(substratesnapshots.Dispatcher); ok {
		return sd
	}
	return nil
}

func (d substrateSnapshotsDeps) RequireRuntimeBrokerAssigned(agent *store.Agent) error {
	return requireRuntimeBrokerAssigned(agent)
}

func (d substrateSnapshotsDeps) DetachStopContext(ctx context.Context, w http.ResponseWriter) (context.Context, context.CancelFunc) {
	opCtx, cancelOp := detachStopFromClient(ctx, stopWriteBudget())
	extendWriteDeadline(opCtx, w, d.s.config.WriteTimeout, stopWriteBudget())
	return opCtx, cancelOp
}

func (d substrateSnapshotsDeps) BeginLifecycleOp(agentID string) func() {
	return d.s.beginLifecycleOp(agentID)
}

func (d substrateSnapshotsDeps) SwapRunIntent(ctx context.Context, agent *store.Agent, intent store.RunIntent) (store.RunIntent, time.Time, error) {
	return d.s.swapRunIntent(ctx, agent, intent)
}

func (d substrateSnapshotsDeps) SyncDispatch(ctx context.Context, fn func(context.Context) error) error {
	return syncDispatch(ctx, fn)
}

// RevertSnapshotRunIntent restores priorIntent via compare-and-swap on
// (RunIntentStopped, intentAt) when a snapshot-tag or revert dispatch fails so
// intent_stop_backstop does not subsequently terminate a still-running agent.
func (d substrateSnapshotsDeps) RevertSnapshotRunIntent(ctx context.Context, agentID string, intentAt time.Time, priorIntent store.RunIntent) {
	if !priorIntent.Valid() || priorIntent == store.RunIntentStopped {
		return
	}
	rctx, cancel := detachedCleanupContext(ctx, createCleanupStoreTimeout)
	defer cancel()
	if _, err := d.s.store.RevertRunIntent(rctx, agentID, store.RunIntentStopped, intentAt, priorIntent); err != nil {
		d.s.agentLifecycleLog.Warn("Snapshot lifecycle: restoring prior run intent after failed dispatch failed",
			"agent_id", agentID, "prior_intent", priorIntent, "error", err)
	}
}

func (d substrateSnapshotsDeps) ReleaseSupersededClaim(ctx context.Context, agentID, supersedes string, intentAt time.Time) {
	d.s.releaseSupersededClaim(ctx, agentID, supersedes, intentAt)
}

func (d substrateSnapshotsDeps) FinalizeSuspendedAfterSnapshotOp(ctx context.Context, agent *store.Agent, stopRunID, opName, preActionPhase, preActionSuspendReason, preActionActivity string, forced bool) error {
	d.s.clearExposedPortsForAgent(ctx, agent.ID)
	preStopRetained := string(state.RetainedSuspendActivity(
		state.Activity(agent.Activity),
		state.Activity(agent.StalledFromActivity),
	))
	newPhase := string(state.PhaseSuspended)
	suspendReason := string(suspendReasonForCaller(ctx, agent.ID))
	clearRemnants := opName == "revert"
	preStopMessage := ""
	if !clearRemnants {
		preStopMessage = agent.Message
	}
	recorded, err := d.s.recordStopStatus(ctx, agent.ID, stopRunID, opName, store.AgentStatusUpdate{
		Phase:                 newPhase,
		ContainerStatus:       "stopped",
		Activity:              "",
		RetainedActivity:      preStopRetained,
		RetainedMessage:       preStopMessage,
		SuspendReason:         suspendReason,
		ClearTerminalRemnants: clearRemnants,
		ClearSessionConfirmed: true,
	})
	if err != nil {
		if d.s.stopRunStillCurrent(ctx, agent.ID, stopRunID, opName+" (credential revoke)") {
			d.s.revokeSuspendedCredentials(ctx, agent.ID)
		}
		return err
	}
	if !recorded {
		return nil
	}

	if forced {
		d.s.emitForcedSuspendAudit(ctx, agent, preActionPhase, preActionActivity, newPhase)
	}

	d.s.revokeSuspendedCredentials(ctx, agent.ID)
	d.s.revokeSuspendedRunDelegationGrantsBestEffort(ctx, agent.ID, stopRunID)
	d.s.syncAgentAfterStopRecord(ctx, agent, newPhase, suspendReason)
	if clearRemnants {
		agent.Message = ""
		agent.ExitCode = nil
		agent.ExitReason = ""
		agent.StalledFromActivity = ""
	}
	if fresh := d.s.getAgentBestEffort(ctx, agent.ID, opName); fresh != nil {
		agent.Activity = fresh.Activity
		if clearRemnants {
			agent.Message = fresh.Message
			agent.ExitCode = fresh.ExitCode
			agent.ExitReason = fresh.ExitReason
			agent.StalledFromActivity = fresh.StalledFromActivity
		}
	}

	cond := store.AgentReleaseCond{
		ExpectedRunID:    stopRunID,
		NoStartKindClaim: true,
		NotCounted:       true,
	}
	_, _ = d.s.releaseBrokerQuotaIf(ctx, agent, cond)
	_, _ = d.s.releaseProjectQuotaIf(ctx, agent, cond)
	if isRealThirdPartyLifecycleTransition(preActionPhase, preActionSuspendReason, api.AgentActionSuspend) {
		d.s.notifyThirdPartyLifecycleAction(ctx, agent, api.AgentActionSuspend, opName)
	}
	d.s.events.PublishAgentStatus(withPriorAgentActivity(ctx, preActionActivity), agent)
	return nil
}

func (d substrateSnapshotsDeps) WriteSnapshotDispatchError(w http.ResponseWriter, agent *store.Agent, opName string, err error) {
	if writeRuntimeTargetRefusal(w, err) {
		return
	}
	if errors.Is(err, errSnapshotNotSupported) {
		writeError(w, http.StatusNotImplemented, ErrCodeNotImplemented, err.Error(), nil)
		return
	}
	if errors.Is(err, ErrLifecycleDeferred) {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			fmt.Sprintf("Runtime broker is connected to another Hub replica; retry %s shortly", opName), nil)
		return
	}
	if errors.Is(err, ErrStopRunNotFound) {
		d.s.logStopRunMismatch(agent, opName, err)
		writeError(w, http.StatusConflict, ErrCodeConflict,
			fmt.Sprintf("Agent run changed while dispatching %s; refresh and retry", opName), nil)
		return
	}

	var se *brokerStatusError
	if errors.As(err, &se) {
		msg := se.brokerErrorMessage()
		if msg == "" {
			msg = fmt.Sprintf("Runtime broker rejected %s request", opName)
		}
		switch se.StatusCode {
		case http.StatusBadRequest:
			ValidationError(w, msg, nil)
			return
		case http.StatusNotFound:
			NotFound(w, "Agent")
			return
		case http.StatusConflict:
			writeError(w, http.StatusConflict, ErrCodeConflict, msg, nil)
			return
		case http.StatusNotImplemented:
			writeError(w, http.StatusNotImplemented, ErrCodeNotImplemented, msg, nil)
			return
		case http.StatusServiceUnavailable:
			writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, msg, nil)
			return
		}
	}

	slog.Error("Snapshot lifecycle operation failed on runtime broker",
		"op", opName, "agent_id", agent.ID, "broker_id", agent.RuntimeBrokerID, "error", err)
	RuntimeError(w, fmt.Sprintf("Failed to %s agent", opName))
}

func (d substrateSnapshotsDeps) RedactAgentForResponse(ctx context.Context, agent *store.Agent) store.Agent {
	respAgent := *agent
	respAgent.AppliedConfig, respAgent.PendingConfig = d.s.redactAgentConfigsForResponse(
		agent.AppliedConfig, agent.PendingConfig, canViewAgentEnv(ctx, d.s, agent))
	return respAgent
}

func (s *Server) handleAgentSnapshotTag(w http.ResponseWriter, r *http.Request, id string) {
	substratesnapshots.NewHandlers(substrateSnapshotsDeps{s}).HandleSnapshotTag(w, r, id)
}

func (s *Server) handleAgentRevert(w http.ResponseWriter, r *http.Request, id string) {
	substratesnapshots.NewHandlers(substrateSnapshotsDeps{s}).HandleRevert(w, r, id)
}
