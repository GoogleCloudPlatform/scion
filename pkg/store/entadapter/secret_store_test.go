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
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestSecretStore(t *testing.T) *SecretStore {
	t.Helper()
	client := enttest.NewClient(t)
	return NewSecretStore(client)
}

// =============================================================================
// Secret tests
// =============================================================================

func TestCreateAndGetSecret(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	sec := &store.Secret{
		ID:             uuid.New().String(),
		Key:            "API_KEY",
		EncryptedValue: "enc-value",
		Scope:          store.ScopeUser,
		ScopeID:        uuid.New().String(),
		Description:    "an api key",
		AllowProgeny:   true,
		CreatedBy:      uuid.New().String(),
	}
	require.NoError(t, ss.CreateSecret(ctx, sec))

	// Defaults are applied on create.
	assert.Equal(t, store.SecretTypeEnvironment, sec.SecretType)
	assert.Equal(t, store.InjectionModeAsNeeded, sec.InjectionMode)
	assert.Equal(t, "API_KEY", sec.Target, "empty target should default to key")
	assert.Equal(t, 1, sec.Version)
	assert.False(t, sec.Created.IsZero())

	got, err := ss.GetSecret(ctx, "API_KEY", store.ScopeUser, sec.ScopeID)
	require.NoError(t, err)
	assert.Equal(t, sec.ID, got.ID)
	assert.Equal(t, "enc-value", got.EncryptedValue)
	assert.Equal(t, "API_KEY", got.Target)
	assert.True(t, got.AllowProgeny)
	assert.Equal(t, 1, got.Version)
}

func TestGetSecretNotFound(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	_, err := ss.GetSecret(ctx, "missing", store.ScopeUser, uuid.New().String())
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestCreateSecretDuplicate(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{ID: uuid.New().String(), Key: "DUP", EncryptedValue: "v", Scope: store.ScopeUser, ScopeID: scopeID}
	require.NoError(t, ss.CreateSecret(ctx, sec))

	dup := &store.Secret{ID: uuid.New().String(), Key: "DUP", EncryptedValue: "v2", Scope: store.ScopeUser, ScopeID: scopeID}
	err := ss.CreateSecret(ctx, dup)
	assert.ErrorIs(t, err, store.ErrAlreadyExists)
}

func TestUpdateSecretIncrementsVersion(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{ID: uuid.New().String(), Key: "K", EncryptedValue: "v1", Scope: store.ScopeProject, ScopeID: scopeID}
	require.NoError(t, ss.CreateSecret(ctx, sec))
	require.Equal(t, 1, sec.Version)

	sec.EncryptedValue = "v2"
	require.NoError(t, ss.UpdateSecret(ctx, sec))
	assert.Equal(t, 2, sec.Version)

	got, err := ss.GetSecret(ctx, "K", store.ScopeProject, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "v2", got.EncryptedValue)
	assert.Equal(t, 2, got.Version)
}

func TestUpdateSecretNotFound(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	sec := &store.Secret{Key: "ghost", EncryptedValue: "v", Scope: store.ScopeUser, ScopeID: uuid.New().String()}
	err := ss.UpdateSecret(ctx, sec)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestUpsertSecret(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{ID: uuid.New().String(), Key: "UP", EncryptedValue: "v1", Scope: store.ScopeUser, ScopeID: scopeID, CreatedBy: "creator"}

	created, err := ss.UpsertSecret(ctx, sec)
	require.NoError(t, err)
	assert.True(t, created, "first upsert should create")

	// Second upsert updates, preserving identity and creation metadata.
	upd := &store.Secret{Key: "UP", EncryptedValue: "v2", Scope: store.ScopeUser, ScopeID: scopeID}
	created, err = ss.UpsertSecret(ctx, upd)
	require.NoError(t, err)
	assert.False(t, created, "second upsert should update")
	assert.Equal(t, sec.ID, upd.ID, "ID preserved across upsert")
	assert.Equal(t, "creator", upd.CreatedBy, "createdBy preserved across upsert")

	got, err := ss.GetSecret(ctx, "UP", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "v2", got.EncryptedValue)
	assert.Equal(t, 2, got.Version)
}

// =============================================================================
// UpdateSecretRefIfMatches (ptone/scion#2152 round-3 review finding 7;
// version-awareness added for round-4 review finding 1)
//
// These test the CAS directly, independent of the GCPBackend resync logic
// built on top of it, since the NULL-vs-empty-string handling below was
// itself the source of a self-caught bug during ptone/scion#2171's development:
// secret_ref is field.String("secret_ref").Optional(), so a record that
// never had a ref persists SQL NULL, not "". entsecret.SecretRefEQ("")
// compiles to "secret_ref = ''", which never matches NULL, so a CAS keyed on
// expectedRef="" needs SecretRefIsNil() or it silently never applies to
// exactly the never-migrated records this method exists to fix.
//
// The CAS also matches on expectedVersion, not just expectedRef, so a
// same-ref rotation (a write that bumps Version but re-asserts the exact
// same ref string -- e.g. an old binary rewriting a secret through the
// legacy name) is detected too; a ref-only predicate would miss it entirely.
// =============================================================================

func TestUpdateSecretRefIfMatches_NilRefMatchesEmptyExpected(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{ID: uuid.New().String(), Key: "CAS_NIL", EncryptedValue: "v", Scope: store.ScopeUser, ScopeID: scopeID}
	require.NoError(t, ss.CreateSecret(ctx, sec))
	require.Empty(t, sec.SecretRef, "a never-migrated secret has no ref")
	require.Equal(t, 1, sec.Version)

	applied, err := ss.UpdateSecretRefIfMatches(ctx, "CAS_NIL", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: sec.ID, Ref: "", Version: 1, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/new")
	require.NoError(t, err)
	assert.True(t, applied, "CAS with expectedRef=\"\" must match a SQL-NULL secret_ref")

	got, err := ss.GetSecret(ctx, "CAS_NIL", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "gcpsm:projects/p/secrets/new", got.SecretRef)
	assert.Equal(t, 2, got.Version, "a successful CAS increments Version")
}

func TestUpdateSecretRefIfMatches_EmptyExpectedDoesNotMatchNonEmptyRef(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{ID: uuid.New().String(), Key: "CAS_SET", EncryptedValue: "v", Scope: store.ScopeUser, ScopeID: scopeID, SecretRef: "gcpsm:projects/p/secrets/legacy"}
	require.NoError(t, ss.CreateSecret(ctx, sec))

	applied, err := ss.UpdateSecretRefIfMatches(ctx, "CAS_SET", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: sec.ID, Ref: "", Version: 1, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/new")
	require.NoError(t, err)
	assert.False(t, applied, "expectedRef=\"\" must not match a row whose secret_ref is already set")

	got, err := ss.GetSecret(ctx, "CAS_SET", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "gcpsm:projects/p/secrets/legacy", got.SecretRef, "ref must be untouched")
	assert.Equal(t, 1, got.Version, "Version must not bump on a CAS that doesn't apply")
}

func TestUpdateSecretRefIfMatches_MismatchFails(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{ID: uuid.New().String(), Key: "CAS_MISMATCH", EncryptedValue: "v", Scope: store.ScopeUser, ScopeID: scopeID, SecretRef: "gcpsm:projects/p/secrets/legacy"}
	require.NoError(t, ss.CreateSecret(ctx, sec))

	applied, err := ss.UpdateSecretRefIfMatches(ctx, "CAS_MISMATCH", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: sec.ID, Ref: "gcpsm:projects/p/secrets/stale-snapshot", Version: 1, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/new")
	require.NoError(t, err)
	assert.False(t, applied, "a stale expectedRef (a concurrent write already changed it) must not apply")

	got, err := ss.GetSecret(ctx, "CAS_MISMATCH", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "gcpsm:projects/p/secrets/legacy", got.SecretRef)
	assert.Equal(t, 1, got.Version)
}

// TestUpdateSecretRefIfMatches_SameRefBumpedVersionFails reproduces round-4
// review finding 1: a same-ref rotation (the ref string is unchanged, but
// something -- e.g. an old binary rewriting the value through it -- bumped
// Version) must not match a CAS keyed on the Version read before that
// rotation happened, even though the ref string alone still matches.
func TestUpdateSecretRefIfMatches_SameRefBumpedVersionFails(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{ID: uuid.New().String(), Key: "CAS_ABA", EncryptedValue: "v1", Scope: store.ScopeUser, ScopeID: scopeID, SecretRef: "gcpsm:projects/p/secrets/legacy"}
	require.NoError(t, ss.CreateSecret(ctx, sec))
	require.Equal(t, 1, sec.Version)

	// A same-ref rotation: the ref string is unchanged, but the row's
	// Version still bumps on every UpsertSecret.
	_, err := ss.UpsertSecret(ctx, &store.Secret{
		Key: "CAS_ABA", EncryptedValue: "v2-rotated", Scope: store.ScopeUser, ScopeID: scopeID, SecretRef: "gcpsm:projects/p/secrets/legacy",
	})
	require.NoError(t, err)

	// A CAS keyed on the pre-rotation ref AND version must not apply, even
	// though the ref string alone still matches the current row.
	applied, err := ss.UpdateSecretRefIfMatches(ctx, "CAS_ABA", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: sec.ID, Ref: "gcpsm:projects/p/secrets/legacy", Version: 1, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/prefixed")
	require.NoError(t, err)
	assert.False(t, applied, "a same-ref CAS must not apply once Version has moved past the expected value")

	got, err := ss.GetSecret(ctx, "CAS_ABA", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "gcpsm:projects/p/secrets/legacy", got.SecretRef, "the ref must not have been repointed")
	assert.Equal(t, 2, got.Version)

	// The CAS re-run with the correct (post-rotation) version applies.
	applied, err = ss.UpdateSecretRefIfMatches(ctx, "CAS_ABA", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: sec.ID, Ref: "gcpsm:projects/p/secrets/legacy", Version: 2, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/prefixed")
	require.NoError(t, err)
	assert.True(t, applied)
}

func TestUpdateSecretRefIfMatches_MatchApplies(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{
		ID: uuid.New().String(), Key: "CAS_MATCH", EncryptedValue: "v", Scope: store.ScopeUser, ScopeID: scopeID,
		SecretRef: "gcpsm:projects/p/secrets/legacy", Description: "keep me", AllowProgeny: true,
	}
	require.NoError(t, ss.CreateSecret(ctx, sec))

	applied, err := ss.UpdateSecretRefIfMatches(ctx, "CAS_MATCH", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: sec.ID, Ref: "gcpsm:projects/p/secrets/legacy", Version: 1, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/prefixed")
	require.NoError(t, err)
	assert.True(t, applied)

	got, err := ss.GetSecret(ctx, "CAS_MATCH", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "gcpsm:projects/p/secrets/prefixed", got.SecretRef)
	assert.Equal(t, 2, got.Version, "exactly one Version bump")
	assert.Equal(t, "v", got.EncryptedValue, "the CAS must only touch secret_ref, not the value")
	assert.Equal(t, "keep me", got.Description, "unrelated columns must be preserved")
	assert.True(t, got.AllowProgeny, "unrelated columns must be preserved")
}

func TestUpdateSecretRefIfMatches_MissingRowReturnsNoError(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	applied, err := ss.UpdateSecretRefIfMatches(ctx, "ghost", store.ScopeUser, uuid.New().String(), store.SecretRefCondition{
		ID: uuid.New().String(), Ref: "", Version: 1, SecretType: store.SecretTypeEnvironment,
	}, "gcpsm:projects/p/secrets/new")
	require.NoError(t, err, "a missing row is applied=false, not an error")
	assert.False(t, applied)
}

func TestUpdateSecretRefIfMatches_ScopeIsolation(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	userScope := uuid.New().String()
	projectScope := uuid.New().String()
	userSec := &store.Secret{ID: uuid.New().String(), Key: "SAME_KEY", EncryptedValue: "u", Scope: store.ScopeUser, ScopeID: userScope}
	require.NoError(t, ss.CreateSecret(ctx, userSec))
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{ID: uuid.New().String(), Key: "SAME_KEY", EncryptedValue: "p", Scope: store.ScopeProject, ScopeID: projectScope}))

	applied, err := ss.UpdateSecretRefIfMatches(ctx, "SAME_KEY", store.ScopeUser, userScope, store.SecretRefCondition{
		ID: userSec.ID, Ref: "", Version: 1, SecretType: userSec.SecretType,
	}, "gcpsm:projects/p/secrets/user")
	require.NoError(t, err)
	assert.True(t, applied)

	// The identically-keyed project-scope record must be untouched.
	proj, err := ss.GetSecret(ctx, "SAME_KEY", store.ScopeProject, projectScope)
	require.NoError(t, err)
	assert.Empty(t, proj.SecretRef, "a same-key record in a different scope must not be affected")
	assert.Equal(t, 1, proj.Version)
}

func TestUpdateSecretRefAndClearValueIfMatches_AppliesAndClearsValue(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{
		ID: uuid.New().String(), Key: "CAS_CLEAR", EncryptedValue: "enc-payload", Scope: store.ScopeUser, ScopeID: scopeID,
		Description: "keep me", InjectionMode: store.InjectionModeAlways, AllowProgeny: true,
	}
	require.NoError(t, ss.CreateSecret(ctx, sec))

	applied, err := ss.UpdateSecretRefAndClearValueIfMatches(ctx, "CAS_CLEAR", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: sec.ID, Ref: "", Version: 1, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/new")
	require.NoError(t, err)
	assert.True(t, applied)

	got, err := ss.GetSecret(ctx, "CAS_CLEAR", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "gcpsm:projects/p/secrets/new", got.SecretRef)
	assert.Empty(t, got.EncryptedValue, "EncryptedValue must be cleared atomically")
	assert.Equal(t, 2, got.Version)
	assert.Equal(t, "keep me", got.Description, "unrelated columns must be preserved")
	assert.Equal(t, store.InjectionModeAlways, got.InjectionMode, "unrelated columns must be preserved")
	assert.True(t, got.AllowProgeny, "unrelated columns must be preserved")
}

func TestUpdateSecretRefAndClearValueIfMatches_MismatchLeavesValueIntact(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{
		ID: uuid.New().String(), Key: "CAS_CLEAR_MISS", EncryptedValue: "keep-local-val",
		Scope: store.ScopeUser, ScopeID: scopeID, SecretRef: "gcpsm:projects/p/secrets/legacy",
	}
	require.NoError(t, ss.CreateSecret(ctx, sec))

	// Ref mismatch (same ID, version, type): must not apply and must keep EncryptedValue.
	applied, err := ss.UpdateSecretRefAndClearValueIfMatches(ctx, "CAS_CLEAR_MISS", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: sec.ID, Ref: "", Version: 1, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/new")
	require.NoError(t, err)
	assert.False(t, applied)

	// Version mismatch (same ID, ref, type): must not apply and must keep EncryptedValue.
	applied, err = ss.UpdateSecretRefAndClearValueIfMatches(ctx, "CAS_CLEAR_MISS", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: sec.ID, Ref: "gcpsm:projects/p/secrets/legacy", Version: 2, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/new")
	require.NoError(t, err)
	assert.False(t, applied)

	// Row ID mismatch (same ref, version, type — delete-and-recreate ABA): must not apply.
	applied, err = ss.UpdateSecretRefAndClearValueIfMatches(ctx, "CAS_CLEAR_MISS", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: uuid.New().String(), Ref: "gcpsm:projects/p/secrets/legacy", Version: 1, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/new")
	require.NoError(t, err)
	assert.False(t, applied)

	// SecretType mismatch (same ID, ref, version): must not apply.
	applied, err = ss.UpdateSecretRefAndClearValueIfMatches(ctx, "CAS_CLEAR_MISS", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: sec.ID, Ref: "gcpsm:projects/p/secrets/legacy", Version: 1, SecretType: store.SecretTypeFile,
	}, "gcpsm:projects/p/secrets/new")
	require.NoError(t, err)
	assert.False(t, applied)

	// Invalid UUID for expected ID: returns ErrInvalidInput.
	applied, err = ss.UpdateSecretRefAndClearValueIfMatches(ctx, "CAS_CLEAR_MISS", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: "not-a-uuid", Ref: "gcpsm:projects/p/secrets/legacy", Version: 1, SecretType: sec.SecretType,
	}, "gcpsm:projects/p/secrets/new")
	require.ErrorIs(t, err, store.ErrInvalidInput)
	assert.False(t, applied)

	// Missing row: returns applied=false, no error.
	applied, err = ss.UpdateSecretRefAndClearValueIfMatches(ctx, "ghost", store.ScopeUser, scopeID, store.SecretRefCondition{
		ID: uuid.New().String(), Ref: "", Version: 1, SecretType: store.SecretTypeEnvironment,
	}, "gcpsm:projects/p/secrets/new")
	require.NoError(t, err)
	assert.False(t, applied)

	got, err := ss.GetSecret(ctx, "CAS_CLEAR_MISS", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "gcpsm:projects/p/secrets/legacy", got.SecretRef)
	assert.Equal(t, "keep-local-val", got.EncryptedValue)
	assert.Equal(t, 1, got.Version)
}

func TestDeleteSecret(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	sec := &store.Secret{ID: uuid.New().String(), Key: "DEL", EncryptedValue: "v", Scope: store.ScopeUser, ScopeID: scopeID}
	require.NoError(t, ss.CreateSecret(ctx, sec))

	require.NoError(t, ss.DeleteSecret(ctx, "DEL", store.ScopeUser, scopeID))

	_, err := ss.GetSecret(ctx, "DEL", store.ScopeUser, scopeID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Deleting again returns ErrNotFound.
	assert.ErrorIs(t, ss.DeleteSecret(ctx, "DEL", store.ScopeUser, scopeID), store.ErrNotFound)
}

func TestDeleteSecretsByScope(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	for _, k := range []string{"A", "B", "C"} {
		require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
			ID: uuid.New().String(), Key: k, EncryptedValue: "v", Scope: store.ScopeProject, ScopeID: scopeID,
		}))
	}
	// A secret in a different scope must survive.
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
		ID: uuid.New().String(), Key: "OTHER", EncryptedValue: "v", Scope: store.ScopeProject, ScopeID: uuid.New().String(),
	}))

	n, err := ss.DeleteSecretsByScope(ctx, store.ScopeProject, scopeID)
	require.NoError(t, err)
	assert.Equal(t, 3, n)

	remaining, err := ss.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeProject, ScopeID: scopeID})
	require.NoError(t, err)
	assert.Empty(t, remaining)
}

func TestListSecretsExcludesEncryptedValue(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
		ID: uuid.New().String(), Key: "LIST", EncryptedValue: "super-secret", Scope: store.ScopeUser, ScopeID: scopeID,
	}))

	list, err := ss.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeUser, ScopeID: scopeID})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Empty(t, list[0].EncryptedValue, "ListSecrets must not expose encrypted value")
	assert.Equal(t, "LIST", list[0].Key)
}

func TestListSecretsFilterByType(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
		ID: uuid.New().String(), Key: "ENV", EncryptedValue: "v", SecretType: store.SecretTypeEnvironment, Scope: store.ScopeUser, ScopeID: scopeID,
	}))
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
		ID: uuid.New().String(), Key: "FILE", EncryptedValue: "v", SecretType: store.SecretTypeFile, Target: "/etc/x", Scope: store.ScopeUser, ScopeID: scopeID,
	}))

	files, err := ss.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeUser, ScopeID: scopeID, Type: store.SecretTypeFile})
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "FILE", files[0].Key)
	assert.Equal(t, "/etc/x", files[0].Target)
}

func TestGetSecretValue(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
		ID: uuid.New().String(), Key: "VAL", EncryptedValue: "the-value", Scope: store.ScopeUser, ScopeID: scopeID,
	}))

	v, err := ss.GetSecretValue(ctx, "VAL", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "the-value", v)

	_, err = ss.GetSecretValue(ctx, "nope", store.ScopeUser, scopeID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestScopePolymorphism verifies that identical keys in different scopes are
// independent records (no cross-scope collisions).
func TestSecretScopePolymorphism(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	userID := uuid.New().String()
	projectID := uuid.New().String()

	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{ID: uuid.New().String(), Key: "TOKEN", EncryptedValue: "user-val", Scope: store.ScopeUser, ScopeID: userID}))
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{ID: uuid.New().String(), Key: "TOKEN", EncryptedValue: "proj-val", Scope: store.ScopeProject, ScopeID: projectID}))

	u, err := ss.GetSecret(ctx, "TOKEN", store.ScopeUser, userID)
	require.NoError(t, err)
	assert.Equal(t, "user-val", u.EncryptedValue)

	p, err := ss.GetSecret(ctx, "TOKEN", store.ScopeProject, projectID)
	require.NoError(t, err)
	assert.Equal(t, "proj-val", p.EncryptedValue)
}

// TestListProgenySecretsInheritance verifies the transitive progeny-inheritance
// query: only user-scoped, allow_progeny=true secrets whose created_by is within
// the ancestor set are returned, and the encrypted value is never exposed.
func TestListProgenySecretsInheritance(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	ancestor1 := uuid.New().String()
	ancestor2 := uuid.New().String()
	stranger := uuid.New().String()

	// Eligible: user-scoped, allow_progeny, created by an ancestor.
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
		ID: uuid.New().String(), Key: "INHERIT_1", EncryptedValue: "secret-1",
		Scope: store.ScopeUser, ScopeID: ancestor1, AllowProgeny: true, CreatedBy: ancestor1,
	}))
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
		ID: uuid.New().String(), Key: "INHERIT_2", EncryptedValue: "secret-2",
		Scope: store.ScopeUser, ScopeID: ancestor2, AllowProgeny: true, CreatedBy: ancestor2,
	}))

	// Ineligible: allow_progeny=false.
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
		ID: uuid.New().String(), Key: "NO_PROGENY", EncryptedValue: "x",
		Scope: store.ScopeUser, ScopeID: ancestor1, AllowProgeny: false, CreatedBy: ancestor1,
	}))
	// Ineligible: created by a non-ancestor.
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
		ID: uuid.New().String(), Key: "STRANGER", EncryptedValue: "x",
		Scope: store.ScopeUser, ScopeID: stranger, AllowProgeny: true, CreatedBy: stranger,
	}))
	// Ineligible: wrong scope, even though allow_progeny + ancestor creator.
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{
		ID: uuid.New().String(), Key: "PROJ", EncryptedValue: "x",
		Scope: store.ScopeProject, ScopeID: uuid.New().String(), AllowProgeny: true, CreatedBy: ancestor1,
	}))

	got, err := ss.ListProgenySecrets(ctx, []string{ancestor1, ancestor2})
	require.NoError(t, err)
	require.Len(t, got, 2)

	keys := map[string]bool{}
	for _, s := range got {
		keys[s.Key] = true
		assert.Empty(t, s.EncryptedValue, "progeny secrets must not expose encrypted value")
	}
	assert.True(t, keys["INHERIT_1"])
	assert.True(t, keys["INHERIT_2"])
}

func TestListProgenySecretsEmptyAncestors(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	got, err := ss.ListProgenySecrets(ctx, nil)
	require.NoError(t, err)
	assert.Nil(t, got)
}

// TestListProgenyEnvVarsInheritance verifies the transitive progeny-inheritance
// query for env vars: only user-scoped, allow_progeny=true, injection_mode=always
// env vars whose created_by is within the ancestor set are returned.
func TestListProgenyEnvVarsInheritance(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	ancestor1 := uuid.New().String()
	ancestor2 := uuid.New().String()
	stranger := uuid.New().String()

	// Eligible: user-scoped, allow_progeny=true, injection_mode=always, created by ancestor.
	require.NoError(t, ss.CreateEnvVar(ctx, &store.EnvVar{
		ID: uuid.New().String(), Key: "INHERIT_1", Value: "val1",
		Scope: store.ScopeUser, ScopeID: ancestor1,
		InjectionMode: store.InjectionModeAlways, AllowProgeny: true, CreatedBy: ancestor1,
	}))
	require.NoError(t, ss.CreateEnvVar(ctx, &store.EnvVar{
		ID: uuid.New().String(), Key: "INHERIT_2", Value: "val2",
		Scope: store.ScopeUser, ScopeID: ancestor2,
		InjectionMode: store.InjectionModeAlways, AllowProgeny: true, CreatedBy: ancestor2,
	}))

	// Ineligible: allow_progeny=false.
	require.NoError(t, ss.CreateEnvVar(ctx, &store.EnvVar{
		ID: uuid.New().String(), Key: "NO_PROGENY", Value: "x",
		Scope: store.ScopeUser, ScopeID: ancestor1,
		InjectionMode: store.InjectionModeAlways, AllowProgeny: false, CreatedBy: ancestor1,
	}))
	// Ineligible: injection_mode=as_needed (not always).
	require.NoError(t, ss.CreateEnvVar(ctx, &store.EnvVar{
		ID: uuid.New().String(), Key: "AS_NEEDED", Value: "x",
		Scope: store.ScopeUser, ScopeID: ancestor1,
		InjectionMode: store.InjectionModeAsNeeded, AllowProgeny: true, CreatedBy: ancestor1,
	}))
	// Ineligible: created by a non-ancestor.
	require.NoError(t, ss.CreateEnvVar(ctx, &store.EnvVar{
		ID: uuid.New().String(), Key: "STRANGER", Value: "x",
		Scope: store.ScopeUser, ScopeID: stranger,
		InjectionMode: store.InjectionModeAlways, AllowProgeny: true, CreatedBy: stranger,
	}))
	// Ineligible: wrong scope (project), even though allow_progeny + ancestor creator.
	require.NoError(t, ss.CreateEnvVar(ctx, &store.EnvVar{
		ID: uuid.New().String(), Key: "PROJ_VAR", Value: "x",
		Scope: store.ScopeProject, ScopeID: uuid.New().String(),
		InjectionMode: store.InjectionModeAlways, AllowProgeny: true, CreatedBy: ancestor1,
	}))

	got, err := ss.ListProgenyEnvVars(ctx, []string{ancestor1, ancestor2})
	require.NoError(t, err)
	require.Len(t, got, 2)

	keys := map[string]bool{}
	for _, v := range got {
		keys[v.Key] = true
	}
	assert.True(t, keys["INHERIT_1"])
	assert.True(t, keys["INHERIT_2"])
}

func TestListProgenyEnvVarsEmptyAncestors(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	got, err := ss.ListProgenyEnvVars(ctx, nil)
	require.NoError(t, err)
	assert.Nil(t, got)
}

// TestListProgenyEnvVarsNearestAncestorWins verifies that when multiple
// ancestors define the same key, ListProgenyEnvVars orders rows by Key
// ascending and then nearest ancestor first (highest index in the root-first
// ancestorIDs slice), deterministically regardless of DB insertion order.
func TestListProgenyEnvVarsNearestAncestorWins(t *testing.T) {
	for _, tc := range []struct {
		name               string
		insertNearestFirst bool
	}{
		{name: "root_inserted_first", insertNearestFirst: false},
		{name: "nearest_inserted_first", insertNearestFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ss := newTestSecretStore(t)
			ctx := context.Background()

			rootAncestor := uuid.New().String()
			nearAncestor := uuid.New().String()

			rootVar := &store.EnvVar{
				ID: uuid.New().String(), Key: "TZ", Value: "America/Los_Angeles",
				Scope: store.ScopeUser, ScopeID: rootAncestor,
				InjectionMode: store.InjectionModeAlways, AllowProgeny: true, CreatedBy: rootAncestor,
			}
			nearVar := &store.EnvVar{
				ID: uuid.New().String(), Key: "TZ", Value: "Asia/Tokyo",
				Scope: store.ScopeUser, ScopeID: nearAncestor,
				InjectionMode: store.InjectionModeAlways, AllowProgeny: true, CreatedBy: nearAncestor,
			}
			otherKeyVar := &store.EnvVar{
				ID: uuid.New().String(), Key: "AAA_FIRST", Value: "from-root",
				Scope: store.ScopeUser, ScopeID: rootAncestor,
				InjectionMode: store.InjectionModeAlways, AllowProgeny: true, CreatedBy: rootAncestor,
			}

			if tc.insertNearestFirst {
				require.NoError(t, ss.CreateEnvVar(ctx, nearVar))
				require.NoError(t, ss.CreateEnvVar(ctx, rootVar))
			} else {
				require.NoError(t, ss.CreateEnvVar(ctx, rootVar))
				require.NoError(t, ss.CreateEnvVar(ctx, nearVar))
			}
			require.NoError(t, ss.CreateEnvVar(ctx, otherKeyVar))

			// Ancestry is root-first: [rootAncestor, nearAncestor].
			got, err := ss.ListProgenyEnvVars(ctx, []string{rootAncestor, nearAncestor})
			require.NoError(t, err)
			require.Len(t, got, 3)

			// Primary sort: Key ascending.
			assert.Equal(t, "AAA_FIRST", got[0].Key)
			assert.Equal(t, "TZ", got[1].Key)
			assert.Equal(t, "TZ", got[2].Key)

			// Secondary sort for the same key: nearest ancestor first.
			assert.Equal(t, nearAncestor, got[1].CreatedBy)
			assert.Equal(t, "Asia/Tokyo", got[1].Value)
			assert.Equal(t, rootAncestor, got[2].CreatedBy)
			assert.Equal(t, "America/Los_Angeles", got[2].Value)

			// Reversing the ancestry slice flips which ancestor is nearest.
			rev, err := ss.ListProgenyEnvVars(ctx, []string{nearAncestor, rootAncestor})
			require.NoError(t, err)
			require.Len(t, rev, 3)
			assert.Equal(t, "AAA_FIRST", rev[0].Key)
			assert.Equal(t, rootAncestor, rev[1].CreatedBy)
			assert.Equal(t, "America/Los_Angeles", rev[1].Value)
			assert.Equal(t, nearAncestor, rev[2].CreatedBy)
			assert.Equal(t, "Asia/Tokyo", rev[2].Value)
		})
	}
}

// =============================================================================
// EnvVar tests
// =============================================================================

func TestCreateAndGetEnvVar(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	ev := &store.EnvVar{
		ID:          uuid.New().String(),
		Key:         "LOG_LEVEL",
		Value:       "debug",
		Scope:       store.ScopeProject,
		ScopeID:     scopeID,
		Description: "logging",
		Sensitive:   true,
	}
	require.NoError(t, ss.CreateEnvVar(ctx, ev))
	assert.Equal(t, store.InjectionModeAsNeeded, ev.InjectionMode, "empty injection mode normalized")
	assert.False(t, ev.Created.IsZero())

	got, err := ss.GetEnvVar(ctx, "LOG_LEVEL", store.ScopeProject, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "debug", got.Value)
	assert.True(t, got.Sensitive)
	assert.Equal(t, "logging", got.Description)
}

func TestCreateEnvVarDuplicate(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	require.NoError(t, ss.CreateEnvVar(ctx, &store.EnvVar{ID: uuid.New().String(), Key: "X", Value: "1", Scope: store.ScopeUser, ScopeID: scopeID}))
	err := ss.CreateEnvVar(ctx, &store.EnvVar{ID: uuid.New().String(), Key: "X", Value: "2", Scope: store.ScopeUser, ScopeID: scopeID})
	assert.ErrorIs(t, err, store.ErrAlreadyExists)
}

func TestUpdateEnvVar(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	ev := &store.EnvVar{ID: uuid.New().String(), Key: "U", Value: "1", Scope: store.ScopeUser, ScopeID: scopeID}
	require.NoError(t, ss.CreateEnvVar(ctx, ev))

	ev.Value = "2"
	require.NoError(t, ss.UpdateEnvVar(ctx, ev))

	got, err := ss.GetEnvVar(ctx, "U", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "2", got.Value)
}

func TestUpdateEnvVarNotFound(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	err := ss.UpdateEnvVar(ctx, &store.EnvVar{Key: "ghost", Value: "v", Scope: store.ScopeUser, ScopeID: uuid.New().String()})
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestUpsertEnvVar(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	ev := &store.EnvVar{ID: uuid.New().String(), Key: "UP", Value: "1", Scope: store.ScopeUser, ScopeID: scopeID, CreatedBy: "creator"}

	created, err := ss.UpsertEnvVar(ctx, ev)
	require.NoError(t, err)
	assert.True(t, created)

	upd := &store.EnvVar{Key: "UP", Value: "2", Scope: store.ScopeUser, ScopeID: scopeID}
	created, err = ss.UpsertEnvVar(ctx, upd)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, ev.ID, upd.ID)
	assert.Equal(t, "creator", upd.CreatedBy)

	got, err := ss.GetEnvVar(ctx, "UP", store.ScopeUser, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "2", got.Value)
}

func TestDeleteEnvVar(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	require.NoError(t, ss.CreateEnvVar(ctx, &store.EnvVar{ID: uuid.New().String(), Key: "D", Value: "1", Scope: store.ScopeUser, ScopeID: scopeID}))
	require.NoError(t, ss.DeleteEnvVar(ctx, "D", store.ScopeUser, scopeID))
	_, err := ss.GetEnvVar(ctx, "D", store.ScopeUser, scopeID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, ss.DeleteEnvVar(ctx, "D", store.ScopeUser, scopeID), store.ErrNotFound)
}

func TestDeleteEnvVarsByScope(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	for _, k := range []string{"A", "B"} {
		require.NoError(t, ss.CreateEnvVar(ctx, &store.EnvVar{ID: uuid.New().String(), Key: k, Value: "v", Scope: store.ScopeProject, ScopeID: scopeID}))
	}
	n, err := ss.DeleteEnvVarsByScope(ctx, store.ScopeProject, scopeID)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
}

func TestListEnvVarsOrderedByKey(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	for _, k := range []string{"ZEBRA", "ALPHA", "MIKE"} {
		require.NoError(t, ss.CreateEnvVar(ctx, &store.EnvVar{ID: uuid.New().String(), Key: k, Value: "v", Scope: store.ScopeUser, ScopeID: scopeID}))
	}

	list, err := ss.ListEnvVars(ctx, store.EnvVarFilter{Scope: store.ScopeUser, ScopeID: scopeID})
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, []string{"ALPHA", "MIKE", "ZEBRA"}, []string{list[0].Key, list[1].Key, list[2].Key})
}

// =============================================================================
// UpdateSecretValueIfVersion: value compare-and-swap on Version.
// =============================================================================

func TestUpdateSecretValueIfVersion(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()
	scopeID := uuid.New().String()
	sec := &store.Secret{ID: uuid.New().String(), Key: "VAL_CAS", EncryptedValue: "v1", Scope: store.ScopeHub, ScopeID: scopeID, Description: "keep"}
	require.NoError(t, ss.CreateSecret(ctx, sec))
	require.Equal(t, 1, sec.Version)

	// Matching version applies and bumps Version; other columns are kept.
	applied, err := ss.UpdateSecretValueIfVersion(ctx, "VAL_CAS", store.ScopeHub, scopeID, 1, "v2")
	require.NoError(t, err)
	assert.True(t, applied)
	val, err := ss.GetSecretValue(ctx, "VAL_CAS", store.ScopeHub, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "v2", val)
	got, err := ss.GetSecret(ctx, "VAL_CAS", store.ScopeHub, scopeID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.Version, "a successful CAS increments Version")
	assert.Equal(t, "keep", got.Description, "other columns are untouched")

	// A stale version does not apply and changes nothing.
	applied, err = ss.UpdateSecretValueIfVersion(ctx, "VAL_CAS", store.ScopeHub, scopeID, 1, "stale")
	require.NoError(t, err)
	assert.False(t, applied, "a stale expectedVersion must not apply")
	val, err = ss.GetSecretValue(ctx, "VAL_CAS", store.ScopeHub, scopeID)
	require.NoError(t, err)
	assert.Equal(t, "v2", val, "value must be untouched")
	got, err = ss.GetSecret(ctx, "VAL_CAS", store.ScopeHub, scopeID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.Version, "Version must not bump on a CAS that doesn't apply")

	// A missing row reports applied=false without error.
	applied, err = ss.UpdateSecretValueIfVersion(ctx, "ghost", store.ScopeHub, scopeID, 1, "x")
	require.NoError(t, err)
	assert.False(t, applied)
}

// TestUpdateSecretValueIfVersion_ConcurrentSameVersion: two writers racing
// with the same expected version; exactly one applies.
func TestUpdateSecretValueIfVersion_ConcurrentSameVersion(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()
	scopeID := uuid.New().String()
	require.NoError(t, ss.CreateSecret(ctx, &store.Secret{ID: uuid.New().String(), Key: "VAL_CAS_RACE", EncryptedValue: "v1", Scope: store.ScopeHub, ScopeID: scopeID}))

	values := []string{"a", "b"}
	results := make([]bool, len(values))
	errs := make([]error, len(values))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, v := range values {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = ss.UpdateSecretValueIfVersion(ctx, "VAL_CAS_RACE", store.ScopeHub, scopeID, 1, v)
		}()
	}
	close(start)
	wg.Wait()

	winner := -1
	for i := range values {
		require.NoError(t, errs[i])
		if results[i] {
			require.Equal(t, -1, winner, "both writers applied")
			winner = i
		}
	}
	require.NotEqual(t, -1, winner, "neither writer applied")
	got, err := ss.GetSecret(ctx, "VAL_CAS_RACE", store.ScopeHub, scopeID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.Version)
	assert.Equal(t, values[winner], got.EncryptedValue, "the stored value is the winner's")
}

// TestAttributeUserSecretToOwner: the repair write moves created_by to
// scope_id on a matching user-scope row and changes nothing else; a value
// write since the row was read does not stop it; a different created_by, a
// non-user row or a missing row is not applied and is not an error.
func TestAttributeUserSecretToOwner(t *testing.T) {
	ss := newTestSecretStore(t)
	ctx := context.Background()
	owner := uuid.New().String()
	legacy := "agent:" + uuid.New().String()

	newRow := func(key, scope, scopeID string) *store.Secret {
		sec := &store.Secret{
			ID: uuid.New().String(), Key: key, EncryptedValue: "enc-" + key,
			Scope: scope, ScopeID: scopeID, AllowProgeny: scope == store.ScopeUser, CreatedBy: legacy,
		}
		require.NoError(t, ss.CreateSecret(ctx, sec))
		got, err := ss.GetSecret(ctx, key, scope, scopeID)
		require.NoError(t, err)
		return got
	}

	t.Run("applies and preserves every other column", func(t *testing.T) {
		before := newRow("APPLY_KEY", store.ScopeUser, owner)
		applied, err := ss.AttributeUserSecretToOwner(ctx, before.ID, legacy)
		require.NoError(t, err)
		require.True(t, applied)
		after, err := ss.GetSecret(ctx, "APPLY_KEY", store.ScopeUser, owner)
		require.NoError(t, err)
		assert.Equal(t, owner, after.CreatedBy)
		assert.Equal(t, before.Version, after.Version, "the version is not incremented")
		assert.True(t, before.Updated.Equal(after.Updated), "the updated timestamp is preserved")
		assert.Equal(t, before.EncryptedValue, after.EncryptedValue)
		assert.Equal(t, before.UpdatedBy, after.UpdatedBy)
		assert.Equal(t, before.AllowProgeny, after.AllowProgeny)

		again, err := ss.AttributeUserSecretToOwner(ctx, before.ID, legacy)
		require.NoError(t, err)
		assert.False(t, again, "a second write finds created_by changed")
	})

	t.Run("a value write since the read does not stop it", func(t *testing.T) {
		row := newRow("REFRESHED_KEY", store.ScopeUser, owner)
		applied, err := ss.UpdateSecretValueIfVersion(ctx, "REFRESHED_KEY", store.ScopeUser, owner, row.Version, "enc-refreshed")
		require.NoError(t, err)
		require.True(t, applied)
		applied, err = ss.AttributeUserSecretToOwner(ctx, row.ID, legacy)
		require.NoError(t, err)
		assert.True(t, applied)
		got, err := ss.GetSecret(ctx, "REFRESHED_KEY", store.ScopeUser, owner)
		require.NoError(t, err)
		assert.Equal(t, owner, got.CreatedBy)
		assert.Equal(t, "enc-refreshed", got.EncryptedValue)
		assert.Equal(t, row.Version+1, got.Version)
	})

	t.Run("different created_by", func(t *testing.T) {
		row := newRow("OTHER_KEY", store.ScopeUser, owner)
		applied, err := ss.AttributeUserSecretToOwner(ctx, row.ID, "agent:"+uuid.New().String())
		require.NoError(t, err)
		assert.False(t, applied)
		got, err := ss.GetSecret(ctx, "OTHER_KEY", store.ScopeUser, owner)
		require.NoError(t, err)
		assert.Equal(t, legacy, got.CreatedBy)
	})

	t.Run("project scope", func(t *testing.T) {
		project := uuid.New().String()
		row := newRow("PROJECT_KEY", store.ScopeProject, project)
		applied, err := ss.AttributeUserSecretToOwner(ctx, row.ID, legacy)
		require.NoError(t, err)
		assert.False(t, applied)
		got, err := ss.GetSecret(ctx, "PROJECT_KEY", store.ScopeProject, project)
		require.NoError(t, err)
		assert.Equal(t, legacy, got.CreatedBy)
	})

	t.Run("missing row", func(t *testing.T) {
		applied, err := ss.AttributeUserSecretToOwner(ctx, uuid.New().String(), legacy)
		require.NoError(t, err)
		assert.False(t, applied)
	})
}
