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
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	maxSnapshotRequestBodyBytes  = 64 << 10
	maxSnapshotResponseBodyBytes = 64 << 10
)

// SnapshotTagRequest is the JSON request body for
// POST /api/v1/agents/{id}/snapshot-tag and
// POST /api/v1/projects/{projectId}/agents/{id}/snapshot-tag.
type SnapshotTagRequest struct {
	Name      string `json:"name"`
	Published bool   `json:"published,omitempty"`
	Force     bool   `json:"force,omitempty"`
}

// RevertAgentRequest is the optional JSON request body for
// POST /api/v1/agents/{id}/revert and
// POST /api/v1/projects/{projectId}/agents/{id}/revert.
type RevertAgentRequest struct {
	Force bool `json:"force,omitempty"`
}

// brokerSnapshotTagWireRequest is the strict wire body sent to Runtime Broker's
// POST /api/v1/agents/{id}/snapshot-tag (which rejects unknown fields; Force is
// Hub-only policy).
type brokerSnapshotTagWireRequest struct {
	Name      string `json:"name"`
	Published bool   `json:"published,omitempty"`
}

// SnapshotTagInfo describes a created Agent Substrate snapshot Tag.
type SnapshotTagInfo struct {
	Atespace  string `json:"atespace"`
	Name      string `json:"name"`
	Published bool   `json:"published"`
	Template  string `json:"template,omitempty"`
	State     string `json:"state,omitempty"`
}

// SnapshotTagResponse is the JSON response returned by the Hub snapshot-tag
// endpoint.
type SnapshotTagResponse struct {
	Agent *store.Agent     `json:"agent"`
	Tag   *SnapshotTagInfo `json:"tag"`
}

// RevertAgentResponse is the JSON response returned by the Hub revert endpoint.
type RevertAgentResponse struct {
	Agent    *store.Agent `json:"agent"`
	Reverted bool         `json:"reverted"`
}

// brokerSnapshotClient is implemented by AuthenticatedBrokerClient,
// HTTPRuntimeBrokerClient, ControlChannelBrokerClient, and HybridBrokerClient.
// Keeping it separate from RuntimeBrokerClient leaves existing test doubles
// unchanged.
type brokerSnapshotClient interface {
	SnapshotTagAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string, req SnapshotTagRequest) (*SnapshotTagInfo, error)
	RevertAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error
}

// agentSnapshotDispatcher is implemented by HTTPAgentDispatcher. Keeping it
// separate from AgentDispatcher leaves existing test doubles unchanged.
type agentSnapshotDispatcher interface {
	DispatchAgentSnapshotTag(ctx context.Context, agent *store.Agent, req SnapshotTagRequest) (*SnapshotTagInfo, error)
	DispatchAgentRevert(ctx context.Context, agent *store.Agent) error
}

func snapshotTagAgentPath(agentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/%s", url.PathEscape(agentID), api.AgentActionSnapshotTag)
}

func revertAgentPath(agentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/%s", url.PathEscape(agentID), api.AgentActionRevert)
}

func (t *brokerHTTPTransport) snapshotTagAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string, req SnapshotTagRequest) (*SnapshotTagInfo, error) {
	body, err := json.Marshal(brokerSnapshotTagWireRequest{Name: req.Name, Published: req.Published})
	if err != nil {
		return nil, fmt.Errorf("marshal snapshot-tag request: %w", err)
	}
	endpoint := strings.TrimSuffix(brokerEndpoint, "/") + snapshotTagAgentPath(agentID)
	if query := stopAgentQuery(ctx, projectID, runID); query != "" {
		endpoint += "?" + query
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("failed to send snapshot-tag request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, stopAgentError(brokerHTTPError(brokerID, resp), runID)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshotResponseBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read snapshot-tag response: %w", err)
	}
	var info SnapshotTagInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("decode snapshot-tag response: %w", err)
	}
	return &info, nil
}

func (t *brokerHTTPTransport) revertAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	endpoint := strings.TrimSuffix(brokerEndpoint, "/") + revertAgentPath(agentID)
	if query := stopAgentQuery(ctx, projectID, runID); query != "" {
		endpoint += "?" + query
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to send revert request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return stopAgentError(brokerHTTPError(brokerID, resp), runID)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxSnapshotResponseBodyBytes))
	return nil
}

// SnapshotTagAgent requests a snapshot tag on a remote broker with HMAC auth.
func (c *AuthenticatedBrokerClient) SnapshotTagAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string, req SnapshotTagRequest) (*SnapshotTagInfo, error) {
	return c.transport.snapshotTagAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID, req)
}

// RevertAgent requests an in-place revert on a remote broker with HMAC auth.
func (c *AuthenticatedBrokerClient) RevertAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	return c.transport.revertAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
}

// SnapshotTagAgent requests a snapshot tag on a remote runtime broker.
func (c *HTTPRuntimeBrokerClient) SnapshotTagAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string, req SnapshotTagRequest) (*SnapshotTagInfo, error) {
	return c.transport.snapshotTagAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID, req)
}

// RevertAgent requests an in-place revert on a remote runtime broker.
func (c *HTTPRuntimeBrokerClient) RevertAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	return c.transport.revertAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
}

// SnapshotTagAgent requests a snapshot tag over the broker control channel.
func (c *ControlChannelBrokerClient) SnapshotTagAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string, req SnapshotTagRequest) (*SnapshotTagInfo, error) {
	_ = brokerEndpoint
	body, err := json.Marshal(brokerSnapshotTagWireRequest{Name: req.Name, Published: req.Published})
	if err != nil {
		return nil, fmt.Errorf("marshal snapshot-tag request: %w", err)
	}
	query := stopAgentQuery(ctx, projectID, runID)
	resp, err := c.doRequest(ctx, brokerID, http.MethodPost, snapshotTagAgentPath(agentID), query, body)
	if err != nil {
		return nil, stopAgentError(err, runID)
	}
	var info SnapshotTagInfo
	if resp != nil && len(resp.Body) > 0 {
		if err := json.Unmarshal(resp.Body, &info); err != nil {
			return nil, fmt.Errorf("decode snapshot-tag response: %w", err)
		}
	}
	return &info, nil
}

// RevertAgent requests an in-place revert over the broker control channel.
func (c *ControlChannelBrokerClient) RevertAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	_ = brokerEndpoint
	query := stopAgentQuery(ctx, projectID, runID)
	if _, err := c.doRequest(ctx, brokerID, http.MethodPost, revertAgentPath(agentID), query, nil); err != nil {
		return stopAgentError(err, runID)
	}
	return nil
}

// SnapshotTagAgent routes snapshot-tag to the control channel or HTTP client.
func (c *HybridBrokerClient) SnapshotTagAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string, req SnapshotTagRequest) (*SnapshotTagInfo, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.SnapshotTagAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID, req)
	case routeHTTP:
		sc, ok := c.httpClient.(brokerSnapshotClient)
		if !ok {
			return nil, errSnapshotNotSupported
		}
		return sc.SnapshotTagAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID, req)
	default:
		return nil, ErrLifecycleDeferred
	}
}

// RevertAgent routes revert to the control channel or HTTP client.
func (c *HybridBrokerClient) RevertAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.RevertAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
	case routeHTTP:
		sc, ok := c.httpClient.(brokerSnapshotClient)
		if !ok {
			return errSnapshotNotSupported
		}
		return sc.RevertAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
	default:
		return ErrLifecycleDeferred
	}
}

var errSnapshotNotSupported = errors.New("runtime broker client does not support snapshot operations")

// DispatchAgentSnapshotTag dispatches POST /api/v1/agents/{id}/snapshot-tag to
// the agent's assigned runtime broker.
func (d *HTTPAgentDispatcher) DispatchAgentSnapshotTag(ctx context.Context, agent *store.Agent, req SnapshotTagRequest) (*SnapshotTagInfo, error) {
	sc, ok := d.client.(brokerSnapshotClient)
	if !ok {
		return nil, errSnapshotNotSupported
	}
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return nil, err
	}
	if err := d.placementBackstop(ctx, agent); err != nil {
		return nil, err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)
	ctx = withDispatchAgentID(ctx, agent.ID)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return nil, err
	}
	return sc.SnapshotTagAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, agent.RunID, req)
}

// DispatchAgentRevert dispatches POST /api/v1/agents/{id}/revert to the
// agent's assigned runtime broker.
func (d *HTTPAgentDispatcher) DispatchAgentRevert(ctx context.Context, agent *store.Agent) error {
	sc, ok := d.client.(brokerSnapshotClient)
	if !ok {
		return errSnapshotNotSupported
	}
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return err
	}
	if err := d.placementBackstop(ctx, agent); err != nil {
		return err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)
	ctx = withDispatchAgentID(ctx, agent.ID)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return err
	}
	return sc.RevertAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, agent.RunID)
}

func (s *Server) snapshotDispatcher(d AgentDispatcher) agentSnapshotDispatcher {
	if sd, ok := d.(agentSnapshotDispatcher); ok {
		return sd
	}
	return nil
}

// authorizePublishedSnapshotTag requires a human principal holding
// hub.config.update before creating a cross-atespace published Tag
// (TAG_SCOPE_PUBLISHED). Agent principals and non-admin users are denied.
func (s *Server) authorizePublishedSnapshotTag(ctx context.Context) bool {
	user, ok := GetIdentityFromContext(ctx).(UserIdentity)
	if !ok || user == nil {
		return false
	}
	if s.authzService == nil {
		return false
	}
	decision := s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   Resource{Type: "hub", ID: "hub"},
		Action:     Action("update"),
		Permission: "hub.config.update",
	})
	return decision.Allowed
}

func (s *Server) handleAgentSnapshotTag(w http.ResponseWriter, r *http.Request, id string) {
	if !s.experimentEnabled(experiments.SubstrateSnapshots) {
		writeError(w, http.StatusNotFound, ErrCodeExperimentDisabled,
			fmt.Sprintf("Substrate snapshot tagging is not enabled on this Hub (experiment %s is off)", experiments.SubstrateSnapshots),
			map[string]interface{}{"experiment": experiments.SubstrateSnapshots})
		return
	}

	var req SnapshotTagRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSnapshotRequestBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			ValidationError(w, "snapshot-tag request body is required", nil)
			return
		}
		BadRequest(w, fmt.Sprintf("invalid snapshot-tag request body: %v", err))
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		BadRequest(w, "invalid snapshot-tag request body: trailing data")
		return
	}
	if err := api.ValidateSubstrateTagName(req.Name); err != nil {
		ValidationError(w, err.Error(), map[string]interface{}{"field": "name"})
		return
	}

	ctx := r.Context()
	if req.Published && !s.authorizePublishedSnapshotTag(ctx) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Creating a published cross-atespace snapshot tag requires hub.config.update permission from a human principal", nil)
		return
	}

	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if deleteStopNoop(agent) {
		writeError(w, http.StatusConflict, ErrCodeConflict, "Agent is being deleted and cannot be snapshot-tagged", nil)
		return
	}
	if reincarnationInFlight(agent) {
		writeError(w, http.StatusConflict, ErrCodeConflict, "Agent is currently reincarnating and cannot be snapshot-tagged", nil)
		return
	}
	if isManagedAgentRuntime(agent.Runtime) {
		writeError(w, http.StatusNotImplemented, ErrCodeNotImplemented, "Managed agents do not support Substrate snapshot tagging", nil)
		return
	}
	if agent.Phase != string(state.PhaseRunning) && agent.Phase != string(state.PhaseSuspended) {
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			fmt.Sprintf("Cannot snapshot-tag agent in phase %q. Only running or suspended agents can be snapshot-tagged.", agent.Phase), nil)
		return
	}
	if req.Force {
		ctx = withLifecycleSuspendForce(ctx)
	}
	ctx, forced, err := s.neverSuspendOverride(ctx, agent)
	if err != nil {
		if writeNeverSuspendError(w, agent.ID, err) {
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if _, err := s.pinnedPlacementBroker(ctx, agent); err != nil {
		if !writeRuntimeTargetRefusal(w, err) {
			writeErrorFromErr(w, err, "")
		}
		return
	}
	if !s.checkBrokerAvailability(w, r, agent) {
		return
	}

	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		ServiceNotReady(w, "Snapshot dispatch is not available yet — the server may still be starting up")
		return
	}
	sd := s.snapshotDispatcher(dispatcher)
	if sd == nil {
		writeError(w, http.StatusNotImplemented, ErrCodeNotImplemented, "Dispatcher does not support snapshot tagging", nil)
		return
	}
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		ServiceNotReady(w, "Agent has no runtime broker assigned — the server may still be starting up")
		return
	}

	// Mirror suspend's client-disconnect resilience and write budget so a
	// client disconnect mid-snapshot never abandons the status/credential/quota
	// finalization after the broker suspends and tags the actor.
	opCtx, cancelOp := detachStopFromClient(ctx, stopWriteBudget())
	defer cancelOp()
	ctx = opCtx
	extendWriteDeadline(ctx, w, s.config.WriteTimeout, stopWriteBudget())

	defer s.beginLifecycleOp(agent.ID)()

	preActionPhase, preActionSuspendReason, preActionActivity := agent.Phase, agent.SuspendReason, agent.Activity
	supersedes := agent.StartClaimID
	priorIntent, intentAt, err := s.swapRunIntent(ctx, agent, store.RunIntentStopped)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	stopRunID := agent.RunID
	var tagInfo *SnapshotTagInfo
	err = syncDispatch(ctx, func(dctx context.Context) error {
		var derr error
		tagInfo, derr = sd.DispatchAgentSnapshotTag(dctx, agent, req)
		return derr
	})
	if err != nil {
		s.revertSnapshotRunIntent(ctx, agent.ID, intentAt, priorIntent)
		s.writeSnapshotDispatchError(w, agent, "snapshot-tag", err)
		return
	}
	defer s.releaseSupersededClaim(ctx, agent.ID, supersedes, intentAt)

	if err := s.finalizeSuspendedAfterSnapshotOp(ctx, agent, stopRunID, "snapshot-tag", preActionPhase, preActionSuspendReason, preActionActivity, forced); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if agent.Phase != string(state.PhaseSuspended) {
		if current, gerr := s.store.GetAgent(ctx, agent.ID); gerr == nil {
			agent = current
		}
	}

	respAgent := *agent
	respAgent.AppliedConfig, respAgent.PendingConfig = s.redactAgentConfigsForResponse(agent.AppliedConfig, agent.PendingConfig, canViewAgentEnv(ctx, s, agent))
	writeJSON(w, http.StatusOK, SnapshotTagResponse{
		Agent: &respAgent,
		Tag:   tagInfo,
	})
}

func (s *Server) handleAgentRevert(w http.ResponseWriter, r *http.Request, id string) {
	if !s.experimentEnabled(experiments.SubstrateSnapshots) {
		writeError(w, http.StatusNotFound, ErrCodeExperimentDisabled,
			fmt.Sprintf("Substrate actor revert is not enabled on this Hub (experiment %s is off)", experiments.SubstrateSnapshots),
			map[string]interface{}{"experiment": experiments.SubstrateSnapshots})
		return
	}

	var req RevertAgentRequest
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSnapshotRequestBodyBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			BadRequest(w, fmt.Sprintf("invalid revert request body: %v", err))
			return
		} else if err == nil {
			if terr := dec.Decode(&struct{}{}); !errors.Is(terr, io.EOF) {
				BadRequest(w, "invalid revert request body: trailing data")
				return
			}
		}
	}

	ctx := r.Context()
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if deleteStopNoop(agent) {
		writeError(w, http.StatusConflict, ErrCodeConflict, "Agent is being deleted and cannot be reverted", nil)
		return
	}
	if reincarnationInFlight(agent) {
		writeError(w, http.StatusConflict, ErrCodeConflict, "Agent is currently reincarnating and cannot be reverted", nil)
		return
	}
	if isManagedAgentRuntime(agent.Runtime) {
		writeError(w, http.StatusNotImplemented, ErrCodeNotImplemented, "Managed agents do not support Substrate revert", nil)
		return
	}
	if agent.Phase != string(state.PhaseRunning) && agent.Phase != string(state.PhaseSuspended) && agent.Phase != string(state.PhaseError) {
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			fmt.Sprintf("Cannot revert agent in phase %q. Only running, suspended, or error agents can be reverted.", agent.Phase), nil)
		return
	}
	if req.Force {
		ctx = withLifecycleSuspendForce(ctx)
	}
	ctx, forced, err := s.neverSuspendOverride(ctx, agent)
	if err != nil {
		if writeNeverSuspendError(w, agent.ID, err) {
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if _, err := s.pinnedPlacementBroker(ctx, agent); err != nil {
		if !writeRuntimeTargetRefusal(w, err) {
			writeErrorFromErr(w, err, "")
		}
		return
	}
	if !s.checkBrokerAvailability(w, r, agent) {
		return
	}

	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		ServiceNotReady(w, "Revert dispatch is not available yet — the server may still be starting up")
		return
	}
	sd := s.snapshotDispatcher(dispatcher)
	if sd == nil {
		writeError(w, http.StatusNotImplemented, ErrCodeNotImplemented, "Dispatcher does not support in-place revert", nil)
		return
	}
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		ServiceNotReady(w, "Agent has no runtime broker assigned — the server may still be starting up")
		return
	}

	opCtx, cancelOp := detachStopFromClient(ctx, stopWriteBudget())
	defer cancelOp()
	ctx = opCtx
	extendWriteDeadline(ctx, w, s.config.WriteTimeout, stopWriteBudget())

	defer s.beginLifecycleOp(agent.ID)()

	preActionPhase, preActionSuspendReason, preActionActivity := agent.Phase, agent.SuspendReason, agent.Activity
	supersedes := agent.StartClaimID
	priorIntent, intentAt, err := s.swapRunIntent(ctx, agent, store.RunIntentStopped)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	stopRunID := agent.RunID
	err = syncDispatch(ctx, func(dctx context.Context) error {
		return sd.DispatchAgentRevert(dctx, agent)
	})
	if err != nil {
		s.revertSnapshotRunIntent(ctx, agent.ID, intentAt, priorIntent)
		s.writeSnapshotDispatchError(w, agent, "revert", err)
		return
	}
	defer s.releaseSupersededClaim(ctx, agent.ID, supersedes, intentAt)

	if err := s.finalizeSuspendedAfterSnapshotOp(ctx, agent, stopRunID, "revert", preActionPhase, preActionSuspendReason, preActionActivity, forced); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if agent.Phase != string(state.PhaseSuspended) {
		if current, gerr := s.store.GetAgent(ctx, agent.ID); gerr == nil {
			agent = current
		}
	}

	respAgent := *agent
	respAgent.AppliedConfig, respAgent.PendingConfig = s.redactAgentConfigsForResponse(agent.AppliedConfig, agent.PendingConfig, canViewAgentEnv(ctx, s, agent))
	writeJSON(w, http.StatusOK, RevertAgentResponse{
		Agent:    &respAgent,
		Reverted: true,
	})
}

// revertSnapshotRunIntent restores priorIntent via compare-and-swap on
// (RunIntentStopped, intentAt) when a snapshot-tag or revert dispatch fails so
// intent_stop_backstop does not subsequently terminate a still-running agent.
func (s *Server) revertSnapshotRunIntent(ctx context.Context, agentID string, intentAt time.Time, priorIntent store.RunIntent) {
	if !priorIntent.Valid() || priorIntent == store.RunIntentStopped {
		return
	}
	rctx, cancel := detachedCleanupContext(ctx, createCleanupStoreTimeout)
	defer cancel()
	if _, err := s.store.RevertRunIntent(rctx, agentID, store.RunIntentStopped, intentAt, priorIntent); err != nil {
		s.agentLifecycleLog.Warn("Snapshot lifecycle: restoring prior run intent after failed dispatch failed",
			"agent_id", agentID, "prior_intent", priorIntent, "error", err)
	}
}

func (s *Server) finalizeSuspendedAfterSnapshotOp(ctx context.Context, agent *store.Agent, stopRunID, opName, preActionPhase, preActionSuspendReason, preActionActivity string, forced bool) error {
	s.clearExposedPortsForAgent(ctx, agent.ID)
	preStopRetained := string(state.RetainedSuspendActivity(
		state.Activity(agent.Activity),
		state.Activity(agent.StalledFromActivity),
	))
	newPhase := string(state.PhaseSuspended)
	clearRemnants := opName == "revert"
	recorded, err := s.recordStopStatus(ctx, agent.ID, stopRunID, opName, store.AgentStatusUpdate{
		Phase:                 newPhase,
		ContainerStatus:       "stopped",
		Activity:              "",
		RetainedActivity:      preStopRetained,
		SuspendReason:         string(state.SuspendReasonUser),
		ClearTerminalRemnants: clearRemnants,
	})
	if err != nil {
		if s.stopRunStillCurrent(ctx, agent.ID, stopRunID, opName+" (credential revoke)") {
			s.revokeSuspendedCredentials(ctx, agent.ID)
		}
		return err
	}
	if !recorded {
		return nil
	}

	if forced {
		s.emitForcedSuspendAudit(ctx, agent, preActionPhase, preActionActivity, newPhase)
	}

	s.revokeSuspendedCredentials(ctx, agent.ID)
	s.revokeSuspendedRunDelegationGrantsBestEffort(ctx, agent.ID, stopRunID)
	s.syncAgentAfterStopRecord(ctx, agent, newPhase, string(state.SuspendReasonUser))
	if clearRemnants {
		agent.Message = ""
		agent.ExitCode = nil
		agent.ExitReason = ""
		agent.StalledFromActivity = ""
	}
	if fresh := s.getAgentBestEffort(ctx, agent.ID, opName); fresh != nil {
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
	_, _ = s.releaseBrokerQuotaIf(ctx, agent, cond)
	_, _ = s.releaseProjectQuotaIf(ctx, agent, cond)
	if isRealThirdPartyLifecycleTransition(preActionPhase, preActionSuspendReason, api.AgentActionSuspend) {
		s.notifyThirdPartyLifecycleAction(ctx, agent, api.AgentActionSuspend, opName)
	}
	s.events.PublishAgentStatus(ctx, agent)
	return nil
}

func (s *Server) writeSnapshotDispatchError(w http.ResponseWriter, agent *store.Agent, opName string, err error) {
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
		s.logStopRunMismatch(agent, opName, err)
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
