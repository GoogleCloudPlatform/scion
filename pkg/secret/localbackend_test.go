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
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func createTestStore(t *testing.T) store.SecretStore {
	t.Helper()
	s, err := newTestStore(":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatalf("failed to migrate test store: %v", err)
	}
	return s
}

func createTestBackend(t *testing.T) (*LocalBackend, store.SecretStore) {
	t.Helper()
	s := createTestStore(t)
	return NewLocalBackend(s, "test-hub-id", "test-shared-secret"), s
}

// seedSecret inserts a secret directly into the store for testing read operations.
func seedSecret(t *testing.T, s store.SecretStore, sec *store.Secret) {
	t.Helper()
	if err := s.CreateSecret(context.Background(), sec); err != nil {
		t.Fatalf("failed to seed secret %s: %v", sec.Key, err)
	}
}

func TestLocalBackend_Set(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	input := &SetSecretInput{
		Name:       "API_KEY",
		Value:      "sk-test-123",
		SecretType: TypeEnvironment,
		Scope:      ScopeUser,
		ScopeID:    "user-1",
	}

	created, meta, err := backend.Set(ctx, input)
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	if !created {
		t.Error("expected created=true for new secret")
	}
	if meta == nil {
		t.Fatal("expected non-nil meta")
	}
	if meta.Name != "API_KEY" {
		t.Errorf("expected name %q, got %q", "API_KEY", meta.Name)
	}
	if meta.SecretType != TypeEnvironment {
		t.Errorf("expected type %q, got %q", TypeEnvironment, meta.SecretType)
	}

	// Verify the value was stored by reading it back
	sv, err := backend.Get(ctx, "API_KEY", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("Get after Set failed: %v", err)
	}
	if sv.Value != "sk-test-123" {
		t.Errorf("expected value %q, got %q", "sk-test-123", sv.Value)
	}

	// Update the same secret
	input.Value = "sk-updated-456"
	created, _, err = backend.Set(ctx, input)
	if err != nil {
		t.Fatalf("Set (update) failed: %v", err)
	}
	if created {
		t.Error("expected created=false for update")
	}

	// Verify updated value
	sv, err = backend.Get(ctx, "API_KEY", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("Get after update failed: %v", err)
	}
	if sv.Value != "sk-updated-456" {
		t.Errorf("expected updated value %q, got %q", "sk-updated-456", sv.Value)
	}
}

func TestLocalBackend_SetAndResolveRoundTrip(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	// Set a secret via Set()
	_, _, err := backend.Set(ctx, &SetSecretInput{
		Name:       "GEMINI_API_KEY",
		Value:      "gemini-key-value",
		SecretType: TypeEnvironment,
		Scope:      ScopeUser,
		ScopeID:    "user-1",
	})
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	// Resolve should find it
	resolved, err := backend.Resolve(ctx, "user-1", "", "", nil)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if len(resolved) != 1 {
		t.Fatalf("expected 1 resolved secret, got %d", len(resolved))
	}
	if resolved[0].Name != "GEMINI_API_KEY" {
		t.Errorf("expected name %q, got %q", "GEMINI_API_KEY", resolved[0].Name)
	}
	if resolved[0].Value != "gemini-key-value" {
		t.Errorf("expected value %q, got %q", "gemini-key-value", resolved[0].Value)
	}
}

func TestLocalBackend_SetUpdateIncrementsVersion(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	input := &SetSecretInput{
		Name:       "VERSION_KEY",
		Value:      "v1",
		SecretType: TypeEnvironment,
		Scope:      ScopeUser,
		ScopeID:    "user-1",
	}

	_, meta1, err := backend.Set(ctx, input)
	if err != nil {
		t.Fatalf("Set (create) failed: %v", err)
	}

	input.Value = "v2"
	_, meta2, err := backend.Set(ctx, input)
	if err != nil {
		t.Fatalf("Set (update) failed: %v", err)
	}

	if meta2.Version <= meta1.Version {
		t.Errorf("expected version to increment: v1=%d, v2=%d", meta1.Version, meta2.Version)
	}
}

func TestLocalBackend_Get(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	seedSecret(t, s, &store.Secret{
		ID:             tid("s1"),
		Key:            "API_KEY",
		EncryptedValue: "sk-test-123",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "API_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
		Description:    "Test API key",
	})

	sv, err := backend.Get(ctx, "API_KEY", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if sv.Value != "sk-test-123" {
		t.Errorf("expected value %q, got %q", "sk-test-123", sv.Value)
	}
	if sv.SecretType != TypeEnvironment {
		t.Errorf("expected type %q, got %q", TypeEnvironment, sv.SecretType)
	}
}

func TestLocalBackend_Delete(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	seedSecret(t, s, &store.Secret{
		ID:             tid("s1"),
		Key:            "TO_DELETE",
		EncryptedValue: "value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "TO_DELETE",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})

	if err := backend.Delete(ctx, "TO_DELETE", ScopeUser, "user-1"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	_, err := backend.Get(ctx, "TO_DELETE", ScopeUser, "user-1")
	if err != store.ErrNotFound {
		t.Errorf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestLocalBackend_DeleteNotFound(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	err := backend.Delete(ctx, "NONEXISTENT", ScopeUser, "user-1")
	if err != store.ErrNotFound {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestLocalBackend_List(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	for i, name := range []string{"A_KEY", "B_KEY", "C_KEY"} {
		seedSecret(t, s, &store.Secret{
			ID:             tid("s" + string(rune('1'+i))),
			Key:            name,
			EncryptedValue: "val-" + name,
			SecretType:     store.SecretTypeEnvironment,
			Target:         name,
			Scope:          store.ScopeUser,
			ScopeID:        "user-1",
		})
	}

	metas, err := backend.List(ctx, Filter{Scope: ScopeUser, ScopeID: "user-1"})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(metas) != 3 {
		t.Errorf("expected 3 secrets, got %d", len(metas))
	}
}

func TestLocalBackend_ListFilterByType(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	seedSecret(t, s, &store.Secret{
		ID:             tid("s1"),
		Key:            "ENV_KEY",
		EncryptedValue: "val",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "ENV_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})
	seedSecret(t, s, &store.Secret{
		ID:             tid("s2"),
		Key:            "FILE_KEY",
		EncryptedValue: "data",
		SecretType:     store.SecretTypeFile,
		Target:         "/tmp/file",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})

	metas, err := backend.List(ctx, Filter{Scope: ScopeUser, ScopeID: "user-1", Type: TypeFile})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(metas) != 1 {
		t.Errorf("expected 1 file secret, got %d", len(metas))
	}
	if metas[0].Name != "FILE_KEY" {
		t.Errorf("expected FILE_KEY, got %s", metas[0].Name)
	}
}

func TestLocalBackend_GetMeta(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	seedSecret(t, s, &store.Secret{
		ID:             tid("s1"),
		Key:            "META_KEY",
		EncryptedValue: "secret-value",
		SecretType:     store.SecretTypeOnDemand,
		Target:         "config",
		Scope:          store.ScopeProject,
		ScopeID:        "project-1",
	})

	meta, err := backend.GetMeta(ctx, "META_KEY", ScopeProject, "project-1")
	if err != nil {
		t.Fatalf("GetMeta failed: %v", err)
	}
	if meta.Name != "META_KEY" {
		t.Errorf("expected name %q, got %q", "META_KEY", meta.Name)
	}
	if meta.SecretType != TypeOnDemand {
		t.Errorf("expected type %q, got %q", TypeOnDemand, meta.SecretType)
	}
}

func TestLocalBackend_Resolve(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	// User-level secrets
	seedSecret(t, s, &store.Secret{
		ID:             tid("s1"),
		Key:            "API_KEY",
		EncryptedValue: "user-api-key",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "API_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})
	seedSecret(t, s, &store.Secret{
		ID:             tid("s2"),
		Key:            "TLS_CERT",
		EncryptedValue: "cert-data",
		SecretType:     store.SecretTypeFile,
		Target:         "/etc/ssl/cert.pem",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})

	// Project-level value for the same key, but user is the strongest scope
	// (runtime_broker < hub < project < user), so user's value must win.
	seedSecret(t, s, &store.Secret{
		ID:             tid("s3"),
		Key:            "API_KEY",
		EncryptedValue: "project-api-key",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "API_KEY",
		Scope:          store.ScopeProject,
		ScopeID:        "project-1",
	})
	seedSecret(t, s, &store.Secret{
		ID:             tid("s4"),
		Key:            "DB_PASS",
		EncryptedValue: "project-db-pass",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "DATABASE_PASSWORD",
		Scope:          store.ScopeProject,
		ScopeID:        "project-1",
	})

	resolved, err := backend.Resolve(ctx, "user-1", "project-1", "", nil)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	byName := make(map[string]SecretWithValue)
	for _, sv := range resolved {
		byName[sv.Name] = sv
	}

	// API_KEY: user scope wins over project (user is stronger)
	apiKey, ok := byName["API_KEY"]
	if !ok {
		t.Fatal("expected API_KEY in resolved secrets")
	}
	if apiKey.Value != "user-api-key" {
		t.Errorf("expected user API_KEY value %q, got %q", "user-api-key", apiKey.Value)
	}
	if apiKey.Scope != ScopeUser {
		t.Errorf("expected API_KEY scope %q, got %q", ScopeUser, apiKey.Scope)
	}

	// TLS_CERT from user (no override)
	cert, ok := byName["TLS_CERT"]
	if !ok {
		t.Fatal("expected TLS_CERT in resolved secrets")
	}
	if cert.SecretType != TypeFile {
		t.Errorf("expected TLS_CERT type %q, got %q", TypeFile, cert.SecretType)
	}
	if cert.Target != "/etc/ssl/cert.pem" {
		t.Errorf("expected TLS_CERT target %q, got %q", "/etc/ssl/cert.pem", cert.Target)
	}

	// DB_PASS from project
	dbPass, ok := byName["DB_PASS"]
	if !ok {
		t.Fatal("expected DB_PASS in resolved secrets")
	}
	if dbPass.Target != "DATABASE_PASSWORD" {
		t.Errorf("expected DB_PASS target %q, got %q", "DATABASE_PASSWORD", dbPass.Target)
	}

	if len(resolved) != 3 {
		t.Errorf("expected 3 resolved secrets, got %d", len(resolved))
	}
}

func TestLocalBackend_ResolveNoScopes(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	resolved, err := backend.Resolve(ctx, "", "", "", nil)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if len(resolved) != 0 {
		t.Errorf("expected 0 resolved secrets, got %d", len(resolved))
	}
}

// TestLocalBackend_ResolveUserOverridesBroker asserts the documented scope
// precedence (runtime_broker < hub < project < user, lowest first — see
// envScopePrecedence in pkg/hub/httpdispatcher.go): runtime_broker is the
// most infrastructural and least specific scope, so it must be the weakest,
// not an override nobody can escape. This test used to be named
// TestLocalBackend_ResolveBrokerOverride and asserted the opposite (broker
// beating user) — that was the bug, not the spec; see the scope-ordering
// comment in Resolve() for the incident this came from.
func TestLocalBackend_ResolveUserOverridesBroker(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	seedSecret(t, s, &store.Secret{
		ID:             tid("s1"),
		Key:            "API_KEY",
		EncryptedValue: "user-key",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "API_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})
	seedSecret(t, s, &store.Secret{
		ID:             tid("s2"),
		Key:            "API_KEY",
		EncryptedValue: "broker-key",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "API_KEY",
		Scope:          store.ScopeRuntimeBroker,
		ScopeID:        "broker-1",
	})

	resolved, err := backend.Resolve(ctx, "user-1", "", "broker-1", nil)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	if len(resolved) != 1 {
		t.Fatalf("expected 1 resolved secret, got %d", len(resolved))
	}
	if resolved[0].Value != "user-key" {
		t.Errorf("expected user scope to win over broker, got %q", resolved[0].Value)
	}
	if resolved[0].Scope != ScopeUser {
		t.Errorf("expected scope %q, got %q", ScopeUser, resolved[0].Scope)
	}
}

func TestLocalBackend_ResolveExcludesInternalSecrets(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	// Seed an internal signing key at hub scope (simulates hub signing keys)
	seedSecret(t, s, &store.Secret{
		ID:             tid("signing-1"),
		Key:            "agent_signing_key",
		EncryptedValue: "super-secret-key-material",
		SecretType:     store.SecretTypeInternal,
		Target:         "agent_signing_key",
		Scope:          store.ScopeHub,
		ScopeID:        "test-hub-id",
	})

	// Seed a normal hub-scoped environment secret
	seedSecret(t, s, &store.Secret{
		ID:             tid("hub-env-1"),
		Key:            "HUB_API_TOKEN",
		EncryptedValue: "hub-token-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "HUB_API_TOKEN",
		Scope:          store.ScopeHub,
		ScopeID:        "test-hub-id",
		InjectionMode:  store.InjectionModeAlways,
	})

	// Seed a user-scoped secret
	seedSecret(t, s, &store.Secret{
		ID:             tid("user-env-1"),
		Key:            "USER_KEY",
		EncryptedValue: "user-key-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "USER_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})

	resolved, err := backend.Resolve(ctx, "user-1", "", "", nil)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	byName := make(map[string]SecretWithValue)
	for _, sv := range resolved {
		byName[sv.Name] = sv
	}

	// Internal signing key must NOT be present
	if _, ok := byName["agent_signing_key"]; ok {
		t.Error("internal secret 'agent_signing_key' must not be included in resolved secrets")
	}

	// Normal hub secret should be present
	if _, ok := byName["HUB_API_TOKEN"]; !ok {
		t.Error("expected HUB_API_TOKEN in resolved secrets")
	}

	// User secret should be present
	if _, ok := byName["USER_KEY"]; !ok {
		t.Error("expected USER_KEY in resolved secrets")
	}

	if len(resolved) != 2 {
		t.Errorf("expected 2 resolved secrets, got %d", len(resolved))
	}
}

func TestLocalBackend_ResolveDuplicateTargetAcrossScopes(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	// User-level file secret targeting /tmp/my-secret.json
	seedSecret(t, s, &store.Secret{
		ID:             tid("u1"),
		Key:            "my-svc-account",
		EncryptedValue: "user-cert-data",
		SecretType:     store.SecretTypeFile,
		Target:         "/tmp/my-secret.json",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
		InjectionMode:  store.InjectionModeAlways,
	})

	// Project-level file secret targeting the SAME path
	seedSecret(t, s, &store.Secret{
		ID:             tid("g1"),
		Key:            "my-key",
		EncryptedValue: "project-cert-data",
		SecretType:     store.SecretTypeFile,
		Target:         "/tmp/my-secret.json",
		Scope:          store.ScopeProject,
		ScopeID:        "project-1",
		InjectionMode:  store.InjectionModeAlways,
	})

	resolved, err := backend.Resolve(ctx, "user-1", "project-1", "", nil)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	// Only one secret should survive for the target /tmp/my-secret.json
	var fileSecrets []SecretWithValue
	for _, sv := range resolved {
		if sv.SecretType == TypeFile && sv.Target == "/tmp/my-secret.json" {
			fileSecrets = append(fileSecrets, sv)
		}
	}
	if len(fileSecrets) != 1 {
		t.Fatalf("expected 1 file secret for /tmp/my-secret.json, got %d", len(fileSecrets))
	}

	// User is the strongest scope (runtime_broker < hub < project < user),
	// so the user-level secret should win.
	if fileSecrets[0].Name != "my-svc-account" {
		t.Errorf("expected user-level secret 'my-svc-account' to win, got %q", fileSecrets[0].Name)
	}
	if fileSecrets[0].Value != "user-cert-data" {
		t.Errorf("expected user-level value, got %q", fileSecrets[0].Value)
	}
}

func TestLocalBackend_ResolveDuplicateEnvTargetAcrossScopes(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	// User-level env secret targeting FOO_VAR
	seedSecret(t, s, &store.Secret{
		ID:             tid("u1"),
		Key:            "user-foo",
		EncryptedValue: "user-val",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "FOO_VAR",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})

	// Project-level env secret targeting the SAME env var
	seedSecret(t, s, &store.Secret{
		ID:             tid("g1"),
		Key:            "project-foo",
		EncryptedValue: "project-val",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "FOO_VAR",
		Scope:          store.ScopeProject,
		ScopeID:        "project-1",
	})

	resolved, err := backend.Resolve(ctx, "user-1", "project-1", "", nil)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	var envSecrets []SecretWithValue
	for _, sv := range resolved {
		if sv.SecretType == TypeEnvironment && sv.Target == "FOO_VAR" {
			envSecrets = append(envSecrets, sv)
		}
	}
	if len(envSecrets) != 1 {
		t.Fatalf("expected 1 env secret for FOO_VAR, got %d", len(envSecrets))
	}
	// User is the strongest scope (runtime_broker < hub < project < user).
	if envSecrets[0].Name != "user-foo" {
		t.Errorf("expected user-level secret to win, got %q", envSecrets[0].Name)
	}
}

func TestDeduplicateByTarget_DifferentTypes(t *testing.T) {
	// File and env secrets with the same target string should NOT conflict
	// because they are different injection types.
	secrets := []SecretWithValue{
		{
			SecretMeta: SecretMeta{Name: "env-secret", SecretType: TypeEnvironment, Target: "MY_VAR", Scope: ScopeUser},
			Value:      "env-val",
		},
		{
			SecretMeta: SecretMeta{Name: "file-secret", SecretType: TypeFile, Target: "MY_VAR", Scope: ScopeUser},
			Value:      "file-val",
		},
	}

	result := DeduplicateByTarget(secrets)
	if len(result) != 2 {
		t.Fatalf("expected 2 secrets (different types), got %d", len(result))
	}
}

func TestDeduplicateByTarget_NoDuplicates(t *testing.T) {
	secrets := []SecretWithValue{
		{
			SecretMeta: SecretMeta{Name: "a", SecretType: TypeFile, Target: "/path/a", Scope: ScopeUser},
			Value:      "val-a",
		},
		{
			SecretMeta: SecretMeta{Name: "b", SecretType: TypeFile, Target: "/path/b", Scope: ScopeProject},
			Value:      "val-b",
		},
	}

	result := DeduplicateByTarget(secrets)
	if len(result) != 2 {
		t.Fatalf("expected 2 secrets (no duplicates), got %d", len(result))
	}
}

// ============================================================================
// Progeny Secret Access Tests
// ============================================================================

// TestLocalBackend_ResolveProgeny_AllowProgenyGrantsAccess verifies the full
// progeny flow: a user-scoped secret with allowProgeny=true is resolved for
// an agent whose ancestry includes the secret's creator.
func TestLocalBackend_ResolveProgeny_AllowProgenyGrantsAccess(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	// User "alice" creates a secret with allowProgeny
	seedSecret(t, s, &store.Secret{
		ID:             tid("sec-prog-1"),
		Key:            "ANTHROPIC_API_KEY",
		EncryptedValue: "sk-ant-progeny",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "ANTHROPIC_API_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "alice-123",
		AllowProgeny:   true,
		CreatedBy:      "alice-123",
	})

	// Resolve as a sub-agent whose ancestry includes alice
	// ancestry: [alice-123, agent-a] means alice created agent-a, agent-a created this agent
	opts := &ResolveOpts{
		AgentAncestry: []string{"alice-123", "agent-a"},
		AuthzCheck:    func(_ SecretMeta) bool { return true }, // policy allows
	}

	resolved, err := backend.Resolve(ctx, "", "project-1", "", opts)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	if len(resolved) != 1 {
		t.Fatalf("expected 1 resolved secret, got %d", len(resolved))
	}
	if resolved[0].Name != "ANTHROPIC_API_KEY" {
		t.Errorf("expected ANTHROPIC_API_KEY, got %s", resolved[0].Name)
	}
	if resolved[0].Value != "sk-ant-progeny" {
		t.Errorf("expected value %q, got %q", "sk-ant-progeny", resolved[0].Value)
	}
}

// TestLocalBackend_ResolveProgeny_DeepAncestry verifies that deeply nested
// progeny agents (grandchild, great-grandchild) receive the secret.
func TestLocalBackend_ResolveProgeny_DeepAncestry(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	seedSecret(t, s, &store.Secret{
		ID:             tid("sec-prog-deep"),
		Key:            "DEEP_KEY",
		EncryptedValue: "deep-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "DEEP_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "user-root",
		AllowProgeny:   true,
		CreatedBy:      "user-root",
	})

	// Agent C is a great-grandchild: user-root -> agent-a -> agent-b -> agent-c
	opts := &ResolveOpts{
		AgentAncestry: []string{"user-root", "agent-a", "agent-b", "agent-c"},
		AuthzCheck:    func(_ SecretMeta) bool { return true },
	}

	resolved, err := backend.Resolve(ctx, "", "", "", opts)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	if len(resolved) != 1 {
		t.Fatalf("expected 1 resolved secret, got %d", len(resolved))
	}
	if resolved[0].Name != "DEEP_KEY" {
		t.Errorf("expected DEEP_KEY, got %s", resolved[0].Name)
	}
}

// TestLocalBackend_ResolveProgeny_ProjectOverridesProgeny verifies that
// project-scoped secrets with the same key take precedence over progeny secrets.
func TestLocalBackend_ResolveProgeny_ProjectOverridesProgeny(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	// User-scoped progeny secret
	seedSecret(t, s, &store.Secret{
		ID:             tid("sec-prog-override-user"),
		Key:            "API_KEY",
		EncryptedValue: "user-progeny-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "API_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "alice-123",
		AllowProgeny:   true,
		CreatedBy:      "alice-123",
	})

	// Project-scoped secret with same key (higher precedence)
	seedSecret(t, s, &store.Secret{
		ID:             tid("sec-prog-override-project"),
		Key:            "API_KEY",
		EncryptedValue: "project-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "API_KEY",
		Scope:          store.ScopeProject,
		ScopeID:        "project-1",
	})

	opts := &ResolveOpts{
		AgentAncestry: []string{"alice-123", "agent-a"},
		AuthzCheck:    func(_ SecretMeta) bool { return true },
	}

	resolved, err := backend.Resolve(ctx, "", "project-1", "", opts)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	byName := make(map[string]SecretWithValue)
	for _, sv := range resolved {
		byName[sv.Name] = sv
	}

	apiKey, ok := byName["API_KEY"]
	if !ok {
		t.Fatal("expected API_KEY in resolved secrets")
	}
	// Project should win
	if apiKey.Value != "project-value" {
		t.Errorf("expected project override %q, got %q", "project-value", apiKey.Value)
	}
	if apiKey.Scope != ScopeProject {
		t.Errorf("expected scope %q, got %q", ScopeProject, apiKey.Scope)
	}
}

// TestLocalBackend_ResolveProgeny_DeniedWhenFlagFalse verifies that secrets
// without allowProgeny=true are NOT included in progeny resolution.
func TestLocalBackend_ResolveProgeny_DeniedWhenFlagFalse(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	// User-scoped secret WITHOUT allowProgeny
	seedSecret(t, s, &store.Secret{
		ID:             tid("sec-no-prog"),
		Key:            "PRIVATE_KEY",
		EncryptedValue: "private-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "PRIVATE_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "alice-123",
		AllowProgeny:   false,
		CreatedBy:      "alice-123",
	})

	opts := &ResolveOpts{
		AgentAncestry: []string{"alice-123", "agent-a"},
		AuthzCheck:    func(_ SecretMeta) bool { return true },
	}

	resolved, err := backend.Resolve(ctx, "", "", "", opts)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	for _, sv := range resolved {
		if sv.Name == "PRIVATE_KEY" {
			t.Error("secret without allowProgeny should not be included in progeny resolution")
		}
	}
}

// TestLocalBackend_ResolveProgeny_DeniedWhenAncestryMismatch verifies that
// an agent whose ancestry does NOT include the secret's creator cannot access it.
func TestLocalBackend_ResolveProgeny_DeniedWhenAncestryMismatch(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	// Alice's secret with allowProgeny
	seedSecret(t, s, &store.Secret{
		ID:             tid("sec-ancestry-miss"),
		Key:            "ALICE_SECRET",
		EncryptedValue: "alice-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "ALICE_SECRET",
		Scope:          store.ScopeUser,
		ScopeID:        "alice-123",
		AllowProgeny:   true,
		CreatedBy:      "alice-123",
	})

	// Bob's agent — ancestry does NOT include alice
	opts := &ResolveOpts{
		AgentAncestry: []string{"bob-456", "agent-b"},
		AuthzCheck:    func(_ SecretMeta) bool { return true },
	}

	resolved, err := backend.Resolve(ctx, "", "", "", opts)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	for _, sv := range resolved {
		if sv.Name == "ALICE_SECRET" {
			t.Error("agent with wrong ancestry should not receive alice's progeny secret")
		}
	}
}

// TestLocalBackend_ResolveProgeny_DeniedByPolicyCheck verifies that even when
// allowProgeny=true and ancestry matches, a deny from the policy engine
// prevents the secret from being included.
func TestLocalBackend_ResolveProgeny_DeniedByPolicyCheck(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	seedSecret(t, s, &store.Secret{
		ID:             tid("sec-policy-deny"),
		Key:            "POLICY_KEY",
		EncryptedValue: "policy-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "POLICY_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "alice-123",
		AllowProgeny:   true,
		CreatedBy:      "alice-123",
	})

	opts := &ResolveOpts{
		AgentAncestry: []string{"alice-123", "agent-a"},
		AuthzCheck:    func(_ SecretMeta) bool { return false }, // policy DENIES
	}

	resolved, err := backend.Resolve(ctx, "", "", "", opts)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	for _, sv := range resolved {
		if sv.Name == "POLICY_KEY" {
			t.Error("secret should be excluded when policy check returns false")
		}
	}
}

// TestLocalBackend_ResolveProgeny_NilOptsNoProgeny verifies that passing
// nil opts preserves the original behavior (no progeny resolution).
func TestLocalBackend_ResolveProgeny_NilOptsNoProgeny(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	seedSecret(t, s, &store.Secret{
		ID:             tid("sec-nil-opts"),
		Key:            "NIL_OPTS_KEY",
		EncryptedValue: "nil-opts-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "NIL_OPTS_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "alice-123",
		AllowProgeny:   true,
		CreatedBy:      "alice-123",
	})

	// nil opts — no progeny resolution
	resolved, err := backend.Resolve(ctx, "", "", "", nil)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}

	for _, sv := range resolved {
		if sv.Name == "NIL_OPTS_KEY" {
			t.Error("progeny secrets should not be included when opts is nil")
		}
	}
}

// TestLocalBackend_SetProgeny_RejectsNonUserScope verifies that setting
// allowProgeny=true on non-user-scoped secrets is handled correctly at
// the backend level (the API layer validates this, but the backend should
// store whatever is passed).
func TestLocalBackend_SetProgeny_AllowProgenyPersists(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	// Create with allowProgeny=true
	_, meta, err := backend.Set(ctx, &SetSecretInput{
		Name:         "PROG_TEST",
		Value:        "value",
		SecretType:   TypeEnvironment,
		Scope:        ScopeUser,
		ScopeID:      "user-1",
		AllowProgeny: true,
		CreatedBy:    "user-1",
	})
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	if !meta.AllowProgeny {
		t.Error("expected AllowProgeny=true after Set")
	}

	// Verify via GetMeta
	got, err := backend.GetMeta(ctx, "PROG_TEST", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("GetMeta failed: %v", err)
	}
	if !got.AllowProgeny {
		t.Error("expected AllowProgeny=true from GetMeta")
	}

	// Update to allowProgeny=false
	_, meta2, err := backend.Set(ctx, &SetSecretInput{
		Name:         "PROG_TEST",
		Value:        "value-2",
		SecretType:   TypeEnvironment,
		Scope:        ScopeUser,
		ScopeID:      "user-1",
		AllowProgeny: false,
		CreatedBy:    "user-1",
	})
	if err != nil {
		t.Fatalf("Set (update) failed: %v", err)
	}
	if meta2.AllowProgeny {
		t.Error("expected AllowProgeny=false after update")
	}
}

// ============================================================================
// Encryption Tests
// ============================================================================

// TestLocalBackend_EncryptionAtRest verifies that values stored via Set() are
// actually encrypted in the database (not stored as plaintext).
func TestLocalBackend_EncryptionAtRest(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	plaintext := "super-secret-api-key"
	_, _, err := backend.Set(ctx, &SetSecretInput{
		Name:       "ENCRYPTED_KEY",
		Value:      plaintext,
		SecretType: TypeEnvironment,
		Scope:      ScopeUser,
		ScopeID:    "user-1",
	})
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	// Read the raw value from the store (bypassing decryption)
	rawValue, err := s.GetSecretValue(ctx, "ENCRYPTED_KEY", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("GetSecretValue failed: %v", err)
	}

	// The raw stored value must NOT be the plaintext
	if rawValue == plaintext {
		t.Error("stored value must not be plaintext — encryption is not happening")
	}

	// It should have the encrypted prefix
	if len(rawValue) < 7 || rawValue[:7] != "enc:v1:" {
		t.Errorf("stored value should have enc:v1: prefix, got %q", rawValue[:min(20, len(rawValue))])
	}

	// Reading back through the backend should return the original plaintext
	sv, err := backend.Get(ctx, "ENCRYPTED_KEY", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if sv.Value != plaintext {
		t.Errorf("expected decrypted value %q, got %q", plaintext, sv.Value)
	}
}

// TestLocalBackend_LegacyPlaintextMigration verifies that secrets stored as
// plaintext (without the enc:v1: prefix) are still readable. This ensures
// backward compatibility during migration.
func TestLocalBackend_LegacyPlaintextMigration(t *testing.T) {
	backend, s := createTestBackend(t)
	ctx := context.Background()

	// Seed a legacy plaintext secret directly into the store
	seedSecret(t, s, &store.Secret{
		ID:             tid("legacy-1"),
		Key:            "LEGACY_KEY",
		EncryptedValue: "legacy-plaintext-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "LEGACY_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})

	// Get should return the plaintext value (legacy compatibility)
	sv, err := backend.Get(ctx, "LEGACY_KEY", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if sv.Value != "legacy-plaintext-value" {
		t.Errorf("expected %q, got %q", "legacy-plaintext-value", sv.Value)
	}

	// Resolve should also return the plaintext value
	resolved, err := backend.Resolve(ctx, "user-1", "", "", nil)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	found := false
	for _, r := range resolved {
		if r.Name == "LEGACY_KEY" {
			found = true
			if r.Value != "legacy-plaintext-value" {
				t.Errorf("Resolve: expected %q, got %q", "legacy-plaintext-value", r.Value)
			}
		}
	}
	if !found {
		t.Error("LEGACY_KEY not found in resolved secrets")
	}
}

// TestLocalBackend_NoEncryptionKeyFallback verifies that when no shared secret
// is provided, the backend stores values as plaintext (dev/testing mode).
func TestLocalBackend_NoEncryptionKeyFallback(t *testing.T) {
	s := createTestStore(t)
	backend := NewLocalBackend(s, "test-hub-id", "") // empty secret = no encryption
	ctx := context.Background()

	plaintext := "unencrypted-value"
	_, _, err := backend.Set(ctx, &SetSecretInput{
		Name:       "PLAIN_KEY",
		Value:      plaintext,
		SecretType: TypeEnvironment,
		Scope:      ScopeUser,
		ScopeID:    "user-1",
	})
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	// Without an encryption key, the value should be stored as plaintext
	rawValue, err := s.GetSecretValue(ctx, "PLAIN_KEY", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("GetSecretValue failed: %v", err)
	}
	if rawValue != plaintext {
		t.Errorf("without encryption key, value should be stored as plaintext; got %q", rawValue)
	}
}

// ============================================================================
// Ciphertext-Leak Prevention Tests
// ============================================================================

// TestLocalBackend_DecryptStoreSecret_NilKeyEncryptedValue verifies that
// decryptStoreSecret returns an error (not raw ciphertext) when the encryption
// key is nil but the stored value has the enc:v1: prefix.
func TestLocalBackend_DecryptStoreSecret_NilKeyEncryptedValue(t *testing.T) {
	s := createTestStore(t)
	backend := NewLocalBackend(s, "test-hub-id", "") // nil encryption key
	ctx := context.Background()

	// Seed a secret with an enc:v1:-prefixed value directly into the store,
	// simulating a value that was encrypted by a previous deployment that
	// had an encryption key configured.
	seedSecret(t, s, &store.Secret{
		ID:             tid("enc-no-key-1"),
		Key:            "ENCRYPTED_SECRET",
		EncryptedValue: wellFormedV1Fixture(t),
		SecretType:     store.SecretTypeEnvironment,
		Target:         "ENCRYPTED_SECRET",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})

	_, err := backend.Get(ctx, "ENCRYPTED_SECRET", ScopeUser, "user-1")
	if err == nil {
		t.Fatal("expected error when encryption key is nil but value is encrypted; got nil")
	}
	if !errors.Is(err, ErrNoDecryptionKey) {
		t.Errorf("expected ErrNoDecryptionKey, got: %v", err)
	}
}

// wellFormedV1Fixture is a well-formed enc:v1: value sealed under a
// synthetic key no backend in these tests holds.
func wellFormedV1Fixture(t *testing.T) string {
	t.Helper()
	v, err := EncryptValue("fake-sealed-value", DeriveLocalEncryptionKey("FAKE-unrelated-test-secret"))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestLocalBackend_DecryptStoreSecret_NilKeyPlaintextValue verifies that
// decryptStoreSecret still returns plaintext values when the encryption key
// is nil (legacy/dev mode).
func TestLocalBackend_DecryptStoreSecret_NilKeyPlaintextValue(t *testing.T) {
	s := createTestStore(t)
	backend := NewLocalBackend(s, "test-hub-id", "") // nil encryption key
	ctx := context.Background()

	seedSecret(t, s, &store.Secret{
		ID:             tid("plain-no-key-1"),
		Key:            "PLAIN_SECRET",
		EncryptedValue: "my-plaintext-value",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "PLAIN_SECRET",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})

	sv, err := backend.Get(ctx, "PLAIN_SECRET", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("expected no error for plaintext value with nil key, got: %v", err)
	}
	if sv.Value != "my-plaintext-value" {
		t.Errorf("expected %q, got %q", "my-plaintext-value", sv.Value)
	}
}

// TestLocalBackend_DecryptRawValue_NilKeyEncryptedValue verifies that
// decryptRawValue returns an error (not raw ciphertext) when the encryption
// key is nil but the value has the enc:v1: prefix.
func TestLocalBackend_DecryptRawValue_NilKeyEncryptedValue(t *testing.T) {
	s := createTestStore(t)
	backend := NewLocalBackend(s, "test-hub-id", "") // nil encryption key

	encrypted := wellFormedV1Fixture(t)
	value, err := backend.decryptRawValue(encrypted)
	if err == nil {
		t.Fatal("expected error when encryption key is nil but value is encrypted; got nil")
	}
	if value != "" {
		t.Errorf("expected empty string on error, got %q", value)
	}
	if !errors.Is(err, ErrNoDecryptionKey) {
		t.Errorf("expected ErrNoDecryptionKey, got: %v", err)
	}

	// Also verify via Resolve: the encrypted value is neither leaked nor
	// silently skipped; the resolution fails with the typed error.
	seedSecret(t, s, &store.Secret{
		ID:             tid("resolve-enc-no-key"),
		Key:            "LEAKED_SECRET",
		EncryptedValue: encrypted,
		SecretType:     store.SecretTypeEnvironment,
		Target:         "LEAKED_SECRET",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})

	ctx := context.Background()
	resolved, err := backend.Resolve(ctx, "user-1", "", "", nil)
	if !errors.Is(err, ErrResolveDecrypt) || resolved != nil {
		t.Fatalf("Resolve = %d secrets, %v; want ErrResolveDecrypt", len(resolved), err)
	}
	if !strings.Contains(err.Error(), "LEAKED_SECRET (no_decryption_key)") {
		t.Errorf("error does not name the key and classification: %v", err)
	}
}

// TestLocalBackend_DecryptRawValue_CorruptCiphertextReturnsError verifies
// that decryptRawValue returns a non-nil error and an empty string for
// ciphertext that fails AES-GCM authentication, rather than
// silently returning ("", nil) as if the value were legitimately empty.
// Reverting the fix at localbackend.go (restoring `return "", nil` on a
// decrypt failure) turns this test red.
func TestLocalBackend_DecryptRawValue_CorruptCiphertextReturnsError(t *testing.T) {
	backend, _ := createTestBackend(t)

	// enc:v1: prefixed, valid base64, but not a value EncryptValue ever
	// produced: it decodes but fails AES-GCM authentication.
	corrupt := EncryptedPrefix + base64.StdEncoding.EncodeToString(make([]byte, 32))

	value, err := backend.decryptRawValue(corrupt)
	if err == nil {
		t.Fatal("expected a decrypt error for corrupt ciphertext, got nil")
	}
	if value != "" {
		t.Errorf("expected empty value on decrypt failure, got %q", value)
	}
}

// TestLocalBackend_DecryptRawValue_NilKeyPlaintextValue verifies that
// decryptRawValue still returns plaintext values when the encryption key
// is nil (legacy path).
func TestLocalBackend_DecryptRawValue_NilKeyPlaintextValue(t *testing.T) {
	backend := NewLocalBackendWithCipher(nil, "test-hub-id", NewLegacyValueCipher("")) // disabled cipher

	value, err := backend.decryptRawValue("plain-legacy-value")
	if err != nil {
		t.Fatalf("expected no error for plaintext value with nil key, got: %v", err)
	}
	if value != "plain-legacy-value" {
		t.Errorf("expected %q, got %q", "plain-legacy-value", value)
	}
}

// =============================================================================
// UpdateMeta tests
// =============================================================================

func TestLocalBackend_UpdateMeta(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	// Create a secret first
	_, _, err := backend.Set(ctx, &SetSecretInput{
		Name:          "META_SECRET",
		Value:         "original-value",
		SecretType:    TypeEnvironment,
		Scope:         ScopeUser,
		ScopeID:       "user-1",
		Description:   "Original description",
		InjectionMode: "as_needed",
		CreatedBy:     "user-1",
		UpdatedBy:     "user-1",
	})
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	// Update description only
	newDesc := "Updated description"
	meta, err := backend.UpdateMeta(ctx, &UpdateMetaInput{
		Name:        "META_SECRET",
		Scope:       ScopeUser,
		ScopeID:     "user-1",
		Description: &newDesc,
		UpdatedBy:   "user-1",
	})
	if err != nil {
		t.Fatalf("UpdateMeta failed: %v", err)
	}
	if meta.Description != "Updated description" {
		t.Errorf("expected description %q, got %q", "Updated description", meta.Description)
	}

	// Verify the secret value is unchanged
	sv, err := backend.Get(ctx, "META_SECRET", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("Get after UpdateMeta failed: %v", err)
	}
	if sv.Value != "original-value" {
		t.Errorf("expected value to be unchanged %q, got %q", "original-value", sv.Value)
	}
}

func TestLocalBackend_UpdateMeta_NotFound(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	newDesc := "test"
	_, err := backend.UpdateMeta(ctx, &UpdateMetaInput{
		Name:        "NONEXISTENT",
		Scope:       ScopeUser,
		ScopeID:     "user-1",
		Description: &newDesc,
	})
	if err != store.ErrNotFound {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestLocalBackend_UpdateMeta_VersionUnchanged(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	// Create a secret
	_, meta1, err := backend.Set(ctx, &SetSecretInput{
		Name:       "VERSION_META",
		Value:      "value",
		SecretType: TypeFile,
		Target:     "~/.codex/auth.json",
		Scope:      ScopeProject,
		ScopeID:    "project-1",
	})
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	// Metadata-only update must leave Version unchanged so toggling description
	// or allowAuthRefresh does not spuriously break Layer 2 CAS writes.
	newDesc := "Updated"
	allowRefresh := true
	meta2, err := backend.UpdateMeta(ctx, &UpdateMetaInput{
		Name:             "VERSION_META",
		Scope:            ScopeProject,
		ScopeID:          "project-1",
		Description:      &newDesc,
		AllowAuthRefresh: &allowRefresh,
	})
	if err != nil {
		t.Fatalf("UpdateMeta failed: %v", err)
	}
	if meta2.Version != meta1.Version {
		t.Errorf("expected version to stay unchanged on metadata-only update: v1=%d, v2=%d", meta1.Version, meta2.Version)
	}
	if !meta2.AllowAuthRefresh {
		t.Errorf("expected AllowAuthRefresh=true after UpdateMeta")
	}
}

func TestLocalBackend_UpdateMeta_PartialFields(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	// Create a secret with multiple metadata fields
	_, _, err := backend.Set(ctx, &SetSecretInput{
		Name:          "PARTIAL_META",
		Value:         "secret-value",
		SecretType:    TypeEnvironment,
		Scope:         ScopeUser,
		ScopeID:       "user-1",
		Description:   "Original",
		InjectionMode: "as_needed",
		AllowProgeny:  false,
	})
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	// Update only injection mode — description and AllowProgeny should remain unchanged
	meta, err := backend.UpdateMeta(ctx, &UpdateMetaInput{
		Name:          "PARTIAL_META",
		Scope:         ScopeUser,
		ScopeID:       "user-1",
		InjectionMode: "always",
	})
	if err != nil {
		t.Fatalf("UpdateMeta failed: %v", err)
	}

	if meta.InjectionMode != "always" {
		t.Errorf("expected injectionMode %q, got %q", "always", meta.InjectionMode)
	}
	if meta.Description != "Original" {
		t.Errorf("expected description to remain %q, got %q", "Original", meta.Description)
	}
	if meta.AllowProgeny != false {
		t.Errorf("expected allowProgeny to remain false, got %v", meta.AllowProgeny)
	}

	// Now update AllowProgeny only
	allowTrue := true
	meta2, err := backend.UpdateMeta(ctx, &UpdateMetaInput{
		Name:         "PARTIAL_META",
		Scope:        ScopeUser,
		ScopeID:      "user-1",
		AllowProgeny: &allowTrue,
	})
	if err != nil {
		t.Fatalf("UpdateMeta (progeny) failed: %v", err)
	}
	if !meta2.AllowProgeny {
		t.Error("expected allowProgeny to be true after update")
	}
	if meta2.InjectionMode != "always" {
		t.Errorf("expected injectionMode to remain %q, got %q", "always", meta2.InjectionMode)
	}

	// Verify value is still intact
	sv, err := backend.Get(ctx, "PARTIAL_META", ScopeUser, "user-1")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if sv.Value != "secret-value" {
		t.Errorf("expected value unchanged %q, got %q", "secret-value", sv.Value)
	}
}

// TestLocalBackend_StaleWriterPolicyMismatch: once the database encryption
// policy fences writers to another key, a backend whose cipher is stale
// gets store.ErrEncryptionPolicyMismatch and nothing is written; a current
// writer succeeds (ptone/scion#1530 §6).
func TestLocalBackend_StaleWriterPolicyMismatch(t *testing.T) {
	st, err := newTestStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	applied, err := st.UpdateEncryptionPolicy(ctx, 0, store.EncryptionPolicy{
		Generation: 1, MinReaderVersion: store.EncryptionPolicyMinReaderVersion,
		AllowedWriteKIDs: []string{"k2"}, RequiredReadKIDs: []string{"k2"}, State: store.EncryptionPolicyPrepared,
	})
	if err != nil || !applied {
		t.Fatalf("policy: %v %v", applied, err)
	}
	stale := NewLocalBackend(st, "hub-1", "FAKE-stale-legacy-secret")
	_, _, err = stale.Set(ctx, &SetSecretInput{Name: "STALE", Value: "fake-value", Scope: ScopeUser, ScopeID: "u1"})
	if !errors.Is(err, store.ErrEncryptionPolicyMismatch) {
		t.Fatalf("stale legacy writer: err = %v, want ErrEncryptionPolicyMismatch", err)
	}
	if _, err := st.GetSecret(ctx, "STALE", ScopeUser, "u1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused write stored a row: %v", err)
	}
	k1 := ciphertestRing(t, "k1")
	if _, _, err := NewLocalBackendWithCipher(st, "hub-1", k1).Set(ctx, &SetSecretInput{Name: "STALE", Value: "fake-value", Scope: ScopeUser, ScopeID: "u1"}); !errors.Is(err, store.ErrEncryptionPolicyMismatch) {
		t.Fatalf("stale v2 writer: err = %v, want ErrEncryptionPolicyMismatch", err)
	}
	k2 := ciphertestRing(t, "k2")
	b := NewLocalBackendWithCipher(st, "hub-1", k2)
	if _, _, err := b.Set(ctx, &SetSecretInput{Name: "CURRENT", Value: "fake-value", Scope: ScopeUser, ScopeID: "u1"}); err != nil {
		t.Fatalf("current writer: %v", err)
	}
	sv, err := b.Get(ctx, "CURRENT", ScopeUser, "u1")
	if err != nil || sv.Value != "fake-value" {
		t.Fatalf("Get = %v, %v", sv, err)
	}
}

// ciphertestRing is a managed v2 cipher whose only key is a synthetic
// 32-byte key for kid (the internal tests cannot import ciphertest).
func ciphertestRing(t *testing.T, kid string) *ValueCipher {
	t.Helper()
	key := base64.StdEncoding.EncodeToString([]byte(("FAKE-KEY-" + kid + "-00000000000000000000000000")[:32]))
	doc := `{"schema":1,"revision":"internal-test","signing":{"active":"legacy","emit":"legacy",` +
		`"keys":[{"id":"legacy","secret":"FAKE-test-only-signing-secret-0000000000","sign_until":null,"verify_until":null}],` +
		`"legacy_read_ids":["legacy"]},"encryption":{"active":"` + kid + `","write_format":"v2",` +
		`"keys":[{"id":"` + kid + `","key_b64":"` + key + `"}],"legacy_v1_read_ids":[]}}`
	k, err := keyring.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse synthetic keyring: %v", err)
	}
	c, err := NewValueCipher(k)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestLocalBackend_ReferenceOnlyRowsInManagedMode: a reference-only row
// (empty value, non-empty SecretRef, as the GCP backend writes) holds no
// local payload, so a managed cipher does not decrypt it: Get and Resolve
// read it as the empty value instead of failing with
// plaintext_not_admitted, while a real plaintext row still fails closed.
func TestLocalBackend_ReferenceOnlyRowsInManagedMode(t *testing.T) {
	st, err := newTestStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	seedSecret(t, st, &store.Secret{ID: tid("ref-only-row"), Key: "REF_ONLY", EncryptedValue: "",
		SecretRef: "gcpsm:projects/fake/secrets/ref-only", SecretType: store.SecretTypeEnvironment,
		Target: "REF_ONLY", Scope: store.ScopeProject, ScopeID: "project-1"})
	b := NewLocalBackendWithCipher(st, "hub-1", ciphertestRing(t, "k2"))
	sv, err := b.Get(ctx, "REF_ONLY", ScopeProject, "project-1")
	if err != nil || sv.Value != "" {
		t.Fatalf("Get(reference-only) = %v, %v; want the empty value", sv, err)
	}
	resolved, err := b.Resolve(ctx, "", "project-1", "", nil)
	if err != nil {
		t.Fatalf("Resolve with a reference-only row: %v", err)
	}
	if len(resolved) != 1 || resolved[0].Name != "REF_ONLY" {
		t.Fatalf("resolved = %+v", resolved)
	}

	// An empty value WITHOUT a ref is plaintext and still fails closed.
	seedSecret(t, st, &store.Secret{ID: tid("empty-plain-row"), Key: "EMPTY_PLAIN", EncryptedValue: "",
		SecretType: store.SecretTypeEnvironment, Target: "EMPTY_PLAIN", Scope: store.ScopeProject, ScopeID: "project-1"})
	_, err = b.Resolve(ctx, "", "project-1", "", nil)
	if !errors.Is(err, ErrResolveDecrypt) || !strings.Contains(err.Error(), "EMPTY_PLAIN (plaintext_not_admitted)") {
		t.Fatalf("Resolve with an empty plaintext row: %v", err)
	}
}
