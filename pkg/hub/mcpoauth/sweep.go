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
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// Retention windows past expiry/terminal state before physical deletion.
	sweepAuthRequestRetention  = time.Hour
	sweepAuthCodeRetention     = 24 * time.Hour
	sweepAccessTokenRetention  = 24 * time.Hour
	sweepRefreshTokenRetention = 7 * 24 * time.Hour
	sweepRevokedGrantRetention = 30 * 24 * time.Hour

	defaultSweepInterval    = 15 * time.Minute
	defaultSweepPassTimeout = 30 * time.Second
)

// DefaultSweepCutoffs computes the retention cutoffs for a sweep pass at now.
func DefaultSweepCutoffs(now time.Time) store.MCPOAuthSweepCutoffs {
	t := now.UTC().Truncate(time.Microsecond)
	return store.MCPOAuthSweepCutoffs{
		AuthRequestsExpiresBefore:   t.Add(-sweepAuthRequestRetention),
		AuthCodesExpiresBefore:      t.Add(-sweepAuthCodeRetention),
		AccessTokensExpiresBefore:   t.Add(-sweepAccessTokenRetention),
		RefreshTokensTerminalBefore: t.Add(-sweepRefreshTokenRetention),
		GrantsRevokedBefore:         t.Add(-sweepRevokedGrantRetention),
		ClientsExpiresBefore:        t,
	}
}

// SweepOnce deletes past-retention expired and terminal rows across all 6 MCP
// OAuth tables. It never revokes active grants.
func (s *Service) SweepOnce(ctx context.Context) (store.MCPOAuthSweepResult, error) {
	if s == nil || s.deps == nil {
		return store.MCPOAuthSweepResult{}, nil
	}
	st := s.deps.Store()
	if st == nil {
		return store.MCPOAuthSweepResult{}, nil
	}
	return st.SweepMCPOAuthExpired(ctx, DefaultSweepCutoffs(s.now()))
}

// Sweeper manages the single background lifecycle sweep goroutine for MCP OAuth
// tables, starting on the server lifetime context and joining cleanly on Stop.
type Sweeper struct {
	service  *Service
	interval time.Duration

	mu      sync.Mutex
	cancel  context.CancelFunc
	stopped bool
	running sync.WaitGroup
}

// NewSweeper constructs a background lifecycle sweeper. When interval <= 0,
// defaultSweepInterval (15m) is used.
func NewSweeper(deps Deps, interval time.Duration) *Sweeper {
	if interval <= 0 {
		interval = defaultSweepInterval
	}
	return &Sweeper{
		service:  New(deps),
		interval: interval,
	}
}

// Start launches the single background sweep goroutine bound to ctx. Calling
// Start more than once or after Stop is a no-op.
func (sw *Sweeper) Start(ctx context.Context) {
	if sw == nil || sw.service == nil {
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)

	sw.mu.Lock()
	if sw.stopped || sw.cancel != nil {
		sw.mu.Unlock()
		cancel()
		return
	}
	sw.cancel = cancel
	sw.running.Add(1)
	sw.mu.Unlock()

	go func() {
		defer sw.running.Done()
		ticker := time.NewTicker(sw.interval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				passCtx, passCancel := context.WithTimeout(loopCtx, defaultSweepPassTimeout)
				res, err := sw.service.SweepOnce(passCtx)
				passCancel()
				if err != nil {
					if loopCtx.Err() == nil {
						slog.WarnContext(loopCtx, "mcp oauth lifecycle sweep failed", "error", err)
					}
					continue
				}
				total := res.AuthRequestsDeleted + res.AuthCodesDeleted + res.AccessTokensDeleted +
					res.RefreshTokensDeleted + res.GrantsDeleted + res.ClientsDeleted
				if total > 0 {
					slog.DebugContext(loopCtx, "mcp oauth lifecycle sweep completed",
						"auth_requests_deleted", res.AuthRequestsDeleted,
						"auth_codes_deleted", res.AuthCodesDeleted,
						"access_tokens_deleted", res.AccessTokensDeleted,
						"refresh_tokens_deleted", res.RefreshTokensDeleted,
						"grants_deleted", res.GrantsDeleted,
						"clients_deleted", res.ClientsDeleted,
					)
				}
			}
		}
	}()
}

// Stop cancels the background sweep loop and waits for the goroutine to exit.
// Safe to call multiple times or without Start.
func (sw *Sweeper) Stop() {
	if sw == nil {
		return
	}
	sw.mu.Lock()
	sw.stopped = true
	cancel := sw.cancel
	sw.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	sw.running.Wait()
}
