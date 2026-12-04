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
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	jiraHealthCheckName = "jira-health-check"

	// maxJiraSweepSiteChangeRestarts bounds consecutive in-lock restarts when
	// the configured Jira site changes while a health sweep is in flight.
	maxJiraSweepSiteChangeRestarts = 3
)

// parseJiraASASecretKey parses a canonical hub-internal ASA secret key of the
// form "jira.asa.<uuid>.<field>" and returns (canonicalUUID, field, true).
// Non-matching keys (including JIRA_WEBHOOK_SECRET or malformed keys) return ok=false.
func parseJiraASASecretKey(name string) (asaID, field string, ok bool) {
	if !strings.HasPrefix(name, jiraReservedSecretPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(name, jiraReservedSecretPrefix)
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 || dot >= len(rest)-1 {
		return "", "", false
	}
	rawID := rest[:dot]
	rawField := rest[dot+1:]
	if !isValidJiraASASecretField(rawField) {
		return "", "", false
	}
	parsed, err := uuid.Parse(rawID)
	if err != nil {
		return "", "", false
	}
	// Require exact canonical lowercase UUID spelling so we only touch keys
	// written by JiraASASecretKey.
	canonical := parsed.String()
	if rawID != canonical {
		return "", "", false
	}
	return canonical, rawField, true
}

type hubJiraOrphanSecretStore struct {
	s *Server
}

func (o *hubJiraOrphanSecretStore) ListJiraASASecrets(ctx context.Context) ([]jiraapp.OrphanSecretMeta, error) {
	if o.s.secretBackend != nil {
		metas, err := o.s.secretBackend.List(ctx, secret.Filter{
			Scope:   store.ScopeHub,
			ScopeID: o.s.hubID,
			Type:    store.SecretTypeInternal,
		})
		if err != nil {
			return nil, err
		}
		out := make([]jiraapp.OrphanSecretMeta, 0)
		for _, m := range metas {
			if m.SecretType != store.SecretTypeInternal {
				continue
			}
			asaID, field, ok := parseJiraASASecretKey(m.Name)
			if !ok {
				continue
			}
			out = append(out, jiraapp.OrphanSecretMeta{
				Name:    m.Name,
				ASAID:   asaID,
				Field:   field,
				Created: m.Created,
				Updated: m.Updated,
			})
		}
		return out, nil
	}
	if o.s.store == nil {
		return nil, nil
	}
	secs, err := o.s.store.ListSecrets(ctx, store.SecretFilter{
		Scope:   store.ScopeHub,
		ScopeID: o.s.hubID,
		Type:    store.SecretTypeInternal,
	})
	if err != nil {
		return nil, err
	}
	out := make([]jiraapp.OrphanSecretMeta, 0)
	for _, sec := range secs {
		if sec.SecretType != store.SecretTypeInternal {
			continue
		}
		asaID, field, ok := parseJiraASASecretKey(sec.Key)
		if !ok {
			continue
		}
		out = append(out, jiraapp.OrphanSecretMeta{
			Name:    sec.Key,
			ASAID:   asaID,
			Field:   field,
			Created: sec.Created,
			Updated: sec.Updated,
		})
	}
	return out, nil
}

func (o *hubJiraOrphanSecretStore) DeleteJiraASASecret(ctx context.Context, asaID, field string) error {
	return o.s.DeleteJiraASASecret(ctx, asaID, field)
}

func (s *Server) jiraIntegrationEnabled() bool {
	return s.experimentEnabled(experiments.JiraIntegration)
}

// JiraHealthSweeper returns a jiraapp.HealthSweeper wired to this Server's
// store, SSRF-safe Atlassian client, hub-internal ASA credential loader,
// authoritative Jira site config, experiment gate, orphan-secret store, pacer,
// and clock.
func (s *Server) JiraHealthSweeper() *jiraapp.HealthSweeper {
	s.mu.RLock()
	pacer := s.jiraSweepPacer
	grace := s.jiraOrphanGraceWindow
	s.mu.RUnlock()

	return jiraapp.NewHealthSweeper(jiraapp.HealthSweeperConfig{
		Store:  s.store,
		Client: s.JiraClient(),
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
		SiteConfigFunc: func(ctx context.Context) jiraapp.SiteConfig {
			cfg := s.authoritativeJiraConfig(ctx)
			return jiraapp.SiteConfig{
				SiteURL:    cfg.SiteURL,
				CloudID:    cfg.CloudID,
				MCPEnabled: cfg.MCPEnabled,
			}
		},
		EnabledFunc:       s.jiraIntegrationEnabled,
		OrphanSecrets:     &hubJiraOrphanSecretStore{s: s},
		OrphanGraceWindow: grace,
		Pacer:             pacer,
		Now:               s.jiraNow,
	})
}

// RunJiraHealthSweepOnce executes a single Jira health sweep pass directly
// (test seam and scheduler handler body). Prevents overlapping in-process
// sweeps via jiraSweepMu; if a sweep is already running in-process, returns
// immediately with Skipped=true, SkipReason="already_running".
func (s *Server) RunJiraHealthSweepOnce(ctx context.Context) jiraapp.HealthSweepSummary {
	s.jiraSweepMu.Lock()
	if s.jiraSweepRunning {
		s.jiraSweepMu.Unlock()
		return jiraapp.HealthSweepSummary{
			Skipped:    true,
			SkipReason: "already_running",
		}
	}
	s.jiraSweepRunning = true
	s.jiraSweepMu.Unlock()

	defer func() {
		s.jiraSweepMu.Lock()
		s.jiraSweepRunning = false
		s.jiraSweepMu.Unlock()
	}()

	return s.JiraHealthSweeper().RunOnce(ctx)
}

func (s *Server) jiraHealthCheckHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		for attempt := 0; attempt <= maxJiraSweepSiteChangeRestarts; attempt++ {
			summary := s.RunJiraHealthSweepOnce(ctx)
			if summary.Skipped {
				slog.Debug("Jira health sweep skipped", "reason", summary.SkipReason)
			} else {
				slog.Info("Jira health sweep completed",
					"asas_checked", summary.ASAsChecked,
					"asas_ok", summary.ASAsOK,
					"asas_auth_failed", summary.ASAsAuthFailed,
					"asas_transient_error", summary.ASAsTransientError,
					"asas_stale_skipped", summary.ASAsStaleSkipped,
					"bindings_checked", summary.BindingsChecked,
					"bindings_ok", summary.BindingsOK,
					"bindings_failed", summary.BindingsFailed,
					"bindings_skipped_old_cloud", summary.BindingsSkippedOldCloud,
					"bindings_stale_skipped", summary.BindingsStaleSkipped,
					"bindings_transient_error", summary.BindingsTransientError,
					"orphan_secrets_deleted", summary.OrphanSecretsDeleted,
					"orphan_secrets_skipped_recent", summary.OrphanSecretsSkippedRecent,
					"aborted_site_changed", summary.AbortedSiteChanged,
				)
			}

			s.jiraSweepMu.Lock()
			rerun := s.jiraSweepRerun
			s.jiraSweepRerun = false
			s.jiraSweepMu.Unlock()

			// If the configured Jira site changed while this sweep was in
			// flight (or a prompt trigger arrived concurrently), immediately
			// re-run against the new site config while still holding
			// LockJiraHealthCheck. In multi-replica deployments, the replica
			// holding the advisory lock observes the site change via
			// authoritativeJiraConfig and runs this bounded restart even when
			// the site update landed on another replica.
			if (!summary.AbortedSiteChanged && !rerun) || ctx.Err() != nil {
				return
			}
		}
	}
}

// syncJiraHealthCheckSchedule registers or unregisters the periodic Jira Cloud
// health sweep (6-hour singleton under store.LockJiraHealthCheck, §3.7) to
// match whether a Jira site with a resolved cloud_id is configured. Safe to
// call at startup and on live config updates without duplicate registrations.
//
// jiraScheduleMu is held across the config read and scheduler mutation (and
// acquired before s.mu) so concurrent updates cannot apply stale state.
func (s *Server) syncJiraHealthCheckSchedule() {
	s.jiraScheduleMu.Lock()
	defer s.jiraScheduleMu.Unlock()

	s.mu.RLock()
	sched := s.scheduler
	siteConfigured := strings.TrimSpace(s.config.JiraConfig.SiteURL) != "" &&
		strings.TrimSpace(s.config.JiraConfig.CloudID) != ""
	s.mu.RUnlock()

	if sched == nil {
		return
	}
	if !siteConfigured {
		sched.UnregisterRecurring(jiraHealthCheckName)
		return
	}
	sched.UpsertRecurringSingleton(
		jiraHealthCheckName,
		jiraapp.DefaultHealthSweepIntervalMinutes,
		store.LockJiraHealthCheck,
		s.jiraHealthCheckHandler(),
	)
}

// triggerJiraHealthSweepPrompt schedules an asynchronous, coalesced health
// sweep run after a site change, initial cloud_id resolution, or reconnect
// (so bindings returning to a prior site are re-verified promptly rather than
// waiting up to 6 hours).
//
// If a sweep is already pending or running in this process, it latches
// jiraSweepRerun so the active sweep runs one more pass against the new site
// config before exiting. Across multiple replicas, if another replica holds
// store.LockJiraHealthCheck, TryAdvisoryLock returns false here and the lock
// holder's abort-and-restart loop in jiraHealthCheckHandler sweeps the new site.
func (s *Server) triggerJiraHealthSweepPrompt() {
	if !s.jiraIntegrationEnabled() {
		return
	}
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()
	if sched == nil {
		return
	}
	runCtx := sched.ActiveContext()
	if runCtx == nil || runCtx.Err() != nil {
		return
	}

	s.jiraSweepMu.Lock()
	if s.jiraSweepPending || s.jiraSweepRunning {
		s.jiraSweepRerun = true
		s.jiraSweepMu.Unlock()
		return
	}
	s.jiraSweepPending = true
	s.jiraSweepMu.Unlock()

	go func() {
		defer func() {
			s.jiraSweepMu.Lock()
			s.jiraSweepPending = false
			s.jiraSweepMu.Unlock()
		}()
		for extra := 0; extra <= maxJiraSweepSiteChangeRestarts; extra++ {
			if runCtx.Err() != nil {
				return
			}
			func() {
				if locker, ok := s.store.(store.AdvisoryLocker); ok {
					acquired, release, err := locker.TryAdvisoryLock(runCtx, store.LockJiraHealthCheck)
					if err != nil {
						slog.Warn("Jira prompt health sweep: advisory lock failed; skipping", "error", err)
						return
					}
					if !acquired {
						slog.Debug("Jira prompt health sweep: lock held by another replica; skipping (lock holder restarts on site change)")
						return
					}
					defer func() {
						if rerr := release(); rerr != nil {
							slog.Warn("Jira prompt health sweep: advisory unlock failed", "error", rerr)
						}
					}()
				}
				s.jiraHealthCheckHandler()(runCtx)
			}()

			s.jiraSweepMu.Lock()
			rerun := s.jiraSweepRerun
			if !rerun || runCtx.Err() != nil || extra == maxJiraSweepSiteChangeRestarts {
				s.jiraSweepPending = false
				s.jiraSweepRerun = false
				s.jiraSweepMu.Unlock()
				return
			}
			s.jiraSweepRerun = false
			s.jiraSweepMu.Unlock()
		}
	}()
}
