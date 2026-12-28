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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func decodeControlRequest(t *testing.T, resp *http.Response) ControlRequestResponse {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var cr ControlRequestResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&cr))
	return cr
}

// TestComponent_ControlRequests_QueueLifecycleAndStalePass proves the
// non-focus-stealing Ask for Control queue (design.md § Viewer state and
// names, § Manage access and full screen) at the Hub boundary:
//   - only eligible connected human Owner/Operator tabs may ask, and only
//     while another human drives (free desktop -> Take; same human -> Move
//     Control Here; agent driver -> unsupported; viewers/agents refused);
//   - requests are tab-specific, deduplicated per tab, and visible to the
//     driver with sanitized names and stable tab labels;
//   - the requester may cancel, the driver may decline, nobody else may;
//   - requests drop on withdrawal, requester disconnect, demotion, authority
//     loss and any driver / generation change, with no timeout takeover;
//   - a Pass bound to a stale request_id is refused and the request dropped;
//   - a Pass bound to a live request hands control to exactly that tab, which
//     still needs its own fresh rendered acknowledgment.
func TestComponent_ControlRequests_QueueLifecycleAndStalePass(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "requests-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "flat-requests", []string{store.BrokerWorkloadDesktops}, []string{store.BrokerWorkloadDesktops}, 4)

	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	carolID := uuid.NewString()
	agentID := uuid.NewString()
	seedNamedUser(t, env, aliceID, "Alice Owner", "alice@example.com")
	seedNamedUser(t, env, bobID, "bob.builder@example.com", "bob.builder@example.com")
	seedNamedUser(t, env, carolID, "Carol Viewer", "carol@example.com")
	env.seedAgent(t, proj.ID, agentID)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", aliceID, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Requests"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()
	for _, req := range []AddParticipantRequest{
		{PrincipalID: bobID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator},
		{PrincipalID: carolID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer},
		{PrincipalID: agentID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator},
	} {
		r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", aliceID, store.DesktopPrincipalHuman, req)
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	aliceTab1, _, mA1 := dialCorrelatedStream(t, env.srv.URL, d.ID, aliceID, store.DesktopPrincipalHuman)
	defer func() { _ = aliceTab1.Close() }()
	aliceTab2, _, mA2 := dialCorrelatedStream(t, env.srv.URL, d.ID, aliceID, store.DesktopPrincipalHuman)
	defer func() { _ = aliceTab2.Close() }()
	bobTab1, _, mB1 := dialCorrelatedStream(t, env.srv.URL, d.ID, bobID, store.DesktopPrincipalHuman)
	defer func() { _ = bobTab1.Close() }()
	bobTab2, _, mB2 := dialCorrelatedStream(t, env.srv.URL, d.ID, bobID, store.DesktopPrincipalHuman)
	defer func() { _ = bobTab2.Close() }()
	carolTab, _, mC := dialCorrelatedStream(t, env.srv.URL, d.ID, carolID, store.DesktopPrincipalHuman)
	defer func() { _ = carolTab.Close() }()
	agentTab, _, mAg := dialCorrelatedStream(t, env.srv.URL, d.ID, agentID, store.DesktopPrincipalAgent)
	defer func() { _ = agentTab.Close() }()

	alloc, ok := mgr.GetByDesktopID(d.ID)
	require.True(t, ok)
	gate := alloc.Mux.Gate()
	reqPath := "/api/v1/desktops/" + d.ID + "/control/requests"
	ask := func(caller, kind, conn string) *http.Response {
		return env.doJSON(t, http.MethodPost, reqPath, caller, kind, CreateControlRequestRequest{ConnectionID: conn})
	}

	// Method guards carry Allow headers.
	mna := env.doJSON(t, http.MethodGet, reqPath, bobID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, mna.StatusCode)
	assert.Equal(t, http.MethodPost, mna.Header.Get("Allow"))
	_ = mna.Body.Close()
	mna = env.doJSON(t, http.MethodPost, reqPath+"/some-id", bobID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, mna.StatusCode)
	assert.Equal(t, http.MethodDelete, mna.Header.Get("Allow"))
	_ = mna.Body.Close()
	mna = env.doJSON(t, http.MethodGet, reqPath+"/some-id/decline", bobID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, mna.StatusCode)
	assert.Equal(t, http.MethodPost, mna.Header.Get("Allow"))
	_ = mna.Body.Close()

	// Free desktop: ask is refused, Take is the right action.
	free := ask(bobID, store.DesktopPrincipalHuman, mB1.ConnectionID)
	assert.Equal(t, http.StatusConflict, free.StatusCode)
	assert.Equal(t, "control_free", decodeAPIErrorCode(t, free))

	// Alice takes control on Tab 1 and acks.
	take := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", aliceID, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mA1.ConnectionID})
	require.Equal(t, http.StatusOK, take.StatusCode)
	var taken DesktopResponse
	require.NoError(t, json.NewDecoder(take.Body).Decode(&taken))
	_ = take.Body.Close()
	rA1 := readRenewedMarker(t, aliceTab1, taken.ControlGeneration)
	ackR := ackStreamMarker(t, env, d.ID, aliceID, store.DesktopPrincipalHuman, rA1)
	require.Equal(t, http.StatusOK, ackR.StatusCode)
	_ = ackR.Body.Close()

	// Refusals while Alice drives.
	for _, tc := range []struct {
		name     string
		caller   string
		kind     string
		conn     string
		wantCode int
		wantErr  string
	}{
		{"viewer", carolID, store.DesktopPrincipalHuman, mC.ConnectionID, http.StatusForbidden, "viewer_cannot_request"},
		{"agent", agentID, store.DesktopPrincipalAgent, mAg.ConnectionID, http.StatusForbidden, "agent_request_unsupported"},
		{"same human sibling tab", aliceID, store.DesktopPrincipalHuman, mA2.ConnectionID, http.StatusConflict, "same_human_driver"},
		{"not the caller's connection", bobID, store.DesktopPrincipalHuman, mC.ConnectionID, http.StatusConflict, "target_connection_unavailable"},
		{"unknown connection", bobID, store.DesktopPrincipalHuman, "nope", http.StatusConflict, "target_connection_unavailable"},
	} {
		t.Run("refuse "+tc.name, func(t *testing.T) {
			r := ask(tc.caller, tc.kind, tc.conn)
			assert.Equal(t, tc.wantCode, r.StatusCode)
			assert.Equal(t, tc.wantErr, decodeAPIErrorCode(t, r))
		})
	}
	staleGen := taken.ControlGeneration - 1
	staleAsk := env.doJSON(t, http.MethodPost, reqPath, bobID, store.DesktopPrincipalHuman, CreateControlRequestRequest{ConnectionID: mB1.ConnectionID, ExpectedControlGeneration: &staleGen})
	assert.Equal(t, http.StatusConflict, staleAsk.StatusCode)
	assert.Equal(t, "control_generation_conflict", decodeAPIErrorCode(t, staleAsk))

	// Multiple queued requests: Bob Tab 1 and Bob Tab 2; a repeat from Tab 1
	// returns the same request (200) instead of a duplicate.
	r1 := ask(bobID, store.DesktopPrincipalHuman, mB1.ConnectionID)
	require.Equal(t, http.StatusCreated, r1.StatusCode)
	req1 := decodeControlRequest(t, r1)
	assert.Equal(t, "Participant", req1.RequesterDisplayName, "email-shaped IdP name collapses to the neutral label")
	assert.Equal(t, "Participant · Tab 1", req1.RequesterTabLabel)
	assert.Equal(t, mB1.ConnectionID, req1.RequesterConnectionID)
	r2 := ask(bobID, store.DesktopPrincipalHuman, mB2.ConnectionID)
	require.Equal(t, http.StatusCreated, r2.StatusCode)
	req2 := decodeControlRequest(t, r2)
	assert.Equal(t, "Participant · Tab 2", req2.RequesterTabLabel)
	dup := ask(bobID, store.DesktopPrincipalHuman, mB1.ConnectionID)
	assert.Equal(t, http.StatusOK, dup.StatusCode)
	assert.Equal(t, req1.RequestID, decodeControlRequest(t, dup).RequestID)

	// Driver sees both with sanitized labels; viewer Carol also sees the queue
	// (names are roster-visible) but never raw private data.
	driverView := env.getDesktop(t, d.ID, aliceID)
	require.Len(t, driverView.ControlRequests, 2)
	assert.Equal(t, req1.RequestID, driverView.ControlRequests[0].RequestID)
	assert.Equal(t, req2.RequestID, driverView.ControlRequests[1].RequestID)
	for _, cr := range driverView.ControlRequests {
		assertNoPrivateIdentifier(t, cr.RequesterDisplayName, "@", "example.com", bobID)
		assertNoPrivateIdentifier(t, cr.RequesterTabLabel, "@", "example.com", bobID)
	}
	raw, err := json.Marshal(driverView)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "bob.builder")
	// Requester connection ids reach only the driver and the requester's own
	// entries: an unrelated Viewer sees the queue without them.
	assert.Equal(t, mB1.ConnectionID, driverView.ControlRequests[0].RequesterConnectionID)
	carolView := env.getDesktop(t, d.ID, carolID)
	require.Len(t, carolView.ControlRequests, 2)
	for _, cr := range carolView.ControlRequests {
		assert.Empty(t, cr.RequesterConnectionID, "viewer must not see another user's requester_connection_id")
	}
	carolRaw, err := json.Marshal(carolView)
	require.NoError(t, err)
	assert.NotContains(t, string(carolRaw), mB1.ConnectionID)
	assert.NotContains(t, string(carolRaw), mB2.ConnectionID)
	bobOwnView := env.getDesktop(t, d.ID, bobID)
	require.Len(t, bobOwnView.ControlRequests, 2)
	for _, cr := range bobOwnView.ControlRequests {
		assert.NotEmpty(t, cr.RequesterConnectionID, "requester sees the connection id of their own entries")
	}

	// Decline: Bob may not, Alice (driver) may; a wrong driving tab may not.
	bobDecline := env.doJSON(t, http.MethodPost, reqPath+"/"+req2.RequestID+"/decline", bobID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusForbidden, bobDecline.StatusCode)
	assert.Equal(t, "not_active_driver", decodeAPIErrorCode(t, bobDecline))
	wrongTab := env.doJSON(t, http.MethodPost, reqPath+"/"+req2.RequestID+"/decline", aliceID, store.DesktopPrincipalHuman, DeclineControlRequestRequest{ConnectionID: mA2.ConnectionID})
	assert.Equal(t, http.StatusForbidden, wrongTab.StatusCode)
	assert.Equal(t, "not_driving_connection", decodeAPIErrorCode(t, wrongTab))
	declined := env.doJSON(t, http.MethodPost, reqPath+"/"+req2.RequestID+"/decline", aliceID, store.DesktopPrincipalHuman, DeclineControlRequestRequest{ConnectionID: mA1.ConnectionID})
	assert.Equal(t, http.StatusOK, declined.StatusCode)
	_ = declined.Body.Close()
	again := env.doJSON(t, http.MethodPost, reqPath+"/"+req2.RequestID+"/decline", aliceID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusNotFound, again.StatusCode)
	assert.Equal(t, "request_not_found", decodeAPIErrorCode(t, again))
	require.Len(t, env.getDesktop(t, d.ID, aliceID).ControlRequests, 1)
	// The decline is visible to the requester only, as a sanitized outcome.
	bobAfterDecline := env.getDesktop(t, d.ID, bobID)
	require.Len(t, bobAfterDecline.ControlRequestOutcomes, 1)
	assert.Equal(t, ControlRequestOutcomeDeclined, bobAfterDecline.ControlRequestOutcomes[0].Reason)
	assert.Equal(t, req2.RequestID, bobAfterDecline.ControlRequestOutcomes[0].RequestID)
	assert.Equal(t, req2.RequesterConnectionID, bobAfterDecline.ControlRequestOutcomes[0].RequesterConnectionID)
	assert.Empty(t, env.getDesktop(t, d.ID, aliceID).ControlRequestOutcomes)
	assert.Empty(t, env.getDesktop(t, d.ID, carolID).ControlRequestOutcomes)

	passWith := func(rid, conn string) *http.Response {
		return env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", aliceID, store.DesktopPrincipalHuman, ControlRequest{
			ToPrincipalID:             bobID,
			ToConnectionID:            conn,
			FromConnectionID:          mA1.ConnectionID,
			ExpectedAllocationID:      d.AllocationID,
			ExpectedSessionGeneration: int64p(rA1.SessionGeneration),
			ExpectedControlGeneration: int64p(taken.ControlGeneration),
			RequestID:                 rid,
		})
	}

	// A Pass that cites Bob Tab 1's request but addresses Bob Tab 2 is refused
	// as stale while the request is still queued: the binding, not just the
	// queue membership, is checked.
	crossTab := passWith(req1.RequestID, mB2.ConnectionID)
	assert.Equal(t, http.StatusConflict, crossTab.StatusCode)
	assert.Equal(t, "request_stale", decodeAPIErrorCode(t, crossTab))
	st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, mA1.ConnectionID, st.DrivingConnID)
	assert.Equal(t, taken.ControlGeneration, st.ControlGeneration)
	assert.Empty(t, env.getDesktop(t, d.ID, aliceID).ControlRequests, "a mismatched Pass drops the cited request")
	req1b := decodeControlRequest(t, ask(bobID, store.DesktopPrincipalHuman, mB1.ConnectionID))
	require.NotEqual(t, req1.RequestID, req1b.RequestID)
	req1 = req1b
	require.Len(t, env.getDesktop(t, d.ID, aliceID).ControlRequests, 1)

	// Cancel: Alice may not cancel Bob's request; Bob may.
	aliceCancel := env.doJSON(t, http.MethodDelete, reqPath+"/"+req1.RequestID, aliceID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusForbidden, aliceCancel.StatusCode)
	assert.Equal(t, "not_requester", decodeAPIErrorCode(t, aliceCancel))
	bobCancel := env.doJSON(t, http.MethodDelete, reqPath+"/"+req1.RequestID, bobID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusOK, bobCancel.StatusCode)
	_ = bobCancel.Body.Close()
	assert.Empty(t, env.getDesktop(t, d.ID, aliceID).ControlRequests)
	var canceledSeen bool
	for _, o := range env.getDesktop(t, d.ID, bobID).ControlRequestOutcomes {
		if o.RequestID == req1.RequestID {
			canceledSeen = true
			assert.Equal(t, ControlRequestOutcomeCanceled, o.Reason)
		}
	}
	assert.True(t, canceledSeen, "self-cancellation is reported to the requester as canceled")

	// Stale Pass after cancel: refused, nothing moves.
	stale := passWith(req1.RequestID, mB1.ConnectionID)
	assert.Equal(t, http.StatusConflict, stale.StatusCode)
	assert.Equal(t, "request_stale", decodeAPIErrorCode(t, stale))
	st, ok = env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, mA1.ConnectionID, st.DrivingConnID)
	assert.Equal(t, taken.ControlGeneration, st.ControlGeneration)

	// Stale Pass after requester disconnect: request vanishes from the queue
	// and the Pass is refused with no sibling substitution (Bob Tab 2 is live).
	r3 := ask(bobID, store.DesktopPrincipalHuman, mB1.ConnectionID)
	require.Equal(t, http.StatusCreated, r3.StatusCode)
	req3 := decodeControlRequest(t, r3)
	_ = bobTab1.Close()
	require.Eventually(t, func() bool {
		st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
		return ok && st.ViewerCount == 5
	}, 2*time.Second, 15*time.Millisecond)
	// No status read in between: the Pass itself must revalidate the request
	// (still queued) against the live connection and refuse it as stale.
	staleDisc := passWith(req3.RequestID, mB1.ConnectionID)
	assert.Equal(t, http.StatusConflict, staleDisc.StatusCode)
	assert.Equal(t, "request_stale", decodeAPIErrorCode(t, staleDisc))
	assert.Empty(t, env.getDesktop(t, d.ID, aliceID).ControlRequests, "disconnected requester's request is dropped")
	staleAgain := passWith(req3.RequestID, mB1.ConnectionID)
	assert.Equal(t, http.StatusConflict, staleAgain.StatusCode)
	assert.Equal(t, "request_stale", decodeAPIErrorCode(t, staleAgain))
	st, _ = env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	assert.Equal(t, mA1.ConnectionID, st.DrivingConnID)

	// Stale after demotion: Bob Tab 2 asks, Alice demotes Bob to viewer ->
	// request dropped and the Pass refused.
	r4 := ask(bobID, store.DesktopPrincipalHuman, mB2.ConnectionID)
	require.Equal(t, http.StatusCreated, r4.StatusCode)
	req4 := decodeControlRequest(t, r4)
	demote := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", aliceID, store.DesktopPrincipalHuman, AddParticipantRequest{PrincipalID: bobID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer})
	require.Equal(t, http.StatusOK, demote.StatusCode)
	_ = demote.Body.Close()
	assert.Empty(t, env.getDesktop(t, d.ID, aliceID).ControlRequests, "demoted requester's request is dropped")
	staleDemoted := passWith(req4.RequestID, mB2.ConnectionID)
	assert.Contains(t, []int{http.StatusConflict, http.StatusForbidden}, staleDemoted.StatusCode)
	assert.Contains(t, []string{"request_stale", "viewer_cannot_operate"}, decodeAPIErrorCode(t, staleDemoted))
	st, _ = env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	assert.Equal(t, mA1.ConnectionID, st.DrivingConnID)
	assert.Equal(t, taken.ControlGeneration, st.ControlGeneration)

	// Re-promote Bob; stale after driver change: Bob asks, Alice releases
	// control (generation advances) and takes again -> the old request is gone
	// and a Pass bound to it is refused.
	promote := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", aliceID, store.DesktopPrincipalHuman, AddParticipantRequest{PrincipalID: bobID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator})
	require.Equal(t, http.StatusOK, promote.StatusCode)
	_ = promote.Body.Close()
	r5 := ask(bobID, store.DesktopPrincipalHuman, mB2.ConnectionID)
	require.Equal(t, http.StatusCreated, r5.StatusCode)
	req5 := decodeControlRequest(t, r5)
	pause := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pause", aliceID, store.DesktopPrincipalHuman, ControlRequest{})
	require.Equal(t, http.StatusOK, pause.StatusCode)
	_ = pause.Body.Close()
	assert.Empty(t, env.getDesktop(t, d.ID, aliceID).ControlRequests)
	retake := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", aliceID, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mA1.ConnectionID})
	require.Equal(t, http.StatusOK, retake.StatusCode)
	var retaken DesktopResponse
	require.NoError(t, json.NewDecoder(retake.Body).Decode(&retaken))
	_ = retake.Body.Close()
	rA1b := readRenewedMarker(t, aliceTab1, retaken.ControlGeneration)
	ackR = ackStreamMarker(t, env, d.ID, aliceID, store.DesktopPrincipalHuman, rA1b)
	require.Equal(t, http.StatusOK, ackR.StatusCode)
	_ = ackR.Body.Close()
	staleDriver := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", aliceID, store.DesktopPrincipalHuman, ControlRequest{
		ToPrincipalID: bobID, ToConnectionID: mB2.ConnectionID, FromConnectionID: mA1.ConnectionID, RequestID: req5.RequestID,
	})
	assert.Equal(t, http.StatusConflict, staleDriver.StatusCode)
	assert.Equal(t, "request_stale", decodeAPIErrorCode(t, staleDriver))

	// Requester authority loss drops the request without any Hub request.
	r6 := ask(bobID, store.DesktopPrincipalHuman, mB2.ConnectionID)
	require.Equal(t, http.StatusCreated, r6.StatusCode)
	_ = r6.Body.Close()
	env.deps.denyProjectAccess(bobID)
	assert.Empty(t, env.getDesktop(t, d.ID, aliceID).ControlRequests, "requester without authority is dropped")
	env.deps.allowProjectAccess(bobID)
	regrant := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", aliceID, store.DesktopPrincipalHuman, AddParticipantRequest{PrincipalID: bobID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator})
	require.Equal(t, http.StatusOK, regrant.StatusCode)
	_ = regrant.Body.Close()

	// Live request -> Pass bound to it hands control to exactly that tab; the
	// tab still needs its own fresh ack; the queue is empty afterwards.
	bobTab3, _, mB3 := dialCorrelatedStream(t, env.srv.URL, d.ID, bobID, store.DesktopPrincipalHuman)
	defer func() { _ = bobTab3.Close() }()
	bobTab4, _, mB4 := dialCorrelatedStream(t, env.srv.URL, d.ID, bobID, store.DesktopPrincipalHuman)
	defer func() { _ = bobTab4.Close() }()
	r7 := ask(bobID, store.DesktopPrincipalHuman, mB3.ConnectionID)
	require.Equal(t, http.StatusCreated, r7.StatusCode)
	req7 := decodeControlRequest(t, r7)
	assert.Equal(t, "Participant · Tab 3", req7.RequesterTabLabel)
	bobView := env.getDesktop(t, d.ID, bobID)
	require.Len(t, bobView.ControlRequests, 1, "requester sees own pending request for Cancel Request")
	okPass := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", aliceID, store.DesktopPrincipalHuman, ControlRequest{
		ToPrincipalID:             bobID,
		ToConnectionID:            mB3.ConnectionID,
		FromConnectionID:          mA1.ConnectionID,
		ExpectedAllocationID:      d.AllocationID,
		ExpectedSessionGeneration: int64p(rA1b.SessionGeneration),
		ExpectedControlGeneration: int64p(retaken.ControlGeneration),
		RequestID:                 req7.RequestID,
	})
	require.Equal(t, http.StatusOK, okPass.StatusCode)
	var passed DesktopResponse
	require.NoError(t, json.NewDecoder(okPass.Body).Decode(&passed))
	_ = okPass.Body.Close()
	assert.Equal(t, bobID, passed.ActiveOperatorID)
	assert.Empty(t, passed.ControlRequests)
	accepted, reason := gate.SubmitInput(mB3.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'z', KeyDown: true, ControlGeneration: passed.ControlGeneration})
	assert.False(t, accepted)
	assert.Equal(t, desktop.RejectBlindInput, reason)
	rB3 := readRenewedMarker(t, bobTab3, passed.ControlGeneration)
	ackB := ackStreamMarker(t, env, d.ID, bobID, store.DesktopPrincipalHuman, rB3)
	require.Equal(t, http.StatusOK, ackB.StatusCode)
	_ = ackB.Body.Close()
	accepted, reason = gate.SubmitInput(mB3.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'z', KeyDown: true, ControlGeneration: passed.ControlGeneration})
	assert.True(t, accepted, "requester tab drives after fresh ack (reason=%s)", reason)
	accepted, reason = gate.SubmitInput(mB4.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'y', KeyDown: true, ControlGeneration: passed.ControlGeneration})
	assert.False(t, accepted, "sibling tab of the same human never drives without its own transfer")
	assert.Equal(t, desktop.RejectNotDrivingConnection, reason)
	// Bob's pre-revocation tabs were disconnected by the authority sweep.
	accepted, reason = gate.SubmitInput(mB2.ConnectionID, desktop.InputEvent{Kind: desktop.InputKindKey, Keysym: 'y', KeyDown: true, ControlGeneration: passed.ControlGeneration})
	assert.False(t, accepted)
	assert.Equal(t, desktop.RejectUnknownViewer, reason)

	// Session generation binding on Pass.
	bad := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", bobID, store.DesktopPrincipalHuman, ControlRequest{
		ToPrincipalID: aliceID, ToConnectionID: mA1.ConnectionID, ExpectedSessionGeneration: int64p(rB3.SessionGeneration + 5),
	})
	assert.Equal(t, http.StatusConflict, bad.StatusCode)
	assert.Equal(t, "session_generation_mismatch", decodeAPIErrorCode(t, bad))
}
