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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const mutationTypeAgentMountsAcknowledged = "agent_mounts_acknowledged"

// AcknowledgeMountsResponse is the Hub and Broker response for
// POST /api/v1/agents/{id}/acknowledge-mounts. It never carries host
// filesystem paths.
type AcknowledgeMountsResponse struct {
	AgentID        string    `json:"agentId,omitempty"`
	Status         string    `json:"status"`
	Agent          string    `json:"agent"`
	ContainerID    string    `json:"containerId,omitempty"`
	MissingIndices []int     `json:"missingIndices,omitempty"`
	BindsDigest    string    `json:"bindsDigest,omitempty"`
	AcknowledgedBy string    `json:"acknowledgedBy,omitempty"`
	AcknowledgedAt time.Time `json:"acknowledgedAt"`
}

// MountAckBrokerClient is the standalone broker-client interface for
// POST /api/v1/agents/{id}/acknowledge-mounts. Keeping it separate from
// RuntimeBrokerClient avoids churning unrelated test doubles while compile-time
// assertions below guarantee every real transport implements it.
type MountAckBrokerClient interface {
	AcknowledgeAgentMounts(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, actorID string) (*AcknowledgeMountsResponse, error)
}

// MountAckDispatcher is the standalone dispatcher interface for
// POST /api/v1/agents/{id}/acknowledge-mounts.
type MountAckDispatcher interface {
	DispatchAgentAcknowledgeMounts(ctx context.Context, agent *store.Agent, actorID string) (*AcknowledgeMountsResponse, error)
}

var (
	_ MountAckBrokerClient = (*HTTPRuntimeBrokerClient)(nil)
	_ MountAckBrokerClient = (*AuthenticatedBrokerClient)(nil)
	_ MountAckBrokerClient = (*ControlChannelBrokerClient)(nil)
	_ MountAckBrokerClient = (*HybridBrokerClient)(nil)
	_ MountAckDispatcher   = (*HTTPAgentDispatcher)(nil)
)

func (t *brokerHTTPTransport) AcknowledgeAgentMounts(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, actorID string) (*AcknowledgeMountsResponse, error) {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/acknowledge-mounts", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID))
	if projectID != "" {
		endpoint += "?projectId=" + url.QueryEscape(projectID)
	}
	endpoint = withRecordedRuntimeURL(ctx, endpoint)
	body, err := json.Marshal(map[string]string{"actorId": actorID})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal acknowledge-mounts request: %w", err)
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, brokerHTTPError(brokerID, resp)
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("failed to read acknowledge-mounts response: %w", err)
	}
	var out AcknowledgeMountsResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("failed to decode acknowledge-mounts response: %w", err)
	}
	return &out, nil
}

// AcknowledgeAgentMounts dispatches acknowledge-mounts over HTTP.
func (c *HTTPRuntimeBrokerClient) AcknowledgeAgentMounts(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, actorID string) (*AcknowledgeMountsResponse, error) {
	return c.transport.AcknowledgeAgentMounts(ctx, brokerID, brokerEndpoint, agentID, projectID, actorID)
}

// AcknowledgeAgentMounts dispatches acknowledge-mounts with HMAC authentication.
func (c *AuthenticatedBrokerClient) AcknowledgeAgentMounts(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, actorID string) (*AcknowledgeMountsResponse, error) {
	return c.transport.AcknowledgeAgentMounts(ctx, brokerID, brokerEndpoint, agentID, projectID, actorID)
}

// AcknowledgeAgentMounts dispatches acknowledge-mounts over the control channel.
func (c *ControlChannelBrokerClient) AcknowledgeAgentMounts(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, actorID string) (*AcknowledgeMountsResponse, error) {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s/acknowledge-mounts", url.PathEscape(agentID))
	query := ""
	if projectID != "" {
		query = "projectId=" + url.QueryEscape(projectID)
	}
	query = withRecordedRuntimeQuery(ctx, query)
	body, err := json.Marshal(map[string]string{"actorId": actorID})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal acknowledge-mounts request: %w", err)
	}
	resp, err := c.doRequest(ctx, brokerID, http.MethodPost, path, query, body)
	if err != nil {
		return nil, err
	}
	var out AcknowledgeMountsResponse
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("failed to decode acknowledge-mounts response: %w", err)
	}
	return &out, nil
}

// AcknowledgeAgentMounts dispatches acknowledge-mounts via control channel or HTTP.
func (c *HybridBrokerClient) AcknowledgeAgentMounts(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, actorID string) (*AcknowledgeMountsResponse, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.AcknowledgeAgentMounts(ctx, brokerID, brokerEndpoint, agentID, projectID, actorID)
	case routeHTTP:
		hc, ok := c.httpClient.(MountAckBrokerClient)
		if !ok {
			return nil, fmt.Errorf("broker HTTP client does not support acknowledge-mounts")
		}
		return hc.AcknowledgeAgentMounts(ctx, brokerID, brokerEndpoint, agentID, projectID, actorID)
	default:
		return nil, ErrLifecycleDeferred
	}
}

// DispatchAgentAcknowledgeMounts forwards an operator mount-hold
// acknowledgement to the agent's assigned Runtime Broker.
func (d *HTTPAgentDispatcher) DispatchAgentAcknowledgeMounts(ctx context.Context, agent *store.Agent, actorID string) (*AcknowledgeMountsResponse, error) {
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return nil, err
	}
	if err := d.placementBackstop(ctx, agent); err != nil {
		return nil, err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)
	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return nil, err
	}
	client, ok := d.client.(MountAckBrokerClient)
	if !ok {
		return nil, fmt.Errorf("runtime broker client does not support acknowledge-mounts")
	}
	return client.AcknowledgeAgentMounts(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, actorID)
}

// handleAgentAcknowledgeMounts serves POST /api/v1/agents/{id}/acknowledge-mounts
// (ptone/scion#7171): a human Hub admin with a session credential acknowledges
// a missing host bind source hold on a running legacy container after the
// Runtime Broker runs a live InspectBindMounts + VerifyRunningContainerBinds
// check. Agent credentials and scoped UATs are refused before anything is read.
func (s *Server) handleAgentAcknowledgeMounts(w http.ResponseWriter, r *http.Request, agentID string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}
	if GetAgentIdentityFromContext(r.Context()) != nil {
		Forbidden(w)
		return
	}
	user, ok := s.requireAdminAt(w, r, authzop.ReasonGovernancePending, "agents.acknowledgeMounts")
	if !ok {
		return
	}
	ctx := r.Context()

	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		writeErrorFromErr(w, err, "Agent")
		return
	}

	disp, ok := s.GetDispatcher().(MountAckDispatcher)
	if !ok || disp == nil {
		RuntimeError(w, "Agent dispatcher does not support acknowledge-mounts")
		return
	}

	resp, err := disp.DispatchAgentAcknowledgeMounts(ctx, agent, user.ID())
	if err != nil {
		var statusErr *brokerStatusError
		if errors.As(err, &statusErr) {
			switch statusErr.StatusCode {
			case http.StatusConflict:
				code := statusErr.brokerErrorCode()
				if code == "" {
					code = ErrCodeConflict
				}
				msg := "Cannot acknowledge mounts"
				var parsed struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				if json.Unmarshal([]byte(statusErr.Body), &parsed) == nil && parsed.Error.Message != "" {
					msg = parsed.Error.Message
				}
				writeError(w, http.StatusConflict, code, msg, nil)
				return
			case http.StatusNotFound:
				NotFound(w, "Agent")
				return
			}
		}
		writeErrorFromErr(w, err, "Agent")
		return
	}
	if resp == nil {
		resp = &AcknowledgeMountsResponse{
			Status:         "acknowledged",
			Agent:          agent.Slug,
			AcknowledgedBy: user.ID(),
			AcknowledgedAt: time.Now().UTC(),
		}
	}
	resp.AgentID = agent.ID
	if resp.AcknowledgedBy == "" {
		resp.AcknowledgedBy = user.ID()
	}

	afterJSON, _ := json.Marshal(map[string]interface{}{
		"status":          resp.Status,
		"container_id":    resp.ContainerID,
		"missing_indices": resp.MissingIndices,
		"binds_digest":    resp.BindsDigest,
	})
	record := &store.MutationAuditRecord{
		MutationType:  mutationTypeAgentMountsAcknowledged,
		TargetType:    "agent",
		TargetID:      agent.ID,
		BeforeSummary: `{"state":"unverified"}`,
		AfterSummary:  string(afterJSON),
		Timestamp:     time.Now().UTC(),
	}
	auditActorFromContext(ctx).ApplyActor(record)
	if auditErr := s.store.CreateMutationAudit(ctx, record); auditErr != nil {
		slog.Warn("Failed to record mutation audit for acknowledge-mounts", "agent_id", agent.ID, "error", auditErr)
	}

	writeJSON(w, http.StatusOK, resp)
}
