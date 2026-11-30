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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
)

// Attestor reports whether an identity's ancestry was attested by this hub.
// pkg/hub implements it by forwarding to AncestryIsHubAttested, an explicit
// type switch over hub-owned types plus an unexported marker, so no type
// declared outside pkg/hub can ever be attested (fail closed by construction).
type Attestor interface {
	AncestryIsHubAttested(id principal.Identity) bool
}

// Callers resolves the authenticated principal of a request. pkg/hub forwards
// to GetIdentityFromContext / GetUserIdentityFromContext, which add the legacy
// *DevUser / *AgentTokenClaims fallback (auth_identity_context.go:42-48). Area
// code MUST use this, never principal.IdentityFrom: the results differ.
type Callers interface {
	Identity(ctx context.Context) principal.Identity
	User(ctx context.Context) principal.UserIdentity
}
