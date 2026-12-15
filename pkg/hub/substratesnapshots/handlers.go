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

package substratesnapshots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const maxSnapshotRequestBodyBytes = 64 << 10

// Handlers serves the Hub Substrate snapshot-tag and in-place revert endpoints.
type Handlers struct {
	deps Deps
}

// NewHandlers constructs a Handlers backed by deps.
func NewHandlers(deps Deps) *Handlers {
	return &Handlers{deps: deps}
}

// HandleSnapshotTag handles POST /api/v1/agents/{id}/snapshot-tag and
// POST /api/v1/projects/{projectId}/agents/{id}/snapshot-tag.
func (h *Handlers) HandleSnapshotTag(w http.ResponseWriter, r *http.Request, id string) {
	if !h.deps.ExperimentEnabled(experiments.SubstrateSnapshots) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
			fmt.Sprintf("Substrate snapshot tagging is not enabled on this Hub (experiment %s is off)", experiments.SubstrateSnapshots),
			map[string]interface{}{"experiment": experiments.SubstrateSnapshots})
		return
	}

	var req SnapshotTagRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSnapshotRequestBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			apierr.ValidationError(w, "snapshot-tag request body is required", nil)
			return
		}
		apierr.BadRequest(w, fmt.Sprintf("invalid snapshot-tag request body: %v", err))
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		apierr.BadRequest(w, "invalid snapshot-tag request body: trailing data")
		return
	}
	if err := api.ValidateSubstrateTagName(req.Name); err != nil {
		apierr.ValidationError(w, err.Error(), map[string]interface{}{"field": "name"})
		return
	}

	ctx := r.Context()
	if req.Published && !h.deps.AuthorizePublishedSnapshotTag(ctx) {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
			"Creating a published cross-atespace snapshot tag requires hub.config.update permission from a human principal", nil)
		return
	}

	agent, err := h.deps.GetAgent(ctx, id)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	// Refuse before the run intent changes. A check keeps its intent until
	// it stops, and its broker cannot snapshot it.
	if agent.IsDockerCheck() {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "Docker checks cannot be snapshot-tagged", nil)
		return
	}
	if h.deps.DeleteStopNoop(agent) {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "Agent is being deleted and cannot be snapshot-tagged", nil)
		return
	}
	if h.deps.ReincarnationInFlight(agent) {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "Agent is currently reincarnating and cannot be snapshot-tagged", nil)
		return
	}
	if h.deps.IsManagedAgentRuntime(agent.Runtime) {
		apierr.WriteError(w, http.StatusNotImplemented, apierr.ErrCodeNotImplemented, "Managed agents do not support Substrate snapshot tagging", nil)
		return
	}
	if agent.Phase != string(state.PhaseRunning) && agent.Phase != string(state.PhaseSuspended) {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeValidationError,
			fmt.Sprintf("Cannot snapshot-tag agent in phase %q. Only running or suspended agents can be snapshot-tagged.", agent.Phase), nil)
		return
	}
	if req.Force {
		ctx = h.deps.WithLifecycleSuspendForce(ctx)
	}
	ctx, forced, err := h.deps.NeverSuspendOverride(ctx, agent)
	if err != nil {
		if h.deps.WriteNeverSuspendError(w, agent.ID, err) {
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if !h.deps.CheckPinnedPlacementBroker(ctx, w, agent) {
		return
	}
	if !h.deps.CheckBrokerAvailability(w, r, agent) {
		return
	}

	if !h.deps.HasDispatcher() {
		apierr.ServiceNotReady(w, "Snapshot dispatch is not available yet — the server may still be starting up")
		return
	}
	sd := h.deps.SnapshotDispatcher()
	if sd == nil {
		apierr.WriteError(w, http.StatusNotImplemented, apierr.ErrCodeNotImplemented, "Dispatcher does not support snapshot tagging", nil)
		return
	}
	if err := h.deps.RequireRuntimeBrokerAssigned(agent); err != nil {
		apierr.ServiceNotReady(w, "Agent has no runtime broker assigned — the server may still be starting up")
		return
	}

	// Mirror suspend's client-disconnect resilience and write budget so a
	// client disconnect mid-snapshot never abandons the status/credential/quota
	// finalization after the broker suspends and tags the actor.
	opCtx, cancelOp := h.deps.DetachStopContext(ctx, w)
	defer cancelOp()
	ctx = opCtx

	defer h.deps.BeginLifecycleOp(agent.ID)()

	preActionPhase, preActionSuspendReason, preActionActivity := agent.Phase, agent.SuspendReason, agent.Activity
	supersedes := agent.StartClaimID
	priorIntent, intentAt, err := h.deps.SwapRunIntent(ctx, agent, store.RunIntentStopped)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	stopRunID := agent.RunID
	var tagInfo *SnapshotTagInfo
	err = h.deps.SyncDispatch(ctx, func(dctx context.Context) error {
		var derr error
		tagInfo, derr = sd.DispatchAgentSnapshotTag(dctx, agent, req)
		return derr
	})
	if err != nil {
		h.deps.RevertSnapshotRunIntent(ctx, agent.ID, intentAt, priorIntent)
		h.deps.WriteSnapshotDispatchError(w, agent, "snapshot-tag", err)
		return
	}
	defer h.deps.ReleaseSupersededClaim(ctx, agent.ID, supersedes, intentAt)

	if err := h.deps.FinalizeSuspendedAfterSnapshotOp(ctx, agent, stopRunID, "snapshot-tag", preActionPhase, preActionSuspendReason, preActionActivity, forced); err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if agent.Phase != string(state.PhaseSuspended) {
		if current, gerr := h.deps.GetAgent(ctx, agent.ID); gerr == nil {
			agent = current
		}
	}

	respAgent := h.deps.RedactAgentForResponse(ctx, agent)
	apierr.WriteJSON(w, http.StatusOK, SnapshotTagResponse{
		Agent: &respAgent,
		Tag:   tagInfo,
	})
}

// HandleRevert handles POST /api/v1/agents/{id}/revert and
// POST /api/v1/projects/{projectId}/agents/{id}/revert.
func (h *Handlers) HandleRevert(w http.ResponseWriter, r *http.Request, id string) {
	if !h.deps.ExperimentEnabled(experiments.SubstrateSnapshots) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
			fmt.Sprintf("Substrate actor revert is not enabled on this Hub (experiment %s is off)", experiments.SubstrateSnapshots),
			map[string]interface{}{"experiment": experiments.SubstrateSnapshots})
		return
	}

	var req RevertAgentRequest
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSnapshotRequestBodyBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			apierr.BadRequest(w, fmt.Sprintf("invalid revert request body: %v", err))
			return
		} else if err == nil {
			if terr := dec.Decode(&struct{}{}); !errors.Is(terr, io.EOF) {
				apierr.BadRequest(w, "invalid revert request body: trailing data")
				return
			}
		}
	}

	ctx := r.Context()
	agent, err := h.deps.GetAgent(ctx, id)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if agent.IsDockerCheck() {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "Docker checks cannot be reverted", nil)
		return
	}
	if h.deps.DeleteStopNoop(agent) {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "Agent is being deleted and cannot be reverted", nil)
		return
	}
	if h.deps.ReincarnationInFlight(agent) {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "Agent is currently reincarnating and cannot be reverted", nil)
		return
	}
	if h.deps.IsManagedAgentRuntime(agent.Runtime) {
		apierr.WriteError(w, http.StatusNotImplemented, apierr.ErrCodeNotImplemented, "Managed agents do not support Substrate revert", nil)
		return
	}
	if agent.Phase != string(state.PhaseRunning) && agent.Phase != string(state.PhaseSuspended) && agent.Phase != string(state.PhaseError) {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeValidationError,
			fmt.Sprintf("Cannot revert agent in phase %q. Only running, suspended, or error agents can be reverted.", agent.Phase), nil)
		return
	}
	if req.Force {
		ctx = h.deps.WithLifecycleSuspendForce(ctx)
	}
	ctx, forced, err := h.deps.NeverSuspendOverride(ctx, agent)
	if err != nil {
		if h.deps.WriteNeverSuspendError(w, agent.ID, err) {
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if !h.deps.CheckPinnedPlacementBroker(ctx, w, agent) {
		return
	}
	if !h.deps.CheckBrokerAvailability(w, r, agent) {
		return
	}

	if !h.deps.HasDispatcher() {
		apierr.ServiceNotReady(w, "Revert dispatch is not available yet — the server may still be starting up")
		return
	}
	sd := h.deps.SnapshotDispatcher()
	if sd == nil {
		apierr.WriteError(w, http.StatusNotImplemented, apierr.ErrCodeNotImplemented, "Dispatcher does not support in-place revert", nil)
		return
	}
	if err := h.deps.RequireRuntimeBrokerAssigned(agent); err != nil {
		apierr.ServiceNotReady(w, "Agent has no runtime broker assigned — the server may still be starting up")
		return
	}

	opCtx, cancelOp := h.deps.DetachStopContext(ctx, w)
	defer cancelOp()
	ctx = opCtx

	defer h.deps.BeginLifecycleOp(agent.ID)()

	preActionPhase, preActionSuspendReason, preActionActivity := agent.Phase, agent.SuspendReason, agent.Activity
	supersedes := agent.StartClaimID
	priorIntent, intentAt, err := h.deps.SwapRunIntent(ctx, agent, store.RunIntentStopped)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	stopRunID := agent.RunID
	err = h.deps.SyncDispatch(ctx, func(dctx context.Context) error {
		return sd.DispatchAgentRevert(dctx, agent)
	})
	if err != nil {
		h.deps.RevertSnapshotRunIntent(ctx, agent.ID, intentAt, priorIntent)
		h.deps.WriteSnapshotDispatchError(w, agent, "revert", err)
		return
	}
	defer h.deps.ReleaseSupersededClaim(ctx, agent.ID, supersedes, intentAt)

	if err := h.deps.FinalizeSuspendedAfterSnapshotOp(ctx, agent, stopRunID, "revert", preActionPhase, preActionSuspendReason, preActionActivity, forced); err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if agent.Phase != string(state.PhaseSuspended) {
		if current, gerr := h.deps.GetAgent(ctx, agent.ID); gerr == nil {
			agent = current
		}
	}

	respAgent := h.deps.RedactAgentForResponse(ctx, agent)
	apierr.WriteJSON(w, http.StatusOK, RevertAgentResponse{
		Agent:    &respAgent,
		Reverted: true,
	})
}
