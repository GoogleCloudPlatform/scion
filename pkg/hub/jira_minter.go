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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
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

// Compile-time assertion that jiraSourceIdentityMinter satisfies source.IdentityMinter.
var _ source.IdentityMinter = jiraSourceIdentityMinter{}

type jiraSourceIdentityMinter struct {
	srv *Server
}

// JiraSourceIdentityMinter returns Jira's source.IdentityMinter backed by
// Server's shared jiraapp.Minter (in-memory cache keyed by (ASA, access_level),
// singleflight deduplication, 10s HTTP timeout, single 5xx retry, and debounced
// auth_failed/invalid_scope recording).
func (s *Server) JiraSourceIdentityMinter() source.IdentityMinter {
	return jiraSourceIdentityMinter{srv: s}
}

func (m jiraSourceIdentityMinter) Mint(
	ctx context.Context,
	t source.Target,
	scope source.CredentialScope,
) (source.Credential, error) {
	if m.srv == nil || m.srv.store == nil {
		return source.Credential{}, errors.New("jira minter store is not available")
	}
	projectID := strings.TrimSpace(t.ProjectID)
	if projectID == "" {
		return source.Credential{}, &jiraapp.Error{
			Code:    jiraapp.ErrCodeInvalidConfig,
			Message: "target project_id is required",
		}
	}
	link, err := m.srv.store.GetJiraProjectLink(ctx, projectID)
	if err != nil {
		return source.Credential{}, err
	}
	accessLevel, err := resolveJiraMintAccessLevel(link.AccessLevel, scope)
	if err != nil {
		return source.Credential{}, err
	}
	tok, err := m.srv.JiraMinter().MintForASA(ctx, link.ServiceAccountID, accessLevel)
	if err != nil {
		return source.Credential{}, err
	}
	var granted map[string]string
	if len(tok.GrantedScopes) > 0 {
		granted = make(map[string]string, len(tok.GrantedScopes))
		for _, sc := range tok.GrantedScopes {
			if sc = strings.TrimSpace(sc); sc != "" {
				granted[sc] = "granted"
			}
		}
	}
	return source.Credential{
		Token:     tok.AccessToken,
		ExpiresAt: tok.ExpiresAt,
		Scope:     granted,
	}, nil
}

// resolveJiraMintAccessLevel narrows linkAccessLevel according to an optional
// source.CredentialScope without ever escalating a read-only project link.
func resolveJiraMintAccessLevel(linkAccessLevel string, scope source.CredentialScope) (string, error) {
	if len(scope.Permissions) == 0 {
		if _, err := jiraapp.ScopeForAccessLevel(linkAccessLevel); err != nil {
			return "", err
		}
		return linkAccessLevel, nil
	}
	wantsWrite := false
	for _, level := range scope.Permissions {
		switch strings.ToLower(strings.TrimSpace(level)) {
		case "read":
		case "write", "read_write":
			wantsWrite = true
		default:
			return "", &jiraapp.Error{
				Code:    jiraapp.ErrCodeInvalidConfig,
				Message: fmt.Sprintf("unsupported Jira credential scope level %q", level),
			}
		}
	}
	if !wantsWrite {
		return jiraapp.AccessLevelRead, nil
	}
	if linkAccessLevel != jiraapp.AccessLevelReadWrite {
		return "", &jiraapp.Error{
			Code:    jiraapp.ErrCodeAccessLevelNotAllowed,
			Message: "project Jira link is read-only; write scope is not permitted",
		}
	}
	return jiraapp.AccessLevelReadWrite, nil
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

// DisconnectJiraSite is a thin Server adapter over jiraapp.LinkService.DisconnectSite
// for DELETE /api/v1/jira (§3.7).
func (s *Server) DisconnectJiraSite(
	ctx context.Context,
	force bool,
	updatedBy string,
) ([]jiraapp.AssignedProjectRef, error) {
	withLock := func(lockCtx context.Context, fn func(context.Context) error) error {
		release, err := s.acquireJiraHealthCheckLock(lockCtx)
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
		s.config.JiraConfig = next
		s.mu.Unlock()
		return nil
	}
	return s.JiraLinkService().DisconnectSite(ctx, force, withLock, persistDisconnected)
}
