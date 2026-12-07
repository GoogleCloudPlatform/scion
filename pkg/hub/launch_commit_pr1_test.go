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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func lcPR1QuotaSetup(t *testing.T, s store.Store, brokerCap, projectCap int64) (brokerDef, projectDef *store.LimitDefinition) {
	t.Helper()
	ctx := context.Background()
	ensure := func(name string, capVal int64) *store.LimitDefinition {
		def, err := s.GetLimitDefinitionByName(ctx, name)
		if err != nil {
			def, err = s.CreateLimitDefinition(ctx, &store.LimitDefinition{
				Name:         name,
				ResourceType: "agent",
				Unit:         "count",
				Description:  "pr1 test limit: " + name,
				DefaultValue: capVal,
				System:       true,
			})
			require.NoError(t, err)
			return def
		}
		def.DefaultValue = capVal
		_, err = s.UpdateLimitDefinition(ctx, def)
		require.NoError(t, err)
		return def
	}
	return ensure(store.LimitMaxAgentsPerBroker, brokerCap), ensure(store.LimitMaxAgentsPerProject, projectCap)
}

func lcPR1HasActive(t *testing.T, s store.Store, def *store.LimitDefinition, agentID string) bool {
	t.Helper()
	_, err := s.GetActiveReservation(context.Background(), def.ID, agentID)
	return err == nil
}

func lcPR1ActiveCount(t *testing.T, s store.Store, def *store.LimitDefinition, scopeType, scopeID string) int64 {
	t.Helper()
	n, err := s.CountActiveReservations(context.Background(), def.ID, scopeID, scopeType, scopeID)
	require.NoError(t, err)
	return n
}

func lcPR1SeedReservation(t *testing.T, s store.Store, def *store.LimitDefinition, scopeType, scopeID, agentID string) string {
	t.Helper()
	res, err := s.CreateUsageReservation(context.Background(), &store.UsageReservation{
		LimitDefinitionID: def.ID,
		SubjectID:         scopeID,
		ScopeType:         scopeType,
		ScopeID:           scopeID,
		ResourceID:        agentID,
		Reserved:          1,
	})
	require.NoError(t, err)
	return res.ID
}

func lcPR1HeadlessCreate(t *testing.T, f *schedFire, name string, eventFile []byte) HeadlessCreate {
	t.Helper()
	ctx := context.Background()
	if len(eventFile) > 0 {
		broker, err := f.store.GetRuntimeBroker(ctx, f.broker.ID)
		require.NoError(t, err)
		broker.Capabilities = &store.BrokerCapabilities{HomeFiles: true}
		require.NoError(t, f.store.UpdateRuntimeBroker(ctx, broker))
	}
	evt := withSessionRevision(f.event(name), f.creator.ID)
	auth, identity, err := f.srv.resolveRecordedAuthority(ctx, scheduledRecordedAuthority(evt), f.proj.ID, "agent.create")
	require.NoError(t, err)
	edgeCeiling, edgeProv, err := f.srv.fireEffectCeiling(ctx, auth)
	require.NoError(t, err)
	rr := headlessResolvedRole{preCapRole: AgentRoleFull}
	return HeadlessCreate{
		ProjectID:      f.proj.ID,
		Authority:      auth,
		Identity:       identity,
		EdgeCeiling:    edgeCeiling,
		EdgeProvenance: edgeProv,
		resolvedRole:   &rr,
		Name:           name,
		Detached:       true,
		EventFile:      eventFile,
	}
}

// lcPR1Dispatcher is a flexible stub AgentDispatcher for PR 1 counter-example tests.
type lcPR1Dispatcher struct {
	noopDispatcher

	mu           sync.Mutex
	onCreate     func(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error)
	onCreateOnly func(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error)
	onFinalize   func(ctx context.Context, agent *store.Agent, env map[string]string) (*CreateDispatchResult, error)
	onStart      func(ctx context.Context, agent *store.Agent, task string, resume bool) error
	deleteCalls  atomic.Int32
}

func (d *lcPR1Dispatcher) DispatchAgentCreateWithGather(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error) {
	if d.onCreate != nil {
		return d.onCreate(ctx, agent)
	}
	return nil, nil
}

func (d *lcPR1Dispatcher) DispatchAgentCreate(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error) {
	if d.onCreateOnly != nil {
		return d.onCreateOnly(ctx, agent)
	}
	if d.onCreate != nil {
		return d.onCreate(ctx, agent)
	}
	return nil, nil
}

func (d *lcPR1Dispatcher) DispatchFinalizeEnv(ctx context.Context, agent *store.Agent, env map[string]string) (*CreateDispatchResult, error) {
	if d.onFinalize != nil {
		return d.onFinalize(ctx, agent, env)
	}
	return nil, nil
}

func (d *lcPR1Dispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if d.onStart != nil {
		return d.onStart(ctx, agent, task, resume)
	}
	return nil
}

func (d *lcPR1Dispatcher) DispatchAgentDelete(ctx context.Context, agent *store.Agent, deleteFiles, removeBranch, softDelete bool, deletedAt time.Time) error {
	d.deleteCalls.Add(1)
	return nil
}

// TestLaunchCommitPR1_F1_N4_HAPropagationAndMarshal covers F1, N4, and CE-6:
//   - marshalLifecycleResult never drops a ContainerStatus-only result (N4)
//   - applyBrokerResponse clears stale ContainerStatus when resp or resp.Agent is nil (CE-6)
//   - execDispatchCreate / execDispatchFinalizeEnv / execDispatchStart serialize
//     Phase/ContainerStatus/Activity/RuntimeState so deferredCreateWithGather /
//     deferredFinalizeEnv / deferredStart preserve them across HA nodes (F1)
//   - sync createAgentInProject with empty broker Phase normalizes to PhaseRunning
//     inside createUnderClaim before run.finish(), keeping both reservations at cap=1.
func TestLaunchCommitPR1_F1_N4_HAPropagationAndMarshal(t *testing.T) {
	t.Run("N4 marshalLifecycleResult keeps ContainerStatus-only payload", func(t *testing.T) {
		raw := marshalLifecycleResult(LifecycleDispatchResult{ContainerStatus: "created"})
		require.NotEmpty(t, raw, "ContainerStatus-only LifecycleDispatchResult must not be dropped (N4)")
		got := decodeLifecycleResult(raw)
		assert.Equal(t, "created", got.ContainerStatus)

		assert.Empty(t, marshalLifecycleResult(LifecycleDispatchResult{}), "empty result stays empty")
	})

	t.Run("CE-6 applyBrokerResponse clears stale ContainerStatus on nil resp or nil Agent", func(t *testing.T) {
		disp := &HTTPAgentDispatcher{}
		a := &store.Agent{Name: "stale-nil-resp", ContainerStatus: "created"}
		disp.applyBrokerResponse(context.Background(), a, nil)
		assert.Empty(t, a.ContainerStatus, "nil resp must clear stale ContainerStatus")

		b := &store.Agent{Name: "stale-nil-agent", ContainerStatus: "created"}
		disp.applyBrokerResponse(context.Background(), b, &RemoteAgentResponse{Created: true})
		assert.Empty(t, b.ContainerStatus, "nil resp.Agent must clear stale ContainerStatus")
	})

	t.Run("F1 execDispatchCreate, execDispatchFinalizeEnv, execDispatchStart serialize status fields", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		broker, proj := newQuotaTestBrokerAndProject(t, s, "ha-prop")
		ag := newQuotaTestAgent(t, s, broker, proj, "ha-prop-agent", state.PhaseCreated)

		disp := &lcPR1Dispatcher{
			onCreate: func(_ context.Context, a *store.Agent) (*CreateDispatchResult, error) {
				a.Phase = string(state.PhaseRunning)
				a.ContainerStatus = "Up 1 second"
				a.Activity = string(state.ActivityIdle)
				a.RuntimeState = "container:cid-create"
				return nil, nil
			},
			onFinalize: func(_ context.Context, a *store.Agent, _ map[string]string) (*CreateDispatchResult, error) {
				a.Phase = string(state.PhaseCreated)
				a.ContainerStatus = "created"
				a.Activity = ""
				a.RuntimeState = "container:cid-finalize"
				return nil, nil
			},
			onStart: func(_ context.Context, a *store.Agent, _ string, _ bool) error {
				a.ContainerStatus = "created"
				return nil
			},
		}
		srv.SetDispatcher(disp)

		d := store.BrokerDispatch{AgentID: ag.ID, BrokerID: broker.ID}

		createRaw, err := srv.execDispatchCreate(ctx, d)
		require.NoError(t, err)
		var cr CreateWithGatherResult
		require.NoError(t, json.Unmarshal([]byte(createRaw), &cr))
		assert.Equal(t, string(state.PhaseRunning), cr.Phase)
		assert.Equal(t, "Up 1 second", cr.ContainerStatus)
		assert.Equal(t, string(state.ActivityIdle), cr.Activity)
		assert.Equal(t, "container:cid-create", cr.RuntimeState)

		finRaw, err := srv.execDispatchFinalizeEnv(ctx, d)
		require.NoError(t, err)
		var fr FinalizeEnvResult
		require.NoError(t, json.Unmarshal([]byte(finRaw), &fr))
		assert.Equal(t, string(state.PhaseCreated), fr.Phase)
		assert.Equal(t, "created", fr.ContainerStatus)
		assert.Equal(t, "container:cid-finalize", fr.RuntimeState)

		startRaw, err := srv.execDispatchStart(ctx, d)
		require.NoError(t, err)
		require.NotEmpty(t, startRaw, "ContainerStatus-only start result must serialize (N4)")
		lr := decodeLifecycleResult(startRaw)
		assert.Equal(t, "created", lr.ContainerStatus)
	})

	t.Run("F1 sync createAgentInProject with empty broker phase normalizes to PhaseRunning and holds cap=1", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "f1-empty-phase")
		proj.GitRemote = "https://github.com/example/repo.git"
		require.NoError(t, s.UpdateProject(ctx, proj))

		disp := &lcPR1Dispatcher{
			onCreate: func(_ context.Context, a *store.Agent) (*CreateDispatchResult, error) {
				// Simulate a broker that leaves Phase empty/created without ContainerStatus="created".
				a.Phase = ""
				a.ContainerStatus = ""
				return nil, nil
			},
		}
		srv.SetDispatcher(disp)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
			Name:            "agent-f1-a",
			RuntimeBrokerID: broker.ID,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)

		got, err := s.GetAgent(ctx, resp.Agent.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase, "PersistSync must normalize empty broker phase to PhaseRunning inside claim")
		assert.True(t, lcPR1HasActive(t, s, brokerDef, got.ID), "broker reservation must stay active")
		assert.True(t, lcPR1HasActive(t, s, projectDef, got.ID), "project reservation must stay active")

		// Second create at cap=1 must be refused with 429.
		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
			Name:            "agent-f1-b",
			RuntimeBrokerID: broker.ID,
		})
		assert.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
	})
}

// TestLaunchCommitPR1_V2_1_ErrFinalizeStatusWrite_AllCallers covers V2-1 & CE-4:
// a transient UpdateAgentStatus error inside createUnderClaim's PersistSync wraps
// errFinalizeStatusWrite, which satisfies isUnknownDispatchOutcome and keeps the
// row, StartClaimUnconfirmed, and both reservations across createAgentInProject,
// submitAgentEnv, handleWorkspaceSyncToFinalize, and createAgentHeadless (plus
// broker timeout on createAgentHeadless).
func TestLaunchCommitPR1_V2_1_ErrFinalizeStatusWrite_AllCallers(t *testing.T) {
	require.True(t, isUnknownDispatchOutcome(errFinalizeStatusWrite), "errFinalizeStatusWrite must satisfy isUnknownDispatchOutcome (V2-1)")
	require.Equal(t, startUnconfirmed, startOutcomeOf(errFinalizeStatusWrite), "errFinalizeStatusWrite must classify as startUnconfirmed")

	t.Run("createAgentInProject keeps row, StartClaimUnconfirmed, and slots on errFinalizeStatusWrite", func(t *testing.T) {
		srv, s := testServer(t)
		var failStatus atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(ctx context.Context, id string, su store.AgentStatusUpdate) error {
					if f.Active() && failStatus.Load() && su.StartWrite && su.Phase == string(state.PhaseRunning) {
						return errors.New("simulated transient DB error in PersistSync")
					}
					return inner.UpdateAgentStatus(ctx, id, su)
				},
			}
		})
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "v21-create")
		proj.GitRemote = "https://github.com/example/repo.git"
		require.NoError(t, s.UpdateProject(ctx, proj))
		srv.SetDispatcher(&lcPR1Dispatcher{})

		failStatus.Store(true)
		fault.Arm()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
			Name:            "v21-create-a",
			RuntimeBrokerID: broker.ID,
		})
		// keepUnknownOutcomeStart responds 504 start_outcome_unknown (row NOT deleted).
		require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "start_outcome_unknown")
		failStatus.Store(false)

		ag, err := s.GetAgentBySlug(ctx, proj.ID, "v21-create-a")
		require.NoError(t, err, "agent row must NOT be deleted on errFinalizeStatusWrite")
		assert.Equal(t, store.StartClaimUnconfirmed, ag.StartClaimState, "claim must stay unconfirmed")
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "broker slot must stay active")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "project slot must stay active")

		// Second agent at cap=1 must be rejected with 429.
		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
			Name:            "v21-create-b",
			RuntimeBrokerID: broker.ID,
		})
		assert.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
	})

	t.Run("submitAgentEnv keeps StartClaimUnconfirmed and slots on errFinalizeStatusWrite", func(t *testing.T) {
		srv, s := testServer(t)
		var failStatus atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(ctx context.Context, id string, su store.AgentStatusUpdate) error {
					if f.Active() && failStatus.Load() && su.StartWrite && su.Phase == string(state.PhaseRunning) {
						return errors.New("simulated transient DB error in submitAgentEnv PersistSync")
					}
					return inner.UpdateAgentStatus(ctx, id, su)
				},
			}
		})
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "v21-env")
		ag := newQuotaTestAgent(t, s, broker, proj, "v21-env-a", state.PhaseProvisioning)
		srv.SetDispatcher(&lcPR1Dispatcher{})

		failStatus.Store(true)
		fault.Arm()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+ag.ID+"/env", map[string]any{
			"env": map[string]string{"FOO": "bar"},
		})
		require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "start_outcome_unknown")
		failStatus.Store(false)

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, store.StartClaimUnconfirmed, got.StartClaimState)
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID))
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID))
	})

	t.Run("handleWorkspaceSyncToFinalize keeps StartClaimUnconfirmed and slots on errFinalizeStatusWrite", func(t *testing.T) {
		srv, s := testServer(t)
		var failStatus atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(ctx context.Context, id string, su store.AgentStatusUpdate) error {
					if f.Active() && failStatus.Load() && su.StartWrite && su.Phase == string(state.PhaseRunning) {
						return errors.New("simulated transient DB error in workspace finalize PersistSync")
					}
					return inner.UpdateAgentStatus(ctx, id, su)
				},
			}
		})
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "v21-ws")
		ag := newQuotaTestAgent(t, s, broker, proj, "v21-ws-a", state.PhaseProvisioning)
		srv.SetDispatcher(&lcPR1Dispatcher{})

		stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir(), Bucket: "test-bucket"})
		require.NoError(t, err)
		srv.SetStorage(stor)

		failStatus.Store(true)
		fault.Arm()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/workspace/sync-to/finalize", map[string]any{
			"manifest": map[string]any{"version": "1", "files": []any{}},
		})
		require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "start_outcome_unknown")
		failStatus.Store(false)

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, store.StartClaimUnconfirmed, got.StartClaimState)
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID))
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID))
	})

	t.Run("createAgentHeadless keeps row, StartClaimUnconfirmed, and slots on errFinalizeStatusWrite and broker timeout", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			injectFault bool
			dispatchErr error
		}{
			{name: "errFinalizeStatusWrite", injectFault: true},
			{name: "broker_timeout", dispatchErr: context.DeadlineExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newSchedFire(t, "v21-"+tc.name)
				ctx := context.Background()
				brokerDef, projectDef := lcPR1QuotaSetup(t, f.store, 1, 1)

				disp := &lcPR1Dispatcher{
					onCreate: func(_ context.Context, _ *store.Agent) (*CreateDispatchResult, error) {
						return nil, tc.dispatchErr
					},
				}
				f.srv.SetDispatcher(disp)

				var failStatus atomic.Bool
				if tc.injectFault {
					_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
						return &hubstorefakes.HookStore{
							Store: inner,
							OnUpdateAgentStatus: func(ctx context.Context, id string, su store.AgentStatusUpdate) error {
								if sw.Active() && failStatus.Load() && su.StartWrite && su.Phase == string(state.PhaseRunning) {
									return errors.New("simulated transient DB error in headless PersistSync")
								}
								return inner.UpdateAgentStatus(ctx, id, su)
							},
						}
					})
					failStatus.Store(true)
					fault.Arm()
				}

				hc := lcPR1HeadlessCreate(t, f, "headless-"+tc.name, nil)
				ag, err := f.srv.createAgentHeadless(ctx, hc)
				failStatus.Store(false)
				require.NoError(t, err, "unknown outcome must return agent without deleting row")
				require.NotNil(t, ag)

				got, err := f.store.GetAgent(ctx, ag.ID)
				require.NoError(t, err, "row must be retained for start-claim reaper")
				assert.Equal(t, store.StartClaimUnconfirmed, got.StartClaimState)
				assert.True(t, lcPR1HasActive(t, f.store, brokerDef, got.ID))
				assert.True(t, lcPR1HasActive(t, f.store, projectDef, got.ID))
				assert.Zero(t, disp.deleteCalls.Load(), "no broker delete on unknown outcome")

				// Second headless create at cap=1 must be refused by quota.
				hc2 := lcPR1HeadlessCreate(t, f, "headless-second-"+tc.name, nil)
				_, err2 := f.srv.createAgentHeadless(ctx, hc2)
				require.Error(t, err2)
				assert.True(t, isStartQuotaError(err2), "second headless create must hit quota error, got: %v", err2)
				assert.Zero(t, disp.deleteCalls.Load(), "quota refusal must not call DispatchAgentDelete (N5)")
			})
		}
	})
}

// TestLaunchCommitPR1_F3_StartAgentCore_UnconfirmedKeepsSlots covers F3:
// POST /start (opts.Dispatch == nil) hitting startUnconfirmed retains both
// reservations and StartClaimUnconfirmed so a second agent gets 429 at cap=1.
func TestLaunchCommitPR1_F3_StartAgentCore_UnconfirmedKeepsSlots(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
	broker, proj := newQuotaTestBrokerAndProject(t, s, "f3-unconfirmed")
	ag1 := newQuotaTestAgent(t, s, broker, proj, "f3-a", state.PhaseStopped)
	ag2 := newQuotaTestAgent(t, s, broker, proj, "f3-b", state.PhaseStopped)

	srv.SetDispatcher(&lcPR1Dispatcher{
		onStart: func(_ context.Context, _ *store.Agent, _ string, _ bool) error {
			return context.DeadlineExceeded
		},
	})

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag1.ID+"/start", nil)
	require.NotEqual(t, http.StatusOK, rec.Code)

	got1, err := s.GetAgent(ctx, ag1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.StartClaimUnconfirmed, got1.StartClaimState, "unconfirmed start must keep StartClaimUnconfirmed")
	assert.True(t, lcPR1HasActive(t, s, brokerDef, ag1.ID), "F3: broker reservation must stay active on startUnconfirmed")
	assert.True(t, lcPR1HasActive(t, s, projectDef, ag1.ID), "F3: project reservation must stay active on startUnconfirmed")

	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag2.ID+"/start", nil)
	assert.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())

	// S2 (M5a / M5b): keepForUnknownOutcome(opts.Dispatch != nil) preserves
	// suspended priorPhase on non-restart unconfirmed starts (M5a) while
	// overriding priorPhase to stopped on restart unconfirmed starts (M5b).
	t.Run("M5a non-restart startUnconfirmed preserves suspended priorPhase", func(t *testing.T) {
		srvM, sM := testServer(t)
		bDef, pDef := lcPR1QuotaSetup(t, sM, 1, 1)
		b, p := newQuotaTestBrokerAndProject(t, sM, "f3-m5a")
		ag := newQuotaTestAgent(t, sM, b, p, "f3-m5a-a", state.PhaseSuspended)
		srvM.SetDispatcher(&lcPR1Dispatcher{
			onStart: func(_ context.Context, _ *store.Agent, _ string, _ bool) error {
				return context.DeadlineExceeded
			},
		})
		rec := doRequest(t, srvM, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
		require.NotEqual(t, http.StatusOK, rec.Code)

		got, err := sM.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseSuspended), got.Phase, "M5a: non-restart startUnconfirmed must preserve suspended priorPhase")
		assert.Equal(t, store.StartClaimUnconfirmed, got.StartClaimState)
		assert.True(t, lcPR1HasActive(t, sM, bDef, ag.ID))
		assert.True(t, lcPR1HasActive(t, sM, pDef, ag.ID))
	})

	t.Run("M5b restart startUnconfirmed overrides suspended priorPhase to stopped", func(t *testing.T) {
		srvM, sM := testServer(t)
		bDef, pDef := lcPR1QuotaSetup(t, sM, 1, 1)
		b, p := newQuotaTestBrokerAndProject(t, sM, "f3-m5b")
		ag := newQuotaTestAgent(t, sM, b, p, "f3-m5b-a", state.PhaseSuspended)
		srvM.SetDispatcher(&lcPR1Dispatcher{
			onStart: func(_ context.Context, _ *store.Agent, _ string, _ bool) error {
				return context.DeadlineExceeded
			},
		})
		rec := doRequest(t, srvM, http.MethodPost, "/api/v1/agents/"+ag.ID+"/restart", nil)
		require.NotEqual(t, http.StatusOK, rec.Code)

		got, err := sM.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase, "M5b: restart startUnconfirmed must override priorPhase to stopped")
		assert.Equal(t, store.StartClaimUnconfirmed, got.StartClaimState)
		assert.True(t, lcPR1HasActive(t, sM, bDef, ag.ID))
		assert.True(t, lcPR1HasActive(t, sM, pDef, ag.ID))
	})
}

// TestLaunchCommitPR1_F4_N1_N3_StartDispatchConditionalRollback covers F4, N1, and N3:
//   - F4: startDispatch.rollback skips quota release when UpdateAgentStatus(Restore)
//     returns ErrPhaseMismatch (a fast racing start already moved row to PhaseRunning).
//   - N1: beginStartDispatch project-reserve failure and PhaseStarting-write failure
//     use conditional release, never dropping a racing winner's slot.
//   - N3: startDispatch.rollback with d.marked == false on a PhaseRunning row uses
//     conditional NotCounted: true and keeps the running agent's slot.
func TestLaunchCommitPR1_F4_N1_N3_StartDispatchConditionalRollback(t *testing.T) {
	t.Run("F4 ErrPhaseMismatch skips quota release in startDispatch.rollback", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "f4-mismatch")
		ag := newQuotaTestAgent(t, s, broker, proj, "f4-agent", state.PhaseStopped)

		sd, err := srv.beginStartDispatch(ctx, ag)
		require.NoError(t, err)
		require.True(t, sd.marked)
		require.True(t, sd.reserved)
		require.True(t, sd.projectReserved)

		// Racing winner transitions the row from starting -> running.
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseRunning),
		}))

		// Losing pre-claim caller now runs sd.rollback: must hit ErrPhaseMismatch
		// and preserve both reservations.
		sd.rollback(ctx)
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "F4: winner's broker slot must survive rollback")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "F4: winner's project slot must survive rollback")
	})

	t.Run("N1 beginStartDispatch project-reserve failure keeps winner slot when row is running", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "n1-proj-fail")
		other := newQuotaTestAgent(t, s, broker, proj, "n1-other", state.PhaseRunning)
		// Project cap is full (occupied by other); broker cap has 1 free slot.
		lcPR1SeedReservation(t, s, projectDef, store.QuotaScopeProject, proj.ID, other.ID)

		ag := newQuotaTestAgent(t, s, broker, proj, "n1-agent", state.PhaseStopped)
		// Hook: right before beginStartDispatch's conditional broker-slot rollback
		// runs after project-reserve failure (releaseBrokerQuotaIf calls
		// s.store.GetLimitDefinitionByName for LimitMaxAgentsPerBroker), simulate
		// a racing start moving ag to PhaseRunning.
		var raceActive atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnGetLimitDefinitionByName: func(ctx context.Context, name string) (*store.LimitDefinition, error) {
					if f.Active() && raceActive.Load() && name == store.LimitMaxAgentsPerBroker {
						_ = inner.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)})
					}
					return inner.GetLimitDefinitionByName(ctx, name)
				},
			}
		})
		raceActive.Store(true)
		fault.Arm()
		_, err := srv.beginStartDispatch(ctx, ag)
		raceActive.Store(false)
		require.Error(t, err)
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "N1: conditional rollback must keep broker slot of now-running winner")
	})

	t.Run("N3 startDispatch.rollback with marked=false on PhaseRunning keeps slot", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "n3-unmarked")
		ag := newQuotaTestAgent(t, s, broker, proj, "n3-agent", state.PhaseRunning)

		sd, err := srv.beginStartDispatch(ctx, ag)
		require.NoError(t, err)
		require.False(t, sd.marked, "already-running row is not marked starting")
		require.True(t, sd.reserved)
		require.True(t, sd.projectReserved)

		sd.rollback(ctx)
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "N3: conditional NotCounted rollback must keep running agent's broker slot")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "N3: conditional NotCounted rollback must keep running agent's project slot")
	})
}

// TestLaunchCommitPR1_F5_BrokerBackfillExcludesStartClaimLive verifies F5:
// brokerBackfillHolds never backfills an agent solely because StartClaimState == StartClaimLive
// on a non-counted phase.
func TestLaunchCommitPR1_F5_BrokerBackfillExcludesStartClaimLive(t *testing.T) {
	a := &store.Agent{
		ID:              "ag-f5",
		Phase:           string(state.PhaseStopped),
		StartClaimID:    "claim-live-1",
		StartClaimKind:  store.StartClaimUser,
		StartClaimState: store.StartClaimLive,
	}
	assert.False(t, brokerBackfillHolds(a), "F5: brokerBackfillHolds must not backfill StartClaimLive on non-counted phase")
}

// TestLaunchCommitPR1_F6_N5_QuotaRefusal429AndHeadlessEnforcement covers F6 & N5:
//   - submitAgentEnv and handleWorkspaceSyncToFinalize return 429 on quota refusal
//     and leave the provisioning row intact.
//   - createAgentHeadless enforces both broker and project quota with DeleteRuntime: nil.
//   - homeFilesEnvGatherDeferredError classifies as startReleased.
func TestLaunchCommitPR1_F6_N5_QuotaRefusal429AndHeadlessEnforcement(t *testing.T) {
	require.Equal(t, startReleased, startOutcomeOf(&homeFilesEnvGatherDeferredError{needs: []string{"API_KEY"}}),
		"N5: homeFilesEnvGatherDeferredError must classify as startReleased")

	t.Run("submitAgentEnv returns 429 and preserves provisioning row at cap=1", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, _ := lcPR1QuotaSetup(t, s, 1, 10)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "f6-env")
		holder := newQuotaTestAgent(t, s, broker, proj, "f6-env-holder", state.PhaseRunning)
		lcPR1SeedReservation(t, s, brokerDef, store.QuotaScopeBroker, broker.ID, holder.ID)

		ag := newQuotaTestAgent(t, s, broker, proj, "f6-env-prov", state.PhaseProvisioning)
		srv.SetDispatcher(&lcPR1Dispatcher{})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+ag.ID+"/env", map[string]any{
			"env": map[string]string{"FOO": "bar"},
		})
		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err, "provisioning row must stay intact for retry")
		assert.Equal(t, string(state.PhaseProvisioning), got.Phase)
	})

	t.Run("handleWorkspaceSyncToFinalize returns 429 and preserves provisioning row at cap=1", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, _ := lcPR1QuotaSetup(t, s, 1, 10)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "f6-ws")
		holder := newQuotaTestAgent(t, s, broker, proj, "f6-ws-holder", state.PhaseRunning)
		lcPR1SeedReservation(t, s, brokerDef, store.QuotaScopeBroker, broker.ID, holder.ID)

		ag := newQuotaTestAgent(t, s, broker, proj, "f6-ws-prov", state.PhaseProvisioning)
		srv.SetDispatcher(&lcPR1Dispatcher{})
		stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir(), Bucket: "test-bucket"})
		require.NoError(t, err)
		srv.SetStorage(stor)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/workspace/sync-to/finalize", map[string]any{
			"manifest": map[string]any{"version": "1", "files": []any{}},
		})
		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err, "provisioning row must stay intact for retry")
		assert.Equal(t, string(state.PhaseProvisioning), got.Phase)
	})

	t.Run("createAgentHeadless enforces broker and project caps with zero DispatchAgentDelete calls", func(t *testing.T) {
		for _, limitKind := range []string{"broker", "project"} {
			t.Run(limitKind, func(t *testing.T) {
				f := newSchedFire(t, "f6-"+limitKind)
				ctx := context.Background()
				brokerCap, projectCap := int64(10), int64(10)
				if limitKind == "broker" {
					brokerCap = 1
				} else {
					projectCap = 1
				}
				brokerDef, projectDef := lcPR1QuotaSetup(t, f.store, brokerCap, projectCap)
				holder := newQuotaTestAgent(t, f.store, f.broker, f.proj, "headless-holder-"+limitKind, state.PhaseRunning)
				if limitKind == "broker" {
					lcPR1SeedReservation(t, f.store, brokerDef, store.QuotaScopeBroker, f.broker.ID, holder.ID)
				} else {
					lcPR1SeedReservation(t, f.store, projectDef, store.QuotaScopeProject, f.proj.ID, holder.ID)
				}

				disp := &lcPR1Dispatcher{}
				f.srv.SetDispatcher(disp)

				_, err := f.srv.createAgentHeadless(ctx, lcPR1HeadlessCreate(t, f, "headless-capped-"+limitKind, nil))
				require.Error(t, err)
				assert.True(t, isStartQuotaError(err), "expected startQuotaError for %s cap, got: %v", limitKind, err)
				assert.Zero(t, disp.deleteCalls.Load(), "N5: quota refusal must pass DeleteRuntime: nil")
				assert.EqualValues(t, 1, lcPR1ActiveCount(t, f.store, brokerDef, store.QuotaScopeBroker, f.broker.ID)+
					lcPR1ActiveCount(t, f.store, projectDef, store.QuotaScopeProject, f.proj.ID),
					"only the existing holder's reservation should remain active")
			})
		}
	})

	t.Run("N5 homeFilesEnvGatherDeferredError classifies as startReleased", func(t *testing.T) {
		assert.Equal(t, startReleased, startOutcomeOf(&homeFilesEnvGatherDeferredError{needs: []string{"FOO"}}))
	})
}

// TestLaunchCommitPR1_F7_V2_4a_CreateUnderClaimRollbackGuards covers F7 and V2-4(a):
//   - F7: when createUnderClaim's claim is superseded before fence() / dispatch failure,
//     ExpectedClaimID prevents releasing the new holder's reservations.
//   - V2-4(a): when !startClaimsEnabled() (claimID == ""), createUnderClaim rollback falls
//     back to {ExpectedRunID, NoStartKindClaim: true, NotCounted: true} and never passes
//     an empty ExpectedClaimID.
func TestLaunchCommitPR1_F7_V2_4a_CreateUnderClaimRollbackGuards(t *testing.T) {
	t.Run("F7 superseded claim keeps successor reservations on definite dispatch error", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "f7-lost")
		ag := newQuotaTestAgent(t, s, broker, proj, "f7-agent", state.PhaseStopped)

		_, err := srv.createUnderClaim(ctx, ag, createClaimOpts{ReserveQuota: true}, func(dctx context.Context) (*CreateDispatchResult, error) {
			// Verify Caller A created both reservations.
			require.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID))
			require.True(t, lcPR1HasActive(t, s, projectDef, ag.ID))

			// Simulate Caller A's claim being superseded by a stop + Caller B winning a new claim
			// (releasing Caller A's claim and claiming with a new claim ID).
			cur, gerr := s.GetAgent(ctx, ag.ID)
			require.NoError(t, gerr)
			released, rerr := s.ReleaseAgentStart(ctx, ag.ID, cur.StartClaimID, cur.StartClaimOwner)
			require.NoError(t, rerr)
			require.True(t, released)
			_, cerr := s.ClaimAgentStart(ctx, ag.ID, "caller-b", store.StartClaimUser, "", time.Minute)
			require.NoError(t, cerr)

			// Return a definite pre-launch error (startReleased): rollbackQuota runs with
			// ExpectedClaimID == Caller A's claim, which must NOT release Caller B's slots!
			return nil, ErrLaunchInvalidPhase
		})
		require.Error(t, err)
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "F7: ExpectedClaimID must protect Caller B's broker slot")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "F7: ExpectedClaimID must protect Caller B's project slot")
	})

	t.Run("V2-4a startClaimsEnabled=false fallback uses NoStartKindClaim+NotCounted", func(t *testing.T) {
		srv, s := testServer(t)
		srv.startClaimsOn = false
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 2, 2)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "v24a-noclaims")

		// Case 1: PhaseStopped row -> definite error releases newly created slots.
		stopped := newQuotaTestAgent(t, s, broker, proj, "v24a-stopped", state.PhaseStopped)
		_, err := srv.createUnderClaim(ctx, stopped, createClaimOpts{ReserveQuota: true}, func(_ context.Context) (*CreateDispatchResult, error) {
			return nil, ErrLaunchInvalidPhase
		})
		require.ErrorIs(t, err, ErrLaunchInvalidPhase)
		assert.False(t, lcPR1HasActive(t, s, brokerDef, stopped.ID), "V2-4a: idle stopped row should release broker slot")
		assert.False(t, lcPR1HasActive(t, s, projectDef, stopped.ID), "V2-4a: idle stopped row should release project slot")

		// Case 2: Row moved to PhaseRunning before rollback -> NotCounted keeps slots.
		running := newQuotaTestAgent(t, s, broker, proj, "v24a-running", state.PhaseStopped)
		_, err = srv.createUnderClaim(ctx, running, createClaimOpts{ReserveQuota: true}, func(_ context.Context) (*CreateDispatchResult, error) {
			require.NoError(t, s.UpdateAgentStatus(ctx, running.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)}))
			return nil, ErrLaunchInvalidPhase
		})
		require.ErrorIs(t, err, ErrLaunchInvalidPhase)
		assert.True(t, lcPR1HasActive(t, s, brokerDef, running.ID), "V2-4a: NotCounted fallback must protect running row's broker slot")
		assert.True(t, lcPR1HasActive(t, s, projectDef, running.ID), "V2-4a: NotCounted fallback must protect running row's project slot")
	})
}

// TestLaunchCommitPR1_V3_2_SweepS1_HeadlessClaimLostKeepsRow covers Sweep S1 on createAgentHeadless:
// with len(hc.EventFile) > 0, errStartClaimLost must NOT call cleanupFailedCreate / delete the row.
func TestLaunchCommitPR1_V3_2_SweepS1_HeadlessClaimLostKeepsRow(t *testing.T) {
	f := newSchedFire(t, "v32-lost")
	ctx := context.Background()
	brokerDef, projectDef := lcPR1QuotaSetup(t, f.store, 1, 1)

	var createdID string
	disp := &lcPR1Dispatcher{
		onCreate: func(_ context.Context, a *store.Agent) (*CreateDispatchResult, error) {
			createdID = a.ID
			// Simulate the claim being lost while dispatch ran: release claim and move to PhaseRunning.
			cur, err := f.store.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			released, rerr := f.store.ReleaseAgentStart(ctx, a.ID, cur.StartClaimID, cur.StartClaimOwner)
			require.NoError(t, rerr)
			require.True(t, released)
			require.NoError(t, f.store.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)}))
			return nil, errStartClaimLost
		},
	}
	f.srv.SetDispatcher(disp)

	_, err := f.srv.createAgentHeadless(ctx, lcPR1HeadlessCreate(t, f, "headless-lost-claim", []byte(`{"event":"test"}`)))
	require.ErrorIs(t, err, errStartClaimLost)
	require.NotEmpty(t, createdID)

	kept, gerr := f.store.GetAgent(ctx, createdID)
	require.NoError(t, gerr, "Sweep S1: errStartClaimLost with EventFile must NOT delete row")
	assert.Equal(t, string(state.PhaseRunning), kept.Phase)
	assert.True(t, lcPR1HasActive(t, f.store, brokerDef, createdID), "Sweep S1: broker reservation must stay active")
	assert.True(t, lcPR1HasActive(t, f.store, projectDef, createdID), "Sweep S1: project reservation must stay active")
}

// TestLaunchCommitPR1_V3_3_EmptyEnvRequirementsNotDeferred covers V3-3:
// align createUnderClaim's 202 EnvRequirements deferral predicate with createAgentInProject.
func TestLaunchCommitPR1_V3_3_EmptyEnvRequirementsNotDeferred(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	brokerDef, projectDef := lcPR1QuotaSetup(t, s, 2, 2)
	broker, proj := newQuotaTestBrokerAndProject(t, s, "v33-envreqs")

	// GatherEnv=false with non-nil EnvRequirements{Needs: nil}: NOT deferred -> PersistSync runs!
	a1 := newQuotaTestAgent(t, s, broker, proj, "v33-empty-needs", state.PhaseCreated)
	_, err := srv.createUnderClaim(ctx, a1, createClaimOpts{
		ReserveQuota: true,
		GatherEnv:    false,
	}, func(_ context.Context) (*CreateDispatchResult, error) {
		return &CreateDispatchResult{EnvReqs: &RemoteEnvRequirementsResponse{Needs: nil}}, nil
	})
	require.NoError(t, err)
	got1, err := s.GetAgent(ctx, a1.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got1.Phase, "V3-3: empty Needs with GatherEnv=false must run PersistSync")
	assert.True(t, lcPR1HasActive(t, s, brokerDef, a1.ID))
	assert.True(t, lcPR1HasActive(t, s, projectDef, a1.ID))

	// GatherEnv=true with non-nil EnvRequirements{Needs: nil}: deferred -> PersistSync skipped!
	a2 := newQuotaTestAgent(t, s, broker, proj, "v33-gather-true", state.PhaseProvisioning)
	_, err = srv.createUnderClaim(ctx, a2, createClaimOpts{
		ReserveQuota: true,
		GatherEnv:    true,
	}, func(_ context.Context) (*CreateDispatchResult, error) {
		return &CreateDispatchResult{EnvReqs: &RemoteEnvRequirementsResponse{Needs: nil}}, nil
	})
	require.NoError(t, err)
	got2, err := s.GetAgent(ctx, a2.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseProvisioning), got2.Phase, "V3-3: GatherEnv=true with non-nil EnvReqs must skip PersistSync")
}

// TestLaunchCommitPR1_CE2_CreatedProvisioningWritesStartingButStaysSync covers CE-2:
// beginStartDispatch writes PhaseStarting for created, provisioning, and legacy
// running+created+zero LastSeen, while asyncStartEligible() stays false for created/provisioning.
func TestLaunchCommitPR1_CE2_CreatedProvisioningWritesStartingButStaysSync(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	lcPR1QuotaSetup(t, s, 10, 10)
	broker, proj := newQuotaTestBrokerAndProject(t, s, "ce2-async")

	cases := []struct {
		name         string
		phase        state.Phase
		containerSt  string
		wantMarked   bool
		wantEligible bool
	}{
		{"created", state.PhaseCreated, "", true, false},
		{"provisioning", state.PhaseProvisioning, "", true, false},
		{"legacy_running_created", state.PhaseRunning, "created", true, false},
		{"stopped", state.PhaseStopped, "", true, true},
		{"suspended", state.PhaseSuspended, "", true, true},
		{"error", state.PhaseError, "", true, true},
		{"halted", state.PhaseHalted, "", true, true},
		{"running_normal", state.PhaseRunning, "Up 5m", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ag := &store.Agent{
				ID:              tid("ce2-" + tc.name),
				Slug:            "ce2-" + tc.name,
				Name:            "ce2-" + tc.name,
				ProjectID:       proj.ID,
				RuntimeBrokerID: broker.ID,
				Phase:           string(tc.phase),
				ContainerStatus: tc.containerSt,
			}
			require.NoError(t, s.CreateAgent(ctx, ag))
			// Reload so LastSeen matches stored zero state.
			ag, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)

			sd, err := srv.beginStartDispatch(ctx, ag)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMarked, sd.wroteStarting(), "wroteStarting for %s", tc.name)
			assert.Equal(t, tc.wantEligible, sd.asyncStartEligible(), "asyncStartEligible for %s", tc.name)
			sd.settle()
		})
	}
}

// TestLaunchCommitPR1_CE3_FreshCreatedPreservedWithRestore covers CE-3:
// when beginStartDispatch wrote PhaseStarting and the broker freshly replies
// ContainerStatus=="created", writeStartedStatus and persistDispatchedStatus use
// Restore: true so UpdateAgentStatus persists PhaseCreated instead of dropping it.
func TestLaunchCommitPR1_CE3_FreshCreatedPreservedWithRestore(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	broker, proj := newQuotaTestBrokerAndProject(t, s, "ce3-restore")

	for _, tc := range []struct {
		name      string
		echoPhase string
		useWrite  bool
	}{
		{"writeStartedStatus_phase_created", string(state.PhaseCreated), true},
		{"writeStartedStatus_phase_empty", "", true},
		{"persistDispatchedStatus_phase_created", string(state.PhaseCreated), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ag := newQuotaTestAgent(t, s, broker, proj, "ce3-"+tc.name, state.PhaseStarting)
			ag.Phase = tc.echoPhase
			ag.ContainerStatus = "created"

			if tc.useWrite {
				require.NoError(t, srv.writeStartedStatus(ctx, ag, true))
			} else {
				require.NoError(t, srv.persistDispatchedStatus(ctx, ag, false))
			}

			got, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseCreated), got.Phase, "CE-3: fresh ContainerStatus=='created' must step back from starting to created via Restore: true")
			assert.Equal(t, "created", got.ContainerStatus)
		})
	}
}

// TestLaunchCommitPR1_S1_InClaimRollbackProtectsRunningAndUnrestored covers S1/R1:
//   - In-claim POST /start on an already-PhaseRunning agent hitting a definite
//     pre-launch error (errStartRequestNotSent) must keep both broker and project
//     reservations (d.marked == false must not release under ExpectedClaimID).
//   - In-claim beginStartDispatch project-reserve failure on an already-PhaseRunning
//     agent (!needsStarting) must keep the newly created broker reservation.
//   - In-claim startDispatch.rollback hitting a non-ErrPhaseMismatch restore error
//     must set phaseRestored = false and keep both reservations while the row
//     remains PhaseStarting.
func TestLaunchCommitPR1_S1_InClaimRollbackProtectsRunningAndUnrestored(t *testing.T) {
	t.Run("in-claim POST /start on PhaseRunning hitting errStartRequestNotSent keeps both slots", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "s1-inclaim-n3")
		ag := newQuotaTestAgent(t, s, broker, proj, "s1-running", state.PhaseRunning)
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
			ContainerStatus: "Up 5m",
		}))
		ag2 := newQuotaTestAgent(t, s, broker, proj, "s1-second", state.PhaseStopped)

		srv.SetDispatcher(&lcPR1Dispatcher{
			onStart: func(_ context.Context, _ *store.Agent, _ string, _ bool) error {
				return errStartRequestNotSent
			},
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
		require.NotEqual(t, http.StatusOK, rec.Code)

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "S1/N3: in-claim startDispatch.rollback must keep PhaseRunning broker slot")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "S1/N3: in-claim startDispatch.rollback must keep PhaseRunning project slot")

		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag2.ID+"/start", nil)
		assert.Equal(t, http.StatusTooManyRequests, rec2.Code, "cap=1 must remain enforced after failed start on running agent")
	})

	t.Run("in-claim beginStartDispatch project-reserve failure on PhaseRunning keeps broker slot", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "s1-proj-fail-running")
		other := newQuotaTestAgent(t, s, broker, proj, "s1-other", state.PhaseRunning)
		lcPR1SeedReservation(t, s, projectDef, store.QuotaScopeProject, proj.ID, other.ID)

		ag := newQuotaTestAgent(t, s, broker, proj, "s1-running-projfail", state.PhaseRunning)
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
			ContainerStatus: "Up 5m",
		}))
		srv.SetDispatcher(&lcPR1Dispatcher{})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
		assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "S1/N3: in-claim beginStartDispatch must keep PhaseRunning broker slot on project-reserve failure")
	})

	t.Run("in-claim non-ErrPhaseMismatch restore error keeps slots while row stays PhaseStarting", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "s1-restore-err")
		ag := newQuotaTestAgent(t, s, broker, proj, "s1-stopped", state.PhaseStopped)

		srv.SetDispatcher(&lcPR1Dispatcher{
			onStart: func(_ context.Context, _ *store.Agent, _ string, _ bool) error {
				return errStartRequestNotSent
			},
		})

		var failRestore atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(ctx context.Context, id string, su store.AgentStatusUpdate) error {
					if sw.Active() && failRestore.Load() && su.Restore && su.IfPhase == string(state.PhaseStarting) {
						return errors.New("simulated transient DB error on restore")
					}
					return inner.UpdateAgentStatus(ctx, id, su)
				},
			}
		})
		failRestore.Store(true)
		fault.Arm()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
		failRestore.Store(false)
		require.NotEqual(t, http.StatusOK, rec.Code)

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStarting), got.Phase, "row stayed PhaseStarting after restore error")
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "S1: broker slot must stay held when restore fails")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "S1: project slot must stay held when restore fails")
	})
}

// TestLaunchCommitPR1_F4_InClaimErrPhaseMismatchProtectsRunning covers S2 (M6):
// when claimID != "" (in-claim POST /start) and a broker heartbeat moves the row
// from PhaseStarting -> PhaseRunning before a definite pre-launch error returns,
// startDispatch.rollback must hit ErrPhaseMismatch, set phaseRestored = false,
// and keep both broker and project reservations.
func TestLaunchCommitPR1_F4_InClaimErrPhaseMismatchProtectsRunning(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
	broker, proj := newQuotaTestBrokerAndProject(t, s, "s2-m6-inclaim")
	ag := newQuotaTestAgent(t, s, broker, proj, "s2-m6-agent", state.PhaseStopped)

	srv.SetDispatcher(&lcPR1Dispatcher{
		onStart: func(dctx context.Context, a *store.Agent, _ string, _ bool) error {
			// Simulate broker heartbeat transitioning PhaseStarting -> PhaseRunning mid-dispatch.
			require.NoError(t, s.UpdateAgentStatus(dctx, a.ID, store.AgentStatusUpdate{
				Phase:           string(state.PhaseRunning),
				ContainerStatus: "Up 1s",
			}))
			return errStartRequestNotSent
		},
	})

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
	require.NotEqual(t, http.StatusOK, rec.Code)

	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "S2/M6: ErrPhaseMismatch in-claim must protect running broker slot")
	assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "S2/M6: ErrPhaseMismatch in-claim must protect running project slot")
}

// TestLaunchCommitPR1_ConcurrentRaces_F4_N1_F7 exercises F4, N1, and F7 under
// real goroutine concurrency with explicit channel barriers (safe under -race -count=3).
func TestLaunchCommitPR1_ConcurrentRaces_F4_N1_F7(t *testing.T) {
	t.Run("F4 concurrent rollback vs racing start winner", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "race-f4")
		ag := newQuotaTestAgent(t, s, broker, proj, "race-f4-a", state.PhaseStopped)

		sd, err := srv.beginStartDispatch(ctx, ag)
		require.NoError(t, err)

		started := make(chan struct{})
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			close(started)
			require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
				Phase: string(state.PhaseRunning),
			}))
			close(done)
		}()
		go func() {
			defer wg.Done()
			<-started
			<-done
			sd.rollback(ctx)
		}()
		wg.Wait()

		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "F4 race: winner's broker slot must survive")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "F4 race: winner's project slot must survive")
	})

	t.Run("F7 concurrent superseded claim rollback vs successor claim", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "race-f7")
		ag := newQuotaTestAgent(t, s, broker, proj, "race-f7-a", state.PhaseCreated)

		inDispatch := make(chan struct{})
		superseded := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)

		var errA error
		go func() {
			defer wg.Done()
			_, errA = srv.createUnderClaim(ctx, ag, createClaimOpts{ReserveQuota: true}, func(_ context.Context) (*CreateDispatchResult, error) {
				close(inDispatch)
				<-superseded
				return nil, errStartRequestNotSent
			})
		}()

		go func() {
			defer wg.Done()
			<-inDispatch
			cur, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			require.NotEmpty(t, cur.StartClaimID)
			ok, err := s.ReleaseAgentStart(ctx, ag.ID, cur.StartClaimID, cur.StartClaimOwner)
			require.NoError(t, err)
			require.True(t, ok)
			_, err = s.ClaimAgentStart(ctx, ag.ID, "owner-B", store.StartClaimUser, "", time.Minute)
			require.NoError(t, err)
			close(superseded)
		}()
		wg.Wait()

		require.Error(t, errA)
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "F7 race: successor claim's broker slot must survive")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "F7 race: successor claim's project slot must survive")
	})
}

// TestLaunchCommitPR1_R2_UniformInClaimDelegation covers Round 2 R2 and the
// uniform in-claim release rule:
//   - Path A: in-claim beginStartDispatch project-reserve failure skips in-claim
//     release (never trusts stale needsStarting) and delegates to run.finish() ->
//     releaseSlotIfIdle(). If a running heartbeat landed before project-reserve
//     failure, the broker slot stays held; if the row is still stopped, it is freed.
//   - Path B: in-claim beginStartDispatch PhaseStarting-write failure releases
//     in-claim ONLY on deleteHeld || ErrDeleteInProgress; all other errors
//     (ErrPhaseMismatch or transient DB error) delegate to run.finish() ->
//     releaseSlotIfIdle(), preserving slots when a running heartbeat landed and
//     freeing them when the row is still stopped.
//   - startOutcomeOf maps every error beginStartDispatch can return to startReleased
//     so run.finish(startReleased) always clears the claim and runs releaseSlotIfIdle().
func TestLaunchCommitPR1_R2_UniformInClaimDelegation(t *testing.T) {
	t.Run("Path A: stale needsStarting heartbeat race keeps PhaseRunning broker slot", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "r2-path-a-hb")
		other := newQuotaTestAgent(t, s, broker, proj, "r2-path-a-other", state.PhaseRunning)
		lcPR1SeedReservation(t, s, projectDef, store.QuotaScopeProject, proj.ID, other.ID)

		ag := newQuotaTestAgent(t, s, broker, proj, "r2-path-a-ag", state.PhaseStopped)
		srv.SetDispatcher(&lcPR1Dispatcher{})

		// Hook ClaimAgentStart so immediately after the claim is acquired (while the
		// caller's in-memory agent.Phase is still PhaseStopped -> needsStarting==true),
		// a broker heartbeat moves the DB row from stopped -> running while preserving
		// RunID and StartClaimID (heartbeatPhaseGuarded does not guard PhaseRunning).
		// Then beginStartDispatch creates broker slot R1 and fails project quota with 429.
		var fired atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnClaimAgentStart: func(hctx context.Context, agentID, opID string, kind store.StartClaimKind, owner string, lease time.Duration) (store.StartClaim, error) {
					claim, err := inner.ClaimAgentStart(hctx, agentID, opID, kind, owner, lease)
					if err == nil && sw.Active() && agentID == ag.ID && fired.CompareAndSwap(false, true) {
						require.NoError(t, inner.UpdateAgentStatus(hctx, ag.ID, store.AgentStatusUpdate{
							Phase:           string(state.PhaseRunning),
							ContainerStatus: "Up 1s",
							Heartbeat:       true,
						}))
					}
					return claim, err
				},
			}
		})
		fault.Arm()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		require.True(t, fired.Load(), "heartbeat hook must have fired")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.Empty(t, got.StartClaimID, "Path A quota refusal must release start claim")
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "Path A: in-claim beginStartDispatch must not strip PhaseRunning broker slot on stale needsStarting")
	})

	t.Run("Path A: still-stopped agent releases broker slot via run.finish releaseSlotIfIdle", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "r2-path-a-idle")
		other := newQuotaTestAgent(t, s, broker, proj, "r2-path-a-idle-other", state.PhaseRunning)
		lcPR1SeedReservation(t, s, projectDef, store.QuotaScopeProject, proj.ID, other.ID)

		ag := newQuotaTestAgent(t, s, broker, proj, "r2-path-a-idle-ag", state.PhaseStopped)
		srv.SetDispatcher(&lcPR1Dispatcher{})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase)
		assert.Empty(t, got.StartClaimID)
		assert.False(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "Path A: run.finish -> releaseSlotIfIdle must free broker slot for still-stopped agent")
	})

	t.Run("Path B: transient PhaseStarting write error after running heartbeat keeps both slots", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "r2-path-b-transient")
		ag := newQuotaTestAgent(t, s, broker, proj, "r2-path-b-ag", state.PhaseStopped)
		srv.SetDispatcher(&lcPR1Dispatcher{})

		var fired atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(hctx context.Context, id string, su store.AgentStatusUpdate) error {
					if sw.Active() && id == ag.ID && su.Phase == string(state.PhaseStarting) && fired.CompareAndSwap(false, true) {
						require.NoError(t, inner.UpdateAgentStatus(hctx, ag.ID, store.AgentStatusUpdate{
							Phase:           string(state.PhaseRunning),
							ContainerStatus: "Up 1s",
							Heartbeat:       true,
						}))
						return errors.New("simulated transient DB error writing starting")
					}
					return inner.UpdateAgentStatus(hctx, id, su)
				},
			}
		})
		fault.Arm()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		require.True(t, fired.Load(), "transient PhaseStarting hook must have fired")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.Empty(t, got.StartClaimID, "Path B errStartingWrite must release start claim (startReleased)")
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "Path B: transient PhaseStarting error must not strip PhaseRunning broker slot")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "Path B: transient PhaseStarting error must not strip PhaseRunning project slot")
	})

	t.Run("Path B: ErrPhaseMismatch after running heartbeat keeps StartClaimUnconfirmed and reaper settles both live and dead outcomes", func(t *testing.T) {
		runMismatch := func(t *testing.T, name string, liveAfter bool) {
			srv, s := testServer(t)
			ctx := context.Background()
			brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
			broker, proj := newQuotaTestBrokerAndProject(t, s, "r2-path-b-mm-"+name)
			ag := newQuotaTestAgent(t, s, broker, proj, "r2-path-b-mm-ag-"+name, state.PhaseStopped)
			srv.SetDispatcher(&lcPR1Dispatcher{})

			var fired atomic.Bool
			_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					OnUpdateAgentStatus: func(hctx context.Context, id string, su store.AgentStatusUpdate) error {
						if sw.Active() && id == ag.ID && su.Phase == string(state.PhaseStarting) && fired.CompareAndSwap(false, true) {
							require.NoError(t, inner.UpdateAgentStatus(hctx, ag.ID, store.AgentStatusUpdate{
								Phase:           string(state.PhaseRunning),
								ContainerStatus: "Up 1s",
								Heartbeat:       true,
							}))
						}
						return inner.UpdateAgentStatus(hctx, id, su)
					},
				}
			})
			fault.Arm()

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			require.True(t, fired.Load())

			// Per ptone/scion#4853, non-delete ErrPhaseMismatch on PhaseStarting
			// stays StartClaimUnconfirmed until the reaper settles it, and both
			// reservations remain held while unconfirmed.
			got, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseRunning), got.Phase)
			require.NotEmpty(t, got.StartClaimID, "Path B ErrPhaseMismatch must retain StartClaimUnconfirmed (#4853)")
			assert.Equal(t, store.StartClaimUnconfirmed, got.StartClaimState)
			require.NotNil(t, got.StartClaimUnconfirmedAt)
			assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "Path B: ErrPhaseMismatch must keep PhaseRunning broker slot")
			assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "Path B: ErrPhaseMismatch must keep PhaseRunning project slot")

			now := got.StartClaimUnconfirmedAt.Add(unconfirmedObservationLag + time.Second)
			view := &reaperBrokerView{broker: broker, inv: map[string]time.Time{"docker": now}}
			var obs store.RecoveryObservationRecord
			if liveAfter {
				got.LastSeen = now
				obs = store.RecoveryObservationRecord{
					Target:     "docker",
					State:      store.ObservedPresentRunning,
					ObservedAt: now,
				}
			} else {
				require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
					Phase: string(state.PhaseStopped),
				}))
				got, err = s.GetAgent(ctx, ag.ID)
				require.NoError(t, err)
				obs = store.RecoveryObservationRecord{
					Target:     "docker",
					State:      store.ObservedAbsent,
					ObservedAt: now,
				}
			}

			srv.reapUnconfirmedStartClaim(ctx, got, now, srv.startClaimSettings().Holds(), view, obs)

			settled, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.Empty(t, settled.StartClaimID, "reaper must clear StartClaimUnconfirmed on settlement")
			if liveAfter {
				assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "reaper settlement for live agent must keep broker slot")
				assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "reaper settlement for live agent must keep project slot")
			} else {
				assert.False(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "reaper settlement for dead/stopped agent must release broker slot (no leak)")
				assert.False(t, lcPR1HasActive(t, s, projectDef, ag.ID), "reaper settlement for dead/stopped agent must release project slot (no leak)")
			}
		}

		t.Run("live_agent_keeps_slots", func(t *testing.T) { runMismatch(t, "live", true) })
		t.Run("dead_agent_releases_slots", func(t *testing.T) { runMismatch(t, "dead", false) })
	})

	t.Run("Path B: transient PhaseStarting write error on still-stopped agent frees both slots via releaseSlotIfIdle", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "r2-path-b-idle")
		ag := newQuotaTestAgent(t, s, broker, proj, "r2-path-b-idle-ag", state.PhaseStopped)
		srv.SetDispatcher(&lcPR1Dispatcher{})

		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(hctx context.Context, id string, su store.AgentStatusUpdate) error {
					if sw.Active() && id == ag.ID && su.Phase == string(state.PhaseStarting) {
						return errors.New("simulated transient DB error")
					}
					return inner.UpdateAgentStatus(hctx, id, su)
				},
			}
		})
		fault.Arm()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase)
		assert.Empty(t, got.StartClaimID)
		assert.False(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "Path B: run.finish -> releaseSlotIfIdle must free broker slot for still-stopped agent")
		assert.False(t, lcPR1HasActive(t, s, projectDef, ag.ID), "Path B: run.finish -> releaseSlotIfIdle must free project slot for still-stopped agent")
	})

	t.Run("startOutcomeOf maps beginStartDispatch errors accurately (#4853 ErrPhaseMismatch stays startUnconfirmed)", func(t *testing.T) {
		cases := []struct {
			name string
			err  error
			want startOutcome
		}{
			{"startQuotaError(ErrQuotaExceeded)", &startQuotaError{err: store.ErrQuotaExceeded}, startReleased},
			{"startQuotaError(ErrQuotaLockContention)", &startQuotaError{err: ErrQuotaLockContention}, startReleased},
			{"direct store.ErrQuotaExceeded", store.ErrQuotaExceeded, startReleased},
			{"direct ErrQuotaLockContention", ErrQuotaLockContention, startReleased},
			{"errStartingWrite(ErrPhaseMismatch)", fmt.Errorf("%w: %w", errStartingWrite, store.ErrPhaseMismatch), startUnconfirmed},
			{"errStartingWrite(transient)", fmt.Errorf("%w: %w", errStartingWrite, errors.New("db hiccup")), startReleased},
			{"errStartingWrite(ErrDeleteInProgress)", fmt.Errorf("%w: %w: %w", errStartingWrite, store.ErrDeleteInProgress, store.ErrPhaseMismatch), startReleased},
			{"errStartingWrite(ErrWorkspaceMigrationInProgress)", fmt.Errorf("%w: %w", errStartingWrite, store.ErrWorkspaceMigrationInProgress), startReleased},
			{"direct store.ErrDeleteInProgress", store.ErrDeleteInProgress, startReleased},
			{"direct store.ErrWorkspaceMigrationInProgress", store.ErrWorkspaceMigrationInProgress, startReleased},
			{"homeFilesEnvGatherDeferredError", &homeFilesEnvGatherDeferredError{needs: []string{"FOO"}}, startReleased},
			{"errStartClaimLost", errStartClaimLost, startReleased},
		}
		for _, tc := range cases {
			assert.Equal(t, tc.want, startOutcomeOf(tc.err), "startOutcomeOf(%s)", tc.name)
		}
	})
}

// TestLaunchCommitPR1_R3_InClaimRollbackHeartbeatRace covers Round 3 R1
// (removal of Exception 2 from startDispatch.rollback):
//   - When in-claim POST /start on a PhaseStopped agent hits a definite
//     pre-launch error (errStartRequestNotSent), startDispatch.rollback restores
//     PhaseStarting -> PhaseStopped. If a PhaseRunning broker heartbeat lands
//     immediately after the Restore write (heartbeatPhaseGuarded does not guard
//     PhaseRunning), startDispatch.rollback must NOT release reservations in-claim
//     via ExpectedClaimID; delegating to run.finish(startReleased) ->
//     releaseSlotIfIdle() evaluates the fresh locked DB row, sees PhaseRunning,
//     keeps both reservations, and blocks a second agent at cap=1 with 429.
//   - When no heartbeat lands (row remains PhaseStopped), run.finish(startReleased)
//     -> releaseSlotIfIdle() still frees both broker and project slots immediately.
func TestLaunchCommitPR1_R3_InClaimRollbackHeartbeatRace(t *testing.T) {
	t.Run("PhaseRunning heartbeat after Restore keeps both slots and enforces cap=1", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "r3-rollback-hb")
		ag1 := newQuotaTestAgent(t, s, broker, proj, "r3-rollback-hb-1", state.PhaseStopped)
		ag2 := newQuotaTestAgent(t, s, broker, proj, "r3-rollback-hb-2", state.PhaseStopped)

		var startCalls atomic.Int32
		srv.SetDispatcher(&lcPR1Dispatcher{
			onStart: func(_ context.Context, a *store.Agent, _ string, _ bool) error {
				startCalls.Add(1)
				if a.ID == ag1.ID {
					return errStartRequestNotSent
				}
				return nil
			},
		})

		// Hook UpdateAgentStatus so immediately after startDispatch.rollback's
		// Restore (PhaseStarting -> PhaseStopped) succeeds, a broker heartbeat
		// writes PhaseRunning (preserving RunID and StartClaimID) and runs
		// reconcile*QuotaOnPhaseChange (which no-ops since slots are still active).
		var hbFired atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(hctx context.Context, id string, su store.AgentStatusUpdate) error {
					err := inner.UpdateAgentStatus(hctx, id, su)
					if err == nil && sw.Active() && id == ag1.ID && su.Restore && su.IfPhase == string(state.PhaseStarting) && hbFired.CompareAndSwap(false, true) {
						require.NoError(t, inner.UpdateAgentStatus(hctx, ag1.ID, store.AgentStatusUpdate{
							Phase:           string(state.PhaseRunning),
							ContainerStatus: "Up 1s",
							Heartbeat:       true,
						}))
						cur, gerr := inner.GetAgent(hctx, ag1.ID)
						require.NoError(t, gerr)
						srv.reconcileBrokerQuotaOnPhaseChange(hctx, cur, string(state.PhaseStopped), string(state.PhaseRunning))
						srv.reconcileProjectQuotaOnPhaseChange(hctx, cur, string(state.PhaseStopped), string(state.PhaseRunning))
					}
					return err
				},
			}
		})
		fault.Arm()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag1.ID+"/start", nil)
		require.NotEqual(t, http.StatusOK, rec.Code)
		require.True(t, hbFired.Load(), "heartbeat hook after Restore must have fired")

		got, err := s.GetAgent(ctx, ag1.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.Empty(t, got.StartClaimID, "definite pre-launch failure must release start claim")
		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag1.ID), "R3/R1: startDispatch.rollback must not strip broker slot of PhaseRunning agent after Restore")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag1.ID), "R3/R1: startDispatch.rollback must not strip project slot of PhaseRunning agent after Restore")

		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag2.ID+"/start", nil)
		assert.Equal(t, http.StatusTooManyRequests, rec2.Code, "R3/R1: cap=1 must block second agent when ag1 is PhaseRunning")
	})

	t.Run("still-stopped agent frees both slots via run.finish releaseSlotIfIdle", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "r3-rollback-idle")
		ag := newQuotaTestAgent(t, s, broker, proj, "r3-rollback-idle-1", state.PhaseStopped)

		srv.SetDispatcher(&lcPR1Dispatcher{
			onStart: func(_ context.Context, _ *store.Agent, _ string, _ bool) error {
				return errStartRequestNotSent
			},
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
		require.NotEqual(t, http.StatusOK, rec.Code)

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase)
		assert.Empty(t, got.StartClaimID)
		assert.False(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "still-stopped agent must free broker slot via releaseSlotIfIdle")
		assert.False(t, lcPR1HasActive(t, s, projectDef, ag.ID), "still-stopped agent must free project slot via releaseSlotIfIdle")
	})

	t.Run("Exception 3 createUnderClaim: pre-reserved provisioning row keeps slots even if PhaseRunning heartbeat lands", func(t *testing.T) {
		// In PR 1, createAgentInProject/submitAgentEnv/handleWorkspaceSyncToFinalize
		// already hold create-time reservations (brokerReserved==false, projectReserved==false),
		// so createUnderClaim's rollbackQuota is a no-op even if a PhaseRunning heartbeat
		// lands before dispatch returns a definite error. Only brand-new headless rows
		// (never dispatched to any broker) have brokerReserved/projectReserved==true.
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := lcPR1QuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "r3-ex3-prereserved")
		ag := newQuotaTestAgent(t, s, broker, proj, "r3-ex3-ag", state.PhaseProvisioning)
		lcPR1SeedReservation(t, s, brokerDef, store.QuotaScopeBroker, broker.ID, ag.ID)
		lcPR1SeedReservation(t, s, projectDef, store.QuotaScopeProject, proj.ID, ag.ID)

		_, err := srv.createUnderClaim(ctx, ag, createClaimOpts{ReserveQuota: true}, func(dctx context.Context) (*CreateDispatchResult, error) {
			require.NoError(t, s.UpdateAgentStatus(dctx, ag.ID, store.AgentStatusUpdate{
				Phase:           string(state.PhaseRunning),
				ContainerStatus: "Up 1s",
				Heartbeat:       true,
			}))
			return nil, errStartRequestNotSent
		})
		require.ErrorIs(t, err, errStartRequestNotSent)

		assert.True(t, lcPR1HasActive(t, s, brokerDef, ag.ID), "pre-reserved broker slot must survive")
		assert.True(t, lcPR1HasActive(t, s, projectDef, ag.ID), "pre-reserved project slot must survive")
	})
}
