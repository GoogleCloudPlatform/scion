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

package authz

import (
	"context"
	"errors"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	principal2 "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// RelationshipRejectExecutionProject names the relationship stage that
// requires the agent's authoritative source user to hold live admission to
// the agent's current project for the exact permission.
const RelationshipRejectExecutionProject = "execution_project"

// ExecutionProjectRule reports whether rule derives an agent's access from
// its source user's resources and therefore requires execution-project
// admission. The progeny rule covers every such read, including a personal
// skill owned by the agent's origin user (ptone/scion#2128).
func ExecutionProjectRule(rule RelationshipRuleID) bool {
	for _, r := range executionProjectRules {
		if rule == r {
			return true
		}
	}
	return false
}

// executionProjectRules are the relationship rules that give an agent its
// source user's resources. Stage 2b (ExecutionProjectAdmission) applies to
// an agent candidate of these rules, and RelationshipExecutionClass reads
// the same list, so the agent stage and the user-delegator check
// (DelegatorExecutionAdmission) cover the same permissions.
var executionProjectRules = []RelationshipRuleID{RelationshipRuleProgeny}

// RelationshipExecutionClass reports whether permissionID on resource is an
// execution-class permission: one that an execution-project rule
// (executionProjectRules) grants to agents for resource's type.
func RelationshipExecutionClass(resource authzkernel.Resource, permissionID string) bool {
	for _, rule := range executionProjectRules {
		if permissions.RelationshipPolicyAllows(string(rule), permissions.RelationshipPrincipalKind(string(authzkernel.PrincipalKindAgent)), resource.Type, permissionID) {
			return true
		}
	}
	return false
}

// ExecutionSourceResolver identifies the single authoritative local source
// user of a stored agent. Implementations fail closed: an absent, ambiguous
// or unclassifiable source is an error, never a fallback.
type ExecutionSourceResolver interface {
	ResolveExecutionSource(ctx context.Context, agent *store.Agent) (*store.User, error)
}

// errNoAuthoritativeSource is returned when a stored agent has no single
// authoritative local source user.
var errNoAuthoritativeSource = errors.New("no single authoritative source user")

// provenanceRootSourceResolver resolves the source user as the terminal
// user of the agent's recorded provenance chain (ResolveProvenanceChain):
// exactly one active edge in the agent's project at each link, a typed
// delegator, agent links that exist and are not deleted, and a terminal user
// delegator that exists. The backfill sentinel, a missing or duplicate edge,
// a recorded type that does not match, a cycle, or an over-long chain is not
// a source. Unrecorded hops are accepted: this resolver only selects the
// user whose admission ExecutionProjectAdmission checks, and grants nothing.
// It is the only production caller that accepts unrecorded hops.
type provenanceRootSourceResolver struct {
	a *AuthzService
}

func (r provenanceRootSourceResolver) ResolveExecutionSource(ctx context.Context, agent *store.Agent) (*store.User, error) {
	if r.a == nil || agent == nil || agent.ProjectID == "" {
		return nil, errNoAuthoritativeSource
	}
	root, err := r.a.ResolveProvenanceChain(ctx, agent, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNoAuthoritativeSource, err)
	}
	if root.RootUser == nil {
		return nil, fmt.Errorf("%w: source user does not exist", errNoAuthoritativeSource)
	}
	return root.RootUser, nil
}

// ExecutionSourceResolver returns the resolver used by the execution-project
// stage.
func (a *AuthzService) ExecutionSourceResolver() ExecutionSourceResolver {
	if a.sourceResolver != nil {
		return a.sourceResolver
	}
	return provenanceRootSourceResolver{a: a}
}

// ExecutionProjectClass returns the project-scoped class used for
// execution-project admission of permissionID: the permission's registry
// resource type, with the project scope kind for resource types that carry
// scope-kind semantics.
func ExecutionProjectClass(permissionID string) ProjectTargetClass {
	rt := RegistryResourceType(permissionID)
	class := ProjectTargetClass{ResourceType: rt}
	if kinds, ok := ValidRealProjectScopeKinds[rt]; ok && len(kinds) > 0 {
		class.ScopeKind = kinds[0]
	}
	return class
}

// ExecutionProjectAdmission requires, for a local agent principal, that the
// agent's stored row is live and in the principal's project, that the agent
// has a single authoritative local source user who is active, and that this
// user holds live admission to the agent's current project for the exact
// permission (project membership evidence, or system authority that applies
// to the project-scoped class). Any lookup failure, mismatch or ambiguity
// denies.
func (a *AuthzService) ExecutionProjectAdmission(ctx context.Context, principal authzkernel.PrincipalContext, permissionID string) (bool, string) {
	// Admission is evaluated for the agent's source user, not the
	// requester, so it must never read the requester's memoized principals
	// or access constraints.
	ctx = MaskAuthzInputs(ctx)
	agentIdent, ok := principal.Identity.(principal2.AgentIdentity)
	if !ok || agentIdent.ID() == "" {
		return false, "principal is not a local agent"
	}
	if a.store == nil {
		return false, "store not available"
	}
	stored, err := a.store.GetAgent(ctx, agentIdent.ID())
	if err != nil || stored == nil {
		return false, "execution agent lookup failed"
	}
	if !stored.DeletedAt.IsZero() {
		return false, "execution agent is deleted"
	}
	if stored.ProjectID == "" || stored.ProjectID != agentIdent.ProjectID() {
		return false, "execution project does not match the agent's project"
	}

	source, err := a.ExecutionSourceResolver().ResolveExecutionSource(ctx, stored)
	if err != nil || source == nil {
		return false, "execution agent has no authoritative source user"
	}
	ok, reason, _ := a.SourceUserExecutionAdmission(ctx, source, stored.ProjectID, permissionID)
	return ok, reason
}

// SourceUserExecutionAdmission requires that source is active and holds
// live admission to projectID for the exact permission, through
// ProjectAdmissionForClass with ExecutionProjectClass(permissionID). A
// failed admission lookup returns its error with the denial.
func (a *AuthzService) SourceUserExecutionAdmission(ctx context.Context, source *store.User, projectID, permissionID string) (bool, string, error) {
	if !UserAccountActive(source) {
		return false, "execution source user is not active", nil
	}
	sourcePC := authzkernel.PrincipalContext{
		Kind:     authzkernel.PrincipalKindUser,
		ID:       source.ID,
		Identity: principal2.NewAuthenticatedUser(source.ID, source.Email, source.DisplayName, source.Role, ""),
	}
	res, err := a.ProjectAdmissionForClass(ctx, sourcePC, projectID, permissionID, ExecutionProjectClass(permissionID), nil)
	if err != nil {
		return false, "execution project admission check failed", err
	}
	if !res.Admitted {
		return false, "execution source user lacks admission to the agent's project", nil
	}
	return true, "", nil
}

// DelegatorExecutionAdmission applies execution-project admission to a user
// delegator whose authority for an execution-class permission comes from a
// relationship grant: the delegator must be active and admitted to the
// delegation scope's project (the agent's project) for the exact
// permission. grantReason is the relationship grant's reason. A failed
// admission lookup is returned as an error.
func (a *AuthzService) DelegatorExecutionAdmission(ctx context.Context, user *store.User, scopeType, scopeID, permissionID, grantReason string) (bool, string, error) {
	if scopeType != store.RoleScopeProject || scopeID == "" {
		return false, grantReason + " restricted by " + RelationshipRejectExecutionProject + ": execution project does not match the agent's project", nil
	}
	ok, detail, err := a.SourceUserExecutionAdmission(MaskAuthzInputs(ctx), user, scopeID, permissionID)
	if err != nil {
		return false, detail, err
	}
	if !ok {
		return false, grantReason + " restricted by " + RelationshipRejectExecutionProject + ": " + detail, nil
	}
	return true, grantReason, nil
}
