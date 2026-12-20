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

package principal

// Agent token scope values. The AgentTokenScope type itself is declared with
// the principal types in identity.go.
const (
	// ScopeAgentStatusUpdate allows the agent to update its own status.
	ScopeAgentStatusUpdate AgentTokenScope = "agent:status:update"
	// ScopeAgentLogAppend names agent log append. Its permission,
	// agent.log_append, is Reserved: no handler checks it, so the scope
	// grants nothing and is not in DefaultFederationScopes.
	ScopeAgentLogAppend AgentTokenScope = "agent:log:append"
	// ScopeProjectSecretRead allows the agent to read project secrets.
	ScopeProjectSecretRead AgentTokenScope = "project:secret:read"
	// ScopeAgentCreate allows the agent to create sub-agents within the same project.
	ScopeAgentCreate AgentTokenScope = "project:agent:create"
	// ScopeAgentSAAssign allows the agent to assign a GCP service account to
	// an agent within the same project. Split from ScopeAgentCreate
	// (ptone/scion#2339) so the two permissions are granted and checked
	// independently. A JWT minted with the combined ScopeAgentCreate before
	// the split keeps authorizing gcp_service_account.assign until it next
	// refreshes onto the split scopes — see effectiveAgentScopes (authz.go)
	// and CurrentAgentScopeSchema.
	ScopeAgentSAAssign AgentTokenScope = "project:agent:sa_assign"
	// ScopeAgentLifecycle allows the agent to start/stop/restart agents within the same project.
	ScopeAgentLifecycle AgentTokenScope = "project:agent:lifecycle"
	// ScopeAgentNotify allows the agent to create notification subscriptions within the same project.
	ScopeAgentNotify AgentTokenScope = "project:agent:notify"
	// ScopeAgentTokenRefresh allows the agent to refresh its own token before expiry.
	ScopeAgentTokenRefresh AgentTokenScope = "agent:token:refresh"
	// ScopeAgentPortForward allows the agent to register ports and hold port-forward tunnels.
	ScopeAgentPortForward AgentTokenScope = "agent:port:forward"
	// ScopeIdentityToken grants the ability to request OIDC identity tokens.
	ScopeIdentityToken AgentTokenScope = "agent:identity:token"
	// ScopeProjectRead grants read access to project resources (agents, templates,
	// skills, harness configs, projects). Enforced by checkAgentReadScope().
	ScopeProjectRead AgentTokenScope = "project:read"
	// ScopeProjectTemplateWrite allows the agent to create and update templates
	// within its own project. Deliberately excludes deletion: publishing a
	// template is recoverable, removing one another agent depends on is not.
	//
	// Granted only to agent-role-full, whose holders can already create agents.
	// An agent that can spawn progeny can already determine what those agents
	// do; being able to publish the template it spawns them from is the same
	// authority expressed once instead of per-agent.
	ScopeProjectTemplateWrite AgentTokenScope = "project:template:write"
	// ScopeProjectSkillWrite allows the agent to create and update (publish
	// versions of) skills within its own project (skill.create, skill.update).
	// On the Hub, skill.update also authorizes project-skill metadata edits and
	// version deprecation, even though the CLI agent-mode allowlist only exposes
	// `skills publish`. Deliberately excludes deletion and global/user scopes.
	// Ceiling-optional (ceilingOptionalRoleScopes) so existing UAT ceilings
	// and project-member creators still fit agent-role-full; tokens minted
	// under ceilings that allow skill.create and skill.update carry it.
	ScopeProjectSkillWrite AgentTokenScope = "project:skill:write"
	// ScopeProjectArtifactRead allows the agent to use the artifact service
	// to read artifacts (artifact.read). It is a ceiling-optional role scope
	// (ceilingOptionalRoleScopes): readonly, baseline and full carry it, but
	// a mint drops it when the source ceiling lacks artifact.read, so tokens
	// issued under ceilings that predate artifacts do not gain it.
	// The hub's artifacts.Host does not serve an agent whose token lacks it,
	// whatever artifact grants exist.
	ScopeProjectArtifactRead AgentTokenScope = "project:artifact:read"
	// ScopeProjectArtifactWrite allows the agent to publish artifacts, and
	// new versions of them, homed in its own project (artifact.create).
	// Deliberately excludes deletion and grant management, and carries no
	// reserved permission (artifact.update is Reserved: nothing checks it).
	// Minted for the baseline and full agent roles (ScopesForRole).
	ScopeProjectArtifactWrite AgentTokenScope = "project:artifact:write"
	// ScopeProjectArtifactRequestReview allows the agent to request reviews on
	// artifacts it owns in its own project (artifact.request_review,
	// ptone/scion#5548). Ceiling-optional (ceilingOptionalRoleScopes) so legacy
	// delegation chains and UAT ceilings that predate it still fit baseline and
	// full without a ceiling violation; minted alongside ScopeProjectArtifactWrite
	// when the source ceiling allows artifact.request_review.
	ScopeProjectArtifactRequestReview AgentTokenScope = "project:artifact:request_review"
	// ScopeProjectArtifactAppPublish allows the agent to opt an HTML artifact
	// version it owns in its own project into interactive app mode during
	// finalize (artifact.app.publish, ptone/scion#12159). Ceiling-optional so
	// existing agents and legacy ceilings keep ordinary publication.
	ScopeProjectArtifactAppPublish AgentTokenScope = "project:artifact:app:publish"
	// ScopeProjectArtifactAppRespond allows the owning agent to fetch active
	// interactive app requests delivered to it and submit typed responses
	// (artifact.app.respond, ptone/scion#12159). Ceiling-optional.
	ScopeProjectArtifactAppRespond AgentTokenScope = "project:artifact:app:respond"
	// ScopeSystemOneEvaluate allows the agent to run standalone System One
	// evaluations in its own opted-in project (system_one.evaluate,
	// ptone/scion#10138). Ceiling-optional (ceilingOptionalRoleScopes) so legacy
	// delegation chains and UAT ceilings that predate it still fit baseline and
	// full without a ceiling violation; never granted to readonly or none.
	ScopeSystemOneEvaluate AgentTokenScope = "system_one:evaluate"
	// ScopeAgentSetMessageMode allows the agent to change message mode
	// for agents within the same project.
	ScopeAgentSetMessageMode AgentTokenScope = "project:agent:set_message_mode"
	// ScopeGCPTokenPrefix is the prefix for GCP token scopes.
	// Full scope format: "project:gcp:token:<sa-id>"
	ScopeGCPTokenPrefix = "project:gcp:token:"
)

// GCPTokenScopeForSA returns the full GCP token scope string for a given service account ID.
func GCPTokenScopeForSA(saID string) AgentTokenScope {
	return AgentTokenScope(ScopeGCPTokenPrefix + saID)
}
