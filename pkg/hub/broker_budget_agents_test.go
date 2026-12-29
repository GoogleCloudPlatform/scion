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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokerbudget"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Agent charging against a Runtime Broker's shared budget (ptone/scion#12807
// S5): every agent launch on a broker with a desktopBudget is charged through
// checkAndReserveBrokerQuota, the same single-transaction ledger that charges
// desktops, so a competing agent and desktop can never both take the last
// unit of a dimension; the charge is released on launch failure and when the
// agent stops, suspends or is deleted; a hub restart charges the agents that
// hold capacity; brokers without a budget, or with the experiment off, keep
// the count-only path unchanged.

// budgetAgentFixture is one real hub server (hub.New) with a mixed Runtime
// Broker: a desktop manager registered on the server's desktop adapter and a
// quota lifecycle dispatcher for agents.
type budgetAgentFixture struct {
	srv     *Server
	s       store.Store
	broker  *store.RuntimeBroker
	project *store.Project
	mgr     *desktop.BrokerDesktopManager
	ledger  *brokerbudget.Ledger
}

// budgetAgentSeed seeds the broker, the project and the broker settings
// through the raw store, before the server exists, so a server built on it
// afterwards reconciles them at startup.
func budgetAgentSeed(t *testing.T, s store.Store, suffix string, doc *store.BrokerDesktopBudget) (*store.RuntimeBroker, *store.Project) {
	t.Helper()
	ctx := context.Background()
	broker := &store.RuntimeBroker{
		ID: tid("broker-budget-" + suffix), Name: "Budget Broker " + suffix, Slug: "budget-broker-" + suffix,
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops, store.BrokerWorkloadAgents},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops, store.BrokerWorkloadAgents},
		},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	project := &store.Project{
		ID: tid("proj-budget-" + suffix), Name: "Budget Project " + suffix, Slug: "budget-project-" + suffix,
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: broker.Status,
	}))
	project.DefaultRuntimeBrokerID = broker.ID
	require.NoError(t, s.UpdateProject(ctx, project))
	if doc != nil {
		_, err := s.PutBrokerSettings(ctx, broker.ID, store.BrokerSettings{DesktopBudget: doc}, 0, "test")
		require.NoError(t, err)
	}
	return broker, project
}

// newBudgetAgentFixture builds the fixture over a fresh store. seed runs on
// the raw store before the server is built (agents that must exist at
// startup).
func newBudgetAgentFixture(t *testing.T, suffix string, doc *store.BrokerDesktopBudget, budgetFlag bool, disp AgentDispatcher, seed func(s store.Store, broker *store.RuntimeBroker, project *store.Project)) *budgetAgentFixture {
	t.Helper()
	s, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	broker, project := budgetAgentSeed(t, s, suffix, doc)
	if seed != nil {
		seed(s, broker, project)
	}
	adapter := desktops.NewLocalBrokerAdapter()
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: broker.ID, TargetID: "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        10,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	adapter.RegisterBroker(broker.ID, mgr)
	cfg := testServerConfig()
	cfg.DesktopBrokerAdapter = adapter
	srv, _ := testServerWithStoreConfig(t, s, cfg)
	srv.SetDispatcher(disp)
	enableHubExperiments(t, srv, s, map[string]bool{
		experiments.Desktops:             true,
		experiments.DesktopsBrokerBudget: budgetFlag,
	})
	require.NotNil(t, srv.desktopBudgetLedger, "hub.New builds the ledger")
	return &budgetAgentFixture{srv: srv, s: s, broker: broker, project: project, mgr: mgr, ledger: srv.desktopBudgetLedger}
}

// agentCharge returns the agent's active ledger charge on the fixture's
// broker, zero when it has none.
func (f *budgetAgentFixture) agentCharge(t *testing.T, agentID string) budget.Charge {
	t.Helper()
	ctx := context.Background()
	key, err := budget.ResourceKey(budget.KindAgent, agentID)
	require.NoError(t, err)
	var c budget.Charge
	for i, dst := range []*int64{&c.CPUMillis, &c.MemoryMiB} {
		def, err := f.s.GetLimitDefinitionByName(ctx, brokerbudget.LimitDefinitionSpecs[i].Name)
		require.NoError(t, err)
		row, err := f.s.GetActiveReservation(ctx, def.ID, key)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		require.NoError(t, err)
		require.Equal(t, f.broker.ID, row.ScopeID)
		*dst = row.Reserved
	}
	return c
}

func (f *budgetAgentFixture) usage(t *testing.T) brokerbudget.Usage {
	t.Helper()
	u, err := f.ledger.Usage(context.Background(), f.broker.ID)
	require.NoError(t, err)
	return u
}

func (f *budgetAgentFixture) newAgent(t *testing.T, name string, phase state.Phase) *store.Agent {
	t.Helper()
	return newQuotaTestAgent(t, f.s, f.broker, f.project, name, phase)
}

func (f *budgetAgentFixture) startAgent(t *testing.T, agentID string) int {
	t.Helper()
	return doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agentID+"/start", nil).Code
}

// createDesktop places one deliberate desktop create through the real HTTP
// entry point. Every call is a new create, never a retry, so each carries a
// fresh request_id (a retry would resend the same one).
func (f *budgetAgentFixture) createDesktop(t *testing.T, name string) (int, string) {
	t.Helper()
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/projects/"+f.project.ID+"/desktops", desktops.CreateDesktopRequest{Name: name, RequestID: uuid.NewString()})
	return rec.Code, budgetErrorCodeOf(rec.Body.Bytes())
}

func budgetErrorCodeOf(body []byte) string {
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &out)
	return out.Error.Code
}

// mixedBudgetDoc is a budget where the agent default (500m/512MiB) and the
// desktop default (1000m/2048MiB) each fit alone but not together in the
// named dimension.
func mixedBudgetDoc(cpu, mem int64) *store.BrokerDesktopBudget {
	return &store.BrokerDesktopBudget{
		AllocatableCPUMillis: cpu, AllocatableMemoryMiB: mem,
		AgentDefaultCPUMillis: 500, AgentDefaultMemoryMiB: 512, MaxDesktops: 10,
	}
}

var agentDefaultCharge = budget.Charge{CPUMillis: 500, MemoryMiB: 512}

// raceAgentAndDesktop starts an agent and places a desktop at once through
// the real HTTP entry points and asserts that exactly one was admitted and
// the other refused with budget exhaustion, with no oversubscription.
func raceAgentAndDesktop(t *testing.T, f *budgetAgentFixture, dim string, cpu, mem int64) {
	t.Helper()
	agent := f.newAgent(t, "race-"+dim, state.PhaseStopped)

	var wg sync.WaitGroup
	var agentCode, desktopCode int
	var desktopErr string
	start := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		agentCode = f.startAgent(t, agent.ID)
	}()
	go func() {
		defer wg.Done()
		<-start
		desktopCode, desktopErr = f.createDesktop(t, "race-"+dim)
	}()
	close(start)
	wg.Wait()

	u := f.usage(t)
	switch {
	case agentCode == http.StatusOK:
		assert.Equal(t, http.StatusConflict, desktopCode, "the desktop must lose the last %s: agent=%d desktop=%d %s", dim, agentCode, desktopCode, desktopErr)
		assert.Equal(t, "desktop_budget_exhausted", desktopErr)
		assert.Equal(t, agentDefaultCharge, f.agentCharge(t, agent.ID))
		assert.Equal(t, int64(1), u.Agents.Count)
		assert.Equal(t, int64(0), u.Desktops.Count)
	case desktopCode == http.StatusCreated:
		assert.Equal(t, http.StatusTooManyRequests, agentCode, "the agent must lose the last %s: agent=%d desktop=%d", dim, agentCode, desktopCode)
		assert.Zero(t, f.agentCharge(t, agent.ID))
		assert.Equal(t, int64(0), u.Agents.Count)
		assert.Equal(t, int64(1), u.Desktops.Count)
		got, err := f.s.GetAgent(context.Background(), agent.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase, "a refused start leaves the agent stopped")
	default:
		t.Fatalf("exactly one of the agent and the desktop must be admitted: agent=%d desktop=%d %s", agentCode, desktopCode, desktopErr)
	}
	assert.LessOrEqual(t, u.Pool.CPUMillis, cpu, "no CPU oversubscription")
	assert.LessOrEqual(t, u.Pool.MemoryMiB, mem, "no memory oversubscription")
	assert.EqualValues(t, u.Agents.Count, brokerReservationCount(t, f.s, f.broker.ID), "the count slot follows the budget charge")
}

func TestBrokerBudget_AgentVsDesktopLastCPU_ExactlyOneAdmitted(t *testing.T) {
	f := newBudgetAgentFixture(t, "cpu", mixedBudgetDoc(1000, 8192), true, &quotaLifecycleDispatcher{}, nil)
	raceAgentAndDesktop(t, f, "cpu", 1000, 8192)
}

func TestBrokerBudget_AgentVsDesktopLastMemory_ExactlyOneAdmitted(t *testing.T) {
	f := newBudgetAgentFixture(t, "mem", mixedBudgetDoc(8000, 2048), true, &quotaLifecycleDispatcher{}, nil)
	raceAgentAndDesktop(t, f, "memory", 8000, 2048)
}

// TestBrokerBudget_AgentAdmittedThenDesktopRefused_DeterministicOrderings
// pins both serial orderings of the race: whoever is charged first holds the
// last unit until it is released.
func TestBrokerBudget_AgentAdmittedThenDesktopRefused_DeterministicOrderings(t *testing.T) {
	f := newBudgetAgentFixture(t, "order", mixedBudgetDoc(1000, 8192), true, &quotaLifecycleDispatcher{}, nil)
	agent := f.newAgent(t, "order-agent", state.PhaseStopped)

	require.Equal(t, http.StatusOK, f.startAgent(t, agent.ID))
	assert.Equal(t, agentDefaultCharge, f.agentCharge(t, agent.ID))
	code, errCode := f.createDesktop(t, "after-agent")
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "desktop_budget_exhausted", errCode)

	// A retry of the same agent start replays its charge rather than
	// charging it twice.
	require.Equal(t, http.StatusOK, f.startAgent(t, agent.ID))
	assert.Equal(t, int64(1), f.usage(t).Agents.Count)

	// Stopping the agent frees the last CPU for the desktop; the next agent
	// is then refused with the count-quota shape (429 quota_exceeded).
	require.Equal(t, http.StatusOK, doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil).Code)
	assert.Zero(t, f.agentCharge(t, agent.ID))
	code, _ = f.createDesktop(t, "after-stop")
	require.Equal(t, http.StatusCreated, code)
	other := f.newAgent(t, "order-other", state.PhaseStopped)
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+other.ID+"/start", nil)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	assert.Equal(t, ErrCodeQuotaExceeded, budgetErrorCodeOf(rec.Body.Bytes()))
	assert.Zero(t, f.agentCharge(t, other.ID))
}

// TestBrokerBudget_LaunchFailureReleasesAgentCharge pins launch
// compensation: a start that definitely did not act (the request was never
// sent) rolls back the budget charge with the count slot, and a start with
// an unknown outcome keeps both, as the count-only quota does, until the
// start claim settles (TestBrokerQuota_FailedStartOnStoppedAgentReleasesNewReservation,
// TestBrokerQuota_AmbiguousRestartKeepsReservation).
func TestBrokerBudget_LaunchFailureReleasesAgentCharge(t *testing.T) {
	t.Run("not sent: released", func(t *testing.T) {
		disp := &notSentStartDispatcher{}
		f := newBudgetAgentFixture(t, "fail-notsent", mixedBudgetDoc(1000, 8192), true, disp, nil)
		agent := f.newAgent(t, "fail-agent", state.PhaseStopped)

		code := f.startAgent(t, agent.ID)
		require.GreaterOrEqual(t, code, 500, "the dispatcher refuses the launch")
		require.EqualValues(t, 1, disp.startCount.Load(), "the start reached dispatch after the charge")
		assert.Zero(t, f.agentCharge(t, agent.ID), "the failed launch's charge is released")
		assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.broker.ID))
		assert.Equal(t, int64(0), f.usage(t).Agents.Count)

		// The last CPU is free again for a desktop.
		dcode, derr := f.createDesktop(t, "after-failure")
		assert.Equal(t, http.StatusCreated, dcode, derr)
	})
	t.Run("unknown outcome: held with the count slot", func(t *testing.T) {
		disp := &failingStartDispatcher{}
		f := newBudgetAgentFixture(t, "fail-ambiguous", mixedBudgetDoc(1000, 8192), true, disp, nil)
		agent := f.newAgent(t, "fail-agent", state.PhaseStopped)

		code := f.startAgent(t, agent.ID)
		require.GreaterOrEqual(t, code, 500, "the dispatcher refuses the launch")
		require.EqualValues(t, 1, disp.startCount.Load())
		assert.Equal(t, agentDefaultCharge, f.agentCharge(t, agent.ID), "a launch that may have acted keeps its charge")
		assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.broker.ID), "and its count slot")
		dcode, derr := f.createDesktop(t, "while-ambiguous")
		assert.Equal(t, http.StatusConflict, dcode)
		assert.Equal(t, "desktop_budget_exhausted", derr)

		// Once the row says the capacity is gone (the stop the operator or
		// the reaper records), the idle release frees the charge.
		require.Equal(t, http.StatusOK, doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil).Code)
		assert.Zero(t, f.agentCharge(t, agent.ID))
		assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.broker.ID))
	})
}

func TestBrokerBudget_StopSuspendDeleteReleaseAgentCharge(t *testing.T) {
	f := newBudgetAgentFixture(t, "lifecycle", mixedBudgetDoc(4000, 8192), true, &quotaLifecycleDispatcher{}, nil)
	stop := f.newAgent(t, "lc-stop", state.PhaseStopped)
	suspend := f.newAgent(t, "lc-suspend", state.PhaseStopped)
	del := f.newAgent(t, "lc-delete", state.PhaseStopped)
	for _, a := range []*store.Agent{stop, suspend, del} {
		require.Equal(t, http.StatusOK, f.startAgent(t, a.ID))
		assert.Equal(t, agentDefaultCharge, f.agentCharge(t, a.ID))
	}
	assert.Equal(t, int64(3), f.usage(t).Agents.Count)

	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+stop.ID+"/stop", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Zero(t, f.agentCharge(t, stop.ID), "stop releases the charge")

	rec = doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+suspend.ID+"/suspend", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Zero(t, f.agentCharge(t, suspend.ID), "suspend releases the charge")

	rec = doRequest(t, f.srv, http.MethodDelete, "/api/v1/agents/"+del.ID, nil)
	require.Contains(t, []int{http.StatusOK, http.StatusAccepted, http.StatusNoContent}, rec.Code, rec.Body.String())
	assert.Zero(t, f.agentCharge(t, del.ID), "delete releases the charge")

	u := f.usage(t)
	assert.Equal(t, int64(0), u.Agents.Count)
	assert.Zero(t, u.Pool)
	assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.broker.ID))
}

// TestBrokerBudget_StartupReconcileGatedOnExperiment builds the hub over a
// store that already holds a running agent, an in-flight launch, a stopped
// agent and a stale charge the stopped agent's previous run never handed
// back, on a budgeted broker, with hub.desktops_broker_budget off: hub.New
// leaves the live agents uncharged and the stale charge untouched. Once the
// experiment is on, the broker is reconciled before its first admission
// (the live agents charged at the agent default, the stale charge
// released), so that admission is decided against the reconciled ledger.
func TestBrokerBudget_StartupReconcileGatedOnExperiment(t *testing.T) {
	var running, inFlight, stopped *store.Agent
	f := newBudgetAgentFixture(t, "startup", mixedBudgetDoc(1500, 8192), false, &quotaLifecycleDispatcher{}, func(s store.Store, broker *store.RuntimeBroker, project *store.Project) {
		ctx := context.Background()
		running = newQuotaTestAgent(t, s, broker, project, "startup-running", state.PhaseRunning)
		inFlight = newQuotaTestAgent(t, s, broker, project, "startup-inflight", state.PhaseProvisioning)
		_, err := s.BeginLaunch(ctx, inFlight.ID, store.LaunchKindCreate, 10*time.Minute)
		require.NoError(t, err)
		stopped = newQuotaTestAgent(t, s, broker, project, "startup-stopped", state.PhaseStopped)
		require.NoError(t, brokerbudget.SeedLimitDefinitions(ctx, s))
		insertAgentChargeOn(t, s, broker.ID, stopped.ID, agentDefaultCharge, time.Now().Add(-time.Hour))
	})

	// Experiment off at hub.New: nothing charged, nothing released.
	assert.Zero(t, f.agentCharge(t, running.ID), "a running agent is not charged by a hub start with the experiment off")
	assert.Zero(t, f.agentCharge(t, inFlight.ID), "an in-flight launch is not charged by a hub start with the experiment off")
	assert.Equal(t, agentDefaultCharge, f.agentCharge(t, stopped.ID), "an existing charge is left as it is")
	u := f.usage(t)
	assert.Equal(t, int64(1), u.Agents.Count)
	assert.Equal(t, agentDefaultCharge, u.Pool)

	// Experiment on: the first admission reconciles the broker first. The
	// stale charge alone (500m) would leave room for a desktop (1000m of
	// 1500m); the two live agents charged in its place (1000m) do not.
	enableHubExperiments(t, f.srv, f.s, map[string]bool{
		experiments.Desktops:             true,
		experiments.DesktopsBrokerBudget: true,
	})
	code, errCode := f.createDesktop(t, "after-enable")
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "desktop_budget_exhausted", errCode)
	assert.Equal(t, agentDefaultCharge, f.agentCharge(t, running.ID), "a running agent is charged before the first admission")
	assert.Equal(t, agentDefaultCharge, f.agentCharge(t, inFlight.ID), "an in-flight launch is charged before the first admission")
	assert.Zero(t, f.agentCharge(t, stopped.ID), "the stale charge is released before the first admission")
	u = f.usage(t)
	assert.Equal(t, int64(2), u.Agents.Count)
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, u.Pool)

	// 500m remain: the stopped agent fits, and a reconciliation pass keeps
	// every charge.
	require.Equal(t, http.StatusOK, f.startAgent(t, stopped.ID))
	assert.Equal(t, agentDefaultCharge, f.agentCharge(t, stopped.ID))
	rep, err := f.ledger.ReconcileBroker(context.Background(), f.broker.ID)
	require.NoError(t, err)
	assert.Equal(t, brokerbudget.ReconcileReport{BrokerID: f.broker.ID, Kept: 3}, rep)
}

// TestBrokerBudget_LegacyAgentOnlyBrokerUnchanged pins the legacy path: a
// broker without a desktopBudget (experiment on) and a broker with one while
// the experiment is off admit agents through the count-only quota with no
// ledger rows written.
func TestBrokerBudget_LegacyAgentOnlyBrokerUnchanged(t *testing.T) {
	t.Run("no budget, experiment on", func(t *testing.T) {
		f := newBudgetAgentFixture(t, "legacy-nobudget", nil, true, &quotaLifecycleDispatcher{}, nil)
		agent := f.newAgent(t, "legacy-a", state.PhaseStopped)
		require.Equal(t, http.StatusOK, f.startAgent(t, agent.ID))
		assert.Zero(t, f.agentCharge(t, agent.ID))
		assert.Zero(t, f.usage(t))
		assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.broker.ID))
		require.Equal(t, http.StatusOK, doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil).Code)
		assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.broker.ID))
	})
	t.Run("budget, experiment off", func(t *testing.T) {
		f := newBudgetAgentFixture(t, "legacy-flagoff", mixedBudgetDoc(1000, 8192), false, &quotaLifecycleDispatcher{}, nil)
		a1 := f.newAgent(t, "legacy-b1", state.PhaseStopped)
		a2 := f.newAgent(t, "legacy-b2", state.PhaseStopped)
		a3 := f.newAgent(t, "legacy-b3", state.PhaseStopped)
		for _, a := range []*store.Agent{a1, a2, a3} {
			require.Equal(t, http.StatusOK, f.startAgent(t, a.ID), "the budget does not govern agents while the experiment is off")
			assert.Zero(t, f.agentCharge(t, a.ID))
		}
		assert.Zero(t, f.usage(t))
		assert.EqualValues(t, 3, brokerReservationCount(t, f.s, f.broker.ID))
		// Desktops stay refused on a budgeted broker while the experiment
		// is off (mixed-budget admission gated, ptone/scion#12806 open).
		code, errCode := f.createDesktop(t, "flag-off")
		assert.Equal(t, http.StatusServiceUnavailable, code)
		assert.Equal(t, "desktop_budget_admission_disabled", errCode)
	})
}

// TestBrokerBudget_AgentStartFailsClosedWhenEnforcementOff pins the
// fail-closed mapping: with the experiment on and a budget configured, an
// agent launch while broker quota enforcement is off is refused with 503
// broker_budget_unavailable rather than admitted unchecked, and nothing is
// charged or reserved.
func TestBrokerBudget_AgentStartFailsClosedWhenEnforcementOff(t *testing.T) {
	f := newBudgetAgentFixture(t, "enforce-off", mixedBudgetDoc(1000, 8192), true, &quotaLifecycleDispatcher{}, nil)
	off := false
	f.srv.mu.Lock()
	f.srv.config.EnforceBrokerQuotas = &off
	f.srv.mu.Unlock()
	agent := f.newAgent(t, "enforce-off-agent", state.PhaseStopped)
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Equal(t, ErrCodeBrokerBudgetUnavailable, budgetErrorCodeOf(rec.Body.Bytes()))
	assert.Zero(t, f.agentCharge(t, agent.ID))
	assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.broker.ID))
	got, err := f.s.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), got.Phase)
}

// newAgentWithResources is newAgent with the agent's own resources
// (AppliedConfig.InlineConfig.Resources), the request admission charges.
func (f *budgetAgentFixture) newAgentWithResources(t *testing.T, name string, phase state.Phase, res *api.ResourceSpec) *store.Agent {
	t.Helper()
	agent := &store.Agent{
		ID: tid("agent-" + name), Slug: name, Name: name,
		ProjectID: f.project.ID, RuntimeBrokerID: f.broker.ID, Phase: string(phase),
		AppliedConfig: &store.AgentAppliedConfig{InlineConfig: &api.ScionConfig{Resources: res}},
	}
	require.NoError(t, f.s.CreateAgent(context.Background(), agent))
	return agent
}

// insertAgentCharge writes raw ledger rows for agentID on the fixture's
// broker with the given CreatedAt, bypassing admission (a charge left by an
// earlier hub, or an old one for the sweep to judge).
func (f *budgetAgentFixture) insertAgentCharge(t *testing.T, agentID string, c budget.Charge, createdAt time.Time) {
	t.Helper()
	insertAgentChargeOn(t, f.s, f.broker.ID, agentID, c, createdAt)
}

// insertAgentChargeOn writes agentID's ledger charge c on brokerID straight
// into s (the budget limit definitions must exist: brokerbudget.
// SeedLimitDefinitions), as a hub that died before releasing it would leave
// it.
func insertAgentChargeOn(t *testing.T, s store.Store, brokerID, agentID string, c budget.Charge, createdAt time.Time) {
	t.Helper()
	ctx := context.Background()
	key, err := budget.ResourceKey(budget.KindAgent, agentID)
	require.NoError(t, err)
	for i, amount := range []int64{c.CPUMillis, c.MemoryMiB} {
		def, err := s.GetLimitDefinitionByName(ctx, brokerbudget.LimitDefinitionSpecs[i].Name)
		require.NoError(t, err)
		_, err = s.CreateUsageReservation(ctx, &store.UsageReservation{
			LimitDefinitionID: def.ID, SubjectID: brokerID,
			ScopeType: store.QuotaScopeBroker, ScopeID: brokerID,
			ResourceID: key, Reserved: amount, CreatedAt: createdAt,
		})
		require.NoError(t, err)
	}
}

func (f *budgetAgentFixture) startAgentRec(t *testing.T, agentID string) (int, string) {
	t.Helper()
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agentID+"/start", nil)
	return rec.Code, budgetErrorCodeOf(rec.Body.Bytes())
}

// TestBrokerBudget_AgentChargedAtEffectiveRequest pins SEC-1 of the S5
// review: an agent is charged max(agent default, its effective request)
// per dimension, where the effective request is the agent's own resources
// over the hub's agent_defaults.resources (requests, else limits), so an
// agent asking for more than the default is charged the larger amount and
// exhausts the budget for the next default-sized launch, in CPU and in
// memory independently.
func TestBrokerBudget_AgentChargedAtEffectiveRequest(t *testing.T) {
	t.Run("cpu request above the default is charged and exhausts the budget", func(t *testing.T) {
		f := newBudgetAgentFixture(t, "req-cpu", mixedBudgetDoc(1400, 8192), true, &quotaLifecycleDispatcher{}, nil)
		big := f.newAgentWithResources(t, "req-cpu-big", state.PhaseStopped, &api.ResourceSpec{Requests: api.ResourceList{CPU: "1"}})
		require.Equal(t, http.StatusOK, f.startAgent(t, big.ID))
		assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 512}, f.agentCharge(t, big.ID), "the larger CPU request is charged; memory floors at the default")
		next := f.newAgent(t, "req-cpu-next", state.PhaseStopped)
		code, errCode := f.startAgentRec(t, next.ID)
		assert.Equal(t, http.StatusTooManyRequests, code)
		assert.Equal(t, ErrCodeQuotaExceeded, errCode)
		assert.Zero(t, f.agentCharge(t, next.ID))
		assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.broker.ID), "the refused launch holds no count slot either")
	})
	t.Run("memory request above the default is charged and exhausts the budget", func(t *testing.T) {
		// Memory 2500Mi: the desktop default (2048Mi) must fit a valid
		// budget; a 2Gi agent leaves 452Mi, less than the 512Mi default.
		f := newBudgetAgentFixture(t, "req-mem", mixedBudgetDoc(8000, 2500), true, &quotaLifecycleDispatcher{}, nil)
		big := f.newAgentWithResources(t, "req-mem-big", state.PhaseStopped, &api.ResourceSpec{Requests: api.ResourceList{Memory: "2Gi"}})
		require.Equal(t, http.StatusOK, f.startAgent(t, big.ID))
		assert.Equal(t, budget.Charge{CPUMillis: 500, MemoryMiB: 2048}, f.agentCharge(t, big.ID))
		next := f.newAgent(t, "req-mem-next", state.PhaseStopped)
		code, errCode := f.startAgentRec(t, next.ID)
		assert.Equal(t, http.StatusTooManyRequests, code)
		assert.Equal(t, ErrCodeQuotaExceeded, errCode)
	})
	t.Run("limits fill an unset request and a smaller request is not discounted", func(t *testing.T) {
		f := newBudgetAgentFixture(t, "req-lim", mixedBudgetDoc(8000, 8192), true, &quotaLifecycleDispatcher{}, nil)
		lim := f.newAgentWithResources(t, "req-lim", state.PhaseStopped, &api.ResourceSpec{Limits: api.ResourceList{Memory: "2Gi"}})
		require.Equal(t, http.StatusOK, f.startAgent(t, lim.ID))
		assert.Equal(t, budget.Charge{CPUMillis: 500, MemoryMiB: 2048}, f.agentCharge(t, lim.ID))
		small := f.newAgentWithResources(t, "req-small", state.PhaseStopped, &api.ResourceSpec{Requests: api.ResourceList{CPU: "100m", Memory: "64Mi"}})
		require.Equal(t, http.StatusOK, f.startAgent(t, small.ID))
		assert.Equal(t, agentDefaultCharge, f.agentCharge(t, small.ID))
	})
	t.Run("hub agent_defaults.resources count, below the agent's own", func(t *testing.T) {
		f := newBudgetAgentFixture(t, "req-hub", mixedBudgetDoc(8000, 8192), true, &quotaLifecycleDispatcher{}, nil)
		f.srv.mu.Lock()
		f.srv.config.AgentDefaults.DefaultResources = &api.ResourceSpec{Requests: api.ResourceList{CPU: "750m", Memory: "3Gi"}}
		f.srv.mu.Unlock()
		plain := f.newAgent(t, "req-hub-plain", state.PhaseStopped)
		require.Equal(t, http.StatusOK, f.startAgent(t, plain.ID))
		assert.Equal(t, budget.Charge{CPUMillis: 750, MemoryMiB: 3072}, f.agentCharge(t, plain.ID))
		own := f.newAgentWithResources(t, "req-hub-own", state.PhaseStopped, &api.ResourceSpec{Requests: api.ResourceList{Memory: "1Gi"}})
		require.Equal(t, http.StatusOK, f.startAgent(t, own.ID))
		assert.Equal(t, budget.Charge{CPUMillis: 750, MemoryMiB: 1024}, f.agentCharge(t, own.ID), "the agent's own memory overrides the hub default; CPU still comes from it")
	})
}

// TestBrokerBudget_InvalidResourceRequestFailsClosed: a malformed or
// negative resource quantity on an agent charged against a shared budget
// refuses the start with 400 validation_error (fixed text, no ledger
// detail), charges nothing, holds no count slot and leaves the agent
// stopped.
func TestBrokerBudget_InvalidResourceRequestFailsClosed(t *testing.T) {
	f := newBudgetAgentFixture(t, "req-invalid", mixedBudgetDoc(8000, 8192), true, &quotaLifecycleDispatcher{}, nil)
	for name, res := range map[string]*api.ResourceSpec{
		"malformed": {Requests: api.ResourceList{CPU: "lots"}},
		"negative":  {Limits: api.ResourceList{Memory: "-1Gi"}},
	} {
		t.Run(name, func(t *testing.T) {
			agent := f.newAgentWithResources(t, "req-invalid-"+name, state.PhaseStopped, res)
			rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, ErrCodeValidationError, budgetErrorCodeOf(rec.Body.Bytes()))
			assert.Contains(t, rec.Body.String(), agentBudgetMsgInvalidRequest)
			assert.NotContains(t, rec.Body.String(), "brokerbudget:", "the ledger's own error text never reaches the client")
			assert.Zero(t, f.agentCharge(t, agent.ID))
			assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.broker.ID))
			got, err := f.s.GetAgent(context.Background(), agent.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseStopped), got.Phase)
		})
	}
	t.Run("a raised request on a held charge is a conflict, not a larger run", func(t *testing.T) {
		agent := f.newAgent(t, "req-raise", state.PhaseStopped)
		require.Equal(t, http.StatusOK, f.startAgent(t, agent.ID))
		require.Equal(t, agentDefaultCharge, f.agentCharge(t, agent.ID))
		row, err := f.s.GetAgent(context.Background(), agent.ID)
		require.NoError(t, err)
		row.AppliedConfig = &store.AgentAppliedConfig{InlineConfig: &api.ScionConfig{Resources: &api.ResourceSpec{Requests: api.ResourceList{CPU: "2"}}}}
		require.NoError(t, f.s.UpdateAgent(context.Background(), row))
		_, err = agentBudgetAdmit(context.Background(), f.srv, row)
		var budgetErr *agentBudgetError
		require.ErrorAs(t, err, &budgetErr)
		assert.Equal(t, http.StatusConflict, budgetErr.Status)
		assert.Equal(t, ErrCodeConflict, budgetErr.Code)
		assert.Equal(t, agentDefaultCharge, f.agentCharge(t, agent.ID), "the held charge is never repriced")
	})
}

// TestClassifyAgentBudgetError pins the SEC-3 mapping of every ledger
// refusal to its status, code and fixed message, and that
// writeQuotaReserveError writes exactly that (the ledger error text, which
// names brokers and internal state, stays server-side).
func TestClassifyAgentBudgetError(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
		msg    string
	}{
		{fmt.Errorf("%w: cpu", store.ErrInvalidInput), http.StatusBadRequest, ErrCodeValidationError, agentBudgetMsgInvalidRequest},
		{fmt.Errorf("%w: x", brokerbudget.ErrReservationConflict), http.StatusConflict, ErrCodeConflict, agentBudgetMsgConflict},
		{fmt.Errorf("%w: b", brokerbudget.ErrBrokerDraining), http.StatusServiceUnavailable, ErrCodeBrokerDraining, agentBudgetMsgDraining},
		{brokerbudget.ErrCapacityUnknown, http.StatusServiceUnavailable, ErrCodeBrokerBudgetUnavailable, agentBudgetMsgUnavailable},
		{brokerbudget.ErrReconcilePending, http.StatusServiceUnavailable, ErrCodeBrokerBudgetUnavailable, agentBudgetMsgUnavailable},
		{brokerbudget.ErrEnforcementDisabled, http.StatusServiceUnavailable, ErrCodeBrokerBudgetUnavailable, agentBudgetMsgUnavailable},
		{brokerbudget.ErrLimitDefinitionMissing, http.StatusServiceUnavailable, ErrCodeBrokerBudgetUnavailable, agentBudgetMsgUnavailable},
		{brokerbudget.ErrLimitDefinitionIncompatible, http.StatusServiceUnavailable, ErrCodeBrokerBudgetUnavailable, agentBudgetMsgUnavailable},
		{errors.New("sqlite: database is locked /var/lib/secret.db"), http.StatusServiceUnavailable, ErrCodeBrokerBudgetUnavailable, agentBudgetMsgUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.err.Error(), func(t *testing.T) {
			e := classifyAgentBudgetError("broker-1", tc.err)
			assert.Equal(t, tc.status, e.Status)
			assert.Equal(t, tc.code, e.Code)
			assert.Equal(t, tc.msg, e.Message)
			assert.ErrorIs(t, e, tc.err)
			rec := httptest.NewRecorder()
			writeQuotaReserveError(rec, store.LimitMaxAgentsPerBroker, e)
			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.code, budgetErrorCodeOf(rec.Body.Bytes()))
			assert.Contains(t, rec.Body.String(), tc.msg)
			assert.NotContains(t, rec.Body.String(), tc.err.Error())
		})
	}
	t.Run("an exhausted budget stays 429 quota_exceeded", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeQuotaReserveError(rec, store.LimitMaxAgentsPerBroker, &brokerbudget.ExceededError{BrokerID: "b", Kind: budget.KindAgent, Dimension: brokerbudget.DimensionCPU, Used: 1, Requested: 1, Limit: 1})
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		assert.Equal(t, ErrCodeQuotaExceeded, budgetErrorCodeOf(rec.Body.Bytes()))
	})
}

// TestBrokerBudget_PeriodicSweepInertWhileExperimentOff pins SEC-4: with
// hub.desktops_broker_budget off, the periodic quota sweep neither charges
// a live agent nor releases an existing charge on a broker with a budget;
// once the experiment is on, the same sweep does both.
func TestBrokerBudget_PeriodicSweepInertWhileExperimentOff(t *testing.T) {
	f := newBudgetAgentFixture(t, "sweep-off", mixedBudgetDoc(8000, 8192), false, &quotaLifecycleDispatcher{}, nil)
	ctx := context.Background()
	running := f.newAgent(t, "sweep-running", state.PhaseRunning)
	stale := f.newAgent(t, "sweep-stale", state.PhaseStopped)
	old := budget.Charge{CPUMillis: 700, MemoryMiB: 700}
	f.insertAgentCharge(t, stale.ID, old, time.Now().Add(-time.Hour))

	f.srv.reconcileQuotaReservations(ctx)
	assert.Zero(t, f.agentCharge(t, running.ID), "experiment off: the sweep charges nothing")
	assert.Equal(t, old, f.agentCharge(t, stale.ID), "experiment off: the sweep releases nothing")

	enableHubExperiments(t, f.srv, f.s, map[string]bool{experiments.Desktops: true, experiments.DesktopsBrokerBudget: true})
	f.srv.reconcileQuotaReservations(ctx)
	assert.Equal(t, agentDefaultCharge, f.agentCharge(t, running.ID), "experiment on: the live agent is charged")
	assert.Zero(t, f.agentCharge(t, stale.ID), "experiment on: the stale charge of a stopped agent is released")
}

// TestBrokerBudget_DelayedCreatedLaunchKeepsChargeAcrossSweep pins SEC-2
// end to end, in both count-quota accounting modes: a "created" agent whose
// budget charge is older than the in-flight grace keeps it while its count
// slot is live (and, in pre-dispatch accounting, even without one), the
// kept charge still competes for the last CPU and for the last memory, and
// a created row with neither slot nor pre-dispatch accounting loses the
// charge once the grace has passed.
func TestBrokerBudget_DelayedCreatedLaunchKeepsChargeAcrossSweep(t *testing.T) {
	for _, countPreDispatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("countPreDispatch=%v", countPreDispatch), func(t *testing.T) {
			// CPU 1400m, memory 2500Mi (the desktop default must fit a
			// valid budget): the kept charge below leaves 500m and 400Mi.
			f := newBudgetAgentFixture(t, fmt.Sprintf("delayed-%v", countPreDispatch), mixedBudgetDoc(1400, 2500), true, &quotaLifecycleDispatcher{}, nil)
			ctx := context.Background()
			if countPreDispatch {
				// An older hub replica without launch_commit_quota_v1 is
				// live: the gate re-reads the registry once its TTL lapses.
				origNow := launchCommitQuotaGateNow
				t.Cleanup(func() { launchCommitQuotaGateNow = origNow })
				cur := time.Now()
				launchCommitQuotaGateNow = func() time.Time { return cur }
				lcPR2SeedHubInstance(t, f.s, "old-"+f.broker.ID, "hub-old", []string{api.HubInstanceFeatureAsyncStartV1}, nil)
				cur = cur.Add(launchCommitQuotaGateTTL + time.Second)
				require.False(t, f.srv.launchCommitQuotaAllowed(ctx))
			} else {
				require.True(t, f.srv.launchCommitQuotaAllowed(ctx))
			}

			withSlot := f.newAgent(t, "delayed-slot", state.PhaseCreated)
			reserveBrokerSlot(t, f.s, f.broker, withSlot.ID)
			f.insertAgentCharge(t, withSlot.ID, budget.Charge{CPUMillis: 900, MemoryMiB: 2100}, time.Now().Add(-3*brokerbudget.InFlightGrace))
			noSlot := f.newAgent(t, "delayed-noslot", state.PhaseCreated)
			f.insertAgentCharge(t, noSlot.ID, budget.Charge{CPUMillis: 100, MemoryMiB: 100}, time.Now().Add(-3*brokerbudget.InFlightGrace))

			f.srv.reconcileQuotaReservations(ctx)
			assert.Equal(t, budget.Charge{CPUMillis: 900, MemoryMiB: 2100}, f.agentCharge(t, withSlot.ID), "a live count slot keeps the charge past the grace")
			if countPreDispatch {
				assert.Equal(t, budget.Charge{CPUMillis: 100, MemoryMiB: 100}, f.agentCharge(t, noSlot.ID), "pre-dispatch accounting: a created row holds capacity")
			} else {
				assert.Zero(t, f.agentCharge(t, noSlot.ID), "launch-commit accounting: a created row without a slot holds nothing past the grace")
			}

			// The kept charge is real capacity in each dimension: a
			// 501m launch with a tiny memory request loses the last CPU
			// (500m left of 1400m) and a 401Mi launch with a tiny CPU
			// request loses the last memory (400Mi left of 2500Mi);
			// both are measured against max(default, request).
			rival := f.newAgentWithResources(t, "delayed-cpu-rival", state.PhaseStopped, &api.ResourceSpec{Requests: api.ResourceList{CPU: "501m", Memory: "1Mi"}})
			code, errCode := f.startAgentRec(t, rival.ID)
			assert.Equal(t, http.StatusTooManyRequests, code, "CPU alone refuses")
			assert.Equal(t, ErrCodeQuotaExceeded, errCode)
			memRival := f.newAgentWithResources(t, "delayed-mem-rival", state.PhaseStopped, &api.ResourceSpec{Requests: api.ResourceList{CPU: "1m", Memory: "401Mi"}})
			code, errCode = f.startAgentRec(t, memRival.ID)
			assert.Equal(t, http.StatusTooManyRequests, code, "memory alone also refuses")
			assert.Equal(t, ErrCodeQuotaExceeded, errCode)
		})
	}
}

// TestBrokerBudget_SelfMoveTouchesNoCharge pins SEC-5: a move whose source
// and target are the same broker neither re-admits nor releases the
// agent's own live charge, and records no target charge for a later
// rollback to release. The second and third cases hold only because
// moveBrokerQuota treats a self-move specially: without that, a self-move
// that recreates a freed count slot would release the agent's live charge
// as the "source" charge, and a self-move refused on the count cap would
// record a target charge for the rollback.
func TestBrokerBudget_SelfMoveTouchesNoCharge(t *testing.T) {
	ctx := context.Background()
	selfMove := func(f *budgetAgentFixture) *reincarnationMove {
		return &reincarnationMove{SourceBrokerID: f.broker.ID, TargetBrokerID: f.broker.ID, SelfMove: true}
	}
	t.Run("count slot already on the broker", func(t *testing.T) {
		f := newBudgetAgentFixture(t, "self-move", mixedBudgetDoc(8000, 8192), true, &quotaLifecycleDispatcher{}, nil)
		agent := f.newAgent(t, "self-move", state.PhaseStopped)
		require.Equal(t, http.StatusOK, f.startAgent(t, agent.ID))
		require.Equal(t, agentDefaultCharge, f.agentCharge(t, agent.ID))
		row, err := f.s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)

		mv := selfMove(f)
		require.NoError(t, f.srv.moveBrokerQuota(ctx, row, mv))
		assert.False(t, mv.chargedTargetBudget, "a self-move charges nothing a rollback could release")
		assert.Equal(t, agentDefaultCharge, f.agentCharge(t, agent.ID))
		assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.broker.ID))
		// The failed-move rollback path releases only a charge the move made.
		if mv.chargedTargetBudget {
			agentBudgetReleaseIdle(ctx, f.srv, agent.ID, mv.TargetBrokerID)
		}
		assert.Equal(t, agentDefaultCharge, f.agentCharge(t, agent.ID))
	})
	t.Run("count slot freed, recreated on the broker", func(t *testing.T) {
		// An idle release freed the count slot while the agent was stopped
		// for the move; its charge is still live. The self-move recreates
		// the slot and leaves the charge alone.
		f := newBudgetAgentFixture(t, "self-move-recreate", mixedBudgetDoc(8000, 8192), true, &quotaLifecycleDispatcher{}, nil)
		agent := f.newAgent(t, "self-move-recreate", state.PhaseRunning)
		f.insertAgentCharge(t, agent.ID, agentDefaultCharge, time.Now())
		require.Zero(t, brokerReservationCount(t, f.s, f.broker.ID))

		mv := selfMove(f)
		require.NoError(t, f.srv.moveBrokerQuota(ctx, agent, mv))
		assert.False(t, mv.chargedTargetBudget, "the agent's own charge was replayed, not made by the move")
		assert.Equal(t, agentDefaultCharge, f.agentCharge(t, agent.ID), "a successful self-move keeps the agent's live charge")
		assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.broker.ID))
	})
	t.Run("count slot freed, broker full", func(t *testing.T) {
		// Same start, but another agent took the last count slot: the
		// self-move fails on the count cap, leaves no charge behind and
		// records none for the rollback to release.
		f := newBudgetAgentFixture(t, "self-move-full", mixedBudgetDoc(8000, 8192), true, &quotaLifecycleDispatcher{}, nil)
		setBrokerAgentCeiling(t, f.s, 1)
		holder := f.newAgent(t, "self-move-holder", state.PhaseStopped)
		require.Equal(t, http.StatusOK, f.startAgent(t, holder.ID))
		agent := f.newAgent(t, "self-move-full", state.PhaseStopped)
		require.Zero(t, f.agentCharge(t, agent.ID))

		mv := selfMove(f)
		err := f.srv.moveBrokerQuota(ctx, agent, mv)
		var exceeded *QuotaExceededError
		require.ErrorAs(t, err, &exceeded)
		assert.False(t, mv.chargedTargetBudget, "a failed self-move records no target charge")
		assert.Zero(t, f.agentCharge(t, agent.ID), "a failed self-move leaves no charge behind")
		assert.Equal(t, agentDefaultCharge, f.agentCharge(t, holder.ID), "the slot holder's charge is untouched")
		assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.broker.ID))
	})
}

// TestBrokerBudget_NilQuotaServiceFailsClosed pins SEC-6: a hub assembled
// without the count quota service refuses a budgeted launch (nothing could
// release its charge) while a legacy agent-only broker still launches.
func TestBrokerBudget_NilQuotaServiceFailsClosed(t *testing.T) {
	t.Run("budgeted broker refuses", func(t *testing.T) {
		f := newBudgetAgentFixture(t, "nil-qs", mixedBudgetDoc(8000, 8192), true, &quotaLifecycleDispatcher{}, nil)
		f.srv.quotaService = nil
		agent := f.newAgent(t, "nil-qs", state.PhaseStopped)
		code, errCode := f.startAgentRec(t, agent.ID)
		assert.Equal(t, http.StatusServiceUnavailable, code)
		assert.Equal(t, ErrCodeBrokerBudgetUnavailable, errCode)
		assert.Zero(t, f.agentCharge(t, agent.ID))
		mv := &reincarnationMove{SourceBrokerID: tid("elsewhere"), TargetBrokerID: f.broker.ID}
		err := f.srv.moveBrokerQuota(context.Background(), agent, mv)
		var budgetErr *agentBudgetError
		require.ErrorAs(t, err, &budgetErr)
		assert.Zero(t, f.agentCharge(t, agent.ID))
	})
	t.Run("legacy broker launches", func(t *testing.T) {
		f := newBudgetAgentFixture(t, "nil-qs-legacy", nil, true, &quotaLifecycleDispatcher{}, nil)
		f.srv.quotaService = nil
		agent := f.newAgent(t, "nil-qs-legacy", state.PhaseStopped)
		assert.Equal(t, http.StatusOK, f.startAgent(t, agent.ID))
		assert.Zero(t, f.agentCharge(t, agent.ID))
	})
}
