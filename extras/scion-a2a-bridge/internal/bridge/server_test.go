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

package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	"github.com/GoogleCloudPlatform/scion/extras/scion-a2a-bridge/internal/state"
)

// jsonRPCRequest is a test helper for constructing JSON-RPC requests.
type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      interface{}     `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// jsonRPCResponse is a test helper for parsing JSON-RPC responses.
type jsonRPCResponse struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      interface{} `json:"id"`
	Result  interface{} `json:"result,omitempty"`
	Error   *jsonRPCErr `json:"error,omitempty"`
}

type jsonRPCErr struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

func newTestServer(t *testing.T) (*Server, *httptest.Server, state.Store) {
	t.Helper()

	dir := t.TempDir()
	store, err := state.NewSQLite(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := &Config{
		Bridge: BridgeConfig{
			ExternalURL: "https://a2a.test.example.com",
			Provider: ProviderConfig{
				Organization: "Test Org",
				URL:          "https://test.example.com",
			},
		},
		Auth: AuthConfig{
			Scheme: "apiKey",
			APIKey: "test-api-key",
		},
		Projects: []ProjectConfig{
			{
				Slug:          "test-project",
				ExposedAgents: []string{"test-agent"},
			},
		},
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := New(store, nil, nil, cfg, nil, log)

	// Create a minimal SDK executor and handler for testing.
	executor := NewScionExecutor(b, log)
	routeAuth := RouteKeyAuthenticator()
	innerStore := taskstore.NewInMemory(&taskstore.InMemoryStoreConfig{
		Authenticator: routeAuth,
	})
	scopedStore := NewScopedTaskStore(innerStore)
	sdkRequestHandler := a2asrv.NewHandler(
		executor,
		a2asrv.WithLogger(log),
		a2asrv.WithCapabilityChecks(&a2a.AgentCapabilities{
			Streaming:         true,
			PushNotifications: false,
		}),
		a2asrv.WithTaskStore(scopedStore),
	)
	b.SetSDKRequestHandler(sdkRequestHandler)
	sdkJSONRPCHandler := a2asrv.NewJSONRPCHandler(sdkRequestHandler)

	srv := NewServer(b, cfg, nil, log, sdkJSONRPCHandler)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	return srv, ts, store
}

func doRPC(t *testing.T, ts *httptest.Server, path string, method string, params interface{}, apiKey string) *jsonRPCResponse {
	t.Helper()

	paramsJSON, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	req := jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  method,
		Params:  paramsJSON,
	}
	body, _ := json.Marshal(req)

	httpReq, err := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("X-API-Key", apiKey)
	}

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var rpcResp jsonRPCResponse
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return &rpcResp
}

func TestHealthEndpoint(t *testing.T) {
	_, ts, _ := newTestServer(t)

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}

	var body map[string]string
	json.NewDecoder(resp.Body).Decode(&body)
	if body["status"] != "ok" {
		t.Errorf("status = %q, want %q", body["status"], "ok")
	}
}

func TestWellKnownAgentCard(t *testing.T) {
	_, ts, _ := newTestServer(t)

	resp, err := http.Get(ts.URL + "/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("GET /.well-known/agent-card.json: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc == "" {
		t.Error("expected Cache-Control header")
	}

	var card map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&card)

	if card["name"] != "scion-a2a-bridge" {
		t.Errorf("name = %q, want %q", card["name"], "scion-a2a-bridge")
	}
	if card["url"] != "https://a2a.test.example.com" {
		t.Errorf("url = %q, want external URL", card["url"])
	}

	provider, ok := card["provider"].(map[string]interface{})
	if !ok {
		t.Fatal("expected provider object in card")
	}
	if provider["organization"] != "Test Org" {
		t.Errorf("provider.organization = %q, want %q", provider["organization"], "Test Org")
	}

	caps, ok := card["capabilities"].(map[string]interface{})
	if !ok {
		t.Fatal("expected capabilities object in card")
	}
	if caps["streaming"] != true {
		t.Errorf("capabilities.streaming = %v, want true", caps["streaming"])
	}
	// The well-known registry card reports pushNotifications: false (the bridge
	// does not support push at the registry level; per-agent cards report true).
	if caps["pushNotifications"] != false {
		t.Errorf("capabilities.pushNotifications = %v, want false", caps["pushNotifications"])
	}
}

func TestPerAgentCard(t *testing.T) {
	_, ts, _ := newTestServer(t)

	resp, err := http.Get(ts.URL + "/projects/test-project/agents/test-agent/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("GET agent card: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}

	var card map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&card)

	if card["name"] != "test-agent" {
		t.Errorf("name = %q, want %q", card["name"], "test-agent")
	}

	expectedURL := "https://a2a.test.example.com/projects/test-project/agents/test-agent"
	if card["url"] != expectedURL {
		t.Errorf("url = %q, want %q", card["url"], expectedURL)
	}

	caps, ok := card["capabilities"].(map[string]interface{})
	if !ok {
		t.Fatal("expected capabilities object in per-agent card")
	}
	if caps["streaming"] != true {
		t.Errorf("capabilities.streaming = %v, want true", caps["streaming"])
	}
	if caps["pushNotifications"] != true {
		t.Errorf("capabilities.pushNotifications = %v, want true", caps["pushNotifications"])
	}
}

func TestPerAgentCardSupportedInterfaces(t *testing.T) {
	_, ts, _ := newTestServer(t)

	resp, err := http.Get(ts.URL + "/projects/test-project/agents/test-agent/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("GET agent card: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	var card map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&card); err != nil {
		t.Fatalf("decode agent card: %v", err)
	}

	ifaces, ok := card["supportedInterfaces"].([]interface{})
	if !ok || len(ifaces) == 0 {
		t.Fatal("expected non-empty supportedInterfaces array in agent card")
	}

	iface, ok := ifaces[0].(map[string]interface{})
	if !ok {
		t.Fatal("expected supportedInterfaces[0] to be an object")
	}

	expectedURL := "https://a2a.test.example.com/projects/test-project/agents/test-agent/jsonrpc"
	if iface["url"] != expectedURL {
		t.Errorf("supportedInterfaces[0].url = %q, want %q", iface["url"], expectedURL)
	}
	if iface["protocolBinding"] != "JSONRPC" {
		t.Errorf("supportedInterfaces[0].protocolBinding = %q, want %q", iface["protocolBinding"], "JSONRPC")
	}
	if iface["protocolVersion"] != "1.0" {
		t.Errorf("supportedInterfaces[0].protocolVersion = %q, want %q", iface["protocolVersion"], "1.0")
	}
}

func TestGenerateAgentCardSupportedInterfaces(t *testing.T) {
	dir := t.TempDir()
	store, err := state.NewSQLite(filepath.Join(dir, "card-test.db"))
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	defer func() { _ = store.Close() }()

	cfg := &Config{
		Bridge: BridgeConfig{
			ExternalURL: "https://bridge.example.com",
		},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := New(store, nil, nil, cfg, nil, log)

	card := b.GenerateAgentCard(context.Background(), "my-project", "my-agent")

	ifaces, ok := card["supportedInterfaces"].([]map[string]interface{})
	if !ok || len(ifaces) == 0 {
		t.Fatal("expected non-empty supportedInterfaces in generated card")
	}

	iface := ifaces[0]
	wantURL := "https://bridge.example.com/projects/my-project/agents/my-agent/jsonrpc"
	if iface["url"] != wantURL {
		t.Errorf("supportedInterfaces[0].url = %q, want %q", iface["url"], wantURL)
	}
	if iface["protocolBinding"] != "JSONRPC" {
		t.Errorf("supportedInterfaces[0].protocolBinding = %q, want %q", iface["protocolBinding"], "JSONRPC")
	}
	if iface["protocolVersion"] != "1.0" {
		t.Errorf("supportedInterfaces[0].protocolVersion = %q, want %q", iface["protocolVersion"], "1.0")
	}

	// Verify the card round-trips through JSON with the expected shape.
	data, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("json.Marshal card: %v", err)
	}

	var roundTripped map[string]interface{}
	if err := json.Unmarshal(data, &roundTripped); err != nil {
		t.Fatalf("json.Unmarshal card: %v", err)
	}

	rtIfaces, ok := roundTripped["supportedInterfaces"].([]interface{})
	if !ok || len(rtIfaces) == 0 {
		t.Fatal("expected supportedInterfaces after JSON round-trip")
	}

	rtIface, ok := rtIfaces[0].(map[string]interface{})
	if !ok {
		t.Fatal("expected supportedInterfaces[0] to be an object after JSON round-trip")
	}
	if rtIface["url"] != wantURL {
		t.Errorf("round-tripped url = %q, want %q", rtIface["url"], wantURL)
	}
}

func TestPerAgentCardNotExposed(t *testing.T) {
	_, ts, _ := newTestServer(t)

	resp, err := http.Get(ts.URL + "/projects/test-project/agents/hidden-agent/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("GET agent card: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404 for non-exposed agent", resp.StatusCode)
	}
}

func TestPerAgentCardUnknownProject(t *testing.T) {
	_, ts, _ := newTestServer(t)

	resp, err := http.Get(ts.URL + "/projects/unknown-project/agents/test-agent/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("GET agent card: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404 for unknown project", resp.StatusCode)
	}
}

func TestAuthMiddleware(t *testing.T) {
	_, ts, _ := newTestServer(t)

	// Agent cards are public — no auth required.
	resp, err := http.Get(ts.URL + "/.well-known/agent-card.json")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("agent card without auth: status = %d, want 200", resp.StatusCode)
	}

	// JSON-RPC without auth should be rejected.
	rpcReq, _ := json.Marshal(jsonRPCRequest{JSONRPC: "2.0", ID: 1, Method: "tasks/get", Params: json.RawMessage(`{"id":"x"}`)})
	httpReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/projects/test-project/agents/test-agent/jsonrpc", bytes.NewReader(rpcReq))
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err = http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("RPC without auth: status = %d, want 401", resp.StatusCode)
	}

	// With correct API key should succeed.
	httpReq, _ = http.NewRequest(http.MethodPost, ts.URL+"/projects/test-project/agents/test-agent/jsonrpc", bytes.NewReader(rpcReq))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-API-Key", "test-api-key")

	resp, err = http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("RPC with valid auth: status = %d, want 200", resp.StatusCode)
	}
}

func TestGetTaskNotFound(t *testing.T) {
	_, ts, _ := newTestServer(t)

	// The SDK handler will return TaskNotFound via its own error handling.
	rpcResp := doRPC(t, ts, "/projects/test-project/agents/test-agent/jsonrpc",
		"tasks/get", map[string]interface{}{"id": "nonexistent-task"}, "test-api-key")

	if rpcResp.Error == nil {
		t.Fatal("expected error for nonexistent task")
	}
	// SDK uses standard A2A error codes.
	if rpcResp.Error.Code >= 0 {
		t.Errorf("expected negative error code, got %d", rpcResp.Error.Code)
	}
}

func TestUnknownMethod(t *testing.T) {
	_, ts, _ := newTestServer(t)

	rpcResp := doRPC(t, ts, "/projects/test-project/agents/test-agent/jsonrpc",
		"unknown/method", map[string]string{}, "test-api-key")

	if rpcResp.Error == nil {
		t.Fatal("expected error for unknown method")
	}
	// -32601 is method not found in JSON-RPC spec.
	if rpcResp.Error.Code != -32601 {
		t.Errorf("error code = %d, want -32601", rpcResp.Error.Code)
	}
}

func TestCancelTaskNotFound(t *testing.T) {
	_, ts, _ := newTestServer(t)

	rpcResp := doRPC(t, ts, "/projects/test-project/agents/test-agent/jsonrpc",
		"tasks/cancel", map[string]string{"id": "nonexistent-task"}, "test-api-key")

	if rpcResp.Error == nil {
		t.Fatal("expected error for cancel of nonexistent task")
	}
}

func TestInvalidJSONRPC(t *testing.T) {
	_, ts, _ := newTestServer(t)

	// Send with wrong version.
	rpcReq, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "1.0",
		"id":      1,
		"method":  "tasks/get",
		"params":  map[string]string{"id": "x"},
	})
	httpReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/projects/test-project/agents/test-agent/jsonrpc", bytes.NewReader(rpcReq))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-API-Key", "test-api-key")

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	var rpcResp jsonRPCResponse
	json.NewDecoder(resp.Body).Decode(&rpcResp)

	if rpcResp.Error == nil {
		t.Fatal("expected error for invalid JSON-RPC version")
	}
}

func TestMalformedJSON(t *testing.T) {
	_, ts, _ := newTestServer(t)

	httpReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/projects/test-project/agents/test-agent/jsonrpc",
		bytes.NewReader([]byte(`{not valid json`)))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-API-Key", "test-api-key")

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	var rpcResp jsonRPCResponse
	json.NewDecoder(resp.Body).Decode(&rpcResp)

	if rpcResp.Error == nil {
		t.Fatal("expected parse error")
	}
	// -32700 is parse error in JSON-RPC spec.
	if rpcResp.Error.Code != -32700 {
		t.Errorf("error code = %d, want -32700", rpcResp.Error.Code)
	}
}

func TestJSONRPCDeniesNonExposedAgent(t *testing.T) {
	_, ts, _ := newTestServer(t)

	methods := []string{
		"message/send",
		"tasks/get",
		"tasks/cancel",
	}

	for _, method := range methods {
		t.Run("hidden-agent/"+method, func(t *testing.T) {
			rpcResp := doRPC(t, ts, "/projects/test-project/agents/hidden-agent/jsonrpc",
				method, map[string]string{"id": "x"}, "test-api-key")

			if rpcResp.Error == nil {
				t.Fatalf("expected error for non-exposed agent on %s", method)
			}
			if rpcResp.Error.Message != "agent not found" {
				t.Errorf("error message = %q, want %q", rpcResp.Error.Message, "agent not found")
			}
		})

		t.Run("unknown-project/"+method, func(t *testing.T) {
			rpcResp := doRPC(t, ts, "/projects/unknown-project/agents/test-agent/jsonrpc",
				method, map[string]string{"id": "x"}, "test-api-key")

			if rpcResp.Error == nil {
				t.Fatalf("expected error for unknown project on %s", method)
			}
		})
	}
}

func TestAuthorizeTaskReturnsNilNil(t *testing.T) {
	dir := t.TempDir()
	s, err := state.NewSQLite(filepath.Join(dir, "auth-test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	cfg := &Config{
		Bridge: BridgeConfig{ExternalURL: "https://a2a.test.example.com"},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := New(s, nil, nil, cfg, nil, log)

	now := time.Now()
	s.CreateTask(context.Background(), &state.Task{
		ID: "owned-task", ContextID: "ctx-1", ProjectID: "project-a", AgentSlug: "agent-x",
		State: "working", CreatedAt: now, UpdatedAt: now, Metadata: "{}",
	})

	// Task not found returns (nil, nil).
	task, err := b.AuthorizeTask("nonexistent", "project-a", "agent-x")
	if task != nil || err != nil {
		t.Errorf("AuthorizeTask(nonexistent) = (%v, %v), want (nil, nil)", task, err)
	}

	// Task exists but wrong project returns (nil, nil) — no existence leak.
	task, err = b.AuthorizeTask("owned-task", "project-b", "agent-x")
	if task != nil || err != nil {
		t.Errorf("AuthorizeTask(wrong project) = (%v, %v), want (nil, nil)", task, err)
	}

	// Task exists but wrong agent returns (nil, nil).
	task, err = b.AuthorizeTask("owned-task", "project-a", "agent-y")
	if task != nil || err != nil {
		t.Errorf("AuthorizeTask(wrong agent) = (%v, %v), want (nil, nil)", task, err)
	}

	// Correct project and agent returns the task.
	task, err = b.AuthorizeTask("owned-task", "project-a", "agent-x")
	if err != nil {
		t.Fatalf("AuthorizeTask(correct owner) error: %v", err)
	}
	if task == nil || task.ID != "owned-task" {
		t.Errorf("AuthorizeTask(correct owner) = %v, want task with ID %q", task, "owned-task")
	}
}

func TestSetJWTValidator_EnablesHubJWTAuth(t *testing.T) {
	// Verify that calling SetJWTValidator on the server with a signing key
	// initializes the JWTValidator so hubJWT auth works (and doesn't 500).
	dir := t.TempDir()
	store, err := state.NewSQLite(filepath.Join(dir, "jwt-test.db"))
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	signingKey := make([]byte, 32)
	for i := range signingKey {
		signingKey[i] = byte(i + 1) // deterministic key for test
	}

	cfg := &Config{
		Bridge: BridgeConfig{
			ExternalURL: "https://a2a.test.example.com",
		},
		Auth: AuthConfig{
			Scheme: "hubJWT",
		},
		Projects: []ProjectConfig{
			{
				Slug:          "proj",
				ExposedAgents: []string{"agent-1"},
			},
		},
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := New(store, nil, nil, cfg, nil, log)

	executor := NewScionExecutor(b, log)
	routeAuth := RouteKeyAuthenticator()
	innerStore := taskstore.NewInMemory(&taskstore.InMemoryStoreConfig{
		Authenticator: routeAuth,
	})
	scopedStore := NewScopedTaskStore(innerStore)
	sdkRequestHandler := a2asrv.NewHandler(
		executor,
		a2asrv.WithLogger(log),
		a2asrv.WithCapabilityChecks(&a2a.AgentCapabilities{
			Streaming:         true,
			PushNotifications: false,
		}),
		a2asrv.WithTaskStore(scopedStore),
	)
	b.SetSDKRequestHandler(sdkRequestHandler)
	sdkJSONRPCHandler := a2asrv.NewJSONRPCHandler(sdkRequestHandler)

	srv := NewServer(b, cfg, nil, log, sdkJSONRPCHandler)

	// Wire snapshot so the JWTValidator is propagated to the auth middleware.
	snapshot := NewSnapshotHolder(BuildSnapshot(*cfg))
	srv.SetSnapshot(snapshot)

	// Simulate what main.go should do: call SetJWTValidator after loading key.
	srv.SetJWTValidator(NewJWTValidator(signingKey))

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Mint a valid JWT.
	token := mintTestJWT(t, signingKey, validClaims())

	// A request with a valid JWT should succeed (not 500).
	rpcReq, _ := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tasks/get",
		Params:  json.RawMessage(`{"id":"nonexistent"}`),
	})
	httpReq, _ := http.NewRequest(http.MethodPost,
		ts.URL+"/projects/proj/agents/agent-1/jsonrpc",
		bytes.NewReader(rpcReq))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	_ = resp.Body.Close()

	// Should be 200 (the RPC itself may error with task-not-found, but auth passes).
	if resp.StatusCode != http.StatusOK {
		t.Errorf("hubJWT auth status = %d, want 200 (auth should pass)", resp.StatusCode)
	}

	// Without JWT validator, requests should 500. Verify by clearing it.
	// (Reset snapshot to one without JWTValidator.)
	snapshot.Store(BuildSnapshot(*cfg))
	srv.SetJWTValidator(nil)

	httpReq, _ = http.NewRequest(http.MethodPost,
		ts.URL+"/projects/proj/agents/agent-1/jsonrpc",
		bytes.NewReader(rpcReq))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+token)

	resp, err = http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("without JWTValidator status = %d, want 500", resp.StatusCode)
	}
}

func TestRouteInfoContext(t *testing.T) {
	ctx := WithRouteInfo(context.Background(), RouteInfo{ProjectSlug: "proj", AgentSlug: "agt"})
	info, ok := RouteInfoFrom(ctx)
	if !ok {
		t.Fatal("expected route info in context")
	}
	if info.ProjectSlug != "proj" || info.AgentSlug != "agt" {
		t.Errorf("RouteInfo = %+v, want {proj, agt}", info)
	}
}

func TestRouteInfoContextMissing(t *testing.T) {
	_, ok := RouteInfoFrom(context.Background())
	if ok {
		t.Fatal("expected no route info in empty context")
	}
}

// TestInternalSweepServiceClaimPin is the critical security test for Phase 3.
// It verifies that /internal/sweep:
//   - Accepts a valid service-role JWT (200)
//   - Rejects a valid non-service JWT (403) — the service claim PIN
//   - Rejects an unauthenticated request (401)
//   - Rejects an invalid/malformed token (401)
func TestInternalSweepServiceClaimPin(t *testing.T) {
	signingKey := testSigningKey(t)

	dir := t.TempDir()
	store, err := state.NewSQLite(filepath.Join(dir, "sweep-test.db"))
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := &Config{
		Bridge: BridgeConfig{
			ExternalURL: "https://a2a.test.example.com",
		},
		Auth: AuthConfig{
			Scheme: "none", // external auth is "none" — internal must still be protected
		},
		Projects: []ProjectConfig{
			{Slug: "proj", ExposedAgents: []string{"agent-1"}},
		},
		Timeouts: TimeoutConfig{
			SendMessage: 120 * time.Second,
		},
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := New(store, nil, nil, cfg, nil, log)

	executor := NewScionExecutor(b, log)
	routeAuth := RouteKeyAuthenticator()
	innerStore := taskstore.NewInMemory(&taskstore.InMemoryStoreConfig{
		Authenticator: routeAuth,
	})
	scopedStore := NewScopedTaskStore(innerStore)
	sdkRequestHandler := a2asrv.NewHandler(
		executor,
		a2asrv.WithLogger(log),
		a2asrv.WithCapabilityChecks(&a2a.AgentCapabilities{
			Streaming:         true,
			PushNotifications: false,
		}),
		a2asrv.WithTaskStore(scopedStore),
	)
	b.SetSDKRequestHandler(sdkRequestHandler)
	sdkJSONRPCHandler := a2asrv.NewJSONRPCHandler(sdkRequestHandler)

	srv := NewServer(b, cfg, nil, log, sdkJSONRPCHandler)
	srv.SetJWTValidator(NewJWTValidator(signingKey))

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	t.Run("service token accepted", func(t *testing.T) {
		claims := validClaims()
		claims.Role = "service"
		claims.UserID = "hub-scheduler"
		claims.Email = "hub-scheduler@system"
		token := mintTestJWT(t, signingKey, claims)

		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/internal/sweep", nil)
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			t.Errorf("service token: status = %d, want 200", resp.StatusCode)
		}
	})

	t.Run("admin token rejected (403)", func(t *testing.T) {
		claims := validClaims()
		claims.Role = "admin"
		token := mintTestJWT(t, signingKey, claims)

		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/internal/sweep", nil)
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("admin token: status = %d, want 403", resp.StatusCode)
		}
	})

	t.Run("user token rejected (403)", func(t *testing.T) {
		claims := validClaims()
		claims.Role = "user"
		token := mintTestJWT(t, signingKey, claims)

		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/internal/sweep", nil)
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("user token: status = %d, want 403", resp.StatusCode)
		}
	})

	t.Run("no token rejected (401)", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/internal/sweep", nil)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("no token: status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("invalid token rejected (401)", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/internal/sweep", nil)
		req.Header.Set("Authorization", "Bearer invalid-token-here")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("invalid token: status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("wrong signing key rejected (401)", func(t *testing.T) {
		wrongKey := testSigningKey(t)
		claims := validClaims()
		claims.Role = "service"
		token := mintTestJWT(t, wrongKey, claims)

		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/internal/sweep", nil)
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("wrong key: status = %d, want 401", resp.StatusCode)
		}
	})
}

// TestInternalSweepWithoutValidator verifies that /internal/sweep returns 503
// when no JWT validator is configured (e.g., in development mode).
func TestInternalSweepWithoutValidator(t *testing.T) {
	dir := t.TempDir()
	store, err := state.NewSQLite(filepath.Join(dir, "sweep-noval-test.db"))
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := &Config{
		Bridge: BridgeConfig{
			ExternalURL: "https://a2a.test.example.com",
		},
		Auth: AuthConfig{
			Scheme: "none",
		},
		Timeouts: TimeoutConfig{
			SendMessage: 120 * time.Second,
		},
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := New(store, nil, nil, cfg, nil, log)

	executor := NewScionExecutor(b, log)
	routeAuth := RouteKeyAuthenticator()
	innerStore := taskstore.NewInMemory(&taskstore.InMemoryStoreConfig{
		Authenticator: routeAuth,
	})
	scopedStore := NewScopedTaskStore(innerStore)
	sdkRequestHandler := a2asrv.NewHandler(
		executor,
		a2asrv.WithLogger(log),
		a2asrv.WithCapabilityChecks(&a2a.AgentCapabilities{
			Streaming:         true,
			PushNotifications: false,
		}),
		a2asrv.WithTaskStore(scopedStore),
	)
	b.SetSDKRequestHandler(sdkRequestHandler)
	sdkJSONRPCHandler := a2asrv.NewJSONRPCHandler(sdkRequestHandler)

	// Deliberately NOT calling SetJWTValidator — should return 503.
	srv := NewServer(b, cfg, nil, log, sdkJSONRPCHandler)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/internal/sweep", nil)
	req.Header.Set("Authorization", "Bearer some-token")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("without validator: status = %d, want 503", resp.StatusCode)
	}
}

// TestHealthEndpointsRemainUnauthenticated verifies that /healthz and /readyz
// remain accessible without authentication even when auth is configured.
func TestHealthEndpointsRemainUnauthenticated(t *testing.T) {
	_, ts, _ := newTestServer(t) // uses apiKey auth scheme

	for _, path := range []string{"/healthz", "/readyz"} {
		t.Run(path, func(t *testing.T) {
			resp, err := http.Get(ts.URL + path)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != http.StatusOK {
				t.Errorf("GET %s without auth: status = %d, want 200", path, resp.StatusCode)
			}
		})
	}
}

// TestMetricsEndpointRequiresAuthentication verifies that /metrics enforces
// the configured authentication scheme: unauthenticated and invalid-credential
// requests are refused with 401, while valid credentials succeed.
func TestMetricsEndpointRequiresAuthentication(t *testing.T) {
	t.Run("apiKey/unauthenticated_refused", func(t *testing.T) {
		_, ts, _ := newTestServer(t) // uses apiKey auth scheme ("test-api-key")

		resp, err := http.Get(ts.URL + "/metrics")
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET /metrics without auth: status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("apiKey/invalid_key_refused", func(t *testing.T) {
		_, ts, _ := newTestServer(t)

		req, err := http.NewRequest(http.MethodGet, ts.URL+"/metrics", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("X-API-Key", "wrong-key")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET /metrics with wrong key: status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("apiKey/valid_key_succeeds", func(t *testing.T) {
		_, ts, _ := newTestServer(t)

		req, err := http.NewRequest(http.MethodGet, ts.URL+"/metrics", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("X-API-Key", "test-api-key")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET /metrics with valid key: status = %d, want 200", resp.StatusCode)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if !bytes.Contains(body, []byte("# HELP ")) {
			t.Errorf("GET /metrics response does not look like Prometheus exposition format: %q", string(body[:min(len(body), 200)]))
		}
	})

	t.Run("apiKey/head_requires_auth", func(t *testing.T) {
		_, ts, _ := newTestServer(t)

		req, err := http.NewRequest(http.MethodHead, ts.URL+"/metrics", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("HEAD /metrics without auth: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("HEAD /metrics without auth: status = %d, want 401", resp.StatusCode)
		}

		req2, err := http.NewRequest(http.MethodHead, ts.URL+"/metrics", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req2.Header.Set("X-API-Key", "test-api-key")
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatalf("HEAD /metrics with valid key: %v", err)
		}
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusOK {
			t.Errorf("HEAD /metrics with valid key: status = %d, want 200", resp2.StatusCode)
		}
	})

	t.Run("bearer/unauthenticated_refused_and_valid_succeeds", func(t *testing.T) {
		dir := t.TempDir()
		store, err := state.NewSQLite(filepath.Join(dir, "test.db"))
		if err != nil {
			t.Fatalf("state.New: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })

		cfg := &Config{
			Bridge: BridgeConfig{ExternalURL: "https://a2a.test.example.com"},
			Auth:   AuthConfig{Scheme: "bearer", APIKey: "scrape-token"},
		}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		b := New(store, nil, nil, cfg, nil, log)
		srv := NewServer(b, cfg, nil, log, testHandler())
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)

		resp, err := http.Get(ts.URL + "/metrics")
		if err != nil {
			t.Fatalf("GET /metrics without auth: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET /metrics without auth: status = %d, want 401", resp.StatusCode)
		}

		req, err := http.NewRequest(http.MethodGet, ts.URL+"/metrics", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer scrape-token")

		resp2, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /metrics with bearer: %v", err)
		}
		defer func() { _ = resp2.Body.Close() }()
		if resp2.StatusCode != http.StatusOK {
			t.Errorf("GET /metrics with valid bearer: status = %d, want 200", resp2.StatusCode)
		}
		body, err := io.ReadAll(resp2.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if !bytes.Contains(body, []byte("# HELP ")) {
			t.Errorf("GET /metrics response does not look like Prometheus exposition format: %q", string(body[:min(len(body), 200)]))
		}
	})

	t.Run("federation/fails_closed", func(t *testing.T) {
		hubContacted := false
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hubContacted = true
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(hub.Close)

		newFedServer := func(t *testing.T, withSnapshot bool) *httptest.Server {
			t.Helper()
			dir := t.TempDir()
			store, err := state.NewSQLite(filepath.Join(dir, "test.db"))
			if err != nil {
				t.Fatalf("state.New: %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })

			cfg := &Config{
				Bridge: BridgeConfig{ExternalURL: "https://a2a.test.example.com"},
				Hub:    HubConfig{Endpoint: hub.URL, User: "admin@test"},
				Auth:   AuthConfig{Scheme: "federation"},
			}
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			b := New(store, nil, nil, cfg, nil, log)
			srv := NewServer(b, cfg, nil, log, testHandler())
			if withSnapshot {
				srv.SetSnapshot(NewSnapshotHolder(BuildSnapshot(*cfg)))
			}
			ts := httptest.NewServer(srv.Handler())
			t.Cleanup(ts.Close)
			return ts
		}

		// Minimal JWT-shaped tokens for federation fail-closed coverage.
		const unsignedAgentToken = "a.eyJzdWIiOiJhZ2VudC0xIn0.c"
		const unsignedUserToken = "a.eyJzdWIiOiJ1c2VyLTEiLCJlbWFpbCI6InVzZXJAZXhhbXBsZS5jb20ifQ.c"
		const wantBody = "forbidden: metrics endpoint is not available under federation authentication\n"

		for _, withSnapshot := range []bool{false, true} {
			mode := "static"
			if withSnapshot {
				mode = "snapshot"
			}
			ts := newFedServer(t, withSnapshot)

			cases := []struct {
				name   string
				method string
				bearer string
			}{
				{name: "no_token", method: http.MethodGet, bearer: ""},
				{name: "unsigned_agent_token_get", method: http.MethodGet, bearer: unsignedAgentToken},
				{name: "unsigned_agent_token_head", method: http.MethodHead, bearer: unsignedAgentToken},
				{name: "unsigned_user_token_get", method: http.MethodGet, bearer: unsignedUserToken},
			}
			for _, tc := range cases {
				t.Run(mode+"/"+tc.name, func(t *testing.T) {
					req, err := http.NewRequest(tc.method, ts.URL+"/metrics", nil)
					if err != nil {
						t.Fatalf("new request: %v", err)
					}
					if tc.bearer != "" {
						req.Header.Set("Authorization", "Bearer "+tc.bearer)
					}
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatalf("%s /metrics: %v", tc.method, err)
					}
					defer func() { _ = resp.Body.Close() }()

					if resp.StatusCode != http.StatusForbidden {
						t.Errorf("%s /metrics: status = %d, want 403", tc.method, resp.StatusCode)
					}
					if tc.method == http.MethodGet {
						body, err := io.ReadAll(resp.Body)
						if err != nil {
							t.Fatalf("read body: %v", err)
						}
						if string(body) != wantBody {
							t.Errorf("GET /metrics body = %q, want %q", string(body), wantBody)
						}
						if bytes.Contains(body, []byte("# HELP ")) {
							t.Errorf("GET /metrics leaked Prometheus output under federation")
						}
					}
				})
			}
		}

		if hubContacted {
			t.Errorf("Hub was contacted during federation /metrics requests; expected local fail-closed rejection")
		}
	})

	t.Run("none/unauthenticated_succeeds", func(t *testing.T) {
		dir := t.TempDir()
		store, err := state.NewSQLite(filepath.Join(dir, "test.db"))
		if err != nil {
			t.Fatalf("state.New: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })

		cfg := &Config{
			Bridge: BridgeConfig{ExternalURL: "https://a2a.test.example.com"},
			Auth:   AuthConfig{Scheme: "none"},
		}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		b := New(store, nil, nil, cfg, nil, log)
		srv := NewServer(b, cfg, nil, log, testHandler())
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)

		resp, err := http.Get(ts.URL + "/metrics")
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET /metrics with scheme=none: status = %d, want 200", resp.StatusCode)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if !bytes.Contains(body, []byte("# HELP ")) {
			t.Errorf("GET /metrics response does not look like Prometheus exposition format: %q", string(body[:min(len(body), 200)]))
		}
	})

	t.Run("snapshot_rate_limit_applies_to_metrics", func(t *testing.T) {
		dir := t.TempDir()
		store, err := state.NewSQLite(filepath.Join(dir, "test.db"))
		if err != nil {
			t.Fatalf("state.New: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })

		cfg := &Config{
			Bridge: BridgeConfig{ExternalURL: "https://a2a.test.example.com"},
			Auth:   AuthConfig{Scheme: "apiKey", APIKey: "test-api-key"},
			RateLimit: RateLimitConfig{
				Enabled:        true,
				RequestsPerSec: 0.01,
				Burst:          1,
			},
		}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		b := New(store, nil, nil, cfg, nil, log)
		srv := NewServer(b, cfg, nil, log, testHandler())
		srv.SetSnapshot(NewSnapshotHolder(BuildSnapshot(*cfg)))
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)

		// First request consumes the single burst token (returns 401 from auth).
		resp1, err := http.Get(ts.URL + "/metrics")
		if err != nil {
			t.Fatalf("first GET /metrics: %v", err)
		}
		_ = resp1.Body.Close()
		if resp1.StatusCode != http.StatusUnauthorized {
			t.Errorf("first GET /metrics: status = %d, want 401", resp1.StatusCode)
		}

		// Second request from the same IP is rate-limited before auth.
		resp2, err := http.Get(ts.URL + "/metrics")
		if err != nil {
			t.Fatalf("second GET /metrics: %v", err)
		}
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusTooManyRequests {
			t.Errorf("second GET /metrics: status = %d, want 429", resp2.StatusCode)
		}

		// /healthz remains exempt from rate limiting.
		resp3, err := http.Get(ts.URL + "/healthz")
		if err != nil {
			t.Fatalf("GET /healthz: %v", err)
		}
		_ = resp3.Body.Close()
		if resp3.StatusCode != http.StatusOK {
			t.Errorf("GET /healthz after rate limit: status = %d, want 200", resp3.StatusCode)
		}
	})
}
