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

// Package hub provides the Scion Hub API server.
package hub

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// AuthenticatedBrokerClient is an HTTP-based RuntimeBrokerClient that signs
// outgoing requests with HMAC authentication. This allows the Hub to make
// authenticated requests to Runtime Brokers.
type AuthenticatedBrokerClient struct {
	transport *brokerHTTPTransport
}

// NewAuthenticatedBrokerClient creates a new authenticated broker client.
func NewAuthenticatedBrokerClient(s store.Store, debug bool) *AuthenticatedBrokerClient {
	return &AuthenticatedBrokerClient{
		transport: newBrokerHTTPTransport(debug, &hmacBrokerSigner{store: s}),
	}
}

// CreateAgent creates an agent on a remote runtime broker with HMAC authentication.
func (c *AuthenticatedBrokerClient) CreateAgent(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, error) {
	return c.transport.CreateAgent(ctx, brokerID, brokerEndpoint, req)
}

// StartAgent starts an agent on a remote runtime broker with HMAC authentication.
func (c *AuthenticatedBrokerClient) StartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, error) {
	return c.transport.StartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
}

// StopAgent stops an agent on a remote runtime broker with HMAC authentication.
func (c *AuthenticatedBrokerClient) StopAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	return c.transport.StopAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
}

// RestartAgent restarts an agent on a remote runtime broker with HMAC authentication.
func (c *AuthenticatedBrokerClient) RestartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, error) {
	return c.transport.RestartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
}

// ResetAuthAgent injects a fresh auth token into a running agent with HMAC authentication.
func (c *AuthenticatedBrokerClient) ResetAuthAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, token, transportToken string) error {
	return c.transport.ResetAuthAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, token, transportToken)
}

// DeleteAgent deletes an agent from a remote runtime broker with HMAC authentication.
func (c *AuthenticatedBrokerClient) DeleteAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, opts DeleteAgentOptions) error {
	return c.transport.DeleteAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, opts)
}

// MessageAgent sends a message to an agent on a remote runtime broker with HMAC authentication.
func (c *AuthenticatedBrokerClient) MessageAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error {
	return c.transport.MessageAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, message, interrupt, structuredMsg)
}

// InterruptAgent sends a message-free interrupt to an agent on a remote runtime broker with HMAC authentication.
func (c *AuthenticatedBrokerClient) InterruptAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, cancelStatusRelay bool) error {
	return c.transport.InterruptAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, cancelStatusRelay)
}

// ExecuteKeys dispatches a typed keys request to a remote runtime broker's
// dedicated keys route with HMAC authentication. It implements
// agentkeys.BrokerClient.
func (c *AuthenticatedBrokerClient) ExecuteKeys(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req agentkeys.BrokerRequest) (agentkeys.BrokerResult, error) {
	return c.transport.ExecuteKeys(ctx, brokerID, brokerEndpoint, agentSlug, req)
}

// DispatchArtifactAppReference dispatches a typed app-reference request to a
// remote runtime broker with HMAC authentication. Implements
// artifactapps.AppReferenceBrokerClient.
func (c *AuthenticatedBrokerClient) DispatchArtifactAppReference(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, ref artifactapps.AppReferenceDelivery) (artifactapps.DeliveryOutcome, error) {
	return c.transport.DispatchArtifactAppReference(ctx, brokerID, brokerEndpoint, agentSlug, ref)
}

// CheckAgentPrompt checks if an agent has a non-empty prompt.md file on a remote runtime broker.
func (c *AuthenticatedBrokerClient) CheckAgentPrompt(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string) (bool, error) {
	return c.transport.CheckAgentPrompt(ctx, brokerID, brokerEndpoint, agentID, projectID)
}

// CreateAgentWithGather creates an agent and handles 202 env-gather responses.
func (c *AuthenticatedBrokerClient) CreateAgentWithGather(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	return c.transport.CreateAgentWithGather(ctx, brokerID, brokerEndpoint, req)
}

// StartAgentWithGather starts an agent and handles 202 env-gather responses.
func (c *AuthenticatedBrokerClient) StartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	return c.transport.StartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
}

// RestartAgentWithGather restarts an agent and handles 202 env-gather responses.
func (c *AuthenticatedBrokerClient) RestartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	return c.transport.RestartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
}

// GetAgentLogs retrieves agent.log content from a remote runtime broker with HMAC authentication.
func (c *AuthenticatedBrokerClient) GetAgentLogs(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, tail int) (string, error) {
	return c.transport.GetAgentLogs(ctx, brokerID, brokerEndpoint, agentID, projectID, tail)
}

// ExecAgent executes a command in an agent on a remote runtime broker with HMAC authentication.
func (c *AuthenticatedBrokerClient) ExecAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, command []string, timeout int) (string, int, error) {
	return c.transport.ExecAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, command, timeout)
}

// CleanupProject asks a broker to remove its local hub-managed project directory with HMAC authentication.
func (c *AuthenticatedBrokerClient) CleanupProject(ctx context.Context, brokerID, brokerEndpoint, projectSlug, projectID string) error {
	return c.transport.CleanupProject(ctx, brokerID, brokerEndpoint, projectSlug, projectID)
}

// ImageStatus queries a broker's local image state.
func (c *AuthenticatedBrokerClient) ImageStatus(ctx context.Context, brokerID, brokerEndpoint, shortImage, longImage string) (*BrokerImageStatusResponse, error) {
	return c.transport.ImageStatus(ctx, brokerID, brokerEndpoint, shortImage, longImage)
}

// PullImage asks a broker to pull an image from a remote registry.
func (c *AuthenticatedBrokerClient) PullImage(ctx context.Context, brokerID, brokerEndpoint, image string) error {
	return c.transport.PullImage(ctx, brokerID, brokerEndpoint, image)
}

// DeleteImage asks a broker to remove a local image.
func (c *AuthenticatedBrokerClient) DeleteImage(ctx context.Context, brokerID, brokerEndpoint, image string) error {
	return c.transport.DeleteImage(ctx, brokerID, brokerEndpoint, image)
}

// SnapshotTagAgent requests a snapshot tag on a remote broker with HMAC auth.
func (c *AuthenticatedBrokerClient) SnapshotTagAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string, req SnapshotTagRequest) (*SnapshotTagInfo, error) {
	return c.transport.snapshotTagAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID, req)
}

// RevertAgent requests an in-place revert on a remote broker with HMAC auth.
func (c *AuthenticatedBrokerClient) RevertAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	return c.transport.revertAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
}
