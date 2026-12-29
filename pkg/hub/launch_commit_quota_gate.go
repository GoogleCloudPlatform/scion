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
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"golang.org/x/sync/singleflight"
)

// The fleet-wide rollout gate for launch-commit quota reservation
// (ptone/scion#2028). Create-time reservations for non-managed agents and
// pre-dispatch capacity counting (created/provisioning) stay active until
// every live hub instance in hub_instances advertises
// api.HubInstanceFeatureLaunchCommitQuotaV1, proving that every replica
// reserves broker and project quota inside createUnderClaim before dispatch.
//
// Request paths use a 30-second TTL cache (launchCommitQuotaAllowed) so steady
// traffic does not read hub_instances on every request; startup and hourly
// quota reconciliation read synchronously (launchCommitQuotaAllowedFresh).
// The gate fails closed (false) on any store read error, unreadable stats,
// any live row lacking launch_commit_quota_v1, or zero live rows when this
// server's hub-instance registry loop is active.

const (
	launchCommitQuotaGateTTL         = 30 * time.Second
	launchCommitQuotaGateReadTimeout = 5 * time.Second
)

type launchCommitQuotaGate struct {
	mu          sync.Mutex
	flight      singleflight.Group
	value       bool
	refreshedAt time.Time
}

// launchCommitQuotaGateNow is the gate's clock (tests replace it).
var launchCommitQuotaGateNow = time.Now

// hubInstanceRegistryActive reports whether this server runs background
// services (real single-node or HA Hub, as opposed to a unit/integration test
// server created without StartBackgroundServices). Checking s.scheduler != nil
// alongside s.hubInstanceRegistryStop != nil ensures tick-0 quota reconcile
// during StartBackgroundServices (before startHubInstanceRegistry runs) also
// fails closed when live == 0 (ptone/scion#2028 O1).
func (s *Server) hubInstanceRegistryActive() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	active := s.hubInstanceRegistryStop != nil || s.scheduler != nil
	s.mu.Unlock()
	return active
}

// launchCommitQuotaAllowed reports whether every live hub instance advertises
// api.HubInstanceFeatureLaunchCommitQuotaV1, using a 30-second TTL cache.
// Concurrent misses coalesce via singleflight so at most one ListHubInstances
// refresh runs in flight per replica.
func (s *Server) launchCommitQuotaAllowed(ctx context.Context) bool {
	if s == nil {
		return false
	}
	g := &s.launchCommitQuotaGate
	g.mu.Lock()
	if !g.refreshedAt.IsZero() && launchCommitQuotaGateNow().Sub(g.refreshedAt) < launchCommitQuotaGateTTL {
		val := g.value
		g.mu.Unlock()
		return val
	}
	g.mu.Unlock()

	v, _, _ := g.flight.Do("refresh", func() (any, error) {
		// Re-check the TTL cache in case a preceding flight populated it
		// between our unlocked check above and entering Do.
		g.mu.Lock()
		if !g.refreshedAt.IsZero() && launchCommitQuotaGateNow().Sub(g.refreshedAt) < launchCommitQuotaGateTTL {
			val := g.value
			g.mu.Unlock()
			return val, nil
		}
		g.mu.Unlock()

		// Detach cancellation from whichever caller became the singleflight
		// leader so one canceled request cannot abort the shared refresh and
		// poison the TTL cache for concurrent waiters. computeLaunchCommitQuotaGate
		// still bounds the read with launchCommitQuotaGateReadTimeout.
		refreshCtx := context.Background()
		if ctx != nil {
			refreshCtx = context.WithoutCancel(ctx)
		}
		return s.launchCommitQuotaAllowedFresh(refreshCtx), nil
	})
	allowed, _ := v.(bool)
	return allowed
}

// launchCommitQuotaAllowedFresh bypasses the TTL cache, reads hub_instances
// synchronously, updates the cache, and fails closed (false) on any error.
// Errors are also cached for launchCommitQuotaGateTTL so a database outage or
// corrupt registry row does not trigger a synchronous query storm on every
// request; startup and hourly reconciliation still call this method directly
// to bypass the cache.
func (s *Server) launchCommitQuotaAllowedFresh(ctx context.Context) bool {
	if s == nil {
		return false
	}
	allowed, err := s.computeLaunchCommitQuotaGate(ctx)
	g := &s.launchCommitQuotaGate
	g.mu.Lock()
	g.refreshedAt = launchCommitQuotaGateNow()
	if err != nil {
		g.value = false
		g.mu.Unlock()
		s.lifecycleLogger().Warn("quota: hub instance registry check failed for launch_commit_quota_v1 gate; failing closed",
			"error", err)
		return false
	}
	g.value = allowed
	g.mu.Unlock()
	return allowed
}

// computeLaunchCommitQuotaGate reads hub_instances and reports whether every
// live row advertises api.HubInstanceFeatureLaunchCommitQuotaV1.
func (s *Server) computeLaunchCommitQuotaGate(ctx context.Context) (bool, error) {
	if s == nil {
		return false, nil
	}
	return computeLaunchCommitQuotaGateOn(ctx, s, s.store)
}

// computeLaunchCommitQuotaGateOn is computeLaunchCommitQuotaGate reading
// hub_instances through st: the pool store, or the transactional store of a
// caller inside a store transaction (launchCommitQuotaAllowedIn), where a
// pool read could wait on the caller's own transaction.
func computeLaunchCommitQuotaGateOn(ctx context.Context, s *Server, st store.Store) (bool, error) {
	if s == nil || st == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rctx, cancel := context.WithTimeout(ctx, launchCommitQuotaGateReadTimeout)
	defer cancel()
	rows, now, err := st.ListHubInstances(rctx, hubInstanceStaleAfter)
	if err != nil {
		return false, err
	}
	live := 0
	for _, row := range rows {
		if hubInstanceState(row, now) != HubInstanceStateLive {
			continue
		}
		live++
		var stats api.HubInstanceStats
		if len(row.Stats) > 0 {
			if err := json.Unmarshal(row.Stats, &stats); err != nil {
				return false, fmt.Errorf("unmarshal stats for hub instance %s: %w", row.ID, err)
			}
		}
		if !slices.Contains(stats.Features, api.HubInstanceFeatureLaunchCommitQuotaV1) {
			return false, nil
		}
	}
	if live == 0 {
		// On a real Hub server with the registry loop active, wait for at
		// least this process's own row to land (fail closed). On unit/integration
		// test servers without the registry loop, allow steady-state behavior
		// unless a test explicitly seeds a live row lacking the feature.
		return !s.hubInstanceRegistryActive(), nil
	}
	return true, nil
}
