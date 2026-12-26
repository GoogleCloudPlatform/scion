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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------------------------------------------------------------------------
// set_message_mode test helpers
// ---------------------------------------------------------------------------

// smmSetup creates a server, project, owner, member, and admin user for
// set_message_mode tests. Returns (server, store, owner, member, admin, projectID).
func smmSetup(t *testing.T) (*Server, store.Store, *store.User, *store.User, *store.User, string) {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("smm-project")

	owner := &store.User{
		ID:          tid("smm-owner"),
		Email:       "smm-owner@test.com",
		DisplayName: "SMM Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require_NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	member := &store.User{
		ID:          tid("smm-member"),
		Email:       "smm-member@test.com",
		DisplayName: "SMM Member",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require_NoError(t, s.CreateUser(ctx, member))
	ensureHubMembership(ctx, s, member.ID)

	admin := &store.User{
		ID:          tid("smm-admin"),
		Email:       "smm-admin@test.com",
		DisplayName: "SMM Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Created:     time.Now(),
	}
	require_NoError(t, s.CreateUser(ctx, admin))
	ensureHubMembership(ctx, s, admin.ID)

	// Grant super-admin role binding for admin user (CO1 cutover: policies removed, role bindings required)
	superAdminRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require_NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      admin.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require_NoError(t, err)

	project := &store.Project{
		ID:        projectID,
		Name:      "smm-project",
		Slug:      "smm-project",
		OwnerID:   owner.ID,
		CreatedBy: owner.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require_NoError(t, s.CreateProject(ctx, project))
	srv.seedProjectCreatorMembership(ctx, project)

	// Owner gets owner role binding.
	msgAuthzAddProjectMember(t, s, owner.ID, projectID, "smm-project", store.GroupMemberRoleOwner)
	// Member gets member role binding.
	msgAuthzAddProjectMember(t, s, member.ID, projectID, "smm-project", store.GroupMemberRoleMember)

	return srv, s, owner, member, admin, projectID
}

// smmAgent creates and persists an agent in the given project with the specified mode.
func smmAgent(t *testing.T, s store.Store, name, projectID, mode string, ancestry []string) *store.Agent {
	t.Helper()
	agent := &store.Agent{
		ID:          tid(name),
		Name:        name,
		Slug:        name,
		ProjectID:   projectID,
		MessageMode: mode,
		Ancestry:    ancestry,
		Created:     time.Now(),
		Updated:     time.Now(),
	}
	require_NoError(t, s.CreateAgent(context.Background(), agent))
	return agent
}

// smmDoRequest performs a set_message_mode action request with the given identity set in context.
func smmDoRequest(t *testing.T, srv *Server, agentID string, req SetMessageModeRequest, identity Identity) *httptest.ResponseRecorder {
	t.Helper()
	return smmDoRequestWithQuery(t, srv, agentID, "", req, identity)
}

// smmDoRequestWithQuery performs a set_message_mode action request with an optional raw query string.
func smmDoRequestWithQuery(t *testing.T, srv *Server, agentID, rawQuery string, req SetMessageModeRequest, identity Identity) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("failed to marshal request: %v", err)
	}

	target := "/api/v1/agents/" + agentID + "/set_message_mode"
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	httpReq := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")

	// Set identity in context
	ctx := contextWithIdentity(httpReq.Context(), identity)
	httpReq = httpReq.WithContext(ctx)

	rr := httptest.NewRecorder()
	srv.handleSetMessageMode(rr, httpReq, agentID)
	return rr
}

// ---------------------------------------------------------------------------
// Test 1: Project admin denied set_message_mode
// ---------------------------------------------------------------------------

func TestSetMessageMode_ProjectAdminDenied(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	_ = owner
	ctx := context.Background()

	// Create a project admin user (not owner).
	projectAdmin := &store.User{
		ID:          tid("smm-proj-admin"),
		Email:       "smm-proj-admin@test.com",
		DisplayName: "SMM Project Admin",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require_NoError(t, s.CreateUser(ctx, projectAdmin))
	ensureHubMembership(ctx, s, projectAdmin.ID)

	// Add as admin (not owner) to the project.
	membersSlug := projectMembersGroupSlug("smm-project")
	group, err := s.GetGroupBySlug(ctx, membersSlug)
	if err != nil {
		t.Fatalf("failed to get members group: %v", err)
	}
	if err := s.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    group.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   projectAdmin.ID,
		Role:       store.GroupMemberRoleAdmin,
	}); err != nil && err != store.ErrAlreadyExists {
		t.Fatalf("failed to add admin: %v", err)
	}
	// Bind admin role (not owner).
	rd, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	if err != nil {
		t.Fatalf("admin role definition not found: %v", err)
	}
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      projectAdmin.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	if err != nil && err != store.ErrAlreadyExists {
		t.Fatalf("failed to create admin role binding: %v", err)
	}

	// Agent ancestry does NOT include the project admin (so ancestry bypass won't apply).
	agent := smmAgent(t, s, "smm-admin-denied", projectID, store.MessageModeProject,
		[]string{owner.ID})

	adminIdent := msgAuthzUserIdentity(projectAdmin.ID)
	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "none"}, adminIdent)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for project admin, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Test 1b: Non-member denied with 403, not a runtime error
// ---------------------------------------------------------------------------

// TestSetMessageMode_NonMemberDenied guards against a non-member's
// GetProjectMembership lookup (which returns store.ErrNotFound, since a
// non-member has no membership row at all) being mistaken for an
// unexpected lookup failure. The correct outcome for "no membership row"
// is the same 403 every other unauthorized caller gets, not a 500-class
// error.
func TestSetMessageMode_NonMemberDenied(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	ctx := context.Background()

	nonMember := &store.User{
		ID:          tid("smm-non-member"),
		Email:       "smm-non-member@test.com",
		DisplayName: "SMM Non-Member",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require_NoError(t, s.CreateUser(ctx, nonMember))
	ensureHubMembership(ctx, s, nonMember.ID)
	// Deliberately not added to the project's members group or given any
	// project-scoped role binding.

	agent := smmAgent(t, s, "smm-non-member-denied", projectID, store.MessageModeProject,
		[]string{owner.ID})

	nonMemberIdent := msgAuthzUserIdentity(nonMember.ID)
	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "none"}, nonMemberIdent)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a non-member, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Test 2: Project owner allowed
// ---------------------------------------------------------------------------

func TestSetMessageMode_ProjectOwnerAllowed(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)

	agent := smmAgent(t, s, "smm-owner-allowed", projectID, store.MessageModeProject,
		[]string{owner.ID})

	ownerIdent := msgAuthzUserIdentity(owner.ID)
	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "owner"}, ownerIdent)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for project owner, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp SetMessageModeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Mode != "owner" {
		t.Fatalf("expected mode=owner, got %q", resp.Mode)
	}
	if resp.Previous != "project" {
		t.Fatalf("expected previous_mode=project, got %q", resp.Previous)
	}

	// Verify mode is updated in store.
	updated, err := s.GetAgent(context.Background(), agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}
	if updated.MessageMode != "owner" {
		t.Fatalf("store should reflect new mode, got %q", updated.MessageMode)
	}
}

// ---------------------------------------------------------------------------
// Test 3: Lineage owner (ancestry user) allowed
// ---------------------------------------------------------------------------

func TestSetMessageMode_LineageOwnerAllowed(t *testing.T) {
	srv, s, _, _, _, projectID := smmSetup(t)
	ctx := context.Background()

	// Create a user in the agent's ancestry who is NOT the project owner.
	lineageUser := &store.User{
		ID:          tid("smm-lineage-user"),
		Email:       "smm-lineage@test.com",
		DisplayName: "SMM Lineage User",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require_NoError(t, s.CreateUser(ctx, lineageUser))
	ensureHubMembership(ctx, s, lineageUser.ID)
	msgAuthzAddProjectMember(t, s, lineageUser.ID, projectID, "smm-project", store.GroupMemberRoleMember)

	// Agent with lineageUser in its ancestry.
	agent := smmAgent(t, s, "smm-lineage-target", projectID, store.MessageModeProject,
		[]string{lineageUser.ID})
	// Also set OwnerID to lineageUser so ancestry bypass works.
	agent.OwnerID = lineageUser.ID
	require_NoError(t, s.UpdateAgent(ctx, agent))

	lineageIdent := msgAuthzUserIdentity(lineageUser.ID)
	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "direct"}, lineageIdent)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for lineage owner, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify.
	updated, err := s.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}
	if updated.MessageMode != "direct" {
		t.Fatalf("expected direct, got %q", updated.MessageMode)
	}
}

// ---------------------------------------------------------------------------
// Test: Cross-project agent caller gets 404 (not 403)
// ---------------------------------------------------------------------------

func TestSetMessageMode_CrossProjectAgentDenied(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	ctx := context.Background()

	// Target agent in the default project.
	target := smmAgent(t, s, "smm-cross-proj-target", projectID, store.MessageModeProject,
		[]string{owner.ID})

	// Create a second project for the cross-project caller.
	otherProjectID := tid("smm-other-project")
	otherOwner := &store.User{
		ID:          tid("smm-other-owner"),
		Email:       "smm-other-owner@test.com",
		DisplayName: "SMM Other Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require_NoError(t, s.CreateUser(ctx, otherOwner))
	ensureHubMembership(ctx, s, otherOwner.ID)

	otherProject := &store.Project{
		ID:        otherProjectID,
		Name:      "smm-other-project",
		Slug:      "smm-other-project",
		OwnerID:   otherOwner.ID,
		CreatedBy: otherOwner.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require_NoError(t, s.CreateProject(ctx, otherProject))

	// Create a caller agent in the other project with full-role scopes.
	caller := smmAgent(t, s, "smm-cross-proj-caller", otherProjectID, store.MessageModeProject,
		[]string{otherOwner.ID})
	callerIdent := msgAuthzAgentIdentity(caller.ID, otherProjectID, caller.Ancestry, ScopesForRole(AgentRoleFull)...)

	rr := smmDoRequest(t, srv, target.ID, SetMessageModeRequest{Mode: "none"}, callerIdent)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-project agent caller, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Test 4: Agent callers always denied (D7)
// ---------------------------------------------------------------------------

func TestSetMessageMode_AgentCallersDenied(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)

	agent := smmAgent(t, s, "smm-agent-denied-target", projectID, store.MessageModeProject,
		[]string{owner.ID})

	agentCaller := smmAgent(t, s, "smm-agent-caller", projectID, store.MessageModeProject,
		[]string{owner.ID})
	agentIdent := msgAuthzAgentIdentity(agentCaller.ID, projectID, agentCaller.Ancestry, ScopeAgentLifecycle)

	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "none"}, agentIdent)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for agent caller, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Test 5: a token without agent:set_message_mode is refused (D7)
// ---------------------------------------------------------------------------

func TestSetMessageModeToken_RequiresSetMessageModeSelector(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)

	agent := smmAgent(t, s, "smm-uat-target", projectID, store.MessageModeProject,
		[]string{owner.ID})

	// Create a scoped user identity (UAT).
	baseIdent := msgAuthzUserIdentity(owner.ID)
	scopedIdent := NewScopedUserIdentity(baseIdent, projectID, []string{"agent:read"})

	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "none"}, scopedIdent)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for UAT, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Test 6: Super-admin allowed
// ---------------------------------------------------------------------------

func TestSetMessageMode_SuperAdminAllowed(t *testing.T) {
	srv, s, owner, _, admin, projectID := smmSetup(t)

	agent := smmAgent(t, s, "smm-superadmin-target", projectID, store.MessageModeProject,
		[]string{owner.ID})

	// Use admin role identity (super-admin bypass requires UserRoleAdmin).
	adminIdent := NewAuthenticatedUser(admin.ID, admin.Email, admin.DisplayName, store.UserRoleAdmin, "api")
	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "none"}, adminIdent)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for super-admin, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp SetMessageModeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}
	if resp.Mode != "none" {
		t.Fatalf("expected mode=none, got %q", resp.Mode)
	}
}

// ---------------------------------------------------------------------------
// Test 7: All transitions legal
// ---------------------------------------------------------------------------

func TestSetMessageMode_AllTransitionsLegal(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)

	modes := []string{
		store.MessageModeNone,
		store.MessageModeOwner,
		store.MessageModeDirect,
		store.MessageModeProject,
	}

	ownerIdent := msgAuthzUserIdentity(owner.ID)

	for _, from := range modes {
		for _, to := range modes {
			if from == to {
				continue // no-op (tested separately)
			}
			t.Run(from+"->"+to, func(t *testing.T) {
				agentName := "smm-transition-" + from + "-" + to
				agent := smmAgent(t, s, agentName, projectID, from,
					[]string{owner.ID})

				rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: to}, ownerIdent)

				if rr.Code != http.StatusOK {
					t.Fatalf("transition %s->%s: expected 200, got %d: %s",
						from, to, rr.Code, rr.Body.String())
				}

				var resp SetMessageModeResponse
				if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				if resp.Mode != to {
					t.Fatalf("expected mode=%s, got %q", to, resp.Mode)
				}
				if resp.Previous != from {
					t.Fatalf("expected previous=%s, got %q", from, resp.Previous)
				}
			})
		}
	}
}

// ---------------------------------------------------------------------------
// Test 8: Cascade operation
// ---------------------------------------------------------------------------

func TestSetMessageMode_Cascade(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)

	// Create a branch: root -> child -> grandchild.
	root := smmAgent(t, s, "smm-cascade-root", projectID, store.MessageModeProject,
		[]string{owner.ID})
	child := smmAgent(t, s, "smm-cascade-child", projectID, store.MessageModeProject,
		[]string{owner.ID, root.ID})
	grandchild := smmAgent(t, s, "smm-cascade-grandchild", projectID, store.MessageModeProject,
		[]string{owner.ID, root.ID, child.ID})

	ownerIdent := msgAuthzUserIdentity(owner.ID)
	rr := smmDoRequest(t, srv, root.ID, SetMessageModeRequest{
		Mode:    "tree",
		Cascade: true,
	}, ownerIdent)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp SetMessageModeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Mode != "tree" {
		t.Fatalf("expected mode=tree, got %q", resp.Mode)
	}

	// Verify cascade result.
	if resp.Cascade == nil {
		t.Fatal("expected cascade result, got nil")
	}
	if resp.Cascade.Count != 2 {
		t.Fatalf("expected 2 descendants updated, got %d", resp.Cascade.Count)
	}

	// Verify all three agents have the new mode in store.
	ctx := context.Background()
	for _, id := range []string{root.ID, child.ID, grandchild.ID} {
		agent, err := s.GetAgent(ctx, id)
		if err != nil {
			t.Fatalf("failed to get agent %s: %v", id, err)
		}
		if agent.MessageMode != "tree" {
			t.Fatalf("agent %s: expected mode=tree, got %q", id, agent.MessageMode)
		}
	}

	// Verify audit events emitted for cascade.
	// Allow a brief moment for async audit writes.
	time.Sleep(50 * time.Millisecond)
	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "agent_set_message_mode_cascade",
		Limit:        100,
	})
	if err != nil {
		t.Fatalf("failed to list audits: %v", err)
	}
	if len(audits) < 2 {
		t.Fatalf("expected at least 2 cascade audit records, got %d", len(audits))
	}
}

// ---------------------------------------------------------------------------
// Test 9: Quarantine test — mode=none -> delivery denied
// ---------------------------------------------------------------------------

func TestSetMessageMode_Quarantine(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	ctx := context.Background()

	agent := smmAgent(t, s, "smm-quarantine", projectID, store.MessageModeNone,
		[]string{owner.ID})

	// A project-mode sender should be denied messaging a none-mode agent.
	sender := smmAgent(t, s, "smm-quarantine-sender", projectID, store.MessageModeProject,
		[]string{owner.ID})
	senderIdent := msgAuthzAgentIdentity(sender.ID, projectID, sender.Ancestry)

	allowed, _, _ := srv.authorizeAgentMessage(ctx, senderIdent, agent, false)
	if allowed {
		t.Fatal("messaging a none-mode agent should be denied (quarantine)")
	}

	// System-plane notice should still work (D8).
	allowed, reason, _ := srv.authorizeAgentMessage(ctx, senderIdent, agent, true)
	if !allowed {
		t.Fatalf("system-plane delivery should be allowed even for none-mode agent: %s", reason)
	}
}

// ---------------------------------------------------------------------------
// Test 10: Live effect — mode change takes effect on next delivery
// ---------------------------------------------------------------------------

func TestSetMessageMode_LiveEffect(t *testing.T) {
	srv, s, owner, member, _, projectID := smmSetup(t)
	ctx := context.Background()

	agent := smmAgent(t, s, "smm-live-effect", projectID, store.MessageModeProject,
		[]string{owner.ID})

	// Member cannot message project-mode agent (agent.message removed from member role).
	memberIdent := msgAuthzUserIdentity(member.ID)
	allowed, _, _ := srv.authorizeAgentMessage(ctx, memberIdent, agent, false)
	if allowed {
		t.Fatal("member without agent.message should be denied messaging project-mode agent")
	}

	// Owner CAN message project-mode agent (has agent.message via owner role).
	ownerIdent := msgAuthzUserIdentity(owner.ID)
	allowed, reason, _ := srv.authorizeAgentMessage(ctx, ownerIdent, agent, false)
	if !allowed {
		t.Fatalf("owner should message project-mode agent: %s", reason)
	}

	// Owner changes mode to none.
	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "none"}, ownerIdent)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Re-fetch the agent to reflect the mode change.
	updatedAgent, err := s.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}

	// Owner's message attempt -> DENIED after mode change to none (live effect).
	allowed, _, _ = srv.authorizeAgentMessage(ctx, ownerIdent, updatedAgent, false)
	if allowed {
		t.Fatal("after mode change to none, message should be denied even for owner")
	}
}

// ---------------------------------------------------------------------------
// Test 11: Invalid mode rejected
// ---------------------------------------------------------------------------

func TestSetMessageMode_InvalidModeRejected(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)

	agent := smmAgent(t, s, "smm-invalid-mode", projectID, store.MessageModeProject,
		[]string{owner.ID})

	ownerIdent := msgAuthzUserIdentity(owner.ID)
	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "invalid"}, ownerIdent)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid mode, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Test 12: a template's message mode is not set through the template API
// ---------------------------------------------------------------------------

// TestSetMessageMode_TemplateConfigRefused: message_mode is a
// scion-agent.yaml key validated by LoadConfig; the template API refuses a
// config body whatever its mode (ptone/scion#4223).
func TestSetMessageMode_TemplateConfigRefused(t *testing.T) {
	srv, _, _, _, _, _ := smmSetup(t)

	for _, mode := range []string{"direct", "invalid_mode"} {
		t.Run(mode, func(t *testing.T) {
			body := map[string]interface{}{
				"name":   "mode-template-" + mode,
				"config": map[string]interface{}{"messageMode": mode},
			}
			rr := doRequest(t, srv, http.MethodPost, "/api/v1/templates", body)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
			}
			var errResp ErrorResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("decode: %v: %s", err, rr.Body.String())
			}
			if errResp.Error.Code != ErrCodeTemplateConfigInFile {
				t.Errorf("error code = %q, want %q", errResp.Error.Code, ErrCodeTemplateConfigInFile)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Test: No-op returns success without store update
// ---------------------------------------------------------------------------

func TestSetMessageMode_NoOp(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)

	agent := smmAgent(t, s, "smm-noop", projectID, store.MessageModeProject,
		[]string{owner.ID})

	ownerIdent := msgAuthzUserIdentity(owner.ID)
	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "project"}, ownerIdent)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for no-op, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp SetMessageModeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Mode != "project" {
		t.Fatalf("expected mode=project, got %q", resp.Mode)
	}
	if resp.Previous != "project" {
		t.Fatalf("expected previous=project, got %q", resp.Previous)
	}
	if resp.Cascade != nil {
		t.Fatal("expected no cascade result for no-op")
	}
}

// ---------------------------------------------------------------------------
// Test: IsValidMessageMode function
// ---------------------------------------------------------------------------

func TestIsValidMessageMode(t *testing.T) {
	valid := []string{"none", "owner", "direct", "tree", "project", "hub"}
	for _, m := range valid {
		if !store.IsValidMessageMode(m) {
			t.Errorf("expected %q to be valid", m)
		}
	}

	invalid := []string{"", "invalid", "None", "PROJECT", "all", "public", "lineage", "branch"}
	for _, m := range invalid {
		if store.IsValidMessageMode(m) {
			t.Errorf("expected %q to be invalid", m)
		}
	}
}

func TestSetMessageMode_RetiredNamesRejectedWithHint(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	agent := smmAgent(t, s, "smm-retired-hint", projectID, store.MessageModeProject, []string{owner.ID})
	ownerIdent := msgAuthzUserIdentity(owner.ID)

	for old, repl := range map[string]string{"lineage": "owner", "branch": "direct"} {
		t.Run(old, func(t *testing.T) {
			rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: old}, ownerIdent)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for retired mode %q, got %d: %s", old, rr.Code, rr.Body.String())
			}
			body := rr.Body.String()
			if !strings.Contains(body, repl) {
				t.Fatalf("expected error body to hint %q, got: %s", repl, body)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Test: Audit event emitted for single-agent mode change
// ---------------------------------------------------------------------------

func TestSetMessageMode_AuditEmitted(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	ctx := context.Background()

	agent := smmAgent(t, s, "smm-audit", projectID, store.MessageModeProject,
		[]string{owner.ID})

	ownerIdent := msgAuthzUserIdentity(owner.ID)
	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "none"}, ownerIdent)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Allow a brief moment for the async audit write.
	time.Sleep(50 * time.Millisecond)

	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "agent_set_message_mode",
		TargetID:     agent.ID,
		Limit:        10,
	})
	if err != nil {
		t.Fatalf("failed to list audits: %v", err)
	}
	if len(audits) == 0 {
		t.Fatal("expected at least one audit record for set_message_mode")
	}

	latest := audits[0]
	if latest.BeforeSummary != "project" {
		t.Fatalf("expected before=project, got %q", latest.BeforeSummary)
	}
	if latest.AfterSummary != "none" {
		t.Fatalf("expected after=none, got %q", latest.AfterSummary)
	}
}

// ---------------------------------------------------------------------------
// Test: Action routing via API path (integration-style)
// ---------------------------------------------------------------------------

func TestSetMessageMode_APIRouting(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)

	agent := smmAgent(t, s, "smm-routing", projectID, store.MessageModeProject,
		[]string{owner.ID})

	// Test that set_message_mode is recognized as a valid action constant.
	if api.AgentActionSetMessageMode != "set_message_mode" {
		t.Fatalf("expected action constant = 'set_message_mode', got %q", api.AgentActionSetMessageMode)
	}

	// Verify the action is routable — the action is recognized (not 404).
	ownerIdent := msgAuthzUserIdentity(owner.ID)
	rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: "owner"}, ownerIdent)
	if rr.Code == http.StatusNotFound {
		t.Fatal("set_message_mode should be a recognized action, got 404")
	}
}

// ---------------------------------------------------------------------------
// Test: Full-role agent allowed (D7 amendment)
// ---------------------------------------------------------------------------

func TestSetMessageMode_FullRoleAgentAllowed(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)

	// Caller agent with full-role scopes (same project).
	caller := smmAgent(t, s, "smm-full-agent-caller", projectID, store.MessageModeProject,
		[]string{owner.ID})
	callerIdent := msgAuthzAgentIdentity(caller.ID, projectID, caller.Ancestry, ScopesForRole(AgentRoleFull)...)

	// Target agent whose mode will be changed: a child of the caller (an
	// agent changes the mode only of its descendants; a project peer is
	// refused, see TestSetMessageMode_FullRoleAgentPeerDenied).
	target := smmAgent(t, s, "smm-full-agent-target", projectID, store.MessageModeProject,
		[]string{owner.ID, caller.ID})

	rr := smmDoRequest(t, srv, target.ID, SetMessageModeRequest{Mode: "direct"}, callerIdent)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for full-role agent caller, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp SetMessageModeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Mode != "direct" {
		t.Fatalf("expected mode=direct, got %q", resp.Mode)
	}
	if resp.Previous != "project" {
		t.Fatalf("expected previous_mode=project, got %q", resp.Previous)
	}

	// Verify mode is updated in store.
	updated, err := s.GetAgent(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}
	if updated.MessageMode != "direct" {
		t.Fatalf("store should reflect new mode, got %q", updated.MessageMode)
	}
}

// ---------------------------------------------------------------------------
// Test: Baseline-role agent denied (D7 amendment)
// ---------------------------------------------------------------------------

func TestSetMessageMode_BaselineRoleAgentDenied(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)

	target := smmAgent(t, s, "smm-baseline-agent-target", projectID, store.MessageModeProject,
		[]string{owner.ID})

	// Caller agent with baseline-role scopes (does not include ScopeAgentSetMessageMode).
	caller := smmAgent(t, s, "smm-baseline-agent-caller", projectID, store.MessageModeProject,
		[]string{owner.ID})
	callerIdent := msgAuthzAgentIdentity(caller.ID, projectID, caller.Ancestry, ScopesForRole(AgentRoleBaseline)...)

	rr := smmDoRequest(t, srv, target.ID, SetMessageModeRequest{Mode: "none"}, callerIdent)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for baseline-role agent caller, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestSetMessageMode_FullRoleAgentPeerDenied(t *testing.T) {
	srv, s, owner, member, _, projectID := smmSetup(t)

	// The target belongs to another user; the caller is a full-role agent
	// in the same project but not its ancestor.
	target := smmAgent(t, s, "smm-peer-target", projectID, store.MessageModeNone, []string{member.ID})
	caller := smmAgent(t, s, "smm-peer-caller", projectID, store.MessageModeProject, []string{owner.ID})
	callerIdent := msgAuthzAgentIdentity(caller.ID, projectID, caller.Ancestry, ScopesForRole(AgentRoleFull)...)

	rr := smmDoRequest(t, srv, target.ID, SetMessageModeRequest{Mode: "project"}, callerIdent)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for peer agent caller, got %d: %s", rr.Code, rr.Body.String())
	}
	got, err := s.GetAgent(context.Background(), target.ID)
	require_NoError(t, err)
	if got.MessageMode != store.MessageModeNone {
		t.Fatalf("quarantined peer agent should stay in mode %q, got %q", store.MessageModeNone, got.MessageMode)
	}

	// Nor may an agent change its own mode.
	self := smmDoRequest(t, srv, caller.ID, SetMessageModeRequest{Mode: "hub"}, callerIdent)
	if self.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for agent changing its own mode, got %d: %s", self.Code, self.Body.String())
	}

	// A direct descendant of the caller is still allowed.
	child := smmAgent(t, s, "smm-peer-child", projectID, store.MessageModeProject, []string{owner.ID, caller.ID})
	ok := smmDoRequest(t, srv, child.ID, SetMessageModeRequest{Mode: "tree"}, callerIdent)
	if ok.Code != http.StatusOK {
		t.Fatalf("expected 200 for ancestor agent changing child mode, got %d: %s", ok.Code, ok.Body.String())
	}

	// A transitive descendant (grandchild) of the caller is also allowed.
	grandchild := smmAgent(t, s, "smm-peer-grandchild", projectID, store.MessageModeProject, []string{owner.ID, caller.ID, child.ID})
	okGrandchild := smmDoRequest(t, srv, grandchild.ID, SetMessageModeRequest{Mode: "direct"}, callerIdent)
	if okGrandchild.Code != http.StatusOK {
		t.Fatalf("expected 200 for ancestor agent changing grandchild mode, got %d: %s", okGrandchild.Code, okGrandchild.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Test: Agent caller cannot unseal none-mode (quarantined) descendants (D7)
// ---------------------------------------------------------------------------

func TestSetMessageMode_AgentCannotUnsealNoneMode(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	ctx := context.Background()

	caller := smmAgent(t, s, "smm-unseal-caller", projectID, store.MessageModeProject,
		[]string{owner.ID})
	callerIdent := msgAuthzAgentIdentity(caller.ID, projectID, caller.Ancestry, ScopesForRole(AgentRoleFull)...)

	child := smmAgent(t, s, "smm-unseal-child", projectID, store.MessageModeNone,
		[]string{owner.ID, caller.ID})
	grandchild := smmAgent(t, s, "smm-unseal-grandchild", projectID, store.MessageModeNone,
		[]string{owner.ID, caller.ID, child.ID})

	// Direct unseal to any non-none mode must be denied with 403.
	for _, targetMode := range []string{
		store.MessageModeOwner,
		store.MessageModeDirect,
		store.MessageModeTree,
		store.MessageModeProject,
		store.MessageModeHub,
	} {
		t.Run("child_none_to_"+targetMode, func(t *testing.T) {
			rr := smmDoRequest(t, srv, child.ID, SetMessageModeRequest{Mode: targetMode}, callerIdent)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("expected 403 when agent unseals none->%s, got %d: %s", targetMode, rr.Code, rr.Body.String())
			}
			if !strings.Contains(strings.ToLower(rr.Body.String()), "unseal") {
				t.Fatalf("expected error message to mention unseal, got: %s", rr.Body.String())
			}
			got, err := s.GetAgent(ctx, child.ID)
			require_NoError(t, err)
			if got.MessageMode != store.MessageModeNone {
				t.Fatalf("quarantined child must remain in none mode, got %q", got.MessageMode)
			}
		})
	}

	// Transitive descendant (grandchild) unseal is also denied.
	t.Run("grandchild_none_to_project", func(t *testing.T) {
		rr := smmDoRequest(t, srv, grandchild.ID, SetMessageModeRequest{Mode: store.MessageModeProject}, callerIdent)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when agent unseals grandchild, got %d: %s", rr.Code, rr.Body.String())
		}
		got, err := s.GetAgent(ctx, grandchild.ID)
		require_NoError(t, err)
		if got.MessageMode != store.MessageModeNone {
			t.Fatalf("quarantined grandchild must remain in none mode, got %q", got.MessageMode)
		}
	})

	// Dry-run against a quarantined root with a non-none mode is also denied.
	t.Run("dry_run_quarantined_root_denied", func(t *testing.T) {
		rr := smmDoRequestWithQuery(t, srv, child.ID, "dryRun=true", SetMessageModeRequest{
			Mode:    store.MessageModeTree,
			Cascade: true,
		}, callerIdent)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for dry-run unseal of none-mode agent, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	// Setting none -> none remains a harmless no-op.
	t.Run("none_to_none_noop_allowed", func(t *testing.T) {
		rr := smmDoRequest(t, srv, child.ID, SetMessageModeRequest{Mode: store.MessageModeNone}, callerIdent)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for none->none no-op, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp SetMessageModeResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Mode != store.MessageModeNone || resp.Previous != store.MessageModeNone {
			t.Fatalf("expected none->none, got %q->%q", resp.Previous, resp.Mode)
		}
	})
}

// ---------------------------------------------------------------------------
// Test: Agent caller can still quarantine (seal) descendants to none
// ---------------------------------------------------------------------------

func TestSetMessageMode_AgentCanQuarantineToNone(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	ctx := context.Background()

	caller := smmAgent(t, s, "smm-seal-caller", projectID, store.MessageModeProject,
		[]string{owner.ID})
	callerIdent := msgAuthzAgentIdentity(caller.ID, projectID, caller.Ancestry, ScopesForRole(AgentRoleFull)...)

	child := smmAgent(t, s, "smm-seal-child", projectID, store.MessageModeProject,
		[]string{owner.ID, caller.ID})
	grandchild := smmAgent(t, s, "smm-seal-grandchild", projectID, store.MessageModeTree,
		[]string{owner.ID, caller.ID, child.ID})

	// Direct quarantine: project -> none.
	rr := smmDoRequest(t, srv, child.ID, SetMessageModeRequest{Mode: store.MessageModeNone}, callerIdent)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 when agent quarantines child to none, got %d: %s", rr.Code, rr.Body.String())
	}
	gotChild, err := s.GetAgent(ctx, child.ID)
	require_NoError(t, err)
	if gotChild.MessageMode != store.MessageModeNone {
		t.Fatalf("expected child mode=none, got %q", gotChild.MessageMode)
	}

	// Cascade quarantine from an already-none child seals non-none descendants too.
	rr = smmDoRequest(t, srv, child.ID, SetMessageModeRequest{
		Mode:    store.MessageModeNone,
		Cascade: true,
	}, callerIdent)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for cascade quarantine to none, got %d: %s", rr.Code, rr.Body.String())
	}
	gotGrandchild, err := s.GetAgent(ctx, grandchild.ID)
	require_NoError(t, err)
	if gotGrandchild.MessageMode != store.MessageModeNone {
		t.Fatalf("expected grandchild mode=none after cascade seal, got %q", gotGrandchild.MessageMode)
	}
}

// ---------------------------------------------------------------------------
// Test: Agent cascade skips none-mode descendants in both dry-run and live
// ---------------------------------------------------------------------------

func TestSetMessageMode_AgentCascadeSkipsNoneModeDescendants(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	ctx := context.Background()

	// Tree: caller -> root (project) -> {active (project), quarantined (none) -> grandchild (project)}
	caller := smmAgent(t, s, "smm-casc-caller", projectID, store.MessageModeProject,
		[]string{owner.ID})
	callerIdent := msgAuthzAgentIdentity(caller.ID, projectID, caller.Ancestry, ScopesForRole(AgentRoleFull)...)

	root := smmAgent(t, s, "smm-casc-root", projectID, store.MessageModeProject,
		[]string{owner.ID, caller.ID})
	active := smmAgent(t, s, "smm-casc-active", projectID, store.MessageModeProject,
		[]string{owner.ID, caller.ID, root.ID})
	quarantined := smmAgent(t, s, "smm-casc-quarantined", projectID, store.MessageModeNone,
		[]string{owner.ID, caller.ID, root.ID})
	grandchild := smmAgent(t, s, "smm-casc-grandchild", projectID, store.MessageModeProject,
		[]string{owner.ID, caller.ID, root.ID, quarantined.ID})

	type wireDetail struct {
		AgentID     string `json:"agent_id"`
		AgentName   string `json:"agent_name"`
		CurrentMode string `json:"current_mode"`
		NewMode     string `json:"new_mode"`
		Skipped     bool   `json:"skipped"`
		SkipReason  string `json:"skip_reason"`
	}
	type wireResponse struct {
		AgentID  string `json:"agent_id"`
		Mode     string `json:"mode"`
		Previous string `json:"previous_mode"`
		Cascade  *struct {
			Count           int          `json:"count"`
			AgentIDs        []string     `json:"agent_ids"`
			SkippedCount    int          `json:"skipped_count"`
			SkippedAgentIDs []string     `json:"skipped_agent_ids"`
			Details         []wireDetail `json:"details"`
		} `json:"cascade"`
	}

	assertQuarantinedSkipped := func(t *testing.T, resp wireResponse, wantCount int) {
		t.Helper()
		if resp.Cascade == nil {
			t.Fatal("expected cascade result, got nil")
		}
		if resp.Cascade.Count != wantCount {
			t.Fatalf("cascade count = %d, want %d (agent_ids=%v)", resp.Cascade.Count, wantCount, resp.Cascade.AgentIDs)
		}
		for _, id := range resp.Cascade.AgentIDs {
			if id == quarantined.ID {
				t.Fatalf("quarantined agent %s must not be in updated agent_ids", quarantined.ID)
			}
		}
		if resp.Cascade.SkippedCount != 1 {
			t.Fatalf("skipped_count = %d, want 1", resp.Cascade.SkippedCount)
		}
		if len(resp.Cascade.SkippedAgentIDs) != 1 || resp.Cascade.SkippedAgentIDs[0] != quarantined.ID {
			t.Fatalf("skipped_agent_ids = %v, want [%s]", resp.Cascade.SkippedAgentIDs, quarantined.ID)
		}
		var found bool
		for _, d := range resp.Cascade.Details {
			if d.AgentID == quarantined.ID {
				found = true
				if d.CurrentMode != store.MessageModeNone || d.NewMode != store.MessageModeNone {
					t.Fatalf("quarantined detail mode = %s->%s, want none->none", d.CurrentMode, d.NewMode)
				}
				if !d.Skipped {
					t.Fatalf("expected quarantined detail skipped=true")
				}
				if d.SkipReason == "" {
					t.Fatalf("expected non-empty skip_reason for quarantined descendant")
				}
			}
		}
		if !found {
			t.Fatalf("expected quarantined agent %s in cascade details", quarantined.ID)
		}
	}

	// 1. Dry-run preview must report the quarantined descendant as skipped and leave store untouched.
	t.Run("dry_run", func(t *testing.T) {
		rr := smmDoRequestWithQuery(t, srv, root.ID, "dryRun=true", SetMessageModeRequest{
			Mode:    store.MessageModeTree,
			Cascade: true,
		}, callerIdent)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for dry-run cascade, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp wireResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		// Dry-run counts root + active + grandchild = 3; quarantined is skipped.
		assertQuarantinedSkipped(t, resp, 3)

		// Store must be completely unmodified by dry-run.
		for _, check := range []struct {
			id   string
			want string
		}{
			{root.ID, store.MessageModeProject},
			{active.ID, store.MessageModeProject},
			{quarantined.ID, store.MessageModeNone},
			{grandchild.ID, store.MessageModeProject},
		} {
			got, err := s.GetAgent(ctx, check.id)
			require_NoError(t, err)
			if got.MessageMode != check.want {
				t.Fatalf("dry-run modified agent %s: got %q, want %q", check.id, got.MessageMode, check.want)
			}
		}
	})

	// 2. Live cascade updates root, active, and grandchild, but leaves quarantined in none mode.
	t.Run("live", func(t *testing.T) {
		rr := smmDoRequest(t, srv, root.ID, SetMessageModeRequest{
			Mode:    store.MessageModeTree,
			Cascade: true,
		}, callerIdent)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for live cascade, got %d: %s", rr.Code, rr.Body.String())
		}
		var resp wireResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		// Live cascade counts descendants only: active + grandchild = 2; quarantined is skipped.
		assertQuarantinedSkipped(t, resp, 2)

		for _, check := range []struct {
			id   string
			want string
		}{
			{root.ID, store.MessageModeTree},
			{active.ID, store.MessageModeTree},
			{quarantined.ID, store.MessageModeNone},
			{grandchild.ID, store.MessageModeTree},
		} {
			got, err := s.GetAgent(ctx, check.id)
			require_NoError(t, err)
			if got.MessageMode != check.want {
				t.Fatalf("after live cascade, agent %s mode = %q, want %q", check.id, got.MessageMode, check.want)
			}
		}

		// Verify no cascade mutation audit was emitted for the skipped quarantined agent.
		time.Sleep(50 * time.Millisecond)
		audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: "agent_set_message_mode_cascade",
			TargetID:     quarantined.ID,
			Limit:        10,
		})
		require_NoError(t, err)
		if len(audits) != 0 {
			t.Fatalf("expected 0 cascade mutation audits for skipped quarantined agent, got %d", len(audits))
		}
	})
}

// ---------------------------------------------------------------------------
// Test: Human owners (super-admin, project owner, lineage owner) can unseal
// ---------------------------------------------------------------------------

func TestSetMessageMode_HumanOwnersCanUnsealNoneMode(t *testing.T) {
	srv, s, owner, _, admin, projectID := smmSetup(t)
	ctx := context.Background()

	// 1. Super-admin can unseal a none-mode agent.
	t.Run("super_admin", func(t *testing.T) {
		agent := smmAgent(t, s, "smm-unseal-sa", projectID, store.MessageModeNone, []string{owner.ID})
		adminIdent := NewAuthenticatedUser(admin.ID, admin.Email, admin.DisplayName, store.UserRoleAdmin, "api")
		rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: store.MessageModeProject}, adminIdent)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for super-admin unseal, got %d: %s", rr.Code, rr.Body.String())
		}
		got, err := s.GetAgent(ctx, agent.ID)
		require_NoError(t, err)
		if got.MessageMode != store.MessageModeProject {
			t.Fatalf("expected mode=project, got %q", got.MessageMode)
		}
	})

	// 2. Project owner can unseal directly and via cascade.
	t.Run("project_owner_direct_and_cascade", func(t *testing.T) {
		root := smmAgent(t, s, "smm-unseal-po-root", projectID, store.MessageModeNone, []string{owner.ID})
		child := smmAgent(t, s, "smm-unseal-po-child", projectID, store.MessageModeNone, []string{owner.ID, root.ID})
		ownerIdent := msgAuthzUserIdentity(owner.ID)

		rr := smmDoRequest(t, srv, root.ID, SetMessageModeRequest{
			Mode:    store.MessageModeProject,
			Cascade: true,
		}, ownerIdent)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for project owner unseal cascade, got %d: %s", rr.Code, rr.Body.String())
		}
		for _, id := range []string{root.ID, child.ID} {
			got, err := s.GetAgent(ctx, id)
			require_NoError(t, err)
			if got.MessageMode != store.MessageModeProject {
				t.Fatalf("agent %s: expected mode=project after project owner unseal, got %q", id, got.MessageMode)
			}
		}
	})

	// 3. Human lineage owner can unseal a none-mode agent in their lineage.
	t.Run("lineage_owner", func(t *testing.T) {
		lineageUser := &store.User{
			ID:          tid("smm-unseal-lineage"),
			Email:       "smm-unseal-lineage@test.com",
			DisplayName: "SMM Unseal Lineage",
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     time.Now(),
		}
		require_NoError(t, s.CreateUser(ctx, lineageUser))
		ensureHubMembership(ctx, s, lineageUser.ID)
		msgAuthzAddProjectMember(t, s, lineageUser.ID, projectID, "smm-project", store.GroupMemberRoleMember)

		agent := smmAgent(t, s, "smm-unseal-lo-agent", projectID, store.MessageModeNone, []string{lineageUser.ID})
		agent.OwnerID = lineageUser.ID
		require_NoError(t, s.UpdateAgent(ctx, agent))

		lineageIdent := msgAuthzUserIdentity(lineageUser.ID)
		rr := smmDoRequest(t, srv, agent.ID, SetMessageModeRequest{Mode: store.MessageModeDirect}, lineageIdent)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for lineage owner unseal, got %d: %s", rr.Code, rr.Body.String())
		}
		got, err := s.GetAgent(ctx, agent.ID)
		require_NoError(t, err)
		if got.MessageMode != store.MessageModeDirect {
			t.Fatalf("expected mode=direct, got %q", got.MessageMode)
		}
	})
}

type smmStubIdentity struct{ typ string }

func (s smmStubIdentity) ID() string   { return "stub-id" }
func (s smmStubIdentity) Type() string { return s.typ }

func TestSetMessageMode_IsAgentUnsealFailClosed(t *testing.T) {
	humanCases := []struct {
		wantType string
		ident    Identity
	}{
		{"user", NewAuthenticatedUser("u1", "u1@test.com", "U1", store.UserRoleMember, "api")},
		{"dev", NewDevUser(DevUserConfig{})},
		{"federated_user", NewFederatedUserIdentity("https://issuer.example.com", "sub-1", "u2@test.com", "U2", store.UserRoleMember, nil)},
	}
	for _, tc := range humanCases {
		if tc.ident.Type() != tc.wantType {
			t.Fatalf("unexpected identity type %q, want %q", tc.ident.Type(), tc.wantType)
		}
		if isAgentUnseal(tc.ident, store.MessageModeNone, store.MessageModeProject) {
			t.Errorf("expected human identity type %q to be allowed to unseal", tc.ident.Type())
		}
	}

	if !isAgentUnseal(nil, store.MessageModeNone, store.MessageModeProject) {
		t.Errorf("expected nil identity to be denied unseal (fail-closed)")
	}
	for _, deniedType := range []string{"agent", "federated_agent", "broker", "visitor", "unknown", ""} {
		if !isAgentUnseal(smmStubIdentity{typ: deniedType}, store.MessageModeNone, store.MessageModeProject) {
			t.Errorf("expected non-human identity type %q to be denied unseal (fail-closed)", deniedType)
		}
	}
	agentIdent := msgAuthzAgentIdentity("a1", "p1", []string{"u1"}, ScopesForRole(AgentRoleFull)...)
	if !isAgentUnseal(agentIdent, store.MessageModeNone, store.MessageModeProject) {
		t.Errorf("expected agent identity to be denied unseal")
	}
	if isAgentUnseal(agentIdent, store.MessageModeNone, store.MessageModeNone) {
		t.Errorf("expected none->none to be allowed for agent identity")
	}
	if isAgentUnseal(agentIdent, store.MessageModeProject, store.MessageModeNone) {
		t.Errorf("expected project->none (quarantine) to be allowed for agent identity")
	}
}

func TestSetMessageMode_AgentMonotonicCeiling(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	ctx := context.Background()

	mkCaller := func(name, mode string) (*store.Agent, AgentIdentity) {
		t.Helper()
		ag := smmAgent(t, s, name, projectID, mode, []string{owner.ID})
		ag.AppliedConfig = &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)}
		require_NoError(t, s.UpdateAgent(ctx, ag))
		ident := msgAuthzAgentIdentity(ag.ID, projectID, []string{owner.ID}, ScopesForRole(AgentRoleFull)...)
		return ag, ident
	}

	// Escalation denials across pairs: owner->direct/tree/project/hub, direct->tree/project/hub, tree->project/hub, project->hub.
	denyCases := []struct {
		callerMode string
		childStart string
		targetMode string
	}{
		{store.MessageModeOwner, store.MessageModeOwner, store.MessageModeDirect},
		{store.MessageModeOwner, store.MessageModeOwner, store.MessageModeTree},
		{store.MessageModeOwner, store.MessageModeOwner, store.MessageModeProject},
		{store.MessageModeOwner, store.MessageModeOwner, store.MessageModeHub},
		{store.MessageModeDirect, store.MessageModeOwner, store.MessageModeTree},
		{store.MessageModeDirect, store.MessageModeDirect, store.MessageModeProject},
		{store.MessageModeTree, store.MessageModeDirect, store.MessageModeProject},
		{store.MessageModeProject, store.MessageModeTree, store.MessageModeHub},
	}
	for i, tc := range denyCases {
		caller, callerIdent := mkCaller(
			"smm-mono-deny-caller-"+tc.callerMode+"-"+tc.targetMode, tc.callerMode)
		child := smmAgent(t, s,
			"smm-mono-deny-child-"+tc.callerMode+"-"+tc.targetMode,
			projectID, tc.childStart, []string{owner.ID, caller.ID})

		rr := smmDoRequest(t, srv, child.ID, SetMessageModeRequest{Mode: tc.targetMode}, callerIdent)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("case %d (%s -> %s): expected 403, got %d: %s",
				i, tc.callerMode, tc.targetMode, rr.Code, rr.Body.String())
		}
		got, err := s.GetAgent(ctx, child.ID)
		require_NoError(t, err)
		if got.MessageMode != tc.childStart {
			t.Fatalf("case %d: child mode mutated to %q, want %q", i, got.MessageMode, tc.childStart)
		}
	}

	// Same-or-lower grants succeed: project -> project/tree/owner/none, hub -> hub/project/tree.
	allowCases := []struct {
		callerMode string
		childStart string
		targetMode string
	}{
		{store.MessageModeProject, store.MessageModeOwner, store.MessageModeProject},
		{store.MessageModeProject, store.MessageModeOwner, store.MessageModeTree},
		{store.MessageModeProject, store.MessageModeTree, store.MessageModeOwner},
		{store.MessageModeProject, store.MessageModeOwner, store.MessageModeNone},
		{store.MessageModeHub, store.MessageModeOwner, store.MessageModeHub},
		{store.MessageModeHub, store.MessageModeOwner, store.MessageModeProject},
		{store.MessageModeTree, store.MessageModeOwner, store.MessageModeTree},
	}
	for i, tc := range allowCases {
		caller, callerIdent := mkCaller(
			"smm-mono-allow-caller-"+tc.callerMode+"-"+tc.targetMode, tc.callerMode)
		child := smmAgent(t, s,
			"smm-mono-allow-child-"+tc.callerMode+"-"+tc.targetMode,
			projectID, tc.childStart, []string{owner.ID, caller.ID})

		rr := smmDoRequest(t, srv, child.ID, SetMessageModeRequest{Mode: tc.targetMode}, callerIdent)
		if rr.Code != http.StatusOK {
			t.Fatalf("case %d (%s -> %s): expected 200, got %d: %s",
				i, tc.callerMode, tc.targetMode, rr.Code, rr.Body.String())
		}
		got, err := s.GetAgent(ctx, child.ID)
		require_NoError(t, err)
		if got.MessageMode != tc.targetMode {
			t.Fatalf("case %d: child mode = %q, want %q", i, got.MessageMode, tc.targetMode)
		}
	}

	// Live store lookup: lowering caller's stored mode immediately lowers its ceiling.
	liveCaller, liveIdent := mkCaller("smm-mono-live-caller", store.MessageModeProject)
	liveChild := smmAgent(t, s, "smm-mono-live-child", projectID, store.MessageModeOwner, []string{owner.ID, liveCaller.ID})
	liveCaller.MessageMode = store.MessageModeOwner
	require_NoError(t, s.UpdateAgent(ctx, liveCaller))
	rr := smmDoRequest(t, srv, liveChild.ID, SetMessageModeRequest{Mode: store.MessageModeTree}, liveIdent)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after live caller mode downgrade, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestSetMessageMode_CascadeMonotonicCeiling(t *testing.T) {
	srv, s, owner, _, _, projectID := smmSetup(t)
	ctx := context.Background()

	// Owner-mode caller attempts cascade to "tree" via a child that already has
	// "tree" (so root is a no-op) while grandchild has "owner". The generalized
	// cascade guard must skip the grandchild in both dry-run and live execution.
	caller := smmAgent(t, s, "smm-casc-mono-caller", projectID, store.MessageModeOwner, []string{owner.ID})
	caller.AppliedConfig = &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)}
	require_NoError(t, s.UpdateAgent(ctx, caller))
	callerIdent := msgAuthzAgentIdentity(caller.ID, projectID, []string{owner.ID}, ScopesForRole(AgentRoleFull)...)

	child := smmAgent(t, s, "smm-casc-mono-child", projectID, store.MessageModeTree, []string{owner.ID, caller.ID})
	grandchild := smmAgent(t, s, "smm-casc-mono-gc", projectID, store.MessageModeOwner, []string{owner.ID, caller.ID, child.ID})

	// Dry-run preview must report grandchild skipped.
	dryRR := smmDoRequestWithQuery(t, srv, child.ID, "dryRun=true", SetMessageModeRequest{
		Mode:    store.MessageModeTree,
		Cascade: true,
	}, callerIdent)
	if dryRR.Code != http.StatusOK {
		t.Fatalf("dryRun expected 200, got %d: %s", dryRR.Code, dryRR.Body.String())
	}
	var dryResp SetMessageModeResponse
	if err := json.Unmarshal(dryRR.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("unmarshal dryRun response: %v", err)
	}
	if dryResp.Cascade == nil || dryResp.Cascade.SkippedCount != 1 || dryResp.Cascade.Count != 0 {
		t.Fatalf("dryRun cascade = %+v, want count=0 skipped=1", dryResp.Cascade)
	}

	// Live cascade must skip grandchild and leave its mode at "owner".
	liveRR := smmDoRequest(t, srv, child.ID, SetMessageModeRequest{
		Mode:    store.MessageModeTree,
		Cascade: true,
	}, callerIdent)
	if liveRR.Code != http.StatusOK {
		t.Fatalf("live cascade expected 200, got %d: %s", liveRR.Code, liveRR.Body.String())
	}
	var liveResp SetMessageModeResponse
	if err := json.Unmarshal(liveRR.Body.Bytes(), &liveResp); err != nil {
		t.Fatalf("unmarshal live response: %v", err)
	}
	if liveResp.Cascade == nil || liveResp.Cascade.SkippedCount != 1 || liveResp.Cascade.Count != 0 {
		t.Fatalf("live cascade = %+v, want count=0 skipped=1", liveResp.Cascade)
	}
	gotGC, err := s.GetAgent(ctx, grandchild.ID)
	require_NoError(t, err)
	if gotGC.MessageMode != store.MessageModeOwner {
		t.Fatalf("grandchild mode = %q, want %q (unchanged)", gotGC.MessageMode, store.MessageModeOwner)
	}

	// Project-mode caller cascading "tree" updates non-quarantined descendants
	// while still skipping none-mode descendants (#12875 intact).
	projCaller := smmAgent(t, s, "smm-casc-proj-caller", projectID, store.MessageModeProject, []string{owner.ID})
	projCaller.AppliedConfig = &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)}
	require_NoError(t, s.UpdateAgent(ctx, projCaller))
	projIdent := msgAuthzAgentIdentity(projCaller.ID, projectID, []string{owner.ID}, ScopesForRole(AgentRoleFull)...)

	pRoot := smmAgent(t, s, "smm-casc-proj-root", projectID, store.MessageModeOwner, []string{owner.ID, projCaller.ID})
	pChild := smmAgent(t, s, "smm-casc-proj-child", projectID, store.MessageModeDirect, []string{owner.ID, projCaller.ID, pRoot.ID})
	pSealed := smmAgent(t, s, "smm-casc-proj-sealed", projectID, store.MessageModeNone, []string{owner.ID, projCaller.ID, pRoot.ID})

	pRR := smmDoRequest(t, srv, pRoot.ID, SetMessageModeRequest{
		Mode:    store.MessageModeTree,
		Cascade: true,
	}, projIdent)
	if pRR.Code != http.StatusOK {
		t.Fatalf("project caller cascade expected 200, got %d: %s", pRR.Code, pRR.Body.String())
	}
	gotRoot, _ := s.GetAgent(ctx, pRoot.ID)
	gotChild, _ := s.GetAgent(ctx, pChild.ID)
	gotSealed, _ := s.GetAgent(ctx, pSealed.ID)
	if gotRoot.MessageMode != store.MessageModeTree || gotChild.MessageMode != store.MessageModeTree {
		t.Fatalf("root=%q child=%q, want both tree", gotRoot.MessageMode, gotChild.MessageMode)
	}
	if gotSealed.MessageMode != store.MessageModeNone {
		t.Fatalf("sealed descendant unsealed to %q, want none", gotSealed.MessageMode)
	}
}
