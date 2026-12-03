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

//go:build !no_sqlite

package entadapter

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type reapLogEntry struct {
	firesReaped int64
	reconciled  int64
	failed      int64
}

type reapLogCaptureHandler struct {
	mu      sync.Mutex
	entries []reapLogEntry
}

func (h *reapLogCaptureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *reapLogCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "trigger: reaped expired trigger fires" {
		return nil
	}
	var e reapLogEntry
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "fires_reaped":
			e.firesReaped = a.Value.Int64()
		case "reconciled":
			e.reconciled = a.Value.Int64()
		case "failed":
			e.failed = a.Value.Int64()
		}
		return true
	})
	h.mu.Lock()
	h.entries = append(h.entries, e)
	h.mu.Unlock()
	return nil
}
func (h *reapLogCaptureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *reapLogCaptureHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *reapLogCaptureHandler) snapshot() []reapLogEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]reapLogEntry, len(h.entries))
	copy(out, h.entries)
	return out
}

func captureReapLogs(t *testing.T) *reapLogCaptureHandler {
	t.Helper()
	h := &reapLogCaptureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

// TestReapExpiredTriggerFires_ABARaceSkipsFreshlyLeasedFire verifies that
// ReapExpiredTriggerFires re-checks lease_until <= now in its per-fire CAS
// UPDATE. If a fire transitions firing -> waiting -> firing with a fresh
// unexpired lease between the reaper's SELECT and UPDATE, the reaper must
// leave the freshly leased fire untouched.
func TestReapExpiredTriggerFires_ABARaceSkipsFreshlyLeasedFire(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	ts := cs.TriggerStore

	projID := uuid.NewString()
	trID := uuid.NewString()
	targetID := uuid.NewString()
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      projID,
		Name:           "reaper-aba-trig",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"queue"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))

	// Claim fire with a lease expiring at base+1m.
	fire := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  trID,
		EventID:    uuid.NewString(),
		Subject:    "s1",
		ActionType: store.TriggerActionMessage,
		LeaseUntil: base.Add(time.Minute),
		StartedAt:  base,
		CreatedAt:  base,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	reapNow := base.Add(2 * time.Minute) // original lease expired 1m ago
	freshLease := reapNow.Add(10 * time.Minute)

	// Simulate an ABA transition (firing -> waiting -> firing with a fresh
	// 10-minute lease) occurring between the reaper's SELECT and CAS UPDATE.
	ts.beforeReapUpdateHook = func(hctx context.Context, fireID uuid.UUID) {
		returned, rErr := cs.ReturnFiringTriggerFireToWaiting(hctx, fireID.String(), 0, "target not running")
		require.NoError(t, rErr)
		require.True(t, returned)
		reclaimed, cErr := cs.ClaimWaitingTriggerFire(hctx, fireID.String(), 1, freshLease)
		require.NoError(t, cErr)
		require.True(t, reclaimed)
	}
	defer func() { ts.beforeReapUpdateHook = nil }()

	reaped, err := cs.ReapExpiredTriggerFires(ctx, reapNow, 100)
	require.NoError(t, err)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, reaped, "reaper must not reap a fire that acquired a fresh unexpired lease")
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status)
	assert.Equal(t, "target not running", got.Error, "prior retry error must remain intact rather than being overwritten by reaper")
	assert.True(t, got.LeaseUntil.After(reapNow), "expected unexpired lease_until > %v, got %v", reapNow, got.LeaseUntil)
}

// TestReapExpiredTriggerFires_PreservesBoundSubjectClaimAndReconcilesFired
// verifies that when a hub crashes after committing agent creation and binding
// a TriggerSubjectClaim (but before FinishTriggerFire), ReapExpiredTriggerFires
// does NOT release the bound claim for the live agent and reconciles the fire
// to status=fired with the bound target_agent_id. An unbound active claim for
// a fire that crashed before agent creation is still released as before.
func TestReapExpiredTriggerFires_PreservesBoundSubjectClaimAndReconcilesFired(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)

	projID := uuid.NewString()
	trID := uuid.NewString()
	agentID := uuid.NewString()
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "reaper-claim-proj",
		Slug: "reaper-claim-" + projID[:8],
	}))
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "live-agent-1",
		Name:      "live-agent-1",
		ProjectID: projID,
		Phase:     string(state.PhaseRunning),
		Created:   base,
		Updated:   base,
	}))
	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      projID,
		Name:           "dispatch-skip-trig",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionDispatchAgent,
		ActionPayload:  `{"template":"developer","task":"work"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeSkip,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))

	// Fire 1: claim and bind subject "pr:42" to a live running agent, then crash
	// before FinishTriggerFire.
	ev1ID := uuid.NewString()
	fire1 := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  trID,
		EventID:    ev1ID,
		Subject:    "pr:42",
		ActionType: store.TriggerActionDispatchAgent,
		LeaseUntil: base.Add(10 * time.Minute),
		StartedAt:  base,
		CreatedAt:  base,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire1)
	require.NoError(t, err)
	require.True(t, claimed)

	subjClaim1, existing1, err := cs.ClaimTriggerSubject(ctx, trID, 0, "pr:42", ev1ID, fire1.ID, base, base.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Nil(t, existing1)
	require.NotNil(t, subjClaim1)

	bound, err := cs.BindTriggerSubjectClaim(ctx, subjClaim1.ID, fire1.ID, agentID, base.Add(time.Second))
	require.NoError(t, err)
	require.True(t, bound)

	// Fire 2: claim subject "pr:99" WITHOUT binding an agent (crash before agent create).
	ev2ID := uuid.NewString()
	fire2 := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  trID,
		EventID:    ev2ID,
		Subject:    "pr:99",
		ActionType: store.TriggerActionDispatchAgent,
		LeaseUntil: base.Add(10 * time.Minute),
		StartedAt:  base,
		CreatedAt:  base,
	}
	claimed, _, err = cs.ClaimTriggerFire(ctx, fire2)
	require.NoError(t, err)
	require.True(t, claimed)

	subjClaim2, existing2, err := cs.ClaimTriggerSubject(ctx, trID, 0, "pr:99", ev2ID, fire2.ID, base, base.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Nil(t, existing2)
	require.NotNil(t, subjClaim2)

	// Run reaper after lease_until.
	logCap := captureReapLogs(t)
	reapNow := base.Add(15 * time.Minute)
	reaped, err := cs.ReapExpiredTriggerFires(ctx, reapNow, 100)
	require.NoError(t, err)
	assert.Equal(t, 2, reaped)

	logs := logCap.snapshot()
	require.Len(t, logs, 1, "expected one aggregate fires_reaped info log")
	assert.Equal(t, reapLogEntry{firesReaped: 2, reconciled: 1, failed: 1}, logs[0],
		"aggregate log must distinguish reconciled bound fires from failed reaps")

	// Fire 1 must be reconciled to fired with TargetAgentID set, and its bound
	// claim must remain active for the still-running agent.
	gotFire1, err := cs.GetTriggerFire(ctx, fire1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, gotFire1.Status)
	assert.Equal(t, agentID, gotFire1.TargetAgentID)
	assert.Empty(t, gotFire1.Error)

	activeClaim1, err := cs.GetActiveTriggerSubjectClaim(ctx, trID, 0, "pr:42")
	require.NoError(t, err, "bound claim for live running agent must remain active after reap")
	assert.Equal(t, agentID, activeClaim1.AgentID)
	assert.Equal(t, fire1.ID, activeClaim1.FireID)

	// A subsequent event on "pr:42" must see the existing bound claim and must not
	// acquire a duplicate claim.
	ev3ID := uuid.NewString()
	fire3ID := uuid.NewString()
	dupClaim, dupExisting, err := cs.ClaimTriggerSubject(ctx, trID, 0, "pr:42", ev3ID, fire3ID, reapNow.Add(time.Second), reapNow.Add(-5*time.Minute))
	require.NoError(t, err)
	assert.Nil(t, dupClaim)
	require.NotNil(t, dupExisting)
	assert.Equal(t, agentID, dupExisting.AgentID)

	// Fire 2 had an unbound claim: it must be reaped to failed and its unbound
	// claim must be released.
	gotFire2, err := cs.GetTriggerFire(ctx, fire2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, gotFire2.Status)
	assert.Equal(t, "hub restarted during fire", gotFire2.Error)

	_, err = cs.GetActiveTriggerSubjectClaim(ctx, trID, 0, "pr:99")
	assert.ErrorIs(t, err, store.ErrNotFound, "unbound claim for reaped fire must be released")
}

// TestReapExpiredTriggerFires_ABARaceSkipsFreshlyLeasedBoundFire pins R1(a):
// the bound-claim reconcile CAS UPDATE must also include LeaseUntilLTE(now).
// If a bound firing row transitions firing -> waiting -> firing with a fresh
// unexpired lease between SELECT and UPDATE, the reaper must leave it in
// status=firing with TargetAgentID unset and its bound claim still active.
func TestReapExpiredTriggerFires_ABARaceSkipsFreshlyLeasedBoundFire(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	ts := cs.TriggerStore

	projID := uuid.NewString()
	trID := uuid.NewString()
	agentID := uuid.NewString()
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "reaper-bound-aba-proj",
		Slug: "reaper-bound-aba-" + projID[:8],
	}))
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "bound-aba-agent",
		Name:      "bound-aba-agent",
		ProjectID: projID,
		Phase:     string(state.PhaseRunning),
		Created:   base,
		Updated:   base,
	}))
	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      projID,
		Name:           "reaper-bound-aba-trig",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionDispatchAgent,
		ActionPayload:  `{"template":"developer","task":"work"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeSkip,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))

	evID := uuid.NewString()
	fire := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  trID,
		EventID:    evID,
		Subject:    "pr:77",
		ActionType: store.TriggerActionDispatchAgent,
		LeaseUntil: base.Add(time.Minute),
		StartedAt:  base,
		CreatedAt:  base,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	subjClaim, existing, err := cs.ClaimTriggerSubject(ctx, trID, 0, "pr:77", evID, fire.ID, base, base.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Nil(t, existing)
	require.NotNil(t, subjClaim)

	bound, err := cs.BindTriggerSubjectClaim(ctx, subjClaim.ID, fire.ID, agentID, base.Add(time.Second))
	require.NoError(t, err)
	require.True(t, bound)

	reapNow := base.Add(2 * time.Minute)
	freshLease := reapNow.Add(10 * time.Minute)

	ts.beforeReapUpdateHook = func(hctx context.Context, fireID uuid.UUID) {
		returned, rErr := cs.ReturnFiringTriggerFireToWaiting(hctx, fireID.String(), 0, "re-leased")
		require.NoError(t, rErr)
		require.True(t, returned)
		reclaimed, cErr := cs.ClaimWaitingTriggerFire(hctx, fireID.String(), 1, freshLease)
		require.NoError(t, cErr)
		require.True(t, reclaimed)
	}
	defer func() { ts.beforeReapUpdateHook = nil }()

	reaped, err := cs.ReapExpiredTriggerFires(ctx, reapNow, 100)
	require.NoError(t, err)
	assert.Equal(t, 0, reaped, "reaper must not reconcile a bound fire that acquired a fresh unexpired lease")

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status)
	assert.Empty(t, got.TargetAgentID, "TargetAgentID must remain unset when reconcile CAS is skipped")
	assert.True(t, got.LeaseUntil.After(reapNow), "expected unexpired lease_until > %v, got %v", reapNow, got.LeaseUntil)

	activeClaim, err := cs.GetActiveTriggerSubjectClaim(ctx, trID, 0, "pr:77")
	require.NoError(t, err)
	assert.Equal(t, agentID, activeClaim.AgentID)
}

// TestReapExpiredTriggerFires_ReconcileFlushesCounterOnceAndIsIdempotent pins
// R1(b) and the reconcile idempotency/inertness invariants:
//   - Reconciling a bound expired fire increments fire_count once via
//     FlushTriggerEventCounters (marking counter_flushed=true), with error_count=0.
//   - A second reaper pass is a no-op (CAS fails closed on status=fired) and
//     does not mutate counters or create any second agent.
//   - A sibling action on the same (trigger_id, event_id) finishing later and
//     flushing counters keeps fire_count == 1 (never double-counted).
func TestReapExpiredTriggerFires_ReconcileFlushesCounterOnceAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)

	projID := uuid.NewString()
	trID := uuid.NewString()
	agentID := uuid.NewString()
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "reaper-reconcile-counter-proj",
		Slug: "reaper-reconcile-counter-" + projID[:8],
	}))
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "reconcile-agent-1",
		Name:      "reconcile-agent-1",
		ProjectID: projID,
		Phase:     string(state.PhaseRunning),
		Created:   base,
		Updated:   base,
	}))
	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:         trID,
		ProjectID:  projID,
		Name:       "reconcile-multi-action-trig",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   uuid.NewString(),
		MatchTypes: []string{"webhook.received"},
		Actions: []store.TriggerAction{
			{Type: store.TriggerActionDispatchAgent, Payload: `{"template":"developer","task":"work"}`},
			{Type: store.TriggerActionMessage, Payload: `{"agentId":"` + agentID + `","message":"ping"}`},
		},
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeSkip,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))

	evID := uuid.NewString()
	// Action 0: dispatch_agent with expired lease and bound subject claim.
	fire0 := &store.TriggerFire{
		ID:          uuid.NewString(),
		ProjectID:   projID,
		TriggerID:   trID,
		EventID:     evID,
		ActionIndex: 0,
		Subject:     "pr:101",
		ActionType:  store.TriggerActionDispatchAgent,
		LeaseUntil:  base.Add(10 * time.Minute),
		StartedAt:   base,
		CreatedAt:   base,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire0)
	require.NoError(t, err)
	require.True(t, claimed)

	subjClaim, existing, err := cs.ClaimTriggerSubject(ctx, trID, 0, "pr:101", evID, fire0.ID, base, base.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Nil(t, existing)
	require.NotNil(t, subjClaim)
	bound, err := cs.BindTriggerSubjectClaim(ctx, subjClaim.ID, fire0.ID, agentID, base.Add(time.Second))
	require.NoError(t, err)
	require.True(t, bound)

	// Action 1: sibling action for the same event, still within its lease.
	fire1 := &store.TriggerFire{
		ID:          uuid.NewString(),
		ProjectID:   projID,
		TriggerID:   trID,
		EventID:     evID,
		ActionIndex: 1,
		Subject:     "pr:101",
		ActionType:  store.TriggerActionMessage,
		LeaseUntil:  base.Add(30 * time.Minute),
		StartedAt:   base,
		CreatedAt:   base,
	}
	claimed, _, err = cs.ClaimTriggerFire(ctx, fire1)
	require.NoError(t, err)
	require.True(t, claimed)

	// First reaper pass reconciles fire0 -> fired and flushes counter once.
	logCap := captureReapLogs(t)
	reapNow := base.Add(15 * time.Minute)
	reaped, err := cs.ReapExpiredTriggerFires(ctx, reapNow, 100)
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	logs := logCap.snapshot()
	require.Len(t, logs, 1)
	assert.Equal(t, reapLogEntry{firesReaped: 1, reconciled: 1, failed: 0}, logs[0],
		"reconcile must increment reconciled, not failed")

	got0, err := cs.GetTriggerFire(ctx, fire0.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, got0.Status)
	assert.Equal(t, agentID, got0.TargetAgentID)
	assert.Empty(t, got0.Error)

	trAfterReap, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 1, trAfterReap.FireCount, "reconcile must increment fire_count once")
	assert.Equal(t, 0, trAfterReap.ErrorCount, "reconcile to fired must not increment error_count")

	// Second reaper pass must be a no-op (CAS fails closed on status=fired,
	// counters unchanged, and no second agent exists).
	reaped2, err := cs.ReapExpiredTriggerFires(ctx, reapNow.Add(time.Minute), 100)
	require.NoError(t, err)
	assert.Equal(t, 0, reaped2, "second reaper pass must be a no-op on already-reconciled fire")
	assert.Len(t, logCap.snapshot(), 1, "no-op second reaper pass must not emit another fires_reaped log")

	trAfterSecondReap, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 1, trAfterSecondReap.FireCount)
	assert.Equal(t, 0, trAfterSecondReap.ErrorCount)

	agents, err := cs.ListAgents(ctx, store.AgentFilter{ProjectID: projID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, agents.Items, 1, "reconcile must be inert and never create a second agent")

	// Sibling action 1 finishes afterwards and flushes counters: fire_count must
	// stay 1 because reconcile marked fire0 counter_flushed=true.
	finAt := reapNow.Add(2 * time.Minute)
	finished, err := cs.FinishTriggerFire(ctx, fire1.ID, store.TriggerFireStatusFired, "", agentID, "", finAt)
	require.NoError(t, err)
	require.True(t, finished)
	require.NoError(t, cs.FlushTriggerEventCounters(ctx, trID, evID, finAt, store.TriggerFireStatusFired, ""))

	trAfterSibling, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 1, trAfterSibling.FireCount, "sibling flush after bound reconcile must not double-count fire_count")
	assert.Equal(t, 0, trAfterSibling.ErrorCount)
}

// TestTriggerSubjectClaim_AtMostOneBoundClaimPerFire pins the store invariant
// that a single fire has at most one bound subject claim, making the reaper's
// bound-claim lookup deterministic and immune to cross-fire attribution.
func TestTriggerSubjectClaim_AtMostOneBoundClaimPerFire(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)

	projID := uuid.NewString()
	trID := uuid.NewString()
	agent1ID := uuid.NewString()
	agent2ID := uuid.NewString()
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "claim-inv-proj",
		Slug: "claim-inv-" + projID[:8],
	}))
	for i, aid := range []string{agent1ID, agent2ID} {
		slug := "claim-inv-agent-1"
		if i == 1 {
			slug = "claim-inv-agent-2"
		}
		require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
			ID:        aid,
			Slug:      slug,
			Name:      slug,
			ProjectID: projID,
			Phase:     string(state.PhaseRunning),
			Created:   base,
			Updated:   base,
		}))
	}
	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      projID,
		Name:           "claim-inv-trig",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionDispatchAgent,
		ActionPayload:  `{"template":"developer","task":"work"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeSkip,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))

	ev1ID := uuid.NewString()
	fire1 := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  trID,
		EventID:    ev1ID,
		Subject:    "pr:202",
		ActionType: store.TriggerActionDispatchAgent,
		LeaseUntil: base.Add(10 * time.Minute),
		StartedAt:  base,
		CreatedAt:  base,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire1)
	require.NoError(t, err)
	require.True(t, claimed)

	c1, ex1, err := cs.ClaimTriggerSubject(ctx, trID, 0, "pr:202", ev1ID, fire1.ID, base, base.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Nil(t, ex1)
	require.NotNil(t, c1)
	bound, err := cs.BindTriggerSubjectClaim(ctx, c1.ID, fire1.ID, agent1ID, base.Add(time.Second))
	require.NoError(t, err)
	require.True(t, bound)

	// A second claim attempt for the same (trigger, action, subject) by the same
	// fire cannot create a second claim row: it returns the single existing bound row.
	cDup, exDup, err := cs.ClaimTriggerSubject(ctx, trID, 0, "pr:202", ev1ID, fire1.ID, base.Add(2*time.Second), base.Add(-5*time.Minute))
	require.NoError(t, err)
	assert.Nil(t, cDup)
	require.NotNil(t, exDup)
	assert.Equal(t, c1.ID, exDup.ID)
	assert.Equal(t, agent1ID, exDup.AgentID)

	// Releasing agent1's claim and reclaiming for fire2 overwrites fire_id and
	// agent_id in place, so fire1 is never attributed to agent2 and fire2 has
	// exactly one bound claim (agent2).
	released, err := cs.ReleaseTriggerSubjectClaimsForAgent(ctx, agent1ID, base.Add(3*time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, released)

	ev2ID := uuid.NewString()
	fire2 := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  trID,
		EventID:    ev2ID,
		Subject:    "pr:202",
		ActionType: store.TriggerActionDispatchAgent,
		LeaseUntil: base.Add(10 * time.Minute),
		StartedAt:  base.Add(4 * time.Second),
		CreatedAt:  base.Add(4 * time.Second),
	}
	claimed, _, err = cs.ClaimTriggerFire(ctx, fire2)
	require.NoError(t, err)
	require.True(t, claimed)

	c2, ex2, err := cs.ClaimTriggerSubject(ctx, trID, 0, "pr:202", ev2ID, fire2.ID, base.Add(4*time.Second), base.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Nil(t, ex2)
	require.NotNil(t, c2)
	bound, err = cs.BindTriggerSubjectClaim(ctx, c2.ID, fire2.ID, agent2ID, base.Add(5*time.Second))
	require.NoError(t, err)
	require.True(t, bound)

	// Reaper reconciles fire2 deterministically to agent2, and does NOT attribute
	// agent2 to fire1 (whose claim row was reclaimed by fire2).
	reaped, err := cs.ReapExpiredTriggerFires(ctx, base.Add(15*time.Minute), 100)
	require.NoError(t, err)
	assert.Equal(t, 2, reaped)

	got2, err := cs.GetTriggerFire(ctx, fire2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, got2.Status)
	assert.Equal(t, agent2ID, got2.TargetAgentID)

	got1, err := cs.GetTriggerFire(ctx, fire1.ID)
	require.NoError(t, err)
	assert.NotEqual(t, agent2ID, got1.TargetAgentID, "reclaimed subject row must never attribute fire2's agent to fire1")
}
