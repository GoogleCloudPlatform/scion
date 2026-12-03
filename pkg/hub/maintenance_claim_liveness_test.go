//go:build !no_sqlite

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
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/maintenance"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// backdateHubInstanceLastSeen moves a hub_instances row's last_seen into the
// past via the underlying raw SQLite DB so tests can exercise staleness without
// sleeping 45 s.
func backdateHubInstanceLastSeen(t *testing.T, s store.Store, instanceID string, lastSeen time.Time) {
	t.Helper()
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	if !ok {
		t.Fatalf("store %T does not expose DB()", s)
	}
	res, err := dbProvider.DB().ExecContext(
		context.Background(),
		"UPDATE hub_instances SET last_seen = ? WHERE instance_id = ?",
		lastSeen.UTC(),
		instanceID,
	)
	if err != nil {
		t.Fatalf("backdate hub_instances(%s): %v", instanceID, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("expected 1 hub_instances row updated for %s, got %d", instanceID, n)
	}
}

// TestMaintenanceClaimLiveness_RollingRestartDoesNotResetLiveHub exercises the
// full two-hub lifecycle from ptone/scion#10827:
//  1. Hub 1 claims a migration whose executor blocks on a channel.
//  2. Hub 2 is constructed on the same store (running the startup sweep) ->
//     migration stays "running" owned by hub 1, and hub 2's run request gets 409.
//  3. Hub 1's registry row is backdated past hubInstanceStaleAfter and hub 2's
//     reaper runs -> migration resets to "pending" with owner cleared.
//  4. Hub 1's blocked executor is released -> its terminal FinishMaintenanceOperation
//     is rejected with ErrVersionConflict and does not overwrite the reclaimed row.
func TestMaintenanceClaimLiveness_RollingRestartDoesNotResetLiveHub(t *testing.T) {
	ctx := context.Background()
	const migKey = "applied-config-env-cleanup"

	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	finishAttempted := make(chan struct{})
	var startOnce, releaseOnce, finishOnce sync.Once
	releaseExec := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseExec)

	hub1, err := New(DefaultServerConfig(), s)
	if err != nil {
		t.Fatalf("New(hub1): %v", err)
	}
	t.Cleanup(func() { _ = hub1.Shutdown(context.Background()) })

	// Wrap hub 1's store so applied-config-env-cleanup blocks in ListAgents
	// while holding the running claim, and signal when its fenced finish runs.
	var finishErrMu sync.Mutex
	var finishErr error
	_, hub1Fault := installStoreFault(t, hub1, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListAgents: func(callCtx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
				startOnce.Do(func() { close(started) })
				<-release
				return inner.ListAgents(callCtx, filter, opts)
			},
			OnFinishMaintenanceOperation: func(callCtx context.Context, op *store.MaintenanceOperation, ownerInstanceID string) error {
				err := inner.FinishMaintenanceOperation(callCtx, op, ownerInstanceID)
				finishErrMu.Lock()
				finishErr = err
				finishErrMu.Unlock()
				finishOnce.Do(func() { close(finishAttempted) })
				return err
			},
		}
	})

	// Record hub 1 as live in hub_instances.
	if err := s.UpsertHubInstance(ctx, store.HubInstance{
		ID:      hub1.InstanceID(),
		Label:   "hub-1",
		Version: "test",
		Status:  "healthy",
	}); err != nil {
		t.Fatalf("UpsertHubInstance(hub1): %v", err)
	}

	hub1Fault.Arm()

	admin := NewAuthenticatedUser("admin-1", "admin@example.com", "Admin", "admin", "web")
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/"+migKey+"/run", bytes.NewReader([]byte(`{}`)))
	req1 = req1.WithContext(contextWithIdentity(ctx, admin))
	rec1 := httptest.NewRecorder()
	hub1.executeMigration(rec1, req1, migKey, admin)
	if rec1.Code != http.StatusOK {
		t.Fatalf("hub1 executeMigration: expected 200, got %d: %s", rec1.Code, rec1.Body.String())
	}

	// Wait until hub 1's migration executor is actively running.
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for hub1 migration executor to start")
	}

	// Rolling restart: construct hub 2 on the same store (runs startup sweep).
	hub2, err := New(DefaultServerConfig(), s)
	if err != nil {
		t.Fatalf("New(hub2): %v", err)
	}
	t.Cleanup(func() { _ = hub2.Shutdown(context.Background()) })

	// Hub 1's claim must still be running and owned by hub 1.
	op, err := s.GetMaintenanceOperation(ctx, migKey)
	if err != nil {
		t.Fatalf("GetMaintenanceOperation: %v", err)
	}
	if op.Status != store.MaintenanceStatusRunning {
		t.Fatalf("expected migration to remain %q while hub1 is live, got %q (result=%s)",
			store.MaintenanceStatusRunning, op.Status, op.Result)
	}
	if op.ClaimedByInstance != hub1.InstanceID() {
		t.Fatalf("expected claimed_by_instance=%q, got %q", hub1.InstanceID(), op.ClaimedByInstance)
	}

	// Hub 2's attempt to run the same migration must be rejected with 409 Conflict.
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/"+migKey+"/run", bytes.NewReader([]byte(`{}`)))
	req2 = req2.WithContext(contextWithIdentity(ctx, admin))
	rec2 := httptest.NewRecorder()
	hub2.executeMigration(rec2, req2, migKey, admin)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("hub2 executeMigration while hub1 is live: expected 409, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// Mark hub 1's registry row stale (last_seen > hubInstanceStaleAfter) and run hub 2's reaper.
	_, storeNow, err := s.ListHubInstances(ctx, time.Hour)
	if err != nil {
		t.Fatalf("ListHubInstances: %v", err)
	}
	backdateHubInstanceLastSeen(t, s, hub1.InstanceID(), storeNow.Add(-hubInstanceStaleAfter-5*time.Second))

	hub2.maintenanceClaimReaperHandler()(ctx)

	op, err = s.GetMaintenanceOperation(ctx, migKey)
	if err != nil {
		t.Fatalf("GetMaintenanceOperation after reap: %v", err)
	}
	if op.Status != store.MaintenanceStatusPending {
		t.Fatalf("expected migration to be reset to %q after hub1 went stale, got %q",
			store.MaintenanceStatusPending, op.Status)
	}
	if op.ClaimedByInstance != "" {
		t.Fatalf("expected claimed_by_instance cleared after reap, got %q", op.ClaimedByInstance)
	}

	// Release hub 1's executor: its fenced finish must be rejected and not overwrite the row.
	releaseExec()
	select {
	case <-finishAttempted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for hub1 fenced finish attempt")
	}

	finishErrMu.Lock()
	gotFinishErr := finishErr
	finishErrMu.Unlock()
	if gotFinishErr != store.ErrVersionConflict {
		t.Fatalf("expected hub1 finish after reclaim to return ErrVersionConflict, got %v", gotFinishErr)
	}

	opAfter, err := s.GetMaintenanceOperation(ctx, migKey)
	if err != nil {
		t.Fatalf("GetMaintenanceOperation after late finish: %v", err)
	}
	if opAfter.Status != store.MaintenanceStatusPending {
		t.Fatalf("late finish from reclaimed hub1 must not overwrite status; got %q", opAfter.Status)
	}
}

// TestMaintenanceClaimLiveness_WorkstationCleanStopAndCrash verifies single-hub
// recovery semantics:
//   - Clean stop (stopped_at set): next New() aborts immediately at startup.
//   - Crash (recent last_seen, no stopped_at): next New() skips, and the reaper
//     aborts once the crashed hub's row ages past hubInstanceStaleAfter.
func TestMaintenanceClaimLiveness_WorkstationCleanStopAndCrash(t *testing.T) {
	ctx := context.Background()
	const migKey = "applied-config-env-cleanup"

	t.Run("clean stop aborts at startup", func(t *testing.T) {
		s, err := newTestStore(t, ":memory:")
		if err != nil {
			t.Fatalf("newTestStore: %v", err)
		}
		hub1, err := New(DefaultServerConfig(), s)
		if err != nil {
			t.Fatalf("New(hub1): %v", err)
		}
		t.Cleanup(func() { _ = hub1.Shutdown(context.Background()) })

		if err := s.UpsertHubInstance(ctx, store.HubInstance{
			ID: hub1.InstanceID(), Label: "ws-1", Version: "test", Status: "healthy",
		}); err != nil {
			t.Fatalf("UpsertHubInstance: %v", err)
		}
		if err := s.ClaimMaintenanceOperationRunning(ctx, migKey, "admin", hub1.InstanceID(), time.Now().UTC(), false); err != nil {
			t.Fatalf("ClaimMaintenanceOperationRunning: %v", err)
		}
		// Clean stop sets stopped_at.
		if err := s.MarkHubInstanceStopped(ctx, hub1.InstanceID()); err != nil {
			t.Fatalf("MarkHubInstanceStopped: %v", err)
		}

		hub2, err := New(DefaultServerConfig(), s)
		if err != nil {
			t.Fatalf("New(hub2): %v", err)
		}
		t.Cleanup(func() { _ = hub2.Shutdown(context.Background()) })

		op, err := s.GetMaintenanceOperation(ctx, migKey)
		if err != nil {
			t.Fatalf("GetMaintenanceOperation: %v", err)
		}
		if op.Status != store.MaintenanceStatusPending {
			t.Fatalf("expected clean-stop claim to be aborted at startup, got %q", op.Status)
		}
		if op.ClaimedByInstance != "" {
			t.Fatalf("expected claimed_by_instance cleared, got %q", op.ClaimedByInstance)
		}
	})

	t.Run("crash skips at startup then reaper aborts once stale", func(t *testing.T) {
		s, err := newTestStore(t, ":memory:")
		if err != nil {
			t.Fatalf("newTestStore: %v", err)
		}
		hub1, err := New(DefaultServerConfig(), s)
		if err != nil {
			t.Fatalf("New(hub1): %v", err)
		}
		t.Cleanup(func() { _ = hub1.Shutdown(context.Background()) })

		if err := s.UpsertHubInstance(ctx, store.HubInstance{
			ID: hub1.InstanceID(), Label: "ws-1", Version: "test", Status: "healthy",
		}); err != nil {
			t.Fatalf("UpsertHubInstance: %v", err)
		}
		if err := s.ClaimMaintenanceOperationRunning(ctx, migKey, "admin", hub1.InstanceID(), time.Now().UTC(), false); err != nil {
			t.Fatalf("ClaimMaintenanceOperationRunning: %v", err)
		}

		// Crash: stopped_at is nil and last_seen is recent -> startup skips.
		hub2, err := New(DefaultServerConfig(), s)
		if err != nil {
			t.Fatalf("New(hub2): %v", err)
		}
		t.Cleanup(func() { _ = hub2.Shutdown(context.Background()) })

		op, err := s.GetMaintenanceOperation(ctx, migKey)
		if err != nil {
			t.Fatalf("GetMaintenanceOperation after startup: %v", err)
		}
		if op.Status != store.MaintenanceStatusRunning {
			t.Fatalf("expected recent crashed claim to be skipped at startup, got %q", op.Status)
		}

		// Age hub1 past hubInstanceStaleAfter -> reaper aborts it.
		_, storeNow, err := s.ListHubInstances(ctx, time.Hour)
		if err != nil {
			t.Fatalf("ListHubInstances: %v", err)
		}
		backdateHubInstanceLastSeen(t, s, hub1.InstanceID(), storeNow.Add(-hubInstanceStaleAfter-5*time.Second))

		hub2.maintenanceClaimReaperHandler()(ctx)

		op, err = s.GetMaintenanceOperation(ctx, migKey)
		if err != nil {
			t.Fatalf("GetMaintenanceOperation after reap: %v", err)
		}
		if op.Status != store.MaintenanceStatusPending {
			t.Fatalf("expected stale crashed claim to be aborted by reaper, got %q", op.Status)
		}
		if op.ClaimedByInstance != "" {
			t.Fatalf("expected claimed_by_instance cleared, got %q", op.ClaimedByInstance)
		}
	})
}

func TestMaintenanceClaimReaper_RegisteredAsSingleton(t *testing.T) {
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}
	srv, err := New(DefaultServerConfig(), s)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	sched := NewScheduler(s, nil)
	srv.scheduler = sched
	srv.registerSchedulerHandlers()

	var found *RecurringHandler
	for i := range sched.recurring {
		if sched.recurring[i].Name == "maintenance-claim-reaper" {
			found = &sched.recurring[i]
			break
		}
	}
	if found == nil {
		t.Fatal("maintenance-claim-reaper not registered on scheduler")
	}
	if !found.Singleton {
		t.Fatal("maintenance-claim-reaper must be registered via RegisterRecurringSingleton")
	}
	if found.Interval != 1 {
		t.Fatalf("expected maintenance-claim-reaper interval 1 minute, got %d", found.Interval)
	}
}

func TestMaintenanceClaimLiveness_SelfClaimSurvivesMissingOrStaleRow(t *testing.T) {
	ctx := context.Background()
	const migKey = "applied-config-env-cleanup"

	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}
	srv, err := New(DefaultServerConfig(), s)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	if err := s.ClaimMaintenanceOperationRunning(ctx, migKey, "admin", srv.InstanceID(), time.Now().UTC(), false); err != nil {
		t.Fatalf("ClaimMaintenanceOperationRunning: %v", err)
	}

	// No hub_instances row yet for srv (e.g. scheduler tick 0): self claim must survive.
	srv.maintenanceClaimReaperHandler()(ctx)
	op, err := s.GetMaintenanceOperation(ctx, migKey)
	if err != nil {
		t.Fatalf("GetMaintenanceOperation: %v", err)
	}
	if op.Status != store.MaintenanceStatusRunning || op.ClaimedByInstance != srv.InstanceID() {
		t.Fatalf("expected self claim to survive missing registry row, got status=%q owner=%q", op.Status, op.ClaimedByInstance)
	}

	// Stale hub_instances row for srv (e.g. delayed heartbeat during SQLite snapshot): self claim must survive.
	if err := s.UpsertHubInstance(ctx, store.HubInstance{
		ID: srv.InstanceID(), Label: "self", Version: "test", Status: "healthy",
	}); err != nil {
		t.Fatalf("UpsertHubInstance: %v", err)
	}
	_, storeNow, err := s.ListHubInstances(ctx, time.Hour)
	if err != nil {
		t.Fatalf("ListHubInstances: %v", err)
	}
	backdateHubInstanceLastSeen(t, s, srv.InstanceID(), storeNow.Add(-hubInstanceStaleAfter-10*time.Second))

	srv.maintenanceClaimReaperHandler()(ctx)
	op, err = s.GetMaintenanceOperation(ctx, migKey)
	if err != nil {
		t.Fatalf("GetMaintenanceOperation after stale self sweep: %v", err)
	}
	if op.Status != store.MaintenanceStatusRunning || op.ClaimedByInstance != srv.InstanceID() {
		t.Fatalf("expected self claim to survive stale registry row, got status=%q owner=%q", op.Status, op.ClaimedByInstance)
	}
}

func TestMaintenanceClaimLiveness_CheckpointAfterReapDoesNotResurrect(t *testing.T) {
	ctx := context.Background()

	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}
	hub1, err := New(DefaultServerConfig(), s)
	if err != nil {
		t.Fatalf("New(hub1): %v", err)
	}
	t.Cleanup(func() { _ = hub1.Shutdown(context.Background()) })

	hub2, err := New(DefaultServerConfig(), s)
	if err != nil {
		t.Fatalf("New(hub2): %v", err)
	}
	t.Cleanup(func() { _ = hub2.Shutdown(context.Background()) })

	if err := s.UpsertHubInstance(ctx, store.HubInstance{
		ID: hub1.InstanceID(), Label: "hub-1", Version: "test", Status: "healthy",
	}); err != nil {
		t.Fatalf("UpsertHubInstance(hub1): %v", err)
	}
	if err := s.UpsertHubInstance(ctx, store.HubInstance{
		ID: hub2.InstanceID(), Label: "hub-2", Version: "test", Status: "healthy",
	}); err != nil {
		t.Fatalf("UpsertHubInstance(hub2): %v", err)
	}

	run := &store.MaintenanceOperationRun{
		OperationKey:      "rebuild-server",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin@example.com",
		ClaimedByInstance: hub1.InstanceID(),
	}
	if err := s.CreateMaintenanceRun(ctx, run); err != nil {
		t.Fatalf("CreateMaintenanceRun: %v", err)
	}

	cp := hub1.makeMaintenanceCheckpoint(run, &runLogBuffer{}, nil)
	if err := cp(map[string]any{"step": "preflight"}); err != nil {
		t.Fatalf("initial checkpoint while live: %v", err)
	}

	// Mark hub 1 stale and let hub 2 reap the run.
	_, storeNow, err := s.ListHubInstances(ctx, time.Hour)
	if err != nil {
		t.Fatalf("ListHubInstances: %v", err)
	}
	backdateHubInstanceLastSeen(t, s, hub1.InstanceID(), storeNow.Add(-hubInstanceStaleAfter-10*time.Second))
	hub2.maintenanceClaimReaperHandler()(ctx)

	// Late checkpoint from hub 1 must fail with ErrVersionConflict and never resurrect the run.
	err = cp(map[string]any{"step": "late-write"})
	if !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("expected checkpoint after reap to return ErrVersionConflict, got %v", err)
	}

	got, err := s.GetMaintenanceRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetMaintenanceRun: %v", err)
	}
	if got.Status != store.MaintenanceStatusFailed {
		t.Fatalf("expected reaped run to remain %q after late checkpoint, got %q", store.MaintenanceStatusFailed, got.Status)
	}
	if got.ClaimedByInstance != "" {
		t.Fatalf("expected claimed_by_instance to remain empty, got %q", got.ClaimedByInstance)
	}
}

func TestMaintenanceClaimLiveness_MarkRunRestartingAfterReapDoesNotResurrect(t *testing.T) {
	ctx := context.Background()

	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}
	hub1, err := New(DefaultServerConfig(), s)
	if err != nil {
		t.Fatalf("New(hub1): %v", err)
	}
	t.Cleanup(func() { _ = hub1.Shutdown(context.Background()) })

	hub2, err := New(DefaultServerConfig(), s)
	if err != nil {
		t.Fatalf("New(hub2): %v", err)
	}
	t.Cleanup(func() { _ = hub2.Shutdown(context.Background()) })

	if err := s.UpsertHubInstance(ctx, store.HubInstance{
		ID: hub1.InstanceID(), Label: "hub-1", Version: "test", Status: "healthy",
	}); err != nil {
		t.Fatalf("UpsertHubInstance(hub1): %v", err)
	}
	if err := s.UpsertHubInstance(ctx, store.HubInstance{
		ID: hub2.InstanceID(), Label: "hub-2", Version: "test", Status: "healthy",
	}); err != nil {
		t.Fatalf("UpsertHubInstance(hub2): %v", err)
	}

	run := &store.MaintenanceOperationRun{
		OperationKey:      "update-binary",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin@example.com",
		ClaimedByInstance: hub1.InstanceID(),
	}
	if err := s.CreateMaintenanceRun(ctx, run); err != nil {
		t.Fatalf("CreateMaintenanceRun: %v", err)
	}

	// Mark hub 1 stale and let hub 2 reap the run before the before-restart hook fires.
	_, storeNow, err := s.ListHubInstances(ctx, time.Hour)
	if err != nil {
		t.Fatalf("ListHubInstances: %v", err)
	}
	backdateHubInstanceLastSeen(t, s, hub1.InstanceID(), storeNow.Add(-hubInstanceStaleAfter-10*time.Second))
	hub2.maintenanceClaimReaperHandler()(ctx)

	// Late markRunRestarting from hub 1 must fail with ErrVersionConflict,
	// clear system.pending_update, and leave the run failed.
	err = hub1.markRunRestarting(ctx, run, &runLogBuffer{}, maintenance.PendingRestart{
		From: "nightly-20261202", To: "nightly-20261203", Strategy: "symlink",
	})
	if !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("expected markRunRestarting after reap to return ErrVersionConflict, got %v", err)
	}
	if _, serr := s.GetHubSetting(ctx, HubSettingSectionPendingUpdate); !errors.Is(serr, store.ErrNotFound) {
		t.Fatalf("expected system.pending_update to be cleared on fenced restarting failure, got err=%v", serr)
	}

	got, err := s.GetMaintenanceRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetMaintenanceRun: %v", err)
	}
	if got.Status != store.MaintenanceStatusFailed {
		t.Fatalf("expected reaped run to remain %q, got %q", store.MaintenanceStatusFailed, got.Status)
	}
	if got.ClaimedByInstance != "" {
		t.Fatalf("expected claimed_by_instance to remain empty, got %q", got.ClaimedByInstance)
	}
}

func TestMaintenanceClaimLiveness_LegacyEmptyOwnerMultiHub(t *testing.T) {
	ctx := context.Background()
	const migKey = "applied-config-env-cleanup"

	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}
	hub1, err := New(DefaultServerConfig(), s)
	if err != nil {
		t.Fatalf("New(hub1): %v", err)
	}
	t.Cleanup(func() { _ = hub1.Shutdown(context.Background()) })

	hub2, err := New(DefaultServerConfig(), s)
	if err != nil {
		t.Fatalf("New(hub2): %v", err)
	}
	t.Cleanup(func() { _ = hub2.Shutdown(context.Background()) })

	newStats, err := json.Marshal(api.HubInstanceStats{Features: hubInstanceFeatures()})
	if err != nil {
		t.Fatalf("marshal newStats: %v", err)
	}
	if err := s.UpsertHubInstance(ctx, store.HubInstance{
		ID: hub1.InstanceID(), Label: "hub-1", Version: "v2", Status: "healthy", Stats: newStats,
	}); err != nil {
		t.Fatalf("UpsertHubInstance(hub1): %v", err)
	}
	if err := s.UpsertHubInstance(ctx, store.HubInstance{
		ID: hub2.InstanceID(), Label: "hub-2", Version: "v2", Status: "healthy", Stats: newStats,
	}); err != nil {
		t.Fatalf("UpsertHubInstance(hub2): %v", err)
	}

	// (a) Two live new hubs both advertise maintenance_claim_owner_v1:
	// legacy ""-owner migration and run are aborted by hub 2's reaper.
	if err := s.ClaimMaintenanceOperationRunning(ctx, migKey, "admin", "", time.Now().UTC(), false); err != nil {
		t.Fatalf("ClaimMaintenanceOperationRunning: %v", err)
	}
	run := &store.MaintenanceOperationRun{
		OperationKey: "pull-images",
		Status:       store.MaintenanceStatusRunning,
		StartedBy:    "admin",
	}
	if err := s.CreateMaintenanceRun(ctx, run); err != nil {
		t.Fatalf("CreateMaintenanceRun: %v", err)
	}

	hub2.maintenanceClaimReaperHandler()(ctx)

	op, err := s.GetMaintenanceOperation(ctx, migKey)
	if err != nil {
		t.Fatalf("GetMaintenanceOperation: %v", err)
	}
	if op.Status != store.MaintenanceStatusPending {
		t.Fatalf("expected legacy empty-owner migration to be aborted when all live hubs advertise token, got %q", op.Status)
	}
	gotRun, err := s.GetMaintenanceRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetMaintenanceRun: %v", err)
	}
	if gotRun.Status != store.MaintenanceStatusFailed {
		t.Fatalf("expected legacy empty-owner run to be aborted when all live hubs advertise token, got %q", gotRun.Status)
	}

	// (b) Live old hub without the token: legacy ""-owner migration is skipped
	// until the old hub stops.
	oldStats, err := json.Marshal(api.HubInstanceStats{Features: []string{api.HubInstanceFeatureAsyncStartV1}})
	if err != nil {
		t.Fatalf("marshal oldStats: %v", err)
	}
	if err := s.UpsertHubInstance(ctx, store.HubInstance{
		ID: "hub-old", Label: "hub-old", Version: "v1", Status: "healthy", Stats: oldStats,
	}); err != nil {
		t.Fatalf("UpsertHubInstance(hub-old): %v", err)
	}
	if err := s.ClaimMaintenanceOperationRunning(ctx, migKey, "admin", "", time.Now().UTC(), false); err != nil {
		t.Fatalf("ClaimMaintenanceOperationRunning (old): %v", err)
	}

	hub2.maintenanceClaimReaperHandler()(ctx)
	op, err = s.GetMaintenanceOperation(ctx, migKey)
	if err != nil {
		t.Fatalf("GetMaintenanceOperation while old hub live: %v", err)
	}
	if op.Status != store.MaintenanceStatusRunning {
		t.Fatalf("expected legacy empty-owner migration to be skipped while old hub lacks token, got %q", op.Status)
	}

	if err := s.MarkHubInstanceStopped(ctx, "hub-old"); err != nil {
		t.Fatalf("MarkHubInstanceStopped(hub-old): %v", err)
	}
	hub2.maintenanceClaimReaperHandler()(ctx)
	op, err = s.GetMaintenanceOperation(ctx, migKey)
	if err != nil {
		t.Fatalf("GetMaintenanceOperation after old hub stopped: %v", err)
	}
	if op.Status != store.MaintenanceStatusPending {
		t.Fatalf("expected legacy empty-owner migration to be aborted after old hub stopped, got %q", op.Status)
	}
}
