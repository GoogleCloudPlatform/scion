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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Test-only *Server forwarders to (*authorizeService) kept for staying class-W
// hub tests without leaving unused production methods on *Server.

func (s *Server) authorizeWithMessage(w http.ResponseWriter, r *http.Request, resource Resource, action Action, msg string) bool {
	svc := s.authorizeSvc()
	return svc.AuthorizeWithMessage(w, r, resource, action, msg)
}

func (s *Server) requireAdminFor(w http.ResponseWriter, r *http.Request, reason authzop.SessionOnlyReason) (UserIdentity, bool) {
	svc := s.authorizeSvc()
	return svc.RequireAdminFor(w, r, reason)
}

func (s *Server) authorizeDelegatedAgentMessage(ctx context.Context, sender Identity, target *store.Agent) (bool, string, *MessageDecision) {
	svc := s.authorizeSvc()
	return svc.AuthorizeDelegatedAgentMessage(ctx, sender, target)
}

func (s *Server) authorizeUserToAgent(ctx context.Context, senderIdentity Identity, targetAgent *store.Agent) (bool, string) {
	svc := s.authorizeSvc()
	return svc.AuthorizeUserToAgent(ctx, senderIdentity, targetAgent)
}

func (s *Server) authorizeAgentToAgent(ctx context.Context, senderIdentity Identity, targetAgent *store.Agent) MessageDecision {
	svc := s.authorizeSvc()
	return svc.AuthorizeAgentToAgent(ctx, senderIdentity, targetAgent)
}

func (s *Server) evaluateSameProjectModes(sender, target *store.Agent) MessageDecision {
	svc := s.authorizeSvc()
	return svc.EvaluateSameProjectModes(sender, target)
}

func (s *Server) isActiveMember(ctx context.Context, userID, projectID string) bool {
	svc := s.authorizeSvc()
	return svc.IsActiveMember(ctx, userID, projectID)
}

func (s *Server) hasCatalogWideListAccess(ctx context.Context, identity Identity, resourceType, permissionID string) bool {
	svc := s.authorizeSvc()
	return svc.HasCatalogWideListAccess(ctx, identity, resourceType, permissionID)
}

func scheduleAuthoringCredentialAllowed(r *http.Request) bool {
	return scheduleAuthoringCredentialAllowedWith(r, baseDeps{}, baseDeps{})
}
