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

//go:build unix && !no_sqlite

package desktopse2e_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokerbudget"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// Combined #13031 (broker budget) + #13134 (unverified fixed console)
// convergence: an unverified fixed-console source must be refused before
// ANY budget admission, placement intent, dispatch or dial, even though the
// budget experiment is on and capacity is free.

// perBroker counts events keyed by broker ID.
type perBroker struct {
	mu sync.Mutex
	m  map[string]int
}

func (p *perBroker) inc(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]int{}
	}
	p.m[id]++
}

func (p *perBroker) get(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.m[id]
}

// ledgerSpy counts every budget-ledger transaction entry and reservation
// insert at the store boundary (Ledger.Admit/Release/reconcile all open a
// WithTx and take LockBrokerBudget before charging).
type ledgerSpy struct {
	locks, reserves perBroker
}

type spyStore struct {
	store.Store
	spy *ledgerSpy
}

// DB exposes the wrapped store's raw handle (hub startup migrations need it).
func (s *spyStore) DB() *sql.DB { return s.Store.(interface{ DB() *sql.DB }).DB() }

func (s *spyStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return s.Store.WithTx(ctx, func(tx store.Store) error {
		return fn(&spyStore{Store: tx, spy: s.spy})
	})
}

func (s *spyStore) LockBrokerBudget(ctx context.Context, brokerID string) error {
	s.spy.locks.inc(brokerID)
	return s.Store.LockBrokerBudget(ctx, brokerID)
}

func (s *spyStore) CreateUsageReservation(ctx context.Context, r *store.UsageReservation) (*store.UsageReservation, error) {
	if r != nil && r.ScopeType == store.QuotaScopeBroker {
		s.spy.reserves.inc(r.ScopeID)
	}
	return s.Store.CreateUsageReservation(ctx, r)
}

// spyAdapter counts dispatch and placement-intent calls per broker; every
// other method (notably the real PlacementReady) is the production adapter.
type spyAdapter struct {
	*desktops.LocalBrokerAdapter
	creates, intents perBroker
}

func (a *spyAdapter) CreateDesktop(ctx context.Context, brokerID, targetID, projectID, desktopID, name string, sessionGen, controlGen int64) (string, error) {
	a.creates.inc(brokerID)
	return a.LocalBrokerAdapter.CreateDesktop(ctx, brokerID, targetID, projectID, desktopID, name, sessionGen, controlGen)
}

func (a *spyAdapter) BeginDesktopPlacement(brokerID, desktopID string) (func(), bool) {
	a.intents.inc(brokerID)
	return a.LocalBrokerAdapter.BeginDesktopPlacement(brokerID, desktopID)
}

type convergenceEnv struct {
	t       *testing.T
	st      store.Store
	spy     *ledgerSpy
	adapter *spyAdapter
	project *store.Project
	dials   atomic.Int32
	probes  []string // endpoints the unverified console points at
	sockDir string
	httpSrv *httptest.Server
	cfg     hub.ServerConfig
}

func (e *convergenceEnv) newBroker(name string) *store.RuntimeBroker {
	e.t.Helper()
	ctx := context.Background()
	b := &store.RuntimeBroker{
		ID: uuid.NewString(), Name: name, Slug: name, Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{SupportedWorkloads: []string{"agents", "desktops"}, EnabledWorkloads: []string{"agents", "desktops"}},
	}
	require.NoError(e.t, e.st.CreateRuntimeBroker(ctx, b))
	require.NoError(e.t, e.st.AddProjectProvider(ctx, &store.ProjectProvider{ProjectID: e.project.ID, BrokerID: b.ID, BrokerName: b.Name, Status: store.BrokerStatusOnline}))
	return b
}

func newConvergenceEnv(t *testing.T) *convergenceEnv {
	t.Helper()
	client := enttest.NewClient(t)
	base := entadapter.NewCompositeStore(client)
	e := &convergenceEnv{t: t, spy: &ledgerSpy{}}
	e.st = &spyStore{Store: base, spy: e.spy}
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{"overrides": map[string]bool{
		experiments.Desktops: true, experiments.DesktopsBrokerBudget: true,
	}})
	require.NoError(t, err)
	_, err = e.st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)
	e.project = &store.Project{ID: uuid.NewString(), Name: "conv", Slug: "conv", Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"}}
	require.NoError(t, e.st.CreateProject(ctx, e.project))

	sockDir, err := os.MkdirTemp("", "cv")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	require.NoError(t, os.Chmod(sockDir, 0o700))
	e.sockDir = sockDir
	// Dial-counting listeners standing in for the external machine.
	us, err := net.Listen("unix", filepath.Join(sockDir, "probe.sock"))
	require.NoError(t, err)
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = us.Close(); _ = tcp.Close() })
	e.probes = []string{"unix://" + filepath.Join(sockDir, "probe.sock"), tcp.Addr().String()}
	for _, ln := range []net.Listener{us, tcp} {
		go func(ln net.Listener) {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				e.dials.Add(1)
				_ = c.Close()
			}
		}(ln)
	}
	e.adapter = &spyAdapter{LocalBrokerAdapter: desktops.NewLocalBrokerAdapter()}
	return e
}

// unverifiedManager is the production wiring of a fixed console: unverified.
func (e *convergenceEnv) unverifiedManager(brokerID, address string) *desktop.BrokerDesktopManager {
	e.t.Helper()
	fc, err := desktop.NewFixedConsole(desktop.FixedConsoleConfig{
		ConsoleID: "win-trial", ProjectID: e.project.ID, Address: address,
		Password: []byte("viewonly"), StateDir: filepath.Join(e.sockDir, "state-"+brokerID),
	})
	require.NoError(e.t, err)
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: brokerID, TargetID: "linux:" + brokerID,
		SupportedWorkloads: []string{"agents", "desktops"}, EnabledWorkloads: []string{"agents", "desktops"},
		MaxDesktops: 5, SourceFactory: fc.SourceFactory(), Binding: fc,
	})
	e.t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func (e *convergenceEnv) isolatedManager(brokerID string) *desktop.BrokerDesktopManager {
	e.t.Helper()
	return desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: brokerID, TargetID: "linux:" + brokerID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"}, MaxDesktops: 10,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
}

// start boots a real hub over the spy store and adapter (replacing any
// previous server, as a restart does).
func (e *convergenceEnv) start() {
	e.t.Helper()
	if e.httpSrv != nil {
		e.httpSrv.Close()
	}
	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = e.adapter
	srv, err := hub.New(cfg, e.st)
	require.NoError(e.t, err)
	ops := hub.NewOperationalSettings(e.st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(context.Background())
	require.NoError(e.t, err)
	srv.SetOperationalSettings(ops)
	e.t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	e.httpSrv = httptest.NewServer(srv.Handler())
	e.t.Cleanup(e.httpSrv.Close)
	e.cfg = cfg
}

func (e *convergenceEnv) do(method, path string, body any) (int, []byte) {
	e.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(e.t, json.NewEncoder(&buf).Encode(body))
	}
	req, err := http.NewRequest(method, e.httpSrv.URL+path, &buf)
	require.NoError(e.t, err)
	req.Header.Set("Authorization", "Bearer "+e.cfg.DevAuthToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(e.t, err)
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (e *convergenceEnv) setBudget(brokerID string) {
	e.t.Helper()
	code, out := e.do(http.MethodPatch, "/api/v1/runtime-brokers/"+brokerID+"/settings", map[string]any{
		"settings": map[string]any{"desktopBudget": map[string]any{
			"allocatableCpuMillis": 8000, "allocatableMemoryMib": 16384,
			"agentDefaultCpuMillis": 500, "agentDefaultMemoryMib": 512, "maxDesktops": 10,
		}}, "expectedRevision": 0,
	})
	require.Equal(e.t, http.StatusOK, code, string(out))
}

func (e *convergenceEnv) create(req desktops.CreateDesktopRequest) (int, []byte) {
	return e.do(http.MethodPost, "/api/v1/projects/"+e.project.ID+"/desktops", req)
}

func codeOf(t *testing.T, b []byte) string {
	t.Helper()
	var r struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(b, &r))
	return r.Error.Code
}

func TestComponent_RealHubServer_UnverifiedFixedConsoleExplicitCreateZeroReserveWithBudgetOn(t *testing.T) {
	e := newConvergenceEnv(t)
	unv := e.newBroker("fixed-console")
	ok := e.newBroker("isolated")
	e.adapter.RegisterBroker(unv.ID, e.unverifiedManager(unv.ID, e.probes[0]))
	e.adapter.RegisterBroker(ok.ID, e.isolatedManager(ok.ID))
	e.start()
	e.setBudget(unv.ID)
	e.setBudget(ok.ID)
	// Settle any startup/settings-time ledger activity, then measure.
	baseLocks, baseRes := e.spy.locks.get(unv.ID), e.spy.reserves.get(unv.ID)

	// Positive control: the spies observe a real admission on a verified broker.
	code, body := e.create(desktops.CreateDesktopRequest{Name: "control", BrokerID: ok.ID})
	require.Equal(t, http.StatusCreated, code, string(body))
	require.Positive(t, e.spy.locks.get(ok.ID), "spy must see the budget lock on a verified broker")
	require.Positive(t, e.spy.reserves.get(ok.ID), "spy must see the reservation on a verified broker")
	require.Equal(t, 1, e.adapter.intents.get(ok.ID))
	require.Equal(t, 1, e.adapter.creates.get(ok.ID))

	for i := 0; i < 2; i++ {
		code, body = e.create(desktops.CreateDesktopRequest{Name: "fixed", BrokerID: unv.ID})
		require.Equal(t, http.StatusUnprocessableEntity, code, string(body))
		require.Equal(t, desktops.ErrCodeSourceUnverified, codeOf(t, body))
	}
	require.Equal(t, baseLocks, e.spy.locks.get(unv.ID))
	require.Equal(t, baseRes, e.spy.reserves.get(unv.ID))
	require.Zero(t, baseRes)
	require.Zero(t, e.spy.reserves.get(unv.ID))
	require.Zero(t, e.adapter.intents.get(unv.ID))
	require.Zero(t, e.adapter.creates.get(unv.ID))
	require.Zero(t, e.dials.Load())
	rows, err := e.st.ListDesktopsByProject(context.Background(), e.project.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1, "only the control desktop exists; no row for the refused creates")
}

func TestComponent_RealHubServer_UnverifiedFixedConsoleSkippedByAutomaticSelection(t *testing.T) {
	t.Run("sole unverified broker", func(t *testing.T) {
		e := newConvergenceEnv(t)
		unv := e.newBroker("fixed-console")
		e.adapter.RegisterBroker(unv.ID, e.unverifiedManager(unv.ID, e.probes[1]))
		e.start()
		e.setBudget(unv.ID)
		code, body := e.create(desktops.CreateDesktopRequest{Name: "auto"})
		require.Equal(t, http.StatusUnprocessableEntity, code, string(body))
		require.Equal(t, "no_eligible_broker", codeOf(t, body))
		require.Zero(t, e.spy.reserves.get(unv.ID))
		require.Zero(t, e.adapter.intents.get(unv.ID))
		require.Zero(t, e.adapter.creates.get(unv.ID))
		require.Zero(t, e.dials.Load())
	})
	t.Run("second isolated broker takes the desktop", func(t *testing.T) {
		e := newConvergenceEnv(t)
		unv := e.newBroker("fixed-console")
		ok := e.newBroker("isolated")
		e.adapter.RegisterBroker(unv.ID, e.unverifiedManager(unv.ID, e.probes[0]))
		e.adapter.RegisterBroker(ok.ID, e.isolatedManager(ok.ID))
		e.start()
		e.setBudget(unv.ID)
		e.setBudget(ok.ID)
		for i := 0; i < 3; i++ {
			code, body := e.create(desktops.CreateDesktopRequest{Name: "auto"})
			require.Equal(t, http.StatusCreated, code, string(body))
			var r desktops.DesktopResponse
			require.NoError(t, json.Unmarshal(body, &r))
			require.Equal(t, ok.ID, r.BrokerID)
		}
		require.Equal(t, 3, e.adapter.creates.get(ok.ID))
		require.Zero(t, e.spy.reserves.get(unv.ID))
		require.Zero(t, e.adapter.intents.get(unv.ID))
		require.Zero(t, e.adapter.creates.get(unv.ID))
		require.Zero(t, e.dials.Load())
	})
}

func TestComponent_RealHubServer_UnverifiedFixedConsoleKeepsUncertainChargesAndAllowsCleanup(t *testing.T) {
	e := newConvergenceEnv(t)
	ctx := context.Background()
	br := e.newBroker("fixed-console")

	// Pre-upgrade: a verified fixture console, a saved desktop, and an
	// uncertain charge (lost create reply: charged, no desktop row ever).
	fixSock := filepath.Join(e.sockDir, "vnc.sock")
	serveFakeWindowsConsole(t, fixSock)
	fixture, err := desktop.NewFixedConsoleForTest(desktop.FixedConsoleConfig{
		ConsoleID: "win-trial", ProjectID: e.project.ID, Address: "unix://" + fixSock,
		Password: []byte(fixedConsolePassword), StateDir: filepath.Join(e.sockDir, "state-pre"),
	})
	require.NoError(t, err)
	oldMgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: br.ID, TargetID: "linux:" + br.ID,
		SupportedWorkloads: []string{"agents", "desktops"}, EnabledWorkloads: []string{"agents", "desktops"},
		MaxDesktops: 5, SourceFactory: fixture.SourceFactory(), Binding: fixture,
	})
	e.adapter.RegisterBroker(br.ID, oldMgr)
	e.start()
	e.setBudget(br.ID)
	code, body := e.create(desktops.CreateDesktopRequest{Name: "saved", BrokerID: br.ID})
	require.Equal(t, http.StatusCreated, code, string(body))
	var saved desktops.DesktopResponse
	require.NoError(t, json.Unmarshal(body, &saved))

	ledger, err := brokerbudget.New(brokerbudget.Config{
		Store:         e.st,
		Budgets:       brokerbudget.SettingsBudgetResolver(e.st),
		BudgetVersion: brokerbudget.SettingsBudgetVersion(e.st),
		Drain:         brokerbudget.SettingsDrainChecker(),
		AbsenceConfirmer: func(ctx context.Context, brokerID string, kind budget.WorkloadKind, id string) (bool, error) {
			if kind != budget.KindDesktop {
				return false, nil
			}
			return e.adapter.DesktopAllocationAbsent(ctx, brokerID, id)
		},
	})
	require.NoError(t, err)
	lostID := uuid.NewString()
	_, err = ledger.Admit(ctx, brokerbudget.AdmitRequest{BrokerID: br.ID, Kind: budget.KindDesktop, ResourceID: lostID})
	require.NoError(t, err)

	charged := func() map[string]bool {
		def, err := e.st.GetLimitDefinitionByName(ctx, store.LimitBrokerBudgetCPUMillis)
		require.NoError(t, err)
		rows, err := e.st.ListActiveReservations(ctx, def.ID, store.QuotaScopeBroker, br.ID)
		require.NoError(t, err)
		out := map[string]bool{}
		for _, r := range rows {
			if kind, id, ok := budget.ParseResourceKey(r.ResourceID); ok && kind == budget.KindDesktop {
				out[id] = true
			}
		}
		return out
	}
	require.True(t, charged()[lostID])
	require.True(t, charged()[saved.ID])

	// Upgrade: the broker restarts as an unverified fixed console with an
	// empty manager memory; the hub restarts and reconciles at startup.
	require.NoError(t, oldMgr.Close())
	e.adapter.RegisterBroker(br.ID, e.unverifiedManager(br.ID, e.probes[0]))
	preCreates, preIntents := e.adapter.creates.get(br.ID), e.adapter.intents.get(br.ID)
	e.start()

	require.True(t, charged()[lostID], "startup reconciliation keeps the uncertain charge")
	rep, err := ledger.ReconcileBroker(ctx, br.ID)
	require.NoError(t, err)
	require.Equal(t, 1, rep.Unresolved, "the lost-reply charge stays Unresolved: %+v", rep)
	require.Zero(t, rep.Released, "nothing is released on an empty restarted manager: %+v", rep)
	require.True(t, charged()[lostID])
	require.True(t, charged()[saved.ID], "the live saved record keeps its charge until deleted")

	// The saved record is masked; authorized cleanup works and dials nothing.
	code, body = e.do(http.MethodGet, "/api/v1/desktops/"+saved.ID, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	require.Contains(t, string(body), `"source_unverified":true`)
	code, body = e.do(http.MethodDelete, "/api/v1/desktops/"+saved.ID, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	require.Zero(t, e.dials.Load(), "cleanup must not dial")
	require.Equal(t, preCreates, e.adapter.creates.get(br.ID), "no dispatch after the upgrade")
	require.Equal(t, preIntents, e.adapter.intents.get(br.ID), "no placement intent after the upgrade")

	rep, err = ledger.ReconcileBroker(ctx, br.ID)
	require.NoError(t, err)
	require.Equal(t, 1, rep.Unresolved, "still unresolved after cleanup: %+v", rep)
	require.True(t, charged()[lostID], "the uncertain charge survives the cleanup")
}
