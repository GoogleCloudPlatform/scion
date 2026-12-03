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

// Package hubdeps declares the capabilities pkg/hub provides to area packages.
// Implementations live only in pkg/hub (deps_base.go); areas never import hub.
package hubdeps

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Attestor reports whether an identity's ancestry was attested by this hub.
// pkg/hub implements it by forwarding to AncestryIsHubAttested, an explicit
// type switch over hub-owned types plus an unexported marker, so no type
// declared outside pkg/hub can ever be attested (fail closed by construction).
type Attestor interface {
	AncestryIsHubAttested(id principal.Identity) bool
}

// Callers resolves the authenticated principal and request-scoped caller
// metadata of a request. pkg/hub forwards to GetIdentityFromContext /
// GetUserIdentityFromContext (which add the legacy *DevUser / *AgentTokenClaims
// fallback, auth_identity_context.go:42-48), GetBrokerIdentityFromContext,
// viewAsMemberUserFromContext, and routeFromContext. Area code MUST use this,
// never principal.IdentityFrom: the results differ.
type Callers interface {
	Identity(ctx context.Context) principal.Identity
	User(ctx context.Context) principal.UserIdentity
	Broker(ctx context.Context) principal.BrokerIdentity
	ViewAsMember(ctx context.Context) (string, bool)
	Route(ctx context.Context) string
}

// EffectSourceKind classifies hub-owned identity types for sourceEffectCeiling
// (authz_effect_ceiling.go). Principal-owned types (*AuthenticatedUser,
// *ScopedUserIdentity) are classified natively by authz and return
// EffectSourceNone here.
type EffectSourceKind int

const (
	// EffectSourceNone means id is not a hub-owned effect source (including
	// nil, typed-nil, principal-owned types, and unrecognized types).
	EffectSourceNone EffectSourceKind = iota
	// EffectSourceTrustedLocalDev means id is a *DevUser passing
	// isTrustedLocalDevUser.
	EffectSourceTrustedLocalDev
	// EffectSourceHubAgentJWT means id is a verified *agentIdentityWrapper
	// with non-nil claims and a non-empty agent ID.
	EffectSourceHubAgentJWT
)

// IdentityClassifier classifies hub-owned concrete identity types on behalf of
// area packages that cannot name them. Implemented ONLY by pkg/hub (deps_base.go);
// enforced by the C1 guard (authz_seams_guard_test.go). Each method answers
// ONLY for hub-owned concrete types and returns ok=false or a zero value
// otherwise.
type IdentityClassifier interface {
	// Contexts reproduces the hub arms of principalContextForIdentity and
	// credentialContextForIdentity for id. Returns ok=false for nil,
	// typed-nil, principal-owned, authz-owned, and unrecognized types.
	Contexts(id principal.Identity) (authzkernel.PrincipalContext, principal.CredentialContext, bool)
	// LegacyPreSplitAgentJWT reports whether id is a genuine pre-split
	// hub-signed agent JWT (isLegacyPreSplitAgentJWT).
	LegacyPreSplitAgentJWT(id principal.AgentIdentity) bool
	// EffectSource classifies hub-owned concrete types for sourceEffectCeiling:
	// EffectSourceTrustedLocalDev for a *DevUser passing isTrustedLocalDevUser;
	// EffectSourceHubAgentJWT (with agent ID) for an *agentIdentityWrapper
	// with non-nil claims and non-empty ID; EffectSourceNone otherwise.
	EffectSource(id principal.Identity) (kind EffectSourceKind, agentID string)
}

// AgentIdentities mints hub-owned agent identities from trusted stored data,
// preserving hub-local attestation markers (localAncestryProvenance) without
// moving hub identity types out of pkg/hub. Implemented ONLY by pkg/hub
// (deps_base.go); call sites in authz are pinned by the C1 guard.
type AgentIdentities interface {
	// StoredAgent wraps a stored agent row in *storedAgentIdentity. Returns an
	// untyped nil interface when a is nil.
	StoredAgent(a *store.Agent) principal.AgentIdentity
	// AgentToken constructs an *agentIdentityWrapper backed by AgentTokenClaims
	// with the given subject, project ID, ancestry, and scopes.
	AgentToken(subject, projectID string, ancestry []string, scopes []principal.AgentTokenScope) principal.AgentIdentity
}
