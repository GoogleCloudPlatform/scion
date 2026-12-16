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
	"context"
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ResolvedClient holds the validated registration metadata for an OAuth client.
type ResolvedClient struct {
	ClientID      string
	ClientName    string
	ClientKind    string
	RedirectURIs  []string
	AllowedScopes []string
}

// ResolveClient looks up an OAuth client by client_id. In P1, only
// preregistered static public clients (server.mcp.oauth.static_clients) are
// resolved; P2 adds DCR and CIMD resolution.
func (s *Service) ResolveClient(_ context.Context, clientID string) (*ResolvedClient, bool) {
	if s.deps == nil || strings.TrimSpace(clientID) == "" {
		return nil, false
	}
	for _, sc := range s.deps.StaticClients() {
		if sc.ClientID == clientID {
			name := sc.ClientName
			if name == "" {
				name = sc.ClientID
			}
			return &ResolvedClient{
				ClientID:      sc.ClientID,
				ClientName:    name,
				ClientKind:    store.MCPOAuthClientKindStatic,
				RedirectURIs:  append([]string(nil), sc.RedirectURIs...),
				AllowedScopes: append([]string(nil), sc.AllowedScopes...),
			}, true
		}
	}
	return nil, false
}

// ValidateRedirectURI validates candidate against registered redirect URIs.
// Rules (inc2-design.md §3.3):
//   - Candidate must parse cleanly, have no fragment (#), and have no userinfo.
//   - Non-loopback URIs must use https://.
//   - Exact string match against registered URIs, EXCEPT RFC 8252 §7.3 loopback
//     native clients: http://127.0.0.1, http://[::1], or http://localhost permit
//     any ephemeral port while scheme, host, path, and query must match exactly.
func ValidateRedirectURI(registered []string, candidate string) bool {
	cand, ok := parseValidRedirectURI(candidate)
	if !ok {
		return false
	}
	candLoopback := isRFC8252Loopback(cand)

	for _, rawReg := range registered {
		reg, regOK := parseValidRedirectURI(rawReg)
		if !regOK {
			continue
		}
		if rawReg == candidate {
			return true
		}
		if candLoopback && isRFC8252Loopback(reg) {
			if strings.EqualFold(reg.Hostname(), cand.Hostname()) &&
				reg.Path == cand.Path &&
				reg.RawQuery == cand.RawQuery {
				return true
			}
		}
	}
	return false
}

func parseValidRedirectURI(raw string) (*url.URL, bool) {
	if raw == "" || strings.Contains(raw, "#") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return u, true
	}
	if scheme == "http" && isRFC8252Loopback(u) {
		return u, true
	}
	return nil, false
}

func isRFC8252Loopback(u *url.URL) bool {
	if !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}
