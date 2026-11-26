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
	"net/http"
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Suspend modes a broker reports for a suspend dispatch.
const (
	// suspendModeNative: the runtime checkpointed the agent and released its
	// compute; the agent stays resumable.
	suspendModeNative = "native"
	// suspendModeStop: the agent was stopped, as by a stop dispatch. It is
	// also the mode of a response that names none (a broker whose runtime
	// cannot suspend natively answers its suspend route as a stop).
	suspendModeStop = "stop"
)

// maxSuspendResponseBytes caps how much of a successful broker suspend
// response is read. The response is a small JSON object
// ({"suspendMode":"native"}) or a stop's response; a larger body is
// truncated, fails to decode, and is read as a stop.
const maxSuspendResponseBytes = 64 << 10

// SuspendOutcome is what the broker reported for a suspend dispatch.
type SuspendOutcome struct {
	// Mode is "native" when the runtime suspended the agent natively, and
	// "stop" when the agent was stopped.
	Mode string
}

// stopOutcome is the outcome of a suspend carried out as a stop.
func stopOutcome() SuspendOutcome { return SuspendOutcome{Mode: suspendModeStop} }

// brokerSuspendClient is implemented by AuthenticatedBrokerClient,
// HTTPRuntimeBrokerClient, ControlChannelBrokerClient and HybridBrokerClient.
// It is a separate interface so the RuntimeBrokerClient interface, and every
// fake of it, is unchanged; a client without it suspends by stopping.
type brokerSuspendClient interface {
	SuspendAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) (SuspendOutcome, error)
}

// agentSuspendDispatcher is implemented by HTTPAgentDispatcher. It is a
// separate interface so the AgentDispatcher interface, and every fake of it,
// is unchanged; a dispatcher without it suspends by stopping.
type agentSuspendDispatcher interface {
	DispatchAgentSuspend(ctx context.Context, agent *store.Agent) (SuspendOutcome, error)
}

// suspendAgentPath is the broker's suspend route for agentID.
func suspendAgentPath(agentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/suspend", url.PathEscape(agentID))
}

// parseSuspendOutcome reads a successful broker suspend response. Only an
// explicit {"suspendMode":"native"} is a native suspend; an empty,
// undecodable or stop-shaped body (an older broker, or one whose runtime
// cannot suspend natively) is a stop.
func parseSuspendOutcome(body []byte) SuspendOutcome {
	var resp struct {
		SuspendMode string `json:"suspendMode"`
	}
	if len(body) == 0 || json.Unmarshal(body, &resp) != nil {
		return stopOutcome()
	}
	if resp.SuspendMode == suspendModeNative {
		return SuspendOutcome{Mode: suspendModeNative}
	}
	return stopOutcome()
}

// isUnsupportedSuspendRoute reports whether err indicates an older runtime
// broker that does not implement POST /api/v1/agents/{id}/suspend (405, 501,
// or an unknown-action 404 — never a run_mismatch 404). Callers fall back to
// StopAgent so enabling hub.native_suspend during a rolling broker upgrade
// keeps stopping agents on older brokers.
func isUnsupportedSuspendRoute(err error) bool {
	var se *brokerStatusError
	if !errors.As(err, &se) {
		return false
	}
	if se.StatusCode == http.StatusMethodNotAllowed || se.StatusCode == http.StatusNotImplemented {
		return true
	}
	if se.StatusCode == http.StatusNotFound {
		return se.brokerErrorCode() != api.BrokerErrorCodeRunMismatch
	}
	return false
}

// suspendAgent posts to the broker's suspend route with the same query a
// stop sends. Errors are classified as for a stop (stopAgentError), so a
// run-scoped suspend of a run the broker no longer holds is
// ErrStopRunNotFound; an unsupported suspend route on an older broker falls
// back to StopAgent.
func (t *brokerHTTPTransport) suspendAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) (SuspendOutcome, error) {
	endpoint := strings.TrimSuffix(brokerEndpoint, "/") + suspendAgentPath(agentID)
	if query := stopAgentQuery(ctx, projectID, runID); query != "" {
		endpoint += "?" + query
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, nil)
	if err != nil {
		return stopOutcome(), fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		berr := brokerHTTPError(brokerID, resp)
		if isUnsupportedSuspendRoute(berr) {
			_ = resp.Body.Close()
			return stopOutcome(), t.StopAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
		}
		return stopOutcome(), stopAgentError(berr, runID)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxSuspendResponseBytes))
	return parseSuspendOutcome(body), nil
}

// SuspendAgent suspends an agent on a remote runtime broker with HMAC
// authentication.
func (c *AuthenticatedBrokerClient) SuspendAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) (SuspendOutcome, error) {
	return c.transport.suspendAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
}

// SuspendAgent suspends an agent on a remote runtime broker.
func (c *HTTPRuntimeBrokerClient) SuspendAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) (SuspendOutcome, error) {
	return c.transport.suspendAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
}

// SuspendAgent suspends an agent via the control channel.
func (c *ControlChannelBrokerClient) SuspendAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) (SuspendOutcome, error) {
	_ = brokerEndpoint
	query := stopAgentQuery(ctx, projectID, runID)
	resp, err := c.doRequest(ctx, brokerID, http.MethodPost, suspendAgentPath(agentID), query, nil)
	if err != nil {
		if isUnsupportedSuspendRoute(err) {
			return stopOutcome(), c.StopAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
		}
		return stopOutcome(), stopAgentError(err, runID)
	}
	if resp == nil {
		return stopOutcome(), nil
	}
	return parseSuspendOutcome(resp.Body), nil
}

// SuspendAgent suspends an agent, routed as StopAgent is: routeLocal uses
// the control-channel tunnel, routeHTTP falls back to HTTP, and
// routeForward/routeUndeliverable return ErrLifecycleDeferred.
func (c *HybridBrokerClient) SuspendAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) (SuspendOutcome, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.SuspendAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
	case routeHTTP:
		return suspendViaClient(ctx, c.httpClient, brokerID, brokerEndpoint, agentID, projectID, runID)
	default:
		return stopOutcome(), ErrLifecycleDeferred
	}
}

// suspendViaClient suspends through client when it can, and otherwise
// stops the agent (outcome "stop").
func suspendViaClient(ctx context.Context, client RuntimeBrokerClient, brokerID, brokerEndpoint, agentID, projectID, runID string) (SuspendOutcome, error) {
	if sc, ok := client.(brokerSuspendClient); ok {
		return sc.SuspendAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
	}
	return stopOutcome(), client.StopAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
}

// DispatchAgentSuspend suspends an agent on the runtime broker through its
// suspend route. It mirrors DispatchAgentStop: the same assignment check,
// placement backstop, endpoint and run ID, and a cross-node dispatch
// (ErrLifecycleDeferred) is handed to the owning node as a deferred stop.
// A client that cannot suspend stops the agent instead.
func (d *HTTPAgentDispatcher) DispatchAgentSuspend(ctx context.Context, agent *store.Agent) (SuspendOutcome, error) {
	if _, ok := d.client.(brokerSuspendClient); !ok {
		return stopOutcome(), d.dispatchAgentStop(ctx, agent)
	}
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return stopOutcome(), err
	}
	// Flat placement backstop (requirePinnedPlacement): first after the
	// assignment check, before any store write or broker call.
	if err := d.placementBackstop(ctx, agent); err != nil {
		return stopOutcome(), err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)
	ctx = withDispatchAgentID(ctx, agent.ID)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return stopOutcome(), err
	}

	// As for a stop, the row's run ID scopes the suspend to that run
	// (ptone/scion#2550), and the broker's run_mismatch 404 comes back as
	// ErrStopRunNotFound.
	outcome, err := suspendViaClient(ctx, d.client, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, agent.RunID)
	if errors.Is(err, ErrLifecycleDeferred) {
		// The owning node carries out a stop intent: deferred lifecycle
		// intents have no suspend operation.
		outcome, err = stopOutcome(), d.deferredStop(ctx, agent)
	}
	if err != nil {
		return stopOutcome(), err
	}
	if outcome.Mode != suspendModeNative {
		// A confirmed stop, as in DispatchAgentStop.
		d.clearCloudRunNative(ctx, agent)
	}
	return outcome, nil
}

// suspendDispatcher returns d as an agentSuspendDispatcher when
// hub.native_suspend is on and d supports native suspend, or nil when
// callers should fall back to DispatchAgentStop.
func (s *Server) suspendDispatcher(d AgentDispatcher) agentSuspendDispatcher {
	if s.experimentEnabled(experiments.NativeSuspend) {
		if sd, ok := d.(agentSuspendDispatcher); ok {
			return sd
		}
	}
	return nil
}
