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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
)

// ConnectionInfoResponse is the sanitized, non-secret MCP connection metadata
// returned by GET /api/v1/mcp/connection-info for authenticated interactive
// human users. It never includes tokens, secrets, or internal host/port wiring.
type ConnectionInfoResponse struct {
	Enabled         bool   `json:"enabled"`
	OAuthEnabled    bool   `json:"oauth_enabled"`
	Endpoint        string `json:"endpoint,omitempty"`
	ListenerEnabled bool   `json:"listener_enabled"`
}

// HandleConnectionInfo handles GET /api/v1/mcp/connection-info.
// Returns sanitized non-secret connection details so users can discover the
// Hub's MCP endpoint and supported authentication methods from the web UI.
func (s *Service) HandleConnectionInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
		return
	}
	if _, err := s.deps.InteractiveHumanCaller(r); err != nil {
		writeCallerAuthError(w, err)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	if !s.deps.ExperimentEnabled(experiments.MCPServer) {
		writeJSONResponse(w, http.StatusOK, ConnectionInfoResponse{
			Enabled:         false,
			OAuthEnabled:    false,
			ListenerEnabled: false,
		})
		return
	}

	ep, ok := s.canonicalEndpoints()
	resp := ConnectionInfoResponse{
		Enabled:         true,
		OAuthEnabled:    ok && s.deps.ExperimentEnabled(experiments.MCPOAuth),
		ListenerEnabled: s.deps.MCPListenerEnabled(),
	}
	if ok {
		resp.Endpoint = ep.ResourceURL
	}
	writeJSONResponse(w, http.StatusOK, resp)
}
