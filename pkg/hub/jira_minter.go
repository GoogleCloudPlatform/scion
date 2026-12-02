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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// JiraClient returns the Hub's cached Atlassian Cloud client (and its shared
// SSRF-safe transport), configured to read effective Jira operational settings
// dynamically on every request so opsettings changes take effect without
// restart (§3.2). If a test swaps s.jiraHTTPClient, the cached client is
// rebuilt automatically to honor the injected transport.
func (s *Server) JiraClient() *jiraapp.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jiraClientLocked()
}

func (s *Server) jiraClientLocked() *jiraapp.Client {
	if s.jiraClient != nil && s.jiraClientHTTP == s.jiraHTTPClient {
		return s.jiraClient
	}
	c := jiraapp.NewClient(jiraapp.ClientConfig{
		EndpointsFunc: func() jiraapp.Endpoints {
			cfg := s.effectiveJiraConfig()
			return jiraapp.Endpoints{
				AuthURL:    cfg.AuthURL,
				APIBaseURL: cfg.APIBaseURL,
				MCPURL:     cfg.MCPURL,
			}
		},
		HTTPClient: s.jiraHTTPClient,
		Now:        s.jiraNow,
	})
	s.jiraClient = c
	s.jiraClientHTTP = s.jiraHTTPClient
	return c
}

// JiraMinter returns the Hub's shared Atlassian service account token minter
// (in-memory token cache + per-ASA 1-minute auth_failed debounce).
func (s *Server) JiraMinter() *jiraapp.Minter {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jiraMinter == nil {
		s.jiraMinter = jiraapp.NewMinter(jiraapp.MinterConfig{
			Client: s.jiraClientLocked(),
			Credentials: func(ctx context.Context, asaID string) (string, string, error) {
				if s.store == nil {
					return "", "", store.ErrNotFound
				}
				asa, err := s.store.GetJiraServiceAccount(ctx, asaID)
				if err != nil {
					return "", "", err
				}
				clientSecret, err := s.loadJiraASAClientSecret(ctx, asaID)
				if err != nil {
					return "", "", err
				}
				return asa.ClientID, clientSecret, nil
			},
			StatusRecorder: s.store,
			Now:            s.jiraNow,
		})
	}
	return s.jiraMinter
}

// InvalidateJiraASACache evicts cached tokens and auth-failure debounce state
// for asaID. Step 2 handlers call this on ASA update, verify, and delete.
func (s *Server) InvalidateJiraASACache(asaID string) {
	s.mu.RLock()
	m := s.jiraMinter
	s.mu.RUnlock()
	if m != nil {
		m.Invalidate(asaID)
	}
}

// ProbeJiraASAMCPKey loads an already-stored hub-internal Rovo MCP API key
// ("mcp_api_key" or "mcp_read_api_key") for asaID and runs a non-blocking MCP
// initialize probe without exposing the raw key value to callers. Returns
// (result, true, nil) when a key is stored, (zero, false, nil) when absent
// (store.ErrNotFound or empty), or (zero, false, err) on a secret-backend error.
func (s *Server) ProbeJiraASAMCPKey(ctx context.Context, asaID, field string) (jiraapp.MCPProbeResult, bool, error) {
	key, err := s.loadJiraASAMCPKey(ctx, asaID, field)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return jiraapp.MCPProbeResult{}, false, nil
		}
		return jiraapp.MCPProbeResult{}, false, err
	}
	if key == "" {
		return jiraapp.MCPProbeResult{}, false, nil
	}
	return s.JiraClient().ProbeMCP(ctx, key), true, nil
}
