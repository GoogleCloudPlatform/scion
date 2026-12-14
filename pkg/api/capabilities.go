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

package api

import "strings"

// Hub -> Runtime Broker dispatch capability tokens.
const (
	// HubCapEnvClassifications advertises that the Hub populates three-state
	// EnvClassifications on create, start, and restart dispatches.
	HubCapEnvClassifications = "env_classifications"

	// HubCapGitTokenRemote advertises that the Hub populates
	// Workspace.GitClone.TokenRemote on create, start, and restart dispatches.
	HubCapGitTokenRemote = "git_token_remote"
)

// Runtime Broker -> Agent Image (sciontool) capability tokens carried in
// EnvBrokerCapabilities (SCION_BROKER_CAPABILITIES).
const (
	// BrokerImageCapGitTokenRemote advertises that the Broker (and its
	// dispatching Hub, when Hub-managed) positively populates
	// SCION_GIT_TOKEN_REMOTE when a git token is authorized for the workspace.
	BrokerImageCapGitTokenRemote = "git-token-remote"

	// BrokerImageCapNetnsSetup advertises that the Broker supports
	// runtime-managed metadata interception via the sciontool netns-setup
	// sidecar.
	BrokerImageCapNetnsSetup = "netns-setup"
)

// Agent Image -> Runtime Broker capability tokens carried in the OCI image
// label scion.sciontool.capabilities.
const (
	// ImageCapNetnsSetup advertises that the image's sciontool supports the
	// `sciontool netns-setup` sidecar subcommand.
	ImageCapNetnsSetup = "netns-setup"
)

// CurrentHubCapabilities returns a fresh sorted slice of the Hub -> Broker
// dispatch capability tokens supported by this build.
func CurrentHubCapabilities() []string {
	return []string{
		HubCapEnvClassifications,
		HubCapGitTokenRemote,
	}
}

// RegisteredBrokerImageCapabilities returns a fresh sorted slice of all
// registered Broker -> Image capability tokens.
func RegisteredBrokerImageCapabilities() []string {
	return []string{
		BrokerImageCapGitTokenRemote,
		BrokerImageCapNetnsSetup,
	}
}

// RegisteredImageCapabilities returns a fresh sorted slice of all registered
// Image -> Broker capability tokens.
func RegisteredImageCapabilities() []string {
	return []string{
		ImageCapNetnsSetup,
	}
}

// HasCapability reports whether caps contains target.
func HasCapability(caps []string, target string) bool {
	if target == "" {
		return false
	}
	for _, c := range caps {
		if c == target {
			return true
		}
	}
	return false
}

// HasEnvCapability reports whether a comma-separated capability list (such as
// SCION_BROKER_CAPABILITIES or scion.sciontool.capabilities) contains target.
func HasEnvCapability(raw, target string) bool {
	if raw == "" || target == "" {
		return false
	}
	for _, part := range strings.Split(raw, ",") {
		if strings.TrimSpace(part) == target {
			return true
		}
	}
	return false
}
