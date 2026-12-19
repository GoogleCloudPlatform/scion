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
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ArtifactAppDispatcher returns the Hub's interactive artifact app dispatcher.
func (s *Server) ArtifactAppDispatcher() *artifactapps.Dispatcher {
	s.mu.RLock()
	d := s.artifactAppDisp
	s.mu.RUnlock()
	return d
}

// SetArtifactAppTransport installs the Runtime Broker reference transport on
// the interactive artifact app dispatcher (wired by Slice 2 or tests).
func (s *Server) SetArtifactAppTransport(t artifactapps.AppReferenceTransport) {
	if d := s.ArtifactAppDispatcher(); d != nil {
		d.SetTransport(t)
	}
}

// artifactAppHost implements artifacts.AppHost on top of *Server.
type artifactAppHost struct {
	server *Server
}

var _ artifacts.AppHost = (*artifactAppHost)(nil)

func newArtifactAppHost(s *Server) *artifactAppHost {
	return &artifactAppHost{server: s}
}

func (h *artifactAppHost) AppFeatureEnabled(_ context.Context) bool {
	return h.server != nil && h.server.experimentEnabled(experiments.ArtifactsApps)
}

func (h *artifactAppHost) AppBindingKeys() artifacts.AppBindingKeys {
	if h.server == nil {
		return artifacts.AppBindingKeys{}
	}
	h.server.mu.RLock()
	k := h.server.artifactAppBindingKeys
	h.server.mu.RUnlock()
	if !k.configured() {
		return artifacts.AppBindingKeys{}
	}
	return artifacts.AppBindingKeys{Ring: k.ring, Purpose: k.purpose, Now: k.now}
}

func (h *artifactAppHost) CheckViewerCanInvoke(ctx context.Context, projectID, ownerAgentID string, requireRunning bool) (artifacts.AppViewerCheckResult, error) {
	if h.server == nil || h.server.store == nil {
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}
	// Only local human principals (session, scoped UAT, dev) may invoke.
	// Refuse visitors, federated users, agents, and brokers.
	switch identity.(type) {
	case *AuthenticatedUser, *ScopedUserIdentity, *DevUser:
	default:
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}

	targetAgent, err := h.server.store.GetAgent(ctx, ownerAgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
		}
		return artifacts.AppViewerCheckResult{}, err
	}
	if targetAgent.ProjectID != projectID {
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}

	// Ordinary viewer-to-owner message authorization with system-plane bypass OFF.
	allowed, _, _ := h.server.authorizeAgentMessage(ctx, identity, targetAgent, false)
	if !allowed {
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}

	displayName := targetAgent.Name
	if displayName == "" {
		displayName = targetAgent.Slug
	}
	if requireRunning {
		if targetAgent.Phase != "running" {
			return artifacts.AppViewerCheckResult{OwnerDisplayName: displayName}, artifacts.ErrAppAgentTemporarilyUnavailable
		}
	}
	return artifacts.AppViewerCheckResult{OwnerDisplayName: displayName}, nil
}

func (h *artifactAppHost) EvaluateAppInputPolicy(ctx context.Context, projectID, ownerAgentID, action, canonicalInputJSON string) error {
	if h.server == nil {
		return artifacts.ErrAppPolicyDenied
	}
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		return artifacts.ErrAppPolicyDenied
	}
	targetAgent, err := h.server.store.GetAgent(ctx, ownerAgentID)
	if err != nil {
		return artifacts.ErrAppPolicyDenied
	}
	return evaluateAppInputMessagePolicies(ctx, h.server, projectID, identity.ID(), ownerAgentID, targetAgent.Slug, action, canonicalInputJSON)
}

func (h *artifactAppHost) SnapshotViewerAuthority(ctx context.Context, projectID string) (artifacts.AppAuthoritySnapshot, error) {
	if h.server == nil {
		return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppForbidden
	}
	return buildViewerAuthoritySnapshot(GetIdentityFromContext(ctx), projectID)
}

func buildViewerAuthoritySnapshot(identity Identity, projectID string) (artifacts.AppAuthoritySnapshot, error) {
	if isNilIdentity(identity) {
		return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppForbidden
	}
	snap := artifacts.AppAuthoritySnapshot{
		PrincipalKind: artifacts.PrincipalKindUser,
		PrincipalID:   identity.ID(),
		ProjectID:     projectID,
	}
	switch id := identity.(type) {
	case *AuthenticatedUser:
		snap.CredentialKind = "session"
	case *DevUser:
		snap.CredentialKind = "dev"
	case *ScopedUserIdentity:
		snap.CredentialKind = string(id.CredentialKind())
		snap.RevocableGrantID = id.CredentialID()
		snap.Audience = id.OAuthResource()
		snap.ScopeCeiling = slices.Clone(id.ScopedScopes())
	default:
		return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppForbidden
	}
	return snap, nil
}

func (h *artifactAppHost) RevalidateDeferredViewer(ctx context.Context, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
	return revalidateDeferredAppViewer(ctx, h.server, projectID, ownerAgentID, snap)
}

func revalidateDeferredAppViewer(ctx context.Context, s *Server, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
	if s == nil || s.store == nil || s.authzService == nil {
		return false, nil
	}
	if snap.PrincipalKind != artifacts.PrincipalKindUser || snap.PrincipalID == "" || snap.ProjectID != projectID {
		return false, nil
	}
	now := time.Now().UTC()
	if snap.ExpiresAt != nil && !snap.ExpiresAt.After(now) {
		return false, nil
	}

	user, err := s.store.GetUser(ctx, snap.PrincipalID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if user.Status != store.UserStatusActive {
		return false, nil
	}

	var ident Identity = NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "app-deferred")

	// If the original credential was a scoped UAT, verify it has not been
	// revoked or expired and still covers artifact.read, artifact.app.invoke,
	// and agent.message on this project.
	if snap.RevocableGrantID != "" {
		tok, err := s.store.GetUserAccessToken(ctx, snap.RevocableGrantID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if tok.UserID != user.ID || tok.Revoked || (tok.ExpiresAt != nil && !tok.ExpiresAt.After(now)) {
			return false, nil
		}
		if !slices.Contains(snap.ScopeCeiling, "artifact:read") ||
			!slices.Contains(snap.ScopeCeiling, "artifact:app:invoke") ||
			!slices.Contains(snap.ScopeCeiling, "agent:message") {
			return false, nil
		}
		if tok.ProjectID != "" && tok.ProjectID != projectID {
			return false, nil
		}
	}

	// Re-check artifact.read and artifact.app.invoke under current project policy.
	artRes := Resource{Type: permissions.ResourceArtifact, ParentType: permissions.ResourceProject, ParentID: projectID}
	if !s.authzService.CheckAccess(ctx, ident, artRes, Action(permissions.ActionRead)).Allowed {
		return false, nil
	}
	if !s.authzService.CheckAccess(ctx, ident, artRes, Action(permissions.ActionAppInvoke)).Allowed {
		return false, nil
	}

	targetAgent, err := s.store.GetAgent(ctx, ownerAgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if targetAgent.ProjectID != projectID {
		return false, nil
	}
	allowed, _, _ := s.authorizeAgentMessage(ctx, ident, targetAgent, false)
	return allowed, nil
}

func (h *artifactAppHost) NotifyAppRequestAdmitted(targetAgentID string) {
	if d := h.server.ArtifactAppDispatcher(); d != nil {
		d.Nudge(targetAgentID)
	}
}
