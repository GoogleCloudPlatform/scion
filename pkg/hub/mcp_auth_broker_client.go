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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/google/uuid"
)

var (
	_ mcpauth.BrokerClient = (*HTTPRuntimeBrokerClient)(nil)
	_ mcpauth.BrokerClient = (*AuthenticatedBrokerClient)(nil)
	_ mcpauth.BrokerClient = (*ControlChannelBrokerClient)(nil)
	_ mcpauth.BrokerClient = (*HybridBrokerClient)(nil)
)

const maxMCPAuthBrokerResponseBytes = 64 * 1024

func mcpAuthBrokerPath(agentSlug, sub string) string {
	return "/api/v1/agents/" + url.PathEscape(agentSlug) + "/mcp-auth/" + sub
}

func mcpAuthBindingQuery(b mcpauth.BrokerBinding) string {
	q := url.Values{}
	if b.HubID != "" {
		q.Set("hubId", b.HubID)
	}
	if b.ProjectID != "" {
		q.Set("projectId", b.ProjectID)
	}
	if b.AgentID != "" {
		q.Set("agentId", b.AgentID)
	}
	if b.ContainerID != "" {
		q.Set("containerId", b.ContainerID)
	}
	if b.AgentRunID != "" {
		q.Set("agentRunId", b.AgentRunID)
	}
	if b.AgentGeneration != 0 {
		q.Set("agentGeneration", strconv.Itoa(b.AgentGeneration))
	}
	if b.ConfigSHA256 != "" {
		q.Set("configSha256", b.ConfigSHA256)
	}
	if b.ProcessNonce != "" {
		q.Set("processNonce", b.ProcessNonce)
	}
	if b.ServerName != "" {
		q.Set("serverName", b.ServerName)
	}
	return q.Encode()
}

func decodeMCPAuthBrokerResponse[T any](statusCode int, body []byte) (*T, error) {
	if statusCode >= 200 && statusCode < 300 {
		var out T
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, fmt.Errorf("mcp-auth: invalid broker response JSON: %w", err)
		}
		return &out, nil
	}
	var be mcpauth.BrokerError
	if err := json.Unmarshal(body, &be); err == nil && be.ErrorCode != "" {
		be.StatusCode = statusCode
		return nil, &be
	}
	if statusCode == http.StatusNotFound {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusUnprocessableEntity,
			ErrorCode:  mcpauth.ErrUnsupportedRuntime,
			Message:    "runtime broker does not support MCP client auth",
		}
	}
	return nil, fmt.Errorf("mcp-auth: broker returned HTTP %d", statusCode)
}

func (t *brokerHTTPTransport) doMCPAuthHTTP(ctx context.Context, brokerID, brokerEndpoint, method, path, query string, reqBody any) (int, []byte, error) {
	if brokerEndpoint == "" || !strings.Contains(brokerEndpoint, "://") {
		return 0, nil, fmt.Errorf("runtime broker %q has no HTTP endpoint configured", brokerID)
	}
	if err := brokerEndpointTransportError(brokerID, brokerEndpoint); err != nil {
		return 0, nil, err
	}
	var bodyBytes []byte
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal mcp-auth request: %w", err)
		}
		bodyBytes = b
	}
	endpoint := strings.TrimSuffix(brokerEndpoint, "/") + path
	if query != "" {
		endpoint += "?" + query
	}
	endpoint = withRecordedRuntimeURL(ctx, endpoint)

	var reader io.Reader
	if len(bodyBytes) > 0 {
		reader = bytes.NewReader(bodyBytes)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, nil, err
	}
	if len(bodyBytes) > 0 {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if t.signer != nil {
		if err := t.signer.Sign(ctx, httpReq, brokerID); err != nil {
			return 0, nil, fmt.Errorf("sign mcp-auth request: %w", err)
		}
	}
	httpReq.GetBody = nil

	resp, err := t.keysClient.Do(httpReq)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxMCPAuthBrokerResponseBytes+1))
	if err != nil {
		return 0, nil, err
	}
	if len(respBytes) > maxMCPAuthBrokerResponseBytes {
		return 0, nil, fmt.Errorf("mcp-auth: broker response exceeded %d bytes", maxMCPAuthBrokerResponseBytes)
	}
	return resp.StatusCode, respBytes, nil
}

func (t *brokerHTTPTransport) StartMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := t.doMCPAuthHTTP(ctx, brokerID, brokerEndpoint, http.MethodPost,
		mcpAuthBrokerPath(agentSlug, "attempts"), "projectId="+url.QueryEscape(req.Binding.ProjectID), req)
	if err != nil {
		return nil, err
	}
	return decodeMCPAuthBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

func (t *brokerHTTPTransport) GetMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := t.doMCPAuthHTTP(ctx, brokerID, brokerEndpoint, http.MethodGet,
		mcpAuthBrokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)), mcpAuthBindingQuery(binding), nil)
	if err != nil {
		return nil, err
	}
	return decodeMCPAuthBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

func (t *brokerHTTPTransport) GetMCPAuthAuthorizationLink(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerAuthLinkRequest) (*mcpauth.AuthorizationLinkResponse, error) {
	status, body, err := t.doMCPAuthHTTP(ctx, brokerID, brokerEndpoint, http.MethodPost,
		mcpAuthBrokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)+"/authorization-link"),
		"projectId="+url.QueryEscape(req.Binding.ProjectID), req)
	if err != nil {
		return nil, err
	}
	return decodeMCPAuthBrokerResponse[mcpauth.AuthorizationLinkResponse](status, body)
}

func (t *brokerHTTPTransport) CheckMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := t.doMCPAuthHTTP(ctx, brokerID, brokerEndpoint, http.MethodPost,
		mcpAuthBrokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)+"/check"),
		"projectId="+url.QueryEscape(req.Binding.ProjectID), req)
	if err != nil {
		return nil, err
	}
	return decodeMCPAuthBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

func (t *brokerHTTPTransport) CancelMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := t.doMCPAuthHTTP(ctx, brokerID, brokerEndpoint, http.MethodDelete,
		mcpAuthBrokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)),
		mcpAuthBindingQuery(req.Binding), req)
	if err != nil {
		return nil, err
	}
	return decodeMCPAuthBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

// --- HTTPRuntimeBrokerClient ---

func (c *HTTPRuntimeBrokerClient) StartMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.StartMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, req)
}

func (c *HTTPRuntimeBrokerClient) GetMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.GetMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, binding)
}

func (c *HTTPRuntimeBrokerClient) GetMCPAuthAuthorizationLink(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerAuthLinkRequest) (*mcpauth.AuthorizationLinkResponse, error) {
	return c.transport.GetMCPAuthAuthorizationLink(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *HTTPRuntimeBrokerClient) CheckMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.CheckMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *HTTPRuntimeBrokerClient) CancelMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.CancelMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

// --- AuthenticatedBrokerClient ---

func (c *AuthenticatedBrokerClient) StartMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.StartMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, req)
}

func (c *AuthenticatedBrokerClient) GetMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.GetMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, binding)
}

func (c *AuthenticatedBrokerClient) GetMCPAuthAuthorizationLink(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerAuthLinkRequest) (*mcpauth.AuthorizationLinkResponse, error) {
	return c.transport.GetMCPAuthAuthorizationLink(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *AuthenticatedBrokerClient) CheckMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.CheckMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *AuthenticatedBrokerClient) CancelMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.CancelMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

// --- ControlChannelBrokerClient ---

func (c *ControlChannelBrokerClient) doMCPAuthTunnel(ctx context.Context, brokerID, method, path, query string, reqBody any) (int, []byte, error) {
	if !c.manager.IsConnected(brokerID) {
		return 0, nil, fmt.Errorf("broker %s not connected via control channel", brokerID)
	}
	var body []byte
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal mcp-auth request: %w", err)
		}
		body = b
	}
	query = withRecordedRuntimeQuery(ctx, query)
	if len(body) > 0 {
		if err := checkBodySize(method, path, body); err != nil {
			return 0, nil, err
		}
	}
	headers, err := c.buildRequestHeaders(ctx, brokerID, method, path, query, body)
	if err != nil {
		return 0, nil, fmt.Errorf("sign mcp-auth tunnel request: %w", err)
	}
	env := wsprotocol.NewRequestEnvelope(uuid.New().String(), method, path, query, headers, body)
	resp, err := c.manager.TunnelRequest(ctx, brokerID, env)
	if err != nil {
		return 0, nil, err
	}
	if len(resp.Body) > maxMCPAuthBrokerResponseBytes {
		return 0, nil, fmt.Errorf("mcp-auth: broker tunnel response exceeded %d bytes", maxMCPAuthBrokerResponseBytes)
	}
	return resp.StatusCode, resp.Body, nil
}

func (c *ControlChannelBrokerClient) StartMCPAuthAttempt(ctx context.Context, brokerID, _ string, agentSlug string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := c.doMCPAuthTunnel(ctx, brokerID, http.MethodPost,
		mcpAuthBrokerPath(agentSlug, "attempts"), "projectId="+url.QueryEscape(req.Binding.ProjectID), req)
	if err != nil {
		return nil, err
	}
	return decodeMCPAuthBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

func (c *ControlChannelBrokerClient) GetMCPAuthAttempt(ctx context.Context, brokerID, _ string, agentSlug, attemptID string, binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := c.doMCPAuthTunnel(ctx, brokerID, http.MethodGet,
		mcpAuthBrokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)), mcpAuthBindingQuery(binding), nil)
	if err != nil {
		return nil, err
	}
	return decodeMCPAuthBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

func (c *ControlChannelBrokerClient) GetMCPAuthAuthorizationLink(ctx context.Context, brokerID, _ string, agentSlug, attemptID string, req mcpauth.BrokerAuthLinkRequest) (*mcpauth.AuthorizationLinkResponse, error) {
	status, body, err := c.doMCPAuthTunnel(ctx, brokerID, http.MethodPost,
		mcpAuthBrokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)+"/authorization-link"),
		"projectId="+url.QueryEscape(req.Binding.ProjectID), req)
	if err != nil {
		return nil, err
	}
	return decodeMCPAuthBrokerResponse[mcpauth.AuthorizationLinkResponse](status, body)
}

func (c *ControlChannelBrokerClient) CheckMCPAuthAttempt(ctx context.Context, brokerID, _ string, agentSlug, attemptID string, req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := c.doMCPAuthTunnel(ctx, brokerID, http.MethodPost,
		mcpAuthBrokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)+"/check"),
		"projectId="+url.QueryEscape(req.Binding.ProjectID), req)
	if err != nil {
		return nil, err
	}
	return decodeMCPAuthBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

func (c *ControlChannelBrokerClient) CancelMCPAuthAttempt(ctx context.Context, brokerID, _ string, agentSlug, attemptID string, req mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := c.doMCPAuthTunnel(ctx, brokerID, http.MethodDelete,
		mcpAuthBrokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)),
		mcpAuthBindingQuery(req.Binding), req)
	if err != nil {
		return nil, err
	}
	return decodeMCPAuthBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

// --- HybridBrokerClient ---

func (c *HybridBrokerClient) mcpAuthClient(ctx context.Context, brokerID, brokerEndpoint string) (mcpauth.BrokerClient, error) {
	switch c.route(ctx, brokerID, brokerEndpoint) {
	case routeLocal:
		return c.controlChannel, nil
	case routeHTTP:
		if client, ok := c.httpClient.(mcpauth.BrokerClient); ok {
			return client, nil
		}
		return nil, fmt.Errorf("HTTP broker client does not support MCP client auth")
	default:
		return nil, fmt.Errorf("no immediate route to broker %s", brokerID)
	}
}

func (c *HybridBrokerClient) StartMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	client, err := c.mcpAuthClient(ctx, brokerID, brokerEndpoint)
	if err != nil {
		return nil, err
	}
	return client.StartMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, req)
}

func (c *HybridBrokerClient) GetMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	client, err := c.mcpAuthClient(ctx, brokerID, brokerEndpoint)
	if err != nil {
		return nil, err
	}
	return client.GetMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, binding)
}

func (c *HybridBrokerClient) GetMCPAuthAuthorizationLink(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerAuthLinkRequest) (*mcpauth.AuthorizationLinkResponse, error) {
	client, err := c.mcpAuthClient(ctx, brokerID, brokerEndpoint)
	if err != nil {
		return nil, err
	}
	return client.GetMCPAuthAuthorizationLink(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *HybridBrokerClient) CheckMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	client, err := c.mcpAuthClient(ctx, brokerID, brokerEndpoint)
	if err != nil {
		return nil, err
	}
	return client.CheckMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *HybridBrokerClient) CancelMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	client, err := c.mcpAuthClient(ctx, brokerID, brokerEndpoint)
	if err != nil {
		return nil, err
	}
	return client.CancelMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}
