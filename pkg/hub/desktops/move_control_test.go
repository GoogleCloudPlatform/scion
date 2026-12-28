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
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func int64p(v int64) *int64 { return &v }

func moveReq(d DesktopResponse, from, to string, sessionGen, controlGen int64) MoveControlRequest {
	return MoveControlRequest{
		FromConnectionID:          from,
		ToConnectionID:            to,
		ExpectedAllocationID:      d.AllocationID,
		ExpectedSessionGeneration: int64p(sessionGen),
		ExpectedControlGeneration: int64p(controlGen),
	}
}

func readRenewedMarker(t *testing.T, ws *websocket.Conn, controlGen int64) desktop.ObservationMarker {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, m := readStreamFrameAndMarker(t, ws)
		if m.ControlGeneration == controlGen {
			return m
		}
	}
	t.Fatalf("no renewed marker for control generation %d", controlGen)
	return desktop.ObservationMarker{}
}

// TestComponent_MoveControlHere_SameHumanExplicitMove proves design.md
// § Move Control Here through real Handlers, SQLite store,
// LocalBrokerAdapter and SessionMultiplexer:
//   - ordinary occupied Take from a sibling tab stays denied;
//   - every binding is required and verified (allocation, session and control
//     generation, exact driving source, live same-human destination);
//   - a move with Shift held in Tab 1 releases Shift at the host, blocks Tab 1,
//     admits a lowercase edit from Tab 2 only after Tab 2's fresh ack, and keeps
//     Tab 1 connected as an observer;
//   - competing moves have exactly one winner;
//   - a changed driver (stale generation) before the click is rejected cleanly;
//   - revocation during transfer leaves control paused;
//   - closing the new driver leaves both tabs blocked.
func TestComponent_MoveControlHere_SameHumanExplicitMove(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "move-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "flat-move", []string{store.BrokerWorkloadDesktops}, []string{store.BrokerWorkloadDesktops}, 4)

	mayaID := uuid.NewString()
	bobID := uuid.NewString()
	agentID := uuid.NewString()
	seedNamedUser(t, env, mayaID, "Maya Chen", "maya@example.com")
	seedNamedUser(t, env, bobID, "Bob Ops", "bob@example.com")
	env.seedAgent(t, proj.ID, agentID)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", mayaID, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Move"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()
	for _, req := range []AddParticipantRequest{
		{PrincipalID: bobID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOwner},
		{PrincipalID: agentID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator},
	} {
		r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", mayaID, store.DesktopPrincipalHuman, req)
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	mayaTab1, _, m1 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaTab1.Close() }()
	mayaTab2, _, m2 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaTab2.Close() }()
	mayaTab3, _, m3 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaTab3.Close() }()
	bobTab, _, mBob := dialCorrelatedStream(t, env.srv.URL, d.ID, bobID, store.DesktopPrincipalHuman)
	defer func() { _ = bobTab.Close() }()
	agentTab, _, mAgent := dialCorrelatedStream(t, env.srv.URL, d.ID, agentID, store.DesktopPrincipalAgent)
	defer func() { _ = agentTab.Close() }()

	alloc, ok := mgr.GetByDesktopID(d.ID)
	require.True(t, ok)
	gate := alloc.Mux.Gate()

	// 405 carries Allow: POST.
	mna := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/move", mayaID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, mna.StatusCode)
	assert.Equal(t, http.MethodPost, mna.Header.Get("Allow"))
	_ = mna.Body.Close()

	// Free desktop: move is not a Take.
	freeMove := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/move", mayaID, store.DesktopPrincipalHuman, moveReq(d, m1.ConnectionID, m2.ConnectionID, m1.SessionGeneration, d.ControlGeneration))
	assert.Equal(t, http.StatusConflict, freeMove.StatusCode)
	assert.Equal(t, "not_active_driver", decodeAPIErrorCode(t, freeMove))

	// Maya takes control on Tab 1 and acks a fresh frame so Tab 1 drives.
	take := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", mayaID, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: m1.ConnectionID})
	require.Equal(t, http.StatusOK, take.StatusCode)
	var taken DesktopResponse
	require.NoError(t, json.NewDecoder(take.Body).Decode(&taken))
	_ = take.Body.Close()
	r1 := readRenewedMarker(t, mayaTab1, taken.ControlGeneration)
	ackR := ackStreamMarker(t, env, d.ID, mayaID, store.DesktopPrincipalHuman, r1)
	require.Equal(t, http.StatusOK, ackR.StatusCode)
	_ = ackR.Body.Close()

	// The same human's sibling tab sees the driving tab label and connection;
	// another human sees the label but never the connection id.
	selfView := env.getDesktop(t, d.ID, mayaID)
	assert.Equal(t, "Maya Chen · Tab 1", selfView.ActiveOperatorTabLabel)
	assert.Equal(t, m1.ConnectionID, selfView.ActiveDrivingConnectionID)
	bobView := env.getDesktop(t, d.ID, bobID)
	assert.Equal(t, "Maya Chen · Tab 1", bobView.ActiveOperatorTabLabel)
	assert.Empty(t, bobView.ActiveDrivingConnectionID)

	// Ordinary occupied Take from Maya's Tab 2 (same human) stays denied.
	occupied := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", mayaID, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: m2.ConnectionID})
	assert.Equal(t, http.StatusConflict, occupied.StatusCode)
	assert.Equal(t, "control_occupied", decodeAPIErrorCode(t, occupied))

	// Hold Shift on Tab 1 (accepted) so the move must release it.
	accepted, reason := gate.SubmitInput(m1.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: desktop.KeysymShiftL, KeyDown: true, ControlGeneration: taken.ControlGeneration})
	require.True(t, accepted, "Tab 1 must drive after ack (reason=%s)", reason)

	gen := taken.ControlGeneration
	sess := r1.SessionGeneration
	path := "/api/v1/desktops/" + d.ID + "/control/move"

	// Fail-closed bindings.
	cases := []struct {
		name     string
		caller   string
		kind     string
		body     any
		wantCode int
		wantErr  string
	}{
		{"missing fields", mayaID, store.DesktopPrincipalHuman, map[string]any{"to_connection_id": m2.ConnectionID}, http.StatusBadRequest, "invalid_input"},
		{"same tab", mayaID, store.DesktopPrincipalHuman, moveReq(d, m1.ConnectionID, m1.ConnectionID, sess, gen), http.StatusBadRequest, "invalid_input"},
		{"wrong allocation", mayaID, store.DesktopPrincipalHuman, MoveControlRequest{FromConnectionID: m1.ConnectionID, ToConnectionID: m2.ConnectionID, ExpectedAllocationID: "other", ExpectedSessionGeneration: int64p(sess), ExpectedControlGeneration: int64p(gen)}, http.StatusConflict, "allocation_mismatch"},
		{"stale control generation (driver changed before click)", mayaID, store.DesktopPrincipalHuman, moveReq(d, m1.ConnectionID, m2.ConnectionID, sess, gen-1), http.StatusConflict, "control_generation_conflict"},
		{"stale session generation", mayaID, store.DesktopPrincipalHuman, moveReq(d, m1.ConnectionID, m2.ConnectionID, sess+7, gen), http.StatusConflict, "session_generation_mismatch"},
		{"from is not the driving tab", mayaID, store.DesktopPrincipalHuman, moveReq(d, m3.ConnectionID, m2.ConnectionID, sess, gen), http.StatusForbidden, "not_driving_connection"},
		{"destination belongs to another human", mayaID, store.DesktopPrincipalHuman, moveReq(d, m1.ConnectionID, mBob.ConnectionID, sess, gen), http.StatusConflict, "target_connection_unavailable"},
		{"destination belongs to an agent", mayaID, store.DesktopPrincipalHuman, moveReq(d, m1.ConnectionID, mAgent.ConnectionID, sess, gen), http.StatusConflict, "target_connection_unavailable"},
		{"destination is not connected", mayaID, store.DesktopPrincipalHuman, moveReq(d, m1.ConnectionID, "not-a-connection", sess, gen), http.StatusConflict, "target_connection_unavailable"},
		{"other human cannot move the driver", bobID, store.DesktopPrincipalHuman, moveReq(d, m1.ConnectionID, mBob.ConnectionID, sess, gen), http.StatusConflict, "not_active_driver"},
		{"agent principal", agentID, store.DesktopPrincipalAgent, moveReq(d, m1.ConnectionID, mAgent.ConnectionID, sess, gen), http.StatusForbidden, "agent_move_unsupported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := env.doJSON(t, http.MethodPost, path, tc.caller, tc.kind, tc.body)
			assert.Equal(t, tc.wantCode, r.StatusCode)
			assert.Equal(t, tc.wantErr, decodeAPIErrorCode(t, r))
		})
	}
	// None of the rejections moved anything: Tab 1 still drives at the same generation.
	st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, gen, st.ControlGeneration)
	assert.Equal(t, m1.ConnectionID, st.DrivingConnID)
	assert.False(t, st.ControlPaused)

	// Competing moves (Tab 1 -> Tab 2 and Tab 1 -> Tab 3) with one winner.
	var wg sync.WaitGroup
	results := make([]*http.Response, 2)
	targets := []string{m2.ConnectionID, m3.ConnectionID}
	wg.Add(2)
	for i := range targets {
		go func(i int) {
			defer wg.Done()
			results[i] = env.doJSON(t, http.MethodPost, path, mayaID, store.DesktopPrincipalHuman, moveReq(d, m1.ConnectionID, targets[i], sess, gen))
		}(i)
	}
	wg.Wait()
	winners := 0
	var moved DesktopResponse
	var winnerConn string
	for i, r := range results {
		if r.StatusCode == http.StatusOK {
			winners++
			require.NoError(t, json.NewDecoder(r.Body).Decode(&moved))
			_ = r.Body.Close()
			winnerConn = targets[i]
			continue
		}
		assert.Equal(t, http.StatusConflict, r.StatusCode)
		code := decodeAPIErrorCode(t, r)
		assert.Contains(t, []string{"control_generation_conflict", "not_active_driver", "control_transition_in_flight"}, code)
	}
	require.Equal(t, 1, winners, "exactly one competing move may win")
	assert.Equal(t, mayaID, moved.ActiveOperatorID)
	assert.False(t, moved.ControlPaused)
	require.NotNil(t, moved.ControlAck)
	assert.Contains(t, moved.ControlAck.ReleasedKeysyms, uint32(desktop.KeysymShiftL), "held Shift must be released at the host before the new tab may drive")
	loserConn := m3.ConnectionID
	loserWS := mayaTab3
	winnerWS := mayaTab2
	if winnerConn == m3.ConnectionID {
		loserConn = m2.ConnectionID
		loserWS = mayaTab2
		winnerWS = mayaTab3
	}
	_ = loserWS

	// Old Tab 1 is fenced (not driving) yet still connected as an observer.
	accepted, reason = gate.SubmitInput(m1.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'q', KeyDown: true, ControlGeneration: moved.ControlGeneration})
	assert.False(t, accepted)
	assert.Equal(t, desktop.RejectNotDrivingConnection, reason)
	live, err := env.adapter.LiveViewers(context.Background(), broker.ID, d.ID, d.AllocationID)
	require.NoError(t, err)
	liveConns := map[string]bool{}
	for _, v := range live {
		liveConns[v.ConnectionID] = true
	}
	assert.True(t, liveConns[m1.ConnectionID], "Tab 1 stays connected as Observing")

	// Winner tab is blocked until its own fresh rendered acknowledgment, then a
	// lowercase edit is accepted there and only there.
	accepted, reason = gate.SubmitInput(winnerConn, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: moved.ControlGeneration})
	assert.False(t, accepted)
	assert.Equal(t, desktop.RejectBlindInput, reason)
	renewed := readRenewedMarker(t, winnerWS, moved.ControlGeneration)
	ackW := ackStreamMarker(t, env, d.ID, mayaID, store.DesktopPrincipalHuman, renewed)
	require.Equal(t, http.StatusOK, ackW.StatusCode)
	var ackBody map[string]any
	require.NoError(t, json.NewDecoder(ackW.Body).Decode(&ackBody))
	_ = ackW.Body.Close()
	assert.Equal(t, true, ackBody["is_driving_connection"])
	accepted, reason = gate.SubmitInput(winnerConn, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: moved.ControlGeneration})
	assert.True(t, accepted, "new tab must drive after its fresh ack (reason=%s)", reason)
	accepted, reason = gate.SubmitInput(loserConn, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'b', KeyDown: true, ControlGeneration: moved.ControlGeneration})
	assert.False(t, accepted)
	assert.Equal(t, desktop.RejectNotDrivingConnection, reason)
	held := gate.Status()
	assert.Equal(t, winnerConn, held.DrivingConnID)

	// Revocation during transfer: Maya loses project access between fence and
	// commit -> 403 target_ineligible, control stays paused, no driver restored.
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	env.handler.SetBeforeControlCommitHook(func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	})
	midDone := make(chan *http.Response, 1)
	go func() {
		midDone <- env.doJSON(t, http.MethodPost, path, mayaID, store.DesktopPrincipalHuman, moveReq(d, winnerConn, m1.ConnectionID, sess, moved.ControlGeneration))
	}()
	<-entered
	env.deps.denyProjectAccess(mayaID)
	close(release)
	midResp := <-midDone
	env.handler.SetBeforeControlCommitHook(nil)
	assert.Equal(t, http.StatusForbidden, midResp.StatusCode)
	// The caller is both source and destination: the project-access recheck
	// (forbidden) or the target recheck (target_ineligible) refuses, and in
	// either case nothing is activated.
	assert.Contains(t, []string{"forbidden", "target_ineligible"}, decodeAPIErrorCode(t, midResp))
	st, ok = env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.True(t, st.ControlPaused, "failed transfer after fencing stays paused")
	assert.Empty(t, st.DrivingConnID)
	cur, err := env.st.GetDesktop(context.Background(), d.ID)
	require.NoError(t, err)
	assert.True(t, cur.ControlPaused)
	assert.Empty(t, cur.ActiveOperatorID)
	assert.Empty(t, cur.PendingOperatorID)

	// Restore Maya (fresh grant after the loss), re-take on a fresh Tab 4,
	// move to a fresh Tab 5, then close Tab 5: both tabs end blocked/paused and
	// nothing restores the previous driver automatically.
	env.deps.allowProjectAccess(mayaID)
	reGrant := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", bobID, store.DesktopPrincipalHuman, AddParticipantRequest{PrincipalID: mayaID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOwner})
	require.Equal(t, http.StatusOK, reGrant.StatusCode, "co-owner Bob re-grants Maya after her membership loss")
	_ = reGrant.Body.Close()
	mayaTab4, _, m4 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaTab4.Close() }()
	mayaTab5, _, m5 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaID, store.DesktopPrincipalHuman)
	take2 := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", mayaID, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: m4.ConnectionID})
	require.Equal(t, http.StatusOK, take2.StatusCode)
	var taken2 DesktopResponse
	require.NoError(t, json.NewDecoder(take2.Body).Decode(&taken2))
	_ = take2.Body.Close()
	r4 := readRenewedMarker(t, mayaTab4, taken2.ControlGeneration)
	ack4 := ackStreamMarker(t, env, d.ID, mayaID, store.DesktopPrincipalHuman, r4)
	require.Equal(t, http.StatusOK, ack4.StatusCode)
	_ = ack4.Body.Close()
	move2 := env.doJSON(t, http.MethodPost, path, mayaID, store.DesktopPrincipalHuman, moveReq(d, m4.ConnectionID, m5.ConnectionID, r4.SessionGeneration, taken2.ControlGeneration))
	require.Equal(t, http.StatusOK, move2.StatusCode)
	var moved2 DesktopResponse
	require.NoError(t, json.NewDecoder(move2.Body).Decode(&moved2))
	_ = move2.Body.Close()
	_ = m5
	_ = mayaTab5.Close()
	require.Eventually(t, func() bool {
		st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
		return ok && st.ControlPaused && st.ControlGeneration > moved2.ControlGeneration
	}, 3*time.Second, 15*time.Millisecond, "closing the new driver pauses control at the host")
	require.Eventually(t, func() bool {
		cur, err := env.st.GetDesktop(context.Background(), d.ID)
		return err == nil && cur.ControlPaused && cur.ActiveOperatorID == ""
	}, 3*time.Second, 15*time.Millisecond, "host pause converges into the store")
	st, _ = env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	accepted, reason = gate.SubmitInput(m4.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'c', KeyDown: true, ControlGeneration: st.ControlGeneration})
	assert.False(t, accepted, "old tab never regains input automatically")
	assert.Equal(t, desktop.RejectControlPaused, reason)
}

// TestComponent_MoveControlHere_WatchOnlyRejected pins the Watch-only refusal.
func TestComponent_MoveControlHere_WatchOnlyRejected(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "move-watch-only", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, _ := env.seedBroker(t, proj.ID, "flat-move-wo", []string{store.BrokerWorkloadDesktops}, []string{store.BrokerWorkloadDesktops}, 4)
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return &watchOnlySource{SyntheticCaptureSource: desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42))}, nil
		},
	})
	env.adapter.RegisterBroker(broker.ID, mgr)
	ownerID := uuid.NewString()
	seedNamedUser(t, env, ownerID, "Owner One", "owner@example.com")
	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", ownerID, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "WO"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()
	r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/move", ownerID, store.DesktopPrincipalHuman, moveReq(d, "a", "b", 1, d.ControlGeneration))
	assert.Equal(t, http.StatusConflict, r.StatusCode)
	assert.Equal(t, "watch_only", decodeAPIErrorCode(t, r))
}
