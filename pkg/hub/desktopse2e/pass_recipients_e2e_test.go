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

package desktopse2e

import (
	"bytes"
	"context"
	"encoding/json"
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

func dialHubCorrelatedStream(t *testing.T, baseURL, token, desktopID string) (*websocket.Conn, desktop.ObservationMarker) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/v1/desktops/" + desktopID + "/stream"
	hdr := http.Header{
		"Authorization":                 []string{"Bearer " + token},
		desktop.ObservationMarkerHeader: []string{"1"},
	}
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	require.Equal(t, "1", resp.Header.Get(desktop.ObservationMarkerHeader))

	// RFB 3.8 handshake.
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	mt, ver, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.BinaryMessage, mt)
	require.Equal(t, "RFB 003.008\n", string(ver))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("RFB 003.008\n")))

	_, secTypes, err := ws.ReadMessage()
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(secTypes), 2)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))

	_, secRes, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, []byte{0, 0, 0, 0}, secRes)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))

	_, _, err = ws.ReadMessage() // ServerInit
	require.NoError(t, err)

	// Read initial binary frame + paired ObservationMarker text frame.
	for {
		mt, msg, err := ws.ReadMessage()
		require.NoError(t, err)
		if mt == websocket.TextMessage {
			var marker desktop.ObservationMarker
			require.NoError(t, json.Unmarshal(msg, &marker))
			require.Equal(t, desktop.ObservationMarkerMessageType, marker.Type)
			return ws, marker
		}
	}
}

// TestE2E_RealHubServer_PassRecipients_TabLabels_AndExactConnectionHandoff
// exercises GET /api/v1/desktops/{id}/control/recipients and tightened
// POST /api/v1/desktops/{id}/control/pass through the real *hub.Server
// middleware (including session-only bearer enforcement), SQLite store,
// LocalBrokerAdapter, and SessionMultiplexer.
func TestE2E_RealHubServer_PassRecipients_TabLabels_AndExactConnectionHandoff(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{experiments.Desktops: true},
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	proj := &store.Project{
		ID:     uuid.NewString(),
		Name:   "pass-e2e-proj",
		Slug:   "pass-e2e-proj",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-pass-e2e",
		Slug:   "flat-linux-pass-e2e",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: proj.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline,
	}))

	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	local := desktops.NewLocalBrokerAdapter()
	local.RegisterBroker(broker.ID, mgr)

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = local
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	ownerRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	memberRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	seedUser := func(name, email, userRole, projectRoleID string) (*store.User, string, string) {
		u := &store.User{
			ID:          uuid.NewString(),
			Email:       email,
			DisplayName: name,
			Role:        userRole,
			Status:      store.UserStatusActive,
		}
		require.NoError(t, st.CreateUser(ctx, u))
		bindingID := uuid.NewString()
		_, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               bindingID,
			RoleDefinitionID: projectRoleID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
		})
		require.NoError(t, err)
		tok, _, err := srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
			UserID:      u.ID,
			Email:       u.Email,
			DisplayName: u.DisplayName,
			Role:        u.Role,
			ClientType:  hub.ClientTypeWeb,
		})
		require.NoError(t, err)
		return u, tok, bindingID
	}

	mayaA, tokA, _ := seedUser("Maya Chen", "maya.a@example.com", store.UserRoleMember, ownerRD.ID)
	mayaB, tokB, mayaBBindingID := seedUser("Maya Chen", "maya.b@example.com", store.UserRoleMember, memberRD.ID)
	viewer, tokViewer, _ := seedUser("Sam Viewer", "sam@example.com", store.UserRoleMember, memberRD.ID)
	_ = mayaBBindingID

	doReq := func(token, method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, err := http.NewRequestWithContext(ctx, method, httpSrv.URL+path, &buf)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := httpSrv.Client().Do(req)
		require.NoError(t, err)
		return resp
	}

	// Create desktop as Maya A and enroll Maya B (operator) + Sam (viewer).
	resp := doReq(tokA, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "E2E Pass Desktop"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	for _, p := range []desktops.AddParticipantRequest{
		{PrincipalID: mayaB.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator},
		{PrincipalID: viewer.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer},
	} {
		r := doReq(tokA, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", p)
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	// Open real WebSocket streams through *hub.Server.
	wsA1, mA1 := dialHubCorrelatedStream(t, httpSrv.URL, tokA, d.ID)
	defer func() { _ = wsA1.Close() }()
	wsB1, mB1 := dialHubCorrelatedStream(t, httpSrv.URL, tokB, d.ID)
	defer func() { _ = wsB1.Close() }()
	wsB2, mB2 := dialHubCorrelatedStream(t, httpSrv.URL, tokB, d.ID)
	defer func() { _ = wsB2.Close() }()
	wsV, _ := dialHubCorrelatedStream(t, httpSrv.URL, tokViewer, d.ID)
	defer func() { _ = wsV.Close() }()

	assert.Equal(t, "Maya Chen · Tab 1", mA1.TabLabel)
	assert.Equal(t, "Maya Chen (2) · Tab 1", mB1.TabLabel)
	assert.Equal(t, "Maya Chen (2) · Tab 2", mB2.TabLabel)

	// Maya A takes control on Tab 1.
	takeResp := doReq(tokA, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", desktops.ControlRequest{ConnectionID: mA1.ConnectionID})
	require.Equal(t, http.StatusOK, takeResp.StatusCode)
	var afterTake desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(takeResp.Body).Decode(&afterTake))
	_ = takeResp.Body.Close()

	// POST /control/recipients -> 405 with Allow: GET.
	mna := doReq(tokA, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/recipients", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, mna.StatusCode)
	assert.Equal(t, http.MethodGet, mna.Header.Get("Allow"))
	_ = mna.Body.Close()

	// GET /control/recipients -> 200 with Cache-Control: no-store and exact matching labels.
	recResp := doReq(tokA, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients", nil)
	require.Equal(t, http.StatusOK, recResp.StatusCode)
	assert.Equal(t, "no-store", recResp.Header.Get("Cache-Control"))
	var recBody desktops.PassRecipientsResponse
	require.NoError(t, json.NewDecoder(recResp.Body).Decode(&recBody))
	_ = recResp.Body.Close()

	require.Len(t, recBody.Recipients, 2)
	gotLabels := map[string]string{}
	for _, r := range recBody.Recipients {
		gotLabels[r.ConnectionID] = r.TabLabel
		for _, forbidden := range []string{mayaA.ID, mayaB.ID, r.ConnectionID, "maya.a", "maya.b", "example.com", "@"} {
			assert.NotContains(t, r.TabLabel, forbidden, "tab label must never expose UUIDs or private contact data")
		}
	}
	assert.Equal(t, mB1.TabLabel, gotLabels[mB1.ConnectionID])
	assert.Equal(t, mB2.TabLabel, gotLabels[mB2.ConnectionID])

	// Disconnect Maya B Tab 1 -> Pass to Tab 1 MUST fail 409 without substituting Tab 2.
	_ = wsB1.Close()
	require.Eventually(t, func() bool {
		st, ok := local.StreamStatus(ctx, broker.ID, d.ID)
		return ok && st.ViewerCount == 3
	}, 2*time.Second, 15*time.Millisecond)

	stalePass := doReq(tokA, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", desktops.ControlRequest{
		ExpectedGeneration: &afterTake.ControlGeneration,
		AllocationID:       d.AllocationID,
		TargetPrincipalID:  mayaB.ID,
		ConnectionID:       mB1.ConnectionID,
		FromConnectionID:   mA1.ConnectionID,
	})
	assert.Equal(t, http.StatusConflict, stalePass.StatusCode)
	_ = stalePass.Body.Close()

	// Pass to Maya B Tab 2 -> 200 OK.
	okPass := doReq(tokA, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", desktops.ControlRequest{
		ExpectedGeneration: &afterTake.ControlGeneration,
		AllocationID:       d.AllocationID,
		TargetPrincipalID:  mayaB.ID,
		ConnectionID:       mB2.ConnectionID,
		FromConnectionID:   mA1.ConnectionID,
	})
	require.Equal(t, http.StatusOK, okPass.StatusCode)
	var passed desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(okPass.Body).Decode(&passed))
	_ = okPass.Body.Close()
	assert.Equal(t, mayaB.ID, passed.ActiveOperatorID)

	// Fresh ack-observation required on Maya B Tab 2 before input is accepted.
	alloc, ok := mgr.GetByDesktopID(d.ID)
	require.True(t, ok)
	acc, reason := alloc.Mux.Gate().SubmitInput(mB2.ConnectionID, desktop.InputEvent{
		Kind: desktop.InputKindKey, Keysym: 'x', KeyDown: true, ControlGeneration: passed.ControlGeneration,
	})
	assert.False(t, acc)
	assert.Equal(t, desktop.RejectBlindInput, reason)

	var renewed desktop.ObservationMarker
	for {
		_ = wsB2.SetReadDeadline(time.Now().Add(5 * time.Second))
		mt, msg, err := wsB2.ReadMessage()
		require.NoError(t, err)
		if mt == websocket.TextMessage {
			var m desktop.ObservationMarker
			require.NoError(t, json.Unmarshal(msg, &m))
			if m.ControlGeneration == passed.ControlGeneration {
				renewed = m
				break
			}
		}
	}
	assert.Equal(t, "Maya Chen (2) · Tab 2", renewed.TabLabel)

	ackResp := doReq(tokB, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/ack-observation", desktops.AckObservationRequest{
		ConnectionID:      renewed.ConnectionID,
		CorrelationToken:  renewed.CorrelationToken,
		ObservationSeq:    renewed.ObservationSeq,
		SessionGeneration: renewed.SessionGeneration,
		ControlGeneration: renewed.ControlGeneration,
		Width:             renewed.Width,
		Height:            renewed.Height,
	})
	require.Equal(t, http.StatusOK, ackResp.StatusCode)
	_ = ackResp.Body.Close()

	acc, reason = alloc.Mux.Gate().SubmitInput(mB2.ConnectionID, desktop.InputEvent{
		Kind: desktop.InputKindKey, Keysym: 'x', KeyDown: true, ControlGeneration: passed.ControlGeneration,
	})
	assert.True(t, acc, "expected input accepted after fresh ack (reason=%s)", reason)
}
