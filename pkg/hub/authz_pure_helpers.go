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
	"errors"
	"slices"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// delegationAdoptionPath is the admin endpoint path surfaced in unrecorded-hop
// remediation notes.
const delegationAdoptionPath = "/api/v1/admin/delegation-adoption"

// agentDelegationCreatePermission is the permission of the agent delegation
// issuance operation.
const agentDelegationCreatePermission = "agent.delegation.create"

// agentDelegableUnder reports whether permissionID may be delegated under a
// grant of boundary kind kind: it is in the code-owned policy
// (permissions.AgentDelegableRegistry) and the hub setting does not remove
// it. The setting can only remove (.design/agent-delegation.md §10, §13).
func agentDelegableUnder(narrowing opsettings.AgentDelegationPolicySettings, permissionID string, kind permissions.BoundaryKind) bool {
	return permissions.AgentDelegable(permissionID, kind) && !narrowing.Removes(string(kind), permissionID)
}

// errAgentNotInStanding is the policy refusal returned by agentStanding. The
// specific reason is carried by *standingDenial for audit and logs only;
// callers map every refusal to the same response for their audience.
var errAgentNotInStanding = errors.New("agent is not in good standing")

// isKnownPermission returns true if the given ID matches a canonical
// permission in the permissions registry.
func isKnownPermission(id string) bool {
	for _, p := range permissions.Registry {
		if p.ID == id {
			return true
		}
	}
	return false
}

// permissionProjectSecretRead is the registry permission ID declared on
// ResourceProject (pkg/hub/permissions/registry.go). In non-test code it is
// kept for the compatibility progeny/secret relationship row
// (storeProgenyAdapter.ReadPermissions, TestRelationshipCharacterization_Progeny);
// dispatcher resolution authorizes user-scope progeny secrets via secret.use.
const permissionProjectSecretRead = "project.secret_read"

// scopeUnknownResourceType is scopeToResourceType's result for a scope
// string outside the four reviewed values. It is never "hub": an
// unrecognized scope must not be mistaken for the genuinely hub-scoped
// carve-out, and it is never a registered resource type, so it cannot
// resolve to a real parent by accident.
const scopeUnknownResourceType = "unknown"

// scopeToResourceType maps a material's stored scope string to the Resource
// ParentType a material Decide call uses.
func scopeToResourceType(scope string) string {
	switch scope {
	case store.ScopeRuntimeBroker:
		return permissions.ResourceBroker
	case store.ScopeProject:
		return permissions.ResourceProject
	case store.ScopeHub:
		return permissions.ResourceHub
	case store.ScopeUser:
		return permissions.ResourceUser
	case store.ScopeAgent:
		return permissions.ResourceAgent
	default:
		return scopeUnknownResourceType
	}
}

// agentAssignedServiceAccountID returns the service account ID of agent's
// assign-mode GCP identity, or "" when the agent has none.
func agentAssignedServiceAccountID(agent *store.Agent) string {
	if agent == nil || agent.AppliedConfig == nil || agent.AppliedConfig.GCPIdentity == nil ||
		agent.AppliedConfig.GCPIdentity.MetadataMode != store.GCPMetadataModeAssign {
		return ""
	}
	return agent.AppliedConfig.GCPIdentity.ServiceAccountID
}

// SAAssignCheckEnforce runs the CanActAs call and denies on anything other
// than a positive allow.
const SAAssignCheckEnforce = "enforce"

// gcpServiceAccountVerified reports whether sa's stored verification state
// admits it for use by an agent: the Verified flag and the persisted status
// must both say verified.
func gcpServiceAccountVerified(sa *store.GCPServiceAccount) bool {
	return sa != nil && sa.Verified && sa.VerificationStatus == store.GCPVerificationVerified
}

// saAssignPreconditionKind names the service-account rule
// saAssignPolicyPreconditions refused.
type saAssignPreconditionKind string

const (
	// saAssignPreconditionUnreachable: the account is not usable from the
	// project (a project-scoped account of another project, or a
	// user-scoped account).
	saAssignPreconditionUnreachable saAssignPreconditionKind = "unreachable"
	// saAssignPreconditionUnverified: the account is not verified.
	saAssignPreconditionUnverified saAssignPreconditionKind = "unverified"
	// saAssignPreconditionHubMode: a hub-scoped account while
	// gcpIamCheckMode is not enforce.
	saAssignPreconditionHubMode saAssignPreconditionKind = "hub_mode"
	// saAssignPreconditionTranslationRecord: the account is the hub record of
	// a broker's host service account that sandbox passthrough translation
	// created.
	saAssignPreconditionTranslationRecord saAssignPreconditionKind = "translation_record"
)

// saAssignPrecondition is a refusal from saAssignPolicyPreconditions.
type saAssignPrecondition struct {
	Kind saAssignPreconditionKind
}

// saAssignPolicyPreconditions applies the service-account rules that do not
// depend on the caller or on GCP IAM.
func saAssignPolicyPreconditions(sa *store.GCPServiceAccount, projectID, iamCheckMode string) *saAssignPrecondition {
	if sa == nil || !sa.ReachableFromProject(projectID) {
		return &saAssignPrecondition{Kind: saAssignPreconditionUnreachable}
	}
	if !gcpServiceAccountVerified(sa) {
		return &saAssignPrecondition{Kind: saAssignPreconditionUnverified}
	}
	if sa.Scope == store.ScopeHub && iamCheckMode != SAAssignCheckEnforce {
		return &saAssignPrecondition{Kind: saAssignPreconditionHubMode}
	}
	return nil
}

// isShellAgent reports whether agent uses the reserved built-in "shell"
// harness config (config.ShellHarnessConfigName).
func isShellAgent(agent *store.Agent) bool {
	if agent == nil {
		return false
	}
	if agent.HarnessConfig == config.ShellHarnessConfigName {
		return true
	}
	return agent.AppliedConfig != nil && agent.AppliedConfig.HarnessConfig == config.ShellHarnessConfigName
}

// shellRuntimeScopes is the maximum set of JWT scopes any token minted or
// refreshed for a shell execution container may carry (ptone/scion#9743).
var shellRuntimeScopes = []AgentTokenScope{
	ScopeAgentStatusUpdate,
	ScopeAgentTokenRefresh,
	ScopeAgentPortForward,
}

// capShellRuntimeScopes returns scopes ∩ shellRuntimeScopes, preserving
// candidate order, when isShellAgent(agent) is true; otherwise scopes
// unchanged.
func capShellRuntimeScopes(agent *store.Agent, scopes []AgentTokenScope) []AgentTokenScope {
	if !isShellAgent(agent) {
		return scopes
	}
	var out []AgentTokenScope
	for _, s := range scopes {
		if slices.Contains(shellRuntimeScopes, s) {
			out = append(out, s)
		}
	}
	return out
}
