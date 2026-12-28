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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// newBudgetDefinition seeds one broker budget limit definition.
func newBudgetDefinition(t *testing.T, ctx context.Context, st store.Store, name string) *store.LimitDefinition {
	t.Helper()
	def, err := st.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name:         name,
		ResourceType: store.LimitResourceTypeBrokerBudget,
		Unit:         store.LimitUnitCPUMillis,
		System:       true,
	})
	require.NoError(t, err)
	return def
}

func TestBudgetStore_AggregateActiveReservations(t *testing.T) {
	st := NewCompositeStore(enttest.NewClient(t))
	ctx := context.Background()
	cpu := newBudgetDefinition(t, ctx, st, store.LimitBrokerBudgetCPUMillis)
	other := newBudgetDefinition(t, ctx, st, store.LimitBrokerBudgetMemoryMiB)

	reserve := func(def *store.LimitDefinition, brokerID, resourceID string, amount int64) *store.UsageReservation {
		r, err := st.CreateUsageReservation(ctx, &store.UsageReservation{
			LimitDefinitionID: def.ID,
			SubjectID:         brokerID,
			ScopeType:         store.QuotaScopeBroker,
			ScopeID:           brokerID,
			ResourceID:        resourceID,
			Reserved:          amount,
		})
		require.NoError(t, err)
		return r
	}

	// Empty scope: zero count, zero sum (no NULL leaking out of SUM).
	agg, err := st.AggregateActiveReservations(ctx, cpu.ID, store.QuotaScopeBroker, "b1", "")
	require.NoError(t, err)
	assert.Equal(t, store.ReservationAggregate{}, agg)

	reserve(cpu, "b1", "desktop:d1", 1000)
	reserve(cpu, "b1", "desktop:d2", 1500)
	reserve(cpu, "b1", "agent:a1", 500)
	released := reserve(cpu, "b1", "agent:a2", 700)
	reserve(cpu, "b2", "desktop:d3", 4000)   // another broker
	reserve(other, "b1", "desktop:d1", 2048) // another limit
	require.NoError(t, st.ReleaseReservationByID(ctx, released.ID))

	agg, err = st.AggregateActiveReservations(ctx, cpu.ID, store.QuotaScopeBroker, "b1", "")
	require.NoError(t, err)
	assert.Equal(t, store.ReservationAggregate{Count: 3, Sum: 3000}, agg, "all active rows of the broker, released row excluded")

	agg, err = st.AggregateActiveReservations(ctx, cpu.ID, store.QuotaScopeBroker, "b1", "desktop:")
	require.NoError(t, err)
	assert.Equal(t, store.ReservationAggregate{Count: 2, Sum: 2500}, agg, "desktop class only")

	agg, err = st.AggregateActiveReservations(ctx, cpu.ID, store.QuotaScopeBroker, "b1", "agent:")
	require.NoError(t, err)
	assert.Equal(t, store.ReservationAggregate{Count: 1, Sum: 500}, agg, "agent class only")

	agg, err = st.AggregateActiveReservations(ctx, cpu.ID, store.QuotaScopeBroker, "b1", "vm:")
	require.NoError(t, err)
	assert.Equal(t, store.ReservationAggregate{}, agg, "unknown prefix matches nothing")

	agg, err = st.AggregateActiveReservations(ctx, cpu.ID, store.QuotaScopeSystem, "", "")
	require.NoError(t, err)
	assert.Equal(t, store.ReservationAggregate{}, agg, "broker-scoped rows are invisible to a system-scope reader")

	// Inside a transaction the aggregate sees the transaction's own writes.
	err = st.WithTx(ctx, func(tx store.Store) error {
		_, err := tx.CreateUsageReservation(ctx, &store.UsageReservation{
			LimitDefinitionID: cpu.ID, SubjectID: "b1", ScopeType: store.QuotaScopeBroker, ScopeID: "b1",
			ResourceID: "desktop:d9", Reserved: 250,
		})
		if err != nil {
			return err
		}
		agg, err := tx.AggregateActiveReservations(ctx, cpu.ID, store.QuotaScopeBroker, "b1", "")
		if err != nil {
			return err
		}
		assert.Equal(t, store.ReservationAggregate{Count: 4, Sum: 3250}, agg)
		return errors.New("roll back")
	})
	require.Error(t, err)
	agg, err = st.AggregateActiveReservations(ctx, cpu.ID, store.QuotaScopeBroker, "b1", "")
	require.NoError(t, err)
	assert.Equal(t, store.ReservationAggregate{Count: 3, Sum: 3000}, agg, "rolled-back write is not counted")

	_, err = st.AggregateActiveReservations(ctx, "not-a-uuid", store.QuotaScopeBroker, "b1", "")
	assert.Error(t, err)
}

func TestBudgetStore_LockBrokerBudget(t *testing.T) {
	st := NewCompositeStore(enttest.NewClient(t))
	ctx := context.Background()

	err := st.LockBrokerBudget(ctx, "b1")
	require.Error(t, err)
	assert.True(t, errors.Is(err, store.ErrInvalidInput), "outside WithTx: %v", err)

	err = st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockBrokerBudget(ctx, ""); !errors.Is(err, store.ErrInvalidInput) {
			return errors.New("empty broker ID must be ErrInvalidInput")
		}
		if err := tx.LockBrokerBudget(ctx, "b1"); err != nil {
			return err
		}
		// Re-entrant within the same transaction.
		return tx.LockBrokerBudget(ctx, "b1")
	})
	require.NoError(t, err)
}
