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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
)

// purgeCountingStore records the purge calls the soft-delete-purge job
// makes. Every other store method is unused here.
type purgeCountingStore struct {
	store.Store
	mu                       sync.Mutex
	agentCutoffs             []time.Time
	eventCalls               int
	triggerReapCalls         int
	triggerReconcileCalls    int
	triggerHistoryPurgeCall  int
	triggerClaimReleaseCalls int
	triggerClaimPurgeCalls   int
}

// ListSoftDeletedAgentsBefore is the agent purge's first store call
// (purgeExpiredAgents); it finds nothing to purge here.
func (p *purgeCountingStore) ListSoftDeletedAgentsBefore(_ context.Context, cutoff time.Time, _ string, _ int) ([]*store.Agent, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.agentCutoffs = append(p.agentCutoffs, cutoff)
	return nil, nil
}

func (p *purgeCountingStore) PurgeOldScheduledEvents(_ context.Context, _ time.Time) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.eventCalls++
	return 0, nil
}

func (p *purgeCountingStore) ReapExpiredTriggerFires(_ context.Context, _ time.Time, _ int) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.triggerReapCalls++
	return 0, nil
}

func (p *purgeCountingStore) ReconcileOrphanedPendingTriggerEvents(_ context.Context, _ string, _, _ time.Time, _ string, _ int) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.triggerReconcileCalls++
	return 0, nil
}

func (p *purgeCountingStore) PurgeOldTriggerHistory(_ context.Context, _ time.Time) (int, int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.triggerHistoryPurgeCall++
	return 0, 0, nil
}

func (p *purgeCountingStore) PurgeOldTriggerHistoryWithPayloadRefs(_ context.Context, _ time.Time) (int, int, []string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.triggerHistoryPurgeCall++
	return 0, 0, nil, nil
}

func (p *purgeCountingStore) ReleaseTerminalTriggerSubjectClaims(_ context.Context, _ time.Time) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.triggerClaimReleaseCalls++
	return 0, nil
}

func (p *purgeCountingStore) PurgeOldTriggerSubjectClaims(_ context.Context, _ time.Time) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.triggerClaimPurgeCalls++
	return 0, nil
}

func (p *purgeCountingStore) PurgeExpiredRotatedWebhookSecrets(_ context.Context, _ time.Time, _ time.Duration) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return 0, nil
}

func (p *purgeCountingStore) ListOrphanedBoundWebhookEndpoints(_ context.Context, _ int) ([]store.WebhookEndpoint, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return nil, nil
}

// ChatTriggerBindingStore implements store.ChatTriggerBindingStoreProvider so
// trigger maintenance observes that this partial test double has no backing
// chat-binding store instead of calling through the nil embedded store.Store.
func (p *purgeCountingStore) ChatTriggerBindingStore() store.ChatTriggerBindingStore {
	return nil
}

func (p *purgeCountingStore) counts() (agents, events int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.agentCutoffs), p.eventCalls
}

func (p *purgeCountingStore) triggerMaintenanceCounts() (reap, reconcile, purge, claimRelease, claimPurge int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.triggerReapCalls, p.triggerReconcileCalls, p.triggerHistoryPurgeCall, p.triggerClaimReleaseCalls, p.triggerClaimPurgeCalls
}

// The scheduled-event purge runs on every tick, whatever the soft-delete
// retention, while the agent purge follows the live retention: a hub
// started with retention 0 purges old scheduled events but no agents until
// a retention is saved (ptone/scion#4517).
func TestPurgeHandler_ScheduledEventPurgeIgnoresRetention(t *testing.T) {
	st := &purgeCountingStore{}
	srv := &Server{store: st}
	srv.recordStartupLayer1Values() // startup retention 0

	srv.purgeHandler()(context.Background())
	agents, events := st.counts()
	assert.Equal(t, 0, agents, "retention 0 does not purge soft-deleted agents")
	assert.Equal(t, 1, events, "a hub started with retention 0 purges old scheduled events")

	ApplySnapshot(srv, Layer1Snapshot{SoftDeleteRetention: "1h"})
	srv.purgeHandler()(context.Background())
	agents, events = st.counts()
	assert.Equal(t, 1, agents, "the saved retention runs the agent purge")
	assert.Equal(t, 2, events, "the scheduled-event purge runs on every tick")

	st2 := &purgeCountingStore{}
	srv2 := &Server{store: st2}
	srv2.config.SoftDeleteRetention = 72 * time.Hour
	srv2.recordStartupLayer1Values()
	srv2.purgeHandler()(context.Background())
	agents, events = st2.counts()
	assert.Equal(t, 1, agents)
	assert.Equal(t, 1, events, "a hub started with a retention purges old scheduled events")
}

// A retention saved as 0 skips the agent purge, so agents soft-deleted
// under an earlier retention stay, as on a hub started with retention 0.
func TestPurgeHandler_ZeroRetentionSkipsAgentPurge(t *testing.T) {
	st := &purgeCountingStore{}
	srv := &Server{store: st}
	srv.config.SoftDeleteRetention = 72 * time.Hour
	srv.recordStartupLayer1Values()

	ApplySnapshot(srv, Layer1Snapshot{SoftDeleteRetention: "0s"})
	retention, _ := srv.softDeleteSettings()
	assert.Zero(t, retention, "a saved 0 applies")

	srv.purgeHandler()(context.Background())
	agents, _ := st.counts()
	assert.Equal(t, 0, agents, "retention 0 does not purge soft-deleted agents")
}

func TestPurgeHandler_RunsTriggerMaintenance(t *testing.T) {
	st := &purgeCountingStore{}
	srv := &Server{store: st}
	srv.recordStartupLayer1Values()

	srv.purgeHandler()(context.Background())
	reap, reconcile, purge, claimRelease, claimPurge := st.triggerMaintenanceCounts()
	assert.Equal(t, 1, reap, "purgeHandler reaps expired trigger fires")
	assert.Equal(t, 1, reconcile, "purgeHandler reconciles orphaned pending trigger events")
	assert.Equal(t, 1, purge, "purgeHandler purges old trigger history")
	assert.Equal(t, 1, claimRelease, "purgeHandler releases terminal trigger subject claims")
	assert.Equal(t, 1, claimPurge, "purgeHandler purges old released trigger subject claims")
}
