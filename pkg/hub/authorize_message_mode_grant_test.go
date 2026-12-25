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
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------------------------------------------------------------------------
// Hub-mode grant guard tests (D2)
// ---------------------------------------------------------------------------

// grantGuardSetup creates a server with a project, owner, and agents for
// testing AuthorizeMessageModeGrant.
func grantGuardSetup(t *testing.T) (*Server, store.Store, string, *store.User) {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("gg-project")

	owner := &store.User{
		ID:          tid("gg-owner"),
		Email:       "gg-owner@test.com",
		DisplayName: "GG Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require_NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	project := &store.Project{
		ID:        projectID,
		Name:      "gg-project",
		Slug:      "gg-project",
		OwnerID:   owner.ID,
		CreatedBy: owner.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require_NoError(t, s.CreateProject(ctx, project))
	srv.seedProjectCreatorMembership(ctx, project)

	return srv, s, projectID, owner
}

func createAgentWithModeAndRole(t *testing.T, s store.Store, projectID, agentID, slug, mode, role string, ancestry []string) *store.Agent {
	t.Helper()
	agent := &store.Agent{
		ID:          agentID,
		Name:        slug,
		Slug:        slug,
		ProjectID:   projectID,
		MessageMode: mode,
		AppliedConfig: &store.AgentAppliedConfig{
			AgentRole: role,
		},
		Ancestry: ancestry,
		Created:  time.Now(),
		Updated:  time.Now(),
	}
	require_NoError(t, s.CreateAgent(context.Background(), agent))
	return agent
}

func TestAuthorizeMessageModeGrant_NonHubMode(t *testing.T) {
	srv, _, projectID, owner := grantGuardSetup(t)
	ctx := context.Background()

	// Human callers retain access to all non-hub modes.
	userIdent := NewAuthenticatedUser(owner.ID, owner.Email, owner.DisplayName, owner.Role, "cli")
	for _, mode := range []string{"none", "owner", "direct", "tree", "project"} {
		decision := srv.AuthorizeMessageModeGrant(ctx, userIdent, projectID, mode)
		if !decision.Allowed {
			t.Errorf("human caller should be allowed non-hub mode %q, got denied: %s", mode, decision.Reason)
		}
	}

	// Nil identity fails closed for all modes, not just hub.
	for _, mode := range store.MessageModes() {
		decision := srv.AuthorizeMessageModeGrant(ctx, nil, projectID, mode)
		if decision.Allowed {
			t.Errorf("nil identity should be denied for mode %q", mode)
		}
	}
}

func TestAuthorizeMessageModeGrant_HumanCallerAllowed(t *testing.T) {
	srv, _, projectID, owner := grantGuardSetup(t)
	ctx := context.Background()

	userIdent := NewAuthenticatedUser(owner.ID, owner.Email, owner.DisplayName, owner.Role, "cli")
	decision := srv.AuthorizeMessageModeGrant(ctx, userIdent, projectID, store.MessageModeHub)
	if !decision.Allowed {
		t.Errorf("human caller should be allowed to grant hub, got denied: %s", decision.Reason)
	}
}

func TestAuthorizeMessageModeGrant_FullHubAgentAllowed(t *testing.T) {
	srv, s, projectID, owner := grantGuardSetup(t)
	ctx := context.Background()

	// Create a full/hub agent.
	callerID := tid("gg-caller-full-hub")
	createAgentWithModeAndRole(t, s, projectID, callerID, "caller-full-hub",
		store.MessageModeHub, string(AgentRoleFull), []string{owner.ID})

	agentIdent := newTestAgentIdentity(callerID, projectID, ScopesForRole(AgentRoleFull))
	decision := srv.AuthorizeMessageModeGrant(ctx, agentIdent, projectID, store.MessageModeHub)
	if !decision.Allowed {
		t.Errorf("full/hub agent should be allowed to grant hub, got denied: %s", decision.Reason)
	}
}

func TestAuthorizeMessageModeGrant_FullProjectAgentDenied(t *testing.T) {
	srv, s, projectID, owner := grantGuardSetup(t)
	ctx := context.Background()

	// Create a full/project agent — should NOT be able to grant hub.
	callerID := tid("gg-caller-full-proj")
	createAgentWithModeAndRole(t, s, projectID, callerID, "caller-full-proj",
		store.MessageModeProject, string(AgentRoleFull), []string{owner.ID})

	agentIdent := newTestAgentIdentity(callerID, projectID, ScopesForRole(AgentRoleFull))
	decision := srv.AuthorizeMessageModeGrant(ctx, agentIdent, projectID, store.MessageModeHub)
	if decision.Allowed {
		t.Error("full/project agent should NOT be able to grant hub mode")
	}
}

func TestAuthorizeMessageModeGrant_HubBaselineAgentDenied(t *testing.T) {
	srv, s, projectID, owner := grantGuardSetup(t)
	ctx := context.Background()

	// Create a baseline/hub agent — should NOT be able to grant hub (not full role).
	callerID := tid("gg-caller-base-hub")
	createAgentWithModeAndRole(t, s, projectID, callerID, "caller-base-hub",
		store.MessageModeHub, string(AgentRoleBaseline), []string{owner.ID})

	agentIdent := newTestAgentIdentity(callerID, projectID, ScopesForRole(AgentRoleBaseline))
	decision := srv.AuthorizeMessageModeGrant(ctx, agentIdent, projectID, store.MessageModeHub)
	if decision.Allowed {
		t.Error("baseline/hub agent should NOT be able to grant hub mode")
	}
}

func TestAuthorizeMessageModeGrant_CrossProjectAgentDenied(t *testing.T) {
	srv, s, projectID, owner := grantGuardSetup(t)
	ctx := context.Background()

	otherProjectID := tid("gg-other-project")

	// Create a full/hub agent in the other project.
	callerID := tid("gg-caller-cross")
	createAgentWithModeAndRole(t, s, projectID, callerID, "caller-cross",
		store.MessageModeHub, string(AgentRoleFull), []string{owner.ID})

	// Agent identity says it's in the other project.
	agentIdent := newTestAgentIdentity(callerID, otherProjectID, ScopesForRole(AgentRoleFull))
	decision := srv.AuthorizeMessageModeGrant(ctx, agentIdent, projectID, store.MessageModeHub)
	if decision.Allowed {
		t.Error("agent in different project should NOT be able to grant hub mode")
	}
}

func TestAuthorizeMessageModeGrant_MissingCallerRecordDenied(t *testing.T) {
	srv, _, projectID, _ := grantGuardSetup(t)
	ctx := context.Background()

	// Agent identity with an ID that doesn't exist in the store.
	agentIdent := newTestAgentIdentity(tid("gg-nonexistent"), projectID, ScopesForRole(AgentRoleFull))
	decision := srv.AuthorizeMessageModeGrant(ctx, agentIdent, projectID, store.MessageModeHub)
	if decision.Allowed {
		t.Error("agent with missing record should be denied (fail closed)")
	}
}

func TestAuthorizeMessageModeGrant_NoIdentityDenied(t *testing.T) {
	srv, _, projectID, _ := grantGuardSetup(t)
	ctx := context.Background()

	decision := srv.AuthorizeMessageModeGrant(ctx, nil, projectID, store.MessageModeHub)
	if decision.Allowed {
		t.Error("nil identity should be denied")
	}
}

func TestIsModeIncrease(t *testing.T) {
	tests := []struct {
		current  string
		resolved string
		want     bool
	}{
		// Same mode is NOT an increase.
		{store.MessageModeHub, store.MessageModeHub, false},
		{store.MessageModeProject, store.MessageModeProject, false},
		{store.MessageModeOwner, store.MessageModeOwner, false},
		// Narrowing is NOT an increase.
		{store.MessageModeHub, store.MessageModeProject, false},
		{store.MessageModeProject, store.MessageModeTree, false},
		{store.MessageModeTree, store.MessageModeDirect, false},
		{store.MessageModeDirect, store.MessageModeOwner, false},
		{store.MessageModeOwner, store.MessageModeNone, false},
		// Widening IS an increase.
		{store.MessageModeNone, store.MessageModeOwner, true},
		{store.MessageModeOwner, store.MessageModeDirect, true},
		{store.MessageModeDirect, store.MessageModeTree, true},
		{store.MessageModeTree, store.MessageModeProject, true},
		{store.MessageModeProject, store.MessageModeHub, true},
		{store.MessageModeDirect, store.MessageModeHub, true},
		{store.MessageModeNone, store.MessageModeHub, true},
	}
	for _, tt := range tests {
		got := isModeIncrease(tt.current, tt.resolved)
		if got != tt.want {
			t.Errorf("isModeIncrease(%q, %q) = %v, want %v", tt.current, tt.resolved, got, tt.want)
		}
	}
}

func TestAuthorizeMessageModeGrant_MonotonicCeiling(t *testing.T) {
	srv, s, projectID, owner := grantGuardSetup(t)
	ctx := context.Background()

	modes := store.MessageModes()
	for i, callerMode := range modes {
		callerID := tid("gg-mono-" + callerMode)
		createAgentWithModeAndRole(t, s, projectID, callerID, "mono-"+callerMode,
			callerMode, string(AgentRoleFull), []string{owner.ID})
		agentIdent := newTestAgentIdentity(callerID, projectID, ScopesForRole(AgentRoleFull))

		for j, targetMode := range modes {
			decision := srv.AuthorizeMessageModeGrant(ctx, agentIdent, projectID, targetMode)
			wantAllowed := j <= i
			if decision.Allowed != wantAllowed {
				t.Errorf("caller=%q target=%q: allowed=%v, want %v (reason=%q)",
					callerMode, targetMode, decision.Allowed, wantAllowed, decision.Reason)
			}
		}
	}
}

func TestAgentCreate_MessageModeCeiling_HTTP(t *testing.T) {
	f := bypassAgentsSetup(t)
	markEdgeBackfillComplete(t, f.store)
	grantFixtureRole(t, f, f.owner.ID, store.ProjectRoleMember)
	ctx := context.Background()

	// Create templates with explicit message modes (project, direct, and unset).
	createTmpl := func(slug, mode string) {
		t.Helper()
		require_NoError(t, f.store.CreateTemplate(ctx, &store.Template{
			ID:          tid("mm-tmpl-" + slug),
			Name:        slug,
			Slug:        slug,
			Harness:     "claude",
			ContentHash: "deadbeef",
			Scope:       store.TemplateScopeGlobal,
			Status:      store.TemplateStatusActive,
			AgentConfig: &api.ScionConfig{MessageMode: mode},
		}))
	}
	createTmpl("tmpl-project", store.MessageModeProject)
	createTmpl("tmpl-direct", store.MessageModeDirect)
	createTmpl("tmpl-unset", "")

	// Constrained full-role parent agent with mode = "owner".
	ownerParent := createFixtureAgent(t, f, "mm-parent-owner", []string{f.owner.ID}, AgentRoleFull)
	ownerParent.MessageMode = store.MessageModeOwner
	require_NoError(t, f.store.UpdateAgent(ctx, ownerParent))
	addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, ownerParent.ID, f.proj.ID)

	// Constrained full-role parent agent with mode = "tree".
	treeParent := createFixtureAgent(t, f, "mm-parent-tree", []string{f.owner.ID}, AgentRoleFull)
	treeParent.MessageMode = store.MessageModeTree
	require_NoError(t, f.store.UpdateAgent(ctx, treeParent))
	addProjectEdge(t, f.store, store.DelegationPrincipalUser, f.owner.ID, treeParent.ID, f.proj.ID)

	t.Run("default unset clamps to parent mode", func(t *testing.T) {
		rec := createAsAgent(t, f, ownerParent.ID, CreateAgentRequest{
			Name:          "child-default-owner",
			Template:      "tmpl-unset",
			ProvisionOnly: true,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
		}
		child, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "child-default-owner")
		require_NoError(t, err)
		if child.MessageMode != store.MessageModeOwner {
			t.Fatalf("child.MessageMode = %q, want %q", child.MessageMode, store.MessageModeOwner)
		}
	})

	t.Run("explicit mode above parent refused 403", func(t *testing.T) {
		for _, highMode := range []string{store.MessageModeDirect, store.MessageModeTree, store.MessageModeProject, store.MessageModeHub} {
			name := "child-explicit-" + highMode
			rec := createAsAgent(t, f, ownerParent.ID, CreateAgentRequest{
				Name:          name,
				MessageMode:   highMode,
				ProvisionOnly: true,
			})
			if rec.Code != http.StatusForbidden {
				t.Fatalf("mode %q: expected 403, got %d: %s", highMode, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "Cannot grant "+highMode+" message mode") {
				t.Fatalf("mode %q: expected mode-ceiling denial, got: %s", highMode, rec.Body.String())
			}
			if _, err := f.store.GetAgentBySlug(ctx, f.proj.ID, name); err != store.ErrNotFound {
				t.Fatalf("mode %q: expected no agent persisted, got err=%v", highMode, err)
			}
		}
	})

	t.Run("template mode above parent refused 403", func(t *testing.T) {
		rec := createAsAgent(t, f, ownerParent.ID, CreateAgentRequest{
			Name:          "child-tmpl-high",
			Template:      "tmpl-project",
			ProvisionOnly: true,
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for template mode > parent mode, got %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "Cannot grant project message mode") {
			t.Fatalf("expected mode-ceiling denial for template mode, got: %s", rec.Body.String())
		}
		if _, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "child-tmpl-high"); err != store.ErrNotFound {
			t.Fatalf("expected no agent persisted, got err=%v", err)
		}
	})

	t.Run("template mode at or below parent succeeds", func(t *testing.T) {
		rec := createAsAgent(t, f, treeParent.ID, CreateAgentRequest{
			Name:          "child-tmpl-direct",
			Template:      "tmpl-direct",
			ProvisionOnly: true,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201 for template mode <= parent mode, got %d: %s", rec.Code, rec.Body.String())
		}
		child, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "child-tmpl-direct")
		require_NoError(t, err)
		if child.MessageMode != store.MessageModeDirect {
			t.Fatalf("child.MessageMode = %q, want %q", child.MessageMode, store.MessageModeDirect)
		}
	})

	t.Run("explicit mode at or below parent overrides high template", func(t *testing.T) {
		rec := createAsAgent(t, f, ownerParent.ID, CreateAgentRequest{
			Name:          "child-explicit-override",
			Template:      "tmpl-project",
			MessageMode:   store.MessageModeNone,
			ProvisionOnly: true,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
		}
		child, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "child-explicit-override")
		require_NoError(t, err)
		if child.MessageMode != store.MessageModeNone {
			t.Fatalf("child.MessageMode = %q, want %q", child.MessageMode, store.MessageModeNone)
		}
	})
}

// ---------------------------------------------------------------------------
// grantGuardAgentIdentity is a minimal AgentIdentity implementation for
// grant guard unit tests, with scope and ancestry support.
// ---------------------------------------------------------------------------
