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

package mcpclientauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
)

// MaxBrokerResponseBytes bounds the maximum response payload accepted from a
// runtime broker for any MCP client auth operation.
const MaxBrokerResponseBytes = 64 * 1024

// BrokerTransport executes a single MCP client auth request against a runtime
// broker over HTTP or the WebSocket control-channel tunnel.
type BrokerTransport interface {
	Do(ctx context.Context, brokerID, brokerEndpoint, method, path, query string, reqBody any) (int, []byte, error)
}

// BrokerClient implements mcpauth.BrokerClient over a BrokerTransport.
type BrokerClient struct {
	transport BrokerTransport
}

var _ mcpauth.BrokerClient = (*BrokerClient)(nil)

// NewBrokerClient constructs a BrokerClient over transport.
func NewBrokerClient(transport BrokerTransport) *BrokerClient {
	return &BrokerClient{transport: transport}
}

func brokerPath(agentSlug, sub string) string {
	return "/api/v1/agents/" + url.PathEscape(agentSlug) + "/mcp-auth/" + sub
}

func bindingQuery(b mcpauth.BrokerBinding) string {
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

func decodeBrokerResponse[T any](statusCode int, body []byte) (*T, error) {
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

func (c *BrokerClient) StartMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := c.transport.Do(ctx, brokerID, brokerEndpoint, http.MethodPost,
		brokerPath(agentSlug, "attempts"), "projectId="+url.QueryEscape(req.Binding.ProjectID), req)
	if err != nil {
		return nil, err
	}
	return decodeBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

func (c *BrokerClient) GetMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := c.transport.Do(ctx, brokerID, brokerEndpoint, http.MethodGet,
		brokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)), bindingQuery(binding), nil)
	if err != nil {
		return nil, err
	}
	return decodeBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

func (c *BrokerClient) GetMCPAuthAuthorizationLink(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerAuthLinkRequest) (*mcpauth.AuthorizationLinkResponse, error) {
	status, body, err := c.transport.Do(ctx, brokerID, brokerEndpoint, http.MethodPost,
		brokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)+"/authorization-link"),
		"projectId="+url.QueryEscape(req.Binding.ProjectID), req)
	if err != nil {
		return nil, err
	}
	return decodeBrokerResponse[mcpauth.AuthorizationLinkResponse](status, body)
}

func (c *BrokerClient) CheckMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := c.transport.Do(ctx, brokerID, brokerEndpoint, http.MethodPost,
		brokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)+"/check"),
		"projectId="+url.QueryEscape(req.Binding.ProjectID), req)
	if err != nil {
		return nil, err
	}
	return decodeBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}

func (c *BrokerClient) CancelMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	status, body, err := c.transport.Do(ctx, brokerID, brokerEndpoint, http.MethodDelete,
		brokerPath(agentSlug, "attempts/"+url.PathEscape(attemptID)),
		bindingQuery(req.Binding), req)
	if err != nil {
		return nil, err
	}
	return decodeBrokerResponse[mcpauth.BrokerAttemptReceipt](status, body)
}
