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

// Package agentinterrupt implements the Hub's message-free agent interrupt
// endpoint (POST /api/v1/agents/{id}/interrupt and project-scoped alias).
package agentinterrupt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// MaxRequestBodyBytes caps the JSON request body for POST .../interrupt.
const MaxRequestBodyBytes = 4096

// Error codes returned by Handle.
const (
	ErrCodeInterruptUnsupported = "interrupt_unsupported"
	ErrCodeAgentNotRunning      = "agent_not_running"
	ErrCodeInvalidState         = "invalid_state"
	ErrCodeBrokerUnavailable    = "broker_unavailable"
	ErrCodeDeliveryFailed       = "delivery_failed"
)

// ErrUnsupported may be returned by DispatchInterrupt when the broker rejects
// interrupt delivery because the target harness does not support it.
var ErrUnsupported = errors.New("agent does not support interrupt")

// ErrBrokerUnavailable may be returned by DispatchInterrupt when no broker or
// control channel is available to reach the agent.
var ErrBrokerUnavailable = errors.New("runtime broker unavailable")

// Request is the optional JSON body for POST /api/v1/agents/{id}/interrupt.
type Request struct {
	// ForceIdle controls whether the Hub forces activity to "idle" after a
	// successful interrupt delivery (and asks sciontool to cancel pending
	// debounced statusrelay updates). Defaults to true when omitted.
	ForceIdle *bool `json:"forceIdle,omitempty"`
}

// Response is the 200 OK JSON body returned by POST /api/v1/agents/{id}/interrupt.
type Response struct {
	Status          string `json:"status"`
	AgentID         string `json:"agentId"`
	Activity        string `json:"activity,omitempty"`
	ActivityUpdated bool   `json:"activityUpdated"`
}

// StatusStore is the narrow store slice needed to force activity to idle and
// re-read the updated agent for SSE publication.
type StatusStore interface {
	UpdateAgentStatus(ctx context.Context, id string, update store.AgentStatusUpdate) error
	GetAgent(ctx context.Context, id string) (*store.Agent, error)
}

// AuditEvent describes one interrupt invocation outcome for structured Hub auditing.
type AuditEvent struct {
	ProjectID       string
	AgentID         string
	Outcome         string
	ForceIdle       bool
	ActivityUpdated bool
}

// Deps supplies the Hub dependencies required by Handle.
type Deps struct {
	Store                   StatusStore
	IsManagedRuntime        func(runtime string) bool
	IsShellAgent            func(agent *store.Agent) bool
	IsReincarnationInFlight func(agent *store.Agent) bool
	IsAgentHeld             func(ctx context.Context, agentID string) (bool, error)
	ResolveHarness          func(ctx context.Context, agent *store.Agent) string
	DispatchInterrupt       func(ctx context.Context, agent *store.Agent, cancelStatusRelay bool) error
	PublishStatus           func(ctx context.Context, priorActivity string, updated *store.Agent)
	RecordAudit             func(ctx context.Context, evt AuditEvent)
}

// IsHarnessInterruptible reports whether the named harness supports
// message-free interrupt delivery: delivery is not disabled (which excludes
// Shell execution containers) and at least one interrupt key or sequence is
// configured.
func IsHarnessInterruptible(resolvedHarness string) bool {
	h, _ := harness.Lookup(resolvedHarness)
	if h == nil {
		return false
	}
	if h.DeliverySpec().Disabled {
		return false
	}
	return len(h.GetInterruptSequence()) > 0 || h.GetInterruptKey() != ""
}

// isActiveWorkActivity reports whether activity is an active-work state that
// forced-idle may transition to idle without clobbering sticky, terminal,
// error, or already-idle states.
func isActiveWorkActivity(activity string) bool {
	switch state.Activity(activity) {
	case state.ActivityWorking, state.ActivityThinking, state.ActivityExecuting, state.ActivityStalled:
		return true
	default:
		return false
	}
}

// Handle executes an authorized POST .../interrupt request for target.
// Caller authorization (authorizeAgentMessage + soft-deleted target redaction)
// must have already succeeded before calling Handle.
func Handle(w http.ResponseWriter, r *http.Request, target *store.Agent, deps Deps) {
	ctx := r.Context()

	req, ok := decodeRequest(w, r)
	if !ok {
		return
	}
	forceIdle := true
	if req.ForceIdle != nil {
		forceIdle = *req.ForceIdle
	}

	recordAudit := func(outcome string, activityUpdated bool) {
		if deps.RecordAudit != nil {
			deps.RecordAudit(ctx, AuditEvent{
				ProjectID:       target.ProjectID,
				AgentID:         target.ID,
				Outcome:         outcome,
				ForceIdle:       forceIdle,
				ActivityUpdated: activityUpdated,
			})
		}
	}

	if deps.IsManagedRuntime != nil && deps.IsManagedRuntime(target.Runtime) {
		recordAudit("unsupported", false)
		apierr.WriteError(w, http.StatusUnprocessableEntity, ErrCodeInterruptUnsupported,
			"Managed runtime agents do not support interrupt", nil)
		return
	}

	if deps.IsShellAgent != nil && deps.IsShellAgent(target) {
		recordAudit("unsupported", false)
		apierr.WriteError(w, http.StatusUnprocessableEntity, ErrCodeInterruptUnsupported,
			"Shell agents do not support interrupt", nil)
		return
	}

	resolvedHarness := ""
	if deps.ResolveHarness != nil {
		resolvedHarness = deps.ResolveHarness(ctx, target)
	}
	if !IsHarnessInterruptible(resolvedHarness) {
		recordAudit("unsupported", false)
		apierr.WriteError(w, http.StatusUnprocessableEntity, ErrCodeInterruptUnsupported,
			"Agent harness does not support interrupt", nil)
		return
	}

	if !target.DeletedAt.IsZero() ||
		target.Phase != string(state.PhaseRunning) ||
		target.Activity == string(state.ActivityInitializing) {
		recordAudit("conflict", false)
		apierr.WriteError(w, http.StatusConflict, ErrCodeAgentNotRunning,
			"Agent must be running and initialized to be interrupted", nil)
		return
	}

	if deps.IsReincarnationInFlight != nil && deps.IsReincarnationInFlight(target) {
		recordAudit("conflict", false)
		apierr.WriteError(w, http.StatusConflict, ErrCodeInvalidState,
			"Agent reincarnation is in flight", nil)
		return
	}

	if target.DeletionHoldsRow(time.Now()) {
		recordAudit("conflict", false)
		apierr.WriteError(w, http.StatusConflict, ErrCodeInvalidState,
			"Agent deletion is in progress", nil)
		return
	}

	if deps.IsAgentHeld != nil {
		held, err := deps.IsAgentHeld(ctx, target.ID)
		if err != nil || held {
			recordAudit("conflict", false)
			apierr.WriteError(w, http.StatusConflict, ErrCodeInvalidState,
				"Agent is currently held", nil)
			return
		}
	}

	if deps.DispatchInterrupt == nil {
		recordAudit("broker_unavailable", false)
		apierr.WriteError(w, http.StatusServiceUnavailable, ErrCodeBrokerUnavailable,
			"Runtime broker dispatcher is unavailable", nil)
		return
	}

	shouldForceIdle := forceIdle && isActiveWorkActivity(target.Activity)

	if err := deps.DispatchInterrupt(ctx, target, shouldForceIdle); err != nil {
		switch {
		case errors.Is(err, ErrUnsupported):
			recordAudit("unsupported", false)
			apierr.WriteError(w, http.StatusUnprocessableEntity, ErrCodeInterruptUnsupported,
				"Agent harness does not support interrupt", nil)
		case errors.Is(err, context.DeadlineExceeded):
			recordAudit("timeout", false)
			apierr.WriteError(w, http.StatusGatewayTimeout, ErrCodeDeliveryFailed,
				"Timed out delivering interrupt to agent", nil)
		case errors.Is(err, ErrBrokerUnavailable):
			recordAudit("broker_unavailable", false)
			apierr.WriteError(w, http.StatusServiceUnavailable, ErrCodeBrokerUnavailable,
				"Runtime broker is unavailable", nil)
		default:
			recordAudit("delivery_failed", false)
			slog.Warn("agent interrupt delivery failed",
				"agent_id", target.ID,
				"project_id", target.ProjectID,
				"error", err)
			apierr.WriteError(w, http.StatusBadGateway, ErrCodeDeliveryFailed,
				"Failed to deliver interrupt to agent", nil)
		}
		return
	}

	activity := target.Activity
	activityUpdated := false
	if shouldForceIdle && deps.Store != nil {
		// Re-check current activity before writing idle so a sticky/error
		// transition reported while the broker call was in flight is preserved.
		canApply := true
		if current, gerr := deps.Store.GetAgent(ctx, target.ID); gerr == nil && current != nil {
			if !isActiveWorkActivity(current.Activity) {
				activity = current.Activity
				canApply = false
			}
		}
		if canApply {
			priorActivity := target.Activity
			err := deps.Store.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
				Activity:           string(state.ActivityIdle),
				ToolName:           "",
				IfPhase:            string(state.PhaseRunning),
				IfRunID:            target.RunID,
				GuardReincarnation: true,
			})
			if err != nil {
				slog.Warn("forced idle after interrupt skipped",
					"agent_id", target.ID,
					"project_id", target.ProjectID,
					"error", err)
			} else {
				activity = string(state.ActivityIdle)
				activityUpdated = true
				if deps.PublishStatus != nil {
					if updated, gerr := deps.Store.GetAgent(ctx, target.ID); gerr == nil && updated != nil {
						activity = updated.Activity
						deps.PublishStatus(ctx, priorActivity, updated)
					}
				}
			}
		}
	}

	recordAudit("interrupted", activityUpdated)

	apierr.WriteJSON(w, http.StatusOK, Response{
		Status:          "interrupted",
		AgentID:         target.ID,
		Activity:        activity,
		ActivityUpdated: activityUpdated,
	})
}

func decodeRequest(w http.ResponseWriter, r *http.Request) (Request, bool) {
	var req Request
	if r.Body == nil {
		return req, true
	}
	limited := io.LimitReader(r.Body, MaxRequestBodyBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"Invalid request body", nil)
		return req, false
	}
	if len(body) > MaxRequestBodyBytes {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"Request body exceeds maximum size", nil)
		return req, false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return req, true
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"Invalid JSON request body", nil)
		return req, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"Unexpected trailing data in request body", nil)
		return req, false
	}
	return req, true
}
