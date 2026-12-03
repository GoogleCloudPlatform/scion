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

package hub

import (
	"context"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/integrationupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

func TestNewPendingUpdateTracker(t *testing.T) {
	tracker := newPendingUpdateTracker()
	if tracker == nil {
		t.Fatal("expected non-nil tracker")
	}
	if len(tracker.pending) != 0 {
		t.Errorf("expected empty pending map, got %d", len(tracker.pending))
	}
}

func TestStartUpdateTracking_StoresEntry(t *testing.T) {
	srv := &Server{
		updateTracker: newPendingUpdateTracker(),
	}

	srv.startUpdateTracking("discord", "test-update-id", "1.0.0")

	srv.updateTracker.mu.Lock()
	defer srv.updateTracker.mu.Unlock()

	entry, ok := srv.updateTracker.pending["discord"]
	if !ok {
		t.Fatal("expected pending entry for discord")
	}
	if entry.updateID != "test-update-id" {
		t.Errorf("expected update ID test-update-id, got %q", entry.updateID)
	}
	if entry.preUpdateVersion != "1.0.0" {
		t.Errorf("expected preUpdateVersion 1.0.0, got %q", entry.preUpdateVersion)
	}
	entry.cancel()
	entry.timer.Stop()
}

func TestStartUpdateTracking_ReplacesExisting(t *testing.T) {
	srv := &Server{
		updateTracker: newPendingUpdateTracker(),
	}

	srv.startUpdateTracking("discord", "first-id", "1.0.0")
	srv.startUpdateTracking("discord", "second-id", "1.1.0")

	srv.updateTracker.mu.Lock()
	defer srv.updateTracker.mu.Unlock()

	entry, ok := srv.updateTracker.pending["discord"]
	if !ok {
		t.Fatal("expected pending entry for discord")
	}
	if entry.updateID != "second-id" {
		t.Errorf("expected second-id, got %q", entry.updateID)
	}
	entry.cancel()
	entry.timer.Stop()
}

func TestStartUpdateTracking_NilTracker(t *testing.T) {
	srv := &Server{}
	// Should not panic.
	srv.startUpdateTracking("discord", "test-id", "1.0.0")
}

func TestTriggerImmediatePoll_NoPending(t *testing.T) {
	srv := &Server{
		updateTracker: newPendingUpdateTracker(),
	}
	// Should not panic when no pending update exists.
	srv.triggerImmediatePoll("discord")
}

func TestTriggerImmediatePoll_NilTracker(t *testing.T) {
	srv := &Server{}
	// Should not panic with nil tracker.
	srv.triggerImmediatePoll("discord")
}

func TestHandleUpdateTimeout_UpdateIDMismatch(t *testing.T) {
	tracker := newPendingUpdateTracker()
	srv := &Server{updateTracker: tracker}

	srv.startUpdateTracking("discord", "current-id", "1.0.0")

	// Simulate a stale timeout for a different updateID.
	// Should not delete the current entry.
	srv.handleUpdateTimeout("discord", "stale-id")

	tracker.mu.Lock()
	_, ok := tracker.pending["discord"]
	tracker.mu.Unlock()

	if !ok {
		t.Error("expected current entry to survive stale timeout")
	}

	// Clean up.
	tracker.mu.Lock()
	e := tracker.pending["discord"]
	e.cancel()
	e.timer.Stop()
	tracker.mu.Unlock()
}

func TestRegisterReconnectCallbacks_SkipsNonHA(t *testing.T) {
	mgr := newMockIntegrationManager()
	mgr.plugins["telegram"] = map[string]string{}

	srv := &Server{
		updateTracker: newPendingUpdateTracker(),
	}

	// Should not panic even though telegram is not HA.
	srv.registerReconnectCallbacks(mgr)
}

func TestCheckUpdateCompletion_AlreadyTerminalCleansUpTracker(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	cs, ok := st.(*entadapter.CompositeStore)
	if !ok {
		t.Fatalf("expected *entadapter.CompositeStore, got %T", st)
	}
	srv.entClient = ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, cs.DB())))

	mgr := newMockIntegrationManager()
	srv.mu.Lock()
	srv.pluginManager = mgr
	srv.mu.Unlock()

	row, err := srv.entClient.IntegrationUpdate.Create().
		SetIntegration("telegram").
		SetState(integrationupdate.StateCompleted).
		SetNewVersion("v0.8.2").
		Save(ctx)
	if err != nil {
		t.Fatalf("failed to create IntegrationUpdate row: %v", err)
	}

	srv.startUpdateTracking("telegram", row.ID.String(), "v0.8.1")
	t.Cleanup(func() {
		srv.updateTracker.StopAll()
	})

	srv.checkUpdateCompletion("telegram", row.ID.String(), "v0.8.1")

	srv.updateTracker.mu.Lock()
	_, stillPending := srv.updateTracker.pending["telegram"]
	srv.updateTracker.mu.Unlock()
	if stillPending {
		t.Fatal("expected pending tracker entry to be cleaned up when row is already terminal (affected == 0)")
	}
}

func TestServerShutdown_StopsPendingUpdateTracker(t *testing.T) {
	ctx := context.Background()
	srv, _ := testServer(t)
	srv.startUpdateTracking("discord", "00000000-0000-0000-0000-000000000042", "v0.8.1")
	t.Cleanup(func() {
		srv.updateTracker.StopAll()
	})

	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Server.Shutdown returned error: %v", err)
	}

	srv.updateTracker.mu.Lock()
	remaining := len(srv.updateTracker.pending)
	srv.updateTracker.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected pendingUpdateTracker to be empty after Shutdown, got %d entries", remaining)
	}

	// Starting or rearming after shutdown must not add new entries.
	srv.startUpdateTracking("telegram", "00000000-0000-0000-0000-000000000043", "v0.8.1")
	srv.rearmUpdateTracking("slack", "00000000-0000-0000-0000-000000000044", "v0.8.1", defaultUpdateTimeout)

	srv.updateTracker.mu.Lock()
	afterRestartAttempt := len(srv.updateTracker.pending)
	srv.updateTracker.mu.Unlock()
	if afterRestartAttempt != 0 {
		t.Fatalf("expected no new entries after Shutdown, got %d", afterRestartAttempt)
	}
}
