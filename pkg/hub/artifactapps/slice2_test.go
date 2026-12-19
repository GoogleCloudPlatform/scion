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

package artifactapps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/router"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func seedClaimedAppRequest(t *testing.T, st artifacts.Store, now time.Time) (*artifacts.AppRequest, string) {
	t.Helper()
	artID, verID := seedAppArtifact(t, st, now)
	_ = admitTestReq(t, st, artID, verID, now)
	claimed, err := st.ClaimNextAppRequest(context.Background(), "agent-1", "run-1", "broker-1", 30*time.Second, now)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimNextAppRequest: (%v, %v)", claimed, err)
	}
	return claimed, artID
}

func TestHandleDeliverAppReference_LifecycleAndSecurity(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	st := openTestArtifactStore(t)

	claimed, artID := seedClaimedAppRequest(t, st, now)

	var controlCalls atomic.Int32
	var lastRPCPayload []byte
	featureOn := true
	conduitOn := true
	authBroker := "broker-1"
	agentRec := &store.Agent{
		ID:              "agent-1",
		ProjectID:       "proj-1",
		RuntimeBrokerID: "broker-1",
		RunID:           "run-1",
		Phase:           "running",
	}
	prepRes := store.PrepareAppDispatchResult{
		AgentID:         "agent-1",
		ProjectID:       "proj-1",
		RuntimeBrokerID: "broker-1",
		RunID:           "run-1",
		Running:         true,
		Ready:           true,
	}
	controlFn := func(_ context.Context, _ string, route string, payload []byte, _ time.Duration) (int, []byte, error) {
		controlCalls.Add(1)
		if route != agentcontrol.RouteDeliverAppReference {
			t.Errorf("route = %q, want %q", route, agentcontrol.RouteDeliverAppReference)
		}
		lastRPCPayload = append([]byte(nil), payload...)
		return http.StatusOK, []byte(`{"outcome":"accepted"}`), nil
	}

	makeDeps := func() CallbackDeps {
		return CallbackDeps{
			FeatureEnabled:        func() bool { return featureOn },
			ConduitEnabled:        func() bool { return conduitOn },
			AuthenticatedBrokerID: func(context.Context) string { return authBroker },
			ArtifactStore:         func() artifacts.Store { return st },
			GetAgent:              func(context.Context, string) (*store.Agent, error) { return agentRec, nil },
			PrepareAppDispatch:    func(context.Context, string, string) (store.PrepareAppDispatchResult, error) { return prepRes, nil },
			RevalidateViewer:      func(context.Context, string, string, artifacts.AppAuthoritySnapshot) (bool, error) { return true, nil },
			CallAgentControl:      controlFn,
			IsNotAdvertised:       func(err error) bool { return errors.Is(err, errTestNotAdvertised) },
			Now:                   func() time.Time { return now },
		}
	}

	validBody, _ := json.Marshal(agentcontrol.BrokerAppReferenceRequest{
		V:          1,
		ProjectID:  "proj-1",
		AgentID:    "agent-1",
		RunID:      "run-1",
		ArtifactID: artID,
		RequestID:  claimed.ID,
		DeliveryID: claimed.DeliveryID,
		LeaseID:    claimed.LeaseID,
		ExpiresAt:  *claimed.LeaseUntil,
	})

	call := func(brokerPath string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+brokerPath+"/agents/agent-1/deliver-app-reference", bytes.NewReader(body))
		w := httptest.NewRecorder()
		HandleDeliverAppReference(w, r, brokerPath, "agent-1", makeDeps())
		return w
	}

	// 1. Disabled gates -> 404.
	featureOn = false
	if w := call("broker-1", validBody); w.Code != http.StatusNotFound {
		t.Fatalf("feature off status = %d, want 404", w.Code)
	}
	featureOn = true
	conduitOn = false
	if w := call("broker-1", validBody); w.Code != http.StatusNotFound {
		t.Fatalf("conduit off status = %d, want 404", w.Code)
	}
	conduitOn = true

	// 2. Broker spoofing -> 403.
	authBroker = "broker-evil"
	if w := call("broker-1", validBody); w.Code != http.StatusForbidden {
		t.Fatalf("spoofed broker status = %d, want 403", w.Code)
	}
	authBroker = "broker-1"

	// 3. Active hold race -> 503 deferred without reserving relay.
	prepRes.Held = true
	if w := call("broker-1", validBody); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("held status = %d, want 503", w.Code)
	}
	prepRes.Held = false

	// 4. Unknown RPC (not advertised) -> 503 deferred (still reserves relay_lease_id once on attempt, so test before happy path with fresh claim? Actually let's test unknown RPC via separate claim below).
	// 5. Happy path: succeeds, strips lease_id & viewer_id from RPC, advances claimed -> sent.
	wOK := call("broker-1", validBody)
	if wOK.Code != http.StatusOK {
		t.Fatalf("happy path status = %d, body = %s, want 200", wOK.Code, wOK.Body.String())
	}
	if controlCalls.Load() != 1 {
		t.Fatalf("expected 1 agent control call, got %d", controlCalls.Load())
	}
	var rawRPC map[string]any
	if err := json.Unmarshal(lastRPCPayload, &rawRPC); err != nil {
		t.Fatalf("unmarshal RPC payload: %v", err)
	}
	for _, forbidden := range []string{"lease_id", "viewer_id", "project_id", "text", "message_ids"} {
		if _, exists := rawRPC[forbidden]; exists {
			t.Errorf("RPC payload must NOT contain %q: %s", forbidden, string(lastRPCPayload))
		}
	}
	gotReq, err := st.GetAppRequest(context.Background(), artID, claimed.ID)
	if err != nil || gotReq.State != artifacts.AppRequestStateSent {
		t.Fatalf("state after callback = (%v, %v), want sent", gotReq, err)
	}

	// 6. Repeated callback after already sent -> 200 accepted WITHOUT a second agent-control call.
	wRepeat := call("broker-1", validBody)
	if wRepeat.Code != http.StatusOK {
		t.Fatalf("repeat status = %d, want 200", wRepeat.Code)
	}
	if controlCalls.Load() != 1 {
		t.Fatalf("repeat after sent must NOT invoke agent control again, got %d calls", controlCalls.Load())
	}
}

var errTestNotAdvertised = errors.New("not advertised")

func TestHandleDeliverAppReference_DuplicateInFlightAndUnknownRPC(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	st := openTestArtifactStore(t)

	claimed, artID := seedClaimedAppRequest(t, st, now)
	validBody, _ := json.Marshal(agentcontrol.BrokerAppReferenceRequest{
		V:          1,
		ProjectID:  "proj-1",
		AgentID:    "agent-1",
		RunID:      "run-1",
		ArtifactID: artID,
		RequestID:  claimed.ID,
		DeliveryID: claimed.DeliveryID,
		LeaseID:    claimed.LeaseID,
		ExpiresAt:  *claimed.LeaseUntil,
	})

	var calls atomic.Int32
	deps := CallbackDeps{
		FeatureEnabled:        func() bool { return true },
		ConduitEnabled:        func() bool { return true },
		AuthenticatedBrokerID: func(context.Context) string { return "broker-1" },
		ArtifactStore:         func() artifacts.Store { return st },
		GetAgent: func(context.Context, string) (*store.Agent, error) {
			return &store.Agent{ID: "agent-1", ProjectID: "proj-1", RuntimeBrokerID: "broker-1", RunID: "run-1", Phase: "running"}, nil
		},
		PrepareAppDispatch: func(context.Context, string, string) (store.PrepareAppDispatchResult, error) {
			return store.PrepareAppDispatchResult{AgentID: "agent-1", ProjectID: "proj-1", RuntimeBrokerID: "broker-1", RunID: "run-1", Running: true, Ready: true}, nil
		},
		RevalidateViewer: func(context.Context, string, string, artifacts.AppAuthoritySnapshot) (bool, error) { return true, nil },
		CallAgentControl: func(context.Context, string, string, []byte, time.Duration) (int, []byte, error) {
			calls.Add(1)
			return 0, nil, errTestNotAdvertised
		},
		IsNotAdvertised: func(err error) bool { return errors.Is(err, errTestNotAdvertised) },
		Now:             func() time.Time { return now },
	}

	// First call: unknown RPC -> 503 deferred (relay_lease_id was reserved for this lease).
	r1 := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(validBody))
	w1 := httptest.NewRecorder()
	HandleDeliverAppReference(w1, r1, "broker-1", "agent-1", deps)
	if w1.Code != http.StatusServiceUnavailable {
		t.Fatalf("unknown RPC status = %d, want 503", w1.Code)
	}
	resp1, _ := agentcontrol.DecodeAppReferenceResponse(w1.Body.Bytes())
	if resp1.Outcome != agentcontrol.AppOutcomeDeferred {
		t.Fatalf("unknown RPC outcome = %q, want deferred", resp1.Outcome)
	}

	// Duplicate in-flight callback for the same lease -> 409 in_flight with NO second agent-control call!
	r2 := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(validBody))
	w2 := httptest.NewRecorder()
	HandleDeliverAppReference(w2, r2, "broker-1", "agent-1", deps)
	if w2.Code != http.StatusConflict {
		t.Fatalf("duplicate in-flight status = %d, want 409", w2.Code)
	}
	resp2, _ := agentcontrol.DecodeAppReferenceResponse(w2.Body.Bytes())
	if resp2.Outcome != agentcontrol.AppOutcomeInFlight {
		t.Fatalf("duplicate in-flight outcome = %q, want in_flight", resp2.Outcome)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 agent-control call total (no second call on in_flight), got %d", calls.Load())
	}

	// Also verify router.ErrNoSession maps to 503 deferred.
	st2 := openTestArtifactStore(t)
	claimed2, artID2 := seedClaimedAppRequest(t, st2, now)
	body2, _ := json.Marshal(agentcontrol.BrokerAppReferenceRequest{
		V: 1, ProjectID: "proj-1", AgentID: "agent-1", RunID: "run-1",
		ArtifactID: artID2, RequestID: claimed2.ID, DeliveryID: claimed2.DeliveryID, LeaseID: claimed2.LeaseID, ExpiresAt: *claimed2.LeaseUntil,
	})
	deps.ArtifactStore = func() artifacts.Store { return st2 }
	deps.CallAgentControl = func(context.Context, string, string, []byte, time.Duration) (int, []byte, error) {
		return 0, nil, router.ErrNoSession
	}
	w3 := httptest.NewRecorder()
	HandleDeliverAppReference(w3, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body2)), "broker-1", "agent-1", deps)
	if w3.Code != http.StatusServiceUnavailable {
		t.Fatalf("no session status = %d, want 503", w3.Code)
	}
}

func TestBrokerTransport_CapabilityNegotiationAndShellRefusal(t *testing.T) {
	ctx := context.Background()
	brokerCaps := &store.BrokerCapabilities{ArtifactAppReferenceV1: false}
	conduitOK := true
	isShell := false

	tr := NewBrokerTransport(BrokerTransportDeps{
		PrepareAppDispatch: func(context.Context, string, string) (store.PrepareAppDispatchResult, error) {
			return store.PrepareAppDispatchResult{
				AgentID: "agent-1", ProjectID: "proj-1", RuntimeBrokerID: "broker-1", RunID: "run-1", Running: true, Ready: true,
			}, nil
		},
		GetAgent: func(context.Context, string) (*store.Agent, error) {
			return &store.Agent{ID: "agent-1", ProjectID: "proj-1", RuntimeBrokerID: "broker-1", RunID: "run-1", Slug: "owner"}, nil
		},
		GetBroker: func(context.Context, string) (*store.RuntimeBroker, error) {
			return &store.RuntimeBroker{ID: "broker-1", Capabilities: brokerCaps}, nil
		},
		IsShellAgent:             func(*store.Agent) bool { return isShell },
		ConduitSessionCompatible: func(context.Context, *store.Agent) bool { return conduitOK },
	})

	// Missing artifact_app_reference_v1 capability -> Compatible: false.
	p, err := tr.ResolveTarget(ctx, "proj-1", "agent-1")
	if err != nil || p.Compatible {
		t.Fatalf("missing broker capability: got (%+v, %v), want Compatible=false", p, err)
	}

	// Capability present, Conduit RPC not advertised -> Compatible: false.
	brokerCaps.ArtifactAppReferenceV1 = true
	conduitOK = false
	p, err = tr.ResolveTarget(ctx, "proj-1", "agent-1")
	if err != nil || p.Compatible {
		t.Fatalf("missing conduit RPC: got (%+v, %v), want Compatible=false", p, err)
	}

	// Shell agent -> Compatible: false.
	conduitOK = true
	isShell = true
	p, err = tr.ResolveTarget(ctx, "proj-1", "agent-1")
	if err != nil || p.Compatible {
		t.Fatalf("shell agent: got (%+v, %v), want Compatible=false", p, err)
	}

	// Compatible running non-shell agent with broker capability & Conduit RPC -> Compatible: true.
	isShell = false
	p, err = tr.ResolveTarget(ctx, "proj-1", "agent-1")
	if err != nil || !p.Compatible || !p.Running || p.Held {
		t.Fatalf("compatible target: got (%+v, %v), want Compatible=true Running=true Held=false", p, err)
	}
}
