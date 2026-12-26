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

package desktops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// revokeFixture is a desktop whose active operator drives from a live stream
// and holds the 'a' key.
type revokeFixture struct {
	env   *testEnv
	proj  *store.Project
	d     DesktopResponse
	src   *desktop.SyntheticCaptureSource
	mgr   *desktop.BrokerDesktopManager
	ws    *websocket.Conn
	brkID string
}

func (f *revokeFixture) createDesktop(t *testing.T, owner string) {
	t.Helper()
	resp := f.env.doJSON(t, http.MethodPost, "/api/v1/projects/"+f.proj.ID+"/desktops", owner, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Revoke"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&f.d))
	_ = resp.Body.Close()
}

func (f *revokeFixture) addParticipant(t *testing.T, owner, id, role string) {
	t.Helper()
	resp := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/participants", owner, store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: id, PrincipalKind: store.DesktopPrincipalHuman, Role: role,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
}

// driveAs opens a stream as principal, takes control, acknowledges the
// observation and holds the 'a' key so a revocation has something to release.
func (f *revokeFixture) driveAs(t *testing.T, principal string) {
	t.Helper()
	ws, _, init := dialCorrelatedStream(t, f.env.srv.URL, f.d.ID, principal, store.DesktopPrincipalHuman)
	take := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/take", principal, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	require.Equal(t, http.StatusOK, take.StatusCode)
	_ = take.Body.Close()
	_, m := readStreamFrameAndMarker(t, ws)
	ack := ackStreamMarker(t, f.env, f.d.ID, principal, store.DesktopPrincipalHuman, m)
	require.Equal(t, http.StatusOK, ack.StatusCode)
	_ = ack.Body.Close()
	alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
	require.True(t, ok)
	assertAcceptedEdit(t, alloc.Mux.Gate(), ws, m.ControlGeneration, 'a')
	f.ws = ws
}

func newRevokeFixture(t *testing.T, slug string) *revokeFixture {
	t.Helper()
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, slug, map[string]string{ProjectExperimentOptInLabel: "true"})
	b, src, mgr := env.seedCapturingBroker(t, proj.ID)
	return &revokeFixture{env: env, proj: proj, src: src, mgr: mgr, brkID: b.ID}
}

func requireStreamClosed(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	require.Eventually(t, func() bool {
		_ = ws.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				var ne interface{ Timeout() bool }
				return !(errors.As(err, &ne) && ne.Timeout())
			}
		}
	}, 3*time.Second, 20*time.Millisecond, "stream must be closed")
}

func (f *revokeFixture) requireControlRevoked(t *testing.T, principal string) {
	t.Helper()
	stored, err := f.env.st.GetDesktop(context.Background(), f.d.ID)
	require.NoError(t, err)
	assert.True(t, stored.ControlPaused)
	assert.Empty(t, stored.ActiveOperatorID)
	assert.Empty(t, stored.PendingOperatorID)
	assert.Nil(t, stored.DeletedAt, "desktop is preserved")

	var keyUp bool
	for _, ev := range f.src.InjectedEvents() {
		if ev.Kind == desktop.InputKindKey && ev.Keysym == 'a' && !ev.KeyDown {
			keyUp = true
		}
	}
	assert.True(t, keyUp, "held key must be released on the host")
	alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
	require.True(t, ok)
	assert.True(t, alloc.Mux.Status().ControlPaused)
	assert.Zero(t, alloc.Mux.LiveViewerCount())
}

func requireStreamDial403(t *testing.T, srvURL, desktopID, principal string) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/api/v1/desktops/" + desktopID + "/stream"
	hdr := http.Header{}
	hdr.Set("X-Test-Principal-ID", principal)
	hdr.Set("X-Test-Principal-Kind", store.DesktopPrincipalHuman)
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if ws != nil {
		_ = ws.Close()
	}
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

// Project-member removal revokes the last owner's open stream and active
// control immediately, and reconnecting fails closed.
func TestRevoke_ProjectMemberRemoval_LastOwnerActiveOperator(t *testing.T) {
	f := newRevokeFixture(t, "sec8-member-removal")
	f.createDesktop(t, "owner-1")
	f.driveAs(t, "owner-1")

	f.env.deps.denyProjectAccess("owner-1")
	require.NoError(t, f.env.handler.RevokeProjectMember(context.Background(), f.proj.ID, "owner-1"))

	requireStreamClosed(t, f.ws)
	f.requireControlRevoked(t, "owner-1")
	requireStreamDial403(t, f.env.srv.URL, f.d.ID, "owner-1")
}

// A removed member with no participant row on a desktop is untouched, and
// other participants keep their streams.
func TestRevoke_ProjectMemberRemoval_OnlyAffectsThatPrincipal(t *testing.T) {
	f := newRevokeFixture(t, "sec8-scoped")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "viewer-1", store.DesktopRoleViewer)
	viewerWS, _ := dialAuthenticatedStream(t, f.env.srv.URL, f.d.ID, "viewer-1", store.DesktopPrincipalHuman)

	require.NoError(t, f.env.handler.RevokeProjectMember(context.Background(), f.proj.ID, "stranger"))
	require.NoError(t, f.env.handler.RevokeProjectMember(context.Background(), f.proj.ID, "owner-1"))

	_ = viewerWS.SetWriteDeadline(time.Now().Add(time.Second))
	require.NoError(t, viewerWS.WriteMessage(websocket.PingMessage, nil))
	alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
	require.True(t, ok)
	assert.Equal(t, 1, alloc.Mux.LiveViewerCount())
}

// A caller whose project access disappears without any removal event is
// disconnected by the periodic recheck.
func TestRevoke_PeriodicRecheck_ProjectAccessLoss(t *testing.T) {
	old := streamRevalidateInterval
	streamRevalidateInterval = 50 * time.Millisecond
	t.Cleanup(func() { streamRevalidateInterval = old })

	f := newRevokeFixture(t, "sec8-periodic")
	f.createDesktop(t, "owner-1")
	f.driveAs(t, "owner-1")

	f.env.deps.denyProjectAccess("owner-1")
	requireStreamClosed(t, f.ws)
	require.Eventually(t, func() bool {
		d, err := f.env.st.GetDesktop(context.Background(), f.d.ID)
		return err == nil && d.ControlPaused && d.ActiveOperatorID == ""
	}, 3*time.Second, 20*time.Millisecond)
	f.requireControlRevoked(t, "owner-1")
}

// Turning hub.desktops off closes already-open streams, not just new dials.
func TestRevoke_FlagOff_ClosesOpenStreams(t *testing.T) {
	old := streamRevalidateInterval
	streamRevalidateInterval = 50 * time.Millisecond
	t.Cleanup(func() { streamRevalidateInterval = old })

	f := newRevokeFixture(t, "flag-off-stream")
	f.createDesktop(t, "owner-1")
	f.driveAs(t, "owner-1")

	f.env.deps.setGlobalEnabled(false)
	requireStreamClosed(t, f.ws)
	f.requireControlRevoked(t, "owner-1")

	wsURL := "ws" + strings.TrimPrefix(f.env.srv.URL, "http") + "/api/v1/desktops/" + f.d.ID + "/stream"
	hdr := http.Header{}
	hdr.Set("X-Test-Principal-ID", "owner-1")
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	require.Error(t, err)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// Revoking an active operator through DELETE /participants closes the stream,
// pauses control, releases held keys and rejects later input.
func TestRevoke_RemoveParticipant_ActiveOperator(t *testing.T) {
	f := newRevokeFixture(t, "revoke-active")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)
	f.driveAs(t, "op-1")

	resp := f.env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+f.d.ID+"/participants/op-1", "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	_ = resp.Body.Close()
	assert.Equal(t, true, body["revoked"])

	requireStreamClosed(t, f.ws)
	f.requireControlRevoked(t, "op-1")
	requireStreamDial403(t, f.env.srv.URL, f.d.ID, "op-1")

	// Input from the closed connection cannot reach the host.
	before := len(f.src.InjectedEvents())
	_ = f.ws.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'z'))
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, before, len(f.src.InjectedEvents()))
}

// Demoting an active operator to viewer closes nothing it should keep, but
// pauses control, releases held keys and rejects later input.
func TestRevoke_DemoteActiveOperatorToViewer(t *testing.T) {
	f := newRevokeFixture(t, "revoke-demote")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)
	f.driveAs(t, "op-1")

	f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleViewer)

	stored, err := f.env.st.GetDesktop(context.Background(), f.d.ID)
	require.NoError(t, err)
	assert.True(t, stored.ControlPaused)
	assert.Empty(t, stored.ActiveOperatorID)
	var keyUp bool
	for _, ev := range f.src.InjectedEvents() {
		if ev.Kind == desktop.InputKindKey && ev.Keysym == 'a' && !ev.KeyDown {
			keyUp = true
		}
	}
	assert.True(t, keyUp, "held key must be released")

	before := len(f.src.InjectedEvents())
	_ = f.ws.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'z'))
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, before, len(f.src.InjectedEvents()), "demoted operator input must be rejected")
}

// A pending pass target is revoked too: the pending claim is cancelled.
func TestRevoke_RemoveParticipant_PendingTarget(t *testing.T) {
	f := newRevokeFixture(t, "revoke-pending")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "op-2", store.DesktopRoleOperator)

	cur, err := f.env.st.GetDesktop(context.Background(), f.d.ID)
	require.NoError(t, err)
	_, err = f.env.st.AdvanceDesktopControl(context.Background(), f.d.ID, cur.ControlGeneration, store.DesktopControlUpdate{
		PendingOperatorID:   "op-2",
		PendingOperatorKind: store.DesktopPrincipalHuman,
		ControlPaused:       true,
		Status:              store.DesktopStatusPaused,
	})
	require.NoError(t, err)

	resp := f.env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+f.d.ID+"/participants/op-2", "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	stored, err := f.env.st.GetDesktop(context.Background(), f.d.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.PendingOperatorID)
	assert.True(t, stored.ControlPaused)
}

type failDisconnectAdapter struct {
	BrokerAdapter
}

func (failDisconnectAdapter) DisconnectPrincipal(ctx context.Context, brokerID, desktopID, principalID string) error {
	return errors.New("injected host disconnect failure")
}

// A failed host disconnect is never reported as a confirmed revocation.
func TestRevoke_RemoveParticipant_HostDisconnectFailureNotConfirmed(t *testing.T) {
	f := newRevokeFixture(t, "revoke-host-fail")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "viewer-1", store.DesktopRoleViewer)
	f.env.deps.setAdapter(failDisconnectAdapter{BrokerAdapter: f.env.adapter})

	resp := f.env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+f.d.ID+"/participants/viewer-1", "owner-1", store.DesktopPrincipalHuman, nil)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	var body struct {
		Revoked bool `json:"revoked"`
		Removed bool `json:"removed"`
		Error   struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	assert.False(t, body.Revoked)
	assert.True(t, body.Removed)
	assert.Equal(t, "host_revocation_unconfirmed", body.Error.Code)

	// RevokeProjectMember surfaces the same failure to the Hub hook.
	f.addParticipant(t, "owner-1", "viewer-2", store.DesktopRoleViewer)
	assert.Error(t, f.env.handler.RevokeProjectMember(context.Background(), f.proj.ID, "viewer-2"))
}
