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
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ErrJiraSiteHasLinks is returned by DisconnectJiraSite when Jira project links
// still exist and force is false (mapped to HTTP 409 jira_site_has_links).
var ErrJiraSiteHasLinks = errors.New("jira site still has linked Scion projects")

const (
	jiraHealthLockWaitTimeout  = 5 * time.Second
	jiraHealthLockPollInterval = 25 * time.Millisecond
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

// JiraLinkService returns a jiraapp.LinkService wired to this Server's store,
// shared token minter, SSRF-safe Atlassian client, effective site config, and
// clock. Step 2 HTTP handlers call this for link assignment, binding, verify,
// and read models so handlers stay thin.
func (s *Server) JiraLinkService() *jiraapp.LinkService {
	return jiraapp.NewLinkService(jiraapp.LinkServiceConfig{
		Store:  s.store,
		Minter: s.JiraMinter(),
		Client: s.JiraClient(),
		SiteConfigFunc: func() jiraapp.SiteConfig {
			cfg := s.effectiveJiraConfig()
			return jiraapp.SiteConfig{
				SiteURL:    cfg.SiteURL,
				CloudID:    cfg.CloudID,
				MCPEnabled: cfg.MCPEnabled,
			}
		},
		Now: s.jiraNow,
	})
}

func (s *Server) jiraHealthSemaphore() chan struct{} {
	s.jiraASALocksMu.Lock()
	defer s.jiraASALocksMu.Unlock()
	if s.jiraHealthLock == nil {
		s.jiraHealthLock = make(chan struct{}, 1)
	}
	return s.jiraHealthLock
}

// acquireJiraHealthCheckLock serializes forced site-change/disconnect link
// status transitions against the Phase A4 health sweep using an in-process
// semaphore plus the cluster-wide store.LockJiraHealthCheck advisory lock when
// supported by the store backend (§3.3).
func (s *Server) acquireJiraHealthCheckLock(ctx context.Context) (func(), error) {
	sem := s.jiraHealthSemaphore()
	deadline := time.NewTimer(jiraHealthLockWaitTimeout)
	defer deadline.Stop()

	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-deadline.C:
		return nil, fmt.Errorf("timed out waiting for Jira health check lock")
	}

	releaseLocal := func() { <-sem }

	locker, ok := s.store.(store.AdvisoryLocker)
	if !ok {
		return releaseLocal, nil
	}

	for {
		acquired, releaseAdvisory, err := locker.TryAdvisoryLock(ctx, store.LockJiraHealthCheck)
		if err != nil {
			releaseLocal()
			return nil, fmt.Errorf("acquire Jira health check advisory lock: %w", err)
		}
		if acquired {
			return func() {
				if releaseErr := releaseAdvisory(); releaseErr != nil {
					slog.Warn("Failed to release Jira health check advisory lock", "error", releaseErr)
				}
				releaseLocal()
			}, nil
		}
		_ = releaseAdvisory()

		select {
		case <-ctx.Done():
			releaseLocal()
			return nil, ctx.Err()
		case <-deadline.C:
			releaseLocal()
			return nil, fmt.Errorf("timed out waiting for Jira health check advisory lock")
		case <-time.After(jiraHealthLockPollInterval):
		}
	}
}

// MarkAllJiraLinksSiteMismatch marks every existing Jira project link as
// site_mismatch in a single transaction under LockJiraHealthCheck (§3.3).
func (s *Server) MarkAllJiraLinksSiteMismatch(ctx context.Context) (int, error) {
	if s.store == nil {
		return 0, nil
	}
	releaseLock, err := s.acquireJiraHealthCheckLock(ctx)
	if err != nil {
		return 0, err
	}
	defer releaseLock()
	return s.store.MarkAllJiraProjectLinksSiteMismatch(ctx, s.jiraNow())
}

// listAllLinkedJiraProjects returns all Scion projects currently holding a
// JiraProjectLink, sorted by project name ascending, for 409 conflict details.
func (s *Server) listAllLinkedJiraProjects(ctx context.Context) ([]jiraapp.AssignedProjectRef, error) {
	if s.store == nil {
		return nil, nil
	}
	byASA, err := s.JiraLinkService().ListAssignedProjectsByASA(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]jiraapp.AssignedProjectRef, 0)
	for _, refs := range byASA {
		out = append(out, refs...)
	}
	// Deterministic ordering by name then ID.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && (out[j].Name < out[j-1].Name || (out[j].Name == out[j-1].Name && out[j].ID < out[j-1].ID)); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// DisconnectJiraSite disconnects the Hub's Jira Cloud site configuration
// (reusable entry point for Step 2's DELETE /api/v1/jira, §3.7).
//
// When Jira project links exist and force is false, it returns
// (0, linkedProjects, ErrJiraSiteHasLinks) without modifying configuration or
// links. When force is true (or no links exist), it clears SiteURL, CloudID,
// WebhooksEnabled, and MCPEnabled, persists the updated config, and—when links
// exist—marks every link site_mismatch in one transaction under
// LockJiraHealthCheck.
func (s *Server) DisconnectJiraSite(
	ctx context.Context,
	force bool,
	updatedBy string,
) (int, []jiraapp.AssignedProjectRef, error) {
	linkedProjects, err := s.listAllLinkedJiraProjects(ctx)
	if err != nil {
		return 0, nil, err
	}
	if len(linkedProjects) > 0 && !force {
		return 0, linkedProjects, ErrJiraSiteHasLinks
	}

	s.mu.RLock()
	next := s.config.JiraConfig
	s.mu.RUnlock()

	next.SiteURL = ""
	next.CloudID = ""
	next.WebhooksEnabled = false
	next.MCPEnabled = false

	var releaseLock func()
	if len(linkedProjects) > 0 {
		releaseLock, err = s.acquireJiraHealthCheckLock(ctx)
		if err != nil {
			return 0, nil, err
		}
		defer releaseLock()
	}

	if ops := s.GetOperationalSettings(); ops != nil {
		if err := s.persistJiraConfigToDB(ctx, ops, next, updatedBy); err != nil {
			return 0, nil, err
		}
	} else if err := s.persistJiraConfigToYAML(next); err != nil {
		slog.Warn("Failed to persist disconnected Jira config to settings.yaml (in-memory config updated)", "error", err)
	}

	s.mu.Lock()
	s.config.JiraConfig = next
	s.mu.Unlock()

	marked := 0
	if len(linkedProjects) > 0 && s.store != nil {
		marked, err = s.store.MarkAllJiraProjectLinksSiteMismatch(ctx, s.jiraNow())
		if err != nil {
			return 0, nil, err
		}
	}
	return marked, nil, nil
}
