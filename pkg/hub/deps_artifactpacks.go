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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactpacks"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// artifactPacksDeps implements artifactpacks.Deps as a live view over *Server
// without adding top-level (*Server) methods.
type artifactPacksDeps struct {
	s *Server
}

var _ artifactpacks.Deps = artifactPacksDeps{}

func (d artifactPacksDeps) PackService() *artifactpacks.Service {
	return d.s.artifactPackService
}

func (d artifactPacksDeps) RequireHubAdminRead(w http.ResponseWriter, r *http.Request) (artifactpacks.CallerIdentity, bool) {
	return requireArtifactPackHubAdmin(d.s, w, r, ActionRead, "hub.config.read")
}

func (d artifactPacksDeps) RequireHubAdminWrite(w http.ResponseWriter, r *http.Request) (artifactpacks.CallerIdentity, bool) {
	return requireArtifactPackHubAdmin(d.s, w, r, ActionUpdate, "hub.config.update")
}

// requireArtifactPackHubAdmin enforces effective human Hub admin / super-admin
// authority for Hub-wide build-pack catalog management:
//   - authenticated human UserIdentity (rejects agents/brokers)
//   - interactive session / dev credential (rejects bearer/UAT/MCP OAuth tokens)
//   - denies test identities
//   - honors view-as-member
//   - requires hub.config.read / hub.config.update permission
//   - requires real built-in Hub admin or super-admin role binding (or local
//     unscoped platform admin), blocking custom-role users without admin status.
func requireArtifactPackHubAdmin(s *Server, w http.ResponseWriter, r *http.Request, action Action, permission string) (artifactpacks.CallerIdentity, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return artifactpacks.CallerIdentity{}, false
	}
	user, ok := identity.(UserIdentity)
	if !ok || s.authzService == nil {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, false
	}
	if !sessionCredentialAllowed(ctx) {
		writeSessionOnlyDenial(w, ErrCodeForbidden,
			"build-pack catalog administration requires an interactive session",
			authzop.ReasonCatalogAdministration)
		return artifactpacks.CallerIdentity{}, false
	}
	if s.testAdminPolicyRefusesUser(ctx, user.ID(), "deps_artifactpacks.go:requireArtifactPackHubAdmin") {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, false
	}
	if isArtifactPackViewAsMember(ctx, user) {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, false
	}
	decision := s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   Resource{Type: "hub", ID: "hub"},
		Action:     action,
		Permission: permission,
	})
	if !decision.Allowed {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, false
	}
	hasAdminRole := s.authzService.IsSystemAdmin(ctx, user.ID()) ||
		s.authzService.IsHubAdmin(ctx, user.ID()) ||
		principal.IsUnscopedLocalPlatformAdmin(user)
	if !hasAdminRole {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, false
	}
	return artifactpacks.CallerIdentity{ID: user.ID(), Email: user.Email()}, true
}

// RequireProjectAdmin enforces interactive human session + live project
// membership + project.manage for project-private build-pack catalog management.
// Built-in Hub admins without live project membership + project.manage are denied.
func (d artifactPacksDeps) RequireProjectAdmin(w http.ResponseWriter, r *http.Request, rawProjectID string) (artifactpacks.CallerIdentity, artifactpacks.ResolvedProject, bool) {
	return requireArtifactPackProjectAdmin(d.s, w, r, rawProjectID)
}

func requireArtifactPackProjectAdmin(s *Server, w http.ResponseWriter, r *http.Request, rawProjectID string) (artifactpacks.CallerIdentity, artifactpacks.ResolvedProject, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}
	user, ok := identity.(UserIdentity)
	if !ok || s.authzService == nil {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}
	if !sessionCredentialAllowed(ctx) {
		writeSessionOnlyDenial(w, ErrCodeForbidden,
			"project build-pack catalog administration requires an interactive session",
			authzop.ReasonCatalogAdministration)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}
	if s.config.DevAuthToken == "" && GetCredentialContextFromContext(ctx).Kind != CredentialKindInteractive {
		writeSessionOnlyDenial(w, ErrCodeForbidden,
			"project build-pack catalog administration requires an interactive session",
			authzop.ReasonCatalogAdministration)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}
	if s.testAdminPolicyRefusesUser(ctx, user.ID(), "deps_artifactpacks.go:requireArtifactPackProjectAdmin") {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}
	if isArtifactPackViewAsMember(ctx, user) {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}

	proj, err := s.store.GetProject(ctx, rawProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "project")
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		InternalError(w)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}

	// Require live direct or group membership (no global-role shortcut).
	member, _, err := s.authzService.ProjectMembershipEvidence(ctx, principalContextForIdentity(user), proj.ID)
	if err != nil || !member {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}

	// Retain project.manage (ActionManage), never substitute project.update.
	decision := s.authzService.CheckAccess(ctx, user, projectResource(proj), ActionManage)
	if !decision.Allowed {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}

	return artifactpacks.CallerIdentity{ID: user.ID(), Email: user.Email()},
		artifactpacks.ResolvedProject{ID: proj.ID, Slug: proj.Slug},
		true
}

// RequireProjectConsumerRead enforces live project read access for both
// authenticated human project members (interactive session + ProjectMembershipEvidence
// + project.read) and project-bound agents (project:read scope + live project
// boundary + delegated route admission when delegated + project.read).
// UAT, MCP OAuth, scoped bearer, and broker credentials are explicitly rejected.
func (d artifactPacksDeps) RequireProjectConsumerRead(w http.ResponseWriter, r *http.Request, rawProjectID string, isSource bool) (artifactpacks.CallerIdentity, artifactpacks.ResolvedProject, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}
	if d.s.authzService == nil {
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}

	switch actor := identity.(type) {
	case UserIdentity:
		// Reject UAT, MCP OAuth, and scoped bearer credentials explicitly.
		if !sessionCredentialAllowed(ctx) {
			writeSessionOnlyDenial(w, ErrCodeForbidden,
				"build-pack catalog access requires an interactive session",
				authzop.ReasonCatalogAdministration)
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		proj, err := d.s.store.GetProject(ctx, rawProjectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				NotFound(w, "project")
				return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
			}
			InternalError(w)
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		member, _, err := d.s.authzService.ProjectMembershipEvidence(ctx, principalContextForIdentity(actor), proj.ID)
		if err != nil || !member {
			Forbidden(w)
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		decision := d.s.authzService.CheckAccess(ctx, actor, projectResource(proj), ActionRead)
		if !decision.Allowed {
			Forbidden(w)
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		return artifactpacks.CallerIdentity{ID: actor.ID(), Email: actor.Email()},
			artifactpacks.ResolvedProject{ID: proj.ID, Slug: proj.Slug},
			true

	case AgentIdentity:
		if !checkAgentReadScope(w, r) {
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		proj, err := d.s.store.GetProject(ctx, rawProjectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				NotFound(w, "project")
				return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
			}
			InternalError(w)
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		if actor.ProjectID() == "" || actor.ProjectID() != proj.ID {
			Forbidden(w)
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		decision := d.s.authzService.CheckAccess(ctx, actor, projectResource(proj), ActionRead)
		if !decision.Allowed {
			Forbidden(w)
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		return artifactpacks.CallerIdentity{ID: actor.ID()},
			artifactpacks.ResolvedProject{ID: proj.ID, Slug: proj.Slug},
			true

	case *DelegatedAgentIdentity:
		proj, err := d.s.store.GetProject(ctx, rawProjectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				NotFound(w, "project")
				return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
			}
			InternalError(w)
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		if isSource {
			if !admitDelegatedProjectHandler(w, r, opArtifactBuildPackRead, proj) {
				return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
			}
		} else {
			if !admitDelegatedProjectHandler(w, r, opArtifactBuildPackList, proj) {
				return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
			}
		}
		decision := d.s.authzService.CheckAccess(ctx, actor, projectResource(proj), ActionRead)
		if !decision.Allowed {
			Forbidden(w)
			return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
		}
		return artifactpacks.CallerIdentity{ID: actor.ID()},
			artifactpacks.ResolvedProject{ID: proj.ID, Slug: proj.Slug},
			true

	default:
		Forbidden(w)
		return artifactpacks.CallerIdentity{}, artifactpacks.ResolvedProject{}, false
	}
}

func isArtifactPackViewAsMember(ctx context.Context, user UserIdentity) bool {
	if au, ok := user.(*AuthenticatedUser); ok && au.ViewAsMember() {
		return true
	}
	if uid, ok := viewAsMemberUserFromContext(ctx); ok && user != nil && uid == user.ID() {
		return true
	}
	return false
}
