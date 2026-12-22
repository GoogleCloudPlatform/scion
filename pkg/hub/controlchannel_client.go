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
	"bytes"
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
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/agentinterrupt"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/google/uuid"
)

// maxControlChannelBodySize is the maximum body size (in bytes) that can be
// sent through the WebSocket control channel without exceeding the broker's
// read limit. The RequestEnvelope.Body field is base64-encoded in JSON, adding
// ~33% overhead, so the safe body threshold for a 1MB wire limit is ~768KB.
// Requests exceeding this limit are rejected before encoding so callers
// (e.g. HybridBrokerClient) can detect ErrPayloadTooLarge and fall back to
// direct HTTP (issue #165).
const maxControlChannelBodySize = 768 * 1024 // 768KB → ~1MB on wire after base64

// ErrPayloadTooLarge is returned by the control channel client when a request
// body exceeds maxControlChannelBodySize. Callers should use errors.As to
// detect this condition and fall back to direct HTTP rather than propagating
// the error.
type ErrPayloadTooLarge struct {
	Method string
	Path   string
	Size   int
	Limit  int
}

func (e *ErrPayloadTooLarge) Error() string {
	return fmt.Sprintf(
		"control channel payload too large: %s %s body is %d bytes (limit %d); "+
			"use direct HTTP to reach this broker instead (issue #165)",
		e.Method, e.Path, e.Size, e.Limit,
	)
}

// ControlChannelBrokerClient implements RuntimeBrokerClient by tunneling requests
// through the control channel WebSocket connection.
type ControlChannelBrokerClient struct {
	manager controlChannelTunnel
	debug   bool
	signer  brokerRequestSigner
}

type controlChannelTunnel interface {
	IsConnected(brokerID string) bool
	TunnelRequest(ctx context.Context, brokerID string, req *wsprotocol.RequestEnvelope) (*wsprotocol.ResponseEnvelope, error)
}

// NewControlChannelBrokerClient creates a new control channel broker client.
func NewControlChannelBrokerClient(manager *ControlChannelManager, signer brokerRequestSigner, debug bool) *ControlChannelBrokerClient {
	return &ControlChannelBrokerClient{
		manager: manager,
		debug:   debug,
		signer:  signer,
	}
}

// CreateAgent creates an agent via control channel.
func (c *ControlChannelBrokerClient) CreateAgent(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, error) {
	_ = brokerEndpoint // Unused - we tunnel through control channel

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w (%w)", err, errStartRequestNotSent)
	}

	resp, err := c.doRequest(ctx, brokerID, "POST", "/api/v1/agents", "", body)
	if err != nil {
		return nil, err
	}

	var result RemoteAgentResponse
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &result, nil
}

// StartAgent starts an agent via control channel.
func (c *ControlChannelBrokerClient) StartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, error) {
	extras.GatherEnv = false
	extras.CheckEnvOnly = false
	resp, _, err := c.StartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
	return resp, err
}

func (c *ControlChannelBrokerClient) StartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s/start", url.PathEscape(agentID))
	if projectID != "" {
		path += "?projectId=" + url.QueryEscape(projectID)
	}
	path = withRunIDURL(path, extras.RunID)
	path = withDispatchAgentIDURL(ctx, path)

	payload := map[string]interface{}{}
	if task != "" {
		payload["task"] = task
	}
	if projectPath != "" {
		payload["projectPath"] = projectPath
	}
	if projectSlug != "" {
		payload["projectSlug"] = projectSlug
	}
	if harnessConfig != "" {
		payload["harnessConfig"] = harnessConfig
	}
	if harnessConfigID != "" {
		payload["harnessConfigId"] = harnessConfigID
	}
	if harnessConfigHash != "" {
		payload["harnessConfigHash"] = harnessConfigHash
	}
	if len(resolvedEnv) > 0 {
		payload["resolvedEnv"] = resolvedEnv
	}
	if len(resolvedSecrets) > 0 {
		payload["resolvedSecrets"] = resolvedSecrets
	}
	if inlineConfig != nil {
		payload["inlineConfig"] = inlineConfig
	}
	if len(sharedDirs) > 0 {
		payload["sharedDirs"] = sharedDirs
	}
	if sharedWorkspace {
		payload["sharedWorkspace"] = true
	}
	if resume {
		payload["resume"] = true
	}
	// Carry the same dispatch-time metadata create sends, so the broker can
	// attach a working skill resolver and recreate the workspace on every
	// path that can reach ProvisionAgent, not just create.
	applyStartExtras(payload, extras)

	var body []byte
	if len(payload) > 0 {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal request: %w (%w)", err, errStartRequestNotSent)
		}
	}

	resp, err := c.doRequest(ctx, brokerID, "POST", path, "", body)
	if err != nil {
		return nil, nil, err
	}

	if !extras.GatherEnv && !extras.CheckEnvOnly {
		var result RemoteAgentResponse
		if err := json.Unmarshal(resp.Body, &result); err != nil {
			return nil, nil, nil
		}
		return &result, nil, nil
	}

	agentResp, envReqs, err := decodeStartGatherResponse(resp.Body, extras.GatherEnv, extras.CheckEnvOnly)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to decode start gather response: %w", err)
	}
	return agentResp, envReqs, nil
}

// StopAgent stops an agent via control channel.
func (c *ControlChannelBrokerClient) StopAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s/stop", url.PathEscape(agentID))
	query := stopAgentQuery(ctx, projectID, runID)
	_, err := c.doRequest(ctx, brokerID, "POST", path, query, nil)
	return stopAgentError(err, runID)
}

// RestartAgent restarts an agent via control channel.
func (c *ControlChannelBrokerClient) RestartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, error) {
	extras.GatherEnv = false
	extras.CheckEnvOnly = false
	resp, _, err := c.RestartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
	return resp, err
}

// RestartAgentWithGather restarts an agent via control channel and handles 202 env-gather responses.
func (c *ControlChannelBrokerClient) RestartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s/restart", url.PathEscape(agentID))
	query := ""
	if projectID != "" {
		query = "projectId=" + url.QueryEscape(projectID)
	}
	query = withRunIDQuery(query, extras.RunID)
	query = withRecordedRuntimeQuery(ctx, query)
	payload := map[string]interface{}{}
	if len(resolvedEnv) > 0 {
		payload["resolvedEnv"] = resolvedEnv
	}
	// Carry the same dispatch-time metadata the create/start paths send, so
	// the broker can attach a working skill resolver when restart
	// (re-)provisions the agent.
	applyStartExtras(payload, extras)
	var body []byte
	if len(payload) > 0 {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal restart request: %w", err)
		}
	}
	resp, err := c.doRequest(ctx, brokerID, "POST", path, query, body)
	if err != nil {
		return nil, nil, err
	}
	if !extras.GatherEnv {
		// As on HTTP: an undecodable body is not an error.
		var result RemoteAgentResponse
		if err := json.Unmarshal(resp.Body, &result); err != nil {
			return nil, nil, nil
		}
		return &result, nil, nil
	}
	agentResp, envReqs, err := decodeStartGatherResponse(resp.Body, extras.GatherEnv, false)
	if err != nil {
		return nil, nil, nil
	}
	return agentResp, envReqs, nil
}

// ResetAuthAgent injects a fresh auth token into a running agent via the control channel.
func (c *ControlChannelBrokerClient) ResetAuthAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, token, transportToken string) error {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s/reset-auth", url.PathEscape(agentID))
	query := ""
	if projectID != "" {
		query = "projectId=" + url.QueryEscape(projectID)
	}
	query = withRecordedRuntimeQuery(ctx, query)
	body, err := json.Marshal(resetAuthBody(token, transportToken))
	if err != nil {
		return fmt.Errorf("failed to marshal reset-auth request: %w", err)
	}
	_, err = c.doRequest(ctx, brokerID, "POST", path, query, body)
	return err
}

// DeleteAgent deletes an agent via control channel.
func (c *ControlChannelBrokerClient) DeleteAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, opts DeleteAgentOptions) error {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s", url.PathEscape(agentID))
	query := deleteAgentQuery(ctx, projectID, opts)
	_, err := c.doRequest(ctx, brokerID, "DELETE", path, query, nil)
	// A 404 means the broker has no such agent in this project; treat it
	// as an idempotent success, matching the HTTP transport
	// (brokerHTTPTransport.DeleteAgent), unless the broker refused a
	// run-scoped delete because another run holds the name
	// (deleteAgentError, ptone/scion#3080).
	return deleteAgentError(err, opts.RunID)
}

// MessageAgent sends a message to an agent via control channel.
func (c *ControlChannelBrokerClient) MessageAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s/message", url.PathEscape(agentID))
	query := ""
	if projectID != "" {
		query = "projectId=" + url.QueryEscape(projectID)
	}
	query = withRecordedRuntimeQuery(ctx, query)

	body, err := marshalBrokerMessageRequest(ctx, projectID, message, interrupt, structuredMsg)
	if err != nil {
		return err
	}

	_, err = c.doRequest(ctx, brokerID, "POST", path, query, body)
	return err
}

// InterruptAgent sends a message-free interrupt to an agent via control channel.
func (c *ControlChannelBrokerClient) InterruptAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, cancelStatusRelay bool) error {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s/interrupt", url.PathEscape(agentID))
	query := ""
	if projectID != "" {
		query = "projectId=" + url.QueryEscape(projectID)
	}
	query = withRecordedRuntimeQuery(ctx, query)

	body, err := json.Marshal(struct {
		ProjectID         string `json:"project_id,omitempty"`
		CancelStatusRelay bool   `json:"cancel_status_relay,omitempty"`
	}{
		ProjectID:         projectID,
		CancelStatusRelay: cancelStatusRelay,
	})
	if err != nil {
		return err
	}

	resp, err := c.doRequestRaw(ctx, brokerID, "POST", path, query, body)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnprocessableEntity {
		return fmt.Errorf("%w: runtime broker %s returned status 422", agentinterrupt.ErrUnsupported, brokerID)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("runtime broker %s returned status %d: %s", brokerID, resp.StatusCode, string(resp.Body))
	}
	return nil
}

// ExecuteKeys dispatches a typed keys request to a runtime broker's dedicated
// keys route via the control channel. It implements agentkeys.BrokerClient
// and is single-attempt: no reconnect resend on a mid-flight failure.
//
// Three pre-send failure classes — the connection check, the marshal/tunnel
// body-size checks, and building+signing the request envelope
// (c.buildRequestHeaders) — are all proven before anything is transmitted, so
// each is reported as agentkeys.ErrNotDispatched (there is no HTTP fallback
// or durable queue for keys, unlike MessageAgent's ErrMessageDeferred). This
// method deliberately does not go through c.doRequestRaw, which folds
// signing into the same call as the tunnel round trip and would make a
// signing failure indistinguishable from a genuinely uncertain one: only the
// c.manager.TunnelRequest call itself, below, does not prove the broker never
// received or began acting on the request, so only its failure is returned
// as a plain, unclassified error — agentkeys.ClassifyDispatchError maps that
// to OutcomeKeysOutcomeUnknown, the honest "may have run" outcome required by
// .design/agent-keys-contract.md §2.5/§4.3.
func (c *ControlChannelBrokerClient) ExecuteKeys(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req agentkeys.BrokerRequest) (agentkeys.BrokerResult, error) {
	_ = brokerEndpoint
	if !c.manager.IsConnected(brokerID) {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: broker %s not connected via control channel", agentkeys.ErrNotDispatched, brokerID)
	}

	req.ExecuteBefore = req.ExecuteBefore.UTC()
	body, err := json.Marshal(req)
	if err != nil {
		// Proven before anything was sent: no envelope was ever built.
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: failed to marshal keys request: %v", agentkeys.ErrNotDispatched, err)
	}

	path := strings.ReplaceAll(agentkeys.BrokerRoutePath, "{id}", url.PathEscape(agentSlug))
	query := agentkeys.BrokerProjectIDQueryParam + "=" + url.QueryEscape(req.ProjectID)
	query = withRecordedRuntimeQuery(ctx, query)

	if err := checkBodySize(agentkeys.BrokerRouteMethod, path, body); err != nil {
		// Too large to tunnel safely: a Hub-side, pre-send capability limit,
		// not a broker decision, and keys has no HTTP-fallback path to retry
		// through (unlike MessageAgent/HybridBrokerClient). err wraps a
		// *ErrPayloadTooLarge (and errStartRequestNotSent); wrap with %w (not
		// %v) so a caller can still errors.As it out from underneath the
		// ErrNotDispatched wrap.
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: %w", agentkeys.ErrNotDispatched, err)
	}

	// Build and sign the envelope directly here rather than going through
	// doRequestRaw, which repeats the connected/size checks above and folds
	// header-building (signing) in with the tunnel round trip itself. Signing
	// failure (e.g. a missing/expired broker secret) is proven pre-send, the
	// same as the checks above — only the c.manager.TunnelRequest call below
	// can fail after the envelope may have reached the broker, so that is the
	// one call whose error is genuinely uncertain rather than ErrNotDispatched.
	headers, err := c.buildRequestHeaders(ctx, brokerID, agentkeys.BrokerRouteMethod, path, query, body)
	if err != nil {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: failed to sign request: %w", agentkeys.ErrNotDispatched, err)
	}

	envelope := wsprotocol.NewRequestEnvelope(uuid.New().String(), agentkeys.BrokerRouteMethod, path, query, headers, body)
	resp, err := c.manager.TunnelRequest(ctx, brokerID, envelope)
	if err != nil {
		// The tunnel round trip is the one step that may have reached the
		// broker before failing (a reconnect, a lost response, ...): its
		// error is honestly uncertain, not a proven non-dispatch.
		return agentkeys.BrokerResult{}, fmt.Errorf("keys: control channel dispatch failed: %w", err)
	}
	return decodeBrokerKeysResponse(resp.StatusCode, resp.Body, req.OperationID)
}

// DispatchArtifactAppReference sends a typed POST /api/v1/agents/{agent}/app-reference
// request over the broker's control channel.
func (c *ControlChannelBrokerClient) DispatchArtifactAppReference(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, ref artifactapps.AppReferenceDelivery) (artifactapps.DeliveryOutcome, error) {
	_ = brokerEndpoint
	if !c.manager.IsConnected(brokerID) {
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}

	wireReq := agentcontrol.BrokerAppReferenceRequest{
		V:          ref.V,
		ProjectID:  ref.ProjectID,
		AgentID:    ref.AgentID,
		RunID:      ref.RunID,
		ArtifactID: ref.ArtifactID,
		RequestID:  ref.RequestID,
		DeliveryID: ref.DeliveryID,
		LeaseID:    ref.LeaseID,
		ExpiresAt:  ref.ExpiresAt.UTC(),
	}
	body, err := json.Marshal(wireReq)
	if err != nil || len(body) > agentcontrol.MaxAppReferenceRequestBytes {
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}

	path := fmt.Sprintf("/api/v1/agents/%s/%s", url.PathEscape(agentSlug), api.AgentActionAppReference)
	query := "projectId=" + url.QueryEscape(ref.ProjectID)
	query = withRecordedRuntimeQuery(ctx, query)

	if err := checkBodySize(http.MethodPost, path, body); err != nil {
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}
	headers, err := c.buildRequestHeaders(ctx, brokerID, http.MethodPost, path, query, body)
	if err != nil {
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}

	envelope := wsprotocol.NewRequestEnvelope(uuid.New().String(), http.MethodPost, path, query, headers, body)
	resp, err := c.manager.TunnelRequest(ctx, brokerID, envelope)
	if err != nil {
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryAmbiguous}, nil
	}
	return artifactapps.DecodeBrokerAppReferenceOutcome(resp.StatusCode, resp.Body)
}

// CheckAgentPrompt checks if an agent has a non-empty prompt.md file via control channel.
func (c *ControlChannelBrokerClient) CheckAgentPrompt(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string) (bool, error) {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s/has-prompt", url.PathEscape(agentID))
	query := ""
	if projectID != "" {
		query = "projectId=" + url.QueryEscape(projectID)
	}
	query = withRecordedRuntimeQuery(ctx, query)

	resp, err := c.doRequest(ctx, brokerID, "POST", path, query, nil)
	if err != nil {
		return false, err
	}

	var result HasPromptResponse
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return false, fmt.Errorf("failed to decode response: %w", err)
	}

	return result.HasPrompt, nil
}

// CreateAgentWithGather creates an agent and handles 202 env-gather responses via control channel.
func (c *ControlChannelBrokerClient) CreateAgentWithGather(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	_ = brokerEndpoint

	body, err := json.Marshal(req)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal request: %w (%w)", err, errStartRequestNotSent)
	}

	resp, err := c.doRequestRaw(ctx, brokerID, "POST", "/api/v1/agents", "", body)
	if err != nil {
		return nil, nil, err
	}

	if resp.StatusCode >= 400 {
		// Keep the broker's status for the hub handler to relay (#2546 R2).
		return nil, nil, newBrokerStatusError(brokerID, resp.StatusCode, resp.Body, resp.Headers["Retry-After"])
	}

	if resp.StatusCode == http.StatusAccepted {
		var envReqs RemoteEnvRequirementsResponse
		if err := json.Unmarshal(resp.Body, &envReqs); err != nil {
			return nil, nil, fmt.Errorf("failed to decode env requirements: %w", err)
		}
		return nil, &envReqs, nil
	}

	var result RemoteAgentResponse
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return nil, nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &result, nil, nil
}

// GetAgentLogs retrieves agent.log content from a remote runtime broker via control channel.
func (c *ControlChannelBrokerClient) GetAgentLogs(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, tail int) (string, error) {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s/logs", url.PathEscape(agentID))
	query := ""
	if tail > 0 {
		query = fmt.Sprintf("tail=%d", tail)
	}
	if projectID != "" {
		if query != "" {
			query += "&"
		}
		query += "projectId=" + url.QueryEscape(projectID)
	}
	query = withRecordedRuntimeQuery(ctx, query)
	resp, err := c.doRequest(ctx, brokerID, "GET", path, query, nil)
	if err != nil {
		return "", err
	}
	return string(resp.Body), nil
}

// ExecAgent executes a command in an agent via control channel.
func (c *ControlChannelBrokerClient) ExecAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, command []string, timeout int) (string, int, error) {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/agents/%s/exec", url.PathEscape(agentID))
	query := ""
	if projectID != "" {
		query = "projectId=" + url.QueryEscape(projectID)
	}
	query = withRecordedRuntimeQuery(ctx, query)

	body, err := json.Marshal(map[string]interface{}{
		"command": command,
		"timeout": timeout,
	})
	if err != nil {
		return "", 0, fmt.Errorf("failed to marshal request: %w", err)
	}

	resp, err := c.doRequest(ctx, brokerID, "POST", path, query, body)
	if err != nil {
		return "", 0, err
	}

	var result struct {
		Output   string `json:"output"`
		ExitCode int    `json:"exitCode"`
	}
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return "", 0, fmt.Errorf("failed to decode response: %w", err)
	}
	return result.Output, result.ExitCode, nil
}

func (c *ControlChannelBrokerClient) CleanupProject(ctx context.Context, brokerID, brokerEndpoint, projectSlug, projectID string) error {
	_ = brokerEndpoint
	path := fmt.Sprintf("/api/v1/projects/%s", url.PathEscape(projectSlug))
	if projectID != "" {
		path += "?project_id=" + url.QueryEscape(projectID)
	}
	// doRequestRaw, not doRequest: doRequest turns every status >= 400 into
	// an error, 404 included. A 404 is success for an idempotent cleanup, as
	// over HTTP (brokerHTTPTransport.CleanupProject); any other error status
	// is the broker's answer (a 409 keeps its project directory).
	resp, err := c.doRequestRaw(ctx, brokerID, "DELETE", path, "", nil)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		return newBrokerStatusError(brokerID, resp.StatusCode, resp.Body, resp.Headers["Retry-After"])
	}
	return nil
}

// ImageStatus queries a broker's local image state via control channel.
func (c *ControlChannelBrokerClient) ImageStatus(ctx context.Context, brokerID, shortImage, longImage string) (*BrokerImageStatusResponse, error) {
	query := url.Values{}
	if shortImage != "" {
		query.Set("short", shortImage)
	}
	if longImage != "" {
		query.Set("long", longImage)
	}

	resp, err := c.doRequestRaw(ctx, brokerID, "GET", "/api/v1/images/status", query.Encode(), nil)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusNotFound {
		return nil, &BrokerUnsupportedError{StatusCode: resp.StatusCode}
	}
	if resp.StatusCode >= 400 {
		// A plain error, as before; the body goes to the hub log only.
		se := newBrokerStatusError(brokerID, resp.StatusCode, resp.Body, resp.Headers["Retry-After"])
		return nil, errors.New(se.Error())
	}

	var result BrokerImageStatusResponse
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("failed to decode image status response: %w", err)
	}
	return &result, nil
}

// PullImage asks a broker to pull an image via control channel.
// Note: inherits the tunnel's RequestTimeout (brokerRequestTimeout, 180s). Large image pulls
// may exceed this timeout and report an error even though the pull continues
// broker-side. A future async-pull mechanism would address this limitation.
func (c *ControlChannelBrokerClient) PullImage(ctx context.Context, brokerID, image string) error {
	body, err := json.Marshal(map[string]string{"image": image})
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}
	_, err = c.doRequest(ctx, brokerID, "POST", "/api/v1/images/pull", "", body)
	return err
}

// DeleteImage asks a broker to remove a local image via control channel.
func (c *ControlChannelBrokerClient) DeleteImage(ctx context.Context, brokerID, image string) error {
	body, err := json.Marshal(map[string]string{"image": image})
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}
	_, err = c.doRequest(ctx, brokerID, "DELETE", "/api/v1/images/local", "", body)
	return err
}

// checkBodySize returns an error wrapping *ErrPayloadTooLarge (and
// errStartRequestNotSent, see below) if the body is too large to tunnel
// safely through the control channel WebSocket without exceeding the
// broker's read limit. The Body field is base64-encoded in the RequestEnvelope
// JSON, so the actual wire size is roughly len(body)*4/3 plus envelope
// metadata. Callers should use errors.As(err, &ErrPayloadTooLarge{}) to detect
// this condition and fall back to direct HTTP.
func checkBodySize(method, path string, body []byte) error {
	if len(body) > maxControlChannelBodySize {
		// Wrapped with errStartRequestNotSent: this check runs before the
		// request is ever written to the connection, so a start that trips
		// it never reached the broker either. errors.As(err, &ErrPayloadTooLarge{})
		// still works through the wrap.
		return fmt.Errorf("%w (%w)", &ErrPayloadTooLarge{
			Method: method,
			Path:   path,
			Size:   len(body),
			Limit:  maxControlChannelBodySize,
		}, errStartRequestNotSent)
	}
	return nil
}

// doRequestRaw tunnels an HTTP request through the control channel without
// treating non-2xx status codes as errors. Callers are responsible for
// inspecting resp.StatusCode themselves.
func (c *ControlChannelBrokerClient) doRequestRaw(ctx context.Context, brokerID, method, path, query string, body []byte) (*wsprotocol.ResponseEnvelope, error) {
	if !c.manager.IsConnected(brokerID) {
		return nil, fmt.Errorf("broker %s not connected via control channel: %w", brokerID, errStartBrokerNotConnected)
	}

	if err := checkBodySize(method, path, body); err != nil {
		return nil, err
	}

	headers, err := c.buildRequestHeaders(ctx, brokerID, method, path, query, body)
	if err != nil {
		return nil, err
	}

	req := wsprotocol.NewRequestEnvelope(uuid.New().String(), method, path, query, headers, body)
	resp, err := c.manager.TunnelRequest(ctx, brokerID, req)
	if err != nil {
		return nil, fmt.Errorf("control channel request failed: %w", err)
	}

	return resp, nil
}

// doRequest tunnels an HTTP request through the control channel.
func (c *ControlChannelBrokerClient) doRequest(ctx context.Context, brokerID, method, path, query string, body []byte) (*wsprotocol.ResponseEnvelope, error) {
	if !c.manager.IsConnected(brokerID) {
		return nil, fmt.Errorf("broker %s not connected via control channel: %w", brokerID, errStartBrokerNotConnected)
	}

	if err := checkBodySize(method, path, body); err != nil {
		return nil, err
	}

	headers, err := c.buildRequestHeaders(ctx, brokerID, method, path, query, body)
	if err != nil {
		return nil, err
	}

	req := wsprotocol.NewRequestEnvelope(uuid.New().String(), method, path, query, headers, body)
	resp, err := c.manager.TunnelRequest(ctx, brokerID, req)
	if err != nil {
		return nil, fmt.Errorf("control channel request failed: %w", err)
	}

	if resp.StatusCode >= 400 {
		return nil, newBrokerStatusError(brokerID, resp.StatusCode, resp.Body, resp.Headers["Retry-After"])
	}

	return resp, nil
}

// brokerStatusError is returned by doRequest, CreateAgentWithGather and
// brokerHTTPError when the broker answers with an HTTP error status, so
// callers can react to specific codes (e.g. 404 on an idempotent delete)
// instead of parsing the message. RetryAfter is the broker's Retry-After.
//
// Body is the broker's raw answer. It never goes into Error(), because error
// text is copied into client responses and stored messages: Error() names
// only the status and, when well formed, the broker's error code. The body
// reaches the hub log only, rendered by brokerBodyForLog, once, when
// newBrokerStatusError builds the error; LogValue leaves it out.
type brokerStatusError struct {
	StatusCode int
	Body       string
	RetryAfter string
}

func (e *brokerStatusError) Error() string {
	if code := e.brokerErrorCode(); brokerCodePattern.MatchString(code) {
		return fmt.Sprintf("runtime broker returned error %d (%s)", e.StatusCode, code)
	}
	return fmt.Sprintf("runtime broker returned error %d", e.StatusCode)
}

// LogValue renders the error for the hub log as its text, status, code and
// body length, without the body: newBrokerStatusError has already logged
// the body once.
func (e *brokerStatusError) LogValue() slog.Value {
	return slog.GroupValue(append([]slog.Attr{slog.String("text", e.Error())},
		brokerStatusLogAttrs(e.StatusCode, e.Body)...)...)
}

// brokerErrorGenericMessage is the client-facing text used in place of a
// broker answer that carries no JSON error message.
const brokerErrorGenericMessage = "the runtime broker returned an error"

// maxBrokerBodyLogBytes caps how much of a broker's error body is written
// to the hub log; body_len records the full length.
const maxBrokerBodyLogBytes = 2 << 10

// newBrokerStatusError builds the error for a broker's HTTP error answer and
// logs the answer once: the broker id, the status, the broker's error code
// and the capped, rendered body with its full length. A 404 is logged at
// debug level (idempotent deletes and not-found probes answer 404 as a
// matter of course), any other status at warn. Nothing from the request
// (headers included) is logged.
func newBrokerStatusError(brokerID string, status int, body []byte, retryAfter string) *brokerStatusError {
	se := &brokerStatusError{StatusCode: status, Body: string(body), RetryAfter: retryAfter}
	args := []any{slog.String("broker_id", brokerID)}
	for _, a := range brokerStatusLogAttrs(status, se.Body) {
		args = append(args, a)
	}
	args = append(args, slog.String("body", brokerBodyForLog(se.Body)))
	level := slog.LevelWarn
	if status == http.StatusNotFound {
		level = slog.LevelDebug
	}
	slog.Log(context.Background(), level, "runtime broker returned an error", args...)
	return se
}

// brokerStatusLogAttrs returns the log attributes for a broker error answer
// without its body: status, error code (only when well formed) and the full
// body length.
func brokerStatusLogAttrs(status int, body string) []slog.Attr {
	se := brokerStatusError{StatusCode: status, Body: body}
	code := se.brokerErrorCode()
	if !brokerCodePattern.MatchString(code) {
		code = ""
	}
	return []slog.Attr{
		slog.Int("status", status),
		slog.String("code", code),
		slog.Int("body_len", len(body)),
	}
}

// brokerBodyForLog renders a broker error body for the hub log: at most
// maxBrokerBodyLogBytes of it, rendered by renderBrokerText, so the body
// cannot forge or split log lines.
func brokerBodyForLog(body string) string {
	return renderBrokerText(body, maxBrokerBodyLogBytes)
}

// maxBrokerMessageBytes caps a broker's JSON error message relayed to a
// client by brokerErrorMessage.
const maxBrokerMessageBytes = 512

// renderBrokerText renders broker-supplied text with invalid UTF-8, control
// characters (newlines included) and other non-printable runes replaced by
// U+FFFD, and returns at most maxBytes of the RESULT, cut on a rune
// boundary. The budget is on the output because a replaced byte grows to
// the 3-byte U+FFFD; the input pre-cut (also on a rune boundary) only
// bounds the work.
func renderBrokerText(text string, maxBytes int) string {
	if len(text) > maxBytes {
		n := maxBytes
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		text = text[:n]
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size
		if (r == utf8.RuneError && size == 1) || !unicode.IsPrint(r) {
			r = utf8.RuneError
		}
		if b.Len()+utf8.RuneLen(r) > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// isBrokerStatus reports whether err is a broker HTTP error with the given code.
func isBrokerStatus(err error, code int) bool {
	var se *brokerStatusError
	return errors.As(err, &se) && se.StatusCode == code
}

// isBrokerAgentNotFound reports whether err is the broker's 404 answer with
// error code agent_not_found. For a message dispatch this means the broker
// found no running container for the agent.
func isBrokerAgentNotFound(err error) bool {
	var se *brokerStatusError
	if !errors.As(err, &se) || se.StatusCode != http.StatusNotFound {
		return false
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal([]byte(se.Body), &body) == nil && body.Error.Code == ErrCodeAgentNotFound
}

// brokerErrorMessage returns the message from a broker JSON error body
// ({"error":{"message":...}}), capped at maxBrokerMessageBytes and rendered
// by renderBrokerText, or brokerErrorGenericMessage when the body is not in
// that form or its message is empty. The raw body is never returned.
func (e *brokerStatusError) brokerErrorMessage() string {
	if msg, ok := e.brokerErrorRawMessage(); ok {
		return renderBrokerText(msg, maxBrokerMessageBytes)
	}
	return brokerErrorGenericMessage
}

// brokerErrorRawMessage returns the message of a broker JSON error body
// ({"error":{"message":...}}) as sent, and true, when the body decodes
// without error and the message is non-empty. It is the one read of the
// message that both brokerErrorMessage and brokerRecordText use, so the text
// a relay filter judges and the text it renders come from the same decode.
// The result is raw broker text: render it before it leaves the hub.
func (e *brokerStatusError) brokerErrorRawMessage() (string, bool) {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(e.Body), &body); err == nil && body.Error.Message != "" {
		return body.Error.Message, true
	}
	return "", false
}

// brokerErrorCode returns the machine-readable code from a broker JSON error
// body ({"error":{"code":...}}), or "" if the body is not in that form.
// Used by isConfirmedBrokerRejection to tell the broker's own JSON error
// envelope (runtimebroker's writeError) apart from a generic error page a
// proxy or load balancer in front of the broker might return instead.
func (e *brokerStatusError) brokerErrorCode() string {
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(e.Body), &body); err == nil {
		return body.Error.Code
	}
	return ""
}

// brokerErrorDetails returns error.details from a broker JSON error body,
// or nil if the body has none or is not in that form.
func (e *brokerStatusError) brokerErrorDetails() map[string]interface{} {
	var body struct {
		Error struct {
			Details map[string]interface{} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(e.Body), &body); err != nil {
		return nil
	}
	return body.Error.Details
}

func (c *ControlChannelBrokerClient) buildRequestHeaders(ctx context.Context, brokerID, method, path, query string, body []byte) (map[string]string, error) {
	headers := map[string]string{
		"Content-Type": "application/json",
	}

	if c.signer == nil {
		return headers, nil
	}

	tunnelURL := "http://runtime-broker" + path
	if query != "" {
		tunnelURL += "?" + query
	}

	var requestBody io.Reader
	if len(body) > 0 {
		requestBody = bytes.NewReader(body)
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, tunnelURL, requestBody)
	if err != nil {
		return nil, fmt.Errorf("failed to build control channel request for signing: %w (%w)", err, errStartRequestNotSent)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.signer.Sign(ctx, httpReq, brokerID); err != nil {
		return nil, fmt.Errorf("failed to sign control channel request: %w (%w)", err, errStartRequestNotSent)
	}

	for key := range httpReq.Header {
		headers[key] = httpReq.Header.Get(key)
	}

	return headers, nil
}

// HybridBrokerClient tries control channel first, falls back to HTTP.
type HybridBrokerClient struct {
	controlChannel *ControlChannelBrokerClient
	httpClient     RuntimeBrokerClient
	debug          bool
	// statelessLocalBrokers identifies co-located broker identities that are
	// safe to serve from any replica through the local broker HTTP endpoint.
	// Store affinity for these IDs is replica health, not lifecycle ownership.
	statelessLocalBrokers map[string]struct{}
	// affinity returns the believed owning hub instanceID for a broker and
	// whether that owner is alive (last_heartbeat fresh). It is a routing HINT
	// only (correctness comes from durable intent + drain); injected so route()
	// is unit-testable. Nil means "no affinity info" (treated as no owner).
	affinity func(ctx context.Context, brokerID string) (owner string, alive bool)
	// routed, when set (SetConduitRouting), sends the transient operations
	// (logs, exec, images, project cleanup) through the conduit Router
	// first; the control channel and HTTP paths below are the fallback.
	routed *ControlChannelBrokerClient
}

// NewHybridBrokerClient creates a hybrid client that prefers control channel.
func NewHybridBrokerClient(manager *ControlChannelManager, httpClient RuntimeBrokerClient, signer brokerRequestSigner, debug bool) *HybridBrokerClient {
	return &HybridBrokerClient{
		controlChannel: NewControlChannelBrokerClient(manager, signer, debug),
		httpClient:     httpClient,
		debug:          debug,
	}
}

// useControlChannel returns true if we should use control channel for this broker.
func (c *HybridBrokerClient) useControlChannel(brokerID string) bool {
	if c.isStatelessLocalBroker(brokerID) {
		return false
	}
	return c.controlChannel.manager.IsConnected(brokerID)
}

// CreateAgent creates an agent, preferring control channel.
// If the control channel rejects the payload as too large (ErrPayloadTooLarge),
// it falls back to direct HTTP so the agent creation can still succeed.
func (c *HybridBrokerClient) CreateAgent(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, error) {
	if c.useControlChannel(brokerID) {
		resp, err := c.controlChannel.CreateAgent(ctx, brokerID, brokerEndpoint, req)
		if err == nil {
			return resp, nil
		}
		var payloadErr *ErrPayloadTooLarge
		if errors.As(err, &payloadErr) {
			// Payload too large for the WebSocket channel — fall back to HTTP.
			return c.httpClient.CreateAgent(ctx, brokerID, brokerEndpoint, req)
		}
		return nil, err
	}
	return c.httpClient.CreateAgent(ctx, brokerID, brokerEndpoint, req)
}

// StartAgent starts an agent, using route() to decide the delivery path.
// routeLocal uses the control-channel tunnel (unchanged fast path), routeHTTP
// falls back to the broker's HTTP endpoint, and routeForward/routeUndeliverable
// return ErrLifecycleDeferred so the caller can write durable intent + wait.
func (c *HybridBrokerClient) StartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.StartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
	case routeHTTP:
		return c.httpClient.StartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
	default:
		return nil, ErrLifecycleDeferred
	}
}

// errStartEnvGatherUnsupported is returned by HybridBrokerClient when its
// underlying HTTP client does not implement start/restart gather decoding,
// signaling sendStartWithGather/sendRestartWithGather to fall back through the
// sealed sendStart/sendRestart wrappers.
var errStartEnvGatherUnsupported = errors.New("broker client does not support start env gather")

func (c *HybridBrokerClient) StartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.StartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
	case routeHTTP:
		if gc, ok := c.httpClient.(startEnvGatherBrokerClient); ok {
			return gc.StartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
		}
		return nil, nil, errStartEnvGatherUnsupported
	default:
		return nil, nil, ErrLifecycleDeferred
	}
}

// StopAgent stops an agent, using route() to decide the delivery path.
// routeLocal uses the control-channel tunnel, routeHTTP falls back to HTTP,
// and routeForward/routeUndeliverable return ErrLifecycleDeferred.
func (c *HybridBrokerClient) StopAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.StopAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
	case routeHTTP:
		return c.httpClient.StopAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
	default:
		return ErrLifecycleDeferred
	}
}

// RestartAgent restarts an agent, using route() to decide the delivery path.
// routeLocal uses the control-channel tunnel, routeHTTP falls back to HTTP,
// and routeForward/routeUndeliverable return ErrLifecycleDeferred.
func (c *HybridBrokerClient) RestartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.RestartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
	case routeHTTP:
		return c.httpClient.RestartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
	default:
		return nil, ErrLifecycleDeferred
	}
}

func (c *HybridBrokerClient) RestartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.RestartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
	case routeHTTP:
		if gc, ok := c.httpClient.(restartEnvGatherBrokerClient); ok {
			return gc.RestartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
		}
		return nil, nil, errStartEnvGatherUnsupported
	default:
		return nil, nil, ErrLifecycleDeferred
	}
}

// ResetAuthAgent injects a fresh auth token into a running agent, using route()
// to decide the delivery path.
func (c *HybridBrokerClient) ResetAuthAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, token, transportToken string) error {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.ResetAuthAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, token, transportToken)
	case routeHTTP:
		return c.httpClient.ResetAuthAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, token, transportToken)
	default:
		return ErrLifecycleDeferred
	}
}

// DeleteAgent deletes an agent, using route() to decide the delivery path.
// routeLocal uses the control-channel tunnel, routeHTTP falls back to HTTP,
// and routeForward/routeUndeliverable return ErrLifecycleDeferred.
func (c *HybridBrokerClient) DeleteAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, opts DeleteAgentOptions) error {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.DeleteAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, opts)
	case routeHTTP:
		return c.httpClient.DeleteAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, opts)
	default:
		return ErrLifecycleDeferred
	}
}

// MessageAgent sends a message to an agent, using route() to decide the
// delivery path (B3-2). routeLocal uses the control-channel tunnel (unchanged
// fast path), routeHTTP falls back to the broker's HTTP endpoint, routeForward
// returns errMessageForward (wrapping ErrMessageDeferred) so
// HTTPAgentDispatcher forwards synchronously via broker_dispatch +
// scion_broker_cmd, and routeUndeliverable returns ErrMessageDeferred unchanged.
func (c *HybridBrokerClient) MessageAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.MessageAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, message, interrupt, structuredMsg)
	case routeHTTP:
		return c.httpClient.MessageAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, message, interrupt, structuredMsg)
	case routeForward:
		return errMessageForward
	default:
		return ErrMessageDeferred
	}
}

// InterruptAgent sends a message-free interrupt to an agent via control channel
// or direct HTTP, returning ErrBrokerUnavailable when no route is available.
func (c *HybridBrokerClient) InterruptAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, cancelStatusRelay bool) error {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.InterruptAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, cancelStatusRelay)
	case routeHTTP:
		ic, ok := c.httpClient.(interruptBrokerClient)
		if !ok {
			return agentinterrupt.ErrBrokerUnavailable
		}
		return ic.InterruptAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, cancelStatusRelay)
	default:
		return agentinterrupt.ErrBrokerUnavailable
	}
}

// ExecuteKeys dispatches a typed keys request, using route() to decide the
// delivery path. routeLocal tunnels through the control channel, routeHTTP
// falls back to the broker's direct HTTP endpoint. Unlike every lifecycle and
// message method above, routeForward and routeUndeliverable do not defer:
// keys has no durable queue or cross-node forwarding to defer to
// (.design/agent-keys-contract.md §4.1's "no immediate route" rule), so both
// return agentkeys.ErrNotDispatched directly — never ErrLifecycleDeferred or
// ErrMessageDeferred, which would imply a retry/durable-delivery path that
// does not exist for keys. This is also the deployment limit #2184 asks to
// document: in a multi-Hub deployment, a keys request that lands on a Hub
// which does not hold the target broker's control-channel socket returns
// keys_unavailable (503) even when some other Hub is connected to it — there
// is no transparent cross-Hub forwarding for keys (contract AK-29).
func (c *HybridBrokerClient) ExecuteKeys(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req agentkeys.BrokerRequest) (agentkeys.BrokerResult, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.ExecuteKeys(ctx, brokerID, brokerEndpoint, agentSlug, req)
	case routeHTTP:
		keysHTTP, ok := c.httpClient.(agentkeys.BrokerClient)
		if !ok {
			// A wiring defect (the configured HTTP client doesn't implement
			// agentkeys.BrokerClient), not a runtime condition — proven
			// before any request could have been built, so this is
			// consistent with HTTPAgentDispatcher.DispatchAgentKeys treating
			// the same defect as ErrNotDispatched.
			return agentkeys.BrokerResult{}, fmt.Errorf("%w: HTTP client does not support keys dispatch", agentkeys.ErrNotDispatched)
		}
		return keysHTTP.ExecuteKeys(ctx, brokerID, brokerEndpoint, agentSlug, req)
	default:
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: no immediate route to broker %s (routeForward/undeliverable)", agentkeys.ErrNotDispatched, brokerID)
	}
}

// DispatchArtifactAppReference dispatches a typed app-reference request using
// HybridBrokerClient.route(): routeLocal uses the control-channel tunnel,
// routeHTTP uses the authenticated HTTP broker client, and forward-only or
// undeliverable replicas yield the claim (DeliveryDeferred) with no cross-node
// broker_dispatch message queue.
func (c *HybridBrokerClient) DispatchArtifactAppReference(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, ref artifactapps.AppReferenceDelivery) (artifactapps.DeliveryOutcome, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.DispatchArtifactAppReference(ctx, brokerID, brokerEndpoint, agentSlug, ref)
	case routeHTTP:
		appHTTP, ok := c.httpClient.(artifactapps.AppReferenceBrokerClient)
		if !ok {
			return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
		}
		return appHTTP.DispatchArtifactAppReference(ctx, brokerID, brokerEndpoint, agentSlug, ref)
	default:
		// routeForward or routeUndeliverable: yield claim without cross-node
		// broker_dispatch queuing.
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}
}

// CheckAgentPrompt checks if an agent has a non-empty prompt.md file, using
// route() to decide the delivery path. routeLocal uses the control-channel
// tunnel, routeHTTP falls back to HTTP, and routeForward/routeUndeliverable
// return ErrLifecycleDeferred so the caller can write durable intent + wait.
func (c *HybridBrokerClient) CheckAgentPrompt(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string) (bool, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel.CheckAgentPrompt(ctx, brokerID, brokerEndpoint, agentID, projectID)
	case routeHTTP:
		return c.httpClient.CheckAgentPrompt(ctx, brokerID, brokerEndpoint, agentID, projectID)
	default:
		return false, ErrLifecycleDeferred
	}
}

// CreateAgentWithGather creates an agent with env-gather support, using route()
// to decide the delivery path. routeLocal uses the control-channel tunnel,
// routeHTTP falls back to HTTP, and routeForward/routeUndeliverable return
// ErrLifecycleDeferred so the caller can write durable intent + wait.
// If the control channel rejects the payload as too large (ErrPayloadTooLarge),
// it falls back to direct HTTP regardless of the routing decision.
func (c *HybridBrokerClient) CreateAgentWithGather(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		resp, envReqs, err := c.controlChannel.CreateAgentWithGather(ctx, brokerID, brokerEndpoint, req)
		if err == nil {
			return resp, envReqs, nil
		}
		var payloadErr *ErrPayloadTooLarge
		if errors.As(err, &payloadErr) {
			// Payload too large for the WebSocket channel — fall back to HTTP.
			return c.httpClient.CreateAgentWithGather(ctx, brokerID, brokerEndpoint, req)
		}
		return nil, nil, err
	case routeHTTP:
		return c.httpClient.CreateAgentWithGather(ctx, brokerID, brokerEndpoint, req)
	default:
		return nil, nil, ErrLifecycleDeferred
	}
}

// GetAgentLogs retrieves agent.log content, preferring control channel.
func (c *HybridBrokerClient) GetAgentLogs(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, tail int) (string, error) {
	out, done, fallbackReason, err := c.routedGetAgentLogs(ctx, brokerID, brokerEndpoint, agentID, projectID, tail)
	if done {
		return out, err
	}
	if c.useControlChannel(brokerID) {
		c.recordFallbackRPCPath(brokerID, conduit.RPCAgentLogs, brokerRPCPathLegacyControlChannel, fallbackReason)
		return c.controlChannel.GetAgentLogs(ctx, brokerID, brokerEndpoint, agentID, projectID, tail)
	}
	if err := c.routedNoFallbackError(brokerID, brokerEndpoint, conduit.RPCAgentLogs, fallbackReason); err != nil {
		return "", err
	}
	c.recordFallbackRPCPath(brokerID, conduit.RPCAgentLogs, brokerRPCPathDirectHTTP, fallbackReason)
	return c.httpClient.GetAgentLogs(ctx, brokerID, brokerEndpoint, agentID, projectID, tail)
}

// ExecAgent executes a command in an agent, preferring control channel.
func (c *HybridBrokerClient) ExecAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, command []string, timeout int) (string, int, error) {
	out, code, done, fallbackReason, err := c.routedExecAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, command, timeout)
	if done {
		return out, code, err
	}
	if c.useControlChannel(brokerID) {
		c.recordFallbackRPCPath(brokerID, conduit.RPCAgentExec, brokerRPCPathLegacyControlChannel, fallbackReason)
		return c.controlChannel.ExecAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, command, timeout)
	}
	if err := c.routedNoFallbackError(brokerID, brokerEndpoint, conduit.RPCAgentExec, fallbackReason); err != nil {
		return "", 0, err
	}
	c.recordFallbackRPCPath(brokerID, conduit.RPCAgentExec, brokerRPCPathDirectHTTP, fallbackReason)
	return c.httpClient.ExecAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, command, timeout)
}

func (c *HybridBrokerClient) CleanupProject(ctx context.Context, brokerID, brokerEndpoint, projectSlug, projectID string) error {
	done, fallbackReason, err := c.routedCleanupProject(ctx, brokerID, brokerEndpoint, projectSlug, projectID)
	if done {
		return err
	}
	if c.useControlChannel(brokerID) {
		c.recordFallbackRPCPath(brokerID, conduit.RPCProjectCleanup, brokerRPCPathLegacyControlChannel, fallbackReason)
		return c.controlChannel.CleanupProject(ctx, brokerID, brokerEndpoint, projectSlug, projectID)
	}
	if err := c.routedNoFallbackError(brokerID, brokerEndpoint, conduit.RPCProjectCleanup, fallbackReason); err != nil {
		return err
	}
	c.recordFallbackRPCPath(brokerID, conduit.RPCProjectCleanup, brokerRPCPathDirectHTTP, fallbackReason)
	return c.httpClient.CleanupProject(ctx, brokerID, brokerEndpoint, projectSlug, projectID)
}

// brokerImageClient is an optional interface implemented by RuntimeBrokerClient
// implementations that support image operations.
type brokerImageClient interface {
	ImageStatus(ctx context.Context, brokerID, brokerEndpoint, shortImage, longImage string) (*BrokerImageStatusResponse, error)
	PullImage(ctx context.Context, brokerID, brokerEndpoint, image string) error
	DeleteImage(ctx context.Context, brokerID, brokerEndpoint, image string) error
}

// ImageStatus queries a broker's local image state, preferring control channel.
func (c *HybridBrokerClient) ImageStatus(ctx context.Context, brokerID, brokerEndpoint, shortImage, longImage string) (*BrokerImageStatusResponse, error) {
	resp, done, fallbackReason, err := c.routedImageStatus(ctx, brokerID, shortImage, longImage)
	if done {
		return resp, err
	}
	if c.useControlChannel(brokerID) {
		c.recordFallbackRPCPath(brokerID, conduit.RPCImageStatus, brokerRPCPathLegacyControlChannel, fallbackReason)
		return c.controlChannel.ImageStatus(ctx, brokerID, shortImage, longImage)
	}
	if err := c.routedNoFallbackError(brokerID, brokerEndpoint, conduit.RPCImageStatus, fallbackReason); err != nil {
		return nil, err
	}
	c.recordFallbackRPCPath(brokerID, conduit.RPCImageStatus, brokerRPCPathDirectHTTP, fallbackReason)
	if ic, ok := c.httpClient.(brokerImageClient); ok {
		return ic.ImageStatus(ctx, brokerID, brokerEndpoint, shortImage, longImage)
	}
	return nil, fmt.Errorf("HTTP client does not support image status queries")
}

// PullImage asks a broker to pull an image, preferring control channel.
func (c *HybridBrokerClient) PullImage(ctx context.Context, brokerID, brokerEndpoint, image string) error {
	done, fallbackReason, err := c.routedPullImage(ctx, brokerID, image)
	if done {
		return err
	}
	if c.useControlChannel(brokerID) {
		c.recordFallbackRPCPath(brokerID, conduit.RPCImagePull, brokerRPCPathLegacyControlChannel, fallbackReason)
		return c.controlChannel.PullImage(ctx, brokerID, image)
	}
	if err := c.routedNoFallbackError(brokerID, brokerEndpoint, conduit.RPCImagePull, fallbackReason); err != nil {
		return err
	}
	c.recordFallbackRPCPath(brokerID, conduit.RPCImagePull, brokerRPCPathDirectHTTP, fallbackReason)
	if ic, ok := c.httpClient.(brokerImageClient); ok {
		return ic.PullImage(ctx, brokerID, brokerEndpoint, image)
	}
	return fmt.Errorf("HTTP client does not support image pull")
}

// DeleteImage asks a broker to remove a local image, preferring control channel.
func (c *HybridBrokerClient) DeleteImage(ctx context.Context, brokerID, brokerEndpoint, image string) error {
	done, fallbackReason, err := c.routedDeleteImage(ctx, brokerID, image)
	if done {
		return err
	}
	if c.useControlChannel(brokerID) {
		c.recordFallbackRPCPath(brokerID, conduit.RPCImageDelete, brokerRPCPathLegacyControlChannel, fallbackReason)
		return c.controlChannel.DeleteImage(ctx, brokerID, image)
	}
	if err := c.routedNoFallbackError(brokerID, brokerEndpoint, conduit.RPCImageDelete, fallbackReason); err != nil {
		return err
	}
	c.recordFallbackRPCPath(brokerID, conduit.RPCImageDelete, brokerRPCPathDirectHTTP, fallbackReason)
	if ic, ok := c.httpClient.(brokerImageClient); ok {
		return ic.DeleteImage(ctx, brokerID, brokerEndpoint, image)
	}
	return fmt.Errorf("HTTP client does not support image delete")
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
