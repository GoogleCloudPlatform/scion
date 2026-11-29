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
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeMCPAuthBrokerClient struct {
	mu           sync.Mutex
	receipts     map[string]*mcpauth.BrokerAttemptReceipt
	bindings     map[string]mcpauth.BrokerBinding
	links        map[string]*mcpauth.AuthorizationLinkResponse
	cancelCalled map[string]int
	startErr     error
	checkErr     error
}

func newFakeMCPAuthBrokerClient() *fakeMCPAuthBrokerClient {
	return &fakeMCPAuthBrokerClient{
		receipts:     make(map[string]*mcpauth.BrokerAttemptReceipt),
		bindings:     make(map[string]mcpauth.BrokerBinding),
		links:        make(map[string]*mcpauth.AuthorizationLinkResponse),
		cancelCalled: make(map[string]int),
	}
}

func fakeBindingMatches(a, b mcpauth.BrokerBinding) bool {
	return a.ContainerID == b.ContainerID &&
		a.AgentRunID == b.AgentRunID &&
		a.AgentGeneration == b.AgentGeneration &&
		a.ConfigSHA256 == b.ConfigSHA256 &&
		a.ProcessNonce == b.ProcessNonce
}

func (f *fakeMCPAuthBrokerClient) StartMCPAuthAttempt(_ context.Context, _, _, _ string, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return nil, f.startErr
	}
	st := mcpauth.StateAwaitingAuthorization
	if req.Mode == mcpauth.ModeCheck {
		st = mcpauth.StateChecking
	}
	resolvedCID := req.Binding.ContainerID
	if resolvedCID == "" {
		resolvedCID = "docker-cid-" + req.Binding.AgentRunID
	}
	pinned := req.Binding
	pinned.ContainerID = resolvedCID
	f.bindings[req.Binding.AttemptID] = pinned
	r := &mcpauth.BrokerAttemptReceipt{
		AttemptID:    req.Binding.AttemptID,
		ProcessNonce: req.Binding.ProcessNonce,
		ContainerID:  resolvedCID,
		State:        st,
		EventSeq:     1,
		CallbackPort: 18541,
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

func (f *fakeMCPAuthBrokerClient) CancelMCPAuthAttempt(_ context.Context, _, _, _, attemptID string, _ mcpauth.BrokerCancelRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelCalled[attemptID]++
	r, ok := f.receipts[attemptID]
	if !ok {
		return nil, &mcpauth.BrokerError{StatusCode: http.StatusGone, ErrorCode: mcpauth.ErrSessionLost, Message: "lost"}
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
	route, ok := ResolveAgentSubRoute(method, path)
	require.True(t, ok, "route %s %s must match agentSubRouteTable", method, path)
	srv.handleMCPAuthRoutes(rec, req, route)
	return rec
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

	// 2. Agent bearer token refused (403).
	rec = doMCPAuthRequest(t, srv, http.MethodPost, basePath, map[string]any{
		"server_name": "auth-probe",
		"request_id":  reqID,
	}, agentIdent, CredentialContext{}, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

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
