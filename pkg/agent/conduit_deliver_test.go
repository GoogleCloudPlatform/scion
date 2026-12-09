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

package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// fakeDeliverer is a ConduitDeliverer answering from a script; the last
// answer repeats.
type fakeDeliverer struct {
	mu      sync.Mutex
	answers []fakeAnswer
	reqs    []agentcontrol.DeliverRequest
	onCall  func()
}

type fakeAnswer struct {
	status int
	resp   agentcontrol.DeliverResponse
	err    error
}

func (f *fakeDeliverer) DeliverMessage(_ context.Context, agentID string, req *agentcontrol.DeliverRequest) (int, agentcontrol.DeliverResponse, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, *req)
	a := f.answers[min(len(f.reqs), len(f.answers))-1]
	cb := f.onCall
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	return a.status, a.resp, a.err
}

func (f *fakeDeliverer) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func answer(status int, outcome string) fakeAnswer {
	return fakeAnswer{status: status, resp: agentcontrol.DeliverResponse{Outcome: outcome}}
}

// newConduitTestManager returns a manager on a runtime that delivers over
// conduit, whose single agent carries the launch label when labelled, and
// which records every exec into *execs.
func newConduitTestManager(t *testing.T, labelled bool, spec api.DeliverySpec, execs *[]string) *AgentManager {
	t.Helper()
	orig := conduitDeliverRuntimes
	conduitDeliverRuntimes = map[string]bool{"mock": true}
	origBackoff := conduitRetryBackoff
	conduitRetryBackoff = time.Millisecond
	t.Cleanup(func() { conduitDeliverRuntimes, conduitRetryBackoff = orig, origBackoff })
	labels := map[string]string{"scion.name": "test-agent"}
	if labelled {
		labels[LabelConduitDeliver] = "true"
	}
	var mu sync.Mutex
	rt := &runtime.MockRuntime{
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return []api.AgentInfo{{ID: "hub-agent-1", ContainerID: "c-1", Name: "test-agent", Labels: labels}}, nil
		},
		ExecFunc: func(_ context.Context, _ string, cmd []string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			*execs = append(*execs, strings.Join(cmd, " "))
			return "", nil
		},
		ExecWithStdinFunc: func(_ context.Context, _ string, cmd []string, _ io.Reader) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			*execs = append(*execs, strings.Join(cmd, " "))
			return "", nil
		},
	}
	return &AgentManager{
		Runtime:    rt,
		newHarness: func(string) api.Harness { return &deliveryTestHarness{spec: spec} },
	}
}

var shippedSpec = api.DeliverySpec{SubmitKeys: []string{"Enter"}, ExtraSubmits: 2, ExtraSubmitDelay: time.Millisecond}

func TestLaunchedWithConduitDeliver(t *testing.T) {
	for _, tc := range []struct {
		env  []string
		want bool
	}{
		{[]string{"SCION_HUB_EXPERIMENTS=hub.conduit,hub.conduit_deliver"}, true},
		{[]string{"A=b", "SCION_HUB_EXPERIMENTS= hub.conduit_deliver"}, true},
		{[]string{"SCION_HUB_EXPERIMENTS=hub.conduit"}, false},
		{[]string{"OTHER=hub.conduit_deliver"}, false},
		{nil, false},
	} {
		if got := launchedWithConduitDeliver(tc.env); got != tc.want {
			t.Errorf("launchedWithConduitDeliver(%q) = %t, want %t", tc.env, got, tc.want)
		}
	}
	if !agentLaunchedWithConduitDeliver(&api.AgentInfo{Labels: map[string]string{labelConduitDeliverGCP: "true"}}) {
		t.Error("the Cloud Run sanitised label is not recognised")
	}
}

// TestConduitDelivery_Delivered: a labelled agent with message ids is
// delivered over conduit, with no exec at all; the request carries the
// fixed schema built from the harness settings.
func TestConduitDelivery_Delivered(t *testing.T) {
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
	m.SetConduitDeliverer(d)
	err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "hello", messageIDs: []string{"m1", "m2"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(execs) != 0 {
		t.Fatalf("exec used: %v", execs)
	}
	if d.calls() != 1 {
		t.Fatalf("%d deliverer calls", d.calls())
	}
	r := d.reqs[0]
	if r.Op != agentcontrol.OpPaste || *r.Text != "hello" || r.ExtraSubmits.Count != 2 || r.Ready != nil ||
		len(r.MessageIDs) != 2 || r.SubmitKeys[0] != "Enter" || r.DeadlineMS != 92000 || r.BrokerID != "" {
		t.Fatalf("request = %+v", r)
	}
	if err := r.ValidateFromBroker(); err != nil {
		t.Fatalf("request does not validate: %v", err)
	}
}

// TestConduitDelivery_ExistingPathUnlessRouted (A2, A3): no deliverer (the
// broker never set one), an agent without the launch label, a runtime that
// does not deliver over conduit, or a delivery without hub ids all keep the
// exec path and never call the hub.
func TestConduitDelivery_ExistingPathUnlessRouted(t *testing.T) {
	cases := map[string]func(t *testing.T) (*AgentManager, *fakeDeliverer, *[]string, deliveryRequest){
		"no deliverer": func(t *testing.T) (*AgentManager, *fakeDeliverer, *[]string, deliveryRequest) {
			var execs []string
			m := newConduitTestManager(t, true, shippedSpec, &execs)
			return m, nil, &execs, deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}}
		},
		"agent launched without the flag": func(t *testing.T) (*AgentManager, *fakeDeliverer, *[]string, deliveryRequest) {
			var execs []string
			m := newConduitTestManager(t, false, shippedSpec, &execs)
			return m, &fakeDeliverer{}, &execs, deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}}
		},
		"runtime not in conduit deliver set": func(t *testing.T) (*AgentManager, *fakeDeliverer, *[]string, deliveryRequest) {
			var execs []string
			m := newConduitTestManager(t, true, shippedSpec, &execs)
			conduitDeliverRuntimes = map[string]bool{"cloudrun": true}
			return m, &fakeDeliverer{}, &execs, deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}}
		},
		"no message ids": func(t *testing.T) (*AgentManager, *fakeDeliverer, *[]string, deliveryRequest) {
			var execs []string
			m := newConduitTestManager(t, true, shippedSpec, &execs)
			return m, &fakeDeliverer{}, &execs, deliveryRequest{agentID: "test-agent", message: "x"}
		},
		"a message without an id": func(t *testing.T) (*AgentManager, *fakeDeliverer, *[]string, deliveryRequest) {
			var execs []string
			m := newConduitTestManager(t, true, shippedSpec, &execs)
			return m, &fakeDeliverer{}, &execs, deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}, partialIDs: true}
		},
		"settings outside the route bounds": func(t *testing.T) (*AgentManager, *fakeDeliverer, *[]string, deliveryRequest) {
			var execs []string
			m := newConduitTestManager(t, true, api.DeliverySpec{SubmitKeys: []string{"Enter"}, ExtraSubmits: 4}, &execs)
			return m, &fakeDeliverer{}, &execs, deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			m, d, execs, req := setup(t)
			if d != nil {
				d.answers = []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}
				m.SetConduitDeliverer(d)
			}
			if err := m.deliver(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if d != nil && d.calls() != 0 {
				t.Fatalf("hub called %d times", d.calls())
			}
			if !execDelivered(*execs) {
				t.Fatalf("exec path not used: %v", *execs)
			}
		})
	}
}

// TestConduitDelivery_AnswerMatrix: the retry matrix of design v2.22 §2.4.
func TestConduitDelivery_AnswerMatrix(t *testing.T) {
	cases := []struct {
		name      string
		answers   []fakeAnswer
		calls     int
		exec      bool
		partial   bool
		final     bool
		succeeded bool
	}{
		{"partial", []fakeAnswer{answer(200, agentcontrol.OutcomePartial)}, 1, false, true, false, false},
		{"in progress", []fakeAnswer{answer(409, agentcontrol.OutcomeInProgress)}, 1, false, true, false, false},
		{"ambiguous transport error", []fakeAnswer{{err: errors.New("reset after send")}}, 1, false, true, false, false},
		{"hub timeout after send", []fakeAnswer{answer(504, "unknown")}, 1, false, true, false, false},
		{"bound", []fakeAnswer{answer(409, agentcontrol.OutcomeBound)}, 1, false, false, true, false},
		{"expired before paste", []fakeAnswer{answer(408, agentcontrol.OutcomeExpiredBeforePaste)}, 1, false, false, true, false},
		{"invalid", []fakeAnswer{answer(400, agentcontrol.OutcomeInvalid)}, 1, false, false, true, false},
		{"experiment off at the hub (404)", []fakeAnswer{{status: 404}}, 1, true, false, false, true},
		{"too large (413)", []fakeAnswer{{status: 413}}, 1, true, false, false, true},
		{"unavailable", []fakeAnswer{{err: ErrConduitUnavailable}}, 1, true, false, false, true},
		{"not reached x3 then exec", []fakeAnswer{answer(503, "not_reached")}, 3, true, false, false, true},
		{"busy then delivered", []fakeAnswer{answer(409, agentcontrol.OutcomeBusy), answer(200, agentcontrol.OutcomeDelivered)}, 2, false, false, false, true},
		{"not sent then delivered", []fakeAnswer{{err: ErrConduitNotSent}, answer(200, agentcontrol.OutcomeDelivered)}, 2, false, false, false, true},
		{"422 x3 then exec", []fakeAnswer{answer(422, agentcontrol.OutcomeNotDelivered)}, 3, true, false, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var execs []string
			m := newConduitTestManager(t, true, shippedSpec, &execs)
			d := &fakeDeliverer{answers: tc.answers}
			m.SetConduitDeliverer(d)
			err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}})
			if d.calls() != tc.calls {
				t.Errorf("hub calls = %d, want %d", d.calls(), tc.calls)
			}
			ids := map[string]bool{}
			for _, r := range d.reqs {
				ids[r.DeliveryID] = true
			}
			if len(ids) > 1 {
				t.Errorf("retries used %d delivery ids, want one", len(ids))
			}
			if got := len(execs) > 0; got != tc.exec {
				t.Errorf("exec used = %t (%v), want %t", got, execs, tc.exec)
			}
			var partial *PartialDeliveryError
			var final *finalDeliveryError
			if got := errors.As(err, &partial); got != tc.partial {
				t.Errorf("partial = %t (err %v), want %t", got, err, tc.partial)
			}
			if got := errors.As(err, &final); got != tc.final {
				t.Errorf("final = %t (err %v), want %t", got, err, tc.final)
			}
			if (err == nil) != tc.succeeded {
				t.Errorf("err = %v, want success %t", err, tc.succeeded)
			}
		})
	}
}

// TestConduitDelivery_ExecFallbackFailureIsFinal: when exec fails after a
// conduit fallback, the error says why conduit was not used and is not
// retried by the buffer (which would run both paths again).
func TestConduitDelivery_ExecFallbackFailureIsFinal(t *testing.T) {
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	m.Runtime.(*runtime.MockRuntime).ExecWithStdinFunc = func(context.Context, string, []string, io.Reader) (string, error) {
		return "", errors.New("no exec connector")
	}
	m.SetConduitDeliverer(&fakeDeliverer{answers: []fakeAnswer{{status: http.StatusNotFound}}})
	err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}})
	var final *finalDeliveryError
	if !errors.As(err, &final) || !strings.Contains(err.Error(), "conduit not used") {
		t.Fatalf("err = %v", err)
	}
}

// TestConduitDelivery_Interrupt: an interrupt carries its one message id
// and the harness's interrupt keys, with no readiness block.
func TestConduitDelivery_Interrupt(t *testing.T) {
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
	m.SetConduitDeliverer(d)
	ctx := WithDeliveryMessageID(context.Background(), "m-int")
	if err := m.Message(ctx, "test-agent", "", "stop", true); err != nil {
		t.Fatal(err)
	}
	if d.calls() != 1 {
		t.Fatalf("%d calls", d.calls())
	}
	r := d.reqs[0]
	if r.Op != agentcontrol.OpInterruptPaste || len(r.InterruptKeys) == 0 || r.Ready != nil || r.MessageIDs[0] != "m-int" {
		t.Fatalf("request = %+v", r)
	}
	// An empty interrupt is interrupt_submit with no text.
	if err := m.Message(ctx, "test-agent", "", "", true); err != nil {
		t.Fatal(err)
	}
	if r := d.reqs[1]; r.Op != agentcontrol.OpInterruptSubmit || r.Text != nil || r.ExtraSubmits != nil {
		t.Fatalf("empty interrupt = %+v", r)
	}
}

// TestConduitDelivery_LockHeldAcrossRPC: the per-container injection lock
// is held while the hub call runs.
func TestConduitDelivery_LockHeldAcrossRPC(t *testing.T) {
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	held := false
	d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
	d.onCall = func() { held = len(m.injectionLock("c-1").ch) == 0 }
	m.SetConduitDeliverer(d)
	if err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}}); err != nil {
		t.Fatal(err)
	}
	if !held {
		t.Fatal("injection lock not held during the hub call")
	}
}

// TestConduitDelivery_BufferedFlush: a buffered message with a hub id
// flushes over conduit: the broker skips its own readiness probe (no exec)
// and asks sciontool to wait instead.
func TestConduitDelivery_BufferedFlush(t *testing.T) {
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
	m.SetConduitDeliverer(d)
	done := make(chan struct{})
	m.msgBuffer = NewMessageBuffer(time.Hour, func(string, string, string, bool) error {
		t.Error("deliverFunc used instead of deliverFlush")
		return nil
	})
	m.msgBuffer.waitReady = m.waitHarnessReady
	m.msgBuffer.deliverFlush = func(f bufferedFlush) error {
		defer close(done)
		return m.deliver(context.Background(), deliveryRequest{agentID: f.agentID, projectID: f.projectID,
			message: f.text, messageIDs: f.messageIDs, partialIDs: f.partialIDs, readyWanted: f.readyWanted})
	}
	defer m.msgBuffer.Close()
	if err := m.Message(WithDeliveryMessageID(context.Background(), "m-1"), "test-agent", "", "hello", false); err != nil {
		t.Fatal(err)
	}
	flushNow(m)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("no flush")
	}
	if len(execs) != 0 {
		t.Fatalf("exec used (readiness probe or delivery): %v", execs)
	}
	r := d.reqs[0]
	want := effectiveReadySpec(&deliveryTestHarness{spec: shippedSpec})
	if r.Ready == nil || r.Ready.Strategy != want.Strategy || r.Ready.SettleMS != int(want.Settle.Milliseconds()) || r.MessageIDs[0] != "m-1" {
		t.Fatalf("request = %+v ready %+v", r, r.Ready)
	}
}

// TestDeliverImmediate_SanitisesOnExecPath: the exec path now uses the
// shared steps, so text is sanitised there too (design v2.22 §5.3): a
// pasted paste-end marker cannot end the bracketed paste.
func TestDeliverImmediate_SanitisesOnExecPath(t *testing.T) {
	var stdin string
	mgr := newDeliveryTestManager(shippedSpec, new([]string))
	mgr.Runtime.(*runtime.MockRuntime).ExecWithStdinFunc = func(_ context.Context, _ string, _ []string, r io.Reader) (string, error) {
		b, _ := io.ReadAll(r)
		stdin = string(b)
		return "", nil
	}
	if err := mgr.deliverImmediate(context.Background(), "test-agent", "", "a\x1b[201~b\u009bc\r", false); err != nil {
		t.Fatal(err)
	}
	if stdin != "a[201~bc" {
		t.Fatalf("stdin = %q, want the sanitised text", stdin)
	}
}

// TestConduitDelivery_LogsNoText: the broker's conduit delivery lines carry
// ids, counts and outcomes, never the text or key names.
func TestConduitDelivery_LogsNoText(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	m.SetConduitDeliverer(&fakeDeliverer{answers: []fakeAnswer{{status: 404}}})
	if err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "SENTINEL-BROKER-TEXT", messageIDs: []string{"m"}}); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "message delivery over conduit") {
		t.Fatalf("no conduit delivery line: %q", out)
	}
	for _, bad := range []string{"SENTINEL-BROKER-TEXT", "Enter"} {
		if strings.Contains(out, bad) {
			t.Fatalf("log contains %q: %q", bad, out)
		}
	}
}

// TestConduitDelivery_OversizeUsesExec (review R3): a delivery too large
// for the route that cannot be split along messages (an interrupt or a
// single message; a buffered flush of several messages is split instead,
// TestConduitDelivery_SplitOversizeFlush) never goes to the hub; it uses
// exec, and when exec fails the error names the limit and is final.
func TestConduitDelivery_OversizeUsesExec(t *testing.T) {
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("m-%d", i)
		}
		return out
	}
	cases := map[string]struct {
		text  string
		ids   []string
		field string
	}{
		"text 512 KiB + 1":       {strings.Repeat("x", agentcontrol.MaxDeliverText+1), []string{"m"}, "text"},
		"encoded text too large": {strings.Repeat("<", 200*1024), []string{"m"}, "text"},
		"65 messages":            {"hello", ids(65), "message_ids"},
	}
	for name, tc := range cases {
		for _, execOK := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s exec=%t", name, execOK), func(t *testing.T) {
				var execs []string
				m := newConduitTestManager(t, true, shippedSpec, &execs)
				if !execOK {
					m.Runtime.(*runtime.MockRuntime).ExecWithStdinFunc = func(context.Context, string, []string, io.Reader) (string, error) {
						return "", errors.New("no exec connector")
					}
				}
				d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
				m.SetConduitDeliverer(d)
				err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: tc.text, messageIDs: tc.ids})
				if d.calls() != 0 {
					t.Fatalf("hub called %d times for an oversize flush", d.calls())
				}
				if execOK {
					if err != nil || !execDelivered(execs) {
						t.Fatalf("err %v execs %v; want delivered over exec", err, execs)
					}
					return
				}
				var final *finalDeliveryError
				if !errors.As(err, &final) || !strings.Contains(err.Error(), "route limits") || !strings.Contains(err.Error(), tc.field) {
					t.Fatalf("err = %v; want a final error naming %s", err, tc.field)
				}
			})
		}
	}
	// Control: just inside the raw limit, with plain text, uses conduit.
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
	m.SetConduitDeliverer(d)
	if err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: strings.Repeat("x", agentcontrol.MaxDeliverText-1024), messageIDs: ids(64)}); err != nil || d.calls() != 1 {
		t.Fatalf("control: err %v calls %d", err, d.calls())
	}
}

// nopPreDelivery stands in for a message's attachment work.
type nopPreDelivery struct{}

func (nopPreDelivery) BeforeText(context.Context, runtime.Runtime, string) string { return "" }
func (nopPreDelivery) Discard()                                                   {}

// TestConduitDelivery_AttachmentsUseExec (review FYI, design v2.22 §1.6): a
// buffered flush or an interrupt carrying attachments uses exec, never the
// hub.
func TestConduitDelivery_AttachmentsUseExec(t *testing.T) {
	t.Run("interrupt", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
		m.SetConduitDeliverer(d)
		ctx := WithPreDelivery(WithDeliveryMessageID(context.Background(), "m-1"), nopPreDelivery{})
		if err := m.Message(ctx, "test-agent", "", "with file", true); err != nil {
			t.Fatal(err)
		}
		if d.calls() != 0 || len(execs) == 0 {
			t.Fatalf("hub calls %d, execs %v; want exec only", d.calls(), execs)
		}
	})
	t.Run("buffered", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
		m.SetConduitDeliverer(d)
		done := make(chan struct{})
		m.msgBuffer = NewMessageBuffer(time.Hour, func(string, string, string, bool) error { return nil })
		m.msgBuffer.preDeliver = func(context.Context, string, string, PreDelivery) string { return "" }
		m.msgBuffer.deliverFlush = func(f bufferedFlush) error {
			defer close(done)
			if !f.hasAttachments {
				t.Error("flush lost the attachment flag")
			}
			return m.deliver(context.Background(), deliveryRequest{agentID: f.agentID, message: f.text,
				messageIDs: f.messageIDs, hasAttachments: f.hasAttachments})
		}
		defer m.msgBuffer.Close()
		m.msgBuffer.sendWithID("test-agent", "", "plain", "m-1", nil, nil)
		m.msgBuffer.sendWithID("test-agent", "", "with file", "m-2", nil, nopPreDelivery{})
		flushNow(m)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("no flush")
		}
		if d.calls() != 0 || len(execs) == 0 {
			t.Fatalf("hub calls %d, execs %v; want exec only", d.calls(), execs)
		}
	})
}

// execDelivered reports whether execs hold an exec delivery (a load-buffer
// step), after any reachability probe.
func execDelivered(execs []string) bool {
	for _, e := range execs {
		if strings.Contains(e, "load-buffer") {
			return true
		}
	}
	return false
}

// readyTestHarness is a delivery test harness with its own resolved ready
// spec.
type readyTestHarness struct {
	deliveryTestHarness
	ready api.ReadySpec
}

func (h *readyTestHarness) ReadySpec() api.ReadySpec { return h.ready }

// TestConduitDelivery_EffectiveReadySpecBounds (review P2-R1): the
// harness's resolved readiness spec, not the broker's default timings, is
// checked against the route bounds before conduit is chosen. Out of bounds
// uses exec (or fails, named, without exec); in bounds goes to the hub and
// carries the spec unchanged.
func TestConduitDelivery_EffectiveReadySpecBounds(t *testing.T) {
	cases := map[string]struct {
		spec  api.ReadySpec
		field string
	}{
		"settle 11s":  {api.ReadySpec{Strategy: "hook", Settle: 11 * time.Second, Timeout: 90 * time.Second}, "ready.settle"},
		"timeout 91s": {api.ReadySpec{Strategy: "hook", Settle: 1500 * time.Millisecond, Timeout: 91 * time.Second}, "ready.timeout"},
		"delay 11s":   {api.ReadySpec{Strategy: "delay", Settle: 11 * time.Second}, "ready.settle"},
	}
	for name, tc := range cases {
		for _, execOK := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s exec=%t", name, execOK), func(t *testing.T) {
				var execs []string
				m := newConduitTestManager(t, true, shippedSpec, &execs)
				m.newHarness = func(string) api.Harness {
					return &readyTestHarness{deliveryTestHarness: deliveryTestHarness{spec: shippedSpec}, ready: tc.spec}
				}
				if !execOK {
					withoutExec(m)
				}
				d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
				m.SetConduitDeliverer(d)
				err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}})
				if d.calls() != 0 {
					t.Fatalf("hub called for an out-of-bounds readiness spec")
				}
				if execOK {
					if err != nil || !execDelivered(execs) {
						t.Fatalf("err %v execs %v; want exec", err, execs)
					}
					return
				}
				var final *finalDeliveryError
				if !errors.As(err, &final) || !strings.Contains(err.Error(), tc.field) || !strings.Contains(err.Error(), "exec unavailable") {
					t.Fatalf("err = %v; want a final error naming %s", err, tc.field)
				}
			})
		}
	}
	t.Run("in bounds", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		spec := api.ReadySpec{Strategy: "hook", Settle: 2 * time.Second, Timeout: 60 * time.Second}
		m.newHarness = func(string) api.Harness {
			return &readyTestHarness{deliveryTestHarness: deliveryTestHarness{spec: shippedSpec}, ready: spec}
		}
		d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
		m.SetConduitDeliverer(d)
		if err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}, readyWanted: true}); err != nil {
			t.Fatal(err)
		}
		if d.calls() != 1 || len(execs) != 0 {
			t.Fatalf("calls %d execs %v", d.calls(), execs)
		}
		if r := d.reqs[0].Ready; r == nil || r.Strategy != "hook" || r.SettleMS != 2000 || r.TimeoutMS != 60000 {
			t.Fatalf("ready block = %+v, want the harness spec unchanged", r)
		}
	})
	t.Run("agent refuses its local spec", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		d := &fakeDeliverer{answers: []fakeAnswer{{status: 422, resp: agentcontrol.DeliverResponse{Outcome: agentcontrol.OutcomeOutOfBounds, Field: "ready.settle"}}}}
		m.SetConduitDeliverer(d)
		if err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}}); err != nil {
			t.Fatal(err)
		}
		if d.calls() != 1 || !execDelivered(execs) {
			t.Fatalf("calls %d execs %v; want one refusal then exec at once", d.calls(), execs)
		}
	})
}

// TestConduitDelivery_InFlightDuplicateNeverFails (review FV1-N1): when the
// hub answers that the same delivery is in flight under another call, this
// call ends without an error: no exec fallback, no retry, and no failure
// report that would fail the owner's rows (buffered callback or the
// interrupt's synchronous answer to ExecuteAgentDM).
func TestConduitDelivery_InFlightDuplicateNeverFails(t *testing.T) {
	inFlight := fakeAnswer{status: 409, resp: agentcontrol.DeliverResponse{Outcome: agentcontrol.OutcomeInFlight}}
	t.Run("interrupt", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		d := &fakeDeliverer{answers: []fakeAnswer{inFlight}}
		m.SetConduitDeliverer(d)
		if err := m.Message(WithDeliveryMessageID(context.Background(), "m-1"), "test-agent", "", "stop", true); err != nil {
			t.Fatalf("interrupt answered %v; ExecuteAgentDM would fail the owner's row", err)
		}
		if d.calls() != 1 || len(execs) != 0 {
			t.Fatalf("calls %d execs %v; want one call and no exec", d.calls(), execs)
		}
	})
	t.Run("buffered", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		d := &fakeDeliverer{answers: []fakeAnswer{inFlight}}
		m.SetConduitDeliverer(d)
		done := make(chan struct{})
		var failed atomic.Bool
		m.msgBuffer = NewMessageBuffer(time.Hour, func(string, string, string, bool) error { return nil })
		m.msgBuffer.deliverFlush = func(f bufferedFlush) error {
			defer close(done)
			return m.deliver(context.Background(), deliveryRequest{agentID: f.agentID, message: f.text, messageIDs: f.messageIDs})
		}
		defer m.msgBuffer.Close()
		m.msgBuffer.sendWithID("test-agent", "", "hello", "m-1", func(error) { failed.Store(true) }, nil)
		flushNow(m)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("no flush")
		}
		if failed.Load() {
			t.Fatal("failure handler called: /message-failures would fail the owner's rows")
		}
		if d.calls() != 1 || len(execs) != 0 {
			t.Fatalf("calls %d execs %v", d.calls(), execs)
		}
	})
}

// warnPreDelivery is attachment work that failed, as on a runtime without
// exec: it appends the "not delivered" line to the text.
type warnPreDelivery struct{}

func (warnPreDelivery) BeforeText(context.Context, runtime.Runtime, string) string {
	return "\n[attachment report.pdf not delivered]"
}
func (warnPreDelivery) Discard() {}

// TestConduitDelivery_AttachmentsWithoutExec (review FV1-N2): where the
// runtime has no exec, a message with attachments is still delivered: the
// attachment work's "not delivered" lines are in the text, which goes over
// conduit. Where exec exists, attachments stay on exec
// (TestConduitDelivery_AttachmentsUseExec).
func TestConduitDelivery_AttachmentsWithoutExec(t *testing.T) {
	noExec := withoutExec
	t.Run("interrupt", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		noExec(m)
		d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
		m.SetConduitDeliverer(d)
		ctx := WithPreDelivery(WithDeliveryMessageID(context.Background(), "m-1"), warnPreDelivery{})
		if err := m.Message(ctx, "test-agent", "", "see file", true); err != nil {
			t.Fatal(err)
		}
		if d.calls() != 1 || !strings.Contains(*d.reqs[0].Text, "see file") || !strings.Contains(*d.reqs[0].Text, "not delivered") {
			t.Fatalf("calls %d; want the text with its warning over conduit", d.calls())
		}
	})
	t.Run("buffered", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		noExec(m)
		d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
		m.SetConduitDeliverer(d)
		done := make(chan error, 1)
		m.msgBuffer = NewMessageBuffer(time.Hour, func(string, string, string, bool) error { return nil })
		m.msgBuffer.preDeliver = func(ctx context.Context, _, _ string, pd PreDelivery) string { return pd.BeforeText(ctx, nil, "") }
		m.msgBuffer.deliverFlush = func(f bufferedFlush) error {
			err := m.deliver(context.Background(), deliveryRequest{agentID: f.agentID, message: f.text,
				messageIDs: f.messageIDs, hasAttachments: f.hasAttachments})
			done <- err
			return err
		}
		defer m.msgBuffer.Close()
		m.msgBuffer.sendWithID("test-agent", "", "see file", "m-1", nil, warnPreDelivery{})
		flushNow(m)
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no flush")
		}
		if d.calls() != 1 || !strings.Contains(*d.reqs[0].Text, "not delivered") {
			t.Fatalf("calls %d; want the text with its warning over conduit", d.calls())
		}
	})
}

// TestConduitDelivery_InterruptWaitsBehindFlush (review P2-O1, design §2.3):
// on conduit the injection lock is held across the hub call, which
// includes the agent's readiness wait, so an interrupt that arrives
// during a buffered flush waits for it and never overtakes it.
func TestConduitDelivery_InterruptWaitsBehindFlush(t *testing.T) {
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	entered, release := make(chan struct{}), make(chan struct{})
	var order []string
	var mu sync.Mutex
	d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
	first := true
	d.onCall = func() {
		mu.Lock()
		isFirst := first
		first = false
		mu.Unlock()
		if isFirst {
			close(entered)
			<-release
			// Record completion while the delivery lock is still held so
			// scheduler preemption after unlock cannot reorder the slice.
			mu.Lock()
			order = append(order, "flush")
			mu.Unlock()
			return
		}
		mu.Lock()
		order = append(order, "interrupt")
		mu.Unlock()
	}
	m.SetConduitDeliverer(d)
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		_ = m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "buffered", messageIDs: []string{"m-1"}, readyWanted: true})
	}()
	<-entered
	intDone := make(chan struct{})
	go func() {
		defer close(intDone)
		_ = m.Message(WithDeliveryMessageID(context.Background(), "m-2"), "test-agent", "", "stop", true)
	}()
	time.Sleep(100 * time.Millisecond)
	if d.calls() != 1 {
		t.Fatalf("the interrupt reached the hub (%d calls) while the flush held the lock", d.calls())
	}
	close(release)
	<-flushDone
	<-intDone
	if d.calls() != 2 || !slices.Equal(order, []string{"flush", "interrupt"}) || d.reqs[0].Op != agentcontrol.OpPaste || d.reqs[1].Op != agentcontrol.OpInterruptPaste {
		t.Fatalf("calls %d order %v", d.calls(), order)
	}
}

// capRuntime is a mock runtime with a static exec capability.
type capRuntime struct {
	*runtime.MockRuntime
	exec bool
}

func (c *capRuntime) ExecAvailable() bool { return c.exec }

// withoutExec makes m's runtime one without exec, as Cloud Run without an
// exec connector: it reports no exec capability, and exec calls fail.
func withoutExec(m *AgentManager) {
	mock := m.Runtime.(*runtime.MockRuntime)
	mock.ExecFunc = func(context.Context, string, []string) (string, error) {
		return "", errors.New("cloudrun: exec connector not configured")
	}
	mock.ExecWithStdinFunc = func(context.Context, string, []string, io.Reader) (string, error) {
		return "", errors.New("cloudrun: exec connector not configured")
	}
	m.Runtime = &capRuntime{MockRuntime: mock, exec: false}
}

// TestConduitDelivery_StartingTmuxIsNotNoExec (review FV2-N1): when the
// conduit attempt ends in exec fallback while the agent's tmux session is
// still starting, the broker does not conclude "no exec": it runs the
// readiness wait and delivers over exec once the session is up.
func TestConduitDelivery_StartingTmuxIsNotNoExec(t *testing.T) {
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	m.readyTimings = harnessReadyTimings{PollInterval: time.Millisecond, Deadline: 5 * time.Second, SettleFallback: time.Nanosecond}
	mock := m.Runtime.(*runtime.MockRuntime)
	var mu sync.Mutex
	probes := 0
	mock.ExecFunc = func(_ context.Context, _ string, cmd []string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		execs = append(execs, strings.Join(cmd, " "))
		if len(cmd) > 1 && cmd[1] == "has-session" {
			// tmux ran and found no session yet: exec works.
			return "", errors.New("exit status 1: no server running")
		}
		if cmd[0] == "sh" { // the readiness probe
			probes++
			if probes == 1 {
				return "session=\nnow=200\n", nil // tmux not up yet
			}
			return "session=100\nnow=200\ninitrun=\ninitspec=\nready=\nreadymtime=\n", nil
		}
		return "", nil
	}
	m.SetConduitDeliverer(&fakeDeliverer{answers: []fakeAnswer{answer(503, "not_reached")}})
	err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}, readyWanted: true})
	if err != nil {
		t.Fatalf("err = %v; want delivered over exec after the readiness wait", err)
	}
	if probes < 2 || !execDelivered(execs) {
		t.Fatalf("probes %d execs %v", probes, execs)
	}
}

// TestConduitDelivery_TransientExecErrorIsOrdinary (review FV2-N1): with a
// runtime that has exec, a transient exec error on the fallback is an
// ordinary (retryable) delivery error, not "exec unavailable".
func TestConduitDelivery_TransientExecErrorIsOrdinary(t *testing.T) {
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	m.Runtime.(*runtime.MockRuntime).ExecWithStdinFunc = func(context.Context, string, []string, io.Reader) (string, error) {
		return "", errors.New("transient: connection reset")
	}
	m.SetConduitDeliverer(&fakeDeliverer{answers: []fakeAnswer{{status: http.StatusNotFound}}})
	err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}})
	if err == nil || strings.Contains(err.Error(), "exec unavailable") {
		t.Fatalf("err = %v; want the exec error itself", err)
	}
}

// TestConduitDelivery_NoConnectorFailsFastNamed (review FV2-N1): a runtime
// without exec capability fails a fallback at once with a named reason,
// running no exec command at all.
func TestConduitDelivery_NoConnectorFailsFastNamed(t *testing.T) {
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	withoutExec(m)
	m.SetConduitDeliverer(&fakeDeliverer{answers: []fakeAnswer{{status: http.StatusNotFound}}})
	start := time.Now()
	err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}, readyWanted: true})
	var final *finalDeliveryError
	if !errors.As(err, &final) || !strings.Contains(err.Error(), "exec unavailable") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second || len(execs) != 0 {
		t.Fatalf("took %s, execs %v; want no exec and no readiness wait", time.Since(start), execs)
	}
}

// parts builds n buffered-flush parts with the given text maker.
func makeParts(n int, text func(i int) string) ([]deliveryPart, []string) {
	parts := make([]deliveryPart, n)
	ids := make([]string, n)
	for i := range parts {
		parts[i] = deliveryPart{text: text(i), id: fmt.Sprintf("m-%d", i)}
		ids[i] = parts[i].id
	}
	return parts, ids
}

// TestConduitDelivery_SplitOversizeFlush (ptone Q3, amends design §1.6): a
// buffered flush too large for one conduit request (raw text, encoded
// size, or more than 64 messages) is split along its messages into ordered
// sub-flushes over conduit, each with its own delivery id and message
// rows, on every runtime (exec available or not); only the first waits
// for readiness.
func TestConduitDelivery_SplitOversizeFlush(t *testing.T) {
	cases := map[string]struct {
		n      int
		text   func(i int) string
		groups [][]string
	}{
		"raw text":        {3, func(i int) string { return fmt.Sprintf("%d", i) + strings.Repeat("x", 300*1024) }, [][]string{{"m-0"}, {"m-1"}, {"m-2"}}},
		"encoded text":    {3, func(i int) string { return strings.Repeat("<", 100*1024) }, [][]string{{"m-0"}, {"m-1"}, {"m-2"}}},
		"65 messages":     {65, func(i int) string { return fmt.Sprintf("msg %d", i) }, nil},
		"two fit per one": {4, func(i int) string { return strings.Repeat("y", 200*1024) }, [][]string{{"m-0", "m-1"}, {"m-2", "m-3"}}},
	}
	for name, tc := range cases {
		for _, execOK := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s exec=%t", name, execOK), func(t *testing.T) {
				var execs []string
				m := newConduitTestManager(t, true, shippedSpec, &execs)
				if !execOK {
					withoutExec(m)
				}
				d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
				m.SetConduitDeliverer(d)
				parts, ids := makeParts(tc.n, tc.text)
				text, _ := joinParts(parts)
				err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: text, messageIDs: ids, parts: parts, readyWanted: true})
				if err != nil {
					t.Fatal(err)
				}
				if len(execs) != 0 {
					t.Fatalf("exec used: %v", execs)
				}
				var got [][]string
				seen := map[string]bool{}
				for i, r := range d.reqs {
					got = append(got, r.MessageIDs)
					if seen[r.DeliveryID] {
						t.Fatalf("delivery id %s reused", r.DeliveryID)
					}
					seen[r.DeliveryID] = true
					if err := r.FitsRoute(); err != nil {
						t.Fatalf("sub-flush %d does not fit: %v", i, err)
					}
					if (r.Ready != nil) != (i == 0) {
						t.Fatalf("sub-flush %d ready block %v; want only the first", i, r.Ready)
					}
				}
				var flat []string
				for _, g := range got {
					flat = append(flat, g...)
				}
				if !slices.Equal(flat, ids) {
					t.Fatalf("messages out of order or missing: %v", got)
				}
				if tc.groups != nil && !slices.EqualFunc(got, tc.groups, slices.Equal[[]string]) {
					t.Fatalf("groups = %v, want %v", got, tc.groups)
				}
				if tc.n == 65 && (len(got) != 2 || len(got[0]) != 64) {
					t.Fatalf("65 messages split as %d groups (first %d)", len(got), len(got[0]))
				}
			})
		}
	}
}

// TestConduitDelivery_SplitStopsAtFirstUndelivered: after a sub-flush that
// is not delivered (partial, a final refusal, or in flight under another
// call) no later sub-flush is sent; the buffer reports failures only for
// the messages from that sub-flush on (not for the one in flight, whose
// owner reports it), and does not retry.
func TestConduitDelivery_SplitStopsAtFirstUndelivered(t *testing.T) {
	cases := map[string]struct {
		second     fakeAnswer
		failedFrom int
	}{
		"partial":   {answer(200, agentcontrol.OutcomePartial), 1},
		"bound":     {answer(409, agentcontrol.OutcomeBound), 1},
		"in flight": {answer(409, agentcontrol.OutcomeInFlight), 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var execs []string
			m := newConduitTestManager(t, true, shippedSpec, &execs)
			d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered), tc.second, answer(200, agentcontrol.OutcomeDelivered)}}
			m.SetConduitDeliverer(d)
			var mu sync.Mutex
			var failed []int
			done := make(chan struct{})
			m.msgBuffer = NewMessageBuffer(time.Hour, func(string, string, string, bool) error { return nil })
			m.msgBuffer.deliverFlush = func(f bufferedFlush) error {
				defer close(done)
				return m.deliver(context.Background(), deliveryRequest{agentID: f.agentID, message: f.text,
					messageIDs: f.messageIDs, parts: f.parts})
			}
			defer m.msgBuffer.Close()
			for i := range 3 {
				i := i
				m.msgBuffer.sendWithID("test-agent", "", fmt.Sprintf("%d", i)+strings.Repeat("z", 300*1024), fmt.Sprintf("m-%d", i),
					func(error) { mu.Lock(); failed = append(failed, i); mu.Unlock() }, nil)
			}
			flushNow(m)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("no flush")
			}
			if d.calls() != 2 {
				t.Fatalf("%d sub-flushes sent; want 2 (stop after the second)", d.calls())
			}
			mu.Lock()
			defer mu.Unlock()
			var want []int
			for i := tc.failedFrom; i < 3; i++ {
				want = append(want, i)
			}
			slices.Sort(failed)
			if !slices.Equal(failed, want) {
				t.Fatalf("failure reported for %v, want %v", failed, want)
			}
		})
	}
}

// TestConduitDelivery_SplitSingleOversizeMessage: a message too large for
// one conduit request on its own is never split: it is its own sub-flush,
// delivered over exec where the runtime has it (then the sequence goes on),
// otherwise a named failure that stops the sequence.
func TestConduitDelivery_SplitSingleOversizeMessage(t *testing.T) {
	texts := []string{"small 0", strings.Repeat("h", agentcontrol.MaxDeliverText+1), "small 2"}
	for _, execOK := range []bool{true, false} {
		t.Run(fmt.Sprintf("exec=%t", execOK), func(t *testing.T) {
			var execs []string
			m := newConduitTestManager(t, true, shippedSpec, &execs)
			if !execOK {
				withoutExec(m)
			}
			d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
			m.SetConduitDeliverer(d)
			parts, ids := makeParts(3, func(i int) string { return texts[i] })
			text, _ := joinParts(parts)
			err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: text, messageIDs: ids, parts: parts})
			if execOK {
				if err != nil || d.calls() != 2 || !execDelivered(execs) {
					t.Fatalf("err %v calls %d execs %v; want conduit, exec, conduit", err, d.calls(), len(execs))
				}
				if d.reqs[0].MessageIDs[0] != "m-0" || d.reqs[1].MessageIDs[0] != "m-2" {
					t.Fatalf("order: %v %v", d.reqs[0].MessageIDs, d.reqs[1].MessageIDs)
				}
				return
			}
			var split *splitDeliveryError
			if !errors.As(err, &split) || split.failedFrom != 1 || !strings.Contains(err.Error(), "route limits") {
				t.Fatalf("err = %v; want a named failure from message 1", err)
			}
			if d.calls() != 1 {
				t.Fatalf("%d conduit calls; want only the first sub-flush", d.calls())
			}
		})
	}
}

func TestSplitParts(t *testing.T) {
	parts, _ := makeParts(5, func(i int) string { return strings.Repeat("a", 10) })
	fitsTwo := func(text string, ids []string) bool { return len(ids) <= 2 }
	got := splitParts(parts, fitsTwo)
	want := [][2]int{{0, 2}, {2, 4}, {4, 5}}
	if !slices.Equal(got, want) {
		t.Fatalf("groups = %v, want %v", got, want)
	}
	never := func(string, []string) bool { return false }
	if got := splitParts(parts, never); len(got) != 5 {
		t.Fatalf("one message per group expected, got %v", got)
	}
}

// flushNow runs m's buffered flush for test-agent at once, synchronously,
// as the debounce timer would: tests use a buffer whose timer never fires
// (an hour), so every message is queued before this one flush and nothing
// depends on timing.
func flushNow(m *AgentManager) {
	m.msgBuffer.flush("test-agent", bufferKey("test-agent", ""), true)
}

// TestConduitDelivery_DelivererClearedBeforeCall: SetConduitDeliverer(nil)
// can land between the transport check and the conduit call (each takes
// the lock on its own). The call then sends nothing and asks for exec, and
// the delivery goes over exec instead of panicking.
func TestConduitDelivery_DelivererClearedBeforeCall(t *testing.T) {
	var execs []string
	m := newConduitTestManager(t, true, shippedSpec, &execs)
	outcome, err := m.deliverOverConduit(context.Background(), &api.AgentInfo{ID: "hub-agent-1"}, &agentcontrol.DeliverRequest{DeliveryID: "d1"})
	if outcome != conduitUseExec || !errors.Is(err, ErrConduitUnavailable) {
		t.Fatalf("= %v %v; want conduitUseExec with ErrConduitUnavailable", outcome, err)
	}

	// Through deliver: the deliverer is cleared after the transport check.
	d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
	m.SetConduitDeliverer(d)
	m.newHarness = func(string) api.Harness {
		return &clearingHarness{deliveryTestHarness: deliveryTestHarness{spec: shippedSpec}, clear: func() { m.SetConduitDeliverer(nil) }}
	}
	if err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "x", messageIDs: []string{"m"}}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if d.calls() != 0 || !execDelivered(execs) {
		t.Fatalf("hub calls %d, execs %v; want exec", d.calls(), execs)
	}
}

// clearingHarness clears the deliverer when its ready spec is read: in
// deliver that happens after usesConduitTransport (in the route bounds
// check) and before the conduit call.
type clearingHarness struct {
	deliveryTestHarness
	clear func()
}

func (h *clearingHarness) ReadySpec() api.ReadySpec {
	h.clear()
	return h.deliveryTestHarness.ReadySpec()
}

func answerWithReason(status int, outcome, reason string) fakeAnswer {
	return fakeAnswer{status: status, resp: agentcontrol.DeliverResponse{Outcome: outcome, Reason: reason}}
}

// TestConduitDelivery_ErrAwaitingSessionOnlyOnNoSessionWithoutExec (ptone/scion#7881):
// ErrAwaitingSession is emitted iff runtime exec is unavailable and the final
// bounded conduit attempt received HTTP 503 with outcome=not_reached and
// reason=no_session. Every other failure or an exec-capable runtime leaves
// ErrAwaitingSession unset.
func TestConduitDelivery_ErrAwaitingSessionOnlyOnNoSessionWithoutExec(t *testing.T) {
	noSess := answerWithReason(http.StatusServiceUnavailable, "not_reached", agentcontrol.ReasonNoSession)
	notAdv := answerWithReason(http.StatusServiceUnavailable, "not_reached", agentcontrol.ReasonNotAdvertised)
	netDrop := fakeAnswer{err: fmt.Errorf("%w: eof", ErrConduitNotSent)}

	t.Run("no_exec_final_no_session_emits_awaiting_session", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		withoutExec(m)
		d := &fakeDeliverer{answers: []fakeAnswer{noSess}}
		m.SetConduitDeliverer(d)
		err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "hello", messageIDs: []string{"m-1"}})
		if !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("err = %v; want ErrAwaitingSession", err)
		}
		var final *finalDeliveryError
		if !errors.As(err, &final) {
			t.Fatalf("err = %T; want *finalDeliveryError", err)
		}
		if d.calls() != conduitNotReachedAttempts {
			t.Fatalf("calls = %d, want %d", d.calls(), conduitNotReachedAttempts)
		}
	})

	t.Run("no_exec_not_sent_then_final_no_session_emits_awaiting_session", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		withoutExec(m)
		d := &fakeDeliverer{answers: []fakeAnswer{netDrop, netDrop, noSess}}
		m.SetConduitDeliverer(d)
		err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "hello", messageIDs: []string{"m-1"}})
		if !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("err = %v; want ErrAwaitingSession", err)
		}
	})

	t.Run("exec_capable_falls_back_to_exec_never_awaiting_session", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		d := &fakeDeliverer{answers: []fakeAnswer{noSess}}
		m.SetConduitDeliverer(d)
		err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "hello", messageIDs: []string{"m-1"}})
		if err != nil {
			t.Fatalf("unexpected err on exec-capable runtime: %v", err)
		}
		if !execDelivered(execs) {
			t.Fatalf("expected exec fallback, got %v", execs)
		}
	})

	negative := map[string][]fakeAnswer{
		"not_advertised":                {notAdv},
		"503_without_reason":            {answer(http.StatusServiceUnavailable, "not_reached")},
		"429_rate_limited":              {answer(http.StatusTooManyRequests, "not_reached")},
		"422_unprocessable":             {answer(http.StatusUnprocessableEntity, "not_reached")},
		"501_not_implemented":           {answer(http.StatusNotImplemented, "not_reached")},
		"409_busy":                      {answer(http.StatusConflict, agentcontrol.OutcomeBusy)},
		"transport_not_sent":            {netDrop},
		"no_session_then_not_adv_final": {noSess, noSess, notAdv},
		"no_session_then_net_final":     {noSess, noSess, netDrop},
	}
	for name, script := range negative {
		t.Run(name, func(t *testing.T) {
			var execs []string
			m := newConduitTestManager(t, true, shippedSpec, &execs)
			withoutExec(m)
			d := &fakeDeliverer{answers: script}
			m.SetConduitDeliverer(d)
			err := m.deliver(context.Background(), deliveryRequest{agentID: "test-agent", message: "hello", messageIDs: []string{"m-1"}})
			if err == nil {
				t.Fatal("expected error without exec")
			}
			if errors.Is(err, ErrAwaitingSession) {
				t.Fatalf("case %s unexpectedly wrapped ErrAwaitingSession: %v", name, err)
			}
		})
	}
}

// TestConduitDelivery_SplitAwaitingSessionDoesNotTagUnsentTail verifies that
// when an oversize buffered flush is split into multiple sub-flushes and an
// early sub-flush stops with ErrAwaitingSession, only the sub-flush whose
// /deliver call actually received 503 no_session gets ErrAwaitingSession;
// later sub-flushes that were never sent get a plain failure error.
func TestConduitDelivery_SplitAwaitingSessionDoesNotTagUnsentTail(t *testing.T) {
	noSess := answerWithReason(http.StatusServiceUnavailable, "not_reached", agentcontrol.ReasonNoSession)
	okAns := answer(http.StatusOK, agentcontrol.OutcomeDelivered)

	t.Run("first_subflush_no_session", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		withoutExec(m)
		d := &fakeDeliverer{answers: []fakeAnswer{noSess}}
		m.SetConduitDeliverer(d)

		var mu sync.Mutex
		gotErrs := map[int]error{}
		done := make(chan struct{})
		m.msgBuffer = NewMessageBuffer(time.Hour, func(string, string, string, bool) error { return nil })
		m.msgBuffer.deliverFlush = func(f bufferedFlush) error {
			defer close(done)
			return m.deliver(context.Background(), deliveryRequest{agentID: f.agentID, message: f.text,
				messageIDs: f.messageIDs, parts: f.parts})
		}
		defer m.msgBuffer.Close()
		for i := range 3 {
			i := i
			m.msgBuffer.sendWithID("test-agent", "", fmt.Sprintf("%d", i)+strings.Repeat("z", 300*1024), fmt.Sprintf("m-%d", i),
				func(err error) { mu.Lock(); gotErrs[i] = err; mu.Unlock() }, nil)
		}
		flushNow(m)
		<-done

		mu.Lock()
		defer mu.Unlock()
		if len(gotErrs) != 3 {
			t.Fatalf("expected 3 callbacks, got %d", len(gotErrs))
		}
		if !errors.Is(gotErrs[0], ErrAwaitingSession) {
			t.Fatalf("sub-flush 0 should wrap ErrAwaitingSession, got %v", gotErrs[0])
		}
		for _, tail := range []int{1, 2} {
			if errors.Is(gotErrs[tail], ErrAwaitingSession) {
				t.Fatalf("unsent sub-flush %d must not wrap ErrAwaitingSession: %v", tail, gotErrs[tail])
			}
		}
	})

	t.Run("second_subflush_no_session", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		withoutExec(m)
		d := &fakeDeliverer{answers: []fakeAnswer{okAns, noSess, noSess, noSess, noSess}}
		m.SetConduitDeliverer(d)

		var mu sync.Mutex
		gotErrs := map[int]error{}
		done := make(chan struct{})
		m.msgBuffer = NewMessageBuffer(time.Hour, func(string, string, string, bool) error { return nil })
		m.msgBuffer.deliverFlush = func(f bufferedFlush) error {
			defer close(done)
			return m.deliver(context.Background(), deliveryRequest{agentID: f.agentID, message: f.text,
				messageIDs: f.messageIDs, parts: f.parts})
		}
		defer m.msgBuffer.Close()
		for i := range 3 {
			i := i
			m.msgBuffer.sendWithID("test-agent", "", fmt.Sprintf("%d", i)+strings.Repeat("z", 300*1024), fmt.Sprintf("m-%d", i),
				func(err error) { mu.Lock(); gotErrs[i] = err; mu.Unlock() }, nil)
		}
		flushNow(m)
		<-done

		mu.Lock()
		defer mu.Unlock()
		if _, ok := gotErrs[0]; ok {
			t.Fatalf("delivered sub-flush 0 must not fail: %v", gotErrs[0])
		}
		if !errors.Is(gotErrs[1], ErrAwaitingSession) {
			t.Fatalf("sub-flush 1 should wrap ErrAwaitingSession, got %v", gotErrs[1])
		}
		if errors.Is(gotErrs[2], ErrAwaitingSession) {
			t.Fatalf("unsent sub-flush 2 must not wrap ErrAwaitingSession: %v", gotErrs[2])
		}
	})
}

// TestConduitVsExec_SuccessHandlerOnlyOnExec (ptone/scion#9015): conduit
// delivery already marks the message delivered on the hub inside /deliver, so
// the broker's DeliverySuccessHandler must fire ONLY when delivery completes
// via runtime exec (including fallback from conduit to exec), never on a
// conduit-finalized delivery.
func TestConduitVsExec_SuccessHandlerOnlyOnExec(t *testing.T) {
	t.Run("conduit_success_does_not_invoke_onSuccess", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		d := &fakeDeliverer{answers: []fakeAnswer{{status: http.StatusOK, resp: agentcontrol.DeliverResponse{Outcome: agentcontrol.OutcomeDelivered}}}}
		m.SetConduitDeliverer(d)

		var calls atomic.Int32
		err := m.deliver(context.Background(), deliveryRequest{
			agentID:    "test-agent",
			message:    "hello conduit",
			messageIDs: []string{"m-conduit-1"},
			onSuccess:  []DeliverySuccessHandler{func() { calls.Add(1) }},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("onSuccess called %d times on conduit delivery, want 0 (no double report)", got)
		}
		if len(execs) != 0 {
			t.Fatalf("expected 0 exec calls, got %v", execs)
		}
	})

	t.Run("exec_fallback_invokes_onSuccess_once", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		d := &fakeDeliverer{answers: []fakeAnswer{{err: ErrConduitUnavailable}}}
		m.SetConduitDeliverer(d)

		var calls atomic.Int32
		err := m.deliver(context.Background(), deliveryRequest{
			agentID:    "test-agent",
			message:    "hello exec fallback",
			messageIDs: []string{"m-exec-1"},
			onSuccess:  []DeliverySuccessHandler{func() { calls.Add(1) }},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("onSuccess called %d times on exec fallback, want 1", got)
		}
		if len(execs) == 0 {
			t.Fatal("expected exec calls for fallback delivery")
		}
	})
}

// TestAgentManager_Message_SuccessHandlerWiring (ptone/scion#9015, sec1 M1):
// exercises the real NewManager + AgentManager.Message paths (buffered flush
// through NewManager's deliverFlush, synchronous interrupt, and oversize split
// flushes) so production wiring and per-sub-flush attribution are pinned.
func TestAgentManager_Message_SuccessHandlerWiring(t *testing.T) {
	newRealManager := func(t *testing.T, labelled bool, execs *[]string, execErr func() error) *AgentManager {
		t.Helper()
		orig := conduitDeliverRuntimes
		conduitDeliverRuntimes = map[string]bool{"mock": true}
		origBackoff := conduitRetryBackoff
		conduitRetryBackoff = time.Millisecond
		t.Cleanup(func() { conduitDeliverRuntimes, conduitRetryBackoff = orig, origBackoff })

		labels := map[string]string{"scion.name": "test-agent"}
		if labelled {
			labels[LabelConduitDeliver] = "true"
		}
		var mu sync.Mutex
		rt := &runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{{ID: "hub-agent-1", ContainerID: "c-1", Name: "test-agent", Labels: labels}}, nil
			},
			ExecFunc: func(_ context.Context, _ string, cmd []string) (string, error) {
				mu.Lock()
				*execs = append(*execs, strings.Join(cmd, " "))
				mu.Unlock()
				if execErr != nil {
					if err := execErr(); err != nil {
						return "", err
					}
				}
				return "", nil
			},
			ExecWithStdinFunc: func(_ context.Context, _ string, cmd []string, _ io.Reader) (string, error) {
				mu.Lock()
				*execs = append(*execs, strings.Join(cmd, " "))
				mu.Unlock()
				if execErr != nil {
					if err := execErr(); err != nil {
						return "", err
					}
				}
				return "", nil
			},
		}
		m := NewManager(rt).(*AgentManager)
		m.newHarness = func(string) api.Harness { return &deliveryTestHarness{spec: shippedSpec} }
		m.msgBuffer.bufferDelay = time.Hour
		m.msgBuffer.waitReady = nil
		m.msgBuffer.maxFlushAttempts = 1
		t.Cleanup(func() { m.Close() })
		return m
	}

	t.Run("buffered_exec_invokes_onSuccess_through_NewManager_deliverFlush", func(t *testing.T) {
		var execs []string
		m := newRealManager(t, false, &execs, nil)

		var calls atomic.Int32
		ctx := WithDeliveryMessageID(
			WithDeliverySuccessHandler(context.Background(), func() { calls.Add(1) }),
			"m-buf-1",
		)
		if err := m.Message(ctx, "test-agent", "", "hello buffered", false); err != nil {
			t.Fatalf("Message: %v", err)
		}
		flushNow(m)

		if got := calls.Load(); got != 1 {
			t.Fatalf("onSuccess called %d times, want 1", got)
		}
		if !execDelivered(execs) {
			t.Fatalf("expected exec delivery, got %v", execs)
		}
	})

	t.Run("buffered_exec_failure_never_invokes_onSuccess", func(t *testing.T) {
		var execs []string
		m := newRealManager(t, false, &execs, func() error { return errors.New("tmux send-keys failed") })

		var okCalls, failCalls atomic.Int32
		ctx := WithDeliveryMessageID(
			WithDeliverySuccessHandler(
				WithDeliveryFailureHandler(context.Background(), func(error) { failCalls.Add(1) }),
				func() { okCalls.Add(1) },
			),
			"m-buf-fail-1",
		)
		if err := m.Message(ctx, "test-agent", "", "hello buffered fail", false); err != nil {
			t.Fatalf("Message: %v", err)
		}
		flushNow(m)

		if got := okCalls.Load(); got != 0 {
			t.Fatalf("onSuccess called %d times on buffered exec failure, want 0", got)
		}
		if got := failCalls.Load(); got != 1 {
			t.Fatalf("onFailure called %d times on buffered exec failure, want 1", got)
		}
		if len(execs) == 0 {
			t.Fatal("expected exec attempt before failure")
		}
	})

	t.Run("buffered_conduit_delivered_does_not_invoke_onSuccess", func(t *testing.T) {
		var execs []string
		m := newRealManager(t, true, &execs, nil)
		d := &fakeDeliverer{answers: []fakeAnswer{answer(http.StatusOK, agentcontrol.OutcomeDelivered)}}
		m.SetConduitDeliverer(d)

		var calls atomic.Int32
		ctx := WithDeliveryMessageID(
			WithDeliverySuccessHandler(context.Background(), func() { calls.Add(1) }),
			"m-buf-conduit-1",
		)
		if err := m.Message(ctx, "test-agent", "", "hello conduit buffered", false); err != nil {
			t.Fatalf("Message: %v", err)
		}
		flushNow(m)

		if got := calls.Load(); got != 0 {
			t.Fatalf("onSuccess called %d times on conduit delivery, want 0", got)
		}
		if d.calls() != 1 || len(execs) != 0 {
			t.Fatalf("conduit calls=%d execs=%v; want 1 conduit call and 0 execs", d.calls(), execs)
		}
	})

	t.Run("interrupt_exec_invokes_onSuccess", func(t *testing.T) {
		var execs []string
		m := newRealManager(t, false, &execs, nil)

		var calls atomic.Int32
		ctx := WithDeliveryMessageID(
			WithDeliverySuccessHandler(context.Background(), func() { calls.Add(1) }),
			"m-int-1",
		)
		if err := m.Message(ctx, "test-agent", "", "stop now", true); err != nil {
			t.Fatalf("Message(interrupt): %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("onSuccess called %d times on interrupt exec, want 1", got)
		}
		if !execDelivered(execs) {
			t.Fatalf("expected exec delivery on interrupt, got %v", execs)
		}
	})

	t.Run("interrupt_exec_failure_never_invokes_onSuccess", func(t *testing.T) {
		var execs []string
		m := newRealManager(t, false, &execs, func() error { return errors.New("tmux interrupt send-keys failed") })

		var okCalls, failCalls atomic.Int32
		ctx := WithDeliveryMessageID(
			WithDeliverySuccessHandler(
				WithDeliveryFailureHandler(context.Background(), func(error) { failCalls.Add(1) }),
				func() { okCalls.Add(1) },
			),
			"m-int-fail-1",
		)
		err := m.Message(ctx, "test-agent", "", "stop now fail", true)
		if err == nil {
			t.Fatal("expected error from failing interrupt exec delivery")
		}
		if got := okCalls.Load(); got != 0 {
			t.Fatalf("onSuccess called %d times on interrupt exec failure, want 0", got)
		}
		if got := failCalls.Load(); got != 0 {
			t.Fatalf("onFailure called %d times on synchronous interrupt path, want 0 (error returned directly)", got)
		}
		if len(execs) == 0 {
			t.Fatal("expected exec attempt before failure")
		}
	})

	t.Run("split_flush_attributes_onSuccess_per_subflush_and_failure_wins_on_later_group", func(t *testing.T) {
		var execs []string
		m := newRealManager(t, true, &execs, nil)
		// Sub-flush 0 falls back to exec and succeeds; sub-flush 1 gets a final
		// conduit error (409 bound) so the split stops and sub-flushes 1..2 fail.
		d := &fakeDeliverer{answers: []fakeAnswer{
			{err: ErrConduitUnavailable},
			answer(http.StatusConflict, agentcontrol.OutcomeBound),
		}}
		m.SetConduitDeliverer(d)

		var mu sync.Mutex
		var succeeded []int
		var failed []int
		for i := range 3 {
			idx := i
			ctx := WithDeliveryMessageID(
				WithDeliverySuccessHandler(
					WithDeliveryFailureHandler(context.Background(), func(error) {
						mu.Lock()
						failed = append(failed, idx)
						mu.Unlock()
					}),
					func() {
						mu.Lock()
						succeeded = append(succeeded, idx)
						mu.Unlock()
					},
				),
				fmt.Sprintf("m-split-%d", idx),
			)
			text := fmt.Sprintf("%d", idx) + strings.Repeat("z", 300*1024)
			if err := m.Message(ctx, "test-agent", "", text, false); err != nil {
				t.Fatalf("Message(%d): %v", idx, err)
			}
		}
		flushNow(m)

		mu.Lock()
		defer mu.Unlock()
		slices.Sort(succeeded)
		slices.Sort(failed)
		if !slices.Equal(succeeded, []int{0}) {
			t.Fatalf("onSuccess fired for %v, want [0] only", succeeded)
		}
		if !slices.Equal(failed, []int{1, 2}) {
			t.Fatalf("onFailure fired for %v, want [1 2]", failed)
		}
		if !execDelivered(execs) {
			t.Fatalf("expected exec fallback for sub-flush 0, got %v", execs)
		}
		if d.calls() != 2 {
			t.Fatalf("conduit calls = %d, want 2 (sub-flush 0 fallback + sub-flush 1 failure)", d.calls())
		}
	})

	t.Run("split_flush_second_subflush_exec_failure_only_credits_first", func(t *testing.T) {
		var execs []string
		// Both sub-flush 0 and sub-flush 1 fall back to exec; exec succeeds for
		// sub-flush 0 (d.calls() == 1) and fails for sub-flush 1 (d.calls() >= 2).
		d := &fakeDeliverer{answers: []fakeAnswer{
			{err: ErrConduitUnavailable},
			{err: ErrConduitUnavailable},
		}}
		m := newRealManager(t, true, &execs, func() error {
			if d.calls() >= 2 {
				return errors.New("tmux exec failed on second split part")
			}
			return nil
		})
		m.SetConduitDeliverer(d)

		var mu sync.Mutex
		var succeeded []int
		var failed []int
		for i := range 3 {
			idx := i
			ctx := WithDeliveryMessageID(
				WithDeliverySuccessHandler(
					WithDeliveryFailureHandler(context.Background(), func(error) {
						mu.Lock()
						failed = append(failed, idx)
						mu.Unlock()
					}),
					func() {
						mu.Lock()
						succeeded = append(succeeded, idx)
						mu.Unlock()
					},
				),
				fmt.Sprintf("m-split-exec-fail-%d", idx),
			)
			text := fmt.Sprintf("%d", idx) + strings.Repeat("z", 300*1024)
			if err := m.Message(ctx, "test-agent", "", text, false); err != nil {
				t.Fatalf("Message(%d): %v", idx, err)
			}
		}
		flushNow(m)

		mu.Lock()
		defer mu.Unlock()
		slices.Sort(succeeded)
		slices.Sort(failed)
		if !slices.Equal(succeeded, []int{0}) {
			t.Fatalf("onSuccess fired for %v, want [0] only", succeeded)
		}
		if !slices.Equal(failed, []int{1, 2}) {
			t.Fatalf("onFailure fired for %v, want [1 2]", failed)
		}
		if d.calls() != 2 {
			t.Fatalf("conduit calls = %d, want 2 (sub-flush 0 fallback + sub-flush 1 fallback)", d.calls())
		}
	})
}

// namedMockRuntime wraps runtime.MockRuntime with a configurable Name() for
// testing per-runtime conduit delivery gating.
type namedMockRuntime struct {
	*runtime.MockRuntime
	name string
}

func (r *namedMockRuntime) Name() string { return r.name }

func newNamedConduitTestManager(t *testing.T, rtName string, labelled bool, execs *[]string) *AgentManager {
	t.Helper()
	origBackoff := conduitRetryBackoff
	conduitRetryBackoff = time.Millisecond
	t.Cleanup(func() { conduitRetryBackoff = origBackoff })
	labels := map[string]string{"scion.name": "test-agent"}
	if labelled {
		labels[LabelConduitDeliver] = "true"
	}
	var mu sync.Mutex
	base := &runtime.MockRuntime{
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return []api.AgentInfo{{ID: "hub-agent-1", ContainerID: "c-1", Name: "test-agent", Labels: labels}}, nil
		},
		ExecFunc: func(_ context.Context, _ string, cmd []string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			*execs = append(*execs, strings.Join(cmd, " "))
			return "", nil
		},
		ExecWithStdinFunc: func(_ context.Context, _ string, cmd []string, _ io.Reader) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			*execs = append(*execs, strings.Join(cmd, " "))
			return "", nil
		},
	}
	return &AgentManager{
		Runtime:    &namedMockRuntime{MockRuntime: base, name: rtName},
		newHarness: func(string) api.Harness { return &deliveryTestHarness{spec: shippedSpec} },
	}
}

// TestConduitDelivery_RuntimeGating verifies server.broker.conduit_deliver_runtimes
// routing on AgentManager: default {cloudrun, kubernetes, docker}, explicit
// overrides ([cloudrun], [podman]), and explicit empty ([]).
func TestConduitDelivery_RuntimeGating(t *testing.T) {
	cases := []struct {
		name        string
		configured  []string // nil = unset (default)
		runtimeName string
		wantConduit bool
	}{
		{"unset/cloudrun", nil, "cloudrun", true},
		{"unset/kubernetes", nil, "kubernetes", true},
		{"unset/docker", nil, "docker", true},
		{"unset/podman", nil, "podman", false},
		{"unset/container (apple)", nil, "container", false},
		{"cloudrun-only/cloudrun", []string{"cloudrun"}, "cloudrun", true},
		{"cloudrun-only/kubernetes", []string{"cloudrun"}, "kubernetes", false},
		{"cloudrun-only/docker", []string{"cloudrun"}, "docker", false},
		{"podman-only/podman", []string{"podman"}, "podman", true},
		{"podman-only/docker", []string{"podman"}, "docker", false},
		{"podman-only/kubernetes", []string{"podman"}, "kubernetes", false},
		{"empty/cloudrun", []string{}, "cloudrun", false},
		{"empty/kubernetes", []string{}, "kubernetes", false},
		{"empty/docker", []string{}, "docker", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var execs []string
			m := newNamedConduitTestManager(t, tc.runtimeName, true, &execs)
			if tc.configured != nil {
				m.SetConduitDeliverRuntimes(tc.configured)
			}
			d := &fakeDeliverer{answers: []fakeAnswer{answer(200, agentcontrol.OutcomeDelivered)}}
			m.SetConduitDeliverer(d)

			err := m.deliver(context.Background(), deliveryRequest{
				agentID:    "test-agent",
				message:    "hello",
				messageIDs: []string{"m-1"},
			})
			if err != nil {
				t.Fatalf("deliver: %v", err)
			}
			if tc.wantConduit {
				if d.calls() != 1 || len(execs) != 0 {
					t.Fatalf("want conduit delivery (1 call, 0 execs); got calls=%d execs=%v", d.calls(), execs)
				}
			} else {
				if d.calls() != 0 || !execDelivered(execs) {
					t.Fatalf("want exec delivery (0 calls, load-buffer exec); got calls=%d execs=%v", d.calls(), execs)
				}
			}
		})
	}
}

// TestConduitDelivery_DockerSessionNotUpFallsBackToExec verifies that a
// labelled Docker agent whose conduit session is not up (hub returns 503
// not_reached / no_session) retries and falls back to exec before paste.
func TestConduitDelivery_DockerSessionNotUpFallsBackToExec(t *testing.T) {
	var execs []string
	m := newNamedConduitTestManager(t, "docker", true, &execs)
	d := &fakeDeliverer{answers: []fakeAnswer{{
		status: http.StatusServiceUnavailable,
		resp: agentcontrol.DeliverResponse{
			Outcome: "not_reached",
			Reason:  agentcontrol.ReasonNoSession,
		},
	}}}
	m.SetConduitDeliverer(d)

	err := m.deliver(context.Background(), deliveryRequest{
		agentID:    "test-agent",
		message:    "hello docker",
		messageIDs: []string{"m-docker-1"},
	})
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if d.calls() != conduitNotReachedAttempts {
		t.Fatalf("conduit calls = %d, want %d retries before exec fallback", d.calls(), conduitNotReachedAttempts)
	}
	if !execDelivered(execs) {
		t.Fatalf("expected exec fallback (load-buffer), got execs=%v", execs)
	}
}

func TestClassifyConduitAnswer_UnconfirmedAndNotReady(t *testing.T) {
	t.Run("200 unconfirmed ends cleanly without failure report", func(t *testing.T) {
		outcome, err := classifyConduitAnswer(http.StatusOK, agentcontrol.DeliverResponse{
			Outcome:  agentcontrol.OutcomeUnconfirmed,
			Stage:    agentcontrol.StageConfirm,
			Attempts: 2,
		}, nil)
		if outcome != conduitDone || err != nil {
			t.Fatalf("got (%v, %v), want (conduitDone, nil)", outcome, err)
		}
	})

	t.Run("422 not_ready stops without retry or exec fallback", func(t *testing.T) {
		diag := &tmuxdeliver.ReadyDiag{
			Reason: tmuxdeliver.ReadyReasonPaneUnmatched,
			Detail: "prompt ⏎ ∅",
		}
		outcome, err := classifyConduitAnswer(http.StatusUnprocessableEntity, agentcontrol.DeliverResponse{
			Outcome:   agentcontrol.OutcomeNotReady,
			Stage:     agentcontrol.StageReady,
			ReadyDiag: diag,
		}, nil)
		if outcome != conduitDone || err == nil {
			t.Fatalf("got (%v, %v), want (conduitDone, error)", outcome, err)
		}
		if !errors.Is(err, ErrHarnessNotReady) || !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("err = %v, want wrapping ErrHarnessNotReady and ErrAwaitingSession", err)
		}
		var notReadyErr *HarnessNotReadyError
		if !errors.As(err, &notReadyErr) {
			t.Fatalf("err = %T (%v), want *HarnessNotReadyError via errors.As", err, err)
		}
		if notReadyErr.Diag == nil || notReadyErr.Diag.Reason != diag.Reason || notReadyErr.Diag.Detail != diag.Detail {
			t.Fatalf("ReadyDiag = %+v, want %+v", notReadyErr.Diag, diag)
		}
		if !strings.Contains(err.Error(), "harness pane did not become ready") {
			t.Fatalf("err = %q, want pane-readiness description", err.Error())
		}
		if strings.Contains(err.Error(), "conduit session not connected") {
			t.Fatalf("err = %q, must not claim conduit session not connected", err.Error())
		}
	})

	t.Run("503 no_session reports conduit session not connected", func(t *testing.T) {
		outcome, err := classifyConduitAnswer(http.StatusServiceUnavailable, agentcontrol.DeliverResponse{
			Outcome: "not_reached",
			Reason:  agentcontrol.ReasonNoSession,
		}, nil)
		if outcome != conduitNotReached || err == nil {
			t.Fatalf("got (%v, %v), want (conduitNotReached, error)", outcome, err)
		}
		if !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("err = %v, want wrapping ErrAwaitingSession", err)
		}
		if errors.Is(err, ErrHarnessNotReady) {
			t.Fatalf("err = %v, must not wrap ErrHarnessNotReady", err)
		}
		if !strings.Contains(err.Error(), "conduit session not connected") {
			t.Fatalf("err = %q, want conduit session not connected", err.Error())
		}
		if strings.Contains(err.Error(), "harness pane did not become ready") {
			t.Fatalf("err = %q, must not mention pane readiness", err.Error())
		}
	})

	t.Run("422 not_ready with held=true suppresses duplicate failure report", func(t *testing.T) {
		outcome, err := classifyConduitAnswer(http.StatusUnprocessableEntity, agentcontrol.DeliverResponse{
			Outcome: agentcontrol.OutcomeNotReady,
			Stage:   agentcontrol.StageReady,
			Held:    true,
		}, nil)
		if outcome != conduitDone || !errors.Is(err, errDeliveryHeldByHub) {
			t.Fatalf("got (%v, %v), want (conduitDone, errDeliveryHeldByHub)", outcome, err)
		}
	})

	t.Run("400 bad request distinguishes hub validation from agent refusal", func(t *testing.T) {
		outcome, err := classifyConduitAnswer(http.StatusBadRequest, agentcontrol.DeliverResponse{
			Outcome: agentcontrol.OutcomeInvalid,
			Reason:  agentcontrol.ReasonHubRejected,
			Field:   agentcontrol.FieldMessageIDs,
		}, nil)
		if outcome != conduitDone || err == nil {
			t.Fatalf("hub 400: got (%v, %v), want (conduitDone, error)", outcome, err)
		}
		if !strings.Contains(err.Error(), "delivery refused by the hub: invalid message_ids") {
			t.Fatalf("hub 400 err = %q, want hub refusal attribution", err.Error())
		}
		if strings.Contains(err.Error(), "refused by the agent") {
			t.Fatalf("hub 400 err = %q must not blame the agent", err.Error())
		}

		outcome, err = classifyConduitAnswer(http.StatusBadRequest, agentcontrol.DeliverResponse{
			Outcome: agentcontrol.OutcomeInvalid,
			Field:   agentcontrol.FieldMessageIDs,
		}, nil)
		if outcome != conduitDone || err == nil {
			t.Fatalf("agent 400: got (%v, %v), want (conduitDone, error)", outcome, err)
		}
		if !strings.Contains(err.Error(), "delivery refused by the agent: invalid message_ids") {
			t.Fatalf("agent 400 err = %q, want agent refusal attribution", err.Error())
		}
	})
}

func TestConduitDeliverRequest_DeduplicatesMessageIDs(t *testing.T) {
	req := conduitDeliverRequest("d-dedup-1", []string{"m-1", "m-2", "m-1", "m-3", "m-2"}, tmuxdeliver.Request{
		Op:         tmuxdeliver.OpPaste,
		Text:       "hello",
		SubmitKeys: []string{"Enter"},
	}, nil)
	want := []string{"m-1", "m-2", "m-3"}
	if len(req.MessageIDs) != len(want) {
		t.Fatalf("MessageIDs = %v, want %v", req.MessageIDs, want)
	}
	for i := range want {
		if req.MessageIDs[i] != want[i] {
			t.Fatalf("MessageIDs[%d] = %q, want %q (full: %v)", i, req.MessageIDs[i], want[i], req.MessageIDs)
		}
	}
	if err := req.ValidateFromBroker(); err != nil {
		t.Fatalf("ValidateFromBroker failed after dedup: %v", err)
	}
}
