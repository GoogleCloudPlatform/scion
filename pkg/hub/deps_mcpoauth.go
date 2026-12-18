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
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type mcpOAuthDeps struct {
	s *Server
}

var _ mcpoauth.Deps = mcpOAuthDeps{}

func (d mcpOAuthDeps) Store() store.Store { return d.s.store }

func (d mcpOAuthDeps) ExperimentEnabled(name string) bool { return d.s.experimentEnabled(name) }

func (d mcpOAuthDeps) MCPPublicURL() string { return d.s.config.MCPPublicURL }

func (d mcpOAuthDeps) MCPPath() string { return d.s.config.MCPPath }

func (d mcpOAuthDeps) WebPublicURL() string { return d.s.HubEndpoints().Public }

func (d mcpOAuthDeps) StaticClients() []config.MCPOAuthStaticClientConfig {
	if ops := d.s.GetOperationalSettings(); ops != nil {
		if clients, ok := ops.MCPOAuthStaticClients(); ok {
			return clients
		}
		if _, inDB := ops.rawSection(opsettings.MCPSectionName); inDB {
			return nil
		}
	}
	return d.s.config.MCPOAuthStaticClients
}

func (d mcpOAuthDeps) IsReservedIdentity(email string) bool {
	return d.s.authConfig.isTransportIdentity(email) || isReservedTestIdentityEmail(email)
}

func (d mcpOAuthDeps) HasActiveWebSession(r *http.Request) bool {
	tok := extractBearerToken(r)
	if tok == "" {
		return false
	}
	if d.s.authConfig.DevAuthEnabled && apiclient.ValidateDevToken(tok, d.s.authConfig.DevAuthToken) {
		return true
	}
	if d.s.userTokenService != nil && detectTokenType(tok) == tokenTypeUser {
		if claims, err := d.s.userTokenService.ValidateUserToken(tok); err == nil && claims != nil {
			if !d.IsReservedIdentity(claims.Email) {
				if u, err := d.s.store.GetUser(r.Context(), claims.Subject); err == nil && u != nil && u.Status == "active" && u.IsHumanKind() {
					return true
				}
			}
		}
	}
	return false
}

func (d mcpOAuthDeps) InteractiveHumanCaller(r *http.Request) (principal.UserIdentity, error) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		return nil, mcpoauth.ErrCallerUnauthenticated
	}
	user := GetUserIdentityFromContext(ctx)
	if user == nil {
		return nil, mcpoauth.ErrCallerForbidden
	}
	if IsScopedUserIdentity(identity) {
		return nil, mcpoauth.ErrCallerForbidden
	}
	if _, federated := identity.(FederatedIdentity); federated {
		return nil, mcpoauth.ErrCallerForbidden
	}
	kind := requestCredentialKind(ctx, identity)
	if kind != CredentialKindInteractive && kind != CredentialKindDev {
		return nil, mcpoauth.ErrCallerForbidden
	}
	if d.IsReservedIdentity(user.Email()) {
		return nil, mcpoauth.ErrCallerForbidden
	}
	if d.s.store == nil {
		return nil, mcpoauth.ErrCallerForbidden
	}
	stored, err := d.s.store.GetUser(ctx, user.ID())
	if err != nil || stored == nil || stored.Status != "active" || !stored.IsHumanKind() {
		return nil, mcpoauth.ErrCallerForbidden
	}
	return user, nil
}

func (d mcpOAuthDeps) CanAccessProject(ctx context.Context, user principal.UserIdentity, projectID string) (bool, error) {
	if d.s.store == nil || d.s.authzService == nil {
		return false, nil
	}
	proj, err := d.s.store.GetProject(ctx, projectID)
	if err != nil {
		return false, nil
	}
	dec := d.s.authzService.CheckAccess(ctx, user, Resource{Type: "project", ID: proj.ID}, ActionRead)
	return dec.Allowed, nil
}

func (d mcpOAuthDeps) EmitAuditEvent(ctx context.Context, eventType string, actorUserID string, details map[string]any) {
	d.s.mu.RLock()
	logger := d.s.auditLogger
	d.s.mu.RUnlock()
	LogMCPOAuthAuditEvent(ctx, logger, &MCPOAuthAuditEvent{
		EventType:   eventType,
		ActorUserID: actorUserID,
		Details:     details,
		Timestamp:   d.Now(),
	})
}

func (d mcpOAuthDeps) ClientIP(r *http.Request) string { return d.s.ResolveClientIP(r) }

func (d mcpOAuthDeps) Now() time.Time { return time.Now().UTC() }

func (s *Server) mcpOAuthArea() *mcpoauth.Service {
	return mcpoauth.NewWithRuntime(mcpOAuthDeps{s}, s.mcpOAuthRuntime)
}

func (s *Server) handleMCPOAuthPRM(w http.ResponseWriter, r *http.Request) {
	s.mcpOAuthArea().HandleProtectedResourceMetadata(w, r)
}

func (s *Server) handleMCPOAuthASMetadata(w http.ResponseWriter, r *http.Request) {
	s.mcpOAuthArea().HandleAuthorizationServerMetadata(w, r)
}

func (s *Server) handleMCPOAuthToken(w http.ResponseWriter, r *http.Request) {
	s.mcpOAuthArea().HandleToken(w, r)
}

func (s *Server) handleMCPOAuthRegister(w http.ResponseWriter, r *http.Request) {
	s.mcpOAuthArea().HandleRegister(w, r)
}

func (s *Server) handleMCPOAuthRevoke(w http.ResponseWriter, r *http.Request) {
	s.mcpOAuthArea().HandleRevoke(w, r)
}

func (s *Server) startMCPOAuthSweeper(ctx context.Context) {
	s.mu.Lock()
	if s.mcpOAuthSweeper == nil {
		s.mcpOAuthSweeper = mcpoauth.NewSweeper(mcpOAuthDeps{s}, 0)
	}
	sw := s.mcpOAuthSweeper
	s.mu.Unlock()
	sw.Start(ctx)
}

func (s *Server) stopMCPOAuthSweeper() {
	s.mu.RLock()
	sw := s.mcpOAuthSweeper
	s.mu.RUnlock()
	if sw != nil {
		sw.Stop()
	}
}

func (s *Server) handleMCPOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	s.mcpOAuthArea().HandleAuthorize(w, r)
}

func (s *Server) handleMCPOAuthConsent(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	s.mcpOAuthArea().HandleConsent(w, r, id)
}

func (s *Server) handleUserMeOAuthGrants(w http.ResponseWriter, r *http.Request) {
	s.mcpOAuthArea().HandleListGrants(w, r)
}

func (s *Server) handleUserMeOAuthGrantByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	s.mcpOAuthArea().HandleDeleteGrant(w, r, id)
}

func (s *Server) validateMCPOAuthAccessToken(ctx context.Context, token string) (*ScopedUserIdentity, error) {
	ident, err := s.mcpOAuthArea().ValidateAccessToken(ctx, token)
	if mcpoauth.IsErrUserSuspended(err) {
		return nil, ErrUserSuspended
	}
	return ident, err
}
