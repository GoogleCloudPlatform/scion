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

package firepayload

const (
	// DispatchAgentGitHubTokenUserPreferred keeps today's user-preferred token precedence.
	DispatchAgentGitHubTokenUserPreferred = "user_preferred"
	// DispatchAgentGitHubTokenInstallation drops user PATs in favor of the GitHub App installation token (P1c-3).
	DispatchAgentGitHubTokenInstallation = "installation"

	// AgentRoleSource values recorded on dispatch_agent trigger payloads (ptone/scion#9837).
	AgentRoleSourceExplicit            = "explicit"
	AgentRoleSourceInstallationDefault = "installation_default"
	AgentRoleSourceLadder              = "ladder"

	// Hub-applied trigger provenance labels (§5.4). Reserved at authoring; hub wins at fire.
	TriggerLabelKeyTrigger       = "trigger"
	TriggerLabelKeyTriggerEvent  = "trigger_event"
	TriggerLabelKeyTriggerSource = "trigger_source"

	// HubAppliedTriggerLabelCount is the number of hub-applied trigger provenance labels.
	HubAppliedTriggerLabelCount = 3

	// TriggerTemplateSlotGitHubCommentBody is the PhasePre template slot for
	// github.comment action bodies (§7.1).
	TriggerTemplateSlotGitHubCommentBody = "github.comment.body"
)
