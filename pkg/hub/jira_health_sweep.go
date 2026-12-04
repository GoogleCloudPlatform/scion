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
	"time"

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

	// Default bounded exponential backoff parameters for prompt health-sweep
	// lock acquisition when another sweep holds LockJiraHealthCheck.
	defaultJiraPromptSweepRetryInitial = 2 * time.Second
	defaultJiraPromptSweepRetryMax     = 1 * time.Minute
	defaultJiraPromptSweepRetryTimeout = 30 * time.Minute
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

func (s *Server) logJiraHealthSweepSummary(summary jiraapp.HealthSweepSummary) {
	if summary.Skipped {
		slog.Debug("Jira health sweep skipped", "reason", summary.SkipReason)
		return
	}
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

// runJiraHealthSweepUnderLock executes the Jira health sweep while the caller
// already owns both s.jiraSweepRunning and (when supported) store.LockJiraHealthCheck.
// Re-runs up to maxJiraSweepSiteChangeRestarts times if the site changes mid-sweep.
func (s *Server) runJiraHealthSweepUnderLock(ctx context.Context) {
	for attempt := 0; attempt <= maxJiraSweepSiteChangeRestarts; attempt++ {
		summary := s.JiraHealthSweeper().RunOnce(ctx)
		s.logJiraHealthSweepSummary(summary)
		if !summary.AbortedSiteChanged || ctx.Err() != nil {
			return
		}
	}
}

func (s *Server) jiraHealthCheckHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		// Prevent overlapping in-process sweeps (e.g. on SQLite where
		// singletonGuard has no advisory lock and a prompt worker may be active).
		s.jiraSweepMu.Lock()
		if s.jiraSweepRunning {
			s.jiraSweepMu.Unlock()
			slog.Debug("Jira health sweep skipped", "reason", "already_running")
			return
		}
		s.jiraSweepRunning = true
		s.jiraSweepMu.Unlock()

		defer func() {
			s.jiraSweepMu.Lock()
			s.jiraSweepRunning = false
			s.jiraSweepMu.Unlock()
		}()

		s.runJiraHealthSweepUnderLock(ctx)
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

// triggerJiraHealthSweepPrompt marks a prompt health sweep as needed and
// ensures the single in-process prompt worker goroutine is running.
//
// In-process coalescing sets jiraSweepPromptDirty under jiraSweepMu before
// checking jiraSweepPromptWorkerActive, so no trigger can be lost between an
// active sweep finishing and the worker exiting. When another sweep (either
// this replica's 6-hour scheduled run or another HA replica) currently holds
// store.LockJiraHealthCheck, the worker retries lock acquisition with bounded
// exponential backoff until it acquires the lock and runs a full sweep itself
// against the then-current persisted site config (no handoff, no drop).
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
	if s.jiraSweepStopped {
		s.jiraSweepMu.Unlock()
		return
	}
	s.jiraSweepPromptDirty = true
	if s.jiraSweepPromptWorkerActive {
		s.jiraSweepMu.Unlock()
		return
	}
	s.jiraSweepPromptWorkerActive = true
	s.jiraSweepPromptWg.Add(1)
	s.jiraSweepMu.Unlock()

	go s.runJiraHealthSweepPromptWorker(runCtx)
}

// waitJiraHealthSweepPrompt closes admission for new prompt health sweeps and
// waits for any active prompt-sweep worker goroutine to exit and release
// store.LockJiraHealthCheck after scheduler.Stop() has canceled its context,
// bounded by ctx.
func (s *Server) waitJiraHealthSweepPrompt(ctx context.Context) {
	s.jiraSweepMu.Lock()
	s.jiraSweepStopped = true
	s.jiraSweepMu.Unlock()

	done := make(chan struct{})
	go func() {
		s.jiraSweepPromptWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		slog.Warn("Jira prompt health sweep worker did not exit before shutdown context expired", "error", ctx.Err())
	}
}

func (s *Server) jiraPromptSweepRetryPolicy() (initial, maxBackoff, timeout time.Duration) {
	s.mu.RLock()
	initial = s.jiraSweepPromptRetryInitial
	maxBackoff = s.jiraSweepPromptRetryMax
	timeout = s.jiraSweepPromptRetryTimeout
	s.mu.RUnlock()

	if initial <= 0 {
		initial = defaultJiraPromptSweepRetryInitial
	}
	if maxBackoff <= 0 {
		maxBackoff = defaultJiraPromptSweepRetryMax
	}
	if maxBackoff < initial {
		maxBackoff = initial
	}
	if timeout <= 0 {
		timeout = defaultJiraPromptSweepRetryTimeout
	}
	return initial, maxBackoff, timeout
}

func (s *Server) runJiraHealthSweepPromptWorker(runCtx context.Context) {
	defer s.jiraSweepPromptWg.Done()

	for {
		s.jiraSweepMu.Lock()
		if !s.jiraSweepPromptDirty || runCtx.Err() != nil {
			s.jiraSweepPromptDirty = false
			s.jiraSweepPromptWorkerActive = false
			s.jiraSweepMu.Unlock()
			return
		}
		s.jiraSweepPromptDirty = false
		s.jiraSweepMu.Unlock()

		release, acquired := s.acquireJiraPromptSweepLockWithRetry(runCtx)
		if !acquired {
			continue
		}
		func() {
			defer release()
			s.runJiraHealthSweepUnderLock(runCtx)
		}()
	}
}

// acquireJiraPromptSweepLockWithRetry acquires both the in-process
// jiraSweepRunning slot and (when supported) the cluster-wide
// store.LockJiraHealthCheck advisory lock, retrying with bounded exponential
// backoff until acquired, runCtx is canceled, or the retry timeout expires.
func (s *Server) acquireJiraPromptSweepLockWithRetry(runCtx context.Context) (func(), bool) {
	initial, maxBackoff, timeout := s.jiraPromptSweepRetryPolicy()
	deadline := s.jiraNow().Add(timeout)
	backoff := initial

	for {
		if runCtx.Err() != nil {
			return nil, false
		}

		// Try to claim in-process execution slot first.
		s.jiraSweepMu.Lock()
		inProcessBusy := s.jiraSweepRunning
		if !inProcessBusy {
			s.jiraSweepRunning = true
		}
		s.jiraSweepMu.Unlock()

		if !inProcessBusy {
			locker, hasLocker := s.store.(store.AdvisoryLocker)
			if !hasLocker {
				return func() {
					s.jiraSweepMu.Lock()
					s.jiraSweepRunning = false
					s.jiraSweepMu.Unlock()
				}, true
			}

			acquired, releaseAdvisory, err := locker.TryAdvisoryLock(runCtx, store.LockJiraHealthCheck)
			if err == nil && acquired {
				return func() {
					if rerr := releaseAdvisory(); rerr != nil {
						slog.Warn("Jira prompt health sweep: advisory unlock failed", "error", rerr)
					}
					s.jiraSweepMu.Lock()
					s.jiraSweepRunning = false
					s.jiraSweepMu.Unlock()
				}, true
			}
			if err != nil {
				slog.Warn("Jira prompt health sweep: advisory lock attempt failed; will retry", "error", err)
			}
			// Release in-process slot before waiting to retry.
			s.jiraSweepMu.Lock()
			s.jiraSweepRunning = false
			s.jiraSweepMu.Unlock()
		}

		now := s.jiraNow()
		if !now.Before(deadline) {
			slog.Warn("Jira prompt health sweep: timed out waiting for health check lock; giving up",
				"timeout", timeout)
			return nil, false
		}
		wait := backoff
		if rem := deadline.Sub(now); wait > rem {
			wait = rem
		}
		timer := time.NewTimer(wait)
		select {
		case <-runCtx.Done():
			timer.Stop()
			return nil, false
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}
