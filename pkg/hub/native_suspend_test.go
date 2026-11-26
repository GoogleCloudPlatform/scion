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
