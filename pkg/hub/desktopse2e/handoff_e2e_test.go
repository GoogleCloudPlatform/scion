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

func readMarkerForGeneration(t *testing.T, ws *websocket.Conn, gen int64) desktop.ObservationMarker {
	t.Helper()
	for {
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		mt, msg, err := ws.ReadMessage()
		require.NoError(t, err)
		if mt != websocket.TextMessage {
			continue
		}
		var m desktop.ObservationMarker
		require.NoError(t, json.Unmarshal(msg, &m))
		if m.ControlGeneration == gen {
			return m
		}
	}
}

// TestE2E_RealHubServer_MoveControlHere_AndControlRequestQueue drives
// POST /control/move and the /control/requests routes through the real
// *hub.Server (routing, session-only bearer middleware, authz), the SQLite
// store, LocalBrokerAdapter and SessionMultiplexer: a same-human move fences
// the old tab and releases a held Shift, the new tab drives only after its own
// fresh acknowledgment, another human's observing tab can ask for control with
// the request visible to the driver under neutral labels, and a Pass bound to
// a withdrawn request is refused.
func TestE2E_RealHubServer_MoveControlHere_AndControlRequestQueue(t *testing.T) {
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
		Name:   "handoff-e2e-proj",
		Slug:   "handoff-e2e-proj",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-handoff-e2e",
		Slug:   "flat-linux-handoff-e2e",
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

	seedUser := func(name, email, projectRoleID string) (*store.User, string) {
		u := &store.User{
			ID:          uuid.NewString(),
			Email:       email,
			DisplayName: name,
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
		}
		require.NoError(t, st.CreateUser(ctx, u))
		_, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               uuid.NewString(),
			RoleDefinitionID: projectRoleID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
		})
		require.NoError(t, err)
		tok, _, err := srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
			UserID: u.ID, Email: u.Email, DisplayName: u.DisplayName, Role: u.Role, ClientType: hub.ClientTypeWeb,
		})
		require.NoError(t, err)
		return u, tok
	}
	maya, tokMaya := seedUser("Maya Chen", "maya@example.com", ownerRD.ID)
	bob, tokBob := seedUser("bob.builder@example.com", "bob.builder@example.com", memberRD.ID)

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
	decodeDesktop := func(resp *http.Response) desktops.DesktopResponse {
		t.Helper()
		defer func() { _ = resp.Body.Close() }()
		var d desktops.DesktopResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
		return d
	}
	errCode := func(resp *http.Response) string {
		t.Helper()
		defer func() { _ = resp.Body.Close() }()
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return body.Error.Code
	}
	var desktopID string
	ack := func(token string, m desktop.ObservationMarker) {
		t.Helper()
		r := doReq(token, http.MethodPost, "/api/v1/desktops/"+desktopID+"/control/ack-observation", desktops.AckObservationRequest{
			ConnectionID: m.ConnectionID, CorrelationToken: m.CorrelationToken, ObservationSeq: m.ObservationSeq,
			SessionGeneration: m.SessionGeneration, ControlGeneration: m.ControlGeneration, Width: m.Width, Height: m.Height,
		})
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	resp := doReq(tokMaya, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "E2E Handoff Desktop"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	d := decodeDesktop(resp)
	desktopID = d.ID
	r := doReq(tokMaya, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: bob.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, r.StatusCode)
	_ = r.Body.Close()

	wsM1, mM1 := dialHubCorrelatedStream(t, httpSrv.URL, tokMaya, d.ID)
	defer func() { _ = wsM1.Close() }()
	wsM2, mM2 := dialHubCorrelatedStream(t, httpSrv.URL, tokMaya, d.ID)
	defer func() { _ = wsM2.Close() }()
	wsB1, mB1 := dialHubCorrelatedStream(t, httpSrv.URL, tokBob, d.ID)
	defer func() { _ = wsB1.Close() }()
	assert.Equal(t, "Maya Chen · Tab 1", mM1.TabLabel)
	assert.Equal(t, "Maya Chen · Tab 2", mM2.TabLabel)
	assert.Equal(t, "Participant · Tab 1", mB1.TabLabel, "email-shaped IdP name is neutralised end to end")

	alloc, ok := mgr.GetByDesktopID(d.ID)
	require.True(t, ok)
	gate := alloc.Mux.Gate()

	// Maya takes control on Tab 1, acks, and holds Shift_L.
	taken := decodeDesktop(doReq(tokMaya, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", desktops.ControlRequest{ConnectionID: mM1.ConnectionID}))
	rM1 := readMarkerForGeneration(t, wsM1, taken.ControlGeneration)
	ack(tokMaya, rM1)
	acc, reason := gate.SubmitInput(mM1.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: desktop.KeysymShiftL, KeyDown: true, ControlGeneration: taken.ControlGeneration})
	require.True(t, acc, "reason=%s", reason)

	// Status discloses the driving tab only to the same human.
	mine := decodeDesktop(doReq(tokMaya, http.MethodGet, "/api/v1/desktops/"+d.ID, nil))
	assert.Equal(t, mM1.ConnectionID, mine.ActiveDrivingConnectionID)
	assert.Equal(t, "Maya Chen · Tab 1", mine.ActiveOperatorTabLabel)
	theirs := decodeDesktop(doReq(tokBob, http.MethodGet, "/api/v1/desktops/"+d.ID, nil))
	assert.Empty(t, theirs.ActiveDrivingConnectionID)
	assert.Equal(t, "Maya Chen · Tab 1", theirs.ActiveOperatorTabLabel)

	// Occupied ordinary Take by the sibling tab stays denied.
	occupied := doReq(tokMaya, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", desktops.ControlRequest{ConnectionID: mM2.ConnectionID})
	assert.Equal(t, http.StatusConflict, occupied.StatusCode)
	_ = occupied.Body.Close()

	// Bob (another human) may not move Maya's control, and Maya may not move
	// control onto Bob's tab.
	bobMove := doReq(tokBob, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/move", desktops.MoveControlRequest{
		FromConnectionID: mM1.ConnectionID, ToConnectionID: mB1.ConnectionID, ExpectedAllocationID: d.AllocationID,
		ExpectedSessionGeneration: &rM1.SessionGeneration, ExpectedControlGeneration: &taken.ControlGeneration,
	})
	assert.Equal(t, http.StatusConflict, bobMove.StatusCode)
	assert.Equal(t, "not_active_driver", errCode(bobMove))
	crossMove := doReq(tokMaya, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/move", desktops.MoveControlRequest{
		FromConnectionID: mM1.ConnectionID, ToConnectionID: mB1.ConnectionID, ExpectedAllocationID: d.AllocationID,
		ExpectedSessionGeneration: &rM1.SessionGeneration, ExpectedControlGeneration: &taken.ControlGeneration,
	})
	assert.Equal(t, http.StatusConflict, crossMove.StatusCode)
	assert.Equal(t, "target_connection_unavailable", errCode(crossMove))

	// Explicit Move Control Here to Maya Tab 2: Shift released, Tab 1 fenced,
	// Tab 2 blind until its own fresh ack, then lowercase input accepted.
	moved := decodeDesktop(doReq(tokMaya, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/move", desktops.MoveControlRequest{
		FromConnectionID: mM1.ConnectionID, ToConnectionID: mM2.ConnectionID, ExpectedAllocationID: d.AllocationID,
		ExpectedSessionGeneration: &rM1.SessionGeneration, ExpectedControlGeneration: &taken.ControlGeneration,
	}))
	require.Greater(t, moved.ControlGeneration, taken.ControlGeneration)
	require.NotNil(t, moved.ControlAck)
	assert.Contains(t, moved.ControlAck.ReleasedKeysyms, uint32(desktop.KeysymShiftL))
	assert.Equal(t, maya.ID, moved.ActiveOperatorID)
	acc, reason = gate.SubmitInput(mM1.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'q', KeyDown: true, ControlGeneration: moved.ControlGeneration})
	assert.False(t, acc)
	assert.Equal(t, desktop.RejectNotDrivingConnection, reason)
	acc, reason = gate.SubmitInput(mM2.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'z', KeyDown: true, ControlGeneration: moved.ControlGeneration})
	assert.False(t, acc)
	assert.Equal(t, desktop.RejectBlindInput, reason)
	rM2 := readMarkerForGeneration(t, wsM2, moved.ControlGeneration)
	assert.Equal(t, "Maya Chen · Tab 2", rM2.TabLabel)
	ack(tokMaya, rM2)
	acc, reason = gate.SubmitInput(mM2.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'z', KeyDown: true, ControlGeneration: moved.ControlGeneration})
	assert.True(t, acc, "reason=%s", reason)

	// Bob asks for control from Tab 1; the driver sees it under neutral labels.
	askResp := doReq(tokBob, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/requests", desktops.CreateControlRequestRequest{ConnectionID: mB1.ConnectionID})
	require.Equal(t, http.StatusCreated, askResp.StatusCode)
	var cr desktops.ControlRequestResponse
	require.NoError(t, json.NewDecoder(askResp.Body).Decode(&cr))
	_ = askResp.Body.Close()
	assert.Equal(t, "Participant", cr.RequesterDisplayName)
	assert.Equal(t, "Participant · Tab 1", cr.RequesterTabLabel)
	driverView := decodeDesktop(doReq(tokMaya, http.MethodGet, "/api/v1/desktops/"+d.ID, nil))
	require.Len(t, driverView.ControlRequests, 1)
	assert.Equal(t, cr.RequestID, driverView.ControlRequests[0].RequestID)
	raw, err := json.Marshal(driverView)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "bob.builder")

	// Maya may not ask herself; Bob cancels; a Pass bound to the withdrawn
	// request is refused and control stays with Maya Tab 2.
	selfAsk := doReq(tokMaya, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/requests", desktops.CreateControlRequestRequest{ConnectionID: mM1.ConnectionID})
	assert.Equal(t, http.StatusConflict, selfAsk.StatusCode)
	assert.Equal(t, "same_human_driver", errCode(selfAsk))
	cancel := doReq(tokBob, http.MethodDelete, "/api/v1/desktops/"+d.ID+"/control/requests/"+cr.RequestID, nil)
	require.Equal(t, http.StatusOK, cancel.StatusCode)
	_ = cancel.Body.Close()
	stale := doReq(tokMaya, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", desktops.ControlRequest{
		RequestID: cr.RequestID, ToPrincipalID: bob.ID, ToConnectionID: mB1.ConnectionID, FromConnectionID: mM2.ConnectionID,
		ExpectedAllocationID: d.AllocationID, ExpectedSessionGeneration: &rM2.SessionGeneration, ExpectedControlGeneration: &moved.ControlGeneration,
	})
	assert.Equal(t, http.StatusConflict, stale.StatusCode)
	assert.Equal(t, "request_stale", errCode(stale))
	status, ok := local.StreamStatus(ctx, broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, mM2.ConnectionID, status.DrivingConnID)

	// A live request-bound Pass hands control to exactly Bob's tab.
	askResp = doReq(tokBob, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/requests", desktops.CreateControlRequestRequest{ConnectionID: mB1.ConnectionID})
	require.Equal(t, http.StatusCreated, askResp.StatusCode)
	require.NoError(t, json.NewDecoder(askResp.Body).Decode(&cr))
	_ = askResp.Body.Close()
	passed := decodeDesktop(doReq(tokMaya, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", desktops.ControlRequest{
		RequestID: cr.RequestID, ToPrincipalID: bob.ID, ToConnectionID: mB1.ConnectionID, FromConnectionID: mM2.ConnectionID,
		ExpectedAllocationID: d.AllocationID, ExpectedSessionGeneration: &rM2.SessionGeneration, ExpectedControlGeneration: &moved.ControlGeneration,
	}))
	assert.Equal(t, bob.ID, passed.ActiveOperatorID)
	assert.Empty(t, passed.ControlRequests)
	rB1 := readMarkerForGeneration(t, wsB1, passed.ControlGeneration)
	ack(tokBob, rB1)
	acc, reason = gate.SubmitInput(mB1.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'y', KeyDown: true, ControlGeneration: passed.ControlGeneration})
	assert.True(t, acc, "reason=%s", reason)
}
