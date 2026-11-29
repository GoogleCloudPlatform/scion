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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

type msgForwardRRProxy struct {
	targets []*url.URL
	n       atomic.Int64
	hits    []atomic.Int64
}

func (p *msgForwardRRProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	i := int(p.n.Add(1)-1) % len(p.targets)
	p.hits[i].Add(1)
	rp := httputil.NewSingleHostReverseProxy(p.targets[i])
	orig := rp.Director
	rp.Director = func(req *http.Request) {
		orig(req)
		req.Header["X-Forwarded-For"] = nil
	}
	rp.FlushInterval = -1
	rp.ServeHTTP(w, r)
}

func newMsgForwardLB(t *testing.T, env *conduitHAEnv) (*msgForwardRRProxy, string) {
	t.Helper()
	a, err := url.Parse(env.HubA.Public.URL)
	require.NoError(t, err)
	b, err := url.Parse(env.HubB.Public.URL)
	require.NoError(t, err)
	p := &msgForwardRRProxy{
		targets: []*url.URL{a, b},
		hits:    make([]atomic.Int64, 2),
	}
	s := httptest.NewServer(p)
	t.Cleanup(s.Close)
	return p, s.URL
}

type receivedBrokerMsg struct {
	MessageID     string
	Message       string
	DeliveryText  string
	Interrupt     bool
	StructuredMsg *messages.StructuredMessage
}

// startHABrokerControlChannel connects a real runtimebroker.ControlChannelClient
// to node (control-channel-only broker, Endpoint == "") with handler serving
// tunneled HTTP requests, and waits until node owns the control channel and the
// store affinity row reflects it.
func startHABrokerControlChannel(t *testing.T, env *conduitHAEnv, node *conduitHANode, handler http.Handler) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cc := runtimebroker.NewControlChannelClient(runtimebroker.ControlChannelConfig{
		HubEndpoint:         node.Public.URL,
		BrokerID:            env.BrokerID,
		SecretKey:           env.BrokerSecret,
		ReconnectInitial:    10 * time.Millisecond,
		ReconnectMax:        50 * time.Millisecond,
		ReconnectMultiplier: 2,
		PingInterval:        30 * time.Second,
		PongWait:            60 * time.Second,
		WriteWait:           10 * time.Second,
	}, handler, nil, "ha-msg-test", slog.Default())

	go func() { _ = cc.Connect(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = cc.Close()
	})

	require.Eventually(t, func() bool {
		if !cc.IsConnected() || !node.Server.controlChannel.IsConnected(env.BrokerID) {
			return false
		}
		b, err := node.Store.GetRuntimeBroker(context.Background(), env.BrokerID)
		if err != nil || b == nil || b.ConnectedHubID == nil {
			return false
		}
		return *b.ConnectedHubID == node.Server.InstanceID() && !b.LastHeartbeat.IsZero()
	}, 10*time.Second, 20*time.Millisecond, "broker control channel did not connect and claim affinity on %s", node.InstanceID)
}

// listenCmdBusPayloads opens a dedicated Postgres LISTEN connection on
// scion_broker_cmd and returns a getter for every NOTIFY payload observed.
func listenCmdBusPayloads(t *testing.T, dsn string) func() []string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "LISTEN "+pgCommandChannel)
	require.NoError(t, err)

	var (
		mu       sync.Mutex
		payloads []string
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			waitCtx, wcancel := context.WithTimeout(ctx, 100*time.Millisecond)
			n, err := conn.WaitForNotification(waitCtx)
			wcancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				continue
			}
			mu.Lock()
			payloads = append(payloads, n.Payload)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = conn.Close(context.Background())
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), payloads...)
	}
}

// TestConduitHA_MessageForward_RoundRobinLB exercises Option A1 end-to-end on
// real PostgreSQL 17 with two HA hubs behind a round-robin load balancer and a
// control-channel-only broker attached to Hub A:
//   - User POST /api/v1/agents/{id}/message requests landing on both Hub A and
//     non-owning Hub B return HTTP 200, deliver over Conduit exactly once, and
//     leave every message row in dispatch_state="delivered" (none "failed").
//   - Agent-to-agent DM landing on non-owning Hub B succeeds (HTTP 200),
//     preserves StructuredMessage, delivers once, and ends "delivered".
//   - A 16,000-char body message landing on non-owning Hub B arrives intact
//     with no truncation while scion_broker_cmd NOTIFY payloads stay tiny
//     (<256 bytes, well under Postgres's 8000-byte limit).
func TestConduitHA_MessageForward_RoundRobinLB(t *testing.T) {
	env := newConduitHAEnv(t)
	guardSciontoolLog()
	env.HubA.EnableBrokerRouting(t)
	env.HubB.EnableBrokerRouting(t)

	// Start fake agent on Hub B (cross-node from broker on Hub A) and Conduit
	// broker on Hub A so DeliverMessage exercises real Conduit row binding.
	env.StartAgent(t, env.HubB)
	broker := env.StartBroker(t, env.HubA, conduit.RPCHandlerFunc(func(_ context.Context, _ *conduitv1.RpcRequest) *conduitv1.RpcResponse {
		return &conduitv1.RpcResponse{Status: http.StatusOK}
	}))

	// Observe all NOTIFY payloads on scion_broker_cmd.
	getNotifyPayloads := listenCmdBusPayloads(t, env.DSN)

	var (
		recvMu   sync.Mutex
		recvByID = make(map[string][]receivedBrokerMsg)
	)
	brokerHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/message") {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Message       string                      `json:"message"`
			DeliveryText  string                      `json:"delivery_text"`
			Interrupt     bool                        `json:"interrupt"`
			StructuredMsg *messages.StructuredMessage `json:"structured_message"`
			MessageID     string                      `json:"message_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		msgText := req.Message
		if msgText == "" && req.StructuredMsg != nil {
			msgText = req.StructuredMsg.Msg
		}
		deliverText := req.DeliveryText
		if deliverText == "" {
			deliverText = msgText
		}
		recvMu.Lock()
		recvByID[req.MessageID] = append(recvByID[req.MessageID], receivedBrokerMsg{
			MessageID:     req.MessageID,
			Message:       msgText,
			DeliveryText:  deliverText,
			Interrupt:     req.Interrupt,
			StructuredMsg: req.StructuredMsg,
		})
		recvMu.Unlock()

		// Deliver the message through Conduit /deliver so the hub binds and
		// transitions the persisted row to "delivered".
		if req.MessageID != "" {
			text := deliverText
			status, _, err := broker.DeliverMessage(r.Context(), env.Agent.ID, &agentcontrol.DeliverRequest{
				V:          1,
				DeliveryID: "del-" + uuid.NewString()[:8],
				MessageIDs: []string{req.MessageID},
				Op:         agentcontrol.OpPaste,
				Text:       &text,
				DeadlineMS: 10000,
				SubmitKeys: []string{"Enter"},
			})
			if err != nil || status != http.StatusOK {
				http.Error(w, fmt.Sprintf("conduit deliver failed: status=%d err=%v", status, err), http.StatusBadGateway)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	startHABrokerControlChannel(t, env, env.HubA, brokerHandler)

	lb, lbURL := newMsgForwardLB(t, env)
	ownerTok := haUserToken(t, env.HubA, env.Owner)
	httpClient := &http.Client{Timeout: 15 * time.Second}

	postMessage := func(t *testing.T, baseURL, authHeader, agentID, text string) (int, MessageDeliveryResponse) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"message": text})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
			baseURL+"/api/v1/agents/"+agentID+"/message", bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authHeader)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var out MessageDeliveryResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. Round-robin LB: 8 user POSTs (4 hit Hub A, 4 hit non-owning Hub B).
	const totalPosts = 8
	var msgIDs []string
	for i := 0; i < totalPosts; i++ {
		body := fmt.Sprintf("lb-message-%02d", i)
		status, out := postMessage(t, lbURL, "Bearer "+ownerTok, env.Agent.ID, body)
		require.Equal(t, http.StatusOK, status, "POST %d through LB must return 200 (not 504)", i)
		require.NotEmpty(t, out.MessageID)
		msgIDs = append(msgIDs, out.MessageID)
	}
	assert.Equal(t, int64(totalPosts/2), lb.hits[0].Load(), "half of LB requests must hit Hub A")
	assert.Equal(t, int64(totalPosts/2), lb.hits[1].Load(), "half of LB requests must hit non-owning Hub B")

	// Verify every row is "delivered" and delivered to the broker exactly once.
	for _, id := range msgIDs {
		row, err := env.HubA.Store.GetMessage(context.Background(), id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDelivered, row.DispatchState, "message %s must end delivered", id)

		recvMu.Lock()
		got := recvByID[id]
		recvMu.Unlock()
		require.Len(t, got, 1, "message %s must be delivered to broker exactly once", id)
	}

	// 2. Agent-to-agent DM landing directly on non-owning Hub B.
	senderSlug := "sender-" + uuid.NewString()[:6]
	senderAgent := &store.Agent{
		ID:              tid(senderSlug),
		Slug:            senderSlug,
		Name:            "Sender Agent",
		ProjectID:       env.Project.ID,
		OwnerID:         env.Owner.ID(),
		Ancestry:        []string{env.Owner.ID()},
		RuntimeBrokerID: env.BrokerID,
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, env.HubA.Store.CreateAgent(context.Background(), senderAgent))
	senderTok, err := env.HubA.Server.GenerateAgentToken(senderAgent.ID, env.Project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	dmStatus, dmOut := postMessage(t, env.HubB.Public.URL, "Bearer "+senderTok, env.Agent.ID, "hello from peer agent")
	require.Equal(t, http.StatusOK, dmStatus, "agent-to-agent DM on non-owning Hub B must succeed")
	require.NotEmpty(t, dmOut.MessageID)
	dmRow, err := env.HubA.Store.GetMessage(context.Background(), dmOut.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDelivered, dmRow.DispatchState)

	recvMu.Lock()
	dmGot := recvByID[dmOut.MessageID]
	recvMu.Unlock()
	require.Len(t, dmGot, 1)
	require.NotNil(t, dmGot[0].StructuredMsg, "StructuredMessage must be preserved across cross-hub forward")
	assert.Equal(t, "agent:"+senderSlug, dmGot[0].StructuredMsg.Sender)
	assert.Contains(t, dmGot[0].DeliveryText, "hello from peer agent")

	// 3. Maximal 16,000-char body on non-owning Hub B + NOTIFY payload size check.
	bigBody := strings.Repeat("Z", 16000)
	bigStatus, bigOut := postMessage(t, env.HubB.Public.URL, "Bearer "+ownerTok, env.Agent.ID, bigBody)
	require.Equal(t, http.StatusOK, bigStatus, "16,000-char message on non-owning Hub B must succeed")
	require.NotEmpty(t, bigOut.MessageID)
	bigRow, err := env.HubA.Store.GetMessage(context.Background(), bigOut.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDelivered, bigRow.DispatchState)

	recvMu.Lock()
	bigGot := recvByID[bigOut.MessageID]
	recvMu.Unlock()
	require.Len(t, bigGot, 1)
	assert.Contains(t, bigGot[0].DeliveryText, bigBody, "16,000-char body must arrive without truncation")

	// Assert scion_broker_cmd NOTIFY payloads stayed tiny (<256 bytes, never args).
	notifyPayloads := getNotifyPayloads()
	require.NotEmpty(t, notifyPayloads, "expected scion_broker_cmd NOTIFY signals for non-owning hub posts")
	for _, p := range notifyPayloads {
		assert.Less(t, len(p), 256, "scion_broker_cmd NOTIFY payload must never carry args (PG 8000-byte cap)")
		assert.NotContains(t, p, "ZZZZZZZZ", "NOTIFY payload must never contain message body")
	}
}

// TestConduitHA_MessageForward_TimeoutAndTypedError verifies on real PG17:
//   - A caller timeout on non-owning Hub B while Hub A's broker call is blocked
//     returns ErrBrokerTimeout without retrying or duplicating delivery.
//   - A typed broker error (404 agent_not_found) on Hub A propagates back
//     through broker_dispatch so non-owning Hub B answers HTTP 409.
func TestConduitHA_MessageForward_TimeoutAndTypedError(t *testing.T) {
	env := newConduitHAEnv(t)
	guardSciontoolLog()
	env.HubA.EnableBrokerRouting(t)
	env.HubB.EnableBrokerRouting(t)

	var (
		blockGate   = make(chan struct{})
		mode        atomic.Int32 // 0 = block until blockGate, 1 = return 404 agent_not_found
		brokerCalls atomic.Int32
	)
	t.Cleanup(func() {
		select {
		case <-blockGate:
		default:
			close(blockGate)
		}
	})

	brokerHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/message") {
			http.NotFound(w, r)
			return
		}
		brokerCalls.Add(1)
		if mode.Load() == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"agent_not_found","message":"agent not running"}}`))
			return
		}
		select {
		case <-blockGate:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	})

	startHABrokerControlChannel(t, env, env.HubA, brokerHandler)

	// 1. Timeout on non-owning Hub B while broker is blocked on Hub A:
	//    must return ErrBrokerTimeout and NOT retry / duplicate delivery.
	msgID := env.CreateMessage(t, store.MessageDispatchDispatched, "slow-msg")
	shortCtx, cancel := context.WithTimeout(withDispatchMessageID(context.Background(), msgID), 400*time.Millisecond)
	defer cancel()

	err := dispatchWithBrokerRetry(shortCtx, env.HubB.Server.deliveryMarker(), nil,
		env.HubB.Server.GetDispatcher(), env.Agent, "slow-msg", false, &messages.StructuredMessage{
			Version:         messages.Version,
			Timestamp:       time.Now().UTC().Format(time.RFC3339),
			Sender:          "user:owner",
			Recipient:       "agent:" + env.Agent.Slug,
			Msg:             "slow-msg",
			Type:            messages.TypeInstruction,
			StoredMessageID: msgID,
		})
	require.ErrorIs(t, err, ErrBrokerTimeout)
	require.NoError(t, env.HubB.Server.markFailed(context.Background(), msgID, err.Error()))
	close(blockGate)

	// Give Hub A a moment to unwind the blocked handler and verify at most 1 call.
	time.Sleep(150 * time.Millisecond)
	assert.LessOrEqual(t, brokerCalls.Load(), int32(1), "caller timeout must never cause a second broker dispatch")

	row, err := env.HubA.Store.GetMessage(context.Background(), msgID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, row.DispatchState)

	// 2. Typed broker 404 agent_not_found propagates through broker_dispatch as HTTP 409.
	mode.Store(1)
	ownerTok := haUserToken(t, env.HubA, env.Owner)
	payload, err := json.Marshal(map[string]any{"message": "to-missing-container"})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		env.HubB.Public.URL+"/api/v1/agents/"+env.Agent.ID+"/message", bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+ownerTok)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusConflict, resp.StatusCode, "broker 404 agent_not_found must map to 409 across cross-hub forward")
}

// startHABrokerControlChannelFor connects a control-channel-only broker with
// explicit brokerID and secret to node and waits until affinity is claimed.
func startHABrokerControlChannelFor(t *testing.T, node *conduitHANode, brokerID string, secret []byte, handler http.Handler) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cc := runtimebroker.NewControlChannelClient(runtimebroker.ControlChannelConfig{
		HubEndpoint:         node.Public.URL,
		BrokerID:            brokerID,
		SecretKey:           secret,
		ReconnectInitial:    10 * time.Millisecond,
		ReconnectMax:        50 * time.Millisecond,
		ReconnectMultiplier: 2,
		PingInterval:        30 * time.Second,
		PongWait:            60 * time.Second,
		WriteWait:           10 * time.Second,
	}, handler, nil, "ha-msg-test", slog.Default())

	go func() { _ = cc.Connect(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = cc.Close()
	})

	require.Eventually(t, func() bool {
		if !cc.IsConnected() || !node.Server.controlChannel.IsConnected(brokerID) {
			return false
		}
		b, err := node.Store.GetRuntimeBroker(context.Background(), brokerID)
		if err != nil || b == nil || b.ConnectedHubID == nil {
			return false
		}
		return *b.ConnectedHubID == node.Server.InstanceID() && !b.LastHeartbeat.IsZero()
	}, 10*time.Second, 20*time.Millisecond, "broker %s control channel did not connect and claim affinity on %s", brokerID, node.InstanceID)
}

// TestConduitHA_MessageForward_ConcurrencyAndBrokerIsolation verifies on real
// PG17 that cross-hub message forwarding does not suffer head-of-line blocking:
//   - (a) 5 concurrent sends through non-owning Hub B to a broker with a 2s
//     handler complete in ~1 broker latency (<5s) and the broker observes >1
//     request in flight simultaneously.
//   - (b) A blocked message to broker X on owning Hub A does not delay a
//     cross-hub send to broker Y on the same owning Hub A.
func TestConduitHA_MessageForward_ConcurrencyAndBrokerIsolation(t *testing.T) {
	env := newConduitHAEnv(t)
	guardSciontoolLog()
	env.HubA.EnableBrokerRouting(t)
	env.HubB.EnableBrokerRouting(t)

	var (
		inflightX    atomic.Int32
		maxInflightX atomic.Int32
		blockX       atomic.Bool
		xEntered     = make(chan struct{}, 1)
		xRelease     = make(chan struct{})
	)
	t.Cleanup(func() {
		select {
		case <-xRelease:
		default:
			close(xRelease)
		}
	})

	handlerX := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/message") {
			http.NotFound(w, r)
			return
		}
		if blockX.Load() {
			select {
			case xEntered <- struct{}{}:
			default:
			}
			select {
			case <-xRelease:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		cur := inflightX.Add(1)
		for {
			prev := maxInflightX.Load()
			if cur <= prev || maxInflightX.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inflightX.Add(-1)
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	})
	startHABrokerControlChannel(t, env, env.HubA, handlerX)

	ownerTok := haUserToken(t, env.HubA, env.Owner)
	client := &http.Client{Timeout: 15 * time.Second}
	postToHubB := func(agentID, text string) (int, error) {
		payload, err := json.Marshal(map[string]any{"message": text})
		if err != nil {
			return 0, err
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
			env.HubB.Public.URL+"/api/v1/agents/"+agentID+"/message", bytes.NewReader(payload))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+ownerTok)
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		return resp.StatusCode, nil
	}

	// (a) 5 concurrent sends through non-owning Hub B with a 2s broker handler.
	const nConcurrent = 5
	codes := make([]int, nConcurrent)
	errs := make([]error, nConcurrent)
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < nConcurrent; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			codes[idx], errs[idx] = postToHubB(env.Agent.ID, fmt.Sprintf("concurrent-%d", idx))
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	for i := 0; i < nConcurrent; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, http.StatusOK, codes[i], "concurrent send %d must return 200", i)
	}
	assert.Greater(t, maxInflightX.Load(), int32(1), "owning hub must dispatch concurrent forwarded messages in parallel")
	assert.Less(t, elapsed, 5*time.Second, "5 concurrent 2s sends must finish in ~1 broker latency, not serially (~10s); took %v", elapsed)

	// (b) Cross-broker isolation: seed a second control-channel-only broker Y
	// on the same owning Hub A, block broker X, and verify a send to broker Y
	// through non-owning Hub B completes promptly.
	ctx := context.Background()
	brokerYID := tid("conduit-ha-broker-y")
	require.NoError(t, env.HubA.Store.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:      brokerYID,
		Name:    "Conduit HA Broker Y",
		Slug:    "conduit-ha-broker-y",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}))
	keyYB64, err := env.HubA.Server.brokerAuthService.GenerateAndStoreSecret(ctx, brokerYID)
	require.NoError(t, err)
	secretY, err := base64.StdEncoding.DecodeString(keyYB64)
	require.NoError(t, err)
	agentY := &store.Agent{
		ID:              tid("conduit-ha-agent-y"),
		Slug:            "conduit-ha-agent-y",
		Name:            "Conduit HA Agent Y",
		ProjectID:       env.Project.ID,
		OwnerID:         env.Owner.ID(),
		Ancestry:        []string{env.Owner.ID()},
		RuntimeBrokerID: brokerYID,
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, env.HubA.Store.CreateAgent(ctx, agentY))

	handlerY := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/message") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	startHABrokerControlChannelFor(t, env.HubA, brokerYID, secretY, handlerY)

	blockX.Store(true)
	blockedDone := make(chan int, 1)
	go func() {
		code, _ := postToHubB(env.Agent.ID, "blocked-on-x")
		blockedDone <- code
	}()
	select {
	case <-xEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked message never reached broker X")
	}

	yStart := time.Now()
	yCode, yErr := postToHubB(agentY.ID, "fast-on-y")
	yElapsed := time.Since(yStart)
	require.NoError(t, yErr)
	assert.Equal(t, http.StatusOK, yCode, "send to broker Y must succeed while broker X is blocked")
	assert.Less(t, yElapsed, 3*time.Second, "send to broker Y must not be delayed by blocked broker X; took %v", yElapsed)

	close(xRelease)
	select {
	case code := <-blockedDone:
		assert.Equal(t, http.StatusOK, code)
	case <-time.After(5 * time.Second):
		t.Fatal("blocked message on broker X did not finish after release")
	}
}
