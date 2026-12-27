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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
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

func (f *budgetAgentFixture) createDesktop(t *testing.T, name string) (int, string) {
	t.Helper()
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/projects/"+f.project.ID+"/desktops", desktops.CreateDesktopRequest{Name: name})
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

// TestBrokerBudget_RestartReconcileChargesExistingAndInFlightAgents builds
// the hub over a store that already holds a running agent, an in-flight
// launch and a stopped agent on a budgeted broker: hub.New's startup
// reconciliation charges the first two at the agent default and leaves the
// stopped one uncharged, so the first admission after a restart sees them.
func TestBrokerBudget_RestartReconcileChargesExistingAndInFlightAgents(t *testing.T) {
	var running, inFlight, stopped *store.Agent
	f := newBudgetAgentFixture(t, "restart", mixedBudgetDoc(1500, 8192), true, &quotaLifecycleDispatcher{}, func(s store.Store, broker *store.RuntimeBroker, project *store.Project) {
		running = newQuotaTestAgent(t, s, broker, project, "restart-running", state.PhaseRunning)
		inFlight = newQuotaTestAgent(t, s, broker, project, "restart-inflight", state.PhaseProvisioning)
		_, err := s.BeginLaunch(context.Background(), inFlight.ID, store.LaunchKindCreate, 10*time.Minute)
		require.NoError(t, err)
		stopped = newQuotaTestAgent(t, s, broker, project, "restart-stopped", state.PhaseStopped)
	})

	assert.Equal(t, agentDefaultCharge, f.agentCharge(t, running.ID), "a running agent is charged at startup")
	assert.Equal(t, agentDefaultCharge, f.agentCharge(t, inFlight.ID), "an in-flight launch is charged at startup")
	assert.Zero(t, f.agentCharge(t, stopped.ID))
	u := f.usage(t)
	assert.Equal(t, int64(2), u.Agents.Count)
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, u.Pool)

	// 500m remain: a desktop (1000m) is refused, a third agent fits.
	code, errCode := f.createDesktop(t, "after-restart")
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "desktop_budget_exhausted", errCode)
	require.Equal(t, http.StatusOK, f.startAgent(t, stopped.ID))
	assert.Equal(t, agentDefaultCharge, f.agentCharge(t, stopped.ID))

	// A reconciliation pass after the restart keeps every charge.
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
