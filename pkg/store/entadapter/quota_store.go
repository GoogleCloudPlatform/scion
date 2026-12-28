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
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entitlementbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/limitdefinition"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usagereservation"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// QuotaStore implements store.QuotaStore using Ent ORM.
type QuotaStore struct {
	client *ent.Client
	// inTx is true on the store WithTx passes to its callback; the
	// transaction-scoped LockBrokerBudget refuses to run without it.
	inTx bool
	// beforeObservationWrite, when set (tests only), runs inside the
	// entitlement binding transaction right before mutating
	// quota_pool_observations so tests can verify atomic rollback.
	beforeObservationWrite func(ctx context.Context) error
}

// NewQuotaStore creates a new Ent-backed QuotaStore.
func NewQuotaStore(client *ent.Client) *QuotaStore {
	return &QuotaStore{client: client}
}

// ---------------------------------------------------------------------------
// Conversion helpers
// ---------------------------------------------------------------------------

func entLimitDefinitionToStore(ld *ent.LimitDefinition) *store.LimitDefinition {
	return &store.LimitDefinition{
		ID:           ld.ID.String(),
		Name:         ld.Name,
		ResourceType: ld.ResourceType,
		Unit:         ld.Unit,
		Description:  ld.Description,
		DefaultValue: ld.DefaultValue,
		System:       ld.System,
		CreatedAt:    ld.CreatedAt,
		UpdatedAt:    ld.UpdatedAt,
	}
}

func entEntitlementBindingToStore(eb *ent.EntitlementBinding) *store.EntitlementBinding {
	var tokenAction *string
	if eb.TokenAction != nil {
		v := *eb.TokenAction
		tokenAction = &v
	}
	return &store.EntitlementBinding{
		ID:                eb.ID.String(),
		LimitDefinitionID: eb.LimitDefinitionID.String(),
		SubjectType:       string(eb.SubjectType),
		SubjectID:         eb.SubjectID,
		ScopeType:         string(eb.ScopeType),
		ScopeID:           eb.ScopeID,
		Value:             eb.Value,
		TokenAction:       tokenAction,
		CreatedBy:         eb.CreatedBy,
		CreatedAt:         eb.CreatedAt,
		UpdatedAt:         eb.UpdatedAt,
	}
}

func entUsageReservationToStore(ur *ent.UsageReservation) *store.UsageReservation {
	return &store.UsageReservation{
		ID:                ur.ID.String(),
		LimitDefinitionID: ur.LimitDefinitionID.String(),
		SubjectID:         ur.SubjectID,
		ScopeType:         string(ur.ScopeType),
		ScopeID:           ur.ScopeID,
		ResourceID:        ur.ResourceID,
		Reserved:          ur.Reserved,
		CreatedAt:         ur.CreatedAt,
		ReleasedAt:        ur.ReleasedAt,
	}
}

// ---------------------------------------------------------------------------
// LimitDefinition CRUD
// ---------------------------------------------------------------------------

// CreateLimitDefinition creates a new limit definition.
func (q *QuotaStore) CreateLimitDefinition(ctx context.Context, def *store.LimitDefinition) (*store.LimitDefinition, error) {
	builder := q.client.LimitDefinition.Create().
		SetName(def.Name).
		SetResourceType(def.ResourceType).
		SetUnit(def.Unit).
		SetDescription(def.Description).
		SetDefaultValue(def.DefaultValue).
		SetSystem(def.System)

	if def.ID != "" {
		uid, err := parseUUID(def.ID)
		if err != nil {
			return nil, err
		}
		builder.SetID(uid)
	}

	created, err := builder.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entLimitDefinitionToStore(created), nil
}

// GetLimitDefinition retrieves a limit definition by ID.
func (q *QuotaStore) GetLimitDefinition(ctx context.Context, id string) (*store.LimitDefinition, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	ld, err := q.client.LimitDefinition.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entLimitDefinitionToStore(ld), nil
}

// GetLimitDefinitionByName retrieves a limit definition by name.
func (q *QuotaStore) GetLimitDefinitionByName(ctx context.Context, name string) (*store.LimitDefinition, error) {
	ld, err := q.client.LimitDefinition.Query().
		Where(limitdefinition.NameEQ(name)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entLimitDefinitionToStore(ld), nil
}

// ListLimitDefinitions returns all limit definitions.
func (q *QuotaStore) ListLimitDefinitions(ctx context.Context) ([]*store.LimitDefinition, error) {
	lds, err := q.client.LimitDefinition.Query().
		Order(ent.Asc(limitdefinition.FieldName)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	result := make([]*store.LimitDefinition, len(lds))
	for i, ld := range lds {
		result[i] = entLimitDefinitionToStore(ld)
	}
	return result, nil
}

// UpdateLimitDefinition updates an existing limit definition.
func (q *QuotaStore) UpdateLimitDefinition(ctx context.Context, def *store.LimitDefinition) (*store.LimitDefinition, error) {
	uid, err := parseGetID(def.ID)
	if err != nil {
		return nil, err
	}
	updated, err := q.client.LimitDefinition.UpdateOneID(uid).
		SetName(def.Name).
		SetResourceType(def.ResourceType).
		SetUnit(def.Unit).
		SetDescription(def.Description).
		SetDefaultValue(def.DefaultValue).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entLimitDefinitionToStore(updated), nil
}

// DeleteLimitDefinition deletes a limit definition by ID. Any historical
// released usage_reservations referencing the limit definition are removed
// first in the same transaction so the NO ACTION foreign key does not block
// deletion; active (unreleased) reservations still prevent deletion.
func (q *QuotaStore) DeleteLimitDefinition(ctx context.Context, id string) error {
	uid, err := parseGetID(id)
	if err != nil {
		return err
	}
	tx, err := q.client.Tx(ctx)
	if err != nil {
		return mapError(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.UsageReservation.Delete().
		Where(
			usagereservation.LimitDefinitionIDEQ(uid),
			usagereservation.ReleasedAtNotNil(),
		).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if err := tx.LimitDefinition.DeleteOneID(uid).Exec(ctx); err != nil {
		return mapError(err)
	}
	return mapError(tx.Commit())
}

// ---------------------------------------------------------------------------
// EntitlementBinding CRUD
// ---------------------------------------------------------------------------

func (q *QuotaStore) withTx(ctx context.Context, fn func(client *ent.Client) error) error {
	if q.inTx {
		return fn(q.client)
	}
	tx, err := q.client.Tx(ctx)
	if err != nil {
		return mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx.Client()); err != nil {
		return err
	}
	return mapError(tx.Commit())
}

func entitlementProjectScopeID(b *ent.EntitlementBinding) string {
	if b == nil || string(b.ScopeType) != store.QuotaScopeProject {
		return ""
	}
	return b.ScopeID
}

// syncWeightedPoolObservationTx updates quota_pool_observations atomically
// inside the same database transaction as an entitlement binding create,
// update, or delete when limitDefID is a weighted pooled group budget limit.
func (q *QuotaStore) syncWeightedPoolObservationTx(
	ctx context.Context,
	client *ent.Client,
	limitDefID uuid.UUID,
	prev, next *ent.EntitlementBinding,
	now time.Time,
) error {
	def, err := client.LimitDefinition.Get(ctx, limitDefID)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil
		}
		return mapError(err)
	}
	if !store.IsWeightedPooledGroupBudgetLimit(def.Name) {
		return nil
	}
	spec, ok := store.UsageBudgetLimitSpecByName(def.Name)
	if !ok {
		return nil
	}
	if q.beforeObservationWrite != nil {
		if err := q.beforeObservationWrite(ctx); err != nil {
			return err
		}
	}

	if next != nil && string(next.SubjectType) == store.EntitlementSubjectGroup && next.SubjectID != "" && next.Value > 0 {
		if _, err := recordQuotaPoolObservationStartTx(ctx, client, next.SubjectID, entitlementProjectScopeID(next), string(spec.WindowKind), now); err != nil {
			return err
		}
	}

	if prev != nil && string(prev.SubjectType) == store.EntitlementSubjectGroup && prev.SubjectID != "" && prev.Value > 0 {
		prevProj := entitlementProjectScopeID(prev)
		deactivated := next == nil ||
			next.Value <= 0 ||
			string(next.SubjectType) != store.EntitlementSubjectGroup ||
			next.SubjectID != prev.SubjectID ||
			entitlementProjectScopeID(next) != prevProj
		if deactivated {
			remaining, err := client.EntitlementBinding.Query().
				Where(
					entitlementbinding.LimitDefinitionIDEQ(limitDefID),
					entitlementbinding.SubjectTypeEQ(entitlementbinding.SubjectTypeGroup),
					entitlementbinding.SubjectIDEQ(prev.SubjectID),
					entitlementbinding.ScopeTypeEQ(prev.ScopeType),
					entitlementbinding.ScopeIDEQ(prev.ScopeID),
					entitlementbinding.ValueGT(0),
				).
				Exist(ctx)
			if err != nil {
				return mapError(err)
			}
			if !remaining {
				if err := endQuotaPoolObservationTx(ctx, client, prev.SubjectID, prevProj, string(spec.WindowKind), now); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// CreateEntitlementBinding creates a new entitlement binding, atomically
// starting or preserving the pool's observation episode when the binding is a
// positive weighted pooled group budget limit.
func (q *QuotaStore) CreateEntitlementBinding(ctx context.Context, binding *store.EntitlementBinding) (*store.EntitlementBinding, error) {
	ldUID, err := parseUUID(binding.LimitDefinitionID)
	if err != nil {
		return nil, err
	}
	var explicitID *uuid.UUID
	if binding.ID != "" {
		uid, err := parseUUID(binding.ID)
		if err != nil {
			return nil, err
		}
		explicitID = &uid
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	var created *ent.EntitlementBinding
	if err := q.withTx(ctx, func(client *ent.Client) error {
		builder := client.EntitlementBinding.Create().
			SetLimitDefinitionID(ldUID).
			SetSubjectType(entitlementbinding.SubjectType(binding.SubjectType)).
			SetSubjectID(binding.SubjectID).
			SetScopeType(entitlementbinding.ScopeType(binding.ScopeType)).
			SetScopeID(binding.ScopeID).
			SetValue(binding.Value).
			SetNillableTokenAction(binding.TokenAction).
			SetCreatedBy(binding.CreatedBy).
			SetCreatedAt(now).
			SetUpdatedAt(now)
		if explicitID != nil {
			builder.SetID(*explicitID)
		}
		row, err := builder.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if err := q.syncWeightedPoolObservationTx(ctx, client, ldUID, nil, row, now); err != nil {
			return err
		}
		created = row
		return nil
	}); err != nil {
		return nil, err
	}
	return entEntitlementBindingToStore(created), nil
}

// GetEntitlementBinding retrieves an entitlement binding by ID.
func (q *QuotaStore) GetEntitlementBinding(ctx context.Context, id string) (*store.EntitlementBinding, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	eb, err := q.client.EntitlementBinding.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entEntitlementBindingToStore(eb), nil
}

// ListEntitlementBindings returns all entitlement bindings for a limit definition.
func (q *QuotaStore) ListEntitlementBindings(ctx context.Context, limitDefinitionID string) ([]*store.EntitlementBinding, error) {
	ldUID, err := parseUUID(limitDefinitionID)
	if err != nil {
		return nil, err
	}
	ebs, err := q.client.EntitlementBinding.Query().
		Where(entitlementbinding.LimitDefinitionIDEQ(ldUID)).
		Order(ent.Asc(entitlementbinding.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	result := make([]*store.EntitlementBinding, len(ebs))
	for i, eb := range ebs {
		result[i] = entEntitlementBindingToStore(eb)
	}
	return result, nil
}

// ListEntitlementBindingsForSubject returns all entitlement bindings for a given subject.
func (q *QuotaStore) ListEntitlementBindingsForSubject(ctx context.Context, subjectType, subjectID string) ([]*store.EntitlementBinding, error) {
	ebs, err := q.client.EntitlementBinding.Query().
		Where(
			entitlementbinding.SubjectTypeEQ(entitlementbinding.SubjectType(subjectType)),
			entitlementbinding.SubjectIDEQ(subjectID),
		).
		Order(ent.Asc(entitlementbinding.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	result := make([]*store.EntitlementBinding, len(ebs))
	for i, eb := range ebs {
		result[i] = entEntitlementBindingToStore(eb)
	}
	return result, nil
}

// UpdateEntitlementBinding updates an existing entitlement binding, atomically
// updating weighted pool observation episodes within the same transaction.
func (q *QuotaStore) UpdateEntitlementBinding(ctx context.Context, binding *store.EntitlementBinding) (*store.EntitlementBinding, error) {
	uid, err := parseGetID(binding.ID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !binding.UpdatedAt.IsZero() {
		prev := binding.UpdatedAt.UTC().Truncate(time.Microsecond)
		if !now.After(prev) {
			now = prev.Add(time.Microsecond)
		}
	}
	var updated *ent.EntitlementBinding
	if err := q.withTx(ctx, func(client *ent.Client) error {
		prevRow, err := client.EntitlementBinding.Get(ctx, uid)
		if err != nil {
			return mapError(err)
		}
		upd := client.EntitlementBinding.UpdateOneID(uid).
			SetSubjectType(entitlementbinding.SubjectType(binding.SubjectType)).
			SetSubjectID(binding.SubjectID).
			SetScopeType(entitlementbinding.ScopeType(binding.ScopeType)).
			SetScopeID(binding.ScopeID).
			SetValue(binding.Value).
			SetUpdatedAt(now)
		if binding.TokenAction != nil && *binding.TokenAction != "" {
			upd.SetTokenAction(*binding.TokenAction)
		} else {
			upd.ClearTokenAction()
		}
		row, err := upd.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if err := q.syncWeightedPoolObservationTx(ctx, client, prevRow.LimitDefinitionID, prevRow, row, now); err != nil {
			return err
		}
		updated = row
		return nil
	}); err != nil {
		return nil, err
	}
	return entEntitlementBindingToStore(updated), nil
}

// UpdateEntitlementBindingIfMatch implements store.QuotaStore.UpdateEntitlementBindingIfMatch.
// Uses a [expectedUTC, expectedUTC+1µs) window so conditional updates are atomic
// on both Postgres (microsecond TIMESTAMPTZ) and SQLite (nanosecond text timestamps),
// and always advances updated_at by at least 1µs past expectedUTC.
func (q *QuotaStore) UpdateEntitlementBindingIfMatch(ctx context.Context, binding *store.EntitlementBinding, expectedUpdatedAt time.Time) (*store.EntitlementBinding, error) {
	uid, err := parseGetID(binding.ID)
	if err != nil {
		return nil, err
	}
	expectedUTC := expectedUpdatedAt.UTC().Truncate(time.Microsecond)
	nextUpdatedAt := time.Now().UTC().Truncate(time.Microsecond)
	if !nextUpdatedAt.After(expectedUTC) {
		nextUpdatedAt = expectedUTC.Add(time.Microsecond)
	}

	var updated *ent.EntitlementBinding
	if err := q.withTx(ctx, func(client *ent.Client) error {
		prevRow, err := client.EntitlementBinding.Get(ctx, uid)
		if err != nil {
			return mapError(err)
		}
		upd := client.EntitlementBinding.Update().
			Where(
				entitlementbinding.IDEQ(uid),
				entitlementbinding.UpdatedAtGTE(expectedUTC),
				entitlementbinding.UpdatedAtLT(expectedUTC.Add(time.Microsecond)),
			).
			SetSubjectType(entitlementbinding.SubjectType(binding.SubjectType)).
			SetSubjectID(binding.SubjectID).
			SetScopeType(entitlementbinding.ScopeType(binding.ScopeType)).
			SetScopeID(binding.ScopeID).
			SetValue(binding.Value).
			SetUpdatedAt(nextUpdatedAt)
		if binding.TokenAction != nil && *binding.TokenAction != "" {
			upd.SetTokenAction(*binding.TokenAction)
		} else {
			upd.ClearTokenAction()
		}

		n, err := upd.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return store.ErrRevisionConflict
		}

		row, err := client.EntitlementBinding.Get(ctx, uid)
		if err != nil {
			return mapError(err)
		}
		if err := q.syncWeightedPoolObservationTx(ctx, client, prevRow.LimitDefinitionID, prevRow, row, nextUpdatedAt); err != nil {
			return err
		}
		updated = row
		return nil
	}); err != nil {
		return nil, err
	}
	return entEntitlementBindingToStore(updated), nil
}

// DeleteEntitlementBinding deletes an entitlement binding by ID, atomically
// ending any weighted pool observation episode when the last positive binding
// for that pool scope is removed.
func (q *QuotaStore) DeleteEntitlementBinding(ctx context.Context, id string) error {
	uid, err := parseGetID(id)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	return q.withTx(ctx, func(client *ent.Client) error {
		prevRow, err := client.EntitlementBinding.Get(ctx, uid)
		if err != nil {
			return mapError(err)
		}
		if err := client.EntitlementBinding.DeleteOneID(uid).Exec(ctx); err != nil {
			return mapError(err)
		}
		return q.syncWeightedPoolObservationTx(ctx, client, prevRow.LimitDefinitionID, prevRow, nil, now)
	})
}

// ---------------------------------------------------------------------------
// UsageReservation operations
// ---------------------------------------------------------------------------

// CreateUsageReservation creates a new usage reservation.
func (q *QuotaStore) CreateUsageReservation(ctx context.Context, reservation *store.UsageReservation) (*store.UsageReservation, error) {
	ldUID, err := parseUUID(reservation.LimitDefinitionID)
	if err != nil {
		return nil, err
	}

	builder := q.client.UsageReservation.Create().
		SetLimitDefinitionID(ldUID).
		SetSubjectID(reservation.SubjectID).
		SetScopeType(usagereservation.ScopeType(reservation.ScopeType)).
		SetScopeID(reservation.ScopeID).
		SetResourceID(reservation.ResourceID).
		SetReserved(reservation.Reserved)

	// CreatedAt is normally left to the schema default (time.Now at
	// creation); callers that need to backdate a reservation — e.g. tests
	// simulating a reservation old enough to clear
	// reconcileMinReservationAge — may set it explicitly.
	if !reservation.CreatedAt.IsZero() {
		builder.SetCreatedAt(reservation.CreatedAt)
	}

	if reservation.ID != "" {
		uid, err := parseUUID(reservation.ID)
		if err != nil {
			return nil, err
		}
		builder.SetID(uid)
	}

	created, err := builder.Save(ctx)
	if err != nil {
		mapped := mapError(err)
		if errors.Is(mapped, store.ErrAlreadyExists) && isActiveReservationViolation(reservation, err) {
			return nil, store.ErrActiveReservationExists
		}
		return nil, mapped
	}
	return entUsageReservationToStore(created), nil
}

// isActiveReservationViolation reports whether a unique violation from
// CreateUsageReservation came from the unique active (limit_definition_id,
// resource_id) index. The table has two unique indexes, that one and the
// primary key. With a generated ID only the former can be violated; with a
// caller-supplied ID, the error text names the index's resource_id column
// (SQLite lists the columns; Postgres names the index after them), which a
// primary key violation does not.
func isActiveReservationViolation(reservation *store.UsageReservation, err error) bool {
	if reservation.ID == "" {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "resource_id")
}

// CountActiveReservations counts non-released reservations for a specific
// limit, subject, and scope.
func (q *QuotaStore) CountActiveReservations(ctx context.Context, limitDefinitionID, subjectID, scopeType, scopeID string) (int64, error) {
	ldUID, err := parseUUID(limitDefinitionID)
	if err != nil {
		return 0, err
	}
	count, err := q.client.UsageReservation.Query().
		Where(
			usagereservation.LimitDefinitionIDEQ(ldUID),
			usagereservation.SubjectIDEQ(subjectID),
			usagereservation.ScopeTypeEQ(usagereservation.ScopeType(scopeType)),
			usagereservation.ScopeIDEQ(scopeID),
			usagereservation.ReleasedAtIsNil(),
		).
		Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return int64(count), nil
}

// HasActiveReservation reports whether resourceID already holds a
// non-released reservation for the given limit, regardless of scope.
func (q *QuotaStore) HasActiveReservation(ctx context.Context, limitDefinitionID, resourceID string) (bool, error) {
	ldUID, err := parseUUID(limitDefinitionID)
	if err != nil {
		return false, err
	}
	count, err := q.client.UsageReservation.Query().
		Where(
			usagereservation.LimitDefinitionIDEQ(ldUID),
			usagereservation.ResourceIDEQ(resourceID),
			usagereservation.ReleasedAtIsNil(),
		).
		Count(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return count > 0, nil
}

// GetActiveReservation returns resourceID's non-released reservation for
// the given limit, whatever its scope, or store.ErrNotFound when none.
func (q *QuotaStore) GetActiveReservation(ctx context.Context, limitDefinitionID, resourceID string) (*store.UsageReservation, error) {
	ldUID, err := parseUUID(limitDefinitionID)
	if err != nil {
		return nil, err
	}
	r, err := q.client.UsageReservation.Query().
		Where(
			usagereservation.LimitDefinitionIDEQ(ldUID),
			usagereservation.ResourceIDEQ(resourceID),
			usagereservation.ReleasedAtIsNil(),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entUsageReservationToStore(r), nil
}

// ReleaseReservation releases a reservation by setting released_at.
// Matches on limit_definition_id and resource_id.
func (q *QuotaStore) ReleaseReservation(ctx context.Context, limitDefinitionID, resourceID string) error {
	ldUID, err := parseUUID(limitDefinitionID)
	if err != nil {
		return err
	}
	now := time.Now()
	n, err := q.client.UsageReservation.Update().
		Where(
			usagereservation.LimitDefinitionIDEQ(ldUID),
			usagereservation.ResourceIDEQ(resourceID),
			usagereservation.ReleasedAtIsNil(),
		).
		SetReleasedAt(now).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// ReleaseReservationByID releases the reservation with reservationID while
// it is still active, in one conditional write; store.ErrNotFound when no
// active row has that ID, including a malformed ID.
func (q *QuotaStore) ReleaseReservationByID(ctx context.Context, reservationID string) error {
	uid, err := parseGetID(reservationID)
	if err != nil {
		return err
	}
	n, err := q.client.UsageReservation.Update().
		Where(
			usagereservation.IDEQ(uid),
			usagereservation.ReleasedAtIsNil(),
		).
		SetReleasedAt(time.Now()).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// ReleaseReservationsByResource releases all reservations for a given resource ID.
func (q *QuotaStore) ReleaseReservationsByResource(ctx context.Context, resourceID string) error {
	now := time.Now()
	_, err := q.client.UsageReservation.Update().
		Where(
			usagereservation.ResourceIDEQ(resourceID),
			usagereservation.ReleasedAtIsNil(),
		).
		SetReleasedAt(now).
		Save(ctx)
	return mapError(err)
}

// AggregateActiveReservations counts the active reservations for a limit
// and scope across every subject and sums their Reserved amounts, optionally
// restricted to resource IDs with the given prefix.
func (q *QuotaStore) AggregateActiveReservations(ctx context.Context, limitDefinitionID, scopeType, scopeID, resourceIDPrefix string) (store.ReservationAggregate, error) {
	ldUID, err := parseUUID(limitDefinitionID)
	if err != nil {
		return store.ReservationAggregate{}, err
	}
	preds := []predicate.UsageReservation{
		usagereservation.LimitDefinitionIDEQ(ldUID),
		usagereservation.ScopeTypeEQ(usagereservation.ScopeType(scopeType)),
		usagereservation.ScopeIDEQ(scopeID),
		usagereservation.ReleasedAtIsNil(),
	}
	if resourceIDPrefix != "" {
		preds = append(preds, usagereservation.ResourceIDHasPrefix(resourceIDPrefix))
	}
	var rows []struct {
		Count       int64  `sql:"count"`
		SumReserved *int64 `sql:"sum_reserved"`
	}
	if err := q.client.UsageReservation.Query().
		Where(preds...).
		Aggregate(
			ent.As(ent.Count(), "count"),
			ent.As(ent.Sum(usagereservation.FieldReserved), "sum_reserved"),
		).
		Scan(ctx, &rows); err != nil {
		return store.ReservationAggregate{}, mapError(err)
	}
	if len(rows) == 0 {
		return store.ReservationAggregate{}, nil
	}
	agg := store.ReservationAggregate{Count: rows[0].Count}
	if rows[0].SumReserved != nil {
		agg.Sum = *rows[0].SumReserved
	}
	return agg, nil
}

// LockBrokerBudget takes the transaction-scoped per-broker budget advisory
// lock (store.LockBrokerBudget, StableProjectHash(brokerID)) on PostgreSQL.
// It must run inside WithTx; on SQLite it is a no-op once inside one.
func (q *QuotaStore) LockBrokerBudget(ctx context.Context, brokerID string) error {
	if !q.inTx {
		return fmt.Errorf("%w: LockBrokerBudget must be called inside WithTx", store.ErrInvalidInput)
	}
	if brokerID == "" {
		return fmt.Errorf("%w: LockBrokerBudget requires a broker ID", store.ErrInvalidInput)
	}
	drv := q.client.Driver()
	if drv.Dialect() != dialect.Postgres {
		return nil
	}
	if err := drv.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)",
		[]any{int32(store.LockBrokerBudget), store.StableProjectHash(brokerID)}, nil); err != nil {
		return fmt.Errorf("lock broker budget %s: %w", brokerID, err)
	}
	return nil
}

// ListActiveReservationsByScopeType returns active (non-released)
// reservations for a limit across every scope ID of scopeType, ordered by
// created_at ascending, in one query.
func (q *QuotaStore) ListActiveReservationsByScopeType(ctx context.Context, limitDefinitionID, scopeType string) ([]*store.UsageReservation, error) {
	ldUID, err := parseUUID(limitDefinitionID)
	if err != nil {
		return nil, err
	}
	urs, err := q.client.UsageReservation.Query().
		Where(
			usagereservation.LimitDefinitionIDEQ(ldUID),
			usagereservation.ScopeTypeEQ(usagereservation.ScopeType(scopeType)),
			usagereservation.ReleasedAtIsNil(),
		).
		Order(ent.Asc(usagereservation.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	result := make([]*store.UsageReservation, len(urs))
	for i, ur := range urs {
		result[i] = entUsageReservationToStore(ur)
	}
	return result, nil
}

// CountActiveReservationsByScope returns active (non-released) reservation
// counts for a limit and scopeType, grouped by scope ID, in one query.
func (q *QuotaStore) CountActiveReservationsByScope(ctx context.Context, limitDefinitionID, scopeType string) (map[string]int64, error) {
	ldUID, err := parseUUID(limitDefinitionID)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ScopeID string `json:"scope_id"`
		Count   int64  `json:"count"`
	}
	err = q.client.UsageReservation.Query().
		Where(
			usagereservation.LimitDefinitionIDEQ(ldUID),
			usagereservation.ScopeTypeEQ(usagereservation.ScopeType(scopeType)),
			usagereservation.ReleasedAtIsNil(),
		).
		GroupBy(usagereservation.FieldScopeID).
		Aggregate(ent.Count()).
		Scan(ctx, &rows)
	if err != nil {
		return nil, mapError(err)
	}
	counts := make(map[string]int64, len(rows))
	for _, r := range rows {
		counts[r.ScopeID] = r.Count
	}
	return counts, nil
}

// ListActiveReservations returns active (non-released) reservations for a limit and scope.
func (q *QuotaStore) ListActiveReservations(ctx context.Context, limitDefinitionID, scopeType, scopeID string) ([]*store.UsageReservation, error) {
	ldUID, err := parseUUID(limitDefinitionID)
	if err != nil {
		return nil, err
	}
	urs, err := q.client.UsageReservation.Query().
		Where(
			usagereservation.LimitDefinitionIDEQ(ldUID),
			usagereservation.ScopeTypeEQ(usagereservation.ScopeType(scopeType)),
			usagereservation.ScopeIDEQ(scopeID),
			usagereservation.ReleasedAtIsNil(),
		).
		Order(ent.Asc(usagereservation.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	result := make([]*store.UsageReservation, len(urs))
	for i, ur := range urs {
		result[i] = entUsageReservationToStore(ur)
	}
	return result, nil
}

// ReleaseReservationIfAgent releases agentID's active reservation for the
// limit only if cond holds on the agent row, in one transaction: the agent
// row is read under SELECT ... FOR UPDATE on Postgres (SQLite serializes
// writers), cond is evaluated on that row, and the release is written in
// the same transaction. A malformed agent ID is a missing row
// (store.ErrNotFound).
func (q *QuotaStore) ReleaseReservationIfAgent(ctx context.Context, limitDefinitionID, agentID string, cond store.AgentReleaseCond) (bool, error) {
	ldUID, err := parseUUID(limitDefinitionID)
	if err != nil {
		return false, err
	}
	agentUID, err := parseGetID(agentID)
	if err != nil {
		return false, err
	}
	var resUID uuid.UUID
	if cond.ReservationID != "" {
		if resUID, err = parseGetID(cond.ReservationID); err != nil {
			return false, nil // no reservation can have that ID
		}
	}
	tx, err := q.client.Tx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	aq := tx.Agent.Query().Where(agent.IDEQ(agentUID))
	if q.client.Driver().Dialect() == dialect.Postgres {
		aq = aq.ForUpdate()
	}
	row, err := aq.Only(ctx)
	if err != nil {
		if !cond.OnlyIfAgentAbsent || !ent.IsNotFound(err) {
			return false, mapError(err)
		}
	} else {
		now := cond.Now
		if now.IsZero() && (cond.OnlyIfDeleteHeld || (cond.LegacyRunningGrace > 0 && (cond.NotCounted || cond.NotCountedPhase))) {
			now, err = entTxStoreNow(ctx, tx, q.client.Driver().Dialect() == dialect.Postgres)
			if err != nil {
				return false, err
			}
		}
		if !cond.HoldsAt(entAgentToStore(row), now) {
			return false, nil
		}
	}
	upd := tx.UsageReservation.Update().
		Where(
			usagereservation.LimitDefinitionIDEQ(ldUID),
			usagereservation.ResourceIDEQ(agentID),
			usagereservation.ReleasedAtIsNil(),
		)
	if cond.ReservationID != "" {
		upd = upd.Where(usagereservation.IDEQ(resUID))
	}
	n, err := upd.SetReleasedAt(time.Now()).Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return false, mapError(err)
	}
	return n > 0, nil
}

// ReleaseReservationIfScopeBrokerAbsent releases the active reservation
// reservationID only while no Runtime Broker has the ID scopeID, in one
// conditional write:
//
//	UPDATE usage_reservations SET released_at = now
//	WHERE id = :rid AND scope_type = 'broker' AND scope_id = :scopeID
//	  AND released_at IS NULL
//	  AND NOT EXISTS (SELECT 1 FROM runtime_brokers WHERE id = :scopeUUID)
//
// scopeID is parsed first. An unparseable scope ID matches no broker (as
// GetRuntimeBroker reports ErrNotFound for it), so the row is released with
// no broker check. A parsed one is bound as the typed UUID, so the
// comparison is canonical and Postgres never casts a non-UUID literal.
func (q *QuotaStore) ReleaseReservationIfScopeBrokerAbsent(ctx context.Context, reservationID, scopeID string) (bool, error) {
	resUID, err := parseGetID(reservationID)
	if err != nil {
		return false, nil // no reservation can have that ID
	}
	upd := q.client.UsageReservation.Update().
		Where(
			usagereservation.IDEQ(resUID),
			usagereservation.ScopeTypeEQ(usagereservation.ScopeType(store.QuotaScopeBroker)),
			usagereservation.ScopeIDEQ(scopeID),
			usagereservation.ReleasedAtIsNil(),
		)
	if scopeUID, perr := uuid.Parse(scopeID); perr == nil {
		upd = upd.Where(func(s *entsql.Selector) {
			s.Where(entsql.NotExists(
				entsql.Select(runtimebroker.FieldID).
					From(entsql.Table(runtimebroker.Table)).
					Where(entsql.EQ(runtimebroker.FieldID, scopeUID)),
			))
		})
	}
	n, err := upd.SetReleasedAt(time.Now()).Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n > 0, nil
}

// TransferHookFunc is the in-transaction test hook of
// TransferBrokerReservation. It is called with the transaction's own tx, so
// an injected write or failure joins the transaction, at these steps:
//   - "locked": after step 3 completed (the agent row and its reservation
//     are read and locked, and the FromReservationID check passed), before
//     step 4 and any write. It does not fire on the step-2 AgentElsewhere
//     or Stale exits, or on the step-3 Stale exit.
//   - "released": after step 7 released the held row; only when step 7 ran.
//   - "before_insert": immediately before step 8, whenever step 8 runs.
//
// A non-nil return aborts the transfer with that error, rolling everything
// back. On SQLite (one pooled connection) a hook may only use tx or return
// an error; a store call outside tx self-deadlocks.
type TransferHookFunc func(ctx context.Context, tx *ent.Tx, step string, req store.BrokerReservationTransfer) error

// transferBrokerReservationTestHook holds the TransferHookFunc in effect;
// nil in production. An atomic pointer, so a background goroutine left over
// from an earlier test that reads it while a test sets it is not a data
// race.
var transferBrokerReservationTestHook atomic.Pointer[TransferHookFunc]

// SetTransferBrokerReservationTestHook installs fn as the in-transaction
// hook of TransferBrokerReservation and returns a func that restores the
// previous value. For tests only; the hook is nil in production. The hook
// is process-global: a test that sets it must not call t.Parallel.
func SetTransferBrokerReservationTestHook(fn TransferHookFunc) (restore func()) {
	var p *TransferHookFunc
	if fn != nil {
		p = &fn
	}
	prev := transferBrokerReservationTestHook.Swap(p)
	return func() { transferBrokerReservationTestHook.Store(prev) }
}

// Steps at which TransferBrokerReservation calls its test hook.
const (
	transferStepLocked       = "locked"
	transferStepReleased     = "released"
	transferStepBeforeInsert = "before_insert"
)

// runTransferHook calls the test hook, if one is set, at step.
func runTransferHook(ctx context.Context, tx *ent.Tx, step string, req store.BrokerReservationTransfer) error {
	if h := transferBrokerReservationTestHook.Load(); h != nil {
		return (*h)(ctx, tx, step, req)
	}
	return nil
}

// TransferBrokerReservation moves or records req.AgentID's active
// reservation for the limit onto req.ToBrokerID in one transaction (see
// store.QuotaStore.TransferBrokerReservation for the steps). Every
// statement runs through tx: on SQLite the pool has one connection, so a
// statement on q.client inside the transaction would deadlock. The agent
// row is locked first, then the reservation row (FOR UPDATE on Postgres
// only), the order ReleaseReservationIfAgent uses, so the two serialize. A
// malformed agent ID is a missing row (store.ErrNotFound); a malformed
// FromReservationID names no row (TransferStale).
func (q *QuotaStore) TransferBrokerReservation(ctx context.Context, req store.BrokerReservationTransfer) (store.BrokerReservationTransferResult, error) {
	var none store.BrokerReservationTransferResult
	if req.CreateIfAbsent && req.FromReservationID != "" {
		return none, store.ErrInvalidTransfer
	}
	ldUID, err := parseUUID(req.LimitDefinitionID)
	if err != nil {
		return none, err
	}
	agentUID, err := parseGetID(req.AgentID)
	if err != nil {
		return none, err
	}
	var fromUID uuid.UUID
	fromParsed := false
	if req.FromReservationID != "" {
		if fromUID, err = parseGetID(req.FromReservationID); err == nil {
			fromParsed = true
		}
	}
	postgres := q.client.Driver().Dialect() == dialect.Postgres

	tx, err := q.client.Tx(ctx)
	if err != nil {
		return none, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Lock the agent row.
	aq := tx.Agent.Query().Where(agent.IDEQ(agentUID))
	if postgres {
		aq = aq.ForUpdate()
	}
	row, err := aq.Only(ctx)
	if err != nil {
		return none, mapError(err)
	}
	a := entAgentToStore(row)
	if !a.DeletedAt.IsZero() {
		return none, store.ErrNotFound
	}

	// 2. Preconditions on the locked agent row.
	if req.RequireAgentOnTo && a.RuntimeBrokerID != req.ToBrokerID {
		return store.BrokerReservationTransferResult{Outcome: store.TransferAgentElsewhere}, nil
	}
	if req.Cond != nil && !req.Cond.Holds(a) {
		return store.BrokerReservationTransferResult{Outcome: store.TransferStale}, nil
	}

	// 3. The agent's active reservation for the limit, locked.
	rq := tx.UsageReservation.Query().Where(
		usagereservation.LimitDefinitionIDEQ(ldUID),
		usagereservation.ResourceIDEQ(req.AgentID),
		usagereservation.ReleasedAtIsNil(),
	)
	if postgres {
		rq = rq.ForUpdate()
	}
	held, err := rq.Only(ctx)
	switch {
	case ent.IsNotFound(err):
		held = nil
	case err != nil:
		return none, mapError(err)
	}
	if req.FromReservationID != "" && (held == nil || !fromParsed || held.ID != fromUID) {
		return store.BrokerReservationTransferResult{Outcome: store.TransferStale}, nil
	}
	if err := runTransferHook(ctx, tx, transferStepLocked, req); err != nil {
		return none, err
	}

	// 4. Already on the destination: no write.
	if held != nil && string(held.ScopeType) == store.QuotaScopeBroker && held.ScopeID == req.ToBrokerID {
		return store.BrokerReservationTransferResult{Outcome: store.TransferAlreadyOn, ReservationID: held.ID.String()}, nil
	}
	// 5. None held and none to create.
	if held == nil && !req.CreateIfAbsent {
		return store.BrokerReservationTransferResult{Outcome: store.TransferAbsent}, nil
	}

	// 6. The cap check on the destination, with Reserve's count predicate.
	if req.Cap > 0 {
		count, err := tx.UsageReservation.Query().
			Where(
				usagereservation.LimitDefinitionIDEQ(ldUID),
				usagereservation.SubjectIDEQ(req.ToBrokerID),
				usagereservation.ScopeTypeEQ(usagereservation.ScopeType(store.QuotaScopeBroker)),
				usagereservation.ScopeIDEQ(req.ToBrokerID),
				usagereservation.ReleasedAtIsNil(),
			).
			Count(ctx)
		if err != nil {
			return none, mapError(err)
		}
		if int64(count) >= req.Cap {
			return store.BrokerReservationTransferResult{TargetCount: int64(count)}, store.ErrQuotaExceeded
		}
	}

	res := store.BrokerReservationTransferResult{Outcome: store.TransferCreated}
	// 7. Release the held row. A zero-row release never falls through to
	// the insert.
	if held != nil {
		n, err := tx.UsageReservation.Update().
			Where(usagereservation.IDEQ(held.ID), usagereservation.ReleasedAtIsNil()).
			SetReleasedAt(time.Now()).
			Save(ctx)
		if err != nil {
			return none, mapError(err)
		}
		if n != 1 {
			return none, store.ErrTransferRaced
		}
		res = store.BrokerReservationTransferResult{
			Outcome:       store.TransferMoved,
			FromScopeType: string(held.ScopeType),
			FromScopeID:   held.ScopeID,
			ReleasedID:    held.ID.String(),
		}
		if err := runTransferHook(ctx, tx, transferStepReleased, req); err != nil {
			return none, err
		}
	}

	// 8. Insert the reservation on the destination.
	if err := runTransferHook(ctx, tx, transferStepBeforeInsert, req); err != nil {
		return none, err
	}
	created, err := tx.UsageReservation.Create().
		SetLimitDefinitionID(ldUID).
		SetSubjectID(req.ToBrokerID).
		SetScopeType(usagereservation.ScopeType(store.QuotaScopeBroker)).
		SetScopeID(req.ToBrokerID).
		SetResourceID(req.AgentID).
		SetReserved(1).
		SetCreatedAt(time.Now()).
		Save(ctx)
	if err != nil {
		if errors.Is(mapError(err), store.ErrAlreadyExists) {
			return none, store.ErrActiveReservationExists
		}
		return none, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return none, mapError(err)
	}
	res.ReservationID = created.ID.String()
	return res, nil
}

// PurgeReleasedUsageReservations deletes up to batchSize rows from
// usage_reservations where released_at IS NOT NULL and released_at < cutoff,
// oldest first. Active (unreleased) reservations are never deleted.
func (q *QuotaStore) PurgeReleasedUsageReservations(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	const query = `
DELETE FROM usage_reservations
WHERE id IN (
	SELECT id FROM usage_reservations
	WHERE released_at IS NOT NULL
	  AND released_at < ?
	ORDER BY released_at ASC
	LIMIT ?
)`
	return execRetentionDeleteBatch(ctx, q.client, query, []any{cutoff.UTC(), batchSize}, batchSize)
}
