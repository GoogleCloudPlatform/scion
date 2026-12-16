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
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("failed to marshal request: %v", err)
	}

	httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/set_message_mode", bytes.NewReader(body))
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

	check := &store.Agent{ID: tid("smm-check"), Name: "smm-check", Slug: "smm-check", ProjectID: projectID,
		MessageMode: store.MessageModeOwner, Ancestry: []string{owner.ID, root.ID},
		AppliedConfig: &store.AgentAppliedConfig{DockerCheck: true}}
	require_NoError(t, s.CreateAgent(t.Context(), check))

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

	unchanged, err := s.GetAgent(ctx, check.ID)
	require_NoError(t, err)
	if unchanged.MessageMode != store.MessageModeOwner {
		t.Fatal("cascade edited a Docker check")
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
