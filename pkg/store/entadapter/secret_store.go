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

package entadapter

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	entenvvar "github.com/GoogleCloudPlatform/scion/pkg/ent/envvar"
	entsecret "github.com/GoogleCloudPlatform/scion/pkg/ent/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SecretStore implements store.SecretStore and store.EnvVarStore using Ent ORM.
//
// Secrets and env vars are polymorphically scoped to different entity types
// (hub/user/project/runtime_broker) via the (scope, scope_id) pair, so there
// are no FK edges; lookups are keyed by the (key, scope, scope_id) triple,
// mirroring the legacy SQLite implementation.
type SecretStore struct {
	client *ent.Client
	// inTx is set when client wraps the ambient WithTx transaction
	// (newTxCompositeStore), so fenced writes run on it directly.
	inTx bool
	// txFencedWrite records that a fenced secret write ran in the ambient
	// transaction (inTx only); a later policy or migration transition in
	// that transaction is refused (store.ErrPolicyTransitionAfterFencedWrite).
	txFencedWrite atomic.Bool
}

// runFencedWrite runs fn, a fenced secret write, in its own transaction
// or the ambient one, recording the latter for runTransition.
func (s *SecretStore) runFencedWrite(ctx context.Context, fn func(c *ent.Client) error) error {
	if s.inTx {
		s.txFencedWrite.Store(true)
	}
	return runInEntTx(ctx, s.client, s.inTx, fn)
}

// NewSecretStore creates a new Ent-backed SecretStore.
func NewSecretStore(client *ent.Client) *SecretStore {
	return &SecretStore{client: client}
}

// =============================================================================
// Secret operations
// =============================================================================

// entSecretRowToStore converts an Ent Secret entity to a store.Secret model.
// When includeValue is false the EncryptedValue is left empty, matching the
// SQLite listing queries that never select the encrypted payload.
func entSecretRowToStore(e *ent.Secret, includeValue bool) store.Secret {
	s := store.Secret{
		ID:               e.ID.String(),
		Key:              e.Key,
		SecretRef:        e.SecretRef,
		SecretType:       string(e.SecretType),
		Target:           e.Target,
		Scope:            e.Scope,
		ScopeID:          e.ScopeID,
		Description:      e.Description,
		InjectionMode:    string(e.InjectionMode),
		AllowProgeny:     e.AllowProgeny,
		AllowAuthRefresh: e.AllowAuthRefresh,
		Version:          e.Version,
		Created:          e.Created,
		Updated:          e.Updated,
		CreatedBy:        e.CreatedBy,
		UpdatedBy:        e.UpdatedBy,
	}
	// Mirror SQLite's COALESCE(target, key): an unset target projects to the key.
	if s.Target == "" {
		s.Target = s.Key
	}
	if includeValue {
		s.EncryptedValue = e.EncryptedValue
	}
	return s
}

// CreateSecret creates a new secret. The value passes the encryption
// policy fence (store.SecretEncryptionStore) in the same transaction.
func (s *SecretStore) CreateSecret(ctx context.Context, secret *store.Secret) error {
	return s.runFencedWrite(ctx, func(c *ent.Client) error {
		policy, err := loadEncryptionPolicyForWrite(ctx, c)
		if err != nil {
			return err
		}
		if !policy.AllowsWrite(secret.EncryptedValue, secret.SecretRef) {
			return store.ErrEncryptionPolicyMismatch
		}
		return createSecretRow(ctx, c, secret)
	})
}

// createSecretRow inserts the row on c (no fence; callers fence).
func createSecretRow(ctx context.Context, c *ent.Client, secret *store.Secret) error {
	uid, err := parseUUID(secret.ID)
	if err != nil {
		return err
	}

	now := time.Now()
	secret.Created = now
	secret.Updated = now
	secret.Version = 1

	if secret.SecretType == "" {
		secret.SecretType = store.SecretTypeEnvironment
	}
	if secret.Target == "" {
		secret.Target = secret.Key
	}
	if secret.InjectionMode == "" {
		secret.InjectionMode = store.InjectionModeAsNeeded
	}

	create := c.Secret.Create().
		SetID(uid).
		SetKey(secret.Key).
		SetEncryptedValue(secret.EncryptedValue).
		SetSecretType(entsecret.SecretType(secret.SecretType)).
		SetTarget(secret.Target).
		SetScope(secret.Scope).
		SetScopeID(secret.ScopeID).
		SetInjectionMode(entsecret.InjectionMode(secret.InjectionMode)).
		SetAllowProgeny(secret.AllowProgeny).
		SetAllowAuthRefresh(secret.AllowAuthRefresh).
		SetVersion(secret.Version).
		SetCreated(secret.Created).
		SetUpdated(secret.Updated)

	if secret.SecretRef != "" {
		create.SetSecretRef(secret.SecretRef)
	}
	if secret.Description != "" {
		create.SetDescription(secret.Description)
	}
	if secret.CreatedBy != "" {
		create.SetCreatedBy(secret.CreatedBy)
	}
	if secret.UpdatedBy != "" {
		create.SetUpdatedBy(secret.UpdatedBy)
	}

	if _, err := create.Save(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// GetSecret retrieves secret metadata (including the encrypted value) by key,
// scope, and scopeID.
func (s *SecretStore) GetSecret(ctx context.Context, key, scope, scopeID string) (*store.Secret, error) {
	return getSecretRow(ctx, s.client, key, scope, scopeID)
}

func getSecretRow(ctx context.Context, c *ent.Client, key, scope, scopeID string) (*store.Secret, error) {
	e, err := c.Secret.Query().
		Where(
			entsecret.KeyEQ(key),
			entsecret.ScopeEQ(scope),
			entsecret.ScopeIDEQ(scopeID),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	sec := entSecretRowToStore(e, true)
	return &sec, nil
}

// UpdateSecret updates an existing secret, incrementing its version. A
// changed value passes the encryption policy fence in the same
// transaction; an unchanged value (a metadata-only update) does not,
// except that under a policy the row must keep a non-empty value or ref.
func (s *SecretStore) UpdateSecret(ctx context.Context, secret *store.Secret) error {
	return s.runFencedWrite(ctx, func(c *ent.Client) error {
		if err := fenceValueChange(ctx, c, secret.Key, secret.Scope, secret.ScopeID, secret.EncryptedValue, &secret.SecretRef); err != nil {
			return err
		}
		return updateSecretRow(ctx, c, secret)
	})
}

// updateSecretRow updates the row on c (no fence; callers fence).
func updateSecretRow(ctx context.Context, c *ent.Client, secret *store.Secret) error {
	secret.Updated = time.Now()
	secret.Version++ // Increment version on each update

	if secret.SecretType == "" {
		secret.SecretType = store.SecretTypeEnvironment
	}
	if secret.Target == "" {
		secret.Target = secret.Key
	}
	if secret.InjectionMode == "" {
		secret.InjectionMode = store.InjectionModeAsNeeded
	}

	update := c.Secret.Update().
		Where(
			entsecret.KeyEQ(secret.Key),
			entsecret.ScopeEQ(secret.Scope),
			entsecret.ScopeIDEQ(secret.ScopeID),
		).
		SetEncryptedValue(secret.EncryptedValue).
		SetSecretType(entsecret.SecretType(secret.SecretType)).
		SetTarget(secret.Target).
		SetDescription(secret.Description).
		SetInjectionMode(entsecret.InjectionMode(secret.InjectionMode)).
		SetAllowProgeny(secret.AllowProgeny).
		SetAllowAuthRefresh(secret.AllowAuthRefresh).
		SetVersion(secret.Version).
		SetUpdatedBy(secret.UpdatedBy).
		SetUpdated(secret.Updated)

	if secret.SecretRef != "" {
		update.SetSecretRef(secret.SecretRef)
	} else {
		update.ClearSecretRef()
	}

	n, err := update.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// UpdateSecretRefIfMatches conditionally updates only the secret_ref column,
// applying the change (and incrementing version) only if the row's current
// ID, secret_ref, version, and secret_type all match expected. See
// store.SecretStore for the full contract.
//
// The write is fenced (ptone/scion#1530 §6): it takes the policy lock and
// then the row lock like every payload write, and under a policy it returns
// store.ErrEncryptionPolicyMismatch instead of leaving a row with neither a
// value nor a ref (newRef "" on a reference-only row).
func (s *SecretStore) UpdateSecretRefIfMatches(ctx context.Context, key, scope, scopeID string, expected store.SecretRefCondition, newRef string) (bool, error) {
	return s.updateSecretRefIfMatches(ctx, key, scope, scopeID, expected, newRef, false)
}

// UpdateSecretRefAndClearValueIfMatches conditionally sets secret_ref to
// newRef, clears encrypted_value to "", and increments version only if the
// row's current ID, secret_ref, version, and secret_type all match expected.
// See store.SecretStore for the full contract.
func (s *SecretStore) UpdateSecretRefAndClearValueIfMatches(ctx context.Context, key, scope, scopeID string, expected store.SecretRefCondition, newRef string) (bool, error) {
	return s.updateSecretRefIfMatches(ctx, key, scope, scopeID, expected, newRef, true)
}

func (s *SecretStore) updateSecretRefIfMatches(ctx context.Context, key, scope, scopeID string, expected store.SecretRefCondition, newRef string, clearValue bool) (bool, error) {
	uid, err := parseUUID(expected.ID)
	if err != nil {
		return false, err
	}
	// secret_ref is an optional (nullable) column: a record that never had a
	// ref set stores SQL NULL, not "". entsecret.SecretRefEQ("") compiles to
	// "secret_ref = ''", which SQL NULL never matches — so matching an
	// expected empty ref needs the IsNil predicate instead, or the CAS would
	// silently never apply to exactly the records (no ref persisted yet)
	// this method exists to safely migrate. Current writers never persist a
	// literal "" (empty-but-non-NULL) secret_ref, but also match on
	// SecretRefEQ("") defensively in case a row is ever imported or edited
	// into that state (ptone/scion#2152 round-4 review nit 11). That
	// SecretRefEQ("") arm is deliberately untested (ptone/scion#2152 round-5
	// review nit 6): every write path in this store (CreateSecret,
	// UpdateSecret, UpsertSecret) goes through SetSecretRef/ClearSecretRef,
	// which never persist a literal empty string — reaching this arm from a
	// test would require writing `secret_ref=''` via raw SQL against the ent
	// client's underlying driver, bypassing the store API this file exists
	// to provide, purely to exercise a branch the API can't produce. It
	// stays as defense in depth against a row imported or edited outside
	// this store, not as a path this code is expected to exercise itself.
	// (Exception: this method persists a literal "" when newRef is empty,
	// which the reference-only conformance in pkg/store/storetest uses to
	// reach the arm before a policy exists.)
	refPredicate := entsecret.SecretRefEQ(expected.Ref)
	if expected.Ref == "" {
		refPredicate = entsecret.Or(entsecret.SecretRefIsNil(), entsecret.SecretRefEQ(""))
	}
	applied := false
	err = s.runFencedWrite(ctx, func(c *ent.Client) error {
		// Lock order: policy, then the secret row. A reference-only row
		// (empty value) holds its payload in the ref, so under a policy
		// the ref must not be cleared from it.
		policy, err := loadEncryptionPolicyForWrite(ctx, c)
		if err != nil {
			return err
		}
		existing, err := lockSecretRowForWrite(ctx, c, key, scope, scopeID)
		if errors.Is(err, store.ErrNotFound) {
			return nil // no row: not applied
		}
		if err != nil {
			return err
		}
		if existing.ID != uid.String() ||
			existing.SecretRef != expected.Ref ||
			existing.Version != expected.Version ||
			existing.SecretType != expected.SecretType {
			return nil // the compare fails: not applied
		}
		resultingValue := existing.EncryptedValue
		if clearValue {
			resultingValue = ""
		}
		if !policy.AllowsRowPayload(resultingValue, newRef) {
			return store.ErrEncryptionPolicyMismatch
		}
		upd := c.Secret.Update().
			Where(
				entsecret.IDEQ(uid),
				entsecret.KeyEQ(key),
				entsecret.ScopeEQ(scope),
				entsecret.ScopeIDEQ(scopeID),
				refPredicate,
				entsecret.VersionEQ(expected.Version),
				entsecret.SecretTypeEQ(entsecret.SecretType(expected.SecretType)),
			).
			SetSecretRef(newRef).
			AddVersion(1).
			SetUpdated(time.Now())
		if clearValue {
			upd.SetEncryptedValue("")
		}
		n, err := upd.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		applied = n > 0
		return nil
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

// UpdateSecretValueIfVersion conditionally replaces the encrypted value,
// applying the change and incrementing Version only when the row's current
// Version equals expectedVersion. Every other column is left untouched.
//
// A changed value passes the encryption policy fence in the same
// transaction.
func (s *SecretStore) UpdateSecretValueIfVersion(ctx context.Context, key, scope, scopeID string, expectedVersion int, newEncryptedValue string) (bool, error) {
	applied := false
	err := s.runFencedWrite(ctx, func(c *ent.Client) error {
		if err := fenceValueChange(ctx, c, key, scope, scopeID, newEncryptedValue, nil); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil // no row: not applied
			}
			return err
		}
		n, err := c.Secret.Update().
			Where(
				entsecret.KeyEQ(key),
				entsecret.ScopeEQ(scope),
				entsecret.ScopeIDEQ(scopeID),
				entsecret.VersionEQ(expectedVersion),
			).
			SetEncryptedValue(newEncryptedValue).
			AddVersion(1).
			SetUpdated(time.Now()).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}
		applied = n > 0
		return nil
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

// UpdateSecretMeta updates only metadata columns of an existing secret without
// touching the encrypted value. Version is intentionally left unchanged so
// metadata-only PATCHes (such as toggling description or allowAuthRefresh) do
// not spuriously invalidate compare-and-swap value updates.
func (s *SecretStore) UpdateSecretMeta(ctx context.Context, key, scope, scopeID string, meta *store.SecretMetaUpdate) (*store.Secret, error) {
	// Fetch the existing secret to validate existence and get current state.
	existing, err := s.GetSecret(ctx, key, scope, scopeID)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	existing.Updated = now

	update := s.client.Secret.Update().
		Where(
			entsecret.KeyEQ(key),
			entsecret.ScopeEQ(scope),
			entsecret.ScopeIDEQ(scopeID),
		).
		SetUpdated(now)

	if meta.UpdatedBy != "" {
		update.SetUpdatedBy(meta.UpdatedBy)
		existing.UpdatedBy = meta.UpdatedBy
	}
	if meta.Description != nil {
		update.SetDescription(*meta.Description)
		existing.Description = *meta.Description
	}
	if meta.InjectionMode != "" {
		update.SetInjectionMode(entsecret.InjectionMode(meta.InjectionMode))
		existing.InjectionMode = meta.InjectionMode
	}
	if meta.SecretType != "" {
		update.SetSecretType(entsecret.SecretType(meta.SecretType))
		existing.SecretType = meta.SecretType
	}
	if meta.Target != "" {
		update.SetTarget(meta.Target)
		existing.Target = meta.Target
	}
	if meta.AllowProgeny != nil {
		update.SetAllowProgeny(*meta.AllowProgeny)
		existing.AllowProgeny = *meta.AllowProgeny
	}
	if meta.AllowAuthRefresh != nil {
		update.SetAllowAuthRefresh(*meta.AllowAuthRefresh)
		existing.AllowAuthRefresh = *meta.AllowAuthRefresh
	}

	n, err := update.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		return nil, store.ErrNotFound
	}
	return existing, nil
}

// UpsertSecret creates or updates a secret, keyed by (key, scope, scopeID),
// in one transaction. A new or changed value passes the encryption policy
// fence; re-writing the stored value unchanged does not, except that under
// a policy the row must keep a non-empty value or ref.
func (s *SecretStore) UpsertSecret(ctx context.Context, secret *store.Secret) (bool, error) {
	created := false
	err := s.runFencedWrite(ctx, func(c *ent.Client) error {
		now := time.Now()
		secret.Updated = now

		// Lock order: policy, then the secret row.
		policy, err := loadEncryptionPolicyForWrite(ctx, c)
		if err != nil {
			return err
		}
		existing, err := lockSecretRowForWrite(ctx, c, secret.Key, secret.Scope, secret.ScopeID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if existing != nil && existing.EncryptedValue == secret.EncryptedValue {
			if !policy.AllowsRowPayload(secret.EncryptedValue, secret.SecretRef) {
				return store.ErrEncryptionPolicyMismatch
			}
		} else if !policy.AllowsWrite(secret.EncryptedValue, secret.SecretRef) {
			return store.ErrEncryptionPolicyMismatch
		}

		if existing != nil {
			// Update existing: preserve identity/creation metadata and
			// opt-in allow_auth_refresh unless explicitly enabled.
			// updateSecretRow increments the version from the existing
			// baseline.
			secret.ID = existing.ID
			secret.Created = existing.Created
			secret.CreatedBy = existing.CreatedBy
			secret.Version = existing.Version
			if !secret.AllowAuthRefresh {
				secret.AllowAuthRefresh = existing.AllowAuthRefresh
			}
			return updateSecretRow(ctx, c, secret)
		}

		secret.Created = now
		if err := createSecretRow(ctx, c, secret); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return created, nil
}

// DeleteSecret removes a secret by key, scope, and scopeID.
func (s *SecretStore) DeleteSecret(ctx context.Context, key, scope, scopeID string) error {
	n, err := s.client.Secret.Delete().
		Where(
			entsecret.KeyEQ(key),
			entsecret.ScopeEQ(scope),
			entsecret.ScopeIDEQ(scopeID),
		).
		Exec(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// DeleteSecretsByScope removes all secrets for a given scope, returning the
// number of deleted records.
func (s *SecretStore) DeleteSecretsByScope(ctx context.Context, scope, scopeID string) (int, error) {
	n, err := s.client.Secret.Delete().
		Where(
			entsecret.ScopeEQ(scope),
			entsecret.ScopeIDEQ(scopeID),
		).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// ListSecrets returns secret metadata matching the filter. The EncryptedValue
// is never populated.
func (s *SecretStore) ListSecrets(ctx context.Context, filter store.SecretFilter) ([]store.Secret, error) {
	query := s.client.Secret.Query()

	if filter.Scope != "" {
		query.Where(entsecret.ScopeEQ(filter.Scope))
	}
	if filter.ScopeID != "" {
		query.Where(entsecret.ScopeIDEQ(filter.ScopeID))
	}
	if filter.Key != "" {
		query.Where(entsecret.KeyEQ(filter.Key))
	}
	if filter.Type != "" {
		query.Where(entsecret.SecretTypeEQ(entsecret.SecretType(filter.Type)))
	}

	rows, err := query.Order(entsecret.ByKey()).All(ctx)
	if err != nil {
		return nil, err
	}

	secrets := make([]store.Secret, 0, len(rows))
	for _, e := range rows {
		secrets = append(secrets, entSecretRowToStore(e, false))
	}
	return secrets, nil
}

// ListProgenySecrets returns user-scoped secrets with allowProgeny=true whose
// createdBy is in the given set of ancestor IDs. The EncryptedValue is never
// populated. This preserves the progeny-inheritance semantics of the legacy
// SQLite query via an IN-list over created_by.
func (s *SecretStore) ListProgenySecrets(ctx context.Context, ancestorIDs []string) ([]store.Secret, error) {
	if len(ancestorIDs) == 0 {
		return nil, nil
	}

	rows, err := s.client.Secret.Query().
		Where(
			entsecret.ScopeEQ(store.ScopeUser),
			entsecret.AllowProgenyEQ(true),
			entsecret.CreatedByIn(ancestorIDs...),
		).
		Order(entsecret.ByKey()).
		All(ctx)
	if err != nil {
		return nil, err
	}

	secrets := make([]store.Secret, 0, len(rows))
	for _, e := range rows {
		secrets = append(secrets, entSecretRowToStore(e, false))
	}
	return secrets, nil
}

// GetSecretValue retrieves the encrypted value of a secret.
func (s *SecretStore) GetSecretValue(ctx context.Context, key, scope, scopeID string) (string, error) {
	e, err := s.client.Secret.Query().
		Where(
			entsecret.KeyEQ(key),
			entsecret.ScopeEQ(scope),
			entsecret.ScopeIDEQ(scopeID),
		).
		Only(ctx)
	if err != nil {
		return "", mapError(err)
	}
	return e.EncryptedValue, nil
}

// =============================================================================
// EnvVar operations
// =============================================================================

// entEnvVarToStore converts an Ent EnvVar entity to a store.EnvVar model.
func entEnvVarToStore(e *ent.EnvVar) store.EnvVar {
	ev := store.EnvVar{
		ID:            e.ID.String(),
		Key:           e.Key,
		Value:         e.Value,
		Scope:         e.Scope,
		ScopeID:       e.ScopeID,
		Description:   e.Description,
		Sensitive:     e.Sensitive,
		InjectionMode: string(e.InjectionMode),
		Secret:        e.Secret,
		AllowProgeny:  e.AllowProgeny,
		Created:       e.Created,
		Updated:       e.Updated,
		CreatedBy:     e.CreatedBy,
	}
	if e.ManagedBy != nil {
		ev.ManagedBy = *e.ManagedBy
	}
	if e.AppSlug != nil {
		ev.AppSlug = *e.AppSlug
	}
	return ev
}

// CreateEnvVar creates a new environment variable.
func (s *SecretStore) CreateEnvVar(ctx context.Context, envVar *store.EnvVar) error {
	uid, err := parseUUID(envVar.ID)
	if err != nil {
		return err
	}

	now := time.Now()
	envVar.Created = now
	envVar.Updated = now

	// The Ent enum column rejects empty values; normalize to the default the
	// legacy schema applied (as_needed) and reflect it back on the model.
	if envVar.InjectionMode == "" {
		envVar.InjectionMode = store.InjectionModeAsNeeded
	}

	create := s.client.EnvVar.Create().
		SetID(uid).
		SetKey(envVar.Key).
		SetValue(envVar.Value).
		SetScope(envVar.Scope).
		SetScopeID(envVar.ScopeID).
		SetSensitive(envVar.Sensitive).
		SetInjectionMode(entenvvar.InjectionMode(envVar.InjectionMode)).
		SetSecret(envVar.Secret).
		SetAllowProgeny(envVar.AllowProgeny).
		SetCreated(envVar.Created).
		SetUpdated(envVar.Updated)

	if envVar.Description != "" {
		create.SetDescription(envVar.Description)
	}
	if envVar.CreatedBy != "" {
		create.SetCreatedBy(envVar.CreatedBy)
	}
	if envVar.ManagedBy != "" {
		create.SetManagedBy(envVar.ManagedBy)
	}
	if envVar.AppSlug != "" {
		create.SetAppSlug(envVar.AppSlug)
	}

	if _, err := create.Save(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// GetEnvVar retrieves an environment variable by key, scope, and scopeID.
func (s *SecretStore) GetEnvVar(ctx context.Context, key, scope, scopeID string) (*store.EnvVar, error) {
	e, err := s.client.EnvVar.Query().
		Where(
			entenvvar.KeyEQ(key),
			entenvvar.ScopeEQ(scope),
			entenvvar.ScopeIDEQ(scopeID),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	ev := entEnvVarToStore(e)
	return &ev, nil
}

// UpdateEnvVar updates an existing environment variable.
func (s *SecretStore) UpdateEnvVar(ctx context.Context, envVar *store.EnvVar) error {
	envVar.Updated = time.Now()

	if envVar.InjectionMode == "" {
		envVar.InjectionMode = store.InjectionModeAsNeeded
	}

	n, err := s.client.EnvVar.Update().
		Where(
			entenvvar.KeyEQ(envVar.Key),
			entenvvar.ScopeEQ(envVar.Scope),
			entenvvar.ScopeIDEQ(envVar.ScopeID),
		).
		SetValue(envVar.Value).
		SetDescription(envVar.Description).
		SetSensitive(envVar.Sensitive).
		SetInjectionMode(entenvvar.InjectionMode(envVar.InjectionMode)).
		SetSecret(envVar.Secret).
		SetAllowProgeny(envVar.AllowProgeny).
		SetUpdated(envVar.Updated).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// UpsertEnvVar creates or updates an environment variable, keyed by
// (key, scope, scopeID).
func (s *SecretStore) UpsertEnvVar(ctx context.Context, envVar *store.EnvVar) (bool, error) {
	now := time.Now()
	envVar.Updated = now

	existing, err := s.GetEnvVar(ctx, envVar.Key, envVar.Scope, envVar.ScopeID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}

	if existing != nil {
		envVar.ID = existing.ID
		envVar.Created = existing.Created
		envVar.CreatedBy = existing.CreatedBy
		if err := s.UpdateEnvVar(ctx, envVar); err != nil {
			return false, err
		}
		return false, nil
	}

	envVar.Created = now
	if err := s.CreateEnvVar(ctx, envVar); err != nil {
		return false, err
	}
	return true, nil
}

// DeleteEnvVar removes an environment variable by key, scope, and scopeID.
func (s *SecretStore) DeleteEnvVar(ctx context.Context, key, scope, scopeID string) error {
	n, err := s.client.EnvVar.Delete().
		Where(
			entenvvar.KeyEQ(key),
			entenvvar.ScopeEQ(scope),
			entenvvar.ScopeIDEQ(scopeID),
		).
		Exec(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// DeleteEnvVarsByScope removes all environment variables for a given scope,
// returning the number of deleted records.
func (s *SecretStore) DeleteEnvVarsByScope(ctx context.Context, scope, scopeID string) (int, error) {
	n, err := s.client.EnvVar.Delete().
		Where(
			entenvvar.ScopeEQ(scope),
			entenvvar.ScopeIDEQ(scopeID),
		).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// ListProgenyEnvVars returns user-scoped env vars with allowProgeny=true and
// injectionMode="always" whose createdBy is in the given ancestorIDs chain.
// ancestorIDs follows store.Agent.Ancestry order (root-first: [root, ..., parent]),
// so higher indices represent nearer ancestors. Results are stably ordered by
// Key ascending and, for duplicate keys, nearest ancestor first (highest index
// in ancestorIDs) so first-match callers resolve the nearest ancestor
// deterministically regardless of DB row order.
func (s *SecretStore) ListProgenyEnvVars(ctx context.Context, ancestorIDs []string) ([]store.EnvVar, error) {
	if len(ancestorIDs) == 0 {
		return nil, nil
	}

	rows, err := s.client.EnvVar.Query().
		Where(
			entenvvar.ScopeEQ(store.ScopeUser),
			entenvvar.AllowProgenyEQ(true),
			entenvvar.InjectionModeEQ(entenvvar.InjectionModeAlways),
			entenvvar.CreatedByIn(ancestorIDs...),
		).
		Order(entenvvar.ByKey()).
		All(ctx)
	if err != nil {
		return nil, err
	}

	envVars := make([]store.EnvVar, 0, len(rows))
	for _, e := range rows {
		envVars = append(envVars, entEnvVarToStore(e))
	}

	ancestorRank := make(map[string]int, len(ancestorIDs))
	for i, id := range ancestorIDs {
		ancestorRank[id] = i
	}
	slices.SortStableFunc(envVars, func(a, b store.EnvVar) int {
		if c := cmp.Compare(a.Key, b.Key); c != 0 {
			return c
		}
		// Higher index in root-first ancestorIDs is nearer and comes first.
		return cmp.Compare(ancestorRank[b.CreatedBy], ancestorRank[a.CreatedBy])
	})

	return envVars, nil
}

// ListEnvVars returns environment variables matching the filter, ordered by key.
func (s *SecretStore) ListEnvVars(ctx context.Context, filter store.EnvVarFilter) ([]store.EnvVar, error) {
	query := s.client.EnvVar.Query()

	if filter.Scope != "" {
		query.Where(entenvvar.ScopeEQ(filter.Scope))
	}
	if filter.ScopeID != "" {
		query.Where(entenvvar.ScopeIDEQ(filter.ScopeID))
	}
	if filter.Key != "" {
		query.Where(entenvvar.KeyEQ(filter.Key))
	}

	rows, err := query.Order(entenvvar.ByKey()).All(ctx)
	if err != nil {
		return nil, err
	}

	envVars := make([]store.EnvVar, 0, len(rows))
	for _, e := range rows {
		envVars = append(envVars, entEnvVarToStore(e))
	}
	return envVars, nil
}

// AttributeUserSecretToOwner sets created_by to scope_id on the user-scope
// row with id, while its created_by still matches. No other column changes:
// the updated timestamp is written back unchanged and the version is not
// incremented. The version is deliberately not part of the predicate (see
// store.SecretStore).
func (s *SecretStore) AttributeUserSecretToOwner(ctx context.Context, id string, expectedCreatedBy string) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	applied := false
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		q := c.Secret.Query().Where(entsecret.IDEQ(uid))
		if isPostgres(c) {
			q = q.ForUpdate()
		}
		row, err := q.Only(ctx)
		if ent.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return mapError(err)
		}
		if row.Scope != store.ScopeUser || row.ScopeID == "" || row.CreatedBy != expectedCreatedBy {
			return nil
		}
		n, err := c.Secret.Update().
			Where(
				entsecret.IDEQ(uid),
				entsecret.ScopeEQ(store.ScopeUser),
				entsecret.ScopeIDEQ(row.ScopeID),
				entsecret.CreatedByEQ(expectedCreatedBy),
			).
			SetCreatedBy(row.ScopeID).
			SetUpdated(row.Updated).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}
		applied = n == 1
		return nil
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}
