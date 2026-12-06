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
	"fmt"
	"sync"
	"testing"
	"time"

	pricingpkg "github.com/GoogleCloudPlatform/scion/pkg/pricing"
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

func TestLockPricingConfig_RequiresWithTx(t *testing.T) {
	cs := newTestPricingConfigStore(t)
	ctx := context.Background()

	err := cs.LockPricingConfig(ctx)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	err = cs.WithTx(ctx, func(tx store.Store) error {
		return tx.LockPricingConfig(ctx)
	})
	require.NoError(t, err)
}

// TestLockPricingConfig_BlocksConcurrentHolder_Postgres deterministically
// proves on PostgreSQL that a second transaction blocks on pg_advisory_xact_lock
// while the first holds LockPricingConfig, and proceeds once the first commits.
func TestLockPricingConfig_BlocksConcurrentHolder_Postgres(t *testing.T) {
	skipUnlessPostgres(t)

	cs := newTestPricingConfigStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), lockOrderTimeout)
	defer cancel()
	db := cs.DB()
	require.NotNil(t, db)

	tx1, err := cs.client.Tx(ctx)
	require.NoError(t, err)
	tx1Done := false
	defer func() {
		if !tx1Done {
			_ = tx1.Rollback()
		}
	}()

	require.NoError(t, newTxCompositeStore(tx1).LockPricingConfig(ctx))

	t2Done := make(chan error, 1)
	go func() {
		t2Done <- cs.WithTx(ctx, func(tx store.Store) error {
			return tx.LockPricingConfig(ctx)
		})
	}()

	require.Eventually(t, func() bool {
		var waiting int
		if err := db.QueryRowContext(ctx,
			`SELECT count(*) FROM pg_stat_activity
			  WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			return false
		}
		return waiting > 0
	}, lockOrderTimeout/2, 20*time.Millisecond, "T2 never blocked on LockPricingConfig")

	require.NoError(t, tx1.Commit())
	tx1Done = true

	select {
	case err := <-t2Done:
		require.NoError(t, err)
	case <-time.After(lockOrderTimeout):
		t.Fatal("T2 timed out after T1 released LockPricingConfig")
	}
}

func validateStorePricingConfig(ctx context.Context, st store.PricingConfigStore) error {
	overrides, err := st.ListPricingOverrides(ctx)
	if err != nil {
		return err
	}
	aliases, err := st.ListPricingAliases(ctx)
	if err != nil {
		return err
	}
	rows := make([]pricingpkg.PriceRow, 0, len(overrides))
	for _, ov := range overrides {
		var effTo *string
		if ov.EffectiveTo != nil {
			s := ov.EffectiveTo.UTC().Format(time.RFC3339)
			effTo = &s
		}
		rows = append(rows, pricingpkg.PriceRow{
			ModelKey:                   ov.ModelKey,
			Provider:                   ov.Provider,
			ServiceTier:                ov.ServiceTier,
			ContextTierThresholdTokens: ov.ContextTierThresholdTokens,
			EffectiveFrom:              ov.EffectiveFrom.UTC().Format(time.RFC3339),
			EffectiveTo:                effTo,
			InputPer1M:                 ov.InputPer1M,
			OutputPer1M:                ov.OutputPer1M,
			CacheReadPer1M:             ov.CacheReadPer1M,
			CacheWrite5mPer1M:          ov.CacheWrite5mPer1M,
			CacheWrite1hPer1M:          ov.CacheWrite1hPer1M,
			SpeedMultiplier:            ov.SpeedMultiplier,
			PricingSource:              ov.PricingSource,
			Priority:                   ov.Priority,
		})
	}
	aliasMap := make(map[string]string, len(aliases))
	for _, al := range aliases {
		aliasMap[al.Alias] = al.ModelKey
	}
	return pricingpkg.ValidateConfig(rows, aliasMap)
}

// TestLockPricingConfig_SerializesOverlappingOverrides verifies with a start
// barrier and per-iteration timeout that two concurrent overlapping override
// creates serialize via LockPricingConfig so at most one commits and the
// persisted config always passes pricing.ValidateConfig (SQLite + Postgres).
func TestLockPricingConfig_SerializesOverlappingOverrides(t *testing.T) {
	cs := newTestPricingConfigStore(t)
	const iterations = 6

	for iter := 0; iter < iterations; iter++ {
		iterCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		modelKey := fmt.Sprintf("custom-concurrent-overlap-%d", iter)

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		effFroms := []time.Time{
			time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC),
		}

		for i := 0; i < 2; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[idx] = retryBusy(func() error {
					return cs.WithTx(iterCtx, func(tx store.Store) error {
						if err := tx.LockPricingConfig(iterCtx); err != nil {
							return err
						}
						existingOverrides, err := tx.ListPricingOverrides(iterCtx)
						if err != nil {
							return err
						}
						existingAliases, err := tx.ListPricingAliases(iterCtx)
						if err != nil {
							return err
						}
						cand := &store.PricingOverride{
							ModelKey:      modelKey,
							Provider:      "custom",
							ServiceTier:   pricingpkg.ServiceTierDefault,
							EffectiveFrom: effFroms[idx],
							InputPer1M:    "1",
							OutputPer1M:   "2",
							Priority:      100,
							PricingSource: pricingpkg.PricingSourceOverride,
						}
						allOverrides := append(existingOverrides, cand)
						rows := make([]pricingpkg.PriceRow, 0, len(allOverrides))
						for _, ov := range allOverrides {
							rows = append(rows, pricingpkg.PriceRow{
								ModelKey:      ov.ModelKey,
								Provider:      ov.Provider,
								ServiceTier:   ov.ServiceTier,
								EffectiveFrom: ov.EffectiveFrom.UTC().Format(time.RFC3339),
								InputPer1M:    ov.InputPer1M,
								OutputPer1M:   ov.OutputPer1M,
								Priority:      ov.Priority,
								PricingSource: ov.PricingSource,
							})
						}
						aliasMap := make(map[string]string, len(existingAliases))
						for _, al := range existingAliases {
							aliasMap[al.Alias] = al.ModelKey
						}
						if err := pricingpkg.ValidateConfig(rows, aliasMap); err != nil {
							return err
						}
						_, err = tx.CreatePricingOverride(iterCtx, cand)
						return err
					})
				})
			}()
		}

		close(start)
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-iterCtx.Done():
			cancel()
			t.Fatalf("iteration %d timed out (possible deadlock)", iter)
		}
		cancel()

		succeeded := 0
		for _, err := range errs {
			if err == nil {
				succeeded++
			}
		}
		assert.Equal(t, 1, succeeded, "iteration %d: expected exactly 1 overlapping create to succeed, errs=%v", iter, errs)
		require.NoError(t, validateStorePricingConfig(context.Background(), cs), "iteration %d: persisted config must remain valid", iter)
	}
}

// TestLockPricingConfig_SerializesOverrideDeleteVsAliasCreate verifies with a
// start barrier and per-iteration timeout that deleting a custom-model override
// racing with creating an alias targeting it never leaves a dangling alias
// (SQLite + Postgres).
func TestLockPricingConfig_SerializesOverrideDeleteVsAliasCreate(t *testing.T) {
	cs := newTestPricingConfigStore(t)
	const iterations = 6

	for iter := 0; iter < iterations; iter++ {
		iterCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		modelKey := fmt.Sprintf("custom-concurrent-dangling-%d", iter)
		aliasName := fmt.Sprintf("alias-concurrent-dangling-%d", iter)

		ov, err := cs.CreatePricingOverride(iterCtx, &store.PricingOverride{
			ModelKey:      modelKey,
			Provider:      "custom",
			ServiceTier:   pricingpkg.ServiceTierDefault,
			EffectiveFrom: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			InputPer1M:    "1",
			OutputPer1M:   "2",
			Priority:      100,
			PricingSource: pricingpkg.PricingSourceOverride,
		})
		require.NoError(t, err)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var delErr, aliasErr error
		wg.Add(2)

		// Goroutine A: delete override after locking + validating remaining config.
		go func() {
			defer wg.Done()
			<-start
			delErr = retryBusy(func() error {
				return cs.WithTx(iterCtx, func(tx store.Store) error {
					if err := tx.LockPricingConfig(iterCtx); err != nil {
						return err
					}
					existingOverrides, err := tx.ListPricingOverrides(iterCtx)
					if err != nil {
						return err
					}
					existingAliases, err := tx.ListPricingAliases(iterCtx)
					if err != nil {
						return err
					}
					rows := make([]pricingpkg.PriceRow, 0, len(existingOverrides))
					for _, o := range existingOverrides {
						if o.ID == ov.ID {
							continue
						}
						rows = append(rows, pricingpkg.PriceRow{
							ModelKey:      o.ModelKey,
							Provider:      o.Provider,
							ServiceTier:   o.ServiceTier,
							EffectiveFrom: o.EffectiveFrom.UTC().Format(time.RFC3339),
							InputPer1M:    o.InputPer1M,
							OutputPer1M:   o.OutputPer1M,
							Priority:      o.Priority,
							PricingSource: o.PricingSource,
						})
					}
					aliasMap := make(map[string]string, len(existingAliases))
					for _, al := range existingAliases {
						aliasMap[al.Alias] = al.ModelKey
					}
					if err := pricingpkg.ValidateConfig(rows, aliasMap); err != nil {
						return err
					}
					return tx.DeletePricingOverrideIfMatch(iterCtx, ov.ID, ov.UpdatedAt)
				})
			})
		}()

		// Goroutine B: create alias targeting modelKey after locking + validating.
		go func() {
			defer wg.Done()
			<-start
			aliasErr = retryBusy(func() error {
				return cs.WithTx(iterCtx, func(tx store.Store) error {
					if err := tx.LockPricingConfig(iterCtx); err != nil {
						return err
					}
					existingOverrides, err := tx.ListPricingOverrides(iterCtx)
					if err != nil {
						return err
					}
					existingAliases, err := tx.ListPricingAliases(iterCtx)
					if err != nil {
						return err
					}
					rows := make([]pricingpkg.PriceRow, 0, len(existingOverrides))
					for _, o := range existingOverrides {
						rows = append(rows, pricingpkg.PriceRow{
							ModelKey:      o.ModelKey,
							Provider:      o.Provider,
							ServiceTier:   o.ServiceTier,
							EffectiveFrom: o.EffectiveFrom.UTC().Format(time.RFC3339),
							InputPer1M:    o.InputPer1M,
							OutputPer1M:   o.OutputPer1M,
							Priority:      o.Priority,
							PricingSource: o.PricingSource,
						})
					}
					aliasMap := make(map[string]string, len(existingAliases)+1)
					for _, al := range existingAliases {
						aliasMap[al.Alias] = al.ModelKey
					}
					aliasMap[aliasName] = modelKey
					if err := pricingpkg.ValidateConfig(rows, aliasMap); err != nil {
						return err
					}
					_, err = tx.CreatePricingAlias(iterCtx, &store.PricingAlias{
						Alias:    aliasName,
						ModelKey: modelKey,
					})
					return err
				})
			})
		}()

		close(start)
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-iterCtx.Done():
			cancel()
			t.Fatalf("iteration %d timed out (possible deadlock)", iter)
		}
		cancel()

		assert.False(t, delErr == nil && aliasErr == nil,
			"iteration %d: both override delete and alias create succeeded (dangling alias)", iter)
		require.NoError(t, validateStorePricingConfig(context.Background(), cs),
			"iteration %d: persisted config must remain valid", iter)
	}
}

func TestPricingConfigStore_ReplacePricingConfig_AtomicAndRollback(t *testing.T) {
	cs := newTestPricingConfigStore(t)
	ctx := context.Background()

	// Outside WithTx must be rejected.
	_, err := cs.ReplacePricingConfig(ctx, nil, nil)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Seed an initial config.
	eff1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	_, err = cs.CreatePricingOverride(ctx, &store.PricingOverride{
		ModelKey:      "initial-model",
		Provider:      "anthropic",
		ServiceTier:   pricingpkg.ServiceTierDefault,
		EffectiveFrom: eff1,
		InputPer1M:    "1",
		OutputPer1M:   "2",
		Priority:      100,
		PricingSource: pricingpkg.PricingSourceOverride,
		CreatedBy:     "seed-admin",
	})
	require.NoError(t, err)
	_, err = cs.CreatePricingAlias(ctx, &store.PricingAlias{
		Alias:     "initial-alias",
		ModelKey:  "initial-model",
		CreatedBy: "seed-admin",
	})
	require.NoError(t, err)

	revBeforeFail, err := cs.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), revBeforeFail)

	// Mid-write failure (duplicate alias unique-constraint error after deleting
	// prior rows and inserting new overrides) must roll back completely, leaving
	// the prior config and revision intact.
	err = cs.WithTx(ctx, func(tx store.Store) error {
		require.NoError(t, tx.LockPricingConfig(ctx))
		_, replaceErr := tx.ReplacePricingConfig(ctx,
			[]*store.PricingOverride{
				{
					ModelKey:      "replacement-model",
					Provider:      "anthropic",
					ServiceTier:   pricingpkg.ServiceTierDefault,
					EffectiveFrom: eff1,
					InputPer1M:    "3",
					OutputPer1M:   "6",
					Priority:      100,
					PricingSource: pricingpkg.PricingSourceOverride,
					CreatedBy:     "import-admin",
				},
			},
			[]*store.PricingAlias{
				{Alias: "dup-alias", ModelKey: "replacement-model", CreatedBy: "import-admin"},
				{Alias: "dup-alias", ModelKey: "replacement-model", CreatedBy: "import-admin"},
			},
		)
		return replaceErr
	})
	require.Error(t, err)

	// Prior config must be untouched.
	revAfterFail, err := cs.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, revBeforeFail, revAfterFail)
	ovs, err := cs.ListPricingOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, ovs, 1)
	assert.Equal(t, "initial-model", ovs[0].ModelKey)
	als, err := cs.ListPricingAliases(ctx)
	require.NoError(t, err)
	require.Len(t, als, 1)
	assert.Equal(t, "initial-alias", als[0].Alias)

	// Successful multi-batch replacement (>50 overrides) replaces everything
	// and bumps revision exactly once.
	const batchCount = 55
	newOvs := make([]*store.PricingOverride, 0, batchCount)
	for i := 0; i < batchCount; i++ {
		newOvs = append(newOvs, &store.PricingOverride{
			ModelKey:      fmt.Sprintf("batch-model-%02d", i),
			Provider:      "anthropic",
			ServiceTier:   pricingpkg.ServiceTierDefault,
			EffectiveFrom: eff1,
			InputPer1M:    "2.5",
			OutputPer1M:   "10",
			Priority:      100,
			PricingSource: pricingpkg.PricingSourceOverride,
			CreatedBy:     "import-admin",
		})
	}
	newAls := []*store.PricingAlias{
		{Alias: "batch-alias-0", ModelKey: "batch-model-00", Notes: "batch note", CreatedBy: "import-admin"},
	}

	var newRev int64
	err = cs.WithTx(ctx, func(tx store.Store) error {
		require.NoError(t, tx.LockPricingConfig(ctx))
		var replaceErr error
		newRev, replaceErr = tx.ReplacePricingConfig(ctx, newOvs, newAls)
		return replaceErr
	})
	require.NoError(t, err)
	assert.Equal(t, revBeforeFail+1, newRev)

	ovs, err = cs.ListPricingOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, ovs, batchCount)
	assert.Equal(t, "batch-model-00", ovs[0].ModelKey)
	assert.Equal(t, "import-admin", ovs[0].CreatedBy)

	als, err = cs.ListPricingAliases(ctx)
	require.NoError(t, err)
	require.Len(t, als, 1)
	assert.Equal(t, "batch-alias-0", als[0].Alias)
	assert.Equal(t, "batch note", als[0].Notes)
	assert.Equal(t, "import-admin", als[0].CreatedBy)
}

func TestPricingConfigStore_ReplacePricingConfig_PreservesExplicitCreatedAt(t *testing.T) {
	ctx := context.Background()
	cs := newTestPricingConfigStore(t)

	preservedTS := time.Date(2026, 1, 15, 8, 30, 45, 123456000, time.UTC)
	eff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	before := time.Now().UTC().Truncate(time.Microsecond)
	err := cs.WithTx(ctx, func(tx store.Store) error {
		require.NoError(t, tx.LockPricingConfig(ctx))
		_, err := tx.ReplacePricingConfig(ctx,
			[]*store.PricingOverride{
				{
					ModelKey:      "model-preserved",
					Provider:      "anthropic",
					ServiceTier:   pricingpkg.ServiceTierDefault,
					EffectiveFrom: eff,
					InputPer1M:    "1",
					OutputPer1M:   "2",
					Priority:      100,
					PricingSource: pricingpkg.PricingSourceOverride,
					CreatedBy:     "orig-admin",
					CreatedAt:     preservedTS,
				},
				{
					ModelKey:      "model-fresh",
					Provider:      "anthropic",
					ServiceTier:   pricingpkg.ServiceTierDefault,
					EffectiveFrom: eff,
					InputPer1M:    "3",
					OutputPer1M:   "4",
					Priority:      100,
					PricingSource: pricingpkg.PricingSourceOverride,
					CreatedBy:     "new-admin",
				},
			},
			[]*store.PricingAlias{
				{
					Alias:     "alias-preserved",
					ModelKey:  "model-preserved",
					CreatedBy: "orig-admin",
					CreatedAt: preservedTS,
				},
				{
					Alias:     "alias-fresh",
					ModelKey:  "model-fresh",
					CreatedBy: "new-admin",
				},
			},
		)
		return err
	})
	require.NoError(t, err)

	ovs, err := cs.ListPricingOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, ovs, 2)
	ovByModel := map[string]*store.PricingOverride{}
	for _, ov := range ovs {
		ovByModel[ov.ModelKey] = ov
	}
	assert.Equal(t, "orig-admin", ovByModel["model-preserved"].CreatedBy)
	assert.True(t, ovByModel["model-preserved"].CreatedAt.Equal(preservedTS),
		"got %v, want %v", ovByModel["model-preserved"].CreatedAt, preservedTS)
	assert.Equal(t, "new-admin", ovByModel["model-fresh"].CreatedBy)
	assert.False(t, ovByModel["model-fresh"].CreatedAt.Before(before))

	als, err := cs.ListPricingAliases(ctx)
	require.NoError(t, err)
	require.Len(t, als, 2)
	alByName := map[string]*store.PricingAlias{}
	for _, al := range als {
		alByName[al.Alias] = al
	}
	assert.Equal(t, "orig-admin", alByName["alias-preserved"].CreatedBy)
	assert.True(t, alByName["alias-preserved"].CreatedAt.Equal(preservedTS),
		"got %v, want %v", alByName["alias-preserved"].CreatedAt, preservedTS)
	assert.Equal(t, "new-admin", alByName["alias-fresh"].CreatedBy)
	assert.False(t, alByName["alias-fresh"].CreatedAt.Before(before))
}
