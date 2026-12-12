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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// --- Stream H: Agent phase pre-check tests ---

func TestHandleAgentMessage_SuspendedQueuesForResume(t *testing.T) {
	srv, s := testServer(t)
	_, agentID := setupMessageTestAgent(t, s, string(state.PhaseSuspended))

	body := map[string]interface{}{
		"structured_message": &messages.StructuredMessage{
			Sender: "user:test", Recipient: "agent:msg-agent",
			Msg: "hello", Type: messages.TypeInstruction,
		},
	}

	rec := doRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/agents/%s/message", agentID), body)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK (queued for resume), got %d: %s", rec.Code, rec.Body.String())
	}

	var resp MessageDeliveryResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if !resp.Held {
		t.Errorf("expected held=true for suspended agent, got false")
	}
	if resp.MessageID == "" {
		t.Fatalf("expected non-empty message_id")
	}
	stored, err := s.GetMessage(context.Background(), resp.MessageID)
	if err != nil {
		t.Fatalf("GetMessage failed: %v", err)
	}
	if stored.DispatchState != store.MessageDispatchAwaitingSession {
		t.Errorf("expected dispatch_state=%q, got %q", store.MessageDispatchAwaitingSession, stored.DispatchState)
	}
	if stored.HoldKind != store.MessageHoldKindSuspended {
		t.Errorf("expected hold_kind=%q, got %q", store.MessageHoldKindSuspended, stored.HoldKind)
	}
}

func TestHandleAgentMessage_StoppedReturns409(t *testing.T) {
	srv, s := testServer(t)

	ctx := context.Background()
	broker := &store.RuntimeBroker{
		ID: tid("msg-broker-stop"), Name: "b", Slug: "b",
		Endpoint: "http://localhost:9800", Status: store.BrokerStatusOnline,
	}
	_ = s.CreateRuntimeBroker(ctx, broker)
	project := &store.Project{
		ID: tid("msg-project-stop"), Slug: "msg-project-stop", Name: "msg-project-stop",
	}
	_ = s.CreateProject(ctx, project)
	agent := &store.Agent{
		ID: tid("msg-agent-stop"), Slug: "stopped-agent", Name: "stopped-agent",
		ProjectID: project.ID, Phase: string(state.PhaseStopped),
		RuntimeBrokerID: broker.ID,
	}
	_ = s.CreateAgent(ctx, agent)

	body := map[string]interface{}{
		"structured_message": &messages.StructuredMessage{
			Sender: "user:test", Recipient: "agent:stopped-agent",
			Msg: "hello", Type: messages.TypeInstruction,
		},
	}

	rec := doRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/agents/%s/message", agent.ID), body)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d: %s", rec.Code, rec.Body.String())
	}

	var errResp ErrorResponse
	_ = json.NewDecoder(rec.Body).Decode(&errResp)
	if errResp.Error.Code != ErrCodeAgentNotRunning {
		t.Errorf("expected error code %q, got %q", ErrCodeAgentNotRunning, errResp.Error.Code)
	}
	if want := `Agent "stopped-agent" is stopped. Use 'scion resume' to restart it with its previous state.`; errResp.Error.Message != want {
		t.Errorf("expected message %q, got %q", want, errResp.Error.Message)
	}
}

func TestHandleAgentMessage_ErrorReturns409(t *testing.T) {
	srv, s := testServer(t)

	ctx := context.Background()
	broker := &store.RuntimeBroker{
		ID: tid("msg-broker-err"), Name: "b", Slug: "b",
		Endpoint: "http://localhost:9800", Status: store.BrokerStatusOnline,
	}
	_ = s.CreateRuntimeBroker(ctx, broker)
	project := &store.Project{
		ID: tid("msg-project-err"), Slug: "msg-project-err", Name: "msg-project-err",
	}
	_ = s.CreateProject(ctx, project)
	agent := &store.Agent{
		ID: tid("msg-agent-err"), Slug: "error-agent", Name: "error-agent",
		ProjectID: project.ID, Phase: string(state.PhaseError),
		RuntimeBrokerID: broker.ID,
	}
	_ = s.CreateAgent(ctx, agent)

	body := map[string]interface{}{
		"structured_message": &messages.StructuredMessage{
			Sender: "user:test", Recipient: "agent:error-agent",
			Msg: "hello", Type: messages.TypeInstruction,
		},
	}

	rec := doRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/agents/%s/message", agent.ID), body)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d: %s", rec.Code, rec.Body.String())
	}

	var errResp ErrorResponse
	_ = json.NewDecoder(rec.Body).Decode(&errResp)
	if errResp.Error.Code != ErrCodeAgentNotRunning {
		t.Errorf("expected error code %q, got %q", ErrCodeAgentNotRunning, errResp.Error.Code)
	}
	if want := `Agent "error-agent" is in error state. Use 'scion resume --force' to best-effort resume its previous session, or 'scion start' for a fresh one.`; errResp.Error.Message != want {
		t.Errorf("expected message %q, got %q", want, errResp.Error.Message)
	}
}

func TestHandleAgentMessage_ProvisioningHolds(t *testing.T) {
	srv, s := testServer(t)

	ctx := context.Background()
	broker := &store.RuntimeBroker{
		ID: tid("msg-broker-prov"), Name: "b", Slug: "b",
		Endpoint: "http://localhost:9800", Status: store.BrokerStatusOnline,
	}
	_ = s.CreateRuntimeBroker(ctx, broker)
	project := &store.Project{
		ID: tid("msg-project-prov"), Slug: "msg-project-prov", Name: "msg-project-prov",
	}
	_ = s.CreateProject(ctx, project)
	agent := &store.Agent{
		ID: tid("msg-agent-prov"), Slug: "prov-agent", Name: "prov-agent",
		ProjectID: project.ID, Phase: string(state.PhaseProvisioning),
		RuntimeBrokerID: broker.ID,
	}
	_ = s.CreateAgent(ctx, agent)

	body := map[string]interface{}{
		"structured_message": &messages.StructuredMessage{
			Sender: "user:test", Recipient: "agent:prov-agent",
			Msg: "hello", Type: messages.TypeInstruction,
		},
	}

	rec := doRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/agents/%s/message", agent.ID), body)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp MessageDeliveryResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if !resp.Held {
		t.Errorf("expected Held=true for provisioning agent, got false")
	}
	if resp.AgentPhase != string(state.PhaseProvisioning) {
		t.Errorf("expected agent_phase %q, got %q", state.PhaseProvisioning, resp.AgentPhase)
	}
	stored, err := s.GetMessage(ctx, resp.MessageID)
	if err != nil {
		t.Fatalf("GetMessage(%q): %v", resp.MessageID, err)
	}
	if stored.DispatchState != store.MessageDispatchAwaitingSession {
		t.Errorf("expected dispatch_state %q, got %q", store.MessageDispatchAwaitingSession, stored.DispatchState)
	}
	if stored.HoldKind != store.MessageHoldKindReady {
		t.Errorf("expected hold_kind %q, got %q", store.MessageHoldKindReady, stored.HoldKind)
	}
}

func TestHandleAgentMessage_RunningReturns200(t *testing.T) {
	srv, s := testServer(t)
	_, agentID := setupMessageTestAgent(t, s, string(state.PhaseRunning))

	// Set up a mock dispatcher for the running case
	srv.SetDispatcher(&brokerMockDispatcher{})

	body := map[string]interface{}{
		"structured_message": &messages.StructuredMessage{
			Sender: "user:test", Recipient: "agent:msg-agent",
			Msg: "hello", Type: messages.TypeInstruction,
		},
	}

	rec := doRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/agents/%s/message", agentID), body)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp MessageDeliveryResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.Status != "delivered" {
		t.Errorf("expected status %q, got %q", "delivered", resp.Status)
	}
	if resp.Agent != "msg-agent" {
		t.Errorf("expected agent %q, got %q", "msg-agent", resp.Agent)
	}
	if resp.AgentPhase != string(state.PhaseRunning) {
		t.Errorf("expected agent_phase %q, got %q", string(state.PhaseRunning), resp.AgentPhase)
	}
	if resp.MessageID == "" {
		t.Error("expected non-empty message_id")
	}
}

// --- Stream G: Broadcast partial-failure tests ---

// --- Stream D: Synchronous broker retry tests ---

func TestHandleAgentMessage_BrokerError502(t *testing.T) {
	srv, s := testServer(t)
	_, agentID := setupMessageTestAgent(t, s, string(state.PhaseRunning))

	srv.SetDispatcher(&errorDispatcher{err: errors.New("connection refused")})

	body := map[string]interface{}{
		"structured_message": &messages.StructuredMessage{
			Sender: "user:test", Recipient: "agent:msg-agent",
			Msg: "hello", Type: messages.TypeInstruction,
		},
	}

	rec := doRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/agents/%s/message", agentID), body)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway, got %d: %s", rec.Code, rec.Body.String())
	}

	var errResp ErrorResponse
	_ = json.NewDecoder(rec.Body).Decode(&errResp)
	if errResp.Error.Code != ErrCodeRuntimeError {
		t.Errorf("expected error code %q, got %q", ErrCodeRuntimeError, errResp.Error.Code)
	}
}

func TestHandleAgentMessage_BrokerTimeout504(t *testing.T) {
	srv, s := testServer(t)
	_, agentID := setupMessageTestAgent(t, s, string(state.PhaseRunning))

	// Always returns ErrMessageDeferred — the 30s retry deadline will be exceeded.
	// We override the retry timeout via a very short request context.
	srv.SetDispatcher(&errorDispatcher{deferCount: 10000})

	body := map[string]interface{}{
		"structured_message": &messages.StructuredMessage{
			Sender: "user:test", Recipient: "agent:msg-agent",
			Msg: "hello", Type: messages.TypeInstruction,
		},
	}

	rec := doRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/agents/%s/message", agentID), body)

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected 504 Gateway Timeout, got %d: %s", rec.Code, rec.Body.String())
	}

	var errResp ErrorResponse
	_ = json.NewDecoder(rec.Body).Decode(&errResp)
	if errResp.Error.Code != ErrCodeBrokerTimeout {
		t.Errorf("expected error code %q, got %q", ErrCodeBrokerTimeout, errResp.Error.Code)
	}
}

func TestHandleAgentMessage_NoPendingRows(t *testing.T) {
	srv, s := testServer(t)
	_, agentID := setupMessageTestAgent(t, s, string(state.PhaseRunning))

	srv.SetDispatcher(&brokerMockDispatcher{})

	body := map[string]interface{}{
		"structured_message": &messages.StructuredMessage{
			Sender: "user:test", Recipient: "agent:msg-agent",
			Msg: "hello no pending", Type: messages.TypeInstruction,
		},
	}

	rec := doRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/agents/%s/message", agentID), body)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp MessageDeliveryResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp.MessageID == "" {
		t.Fatal("expected non-empty message_id")
	}

	// Verify no pending messages exist — all new rows should be "dispatched"
	count, err := s.CountStuckPendingMessages(context.Background(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("failed to count pending messages: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 pending messages, got %d", count)
	}
}

func TestHandleAgentMessage_DispatchStateFailed(t *testing.T) {
	srv, s := testServer(t)
	_, agentID := setupMessageTestAgent(t, s, string(state.PhaseRunning))

	srv.SetDispatcher(&errorDispatcher{err: errors.New("broker crashed")})

	body := map[string]interface{}{
		"structured_message": &messages.StructuredMessage{
			Sender: "user:test", Recipient: "agent:msg-agent",
			Msg: "should fail", Type: messages.TypeInstruction,
		},
	}

	rec := doRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/agents/%s/message", agentID), body)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway, got %d: %s", rec.Code, rec.Body.String())
	}

	// List messages and verify the persisted message has dispatch_state=failed
	msgs, err := s.ListMessages(context.Background(), store.MessageFilter{
		AgentID: agentID,
	}, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatalf("failed to list messages: %v", err)
	}
	if len(msgs.Items) == 0 {
		t.Fatal("expected at least one persisted message")
	}
	found := false
	for _, m := range msgs.Items {
		if m.Msg == "should fail" {
			found = true
			if m.DispatchState != store.MessageDispatchFailed {
				t.Errorf("expected dispatch_state %q, got %q", store.MessageDispatchFailed, m.DispatchState)
			}
		}
	}
	if !found {
		t.Error("expected to find the 'should fail' message in store")
	}
}
