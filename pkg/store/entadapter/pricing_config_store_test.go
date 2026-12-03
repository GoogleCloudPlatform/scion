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
	"errors"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestPricingConfigStore(t *testing.T) *CompositeStore {
	t.Helper()
	client := enttest.NewClient(t)
	return NewCompositeStore(client)
}

func ptrStr(s string) *string { return &s }

func TestPricingConfigStore_OverridesCRUDAndCAS(t *testing.T) {
	cs := newTestPricingConfigStore(t)
	ctx := context.Background()

	rev, err := cs.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), rev)

	effFrom := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	effTo := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	created, err := cs.CreatePricingOverride(ctx, &store.PricingOverride{
		ModelKey:                   "claude-sonnet-4-6",
		Provider:                   "anthropic",
		ServiceTier:                "default",
		ContextTierThresholdTokens: 0,
		EffectiveFrom:              effFrom,
		EffectiveTo:                &effTo,
		InputPer1M:                 "2.5",
		OutputPer1M:                "12.5",
		CacheReadPer1M:             ptrStr("0.25"),
		CacheWrite5mPer1M:          ptrStr("3.125"),
		CacheWrite1hPer1M:          ptrStr("5"),
		SpeedMultiplier:            ptrStr("1.5"),
		Priority:                   100,
		PricingSource:              "operator_override",
		Notes:                      "initial discount",
		CreatedBy:                  "admin-1",
	})
	require.NoError(t, err)
	assert.NotEmpty(t, created.ID)
	assert.Equal(t, "claude-sonnet-4-6", created.ModelKey)
	require.NotNil(t, created.EffectiveTo)
	assert.True(t, created.EffectiveTo.Equal(effTo))
	require.NotNil(t, created.CacheReadPer1M)
	assert.Equal(t, "0.25", *created.CacheReadPer1M)

	rev, err = cs.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), rev)

	got, err := cs.GetPricingOverride(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, created.UpdatedAt, got.UpdatedAt)

	list, err := cs.ListPricingOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, created.ID, list[0].ID)

	// Stale CAS update must fail with ErrRevisionConflict and not bump revision.
	staleTime := created.UpdatedAt.Add(-time.Second)
	_, err = cs.UpdatePricingOverrideIfMatch(ctx, &store.PricingOverride{
		ID:            created.ID,
		ModelKey:      created.ModelKey,
		Provider:      created.Provider,
		ServiceTier:   created.ServiceTier,
		EffectiveFrom: effFrom,
		InputPer1M:    "1",
		OutputPer1M:   "2",
		Priority:      100,
		PricingSource: "operator_override",
	}, staleTime)
	assert.ErrorIs(t, err, store.ErrRevisionConflict)

	rev, err = cs.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), rev)

	// Missing ID returns ErrNotFound.
	_, err = cs.UpdatePricingOverrideIfMatch(ctx, &store.PricingOverride{
		ID:            uuid.NewString(),
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		ServiceTier:   "default",
		EffectiveFrom: effFrom,
		InputPer1M:    "1",
		OutputPer1M:   "2",
		Priority:      100,
		PricingSource: "operator_override",
	}, created.UpdatedAt)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Matching CAS update clears optional fields and advances updated_at + revision.
	updated, err := cs.UpdatePricingOverrideIfMatch(ctx, &store.PricingOverride{
		ID:            created.ID,
		ModelKey:      created.ModelKey,
		Provider:      created.Provider,
		ServiceTier:   created.ServiceTier,
		EffectiveFrom: effFrom,
		EffectiveTo:   nil,
		InputPer1M:    "2.0",
		OutputPer1M:   "10.0",
		Priority:      110,
		PricingSource: "operator_override",
		Notes:         "updated discount",
	}, created.UpdatedAt)
	require.NoError(t, err)
	assert.True(t, updated.UpdatedAt.After(created.UpdatedAt))
	assert.Nil(t, updated.EffectiveTo)
	assert.Nil(t, updated.CacheReadPer1M)
	assert.Nil(t, updated.SpeedMultiplier)
	assert.Equal(t, 110, updated.Priority)

	rev, err = cs.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(2), rev)

	// Stale CAS delete fails with ErrRevisionConflict.
	err = cs.DeletePricingOverrideIfMatch(ctx, created.ID, created.UpdatedAt)
	assert.ErrorIs(t, err, store.ErrRevisionConflict)

	// Matching CAS delete succeeds and bumps revision.
	err = cs.DeletePricingOverrideIfMatch(ctx, created.ID, updated.UpdatedAt)
	require.NoError(t, err)

	rev, err = cs.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(3), rev)

	// Second delete returns ErrNotFound.
	err = cs.DeletePricingOverrideIfMatch(ctx, created.ID, updated.UpdatedAt)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestPricingConfigStore_AliasesCRUDAndCAS(t *testing.T) {
	cs := newTestPricingConfigStore(t)
	ctx := context.Background()

	created, err := cs.CreatePricingAlias(ctx, &store.PricingAlias{
		Alias:     "corp-sonnet",
		ModelKey:  "claude-sonnet-4-6",
		Notes:     "internal alias",
		CreatedBy: "admin-1",
	})
	require.NoError(t, err)
	assert.NotEmpty(t, created.ID)
	assert.Equal(t, "corp-sonnet", created.Alias)

	// Duplicate alias fails with ErrAlreadyExists.
	_, err = cs.CreatePricingAlias(ctx, &store.PricingAlias{
		Alias:    "corp-sonnet",
		ModelKey: "claude-sonnet-4-6",
	})
	assert.ErrorIs(t, err, store.ErrAlreadyExists)

	// Stale CAS update fails with ErrRevisionConflict.
	_, err = cs.UpdatePricingAliasIfMatch(ctx, &store.PricingAlias{
		ID:       created.ID,
		Alias:    "corp-sonnet",
		ModelKey: "gpt-5.4",
	}, created.UpdatedAt.Add(-time.Second))
	assert.ErrorIs(t, err, store.ErrRevisionConflict)

	// Matching CAS update succeeds.
	updated, err := cs.UpdatePricingAliasIfMatch(ctx, &store.PricingAlias{
		ID:       created.ID,
		Alias:    "corp-sonnet-v2",
		ModelKey: "claude-sonnet-4-6",
		Notes:    "renamed",
	}, created.UpdatedAt)
	require.NoError(t, err)
	assert.Equal(t, "corp-sonnet-v2", updated.Alias)
	assert.True(t, updated.UpdatedAt.After(created.UpdatedAt))

	// Stale CAS delete fails with ErrRevisionConflict.
	err = cs.DeletePricingAliasIfMatch(ctx, created.ID, created.UpdatedAt)
	assert.ErrorIs(t, err, store.ErrRevisionConflict)

	// Matching CAS delete succeeds and bumps revision.
	revBefore, err := cs.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	err = cs.DeletePricingAliasIfMatch(ctx, created.ID, updated.UpdatedAt)
	require.NoError(t, err)
	revAfter, err := cs.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, revBefore+1, revAfter)
}

func TestPricingConfigStore_WithTxRollback(t *testing.T) {
	cs := newTestPricingConfigStore(t)
	ctx := context.Background()

	sentinel := errors.New("abort tx")
	err := cs.WithTx(ctx, func(tx store.Store) error {
		_, err := tx.CreatePricingAlias(ctx, &store.PricingAlias{
			Alias:    "rolled-back-alias",
			ModelKey: "claude-sonnet-4-6",
		})
		if err != nil {
			return err
		}
		return sentinel
	})
	assert.ErrorIs(t, err, sentinel)

	list, err := cs.ListPricingAliases(ctx)
	require.NoError(t, err)
	assert.Empty(t, list)

	rev, err := cs.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), rev)
}
