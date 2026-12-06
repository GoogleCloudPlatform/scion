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

package secret

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// gateSMClient blocks the first AddSecretVersion call on targetPath until
// release is closed, signaling entered when the call arrives. Subsequent calls
// pass straight through.
type gateSMClient struct {
	*faultSMClient
	targetPath string
	once       sync.Once
	entered    chan struct{}
	release    chan struct{}
}

func newGateSMClient(base *faultSMClient, targetPath string) *gateSMClient {
	return &gateSMClient{
		faultSMClient: base,
		targetPath:    targetPath,
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
}

func (g *gateSMClient) AddSecretVersion(ctx context.Context, req *smpb.AddSecretVersionRequest) (*smpb.SecretVersion, error) {
	if req.Parent == g.targetPath {
		g.once.Do(func() {
			close(g.entered)
			<-g.release
		})
	}
	return g.faultSMClient.AddSecretVersion(ctx, req)
}

// fakeAdvisoryLockerStore wraps a store.Store with a shared in-memory
// store.AdvisoryLocker to simulate multi-replica PostgreSQL advisory locking
// across separate GCPBackend instances.
type fakeAdvisoryLockerStore struct {
	store.Store
	locker *sharedFakeAdvisoryLocker
}

type advisoryObjKey struct {
	classID store.AdvisoryLockKey
	objID   int32
}

type sharedFakeAdvisoryLocker struct {
	mu   sync.Mutex
	held map[advisoryObjKey]bool
}

func newSharedFakeAdvisoryLocker() *sharedFakeAdvisoryLocker {
	return &sharedFakeAdvisoryLocker{
		held: make(map[advisoryObjKey]bool),
	}
}

func (l *sharedFakeAdvisoryLocker) TryAdvisoryLock(_ context.Context, _ store.AdvisoryLockKey) (bool, func() error, error) {
	return true, func() error { return nil }, nil
}

func (l *sharedFakeAdvisoryLocker) TryAdvisoryLockObject(_ context.Context, classID store.AdvisoryLockKey, objID int32) (bool, func() error, error) {
	k := advisoryObjKey{classID: classID, objID: objID}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[k] {
		return false, func() error { return nil }, nil
	}
	l.held[k] = true
	var releaseOnce sync.Once
	return true, func() error {
		releaseOnce.Do(func() {
			l.mu.Lock()
			delete(l.held, k)
			l.mu.Unlock()
		})
		return nil
	}, nil
}

func (s *fakeAdvisoryLockerStore) TryAdvisoryLock(ctx context.Context, key store.AdvisoryLockKey) (bool, func() error, error) {
	return s.locker.TryAdvisoryLock(ctx, key)
}

func (s *fakeAdvisoryLockerStore) TryAdvisoryLockObject(ctx context.Context, classID store.AdvisoryLockKey, objID int32) (bool, func() error, error) {
	return s.locker.TryAdvisoryLockObject(ctx, classID, objID)
}

var _ store.AdvisoryLocker = (*fakeAdvisoryLockerStore)(nil)

// TestMigrateLocalToGCP_LiveSetSerializesBehindMigrateRow holds migrateRow
// inside AddSecretVersion while a concurrent live GCPBackend.Set(new) runs on
// the same backend. The per-secret lock must block Set until migration finishes
// its read -> SM write -> verify -> DB CAS critical section, after which Set
// writes new cleanly on top so SM versions/latest == new.
func TestMigrateLocalToGCP_LiveSetSerializesBehindMigrateRow(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain = "old-lock-mig-val", "new-lock-mig-val"
	rawOld := f.seed(t, "LOCK_MIG_KEY", oldPlain)

	target := f.path("LOCK_MIG_KEY", store.ScopeUser, migScopeID)
	gate := newGateSMClient(f.sm, target)
	f.gcp = NewGCPBackendWithClient(f.st, gate, "test-project", "test-hub-id")

	migDone := make(chan struct{})
	var report MigrationReport
	var logStr string
	var migErr error
	go func() {
		defer close(migDone)
		var buf bytes.Buffer
		report, migErr = MigrateLocalToGCP(context.Background(), f.st, f.cipher, f.gcp, false, &buf)
		logStr = buf.String()
	}()

	<-gate.entered

	setDone := make(chan error, 1)
	go func() {
		_, _, err := f.gcp.Set(context.Background(), &SetSecretInput{
			Name: "LOCK_MIG_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
			Scope: store.ScopeUser, ScopeID: migScopeID,
		})
		setDone <- err
	}()

	// Live Set must remain blocked while migration holds the per-secret lock.
	select {
	case err := <-setDone:
		t.Fatalf("live Set completed while migration held the lock (err=%v)", err)
	case <-time.After(60 * time.Millisecond):
	}

	close(gate.release)
	<-migDone
	if err := <-setDone; err != nil {
		t.Fatalf("live Set failed: %v", err)
	}
	if migErr != nil {
		t.Fatalf("MigrateLocalToGCP: %v", migErr)
	}
	if report.Migrated != 1 || report.Unverified != 0 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 1 migrated, 0 unverified, 0 failed", report)
	}
	if got, ok := f.smValue("LOCK_MIG_KEY"); !ok || got != newPlain {
		t.Fatalf("SM /versions/latest = (%q, %v), want (%q, true)", got, ok, newPlain)
	}
	row, err := f.st.GetSecret(context.Background(), "LOCK_MIG_KEY", store.ScopeUser, migScopeID)
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	if row.SecretRef == "" || row.EncryptedValue != "" {
		t.Fatalf("DB row = {ref:%q, encLen:%d}, want ref set and local value cleared", row.SecretRef, len(row.EncryptedValue))
	}
	assertNoLeak(t, report, migErr, logStr, oldPlain, newPlain, rawOld)

	// Re-run verifies newPlain without overwriting it.
	f.gcp = NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
	report, logStr, migErr = f.run(t, false)
	if migErr != nil || report.Verified != 1 || report.Unverified != 0 {
		t.Fatalf("re-run: report=%+v err=%v, want 1 verified", report, migErr)
	}
	if got, ok := f.smValue("LOCK_MIG_KEY"); !ok || got != newPlain {
		t.Fatalf("after re-run SM /versions/latest = (%q, %v), want (%q, true)", got, ok, newPlain)
	}
	assertNoLeak(t, report, migErr, logStr, oldPlain, newPlain, rawOld)
}

// TestMigrateLocalToGCP_LiveSetWinsLockBeforeMigrateRow verifies that when a
// live GCPBackend.Set(new) completes between ListSecrets and migrateRow
// acquiring the per-secret lock, migrateRow re-reads the DB row inside the
// lock, sees SecretRef != "", delegates to checkRefRowLocked, verifies SM
// holds new, writes NO stale version to SM, and counts Verified=1.
func TestMigrateLocalToGCP_LiveSetWinsLockBeforeMigrateRow(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain = "old-set-wins-val", "new-set-wins-val"
	rawOld := f.seed(t, "SET_WINS_KEY", oldPlain)

	var setErr error
	var addsAfterSet int
	wrapped := &onListStore{Store: f.st}
	f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")
	wrapped.onList = func() {
		_, _, setErr = f.gcp.Set(context.Background(), &SetSecretInput{
			Name: "SET_WINS_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
			Scope: store.ScopeUser, ScopeID: migScopeID,
		})
		addsAfterSet = f.addCount()
	}
	f.st = wrapped

	report, logStr, err := f.run(t, false)
	if setErr != nil {
		t.Fatalf("live Set failed: %v", setErr)
	}
	if err != nil {
		t.Fatalf("MigrateLocalToGCP: %v", err)
	}
	if report.Verified != 1 || report.Migrated != 0 || report.Unverified != 0 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 1 verified, 0 migrated, 0 unverified, 0 failed", report)
	}
	if f.addCount() != addsAfterSet {
		t.Fatalf("migration wrote %d stale SM version(s) after live Set won the lock; want 0", f.addCount()-addsAfterSet)
	}
	if got, ok := f.smValue("SET_WINS_KEY"); !ok || got != newPlain {
		t.Fatalf("SM /versions/latest = (%q, %v), want (%q, true)", got, ok, newPlain)
	}
	assertNoLeak(t, report, err, logStr, oldPlain, newPlain, rawOld)
}

// TestMigrateLocalToGCP_LiveSetVsCheckRefRowRepair covers both orderings of
// live GCPBackend.Set vs checkRefRow envelope repair:
//   - repair_first_then_set: repair holds lock, Set blocks then writes new on top.
//   - set_first_then_repair: Set completes before repair takes lock, repair sees
//     plaintext new and counts Verified=1 with zero SM writes.
func TestMigrateLocalToGCP_LiveSetVsCheckRefRowRepair(t *testing.T) {
	t.Run("repair_first_then_set", func(t *testing.T) {
		f := newMigrationFixture(t)
		const oldPlain, newPlain = "old-repair-first-val", "new-repair-first-val"
		rawOld := f.seedOldRawCopy(t, "REPAIR_SER_KEY", oldPlain)

		target := f.path("REPAIR_SER_KEY", store.ScopeUser, migScopeID)
		gate := newGateSMClient(f.sm, target)
		f.gcp = NewGCPBackendWithClient(f.st, gate, "test-project", "test-hub-id")

		migDone := make(chan struct{})
		var report MigrationReport
		var logStr string
		var migErr error
		go func() {
			defer close(migDone)
			var buf bytes.Buffer
			report, migErr = MigrateLocalToGCP(context.Background(), f.st, f.cipher, f.gcp, false, &buf)
			logStr = buf.String()
		}()

		<-gate.entered

		setDone := make(chan error, 1)
		go func() {
			_, _, err := f.gcp.Set(context.Background(), &SetSecretInput{
				Name: "REPAIR_SER_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			})
			setDone <- err
		}()

		select {
		case err := <-setDone:
			t.Fatalf("live Set completed while checkRefRow repair held the lock (err=%v)", err)
		case <-time.After(60 * time.Millisecond):
		}

		close(gate.release)
		<-migDone
		if err := <-setDone; err != nil {
			t.Fatalf("live Set failed: %v", err)
		}
		if migErr != nil {
			t.Fatalf("MigrateLocalToGCP: %v", migErr)
		}
		if report.Repaired != 1 || report.Unverified != 0 || report.Failed != 0 {
			t.Fatalf("report = %+v, want 1 repaired, 0 unverified, 0 failed", report)
		}
		if got, ok := f.smValue("REPAIR_SER_KEY"); !ok || got != newPlain {
			t.Fatalf("SM /versions/latest = (%q, %v), want (%q, true)", got, ok, newPlain)
		}
		assertNoLeak(t, report, migErr, logStr, oldPlain, newPlain, rawOld)
	})

	t.Run("set_first_then_repair", func(t *testing.T) {
		f := newMigrationFixture(t)
		const oldPlain, newPlain = "old-set-first-repair-val", "new-set-first-repair-val"
		rawOld := f.seedOldRawCopy(t, "SET_BEFORE_REP_KEY", oldPlain)

		var setErr error
		var addsAfterSet int
		wrapped := &onListStore{Store: f.st}
		f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")
		wrapped.onList = func() {
			_, _, setErr = f.gcp.Set(context.Background(), &SetSecretInput{
				Name: "SET_BEFORE_REP_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			})
			addsAfterSet = f.addCount()
		}
		f.st = wrapped

		report, logStr, err := f.run(t, false)
		if setErr != nil {
			t.Fatalf("live Set failed: %v", setErr)
		}
		if err != nil {
			t.Fatalf("MigrateLocalToGCP: %v", err)
		}
		if report.Verified != 1 || report.Repaired != 0 || report.Unverified != 0 {
			t.Fatalf("report = %+v, want 1 verified, 0 repaired, 0 unverified", report)
		}
		if f.addCount() != addsAfterSet {
			t.Fatalf("checkRefRow wrote %d SM version(s) after Set replaced envelope; want 0", f.addCount()-addsAfterSet)
		}
		if got, ok := f.smValue("SET_BEFORE_REP_KEY"); !ok || got != newPlain {
			t.Fatalf("SM /versions/latest = (%q, %v), want (%q, true)", got, ok, newPlain)
		}
		assertNoLeak(t, report, err, logStr, oldPlain, newPlain, rawOld)
	})
}

// TestMigrateLocalToGCP_LiveDeleteVsMigrateRow covers both orderings of live
// GCPBackend.Delete vs migrateRow:
//   - delete_first: Delete completes before migrateRow takes lock -> Gone=1 and
//     NO SM container is resurrected.
//   - migrate_first: migrateRow holds lock -> Delete blocks until migration
//     finishes, then cleanly removes both SM container and DB row.
func TestMigrateLocalToGCP_LiveDeleteVsMigrateRow(t *testing.T) {
	t.Run("delete_first", func(t *testing.T) {
		f := newMigrationFixture(t)
		const plain = "del-first-secret-val"
		raw := f.seed(t, "DEL_FIRST_KEY", plain)

		var delErr error
		wrapped := &onListStore{Store: f.st}
		f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")
		wrapped.onList = func() {
			delErr = f.gcp.Delete(context.Background(), "DEL_FIRST_KEY", store.ScopeUser, migScopeID)
		}
		f.st = wrapped

		report, logStr, err := f.run(t, false)
		if delErr != nil {
			t.Fatalf("live Delete failed: %v", delErr)
		}
		if err != nil {
			t.Fatalf("MigrateLocalToGCP: %v", err)
		}
		if report.Gone != 1 || report.Migrated != 0 || report.Unverified != 0 {
			t.Fatalf("report = %+v, want 1 gone, 0 migrated, 0 unverified", report)
		}
		if f.addCount() != 0 {
			t.Fatalf("AddSecretVersion called %d time(s); must not resurrect deleted SM container", f.addCount())
		}
		if _, ok := f.smValue("DEL_FIRST_KEY"); ok {
			t.Fatal("deleted secret was resurrected in Secret Manager")
		}
		assertNoLeak(t, report, err, logStr, plain, raw)
	})

	t.Run("migrate_first", func(t *testing.T) {
		f := newMigrationFixture(t)
		const plain = "mig-first-then-del-val"
		raw := f.seed(t, "MIG_FIRST_DEL_KEY", plain)

		target := f.path("MIG_FIRST_DEL_KEY", store.ScopeUser, migScopeID)
		gate := newGateSMClient(f.sm, target)
		f.gcp = NewGCPBackendWithClient(f.st, gate, "test-project", "test-hub-id")

		migDone := make(chan struct{})
		var report MigrationReport
		var logStr string
		var migErr error
		go func() {
			defer close(migDone)
			var buf bytes.Buffer
			report, migErr = MigrateLocalToGCP(context.Background(), f.st, f.cipher, f.gcp, false, &buf)
			logStr = buf.String()
		}()

		<-gate.entered

		delDone := make(chan error, 1)
		go func() {
			delDone <- f.gcp.Delete(context.Background(), "MIG_FIRST_DEL_KEY", store.ScopeUser, migScopeID)
		}()

		select {
		case err := <-delDone:
			t.Fatalf("live Delete completed while migration held the lock (err=%v)", err)
		case <-time.After(60 * time.Millisecond):
		}

		close(gate.release)
		<-migDone
		if err := <-delDone; err != nil {
			t.Fatalf("live Delete failed: %v", err)
		}
		if migErr != nil {
			t.Fatalf("MigrateLocalToGCP: %v", migErr)
		}
		if report.Migrated != 1 || report.Unverified != 0 {
			t.Fatalf("report = %+v, want 1 migrated", report)
		}
		if _, gErr := f.st.GetSecret(context.Background(), "MIG_FIRST_DEL_KEY", store.ScopeUser, migScopeID); !errors.Is(gErr, store.ErrNotFound) {
			t.Fatalf("DB row still exists after Delete: err=%v, want ErrNotFound", gErr)
		}
		if _, ok := f.smValue("MIG_FIRST_DEL_KEY"); ok {
			t.Fatal("SM secret still exists after Delete")
		}
		assertNoLeak(t, report, migErr, logStr, plain, raw)
	})
}

// TestGCPBackend_ConcurrentSetSerialized verifies that two concurrent
// GCPBackend.Set calls for the same secret serialize so SM version ordering
// and DB UpsertSecret ordering cannot invert.
func TestGCPBackend_ConcurrentSetSerialized(t *testing.T) {
	f := newMigrationFixture(t)
	target := f.path("CONC_SET_KEY", store.ScopeUser, migScopeID)
	gate := newGateSMClient(f.sm, target)
	gcp := NewGCPBackendWithClient(f.st, gate, "test-project", "test-hub-id")

	firstDone := make(chan error, 1)
	go func() {
		_, _, err := gcp.Set(context.Background(), &SetSecretInput{
			Name: "CONC_SET_KEY", Value: "val-1", SecretType: store.SecretTypeEnvironment,
			Scope: store.ScopeUser, ScopeID: migScopeID, Description: "first",
		})
		firstDone <- err
	}()

	<-gate.entered

	secondDone := make(chan error, 1)
	go func() {
		_, _, err := gcp.Set(context.Background(), &SetSecretInput{
			Name: "CONC_SET_KEY", Value: "val-2", SecretType: store.SecretTypeEnvironment,
			Scope: store.ScopeUser, ScopeID: migScopeID, Description: "second",
		})
		secondDone <- err
	}()

	select {
	case err := <-secondDone:
		t.Fatalf("second Set completed while first Set held the lock (err=%v)", err)
	case <-time.After(60 * time.Millisecond):
	}

	close(gate.release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first Set: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second Set: %v", err)
	}
	if got, ok := f.smValue("CONC_SET_KEY"); !ok || got != "val-2" {
		t.Fatalf("SM /versions/latest = (%q, %v), want (val-2, true)", got, ok)
	}
	row, err := f.st.GetSecret(context.Background(), "CONC_SET_KEY", store.ScopeUser, migScopeID)
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	if row.Description != "second" || row.Version != 2 {
		t.Fatalf("DB row = {desc:%q, ver:%d}, want {desc:\"second\", ver:2}", row.Description, row.Version)
	}
}

// TestGCPBackend_AdvisoryLockerMultiReplicaContentionAndTimeout simulates two
// independent Hub replicas (separate GCPBackend instances with independent
// in-process stripe arrays) sharing a fake store.AdvisoryLocker, verifying:
//   - cross-replica mutual exclusion between migration and live Set;
//   - ErrSecretLockBusy on Set and Delete timeout without leaking secret values
//     and without leaking the in-process semaphore;
//   - ErrSecretLockBusy during MigrateLocalToGCP counts Failed without leaking
//     values and continues migrating other rows.
func TestGCPBackend_AdvisoryLockerMultiReplicaContentionAndTimeout(t *testing.T) {
	t.Run("mutual_exclusion_across_replicas", func(t *testing.T) {
		f := newMigrationFixture(t)
		const oldPlain, newPlain = "replica-old-val", "replica-new-val"
		rawOld := f.seed(t, "REPLICA_KEY", oldPlain)

		sharedLocker := newSharedFakeAdvisoryLocker()
		st1 := &fakeAdvisoryLockerStore{Store: f.st, locker: sharedLocker}
		st2 := &fakeAdvisoryLockerStore{Store: f.st, locker: sharedLocker}

		target := f.path("REPLICA_KEY", store.ScopeUser, migScopeID)
		gate := newGateSMClient(f.sm, target)
		replica1 := NewGCPBackendWithClient(st1, gate, "test-project", "test-hub-id")
		replica2 := NewGCPBackendWithClient(st2, f.sm, "test-project", "test-hub-id")
		replica2.lockPollInterval = 10 * time.Millisecond

		migDone := make(chan struct{})
		var report MigrationReport
		var logStr string
		var migErr error
		go func() {
			defer close(migDone)
			var buf bytes.Buffer
			report, migErr = MigrateLocalToGCP(context.Background(), st1, f.cipher, replica1, false, &buf)
			logStr = buf.String()
		}()

		<-gate.entered

		setDone := make(chan error, 1)
		go func() {
			_, _, err := replica2.Set(context.Background(), &SetSecretInput{
				Name: "REPLICA_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			})
			setDone <- err
		}()

		select {
		case err := <-setDone:
			t.Fatalf("replica2 Set completed while replica1 held advisory lock (err=%v)", err)
		case <-time.After(60 * time.Millisecond):
		}

		close(gate.release)
		<-migDone
		if err := <-setDone; err != nil {
			t.Fatalf("replica2 Set failed: %v", err)
		}
		if migErr != nil || report.Migrated != 1 {
			t.Fatalf("replica1 migration: report=%+v err=%v, want 1 migrated", report, migErr)
		}
		if got, ok := f.smValue("REPLICA_KEY"); !ok || got != newPlain {
			t.Fatalf("SM /versions/latest = (%q, %v), want (%q, true)", got, ok, newPlain)
		}
		assertNoLeak(t, report, migErr, logStr, oldPlain, newPlain, rawOld)
	})

	t.Run("timeout_returns_ErrSecretLockBusy_and_releases_local_sem", func(t *testing.T) {
		f := newMigrationFixture(t)
		const secretVal = "super-secret-busy-payload"

		sharedLocker := newSharedFakeAdvisoryLocker()
		st1 := &fakeAdvisoryLockerStore{Store: f.st, locker: sharedLocker}
		st2 := &fakeAdvisoryLockerStore{Store: f.st, locker: sharedLocker}

		replica1 := NewGCPBackendWithClient(st1, f.sm, "test-project", "test-hub-id")
		replica2 := NewGCPBackendWithClient(st2, f.sm, "test-project", "test-hub-id")
		replica2.lockWaitTimeout = 60 * time.Millisecond
		replica2.lockPollInterval = 10 * time.Millisecond

		// Hold the advisory lock from replica1's side.
		smName := replica1.gcpSecretName("BUSY_KEY", store.ScopeUser, migScopeID)
		objID := store.StableProjectHash(smName)
		acquired, release, err := st1.TryAdvisoryLockObject(context.Background(), store.LockSecretMutation, objID)
		if err != nil || !acquired {
			t.Fatalf("TryAdvisoryLockObject: acquired=%v err=%v", acquired, err)
		}

		// Set must time out with ErrSecretLockBusy without leaking secretVal.
		_, _, err = replica2.Set(context.Background(), &SetSecretInput{
			Name: "BUSY_KEY", Value: secretVal, SecretType: store.SecretTypeEnvironment,
			Scope: store.ScopeUser, ScopeID: migScopeID,
		})
		if !errors.Is(err, ErrSecretLockBusy) {
			t.Fatalf("Set err = %v, want ErrSecretLockBusy", err)
		}
		if strings.Contains(err.Error(), secretVal) {
			t.Fatal("Set ErrSecretLockBusy leaked secret value")
		}

		// Delete must also time out with ErrSecretLockBusy.
		err = replica2.Delete(context.Background(), "BUSY_KEY", store.ScopeUser, migScopeID)
		if !errors.Is(err, ErrSecretLockBusy) {
			t.Fatalf("Delete err = %v, want ErrSecretLockBusy", err)
		}

		// Releasing replica1's lock allows replica2 to succeed immediately
		// (proving replica2 released its in-process semaphore on timeout).
		if err := release(); err != nil {
			t.Fatalf("release advisory lock: %v", err)
		}
		if _, _, err := replica2.Set(context.Background(), &SetSecretInput{
			Name: "BUSY_KEY", Value: secretVal, SecretType: store.SecretTypeEnvironment,
			Scope: store.ScopeUser, ScopeID: migScopeID,
		}); err != nil {
			t.Fatalf("Set after unlock failed: %v", err)
		}
	})

	t.Run("migration_timeout_counts_failed_and_continues", func(t *testing.T) {
		f := newMigrationFixture(t)
		const busyPlain, okPlain = "busy-mig-secret-val", "ok-mig-secret-val"
		rawBusy := f.seed(t, "BUSY_MIG_KEY", busyPlain)
		rawOK := f.seed(t, "OK_MIG_KEY", okPlain)

		sharedLocker := newSharedFakeAdvisoryLocker()
		st1 := &fakeAdvisoryLockerStore{Store: f.st, locker: sharedLocker}
		st2 := &fakeAdvisoryLockerStore{Store: f.st, locker: sharedLocker}

		replica2 := NewGCPBackendWithClient(st2, f.sm, "test-project", "test-hub-id")
		replica2.lockWaitTimeout = 60 * time.Millisecond
		replica2.lockPollInterval = 10 * time.Millisecond

		smName := replica2.gcpSecretName("BUSY_MIG_KEY", store.ScopeUser, migScopeID)
		acquired, release, err := st1.TryAdvisoryLockObject(context.Background(), store.LockSecretMutation, store.StableProjectHash(smName))
		if err != nil || !acquired {
			t.Fatalf("TryAdvisoryLockObject: acquired=%v err=%v", acquired, err)
		}
		defer func() { _ = release() }()

		var buf bytes.Buffer
		report, migErr := MigrateLocalToGCP(context.Background(), st2, f.cipher, replica2, false, &buf)
		logStr := buf.String()
		if !errors.Is(migErr, ErrMigrationIncomplete) {
			t.Fatalf("err = %v, want ErrMigrationIncomplete", migErr)
		}
		if report.Failed != 1 || report.Migrated != 1 || report.Unverified != 0 {
			t.Fatalf("report = %+v, want 1 failed, 1 migrated, 0 unverified", report)
		}
		if !strings.Contains(logStr, "ERROR  BUSY_MIG_KEY") {
			t.Errorf("log missing ERROR line for BUSY_MIG_KEY:\n%s", logStr)
		}
		if got, ok := f.smValue("OK_MIG_KEY"); !ok || got != okPlain {
			t.Fatalf("OK_MIG_KEY SM latest = (%q, %v), want (%q, true)", got, ok, okPlain)
		}
		assertNoLeak(t, report, migErr, logStr, busyPlain, okPlain, rawBusy, rawOK)
	})
}

// TestGCPBackend_DifferentSecretsDoNotContend verifies that holding the lock
// for one secret does not block mutations on a different secret hashing to a
// different stripe.
func TestGCPBackend_DifferentSecretsDoNotContend(t *testing.T) {
	f := newMigrationFixture(t)
	gcp := NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")

	keyA := "STRIPE_SECRET_A"
	stripeA := uint32(store.StableProjectHash(gcp.gcpSecretName(keyA, store.ScopeUser, migScopeID))) % secretLockStripes
	keyB := "STRIPE_SECRET_B"
	for i := 0; i < 100; i++ {
		stripeB := uint32(store.StableProjectHash(gcp.gcpSecretName(keyB, store.ScopeUser, migScopeID))) % secretLockStripes
		if stripeB != stripeA {
			break
		}
		keyB += "_X"
	}

	targetA := f.path(keyA, store.ScopeUser, migScopeID)
	gate := newGateSMClient(f.sm, targetA)
	gcp = NewGCPBackendWithClient(f.st, gate, "test-project", "test-hub-id")

	doneA := make(chan error, 1)
	go func() {
		_, _, err := gcp.Set(context.Background(), &SetSecretInput{
			Name: keyA, Value: "val-a", SecretType: store.SecretTypeEnvironment,
			Scope: store.ScopeUser, ScopeID: migScopeID,
		})
		doneA <- err
	}()

	<-gate.entered

	// keyB must complete while keyA is still blocked inside AddSecretVersion.
	doneB := make(chan error, 1)
	go func() {
		_, _, err := gcp.Set(context.Background(), &SetSecretInput{
			Name: keyB, Value: "val-b", SecretType: store.SecretTypeEnvironment,
			Scope: store.ScopeUser, ScopeID: migScopeID,
		})
		doneB <- err
	}()

	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("Set(%s) failed: %v", keyB, err)
		}
	case <-time.After(2 * time.Second):
		close(gate.release)
		t.Fatalf("Set(%s) blocked while %s held its lock", keyB, keyA)
	}

	close(gate.release)
	if err := <-doneA; err != nil {
		t.Fatalf("Set(%s) failed: %v", keyA, err)
	}
}

// TestMigrateLocalToGCP_TwoConcurrentMigrationsSerializedByLock verifies that
// two concurrent migrations sharing the same GCPBackend serialize via the
// per-secret lock: the winner migrates the row and the second run re-reads
// under lock, sees SecretRef set, and counts Verified=1 without writing a
// duplicate Secret Manager version.
func TestMigrateLocalToGCP_TwoConcurrentMigrationsSerializedByLock(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "serialized-concurrent-migrations-val"
	raw := f.seed(t, "SER_CONC_KEY", plain)

	target := f.path("SER_CONC_KEY", store.ScopeUser, migScopeID)
	gate := newGateSMClient(f.sm, target)
	gcp := NewGCPBackendWithClient(f.st, gate, "test-project", "test-hub-id")

	var wg sync.WaitGroup
	reports := make([]MigrationReport, 2)
	errs := make([]error, 2)
	logs := make([]string, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var buf bytes.Buffer
			reports[idx], errs[idx] = MigrateLocalToGCP(context.Background(), f.st, f.cipher, gcp, false, &buf)
			logs[idx] = buf.String()
		}(i)
	}

	<-gate.entered
	// Give the second goroutine time to reach acquireSecretLock.
	time.Sleep(40 * time.Millisecond)
	close(gate.release)
	wg.Wait()

	var migrated, verified int
	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("run %d err = %v, want nil (report=%+v)", i, errs[i], reports[i])
		}
		migrated += reports[i].Migrated
		verified += reports[i].Verified
		assertNoLeak(t, reports[i], errs[i], logs[i], plain, raw)
	}
	if migrated != 1 || verified != 1 {
		t.Fatalf("totals migrated=%d verified=%d, want 1 and 1 (reports: %+v, %+v)", migrated, verified, reports[0], reports[1])
	}
	if f.addCount() != 1 {
		t.Fatalf("AddSecretVersion called %d time(s), want 1", f.addCount())
	}
}

// TestGCPBackend_ZeroValueSecretLockInit ensures a directly-constructed
// GCPBackend (without calling NewGCPBackend*) lazily initializes its lock
// stripes and never panics.
func TestGCPBackend_ZeroValueSecretLockInit(t *testing.T) {
	f := newMigrationFixture(t)
	gcp := &GCPBackend{
		store:     f.st,
		smClient:  f.sm,
		projectID: "test-project",
		hubID:     "test-hub-id",
	}
	if _, _, err := gcp.Set(context.Background(), &SetSecretInput{
		Name: "ZERO_INIT_KEY", Value: "val", SecretType: store.SecretTypeEnvironment,
		Scope: store.ScopeUser, ScopeID: migScopeID,
	}); err != nil {
		t.Fatalf("Set on directly-constructed GCPBackend: %v", err)
	}
	if err := gcp.Delete(context.Background(), "ZERO_INIT_KEY", store.ScopeUser, migScopeID); err != nil {
		t.Fatalf("Delete on directly-constructed GCPBackend: %v", err)
	}
}
