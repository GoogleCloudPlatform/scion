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
