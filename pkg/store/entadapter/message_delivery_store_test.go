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
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type deliveryFixture struct {
	ms    *MessageStore
	ds    *BrokerDispatchStore
	agent string
}

func newDeliveryFixture(t *testing.T) *deliveryFixture {
	client := enttest.NewClient(t)
	return &deliveryFixture{ms: NewMessageStore(client), ds: NewBrokerDispatchStore(client), agent: uuid.NewString()}
}

func (f *deliveryFixture) msg(t *testing.T, state string) string {
	t.Helper()
	m := newTestMessage(uuid.NewString(), f.agent)
	m.DispatchState = state
	require.NoError(t, f.ms.CreateMessage(context.Background(), m))
	return m.ID
}

func (f *deliveryFixture) state(t *testing.T, id string) string {
	t.Helper()
	m, err := f.ms.GetMessage(context.Background(), id)
	require.NoError(t, err)
	return m.DispatchState
}

// TestBindMessageDelivery_Rules covers the §2.6 bind rules: all-or-nothing,
// same-id forward and replay, another id refused, recipient checked.
func TestBindMessageDelivery_Rules(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	t.Run("binds dispatched and pending rows (G1)", func(t *testing.T) {
		f := newDeliveryFixture(t)
		a, b := f.msg(t, store.MessageDispatchDispatched), f.msg(t, store.MessageDispatchPending)
		res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a, b}, now)
		require.NoError(t, err)
		assert.Equal(t, store.DeliveryBound, res.Result)
		assert.Equal(t, store.MessageDispatchDelivering, f.state(t, a))
		assert.Equal(t, store.MessageDispatchDelivering, f.state(t, b))

		res, err = f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a, b}, now)
		require.NoError(t, err)
		assert.Equal(t, store.DeliveryInFlight, res.Result, "same-id call while delivering: owned by the binder")

		res, err = f.ds.BindMessageDelivery(ctx, f.agent, "d2", []string{a}, now)
		require.NoError(t, err)
		assert.Equal(t, store.DeliveryConflict, res.Result, "another id")
	})
	t.Run("mixed set rolls back", func(t *testing.T) {
		f := newDeliveryFixture(t)
		a, b := f.msg(t, store.MessageDispatchDispatched), f.msg(t, store.MessageDispatchFailed)
		res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a, b}, now)
		require.NoError(t, err)
		assert.Equal(t, store.DeliveryConflict, res.Result)
		assert.Equal(t, store.MessageDispatchDispatched, f.state(t, a), "no row changed")
		assert.Equal(t, store.MessageDispatchFailed, f.state(t, b))
	})
	t.Run("unbindable states", func(t *testing.T) {
		for _, st := range []string{store.MessageDispatchFailed, store.MessageDispatchDeferred, store.MessageDispatchNoRecipient, store.MessageDispatchNotApplicable} {
			f := newDeliveryFixture(t)
			a := f.msg(t, st)
			res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a}, now)
			require.NoError(t, err)
			assert.Equal(t, store.DeliveryConflict, res.Result, st)
			assert.Equal(t, st, f.state(t, a))
		}
	})
	t.Run("other recipient or missing row", func(t *testing.T) {
		f := newDeliveryFixture(t)
		a := f.msg(t, store.MessageDispatchDispatched)
		_, err := f.ds.BindMessageDelivery(ctx, uuid.NewString(), "d1", []string{a}, now)
		assert.ErrorIs(t, err, store.ErrNotFound)
		_, err = f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a, uuid.NewString()}, now)
		assert.ErrorIs(t, err, store.ErrNotFound)
		assert.Equal(t, store.MessageDispatchDispatched, f.state(t, a))
	})
	t.Run("final rows replay under the same id only", func(t *testing.T) {
		f := newDeliveryFixture(t)
		a := f.msg(t, store.MessageDispatchDispatched)
		_, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a}, now)
		require.NoError(t, err)
		n, err := f.ds.FinishMessageDelivery(ctx, "d1", []string{a}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a}, now)
		require.NoError(t, err)
		assert.Equal(t, store.DeliveryReplay, res.Result)
		assert.JSONEq(t, `{"outcome":"delivered"}`, res.Outcome)
		res, err = f.ds.BindMessageDelivery(ctx, f.agent, "d9", []string{a}, now)
		require.NoError(t, err)
		assert.Equal(t, store.DeliveryConflict, res.Result)
	})
}

func TestUnbindAndFinishAreCompareAndSet(t *testing.T) {
	ctx := context.Background()
	f := newDeliveryFixture(t)
	a := f.msg(t, store.MessageDispatchDispatched)
	_, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a}, time.Now())
	require.NoError(t, err)

	require.NoError(t, f.ds.UnbindMessageDelivery(ctx, "other", []string{a}))
	assert.Equal(t, store.MessageDispatchDelivering, f.state(t, a), "unbind under another id is a no-op")
	require.NoError(t, f.ds.UnbindMessageDelivery(ctx, "d1", []string{a}))
	assert.Equal(t, store.MessageDispatchDispatched, f.state(t, a))

	// After an unbind the row binds again, under a new id (exec may also
	// leave it dispatched).
	res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d2", []string{a}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, store.DeliveryBound, res.Result)

	n, err := f.ds.FinishMessageDelivery(ctx, "d1", []string{a}, store.MessageDispatchDelivered, `{}`)
	require.NoError(t, err)
	assert.Zero(t, n, "a finish under a stale id changes nothing")
}

func TestSweepStaleDeliveries(t *testing.T) {
	ctx := context.Background()
	f := newDeliveryFixture(t)
	old, fresh := f.msg(t, store.MessageDispatchDispatched), f.msg(t, store.MessageDispatchDispatched)
	now := time.Now()
	_, err := f.ds.BindMessageDelivery(ctx, f.agent, "old", []string{old}, now.Add(-221*time.Second))
	require.NoError(t, err)
	_, err = f.ds.BindMessageDelivery(ctx, f.agent, "fresh", []string{fresh}, now)
	require.NoError(t, err)

	n, err := f.ds.SweepStaleDeliveries(ctx, now.Add(-220*time.Second), `{"outcome":"partial","stage":"unknown"}`)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, store.MessageDispatchPartial, f.state(t, old), "stale delivering becomes partial, never dispatched")
	assert.Equal(t, store.MessageDispatchDelivering, f.state(t, fresh))

	// A late answer after the sweep does not overwrite it.
	n, err = f.ds.FinishMessageDelivery(ctx, "old", []string{old}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, store.MessageDispatchPartial, f.state(t, old))
}

// TestFailureVersusFinish (review R4): a failure write and a /deliver
// finish race on a delivering row, and exactly one wins in either order.
// A delivered row is never failed; a row failed while delivering keeps a
// replayable outcome.
func TestFailureVersusFinish(t *testing.T) {
	ctx := context.Background()
	t.Run("finish first", func(t *testing.T) {
		f := newDeliveryFixture(t)
		a := f.msg(t, store.MessageDispatchPending)
		_, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a}, time.Now())
		require.NoError(t, err)
		n, err := f.ds.FinishMessageDelivery(ctx, "d1", []string{a}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		won, err := f.ds.FailUndeliveredMessage(ctx, a, "late report")
		require.NoError(t, err)
		assert.False(t, won, "a delivered row is never failed")
		require.NoError(t, f.ds.MarkMessageFailed(ctx, a, "ExecuteAgentDM finalization"))
		assert.Equal(t, store.MessageDispatchDelivered, f.state(t, a), "MarkMessageFailed keeps delivered too")
	})
	t.Run("failure first", func(t *testing.T) {
		f := newDeliveryFixture(t)
		a := f.msg(t, store.MessageDispatchDispatched)
		_, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a}, time.Now())
		require.NoError(t, err)
		won, err := f.ds.FailUndeliveredMessage(ctx, a, "broker failure")
		require.NoError(t, err)
		assert.True(t, won)
		assert.Equal(t, store.MessageDispatchFailed, f.state(t, a))
		n, err := f.ds.FinishMessageDelivery(ctx, "d1", []string{a}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
		require.NoError(t, err)
		assert.Zero(t, n, "the late finish loses")
		res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a}, time.Now())
		require.NoError(t, err)
		assert.Equal(t, store.DeliveryReplay, res.Result, "same id replays the stored outcome")
		assert.JSONEq(t, store.DeliveryOutcomeUnknownPartial, res.Outcome)
		won, err = f.ds.FailUndeliveredMessage(ctx, a, "again")
		require.NoError(t, err)
		assert.False(t, won, "a second report does not win again")
	})
	t.Run("MarkMessageFailed on delivering stores the outcome", func(t *testing.T) {
		f := newDeliveryFixture(t)
		a := f.msg(t, store.MessageDispatchPending)
		_, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a}, time.Now())
		require.NoError(t, err)
		require.NoError(t, f.ds.MarkMessageFailed(ctx, a, "ExecuteAgentDM finalization"))
		res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a}, time.Now())
		require.NoError(t, err)
		assert.Equal(t, store.DeliveryReplay, res.Result)
	})
	t.Run("states FailUndeliveredMessage leaves alone", func(t *testing.T) {
		for _, st := range []string{store.MessageDispatchDeferred, store.MessageDispatchNoRecipient, store.MessageDispatchNotApplicable, store.MessageDispatchFailed} {
			f := newDeliveryFixture(t)
			a := f.msg(t, st)
			won, err := f.ds.FailUndeliveredMessage(ctx, a, "x")
			require.NoError(t, err)
			assert.False(t, won, st)
			assert.Equal(t, st, f.state(t, a))
		}
	})
	t.Run("MarkMessageFailed leaves terminal non-delivery states alone", func(t *testing.T) {
		for _, tc := range []struct {
			state      string
			wantStatus string
		}{
			{store.MessageDispatchNotApplicable, store.DeliveryStatusNotApplicable},
			{store.MessageDispatchDeferred, store.DeliveryStatusDeferred},
			{store.MessageDispatchNoRecipient, store.DeliveryStatusFailed},
		} {
			f := newDeliveryFixture(t)
			a := f.msg(t, tc.state)
			require.NoError(t, f.ds.MarkMessageFailed(ctx, a, "late failure"))
			got, err := f.ms.GetMessage(ctx, a)
			require.NoError(t, err)
			assert.Equal(t, tc.state, got.DispatchState, tc.state)
			assert.Equal(t, tc.wantStatus, got.DeliveryStatus, tc.state)
			assert.Nil(t, got.DispatchFailureReason, tc.state)
		}
	})
}

// TestBindMessageDelivery_InterleavingMatrix (review P3-R1): a concurrent
// operation runs right before the losing call's bind transaction, after
// the caller decided to bind. The loser is classified from the rows'
// current state: a same-id owner is in flight (never "bound", which the
// broker would report as a failure), a finished same-id delivery replays,
// another id conflicts, and rows the owner released bind again. The owner
// can always finish or unbind afterwards.
func TestBindMessageDelivery_InterleavingMatrix(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		start  string
		race   func(t *testing.T, f *deliveryFixture, id string)
		want   store.DeliveryBindResult
		outcom string
	}{
		{"owner bound same id", store.MessageDispatchPending, func(t *testing.T, f *deliveryFixture, id string) {
			mustBind(t, f, "d1", id)
		}, store.DeliveryInFlight, ""},
		{"owner finished delivered", store.MessageDispatchDispatched, func(t *testing.T, f *deliveryFixture, id string) {
			mustBind(t, f, "d1", id)
			_, err := f.ds.FinishMessageDelivery(ctx, "d1", []string{id}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
			require.NoError(t, err)
		}, store.DeliveryReplay, `{"outcome":"delivered"}`},
		{"owner finished partial", store.MessageDispatchDispatched, func(t *testing.T, f *deliveryFixture, id string) {
			mustBind(t, f, "d1", id)
			_, err := f.ds.FinishMessageDelivery(ctx, "d1", []string{id}, store.MessageDispatchPartial, `{"outcome":"partial","stage":"submit"}`)
			require.NoError(t, err)
		}, store.DeliveryReplay, `{"outcome":"partial","stage":"submit"}`},
		{"other-id owner", store.MessageDispatchPending, func(t *testing.T, f *deliveryFixture, id string) {
			mustBind(t, f, "other", id)
		}, store.DeliveryConflict, ""},
		{"owner bound then unbound", store.MessageDispatchDispatched, func(t *testing.T, f *deliveryFixture, id string) {
			mustBind(t, f, "d1", id)
			require.NoError(t, f.ds.UnbindMessageDelivery(ctx, "d1", []string{id}))
		}, store.DeliveryBound, ""},
		{"failure won while owner delivering", store.MessageDispatchPending, func(t *testing.T, f *deliveryFixture, id string) {
			mustBind(t, f, "d1", id)
			won, err := f.ds.FailUndeliveredMessage(ctx, id, "x")
			require.NoError(t, err)
			require.True(t, won)
		}, store.DeliveryReplay, store.DeliveryOutcomeUnknownPartial},
		{"stale sweep", store.MessageDispatchDispatched, func(t *testing.T, f *deliveryFixture, id string) {
			_, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{id}, time.Now().Add(-time.Hour))
			require.NoError(t, err)
			_, err = f.ds.SweepStaleDeliveries(ctx, time.Now().Add(-time.Minute), store.DeliveryOutcomeUnknownPartial)
			require.NoError(t, err)
		}, store.DeliveryReplay, store.DeliveryOutcomeUnknownPartial},
		{"failure won on undelivered row", store.MessageDispatchDispatched, func(t *testing.T, f *deliveryFixture, id string) {
			won, err := f.ds.FailUndeliveredMessage(ctx, id, "x")
			require.NoError(t, err)
			require.True(t, won)
		}, store.DeliveryConflict, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			id := f.msg(t, tc.start)
			fired := false
			bindBeforeTxHook = func() {
				if fired {
					return
				}
				fired = true
				tc.race(t, f, id)
			}
			t.Cleanup(func() { bindBeforeTxHook = nil })
			res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{id}, time.Now())
			bindBeforeTxHook = nil
			require.NoError(t, err)
			assert.Equal(t, tc.want, res.Result)
			if tc.outcom != "" {
				assert.JSONEq(t, tc.outcom, res.Outcome)
			}
		})
	}
}

func mustBind(t *testing.T, f *deliveryFixture, deliveryID, id string) {
	t.Helper()
	hook := bindBeforeTxHook
	bindBeforeTxHook = nil
	defer func() { bindBeforeTxHook = hook }()
	res, err := f.ds.BindMessageDelivery(context.Background(), f.agent, deliveryID, []string{id}, time.Now())
	require.NoError(t, err)
	require.Equal(t, store.DeliveryBound, res.Result)
}

// TestBindMessageDelivery_TwoReadersBarrier (review P3-R1, FV1-N1): two
// same-id calls both pass the point of deciding to bind before either
// transaction runs. Exactly one binds; the other is in flight (not bound),
// so it reports no failure, and the owner can still unbind after a
// proven not-reached answer and bind again on its retry.
func TestBindMessageDelivery_TwoReadersBarrier(t *testing.T) {
	ctx := context.Background()
	f := newDeliveryFixture(t)
	id := f.msg(t, store.MessageDispatchPending)
	var arrived sync.WaitGroup
	arrived.Add(2)
	release := make(chan struct{})
	var once sync.Once
	bindBeforeTxHook = func() {
		arrived.Done()
		<-release
	}
	t.Cleanup(func() { bindBeforeTxHook = nil })
	results := make(chan store.DeliveryBindResult, 2)
	for range 2 {
		go func() {
			res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{id}, time.Now())
			assert.NoError(t, err)
			results <- res.Result
		}()
	}
	arrived.Wait()
	once.Do(func() { bindBeforeTxHook = nil; close(release) })
	got := []store.DeliveryBindResult{<-results, <-results}
	assert.ElementsMatch(t, []store.DeliveryBindResult{store.DeliveryBound, store.DeliveryInFlight}, got)
	assert.Equal(t, store.MessageDispatchDelivering, f.state(t, id))

	// The owner's proven not-reached answer: it unbinds, and its retry binds.
	require.NoError(t, f.ds.UnbindMessageDelivery(ctx, "d1", []string{id}))
	res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{id}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, store.DeliveryBound, res.Result)
	n, err := f.ds.FinishMessageDelivery(ctx, "d1", []string{id}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// TestBindMessageDelivery_ReplayAggregatesRows (review P4-R1): a same-id
// replay of a whole flush reports the rows' outcome conservatively, never
// one row's outcome for the others. A per-row failure that races the
// owner's batch finish (in either row order) replays partial/unknown;
// homogeneous delivered and homogeneous partial replay as stored; and while
// any row is still delivering, the call is in flight, not a conflict.
func TestBindMessageDelivery_ReplayAggregatesRows(t *testing.T) {
	ctx := context.Background()
	bindBoth := func(t *testing.T, f *deliveryFixture) (string, string) {
		a, b := f.msg(t, store.MessageDispatchDispatched), f.msg(t, store.MessageDispatchDispatched)
		res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{a, b}, time.Now())
		require.NoError(t, err)
		require.Equal(t, store.DeliveryBound, res.Result)
		return a, b
	}
	replay := func(t *testing.T, f *deliveryFixture, ids ...string) store.DeliveryBind {
		res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", ids, time.Now())
		require.NoError(t, err)
		return res
	}
	for _, failFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("per-row failure, fail first row=%t", failFirst), func(t *testing.T) {
			f := newDeliveryFixture(t)
			a, b := bindBoth(t, f)
			failed := b
			if failFirst {
				failed = a
			}
			won, err := f.ds.FailUndeliveredMessage(ctx, failed, "broker report")
			require.NoError(t, err)
			require.True(t, won)

			// While the owner still runs, a same-id call is in flight.
			res := replay(t, f, a, b)
			assert.Equal(t, store.DeliveryInFlight, res.Result, "owner still delivering the other row")

			n, err := f.ds.FinishMessageDelivery(ctx, "d1", []string{a, b}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
			require.NoError(t, err)
			require.Equal(t, 1, n)
			for _, order := range [][]string{{a, b}, {b, a}} {
				res = replay(t, f, order...)
				assert.Equal(t, store.DeliveryReplay, res.Result)
				assert.JSONEq(t, store.DeliveryOutcomeUnknownPartial, res.Outcome, "a failed row must not replay as delivered")
			}
		})
	}
	t.Run("homogeneous delivered", func(t *testing.T) {
		f := newDeliveryFixture(t)
		a, b := bindBoth(t, f)
		_, err := f.ds.FinishMessageDelivery(ctx, "d1", []string{a, b}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
		require.NoError(t, err)
		res := replay(t, f, b, a)
		assert.Equal(t, store.DeliveryReplay, res.Result)
		assert.JSONEq(t, `{"outcome":"delivered"}`, res.Outcome)
	})
	t.Run("homogeneous partial keeps its stage", func(t *testing.T) {
		f := newDeliveryFixture(t)
		a, b := bindBoth(t, f)
		_, err := f.ds.FinishMessageDelivery(ctx, "d1", []string{a, b}, store.MessageDispatchPartial, `{"outcome":"partial","stage":"submit"}`)
		require.NoError(t, err)
		res := replay(t, f, a, b)
		assert.Equal(t, store.DeliveryReplay, res.Result)
		assert.JSONEq(t, `{"outcome":"partial","stage":"submit"}`, res.Outcome)
	})
	t.Run("aggregateOutcome", func(t *testing.T) {
		d, p := `{"outcome":"delivered"}`, `{"outcome":"partial","stage":"paste"}`
		assert.Equal(t, d, aggregateOutcome([]*string{&d, &d}))
		assert.Equal(t, store.DeliveryOutcomeUnknownPartial, aggregateOutcome([]*string{&d, &p}))
		assert.Equal(t, store.DeliveryOutcomeUnknownPartial, aggregateOutcome([]*string{&d, nil}))
		assert.Equal(t, store.DeliveryOutcomeUnknownPartial, aggregateOutcome([]*string{nil, &d}))
		assert.Equal(t, store.DeliveryOutcomeUnknownPartial, aggregateOutcome(nil))
	})
}

func TestMarkMessageDelivered_CAS(t *testing.T) {
	ctx := context.Background()

	t.Run("transitions dispatched and pending to delivered with delivered_at and outcome", func(t *testing.T) {
		f := newDeliveryFixture(t)
		outcome := `{"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}`
		for _, start := range []string{store.MessageDispatchPending, store.MessageDispatchDispatched} {
			id := f.msg(t, start)
			won, err := f.ds.MarkMessageDelivered(ctx, id, outcome)
			require.NoError(t, err)
			assert.True(t, won, "from %s", start)
			assert.Equal(t, store.MessageDispatchDelivered, f.state(t, id))

			got, err := f.ms.GetMessage(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, got.DeliveredAt, "delivered_at must be set in the same UPDATE")
			require.NotNil(t, got.DeliveryOutcome)
			assert.Equal(t, "delivered", got.DeliveryOutcome.Outcome)
			require.NotNil(t, got.DeliveryOutcome.Verified)
			assert.True(t, *got.DeliveryOutcome.Verified)
			assert.Equal(t, store.DeliveryStatusDelivered, got.DeliveryStatus)

			// Second call is idempotent and reports won=false.
			won, err = f.ds.MarkMessageDelivered(ctx, id, outcome)
			require.NoError(t, err)
			assert.False(t, won, "repeat from %s", start)

			// Once delivered, FailUndeliveredMessage cannot overwrite it.
			failedWon, err := f.ds.FailUndeliveredMessage(ctx, id, "late failure")
			require.NoError(t, err)
			assert.False(t, failedWon)
			assert.Equal(t, store.MessageDispatchDelivered, f.state(t, id))
		}
	})

	t.Run("never overwrites terminal or conduit-bound states", func(t *testing.T) {
		f := newDeliveryFixture(t)
		nonDeliverable := []string{
			store.MessageDispatchFailed,
			store.MessageDispatchDelivered,
			store.MessageDispatchDeferred,
			store.MessageDispatchNoRecipient,
			store.MessageDispatchNotApplicable,
			store.MessageDispatchDelivering,
			store.MessageDispatchPartial,
			store.MessageDispatchAwaitingSession,
		}
		for _, start := range nonDeliverable {
			id := f.msg(t, start)
			won, err := f.ds.MarkMessageDelivered(ctx, id, "")
			require.NoError(t, err)
			assert.False(t, won, "must not overwrite %s", start)
			assert.Equal(t, start, f.state(t, id))
		}
	})

	t.Run("empty outcome clears stale not_ready delivery_outcome", func(t *testing.T) {
		f := newDeliveryFixture(t)
		id := f.msg(t, store.MessageDispatchDispatched)
		uid := uuid.MustParse(id)
		require.NoError(t, f.ds.client.Message.UpdateOneID(uid).SetDeliveryOutcome(`{"outcome":"not_ready","stage":"ready"}`).Exec(ctx))

		won, err := f.ds.MarkMessageDelivered(ctx, id, "")
		require.NoError(t, err)
		assert.True(t, won)
		assert.Equal(t, store.MessageDispatchDelivered, f.state(t, id))

		got, err := f.ms.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.NotNil(t, got.DeliveredAt)
		assert.Nil(t, got.DeliveryOutcome, "empty outcome must clear stale not_ready outcome")
	})

	t.Run("invalid UUID returns error", func(t *testing.T) {
		f := newDeliveryFixture(t)
		won, err := f.ds.MarkMessageDelivered(ctx, "not-a-uuid", "")
		assert.Error(t, err)
		assert.False(t, won)
	})
}

func TestMarkMessageUnconfirmed_CAS(t *testing.T) {
	ctx := context.Background()

	t.Run("transitions pending and dispatched to partial with outcome", func(t *testing.T) {
		f := newDeliveryFixture(t)
		outcome := `{"outcome":"unconfirmed","stage":"confirm","attempts":2}`
		for _, start := range []string{store.MessageDispatchPending, store.MessageDispatchDispatched} {
			id := f.msg(t, start)
			won, err := f.ds.MarkMessageUnconfirmed(ctx, id, outcome)
			require.NoError(t, err)
			assert.True(t, won, "from %s", start)
			assert.Equal(t, store.MessageDispatchPartial, f.state(t, id))

			got, err := f.ms.GetMessage(ctx, id)
			require.NoError(t, err)
			assert.Nil(t, got.DeliveredAt, "unconfirmed must not set delivered_at")
			require.NotNil(t, got.DeliveryOutcome)
			assert.Equal(t, "unconfirmed", got.DeliveryOutcome.Outcome)
			assert.Equal(t, 2, got.DeliveryOutcome.Attempts)
			assert.Equal(t, store.DeliveryStatusUnconfirmed, got.DeliveryStatus)

			// Repeat call loses CAS.
			won, err = f.ds.MarkMessageUnconfirmed(ctx, id, outcome)
			require.NoError(t, err)
			assert.False(t, won)
		}
	})

	t.Run("never overwrites terminal states", func(t *testing.T) {
		f := newDeliveryFixture(t)
		for _, start := range []string{store.MessageDispatchDelivered, store.MessageDispatchFailed, store.MessageDispatchPartial} {
			id := f.msg(t, start)
			won, err := f.ds.MarkMessageUnconfirmed(ctx, id, `{"outcome":"unconfirmed"}`)
			require.NoError(t, err)
			assert.False(t, won, "must not overwrite %s", start)
			assert.Equal(t, start, f.state(t, id))
		}
	})
}

func TestFinishMessageDelivery_DeliveredAtCAS(t *testing.T) {
	ctx := context.Background()

	t.Run("delivered sets delivered_at and verified/attempts outcome", func(t *testing.T) {
		f := newDeliveryFixture(t)
		id := f.msg(t, store.MessageDispatchDispatched)
		bind, err := f.ds.BindMessageDelivery(ctx, f.agent, "d-fin-1", []string{id}, time.Now())
		require.NoError(t, err)
		require.Equal(t, store.DeliveryBound, bind.Result)

		outcome := `{"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:model-start","attempts":2}`
		n, err := f.ds.FinishMessageDelivery(ctx, "d-fin-1", []string{id}, store.MessageDispatchDelivered, outcome)
		require.NoError(t, err)
		assert.Equal(t, 1, n)

		got, err := f.ms.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDelivered, got.DispatchState)
		require.NotNil(t, got.DeliveredAt, "FinishMessageDelivery(delivered) must set delivered_at")
		require.NotNil(t, got.DeliveryOutcome)
		assert.Equal(t, "delivered", got.DeliveryOutcome.Outcome)
		require.NotNil(t, got.DeliveryOutcome.Verified)
		assert.True(t, *got.DeliveryOutcome.Verified)
		assert.Equal(t, "hook:model-start", got.DeliveryOutcome.Verify)
		assert.Equal(t, 2, got.DeliveryOutcome.Attempts)

		// Repeat finish or wrong delivery_id loses CAS and leaves delivered_at intact.
		firstDeliveredAt := *got.DeliveredAt
		n, err = f.ds.FinishMessageDelivery(ctx, "d-fin-1", []string{id}, store.MessageDispatchPartial, `{"outcome":"partial"}`)
		require.NoError(t, err)
		assert.Equal(t, 0, n)
		got2, err := f.ms.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDelivered, got2.DispatchState)
		require.NotNil(t, got2.DeliveredAt)
		assert.Equal(t, firstDeliveredAt, *got2.DeliveredAt)
	})

	t.Run("partial does not set delivered_at", func(t *testing.T) {
		f := newDeliveryFixture(t)
		id := f.msg(t, store.MessageDispatchDispatched)
		bind, err := f.ds.BindMessageDelivery(ctx, f.agent, "d-fin-2", []string{id}, time.Now())
		require.NoError(t, err)
		require.Equal(t, store.DeliveryBound, bind.Result)

		outcome := `{"outcome":"unconfirmed","stage":"confirm","attempts":2}`
		n, err := f.ds.FinishMessageDelivery(ctx, "d-fin-2", []string{id}, store.MessageDispatchPartial, outcome)
		require.NoError(t, err)
		assert.Equal(t, 1, n)

		got, err := f.ms.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchPartial, got.DispatchState)
		assert.Nil(t, got.DeliveredAt, "partial must not set delivered_at")
		require.NotNil(t, got.DeliveryOutcome)
		assert.Equal(t, "unconfirmed", got.DeliveryOutcome.Outcome)
		assert.Equal(t, 2, got.DeliveryOutcome.Attempts)
		assert.Equal(t, store.DeliveryStatusUnconfirmed, got.DeliveryStatus)
	})
}

func TestNotApplicableIsTerminal(t *testing.T) {
	ctx := context.Background()
	f := newDeliveryFixture(t)
	id := f.msg(t, store.MessageDispatchNotApplicable)

	// MarkMessageFailed is a no-op.
	require.NoError(t, f.ds.MarkMessageFailed(ctx, id, "should not fail"))
	assert.Equal(t, store.MessageDispatchNotApplicable, f.state(t, id))

	// FailUndeliveredMessage is a no-op.
	won, err := f.ds.FailUndeliveredMessage(ctx, id, "should not fail")
	require.NoError(t, err)
	assert.False(t, won)
	assert.Equal(t, store.MessageDispatchNotApplicable, f.state(t, id))

	// BindMessageDelivery refuses it.
	res, err := f.ds.BindMessageDelivery(ctx, f.agent, "d1", []string{id}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, store.DeliveryConflict, res.Result)
	assert.Equal(t, store.MessageDispatchNotApplicable, f.state(t, id))

	// MarkMessageDelivered is a no-op.
	won, err = f.ds.MarkMessageDelivered(ctx, id, `{"outcome":"delivered"}`)
	require.NoError(t, err)
	assert.False(t, won)
	assert.Equal(t, store.MessageDispatchNotApplicable, f.state(t, id))

	// MarkMessageUnconfirmed is a no-op.
	won, err = f.ds.MarkMessageUnconfirmed(ctx, id, `{"outcome":"unconfirmed"}`)
	require.NoError(t, err)
	assert.False(t, won)
	assert.Equal(t, store.MessageDispatchNotApplicable, f.state(t, id))

	// ResetFailedMessageForRetry is a no-op.
	won, err = f.ds.ResetFailedMessageForRetry(ctx, id)
	require.NoError(t, err)
	assert.False(t, won)
	assert.Equal(t, store.MessageDispatchNotApplicable, f.state(t, id))

	// SweepStaleDeliveries never touches it.
	n, err := f.ds.SweepStaleDeliveries(ctx, time.Now().Add(time.Hour), store.DeliveryOutcomeUnknownPartial)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, store.MessageDispatchNotApplicable, f.state(t, id))
}
