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

package desktopse2e_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestComponent_RealHubServer_DesktopLifecycleStreamHandoffConfirmDelete(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	// Enable hub.desktops Hub-wide in operational settings.
	expPayload, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{
			experiments.Desktops: true,
		},
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	// 0. Default Server with no registered desktop broker MUST fail closed
	// rather than fabricating a synthetic desktop.
	defaultCfg := hub.DefaultServerConfig()
	defaultCfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	defaultCfg.Debug = true
	defaultSrv, err := hub.New(defaultCfg, st)
	require.NoError(t, err)
	defaultOps := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = defaultOps.Refresh(ctx)
	require.NoError(t, err)
	defaultSrv.SetOperationalSettings(defaultOps)
	t.Cleanup(func() { _ = defaultSrv.Shutdown(context.Background()) })
	defaultHTTPSrv := httptest.NewServer(defaultSrv.Handler())
	t.Cleanup(defaultHTTPSrv.Close)

	// Seed an eligible project and an opted-in desktop-only flat broker.
	proj := &store.Project{
		ID:     uuid.NewString(),
		Name:   "real-hub-desktops",
		Slug:   "real-hub-desktops",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-desktop",
		Slug:   "flat-linux-desktop",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	// Unregistered broker on default Hub is refused early with the stable
	// isolated-provider code (never a late 502 and never a fake desktop).
	failBody, _ := json.Marshal(desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "Unregistered Fail Closed"})
	failReq, err := http.NewRequest(http.MethodPost, defaultHTTPSrv.URL+"/api/v1/projects/"+proj.ID+"/desktops", bytes.NewReader(failBody))
	require.NoError(t, err)
	failReq.Header.Set("Authorization", "Bearer "+defaultCfg.DevAuthToken)
	failReq.Header.Set("Content-Type", "application/json")
	failResp, err := http.DefaultClient.Do(failReq)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnprocessableEntity, failResp.StatusCode)
	var failErr struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(failResp.Body).Decode(&failErr)
	assert.Equal(t, desktops.ErrCodeIsolatedProviderRequired, failErr.Error.Code)
	_ = failResp.Body.Close()

	// Now start a Hub Server with an explicitly registered BrokerDesktopManager.
	adapter := desktops.NewLocalBrokerAdapter()
	adapter.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(1024, 768, 1, 0x42)), nil
		},
	}))

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = adapter
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	doReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, reqErr := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+cfg.DevAuthToken)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	// 1. Create desktop via real Hub Server route (no 503 broker_unavailable).
	resp := doReq(http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(),
		Name: "Real Hub Linux Desktop",
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var created desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	_ = resp.Body.Close()
	assert.Equal(t, broker.ID, created.BrokerID)
	assert.True(t, created.ControlPaused)

	// 2. Foreign Origin on real Hub /stream MUST be rejected with 403.
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/api/v1/desktops/" + created.ID + "/stream"
	foreignHdr := http.Header{
		"Authorization": []string{"Bearer " + cfg.DevAuthToken},
		"Origin":        []string{"https://evil.example"},
	}
	_, badResp, dialErr := websocket.DefaultDialer.Dial(wsURL, foreignHdr)
	assert.Error(t, dialErr)
	require.NotNil(t, badResp)
	assert.Equal(t, http.StatusForbidden, badResp.StatusCode)

	// 3. Authenticated Bearer stream negotiates correlation markers and completes RFB 3.8 handshake.
	goodHdr := http.Header{
		"Authorization":                 []string{"Bearer " + cfg.DevAuthToken},
		desktop.ObservationMarkerHeader: []string{"1"},
	}
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, goodHdr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })

	_, ver, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, desktop.RFBProtocolVersion38, string(ver))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte(desktop.RFBProtocolVersion38)))
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{desktop.RFBSecurityNone}))
	_, secRes, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, uint32(0), binary.BigEndian.Uint32(secRes))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, _, err = ws.ReadMessage() // ServerInit
	require.NoError(t, err)
	mt, frame, err := ws.ReadMessage() // Initial FramebufferUpdate
	require.NoError(t, err)
	require.Equal(t, websocket.BinaryMessage, mt)
	require.Equal(t, desktop.RFBMsgFramebufferUpdate, frame[0])
	mt, initMarkerBytes, err := ws.ReadMessage() // Initial ObservationMarker text frame
	require.NoError(t, err)
	require.Equal(t, websocket.TextMessage, mt)
	var initMarker desktop.ObservationMarker
	require.NoError(t, json.Unmarshal(initMarkerBytes, &initMarker))
	require.NotEmpty(t, initMarker.ConnectionID)

	// 4. Take control with explicit connection_id -> read renewed full frame +
	// correlation marker directly from WS stream -> ack-observation -> confirm
	// target via real Hub routes. Also verify GET /api/v1/desktops/{id} excludes
	// all observation/marker fields.
	resp = doReq(http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: initMarker.ConnectionID,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	// Verify GET response never leaks observation or correlation marker material.
	getResp := doReq(http.MethodGet, "/api/v1/desktops/"+created.ID, nil)
	require.Equal(t, http.StatusOK, getResp.StatusCode)
	var rawGet map[string]any
	require.NoError(t, json.NewDecoder(getResp.Body).Decode(&rawGet))
	_ = getResp.Body.Close()
	assert.Equal(t, desktops.ControlStateActive, rawGet["control_state"])
	assert.NotContains(t, rawGet, "observations")
	assert.NotContains(t, rawGet, "required_observation_seq")
	assert.NotContains(t, rawGet, "correlation_token")

	// Read renewed full binary frame + paired ObservationMarker directly from WS.
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, _, err = ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.BinaryMessage, mt)
	mt, markerBytes, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.TextMessage, mt)
	_ = ws.SetReadDeadline(time.Time{})

	var marker desktop.ObservationMarker
	require.NoError(t, json.Unmarshal(markerBytes, &marker))
	require.Equal(t, desktop.ObservationMarkerMessageType, marker.Type)
	require.NotEmpty(t, marker.CorrelationToken)

	ackR := doReq(http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/ack-observation", desktops.AckObservationRequest{
		ConnectionID:      marker.ConnectionID,
		CorrelationToken:  marker.CorrelationToken,
		ObservationSeq:    marker.ObservationSeq,
		SessionGeneration: marker.SessionGeneration,
		ControlGeneration: marker.ControlGeneration,
		Width:             marker.Width,
		Height:            marker.Height,
	})
	require.Equal(t, http.StatusOK, ackR.StatusCode)
	_ = ackR.Body.Close()

	// Only the current active AGENT driver may call confirm-target; a human
	// driver must receive 403 Forbidden.
	confirmResp := doReq(http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/confirm-target", desktops.ConfirmTargetRequest{TargetID: "editor-main"})
	assert.Equal(t, http.StatusForbidden, confirmResp.StatusCode)
	_ = confirmResp.Body.Close()

	// 5. Delete desktop via real Hub route -> closes stream & succeeds idempotently.
	resp = doReq(http.MethodDelete, "/api/v1/desktops/"+created.ID, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, wsErr := ws.ReadMessage()
	assert.Error(t, wsErr, "delete through real Hub server must close live stream")
}

func TestComponent_RealHubServer_AdminManagementAndBoundaryIsolation(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{
			experiments.Desktops: true,
		},
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	proj := &store.Project{
		ID:     uuid.NewString(),
		Name:   "real-hub-admin-desktops",
		Slug:   "real-hub-admin-desktops",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-admin-test",
		Slug:   "flat-linux-admin-test",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	adapter := desktops.NewLocalBrokerAdapter()
	adapter.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	}))

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = adapter
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	// Seed a non-participant Hub admin user and a non-admin non-participant user.
	hubAdminUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "hub-admin@example.com",
		DisplayName: "Hub Admin",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, hubAdminUser))
	hubAdminRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: hubAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      hubAdminUser.ID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
	})
	require.NoError(t, err)
	adminToken, _, err := srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      hubAdminUser.ID,
		Email:       hubAdminUser.Email,
		DisplayName: hubAdminUser.DisplayName,
		Role:        hubAdminUser.Role,
		ClientType:  hub.ClientTypeWeb,
	})
	require.NoError(t, err)

	nonAdminUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "outsider@example.com",
		DisplayName: "Outsider",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, nonAdminUser))
	nonAdminToken, _, err := srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      nonAdminUser.ID,
		Email:       nonAdminUser.Email,
		DisplayName: nonAdminUser.DisplayName,
		Role:        nonAdminUser.Role,
		ClientType:  hub.ClientTypeWeb,
	})
	require.NoError(t, err)

	// Seed a non-participant agent and mint a valid agent token.
	agentID := uuid.NewString()
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "non-part-agent",
		Name:      "Non-Participant Agent",
		ProjectID: proj.ID,
		Phase:     "running",
	}))
	agentToken, agentCred, err := srv.GetAgentTokenService().SignAgentToken(hub.AgentTokenGrant{
		AgentID:   agentID,
		ProjectID: proj.ID,
		AgentName: "non-part-agent",
		Scopes:    []hub.AgentTokenScope{hub.ScopeAgentStatusUpdate},
	}, "run-1")
	require.NoError(t, err)
	if agentCred != nil {
		require.NoError(t, st.CreateAgentCredential(ctx, agentCred))
	}

	doReqWithToken := func(token, method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, reqErr := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	// Creator (dev auth) creates desktop.
	createResp := doReqWithToken(cfg.DevAuthToken, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(),
		Name: "Admin Boundary Desk",
	})
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	var created desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(createResp.Body).Decode(&created))
	_ = createResp.Body.Close()

	// 1. Non-admin non-participant user receives 403 on participant management and DELETE.
	r := doReqWithToken(nonAdminToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: "someone", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
	})
	assert.Equal(t, http.StatusForbidden, r.StatusCode)
	_ = r.Body.Close()

	r = doReqWithToken(nonAdminToken, http.MethodDelete, "/api/v1/desktops/"+created.ID, nil)
	assert.Equal(t, http.StatusForbidden, r.StatusCode)
	_ = r.Body.Close()

	// 2. Agent token (non-participant) receives 403 on participant management and DELETE.
	r = doReqWithToken(agentToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: "someone", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
	})
	assert.Equal(t, http.StatusForbidden, r.StatusCode)
	_ = r.Body.Close()

	r = doReqWithToken(agentToken, http.MethodDelete, "/api/v1/desktops/"+created.ID, nil)
	assert.Equal(t, http.StatusForbidden, r.StatusCode)
	_ = r.Body.Close()

	// 3. Non-participant Hub admin receives 403 on /stream (live view) and
	// /control/take (driving rights) — administrative cleanup/management MUST
	// NOT automatically confer viewing, capture, or driving rights.
	r = doReqWithToken(adminToken, http.MethodGet, "/api/v1/desktops/"+created.ID+"/stream", nil)
	assert.Equal(t, http.StatusForbidden, r.StatusCode, "non-participant Hub admin must not open live stream")
	_ = r.Body.Close()

	r = doReqWithToken(adminToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: "admin-conn",
	})
	assert.Equal(t, http.StatusForbidden, r.StatusCode, "non-participant Hub admin must not take control")
	_ = r.Body.Close()

	// 4. Non-participant Hub admin CAN manage participants (for eligible project members) and DELETE the desktop.
	eligibleMember := &store.User{
		ID:          uuid.NewString(),
		Email:       "eligible-member-" + uuid.NewString()[:8] + "@example.com",
		DisplayName: "Eligible Member",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, eligibleMember))
	memberRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: memberRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      eligibleMember.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
	})
	require.NoError(t, err)
	r = doReqWithToken(adminToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: eligibleMember.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
	})
	assert.Equal(t, http.StatusOK, r.StatusCode, "non-participant Hub admin must be able to manage participants")
	_ = r.Body.Close()

	r = doReqWithToken(adminToken, http.MethodDelete, "/api/v1/desktops/"+created.ID, nil)
	assert.Equal(t, http.StatusOK, r.StatusCode, "non-participant Hub admin must be able to delete desktop")
	_ = r.Body.Close()
}

func TestComponent_RealHubServer_ScopedTokensRejectedOnDesktopRoutes(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{
			experiments.Desktops: true,
		},
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	proj := &store.Project{
		ID:     uuid.NewString(),
		Name:   "scoped-token-desktops",
		Slug:   "scoped-token-desktops",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	otherProj := &store.Project{
		ID:   uuid.NewString(),
		Name: "other-project",
		Slug: "other-project",
	}
	require.NoError(t, st.CreateProject(ctx, otherProj))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-scoped-test",
		Slug:   "flat-linux-scoped-test",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	adapter := desktops.NewLocalBrokerAdapter()
	adapter.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	}))

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = adapter
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	alice := &store.User{
		ID:          uuid.NewString(),
		Email:       "alice-uat@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, alice))

	ownerRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	for _, pid := range []string{proj.ID, otherProj.ID} {
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               uuid.NewString(),
			RoleDefinitionID: ownerRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      alice.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          pid,
		})
		require.NoError(t, err)
	}

	aliceJWT, _, err := srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      alice.ID,
		Email:       alice.Email,
		DisplayName: alice.DisplayName,
		Role:        alice.Role,
		ClientType:  hub.ClientTypeWeb,
	})
	require.NoError(t, err)

	doReqWithToken := func(token, method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, reqErr := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	// Alice creates a desktop with her interactive session JWT (enrolled as owner).
	createResp := doReqWithToken(aliceJWT, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(),
		Name: "Alice Desk",
	})
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	var created desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(createResp.Body).Decode(&created))
	_ = createResp.Body.Close()

	// Mint three scoped UATs for Alice via the real /api/v1/auth/tokens endpoint:
	// (1) UAT bounded to a different project with read-only agent:read scope,
	// (2) UAT bounded to the desktop's project with read-only agent:read scope,
	// (3) UAT bounded to the desktop's project with project:read and project:update
	//     scopes (which AuthorizeProjectAccess would otherwise admit).
	mintUAT := func(name, projectID string, scopes []string) string {
		t.Helper()
		r := doReqWithToken(aliceJWT, http.MethodPost, "/api/v1/auth/tokens", map[string]any{
			"name":      name,
			"projectId": projectID,
			"scopes":    scopes,
		})
		require.Equal(t, http.StatusCreated, r.StatusCode)
		var out struct {
			Token string `json:"token"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&out))
		_ = r.Body.Close()
		require.NotEmpty(t, out.Token)
		return out.Token
	}

	crossProjectUAT := mintUAT("cross-proj-uat", otherProj.ID, []string{"agent:read"})
	sameProjectReadOnlyUAT := mintUAT("same-proj-readonly-uat", proj.ID, []string{"agent:read"})
	sameProjectReadUpdateUAT := mintUAT("same-proj-read-update-uat", proj.ID, []string{"project:read", "project:update"})

	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "cross-project read-only UAT", token: crossProjectUAT},
		{name: "same-project read-only UAT", token: sameProjectReadOnlyUAT},
		{name: "same-project read-and-update UAT", token: sameProjectReadUpdateUAT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := doReqWithToken(tc.token, http.MethodGet, "/api/v1/desktops/"+created.ID+"/stream", nil)
			assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, r.StatusCode, "scoped UAT must be rejected on GET /stream")
			_ = r.Body.Close()

			r = doReqWithToken(tc.token, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
				ConnectionID: "conn-1",
			})
			assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, r.StatusCode, "scoped UAT must be rejected on POST /control/take")
			_ = r.Body.Close()

			r = doReqWithToken(tc.token, http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", desktops.AddParticipantRequest{
				PrincipalID: "someone", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
			})
			assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, r.StatusCode, "scoped UAT must be rejected on POST /participants")
			_ = r.Body.Close()

			r = doReqWithToken(tc.token, http.MethodDelete, "/api/v1/desktops/"+created.ID, nil)
			assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, r.StatusCode, "scoped UAT must be rejected on DELETE /desktops/{id}")
			_ = r.Body.Close()
		})
	}

	// Verify the desktop was not deleted and Alice's interactive session JWT still works.
	getResp := doReqWithToken(aliceJWT, http.MethodGet, "/api/v1/desktops/"+created.ID, nil)
	assert.Equal(t, http.StatusOK, getResp.StatusCode)
	_ = getResp.Body.Close()
}

func TestComponent_RealHubServer_RemovedProjectMemberDeniedEvenWithStaleParticipant(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{
			experiments.Desktops: true,
		},
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	proj := &store.Project{
		ID:     uuid.NewString(),
		Name:   "removed-member-desktops",
		Slug:   "removed-member-desktops",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-removed-member",
		Slug:   "flat-linux-removed-member",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	adapter := desktops.NewLocalBrokerAdapter()
	adapter.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	}))

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = adapter
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	bob := &store.User{
		ID:          uuid.NewString(),
		Email:       "bob-removed@example.com",
		DisplayName: "Bob",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, bob))

	ownerRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	bobBindingID := uuid.NewString()
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               bobBindingID,
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      bob.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
	})
	require.NoError(t, err)

	bobJWT, _, err := srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      bob.ID,
		Email:       bob.Email,
		DisplayName: bob.DisplayName,
		Role:        bob.Role,
		ClientType:  hub.ClientTypeWeb,
	})
	require.NoError(t, err)

	doReqWithToken := func(token, method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, reqErr := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	// Bob creates desktop (so Bob has an owner DesktopParticipant row).
	createResp := doReqWithToken(bobJWT, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(),
		Name: "Bob Desk",
	})
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	var created desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(createResp.Body).Decode(&created))
	_ = createResp.Body.Close()

	// Remove Bob from the project while leaving his DesktopParticipant row intact.
	require.NoError(t, st.DeleteRoleBinding(ctx, bobBindingID))

	// Bob must now be denied (403) on GET /{id}, GET /stream, POST /control/take, and DELETE /{id}.
	r := doReqWithToken(bobJWT, http.MethodGet, "/api/v1/desktops/"+created.ID, nil)
	assert.Equal(t, http.StatusForbidden, r.StatusCode, "removed project member must be denied on GET /{id}")
	_ = r.Body.Close()

	r = doReqWithToken(bobJWT, http.MethodGet, "/api/v1/desktops/"+created.ID+"/stream", nil)
	assert.Equal(t, http.StatusForbidden, r.StatusCode, "removed project member must be denied on GET /stream")
	_ = r.Body.Close()

	r = doReqWithToken(bobJWT, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: "conn-bob",
	})
	assert.Equal(t, http.StatusForbidden, r.StatusCode, "removed project member must be denied on POST /control/take")
	_ = r.Body.Close()

	r = doReqWithToken(bobJWT, http.MethodDelete, "/api/v1/desktops/"+created.ID, nil)
	assert.Equal(t, http.StatusForbidden, r.StatusCode, "removed project member must be denied on DELETE /{id}")
	_ = r.Body.Close()
}

func TestComponent_RealHubServer_AdminSelfEnrollForbiddenAndServerDerivedGrantSource(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{
			experiments.Desktops: true,
		},
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	proj := &store.Project{
		ID:     uuid.NewString(),
		Name:   "admin-self-enroll-desktops",
		Slug:   "admin-self-enroll-desktops",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-self-enroll",
		Slug:   "flat-linux-self-enroll",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	adapter := desktops.NewLocalBrokerAdapter()
	adapter.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	}))

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = adapter
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	hubAdminUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "hub-admin-enroll@example.com",
		DisplayName: "Hub Admin",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, hubAdminUser))
	hubAdminRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: hubAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      hubAdminUser.ID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
	})
	require.NoError(t, err)
	adminToken, _, err := srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      hubAdminUser.ID,
		Email:       hubAdminUser.Email,
		DisplayName: hubAdminUser.DisplayName,
		Role:        hubAdminUser.Role,
		ClientType:  hub.ClientTypeWeb,
	})
	require.NoError(t, err)

	doReqWithToken := func(token, method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, reqErr := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	// Creator (dev auth) creates desktop.
	createResp := doReqWithToken(cfg.DevAuthToken, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(),
		Name: "Self Enroll Desk",
	})
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	var created desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(createResp.Body).Decode(&created))
	_ = createResp.Body.Close()

	// 1. Non-participant Hub admin attempting to self-enroll gets 403 admin_self_enroll_forbidden.
	r := doReqWithToken(adminToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", map[string]any{
		"principal_id":   hubAdminUser.ID,
		"principal_kind": store.DesktopPrincipalHuman,
		"role":           store.DesktopRoleOwner,
		"grant_source":   "creator",
	})
	assert.Equal(t, http.StatusForbidden, r.StatusCode)
	var errBody struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(r.Body).Decode(&errBody))
	_ = r.Body.Close()
	assert.Equal(t, "admin_self_enroll_forbidden", errBody.Error.Code)

	// Subsequent /stream and /control/take remain 403.
	r = doReqWithToken(adminToken, http.MethodGet, "/api/v1/desktops/"+created.ID+"/stream", nil)
	assert.Equal(t, http.StatusForbidden, r.StatusCode)
	_ = r.Body.Close()

	r = doReqWithToken(adminToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: "admin-conn",
	})
	assert.Equal(t, http.StatusForbidden, r.StatusCode)
	_ = r.Body.Close()

	// Seed two eligible project members for the grant-source tests (SEC-7).
	memberRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	otherUsers := make([]*store.User, 2)
	for i := range otherUsers {
		u := &store.User{
			ID:          uuid.NewString(),
			Email:       fmt.Sprintf("other-user-%d-%s@example.com", i+1, uuid.NewString()[:8]),
			DisplayName: fmt.Sprintf("Other User %d", i+1),
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
		}
		require.NoError(t, st.CreateUser(ctx, u))
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               uuid.NewString(),
			RoleDefinitionID: memberRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
		})
		require.NoError(t, err)
		otherUsers[i] = u
	}

	// 2. Non-owner Hub admin granting another principal with spoofed grant_source:"creator"
	//    results in server-derived "admin_grant".
	r = doReqWithToken(adminToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", map[string]any{
		"principal_id":   otherUsers[0].ID,
		"principal_kind": store.DesktopPrincipalHuman,
		"role":           store.DesktopRoleViewer,
		"grant_source":   "creator",
	})
	require.Equal(t, http.StatusOK, r.StatusCode)
	var adminGranted store.DesktopParticipant
	require.NoError(t, json.NewDecoder(r.Body).Decode(&adminGranted))
	_ = r.Body.Close()
	assert.Equal(t, "admin_grant", adminGranted.GrantSource)

	// 3. Desktop owner granting another principal with spoofed grant_source:"creator"
	//    results in server-derived "owner_grant".
	r = doReqWithToken(cfg.DevAuthToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", map[string]any{
		"principal_id":   otherUsers[1].ID,
		"principal_kind": store.DesktopPrincipalHuman,
		"role":           store.DesktopRoleOperator,
		"grant_source":   "creator",
	})
	require.Equal(t, http.StatusOK, r.StatusCode)
	var ownerGranted store.DesktopParticipant
	require.NoError(t, json.NewDecoder(r.Body).Decode(&ownerGranted))
	_ = r.Body.Close()
	assert.Equal(t, "owner_grant", ownerGranted.GrantSource)
}

func TestComponent_RealHubServer_ControlAuthAfterDisconnect_AndUnavailableTarget(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{
			experiments.Desktops: true,
		},
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	proj := &store.Project{
		ID:     uuid.NewString(),
		Name:   "real-hub-member-resume",
		Slug:   "real-hub-member-resume",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-member-resume",
		Slug:   "flat-linux-member-resume",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{"agents", "desktops"},
			EnabledWorkloads:   []string{"agents", "desktops"},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{"agents", "desktops"},
		EnabledWorkloads:   []string{"agents", "desktops"},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x62)), nil
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })

	adapter := desktops.NewLocalBrokerAdapter()
	adapter.RegisterBroker(broker.ID, mgr)

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = adapter
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	// Seed two ordinary project-members (Bob = operator, Carol = viewer):
	// project-member has project:read, NOT project:update.
	memberRD, err := st.GetRoleDefinitionByName(ctx, "project-member", store.RoleScopeProject)
	require.NoError(t, err)

	mintMember := func(email, name string) (*store.User, string, string) {
		u := &store.User{
			ID:          uuid.NewString(),
			Email:       email,
			DisplayName: name,
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
		}
		require.NoError(t, st.CreateUser(ctx, u))
		rbID := uuid.NewString()
		_, rbErr := st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               rbID,
			RoleDefinitionID: memberRD.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
		})
		require.NoError(t, rbErr)
		tok, _, tokErr := srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
			UserID:      u.ID,
			Email:       u.Email,
			DisplayName: u.DisplayName,
			Role:        u.Role,
			ClientType:  hub.ClientTypeWeb,
		})
		require.NoError(t, tokErr)
		return u, tok, rbID
	}

	bob, bobToken, bobBindingID := mintMember("bob-member@example.com", "Bob Member")
	carol, carolToken, _ := mintMember("carol-viewer@example.com", "Carol Viewer")

	doReqWithToken := func(token, method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, reqErr := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	dialCorrelated := func(token, desktopID string) (*websocket.Conn, desktop.ObservationMarker) {
		t.Helper()
		wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/api/v1/desktops/" + desktopID + "/stream?" + desktop.ObservationMarkerQueryParam + "=1"
		hdr := http.Header{"Authorization": []string{"Bearer " + token}}
		ws, _, dialErr := websocket.DefaultDialer.Dial(wsURL, hdr)
		require.NoError(t, dialErr)
		t.Cleanup(func() { _ = ws.Close() })
		_, _, err := ws.ReadMessage() // RFB version
		require.NoError(t, err)
		require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("RFB 003.008\n")))
		_, _, err = ws.ReadMessage() // security types
		require.NoError(t, err)
		require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
		_, _, err = ws.ReadMessage() // security result
		require.NoError(t, err)
		require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
		_, _, err = ws.ReadMessage() // ServerInit
		require.NoError(t, err)
		_, _, err = ws.ReadMessage() // initial FramebufferUpdate
		require.NoError(t, err)
		mt, markerBytes, err := ws.ReadMessage() // initial ObservationMarker
		require.NoError(t, err)
		require.Equal(t, websocket.TextMessage, mt)
		var m desktop.ObservationMarker
		require.NoError(t, json.Unmarshal(markerBytes, &m))
		return ws, m
	}

	// Owner creates desktop and enrolls Bob (operator, owner_grant) and Carol (viewer, owner_grant).
	createResp := doReqWithToken(cfg.DevAuthToken, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(),
		Name: "Member Resume Desk",
	})
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	var created desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(createResp.Body).Decode(&created))
	_ = createResp.Body.Close()

	for _, p := range []desktops.AddParticipantRequest{
		{PrincipalID: bob.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator},
		{PrincipalID: carol.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer},
	} {
		r := doReqWithToken(cfg.DevAuthToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", p)
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	// 1. Take with nonexistent connection_id returns 409 target_connection_unavailable
	//    and leaves GET at control_state=paused, active_operator_id="".
	r := doReqWithToken(bobToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: "missing-tab-id",
	})
	assert.Equal(t, http.StatusConflict, r.StatusCode)
	var eb struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(r.Body).Decode(&eb))
	_ = r.Body.Close()
	assert.Equal(t, "target_connection_unavailable", eb.Error.Code)

	getR := doReqWithToken(bobToken, http.MethodGet, "/api/v1/desktops/"+created.ID, nil)
	var state desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(getR.Body).Decode(&state))
	_ = getR.Body.Close()
	assert.Equal(t, desktops.ControlStatePaused, state.ControlState)
	assert.Empty(t, state.ActiveOperatorID)

	// 2. Ordinary project-member Bob (without project:update) connects and resumes
	//    paused desktop via POST /control/take -> 200 OK!
	bobTab1, mBob1 := dialCorrelated(bobToken, created.ID)
	bobTab2, mBob2 := dialCorrelated(bobToken, created.ID)
	_ = bobTab2
	carolWS, mCarol := dialCorrelated(carolToken, created.ID)
	_ = carolWS

	r = doReqWithToken(bobToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: mBob1.ConnectionID,
	})
	require.Equal(t, http.StatusOK, r.StatusCode, "ordinary project-member operator must resume paused desktop without project:update")
	_ = r.Body.Close()

	// 3. Sibling tab of Bob attempting Take while active -> 409 control_occupied.
	r = doReqWithToken(bobToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: mBob2.ConnectionID,
	})
	assert.Equal(t, http.StatusConflict, r.StatusCode)
	require.NoError(t, json.NewDecoder(r.Body).Decode(&eb))
	_ = r.Body.Close()
	assert.Equal(t, "control_occupied", eb.Error.Code)

	// 4. Viewer Carol ack-observation succeeds (200) without granting control.
	_, _, err = carolWS.ReadMessage() // renewed frame after Bob's take
	require.NoError(t, err)
	_, mCarolNewBytes, err := carolWS.ReadMessage()
	require.NoError(t, err)
	var mCarolNew desktop.ObservationMarker
	require.NoError(t, json.Unmarshal(mCarolNewBytes, &mCarolNew))
	_ = mCarol
	ackR := doReqWithToken(carolToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/ack-observation", desktops.AckObservationRequest{
		ConnectionID:      mCarolNew.ConnectionID,
		CorrelationToken:  mCarolNew.CorrelationToken,
		ObservationSeq:    mCarolNew.ObservationSeq,
		SessionGeneration: mCarolNew.SessionGeneration,
		ControlGeneration: mCarolNew.ControlGeneration,
		Width:             mCarolNew.Width,
		Height:            mCarolNew.Height,
	})
	require.Equal(t, http.StatusOK, ackR.StatusCode)
	_ = ackR.Body.Close()

	// 5. Bob disconnects driving tab -> control pauses -> Bob reconnects and resumes again (200).
	require.NoError(t, bobTab1.Close())
	require.Eventually(t, func() bool {
		gr := doReqWithToken(bobToken, http.MethodGet, "/api/v1/desktops/"+created.ID, nil)
		defer func() { _ = gr.Body.Close() }()
		var s desktops.DesktopResponse
		if json.NewDecoder(gr.Body).Decode(&s) != nil {
			return false
		}
		return s.ControlState == desktops.ControlStatePaused && s.ActiveOperatorID == ""
	}, 2*time.Second, 20*time.Millisecond)

	// Take with disconnected bobTab1 connection_id -> 409 target_connection_unavailable.
	r = doReqWithToken(bobToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: mBob1.ConnectionID,
	})
	assert.Equal(t, http.StatusConflict, r.StatusCode)
	require.NoError(t, json.NewDecoder(r.Body).Decode(&eb))
	_ = r.Body.Close()
	assert.Equal(t, "target_connection_unavailable", eb.Error.Code)

	// Take with bobTab2 succeeds (200).
	r = doReqWithToken(bobToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: mBob2.ConnectionID,
	})
	require.Equal(t, http.StatusOK, r.StatusCode)
	_ = r.Body.Close()

	// 6. Owner pauses (200), then remove Bob's project membership -> Bob is rejected (403).
	r = doReqWithToken(cfg.DevAuthToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/pause", nil)
	require.Equal(t, http.StatusOK, r.StatusCode)
	_ = r.Body.Close()

	require.NoError(t, st.DeleteRoleBinding(ctx, bobBindingID))
	r = doReqWithToken(bobToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: mBob2.ConnectionID,
	})
	assert.Equal(t, http.StatusForbidden, r.StatusCode, "removed project member must be rejected with 403")
	_ = r.Body.Close()
}

func TestComponent_RealHubServer_SessionGenerationConvergesOnCaptureRecovery(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{"overrides": map[string]bool{experiments.Desktops: true}})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	proj := &store.Project{
		ID: uuid.NewString(), Name: "real-hub-sessgen", Slug: "real-hub-sessgen",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	broker := &store.RuntimeBroker{
		ID: uuid.NewString(), Name: "flat-sessgen", Slug: "flat-sessgen", Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: proj.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline,
	}))

	src := desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(1024, 768, 1, 0x42))
	adapter := desktops.NewLocalBrokerAdapter()
	adapter.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: broker.ID, TargetID: "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        1,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return src, nil
		},
	}))
	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = adapter
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	doReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, reqErr := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+cfg.DevAuthToken)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}
	getGen := func(id string) int64 {
		t.Helper()
		resp := doReq(http.MethodGet, "/api/v1/desktops/"+id, nil)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var d desktops.DesktopResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
		return d.SessionGeneration
	}

	resp := doReq(http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "SessGen"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var created desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	_ = resp.Body.Close()
	require.EqualValues(t, 1, created.SessionGeneration)

	src.PushFrame(desktop.MakeLiveTestFrame(1024, 768, 2, 0x43))
	assert.EqualValues(t, 2, getGen(created.ID))

	// A late stale report from the retired generation never regresses the Hub.
	src.PushFrame(desktop.MakeLiveTestFrame(1024, 768, 1, 0x44))
	assert.EqualValues(t, 2, getGen(created.ID))

	// An acknowledgment still carrying generation 1 is refused.
	ack := doReq(http.MethodPost, "/api/v1/desktops/"+created.ID+"/control/ack-observation", desktops.AckObservationRequest{
		ConnectionID: "c", CorrelationToken: "t", ObservationSeq: 1, SessionGeneration: 1, ControlGeneration: created.ControlGeneration, Width: 1024, Height: 768,
	})
	defer func() { _ = ack.Body.Close() }()
	assert.Equal(t, http.StatusConflict, ack.StatusCode)
}
