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

package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GoogleCloudPlatform/scion/extras/scion-a2a-bridge/internal/state"
)

// testPostgresTaskStore creates a PostgresTaskStore for testing.
// Skips the test if TEST_DATABASE_URL is not set.
// Each test using this helper is responsible for its own scoped cleanup
// of created rows. The helper only manages the connection lifecycle.
func testPostgresTaskStore(t *testing.T) *PostgresTaskStore {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping real Postgres test")
	}
	store, err := NewPostgresTaskStore(url)
	if err != nil {
		t.Fatalf("NewPostgresTaskStore: %v", err)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})
	return store
}

// TestPostgresTaskStoreCreateAndGet verifies basic CRUD on real Postgres.
func TestPostgresTaskStoreCreateAndGet(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctx := ctxForRoute("proj-a", "agent-1")

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	taskID := "pg-task-" + suffix

	t.Cleanup(func() {
		store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, taskID)
	})

	task := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}

	version, err := store.Create(ctx, task)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if version != 1 {
		t.Errorf("version = %d, want 1", version)
	}

	// Same owner can Get.
	stored, err := store.Get(ctx, a2a.TaskID(taskID))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if stored.Task.ID != a2a.TaskID(taskID) {
		t.Errorf("task ID = %q, want %q", stored.Task.ID, taskID)
	}
	if stored.Version != 1 {
		t.Errorf("version = %d, want 1", stored.Version)
	}
	if stored.Task.Status.State != a2a.TaskStateSubmitted {
		t.Errorf("state = %q, want %q", stored.Task.Status.State, a2a.TaskStateSubmitted)
	}
}

// TestPostgresTaskStoreDuplicateCreate verifies ErrTaskAlreadyExists.
func TestPostgresTaskStoreDuplicateCreate(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctx := ctxForRoute("proj-a", "agent-1")

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	taskID := "pg-dup-" + suffix

	t.Cleanup(func() {
		store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, taskID)
	})

	task := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}

	if _, err := store.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}

	_, err := store.Create(ctx, task)
	if !errors.Is(err, taskstore.ErrTaskAlreadyExists) {
		t.Errorf("error = %v, want ErrTaskAlreadyExists", err)
	}
}

func TestIsUniqueViolationUsesSQLState(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "wrapped unique violation",
			err:  fmt.Errorf("execute insert: %w", &pgconn.PgError{Code: "23505", Message: "unique_violation"}),
			want: true,
		},
		{
			name: "unrelated error with duplicate-key wording",
			err:  errors.New("duplicate key value violates unique constraint"),
			want: false,
		},
		{
			name: "non-unique SQLSTATE with duplicate-key wording",
			err:  &pgconn.PgError{Code: "23503", Message: "duplicate key value violates unique constraint"},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isUniqueViolation(tt.err); got != tt.want {
				t.Errorf("isUniqueViolation(%v) = %t, want %t", tt.err, got, tt.want)
			}
		})
	}
}

// TestPostgresTaskStoreUpdateCAS verifies optimistic concurrency.
func TestPostgresTaskStoreUpdateCAS(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctx := ctxForRoute("proj-a", "agent-1")

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	taskID := "pg-cas-" + suffix

	t.Cleanup(func() {
		store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, taskID)
	})

	task := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}
	v1, err := store.Create(ctx, task)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Update with correct version.
	updatedTask := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateWorking},
	}
	v2, err := store.Update(ctx, &taskstore.UpdateRequest{
		Task:        updatedTask,
		PrevVersion: v1,
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if v2 <= v1 {
		t.Errorf("new version %d should be > %d", v2, v1)
	}

	// Update with stale version should fail.
	_, err = store.Update(ctx, &taskstore.UpdateRequest{
		Task: &a2a.Task{
			ID:        a2a.TaskID(taskID),
			ContextID: "ctx-1",
			Status:    a2a.TaskStatus{State: a2a.TaskStateFailed},
		},
		PrevVersion: v1, // stale
	})
	if !errors.Is(err, taskstore.ErrConcurrentModification) {
		t.Errorf("error = %v, want ErrConcurrentModification", err)
	}

	// Verify state didn't change.
	stored, _ := store.Get(ctx, a2a.TaskID(taskID))
	if stored.Task.Status.State != a2a.TaskStateWorking {
		t.Errorf("state = %q, want %q (CAS should have rejected stale update)", stored.Task.Status.State, a2a.TaskStateWorking)
	}
}

// TestPostgresTaskStoreCrossReplicaCreateReadList simulates cross-replica
// behavior: task created on replica A (same DB) is readable from replica B.
func TestPostgresTaskStoreCrossReplicaCreateReadList(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	taskID := "cross-replica-" + suffix
	ctxID := "ctx-shared-" + suffix

	// Two separate stores simulating two replicas sharing the same Postgres.
	storeA, err := NewPostgresTaskStore(url)
	if err != nil {
		t.Fatalf("NewPostgresTaskStore (A): %v", err)
	}
	t.Cleanup(func() {
		storeA.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, taskID)
		_ = storeA.Close()
	})

	storeB, err := NewPostgresTaskStore(url)
	if err != nil {
		t.Fatalf("NewPostgresTaskStore (B): %v", err)
	}
	t.Cleanup(func() { _ = storeB.Close() })

	ctx := ctxForRoute("proj-x", "agent-x")

	// Create on replica A.
	task := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: ctxID,
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
		History: []*a2a.Message{
			a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Hello from replica A")),
		},
	}
	if _, err := storeA.Create(ctx, task); err != nil {
		t.Fatalf("Create on A: %v", err)
	}

	// Read from replica B.
	stored, err := storeB.Get(ctx, a2a.TaskID(taskID))
	if err != nil {
		t.Fatalf("Get on B: %v", err)
	}
	if stored.Task.ID != a2a.TaskID(taskID) {
		t.Errorf("task ID = %q, want %q", stored.Task.ID, taskID)
	}
	if len(stored.Task.History) != 1 {
		t.Fatalf("history len = %d, want 1", len(stored.Task.History))
	}
	if string(stored.Task.History[0].Parts[0].Content.(a2a.Text)) != "Hello from replica A" {
		t.Errorf("history text mismatch")
	}

	// List from replica B.
	listResp, err := storeB.List(ctx, &a2a.ListTasksRequest{ContextID: ctxID})
	if err != nil {
		t.Fatalf("List on B: %v", err)
	}
	if len(listResp.Tasks) != 1 {
		t.Errorf("list count = %d, want 1", len(listResp.Tasks))
	}
}

// TestPostgresTaskStoreCrossReplicaCancelContinue simulates follow-up
// and cancel operations from a different replica.
func TestPostgresTaskStoreCrossReplicaCancelContinue(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	taskID := "cross-cancel-" + suffix

	storeA, err := NewPostgresTaskStore(url)
	if err != nil {
		t.Fatalf("storeA: %v", err)
	}
	t.Cleanup(func() {
		storeA.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, taskID)
		_ = storeA.Close()
	})

	storeB, err := NewPostgresTaskStore(url)
	if err != nil {
		t.Fatalf("storeB: %v", err)
	}
	t.Cleanup(func() { _ = storeB.Close() })

	ctx := ctxForRoute("proj-y", "agent-y")

	// Create task on A.
	task := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-cc",
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}
	v1, err := storeA.Create(ctx, task)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Continue (update) from B.
	updatedTask := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-cc",
		Status:    a2a.TaskStatus{State: a2a.TaskStateWorking},
	}
	v2, err := storeB.Update(ctx, &taskstore.UpdateRequest{
		Task:        updatedTask,
		PrevVersion: v1,
	})
	if err != nil {
		t.Fatalf("Update from B: %v", err)
	}

	// Cancel from A (update to canceled state).
	cancelTask := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-cc",
		Status:    a2a.TaskStatus{State: a2a.TaskStateCanceled},
	}
	_, err = storeA.Update(ctx, &taskstore.UpdateRequest{
		Task:        cancelTask,
		PrevVersion: v2,
	})
	if err != nil {
		t.Fatalf("Cancel from A: %v", err)
	}

	// Verify from B.
	stored, _ := storeB.Get(ctx, a2a.TaskID(taskID))
	if stored.Task.Status.State != a2a.TaskStateCanceled {
		t.Errorf("state = %q, want %q", stored.Task.Status.State, a2a.TaskStateCanceled)
	}
}

// TestPostgresTaskStoreRouteIsolation verifies project/agent isolation.
func TestPostgresTaskStoreRouteIsolation(t *testing.T) {
	store := testPostgresTaskStore(t)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	taskID := "pg-iso-" + suffix

	t.Cleanup(func() {
		store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, taskID)
	})

	ctxA := ctxForRoute("proj-a", "agent-1")
	ctxB := ctxForRoute("proj-b", "agent-2")

	task := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}
	if _, err := store.Create(ctxA, task); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Different route cannot Get.
	_, err := store.Get(ctxB, a2a.TaskID(taskID))
	if !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Errorf("error = %v, want ErrTaskNotFound", err)
	}

	// Different route cannot Update.
	_, err = store.Update(ctxB, &taskstore.UpdateRequest{
		Task: &a2a.Task{
			ID:        a2a.TaskID(taskID),
			ContextID: "ctx-1",
			Status:    a2a.TaskStatus{State: a2a.TaskStateFailed},
		},
		PrevVersion: 1,
	})
	if !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Errorf("error = %v, want ErrTaskNotFound", err)
	}
}

// TestPostgresTaskStoreCallerIsolation verifies per-user isolation.
func TestPostgresTaskStoreCallerIsolation(t *testing.T) {
	store := testPostgresTaskStore(t)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	aliceTaskID := "pg-caller-iso-alice-" + suffix
	bobTaskID := "pg-caller-iso-bob-" + suffix
	ctxID := "ctx-caller-" + suffix

	t.Cleanup(func() {
		store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id IN ($1, $2)`, aliceTaskID, bobTaskID)
	})

	ctxAlice := ctxForRouteAndCaller("proj-a", "agent-1", "alice-id")
	ctxBob := ctxForRouteAndCaller("proj-a", "agent-1", "bob-id")

	// Alice creates a task.
	task := &a2a.Task{
		ID:        a2a.TaskID(aliceTaskID),
		ContextID: ctxID,
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}
	if _, err := store.Create(ctxAlice, task); err != nil {
		t.Fatalf("Create (Alice): %v", err)
	}

	// Alice can Get.
	stored, err := store.Get(ctxAlice, a2a.TaskID(aliceTaskID))
	if err != nil {
		t.Fatalf("Get (Alice): %v", err)
	}
	if stored.Task.ID != a2a.TaskID(aliceTaskID) {
		t.Errorf("task ID = %q, want %q", stored.Task.ID, aliceTaskID)
	}

	// Bob cannot Get.
	_, err = store.Get(ctxBob, a2a.TaskID(aliceTaskID))
	if !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Errorf("error = %v, want ErrTaskNotFound", err)
	}

	// Bob creates his own task.
	bobTask := &a2a.Task{
		ID:        a2a.TaskID(bobTaskID),
		ContextID: ctxID,
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}
	if _, err := store.Create(ctxBob, bobTask); err != nil {
		t.Fatalf("Create (Bob): %v", err)
	}

	// Alice's List should only return her task.
	listResp, err := store.List(ctxAlice, &a2a.ListTasksRequest{ContextID: ctxID})
	if err != nil {
		t.Fatalf("List (Alice): %v", err)
	}
	if len(listResp.Tasks) != 1 || listResp.Tasks[0].ID != a2a.TaskID(aliceTaskID) {
		var ids []string
		for _, tk := range listResp.Tasks {
			ids = append(ids, string(tk.ID))
		}
		t.Errorf("Alice's List = %v, want [%s]", ids, aliceTaskID)
	}

	// Bob's List should only return his task.
	listResp, err = store.List(ctxBob, &a2a.ListTasksRequest{ContextID: ctxID})
	if err != nil {
		t.Fatalf("List (Bob): %v", err)
	}
	if len(listResp.Tasks) != 1 || listResp.Tasks[0].ID != a2a.TaskID(bobTaskID) {
		var ids []string
		for _, tk := range listResp.Tasks {
			ids = append(ids, string(tk.ID))
		}
		t.Errorf("Bob's List = %v, want [%s]", ids, bobTaskID)
	}
}

// TestPostgresTaskStoreConcurrentCAS verifies that concurrent CAS updates
// allow exactly one winner.
func TestPostgresTaskStoreConcurrentCAS(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctx := ctxForRoute("proj-cas", "agent-cas")

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	taskID := "pg-conc-cas-" + suffix

	t.Cleanup(func() {
		store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, taskID)
	})

	task := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}
	v1, err := store.Create(ctx, task)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 5 goroutines race to update with the same version.
	const n = 5
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	casErrors := 0

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := store.Update(ctx, &taskstore.UpdateRequest{
				Task: &a2a.Task{
					ID:        a2a.TaskID(taskID),
					ContextID: "ctx-1",
					Status:    a2a.TaskStatus{State: a2a.TaskStateCompleted},
				},
				PrevVersion: v1,
			})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				winners++
			} else if errors.Is(err, taskstore.ErrConcurrentModification) {
				casErrors++
			} else {
				t.Errorf("goroutine %d: unexpected error: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	if winners != 1 {
		t.Errorf("CAS winners = %d, want 1", winners)
	}
	if casErrors != n-1 {
		t.Errorf("CAS errors = %d, want %d", casErrors, n-1)
	}
}

// TestPostgresTaskStoreRestartRecovery simulates replica restart:
// create tasks, close the store, reopen, and verify tasks persist.
func TestPostgresTaskStoreRestartRecovery(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	taskID := "restart-" + suffix

	// Phase 1: create task.
	store1, err := NewPostgresTaskStore(url)
	if err != nil {
		t.Fatalf("store1: %v", err)
	}

	ctx := ctxForRoute("proj-restart", "agent-restart")
	task := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-r",
		Status:    a2a.TaskStatus{State: a2a.TaskStateWorking},
		History: []*a2a.Message{
			a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Persisted message")),
		},
	}
	if _, err := store1.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}
	_ = store1.Close()

	// Phase 2: reopen (simulating restart) and verify.
	store2, err := NewPostgresTaskStore(url)
	if err != nil {
		t.Fatalf("store2: %v", err)
	}
	t.Cleanup(func() {
		// Scoped cleanup using the open store2 connection (store1 is closed).
		store2.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, taskID)
		_ = store2.Close()
	})

	stored, err := store2.Get(ctx, a2a.TaskID(taskID))
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if stored.Task.Status.State != a2a.TaskStateWorking {
		t.Errorf("state = %q, want %q", stored.Task.Status.State, a2a.TaskStateWorking)
	}
	if len(stored.Task.History) != 1 {
		t.Fatalf("history len = %d, want 1", len(stored.Task.History))
	}
}

// TestPostgresTaskStoreUpdateNonexistent verifies that updating a task
// that doesn't exist returns ErrTaskNotFound.
func TestPostgresTaskStoreUpdateNonexistent(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctx := ctxForRoute("proj-a", "agent-1")

	_, err := store.Update(ctx, &taskstore.UpdateRequest{
		Task: &a2a.Task{
			ID:        "nonexistent-pg",
			ContextID: "ctx-1",
			Status:    a2a.TaskStatus{State: a2a.TaskStateFailed},
		},
		PrevVersion: 1,
	})
	if !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Errorf("error = %v, want ErrTaskNotFound", err)
	}
}

// TestPostgresTaskStoreGetNonexistent verifies ErrTaskNotFound for missing tasks.
func TestPostgresTaskStoreGetNonexistent(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctx := ctxForRoute("proj-a", "agent-1")

	_, err := store.Get(ctx, "definitely-not-here")
	if !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Errorf("error = %v, want ErrTaskNotFound", err)
	}
}

// TestPostgresTaskStoreEmptyCallerRejected verifies fail-closed behavior
// when CallerIdentity is present but UserID is empty.
func TestPostgresTaskStoreEmptyCallerRejected(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctxEmpty := ctxForRouteAndCaller("proj-a", "agent-1", "")

	task := &a2a.Task{
		ID:        "pg-empty-uid",
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}
	_, err := store.Create(ctxEmpty, task)
	if err == nil {
		t.Fatal("expected error for empty UserID")
	}
	if !errors.Is(err, a2a.ErrUnauthenticated) {
		t.Errorf("error = %v, want ErrUnauthenticated in chain", err)
	}
}

// TestPostgresTaskStoreNoRouteRejected verifies that operations without
// route info are rejected.
func TestPostgresTaskStoreNoRouteRejected(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctx := context.Background()

	task := &a2a.Task{
		ID:        "pg-noroute",
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}
	_, err := store.Create(ctx, task)
	if err == nil {
		t.Fatal("expected error for missing route info")
	}
}

// TestPostgresTaskStoreListPagination verifies cursor-based pagination.
func TestPostgresTaskStoreListPagination(t *testing.T) {
	store := testPostgresTaskStore(t)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	ctxID := "ctx-page-" + suffix
	ctx := ctxForRoute("proj-page", "agent-page")

	var taskIDs []string
	// Create 5 tasks.
	for i := 0; i < 5; i++ {
		tid := fmt.Sprintf("pg-page-%d-%s", i, suffix)
		taskIDs = append(taskIDs, tid)
		task := &a2a.Task{
			ID:        a2a.TaskID(tid),
			ContextID: ctxID,
			Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
		}
		if _, err := store.Create(ctx, task); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}

	t.Cleanup(func() {
		for _, tid := range taskIDs {
			store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, tid)
		}
	})

	// List first page (2 items).
	resp1, err := store.List(ctx, &a2a.ListTasksRequest{
		ContextID: ctxID,
		PageSize:  2,
	})
	if err != nil {
		t.Fatalf("List page 1: %v", err)
	}
	if len(resp1.Tasks) != 2 {
		t.Fatalf("page 1 count = %d, want 2", len(resp1.Tasks))
	}
	if resp1.NextPageToken == "" {
		t.Fatal("expected NextPageToken for page 1")
	}
	if resp1.TotalSize != 5 {
		t.Errorf("total size = %d, want 5", resp1.TotalSize)
	}

	// List second page.
	resp2, err := store.List(ctx, &a2a.ListTasksRequest{
		ContextID: ctxID,
		PageSize:  2,
		PageToken: resp1.NextPageToken,
	})
	if err != nil {
		t.Fatalf("List page 2: %v", err)
	}
	if len(resp2.Tasks) != 2 {
		t.Fatalf("page 2 count = %d, want 2", len(resp2.Tasks))
	}

	// List third page (should have 1 item).
	resp3, err := store.List(ctx, &a2a.ListTasksRequest{
		ContextID: ctxID,
		PageSize:  2,
		PageToken: resp2.NextPageToken,
	})
	if err != nil {
		t.Fatalf("List page 3: %v", err)
	}
	if len(resp3.Tasks) != 1 {
		t.Fatalf("page 3 count = %d, want 1", len(resp3.Tasks))
	}
	if resp3.NextPageToken != "" {
		t.Errorf("expected empty NextPageToken for last page, got %q", resp3.NextPageToken)
	}
}

// TestPostgresTaskStoreHistoryPreservation verifies that task history
// and artifacts survive Create and Get roundtrips.
func TestPostgresTaskStoreHistoryPreservation(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctx := ctxForRoute("proj-hist", "agent-hist")

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	taskID := "pg-hist-" + suffix

	t.Cleanup(func() {
		store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, taskID)
	})

	task := &a2a.Task{
		ID:        a2a.TaskID(taskID),
		ContextID: "ctx-hist",
		Status:    a2a.TaskStatus{State: a2a.TaskStateCompleted},
		History: []*a2a.Message{
			a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Question 1")),
			a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("Answer 1")),
			a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Question 2")),
		},
		Artifacts: []*a2a.Artifact{
			{
				ID:    "art-1",
				Parts: a2a.ContentParts{a2a.NewTextPart("Artifact content")},
			},
		},
	}

	if _, err := store.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}

	stored, err := store.Get(ctx, a2a.TaskID(taskID))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if len(stored.Task.History) != 3 {
		t.Errorf("history len = %d, want 3", len(stored.Task.History))
	}
	if len(stored.Task.Artifacts) != 1 {
		t.Errorf("artifacts len = %d, want 1", len(stored.Task.Artifacts))
	}
}

// TestPostgresTaskStoreCanarySurvival verifies that scoped cleanup in other
// tests does not destroy unrelated rows (canary proof of test isolation).
func TestPostgresTaskStoreCanarySurvival(t *testing.T) {
	store := testPostgresTaskStore(t)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	canaryID := "canary-task-" + suffix
	testID := "non-canary-" + suffix

	ctx := ctxForRoute("proj-canary", "agent-canary")

	// Insert canary row.
	canary := &a2a.Task{
		ID:        a2a.TaskID(canaryID),
		ContextID: "ctx-canary",
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}
	if _, err := store.Create(ctx, canary); err != nil {
		t.Fatalf("Create canary: %v", err)
	}
	t.Cleanup(func() {
		store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, canaryID)
	})

	// Insert a separate test row and clean it up with scoped DELETE.
	testTask := &a2a.Task{
		ID:        a2a.TaskID(testID),
		ContextID: "ctx-canary",
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted},
	}
	if _, err := store.Create(ctx, testTask); err != nil {
		t.Fatalf("Create test task: %v", err)
	}

	// Scoped cleanup — only deletes testID, not canaryID.
	store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id = $1`, testID)

	// Canary must survive the scoped cleanup.
	stored, err := store.Get(ctx, a2a.TaskID(canaryID))
	if err != nil {
		t.Fatalf("Canary was destroyed by scoped cleanup! Get error: %v", err)
	}
	if stored.Task.ID != a2a.TaskID(canaryID) {
		t.Errorf("canary ID = %q, want %q", stored.Task.ID, canaryID)
	}
	t.Logf("Canary survived: %s (test row %s was cleaned up)", canaryID, testID)
}

// TestPostgresTaskStore_ReplyWaitLease verifies the shared same-caller
// reply-wait lease table (a2a_reply_waits) against real PostgreSQL: atomic
// acquire, NUL-byte key safety, holder-verified heartbeat/release, fail-closed
// input validation, and TTL expiration takeover.
func TestPostgresTaskStore_ReplyWaitLease(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctx := context.Background()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	key := replyWaitKey(nil, "admin-"+suffix, "agent-"+suffix)
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM a2a_reply_waits WHERE wait_key = $1`, hashReplyWaitKey(key))
	})

	// Fail closed on invalid arguments.
	if ok, err := store.AcquireReplyWait(ctx, "", "h1", "t1", time.Second); err == nil || ok {
		t.Fatalf("AcquireReplyWait empty key = (%v, %v), want (false, err)", ok, err)
	}
	if ok, err := store.AcquireReplyWait(ctx, key, "", "t1", time.Second); err == nil || ok {
		t.Fatalf("AcquireReplyWait empty holder = (%v, %v), want (false, err)", ok, err)
	}
	if ok, err := store.AcquireReplyWait(ctx, key, "h1", "t1", 0); err == nil || ok {
		t.Fatalf("AcquireReplyWait zero ttl = (%v, %v), want (false, err)", ok, err)
	}

	// Acquire succeeds for holder-1 and refuses holder-2 while unexpired.
	ok, err := store.AcquireReplyWait(ctx, key, "holder-1", "task-1", 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("AcquireReplyWait holder-1 = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = store.AcquireReplyWait(ctx, key, "holder-2", "task-2", 10*time.Second)
	if err != nil || ok {
		t.Fatalf("AcquireReplyWait holder-2 while active = (%v, %v), want (false, nil)", ok, err)
	}

	// Heartbeat succeeds for holder-1, fails for holder-2.
	if err := store.HeartbeatReplyWait(ctx, key, "holder-1", 10*time.Second); err != nil {
		t.Fatalf("HeartbeatReplyWait holder-1: %v", err)
	}
	if err := store.HeartbeatReplyWait(ctx, key, "holder-2", 10*time.Second); err == nil {
		t.Fatalf("HeartbeatReplyWait holder-2 succeeded, want error")
	}

	// Wrong-holder release must not release holder-1's lease.
	if err := store.ReleaseReplyWait(ctx, key, "holder-2"); err != nil {
		t.Fatalf("ReleaseReplyWait wrong holder: %v", err)
	}
	ok, err = store.AcquireReplyWait(ctx, key, "holder-2", "task-2", 10*time.Second)
	if err != nil || ok {
		t.Fatalf("AcquireReplyWait holder-2 after wrong-holder release = (%v, %v), want (false, nil)", ok, err)
	}

	// Force expiration and verify holder-2 can take over.
	if _, err := store.db.ExecContext(ctx, `UPDATE a2a_reply_waits SET expires_at = NOW() - interval '1 second' WHERE wait_key = $1`, hashReplyWaitKey(key)); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	ok, err = store.AcquireReplyWait(ctx, key, "holder-2", "task-2", 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("AcquireReplyWait holder-2 after expiry = (%v, %v), want (true, nil)", ok, err)
	}
	if err := store.HeartbeatReplyWait(ctx, key, "holder-1", 10*time.Second); err == nil {
		t.Fatalf("HeartbeatReplyWait stale holder-1 succeeded, want error")
	}

	// Proper release allows re-acquire.
	if err := store.ReleaseReplyWait(ctx, key, "holder-2"); err != nil {
		t.Fatalf("ReleaseReplyWait holder-2: %v", err)
	}
	ok, err = store.AcquireReplyWait(ctx, key, "holder-3", "task-3", 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("AcquireReplyWait holder-3 after release = (%v, %v), want (true, nil)", ok, err)
	}
}

// TestPostgresTaskStore_ReplyWaitExpiredHeartbeatFails verifies that an
// expired lease cannot be revived by HeartbeatReplyWait even if no other
// replica has taken it over yet.
func TestPostgresTaskStore_ReplyWaitExpiredHeartbeatFails(t *testing.T) {
	store := testPostgresTaskStore(t)
	ctx := context.Background()

	key := replyWaitKey(nil, fmt.Sprintf("exp-%d", time.Now().UnixNano()), "agent-exp")
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM a2a_reply_waits WHERE wait_key = $1`, hashReplyWaitKey(key))
	})

	ok, err := store.AcquireReplyWait(ctx, key, "holder-exp", "task-exp", time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("AcquireReplyWait = (%v, %v), want (true, nil)", ok, err)
	}
	time.Sleep(25 * time.Millisecond)
	if err := store.HeartbeatReplyWait(ctx, key, "holder-exp", time.Minute); err == nil {
		t.Fatal("expired lease revived by HeartbeatReplyWait")
	}
}

// TestPostgresTaskStore_ReplyWaitPurgeExpiredOnly verifies that
// PurgeTasksAndEvents deletes expired reply-wait leases while preserving live
// leases.
func TestPostgresTaskStore_ReplyWaitPurgeExpiredOnly(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping real Postgres test")
	}
	stateStore, err := state.NewPostgres(url)
	if err != nil {
		t.Fatalf("state.NewPostgres: %v", err)
	}
	defer func() { _ = stateStore.Close() }()
	store := testPostgresTaskStore(t)
	ctx := context.Background()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	live := replyWaitKey(nil, "live-"+suffix, "agent-purge")
	dead := replyWaitKey(nil, "dead-"+suffix, "agent-purge")
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM a2a_reply_waits WHERE wait_key IN ($1, $2)`, hashReplyWaitKey(live), hashReplyWaitKey(dead))
	})

	if ok, err := store.AcquireReplyWait(ctx, live, "h-live", "t-live", time.Minute); err != nil || !ok {
		t.Fatalf("live acquire = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := store.AcquireReplyWait(ctx, dead, "h-dead", "t-dead", time.Millisecond); err != nil || !ok {
		t.Fatalf("dead acquire = (%v, %v), want (true, nil)", ok, err)
	}
	time.Sleep(25 * time.Millisecond)
	if _, _, err := store.PurgeTasksAndEvents(ctx, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("PurgeTasksAndEvents: %v", err)
	}

	var n int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM a2a_reply_waits WHERE wait_key = $1`, hashReplyWaitKey(dead)).Scan(&n); err != nil {
		t.Fatalf("count dead: %v", err)
	}
	if n != 0 {
		t.Fatalf("expired reply-wait row was not purged (count=%d)", n)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM a2a_reply_waits WHERE wait_key = $1`, hashReplyWaitKey(live)).Scan(&n); err != nil {
		t.Fatalf("count live: %v", err)
	}
	if n != 1 {
		t.Fatalf("live reply-wait row was unexpectedly purged (count=%d)", n)
	}
}

// TestPostgresTaskStore_ReapStaleTasksReleasesReplyWait verifies that
// ReapStaleTasks atomically releases the reaped task's reply-wait lease without
// disturbing another active task's lease or a lease already taken over by a
// newer task.
func TestPostgresTaskStore_ReapStaleTasksReleasesReplyWait(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping real Postgres test")
	}
	stateStore, err := state.NewPostgres(url)
	if err != nil {
		t.Fatalf("state.NewPostgres: %v", err)
	}
	defer func() { _ = stateStore.Close() }()
	store := testPostgresTaskStore(t)
	ctx := context.Background()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	crashedID := "reap-rw-crashed-" + suffix
	activeID := "reap-rw-active-" + suffix
	stolenOldID := "reap-rw-stolen-old-" + suffix
	stolenNewID := "reap-rw-stolen-new-" + suffix
	crashedKey := replyWaitKey(nil, "admin-"+suffix, "agent-crashed")
	activeKey := replyWaitKey(nil, "admin-"+suffix, "agent-active")
	stolenKey := replyWaitKey(nil, "admin-"+suffix, "agent-stolen")

	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM a2a_reply_waits WHERE wait_key IN ($1, $2, $3)`,
			hashReplyWaitKey(crashedKey), hashReplyWaitKey(activeKey), hashReplyWaitKey(stolenKey))
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM a2a_task_events WHERE task_id IN ($1, $2, $3, $4)`,
			crashedID, activeID, stolenOldID, stolenNewID)
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id IN ($1, $2, $3, $4)`,
			crashedID, activeID, stolenOldID, stolenNewID)
	})

	ownerCtx := WithRouteInfo(ctx, RouteInfo{ProjectSlug: "proj-reap", AgentSlug: "agent-reap"})
	for _, id := range []string{crashedID, activeID, stolenOldID} {
		task := &a2a.Task{
			ID:        a2a.TaskID(id),
			ContextID: "ctx-" + id,
			Status:    a2a.TaskStatus{State: a2a.TaskStateWorking},
		}
		if _, err := store.Create(ownerCtx, task); err != nil {
			t.Fatalf("Create(%s): %v", id, err)
		}
		claimed, err := store.ClaimExecution(ctx, id, "replica-dead", 2*time.Minute)
		if err != nil || !claimed {
			t.Fatalf("ClaimExecution(%s) = (%v, %v), want (true, nil)", id, claimed, err)
		}
	}

	// Acquire reply-wait leases with long TTLs (120s) for all three keys.
	if ok, err := store.AcquireReplyWait(ctx, crashedKey, "h-crashed", crashedID, 2*time.Minute); err != nil || !ok {
		t.Fatalf("AcquireReplyWait crashed = (%v, %v)", ok, err)
	}
	if ok, err := store.AcquireReplyWait(ctx, activeKey, "h-active", activeID, 2*time.Minute); err != nil || !ok {
		t.Fatalf("AcquireReplyWait active = (%v, %v)", ok, err)
	}
	if ok, err := store.AcquireReplyWait(ctx, stolenKey, "h-old", stolenOldID, time.Millisecond); err != nil || !ok {
		t.Fatalf("AcquireReplyWait stolen-old = (%v, %v)", ok, err)
	}
	// Let stolenKey expire and be taken over by stolenNewID before stolenOldID is reaped.
	time.Sleep(25 * time.Millisecond)
	if ok, err := store.AcquireReplyWait(ctx, stolenKey, "h-new", stolenNewID, 2*time.Minute); err != nil || !ok {
		t.Fatalf("AcquireReplyWait stolen-new = (%v, %v)", ok, err)
	}

	// Make crashedID and stolenOldID stale while activeID stays fresh.
	if _, err := store.db.ExecContext(ctx,
		`UPDATE a2a_sdk_tasks SET exec_heartbeat = NOW() - interval '10 seconds' WHERE id IN ($1, $2)`,
		crashedID, stolenOldID,
	); err != nil {
		t.Fatalf("age heartbeats: %v", err)
	}

	reaped, err := store.ReapStaleTasks(ctx, 2*time.Second)
	if err != nil {
		t.Fatalf("ReapStaleTasks: %v", err)
	}
	if len(reaped) < 2 {
		t.Fatalf("ReapStaleTasks reaped %v, want at least crashedID and stolenOldID", reaped)
	}

	// crashedKey must now be immediately acquirable by a retry without waiting for TTL.
	if ok, err := store.AcquireReplyWait(ctx, crashedKey, "h-retry", "task-retry-"+suffix, 2*time.Minute); err != nil || !ok {
		t.Fatalf("AcquireReplyWait retry after reap = (%v, %v), want (true, nil)", ok, err)
	}
	// activeKey must still be held by activeID.
	if ok, err := store.AcquireReplyWait(ctx, activeKey, "h-intruder", "task-intruder-"+suffix, 2*time.Minute); err != nil || ok {
		t.Fatalf("AcquireReplyWait activeKey after unrelated reap = (%v, %v), want (false, nil)", ok, err)
	}
	// stolenKey must still be held by stolenNewID (reaping stolenOldID must not delete stolenNewID's lease).
	if ok, err := store.AcquireReplyWait(ctx, stolenKey, "h-intruder2", "task-intruder2-"+suffix, 2*time.Minute); err != nil || ok {
		t.Fatalf("AcquireReplyWait stolenKey after stale task reap = (%v, %v), want (false, nil)", ok, err)
	}
}

// TestPostgresTaskStore_CancelReleasesReplyWait verifies that canceling a task
// in PostgresTaskStore atomically releases that task's reply-wait lease while
// leaving unrelated tasks' leases intact.
func TestPostgresTaskStore_CancelReleasesReplyWait(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping real Postgres test")
	}
	stateStore, err := state.NewPostgres(url)
	if err != nil {
		t.Fatalf("state.NewPostgres: %v", err)
	}
	defer func() { _ = stateStore.Close() }()
	store := testPostgresTaskStore(t)
	ctx := context.Background()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	canceledID := "cancel-rw-task-" + suffix
	otherID := "cancel-rw-other-" + suffix
	canceledKey := replyWaitKey(nil, "admin-"+suffix, "agent-cancel")
	otherKey := replyWaitKey(nil, "admin-"+suffix, "agent-other")

	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM a2a_reply_waits WHERE wait_key IN ($1, $2)`,
			hashReplyWaitKey(canceledKey), hashReplyWaitKey(otherKey))
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM a2a_task_events WHERE task_id IN ($1, $2)`,
			canceledID, otherID)
		_, _ = store.db.ExecContext(context.Background(), `DELETE FROM a2a_sdk_tasks WHERE id IN ($1, $2)`,
			canceledID, otherID)
	})

	ownerCtx := WithRouteInfo(ctx, RouteInfo{ProjectSlug: "proj-cancel", AgentSlug: "agent-cancel"})
	task := &a2a.Task{
		ID:        a2a.TaskID(canceledID),
		ContextID: "ctx-" + canceledID,
		Status:    a2a.TaskStatus{State: a2a.TaskStateWorking},
	}
	ver, err := store.Create(ownerCtx, task)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if ok, err := store.AcquireReplyWait(ctx, canceledKey, "h-cancel", canceledID, 2*time.Minute); err != nil || !ok {
		t.Fatalf("AcquireReplyWait canceled = (%v, %v)", ok, err)
	}
	if ok, err := store.AcquireReplyWait(ctx, otherKey, "h-other", otherID, 2*time.Minute); err != nil || !ok {
		t.Fatalf("AcquireReplyWait other = (%v, %v)", ok, err)
	}

	task.Status.State = a2a.TaskStateCanceled
	if _, err := store.Update(ownerCtx, &taskstore.UpdateRequest{Task: task, PrevVersion: ver}); err != nil {
		t.Fatalf("Update(canceled): %v", err)
	}

	if ok, err := store.AcquireReplyWait(ctx, canceledKey, "h-retry", "task-retry-"+suffix, 2*time.Minute); err != nil || !ok {
		t.Fatalf("AcquireReplyWait after cancel = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := store.AcquireReplyWait(ctx, otherKey, "h-intruder", "task-intruder-"+suffix, 2*time.Minute); err != nil || ok {
		t.Fatalf("AcquireReplyWait unrelated key after cancel = (%v, %v), want (false, nil)", ok, err)
	}
}
