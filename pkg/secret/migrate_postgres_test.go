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
	"os"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestMain(m *testing.M) {
	enttest.MainSetup()
	code := m.Run()
	enttest.MainTeardown()
	os.Exit(code)
}

// TestGCPBackend_PostgresLockSecretMutationContention exercises real
// PostgreSQL per-object advisory locking (store.LockSecretMutation) across two
// independent GCPBackend instances sharing one CompositeStore/Postgres pool.
// Skips unless built with -tags integration and SCION_TEST_POSTGRES_URL set.
func TestGCPBackend_PostgresLockSecretMutationContention(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires -tags integration and SCION_TEST_POSTGRES_URL")
	}

	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	cipher := NewLegacyValueCipher("postgres-lock-test-secret")
	local := NewLocalBackendWithCipher(cs, "pg-hub-id", cipher)
	sm := &faultSMClient{versionedMockSMClient: newVersionedMockSMClient()}
	sm.clearFaults()

	const oldPlain, newPlain = "pg-old-secret-val", "pg-new-secret-val"
	if _, _, err := local.Set(ctx, &SetSecretInput{
		Name: "PG_LOCK_KEY", Value: oldPlain, SecretType: store.SecretTypeEnvironment,
		Scope: store.ScopeUser, ScopeID: migScopeID,
	}); err != nil {
		t.Fatalf("seed local secret: %v", err)
	}

	probe := NewGCPBackendWithClient(cs, sm, "test-project", "pg-hub-id")
	target := "projects/test-project/secrets/" + probe.gcpSecretName("PG_LOCK_KEY", store.ScopeUser, migScopeID)

	gate := newGateSMClient(sm, target)
	replica1 := NewGCPBackendWithClient(cs, gate, "test-project", "pg-hub-id")
	replica2 := NewGCPBackendWithClient(cs, sm, "test-project", "pg-hub-id")
	replica2.lockPollInterval = 15 * time.Millisecond

	// Replica 1 starts migration and pauses inside AddSecretVersion while
	// holding the real PostgreSQL advisory lock.
	migDone := make(chan struct{})
	var report MigrationReport
	var migErr error
	go func() {
		defer close(migDone)
		var buf bytes.Buffer
		report, migErr = MigrateLocalToGCP(ctx, cs, cipher, replica1, false, &buf)
	}()

	<-gate.entered

	// A short-timeout third replica must time out with ErrSecretLockBusy.
	replica3 := NewGCPBackendWithClient(cs, sm, "test-project", "pg-hub-id")
	replica3.lockWaitTimeout = 80 * time.Millisecond
	replica3.lockPollInterval = 15 * time.Millisecond
	if _, _, err := replica3.Set(ctx, &SetSecretInput{
		Name: "PG_LOCK_KEY", Value: "should-timeout", SecretType: store.SecretTypeEnvironment,
		Scope: store.ScopeUser, ScopeID: migScopeID,
	}); !errors.Is(err, ErrSecretLockBusy) {
		close(gate.release)
		<-migDone
		t.Fatalf("replica3 Set err = %v, want ErrSecretLockBusy", err)
	}

	// Replica 2 blocks waiting on the real Postgres advisory lock until
	// replica 1 finishes and releases it.
	setDone := make(chan error, 1)
	go func() {
		_, _, err := replica2.Set(ctx, &SetSecretInput{
			Name: "PG_LOCK_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
			Scope: store.ScopeUser, ScopeID: migScopeID,
		})
		setDone <- err
	}()

	select {
	case err := <-setDone:
		close(gate.release)
		<-migDone
		t.Fatalf("replica2 Set completed while replica1 held Postgres advisory lock (err=%v)", err)
	case <-time.After(80 * time.Millisecond):
	}

	close(gate.release)
	<-migDone
	if err := <-setDone; err != nil {
		t.Fatalf("replica2 Set failed: %v", err)
	}
	if migErr != nil || report.Migrated != 1 || report.Unverified != 0 {
		t.Fatalf("replica1 migration: report=%+v err=%v, want 1 migrated", report, migErr)
	}
	if got, ok := sm.latestValue(target); !ok || got != newPlain {
		t.Fatalf("SM /versions/latest = (%q, %v), want (%q, true)", got, ok, newPlain)
	}
}
