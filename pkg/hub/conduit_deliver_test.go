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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/control"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// okTmux is a deliver-message Runner where every tmux command succeeds.
type okTmux struct {
	mu    sync.Mutex
	calls int
}

func (o *okTmux) Run(context.Context, []string, io.Reader) (string, error) {
	o.mu.Lock()
	o.calls++
	o.mu.Unlock()
	return "", nil
}

// deliverFixture is a hub with conduit and hub.conduit_deliver on, its
// launched agent's broker, and message rows addressed to that agent.
type deliverFixture struct {
	*ptyConduitFixture
	broker string
}

func newDeliverFixture(t *testing.T) *deliverFixture {
	t.Helper()
	f := &deliverFixture{ptyConduitFixture: newPTYConduitFixture(t)}
	f.broker = f.launched.RuntimeBrokerID
	setHubExperiments(t, f.srv, map[string]bool{conduitExperiment: true, experiments.ConduitDeliver: true})
	return f
}

// msg persists a message row to the launched agent in state.
func (f *deliverFixture) msg(t *testing.T, state string) string {
	t.Helper()
	m := &store.Message{
		ID: uuid.NewString(), ProjectID: f.launched.ProjectID, Sender: "user:alice", SenderID: uuid.NewString(),
		Recipient: "agent:" + f.launched.Slug, RecipientID: f.launched.ID, Msg: "hello", Type: "instruction",
		AgentID: f.launched.ID, DispatchState: state,
	}
	require.NoError(t, f.store.CreateMessage(context.Background(), m))
	return m.ID
}

func (f *deliverFixture) state(t *testing.T, id string) string {
	t.Helper()
	m, err := f.store.GetMessage(context.Background(), id)
	require.NoError(t, err)
	return m.DispatchState
}

func deliverReq(deliveryID string, ids ...string) agentcontrol.DeliverRequest {
	text := "hello"
	return agentcontrol.DeliverRequest{
		V: 1, DeliveryID: deliveryID, MessageIDs: ids, Op: agentcontrol.OpPaste, Text: &text,
		DeadlineMS: 92000, SubmitKeys: []string{"Enter"},
	}
}

// postDeliver calls the /deliver route through the broker routing, as the
// broker identity callerBroker ("" for none).
func (f *deliverFixture) postDeliver(t *testing.T, callerBroker, agentID string, body any) (int, agentcontrol.DeliverResponse) {
	t.Helper()
	raw, ok := body.([]byte)
	if !ok {
		var err error
		raw, err = json.Marshal(body)
		require.NoError(t, err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+f.broker+"/agents/"+agentID+"/deliver", bytes.NewReader(raw))
	if callerBroker != "" {
		r = r.WithContext(contextWithBrokerIdentity(r.Context(), NewBrokerIdentity(callerBroker)))
	}
	rr := httptest.NewRecorder()
	f.srv.handleRuntimeBrokerRoutes(rr, r)
	var resp agentcontrol.DeliverResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	return rr.Code, resp
}

// capture records what reached the agent's control handler.
type capture struct {
	mu   sync.Mutex
	reqs []*conduitv1.RpcRequest
}

func (c *capture) wrap(status int, body string) func(conduit.RPCHandler) conduit.RPCHandler {
	return func(next conduit.RPCHandler) conduit.RPCHandler {
		return conduit.RPCHandlerFunc(func(ctx context.Context, req *conduitv1.RpcRequest) *conduitv1.RpcResponse {
			c.mu.Lock()
			c.reqs = append(c.reqs, req)
			c.mu.Unlock()
			if status == 0 {
				return next.HandleRPC(ctx, req)
			}
			return &conduitv1.RpcResponse{Status: int32(status), Body: []byte(body)}
		})
	}
}

func (c *capture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reqs)
}

// newDeliverTestOptions builds hermetic control.DeliverOptions isolated from
// container env (SCION_HARNESS_READY, SCION_HARNESS_DELIVERY) and container
// state files under /tmp and $HOME so conduit delivery tests run identically
// in agent sandboxes and CI.
func newDeliverTestOptions(t *testing.T, tm tmuxdeliver.Runner) *control.DeliverOptions {
	t.Helper()
	dir := t.TempDir()
	return &control.DeliverOptions{
		Runner:                tm,
		Getenv:                func(string) string { return "" },
		InitRunPath:           filepath.Join(dir, "init-run"),
		ReadyMarkerPath:       filepath.Join(dir, "ready"),
		ReadyTimedOutPath:     filepath.Join(dir, "ready-timed-out"),
		PromptEventsPath:      filepath.Join(dir, "prompt-events"),
		LockPath:              filepath.Join(dir, "deliver.lock"),
		AgentInfoPath:         filepath.Join(dir, "agent-info.json"),
		StatusRelaySocketPath: filepath.Join(dir, "status-relay.sock"),
	}
}

// startDeliverAgent connects the launched agent with deliver-message
// registered; status 0 serves the real route, anything else answers that
// status and body.
func (f *deliverFixture) startDeliverAgent(t *testing.T, status int, body string) (*capture, *okTmux) {
	t.Helper()
	c := &capture{}
	tm := &okTmux{}
	f.startControlAgentWithDeliver(t, f.public.URL, true, newDeliverTestOptions(t, tm), c.wrap(status, body))
	return c, tm
}

// TestBrokerAgentDeliver_Authorization: the experiment, the broker
// identity and the agent's assignment are checked before anything else,
// each with a passing control.
func TestBrokerAgentDeliver_Authorization(t *testing.T) {
	f := newDeliverFixture(t)
	c, _ := f.startDeliverAgent(t, 0, "")
	id := f.msg(t, store.MessageDispatchDispatched)

	setHubExperiments(t, f.srv, map[string]bool{conduitExperiment: true, experiments.ConduitDeliver: false})
	code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d0", id))
	assert.Equal(t, http.StatusNotFound, code, "experiment off")
	setHubExperiments(t, f.srv, map[string]bool{conduitExperiment: false, experiments.ConduitDeliver: true})
	code, _ = f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d0", id))
	assert.Equal(t, http.StatusNotFound, code, "hub.conduit off")
	setHubExperiments(t, f.srv, map[string]bool{conduitExperiment: true, experiments.ConduitDeliver: true})

	code, _ = f.postDeliver(t, "", f.launched.ID, deliverReq("d0", id))
	assert.Equal(t, http.StatusForbidden, code, "no broker identity")
	code, _ = f.postDeliver(t, uuid.NewString(), f.launched.ID, deliverReq("d0", id))
	assert.Equal(t, http.StatusForbidden, code, "another broker's HMAC")

	other := *f.launched
	other.ID, other.Slug, other.RuntimeBrokerID = uuid.NewString(), "other", uuid.NewString()
	other.RunID = ""
	require.NoError(t, f.store.CreateAgent(context.Background(), &other))
	code, _ = f.postDeliver(t, f.broker, other.ID, deliverReq("d0", id))
	assert.Equal(t, http.StatusForbidden, code, "agent assigned to another broker")
	assert.Equal(t, 0, c.count(), "nothing reached the agent")
	assert.Equal(t, store.MessageDispatchDispatched, f.state(t, id))

	code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d0", id))
	require.Equal(t, http.StatusOK, code, "positive control")
	assert.Equal(t, agentcontrol.OutcomeDelivered, resp.Outcome)
}

// TestBrokerAgentDeliver_Delivered: the hub binds the rows, overwrites
// broker_id and not_after_unix_ms, calls exactly deliver-message, and
// records delivered; a same-id replay returns the stored outcome without
// calling the agent.
func TestBrokerAgentDeliver_Delivered(t *testing.T) {
	f := newDeliverFixture(t)
	c, tm := f.startDeliverAgent(t, 0, "")
	a, b := f.msg(t, store.MessageDispatchDispatched), f.msg(t, store.MessageDispatchDispatched)
	req := deliverReq("d1", a, b)
	req.BrokerID = "forged-broker"
	req.NotAfterUnixMS = 1
	before := time.Now()
	code, resp := f.postDeliver(t, f.broker, f.launched.ID, req)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, agentcontrol.OutcomeDelivered, resp.Outcome)
	assert.False(t, resp.Replayed)
	assert.Equal(t, store.MessageDispatchDelivered, f.state(t, a))
	assert.Equal(t, store.MessageDispatchDelivered, f.state(t, b))
	assert.Positive(t, tm.calls)

	require.Equal(t, 1, c.count())
	got := c.reqs[0]
	assert.Equal(t, "/v1/control/deliver-message", got.GetPath())
	assert.Equal(t, "application/json", got.GetHeaders()["Content-Type"])
	var sent agentcontrol.DeliverRequest
	require.NoError(t, json.Unmarshal(got.GetBody(), &sent))
	assert.Equal(t, f.broker, sent.BrokerID, "broker_id overwritten by the hub")
	notAfter := time.UnixMilli(sent.NotAfterUnixMS)
	assert.WithinDuration(t, before.Add(92*time.Second), notAfter, 5*time.Second, "not_after set by the hub")

	code, resp = f.postDeliver(t, f.broker, f.launched.ID, req)
	require.Equal(t, http.StatusOK, code)
	assert.True(t, resp.Replayed)
	assert.Equal(t, agentcontrol.OutcomeDelivered, resp.Outcome)
	assert.Equal(t, 1, c.count(), "the replay did not call the agent")
}

// TestBrokerAgentDeliver_BindRules: rows bound to another delivery, a
// mixed set, unknown or other-agent rows and empty ids never reach the
// agent.
func TestBrokerAgentDeliver_BindRules(t *testing.T) {
	f := newDeliverFixture(t)
	c, _ := f.startDeliverAgent(t, 200, `{"outcome":"partial","stage":"submit"}`)
	a := f.msg(t, store.MessageDispatchDispatched)
	code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", a))
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, agentcontrol.OutcomePartial, resp.Outcome)
	assert.Equal(t, store.MessageDispatchPartial, f.state(t, a))
	require.Equal(t, 1, c.count())

	code, resp = f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d2", a))
	assert.Equal(t, http.StatusConflict, code, "another id on a final row")
	assert.Equal(t, agentcontrol.OutcomeBound, resp.Outcome)
	code, resp = f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", a))
	assert.Equal(t, http.StatusOK, code)
	assert.True(t, resp.Replayed, "same id on a final row replays")
	assert.Equal(t, agentcontrol.OutcomePartial, resp.Outcome)

	mixedOK, mixedBad := f.msg(t, store.MessageDispatchDispatched), f.msg(t, store.MessageDispatchFailed)
	code, _ = f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d3", mixedOK, mixedBad))
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, store.MessageDispatchDispatched, f.state(t, mixedOK), "the whole bind rolled back")

	code, resp = f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d4", uuid.NewString()))
	assert.Equal(t, http.StatusBadRequest, code, "unknown message id")
	assert.Equal(t, agentcontrol.FieldMessageIDs, resp.Field)

	code, _ = f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d5"))
	assert.Equal(t, http.StatusBadRequest, code, "empty message_ids")

	// The request cannot name a route, a path or a target.
	for _, field := range []string{"route", "path", "target", "argv"} {
		var m map[string]any
		raw, _ := json.Marshal(deliverReq("d6", mixedOK))
		_ = json.Unmarshal(raw, &m)
		m[field] = "exec-start"
		code, resp = f.postDeliver(t, f.broker, f.launched.ID, m)
		assert.Equal(t, http.StatusBadRequest, code, field)
		assert.Equal(t, agentcontrol.FieldBody, resp.Field, field)
	}
	assert.Equal(t, 1, c.count(), "no refused request reached the agent")
}

// TestBrokerAgentDeliver_PendingRowBinds (G1): an interrupt DM is delivered
// inside the broker call, while its row is still pending.
func TestBrokerAgentDeliver_PendingRowBinds(t *testing.T) {
	f := newDeliverFixture(t)
	f.startDeliverAgent(t, 0, "")
	id := f.msg(t, store.MessageDispatchPending)
	req := deliverReq("d1", id)
	req.Op = agentcontrol.OpInterruptPaste
	req.InterruptKeys = []string{"C-c"}
	code, resp := f.postDeliver(t, f.broker, f.launched.ID, req)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, agentcontrol.OutcomeDelivered, resp.Outcome)
	assert.Equal(t, store.MessageDispatchDelivered, f.state(t, id))
}

// TestBrokerAgentDeliver_NothingPastedUnbinds: every answer that proves
// nothing was pasted returns the rows to dispatched, so a retry or the
// exec path can proceed; the agent's answer is passed through.
func TestBrokerAgentDeliver_NothingPastedUnbinds(t *testing.T) {
	cases := []struct {
		status int
		body   string
	}{
		{400, `{"outcome":"invalid","field":"text"}`},
		{404, `404 page not found`},
		{408, `{"outcome":"expired_before_paste"}`},
		{409, `{"outcome":"busy"}`},
		{413, ``},
		{422, `{"outcome":"not_delivered","stage":"target"}`},
		{422, `{"outcome":"out_of_bounds","field":"ready.settle"}`},
		{429, ``},
		{501, ``},
		{503, ``},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%d_case%d", tc.status, i), func(t *testing.T) {
			f := newDeliverFixture(t)
			f.startDeliverAgent(t, tc.status, tc.body)
			id := f.msg(t, store.MessageDispatchDispatched)
			code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
			assert.Equal(t, tc.status, code)
			assert.NotEmpty(t, resp.Outcome, "the broker always gets an outcome")
			assert.Equal(t, store.MessageDispatchDispatched, f.state(t, id))
			// After the unbind the rows bind again.
			code, _ = f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d2", id))
			assert.Equal(t, tc.status, code, "a retry binds again")
		})
	}
	t.Run("no session", func(t *testing.T) {
		f := newDeliverFixture(t)
		id := f.msg(t, store.MessageDispatchDispatched)
		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
		assert.Equal(t, http.StatusServiceUnavailable, code)
		assert.Equal(t, deliverOutcomeNotReached, resp.Outcome)
		assert.Equal(t, store.MessageDispatchDispatched, f.state(t, id))
	})
	t.Run("route not advertised", func(t *testing.T) {
		f := newDeliverFixture(t)
		ca := f.startControlAgent(t, f.public.URL, true, nil) // rotate-token only
		id := f.msg(t, store.MessageDispatchDispatched)
		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
		assert.Equal(t, http.StatusServiceUnavailable, code)
		assert.Equal(t, deliverOutcomeNotReached, resp.Outcome)
		assert.Equal(t, store.MessageDispatchDispatched, f.state(t, id))
		assert.Zero(t, ca.rpcs.Load())
	})
}

// TestBrokerAgentDeliver_MayHavePasted: in_progress, unexpected answers and
// a timeout after send leave the rows partial, never dispatched.
func TestBrokerAgentDeliver_MayHavePasted(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		wantCode   int
	}{
		{"in progress", `{"outcome":"in_progress"}`, 409, 409},
		{"500", `boom`, 500, http.StatusBadGateway},
		{"200 without outcome", `{}`, 200, http.StatusBadGateway},
		{"200 not json", `ok`, 200, http.StatusBadGateway},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliverFixture(t)
			f.startDeliverAgent(t, tc.status, tc.body)
			id := f.msg(t, store.MessageDispatchDispatched)
			code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
			assert.Equal(t, tc.wantCode, code)
			assert.Equal(t, store.MessageDispatchPartial, f.state(t, id))
		})
	}
	t.Run("timeout after send", func(t *testing.T) {
		orig := hubDeliverTimeout
		hubDeliverTimeout = 300 * time.Millisecond
		t.Cleanup(func() { hubDeliverTimeout = orig })
		f := newDeliverFixture(t)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		f.startControlAgentWithDeliver(t, f.public.URL, true, newDeliverTestOptions(t, &okTmux{}), func(conduit.RPCHandler) conduit.RPCHandler {
			return conduit.RPCHandlerFunc(func(ctx context.Context, _ *conduitv1.RpcRequest) *conduitv1.RpcResponse {
				select {
				case <-release:
				case <-ctx.Done():
				}
				return &conduitv1.RpcResponse{Status: 200}
			})
		})
		id := f.msg(t, store.MessageDispatchDispatched)
		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
		assert.Equal(t, http.StatusGatewayTimeout, code)
		assert.Equal(t, deliverOutcomeUnknown, resp.Outcome)
		assert.Equal(t, store.MessageDispatchPartial, f.state(t, id))
	})
}

// TestBrokerAgentDeliver_StaleSweep: a row left delivering past 220 s
// becomes partial on the broker message sweep, never dispatched; a fresh
// one is left alone.
func TestBrokerAgentDeliver_StaleSweep(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := context.Background()
	stale, fresh := f.msg(t, store.MessageDispatchDispatched), f.msg(t, store.MessageDispatchDispatched)
	_, err := f.store.BindMessageDelivery(ctx, f.launched.ID, "old", []string{stale}, time.Now().Add(-5*time.Minute))
	require.NoError(t, err)
	_, err = f.store.BindMessageDelivery(ctx, f.launched.ID, "new", []string{fresh}, time.Now())
	require.NoError(t, err)
	f.srv.brokerMessageSweepHandler()(ctx)
	assert.Equal(t, store.MessageDispatchPartial, f.state(t, stale))
	assert.Equal(t, store.MessageDispatchDelivering, f.state(t, fresh))
}

// TestBrokerMessageFailures_PartialConduitRow (G5): a broker failure report
// fails a partial conduit row (so the sender is told), never a delivered
// one; the stored outcome still replays.
func TestBrokerMessageFailures_PartialConduitRow(t *testing.T) {
	f := newDeliverFixture(t)
	c, _ := f.startDeliverAgent(t, 200, `{"outcome":"partial","stage":"submit"}`)
	partial := f.msg(t, store.MessageDispatchDispatched)
	code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", partial))
	require.Equal(t, http.StatusOK, code)

	ctx := context.Background()
	delivered := f.msg(t, store.MessageDispatchDispatched)
	_, err := f.store.BindMessageDelivery(ctx, f.launched.ID, "d2", []string{delivered}, time.Now())
	require.NoError(t, err)
	_, err = f.store.FinishMessageDelivery(ctx, "d2", []string{delivered}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
	require.NoError(t, err)

	rr, resp := postMessageFailures(t, f.srv, f.broker, f.broker,
		messageDeliveryFailure{MessageID: partial, Reason: "partial delivery over conduit"},
		messageDeliveryFailure{MessageID: delivered, Reason: "late"})
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 1, resp.Marked)
	assert.Equal(t, store.MessageDispatchFailed, f.state(t, partial))
	assert.Equal(t, store.MessageDispatchDelivered, f.state(t, delivered))

	code, r2 := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", partial))
	assert.Equal(t, http.StatusOK, code)
	assert.True(t, r2.Replayed)
	assert.Equal(t, 1, c.count())
}

// TestBrokerAgentDeliver_LogsNoText: the hub's info line names sizes and
// the outcome, never the text.
func TestBrokerAgentDeliver_LogsNoText(t *testing.T) {
	f := newDeliverFixture(t)
	var buf bytes.Buffer
	f.srv.messageLog = slog.New(slog.NewJSONHandler(&buf, nil))
	f.startDeliverAgent(t, 0, "")
	id := f.msg(t, store.MessageDispatchDispatched)
	req := deliverReq("d1", id)
	text := "SENTINEL-HUB-TEXT-7353"
	req.Text = &text
	code, _ := f.postDeliver(t, f.broker, f.launched.ID, req)
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, buf.String(), "message delivery over conduit")
	assert.NotContains(t, buf.String(), "SENTINEL-HUB-TEXT")
	assert.False(t, strings.Contains(buf.String(), `"Enter"`))
}

// TestBrokerAgentDeliver_LogsObservabilityFields verifies that the hub's
// "message delivery over conduit" log line includes verified, verify, attempts,
// and harness for both JSON and text slog handlers (ptone/scion#12552).
func TestBrokerAgentDeliver_LogsObservabilityFields(t *testing.T) {
	ctx := context.Background()

	findDeliveryLog := func(t *testing.T, raw string) map[string]any {
		t.Helper()
		for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
			if line == "" {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				continue
			}
			if entry["msg"] == "message delivery over conduit" {
				return entry
			}
		}
		t.Fatalf("did not find %q log line in:\n%s", "message delivery over conduit", raw)
		return nil
	}

	t.Run("json handler verified true", func(t *testing.T) {
		f := newDeliverFixture(t)
		f.launched.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "antigravity"}
		require.NoError(t, f.store.UpdateAgent(ctx, f.launched))
		var buf bytes.Buffer
		origLog := f.srv.messageLog
		f.srv.messageLog = slog.New(slog.NewJSONHandler(&buf, nil))
		t.Cleanup(func() { f.srv.messageLog = origLog })
		f.startDeliverAgent(t, http.StatusOK, `{"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:model-start","attempts":2}`)
		id := f.msg(t, store.MessageDispatchDispatched)

		code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-log-1", id))
		require.Equal(t, http.StatusOK, code)

		entry := findDeliveryLog(t, buf.String())
		assert.Equal(t, true, entry["verified"])
		assert.Equal(t, "hook:model-start", entry["verify"])
		assert.Equal(t, float64(2), entry["attempts"])
		assert.Equal(t, "antigravity", entry["harness"])
	})

	t.Run("json handler busy verify false", func(t *testing.T) {
		f := newDeliverFixture(t)
		f.launched.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "claude"}
		require.NoError(t, f.store.UpdateAgent(ctx, f.launched))
		var buf bytes.Buffer
		origLog := f.srv.messageLog
		f.srv.messageLog = slog.New(slog.NewJSONHandler(&buf, nil))
		t.Cleanup(func() { f.srv.messageLog = origLog })
		f.startDeliverAgent(t, http.StatusOK, `{"outcome":"delivered","stage":"confirm","verified":false,"verify":"busy","attempts":1}`)
		id := f.msg(t, store.MessageDispatchDispatched)

		code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-log-2", id))
		require.Equal(t, http.StatusOK, code)

		entry := findDeliveryLog(t, buf.String())
		assert.Equal(t, false, entry["verified"])
		assert.Equal(t, "busy", entry["verify"])
		assert.Equal(t, float64(1), entry["attempts"])
		assert.Equal(t, "claude", entry["harness"])
	})

	t.Run("json handler nil verified", func(t *testing.T) {
		f := newDeliverFixture(t)
		f.launched.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "gemini-cli"}
		require.NoError(t, f.store.UpdateAgent(ctx, f.launched))
		var buf bytes.Buffer
		origLog := f.srv.messageLog
		f.srv.messageLog = slog.New(slog.NewJSONHandler(&buf, nil))
		t.Cleanup(func() { f.srv.messageLog = origLog })
		f.startDeliverAgent(t, http.StatusOK, `{"outcome":"delivered","stage":"submit"}`)
		id := f.msg(t, store.MessageDispatchDispatched)

		code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-log-3", id))
		require.Equal(t, http.StatusOK, code)

		entry := findDeliveryLog(t, buf.String())
		val, exists := entry["verified"]
		assert.True(t, exists, "verified key should be present")
		assert.Nil(t, val)
		assert.Equal(t, "", entry["verify"])
		assert.Equal(t, float64(0), entry["attempts"])
		assert.Equal(t, "gemini-cli", entry["harness"])
	})

	t.Run("text handler logs boolean not pointer", func(t *testing.T) {
		f := newDeliverFixture(t)
		f.launched.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "claude"}
		require.NoError(t, f.store.UpdateAgent(ctx, f.launched))
		var buf bytes.Buffer
		origLog := f.srv.messageLog
		f.srv.messageLog = slog.New(slog.NewTextHandler(&buf, nil))
		t.Cleanup(func() { f.srv.messageLog = origLog })
		f.startDeliverAgent(t, http.StatusOK, `{"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}`)
		id := f.msg(t, store.MessageDispatchDispatched)

		code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-log-4", id))
		require.Equal(t, http.StatusOK, code)

		out := buf.String()
		assert.Contains(t, out, `msg="message delivery over conduit"`)
		assert.Contains(t, out, "verified=true")
		assert.Contains(t, out, "verify=hook:prompt-submit")
		assert.Contains(t, out, "attempts=1")
		assert.Contains(t, out, "harness=claude")
	})
}

// TestBrokerAgentDeliver_ConcurrentSameIDHasOneOwner (review R1): while one
// call owns a delivery, a same-id duplicate (a re-send, or a call on
// another hub replica) gets 409 in_flight without reaching the agent, and
// can never unbind the rows. After the owner pastes, a fresh id is refused
// and the row is pasted exactly once.
func TestBrokerAgentDeliver_ConcurrentSameIDHasOneOwner(t *testing.T) {
	f := newDeliverFixture(t)
	tm := &okTmux{}
	entered, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	calls := 0
	f.startControlAgentWithDeliver(t, f.public.URL, true, newDeliverTestOptions(t, tm), func(next conduit.RPCHandler) conduit.RPCHandler {
		return conduit.RPCHandlerFunc(func(ctx context.Context, r *conduitv1.RpcRequest) *conduitv1.RpcResponse {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				close(entered)
				<-release
			} else {
				// Any later call would be a duplicate reaching the agent;
				// answer the kind of refusal that used to unbind.
				return &conduitv1.RpcResponse{Status: 503}
			}
			return next.HandleRPC(ctx, r)
		})
	})
	id := f.msg(t, store.MessageDispatchPending)
	done := make(chan int, 1)
	go func() {
		code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
		done <- code
	}()
	<-entered
	code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
	assert.Equal(t, http.StatusConflict, code, "duplicate while in flight")
	assert.Equal(t, agentcontrol.OutcomeInFlight, resp.Outcome, "an answer the broker never falls back on")
	assert.Equal(t, store.MessageDispatchDelivering, f.state(t, id), "the duplicate did not unbind")
	close(release)
	require.Equal(t, http.StatusOK, <-done)
	assert.Equal(t, store.MessageDispatchDelivered, f.state(t, id))

	code, resp = f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d2", id))
	assert.Equal(t, http.StatusConflict, code, "a fresh id must not paste a delivered row")
	assert.Equal(t, agentcontrol.OutcomeBound, resp.Outcome)
	mu.Lock()
	assert.Equal(t, 1, calls, "one call reached the agent")
	mu.Unlock()
	assert.Equal(t, 5, tm.calls, "exactly one five-step flush (has-session, load, copy-mode -q, paste, submit)")
}

// TestBrokerAgentDeliver_OwnerUnbindOnlyAfterDuplicateRefused (review R1,
// every unbinding status): when the owner's own call proves nothing was
// pasted, only the owner unbinds; a duplicate that arrived meanwhile was
// refused in_flight, and the owner's same-id retry then binds again.
func TestBrokerAgentDeliver_OwnerUnbindOnlyAfterDuplicateRefused(t *testing.T) {
	for _, status := range []int{408, 409, 413, 422, 429, 501, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			f := newDeliverFixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			body := `{"outcome":"busy"}`
			f.startControlAgentWithDeliver(t, f.public.URL, true, newDeliverTestOptions(t, &okTmux{}), func(conduit.RPCHandler) conduit.RPCHandler {
				return conduit.RPCHandlerFunc(func(context.Context, *conduitv1.RpcRequest) *conduitv1.RpcResponse {
					first := false
					once.Do(func() { first = true })
					if first {
						close(entered)
						<-release
					}
					return &conduitv1.RpcResponse{Status: int32(status), Body: []byte(body)}
				})
			})
			id := f.msg(t, store.MessageDispatchDispatched)
			done := make(chan int, 1)
			go func() {
				code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
				done <- code
			}()
			<-entered
			code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
			assert.Equal(t, http.StatusConflict, code)
			assert.Equal(t, agentcontrol.OutcomeInFlight, resp.Outcome)
			assert.Equal(t, store.MessageDispatchDelivering, f.state(t, id))
			close(release)
			assert.Equal(t, status, <-done)
			assert.Equal(t, store.MessageDispatchDispatched, f.state(t, id), "the owner unbinds")
		})
	}
}

// TestBrokerAgentDeliver_SizeLimitIs413 (review R3): text over the route
// limit, raw or JSON-encoded, and more than 64 ids are 413 too_large (the
// broker's exec fallback), never the permanent 400; nothing is bound.
func TestBrokerAgentDeliver_SizeLimitIs413(t *testing.T) {
	f := newDeliverFixture(t)
	c, _ := f.startDeliverAgent(t, 0, "")
	id := f.msg(t, store.MessageDispatchDispatched)
	raw := deliverReq("d1", id)
	big := strings.Repeat("x", agentcontrol.MaxDeliverText+1)
	raw.Text = &big
	encoded := deliverReq("d2", id)
	angle := strings.Repeat("<", 200*1024)
	encoded.Text = &angle
	ids := make([]string, 65)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	many := deliverReq("d3", ids...)
	for name, req := range map[string]agentcontrol.DeliverRequest{"raw text": raw, "encoded text": encoded, "65 ids": many} {
		code, resp := f.postDeliver(t, f.broker, f.launched.ID, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, code, name)
		assert.Equal(t, agentcontrol.OutcomeTooLarge, resp.Outcome, name)
	}
	assert.Equal(t, store.MessageDispatchDispatched, f.state(t, id))
	assert.Equal(t, 0, c.count())
}

// TestBrokerMessageFailures_NeverFailsDelivered (review R4): a failure
// report for a row the delivery finished as delivered changes nothing and
// sends no notice; one for a row still delivering wins, stores a
// replayable outcome, and the delivery's late finish loses.
func TestBrokerMessageFailures_NeverFailsDelivered(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := context.Background()
	delivered := f.msg(t, store.MessageDispatchPending)
	_, err := f.store.BindMessageDelivery(ctx, f.launched.ID, "d1", []string{delivered}, time.Now())
	require.NoError(t, err)
	_, err = f.store.FinishMessageDelivery(ctx, "d1", []string{delivered}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
	require.NoError(t, err)
	inflight := f.msg(t, store.MessageDispatchDispatched)
	_, err = f.store.BindMessageDelivery(ctx, f.launched.ID, "d2", []string{inflight}, time.Now())
	require.NoError(t, err)

	rr, resp := postMessageFailures(t, f.srv, f.broker, f.broker,
		messageDeliveryFailure{MessageID: delivered, Reason: "late"},
		messageDeliveryFailure{MessageID: inflight, Reason: "broker gave up"})
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 1, resp.Marked)
	assert.Equal(t, 1, resp.Ignored)
	assert.Equal(t, store.MessageDispatchDelivered, f.state(t, delivered))
	assert.Equal(t, store.MessageDispatchFailed, f.state(t, inflight))

	n, err := f.store.FinishMessageDelivery(ctx, "d2", []string{inflight}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
	require.NoError(t, err)
	assert.Zero(t, n)
	code, r := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d2", inflight))
	assert.Equal(t, http.StatusOK, code)
	assert.True(t, r.Replayed)
	assert.Equal(t, agentcontrol.OutcomePartial, r.Outcome)
}

// TestExecuteAgentDMFinalization_KeepsDelivered (review R4): the agent-DM
// failure finalization never turns a delivered row into failed, and a row
// still delivering keeps a replayable outcome.
func TestExecuteAgentDMFinalization_KeepsDelivered(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := context.Background()
	delivered := f.msg(t, store.MessageDispatchPending)
	_, err := f.store.BindMessageDelivery(ctx, f.launched.ID, "d1", []string{delivered}, time.Now())
	require.NoError(t, err)
	_, err = f.store.FinishMessageDelivery(ctx, "d1", []string{delivered}, store.MessageDispatchDelivered, `{"outcome":"delivered"}`)
	require.NoError(t, err)
	require.NoError(t, f.srv.markFailed(ctx, delivered, "broker said failed"))
	assert.Equal(t, store.MessageDispatchDelivered, f.state(t, delivered))

	inflight := f.msg(t, store.MessageDispatchPending)
	_, err = f.store.BindMessageDelivery(ctx, f.launched.ID, "d2", []string{inflight}, time.Now())
	require.NoError(t, err)
	require.NoError(t, f.srv.markFailed(ctx, inflight, "dispatch failed"))
	assert.Equal(t, store.MessageDispatchFailed, f.state(t, inflight))
	code, r := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d2", inflight))
	assert.Equal(t, http.StatusOK, code)
	assert.True(t, r.Replayed)
}

// TestBrokerAgentDeliver_InFlightDuplicateLeavesOwnerResponsible (review
// FV1-N1): a duplicate gets 409 in_flight and has no effect on the rows
// (the broker treats it as "owner responsible": no failure report, no exec
// fallback). When the owner's own call then proves nothing was pasted, the
// owner's same-id retry delivers once.
func TestBrokerAgentDeliver_InFlightDuplicateLeavesOwnerResponsible(t *testing.T) {
	f := newDeliverFixture(t)
	tm := &okTmux{}
	entered, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	calls := 0
	f.startControlAgentWithDeliver(t, f.public.URL, true, newDeliverTestOptions(t, tm), func(next conduit.RPCHandler) conduit.RPCHandler {
		return conduit.RPCHandlerFunc(func(ctx context.Context, r *conduitv1.RpcRequest) *conduitv1.RpcResponse {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				close(entered)
				<-release
				return &conduitv1.RpcResponse{Status: 503} // proven not reached
			}
			return next.HandleRPC(ctx, r)
		})
	})
	id := f.msg(t, store.MessageDispatchPending)
	done := make(chan int, 1)
	go func() {
		code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
		done <- code
	}()
	<-entered
	code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
	require.Equal(t, http.StatusConflict, code)
	require.Equal(t, agentcontrol.OutcomeInFlight, resp.Outcome)
	assert.Equal(t, store.MessageDispatchDelivering, f.state(t, id), "the duplicate left the owner's rows alone")
	close(release)
	require.Equal(t, http.StatusServiceUnavailable, <-done)
	require.Equal(t, store.MessageDispatchDispatched, f.state(t, id), "the owner unbound after its proven not-reached answer")

	code, resp = f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
	require.Equal(t, http.StatusOK, code, "the owner's same-id retry")
	assert.Equal(t, agentcontrol.OutcomeDelivered, resp.Outcome)
	assert.False(t, resp.Replayed)
	assert.Equal(t, store.MessageDispatchDelivered, f.state(t, id))
	assert.Equal(t, 5, tm.calls, "pasted exactly once (has-session, load, copy-mode -q, paste, submit)")
}

// TestBrokerAgentDeliver_SimultaneousSameIDAdmission (review P3-R1): two
// same-id /deliver calls start together on unbound rows (both before
// either binds). Exactly one becomes the owner and reaches the agent; the
// other is answered in_flight, never bound (which the broker would report
// as a failure), and the row ends delivered after one paste. The store's
// deterministic interleavings are in
// TestBindMessageDelivery_InterleavingMatrix and _TwoReadersBarrier.
func TestBrokerAgentDeliver_SimultaneousSameIDAdmission(t *testing.T) {
	for i := range 5 {
		t.Run(fmt.Sprintf("round%d", i), func(t *testing.T) {
			f := newDeliverFixture(t)
			c, tm := f.startDeliverAgent(t, 0, "")
			id := f.msg(t, store.MessageDispatchPending)
			start := make(chan struct{})
			type answer struct {
				code    int
				outcome string
			}
			out := make(chan answer, 2)
			for range 2 {
				go func() {
					<-start
					code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d1", id))
					out <- answer{code, resp.Outcome}
				}()
			}
			close(start)
			a, b := <-out, <-out
			got := map[string]bool{a.outcome: true, b.outcome: true}
			for _, ans := range []answer{a, b} {
				assert.NotEqual(t, agentcontrol.OutcomeBound, ans.outcome, "a same-id loser must never be told bound")
			}
			// Either the loser ran while the owner was in flight, or after
			// it finished (then it replays the stored outcome).
			assert.True(t, got[agentcontrol.OutcomeDelivered], "one call delivered: %+v %+v", a, b)
			assert.Equal(t, 1, c.count(), "one call reached the agent")
			assert.Equal(t, 5, tm.calls, "pasted once (has-session, load, copy-mode -q, paste, submit)")
			assert.Equal(t, store.MessageDispatchDelivered, f.state(t, id))
		})
	}
}

func TestConduitDeliver_DeliveredPublishesLiveSSE(t *testing.T) {
	f := newDeliverFixture(t)
	f.startDeliverAgent(t, 0, "")
	ctx := context.Background()

	ev := NewChannelEventPublisher()
	defer ev.Close()
	f.srv.SetEventPublisher(ev)
	ch, unsub := ev.Subscribe("agent." + f.launched.ID + ".message")
	defer unsub()

	msgID := uuid.NewString()
	require.NoError(t, f.store.CreateMessage(ctx, &store.Message{
		ID:            msgID,
		ProjectID:     f.launched.ProjectID,
		Sender:        "user:alice@example.com",
		SenderID:      "user-conduit-1",
		Recipient:     "agent:" + f.launched.Slug,
		RecipientID:   f.launched.ID,
		Msg:           "hello over conduit",
		Type:          "instruction",
		AgentID:       f.launched.ID,
		DispatchState: store.MessageDispatchDispatched,
	}))

	code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-sse-1", msgID))
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, agentcontrol.OutcomeDelivered, resp.Outcome)
	assert.Equal(t, store.MessageDispatchDelivered, f.state(t, msgID))

	select {
	case evt := <-ch:
		var payload UserMessageEvent
		require.NoError(t, json.Unmarshal(evt.Data, &payload))
		assert.Equal(t, msgID, payload.ID)
		assert.Equal(t, store.MessageDispatchDelivered, payload.DispatchState)
	case <-time.After(2 * time.Second):
		t.Fatal("expected live SSE event when conduit delivery marks message delivered")
	}
}

func TestBrokerAgentDeliver_VerifiedOutcomesAndNotReadyHold(t *testing.T) {
	ctx := context.Background()

	t.Run("verified delivered sets delivered_at and persists verified and attempts", func(t *testing.T) {
		f := newDeliverFixture(t)
		f.startDeliverAgent(t, http.StatusOK, `{"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:model-start","attempts":2}`)
		id := f.msg(t, store.MessageDispatchDispatched)

		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-ver-1", id))
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, agentcontrol.OutcomeDelivered, resp.Outcome)
		require.NotNil(t, resp.Verified)
		assert.True(t, *resp.Verified)
		assert.Equal(t, "hook:model-start", resp.Verify)
		assert.Equal(t, 2, resp.Attempts)

		msg, err := f.store.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDelivered, msg.DispatchState)
		require.NotNil(t, msg.DeliveredAt)
		require.NotNil(t, msg.DeliveryOutcome)
		assert.Equal(t, "delivered", msg.DeliveryOutcome.Outcome)
		require.NotNil(t, msg.DeliveryOutcome.Verified)
		assert.True(t, *msg.DeliveryOutcome.Verified)
		assert.Equal(t, "hook:model-start", msg.DeliveryOutcome.Verify)
		assert.Equal(t, 2, msg.DeliveryOutcome.Attempts)

		// Replay returns the stored verified/attempts fields too.
		code, replay := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-ver-1", id))
		require.Equal(t, http.StatusOK, code)
		assert.True(t, replay.Replayed)
		require.NotNil(t, replay.Verified)
		assert.True(t, *replay.Verified)
		assert.Equal(t, 2, replay.Attempts)
	})

	t.Run("unconfirmed maps to partial without delivered_at", func(t *testing.T) {
		f := newDeliverFixture(t)
		f.startDeliverAgent(t, http.StatusOK, `{"outcome":"unconfirmed","stage":"confirm","attempts":2}`)
		id := f.msg(t, store.MessageDispatchDispatched)

		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-unconf-1", id))
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, agentcontrol.OutcomeUnconfirmed, resp.Outcome)
		assert.Equal(t, 2, resp.Attempts)

		msg, err := f.store.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchPartial, msg.DispatchState)
		assert.Nil(t, msg.DeliveredAt)
		require.NotNil(t, msg.DeliveryOutcome)
		assert.Equal(t, "unconfirmed", msg.DeliveryOutcome.Outcome)
		assert.Equal(t, 2, msg.DeliveryOutcome.Attempts)
		assert.Equal(t, store.DeliveryStatusUnconfirmed, msg.DeliveryStatus)
	})

	t.Run("not_ready unbinds and places rows into P2A ready hold", func(t *testing.T) {
		f := newDeliverFixture(t)
		require.NoError(t, f.store.UpdateAgentStatus(ctx, f.launched.ID, store.AgentStatusUpdate{
			Phase:    "running",
			Activity: "initializing",
		}))
		f.startDeliverAgent(t, http.StatusUnprocessableEntity, `{"outcome":"not_ready","stage":"ready"}`)
		id := f.msg(t, store.MessageDispatchDispatched)
		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-notready-1", id))
		require.Equal(t, http.StatusUnprocessableEntity, code)
		assert.Equal(t, agentcontrol.OutcomeNotReady, resp.Outcome)
		assert.Equal(t, agentcontrol.StageReady, resp.Stage)
		msg, err := f.store.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, msg.DispatchState)
		assert.Equal(t, store.MessageHoldKindReady, msg.HoldKind)
		assert.Nil(t, msg.DeliveredAt)
		require.NotNil(t, msg.DeliveryOutcome)
		assert.Equal(t, "not_ready", msg.DeliveryOutcome.Outcome)
		assert.Equal(t, "ready", msg.DeliveryOutcome.Stage)
		assert.True(t, resp.Held, "hub must report held=true when every row entered P2A ready hold")
	})

	t.Run("hub 400 validation sets reason hub_rejected and strips spoofed agent fields", func(t *testing.T) {
		f := newDeliverFixture(t)
		id := f.msg(t, store.MessageDispatchDispatched)

		// Duplicate message_ids rejected by Hub before calling agent.
		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-dup-1", id, id))
		require.Equal(t, http.StatusBadRequest, code)
		assert.Equal(t, agentcontrol.OutcomeInvalid, resp.Outcome)
		assert.Equal(t, agentcontrol.ReasonHubRejected, resp.Reason)
		assert.Equal(t, agentcontrol.FieldMessageIDs, resp.Field)

		// Agent 400 cannot spoof Reason=hub_rejected or Held=true.
		f.startDeliverAgent(t, http.StatusBadRequest, `{"outcome":"invalid","reason":"hub_rejected","held":true,"field":"text"}`)
		code, resp = f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-agent-400", id))
		require.Equal(t, http.StatusBadRequest, code)
		assert.Equal(t, agentcontrol.OutcomeInvalid, resp.Outcome)
		assert.Empty(t, resp.Reason, "hub must strip agent-sent reason")
		assert.False(t, resp.Held, "hub must strip agent-sent held")
		assert.Equal(t, agentcontrol.FieldText, resp.Field)
	})

	t.Run("not_ready during HARNESS_ERROR does not double redrive and delivers when readiness returns", func(t *testing.T) {
		f := newDeliverFixture(t)
		require.NoError(t, f.store.UpdateAgentStatus(ctx, f.launched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityHarnessError),
		}))
		sender := &store.User{
			ID:          uuid.NewString(),
			Email:       "he-sender@example.com",
			DisplayName: "HE Sender",
			Role:        store.UserRoleAdmin,
			Status:      "active",
		}
		require.NoError(t, f.store.CreateUser(ctx, sender))
		disp := &recordingDispatcher{}
		f.srv.SetDispatcher(disp)

		f.startDeliverAgent(t, http.StatusUnprocessableEntity, `{"outcome":"not_ready","stage":"ready"}`)
		id := uuid.NewString()
		require.NoError(t, f.store.CreateMessage(ctx, &store.Message{
			ID:            id,
			ProjectID:     f.launched.ProjectID,
			Sender:        "user:" + sender.Email,
			SenderID:      sender.ID,
			Recipient:     "agent:" + f.launched.Slug,
			RecipientID:   f.launched.ID,
			Msg:           "hello during harness error",
			Type:          "instruction",
			AgentID:       f.launched.ID,
			DispatchState: store.MessageDispatchDispatched,
		}))

		// 1. /deliver gets 422 not_ready -> holds row with hold_kind=ready, sets
		// held=true, and does NOT immediately redrive despite agentAcceptsInput==true.
		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-he-1", id))
		require.Equal(t, http.StatusUnprocessableEntity, code)
		assert.Equal(t, agentcontrol.OutcomeNotReady, resp.Outcome)
		assert.True(t, resp.Held)

		msg, err := f.store.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, msg.DispatchState)
		assert.Equal(t, store.MessageHoldKindReady, msg.HoldKind)

		time.Sleep(150 * time.Millisecond)
		assert.Empty(t, disp.getCalls(), "must not immediately redrive during HARNESS_ERROR after not_ready")

		// 2. Late async broker failure report for the original attempt is ignored
		// (row is already held) and must not re-hold or trigger a second redrive.
		outcome := f.srv.applyBrokerMessageFailureOutcome(ctx, f.broker, messageDeliveryFailure{
			MessageID: id,
			AgentID:   f.launched.ID,
			ProjectID: f.launched.ProjectID,
			Code:      messageFailureCodeAwaitingSession,
			Reason:    messageFailureReasonNotReady,
		})
		assert.Equal(t, brokerFailureIgnored, outcome)
		time.Sleep(100 * time.Millisecond)
		assert.Empty(t, disp.getCalls(), "async not_ready failure report must not trigger redrive")

		// 2b. Direct redrive nudges (e.g. queued pending pass, defer reschedule,
		// or Conduit session admission) during active not_ready backoff must not
		// bypass backoff and claim hold_kind=ready rows (ptone/scion#11062, R1).
		f.srv.scheduleHeldMessageRedrive(f.launched.ID)
		f.srv.onAgentConduitSessionAdmitted(f.launched.ID, []string{agentcontrol.RouteDeliverMessage})
		time.Sleep(150 * time.Millisecond)
		assert.Empty(t, disp.getCalls(), "redrive nudges during not_ready backoff must not claim hold_kind=ready rows")
		stillHeld, err := f.store.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, stillHeld.DispatchState)

		// 3. Stale not_ready report must never fail a row that has already moved
		// on to delivering.
		deliveringID := f.msg(t, store.MessageDispatchDelivering)
		outcome = f.srv.applyBrokerMessageFailureOutcome(ctx, f.broker, messageDeliveryFailure{
			MessageID: deliveringID,
			AgentID:   f.launched.ID,
			ProjectID: f.launched.ProjectID,
			Code:      messageFailureCodeAwaitingSession,
			Reason:    messageFailureReasonNotReady,
		})
		assert.Equal(t, brokerFailureIgnored, outcome)
		stillDelivering, err := f.store.GetMessage(ctx, deliveringID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDelivering, stillDelivering.DispatchState)

		// 4. Readiness returns (HARNESS_ERROR -> IDLE via status report): clears
		// backoff and redrives the held message exactly once.
		statusRec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.launched.ID+"/status", map[string]any{
			"phase":    string(state.PhaseRunning),
			"activity": string(state.ActivityIdle),
		})
		require.Equal(t, http.StatusOK, statusRec.Code, "status body: %s", statusRec.Body.String())

		require.Eventually(t, func() bool {
			return len(disp.getCalls()) == 1
		}, 5*time.Second, 25*time.Millisecond, "held message must be redriven once HARNESS_ERROR transitions to IDLE")
		time.Sleep(150 * time.Millisecond)
		assert.Len(t, disp.getCalls(), 1, "held message must not be redriven more than once")

		afterMsg, err := f.store.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDispatched, afterMsg.DispatchState)
	})

	t.Run("not_ready backoff suppresses sweep until expiry then redrives", func(t *testing.T) {
		origBackoff := messageNotReadyRedriveBackoff
		messageNotReadyRedriveBackoff = 120 * time.Millisecond
		t.Cleanup(func() { messageNotReadyRedriveBackoff = origBackoff })

		f := newDeliverFixture(t)
		require.NoError(t, f.store.UpdateAgentStatus(ctx, f.launched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityHarnessError),
		}))
		sender := &store.User{
			ID:          uuid.NewString(),
			Email:       "he-sweep-sender@example.com",
			DisplayName: "HE Sweep Sender",
			Role:        store.UserRoleAdmin,
			Status:      "active",
		}
		require.NoError(t, f.store.CreateUser(ctx, sender))
		disp := &recordingDispatcher{}
		f.srv.SetDispatcher(disp)

		f.startDeliverAgent(t, http.StatusUnprocessableEntity, `{"outcome":"not_ready","stage":"ready"}`)
		id := uuid.NewString()
		require.NoError(t, f.store.CreateMessage(ctx, &store.Message{
			ID:            id,
			ProjectID:     f.launched.ProjectID,
			Sender:        "user:" + sender.Email,
			SenderID:      sender.ID,
			Recipient:     "agent:" + f.launched.Slug,
			RecipientID:   f.launched.ID,
			Msg:           "hello sweep backoff",
			Type:          "instruction",
			AgentID:       f.launched.ID,
			DispatchState: store.MessageDispatchDispatched,
		}))

		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-he-sweep", id))
		require.Equal(t, http.StatusUnprocessableEntity, code)
		assert.True(t, resp.Held)

		// Sweep during active backoff must skip redrive.
		f.srv.sweepHeldMessages(ctx)
		time.Sleep(40 * time.Millisecond)
		assert.Empty(t, disp.getCalls(), "sweepHeldMessages must skip redrive while not_ready backoff is active")

		// Once backoff expires, sweepHeldMessages redrives the held row once.
		time.Sleep(110 * time.Millisecond)
		f.srv.sweepHeldMessages(ctx)
		require.Eventually(t, func() bool {
			return len(disp.getCalls()) == 1
		}, 5*time.Second, 25*time.Millisecond, "sweepHeldMessages must redrive held row once not_ready backoff expires")
	})

	t.Run("conduit 422 not_ready stores ready_reason, sanitizes diag, strips hub-owned fields, and enriches expiry notice", func(t *testing.T) {
		f := newDeliverFixture(t)
		require.NoError(t, f.store.UpdateAgentStatus(ctx, f.launched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityInitializing),
		}))
		// Capture messageLog output to verify ready_reason and sanitized ready_detail are logged.
		var logBuf bytes.Buffer
		origLog := f.srv.messageLog
		f.srv.messageLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		t.Cleanup(func() { f.srv.messageLog = origLog })

		// Create an agent sender so expiry dispatches a DELIVERY_FAILED notice.
		senderAgent := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            "sender-agent",
			Name:            "Sender Agent",
			ProjectID:       f.launched.ProjectID,
			RuntimeBrokerID: f.broker,
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityIdle),
		}
		require.NoError(t, f.store.CreateAgent(ctx, senderAgent))
		disp := &recordingDispatcher{}
		f.srv.SetDispatcher(disp)
		f.srv.SetMessageBrokerProxy(NewMessageBrokerProxy(nil, f.store, NewChannelEventPublisher(), func() AgentDispatcher { return disp }, f.srv.messageLog))

		// Agent sends 422 not_ready with spoofed hub-owned Reason/Held and a
		// ReadyDiag whose detail contains control + bidi runes.
		f.startDeliverAgent(t, http.StatusUnprocessableEntity,
			`{"outcome":"not_ready","stage":"ready","reason":"spoofed_reason","held":true,"ready_diag":{"reason":"pane_unmatched","detail":"top\u001b[31m\u202e\n>\nbottom"}}`)

		msgID := uuid.NewString()
		require.NoError(t, f.store.CreateMessage(ctx, &store.Message{
			ID:            msgID,
			ProjectID:     f.launched.ProjectID,
			Sender:        "agent:" + senderAgent.Slug,
			SenderID:      senderAgent.ID,
			Recipient:     "agent:" + f.launched.Slug,
			RecipientID:   f.launched.ID,
			Msg:           "please respond",
			Type:          "instruction",
			AgentID:       f.launched.ID,
			DispatchState: store.MessageDispatchDispatched,
		}))

		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-ready-diag", msgID))
		require.Equal(t, http.StatusUnprocessableEntity, code)
		assert.Equal(t, agentcontrol.OutcomeNotReady, resp.Outcome)
		assert.Empty(t, resp.Reason, "hub-owned Reason must still be stripped")
		assert.True(t, resp.Held, "hub sets Held=true after holding row")
		require.NotNil(t, resp.ReadyDiag, "sanitized ReadyDiag must be preserved")
		assert.Equal(t, tmuxdeliver.ReadyReasonPaneUnmatched, resp.ReadyDiag.Reason)
		assert.Equal(t, "top[31m > bottom", resp.ReadyDiag.Detail)

		// Stored DeliveryOutcome must carry ready_reason without detail.
		heldMsg, err := f.store.GetMessage(ctx, msgID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, heldMsg.DispatchState)
		assert.Equal(t, store.MessageHoldKindReady, heldMsg.HoldKind)
		require.NotNil(t, heldMsg.DeliveryOutcome)
		assert.Equal(t, agentcontrol.OutcomeNotReady, heldMsg.DeliveryOutcome.Outcome)
		assert.Equal(t, agentcontrol.StageReady, heldMsg.DeliveryOutcome.Stage)
		assert.Equal(t, tmuxdeliver.ReadyReasonPaneUnmatched, heldMsg.DeliveryOutcome.ReadyReason)

		// Log line must record ready_reason and sanitized ready_detail.
		logText := logBuf.String()
		assert.Contains(t, logText, "ready_reason=pane_unmatched")
		assert.Contains(t, logText, `ready_detail="top[31m > bottom"`)
		assert.NotContains(t, logText, "\x1b")

		// Now expire the held message and verify the sender notice includes the
		// reason hint, reason code, and inspect hint (and NOT raw pane detail).
		failReason := store.MessageHoldFailReasonReadyTimeout
		heldMsg.DispatchFailureReason = &failReason
		f.srv.notifyExpiredHeldMessages(ctx, []store.Message{*heldMsg}, holdFailReasonSessionTimeout)

		calls := disp.getCalls()
		require.Len(t, calls, 1)
		notice := calls[0].Message
		assert.Contains(t, notice, "agent did not become ready — harness pane did not match ready prompt [pane_unmatched]")
		assert.Contains(t, notice, "Inspect with `scion look "+f.launched.Slug+"`.")
		assert.NotContains(t, notice, "top[31m")
	})

	t.Run("conduit 422 not_ready rejects invalid ready_diag code", func(t *testing.T) {
		f := newDeliverFixture(t)
		require.NoError(t, f.store.UpdateAgentStatus(ctx, f.launched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityInitializing),
		}))
		f.startDeliverAgent(t, http.StatusUnprocessableEntity,
			`{"outcome":"not_ready","stage":"ready","reason":"spoof","held":true,"ready_diag":{"reason":"INVALID_CODE!"}}`)

		msgID := f.msg(t, store.MessageDispatchDispatched)
		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-bad-diag", msgID))
		require.Equal(t, http.StatusUnprocessableEntity, code)
		assert.Empty(t, resp.Reason)
		assert.Nil(t, resp.ReadyDiag, "invalid reason with empty detail must be dropped")

		heldMsg, err := f.store.GetMessage(ctx, msgID)
		require.NoError(t, err)
		require.NotNil(t, heldMsg.DeliveryOutcome)
		assert.Empty(t, heldMsg.DeliveryOutcome.ReadyReason)
	})
}

func TestReadinessStreak_HubWritersAndNoticeCache(t *testing.T) {
	ctx := context.Background()

	t.Run("W1_conduit_not_ready_records_streak_once_even_when_rows_not_held", func(t *testing.T) {
		f := newDeliverFixture(t)
		// Put agent in stopped phase so HoldMessageAwaitingSession returns held=false.
		require.NoError(t, f.store.UpdateAgentStatus(ctx, f.launched.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseStopped),
		}))
		ag, err := f.store.GetAgent(ctx, f.launched.ID)
		require.NoError(t, err)

		var recordCalls atomic.Int32
		_, fault := installStoreFault(t, f.srv, func(inner store.Store, flt *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: flt,
				OnRecordNotReady: func(ctx context.Context, agentID, runID, reason, detail string, now time.Time) (store.ReadinessStreak, error) {
					recordCalls.Add(1)
					return inner.RecordNotReady(ctx, agentID, runID, reason, detail, now)
				},
			}
		})
		fault.Arm()

		f.startDeliverAgent(t, http.StatusUnprocessableEntity,
			`{"outcome":"not_ready","stage":"ready","ready_diag":{"reason":"pane_unmatched","detail":"bad\u001b[31m pane"}}`)

		msg1 := f.msg(t, store.MessageDispatchDispatched)
		msg2 := f.msg(t, store.MessageDispatchDispatched)
		code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-w1-multi", msg1, msg2))
		require.Equal(t, http.StatusUnprocessableEntity, code)
		assert.False(t, resp.Held, "stopped agent rows are not held")
		assert.Equal(t, int32(1), recordCalls.Load(), "W1 must call RecordNotReady once per call regardless of message count or hold result")

		st, err := f.store.GetReadinessStreak(ctx, f.launched.ID)
		require.NoError(t, err)
		require.NotNil(t, st)
		assert.Equal(t, ag.RunID, st.RunID)
		assert.Equal(t, 1, st.Consecutive)
		assert.Equal(t, tmuxdeliver.ReadyReasonPaneUnmatched, st.LastReason)
		assert.Equal(t, "bad[31m pane", st.LastDetail)
	})

	t.Run("W3_conduit_success_outcomes_reset_streak_but_stale_and_in_progress_do_not", func(t *testing.T) {
		seedStreak := func(t *testing.T, f *deliverFixture) {
			t.Helper()
			_, err := f.store.RecordNotReady(ctx, f.launched.ID, "run-w3", "pane_unmatched", "d", time.Now().UTC().Add(-time.Minute))
			require.NoError(t, err)
			st, err := f.store.GetReadinessStreak(ctx, f.launched.ID)
			require.NoError(t, err)
			require.NotNil(t, st)
		}

		// Outcomes that prove readiness passed MUST reset the streak.
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{name: "delivered", status: http.StatusOK, body: `{"outcome":"delivered","stage":"verified"}`},
			{name: "unconfirmed", status: http.StatusOK, body: `{"outcome":"unconfirmed","stage":"verified"}`},
			{name: "agent-partial", status: http.StatusOK, body: `{"outcome":"partial","stage":"paste"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newDeliverFixture(t)
				seedStreak(t, f)
				f.startDeliverAgent(t, tc.status, tc.body)
				msgID := f.msg(t, store.MessageDispatchDispatched)
				code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-w3-"+tc.name, msgID))
				require.Equal(t, tc.status, code)

				st, err := f.store.GetReadinessStreak(ctx, f.launched.ID)
				require.NoError(t, err)
				assert.Nil(t, st, "W3 outcome %s must reset readiness streak", tc.name)
			})
		}

		// Hub-synthesised stale/unexpected partials and 409 in_progress MUST NOT reset the streak.
		for _, tc := range []struct {
			name       string
			status     int
			body       string
			wantStatus int
		}{
			{name: "stale-500", status: http.StatusInternalServerError, body: `not-json`, wantStatus: http.StatusBadGateway},
			{name: "in-progress-409", status: http.StatusConflict, body: `{"outcome":"in_progress","stage":"paste"}`, wantStatus: http.StatusConflict},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newDeliverFixture(t)
				seedStreak(t, f)
				f.startDeliverAgent(t, tc.status, tc.body)
				msgID := f.msg(t, store.MessageDispatchDispatched)
				code, _ := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-w3-noreset-"+tc.name, msgID))
				require.Equal(t, tc.wantStatus, code)

				st, err := f.store.GetReadinessStreak(ctx, f.launched.ID)
				require.NoError(t, err)
				assert.NotNil(t, st, "W3 outcome %s must NOT reset readiness streak", tc.name)
			})
		}
	})

	t.Run("W2_broker_message_failures_records_once_per_agent_per_report", func(t *testing.T) {
		f := newDeliverFixture(t)
		_, err := f.store.SetAgentRunID(ctx, f.launched.ID, "run-w2", nil)
		require.NoError(t, err)
		require.NoError(t, f.store.UpdateAgentStatus(ctx, f.launched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityInitializing),
		}))

		var recordCalls atomic.Int32
		_, fault := installStoreFault(t, f.srv, func(inner store.Store, flt *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: flt,
				OnRecordNotReady: func(ctx context.Context, agentID, runID, reason, detail string, now time.Time) (store.ReadinessStreak, error) {
					recordCalls.Add(1)
					return inner.RecordNotReady(ctx, agentID, runID, reason, detail, now)
				},
			}
		})
		fault.Arm()

		msg1 := f.msg(t, store.MessageDispatchDispatched)
		msg2 := f.msg(t, store.MessageDispatchDispatched)
		msg3 := f.msg(t, store.MessageDispatchDispatched)

		body, err := json.Marshal(messageDeliveryFailuresRequest{
			Failures: []messageDeliveryFailure{
				{
					MessageID: msg1,
					Code:      messageFailureCodeAwaitingSession,
					Reason:    messageFailureReasonNotReady,
					ReadyDiag: &tmuxdeliver.ReadyDiag{
						Reason: tmuxdeliver.ReadyReasonPaneUnmatched,
						Detail: "w2\x1b[31m pane",
					},
				},
				{MessageID: msg2, Code: messageFailureCodeAwaitingSession, Reason: messageFailureReasonNotReady},
				{MessageID: msg3, Code: messageFailureCodeAwaitingSession, Reason: messageFailureReasonNotReady},
			},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+f.broker+"/message-failures", bytes.NewReader(body))
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(f.broker)))
		rr := httptest.NewRecorder()
		f.srv.handleRuntimeBrokerByIDInternal(rr, req, f.broker, "message-failures")
		require.Equal(t, http.StatusOK, rr.Code)

		assert.Equal(t, int32(1), recordCalls.Load(), "W2 must call RecordNotReady once per agent per report")
		st, err := f.store.GetReadinessStreak(ctx, f.launched.ID)
		require.NoError(t, err)
		require.NotNil(t, st)
		assert.Equal(t, "run-w2", st.RunID)
		assert.Equal(t, 1, st.Consecutive)
		assert.Equal(t, tmuxdeliver.ReadyReasonPaneUnmatched, st.LastReason)
		assert.Equal(t, "w2[31m pane", st.LastDetail)
	})

	t.Run("W2_broker_fail_through_renders_streak_clause", func(t *testing.T) {
		f := newDeliverFixture(t)
		_, err := f.store.SetAgentRunID(ctx, f.launched.ID, "run-w2-ft", nil)
		require.NoError(t, err)
		// Stopped phase forces HoldMessageAwaitingSession to return held=false
		// so the failure takes the fail-through branch and notifies the sender.
		require.NoError(t, f.store.UpdateAgentStatus(ctx, f.launched.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseStopped),
		}))

		senderAgent := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            "sender-agent",
			Name:            "Sender Agent",
			ProjectID:       f.launched.ProjectID,
			RuntimeBrokerID: f.broker,
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityIdle),
		}
		require.NoError(t, f.store.CreateAgent(ctx, senderAgent))
		disp := &recordingDispatcher{}
		f.srv.SetDispatcher(disp)
		f.srv.SetMessageBrokerProxy(NewMessageBrokerProxy(nil, f.store, NewChannelEventPublisher(), func() AgentDispatcher { return disp }, f.srv.messageLog))

		// Seed 2 prior failures so this fail-through report brings consecutive to 3.
		first := time.Date(2026, 12, 8, 22, 3, 11, 0, time.UTC)
		_, err = f.store.RecordNotReady(ctx, f.launched.ID, "run-w2-ft", tmuxdeliver.ReadyReasonPaneUnmatched, "old-1", first)
		require.NoError(t, err)
		_, err = f.store.RecordNotReady(ctx, f.launched.ID, "run-w2-ft", tmuxdeliver.ReadyReasonPaneUnmatched, "old-2", first.Add(30*time.Second))
		require.NoError(t, err)

		msg1 := uuid.NewString()
		msg2 := uuid.NewString()
		for _, id := range []string{msg1, msg2} {
			require.NoError(t, f.store.CreateMessage(ctx, &store.Message{
				ID:            id,
				ProjectID:     f.launched.ProjectID,
				Sender:        "agent:" + senderAgent.Slug,
				SenderID:      senderAgent.ID,
				Recipient:     "agent:" + f.launched.Slug,
				RecipientID:   f.launched.ID,
				Msg:           "hello",
				Type:          "instruction",
				AgentID:       senderAgent.ID,
				DispatchState: store.MessageDispatchDispatched,
			}))
		}

		body, err := json.Marshal(messageDeliveryFailuresRequest{
			Failures: []messageDeliveryFailure{
				{
					MessageID: msg1,
					Code:      messageFailureCodeAwaitingSession,
					Reason:    messageFailureReasonNotReady,
					ReadyDiag: &tmuxdeliver.ReadyDiag{
						Reason: tmuxdeliver.ReadyReasonPaneUnmatched,
						Detail: "secret-pane-text",
					},
				},
				{
					MessageID: msg2,
					Code:      messageFailureCodeAwaitingSession,
					Reason:    messageFailureReasonNotReady,
					ReadyDiag: &tmuxdeliver.ReadyDiag{
						Reason: tmuxdeliver.ReadyReasonPaneUnmatched,
						Detail: "secret-pane-text",
					},
				},
			},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+f.broker+"/message-failures", bytes.NewReader(body))
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(f.broker)))
		rr := httptest.NewRecorder()
		f.srv.handleRuntimeBrokerByIDInternal(rr, req, f.broker, "message-failures")
		require.Equal(t, http.StatusOK, rr.Code)

		calls := disp.getCalls()
		require.Len(t, calls, 2)
		for _, c := range calls {
			assert.Contains(t, c.Message, "agent harness did not become ready — harness pane did not match ready prompt [pane_unmatched]; 3 consecutive not_ready failures since 2026-12-08T22:03:11Z. Inspect with `scion look "+f.launched.Slug+"`.")
			assert.NotContains(t, c.Message, "secret-pane-text")
		}
	})

	t.Run("W4_broker_delivery_outcome_resets_streak", func(t *testing.T) {
		for _, outcome := range []string{"delivered", "unconfirmed"} {
			t.Run(outcome, func(t *testing.T) {
				f := newDeliverFixture(t)
				_, err := f.store.RecordNotReady(ctx, f.launched.ID, "run-w4", "pane_unmatched", "", time.Now().UTC().Add(-time.Minute))
				require.NoError(t, err)
				msgID := f.msg(t, store.MessageDispatchDispatched)

				ok := f.srv.applyBrokerMessageDeliveryOutcome(ctx, f.broker, messageDeliveryConfirmation{
					MessageID: msgID,
					Outcome:   outcome,
				})
				require.True(t, ok)

				st, err := f.store.GetReadinessStreak(ctx, f.launched.ID)
				require.NoError(t, err)
				assert.Nil(t, st, "W4 outcome %s must reset readiness streak", outcome)
			})
		}
	})

	t.Run("notifyExpiredHeldMessages_caches_streak_per_recipient_and_renders_clause", func(t *testing.T) {
		f := newDeliverFixture(t)
		senderAgent := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            "sender-agent",
			Name:            "Sender Agent",
			ProjectID:       f.launched.ProjectID,
			RuntimeBrokerID: f.broker,
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityIdle),
		}
		require.NoError(t, f.store.CreateAgent(ctx, senderAgent))
		disp := &recordingDispatcher{}
		f.srv.SetDispatcher(disp)
		f.srv.SetMessageBrokerProxy(NewMessageBrokerProxy(nil, f.store, NewChannelEventPublisher(), func() AgentDispatcher { return disp }, f.srv.messageLog))

		// Seed a 4-attempt streak starting at 2026-12-08T22:03:11Z.
		first := time.Date(2026, 12, 8, 22, 3, 11, 500000000, time.UTC)
		for i := 0; i < 4; i++ {
			_, err := f.store.RecordNotReady(ctx, f.launched.ID, "run-notice", tmuxdeliver.ReadyReasonPaneUnmatched, "tail", first.Add(time.Duration(i)*30*time.Second))
			require.NoError(t, err)
		}

		var getStreakCalls atomic.Int32
		_, fault := installStoreFault(t, f.srv, func(inner store.Store, flt *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: flt,
				OnGetReadinessStreak: func(ctx context.Context, agentID string) (*store.ReadinessStreak, error) {
					getStreakCalls.Add(1)
					return inner.GetReadinessStreak(ctx, agentID)
				},
			}
		})
		fault.Arm()

		failReason := store.MessageHoldFailReasonReadyTimeout
		expired := make([]store.Message, 3)
		for i := range expired {
			expired[i] = store.Message{
				ID:                    uuid.NewString(),
				ProjectID:             f.launched.ProjectID,
				Sender:                "agent:" + senderAgent.Slug,
				SenderID:              senderAgent.ID,
				Recipient:             "agent:" + f.launched.Slug,
				RecipientID:           f.launched.ID,
				AgentID:               senderAgent.ID,
				Msg:                   fmt.Sprintf("msg-%d", i),
				Type:                  "instruction",
				HoldKind:              store.MessageHoldKindReady,
				DispatchFailureReason: &failReason,
				DeliveryOutcome: &store.DeliveryOutcome{
					Outcome:     agentcontrol.OutcomeNotReady,
					Stage:       agentcontrol.StageReady,
					ReadyReason: tmuxdeliver.ReadyReasonPaneUnmatched,
				},
			}
		}

		f.srv.notifyExpiredHeldMessages(ctx, expired, holdFailReasonSessionTimeout)

		assert.Equal(t, int32(1), getStreakCalls.Load(), "GetReadinessStreak must be cached per recipient within notifyExpiredHeldMessages")
		calls := disp.getCalls()
		require.Len(t, calls, 3)
		for _, c := range calls {
			assert.Contains(t, c.Message, "agent did not become ready — harness pane did not match ready prompt [pane_unmatched]; 4 consecutive not_ready failures since 2026-12-08T22:03:11Z. Inspect with `scion look "+f.launched.Slug+"`.")
		}
	})
}

// TestBrokerAgentDeliver_HermeticAgainstContainerHarnessEnv guards against
// regressing to unisolated control.DeliverOptions that inherit the host/agent
// container's SCION_HARNESS_READY and SCION_HARNESS_DELIVERY env vars.
func TestBrokerAgentDeliver_HermeticAgainstContainerHarnessEnv(t *testing.T) {
	t.Setenv(state.HarnessReadyEnv, `{"strategy":"delay","settle_ms":8000,"timeout_ms":0,"pane_pattern":"^NEVER_MATCHES$"}`)
	t.Setenv(state.HarnessDeliveryEnv, `{"submit_keys":["Enter"],"verify":"hook","verify_events":["model-start"],"verify_timeout_ms":10000,"retries":1}`)

	f := newDeliverFixture(t)
	_, tm := f.startDeliverAgent(t, 0, "")
	id := f.msg(t, store.MessageDispatchDispatched)

	code, resp := f.postDeliver(t, f.broker, f.launched.ID, deliverReq("d-hermetic-1", id))
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, agentcontrol.OutcomeDelivered, resp.Outcome)
	assert.Equal(t, store.MessageDispatchDelivered, f.state(t, id))
	assert.Equal(t, 5, tm.calls, "exactly one five-step flush without host hook verification retries")
}
