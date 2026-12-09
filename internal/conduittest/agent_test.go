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

package conduittest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/control"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

type testAdmitter struct {
	mu    sync.Mutex
	hello *conduitv1.Hello
	seq   *atomic.Int64
}

func (a *testAdmitter) Admit(_ context.Context, hello *conduitv1.Hello) (*conduitv1.Welcome, error) {
	a.mu.Lock()
	a.hello = hello
	a.mu.Unlock()
	return &conduitv1.Welcome{
		SessionId:       fmt.Sprintf("sess-%d", a.seq.Add(1)),
		RelayInstanceId: "test-relay-1",
	}, nil
}

func (a *testAdmitter) Refresh(_ context.Context, _ *conduitv1.AuthRefresh) error { return nil }

type testConduitRelay struct {
	server *httptest.Server

	mu       sync.Mutex
	sessions map[string]conduit.LocalSession
}

func newTestConduitRelay(t *testing.T) *testConduitRelay {
	t.Helper()
	r := &testConduitRelay{
		sessions: make(map[string]conduit.LocalSession),
	}
	var seq atomic.Int64
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/conduit", func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		tr := ws.New(conn, ws.Options{})
		adm := &testAdmitter{seq: &seq}
		sess, err := conduit.Accept(req.Context(), tr, conduit.Config{Clock: clock.Real()}, adm)
		if err != nil {
			_ = conn.Close()
			return
		}
		ls := sess.(conduit.LocalSession)
		adm.mu.Lock()
		agentID := adm.hello.GetPrincipalId()
		adm.mu.Unlock()
		r.mu.Lock()
		r.sessions[agentID] = ls
		r.mu.Unlock()
		<-ls.Done()
	})
	r.server = httptest.NewServer(mux)
	t.Cleanup(r.server.Close)
	return r
}

func (r *testConduitRelay) session(agentID string) conduit.LocalSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[agentID]
}

// waitSession waits for the relay HTTP handler to record the accepted session
// for agentID. conduit.Accept sends Welcome to the client before returning, so
// client-side WaitAdmitted can unblock slightly before the server handler
// stores the session in r.sessions.
func (r *testConduitRelay) waitSession(t *testing.T, agentID string, timeout time.Duration) conduit.LocalSession {
	t.Helper()
	if ls := r.session(agentID); ls != nil {
		return ls
	}
	require.Eventually(t, func() bool {
		return r.session(agentID) != nil
	}, timeout, 5*time.Millisecond, "timed out waiting for relay to record session for %s", agentID)
	ls := r.session(agentID)
	require.NotNil(t, ls, "relay missing session for %s", agentID)
	return ls
}

// TestAgent_ConcurrentDeliver_NoSharedLockContention verifies that multiple
// conduittest fake agents in the same OS process do not serialize on a shared
// delivery lock file: all concurrent deliver-message RPCs overlap inside
// paste-buffer (while holding their per-agent delivery lock) and succeed with
// zero lock-contention failures.
func TestAgent_ConcurrentDeliver_NoSharedLockContention(t *testing.T) {
	const numAgents = 8
	relay := newTestConduitRelay(t)

	opts := make([]AgentOptions, numAgents)
	for i := range numAgents {
		id := fmt.Sprintf("agent-%d", i)
		opts[i] = AgentOptions{
			HubURL:    relay.server.URL,
			AgentID:   id,
			ProjectID: "proj-1",
			LaunchID:  fmt.Sprintf("launch-%d", i),
			Token:     func() string { return "tok-" + id },
		}
	}

	admitCtx, admitCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer admitCancel()
	agents, err := StartAgents(admitCtx, opts)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, a := range agents {
			_ = a.Close()
		}
	})

	// Hold every agent inside tmux paste-buffer (which runs while holding
	// tmuxdeliver's delivery flock) until all numAgents are simultaneously
	// in-flight, or until the safety timer fires on a serialized/contended lock.
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	entered := make(chan struct{}, numAgents)
	release := make(chan struct{})

	for _, a := range agents {
		a.Runner.SetBeforeRun(func(argv []string) {
			if len(argv) < 2 || argv[0] != "tmux" || argv[1] != "paste-buffer" {
				return
			}
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			entered <- struct{}{}
			<-release
			inFlight.Add(-1)
		})
	}

	type callResult struct {
		agentID string
		status  int32
		resp    agentcontrol.DeliverResponse
		err     error
	}
	sessions := make([]conduit.LocalSession, numAgents)
	for i, a := range agents {
		sessions[i] = relay.waitSession(t, a.AgentID, 5*time.Second)
	}

	results := make([]callResult, numAgents)
	var wg sync.WaitGroup
	now := time.Now()
	for i, a := range agents {
		ls := sessions[i]
		text := fmt.Sprintf("hello %s", a.AgentID)
		body, err := json.Marshal(agentcontrol.DeliverRequest{
			V:              1,
			DeliveryID:     fmt.Sprintf("deliv-%d", i),
			BrokerID:       "broker-1",
			MessageIDs:     []string{fmt.Sprintf("msg-%d", i)},
			Op:             agentcontrol.OpPaste,
			Text:           &text,
			DeadlineMS:     5000,
			NotAfterUnixMS: now.Add(5 * time.Second).UnixMilli(),
			SubmitKeys:     []string{"Enter"},
		})
		require.NoError(t, err)

		wg.Add(1)
		go func(idx int, agentID string, sess conduit.LocalSession, payload []byte) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			rpcResp, callErr := sess.Call(ctx, &conduitv1.RpcRequest{
				Method:  http.MethodPost,
				Path:    control.Prefix + control.RouteDeliverMessage,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    payload,
			})
			res := callResult{agentID: agentID, err: callErr}
			if callErr == nil {
				res.status = rpcResp.GetStatus()
				_ = json.Unmarshal(rpcResp.GetBody(), &res.resp)
			}
			results[idx] = res
		}(i, a.AgentID, ls, body)
	}

	// Wait until all numAgents are concurrently inside paste-buffer, or fail
	// cleanly after 2s (which happens immediately when agents contend on one
	// shared lock file).
	barrierTimer := time.NewTimer(2 * time.Second)
	defer barrierTimer.Stop()
	reached := 0
	for reached < numAgents {
		select {
		case <-entered:
			reached++
		case <-barrierTimer.C:
			goto releaseBarrier
		}
	}
releaseBarrier:
	close(release)
	wg.Wait()

	assert.Equal(t, int32(numAgents), maxInFlight.Load(),
		"expected all %d agents to overlap inside paste-buffer without lock serialization (reached=%d)", numAgents, reached)
	for _, r := range results {
		require.NoError(t, r.err, "agent %s RPC error", r.agentID)
		assert.Equal(t, int32(http.StatusOK), r.status, "agent %s deliver status (resp=%+v)", r.agentID, r.resp)
		assert.Equal(t, agentcontrol.OutcomeDelivered, r.resp.Outcome, "agent %s deliver outcome (resp=%+v)", r.agentID, r.resp)
	}
	for _, a := range agents {
		assert.Equal(t, 1, a.Runner.Flushes(), "agent %s paste-buffer flush count", a.AgentID)
	}
}

// TestAgent_DeliverLockPath_DistinctAndCleanedUp verifies that every fake
// agent gets a distinct per-agent lock path (never the container-wide default
// /tmp/scion-deliver.lock) and that Close removes its temporary state dir.
func TestAgent_DeliverLockPath_DistinctAndCleanedUp(t *testing.T) {
	relay := newTestConduitRelay(t)

	// Intentionally include two agents with the same AgentID to verify lock
	// paths stay distinct even across restarts or duplicate IDs.
	ids := []string{"dup-agent", "dup-agent", "other-1", "other-2"}
	agents := make([]*Agent, len(ids))
	seen := make(map[string]struct{}, len(ids))
	dirs := make([]string, len(ids))

	for i, id := range ids {
		a, err := StartAgent(AgentOptions{
			HubURL:    relay.server.URL,
			AgentID:   id,
			ProjectID: "proj-1",
			LaunchID:  fmt.Sprintf("launch-%d", i),
			Token:     func() string { return "tok-" + id },
		})
		require.NoError(t, err)
		agents[i] = a

		lp := a.DeliverLockPath()
		require.NotEmpty(t, lp, "agent %d DeliverLockPath must be set", i)
		assert.NotEqual(t, state.HarnessDeliverLockFile, lp, "agent %d must not use shared container default lock path", i)
		_, dup := seen[lp]
		assert.False(t, dup, "agent %d lock path %q collides with another agent", i, lp)
		seen[lp] = struct{}{}

		dir := filepath.Dir(lp)
		dirs[i] = dir
		fi, statErr := os.Stat(dir)
		require.NoError(t, statErr, "agent %d state dir %q should exist before Close", i, dir)
		assert.True(t, fi.IsDir())
	}

	for i, a := range agents {
		require.NoError(t, a.Close())
		_, statErr := os.Stat(dirs[i])
		assert.ErrorIs(t, statErr, os.ErrNotExist, "agent %d state dir %q should be removed on Close", i, dirs[i])
	}
}
