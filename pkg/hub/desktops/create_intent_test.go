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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usagereservation"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// budgetProbe reads the effects of the REAL brokerbudget ledger from the
// store: every charge is a CPU+memory row pair, every release stamps the
// pair. It counts rows, never calls, and nothing here is simulated.
type budgetProbe struct{ client *ent.Client }

func (p budgetProbe) snapshot() (charges, releases, held int) {
	ctx := context.Background()
	rows, err := p.client.UsageReservation.Query().
		Where(usagereservation.ResourceIDHasPrefix("desktop:")).All(ctx)
	if err != nil {
		panic(err)
	}
	for _, r := range rows {
		charges++
		if r.ReleasedAt != nil {
			releases++
		}
	}
	// Two rows (CPU, memory) per charge.
	return charges / 2, releases / 2, (charges - releases) / 2
}

// bigBudget admits eight default desktops.
func bigBudget() *store.BrokerDesktopBudget {
	return &store.BrokerDesktopBudget{
		AllocatableCPUMillis: 8000, AllocatableMemoryMiB: 16384,
		AgentDefaultCPUMillis: 500, AgentDefaultMemoryMiB: 512, MaxDesktops: 20,
	}
}

// faultAdapter injects the two lost-reply faults at the Hub-to-broker boundary
// and counts dispatches.
type faultAdapter struct {
	BrokerAdapter
	creates     atomic.Int64
	beforeSend  func(spec desktop.CreateSpec)
	loseReply   func() error // called after the broker really created; non-nil error replaces the reply
	deleteErr   atomic.Pointer[error]
	absenceFor  atomic.Value // string allocation id the provider authoritatively confirms absent
	deleteCalls atomic.Int64
	onPlacement func(desktopID string) // runs before the placement intent is registered
}

func (f *faultAdapter) CreateDesktop(ctx context.Context, brokerID, targetID string, spec desktop.CreateSpec) (string, error) {
	f.creates.Add(1)
	if f.beforeSend != nil {
		f.beforeSend(spec)
	}
	id, err := f.BrokerAdapter.CreateDesktop(ctx, brokerID, targetID, spec)
	if err == nil && f.loseReply != nil {
		if lost := f.loseReply(); lost != nil {
			return "", lost
		}
	}
	return id, err
}

func (f *faultAdapter) DeleteDesktop(ctx context.Context, brokerID, allocationID string) (bool, error) {
	f.deleteCalls.Add(1)
	if e := f.deleteErr.Load(); e != nil {
		return false, *e
	}
	return f.BrokerAdapter.DeleteDesktop(ctx, brokerID, allocationID)
}

// The optional budget capabilities are forwarded so the fault wrapper stays
// as capable as the real adapter.
func (f *faultAdapter) DesktopAllocationAbsent(ctx context.Context, brokerID, desktopID string) (bool, error) {
	return f.BrokerAdapter.(AllocationReporter).DesktopAllocationAbsent(ctx, brokerID, desktopID)
}

func (f *faultAdapter) BeginDesktopPlacement(brokerID, desktopID string) (func(), bool) {
	if f.onPlacement != nil {
		f.onPlacement(desktopID)
	}
	return f.BrokerAdapter.(PlacementIntentController).BeginDesktopPlacement(brokerID, desktopID)
}

func (f *faultAdapter) InspectAllocation(ctx context.Context, brokerID, allocationID string) (desktop.AllocationPresence, error) {
	if a, _ := f.absenceFor.Load().(string); a != "" && a == allocationID {
		return desktop.AllocationAbsent, nil
	}
	return f.BrokerAdapter.InspectAllocation(ctx, brokerID, allocationID)
}

type intentEnv struct {
	*testEnv
	proj   *store.Project
	broker *store.RuntimeBroker
	mgr    *desktop.BrokerDesktopManager
	ledger budgetProbe
	fa     *faultAdapter
}

func newIntentEnv(t *testing.T, maxDesktops int) *intentEnv {
	t.Helper()
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "intent-"+uuid.NewString()[:8], map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, maxDesktops)
	fa := &faultAdapter{BrokerAdapter: env.adapter}
	env.deps.setAdapter(fa)
	// Real shared-budget admission (the merged broker budget ledger).
	env.putBrokerSettings(t, broker.ID, bigBudget(), false)
	env.deps.setBudget(newLedger(t, env), true)
	return &intentEnv{testEnv: env, proj: proj, broker: broker, mgr: mgr, ledger: budgetProbe{env.client}, fa: fa}
}

func (e *intentEnv) create(t *testing.T, principal string, body any) *http.Response {
	t.Helper()
	return e.doJSON(t, http.MethodPost, "/api/v1/projects/"+e.proj.ID+"/desktops", principal, store.DesktopPrincipalHuman, body)
}

func decodeBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	out["_raw"] = string(raw)
	return out
}

func errCode(m map[string]any) string {
	if e, ok := m["error"].(map[string]any); ok {
		c, _ := e["code"].(string)
		return c
	}
	return ""
}

// effects is the full set of externally visible side effects of creates.
type effects struct {
	desktops, intents, slots, dispatches, charges, releases, held int
}

func (e *intentEnv) effects(t *testing.T) effects {
	t.Helper()
	items, err := e.st.ListDesktopsByProject(context.Background(), e.proj.ID)
	require.NoError(t, err)
	intents := 0
	for _, d := range items {
		if _, err := e.st.GetDesktopCreateIntentByDesktop(context.Background(), d.ID); err == nil {
			intents++
		}
	}
	used, _, _ := e.mgr.CapacitySnapshot()
	c, r, h := e.ledger.snapshot()
	return effects{len(items), intents, used, int(e.fa.creates.Load()), c, r, h}
}

func stringID(t *testing.T, m map[string]any) string {
	t.Helper()
	id, _ := m["id"].(string)
	require.NotEmpty(t, id, "response: %v", m["_raw"])
	return id
}

func TestCreateIntent_MissingRequestIDRejectedBeforeAnySideEffect(t *testing.T) {
	env := newIntentEnv(t, 2)
	before := env.effects(t)

	resp := env.create(t, "owner-1", map[string]any{"name": "NoID"})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, ErrCodeRequestIDRequired, errCode(decodeBody(t, resp)))

	for _, bad := range []string{"has space", strings.Repeat("a", maxRequestIDLen+1), "a/b", "new\nline"} {
		resp = env.create(t, "owner-1", map[string]any{"name": "BadID", "request_id": bad})
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, bad)
		assert.Equal(t, ErrCodeInvalidRequestID, errCode(decodeBody(t, resp)))
	}
	assert.Equal(t, before, env.effects(t), "a refused create has 0 allocations, 0 charges, 0 dispatches")
	assert.Equal(t, effects{}, env.effects(t))
}

func TestCreateIntent_IntentRecordedBeforeChargeAndDispatch(t *testing.T) {
	env := newIntentEnv(t, 2)
	var atCharge, atDispatch *store.DesktopCreateIntent
	var dAtCharge, dAtDispatch *store.Desktop
	env.handler.SetAfterBudgetAdmitHook(func(brokerID, desktopID string) {
		in, err := env.st.GetDesktopCreateIntent(context.Background(), env.proj.ID, store.DesktopPrincipalHuman, "owner-1", "req-order")
		if err == nil {
			atCharge = in
			dAtCharge, _ = env.st.GetDesktop(context.Background(), in.DesktopID)
		}
	})
	env.fa.beforeSend = func(spec desktop.CreateSpec) {
		in, err := env.st.GetDesktopCreateIntent(context.Background(), env.proj.ID, store.DesktopPrincipalHuman, "owner-1", "req-order")
		if err == nil {
			atDispatch = in
			dAtDispatch, _ = env.st.GetDesktop(context.Background(), in.DesktopID)
		}
		assert.Equal(t, in.ID, spec.OperationID)
		assert.Equal(t, in.AllocationID, spec.AllocationID)
		assert.Equal(t, in.DesktopID, spec.DesktopID)
	}

	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Ordered", RequestID: "req-order"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	body := decodeBody(t, resp)

	for name, in := range map[string]*store.DesktopCreateIntent{"charge": atCharge, "dispatch": atDispatch} {
		require.NotNil(t, in, "intent must exist before %s", name)
		assert.Equal(t, stringID(t, body), in.DesktopID)
		assert.NotEmpty(t, in.ID, "operation id")
		assert.NotEmpty(t, in.AllocationID)
		assert.EqualValues(t, 1, in.Incarnation)
		assert.Equal(t, env.broker.ID, in.BrokerID)
		assert.Equal(t, store.DesktopIntentDesiredRunning, in.DesiredState)
		assert.JSONEq(t, `{"name":"Ordered","broker_id":""}`, in.ParamsJSON)
		assert.NotEmpty(t, in.ParamsHash)
		assert.Contains(t, in.CapacityIntent, in.DesktopID)
	}
	require.NotNil(t, dAtCharge)
	assert.Equal(t, store.DesktopStatusProvisioning, dAtCharge.Status)
	assert.Equal(t, store.DesktopDispatchNone, dAtCharge.DispatchState)
	require.NotNil(t, dAtDispatch)
	assert.Equal(t, store.DesktopDispatchAttempted, dAtDispatch.DispatchState, "write-ahead dispatch fact")
	assert.True(t, dAtDispatch.Quarantined)
	assert.Equal(t, atCharge.AllocationID, atDispatch.AllocationID)

	final, err := env.st.GetDesktop(context.Background(), atCharge.DesktopID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusRunning, final.Status)
	assert.Equal(t, store.DesktopDispatchConfirmed, final.DispatchState)
	assert.False(t, final.Quarantined)
	assert.Equal(t, effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, held: 1}, env.effects(t))
}

func TestCreateIntent_ConcurrentSubmissionsSameRequestID(t *testing.T) {
	env := newIntentEnv(t, 4)
	const n = 12
	var wg sync.WaitGroup
	ids := make([]string, n)
	codes := make([]int, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Race", RequestID: "req-race"})
			codes[i] = resp.StatusCode
			ids[i], _ = decodeBody(t, resp)["id"].(string)
		}(i)
	}
	close(start)
	wg.Wait()

	created := 0
	for i := range codes {
		require.Contains(t, []int{http.StatusCreated, http.StatusOK}, codes[i])
		if codes[i] == http.StatusCreated {
			created++
		}
		assert.Equal(t, ids[0], ids[i], "every submission returns the one desktop")
	}
	assert.Equal(t, 1, created, "only the winning intent is a fresh create")
	assert.Equal(t, effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, held: 1}, env.effects(t),
		"1 allocation, 1 charge, 1 dispatch")
}

// A crash after the intent commits but before charge or dispatch is recovered
// by the same request resuming the same operation.
func TestCreateIntent_CrashBeforeDispatchRecoversSameOperation(t *testing.T) {
	env := newIntentEnv(t, 2)
	ctx := context.Background()
	env.seedUser(t, "owner-1")

	params := createParams{Name: "Crashy"}
	pj, ph := params.canonical()
	in := &store.DesktopCreateIntent{
		ID: uuid.NewString(), ProjectID: env.proj.ID, CallerKind: store.DesktopPrincipalHuman, CallerID: "owner-1",
		RequestID: "req-crash", ParamsHash: ph, ParamsJSON: pj, DesktopID: uuid.NewString(), AllocationID: uuid.NewString(),
		Incarnation: 1, BrokerID: env.broker.ID, TargetID: env.broker.ID, DesiredState: store.DesktopIntentDesiredRunning,
	}
	d := &store.Desktop{
		ID: in.DesktopID, ProjectID: env.proj.ID, Name: "Crashy", Status: store.DesktopStatusProvisioning,
		BrokerID: env.broker.ID, TargetID: env.broker.ID, AllocationID: in.AllocationID, OperationID: in.ID,
		SessionGeneration: 1, ControlGeneration: 1, ControlPaused: true, CreatedByID: "owner-1",
	}
	owner := &store.DesktopParticipant{PrincipalID: "owner-1", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOwner, GrantSource: "creator"}
	_, created, err := env.st.BeginDesktopCreate(ctx, in, d, owner)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, effects{desktops: 1, intents: 1}, env.effects(t), "crash point: intent only")

	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Crashy", RequestID: "req-crash"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body := decodeBody(t, resp)
	assert.Equal(t, in.DesktopID, stringID(t, body), "same operation, same desktop")
	got, err := env.st.GetDesktop(ctx, in.DesktopID)
	require.NoError(t, err)
	assert.Equal(t, in.AllocationID, got.AllocationID)
	assert.Equal(t, in.ID, got.OperationID)
	assert.Equal(t, store.DesktopStatusRunning, got.Status)
	assert.Equal(t, effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, held: 1}, env.effects(t))
}

// newRestartedHub builds a fresh Handlers (a Hub process restart over the same
// durable store and brokers) and its own HTTP surface.
func newRestartedHub(t *testing.T, e *intentEnv) *httptest.Server {
	t.Helper()
	h := NewHandlers(e.deps)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/projects/", func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), callerCtxKey{}, Caller{
			PrincipalID: r.Header.Get("X-Test-Principal-ID"), PrincipalKind: store.DesktopPrincipalHuman,
		})
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/api/v1/projects/"), "/", 2)
		h.HandleProjectDesktops(w, r.WithContext(ctx), parts[0])
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestCreateIntent_LostHubResponseAfterCommitAcrossHubRestart(t *testing.T) {
	env := newIntentEnv(t, 2)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Durable", RequestID: "req-hub-lost"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	first := decodeBody(t, resp) // the browser never saw this response
	want := effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, held: 1}
	require.Equal(t, want, env.effects(t))

	srv := newRestartedHub(t, env)
	body, _ := json.Marshal(CreateDesktopRequest{Name: "Durable", RequestID: "req-hub-lost"})
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/projects/"+env.proj.ID+"/desktops", strings.NewReader(string(body)))
	require.NoError(t, err)
	req.Header.Set("X-Test-Principal-ID", "owner-1")
	replay, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, replay.StatusCode)
	second := decodeBody(t, replay)
	assert.Equal(t, stringID(t, first), stringID(t, second))
	assert.Equal(t, want, env.effects(t), "replay across restart: 0 new allocations, charges or dispatches")
}

func TestCreateIntent_LostBrokerReplyQuarantinesThenSameOperationRecovers(t *testing.T) {
	env := newIntentEnv(t, 2)
	var lose atomic.Bool
	lose.Store(true)
	env.fa.loseReply = func() error {
		if lose.Load() {
			return errors.New("connection reset by peer")
		}
		return nil
	}
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "LostReply", RequestID: "req-broker-lost"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.Equal(t, ErrCodeBrokerCreateUncertain, errCode(decodeBody(t, resp)))

	items, err := env.st.ListDesktopsByProject(context.Background(), env.proj.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	q := items[0]
	assert.True(t, q.Quarantined, "uncertain allocation is quarantined")
	assert.Equal(t, store.DesktopDispatchAttempted, q.DispatchState)
	assert.Equal(t, store.DesktopStatusProvisioning, q.Status)
	assert.Equal(t, effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, held: 1}, env.effects(t),
		"the broker holds one allocation and its charge is retained")

	lose.Store(false)
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "LostReply", RequestID: "req-broker-lost"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, q.ID, stringID(t, decodeBody(t, resp)))
	got, err := env.st.GetDesktop(context.Background(), q.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusRunning, got.Status)
	assert.False(t, got.Quarantined)
	assert.Equal(t, q.AllocationID, got.AllocationID)
	assert.Equal(t, effects{desktops: 1, intents: 1, slots: 1, dispatches: 2, charges: 1, held: 1}, env.effects(t),
		"retry reuses the broker allocation and the held charge (still 1 allocation, 1 charge)")
}

// After a broker restart the empty manager proves nothing: deleting the
// quarantined desktop retains the charge until the provider authoritatively
// confirms absence.
func TestCreateIntent_BrokerRestartEmptyManagerNeverProvesAbsence(t *testing.T) {
	env := newIntentEnv(t, 2)
	env.fa.loseReply = func() error { return errors.New("broker reply lost") }
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Restarted", RequestID: "req-restart"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	items, err := env.st.ListDesktopsByProject(context.Background(), env.proj.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	d := items[0]

	// Broker restart: its in-memory state is gone.
	require.NoError(t, env.mgr.Close())
	fresh := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: env.broker.ID, TargetID: "linux:" + env.broker.ID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"}, MaxDesktops: 2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	env.adapter.RegisterBroker(env.broker.ID, fresh)
	env.fa.loseReply = nil

	resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "broker_absence_unconfirmed", errCode(decodeBody(t, resp)))
	got, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusDeleting, got.Status)
	assert.False(t, got.CapacityReleased)
	assert.True(t, got.Quarantined, "unresolved physical resource stays quarantined")
	c, r, h := env.ledger.snapshot()
	assert.Equal(t, [3]int{1, 0, 1}, [3]int{c, r, h}, "charge retained, nothing released on an empty manager")

	// Authoritative provider reconciliation confirms absence: release once.
	env.fa.absenceFor.Store(d.AllocationID)
	for i := 0; i < 2; i++ {
		resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()
	}
	got, err = env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusDeleted, got.Status)
	assert.True(t, got.CapacityReleased)
	assert.False(t, got.Quarantined)
	c, r, h = env.ledger.snapshot()
	assert.Equal(t, [3]int{1, 1, 0}, [3]int{c, r, h}, "released exactly once after confirmed cleanup")
}

func TestCreateIntent_ChangedPayloadConflictsWithZeroSideEffects(t *testing.T) {
	env := newIntentEnv(t, 3)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Original", RequestID: "req-change"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	first := decodeBody(t, resp)
	want := effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, held: 1}

	for name, req := range map[string]CreateDesktopRequest{
		"name":   {Name: "Different", RequestID: "req-change"},
		"broker": {Name: "Original", BrokerID: env.broker.ID, RequestID: "req-change"},
	} {
		resp = env.create(t, "owner-1", req)
		require.Equal(t, http.StatusConflict, resp.StatusCode, name)
		assert.Equal(t, ErrCodeRequestIDConflict, errCode(decodeBody(t, resp)), name)
		assert.Equal(t, want, env.effects(t), name)
	}

	// A changed placement default does not re-place the original request: the
	// parameters are compared first, and the same intent keeps its broker.
	other, _ := env.seedBroker(t, env.proj.ID, "second-broker", []string{"desktops"}, []string{"desktops"}, 3)
	_ = other
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "Original", RequestID: "req-change"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	again := decodeBody(t, resp)
	assert.Equal(t, stringID(t, first), stringID(t, again))
	assert.Equal(t, env.broker.ID, again["broker_id"])
	assert.Equal(t, want, env.effects(t))
}

func TestCreateIntent_FreshRequestIDsMayShareAName(t *testing.T) {
	env := newIntentEnv(t, 3)
	a := decodeBody(t, env.create(t, "owner-1", CreateDesktopRequest{Name: "Same", RequestID: "req-a"}))
	b := decodeBody(t, env.create(t, "owner-1", CreateDesktopRequest{Name: "Same", RequestID: "req-b"}))
	assert.NotEqual(t, stringID(t, a), stringID(t, b))
	// The same request ID from another caller is a different key.
	c := decodeBody(t, env.create(t, "owner-2", CreateDesktopRequest{Name: "Same", RequestID: "req-a"}))
	assert.NotEqual(t, stringID(t, a), stringID(t, c))
	assert.Equal(t, effects{desktops: 3, intents: 3, slots: 3, dispatches: 3, charges: 3, held: 3}, env.effects(t))
}

func TestCreateIntent_RevokedCallerReplayDeniedAndRevealsNothing(t *testing.T) {
	env := newIntentEnv(t, 2)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Revoked", RequestID: "req-revoked"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	first := decodeBody(t, resp)
	want := effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, held: 1}

	env.deps.denyProjectAccess("owner-1")
	for _, req := range []CreateDesktopRequest{
		{Name: "Revoked", RequestID: "req-revoked"},
		{Name: "Changed", RequestID: "req-revoked"},
	} {
		resp = env.create(t, "owner-1", req)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
		body := decodeBody(t, resp)
		raw := body["_raw"].(string)
		assert.NotContains(t, raw, stringID(t, first), "denial must not reveal the prior desktop")
		assert.NotContains(t, raw, ErrCodeRequestIDConflict, "denial must not reveal whether the key exists")
	}
	assert.Equal(t, want, env.effects(t), "denied replay adds no effects")

	// An ineligible first attempt creates nothing either.
	env.deps.denyProjectAccess("outsider")
	resp = env.create(t, "outsider", CreateDesktopRequest{Name: "Nope", RequestID: "req-new"})
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()
	assert.Equal(t, want, env.effects(t), "unauthorized first attempt adds no effects")
}

func TestCreateIntent_ReplayAfterDeleteNeverResurrects(t *testing.T) {
	env := newIntentEnv(t, 2)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Gone", RequestID: "req-gone"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	first := decodeBody(t, resp)
	id := stringID(t, first)
	spec := func() desktop.CreateSpec {
		d, err := env.st.GetDesktop(context.Background(), id)
		require.NoError(t, err)
		return desktop.CreateSpec{OperationID: d.OperationID, AllocationID: d.AllocationID, Incarnation: d.Incarnation,
			ProjectID: d.ProjectID, DesktopID: d.ID, Name: d.Name, SessionGen: 1, ControlGen: 1}
	}()

	resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+id, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	afterDelete := env.effects(t)
	assert.Equal(t, effects{slots: 0, dispatches: 1, charges: 1, releases: 1}, afterDelete)

	for i := 0; i < 2; i++ {
		resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "Gone", RequestID: "req-gone"})
		require.Equal(t, http.StatusGone, resp.StatusCode)
		assert.Equal(t, ErrCodeDesktopDeleted, errCode(decodeBody(t, resp)))
	}
	assert.Equal(t, afterDelete, env.effects(t), "replay after delete: 0 new allocations, charges or dispatches")

	// A delayed duplicate delivery at the Hub-to-broker boundary is fenced.
	_, err := env.adapter.CreateDesktop(context.Background(), env.broker.ID, env.broker.ID, spec)
	assert.ErrorIs(t, err, desktop.ErrAllocationReleased)
	used, _, _ := env.mgr.CapacitySnapshot()
	assert.Equal(t, 0, used)

	it, err := env.st.GetDesktopCreateIntentByDesktop(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopIntentDesiredDeleted, it.DesiredState, "terminal dedup evidence is preserved")
}

// Delayed success on the same incarnation: cancellation commits first and the
// stale success cannot override it.
func TestCreateIntent_StaleSuccessAfterCancellationOnSameIncarnation(t *testing.T) {
	env := newIntentEnv(t, 2)
	inflight := make(chan struct{})
	release := make(chan struct{})
	env.fa.loseReply = func() error {
		close(inflight) // the broker really created; its success report is delayed
		<-release
		return nil
	}

	type result struct {
		code int
		body map[string]any
	}
	done := make(chan result, 1)
	go func() {
		resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Late", RequestID: "req-late"})
		done <- result{resp.StatusCode, decodeBody(t, resp)}
	}()
	<-inflight

	items, err := env.st.ListDesktopsByProject(context.Background(), env.proj.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	d := items[0]
	before := d.Incarnation

	resp := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	close(release) // deliver the stale success

	r := <-done
	assert.Equal(t, http.StatusGone, r.code, "stale success is refused: %v", r.body["_raw"])
	got, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusDeleted, got.Status, "cancellation preserved")
	assert.Equal(t, before, got.Incarnation, "incarnation is unchanged: only operation/revision/state fence it")
	assert.True(t, got.CapacityReleased)
	assert.Equal(t, effects{slots: 0, dispatches: 1, charges: 1, releases: 1}, env.effects(t),
		"capacity released once")
}

func TestCreateIntent_StaleSuccessWithUnconfirmedCleanupStaysQuarantined(t *testing.T) {
	env := newIntentEnv(t, 2)
	inflight := make(chan struct{})
	release := make(chan struct{})
	env.fa.loseReply = func() error {
		close(inflight)
		<-release
		return nil
	}
	unreachable := errors.New("broker unreachable")
	env.fa.deleteErr.Store(&unreachable)

	done := make(chan int, 1)
	go func() {
		resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Stuck", RequestID: "req-stuck"})
		_ = resp.Body.Close()
		done <- resp.StatusCode
	}()
	<-inflight
	items, err := env.st.ListDesktopsByProject(context.Background(), env.proj.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	d := items[0]

	resp := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "cancellation committed; teardown not confirmed")
	_ = resp.Body.Close()
	close(release)
	assert.Equal(t, http.StatusGone, <-done)

	got, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusDeleting, got.Status, "stale success never returns the desktop to running")
	assert.True(t, got.Quarantined, "unresolved physical resource is quarantined")
	assert.False(t, got.CapacityReleased)
	c, r, h := env.ledger.snapshot()
	assert.Equal(t, [3]int{1, 0, 1}, [3]int{c, r, h}, "charge retained while the resource is unresolved")

	env.fa.deleteErr.Store(nil)
	for i := 0; i < 2; i++ {
		resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()
	}
	c, r, h = env.ledger.snapshot()
	assert.Equal(t, [3]int{1, 1, 0}, [3]int{c, r, h}, "released once after confirmed cleanup")
	used, _, _ := env.mgr.CapacitySnapshot()
	assert.Equal(t, 0, used)
}

func TestCreateIntent_DefinitiveRefusalReleasesChargeOnceAndReplaysSameAnswer(t *testing.T) {
	env := newIntentEnv(t, 1)
	first := decodeBody(t, env.create(t, "owner-1", CreateDesktopRequest{Name: "Fills", RequestID: "req-fill"}))
	require.NotEmpty(t, first["id"])

	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Overflow", RequestID: "req-over"})
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, "desktop_capacity_exhausted", errCode(decodeBody(t, resp)))
	after := env.effects(t)
	assert.Equal(t, 1, after.releases, "the refused create's charge is released once")
	assert.Equal(t, 1, after.held, "only the first desktop still holds a charge")

	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "Overflow", RequestID: "req-over"})
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, "desktop_capacity_exhausted", errCode(decodeBody(t, resp)))
	assert.Equal(t, after, env.effects(t), "replayed refusal: 0 additional charges, releases or dispatches")
}

func TestCreateIntent_ChargeQuotaRefusalIsDefinitiveAndNeverDispatches(t *testing.T) {
	env := newIntentEnv(t, 5)
	// A shared budget of exactly two desktops, both taken: the third create is
	// refused by the real ledger.
	env.putBrokerSettings(t, env.broker.ID, twoDesktopBudget(), false)
	for _, rid := range []string{"req-fill-1", "req-fill-2"} {
		resp := env.create(t, "owner-1", CreateDesktopRequest{Name: rid, RequestID: rid})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		_ = resp.Body.Close()
	}
	before := env.effects(t)
	require.Equal(t, 2, before.charges)

	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Budget", RequestID: "req-budget"})
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, "desktop_budget_exhausted", errCode(decodeBody(t, resp)))
	// Free a slot: the same request keeps its recorded refusal and never charges.
	env.putBrokerSettings(t, env.broker.ID, bigBudget(), false)
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "Budget", RequestID: "req-budget"})
	require.Equal(t, http.StatusConflict, resp.StatusCode, "the same request keeps the same refusal")
	assert.Equal(t, "desktop_budget_exhausted", errCode(decodeBody(t, resp)))
	e := env.effects(t)
	assert.Equal(t, before.dispatches, e.dispatches, "a refused create never dispatches")
	assert.Equal(t, before.charges, e.charges, "a refused create never charges")
	assert.Equal(t, before.held, e.held)
	assert.Equal(t, before.slots, e.slots)
}

func TestCreateIntent_UnsupportedPlacementRefusedBeforeIntent(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "noprov-"+uuid.NewString()[:6], map[string]string{ProjectExperimentOptInLabel: "true"})
	env.seedAdvertisingBroker(t, proj.ID, "no-provider")
	led := budgetProbe{env.client}
	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman,
		CreateDesktopRequest{Name: "X", RequestID: "req-unsupported"})
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	_ = resp.Body.Close()
	items, err := env.st.ListDesktopsByProject(context.Background(), proj.ID)
	require.NoError(t, err)
	assert.Empty(t, items)
	c, r, h := led.snapshot()
	assert.Equal(t, [3]int{}, [3]int{c, r, h})
}

func TestCreateIntent_StaleSameIncarnationWritersAreFenced(t *testing.T) {
	env := newIntentEnv(t, 2)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Fenced", RequestID: "req-fence"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	id := stringID(t, decodeBody(t, resp))
	ctx := context.Background()
	running, err := env.st.GetDesktop(ctx, id)
	require.NoError(t, err)

	// A command/heartbeat computed for this run, then the same run is
	// cancelled. Every writer is refused: deletion wins.
	staleGuard := *running.GuardFor(liveDesktopStatuses...)
	_, err = env.st.MarkDesktopDeleting(ctx, id, time.Now().UTC())
	require.NoError(t, err)

	_, advanced, err := env.st.AdvanceDesktopSessionGenerationGuarded(ctx, id, staleGuard, 9)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.False(t, advanced)
	_, err = env.st.AdvanceDesktopControl(ctx, id, running.ControlGeneration, store.DesktopControlUpdate{
		Guard: &staleGuard, ControlPaused: true, Status: store.DesktopStatusPaused,
	})
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = env.st.TransitionDesktop(ctx, id, store.DesktopWriteGuard{
		AllocationID: running.AllocationID, Incarnation: running.Incarnation, OperationID: running.OperationID,
		PermittedStatuses: []string{store.DesktopStatusProvisioning, store.DesktopStatusRunning}, AllowQuarantined: true,
	}, store.DesktopTransition{Status: store.DesktopStatusRunning})
	assert.ErrorIs(t, err, store.ErrNotFound, "a lifecycle write can never undelete")

	got, err := env.st.GetDesktop(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusDeleting, got.Status)
	assert.EqualValues(t, running.SessionGeneration, got.SessionGeneration)
}

// AuthorizeProjectAccess admits the caller but the in-handler participant
// eligibility check (active user, effective project membership) refuses it:
// that check runs before the intent is read, so a replay discloses nothing.
func TestCreateIntent_IneligibleParticipantDeniedBeforeIntentRead(t *testing.T) {
	env := newIntentEnv(t, 2)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Eligible", RequestID: "req-elig"})
	require.Equal(t, http.StatusCreated, resp.StatusCode, "a permitted caller succeeds first")
	first := decodeBody(t, resp)
	want := effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, held: 1}
	require.Equal(t, want, env.effects(t))

	// Project access is still allowed (not in deniedPrincipals); only the
	// participant's eligibility changes.
	env.pstore.mu.Lock()
	suspended := *env.pstore.users["owner-1"]
	suspended.Status = store.UserStatusSuspended
	env.pstore.users["owner-1"] = &suspended
	env.pstore.mu.Unlock()

	for _, req := range []CreateDesktopRequest{
		{Name: "Eligible", RequestID: "req-elig"},
		{Name: "Changed", RequestID: "req-elig"},
	} {
		resp = env.create(t, "owner-1", req)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
		body := decodeBody(t, resp)
		assert.Equal(t, "participant_not_eligible", errCode(body))
		raw := body["_raw"].(string)
		assert.NotContains(t, raw, stringID(t, first))
		assert.NotContains(t, raw, ErrCodeRequestIDConflict)
	}
	assert.Equal(t, want, env.effects(t), "ineligible replay adds no effects")
}

// A DELETE that lands after the create loaded the row but before it charged
// must not leave the late charge behind: the create answers 410 and the real
// ledger ends with every charge released.
func TestCreateIntent_DeleteBetweenLoadAndChargeLeaksNoBudget(t *testing.T) {
	env := newIntentEnv(t, 4)
	var once sync.Once
	var delCode int
	env.fa.onPlacement = func(desktopID string) {
		once.Do(func() {
			resp := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+desktopID, "owner-1", store.DesktopPrincipalHuman, nil)
			delCode = resp.StatusCode
			_ = resp.Body.Close()
		})
	}
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Raced", RequestID: "req-del-race"})
	assert.Equal(t, http.StatusGone, resp.StatusCode)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, delCode)

	assert.Zero(t, realCharges(t, env), "no charge is left held on the deleted desktop")
	c, r, h := env.ledger.snapshot()
	assert.Equal(t, c, r, "every charge taken was released")
	assert.Zero(t, h)
	assert.Zero(t, env.effects(t).dispatches, "nothing was dispatched")
	assert.Zero(t, env.effects(t).slots)
}
