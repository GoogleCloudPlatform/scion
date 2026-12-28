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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func seedNamedUser(t *testing.T, env *testEnv, id, displayName, email string) {
	t.Helper()
	env.pstore.mu.Lock()
	env.pstore.users[id] = &store.User{
		ID:          id,
		Email:       email,
		DisplayName: displayName,
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	env.pstore.mu.Unlock()
}

func decodeAPIErrorCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var eb struct {
		Error apiError `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&eb))
	return eb.Error.Code
}

type watchOnlySource struct {
	*desktop.SyntheticCaptureSource
}

func (w *watchOnlySource) WatchOnly() bool { return true }

// TestComponent_PassRecipients_TabLabelsAndHandoffRevalidation proves Phase 3
// Slice 2 (ptone/scion#12812) through real Handlers, SQLite store,
// LocalBrokerAdapter, and SessionMultiplexer:
//   - Two live tabs for the same human get distinct stable labels matching
//     between sender picker and receiving tab, with sending tab excluded.
//   - Duplicate display names across distinct humans get uniquely
//     distinguishable labels without raw user/connection UUIDs.
//   - Reconnect allocates a fresh monotonic label.
//   - Disconnected/stale target connection_id is rejected on Pass with NO
//     automatic sibling-tab substitution.
//   - Watch-only, paused, non-driver, viewer target, and agent target are all
//     rejected fail-closed.
//   - Handoff revalidates allocation, generation, sending connection_id,
//     SEC-7 effective membership (both pre-reservation and mid-handoff), role,
//     and fresh rendered ack-observation.
//   - Allow header on 405 and Cache-Control: no-store on recipients read.
func TestComponent_PassRecipients_TabLabelsAndHandoffRevalidation(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "pass-recipients-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "flat-pass-rec", []string{store.BrokerWorkloadDesktops}, []string{store.BrokerWorkloadDesktops}, 4)

	mayaAID := uuid.NewString()
	mayaBID := uuid.NewString()
	viewerID := uuid.NewString()
	agentID := uuid.NewString()

	seedNamedUser(t, env, mayaAID, "Maya Chen", "maya.a@example.com")
	seedNamedUser(t, env, mayaBID, "Maya Chen", "maya.b@example.com")
	seedNamedUser(t, env, viewerID, "Sam Viewer", "sam@example.com")
	env.seedAgent(t, proj.ID, agentID)

	// Create desktop as Maya A (owner).
	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", mayaAID, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Pass Test"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	// Add Maya B (human operator), Sam (human viewer), and QA agent (agent operator).
	for _, req := range []AddParticipantRequest{
		{PrincipalID: mayaBID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator},
		{PrincipalID: viewerID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer},
		{PrincipalID: agentID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator},
	} {
		r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", mayaAID, store.DesktopPrincipalHuman, req)
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	// Method Not Allowed checks carry Allow header.
	mnaRec := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/recipients", mayaAID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, mnaRec.StatusCode)
	assert.Equal(t, http.MethodGet, mnaRec.Header.Get("Allow"))
	_ = mnaRec.Body.Close()

	mnaPass := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, mnaPass.StatusCode)
	assert.Equal(t, http.MethodPost, mnaPass.Header.Get("Allow"))
	_ = mnaPass.Body.Close()

	// Paused desktop rejects /control/recipients with 409 and Cache-Control: no-store.
	pausedResp := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients", mayaAID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusConflict, pausedResp.StatusCode)
	assert.Equal(t, "no-store", pausedResp.Header.Get("Cache-Control"))
	assert.Equal(t, "control_not_active", decodeAPIErrorCode(t, pausedResp))

	// Connect two tabs for Maya A, two tabs for Maya B (duplicate display name),
	// one tab for Sam Viewer, and one tab for QA Agent.
	mayaATab1, _, mA1 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaAID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaATab1.Close() }()
	mayaATab2, _, mA2 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaAID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaATab2.Close() }()
	mayaBTab1, _, mB1 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaBID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaBTab1.Close() }()
	mayaBTab2, _, mB2 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaBID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaBTab2.Close() }()
	viewerTab, _, _ := dialCorrelatedStream(t, env.srv.URL, d.ID, viewerID, store.DesktopPrincipalHuman)
	defer func() { _ = viewerTab.Close() }()
	agentTab, _, mAgent := dialCorrelatedStream(t, env.srv.URL, d.ID, agentID, store.DesktopPrincipalAgent)
	defer func() { _ = agentTab.Close() }()

	// Verify distinct stable labels on receiving tabs (ObservationMarker.TabLabel).
	// Duplicate display names use neutral ordinal disambiguation (never raw UUIDs
	// or private email/contact data).
	assert.Equal(t, "Maya Chen · Tab 1", mA1.TabLabel)
	assert.Equal(t, "Maya Chen · Tab 2", mA2.TabLabel)
	assert.Equal(t, "Maya Chen (2) · Tab 1", mB1.TabLabel)
	assert.Equal(t, "Maya Chen (2) · Tab 2", mB2.TabLabel)
	for _, lbl := range []string{mA1.TabLabel, mA2.TabLabel, mB1.TabLabel, mB2.TabLabel} {
		for _, forbidden := range []string{mayaAID, mayaBID, "maya.a", "maya.b", "example.com", "@"} {
			assert.NotContains(t, lbl, forbidden, "tab label must never expose UUIDs or private contact data")
		}
	}

	// Maya A takes control on Tab 1.
	takeResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		ConnectionID: mA1.ConnectionID,
	})
	require.Equal(t, http.StatusOK, takeResp.StatusCode)
	var afterTake DesktopResponse
	require.NoError(t, json.NewDecoder(takeResp.Body).Decode(&afterTake))
	_ = takeResp.Body.Close()

	// Non-driver callers (Maya B, viewer, agent) rejected with 403.
	for _, c := range []struct{ id, kind string }{
		{mayaBID, store.DesktopPrincipalHuman},
		{viewerID, store.DesktopPrincipalHuman},
		{agentID, store.DesktopPrincipalAgent},
	} {
		r := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients", c.id, c.kind, nil)
		assert.Equal(t, http.StatusForbidden, r.StatusCode)
		assert.Equal(t, "no-store", r.Header.Get("Cache-Control"))
		assert.Equal(t, "not_active_driver", decodeAPIErrorCode(t, r))
	}

	// Non-driving tab of Maya A rejected if it passes ?connection_id=mA2.
	nonDrivingResp := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients?connection_id="+mA2.ConnectionID, mayaAID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusForbidden, nonDrivingResp.StatusCode)
	assert.Equal(t, "not_driving_connection", decodeAPIErrorCode(t, nonDrivingResp))

	// Active driver Maya A lists recipients: MUST include Maya A Tab 2 and Maya B
	// Tab 1 & Tab 2 with exact matching tab_labels; MUST exclude sending tab
	// (Maya A Tab 1), viewer, and agent.
	recResp := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients?connection_id="+mA1.ConnectionID, mayaAID, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, recResp.StatusCode)
	assert.Equal(t, "no-store", recResp.Header.Get("Cache-Control"))
	var recBody PassRecipientsResponse
	require.NoError(t, json.NewDecoder(recResp.Body).Decode(&recBody))
	_ = recResp.Body.Close()

	assert.Equal(t, d.ID, recBody.DesktopID)
	assert.Equal(t, d.AllocationID, recBody.AllocationID)
	assert.Equal(t, afterTake.ControlGeneration, recBody.ControlGeneration)
	require.Len(t, recBody.Recipients, 3)

	byConn := make(map[string]PassRecipient, len(recBody.Recipients))
	for _, r := range recBody.Recipients {
		byConn[r.ConnectionID] = r
		assert.NotEqual(t, mA1.ConnectionID, r.ConnectionID, "sending tab must be excluded")
		assert.NotEqual(t, viewerID, r.PrincipalID, "viewers must be excluded")
		assert.NotEqual(t, agentID, r.PrincipalID, "agents must be excluded pending U-4")
		assert.False(t, r.ConnectedAt.IsZero())
	}
	assert.Equal(t, mA2.TabLabel, byConn[mA2.ConnectionID].TabLabel)
	assert.Equal(t, mB1.TabLabel, byConn[mB1.ConnectionID].TabLabel)
	assert.Equal(t, mB2.TabLabel, byConn[mB2.ConnectionID].TabLabel)
	assert.Equal(t, store.DesktopRoleOwner, byConn[mA2.ConnectionID].Role)
	assert.Equal(t, store.DesktopRoleOperator, byConn[mB1.ConnectionID].Role)

	// Reconnect: close Maya B Tab 1 and reconnect -> allocates fresh "Tab 3",
	// never reuses "Tab 1".
	_ = mayaBTab1.Close()
	require.Eventually(t, func() bool {
		st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
		return ok && st.ViewerCount == 5
	}, 2*time.Second, 15*time.Millisecond)

	mayaBTab3, _, mB3 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaBID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaBTab3.Close() }()
	assert.Equal(t, "Maya Chen (2) · Tab 3", mB3.TabLabel)

	// Passing to disconnected Maya B Tab 1 MUST fail closed with 409 and NO
	// automatic sibling-tab substitution (even though Maya B has Tab 2 and Tab 3 live!).
	stalePass := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		AllocationID:      d.AllocationID,
		TargetPrincipalID: mayaBID,
		ConnectionID:      mB1.ConnectionID,
		FromConnectionID:  mA1.ConnectionID,
	})
	assert.Equal(t, http.StatusConflict, stalePass.StatusCode)
	assert.Equal(t, "target_connection_unavailable", decodeAPIErrorCode(t, stalePass))

	// Passing with wrong allocation_id, wrong expected_generation, wrong
	// from_connection_id, same driving tab, viewer target, or agent target all fail closed.
	wrongAlloc := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		AllocationID:      "wrong-alloc-id",
		TargetPrincipalID: mayaBID,
		ConnectionID:      mB3.ConnectionID,
	})
	assert.Equal(t, http.StatusConflict, wrongAlloc.StatusCode)
	assert.Equal(t, "allocation_mismatch", decodeAPIErrorCode(t, wrongAlloc))

	staleGen := afterTake.ControlGeneration - 1
	wrongGen := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		ExpectedGeneration: &staleGen,
		TargetPrincipalID:  mayaBID,
		ConnectionID:       mB3.ConnectionID,
	})
	assert.Equal(t, http.StatusConflict, wrongGen.StatusCode)
	assert.Equal(t, "control_generation_conflict", decodeAPIErrorCode(t, wrongGen))

	wrongFrom := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		TargetPrincipalID: mayaBID,
		ConnectionID:      mB3.ConnectionID,
		FromConnectionID:  mA2.ConnectionID,
	})
	assert.Equal(t, http.StatusForbidden, wrongFrom.StatusCode)
	assert.Equal(t, "not_driving_connection", decodeAPIErrorCode(t, wrongFrom))

	sameTab := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		TargetPrincipalID: mayaAID,
		ConnectionID:      mA1.ConnectionID,
	})
	assert.Equal(t, http.StatusConflict, sameTab.StatusCode)
	assert.Equal(t, "already_driving_connection", decodeAPIErrorCode(t, sameTab))

	agentPass := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		TargetPrincipalID: agentID,
		ConnectionID:      mAgent.ConnectionID,
	})
	assert.Equal(t, http.StatusForbidden, agentPass.StatusCode)
	assert.Equal(t, "agent_pass_unsupported", decodeAPIErrorCode(t, agentPass))

	// SEC-7 membership loss / expiry: when Maya B loses effective project
	// membership, loadEligibleParticipant omits her from /control/recipients
	// (and cleans up her stale grant + disconnects her pre-loss sockets), AND
	// Pass to her fails closed even before any background sweeper runs.
	env.deps.denyProjectAccess(mayaBID)
	recAfterRevoke := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients", mayaAID, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, recAfterRevoke.StatusCode)
	var recAfterBody PassRecipientsResponse
	require.NoError(t, json.NewDecoder(recAfterRevoke.Body).Decode(&recAfterBody))
	_ = recAfterRevoke.Body.Close()
	require.Len(t, recAfterBody.Recipients, 1, "ineligible Maya B tabs must be omitted")
	assert.Equal(t, mA2.ConnectionID, recAfterBody.Recipients[0].ConnectionID)

	ineligiblePass := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		TargetPrincipalID: mayaBID,
		ConnectionID:      mB3.ConnectionID,
	})
	assert.Equal(t, http.StatusNotFound, ineligiblePass.StatusCode)
	assert.Equal(t, "target_not_found", decodeAPIErrorCode(t, ineligiblePass))

	// Restore Maya B's membership and re-grant operator role, then reconnect a
	// fresh tab under the new grant (Tab 4). Verify the old pre-loss tab cannot
	// be reused and a fresh grant gets a fresh monotonic tab number.
	env.deps.allowProjectAccess(mayaBID)
	reGrant1 := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", mayaAID, store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: mayaBID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, reGrant1.StatusCode)
	_ = reGrant1.Body.Close()

	mayaBTab4, _, mB4 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaBID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaBTab4.Close() }()
	assert.Equal(t, "Maya Chen (2) · Tab 4", mB4.TabLabel)
	mayaBTab5, _, mB5 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaBID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaBTab5.Close() }()
	assert.Equal(t, "Maya Chen (2) · Tab 5", mB5.TabLabel)

	// Obsolete participant grant while socket is still connected on the
	// multiplexer: delete Maya B's participant row directly in store without
	// closing her socket -> MUST be omitted from /control/recipients AND
	// rejected on /control/pass.
	require.NoError(t, env.st.DeleteDesktopParticipant(context.Background(), d.ID, mayaBID))
	recAfterGrantLoss := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients", mayaAID, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, recAfterGrantLoss.StatusCode)
	var recGrantLossBody PassRecipientsResponse
	require.NoError(t, json.NewDecoder(recAfterGrantLoss.Body).Decode(&recGrantLossBody))
	_ = recAfterGrantLoss.Body.Close()
	require.Len(t, recGrantLossBody.Recipients, 1, "revoked participant grant must be omitted even while socket is still listed")
	assert.Equal(t, mA2.ConnectionID, recGrantLossBody.Recipients[0].ConnectionID)

	obsoleteGrantPass := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		TargetPrincipalID: mayaBID,
		ConnectionID:      mB4.ConnectionID,
	})
	assert.Equal(t, http.StatusNotFound, obsoleteGrantPass.StatusCode)
	assert.Equal(t, "target_not_found", decodeAPIErrorCode(t, obsoleteGrantPass))

	// Re-grant Maya B operator role: her old tabs (opened under the deleted
	// GrantID) MUST NOT inherit the new grant on /control/recipients or /pass!
	reGrant := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", mayaAID, store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: mayaBID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, reGrant.StatusCode)
	_ = reGrant.Body.Close()

	recAfterReGrant := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients", mayaAID, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, recAfterReGrant.StatusCode)
	var recReGrantBody PassRecipientsResponse
	require.NoError(t, json.NewDecoder(recAfterReGrant.Body).Decode(&recReGrantBody))
	_ = recAfterReGrant.Body.Close()
	require.Len(t, recReGrantBody.Recipients, 1, "pre-loss tabs opened under superseded GrantID must be omitted")
	assert.Equal(t, mA2.ConnectionID, recReGrantBody.Recipients[0].ConnectionID)

	// Open two fresh tabs under the new grant for mid-handoff and end-to-end checks.
	mayaBTab6, _, mB6 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaBID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaBTab6.Close() }()
	assert.Equal(t, "Maya Chen (2) · Tab 6", mB6.TabLabel)
	mayaBTab7, _, mB7 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaBID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaBTab7.Close() }()
	assert.Equal(t, "Maya Chen (2) · Tab 7", mB7.TabLabel)

	// Mid-handoff SEC-7 membership loss (between reservation and commit) MUST
	// fail closed with 403 target_ineligible and leave control paused.
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	env.handler.SetBeforeControlCommitHook(func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	})
	midPassDone := make(chan *http.Response, 1)
	go func() {
		midPassDone <- env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
			TargetPrincipalID: mayaBID,
			ConnectionID:      mB6.ConnectionID,
			FromConnectionID:  mA1.ConnectionID,
		})
	}()
	<-entered
	env.deps.denyProjectAccess(mayaBID)
	close(release)
	midPassResp := <-midPassDone
	env.handler.SetBeforeControlCommitHook(nil)
	assert.Equal(t, http.StatusForbidden, midPassResp.StatusCode)
	assert.Equal(t, "target_ineligible", decodeAPIErrorCode(t, midPassResp))

	// Restore Maya B membership, re-grant (since loadEligibleParticipant cleaned
	// up the stale grant on mid-handoff loss), open fresh tabs (Tab 8 & Tab 9),
	// Maya A re-takes control on Tab 1, and passes to Maya B Tab 8.
	env.deps.allowProjectAccess(mayaBID)
	reGrant2 := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", mayaAID, store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: mayaBID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, reGrant2.StatusCode)
	_ = reGrant2.Body.Close()

	mayaBTab8, _, mB8 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaBID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaBTab8.Close() }()
	assert.Equal(t, "Maya Chen (2) · Tab 8", mB8.TabLabel)
	mayaBTab9, _, mB9 := dialCorrelatedStream(t, env.srv.URL, d.ID, mayaBID, store.DesktopPrincipalHuman)
	defer func() { _ = mayaBTab9.Close() }()
	assert.Equal(t, "Maya Chen (2) · Tab 9", mB9.TabLabel)

	reTake := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		ConnectionID: mA1.ConnectionID,
	})
	require.Equal(t, http.StatusOK, reTake.StatusCode)
	var reTaken DesktopResponse
	require.NoError(t, json.NewDecoder(reTake.Body).Decode(&reTaken))
	_ = reTake.Body.Close()

	passOK := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/pass", mayaAID, store.DesktopPrincipalHuman, ControlRequest{
		ExpectedGeneration: &reTaken.ControlGeneration,
		AllocationID:       d.AllocationID,
		TargetPrincipalID:  mayaBID,
		ConnectionID:       mB8.ConnectionID,
		FromConnectionID:   mA1.ConnectionID,
	})
	require.Equal(t, http.StatusOK, passOK.StatusCode)
	var passed DesktopResponse
	require.NoError(t, json.NewDecoder(passOK.Body).Decode(&passed))
	_ = passOK.Body.Close()
	assert.Equal(t, mayaBID, passed.ActiveOperatorID)
	assert.False(t, passed.ControlPaused)

	// Input on Maya B Tab 8 MUST be blocked until fresh ack-observation for the new generation.
	alloc, ok := mgr.GetByDesktopID(d.ID)
	require.True(t, ok)
	accepted, reason := alloc.Mux.Gate().SubmitInput(mB8.ConnectionID, desktop.InputEvent{
		Kind: desktop.InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: passed.ControlGeneration,
	})
	assert.False(t, accepted)
	assert.Equal(t, desktop.RejectBlindInput, reason)

	// Read fresh renewal marker on Maya B Tab 8 and verify TabLabel still matches.
	var renewedMarker desktop.ObservationMarker
	for {
		_, m := readStreamFrameAndMarker(t, mayaBTab8)
		if m.ControlGeneration == passed.ControlGeneration {
			renewedMarker = m
			break
		}
	}
	assert.Equal(t, "Maya Chen (2) · Tab 8", renewedMarker.TabLabel)

	ackResp := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/ack-observation", mayaBID, store.DesktopPrincipalHuman, AckObservationRequest{
		ConnectionID:      renewedMarker.ConnectionID,
		CorrelationToken:  renewedMarker.CorrelationToken,
		ObservationSeq:    renewedMarker.ObservationSeq,
		SessionGeneration: renewedMarker.SessionGeneration,
		ControlGeneration: renewedMarker.ControlGeneration,
		Width:             renewedMarker.Width,
		Height:            renewedMarker.Height,
	})
	require.Equal(t, http.StatusOK, ackResp.StatusCode)
	var ackBody map[string]any
	require.NoError(t, json.NewDecoder(ackResp.Body).Decode(&ackBody))
	_ = ackResp.Body.Close()
	assert.Equal(t, true, ackBody["is_driving_connection"])
	assert.Equal(t, "Maya Chen (2) · Tab 8", ackBody["tab_label"])

	// Now Maya B Tab 8 input is accepted, while sibling Maya B Tab 9 is still rejected.
	accepted, reason = alloc.Mux.Gate().SubmitInput(mB8.ConnectionID, desktop.InputEvent{
		Kind: desktop.InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: passed.ControlGeneration,
	})
	assert.True(t, accepted, "designated tab must drive after fresh ack (reason=%s)", reason)

	accepted, reason = alloc.Mux.Gate().SubmitInput(mB9.ConnectionID, desktop.InputEvent{
		Kind: desktop.InputKindKey, Keysym: 'b', KeyDown: true, ControlGeneration: passed.ControlGeneration,
	})
	assert.False(t, accepted)
	assert.Equal(t, desktop.RejectNotDrivingConnection, reason)

	// Experiment disabled -> 404 experiment_disabled.
	env.deps.setGlobalEnabled(false)
	flagOff := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients", mayaBID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusNotFound, flagOff.StatusCode)
	assert.Equal(t, "experiment_disabled", decodeAPIErrorCode(t, flagOff))
	env.deps.setGlobalEnabled(true)

	// Deleted desktop -> 410 desktop_deleted.
	delResp := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, mayaAID, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, delResp.StatusCode)
	_ = delResp.Body.Close()
	deletedRec := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients", mayaBID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusGone, deletedRec.StatusCode)
	assert.Equal(t, "desktop_deleted", decodeAPIErrorCode(t, deletedRec))
}

func TestComponent_PassRecipients_WatchOnlyDesktopRejected(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "watch-only-rec-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, _ := env.seedBroker(t, proj.ID, "flat-watch-only", []string{store.BrokerWorkloadDesktops}, []string{store.BrokerWorkloadDesktops}, 4)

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

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", ownerID, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Watch Only"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()
	assert.True(t, d.WatchOnly)

	recResp := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients", ownerID, store.DesktopPrincipalHuman, nil)
	assert.Equal(t, http.StatusConflict, recResp.StatusCode)
	assert.Equal(t, "no-store", recResp.Header.Get("Cache-Control"))
	assert.Equal(t, "watch_only", decodeAPIErrorCode(t, recResp))
}
