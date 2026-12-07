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
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

func TestListMaintenanceOperations(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var body map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	// Should have both migrations and operations keys.
	if _, ok := body["migrations"]; !ok {
		t.Error("response missing 'migrations' key")
	}
	if _, ok := body["operations"]; !ok {
		t.Error("response missing 'operations' key")
	}
}

// TestListMaintenanceOperations_NonAdmin and TestExecuteMigration_NonAdmin were
// removed: authorization is now enforced by the routeGuard via
// hub.maintenance.execute permission (PR-A4). The handler no longer performs
// inline admin checks. Authorization is tested in TestRouteGuardOpsPermissions.

func TestExecuteMigration_NotFound(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/nonexistent/run", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceMigrations(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestExecuteMigration_AlreadyCompleted(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	// Insert a synthetic non-rerunnable completed migration row so the
	// !rerunnableMigrations[key] 409 path remains covered now that all seeded
	// built-in migrations are rerunnable.
	const key = "synthetic-non-rerunnable-migration"
	db, _ := srv.storeDB()
	if db == nil {
		t.Fatal("expected non-nil sql.DB from test store")
	}
	now := time.Now().UTC()
	if _, err := db.Exec(
		`INSERT INTO maintenance_operations (id, key, title, description, category, status, started_by, claimed_by_instance, result, metadata, created, completed_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"00000000-0000-0000-0000-000000000101",
		key,
		"Synthetic Non-Rerunnable Migration",
		"Synthetic fixture for 409 already-completed test",
		store.MaintenanceCategoryMigration,
		store.MaintenanceStatusCompleted,
		"admin@example.com",
		"",
		"",
		"{}",
		now,
		now,
	); err != nil {
		t.Fatalf("failed to insert synthetic migration: %v", err)
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/"+key+"/run", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceMigrations(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rr.Code, rr.Body.String())
	}
	// The 409 body must not point an operator at a CLI flag that does not
	// exist -- there is no command in cmd/ that re-runs a completed
	// migration through this endpoint.
	if body := rr.Body.String(); strings.Contains(body, "--force") || strings.Contains(body, "CLI") {
		t.Errorf("409 body must not reference a nonexistent CLI flag, got: %s", body)
	}
}

// TestExecuteMigration_SecretMigrationRunsAgainAfterCompleted checks that a
// completed secret migration does not block another run: a run made before
// values were decoded and verified must not count as final. The run gets
// past the completed check and stops only for the missing secret backend.
func TestExecuteMigration_SecretMigrationRunsAgainAfterCompleted(t *testing.T) {
	srv, s := newTestServerWithStore(t)

	op, err := s.GetMaintenanceOperation(context.Background(), entadapter.SecretHubIDMigrationKey)
	if err != nil {
		t.Fatalf("failed to get operation: %v", err)
	}
	now := time.Now()
	op.Status = store.MaintenanceStatusCompleted
	op.CompletedAt = &now
	if err := s.UpdateMaintenanceOperation(context.Background(), op); err != nil {
		t.Fatalf("failed to update operation: %v", err)
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/"+entadapter.SecretHubIDMigrationKey+"/run", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceMigrations(rr, req)

	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "no secret backend configured") {
		t.Fatalf("expected the run to pass the completed check and stop for the missing backend (400), got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestExecuteMigration_AlreadyRunning(t *testing.T) {
	srv, s := newTestServerWithStore(t)

	// Mark the migration as running.
	op, err := s.GetMaintenanceOperation(context.Background(), "secret-hub-id-migration")
	if err != nil {
		t.Fatalf("failed to get operation: %v", err)
	}
	now := time.Now()
	op.Status = store.MaintenanceStatusRunning
	op.StartedAt = &now
	if err := s.UpdateMaintenanceOperation(context.Background(), op); err != nil {
		t.Fatalf("failed to update operation: %v", err)
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/secret-hub-id-migration/run", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceMigrations(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestExecuteMigration_NoSecretBackend(t *testing.T) {
	srv, _ := newTestServerWithStore(t)
	// No secret backend configured → should return error.

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	body := `{"params":{"dryRun":true}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/secret-hub-id-migration/run",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceMigrations(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestExecuteMigration_OperationNotMigration(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	// Try to run a routine operation through the migrations endpoint.
	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/pull-images/run", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceMigrations(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestExecuteMigration_MethodNotAllowed(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/migrations/secret-hub-id-migration/run", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceMigrations(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestExecuteMigration_InvalidPath(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")

	// Missing /run suffix
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/secret-hub-id-migration", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceMigrations(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing /run, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ────────────────────────────────────────────────────────────────────────────
// Phase 3: Operation execution tests
// ────────────────────────────────────────────────────────────────────────────

// TestExecuteOperation_NonAdmin was removed: authorization is now enforced by
// the routeGuard via hub.maintenance.execute permission (PR-A4). The handler no
// longer performs inline admin checks. Authorization is tested in
// TestRouteGuardOpsPermissions.

func TestExecuteOperation_NotFound(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/operations/nonexistent/run", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestExecuteOperation_MigrationNotOperation(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	// Try to run a migration through the operations endpoint.
	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/operations/secret-hub-id-migration/run", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestExecuteOperation_MethodNotAllowed(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations/pull-images/run", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestExecuteOperation_Success(t *testing.T) {
	srv, s := newTestServerWithStore(t)
	// No real runtime configured — the pull-images executor will fail
	// when actually trying to pull, but we can at least verify the API
	// creates a run record and returns 200 with a runId.

	// The pull-images executor will fail because no registry is configured,
	// but the API itself should succeed (async execution).
	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	body := `{"params":{}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/operations/pull-images/run",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	runID, ok := resp["runId"].(string)
	if !ok || runID == "" {
		t.Fatal("response missing runId")
	}
	if resp["status"] != "running" {
		t.Fatalf("expected status=running, got %v", resp["status"])
	}

	// Wait briefly for the async executor to complete.
	time.Sleep(200 * time.Millisecond)

	// Verify run record was created.
	run, err := s.GetMaintenanceRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("failed to get run: %v", err)
	}
	if run.OperationKey != "pull-images" {
		t.Errorf("expected operationKey=pull-images, got %s", run.OperationKey)
	}
	if run.StartedBy != "admin@example.com" {
		t.Errorf("expected startedBy=admin@example.com, got %s", run.StartedBy)
	}
}

func TestExecuteOperation_AlreadyRunning(t *testing.T) {
	srv, s := newTestServerWithStore(t)

	// Simulate an in-flight run for this operation.
	running := &store.MaintenanceOperationRun{
		ID:           tid("run-in-flight"),
		OperationKey: "pull-images",
		Status:       store.MaintenanceStatusRunning,
		StartedAt:    time.Now(),
		StartedBy:    "admin@example.com",
	}
	if err := s.CreateMaintenanceRun(context.Background(), running); err != nil {
		t.Fatalf("failed to create run: %v", err)
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/operations/pull-images/run",
		strings.NewReader(`{"params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rr.Code, rr.Body.String())
	}

	// No second run record should have been created.
	runs, err := s.ListMaintenanceRuns(context.Background(), "pull-images", 10)
	if err != nil {
		t.Fatalf("failed to list runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 run record, got %d", len(runs))
	}
}

// TestExecuteOperation_PreviousRunCompleted verifies the concurrency guard does
// not block a new run once the most recent run has finished.
func TestExecuteOperation_PreviousRunCompleted(t *testing.T) {
	srv, s := newTestServerWithStore(t)

	started := time.Now().Add(-time.Minute)
	completed := started.Add(30 * time.Second)
	done := &store.MaintenanceOperationRun{
		ID:           tid("run-done"),
		OperationKey: "pull-images",
		Status:       store.MaintenanceStatusCompleted,
		StartedAt:    started,
		CompletedAt:  &completed,
		StartedBy:    "admin@example.com",
	}
	if err := s.CreateMaintenanceRun(context.Background(), done); err != nil {
		t.Fatalf("failed to create run: %v", err)
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/operations/pull-images/run",
		strings.NewReader(`{"params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Let the async executor settle before the test store is torn down.
	time.Sleep(200 * time.Millisecond)
}

func TestListOperationRuns(t *testing.T) {
	srv, s := newTestServerWithStore(t)

	// Create a couple of run records.
	now := time.Now()
	completed := time.Now().Add(10 * time.Second)
	for i, status := range []string{"completed", "failed"} {
		run := &store.MaintenanceOperationRun{
			ID:           tid(fmt.Sprintf("run-%d", i)),
			OperationKey: "pull-images",
			Status:       status,
			StartedAt:    now,
			CompletedAt:  &completed,
			StartedBy:    "admin@example.com",
			Log:          fmt.Sprintf("log for run %d", i),
		}
		if err := s.CreateMaintenanceRun(context.Background(), run); err != nil {
			t.Fatalf("failed to create run: %v", err)
		}
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations/pull-images/runs", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var body map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	var runs []map[string]interface{}
	if err := json.Unmarshal(body["runs"], &runs); err != nil {
		t.Fatalf("invalid runs JSON: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(runs))
	}
}

func TestListOperationRuns_NotFound(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations/nonexistent/runs", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestGetOperationRun(t *testing.T) {
	srv, s := newTestServerWithStore(t)

	now := time.Now()
	completed := now.Add(10 * time.Second)
	run := &store.MaintenanceOperationRun{
		ID:           tid("run-detail-1"),
		OperationKey: "pull-images",
		Status:       "completed",
		StartedAt:    now,
		CompletedAt:  &completed,
		StartedBy:    "admin@example.com",
		Log:          "Pulling images...\nDone.",
	}
	if err := s.CreateMaintenanceRun(context.Background(), run); err != nil {
		t.Fatalf("failed to create run: %v", err)
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/admin/maintenance/operations/pull-images/runs/%s", tid("run-detail-1")), nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if resp["id"] != tid("run-detail-1") {
		t.Errorf("expected id=run-detail-1, got %v", resp["id"])
	}
	if resp["log"] != "Pulling images...\nDone." {
		t.Errorf("unexpected log: %v", resp["log"])
	}
}

func TestGetOperationRun_NotFound(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations/pull-images/runs/nonexistent", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestParseMigrationParams(t *testing.T) {
	tests := []struct {
		name    string
		body    map[string]interface{}
		wantDry string
	}{
		{
			name:    "empty",
			body:    nil,
			wantDry: "",
		},
		{
			name:    "dryRun true",
			body:    map[string]interface{}{"params": map[string]interface{}{"dryRun": true}},
			wantDry: "true",
		},
		{
			name:    "dryRun false",
			body:    map[string]interface{}{"params": map[string]interface{}{"dryRun": false}},
			wantDry: "",
		},
		{
			name:    "no params key",
			body:    map[string]interface{}{"other": "value"},
			wantDry: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := parseMigrationParams(tt.body)
			if got := params["dryRun"]; got != tt.wantDry {
				t.Errorf("parseMigrationParams() dryRun = %q, want %q", got, tt.wantDry)
			}
		})
	}
}

// TestParseMigrationRunRequest pins the dryRun forms the migration run
// endpoint accepts (ptone/scion#1976). Before, anything but a boolean under
// "params" was dropped and a real run started; every form a caller is likely
// to send is now honored, and an unreadable one is an error (400), never a
// silent real run.
func TestParseMigrationRunRequest(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		body    string
		wantDry bool
		wantErr bool
	}{
		{name: "no body", body: ""},
		{name: "empty object", body: `{}`},
		{name: "params bool true", body: `{"params":{"dryRun":true}}`, wantDry: true},
		{name: "params bool false", body: `{"params":{"dryRun":false}}`},
		{name: "params string true", body: `{"params":{"dryRun":"true"}}`, wantDry: true},
		{name: "top-level bool true", body: `{"dryRun":true}`, wantDry: true},
		{name: "top-level string false", body: `{"dryRun":"false"}`},
		{name: "query true", query: "?dryRun=true", wantDry: true},
		{name: "query 1 with empty body", query: "?dryRun=1", body: `{}`, wantDry: true},
		{name: "any true source wins", query: "?dryRun=false", body: `{"params":{"dryRun":true}}`, wantDry: true},
		{name: "unreadable params value", body: `{"params":{"dryRun":"maybe"}}`, wantErr: true},
		{name: "unreadable top-level value", body: `{"dryRun":1}`, wantErr: true},
		{name: "unreadable query value", query: "?dryRun=please", wantErr: true},
		{name: "params not an object", body: `{"params":"dryRun"}`, wantErr: true},
		{name: "malformed JSON", body: `{"params":`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost,
				"/api/v1/admin/maintenance/migrations/x/run"+tt.query, strings.NewReader(tt.body))
			params, err := parseMigrationRunRequest(req)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got params %v", params)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := params["dryRun"] == "true"; got != tt.wantDry {
				t.Errorf("dryRun = %v, want %v (params %v)", got, tt.wantDry, params)
			}
		})
	}
}

// TestExecuteMigration_TopLevelDryRunIsHonored is the end-to-end form of the
// ptone/scion#1976 bug: POSTing {"dryRun": true} to the migration run
// endpoint used to start a REAL migration run. It must now be a dry run
// (record left pending with dryRun recorded), and an unreadable dryRun must
// be rejected with 400 without starting anything.
func TestExecuteMigration_TopLevelDryRunIsHonored(t *testing.T) {
	srv, s := newTestServerWithStore(t)
	ctx := context.Background()
	const key = entadapter.ProjectStorageMigrateKey

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/"+key+"/run", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithIdentity(req.Context(), admin))
		rr := httptest.NewRecorder()
		srv.handleAdminMaintenanceMigrations(rr, req)
		return rr
	}

	// Unreadable dryRun: 400, and the migration is not started.
	if rr := post(`{"dryRun":"maybe"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an unreadable dryRun, got %d: %s", rr.Code, rr.Body.String())
	}
	op, err := s.GetMaintenanceOperation(ctx, key)
	if err != nil {
		t.Fatalf("failed to get operation: %v", err)
	}
	if op.Status != store.MaintenanceStatusPending || op.StartedAt != nil {
		t.Fatalf("a rejected request must not start the migration; status=%s startedAt=%v", op.Status, op.StartedAt)
	}

	if rr := post(`{"dryRun":true}`); rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		op, err = s.GetMaintenanceOperation(ctx, key)
		if err == nil && op.Status != store.MaintenanceStatusRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("migration did not finish; last status %v, err %v", op, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if op.Status != store.MaintenanceStatusPending {
		t.Errorf("a dry run must leave the migration pending, got %s (result %s)", op.Status, op.Result)
	}
	if !strings.Contains(op.Result, `"dryRun":true`) {
		t.Errorf("result must record the dry run, got %s", op.Result)
	}
}

func TestCheckForUpdates_NoRepoPath(t *testing.T) {
	srv, _ := newTestServerWithStore(t)
	// No RepoPath configured — should return 400.
	srv.config.MaintenanceConfig = MaintenanceConfig{}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/check-updates", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleCheckForUpdates(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	// The error names the real knobs; there is no maintenance.repo_path key.
	body := rr.Body.String()
	if !strings.Contains(body, "SCION_MAINTENANCE_REPO_PATH") || !strings.Contains(body, "workspace_path") ||
		strings.Contains(body, "maintenance.repo_path") {
		t.Errorf("error text = %s", body)
	}
}

func TestCheckForUpdates_WrongMethod(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/check-updates", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleCheckForUpdates(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestCheckForUpdates_NonAdmin was removed: authorization is now enforced by
// the routeGuard via hub.maintenance.execute permission (PR-A4). The handler no
// longer performs inline admin checks. Authorization is tested in
// TestRouteGuardOpsPermissions.

// ────────────────────────────────────────────────────────────────────────────
// handleAdminRestart tests
// ────────────────────────────────────────────────────────────────────────────

// TestHandleAdminRestart_Forbidden was removed: authorization is now enforced
// by the routeGuard via hub.maintenance.execute permission (PR-A4). The handler
// no longer performs inline admin checks. Authorization is tested in
// TestRouteGuardOpsPermissions.

func TestHandleAdminRestart_MethodNotAllowed(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/restart", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminRestart(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHandleAdminRestart_ExecFailure(t *testing.T) {
	srv, _ := newTestServerWithStore(t)

	// Clear PATH so that exec.CommandContext(..., "sudo", "-n", ...) fails at
	// Start() because the binary cannot be found.
	t.Setenv("PATH", t.TempDir())

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/restart", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminRestart(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify the error message is generic and does not leak exec details (N1 fix).
	var resp struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if resp.Error.Message != "Failed to initiate restart" {
		t.Errorf("expected generic error message, got %q", resp.Error.Message)
	}
}

func TestHandleAdminRestart_LegacySudo(t *testing.T) {
	t.Run("invokes sudo -n with detached bounded context", func(t *testing.T) {
		srv, _ := newTestServerWithStore(t)
		srv.config.MaintenanceConfig.ServiceName = "custom-hub"

		reqCtx, cancelReq := context.WithCancel(context.Background())
		defer cancelReq()

		var gotName string
		var gotArgs []string
		var hadDeadline bool
		var ctxErrAfterReqCancel error
		srv.legacyRestartRunner = func(ctx context.Context, name string, args ...string) error {
			gotName = name
			gotArgs = append([]string(nil), args...)
			_, hadDeadline = ctx.Deadline()
			// Cancelling the HTTP request context must not cancel the restart command.
			cancelReq()
			ctxErrAfterReqCancel = ctx.Err()
			return nil
		}

		admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/restart", nil)
		req = req.WithContext(contextWithIdentity(reqCtx, admin))
		rr := httptest.NewRecorder()
		srv.handleAdminRestart(rr, req)

		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"restarting"`) {
			t.Fatalf("expected 200 restarting, got %d: %s", rr.Code, rr.Body.String())
		}
		if gotName != "sudo" {
			t.Errorf("command name = %q, want %q", gotName, "sudo")
		}
		wantArgs := []string{"-n", "systemctl", "restart", "--no-block", "custom-hub"}
		if !slices.Equal(gotArgs, wantArgs) {
			t.Errorf("command args = %v, want %v", gotArgs, wantArgs)
		}
		if !hadDeadline {
			t.Error("expected bounded context with deadline")
		}
		if ctxErrAfterReqCancel != nil {
			t.Errorf("restart context should be detached from request cancellation, got err=%v", ctxErrAfterReqCancel)
		}
	})

	t.Run("hanging runner times out and releases reservation", func(t *testing.T) {
		srv, _ := newTestServerWithStore(t)
		srv.legacyRestartTimeout = 50 * time.Millisecond

		srv.legacyRestartRunner = func(ctx context.Context, _ string, _ ...string) error {
			<-ctx.Done()
			return ctx.Err()
		}

		admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/restart", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), admin))
		rr := httptest.NewRecorder()

		start := time.Now()
		srv.handleAdminRestart(rr, req)
		elapsed := time.Since(start)

		if elapsed > 2*time.Second {
			t.Errorf("handler did not time out promptly: elapsed=%v", elapsed)
		}
		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "Failed to initiate restart") {
			t.Errorf("expected generic error message, got %s", rr.Body.String())
		}
		if got := srv.hubRestartReservedAt.Load(); got != 0 {
			t.Errorf("expected hub restart reservation to be released, got %d", got)
		}
	})

	t.Run("hanging subprocess is terminated on timeout", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("sudo stub is a POSIX shell script")
		}
		srv, _ := newTestServerWithStore(t)
		srv.legacyRestartTimeout = 100 * time.Millisecond

		stubDir := t.TempDir()
		stubPath := filepath.Join(stubDir, "sudo")
		if err := os.WriteFile(stubPath, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
			t.Fatalf("write sudo stub: %v", err)
		}
		t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/restart", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), admin))
		rr := httptest.NewRecorder()

		start := time.Now()
		srv.handleAdminRestart(rr, req)
		elapsed := time.Since(start)

		if elapsed > 5*time.Second {
			t.Errorf("hanging subprocess was not terminated promptly: elapsed=%v", elapsed)
		}
		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "Failed to initiate restart") {
			t.Errorf("expected generic error message, got %s", rr.Body.String())
		}
		if got := srv.hubRestartReservedAt.Load(); got != 0 {
			t.Errorf("expected hub restart reservation to be released, got %d", got)
		}
	})

	t.Run("logs bounded stderr server-side without leaking to client", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("sudo stub is a POSIX shell script")
		}
		srv, _ := newTestServerWithStore(t)
		var logBuf bytes.Buffer
		srv.maintenanceLog = slog.New(slog.NewJSONHandler(&logBuf, nil))

		stubDir := t.TempDir()
		stubPath := filepath.Join(stubDir, "sudo")
		padding := strings.Repeat("x", legacyRestartMaxStderrBytes*2)
		script := fmt.Sprintf("#!/bin/sh\nprintf 'sudo: a password is required\\n%s\\n' >&2\nexit 1\n", padding)
		if err := os.WriteFile(stubPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write sudo stub: %v", err)
		}
		t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/restart", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), admin))
		rr := httptest.NewRecorder()
		srv.handleAdminRestart(rr, req)

		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "Failed to initiate restart") {
			t.Errorf("expected generic error message, got %s", rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "password is required") {
			t.Errorf("client response must not include sudo stderr, got %s", rr.Body.String())
		}
		if got := srv.hubRestartReservedAt.Load(); got != 0 {
			t.Errorf("expected hub restart reservation to be released, got %d", got)
		}

		var foundStderr string
		var foundErrLog bool
		for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
			if line == "" {
				continue
			}
			var entry struct {
				Msg    string `json:"msg"`
				Stderr string `json:"stderr"`
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("unmarshal log line %q: %v", line, err)
			}
			if entry.Msg == "Failed to initiate hub restart" {
				foundErrLog = true
				foundStderr = entry.Stderr
			}
		}
		if !foundErrLog {
			t.Fatalf("expected error log entry, got logs:\n%s", logBuf.String())
		}
		if !strings.Contains(foundStderr, "sudo: a password is required") {
			t.Errorf("expected stderr in server log, got %q", foundStderr)
		}
		if len(foundStderr) > legacyRestartMaxStderrBytes {
			t.Errorf("expected stderr to be bounded to %d bytes, got %d", legacyRestartMaxStderrBytes, len(foundStderr))
		}
	})
}

func TestListMaintenanceOperations_HidesContainerBinariesByDefault(t *testing.T) {
	srv, _ := newTestServerWithStore(t)
	t.Setenv("SCION_DEV_BINARIES", "")

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var body struct {
		Operations []struct {
			Key string `json:"key"`
		} `json:"operations"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	for _, op := range body.Operations {
		if op.Key == "rebuild-container-binaries" {
			t.Error("rebuild-container-binaries should be hidden when SCION_DEV_BINARIES is not set")
		}
	}
}

func TestListMaintenanceOperations_ShowsContainerBinariesWhenEnvSet(t *testing.T) {
	srv, _ := newTestServerWithStore(t)
	t.Setenv("SCION_DEV_BINARIES", "/tmp/test-binaries")

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var body struct {
		Operations []struct {
			Key string `json:"key"`
		} `json:"operations"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	found := false
	for _, op := range body.Operations {
		if op.Key == "rebuild-container-binaries" {
			found = true
			break
		}
	}
	if !found {
		t.Error("rebuild-container-binaries should be visible when SCION_DEV_BINARIES is set")
	}
}

// An invalid branch parameter on rebuild-server or rebuild-web is refused
// with 400 and the allowed form, before any run is created. That includes a
// key the parameter parser would trim to "branch", and a second such key. A
// padded key with a valid value passes the branch check and is refused by
// the raw-key allow-list as an unknown parameter.
func TestExecuteOperation_InvalidBranchRejected(t *testing.T) {
	cases := []struct {
		name, body string
		wants      []string
	}{
		{"invalid", `{"params":{"branch":"--upload-pack=x"}}`, []string{"invalid branch name", "start with a letter or digit"}},
		{"padded key", `{"params":{" branch":"x+y"}}`, []string{"invalid branch name", "start with a letter or digit"}},
		{"repeated key", `{"params":{"branch":"main","branch ":"x+y"}}`, []string{"branch is given more than once", "start with a letter or digit"}},
		{"padded key, valid value", `{"params":{" branch ":"main"}}`, []string{"unknown_param", "unknown parameter(s):  branch  (allowed: branch"}},
	}
	for _, key := range []string{"rebuild-server", "rebuild-web"} {
		for _, tc := range cases {
			t.Run(key+" "+tc.name, func(t *testing.T) {
				srv, s := newTestServerWithStore(t)
				admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
				req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/operations/"+key+"/run",
					strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(contextWithIdentity(req.Context(), admin))
				rr := httptest.NewRecorder()
				srv.handleAdminMaintenanceOps(rr, req)

				if rr.Code != http.StatusBadRequest {
					t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
				}
				for _, want := range tc.wants {
					if !strings.Contains(rr.Body.String(), want) {
						t.Errorf("expected %q in the body, got %s", want, rr.Body.String())
					}
				}
				runs, err := s.ListMaintenanceRuns(context.Background(), key, 10)
				if err != nil {
					t.Fatal(err)
				}
				if len(runs) != 0 {
					t.Errorf("a rejected request must not create a run, got %d", len(runs))
				}
			})
		}
	}
}

func TestExecuteMigration_ConcurrentAdmissionRejectsDuplicate(t *testing.T) {
	ctx := context.Background()
	const migKey = entadapter.ProjectStorageMigrateKey

	const barrierTimeout = 10 * time.Second
	var barrierMu sync.Mutex
	arrived := 0
	release := make(chan struct{})
	releaseFinish := make(chan struct{})
	var releaseFinishOnce sync.Once
	unblockFinish := func() {
		releaseFinishOnce.Do(func() { close(releaseFinish) })
	}

	srv, baseStore, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetMaintenanceOperation: func(callCtx context.Context, key string) (*store.MaintenanceOperation, error) {
				op, err := inner.GetMaintenanceOperation(callCtx, key)
				if err == nil && key == migKey {
					barrierMu.Lock()
					arrived++
					if arrived == 2 {
						close(release)
					}
					barrierMu.Unlock()
					timer := time.NewTimer(barrierTimeout)
					select {
					case <-release:
						timer.Stop()
					case <-timer.C:
						t.Errorf("timed out after %s waiting for concurrent requests at OnGetMaintenanceOperation barrier", barrierTimeout)
					}
				}
				return op, err
			},
			OnFinishMaintenanceOperation: func(callCtx context.Context, op *store.MaintenanceOperation, ownerInstanceID string) error {
				// Hold the winning dry-run goroutine in flight until both
				// concurrent HTTP requests have completed their admission
				// attempts; otherwise a fast dry-run on an empty SQLite DB
				// can reset status to pending before the second request claims.
				if op != nil && op.Key == migKey {
					timer := time.NewTimer(barrierTimeout)
					select {
					case <-releaseFinish:
						timer.Stop()
					case <-timer.C:
						t.Errorf("timed out after %s waiting for releaseFinish in OnFinishMaintenanceOperation", barrierTimeout)
					}
				}
				return inner.FinishMaintenanceOperation(callCtx, op, ownerInstanceID)
			},
		}
	})
	t.Cleanup(unblockFinish)

	seededOp, err := baseStore.GetMaintenanceOperation(ctx, migKey)
	if err != nil {
		t.Fatalf("expected seeded migration %q: %v", migKey, err)
	}
	if seededOp.Category != store.MaintenanceCategoryMigration {
		t.Fatalf("expected migration category, got %q", seededOp.Category)
	}

	fault.Arm()

	admin := NewAuthenticatedUser("admin-1", "admin@example.com", "Admin", "admin", "web")
	var wg sync.WaitGroup
	codes := make([]int, 2)
	bodies := make([]string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/"+migKey+"/run", bytes.NewReader([]byte(`{"params":{"dryRun":true}}`)))
			req = req.WithContext(contextWithIdentity(ctx, admin))
			rec := httptest.NewRecorder()
			srv.executeMigration(rec, req, migKey, admin)
			codes[idx] = rec.Code
			bodies[idx] = rec.Body.String()
		}(i)
	}
	wg.Wait()
	unblockFinish()

	var okCount, conflictCount int
	for i, code := range codes {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Errorf("request %d returned unexpected status %d: %s", i, code, bodies[i])
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected exactly one 200 OK and one 409 Conflict, got codes=%v bodies=%v", codes, bodies)
	}

	// Wait for the winning dry-run goroutine to finish and reset status.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		op, gerr := baseStore.GetMaintenanceOperation(ctx, migKey)
		if gerr == nil && op.Status != store.MaintenanceStatusRunning {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for winning migration goroutine to complete")
}

func TestListMaintenanceOperations_Applicability(t *testing.T) {
	// Ensure PATH has no container runtime so pull-images defaults to false
	// unless RuntimeBin is explicitly set.
	t.Setenv("PATH", t.TempDir())

	srv, _ := newTestServerWithStore(t)
	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")

	fetchApplicable := func(t *testing.T) map[string]bool {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), admin))
		rr := httptest.NewRecorder()
		srv.handleAdminMaintenanceOps(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		var body struct {
			Migrations []struct {
				Key        string `json:"key"`
				Applicable bool   `json:"applicable"`
			} `json:"migrations"`
			Operations []struct {
				Key        string `json:"key"`
				Applicable bool   `json:"applicable"`
			} `json:"operations"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		got := make(map[string]bool, len(body.Migrations)+len(body.Operations))
		for _, m := range body.Migrations {
			got[m.Key] = m.Applicable
		}
		for _, op := range body.Operations {
			got[op.Key] = op.Applicable
		}
		return got
	}

	// Default server: local secret backend, local workspace backend, non-enforce
	// IAM check mode, and no registry/runtime configured.
	srv.SetSecretBackend(nil)
	srv.config.ProjectStorageConfig = nil
	srv.mu.Lock()
	srv.saAssignCheckMode = SAAssignCheckOff
	srv.config.MaintenanceConfig.ImageRegistryOverride = ""
	srv.config.MaintenanceConfig.RuntimeBin = ""
	srv.mu.Unlock()

	got := fetchApplicable(t)
	for _, key := range []string{
		entadapter.SecretHubIDMigrationKey,
		entadapter.ProjectStorageMigrateKey,
		entadapter.PassthroughTranslationReviewKey,
		"pull-images",
	} {
		val, ok := got[key]
		if !ok {
			t.Fatalf("expected %q in operations response", key)
		}
		if val {
			t.Errorf("expected %q applicable=false on default server, got true", key)
		}
	}
	if !got[entadapter.TemplateBlobGCKey] {
		t.Errorf("expected %s applicable=true", entadapter.TemplateBlobGCKey)
	}

	// 1. GCP secret backend enables secret-hub-id-migration.
	srv.SetSecretBackend(&secret.GCPBackend{})
	got = fetchApplicable(t)
	if !got[entadapter.SecretHubIDMigrationKey] {
		t.Error("expected secret-hub-id-migration applicable=true with GCPBackend")
	}
	// Single-item GET endpoint also reports applicable=true.
	singleReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations/"+entadapter.SecretHubIDMigrationKey, nil)
	singleReq = singleReq.WithContext(contextWithIdentity(singleReq.Context(), admin))
	singleRR := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(singleRR, singleReq)
	if singleRR.Code != http.StatusOK {
		t.Fatalf("single GET expected 200, got %d: %s", singleRR.Code, singleRR.Body.String())
	}
	var singleBody struct {
		Applicable bool `json:"applicable"`
	}
	if err := json.Unmarshal(singleRR.Body.Bytes(), &singleBody); err != nil {
		t.Fatalf("invalid single GET JSON: %v", err)
	}
	if !singleBody.Applicable {
		t.Error("expected single GET secret-hub-id-migration applicable=true with GCPBackend")
	}

	// 2. Shared project storage enables project-storage-migrate.
	srv.config.ProjectStorageConfig = &config.V1ProjectStorageConfig{
		Backend: config.WorkspaceStorageBackendNFS,
	}
	got = fetchApplicable(t)
	if !got[entadapter.ProjectStorageMigrateKey] {
		t.Error("expected project-storage-migrate applicable=true with NFS backend")
	}

	// 3. gcpIamCheckMode=enforce enables passthrough-translation-review.
	srv.mu.Lock()
	srv.saAssignCheckMode = SAAssignCheckEnforce
	srv.mu.Unlock()
	got = fetchApplicable(t)
	if !got[entadapter.PassthroughTranslationReviewKey] {
		t.Error("expected passthrough-translation-review applicable=true when gcpIamCheckMode=enforce")
	}

	// 4. pull-images requires BOTH registry and container runtime.
	srv.mu.Lock()
	srv.config.MaintenanceConfig.ImageRegistryOverride = "ghcr.io/example"
	srv.mu.Unlock()
	got = fetchApplicable(t)
	if got["pull-images"] {
		t.Error("expected pull-images applicable=false when registry is set but no container runtime is available")
	}

	srv.mu.Lock()
	srv.config.MaintenanceConfig.ImageRegistryOverride = ""
	srv.config.MaintenanceConfig.RuntimeBin = "docker"
	srv.mu.Unlock()
	got = fetchApplicable(t)
	if got["pull-images"] {
		t.Error("expected pull-images applicable=false when runtime is set but no image registry is configured")
	}

	srv.mu.Lock()
	srv.config.MaintenanceConfig.ImageRegistryOverride = "ghcr.io/example"
	srv.config.MaintenanceConfig.RuntimeBin = "docker"
	srv.mu.Unlock()
	got = fetchApplicable(t)
	if !got["pull-images"] {
		t.Error("expected pull-images applicable=true when both registry and container runtime are configured")
	}
}

func TestMaintenanceOperationApplicable_PullImagesConcurrentConfigAccess(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	srv, _ := newTestServerWithStore(t)

	srv.mu.Lock()
	srv.config.MaintenanceConfig.ImageRegistryOverride = "ghcr.io/example"
	srv.config.MaintenanceConfig.RuntimeBin = "docker"
	srv.mu.Unlock()

	const iterations = 100
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			srv.mu.Lock()
			if i%2 == 0 {
				srv.config.MaintenanceConfig.RuntimeBin = "docker"
			} else {
				srv.config.MaintenanceConfig.RuntimeBin = ""
			}
			srv.mu.Unlock()
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			_ = srv.maintenanceOperationApplicable("pull-images")
		}
	}()

	wg.Wait()
}

// TestListMaintenanceOperations_UpgradedHubShowsCurrentCatalogText verifies
// that after an upgraded Hub runs SeedMaintenanceOperations on startup, the
// Maintenance API returns the current catalog title and description rather
// than stale persisted text, while preserving status and run history
// (ptone/scion#11157).
func TestListMaintenanceOperations_UpgradedHubShowsCurrentCatalogText(t *testing.T) {
	srv, s := newTestServerWithStore(t)
	ctx := context.Background()

	// Capture the current catalog text for a kept migration and a kept operation.
	freshMig, err := s.GetMaintenanceOperation(ctx, entadapter.SecretHubIDMigrationKey)
	if err != nil {
		t.Fatalf("get fresh migration: %v", err)
	}
	freshOp, err := s.GetMaintenanceOperation(ctx, "pull-images")
	if err != nil {
		t.Fatalf("get fresh operation: %v", err)
	}

	// Simulate an upgraded Hub whose DB rows still carry older title/description
	// text along with existing status and run history.
	now := time.Now().UTC().Truncate(time.Second)
	freshMig.Status = store.MaintenanceStatusCompleted
	freshMig.StartedAt = &now
	freshMig.CompletedAt = &now
	freshMig.StartedBy = "admin@example.com"
	if err := s.UpdateMaintenanceOperation(ctx, freshMig); err != nil {
		t.Fatalf("mark migration completed: %v", err)
	}
	run := &store.MaintenanceOperationRun{
		OperationKey: "pull-images",
		Status:       store.MaintenanceStatusCompleted,
		StartedAt:    now,
		CompletedAt:  &now,
		StartedBy:    "admin@example.com",
		Log:          "Pull complete: 2/2 succeeded\n",
	}
	if err := s.CreateMaintenanceRun(ctx, run); err != nil {
		t.Fatalf("create run: %v", err)
	}

	db, _ := srv.storeDB()
	if db == nil {
		t.Fatal("expected SQLite *sql.DB from test store")
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE maintenance_operations SET title = ?, description = ? WHERE key = ?`,
		"Old Secret Title", "Old secret description", entadapter.SecretHubIDMigrationKey,
	); err != nil {
		t.Fatalf("inject stale migration text: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE maintenance_operations SET title = ?, description = ? WHERE key = ?`,
		"Old Pull Title", "Old pull description", "pull-images",
	); err != nil {
		t.Fatalf("inject stale operation text: %v", err)
	}

	// Simulate Hub startup migration/seeding on the upgraded Hub.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate on upgrade: %v", err)
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "web")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var listResp struct {
		Migrations []maintenanceOperationResponse            `json:"migrations"`
		Operations []maintenanceOperationWithLastRunResponse `json:"operations"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list response: %v", err)
	}

	var gotMig *maintenanceOperationResponse
	for i := range listResp.Migrations {
		if listResp.Migrations[i].Key == entadapter.SecretHubIDMigrationKey {
			gotMig = &listResp.Migrations[i]
			break
		}
	}
	if gotMig == nil {
		t.Fatalf("migration %q missing from list response", entadapter.SecretHubIDMigrationKey)
	}
	if gotMig.Title != freshMig.Title {
		t.Errorf("migration title = %q, want %q", gotMig.Title, freshMig.Title)
	}
	if gotMig.Description != freshMig.Description {
		t.Errorf("migration description = %q, want %q", gotMig.Description, freshMig.Description)
	}
	if gotMig.Status != store.MaintenanceStatusCompleted {
		t.Errorf("migration status = %q, want %q (must preserve completed state)", gotMig.Status, store.MaintenanceStatusCompleted)
	}

	var gotOp *maintenanceOperationWithLastRunResponse
	for i := range listResp.Operations {
		if listResp.Operations[i].Key == "pull-images" {
			gotOp = &listResp.Operations[i]
			break
		}
	}
	if gotOp == nil {
		t.Fatal("operation pull-images missing from list response")
	}
	if gotOp.Title != freshOp.Title {
		t.Errorf("operation title = %q, want %q", gotOp.Title, freshOp.Title)
	}
	if gotOp.Description != freshOp.Description {
		t.Errorf("operation description = %q, want %q", gotOp.Description, freshOp.Description)
	}
	if gotOp.LastRun == nil || gotOp.LastRun.ID != run.ID {
		t.Errorf("operation lastRun = %+v, want preserved run ID %q", gotOp.LastRun, run.ID)
	}
}

func TestListMaintenanceOperations_UpgradedHubPrunesRetiredMigrations(t *testing.T) {
	srv, s := newTestServerWithStore(t)
	ctx := context.Background()

	// Simulate an upgraded Hub whose database still contains rows seeded by an
	// older release for the three retired maintenance migrations.
	db, _ := srv.storeDB()
	if db == nil {
		t.Fatal("expected SQL handle from test store")
	}
	retiredKeys := []struct {
		id     string
		key    string
		status string
	}{
		{"11111111-1111-1111-1111-111111111111", "applied-config-tz-cleanup", store.MaintenanceStatusPending},
		{"22222222-2222-2222-2222-222222222222", "auto-expose-env-normalize", store.MaintenanceStatusCompleted},
		{"33333333-3333-3333-3333-333333333333", "group-participant-mode-cleanup", store.MaintenanceStatusFailed},
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, rk := range retiredKeys {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO maintenance_operations (id, key, title, description, category, status, claimed_by_instance, metadata, created) VALUES (?, ?, ?, ?, ?, ?, '', '{}', ?)`,
			rk.id, rk.key, "Legacy "+rk.key, "Pre-upgrade description", store.MaintenanceCategoryMigration, rk.status, now,
		); err != nil {
			t.Fatalf("insert retired row %q: %v", rk.key, err)
		}
	}

	// Simulate Hub startup migration / seeding on the upgraded binary.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var body struct {
		Migrations []struct {
			Key string `json:"key"`
		} `json:"migrations"`
		Operations []struct {
			Key string `json:"key"`
		} `json:"operations"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	seen := make(map[string]bool)
	for _, m := range body.Migrations {
		seen[m.Key] = true
	}
	for _, op := range body.Operations {
		seen[op.Key] = true
	}
	for _, rk := range retiredKeys {
		if seen[rk.key] {
			t.Errorf("retired migration %q should not be listed after upgrade", rk.key)
		}
		runReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/"+rk.key+"/run", nil)
		runReq = runReq.WithContext(contextWithIdentity(runReq.Context(), admin))
		runRR := httptest.NewRecorder()
		srv.handleAdminMaintenanceMigrations(runRR, runReq)
		if runRR.Code != http.StatusNotFound {
			t.Errorf("expected 404 for retired migration %q, got %d: %s", rk.key, runRR.Code, runRR.Body.String())
		}
	}
}

func TestListMaintenanceOperations_UpgradedHubPrunesChatStarReconcile(t *testing.T) {
	srv, s := newTestServerWithStore(t)
	ctx := context.Background()

	// Simulate an upgraded Hub whose database still contains the retired
	// chat-star-reconcile operation row seeded by an older release.
	db, _ := srv.storeDB()
	if db == nil {
		t.Fatal("expected SQL handle from test store")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx,
		`INSERT INTO maintenance_operations (id, key, title, description, category, status, claimed_by_instance, metadata, created) VALUES (?, ?, ?, ?, ?, ?, '', '{}', ?)`,
		"44444444-4444-4444-4444-444444444444", "chat-star-reconcile", "Starred Messages Reconciliation", "Legacy description", store.MaintenanceCategoryOperation, store.MaintenanceStatusPending, now,
	); err != nil {
		t.Fatalf("insert retired chat-star-reconcile row: %v", err)
	}

	// Simulate Hub startup migration / seeding on the upgraded binary.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), admin))
	rr := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var body struct {
		Operations []struct {
			Key string `json:"key"`
		} `json:"operations"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	for _, op := range body.Operations {
		if op.Key == "chat-star-reconcile" {
			t.Fatal("retired operation chat-star-reconcile should not be listed after upgrade")
		}
	}

	// Direct GET and POST /run must return 404.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations/chat-star-reconcile", nil)
	getReq = getReq.WithContext(contextWithIdentity(getReq.Context(), admin))
	getRR := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(getRR, getReq)
	if getRR.Code != http.StatusNotFound {
		t.Errorf("GET retired chat-star-reconcile: expected 404, got %d: %s", getRR.Code, getRR.Body.String())
	}

	runReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/operations/chat-star-reconcile/run", nil)
	runReq = runReq.WithContext(contextWithIdentity(runReq.Context(), admin))
	runRR := httptest.NewRecorder()
	srv.handleAdminMaintenanceOps(runRR, runReq)
	if runRR.Code != http.StatusNotFound {
		t.Errorf("POST retired chat-star-reconcile/run: expected 404, got %d: %s", runRR.Code, runRR.Body.String())
	}
}

func TestMaintenanceOperations_HiddenAutomatedTriggersWorkForAuthorizedCallers(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Enable runtime_orphan_reconcile so nfs-orphan-scan is available.
	setExperimentOverrides(t, srv, map[string]bool{experiments.RuntimeOrphanReconcile: true})

	guarded := srv.guarded("/api/v1/admin/maintenance/operations/", srv.handleAdminMaintenanceOps)
	adminID := tid("maint-hidden-admin")
	memberID := tid("maint-hidden-member")
	createTestUserWithRole(t, s, adminID, "admin@example.com", store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	createTestUserWithRole(t, s, memberID, "member@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	admin := NewAuthenticatedUser(adminID, "admin@example.com", "Admin", store.UserRoleAdmin, "web")
	member := NewAuthenticatedUser(memberID, "member@example.com", "Member", store.UserRoleMember, "web")

	waitRunTerminal := func(t *testing.T, runID string) *store.MaintenanceOperationRun {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			run, err := s.GetMaintenanceRun(ctx, runID)
			if err == nil && (run.Status == store.MaintenanceStatusCompleted || run.Status == store.MaintenanceStatusFailed) {
				return run
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("run %s did not reach a terminal status before deadline", runID)
		return nil
	}

	for _, key := range []string{entadapter.TemplateBlobGCKey, entadapter.NFSOrphanScanKey} {
		t.Run(key, func(t *testing.T) {
			runPath := "/api/v1/admin/maintenance/operations/" + key + "/run"

			// Unauthenticated caller is rejected (401).
			unauthReq := httptest.NewRequest(http.MethodPost, runPath, nil)
			unauthRR := httptest.NewRecorder()
			guarded(unauthRR, unauthReq)
			if unauthRR.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated POST %s: got %d, want 401", runPath, unauthRR.Code)
			}

			// Non-admin caller is forbidden (403).
			memberReq := httptest.NewRequest(http.MethodPost, runPath, nil)
			memberReq = memberReq.WithContext(contextWithIdentity(memberReq.Context(), member))
			memberRR := httptest.NewRecorder()
			guarded(memberRR, memberReq)
			if memberRR.Code != http.StatusForbidden {
				t.Fatalf("non-admin POST %s: got %d, want 403", runPath, memberRR.Code)
			}

			// Authorized admin caller can trigger the hidden operation on demand.
			adminReq := httptest.NewRequest(http.MethodPost, runPath, nil)
			adminReq = adminReq.WithContext(contextWithIdentity(adminReq.Context(), admin))
			adminRR := httptest.NewRecorder()
			guarded(adminRR, adminReq)
			if adminRR.Code != http.StatusOK {
				t.Fatalf("admin POST %s: got %d (%s), want 200", runPath, adminRR.Code, adminRR.Body.String())
			}

			var resp struct {
				RunID  string `json:"runId"`
				Status string `json:"status"`
			}
			if err := json.Unmarshal(adminRR.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal run response: %v", err)
			}
			if resp.RunID == "" {
				t.Fatalf("expected non-empty runId for %s, got %s", key, adminRR.Body.String())
			}

			run := waitRunTerminal(t, resp.RunID)
			if run.Status != store.MaintenanceStatusCompleted {
				t.Errorf("run %s (%s) status = %q, want %q (log=%q, result=%q)", run.ID, key, run.Status, store.MaintenanceStatusCompleted, run.Log, run.Result)
			}
		})
	}
}
