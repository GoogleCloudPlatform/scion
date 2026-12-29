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

package desktops

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Delete versus budget admission, on the real brokerbudget ledger, real store
// and real handlers. "Reservations" are CPU+memory row pairs: charges is the
// number ever taken, releases the number returned, held the difference. Zero
// charges means a delete won before admission took anything; one charge and
// one release is one fully compensated reservation.

type budgetCounts struct{ charges, releases, held int }

func (e *intentEnv) budget() budgetCounts {
	c, r, h := e.ledger.snapshot()
	return budgetCounts{c, r, h}
}

// seedPendingIntent records a create exactly as the handler does before
// admission, without advancing it: the state a delete can race against.
func seedPendingIntent(t *testing.T, env *intentEnv, principal, requestID, name string) *store.Desktop {
	t.Helper()
	env.seedUser(t, principal) // membership must predate the grant
	params := createParams{Name: name}
	paramsJSON, paramsHash := params.canonical()
	opID, desktopID, allocID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	in := &store.DesktopCreateIntent{
		ID: opID, ProjectID: env.proj.ID, CallerKind: store.DesktopPrincipalHuman, CallerID: principal, RequestID: requestID,
		ParamsHash: paramsHash, ParamsJSON: paramsJSON, DesktopID: desktopID, AllocationID: allocID, Incarnation: 1,
		BrokerID: env.broker.ID, TargetID: "linux:" + env.broker.ID, DesiredState: store.DesktopIntentDesiredRunning,
		CapacityIntent: `{"kind":"desktop"}`,
	}
	d := &store.Desktop{
		ID: desktopID, ProjectID: env.proj.ID, Name: name, Status: store.DesktopStatusProvisioning,
		BrokerID: env.broker.ID, TargetID: in.TargetID, AllocationID: allocID, Incarnation: 1, OperationID: opID,
		SessionGeneration: 1, ControlGeneration: 1, ControlPaused: true, DispatchState: store.DesktopDispatchNone, CreatedByID: principal,
	}
	owner := &store.DesktopParticipant{PrincipalID: principal, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOwner, GrantSource: "creator"}
	_, created, err := env.st.BeginDesktopCreate(context.Background(), in, d, owner)
	require.NoError(t, err)
	require.True(t, created)
	return d
}

func (e *intentEnv) deleteDesktopHTTP(t *testing.T, id string) int {
	t.Helper()
	resp := e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+id, "owner-1", store.DesktopPrincipalHuman, nil)
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// otherProcess is a second Hub process: same store, ledger and brokers, but
// its own lifecycle locks, so it never serializes with e.handler.
func otherProcess(env *intentEnv) *Handlers { return &Handlers{deps: env.deps} }

// (a) DELETE before the create reads the row.
func TestDeleteRace_A_DeleteBeforeRead(t *testing.T) {
	env := newIntentEnv(t, 4)
	d := seedPendingIntent(t, env, "owner-1", "req-a", "A")
	require.Equal(t, http.StatusOK, env.deleteDesktopHTTP(t, d.ID))

	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "A", RequestID: "req-a"})
	assert.Equal(t, http.StatusGone, resp.StatusCode)
	_ = resp.Body.Close()
	assert.Equal(t, budgetCounts{}, env.budget(), "zero reservations: nothing was ever charged")
	assert.Zero(t, env.effects(t).dispatches)
}

// (b) DELETE after the create's first read and before admission: the delete
// wins. Zero dispatch, zero reservations (not one compensated reservation),
// and the last capacity is reusable at once without a sweep or restart.
func TestDeleteRace_B_DeleteBetweenReadAndAdmission(t *testing.T) {
	env := newIntentEnv(t, 4)
	env.putBrokerSettings(t, env.broker.ID, twoDesktopBudget(), false)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Fill", RequestID: "req-fill"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	_ = resp.Body.Close()
	before := env.budget()
	require.Equal(t, budgetCounts{1, 0, 1}, before)
	dispatchesBefore := env.effects(t).dispatches

	// The barrier runs on the create goroutine BEFORE the admission lock is
	// taken, so the delete completes first without deadlocking on it.
	var once sync.Once
	var delCode int
	env.fa.onPlacement = func(desktopID string) {
		once.Do(func() { delCode = env.deleteDesktopHTTP(t, desktopID) })
	}
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "Raced", RequestID: "req-b"})
	assert.Equal(t, http.StatusGone, resp.StatusCode)
	_ = resp.Body.Close()
	env.fa.onPlacement = nil
	assert.Equal(t, http.StatusOK, delCode)

	assert.Equal(t, before, env.budget(), "zero new reservations: the delete won before admission")
	assert.Equal(t, dispatchesBefore, env.effects(t).dispatches, "zero dispatch")
	assert.EqualValues(t, 1, realCharges(t, env), "only the first desktop holds capacity (CPU and memory)")

	// Immediate reuse of the last slot, no sweep or restart.
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "Reuse", RequestID: "req-reuse"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	_ = resp.Body.Close()
	assert.EqualValues(t, 2, realCharges(t, env))
}

// (c1) A delete in ANOTHER process lands after admission and before the
// Attempted commit and finishes its teardown: one fully compensated
// reservation, released exactly once.
func TestDeleteRace_C1_OtherProcessDeletesAfterAdmission(t *testing.T) {
	env := newIntentEnv(t, 4)
	h2 := otherProcess(env)
	env.handler.SetAfterBudgetAdmitHook(func(_, desktopID string) {
		ctx := context.Background()
		deleting, err := env.st.MarkDesktopDeleting(ctx, desktopID, time.Now())
		require.NoError(t, err)
		_, terr := h2.teardown(ctx, deleting)
		require.Nil(t, terr)
	})
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "C1", RequestID: "req-c1"})
	assert.Equal(t, http.StatusGone, resp.StatusCode)
	_ = resp.Body.Close()
	env.handler.SetAfterBudgetAdmitHook(nil)
	assert.Equal(t, budgetCounts{1, 1, 0}, env.budget(), "one reservation, fully compensated, released once")
	assert.Zero(t, env.effects(t).dispatches)
	assert.Zero(t, env.effects(t).slots)
}

// (c2) Independent-writer compensation: another process marks the row
// deleting after admission and never finishes its teardown. The create proves
// durable pre-dispatch cancellation and hands the charge back itself; a later
// Delete releases nothing more.
func TestDeleteRace_C2_IndependentWriterCancelsWithoutTeardown(t *testing.T) {
	env := newIntentEnv(t, 4)
	var desktopID string
	env.handler.SetAfterBudgetAdmitHook(func(_, id string) {
		desktopID = id
		_, err := env.st.MarkDesktopDeleting(context.Background(), id, time.Now())
		require.NoError(t, err)
	})
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "C2", RequestID: "req-c2"})
	assert.Equal(t, http.StatusGone, resp.StatusCode)
	_ = resp.Body.Close()
	env.handler.SetAfterBudgetAdmitHook(nil)
	assert.Equal(t, budgetCounts{1, 1, 0}, env.budget(), "compensated from the proven durable cancellation")

	require.Equal(t, http.StatusOK, env.deleteDesktopHTTP(t, desktopID))
	require.Equal(t, http.StatusOK, env.deleteDesktopHTTP(t, desktopID))
	assert.Equal(t, budgetCounts{1, 1, 0}, env.budget(), "the later deletes release nothing more")
}

// (d) DELETE after the Attempted commit, once the broker holds the
// allocation: teardown owns the charge, the broker confirms the release, and
// the late completion changes nothing: released exactly once.
func TestDeleteRace_D_DeleteAfterAttempted(t *testing.T) {
	env := newIntentEnv(t, 4)
	var once sync.Once
	var code int
	env.fa.beforeSend = func(spec desktop.CreateSpec) {
		d, err := env.st.GetDesktop(context.Background(), spec.DesktopID)
		require.NoError(t, err)
		assert.Equal(t, store.DesktopDispatchAttempted, d.DispatchState, "the delete races an already attempted dispatch")
	}
	env.fa.loseReply = func() error {
		// The broker created the allocation; the delete lands before the
		// Hub commits the result.
		once.Do(func() {
			items, err := env.st.ListDesktopsByProject(context.Background(), env.proj.ID)
			require.NoError(t, err)
			require.Len(t, items, 1)
			code = env.deleteDesktopHTTP(t, items[0].ID)
		})
		return nil
	}
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "D", RequestID: "req-d"})
	assert.Equal(t, http.StatusGone, resp.StatusCode, "late completion never resurrects the desktop")
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, budgetCounts{1, 1, 0}, env.budget(), "teardown released the charge exactly once")
	assert.Zero(t, env.effects(t).slots)
}

// (e) A competing writer wins the Attempted commit: the loser's version
// conflict never releases the winner's charge.
func TestDeleteRace_E_CompetingWriterWinsAttempted(t *testing.T) {
	env := newIntentEnv(t, 4)
	env.handler.SetAfterBudgetAdmitHook(func(_, id string) {
		cur, err := env.st.GetDesktop(context.Background(), id)
		require.NoError(t, err)
		yes := true
		_, err = env.st.TransitionDesktop(context.Background(), id, *cur.GuardFor(store.DesktopStatusProvisioning), store.DesktopTransition{
			DispatchState: store.DesktopDispatchAttempted, Quarantine: &yes, QuarantineReason: "competing writer",
		})
		require.NoError(t, err)
	})
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "E", RequestID: "req-e"})
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "create_conflict", errCode(decodeBody(t, resp)))
	env.handler.SetAfterBudgetAdmitHook(nil)
	assert.Equal(t, budgetCounts{1, 0, 1}, env.budget(), "the winning dispatch's charge is preserved")
	assert.Zero(t, env.effects(t).dispatches, "the loser never dispatched")
}

// (f) A writer interrupted after its charge, before compensation, on a desktop
// whose delete already finished: a restart reconciles before admitting, and
// the late charge is cleared without a duplicate release.
func TestDeleteRace_F_InterruptedWriterClearedByRestartReconcile(t *testing.T) {
	env := newIntentEnv(t, 4)
	env.putBrokerSettings(t, env.broker.ID, twoDesktopBudget(), false)
	d := seedPendingIntent(t, env, "owner-1", "req-f", "F")
	require.Equal(t, http.StatusOK, env.deleteDesktopHTTP(t, d.ID))
	require.Equal(t, budgetCounts{}, env.budget())

	// The interrupted writer took its charge after the delete finished and
	// died before compensating.
	_, code, msg, _ := env.handler.admitDesktopBudget(context.Background(), env.adapter, env.broker, d.ID)
	require.Empty(t, code, msg)
	require.Equal(t, budgetCounts{1, 0, 1}, env.budget())

	// Restart: the new process reconciles at startup, before any admission.
	env.deps.setBudget(newLedger(t, env.testEnv), true)
	assert.Equal(t, budgetCounts{1, 1, 0}, env.budget(), "reconciliation cleared the late charge once")
	// Both default desktops fit again.
	for _, rid := range []string{"req-f1", "req-f2"} {
		resp := env.create(t, "owner-1", CreateDesktopRequest{Name: rid, RequestID: rid})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		_ = resp.Body.Close()
	}
}

// (g) Duplicate delete, delayed completion and retry of a deleted create leave
// a replacement charge untouched.
func TestDeleteRace_G_DuplicateDeleteAndDelayedRetryLeaveReplacementCharge(t *testing.T) {
	env := newIntentEnv(t, 4)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "A", RequestID: "req-ga"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	aID := stringID(t, decodeBody(t, resp))
	require.Equal(t, http.StatusOK, env.deleteDesktopHTTP(t, aID))
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "B", RequestID: "req-gb"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	bID := stringID(t, decodeBody(t, resp))
	require.Equal(t, budgetCounts{2, 1, 1}, env.budget())

	for i := 0; i < 2; i++ {
		require.Equal(t, http.StatusOK, env.deleteDesktopHTTP(t, aID), "duplicate delete")
	}
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "A", RequestID: "req-ga"})
	assert.Equal(t, http.StatusGone, resp.StatusCode, "delayed retry of the deleted create")
	_ = resp.Body.Close()
	assert.Equal(t, budgetCounts{2, 1, 1}, env.budget())
	assert.Equal(t, []string{bID}, chargedDesktopIDs(t, env.st, env.broker.ID), "the replacement's charge is untouched")
}

// (h) The in-process admission lock: a DELETE started while the create is
// between admission and the Attempted commit cannot complete until the create
// has committed; the delete then owns a dispatched row and releases once.
func TestDeleteRace_H_InProcessDeleteWaitsForAdmissionToCommit(t *testing.T) {
	env := newIntentEnv(t, 4)
	var delCode atomicInt
	deleteDone := make(chan struct{})
	var blocked bool
	env.handler.SetAfterBudgetAdmitHook(func(_, id string) {
		go func() {
			delCode.set(env.deleteDesktopHTTP(t, id))
			close(deleteDone)
		}()
		select {
		case <-deleteDone:
			blocked = false
		case <-time.After(300 * time.Millisecond):
			blocked = true
		}
	})
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "H", RequestID: "req-h"})
	env.handler.SetAfterBudgetAdmitHook(nil)
	<-deleteDone
	_ = resp.Body.Close()
	assert.True(t, blocked, "the delete waited for the admission lock instead of interleaving")
	assert.Equal(t, http.StatusOK, delCode.get())
	assert.Equal(t, budgetCounts{1, 1, 0}, env.budget(), "released exactly once")
}

type atomicInt struct {
	mu sync.Mutex
	v  int
}

func (a *atomicInt) set(v int) { a.mu.Lock(); a.v = v; a.mu.Unlock() }
func (a *atomicInt) get() int  { a.mu.Lock(); defer a.mu.Unlock(); return a.v }

type failTransitionStore struct {
	store.Store
	fail *atomicInt
}

func (f *failTransitionStore) TransitionDesktop(ctx context.Context, id string, g store.DesktopWriteGuard, tr store.DesktopTransition) (*store.Desktop, error) {
	if f.fail.get() == 1 {
		return nil, context.DeadlineExceeded
	}
	return f.Store.TransitionDesktop(ctx, id, g, tr)
}

// A store failure on the Attempted commit is not a cancellation: the charge
// stays, the answer is a retryable 500, and the same request resumes with the
// held charge (no second one).
func TestDeleteRace_StoreFailureOnAttemptedKeepsChargeAndRetryResumes(t *testing.T) {
	env := newIntentEnv(t, 4)
	fail := &atomicInt{}
	fail.set(1)
	orig := env.deps.Store()
	env.deps.setStore(&failTransitionStore{Store: orig, fail: fail})
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "S", RequestID: "req-s"})
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	_ = resp.Body.Close()
	assert.Equal(t, budgetCounts{1, 0, 1}, env.budget(), "an uncertain write keeps the charge")
	assert.Zero(t, env.effects(t).dispatches)

	fail.set(0)
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "S", RequestID: "req-s"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	assert.Equal(t, budgetCounts{1, 0, 1}, env.budget(), "the retry replays the held charge")
	assert.Equal(t, 1, env.effects(t).dispatches)
}
