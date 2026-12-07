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
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/maintenanceoperation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/maintenanceoperationrun"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestMaintenanceStore(t *testing.T) *MaintenanceStore {
	t.Helper()
	client := enttest.NewClient(t)
	return NewMaintenanceStore(client)
}

func TestSeedMaintenanceOperations(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()

	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	ops, err := s.ListMaintenanceOperations(ctx)
	require.NoError(t, err)
	assert.Len(t, ops, len(defaultSeedOperations))

	// Every seeded op must have a valid Go-generated UUID id (not a randomblob).
	for _, op := range ops {
		_, err := uuid.Parse(op.ID)
		assert.NoError(t, err, "seeded op %q should have a valid UUID id", op.Key)
		assert.Equal(t, store.MaintenanceStatusPending, op.Status)
	}

	// Seeding is idempotent.
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	ops, err = s.ListMaintenanceOperations(ctx)
	require.NoError(t, err)
	assert.Len(t, ops, len(defaultSeedOperations))
}

// TestSeedMaintenanceOperations_PartialAndRepeated covers the upsert path
// (ptone/scion#366) and catalog text sync (ptone/scion#11157): a store that
// already holds some seed keys gets the missing ones, existing rows keep their
// identity and runtime state while their title and description sync to the
// current Go catalog, and repeated seeding never errors.
func TestSeedMaintenanceOperations_PartialAndRepeated(t *testing.T) {
	require.GreaterOrEqual(t, len(defaultSeedOperations), 2, "test needs at least two seed operations")
	s := newTestMaintenanceStore(t)
	ctx := context.Background()

	// Pre-create one seed key, already in a non-default state with stale text.
	first := defaultSeedOperations[0]
	require.NoError(t, s.client.MaintenanceOperation.Create().
		SetKey(first.Key).
		SetTitle("pre-existing title").
		SetDescription("pre-existing description").
		SetCategory(first.Category).
		SetStatus(store.MaintenanceStatusCompleted).
		Exec(ctx))
	before, err := s.GetMaintenanceOperation(ctx, first.Key)
	require.NoError(t, err)

	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	ops, err := s.ListMaintenanceOperations(ctx)
	require.NoError(t, err)
	assert.Len(t, ops, len(defaultSeedOperations), "every seed key exactly once")

	after, err := s.GetMaintenanceOperation(ctx, first.Key)
	require.NoError(t, err)
	assert.Equal(t, before.ID, after.ID, "existing row must not be replaced")
	assert.Equal(t, first.Title, after.Title, "existing row title must sync to current catalog")
	assert.Equal(t, first.Description, after.Description, "existing row description must sync to current catalog")
	assert.Equal(t, store.MaintenanceStatusCompleted, after.Status, "existing row's state must be preserved")
}

// TestSeedMaintenanceOperations_SyncsCatalogTextOnUpgrade verifies that an
// upgraded Hub carrying stale operation titles and descriptions receives the
// current Go catalog text on startup without modifying status, timestamps,
// actors, claims, results, metadata, or run history (ptone/scion#11157).
func TestSeedMaintenanceOperations_SyncsCatalogTextOnUpgrade(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()

	wantByKey := make(map[string]store.MaintenanceOperation, len(defaultSeedOperations))
	for _, op := range defaultSeedOperations {
		wantByKey[op.Key] = op
	}
	wantMigration, ok := wantByKey[ProjectStorageMigrateKey]
	require.True(t, ok, "catalog must contain %s", ProjectStorageMigrateKey)
	wantOp, ok := wantByKey["pull-images"]
	require.True(t, ok, "catalog must contain pull-images")

	startedAt := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
	completedAt := startedAt.Add(2 * time.Minute)

	require.NoError(t, s.client.MaintenanceOperation.Create().
		SetKey(wantMigration.Key).
		SetTitle("Stale Migration Title").
		SetDescription("Stale migration description from an older Hub release.").
		SetCategory(wantMigration.Category).
		SetStatus(store.MaintenanceStatusCompleted).
		SetStartedAt(startedAt).
		SetCompletedAt(completedAt).
		SetStartedBy("admin@example.com").
		SetClaimedByInstance("hub-prev").
		SetResult(`{"log":"moves=3"}`).
		SetMetadata(`{"version":1}`).
		Exec(ctx))

	require.NoError(t, s.client.MaintenanceOperation.Create().
		SetKey(wantOp.Key).
		SetTitle("Stale Operation Title").
		SetDescription("Stale operation description from an older Hub release.").
		SetCategory(wantOp.Category).
		SetStatus(store.MaintenanceStatusFailed).
		SetStartedAt(startedAt).
		SetCompletedAt(completedAt).
		SetStartedBy("ops@example.com").
		SetResult(`{"error":"registry unreachable"}`).
		Exec(ctx))

	run := &store.MaintenanceOperationRun{
		OperationKey: wantOp.Key,
		Status:       store.MaintenanceStatusFailed,
		StartedAt:    startedAt,
		CompletedAt:  &completedAt,
		StartedBy:    "ops@example.com",
		Result:       `{"error":"registry unreachable"}`,
		Log:          "pulling image...\nERROR: timeout\n",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, run))

	migBefore, err := s.GetMaintenanceOperation(ctx, wantMigration.Key)
	require.NoError(t, err)
	opBefore, err := s.GetMaintenanceOperation(ctx, wantOp.Key)
	require.NoError(t, err)

	// Simulate Hub startup after upgrade.
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	migAfter, err := s.GetMaintenanceOperation(ctx, wantMigration.Key)
	require.NoError(t, err)
	assert.Equal(t, wantMigration.Title, migAfter.Title)
	assert.Equal(t, wantMigration.Description, migAfter.Description)
	assert.Equal(t, migBefore.ID, migAfter.ID)
	assert.Equal(t, migBefore.Category, migAfter.Category)
	assert.Equal(t, store.MaintenanceStatusCompleted, migAfter.Status)
	require.NotNil(t, migAfter.StartedAt)
	require.NotNil(t, migAfter.CompletedAt)
	assert.True(t, startedAt.Equal(*migAfter.StartedAt))
	assert.True(t, completedAt.Equal(*migAfter.CompletedAt))
	assert.Equal(t, "admin@example.com", migAfter.StartedBy)
	assert.Equal(t, "hub-prev", migAfter.ClaimedByInstance)
	assert.Equal(t, `{"log":"moves=3"}`, migAfter.Result)
	assert.Equal(t, `{"version":1}`, migAfter.Metadata)

	opAfter, err := s.GetMaintenanceOperation(ctx, wantOp.Key)
	require.NoError(t, err)
	assert.Equal(t, wantOp.Title, opAfter.Title)
	assert.Equal(t, wantOp.Description, opAfter.Description)
	assert.Equal(t, opBefore.ID, opAfter.ID)
	assert.Equal(t, store.MaintenanceStatusFailed, opAfter.Status)
	assert.Equal(t, "ops@example.com", opAfter.StartedBy)
	assert.Equal(t, `{"error":"registry unreachable"}`, opAfter.Result)

	runs, err := s.ListMaintenanceRuns(ctx, wantOp.Key, 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, run.ID, runs[0].ID)
	assert.Equal(t, run.Log, runs[0].Log)

	// Re-seeding is idempotent and leaves everything unchanged.
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	migAgain, err := s.GetMaintenanceOperation(ctx, wantMigration.Key)
	require.NoError(t, err)
	assert.Equal(t, migAfter.Title, migAgain.Title)
	assert.Equal(t, migAfter.Description, migAgain.Description)
	assert.Equal(t, migAfter.Status, migAgain.Status)
}

// TestSeedMaintenanceOperations_ConcurrentOnEmptyStore: seeders that run at
// the same time on an empty store all succeed and every key ends up exactly
// once. In production Migrate's advisory lock serializes seeding on Postgres;
// this calls SeedMaintenanceOperations directly, outside that lock. On SQLite
// the test client serializes writes; on Postgres (make
// test-launch-store-postgres) the seeders really race into ON CONFLICT (key)
// DO NOTHING with fewer RETURNING rows than builders.
func TestSeedMaintenanceOperations_ConcurrentOnEmptyStore(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()

	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = s.SeedMaintenanceOperations(ctx)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		assert.NoError(t, err, "concurrent seeder %d", i)
	}

	ops, err := s.ListMaintenanceOperations(ctx)
	require.NoError(t, err)
	assert.Len(t, ops, len(defaultSeedOperations), "every seed key exactly once")
}

// TestSeedMaintenanceOperations_DoesNotMaskOtherConstraintErrors pins the
// behaviour change in ptone/scion#366: only a conflict on the seed key is
// skipped. The old code swallowed every ent constraint error, so a seed row
// rejected for any other reason silently went missing while seeding reported
// success. A hook forces one seed row onto an existing primary key, a
// constraint violation that is not the key conflict.
func TestSeedMaintenanceOperations_DoesNotMaskOtherConstraintErrors(t *testing.T) {
	require.GreaterOrEqual(t, len(defaultSeedOperations), 2, "test needs at least two seed operations")
	s := newTestMaintenanceStore(t)
	ctx := context.Background()

	existing, err := s.client.MaintenanceOperation.Create().
		SetKey("unrelated-existing-op").
		SetTitle("unrelated").
		SetCategory("operation").
		Save(ctx)
	require.NoError(t, err)

	target := defaultSeedOperations[1].Key
	s.client.MaintenanceOperation.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if mm, ok := m.(*ent.MaintenanceOperationMutation); ok && mm.Op().Is(ent.OpCreate) {
				if key, ok := mm.Key(); ok && key == target {
					mm.SetID(existing.ID)
				}
			}
			return next.Mutate(ctx, m)
		})
	})

	err = s.SeedMaintenanceOperations(ctx)
	require.Error(t, err, "a non-key constraint violation must not be reported as a successful seed")
	assert.True(t, ent.IsConstraintError(err), "want the underlying constraint error, got %v", err)
}

func TestGetMaintenanceOperationNotFound(t *testing.T) {
	s := newTestMaintenanceStore(t)
	_, err := s.GetMaintenanceOperation(context.Background(), "does-not-exist")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestUpdateMaintenanceOperation(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	startedAt := time.Now().UTC().Truncate(time.Second)
	op := &store.MaintenanceOperation{
		Key:       "pull-images",
		Status:    store.MaintenanceStatusRunning,
		StartedAt: &startedAt,
		StartedBy: "admin",
		Metadata:  `{"foo":"bar"}`,
	}
	require.NoError(t, s.UpdateMaintenanceOperation(ctx, op))

	got, err := s.GetMaintenanceOperation(ctx, "pull-images")
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, got.Status)
	assert.Equal(t, "admin", got.StartedBy)
	assert.Equal(t, `{"foo":"bar"}`, got.Metadata)
	require.NotNil(t, got.StartedAt)
}

func TestUpdateMaintenanceOperationNotFound(t *testing.T) {
	s := newTestMaintenanceStore(t)
	err := s.UpdateMaintenanceOperation(context.Background(), &store.MaintenanceOperation{
		Key:    "ghost",
		Status: store.MaintenanceStatusRunning,
	})
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestMaintenanceRunRMW(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	run := &store.MaintenanceOperationRun{
		ID:           uuid.NewString(),
		OperationKey: "pull-images",
		Status:       store.MaintenanceStatusRunning,
		StartedAt:    time.Now().UTC().Truncate(time.Second),
		StartedBy:    "admin",
		Log:          "starting",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, run))

	got, err := s.GetMaintenanceRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, got.Status)
	assert.Equal(t, "pull-images", got.OperationKey)

	// Read-modify-write to completed.
	completedAt := time.Now().UTC().Truncate(time.Second)
	run.Status = store.MaintenanceStatusCompleted
	run.CompletedAt = &completedAt
	run.Result = `{"ok":true}`
	run.Log = "starting\ndone"
	require.NoError(t, s.UpdateMaintenanceRun(ctx, run))

	got, err = s.GetMaintenanceRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusCompleted, got.Status)
	require.NotNil(t, got.CompletedAt)
	assert.Equal(t, `{"ok":true}`, got.Result)
	assert.Equal(t, "starting\ndone", got.Log)

	// List runs for the operation.
	runs, err := s.ListMaintenanceRuns(ctx, "pull-images", 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, run.ID, runs[0].ID)
}

func TestGetMaintenanceRunNotFound(t *testing.T) {
	s := newTestMaintenanceStore(t)
	_, err := s.GetMaintenanceRun(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestAbortRunningMaintenanceOps(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	// A running migration should be reset to pending.
	startedAt := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, s.UpdateMaintenanceOperation(ctx, &store.MaintenanceOperation{
		Key:       "secret-hub-id-migration",
		Status:    store.MaintenanceStatusRunning,
		StartedAt: &startedAt,
	}))

	// A running run should be marked failed.
	run := &store.MaintenanceOperationRun{
		ID:           uuid.NewString(),
		OperationKey: "pull-images",
		Status:       store.MaintenanceStatusRunning,
		StartedAt:    startedAt,
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, run))

	res, err := s.AbortRunningMaintenanceOps(ctx, "", store.DefaultHubInstanceStaleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.Runs)
	assert.Equal(t, int64(1), res.Migrations)

	gotRun, err := s.GetMaintenanceRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusFailed, gotRun.Status)
	require.NotNil(t, gotRun.CompletedAt)

	gotMig, err := s.GetMaintenanceOperation(ctx, "secret-hub-id-migration")
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusPending, gotMig.Status)
	assert.Nil(t, gotMig.StartedAt)
}

// createRunWithResult stores a run of pull-images with the given status and
// Result, and returns its ID.
func createRunWithResult(t *testing.T, s *MaintenanceStore, status, result string) string {
	t.Helper()
	run := &store.MaintenanceOperationRun{
		ID:           uuid.NewString(),
		OperationKey: "pull-images",
		Status:       status,
		StartedAt:    time.Now().UTC().Truncate(time.Second),
		Result:       result,
	}
	if status != store.MaintenanceStatusRunning {
		done := run.StartedAt.Add(time.Minute)
		run.CompletedAt = &done
	}
	require.NoError(t, s.CreateMaintenanceRun(context.Background(), run))
	return run.ID
}

// A running run whose Result is a JSON object keeps every key it recorded
// (values byte for byte) and gains the abort error and "aborted": true.
// Any other Result is replaced by the abort text, as before, and a run that
// is not running is left alone. Runs on SQLite, and on Postgres under
// -tags integration.
func TestAbortRunningMaintenanceOps_KeepsObjectResultKeys(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	const recorded = `{"rerunOf":"run-1","override":{"actorId":"u-1","findings":[{"code":"c"}]},"big":12345678901234567890,"error":"old"}`
	objectRun := createRunWithResult(t, s, store.MaintenanceStatusRunning, recorded)
	replaced := map[string]string{}
	for _, prev := range []string{"", "null", `["a"]`, `"text"`, "12", "{not json"} {
		replaced[createRunWithResult(t, s, store.MaintenanceStatusRunning, prev)] = prev
	}
	const doneResult = `{"commit":"abc"}`
	completedRun := createRunWithResult(t, s, store.MaintenanceStatusCompleted, doneResult)
	completedBefore, err := s.GetMaintenanceRun(ctx, completedRun)
	require.NoError(t, err)

	res, err := s.AbortRunningMaintenanceOps(ctx, "", store.DefaultHubInstanceStaleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(1+len(replaced)), res.Runs, "the count is the number of running runs updated")

	got, err := s.GetMaintenanceRun(ctx, objectRun)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusFailed, got.Status)
	require.NotNil(t, got.CompletedAt)
	var obj map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(got.Result), &obj), got.Result)
	var want map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(recorded), &want))
	for k, v := range want {
		if k == "error" {
			continue
		}
		assert.JSONEq(t, string(v), string(obj[k]), "key %q must be kept", k)
	}
	assert.Equal(t, "12345678901234567890", string(obj["big"]), "values are kept byte for byte")
	assert.Equal(t, `"`+abortText+`"`, string(obj["error"]))
	assert.Equal(t, "true", string(obj["aborted"]))
	assert.Len(t, obj, len(want)+1, "only error and aborted are added")

	for id, prev := range replaced {
		got, err := s.GetMaintenanceRun(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MaintenanceStatusFailed, got.Status, "Result %q", prev)
		assert.Equal(t, abortResult, got.Result, "a Result %q that is not a JSON object is replaced", prev)
	}

	completedAfter, err := s.GetMaintenanceRun(ctx, completedRun)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusCompleted, completedAfter.Status)
	assert.Equal(t, doneResult, completedAfter.Result)
	require.NotNil(t, completedAfter.CompletedAt)
	assert.True(t, completedBefore.CompletedAt.Equal(*completedAfter.CompletedAt))
}

// A run that finishes between the abort's read and its update is left as it
// finished: each update matches only a run that is still running, and the
// count includes only the updates that matched.
func TestAbortRunningMaintenanceOps_SkipsRunFinishedMeanwhile(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	racing := createRunWithResult(t, s, store.MaintenanceStatusRunning, `{"commit":"abc"}`)

	// Before the abort's first update runs, the run completes (as if its
	// executor wrote its final result at that moment).
	const finalResult = `{"commit":"abc","installed":true}`
	var once sync.Once
	s.client.MaintenanceOperationRun.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op().Is(ent.OpUpdate) {
				var finishErr error
				once.Do(func() {
					done := time.Now()
					finishErr = s.client.MaintenanceOperationRun.UpdateOneID(uuid.MustParse(racing)).
						SetStatus(store.MaintenanceStatusCompleted).
						SetCompletedAt(done).
						SetResult(finalResult).
						Exec(ctx)
				})
				if finishErr != nil {
					return nil, finishErr
				}
			}
			return next.Mutate(ctx, m)
		})
	})

	res, err := s.AbortRunningMaintenanceOps(ctx, "", store.DefaultHubInstanceStaleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(0), res.Runs)

	got, err := s.GetMaintenanceRun(ctx, racing)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusCompleted, got.Status)
	assert.Equal(t, finalResult, got.Result)
}

// A Result written to a run that is still running, between the abort's read
// and its update, is not overwritten: the update matches only the Result it
// read, so it misses, and the run is read again and aborted with the new
// Result. Runs on SQLite, and on Postgres under -tags integration.
func TestAbortRunningMaintenanceOps_KeepsResultWrittenMeanwhile(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	racing := createRunWithResult(t, s, store.MaintenanceStatusRunning, `{"commit":"abc"}`)

	// Before the abort's first update runs, the still-running run records a
	// new Result (as a checkpoint would); only the Result changes.
	const written = `{"commit":"abc","step":"2"}`
	var once sync.Once
	s.client.MaintenanceOperationRun.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op().Is(ent.OpUpdate) {
				var writeErr error
				once.Do(func() {
					writeErr = s.client.MaintenanceOperationRun.UpdateOneID(uuid.MustParse(racing)).
						SetResult(written).
						Exec(ctx)
				})
				if writeErr != nil {
					return nil, writeErr
				}
			}
			return next.Mutate(ctx, m)
		})
	})

	res, err := s.AbortRunningMaintenanceOps(ctx, "", store.DefaultHubInstanceStaleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.Runs)

	got, err := s.GetMaintenanceRun(ctx, racing)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusFailed, got.Status)
	var obj map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(got.Result), &obj), got.Result)
	assert.Equal(t, `"abc"`, string(obj["commit"]))
	assert.Equal(t, `"2"`, string(obj["step"]), "the Result written meanwhile is kept")
	assert.Equal(t, `"`+abortText+`"`, string(obj["error"]))
	assert.Equal(t, "true", string(obj["aborted"]))
	assert.Len(t, obj, 4)
}

// A run whose Result changes again after the abort's re-read is left running
// (both compare-and-swap updates miss, nothing is overwritten), not counted,
// and logged at Warn with its id only. Runs on SQLite, and on Postgres under
// -tags integration.
func TestAbortRunningMaintenanceOps_LeavesRunChangedTwice(t *testing.T) {
	var logs bytes.Buffer
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	racing := createRunWithResult(t, s, store.MaintenanceStatusRunning, `{"commit":"abc"}`)

	// Before each of the abort's first two updates, the still-running run
	// records a new Result, so both compare-and-swap updates miss.
	writes := []string{`{"commit":"abc","step":"2"}`, `{"commit":"abc","step":"3"}`}
	var mu sync.Mutex
	s.client.MaintenanceOperationRun.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op().Is(ent.OpUpdate) {
				mu.Lock()
				var w string
				if len(writes) > 0 {
					w, writes = writes[0], writes[1:]
				}
				mu.Unlock()
				if w != "" {
					if err := s.client.MaintenanceOperationRun.UpdateOneID(uuid.MustParse(racing)).SetResult(w).Exec(ctx); err != nil {
						return nil, err
					}
				}
			}
			return next.Mutate(ctx, m)
		})
	})

	res, err := s.AbortRunningMaintenanceOps(ctx, "", store.DefaultHubInstanceStaleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(0), res.Runs, "a run that changed twice is not counted")

	got, err := s.GetMaintenanceRun(ctx, racing)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, got.Status, "it is left for the next start")
	assert.Equal(t, `{"commit":"abc","step":"3"}`, got.Result, "the Result written last is kept")
	out := logs.String()
	assert.Contains(t, out, "level=WARN")
	assert.Contains(t, out, "maintenance run changed while being aborted")
	assert.Contains(t, out, "run_id="+racing)
	assert.NotContains(t, out, "step", "no Result value is logged")
	// Planted positive: the same check over a buffer that holds "step" fails.
	probe := &failProbe{}
	assert.NotContains(probe, out+"step", "step")
	assert.True(t, probe.failed, "the NotContains check catches a Result value in the log")
}

// failProbe is an assert.TestingT that records whether a check failed.
type failProbe struct{ failed bool }

func (p *failProbe) Errorf(string, ...interface{}) { p.failed = true }

// A running run with no Result (NULL in the column) and one with an empty
// Result are both aborted: the update's Result check matches either. Runs
// on SQLite, and on Postgres under -tags integration.
func TestAbortRunningMaintenanceOps_AbortsNullAndEmptyResult(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	nullRun := createRunWithResult(t, s, store.MaintenanceStatusRunning, "")
	emptyID := uuid.New()
	require.NoError(t, s.client.MaintenanceOperationRun.Create().
		SetID(emptyID).
		SetOperationKey("pull-images").
		SetStatus(store.MaintenanceStatusRunning).
		SetResult("").
		Exec(ctx))
	nulls, err := s.client.MaintenanceOperationRun.Query().
		Where(maintenanceoperationrun.IDEQ(uuid.MustParse(nullRun)), maintenanceoperationrun.ResultIsNil()).
		Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, nulls, "the first run's Result column is NULL")
	empties, err := s.client.MaintenanceOperationRun.Query().
		Where(maintenanceoperationrun.IDEQ(emptyID), maintenanceoperationrun.ResultEQ("")).
		Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, empties, "the second run's Result is the empty string")

	res, err := s.AbortRunningMaintenanceOps(ctx, "", store.DefaultHubInstanceStaleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(2), res.Runs)
	for _, id := range []string{nullRun, emptyID.String()} {
		got, err := s.GetMaintenanceRun(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MaintenanceStatusFailed, got.Status)
		assert.Equal(t, abortResult, got.Result)
	}
}

// seedPreDecodeSecretMigration stores the secret-hub-id-migration row as a
// release before the decoding migration seeded it, with status.
func seedPreDecodeSecretMigration(t *testing.T, s *MaintenanceStore, status string) {
	t.Helper()
	ctx := context.Background()
	c := s.client.MaintenanceOperation.Create().
		SetKey(SecretHubIDMigrationKey).
		SetTitle("Secret Hub ID Namespace Migration").
		SetDescription(SecretHubIDMigrationPreDecodeDescription).
		SetCategory(store.MaintenanceCategoryMigration).
		SetStatus(status)
	if status == store.MaintenanceStatusCompleted {
		now := time.Now().UTC()
		c = c.SetStartedAt(now).SetCompletedAt(now).
			SetStartedBy("admin@example.com").
			SetResult(`{"log":"Migration complete: 1 migrated, 0 skipped\n"}`)
	}
	require.NoError(t, c.Exec(ctx))
}

// TestSeedMaintenanceOperations_ReopensPreDecodeSecretMigrationOnce: a
// secret migration completed by a release that did not decode values is
// moved back to pending the first time this release seeds, and only then.
func TestSeedMaintenanceOperations_ReopensPreDecodeSecretMigrationOnce(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	seedPreDecodeSecretMigration(t, s, store.MaintenanceStatusCompleted)

	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	op, err := s.GetMaintenanceOperation(ctx, SecretHubIDMigrationKey)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusPending, op.Status)
	assert.Nil(t, op.StartedAt)
	assert.Nil(t, op.CompletedAt)
	assert.Empty(t, op.StartedBy, "the earlier run's starter must be cleared")
	assert.Empty(t, op.Result, "the earlier run's result must be cleared")
	assert.Equal(t, "Migrate Local Secrets to GCP Secret Manager", op.Title, "stale title must be synced to current catalog")
	assert.NotEqual(t, SecretHubIDMigrationPreDecodeDescription, op.Description, "the one-time marker must be replaced")

	// It completes again under this release; a later start leaves it alone.
	now := time.Now().UTC()
	op.Status = store.MaintenanceStatusCompleted
	op.StartedAt, op.CompletedAt = &now, &now
	require.NoError(t, s.UpdateMaintenanceOperation(ctx, op))
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	op, err = s.GetMaintenanceOperation(ctx, SecretHubIDMigrationKey)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusCompleted, op.Status, "a second start must not reopen it")
}

func TestIsPreDecodeSecretMigration(t *testing.T) {
	assert.False(t, IsPreDecodeSecretMigration(nil))
	assert.False(t, IsPreDecodeSecretMigration(&store.MaintenanceOperation{
		Key:         "other-migration",
		Description: SecretHubIDMigrationPreDecodeDescription,
	}))
	assert.True(t, IsPreDecodeSecretMigration(&store.MaintenanceOperation{
		Key:         SecretHubIDMigrationKey,
		Description: SecretHubIDMigrationPreDecodeDescription,
	}))
	assert.False(t, IsPreDecodeSecretMigration(&store.MaintenanceOperation{
		Key:         SecretHubIDMigrationKey,
		Description: "current post-decode description",
	}))
}

// TestSeedMaintenanceOperations_PreDecodeSecretMigrationNotCompleted: a
// pre-decode row that is not completed keeps its status and only gets the
// current description.
func TestSeedMaintenanceOperations_PreDecodeSecretMigrationNotCompleted(t *testing.T) {
	for _, status := range []string{store.MaintenanceStatusRunning, store.MaintenanceStatusFailed, store.MaintenanceStatusPending} {
		t.Run(status, func(t *testing.T) {
			s := newTestMaintenanceStore(t)
			ctx := context.Background()
			seedPreDecodeSecretMigration(t, s, status)

			require.NoError(t, s.SeedMaintenanceOperations(ctx))
			op, err := s.GetMaintenanceOperation(ctx, SecretHubIDMigrationKey)
			require.NoError(t, err)
			assert.Equal(t, status, op.Status)
			assert.NotEqual(t, SecretHubIDMigrationPreDecodeDescription, op.Description)
		})
	}
}

// TestSeedMaintenanceOperations_CurrentSecretMigrationNotReopened: a
// secret migration seeded and completed under this release is never
// reopened.
func TestSeedMaintenanceOperations_CurrentSecretMigrationNotReopened(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	now := time.Now().UTC()
	require.NoError(t, s.UpdateMaintenanceOperation(ctx, &store.MaintenanceOperation{
		Key: SecretHubIDMigrationKey, Status: store.MaintenanceStatusCompleted, StartedAt: &now, CompletedAt: &now,
	}))

	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	op, err := s.GetMaintenanceOperation(ctx, SecretHubIDMigrationKey)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusCompleted, op.Status)
}

// TestSeedMaintenanceOperations_PrunesRetiredOperationsOnUpgrade verifies that
// pre-existing rows seeded by older releases for retired maintenance
// operations are deleted when SeedMaintenanceOperations runs on startup,
// regardless of their prior status, while active operations remain intact.
func TestSeedMaintenanceOperations_PrunesRetiredOperationsOnUpgrade(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()

	// Seed current catalog first, then insert pre-existing rows for the retired
	// migrations across different statuses to simulate an upgraded database.
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	now := time.Now().UTC().Truncate(time.Microsecond)
	retiredFixtures := []struct {
		key    string
		status string
	}{
		{"applied-config-tz-cleanup", store.MaintenanceStatusPending},
		{"auto-expose-env-normalize", store.MaintenanceStatusCompleted},
		{"group-participant-mode-cleanup", store.MaintenanceStatusFailed},
	}
	for _, fx := range retiredFixtures {
		create := s.client.MaintenanceOperation.Create().
			SetKey(fx.key).
			SetTitle("Legacy " + fx.key).
			SetDescription("Pre-upgrade seeded description").
			SetCategory(store.MaintenanceCategoryMigration).
			SetStatus(fx.status)
		if fx.status != store.MaintenanceStatusPending {
			create = create.SetStartedAt(now).SetCompletedAt(now).SetStartedBy("admin@example.com")
		}
		_, err := create.Save(ctx)
		require.NoError(t, err)
	}

	// Simulate startup on the upgraded binary.
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	ops, err := s.ListMaintenanceOperations(ctx)
	require.NoError(t, err)
	assert.Len(t, ops, len(defaultSeedOperations))

	byKey := make(map[string]store.MaintenanceOperation, len(ops))
	for _, op := range ops {
		byKey[op.Key] = op
	}
	for _, fx := range retiredFixtures {
		_, present := byKey[fx.key]
		assert.False(t, present, "retired operation %q should not be listed", fx.key)
		_, gerr := s.GetMaintenanceOperation(ctx, fx.key)
		assert.ErrorIs(t, gerr, store.ErrNotFound, "retired operation %q should be deleted", fx.key)
	}
	for _, seed := range defaultSeedOperations {
		_, present := byKey[seed.Key]
		assert.True(t, present, "active operation %q should remain seeded", seed.Key)
	}

	// Re-running SeedMaintenanceOperations is idempotent.
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	ops, err = s.ListMaintenanceOperations(ctx)
	require.NoError(t, err)
	assert.Len(t, ops, len(defaultSeedOperations))
}

// TestSeedMaintenanceOperations_PrunesRetiredChatStarReconcile verifies that a
// pre-existing chat-star-reconcile row seeded by an older release is deleted by
// SeedMaintenanceOperations on startup, while active operations remain seeded.
func TestSeedMaintenanceOperations_PrunesRetiredChatStarReconcile(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()

	_, err := s.client.MaintenanceOperation.Create().
		SetKey("chat-star-reconcile").
		SetTitle("Starred Messages Reconciliation").
		SetDescription("Legacy seeded description").
		SetCategory(store.MaintenanceCategoryOperation).
		SetStatus(store.MaintenanceStatusPending).
		Save(ctx)
	require.NoError(t, err)

	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	ops, err := s.ListMaintenanceOperations(ctx)
	require.NoError(t, err)
	assert.Len(t, ops, len(defaultSeedOperations))

	_, err = s.GetMaintenanceOperation(ctx, "chat-star-reconcile")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Re-running SeedMaintenanceOperations is idempotent.
	require.NoError(t, s.SeedMaintenanceOperations(ctx))
	ops, err = s.ListMaintenanceOperations(ctx)
	require.NoError(t, err)
	assert.Len(t, ops, len(defaultSeedOperations))
}

func TestClaimMaintenanceOperationRunning(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	const key = SecretHubIDMigrationKey
	t1 := time.Now().UTC().Truncate(time.Microsecond)

	// Missing key returns ErrNotFound.
	err := s.ClaimMaintenanceOperationRunning(ctx, "no-such-op", "admin@example.com", "hub-1", t1, false)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Claiming a pending operation succeeds and records owner.
	require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, key, "admin@example.com", "hub-1", t1, false))
	got, err := s.GetMaintenanceOperation(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, got.Status)
	assert.Equal(t, "admin@example.com", got.StartedBy)
	assert.Equal(t, "hub-1", got.ClaimedByInstance)
	require.NotNil(t, got.StartedAt)

	// Claiming while already running returns ErrVersionConflict.
	err = s.ClaimMaintenanceOperationRunning(ctx, key, "other@example.com", "hub-2", t1.Add(time.Second), false)
	assert.ErrorIs(t, err, store.ErrVersionConflict)
	err = s.ClaimMaintenanceOperationRunning(ctx, key, "other@example.com", "hub-2", t1.Add(time.Second), true)
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Mark completed: allowCompleted=false rejects, allowCompleted=true succeeds.
	got.Status = store.MaintenanceStatusCompleted
	require.NoError(t, s.UpdateMaintenanceOperation(ctx, got))

	err = s.ClaimMaintenanceOperationRunning(ctx, key, "admin@example.com", "hub-1", t1.Add(2*time.Second), false)
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, key, "rerun@example.com", "hub-3", t1.Add(3*time.Second), true))
	got, err = s.GetMaintenanceOperation(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, got.Status)
	assert.Equal(t, "rerun@example.com", got.StartedBy)
	assert.Equal(t, "hub-3", got.ClaimedByInstance)
}

func TestClaimMaintenanceOperationRunning_ConcurrentOnlyOneWins(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	const key = SecretHubIDMigrationKey
	const workers = 6
	start := make(chan struct{})
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs[idx] = s.ClaimMaintenanceOperationRunning(ctx, key, "admin@example.com", "hub-worker", time.Now().UTC(), false)
		}(i)
	}
	close(start)
	wg.Wait()

	var wins, conflicts int
	for _, err := range errs {
		switch err {
		case nil:
			wins++
		case store.ErrVersionConflict:
			conflicts++
		default:
			t.Errorf("unexpected error from concurrent claim: %v", err)
		}
	}
	assert.Equal(t, 1, wins, "exactly one concurrent claim should win")
	assert.Equal(t, workers-1, conflicts, "all other concurrent claims should fail with ErrVersionConflict")
}

func TestFinishMaintenanceOperation_FencedByOwner(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	const key = SecretHubIDMigrationKey
	t1 := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, key, "admin@example.com", "hub-1", t1, false))

	// Wrong owner is rejected with ErrVersionConflict and leaves the claim intact.
	done := time.Now().UTC().Truncate(time.Microsecond)
	err := s.FinishMaintenanceOperation(ctx, &store.MaintenanceOperation{
		Key:         key,
		Status:      store.MaintenanceStatusCompleted,
		StartedBy:   "admin@example.com",
		StartedAt:   &t1,
		CompletedAt: &done,
		Result:      `{"from":"hub-2"}`,
		Metadata:    "{}",
	}, "hub-2")
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	got, err := s.GetMaintenanceOperation(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, got.Status)
	assert.Equal(t, "hub-1", got.ClaimedByInstance)

	// Correct owner succeeds and clears claimed_by_instance.
	require.NoError(t, s.FinishMaintenanceOperation(ctx, &store.MaintenanceOperation{
		Key:         key,
		Status:      store.MaintenanceStatusCompleted,
		StartedBy:   "admin@example.com",
		StartedAt:   &t1,
		CompletedAt: &done,
		Result:      `{"from":"hub-1"}`,
		Metadata:    "{}",
	}, "hub-1"))

	got, err = s.GetMaintenanceOperation(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusCompleted, got.Status)
	assert.Empty(t, got.ClaimedByInstance)
	assert.Equal(t, `{"from":"hub-1"}`, got.Result)

	// Re-finishing after already completed returns ErrVersionConflict.
	err = s.FinishMaintenanceOperation(ctx, got, "hub-1")
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Unknown key returns ErrNotFound.
	err = s.FinishMaintenanceOperation(ctx, &store.MaintenanceOperation{
		Key:      "no-such-op",
		Status:   store.MaintenanceStatusCompleted,
		Metadata: "{}",
	}, "hub-1")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestFinishMaintenanceRun_FencedByOwner(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	run := &store.MaintenanceOperationRun{
		OperationKey:      "pull-images",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin@example.com",
		ClaimedByInstance: "hub-1",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, run))

	got, err := s.GetMaintenanceRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, "hub-1", got.ClaimedByInstance)

	done := time.Now().UTC().Truncate(time.Microsecond)
	run.Status = store.MaintenanceStatusCompleted
	run.CompletedAt = &done
	run.Result = `{"ok":true}`

	// Wrong owner is rejected.
	err = s.FinishMaintenanceRun(ctx, run, "hub-2")
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Reclaim (abort) moves run to failed and clears owner; subsequent finish by hub-1 is rejected.
	res, err := s.AbortRunningMaintenanceOps(ctx, "hub-2", store.DefaultHubInstanceStaleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.Runs)

	err = s.FinishMaintenanceRun(ctx, run, "hub-1")
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	got, err = s.GetMaintenanceRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusFailed, got.Status)
	assert.Empty(t, got.ClaimedByInstance)

	// Fresh run finished by its owner succeeds and clears owner.
	run2 := &store.MaintenanceOperationRun{
		OperationKey:      "pull-images",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin@example.com",
		ClaimedByInstance: "hub-1",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, run2))
	run2.Status = store.MaintenanceStatusCompleted
	run2.CompletedAt = &done
	run2.Result = `{"ok":true}`
	require.NoError(t, s.FinishMaintenanceRun(ctx, run2, "hub-1"))

	got2, err := s.GetMaintenanceRun(ctx, run2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusCompleted, got2.Status)
	assert.Empty(t, got2.ClaimedByInstance)
}

func TestAbortRunningMaintenanceOps_Liveness(t *testing.T) {
	s := newTestMaintenanceStore(t)
	his := NewHubInstanceStore(s.client)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	const staleAfter = 45 * time.Second
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Register hub-live (live), hub-stopped (stopped_at set), hub-stale (last_seen > 45s).
	require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
		ID: "hub-live", Label: "live", Version: "v1", Status: "healthy",
	}))
	require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
		ID: "hub-stopped", Label: "stopped", Version: "v1", Status: "healthy",
	}))
	require.NoError(t, his.MarkHubInstanceStopped(ctx, "hub-stopped"))
	require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
		ID: "hub-stale", Label: "stale", Version: "v1", Status: "healthy",
	}))
	_, storeNow, err := his.ListHubInstances(ctx, time.Hour)
	require.NoError(t, err)
	require.NoError(t, s.client.HubInstance.UpdateOneID("hub-stale").
		SetLastSeen(storeNow.Add(-staleAfter-5*time.Second)).
		Exec(ctx))

	// Seed extra synthetic migration rows so we have 5 distinct migration
	// rows for all ownership cases.
	const missingMigrationKey = "test-migration-missing-owner"
	const staleMigrationKey = "test-migration-stale-owner"
	for _, key := range []string{missingMigrationKey, staleMigrationKey} {
		_, err = s.client.MaintenanceOperation.Create().
			SetKey(key).
			SetTitle("Test " + key).
			SetDescription("Synthetic migration for ownership test").
			SetCategory(store.MaintenanceCategoryMigration).
			SetStatus(store.MaintenanceStatusPending).
			Save(ctx)
		require.NoError(t, err)
	}

	// Seed running migrations for each owner state:
	// (a) live owner -> untouched
	require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, SecretHubIDMigrationKey, "admin", "hub-live", now, false))
	// (b1) missing owner row -> aborted
	require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, missingMigrationKey, "admin", "hub-missing", now, false))
	// (b2) stopped owner -> aborted
	require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, UTCTimestampNormalizeKey, "admin", "hub-stopped", now, false))
	// (b3) stale owner -> aborted
	require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, staleMigrationKey, "admin", "hub-stale", now, false))
	// (c) legacy "" owner while another instance (hub-live) is live -> untouched
	require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, ProjectStorageMigrateKey, "admin", "", now, false))

	// Also seed one running run owned by hub-live and one by hub-stale.
	liveRun := &store.MaintenanceOperationRun{
		OperationKey:      "pull-images",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin",
		ClaimedByInstance: "hub-live",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, liveRun))
	staleRun := &store.MaintenanceOperationRun{
		OperationKey:      "pull-images",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin",
		ClaimedByInstance: "hub-stale",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, staleRun))

	res, err := s.AbortRunningMaintenanceOps(ctx, "hub-sweeper", staleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.Runs)
	assert.Equal(t, int64(3), res.Migrations)
	assert.Equal(t, int64(1), res.SkippedRuns)
	assert.Equal(t, int64(2), res.SkippedMigrations)
	assert.Equal(t, []string{"(legacy)", "hub-live"}, res.LiveOwners)

	// (a) live owner untouched.
	opLive, err := s.GetMaintenanceOperation(ctx, SecretHubIDMigrationKey)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, opLive.Status)
	assert.Equal(t, "hub-live", opLive.ClaimedByInstance)

	gotLiveRun, err := s.GetMaintenanceRun(ctx, liveRun.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, gotLiveRun.Status)
	assert.Equal(t, "hub-live", gotLiveRun.ClaimedByInstance)

	// (b) missing, stopped, stale owners aborted and owner cleared.
	for _, key := range []string{missingMigrationKey, UTCTimestampNormalizeKey, staleMigrationKey} {
		op, gerr := s.GetMaintenanceOperation(ctx, key)
		require.NoError(t, gerr)
		assert.Equal(t, store.MaintenanceStatusPending, op.Status, "key %s should be reset to pending", key)
		assert.Empty(t, op.ClaimedByInstance, "key %s should clear claimed_by_instance", key)
	}
	gotStaleRun, err := s.GetMaintenanceRun(ctx, staleRun.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusFailed, gotStaleRun.Status)
	assert.Empty(t, gotStaleRun.ClaimedByInstance)

	// (c) legacy "" owner was skipped while hub-live was live.
	opLegacy, err := s.GetMaintenanceOperation(ctx, ProjectStorageMigrateKey)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, opLegacy.Status)

	// Now mark hub-live stopped so no other instance is live (even if hub-sweeper itself is live).
	require.NoError(t, his.MarkHubInstanceStopped(ctx, "hub-live"))
	require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
		ID: "hub-sweeper", Label: "sweeper", Version: "v1", Status: "healthy",
	}))

	res2, err := s.AbortRunningMaintenanceOps(ctx, "hub-sweeper", staleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res2.Runs)
	assert.Equal(t, int64(2), res2.Migrations) // hub-live's migration + legacy "" migration
	assert.Equal(t, int64(0), res2.SkippedRuns)
	assert.Equal(t, int64(0), res2.SkippedMigrations)

	opLegacy, err = s.GetMaintenanceOperation(ctx, ProjectStorageMigrateKey)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusPending, opLegacy.Status)
	assert.Empty(t, opLegacy.ClaimedByInstance)
}

func TestAbortRunningMaintenanceOps_SkipsMigrationReclaimedMeanwhile(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	const key = SecretHubIDMigrationKey
	now := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, key, "admin", "hub-dead", now, false))

	// Between the sweep's read of "hub-dead" and its conditional update, a live
	// hub replaces the claim with owner "hub-live".
	var swapped atomic.Bool
	s.client.MaintenanceOperation.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op().Is(ent.OpUpdate) && swapped.CompareAndSwap(false, true) {
				if _, swapErr := s.client.MaintenanceOperation.Update().
					Where(maintenanceoperation.KeyEQ(key)).
					SetClaimedByInstance("hub-live").
					Save(ctx); swapErr != nil {
					return nil, swapErr
				}
			}
			return next.Mutate(ctx, m)
		})
	})

	res, err := s.AbortRunningMaintenanceOps(ctx, "hub-sweeper", store.DefaultHubInstanceStaleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(0), res.Migrations, "claim replaced between read and update must not be aborted")

	got, err := s.GetMaintenanceOperation(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, got.Status)
	assert.Equal(t, "hub-live", got.ClaimedByInstance)
}

func TestFinishMaintenanceRun_RestartingFencedByOwner(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	run := &store.MaintenanceOperationRun{
		OperationKey:      "update-binary",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin@example.com",
		ClaimedByInstance: "hub-1",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, run))

	// Transition to restarting (as markRunRestartingWithResult does); owner is preserved.
	run.Status = store.MaintenanceStatusRestarting
	run.Result = `{"from":"v1","to":"v2"}`
	require.NoError(t, s.UpdateMaintenanceRun(ctx, run))

	got, err := s.GetMaintenanceRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRestarting, got.Status)
	assert.Equal(t, "hub-1", got.ClaimedByInstance)

	// Non-owner cannot finish a restarting run.
	done := time.Now().UTC().Truncate(time.Microsecond)
	run.Status = store.MaintenanceStatusFailed
	run.CompletedAt = &done
	run.Result = `{"error":"restart failed"}`
	err = s.FinishMaintenanceRun(ctx, run, "hub-2")
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	got, err = s.GetMaintenanceRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRestarting, got.Status)
	assert.Equal(t, "hub-1", got.ClaimedByInstance)

	// Owner can settle its restarting run when the restart fails, clearing owner.
	require.NoError(t, s.FinishMaintenanceRun(ctx, run, "hub-1"))

	got, err = s.GetMaintenanceRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusFailed, got.Status)
	assert.Empty(t, got.ClaimedByInstance)
	assert.Equal(t, `{"error":"restart failed"}`, got.Result)
}

func TestAbortRunningMaintenanceOps_SelfOwnerAlwaysLive(t *testing.T) {
	s := newTestMaintenanceStore(t)
	his := NewHubInstanceStore(s.client)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	const staleAfter = 45 * time.Second
	const key = SecretHubIDMigrationKey
	now := time.Now().UTC().Truncate(time.Microsecond)

	require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, key, "admin", "hub-self", now, false))
	run := &store.MaintenanceOperationRun{
		OperationKey:      "pull-images",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin",
		ClaimedByInstance: "hub-self",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, run))

	// Case 1: hub-self has no hub_instances row yet (e.g. scheduler tick 0).
	res, err := s.AbortRunningMaintenanceOps(ctx, "hub-self", staleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(0), res.Migrations)
	assert.Equal(t, int64(0), res.Runs)
	assert.Equal(t, int64(1), res.SkippedMigrations)
	assert.Equal(t, int64(1), res.SkippedRuns)

	// Case 2: hub-self's own hub_instances row is stale (> 45s).
	require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
		ID: "hub-self", Label: "self", Version: "v1", Status: "healthy",
	}))
	_, storeNow, err := his.ListHubInstances(ctx, time.Hour)
	require.NoError(t, err)
	require.NoError(t, s.client.HubInstance.UpdateOneID("hub-self").
		SetLastSeen(storeNow.Add(-staleAfter-10*time.Second)).
		Exec(ctx))

	res2, err := s.AbortRunningMaintenanceOps(ctx, "hub-self", staleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(0), res2.Migrations)
	assert.Equal(t, int64(0), res2.Runs)
	assert.Equal(t, int64(1), res2.SkippedMigrations)
	assert.Equal(t, int64(1), res2.SkippedRuns)

	op, err := s.GetMaintenanceOperation(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRunning, op.Status)
	assert.Equal(t, "hub-self", op.ClaimedByInstance)

	// Case 3: another hub sweeping while hub-self is stale aborts both.
	res3, err := s.AbortRunningMaintenanceOps(ctx, "hub-other", staleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res3.Migrations)
	assert.Equal(t, int64(1), res3.Runs)
}

func TestUpdateRunningMaintenanceRun_FencedAfterReap(t *testing.T) {
	s := newTestMaintenanceStore(t)
	his := NewHubInstanceStore(s.client)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	const staleAfter = 45 * time.Second

	require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
		ID: "hub-a", Label: "a", Version: "v1", Status: "healthy",
	}))
	require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
		ID: "hub-b", Label: "b", Version: "v1", Status: "healthy",
	}))

	run := &store.MaintenanceOperationRun{
		OperationKey:      "rebuild-server",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin@example.com",
		ClaimedByInstance: "hub-a",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, run))

	// While hub-a owns the running run, checkpoint succeeds and preserves owner/status.
	run.Result = `{"step":"preflight"}`
	run.Log = "step 1"
	require.NoError(t, s.UpdateRunningMaintenanceRun(ctx, run, "hub-a"))

	// Wrong owner is rejected.
	err := s.UpdateRunningMaintenanceRun(ctx, run, "hub-b")
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// hub-a goes stale and hub-b reaps the run.
	_, storeNow, err := his.ListHubInstances(ctx, time.Hour)
	require.NoError(t, err)
	require.NoError(t, s.client.HubInstance.UpdateOneID("hub-a").
		SetLastSeen(storeNow.Add(-staleAfter-10*time.Second)).
		Exec(ctx))

	res, err := s.AbortRunningMaintenanceOps(ctx, "hub-b", staleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.Runs)

	// Stale hub-a tries a checkpoint write -> rejected, must NOT resurrect as running with owner "".
	run.Result = `{"step":"build"}`
	run.Log = "step 2"
	err = s.UpdateRunningMaintenanceRun(ctx, run, "hub-a")
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	got, err := s.GetMaintenanceRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusFailed, got.Status)
	assert.Empty(t, got.ClaimedByInstance)

	// Even after hub-a heartbeats again, further sweeps see no wedged legacy-live run.
	require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
		ID: "hub-a", Label: "a", Version: "v1", Status: "healthy",
	}))
	res2, err := s.AbortRunningMaintenanceOps(ctx, "hub-b", staleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(0), res2.Runs)
	assert.Equal(t, int64(0), res2.SkippedRuns)
}

func TestMarkMaintenanceRunRestarting_FencedByOwner(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	run := &store.MaintenanceOperationRun{
		OperationKey:      "update-binary",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin@example.com",
		ClaimedByInstance: "hub-1",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, run))

	// Wrong owner is rejected.
	run.Result = `{"from":"v1","to":"v2"}`
	run.Log = "installed"
	err := s.MarkMaintenanceRunRestarting(ctx, run, "hub-2")
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Owner transitions running -> restarting and preserves claimed_by_instance.
	require.NoError(t, s.MarkMaintenanceRunRestarting(ctx, run, "hub-1"))
	got, err := s.GetMaintenanceRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusRestarting, got.Status)
	assert.Equal(t, "hub-1", got.ClaimedByInstance)
	assert.Equal(t, `{"from":"v1","to":"v2"}`, got.Result)

	// Reaped run (failed, owner cleared) cannot be transitioned to restarting.
	run2 := &store.MaintenanceOperationRun{
		OperationKey:      "update-binary",
		Status:            store.MaintenanceStatusRunning,
		StartedBy:         "admin@example.com",
		ClaimedByInstance: "hub-1",
	}
	require.NoError(t, s.CreateMaintenanceRun(ctx, run2))
	res, err := s.AbortRunningMaintenanceOps(ctx, "hub-2", store.DefaultHubInstanceStaleAfter)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.Runs)

	err = s.MarkMaintenanceRunRestarting(ctx, run2, "hub-1")
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	got2, err := s.GetMaintenanceRun(ctx, run2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusFailed, got2.Status)
	assert.Empty(t, got2.ClaimedByInstance)
}

func TestAbortRunningMaintenanceOps_EmptyOwnerCapabilityToken(t *testing.T) {
	s := newTestMaintenanceStore(t)
	his := NewHubInstanceStore(s.client)
	ctx := context.Background()
	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	const staleAfter = 45 * time.Second
	now := time.Now().UTC().Truncate(time.Microsecond)
	newStats := json.RawMessage(`{"features":["async_start_v1","` + api.HubInstanceFeatureMaintenanceClaimOwnerV1 + `"]}`)
	oldStats := json.RawMessage(`{"features":["async_start_v1"]}`)

	// (a) Two live instances, both advertising maintenance_claim_owner_v1, with
	// a ""-owner running migration and run: a sweep by either aborts both.
	t.Run("two live new instances abort empty-owner rows", func(t *testing.T) {
		require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
			ID: "hub-new-1", Label: "new-1", Version: "v2", Status: "healthy", Stats: newStats,
		}))
		require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
			ID: "hub-new-2", Label: "new-2", Version: "v2", Status: "healthy", Stats: newStats,
		}))

		require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, SecretHubIDMigrationKey, "admin", "", now, false))
		run := &store.MaintenanceOperationRun{
			OperationKey: "pull-images",
			Status:       store.MaintenanceStatusRunning,
			StartedBy:    "admin",
		}
		require.NoError(t, s.CreateMaintenanceRun(ctx, run))

		res, err := s.AbortRunningMaintenanceOps(ctx, "hub-new-1", staleAfter)
		require.NoError(t, err)
		assert.Equal(t, int64(1), res.Migrations)
		assert.Equal(t, int64(1), res.Runs)
		assert.Equal(t, int64(0), res.SkippedMigrations)
		assert.Equal(t, int64(0), res.SkippedRuns)

		op, err := s.GetMaintenanceOperation(ctx, SecretHubIDMigrationKey)
		require.NoError(t, err)
		assert.Equal(t, store.MaintenanceStatusPending, op.Status)
		gotRun, err := s.GetMaintenanceRun(ctx, run.ID)
		require.NoError(t, err)
		assert.Equal(t, store.MaintenanceStatusFailed, gotRun.Status)
	})

	// (b) Another live instance without the token (or with unparseable stats):
	// "" rows are skipped; once that instance is stopped or stale, the next
	// sweep aborts them.
	t.Run("live old instance or unparseable stats skips empty-owner until stopped or stale", func(t *testing.T) {
		require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
			ID: "hub-old", Label: "old", Version: "v1", Status: "healthy", Stats: oldStats,
		}))
		require.NoError(t, s.ClaimMaintenanceOperationRunning(ctx, UTCTimestampNormalizeKey, "admin", "", now, false))
		run := &store.MaintenanceOperationRun{
			OperationKey: "pull-images",
			Status:       store.MaintenanceStatusRunning,
			StartedBy:    "admin",
		}
		require.NoError(t, s.CreateMaintenanceRun(ctx, run))

		// Skipped while hub-old is live without the token.
		res, err := s.AbortRunningMaintenanceOps(ctx, "hub-new-1", staleAfter)
		require.NoError(t, err)
		assert.Equal(t, int64(0), res.Migrations)
		assert.Equal(t, int64(0), res.Runs)
		assert.Equal(t, int64(1), res.SkippedMigrations)
		assert.Equal(t, int64(1), res.SkippedRuns)

		// Stop hub-old, add hub-corrupt with stats that fail HubInstanceStats decode: still skipped.
		assert.False(t, hubInstanceHasFeature(json.RawMessage("not-valid-json{"), api.HubInstanceFeatureMaintenanceClaimOwnerV1))
		require.NoError(t, his.MarkHubInstanceStopped(ctx, "hub-old"))
		require.NoError(t, his.UpsertHubInstance(ctx, store.HubInstance{
			ID: "hub-corrupt", Label: "corrupt", Version: "v1", Status: "healthy",
		}))
		require.NoError(t, s.client.HubInstance.UpdateOneID("hub-corrupt").
			SetStats(json.RawMessage(`{"features":123}`)).
			Exec(ctx))

		res2, err := s.AbortRunningMaintenanceOps(ctx, "hub-new-1", staleAfter)
		require.NoError(t, err)
		assert.Equal(t, int64(0), res2.Migrations)
		assert.Equal(t, int64(0), res2.Runs)
		assert.Equal(t, int64(1), res2.SkippedMigrations)
		assert.Equal(t, int64(1), res2.SkippedRuns)

		// Backdate hub-corrupt past staleAfter -> next sweep aborts both "" rows
		// even though hub-new-2 is still live with the token.
		_, storeNow, err := his.ListHubInstances(ctx, time.Hour)
		require.NoError(t, err)
		require.NoError(t, s.client.HubInstance.UpdateOneID("hub-corrupt").
			SetLastSeen(storeNow.Add(-staleAfter-10*time.Second)).
			Exec(ctx))

		res3, err := s.AbortRunningMaintenanceOps(ctx, "hub-new-1", staleAfter)
		require.NoError(t, err)
		assert.Equal(t, int64(1), res3.Migrations)
		assert.Equal(t, int64(1), res3.Runs)
		assert.Equal(t, int64(0), res3.SkippedMigrations)
		assert.Equal(t, int64(0), res3.SkippedRuns)
	})
}

func TestSeedMaintenanceOperations_PrunesRetiredKeysPreservesUnknownKeys(t *testing.T) {
	s := newTestMaintenanceStore(t)
	ctx := context.Background()

	// Simulate an upgraded hub that already has the retired
	// "applied-config-env-cleanup" row as well as a custom/future-release row
	// not present in defaultSeedOperations.
	require.NoError(t, s.client.MaintenanceOperation.Create().
		SetKey("applied-config-env-cleanup").
		SetTitle("Applied Config Env Cleanup").
		SetDescription("Legacy manual migration row").
		SetCategory(store.MaintenanceCategoryMigration).
		SetStatus(store.MaintenanceStatusCompleted).
		Exec(ctx))
	require.NoError(t, s.client.MaintenanceOperation.Create().
		SetKey("future-release-migration").
		SetTitle("Future Release Migration").
		SetDescription("Row added by a newer replica during HA rolling upgrade").
		SetCategory(store.MaintenanceCategoryMigration).
		SetStatus(store.MaintenanceStatusPending).
		Exec(ctx))

	require.NoError(t, s.SeedMaintenanceOperations(ctx))

	// Retired key must be deleted.
	_, err := s.GetMaintenanceOperation(ctx, "applied-config-env-cleanup")
	assert.ErrorIs(t, err, store.ErrNotFound, "retired key must be pruned by SeedMaintenanceOperations")

	// Unknown / newer-release key not in defaultSeedOperations must be
	// preserved (confirming explicit KeyIn pruning rather than KeyNotIn).
	future, err := s.GetMaintenanceOperation(ctx, "future-release-migration")
	require.NoError(t, err, "non-retired keys outside defaultSeedOperations must be preserved")
	assert.Equal(t, "Future Release Migration", future.Title)

	// Built-in non-retired keys must still be present.
	seeded, err := s.GetMaintenanceOperation(ctx, SecretHubIDMigrationKey)
	require.NoError(t, err)
	assert.Equal(t, store.MaintenanceStatusPending, seeded.Status)
}
