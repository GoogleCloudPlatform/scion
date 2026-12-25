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
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func freeMCPTestPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

// TestStartEmbeddedMCPServer_ExperimentWiringAndBindGuard exercises the real
// production startEmbeddedMCPServer entry point against a SQLite-backed
// hub.Server using hubSrv.ExperimentEnabled:
//   - not configured (MCP.Enabled=false) -> no listener bound;
//   - configured + hub.mcp_server off (default) -> /mcp returns 404;
//   - hub.mcp_server turned on live -> MCP initialize returns 200 OK.
func TestStartEmbeddedMCPServer_ExperimentWiringAndBindGuard(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	hubPort := freeMCPTestPort(t)
	hubSrv, err := hub.New(hub.ServerConfig{
		Host: "127.0.0.1",
		Port: hubPort,
	}, st)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hubSrv.Shutdown(context.Background()) })

	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	hubSrv.SetOperationalSettings(ops)

	// Seed a real user and mint an access token so /api/v1/auth/me succeeds.
	user := &store.User{
		ID:          uuid.NewString(),
		Email:       "mcp-cmd-test@example.com",
		DisplayName: "MCP Cmd Test",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, user))
	userJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      user.ID,
		Email:       user.Email,
		DisplayName: user.DisplayName,
		Role:        user.Role,
		ClientType:  hub.ClientTypeCLI,
	})
	require.NoError(t, err)

	t.Run("not_configured_binds_no_listener", func(t *testing.T) {
		port := freeMCPTestPort(t)
		cfg := config.DefaultGlobalConfig()
		cfg.MCP.Enabled = false
		cfg.MCP.Host = "127.0.0.1"
		cfg.MCP.Port = port

		var wg sync.WaitGroup
		errCh := make(chan error, 1)
		shutdownSeq := newServerShutdownSequence(func() {}, nil)

		require.NoError(t, startEmbeddedMCPServer(ctx, shutdownSeq, nil, nil, &cfg, hubSrv, &wg, errCh))
		wg.Wait()
		select {
		case err := <-errCh:
			t.Fatalf("unexpected error from disabled MCP start: %v", err)
		default:
		}

		conn, dialErr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			t.Fatalf("expected no listener on port %d when server.mcp.enabled is false", port)
		}
	})

	t.Run("production_experiment_wiring", func(t *testing.T) {
		port := freeMCPTestPort(t)
		cfg := config.DefaultGlobalConfig()
		cfg.MCP.Enabled = true
		cfg.MCP.Host = "127.0.0.1"
		cfg.MCP.Port = port
		cfg.MCP.Path = "/mcp"

		srvCtx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		errCh := make(chan error, 1)
		shutdownSeq := newServerShutdownSequence(cancel, nil)

		require.NoError(t, startEmbeddedMCPServer(srvCtx, shutdownSeq, nil, nil, &cfg, hubSrv, &wg, errCh))
		t.Cleanup(func() {
			cancel()
			wg.Wait()
		})

		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

		// Wait for listener readiness via /healthz.
		deadline := time.Now().Add(3 * time.Second)
		ready := false
		for time.Now().Before(deadline) {
			resp, err := http.Get(baseURL + "/healthz")
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					ready = true
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		require.True(t, ready, "embedded MCP server did not become healthy on %s", baseURL)

		postInit := func() (int, string) {
			t.Helper()
			initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"cmd-wiring-test","version":"0.1"}}}`
			req, err := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(initBody))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+userJWT)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			b, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			return resp.StatusCode, string(b)
		}

		// 1. Default: hub.mcp_server is off -> /mcp returns 404.
		require.False(t, hubSrv.ExperimentEnabled(experiments.MCPServer))
		code, body := postInit()
		assert.Equal(t, http.StatusNotFound, code, "body: %s", body)

		// 2. Turn hub.mcp_server on via operational settings -> /mcp initialize succeeds.
		_, err := st.UpsertHubSetting(ctx, "experiments", json.RawMessage(`{"overrides":{"hub.mcp_server":true}}`), "test", -1, "seeded")
		require.NoError(t, err)
		_, err = ops.Refresh(ctx)
		require.NoError(t, err)
		require.True(t, hubSrv.ExperimentEnabled(experiments.MCPServer))

		code, body = postInit()
		assert.Equal(t, http.StatusOK, code, "body: %s", body)
		assert.Contains(t, body, `"protocolVersion"`)

		// 3. Clean shutdown reports no error.
		cancel()
		wg.Wait()
		select {
		case err := <-errCh:
			t.Fatalf("unexpected error on MCP server shutdown: %v", err)
		default:
		}
	})

	t.Run("shutdown_drain_orders_before_hub_teardown", func(t *testing.T) {
		// Use distinct deadlines for the shutdown-drain hook (3s) and the
		// test's outer wait timer (10s) so a hook deadline expiry is
		// distinguishable from the test's own safety timeout.
		const (
			hookDrainDeadline = 3 * time.Second
			testWaitTimeout   = 10 * time.Second
		)

		port := freeMCPTestPort(t)
		cfg := config.DefaultGlobalConfig()
		cfg.MCP.Enabled = true
		cfg.MCP.Host = "127.0.0.1"
		cfg.MCP.Port = port
		cfg.MCP.Path = "/mcp"

		srvCtx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		errCh := make(chan error, 2)
		shutdownSeq := newServerShutdownSequence(cancel, shutdownClock)
		shutdownPlan := serverShutdownPlan{q: shutdownSeq, budget: serverShutdownBudget{}}
		mcpStop := newEmbeddedMCPStop()

		var (
			eventSeq              atomic.Int64
			mcpDrainFinishedSeq   atomic.Int64
			hubTeardownStartedSeq atomic.Int64
			mcpDrainCtxCalls      atomic.Int32
			waitDrainCtxCalls     atomic.Int32
		)
		mcpDrainEntered := make(chan struct{})
		var mcpDrainEnteredOnce sync.Once
		releaseMCPDrain := make(chan struct{})
		var releaseMCPDrainOnce sync.Once
		releaseMCP := func() { releaseMCPDrainOnce.Do(func() { close(releaseMCPDrain) }) }

		waitEntered := make(chan struct{})
		var waitEnteredOnce sync.Once
		hubTeardownStarted := make(chan struct{})
		var hubTeardownStartedOnce sync.Once

		t.Cleanup(func() {
			releaseMCP()
			cancel()
			wg.Wait()
		})

		// mcpDrainCtx is wired to mcpSrv's ShutdownContext seam. Blocking on
		// releaseMCPDrain holds MCP shutdown open while we verify Hub teardown
		// stays blocked in BeforeHTTPDrain; its returned cancel func runs in
		// mcpSrv.Serve's defer after httpSrv.Shutdown completes and strictly
		// before mcpSrv.Start returns and mcpStop.markStopped closes m.stopped.
		mcpDrainCtx := func(parent context.Context) (context.Context, context.CancelFunc) {
			mcpDrainCtxCalls.Add(1)
			mcpDrainEnteredOnce.Do(func() { close(mcpDrainEntered) })
			<-releaseMCPDrain
			dctx, dcancel := context.WithTimeout(parent, hookDrainDeadline)
			return dctx, func() {
				mcpDrainFinishedSeq.CompareAndSwap(0, eventSeq.Add(1))
				dcancel()
			}
		}

		// waitDrainCtx is wired to composeBeforeHTTPDrain ->
		// mcpStop.waitBeforeHubTeardown.
		waitDrainCtx := func(parent context.Context) (context.Context, context.CancelFunc) {
			waitDrainCtxCalls.Add(1)
			waitEnteredOnce.Do(func() { close(waitEntered) })
			return context.WithTimeout(parent, hookDrainDeadline)
		}

		hubSrv.SetShutdownHooks(hub.ShutdownHooks{
			Context:         shutdownPlan.teardownContext,
			BeforeHTTPDrain: composeBeforeHTTPDrain(nil, mcpStop, waitDrainCtx, nil),
			HTTPDrainContext: func(parent context.Context) (context.Context, context.CancelFunc) {
				// hub.Server.Shutdown invokes HTTPDrainContext immediately
				// after BeforeHTTPDrain returns and before draining its HTTP
				// server and tearing down background resources.
				hubTeardownStartedSeq.CompareAndSwap(0, eventSeq.Add(1))
				hubTeardownStartedOnce.Do(func() { close(hubTeardownStarted) })
				return context.WithTimeout(parent, hookDrainDeadline)
			},
		})
		shutdownSeq.addStep(shutdownPhaseMark, hubSrv.BeginShutdown)

		hubListening := make(chan struct{})
		var hubListeningOnce sync.Once
		hubSrv.SetOnListening(func() {
			hubListeningOnce.Do(func() { close(hubListening) })
		})
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := hubSrv.Start(srvCtx); err != nil {
				errCh <- fmt.Errorf("hub server error: %w", err)
			}
		}()
		select {
		case <-hubListening:
		case <-time.After(testWaitTimeout):
			t.Fatalf("hub server did not start listening within %s", testWaitTimeout)
		}

		require.NoError(t, startEmbeddedMCPServer(srvCtx, shutdownSeq, mcpDrainCtx, mcpStop, &cfg, hubSrv, &wg, errCh))

		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		deadline := time.Now().Add(3 * time.Second)
		ready := false
		for time.Now().Before(deadline) {
			resp, err := http.Get(baseURL + "/healthz")
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					ready = true
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		require.True(t, ready)

		// Trigger shutdown sequence (mark + cancel) and verify hub teardown
		// waits for the embedded MCP server to finish draining before starting.
		shutdownSeq.begin(os.Interrupt)

		select {
		case <-mcpDrainEntered:
		case <-time.After(testWaitTimeout):
			t.Fatalf("embedded MCP server did not invoke ShutdownContext hook within %s", testWaitTimeout)
		}

		// Wait until waitBeforeHubTeardown is actively waiting, failing
		// immediately if hub teardown starts prematurely.
		select {
		case <-hubTeardownStarted:
			t.Fatal("hub teardown started before embedded MCP server finished draining")
		case <-waitEntered:
		case <-time.After(testWaitTimeout):
			t.Fatalf("waitBeforeHubTeardown did not enter drain context within %s", testWaitTimeout)
		}

		// Hold MCP drain open briefly while waitBeforeHubTeardown is waiting:
		// hub teardown must remain blocked until MCP finishes draining.
		select {
		case <-hubTeardownStarted:
			t.Fatal("hub teardown started while embedded MCP server was still draining")
		case <-time.After(50 * time.Millisecond):
		}

		// Release MCP drain and verify both servers finish cleanly in order.
		releaseMCP()
		waitDone := make(chan struct{})
		go func() {
			wg.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-time.After(testWaitTimeout):
			t.Fatalf("shutdown did not complete within %s", testWaitTimeout)
		}

		assert.Equal(t, int32(1), mcpDrainCtxCalls.Load(), "expected MCP server ShutdownContext hook to be invoked once")
		assert.Equal(t, int32(1), waitDrainCtxCalls.Load(), "expected waitBeforeHubTeardown drain context hook to be invoked once")
		mcpSeq := mcpDrainFinishedSeq.Load()
		hubSeq := hubTeardownStartedSeq.Load()
		require.Positive(t, mcpSeq, "expected embedded MCP server drain completion to be recorded")
		require.Positive(t, hubSeq, "expected hub teardown start to be recorded")
		assert.Less(t, mcpSeq, hubSeq, "expected embedded MCP drain (%d) to finish before hub teardown starts (%d)", mcpSeq, hubSeq)

		close(errCh)
		for err := range errCh {
			t.Fatalf("unexpected error on server shutdown: %v", err)
		}
	})
}

// TestStartStandaloneMCPServer_ExperimentWiringAndReadyz exercises the real
// production startStandaloneMCPServer entry point against an httptest.Server
// running the real SQLite-backed hub.Server handler.
func TestStartStandaloneMCPServer_ExperimentWiringAndReadyz(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	hubPort := freeMCPTestPort(t)
	hubSrv, err := hub.New(hub.ServerConfig{
		Host: "127.0.0.1",
		Port: hubPort,
	}, st)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hubSrv.Shutdown(context.Background()) })

	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	hubSrv.SetOperationalSettings(ops)

	// Enable hub.mcp_server on the remote Hub.
	_, err = st.UpsertHubSetting(ctx, "experiments", json.RawMessage(`{"overrides":{"hub.mcp_server":true}}`), "test", -1, "seeded")
	require.NoError(t, err)
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)

	user := &store.User{
		ID:          uuid.NewString(),
		Email:       "mcp-standalone-cmd@example.com",
		DisplayName: "MCP Standalone Cmd Test",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, user))
	userJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      user.ID,
		Email:       user.Email,
		DisplayName: user.DisplayName,
		Role:        user.Role,
		ClientType:  hub.ClientTypeCLI,
	})
	require.NoError(t, err)

	hubTS := httptest.NewServer(hubSrv.Handler())
	t.Cleanup(hubTS.Close)

	port := freeMCPTestPort(t)
	cfg := config.DefaultGlobalConfig()
	cfg.MCP.Enabled = true
	cfg.MCP.Host = "127.0.0.1"
	cfg.MCP.Port = port
	cfg.MCP.Path = "/mcp"
	cfg.MCP.HubEndpoint = hubTS.URL

	srvCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	errCh := make(chan error, 1)
	shutdownSeq := newServerShutdownSequence(cancel, nil)

	shutdownPlan := serverShutdownPlan{q: shutdownSeq, budget: serverShutdownBudgetFor(&cfg)}
	require.NoError(t, startStandaloneMCPServer(srvCtx, shutdownSeq, shutdownPlan.httpDrainContext, &cfg, nil, &wg, errCh))
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(3 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.True(t, ready, "standalone MCP server did not become ready on %s", baseURL)

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"standalone-cmd-test","version":"0.1"}}}`
	req, err := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(initBody))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+userJWT)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", string(b))
	assert.Contains(t, string(b), `"protocolVersion"`)

	cancel()
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatalf("unexpected error on standalone MCP server shutdown: %v", err)
	default:
	}
}

// TestStartMCPServer_FrontDoorRefusalMetricsWiring verifies that the real cmd
// startup helpers for both embedded and standalone MCP modes wire
// lifecycleMeterProvider into mcpserver.Options so pre-dispatch front-door
// refusals increment the scion.mcp.frontdoor.refusals OTel counter.
func TestStartMCPServer_FrontDoorRefusalMetricsWiring(t *testing.T) {
	modes := []string{"embedded", "standalone"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			origMP := lifecycleMeterProvider
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			lifecycleMeterProvider = mp
			t.Cleanup(func() {
				lifecycleMeterProvider = origMP
				_ = mp.Shutdown(context.Background())
			})

			ctx := context.Background()
			st := newTestStore(t)
			hubPort := freeMCPTestPort(t)
			hubSrv, err := hub.New(hub.ServerConfig{
				Host: "127.0.0.1",
				Port: hubPort,
			}, st)
			require.NoError(t, err)
			t.Cleanup(func() { _ = hubSrv.Shutdown(context.Background()) })

			ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
			_, err = ops.Refresh(ctx)
			require.NoError(t, err)
			hubSrv.SetOperationalSettings(ops)

			port := freeMCPTestPort(t)
			cfg := config.DefaultGlobalConfig()
			cfg.MCP.Enabled = true
			cfg.MCP.Host = "127.0.0.1"
			cfg.MCP.Port = port
			cfg.MCP.Path = "/mcp"

			srvCtx, cancel := context.WithCancel(ctx)
			var wg sync.WaitGroup
			errCh := make(chan error, 1)
			shutdownSeq := newServerShutdownSequence(cancel, nil)
			shutdownPlan := serverShutdownPlan{q: shutdownSeq, budget: serverShutdownBudgetFor(&cfg)}

			if mode == "embedded" {
				require.NoError(t, startEmbeddedMCPServer(srvCtx, shutdownSeq, shutdownPlan.httpDrainContext, nil, &cfg, hubSrv, &wg, errCh))
			} else {
				hubTS := httptest.NewServer(hubSrv.Handler())
				t.Cleanup(hubTS.Close)
				cfg.MCP.HubEndpoint = hubTS.URL
				require.NoError(t, startStandaloneMCPServer(srvCtx, shutdownSeq, shutdownPlan.httpDrainContext, &cfg, nil, &wg, errCh))
			}
			t.Cleanup(func() {
				cancel()
				wg.Wait()
			})

			baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
			deadline := time.Now().Add(3 * time.Second)
			ready := false
			for time.Now().Before(deadline) {
				resp, err := http.Get(baseURL + "/healthz")
				if err == nil {
					_ = resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						ready = true
						break
					}
				}
				time.Sleep(20 * time.Millisecond)
			}
			require.True(t, ready, "%s MCP server did not become healthy on %s", mode, baseURL)

			// Trigger a pre-dispatch missing-credential refusal on /mcp.
			req, err := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(`{}`))
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusUnauthorized, resp.StatusCode)

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(ctx, &rm))

			var gotCount int64
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if m.Name != mcpserver.MetricFrontDoorRefusals {
						continue
					}
					sum, ok := m.Data.(metricdata.Sum[int64])
					require.True(t, ok, "unexpected metric data type %T", m.Data)
					for _, dp := range sum.DataPoints {
						attrs := make(map[string]string, dp.Attributes.Len())
						for _, kv := range dp.Attributes.ToSlice() {
							attrs[string(kv.Key)] = kv.Value.String()
						}
						if attrs[mcpserver.AttrFrontDoorStage] == string(mcpserver.FrontDoorStageCredential) &&
							attrs[mcpserver.AttrFrontDoorHTTPStatus] == "401" &&
							attrs[mcpserver.AttrFrontDoorReason] == string(mcpserver.FrontDoorReasonMissingCredential) &&
							attrs[mcpserver.AttrFrontDoorMethodCategory] == string(mcpserver.FrontDoorMethodPost) {
							gotCount += dp.Value
						}
					}
				}
			}
			assert.Equal(t, int64(1), gotCount, "%s mode: expected %s counter to increment once", mode, mcpserver.MetricFrontDoorRefusals)
		})
	}
}

type staticAuthHeaderTransport struct {
	base  http.RoundTripper
	token string
}

func (t *staticAuthHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(clone)
}

// TestStartMCPServer_SplitOriginWebURL verifies that production
// startEmbeddedMCPServer and startStandaloneMCPServer build open_app artifact
// links from the Hub's configured Web UI origin (HubEndpoints().Public /
// /api/v1/auth/me hubPublicUrl) rather than server.mcp.public_url, and omit
// web_url safely when no Web origin is configured.
func TestStartMCPServer_SplitOriginWebURL(t *testing.T) {
	setupHubWithArtifact := func(t *testing.T, webOrigin string) (*hub.Server, string, string, string) {
		t.Helper()
		ctx := context.Background()
		st := newTestStore(t)
		hubPort := freeMCPTestPort(t)
		hubCfg := hub.ServerConfig{
			Host:  "127.0.0.1",
			Port:  hubPort,
			HubID: "mcp-split-origin-test-hub",
		}
		if webOrigin != "" {
			hubCfg.HubEndpoints = &hub.HubEndpoints{
				Operator: webOrigin,
				Public:   webOrigin,
			}
		}
		hubSrv, err := hub.New(hubCfg, st)
		require.NoError(t, err)
		ep := hub.NewChannelEventPublisher()
		t.Cleanup(ep.Close)
		t.Cleanup(func() { _ = hubSrv.Shutdown(context.Background()) })
		hubSrv.SetEventPublisher(ep)

		ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
		_, err = ops.Refresh(ctx)
		require.NoError(t, err)
		hubSrv.SetOperationalSettings(ops)

		_, err = st.UpsertHubSetting(ctx, "experiments", json.RawMessage(`{"overrides":{"hub.mcp_server":true,"hub.artifacts":true,"hub.artifacts_apps":true}}`), "test", -1, "seeded")
		require.NoError(t, err)
		_, err = ops.Refresh(ctx)
		require.NoError(t, err)

		artDB, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "art.db")+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
		require.NoError(t, err)
		artDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = artDB.Close() })
		artStore := artifacts.NewStore(artDB, "sqlite")
		require.NoError(t, artStore.Init(ctx))
		hubSrv.SetArtifactStore(artStore)

		blobs, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "hub", LocalPath: t.TempDir()})
		require.NoError(t, err)
		hubSrv.SetStorage(blobs)

		projectID := uuid.NewString()
		userID := uuid.NewString()
		artID := uuid.NewString()
		verID := uuid.NewString()

		require.NoError(t, st.CreateProject(ctx, &store.Project{
			ID:   projectID,
			Name: "Split Origin Project",
			Slug: "split-origin-" + projectID[:8],
		}))
		require.NoError(t, st.CreateUser(ctx, &store.User{
			ID:          userID,
			Email:       "split-" + userID[:8] + "@example.com",
			DisplayName: "Split Tester",
			Role:        store.UserRoleAdmin,
			Status:      "active",
		}))

		now := time.Now().UTC()
		require.NoError(t, artStore.CreatePending(ctx, &artifacts.Artifact{
			ID:        artID,
			ScopeKind: artifacts.ScopeKindProject,
			ScopeRef:  projectID,
			Title:     "Split Origin Dashboard",
			OwnerKind: artifacts.PrincipalKindUser,
			OwnerRef:  userID,
			CreatedAt: now,
			UpdatedAt: now,
		}, &artifacts.Version{
			ID:            verID,
			ArtifactID:    artID,
			Seq:           1,
			Kind:          artifacts.VersionKindPublish,
			EntryPath:     "index.html",
			CreatedByKind: artifacts.PrincipalKindUser,
			CreatedByRef:  userID,
			CreatedAt:     now,
			State:         artifacts.VersionStatePending,
		}, []artifacts.File{{
			VersionID: verID,
			Path:      "index.html",
			Size:      12,
			SHA256:    strings.Repeat("a", 64),
			MediaType: "text/html",
			Origin:    artifacts.FileOriginUpload,
		}}, nil))
		claim, err := artStore.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
		require.NoError(t, err)
		_, err = artStore.FinalizeVersion(ctx, artID, 1, claim, nil, 0)
		require.NoError(t, err)

		userJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
			UserID:      userID,
			Email:       "split-" + userID[:8] + "@example.com",
			DisplayName: "Split Tester",
			Role:        store.UserRoleAdmin,
			ClientType:  hub.ClientTypeCLI,
		})
		require.NoError(t, err)
		return hubSrv, userJWT, projectID, artID
	}

	callOpenApp := func(t *testing.T, endpoint, token, artID string) (string, map[string]any) {
		t.Helper()
		ctx := context.Background()
		caps := &mcp.ClientCapabilities{}
		caps.AddExtension(mcpserver.MCPAppsExtensionID, map[string]any{
			"mimeTypes": []string{mcpserver.MCPAppMIMEType},
		})
		cl := mcp.NewClient(&mcp.Implementation{Name: "cmd-split-origin-test", Version: "1.0.0"}, &mcp.ClientOptions{Capabilities: caps})
		sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: endpoint,
			HTTPClient: &http.Client{
				Transport: &staticAuthHeaderTransport{base: http.DefaultTransport, token: token},
			},
		}, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = sess.Close() })

		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "open_app",
			Arguments: map[string]any{"artifact_id": artID},
		})
		require.NoError(t, err)
		if res.IsError {
			var errText string
			if len(res.Content) > 0 {
				if tc, ok := res.Content[0].(*mcp.TextContent); ok {
					errText = tc.Text
				}
			}
			t.Fatalf("open_app returned IsError: %s", errText)
		}

		text := res.Content[0].(*mcp.TextContent).Text
		rawSC, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		var scMap map[string]any
		require.NoError(t, json.Unmarshal(rawSC, &scMap))
		return text, scMap
	}

	waitHealth := func(t *testing.T, healthURL string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := http.Get(healthURL)
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("MCP server did not become healthy at %s", healthURL)
	}

	t.Run("embedded_split_origin_uses_hub_web_origin", func(t *testing.T) {
		hubSrv, userJWT, projectID, artID := setupHubWithArtifact(t, "https://web.example.com")
		port := freeMCPTestPort(t)
		cfg := config.DefaultGlobalConfig()
		cfg.MCP.Enabled = true
		cfg.MCP.Host = "127.0.0.1"
		cfg.MCP.Port = port
		cfg.MCP.Path = "/mcp"
		cfg.MCP.PublicURL = "https://mcp.example.com:9820/mcp"

		srvCtx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		errCh := make(chan error, 1)
		shutdownSeq := newServerShutdownSequence(cancel, nil)
		require.NoError(t, startEmbeddedMCPServer(srvCtx, shutdownSeq, nil, nil, &cfg, hubSrv, &wg, errCh))
		t.Cleanup(func() {
			cancel()
			wg.Wait()
		})

		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		waitHealth(t, baseURL+"/healthz")

		wantURL := "https://web.example.com/projects/" + projectID + "/artifacts/" + artID + "/v/1"
		text, sc := callOpenApp(t, baseURL+"/mcp", userJWT, artID)
		assert.Contains(t, text, wantURL)
		assert.NotContains(t, text, "mcp.example.com")
		assert.NotContains(t, text, "9820")
		assert.Equal(t, wantURL, sc["web_url"])
	})

	t.Run("embedded_no_web_origin_omits_link", func(t *testing.T) {
		hubSrv, userJWT, _, artID := setupHubWithArtifact(t, "")
		port := freeMCPTestPort(t)
		cfg := config.DefaultGlobalConfig()
		cfg.MCP.Enabled = true
		cfg.MCP.Host = "127.0.0.1"
		cfg.MCP.Port = port
		cfg.MCP.Path = "/mcp"
		cfg.MCP.PublicURL = "https://mcp.example.com:9820/mcp"

		srvCtx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		errCh := make(chan error, 1)
		shutdownSeq := newServerShutdownSequence(cancel, nil)
		require.NoError(t, startEmbeddedMCPServer(srvCtx, shutdownSeq, nil, nil, &cfg, hubSrv, &wg, errCh))
		t.Cleanup(func() {
			cancel()
			wg.Wait()
		})

		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		waitHealth(t, baseURL+"/healthz")

		text, sc := callOpenApp(t, baseURL+"/mcp", userJWT, artID)
		assert.Contains(t, strings.ToLower(text), "no scion web link is available")
		assert.NotContains(t, text, "mcp.example.com")
		assert.NotContains(t, text, "9820")
		assert.NotContains(t, text, "/projects/")
		_, hasWebURL := sc["web_url"]
		assert.False(t, hasWebURL, "structuredContent must omit web_url when Hub has no Web origin")
	})

	t.Run("standalone_split_origin_uses_auth_me_hub_public_url", func(t *testing.T) {
		projectID := uuid.NewString()
		artID := uuid.NewString()
		fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/healthz":
				_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			case "/api/v1/experiments":
				name := r.URL.Query().Get("name")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"experiments": map[string]bool{name: true},
				})
			case "/api/v1/auth/me":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":           "user-standalone",
					"email":        "standalone@example.com",
					"hubPublicUrl": "https://web.example.com",
				})
			case "/api/v1/artifacts/" + artID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"artifact": map[string]any{
						"id":         artID,
						"title":      "Split Origin Dashboard",
						"scopeKind":  "project",
						"scopeRef":   projectID,
						"currentSeq": 1,
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(fakeHub.Close)

		port := freeMCPTestPort(t)
		cfg := config.DefaultGlobalConfig()
		cfg.MCP.Enabled = true
		cfg.MCP.Host = "127.0.0.1"
		cfg.MCP.Port = port
		cfg.MCP.Path = "/mcp"
		cfg.MCP.HubEndpoint = fakeHub.URL
		cfg.MCP.PublicURL = "https://mcp.example.com:9820/mcp"

		srvCtx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		errCh := make(chan error, 1)
		shutdownSeq := newServerShutdownSequence(cancel, nil)
		shutdownPlan := serverShutdownPlan{q: shutdownSeq, budget: serverShutdownBudgetFor(&cfg)}
		require.NoError(t, startStandaloneMCPServer(srvCtx, shutdownSeq, shutdownPlan.httpDrainContext, &cfg, nil, &wg, errCh))
		t.Cleanup(func() {
			cancel()
			wg.Wait()
		})

		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		waitHealth(t, baseURL+"/readyz")

		wantURL := "https://web.example.com/projects/" + projectID + "/artifacts/" + artID + "/v/1"
		text, sc := callOpenApp(t, baseURL+"/mcp", "scion_pat_standalone", artID)
		assert.Contains(t, text, wantURL)
		assert.NotContains(t, text, "mcp.example.com")
		assert.NotContains(t, text, "9820")
		assert.NotContains(t, text, fakeHub.URL)
		assert.Equal(t, wantURL, sc["web_url"])
	})
}
