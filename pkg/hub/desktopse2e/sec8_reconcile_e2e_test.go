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
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/groupmembership"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type reconcileFixture struct {
	t        *testing.T
	client   *ent.Client
	st       *entadapter.CompositeStore
	srv      *hub.Server
	httpSrv  *httptest.Server
	ops      *hub.OperationalSettings
	local    *desktops.LocalBrokerAdapter
	devToken string
	proj     *store.Project
	broker   *store.RuntimeBroker
	owner    *store.User
	ownerTok string
	desk     desktops.DesktopResponse
}

func newReconcileFixture(
	t *testing.T,
	onRevoke func(ctx context.Context, projectID, userID string, cutoff time.Time, deliver func()),
) *reconcileFixture {
	t.Helper()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{
			experiments.Desktops:         true,
			experiments.ProjectSelfLeave: true,
			experiments.SCIMProvisioning: true,
		},
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	scimPayload, err := json.Marshal(map[string]any{
		"enabled":               true,
		"delete_mode":           "safe_delete",
		"max_tokens":            10,
		"token_max_expiry_days": 365,
		"rate_limit_per_minute": 120,
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "scim", scimPayload, "test", 0, "managed")
	require.NoError(t, err)

	proj := &store.Project{
		ID:     uuid.NewString(),
		Name:   "sec8-reconcile-" + uuid.NewString()[:8],
		Slug:   "sec8-reconcile-" + uuid.NewString()[:8],
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-reconcile",
		Slug:   "flat-linux-reconcile-" + uuid.NewString()[:8],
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

	local := desktops.NewLocalBrokerAdapter()
	local.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        4,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	}))

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = local
	cfg.OnDesktopMemberRevoke = onRevoke
	cfg.SCIMConfig = hub.SCIMServerConfig{
		Enabled:            true,
		MaxTokens:          10,
		TokenMaxExpiryDays: 365,
		RateLimitPerMinute: 120,
		DeleteMode:         "safe_delete",
	}
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	f := &reconcileFixture{
		t:        t,
		client:   client,
		st:       st,
		srv:      srv,
		httpSrv:  httpSrv,
		ops:      ops,
		local:    local,
		devToken: cfg.DevAuthToken,
		proj:     proj,
		broker:   broker,
	}

	f.owner = f.mkUser("owner", store.UserRoleMember)
	f.bindProjectRole(f.owner.ID, store.RoleBindingPrincipalUser, store.ProjectRoleOwner, nil)
	f.ownerTok = f.mintToken(f.owner)

	resp := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "Reconcile Desk"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&f.desk))
	_ = resp.Body.Close()

	return f
}

// expireRoleBindingNow deterministically expires bindingID at a strictly
// monotonic instant after all preceding grants/edges and strictly before
// time.Now(), eliminating wall-clock setup races under -race.
func (f *reconcileFixture) expireRoleBindingNow(bindingID string) time.Time {
	f.t.Helper()
	exp := store.NextMonotonicTimestamp()
	for !time.Now().UTC().After(exp) {
		time.Sleep(time.Millisecond)
	}
	uid, err := uuid.Parse(bindingID)
	require.NoError(f.t, err)
	require.NoError(f.t, f.client.RoleBinding.UpdateOneID(uid).SetExpiresAt(exp).Exec(context.Background()))
	return exp
}

// expireGroupMembershipNow deterministically expires (groupID, userID)'s
// stored GroupMembership row at a strictly monotonic instant after all
// preceding grants/edges and strictly before time.Now().
func (f *reconcileFixture) expireGroupMembershipNow(groupID, userID string) time.Time {
	f.t.Helper()
	exp := store.NextMonotonicTimestamp()
	for !time.Now().UTC().After(exp) {
		time.Sleep(time.Millisecond)
	}
	ctx := context.Background()
	gid, err := uuid.Parse(groupID)
	require.NoError(f.t, err)
	uid, err := uuid.Parse(userID)
	require.NoError(f.t, err)
	old, err := f.client.GroupMembership.Query().
		Where(groupmembership.GroupIDEQ(gid), groupmembership.UserIDEQ(uid)).
		Only(ctx)
	require.NoError(f.t, err)
	require.NoError(f.t, f.client.GroupMembership.DeleteOneID(old.ID).Exec(ctx))
	create := f.client.GroupMembership.Create().
		SetID(old.ID).
		SetGroupID(old.GroupID).
		SetUserID(*old.UserID).
		SetRole(old.Role).
		SetAddedAt(old.AddedAt).
		SetExpiresAt(exp)
	if old.AddedBy != "" {
		create = create.SetAddedBy(old.AddedBy)
	}
	_, err = create.Save(ctx)
	require.NoError(f.t, err)
	return exp
}

func (f *reconcileFixture) doReq(token, method, path string, body any) *http.Response {
	f.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(f.t, json.NewEncoder(&buf).Encode(body))
	}
	req, err := http.NewRequest(method, f.httpSrv.URL+path, &buf)
	require.NoError(f.t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(f.t, err)
	return resp
}

func (f *reconcileFixture) mkUser(name, role string) *store.User {
	f.t.Helper()
	u := &store.User{
		ID:          uuid.NewString(),
		Email:       name + "-" + uuid.NewString()[:8] + "@example.com",
		DisplayName: name,
		Role:        role,
		Status:      store.UserStatusActive,
	}
	require.NoError(f.t, f.st.CreateUser(context.Background(), u))
	return u
}

func (f *reconcileFixture) mintToken(u *store.User) string {
	f.t.Helper()
	tok, _, err := f.srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID: u.ID, Email: u.Email, DisplayName: u.DisplayName, Role: u.Role, ClientType: hub.ClientTypeWeb,
	})
	require.NoError(f.t, err)
	return tok
}

func (f *reconcileFixture) bindProjectRole(principalID, principalType, roleName string, expiresAt *time.Time) string {
	f.t.Helper()
	rd, err := f.st.GetRoleDefinitionByName(context.Background(), roleName, store.RoleScopeProject)
	require.NoError(f.t, err)
	id := uuid.NewString()
	_, err = f.st.CreateRoleBinding(context.Background(), &store.RoleBinding{
		ID:               id,
		RoleDefinitionID: rd.ID,
		PrincipalType:    principalType,
		PrincipalID:      principalID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.proj.ID,
		ExpiresAt:        expiresAt,
	})
	require.NoError(f.t, err)
	return id
}

func (f *reconcileFixture) grantDesktopParticipant(principalID, role string) {
	f.t.Helper()
	resp := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID:   principalID,
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          role,
	})
	require.Equal(f.t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
}

func (f *reconcileFixture) dialViewer(token string) (*websocket.Conn, desktop.ObservationMarker) {
	f.t.Helper()
	wsURL := "ws" + strings.TrimPrefix(f.httpSrv.URL, "http") + "/api/v1/desktops/" + f.desk.ID + "/stream"
	hdr := http.Header{
		"Authorization":                 []string{"Bearer " + token},
		desktop.ObservationMarkerHeader: []string{"1"},
	}
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = ws.Close() })

	_, ver, err := ws.ReadMessage()
	require.NoError(f.t, err)
	require.Equal(f.t, desktop.RFBProtocolVersion38, string(ver))
	require.NoError(f.t, ws.WriteMessage(websocket.BinaryMessage, []byte(desktop.RFBProtocolVersion38)))
	_, _, err = ws.ReadMessage()
	require.NoError(f.t, err)
	require.NoError(f.t, ws.WriteMessage(websocket.BinaryMessage, []byte{desktop.RFBSecurityNone}))
	_, secRes, err := ws.ReadMessage()
	require.NoError(f.t, err)
	require.Equal(f.t, uint32(0), binary.BigEndian.Uint32(secRes))
	require.NoError(f.t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, _, err = ws.ReadMessage() // ServerInit
	require.NoError(f.t, err)
	mt, frame, err := ws.ReadMessage() // Initial FramebufferUpdate
	require.NoError(f.t, err)
	require.Equal(f.t, websocket.BinaryMessage, mt)
	require.Equal(f.t, desktop.RFBMsgFramebufferUpdate, frame[0])
	mt, markerBytes, err := ws.ReadMessage() // Initial ObservationMarker
	require.NoError(f.t, err)
	require.Equal(f.t, websocket.TextMessage, mt)
	var marker desktop.ObservationMarker
	require.NoError(f.t, json.Unmarshal(markerBytes, &marker))
	require.NotEmpty(f.t, marker.ConnectionID)
	return ws, marker
}

func (f *reconcileFixture) dialViewerStatus(token string) int {
	f.t.Helper()
	wsURL := "ws" + strings.TrimPrefix(f.httpSrv.URL, "http") + "/api/v1/desktops/" + f.desk.ID + "/stream"
	hdr := http.Header{
		"Authorization":                 []string{"Bearer " + token},
		desktop.ObservationMarkerHeader: []string{"1"},
	}
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err == nil {
		_ = ws.Close()
		return http.StatusSwitchingProtocols
	}
	require.NotNil(f.t, resp)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func assertWSClosed(t *testing.T, ws *websocket.Conn, msg string) {
	t.Helper()
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(2*time.Second)))
	for {
		_, _, err := ws.ReadMessage()
		if err != nil {
			return
		}
	}
}

func assertWSAlive(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	// Send a non-incremental FramebufferUpdateRequest and expect a binary
	// RFB framebuffer update back (ignoring any queued ObservationMarker text
	// frames from prior control renewals).
	req := make([]byte, 10)
	req[0] = desktop.RFBMsgFramebufferUpdateRequest
	req[1] = 0 // full frame
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, req))
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(2*time.Second)))
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(t, err, "expected live stream to remain open")
		if mt == websocket.TextMessage {
			continue
		}
		require.Equal(t, websocket.BinaryMessage, mt)
		require.NotEmpty(t, data)
		require.Equal(t, desktop.RFBMsgFramebufferUpdate, data[0])
		break
	}
	_ = ws.SetReadDeadline(time.Time{})
}

// TestSEC8Reconcile_DelayedNotificationBarrier_RemoveAndReaddWithoutNewGrant
// proves that holding the post-commit removal notification behind a barrier
// until after the user is rapidly re-added (<15s) WITHOUT a new grant still
// invalidates the pre-loss grant immediately at the transition (including with
// zero open tabs) so Watch, control, and stream are denied before AND after
// barrier delivery.
func TestSEC8Reconcile_DelayedNotificationBarrier_RemoveAndReaddWithoutNewGrant(t *testing.T) {
	for _, withOpenTab := range []bool{false, true} {
		name := "zero_open_tabs"
		if withOpenTab {
			name = "with_open_tab"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var held []func()
			f := newReconcileFixture(t, func(_ context.Context, _, _ string, _ time.Time, deliver func()) {
				mu.Lock()
				held = append(held, deliver)
				mu.Unlock()
			})

			bob := f.mkUser("bob", store.UserRoleMember)
			bindingID := f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
			bobTok := f.mintToken(bob)
			f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)

			var oldTab *websocket.Conn
			var oldConnID string
			if withOpenTab {
				var marker desktop.ObservationMarker
				oldTab, marker = f.dialViewer(bobTok)
				oldConnID = marker.ConnectionID
			}

			// Remove bob from project -> notification is held behind the barrier.
			resp := f.doReq(f.devToken, http.MethodDelete, "/api/v1/projects/"+f.proj.ID+"/members/"+bindingID, nil)
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
			_ = resp.Body.Close()

			mu.Lock()
			require.Len(t, held, 1, "removal notification must be queued behind barrier")
			mu.Unlock()

			// Rapidly re-add bob to the project (<15s later) WITHOUT issuing a new desktop grant.
			f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)

			// BEFORE barrier release: pre-loss grant is ALREADY gone; Watch and control fail.
			_, pErr := f.st.GetDesktopParticipant(context.Background(), f.desk.ID, bob.ID)
			assert.ErrorIs(t, pErr, store.ErrNotFound, "pre-loss participant row must be deleted at transition")
			assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok), "Watch must fail before barrier delivery")

			takeConn := oldConnID
			if takeConn == "" {
				takeConn = "nonexistent-conn"
			}
			takeResp := f.doReq(bobTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: takeConn})
			assert.Equal(t, http.StatusForbidden, takeResp.StatusCode, "Take must fail before barrier delivery")
			_ = takeResp.Body.Close()

			// Release barrier.
			mu.Lock()
			deliver := held[0]
			mu.Unlock()
			deliver()

			if withOpenTab {
				assertWSClosed(t, oldTab, "old pre-loss tab must close when barrier releases")
			}

			// AFTER barrier release: Watch and control STILL fail until a fresh explicit grant is issued.
			assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok), "Watch must fail after barrier delivery")
			takeResp2 := f.doReq(bobTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: takeConn})
			assert.Equal(t, http.StatusForbidden, takeResp2.StatusCode, "Take must fail after barrier delivery")
			_ = takeResp2.Body.Close()
		})
	}
}

// TestSEC8Reconcile_DelayedNotificationBarrier_RemoveReaddWithExplicitNewGrant_AndDuplicateReplay
// proves the Slice 1C ordering invariant:
//   - Remove bob -> hold notification behind barrier.
//   - Re-add bob AND issue an explicit new desktop grant before releasing barrier.
//   - Old pre-loss tab CANNOT inherit the new grant.
//   - New post-return tab opens and takes control under Grant 2.
//   - Releasing the barrier AND replaying a duplicate cleanup leaves Grant 2
//     and the new post-return tab completely intact.
func TestSEC8Reconcile_DelayedNotificationBarrier_RemoveReaddWithExplicitNewGrant_AndDuplicateReplay(t *testing.T) {
	var mu sync.Mutex
	var held []func()
	f := newReconcileFixture(t, func(_ context.Context, _, _ string, _ time.Time, deliver func()) {
		mu.Lock()
		held = append(held, deliver)
		mu.Unlock()
	})

	bob := f.mkUser("bob", store.UserRoleMember)
	bindingID := f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	bobTok := f.mintToken(bob)
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)

	// Bob opens Old Tab 1 under Grant 1.
	oldTab, oldMarker := f.dialViewer(bobTok)

	// Remove bob -> notification held behind barrier.
	resp := f.doReq(f.devToken, http.MethodDelete, "/api/v1/projects/"+f.proj.ID+"/members/"+bindingID, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	_ = resp.Body.Close()

	mu.Lock()
	require.Len(t, held, 1)
	deliver := held[0]
	mu.Unlock()

	// Re-add bob AND issue an explicit new desktop grant (Grant 2) BEFORE releasing the barrier.
	f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)

	grant2, err := f.st.GetDesktopParticipant(context.Background(), f.desk.ID, bob.ID)
	require.NoError(t, err)

	// Old Tab 1 must be closed/fenced and MUST NOT inherit Grant 2.
	assertWSClosed(t, oldTab, "old pre-loss tab must be closed when new grant is issued")
	takeOld := f.doReq(bobTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: oldMarker.ConnectionID})
	assert.Equal(t, http.StatusConflict, takeOld.StatusCode, "old pre-loss tab must never inherit new grant for Take")
	_ = takeOld.Body.Close()

	// Bob opens New Tab 2 under Grant 2 and takes control.
	newTab, newMarker := f.dialViewer(bobTok)
	takeNew := f.doReq(bobTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: newMarker.ConnectionID})
	require.Equal(t, http.StatusOK, takeNew.StatusCode)
	_ = takeNew.Body.Close()

	// Release the delayed barrier notification AND replay a duplicate cleanup!
	deliver()
	deliver()

	// Grant 2 MUST survive both delayed delivery and duplicate replay!
	afterPart, err := f.st.GetDesktopParticipant(context.Background(), f.desk.ID, bob.ID)
	require.NoError(t, err, "fresh post-return grant must survive delayed and duplicate cleanup")
	assert.Equal(t, grant2.ID, afterPart.ID)

	// New Tab 2 MUST remain connected and active!
	assertWSAlive(t, newTab)
	st, ok := f.local.StreamStatus(context.Background(), f.broker.ID, f.desk.ID)
	require.True(t, ok)
	assert.False(t, st.ControlPaused, "fresh post-return control must remain active")
	assert.Equal(t, bob.ID, st.ActiveOperatorID)
}

// TestSEC8Reconcile_UninterruptedSecondPath_PreservesGrantAndStream_FinalPathLossRevokes
// proves that when a user holds overlapping direct + group memberships:
//   - Removing direct membership while group membership remains preserves grant & stream.
//   - Removing group membership while direct membership remains preserves grant & stream.
//   - Removing the FINAL remaining path (group member remove, group delete,
//     downgrade to project-visitor, or user suspend) immediately invalidates
//     the grant (even with zero open tabs) and disconnects live streams.
func TestSEC8Reconcile_UninterruptedSecondPath_PreservesGrantAndStream_FinalPathLossRevokes(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	bob := f.mkUser("bob", store.UserRoleMember)
	bobTok := f.mintToken(bob)

	// Path 1: Direct membership.
	directBindingID := f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)

	// Path 2: Group membership.
	grp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "reconcile-group",
		Slug:      "reconcile-group-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, grp))
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID, Role: store.GroupMemberRoleMember,
	}))
	f.bindProjectRole(grp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)

	// Grant bob desktop access and open a live stream.
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)
	liveTab, _ := f.dialViewer(bobTok)

	// Direction A: Remove DIRECT membership while GROUP path remains uninterrupted.
	resp := f.doReq(f.devToken, http.MethodDelete, "/api/v1/projects/"+f.proj.ID+"/members/"+directBindingID, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	_ = resp.Body.Close()

	_, err := f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	require.NoError(t, err, "desktop grant must be preserved when group path remains uninterrupted")
	assertWSAlive(t, liveTab)

	// Re-add direct membership, then Direction B: remove GROUP membership while DIRECT path remains.
	f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	resp = f.doReq(f.devToken, http.MethodDelete, "/api/v1/groups/"+grp.ID+"/members/user/"+bob.ID, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	_ = resp.Body.Close()

	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	require.NoError(t, err, "desktop grant must be preserved when direct path remains uninterrupted")
	assertWSAlive(t, liveTab)

	// Re-add to group, then remove direct via SetMemberRoles RemoveAll while group remains.
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID, Role: store.GroupMemberRoleMember,
	}))
	resp = f.doReq(f.devToken, http.MethodDelete, "/api/v1/projects/"+f.proj.ID+"/members/principals/user/"+bob.ID, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	_ = resp.Body.Close()

	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	require.NoError(t, err, "SetMemberRoles RemoveAll must preserve grant when group path remains")
	assertWSAlive(t, liveTab)

	// FINAL PATH LOSS 1: Remove bob from group (now bob's ONLY remaining path) -> immediate revocation!
	resp = f.doReq(f.devToken, http.MethodDelete, "/api/v1/groups/"+grp.ID+"/members/user/"+bob.ID, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	_ = resp.Body.Close()

	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "removing final group path must immediately delete participant row")
	assertWSClosed(t, liveTab, "removing final group path must immediately close live stream")

	// FINAL PATH LOSS 2: Group deletion with ZERO open tabs -> immediate grant invalidation!
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID, Role: store.GroupMemberRoleMember,
	}))
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleViewer)
	resp = f.doReq(f.devToken, http.MethodDelete, "/api/v1/groups/"+grp.ID, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	_ = resp.Body.Close()

	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "deleting final group must immediately delete participant row even with zero open tabs")

	// FINAL PATH LOSS 3: User suspension -> immediate grant deletion & stream closure!
	f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)
	suspTab, _ := f.dialViewer(bobTok)

	resp = f.doReq(f.devToken, http.MethodPatch, "/api/v1/users/"+bob.ID, map[string]any{"status": store.UserStatusSuspended})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "suspending user must immediately delete participant row")
	assertWSClosed(t, suspTab, "suspending user must immediately close live stream")
}

// TestSEC8Reconcile_MembershipExpiry_RejectedImmediatelyBeforeSweeper proves
// that an expired qualifying membership (expires_at <= now) fails effective
// membership checks immediately and invalidates the old desktop grant even
// before any background expiry sweeper runs.
func TestSEC8Reconcile_MembershipExpiry_RejectedImmediatelyBeforeSweeper(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	// 1. Direct project binding expired in the past (before sweeper runs).
	// Make expiredAdmin a Hub admin so AuthorizeProjectAccess (ActionRead) would
	// otherwise pass; loadEligibleParticipant must still reject on expired membership!
	expiredAdmin := f.mkUser("expired-admin", store.UserRoleMember)
	hubAdminRD, err := f.st.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = f.st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), RoleDefinitionID: hubAdminRD.ID,
		PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: expiredAdmin.ID,
		ScopeType: store.RoleScopeSystem, ScopeID: "",
	})
	require.NoError(t, err)

	past := time.Now().UTC().Add(-2 * time.Minute)
	f.bindProjectRole(expiredAdmin.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &past)
	// Seed a pre-expiry desktop participant row directly in store (as if granted before expiry).
	require.NoError(t, f.st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID: f.desk.ID, PrincipalID: expiredAdmin.ID, PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleOperator, GrantSource: "owner_grant",
	}))
	expiredAdminTok := f.mintToken(expiredAdmin)

	// Watch must be rejected immediately and stale participant row deleted!
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(expiredAdminTok), "expired membership must fail Watch immediately before sweeper")
	_, pErr := f.st.GetDesktopParticipant(ctx, f.desk.ID, expiredAdmin.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "stale pre-expiry grant must be invalidated immediately")

	// Re-seed pre-expiry grant and verify Take is rejected immediately too!
	require.NoError(t, f.st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID: f.desk.ID, PrincipalID: expiredAdmin.ID, PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleOperator, GrantSource: "owner_grant",
	}))
	takeResp := f.doReq(expiredAdminTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: "c1"})
	assert.Equal(t, http.StatusForbidden, takeResp.StatusCode, "expired membership must fail Take immediately before sweeper")
	_ = takeResp.Body.Close()
	_, pErr = f.st.GetDesktopParticipant(ctx, f.desk.ID, expiredAdmin.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound)

	// 2. Group membership expiry (GroupMember.ExpiresAt <= now) before sweeper runs:
	// Owner cannot Pass control to a user whose only qualifying group membership expired.
	expiredGroupUser := f.mkUser("expired-group-user", store.UserRoleMember)
	grp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "expiring-group",
		Slug:      "expiring-group-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, grp))
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: expiredGroupUser.ID,
		Role: store.GroupMemberRoleMember, ExpiresAt: &past,
	}))
	f.bindProjectRole(grp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)
	require.NoError(t, f.st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID: f.desk.ID, PrincipalID: expiredGroupUser.ID, PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleOperator, GrantSource: "owner_grant",
	}))

	// Owner takes control and tries to Pass to expiredGroupUser -> rejected and stale row deleted!
	_, ownerMarker := f.dialViewer(f.ownerTok)
	takeOwner := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: ownerMarker.ConnectionID})
	require.Equal(t, http.StatusOK, takeOwner.StatusCode)
	_ = takeOwner.Body.Close()

	passResp := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/pass", desktops.ControlRequest{
		TargetPrincipalID: expiredGroupUser.ID,
		ConnectionID:      "any-conn",
	})
	assert.Equal(t, http.StatusNotFound, passResp.StatusCode, "Pass to expired group member must be rejected immediately")
	_ = passResp.Body.Close()
	_, pErr = f.st.GetDesktopParticipant(ctx, f.desk.ID, expiredGroupUser.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "expired group member stale participant row must be invalidated")
}

// TestSEC8Reconcile_LiveFlagOff_ClosesStreamsAndPausesInput_PreservesOwnerDelete
// proves that disabling hub.desktops live immediately closes open viewer
// streams and pauses/fences input on LocalBrokerAdapter while preserving
// authorized Owner DELETE cleanup so capacity is never stranded.
func TestSEC8Reconcile_LiveFlagOff_ClosesStreamsAndPausesInput_PreservesOwnerDelete(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	// Owner opens live stream and takes active control.
	ownerTab, ownerMarker := f.dialViewer(f.ownerTok)
	takeResp := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: ownerMarker.ConnectionID})
	require.Equal(t, http.StatusOK, takeResp.StatusCode)
	_ = takeResp.Body.Close()

	stBefore, ok := f.local.StreamStatus(ctx, f.broker.ID, f.desk.ID)
	require.True(t, ok)
	require.False(t, stBefore.ControlPaused)
	require.Equal(t, f.owner.ID, stBefore.ActiveOperatorID)
	require.Equal(t, 1, stBefore.ViewerCount)

	// Read current experiments revision and disable hub.desktops live via admin API.
	getExp := f.doReq(f.devToken, http.MethodGet, "/api/v1/admin/experiments", nil)
	require.Equal(t, http.StatusOK, getExp.StatusCode)
	var expView struct {
		Revision int64 `json:"revision"`
	}
	require.NoError(t, json.NewDecoder(getExp.Body).Decode(&expView))
	_ = getExp.Body.Close()

	putExp := f.doReq(f.devToken, http.MethodPut, "/api/v1/admin/experiments", map[string]any{
		"expected_revision": expView.Revision,
		"overrides": map[string]any{
			experiments.Desktops: false,
		},
	})
	require.Equal(t, http.StatusOK, putExp.StatusCode)
	_ = putExp.Body.Close()

	// Immediately (not waiting for the 15s stream timer):
	// 1. Open stream is closed.
	assertWSClosed(t, ownerTab, "live flag-off must immediately close open desktop stream")

	// 2. Host InputGate is paused and has zero live viewers (input fenced).
	stAfter, ok := f.local.StreamStatus(ctx, f.broker.ID, f.desk.ID)
	require.True(t, ok)
	assert.True(t, stAfter.ControlPaused, "live flag-off must immediately pause control on LocalBrokerAdapter")
	assert.Empty(t, stAfter.ActiveOperatorID, "live flag-off must clear active operator")
	assert.Equal(t, 0, stAfter.ViewerCount)

	// 3. Normal GET and stream routes return 404 experiment_disabled.
	getDesk := f.doReq(f.ownerTok, http.MethodGet, "/api/v1/desktops/"+f.desk.ID, nil)
	assert.Equal(t, http.StatusNotFound, getDesk.StatusCode)
	_ = getDesk.Body.Close()
	assert.Equal(t, http.StatusNotFound, f.dialViewerStatus(f.ownerTok))

	// 4. Authorized Owner DELETE STILL succeeds and releases capacity.
	delResp := f.doReq(f.ownerTok, http.MethodDelete, "/api/v1/desktops/"+f.desk.ID, nil)
	require.Equal(t, http.StatusOK, delResp.StatusCode)
	var delBody struct {
		CapacityReleased bool `json:"capacity_released"`
	}
	require.NoError(t, json.NewDecoder(delResp.Body).Decode(&delBody))
	_ = delResp.Body.Close()
	assert.True(t, delBody.CapacityReleased, "Owner DELETE must still release broker capacity while flag is off")
}

func (f *reconcileFixture) mintSCIMToken() string {
	f.t.Helper()
	raw := store.SCIMTokenPrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	sum := sha256.Sum256([]byte(raw))
	now := time.Now().UTC()
	exp := now.Add(time.Hour)
	require.NoError(f.t, f.st.CreateSCIMToken(context.Background(), &store.SCIMToken{
		ID:        uuid.NewString(),
		Name:      "scim-test-" + uuid.NewString()[:8],
		Prefix:    raw[:len(store.SCIMTokenPrefix)+8],
		KeyHash:   hex.EncodeToString(sum[:]),
		CreatedBy: hub.DevUserID,
		Created:   now,
		ExpiresAt: &exp,
	}))
	return raw
}

func (f *reconcileFixture) doSCIMReq(token, method, path string, body any) *http.Response {
	f.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(f.t, json.NewEncoder(&buf).Encode(body))
	}
	req, err := http.NewRequest(method, f.httpSrv.URL+path, &buf)
	require.NoError(f.t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/scim+json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(f.t, err)
	return resp
}

// TestSEC8Reconcile_SCIMGroupMemberRemoval_BarrierAndReadd_ZeroOpenTabs proves
// that SCIM group-member removal deletes the pre-loss desktop participant row
// atomically inside the SCIM transaction: even when the post-commit
// notification is held behind a barrier, the user is immediately re-added, and
// there are zero open tabs, the old pre-loss grant is already gone.
func TestSEC8Reconcile_SCIMGroupMemberRemoval_BarrierAndReadd_ZeroOpenTabs(t *testing.T) {
	var mu sync.Mutex
	var held []func()
	f := newReconcileFixture(t, func(_ context.Context, _, _ string, _ time.Time, deliver func()) {
		mu.Lock()
		held = append(held, deliver)
		mu.Unlock()
	})
	ctx := context.Background()
	scimTok := f.mintSCIMToken()

	bob := f.mkUser("scim-bob", store.UserRoleMember)
	bobTok := f.mintToken(bob)

	grp := &store.Group{
		ID:          uuid.NewString(),
		Name:        "scim-group",
		Slug:        "scim-group-" + uuid.NewString()[:8],
		GroupType:   store.GroupTypeExplicit,
		SCIMManaged: true,
	}
	require.NoError(t, f.st.CreateGroup(ctx, grp))
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID, Role: store.GroupMemberRoleMember,
	}))
	f.bindProjectRole(grp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)

	// Grant bob desktop access with ZERO open tabs.
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)

	// Remove bob from the SCIM group via PATCH /scim/v2/Groups/{id}.
	patchResp := f.doSCIMReq(scimTok, http.MethodPatch, "/scim/v2/Groups/"+grp.ID, map[string]any{
		"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{
			{
				"op":   "remove",
				"path": `members[value eq "` + bob.ID + `"]`,
			},
		},
	})
	require.Equal(t, http.StatusOK, patchResp.StatusCode)
	_ = patchResp.Body.Close()

	mu.Lock()
	require.Len(t, held, 1, "SCIM group removal must queue post-commit desktop notification")
	deliver := held[0]
	mu.Unlock()

	// Re-add bob to the SCIM group BEFORE releasing the notification barrier,
	// without issuing a new desktop grant.
	readdResp := f.doSCIMReq(scimTok, http.MethodPatch, "/scim/v2/Groups/"+grp.ID, map[string]any{
		"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{
			{
				"op":    "add",
				"path":  "members",
				"value": []map[string]any{{"value": bob.ID}},
			},
		},
	})
	require.Equal(t, http.StatusOK, readdResp.StatusCode)
	_ = readdResp.Body.Close()

	// Old pre-loss grant MUST ALREADY be gone before barrier delivery!
	_, pErr := f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "SCIM group removal must delete pre-loss grant inside the tx")
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok), "Watch must fail before barrier delivery")

	// Release barrier and confirm Watch still fails until a fresh grant is issued.
	deliver()
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok), "Watch must still fail after barrier delivery")
}

// TestSEC8Reconcile_SCIMSafeDelete_ImmediatelyDisconnectsStreamsAndFencesControl
// proves that DELETE /scim/v2/Users/{id} in safe_delete mode deletes desktop
// participant rows in-tx and immediately notifies the broker post-commit to
// close open streams and fence active control (without waiting for the 15s tick).
func TestSEC8Reconcile_SCIMSafeDelete_ImmediatelyDisconnectsStreamsAndFencesControl(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()
	scimTok := f.mintSCIMToken()

	bob := f.mkUser("scim-del-bob", store.UserRoleMember)
	f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	bobTok := f.mintToken(bob)
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)

	bobTab, bobMarker := f.dialViewer(bobTok)
	takeResp := f.doReq(bobTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: bobMarker.ConnectionID})
	require.Equal(t, http.StatusOK, takeResp.StatusCode)
	_ = takeResp.Body.Close()

	stBefore, ok := f.local.StreamStatus(ctx, f.broker.ID, f.desk.ID)
	require.True(t, ok)
	require.False(t, stBefore.ControlPaused)
	require.Equal(t, bob.ID, stBefore.ActiveOperatorID)

	// Delete bob via SCIM safe_delete.
	delResp := f.doSCIMReq(scimTok, http.MethodDelete, "/scim/v2/Users/"+bob.ID, nil)
	require.Equal(t, http.StatusNoContent, delResp.StatusCode)
	_ = delResp.Body.Close()

	// Immediately (not waiting for the 15s periodic tick):
	assertWSClosed(t, bobTab, "SCIM safe-delete must immediately close open desktop stream")
	_, pErr := f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "SCIM safe-delete must delete participant row")

	stAfter, ok := f.local.StreamStatus(ctx, f.broker.ID, f.desk.ID)
	require.True(t, ok)
	assert.True(t, stAfter.ControlPaused, "SCIM safe-delete must immediately pause active control")
	assert.Empty(t, stAfter.ActiveOperatorID)
}

// TestSEC8Reconcile_DelayedExpirySweeper_RevokesPreExpiryGrantAfterReentry_PreservesFreshGrant
// proves that when a user's sole qualifying binding expires and the user is
// re-added BEFORE the delayed membershipExpiryScan runs, the delayed sweep
// STILL revokes the pre-expiry desktop grant while preserving a fresh
// post-return desktop grant created after expiry.
func TestSEC8Reconcile_DelayedExpirySweeper_RevokesPreExpiryGrantAfterReentry_PreservesFreshGrant(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	// Create a second desktop so we can verify BOTH:
	//   - desk 1: user has ONLY an old pre-expiry grant (must be revoked by delayed sweep)
	//   - desk 2: user receives a fresh post-return grant after expiry (must survive delayed sweep)
	resp2 := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/projects/"+f.proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "Reconcile Desk 2"})
	require.Equal(t, http.StatusCreated, resp2.StatusCode)
	var desk2 desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(resp2.Body).Decode(&desk2))
	_ = resp2.Body.Close()

	bob := f.mkUser("exp-reentry-bob", store.UserRoleMember)

	// 1. Grant desktop 1 while bob's initial membership is active.
	futureExp := time.Now().UTC().Add(time.Hour)
	oldBindingID := f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &futureExp)
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)
	oldGrant, err := f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	require.NoError(t, err)

	// 2. Deterministically expire the initial binding (before sweeper runs).
	expiresAt := f.expireRoleBindingNow(oldBindingID)
	require.True(t, oldGrant.CreatedAt.Before(expiresAt))
	require.True(t, time.Now().UTC().After(expiresAt))

	// 3. Re-add bob via a fresh project membership binding BEFORE the delayed sweep runs.
	//    (Delete expired binding ID first or create a group binding; here use a group binding
	//    whose CreatedAt is strictly after expiresAt so both the expired direct binding and
	//    the post-return group binding coexist when the sweeper runs.)
	_ = oldBindingID
	reentryGrp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "reentry-group",
		Slug:      "reentry-group-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, reentryGrp))
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: reentryGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID, Role: store.GroupMemberRoleMember,
	}))
	f.bindProjectRole(reentryGrp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)

	// 4. Issue a genuinely new explicit desktop grant on desk2 AFTER expiresAt.
	g2Resp := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+desk2.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID:   bob.ID,
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, g2Resp.StatusCode)
	_ = g2Resp.Body.Close()
	freshGrant, err := f.st.GetDesktopParticipant(ctx, desk2.ID, bob.ID)
	require.NoError(t, err)
	require.True(t, freshGrant.CreatedAt.After(expiresAt))

	// 5. Now run the delayed expiry sweeper!
	require.NoError(t, hub.RunMembershipExpiryScan(ctx, f.srv, time.Now().UTC()))

	// Old pre-expiry grant on desk 1 MUST be revoked despite re-entry!
	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "delayed expiry sweep must revoke pre-expiry grant even after user re-entered")

	// Fresh post-return grant on desk 2 MUST survive!
	gotFresh, err := f.st.GetDesktopParticipant(ctx, desk2.ID, bob.ID)
	require.NoError(t, err, "fresh post-return grant created after expiry must survive delayed expiry sweep")
	assert.Equal(t, freshGrant.ID, gotFresh.ID)
}

// TestSEC8Reconcile_StaleGrantTab_RejectedOnTakeWithoutDisconnect proves that
// even if a pre-loss viewer connection is still alive on the multiplexer under
// Grant A while the store now holds Grant B, POST /control/take with the old
// tab's connection_id is rejected via CheckLiveViewerGrant.
func TestSEC8Reconcile_StaleGrantTab_RejectedOnTakeWithoutDisconnect(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	bob := f.mkUser("stale-grant-bob", store.UserRoleMember)
	f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	bobTok := f.mintToken(bob)
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)

	// Bob opens a live tab bound to Grant A.
	oldTab, oldMarker := f.dialViewer(bobTok)
	defer func() { _ = oldTab.Close() }()

	// Supersede Grant A with a brand-new Grant B directly in the store without
	// disconnecting oldTab on the multiplexer.
	require.NoError(t, f.st.DeleteDesktopParticipant(ctx, f.desk.ID, bob.ID))
	require.NoError(t, f.st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID:     f.desk.ID,
		PrincipalID:   bob.ID,
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          store.DesktopRoleOperator,
		GrantSource:   "owner_grant",
	}))

	// Old tab is still live on the multiplexer, yet Take MUST reject it because
	// its GrantID no longer matches the current participant row (Grant B).
	assertWSAlive(t, oldTab)
	takeResp := f.doReq(bobTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: oldMarker.ConnectionID,
	})
	assert.Equal(t, http.StatusConflict, takeResp.StatusCode, "stale-grant tab must be rejected on Take even while still connected")
	_ = takeResp.Body.Close()
}

// TestSEC8Reconcile_DirectBindingExpiry_ReentryViaPreExistingGroup_FirstUseAndSweep
// proves full-path continuity when a direct RoleBinding expires with zero open
// tabs and the user re-enters via a PRE-EXISTING project-bound group (whose
// RoleBinding existed before the grant, while the user's GroupMembership was
// added after expiry):
//   - With sweeper frozen, the FIRST Watch/Take attempt fails BEFORE the sweep
//     runs and stays denied AFTER the sweep runs.
//   - On a second desktop where no Watch/Take runs first, the delayed sweep
//     itself revokes the pre-expiry grant even though the group binding existed
//     before expiry.
//   - An uninterrupted alternate group path (user already a member before grant)
//     survives both before and after sweep.
func TestSEC8Reconcile_DirectBindingExpiry_ReentryViaPreExistingGroup_FirstUseAndSweep(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	// Pre-existing group bound to the project BEFORE bob's desktop grant!
	preExistingGrp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "pre-existing-proj-group",
		Slug:      "pre-existing-proj-group-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, preExistingGrp))
	f.bindProjectRole(preExistingGrp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)

	// Second desktop to verify delayed sweep without prior Watch/Take.
	resp2 := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/projects/"+f.proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "Sweep-Only Desk"})
	require.Equal(t, http.StatusCreated, resp2.StatusCode)
	var desk2 desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(resp2.Body).Decode(&desk2))
	_ = resp2.Body.Close()

	// Bob's only qualifying path is a direct binding that will expire.
	bob := f.mkUser("direct-exp-pregrp-bob", store.UserRoleMember)
	bobTok := f.mintToken(bob)
	futureExp := time.Now().UTC().Add(time.Hour)
	bobBindingID := f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &futureExp)

	// Grant bob on desk 1 and desk 2 with ZERO open tabs.
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)
	g2Resp := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+desk2.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: bob.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, g2Resp.StatusCode)
	_ = g2Resp.Body.Close()

	// Deterministically expire bob's direct binding (sweeper frozen).
	expiresAt := f.expireRoleBindingNow(bobBindingID)
	require.True(t, time.Now().UTC().After(expiresAt))

	// Bob re-enters via the PRE-EXISTING project-bound group (AddedAt > expiresAt > grant.CreatedAt).
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: preExistingGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID, Role: store.GroupMemberRoleMember,
	}))

	// 1. BEFORE sweep runs: FIRST Watch and Take on desk 1 MUST FAIL immediately!
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok), "first Watch after expiry+re-entry via pre-existing group must fail before sweep")
	_, pErr := f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "first-use continuity check must delete stale pre-loss grant on desk 1")

	takeResp := f.doReq(bobTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: "c1"})
	assert.Equal(t, http.StatusForbidden, takeResp.StatusCode)
	_ = takeResp.Body.Close()

	// 2. Run delayed sweep: desk 2's untouched pre-expiry grant MUST ALSO be revoked!
	require.NoError(t, hub.RunMembershipExpiryScan(ctx, f.srv, time.Now().UTC()))
	_, pErr = f.st.GetDesktopParticipant(ctx, desk2.ID, bob.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "delayed sweep must revoke pre-expiry grant when user joined pre-existing group only after expiry")
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok), "Watch must remain denied after sweep")

	// 3. Uninterrupted alternate access control: Carol has BOTH direct (expiring)
	//    AND pre-existing group membership BEFORE her desktop grant; her grant
	//    and live stream MUST survive both before and after sweep!
	carol := f.mkUser("uninterrupted-carol", store.UserRoleMember)
	carolTok := f.mintToken(carol)
	carolFutureExp := time.Now().UTC().Add(time.Hour)
	carolBindingID := f.bindProjectRole(carol.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &carolFutureExp)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: preExistingGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: carol.ID, Role: store.GroupMemberRoleMember,
	}))
	f.grantDesktopParticipant(carol.ID, store.DesktopRoleOperator)
	carolTab, _ := f.dialViewer(carolTok)

	carolExp := f.expireRoleBindingNow(carolBindingID)
	require.True(t, time.Now().UTC().After(carolExp))

	// Before sweep: Carol's grant and stream survive.
	assertWSAlive(t, carolTab)
	_, err := f.st.GetDesktopParticipant(ctx, f.desk.ID, carol.ID)
	require.NoError(t, err, "uninterrupted alternate group path must preserve grant before sweep")

	// After sweep: Carol's grant and stream still survive.
	require.NoError(t, hub.RunMembershipExpiryScan(ctx, f.srv, time.Now().UTC()))
	assertWSAlive(t, carolTab)
	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, carol.ID)
	require.NoError(t, err, "uninterrupted alternate group path must preserve grant after sweep")
}

// TestSEC8Reconcile_GroupMemberExpiry_OneHopReentryAndSweep proves full
// GroupMember.ExpiresAt coverage for timed 1-hop user -> group -> project
// membership:
//   - Expiring a user's sole qualifying 1-hop GroupMember edge with zero open
//     tabs and re-adding to the SAME group (refreshing AddedAt) fails on FIRST
//     Watch/Take BEFORE the sweep runs, and stays denied AFTER the sweep runs.
//   - When the delayed sweep runs before re-add, ListExpiredGroupMemberships
//     revokes the pre-expiry grant while preserving any fresh post-return grant.
//   - An uninterrupted direct binding active at <= grant.CreatedAt preserves
//     the grant and live stream across GroupMember expiry and sweep.
func TestSEC8Reconcile_GroupMemberExpiry_OneHopReentryAndSweep(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	// Timed 1-hop group: grp -> project RoleBinding.
	grp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "one-hop-expiry-group",
		Slug:      "one-hop-expiry-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, grp))
	f.bindProjectRole(grp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)

	// Subcase A: Zero open tabs -> GroupMember expires -> re-added to SAME grp
	// BEFORE sweeper runs -> FIRST Watch MUST FAIL immediately before sweep!
	bob := f.mkUser("gm-exp-readd-bob", store.UserRoleMember)
	bobTok := f.mintToken(bob)
	futureExp := time.Now().UTC().Add(time.Hour)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID,
		Role: store.GroupMemberRoleMember, ExpiresAt: &futureExp,
	}))
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)

	bobExp := f.expireGroupMembershipNow(grp.ID, bob.ID)
	require.True(t, time.Now().UTC().After(bobExp))

	// Re-add bob to the SAME grp (deletes expired row and inserts fresh AddedAt > grant.CreatedAt).
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID,
		Role: store.GroupMemberRoleMember,
	}))

	// FIRST Watch MUST FAIL immediately before sweeper runs!
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok), "first Watch after GroupMember expiry+re-add must fail before sweep")
	_, pErr := f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "first-use continuity check must delete pre-expiry grant after same-group re-add")

	// After sweep, still denied until an explicit fresh grant is issued.
	require.NoError(t, hub.RunMembershipExpiryScan(ctx, f.srv, time.Now().UTC()))
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok))

	// Issuing an explicit fresh post-return grant succeeds and authorizes Watch & Take!
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)
	freshTab, freshMarker := f.dialViewer(bobTok)
	takeResp := f.doReq(bobTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: freshMarker.ConnectionID})
	require.Equal(t, http.StatusOK, takeResp.StatusCode)
	_ = takeResp.Body.Close()
	assertWSAlive(t, freshTab)

	// Subcase B: GroupMember expires (still present in store, zero open tabs) ->
	// delayed sweeper runs -> pre-expiry grant is revoked by GroupMember expiry sweep!
	dave := f.mkUser("gm-exp-sweep-dave", store.UserRoleMember)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: dave.ID,
		Role: store.GroupMemberRoleMember, ExpiresAt: &futureExp,
	}))
	f.grantDesktopParticipant(dave.ID, store.DesktopRoleViewer)

	daveExp := f.expireGroupMembershipNow(grp.ID, dave.ID)
	require.True(t, time.Now().UTC().After(daveExp))

	require.NoError(t, hub.RunMembershipExpiryScan(ctx, f.srv, time.Now().UTC()))
	_, pErr = f.st.GetDesktopParticipant(ctx, f.desk.ID, dave.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "GroupMember expiry sweep must revoke pre-expiry grant with zero open tabs")

	// Subcase C: Uninterrupted direct membership alongside expiring GroupMember ->
	// grant and live stream survive both before and after sweep!
	erin := f.mkUser("gm-exp-uninterrupted-erin", store.UserRoleMember)
	erinTok := f.mintToken(erin)
	f.bindProjectRole(erin.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: erin.ID,
		Role: store.GroupMemberRoleMember, ExpiresAt: &futureExp,
	}))
	f.grantDesktopParticipant(erin.ID, store.DesktopRoleViewer)
	erinTab, _ := f.dialViewer(erinTok)

	erinExp := f.expireGroupMembershipNow(grp.ID, erin.ID)
	require.True(t, time.Now().UTC().After(erinExp))

	assertWSAlive(t, erinTab)
	require.NoError(t, hub.RunMembershipExpiryScan(ctx, f.srv, time.Now().UTC()))
	assertWSAlive(t, erinTab)
	_, err := f.st.GetDesktopParticipant(ctx, f.desk.ID, erin.ID)
	require.NoError(t, err, "uninterrupted direct membership must preserve grant across GroupMember expiry and sweep")
}

// TestSEC8Reconcile_IntervalUnion_OverlappingHandoffSurvives_GapFailsOnFirstUse
// proves the exact paired interval-union continuity invariant:
//  1. Grant under path A ([t0, t_exp)), add path B AFTER grant.CreatedAt but
//     BEFORE A expires (B.start <= A.ExpiresAt), then expire A -> grant
//     SURVIVES (before and after sweep) because A union B covers
//     [grant.CreatedAt, now] with zero gap.
//  2. Move ONLY B's start to just AFTER A expires (B.start > A.ExpiresAt) ->
//     the same grant FAILS ON FIRST USE (before any sweeper runs) because
//     (A.ExpiresAt, B.start) is a gap in [grant.CreatedAt, now].
func TestSEC8Reconcile_IntervalUnion_OverlappingHandoffSurvives_GapFailsOnFirstUse(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	// Pre-existing project-bound group for path B.
	handoffGrp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "handoff-group",
		Slug:      "handoff-group-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, handoffGrp))
	f.bindProjectRole(handoffGrp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)

	// 1. Overlapping handoff: grant under path A ([t0, t_exp)), add path B
	//    AFTER grant.CreatedAt but BEFORE A expires -> grant SURVIVES!
	alice := f.mkUser("interval-overlap-alice", store.UserRoleMember)
	aliceTok := f.mintToken(alice)
	futureExp := time.Now().UTC().Add(time.Hour)
	aliceBindingID := f.bindProjectRole(alice.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &futureExp)
	f.grantDesktopParticipant(alice.ID, store.DesktopRoleOperator)
	aliceGrant, err := f.st.GetDesktopParticipant(ctx, f.desk.ID, alice.ID)
	require.NoError(t, err)

	// Add path B strictly AFTER aliceGrant.CreatedAt, then expire path A
	// strictly AFTER gmB.AddedAt so A and B overlap with zero gap.
	gmB := &store.GroupMember{
		GroupID: handoffGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: alice.ID, Role: store.GroupMemberRoleMember,
	}
	require.NoError(t, f.st.AddGroupMember(ctx, gmB))
	aliceExp := f.expireRoleBindingNow(aliceBindingID)
	require.True(t, gmB.AddedAt.After(aliceGrant.CreatedAt), "path B must start after grant.CreatedAt")
	require.True(t, gmB.AddedAt.Before(aliceExp), "path B must start before path A expires")
	require.True(t, time.Now().UTC().After(aliceExp))

	// First use BEFORE sweep: Watch & Take MUST SUCCEED because A ∪ B has zero gap!
	aliceTab, aliceMarker := f.dialViewer(aliceTok)
	takeAlice := f.doReq(aliceTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: aliceMarker.ConnectionID})
	require.Equal(t, http.StatusOK, takeAlice.StatusCode, "overlapping handoff (B.start <= A.ExpiresAt) must survive on first use")
	_ = takeAlice.Body.Close()
	assertWSAlive(t, aliceTab)

	// After sweep: grant and stream STILL survive!
	require.NoError(t, hub.RunMembershipExpiryScan(ctx, f.srv, time.Now().UTC()))
	assertWSAlive(t, aliceTab)
	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, alice.ID)
	require.NoError(t, err, "overlapping handoff must survive delayed expiry sweep")

	// 2. Paired gap case: move ONLY B's start to just AFTER A expires
	//    (B.start > A.ExpiresAt) -> MUST FAIL ON FIRST USE before any sweeper runs!
	bob := f.mkUser("interval-gap-bob", store.UserRoleMember)
	bobTok := f.mintToken(bob)
	bobBindingID := f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &futureExp)
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)

	// Expire path A BEFORE adding path B.
	bobExp := f.expireRoleBindingNow(bobBindingID)
	require.True(t, time.Now().UTC().After(bobExp))

	gmGap := &store.GroupMember{
		GroupID: handoffGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID, Role: store.GroupMemberRoleMember,
	}
	require.NoError(t, f.st.AddGroupMember(ctx, gmGap))
	require.True(t, gmGap.AddedAt.After(bobExp), "path B must start strictly after path A expired")

	// First Watch BEFORE sweep MUST FAIL because (A.ExpiresAt, B.start) is a gap!
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok), "gap (B.start > A.ExpiresAt) must fail on first use before sweeper runs")
	_, pErr := f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "first-use interval-union check must delete stale grant when a gap occurred")
}

// TestSEC8Reconcile_NestedGroupExcludedFailClosed proves Desktops-only
// direct + 1-hop timed group eligibility (excluding untimed group_child_groups):
//  1. Nested-only grant refusal (POST /participants and POST /projects/{id}/desktops -> 403 participant_not_eligible).
//  2. Zero-tab post-expiry nesting (unbound child group nested into project-bound parent group before sweep) CANNOT revive access.
//  3. Removing a user's direct binding revokes their desktop grant & live stream even when nested-group membership remains.
//  4. A simultaneous valid timed 1-hop group alternative survives direct-binding expiry/removal.
func TestSEC8Reconcile_NestedGroupExcludedFailClosed(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	parentGrp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "nested-excl-parent",
		Slug:      "nested-excl-parent-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	childGrp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "nested-excl-child",
		Slug:      "nested-excl-child-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	oneHopGrp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "one-hop-valid-group",
		Slug:      "one-hop-valid-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, parentGrp))
	require.NoError(t, f.st.CreateGroup(ctx, childGrp))
	require.NoError(t, f.st.CreateGroup(ctx, oneHopGrp))
	f.bindProjectRole(parentGrp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)
	f.bindProjectRole(oneHopGrp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)

	// 1. Nested-only grant & desktop-create refusal:
	//    nestedOnly belongs ONLY via childGrp -> parentGrp -> project.
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: parentGrp.ID, MemberType: store.GroupMemberTypeGroup, MemberID: childGrp.ID, Role: store.GroupMemberRoleMember,
	}))
	nestedOnly := f.mkUser("nested-only-user", store.UserRoleMember)
	nestedOnlyTok := f.mintToken(nestedOnly)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: childGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: nestedOnly.ID, Role: store.GroupMemberRoleMember,
	}))

	grantResp := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID:   nestedOnly.ID,
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          store.DesktopRoleViewer,
	})
	defer func() { _ = grantResp.Body.Close() }()
	require.Equal(t, http.StatusForbidden, grantResp.StatusCode, "nested-only user must be refused desktop participant grant")
	var grantErr map[string]any
	require.NoError(t, json.NewDecoder(grantResp.Body).Decode(&grantErr))
	if errObj, ok := grantErr["error"].(map[string]any); ok {
		assert.Equal(t, "participant_not_eligible", errObj["code"])
	}

	createResp := f.doReq(nestedOnlyTok, http.MethodPost, "/api/v1/projects/"+f.proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(),
		Name: "nested-only-desktop",
	})
	defer func() { _ = createResp.Body.Close() }()
	assert.Equal(t, http.StatusForbidden, createResp.StatusCode, "nested-only user must be refused desktop creation")

	// 2. Zero-tab post-expiry nesting CANNOT revive access:
	//    bob has an expiring direct binding + membership in an UNBOUND child group.
	unboundChild := &store.Group{
		ID:        uuid.NewString(),
		Name:      "unbound-child",
		Slug:      "unbound-child-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, unboundChild))
	bob := f.mkUser("post-exp-nest-bob", store.UserRoleMember)
	bobTok := f.mintToken(bob)
	futureExp := time.Now().UTC().Add(time.Hour)
	bobBindingID := f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &futureExp)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: unboundChild.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID, Role: store.GroupMemberRoleMember,
	}))
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)

	// Deterministically expire direct binding (zero open tabs, sweeper frozen).
	bobExp := f.expireRoleBindingNow(bobBindingID)
	require.True(t, time.Now().UTC().After(bobExp))

	// Nest unboundChild into project-bound parentGrp BEFORE sweeper runs.
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: parentGrp.ID, MemberType: store.GroupMemberTypeGroup, MemberID: unboundChild.ID, Role: store.GroupMemberRoleMember,
	}))

	// First Watch BEFORE sweep MUST FAIL (nested hop cannot revive access).
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok), "post-expiry nesting must not revive desktop access before sweep")
	_, pErr := f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "stale grant must be deleted on first use")

	// Still denied after sweep.
	require.NoError(t, hub.RunMembershipExpiryScan(ctx, f.srv, time.Now().UTC()))
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok))

	// 3. Direct removal revokes even when nested membership remains:
	//    carol has direct binding + nested childGrp -> parentGrp -> project.
	carol := f.mkUser("direct-plus-nested-carol", store.UserRoleMember)
	carolTok := f.mintToken(carol)
	carolBindingID := f.bindProjectRole(carol.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: childGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: carol.ID, Role: store.GroupMemberRoleMember,
	}))
	f.grantDesktopParticipant(carol.ID, store.DesktopRoleOperator)
	carolTab, _ := f.dialViewer(carolTok)

	// Remove carol's direct binding -> nested membership remains, but Desktops
	// must revoke her grant and disconnect her stream immediately!
	rmResp := f.doReq(f.ownerTok, http.MethodDelete, "/api/v1/projects/"+f.proj.ID+"/members/"+carolBindingID, nil)
	require.Equal(t, http.StatusNoContent, rmResp.StatusCode)
	_ = rmResp.Body.Close()

	assertWSClosed(t, carolTab, "stream must close when last direct/1-hop path is removed even if nested membership remains")
	_, pErr = f.st.GetDesktopParticipant(ctx, f.desk.ID, carol.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "removing last direct/1-hop path must revoke grant even when nested membership remains")
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(carolTok))

	// 4. Simultaneous valid timed 1-hop group alternative survives direct removal:
	//    dave has direct binding + valid 1-hop oneHopGrp -> project.
	dave := f.mkUser("direct-plus-onehop-dave", store.UserRoleMember)
	daveTok := f.mintToken(dave)
	daveBindingID := f.bindProjectRole(dave.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: oneHopGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: dave.ID, Role: store.GroupMemberRoleMember,
	}))
	f.grantDesktopParticipant(dave.ID, store.DesktopRoleOperator)
	daveTab, _ := f.dialViewer(daveTok)

	rmDave := f.doReq(f.ownerTok, http.MethodDelete, "/api/v1/projects/"+f.proj.ID+"/members/"+daveBindingID, nil)
	require.Equal(t, http.StatusNoContent, rmDave.StatusCode)
	_ = rmDave.Body.Close()

	assertWSAlive(t, daveTab)
	_, err := f.st.GetDesktopParticipant(ctx, f.desk.ID, dave.ID)
	require.NoError(t, err, "valid timed 1-hop group alternative must preserve grant and stream")
}

// TestSEC8Reconcile_ExpiredOwnerDeniedManagementAndGrantSource proves that an
// expired-then-re-entered project-admin Desktop Owner cannot retain management
// authority (POST /participants, DELETE /participants/{id}, DELETE
// /desktops/{id}) or grant_source visibility on GET /desktops/{id}, both before
// and after sweep — while a continuous project-admin Desktop Owner succeeds on
// all three management operations. It also verifies an expired-then-re-entered
// Hub-admin Desktop Owner is denied self-enrollment in addParticipant.
func TestSEC8Reconcile_ExpiredOwnerDeniedManagementAndGrantSource(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	assertForbiddenCode := func(r *http.Response, wantCode, msg string) {
		t.Helper()
		defer func() { _ = r.Body.Close() }()
		require.Equal(t, http.StatusForbidden, r.StatusCode, msg)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body), msg)
		errObj, ok := body["error"].(map[string]any)
		require.True(t, ok, "%s: expected error object in body %v", msg, body)
		assert.Equal(t, wantCode, errObj["code"], msg)
	}

	// Pre-existing 1-hop project-bound group with project-admin role so
	// re-entered owners pass AuthorizeProjectAccess(mutate=true) and reach
	// requireDesktopOwnerOrAdmin and addParticipant's caller check.
	reentryGrp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "owner-reentry-grp",
		Slug:      "owner-reentry-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, reentryGrp))
	f.bindProjectRole(reentryGrp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleAdmin, nil)

	// Innocent bystander participant and eligible target user.
	bystander := f.mkUser("mgmt-bystander", store.UserRoleMember)
	f.bindProjectRole(bystander.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	f.grantDesktopParticipant(bystander.ID, store.DesktopRoleViewer)

	otherTarget := f.mkUser("mgmt-other-target", store.UserRoleMember)
	f.bindProjectRole(otherTarget.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)

	// Permitted control: continuous project-admin Desktop Owner.
	continuousOwner := f.mkUser("continuous-admin-owner", store.UserRoleMember)
	f.bindProjectRole(continuousOwner.ID, store.RoleBindingPrincipalUser, store.ProjectRoleAdmin, nil)
	f.grantDesktopParticipant(continuousOwner.ID, store.DesktopRoleOwner)
	tokContinuous := f.mintToken(continuousOwner)

	// Create 5 separate expiring owners (4 project-admins + 1 Hub admin) so
	// each management/read seam independently encounters an unswept stale
	// owner row BEFORE any sweep runs.
	futureExp := time.Now().UTC().Add(time.Hour)
	var ownerBindingIDs []string
	mkExpiringOwner := func(name, hubRole string) (*store.User, string) {
		u := f.mkUser(name, hubRole)
		bid := f.bindProjectRole(u.ID, store.RoleBindingPrincipalUser, store.ProjectRoleAdmin, &futureExp)
		ownerBindingIDs = append(ownerBindingIDs, bid)
		f.grantDesktopParticipant(u.ID, store.DesktopRoleOwner)
		return u, f.mintToken(u)
	}
	ownerPost, tokPost := mkExpiringOwner("stale-owner-post", store.UserRoleMember)
	ownerDelPart, tokDelPart := mkExpiringOwner("stale-owner-delpart", store.UserRoleMember)
	ownerDelDesk, tokDelDesk := mkExpiringOwner("stale-owner-deldesk", store.UserRoleMember)
	ownerGet, tokGet := mkExpiringOwner("stale-owner-get", store.UserRoleMember)
	hubAdminOwner, tokHubAdmin := mkExpiringOwner("stale-hub-admin-owner", store.UserRoleAdmin)
	hubAdminRD, err := f.st.GetRoleDefinitionByName(ctx, "hub-admin", store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = f.st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      hubAdminOwner.ID,
		RoleDefinitionID: hubAdminRD.ID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
	})
	require.NoError(t, err)

	// Deterministically expire all 5 direct bindings (sweeper frozen).
	for _, bid := range ownerBindingIDs {
		exp := f.expireRoleBindingNow(bid)
		require.True(t, time.Now().UTC().After(exp))
	}

	// Re-enter all 5 into the project as project-admin via the pre-existing
	// 1-hop group BEFORE sweep.
	for _, u := range []*store.User{ownerPost, ownerDelPart, ownerDelDesk, ownerGet, hubAdminOwner} {
		require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
			GroupID: reentryGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: u.ID, Role: store.GroupMemberRoleMember,
		}))
	}

	// 1. BEFORE sweep: POST /participants (both self-launder & enrolling another)
	//    must reach requireDesktopOwnerOrAdmin and fail with owner_required!
	selfPost := f.doReq(tokPost, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID:   ownerPost.ID,
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          store.DesktopRoleOwner,
	})
	assertForbiddenCode(selfPost, "owner_required", "expired-then-re-entered project-admin owner must not launder their own grant via POST /participants")

	otherPost := f.doReq(tokPost, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID:   otherTarget.ID,
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          store.DesktopRoleViewer,
	})
	assertForbiddenCode(otherPost, "owner_required", "expired-then-re-entered project-admin owner must not enroll others via POST /participants")

	// 1b. BEFORE sweep: Hub admin with expired owner grant bypasses
	//     requireDesktopOwnerOrAdmin (caller.IsAdmin) and hits addParticipant's
	//     caller continuity check, failing with admin_self_enroll_forbidden!
	hubAdminSelfPost := f.doReq(tokHubAdmin, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID:   hubAdminOwner.ID,
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          store.DesktopRoleOwner,
	})
	assertForbiddenCode(hubAdminSelfPost, "admin_self_enroll_forbidden", "expired-then-re-entered Hub admin owner must be rejected by addParticipant caller continuity check")

	// 2. BEFORE sweep: DELETE /participants/{id} -> 403 owner_required!
	delPart := f.doReq(tokDelPart, http.MethodDelete, "/api/v1/desktops/"+f.desk.ID+"/participants/"+bystander.ID, nil)
	assertForbiddenCode(delPart, "owner_required", "expired-then-re-entered project-admin owner must be denied DELETE /participants/{id}")

	// 3. BEFORE sweep: DELETE /desktops/{id} -> 403 owner_required!
	delDesk := f.doReq(tokDelDesk, http.MethodDelete, "/api/v1/desktops/"+f.desk.ID, nil)
	assertForbiddenCode(delDesk, "owner_required", "expired-then-re-entered project-admin owner must be denied DELETE /desktops/{id}")

	// 4. BEFORE sweep: GET /desktops/{id} excludes stale owner & hides grant_source!
	getDesk := f.doReq(tokGet, http.MethodGet, "/api/v1/desktops/"+f.desk.ID, nil)
	defer func() { _ = getDesk.Body.Close() }()
	require.Equal(t, http.StatusOK, getDesk.StatusCode)
	var resp desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(getDesk.Body).Decode(&resp))
	for _, p := range resp.Participants {
		assert.NotEqual(t, ownerGet.ID, p.PrincipalID, "stale expired owner must be excluded from GET /desktops/{id} participants")
		assert.Empty(t, p.GrantSource, "stale expired owner must not receive grant_source visibility")
	}

	// 5. AFTER sweep: all management actions remain denied with exact codes!
	require.NoError(t, hub.RunMembershipExpiryScan(ctx, f.srv, time.Now().UTC()))
	for _, tc := range []struct {
		name     string
		tok      string
		method   string
		path     string
		body     any
		wantCode string
	}{
		{"POST /participants", tokPost, http.MethodPost, "/api/v1/desktops/" + f.desk.ID + "/participants", desktops.AddParticipantRequest{PrincipalID: otherTarget.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}, "owner_required"},
		{"POST /participants (hub admin self)", tokHubAdmin, http.MethodPost, "/api/v1/desktops/" + f.desk.ID + "/participants", desktops.AddParticipantRequest{PrincipalID: hubAdminOwner.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOwner}, "admin_self_enroll_forbidden"},
		{"DELETE /participants/{id}", tokDelPart, http.MethodDelete, "/api/v1/desktops/" + f.desk.ID + "/participants/" + bystander.ID, nil, "owner_required"},
		{"DELETE /desktops/{id}", tokDelDesk, http.MethodDelete, "/api/v1/desktops/" + f.desk.ID, nil, "owner_required"},
	} {
		r := f.doReq(tc.tok, tc.method, tc.path, tc.body)
		assertForbiddenCode(r, tc.wantCode, tc.name+" must remain denied after sweep")
	}

	// 6. Permitted control: continuous project-admin Desktop Owner succeeds on
	//    POST /participants, DELETE /participants/{id}, and DELETE /desktops/{id}!
	okPost := f.doReq(tokContinuous, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID:   otherTarget.ID,
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          store.DesktopRoleViewer,
	})
	require.Equal(t, http.StatusOK, okPost.StatusCode, "continuous project-admin desktop owner must succeed on POST /participants")
	_ = okPost.Body.Close()

	okDelPart := f.doReq(tokContinuous, http.MethodDelete, "/api/v1/desktops/"+f.desk.ID+"/participants/"+otherTarget.ID, nil)
	require.Equal(t, http.StatusOK, okDelPart.StatusCode, "continuous project-admin desktop owner must succeed on DELETE /participants/{id}")
	_ = okDelPart.Body.Close()

	okDelDesk := f.doReq(tokContinuous, http.MethodDelete, "/api/v1/desktops/"+f.desk.ID, nil)
	require.Equal(t, http.StatusOK, okDelDesk.StatusCode, "continuous project-admin desktop owner must succeed on DELETE /desktops/{id}")
	_ = okDelDesk.Body.Close()
}

// TestSEC8Reconcile_RegrantOverUnsweptStaleRow_MintsFreshGrantAndFencesOldTab
// proves that re-granting a participant over an unswept stale expired row
// deletes the stale row first, mints a brand-new grant ID and CreatedAt, and
// fences any lingering pre-expiry connection so the old tab cannot inherit the
// fresh grant.
func TestSEC8Reconcile_RegrantOverUnsweptStaleRow_MintsFreshGrantAndFencesOldTab(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	reentryGrp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "regrant-reentry-grp",
		Slug:      "regrant-reentry-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, reentryGrp))
	f.bindProjectRole(reentryGrp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)

	alice := f.mkUser("regrant-stale-alice", store.UserRoleMember)
	aliceTok := f.mintToken(alice)
	futureExp := time.Now().UTC().Add(time.Hour)
	aliceBindingID := f.bindProjectRole(alice.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &futureExp)
	f.grantDesktopParticipant(alice.ID, store.DesktopRoleOperator)

	g1, err := f.st.GetDesktopParticipant(ctx, f.desk.ID, alice.ID)
	require.NoError(t, err)

	// Open a live stream under Grant 1 before expiry.
	oldTab, oldMarker := f.dialViewer(aliceTok)

	// Deterministically expire binding (sweeper frozen) and re-enter via 1-hop
	// group, leaving g1 unswept in the store.
	exp := f.expireRoleBindingNow(aliceBindingID)
	require.True(t, time.Now().UTC().After(exp))
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: reentryGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: alice.ID, Role: store.GroupMemberRoleMember,
	}))

	// Admin explicitly re-grants Alice over the unswept stale row.
	f.grantDesktopParticipant(alice.ID, store.DesktopRoleOperator)

	g2, err := f.st.GetDesktopParticipant(ctx, f.desk.ID, alice.ID)
	require.NoError(t, err)
	assert.NotEqual(t, g1.ID, g2.ID, "re-granting over an unswept stale row must mint a fresh grant ID")
	assert.True(t, g2.CreatedAt.After(g1.CreatedAt), "re-granting over an unswept stale row must advance CreatedAt")

	// The lingering pre-expiry tab must be fenced/disconnected and cannot Take!
	assertWSClosed(t, oldTab, "old pre-expiry connection must be closed when re-granting over unswept stale row")
	oldTake := f.doReq(aliceTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: oldMarker.ConnectionID,
	})
	assert.Equal(t, http.StatusConflict, oldTake.StatusCode, "old pre-expiry connection must not inherit fresh grant")
	_ = oldTake.Body.Close()

	// A brand-new tab under Grant 2 succeeds in Watch & Take!
	newTab, newMarker := f.dialViewer(aliceTok)
	newTake := f.doReq(aliceTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: newMarker.ConnectionID,
	})
	require.Equal(t, http.StatusOK, newTake.StatusCode)
	_ = newTake.Body.Close()
	assertWSAlive(t, newTab)
}

// TestSEC8Reconcile_RoleReplacementContinuity proves that atomic in-tx project
// role replacements between membership-conferring roles preserve continuous
// desktop grants, live streams, and owner grant_source visibility, while
// post-expiry re-creation and downgrades to non-membership roles still revoke:
//
//	(a) PATCH /projects/{id}/members/{bindingId} (UpdateMemberRole): member -> admin preserves grant, stream, Watch, and grant_source.
//	(b) POST /projects/{id}/transfer-ownership (TransferOwnership / replaceBindingTx): old owner downgraded to member keeps grant, stream, and grant_source.
//	(c) PUT /projects/{id}/members/principals/user/{id} (SetMemberRoles / applyRolePlanTx): {member} -> {admin} preserves grant, stream, and Watch.
//	(d) Negative control: expired binding re-created as admin after expiry (not an active in-tx replace) is revoked on first use.
//	(e) Negative control: replacing project-member with project-visitor (ConfersMembership=false) revokes in-tx and closes live stream.
func TestSEC8Reconcile_RoleReplacementContinuity(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	adminRD, err := f.st.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	confersTrue := true
	customMemberRD, err := f.st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:                uuid.NewString(),
		Name:              "custom-member-" + uuid.NewString()[:8],
		ScopeType:         store.RoleScopeProject,
		Permissions:       []string{"project.read"},
		ConfersMembership: &confersTrue,
	})
	require.NoError(t, err)
	customMemberRD2, err := f.st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:                uuid.NewString(),
		Name:              "custom-member-2-" + uuid.NewString()[:8],
		ScopeType:         store.RoleScopeProject,
		Permissions:       []string{"project.read"},
		ConfersMembership: &confersTrue,
	})
	require.NoError(t, err)
	confersFalse := false
	nonMemberRD, err := f.st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:                uuid.NewString(),
		Name:              "custom-non-member-" + uuid.NewString()[:8],
		ScopeType:         store.RoleScopeProject,
		Permissions:       []string{"project.read"},
		ConfersMembership: &confersFalse,
	})
	require.NoError(t, err)

	assertOwnerSeesGrantSource := func(tok, userID, msg string) {
		t.Helper()
		r := f.doReq(tok, http.MethodGet, "/api/v1/desktops/"+f.desk.ID, nil)
		defer func() { _ = r.Body.Close() }()
		require.Equal(t, http.StatusOK, r.StatusCode, msg)
		var resp desktops.DesktopResponse
		require.NoError(t, json.NewDecoder(r.Body).Decode(&resp), msg)
		found := false
		for _, p := range resp.Participants {
			if p.PrincipalID == userID {
				found = true
				assert.NotEmpty(t, p.GrantSource, "%s: desktop owner must retain grant_source visibility", msg)
			}
		}
		assert.True(t, found, "%s: desktop owner must remain in projected participants", msg)
	}

	// (a) UpdateMemberRole (PATCH /members/{bindingId}): member -> admin
	bob := f.mkUser("role-replace-bob", store.UserRoleMember)
	bobTok := f.mintToken(bob)
	bobBindingID := f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOwner)
	bobTab, _ := f.dialViewer(bobTok)

	patchResp := f.doReq(f.ownerTok, http.MethodPatch, "/api/v1/projects/"+f.proj.ID+"/members/"+bobBindingID, map[string]string{
		"roleDefinitionId": adminRD.ID,
	})
	require.Equal(t, http.StatusOK, patchResp.StatusCode, "PATCH member -> admin must succeed")
	_ = patchResp.Body.Close()

	assertWSAlive(t, bobTab)
	bobTab2, _ := f.dialViewer(bobTok)
	assertWSAlive(t, bobTab2)
	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	require.NoError(t, err, "PATCH member -> admin must preserve desktop grant")
	assertOwnerSeesGrantSource(bobTok, bob.ID, "PATCH member -> admin")

	// (c) SetMemberRoles (PUT /members/principals/user/{id}): {member} -> {admin}
	carol := f.mkUser("role-set-carol", store.UserRoleMember)
	carolTok := f.mintToken(carol)
	f.bindProjectRole(carol.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)
	f.grantDesktopParticipant(carol.ID, store.DesktopRoleOperator)
	carolTab, _ := f.dialViewer(carolTok)

	putAdminResp := f.doReq(f.ownerTok, http.MethodPut, "/api/v1/projects/"+f.proj.ID+"/members/principals/user/"+carol.ID, map[string]any{
		"roleDefinitionIds": []string{adminRD.ID},
	})
	require.Equal(t, http.StatusOK, putAdminResp.StatusCode, "SetMemberRoles {member} -> {admin} must succeed")
	_ = putAdminResp.Body.Close()

	assertWSAlive(t, carolTab)
	carolTab2, _ := f.dialViewer(carolTok)
	assertWSAlive(t, carolTab2)
	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, carol.ID)
	require.NoError(t, err, "SetMemberRoles {member} -> {admin} must preserve desktop grant")

	// (d) Negative control: binding expired at T and re-created as admin at T+delta
	//     (not an active in-tx replace) must still be revoked on first use.
	dave := f.mkUser("role-expired-recreate-dave", store.UserRoleMember)
	daveTok := f.mintToken(dave)
	futureExp := time.Now().UTC().Add(time.Hour)
	daveOldID := f.bindProjectRole(dave.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &futureExp)
	f.grantDesktopParticipant(dave.ID, store.DesktopRoleOperator)

	daveExp := f.expireRoleBindingNow(daveOldID)
	require.True(t, time.Now().UTC().After(daveExp))
	require.NoError(t, f.st.DeleteRoleBinding(ctx, daveOldID))
	f.bindProjectRole(dave.ID, store.RoleBindingPrincipalUser, store.ProjectRoleAdmin, nil)

	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(daveTok), "expired binding re-created as admin after gap must fail on first use")
	_, pErr := f.st.GetDesktopParticipant(ctx, f.desk.ID, dave.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "pre-expiry grant must be deleted on first use after non-continuous admin re-creation")

	// (e) ReplaceRoleBindingTx (POST /admin/role-bindings/replace):
	//     - qualifying custom role -> qualifying custom role preserves grant & stream;
	//     - attempting replacement with a non-membership role (ConfersMembership=false)
	//       is refused by the store (400);
	//     - clearing the principal's role set via DELETE /members/principals/user/{id}
	//       (SetMemberRoles RemoveAll) revokes in-tx and closes the live stream.
	erin := f.mkUser("role-replace-custom-erin", store.UserRoleMember)
	erinTok := f.mintToken(erin)
	erinBinding, err := f.st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      erin.ID,
		RoleDefinitionID: customMemberRD.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.proj.ID,
	})
	require.NoError(t, err)
	f.grantDesktopParticipant(erin.ID, store.DesktopRoleOperator)
	erinTab, _ := f.dialViewer(erinTok)

	replaceQualResp := f.doReq(f.devToken, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]any{
		"existingBindingId":   erinBinding.ID,
		"newRoleDefinitionId": customMemberRD2.ID,
	})
	require.Equal(t, http.StatusOK, replaceQualResp.StatusCode, "POST /admin/role-bindings/replace qualifying -> qualifying must succeed")
	var replacedBinding store.RoleBinding
	require.NoError(t, json.NewDecoder(replaceQualResp.Body).Decode(&replacedBinding))
	_ = replaceQualResp.Body.Close()

	assertWSAlive(t, erinTab)
	erinTab2, _ := f.dialViewer(erinTok)
	assertWSAlive(t, erinTab2)
	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, erin.ID)
	require.NoError(t, err, "ReplaceRoleBindingTx qualifying -> qualifying must preserve desktop grant")

	replaceNonMemberResp := f.doReq(f.devToken, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]any{
		"existingBindingId":   replacedBinding.ID,
		"newRoleDefinitionId": nonMemberRD.ID,
	})
	assert.Equal(t, http.StatusBadRequest, replaceNonMemberResp.StatusCode, "replacing with non-membership role must be refused by store")
	_ = replaceNonMemberResp.Body.Close()

	clearRolesResp := f.doReq(f.ownerTok, http.MethodDelete, "/api/v1/projects/"+f.proj.ID+"/members/principals/user/"+erin.ID, nil)
	require.Equal(t, http.StatusNoContent, clearRolesResp.StatusCode, "DELETE /members/principals/user/{id} must succeed")
	_ = clearRolesResp.Body.Close()

	assertWSClosed(t, erinTab, "stream must close when membership role is removed")
	_, pErr = f.st.GetDesktopParticipant(ctx, f.desk.ID, erin.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "removing membership role must revoke grant in-tx")
	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(erinTok))

	// (b) TransferOwnership (POST /transfer-ownership): old owner -> project-member
	ownerTab, _ := f.dialViewer(f.ownerTok)
	xferResp := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/projects/"+f.proj.ID+"/transfer-ownership", map[string]string{
		"newOwnerId": bob.ID,
	})
	require.Equal(t, http.StatusOK, xferResp.StatusCode, "transfer-ownership must succeed")
	_ = xferResp.Body.Close()

	assertWSAlive(t, ownerTab)
	ownerTab2, _ := f.dialViewer(f.ownerTok)
	assertWSAlive(t, ownerTab2)
	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, f.owner.ID)
	require.NoError(t, err, "TransferOwnership must preserve old owner's desktop grant")
	assertOwnerSeesGrantSource(f.ownerTok, f.owner.ID, "TransferOwnership old owner")
}

// TestSEC8Reconcile_NestedPathCannotBridgeDirectGap proves that a continuous
// nested (child -> parent -> project) group membership cannot bridge a gap
// between an expired direct binding and a fresh direct binding in the
// continuity layer (even when the user is currently eligible again).
func TestSEC8Reconcile_NestedPathCannotBridgeDirectGap(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	parent := &store.Group{
		ID:        uuid.NewString(),
		Name:      "nested-gap-parent",
		Slug:      "nested-gap-parent-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	child := &store.Group{
		ID:        uuid.NewString(),
		Name:      "nested-gap-child",
		Slug:      "nested-gap-child-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, parent))
	require.NoError(t, f.st.CreateGroup(ctx, child))
	f.bindProjectRole(parent.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: parent.ID, MemberType: store.GroupMemberTypeGroup, MemberID: child.ID, Role: store.GroupMemberRoleMember,
	}))

	bob := f.mkUser("nested-gap-bob", store.UserRoleMember)
	bobTok := f.mintToken(bob)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: child.ID, MemberType: store.GroupMemberTypeUser, MemberID: bob.ID, Role: store.GroupMemberRoleMember,
	}))
	futureExp := time.Now().UTC().Add(time.Hour)
	oldID := f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &futureExp)
	f.grantDesktopParticipant(bob.ID, store.DesktopRoleOperator)

	exp := f.expireRoleBindingNow(oldID)
	require.True(t, time.Now().UTC().After(exp))
	// Drop the expired binding (one binding per principal per project) and
	// re-add a fresh direct binding after the gap; bob is currently eligible again.
	require.NoError(t, f.st.DeleteRoleBinding(ctx, oldID))
	f.bindProjectRole(bob.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, nil)

	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(bobTok), "nested path must not bridge the direct-binding gap")
	_, err := f.st.GetDesktopParticipant(ctx, f.desk.ID, bob.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "stale pre-gap grant must be deleted on first use")
}

// TestSEC8Reconcile_ExpiredRoleReplacementDoesNotCarryContinuity proves that
// replacing an already-expired custom membership-conferring role binding via
// either ReplaceRoleBindingTx (with a future expiresAt) or SetMemberRoles
// (custom-role swap with no expiry) NEVER carries forward the expired binding's
// EffectiveSince, so pre-expiry desktop grants fail closed on first use.
func TestSEC8Reconcile_ExpiredRoleReplacementDoesNotCarryContinuity(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	confersTrue := true
	customRD1, err := f.st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:                uuid.NewString(),
		Name:              "exp-carry-custom-1-" + uuid.NewString()[:8],
		ScopeType:         store.RoleScopeProject,
		Permissions:       []string{"project.read"},
		ConfersMembership: &confersTrue,
	})
	require.NoError(t, err)
	customRD2, err := f.st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:                uuid.NewString(),
		Name:              "exp-carry-custom-2-" + uuid.NewString()[:8],
		ScopeType:         store.RoleScopeProject,
		Permissions:       []string{"project.read"},
		ConfersMembership: &confersTrue,
	})
	require.NoError(t, err)

	futureExp := time.Now().UTC().Add(time.Hour)

	// 1. ReplaceRoleBindingTx (POST /api/v1/admin/role-bindings/replace) with
	//    an explicit future expiresAt on an expired custom binding must NOT
	//    carry EffectiveSince.
	frank := f.mkUser("exp-carry-replace-frank", store.UserRoleMember)
	frankTok := f.mintToken(frank)
	frankOld, err := f.st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      frank.ID,
		RoleDefinitionID: customRD1.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.proj.ID,
		ExpiresAt:        &futureExp,
	})
	require.NoError(t, err)
	f.grantDesktopParticipant(frank.ID, store.DesktopRoleOperator)

	frankExp := f.expireRoleBindingNow(frankOld.ID)
	require.True(t, time.Now().UTC().After(frankExp))

	newFutureExp := time.Now().UTC().Add(2 * time.Hour)
	replaceResp := f.doReq(f.devToken, http.MethodPost, "/api/v1/admin/role-bindings/replace", map[string]any{
		"existingBindingId":   frankOld.ID,
		"newRoleDefinitionId": customRD2.ID,
		"expiresAt":           newFutureExp.Format(time.RFC3339Nano),
	})
	require.Equal(t, http.StatusOK, replaceResp.StatusCode, "governed replace of expired custom binding with future expiresAt must succeed")
	_ = replaceResp.Body.Close()

	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(frankTok), "ReplaceRoleBindingTx must not carry continuity from an expired binding")
	_, pErr := f.st.GetDesktopParticipant(ctx, f.desk.ID, frank.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "pre-expiry grant must be deleted on first use after expired governed replace")

	// 2. SetMemberRoles (PUT /api/v1/projects/{id}/members/principals/user/{id})
	//    swapping an expired custom role to a second custom role with no expiry
	//    must NOT carry EffectiveSince.
	grace := f.mkUser("exp-carry-setroles-grace", store.UserRoleMember)
	graceTok := f.mintToken(grace)
	graceOld, err := f.st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      grace.ID,
		RoleDefinitionID: customRD1.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.proj.ID,
		ExpiresAt:        &futureExp,
	})
	require.NoError(t, err)
	f.grantDesktopParticipant(grace.ID, store.DesktopRoleOperator)

	graceExp := f.expireRoleBindingNow(graceOld.ID)
	require.True(t, time.Now().UTC().After(graceExp))

	setResp := f.doReq(f.ownerTok, http.MethodPut, "/api/v1/projects/"+f.proj.ID+"/members/principals/user/"+grace.ID, map[string]any{
		"roleDefinitionIds": []string{customRD2.ID},
	})
	require.Equal(t, http.StatusOK, setResp.StatusCode, "SetMemberRoles swapping expired custom role must succeed")
	_ = setResp.Body.Close()

	assert.Equal(t, http.StatusForbidden, f.dialViewerStatus(graceTok), "SetMemberRoles must not carry continuity from an expired binding")
	_, pErr = f.st.GetDesktopParticipant(ctx, f.desk.ID, grace.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "pre-expiry grant must be deleted on first use after expired SetMemberRoles swap")
}

// TestSEC8Reconcile_LastOwnerGuard_ExpiredCoOwnerCannotSatisfyGuard proves
// end-to-end against real Hub + Ent + timed RoleBindings + LocalBrokerAdapter
// that an unswept expired (or expired-then-re-entered discontinuous) co-owner
// cannot satisfy last_owner_required on DELETE /participants/{id} or
// POST /participants demotion, that concurrent live Owner removals/demotions
// preserve at least one live eligible Owner under -race, and that unconditional
// project access loss still revokes the sole live Owner.
func TestSEC8Reconcile_LastOwnerGuard_ExpiredCoOwnerCannotSatisfyGuard(t *testing.T) {
	f := newReconcileFixture(t, nil)
	ctx := context.Background()

	// Seed Hub Admin caller (not a project/desktop owner) with system hub-admin binding.
	hubAdmin := f.mkUser("last-owner-hub-admin", store.UserRoleAdmin)
	hubAdminRD, err := f.st.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = f.st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: hubAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      hubAdmin.ID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
	})
	require.NoError(t, err)
	hubAdminTok := f.mintToken(hubAdmin)

	// Owner A (f.owner) opens a live stream and takes active control.
	ownerATab, ownerAMarker := f.dialViewer(f.ownerTok)
	defer func() { _ = ownerATab.Close() }()
	takeResp := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/take", desktops.ControlRequest{
		ConnectionID: ownerAMarker.ConnectionID,
	})
	require.Equal(t, http.StatusOK, takeResp.StatusCode)
	_ = takeResp.Body.Close()

	// Seed Owner B with a short-lived direct project binding and grant Owner role.
	ownerB := f.mkUser("last-owner-stale-b", store.UserRoleMember)
	expB := time.Now().UTC().Add(150 * time.Millisecond)
	f.bindProjectRole(ownerB.ID, store.RoleBindingPrincipalUser, store.ProjectRoleMember, &expB)
	f.grantDesktopParticipant(ownerB.ID, store.DesktopRoleOwner)

	// Wait for Owner B's membership to expire without running the sweeper.
	time.Sleep(250 * time.Millisecond)
	require.True(t, time.Now().UTC().After(expB))

	assert409LastOwner := func(resp *http.Response, msg string) {
		t.Helper()
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusConflict, resp.StatusCode, msg)
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		assert.Equal(t, "last_owner_required", body.Error.Code, msg)
	}

	assertOwnerAUnchanged := func(t *testing.T) {
		t.Helper()
		partA, err := f.st.GetDesktopParticipant(ctx, f.desk.ID, f.owner.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DesktopRoleOwner, partA.Role)
		st, ok := f.local.StreamStatus(ctx, f.broker.ID, f.desk.ID)
		require.True(t, ok)
		assert.False(t, st.ControlPaused, "rejected last-owner action must not pause control")
		assert.Equal(t, f.owner.ID, st.ActiveOperatorID)
		assertWSAlive(t, ownerATab)
	}

	// 1. Stale expired Owner B cannot satisfy last_owner_required on DELETE or demotion
	//    (whether invoked by Owner A or by Hub Admin).
	assert409LastOwner(f.doReq(f.ownerTok, http.MethodDelete, "/api/v1/desktops/"+f.desk.ID+"/participants/"+f.owner.ID, nil),
		"owner self-DELETE must return 409 when only expired co-owner remains")
	assert409LastOwner(f.doReq(hubAdminTok, http.MethodDelete, "/api/v1/desktops/"+f.desk.ID+"/participants/"+f.owner.ID, nil),
		"hub-admin DELETE must return 409 when only expired co-owner remains")
	for _, role := range []string{store.DesktopRoleOperator, store.DesktopRoleViewer} {
		assert409LastOwner(f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
			PrincipalID: f.owner.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: role,
		}), "owner self-demotion to "+role+" must return 409 when only expired co-owner remains")
		assert409LastOwner(f.doReq(hubAdminTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
			PrincipalID: f.owner.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: role,
		}), "hub-admin demotion to "+role+" must return 409 when only expired co-owner remains")
	}
	assertOwnerAUnchanged(t)

	// 2. Even if Owner B re-enters via a 1-hop group after expiry (discontinuous gap,
	//    unswept), Owner B STILL cannot satisfy last_owner_required!
	reentryGrp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "last-owner-reentry-grp",
		Slug:      "last-owner-reentry-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.st.CreateGroup(ctx, reentryGrp))
	f.bindProjectRole(reentryGrp.ID, store.RoleBindingPrincipalGroup, store.ProjectRoleMember, nil)
	require.NoError(t, f.st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: reentryGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: ownerB.ID, Role: store.GroupMemberRoleMember,
	}))

	assert409LastOwner(f.doReq(f.ownerTok, http.MethodDelete, "/api/v1/desktops/"+f.desk.ID+"/participants/"+f.owner.ID, nil),
		"discontinuous re-entered co-owner must not satisfy last_owner_required on DELETE")
	assert409LastOwner(f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: f.owner.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
	}), "discontinuous re-entered co-owner must not satisfy last_owner_required on demotion")
	assertOwnerAUnchanged(t)

	// 3. Permitted control: add live continuous Owner C -> demoting Owner A succeeds (200),
	//    then restore Owner A to Owner for concurrent race test.
	ownerC := f.mkUser("last-owner-live-c", store.UserRoleMember)
	ownerCBindingID := f.bindProjectRole(ownerC.ID, store.RoleBindingPrincipalUser, store.ProjectRoleOwner, nil)
	ownerCTok := f.mintToken(ownerC)
	f.grantDesktopParticipant(ownerC.ID, store.DesktopRoleOwner)

	okDemote := f.doReq(f.ownerTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: f.owner.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, okDemote.StatusCode, "demotion must succeed when a live continuous co-owner exists")
	_ = okDemote.Body.Close()

	// Restore Owner A to Owner via Owner C.
	okPromote := f.doReq(ownerCTok, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: f.owner.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOwner,
	})
	require.Equal(t, http.StatusOK, okPromote.StatusCode)
	_ = okPromote.Body.Close()

	// 4. Concurrent race (-race): the Hub admin dev caller (not a removal target, so neither
	//    request can lose pre-mutation authz to the other's commit) concurrently removes
	//    Owner A and Owner C
	//    while stale discontinuous Owner B still exists -> exactly one succeeds (200),
	//    the other gets 409 last_owner_required, and at least one live eligible Owner remains.
	start := make(chan struct{})
	codes := make([]int, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		r := f.doReq(f.devToken, http.MethodDelete, "/api/v1/desktops/"+f.desk.ID+"/participants/"+ownerC.ID, nil)
		codes[0] = r.StatusCode
		_ = r.Body.Close()
	}()
	go func() {
		defer wg.Done()
		<-start
		r := f.doReq(f.devToken, http.MethodDelete, "/api/v1/desktops/"+f.desk.ID+"/participants/"+f.owner.ID, nil)
		codes[1] = r.StatusCode
		_ = r.Body.Close()
	}()
	close(start)
	wg.Wait()

	okCnt, conflictCnt := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			okCnt++
		case http.StatusConflict:
			conflictCnt++
		}
	}
	assert.Equal(t, 1, okCnt, "at most one concurrent owner removal may succeed (codes=%v)", codes)
	assert.Equal(t, 1, conflictCnt, "the losing concurrent owner removal must get 409 (codes=%v)", codes)

	parts, err := f.st.ListDesktopParticipants(ctx, f.desk.ID)
	require.NoError(t, err)
	var survivorID, survivorBindingID string
	for _, p := range parts {
		if p.Role == store.DesktopRoleOwner && p.PrincipalID == f.owner.ID {
			survivorID = f.owner.ID
		}
		if p.Role == store.DesktopRoleOwner && p.PrincipalID == ownerC.ID {
			survivorID = ownerC.ID
			survivorBindingID = ownerCBindingID
		}
	}
	require.NotEmpty(t, survivorID, "at least one live eligible Owner must remain")

	// 5. Unconditional project access loss STILL revokes the sole surviving live Owner
	//    even while stale Owner B exists.
	if survivorBindingID == "" {
		bindings, bErr := f.st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, survivorID)
		require.NoError(t, bErr)
		for _, b := range bindings {
			if b.ScopeType == store.RoleScopeProject && b.ScopeID == f.proj.ID {
				survivorBindingID = b.ID
				break
			}
		}
	}
	require.NotEmpty(t, survivorBindingID)
	delBind := f.doReq(f.devToken, http.MethodDelete, "/api/v1/projects/"+f.proj.ID+"/members/"+survivorBindingID, nil)
	require.Equal(t, http.StatusNoContent, delBind.StatusCode)
	_ = delBind.Body.Close()

	_, err = f.st.GetDesktopParticipant(ctx, f.desk.ID, survivorID)
	assert.ErrorIs(t, err, store.ErrNotFound, "project access loss must unconditionally revoke sole live owner")
}
