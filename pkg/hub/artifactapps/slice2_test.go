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

func TestBrokerTransport_AutoWakingDefersWithoutPermanentFailure(t *testing.T) {
	ctx := context.Background()
	autoWaking := true
	tr := NewBrokerTransport(BrokerTransportDeps{
		PrepareAppDispatch: func(context.Context, string, string) (store.PrepareAppDispatchResult, error) {
			return store.PrepareAppDispatchResult{
				AgentID:    "agent-1",
				ProjectID:  "proj-1",
				Running:    false,
				Ready:      false,
				HoldReason: "not_running",
			}, nil
		},
		GetAgent: func(context.Context, string) (*store.Agent, error) {
			return &store.Agent{ID: "agent-1", ProjectID: "proj-1", Phase: "suspended"}, nil
		},
		GetBroker: func(context.Context, string) (*store.RuntimeBroker, error) {
			return &store.RuntimeBroker{ID: "broker-1", Capabilities: &store.BrokerCapabilities{ArtifactAppReferenceV1: true}}, nil
		},
		IsAutoWaking: func(context.Context, string) bool { return autoWaking },
	})

	// While a background auto-wake is in flight, ResolveTarget reports
	// Running=true, Held=true so the dispatcher defers without charging an
	// attempt or failing with agent_unavailable.
	p, err := tr.ResolveTarget(ctx, "proj-1", "agent-1")
	if err != nil {
		t.Fatalf("ResolveTarget error: %v", err)
	}
	if !p.Running || !p.Held {
		t.Fatalf("while auto-waking: got Running=%v Held=%v, want Running=true Held=true", p.Running, p.Held)
	}

	outcome, err := tr.DispatchReference(ctx, AppReferenceDelivery{
		V: 1, ProjectID: "proj-1", AgentID: "agent-1", RunID: "run-1",
		ArtifactID: "art-1", RequestID: "req-1", DeliveryID: "del-1", LeaseID: "lease-1",
		ExpiresAt: time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("DispatchReference error: %v", err)
	}
	if outcome.Kind != DeliveryDeferred {
		t.Fatalf("while auto-waking: DispatchReference outcome = %q, want deferred", outcome.Kind)
	}

	// Once auto-wake is no longer active (e.g. wake failed or user-suspended),
	// ResolveTarget reports Running=false and DispatchReference fails permanently.
	autoWaking = false
	p, err = tr.ResolveTarget(ctx, "proj-1", "agent-1")
	if err != nil {
		t.Fatalf("ResolveTarget error: %v", err)
	}
	if p.Running {
		t.Fatalf("without auto-wake: got Running=true, want false")
	}
	outcome, err = tr.DispatchReference(ctx, AppReferenceDelivery{
		V: 1, ProjectID: "proj-1", AgentID: "agent-1", RunID: "run-1",
		ArtifactID: "art-1", RequestID: "req-1", DeliveryID: "del-1", LeaseID: "lease-1",
		ExpiresAt: time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("DispatchReference error: %v", err)
	}
	if outcome.Kind != DeliveryPermanentFailure || outcome.ErrorCode != artifacts.AppErrorAgentUnavailable {
		t.Fatalf("without auto-wake: outcome = %+v, want permanent_failure/agent_unavailable", outcome)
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

func TestDispatcher_PostDispatchWithCallbackRelayReservation(t *testing.T) {
	ctx := context.Background()

	newCallbackDispatcher := func(
		t *testing.T,
		nowPtr *time.Time,
		controlFn func(context.Context, string, string, []byte, time.Duration) (int, []byte, error),
		overrideOutcome *DeliveryOutcome,
		onChanged func(string),
	) (artifacts.Store, *Dispatcher, string, string) {
		t.Helper()
		st := openTestArtifactStore(t)
		artID, verID := seedAppArtifact(t, st, *nowPtr)

		cbDeps := CallbackDeps{
			FeatureEnabled:        func() bool { return true },
			ConduitEnabled:        func() bool { return true },
			AuthenticatedBrokerID: func(context.Context) string { return "broker-1" },
			ArtifactStore:         func() artifacts.Store { return st },
			GetAgent: func(context.Context, string) (*store.Agent, error) {
				return &store.Agent{
					ID:              "agent-1",
					ProjectID:       "proj-1",
					RuntimeBrokerID: "broker-1",
					RunID:           "run-1",
					Phase:           "running",
				}, nil
			},
			PrepareAppDispatch: func(context.Context, string, string) (store.PrepareAppDispatchResult, error) {
				return store.PrepareAppDispatchResult{
					AgentID:         "agent-1",
					ProjectID:       "proj-1",
					RuntimeBrokerID: "broker-1",
					RunID:           "run-1",
					Running:         true,
					Ready:           true,
				}, nil
			},
			RevalidateViewer: func(context.Context, string, string, artifacts.AppAuthoritySnapshot) (bool, error) { return true, nil },
			CallAgentControl: controlFn,
			OnRequestChanged: onChanged,
			Now:              func() time.Time { return *nowPtr },
		}

		tr := &callbackComposingTransport{
			placement: TargetPlacement{
				Running:    true,
				Compatible: true,
				RunID:      "run-1",
				BrokerID:   "broker-1",
			},
			cbDeps:          cbDeps,
			overrideOutcome: overrideOutcome,
		}
		disp := NewDispatcher(Deps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			Transport:        tr,
			OnRequestChanged: onChanged,
			Now:              func() time.Time { return *nowPtr },
		})
		return st, disp, artID, verID
	}

	t.Run("DeliveryDeferred after relay reservation", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 17, 0, 0, 0, time.UTC)
		st, disp, artID, verID := newCallbackDispatcher(
			t,
			&now,
			func(context.Context, string, string, []byte, time.Duration) (int, []byte, error) {
				return http.StatusConflict, []byte(`{"outcome":"busy"}`), nil
			},
			nil,
			nil,
		)
		req := admitTestReq(t, st, artID, verID, now)

		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("DispatchTargetOnce: %v", err)
		}
		got, err := st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest: %v", err)
		}
		if got.State != artifacts.AppRequestStateQueued {
			t.Fatalf("state = %q, want %q", got.State, artifacts.AppRequestStateQueued)
		}
		if got.AttemptCount != 0 {
			t.Fatalf("attempt_count = %d, want 0", got.AttemptCount)
		}
		if got.LeaseID != "" || got.RelayLeaseID != "" {
			t.Fatalf("lease/relay not cleared: lease_id=%q relay_lease_id=%q", got.LeaseID, got.RelayLeaseID)
		}
		wantNext := now.Add(defaultDeferBackoff)
		if got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(wantNext) {
			t.Fatalf("next_attempt_at = %v, want %v", got.NextAttemptAt, wantNext)
		}
	})

	t.Run("DeliveryPermanentFailure after relay reservation", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 17, 10, 0, 0, time.UTC)
		override := DeliveryOutcome{Kind: DeliveryPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}
		st, disp, artID, verID := newCallbackDispatcher(
			t,
			&now,
			func(context.Context, string, string, []byte, time.Duration) (int, []byte, error) {
				return http.StatusConflict, []byte(`{"outcome":"invalid"}`), nil
			},
			&override,
			nil,
		)
		req := admitTestReq(t, st, artID, verID, now)

		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("DispatchTargetOnce: %v", err)
		}
		got, err := st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest: %v", err)
		}
		if got.State != artifacts.AppRequestStateFailed {
			t.Fatalf("state = %q, want %q", got.State, artifacts.AppRequestStateFailed)
		}
		if got.ErrorCode != artifacts.AppErrorAgentUnavailable {
			t.Fatalf("error_code = %q, want %q", got.ErrorCode, artifacts.AppErrorAgentUnavailable)
		}
		if got.LeaseID != "" || got.RelayLeaseID != "" {
			t.Fatalf("lease/relay not cleared: lease_id=%q relay_lease_id=%q", got.LeaseID, got.RelayLeaseID)
		}
		if got.CompletedAt == nil {
			t.Fatalf("completed_at = nil, want non-nil")
		}
	})

	t.Run("DeliveryAmbiguous backoff and exhaustion after relay reservation", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 17, 20, 0, 0, time.UTC)
		st, disp, artID, verID := newCallbackDispatcher(
			t,
			&now,
			func(context.Context, string, string, []byte, time.Duration) (int, []byte, error) {
				return 0, nil, errors.New("conduit stream timeout")
			},
			nil,
			nil,
		)
		req := admitTestReq(t, st, artID, verID, now)

		// Attempt 1: 1s backoff.
		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("attempt 1: %v", err)
		}
		got, err := st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest 1: %v", err)
		}
		if got.State != artifacts.AppRequestStateQueued || got.AttemptCount != 1 {
			t.Fatalf("attempt 1: state=%q attempts=%d, want queued/1", got.State, got.AttemptCount)
		}
		if got.LeaseID != "" || got.RelayLeaseID != "" {
			t.Fatalf("attempt 1 lease/relay not cleared: lease_id=%q relay_lease_id=%q", got.LeaseID, got.RelayLeaseID)
		}
		if got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(now.Add(1*time.Second)) {
			t.Fatalf("attempt 1 next_attempt_at = %v, want %v", got.NextAttemptAt, now.Add(1*time.Second))
		}

		// Attempt 2 at +1s: 4s backoff.
		now = now.Add(1 * time.Second)
		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("attempt 2: %v", err)
		}
		got, err = st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest 2: %v", err)
		}
		if got.State != artifacts.AppRequestStateQueued || got.AttemptCount != 2 {
			t.Fatalf("attempt 2: state=%q attempts=%d, want queued/2", got.State, got.AttemptCount)
		}
		if got.LeaseID != "" || got.RelayLeaseID != "" {
			t.Fatalf("attempt 2 lease/relay not cleared: lease_id=%q relay_lease_id=%q", got.LeaseID, got.RelayLeaseID)
		}
		if got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(now.Add(4*time.Second)) {
			t.Fatalf("attempt 2 next_attempt_at = %v, want %v", got.NextAttemptAt, now.Add(4*time.Second))
		}

		// Attempt 3 at +4s: exhausted -> failed(delivery_failed).
		now = now.Add(4 * time.Second)
		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("attempt 3: %v", err)
		}
		got, err = st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest 3: %v", err)
		}
		if got.State != artifacts.AppRequestStateFailed || got.ErrorCode != artifacts.AppErrorDeliveryFailed || got.AttemptCount != 3 {
			t.Fatalf("attempt 3: state=%q err=%q attempts=%d, want failed/delivery_failed/3", got.State, got.ErrorCode, got.AttemptCount)
		}
		if got.LeaseID != "" || got.RelayLeaseID != "" {
			t.Fatalf("attempt 3 lease/relay not cleared: lease_id=%q relay_lease_id=%q", got.LeaseID, got.RelayLeaseID)
		}
		if got.CompletedAt == nil {
			t.Fatalf("attempt 3 completed_at = nil, want non-nil")
		}
	})

	t.Run("DeliveryAccepted callback already marked sent is safe no-op", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 17, 30, 0, 0, time.UTC)
		var changeCount atomic.Int32
		st, disp, artID, verID := newCallbackDispatcher(
			t,
			&now,
			func(context.Context, string, string, []byte, time.Duration) (int, []byte, error) {
				return http.StatusOK, []byte(`{"outcome":"accepted"}`), nil
			},
			nil,
			func(string) { changeCount.Add(1) },
		)
		req := admitTestReq(t, st, artID, verID, now)

		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("DispatchTargetOnce: %v", err)
		}
		got, err := st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest: %v", err)
		}
		if got.State != artifacts.AppRequestStateSent {
			t.Fatalf("state = %q, want %q", got.State, artifacts.AppRequestStateSent)
		}
		if changeCount.Load() != 1 {
			t.Fatalf("OnRequestChanged count = %d, want 1", changeCount.Load())
		}
	})

	t.Run("DeliveryAccepted non-callback transport completes claimed to sent", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 17, 35, 0, 0, time.UTC)
		st := openTestArtifactStore(t)
		artID, verID := seedAppArtifact(t, st, now)
		req := admitTestReq(t, st, artID, verID, now)

		var changeCount atomic.Int32
		ft := &fakeTransport{
			placement: TargetPlacement{Running: true, Compatible: true, RunID: "run-1", BrokerID: "broker-1"},
			outcome:   DeliveryOutcome{Kind: DeliveryAccepted},
		}
		disp := NewDispatcher(Deps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			Transport:        ft,
			OnRequestChanged: func(string) { changeCount.Add(1) },
			Now:              func() time.Time { return now },
		})
		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("DispatchTargetOnce: %v", err)
		}
		got, err := st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest: %v", err)
		}
		if got.State != artifacts.AppRequestStateSent {
			t.Fatalf("state = %q, want %q", got.State, artifacts.AppRequestStateSent)
		}
		if changeCount.Load() != 1 {
			t.Fatalf("OnRequestChanged count = %d, want 1", changeCount.Load())
		}
	})

	t.Run("stale lease fence rejects all three post-dispatch transitions", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 17, 40, 0, 0, time.UTC)
		st := openTestArtifactStore(t)
		artID, verID := seedAppArtifact(t, st, now)
		req := admitTestReq(t, st, artID, verID, now)

		// Claim 1 wins lease1, then expires and is recovered.
		claim1, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", artifacts.AppRequestLeaseTTL, now)
		if err != nil || claim1 == nil {
			t.Fatalf("ClaimNextAppRequest 1: (%v, %v)", claim1, err)
		}
		afterExpiry := now.Add(artifacts.AppRequestLeaseTTL + time.Second)
		recovered, err := st.RecoverExpiredAppLeases(ctx, afterExpiry, artifacts.AppRequestMaxAmbiguousAttempts, 10)
		if err != nil || recovered != 1 {
			t.Fatalf("RecoverExpiredAppLeases: recovered=%d err=%v", recovered, err)
		}

		// Claim 2 wins a new lease2 after backoff and reserves relay.
		claim2Time := afterExpiry.Add(5 * time.Second)
		claim2, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", artifacts.AppRequestLeaseTTL, claim2Time)
		if err != nil || claim2 == nil {
			t.Fatalf("ClaimNextAppRequest 2: (%v, %v)", claim2, err)
		}
		if claim2.LeaseID == claim1.LeaseID {
			t.Fatalf("expected distinct lease IDs, both = %q", claim2.LeaseID)
		}
		alreadySent, _, err := st.ReserveAppRequestRelay(ctx, claim2.ID, claim2.DeliveryID, claim2.LeaseID, "broker-1", "run-1", claim2Time)
		if err != nil || alreadySent {
			t.Fatalf("ReserveAppRequestRelay for claim2: alreadySent=%v err=%v", alreadySent, err)
		}
		beforeStale, err := st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest before stale ops: %v", err)
		}

		// Stale lease1 must be rejected on DeferAppRequestClaim.
		if updated, err := st.DeferAppRequestClaim(ctx, req.ID, claim1.LeaseID, claim2Time.Add(2*time.Second)); err != nil || updated {
			t.Fatalf("stale DeferAppRequestClaim: updated=%v err=%v, want false/nil", updated, err)
		}
		// Stale lease1 must be rejected on RecordAppRequestAmbiguousAttempt.
		if failed, updated, err := st.RecordAppRequestAmbiguousAttempt(ctx, req.ID, claim1.LeaseID, artifacts.AppRequestMaxAmbiguousAttempts, claim2Time.Add(4*time.Second), claim2Time); err != nil || failed || updated {
			t.Fatalf("stale RecordAppRequestAmbiguousAttempt: failed=%v updated=%v err=%v, want false/false/nil", failed, updated, err)
		}
		// Stale lease1 must be rejected on FailClaimedAppRequest.
		if updated, err := st.FailClaimedAppRequest(ctx, req.ID, claim1.LeaseID, artifacts.AppErrorAgentUnavailable, claim2Time); err != nil || updated {
			t.Fatalf("stale FailClaimedAppRequest: updated=%v err=%v, want false/nil", updated, err)
		}

		// Row must remain completely unmutated under claim2's active lease.
		afterStale, err := st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest after stale ops: %v", err)
		}
		if afterStale.State != artifacts.AppRequestStateClaimed ||
			afterStale.LeaseID != claim2.LeaseID ||
			afterStale.RelayLeaseID != claim2.LeaseID ||
			afterStale.Revision != beforeStale.Revision ||
			afterStale.AttemptCount != beforeStale.AttemptCount {
			t.Fatalf("stale lease mutated row: before=%+v after=%+v", beforeStale, afterStale)
		}
	})
}

type callbackComposingTransport struct {
	placement       TargetPlacement
	cbDeps          CallbackDeps
	overrideOutcome *DeliveryOutcome
}

func (c *callbackComposingTransport) ResolveTarget(_ context.Context, projectID, agentID string) (TargetPlacement, error) {
	p := c.placement
	if p.AgentID == "" {
		p.AgentID = agentID
	}
	if p.ProjectID == "" {
		p.ProjectID = projectID
	}
	return p, nil
}

func (c *callbackComposingTransport) DispatchReference(_ context.Context, ref AppReferenceDelivery) (DeliveryOutcome, error) {
	body, err := json.Marshal(agentcontrol.BrokerAppReferenceRequest{
		V:          ref.V,
		ProjectID:  ref.ProjectID,
		AgentID:    ref.AgentID,
		RunID:      ref.RunID,
		ArtifactID: ref.ArtifactID,
		RequestID:  ref.RequestID,
		DeliveryID: ref.DeliveryID,
		LeaseID:    ref.LeaseID,
		ExpiresAt:  ref.ExpiresAt,
	})
	if err != nil {
		return DeliveryOutcome{}, err
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/broker-1/agents/"+ref.AgentID+"/deliver-app-reference", bytes.NewReader(body))
	w := httptest.NewRecorder()
	HandleDeliverAppReference(w, r, "broker-1", ref.AgentID, c.cbDeps)

	if c.overrideOutcome != nil {
		return *c.overrideOutcome, nil
	}
	resp, derr := agentcontrol.DecodeAppReferenceResponse(w.Body.Bytes())
	if derr != nil {
		return DeliveryOutcome{Kind: DeliveryAmbiguous}, nil
	}
	switch resp.Outcome {
	case agentcontrol.AppOutcomeAccepted:
		return DeliveryOutcome{Kind: DeliveryAccepted}, nil
	case agentcontrol.AppOutcomeBusy, agentcontrol.AppOutcomeNotReady, agentcontrol.AppOutcomeDeferred:
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
	case agentcontrol.AppOutcomePermanentFailure:
		return DeliveryOutcome{Kind: DeliveryPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
	default:
		return DeliveryOutcome{Kind: DeliveryAmbiguous}, nil
	}
}
