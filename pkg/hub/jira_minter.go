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
var ErrJiraSiteHasLinks = jiraapp.ErrSiteHasLinks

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
	allowNonAtlassian := s.config.JiraConfig.AllowNonAtlassianEndpoints
	if s.jiraClient != nil && s.jiraClientHTTP == s.jiraHTTPClient && s.jiraClientAllowNonAtlassian == allowNonAtlassian {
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
		HTTPClient:                 s.jiraHTTPClient,
		Now:                        s.jiraNow,
		AllowNonAtlassianEndpoints: allowNonAtlassian,
	})
	s.jiraClient = c
	s.jiraClientHTTP = s.jiraHTTPClient
	s.jiraClientAllowNonAtlassian = allowNonAtlassian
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
		SiteConfigFunc: func(ctx context.Context) jiraapp.SiteConfig {
			cfg := s.authoritativeJiraConfig(ctx)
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

// acquireJiraSiteConfigLock serializes in-process site-change and disconnect
// writes (PUT/DELETE /api/v1/jira). Cross-replica site-config writes serialize
// via hub_settings revision CAS (DB mode) or config.LockSettingsDir (YAML mode).
//
// Site changes intentionally do NOT contend on store.LockJiraHealthCheck: the
// periodic health sweep holds LockJiraHealthCheck for its entire rate-limited
// run (≤ 2 req/s, potentially tens of seconds), so blocking site changes on
// LockJiraHealthCheck would starve admin PUT/DELETE ?force=true requests. Under
// the derived site-mismatch model (§3.3), site changes write no link or binding
// state, and the health sweep re-checks authoritativeJiraConfig before each
// commit and routes binding writes through MutateJiraProjectLink, so concurrent
// site changes and sweeps compose safely without deadlock or starvation.
func (s *Server) acquireJiraSiteConfigLock(ctx context.Context) (func(), error) {
	sem := s.jiraHealthSemaphore()
	deadline := time.NewTimer(jiraHealthLockWaitTimeout)
	defer deadline.Stop()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-deadline.C:
		return nil, fmt.Errorf("timed out waiting for Jira site config lock")
	}
}

// DisconnectJiraSite is a thin Server adapter over jiraapp.LinkService.DisconnectSite
// for DELETE /api/v1/jira (§3.7).
func (s *Server) DisconnectJiraSite(
	ctx context.Context,
	force bool,
	updatedBy string,
) ([]jiraapp.AssignedProjectRef, error) {
	withLock := func(lockCtx context.Context, fn func(context.Context) error) error {
		release, err := s.acquireJiraSiteConfigLock(lockCtx)
		if err != nil {
			return err
		}
		defer release()
		return fn(lockCtx)
	}
	persistDisconnected := func(pCtx context.Context) error {
		next, expectedRev, err := s.authoritativeJiraConfigWithRevision(pCtx)
		if err != nil {
			return err
		}

		next.SiteURL = ""
		next.CloudID = ""
		next.WebhooksEnabled = false
		next.MCPEnabled = false

		if ops := s.GetOperationalSettings(); ops != nil {
			if err := s.persistJiraConfigToDB(pCtx, ops, next, updatedBy, expectedRev); err != nil {
				return err
			}
		} else if err := s.persistJiraConfigToYAML(next); err != nil {
			slog.Warn("Failed to persist disconnected Jira config to settings.yaml (in-memory config updated)", "error", err)
		}

		s.mu.Lock()
		next.AllowNonAtlassianEndpoints = s.config.JiraConfig.AllowNonAtlassianEndpoints
		s.config.JiraConfig = next
		s.mu.Unlock()

		// Row-first, sweep-after: only delete webhook secrets after the
		// disconnected site config has been persisted so a refused disconnect
		// (409 jira_site_has_links), CAS conflict, or DB failure never wipes
		// secrets from a still-live site. Use a detached bounded context so
		// client disconnect right after persist cannot abort secret cleanup.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(pCtx), jiraASACompensationTimeout)
		defer cleanupCancel()
		if err := deleteJiraWebhookSecrets(cleanupCtx, s); err != nil {
			return &jiraWebhookSecretCleanupError{err: err}
		}
		return nil
	}
	return s.JiraLinkService().DisconnectSite(ctx, force, withLock, persistDisconnected)
}
