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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func newAppRefHubClient(t *testing.T, handler http.HandlerFunc) hubclient.Client {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	c, err := hubclient.New(ts.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}
	return c
}

func validBrokerAppRef() agentcontrol.BrokerAppReferenceRequest {
	return agentcontrol.BrokerAppReferenceRequest{
		V:          agentcontrol.AppReferenceVersion,
		ProjectID:  "proj-1",
		AgentID:    "agent-1",
		RunID:      "run-1",
		ArtifactID: "11111111-1111-4111-8111-111111111111",
		RequestID:  "22222222-2222-4222-8222-222222222222",
		DeliveryID: "del-1",
		LeaseID:    "lease-1",
		ExpiresAt:  time.Now().UTC().Add(time.Minute),
	}
}

func TestBrokerAppReference_NoExecConduitSuccessAndZeroFallback(t *testing.T) {
	var execCalls atomic.Int32
	var cbCalls atomic.Int32
	var cbStatus atomic.Int32
	var cbOutcome atomic.Value
	cbStatus.Store(http.StatusOK)
	cbOutcome.Store(agentcontrol.AppOutcomeAccepted)

	hubClient := newAppRefHubClient(t, func(w http.ResponseWriter, r *http.Request) {
		cbCalls.Add(1)
		if r.URL.Path != "/api/v1/runtime-brokers/broker-1/agents/agent-1/deliver-app-reference" {
			t.Errorf("unexpected callback path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(cbStatus.Load()))
		_ = json.NewEncoder(w).Encode(agentcontrol.AppReferenceResponse{Outcome: cbOutcome.Load().(string)})
	})

	rt := &conduitNamedRuntime{
		name: "cloudrun",
		MockRuntime: &scionrt.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{{
					ID:              "agent-1",
					ContainerID:     "c-1",
					Name:            "owner-agent",
					ProjectID:       "proj-1",
					RunID:           "run-1",
					ContainerStatus: "running",
					Labels: map[string]string{
						"scion.name":              "owner-agent",
						"scion.project_id":        "proj-1",
						"scion.run_id":            "run-1",
						agent.LabelConduitDeliver: "true",
					},
				}}, nil
			},
			ExecFunc: func(context.Context, string, []string) (string, error) {
				execCalls.Add(1)
				t.Errorf("exec must NEVER be called for interactive app reference delivery")
				return "", nil
			},
			ExecWithStdinFunc: func(context.Context, string, []string, io.Reader) (string, error) {
				execCalls.Add(1)
				t.Errorf("execWithStdin must NEVER be called for interactive app reference delivery")
				return "", nil
			},
		},
	}

	mgr := agent.NewManager(rt).(*agent.AgentManager)
	srv := New(ServerConfig{}, mgr, rt, config.RuntimeBuildRecord{})
	srv.hubConnections["hub-1"] = &HubConnection{Name: "hub-1", BrokerID: "broker-1", HubClient: hubClient}

	// 1. No-exec Conduit success.
	body, _ := json.Marshal(validBrokerAppRef())
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/owner-agent/app-reference?projectId=proj-1", bytes.NewReader(body))
	req.Header.Set("X-Scion-Hub-Connection", "hub-1")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", w.Code, w.Body.String())
	}
	resp, err := agentcontrol.DecodeAppReferenceResponse(w.Body.Bytes())
	if err != nil || resp.Outcome != agentcontrol.AppOutcomeAccepted {
		t.Fatalf("resp = (%+v, %v), want accepted", resp, err)
	}
	if execCalls.Load() != 0 {
		t.Fatalf("expected 0 exec calls, got %d", execCalls.Load())
	}
	if cbCalls.Load() != 1 {
		t.Fatalf("expected 1 Conduit callback, got %d", cbCalls.Load())
	}

	// 2. Conduit failures NEVER fall back to exec.
	for _, tc := range []struct {
		name    string
		status  int
		outcome string
	}{
		{"not_ready", http.StatusUnprocessableEntity, agentcontrol.AppOutcomeNotReady},
		{"deferred", http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred},
		{"in_flight", http.StatusConflict, agentcontrol.AppOutcomeInFlight},
		{"ambiguous", http.StatusGatewayTimeout, agentcontrol.AppOutcomeAmbiguous},
	} {
		t.Run("no_fallback_"+tc.name, func(t *testing.T) {
			cbStatus.Store(int32(tc.status))
			cbOutcome.Store(tc.outcome)
			r2 := httptest.NewRequest(http.MethodPost, "/api/v1/agents/owner-agent/app-reference?projectId=proj-1", bytes.NewReader(body))
			r2.Header.Set("X-Scion-Hub-Connection", "hub-1")
			w2 := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w2, r2)
			if w2.Code != tc.status {
				t.Fatalf("status = %d, want %d", w2.Code, tc.status)
			}
			got, _ := agentcontrol.DecodeAppReferenceResponse(w2.Body.Bytes())
			if got.Outcome != tc.outcome {
				t.Fatalf("outcome = %q, want %q", got.Outcome, tc.outcome)
			}
			if execCalls.Load() != 0 {
				t.Fatalf("exec fallback called (%d) on %s", execCalls.Load(), tc.name)
			}
		})
	}
}

func TestBrokerAppReference_RejectsAmbiguousHubUnknownFieldsAndRunMismatch(t *testing.T) {
	var cbCalls atomic.Int32
	c1 := newAppRefHubClient(t, func(w http.ResponseWriter, r *http.Request) {
		cbCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	c2 := newAppRefHubClient(t, func(w http.ResponseWriter, r *http.Request) {
		cbCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	rt := &conduitNamedRuntime{
		name: "docker",
		MockRuntime: &scionrt.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{{
					ID:              "agent-1",
					ContainerID:     "c-1",
					Name:            "owner-agent",
					ProjectID:       "proj-1",
					RunID:           "run-2", // replaced run!
					ContainerStatus: "running",
					Labels: map[string]string{
						"scion.name":       "owner-agent",
						"scion.project_id": "proj-1",
						"scion.run_id":     "run-2",
					},
				}}, nil
			},
		},
	}

	mgr := agent.NewManager(rt).(*agent.AgentManager)
	srv := New(ServerConfig{}, mgr, rt, config.RuntimeBuildRecord{})
	srv.hubConnections["hub-a"] = &HubConnection{Name: "hub-a", BrokerID: "broker-a", HubClient: c1}
	srv.hubConnections["hub-b"] = &HubConnection{Name: "hub-b", BrokerID: "broker-b", HubClient: c2}

	// Ambiguous Hub ownership (2 connections, no header/HMAC) -> 403, zero callbacks.
	body, _ := json.Marshal(validBrokerAppRef())
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/owner-agent/app-reference?projectId=proj-1", bytes.NewReader(body))
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("ambiguous hub status = %d, want 403", w.Code)
	}

	// Run replacement (request has run-1, live container has run-2) -> 409 deferred, zero callbacks.
	reqRun := httptest.NewRequest(http.MethodPost, "/api/v1/agents/owner-agent/app-reference?projectId=proj-1", bytes.NewReader(body))
	reqRun.Header.Set("X-Scion-Hub-Connection", "hub-a")
	wRun := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wRun, reqRun)
	if wRun.Code != http.StatusConflict {
		t.Fatalf("run mismatch status = %d, want 409", wRun.Code)
	}

	// Unknown/mixed field (message_id / text) -> 400 invalid.
	badBody := strings.Replace(string(body), `}`, `,"text":"inject"}`, 1)
	reqBad := httptest.NewRequest(http.MethodPost, "/api/v1/agents/owner-agent/app-reference?projectId=proj-1", strings.NewReader(badBody))
	reqBad.Header.Set("X-Scion-Hub-Connection", "hub-a")
	wBad := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wBad, reqBad)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400", wBad.Code)
	}

	// Oversized (>4 KiB) -> 413 invalid.
	reqBig := httptest.NewRequest(http.MethodPost, "/api/v1/agents/owner-agent/app-reference?projectId=proj-1", strings.NewReader(strings.Repeat(" ", agentcontrol.MaxAppReferenceRequestBytes+64)))
	reqBig.Header.Set("X-Scion-Hub-Connection", "hub-a")
	wBig := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wBig, reqBig)
	if wBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", wBig.Code)
	}

	if cbCalls.Load() != 0 {
		t.Fatalf("expected 0 callbacks on rejected requests, got %d", cbCalls.Load())
	}
}

func TestBrokerAppReference_HubConnectionIdentityConsistency(t *testing.T) {
	var hubACalls atomic.Int32
	var hubBCalls atomic.Int32
	cA := newAppRefHubClient(t, func(w http.ResponseWriter, r *http.Request) {
		hubACalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(agentcontrol.AppReferenceResponse{Outcome: agentcontrol.AppOutcomeAccepted})
	})
	cB := newAppRefHubClient(t, func(w http.ResponseWriter, r *http.Request) {
		hubBCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(agentcontrol.AppReferenceResponse{Outcome: agentcontrol.AppOutcomeAccepted})
	})

	rt := &conduitNamedRuntime{
		name: "cloudrun",
		MockRuntime: &scionrt.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{{
					ID:              "agent-1",
					ContainerID:     "c-1",
					Name:            "owner-agent",
					ProjectID:       "proj-1",
					RunID:           "run-1",
					ContainerStatus: "running",
					Labels: map[string]string{
						"scion.name":              "owner-agent",
						"scion.project_id":        "proj-1",
						"scion.run_id":            "run-1",
						agent.LabelConduitDeliver: "true",
					},
				}}, nil
			},
		},
	}

	mgr := agent.NewManager(rt).(*agent.AgentManager)
	srv := New(ServerConfig{}, mgr, rt, config.RuntimeBuildRecord{})
	srv.hubConnections["hub-a"] = &HubConnection{Name: "hub-a", BrokerID: "broker-a", HubClient: cA}
	srv.hubConnections["hub-b"] = &HubConnection{Name: "hub-b", BrokerID: "broker-b", HubClient: cB}

	body, _ := json.Marshal(validBrokerAppRef())

	// 1. Mismatch: HMAC-authenticated hub-a with spoofed header X-Scion-Hub-Connection: hub-b -> 403, zero callbacks.
	reqSpoof := httptest.NewRequest(http.MethodPost, "/api/v1/agents/owner-agent/app-reference?projectId=proj-1", bytes.NewReader(body))
	reqSpoof = reqSpoof.WithContext(context.WithValue(reqSpoof.Context(), authenticatingHubConnCtxKey{}, "hub-a"))
	reqSpoof.Header.Set("X-Scion-Hub-Connection", "hub-b")
	wSpoof := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wSpoof, reqSpoof)
	if wSpoof.Code != http.StatusForbidden {
		t.Fatalf("mismatched hub header status = %d, want 403", wSpoof.Code)
	}
	if hubACalls.Load() != 0 || hubBCalls.Load() != 0 {
		t.Fatalf("expected 0 callbacks on spoofed header, got hub-a=%d hub-b=%d", hubACalls.Load(), hubBCalls.Load())
	}

	// 2. Agreement: HMAC-authenticated hub-a with matching header hub-a -> 200, hub-a called.
	reqMatch := httptest.NewRequest(http.MethodPost, "/api/v1/agents/owner-agent/app-reference?projectId=proj-1", bytes.NewReader(body))
	reqMatch = reqMatch.WithContext(context.WithValue(reqMatch.Context(), authenticatingHubConnCtxKey{}, "hub-a"))
	reqMatch.Header.Set("X-Scion-Hub-Connection", "hub-a")
	wMatch := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wMatch, reqMatch)
	if wMatch.Code != http.StatusOK {
		t.Fatalf("matching hub header status = %d, want 200", wMatch.Code)
	}
	if hubACalls.Load() != 1 || hubBCalls.Load() != 0 {
		t.Fatalf("expected hub-a=1 hub-b=0, got hub-a=%d hub-b=%d", hubACalls.Load(), hubBCalls.Load())
	}

	// 3. Direct HTTP HMAC-authenticated hub-a without header -> 200, hub-a called.
	reqAuthOnly := httptest.NewRequest(http.MethodPost, "/api/v1/agents/owner-agent/app-reference?projectId=proj-1", bytes.NewReader(body))
	reqAuthOnly = reqAuthOnly.WithContext(context.WithValue(reqAuthOnly.Context(), authenticatingHubConnCtxKey{}, "hub-a"))
	wAuthOnly := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wAuthOnly, reqAuthOnly)
	if wAuthOnly.Code != http.StatusOK {
		t.Fatalf("HMAC-only status = %d, want 200", wAuthOnly.Code)
	}
	if hubACalls.Load() != 2 || hubBCalls.Load() != 0 {
		t.Fatalf("expected hub-a=2 hub-b=0, got hub-a=%d hub-b=%d", hubACalls.Load(), hubBCalls.Load())
	}

	// 4. Multi-Hub broker with active HMAC auth middleware (permissive mode):
	// an unauthenticated request carrying X-Scion-Hub-Connection: hub-b must be
	// rejected with 403 and zero callbacks.
	mw := NewMultiKeyBrokerAuthMiddleware(true, 5*time.Minute, true)
	mw.UpdateKeys([]secretKeyEntry{
		{hubName: "hub-a", secretKey: []byte("secret-a-0123456789abcdef")},
		{hubName: "hub-b", secretKey: []byte("secret-b-0123456789abcdef")},
	})
	srv.brokerAuthMiddleware.Store(mw)

	reqUnauthSpoof := httptest.NewRequest(http.MethodPost, "/api/v1/agents/owner-agent/app-reference?projectId=proj-1", bytes.NewReader(body))
	reqUnauthSpoof.Header.Set("X-Scion-Hub-Connection", "hub-b")
	wUnauthSpoof := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wUnauthSpoof, reqUnauthSpoof)
	if wUnauthSpoof.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated multi-hub header spoof status = %d, want 403", wUnauthSpoof.Code)
	}
	if hubACalls.Load() != 2 || hubBCalls.Load() != 0 {
		t.Fatalf("expected hub-a=2 hub-b=0 after unauthenticated spoof, got hub-a=%d hub-b=%d", hubACalls.Load(), hubBCalls.Load())
	}
}
