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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// DelegatedAgentIdentity is the identity the authentication middleware
// builds for a request that presents an agent delegated credential
// (Authorization: Bearer scion_adt_...). It is produced only by
// NewDelegatedAgentIdentity from stored rows (pinned in authzInternalSetters).
//
// It deliberately implements neither UserIdentity nor AgentIdentity, so no
// user or agent shortcut (session gates, agent self-access exemptions, agent
// scope checks) can match it, and it carries no local-provenance marker, so
// AncestryIsHubAttested is false for it. Every authorization decision for it
// goes through decideAgentDelegation.
type DelegatedAgentIdentity struct {
	agentID             string
	agentProjectID      string
	authorizingUserID   string
	grantID             string
	credentialID        string
	exchangeAgentCredID string
	boundary            principal.TokenBoundary
	// ceiling is the delegated credential's own permission set, a subset
	// of the grant's.
	ceiling permissions.FrozenPermissionCeiling
}

// ID returns the actor agent's ID.
func (d *DelegatedAgentIdentity) ID() string { return d.agentID }

// Type returns "agent_delegated". Type is informational: classification is
// by concrete type (ClassifyPrincipal), never by this string.
func (d *DelegatedAgentIdentity) Type() string {
	return string(authzkernel.PrincipalKindAgentDelegated)
}

// AgentProjectID returns the project of the actor agent, as recorded on the
// grant.
func (d *DelegatedAgentIdentity) AgentProjectID() string { return d.agentProjectID }

// AuthorizingUserID returns the grant issuer's user ID.
func (d *DelegatedAgentIdentity) AuthorizingUserID() string { return d.authorizingUserID }

// GrantID returns the agent delegation grant's ID.
func (d *DelegatedAgentIdentity) GrantID() string { return d.grantID }

// CredentialID returns the delegated credential's ID.
func (d *DelegatedAgentIdentity) CredentialID() string { return d.credentialID }

// ExchangeAgentCredentialID returns the agent credential verified when the
// delegated credential was exchanged.
func (d *DelegatedAgentIdentity) ExchangeAgentCredentialID() string { return d.exchangeAgentCredID }

// Boundary returns the grant's boundary.
func (d *DelegatedAgentIdentity) Boundary() principal.TokenBoundary { return d.boundary }

// Ceiling returns a copy of the delegated credential's permission ceiling.
func (d *DelegatedAgentIdentity) Ceiling() permissions.FrozenPermissionCeiling {
	return permissions.FrozenPermissionCeiling{
		Version:       d.ceiling.Version,
		PermissionIDs: append([]string(nil), d.ceiling.PermissionIDs...),
	}
}

// NewDelegatedAgentIdentity builds the identity for cred, exchanged from
// grant. Every field comes from the stored rows. Pinned to
// (*Server).authenticateDelegatedAgentCredential in authzInternalSetters.
func NewDelegatedAgentIdentity(cred *store.AgentDelegatedCredential, grant *store.AgentDelegationGrant) *DelegatedAgentIdentity {
	return &DelegatedAgentIdentity{
		agentID:             grant.AgentID,
		agentProjectID:      grant.AgentProjectID,
		authorizingUserID:   grant.IssuerUserID,
		grantID:             grant.ID,
		credentialID:        cred.ID,
		exchangeAgentCredID: cred.ExchangeAgentCredentialID,
		boundary:            principal.TokenBoundary{Kind: principal.BoundaryKind(grant.BoundaryKind), ProjectID: grant.BoundaryProjectID},
		ceiling: permissions.FrozenPermissionCeiling{
			Version:       permissions.CeilingVersionV1,
			PermissionIDs: append([]string(nil), cred.CeilingPermissionIDs...),
		},
	}
}

// IsDelegatedAgentIdentity reports whether identity is a non-nil
// *DelegatedAgentIdentity.
func IsDelegatedAgentIdentity(identity principal.Identity) bool {
	d, ok := identity.(*DelegatedAgentIdentity)
	return ok && d != nil
}

// DelegatedRouteID names one exact route resolution the delegated-credential
// admission table can match: an agent sub-route RouteID (agent_routes.go),
// or one of the exact non-agent resolutions in agent_delegation_routes.go.
type DelegatedRouteID string

// AgentDelegationAdmission is one entry of the delegated-credential route
// admission table (.design/agent-delegation.md §11.1). The table itself,
// routeGuard, and route metadata stay in pkg/hub.
type AgentDelegationAdmission struct {
	// Method and RouteID name one exact route resolution, never a prefix.
	Method  string
	RouteID DelegatedRouteID
	// Operation is the catalog operation the table supplies for the route.
	// It must equal the resolved route's operation; an empty resolved
	// operation never admits.
	Operation authzop.OperationID
	// Secondary lists extra permissions a handler on this route may check
	// with a second Decide. Listing confers nothing: each check still
	// needs its own permission in the ceiling and the issuer's live
	// authority.
	Secondary []string
	// ItemFilter is the per-item permission of a list route: every item
	// the list could return is decided for it, and only allowed items are
	// returned and counted. It is accepted only by the list's item filter
	// (delegatedListItemRead), never by Decide: a request that asks Decide
	// for ItemFilter on this route is still refused. Empty on every
	// route that is not a list.
	ItemFilter string
}

// DelegatedRequestState is the request-scoped state the authentication
// middleware loads once for a delegated request: the credential, grant,
// issuer, agent and exchange agent credential rows, and the issuer
// principal built from the stored issuer row. It is held under a private
// context key; the issuer principal is never placed in the identity slot.
type DelegatedRequestState struct {
	identity     *DelegatedAgentIdentity
	credential   *store.AgentDelegatedCredential
	grant        *store.AgentDelegationGrant
	issuer       *store.User
	agent        *store.Agent
	exchangeCred *store.AgentCredential
	// issuerPC is the issuer principal for EvaluateBearerCeiling and
	// ProjectTargetAdmission, built with NewAuthenticatedUser from the
	// stored issuer row (nil Identity when the row is missing).
	issuerPC authzkernel.PrincipalContext
	// memo is the request's project-admission memo, shared by
	// decideAgentDelegation's own admission check and the bearer
	// evaluator.
	memo *ProjectAdmissionCache
}

// NewDelegatedRequestState constructs a DelegatedRequestState from rows loaded
// by authentication middleware. Pinned to
// (*Server).authenticateDelegatedAgentCredential in authzInternalSetters.
func NewDelegatedRequestState(
	identity *DelegatedAgentIdentity,
	credential *store.AgentDelegatedCredential,
	grant *store.AgentDelegationGrant,
	issuer *store.User,
	agent *store.Agent,
	exchangeCred *store.AgentCredential,
	issuerPC authzkernel.PrincipalContext,
	memo *ProjectAdmissionCache,
) *DelegatedRequestState {
	return &DelegatedRequestState{
		identity:     identity,
		credential:   credential,
		grant:        grant,
		issuer:       issuer,
		agent:        agent,
		exchangeCred: exchangeCred,
		issuerPC:     issuerPC,
		memo:         memo,
	}
}

// Identity returns the delegated agent identity for this request state.
func (s *DelegatedRequestState) Identity() *DelegatedAgentIdentity {
	if s == nil {
		return nil
	}
	return s.identity
}

// Agent returns the stored agent row loaded for this request state.
func (s *DelegatedRequestState) Agent() *store.Agent {
	if s == nil {
		return nil
	}
	return s.agent
}

// IssuerPC returns the authorizing user's principal context.
func (s *DelegatedRequestState) IssuerPC() authzkernel.PrincipalContext {
	if s == nil {
		return authzkernel.PrincipalContext{}
	}
	return s.issuerPC
}

// Credential returns the delegated credential row loaded for this request.
func (s *DelegatedRequestState) Credential() *store.AgentDelegatedCredential {
	if s == nil {
		return nil
	}
	return s.credential
}

// Grant returns the delegation grant row loaded for this request.
func (s *DelegatedRequestState) Grant() *store.AgentDelegationGrant {
	if s == nil {
		return nil
	}
	return s.grant
}

// Issuer returns the authorizing user row loaded for this request.
func (s *DelegatedRequestState) Issuer() *store.User {
	if s == nil {
		return nil
	}
	return s.issuer
}

type delegatedRequestStateKey struct{}

// ContextWithDelegatedState attaches st to ctx under a private context key.
// Pinned to UnifiedAuthMiddleware in authzInternalSetters.
func ContextWithDelegatedState(ctx context.Context, st *DelegatedRequestState) context.Context {
	return context.WithValue(ctx, delegatedRequestStateKey{}, st)
}

func DelegatedStateFromContext(ctx context.Context) *DelegatedRequestState {
	st, _ := ctx.Value(delegatedRequestStateKey{}).(*DelegatedRequestState)
	return st
}

// delegatedRouteAdmissionKey holds the admission table entry routeGuard
// matched for a delegated request. Only routeGuard sets it.
type delegatedRouteAdmissionKey struct{}

// ContextWithDelegatedAdmission attaches entry to ctx under a private context
// key. Pinned to (*Server).admitDelegatedRequest in authzInternalSetters.
func ContextWithDelegatedAdmission(ctx context.Context, entry AgentDelegationAdmission) context.Context {
	return context.WithValue(ctx, delegatedRouteAdmissionKey{}, entry)
}

func DelegatedAdmissionFromContext(ctx context.Context) (AgentDelegationAdmission, bool) {
	entry, ok := ctx.Value(delegatedRouteAdmissionKey{}).(AgentDelegationAdmission)
	return entry, ok && entry.Operation != ""
}

// DelegatedRouteTarget is the resource a delegated request's route resolves
// to: the agent or project named in the path.
type DelegatedRouteTarget struct {
	Type string
	// ID is the path segment that names the target. On the project form of
	// an agent sub-route it is the agent's ID or its slug in ProjectID.
	ID string
	// ProjectID is the project of a project-form agent sub-route, resolved
	// the way handleProjectAgents resolves it; empty on every other route.
	ProjectID string
}

// NamesAgent reports whether the route target names agent: by ID on any
// agent route, or by slug inside the agent's own project on the project
// form. A project-form target also requires the agent's project.
func (t DelegatedRouteTarget) NamesAgent(agent *store.Agent) bool {
	if t.Type != "agent" || t.ID == "" || agent == nil || agent.ID == "" {
		return false
	}
	if t.ProjectID == "" {
		return t.ID == agent.ID
	}
	if t.ProjectID != agent.ProjectID {
		return false
	}
	return t.ID == agent.ID || (agent.Slug != "" && t.ID == agent.Slug)
}

// NamesProject reports whether the route target names project: by ID or by
// slug on the project resource route.
func (t DelegatedRouteTarget) NamesProject(project *store.Project) bool {
	if t.Type != "project" || t.ProjectID != "" || t.ID == "" || project == nil || project.ID == "" {
		return false
	}
	return t.ID == project.ID || (project.Slug != "" && t.ID == project.Slug)
}

// delegatedRouteTargetKey holds the route target routeGuard resolved for an
// admitted delegated request. Only routeGuard sets it.
type delegatedRouteTargetKey struct{}

// ContextWithDelegatedTarget attaches target to ctx under a private context
// key. Pinned to (*Server).admitDelegatedRequest in authzInternalSetters.
func ContextWithDelegatedTarget(ctx context.Context, target DelegatedRouteTarget) context.Context {
	return context.WithValue(ctx, delegatedRouteTargetKey{}, target)
}

// DelegatedTargetFromContext returns the route target routeGuard stored for
// an admitted delegated request.
func DelegatedTargetFromContext(ctx context.Context) (DelegatedRouteTarget, bool) {
	target, ok := ctx.Value(delegatedRouteTargetKey{}).(DelegatedRouteTarget)
	return target, ok && target.ID != "" && target.Type != ""
}
