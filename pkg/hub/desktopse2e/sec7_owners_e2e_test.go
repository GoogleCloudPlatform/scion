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
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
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

// TestComponent_RealHubServer_SEC7Eligibility_LastOwner_GrantSource_AndPrincipalDelete
// exercises the real Hub server (CheckEffectiveMembership, ProjectMembershipService,
// SetMemberRoles, and desktops.Handlers) end-to-end for Slice 1B (#12809).
func TestComponent_RealHubServer_SEC7Eligibility_LastOwner_GrantSource_AndPrincipalDelete(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{
			experiments.Desktops: true,
		},
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	projA := &store.Project{
		ID:     uuid.NewString(),
		Name:   "sec7-e2e-proj-a",
		Slug:   "sec7-e2e-proj-a",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	projB := &store.Project{
		ID:     uuid.NewString(),
		Name:   "sec7-e2e-proj-b",
		Slug:   "sec7-e2e-proj-b",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, projA))
	require.NoError(t, st.CreateProject(ctx, projB))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-sec7",
		Slug:   "flat-linux-sec7",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projA.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline,
	}))

	local := desktops.NewLocalBrokerAdapter()
	local.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	}))
	recorder := &disconnectRecorder{BrokerAdapter: local}

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = recorder
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	doReq := func(token, method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, reqErr := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	mkUser := func(name, role string) *store.User {
		u := &store.User{
			ID:          uuid.NewString(),
			Email:       name + "@example.com",
			DisplayName: name,
			Role:        role,
			Status:      store.UserStatusActive,
		}
		require.NoError(t, st.CreateUser(ctx, u))
		return u
	}

	directOwner := mkUser("direct-owner", store.UserRoleMember)
	directMember := mkUser("direct-member", store.UserRoleMember)
	groupMember := mkUser("group-member", store.UserRoleMember)
	outsider := mkUser("outsider", store.UserRoleMember)
	hubAdminNonMember := mkUser("hub-admin-non-member", store.UserRoleMember)
	hubAdminRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), RoleDefinitionID: hubAdminRD.ID,
		PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: hubAdminNonMember.ID,
		ScopeType: store.RoleScopeSystem, ScopeID: "",
	})
	require.NoError(t, err)

	ownerRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	memberRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), RoleDefinitionID: ownerRD.ID,
		PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: directOwner.ID,
		ScopeType: store.RoleScopeProject, ScopeID: projA.ID,
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), RoleDefinitionID: memberRD.ID,
		PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: directMember.ID,
		ScopeType: store.RoleScopeProject, ScopeID: projA.ID,
	})
	require.NoError(t, err)

	// Indirect group membership in projA.
	grp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "sec7-team",
		Slug:      "sec7-team",
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, st.CreateGroup(ctx, grp))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: groupMember.ID, Role: store.GroupMemberRoleMember,
	}))
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), RoleDefinitionID: memberRD.ID,
		PrincipalType: store.RoleBindingPrincipalGroup, PrincipalID: grp.ID,
		ScopeType: store.RoleScopeProject, ScopeID: projA.ID,
	})
	require.NoError(t, err)

	// Agents: one bound to projA, one bound to projB.
	agentA := &store.Agent{ID: uuid.NewString(), Slug: "agent-a", Name: "agent-a", ProjectID: projA.ID, Phase: "running"}
	agentB := &store.Agent{ID: uuid.NewString(), Slug: "agent-b", Name: "agent-b", ProjectID: projB.ID, Phase: "running"}
	require.NoError(t, st.CreateAgent(ctx, agentA))
	require.NoError(t, st.CreateAgent(ctx, agentB))

	mintToken := func(u *store.User) string {
		tok, _, mintErr := srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
			UserID: u.ID, Email: u.Email, DisplayName: u.DisplayName, Role: u.Role, ClientType: hub.ClientTypeWeb,
		})
		require.NoError(t, mintErr)
		return tok
	}
	ownerToken := mintToken(directOwner)
	memberToken := mintToken(directMember)
	hubAdminToken := mintToken(hubAdminNonMember)

	// directOwner creates the desktop (becomes sole owner).
	createResp := doReq(ownerToken, http.MethodPost, "/api/v1/projects/"+projA.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: "SEC7 E2E"})
	require.Equal(t, http.StatusCreated, createResp.StatusCode)
	var created desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(createResp.Body).Decode(&created))
	_ = createResp.Body.Close()

	// 1. SEC-7: ineligible targets denied with identical 403 participant_not_eligible (even by Hub admin).
	for _, tc := range []struct {
		name  string
		token string
		req   desktops.AddParticipantRequest
	}{
		{"unknown user", ownerToken, desktops.AddParticipantRequest{PrincipalID: uuid.NewString(), PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}},
		{"outsider as owner", ownerToken, desktops.AddParticipantRequest{PrincipalID: outsider.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}},
		{"outsider as hub admin", hubAdminToken, desktops.AddParticipantRequest{PrincipalID: outsider.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer}},
		{"hub admin non-member has no admin bypass", ownerToken, desktops.AddParticipantRequest{PrincipalID: hubAdminNonMember.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator}},
		{"cross-project agent", ownerToken, desktops.AddParticipantRequest{PrincipalID: agentB.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator}},
		{"wrong kind agent-as-human", ownerToken, desktops.AddParticipantRequest{PrincipalID: agentA.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator}},
	} {
		r := doReq(tc.token, http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", tc.req)
		assert.Equal(t, http.StatusForbidden, r.StatusCode, tc.name)
		var eb struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&eb))
		_ = r.Body.Close()
		assert.Equal(t, "participant_not_eligible", eb.Error.Code, tc.name)
	}

	// 2. SEC-7: direct member, indirect group member, and same-project agent succeed.
	for _, req := range []desktops.AddParticipantRequest{
		{PrincipalID: directMember.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator},
		{PrincipalID: groupMember.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer},
		{PrincipalID: agentA.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator},
	} {
		r := doReq(ownerToken, http.MethodPost, "/api/v1/desktops/"+created.ID+"/participants", req)
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	// 3. Last-owner guard: neither owner nor Hub admin can demote or remove sole owner.
	r := doReq(hubAdminToken, http.MethodDelete, "/api/v1/desktops/"+created.ID+"/participants/"+directOwner.ID, nil)
	assert.Equal(t, http.StatusConflict, r.StatusCode)
	_ = r.Body.Close()

	// 4. grant_source projection: visible to owner and Hub admin, omitted for ordinary operator.
	checkGrantSource := func(token string, wantPresent bool) {
		t.Helper()
		resp := doReq(token, http.MethodGet, "/api/v1/desktops/"+created.ID, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		raw, readErr := io.ReadAll(resp.Body)
		require.NoError(t, readErr)
		_ = resp.Body.Close()
		var body struct {
			Participants []map[string]any `json:"participants"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		require.NotEmpty(t, body.Participants)
		for _, p := range body.Participants {
			_, ok := p["grant_source"]
			assert.Equal(t, wantPresent, ok, "grant_source visibility mismatch")
		}
	}
	checkGrantSource(ownerToken, true)
	checkGrantSource(hubAdminToken, true)
	checkGrantSource(memberToken, false)

	// 5. Removing directMember via DELETE /projects/{id}/members/principals/user/{uid}
	//    (SetMemberRoles RemoveAll) triggers immediate desktop revocation + row deletion.
	delResp := doReq(cfg.DevAuthToken, http.MethodDelete, "/api/v1/projects/"+projA.ID+"/members/principals/user/"+directMember.ID, nil)
	require.Equal(t, http.StatusNoContent, delResp.StatusCode)
	_ = delResp.Body.Close()

	assert.True(t, recorder.disconnected(created.ID, directMember.ID), "SetMemberRoles RemoveAll must immediately disconnect desktop streams")
	_, pErr := st.GetDesktopParticipant(ctx, created.ID, directMember.ID)
	assert.ErrorIs(t, pErr, store.ErrNotFound, "participant row must be deleted on project member removal")
}
