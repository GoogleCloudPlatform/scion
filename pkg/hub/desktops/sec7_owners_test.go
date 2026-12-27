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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestSEC7_GrantEligibility_UniformDenialNoOracleNoAdminBypass(t *testing.T) {
	env := newComponentEnv(t, true)
	projA := env.seedProject(t, "sec7-proj-a", map[string]string{ProjectExperimentOptInLabel: "true"})
	projB := env.seedProject(t, "sec7-proj-b", map[string]string{ProjectExperimentOptInLabel: "true"})
	env.seedBroker(t, projA.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	// Seed real SQLite users and agents with valid UUIDs across both projects.
	memberA := env.seedUser(t, uuid.NewString())
	nonMember := env.seedUser(t, uuid.NewString())
	hubAdminNonMember := env.seedUser(t, uuid.NewString())
	suspendedMember := &store.User{
		ID:          uuid.NewString(),
		Email:       "suspended-" + uuid.NewString()[:8] + "@example.com",
		DisplayName: "Suspended",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusSuspended,
	}
	require.NoError(t, env.st.CreateUser(context.Background(), suspendedMember))

	agentA := env.seedAgent(t, projA.ID, uuid.NewString())
	agentB := env.seedAgent(t, projB.ID, uuid.NewString())
	deletedAgentA := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "deleted-agent-a-" + uuid.NewString()[:8],
		Name:      "deleted-agent-a",
		ProjectID: projA.ID,
		Phase:     "stopped",
		DeletedAt: time.Now().UTC(),
	}
	require.NoError(t, env.st.CreateAgent(context.Background(), deletedAgentA))

	// Only owner-1, memberA, and suspendedMember are effective members of projA.
	// hubAdminNonMember and nonMember are NOT members of projA.
	env.deps.isEffectiveMember = func(_ context.Context, userID, projectID string) (bool, error) {
		if projectID != projA.ID {
			return false, nil
		}
		return userID == "owner-1" || userID == memberA.ID || userID == suspendedMember.ID, nil
	}

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+projA.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "SEC7"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	// Helper to POST /participants as either owner-1 or Hub admin.
	postPart := func(asAdmin bool, reqBody AddParticipantRequest) (int, string) {
		t.Helper()
		b, err := json.Marshal(reqBody)
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPost, env.srv.URL+"/api/v1/desktops/"+d.ID+"/participants", strings.NewReader(string(b)))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		if asAdmin {
			req.Header.Set("X-Test-Principal-ID", "hub-admin-caller")
			req.Header.Set("X-Test-Principal-Kind", store.DesktopPrincipalHuman)
			req.Header.Set("X-Test-Is-Admin", "true")
		} else {
			req.Header.Set("X-Test-Principal-ID", "owner-1")
			req.Header.Set("X-Test-Principal-Kind", store.DesktopPrincipalHuman)
		}
		r, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = r.Body.Close() }()
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		return r.StatusCode, strings.TrimSpace(string(raw))
	}

	// All ineligible cases must return the exact same 403 error payload (no existence oracle).
	ineligibleCases := []struct {
		name    string
		asAdmin bool
		req     AddParticipantRequest
	}{
		{"unknown human non-uuid as owner", false, AddParticipantRequest{PrincipalID: "no-such-user", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}},
		{"unknown human uuid as owner", false, AddParticipantRequest{PrincipalID: uuid.NewString(), PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}},
		{"unknown human as admin", true, AddParticipantRequest{PrincipalID: uuid.NewString(), PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}},
		{"non-member human as owner", false, AddParticipantRequest{PrincipalID: nonMember.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}},
		{"non-member human as admin", true, AddParticipantRequest{PrincipalID: nonMember.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}},
		{"hub admin non-member as owner", false, AddParticipantRequest{PrincipalID: hubAdminNonMember.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator}},
		{"hub admin non-member as admin", true, AddParticipantRequest{PrincipalID: hubAdminNonMember.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator}},
		{"suspended member as owner", false, AddParticipantRequest{PrincipalID: suspendedMember.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}},
		{"wrong kind human-as-agent", false, AddParticipantRequest{PrincipalID: memberA.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleViewer}},
		{"wrong kind agent-as-human", false, AddParticipantRequest{PrincipalID: agentA.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}},
		{"unknown agent", false, AddParticipantRequest{PrincipalID: "no-such-agent", PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator}},
		{"cross-project agent as owner", false, AddParticipantRequest{PrincipalID: agentB.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator}},
		{"cross-project agent as admin", true, AddParticipantRequest{PrincipalID: agentB.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator}},
		{"soft-deleted project agent", false, AddParticipantRequest{PrincipalID: deletedAgentA.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator}},
	}

	var firstBody string
	for i, tc := range ineligibleCases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := postPart(tc.asAdmin, tc.req)
			assert.Equal(t, http.StatusForbidden, status)
			var errResp struct {
				Error apiError `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &errResp))
			assert.Equal(t, "participant_not_eligible", errResp.Error.Code)
			if i == 0 {
				firstBody = body
			} else {
				assert.Equal(t, firstBody, body, "denial payload must be uniform to avoid an existence oracle")
			}
			_, getErr := env.st.GetDesktopParticipant(context.Background(), d.ID, tc.req.PrincipalID)
			assert.ErrorIs(t, getErr, store.ErrNotFound, "denied grant must not persist a participant row")
		})
	}

	// Eligible human and eligible project agent succeed.
	status, _ := postPart(false, AddParticipantRequest{PrincipalID: memberA.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator})
	assert.Equal(t, http.StatusOK, status)
	status, _ = postPart(true, AddParticipantRequest{PrincipalID: agentA.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator})
	assert.Equal(t, http.StatusOK, status)
}

func TestLastOwnerRequired_RejectsBeforeSideEffectsAndSerializesConcurrency(t *testing.T) {
	f := newRevokeFixture(t, "last-owner-guard")
	f.env.seedUser(t, "owner-1")
	f.env.seedUser(t, "owner-2")
	f.createDesktop(t, "owner-1")
	f.driveAs(t, "owner-1")

	assert409LastOwner := func(resp *http.Response) {
		t.Helper()
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusConflict, resp.StatusCode)
		var errResp struct {
			Error apiError `json:"error"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&errResp))
		assert.Equal(t, "last_owner_required", errResp.Error.Code)
	}

	// 1. Sole owner self-demotion rejected with 409 last_owner_required before side effects.
	assert409LastOwner(f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: "owner-1", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
	}))

	// 2. Sole owner self-removal rejected with 409 last_owner_required before side effects.
	assert409LastOwner(f.env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+f.d.ID+"/participants/owner-1", "owner-1", store.DesktopPrincipalHuman, nil))

	// 3. Hub admin demoting or removing sole owner is ALSO rejected with 409 last_owner_required.
	adminReq := func(method, path string, body string) *http.Response {
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, f.env.srv.URL+path, rdr)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Principal-ID", "admin-1")
		req.Header.Set("X-Test-Principal-Kind", store.DesktopPrincipalHuman)
		req.Header.Set("X-Test-Is-Admin", "true")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		return resp
	}
	assert409LastOwner(adminReq(http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/participants",
		`{"principal_id":"owner-1","principal_kind":"human","role":"operator"}`))
	assert409LastOwner(adminReq(http.MethodDelete, "/api/v1/desktops/"+f.d.ID+"/participants/owner-1", ""))

	// Confirm zero side effects: control is still active and stream is still live.
	stored, err := f.env.st.GetDesktop(context.Background(), f.d.ID)
	require.NoError(t, err)
	assert.False(t, stored.ControlPaused)
	assert.Equal(t, "owner-1", stored.ActiveOperatorID)
	alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
	require.True(t, ok)
	assert.False(t, alloc.Mux.Status().ControlPaused)
	assert.Equal(t, 1, alloc.Mux.LiveViewerCount())

	// 4. Add a second owner, then race concurrent self-demotions under -race so
	//    both callers remain authorized owners when they reach the store lock
	//    and the losing request deterministically receives 409 last_owner_required.
	f.addParticipant(t, "owner-1", "owner-2", store.DesktopRoleOwner)

	start := make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		r := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, AddParticipantRequest{
			PrincipalID: "owner-1", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
		})
		codes[0] = r.StatusCode
		_ = r.Body.Close()
	}()
	go func() {
		defer wg.Done()
		<-start
		r := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/participants", "owner-2", store.DesktopPrincipalHuman, AddParticipantRequest{
			PrincipalID: "owner-2", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
		})
		codes[1] = r.StatusCode
		_ = r.Body.Close()
	}()
	close(start)
	wg.Wait()

	okCount, conflictCount := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		}
	}
	assert.Equal(t, 1, okCount, "at most one concurrent owner demotion may succeed (codes=%v)", codes)
	assert.Equal(t, 1, conflictCount, "the losing concurrent owner demotion must get 409 (codes=%v)", codes)

	parts, err := f.env.st.ListDesktopParticipants(context.Background(), f.d.ID)
	require.NoError(t, err)
	owners := 0
	for _, p := range parts {
		if p.Role == store.DesktopRoleOwner {
			owners++
		}
	}
	assert.Equal(t, 1, owners, "exactly one Owner must remain after concurrent demotions")
}

func TestRevoke_RejoiningProjectRequiresNewGrant(t *testing.T) {
	f := newRevokeFixture(t, "rejoin-needs-grant")
	f.env.seedUser(t, "owner-1")
	f.createDesktop(t, "owner-1")
	f.driveAs(t, "owner-1")

	// Sole owner loses project access -> revoked unconditionally (row deleted,
	// stream closed, control paused, desktop preserved).
	f.env.deps.denyProjectAccess("owner-1")
	require.NoError(t, f.env.handler.RevokeProjectMember(context.Background(), f.proj.ID, "owner-1"))
	requireStreamClosed(t, f.ws)
	f.requireControlRevoked(t, "owner-1")

	_, err := f.env.st.GetDesktopParticipant(context.Background(), f.d.ID, "owner-1")
	assert.ErrorIs(t, err, store.ErrNotFound, "participant row must be deleted on project access loss")

	// Rejoining the project does NOT restore desktop access without a fresh grant.
	f.env.deps.allowProjectAccess("owner-1")
	requireStreamDial403(t, f.env.srv.URL, f.d.ID, "owner-1")
	take := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/take", "owner-1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: "tab-1"})
	assert.Equal(t, http.StatusForbidden, take.StatusCode)
	_ = take.Body.Close()
}

func TestRace_GrantVsMemberRemoval_NoStaleGrantSurvives(t *testing.T) {
	f := newRevokeFixture(t, "race-grant-vs-remove")
	f.createDesktop(t, "owner-1")
	f.env.seedUser(t, "bob")

	for i := 0; i < 8; i++ {
		f.env.deps.allowProjectAccess("bob")
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			r := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/participants", "owner-1", store.DesktopPrincipalHuman, AddParticipantRequest{
				PrincipalID: "bob", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator,
			})
			_ = r.Body.Close()
		}()
		go func() {
			defer wg.Done()
			<-start
			f.env.deps.denyProjectAccess("bob")
			_ = f.env.handler.RevokeProjectMember(context.Background(), f.proj.ID, "bob")
		}()
		close(start)
		wg.Wait()

		_, err := f.env.st.GetDesktopParticipant(context.Background(), f.d.ID, "bob")
		assert.ErrorIs(t, err, store.ErrNotFound, "iteration %d: stale grant must not survive concurrent member removal", i)
	}
}

func TestRace_UpgradeVsRevoke_NoLiveViewerSurvives(t *testing.T) {
	f := newRevokeFixture(t, "race-upgrade-vs-revoke")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "bob", store.DesktopRoleViewer)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		wsURL := "ws" + strings.TrimPrefix(f.env.srv.URL, "http") + "/api/v1/desktops/" + f.d.ID + "/stream"
		hdr := http.Header{}
		hdr.Set("X-Test-Principal-ID", "bob")
		hdr.Set("X-Test-Principal-Kind", store.DesktopPrincipalHuman)
		ws, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil && ws != nil {
			requireStreamClosed(t, ws)
			_ = ws.Close()
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		f.env.deps.denyProjectAccess("bob")
		_ = f.env.handler.RevokeProjectMember(context.Background(), f.proj.ID, "bob")
	}()
	close(start)
	wg.Wait()

	alloc, ok := f.mgr.GetByDesktopID(f.d.ID)
	require.True(t, ok)
	require.Eventually(t, func() bool {
		return alloc.Mux.LiveViewerCount() == 0
	}, 2*time.Second, 20*time.Millisecond, "no revoked viewer may remain connected after upgrade vs revoke race")
	requireStreamDial403(t, f.env.srv.URL, f.d.ID, "bob")
}

func TestRevoke_RemovalDuringControlTransfer(t *testing.T) {
	f := newRevokeFixture(t, "remove-during-transfer")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "op-2", store.DesktopRoleOperator)
	f.driveAs(t, "owner-1")

	op2WS, _, op2Init := dialCorrelatedStream(t, f.env.srv.URL, f.d.ID, "op-2", store.DesktopPrincipalHuman)
	defer func() { _ = op2WS.Close() }()

	// Pause the /control/pass transition mid-flight right after pending_operator_id=op-2
	// is reserved and before conditional commit, then remove op-2 from the project.
	entered := make(chan struct{})
	release := make(chan struct{})
	f.env.handler.SetBeforeControlCommitHook(func() {
		close(entered)
		<-release
	})
	defer f.env.handler.SetBeforeControlCommitHook(nil)

	var passStatus int
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/pass", "owner-1", store.DesktopPrincipalHuman, ControlRequest{
			TargetPrincipalID: "op-2",
			ConnectionID:      op2Init.ConnectionID,
		})
		passStatus = r.StatusCode
		_ = r.Body.Close()
	}()

	<-entered
	f.env.deps.denyProjectAccess("op-2")
	require.NoError(t, f.env.handler.RevokeProjectMember(context.Background(), f.proj.ID, "op-2"))
	close(release)
	wg.Wait()

	assert.True(t, passStatus == http.StatusForbidden || passStatus == http.StatusConflict,
		"in-flight pass to revoked target must fail (got %d)", passStatus)
	requireStreamClosed(t, op2WS)

	stored, err := f.env.st.GetDesktop(context.Background(), f.d.ID)
	require.NoError(t, err)
	assert.True(t, stored.ControlPaused)
	assert.Empty(t, stored.ActiveOperatorID)
	assert.Empty(t, stored.PendingOperatorID)
}

func TestGrantSourceProjection_RestrictedToOwnerAndAdmin(t *testing.T) {
	f := newRevokeFixture(t, "grant-source-projection")
	f.createDesktop(t, "owner-1")
	f.addParticipant(t, "owner-1", "op-1", store.DesktopRoleOperator)
	f.addParticipant(t, "owner-1", "viewer-1", store.DesktopRoleViewer)

	// Helper to fetch raw JSON maps for participants from GET detail and GET list.
	getRaw := func(path, principal string, isAdmin bool) []byte {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, f.env.srv.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set("X-Test-Principal-ID", principal)
		req.Header.Set("X-Test-Principal-Kind", store.DesktopPrincipalHuman)
		if isAdmin {
			req.Header.Set("X-Test-Is-Admin", "true")
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return raw
	}

	assertGrantSourcePresent := func(t *testing.T, parts []map[string]any, wantPresent bool) {
		t.Helper()
		require.NotEmpty(t, parts)
		for _, p := range parts {
			_, hasKey := p["grant_source"]
			if wantPresent {
				assert.True(t, hasKey, "authorized caller must see grant_source (participant=%v)", p["principal_id"])
				assert.NotEmpty(t, p["grant_source"])
			} else {
				assert.False(t, hasKey, "non-owner non-admin caller must NOT see grant_source (participant=%v)", p["principal_id"])
			}
		}
	}

	extractDetailParts := func(t *testing.T, raw []byte) []map[string]any {
		t.Helper()
		var body struct {
			Participants []map[string]any `json:"participants"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		return body.Participants
	}
	extractListParts := func(t *testing.T, raw []byte) []map[string]any {
		t.Helper()
		var body struct {
			Desktops []struct {
				Participants []map[string]any `json:"participants"`
			} `json:"desktops"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		require.Len(t, body.Desktops, 1)
		return body.Desktops[0].Participants
	}

	cases := []struct {
		name        string
		principal   string
		isAdmin     bool
		wantPresent bool
	}{
		{"owner", "owner-1", false, true},
		{"hub admin non-participant", "admin-1", true, true},
		{"operator", "op-1", false, false},
		{"viewer", "viewer-1", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertGrantSourcePresent(t, extractDetailParts(t, getRaw("/api/v1/desktops/"+f.d.ID, tc.principal, tc.isAdmin)), tc.wantPresent)
			assertGrantSourcePresent(t, extractListParts(t, getRaw("/api/v1/projects/"+f.proj.ID+"/desktops", tc.principal, tc.isAdmin)), tc.wantPresent)
		})
	}

	// Operator taking and pausing control also gets DesktopResponse with grant_source omitted.
	opWS, _, opInit := dialCorrelatedStream(t, f.env.srv.URL, f.d.ID, "op-1", store.DesktopPrincipalHuman)
	defer func() { _ = opWS.Close() }()
	takeResp := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/take", "op-1", store.DesktopPrincipalHuman, ControlRequest{ConnectionID: opInit.ConnectionID})
	require.Equal(t, http.StatusOK, takeResp.StatusCode)
	takeRaw, err := io.ReadAll(takeResp.Body)
	require.NoError(t, err)
	_ = takeResp.Body.Close()
	assertGrantSourcePresent(t, extractDetailParts(t, takeRaw), false)

	pauseResp := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.d.ID+"/control/pause", "op-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, pauseResp.StatusCode)
	pauseRaw, err := io.ReadAll(pauseResp.Body)
	require.NoError(t, err)
	_ = pauseResp.Body.Close()
	assertGrantSourcePresent(t, extractDetailParts(t, pauseRaw), false)
}

type ctxCheckingDisconnectAdapter struct {
	BrokerAdapter
	mu       sync.Mutex
	calls    int
	canceled bool
}

func (a *ctxCheckingDisconnectAdapter) DisconnectPrincipal(ctx context.Context, brokerID, desktopID, principalID string) error {
	a.mu.Lock()
	a.calls++
	if ctx.Err() != nil {
		a.canceled = true
	}
	a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.BrokerAdapter.DisconnectPrincipal(ctx, brokerID, desktopID, principalID)
}

func TestSEC7_PostWriteRollbackSurvivesRequestContextCancellation(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "sec7-ctx-cancel", map[string]string{ProjectExperimentOptInLabel: "true"})
	env.seedBroker(t, proj.ID, "linux-broker", []string{"desktops"}, []string{"desktops"}, 2)

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", "owner-1", store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "CtxCancel"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	target := env.seedUser(t, uuid.NewString())
	recorder := &ctxCheckingDisconnectAdapter{BrokerAdapter: env.adapter}
	env.deps.setAdapter(recorder)

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reqCtx = context.WithValue(reqCtx, callerCtxKey{}, Caller{
		PrincipalID:   "owner-1",
		PrincipalKind: store.DesktopPrincipalHuman,
	})

	var calls atomic.Int32
	env.deps.isEffectiveMember = func(ctx context.Context, userID, projectID string) (bool, error) {
		if userID != target.ID {
			return true, nil
		}
		if calls.Add(1) == 1 {
			return true, nil
		}
		// Simulate client disconnect / request cancellation during the post-write
		// eligibility recheck after UpsertDesktopParticipant has committed.
		cancel()
		return false, ctx.Err()
	}

	body := `{"principal_id":"` + target.ID + `","principal_kind":"human","role":"operator"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", strings.NewReader(body)).WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	env.handler.HandleDesktopByID(rec, req)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	_, getErr := env.st.GetDesktopParticipant(context.Background(), d.ID, target.ID)
	assert.ErrorIs(t, getErr, store.ErrNotFound, "post-write rollback must delete the participant row even when r.Context() is cancelled")

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	assert.Equal(t, 1, recorder.calls, "post-write rollback must invoke revokePrincipalAccess / DisconnectPrincipal")
	assert.False(t, recorder.canceled, "post-write rollback must pass a non-cancelled context to DisconnectPrincipal")
}
