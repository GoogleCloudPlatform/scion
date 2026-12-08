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
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func lcPR2QuotaSetup(t *testing.T, s store.Store, brokerCap, projectCap int64) (brokerDef, projectDef *store.LimitDefinition) {
	t.Helper()
	ctx := context.Background()
	ensure := func(name string, capVal int64) *store.LimitDefinition {
		def, err := s.GetLimitDefinitionByName(ctx, name)
		if err != nil {
			def, err = s.CreateLimitDefinition(ctx, &store.LimitDefinition{
				Name:         name,
				ResourceType: "agent",
				Unit:         "count",
				Description:  "pr2 test limit: " + name,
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

func lcPR2HasActive(t *testing.T, s store.Store, def *store.LimitDefinition, agentID string) bool {
	t.Helper()
	_, err := s.GetActiveReservation(context.Background(), def.ID, agentID)
	return err == nil
}

func lcPR2SeedReservation(t *testing.T, s store.Store, def *store.LimitDefinition, scopeType, scopeID, agentID string) *store.UsageReservation {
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
	return res
}

type lcPR2Dispatcher struct {
	noopDispatcher
	onCreate   func(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error)
	onFinalize func(ctx context.Context, agent *store.Agent, env map[string]string) (*CreateDispatchResult, error)
	onStart    func(ctx context.Context, agent *store.Agent, task string, resume bool) error
}

func (d *lcPR2Dispatcher) DispatchAgentCreateWithGather(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error) {
	if d.onCreate != nil {
		return d.onCreate(ctx, agent)
	}
	agent.Phase = string(state.PhaseRunning)
	return nil, nil
}

func (d *lcPR2Dispatcher) DispatchAgentCreate(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error) {
	if d.onCreate != nil {
		return d.onCreate(ctx, agent)
	}
	agent.Phase = string(state.PhaseRunning)
	return nil, nil
}

func (d *lcPR2Dispatcher) DispatchFinalizeEnv(ctx context.Context, agent *store.Agent, env map[string]string) (*CreateDispatchResult, error) {
	if d.onFinalize != nil {
		return d.onFinalize(ctx, agent, env)
	}
	agent.Phase = string(state.PhaseRunning)
	return nil, nil
}

func (d *lcPR2Dispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if d.onStart != nil {
		return d.onStart(ctx, agent, task, resume)
	}
	return nil
}

func lcPR2SeedHubInstance(t *testing.T, s store.Store, id, label string, features []string, rawStats []byte) {
	t.Helper()
	ctx := context.Background()
	stats := rawStats
	if stats == nil {
		var err error
		stats, err = json.Marshal(api.HubInstanceStats{Features: features})
		require.NoError(t, err)
	}
	require.NoError(t, s.UpsertHubInstance(ctx, store.HubInstance{
		ID:      id,
		Label:   label,
		Version: "v-test",
		Status:  HealthStatusHealthy,
		Stats:   stats,
	}))
}

// TestLaunchCommitPR2_ZeroWaitProvisionOnlyAndStaleProvisioning verifies that
// once launchCommitQuotaAllowed() is true:
//   - ProvisionOnly creates hold 0 broker and 0 project reservations, and
//     launching them enforces cap=1 strictly (1x 200, 2x 429).
//   - GatherEnv 202 creates hold 0 reservations, and POST .../env enforces
//     cap=1 strictly (leaving the refused agent provisioning and retryable).
//   - WorkspaceBootstrap creates hold 0 reservations, and
//     POST .../workspace/sync-to/finalize enforces cap=1 strictly.
func TestLaunchCommitPR2_ZeroWaitProvisionOnlyAndStaleProvisioning(t *testing.T) {
	t.Run("ProvisionOnly zero-wait cap enforcement", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		broker, proj := newQuotaTestBrokerAndProject(t, s, "prov-zero-wait")
		srv.SetEmbeddedBrokerID(broker.ID)
		bDef, pDef := lcPR2QuotaSetup(t, s, 1, 1)
		srv.SetDispatcher(&lcPR2Dispatcher{})

		ids := make([]string, 3)
		for i, name := range []string{"prov-1", "prov-2", "prov-3"} {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
				Name:            name,
				RuntimeBrokerID: broker.ID,
				ProvisionOnly:   true,
			})
			require.Equal(t, http.StatusCreated, rec.Code, "ProvisionOnly %s must succeed without consuming quota: %s", name, rec.Body.String())
			var resp CreateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.NotNil(t, resp.Agent)
			ids[i] = resp.Agent.ID
			assert.False(t, lcPR2HasActive(t, s, bDef, ids[i]), "ProvisionOnly %s must hold 0 broker slots", name)
			assert.False(t, lcPR2HasActive(t, s, pDef, ids[i]), "ProvisionOnly %s must hold 0 project slots", name)
		}

		// Start agent 1 -> 200, holds both slots.
		rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ids[0]+"/start", nil)
		require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
		assert.True(t, lcPR2HasActive(t, s, bDef, ids[0]))
		assert.True(t, lcPR2HasActive(t, s, pDef, ids[0]))

		// Start agents 2 and 3 -> 429 quota_exceeded.
		for _, id := range ids[1:] {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+id+"/start", nil)
			require.Equal(t, http.StatusTooManyRequests, rec.Code, "start at full cap must return 429: %s", rec.Body.String())
			assert.False(t, lcPR2HasActive(t, s, bDef, id))
			assert.False(t, lcPR2HasActive(t, s, pDef, id))
		}

		// Stop agent 1 -> frees slots; agent 2 can now start.
		recStop := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ids[0]+"/stop", nil)
		require.Equal(t, http.StatusOK, recStop.Code, recStop.Body.String())
		assert.False(t, lcPR2HasActive(t, s, bDef, ids[0]))
		assert.False(t, lcPR2HasActive(t, s, pDef, ids[0]))

		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ids[1]+"/start", nil)
		require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
		assert.True(t, lcPR2HasActive(t, s, bDef, ids[1]))
		assert.True(t, lcPR2HasActive(t, s, pDef, ids[1]))
		_ = ctx
	})

	t.Run("GatherEnv 202 zero-wait and finalize cap enforcement", func(t *testing.T) {
		srv, s := testServer(t)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "gather-zero-wait")
		srv.SetEmbeddedBrokerID(broker.ID)
		bDef, pDef := lcPR2QuotaSetup(t, s, 1, 1)
		srv.SetDispatcher(&lcPR2Dispatcher{
			onCreate: func(_ context.Context, _ *store.Agent) (*CreateDispatchResult, error) {
				return envReqsResult(&RemoteEnvRequirementsResponse{
					Needs: []string{"API_KEY"},
				}), nil
			},
			onFinalize: func(_ context.Context, a *store.Agent, _ map[string]string) (*CreateDispatchResult, error) {
				a.Phase = string(state.PhaseRunning)
				return nil, nil
			},
		})

		ids := make([]string, 2)
		for i, name := range []string{"env-1", "env-2"} {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
				Name:            name,
				RuntimeBrokerID: broker.ID,
				GatherEnv:       true,
			})
			require.Equal(t, http.StatusAccepted, rec.Code, "GatherEnv %s must return 202: %s", name, rec.Body.String())
			var resp map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			agMap, _ := resp["agent"].(map[string]any)
			id, _ := agMap["id"].(string)
			require.NotEmpty(t, id)
			ids[i] = id
			assert.False(t, lcPR2HasActive(t, s, bDef, id), "GatherEnv 202 %s must hold 0 broker slots", name)
			assert.False(t, lcPR2HasActive(t, s, pDef, id), "GatherEnv 202 %s must hold 0 project slots", name)
		}

		// Finalize agent 1 -> 200, holds slots.
		rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+ids[0]+"/env", SubmitEnvRequest{
			Env: map[string]string{"API_KEY": "secret"},
		})
		require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
		assert.True(t, lcPR2HasActive(t, s, bDef, ids[0]))
		assert.True(t, lcPR2HasActive(t, s, pDef, ids[0]))

		// Finalize agent 2 -> 429, agent 2 stays provisioning and retryable.
		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+ids[1]+"/env", SubmitEnvRequest{
			Env: map[string]string{"API_KEY": "secret"},
		})
		require.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
		assert.False(t, lcPR2HasActive(t, s, bDef, ids[1]))
		assert.False(t, lcPR2HasActive(t, s, pDef, ids[1]))
		got2, err := s.GetAgent(context.Background(), ids[1])
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseProvisioning), got2.Phase, "refused finalize must leave row provisioning and retryable")

		// Stop agent 1, retry finalize agent 2 -> 200.
		recStop := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ids[0]+"/stop", nil)
		require.Equal(t, http.StatusOK, recStop.Code, recStop.Body.String())
		recRetry := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+ids[1]+"/env", SubmitEnvRequest{
			Env: map[string]string{"API_KEY": "secret"},
		})
		require.Equal(t, http.StatusOK, recRetry.Code, recRetry.Body.String())
		assert.True(t, lcPR2HasActive(t, s, bDef, ids[1]))
		assert.True(t, lcPR2HasActive(t, s, pDef, ids[1]))
	})

	t.Run("WorkspaceBootstrap zero-wait and finalize cap enforcement", func(t *testing.T) {
		srv, s := testServer(t)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "ws-zero-wait")
		bDef, pDef := lcPR2QuotaSetup(t, s, 1, 1)
		localStore, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir(), Bucket: "test-bucket"})
		require.NoError(t, err)
		srv.SetStorage(localStore)
		srv.SetDispatcher(&lcPR2Dispatcher{})

		ids := make([]string, 2)
		for i, name := range []string{"ws-1", "ws-2"} {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
				Name:            name,
				RuntimeBrokerID: broker.ID,
				Task:            "do work",
				WorkspaceFiles:  []transfer.FileInfo{{Path: "main.go", Size: 10, Hash: "abc"}},
			})
			require.Equal(t, http.StatusCreated, rec.Code, "WorkspaceBootstrap %s must succeed: %s", name, rec.Body.String())
			var resp CreateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.NotNil(t, resp.Agent)
			ids[i] = resp.Agent.ID
			assert.False(t, lcPR2HasActive(t, s, bDef, ids[i]), "WorkspaceBootstrap %s must hold 0 broker slots", name)
			assert.False(t, lcPR2HasActive(t, s, pDef, ids[i]), "WorkspaceBootstrap %s must hold 0 project slots", name)
		}

		// Finalize agent 1 -> 200, holds slots.
		rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ids[0]+"/workspace/sync-to/finalize", map[string]any{
			"manifest": map[string]any{"files": []any{}},
		})
		require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
		assert.True(t, lcPR2HasActive(t, s, bDef, ids[0]))
		assert.True(t, lcPR2HasActive(t, s, pDef, ids[0]))

		// Finalize agent 2 -> 429, agent 2 stays provisioning.
		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ids[1]+"/workspace/sync-to/finalize", map[string]any{
			"manifest": map[string]any{"files": []any{}},
		})
		require.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
		assert.False(t, lcPR2HasActive(t, s, bDef, ids[1]))
		assert.False(t, lcPR2HasActive(t, s, pDef, ids[1]))
	})
}

// TestLaunchCommitPR2_F2_N2_MixedVersionRollingUpgradeGate verifies the
// hub_instances launch_commit_quota_v1 rollout gate (F2 + N2), including:
//   - Live pre-PR-1 replica forces gate=false: create-time reservations stay on,
//     GatherEnv 202 releaseSlotIfIdle keeps them (N2), and reconcile keeps them.
//   - Upgrading the replica to advertise launch_commit_quota_v1 flips gate=true:
//     new ProvisionOnly creates hold 0 slots and reconcile cleans stale pre-dispatch rows.
//   - Old replica joining after steady state flips gate true -> false once TTL expires.
//   - Store read error, unreadable stats, and active registry with 0 live rows all fail closed.
func TestLaunchCommitPR2_F2_N2_MixedVersionRollingUpgradeGate(t *testing.T) {
	t.Run("old replica keeps pre-dispatch slots until upgraded", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		broker, proj := newQuotaTestBrokerAndProject(t, s, "f2-rolling")
		srv.SetEmbeddedBrokerID(broker.ID)
		bDef, pDef := lcPR2QuotaSetup(t, s, 5, 5)
		srv.SetDispatcher(&lcPR2Dispatcher{
			onCreate: func(_ context.Context, _ *store.Agent) (*CreateDispatchResult, error) {
				return envReqsResult(&RemoteEnvRequirementsResponse{Needs: []string{"TOKEN"}}), nil
			},
		})

		// Seed a live pre-PR-1 replica lacking launch_commit_quota_v1.
		lcPR2SeedHubInstance(t, s, "old-replica-1", "hub-old", []string{api.HubInstanceFeatureAsyncStartV1}, nil)
		require.False(t, srv.launchCommitQuotaAllowedFresh(ctx), "old live replica must force gate=false")

		// ProvisionOnly creates must reserve at create time while gate=false.
		recProv := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
			Name:            "rolling-prov",
			RuntimeBrokerID: broker.ID,
			ProvisionOnly:   true,
		})
		require.Equal(t, http.StatusCreated, recProv.Code, recProv.Body.String())
		var provResp CreateAgentResponse
		require.NoError(t, json.Unmarshal(recProv.Body.Bytes(), &provResp))
		provID := provResp.Agent.ID
		assert.True(t, lcPR2HasActive(t, s, bDef, provID), "gate=false must keep create-time broker reservation")
		assert.True(t, lcPR2HasActive(t, s, pDef, provID), "gate=false must keep create-time project reservation")

		// N2: GatherEnv 202 createUnderClaim run.finish() -> releaseSlotIfIdle() must KEEP both slots while gate=false.
		recEnv := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
			Name:            "rolling-env",
			RuntimeBrokerID: broker.ID,
			GatherEnv:       true,
		})
		require.Equal(t, http.StatusAccepted, recEnv.Code, recEnv.Body.String())
		var envResp map[string]any
		require.NoError(t, json.Unmarshal(recEnv.Body.Bytes(), &envResp))
		envID := envResp["agent"].(map[string]any)["id"].(string)
		assert.True(t, lcPR2HasActive(t, s, bDef, envID), "N2: GatherEnv 202 must keep broker reservation while gate=false")
		assert.True(t, lcPR2HasActive(t, s, pDef, envID), "N2: GatherEnv 202 must keep project reservation while gate=false")

		// Reconcile even at +20m StoreClock must keep both while old replica is live.
		futureNow := time.Now().UTC().Add(20 * time.Minute)
		var clockActive atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnStoreClock: func(hctx context.Context) (time.Time, error) {
					if clockActive.Load() {
						return futureNow, nil
					}
					return inner.StoreClock(hctx)
				},
			}
		})
		fault.Arm()
		clockActive.Store(true)
		srv.ReconcileStaleBrokerQuotaReservations(ctx)
		srv.ReconcileStaleProjectQuotaReservations(ctx)
		assert.True(t, lcPR2HasActive(t, s, bDef, provID), "reconcile must keep created broker slot while gate=false")
		assert.True(t, lcPR2HasActive(t, s, pDef, provID), "reconcile must keep created project slot while gate=false")
		assert.True(t, lcPR2HasActive(t, s, bDef, envID), "reconcile must keep provisioning broker slot while gate=false")
		assert.True(t, lcPR2HasActive(t, s, pDef, envID), "reconcile must keep provisioning project slot while gate=false")

		// Upgrade the replica to advertise launch_commit_quota_v1.
		lcPR2SeedHubInstance(t, s, "old-replica-1", "hub-new", []string{
			api.HubInstanceFeatureAsyncStartV1,
			api.HubInstanceFeatureLaunchCommitQuotaV1,
		}, nil)
		require.True(t, srv.launchCommitQuotaAllowedFresh(ctx), "upgraded replica must flip gate=true")

		// Reconcile at +20m StoreClock now releases the old stale created/provisioning reservations.
		srv.ReconcileStaleBrokerQuotaReservations(ctx)
		srv.ReconcileStaleProjectQuotaReservations(ctx)
		clockActive.Store(false)
		assert.False(t, lcPR2HasActive(t, s, bDef, provID), "reconcile must release stale created broker slot after gate=true")
		assert.False(t, lcPR2HasActive(t, s, pDef, provID), "reconcile must release stale created project slot after gate=true")
		assert.False(t, lcPR2HasActive(t, s, bDef, envID), "reconcile must release stale provisioning broker slot after gate=true")
		assert.False(t, lcPR2HasActive(t, s, pDef, envID), "reconcile must release stale provisioning project slot after gate=true")

		// New ProvisionOnly create now holds 0 reservations.
		recProv2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
			Name:            "steady-prov",
			RuntimeBrokerID: broker.ID,
			ProvisionOnly:   true,
		})
		require.Equal(t, http.StatusCreated, recProv2.Code, recProv2.Body.String())
		var prov2Resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(recProv2.Body.Bytes(), &prov2Resp))
		assert.False(t, lcPR2HasActive(t, s, bDef, prov2Resp.Agent.ID))
		assert.False(t, lcPR2HasActive(t, s, pDef, prov2Resp.Agent.ID))
	})

	t.Run("old replica joining after steady state flips gate false after TTL", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		origNow := launchCommitQuotaGateNow
		t.Cleanup(func() { launchCommitQuotaGateNow = origNow })

		cur := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		launchCommitQuotaGateNow = func() time.Time { return cur }

		lcPR2SeedHubInstance(t, s, "new-1", "hub-new", []string{api.HubInstanceFeatureLaunchCommitQuotaV1}, nil)
		require.True(t, srv.launchCommitQuotaAllowed(ctx))

		// An old replica joins unexpectedly.
		lcPR2SeedHubInstance(t, s, "old-late", "hub-old", []string{api.HubInstanceFeatureAsyncStartV1}, nil)
		// Still within 30s TTL cache: returns cached true.
		cur = cur.Add(launchCommitQuotaGateTTL - time.Second)
		assert.True(t, srv.launchCommitQuotaAllowed(ctx), "within TTL window cached value is served")

		// Once 30s TTL elapses: re-reads registry and flips to false.
		cur = cur.Add(time.Second)
		assert.False(t, srv.launchCommitQuotaAllowed(ctx), "after TTL expiry old joining replica must flip gate=false")
	})

	t.Run("fail closed on read error, unreadable stats, and active registry with zero live rows", func(t *testing.T) {
		srv, _ := testServer(t)
		ctx := context.Background()

		// Read error -> false, and unreadable stats -> false.
		var mode atomic.Int32 // 1 = error, 2 = corrupt stats
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnListHubInstances: func(hctx context.Context, window time.Duration) ([]store.HubInstance, time.Time, error) {
					switch mode.Load() {
					case 1:
						return nil, time.Time{}, errors.New("db unavailable")
					case 2:
						now := time.Now().UTC()
						return []store.HubInstance{{
							ID:       "corrupt-1",
							Label:    "hub-corrupt",
							Version:  "v-test",
							Status:   HealthStatusHealthy,
							LastSeen: now,
							Stats:    []byte("{not-json"),
						}}, now, nil
					default:
						return inner.ListHubInstances(hctx, window)
					}
				},
			}
		})
		fault.Arm()
		mode.Store(1)
		assert.False(t, srv.launchCommitQuotaAllowedFresh(ctx), "ListHubInstances error must fail closed")

		// Unreadable stats -> false.
		mode.Store(2)
		assert.False(t, srv.launchCommitQuotaAllowedFresh(ctx), "unreadable stats must fail closed")

		// Active registry with 0 live rows -> false.
		mode.Store(0)
		srv.mu.Lock()
		srv.hubInstanceRegistryStop = &hubInstanceRegistryStop{}
		srv.mu.Unlock()
		t.Cleanup(func() {
			srv.mu.Lock()
			srv.hubInstanceRegistryStop = nil
			srv.mu.Unlock()
		})
		assert.False(t, srv.launchCommitQuotaAllowedFresh(ctx), "active registry with 0 live rows must fail closed")

		// O1: Startup window before startHubInstanceRegistry runs (scheduler initialized,
		// hubInstanceRegistryStop still nil) with 0 live rows -> must fail closed.
		srv.mu.Lock()
		srv.hubInstanceRegistryStop = nil
		srv.scheduler = NewScheduler(srv.store, nil)
		srv.mu.Unlock()
		t.Cleanup(func() {
			srv.mu.Lock()
			srv.scheduler = nil
			srv.mu.Unlock()
		})
		assert.False(t, srv.launchCommitQuotaAllowedFresh(ctx), "O1: startup window with scheduler active and 0 live rows must fail closed")
	})

	t.Run("error and corrupt stats cache fail-closed for TTL and surface unmarshal error", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		origNow := launchCommitQuotaGateNow
		t.Cleanup(func() { launchCommitQuotaGateNow = origNow })

		cur := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
		launchCommitQuotaGateNow = func() time.Time { return cur }

		lcPR2SeedHubInstance(t, s, "new-1", "hub-new", []string{api.HubInstanceFeatureLaunchCommitQuotaV1}, nil)

		var mode atomic.Int32 // 0 = healthy, 1 = db error, 2 = corrupt stats
		var calls atomic.Int32
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnListHubInstances: func(hctx context.Context, window time.Duration) ([]store.HubInstance, time.Time, error) {
					calls.Add(1)
					switch mode.Load() {
					case 1:
						return nil, time.Time{}, errors.New("db unavailable")
					case 2:
						now := time.Now().UTC()
						return []store.HubInstance{{
							ID:       "corrupt-1",
							Label:    "hub-corrupt",
							Version:  "v-test",
							Status:   HealthStatusHealthy,
							LastSeen: now,
							Stats:    []byte("{not-json"),
						}}, now, nil
					default:
						return inner.ListHubInstances(hctx, window)
					}
				},
			}
		})
		fault.Arm()

		// DB read error must fail closed and cache false for the TTL window.
		mode.Store(1)
		assert.False(t, srv.launchCommitQuotaAllowed(ctx), "ListHubInstances error must fail closed")
		assert.Equal(t, int32(1), calls.Load(), "initial error must query registry once")

		cur = cur.Add(launchCommitQuotaGateTTL - time.Second)
		assert.False(t, srv.launchCommitQuotaAllowed(ctx), "within TTL window cached fail-closed value must be served")
		assert.Equal(t, int32(1), calls.Load(), "cached error must not re-query registry within TTL")

		// Startup/hourly reconcile bypasses cache via launchCommitQuotaAllowedFresh.
		assert.False(t, srv.launchCommitQuotaAllowedFresh(ctx), "fresh check must still fail closed on error")
		assert.Equal(t, int32(2), calls.Load(), "launchCommitQuotaAllowedFresh must bypass TTL cache")

		// After TTL elapses and DB recovers, gate flips back to true.
		mode.Store(0)
		cur = cur.Add(launchCommitQuotaGateTTL)
		assert.True(t, srv.launchCommitQuotaAllowed(ctx), "after TTL expiry healthy registry must recover to true")
		assert.Equal(t, int32(3), calls.Load())

		// Corrupt stats must return a non-nil unmarshal error and cache fail-closed for TTL.
		mode.Store(2)
		allowed, err := srv.computeLaunchCommitQuotaGate(ctx)
		assert.False(t, allowed, "corrupt stats must fail closed")
		require.Error(t, err, "corrupt stats must return unmarshal error for warning log")
		assert.Contains(t, err.Error(), "corrupt-1")

		calls.Store(0)
		cur = cur.Add(launchCommitQuotaGateTTL)
		assert.False(t, srv.launchCommitQuotaAllowed(ctx), "corrupt stats via cached path must fail closed")
		assert.Equal(t, int32(1), calls.Load())

		cur = cur.Add(launchCommitQuotaGateTTL - time.Second)
		assert.False(t, srv.launchCommitQuotaAllowed(ctx), "corrupt stats fail-closed value must remain cached within TTL")
		assert.Equal(t, int32(1), calls.Load(), "cached corrupt-stats failure must not re-query registry within TTL")
	})
}

// TestLaunchCommitQuotaGate_ConcurrentMissesCoalesce verifies that concurrent
// cache misses in launchCommitQuotaAllowed (on cold start and after TTL expiry)
// coalesce into a single ListHubInstances store call via singleflight, while
// preserving fail-closed error caching, leader cancellation isolation, and the
// direct launchCommitQuotaAllowedFresh bypass.
func TestLaunchCommitQuotaGate_ConcurrentMissesCoalesce(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	origNow := launchCommitQuotaGateNow
	t.Cleanup(func() { launchCommitQuotaGateNow = origNow })

	var clockMu sync.Mutex
	cur := time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)
	launchCommitQuotaGateNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		cur = cur.Add(d)
		clockMu.Unlock()
	}

	lcPR2SeedHubInstance(t, s, "new-1", "hub-new", []string{api.HubInstanceFeatureLaunchCommitQuotaV1}, nil)

	var (
		calls   atomic.Int32
		failErr atomic.Bool
		gateMu  sync.Mutex
		entered chan struct{}
		once    *sync.Once
		release chan struct{}
	)
	resetGate := func() {
		gateMu.Lock()
		entered = make(chan struct{})
		once = &sync.Once{}
		release = make(chan struct{})
		gateMu.Unlock()
	}
	getGate := func() (chan struct{}, *sync.Once, chan struct{}) {
		gateMu.Lock()
		defer gateMu.Unlock()
		return entered, once, release
	}

	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListHubInstances: func(hctx context.Context, window time.Duration) ([]store.HubInstance, time.Time, error) {
				calls.Add(1)
				ent, o, rel := getGate()
				if o != nil {
					o.Do(func() { close(ent) })
					select {
					case <-rel:
					case <-hctx.Done():
						return nil, time.Time{}, hctx.Err()
					}
				}
				if failErr.Load() {
					return nil, time.Time{}, errors.New("db unavailable")
				}
				return inner.ListHubInstances(hctx, window)
			},
		}
	})
	fault.Arm()

	runBurst := func(n int) []bool {
		resetGate()
		ent, _, rel := getGate()

		results := make([]bool, n)
		var done sync.WaitGroup
		done.Add(n)

		// Launch leader first and wait until it is inside ListHubInstances so
		// followers deterministically join the in-flight singleflight call.
		go func() {
			defer done.Done()
			results[0] = srv.launchCommitQuotaAllowed(ctx)
		}()
		select {
		case <-ent:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for leader to enter ListHubInstances")
		}

		var followersReady sync.WaitGroup
		followersReady.Add(n - 1)
		for i := 1; i < n; i++ {
			idx := i
			go func() {
				defer done.Done()
				followersReady.Done()
				results[idx] = srv.launchCommitQuotaAllowed(ctx)
			}()
		}
		followersReady.Wait()
		time.Sleep(10 * time.Millisecond)

		close(rel)
		done.Wait()
		return results
	}

	const concurrency = 16

	t.Run("cold start coalesces N concurrent misses into one store call", func(t *testing.T) {
		calls.Store(0)
		failErr.Store(false)
		results := runBurst(concurrency)
		assert.Equal(t, int32(1), calls.Load(), "N concurrent cold-start misses must make 1 ListHubInstances call")
		for i, got := range results {
			assert.True(t, got, "caller %d must receive true", i)
		}
	})

	t.Run("TTL expiry coalesces N concurrent error misses, caches fail-closed, and fresh bypasses cache", func(t *testing.T) {
		advanceClock(launchCommitQuotaGateTTL)
		calls.Store(0)
		failErr.Store(true)
		results := runBurst(concurrency)
		assert.Equal(t, int32(1), calls.Load(), "N concurrent TTL-expiry misses must make 1 ListHubInstances call")
		for i, got := range results {
			assert.False(t, got, "caller %d must fail closed on error", i)
		}

		// Subsequent call within TTL must hit cached fail-closed value without querying store.
		advanceClock(launchCommitQuotaGateTTL - time.Second)
		assert.False(t, srv.launchCommitQuotaAllowed(ctx))
		assert.Equal(t, int32(1), calls.Load(), "cached error must not re-query registry within TTL")

		// Direct launchCommitQuotaAllowedFresh bypasses the TTL cache.
		gateMu.Lock()
		once = nil
		gateMu.Unlock()
		assert.False(t, srv.launchCommitQuotaAllowedFresh(ctx))
		assert.Equal(t, int32(2), calls.Load(), "launchCommitQuotaAllowedFresh must bypass TTL cache")
	})

	t.Run("leader context cancellation does not fail coalesced follower", func(t *testing.T) {
		advanceClock(launchCommitQuotaGateTTL)
		calls.Store(0)
		failErr.Store(false)
		resetGate()
		ent, _, rel := getGate()

		leaderCtx, cancelLeader := context.WithCancel(ctx)
		defer cancelLeader()

		var (
			leaderGot   bool
			followerGot bool
			done        sync.WaitGroup
		)
		done.Add(2)
		go func() {
			defer done.Done()
			leaderGot = srv.launchCommitQuotaAllowed(leaderCtx)
		}()
		select {
		case <-ent:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for leader to enter ListHubInstances")
		}

		var followerReady sync.WaitGroup
		followerReady.Add(1)
		go func() {
			defer done.Done()
			followerReady.Done()
			followerGot = srv.launchCommitQuotaAllowed(ctx)
		}()
		followerReady.Wait()
		time.Sleep(10 * time.Millisecond)

		cancelLeader()
		close(rel)
		done.Wait()

		assert.Equal(t, int32(1), calls.Load(), "leader and follower must share 1 ListHubInstances call")
		assert.True(t, leaderGot, "leader must receive shared healthy result")
		assert.True(t, followerGot, "follower must not fail when leader context cancels")
	})
}

// TestLaunchCommitPR2_F5_BackfillRaceDuringStartClaimLive verifies that
// brokerBackfillHoldsAt NEVER backfills a StartClaimLive row on a non-counted
// phase (preventing Reserve's idempotent short-circuit from bypassing cap=1),
// while StartClaimUnconfirmed and LaunchStateActive ARE backfilled.
func TestLaunchCommitPR2_F5_BackfillRaceDuringStartClaimLive(t *testing.T) {
	for _, phase := range []state.Phase{state.PhaseStopped, state.PhaseCreated, state.PhaseProvisioning} {
		t.Run("StartClaimLive_on_"+string(phase)+"_not_backfilled", func(t *testing.T) {
			srv, s := testServer(t)
			broker, proj := newQuotaTestBrokerAndProject(t, s, "f5-"+string(phase))
			bDef, pDef := lcPR2QuotaSetup(t, s, 1, 1)
			srv.SetDispatcher(&lcPR2Dispatcher{})

			// Fill cap=1 with running Agent A.
			agA := newQuotaTestAgent(t, s, broker, proj, "f5-holder-"+string(phase), state.PhaseRunning)
			lcPR2SeedReservation(t, s, bDef, store.QuotaScopeBroker, broker.ID, agA.ID)
			lcPR2SeedReservation(t, s, pDef, store.QuotaScopeProject, proj.ID, agA.ID)

			// Agent B is in non-counted phase with 0 reservations.
			agB := newQuotaTestAgent(t, s, broker, proj, "f5-contender-"+string(phase), phase)

			var hookFired atomic.Bool
			_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: f,
					OnClaimAgentStart: func(hctx context.Context, agentID, owner string, kind store.StartClaimKind, target string, lease time.Duration) (store.StartClaim, error) {
						claim, err := inner.ClaimAgentStart(hctx, agentID, owner, kind, target, lease)
						if err == nil && agentID == agB.ID && hookFired.CompareAndSwap(false, true) {
							// Fire all three backfill paths right after ClaimAgentStart writes StartClaimLive
							// and BEFORE QuotaService.Reserve runs!
							srv.backfillBrokerReservations(hctx, broker.ID)
							srv.ReconcileStaleBrokerQuotaReservations(hctx)
							srv.ReconcileStaleProjectQuotaReservations(hctx)
						}
						return claim, err
					},
				}
			})
			fault.Arm()

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agB.ID+"/start", nil)
			require.True(t, hookFired.Load(), "ClaimAgentStart hook must have fired")
			require.Equal(t, http.StatusTooManyRequests, rec.Code, "F5: backfill during StartClaimLive must not let start bypass cap=1: %s", rec.Body.String())
			assert.False(t, lcPR2HasActive(t, s, bDef, agB.ID), "F5: Agent B must have 0 broker reservations")
			assert.False(t, lcPR2HasActive(t, s, pDef, agB.ID), "F5: Agent B must have 0 project reservations")
		})
	}

	t.Run("StartClaimUnconfirmed_and_LaunchStateActive_are_backfilled", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		broker, proj := newQuotaTestBrokerAndProject(t, s, "f5-backfill-keep")
		bDef, pDef := lcPR2QuotaSetup(t, s, 5, 5)

		agUnconf := newQuotaTestAgent(t, s, broker, proj, "f5-unconf", state.PhaseStopped)
		claim, err := s.ClaimAgentStart(ctx, agUnconf.ID, "hub-1", store.StartClaimUser, "", time.Minute)
		require.NoError(t, err)
		held, err := s.MarkStartUnconfirmed(ctx, agUnconf.ID, claim.ID, "hub-1", 5*time.Minute)
		require.NoError(t, err)
		require.True(t, held)

		agLaunch := newQuotaTestAgent(t, s, broker, proj, "f5-launch", state.PhaseCreated)
		_, err = s.BeginLaunch(ctx, agLaunch.ID, "create", 5*time.Minute)
		require.NoError(t, err)

		srv.ReconcileStaleBrokerQuotaReservations(ctx)
		srv.ReconcileStaleProjectQuotaReservations(ctx)

		assert.True(t, lcPR2HasActive(t, s, bDef, agUnconf.ID), "StartClaimUnconfirmed must be backfilled on broker")
		assert.True(t, lcPR2HasActive(t, s, pDef, agUnconf.ID), "StartClaimUnconfirmed must be backfilled on project")
		assert.True(t, lcPR2HasActive(t, s, bDef, agLaunch.ID), "LaunchStateActive must be backfilled on broker")
		assert.True(t, lcPR2HasActive(t, s, pDef, agLaunch.ID), "LaunchStateActive must be backfilled on project")
	})
}

// TestLaunchCommitPR2_LegacyRunningCreated30mStoreClock verifies the 30-minute
// fail-closed StoreClock boundary on legacy running+created+zero LastSeen rows:
//   - At 29m59s: reconcile keeps both slots and backfill backfills missing slots.
//   - At 30m00s: reconcile releases both slots WITHOUT mutating agent.Phase,
//     and backfill does not re-insert them.
//   - On StoreClock error: reconcile fails closed and keeps both slots.
func TestLaunchCommitPR2_LegacyRunningCreated30mStoreClock(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	broker, proj := newQuotaTestBrokerAndProject(t, s, "legacy-30m")
	bDef, pDef := lcPR2QuotaSetup(t, s, 5, 5)

	ag := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "legacy-row",
		Name:            "legacy-row",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		ContainerStatus: "created",
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	ag, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	require.True(t, ag.LastSeen.IsZero(), "legacy row must have zero LastSeen")

	lcPR2SeedReservation(t, s, bDef, store.QuotaScopeBroker, broker.ID, ag.ID)
	lcPR2SeedReservation(t, s, pDef, store.QuotaScopeProject, proj.ID, ag.ID)

	var clockMu sync.Mutex
	var clockNow time.Time
	var clockErr error
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnStoreClock: func(context.Context) (time.Time, error) {
				clockMu.Lock()
				defer clockMu.Unlock()
				return clockNow, clockErr
			},
		}
	})
	fault.Arm()

	// StoreClock error -> fail closed (quotaStoreNow returns zero, keep both reservations).
	clockMu.Lock()
	clockErr = errors.New("clock read failed")
	clockMu.Unlock()
	assert.True(t, srv.quotaStoreNow(ctx).IsZero(), "quotaStoreNow must return zero time on StoreClock error (never time.Now)")
	srv.ReconcileStaleBrokerQuotaReservations(ctx)
	srv.ReconcileStaleProjectQuotaReservations(ctx)
	assert.True(t, lcPR2HasActive(t, s, bDef, ag.ID), "StoreClock error must fail closed on broker")
	assert.True(t, lcPR2HasActive(t, s, pDef, ag.ID), "StoreClock error must fail closed on project")

	// At 29m59s -> keep both reservations.
	clockMu.Lock()
	clockErr = nil
	clockNow = ag.Created.Add(legacyRunningCreatedGrace - time.Second)
	clockMu.Unlock()
	srv.ReconcileStaleBrokerQuotaReservations(ctx)
	srv.ReconcileStaleProjectQuotaReservations(ctx)
	assert.True(t, lcPR2HasActive(t, s, bDef, ag.ID), "29m59s legacy row must keep broker slot")
	assert.True(t, lcPR2HasActive(t, s, pDef, ag.ID), "29m59s legacy row must keep project slot")

	// At exactly 30m00s -> release both reservations without mutating Phase, and do not backfill.
	clockMu.Lock()
	clockNow = ag.Created.Add(legacyRunningCreatedGrace)
	clockMu.Unlock()
	srv.ReconcileStaleBrokerQuotaReservations(ctx)
	srv.ReconcileStaleProjectQuotaReservations(ctx)
	assert.False(t, lcPR2HasActive(t, s, bDef, ag.ID), "30m00s legacy row must release broker slot")
	assert.False(t, lcPR2HasActive(t, s, pDef, ag.ID), "30m00s legacy row must release project slot")

	after, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), after.Phase, "reconcile must never mutate agent.Phase")

	// Re-running reconcile must not backfill the expired legacy row.
	srv.ReconcileStaleBrokerQuotaReservations(ctx)
	srv.ReconcileStaleProjectQuotaReservations(ctx)
	assert.False(t, lcPR2HasActive(t, s, bDef, ag.ID), "expired legacy row must not be backfilled on broker")
	assert.False(t, lcPR2HasActive(t, s, pDef, ag.ID), "expired legacy row must not be backfilled on project")
}

// TestLaunchCommitPR2_V2_4c_ReconcileMinReservationAgeUsesStoreClock verifies
// that ReconcileStaleBrokerQuotaReservations and ReconcileStaleProjectQuotaReservations
// compare reconcileMinReservationAge against quotaStoreNow (StoreClock), not time.Since.
func TestLaunchCommitPR2_V2_4c_ReconcileMinReservationAgeUsesStoreClock(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	broker, proj := newQuotaTestBrokerAndProject(t, s, "v2-4c-clock")
	bDef, pDef := lcPR2QuotaSetup(t, s, 5, 5)

	ag := newQuotaTestAgent(t, s, broker, proj, "stopped-idle", state.PhaseStopped)
	bRes := lcPR2SeedReservation(t, s, bDef, store.QuotaScopeBroker, broker.ID, ag.ID)
	pRes := lcPR2SeedReservation(t, s, pDef, store.QuotaScopeProject, proj.ID, ag.ID)
	baseCreated := bRes.CreatedAt
	if pRes.CreatedAt.After(baseCreated) {
		baseCreated = pRes.CreatedAt
	}

	var clockMu sync.Mutex
	var clockNow time.Time
	var clockErr error
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnStoreClock: func(context.Context) (time.Time, error) {
				clockMu.Lock()
				defer clockMu.Unlock()
				return clockNow, clockErr
			},
		}
	})
	fault.Arm()

	// StoreClock error -> fail closed (keep both).
	clockMu.Lock()
	clockErr = errors.New("clock failure")
	clockMu.Unlock()
	srv.ReconcileStaleBrokerQuotaReservations(ctx)
	srv.ReconcileStaleProjectQuotaReservations(ctx)
	assert.True(t, lcPR2HasActive(t, s, bDef, ag.ID))
	assert.True(t, lcPR2HasActive(t, s, pDef, ag.ID))

	// StoreClock at +14m59s -> keep both.
	clockMu.Lock()
	clockErr = nil
	clockNow = baseCreated.Add(reconcileMinReservationAge - time.Second)
	clockMu.Unlock()
	srv.ReconcileStaleBrokerQuotaReservations(ctx)
	srv.ReconcileStaleProjectQuotaReservations(ctx)
	assert.True(t, lcPR2HasActive(t, s, bDef, ag.ID))
	assert.True(t, lcPR2HasActive(t, s, pDef, ag.ID))

	// StoreClock at +15m00s (even though wall clock is ~0s) -> release both!
	clockMu.Lock()
	clockNow = baseCreated.Add(reconcileMinReservationAge)
	clockMu.Unlock()
	srv.ReconcileStaleBrokerQuotaReservations(ctx)
	srv.ReconcileStaleProjectQuotaReservations(ctx)
	assert.False(t, lcPR2HasActive(t, s, bDef, ag.ID), "V2-4c: StoreClock >= 15m must release broker slot even when wall clock is <15m")
	assert.False(t, lcPR2HasActive(t, s, pDef, ag.ID), "V2-4c: StoreClock >= 15m must release project slot even when wall clock is <15m")
}

// TestLaunchCommitPR2_CreateUnderClaimNotCountedPhaseHeartbeatRace verifies
// PR 1 handoff L1 (retiring Exception 3): when launchCommitQuotaAllowed()==true,
// submitAgentEnv reserves inside createUnderClaim (brokerReserved=true,
// projectReserved=true); if a PhaseRunning heartbeat lands before rollbackQuota
// runs on a definite dispatch error, NotCountedPhase: true on the locked row
// keeps both reservations active.
func TestLaunchCommitPR2_CreateUnderClaimNotCountedPhaseHeartbeatRace(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	broker, proj := newQuotaTestBrokerAndProject(t, s, "l1-hb-race")
	bDef, pDef := lcPR2QuotaSetup(t, s, 1, 1)

	ag := newQuotaTestAgent(t, s, broker, proj, "l1-agent", state.PhaseProvisioning)
	srv.SetDispatcher(&lcPR2Dispatcher{
		onFinalize: func(dctx context.Context, a *store.Agent, _ map[string]string) (*CreateDispatchResult, error) {
			// Simulate an out-of-band PhaseRunning heartbeat landing on the DB row
			// right before dispatch returns a definite (confirmed-not-acted-on) error.
			require.NoError(t, s.UpdateAgentStatus(dctx, a.ID, store.AgentStatusUpdate{
				Phase: string(state.PhaseRunning),
			}))
			return nil, &brokerStatusError{StatusCode: http.StatusBadRequest, Body: "bad request"}
		},
	})

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+ag.ID+"/env", SubmitEnvRequest{
		Env: map[string]string{"KEY": "val"},
	})
	require.NotEqual(t, http.StatusOK, rec.Code)

	// Because the locked DB row is PhaseRunning, createUnderClaim's rollbackQuota
	// (NotCountedPhase: true) MUST NOT release either reservation.
	assert.True(t, lcPR2HasActive(t, s, bDef, ag.ID), "L1: NotCountedPhase must protect PhaseRunning broker slot in createUnderClaim rollbackQuota")
	assert.True(t, lcPR2HasActive(t, s, pDef, ag.ID), "L1: NotCountedPhase must protect PhaseRunning project slot in createUnderClaim rollbackQuota")
	_ = ctx
}

// TestLaunchCommitPR2_ReconcileRacingLaunchKeepsSlot verifies that if a
// concurrent POST /start claims an idle created agent between reconcile's
// initial read and ReleaseReservationIfAgent, reconcile refuses to release
// the reservation and the launch keeps its slot.
func TestLaunchCommitPR2_ReconcileRacingLaunchKeepsSlot(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	broker, proj := newQuotaTestBrokerAndProject(t, s, "reconcile-race")
	bDef, pDef := lcPR2QuotaSetup(t, s, 1, 1)
	srv.SetDispatcher(&lcPR2Dispatcher{})

	ag := newQuotaTestAgent(t, s, broker, proj, "race-created", state.PhaseCreated)
	bRes := lcPR2SeedReservation(t, s, bDef, store.QuotaScopeBroker, broker.ID, ag.ID)
	lcPR2SeedReservation(t, s, pDef, store.QuotaScopeProject, proj.ID, ag.ID)

	var raceInjected atomic.Bool
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnStoreClock: func(context.Context) (time.Time, error) {
				return bRes.CreatedAt.Add(reconcileMinReservationAge + time.Minute), nil
			},
			OnReleaseReservationIfAgent: func(hctx context.Context, limitDefID, agentID string, cond store.AgentReleaseCond) (bool, error) {
				if agentID == ag.ID && raceInjected.CompareAndSwap(false, true) {
					// Concurrent start takes a live start claim before reconcile's release runs.
					_, cerr := inner.ClaimAgentStart(hctx, ag.ID, "hub-racer", store.StartClaimUser, "", time.Minute)
					require.NoError(t, cerr)
				}
				return inner.ReleaseReservationIfAgent(hctx, limitDefID, agentID, cond)
			},
		}
	})
	fault.Arm()

	srv.ReconcileStaleBrokerQuotaReservations(ctx)
	srv.ReconcileStaleProjectQuotaReservations(ctx)
	require.True(t, raceInjected.Load(), "race hook must have fired")

	assert.True(t, lcPR2HasActive(t, s, bDef, ag.ID), "reconcile racing a live start claim must keep broker slot")
	assert.True(t, lcPR2HasActive(t, s, pDef, ag.ID), "reconcile racing a live start claim must keep project slot")
}

// TestLaunchCommitPR2_V2_4b_PreClaimRollbackExpiredLegacy verifies V2-4(b):
// beginStartDispatch Path A and reserveReincarnationCapacity pass
// LegacyRunningGrace and CountPreDispatch on conditional rollbacks.
func TestLaunchCommitPR2_V2_4b_PreClaimRollbackExpiredLegacy(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	broker, proj := newQuotaTestBrokerAndProject(t, s, "v2-4b-legacy")
	bDef, pDef := lcPR2QuotaSetup(t, s, 5, 1)

	// Fill project cap=1 with another running agent so project reserve fails.
	holder := newQuotaTestAgent(t, s, broker, proj, "v2-4b-holder", state.PhaseRunning)
	lcPR2SeedReservation(t, s, pDef, store.QuotaScopeProject, proj.ID, holder.ID)

	// Seed an expired (>30m) legacy running+created+zero LastSeen row (no reservations).
	ag := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "v2-4b-legacy",
		Name:            "v2-4b-legacy",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		ContainerStatus: "created",
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	ag, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)

	// Capture the AgentReleaseCond passed by beginStartDispatch Path A and
	// evaluate it at Created+30m (simulating an expired legacy row).
	var capturedCond store.AgentReleaseCond
	var sawRelease atomic.Bool
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnReleaseReservationIfAgent: func(hctx context.Context, limitDefID, agentID string, cond store.AgentReleaseCond) (bool, error) {
				if agentID == ag.ID {
					capturedCond = cond
					sawRelease.Store(true)
					cond.Now = ag.Created.Add(legacyRunningCreatedGrace)
				}
				return inner.ReleaseReservationIfAgent(hctx, limitDefID, agentID, cond)
			},
		}
	})
	fault.Arm()

	// Pre-claim beginStartDispatch reserves broker slot, fails project cap=1,
	// and rolls back broker slot via Path A.
	_, err = srv.beginStartDispatch(ctx, ag)
	require.Error(t, err)
	require.True(t, sawRelease.Load(), "Path A conditional rollback must run")
	assert.Equal(t, legacyRunningCreatedGrace, capturedCond.LegacyRunningGrace, "V2-4b: beginStartDispatch Path A must pass LegacyRunningGrace")
	assert.False(t, capturedCond.CountPreDispatch, "V2-4b: steady-state CountPreDispatch must be false")
	assert.False(t, lcPR2HasActive(t, s, bDef, ag.ID), "V2-4b: expired legacy row's newly created broker slot must be released immediately")

	// Also verify reserveReincarnationCapacity passes LegacyRunningGrace.
	sawRelease.Store(false)
	capturedCond = store.AgentReleaseCond{}
	_, err = srv.reserveReincarnationCapacity(ctx, ag, nil)
	require.Error(t, err)
	require.True(t, sawRelease.Load(), "reserveReincarnationCapacity conditional rollback must run")
	assert.Equal(t, legacyRunningCreatedGrace, capturedCond.LegacyRunningGrace, "V2-4b: reserveReincarnationCapacity must pass LegacyRunningGrace")
	assert.False(t, lcPR2HasActive(t, s, bDef, ag.ID), "V2-4b: reserveReincarnationCapacity must release expired legacy broker slot immediately")
}

// TestLaunchCommitPR2_R1_StartDispatchRollbackPreservesLegacyLastSeen verifies
// Round 1 code review finding R1: beginStartDispatch's provisional PhaseStarting
// write and startDispatch.rollback's Restore write both set PreserveLastSeen: true
// so a failed start/restart on an expired (>=30m) legacy Phase=running +
// ContainerStatus="created" + zero LastSeen row keeps LastSeen zero and releases
// both broker and project reservations immediately (while at 29m59s both remain held).
func TestLaunchCommitPR2_R1_StartDispatchRollbackPreservesLegacyLastSeen(t *testing.T) {
	for _, tc := range []struct {
		name        string
		age         time.Duration
		wantHeld    bool
		description string
	}{
		{
			name:        "29m59s keeps both reservations",
			age:         legacyRunningCreatedGrace - time.Second,
			wantHeld:    true,
			description: "legacy row within 30m grace must keep broker and project slots on rollback",
		},
		{
			name:        "30m00s releases both reservations immediately",
			age:         legacyRunningCreatedGrace,
			wantHeld:    false,
			description: "expired legacy row at 30m00s must release broker and project slots immediately on rollback",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, s := testServer(t)
			ctx := context.Background()
			broker, proj := newQuotaTestBrokerAndProject(t, s, "r1-preserve-ls")
			bDef, pDef := lcPR2QuotaSetup(t, s, 5, 5)

			ag := &store.Agent{
				ID:              uuid.NewString(),
				Slug:            "r1-legacy",
				Name:            "r1-legacy",
				ProjectID:       proj.ID,
				RuntimeBrokerID: broker.ID,
				Phase:           string(state.PhaseRunning),
				ContainerStatus: "created",
			}
			require.NoError(t, s.CreateAgent(ctx, ag))
			ag, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			require.True(t, ag.LastSeen.IsZero())

			evalNow := ag.Created.Add(tc.age)
			_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: f,
					OnStoreClock: func(context.Context) (time.Time, error) {
						return evalNow, nil
					},
					OnReleaseReservationIfAgent: func(hctx context.Context, limitDefID, agentID string, cond store.AgentReleaseCond) (bool, error) {
						if agentID == ag.ID {
							cond.Now = evalNow
						}
						return inner.ReleaseReservationIfAgent(hctx, limitDefID, agentID, cond)
					},
				}
			})
			fault.Arm()

			// Step 1: beginStartDispatch reserves both slots and writes PhaseStarting
			// with PreserveLastSeen: true.
			sd, err := srv.beginStartDispatch(ctx, ag)
			require.NoError(t, err)
			require.True(t, sd.wroteStarting(), "legacy running+created+zero LastSeen must write PhaseStarting")
			require.True(t, lcPR2HasActive(t, s, bDef, ag.ID))
			require.True(t, lcPR2HasActive(t, s, pDef, ag.ID))

			mid, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.True(t, mid.LastSeen.IsZero(), "R1: beginStartDispatch PhaseStarting write must preserve zero LastSeen")

			// Step 2: startDispatch.rollback restores PhaseRunning with PreserveLastSeen: true
			// and evaluates LegacyRunningGrace on the locked DB row.
			sd.rollback(ctx)

			after, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseRunning), after.Phase)
			assert.True(t, after.LastSeen.IsZero(), "R1: startDispatch.rollback Restore write must preserve zero LastSeen")
			assert.Equal(t, tc.wantHeld, lcPR2HasActive(t, s, bDef, ag.ID), tc.description+" (broker)")
			assert.Equal(t, tc.wantHeld, lcPR2HasActive(t, s, pDef, ag.ID), tc.description+" (project)")
		})
	}
}

// TestLaunchCommitPR2_L1_StopClaimRollbackPreservesLegacyLastSeen verifies
// Round 2 L1: claimStopStopping and rollbackStopStopping (agent_delete_guards.go)
// both set PreserveLastSeen: true so a failed POST /stop leg on an expired
// (>=30m) legacy Phase=running + ContainerStatus="created" + zero LastSeen row
// preserves zero LastSeen and allows LegacyRunningGrace to reclaim both broker
// and project slots at 30m00s (while keeping them at 29m59s).
func TestLaunchCommitPR2_L1_StopClaimRollbackPreservesLegacyLastSeen(t *testing.T) {
	for _, tc := range []struct {
		name     string
		age      time.Duration
		wantHeld bool
	}{
		{name: "29m59s keeps both reservations", age: legacyRunningCreatedGrace - time.Second, wantHeld: true},
		{name: "30m00s releases both reservations", age: legacyRunningCreatedGrace, wantHeld: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, s := testServer(t)
			ctx := context.Background()
			broker, proj := newQuotaTestBrokerAndProject(t, s, "l1-stop-ls")
			bDef, pDef := lcPR2QuotaSetup(t, s, 5, 5)

			ag := &store.Agent{
				ID:              uuid.NewString(),
				Slug:            "l1-stop-legacy",
				Name:            "l1-stop-legacy",
				ProjectID:       proj.ID,
				RuntimeBrokerID: broker.ID,
				Phase:           string(state.PhaseRunning),
				ContainerStatus: "created",
				RunID:           "run-legacy-stop",
			}
			require.NoError(t, s.CreateAgent(ctx, ag))
			ag, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			require.True(t, ag.LastSeen.IsZero())

			lcPR2SeedReservation(t, s, bDef, store.QuotaScopeBroker, broker.ID, ag.ID)
			lcPR2SeedReservation(t, s, pDef, store.QuotaScopeProject, proj.ID, ag.ID)

			evalNow := ag.Created.Add(tc.age)
			_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: f,
					OnStoreClock: func(context.Context) (time.Time, error) {
						return evalNow, nil
					},
				}
			})
			fault.Arm()

			// Step 1: claimStopStopping moves row to PhaseStopping with PreserveLastSeen: true.
			priorPhase, claimed := srv.claimStopStopping(ctx, ag, ag.RunID)
			require.True(t, claimed, "claimStopStopping must claim running legacy row")
			require.Equal(t, string(state.PhaseRunning), priorPhase)

			mid, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseStopping), mid.Phase)
			assert.True(t, mid.LastSeen.IsZero(), "L1: claimStopStopping must preserve zero LastSeen")

			// Step 2: rollbackStopStopping restores PhaseRunning with PreserveLastSeen: true.
			srv.rollbackStopStopping(ctx, ag.ID, priorPhase, ag.RunID)

			after, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseRunning), after.Phase)
			assert.True(t, after.LastSeen.IsZero(), "L1: rollbackStopStopping must preserve zero LastSeen")

			// Step 3: reconcile evaluates LegacyRunningGrace at evalNow (29m59s vs 30m00s).
			srv.ReconcileStaleBrokerQuotaReservations(ctx)
			srv.ReconcileStaleProjectQuotaReservations(ctx)
			assert.Equal(t, tc.wantHeld, lcPR2HasActive(t, s, bDef, ag.ID), "broker slot after failed stop leg")
			assert.Equal(t, tc.wantHeld, lcPR2HasActive(t, s, pDef, ag.ID), "project slot after failed stop leg")
		})
	}
}
