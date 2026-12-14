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

//go:build integration

package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/hack/conduit-c19/c19cli"
	"github.com/GoogleCloudPlatform/scion/hack/conduit-c19/c19driver"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/router"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// TestConduitHA_C19_FunctionalSmoke validates ptone/scion#2796 checkbox
// "C19 (T9 isolation and drain)" (functional smoke, design §3.2.2 Harness
// bullet) using the shared hack/conduit-c19 load driver on a 2-node Postgres
// Conduit HA topology:
//   - N=50 fake agents (25 dialed to Hub A, 25 dialed to Hub B, so half of
//     deliveries and control RPCs cross the internal relay hop),
//   - 1 deliver-message every 2s per agent, mixed with 512 KiB bodies and
//     rotate-token control RPCs,
//   - broker RPC churn (list/status) over the broker's conduit session,
//   - one cross-node bulk TCP tunnel stream to agent 0 (on Hub B) with a
//     completely stalled reader throughout the run.
//
// Asserts: no session-window stall of other stream kinds, no 429s observed
// under the §3.2.2 profile (per-session RPC concurrency is about <=3, so
// MaxConcurrentRPCs is not saturated; a saturating concurrent-churn profile is
// left to the live C19 run, ptone/scion#9536), zero non-delivered outcomes,
// zero errors, and every persisted delivery message row reaches a terminal
// state (delivered) in Postgres. Latencies are logged for visibility and not
// asserted on CI loopback.
func TestConduitHA_C19_FunctionalSmoke(t *testing.T) {
	env := newConduitHAEnv(t)
	ctx := context.Background()
	guardSciontoolLog()

	const numAgents = 50

	// Start fake broker on Hub A with a handler answering list/status RPCs.
	var brokerRPCHandled atomic.Int64
	broker := env.StartBroker(t, env.HubA, conduit.RPCHandlerFunc(func(_ context.Context, req *conduitv1.RpcRequest) *conduitv1.RpcResponse {
		brokerRPCHandled.Add(1)
		switch req.GetPath() {
		case "/v1/broker/list", "/v1/broker/status":
			return &conduitv1.RpcResponse{Status: http.StatusOK, Body: []byte(`{"ok":true}`)}
		default:
			return &conduitv1.RpcResponse{Status: http.StatusNotFound}
		}
	}))

	// Seed N=50 agents in Postgres; even indices dial Hub B (cross-node from
	// Hub A's broker/user), odd indices dial Hub A (local). Agent 0 is on
	// Hub B so the stalled bulk tunnel from Hub A crosses the relay hop.
	targets := make([]c19driver.AgentTarget, numAgents)
	agentSlugs := make(map[string]string, numAgents)
	for i := 0; i < numAgents; i++ {
		slug := fmt.Sprintf("c19-agent-%02d", i)
		ag := &store.Agent{
			ID:              tid(slug),
			Slug:            slug,
			Name:            fmt.Sprintf("C19 Agent %02d", i),
			ProjectID:       env.Project.ID,
			OwnerID:         env.Owner.ID(),
			Ancestry:        []string{env.Owner.ID()},
			RuntimeBrokerID: env.BrokerID,
			Phase:           string(state.PhaseRunning),
		}
		require.NoError(t, env.HubA.Store.CreateAgent(ctx, ag))
		runID := uuid.NewString()
		_, err := env.HubA.Store.SetAgentRunID(ctx, ag.ID, runID, nil)
		require.NoError(t, err)
		if i == 0 {
			require.NoError(t, env.HubA.Store.UpdateAgentExposedPorts(ctx, ag.ID, []store.ExposedPort{
				{Port: 8080, Host: "127.0.0.1", Mode: "rw"},
			}))
		}
		agentSlugs[ag.ID] = slug

		node := env.HubA
		if i%2 == 0 {
			node = env.HubB
		}
		tok, err := node.Server.GenerateAgentToken(ag.ID, env.Project.ID, nil, AgentRoleFull, nil)
		require.NoError(t, err)
		targets[i] = c19driver.AgentTarget{
			AgentID:   ag.ID,
			ProjectID: env.Project.ID,
			LaunchID:  runID,
			Token:     tok,
			HubURL:    node.Public.URL,
		}
	}

	var (
		msgMu  sync.Mutex
		msgIDs []string
	)
	ownerTok := haUserToken(t, env.HubA, env.Owner)
	hopsBeforeB := env.HubB.InternalRPCHops()

	res, err := c19driver.Run(ctx, c19driver.Config{
		Agents:                   targets,
		Duration:                 4500 * time.Millisecond,
		DeliverInterval:          2 * time.Second,
		LargeBodyCount:           4,
		RotateTokenCount:         10,
		BrokerRPCCount:           20,
		EnableBulkTunnelOnAgent0: true,
		Deliver: func(callCtx context.Context, agentID, body string) (int, string, error) {
			m := &store.Message{
				ID:            uuid.NewString(),
				ProjectID:     env.Project.ID,
				Sender:        "user:owner",
				SenderID:      env.Owner.ID(),
				Recipient:     "agent:" + agentSlugs[agentID],
				RecipientID:   agentID,
				Msg:           body,
				Type:          "instruction",
				AgentID:       agentID,
				DispatchState: store.MessageDispatchDispatched,
			}
			if err := env.HubA.Store.CreateMessage(callCtx, m); err != nil {
				return 0, "", err
			}
			msgMu.Lock()
			msgIDs = append(msgIDs, m.ID)
			msgMu.Unlock()

			text := body
			status, resp, err := broker.DeliverMessage(callCtx, agentID, &agentcontrol.DeliverRequest{
				V:          1,
				DeliveryID: "c19-" + uuid.NewString(),
				MessageIDs: []string{m.ID},
				Op:         agentcontrol.OpPaste,
				Text:       &text,
				DeadlineMS: 92000,
				SubmitKeys: []string{"Enter"},
			})
			return status, string(resp.Outcome), err
		},
		RotateToken: func(callCtx context.Context, agentID string) error {
			return env.HubA.Server.RequestAgentTokenRotation(callCtx, agentID)
		},
		BrokerRPC: func(callCtx context.Context, seq int) error {
			path := "/v1/broker/list"
			node := env.HubA
			if seq%2 == 1 {
				path = "/v1/broker/status"
				node = env.HubB
			}
			return node.Router().Do(callCtx, router.Request{
				Op:   router.OpStatefulRPC,
				Kind: registry.PrincipalBroker,
				ID:   env.BrokerID,
				Want: registry.Want{Capability: conduit.RPCImageStatus},
			}, func(c context.Context, r router.Resolved) error {
				resp, err := r.Session.Call(c, &conduitv1.RpcRequest{
					Method: http.MethodGet,
					Path:   path,
				})
				if err != nil {
					return err
				}
				if resp.GetStatus() != http.StatusOK {
					return fmt.Errorf("broker RPC %s answered %d", path, resp.GetStatus())
				}
				return nil
			})
		},
		StalledTunnel: func(_ context.Context, agentID string) (c19driver.StalledTunnelHandle, error) {
			tc := haDialUserTunnel(t, env.HubA, env.Owner, ownerTok)
			st := tc.openTCP(t, agentID, 8080)
			return c19driver.StalledTunnelHandle{
				Close: func() { _ = st.Close() },
			}, nil
		},
	})
	require.NoError(t, err)

	deliverStats := c19driver.SummarizeLatencies(res.DeliverLatencies)
	rotateStats := c19driver.SummarizeLatencies(res.RotateLatencies)
	brokerStats := c19driver.SummarizeLatencies(res.BrokerRPCLatencies)
	t.Logf("C19 smoke: agents=%d deliveries=%d/%d large=%d rotate=%d brokerRPC=%d 429s=%d errors=%d stalledStart=%d stalledEnd=%d relayHopsB=%d",
		res.AgentCount, res.DeliverSucceeded, res.DeliverAttempts, res.LargeBodySucceeded,
		res.RotateTokenSucceeded, res.BrokerRPCSucceeded, res.Deliver429s, res.DeliverErrors,
		res.StalledBulkBytesAtStart, res.StalledBulkBytesWritten, env.HubB.InternalRPCHops()-hopsBeforeB)
	t.Logf("C19 latencies (logged, not asserted): deliver(p50=%s p99=%s max=%s) rotate(p50=%s p99=%s max=%s) brokerRPC(p50=%s p99=%s max=%s)",
		deliverStats.P50, deliverStats.P99, deliverStats.Max,
		rotateStats.P50, rotateStats.P99, rotateStats.Max,
		brokerStats.P50, brokerStats.P99, brokerStats.Max)

	assert.NoError(t, res.FirstError)
	assert.Equal(t, int64(0), res.Deliver429s, "must not hit 429 at default MaxConcurrentRPCs")
	assert.Equal(t, int64(0), res.DeliverNonDelivered, "every delivery response must report outcome=delivered")
	assert.Equal(t, int64(0), res.DeliverErrors, "all deliveries must succeed without session-window stall")
	assert.Equal(t, int64(4), res.LargeBodySucceeded, "all 512 KiB deliveries must succeed")
	assert.Equal(t, int64(0), res.LargeBodyErrors)
	assert.Equal(t, int64(10), res.RotateTokenSucceeded, "all rotate-token RPCs must succeed")
	assert.Equal(t, int64(0), res.RotateTokenErrors)
	assert.Equal(t, int64(20), res.BrokerRPCSucceeded, "all broker RPCs must succeed")
	assert.Equal(t, int64(0), res.BrokerRPCErrors)
	assert.Equal(t, int64(20), brokerRPCHandled.Load())
	assert.GreaterOrEqual(t, res.DeliverSucceeded, int64(numAgents), "every agent must complete at least one delivery")
	assert.GreaterOrEqual(t, res.StalledBulkBytesAtStart, int64(conduit.DefaultStreamWindow),
		"stalled bulk tunnel must have filled at least one stream receive window before load starts")
	assert.Equal(t, res.StalledBulkBytesAtStart, res.StalledBulkBytesWritten,
		"stalled bulk tunnel must remain backpressured across the entire load window")
	assert.Greater(t, env.HubB.InternalRPCHops()-hopsBeforeB, int64(0),
		"cross-node relay hops to Hub B must be exercised")

	// Every persisted message row must reach terminal delivered state in real
	// Postgres; poll briefly in case a row is still transitioning from
	// dispatched/delivering to delivered right after the load finishes.
	msgMu.Lock()
	ids := append([]string(nil), msgIDs...)
	msgMu.Unlock()
	require.NotEmpty(t, ids)
	require.NoError(t, waitMessagesDelivered(ctx, env.HubB.Store.GetMessage, ids, 5*time.Second, 25*time.Millisecond))
}

// waitMessagesDelivered polls getMessage until every message ID in ids reaches
// store.MessageDispatchDelivered or timeout expires. Non-terminal states
// (pending, dispatched, delivering, awaiting_session) are re-polled; any other
// state (for example failed or partial) fails immediately.
func waitMessagesDelivered(
	ctx context.Context,
	getMessage func(context.Context, string) (*store.Message, error),
	ids []string,
	timeout, interval time.Duration,
) error {
	if interval <= 0 {
		interval = 10 * time.Millisecond
	}
	remaining := append([]string(nil), ids...)
	deadline := time.Now().Add(timeout)

	for {
		var pending []string
		var pendingDesc []string
		for _, id := range remaining {
			m, err := getMessage(ctx, id)
			if err != nil {
				return fmt.Errorf("get message %s: %w", id, err)
			}
			if m == nil {
				return fmt.Errorf("message %s not found", id)
			}
			switch m.DispatchState {
			case store.MessageDispatchDelivered:
				continue
			case store.MessageDispatchPending,
				store.MessageDispatchDispatched,
				store.MessageDispatchDelivering,
				store.MessageDispatchAwaitingSession:
				pending = append(pending, id)
				if len(pendingDesc) < 20 {
					pendingDesc = append(pendingDesc, fmt.Sprintf("%s=%s", id, m.DispatchState))
				}
			default:
				return fmt.Errorf("message %s reached unexpected state %q (want %q)", id, m.DispatchState, store.MessageDispatchDelivered)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		remaining = pending

		rem := time.Until(deadline)
		if rem <= 0 {
			extra := ""
			if len(remaining) > len(pendingDesc) {
				extra = fmt.Sprintf(" (+%d more)", len(remaining)-len(pendingDesc))
			}
			return fmt.Errorf("%d/%d message(s) did not reach %q within %s: %s%s",
				len(remaining), len(ids), store.MessageDispatchDelivered, timeout, strings.Join(pendingDesc, ", "), extra)
		}

		wait := interval
		if rem < wait {
			wait = rem
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func TestWaitMessagesDelivered(t *testing.T) {
	ctx := context.Background()

	t.Run("transitions_from_dispatched_to_delivered", func(t *testing.T) {
		var readsA, readsB atomic.Int32
		get := func(_ context.Context, id string) (*store.Message, error) {
			switch id {
			case "msg-a":
				readsA.Add(1)
				return &store.Message{ID: id, DispatchState: store.MessageDispatchDelivered}, nil
			case "msg-b":
				switch readsB.Add(1) {
				case 1:
					return &store.Message{ID: id, DispatchState: store.MessageDispatchDispatched}, nil
				case 2:
					return &store.Message{ID: id, DispatchState: store.MessageDispatchDelivering}, nil
				default:
					return &store.Message{ID: id, DispatchState: store.MessageDispatchDelivered}, nil
				}
			default:
				return nil, fmt.Errorf("unexpected id %s", id)
			}
		}

		err := waitMessagesDelivered(ctx, get, []string{"msg-a", "msg-b"}, time.Second, 5*time.Millisecond)
		require.NoError(t, err)
		assert.Equal(t, int32(1), readsA.Load(), "already-delivered row should not be re-polled")
		assert.Equal(t, int32(3), readsB.Load(), "in-flight row should be polled until delivered")
	})

	t.Run("fails_promptly_on_unexpected_terminal_state", func(t *testing.T) {
		for _, badState := range []string{store.MessageDispatchFailed, store.MessageDispatchPartial} {
			t.Run(badState, func(t *testing.T) {
				start := time.Now()
				get := func(_ context.Context, id string) (*store.Message, error) {
					return &store.Message{ID: id, DispatchState: badState}, nil
				}
				err := waitMessagesDelivered(ctx, get, []string{"msg-bad"}, 5*time.Second, 10*time.Millisecond)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "msg-bad")
				assert.Contains(t, err.Error(), badState)
				assert.Less(t, time.Since(start), time.Second, "unexpected terminal state must fail promptly")
			})
		}
	})

	t.Run("fails_on_timeout_reporting_non_terminal_rows", func(t *testing.T) {
		get := func(_ context.Context, id string) (*store.Message, error) {
			return &store.Message{ID: id, DispatchState: store.MessageDispatchDispatched}, nil
		}
		err := waitMessagesDelivered(ctx, get, []string{"msg-stuck"}, 40*time.Millisecond, 10*time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "1/1 message(s) did not reach")
		assert.Contains(t, err.Error(), "msg-stuck=dispatched")
	})

	t.Run("fails_promptly_on_fetch_error", func(t *testing.T) {
		get := func(_ context.Context, _ string) (*store.Message, error) {
			return nil, fmt.Errorf("db connection lost")
		}
		err := waitMessagesDelivered(ctx, get, []string{"msg-err"}, time.Second, 10*time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "msg-err")
		assert.Contains(t, err.Error(), "db connection lost")
	})
}

// TestConduitHA_C19_LiveCLI exercises hack/conduit-c19 (c19cli.RunArgs)
// in-process against a real 2-node Postgres HA Hub (newConduitHAEnv with
// production CreateAuthenticatedDispatcher wired on both hubs) in all three modes:
//   - phase2: PTY + stalled bulk TCP tunnel + agent-session control probe
//   - broker-rpc: concurrent /logs broker RPCs + stalled tunnel + control probe
//   - deliver: real Hub POST /message -> broker control channel -> broker /deliver
//     with 512 KiB (33-row) and regular messages, asserting 100% of created
//     Postgres message rows reach terminal delivered state and the stalled
//     tunnel fills >= DefaultStreamWindow.
func TestConduitHA_C19_LiveCLI(t *testing.T) {
	env := newConduitHAEnv(t)
	ctx := context.Background()
	guardSciontoolLog()

	// Wire the production dispatcher (HybridBrokerClient with conduit routing
	// and control channel) on both hubs, matching cmd/server_foreground.go.
	env.HubA.EnableBrokerRouting(t)
	env.HubB.EnableBrokerRouting(t)
	haSetBrokerAttach(t, env, false)

	// Seed 6 agents split across Hub A (odd) and Hub B (even); agent 0 is on
	// Hub B with port 8080 exposed so the stalled TCP tunnel from Hub A crosses
	// the internal relay hop.
	const numAgents = 6
	targets := make([]c19driver.AgentTarget, numAgents)
	for i := 0; i < numAgents; i++ {
		slug := fmt.Sprintf("c19-live-agent-%02d", i)
		ag := &store.Agent{
			ID:              tid(slug),
			Slug:            slug,
			Name:            fmt.Sprintf("C19 Live Agent %02d", i),
			ProjectID:       env.Project.ID,
			OwnerID:         env.Owner.ID(),
			Ancestry:        []string{env.Owner.ID()},
			RuntimeBrokerID: env.BrokerID,
			Phase:           string(state.PhaseRunning),
		}
		require.NoError(t, env.HubA.Store.CreateAgent(ctx, ag))
		runID := uuid.NewString()
		_, err := env.HubA.Store.SetAgentRunID(ctx, ag.ID, runID, nil)
		require.NoError(t, err)
		if i == 0 {
			require.NoError(t, env.HubA.Store.UpdateAgentExposedPorts(ctx, ag.ID, []store.ExposedPort{
				{Port: 8080, Host: "127.0.0.1", Mode: "rw"},
			}))
		}
		node := env.HubA
		if i%2 == 0 {
			node = env.HubB
		}
		tok, err := node.Server.GenerateAgentToken(ag.ID, env.Project.ID, nil, AgentRoleFull, nil)
		require.NoError(t, err)
		targets[i] = c19driver.AgentTarget{
			AgentID:   ag.ID,
			ProjectID: env.Project.ID,
			LaunchID:  runID,
			Token:     tok,
			HubURL:    node.Public.URL,
		}
	}

	agentsFile := filepath.Join(t.TempDir(), "agents.json")
	agentsRaw, err := json.Marshal(targets)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(agentsFile, agentsRaw, 0o600))

	ownerTok := haUserToken(t, env.HubA, env.Owner)
	brokerSecretB64 := base64.StdEncoding.EncodeToString(env.BrokerSecret)

	selfCommRaw, _ := os.ReadFile("/proc/self/comm")
	selfComm := strings.TrimSpace(string(selfCommRaw))

	runCLI := func(t *testing.T, extraArgs ...string) (c19driver.Report, string, error) {
		t.Helper()
		outFile := filepath.Join(t.TempDir(), "report.json")
		args := append([]string{
			"--hub-url=" + env.HubA.Public.URL,
			"--agents-file=" + agentsFile,
			"--duration=2500ms",
			"--baseline-samples=25",
			"--control-probe-rate=8",
			"--hub-rss-pids=" + strconv.Itoa(os.Getpid()),
			"--hub-rss-comm=" + selfComm,
			"--memory-budget-mb=8192",
			"--output=" + outFile,
		}, extraArgs...)
		envMap := map[string]string{
			"C19_USER_TOKEN":        ownerTok,
			"C19_BROKER_ID":         env.BrokerID,
			"C19_BROKER_SECRET_B64": brokerSecretB64,
		}
		getenv := func(k string) string { return envMap[k] }
		var buf bytes.Buffer
		rep, runErr := c19cli.RunArgs(ctx, args, getenv, &buf, &buf)
		return rep, buf.String(), runErr
	}

	assertBarPass := func(t *testing.T, rep c19driver.Report, name string) {
		t.Helper()
		for _, b := range rep.Bars {
			if b.Name == name {
				// Downscaled CI subtests (agents=4..6, duration=2.5s..12s) trigger
				// global profile_deviations on all load-dependent bars; profile
				// deviations only downgrade PASS -> INCOMPLETE (never FAIL -> INCOMPLETE).
				if !b.Evaluated && strings.Contains(b.Observed, "profile_deviations:") {
					return
				}
				assert.True(t, b.Evaluated, "bar %s must be evaluated:\n%s", name, c19driver.FormatTable(rep))
				assert.True(t, b.Pass, "bar %s must PASS:\n%s", name, c19driver.FormatTable(rep))
				return
			}
		}
		t.Fatalf("bar %s not found in report", name)
	}

	t.Run("phase2", func(t *testing.T) {
		rep, out, err := runCLI(t,
			"--mode=phase2",
			"--pty-count=4",
		)
		require.NoError(t, err, "phase2 CLI failed:\n%s", out)
		assert.Contains(t, rep.Workload.ProfileDeviations, "agents=6<50")
		assertBarPass(t, rep, c19driver.BarSessionStall)
		assertBarPass(t, rep, c19driver.BarHTTP429Count)
		assertBarPass(t, rep, c19driver.BarHubRSSPeak)
		assertBarPass(t, rep, c19driver.BarStalledTunnel)
		t.Logf("phase2 control_p99_added=%.2fms (logged, not asserted on CI loopback)", rep.Latencies.ControlP99AddedMS)
		assert.GreaterOrEqual(t, rep.Counts.StalledBulkBytesAtStart, int64(conduit.DefaultStreamWindow),
			"stalled tunnel must fill >= DefaultStreamWindow")
		assert.Equal(t, rep.Counts.StalledBulkBytesAtStart, rep.Counts.StalledBulkBytesWritten,
			"stalled tunnel must stay backpressured")
		assert.Greater(t, rep.Counts.PTYEchoSucceeded, int64(0))
		assert.Equal(t, int64(0), rep.Counts.PTYEchoErrors)
		assert.Equal(t, int64(0), rep.Counts.ControlProbeErrors)
		assert.Greater(t, rep.Latencies.ControlBaseline.Count, 0)
		assert.Greater(t, rep.Latencies.ControlLoad.Count, 0)
	})

	t.Run("broker-rpc", func(t *testing.T) {
		rep, out, err := runCLI(t,
			"--mode=broker-rpc",
			"--duration=6s",
			"--rpc-concurrency=128",
			"--rpc-pacing=100ms",
			"--broker-rpc-latency=2500ms",
		)
		require.NoError(t, err, "broker-rpc CLI failed:\n%s", out)
		assert.Contains(t, rep.Workload.ProfileDeviations, "agents=6<50")
		assertBarPass(t, rep, c19driver.BarSessionStall)
		assertBarPass(t, rep, c19driver.BarHTTP429Count)
		// Direct single-hub subtest has no LB X-Cdt-Upstream header, so
		// broker_rpc_errors is downgraded to INCOMPLETE by the broker-RPC
		// relay-hop floor (lb_broker_rpc_drain asserts BarBrokerRPCErrors PASS).
		for _, b := range rep.Bars {
			if b.Name == c19driver.BarBrokerRPCErrors {
				assert.False(t, b.Evaluated)
				assert.Contains(t, b.Observed, "broker_rpc_unmapped_upstreams")
			}
		}
		assertBarPass(t, rep, c19driver.BarHubRSSPeak)
		assertBarPass(t, rep, c19driver.BarStalledTunnel)
		t.Logf("broker-rpc control_p99_added=%.2fms sustained=%.0f%%", rep.Latencies.ControlP99AddedMS, rep.Counts.BrokerSessionConcSustainedShare*100)
		assert.GreaterOrEqual(t, rep.Counts.StalledBulkBytesAtStart, int64(conduit.DefaultStreamWindow))
		assert.GreaterOrEqual(t, rep.Counts.BrokerRPCSucceeded, int64(128))
		assert.Equal(t, int64(0), rep.Counts.BrokerRPCErrors)
		assert.Equal(t, int64(0), rep.Counts.Total429s)
		assert.GreaterOrEqual(t, rep.Counts.MaxConcurrentBrokerSessionRPCs, int64(116))
		assert.GreaterOrEqual(t, rep.Counts.BrokerSessionConcSustainedShare, c19driver.L6MinSustainedConcShare)
		assert.NotEmpty(t, rep.BrokerInitialRelay, "report must record broker initial relay")
		assert.NotEmpty(t, rep.BrokerCurrentRelay, "report must record broker current relay")
	})

	t.Run("deliver", func(t *testing.T) {
		idsFile := filepath.Join(t.TempDir(), "msg-ids.txt")
		rep, out, err := runCLI(t,
			"--mode=deliver",
			"--duration=12s",
			"--control-probe-rate=12",
			"--deliver-interval=2s",
			"--large-body-count=4",
			"--rpc-concurrency=128",
			"--rpc-pacing=300ms",
			"--broker-rpc-latency=4500ms",
			"--broker-debounce=400ms",
			"--extra-submits=2",
			"--extra-submit-delay=50ms",
			"--message-ids-file="+idsFile,
			"--pg-dsn="+env.DSN,
			"--allow-unevaluated=rotate_token_mix",
		)
		require.NoError(t, err, "deliver CLI failed:\n%s", out)
		assert.Contains(t, rep.Workload.ProfileDeviations, "agents=6<50")
		assertBarPass(t, rep, c19driver.BarSessionStall)
		assertBarPass(t, rep, c19driver.BarHTTP429Count)
		assertBarPass(t, rep, c19driver.BarDeliverErrors)
		assertBarPass(t, rep, c19driver.BarPGRowsDelivered)
		assertBarPass(t, rep, c19driver.BarBrokerRPCErrors)
		assertBarPass(t, rep, c19driver.BarHubRSSPeak)
		assertBarPass(t, rep, c19driver.BarStalledTunnel)
		t.Logf("deliver latencies (logged, not asserted on CI loopback): control_added=%.2fms paste512k_p99=%.2fms send_to_receipt_max=%.2fms remote=%d/%d large_remote=%d/%d",
			rep.Latencies.ControlP99AddedMS, rep.Latencies.DeliverPaste512K.P99MS, rep.Latencies.SendToReceipt.MaxMS,
			rep.Counts.DeliveriesRemote, rep.Counts.DeliveriesRemote+rep.Counts.DeliveriesLocal,
			rep.Counts.LargeDeliveriesRemote, rep.Counts.LargeDeliveriesRemote+rep.Counts.LargeDeliveriesLocal)
		assert.GreaterOrEqual(t, rep.Counts.StalledBulkBytesAtStart, int64(conduit.DefaultStreamWindow))
		assert.GreaterOrEqual(t, rep.Counts.DeliverSucceeded, int64(numAgents))
		assert.Greater(t, rep.Counts.DeliveriesRemote, int64(0), "deliveries must cross the relay hop")
		assert.GreaterOrEqual(t, rep.Counts.LargeDeliveriesRemote, int64(1), "at least one 512 KiB delivery must cross the relay hop")
		assert.Equal(t, int64(4), rep.Counts.LargeBodySucceeded)
		assert.GreaterOrEqual(t, rep.Latencies.DeliverPaste512KMinBytes, c19driver.LargeBodyMinBytes)
		assert.GreaterOrEqual(t, rep.Counts.MaxConcurrentBrokerSessionRPCs, int64(116))
		assert.GreaterOrEqual(t, rep.Counts.BrokerSessionConcSustainedShare, c19driver.L6MinSustainedConcShare)
		assert.Equal(t, int64(0), rep.Counts.DeliverErrors)
		assert.Equal(t, int64(0), rep.Counts.Total429s)
		assert.Equal(t, 4, rep.Latencies.DeliverPaste512K.Count)
		assert.True(t, rep.PGCheck.Checked)
		assert.Equal(t, rep.Counts.MessageRowsCreated, rep.PGCheck.Delivered)
		assert.Greater(t, rep.Counts.MessageRowsCreated, int64(4*33))

		// Verify 100% of created message rows reached terminal delivered state in real Postgres.
		rawIDs, rerr := os.ReadFile(idsFile)
		require.NoError(t, rerr)
		idLines := strings.Split(strings.TrimSpace(string(rawIDs)), "\n")
		require.NotEmpty(t, idLines)
		for _, id := range idLines {
			m, gerr := env.HubB.Store.GetMessage(ctx, id)
			require.NoError(t, gerr, "message %s", id)
			assert.Equal(t, store.MessageDispatchDelivered, m.DispatchState, "message %s must reach delivered in Postgres", id)
		}
	})

	// In deliver mode against the real Hub, a broker-session 429 on /logs
	// churn (surfaced by Hub handleAgentLogs as HTTP 502) must be detected,
	// counted in http_429_count, and FAIL the run.
	t.Run("deliver_broker_session_429", func(t *testing.T) {
		idsFile := filepath.Join(t.TempDir(), "msg-ids-429.txt")
		rep, out, err := runCLI(t,
			"--mode=deliver",
			"--duration=1500ms",
			"--deliver-interval=1s",
			"--large-body-count=0",
			"--rpc-concurrency=12",
			"--broker-rpc-latency=80ms",
			"--broker-max-concurrent-rpcs=2",
			"--broker-debounce=200ms",
			"--extra-submits=0",
			"--stalled-tunnel=false",
			"--message-ids-file="+idsFile,
			"--allow-unevaluated=rotate_token_mix",
		)
		require.NoError(t, err, "deliver_broker_session_429 returned runtime err:\n%s", out)
		assert.Equal(t, c19driver.VerdictFail, rep.Verdict, "broker-session 429 in deliver mode must FAIL:\n%s", out)
		assert.False(t, rep.Pass)
		assert.Greater(t, rep.Counts.BrokerRPC429s, int64(0), "real Hub 502-mapped broker-session 429 must be counted")
		assert.Greater(t, rep.Counts.Total429s, int64(0))
	})

	// Deliver mode through an in-process round-robin LB in front
	// of both hubs:
	//  - persisted_failed_row_caught_by_pg: proxies Hub B so POST /message
	//    succeeds and persists real Postgres rows while POST .../deliver returns
	//    HTTP 500, proving pg_rows_delivered catches non-delivered rows by
	//    run_tag independent of ptone/scion#9944.
	//  - pinned_passes_across_lb: with --message-hub-url + --broker-hub-url pinned
	//    to Hub B (while PTY, probe, stalled tunnel, and /logs stay on the
	//    round-robin LB), the run PASSes with HubPinDisclosure, BrokerInitialRelay,
	//    and 100% of PG rows delivered.
	t.Run("lb_deliver_pinned_and_unpinned", func(t *testing.T) {
		lb, lbURL := newC19RRProxy(t, env)

		t.Run("persisted_failed_row_caught_by_pg", func(t *testing.T) {
			// Proxy Hub B so POST /message succeeds and persists real message
			// rows in Postgres, while POST .../deliver returns HTTP 500 so the
			// rows never reach dispatch_state='delivered'. Independent of #9944.
			hubBURL, err := url.Parse(env.HubB.Public.URL)
			require.NoError(t, err)
			rp := httputil.NewSingleHostReverseProxy(hubBURL)
			origDir := rp.Director
			rp.Director = func(req *http.Request) {
				origDir(req)
				req.Header["X-Forwarded-For"] = nil
			}
			rp.FlushInterval = -1
			failDeliverSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deliver") {
					http.Error(w, "injected deliver failure", http.StatusInternalServerError)
					return
				}
				rp.ServeHTTP(w, r)
			}))
			defer failDeliverSrv.Close()

			idsFile := filepath.Join(t.TempDir(), "msg-ids-fail-deliver.txt")
			rep, out, err := runCLI(t,
				"--mode=deliver",
				"--hub-url="+lbURL,
				"--message-hub-url="+env.HubB.Public.URL,
				"--broker-hub-url="+failDeliverSrv.URL,
				"--duration=3s",
				"--deliver-interval=1s",
				"--large-body-count=0",
				"--rpc-concurrency=8",
				"--broker-rpc-latency=50ms",
				"--broker-debounce=200ms",
				"--extra-submits=0",
				"--stalled-tunnel=false",
				"--message-ids-file="+idsFile,
				"--pg-dsn="+env.DSN,
				"--allow-unevaluated=rotate_token_mix",
			)
			require.NoError(t, err, "fail-deliver LB run returned runtime err:\n%s", out)
			assert.Equal(t, c19driver.VerdictFail, rep.Verdict, "persisted-then-failed row must FAIL:\n%s", out)
			assert.Greater(t, rep.Counts.DeliverErrors, int64(0))
			assert.True(t, rep.PGCheck.Checked)
			assert.Greater(t, rep.PGCheck.Total, int64(0), "Hub must have persisted message rows in Postgres")
			assert.Greater(t, rep.PGCheck.Total, rep.PGCheck.Delivered,
				"pg_rows_delivered must catch non-delivered rows persisted by hub (found=%d delivered=%d)", rep.PGCheck.Total, rep.PGCheck.Delivered)
		})

		t.Run("pinned_passes_across_lb", func(t *testing.T) {
			idsFile := filepath.Join(t.TempDir(), "msg-ids-pinned.txt")
			rep, out, err := runCLI(t,
				"--mode=deliver",
				"--hub-url="+lbURL,
				"--message-hub-url="+env.HubB.Public.URL,
				"--broker-hub-url="+env.HubB.Public.URL,
				"--duration=12s",
				"--control-probe-rate=12",
				"--deliver-interval=2s",
				"--large-body-count=4",
				"--rpc-concurrency=128",
				"--rpc-pacing=300ms",
				"--broker-rpc-latency=4500ms",
				"--broker-debounce=400ms",
				"--extra-submits=2",
				"--extra-submit-delay=50ms",
				"--message-ids-file="+idsFile,
				"--pg-dsn="+env.DSN,
				"--allow-unevaluated=rotate_token_mix",
			)
			require.NoError(t, err, "pinned LB deliver failed:\n%s", out)
			assertBarPass(t, rep, c19driver.BarSessionStall)
			assertBarPass(t, rep, c19driver.BarHTTP429Count)
			assertBarPass(t, rep, c19driver.BarDeliverErrors)
			assertBarPass(t, rep, c19driver.BarPGRowsDelivered)
			assertBarPass(t, rep, c19driver.BarBrokerRPCErrors)
			assertBarPass(t, rep, c19driver.BarHubRSSPeak)
			assertBarPass(t, rep, c19driver.BarStalledTunnel)
			assert.NotEmpty(t, rep.HubPinDisclosure)
			assert.NotEmpty(t, rep.BrokerInitialRelay)
			assert.Greater(t, rep.Counts.DeliveriesRemote, int64(0))
			assert.GreaterOrEqual(t, rep.Counts.LargeDeliveriesRemote, int64(1))
			assert.Greater(t, lb.hits[0].Load(), int64(0), "LB must route traffic to hub-a")
			assert.Greater(t, lb.hits[1].Load(), int64(0), "LB must route traffic to hub-b")
			assert.True(t, rep.PGCheck.Checked)
			assert.Equal(t, rep.PGCheck.Total, rep.PGCheck.Delivered)
			assert.GreaterOrEqual(t, rep.PGCheck.Total, rep.Counts.MessagePOSTAttempts)
		})
	})

	// Real-Hub planned drain through round-robin LB using
	// production Server.DrainConduitForShutdown across ALL three modes (phase2,
	// broker-rpc, deliver):
	//  - Healthy drain of hub-b with --drained-upstream=hub-b --drained-relay-id=hub-b
	//    PASSes planned_drain_4503 (accepted stream on hub-b, 4503 in deadline
	//    window, reconnect + agent replacement work) AND all mode bars.
	//  - Injecting a 500 error on surviving hub-a during the drain window FAILS.
	runLBDrainSubtest := func(t *testing.T, mode string, failSurvivingHubA bool, injectDrainPOST503 int64, extraArgsFn func(denv *conduitHAEnv, lbURL string) []string) (c19driver.Report, string) {
		t.Helper()
		// Fresh HA env per drain subtest because DrainConduitForShutdown
		// transitions Hub B's relay into draining state.
		denv := newConduitHAEnv(t)
		denv.HubA.EnableBrokerRouting(t)
		denv.HubB.EnableBrokerRouting(t)
		haSetBrokerAttach(t, denv, false)
		denv.HubB.Server.SetConduitShutdownGrace(6 * time.Second)

		lb, lbURL := newC19RRProxy(t, denv)

		// Seed 4 agents: odd on hub-a, even on hub-b (agent 0 with port 8080).
		dTargets := make([]c19driver.AgentTarget, 4)
		for i := 0; i < 4; i++ {
			slug := fmt.Sprintf("c19-drain-%s-%02d", uuid.NewString()[:4], i)
			ag := &store.Agent{
				ID: tid(slug), Slug: slug, Name: slug, ProjectID: denv.Project.ID,
				OwnerID: denv.Owner.ID(), Ancestry: []string{denv.Owner.ID()},
				RuntimeBrokerID: denv.BrokerID, Phase: string(state.PhaseRunning),
			}
			require.NoError(t, denv.HubA.Store.CreateAgent(ctx, ag))
			runID := uuid.NewString()
			_, err := denv.HubA.Store.SetAgentRunID(ctx, ag.ID, runID, nil)
			require.NoError(t, err)
			require.NoError(t, denv.HubA.Store.UpdateAgentExposedPorts(ctx, ag.ID, []store.ExposedPort{
				{Port: 8080, Host: "127.0.0.1", Mode: "rw"},
			}))
			node := denv.HubA
			if i%2 == 0 {
				node = denv.HubB
			}
			tok, err := node.Server.GenerateAgentToken(ag.ID, denv.Project.ID, nil, AgentRoleFull, nil)
			require.NoError(t, err)
			// Leave HubURL empty so agents dial --hub-url (lbURL): round-robin
			// places half on hub-a and half on hub-b, and when hub-b drains and
			// is removed from the LB pool, hub-b's agents reconnect to hub-a.
			dTargets[i] = c19driver.AgentTarget{
				AgentID: ag.ID, ProjectID: denv.Project.ID, LaunchID: runID, Token: tok,
			}
		}
		dAgentsFile := filepath.Join(t.TempDir(), "drain-agents.json")
		raw, err := json.Marshal(dTargets)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(dAgentsFile, raw, 0o600))

		var drained atomic.Bool
		ctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if drained.CompareAndSwap(false, true) {
				if injectDrainPOST503 > 0 {
					lb.drainMsg503Remaining.Store(injectDrainPOST503)
				}
				go func() {
					denv.HubB.Server.DrainConduitForShutdown(6*time.Second, true)
					lb.removed[1].Store(true)
				}()
				if failSurvivingHubA {
					// Inject surviving-node failure during drain window; must NOT be excused.
					lb.fail[0].Store(true)
					go func() {
						time.Sleep(600 * time.Millisecond)
						lb.fail[0].Store(false)
					}()
				}
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer ctl.Close()

		tok := haUserToken(t, denv.HubA, denv.Owner)
		envMap := map[string]string{
			"C19_USER_TOKEN":        tok,
			"C19_BROKER_ID":         denv.BrokerID,
			"C19_BROKER_SECRET_B64": base64.StdEncoding.EncodeToString(denv.BrokerSecret),
		}
		outFile := filepath.Join(t.TempDir(), "drain-report.json")
		args := []string{
			"--mode=" + mode,
			"--hub-url=" + lbURL,
			"--agents-file=" + dAgentsFile,
			"--duration=12s",
			"--pty-count=4",
			"--baseline-samples=25",
			"--control-probe-rate=10",
			"--hub-rss-pids=" + strconv.Itoa(os.Getpid()),
			"--hub-rss-comm=" + selfComm,
			"--memory-budget-mb=8192",
			"--drain-after=2s",
			"--drain-cmd=curl -fsS " + ctl.URL,
			"--drain-deadline=4s",
			"--drain-deadline-tolerance=2s",
			"--drained-upstream=hub-b",
			"--drained-relay-id=hub-b",
			"--expect-drain",
			"--output=" + outFile,
		}
		if extraArgsFn != nil {
			args = append(args, extraArgsFn(denv, lbURL)...)
		}
		var buf bytes.Buffer
		rep, runErr := c19cli.RunArgs(ctx, args, func(k string) string { return envMap[k] }, &buf, &buf)
		require.NoError(t, runErr, "drain CLI runtime error:\n%s", buf.String())
		return rep, buf.String()
	}

	assertDrainShortDeadlineIncomplete := func(t *testing.T, rep c19driver.Report) {
		t.Helper()
		for _, b := range rep.Bars {
			if b.Name == c19driver.BarPlannedDrain4503 {
				// All 4 drain clauses pass; the 4s CI deadline is downgraded
				// from PASS to non-waivable INCOMPLETE solely by the frozen L6
				// drain_deadline profile check (never a FAIL).
				assert.False(t, b.Evaluated, "short CI drain deadline must be INCOMPLETE due to profile deviation: %+v", b)
				assert.Contains(t, b.Observed, "profile_deviations: drain_deadline_ms=4000!=13000")
				return
			}
		}
		t.Fatalf("bar %q not found in report", c19driver.BarPlannedDrain4503)
	}

	t.Run("lb_phase2_drain", func(t *testing.T) {
		t.Run("healthy_drain_passes", func(t *testing.T) {
			rep, out := runLBDrainSubtest(t, "phase2", false, 0, nil)
			assertBarPass(t, rep, c19driver.BarSessionStall)
			assertBarPass(t, rep, c19driver.BarHTTP429Count)
			assertBarPass(t, rep, c19driver.BarHubRSSPeak)
			assertBarPass(t, rep, c19driver.BarStalledTunnel)
			assertBarPass(t, rep, c19driver.BarFlowingBulkTCP)
			assertBarPass(t, rep, c19driver.BarPlannedDrainRefusesNew)
			assertDrainShortDeadlineIncomplete(t, rep)
			t.Logf("lb_phase2_drain control_p99_added=%.2fms flowing_bulk=%.2fMiB refuse=%t",
				rep.Latencies.ControlP99AddedMS, float64(rep.Counts.FlowingBulkBytesRead)/(1024*1024), rep.Drain.RefuseObserved)
			assert.GreaterOrEqual(t, rep.Counts.FlowingBulkBytesRead, c19driver.L6Phase2MinFlowingBulkBytes)
			assert.True(t, rep.Drain.RefuseAttempted)
			assert.True(t, rep.Drain.RefuseObserved)
			assert.Equal(t, "hub-b", rep.Drain.AcceptedStreamRelay)
			assert.True(t, rep.Drain.AcceptedStreamEstablished)
			assert.True(t, rep.Drain.AcceptedStreamFinished)
			assert.GreaterOrEqual(t, rep.Drain.RelayRestartCount, int64(1))
			assert.GreaterOrEqual(t, rep.Drain.Reconnects, int64(1))
			assert.GreaterOrEqual(t, rep.Drain.ReplacementWork, int64(1))
			_ = out
		})

		t.Run("surviving_node_error_fails", func(t *testing.T) {
			rep, out := runLBDrainSubtest(t, "phase2", true, 0, nil)
			assert.Equal(t, c19driver.VerdictFail, rep.Verdict, "surviving-node error during phase2 drain must FAIL:\n%s", out)
			assert.Greater(t, rep.Counts.ControlProbeErrors+rep.Counts.PTYEchoErrors, int64(0))
		})
	})

	t.Run("lb_broker_rpc_drain", func(t *testing.T) {
		extra := func(denv *conduitHAEnv, _ string) []string {
			return []string{
				"--broker-hub-url=" + denv.HubA.Public.URL,
				"--rpc-concurrency=128",
				"--rpc-pacing=300ms",
				"--broker-rpc-latency=4500ms",
			}
		}
		t.Run("healthy_drain_passes", func(t *testing.T) {
			rep, out := runLBDrainSubtest(t, "broker-rpc", false, 0, extra)
			assertBarPass(t, rep, c19driver.BarSessionStall)
			assertBarPass(t, rep, c19driver.BarHTTP429Count)
			assertBarPass(t, rep, c19driver.BarBrokerRPCErrors)
			assertBarPass(t, rep, c19driver.BarHubRSSPeak)
			assertBarPass(t, rep, c19driver.BarStalledTunnel)
			assertBarPass(t, rep, c19driver.BarPlannedDrainRefusesNew)
			assertDrainShortDeadlineIncomplete(t, rep)
			assert.True(t, rep.Drain.RefuseObserved)
			assert.Greater(t, rep.Counts.BrokerRPCsRemote, int64(0))
			assert.GreaterOrEqual(t, rep.Counts.MaxConcurrentBrokerSessionRPCs, int64(116))
			assert.GreaterOrEqual(t, rep.Counts.BrokerSessionConcSustainedShare, c19driver.L6MinSustainedConcShare)
			assert.Equal(t, "hub-b", rep.Drain.AcceptedStreamRelay)
			assert.True(t, rep.Drain.AcceptedStreamFinished)
			assert.GreaterOrEqual(t, rep.Drain.ReplacementWork, int64(1))
			assert.Equal(t, "hub-a", rep.BrokerInitialRelay)
			_ = out
		})

		t.Run("surviving_node_error_fails", func(t *testing.T) {
			rep, out := runLBDrainSubtest(t, "broker-rpc", true, 0, extra)
			assert.Equal(t, c19driver.VerdictFail, rep.Verdict, "surviving-node error during broker-rpc drain must FAIL:\n%s", out)
			assert.Greater(t, rep.Counts.ControlProbeErrors+rep.Counts.PTYEchoErrors+rep.Counts.BrokerRPCErrors, int64(0))
		})
	})

	t.Run("lb_deliver_drain", func(t *testing.T) {
		extra := func(denv *conduitHAEnv, _ string) []string {
			return []string{
				"--message-hub-url=" + denv.HubA.Public.URL,
				"--broker-hub-url=" + denv.HubA.Public.URL,
				"--drain-after=4s",
				"--deliver-interval=2s",
				"--large-body-count=2",
				"--rpc-concurrency=128",
				"--rpc-pacing=300ms",
				"--broker-rpc-latency=4500ms",
				"--broker-debounce=400ms",
				"--extra-submits=2",
				"--extra-submit-delay=50ms",
				"--message-ids-file=" + filepath.Join(t.TempDir(), "ids.txt"),
				"--pg-dsn=" + denv.DSN,
				"--allow-unevaluated=rotate_token_mix",
			}
		}
		t.Run("healthy_drain_passes", func(t *testing.T) {
			rep, out := runLBDrainSubtest(t, "deliver", false, 0, extra)
			assertBarPass(t, rep, c19driver.BarSessionStall)
			assertBarPass(t, rep, c19driver.BarHTTP429Count)
			assertBarPass(t, rep, c19driver.BarDeliverErrors)
			assertBarPass(t, rep, c19driver.BarPGRowsDelivered)
			assertBarPass(t, rep, c19driver.BarBrokerRPCErrors)
			assertBarPass(t, rep, c19driver.BarHubRSSPeak)
			assertBarPass(t, rep, c19driver.BarStalledTunnel)
			assertBarPass(t, rep, c19driver.BarPlannedDrainRefusesNew)
			assertDrainShortDeadlineIncomplete(t, rep)
			assert.True(t, rep.Drain.RefuseObserved)
			assert.Equal(t, 1, rep.Workload.DeliverBaselineConcurrency)
			assert.GreaterOrEqual(t, rep.Latencies.DeliverCallBaseline.Count, 25)
			assert.Greater(t, rep.Latencies.DeliverCallLoad.Count, 0)
			t.Logf("lb_deliver_drain deliver_call_p99_added=%.2fms (base=%.2fms load=%.2fms)",
				rep.Latencies.DeliverCallP99AddedMS, rep.Latencies.DeliverCallBaselineRobustP99, rep.Latencies.DeliverCallLoad.P99MS)
			assert.Equal(t, "hub-b", rep.Drain.AcceptedStreamRelay)
			assert.True(t, rep.Drain.AcceptedStreamFinished)
			assert.Equal(t, int64(2), rep.Counts.LargeBodySucceeded)
			assert.Greater(t, rep.Counts.DeliveriesRemote, int64(0))
			assert.Equal(t, rep.PGCheck.Total, rep.PGCheck.Delivered)
			_ = out
		})

		t.Run("drain_window_post_503_retried_and_pg_rows_match", func(t *testing.T) {
			// Mirror the live L6c case: message POSTs traverse the LB (--hub-url)
			// unpinned, 2 POSTs hit the draining hub-b during the drain window and
			// receive pre-row HTTP 503 refusals, and conduit-c19 retries them
			// through --hub-url so every intended message ends as exactly 1
			// delivered PG row with the retries disclosed.
			extraUnpinned := func(denv *conduitHAEnv, lbURL string) []string {
				return []string{
					"--message-hub-url=" + lbURL,
					"--broker-hub-url=" + denv.HubA.Public.URL,
					"--drain-after=4s",
					"--deliver-interval=2s",
					"--large-body-count=2",
					"--rpc-concurrency=128",
					"--rpc-pacing=300ms",
					"--broker-rpc-latency=4500ms",
					"--broker-debounce=400ms",
					"--extra-submits=2",
					"--extra-submit-delay=50ms",
					"--message-ids-file=" + filepath.Join(t.TempDir(), "ids-o3.txt"),
					"--pg-dsn=" + denv.DSN,
					"--allow-unevaluated=rotate_token_mix",
				}
			}
			rep, out := runLBDrainSubtest(t, "deliver", false, 2, extraUnpinned)
			assertBarPass(t, rep, c19driver.BarDeliverErrors)
			assertBarPass(t, rep, c19driver.BarPGRowsDelivered)
			assert.Equal(t, int64(2), rep.Counts.MessagePOSTDrainRetries, "must disclose exactly 2 drain-window POST retries:\n%s", out)
			assert.Equal(t, int64(0), rep.Counts.DeliverErrors)
			assert.Equal(t, int64(0), rep.Counts.DrainExcusedDeliverErrors)
			assert.True(t, rep.PGCheck.Checked)
			assert.Equal(t, rep.Counts.MessagePOSTAttempts, rep.PGCheck.Total, "every intended message must end as exactly 1 PG row")
			assert.Equal(t, rep.PGCheck.Total, rep.PGCheck.Delivered, "every PG row must reach delivered")
			t.Logf("lb_deliver_drain O3 retries=%d post_attempts=%d pg_found=%d pg_delivered=%d",
				rep.Counts.MessagePOSTDrainRetries, rep.Counts.MessagePOSTAttempts, rep.PGCheck.Total, rep.PGCheck.Delivered)
		})

		t.Run("surviving_node_error_fails", func(t *testing.T) {
			rep, out := runLBDrainSubtest(t, "deliver", true, 0, extra)
			assert.Equal(t, c19driver.VerdictFail, rep.Verdict, "surviving-node error during deliver drain must FAIL:\n%s", out)
			assert.Greater(t, rep.Counts.ControlProbeErrors+rep.Counts.PTYEchoErrors+rep.Counts.BrokerRPCErrors+rep.Counts.DeliverErrors, int64(0))
		})
	})
}

type c19RRProxy struct {
	targets              []*url.URL
	names                []string
	removed              []atomic.Bool
	down                 []atomic.Bool
	fail                 []atomic.Bool
	drainMsg503Remaining atomic.Int64
	n                    atomic.Int64
	conduitN             atomic.Int64
	hits                 []atomic.Int64
	pinFirstBrokerTo     int
	brokerPinned         atomic.Bool
}

func (p *c19RRProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Simulate pre-row 503 refusals from draining hub-b on POST /message
	// during the drain window (before /readyz removes hub-b from the LB pool).
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/message") {
		for {
			rem := p.drainMsg503Remaining.Load()
			if rem <= 0 {
				break
			}
			if p.drainMsg503Remaining.CompareAndSwap(rem, rem-1) {
				w.Header().Set("X-Cdt-Upstream", "hub-b")
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "10")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"the server is shutting down; retry shortly"}}`)
				return
			}
		}
	}
	var i int
	if p.pinFirstBrokerTo >= 0 && r.URL.Path == "/api/v1/conduit" &&
		r.Header.Get("X-Scion-Broker-ID") != "" && p.brokerPinned.CompareAndSwap(false, true) {
		i = p.pinFirstBrokerTo
	} else {
		ctr := &p.n
		if r.URL.Path == "/api/v1/conduit" {
			ctr = &p.conduitN
		}
		start := int(ctr.Add(1)-1) % len(p.targets)
		i = start
		for step := 0; step < len(p.targets); step++ {
			cand := (start + step) % len(p.targets)
			if !p.removed[cand].Load() {
				i = cand
				break
			}
		}
	}
	p.hits[i].Add(1)
	w.Header().Set("X-Cdt-Upstream", p.names[i])
	if p.down[i].Load() {
		http.Error(w, "upstream down", http.StatusBadGateway)
		return
	}
	if p.fail[i].Load() {
		http.Error(w, "injected surviving-node error", http.StatusInternalServerError)
		return
	}
	rp := httputil.NewSingleHostReverseProxy(p.targets[i])
	origDir := rp.Director
	rp.Director = func(req *http.Request) {
		origDir(req)
		req.Header["X-Forwarded-For"] = nil
	}
	rp.FlushInterval = -1
	rp.ServeHTTP(w, r)
}

func newC19RRProxy(t *testing.T, env *conduitHAEnv) (*c19RRProxy, string) {
	t.Helper()
	a, err := url.Parse(env.HubA.Public.URL)
	require.NoError(t, err)
	b, err := url.Parse(env.HubB.Public.URL)
	require.NoError(t, err)
	p := &c19RRProxy{
		targets:          []*url.URL{a, b},
		names:            []string{"hub-a", "hub-b"},
		removed:          make([]atomic.Bool, 2),
		down:             make([]atomic.Bool, 2),
		fail:             make([]atomic.Bool, 2),
		hits:             make([]atomic.Int64, 2),
		pinFirstBrokerTo: -1,
	}
	s := httptest.NewServer(p)
	t.Cleanup(s.Close)
	return p, s.URL
}
