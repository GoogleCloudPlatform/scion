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

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

// bufferingFailManager routes non-interrupt messages through a real
// MessageBuffer whose delivery always fails, reproducing the #1820 case of
// a container that is gone by the time the debounce timer fires.
type bufferingFailManager struct {
	*mockManager
	buf *agent.MessageBuffer
}

func (m *bufferingFailManager) Message(ctx context.Context, agentID, projectID string, message string, interrupt bool) error {
	m.buf.SendWithFailureHandler(agentID, projectID, message, agent.DeliveryFailureHandlerFromContext(ctx))
	return nil
}

// stubBrokerHubClient stubs hubclient.Client, exposing only RuntimeBrokers().
type stubBrokerHubClient struct {
	hubclient.Client
	brokers *mockRuntimeBrokerService
}

func (c *stubBrokerHubClient) RuntimeBrokers() hubclient.RuntimeBrokerService { return c.brokers }

func (m *mockRuntimeBrokerService) getMessageFailureReports() []*hubclient.MessageFailuresReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*hubclient.MessageFailuresReport{}, m.messageFailureReports...)
}

func setupFailingBufferServer(t *testing.T) (*Server, *mockRuntimeBrokerService, *mockRuntimeBrokerService) {
	t.Helper()
	srv := newTestServer(t)
	base := srv.manager.(*mockManager)
	fm := &bufferingFailManager{
		mockManager: base,
		buf: agent.NewMessageBuffer(20*time.Millisecond, func(agentID, projectID, message string, interrupt bool) error {
			return errors.New("agent '" + agentID + "' not found or not running")
		}),
	}
	t.Cleanup(fm.buf.Close)
	srv.manager = fm

	hubA := &mockRuntimeBrokerService{}
	hubB := &mockRuntimeBrokerService{}
	srv.hubMu.Lock()
	srv.hubConnections["hub-a"] = &HubConnection{Name: "hub-a", BrokerID: "broker-on-a", HubClient: &stubBrokerHubClient{brokers: hubA}}
	srv.hubConnections["hub-b"] = &HubConnection{Name: "hub-b", BrokerID: "broker-on-b", HubClient: &stubBrokerHubClient{brokers: hubB}}
	srv.hubMu.Unlock()
	return srv, hubA, hubB
}

func postBrokerMessage(t *testing.T, srv *Server, connHeader string, req MessageRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/message", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if connHeader != "" {
		r.Header.Set("X-Scion-Hub-Connection", connHeader)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	return w
}

func waitForReports(t *testing.T, svc *mockRuntimeBrokerService, n int) []*hubclient.MessageFailuresReport {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if r := svc.getMessageFailureReports(); len(r) >= n {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d message failure report(s)", n)
	return nil
}

// TestSendMessage_BufferedFlushFailureReportedToHub asserts that a message
// the broker accepted with 200 and then failed to deliver from its buffer is
// reported back to the originating hub with the hub's message ID (#1820).
func TestSendMessage_BufferedFlushFailureReportedToHub(t *testing.T) {
	srv, hubA, hubB := setupFailingBufferServer(t)

	w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "hello", MessageID: "msg-1", ProjectID: "proj-1"})
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 (buffered accept), got %d: %s", w.Code, w.Body.String())
	}

	reports := waitForReports(t, hubA, 1)
	if len(reports[0].Failures) != 1 {
		t.Fatalf("expected 1 failure in report, got %d", len(reports[0].Failures))
	}
	f := reports[0].Failures[0]
	if f.MessageID != "msg-1" || f.AgentID != "test-agent-1" || f.ProjectID != "proj-1" {
		t.Errorf("unexpected failure payload: %+v", f)
	}
	if f.Reason == "" {
		t.Error("failure reason must be populated")
	}

	// Only the originating hub connection is told.
	time.Sleep(50 * time.Millisecond)
	if got := len(hubB.getMessageFailureReports()); got != 0 {
		t.Errorf("non-originating hub received %d reports, want 0", got)
	}
}

// TestSendMessage_BufferedFlushFailure_CoalescedMessagesAllReported checks
// that every message coalesced into a failed flush is reported, and that
// without a connection header every hub connection is told.
func TestSendMessage_BufferedFlushFailure_CoalescedMessagesAllReported(t *testing.T) {
	srv, hubA, hubB := setupFailingBufferServer(t)

	for _, id := range []string{"m-1", "m-2"} {
		if w := postBrokerMessage(t, srv, "", MessageRequest{Message: "x", MessageID: id}); w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
	}

	for _, svc := range []*mockRuntimeBrokerService{hubA, hubB} {
		reports := waitForReports(t, svc, 2)
		got := map[string]bool{}
		for _, r := range reports {
			for _, f := range r.Failures {
				got[f.MessageID] = true
			}
		}
		if !got["m-1"] || !got["m-2"] {
			t.Errorf("expected both coalesced messages reported, got %v", got)
		}
	}
}

// TestSendMessage_NoMessageIDNoReport keeps legacy callers (and the human
// send path, which does not attach a message ID) unchanged.
func TestSendMessage_NoMessageIDNoReport(t *testing.T) {
	srv, hubA, hubB := setupFailingBufferServer(t)

	if w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "x"}); w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	time.Sleep(150 * time.Millisecond)
	if n := len(hubA.getMessageFailureReports()) + len(hubB.getMessageFailureReports()); n != 0 {
		t.Errorf("expected no reports without a message ID, got %d", n)
	}
}

type customErrManager struct {
	*mockManager
	buf *agent.MessageBuffer
	err error
}

func (m *customErrManager) Message(ctx context.Context, agentID, projectID string, message string, interrupt bool) error {
	if interrupt {
		return m.err
	}
	m.buf.SendWithFailureHandler(agentID, projectID, message, agent.DeliveryFailureHandlerFromContext(ctx))
	return nil
}

// TestSendMessage_AwaitingSessionCodeReported verifies that buffered and
// synchronous interrupt deliveries failing with agent.ErrAwaitingSession set
// Code=awaiting_session on the hub failure report, while ordinary errors leave
// Code empty (ptone/scion#7881).
func TestSendMessage_AwaitingSessionCodeReported(t *testing.T) {
	t.Run("buffered_awaiting_session_sets_code", func(t *testing.T) {
		srv := newTestServer(t)
		base := srv.manager.(*mockManager)
		wrapped := errors.Join(errors.New("conduit failed"), agent.ErrAwaitingSession)
		cm := &customErrManager{
			mockManager: base,
			buf: agent.NewMessageBuffer(10*time.Millisecond, func(string, string, string, bool) error {
				return wrapped
			}),
			err: wrapped,
		}
		t.Cleanup(cm.buf.Close)
		srv.manager = cm
		hubA := &mockRuntimeBrokerService{}
		srv.hubMu.Lock()
		srv.hubConnections["hub-a"] = &HubConnection{Name: "hub-a", BrokerID: "broker-on-a", HubClient: &stubBrokerHubClient{brokers: hubA}}
		srv.hubMu.Unlock()

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "hello", MessageID: "msg-await-1", ProjectID: "proj-1"})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
		reports := waitForReports(t, hubA, 1)
		f := reports[0].Failures[0]
		if f.Code != hubclient.MessageFailureCodeAwaitingSession {
			t.Fatalf("Code = %q, want %q", f.Code, hubclient.MessageFailureCodeAwaitingSession)
		}
	})

	t.Run("buffered_ordinary_error_omits_code", func(t *testing.T) {
		srv, hubA, _ := setupFailingBufferServer(t)
		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "hello", MessageID: "msg-ord-1", ProjectID: "proj-1"})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
		reports := waitForReports(t, hubA, 1)
		if reports[0].Failures[0].Code != "" {
			t.Fatalf("Code = %q, want empty", reports[0].Failures[0].Code)
		}
	})

	t.Run("interrupt_awaiting_session_reports_sync_and_answers_200_only_when_held", func(t *testing.T) {
		srv := newTestServer(t)
		base := srv.manager.(*mockManager)
		wrapped := errors.Join(errors.New("conduit failed"), agent.ErrAwaitingSession)
		cm := &customErrManager{
			mockManager: base,
			err:         wrapped,
		}
		srv.manager = cm
		hubA := &mockRuntimeBrokerService{
			messageFailureResp: &hubclient.MessageFailuresResponse{Held: 1},
		}
		srv.hubMu.Lock()
		srv.hubConnections["hub-a"] = &HubConnection{Name: "hub-a", BrokerID: "broker-on-a", HubClient: &stubBrokerHubClient{brokers: hubA}}
		srv.hubMu.Unlock()

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{
			Message:   "urgent-hello",
			MessageID: "msg-int-1",
			ProjectID: "proj-1",
			Interrupt: true,
		})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 when interrupt awaiting_session held by hub, got %d: %s", w.Code, w.Body.String())
		}
		reports := hubA.getMessageFailureReports()
		if len(reports) != 1 || len(reports[0].Failures) != 1 {
			t.Fatalf("expected 1 synchronous failure report, got %+v", reports)
		}
		f := reports[0].Failures[0]
		if f.MessageID != "msg-int-1" || f.Code != hubclient.MessageFailureCodeAwaitingSession {
			t.Fatalf("unexpected failure report: %+v", f)
		}

		// OPT-2: when the hub accepts the report with HTTP 200 but Held == 0
		// (e.g. Ignored: 1 or Marked: 1 because experiment is off / cap reached),
		// the broker must return the runtime delivery error instead of 200.
		for _, tc := range []struct {
			name string
			resp hubclient.MessageFailuresResponse
		}{
			{name: "ignored", resp: hubclient.MessageFailuresResponse{Ignored: 1}},
			{name: "marked_failed", resp: hubclient.MessageFailuresResponse{Marked: 1}},
			{name: "empty_legacy", resp: hubclient.MessageFailuresResponse{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				hubA.mu.Lock()
				respCopy := tc.resp
				hubA.messageFailureResp = &respCopy
				hubA.mu.Unlock()

				wNotHeld := postBrokerMessage(t, srv, "hub-a", MessageRequest{
					Message:   "urgent-not-held",
					MessageID: "msg-int-" + tc.name,
					ProjectID: "proj-1",
					Interrupt: true,
				})
				if wNotHeld.Code == http.StatusOK {
					t.Fatalf("expected non-200 when hub report returned %+v, got 200", tc.resp)
				}
			})
		}
	})
}

type bufferingSuccessManager struct {
	*mockManager
	buf *agent.MessageBuffer
}

func (m *bufferingSuccessManager) Message(ctx context.Context, agentID, projectID string, message string, interrupt bool) error {
	if interrupt {
		if fn := agent.DeliverySuccessHandlerFromContext(ctx); fn != nil {
			fn()
		}
		return nil
	}
	m.buf.SendWithOutcomeHandlers(agentID, projectID, message,
		agent.DeliveryFailureHandlerFromContext(ctx),
		agent.DeliverySuccessHandlerFromContext(ctx),
	)
	return nil
}

// TestSendMessage_DeliveryConfirmationReportedToHub verifies ptone/scion#9015:
// buffered and interrupt exec deliveries post additive Deliveries reports to
// the originating hub, failures never report Deliveries, and older hubs that
// ignore the additive field answer 200 cleanly.
func TestSendMessage_DeliveryConfirmationReportedToHub(t *testing.T) {
	t.Run("buffered_exec_success_reports_delivery_to_originating_hub", func(t *testing.T) {
		srv := newTestServer(t)
		base := srv.manager.(*mockManager)
		sm := &bufferingSuccessManager{
			mockManager: base,
			buf: agent.NewMessageBuffer(20*time.Millisecond, func(agentID, projectID, message string, interrupt bool) error {
				return nil
			}),
		}
		t.Cleanup(sm.buf.Close)
		srv.manager = sm

		hubA := &mockRuntimeBrokerService{}
		hubB := &mockRuntimeBrokerService{}
		srv.hubMu.Lock()
		srv.hubConnections["hub-a"] = &HubConnection{Name: "hub-a", BrokerID: "broker-on-a", HubClient: &stubBrokerHubClient{brokers: hubA}}
		srv.hubConnections["hub-b"] = &HubConnection{Name: "hub-b", BrokerID: "broker-on-b", HubClient: &stubBrokerHubClient{brokers: hubB}}
		srv.hubMu.Unlock()

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "hello", MessageID: "msg-deliv-1", ProjectID: "proj-1"})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}

		reports := waitForReports(t, hubA, 1)
		if len(reports[0].Failures) != 0 {
			t.Fatalf("expected 0 failures, got %+v", reports[0].Failures)
		}
		if len(reports[0].Deliveries) != 1 {
			t.Fatalf("expected 1 delivery, got %+v", reports[0].Deliveries)
		}
		d := reports[0].Deliveries[0]
		if d.MessageID != "msg-deliv-1" || d.AgentID != "test-agent-1" || d.ProjectID != "proj-1" {
			t.Fatalf("unexpected delivery payload: %+v", d)
		}
		time.Sleep(50 * time.Millisecond)
		if got := len(hubB.getMessageFailureReports()); got != 0 {
			t.Fatalf("non-originating hub received %d reports, want 0", got)
		}
	})

	t.Run("interrupt_exec_success_reports_delivery", func(t *testing.T) {
		srv := newTestServer(t)
		base := srv.manager.(*mockManager)
		sm := &bufferingSuccessManager{mockManager: base}
		srv.manager = sm

		hubA := &mockRuntimeBrokerService{}
		srv.hubMu.Lock()
		srv.hubConnections["hub-a"] = &HubConnection{Name: "hub-a", BrokerID: "broker-on-a", HubClient: &stubBrokerHubClient{brokers: hubA}}
		srv.hubMu.Unlock()

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{
			Message:   "urgent",
			MessageID: "msg-int-deliv-1",
			ProjectID: "proj-1",
			Interrupt: true,
		})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
		reports := waitForReports(t, hubA, 1)
		if len(reports[0].Deliveries) != 1 || reports[0].Deliveries[0].MessageID != "msg-int-deliv-1" {
			t.Fatalf("unexpected interrupt delivery report: %+v", reports[0])
		}
	})

	t.Run("new_broker_to_old_hub_ignores_deliveries_field_cleanly", func(t *testing.T) {
		var received map[string]any
		oldHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/runtime-brokers/broker-old/message-failures" {
				http.NotFound(w, r)
				return
			}
			// Simulate an old hub that only decodes Failures and ignores unknown fields.
			var raw map[string]any
			if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			received = raw
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"marked":0,"ignored":0}`))
		}))
		defer oldHub.Close()

		hc, err := hubclient.New(oldHub.URL)
		if err != nil {
			t.Fatalf("hubclient.New: %v", err)
		}
		srv := newTestServer(t)
		srv.hubMu.Lock()
		srv.hubConnections["old-hub"] = &HubConnection{Name: "old-hub", BrokerID: "broker-old", HubClient: hc}
		srv.hubMu.Unlock()

		srv.reportMessageDelivery("old-hub", hubclient.MessageDelivery{
			MessageID: "msg-compat-1",
			AgentID:   "agent-1",
			ProjectID: "proj-1",
		})
		if received == nil {
			t.Fatal("expected old hub to receive report")
		}
		if _, ok := received["deliveries"]; !ok {
			t.Fatalf("expected additive deliveries key in JSON body, got %v", received)
		}
	})
}

type outcomeEmittingManager struct {
	*mockManager
	emit func(ctx context.Context, interrupt bool) error
}

func (m *outcomeEmittingManager) Message(ctx context.Context, _, _, _ string, interrupt bool) error {
	return m.emit(ctx, interrupt)
}

func TestSendMessage_VerifiedOutcomeWiring(t *testing.T) {
	newBrokerWithHub := func(t *testing.T, emit func(ctx context.Context, interrupt bool) error) (*Server, *mockRuntimeBrokerService) {
		t.Helper()
		srv := newTestServer(t)
		base := srv.manager.(*mockManager)
		srv.manager = &outcomeEmittingManager{mockManager: base, emit: emit}
		hubA := &mockRuntimeBrokerService{}
		srv.hubMu.Lock()
		srv.hubConnections["hub-a"] = &HubConnection{Name: "hub-a", BrokerID: "broker-on-a", HubClient: &stubBrokerHubClient{brokers: hubA}}
		srv.hubMu.Unlock()
		return srv, hubA
	}

	t.Run("delivered_outcome_maps_fields_and_dedupes_with_onSuccess", func(t *testing.T) {
		srv, hubA := newBrokerWithHub(t, func(ctx context.Context, _ bool) error {
			if fn := agent.DeliveryOutcomeHandlerFromContext(ctx); fn != nil {
				fn(tmuxdeliver.Result{
					V:        1,
					Outcome:  tmuxdeliver.OutcomeDelivered,
					Stage:    tmuxdeliver.StageConfirm,
					Verified: true,
					Verify:   "hook:prompt-submit",
					Attempts: 1,
				})
			}
			// Simulate AgentManager invoking both onOutcome and onSuccess; CAS must prevent double-reporting.
			if fn := agent.DeliverySuccessHandlerFromContext(ctx); fn != nil {
				fn()
			}
			return nil
		})

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "hello", MessageID: "msg-ver-1", ProjectID: "proj-1"})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
		reports := waitForReports(t, hubA, 1)
		time.Sleep(50 * time.Millisecond)
		if got := len(hubA.getMessageFailureReports()); got != 1 {
			t.Fatalf("expected exactly 1 report (no double-report), got %d", got)
		}
		if len(reports[0].Deliveries) != 1 {
			t.Fatalf("expected 1 delivery, got %+v", reports[0].Deliveries)
		}
		d := reports[0].Deliveries[0]
		if d.MessageID != "msg-ver-1" || d.Outcome != "delivered" || d.Stage != "confirm" ||
			d.Verified == nil || !*d.Verified || d.Verify != "hook:prompt-submit" || d.Attempts != 1 {
			t.Fatalf("unexpected delivery mapping: %+v", d)
		}
	})

	t.Run("unconfirmed_outcome_maps_to_delivery_report", func(t *testing.T) {
		srv, hubA := newBrokerWithHub(t, func(ctx context.Context, _ bool) error {
			if fn := agent.DeliveryOutcomeHandlerFromContext(ctx); fn != nil {
				fn(tmuxdeliver.Result{
					V:        1,
					Outcome:  tmuxdeliver.OutcomeUnconfirmed,
					Stage:    tmuxdeliver.StageConfirm,
					Verified: false,
					Attempts: 2,
				})
			}
			return nil
		})

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "hello", MessageID: "msg-unconf-1", ProjectID: "proj-1"})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
		reports := waitForReports(t, hubA, 1)
		d := reports[0].Deliveries[0]
		if d.Outcome != "unconfirmed" || d.Stage != "confirm" || d.Verified == nil || *d.Verified || d.Attempts != 2 {
			t.Fatalf("unexpected unconfirmed mapping: %+v", d)
		}
	})

	t.Run("buffered_not_ready_reports_exact_not_ready_reason_and_awaiting_session", func(t *testing.T) {
		srv, hubA := newBrokerWithHub(t, func(ctx context.Context, _ bool) error {
			if fn := agent.DeliveryFailureHandlerFromContext(ctx); fn != nil {
				fn(errors.Join(agent.ErrHarnessNotReady, agent.ErrAwaitingSession))
			}
			return nil
		})

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "hello", MessageID: "msg-nr-buf", ProjectID: "proj-1"})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
		reports := waitForReports(t, hubA, 1)
		if len(reports[0].Failures) != 1 {
			t.Fatalf("expected 1 failure, got %+v", reports[0].Failures)
		}
		f := reports[0].Failures[0]
		if f.Code != hubclient.MessageFailureCodeAwaitingSession || f.Reason != "not_ready" {
			t.Fatalf("got Code=%q Reason=%q, want awaiting_session / not_ready", f.Code, f.Reason)
		}
	})

	t.Run("interrupt_not_ready_reports_exact_not_ready_reason_sync", func(t *testing.T) {
		srv, hubA := newBrokerWithHub(t, func(ctx context.Context, _ bool) error {
			return errors.Join(agent.ErrHarnessNotReady, agent.ErrAwaitingSession)
		})
		hubA.messageFailureResp = &hubclient.MessageFailuresResponse{Held: 1}

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "urgent", MessageID: "msg-nr-int", ProjectID: "proj-1", Interrupt: true})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 when hub holds interrupt, got %d: %s", w.Code, w.Body.String())
		}
		reports := hubA.getMessageFailureReports()
		if len(reports) != 1 || len(reports[0].Failures) != 1 {
			t.Fatalf("expected 1 failure report, got %+v", reports)
		}
		f := reports[0].Failures[0]
		if f.Code != hubclient.MessageFailureCodeAwaitingSession || f.Reason != "not_ready" {
			t.Fatalf("got Code=%q Reason=%q, want awaiting_session / not_ready", f.Code, f.Reason)
		}
	})

	t.Run("buffered_not_ready_propagates_ready_diag", func(t *testing.T) {
		wantDiag := &tmuxdeliver.ReadyDiag{
			Reason: tmuxdeliver.ReadyReasonPaneUnmatched,
			Detail: "line1 ⏎ ∅",
		}
		srv, hubA := newBrokerWithHub(t, func(ctx context.Context, _ bool) error {
			if fn := agent.DeliveryFailureHandlerFromContext(ctx); fn != nil {
				fn(&agent.HarnessNotReadyError{Diag: wantDiag})
			}
			return nil
		})

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "hello", MessageID: "msg-nr-diag-buf", ProjectID: "proj-1"})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
		reports := waitForReports(t, hubA, 1)
		if len(reports[0].Failures) != 1 {
			t.Fatalf("expected 1 failure, got %+v", reports[0].Failures)
		}
		f := reports[0].Failures[0]
		if f.Code != hubclient.MessageFailureCodeAwaitingSession || f.Reason != "not_ready" {
			t.Fatalf("got Code=%q Reason=%q, want awaiting_session / not_ready", f.Code, f.Reason)
		}
		if f.ReadyDiag == nil || f.ReadyDiag.Reason != wantDiag.Reason || f.ReadyDiag.Detail != wantDiag.Detail {
			t.Fatalf("got ReadyDiag=%+v, want %+v", f.ReadyDiag, wantDiag)
		}
	})

	t.Run("interrupt_not_ready_propagates_ready_diag_sync", func(t *testing.T) {
		wantDiag := &tmuxdeliver.ReadyDiag{
			Reason: tmuxdeliver.ReadyReasonSettling,
		}
		srv, hubA := newBrokerWithHub(t, func(ctx context.Context, _ bool) error {
			return &agent.HarnessNotReadyError{Diag: wantDiag}
		})
		hubA.messageFailureResp = &hubclient.MessageFailuresResponse{Held: 1}

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "urgent", MessageID: "msg-nr-diag-int", ProjectID: "proj-1", Interrupt: true})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 when hub holds interrupt, got %d: %s", w.Code, w.Body.String())
		}
		reports := hubA.getMessageFailureReports()
		if len(reports) != 1 || len(reports[0].Failures) != 1 {
			t.Fatalf("expected 1 failure report, got %+v", reports)
		}
		f := reports[0].Failures[0]
		if f.Code != hubclient.MessageFailureCodeAwaitingSession || f.Reason != "not_ready" {
			t.Fatalf("got Code=%q Reason=%q, want awaiting_session / not_ready", f.Code, f.Reason)
		}
		if f.ReadyDiag == nil || f.ReadyDiag.Reason != wantDiag.Reason {
			t.Fatalf("got ReadyDiag=%+v, want %+v", f.ReadyDiag, wantDiag)
		}
	})

	t.Run("buffered_container_not_running_reports_awaiting_session_and_reason", func(t *testing.T) {
		srv, hubA := newBrokerWithHub(t, func(ctx context.Context, _ bool) error {
			if fn := agent.DeliveryFailureHandlerFromContext(ctx); fn != nil {
				fn(errors.Join(agent.ErrContainerNotRunning, agent.ErrHarnessNotReady, agent.ErrAwaitingSession))
			}
			return nil
		})

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "hello", MessageID: "msg-cnr-buf", ProjectID: "proj-1"})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
		reports := waitForReports(t, hubA, 1)
		if len(reports[0].Failures) != 1 {
			t.Fatalf("expected 1 failure, got %+v", reports[0].Failures)
		}
		f := reports[0].Failures[0]
		if f.Code != hubclient.MessageFailureCodeAwaitingSession || f.Reason != "container_not_running" {
			t.Fatalf("got Code=%q Reason=%q, want awaiting_session / container_not_running", f.Code, f.Reason)
		}
	})

	t.Run("buffered_post_paste_partial_does_not_report_container_not_running", func(t *testing.T) {
		srv, hubA := newBrokerWithHub(t, func(ctx context.Context, _ bool) error {
			if fn := agent.DeliveryFailureHandlerFromContext(ctx); fn != nil {
				fn(&agent.PartialDeliveryError{Err: errors.New("container ctr-1 is not running")})
			}
			return nil
		})

		w := postBrokerMessage(t, srv, "hub-a", MessageRequest{Message: "hello", MessageID: "msg-partial-buf", ProjectID: "proj-1"})
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
		reports := waitForReports(t, hubA, 1)
		if len(reports[0].Failures) != 1 {
			t.Fatalf("expected 1 failure, got %+v", reports[0].Failures)
		}
		f := reports[0].Failures[0]
		if f.Code != "" {
			t.Fatalf("post-paste PartialDeliveryError must not set Code, got %q (reason %q)", f.Code, f.Reason)
		}
	})
}
