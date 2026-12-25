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
	"context"
	"fmt"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/externalidentity"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// ExternalIdentityStore implements store.ExternalIdentityStore using Ent ORM.
// Bindings are durably stored in the external_identities table with a unique
// composite index on (provider, issuer, subject), ensuring that a given
// external identity maps to exactly one local user even under concurrent
// binding creation from multiple Hub instances.
type ExternalIdentityStore struct {
	client *ent.Client
}

// NewExternalIdentityStore creates a new Ent-backed ExternalIdentityStore.
func NewExternalIdentityStore(client *ent.Client) *ExternalIdentityStore {
	return &ExternalIdentityStore{client: client}
}

// entExternalIdentityToStore converts an Ent ExternalIdentity to a store model.
func entExternalIdentityToStore(e *ent.ExternalIdentity) *store.ExternalIdentityBinding {
	var lastLoginAt *time.Time
	if e.LastLoginAt != nil {
		t := *e.LastLoginAt
		lastLoginAt = &t
	}
	return &store.ExternalIdentityBinding{
		ID:            e.ID.String(),
		Provider:      e.Provider,
		Issuer:        e.Issuer,
		Subject:       e.Subject,
		UserID:        e.UserID.String(),
		Email:         e.Email,
		EmailVerified: e.EmailVerified,
		HostedDomain:  e.HostedDomain,
		DisplayName:   e.DisplayName,
		AvatarURL:     e.AvatarURL,
		IsPrimary:     e.IsPrimary,
		LastLoginAt:   lastLoginAt,
		CreatedAt:     e.CreatedAt,
		UpdatedAt:     e.UpdatedAt,
	}
}

// GetExternalIdentity looks up a binding by (provider, issuer, subject).
// Returns store.ErrNotFound if no binding exists.
func (s *ExternalIdentityStore) GetExternalIdentity(ctx context.Context, provider, issuer, subject string) (*store.ExternalIdentityBinding, error) {
	e, err := s.client.ExternalIdentity.Query().
		Where(
			externalidentity.ProviderEQ(provider),
			externalidentity.IssuerEQ(issuer),
			externalidentity.SubjectEQ(subject),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("query external identity: %w", err)
	}
	return entExternalIdentityToStore(e), nil
}

// GetExternalIdentityByID looks up a binding by its UUID.
// Returns store.ErrNotFound if no binding exists.
func (s *ExternalIdentityStore) GetExternalIdentityByID(ctx context.Context, id string) (*store.ExternalIdentityBinding, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil, store.ErrNotFound
	}
	e, err := s.client.ExternalIdentity.Get(ctx, uid)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("query external identity by id: %w", err)
	}
	return entExternalIdentityToStore(e), nil
}

// CreateExternalIdentity atomically creates a new binding. The unique composite
// index on (provider, issuer, subject) ensures that concurrent creation
// attempts for the same external identity will fail with a constraint violation,
// preventing duplicate bindings across Hub replicas.
func (s *ExternalIdentityStore) CreateExternalIdentity(ctx context.Context, binding *store.ExternalIdentityBinding) error {
	userID, err := uuid.Parse(binding.UserID)
	if err != nil {
		return fmt.Errorf("invalid user ID %q: %w", binding.UserID, err)
	}

	// Use the provided ID if set, otherwise generate a new one.
	var bindingID uuid.UUID
	if binding.ID != "" {
		bindingID, err = uuid.Parse(binding.ID)
		if err != nil {
			return fmt.Errorf("invalid binding ID %q: %w", binding.ID, err)
		}
	} else {
		bindingID = uuid.New()
	}

	email := strings.ToLower(strings.TrimSpace(binding.Email))
	create := s.client.ExternalIdentity.Create().
		SetID(bindingID).
		SetProvider(binding.Provider).
		SetIssuer(binding.Issuer).
		SetSubject(binding.Subject).
		SetUserID(userID).
		SetEmail(email).
		SetEmailVerified(binding.EmailVerified).
		SetHostedDomain(strings.ToLower(strings.TrimSpace(binding.HostedDomain))).
		SetDisplayName(binding.DisplayName).
		SetAvatarURL(binding.AvatarURL).
		SetIsPrimary(binding.IsPrimary)
	if binding.LastLoginAt != nil {
		create.SetLastLoginAt(binding.LastLoginAt.UTC().Truncate(time.Microsecond))
	}

	_, err = create.Save(ctx)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("external identity binding already exists for %s:%s:%s: %w: %w",
				binding.Provider, binding.Issuer, binding.Subject, store.ErrAlreadyExists, err)
		}
		return fmt.Errorf("create external identity: %w", err)
	}

	return nil
}

// UpdateExternalIdentity updates mutable metadata fields on an existing binding.
func (s *ExternalIdentityStore) UpdateExternalIdentity(ctx context.Context, binding *store.ExternalIdentityBinding) error {
	uid, err := uuid.Parse(binding.ID)
	if err != nil {
		return fmt.Errorf("invalid binding ID %q: %w", binding.ID, err)
	}

	upd := s.client.ExternalIdentity.Update().
		Where(externalidentity.IDEQ(uid)).
		SetEmail(strings.ToLower(strings.TrimSpace(binding.Email))).
		SetEmailVerified(binding.EmailVerified).
		SetHostedDomain(strings.ToLower(strings.TrimSpace(binding.HostedDomain))).
		SetDisplayName(binding.DisplayName).
		SetAvatarURL(binding.AvatarURL).
		SetIsPrimary(binding.IsPrimary)
	if binding.LastLoginAt != nil {
		upd.SetLastLoginAt(binding.LastLoginAt.UTC().Truncate(time.Microsecond))
	} else {
		upd.ClearLastLoginAt()
	}

	n, err := upd.Save(ctx)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("update external identity conflict: %w: %w", store.ErrAlreadyExists, err)
		}
		return fmt.Errorf("update external identity: %w", err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// UpdateExternalIdentityEmail updates the email field of an existing binding.
func (s *ExternalIdentityStore) UpdateExternalIdentityEmail(ctx context.Context, id, email string) error {
	uid, err := uuid.Parse(id)
	if err != nil {
		return fmt.Errorf("invalid binding ID %q: %w", id, err)
	}

	n, err := s.client.ExternalIdentity.Update().
		Where(externalidentity.IDEQ(uid)).
		SetEmail(strings.ToLower(strings.TrimSpace(email))).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("update external identity email: %w", err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// UpdateExternalIdentityLoginMetadata updates login-observed metadata without
// overwriting is_primary or email.
func (s *ExternalIdentityStore) UpdateExternalIdentityLoginMetadata(
	ctx context.Context,
	id string,
	emailVerified bool,
	hostedDomain, displayName, avatarURL string,
	lastLoginAt time.Time,
) error {
	uid, err := uuid.Parse(id)
	if err != nil {
		return fmt.Errorf("invalid binding ID %q: %w", id, err)
	}

	upd := s.client.ExternalIdentity.Update().
		Where(externalidentity.IDEQ(uid)).
		SetEmailVerified(emailVerified).
		SetLastLoginAt(lastLoginAt.UTC().Truncate(time.Microsecond))
	if hd := strings.ToLower(strings.TrimSpace(hostedDomain)); hd != "" {
		upd.SetHostedDomain(hd)
	}
	if displayName != "" {
		upd.SetDisplayName(displayName)
	}
	if avatarURL != "" {
		upd.SetAvatarURL(avatarURL)
	}

	n, err := upd.Save(ctx)
	if err != nil {
		return fmt.Errorf("update external identity login metadata: %w", err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// SetExternalIdentityPrimary updates only the is_primary flag of an existing binding.
func (s *ExternalIdentityStore) SetExternalIdentityPrimary(ctx context.Context, id string, isPrimary bool) error {
	uid, err := uuid.Parse(id)
	if err != nil {
		return fmt.Errorf("invalid binding ID %q: %w", id, err)
	}

	n, err := s.client.ExternalIdentity.Update().
		Where(externalidentity.IDEQ(uid)).
		SetIsPrimary(isPrimary).
		Save(ctx)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("set external identity primary conflict: %w: %w", store.ErrAlreadyExists, err)
		}
		return fmt.Errorf("set external identity primary: %w", err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// GetExternalIdentitiesByUserID returns all bindings for a given user.
func (s *ExternalIdentityStore) GetExternalIdentitiesByUserID(ctx context.Context, userID string) ([]*store.ExternalIdentityBinding, error) {
	uid, err := uuid.Parse(userID)
	if err != nil {
		return nil, fmt.Errorf("invalid user ID %q: %w", userID, err)
	}

	entities, err := s.client.ExternalIdentity.Query().
		Where(externalidentity.UserIDEQ(uid)).
		Order(ent.Asc(externalidentity.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query external identities by user: %w", err)
	}

	result := make([]*store.ExternalIdentityBinding, len(entities))
	for i, e := range entities {
		result[i] = entExternalIdentityToStore(e)
	}
	return result, nil
}

// GetExternalIdentitiesByEmail returns all bindings matching email (case-insensitive).
func (s *ExternalIdentityStore) GetExternalIdentitiesByEmail(ctx context.Context, email string) ([]*store.ExternalIdentityBinding, error) {
	normalized := strings.ToLower(strings.TrimSpace(email))
	if normalized == "" {
		return nil, nil
	}
	entities, err := s.client.ExternalIdentity.Query().
		Where(externalidentity.EmailEQ(normalized)).
		Order(ent.Asc(externalidentity.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query external identities by email: %w", err)
	}
	result := make([]*store.ExternalIdentityBinding, len(entities))
	for i, e := range entities {
		result[i] = entExternalIdentityToStore(e)
	}
	return result, nil
}

// DeleteExternalIdentity deletes a binding by its UUID.
func (s *ExternalIdentityStore) DeleteExternalIdentity(ctx context.Context, id string) error {
	uid, err := uuid.Parse(id)
	if err != nil {
		return store.ErrNotFound
	}
	n, err := s.client.ExternalIdentity.Delete().
		Where(externalidentity.IDEQ(uid)).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete external identity: %w", err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// BackfillPrimaryExternalIdentities idempotently normalizes pre-existing
// mixed-case or untrimmed external_identities.email values to lowercase and
// marks one Google binding as is_primary=true for every user that has at least
// one provider="google" binding and no current primary binding (preferring the
// row matching lower(email) == lower(users.email), else earliest created_at).
//
// Both queries filter server-side so steady-state startups (where all emails
// are already normalized and every Google user already has a primary binding)
// load zero rows.
func (s *ExternalIdentityStore) BackfillPrimaryExternalIdentities(ctx context.Context) (int, error) {
	mixedCase, err := s.client.ExternalIdentity.Query().
		Where(func(sel *entsql.Selector) {
			col := sel.C(externalidentity.FieldEmail)
			sel.Where(entsql.And(
				entsql.NotNull(col),
				entsql.P(func(b *entsql.Builder) {
					b.Ident(col).WriteString(" <> LOWER(TRIM(").Ident(col).WriteString("))")
				}),
			))
		}).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("query external identities for email normalization: %w", err)
	}
	for _, e := range mixedCase {
		normalized := strings.ToLower(strings.TrimSpace(e.Email))
		if normalized != e.Email {
			if err := s.client.ExternalIdentity.UpdateOneID(e.ID).
				SetEmail(normalized).
				Exec(ctx); err != nil {
				return 0, fmt.Errorf("normalize external identity email %s: %w", e.ID, err)
			}
		}
	}

	entities, err := s.client.ExternalIdentity.Query().
		Where(
			externalidentity.ProviderEQ("google"),
			func(sel *entsql.Selector) {
				t := entsql.Table(externalidentity.Table).As("ei_primary")
				sub := entsql.Select(t.C(externalidentity.FieldID)).From(t).Where(
					entsql.And(
						entsql.ColumnsEQ(t.C(externalidentity.FieldUserID), sel.C(externalidentity.FieldUserID)),
						entsql.EQ(t.C(externalidentity.FieldIsPrimary), true),
					),
				)
				sel.Where(entsql.Not(entsql.Exists(sub)))
			},
		).
		WithUser().
		Order(ent.Asc(externalidentity.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("query google external identities for primary backfill: %w", err)
	}

	byUser := make(map[uuid.UUID][]*ent.ExternalIdentity)
	for _, e := range entities {
		byUser[e.UserID] = append(byUser[e.UserID], e)
	}

	promoted := 0
	for _, list := range byUser {
		hasPrimary := false
		for _, e := range list {
			if e.IsPrimary {
				hasPrimary = true
				break
			}
		}
		if hasPrimary || len(list) == 0 {
			continue
		}
		// Prefer the binding whose email matches users.email; else earliest created_at.
		chosen := list[0]
		if chosen.Edges.User != nil {
			userEmail := strings.ToLower(strings.TrimSpace(chosen.Edges.User.Email))
			for _, e := range list {
				if strings.ToLower(strings.TrimSpace(e.Email)) == userEmail {
					chosen = e
					break
				}
			}
		}
		if err := s.client.ExternalIdentity.UpdateOneID(chosen.ID).
			SetIsPrimary(true).
			Exec(ctx); err != nil {
			if isUniqueViolation(err) {
				// Another replica promoted a primary row concurrently; idempotent.
				continue
			}
			return promoted, fmt.Errorf("backfill primary external identity %s: %w", chosen.ID, err)
		}
		promoted++
	}

	return promoted, nil
}
