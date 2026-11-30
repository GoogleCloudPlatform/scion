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
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeSuspend_AuthenticatedClientPostsSuspendRoute(t *testing.T) {
	ctx := context.Background()
	s := createTestStore(t)
	brokerID := tid("auth-suspend-broker")
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:      brokerID,
		Name:    "auth-suspend-broker",
		Slug:    "auth-suspend-broker",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}))
	require.NoError(t, s.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: []byte("test-secret-key-32-bytes-long!!!"),
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		Status:    store.BrokerSecretStatusActive,
		CreatedAt: time.Now(),
	}))

	var gotPath, gotQuery string
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		gotQuery = r.URL.RawQuery
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"suspendMode":"native"}`))
	}))
	t.Cleanup(srv.Close)

	got, err := NewAuthenticatedBrokerClient(s, false).SuspendAgent(ctx, brokerID, srv.URL, "a1", "p1", "run-1")
	require.NoError(t, err)
	assert.Equal(t, suspendModeNative, got.Mode)
	assert.Equal(t, "POST /api/v1/agents/a1/suspend", gotPath)
	q, err := url.ParseQuery(gotQuery)
	require.NoError(t, err)
	assert.Equal(t, "p1", q.Get("projectId"))
	assert.Equal(t, "run-1", q.Get("runId"))
	assert.Equal(t, brokerID, gotHeaders.Get(apiclient.HeaderBrokerID))
	assert.NotEmpty(t, gotHeaders.Get(apiclient.HeaderSignature))
}

func TestNativeSuspend_HybridRoutesLikeStop(t *testing.T) {
	ctx := context.Background()

	t.Run("local socket uses the control channel", func(t *testing.T) {
		tunnel := &mockControlChannelTunnel{connected: true, body: []byte(`{"suspendMode":"native"}`)}
		c := &HybridBrokerClient{
			controlChannel: &ControlChannelBrokerClient{manager: tunnel, signer: &mockBrokerSigner{}},
			httpClient:     &fakeHTTPClient{},
		}
		got, err := c.SuspendAgent(ctx, "broker-1", "http://127.0.0.1:1", "a1", "p1", "")
		require.NoError(t, err)
		assert.Equal(t, suspendModeNative, got.Mode)
		require.NotNil(t, tunnel.lastRequest)
		assert.Equal(t, "/api/v1/agents/a1/suspend", tunnel.lastRequest.Path)
	})

	t.Run("endpoint uses HTTP", func(t *testing.T) {
		b := newSuspendRecordingBroker(t, `{"suspendMode":"native"}`)
		tunnel := &mockControlChannelTunnel{}
		c := &HybridBrokerClient{
			controlChannel: &ControlChannelBrokerClient{manager: tunnel},
			httpClient:     NewHTTPRuntimeBrokerClient(),
		}
		got, err := c.SuspendAgent(ctx, "broker-1", b.server.URL, "a1", "p1", "")
		require.NoError(t, err)
		assert.Equal(t, suspendModeNative, got.Mode)
		assert.Equal(t, []string{"POST /api/v1/agents/a1/suspend"}, b.lifecycleCalls())
		assert.Zero(t, tunnel.calls, "nothing goes through the control channel")
	})

	t.Run("HTTP client without suspend stops", func(t *testing.T) {
		httpClient := &fakeHTTPClient{}
		c := &HybridBrokerClient{
			controlChannel: &ControlChannelBrokerClient{manager: &mockControlChannelTunnel{}},
			httpClient:     httpClient,
		}
		got, err := c.SuspendAgent(ctx, "broker-1", "http://127.0.0.1:1", "a1", "p1", "")
		require.NoError(t, err)
		assert.Equal(t, suspendModeStop, got.Mode)
		assert.True(t, httpClient.stopAgentCalled)
	})

	t.Run("alive owner elsewhere is deferred", func(t *testing.T) {
		c := &HybridBrokerClient{
			controlChannel: &ControlChannelBrokerClient{manager: &mockControlChannelTunnel{}},
			httpClient:     &fakeHTTPClient{},
		}
		c.SetAffinityLookup(func(context.Context, string) (string, bool) { return "hub-b", true })
		_, err := c.SuspendAgent(ctx, "broker-1", "http://127.0.0.1:1", "a1", "p1", "")
		assert.ErrorIs(t, err, ErrLifecycleDeferred)
	})

	t.Run("undeliverable is deferred", func(t *testing.T) {
		c := &HybridBrokerClient{
			controlChannel: &ControlChannelBrokerClient{manager: &mockControlChannelTunnel{}},
			httpClient:     &fakeHTTPClient{},
		}
		_, err := c.SuspendAgent(ctx, "broker-1", "", "a1", "p1", "")
		assert.ErrorIs(t, err, ErrLifecycleDeferred)
	})
}

// nativeSuspendFixture is a hub with an HTTP dispatcher whose broker is a
// suspendRecordingBroker, and a running agent on that broker.
type nativeSuspendFixture struct {
	srv    *Server
	store  store.Store
	broker *suspendRecordingBroker
	agent  *store.Agent
}

func newNativeSuspendFixture(t *testing.T, suffix string, nativeOn bool) *nativeSuspendFixture {
	t.Helper()
	ctx := context.Background()
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.NativeSuspend: nativeOn})
	b := newSuspendRecordingBroker(t, `{"suspendMode":"native"}`)
	_, rb, agent := setupOnlineBrokerAgent(t, s, suffix)
	rb.Endpoint = b.server.URL
	require.NoError(t, s.UpdateRuntimeBroker(ctx, rb))
	_, err := s.SetAgentRunID(ctx, agent.ID, "run-"+suffix, nil)
	require.NoError(t, err)
	srv.SetDispatcher(NewHTTPAgentDispatcherWithClient(s, NewHTTPRuntimeBrokerClient(), false, nil))
	agent, err = s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	return &nativeSuspendFixture{srv: srv, store: s, broker: b, agent: agent}
}

func TestNativeSuspend_UserSuspendDispatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		nativeOn bool
		want     string
	}{
		{"experiment on dispatches suspend", true, "/suspend"},
		{"experiment off dispatches stop", false, "/stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeSuspendFixture(t, "user-"+map[bool]string{true: "on", false: "off"}[tc.nativeOn], tc.nativeOn)
			require.NoError(t, f.srv.suspendAgent(context.Background(), f.agent))
			assert.Equal(t, []string{"POST /api/v1/agents/" + f.agent.Slug + tc.want}, f.broker.lifecycleCalls())
			assert.Equal(t, f.agent.RunID, f.broker.lastQuery().Get("runId"), "the dispatch is scoped to the agent's run")
			got, err := f.store.GetAgent(context.Background(), f.agent.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseSuspended), got.Phase)
		})
	}
}

func TestNativeSuspend_AutoSuspendDispatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		nativeOn bool
		want     string
	}{
		{"experiment on dispatches suspend", true, "/suspend"},
		{"experiment off dispatches stop", false, "/stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newNativeSuspendFixture(t, "auto-"+map[bool]string{true: "on", false: "off"}[tc.nativeOn], tc.nativeOn)
			_, err := f.store.SetRunIntent(ctx, f.agent.ID, store.RunIntentRunning)
			require.NoError(t, err)
			markAgentStalled(t, f.store, f.agent.ID)
			loaded, err := f.store.GetAgent(ctx, f.agent.ID)
			require.NoError(t, err)

			f.srv.autoSuspendStalledAgents(ctx, []store.Agent{*loaded})

			assert.Equal(t, []string{"POST /api/v1/agents/" + f.agent.Slug + tc.want}, f.broker.lifecycleCalls())
			got, err := f.store.GetAgent(ctx, f.agent.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseSuspended), got.Phase)
		})
	}
}

// stopCountingDispatcher is a dispatcher without DispatchAgentSuspend that
// counts its stop dispatches.
type stopCountingDispatcher struct {
	createAgentDispatcher
	stops int
}

func (d *stopCountingDispatcher) DispatchAgentStop(context.Context, *store.Agent) error {
	d.stops++
	return nil
}

func TestNativeSuspend_DispatcherWithoutSuspendStops(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{experiments.NativeSuspend: true})
	d := &stopCountingDispatcher{}
	assert.Nil(t, srv.suspendDispatcher(d))
	_, _, agent := setupOnlineBrokerAgent(t, s, "no-suspend")
	srv.SetDispatcher(d)
	require.NoError(t, srv.suspendAgent(ctx, agent))
	assert.Equal(t, 1, d.stops)
}

// failingSuspendClient is a broker client whose suspend fails.
type failingSuspendClient struct {
	fakeHTTPClient
	err error
}

func (c *failingSuspendClient) SuspendAgent(context.Context, string, string, string, string, string) (SuspendOutcome, error) {
	return SuspendOutcome{Mode: suspendModeNative}, c.err
}

func TestNativeSuspend_DispatchErrorReportsStop(t *testing.T) {
	ctx := context.Background()
	_, s := testServer(t)
	_, _, agent := setupOnlineBrokerAgent(t, s, "suspend-err")
	boom := errors.New("boom")
	d := NewHTTPAgentDispatcherWithClient(s, &failingSuspendClient{err: boom}, false, nil)
	got, err := d.DispatchAgentSuspend(ctx, agent)
	require.ErrorIs(t, err, boom)
	assert.Equal(t, suspendModeStop, got.Mode, "a failed suspend never reports a native suspend")
}

// TestNativeSuspend_PostSuspendForceHeartbeatNeverTriggersIntentStopBackstop
// covers the post-suspend complete-inventory heartbeat matrix across
// heartbeatObservedState and stopAgentsRunningWithIntentStopped:
//   - (a) hbPhase="suspended" with hub.native_suspend=true: ObservedPresentTerminal
//     skips the suspended agent with zero extra dispatches;
//   - (b) hbPhase="running" with hub.native_suspend=true (e.g. a racing
//     heartbeat or auto-resumed Substrate actor): stopForStoppedIntent
//     dispatches /suspend (never /stop) to re-suspend without deleting;
//   - (c) hbPhase="running" with hub.native_suspend=false: stopForStoppedIntent
//     continues to dispatch /stop, preserving non-native runtime behavior.
func TestNativeSuspend_PostSuspendForceHeartbeatNeverTriggersIntentStopBackstop(t *testing.T) {
	for _, tc := range []struct {
		name              string
		suffix            string
		nativeOn          bool
		hbPhase           string
		wantInitialSuffix string
		wantBackstopAgent string // "", "/suspend", or "/stop"
	}{
		{
			name:              "hbPhase=suspended with native_suspend=true dispatches nothing extra",
			suffix:            "hb-susp-on",
			nativeOn:          true,
			hbPhase:           string(state.PhaseSuspended),
			wantInitialSuffix: "/suspend",
			wantBackstopAgent: "",
		},
		{
			name:              "hbPhase=running with native_suspend=true re-suspends without stopping",
			suffix:            "hb-run-on",
			nativeOn:          true,
			hbPhase:           string(state.PhaseRunning),
			wantInitialSuffix: "/suspend",
			wantBackstopAgent: "/suspend",
		},
		{
			name:              "hbPhase=running with native_suspend=false dispatches stop",
			suffix:            "hb-run-off",
			nativeOn:          false,
			hbPhase:           string(state.PhaseRunning),
			wantInitialSuffix: "/stop",
			wantBackstopAgent: "/stop",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newNativeSuspendFixture(t, tc.suffix, tc.nativeOn)

			// Seed a fresh online LastHeartbeat on the broker so complete-inventory
			// reconciliation (inventoryAllowsReconcile) is active immediately.
			rb, err := f.store.GetRuntimeBroker(ctx, f.agent.RuntimeBrokerID)
			require.NoError(t, err)
			rb.Status = store.BrokerStatusOnline
			rb.LastHeartbeat = time.Now()
			require.NoError(t, f.store.UpdateRuntimeBroker(ctx, rb))

			// Positive-control sibling agent on the same project/broker: Phase=stopped
			// with RunIntent=stopped, reported as running in the heartbeat so we prove
			// stopAgentsRunningWithIntentStopped actively runs on this heartbeat.
			controlAgent := &store.Agent{
				ID:              tid("ctrl-" + tc.suffix),
				Slug:            "ctrl-" + tc.suffix,
				Name:            "ctrl-" + tc.suffix,
				ProjectID:       f.agent.ProjectID,
				RuntimeBrokerID: f.agent.RuntimeBrokerID,
				Phase:           string(state.PhaseStopped),
				ContainerStatus: "stopped",
				RunID:           "run-ctrl-" + tc.suffix,
				Created:         time.Now(),
				Updated:         time.Now(),
			}
			require.NoError(t, f.store.CreateAgent(ctx, controlAgent))
			_, err = f.store.SetRunIntent(ctx, controlAgent.ID, store.RunIntentStopped)
			require.NoError(t, err)

			// Suspend f.agent -> commits Phase="suspended", RunIntent="stopped".
			require.NoError(t, f.srv.suspendAgent(ctx, f.agent))
			wantInitialCall := "POST /api/v1/agents/" + f.agent.Slug + tc.wantInitialSuffix
			require.Equal(t, []string{wantInitialCall}, f.broker.lifecycleCalls())

			suspendedRow, err := f.store.GetAgent(ctx, f.agent.ID)
			require.NoError(t, err)
			require.Equal(t, string(state.PhaseSuspended), suspendedRow.Phase)
			require.Equal(t, store.RunIntentStopped, suspendedRow.RunIntent)

			// Broker sends forceHeartbeatAll("suspend", id) with complete inventory.
			hb := brokerHeartbeatRequest{
				Status:    store.BrokerStatusOnline,
				Inventory: completeInventory("substrate"),
				Projects: []brokerProjectHeartbeat{{
					ProjectID: f.agent.ProjectID,
					Agents: []brokerAgentHeartbeat{
						{
							Slug:            f.agent.Slug,
							AgentID:         f.agent.ID,
							RunID:           f.agent.RunID,
							Phase:           tc.hbPhase,
							ContainerStatus: "",
							RuntimeTarget:   "substrate",
						},
						{
							Slug:            controlAgent.Slug,
							AgentID:         controlAgent.ID,
							RunID:           controlAgent.RunID,
							Phase:           string(state.PhaseRunning),
							ContainerStatus: "running",
							RuntimeTarget:   "substrate",
						},
					},
				}},
			}
			rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/runtime-brokers/"+f.agent.RuntimeBrokerID+"/heartbeat", hb)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			wantBackstop := []string{"POST /api/v1/agents/" + controlAgent.Slug + "/stop"}
			if tc.wantBackstopAgent != "" {
				wantBackstop = append(wantBackstop, "POST /api/v1/agents/"+f.agent.Slug+tc.wantBackstopAgent)
			}
			wantTotal := 1 + len(wantBackstop)

			require.Eventually(t, func() bool {
				return len(f.broker.lifecycleCalls()) >= wantTotal
			}, 5*time.Second, 10*time.Millisecond, "expected %d total lifecycle calls; got %v", wantTotal, f.broker.lifecycleCalls())
			time.Sleep(100 * time.Millisecond)

			calls := f.broker.lifecycleCalls()
			require.Len(t, calls, wantTotal, "unexpected extra lifecycle calls: %v", calls)
			assert.Equal(t, wantInitialCall, calls[0])
			assert.ElementsMatch(t, wantBackstop, calls[1:])

			afterHB, err := f.store.GetAgent(ctx, f.agent.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseSuspended), afterHB.Phase)
		})
	}
}

// TestNativeSuspend_IdleAutoSuspend_CrossReplicaHeartbeatAndRecovery verifies
// Hub idle auto-suspend commit, recovery, and credential revocation when broker
// heartbeats report Phase="suspended":
//   - (a) HA multi-replica race: Replica A claims idle auto-suspend and
//     dispatches /suspend, while forceHeartbeatAll("suspend") lands on
//     Replica B (where lifecycleOps.active is false) with Phase="suspended"
//     BEFORE Replica A calls recordIdleSuspendCommit; Replica A's commit must
//     succeed, set SuspendReason="idle", revoke Hub credentials, and clear
//     IdleSuspendClaimUntil.
//   - (b) Unknown-outcome idle auto-suspend (502/timeout after broker
//     checkpoint) followed by a Phase="suspended" heartbeat and expired claim:
//     both recoverIdleSuspendClaims (sweep) and waitForIdleSuspendToSettle /
//     recoverExpiredIdleClaimOnDemand must commit SuspendReason="idle", revoke
//     Hub credentials, and clear IdleSuspendClaimUntil.
//   - (c) Unplanned out-of-band runtime suspension (Phase="suspended"
//     heartbeat with no Hub stop/suspend or idle claim): Hub credentials are
//     revoked so a checkpointed guest does not retain live credentials.
func TestNativeSuspend_IdleAutoSuspend_CrossReplicaHeartbeatAndRecovery(t *testing.T) {
	ctx := context.Background()
	srvA, s := testServer(t)
	setExperimentOverrides(t, srvA, map[string]bool{
		experiments.NativeSuspend: true,
		experiments.IdleSuspend:   true,
	})
	srvA.mu.Lock()
	srvA.config.AutoSuspendIdle = true
	srvA.config.IdleSuspendAfter = MinIdleSuspendAfter
	srvA.mu.Unlock()

	srvB, err := newTestHubServer(t, testServerConfig(), s)
	require.NoError(t, err)
	srvB.SetHubID("test-hub-id-b")
	waitUserScopedDataSweep(t, srvB)
	setExperimentOverrides(t, srvB, map[string]bool{
		experiments.NativeSuspend: true,
		experiments.IdleSuspend:   true,
	})

	postSuspendedHB := func(t *testing.T, targetSrv *Server, a *store.Agent) {
		t.Helper()
		hb := brokerHeartbeatRequest{
			Status: store.BrokerStatusOnline,
			Projects: []brokerProjectHeartbeat{{
				ProjectID: a.ProjectID,
				Agents: []brokerAgentHeartbeat{{
					Slug:            a.Slug,
					AgentID:         a.ID,
					RunID:           a.RunID,
					Phase:           string(state.PhaseSuspended),
					ContainerStatus: "suspended",
					RuntimeTarget:   "substrate",
				}},
			}},
		}
		rec := doRequest(t, targetSrv, http.MethodPost, "/api/v1/runtime-brokers/"+a.RuntimeBrokerID+"/heartbeat", hb)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	mintLiveCred := func(t *testing.T, a *store.Agent, suffix string) string {
		t.Helper()
		credID := tid("cred-" + suffix)
		now := time.Now().UTC()
		require.NoError(t, s.CreateAgentCredential(ctx, &store.AgentCredential{
			ID:           credID,
			AgentID:      a.ID,
			ProjectID:    a.ProjectID,
			TokenJTIHash: "jti-hash-" + suffix,
			RunID:        a.RunID,
			IssuedAt:     now,
			ExpiresAt:    now.Add(time.Hour),
		}))
		return credID
	}

	assertCredRevoked := func(t *testing.T, credID string) {
		t.Helper()
		cred, err := s.GetAgentCredentialByID(ctx, credID)
		require.NoError(t, err)
		assert.NotNil(t, cred.RevokedAt, "Hub credential %s must be revoked", credID)
	}

	seedIdleAgent := func(t *testing.T, suffix string) *store.Agent {
		t.Helper()
		proj, rb, a := setupOnlineBrokerAgent(t, s, suffix)
		require.NoError(t, s.UpdateRuntimeBrokerHeartbeat(ctx, rb.ID, store.BrokerStatusOnline))
		if err := s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: proj.ID, BrokerID: rb.ID, BrokerName: rb.Name, Status: store.BrokerStatusOnline,
		}); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			require.NoError(t, err)
		}
		_, err := s.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
		require.NoError(t, err)
		_, err = s.SetAgentRunID(ctx, a.ID, "run-"+suffix, nil)
		require.NoError(t, err)
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:        string(state.PhaseRunning),
			Activity:     string(state.ActivityIdle),
			Heartbeat:    true,
			ReportSource: store.StatusReportSourceRuntime,
			ReportRunID:  "run-" + suffix,
		}))
		loaded, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		return loaded
	}

	t.Run("HA race: Phase=suspended heartbeat on Replica B before Replica A commits", func(t *testing.T) {
		a := seedIdleAgent(t, "ha-idle-susp")
		credID := mintLiveCred(t, a, "ha-idle-susp")

		// Replica A claims idle auto-suspend before dispatching POST /suspend.
		_, _, claimUntil, err := s.ClaimIdleSuspend(ctx, a.ID, store.IdleSuspendCondition{
			RunID:            a.RunID,
			Activity:         a.Activity,
			ActivitySince:    *mustGetAgent(t, s, a.ID).ActivitySince,
			IdleSuspendAfter: 0,
			HeartbeatRecency: 2 * time.Minute,
			ClaimTTL:         45 * time.Second,
		})
		require.NoError(t, err)

		// Replica B (no active lifecycleOp) receives forceHeartbeatAll("suspend") first.
		require.False(t, srvB.lifecycleOps.active(a.ID))
		postSuspendedHB(t, srvB, a)

		mid := mustGetAgent(t, s, a.ID)
		require.Equal(t, string(state.PhaseStopped), mid.Phase, "handleBrokerHeartbeat must not write Phase=suspended before Hub commits idle suspend")
		require.Empty(t, mid.SuspendReason)
		require.True(t, mid.IdleSuspendClaimActive)

		// Replica A now runs recordIdleSuspendCommit + completeAutoSuspendRecord + clearIdleSuspendClaimBestEffort.
		recorded, err := srvA.recordIdleSuspendCommit(ctx, a.ID, a.RunID, claimUntil, store.AgentStatusUpdate{
			Phase:               string(state.PhaseSuspended),
			ContainerStatus:     "stopped",
			Activity:            "",
			RetainedActivity:    string(state.ActivityIdle),
			SuspendReason:       string(state.SuspendReasonIdle),
			IfIdleSuspendCommit: &claimUntil,
		})
		require.NoError(t, err)
		require.True(t, recorded, "recordIdleSuspendCommit must succeed even after Replica B observed Phase=suspended")

		srvA.completeAutoSuspendRecord(ctx, a, a.RunID, state.SuspendReasonIdle)
		srvA.clearIdleSuspendClaimBestEffort(ctx, a.ID)

		after := mustGetAgent(t, s, a.ID)
		assert.Equal(t, string(state.PhaseSuspended), after.Phase)
		assert.Equal(t, string(state.SuspendReasonIdle), after.SuspendReason)
		assert.Equal(t, string(state.ActivityIdle), after.Activity)
		assert.Nil(t, after.IdleSuspendClaimUntil)
		assert.False(t, after.IdleSuspendClaimActive)
		assertCredRevoked(t, credID)
	})

	t.Run("unknown-outcome idle suspend + Phase=suspended heartbeat recovers via sweep and on-demand", func(t *testing.T) {
		// Case 1: periodic sweep recovery (recoverIdleSuspendClaims).
		aSweep := seedIdleAgent(t, "unk-sweep")
		credSweep := mintLiveCred(t, aSweep, "unk-sweep")
		_, _, _, err := s.ClaimIdleSuspend(ctx, aSweep.ID, store.IdleSuspendCondition{
			RunID:            aSweep.RunID,
			Activity:         aSweep.Activity,
			ActivitySince:    *aSweep.ActivitySince,
			IdleSuspendAfter: 0,
			HeartbeatRecency: 2 * time.Minute,
			ClaimTTL:         15 * time.Millisecond,
		})
		require.NoError(t, err)
		postSuspendedHB(t, srvB, aSweep)
		time.Sleep(30 * time.Millisecond)

		srvA.recoverIdleSuspendClaims(ctx)

		afterSweep := mustGetAgent(t, s, aSweep.ID)
		assert.Equal(t, string(state.PhaseSuspended), afterSweep.Phase)
		assert.Equal(t, string(state.SuspendReasonIdle), afterSweep.SuspendReason)
		assert.Nil(t, afterSweep.IdleSuspendClaimUntil)
		assert.False(t, afterSweep.IdleSuspendClaimActive)
		assertCredRevoked(t, credSweep)

		// Case 2: on-demand delivery settle (waitForIdleSuspendToSettle -> recoverExpiredIdleClaimOnDemand).
		aOnDemand := seedIdleAgent(t, "unk-ondemand")
		credOnDemand := mintLiveCred(t, aOnDemand, "unk-ondemand")
		_, _, _, err = s.ClaimIdleSuspend(ctx, aOnDemand.ID, store.IdleSuspendCondition{
			RunID:            aOnDemand.RunID,
			Activity:         aOnDemand.Activity,
			ActivitySince:    *aOnDemand.ActivitySince,
			IdleSuspendAfter: 0,
			HeartbeatRecency: 2 * time.Minute,
			ClaimTTL:         15 * time.Millisecond,
		})
		require.NoError(t, err)
		postSuspendedHB(t, srvB, aOnDemand)
		time.Sleep(30 * time.Millisecond)

		probe := mustGetAgent(t, s, aOnDemand.ID)
		require.True(t, probe.IdleSuspendClaimActive, "uncommitted Phase=suspended with expired claim must report IdleSuspendClaimActive")
		wctx, wcancel := context.WithTimeout(ctx, 2*time.Second)
		defer wcancel()
		require.NoError(t, srvA.waitForIdleSuspendToSettle(wctx, probe))

		afterOnDemand := mustGetAgent(t, s, aOnDemand.ID)
		assert.Equal(t, string(state.PhaseSuspended), afterOnDemand.Phase)
		assert.Equal(t, string(state.SuspendReasonIdle), afterOnDemand.SuspendReason)
		assert.Nil(t, afterOnDemand.IdleSuspendClaimUntil)
		assert.False(t, afterOnDemand.IdleSuspendClaimActive)
		assertCredRevoked(t, credOnDemand)
	})

	t.Run("unplanned runtime suspension revokes active Hub credentials", func(t *testing.T) {
		aUnplanned := seedIdleAgent(t, "unplanned-susp")
		credUnplanned := mintLiveCred(t, aUnplanned, "unplanned-susp")

		postSuspendedHB(t, srvB, aUnplanned)

		after := mustGetAgent(t, s, aUnplanned.ID)
		assert.Equal(t, string(state.PhaseSuspended), after.Phase)
		assert.Empty(t, after.SuspendReason)
		assertCredRevoked(t, credUnplanned)
	})
}
