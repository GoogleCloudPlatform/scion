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
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpclientauth"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeMCPAuthBrokerClient struct {
	mu                 sync.Mutex
	receipts           map[string]*mcpauth.BrokerAttemptReceipt
	bindings           map[string]mcpauth.BrokerBinding
	links              map[string]*mcpauth.AuthorizationLinkResponse
	cancelCalled       map[string]int
	cancelBindings     map[string][]mcpauth.BrokerBinding
	startCalls         int
	startErr           error
	beforeStartHook    func(req mcpauth.BrokerStartRequest)
	startHook          func(f *fakeMCPAuthBrokerClient, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error)
	checkErr           error
	enforceExclusivity bool
	callbackPort       int
}

func newFakeMCPAuthBrokerClient() *fakeMCPAuthBrokerClient {
	return &fakeMCPAuthBrokerClient{
		receipts:       make(map[string]*mcpauth.BrokerAttemptReceipt),
		bindings:       make(map[string]mcpauth.BrokerBinding),
		links:          make(map[string]*mcpauth.AuthorizationLinkResponse),
		cancelCalled:   make(map[string]int),
		cancelBindings: make(map[string][]mcpauth.BrokerBinding),
	}
}

func fakeBindingMatches(pinned, incoming mcpauth.BrokerBinding) bool {
	if incoming.ContainerID != "" {
		if pinned.ContainerID != incoming.ContainerID {
			return false
		}
	} else if incoming.AgentRunID == "" && incoming.AgentID == "" {
		return false
	}
	return pinned.AgentRunID == incoming.AgentRunID &&
		pinned.AgentGeneration == incoming.AgentGeneration &&
		pinned.ConfigSHA256 == incoming.ConfigSHA256 &&
		pinned.ProcessNonce == incoming.ProcessNonce
}

func (f *fakeMCPAuthBrokerClient) startLocked(req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	// Idempotent by AttemptID.
	if existing, ok := f.receipts[req.Binding.AttemptID]; ok {
		if pinned, pok := f.bindings[req.Binding.AttemptID]; pok && !fakeBindingMatches(pinned, req.Binding) {
			return nil, &mcpauth.BrokerError{StatusCode: http.StatusConflict, ErrorCode: mcpauth.ErrConfigurationMismatch, Message: "binding mismatch"}
		}
		cp := *existing
		return &cp, nil
	}
	resolvedCID := req.Binding.ContainerID
	if resolvedCID == "" {
		resolvedCID = "docker-cid-" + req.Binding.AgentRunID
	}
	if f.enforceExclusivity {
		for id, r := range f.receipts {
			if id == req.Binding.AttemptID || r.State.IsTerminal() {
				continue
			}
			if b, ok := f.bindings[id]; ok && b.ContainerID == resolvedCID && b.ServerName == req.Binding.ServerName {
				return nil, &mcpauth.BrokerError{StatusCode: http.StatusConflict, ErrorCode: mcpauth.ErrBusy, Message: "another attempt active"}
			}
		}
	}
	st := mcpauth.StateAwaitingAuthorization
	if req.Mode == mcpauth.ModeCheck {
		st = mcpauth.StateChecking
	}
	pinned := req.Binding
	pinned.ContainerID = resolvedCID
	f.bindings[req.Binding.AttemptID] = pinned
	cbPort := f.callbackPort
	if cbPort == 0 {
		cbPort = 18541
	}
	r := &mcpauth.BrokerAttemptReceipt{
		AttemptID:    req.Binding.AttemptID,
		ProcessNonce: req.Binding.ProcessNonce,
		ContainerID:  resolvedCID,
		State:        st,
		EventSeq:     1,
		CallbackPort: cbPort,
		URLAvailable: st == mcpauth.StateAwaitingAuthorization,
		ExpiresAt:    req.Deadline,
	}
	f.receipts[req.Binding.AttemptID] = r
	if st == mcpauth.StateAwaitingAuthorization {
		f.links[req.Binding.AttemptID] = &mcpauth.AuthorizationLinkResponse{
			URL:            "https://auth.fixture.test/auth/authorize?response_type=code&client_id=scion-mcp-auth-test&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&scope=probe%3Aread&state=secret_oauth_state_123",
			ExpiresAt:      req.Deadline,
			RequestedScope: "probe:read",
			AuthHost:       "auth.fixture.test",
		}
	}
	cp := *r
	return &cp, nil
}

func (f *fakeMCPAuthBrokerClient) StartMCPAuthAttempt(_ context.Context, _, _, _ string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	f.mu.Lock()
	before := f.beforeStartHook
	f.mu.Unlock()
	if before != nil {
		before(req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalls++
	if f.startHook != nil {
		return f.startHook(f, req)
	}
	if f.startErr != nil {
		return nil, f.startErr
	}
	return f.startLocked(req)
}

func (f *fakeMCPAuthBrokerClient) GetMCPAuthAttempt(_ context.Context, _, _, _, attemptID string, binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.receipts[attemptID]
	if !ok {
		return nil, &mcpauth.BrokerError{StatusCode: http.StatusGone, ErrorCode: mcpauth.ErrSessionLost, Message: "lost"}
	}
	if pinned, ok := f.bindings[attemptID]; ok && !fakeBindingMatches(pinned, binding) {
		return nil, &mcpauth.BrokerError{StatusCode: http.StatusConflict, ErrorCode: mcpauth.ErrPlacementChanged, Message: "placement mismatch"}
	}
	cp := *r
	return &cp, nil
}

func (f *fakeMCPAuthBrokerClient) GetMCPAuthAuthorizationLink(_ context.Context, _, _, _, attemptID string, req mcpauth.BrokerAuthLinkRequest) (*mcpauth.AuthorizationLinkResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pinned, ok := f.bindings[attemptID]; ok && !fakeBindingMatches(pinned, req.Binding) {
		return nil, &mcpauth.BrokerError{StatusCode: http.StatusConflict, ErrorCode: mcpauth.ErrPlacementChanged, Message: "placement mismatch"}
	}
	l, ok := f.links[attemptID]
	if !ok {
		return nil, &mcpauth.BrokerError{StatusCode: http.StatusConflict, ErrorCode: mcpauth.ErrBusy, Message: "unavailable"}
	}
	cp := *l
	return &cp, nil
}

func (f *fakeMCPAuthBrokerClient) CheckMCPAuthAttempt(_ context.Context, _, _, _, attemptID string, req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.checkErr != nil {
		return nil, f.checkErr
	}
	r, ok := f.receipts[attemptID]
	if !ok {
		return nil, &mcpauth.BrokerError{StatusCode: http.StatusGone, ErrorCode: mcpauth.ErrSessionLost, Message: "lost"}
	}
	if pinned, ok := f.bindings[attemptID]; ok && !fakeBindingMatches(pinned, req.Binding) {
		return nil, &mcpauth.BrokerError{StatusCode: http.StatusConflict, ErrorCode: mcpauth.ErrPlacementChanged, Message: "placement mismatch"}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	r.State = mcpauth.StateReady
	r.EventSeq++
	r.VerifiedAt = &now
	cp := *r
	return &cp, nil
}

func (f *fakeMCPAuthBrokerClient) CancelMCPAuthAttempt(_ context.Context, _, _, _, attemptID string, req mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelCalled[attemptID]++
	f.cancelBindings[attemptID] = append(f.cancelBindings[attemptID], req.Binding)
	r, ok := f.receipts[attemptID]
	if !ok {
		return nil, &mcpauth.BrokerError{StatusCode: http.StatusGone, ErrorCode: mcpauth.ErrSessionLost, Message: "lost"}
	}
	if pinned, pok := f.bindings[attemptID]; pok && !fakeBindingMatches(pinned, req.Binding) {
		return nil, &mcpauth.BrokerError{StatusCode: http.StatusConflict, ErrorCode: mcpauth.ErrPlacementChanged, Message: "placement mismatch"}
	}
	if !r.State.IsTerminal() {
		ec := mcpauth.ErrCancelled
		r.State = mcpauth.StateCancelled
		r.ErrorCode = &ec
		r.EventSeq++
	}
	delete(f.links, attemptID)
	cp := *r
	return &cp, nil
}

func doMCPAuthRequest(t *testing.T, srv *Server, method, path string, body any, ident Identity, cred CredentialContext, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	ctx := req.Context()
	if ident != nil {
		ctx = contextWithIdentity(ctx, ident)
		ctx = contextWithCredentialContext(ctx, cred)
	}
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	route, ok := ResolveAgentSubRoute(method, req.URL.Path)
	require.True(t, ok, "route %s %s must match agentSubRouteTable", method, path)
	srv.handleMCPAuthRoutes(rec, req, route)
	return rec
}

func assertMCPAuthUsersOnlyRefusal(t *testing.T, rec *httptest.ResponseRecorder, label string) {
	t.Helper()
	assert.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", label, rec.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp), "%s: %s", label, rec.Body.String())
	assert.Equal(t, ErrCodeUsersOnly, errResp.Error.Code, "%s: %s", label, rec.Body.String())
}

func TestMCPAuth_EndToEndAndAuthz(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	brokerClient := newFakeMCPAuthBrokerClient()
	srv.SetMCPAuthBrokerClient(brokerClient)

	// Create creator (member), another admin user, project, broker, and agent.
	creator := &store.User{
		ID:          api.NewUUID(),
		Email:       "creator@mcp-auth.test",
		DisplayName: "Creator",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, creator))

	otherAdmin := &store.User{
		ID:          api.NewUUID(),
		Email:       "admin@mcp-auth.test",
		DisplayName: "Other Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, otherAdmin))

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "MCP Auth Project",
		Slug: "mcp-auth-proj",
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	grantProjectAccessOnly(t, s, creator.ID, proj.ID)

	broker := &store.RuntimeBroker{
		ID:       api.NewUUID(),
		Name:     "broker-mcp-auth",
		Slug:     "broker-mcp-auth",
		Endpoint: "http://127.0.0.1:19999",
		Status:   store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	ag := &store.Agent{
		ID:              api.NewUUID(),
		Name:            "claude-probe",
		Slug:            "claude-probe",
		ProjectID:       proj.ID,
		OwnerID:         creator.ID,
		CreatedBy:       creator.ID,
		Runtime:         "docker",
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		RunID:           "run-1",
		Generation:      1,
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
			InlineConfig: &api.ScionConfig{
				MCPServers: map[string]api.MCPServerConfig{
					"auth-probe": {
						Transport: api.MCPTransportStreamableHTTP,
						URL:       "https://fixture.test/mcp",
					},
				},
			},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	_, err := s.SetAgentRunID(ctx, ag.ID, ag.RunID, nil)
	require.NoError(t, err)

	creatorIdent := NewAuthenticatedUser(creator.ID, creator.Email, creator.DisplayName, creator.Role, string(ClientTypeWeb))
	creatorCred := CredentialContext{Kind: CredentialKindInteractive, Type: creatorIdent.Type()}
	creatorUATCred := CredentialContext{Kind: CredentialKindUAT, Type: creatorIdent.Type()}
	adminIdent := NewAuthenticatedUser(otherAdmin.ID, otherAdmin.Email, otherAdmin.DisplayName, otherAdmin.Role, string(ClientTypeWeb))
	adminCred := CredentialContext{Kind: CredentialKindInteractive, Type: adminIdent.Type()}
	agentIdent := &storedAgentIdentity{agent: ag}

	basePath := "/api/v1/agents/" + ag.ID + "/mcp-auth/attempts"
	reqID := uuid.NewString()

	// 1. Experiment flag default-off -> 404.
	rec := doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  reqID,
		"mode":        "login",
	}, creatorIdent, creatorCred, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Enable hub.mcp_client_auth.
	setExperimentOverrides(t, srv, map[string]bool{experiments.MCPClientAuth: true})

	// 2. Agent bearer token and user bearer token (UAT) refused (403).
	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  reqID,
	}, agentIdent, CredentialContext{}, nil)
	assertMCPAuthUsersOnlyRefusal(t, rec, "agent POST /attempts")

	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  reqID,
	}, creatorIdent, creatorUATCred, nil)
	requireSessionOnlyRefusal(t, rec, authzop.ReasonInteractiveState, "UAT POST /attempts")

	// 3. Cross-site CSRF mutation refused (403).
	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  reqID,
	}, creatorIdent, creatorCred, map[string]string{"Sec-Fetch-Site": "cross-site"})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 4. Other admin (not agent creator) gets nondisclosing 404.
	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, adminIdent, adminCred, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 5. Creator starts login attempt -> 201 Created, sanitized response.
	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  reqID,
		"mode":        "login",
	}, creatorIdent, creatorCred, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "secret_oauth_state_123")
	var attempt mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, attempt.State)
	assert.Equal(t, int64(2), attempt.Version)

	// Verify the broker-resolved live container ID was recorded on the persisted row.
	storedAttempt, err := s.GetMCPAuthAttempt(ctx, attempt.ID)
	require.NoError(t, err)
	assert.Equal(t, "docker-cid-run-1", storedAttempt.ContainerID)

	// 6. Idempotent retry with same request_id + same params returns original.
	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  reqID,
		"mode":        "login",
	}, creatorIdent, creatorCred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var replay mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &replay))
	assert.Equal(t, attempt.ID, replay.ID)

	// 7. Same request_id with changed mode -> 409 Conflict.
	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  reqID,
		"mode":        "check",
	}, creatorIdent, creatorCred, nil)
	assert.Equal(t, http.StatusConflict, rec.Code)

	// 8. Different request_id while active -> 409 busy.
	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
		"mode":        "login",
	}, creatorIdent, creatorCred, nil)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.NotContains(t, rec.Body.String(), attempt.ID)

	// 9. Authorization link fetch returns URL with Cache-Control: no-store & Referrer-Policy: no-referrer.
	linkPath := basePath + "/" + attempt.ID + "/authorization-link"
	attemptPath := basePath + "/" + attempt.ID
	checkPath := attemptPath + "/check"
	cancelPath := attemptPath + "/cancel"

	// User bearer token (UAT) and agent token are refused on all per-attempt routes
	// while the attempt is active (ensuring neither reads, link fetches, checks, nor
	// cancellations bypass the browser-session-only gate).
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"GET /attempts/{attemptId}", http.MethodGet, attemptPath, nil},
		{"POST /authorization-link", http.MethodPost, linkPath, map[string]any{"expected_version": attempt.Version}},
		{"POST /check", http.MethodPost, checkPath, map[string]any{"expected_version": attempt.Version}},
		{"POST /cancel", http.MethodPost, cancelPath, map[string]any{"expected_version": attempt.Version}},
	} {
		rec = doMCPAuthRequest(t, srv, tc.method, tc.path, tc.body, creatorIdent, creatorUATCred, nil)
		requireSessionOnlyRefusal(t, rec, authzop.ReasonInteractiveState, "UAT "+tc.name)
		assert.NotContains(t, rec.Body.String(), "secret_oauth_state_123")

		rec = doMCPAuthRequest(t, srv, tc.method, tc.path, tc.body, agentIdent, CredentialContext{}, nil)
		assertMCPAuthUsersOnlyRefusal(t, rec, "agent "+tc.name)
		assert.NotContains(t, rec.Body.String(), "secret_oauth_state_123")
	}

	rec = doMCPAuthRequest(t, srv, http.MethodPost, linkPath, map[string]any{
		"expected_version": attempt.Version,
	}, creatorIdent, creatorCred, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
	var linkResp mcpauth.AuthorizationLinkResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &linkResp))
	assert.Contains(t, linkResp.URL, "secret_oauth_state_123")

	// Other admin gets nondisclosing 404 on authorization-link and GET.
	rec = doMCPAuthRequest(t, srv, http.MethodPost, linkPath, map[string]any{"expected_version": attempt.Version}, adminIdent, adminCred, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = doMCPAuthRequest(t, srv, http.MethodGet, basePath+"/"+attempt.ID, nil, adminIdent, adminCred, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 10. Simulate broker moving to authorized, then creator polls GET and triggers Check -> ready.
	brokerClient.mu.Lock()
	brokerClient.receipts[attempt.ID].State = mcpauth.StateAuthorized
	brokerClient.receipts[attempt.ID].EventSeq++
	delete(brokerClient.links, attempt.ID)
	brokerClient.mu.Unlock()

	rec = doMCPAuthRequest(t, srv, http.MethodGet, basePath+"/"+attempt.ID, nil, creatorIdent, creatorCred, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	assert.Equal(t, mcpauth.StateAuthorized, attempt.State)
	assert.True(t, attempt.CanCheck)

	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath+"/"+attempt.ID+"/check", map[string]any{
		"expected_version": attempt.Version,
	}, creatorIdent, creatorCred, nil)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	assert.Equal(t, mcpauth.StateReady, attempt.State)
	assert.NotNil(t, attempt.VerifiedAt)

	// 11. Cancel after ready returns ready without rewriting it.
	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath+"/"+attempt.ID+"/cancel", map[string]any{
		"expected_version": attempt.Version,
	}, creatorIdent, creatorCred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var afterCancel mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterCancel))
	assert.Equal(t, mcpauth.StateReady, afterCancel.State)
}

func TestMCPAuth_PlacementChangeAtSameGenerationInvalidatesAttempt(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	brokerClient := newFakeMCPAuthBrokerClient()
	srv.SetMCPAuthBrokerClient(brokerClient)
	setExperimentOverrides(t, srv, map[string]bool{experiments.MCPClientAuth: true})

	creator := &store.User{ID: api.NewUUID(), Email: "c2@mcp-auth.test", DisplayName: "C2", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, s.CreateUser(ctx, creator))
	proj := &store.Project{ID: api.NewUUID(), Name: "P2", Slug: "p2-mcp"}
	require.NoError(t, s.CreateProject(ctx, proj))
	grantProjectAccessOnly(t, s, creator.ID, proj.ID)
	broker := &store.RuntimeBroker{ID: api.NewUUID(), Name: "b2", Slug: "b2", Endpoint: "http://127.0.0.1:19998", Status: store.BrokerStatusOnline}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	ag := &store.Agent{
		ID:              api.NewUUID(),
		Name:            "claude-restart",
		Slug:            "claude-restart",
		ProjectID:       proj.ID,
		OwnerID:         creator.ID,
		CreatedBy:       creator.ID,
		Runtime:         "docker",
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		RunID:           "run-old",
		Generation:      1,
		AppliedConfig: &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				MCPServers: map[string]api.MCPServerConfig{
					"auth-probe": {Transport: api.MCPTransportStreamableHTTP, URL: "https://fixture.test/mcp"},
				},
			},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	_, err := s.SetAgentRunID(ctx, ag.ID, ag.RunID, nil)
	require.NoError(t, err)

	ident := NewAuthenticatedUser(creator.ID, creator.Email, creator.DisplayName, creator.Role, string(ClientTypeWeb))
	cred := CredentialContext{Kind: CredentialKindInteractive, Type: ident.Type()}
	basePath := "/api/v1/agents/" + ag.ID + "/mcp-auth/attempts"

	rec := doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, ident, cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var attempt mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))

	// Ordinary restart: Generation stays 1, RunID changes.
	_, err = s.SetAgentRunID(ctx, ag.ID, "run-new", nil)
	require.NoError(t, err)

	// Polling GET must invalidate with placement_changed.
	rec = doMCPAuthRequest(t, srv, http.MethodGet, basePath+"/"+attempt.ID, nil, ident, cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var updated mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	assert.Equal(t, mcpauth.StateFailed, updated.State)
	require.NotNil(t, updated.ErrorCode)
	assert.Equal(t, mcpauth.ErrPlacementChanged, *updated.ErrorCode)
}

func TestMCPAuth_CheckTransientBrokerErrorRollsBackToAuthorized(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	brokerClient := newFakeMCPAuthBrokerClient()
	srv.SetMCPAuthBrokerClient(brokerClient)
	setExperimentOverrides(t, srv, map[string]bool{experiments.MCPClientAuth: true})

	creator := &store.User{ID: api.NewUUID(), Email: "c3@mcp-auth.test", DisplayName: "C3", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, s.CreateUser(ctx, creator))
	proj := &store.Project{ID: api.NewUUID(), Name: "P3", Slug: "p3-mcp"}
	require.NoError(t, s.CreateProject(ctx, proj))
	grantProjectAccessOnly(t, s, creator.ID, proj.ID)
	broker := &store.RuntimeBroker{ID: api.NewUUID(), Name: "b3", Slug: "b3", Endpoint: "http://127.0.0.1:19997", Status: store.BrokerStatusOnline}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	ag := &store.Agent{
		ID:              api.NewUUID(),
		Name:            "claude-check-retry",
		Slug:            "claude-check-retry",
		ProjectID:       proj.ID,
		OwnerID:         creator.ID,
		CreatedBy:       creator.ID,
		Runtime:         "docker",
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		RunID:           "run-check-1",
		Generation:      1,
		AppliedConfig: &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				MCPServers: map[string]api.MCPServerConfig{
					"auth-probe": {Transport: api.MCPTransportStreamableHTTP, URL: "https://fixture.test/mcp"},
				},
			},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	_, err := s.SetAgentRunID(ctx, ag.ID, ag.RunID, nil)
	require.NoError(t, err)

	ident := NewAuthenticatedUser(creator.ID, creator.Email, creator.DisplayName, creator.Role, string(ClientTypeWeb))
	cred := CredentialContext{Kind: CredentialKindInteractive, Type: ident.Type()}
	basePath := "/api/v1/agents/" + ag.ID + "/mcp-auth/attempts"

	// Create attempt and advance broker to authorized.
	rec := doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, ident, cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var attempt mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))

	brokerClient.mu.Lock()
	brokerClient.receipts[attempt.ID].State = mcpauth.StateAuthorized
	brokerClient.receipts[attempt.ID].EventSeq++
	brokerClient.mu.Unlock()

	rec = doMCPAuthRequest(t, srv, http.MethodGet, basePath+"/"+attempt.ID, nil, ident, cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	require.Equal(t, mcpauth.StateAuthorized, attempt.State)

	// Simulate transient broker failure (503 / network timeout) during check.
	brokerClient.mu.Lock()
	brokerClient.checkErr = errors.New("broker HTTP 503 service unavailable")
	brokerClient.mu.Unlock()

	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath+"/"+attempt.ID+"/check", map[string]any{
		"expected_version": attempt.Version,
	}, ident, cred, nil)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	// Row must have rolled back to authorized (NOT wedged in checking).
	rec = doMCPAuthRequest(t, srv, http.MethodGet, basePath+"/"+attempt.ID, nil, ident, cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	assert.Equal(t, mcpauth.StateAuthorized, attempt.State)
	assert.True(t, attempt.CanCheck)

	// Clear transient error and retry check -> reaches ready.
	brokerClient.mu.Lock()
	brokerClient.checkErr = nil
	brokerClient.mu.Unlock()

	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath+"/"+attempt.ID+"/check", map[string]any{
		"expected_version": attempt.Version,
	}, ident, cred, nil)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	assert.Equal(t, mcpauth.StateReady, attempt.State)
	assert.NotNil(t, attempt.VerifiedAt)
}

type mcpAuthTestEnv struct {
	srv          *Server
	store        store.Store
	brokerClient *fakeMCPAuthBrokerClient
	creator      *store.User
	ident        UserIdentity
	cred         CredentialContext
	project      *store.Project
	broker       *store.RuntimeBroker
	agent        *store.Agent
	basePath     string
}

func setupMCPAuthTestEnv(t *testing.T, serverScope api.MCPScope) *mcpAuthTestEnv {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()
	brokerClient := newFakeMCPAuthBrokerClient()
	srv.SetMCPAuthBrokerClient(brokerClient)

	creator := &store.User{
		ID:          uuid.NewString(),
		Email:       "creator-" + uuid.NewString()[:8] + "@example.com",
		DisplayName: "Creator",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, creator))
	proj := &store.Project{ID: uuid.NewString(), Name: "P2 Proj", Slug: "p2-proj-" + uuid.NewString()[:6], OwnerID: creator.ID}
	require.NoError(t, s.CreateProject(ctx, proj))
	grantProjectAccessOnly(t, s, creator.ID, proj.ID)
	broker := &store.RuntimeBroker{ID: uuid.NewString(), Name: "b-p2", Slug: "b-p2-" + uuid.NewString()[:6], Endpoint: "http://127.0.0.1:19899", Status: store.BrokerStatusOnline}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	agent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "p2-agent-" + uuid.NewString()[:6],
		Name:            "P2 Agent",
		ProjectID:       proj.ID,
		CreatedBy:       creator.ID,
		OwnerID:         creator.ID,
		RuntimeBrokerID: broker.ID,
		Runtime:         "docker",
		RunID:           "run-p2-" + uuid.NewString()[:6],
		Generation:      1,
		Phase:           string(state.PhaseRunning),
		AppliedConfig: &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				MCPServers: map[string]api.MCPServerConfig{
					"auth-probe": {
						Transport: api.MCPTransportStreamableHTTP,
						URL:       "https://fixture.test/mcp",
						Scope:     serverScope,
					},
				},
			},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	_, err := s.SetAgentRunID(ctx, agent.ID, agent.RunID, nil)
	require.NoError(t, err)
	setExperimentOverrides(t, srv, map[string]bool{experiments.MCPClientAuth: true})

	ident := NewAuthenticatedUser(creator.ID, creator.Email, creator.DisplayName, creator.Role, string(ClientTypeWeb))
	return &mcpAuthTestEnv{
		srv:          srv,
		store:        s,
		brokerClient: brokerClient,
		creator:      creator,
		ident:        ident,
		cred:         CredentialContext{Kind: CredentialKindInteractive, Type: ident.Type()},
		project:      proj,
		broker:       broker,
		agent:        agent,
		basePath:     "/api/v1/agents/" + agent.ID + "/mcp-auth/attempts",
	}
}

func TestMCPAuth_LostStartResponseRetryAndCancelRecovery(t *testing.T) {
	// Subcase 1: First Start succeeds on broker but response is lost -> retry with
	// identical attempt UUID/nonce recovers the single live session cleanly.
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	env.brokerClient.enforceExclusivity = true
	var firstAttemptID, firstNonce string
	env.brokerClient.startHook = func(f *fakeMCPAuthBrokerClient, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
		if f.startCalls == 1 {
			firstAttemptID = req.Binding.AttemptID
			firstNonce = req.Binding.ProcessNonce
			_, err := f.startLocked(req)
			require.NoError(t, err)
			return nil, errors.New("connection reset by peer after broker start")
		}
		assert.Equal(t, firstAttemptID, req.Binding.AttemptID, "retry must reuse attempt UUID")
		assert.Equal(t, firstNonce, req.Binding.ProcessNonce, "retry must reuse process nonce")
		return f.startLocked(req)
	}

	rec := doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var recovered mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &recovered))
	assert.Equal(t, firstAttemptID, recovered.ID)
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, recovered.State)
	assert.Equal(t, 2, env.brokerClient.startCalls)
	assert.Len(t, env.brokerClient.receipts, 1, "must never mint a second broker process")

	// Subcase 2: Both initial Start and retry lose their response while broker
	// started the process -> Hub fails row with session_lost AND cancels broker
	// (with blanked provisional ContainerID) so follow-up Connect does NOT hit busy.
	env2 := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	env2.brokerClient.enforceExclusivity = true
	env2.brokerClient.startHook = func(f *fakeMCPAuthBrokerClient, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
		if f.startCalls <= 2 {
			_, _ = f.startLocked(req)
			return nil, errors.New("network timeout")
		}
		return f.startLocked(req)
	}

	rec = doMCPAuthRequest(t, env2.srv, http.MethodPost, env2.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env2.ident, env2.cred, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	// Broker session from the dropped start must have been cancelled with blank ContainerID.
	require.Len(t, env2.brokerClient.receipts, 1)
	for id, r := range env2.brokerClient.receipts {
		assert.Equal(t, mcpauth.StateCancelled, r.State)
		assert.Equal(t, 1, env2.brokerClient.cancelCalled[id])
		require.Len(t, env2.brokerClient.cancelBindings[id], 1)
		assert.Empty(t, env2.brokerClient.cancelBindings[id][0].ContainerID, "provisional token must be blanked on cancel")
	}

	// Follow-up Connect must succeed (not 409 busy).
	rec = doMCPAuthRequest(t, env2.srv, http.MethodPost, env2.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env2.ident, env2.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

func TestMCPAuth_ProvisionalPlacementTokenRecoveryOnGetAndCancel(t *testing.T) {
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	ctx := context.Background()

	// Seed a DB row whose Start receipt was never applied (ContainerID is still provisional "run:...").
	resolvedSrv, cfgErr := env.srv.mcpClientAuthArea().ResolveServerConfig(ctx, env.agent, "auth-probe")
	require.Nil(t, cfgErr)
	now := time.Now().UTC().Truncate(time.Microsecond)
	row, created, err := env.store.CreateMCPAuthAttempt(ctx, &store.MCPAuthAttempt{
		ID:              uuid.NewString(),
		ProjectID:       env.project.ID,
		AgentID:         env.agent.ID,
		OwnerUserID:     env.creator.ID,
		ServerName:      "auth-probe",
		Mode:            mcpauth.ModeLogin,
		BrokerID:        env.broker.ID,
		ContainerID:     mcpclientauth.AgentPlacementToken(env.agent),
		AgentGeneration: env.agent.Generation,
		ConfigSHA256:    resolvedSrv.ConfigSHA256,
		RequestID:       uuid.NewString(),
		ProcessNonce:    uuid.NewString(),
		State:           mcpauth.StateStarting,
		CallbackPort:    resolvedSrv.CallbackPort,
		CreatedAt:       now,
		ExpiresAt:       now.Add(mcpauth.AttemptTTL),
	})
	require.NoError(t, err)
	require.True(t, created)
	require.True(t, mcpclientauth.IsProvisionalPlacementToken(row.ContainerID))

	// Broker already started the live session pinned to the real Docker container ID.
	startBinding := env.srv.mcpClientAuthArea().BuildBinding(env.agent, row, resolvedSrv.ServerURL)
	require.Empty(t, startBinding.ContainerID)
	_, err = env.brokerClient.StartMCPAuthAttempt(ctx, env.broker.ID, env.broker.Endpoint, env.agent.Slug, mcpauth.BrokerStartRequest{
		Binding:  startBinding,
		Mode:     mcpauth.ModeLogin,
		Deadline: row.ExpiresAt,
	})
	require.NoError(t, err)

	// GET must blank the provisional token, reconcile the live receipt, and record the real container ID.
	rec := doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+row.ID, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, got.State)

	reloaded, err := env.store.GetMCPAuthAttempt(ctx, row.ID)
	require.NoError(t, err)
	assert.False(t, mcpclientauth.IsProvisionalPlacementToken(reloaded.ContainerID), "real container ID must be persisted after reconcile")

	// Also verify direct Cancel on a row that STILL has a provisional ContainerID reaches the broker.
	row2, _, err := env.store.CreateMCPAuthAttempt(ctx, &store.MCPAuthAttempt{
		ID:              uuid.NewString(),
		ProjectID:       env.project.ID,
		AgentID:         env.agent.ID,
		OwnerUserID:     env.creator.ID,
		ServerName:      "auth-probe",
		Mode:            mcpauth.ModeLogin,
		BrokerID:        env.broker.ID,
		ContainerID:     mcpclientauth.AgentPlacementToken(env.agent),
		AgentGeneration: env.agent.Generation,
		ConfigSHA256:    resolvedSrv.ConfigSHA256,
		RequestID:       uuid.NewString(),
		ProcessNonce:    uuid.NewString(),
		State:           mcpauth.StateStarting,
		CallbackPort:    resolvedSrv.CallbackPort,
		CreatedAt:       now,
		ExpiresAt:       now.Add(mcpauth.AttemptTTL),
	})
	require.NoError(t, err)
	startBinding2 := env.srv.mcpClientAuthArea().BuildBinding(env.agent, row2, resolvedSrv.ServerURL)
	_, err = env.brokerClient.StartMCPAuthAttempt(ctx, env.broker.ID, env.broker.Endpoint, env.agent.Slug, mcpauth.BrokerStartRequest{
		Binding:  startBinding2,
		Mode:     mcpauth.ModeLogin,
		Deadline: row2.ExpiresAt,
	})
	require.NoError(t, err)

	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath+"/"+row2.ID+"/cancel", map[string]any{
		"expected_version": row2.Version,
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, mcpauth.StateCancelled, env.brokerClient.receipts[row2.ID].State)
}

func TestMCPAuth_CheckRollbackThenBrokerReadyRecoversWithoutWedge(t *testing.T) {
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)

	rec := doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var attempt mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))

	// Invariant check: login-only state (awaiting_authorization) must NEVER jump directly to ready.
	env.brokerClient.mu.Lock()
	env.brokerClient.receipts[attempt.ID].State = mcpauth.StateReady
	env.brokerClient.receipts[attempt.ID].EventSeq++
	env.brokerClient.mu.Unlock()
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+attempt.ID, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, attempt.State, "login-only state must never jump to ready")

	// Advance broker to authorized and poll Hub to authorized.
	env.brokerClient.mu.Lock()
	env.brokerClient.receipts[attempt.ID].State = mcpauth.StateAuthorized
	env.brokerClient.receipts[attempt.ID].EventSeq++
	env.brokerClient.mu.Unlock()
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+attempt.ID, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	require.Equal(t, mcpauth.StateAuthorized, attempt.State)

	// Simulate TriggerCheck transport error AFTER broker accepted check and transitioned to ready.
	env.brokerClient.mu.Lock()
	env.brokerClient.checkErr = errors.New("response lost after broker check")
	env.brokerClient.mu.Unlock()

	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath+"/"+attempt.ID+"/check", map[string]any{
		"expected_version": attempt.Version,
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	// Broker completes check and reaches ready while Hub rolled back to authorized.
	verifiedAt := time.Now().UTC().Truncate(time.Microsecond)
	env.brokerClient.mu.Lock()
	env.brokerClient.checkErr = nil
	env.brokerClient.receipts[attempt.ID].State = mcpauth.StateReady
	env.brokerClient.receipts[attempt.ID].VerifiedAt = &verifiedAt
	env.brokerClient.receipts[attempt.ID].EventSeq++
	env.brokerClient.mu.Unlock()

	// Next poll MUST reconcile authorized -> ready without wedging.
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+attempt.ID, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	assert.Equal(t, mcpauth.StateReady, attempt.State)
	assert.NotNil(t, attempt.VerifiedAt)
}

func TestMCPAuth_PermissionRevocationAndAgentDeletionTerminateActiveAttempt(t *testing.T) {
	ctx := context.Background()

	// Case 1: Disabled user triggers immediate termination (failed/permission_revoked + broker cancel).
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	rec := doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var att1 mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att1))

	env.creator.Status = store.UserStatusSuspended
	require.NoError(t, env.store.UpdateUser(ctx, env.creator))

	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+att1.ID, nil, env.ident, env.cred, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	row1, err := env.store.GetMCPAuthAttempt(ctx, att1.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateFailed, row1.State)
	require.NotNil(t, row1.ErrorCode)
	assert.Equal(t, mcpauth.ErrPermissionRevoked, *row1.ErrorCode)
	assert.Equal(t, 1, env.brokerClient.cancelCalled[att1.ID])

	// Case 2: Unrelated user probing must NOT terminate the creator's active attempt,
	// whereas changing agent.CreatedBy + running sweep MUST terminate it with permission_revoked.
	env2 := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	otherUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "other-" + uuid.NewString()[:8] + "@example.com",
		DisplayName: "Other",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, env2.store.CreateUser(ctx, otherUser))
	otherIdent := NewAuthenticatedUser(otherUser.ID, otherUser.Email, otherUser.DisplayName, otherUser.Role, string(ClientTypeWeb))

	rec = doMCPAuthRequest(t, env2.srv, http.MethodPost, env2.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env2.ident, env2.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var att2 mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att2))

	// Other user gets 404 and does NOT terminate creator's attempt.
	rec = doMCPAuthRequest(t, env2.srv, http.MethodGet, env2.basePath+"/"+att2.ID, nil, otherIdent, env2.cred, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	row2, err := env2.store.GetMCPAuthAttempt(ctx, att2.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, row2.State)
	assert.Equal(t, 0, env2.brokerClient.cancelCalled[att2.ID])

	// Revoke creator's project role binding -> sweep terminates active attempt with permission_revoked.
	deletedRBs, err := env2.store.DeleteRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, env2.creator.ID)
	require.NoError(t, err)
	require.Greater(t, deletedRBs, 0)
	env2.srv.mcpClientAuthArea().ExpireAttemptsOnce(ctx)

	row2, err = env2.store.GetMCPAuthAttempt(ctx, att2.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateFailed, row2.State)
	require.NotNil(t, row2.ErrorCode)
	assert.Equal(t, mcpauth.ErrPermissionRevoked, *row2.ErrorCode)
	assert.Equal(t, 1, env2.brokerClient.cancelCalled[att2.ID])

	// Case 3: Agent deleted -> sweep terminates active attempt with placement_changed.
	env3 := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	rec = doMCPAuthRequest(t, env3.srv, http.MethodPost, env3.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env3.ident, env3.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var att3 mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att3))

	require.NoError(t, env3.store.DeleteAgent(ctx, env3.agent.ID))
	env3.srv.mcpClientAuthArea().ExpireAttemptsOnce(ctx)

	row3, err := env3.store.GetMCPAuthAttempt(ctx, att3.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateFailed, row3.State)
	require.NotNil(t, row3.ErrorCode)
	assert.Equal(t, mcpauth.ErrPlacementChanged, *row3.ErrorCode)
}

func TestMCPAuth_SweepLeavesValidMemberAttemptUntouched(t *testing.T) {
	ctx := context.Background()
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	require.Equal(t, store.UserRoleMember, env.creator.Role)

	rec := doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var attempt mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	require.Equal(t, mcpauth.StateAwaitingAuthorization, attempt.State)

	// Unchanged, valid awaiting_authorization attempt for a member-role creator
	// with only project access must survive the invalidation sweep untouched.
	beforeAwaiting, err := env.store.GetMCPAuthAttempt(ctx, attempt.ID)
	require.NoError(t, err)
	env.srv.mcpClientAuthArea().ExpireAttemptsOnce(ctx)

	afterAwaiting, err := env.store.GetMCPAuthAttempt(ctx, attempt.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, afterAwaiting.State)
	assert.Equal(t, beforeAwaiting.Version, afterAwaiting.Version)
	assert.Nil(t, afterAwaiting.ErrorCode)
	assert.Equal(t, 0, env.brokerClient.cancelCalled[attempt.ID])

	// Advance broker receipt to authorized and reconcile Hub state, then re-run sweep.
	env.brokerClient.mu.Lock()
	env.brokerClient.receipts[attempt.ID].State = mcpauth.StateAuthorized
	env.brokerClient.receipts[attempt.ID].EventSeq++
	env.brokerClient.mu.Unlock()

	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+attempt.ID, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attempt))
	require.Equal(t, mcpauth.StateAuthorized, attempt.State)

	beforeAuthorized, err := env.store.GetMCPAuthAttempt(ctx, attempt.ID)
	require.NoError(t, err)
	env.srv.mcpClientAuthArea().ExpireAttemptsOnce(ctx)

	afterAuthorized, err := env.store.GetMCPAuthAttempt(ctx, attempt.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateAuthorized, afterAuthorized.State)
	assert.Equal(t, beforeAuthorized.Version, afterAuthorized.Version)
	assert.Nil(t, afterAuthorized.ErrorCode)
	assert.Equal(t, 0, env.brokerClient.cancelCalled[attempt.ID])
}

func TestMCPAuth_ConcurrentTwoHubStartsEnforceExclusivity(t *testing.T) {
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	env.brokerClient.enforceExclusivity = true

	// Simulate a second Hub replica sharing the same store and broker.
	srv2, err := New(DefaultServerConfig(), env.store)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv2.Shutdown(context.Background()) })
	srv2.SetMCPAuthBrokerClient(env.brokerClient)
	setExperimentOverrides(t, srv2, map[string]bool{experiments.MCPClientAuth: true})

	// Synchronize both replicas so both pass the initial active-row check and race at broker Start.
	startBarrier := make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, s := range []*Server{env.srv, srv2} {
		wg.Add(1)
		go func(idx int, hubSrv *Server) {
			defer wg.Done()
			<-startBarrier
			rec := doMCPAuthRequest(t, hubSrv, http.MethodPost, env.basePath, map[string]any{
				"server_name": "auth-probe",
				"request_id":  uuid.NewString(),
			}, env.ident, env.cred, nil)
			codes[idx] = rec.Code
		}(i, s)
	}
	close(startBarrier)
	wg.Wait()

	createdCount := 0
	conflictCount := 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			createdCount++
		case http.StatusConflict:
			conflictCount++
		}
	}
	assert.Equal(t, 1, createdCount, "exactly one Hub replica must win Start (codes=%v)", codes)
	assert.Equal(t, 1, conflictCount, "losing Hub replica must return 409 busy (codes=%v)", codes)
	assert.Len(t, env.brokerClient.receipts, 1, "broker must host only one active session")
}

func TestMCPAuth_CancelVsReadyRaceAndLateReadyAfterDeadline(t *testing.T) {
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	ctx := context.Background()

	// 1. Cancel wins before late ready receipt arrives -> cancelled stays terminal.
	rec := doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var att1 mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att1))

	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath+"/"+att1.ID+"/cancel", map[string]any{
		"expected_version": att1.Version,
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	row1, err := env.store.GetMCPAuthAttempt(ctx, att1.ID)
	require.NoError(t, err)
	now := time.Now().UTC()
	after := env.srv.mcpClientAuthArea().ApplyBrokerReceipt(ctx, row1, &mcpauth.BrokerAttemptReceipt{
		AttemptID:    row1.ID,
		ProcessNonce: row1.ProcessNonce,
		ContainerID:  row1.ContainerID,
		State:        mcpauth.StateReady,
		EventSeq:     row1.BrokerEventSeq + 5,
		VerifiedAt:   &now,
	})
	assert.Equal(t, mcpauth.StateCancelled, after.State, "cancelled must never be overwritten by late ready")

	// 2. Ready wins before cancel arrives -> cancel returns 200 ready without rewriting.
	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var att2 mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att2))

	env.brokerClient.mu.Lock()
	env.brokerClient.receipts[att2.ID].State = mcpauth.StateAuthorized
	env.brokerClient.receipts[att2.ID].EventSeq++
	env.brokerClient.mu.Unlock()
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+att2.ID, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att2))

	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath+"/"+att2.ID+"/check", map[string]any{
		"expected_version": att2.Version,
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusAccepted, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att2))
	require.Equal(t, mcpauth.StateReady, att2.State)

	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath+"/"+att2.ID+"/cancel", map[string]any{
		"expected_version": att2.Version,
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var cancelResp mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cancelResp))
	assert.Equal(t, mcpauth.StateReady, cancelResp.State, "committed ready must not be rewritten to cancelled")

	// 3. Late ready receipt after deadline -> transitions to expired, never ready.
	resolvedSrv, _ := env.srv.mcpClientAuthArea().ResolveServerConfig(ctx, env.agent, "auth-probe")
	past := time.Now().UTC().Truncate(time.Microsecond).Add(-10 * time.Minute)
	expiredRow, _, err := env.store.CreateMCPAuthAttempt(ctx, &store.MCPAuthAttempt{
		ID:              uuid.NewString(),
		ProjectID:       env.project.ID,
		AgentID:         env.agent.ID,
		OwnerUserID:     env.creator.ID,
		ServerName:      "auth-probe",
		Mode:            mcpauth.ModeCheck,
		BrokerID:        env.broker.ID,
		ContainerID:     "docker-cid-exp",
		AgentGeneration: env.agent.Generation,
		ConfigSHA256:    resolvedSrv.ConfigSHA256,
		RequestID:       uuid.NewString(),
		ProcessNonce:    uuid.NewString(),
		State:           mcpauth.StateChecking,
		CallbackPort:    resolvedSrv.CallbackPort,
		CreatedAt:       past,
		ExpiresAt:       past.Add(time.Minute),
	})
	require.NoError(t, err)
	lateRes := env.srv.mcpClientAuthArea().ApplyBrokerReceipt(ctx, expiredRow, &mcpauth.BrokerAttemptReceipt{
		AttemptID:    expiredRow.ID,
		ProcessNonce: expiredRow.ProcessNonce,
		ContainerID:  expiredRow.ContainerID,
		State:        mcpauth.StateReady,
		EventSeq:     2,
		VerifiedAt:   &now,
	})
	assert.Equal(t, mcpauth.StateExpired, lateRes.State, "late ready after deadline must expire instead of becoming ready")
}

func TestMCPAuth_BrokerRestartStaleReceiptConfigChangeAndScopeNormalization(t *testing.T) {
	ctx := context.Background()

	// 1. Scope normalization: project-scoped auth-probe is rejected with configuration_mismatch.
	projEnv := setupMCPAuthTestEnv(t, api.MCPScopeProject)
	rec := doMCPAuthRequest(t, projEnv.srv, http.MethodPost, projEnv.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, projEnv.ident, projEnv.cred, nil)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), string(mcpauth.ErrConfigurationMismatch))

	// 2. Stale receipt seq and mismatched nonce are ignored.
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var att mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att))

	row, err := env.store.GetMCPAuthAttempt(ctx, att.ID)
	require.NoError(t, err)
	// Wrong nonce -> ignored.
	unchanged := env.srv.mcpClientAuthArea().ApplyBrokerReceipt(ctx, row, &mcpauth.BrokerAttemptReceipt{
		AttemptID:    row.ID,
		ProcessNonce: uuid.NewString(),
		ContainerID:  row.ContainerID,
		State:        mcpauth.StateAuthorized,
		EventSeq:     row.BrokerEventSeq + 1,
	})
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, unchanged.State)
	// Stale seq (<= current) -> ignored.
	unchanged = env.srv.mcpClientAuthArea().ApplyBrokerReceipt(ctx, row, &mcpauth.BrokerAttemptReceipt{
		AttemptID:    row.ID,
		ProcessNonce: row.ProcessNonce,
		ContainerID:  row.ContainerID,
		State:        mcpauth.StateAuthorized,
		EventSeq:     row.BrokerEventSeq,
	})
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, unchanged.State)

	// 3. Broker restart (sessions cleared) -> GET marks failed/session_lost; fresh Start succeeds.
	env.brokerClient.mu.Lock()
	delete(env.brokerClient.receipts, att.ID)
	delete(env.brokerClient.links, att.ID)
	env.brokerClient.mu.Unlock()

	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+att.ID, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att))
	assert.Equal(t, mcpauth.StateFailed, att.State)
	require.NotNil(t, att.ErrorCode)
	assert.Equal(t, mcpauth.ErrSessionLost, *att.ErrorCode)

	// 4. Config change (URL updated in AppliedConfig) -> invalidates active attempt with configuration_mismatch.
	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var att2 mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att2))

	env.agent.AppliedConfig.InlineConfig.MCPServers["auth-probe"] = api.MCPServerConfig{
		Transport: api.MCPTransportStreamableHTTP,
		URL:       "https://changed-fixture.test/mcp",
		Scope:     api.MCPScopeGlobal,
	}
	require.NoError(t, env.store.UpdateAgent(ctx, env.agent))

	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+att2.ID, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att2))
	assert.Equal(t, mcpauth.StateFailed, att2.State)
	require.NotNil(t, att2.ErrorCode)
	assert.Equal(t, mcpauth.ErrConfigurationMismatch, *att2.ErrorCode)
	assert.Equal(t, 1, env.brokerClient.cancelCalled[att2.ID])
}

func TestMCPAuth_ListAttemptsReloadRecoveryAndIsolation(t *testing.T) {
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	ctx := context.Background()

	// Empty initially.
	rec := doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var listResp struct {
		Attempts []mcpauth.SanitizedAttempt `json:"attempts"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.Empty(t, listResp.Attempts)

	// Create first attempt and cancel it.
	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var first mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &first))
	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath+"/"+first.ID+"/cancel", map[string]any{
		"expected_version": first.Version,
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Create second (active) attempt.
	time.Sleep(2 * time.Millisecond)
	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	var second mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &second))

	// GET list returns newest-first, no secrets/URLs, Cache-Control: no-store.
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"?server_name=auth-probe", nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.NotContains(t, rec.Body.String(), "secret_oauth_state_123")
	assert.NotContains(t, rec.Body.String(), "code_challenge")
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Attempts, 2)
	assert.Equal(t, second.ID, listResp.Attempts[0].ID)
	assert.Equal(t, first.ID, listResp.Attempts[1].ID)

	// Non-matching server_name filter returns empty list.
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"?server_name=other-server", nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.Empty(t, listResp.Attempts)

	// User bearer token (UAT) and agent token are refused (403) on GET /attempts.
	uatCred := CredentialContext{Kind: CredentialKindUAT, Type: env.ident.Type()}
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath, nil, env.ident, uatCred, nil)
	requireSessionOnlyRefusal(t, rec, authzop.ReasonInteractiveState, "UAT GET /attempts")

	agentIdent := &storedAgentIdentity{agent: env.agent}
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath, nil, agentIdent, CredentialContext{}, nil)
	assertMCPAuthUsersOnlyRefusal(t, rec, "agent GET /attempts")

	// Another admin receives nondisclosing 404.
	otherAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "admin-list-" + uuid.NewString()[:8] + "@example.com",
		DisplayName: "Other Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, env.store.CreateUser(ctx, otherAdmin))
	otherIdent := NewAuthenticatedUser(otherAdmin.ID, otherAdmin.Email, otherAdmin.DisplayName, otherAdmin.Role, string(ClientTypeWeb))
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath, nil, otherIdent, env.cred, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestMCPAuth_DisableExperimentCancelsActiveAndPreservesReady(t *testing.T) {
	ctx := context.Background()
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)

	// 1. Create a first attempt and advance it to terminal ready, keeping a
	// stale non-terminal snapshot to exercise the CAS race against completion.
	rec := doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var readyAtt mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &readyAtt))

	env.brokerClient.mu.Lock()
	env.brokerClient.receipts[readyAtt.ID].State = mcpauth.StateAuthorized
	env.brokerClient.receipts[readyAtt.ID].EventSeq++
	env.brokerClient.mu.Unlock()

	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+readyAtt.ID, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &readyAtt))
	require.Equal(t, mcpauth.StateAuthorized, readyAtt.State)

	stalePreReady, err := env.store.GetMCPAuthAttempt(ctx, readyAtt.ID)
	require.NoError(t, err)

	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath+"/"+readyAtt.ID+"/check", map[string]any{
		"expected_version": readyAtt.Version,
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &readyAtt))
	require.Equal(t, mcpauth.StateReady, readyAtt.State)

	readyBefore, err := env.store.GetMCPAuthAttempt(ctx, readyAtt.ID)
	require.NoError(t, err)
	require.Equal(t, mcpauth.StateReady, readyBefore.State)

	// 2. Start a second active attempt (awaiting_authorization with private link).
	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var activeAtt mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &activeAtt))
	require.Equal(t, mcpauth.StateAwaitingAuthorization, activeAtt.State)

	env.brokerClient.mu.Lock()
	_, hasLinkBefore := env.brokerClient.links[activeAtt.ID]
	env.brokerClient.mu.Unlock()
	require.True(t, hasLinkBefore, "active attempt should have an in-memory broker authorization link")

	// While hub.mcp_client_auth is enabled, sweep leaves the valid active attempt untouched.
	env.srv.mcpClientAuthArea().ExpireAttemptsOnce(ctx)
	stillActive, err := env.store.GetMCPAuthAttempt(ctx, activeAtt.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, stillActive.State)
	assert.Equal(t, 0, env.brokerClient.cancelCalled[activeAtt.ID])

	// 3. Disable hub.mcp_client_auth.
	setExperimentOverrides(t, env.srv, map[string]bool{experiments.MCPClientAuth: false})

	// Private authorization-link endpoint is immediately inaccessible (404).
	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath+"/"+activeAtt.ID+"/authorization-link", map[string]any{
		"expected_version": activeAtt.Version,
	}, env.ident, env.cred, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 4. Sweep cancels the active attempt via CAS, calls broker cancel, and clears broker link.
	env.srv.mcpClientAuthArea().ExpireAttemptsOnce(ctx)

	cancelledRow, err := env.store.GetMCPAuthAttempt(ctx, activeAtt.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateCancelled, cancelledRow.State)
	require.NotNil(t, cancelledRow.ErrorCode)
	assert.Equal(t, mcpauth.ErrCancelled, *cancelledRow.ErrorCode)
	assert.NotNil(t, cancelledRow.TerminalAt)
	assert.Equal(t, 1, env.brokerClient.cancelCalled[activeAtt.ID])

	env.brokerClient.mu.Lock()
	_, hasLinkAfter := env.brokerClient.links[activeAtt.ID]
	env.brokerClient.mu.Unlock()
	assert.False(t, hasLinkAfter, "broker cancel must clear the private authorization link")

	// 5. Terminal ready attempt is untouched (no-op, no broker cancel).
	readyAfter, err := env.store.GetMCPAuthAttempt(ctx, readyAtt.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateReady, readyAfter.State)
	assert.Equal(t, readyBefore.Version, readyAfter.Version)
	assert.Nil(t, readyAfter.ErrorCode)
	assert.NotNil(t, readyAfter.VerifiedAt)
	assert.Equal(t, 0, env.brokerClient.cancelCalled[readyAtt.ID])

	// 6. CAS race guard: a stale pre-ready snapshot cannot overwrite terminal ready.
	raced, ok := env.srv.mcpClientAuthArea().CancelSingleAttempt(ctx, stalePreReady, time.Now().UTC())
	assert.False(t, ok, "stale CAS cancel must not succeed against terminal ready")
	assert.Equal(t, mcpauth.StateReady, raced.State)
	assert.Equal(t, readyBefore.Version, raced.Version)
}

func TestMCPAuth_ConcurrentGetDuringInFlightStartPreservesAttempt(t *testing.T) {
	for _, tc := range []struct {
		mode          mcpauth.Mode
		initialState  mcpauth.State
		expectedAfter mcpauth.State
	}{
		{mode: mcpauth.ModeLogin, initialState: mcpauth.StateStarting, expectedAfter: mcpauth.StateAwaitingAuthorization},
		{mode: mcpauth.ModeCheck, initialState: mcpauth.StateChecking, expectedAfter: mcpauth.StateChecking},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			ctx := context.Background()
			env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
			env.brokerClient.enforceExclusivity = true

			startEntered := make(chan struct{})
			releaseStart := make(chan struct{})
			var enterOnce, releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseStart) }) }
			t.Cleanup(release)

			env.brokerClient.beforeStartHook = func(_ mcpauth.BrokerStartRequest) {
				enterOnce.Do(func() {
					close(startEntered)
					<-releaseStart
				})
			}

			reqID := uuid.NewString()
			startDone := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				startDone <- doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
					"server_name": "auth-probe",
					"request_id":  reqID,
					"mode":        string(tc.mode),
				}, env.ident, env.cred, nil)
			}()

			// Wait until the Hub DB row is committed (BrokerEventSeq=0) and
			// StartMCPAuthAttempt is blocked before broker session registration.
			<-startEntered

			// 1. Concurrent GET /attempts (list) within startup grace window must leave
			// the unacknowledged row untouched instead of failing it with session_lost.
			rec := doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"?server_name=auth-probe", nil, env.ident, env.cred, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var listResp struct {
				Attempts []mcpauth.SanitizedAttempt `json:"attempts"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
			require.Len(t, listResp.Attempts, 1)
			attemptID := listResp.Attempts[0].ID
			assert.Equal(t, tc.initialState, listResp.Attempts[0].State)
			assert.Nil(t, listResp.Attempts[0].ErrorCode)

			// 2. Concurrent GET /attempts/{id} must also keep it in initialState.
			rec = doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+attemptID, nil, env.ident, env.cred, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var got mcpauth.SanitizedAttempt
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, attemptID, got.ID)
			assert.Equal(t, tc.initialState, got.State)
			assert.Nil(t, got.ErrorCode)

			// 3. Idempotent POST retry with same request_id returns initialState (does not fail).
			rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
				"server_name": "auth-probe",
				"request_id":  reqID,
				"mode":        string(tc.mode),
			}, env.ident, env.cred, nil)
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var retryResp mcpauth.SanitizedAttempt
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &retryResp))
			assert.Equal(t, attemptID, retryResp.ID)
			assert.Equal(t, tc.initialState, retryResp.State)

			// 4. Concurrent competing POST with a different request_id sees the active
			// unacknowledged row and returns 409 busy without killing the in-flight start.
			rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
				"server_name": "auth-probe",
				"request_id":  uuid.NewString(),
				"mode":        "login",
			}, env.ident, env.cred, nil)
			assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), string(mcpauth.ErrBusy))

			// Unblock broker Start and verify clean transition with real ContainerID.
			release()
			startRec := <-startDone
			require.Equal(t, http.StatusCreated, startRec.Code, startRec.Body.String())
			var started mcpauth.SanitizedAttempt
			require.NoError(t, json.Unmarshal(startRec.Body.Bytes(), &started))
			assert.Equal(t, attemptID, started.ID)
			assert.Equal(t, tc.expectedAfter, started.State)
			assert.Nil(t, started.ErrorCode)

			stored, err := env.store.GetMCPAuthAttempt(ctx, attemptID)
			require.NoError(t, err)
			assert.Equal(t, tc.expectedAfter, stored.State)
			assert.Equal(t, int64(1), stored.BrokerEventSeq)
			assert.Equal(t, "docker-cid-"+env.agent.RunID, stored.ContainerID)
			assert.Equal(t, 0, env.brokerClient.cancelCalled[attemptID])
		})
	}
}

func TestMCPAuth_ConcurrentCancelDuringInFlightStartCancelsBrokerSession(t *testing.T) {
	for _, mode := range []mcpauth.Mode{mcpauth.ModeLogin, mcpauth.ModeCheck} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
			env.brokerClient.enforceExclusivity = true

			startEntered := make(chan struct{})
			releaseStart := make(chan struct{})
			var enterOnce, releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseStart) }) }
			t.Cleanup(release)

			env.brokerClient.beforeStartHook = func(_ mcpauth.BrokerStartRequest) {
				enterOnce.Do(func() {
					close(startEntered)
					<-releaseStart
				})
			}

			startDone := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				startDone <- doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
					"server_name": "auth-probe",
					"request_id":  uuid.NewString(),
					"mode":        string(mode),
				}, env.ident, env.cred, nil)
			}()

			<-startEntered

			// Locate the unacknowledged attempt row and cancel it before broker Start returns.
			activeRows, err := env.store.ListActiveMCPAuthAttempts(ctx, env.agent.ID, "auth-probe")
			require.NoError(t, err)
			require.Len(t, activeRows, 1)
			attemptID := activeRows[0].ID
			attemptNonce := activeRows[0].ProcessNonce

			cancelRec := doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath+"/"+attemptID+"/cancel", map[string]any{
				"expected_version": activeRows[0].Version,
			}, env.ident, env.cred, nil)
			require.Equal(t, http.StatusOK, cancelRec.Code, cancelRec.Body.String())
			var cancelled mcpauth.SanitizedAttempt
			require.NoError(t, json.Unmarshal(cancelRec.Body.Bytes(), &cancelled))
			assert.Equal(t, mcpauth.StateCancelled, cancelled.State)

			// Unblock broker Start; applyBrokerReceipt loses CAS and returns the
			// terminal cancelled row, which must trigger bestEffortBrokerCancel
			// with exact attempt ID, nonce, and receipt.ContainerID.
			release()
			startRec := <-startDone
			require.Equal(t, http.StatusCreated, startRec.Code, startRec.Body.String())
			var startResp mcpauth.SanitizedAttempt
			require.NoError(t, json.Unmarshal(startRec.Body.Bytes(), &startResp))
			assert.Equal(t, mcpauth.StateCancelled, startResp.State)

			stored, err := env.store.GetMCPAuthAttempt(ctx, attemptID)
			require.NoError(t, err)
			assert.Equal(t, mcpauth.StateCancelled, stored.State)

			expectedCID := "docker-cid-" + env.agent.RunID
			env.brokerClient.mu.Lock()
			brokerReceipt := env.brokerClient.receipts[attemptID]
			cancelBindings := append([]mcpauth.BrokerBinding(nil), env.brokerClient.cancelBindings[attemptID]...)
			env.brokerClient.mu.Unlock()

			require.NotNil(t, brokerReceipt)
			assert.Equal(t, mcpauth.StateCancelled, brokerReceipt.State, "late-started broker session must be cancelled")
			var sawRealBinding bool
			for _, b := range cancelBindings {
				if b.AttemptID == attemptID && b.ProcessNonce == attemptNonce && b.ContainerID == expectedCID {
					sawRealBinding = true
					break
				}
			}
			assert.True(t, sawRealBinding, "bestEffortBrokerCancel must be called with exact attemptID=%q, nonce=%q, receipt.ContainerID=%q (got bindings=%+v)", attemptID, attemptNonce, expectedCID, cancelBindings)

			// Subsequent Connect must succeed (not 409 busy) and must not be cancelled.
			followUp := doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
				"server_name": "auth-probe",
				"request_id":  uuid.NewString(),
				"mode":        "login",
			}, env.ident, env.cred, nil)
			require.Equal(t, http.StatusCreated, followUp.Code, followUp.Body.String())
			var nextAttempt mcpauth.SanitizedAttempt
			require.NoError(t, json.Unmarshal(followUp.Body.Bytes(), &nextAttempt))
			assert.Equal(t, mcpauth.StateAwaitingAuthorization, nextAttempt.State)
			assert.Equal(t, 0, env.brokerClient.cancelCalled[nextAttempt.ID])
		})
	}
}

func TestMCPAuth_GraceExpiryBeforeLateStartFailsAndCleansUpBroker(t *testing.T) {
	ctx := context.Background()
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	env.brokerClient.enforceExclusivity = true
	env.srv.mu.Lock()
	env.srv.mcpAuthStartGraceOverride = 15 * time.Millisecond
	env.srv.mu.Unlock()

	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseStart) }) }
	t.Cleanup(release)

	env.brokerClient.beforeStartHook = func(_ mcpauth.BrokerStartRequest) {
		enterOnce.Do(func() {
			close(startEntered)
			<-releaseStart
		})
	}

	startDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		startDone <- doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
			"server_name": "auth-probe",
			"request_id":  uuid.NewString(),
			"mode":        "login",
		}, env.ident, env.cred, nil)
	}()

	<-startEntered

	activeRows, err := env.store.ListActiveMCPAuthAttempts(ctx, env.agent.ID, "auth-probe")
	require.NoError(t, err)
	require.Len(t, activeRows, 1)
	attemptID := activeRows[0].ID
	attemptNonce := activeRows[0].ProcessNonce

	// Wait past the bounded startup grace window before polling GET.
	time.Sleep(30 * time.Millisecond)

	rec := doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+attemptID, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, mcpauth.StateFailed, got.State)
	require.NotNil(t, got.ErrorCode)
	assert.Equal(t, mcpauth.ErrSessionLost, *got.ErrorCode)

	// Unblock late Start; Hub must preserve failed/session_lost and cancel the late-started broker session.
	release()
	startRec := <-startDone
	require.Equal(t, http.StatusCreated, startRec.Code, startRec.Body.String())
	var startResp mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(startRec.Body.Bytes(), &startResp))
	assert.Equal(t, mcpauth.StateFailed, startResp.State)
	require.NotNil(t, startResp.ErrorCode)
	assert.Equal(t, mcpauth.ErrSessionLost, *startResp.ErrorCode)

	expectedCID := "docker-cid-" + env.agent.RunID
	env.brokerClient.mu.Lock()
	brokerReceipt := env.brokerClient.receipts[attemptID]
	cancelBindings := append([]mcpauth.BrokerBinding(nil), env.brokerClient.cancelBindings[attemptID]...)
	env.brokerClient.mu.Unlock()

	require.NotNil(t, brokerReceipt)
	assert.Equal(t, mcpauth.StateCancelled, brokerReceipt.State, "late-started broker session after grace expiry must be cancelled")
	var sawRealBinding bool
	for _, b := range cancelBindings {
		if b.AttemptID == attemptID && b.ProcessNonce == attemptNonce && b.ContainerID == expectedCID {
			sawRealBinding = true
			break
		}
	}
	assert.True(t, sawRealBinding, "bestEffortBrokerCancel must target exact attemptID=%q, nonce=%q, receipt.ContainerID=%q (got=%+v)", attemptID, attemptNonce, expectedCID, cancelBindings)

	// Subsequent Connect must succeed (not 409 busy) and stay active.
	followUp := doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  uuid.NewString(),
		"mode":        "login",
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, followUp.Code, followUp.Body.String())
	var nextAttempt mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(followUp.Body.Bytes(), &nextAttempt))
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, nextAttempt.State)
	assert.Equal(t, 0, env.brokerClient.cancelCalled[nextAttempt.ID])
}

func TestMCPAuth_UnacknowledgedStartPastGraceWindowFailsSessionLost(t *testing.T) {
	ctx := context.Background()
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	resolvedSrv, cfgErr := env.srv.mcpClientAuthArea().ResolveServerConfig(ctx, env.agent, "auth-probe")
	require.Nil(t, cfgErr)

	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, tc := range []struct {
		name         string
		mode         mcpauth.Mode
		initialState mcpauth.State
	}{
		{name: "login_starting", mode: mcpauth.ModeLogin, initialState: mcpauth.StateStarting},
		{name: "check_checking", mode: mcpauth.ModeCheck, initialState: mcpauth.StateChecking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row, created, err := env.store.CreateMCPAuthAttempt(ctx, &store.MCPAuthAttempt{
				ID:              uuid.NewString(),
				ProjectID:       env.project.ID,
				AgentID:         env.agent.ID,
				OwnerUserID:     env.creator.ID,
				ServerName:      "auth-probe",
				Mode:            tc.mode,
				BrokerID:        env.broker.ID,
				ContainerID:     mcpclientauth.AgentPlacementToken(env.agent),
				AgentGeneration: env.agent.Generation,
				ConfigSHA256:    resolvedSrv.ConfigSHA256,
				RequestID:       uuid.NewString(),
				ProcessNonce:    uuid.NewString(),
				State:           tc.initialState,
				BrokerEventSeq:  0,
				CallbackPort:    resolvedSrv.CallbackPort,
				CreatedAt:       now.Add(-mcpclientauth.DefaultStartGraceWindow - time.Second),
				ExpiresAt:       now.Add(mcpauth.AttemptTTL),
			})
			require.NoError(t, err)
			require.True(t, created)

			rec := doMCPAuthRequest(t, env.srv, http.MethodGet, env.basePath+"/"+row.ID, nil, env.ident, env.cred, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var got mcpauth.SanitizedAttempt
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, mcpauth.StateFailed, got.State)
			require.NotNil(t, got.ErrorCode)
			assert.Equal(t, mcpauth.ErrSessionLost, *got.ErrorCode)

			reloaded, err := env.store.GetMCPAuthAttempt(ctx, row.ID)
			require.NoError(t, err)
			assert.Equal(t, mcpauth.StateFailed, reloaded.State)
			require.NotNil(t, reloaded.ErrorCode)
			assert.Equal(t, mcpauth.ErrSessionLost, *reloaded.ErrorCode)
		})
	}

	// Legitimate synchronous terminal ready receipt on check Start must NOT trigger broker cancel.
	t.Run("sync_check_ready_not_cancelled", func(t *testing.T) {
		env2 := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
		verifiedAt := time.Now().UTC().Truncate(time.Microsecond)
		env2.brokerClient.startHook = func(f *fakeMCPAuthBrokerClient, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
			r, err := f.startLocked(req)
			if err != nil {
				return nil, err
			}
			r.State = mcpauth.StateReady
			r.VerifiedAt = &verifiedAt
			f.receipts[req.Binding.AttemptID].State = mcpauth.StateReady
			f.receipts[req.Binding.AttemptID].VerifiedAt = &verifiedAt
			return r, nil
		}

		rec := doMCPAuthRequest(t, env2.srv, http.MethodPost, env2.basePath, map[string]any{
			"server_name": "auth-probe",
			"request_id":  uuid.NewString(),
			"mode":        "check",
		}, env2.ident, env2.cred, nil)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var att mcpauth.SanitizedAttempt
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &att))
		assert.Equal(t, mcpauth.StateReady, att.State)
		assert.Equal(t, 0, env2.brokerClient.cancelCalled[att.ID], "legitimate synchronous ready check must not trigger broker cancel")
	})
}

func TestMCPAuth_ConcreteBrokerClientsAndHybridRouting(t *testing.T) {
	ctx := context.Background()

	var keysClientCalls, ordinaryClientCalls int
	brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(mcpauth.BrokerAttemptReceipt{
			AttemptID: "att-1",
			State:     mcpauth.StateAwaitingAuthorization,
			EventSeq:  1,
		})
	}))
	defer brokerSrv.Close()

	ordinaryClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			ordinaryClientCalls++
			return nil, errors.New("ordinary client must not be used for MCP auth")
		}),
	}
	keysClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			keysClientCalls++
			assert.Nil(t, req.GetBody, "keysClient request must disable GetBody")
			return http.DefaultTransport.RoundTrip(req)
		}),
	}

	httpClient := &HTTPRuntimeBrokerClient{
		transport: &brokerHTTPTransport{
			client:     ordinaryClient,
			keysClient: keysClient,
		},
	}
	rec, err := httpClient.GetMCPAuthAttempt(ctx, "broker-1", brokerSrv.URL, "agent-slug", "att-1", mcpauth.BrokerBinding{ProjectID: "p-1"})
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, rec.State)
	assert.Equal(t, 1, keysClientCalls)
	assert.Equal(t, 0, ordinaryClientCalls)

	authClient := &AuthenticatedBrokerClient{
		transport: &brokerHTTPTransport{
			client:     ordinaryClient,
			keysClient: keysClient,
		},
	}
	rec, err = authClient.GetMCPAuthAttempt(ctx, "broker-1", brokerSrv.URL, "agent-slug", "att-1", mcpauth.BrokerBinding{ProjectID: "p-1"})
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, rec.State)
	assert.Equal(t, 2, keysClientCalls)
	assert.Equal(t, 0, ordinaryClientCalls)

	// ControlChannelBrokerClient fails cleanly when broker is not connected.
	mgr := NewControlChannelManager(ControlChannelConfig{}, nil)
	ctrlClient := NewControlChannelBrokerClient(mgr, nil, false)
	_, err = ctrlClient.GetMCPAuthAttempt(ctx, "broker-offline", "", "agent-slug", "att-1", mcpauth.BrokerBinding{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not connected via control channel")

	// HybridBrokerClient: HTTP route uses httpClient; absent route returns no-immediate-route error.
	hybrid := NewHybridBrokerClient(mgr, httpClient, nil, false)
	rec, err = hybrid.GetMCPAuthAttempt(ctx, "broker-http", brokerSrv.URL, "agent-slug", "att-1", mcpauth.BrokerBinding{ProjectID: "p-1"})
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, rec.State)
	assert.Equal(t, 3, keysClientCalls)

	_, err = hybrid.GetMCPAuthAttempt(ctx, "broker-none", "", "agent-slug", "att-1", mcpauth.BrokerBinding{ProjectID: "p-1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no immediate route to broker broker-none")
}

func TestMCPAuth_ListServers_DiscoveryAndAuthz(t *testing.T) {
	ctx := context.Background()
	env := setupMCPAuthTestEnv(t, api.MCPScopeGlobal)
	serversPath := "/api/v1/agents/" + env.agent.ID + "/mcp-auth/servers"

	// Attach a template with multiple MCP servers (including one overridden by inline config).
	tmpl := &store.Template{
		ID:      uuid.NewString(),
		Name:    "mcp-multi-tmpl",
		Slug:    "mcp-multi-tmpl",
		Harness: "claude",
		Scope:   store.TemplateScopeProject,
		ScopeID: env.project.ID,
		Status:  store.TemplateStatusActive,
		AgentConfig: &api.ScionConfig{
			MCPServers: map[string]api.MCPServerConfig{
				"scion-hub": {
					Transport: api.MCPTransportStreamableHTTP,
					URL:       "https://hub.example.test/mcp",
					Headers:   map[string]string{"X-Custom-Secret": "super-secret-header-val"},
				},
				"overridden-srv": {
					Transport: api.MCPTransportStreamableHTTP,
					URL:       "https://tmpl-old.example.test/mcp",
				},
				"stdio-tool": {
					Transport: api.MCPTransportStdio,
					Command:   "/usr/local/bin/secret-cmd",
					Args:      []string{"--secret-flag"},
					Env:       map[string]string{"API_KEY": "super-secret-env-val"},
				},
				"proj-scoped": {
					Transport: api.MCPTransportStreamableHTTP,
					Scope:     api.MCPScopeProject,
					URL:       "https://proj.example.test/mcp",
				},
			},
		},
	}
	require.NoError(t, env.store.CreateTemplate(ctx, tmpl))

	env.agent.AppliedConfig.TemplateID = tmpl.ID
	env.agent.AppliedConfig.InlineConfig.MCPServers = map[string]api.MCPServerConfig{
		"overridden-srv": {
			Transport: api.MCPTransportStreamableHTTP,
			URL:       "https://inline-new.example.test/mcp",
		},
		"static-auth": {
			Transport: api.MCPTransportStreamableHTTP,
			URL:       "https://static.example.test/mcp",
			Headers:   map[string]string{"Authorization": "Bearer top-secret-bearer"},
		},
		"plain-http": {
			Transport: api.MCPTransportStreamableHTTP,
			URL:       "http://insecure.example.test/mcp",
		},
	}
	require.NoError(t, env.store.UpdateAgent(ctx, env.agent))

	// 1. Authz parity checks.
	agentIdent := &storedAgentIdentity{agent: env.agent}
	rec := doMCPAuthRequest(t, env.srv, http.MethodGet, serversPath, nil, agentIdent, CredentialContext{}, nil)
	assertMCPAuthUsersOnlyRefusal(t, rec, "agent token on /servers")

	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, serversPath, nil, env.ident, CredentialContext{Kind: CredentialKindUAT, Type: env.ident.Type()}, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "UAT must be denied session-only")

	otherUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "other-servers@example.com",
		DisplayName: "Other",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, env.store.CreateUser(ctx, otherUser))
	otherIdent := NewAuthenticatedUser(otherUser.ID, otherUser.Email, otherUser.DisplayName, otherUser.Role, "web")
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, serversPath, nil, otherIdent, env.cred, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, "non-creator admin must get nondisclosing 404")

	// Method check: POST -> 405 with Allow: GET.
	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, serversPath, nil, env.ident, env.cred, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, http.MethodGet, rec.Header().Get("Allow"))

	// 2. Creator GET /mcp-auth/servers returns merged, sanitized discovery list.
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, serversPath, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	// Verify no secrets, headers, env, command, or args leak in raw JSON.
	rawBody := rec.Body.String()
	for _, secret := range []string{"super-secret-header-val", "super-secret-env-val", "top-secret-bearer", "secret-cmd", "secret-flag", "X-Custom-Secret", "API_KEY"} {
		assert.NotContains(t, rawBody, secret)
	}

	var listResp mcpauth.ListServersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Servers, 6)

	byName := make(map[string]mcpauth.SanitizedServer, len(listResp.Servers))
	for _, srv := range listResp.Servers {
		byName[srv.Name] = srv
	}

	hubSrv := byName["scion-hub"]
	assert.True(t, hubSrv.Eligible)
	assert.Nil(t, hubSrv.IneligibleReason)
	assert.Equal(t, mcpauth.ServerSourceTemplate, hubSrv.Source)
	assert.Equal(t, "https://hub.example.test/mcp", hubSrv.URL)
	assert.Equal(t, 0, hubSrv.CallbackPort)

	ovSrv := byName["overridden-srv"]
	assert.True(t, ovSrv.Eligible)
	assert.Equal(t, mcpauth.ServerSourceInline, ovSrv.Source)
	assert.Equal(t, "https://inline-new.example.test/mcp", ovSrv.URL)

	stdioSrv := byName["stdio-tool"]
	assert.False(t, stdioSrv.Eligible)
	require.NotNil(t, stdioSrv.IneligibleReason)
	assert.Equal(t, mcpauth.IneligibleUnsupportedTransport, *stdioSrv.IneligibleReason)
	assert.Empty(t, stdioSrv.URL)

	projSrv := byName["proj-scoped"]
	assert.False(t, projSrv.Eligible)
	require.NotNil(t, projSrv.IneligibleReason)
	assert.Equal(t, mcpauth.IneligibleUnsupportedScope, *projSrv.IneligibleReason)

	staticSrv := byName["static-auth"]
	assert.False(t, staticSrv.Eligible)
	require.NotNil(t, staticSrv.IneligibleReason)
	assert.Equal(t, mcpauth.IneligibleStaticAuthorizationHeader, *staticSrv.IneligibleReason)

	plainSrv := byName["plain-http"]
	assert.False(t, plainSrv.Eligible)
	require.NotNil(t, plainSrv.IneligibleReason)
	assert.Equal(t, mcpauth.IneligibleInvalidURL, *plainSrv.IneligibleReason)

	// 3. Create attempt for template-defined server ("scion-hub") with ephemeral callback port.
	env.brokerClient.mu.Lock()
	env.brokerClient.callbackPort = 54321
	env.brokerClient.mu.Unlock()

	rec = doMCPAuthRequest(t, env.srv, http.MethodPost, env.basePath, map[string]any{
		"server_name": "scion-hub",
		"request_id":  uuid.NewString(),
	}, env.ident, env.cred, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var createdAttempt mcpauth.SanitizedAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createdAttempt))
	assert.Equal(t, "scion-hub", createdAttempt.ServerName)
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, createdAttempt.State)
	assert.Equal(t, 54321, createdAttempt.CallbackPort)

	// Sweep must keep template-defined server's active attempt alive (no spurious configuration_mismatch).
	env.srv.mcpClientAuthArea().ExpireAttemptsOnce(ctx)
	reloaded, err := env.store.GetMCPAuthAttempt(ctx, createdAttempt.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, reloaded.State)

	// GET /servers now surfaces latest_attempt on scion-hub.
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, serversPath, nil, env.ident, env.cred, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	for _, srv := range listResp.Servers {
		if srv.Name == "scion-hub" {
			require.NotNil(t, srv.LatestAttempt)
			assert.Equal(t, createdAttempt.ID, srv.LatestAttempt.ID)
			assert.Equal(t, 54321, srv.LatestAttempt.CallbackPort)
		}
	}

	// Mutating template URL invalidates active attempt on sweep.
	tmpl.AgentConfig.MCPServers["scion-hub"] = api.MCPServerConfig{
		Transport: api.MCPTransportStreamableHTTP,
		URL:       "https://hub-changed.example.test/mcp",
	}
	require.NoError(t, env.store.UpdateTemplateContent(ctx, tmpl, store.TemplateContentPrecondition{
		ContentHash: tmpl.ContentHash,
		Layout:      tmpl.Layout,
	}))
	env.srv.mcpClientAuthArea().ExpireAttemptsOnce(ctx)
	reloaded, err = env.store.GetMCPAuthAttempt(ctx, createdAttempt.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateFailed, reloaded.State)
	require.NotNil(t, reloaded.ErrorCode)
	assert.Equal(t, mcpauth.ErrConfigurationMismatch, *reloaded.ErrorCode)

	// 4. Experiment off -> 404.
	setExperimentOverrides(t, env.srv, map[string]bool{experiments.MCPClientAuth: false})
	rec = doMCPAuthRequest(t, env.srv, http.MethodGet, serversPath, nil, env.ident, env.cred, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}
