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
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const gitSSHUnsupportedByBrokerMsg = "the runtime broker does not support project ssh git keys; upgrade the broker"

// activeSSHCloneURL returns the SSH clone URL this dispatch would clone, or ""
// when neither clone config carries an SSH URL. Matches runtimebroker's
// precedence (GitClone takes precedence over SharedWorkspaceClone).
func activeSSHCloneURL(gitClone, sharedWorkspaceClone *api.GitCloneConfig) string {
	if gitClone != nil && gitClone.URL != "" {
		if isSSHCloneURL(gitClone.URL) {
			return gitClone.URL
		}
		return ""
	}
	if sharedWorkspaceClone != nil && sharedWorkspaceClone.URL != "" && isSSHCloneURL(sharedWorkspaceClone.URL) {
		return sharedWorkspaceClone.URL
	}
	return ""
}

// resolveDispatchGitSSH resolves the project's verified SSH identity for an
// agent dispatch when ALL conditions hold (design §3.9.3, §9):
//  1. experiment git.project_ssh_key is enabled;
//  2. the active clone URL is an SSH URL bound to projectGitRemote
//     (provision.CloneSSHKeyBound);
//  3. the project has a configured SSH key row whose verified secret envelope
//     read succeeds (loadProjectSSHIdentityVerified);
//  4. host keys are resolvable for the URL's host:port (resolveSSHKnownHosts).
//
// When a key would be sent, this also verifies that the target runtime broker
// advertises Capabilities.GitSSHKey; if not, it refuses the dispatch with a
// typed RuntimeTargetRefusal (api.LaunchCodeGitSSHUnsupportedByBroker, HTTP
// 412) before any request is sent to the broker.
//
// A torn rotation read (ErrProjectSSHKeyRotating) or other verified-read error
// fails the dispatch instead of silently falling back to anonymous SSH.
func (d *HTTPAgentDispatcher) resolveDispatchGitSSH(
	ctx context.Context,
	agent *store.Agent,
	projectGitRemote string,
	gitClone, sharedWorkspaceClone *api.GitCloneConfig,
) (*api.ProvisionGitSSH, error) {
	if !d.projectSSHKeyEnabled() {
		return nil, nil
	}
	if agent == nil || agent.ProjectID == "" {
		return nil, nil
	}
	cloneURL := activeSSHCloneURL(gitClone, sharedWorkspaceClone)
	if cloneURL == "" {
		return nil, nil
	}
	if !provision.CloneSSHKeyBound(projectGitRemote, cloneURL) {
		return nil, nil
	}
	host, port, ok := provision.ParseSSHCloneHostPort(cloneURL)
	if !ok {
		return nil, nil
	}
	keyBytes, rowKnownHosts, _, version, err := loadProjectSSHIdentityVerified(ctx, d.store, d.secretBackend, agent.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	khBytes, ok := resolveSSHKnownHosts(rowKnownHosts, host, port)
	if !ok {
		return nil, nil
	}
	if err := d.checkBrokerGitSSHCapability(ctx, agent); err != nil {
		return nil, err
	}
	return &api.ProvisionGitSSH{
		Key:        string(keyBytes),
		KnownHosts: string(khBytes),
		Remote:     projectGitRemote,
		Version:    version,
	}, nil
}

// checkBrokerGitSSHCapability refuses dispatch when the Hub would send
// ProvisionGitSSH to a runtime broker that does not advertise
// Capabilities.GitSSHKey (design §3.9.3, §9).
func (d *HTTPAgentDispatcher) checkBrokerGitSSHCapability(ctx context.Context, agent *store.Agent) error {
	if d.store == nil || agent == nil || agent.RuntimeBrokerID == "" {
		return &RuntimeTargetRefusal{
			Code:    api.LaunchCodeGitSSHUnsupportedByBroker,
			Status:  http.StatusPreconditionFailed,
			Message: gitSSHUnsupportedByBrokerMsg,
		}
	}
	broker, err := d.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return fmt.Errorf("failed to load runtime broker for git ssh capability check: %w (%w)", err, errStartRequestNotSent)
	}
	if broker == nil || broker.Capabilities == nil || !broker.Capabilities.GitSSHKey {
		slog.Warn("Dispatch refused: runtime broker lacks gitSshKey capability required for project SSH git key",
			"agent_id", agent.ID,
			"broker_id", agent.RuntimeBrokerID,
			"code", api.LaunchCodeGitSSHUnsupportedByBroker)
		return &RuntimeTargetRefusal{
			Code:    api.LaunchCodeGitSSHUnsupportedByBroker,
			Status:  http.StatusPreconditionFailed,
			Message: gitSSHUnsupportedByBrokerMsg,
			Details: map[string]interface{}{
				"brokerId":   agent.RuntimeBrokerID,
				"capability": "gitSshKey",
			},
		}
	}
	return nil
}
