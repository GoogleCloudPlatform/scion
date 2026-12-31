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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usagereservation"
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

// oneDesktopBudget admits one default desktop (1000m/2048MiB) while leaving
// spare broker slots so budget exhaustion and reuse are isolated from slot
// limits.
func oneDesktopBudget() *store.BrokerDesktopBudget {
	return &store.BrokerDesktopBudget{
		AllocatableCPUMillis: 1000, AllocatableMemoryMiB: 2048,
		AgentDefaultCPUMillis: 500, AgentDefaultMemoryMiB: 512, MaxDesktops: 10,
	}
}

type desktopReservationPair struct {
	cpuRowID  uuid.UUID
	memRowID  uuid.UUID
	cpuAmount int64
	memAmount int64
	cpuRelAt  *time.Time
	memRelAt  *time.Time
}

func queryDesktopReservationPairErr(ctx context.Context, env *intentEnv, desktopID string) (desktopReservationPair, error) {
	rows, err := env.client.UsageReservation.Query().
		Where(usagereservation.ResourceID("desktop:" + desktopID)).
		WithLimitDefinition().
		All(ctx)
	if err != nil {
		return desktopReservationPair{}, err
	}
	if len(rows) != 2 {
		return desktopReservationPair{}, fmt.Errorf("expected exact CPU+memory reservation pair for desktop %s, got %d rows", desktopID, len(rows))
	}

	var pair desktopReservationPair
	var sawCPU, sawMem bool
	for _, r := range rows {
		if r.Edges.LimitDefinition == nil {
			return desktopReservationPair{}, fmt.Errorf("reservation %s missing limit_definition edge", r.ID)
		}
		switch r.Edges.LimitDefinition.Name {
		case "broker_budget_cpu_millis":
			pair.cpuRowID = r.ID
			pair.cpuAmount = r.Reserved
			pair.cpuRelAt = r.ReleasedAt
			sawCPU = true
		case "broker_budget_memory_mib":
			pair.memRowID = r.ID
			pair.memAmount = r.Reserved
			pair.memRelAt = r.ReleasedAt
			sawMem = true
		default:
			return desktopReservationPair{}, fmt.Errorf("unexpected limit definition %q on reservation %s", r.Edges.LimitDefinition.Name, r.ID)
		}
	}
	if !sawCPU || !sawMem {
		return desktopReservationPair{}, fmt.Errorf("expected both CPU and memory reservation rows for desktop %s", desktopID)
	}
	return pair, nil
}

func queryDesktopReservationPair(t *testing.T, env *intentEnv, desktopID string) desktopReservationPair {
	t.Helper()
	pair, err := queryDesktopReservationPairErr(context.Background(), env, desktopID)
	require.NoError(t, err)
	return pair
}

func totalDesktopReservationRows(t *testing.T, env *intentEnv) int {
	t.Helper()
	n, err := env.client.UsageReservation.Query().
		Where(usagereservation.ResourceIDHasPrefix("desktop:")).
		Count(context.Background())
	require.NoError(t, err)
	return n
}

func (e *intentEnv) createWithContext(ctx context.Context, principal string, body CreateDesktopRequest) (*http.Response, error) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.srv.URL+"/api/v1/projects/"+e.proj.ID+"/desktops", &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Test-Principal-ID", principal)
	req.Header.Set("X-Test-Principal-Kind", store.DesktopPrincipalHuman)
	return http.DefaultClient.Do(req)
}

func (e *intentEnv) deleteDesktopWithBodyErr(ctx context.Context, id string) (int, map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, e.srv.URL+"/api/v1/desktops/"+id, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("X-Test-Principal-ID", "owner-1")
	req.Header.Set("X-Test-Principal-Kind", store.DesktopPrincipalHuman)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	out["_raw"] = string(raw)
	return resp.StatusCode, out, nil
}

func (e *intentEnv) deleteDesktopWithBody(t *testing.T, id string) (int, map[string]any) {
	t.Helper()
	status, body, err := e.deleteDesktopWithBodyErr(context.Background(), id)
	require.NoError(t, err)
	return status, body
}

func assertDeleteResponseFlags(t *testing.T, body map[string]any, wantCapacityReleased, wantAlreadyDeleted bool) {
	t.Helper()
	capVal, hasCap := body["capacity_released"]
	require.True(t, hasCap, "response missing capacity_released key: %v", body["_raw"])
	assert.Equal(t, wantCapacityReleased, capVal)
	alreadyVal, hasAlready := body["already_deleted"]
	require.True(t, hasAlready, "response missing already_deleted key: %v", body["_raw"])
	assert.Equal(t, wantAlreadyDeleted, alreadyVal)
}

// boundedSchedule provides a single bounded cancellation path per schedule
// observed by every barrier wait, worker goroutine, and HTTP request. Errors
// from worker goroutines and HTTP/adapter callbacks are recorded via fail()
// instead of calling testing.T.FailNow / require.* off the main test goroutine.
type boundedSchedule struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu  sync.Mutex
	err error
}

func newBoundedSchedule(timeout time.Duration) *boundedSchedule {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	return &boundedSchedule{ctx: ctx, cancel: cancel}
}

func (s *boundedSchedule) close() {
	s.cancel()
}

// fail records the first error and immediately cancels the shared context so
// every waiting peer unblocks promptly.
func (s *boundedSchedule) fail(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	s.cancel()
}

func (s *boundedSchedule) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// wait blocks until ch is closed or s.ctx is cancelled/timed out. It returns
// nil only on a genuine rendezvous (ch closed with no prior abort and s.ctx
// still active); any abort or timeout cancels peers and returns a non-nil error.
func (s *boundedSchedule) wait(label string, ch <-chan struct{}) error {
	select {
	case <-ch:
		if err := s.Err(); err != nil {
			return fmt.Errorf("%s aborted: %w", label, err)
		}
		if cerr := s.ctx.Err(); cerr != nil {
			err := fmt.Errorf("%s cancelled: %w", label, cerr)
			s.fail(err)
			return err
		}
		return nil
	case <-s.ctx.Done():
		if err := s.Err(); err != nil {
			return fmt.Errorf("%s aborted: %w", label, err)
		}
		err := fmt.Errorf("barrier %s timed out/cancelled: %w", label, s.ctx.Err())
		s.fail(err)
		return err
	}
}

// join waits boundedly for a worker goroutine to exit after normal completion
// or cancellation so callers never read shared results or clear hooks while
// the worker is still running.
func (s *boundedSchedule) join(label string, done <-chan struct{}, grace time.Duration) error {
	select {
	case <-done:
		return nil
	case <-time.After(grace):
		err := fmt.Errorf("worker %s did not exit within %s", label, grace)
		s.fail(err)
		return err
	}
}

// waitForDeleteLockContender observes contender registration during exclusion
// by waiting until the concurrent DELETE goroutine has registered its ref on
// the per-desktop delete lock under deleteMu while admitAndMarkAttempted still
// holds the lock, and confirms DELETE has not completed before release.
func waitForDeleteLockContender(sched *boundedSchedule, h *Handlers, desktopID string, deleteDone <-chan struct{}) (bool, error) {
	ticker := time.NewTicker(1 * time.Millisecond)
	defer ticker.Stop()

	for {
		h.deleteMu.Lock()
		dl := h.deleteLocks[desktopID]
		refs := 0
		if dl != nil {
			refs = dl.refs
		}
		h.deleteMu.Unlock()
		if refs >= 2 {
			select {
			case <-deleteDone:
				return false, fmt.Errorf("DELETE completed before admission lock released for desktop %s", desktopID)
			default:
				return true, nil
			}
		}
		select {
		case <-deleteDone:
			return false, fmt.Errorf("DELETE exited before contender registration under deleteMu for desktop %s", desktopID)
		case <-sched.ctx.Done():
			err := fmt.Errorf("timed out waiting for DELETE contender registration under deleteMu for desktop %s: %w", desktopID, sched.ctx.Err())
			sched.fail(err)
			return false, err
		case <-ticker.C:
		}
	}
}

// (h) The in-process admission lock: a DELETE started while the create is
// between admission and the Attempted commit registers as a contender under
// deleteMu and cannot proceed until the create commits Attempted and releases
// the lock. Once the lock is released, broker arrival order between Create and
// Delete determines the teardown outcome; both schedules are tested explicitly.
func TestDeleteRace_H_InProcessDeleteWaitsForAdmissionToCommit(t *testing.T) {
	const scheduleTimeout = 10 * time.Second

	t.Run("ScheduleA_CreateReachesBrokerBeforeDelete", func(t *testing.T) {
		env := newIntentEnv(t, 4)
		env.seedUser(t, "owner-1")

		sched := newBoundedSchedule(scheduleTimeout)
		defer sched.close()

		brokerCreateDone := make(chan struct{})
		deleteEnteredTeardown := make(chan struct{})
		var closeCreateOnce, closeTeardownOnce sync.Once
		// Order broker registration before DeleteDesktop teardown while also
		// ensuring MarkDesktopDeleting commits before advanceCreate's Running
		// transition so the stale-success 410 path is deterministic.
		env.fa.loseReply = func() error {
			closeCreateOnce.Do(func() { close(brokerCreateDone) })
			if err := sched.wait("deleteEnteredTeardown", deleteEnteredTeardown); err != nil {
				return err
			}
			return nil
		}
		env.fa.beforeDelete = func(_ string) {
			closeTeardownOnce.Do(func() { close(deleteEnteredTeardown) })
			_ = sched.wait("brokerCreateDone", brokerCreateDone)
		}

		var delStatus int
		var delBody map[string]any
		deleteDone := make(chan struct{})
		var workerSpawned atomic.Bool

		var hookMu sync.Mutex
		var blocked bool
		var desktopID string
		var admittedPair desktopReservationPair

		env.handler.SetAfterBudgetAdmitHook(func(_, id string) {
			pair, err := queryDesktopReservationPairErr(sched.ctx, env, id)
			if err != nil {
				sched.fail(fmt.Errorf("query admitted reservation pair: %w", err))
				return
			}
			if pair.cpuAmount != 1000 || pair.memAmount != 2048 || pair.cpuRelAt != nil || pair.memRelAt != nil {
				sched.fail(fmt.Errorf("unexpected admitted pair: cpu=%d(rel=%v) mem=%d(rel=%v)", pair.cpuAmount, pair.cpuRelAt, pair.memAmount, pair.memRelAt))
				return
			}

			workerSpawned.Store(true)
			go func() {
				defer func() {
					if r := recover(); r != nil {
						sched.fail(fmt.Errorf("delete worker panicked: %v", r))
					}
					close(deleteDone)
				}()
				st, body, derr := env.deleteDesktopWithBodyErr(sched.ctx, id)
				if derr != nil {
					sched.fail(fmt.Errorf("delete worker request failed: %w", derr))
					return
				}
				delStatus = st
				delBody = body
			}()

			ok, werr := waitForDeleteLockContender(sched, env.handler, id, deleteDone)
			hookMu.Lock()
			desktopID = id
			admittedPair = pair
			blocked = ok
			hookMu.Unlock()
			if werr != nil {
				sched.fail(werr)
			}
		})

		createResp, createErr := env.createWithContext(sched.ctx, "owner-1", CreateDesktopRequest{Name: "HA", RequestID: "req-ha"})
		if createErr != nil {
			sched.fail(fmt.Errorf("create request failed: %w", createErr))
		}
		if workerSpawned.Load() {
			if err := sched.wait("deleteDone", deleteDone); err != nil {
				_ = sched.join("deleteDone", deleteDone, 2*time.Second)
			}
		}
		if createErr != nil || sched.Err() != nil {
			// Ensure any unwinding server handler goroutine exits before clearing hooks.
			env.srv.Close()
		}
		env.handler.SetAfterBudgetAdmitHook(nil)
		env.fa.loseReply = nil
		env.fa.beforeDelete = nil

		require.NoError(t, sched.Err(), "bounded schedule A failed/timed out")
		require.NoError(t, createErr)
		require.True(t, workerSpawned.Load(), "DELETE worker should have been spawned at admission")

		createStatus := createResp.StatusCode
		createBody := decodeBody(t, createResp)

		hookMu.Lock()
		gotBlocked := blocked
		gotDesktopID := desktopID
		gotAdmittedPair := admittedPair
		hookMu.Unlock()

		assert.True(t, gotBlocked, "DELETE registered as contender during admission-lock exclusion without completing early")
		assert.Equal(t, http.StatusOK, delStatus)
		assertDeleteResponseFlags(t, delBody, true, false)
		assert.Equal(t, http.StatusGone, createStatus)
		assert.Equal(t, ErrCodeDesktopDeleted, errCode(createBody))

		d, err := env.st.GetDesktop(context.Background(), gotDesktopID)
		require.NoError(t, err)
		assert.Equal(t, store.DesktopStatusDeleted, d.Status)
		assert.True(t, d.CapacityReleased)

		assert.Equal(t, budgetCounts{1, 1, 0}, env.budget(), "released exactly once")
		finalPair := queryDesktopReservationPair(t, env, gotDesktopID)
		assert.Equal(t, gotAdmittedPair.cpuRowID, finalPair.cpuRowID)
		assert.Equal(t, gotAdmittedPair.memRowID, finalPair.memRowID)
		assert.NotNil(t, finalPair.cpuRelAt, "CPU reservation row stamped released")
		assert.NotNil(t, finalPair.memRelAt, "memory reservation row stamped released")
	})

	t.Run("ScheduleB_DeleteReachesBrokerBeforeCreate", func(t *testing.T) {
		// One-desktop budget with spare broker slots (maxDesktops=4) isolates
		// budget retention and reuse from broker slot limits.
		env := newIntentEnv(t, 4)
		env.seedUser(t, "owner-1")
		env.putBrokerSettings(t, env.broker.ID, oneDesktopBudget(), false)

		sched := newBoundedSchedule(scheduleTimeout)
		defer sched.close()

		var delStatus int
		var delBody map[string]any
		deleteDone := make(chan struct{})
		var workerSpawned atomic.Bool

		var hookMu sync.Mutex
		var blocked bool
		var desktopID string
		var admittedPair desktopReservationPair

		env.handler.SetAfterBudgetAdmitHook(func(_, id string) {
			pair, err := queryDesktopReservationPairErr(sched.ctx, env, id)
			if err != nil {
				sched.fail(fmt.Errorf("query admitted reservation pair: %w", err))
				return
			}
			if pair.cpuAmount != 1000 || pair.memAmount != 2048 || pair.cpuRelAt != nil || pair.memRelAt != nil {
				sched.fail(fmt.Errorf("unexpected admitted pair: cpu=%d(rel=%v) mem=%d(rel=%v)", pair.cpuAmount, pair.cpuRelAt, pair.memAmount, pair.memRelAt))
				return
			}

			workerSpawned.Store(true)
			go func() {
				defer func() {
					if r := recover(); r != nil {
						sched.fail(fmt.Errorf("delete worker panicked: %v", r))
					}
					close(deleteDone)
				}()
				st, body, derr := env.deleteDesktopWithBodyErr(sched.ctx, id)
				if derr != nil {
					sched.fail(fmt.Errorf("delete worker request failed: %w", derr))
					return
				}
				delStatus = st
				delBody = body
			}()

			ok, werr := waitForDeleteLockContender(sched, env.handler, id, deleteDone)
			hookMu.Lock()
			desktopID = id
			admittedPair = pair
			blocked = ok
			hookMu.Unlock()
			if werr != nil {
				sched.fail(werr)
			}
		})

		env.fa.beforeSend = func(_ desktop.CreateSpec) {
			// Hold CreateDesktop until DELETE finishes MarkDesktopDeleting and
			// teardown (tombstoneCancelled + AllocationUnknown -> 503).
			_ = sched.wait("deleteDone-beforeSend", deleteDone)
		}

		createResp, createErr := env.createWithContext(sched.ctx, "owner-1", CreateDesktopRequest{Name: "HB", RequestID: "req-hb"})
		if createErr != nil {
			sched.fail(fmt.Errorf("create request failed: %w", createErr))
		}
		if workerSpawned.Load() {
			if err := sched.wait("deleteDone", deleteDone); err != nil {
				_ = sched.join("deleteDone", deleteDone, 2*time.Second)
			}
		}
		if createErr != nil || sched.Err() != nil {
			// Ensure any unwinding server handler goroutine exits before clearing hooks.
			env.srv.Close()
		}
		// Clear first-request hooks before B2/B3 follow-up requests.
		env.handler.SetAfterBudgetAdmitHook(nil)
		env.fa.beforeSend = nil

		require.NoError(t, sched.Err(), "bounded schedule B failed/timed out")
		require.NoError(t, createErr)
		require.True(t, workerSpawned.Load(), "DELETE worker should have been spawned at admission")

		createStatus := createResp.StatusCode
		createBody := decodeBody(t, createResp)

		hookMu.Lock()
		gotBlocked := blocked
		gotDesktopID := desktopID
		gotAdmittedPair := admittedPair
		hookMu.Unlock()

		// Step B1: initial Delete (503) + refused Create (410) conservatively
		// retain the exact admission-captured reservation pair.
		assert.True(t, gotBlocked, "DELETE registered as contender during admission-lock exclusion without completing early")
		assert.Equal(t, http.StatusServiceUnavailable, delStatus)
		assert.Equal(t, "broker_absence_unconfirmed", errCode(delBody))
		assert.Equal(t, http.StatusGone, createStatus)
		assert.Equal(t, ErrCodeDesktopDeleted, errCode(createBody))

		d, err := env.st.GetDesktop(context.Background(), gotDesktopID)
		require.NoError(t, err)
		assert.Equal(t, store.DesktopStatusDeleting, d.Status)
		assert.Equal(t, store.DesktopDispatchAttempted, d.DispatchState)
		assert.False(t, d.CapacityReleased)
		assert.True(t, d.Quarantined)

		assert.Equal(t, budgetCounts{1, 0, 1}, env.budget(), "charge conservatively retained while broker presence is unknown")
		pairB1 := queryDesktopReservationPair(t, env, gotDesktopID)
		assert.Equal(t, gotAdmittedPair.cpuRowID, pairB1.cpuRowID)
		assert.Equal(t, gotAdmittedPair.memRowID, pairB1.memRowID)
		assert.Nil(t, pairB1.cpuRelAt, "CPU reservation retained after ErrAllocationReleased")
		assert.Nil(t, pairB1.memRelAt, "memory reservation retained after ErrAllocationReleased")

		dispatchesBeforeB2 := env.effects(t).dispatches
		rowsBeforeB2 := totalDesktopReservationRows(t, env)
		require.Equal(t, 2, rowsBeforeB2)

		// Step B2: retry DELETE while presence remains AllocationUnknown stays
		// 503 with the same pair unreleased; a distinct Create is denied with
		// 409 desktop_budget_exhausted, zero new dispatches, and zero new rows.
		retryStatus, retryBody := env.deleteDesktopWithBody(t, gotDesktopID)
		assert.Equal(t, http.StatusServiceUnavailable, retryStatus)
		assert.Equal(t, "broker_absence_unconfirmed", errCode(retryBody))

		dRetry, err := env.st.GetDesktop(context.Background(), gotDesktopID)
		require.NoError(t, err)
		assert.False(t, dRetry.CapacityReleased)

		pairB2 := queryDesktopReservationPair(t, env, gotDesktopID)
		assert.Equal(t, gotAdmittedPair.cpuRowID, pairB2.cpuRowID)
		assert.Equal(t, gotAdmittedPair.memRowID, pairB2.memRowID)
		assert.Nil(t, pairB2.cpuRelAt)
		assert.Nil(t, pairB2.memRelAt)

		deniedResp := env.create(t, "owner-1", CreateDesktopRequest{Name: "HB-Denied", RequestID: "req-hb-denied"})
		deniedStatus := deniedResp.StatusCode
		deniedBody := decodeBody(t, deniedResp)
		assert.Equal(t, http.StatusConflict, deniedStatus)
		assert.Equal(t, "desktop_budget_exhausted", errCode(deniedBody))
		assert.Equal(t, dispatchesBeforeB2, env.effects(t).dispatches, "denied create must not dispatch to broker")
		assert.Equal(t, rowsBeforeB2, totalDesktopReservationRows(t, env), "denied create must not insert reservation rows")
		assert.Equal(t, budgetCounts{1, 0, 1}, env.budget())

		// Step B3: controlled inspection-only exact-absence settlement via the
		// existing absenceFor fixture (no fabricated broker release). Supplying
		// AllocationAbsent here proves Hub handling of an authoritative absence
		// signal only; actual broker/provider recovery to authoritative absence
		// remains outside this fixture's scope.
		env.fa.absenceFor.Store(d.AllocationID)

		settleStatus, settleBody := env.deleteDesktopWithBody(t, gotDesktopID)
		assert.Equal(t, http.StatusOK, settleStatus)
		assertDeleteResponseFlags(t, settleBody, false, false)

		dSettled, err := env.st.GetDesktop(context.Background(), gotDesktopID)
		require.NoError(t, err)
		assert.Equal(t, store.DesktopStatusDeleted, dSettled.Status)
		assert.True(t, dSettled.CapacityReleased)
		assert.Equal(t, budgetCounts{1, 1, 0}, env.budget(), "released exactly once on supplied AllocationAbsent")

		pairB3 := queryDesktopReservationPair(t, env, gotDesktopID)
		assert.Equal(t, gotAdmittedPair.cpuRowID, pairB3.cpuRowID)
		assert.Equal(t, gotAdmittedPair.memRowID, pairB3.memRowID)
		require.NotNil(t, pairB3.cpuRelAt)
		require.NotNil(t, pairB3.memRelAt)
		cpuReleasedAt := *pairB3.cpuRelAt
		memReleasedAt := *pairB3.memRelAt

		// Idempotent replay DELETE after settlement.
		replayStatus, replayBody := env.deleteDesktopWithBody(t, gotDesktopID)
		assert.Equal(t, http.StatusOK, replayStatus)
		assertDeleteResponseFlags(t, replayBody, false, true)
		assert.Equal(t, budgetCounts{1, 1, 0}, env.budget())
		pairReplay := queryDesktopReservationPair(t, env, gotDesktopID)
		assert.Equal(t, gotAdmittedPair.cpuRowID, pairReplay.cpuRowID)
		assert.Equal(t, gotAdmittedPair.memRowID, pairReplay.memRowID)
		require.NotNil(t, pairReplay.cpuRelAt)
		require.NotNil(t, pairReplay.memRelAt)
		assert.True(t, pairReplay.cpuRelAt.Equal(cpuReleasedAt), "replay DELETE must not mutate CPU ReleasedAt")
		assert.True(t, pairReplay.memRelAt.Equal(memReleasedAt), "replay DELETE must not mutate memory ReleasedAt")

		// Fresh distinct Create succeeds immediately with a new reservation pair.
		reuseResp := env.create(t, "owner-1", CreateDesktopRequest{Name: "HB-Reuse", RequestID: "req-hb-reuse"})
		reuseStatus := reuseResp.StatusCode
		reuseBody := decodeBody(t, reuseResp)
		require.Equal(t, http.StatusCreated, reuseStatus, "body: %v", reuseBody["_raw"])
		reuseID := stringID(t, reuseBody)

		reusePair := queryDesktopReservationPair(t, env, reuseID)
		assert.NotEqual(t, gotAdmittedPair.cpuRowID, reusePair.cpuRowID)
		assert.NotEqual(t, gotAdmittedPair.memRowID, reusePair.memRowID)
		assert.Nil(t, reusePair.cpuRelAt)
		assert.Nil(t, reusePair.memRelAt)
		assert.Equal(t, budgetCounts{2, 1, 1}, env.budget())
	})
}

// Negative/fault controls for boundedSchedule: withholding either rendezvous
// side or failing early must fail promptly within the short sub-second control
// budget, distinguish abort/timeout from genuine rendezvous, and unwind any
// in-flight HTTP request without blocking server close or triggering -race.
func TestDeleteRace_BoundedBarrierFaultControls(t *testing.T) {
	t.Run("WithholdDeleteTeardownSignal", func(t *testing.T) {
		sched := newBoundedSchedule(80 * time.Millisecond)
		defer sched.close()

		brokerCreateDone := make(chan struct{})
		deleteEnteredTeardown := make(chan struct{}) // intentionally never closed

		start := time.Now()
		close(brokerCreateDone)
		err := sched.wait("deleteEnteredTeardown", deleteEnteredTeardown)
		elapsed := time.Since(start)

		require.Error(t, err)
		require.Error(t, sched.Err())
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, elapsed, time.Second, "withheld delete signal must fail promptly")
	})

	t.Run("WithholdBrokerCreateSignal", func(t *testing.T) {
		sched := newBoundedSchedule(80 * time.Millisecond)
		defer sched.close()

		brokerCreateDone := make(chan struct{}) // intentionally never closed
		deleteEnteredTeardown := make(chan struct{})

		start := time.Now()
		close(deleteEnteredTeardown)
		err := sched.wait("brokerCreateDone", brokerCreateDone)
		elapsed := time.Since(start)

		require.Error(t, err)
		require.Error(t, sched.Err())
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, elapsed, time.Second, "withheld create signal must fail promptly")
	})

	t.Run("EarlyCounterpartyFailureCancelsPeerImmediately", func(t *testing.T) {
		// Use a long 5s timeout to prove cancellation happens immediately on
		// counterparty failure rather than waiting for the deadline.
		sched := newBoundedSchedule(5 * time.Second)
		defer sched.close()

		deleteDone := make(chan struct{})
		waitErrCh := make(chan error, 1)
		sentinel := errors.New("counterparty failed before signaling")

		start := time.Now()
		go func() {
			waitErrCh <- sched.wait("deleteDone", deleteDone)
		}()
		go func() {
			defer close(deleteDone)
			sched.fail(sentinel)
		}()

		waitErr := <-waitErrCh
		elapsed := time.Since(start)

		require.Error(t, waitErr, "deferred close after failure must never be treated as a genuine rendezvous")
		assert.ErrorIs(t, waitErr, sentinel)
		assert.ErrorIs(t, sched.Err(), sentinel)
		assert.Less(t, elapsed, time.Second, "early counterparty failure must cancel waiting peer immediately")
	})

	t.Run("WithheldBeforeSendUnwindsLiveHTTPRequestCleanly", func(t *testing.T) {
		env := newIntentEnv(t, 4)
		env.seedUser(t, "owner-1")

		// Outer 10s cap protects setup/admission under -race; once beforeSend
		// is entered, a short 80ms timer cancels the schedule to simulate a
		// withheld counterparty barrier and prove prompt HTTP + server unwind.
		sched := newBoundedSchedule(10 * time.Second)
		defer sched.close()

		neverSignaled := make(chan struct{})
		var enteredAt atomic.Int64
		var timerMu sync.Mutex
		var faultTimer *time.Timer
		env.fa.beforeSend = func(_ desktop.CreateSpec) {
			enteredAt.Store(time.Now().UnixNano())
			timerMu.Lock()
			faultTimer = time.AfterFunc(80*time.Millisecond, func() {
				sched.fail(fmt.Errorf("barrier deleteDone-beforeSend withheld: %w", context.DeadlineExceeded))
			})
			timerMu.Unlock()
			_ = sched.wait("deleteDone-beforeSend", neverSignaled)
		}

		resp, reqErr := env.createWithContext(sched.ctx, "owner-1", CreateDesktopRequest{Name: "FaultCtrl", RequestID: "req-fault-ctrl"})
		if resp != nil {
			_ = resp.Body.Close()
		}
		// Close the test HTTP server before clearing hooks to prove zero
		// blocked server close and guarantee no handler goroutine still reads
		// faultAdapter.beforeSend.
		env.srv.Close()
		timerMu.Lock()
		if faultTimer != nil {
			faultTimer.Stop()
		}
		timerMu.Unlock()
		env.fa.beforeSend = nil

		entered := enteredAt.Load()
		require.NotZero(t, entered, "live HTTP create must reach beforeSend")
		unwindElapsed := time.Since(time.Unix(0, entered))
		require.Error(t, sched.Err(), "withheld beforeSend barrier must record a timeout error")
		assert.ErrorIs(t, sched.Err(), context.DeadlineExceeded)
		if reqErr != nil {
			assert.ErrorIs(t, reqErr, context.Canceled)
		}
		assert.Less(t, unwindElapsed, 2*time.Second, "in-flight HTTP request and server close must unwind promptly")
	})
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
