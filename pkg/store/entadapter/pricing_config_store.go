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
	"database/sql"
	"fmt"
	"time"

	"entgo.io/ent/dialect"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/pricingalias"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/pricingconfigrevision"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/pricingoverride"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const pricingConfigRevisionKey = "default"

// PricingConfigStore implements store.PricingConfigStore using Ent ORM.
type PricingConfigStore struct {
	client *ent.Client
	inTx   bool
}

// NewPricingConfigStore creates a new Ent-backed PricingConfigStore.
func NewPricingConfigStore(client *ent.Client) *PricingConfigStore {
	return &PricingConfigStore{client: client}
}

// LockPricingConfig takes the transaction-scoped pricing configuration
// advisory lock on PostgreSQL so concurrent writers serialize before reading
// and validating the full override and alias set. SQLite serializes write
// transactions on its single-writer pool, so once inside WithTx it is a no-op.
func (s *PricingConfigStore) LockPricingConfig(ctx context.Context) error {
	if !s.inTx {
		return fmt.Errorf("%w: LockPricingConfig must be called inside WithTx", store.ErrInvalidInput)
	}
	if s.client.Driver().Dialect() != dialect.Postgres {
		return nil
	}
	var res sql.Result
	if err := s.client.Driver().Exec(ctx, "SELECT pg_advisory_xact_lock($1)", []any{int64(store.LockPricingConfig)}, &res); err != nil {
		return fmt.Errorf("lock pricing config: %w", err)
	}
	return nil
}

func cloneOptionalString(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneOptionalTimeUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

func entPricingOverrideToStore(row *ent.PricingOverride) *store.PricingOverride {
	return &store.PricingOverride{
		ID:                         row.ID.String(),
		ModelKey:                   row.ModelKey,
		Provider:                   row.Provider,
		ServiceTier:                row.ServiceTier,
		ContextTierThresholdTokens: row.ContextTierThresholdTokens,
		EffectiveFrom:              row.EffectiveFrom.UTC(),
		EffectiveTo:                cloneOptionalTimeUTC(row.EffectiveTo),
		InputPer1M:                 row.InputPer1m,
		OutputPer1M:                row.OutputPer1m,
		CacheReadPer1M:             cloneOptionalString(row.CacheReadPer1m),
		CacheWrite5mPer1M:          cloneOptionalString(row.CacheWrite5mPer1m),
		CacheWrite1hPer1M:          cloneOptionalString(row.CacheWrite1hPer1m),
		SpeedMultiplier:            cloneOptionalString(row.SpeedMultiplier),
		Priority:                   row.Priority,
		PricingSource:              row.PricingSource,
		Notes:                      row.Notes,
		CreatedBy:                  row.CreatedBy,
		CreatedAt:                  row.CreatedAt.UTC(),
		UpdatedAt:                  row.UpdatedAt.UTC(),
	}
}

func entPricingAliasToStore(row *ent.PricingAlias) *store.PricingAlias {
	return &store.PricingAlias{
		ID:        row.ID.String(),
		Alias:     row.Alias,
		ModelKey:  row.ModelKey,
		Notes:     row.Notes,
		CreatedBy: row.CreatedBy,
		CreatedAt: row.CreatedAt.UTC(),
		UpdatedAt: row.UpdatedAt.UTC(),
	}
}

// GetPricingConfigRevision implements store.PricingConfigStore.
func (s *PricingConfigStore) GetPricingConfigRevision(ctx context.Context) (int64, error) {
	row, err := s.client.PricingConfigRevision.Get(ctx, pricingConfigRevisionKey)
	if err != nil {
		if ent.IsNotFound(err) {
			return 0, nil
		}
		return 0, mapError(err)
	}
	return row.Revision, nil
}

// BumpPricingConfigRevision implements store.PricingConfigStore.
func (s *PricingConfigStore) BumpPricingConfigRevision(ctx context.Context) (int64, error) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	// Use CreateBulk with DoNothing so a skipped insert (the common case once
	// the default row exists) does not fail with sql.ErrNoRows on RETURNING.
	if err := s.client.PricingConfigRevision.CreateBulk(
		s.client.PricingConfigRevision.Create().
			SetID(pricingConfigRevisionKey).
			SetRevision(0).
			SetUpdatedAt(now),
	).OnConflictColumns(pricingconfigrevision.FieldID).
		DoNothing().
		Exec(ctx); err != nil {
		return 0, mapError(err)
	}
	if _, err := s.client.PricingConfigRevision.Update().
		Where(pricingconfigrevision.IDEQ(pricingConfigRevisionKey)).
		AddRevision(1).
		SetUpdatedAt(now).
		Save(ctx); err != nil {
		return 0, mapError(err)
	}
	row, err := s.client.PricingConfigRevision.Get(ctx, pricingConfigRevisionKey)
	if err != nil {
		return 0, mapError(err)
	}
	return row.Revision, nil
}

// ListPricingOverrides implements store.PricingConfigStore.
func (s *PricingConfigStore) ListPricingOverrides(ctx context.Context) ([]*store.PricingOverride, error) {
	rows, err := s.client.PricingOverride.Query().
		Order(
			ent.Asc(pricingoverride.FieldModelKey),
			ent.Asc(pricingoverride.FieldServiceTier),
			ent.Asc(pricingoverride.FieldContextTierThresholdTokens),
			ent.Desc(pricingoverride.FieldPriority),
			ent.Asc(pricingoverride.FieldEffectiveFrom),
			ent.Asc(pricingoverride.FieldID),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.PricingOverride, len(rows))
	for i, r := range rows {
		out[i] = entPricingOverrideToStore(r)
	}
	return out, nil
}

// GetPricingOverride implements store.PricingConfigStore.
func (s *PricingConfigStore) GetPricingOverride(ctx context.Context, id string) (*store.PricingOverride, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	row, err := s.client.PricingOverride.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entPricingOverrideToStore(row), nil
}

// CreatePricingOverride implements store.PricingConfigStore.
func (s *PricingConfigStore) CreatePricingOverride(ctx context.Context, ov *store.PricingOverride) (*store.PricingOverride, error) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	builder := s.client.PricingOverride.Create().
		SetModelKey(ov.ModelKey).
		SetProvider(ov.Provider).
		SetServiceTier(ov.ServiceTier).
		SetContextTierThresholdTokens(ov.ContextTierThresholdTokens).
		SetEffectiveFrom(ov.EffectiveFrom.UTC().Truncate(time.Microsecond)).
		SetNillableEffectiveTo(truncateTimePtr(ov.EffectiveTo)).
		SetInputPer1m(ov.InputPer1M).
		SetOutputPer1m(ov.OutputPer1M).
		SetNillableCacheReadPer1m(ov.CacheReadPer1M).
		SetNillableCacheWrite5mPer1m(ov.CacheWrite5mPer1M).
		SetNillableCacheWrite1hPer1m(ov.CacheWrite1hPer1M).
		SetNillableSpeedMultiplier(ov.SpeedMultiplier).
		SetPriority(ov.Priority).
		SetPricingSource(ov.PricingSource).
		SetNotes(ov.Notes).
		SetCreatedBy(ov.CreatedBy).
		SetCreatedAt(now).
		SetUpdatedAt(now)

	if ov.ID != "" {
		uid, err := parseUUID(ov.ID)
		if err != nil {
			return nil, err
		}
		builder.SetID(uid)
	}

	row, err := builder.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if _, err := s.BumpPricingConfigRevision(ctx); err != nil {
		return nil, err
	}
	return entPricingOverrideToStore(row), nil
}

// UpdatePricingOverrideIfMatch implements store.PricingConfigStore.
func (s *PricingConfigStore) UpdatePricingOverrideIfMatch(ctx context.Context, ov *store.PricingOverride, expectedUpdatedAt time.Time) (*store.PricingOverride, error) {
	uid, err := parseGetID(ov.ID)
	if err != nil {
		return nil, err
	}
	expectedUTC := expectedUpdatedAt.UTC().Truncate(time.Microsecond)
	nextUpdatedAt := time.Now().UTC().Truncate(time.Microsecond)
	if !nextUpdatedAt.After(expectedUTC) {
		nextUpdatedAt = expectedUTC.Add(time.Microsecond)
	}

	upd := s.client.PricingOverride.Update().
		Where(
			pricingoverride.IDEQ(uid),
			pricingoverride.UpdatedAtGTE(expectedUTC),
			pricingoverride.UpdatedAtLT(expectedUTC.Add(time.Microsecond)),
		).
		SetModelKey(ov.ModelKey).
		SetProvider(ov.Provider).
		SetServiceTier(ov.ServiceTier).
		SetContextTierThresholdTokens(ov.ContextTierThresholdTokens).
		SetEffectiveFrom(ov.EffectiveFrom.UTC().Truncate(time.Microsecond)).
		SetInputPer1m(ov.InputPer1M).
		SetOutputPer1m(ov.OutputPer1M).
		SetPriority(ov.Priority).
		SetPricingSource(ov.PricingSource).
		SetNotes(ov.Notes).
		SetUpdatedAt(nextUpdatedAt)

	if ov.EffectiveTo != nil {
		upd.SetEffectiveTo(ov.EffectiveTo.UTC().Truncate(time.Microsecond))
	} else {
		upd.ClearEffectiveTo()
	}
	if ov.CacheReadPer1M != nil {
		upd.SetCacheReadPer1m(*ov.CacheReadPer1M)
	} else {
		upd.ClearCacheReadPer1m()
	}
	if ov.CacheWrite5mPer1M != nil {
		upd.SetCacheWrite5mPer1m(*ov.CacheWrite5mPer1M)
	} else {
		upd.ClearCacheWrite5mPer1m()
	}
	if ov.CacheWrite1hPer1M != nil {
		upd.SetCacheWrite1hPer1m(*ov.CacheWrite1hPer1M)
	} else {
		upd.ClearCacheWrite1hPer1m()
	}
	if ov.SpeedMultiplier != nil {
		upd.SetSpeedMultiplier(*ov.SpeedMultiplier)
	} else {
		upd.ClearSpeedMultiplier()
	}

	n, err := upd.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		exists, existsErr := s.client.PricingOverride.Query().
			Where(pricingoverride.IDEQ(uid)).
			Exist(ctx)
		if existsErr != nil {
			return nil, mapError(existsErr)
		}
		if !exists {
			return nil, store.ErrNotFound
		}
		return nil, store.ErrRevisionConflict
	}

	if _, err := s.BumpPricingConfigRevision(ctx); err != nil {
		return nil, err
	}
	row, err := s.client.PricingOverride.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entPricingOverrideToStore(row), nil
}

// DeletePricingOverrideIfMatch implements store.PricingConfigStore.
func (s *PricingConfigStore) DeletePricingOverrideIfMatch(ctx context.Context, id string, expectedUpdatedAt time.Time) error {
	uid, err := parseGetID(id)
	if err != nil {
		return err
	}
	expectedUTC := expectedUpdatedAt.UTC().Truncate(time.Microsecond)
	n, err := s.client.PricingOverride.Delete().
		Where(
			pricingoverride.IDEQ(uid),
			pricingoverride.UpdatedAtGTE(expectedUTC),
			pricingoverride.UpdatedAtLT(expectedUTC.Add(time.Microsecond)),
		).
		Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		exists, existsErr := s.client.PricingOverride.Query().
			Where(pricingoverride.IDEQ(uid)).
			Exist(ctx)
		if existsErr != nil {
			return mapError(existsErr)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrRevisionConflict
	}
	if _, err := s.BumpPricingConfigRevision(ctx); err != nil {
		return err
	}
	return nil
}

// ListPricingAliases implements store.PricingConfigStore.
func (s *PricingConfigStore) ListPricingAliases(ctx context.Context) ([]*store.PricingAlias, error) {
	rows, err := s.client.PricingAlias.Query().
		Order(
			ent.Asc(pricingalias.FieldAlias),
			ent.Asc(pricingalias.FieldID),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.PricingAlias, len(rows))
	for i, r := range rows {
		out[i] = entPricingAliasToStore(r)
	}
	return out, nil
}

// GetPricingAlias implements store.PricingConfigStore.
func (s *PricingConfigStore) GetPricingAlias(ctx context.Context, id string) (*store.PricingAlias, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	row, err := s.client.PricingAlias.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entPricingAliasToStore(row), nil
}

// CreatePricingAlias implements store.PricingConfigStore.
func (s *PricingConfigStore) CreatePricingAlias(ctx context.Context, al *store.PricingAlias) (*store.PricingAlias, error) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	builder := s.client.PricingAlias.Create().
		SetAlias(al.Alias).
		SetModelKey(al.ModelKey).
		SetNotes(al.Notes).
		SetCreatedBy(al.CreatedBy).
		SetCreatedAt(now).
		SetUpdatedAt(now)

	if al.ID != "" {
		uid, err := parseUUID(al.ID)
		if err != nil {
			return nil, err
		}
		builder.SetID(uid)
	}

	row, err := builder.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if _, err := s.BumpPricingConfigRevision(ctx); err != nil {
		return nil, err
	}
	return entPricingAliasToStore(row), nil
}

// UpdatePricingAliasIfMatch implements store.PricingConfigStore.
func (s *PricingConfigStore) UpdatePricingAliasIfMatch(ctx context.Context, al *store.PricingAlias, expectedUpdatedAt time.Time) (*store.PricingAlias, error) {
	uid, err := parseGetID(al.ID)
	if err != nil {
		return nil, err
	}
	expectedUTC := expectedUpdatedAt.UTC().Truncate(time.Microsecond)
	nextUpdatedAt := time.Now().UTC().Truncate(time.Microsecond)
	if !nextUpdatedAt.After(expectedUTC) {
		nextUpdatedAt = expectedUTC.Add(time.Microsecond)
	}

	n, err := s.client.PricingAlias.Update().
		Where(
			pricingalias.IDEQ(uid),
			pricingalias.UpdatedAtGTE(expectedUTC),
			pricingalias.UpdatedAtLT(expectedUTC.Add(time.Microsecond)),
		).
		SetAlias(al.Alias).
		SetModelKey(al.ModelKey).
		SetNotes(al.Notes).
		SetUpdatedAt(nextUpdatedAt).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		exists, existsErr := s.client.PricingAlias.Query().
			Where(pricingalias.IDEQ(uid)).
			Exist(ctx)
		if existsErr != nil {
			return nil, mapError(existsErr)
		}
		if !exists {
			return nil, store.ErrNotFound
		}
		return nil, store.ErrRevisionConflict
	}

	if _, err := s.BumpPricingConfigRevision(ctx); err != nil {
		return nil, err
	}
	row, err := s.client.PricingAlias.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entPricingAliasToStore(row), nil
}

// DeletePricingAliasIfMatch implements store.PricingConfigStore.
func (s *PricingConfigStore) DeletePricingAliasIfMatch(ctx context.Context, id string, expectedUpdatedAt time.Time) error {
	uid, err := parseGetID(id)
	if err != nil {
		return err
	}
	expectedUTC := expectedUpdatedAt.UTC().Truncate(time.Microsecond)
	n, err := s.client.PricingAlias.Delete().
		Where(
			pricingalias.IDEQ(uid),
			pricingalias.UpdatedAtGTE(expectedUTC),
			pricingalias.UpdatedAtLT(expectedUTC.Add(time.Microsecond)),
		).
		Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		exists, existsErr := s.client.PricingAlias.Query().
			Where(pricingalias.IDEQ(uid)).
			Exist(ctx)
		if existsErr != nil {
			return mapError(existsErr)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrRevisionConflict
	}
	if _, err := s.BumpPricingConfigRevision(ctx); err != nil {
		return err
	}
	return nil
}

// ReplacePricingConfig implements store.PricingConfigStore. It deletes all
// existing operator overrides and aliases, inserts the replacement sets in
// bounded batches, and bumps the config revision once. Must be called inside
// WithTx so any mid-write failure rolls back completely.
func (s *PricingConfigStore) ReplacePricingConfig(ctx context.Context, overrides []*store.PricingOverride, aliases []*store.PricingAlias) (int64, error) {
	if !s.inTx {
		return 0, fmt.Errorf("%w: ReplacePricingConfig must be called inside WithTx", store.ErrInvalidInput)
	}

	if _, err := s.client.PricingOverride.Delete().Exec(ctx); err != nil {
		return 0, mapError(err)
	}
	if _, err := s.client.PricingAlias.Delete().Exec(ctx); err != nil {
		return 0, mapError(err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)

	const overrideBatchSize = 50
	for start := 0; start < len(overrides); start += overrideBatchSize {
		end := start + overrideBatchSize
		if end > len(overrides) {
			end = len(overrides)
		}
		builders := make([]*ent.PricingOverrideCreate, 0, end-start)
		for _, ov := range overrides[start:end] {
			createdAt := now
			if !ov.CreatedAt.IsZero() {
				createdAt = ov.CreatedAt.UTC().Truncate(time.Microsecond)
			}
			b := s.client.PricingOverride.Create().
				SetModelKey(ov.ModelKey).
				SetProvider(ov.Provider).
				SetServiceTier(ov.ServiceTier).
				SetContextTierThresholdTokens(ov.ContextTierThresholdTokens).
				SetEffectiveFrom(ov.EffectiveFrom.UTC().Truncate(time.Microsecond)).
				SetNillableEffectiveTo(truncateTimePtr(ov.EffectiveTo)).
				SetInputPer1m(ov.InputPer1M).
				SetOutputPer1m(ov.OutputPer1M).
				SetNillableCacheReadPer1m(ov.CacheReadPer1M).
				SetNillableCacheWrite5mPer1m(ov.CacheWrite5mPer1M).
				SetNillableCacheWrite1hPer1m(ov.CacheWrite1hPer1M).
				SetNillableSpeedMultiplier(ov.SpeedMultiplier).
				SetPriority(ov.Priority).
				SetPricingSource(ov.PricingSource).
				SetNotes(ov.Notes).
				SetCreatedBy(ov.CreatedBy).
				SetCreatedAt(createdAt).
				SetUpdatedAt(now)
			builders = append(builders, b)
		}
		if err := s.client.PricingOverride.CreateBulk(builders...).Exec(ctx); err != nil {
			return 0, mapError(err)
		}
	}

	const aliasBatchSize = 100
	for start := 0; start < len(aliases); start += aliasBatchSize {
		end := start + aliasBatchSize
		if end > len(aliases) {
			end = len(aliases)
		}
		builders := make([]*ent.PricingAliasCreate, 0, end-start)
		for _, al := range aliases[start:end] {
			createdAt := now
			if !al.CreatedAt.IsZero() {
				createdAt = al.CreatedAt.UTC().Truncate(time.Microsecond)
			}
			b := s.client.PricingAlias.Create().
				SetAlias(al.Alias).
				SetModelKey(al.ModelKey).
				SetNotes(al.Notes).
				SetCreatedBy(al.CreatedBy).
				SetCreatedAt(createdAt).
				SetUpdatedAt(now)
			builders = append(builders, b)
		}
		if err := s.client.PricingAlias.CreateBulk(builders...).Exec(ctx); err != nil {
			return 0, mapError(err)
		}
	}

	rev, err := s.BumpPricingConfigRevision(ctx)
	if err != nil {
		return 0, err
	}
	return rev, nil
}

func truncateTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC().Truncate(time.Microsecond)
	return &v
}
