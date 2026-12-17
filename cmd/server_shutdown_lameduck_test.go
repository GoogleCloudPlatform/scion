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

package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type lameDuckTestHub struct {
	addr   string
	srv    *hub.Server
	cancel context.CancelFunc
	clk    *clock.Fake
	q      *serverShutdownSequence
	served chan error
}

func startLameDuckTestHub(t *testing.T, s store.Store, baseCfg hub.ServerConfig) *lameDuckTestHub {
	t.Helper()
	h, addr := drainTestStartOnFreePort(t, "hub server", func(port int, addr string) (drainTestStartAttempt[*lameDuckTestHub], error) {
		cfg := baseCfg
		cfg.Host = "127.0.0.1"
		cfg.Port = port
		hubSrv, err := hub.New(cfg, s)
		if err != nil {
			return drainTestStartAttempt[*lameDuckTestHub]{}, err
		}
		serverCtx, serverCancel := context.WithCancel(context.Background())
		clk := clock.NewFake(shutdownTestT0)
		q := newServerShutdownSequence(serverCancel, clk)
		plan := serverShutdownPlan{
			q: q,
			budget: serverShutdownBudget{
				grace:       15 * time.Second,
				set:         true,
				lameDuck:    8 * time.Second,
				lameDuckSet: true,
			},
		}
		q.addStep(shutdownPhaseMark, hubSrv.BeginShutdown)
		hubSrv.SetShutdownHooks(hub.ShutdownHooks{
			Context:          plan.teardownContext,
			HTTPDrainContext: plan.httpDrainContext,
			BeforeHTTPDrain:  composeBeforeHTTPDrain(nil, nil, plan.httpDrainContext, plan.waitLameDuck),
		})
		listening := make(chan struct{})
		var listenOnce sync.Once
		hubSrv.SetOnListening(func() { listenOnce.Do(func() { close(listening) }) })
		served := make(chan error, 1)
		go func() {
			served <- hubSrv.Start(serverCtx)
		}()
		return drainTestStartAttempt[*lameDuckTestHub]{
			value: &lameDuckTestHub{
				addr:   addr,
				srv:    hubSrv,
				cancel: serverCancel,
				clk:    clk,
				q:      q,
				served: served,
			},
			listening: listening,
			errCh:     served,
			cleanup: func() {
				serverCancel()
				_ = hubSrv.Shutdown(context.Background())
				_ = hubSrv.CloseAuditWriter(context.Background())
			},
		}, nil
	})
	h.addr = addr
	t.Cleanup(func() {
		h.cancel()
		_ = h.srv.CloseAuditWriter(context.Background())
	})
	return h
}

// TestServerShutdown_LameDuckWindowKeepsListenerOpenAndReturns503 verifies
// ptone/scion#11452: on SIGINT with shutdown_grace=15s and
// shutdown_lame_duck=8s:
//   - Before SIGINT, /healthz and /readyz return 200.
//   - Immediately after SIGINT, during the lame-duck window, the HTTP
//     listener stays open and accepts connections, /healthz and /readyz
//     return 503, and POST /api/v1/agents/{id}/message gets the retryable
//     503 + Retry-After + Connection: close (not a broken pipe / refused
//     connection).
//   - Once the lame-duck window expires (T0 + 8s), the listener closes and
//     the hub shuts down cleanly within shutdown_grace.
func TestServerShutdown_LameDuckWindowKeepsListenerOpenAndReturns503(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newTestStore(t)

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_lameduck_test_token"
	cfg.DevUserConfig = hub.DevUserConfig{Username: "dev", DisplayName: "Development User", Email: "dev@localhost"}
	cfg.DisableCloudLogQuery = true
	cfg.HubID = "hub-lameduck-test"
	h := startLameDuckTestHub(t, s, cfg)
	addr, clk, q, served := h.addr, h.clk, h.q, h.served

	client := &http.Client{Timeout: 2 * time.Second}
	baseURL := "http://" + addr

	// Before SIGINT: /healthz and /readyz return 200.
	resp, err := client.Get(baseURL + "/healthz")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "/healthz before SIGINT")

	resp, err = client.Get(baseURL + "/readyz")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "/readyz before SIGINT")

	// Trigger SIGINT at T0.
	q.begin(syscall.SIGINT)

	// Wait until the lame-duck timer (T0 + 8s) is armed inside BeforeHTTPDrain.
	require.True(t, clk.WaitForTimer(shutdownTestWait, shutdownTestT0.Add(8*time.Second)),
		"lame-duck timer at T0+8s was not armed")

	// Advance to T0 + 7s (still inside the 8s lame-duck window).
	clk.Advance(7 * time.Second)

	// Listener must still accept connections; /healthz and /readyz must return 503.
	resp, err = client.Get(baseURL + "/healthz")
	require.NoError(t, err, "listener must stay open during lame-duck window")
	var health hub.HealthResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&health))
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "/healthz during lame-duck")
	assert.Equal(t, hub.HealthStatusUnhealthy, health.Status)

	resp, err = client.Get(baseURL + "/readyz")
	require.NoError(t, err, "/readyz must stay reachable during lame-duck window")
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "/readyz during lame-duck")

	// Authenticated POST /api/v1/agents/{id}/message must get retryable 503 + Retry-After + Connection: close.
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/agents/agent-1/message", strings.NewReader(`{"message":"hi"}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+cfg.DevAuthToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	require.NoError(t, err, "POST /message during lame-duck must receive 503, not connection refused/broken pipe")
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "POST /message status during lame-duck")
	assert.NotEmpty(t, resp.Header.Get("Retry-After"), "POST /message Retry-After header during lame-duck")
	assert.True(t, resp.Close, "POST /message must signal Connection: close during lame-duck")

	// Server must not have exited yet.
	select {
	case err := <-served:
		t.Fatalf("hub exited before lame-duck window ended: %v", err)
	default:
	}

	// Advance past T0 + 8s: lame-duck ends, listener closes, and hub exits cleanly within grace.
	clk.Advance(time.Second)

	select {
	case err := <-served:
		require.NoError(t, err, "hub must shut down cleanly within shutdown_grace")
	case <-time.After(shutdownTestWait):
		t.Fatal("hub did not exit after lame-duck window ended")
	}

	assert.False(t, drainTestDialable(addr), "listener must be closed after lame-duck window")
}

// TestServerShutdown_SecondSignalInterruptsLameDuck verifies that a second
// SIGINT/SIGTERM immediately interrupts the lame-duck wait and closes the
// listener without waiting for the window to expire.
func TestServerShutdown_SecondSignalInterruptsLameDuck(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newTestStore(t)

	h := startLameDuckTestHub(t, s, hub.DefaultServerConfig())
	addr, clk, q, served := h.addr, h.clk, h.q, h.served

	q.begin(syscall.SIGINT)
	require.True(t, clk.WaitForTimer(shutdownTestWait, shutdownTestT0.Add(8*time.Second)),
		"lame-duck timer at T0+8s was not armed")

	// Second signal forces shutdown immediately without advancing the clock.
	q.force(syscall.SIGINT)

	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(shutdownTestWait):
		t.Fatal("second signal did not interrupt lame-duck wait")
	}
	assert.False(t, drainTestDialable(addr), "listener must be closed after forced shutdown")
}
