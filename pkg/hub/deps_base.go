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
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
)

// baseDeps is the live view of *Server that implements every hubdeps
// capability. Rules (P3-1 §2.2): read at call time, never snapshot; never
// return a typed nil inside an interface; call the original function; no
// side effects; no package state; value receiver (zero alloc).
type baseDeps struct {
	s *Server //nolint:unused // reserved for A4/R2 getters (design §3.2.2)
}

var (
	_ hubdeps.Attestor           = baseDeps{}
	_ hubdeps.Callers            = baseDeps{}
	_ hubdeps.IdentityClassifier = baseDeps{}
	_ hubdeps.AgentIdentities    = baseDeps{}
)

// explicitIdentityClassification is an opt-in marker for hub-local test fake
// identity types that need a PrincipalKind/CredentialKind from
// baseDeps.Contexts without being one of the explicitly classified concrete
// production types (ptone/scion#2123). The method is unexported for the same
// reason localAncestryProvenance is: no type outside package hub can implement
// it, so classification can never be forged by an external caller.
type explicitIdentityClassification interface {
	authzClassification() (PrincipalKind, CredentialKind)
}

// principalContextForIdentity classifies identity using authz's native arms
// composed with the hub IdentityClassifier. Hub callers keep calling this
// unchanged.
func principalContextForIdentity(identity Identity) PrincipalContext {
	return ClassifyPrincipal(identity, baseDeps{})
}

// credentialContextForIdentity classifies identity using authz's native arms
// composed with the hub IdentityClassifier. Hub callers keep calling this
// unchanged.
func credentialContextForIdentity(identity Identity) CredentialContext {
	return ClassifyCredential(identity, baseDeps{})
}

// newAuthzServiceWith creates an AuthzService wired with hubSeams() and w.
// It is the SOLE non-test caller of newAuthzServiceWithSeams (authz.New at
// A3-p4), enforced by the C1 guard (authz_seams_guard_test.go).
func newAuthzServiceWith(s store.Store, logger *slog.Logger, w authzWiring) *AuthzService {
	return newAuthzServiceWithSeams(s, logger, hubSeams(), w)
}

// NewAuthzService creates a new AuthzService with production hub seams and
// zero (fail-closed) security wiring.
func NewAuthzService(s store.Store, logger *slog.Logger) *AuthzService {
	return newAuthzServiceWith(s, logger, authzWiring{})
}

// AuthzRequestFromContext builds a request from authentication middleware
// context using hub's Callers and IdentityClassifier seams.
func AuthzRequestFromContext(ctx context.Context, resource Resource, action Action) AuthzRequest {
	return authzRequestFromContextWith(ctx, baseDeps{}, baseDeps{}, resource, action)
}

// isLegacyPreSplitAgentJWT reports whether identity is a genuine pre-split
// hub-signed agent JWT: one that ValidateAgentToken actually verified and
// found carried no scope_schema claim on the wire (AgentTokenClaims.
// legacyScopeSchema). Direct construction of an AgentTokenClaims literal never
// sets legacyScopeSchema, and non-hub-JWT AgentIdentity implementations always
// report false.
func isLegacyPreSplitAgentJWT(identity AgentIdentity) bool {
	wrapped, ok := identity.(*agentIdentityWrapper)
	return ok && wrapped != nil && wrapped.AgentTokenClaims != nil && wrapped.legacyScopeSchema
}

// effectiveAgentScopes applies the ptone/scion#2339 pre-split compatibility
// rule using the hub IdentityClassifier.
func effectiveAgentScopes(agent AgentIdentity) []AgentTokenScope {
	return effectiveAgentScopesWith(agent, baseDeps{})
}

func agentScopeRestriction(agent AgentIdentity, resource Resource) Restriction {
	return agentScopeRestrictionWith(agent, resource, baseDeps{})
}

func suppliedCredentialCompatible(ctx context.Context, principal PrincipalContext, derived, supplied CredentialContext) bool {
	return suppliedCredentialCompatibleWith(ctx, baseDeps{}, principal, derived, supplied)
}

func brokerOnBehalfOfAuthorizes(ctx context.Context, principal PrincipalContext, supplied CredentialContext) bool {
	return brokerOnBehalfOfAuthorizesWith(ctx, baseDeps{}, principal, supplied)
}

// BuildDecisionAuditRecord builds a *store.DecisionAuditRecord from an
// AuthzRequest/Decision pair using hub's Callers seam.
func BuildDecisionAuditRecord(ctx context.Context, request AuthzRequest, decision Decision) *store.DecisionAuditRecord {
	return buildDecisionAuditRecordWith(ctx, baseDeps{}, request, decision)
}

func relationshipStageAncestryAttested(principal PrincipalContext, permissionID string) bool {
	return relationshipStageAncestryAttestedWith(baseDeps{}, principal, permissionID)
}

// EvaluateProgenyGrant checks progeny access using hub's Attestor seam.
func EvaluateProgenyGrant(
	agent AgentIdentity,
	relType RelationshipType,
	resourceID string,
	resourceType string,
	creatorID string,
	allowProgeny bool,
) RelationshipGrantResult {
	return EvaluateProgenyGrantWith(baseDeps{}, agent, relType, resourceID, resourceType, creatorID, allowProgeny)
}

func logAuthzCheckFault(ctx context.Context, logger *slog.Logger, site, warnMsg string, err error, attrs ...any) {
	logAuthzCheckFaultWith(ctx, baseDeps{}, logger, site, warnMsg, err, attrs...)
}

func noteAuthzStopped(ctx context.Context, logger *slog.Logger, site string, err error, attrs ...any) bool {
	return noteAuthzStoppedWith(ctx, baseDeps{}, logger, site, err, attrs...)
}

// hubSeams returns the production hub-backed authzSeams bundle. Every field is
// populated with the stateless value-receiver baseDeps{} adapter and is never
// nil.
func hubSeams() authzSeams {
	return authzSeams{
		Classifier: baseDeps{},
		Attestor:   baseDeps{},
		Callers:    baseDeps{},
		Identities: baseDeps{},
	}
}

func (baseDeps) AncestryIsHubAttested(id principal.Identity) bool { return AncestryIsHubAttested(id) }
func (baseDeps) Identity(ctx context.Context) principal.Identity  { return GetIdentityFromContext(ctx) }
func (baseDeps) User(ctx context.Context) principal.UserIdentity {
	return GetUserIdentityFromContext(ctx)
}
func (baseDeps) Broker(ctx context.Context) principal.BrokerIdentity {
	return GetBrokerIdentityFromContext(ctx)
}
func (baseDeps) ViewAsMember(ctx context.Context) (string, bool) {
	return viewAsMemberUserFromContext(ctx)
}
func (baseDeps) Route(ctx context.Context) string { return routeFromContext(ctx) }

// Contexts classifies hub-owned concrete identity types (and hub-local
// explicitIdentityClassification test fakes). Principal-owned types
// (*AuthenticatedUser, *ScopedUserIdentity), authz-owned types
// (*hubDeliveryIdentity, *DelegatedAgentIdentity), nil, typed-nil, and
// unrecognized types return ok=false.
func (baseDeps) Contexts(id principal.Identity) (authzkernel.PrincipalContext, principal.CredentialContext, bool) {
	if isNilIdentity(id) {
		return authzkernel.PrincipalContext{}, principal.CredentialContext{}, false
	}
	pc := authzkernel.PrincipalContext{ID: id.ID(), Identity: id}
	switch v := id.(type) {
	case *DevUser:
		pc.Kind = authzkernel.PrincipalKindDev
		return pc, principal.CredentialContext{Kind: principal.CredentialKindDev}, true
	case *agentIdentityWrapper:
		pc.Kind = authzkernel.PrincipalKindAgent
		cc := principal.CredentialContext{Kind: principal.CredentialKindAgentJWT}
		if v.AgentTokenClaims != nil {
			cc.ID = v.Claims.ID
		}
		return pc, cc, true
	case *storedAgentIdentity, *peerAgentIdentity, *explainAgentIdentity:
		pc.Kind = authzkernel.PrincipalKindAgent
		return pc, principal.CredentialContext{Kind: principal.CredentialKindAgentJWT}, true
	case *FederatedUserIdentity:
		pc.Kind = authzkernel.PrincipalKindFederatedUser
		return pc, principal.CredentialContext{Kind: principal.CredentialKindFederation, Type: id.Type()}, true
	case *FederatedAgentIdentity:
		pc.Kind = authzkernel.PrincipalKindFederatedAgent
		return pc, principal.CredentialContext{Kind: principal.CredentialKindFederation, Type: id.Type()}, true
	case *FederatedServiceIdentity:
		pc.Kind = authzkernel.PrincipalKindFederatedService
		return pc, principal.CredentialContext{Kind: principal.CredentialKindFederation, Type: id.Type()}, true
	case *VisitorIdentity:
		pc.Kind = authzkernel.PrincipalKindVisitor
		return pc, principal.CredentialContext{Kind: principal.CredentialKindFederation, Type: id.Type()}, true
	case *brokerIdentityImpl:
		pc.Kind = authzkernel.PrincipalKindBroker
		return pc, principal.CredentialContext{Kind: principal.CredentialKindBroker}, true
	default:
		if c, ok := id.(explicitIdentityClassification); ok {
			pk, ck := c.authzClassification()
			pc.Kind = pk
			return pc, principal.CredentialContext{Kind: ck, Type: id.Type()}, true
		}
		return authzkernel.PrincipalContext{}, principal.CredentialContext{}, false
	}
}

func (baseDeps) LegacyPreSplitAgentJWT(id principal.AgentIdentity) bool {
	return isLegacyPreSplitAgentJWT(id)
}

func (baseDeps) EffectSource(id principal.Identity) (hubdeps.EffectSourceKind, string) {
	if isNilIdentity(id) {
		return hubdeps.EffectSourceNone, ""
	}
	switch v := id.(type) {
	case *DevUser:
		if !isTrustedLocalDevUser(v) {
			return hubdeps.EffectSourceNone, ""
		}
		return hubdeps.EffectSourceTrustedLocalDev, ""
	case *agentIdentityWrapper:
		if v.AgentTokenClaims == nil || v.ID() == "" {
			return hubdeps.EffectSourceNone, ""
		}
		return hubdeps.EffectSourceHubAgentJWT, v.ID()
	default:
		return hubdeps.EffectSourceNone, ""
	}
}

func (baseDeps) StoredAgent(a *store.Agent) principal.AgentIdentity {
	if a == nil {
		return nil
	}
	return &storedAgentIdentity{agent: a}
}

func (baseDeps) AgentToken(subject, projectID string, ancestry []string, scopes []principal.AgentTokenScope) principal.AgentIdentity {
	return &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		Claims:    jwt.Claims{Subject: subject},
		ProjectID: projectID,
		Ancestry:  ancestry,
		Scopes:    scopes,
	}}
}
