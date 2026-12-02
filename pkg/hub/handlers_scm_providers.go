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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

// SCMProviderInfo describes a supported SCM provider and its hosts for clients.
type SCMProviderInfo struct {
	Provider       string   `json:"provider"`
	DisplayName    string   `json:"display_name"`
	WebHost        string   `json:"web_host"`
	WebHostAliases []string `json:"web_host_aliases,omitempty"`
	GitHosts       []string `json:"git_hosts"`
}

// SCMProvidersResponse is the response payload for GET /api/v1/scm/providers.
type SCMProvidersResponse struct {
	Providers []SCMProviderInfo `json:"providers"`
}

// handleListSCMProviders handles GET /api/v1/scm/providers (ptone/scion#1421).
//
// Returns the built-in SaaS host table from pkg/scm for authenticated clients.
// Gated behind the scm.multi_provider experiment at route registration.
func (s *Server) handleListSCMProviders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	entries := scm.DefaultHostTable().Entries()
	providers := make([]SCMProviderInfo, 0, len(entries))
	for _, e := range entries {
		providers = append(providers, SCMProviderInfo{
			Provider:       string(e.Provider),
			DisplayName:    e.Provider.DisplayName(),
			WebHost:        e.WebHost,
			WebHostAliases: e.WebHostAliases,
			GitHosts:       e.GitHosts,
		})
	}
	writeJSON(w, http.StatusOK, SCMProvidersResponse{Providers: providers})
}
