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

package mcpoauth

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// GrantView is the sanitized Connected MCP Apps projection returned by
// GET /api/v1/users/me/oauth-grants. It never includes token hashes,
// token prefixes, or internal ceiling fields.
type GrantView struct {
	ID           string     `json:"id"`
	ClientID     string     `json:"client_id"`
	ClientName   string     `json:"client_name"`
	ClientKind   string     `json:"client_kind"`
	Scopes       []string   `json:"scopes"`
	BoundaryKind string     `json:"boundary_kind"`
	ProjectID    string     `json:"project_id,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	LastUsedAt   *time.Time `json:"last_used_at,omitempty"`
}

// ListGrantsResponse is the JSON envelope for GET /api/v1/users/me/oauth-grants.
type ListGrantsResponse struct {
	Grants []GrantView `json:"grants"`
}

// HandleListGrants handles GET /api/v1/users/me/oauth-grants.
func (s *Service) HandleListGrants(w http.ResponseWriter, r *http.Request) {
	if !s.enabled() {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
		return
	}
	user, err := s.deps.InteractiveHumanCaller(r)
	if err != nil {
		writeCallerAuthError(w, err)
		return
	}
	st := s.deps.Store()
	if st == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "store unavailable")
		return
	}
	rows, err := st.ListMCPOAuthGrantsByUser(r.Context(), user.ID())
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to list oauth grants")
		return
	}

	views := make([]GrantView, 0, len(rows))
	for _, g := range rows {
		scopes := make([]string, len(g.Scopes))
		copy(scopes, g.Scopes)
		views = append(views, GrantView{
			ID:           g.ID,
			ClientID:     g.ClientID,
			ClientName:   g.ClientName,
			ClientKind:   g.ClientKind,
			Scopes:       scopes,
			BoundaryKind: g.BoundaryKind,
			ProjectID:    g.ProjectID,
			CreatedAt:    g.CreatedAt,
			LastUsedAt:   g.LastUsedAt,
		})
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSONResponse(w, http.StatusOK, ListGrantsResponse{Grants: views})
}

// HandleDeleteGrant handles DELETE /api/v1/users/me/oauth-grants/{id}.
func (s *Service) HandleDeleteGrant(w http.ResponseWriter, r *http.Request, grantID string) {
	if !s.enabled() {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", http.MethodDelete)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
		return
	}
	if isCrossSiteConsentRequest(r) {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "cross-site request rejected")
		return
	}
	user, err := s.deps.InteractiveHumanCaller(r)
	if err != nil {
		writeCallerAuthError(w, err)
		return
	}
	st := s.deps.Store()
	if st == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "store unavailable")
		return
	}

	grantID = strings.TrimSpace(grantID)
	if grantID == "" {
		writeOAuthError(w, http.StatusNotFound, "not_found", "grant not found")
		return
	}

	revoked, err := st.RevokeMCPOAuthGrantFamilyForUser(r.Context(), grantID, user.ID(), s.now())
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) || errors.Is(err, store.ErrNotFound) {
			writeOAuthError(w, http.StatusNotFound, "not_found", "grant not found")
			return
		}
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to revoke oauth grant")
		return
	}
	if !revoked {
		writeOAuthError(w, http.StatusNotFound, "not_found", "grant not found")
		return
	}

	s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.grant_revoked", user.ID(), map[string]any{
		"grant_id": grantID,
	})

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(http.StatusNoContent)
}
