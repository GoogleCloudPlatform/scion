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
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestLocalBackend_ProjectScopeInternalSecret verifies Q4 (ptone/scion#1421):
// LocalBackend accepts SecretTypeInternal at ScopeProject, supports Get/Delete,
// and excludes it from Resolve and FetchValues.
func TestLocalBackend_ProjectScopeInternalSecret(t *testing.T) {
	st, err := newTestStore(":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}
	backend := NewLocalBackend(st, "test-hub-id", "")
	ctx := context.Background()
	projID := uuid.NewString()
	const payload = `{"v":1,"key":"test-placeholder-envelope"}`

	created, meta, err := backend.Set(ctx, &SetSecretInput{
		Name:          store.ProjectGitSSHKeySecretName,
		Value:         payload,
		SecretType:    store.SecretTypeInternal,
		InjectionMode: store.InjectionModeAsNeeded,
		Scope:         store.ScopeProject,
		ScopeID:       projID,
	})
	if err != nil {
		t.Fatalf("Set project internal secret: %v", err)
	}
	if !created {
		t.Fatalf("expected created=true")
	}
	if meta.SecretType != store.SecretTypeInternal || meta.Scope != store.ScopeProject || meta.ScopeID != projID {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	got, err := backend.Get(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, projID)
	if err != nil {
		t.Fatalf("Get project internal secret: %v", err)
	}
	if got.Value != payload {
		t.Fatalf("Get value mismatch")
	}

	// Resolve must never project internal project secrets into agent environments.
	resolved, err := backend.Resolve(ctx, "user-1", projID, "broker-1", nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	for _, s := range resolved {
		if s.Name == store.ProjectGitSSHKeySecretName {
			t.Fatalf("Resolve returned internal project secret %q", s.Name)
		}
	}

	// FetchValues must refuse internal project secrets.
	fetched, err := backend.FetchValues(ctx, []SecretMeta{*meta})
	if err != nil {
		t.Fatalf("FetchValues outer err: %v", err)
	}
	if !errors.Is(fetched[meta.ID].Err, store.ErrNotFound) {
		t.Fatalf("FetchValues err = %v, want store.ErrNotFound", fetched[meta.ID].Err)
	}

	if err := backend.Delete(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, projID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := backend.Get(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, projID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get after Delete err = %v, want store.ErrNotFound", err)
	}
}

// TestGCPBackend_ProjectScopeInternalSecret verifies Q4 (ptone/scion#1421):
// GCPBackend accepts SecretTypeInternal at ScopeProject, supports Get/Delete,
// and excludes it from Resolve and FetchValues.
func TestGCPBackend_ProjectScopeInternalSecret(t *testing.T) {
	st, err := newTestStore(":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}
	mockSM := newMockSMClient()
	backend := NewGCPBackendWithClient(st, mockSM, "test-gcp-project", "test-hub-id")
	ctx := context.Background()
	projID := uuid.NewString()
	const payload = `{"v":1,"key":"test-placeholder-gcp-envelope"}`

	created, meta, err := backend.Set(ctx, &SetSecretInput{
		Name:          store.ProjectGitSSHKeySecretName,
		Value:         payload,
		SecretType:    store.SecretTypeInternal,
		InjectionMode: store.InjectionModeAsNeeded,
		Scope:         store.ScopeProject,
		ScopeID:       projID,
	})
	if err != nil {
		t.Fatalf("Set project internal secret on GCPBackend: %v", err)
	}
	if !created {
		t.Fatalf("expected created=true")
	}
	if meta.SecretType != store.SecretTypeInternal || meta.Scope != store.ScopeProject || meta.ScopeID != projID {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	got, err := backend.Get(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, projID)
	if err != nil {
		t.Fatalf("Get project internal secret on GCPBackend: %v", err)
	}
	if got.Value != payload {
		t.Fatalf("Get value mismatch on GCPBackend")
	}

	resolved, err := backend.Resolve(ctx, "user-1", projID, "broker-1", nil)
	if err != nil {
		t.Fatalf("Resolve on GCPBackend: %v", err)
	}
	for _, s := range resolved {
		if s.Name == store.ProjectGitSSHKeySecretName {
			t.Fatalf("Resolve on GCPBackend returned internal project secret %q", s.Name)
		}
	}

	fetched, err := backend.FetchValues(ctx, []SecretMeta{*meta})
	if err != nil {
		t.Fatalf("FetchValues outer err on GCPBackend: %v", err)
	}
	if !errors.Is(fetched[meta.ID].Err, store.ErrNotFound) {
		t.Fatalf("FetchValues err = %v, want store.ErrNotFound", fetched[meta.ID].Err)
	}

	if err := backend.Delete(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, projID); err != nil {
		t.Fatalf("Delete on GCPBackend: %v", err)
	}
	if _, err := backend.Get(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, projID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get after Delete err = %v, want store.ErrNotFound", err)
	}
}

// TestMigrateLocalToGCP_ProjectScopeInternalSecretCopiedVerbatim verifies Q4:
// MigrateLocalToGCP copies project-scope internal secrets (such as
// SCION_GIT_SSH_KEY) verbatim to GCP Secret Manager while preserving scope and type.
func TestMigrateLocalToGCP_ProjectScopeInternalSecretCopiedVerbatim(t *testing.T) {
	f := newMigrationFixture(t)
	projID := uuid.NewString()
	const payload = `{"v":2,"key":"test-placeholder-migrated-envelope"}`
	raw := f.seedAs(t, store.ProjectGitSSHKeySecretName, payload, store.SecretTypeInternal, store.ScopeProject, projID)

	report, log, err := f.run(t, false)
	if err != nil {
		t.Fatalf("MigrateLocalToGCP: %v", err)
	}
	if report.Migrated != 1 {
		t.Fatalf("Migrated = %d, want 1", report.Migrated)
	}
	f.sm.mu.Lock()
	got := string(f.sm.versions[f.path(store.ProjectGitSSHKeySecretName, store.ScopeProject, projID)])
	f.sm.mu.Unlock()
	if got != payload {
		t.Error("Secret Manager holds a value other than the decoded project internal secret")
	}
	row, gErr := f.st.GetSecret(context.Background(), store.ProjectGitSSHKeySecretName, store.ScopeProject, projID)
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretType != store.SecretTypeInternal || row.Scope != store.ScopeProject || row.ScopeID != projID {
		t.Errorf("migrated row metadata changed: type=%q scope=%q scopeID=%q", row.SecretType, row.Scope, row.ScopeID)
	}
	if row.SecretRef == "" {
		t.Error("migrated project internal secret must gain a Secret Manager ref")
	}
	assertNoLeak(t, report, err, log, payload, raw)
}
