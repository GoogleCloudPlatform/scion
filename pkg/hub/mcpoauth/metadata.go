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
	"encoding/json"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// HandleProtectedResourceMetadata serves RFC 9728 Protected Resource Metadata.
func (s *Service) HandleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if !s.enabled() {
		http.NotFound(w, r)
		return
	}
	ep, ok := s.canonicalEndpoints()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
		return
	}

	meta := oauthex.ProtectedResourceMetadata{
		Resource:               ep.ResourceURL,
		AuthorizationServers:   []string{ep.IssuerURL},
		ScopesSupported:        SupportedScopesFor(s.artifactsAppsEnabled()),
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "Scion MCP Server",
	}
	writeJSONResponse(w, http.StatusOK, meta)
}

// HandleAuthorizationServerMetadata serves RFC 8414 Authorization Server Metadata.
func (s *Service) HandleAuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	if !s.enabled() {
		http.NotFound(w, r)
		return
	}
	ep, ok := s.canonicalEndpoints()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
		return
	}

	meta := oauthex.AuthServerMeta{
		Issuer:                                 ep.IssuerURL,
		AuthorizationEndpoint:                  ep.AuthorizationEndpoint,
		TokenEndpoint:                          ep.TokenEndpoint,
		RegistrationEndpoint:                   ep.RegistrationEndpoint,
		RevocationEndpoint:                     ep.RevocationEndpoint,
		RevocationEndpointAuthMethodsSupported: []string{"none"},
		ScopesSupported:                        SupportedScopesFor(s.artifactsAppsEnabled()),
		ResponseTypesSupported:                 []string{"code"},
		GrantTypesSupported:                    []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethodsSupported:      []string{"none"},
		CodeChallengeMethodsSupported:          []string{"S256"},
		ClientIDMetadataDocumentSupported:      true,
	}
	writeJSONResponse(w, http.StatusOK, meta)
}

func writeJSONResponse(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeOAuthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":             code,
		"error_description": description,
	})
}
