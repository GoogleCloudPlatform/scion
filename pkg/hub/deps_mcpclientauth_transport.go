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
	"fmt"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpclientauth"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
)

var (
	_ mcpauth.BrokerClient              = (*HTTPRuntimeBrokerClient)(nil)
	_ mcpauth.BrokerClient              = (*AuthenticatedBrokerClient)(nil)
	_ mcpauth.BrokerClient              = (*ControlChannelBrokerClient)(nil)
	_ mcpauth.BrokerClient              = (*HybridBrokerClient)(nil)
	_ mcpclientauth.HTTPTransportDeps   = mcpAuthHTTPTransportDeps{}
	_ mcpclientauth.TunnelTransportDeps = mcpAuthTunnelTransportDeps{}
)

// --- HTTP transport adapter ---

type mcpAuthHTTPTransportDeps struct {
	t *brokerHTTPTransport
}

func (d mcpAuthHTTPTransportDeps) ValidateEndpoint(brokerID, brokerEndpoint string) error {
	return brokerEndpointTransportError(brokerID, brokerEndpoint)
}

func (d mcpAuthHTTPTransportDeps) WithRecordedRuntimeURL(ctx context.Context, endpoint string) string {
	return withRecordedRuntimeURL(ctx, endpoint)
}

func (d mcpAuthHTTPTransportDeps) SignRequest(ctx context.Context, req *http.Request, brokerID string) error {
	if d.t.signer == nil {
		return nil
	}
	return d.t.signer.Sign(ctx, req, brokerID)
}

func (d mcpAuthHTTPTransportDeps) DoKeysRequest(req *http.Request) (*http.Response, error) {
	return d.t.keysClient.Do(req)
}

func (t *brokerHTTPTransport) mcpAuthClient() *mcpclientauth.BrokerClient {
	return mcpclientauth.NewHTTPBrokerClient(mcpAuthHTTPTransportDeps{t: t})
}

// --- HTTPRuntimeBrokerClient ---

func (c *HTTPRuntimeBrokerClient) StartMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.mcpAuthClient().StartMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, req)
}

func (c *HTTPRuntimeBrokerClient) GetMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.mcpAuthClient().GetMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, binding)
}

func (c *HTTPRuntimeBrokerClient) GetMCPAuthAuthorizationLink(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerAuthLinkRequest) (*mcpauth.AuthorizationLinkResponse, error) {
	return c.transport.mcpAuthClient().GetMCPAuthAuthorizationLink(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *HTTPRuntimeBrokerClient) CheckMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.mcpAuthClient().CheckMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *HTTPRuntimeBrokerClient) CancelMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.mcpAuthClient().CancelMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

// --- AuthenticatedBrokerClient ---

func (c *AuthenticatedBrokerClient) StartMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.mcpAuthClient().StartMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, req)
}

func (c *AuthenticatedBrokerClient) GetMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.mcpAuthClient().GetMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, binding)
}

func (c *AuthenticatedBrokerClient) GetMCPAuthAuthorizationLink(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerAuthLinkRequest) (*mcpauth.AuthorizationLinkResponse, error) {
	return c.transport.mcpAuthClient().GetMCPAuthAuthorizationLink(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *AuthenticatedBrokerClient) CheckMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.mcpAuthClient().CheckMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *AuthenticatedBrokerClient) CancelMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.transport.mcpAuthClient().CancelMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

// --- ControlChannelBrokerClient ---

type mcpAuthTunnelTransportDeps struct {
	c *ControlChannelBrokerClient
}

func (d mcpAuthTunnelTransportDeps) IsConnected(brokerID string) bool {
	return d.c.manager.IsConnected(brokerID)
}

func (d mcpAuthTunnelTransportDeps) WithRecordedRuntimeQuery(ctx context.Context, query string) string {
	return withRecordedRuntimeQuery(ctx, query)
}

func (d mcpAuthTunnelTransportDeps) CheckBodySize(method, path string, body []byte) error {
	return checkBodySize(method, path, body)
}

func (d mcpAuthTunnelTransportDeps) BuildRequestHeaders(ctx context.Context, brokerID, method, path, query string, body []byte) (map[string]string, error) {
	return d.c.buildRequestHeaders(ctx, brokerID, method, path, query, body)
}

func (d mcpAuthTunnelTransportDeps) TunnelRequest(ctx context.Context, brokerID string, env *wsprotocol.RequestEnvelope) (*wsprotocol.ResponseEnvelope, error) {
	return d.c.manager.TunnelRequest(ctx, brokerID, env)
}

func (c *ControlChannelBrokerClient) mcpAuthClient() *mcpclientauth.BrokerClient {
	return mcpclientauth.NewTunnelBrokerClient(mcpAuthTunnelTransportDeps{c: c})
}

func (c *ControlChannelBrokerClient) StartMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.mcpAuthClient().StartMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, req)
}

func (c *ControlChannelBrokerClient) GetMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.mcpAuthClient().GetMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, binding)
}

func (c *ControlChannelBrokerClient) GetMCPAuthAuthorizationLink(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerAuthLinkRequest) (*mcpauth.AuthorizationLinkResponse, error) {
	return c.mcpAuthClient().GetMCPAuthAuthorizationLink(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *ControlChannelBrokerClient) CheckMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.mcpAuthClient().CheckMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
}

func (c *ControlChannelBrokerClient) CancelMCPAuthAttempt(ctx context.Context, brokerID, brokerEndpoint, agentSlug, attemptID string, req mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	return c.mcpAuthClient().CancelMCPAuthAttempt(ctx, brokerID, brokerEndpoint, agentSlug, attemptID, req)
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
