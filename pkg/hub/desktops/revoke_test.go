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

package desktops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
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
	f.env.seedUser(t, id)
	resp := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/participants", owner, store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: id, PrincipalKind: store.DesktopPrincipalHuman, Role: role,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
}

type expectedObservationTarget struct {
	allocationID string
	connectionID string
	obsSeq       uint64
	sessionGen   int64
	controlGen   int64
}

// readRequiredObservationMarker reads (binary frame, text marker) pairs from ws
// under one single absolute deadline until the exact expected post-take target
// arrives. It validates identity, shape, session generation, and future or
// inconsistent sequence/control fields before discarding only strictly older
// superseded pairs, and never prints raw correlation tokens or whole markers.
func readRequiredObservationMarker(t *testing.T, ws *websocket.Conn, want expectedObservationTarget, timeout time.Duration) ([]byte, desktop.ObservationMarker, int) {
	t.Helper()
	require.NotEmpty(t, want.allocationID, "expected allocation_id must be nonempty")
	require.NotEmpty(t, want.connectionID, "expected connection_id must be nonempty")
	require.NotZero(t, want.obsSeq, "expected observation_seq must be positive")

	deadline := time.Now().Add(timeout)
	require.NoError(t, ws.SetReadDeadline(deadline))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()

	var frame []byte
	var sawBinary bool
	discarded := 0
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(t, err, "stream read failed before required observation marker (want obs_seq=%d session_gen=%d control_gen=%d)",
			want.obsSeq, want.sessionGen, want.controlGen)
		require.False(t, time.Now().After(deadline), "single absolute deadline expired waiting for required observation marker")

		if mt == websocket.BinaryMessage {
			require.NotEmpty(t, data, "binary frame payload must be nonempty")
			frame = data
			sawBinary = true
			continue
		}
		require.Equal(t, websocket.TextMessage, mt, "expected binary frame or text observation marker")
		require.True(t, sawBinary, "expected at least one binary frame before observation marker")

		var m desktop.ObservationMarker
		require.NoError(t, json.Unmarshal(data, &m), "failed to decode observation marker")

		// Check identity, shape, session, and future/inconsistent fields BEFORE
		// discarding strictly older sequences.
		require.Equal(t, desktop.ObservationMarkerMessageType, m.Type, "unexpected marker message type")
		require.NotEmpty(t, m.AllocationID, "marker allocation_id must be nonempty")
		require.Equal(t, want.allocationID, m.AllocationID, "marker allocation_id mismatch")
		require.NotEmpty(t, m.ConnectionID, "marker connection_id must be nonempty")
		require.Equal(t, want.connectionID, m.ConnectionID, "marker connection_id mismatch")
		require.NotZero(t, m.ObservationSeq, "marker observation_seq must be positive")
		require.NotZero(t, m.Width, "marker width must be positive")
		require.NotZero(t, m.Height, "marker height must be positive")
		require.NotEmpty(t, m.CorrelationToken, "marker correlation_token must be present")
		require.Equal(t, want.sessionGen, m.SessionGeneration,
			"unexpected session_generation (got=%d want=%d)", m.SessionGeneration, want.sessionGen)
		require.LessOrEqual(t, m.ObservationSeq, want.obsSeq,
			"unexpected future observation_seq (got=%d want=%d)", m.ObservationSeq, want.obsSeq)
		require.LessOrEqual(t, m.ControlGeneration, want.controlGen,
			"unexpected future control_generation (got=%d want=%d)", m.ControlGeneration, want.controlGen)

		if m.ObservationSeq == want.obsSeq {
			require.Equal(t, want.controlGen, m.ControlGeneration,
				"inconsistent control_generation for required observation_seq (obs_seq=%d got_ctrl=%d want_ctrl=%d)",
				m.ObservationSeq, m.ControlGeneration, want.controlGen)
			return frame, m, discarded
		}

		// Discard only demonstrably superseded strictly older positive sequences
		// at equal or earlier control generation.
		discarded++
		frame = nil
		sawBinary = false
	}
}

// driveAs opens a stream as principal, takes control, acknowledges the
// observation and holds the 'a' key so a revocation has something to release.
func (f *revokeFixture) driveAs(t *testing.T, principal string) {
	t.Helper()
	ws, _, init := dialCorrelatedStream(t, f.env.srv.URL, f.d.ID, principal, store.DesktopPrincipalHuman)
	require.NotEmpty(t, init.ConnectionID, "initial observation marker must carry nonempty connection_id")

	take := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/take", principal, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	require.Equal(t, http.StatusOK, take.StatusCode)
	var afterTake DesktopResponse
	require.NoError(t, json.NewDecoder(take.Body).Decode(&afterTake))
	_ = take.Body.Close()

	alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
	require.True(t, ok)
	require.NotEmpty(t, afterTake.AllocationID, "take response must carry nonempty allocation_id")
	require.Equal(t, alloc.Mux.Gate().InstanceID(), afterTake.AllocationID, "take response allocation_id must match gate instance")

	_, requiredObsSeq, gateSessGen, gateCtrlGen := alloc.Mux.Gate().ViewerNeedsRenewal(init.ConnectionID)
	require.NotZero(t, requiredObsSeq, "viewer must remain registered on gate after control take")
	require.Equal(t, gateSessGen, afterTake.SessionGeneration, "take response session_generation must match gate")
	require.Equal(t, gateCtrlGen, afterTake.ControlGeneration, "take response control_generation must match gate")

	_, m, _ := readRequiredObservationMarker(t, ws, expectedObservationTarget{
		allocationID: afterTake.AllocationID,
		connectionID: init.ConnectionID,
		obsSeq:       requiredObsSeq,
		sessionGen:   gateSessGen,
		controlGen:   gateCtrlGen,
	}, 3*time.Second)

	ack := ackStreamMarker(t, f.env, f.d.ID, principal, store.DesktopPrincipalHuman, m)
	require.Equal(t, http.StatusOK, ack.StatusCode)
	_ = ack.Body.Close()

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
				return !errors.As(err, &ne) || !ne.Timeout()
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
	f := newRevokeFixture(t, "sec8-periodic")
	f.env.handler.streamRevalidate = 50 * time.Millisecond // set before any stream is served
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
	f := newRevokeFixture(t, "flag-off-stream")
	f.env.handler.streamRevalidate = 50 * time.Millisecond // set before any stream is served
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

// hostFaultAdapter fails selected host calls on demand.
type hostFaultAdapter struct {
	BrokerAdapter
	failPause      bool
	failRoleUpdate bool
}

func (a *hostFaultAdapter) PauseAndAckControl(ctx context.Context, brokerID, desktopID, allocationID string, newControlGen int64) (desktop.ControlAck, error) {
	if a.failPause {
		return desktop.ControlAck{}, errors.New("injected host pause failure")
	}
	return a.BrokerAdapter.PauseAndAckControl(ctx, brokerID, desktopID, allocationID, newControlGen)
}

func (a *hostFaultAdapter) UpdatePrincipalRole(ctx context.Context, brokerID, desktopID, principalID, newRole string) error {
	if a.failRoleUpdate {
		return errors.New("injected host role update failure")
	}
	return a.BrokerAdapter.UpdatePrincipalRole(ctx, brokerID, desktopID, principalID, newRole)
}

// advanceFailStore fails AdvanceDesktopControl with a non-conflict error.
type advanceFailStore struct {
	store.Store
}

func (advanceFailStore) AdvanceDesktopControl(ctx context.Context, id string, expectedGen int64, update store.DesktopControlUpdate) (*store.Desktop, error) {
	return nil, errors.New("injected store failure")
}

type unconfirmedBody struct {
	Revoked bool `json:"revoked"`
	Removed bool `json:"removed"`
	Error   struct {
		Code string `json:"code"`
	} `json:"error"`
}

func decodeUnconfirmed(t *testing.T, resp *http.Response) unconfirmedBody {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var b unconfirmedBody
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&b))
	return b
}

func (f *revokeFixture) deleteParticipant(t *testing.T, id string) *http.Response {
	t.Helper()
	return f.env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+f.d.ID+"/participants/"+id, "owner-1", store.DesktopPrincipalHuman, nil)
}

func (f *revokeFixture) setRole(t *testing.T, id, role string) *http.Response {
	t.Helper()
	return f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: id, PrincipalKind: store.DesktopPrincipalHuman, Role: role,
	})
}

// A host pause acknowledgment failure on revoking an active operator is not
// reported as a confirmed revocation.
func TestRevoke_RemoveActiveOperator_HostPauseFailureNotConfirmed(t *testing.T) {
	f := newRevokeFixture(t, "revoke-pause-fail-delete")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)
	f.driveAs(t, "op-1")
	f.env.deps.setAdapter(&hostFaultAdapter{BrokerAdapter: f.env.adapter, failPause: true})

	resp := f.deleteParticipant(t, "op-1")
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	body := decodeUnconfirmed(t, resp)
	assert.False(t, body.Revoked)
	assert.True(t, body.Removed)
	assert.Equal(t, "host_revocation_unconfirmed", body.Error.Code)
}

// A host pause acknowledgment failure on demoting an active operator answers
// 502 rather than 200.
func TestRevoke_DemoteActiveOperator_HostPauseFailureNotConfirmed(t *testing.T) {
	f := newRevokeFixture(t, "revoke-pause-fail-demote")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)
	f.driveAs(t, "op-1")
	f.env.deps.setAdapter(&hostFaultAdapter{BrokerAdapter: f.env.adapter, failPause: true})

	resp := f.setRole(t, "op-1", store.DesktopRoleViewer)
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	body := decodeUnconfirmed(t, resp)
	assert.Equal(t, "host_revocation_unconfirmed", body.Error.Code)
}

// activeOperatorWithFailingStorePause returns a fixture whose active operator
// "op-1" is driving, with the store failing every control advance. Each caller
// gets a fresh fixture: a revoke closes the stream, and the host pause that
// follows converges the Hub row, so a second revoke would find nothing active.
func activeOperatorWithFailingStorePause(t *testing.T, slug string) *revokeFixture {
	t.Helper()
	f := newRevokeFixture(t, slug)
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)
	f.driveAs(t, "op-1")
	orig := f.env.deps.Store()
	f.env.deps.setStore(advanceFailStore{Store: orig})
	t.Cleanup(func() { f.env.deps.setStore(orig) })
	return f
}

// A non-conflict store failure while pausing control is surfaced on demotion
// instead of being swallowed.
func TestRevoke_StorePauseFailure_DemotionNotSwallowed(t *testing.T) {
	f := activeOperatorWithFailingStorePause(t, "revoke-store-fail-demote")
	resp := f.setRole(t, "op-1", store.DesktopRoleViewer)
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	body := decodeUnconfirmed(t, resp)
	assert.Equal(t, "host_revocation_unconfirmed", body.Error.Code)
}

// ... on participant removal.
func TestRevoke_StorePauseFailure_RemovalNotSwallowed(t *testing.T) {
	f := activeOperatorWithFailingStorePause(t, "revoke-store-fail-delete")
	resp := f.deleteParticipant(t, "op-1")
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	body := decodeUnconfirmed(t, resp)
	assert.False(t, body.Revoked)
	assert.True(t, body.Removed)
	assert.Equal(t, "host_revocation_unconfirmed", body.Error.Code)
}

// ... and to the Hub's project-member-removal hook.
func TestRevoke_StorePauseFailure_ProjectMemberRemovalNotSwallowed(t *testing.T) {
	f := activeOperatorWithFailingStorePause(t, "revoke-store-fail-member")
	assert.Error(t, f.env.handler.RevokeProjectMember(context.Background(), f.proj.ID, "op-1"))
}

// A failed host role update fails a demotion closed (502) but does not fail a
// promotion, whose stale lower host role grants nothing extra.
func TestRevoke_HostRoleUpdateFailure_DemotionFailsPromotionSucceeds(t *testing.T) {
	f := newRevokeFixture(t, "revoke-role-update-fail")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)
	f.addParticipant(t, "owner-1", "viewer-1", store.DesktopRoleViewer)
	f.env.deps.setAdapter(&hostFaultAdapter{BrokerAdapter: f.env.adapter, failRoleUpdate: true})

	resp := f.setRole(t, "op-1", store.DesktopRoleViewer)
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	body := decodeUnconfirmed(t, resp)
	assert.Equal(t, "host_revocation_unconfirmed", body.Error.Code)

	resp = f.setRole(t, "viewer-1", store.DesktopRoleOperator)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
}

const (
	defaultStackSampleInitBytes = 1 << 20
	defaultStackSampleMaxBytes  = 32 << 20
)

var errStackBufferCapExceeded = errors.New("runtime.Stack buffer cap exceeded before complete capture")

// countStackMatches captures a complete, non-truncated all-goroutine stack dump
// starting at initBytes and doubling up to maxBytes, returning the number of
// occurrences of needle. It fails explicitly with errStackBufferCapExceeded if
// maxBytes is reached without a complete read (n < len(buf)), and never counts
// a partial/truncated buffer or logs raw stack output.
func countStackMatches(needle string, initBytes, maxBytes int) (int, error) {
	if initBytes <= 0 || maxBytes < initBytes {
		return 0, fmt.Errorf("invalid stack sample bounds: init=%d max=%d", initBytes, maxBytes)
	}
	size := initBytes
	for {
		buf := make([]byte, size)
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Count(string(buf[:n]), needle), nil
		}
		if size >= maxBytes {
			return 0, fmt.Errorf("%w (cap=%d bytes)", errStackBufferCapExceeded, maxBytes)
		}
		next := size * 2
		if next > maxBytes || next < size {
			next = maxBytes
		}
		size = next
	}
}

// Closing a stream while the access watcher is ticking ends the watcher before
// the handler returns: no watcher goroutine outlives its stream or the server.
func TestRevoke_StreamTeardownStopsAccessWatcher(t *testing.T) {
	f := newRevokeFixture(t, "watcher-teardown")
	f.env.handler.streamRevalidate = 10 * time.Millisecond // set before any stream is served
	f.createDesktop(t, "owner-1")
	f.driveAs(t, "owner-1")

	watchers := func() (int, error) {
		return countStackMatches("(*Handlers).watchStreamAccess", defaultStackSampleInitBytes, defaultStackSampleMaxBytes)
	}
	initial, err := watchers()
	require.NoError(t, err, "complete stack capture for initial watcher count")
	require.Equal(t, 1, initial, "one watcher per open stream")

	time.Sleep(50 * time.Millisecond) // let several ticks run before teardown
	require.NoError(t, f.ws.Close())
	// The upgraded connection is hijacked, so the server does not wait for it;
	// the watcher must still stop once the stream handler returns.
	var pollErrMu sync.Mutex
	var pollErr error
	require.Eventually(t, func() bool {
		n, wErr := watchers()
		if wErr != nil {
			pollErrMu.Lock()
			pollErr = wErr
			pollErrMu.Unlock()
			return true
		}
		return n == 0
	}, 3*time.Second, 10*time.Millisecond, "watcher stopped with the stream")
	pollErrMu.Lock()
	capturedPollErr := pollErr
	pollErrMu.Unlock()
	require.NoError(t, capturedPollErr, "complete stack capture during teardown poll")

	f.env.srv.Close()
	afterClose, err := watchers()
	require.NoError(t, err, "complete stack capture after server close")
	assert.Zero(t, afterClose, "no watcher after server close")
}

// Deterministic control: starting from a deliberately tiny initial buffer (64 B)
// forces countStackMatches to double repeatedly until a complete capture
// succeeds and finds the live watcher.
func TestRevoke_CountStackMatches_GrowsFromSmallInitialBuffer(t *testing.T) {
	f := newRevokeFixture(t, "watcher-stack-grow")
	f.env.handler.streamRevalidate = 10 * time.Millisecond
	f.createDesktop(t, "owner-1")
	f.driveAs(t, "owner-1")

	count, err := countStackMatches("(*Handlers).watchStreamAccess", 64, defaultStackSampleMaxBytes)
	require.NoError(t, err, "helper must grow from 64 B initial buffer to a complete stack capture")
	require.Equal(t, 1, count, "grown complete stack capture must observe the live watcher")

	require.NoError(t, f.ws.Close())
	var pollErrMu sync.Mutex
	var pollErr error
	require.Eventually(t, func() bool {
		n, wErr := countStackMatches("(*Handlers).watchStreamAccess", 64, defaultStackSampleMaxBytes)
		if wErr != nil {
			pollErrMu.Lock()
			pollErr = wErr
			pollErrMu.Unlock()
			return true
		}
		return n == 0
	}, 3*time.Second, 10*time.Millisecond, "watcher stopped with the stream")
	pollErrMu.Lock()
	capturedPollErr := pollErr
	pollErrMu.Unlock()
	require.NoError(t, capturedPollErr, "complete stack capture during teardown poll")
}

// Deterministic control: when the hard buffer cap is exhausted before a
// complete stack capture, countStackMatches fails explicitly and never counts
// matches present in the truncated partial buffer.
func TestRevoke_CountStackMatches_FailsExplicitlyAtCap(t *testing.T) {
	count, err := countStackMatches("goroutine", 64, 128)
	require.ErrorIs(t, err, errStackBufferCapExceeded)
	assert.Zero(t, count, "truncated partial buffer must never be counted")
}

type sanitizedAckErrBody struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func decodeSanitizedAckErrCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var b sanitizedAckErrBody
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&b))
	return b.Error.Code
}

func sanitizedMarkerSummary(m, base desktop.ObservationMarker) string {
	return fmt.Sprintf(
		"obs_seq=%d (rel %+d), session_gen=%d (rel %+d), control_gen=%d (rel %+d), same_conn=%t, token_present=%t",
		m.ObservationSeq, int64(m.ObservationSeq)-int64(base.ObservationSeq),
		m.SessionGeneration, m.SessionGeneration-base.SessionGeneration,
		m.ControlGeneration, m.ControlGeneration-base.ControlGeneration,
		m.ConnectionID == base.ConnectionID,
		m.CorrelationToken != "",
	)
}

func assertBlockedEdit(t *testing.T, gate *desktop.InputGate, src *desktop.SyntheticCaptureSource, ws *websocket.Conn, controlGen int64, key uint32) {
	t.Helper()
	before := gate.MetricsSnapshot()[controlGen]
	beforeInjected := len(src.InjectedEvents())
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, key)))
	require.Eventually(t, func() bool {
		return gate.MetricsSnapshot()[controlGen].Rejected == before.Rejected+1
	}, 2*time.Second, 15*time.Millisecond, "input must be rejected while observation is unacknowledged")
	after := gate.MetricsSnapshot()[controlGen]
	assert.Equal(t, before.Accepted, after.Accepted, "blocked input must not be accepted")
	assert.Equal(t, beforeInjected, len(src.InjectedEvents()), "blocked input must not reach capture source")
}

func requireKeyDownInjected(t *testing.T, src *desktop.SyntheticCaptureSource, key uint32) {
	t.Helper()
	for _, ev := range src.InjectedEvents() {
		if ev.Kind == desktop.InputKindKey && ev.Keysym == key && ev.KeyDown {
			return
		}
	}
	t.Fatalf("expected key-down event for keysym %d to be injected", key)
}

// Verifies that readRequiredObservationMarker discards unread strictly older
// pairs queued ahead of the required fresh pair under one absolute deadline —
// covering both pre-take staleness and same-generation supersession — then
// acknowledges once (200), injects held 'a', and preserves demotion 502.
func TestRevoke_DriveAsSelector_DiscardsUnreadStalePairs(t *testing.T) {
	t.Run("PreTakeStaleAheadOfFresh", func(t *testing.T) {
		f := newRevokeFixture(t, "revoke-selector-pretake")
		f.createDesktop(t, "owner-1")
		f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)

		ws, _, initMarker := dialCorrelatedStream(t, f.env.srv.URL, f.d.ID, "op-1", store.DesktopPrincipalHuman)
		alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
		require.True(t, ok)

		// Induce an unread pre-take renewal pair on ws before POST /control/take.
		alloc.Mux.RequireFreshObservation()
		require.Eventually(t, func() bool {
			needs, _, _, _ := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
			return !needs
		}, 2*time.Second, 10*time.Millisecond, "pre-take renewal write must complete before take")

		takeResp := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/take", "op-1", store.DesktopPrincipalHuman, ControlRequest{
			ConnectionID: initMarker.ConnectionID,
		})
		require.Equal(t, http.StatusOK, takeResp.StatusCode)
		var afterTake DesktopResponse
		require.NoError(t, json.NewDecoder(takeResp.Body).Decode(&afterTake))
		_ = takeResp.Body.Close()

		_, requiredObsSeq, gateSessGen, gateCtrlGen := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
		require.NotZero(t, requiredObsSeq)
		require.Equal(t, gateSessGen, afterTake.SessionGeneration)
		require.Equal(t, gateCtrlGen, afterTake.ControlGeneration)

		_, fresh, discarded := readRequiredObservationMarker(t, ws, expectedObservationTarget{
			allocationID: afterTake.AllocationID,
			connectionID: initMarker.ConnectionID,
			obsSeq:       requiredObsSeq,
			sessionGen:   gateSessGen,
			controlGen:   gateCtrlGen,
		}, 3*time.Second)
		require.Equal(t, 1, discarded, "selector must discard exactly the one unread pre-take pair")

		ack := ackStreamMarker(t, f.env, f.d.ID, "op-1", store.DesktopPrincipalHuman, fresh)
		require.Equal(t, http.StatusOK, ack.StatusCode)
		_ = ack.Body.Close()
		t.Logf("selector pre-take stale discarded=%d selected=[%s]", discarded, sanitizedMarkerSummary(fresh, initMarker))

		assertAcceptedEdit(t, alloc.Mux.Gate(), ws, fresh.ControlGeneration, 'a')
		requireKeyDownInjected(t, f.src, 'a')

		orig := f.env.deps.Store()
		f.env.deps.setStore(advanceFailStore{Store: orig})
		t.Cleanup(func() { f.env.deps.setStore(orig) })

		resp := f.setRole(t, "op-1", store.DesktopRoleViewer)
		assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
		body := decodeUnconfirmed(t, resp)
		assert.Equal(t, "host_revocation_unconfirmed", body.Error.Code)
	})

	t.Run("SameGenerationStaleAheadOfFresh", func(t *testing.T) {
		f := newRevokeFixture(t, "revoke-selector-samegen")
		f.createDesktop(t, "owner-1")
		f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)

		ws, _, initMarker := dialCorrelatedStream(t, f.env.srv.URL, f.d.ID, "op-1", store.DesktopPrincipalHuman)
		alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
		require.True(t, ok)

		takeResp := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/take", "op-1", store.DesktopPrincipalHuman, ControlRequest{
			ConnectionID: initMarker.ConnectionID,
		})
		require.Equal(t, http.StatusOK, takeResp.StatusCode)
		var afterTake DesktopResponse
		require.NoError(t, json.NewDecoder(takeResp.Body).Decode(&afterTake))
		_ = takeResp.Body.Close()

		// Wait for the first post-take marker to finish writing (still unread on ws),
		// then induce a same-generation renewal so ws holds two pairs at the SAME
		// (session_gen, control_gen) with strictly increasing obs_seq.
		require.Eventually(t, func() bool {
			needs, _, _, _ := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
			return !needs
		}, 2*time.Second, 10*time.Millisecond, "first post-take renewal write must complete")

		alloc.Mux.RequireFreshObservation()
		_, requiredObsSeq, gateSessGen, gateCtrlGen := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
		require.NotZero(t, requiredObsSeq)
		require.Equal(t, gateSessGen, afterTake.SessionGeneration)
		require.Equal(t, gateCtrlGen, afterTake.ControlGeneration)

		_, fresh, discarded := readRequiredObservationMarker(t, ws, expectedObservationTarget{
			allocationID: afterTake.AllocationID,
			connectionID: initMarker.ConnectionID,
			obsSeq:       requiredObsSeq,
			sessionGen:   gateSessGen,
			controlGen:   gateCtrlGen,
		}, 3*time.Second)
		require.Equal(t, 1, discarded, "selector must discard the superseded same-generation pair")

		ack := ackStreamMarker(t, f.env, f.d.ID, "op-1", store.DesktopPrincipalHuman, fresh)
		require.Equal(t, http.StatusOK, ack.StatusCode)
		_ = ack.Body.Close()
		t.Logf("selector same-gen stale discarded=%d selected=[%s]", discarded, sanitizedMarkerSummary(fresh, initMarker))

		assertAcceptedEdit(t, alloc.Mux.Gate(), ws, fresh.ControlGeneration, 'a')
		requireKeyDownInjected(t, f.src, 'a')
	})
}

// Explicit negative control: a stale pre-take marker is rejected with 409
// observation_not_ready and keeps input blocked; the subsequent fresh post-take
// marker on the same connection succeeds (200), injects held 'a', and preserves
// 502 host_revocation_unconfirmed on demotion.
func TestRevoke_ObservationAck_StalePreTakeRejectedThenFreshAccepted(t *testing.T) {
	f := newRevokeFixture(t, "revoke-stale-pretake-ctrl")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)

	ws, _, initMarker := dialCorrelatedStream(t, f.env.srv.URL, f.d.ID, "op-1", store.DesktopPrincipalHuman)
	alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
	require.True(t, ok)

	alloc.Mux.RequireFreshObservation()
	require.Eventually(t, func() bool {
		needs, _, _, _ := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
		return !needs
	}, 2*time.Second, 10*time.Millisecond, "pre-take renewal write must complete before take")

	takeResp := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/take", "op-1", store.DesktopPrincipalHuman, ControlRequest{
		ConnectionID: initMarker.ConnectionID,
	})
	require.Equal(t, http.StatusOK, takeResp.StatusCode)
	var afterTake DesktopResponse
	require.NoError(t, json.NewDecoder(takeResp.Body).Decode(&afterTake))
	_ = takeResp.Body.Close()

	// Consume and submit the queued pre-take marker directly to verify 409 + blocked input.
	_, staleMarker := readStreamFrameAndMarker(t, ws)
	require.Equal(t, initMarker.ConnectionID, staleMarker.ConnectionID)
	require.Less(t, staleMarker.ControlGeneration, afterTake.ControlGeneration)

	staleAck := ackStreamMarker(t, f.env, f.d.ID, "op-1", store.DesktopPrincipalHuman, staleMarker)
	staleCode := decodeSanitizedAckErrCode(t, staleAck)
	t.Logf("stale pre-take ack: http_status=%d error_code=%q marker=[%s] target_control_gen=%d (rel %+d)",
		staleAck.StatusCode, staleCode, sanitizedMarkerSummary(staleMarker, initMarker),
		afterTake.ControlGeneration, afterTake.ControlGeneration-initMarker.ControlGeneration)
	assert.Equal(t, http.StatusConflict, staleAck.StatusCode)
	assert.Equal(t, "observation_not_ready", staleCode)
	assertBlockedEdit(t, alloc.Mux.Gate(), f.src, ws, afterTake.ControlGeneration, 'a')

	// Select and acknowledge the fresh post-take marker on the same connection.
	_, requiredObsSeq, gateSessGen, gateCtrlGen := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
	require.NotZero(t, requiredObsSeq)
	_, freshMarker, discarded := readRequiredObservationMarker(t, ws, expectedObservationTarget{
		allocationID: afterTake.AllocationID,
		connectionID: initMarker.ConnectionID,
		obsSeq:       requiredObsSeq,
		sessionGen:   gateSessGen,
		controlGen:   gateCtrlGen,
	}, 3*time.Second)
	require.Equal(t, 0, discarded)

	freshAck := ackStreamMarker(t, f.env, f.d.ID, "op-1", store.DesktopPrincipalHuman, freshMarker)
	require.Equal(t, http.StatusOK, freshAck.StatusCode)
	_ = freshAck.Body.Close()
	t.Logf("fresh post-take ack: http_status=%d marker=[%s]", freshAck.StatusCode, sanitizedMarkerSummary(freshMarker, initMarker))

	assertAcceptedEdit(t, alloc.Mux.Gate(), ws, freshMarker.ControlGeneration, 'a')
	requireKeyDownInjected(t, f.src, 'a')

	orig := f.env.deps.Store()
	f.env.deps.setStore(advanceFailStore{Store: orig})
	t.Cleanup(func() { f.env.deps.setStore(orig) })

	demoteResp := f.setRole(t, "op-1", store.DesktopRoleViewer)
	assert.Equal(t, http.StatusBadGateway, demoteResp.StatusCode)
	body := decodeUnconfirmed(t, demoteResp)
	assert.Equal(t, "host_revocation_unconfirmed", body.Error.Code)
}

// Distinguishes repeated equivalent frame delivery (token preserved -> 200) from
// actual invalidation between emission and acknowledgement (same-generation
// observation_not_ready vs session-generation session_generation_mismatch).
func TestRevoke_ObservationAck_InvalidationVsEquivalentRefresh(t *testing.T) {
	t.Run("C1_EquivalentRefresh_PreservesToken_Acks200", func(t *testing.T) {
		f := newRevokeFixture(t, "revoke-ctrl-c1")
		f.createDesktop(t, "owner-1")
		f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)

		ws, _, initMarker := dialCorrelatedStream(t, f.env.srv.URL, f.d.ID, "op-1", store.DesktopPrincipalHuman)
		alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
		require.True(t, ok)

		takeResp := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/take", "op-1", store.DesktopPrincipalHuman, ControlRequest{
			ConnectionID: initMarker.ConnectionID,
		})
		require.Equal(t, http.StatusOK, takeResp.StatusCode)
		var afterTake DesktopResponse
		require.NoError(t, json.NewDecoder(takeResp.Body).Decode(&afterTake))
		_ = takeResp.Body.Close()

		_, requiredObsSeq, gateSessGen, gateCtrlGen := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
		_, postTakeMarker, _ := readRequiredObservationMarker(t, ws, expectedObservationTarget{
			allocationID: afterTake.AllocationID,
			connectionID: initMarker.ConnectionID,
			obsSeq:       requiredObsSeq,
			sessionGen:   gateSessGen,
			controlGen:   gateCtrlGen,
		}, 3*time.Second)

		for i := byte(0); i < 3; i++ {
			f.src.PushFrame(desktop.MakeLiveTestFrame(32, 24, initMarker.SessionGeneration, 0x50+i))
		}

		ack := ackStreamMarker(t, f.env, f.d.ID, "op-1", store.DesktopPrincipalHuman, postTakeMarker)
		require.Equal(t, http.StatusOK, ack.StatusCode)
		_ = ack.Body.Close()
		t.Logf("C1 equivalent refresh: http_status=%d marker=[%s]", ack.StatusCode, sanitizedMarkerSummary(postTakeMarker, initMarker))

		assertAcceptedEdit(t, alloc.Mux.Gate(), ws, postTakeMarker.ControlGeneration, 'a')
	})

	t.Run("C2_SameGenerationInvalidation_ObservationNotReady", func(t *testing.T) {
		f := newRevokeFixture(t, "revoke-ctrl-c2")
		f.createDesktop(t, "owner-1")
		f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)

		ws, _, initMarker := dialCorrelatedStream(t, f.env.srv.URL, f.d.ID, "op-1", store.DesktopPrincipalHuman)
		alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
		require.True(t, ok)

		takeResp := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/take", "op-1", store.DesktopPrincipalHuman, ControlRequest{
			ConnectionID: initMarker.ConnectionID,
		})
		require.Equal(t, http.StatusOK, takeResp.StatusCode)
		var afterTake DesktopResponse
		require.NoError(t, json.NewDecoder(takeResp.Body).Decode(&afterTake))
		_ = takeResp.Body.Close()

		_, requiredObsSeq, gateSessGen, gateCtrlGen := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
		_, emittedMarker, _ := readRequiredObservationMarker(t, ws, expectedObservationTarget{
			allocationID: afterTake.AllocationID,
			connectionID: initMarker.ConnectionID,
			obsSeq:       requiredObsSeq,
			sessionGen:   gateSessGen,
			controlGen:   gateCtrlGen,
		}, 3*time.Second)

		// Induce same-generation invalidation between emission and acknowledgement.
		alloc.Mux.RequireFreshObservation()

		staleAck := ackStreamMarker(t, f.env, f.d.ID, "op-1", store.DesktopPrincipalHuman, emittedMarker)
		staleCode := decodeSanitizedAckErrCode(t, staleAck)
		t.Logf("C2 invalidated same-gen ack: http_status=%d error_code=%q marker=[%s]",
			staleAck.StatusCode, staleCode, sanitizedMarkerSummary(emittedMarker, initMarker))
		assert.Equal(t, http.StatusConflict, staleAck.StatusCode)
		assert.Equal(t, "observation_not_ready", staleCode)
		assertBlockedEdit(t, alloc.Mux.Gate(), f.src, ws, afterTake.ControlGeneration, 'a')

		_, renewedObsSeq, renewedSessGen, renewedCtrlGen := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
		require.Equal(t, emittedMarker.ObservationSeq+1, renewedObsSeq)
		_, renewedMarker, _ := readRequiredObservationMarker(t, ws, expectedObservationTarget{
			allocationID: afterTake.AllocationID,
			connectionID: initMarker.ConnectionID,
			obsSeq:       renewedObsSeq,
			sessionGen:   renewedSessGen,
			controlGen:   renewedCtrlGen,
		}, 3*time.Second)

		freshAck := ackStreamMarker(t, f.env, f.d.ID, "op-1", store.DesktopPrincipalHuman, renewedMarker)
		require.Equal(t, http.StatusOK, freshAck.StatusCode)
		_ = freshAck.Body.Close()
		t.Logf("C2 renewed ack: http_status=%d marker=[%s]", freshAck.StatusCode, sanitizedMarkerSummary(renewedMarker, initMarker))

		assertAcceptedEdit(t, alloc.Mux.Gate(), ws, renewedMarker.ControlGeneration, 'a')
	})

	t.Run("C3_SessionGenerationBump_SessionGenerationMismatch", func(t *testing.T) {
		f := newRevokeFixture(t, "revoke-ctrl-c3")
		f.createDesktop(t, "owner-1")
		f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)

		ws, _, initMarker := dialCorrelatedStream(t, f.env.srv.URL, f.d.ID, "op-1", store.DesktopPrincipalHuman)
		alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
		require.True(t, ok)

		takeResp := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/take", "op-1", store.DesktopPrincipalHuman, ControlRequest{
			ConnectionID: initMarker.ConnectionID,
		})
		require.Equal(t, http.StatusOK, takeResp.StatusCode)
		var afterTake DesktopResponse
		require.NoError(t, json.NewDecoder(takeResp.Body).Decode(&afterTake))
		_ = takeResp.Body.Close()

		_, requiredObsSeq, gateSessGen, gateCtrlGen := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
		_, emittedMarker, _ := readRequiredObservationMarker(t, ws, expectedObservationTarget{
			allocationID: afterTake.AllocationID,
			connectionID: initMarker.ConnectionID,
			obsSeq:       requiredObsSeq,
			sessionGen:   gateSessGen,
			controlGen:   gateCtrlGen,
		}, 3*time.Second)

		// Advance session generation before acknowledgement at the same control_gen.
		nextSessGen := initMarker.SessionGeneration + 1
		f.src.PushFrame(desktop.MakeLiveTestFrame(32, 24, nextSessGen, 0x66))

		staleAck := ackStreamMarker(t, f.env, f.d.ID, "op-1", store.DesktopPrincipalHuman, emittedMarker)
		staleCode := decodeSanitizedAckErrCode(t, staleAck)
		t.Logf("C3 session_gen bump ack: http_status=%d error_code=%q marker=[%s] current_session_gen=%d (rel %+d)",
			staleAck.StatusCode, staleCode, sanitizedMarkerSummary(emittedMarker, initMarker),
			nextSessGen, nextSessGen-initMarker.SessionGeneration)
		assert.Equal(t, http.StatusConflict, staleAck.StatusCode)
		assert.Equal(t, "session_generation_mismatch", staleCode)
		assertBlockedEdit(t, alloc.Mux.Gate(), f.src, ws, afterTake.ControlGeneration, 'a')

		_, renewedObsSeq, renewedSessGen, renewedCtrlGen := alloc.Mux.Gate().ViewerNeedsRenewal(initMarker.ConnectionID)
		require.Equal(t, nextSessGen, renewedSessGen)
		_, renewedMarker, _ := readRequiredObservationMarker(t, ws, expectedObservationTarget{
			allocationID: afterTake.AllocationID,
			connectionID: initMarker.ConnectionID,
			obsSeq:       renewedObsSeq,
			sessionGen:   renewedSessGen,
			controlGen:   renewedCtrlGen,
		}, 3*time.Second)

		freshAck := ackStreamMarker(t, f.env, f.d.ID, "op-1", store.DesktopPrincipalHuman, renewedMarker)
		require.Equal(t, http.StatusOK, freshAck.StatusCode)
		_ = freshAck.Body.Close()
		t.Logf("C3 renewed ack: http_status=%d marker=[%s]", freshAck.StatusCode, sanitizedMarkerSummary(renewedMarker, initMarker))

		assertAcceptedEdit(t, alloc.Mux.Gate(), ws, renewedMarker.ControlGeneration, 'a')
	})
}
