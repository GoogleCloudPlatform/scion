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
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPopulateAgentConfig_RelativeWorkspacePreserved(t *testing.T) {
	// Set up a temp HOME so the hub-managed workspace path can resolve.
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	slug := "test-project"
	globalDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(filepath.Join(globalDir, "projects", slug), 0755))

	srv, _ := testServer(t)

	project := &store.Project{
		ID:   tid("project-rel-ws"),
		Name: "Test Project",
		Slug: slug,
		// No GitRemote — hub-managed project
	}

	t.Run("relative workspace preserved", func(t *testing.T) {
		agent := &store.Agent{
			ID: tid("agent-rel"),
			AppliedConfig: &store.AgentAppliedConfig{
				Workspace: "packages/web",
			},
		}

		require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, nil))

		assert.Equal(t, "packages/web", agent.AppliedConfig.Workspace,
			"relative workspace should not be overwritten by hub-managed path")
	})

	t.Run("absolute workspace preserved", func(t *testing.T) {
		agent := &store.Agent{
			ID: tid("agent-abs"),
			AppliedConfig: &store.AgentAppliedConfig{
				Workspace: "/absolute/path",
			},
		}

		require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, nil))

		assert.Equal(t, "/absolute/path", agent.AppliedConfig.Workspace,
			"absolute workspace should be preserved as user override")
	})

	t.Run("empty workspace overwritten", func(t *testing.T) {
		agent := &store.Agent{
			ID: tid("agent-empty"),
			AppliedConfig: &store.AgentAppliedConfig{
				Workspace: "",
			},
		}

		require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, nil))

		expectedPath, err := localProjectPath(slug)
		require.NoError(t, err)
		assert.Equal(t, expectedPath, agent.AppliedConfig.Workspace,
			"empty workspace should be overwritten with hub-managed path")
	})
}

// =============================================================================
// mergeInjectedSkills integration tests
// =============================================================================

func TestMergeInjectedSkills_ProjectScope(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   tid("merge-proj-1"),
		Name: "Merge Test Project",
		Slug: "merge-test-project-1",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	require.NoError(t, s.AddSkillInjection(ctx, &store.SkillInjection{
		Scope:    store.SkillInjectionScopeProject,
		ScopeID:  project.ID,
		SkillURI: "scion://team-tool@1.0",
	}))

	agent := &store.Agent{
		ID:            tid("merge-agent-proj"),
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	srv.mergeInjectedSkills(ctx, agent, project)

	require.NotNil(t, agent.AppliedConfig.InlineConfig)
	assert.Contains(t, extractSkillURIs(agent.AppliedConfig.InlineConfig.Skills), "scion://team-tool@1.0")
}

func TestMergeInjectedSkills_UserScope(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	userID := tid("merge-user-1")
	require.NoError(t, s.AddSkillInjection(ctx, &store.SkillInjection{
		Scope:    store.SkillInjectionScopeUser,
		ScopeID:  userID,
		SkillURI: "scion://personal-tool@2.0",
	}))

	agent := &store.Agent{
		ID:            tid("merge-agent-user"),
		OwnerID:       userID,
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	srv.mergeInjectedSkills(ctx, agent, nil)

	require.NotNil(t, agent.AppliedConfig.InlineConfig)
	assert.Contains(t, extractSkillURIs(agent.AppliedConfig.InlineConfig.Skills), "scion://personal-tool@2.0")
}

func TestMergeInjectedSkills_HubScope(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	setting := api.HubSkillInjectionSetting{
		System:      []api.SkillReference{{URI: "scion://system-skill@1.0"}},
		UserDefined: []api.SkillReference{{URI: "scion://hub-tool@3.0"}},
	}
	raw, err := json.Marshal(setting)
	require.NoError(t, err)
	_, err = s.UpsertHubSetting(ctx, "injected_skills", raw, "test", -1, "seeded")
	require.NoError(t, err)

	agent := &store.Agent{
		ID:            tid("merge-agent-hub"),
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	srv.mergeInjectedSkills(ctx, agent, nil)

	require.NotNil(t, agent.AppliedConfig.InlineConfig)
	uris := extractSkillURIs(agent.AppliedConfig.InlineConfig.Skills)
	assert.Contains(t, uris, "scion://system-skill@1.0")
	assert.Contains(t, uris, "scion://hub-tool@3.0")
}

// TestMergeInjectedSkills_VersionConflict verifies that when the same base URI
// appears at two scopes with different version pins, the more-specific scope wins.
// Per the design (template > project > user > hub), project beats hub.
func TestMergeInjectedSkills_VersionConflict(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Hub declares version @1.0.
	setting := api.HubSkillInjectionSetting{
		UserDefined: []api.SkillReference{{URI: "scion://shared-tool@1.0"}},
	}
	raw, err := json.Marshal(setting)
	require.NoError(t, err)
	_, err = s.UpsertHubSetting(ctx, "injected_skills", raw, "test", -1, "managed")
	require.NoError(t, err)

	project := &store.Project{
		ID:   tid("merge-proj-conflict"),
		Name: "Conflict Test",
		Slug: "conflict-test-project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Project declares version @2.0 — higher specificity, must win.
	require.NoError(t, s.AddSkillInjection(ctx, &store.SkillInjection{
		Scope:    store.SkillInjectionScopeProject,
		ScopeID:  project.ID,
		SkillURI: "scion://shared-tool@2.0",
	}))

	agent := &store.Agent{
		ID:            tid("merge-agent-conflict"),
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	srv.mergeInjectedSkills(ctx, agent, project)

	require.NotNil(t, agent.AppliedConfig.InlineConfig)
	uris := extractSkillURIs(agent.AppliedConfig.InlineConfig.Skills)
	assert.Contains(t, uris, "scion://shared-tool@2.0", "project version must win")
	assert.NotContains(t, uris, "scion://shared-tool@1.0", "hub version must be superseded")
}

func TestMergeInjectedSkills_TemplateSkillsPreservedAndMerged(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   tid("merge-proj-tmpl"),
		Name: "Template Skills Project",
		Slug: "template-skills-project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	require.NoError(t, s.AddSkillInjection(ctx, &store.SkillInjection{
		Scope:    store.SkillInjectionScopeProject,
		ScopeID:  project.ID,
		SkillURI: "scion://injected-skill@1.0",
	}))

	agent := &store.Agent{
		ID: tid("merge-agent-tmpl"),
		AppliedConfig: &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				Skills: []api.SkillReference{
					{URI: "scion://template-skill@3.0"},
				},
			},
		},
	}

	srv.mergeInjectedSkills(ctx, agent, project)

	uris := extractSkillURIs(agent.AppliedConfig.InlineConfig.Skills)
	assert.Contains(t, uris, "scion://injected-skill@1.0", "injected skill must appear")
	assert.Contains(t, uris, "scion://template-skill@3.0", "template skill must be preserved")
}

// TestMergeInjectedSkills_TemplateWinsVersionConflict verifies that when the
// same base URI appears at both project and template scope, the template wins.
func TestMergeInjectedSkills_TemplateWinsVersionConflict(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   tid("merge-proj-tmpl-conflict"),
		Name: "Template Conflict Project",
		Slug: "template-conflict-project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	require.NoError(t, s.AddSkillInjection(ctx, &store.SkillInjection{
		Scope:    store.SkillInjectionScopeProject,
		ScopeID:  project.ID,
		SkillURI: "scion://shared-skill@1.0",
	}))

	agent := &store.Agent{
		ID: tid("merge-agent-tmpl-conflict"),
		AppliedConfig: &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				Skills: []api.SkillReference{
					{URI: "scion://shared-skill@5.0"}, // template pins higher version
				},
			},
		},
	}

	srv.mergeInjectedSkills(ctx, agent, project)

	uris := extractSkillURIs(agent.AppliedConfig.InlineConfig.Skills)
	assert.Contains(t, uris, "scion://shared-skill@5.0", "template version must win")
	assert.NotContains(t, uris, "scion://shared-skill@1.0", "project version must be superseded")
}

// =============================================================================
// mergeInjectedSkills progeny resolution tests
// =============================================================================

// TestMergeInjectedSkills_ProgenySkillResolution verifies that progeny agents
// (agents with ancestry) receive user-scoped skill injections marked
// AllowProgeny=true from their ancestor chain.
func TestMergeInjectedSkills_ProgenySkillResolution(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	ancestorID := tid("merge-ancestor-1")
	childID := tid("merge-child-1")

	// Add a user-scoped skill with AllowProgeny=true for the ancestor.
	require.NoError(t, s.AddSkillInjection(ctx, &store.SkillInjection{
		Scope:        store.SkillInjectionScopeUser,
		ScopeID:      ancestorID,
		SkillURI:     "scion://inherited-tool@1.0",
		AllowProgeny: true,
		CreatedBy:    ancestorID,
	}))

	// Add a skill WITHOUT AllowProgeny (should NOT be inherited).
	require.NoError(t, s.AddSkillInjection(ctx, &store.SkillInjection{
		Scope:        store.SkillInjectionScopeUser,
		ScopeID:      ancestorID,
		SkillURI:     "scion://private-tool@1.0",
		AllowProgeny: false,
		CreatedBy:    ancestorID,
	}))

	// Create a progeny agent (has ancestry including the ancestor).
	agent := &store.Agent{
		ID:            childID,
		OwnerID:       childID, // Different from ancestor
		Ancestry:      []string{childID, ancestorID},
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	srv.mergeInjectedSkills(ctx, agent, nil)

	require.NotNil(t, agent.AppliedConfig.InlineConfig)
	uris := extractSkillURIs(agent.AppliedConfig.InlineConfig.Skills)
	assert.Contains(t, uris, "scion://inherited-tool@1.0",
		"progeny agent must receive AllowProgeny=true skills from ancestors")
	assert.NotContains(t, uris, "scion://private-tool@1.0",
		"progeny agent must not receive AllowProgeny=false skills")
}

// TestMergeInjectedSkills_NoProgenyForDirectOwner verifies that ancestry-based
// resolution does not fire when the agent has no ancestry (single-element or nil).
func TestMergeInjectedSkills_NoProgenyForDirectOwner(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	userID := tid("merge-direct-owner")

	// Add a user-scoped skill with AllowProgeny=true.
	require.NoError(t, s.AddSkillInjection(ctx, &store.SkillInjection{
		Scope:        store.SkillInjectionScopeUser,
		ScopeID:      userID,
		SkillURI:     "scion://owner-tool@1.0",
		AllowProgeny: true,
		CreatedBy:    userID,
	}))

	// Agent with no ancestry — skill is fetched directly via OwnerID, not via progeny.
	agent := &store.Agent{
		ID:            tid("merge-agent-direct"),
		OwnerID:       userID,
		Ancestry:      []string{userID}, // Single element = direct owner
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	srv.mergeInjectedSkills(ctx, agent, nil)

	require.NotNil(t, agent.AppliedConfig.InlineConfig)
	uris := extractSkillURIs(agent.AppliedConfig.InlineConfig.Skills)
	assert.Contains(t, uris, "scion://owner-tool@1.0",
		"direct owner's skills must be included via user scope")
}

// TestMergeInjectedSkills_ProgenyDeduplication verifies that progeny skills
// don't create duplicates when the same skill URI is already in the user refs.
func TestMergeInjectedSkills_ProgenyDeduplication(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	ancestorID := tid("merge-ancestor-dedup")
	childID := tid("merge-child-dedup")

	// Ancestor has the skill.
	require.NoError(t, s.AddSkillInjection(ctx, &store.SkillInjection{
		Scope:        store.SkillInjectionScopeUser,
		ScopeID:      ancestorID,
		SkillURI:     "scion://shared-skill@1.0",
		AllowProgeny: true,
		CreatedBy:    ancestorID,
	}))

	// Child also has the same skill (direct owner scope).
	require.NoError(t, s.AddSkillInjection(ctx, &store.SkillInjection{
		Scope:        store.SkillInjectionScopeUser,
		ScopeID:      childID,
		SkillURI:     "scion://shared-skill@1.0",
		AllowProgeny: false,
		CreatedBy:    childID,
	}))

	agent := &store.Agent{
		ID:            tid("merge-agent-dedup"),
		OwnerID:       childID,
		Ancestry:      []string{childID, ancestorID},
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	srv.mergeInjectedSkills(ctx, agent, nil)

	require.NotNil(t, agent.AppliedConfig.InlineConfig)
	// Count how many times the base URI appears — should be exactly 1.
	count := 0
	for _, ref := range agent.AppliedConfig.InlineConfig.Skills {
		if api.SkillBaseURI(ref.URI) == "scion://shared-skill" {
			count++
		}
	}
	assert.Equal(t, 1, count, "duplicate base URI must be deduplicated")
}

// =============================================================================
// mergeSkillRefs unit tests
// =============================================================================

func TestMergeSkillRefs_PrecedenceOrder(t *testing.T) {
	hub := []api.SkillReference{{URI: "scion://shared-skill@1.0"}}
	user := []api.SkillReference{{URI: "scion://shared-skill@2.0"}}
	project := []api.SkillReference{{URI: "scion://shared-skill@3.0"}}
	template := []api.SkillReference{{URI: "scion://shared-skill@4.0"}}

	result := mergeSkillRefs(hub, user, project, template)

	require.Len(t, result, 1)
	assert.Equal(t, "scion://shared-skill@4.0", result[0].URI, "template (highest precedence) should win")
}

func TestMergeSkillRefs_ProjectBeatsHub(t *testing.T) {
	hub := []api.SkillReference{{URI: "scion://shared-skill@1.0"}}
	project := []api.SkillReference{{URI: "scion://shared-skill@9.0"}}

	result := mergeSkillRefs(hub, nil, project)

	require.Len(t, result, 1)
	assert.Equal(t, "scion://shared-skill@9.0", result[0].URI, "project should win over hub")
}

func TestMergeSkillRefs_EmptyScopes_NoPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		result := mergeSkillRefs(nil, nil, nil, nil)
		assert.Empty(t, result)
	})
}

func TestMergeSkillRefs_UniqueURIsAreUnioned(t *testing.T) {
	hub := []api.SkillReference{{URI: "scion://hub-skill@1.0"}}
	project := []api.SkillReference{{URI: "scion://project-skill@1.0"}}
	template := []api.SkillReference{{URI: "scion://template-skill@1.0"}}

	result := mergeSkillRefs(hub, nil, project, template)

	uris := extractSkillURIs(result)
	assert.Contains(t, uris, "scion://hub-skill@1.0")
	assert.Contains(t, uris, "scion://project-skill@1.0")
	assert.Contains(t, uris, "scion://template-skill@1.0")
	assert.Len(t, result, 3)
}

func TestMergeSkillRefs_DuplicateWithinScopeDeduped(t *testing.T) {
	refs := []api.SkillReference{
		{URI: "scion://my-skill@1.0"},
		{URI: "scion://my-skill@1.0"},
	}

	result := mergeSkillRefs(refs)

	assert.Len(t, result, 1)
	assert.Equal(t, "scion://my-skill@1.0", result[0].URI)
}

func TestMergeSkillRefs_VersionConflictWarnAndWin(t *testing.T) {
	// Same base URI at two different scopes — higher-index scope wins.
	low := []api.SkillReference{{URI: "scion://tool@1.0"}}
	high := []api.SkillReference{{URI: "scion://tool@2.0"}}

	// No panic, correct winner.
	result := mergeSkillRefs(low, high)

	require.Len(t, result, 1)
	assert.Equal(t, "scion://tool@2.0", result[0].URI, "higher-precedence scope must win")
}

// =============================================================================
// api.SkillBaseURI keying in the hub
// =============================================================================

// TestMergeSkillRefs_KeysLikeBroker checks that the hub keys skill URIs with
// userinfo or a query by the same rule as the runtime broker (ptone/scion#4179):
// an "@" outside the last path segment is not a version specifier.
func TestMergeSkillRefs_KeysLikeBroker(t *testing.T) {
	// Two different skills on the same host with userinfo stay separate.
	result := mergeSkillRefs(
		[]api.SkillReference{{URI: "skill://u@host/a"}},
		[]api.SkillReference{{URI: "skill://u@host/b"}},
	)
	require.Len(t, result, 2, "skills behind the same userinfo must not share a key")

	// Two versions of one skill whose query holds an "@" collapse to one entry,
	// and the higher-precedence version wins.
	result = mergeSkillRefs(
		[]api.SkillReference{{URI: "gh://o/r/s@v1?token=a@b"}},
		[]api.SkillReference{{URI: "gh://o/r/s@v2?token=a@b"}},
	)
	require.Len(t, result, 1, "versions of one skill must share a key despite '@' in the query")
	assert.Equal(t, "gh://o/r/s@v2?token=a@b", result[0].URI)
}

// =============================================================================
// Helpers
// =============================================================================

// extractSkillURIs returns the URI strings from a SkillReference slice.
func extractSkillURIs(refs []api.SkillReference) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, r.URI)
	}
	return out
}

// =============================================================================
// Pre-start hook stamping — project hook, hub fallback, neither
// =============================================================================

// setupPreStartHookStampingTest returns a server, store, and a persisted
// project for pre-start hook stamping assertions.
func setupPreStartHookStampingTest(t *testing.T) (*Server, store.Store, *store.Project) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())

	srv, s := testServer(t)
	project := &store.Project{
		ID:      tid("psh-stamp-" + t.Name()),
		Name:    "PSH Stamping Project",
		Slug:    "psh-stamp-" + strings.ToLower(t.Name()),
		OwnerID: "dev@localhost",
	}
	require.NoError(t, s.CreateProject(t.Context(), project))
	return srv, s, project
}

// newStampingAgent returns an agent with a fixed workspace so that
// populateAgentConfig does not depend on hub-managed path resolution.
func newStampingAgent() *store.Agent {
	return &store.Agent{
		ID: "agent-psh-stamp",
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: "/tmp/workspace",
		},
	}
}

// The hub hook is the fallback when the project has no active hook.
func TestPopulateAgentConfig_PreStartHook_HubFallback(t *testing.T) {
	srv, s, project := setupPreStartHookStampingTest(t)

	hubHook, err := s.CreateHubPreStartHook(t.Context(), &store.ProjectPreStartHook{
		Scope:  store.PreStartHookScopeHub,
		Name:   "Hub baseline",
		Slug:   "hub-baseline",
		Script: "#!/bin/sh\necho hub\n",
	})
	require.NoError(t, err)

	agent := newStampingAgent()
	require.NoError(t, srv.populateAgentConfig(t.Context(), agent, project, nil))

	assert.Equal(t, hubHook.ID, agent.AppliedConfig.ProjectPreStartHookID)
	assert.Equal(t, "#!/bin/sh\necho hub\n", agent.AppliedConfig.ProjectPreStartHookScript)
}

// A project hook overrides the hub hook entirely — only one hook ever runs.
func TestPopulateAgentConfig_PreStartHook_ProjectOverridesHub(t *testing.T) {
	srv, s, project := setupPreStartHookStampingTest(t)

	_, err := s.CreateHubPreStartHook(t.Context(), &store.ProjectPreStartHook{
		Scope:  store.PreStartHookScopeHub,
		Name:   "Hub baseline",
		Slug:   "hub-baseline",
		Script: "#!/bin/sh\necho hub\n",
	})
	require.NoError(t, err)

	projectHook, err := s.CreateProjectPreStartHook(t.Context(), &store.ProjectPreStartHook{
		ProjectID: project.ID,
		Name:      "Project hook",
		Slug:      "project-hook",
		Script:    "#!/bin/sh\necho project\n",
	})
	require.NoError(t, err)

	agent := newStampingAgent()
	require.NoError(t, srv.populateAgentConfig(t.Context(), agent, project, nil))

	assert.Equal(t, projectHook.ID, agent.AppliedConfig.ProjectPreStartHookID)
	assert.Equal(t, "#!/bin/sh\necho project\n", agent.AppliedConfig.ProjectPreStartHookScript)
	assert.NotContains(t, agent.AppliedConfig.ProjectPreStartHookScript, "echo hub")
}

// Only a project hook exists — unchanged v1 behaviour.
func TestPopulateAgentConfig_PreStartHook_ProjectOnly(t *testing.T) {
	srv, s, project := setupPreStartHookStampingTest(t)

	projectHook, err := s.CreateProjectPreStartHook(t.Context(), &store.ProjectPreStartHook{
		ProjectID: project.ID,
		Name:      "Project hook",
		Slug:      "project-hook",
		Script:    "#!/bin/sh\necho project\n",
	})
	require.NoError(t, err)

	agent := newStampingAgent()
	require.NoError(t, srv.populateAgentConfig(t.Context(), agent, project, nil))

	assert.Equal(t, projectHook.ID, agent.AppliedConfig.ProjectPreStartHookID)
	assert.Equal(t, "#!/bin/sh\necho project\n", agent.AppliedConfig.ProjectPreStartHookScript)
}

// Regression: no hooks at any scope means nothing is staged.
func TestPopulateAgentConfig_PreStartHook_NoneStagesNothing(t *testing.T) {
	srv, _, project := setupPreStartHookStampingTest(t)

	agent := newStampingAgent()
	require.NoError(t, srv.populateAgentConfig(t.Context(), agent, project, nil))

	assert.Empty(t, agent.AppliedConfig.ProjectPreStartHookID)
	assert.Empty(t, agent.AppliedConfig.ProjectPreStartHookScript)
}

// An archived project hook must not shadow the active hub hook.
func TestPopulateAgentConfig_PreStartHook_ArchivedProjectHookFallsBackToHub(t *testing.T) {
	srv, s, project := setupPreStartHookStampingTest(t)

	projectHook, err := s.CreateProjectPreStartHook(t.Context(), &store.ProjectPreStartHook{
		ProjectID: project.ID,
		Name:      "Project hook",
		Slug:      "project-hook",
		Script:    "#!/bin/sh\necho project\n",
	})
	require.NoError(t, err)

	hubHook, err := s.CreateHubPreStartHook(t.Context(), &store.ProjectPreStartHook{
		Scope:  store.PreStartHookScopeHub,
		Name:   "Hub baseline",
		Slug:   "hub-baseline",
		Script: "#!/bin/sh\necho hub\n",
	})
	require.NoError(t, err)

	// Deleting the only project hook leaves the project with no active hook.
	require.NoError(t, s.DeleteProjectPreStartHook(t.Context(), projectHook.ID, project.ID))

	agent := newStampingAgent()
	require.NoError(t, srv.populateAgentConfig(t.Context(), agent, project, nil))

	assert.Equal(t, hubHook.ID, agent.AppliedConfig.ProjectPreStartHookID)
	assert.Equal(t, "#!/bin/sh\necho hub\n", agent.AppliedConfig.ProjectPreStartHookScript)
}

// failingProjectHookStore wraps a store and makes the project-scoped active
// hook lookup fail with a non-ErrNotFound error, simulating a DB blip or a
// duplicate-row `.Only()` failure.
type failingProjectHookStore struct {
	store.Store
	err error
}

func (f *failingProjectHookStore) GetActiveProjectPreStartHook(context.Context, string) (*store.ProjectPreStartHook, error) {
	return nil, f.err
}

// A project hook lookup that fails for a reason other than "not found" is
// ambiguous — the project may have an override we simply could not read. In
// that case nothing is staged; falling back to the hub hook would run the wrong
// script in a project that deliberately overrode it.
func TestPopulateAgentConfig_PreStartHook_ProjectLookupErrorStagesNothing(t *testing.T) {
	srv, s, project := setupPreStartHookStampingTest(t)

	_, err := s.CreateHubPreStartHook(t.Context(), &store.ProjectPreStartHook{
		Scope:  store.PreStartHookScopeHub,
		Name:   "Hub baseline",
		Slug:   "hub-baseline",
		Script: "#!/bin/sh\necho hub\n",
	})
	require.NoError(t, err)

	srv.store = &failingProjectHookStore{Store: s, err: errors.New("database is locked")}

	agent := newStampingAgent()
	require.NoError(t, srv.populateAgentConfig(t.Context(), agent, project, nil))

	assert.Empty(t, agent.AppliedConfig.ProjectPreStartHookID,
		"an ambiguous project lookup error must not fall back to the hub hook")
	assert.Empty(t, agent.AppliedConfig.ProjectPreStartHookScript)
}

// AC8: creating a second project hook archives the first, and once the project
// has no hooks left the hub fallback resumes. The archived hook must never be
// staged at any point.
func TestPopulateAgentConfig_ProjectHookArchivedBySecondCreate_FallsBackToHub(t *testing.T) {
	srv, s, project := setupPreStartHookStampingTest(t)

	hubHook, err := s.CreateHubPreStartHook(t.Context(), &store.ProjectPreStartHook{
		Scope:  store.PreStartHookScopeHub,
		Name:   "Hub baseline",
		Slug:   "hub-baseline",
		Script: "#!/bin/sh\necho hub\n",
	})
	require.NoError(t, err)

	first, err := s.CreateProjectPreStartHook(t.Context(), &store.ProjectPreStartHook{
		ProjectID: project.ID,
		Name:      "First project hook",
		Slug:      "first-project-hook",
		Script:    "#!/bin/sh\necho first\n",
	})
	require.NoError(t, err)

	// Creating a second hook implicitly archives the first.
	second, err := s.CreateProjectPreStartHook(t.Context(), &store.ProjectPreStartHook{
		ProjectID: project.ID,
		Name:      "Second project hook",
		Slug:      "second-project-hook",
		Script:    "#!/bin/sh\necho second\n",
	})
	require.NoError(t, err)

	reloadedFirst, err := s.GetProjectPreStartHook(t.Context(), first.ID, project.ID)
	require.NoError(t, err)
	require.Equal(t, store.ProjectPreStartHookStatusArchived, reloadedFirst.Status)

	// The live project hook wins; the archived one is never staged.
	agent := newStampingAgent()
	require.NoError(t, srv.populateAgentConfig(t.Context(), agent, project, nil))
	assert.Equal(t, second.ID, agent.AppliedConfig.ProjectPreStartHookID)
	assert.Equal(t, "#!/bin/sh\necho second\n", agent.AppliedConfig.ProjectPreStartHookScript)

	// Remove the project's hooks entirely: the archived one first, then the
	// active one (allowed once it is the last hook in the project scope).
	require.NoError(t, s.DeleteProjectPreStartHook(t.Context(), first.ID, project.ID))
	require.NoError(t, s.DeleteProjectPreStartHook(t.Context(), second.ID, project.ID))

	// With no project hook left, the hub fallback resumes.
	next := newStampingAgent()
	require.NoError(t, srv.populateAgentConfig(t.Context(), next, project, nil))
	assert.Equal(t, hubHook.ID, next.AppliedConfig.ProjectPreStartHookID)
	assert.Equal(t, "#!/bin/sh\necho hub\n", next.AppliedConfig.ProjectPreStartHookScript)
	assert.NotContains(t, next.AppliedConfig.ProjectPreStartHookScript, "echo first")
}

// An explicitly pre-stamped hook ID is never overwritten by either scope.
func TestPopulateAgentConfig_PreStartHook_PreStampedIDPreserved(t *testing.T) {
	srv, s, project := setupPreStartHookStampingTest(t)

	_, err := s.CreateHubPreStartHook(t.Context(), &store.ProjectPreStartHook{
		Scope:  store.PreStartHookScopeHub,
		Name:   "Hub baseline",
		Slug:   "hub-baseline",
		Script: "#!/bin/sh\necho hub\n",
	})
	require.NoError(t, err)

	agent := newStampingAgent()
	agent.AppliedConfig.ProjectPreStartHookID = "preset-hook-id"
	agent.AppliedConfig.ProjectPreStartHookScript = "#!/bin/sh\necho preset\n"

	require.NoError(t, srv.populateAgentConfig(t.Context(), agent, project, nil))

	assert.Equal(t, "preset-hook-id", agent.AppliedConfig.ProjectPreStartHookID)
	assert.Equal(t, "#!/bin/sh\necho preset\n", agent.AppliedConfig.ProjectPreStartHookScript)
}

// TestResumeInPlaceDecision covers the guard that lets `scion resume --force`
// recover an agent whose host crashed mid-run (phase=error), which is
// otherwise rejected as a duplicate with a 409.
func TestResumeInPlaceDecision(t *testing.T) {
	tests := []struct {
		name        string
		phase       string
		resume      bool
		force       bool
		wantInPlace bool
		wantForced  bool
	}{
		// Baseline: resume must be explicitly requested.
		{"no resume requested, stopped", "stopped", false, false, false, false},
		{"no resume requested, error", "error", false, false, false, false},
		{"force without resume is inert", "error", false, true, false, false},

		// Pre-existing behavior: stopped resumes in place but with a FRESH
		// session (forced=false), mirroring the local CLI's effectiveResume.
		{"stopped resumes in place, fresh session", "stopped", true, false, true, false},

		// The fix: error phase is recoverable only with force, and continues
		// the interrupted session.
		{"error rejected without force", "error", true, false, false, false},
		{"error recovered with force, session continued", "error", true, true, true, true},

		// Running is never forceable — a live agent must not be recreated.
		{"running rejected without force", "running", true, false, false, false},
		{"running rejected even with force", "running", true, true, false, false},

		// Suspended is handled earlier in handleExistingAgent; it should not
		// be picked up by this guard.
		{"suspended not handled here", "suspended", true, true, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inPlace, forced := resumeInPlaceDecision(tt.phase, tt.resume, tt.force)
			assert.Equal(t, tt.wantInPlace, inPlace, "resumeInPlace")
			assert.Equal(t, tt.wantForced, forced, "forcedRecovery")
			if forced {
				assert.True(t, inPlace, "forcedRecovery implies resumeInPlace")
			}
		})
	}
}

// =============================================================================
// resolveRuntimeBroker — hub-level default broker (Case 2.5)
// =============================================================================

// TestResolveRuntimeBroker_HubDefault is a table-driven test covering the
// Case 2.5 (hub-level default broker) cascade step in resolveRuntimeBroker.
//
// Key design point: the hub default SILENTLY falls through to auto-select when
// unavailable, unlike the project default (Case 2) which returns an error.
// This asymmetry is intentional and pinned by these tests.
func TestResolveRuntimeBroker_HubDefault(t *testing.T) {
	tests := []struct {
		name string
		// setup configures brokers, providers, and hub defaults and returns
		// the project to resolve against.
		setup func(t *testing.T, srv *Server, s store.Store) *store.Project
		// wantBrokerID is the expected broker ID returned.
		wantBrokerID string
		// wantOK indicates whether resolveRuntimeBroker should succeed.
		wantOK bool
	}{
		{
			name: "hub_default_set_broker_available_and_dispatchable",
			setup: func(t *testing.T, srv *Server, s store.Store) *store.Project {
				ctx := context.Background()
				broker := &store.RuntimeBroker{
					ID:          tid("hub-def-broker-1"),
					Name:        "Hub Default Broker",
					Slug:        "hub-default-broker",
					Status:      store.BrokerStatusOnline,
					AutoProvide: true,
				}
				require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

				project := &store.Project{
					ID:   tid("hub-def-project-1"),
					Slug: "hub-def-proj-1",
					Name: "Hub Default Project 1",
				}
				require.NoError(t, s.CreateProject(ctx, project))

				require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
					ProjectID:  project.ID,
					BrokerID:   broker.ID,
					BrokerName: broker.Name,
					Status:     store.BrokerStatusOnline,
				}))

				setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{
					DefaultRuntimeBroker: broker.ID,
				})
				return project
			},
			wantBrokerID: tid("hub-def-broker-1"),
			wantOK:       true,
		},
		{
			name: "hub_default_set_broker_offline_falls_through",
			setup: func(t *testing.T, srv *Server, s store.Store) *store.Project {
				ctx := context.Background()
				// Broker exists but is offline — won't appear in available list.
				broker := &store.RuntimeBroker{
					ID:          tid("hub-def-broker-2"),
					Name:        "Hub Default Broker Offline",
					Slug:        "hub-default-broker-off",
					Status:      store.BrokerStatusOffline,
					AutoProvide: true,
				}
				require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

				// Create a fallback online broker for auto-select.
				fallback := &store.RuntimeBroker{
					ID:          tid("hub-fb-broker-2"),
					Name:        "Fallback Broker",
					Slug:        "fallback-broker-2",
					Status:      store.BrokerStatusOnline,
					AutoProvide: true,
				}
				require.NoError(t, s.CreateRuntimeBroker(ctx, fallback))

				project := &store.Project{
					ID:   tid("hub-def-project-2"),
					Slug: "hub-def-proj-2",
					Name: "Hub Default Project 2",
				}
				require.NoError(t, s.CreateProject(ctx, project))

				require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
					ProjectID:  project.ID,
					BrokerID:   broker.ID,
					BrokerName: broker.Name,
					Status:     store.BrokerStatusOffline,
				}))
				require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
					ProjectID:  project.ID,
					BrokerID:   fallback.ID,
					BrokerName: fallback.Name,
					Status:     store.BrokerStatusOnline,
				}))

				setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{
					DefaultRuntimeBroker: broker.ID,
				})
				return project
			},
			// Hub default offline → not in availableBrokers → falls through
			// to Case 3 (single online provider auto-select).
			wantBrokerID: tid("hub-fb-broker-2"),
			wantOK:       true,
		},
		{
			name: "hub_default_set_broker_not_provider_for_project_falls_through",
			setup: func(t *testing.T, srv *Server, s store.Store) *store.Project {
				ctx := context.Background()
				// Broker exists globally but is NOT a provider for the project.
				notLinked := &store.RuntimeBroker{
					ID:          tid("hub-def-broker-3"),
					Name:        "Hub Default Broker NP",
					Slug:        "hub-default-broker-np",
					Status:      store.BrokerStatusOnline,
					AutoProvide: true,
				}
				require.NoError(t, s.CreateRuntimeBroker(ctx, notLinked))

				// This broker IS a provider.
				linked := &store.RuntimeBroker{
					ID:          tid("hub-prov-broker-3"),
					Name:        "Provider Broker",
					Slug:        "provider-broker-3",
					Status:      store.BrokerStatusOnline,
					AutoProvide: true,
				}
				require.NoError(t, s.CreateRuntimeBroker(ctx, linked))

				project := &store.Project{
					ID:   tid("hub-def-project-3"),
					Slug: "hub-def-proj-3",
					Name: "Hub Default Project 3",
				}
				require.NoError(t, s.CreateProject(ctx, project))

				// Only link the provider broker.
				require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
					ProjectID:  project.ID,
					BrokerID:   linked.ID,
					BrokerName: linked.Name,
					Status:     store.BrokerStatusOnline,
				}))

				setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{
					DefaultRuntimeBroker: notLinked.ID,
				})
				return project
			},
			// Hub default not in availableBrokers → falls through to Case 3
			// (single provider auto-select).
			wantBrokerID: tid("hub-prov-broker-3"),
			wantOK:       true,
		},
		{
			name: "hub_default_set_to_name_resolves_correctly",
			setup: func(t *testing.T, srv *Server, s store.Store) *store.Project {
				ctx := context.Background()
				broker := &store.RuntimeBroker{
					ID:          tid("hub-def-broker-4"),
					Name:        "My Named Broker",
					Slug:        "my-named-broker",
					Status:      store.BrokerStatusOnline,
					AutoProvide: true,
				}
				require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

				project := &store.Project{
					ID:   tid("hub-def-project-4"),
					Slug: "hub-def-proj-4",
					Name: "Hub Default Project 4",
				}
				require.NoError(t, s.CreateProject(ctx, project))

				require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
					ProjectID:  project.ID,
					BrokerID:   broker.ID,
					BrokerName: broker.Name,
					Status:     store.BrokerStatusOnline,
				}))

				// Set hub default to the broker's NAME (not ID).
				setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{
					DefaultRuntimeBroker: "My Named Broker",
				})
				return project
			},
			wantBrokerID: tid("hub-def-broker-4"),
			wantOK:       true,
		},
		{
			name: "hub_default_empty_no_op_falls_through",
			setup: func(t *testing.T, srv *Server, s store.Store) *store.Project {
				ctx := context.Background()
				broker := &store.RuntimeBroker{
					ID:          tid("hub-def-broker-5"),
					Name:        "Solo Broker",
					Slug:        "solo-broker-5",
					Status:      store.BrokerStatusOnline,
					AutoProvide: true,
				}
				require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

				project := &store.Project{
					ID:   tid("hub-def-project-5"),
					Slug: "hub-def-proj-5",
					Name: "Hub Default Project 5",
				}
				require.NoError(t, s.CreateProject(ctx, project))

				require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
					ProjectID:  project.ID,
					BrokerID:   broker.ID,
					BrokerName: broker.Name,
					Status:     store.BrokerStatusOnline,
				}))

				// Hub default is empty → Case 2.5 skipped entirely.
				setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{
					DefaultRuntimeBroker: "",
				})
				return project
			},
			// Empty hub default → skip Case 2.5, fall through to Case 3
			// (single provider auto-select).
			wantBrokerID: tid("hub-def-broker-5"),
			wantOK:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, s := testServer(t)
			project := tt.setup(t, srv, s)

			// Create a dev user identity for the context (admin, can dispatch).
			devUser := NewDevUser(DevUserConfig{
				Username:    "dev",
				DisplayName: "Development User",
				Email:       "dev@localhost",
			})
			ctx := contextWithIdentity(context.Background(), devUser)

			w := httptest.NewRecorder()
			sel, err := srv.resolveRuntimeBroker(ctx, w, "", project)

			if tt.wantOK {
				assert.NoError(t, err, "resolveRuntimeBroker should succeed")
				assert.Equal(t, tt.wantBrokerID, sel.BrokerID, "unexpected broker ID")
			} else {
				assert.Error(t, err, "resolveRuntimeBroker should fail")
				assert.Empty(t, sel.BrokerID, "broker ID should be empty on failure")
			}
		})
	}
}

// TestResolveRuntimeBroker_HubDefaultSilentFallthrough verifies the key design
// asymmetry: the hub default SILENTLY falls through when unavailable, while the
// project default (Case 2) errors.
func TestResolveRuntimeBroker_HubDefaultSilentFallthrough(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create an offline broker to set as hub default.
	offlineBroker := &store.RuntimeBroker{
		ID:          tid("hub-off-broker"),
		Name:        "Offline Hub Default",
		Slug:        "offline-hub-default",
		Status:      store.BrokerStatusOffline,
		AutoProvide: true,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, offlineBroker))

	// Create an online fallback broker.
	onlineBroker := &store.RuntimeBroker{
		ID:          tid("hub-on-fallback"),
		Name:        "Online Fallback",
		Slug:        "online-fallback",
		Status:      store.BrokerStatusOnline,
		AutoProvide: true,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, onlineBroker))

	project := &store.Project{
		ID:   tid("hub-ft-project"),
		Slug: "hub-ft-proj",
		Name: "Hub Fallthrough Project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Link both brokers (offline one won't appear in available list).
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   offlineBroker.ID,
		BrokerName: offlineBroker.Name,
		Status:     store.BrokerStatusOffline,
	}))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   onlineBroker.ID,
		BrokerName: onlineBroker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	// Set hub default to the OFFLINE broker.
	setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{
		DefaultRuntimeBroker: offlineBroker.ID,
	})

	devUser := NewDevUser(DevUserConfig{
		Username:    "dev",
		DisplayName: "Development User",
		Email:       "dev@localhost",
	})
	authedCtx := contextWithIdentity(ctx, devUser)

	// Hub default is offline → visible fall-through → picks online broker.
	w := httptest.NewRecorder()
	sel, err := srv.resolveRuntimeBroker(authedCtx, w, "", project)
	assert.NoError(t, err, "hub default should fall through, not error")
	assert.Equal(t, onlineBroker.ID, sel.BrokerID, "should fall through to online broker")
	assert.Equal(t, api.BrokerSelectionTierAuto, sel.Tier)
	assert.NotEmpty(t, sel.HubDefaultFallback)

	// Now test the CONTRAST: project default ERRORS on unavailability.
	project.DefaultRuntimeBrokerID = offlineBroker.ID
	require.NoError(t, s.UpdateProject(ctx, project))
	setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{})

	w2 := httptest.NewRecorder()
	sel2, err2 := srv.resolveRuntimeBroker(authedCtx, w2, "", project)
	assert.Error(t, err2, "project default should error when unavailable")
	assert.Empty(t, sel2.BrokerID, "broker ID should be empty when project default errors")
}

// TestResolveRuntimeBroker_HubDefaultBySlug verifies that the hub default
// broker can be specified by slug and resolved correctly.
func TestResolveRuntimeBroker_HubDefaultBySlug(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:          tid("hub-slug-broker"),
		Name:        "Slug Test Broker",
		Slug:        "slug-test-broker",
		Status:      store.BrokerStatusOnline,
		AutoProvide: true,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	project := &store.Project{
		ID:   tid("hub-slug-project"),
		Slug: "hub-slug-proj",
		Name: "Hub Slug Project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	// Set hub default by SLUG.
	setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{
		DefaultRuntimeBroker: "slug-test-broker",
	})

	devUser := NewDevUser(DevUserConfig{
		Username:    "dev",
		DisplayName: "Development User",
		Email:       "dev@localhost",
	})
	authedCtx := contextWithIdentity(ctx, devUser)

	w := httptest.NewRecorder()
	sel, err := srv.resolveRuntimeBroker(authedCtx, w, "", project)

	assert.NoError(t, err)
	assert.Equal(t, broker.ID, sel.BrokerID, "should resolve hub default by slug")
	assert.Equal(t, api.BrokerSelectionTierHubDefault, sel.Tier)
}

// TestHasAnyKey_ProgenySecretResolution verifies that hasAnyKey correctly finds
// allowProgeny secrets inherited through a progeny agent's ancestry chain.
func TestHasAnyKey_ProgenySecretResolution(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	userID := tid("hak-user-1")
	parentAgentID := tid("hak-parent-agent")
	childAgentID := tid("hak-child-agent")

	// Create a user-scoped secret with AllowProgeny=true, created by the user.
	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID:             tid("sec-progeny-apikey"),
		Key:            "ANTHROPIC_API_KEY",
		EncryptedValue: "encrypted-value",
		SecretType:     store.SecretTypeEnvironment,
		Scope:          store.ScopeUser,
		ScopeID:        userID,
		AllowProgeny:   true,
		CreatedBy:      userID,
		InjectionMode:  store.InjectionModeAsNeeded,
	}))

	t.Run("progeny agent finds inherited secret", func(t *testing.T) {
		agent := &store.Agent{
			ID:            childAgentID,
			OwnerID:       parentAgentID, // Not the user — this is the bug scenario
			Ancestry:      []string{childAgentID, parentAgentID, userID},
			AppliedConfig: &store.AgentAppliedConfig{},
		}

		found, err := srv.hasAnyKey(ctx, agent, []string{"ANTHROPIC_API_KEY"})
		require.NoError(t, err)
		assert.True(t, found,
			"progeny agent should find allowProgeny secret via ancestry")
	})

	t.Run("direct agent finds own secret", func(t *testing.T) {
		agent := &store.Agent{
			ID:            tid("hak-direct-agent"),
			OwnerID:       userID, // Direct user ownership
			Ancestry:      []string{tid("hak-direct-agent")},
			AppliedConfig: &store.AgentAppliedConfig{},
		}

		found, err := srv.hasAnyKey(ctx, agent, []string{"ANTHROPIC_API_KEY"})
		require.NoError(t, err)
		assert.True(t, found,
			"direct agent should find secret via OwnerID lookup")
	})

	t.Run("progeny agent without matching secret returns false", func(t *testing.T) {
		agent := &store.Agent{
			ID:            childAgentID,
			OwnerID:       parentAgentID,
			Ancestry:      []string{childAgentID, parentAgentID, userID},
			AppliedConfig: &store.AgentAppliedConfig{},
		}

		found, err := srv.hasAnyKey(ctx, agent, []string{"NONEXISTENT_KEY"})
		require.NoError(t, err)
		assert.False(t, found,
			"progeny agent should not find nonexistent key")
	})
}

// TestHasAnyKey_ProgenyEnvVarResolution verifies that hasAnyKey correctly finds
// allowProgeny env vars inherited through a progeny agent's ancestry chain.
func TestHasAnyKey_ProgenyEnvVarResolution(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	userID := tid("hak-ev-user-1")
	parentAgentID := tid("hak-ev-parent-agent")
	childAgentID := tid("hak-ev-child-agent")

	// Create a user-scoped env var with AllowProgeny=true.
	require.NoError(t, st.CreateEnvVar(ctx, &store.EnvVar{
		ID:            tid("ev-progeny-key"),
		Key:           "GEMINI_API_KEY",
		Value:         "gemini-value",
		Scope:         store.ScopeUser,
		ScopeID:       userID,
		AllowProgeny:  true,
		CreatedBy:     userID,
		InjectionMode: store.InjectionModeAlways,
	}))

	t.Run("progeny agent finds inherited env var", func(t *testing.T) {
		agent := &store.Agent{
			ID:            childAgentID,
			OwnerID:       parentAgentID,
			Ancestry:      []string{childAgentID, parentAgentID, userID},
			AppliedConfig: &store.AgentAppliedConfig{},
		}

		found, err := srv.hasAnyKey(ctx, agent, []string{"GEMINI_API_KEY"})
		require.NoError(t, err)
		assert.True(t, found,
			"progeny agent should find allowProgeny env var via ancestry")
	})
}

// TestHasAnyKey_NoProgenyForDirectAgent verifies that the progeny code path
// does not fire for direct agents (ancestry length <= 1).
func TestHasAnyKey_NoProgenyForDirectAgent(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	userID := tid("hak-noprog-user")
	otherUserID := tid("hak-noprog-other")

	// Create a secret owned by otherUser with AllowProgeny=true.
	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID:             tid("sec-noprog"),
		Key:            "SECRET_KEY",
		EncryptedValue: "encrypted",
		SecretType:     store.SecretTypeEnvironment,
		Scope:          store.ScopeUser,
		ScopeID:        otherUserID,
		AllowProgeny:   true,
		CreatedBy:      otherUserID,
		InjectionMode:  store.InjectionModeAsNeeded,
	}))

	t.Run("direct agent does not use progeny path", func(t *testing.T) {
		agent := &store.Agent{
			ID:            tid("hak-noprog-agent"),
			OwnerID:       userID, // Different from otherUser
			Ancestry:      nil,    // No ancestry — direct agent
			AppliedConfig: &store.AgentAppliedConfig{},
		}

		found, err := srv.hasAnyKey(ctx, agent, []string{"SECRET_KEY"})
		require.NoError(t, err)
		assert.False(t, found,
			"direct agent should not find secrets via progeny resolution")
	})
}
