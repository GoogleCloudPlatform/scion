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

package entadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var agentTestProjectUID = uuid.MustParse("30000000-0000-0000-0000-0000000000a1")

// newTestAgentStore returns a fresh Ent-backed AgentStore with a single project
// seeded to satisfy the required project FK. MaxOpenConns is pinned to 1 so the
// in-memory SQLite backend serializes the transactional RMW paths.
func newTestAgentStore(t *testing.T) (*AgentStore, string) {
	t.Helper()
	client := enttest.NewClient(t)

	_, err := client.Project.Create().
		SetID(agentTestProjectUID).
		SetName("test-project").
		SetSlug("test-project").
		Save(context.Background())
	require.NoError(t, err)

	as := NewAgentStore(client)
	// The hub installs this gate (lifecycle.idle_suspend on); without one the
	// store is lease-only.
	as.SetIdleSuspendInProgressGate(func() bool { return true })
	return as, agentTestProjectUID.String()
}

// makeAgent builds a minimal valid agent for the seeded project.
func makeAgent(projectID, slug string) *store.Agent {
	return &store.Agent{
		ID:        uuid.NewString(),
		Slug:      slug,
		Name:      "Agent " + slug,
		Template:  "default",
		ProjectID: projectID,
		Phase:     "running",
		Activity:  "thinking",
		Labels:    map[string]string{"k": "v"},
	}
}

func TestAgentStore_CRUD(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "crud-1")
	a.AppliedConfig = &store.AgentAppliedConfig{Image: "img:1", Model: "opus"}
	require.NoError(t, s.CreateAgent(ctx, a))
	assert.Equal(t, int64(1), a.StateVersion, "CreateAgent should initialize state_version to 1")
	assert.False(t, a.Created.IsZero())

	// Get by ID round-trips all the fields we set.
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, a.Slug, got.Slug)
	assert.Equal(t, a.Name, got.Name)
	assert.Equal(t, a.ProjectID, got.ProjectID)
	assert.Equal(t, "running", got.Phase)
	assert.Equal(t, map[string]string{"k": "v"}, got.Labels)
	require.NotNil(t, got.AppliedConfig)
	assert.Equal(t, "img:1", got.AppliedConfig.Image)
	assert.Equal(t, "opus", got.AppliedConfig.Model)

	// Get by slug.
	bySlug, err := s.GetAgentBySlug(ctx, projectID, "crud-1")
	require.NoError(t, err)
	assert.Equal(t, a.ID, bySlug.ID)

	// Missing IDs surface as ErrNotFound.
	_, err = s.GetAgent(ctx, uuid.NewString())
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetAgentBySlug(ctx, projectID, "does-not-exist")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Update bumps state_version and persists config/identity changes without touching runtime status.
	got.Name = "Renamed"
	got.Image = "updated:v2"
	got.Phase = "stopped"
	require.NoError(t, s.UpdateAgent(ctx, got))
	assert.Equal(t, int64(2), got.StateVersion)

	reread, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "Renamed", reread.Name)
	assert.Equal(t, "updated:v2", reread.Image)
	assert.Equal(t, "running", reread.Phase, "UpdateAgent must not overwrite runtime status phase")
	assert.Equal(t, int64(2), reread.StateVersion)

	// Delete is a hard delete.
	require.NoError(t, s.DeleteAgent(ctx, a.ID))
	_, err = s.GetAgent(ctx, a.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, s.DeleteAgent(ctx, a.ID), store.ErrNotFound)
}

// TestAgentStore_CreatedByNonUserPrincipal guards against the regression where
// created_by/owner_id carried a foreign-key edge to the users table. When an
// agent creates a sub-agent, those columns hold the *creating agent's* ID, which
// has no users-table row — under the FK that produced a constraint violation
// (mapped to ErrInvalidInput → a 400 "Invalid input" on agent creation). They
// are polymorphic principal references and must accept an arbitrary principal ID.
func TestAgentStore_CreatedByNonUserPrincipal(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	// A principal ID that is NOT a user (e.g. another agent). No users row exists.
	creatorPrincipalID := uuid.NewString()

	a := makeAgent(projectID, "sub-agent")
	a.CreatedBy = creatorPrincipalID
	a.OwnerID = creatorPrincipalID
	require.NoError(t, s.CreateAgent(ctx, a),
		"creating an agent owned by a non-user principal must not violate a foreign key")

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, creatorPrincipalID, got.CreatedBy)
	assert.Equal(t, creatorPrincipalID, got.OwnerID)
}

// TestAgentStore_AncestryFilter exercises the dialect-switched json_each /
// json_array_elements_text membership filter.
func TestAgentStore_AncestryFilter(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	root := "user-root"
	mid := "agent-mid"

	// child is a descendant of both root and mid.
	child := makeAgent(projectID, "child")
	child.Ancestry = []string{root, mid}
	require.NoError(t, s.CreateAgent(ctx, child))

	// sibling descends only from root.
	sibling := makeAgent(projectID, "sibling")
	sibling.Ancestry = []string{root}
	require.NoError(t, s.CreateAgent(ctx, sibling))

	// orphan has no ancestry at all.
	orphan := makeAgent(projectID, "orphan")
	require.NoError(t, s.CreateAgent(ctx, orphan))

	// Filtering by root returns both descendants but not the orphan.
	byRoot, err := s.ListAgents(ctx, store.AgentFilter{AncestorID: root}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, byRoot.TotalCount)
	assert.ElementsMatch(t, []string{child.ID, sibling.ID}, ids(byRoot.Items))

	// Filtering by mid returns only the child.
	byMid, err := s.ListAgents(ctx, store.AgentFilter{AncestorID: mid}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, byMid.TotalCount)
	require.Len(t, byMid.Items, 1)
	assert.Equal(t, child.ID, byMid.Items[0].ID)

	// An ancestor that matches nobody returns no rows.
	none, err := s.ListAgents(ctx, store.AgentFilter{AncestorID: "nobody"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, none.TotalCount)
	assert.Empty(t, none.Items)
}

// softDeleteAgentAt marks agent id as soft-deleted at the given timestamp
// through UpdateAgentDeletion (the store's soft-delete writer).
func softDeleteAgentAt(t *testing.T, ctx context.Context, s store.AgentStore, id string, at time.Time) {
	t.Helper()
	n, err := s.UpdateAgentDeletion(ctx, id, store.DeletionPredicate{}, store.DeletionFields{DeletedAt: &at})
	require.NoError(t, err)
	require.Equal(t, 1, n)
}

// TestAgentStore_SoftDeleteExclusion verifies soft-deleted agents are hidden
// from default listings but returned when explicitly included.
func TestAgentStore_SoftDeleteExclusion(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	live := makeAgent(projectID, "live")
	require.NoError(t, s.CreateAgent(ctx, live))

	gone := makeAgent(projectID, "gone")
	require.NoError(t, s.CreateAgent(ctx, gone))

	// Soft-delete via UpdateAgentDeletion setting DeletedAt.
	softDeleteAgentAt(t, ctx, s, gone.ID, time.Now())

	// Default listing excludes the soft-deleted agent.
	def, err := s.ListAgents(ctx, store.AgentFilter{}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, def.TotalCount)
	require.Len(t, def.Items, 1)
	assert.Equal(t, live.ID, def.Items[0].ID)

	// IncludeDeleted brings it back.
	incl, err := s.ListAgents(ctx, store.AgentFilter{IncludeDeleted: true}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, incl.TotalCount)
	assert.ElementsMatch(t, []string{live.ID, gone.ID}, ids(incl.Items))
}

// TestAgentStore_GetAgentBySlugExcludesSoftDeleted verifies that GetAgentBySlug
// does not return a soft-deleted agent, returning ErrNotFound instead.
func TestAgentStore_GetAgentBySlugExcludesSoftDeleted(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "reusable-slug")
	require.NoError(t, s.CreateAgent(ctx, a))

	// Soft-delete the agent.
	softDeleteAgentAt(t, ctx, s, a.ID, time.Now())

	// Slug lookup must not return the soft-deleted record.
	_, err := s.GetAgentBySlug(ctx, projectID, "reusable-slug")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestAgentStore_OptimisticLockConflict verifies the state_version CAS guard:
// a second update issued against a stale version is rejected with
// ErrVersionConflict rather than silently overwriting the first.
func TestAgentStore_OptimisticLockConflict(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "locked")
	require.NoError(t, s.CreateAgent(ctx, a))

	// Two readers load the same version (1).
	readerA, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	readerB, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), readerA.StateVersion)
	require.Equal(t, int64(1), readerB.StateVersion)

	// First writer wins and advances the version to 2.
	readerA.Name = "WriterA"
	require.NoError(t, s.UpdateAgent(ctx, readerA))
	assert.Equal(t, int64(2), readerA.StateVersion)

	// Second writer holds the now-stale version 1 and must conflict.
	readerB.Name = "WriterB"
	err = s.UpdateAgent(ctx, readerB)
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// The losing write left no trace.
	final, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "WriterA", final.Name)
	assert.Equal(t, int64(2), final.StateVersion)

	// Updating a non-existent agent reports ErrNotFound, not a conflict.
	ghost := makeAgent(projectID, "ghost")
	ghost.StateVersion = 1
	assert.ErrorIs(t, s.UpdateAgent(ctx, ghost), store.ErrNotFound)
}

func TestAgentStore_UpdateAgentStatus(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "status")
	a.Activity = "thinking"
	require.NoError(t, s.CreateAgent(ctx, a))

	// A normal status report updates activity, tool, and refreshes last_seen.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Activity: "executing",
		ToolName: "Bash",
	}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "executing", got.Activity)
	assert.Equal(t, "Bash", got.ToolName)
	assert.False(t, got.LastSeen.IsZero(), "last_seen should be refreshed")
	assert.False(t, got.LastActivityEvent.IsZero(), "last_activity_event should be set")

	// Drive the agent to a terminal sticky state.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:    "stopped",
		Activity: "crashed",
	}))
	// A subsequent non-terminal report must NOT overwrite the sticky activity.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Activity: "thinking",
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "crashed", got.Activity, "terminal activity must stick")

	// Unknown agent reports ErrNotFound.
	assert.ErrorIs(t, s.UpdateAgentStatus(ctx, uuid.NewString(), store.AgentStatusUpdate{Phase: "running"}), store.ErrNotFound)
}

func TestAgentStore_UpdateAgentExposedPorts(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "ports")
	require.NoError(t, s.CreateAgent(ctx, a))

	exposedAt := time.Now().UTC().Truncate(time.Second)
	ports := []store.ExposedPort{{
		Port:      3000,
		Label:     "dev",
		Host:      "127.0.0.1",
		Mode:      "rw",
		ExposedAt: exposedAt,
		ExposedBy: "agent",
	}}
	require.NoError(t, s.UpdateAgentExposedPorts(ctx, a.ID, ports))

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Len(t, got.ExposedPorts, 1)
	assert.Equal(t, ports[0].Port, got.ExposedPorts[0].Port)
	assert.Equal(t, ports[0].Label, got.ExposedPorts[0].Label)
	assert.Equal(t, ports[0].Host, got.ExposedPorts[0].Host)
	assert.Equal(t, ports[0].Mode, got.ExposedPorts[0].Mode)
	assert.Equal(t, ports[0].ExposedBy, got.ExposedPorts[0].ExposedBy)

	require.NoError(t, s.UpdateAgentExposedPorts(ctx, a.ID, nil))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Empty(t, got.ExposedPorts)
	assert.ErrorIs(t, s.UpdateAgentExposedPorts(ctx, uuid.NewString(), ports), store.ErrNotFound)
}

// TestAgentStore_ExposedPortsStoredUTC checks that ExposedAt, a time embedded
// in the agents.exposed_ports JSON column (out of reach of the ent UTC
// mutation hook), is stored in UTC by both writers, at the same instant, and
// that the caller's slice is not modified.
func TestAgentStore_ExposedPortsStoredUTC(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	plus2 := time.Date(2030, 1, 1, 12, 0, 0, 500, time.FixedZone("", 2*3600))
	a := makeAgent(projectID, "ports-utc")
	a.ExposedPorts = []store.ExposedPort{{Port: 3000, ExposedAt: plus2, ExposedBy: "agent"}}
	require.NoError(t, s.CreateAgent(ctx, a))
	assert.Equal(t, plus2.Location(), a.ExposedPorts[0].ExposedAt.Location(), "CreateAgent must not modify the caller's slice")

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Len(t, got.ExposedPorts, 1)
	assert.Equal(t, time.UTC, got.ExposedPorts[0].ExposedAt.Location(), "CreateAgent: ExposedAt location")
	assert.True(t, got.ExposedPorts[0].ExposedAt.Equal(plus2), "CreateAgent: ExposedAt instant")

	kathmandu := time.Date(2030, 6, 1, 9, 45, 0, 0, time.FixedZone("+0545", 5*3600+45*60))
	ports := []store.ExposedPort{{Port: 4000, ExposedAt: kathmandu, ExposedBy: "agent"}}
	require.NoError(t, s.UpdateAgentExposedPorts(ctx, a.ID, ports))
	assert.Equal(t, kathmandu.Location(), ports[0].ExposedAt.Location(), "UpdateAgentExposedPorts must not modify the caller's slice")

	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Len(t, got.ExposedPorts, 1)
	assert.Equal(t, time.UTC, got.ExposedPorts[0].ExposedAt.Location(), "UpdateAgentExposedPorts: ExposedAt location")
	assert.Equal(t, "2030-06-01T04:00:00Z", got.ExposedPorts[0].ExposedAt.Format(time.RFC3339Nano))
}

// TestAgentStore_TerminalPhaseClearsStalledActivity verifies that transitioning
// to a terminal phase (stopped/error) without an explicit activity clears a
// lingering live activity such as "stalled", while preserving terminal
// activities like "crashed".
func TestAgentStore_TerminalPhaseClearsStalledActivity(t *testing.T) {
	ctx := context.Background()

	t.Run("stalled cleared on stop", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "stalled-stop")
		a.Phase = "running"
		a.Activity = "stalled"
		require.NoError(t, s.CreateAgent(ctx, a))

		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "stopped"}))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "stopped", got.Phase)
		assert.Equal(t, "", got.Activity, "stalled activity must be cleared on stop")
	})

	t.Run("stalled cleared on error", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "stalled-error")
		a.Phase = "running"
		a.Activity = "stalled"
		require.NoError(t, s.CreateAgent(ctx, a))

		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "error"}))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "error", got.Phase)
		assert.Equal(t, "", got.Activity, "stalled activity must be cleared on error")
	})

	t.Run("terminal activity preserved when explicitly provided", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "crashed-keep")
		a.Phase = "running"
		a.Activity = "stalled"
		require.NoError(t, s.CreateAgent(ctx, a))

		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:    "stopped",
			Activity: "crashed",
		}))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "crashed", got.Activity, "explicit terminal activity must be kept")
	})
}

// TestAgentStore_RunningPhaseClearsStaleMessage verifies that a (re)start to the
// running phase clears a lingering terminal message (e.g. a crash message) and
// any leftover stalled marker, while an explicit message in the same update is
// preserved.
func TestAgentStore_RunningPhaseClearsStaleMessage(t *testing.T) {
	ctx := context.Background()

	t.Run("crash message cleared on restart", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "crash-clear")
		a.Phase = "error"
		a.Activity = "crashed"
		a.Message = "Agent crashed with exit code 1"
		a.StalledFromActivity = "working"
		require.NoError(t, s.CreateAgent(ctx, a))

		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:    "running",
			Activity: "working",
		}))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "running", got.Phase)
		assert.Equal(t, "", got.Message, "stale crash message must be cleared on restart")
		assert.Equal(t, "", got.StalledFromActivity, "stalled marker must be cleared on restart")
	})

	t.Run("explicit message preserved on restart", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "msg-keep")
		a.Phase = "error"
		a.Message = "Agent crashed with exit code 1"
		require.NoError(t, s.CreateAgent(ctx, a))

		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:   "running",
			Message: "Restarting",
		}))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "Restarting", got.Message, "explicit message must be kept on restart")
	})
}

func TestAgentStore_MarkStaleAgentsOffline(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	old := time.Now().Add(-1 * time.Hour)
	threshold := time.Now().Add(-30 * time.Minute)

	// Stale running agent with an old heartbeat -> should be marked offline.
	stale := makeAgent(projectID, "stale")
	stale.Phase = "running"
	stale.Activity = "thinking"
	stale.LastSeen = old
	require.NoError(t, s.CreateAgent(ctx, stale))

	// Recent agent -> untouched.
	fresh := makeAgent(projectID, "fresh")
	fresh.Phase = "running"
	fresh.Activity = "thinking"
	fresh.LastSeen = time.Now()
	require.NoError(t, s.CreateAgent(ctx, fresh))

	// Already-completed agent -> sticky, untouched.
	done := makeAgent(projectID, "done")
	done.Phase = "running"
	done.Activity = "completed"
	done.LastSeen = old
	require.NoError(t, s.CreateAgent(ctx, done))

	updated, err := s.MarkStaleAgentsOffline(ctx, threshold)
	require.NoError(t, err)
	require.Len(t, updated, 1)
	assert.Equal(t, stale.ID, updated[0].ID)
	assert.Equal(t, "offline", updated[0].Activity)

	gotFresh, _ := s.GetAgent(ctx, fresh.ID)
	assert.Equal(t, "thinking", gotFresh.Activity)
	gotDone, _ := s.GetAgent(ctx, done.ID)
	assert.Equal(t, "completed", gotDone.Activity)
}

func TestAgentStore_MarkStalledAgents(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	now := time.Now()
	activityThreshold := now.Add(-15 * time.Minute)
	heartbeatRecency := now.Add(-2 * time.Minute)

	// Recent heartbeat but stale activity -> stalled.
	stalled := makeAgent(projectID, "stalled")
	stalled.Phase = "running"
	stalled.Activity = "executing"
	stalled.LastActivityEvent = now.Add(-30 * time.Minute)
	stalled.LastSeen = now
	require.NoError(t, s.CreateAgent(ctx, stalled))

	// Active recently -> untouched.
	active := makeAgent(projectID, "active")
	active.Phase = "running"
	active.Activity = "executing"
	active.LastActivityEvent = now
	active.LastSeen = now
	require.NoError(t, s.CreateAgent(ctx, active))

	updated, err := s.MarkStalledAgents(ctx, store.StallCutoffs{Activity: activityThreshold, Thinking: activityThreshold}, heartbeatRecency)
	require.NoError(t, err)
	require.Len(t, updated, 1)
	assert.Equal(t, stalled.ID, updated[0].ID)
	assert.Equal(t, "stalled", updated[0].Activity)
	assert.Equal(t, "executing", updated[0].StalledFromActivity, "prior activity should be preserved")

	gotActive, _ := s.GetAgent(ctx, active.ID)
	assert.Equal(t, "executing", gotActive.Activity)
}

func TestAgentStore_MarkStalledAgents_NoHookSinceStartHint(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	now := time.Now()
	staleStart := now.Add(-30 * time.Minute)
	activityThreshold := now.Add(-15 * time.Minute)
	heartbeatRecency := now.Add(-2 * time.Minute)

	mkCandidate := func(slug, activity, msg string, startedAt, lastAct time.Time, turns int) *store.Agent {
		a := makeAgent(projectID, slug)
		a.Phase = string(state.PhaseRunning)
		a.Activity = activity
		a.Message = msg
		a.StartedAt = startedAt
		a.LastActivityEvent = lastAct
		a.LastSeen = now
		a.CurrentTurns = turns
		require.NoError(t, s.CreateAgent(ctx, a))
		return a
	}

	// Agents that never reported a hook event since start get the hint.
	initOnly := mkCandidate("init-only", string(state.ActivityInitializing), "Agent started", staleStart, staleStart, 0)
	settleReady := mkCandidate("settle-ready", string(state.ActivityWorking), "Harness started", staleStart, staleStart.Add(8*time.Second), 0)
	deadlineReady := mkCandidate("deadline-ready", string(state.ActivityWorking), "Harness readiness not confirmed by deadline; assuming ready", staleStart, staleStart.Add(90*time.Second), 0)
	startTimestampOnly := mkCandidate("start-ts-only", string(state.ActivityWorking), "", staleStart.Truncate(time.Second), staleStart, 0)

	// Agents that reported hook activity before stalling do NOT get the hint.
	sessionStarted := mkCandidate("session-started", string(state.ActivityWorking), "Session started", staleStart, staleStart.Add(2*time.Second), 0)
	afterTurnReady := mkCandidate("after-turn-ready", string(state.ActivityWorking), "Ready", staleStart, staleStart.Add(5*time.Minute), 0)
	thinking := mkCandidate("thinking", string(state.ActivityThinking), "Processing", staleStart, staleStart.Add(3*time.Minute), 0)
	executing := mkCandidate("executing", string(state.ActivityExecuting), "Executing: Bash", staleStart, staleStart.Add(4*time.Minute), 0)
	hadTurns := mkCandidate("had-turns", string(state.ActivityWorking), "Harness started", staleStart, staleStart.Add(8*time.Second), 1)

	updated, err := s.MarkStalledAgents(ctx, store.StallCutoffs{Activity: activityThreshold, Thinking: activityThreshold}, heartbeatRecency)
	require.NoError(t, err)
	require.Len(t, updated, 9)

	byID := make(map[string]store.Agent, len(updated))
	for _, a := range updated {
		byID[a.ID] = a
	}

	for _, wantHint := range []*store.Agent{initOnly, settleReady, deadlineReady, startTimestampOnly} {
		got := byID[wantHint.ID]
		assert.Equal(t, string(state.ActivityStalled), got.Activity, wantHint.Slug)
		assert.Equal(t, state.StalledNoHookActivityHint, got.Message, "%s returned row should carry no-hook hint", wantHint.Slug)
		persisted, err := s.GetAgent(ctx, wantHint.ID)
		require.NoError(t, err)
		assert.Equal(t, state.StalledNoHookActivityHint, persisted.Message, "%s persisted row should carry no-hook hint", wantHint.Slug)
	}

	for _, noHint := range []*store.Agent{sessionStarted, afterTurnReady, thinking, executing, hadTurns} {
		got := byID[noHint.ID]
		assert.Equal(t, string(state.ActivityStalled), got.Activity, noHint.Slug)
		assert.Equal(t, noHint.Message, got.Message, "%s returned row must not get no-hook hint", noHint.Slug)
		persisted, err := s.GetAgent(ctx, noHint.ID)
		require.NoError(t, err)
		assert.Equal(t, noHint.Message, persisted.Message, "%s persisted row must not get no-hook hint", noHint.Slug)
	}

	// Recovery without an explicit message (e.g. response-complete or live-work unstall)
	// clears the stall hint so a recovered agent does not keep displaying it.
	require.NoError(t, s.UpdateAgentStatus(ctx, initOnly.ID, store.AgentStatusUpdate{
		Activity:    string(state.ActivityCompleted),
		TaskSummary: "Done",
	}))
	gotCompleted, err := s.GetAgent(ctx, initOnly.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityCompleted), gotCompleted.Activity)
	assert.Empty(t, gotCompleted.Message)

	require.NoError(t, s.UpdateAgentStatus(ctx, settleReady.ID, store.AgentStatusUpdate{
		Heartbeat:    true,
		LiveWork:     &store.LiveWork{Kind: "tool", SuppressStall: true},
		ReportSource: store.StatusReportSourceAgent,
	}))
	gotUnstalled, err := s.GetAgent(ctx, settleReady.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityWorking), gotUnstalled.Activity)
	assert.Empty(t, gotUnstalled.Message)

	// Recovery with an explicit hook message replaces the hint with the hook's message.
	require.NoError(t, s.UpdateAgentStatus(ctx, deadlineReady.ID, store.AgentStatusUpdate{
		Activity: string(state.ActivityThinking),
		Message:  "Processing",
	}))
	gotThinking, err := s.GetAgent(ctx, deadlineReady.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityThinking), gotThinking.Activity)
	assert.Equal(t, "Processing", gotThinking.Message)
}

// TestAgentStore_MarkStalledAgents_HarnessErrorExcluded pins that a
// harness_error agent is never marked stalled (its reported reason must not
// be replaced), but is still swept to offline when its heartbeats stop.
func TestAgentStore_MarkStalledAgents_HarnessErrorExcluded(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	now := time.Now()
	errored := makeAgent(projectID, "harness-error")
	errored.Phase = "running"
	errored.Activity = string(state.ActivityHarnessError)
	errored.Message = "model API: APIError (status 400)"
	errored.LastActivityEvent = now.Add(-30 * time.Minute)
	errored.LastSeen = now
	require.NoError(t, s.CreateAgent(ctx, errored))

	cutoff := now.Add(-15 * time.Minute)
	updated, err := s.MarkStalledAgents(ctx, store.StallCutoffs{Activity: cutoff, Thinking: cutoff}, now.Add(-2*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, updated)
	got, err := s.GetAgent(ctx, errored.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityHarnessError), got.Activity)
	assert.Equal(t, "model API: APIError (status 400)", got.Message)

	// Heartbeats stop: offline is the truth.
	require.NoError(t, s.client.Agent.UpdateOneID(uuid.MustParse(got.ID)).
		SetLastSeen(now.Add(-10*time.Minute)).
		Exec(ctx))
	offline, err := s.MarkStaleAgentsOffline(ctx, now.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Len(t, offline, 1)
	assert.Equal(t, "offline", offline[0].Activity)
}

// TestAgentStore_MarkStalledAgents_QuotaExhaustedExcluded pins that a
// quota_exhausted agent is never marked stalled (its reason and retry-after
// hint must not be replaced), but is still swept to offline when its
// heartbeats stop.
func TestAgentStore_MarkStalledAgents_QuotaExhaustedExcluded(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	now := time.Now()
	limited := makeAgent(projectID, "quota-exhausted")
	limited.Phase = "running"
	limited.Activity = string(state.ActivityQuotaExhausted)
	limited.Message = "model API: RESOURCE_EXHAUSTED (code 429): TPM quota exhausted (retry after 5m)"
	limited.LastActivityEvent = now.Add(-30 * time.Minute)
	limited.LastSeen = now
	require.NoError(t, s.CreateAgent(ctx, limited))

	cutoff := now.Add(-15 * time.Minute)
	updated, err := s.MarkStalledAgents(ctx, store.StallCutoffs{Activity: cutoff, Thinking: cutoff}, now.Add(-2*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, updated)
	got, err := s.GetAgent(ctx, limited.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityQuotaExhausted), got.Activity)
	assert.Equal(t, limited.Message, got.Message)

	// Heartbeats stop: offline is the truth.
	require.NoError(t, s.client.Agent.UpdateOneID(uuid.MustParse(got.ID)).
		SetLastSeen(now.Add(-10*time.Minute)).
		Exec(ctx))
	offline, err := s.MarkStaleAgentsOffline(ctx, now.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Len(t, offline, 1)
	assert.Equal(t, "offline", offline[0].Activity)
}

func TestAgentStore_MarkStalledAgents_ThinkingCutoff(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	now := time.Now()
	cutoffs := store.StallCutoffs{
		Activity: now.Add(-5 * time.Minute),
		Thinking: now.Add(-20 * time.Minute),
	}
	heartbeatRecency := now.Add(-2 * time.Minute)

	mk := func(slug, activity string, age time.Duration) *store.Agent {
		t.Helper()
		a := makeAgent(projectID, slug)
		a.Phase = string(state.PhaseRunning)
		a.Activity = activity
		a.LastActivityEvent = now.Add(-age)
		a.LastSeen = now
		require.NoError(t, s.CreateAgent(ctx, a))
		return a
	}
	setLiveWork := func(a *store.Agent, age time.Duration) {
		t.Helper()
		require.NoError(t, s.client.Agent.UpdateOneID(uuid.MustParse(a.ID)).
			SetLastLiveWorkAt(now.Add(-age)).
			Exec(ctx))
	}

	thinkingUnderCap := mk("thinking-6m", string(state.ActivityThinking), 6*time.Minute)
	thinkingOverCap := mk("thinking-21m", string(state.ActivityThinking), 21*time.Minute)
	thinkingRecentLive := mk("thinking-live-10m", string(state.ActivityThinking), 25*time.Minute)
	setLiveWork(thinkingRecentLive, 10*time.Minute)
	thinkingOldLive := mk("thinking-live-21m", string(state.ActivityThinking), 25*time.Minute)
	setLiveWork(thinkingOldLive, 21*time.Minute)

	workingStale := mk("working-6m", string(state.ActivityWorking), 6*time.Minute)
	executingStale := mk("executing-6m", string(state.ActivityExecuting), 6*time.Minute)
	workingRecentLive := mk("working-live-2m", string(state.ActivityWorking), 10*time.Minute)
	setLiveWork(workingRecentLive, 2*time.Minute)

	blockedExcluded := mk("blocked-30m", string(state.ActivityBlocked), 30*time.Minute)
	idleExcluded := mk("idle-30m", string(state.ActivityIdle), 30*time.Minute)

	updated, err := s.MarkStalledAgents(ctx, cutoffs, heartbeatRecency)
	require.NoError(t, err)

	byID := make(map[string]store.Agent, len(updated))
	for _, a := range updated {
		byID[a.ID] = a
	}

	assert.Len(t, updated, 4)
	for _, want := range []struct {
		agent *store.Agent
		from  state.Activity
	}{
		{thinkingOverCap, state.ActivityThinking},
		{thinkingOldLive, state.ActivityThinking},
		{workingStale, state.ActivityWorking},
		{executingStale, state.ActivityExecuting},
	} {
		got, ok := byID[want.agent.ID]
		require.True(t, ok, "%s should be marked stalled", want.agent.Slug)
		assert.Equal(t, string(state.ActivityStalled), got.Activity, want.agent.Slug)
		assert.Equal(t, string(want.from), got.StalledFromActivity, want.agent.Slug)
	}

	for _, stay := range []*store.Agent{thinkingUnderCap, thinkingRecentLive, workingRecentLive, blockedExcluded, idleExcluded} {
		_, stalled := byID[stay.ID]
		assert.False(t, stalled, "%s should not be marked stalled", stay.Slug)
		got, err := s.GetAgent(ctx, stay.ID)
		require.NoError(t, err)
		assert.Equal(t, stay.Activity, got.Activity, stay.Slug)
	}
}

// TestCompositeStore_PurgeDeletedAgents_Cutoff pins the purge's eligibility
// rule: only agents soft-deleted before cutoff go; recently soft-deleted and
// live agents stay. PurgeDeletedAgents lives only on CompositeStore, so the
// group-membership and identity-key cascade cannot be bypassed through a
// bare AgentStore (ptone/scion#3105).
func TestCompositeStore_PurgeDeletedAgents_Cutoff(t *testing.T) {
	ctx := context.Background()
	s := newTestCompositeStore(t)
	projectID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "Purge Cutoff", Slug: "purge-cutoff",
		Created: time.Now(), Updated: time.Now(),
	}))

	// Old soft-deleted agent -> purged.
	oldDeleted := makeAgent(projectID, "old-deleted")
	require.NoError(t, s.CreateAgent(ctx, oldDeleted))
	softDeleteAgentAt(t, ctx, s, oldDeleted.ID, time.Now().Add(-48*time.Hour))

	// Recently soft-deleted agent -> retained.
	recentDeleted := makeAgent(projectID, "recent-deleted")
	require.NoError(t, s.CreateAgent(ctx, recentDeleted))
	softDeleteAgentAt(t, ctx, s, recentDeleted.ID, time.Now().Add(-1*time.Hour))

	// Live agent -> retained.
	live := makeAgent(projectID, "live")
	require.NoError(t, s.CreateAgent(ctx, live))

	purged, err := s.PurgeDeletedAgents(ctx, time.Now().Add(-24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 1, purged)

	_, err = s.GetAgent(ctx, oldDeleted.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetAgent(ctx, recentDeleted.ID)
	assert.NoError(t, err)
	_, err = s.GetAgent(ctx, live.ID)
	assert.NoError(t, err)
}

func TestAgentStore_LabelFiltering(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a1 := makeAgent(projectID, "label-1")
	a1.Labels = map[string]string{"env": "prod", "team": "platform"}
	require.NoError(t, s.CreateAgent(ctx, a1))

	a2 := makeAgent(projectID, "label-2")
	a2.Labels = map[string]string{"env": "staging", "team": "platform"}
	require.NoError(t, s.CreateAgent(ctx, a2))

	a3 := makeAgent(projectID, "label-3")
	a3.Labels = map[string]string{"env": "prod", "team": "data"}
	require.NoError(t, s.CreateAgent(ctx, a3))

	a4 := makeAgent(projectID, "label-4")
	a4.Labels = nil
	require.NoError(t, s.CreateAgent(ctx, a4))

	a5 := makeAgent(projectID, "label-5")
	a5.Labels = map[string]string{"scion.dev/role": "worker"}
	require.NoError(t, s.CreateAgent(ctx, a5))

	tests := []struct {
		name    string
		labels  map[string]string
		wantIDs []string
	}{
		{
			name:    "single label match",
			labels:  map[string]string{"env": "prod"},
			wantIDs: []string{a1.ID, a3.ID},
		},
		{
			name:    "multi-label AND",
			labels:  map[string]string{"env": "prod", "team": "platform"},
			wantIDs: []string{a1.ID},
		},
		{
			name:    "no match",
			labels:  map[string]string{"env": "dev"},
			wantIDs: nil,
		},
		{
			name:    "empty filter returns all",
			labels:  map[string]string{},
			wantIDs: []string{a1.ID, a2.ID, a3.ID, a4.ID, a5.ID},
		},
		{
			name:    "dotted key",
			labels:  map[string]string{"scion.dev/role": "worker"},
			wantIDs: []string{a5.ID},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := s.ListAgents(ctx, store.AgentFilter{
				ProjectID: projectID,
				Labels:    tt.labels,
			}, store.ListOptions{})
			require.NoError(t, err)
			gotIDs := ids(result.Items)
			assert.ElementsMatch(t, tt.wantIDs, gotIDs)
		})
	}
}

// TestListAgents_CursorPagination verifies ListAgents honors ListOptions.Cursor
// and enumerates every agent across pages with no gaps or duplicates. Before the
// keyset-pagination fix the cursor was ignored, so a caller could only ever see
// the first page.
func TestListAgents_CursorPagination(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	const total = 125 // more than one page when using a small limit
	created := make(map[string]bool, total)
	for i := 0; i < total; i++ {
		a := makeAgent(projectID, fmt.Sprintf("cursor-%03d", i))
		require.NoError(t, s.CreateAgent(ctx, a))
		created[a.ID] = true
	}

	// Walk through pages using a limit of 25 to exercise cursor across 5 pages.
	const pageSize = 25
	seen := make(map[string]bool, total)
	cursor := ""
	for pages := 0; ; pages++ {
		require.LessOrEqual(t, pages, total, "pagination did not terminate")
		page, err := s.ListAgents(ctx, store.AgentFilter{}, store.ListOptions{Limit: pageSize, Cursor: cursor})
		require.NoError(t, err)
		for _, a := range page.Items {
			require.False(t, seen[a.ID], "duplicate agent across pages: %s", a.ID)
			seen[a.ID] = true
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	assert.Len(t, seen, total, "cursor pagination must enumerate every agent")
	for id := range created {
		assert.True(t, seen[id], "agent missing from pagination: %s", id)
	}
}

// TestListAgents_DefaultLimit verifies that ListAgents with Limit=0 returns up
// to 500 agents (the new default), not the old default of 50.
func TestListAgents_DefaultLimit(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	const total = 75 // more than the old default of 50, less than new default of 500
	for i := 0; i < total; i++ {
		a := makeAgent(projectID, fmt.Sprintf("default-%03d", i))
		require.NoError(t, s.CreateAgent(ctx, a))
	}

	// Limit=0 should use the default limit of 500, so all 75 agents are returned.
	result, err := s.ListAgents(ctx, store.AgentFilter{}, store.ListOptions{Limit: 0})
	require.NoError(t, err)
	assert.Equal(t, total, result.TotalCount)
	assert.Len(t, result.Items, total, "with the default limit of 500, all %d agents should be returned", total)
	assert.Empty(t, result.NextCursor, "no next page should exist when all agents fit in one page")
}

// TestListAgents_MaxLimit verifies that ListAgents with a Limit exceeding 500 is
// capped at the max of 500.
func TestListAgents_MaxLimit(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	// Create 510 agents — just over the max limit.
	const total = 510
	for i := 0; i < total; i++ {
		a := makeAgent(projectID, fmt.Sprintf("max-%03d", i))
		require.NoError(t, s.CreateAgent(ctx, a))
	}

	// Requesting a limit above the max (1000) should cap at 500.
	result, err := s.ListAgents(ctx, store.AgentFilter{}, store.ListOptions{Limit: 1000})
	require.NoError(t, err)
	assert.Equal(t, total, result.TotalCount, "TotalCount should reflect all agents")
	assert.Len(t, result.Items, 500, "Limit>500 must be capped at maxAgentListLimit=500")
	assert.NotEmpty(t, result.NextCursor, "more agents exist, so NextCursor must be set")
}

// ids extracts the agent IDs from a slice for order-independent comparison.
func ids(agents []store.Agent) []string {
	out := make([]string, len(agents))
	for i := range agents {
		out[i] = agents[i].ID
	}
	return out
}

// =============================================================================
// applied_config validation on read (P7.4)
// =============================================================================

// TestParseAppliedConfig covers the decode-and-sanitise rules directly. The two
// failure modes used to be silent in different ways: the unmarshal error was
// dropped by an `err == nil` guard, and an unusable metadata mode was passed
// through untouched.
func TestParseAppliedConfig(t *testing.T) {
	t.Run("valid config round-trips", func(t *testing.T) {
		cfg, err := parseAppliedConfig(`{"image":"img:1","gcpIdentity":{"metadataMode":"assign","serviceAccountEmail":"sa@x.iam.gserviceaccount.com"}}`)
		require.NoError(t, err)
		require.NotNil(t, cfg)
		assert.Equal(t, "img:1", cfg.Image)
		require.NotNil(t, cfg.GCPIdentity)
		assert.Equal(t, "assign", cfg.GCPIdentity.MetadataMode)
	})

	t.Run("all three modes are accepted", func(t *testing.T) {
		for _, mode := range []string{"assign", "block", "passthrough"} {
			cfg, err := parseAppliedConfig(`{"gcpIdentity":{"metadataMode":"` + mode + `"}}`)
			require.NoError(t, err, "mode %q should be valid", mode)
			require.NotNil(t, cfg.GCPIdentity, "mode %q should be retained", mode)
			assert.Equal(t, mode, cfg.GCPIdentity.MetadataMode)
		}
	})

	t.Run("absent gcpIdentity is not an error", func(t *testing.T) {
		// No GCP decision was made. That is different from a decision that
		// names no mode, and only the latter is corruption.
		cfg, err := parseAppliedConfig(`{"image":"img:1"}`)
		require.NoError(t, err)
		require.NotNil(t, cfg)
		assert.Nil(t, cfg.GCPIdentity)
	})

	t.Run("corrupt JSON returns an error and no config", func(t *testing.T) {
		cfg, err := parseAppliedConfig(`{"image": "img:1"`)
		require.Error(t, err, "a corrupt applied_config must not be silently discarded")
		assert.Nil(t, cfg)
		assert.Contains(t, err.Error(), "not valid JSON")
	})

	t.Run("not-JSON-at-all returns an error", func(t *testing.T) {
		cfg, err := parseAppliedConfig(`this is not json`)
		require.Error(t, err)
		assert.Nil(t, cfg)
	})

	t.Run("empty metadata mode drops the GCP identity but keeps the rest", func(t *testing.T) {
		// The case that motivates the check: a non-nil GCPIdentity asserting a
		// GCP decision was made while naming no decision. Strictly worse than
		// nil, because nothing downstream has a safe default to read from it.
		cfg, err := parseAppliedConfig(`{"image":"img:1","harnessConfig":"hc","gcpIdentity":{"metadataMode":""}}`)
		require.Error(t, err)
		require.NotNil(t, cfg, "unrelated config must survive a bad metadata mode")
		assert.Nil(t, cfg.GCPIdentity, "the unusable GCP identity must be dropped")
		assert.Equal(t, "img:1", cfg.Image)
		assert.Equal(t, "hc", cfg.HarnessConfig)
	})

	t.Run("unknown metadata mode drops the GCP identity", func(t *testing.T) {
		for _, mode := range []string{"blocked", "Block", "sandbox", " block"} {
			cfg, err := parseAppliedConfig(`{"image":"img:1","gcpIdentity":{"metadataMode":"` + mode + `"}}`)
			require.Error(t, err, "mode %q should be rejected", mode)
			require.NotNil(t, cfg)
			assert.Nil(t, cfg.GCPIdentity, "mode %q should have been dropped", mode)
			assert.Equal(t, "img:1", cfg.Image)
		}
	})
}

// TestAgentStore_AppliedConfigValidatedOnRead exercises the same rules through
// a real round-trip, so the sanitising is pinned where callers actually meet it
// rather than only in the helper.
func TestAgentStore_AppliedConfigValidatedOnRead(t *testing.T) {
	ctx := context.Background()

	t.Run("unusable metadata mode is dropped on read", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "bad-mode")
		a.AppliedConfig = &store.AgentAppliedConfig{
			Image:       "img:1",
			GCPIdentity: &store.GCPIdentityConfig{MetadataMode: ""},
		}
		require.NoError(t, s.CreateAgent(ctx, a))

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err, "one bad field must not make the agent unreadable")
		require.NotNil(t, got.AppliedConfig)
		assert.Nil(t, got.AppliedConfig.GCPIdentity,
			"an unusable metadata mode must not reach callers; the agent falls back to the runtime default")
		assert.Equal(t, "img:1", got.AppliedConfig.Image)
	})

	t.Run("valid config is untouched", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "good-mode")
		a.AppliedConfig = &store.AgentAppliedConfig{
			GCPIdentity: &store.GCPIdentityConfig{
				MetadataMode:        store.GCPMetadataModeAssign,
				ServiceAccountEmail: "sa@x.iam.gserviceaccount.com",
			},
		}
		require.NoError(t, s.CreateAgent(ctx, a))

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.NotNil(t, got.AppliedConfig.GCPIdentity)
		assert.Equal(t, store.GCPMetadataModeAssign, got.AppliedConfig.GCPIdentity.MetadataMode)
		assert.Equal(t, "sa@x.iam.gserviceaccount.com", got.AppliedConfig.GCPIdentity.ServiceAccountEmail)
	})

	t.Run("listing survives a corrupt row", func(t *testing.T) {
		// The reason entAgentToStore logs instead of returning: a corrupt row
		// must not take the whole listing down with it.
		s, projectID := newTestAgentStore(t)
		good := makeAgent(projectID, "good-row")
		require.NoError(t, s.CreateAgent(ctx, good))
		bad := makeAgent(projectID, "corrupt-row")
		require.NoError(t, s.CreateAgent(ctx, bad))

		// Write raw invalid JSON straight past the store's own marshalling.
		require.NoError(t, s.client.Agent.UpdateOneID(uuid.MustParse(bad.ID)).
			SetAppliedConfig(`{"image": "img:1"`).Exec(ctx))

		result, err := s.ListAgents(ctx, store.AgentFilter{}, store.ListOptions{Limit: 10})
		require.NoError(t, err, "a corrupt applied_config must not break listing")
		assert.Len(t, result.Items, 2)
		for _, item := range result.Items {
			if item.ID == bad.ID {
				assert.Nil(t, item.AppliedConfig, "the corrupt config must be dropped, not half-parsed")
			}
		}
	})
}

// TestAgentStore_ExitCodeExitReason_Persistence verifies that ExitCode and
// ExitReason survive a round-trip through UpdateAgentStatus and are readable
// via GetAgent.
func TestAgentStore_ExitCodeExitReason_Persistence(t *testing.T) {
	ctx := context.Background()

	t.Run("UpdateAgentStatus sets ExitCode and ExitReason", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "exit-fields")
		require.NoError(t, s.CreateAgent(ctx, a))

		ec := 137
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:      "error",
			Activity:   "crashed",
			ExitCode:   &ec,
			ExitReason: "crashed",
		}))

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.NotNil(t, got.ExitCode, "ExitCode should be set")
		assert.Equal(t, 137, *got.ExitCode)
		assert.Equal(t, "crashed", got.ExitReason)
	})

	t.Run("ExitCode zero is persisted (clean exit)", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "exit-zero")
		require.NoError(t, s.CreateAgent(ctx, a))

		ec := 0
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:    "stopped",
			ExitCode: &ec,
		}))

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.NotNil(t, got.ExitCode, "ExitCode 0 should be persisted, not dropped")
		assert.Equal(t, 0, *got.ExitCode)
	})

	t.Run("ExitCode nil leaves field unchanged", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "exit-nil")
		require.NoError(t, s.CreateAgent(ctx, a))

		// First set an exit code
		ec := 1
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			ExitCode: &ec,
		}))

		// Then update without ExitCode — should not clear
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Activity: "working",
		}))

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.NotNil(t, got.ExitCode, "nil ExitCode in status update must not clear existing value")
		assert.Equal(t, 1, *got.ExitCode)
	})

	t.Run("ExitReason empty leaves field unchanged", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "reason-empty")
		require.NoError(t, s.CreateAgent(ctx, a))

		ec := 1
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			ExitCode:   &ec,
			ExitReason: "crashed",
		}))

		// Update with empty ExitReason — should not clear
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Activity: "working",
		}))

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "crashed", got.ExitReason, "empty ExitReason in status update must not clear existing value")
	})

	t.Run("UpdateAgent preserves ExitCode and ExitReason written by UpdateAgentStatus", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "exit-update")
		require.NoError(t, s.CreateAgent(ctx, a))

		ec := 42
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:      "error",
			Activity:   "crashed",
			ExitCode:   &ec,
			ExitReason: "limits_exceeded",
		}))

		// Stale UpdateAgent with nil ExitCode and empty ExitReason must not clobber them.
		a.ExitCode = nil
		a.ExitReason = ""
		a.TaskSummary = "metadata edit"
		require.NoError(t, s.UpdateAgent(ctx, a))

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.NotNil(t, got.ExitCode)
		assert.Equal(t, 42, *got.ExitCode)
		assert.Equal(t, "limits_exceeded", got.ExitReason)
		assert.Equal(t, "metadata edit", got.TaskSummary)
	})

	t.Run("restart clears ExitCode and ExitReason", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "exit-restart")
		a.Phase = "running"
		require.NoError(t, s.CreateAgent(ctx, a))

		// Set ExitCode=137 and ExitReason="crashed" via UpdateAgentStatus
		ec := 137
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:      "error",
			Activity:   "crashed",
			ExitCode:   &ec,
			ExitReason: "crashed",
		}))

		// Verify they were set
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.NotNil(t, got.ExitCode)
		assert.Equal(t, 137, *got.ExitCode)
		assert.Equal(t, "crashed", got.ExitReason)

		// Simulate restart: transition from error to running
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:    "running",
			Activity: "working",
		}))

		// Verify ExitCode is nil and ExitReason is "" after restart
		got, err = s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Nil(t, got.ExitCode, "ExitCode must be cleared on restart")
		assert.Equal(t, "", got.ExitReason, "ExitReason must be cleared on restart")
	})

	t.Run("UpdateAgentStatus ClearExit clears ExitCode and ExitReason", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "exit-clear")
		require.NoError(t, s.CreateAgent(ctx, a))

		ec := 42
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:      "error",
			Activity:   "crashed",
			ExitCode:   &ec,
			ExitReason: "crashed",
		}))

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.NotNil(t, got.ExitCode)
		assert.Equal(t, 42, *got.ExitCode)

		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			ClearExit: true,
		}))

		got2, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Nil(t, got2.ExitCode, "ClearExit via UpdateAgentStatus must clear ExitCode")
		assert.Equal(t, "", got2.ExitReason, "ClearExit via UpdateAgentStatus must clear ExitReason")
	})
}

// =============================================================================
// AuthorizedProjectIDs fail-closed filter (R1 — LS1 review)
// =============================================================================

// TestAgentStore_AuthorizedProjectIDs verifies that the AuthorizedProjectIDs
// store filter fails closed: empty sets, invalid UUIDs, and nil each behave as
// documented, ensuring scope-aware authorization cannot leak agents.
func TestAgentStore_AuthorizedProjectIDs(t *testing.T) {
	ctx := context.Background()

	// Seed two projects and one agent per project so we can observe filtering.
	setup := func(t *testing.T) (*AgentStore, string, string) {
		t.Helper()
		client := enttest.NewClient(t)

		projAUID := uuid.MustParse("a0000000-0000-0000-0000-000000000001")
		projBUID := uuid.MustParse("b0000000-0000-0000-0000-000000000002")

		_, err := client.Project.Create().
			SetID(projAUID).SetName("proj-a").SetSlug("proj-a").
			Save(ctx)
		require.NoError(t, err)
		_, err = client.Project.Create().
			SetID(projBUID).SetName("proj-b").SetSlug("proj-b").
			Save(ctx)
		require.NoError(t, err)

		s := NewAgentStore(client)
		aA := makeAgent(projAUID.String(), "agent-a")
		require.NoError(t, s.CreateAgent(ctx, aA))
		aB := makeAgent(projBUID.String(), "agent-b")
		require.NoError(t, s.CreateAgent(ctx, aB))

		return s, projAUID.String(), projBUID.String()
	}

	t.Run("nil applies no filter (all agents returned)", func(t *testing.T) {
		s, _, _ := setup(t)
		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: nil,
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 2, result.TotalCount, "nil AuthorizedProjectIDs must not filter")
	})

	t.Run("empty non-nil returns zero results", func(t *testing.T) {
		s, _, _ := setup(t)
		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: []string{},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 0, result.TotalCount, "empty AuthorizedProjectIDs must return zero agents")
		assert.Empty(t, result.Items)
	})

	t.Run("valid UUID returns only matching agents", func(t *testing.T) {
		s, projA, _ := setup(t)
		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: []string{projA},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 1, result.TotalCount, "should return only the agent in proj-a")
		require.Len(t, result.Items, 1)
		assert.Equal(t, projA, result.Items[0].ProjectID)
	})

	t.Run("invalid UUID returns zero results (fail closed)", func(t *testing.T) {
		s, _, _ := setup(t)
		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: []string{"not-a-uuid"},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 0, result.TotalCount, "invalid UUID must fail closed — no agents visible")
		assert.Empty(t, result.Items)
	})

	t.Run("mix of valid and invalid UUIDs returns only valid matches", func(t *testing.T) {
		s, projA, _ := setup(t)
		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: []string{projA, "garbage"},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 1, result.TotalCount, "only the valid UUID should match")
		require.Len(t, result.Items, 1)
		assert.Equal(t, projA, result.Items[0].ProjectID)
	})

	t.Run("multiple valid UUIDs returns agents from both projects", func(t *testing.T) {
		s, projA, projB := setup(t)
		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: []string{projA, projB},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 2, result.TotalCount, "both projects' agents should be returned")
	})
}

// TestAgentStore_AppliedConfigEnvSurvivesPersistence guards marshalAppliedConfig's
// alias bypass (agent_store.go): the DB column must keep storing every field of
// AppliedConfig, including Env and GITHUB_TOKEN, exactly as held in memory. The
// response-only visibility gate added to AgentAppliedConfig's own MarshalJSON
// (pkg/store/models.go) must never reach this path -- if it did, a fresh
// AgentAppliedConfig (whose gate defaults closed) would silently lose its Env
// on the next write.
func TestAgentStore_AppliedConfigEnvSurvivesPersistence(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "env-persist-1")
	a.AppliedConfig = &store.AgentAppliedConfig{
		Image: "img:1",
		Env: map[string]string{
			"PLAIN_VAR":    "plain-value",
			"GITHUB_TOKEN": "ghp_must_survive_the_round_trip",
		},
	}
	require.NoError(t, s.CreateAgent(ctx, a))

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.AppliedConfig)
	assert.Equal(t, "plain-value", got.AppliedConfig.Env["PLAIN_VAR"])
	assert.Equal(t, "ghp_must_survive_the_round_trip", got.AppliedConfig.Env["GITHUB_TOKEN"],
		"the DB column must keep the full env regardless of the response-only visibility gate")

	// UpdateAgent goes through the identical marshal path; confirm it too.
	got.AppliedConfig.Env["NEW_VAR"] = "new-value"
	require.NoError(t, s.UpdateAgent(ctx, got))

	reGot, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, reGot.AppliedConfig)
	assert.Equal(t, "new-value", reGot.AppliedConfig.Env["NEW_VAR"])
	assert.Equal(t, "ghp_must_survive_the_round_trip", reGot.AppliedConfig.Env["GITHUB_TOKEN"])
}

// TestAgentStore_InlineConfigEnvAndTelemetrySurvivePersistence extends the
// guard above to the fields that got the same default-closed response-view
// treatment as Env: InlineConfig.Env and the Telemetry cloud-export header
// map (pkg/store/models.go's redactInlineConfigForResponse). Both are nested
// inside InlineConfig (*api.ScionConfig), not on AgentAppliedConfig directly,
// so marshalAppliedConfig's alias-bypass trick has to actually reach them --
// if a nested MarshalJSON were ever added to api.ScionConfig or
// api.TelemetryConfig to do the response gating, this would catch it: that
// approach hides data from the DB column too, alias or no alias, because
// encoding/json invokes a nested type's own MarshalJSON regardless of what
// the outer type is aliased to.
func TestAgentStore_InlineConfigEnvAndTelemetrySurvivePersistence(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "inline-env-persist-1")
	a.AppliedConfig = &store.AgentAppliedConfig{
		Image: "img:1",
		Env: map[string]string{
			"PLAIN_VAR": "plain-value",
		},
		InlineConfig: &api.ScionConfig{
			Env: map[string]string{
				"INLINE_PLAIN_VAR": "inline-plain-value",
				"GITHUB_TOKEN":     "ghp_must_survive_the_round_trip",
			},
			Telemetry: &api.TelemetryConfig{
				Cloud: &api.TelemetryCloudConfig{
					Endpoint: "https://collector.example.com",
					Headers: map[string]string{
						"Authorization": "Bearer must-survive-the-round-trip",
					},
				},
			},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, a))

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.AppliedConfig)
	require.NotNil(t, got.AppliedConfig.InlineConfig)
	assert.Equal(t, "inline-plain-value", got.AppliedConfig.InlineConfig.Env["INLINE_PLAIN_VAR"])
	assert.Equal(t, "ghp_must_survive_the_round_trip", got.AppliedConfig.InlineConfig.Env["GITHUB_TOKEN"],
		"the DB column must keep InlineConfig.Env in full, regardless of the response-only visibility gate")
	require.NotNil(t, got.AppliedConfig.InlineConfig.Telemetry)
	require.NotNil(t, got.AppliedConfig.InlineConfig.Telemetry.Cloud)
	assert.Equal(t, "Bearer must-survive-the-round-trip", got.AppliedConfig.InlineConfig.Telemetry.Cloud.Headers["Authorization"],
		"the DB column must keep the telemetry header map in full, regardless of the response-only visibility gate")

	// UpdateAgent goes through the identical marshal path; confirm it too.
	got.AppliedConfig.InlineConfig.Env["NEW_INLINE_VAR"] = "new-inline-value"
	require.NoError(t, s.UpdateAgent(ctx, got))

	reGot, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, reGot.AppliedConfig)
	require.NotNil(t, reGot.AppliedConfig.InlineConfig)
	assert.Equal(t, "new-inline-value", reGot.AppliedConfig.InlineConfig.Env["NEW_INLINE_VAR"])
	assert.Equal(t, "ghp_must_survive_the_round_trip", reGot.AppliedConfig.InlineConfig.Env["GITHUB_TOKEN"])
	require.NotNil(t, reGot.AppliedConfig.InlineConfig.Telemetry)
	require.NotNil(t, reGot.AppliedConfig.InlineConfig.Telemetry.Cloud)
	assert.Equal(t, "Bearer must-survive-the-round-trip", reGot.AppliedConfig.InlineConfig.Telemetry.Cloud.Headers["Authorization"])
}

// TestAgentStore_GenerationAndReincarnationState covers the agent-reincarnate
// schema addition (design ptone/scion#1821): a new agent always starts at
// generation 1 with no reincarnation in flight, and both fields round-trip
// through UpdateAgent — the reincarnate worker's persistence path.
func TestAgentStore_GenerationAndReincarnationState(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "reincarnate-1")
	// A caller-supplied Generation must not survive create: a freshly
	// created agent is always generation 1.
	a.Generation = 99
	require.NoError(t, s.CreateAgent(ctx, a))
	assert.Equal(t, 1, a.Generation, "a new agent must always start at generation 1")

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Generation)
	assert.Equal(t, "", got.ReincarnationState, "no reincarnation in flight for a new agent")

	// The reincarnate worker marks a reincarnation in flight...
	got.ReincarnationState = store.ReincarnationStatePending
	require.NoError(t, s.UpdateAgent(ctx, got))

	reread, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ReincarnationStatePending, reread.ReincarnationState)
	assert.Equal(t, 1, reread.Generation, "generation is untouched while a reincarnation is only pending")

	// ...and on completion, increments Generation and clears the state.
	reread.Generation = 2
	reread.ReincarnationState = store.ReincarnationStateNone
	require.NoError(t, s.UpdateAgent(ctx, reread))

	final, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, final.Generation)
	assert.Equal(t, "", final.ReincarnationState)
}

// TestListAgentsWithStaleNonTerminalReincarnationState_ExcludesAgentWithNonTerminalRecord
// is the design §3.4 Amendment A6.6/A7 regression test for the
// backstop's "no non-terminal record" condition: an agent that LOOKS
// orphaned by its own stale clock must still be excluded if it has a fresh,
// genuinely in-flight AgentReincarnation record — that agent belongs to the
// main record-side sweep (and sweepFailStaleRecord's rec.State-based restore
// decision), not this fallback. Only a stale agent with NO matching
// non-terminal record at all is a true orphan.
func TestListAgentsWithStaleNonTerminalReincarnationState_ExcludesAgentWithNonTerminalRecord(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	recStore := NewAgentReincarnationStore(s.client)
	cutoff := time.Now()

	// Orphan: stale clock, no record at all — must be included.
	orphan := makeAgent(projectID, "backstop-orphan")
	orphan.ReincarnationState = store.ReincarnationStateStarting
	require.NoError(t, s.CreateAgent(ctx, orphan))
	staleClock := time.Now().Add(-time.Hour)
	orphan.ReincarnationUpdatedAt = &staleClock
	require.NoError(t, s.UpdateAgent(ctx, orphan))

	// Not an orphan: an equally stale clock, but a FRESH non-terminal record
	// still exists — the main record-side sweep owns this one.
	owned := makeAgent(projectID, "backstop-owned-by-record")
	owned.ReincarnationState = store.ReincarnationStateProvisioning
	require.NoError(t, s.CreateAgent(ctx, owned))
	owned.ReincarnationUpdatedAt = &staleClock
	require.NoError(t, s.UpdateAgent(ctx, owned))
	require.NoError(t, recStore.CreateAgentReincarnation(ctx, &store.AgentReincarnation{
		AgentID: owned.ID, FromGeneration: 1, ToGeneration: 2, State: store.AgentReincarnationStateProvisioning,
	}))

	got, err := s.ListAgentsWithStaleNonTerminalReincarnationState(ctx, cutoff)
	require.NoError(t, err)
	ids := make(map[string]bool, len(got))
	for _, a := range got {
		ids[a.ID] = true
	}
	assert.True(t, ids[orphan.ID], "a stale agent with no matching record must be included")
	assert.False(t, ids[owned.ID], "a stale agent with a fresh non-terminal record must be excluded")
}

// TestListAgentsWithStaleNonTerminalReincarnationState_ExcludesSoftDeletedAndCompletedAhead
// covers ptone/scion#10731 (D1a): soft-deleted agents are excluded so the
// orphan sweep does not retry them forever, and agents with a completed
// reincarnation record ahead of their stored generation are excluded so the
// orphan sweep does not clobber a live, completed reincarnation whose agent
// bookkeeping write has not landed yet.
func TestListAgentsWithStaleNonTerminalReincarnationState_ExcludesSoftDeletedAndCompletedAhead(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	recStore := NewAgentReincarnationStore(s.client)
	cutoff := time.Now()
	staleClock := time.Now().Add(-time.Hour)

	// Soft-deleted orphan: must be excluded.
	deletedOrphan := makeAgent(projectID, "backstop-soft-deleted-orphan")
	deletedOrphan.ReincarnationState = store.ReincarnationStateStarting
	require.NoError(t, s.CreateAgent(ctx, deletedOrphan))
	deletedOrphan.ReincarnationUpdatedAt = &staleClock
	require.NoError(t, s.UpdateAgent(ctx, deletedOrphan))
	deletedAt := time.Now()
	n, err := s.UpdateAgentDeletion(ctx, deletedOrphan.ID, store.DeletionPredicate{}, store.DeletionFields{DeletedAt: &deletedAt})
	require.NoError(t, err)
	require.Equal(t, 1, n)
	softDeleted, err := s.GetAgent(ctx, deletedOrphan.ID)
	require.NoError(t, err)
	require.False(t, softDeleted.DeletedAt.IsZero(), "agent must be soft-deleted")

	// Live agent at gen 1 whose record freshly reached completed (to_gen=2,
	// completed_at >= cutoff): must be excluded so the live worker can finish
	// persisting the agent completion write.
	freshCompletedAt := cutoff.Add(time.Second)
	completedAhead := makeAgent(projectID, "backstop-completed-ahead")
	completedAhead.Generation = 1
	completedAhead.ReincarnationState = store.ReincarnationStateStarting
	require.NoError(t, s.CreateAgent(ctx, completedAhead))
	completedAhead.ReincarnationUpdatedAt = &staleClock
	require.NoError(t, s.UpdateAgent(ctx, completedAhead))
	require.NoError(t, recStore.CreateAgentReincarnation(ctx, &store.AgentReincarnation{
		AgentID: completedAhead.ID, FromGeneration: 1, ToGeneration: 2, State: store.AgentReincarnationStateCompleted, CompletedAt: &freshCompletedAt,
	}))

	// Live agent at gen 1 whose completed record (to_gen=2) is ALSO stale
	// (completed_at < cutoff): the worker died or failed before writing the
	// agent row, so Pass 2 must see it to roll it forward instead of wedging
	// the agent forever (ptone/scion#10731 R1).
	staleCompletedAt := cutoff.Add(-30 * time.Minute)
	staleCompletedAhead := makeAgent(projectID, "backstop-stale-completed-ahead")
	staleCompletedAhead.Generation = 1
	staleCompletedAhead.ReincarnationState = store.ReincarnationStateStarting
	require.NoError(t, s.CreateAgent(ctx, staleCompletedAhead))
	staleCompletedAhead.ReincarnationUpdatedAt = &staleClock
	require.NoError(t, s.UpdateAgent(ctx, staleCompletedAhead))
	require.NoError(t, recStore.CreateAgentReincarnation(ctx, &store.AgentReincarnation{
		AgentID: staleCompletedAhead.ID, FromGeneration: 1, ToGeneration: 2, State: store.AgentReincarnationStateCompleted, CompletedAt: &staleCompletedAt,
	}))

	// Live agent at gen 2 with only an older completed record (to_gen=2) and
	// a stale non-terminal state (from a later orphaned migration): must still
	// be included.
	gen2Orphan := makeAgent(projectID, "backstop-gen2-orphan")
	gen2Orphan.ReincarnationState = store.ReincarnationStateProvisioning
	require.NoError(t, s.CreateAgent(ctx, gen2Orphan))
	gen2Orphan.Generation = 2
	gen2Orphan.ReincarnationUpdatedAt = &staleClock
	require.NoError(t, s.UpdateAgent(ctx, gen2Orphan))
	require.NoError(t, recStore.CreateAgentReincarnation(ctx, &store.AgentReincarnation{
		AgentID: gen2Orphan.ID, FromGeneration: 1, ToGeneration: 2, State: store.AgentReincarnationStateCompleted,
	}))

	got, err := s.ListAgentsWithStaleNonTerminalReincarnationState(ctx, cutoff)
	require.NoError(t, err)
	ids := make(map[string]bool, len(got))
	for _, a := range got {
		ids[a.ID] = true
	}
	assert.False(t, ids[deletedOrphan.ID], "soft-deleted orphan must be excluded")
	assert.False(t, ids[completedAhead.ID], "agent with fresh completed record ahead of its generation must be excluded")
	assert.True(t, ids[staleCompletedAhead.ID], "agent with stale completed record ahead of its generation must be included for roll-forward")
	assert.True(t, ids[gen2Orphan.ID], "live orphan at gen 2 with only a prior gen-2 completed record must be included")
}

// TestAgentStore_HarnessConfigFilter verifies filtering agents by the
// harness_config shadow column (pkg/ent/schema/agent.go), which
// CreateAgent/UpdateAgent keep in sync with the top-level
// AppliedConfig.HarnessConfig (ptone/scion#2146). These tests execute the
// real predicate (agent.HarnessConfigEQ) via ListAgents, not a
// hand-simulation of it.
func TestAgentStore_HarnessConfigFilter(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	claude := makeAgent(projectID, "claude-agent")
	claude.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "claude"}
	require.NoError(t, s.CreateAgent(ctx, claude))

	gemini := makeAgent(projectID, "gemini-agent")
	gemini.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "gemini"}
	require.NoError(t, s.CreateAgent(ctx, gemini))

	none := makeAgent(projectID, "no-config-agent")
	require.NoError(t, s.CreateAgent(ctx, none))

	byClaude, err := s.ListAgents(ctx, store.AgentFilter{HarnessConfig: "claude"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, byClaude.TotalCount)
	require.Len(t, byClaude.Items, 1)
	assert.Equal(t, claude.ID, byClaude.Items[0].ID)

	byGemini, err := s.ListAgents(ctx, store.AgentFilter{HarnessConfig: "gemini"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, byGemini.TotalCount)
	require.Len(t, byGemini.Items, 1)
	assert.Equal(t, gemini.ID, byGemini.Items[0].ID)

	noMatch, err := s.ListAgents(ctx, store.AgentFilter{HarnessConfig: "codex"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, noMatch.TotalCount)
	assert.Empty(t, noMatch.Items)

	// Unfiltered listing still returns all three, including the agent with no
	// applied_config at all (must not error on a NULL/empty column).
	all, err := s.ListAgents(ctx, store.AgentFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 3, all.TotalCount)
}

func TestEntAgentToStore_PopulatesHarnessConfigOnUnparsableAppliedConfig(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	shell := makeAgent(projectID, "shell-corrupt-applied")
	shell.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "shell"}
	require.NoError(t, s.CreateAgent(ctx, shell))

	// Corrupt the JSON blob directly while keeping the indexed harness_config column intact.
	uid := uuid.MustParse(shell.ID)
	_, err := s.client.Agent.UpdateOneID(uid).SetAppliedConfig("{not json").Save(ctx)
	require.NoError(t, err)

	loaded, err := s.GetAgent(ctx, shell.ID)
	require.NoError(t, err)
	assert.Nil(t, loaded.AppliedConfig, "unparsable applied_config must decode to nil")
	assert.Equal(t, "shell", loaded.HarnessConfig, "HarnessConfig must be populated from the indexed harness_config column")

	// A subsequent whole-row UpdateAgent on the loaded struct (AppliedConfig=nil)
	// must not erase the indexed harness_config shell marker.
	loaded.Message = "routine status update"
	require.NoError(t, s.UpdateAgent(ctx, loaded))

	reloaded, err := s.GetAgent(ctx, shell.ID)
	require.NoError(t, err)
	assert.Equal(t, "shell", reloaded.HarnessConfig, "UpdateAgent must preserve the shell marker when AppliedConfig is nil")

	// UpdateAgentConfig with applied == nil (e.g. pending-config discard on a
	// row whose applied_config failed to parse) must also leave harness_config
	// untouched.
	_, err = s.UpdateAgentConfig(ctx, shell.ID, reloaded.StateVersion, nil, nil)
	require.NoError(t, err)

	afterConfigUpdate, err := s.GetAgent(ctx, shell.ID)
	require.NoError(t, err)
	assert.Equal(t, "shell", afterConfigUpdate.HarnessConfig, "UpdateAgentConfig(applied=nil) must preserve the shell marker")
}

func TestApplySucceededAgentInfo_PreservesShellHarnessConfig(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	shell := makeAgent(projectID, "shell-launch-report")
	shell.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "shell"}
	require.NoError(t, s.CreateAgent(ctx, shell))

	uid := uuid.MustParse(shell.ID)
	current, err := s.client.Agent.Get(ctx, uid)
	require.NoError(t, err)

	upd := s.client.Agent.UpdateOneID(uid)
	applySucceededAgentInfo(upd, current, store.LaunchReport{
		AgentConfig: store.BrokerAgentConfig{
			HarnessConfig: "claude",
			Image:         "scion-base:latest",
		},
	})
	_, err = upd.Save(ctx)
	require.NoError(t, err)

	loaded, err := s.GetAgent(ctx, shell.ID)
	require.NoError(t, err)
	assert.Equal(t, "shell", loaded.HarnessConfig, "broker launch report must not overwrite indexed shell harness_config")
	require.NotNil(t, loaded.AppliedConfig)
	assert.Equal(t, "shell", loaded.AppliedConfig.HarnessConfig, "broker launch report must not overwrite AppliedConfig.HarnessConfig on a shell agent")
	assert.Equal(t, "scion-base:latest", loaded.AppliedConfig.Image, "non-harness fields from broker launch report must still apply")
}

// TestAgentStore_HarnessConfigFilter_NoEnv is an explicit no-env-field case:
// with no Env map at all, filtering by HarnessConfig must still match
// exactly the top-level value and nothing else.
func TestAgentStore_HarnessConfigFilter_NoEnv(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "no-env-agent")
	a.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "claude"}
	require.NoError(t, s.CreateAgent(ctx, a))

	result, err := s.ListAgents(ctx, store.AgentFilter{HarnessConfig: "claude"}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, result.Items, 1)
	assert.Equal(t, a.ID, result.Items[0].ID)
}

// TestAgentStore_HarnessConfigFilter_CreateInputsDivergence covers an agent
// whose live, top-level HarnessConfig ("gemini") differs from
// CreateInputs.HarnessConfig ("claude") — reachable in production because
// the broker overwrites AppliedConfig.HarnessConfig after create
// (pkg/hub/httpdispatcher.go) while CreateInputs stays frozen at the
// create-time value. Filtering by "claude" must NOT match this agent;
// filtering by "gemini" must.
func TestAgentStore_HarnessConfigFilter_CreateInputsDivergence(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "diverged-agent")
	a.AppliedConfig = &store.AgentAppliedConfig{
		HarnessConfig: "gemini",
		CreateInputs:  &store.AgentCreateInputs{HarnessConfig: "claude"},
	}
	require.NoError(t, s.CreateAgent(ctx, a))

	byCreateInputsValue, err := s.ListAgents(ctx, store.AgentFilter{HarnessConfig: "claude"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, byCreateInputsValue.Items,
		"CreateInputs.HarnessConfig must never match — only the live, top-level value does")

	byLiveValue, err := s.ListAgents(ctx, store.AgentFilter{HarnessConfig: "gemini"}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, byLiveValue.Items, 1)
	assert.Equal(t, a.ID, byLiveValue.Items[0].ID)
}

// TestAgentStore_HarnessConfigFilter_TolerantOfCorruptRow covers: a corrupt
// applied_config row (a plain Ent field.Text column, not schema-validated
// JSON) must not break a HarnessConfig-filtered query. With the harness_config
// shadow column, this is now trivially true rather than merely
// guard-verified: the filter predicate (agent.HarnessConfigEQ) never reads
// applied_config at all, so a corrupt applied_config value simply can't
// reach the query — it can only ever affect whether the shadow column was
// populated in the first place (see BackfillHarnessConfigColumn's own
// corrupt-row handling for the backfill path).
func TestAgentStore_HarnessConfigFilter_TolerantOfCorruptRow(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	claude := makeAgent(projectID, "claude-agent-corrupt-test")
	claude.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "claude"}
	require.NoError(t, s.CreateAgent(ctx, claude))

	corrupt := makeAgent(projectID, "corrupt-applied-config-agent")
	corrupt.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "gemini"}
	require.NoError(t, s.CreateAgent(ctx, corrupt))

	// Corrupt the row's applied_config directly at the column level, leaving
	// harness_config (already set to "gemini" at create time) untouched —
	// exactly like production data whose applied_config was hand-edited or
	// written by a stricter/older writer, but whose harness_config shadow
	// column was already correctly populated.
	corruptUID, err := uuid.Parse(corrupt.ID)
	require.NoError(t, err)
	_, err = s.client.Agent.UpdateOneID(corruptUID).SetAppliedConfig("{not json").Save(ctx)
	require.NoError(t, err)

	result, err := s.ListAgents(ctx, store.AgentFilter{HarnessConfig: "claude"}, store.ListOptions{})
	require.NoError(t, err, "a corrupt applied_config row on an unrelated agent must not fail the whole query")
	require.Len(t, result.Items, 1)
	assert.Equal(t, claude.ID, result.Items[0].ID)

	// The corrupt-applied_config row's harness_config column is untouched by
	// the corruption (it's a separate column) and still filters correctly.
	byCorruptRowsHarness, err := s.ListAgents(ctx, store.AgentFilter{HarnessConfig: "gemini"}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, byCorruptRowsHarness.Items, 1)
	assert.Equal(t, corrupt.ID, byCorruptRowsHarness.Items[0].ID)

	// The unfiltered listing already tolerated a corrupt applied_config
	// (parseAppliedConfig logs and continues) — confirm that still holds.
	all, err := s.ListAgents(ctx, store.AgentFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, all.TotalCount)
}

// TestAgentStore_RequestedOwnerIDFilter verifies that RequestedOwnerID is a
// plain AND filter, independent of the OwnerID/MemberOrOwnerProjectIDs
// OR-based Mine/Shared classification (ptone/scion#2146). This is the
// regression the field exists to prevent: if a caller-supplied owner filter
// were folded into that OR clause instead, combining it with a "mine"-style
// classification would silently widen results to every agent in the
// classification's owned/member projects, not just the ones actually owned
// by the requested principal.
func TestAgentStore_RequestedOwnerIDFilter(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	ownerA := uuid.NewString()
	ownerB := uuid.NewString()

	a1 := makeAgent(projectID, "owner-a-1")
	a1.OwnerID = ownerA
	require.NoError(t, s.CreateAgent(ctx, a1))

	a2 := makeAgent(projectID, "owner-a-2")
	a2.OwnerID = ownerA
	require.NoError(t, s.CreateAgent(ctx, a2))

	b1 := makeAgent(projectID, "owner-b-1")
	b1.OwnerID = ownerB
	require.NoError(t, s.CreateAgent(ctx, b1))

	// Plain RequestedOwnerID: only ownerA's agents.
	byOwner, err := s.ListAgents(ctx, store.AgentFilter{RequestedOwnerID: ownerA}, store.ListOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{a1.ID, a2.ID}, ids(byOwner.Items))

	// Combined with MemberOrOwnerProjectIDs (the "mine" OR-branch), the
	// RequestedOwnerID restriction to ownerB must still AND — not fall into
	// the OR — so agents owned by ownerA in the same project are excluded
	// even though the project itself is in MemberOrOwnerProjectIDs.
	combined, err := s.ListAgents(ctx, store.AgentFilter{
		MemberOrOwnerProjectIDs: []string{projectID},
		RequestedOwnerID:        ownerB,
	}, store.ListOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{b1.ID}, ids(combined.Items),
		"RequestedOwnerID must AND with MemberOrOwnerProjectIDs, not OR into it")

	none, err := s.ListAgents(ctx, store.AgentFilter{RequestedOwnerID: uuid.NewString()}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, none.Items)
}

// TestAgentStore_IDsFilter verifies the IDs restriction backing relationship
// queries such as CLI --ancestors (ptone/scion#2146): nil means unrestricted,
// an empty non-nil slice fails closed to zero rows (mirroring
// AuthorizedProjectIDs). In production, "skip entries that are users, not
// agents" falls out for free because a user ID — a perfectly valid UUID —
// simply matches no row in the agents table; the test below additionally
// checks a genuinely malformed (non-UUID) entry, which parseUUIDList drops
// rather than erroring on, as a separate defensive fallback for corrupt data.
func TestAgentStore_IDsFilter(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a1 := makeAgent(projectID, "ids-1")
	require.NoError(t, s.CreateAgent(ctx, a1))
	a2 := makeAgent(projectID, "ids-2")
	require.NoError(t, s.CreateAgent(ctx, a2))

	t.Run("nil applies no restriction", func(t *testing.T) {
		result, err := s.ListAgents(ctx, store.AgentFilter{IDs: nil}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 2, result.TotalCount)
	})

	t.Run("empty non-nil returns zero results", func(t *testing.T) {
		result, err := s.ListAgents(ctx, store.AgentFilter{IDs: []string{}}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 0, result.TotalCount)
		assert.Empty(t, result.Items)
	})

	t.Run("matching ID returns only that agent", func(t *testing.T) {
		result, err := s.ListAgents(ctx, store.AgentFilter{IDs: []string{a1.ID}}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, result.Items, 1)
		assert.Equal(t, a1.ID, result.Items[0].ID)
	})

	t.Run("mix of agent ID and a real user ID (valid UUID, no agent row) skips the latter", func(t *testing.T) {
		// This is the actual production path "skip entries that are users,
		// not agents" takes: a user ID is a perfectly valid UUID, it just
		// never matches any row in the agents table. The malformed,
		// non-UUID entry below exercises the separate parseUUIDList drop
		// path instead.
		result, err := s.ListAgents(ctx, store.AgentFilter{IDs: []string{a1.ID, uuid.NewString()}}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, result.Items, 1)
		assert.Equal(t, a1.ID, result.Items[0].ID)
	})

	t.Run("mix of agent ID and a genuinely malformed (non-UUID) entry skips the latter", func(t *testing.T) {
		// Distinct from the case above: this exercises parseUUIDList's
		// drop-on-parse-failure fallback for corrupt data, not the normal
		// user-ID-in-Ancestry path.
		result, err := s.ListAgents(ctx, store.AgentFilter{IDs: []string{a1.ID, "not-a-uuid-at-all"}}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, result.Items, 1)
		assert.Equal(t, a1.ID, result.Items[0].ID)
	})

	t.Run("all invalid IDs fail closed to zero rows", func(t *testing.T) {
		result, err := s.ListAgents(ctx, store.AgentFilter{IDs: []string{"garbage-1", "garbage-2"}}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 0, result.TotalCount)
	})

	t.Run("multiple valid IDs return all matches", func(t *testing.T) {
		result, err := s.ListAgents(ctx, store.AgentFilter{IDs: []string{a1.ID, a2.ID}}, store.ListOptions{})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{a1.ID, a2.ID}, ids(result.Items))
	})
}

// TestAgentStore_LineageRootIDFilter verifies LineageRootID returns the root
// itself plus all of its transitive descendants (ptone/scion#2146), backing
// CLI --lineage. The root is resolved client-side; this only exercises the
// store's OR(id==root, ancestry contains root) predicate.
func TestAgentStore_LineageRootIDFilter(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	root := makeAgent(projectID, "lineage-root")
	require.NoError(t, s.CreateAgent(ctx, root))

	child := makeAgent(projectID, "lineage-child")
	child.Ancestry = []string{root.ID}
	require.NoError(t, s.CreateAgent(ctx, child))

	grandchild := makeAgent(projectID, "lineage-grandchild")
	grandchild.Ancestry = []string{root.ID, child.ID}
	require.NoError(t, s.CreateAgent(ctx, grandchild))

	unrelated := makeAgent(projectID, "lineage-unrelated")
	require.NoError(t, s.CreateAgent(ctx, unrelated))

	result, err := s.ListAgents(ctx, store.AgentFilter{LineageRootID: root.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{root.ID, child.ID, grandchild.ID}, ids(result.Items),
		"lineage must include the root itself plus every transitive descendant, and nothing unrelated")

	t.Run("root with no descendants returns just the root", func(t *testing.T) {
		lonely := makeAgent(projectID, "lineage-lonely")
		require.NoError(t, s.CreateAgent(ctx, lonely))

		result, err := s.ListAgents(ctx, store.AgentFilter{LineageRootID: lonely.ID}, store.ListOptions{})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{lonely.ID}, ids(result.Items))
	})

	t.Run("a root ID matching nobody returns zero rows", func(t *testing.T) {
		result, err := s.ListAgents(ctx, store.AgentFilter{LineageRootID: uuid.NewString()}, store.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, result.Items)
	})

	t.Run("root can be a user ID (never matches IDEQ, only ancestryContains)", func(t *testing.T) {
		userRoot := uuid.NewString()
		userChild := makeAgent(projectID, "lineage-user-child")
		userChild.Ancestry = []string{userRoot}
		require.NoError(t, s.CreateAgent(ctx, userChild))

		result, err := s.ListAgents(ctx, store.AgentFilter{LineageRootID: userRoot}, store.ListOptions{})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{userChild.ID}, ids(result.Items),
			"a user-ID root never matches any agent's ID, but still surfaces its descendants")
	})
}

// TestAgentStore_LineageRootIDFilter_AgreesWithCascadeMessageModeQuery pins
// ptone's explicit requirement that --lineage's predicate cannot drift from
// cascadeMessageMode's (pkg/hub/handlers_agent_message_mode.go): both must
// identify the same descendant set for the same root. cascadeMessageMode
// queries AgentFilter{ProjectID, AncestorID: root.ID} and handles the root
// itself separately (skipping it in the loop); LineageRootID is exactly
// {root} UNION that same AncestorID query. This test proves the union holds
// exactly, so a future change to either query shape that breaks the
// agreement fails here first.
func TestAgentStore_LineageRootIDFilter_AgreesWithCascadeMessageModeQuery(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	root := makeAgent(projectID, "cascade-agree-root")
	require.NoError(t, s.CreateAgent(ctx, root))

	child := makeAgent(projectID, "cascade-agree-child")
	child.Ancestry = []string{root.ID}
	require.NoError(t, s.CreateAgent(ctx, child))

	grandchild := makeAgent(projectID, "cascade-agree-grandchild")
	grandchild.Ancestry = []string{root.ID, child.ID}
	require.NoError(t, s.CreateAgent(ctx, grandchild))

	unrelated := makeAgent(projectID, "cascade-agree-unrelated")
	require.NoError(t, s.CreateAgent(ctx, unrelated))

	// The exact query shape cascadeMessageMode uses to find descendants to
	// cascade a mode change to (root excluded — it is updated separately by
	// that function's caller).
	cascadeDescendants, err := s.ListAgents(ctx, store.AgentFilter{
		ProjectID:  projectID,
		AncestorID: root.ID,
	}, store.ListOptions{Limit: 1000})
	require.NoError(t, err)

	lineage, err := s.ListAgents(ctx, store.AgentFilter{LineageRootID: root.ID}, store.ListOptions{})
	require.NoError(t, err)

	wantLineageIDs := append([]string{root.ID}, ids(cascadeDescendants.Items)...)
	assert.ElementsMatch(t, wantLineageIDs, ids(lineage.Items),
		"--lineage must equal {root} UNION cascadeMessageMode's descendant query — they must not drift apart")
}

// TestAgentStore_NoWidening_NewFiltersRespectAuthorizedProjectIDs is the
// regression test ptone/scion#2146 calls for explicitly: the new ownerId,
// ancestorId, and IDs (relationship) filters must never widen the listable
// set beyond what AuthorizedProjectIDs already scoped. An agent in an
// unauthorized project stays hidden even when it also matches AncestorID,
// RequestedOwnerID, or an explicit IDs restriction — because every predicate
// in agentFilterPredicates is combined with AND at the query level, never OR.
func TestAgentStore_NoWidening_NewFiltersRespectAuthorizedProjectIDs(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)

	authorizedProjectUID := uuid.MustParse("c0000000-0000-0000-0000-000000000001")
	unauthorizedProjectUID := uuid.MustParse("d0000000-0000-0000-0000-000000000002")
	_, err := client.Project.Create().
		SetID(authorizedProjectUID).SetName("authorized").SetSlug("authorized").
		Save(ctx)
	require.NoError(t, err)
	_, err = client.Project.Create().
		SetID(unauthorizedProjectUID).SetName("unauthorized").SetSlug("unauthorized").
		Save(ctx)
	require.NoError(t, err)

	s := NewAgentStore(client)

	sharedOwner := uuid.NewString()
	sharedAncestor := "shared-ancestor"

	visible := makeAgent(authorizedProjectUID.String(), "visible")
	visible.OwnerID = sharedOwner
	visible.Ancestry = []string{sharedAncestor}
	require.NoError(t, s.CreateAgent(ctx, visible))

	// hidden matches every new filter's value, but lives in a project outside
	// AuthorizedProjectIDs. It must never appear in a result that carries
	// AuthorizedProjectIDs, no matter which new filter is combined with it.
	hidden := makeAgent(unauthorizedProjectUID.String(), "hidden")
	hidden.OwnerID = sharedOwner
	hidden.Ancestry = []string{sharedAncestor}
	require.NoError(t, s.CreateAgent(ctx, hidden))

	authorizedScope := []string{authorizedProjectUID.String()}

	t.Run("ancestorId does not resurrect an unauthorized-project agent", func(t *testing.T) {
		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: authorizedScope,
			AncestorID:           sharedAncestor,
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{visible.ID}, ids(result.Items))
	})

	t.Run("ownerId does not resurrect an unauthorized-project agent", func(t *testing.T) {
		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: authorizedScope,
			RequestedOwnerID:     sharedOwner,
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{visible.ID}, ids(result.Items))
	})

	t.Run("an explicit IDs restriction naming the hidden agent still excludes it", func(t *testing.T) {
		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: authorizedScope,
			IDs:                  []string{visible.ID, hidden.ID},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{visible.ID}, ids(result.Items),
			"IDs must intersect with AuthorizedProjectIDs, never bypass it")
	})

	t.Run("lineageRootId naming the hidden agent as root does not reveal it", func(t *testing.T) {
		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: authorizedScope,
			LineageRootID:        hidden.ID,
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, result.Items,
			"an unauthorized agent used as the lineage root must not be revealed, even as the root itself")
	})

	t.Run("lineageRootId set to a shared ancestor does not resurrect the hidden descendant", func(t *testing.T) {
		// Ancestry is fixed at creation (UpdateAgent never touches it), so
		// this needs its own fixtures rather than mutating visible/hidden.
		sharedRoot := uuid.NewString()
		visibleDescendant := makeAgent(authorizedProjectUID.String(), "visible-descendant")
		visibleDescendant.Ancestry = []string{sharedRoot}
		require.NoError(t, s.CreateAgent(ctx, visibleDescendant))

		hiddenDescendant := makeAgent(unauthorizedProjectUID.String(), "hidden-descendant")
		hiddenDescendant.Ancestry = []string{sharedRoot}
		require.NoError(t, s.CreateAgent(ctx, hiddenDescendant))

		result, err := s.ListAgents(ctx, store.AgentFilter{
			AuthorizedProjectIDs: authorizedScope,
			LineageRootID:        sharedRoot,
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{visibleDescendant.ID}, ids(result.Items))
	})
}

func TestUpdateAgentStatus_ClearMessageIf(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := makeAgent(projectID, "clear-message-if")
	require.NoError(t, s.CreateAgent(ctx, a))

	const notice = "Stop queued: broker offline."
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Message: notice}))

	// A different value leaves the message in place.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		ContainerStatus: "stopped",
		ClearMessageIf:  "some other notice",
	}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, notice, got.Message)
	assert.Equal(t, "stopped", got.ContainerStatus)

	// The matching value clears it.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{ClearMessageIf: notice}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Empty(t, got.Message)

	// An explicit message in the same update wins.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Message: notice}))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Message: "newer", ClearMessageIf: notice}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "newer", got.Message)
}

func TestUpdateAgentStatus_ContainerStatusIfAndRuntimeStateIf(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := makeAgent(projectID, "conditional-echo-fields")
	require.NoError(t, s.CreateAgent(ctx, a))

	// Security: json:"-" prevents external callers from setting either
	// precondition via JSON under any casing.
	var decoded store.AgentStatusUpdate
	require.NoError(t, json.Unmarshal([]byte(`{
		"containerStatus": "running",
		"runtimeState": "container:1",
		"containerStatusIf": "stopped",
		"ContainerStatusIf": "stopped",
		"container_status_if": "stopped",
		"runtimeStateIf": "container:0",
		"RuntimeStateIf": "container:0",
		"runtime_state_if": "container:0"
	}`), &decoded))
	assert.Equal(t, "running", decoded.ContainerStatus)
	assert.Equal(t, "container:1", decoded.RuntimeState)
	assert.Nil(t, decoded.ContainerStatusIf, "ContainerStatusIf must not be settable via JSON")
	assert.Nil(t, decoded.RuntimeStateIf, "RuntimeStateIf must not be settable via JSON")

	strPtr := func(v string) *string { return &v }

	// Initial empty values: matching "" pointer applies both fields.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		ContainerStatus:   "Up 1 hour",
		ContainerStatusIf: strPtr(""),
		RuntimeState:      "container:old",
		RuntimeStateIf:    strPtr(""),
	}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "Up 1 hour", got.ContainerStatus)
	assert.Equal(t, "container:old", got.RuntimeState)

	// Mismatched "" pointer preserves existing non-empty values.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		ContainerStatus:   "Up 1 second",
		ContainerStatusIf: strPtr(""),
		RuntimeState:      "container:new",
		RuntimeStateIf:    strPtr(""),
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "Up 1 hour", got.ContainerStatus)
	assert.Equal(t, "container:old", got.RuntimeState)

	// Partial match: matching ContainerStatusIf applies ContainerStatus while
	// mismatched RuntimeStateIf preserves RuntimeState (and ClearMessageIf still works).
	const notice = "migrating"
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Message: notice}))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		ContainerStatus:   "Up 2 seconds",
		ContainerStatusIf: strPtr("Up 1 hour"),
		RuntimeState:      "container:new",
		RuntimeStateIf:    strPtr("container:wrong"),
		ClearMessageIf:    notice,
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "Up 2 seconds", got.ContainerStatus)
	assert.Equal(t, "container:old", got.RuntimeState)
	assert.Empty(t, got.Message)

	// Reverse partial match: mismatched ContainerStatusIf preserves ContainerStatus
	// while matching RuntimeStateIf applies RuntimeState.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		ContainerStatus:   "Up 9 seconds",
		ContainerStatusIf: strPtr("Up 1 hour"),
		RuntimeState:      "container:new",
		RuntimeStateIf:    strPtr("container:old"),
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "Up 2 seconds", got.ContainerStatus)
	assert.Equal(t, "container:new", got.RuntimeState)

	// Nil pointers write unconditionally (existing behavior).
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		ContainerStatus: "Up 10 seconds",
		RuntimeState:    "container:latest",
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "Up 10 seconds", got.ContainerStatus)
	assert.Equal(t, "container:latest", got.RuntimeState)

	// Defensive guard (m7): a mismatched ContainerStatusIf on a phase
	// transition across PhaseAtRest must NOT fall through into
	// containerStatusOutlived and wipe current.ContainerStatus.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:           string(state.PhaseRunning),
		ContainerStatus: "Up 10 seconds",
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:             string(state.PhaseStopped),
		ContainerStatus:   "Up 1 second",
		ContainerStatusIf: strPtr("Up 99 seconds"),
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), got.Phase)
	assert.Equal(t, "Up 10 seconds", got.ContainerStatus,
		"mismatched ContainerStatusIf must not fall through to containerStatusOutlived")

	// Defensive guard (m8): a rejected stop_queued write (mismatched
	// ContainerStatusIf) must NOT clear an active idle-suspend claim.
	claimUntil := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
	_, err = s.client.Agent.UpdateOneID(uuid.MustParse(a.ID)).
		SetIdleSuspendClaimUntil(claimUntil).
		SetAutoSuspendClaimReason("idle").
		Save(ctx)
	require.NoError(t, err)

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		ContainerStatus:   store.ContainerStatusStopQueued,
		ContainerStatusIf: strPtr("Up 99 seconds"),
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "Up 10 seconds", got.ContainerStatus)
	require.NotNil(t, got.IdleSuspendClaimUntil,
		"mismatched stop_queued ContainerStatusIf must not clear IdleSuspendClaimUntil")
	assert.True(t, got.IdleSuspendClaimUntil.Equal(claimUntil))
	assert.Equal(t, "idle", got.AutoSuspendClaimReason,
		"mismatched stop_queued ContainerStatusIf must not clear AutoSuspendClaimReason")

	// Positive counterpart: when ContainerStatusIf matches for stop_queued,
	// both ContainerStatus and the idle-suspend claim invalidation apply.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		ContainerStatus:   store.ContainerStatusStopQueued,
		ContainerStatusIf: strPtr("Up 10 seconds"),
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ContainerStatusStopQueued, got.ContainerStatus)
	assert.Nil(t, got.IdleSuspendClaimUntil)
	assert.Empty(t, got.AutoSuspendClaimReason)
}

// IfPhase makes UpdateAgentStatus conditional on the stored phase
// (ptone/scion#2014): a mismatch writes nothing and returns ErrPhaseMismatch,
// which is a version conflict.
func TestUpdateAgentStatus_IfPhase(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := makeAgent(projectID, "if-phase")
	require.NoError(t, s.CreateAgent(ctx, a))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))

	err := s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "starting", Message: "x", IfPhase: "stopped"})
	require.ErrorIs(t, err, store.ErrPhaseMismatch)
	require.ErrorIs(t, err, store.ErrVersionConflict)
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "running", got.Phase)
	assert.Empty(t, got.Message, "a mismatched update writes nothing")

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "stopped", IfPhase: "running"}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.Phase)
}

// IfRunID makes UpdateAgentStatus conditional on the stored run_id
// (ptone/scion#2550): a mismatch writes nothing and returns ErrRunChanged,
// which is a version conflict; a match applies; an empty IfRunID does not
// check the run.
func TestUpdateAgentStatus_IfRunID(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := makeAgent(projectID, "if-run-id")
	require.NoError(t, s.CreateAgent(ctx, a))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))
	_, err := s.SetAgentRunID(ctx, a.ID, "run-new", nil)
	require.NoError(t, err)

	err = s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "stopped", ContainerStatus: "stopped", IfRunID: "run-old"})
	require.ErrorIs(t, err, store.ErrRunChanged)
	require.ErrorIs(t, err, store.ErrVersionConflict)
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "running", got.Phase, "a mismatched update writes nothing")
	assert.NotEqual(t, "stopped", got.ContainerStatus)

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "stopped", IfRunID: "run-new"}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.Phase)

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "running", got.Phase, "an empty IfRunID applies unconditionally")
}

// ClearTerminalRemnants applies the stopped/error -> running clear whatever
// the stored phase (ptone/scion#2014): message (unless set on the update),
// stalled marker, exit code and reason.
func TestUpdateAgentStatus_ClearTerminalRemnants(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := makeAgent(projectID, "clear-remnants")
	a.Phase = "error"
	a.Activity = "crashed"
	require.NoError(t, s.CreateAgent(ctx, a))
	code := 137
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase: "starting", Message: "Agent crashed with exit code 137", ExitCode: &code, ExitReason: "crashed",
	}))
	require.NoError(t, s.client.Agent.UpdateOneID(uuid.MustParse(a.ID)).SetStalledFromActivity("working").Exec(ctx))

	// Starting -> running is the new run's first running write, so it clears
	// stale remnants (message, stalled marker, exit fields) even without the flag.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Empty(t, got.Message)
	assert.Empty(t, got.StalledFromActivity)
	assert.Nil(t, got.ExitCode)
	assert.Empty(t, got.ExitReason)

	// Seed remnants on the running row, so the flag's own clear on a
	// running -> running restart is what the next step checks.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Message: "Agent crashed with exit code 137", ExitCode: &code, ExitReason: "crashed",
	}))
	require.NoError(t, s.client.Agent.UpdateOneID(uuid.MustParse(a.ID)).SetStalledFromActivity("working").Exec(ctx))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotEmpty(t, got.Message)
	require.NotEmpty(t, got.StalledFromActivity)
	require.NotNil(t, got.ExitCode)
	require.Equal(t, "crashed", got.ExitReason)

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running", ClearTerminalRemnants: true}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Empty(t, got.Message)
	assert.Empty(t, got.StalledFromActivity)
	assert.Empty(t, got.ExitReason)
	assert.Nil(t, got.ExitCode)

	// An explicit message in the same update wins.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Message: "fresh", ClearTerminalRemnants: true}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "fresh", got.Message)
}

// TestUpdateAgentStatus_PreRunningToRunningClearsStaleMessage verifies that
// moving an agent from a pre-running phase (e.g. starting after a prior failed
// launch) or suspended to running clears any stale Message and
// StalledFromActivity when the running update does not supply a new Message,
// while preserving explicit messages and error rollbacks (ptone/scion#9889).
func TestUpdateAgentStatus_PreRunningToRunningClearsStaleMessage(t *testing.T) {
	ctx := context.Background()
	const staleErr = "agent start refused: the configured metadata protection could not be set up in this container (metadata_protection_unavailable)."

	t.Run("starting to running clears stale error message", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "starting-clear-msg")
		a.Phase = "error"
		a.Activity = ""
		a.Message = staleErr
		a.StalledFromActivity = "working"
		require.NoError(t, s.CreateAgent(ctx, a))

		// Provisional starting write keeps the error message in case start rolls back.
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "starting", IfPhase: "error"}))
		mid, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.Equal(t, staleErr, mid.Message)

		// First running write without an explicit message clears stale error and stalled marker.
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "running", got.Phase)
		assert.Empty(t, got.Message, "stale launch error must be cleared on starting -> running")
		assert.Empty(t, got.StalledFromActivity, "stale stalled marker must be cleared on starting -> running")
	})

	t.Run("starting to running keeps explicit message", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "starting-explicit-msg")
		a.Phase = "starting"
		a.Message = staleErr
		require.NoError(t, s.CreateAgent(ctx, a))

		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running", Message: "Agent started"}))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "Agent started", got.Message)
	})

	t.Run("suspended to running clears stale message", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "suspended-clear-msg")
		a.Phase = "suspended"
		a.Message = staleErr
		require.NoError(t, s.CreateAgent(ctx, a))

		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "running", got.Phase)
		assert.Empty(t, got.Message, "stale message must be cleared on suspended -> running")
	})

	t.Run("starting with live activity to running preserves new generation message", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "starting-live-activity-msg")
		a.Phase = "starting"
		a.Activity = "working"
		a.Message = "Agent started"
		require.NoError(t, s.CreateAgent(ctx, a))

		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running", StartWrite: true}))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "running", got.Phase)
		assert.Equal(t, "Agent started", got.Message, "new generation message posted with live activity during wake readiness must survive starting -> running")
	})

	t.Run("suspended restore to running preserves message", func(t *testing.T) {
		s, projectID := newTestAgentStore(t)
		a := makeAgent(projectID, "suspended-restore-msg")
		a.Phase = "suspended"
		a.Message = "prior status"
		require.NoError(t, s.CreateAgent(ctx, a))

		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running", Restore: true}))
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "running", got.Phase)
		assert.Equal(t, "prior status", got.Message, "Restore write must not clear message")
	})
}

// seedExitedAgent creates an agent in phase stopped carrying a previous
// run's exit code and reason.
func seedExitedAgent(t *testing.T, ctx context.Context, s *AgentStore, projectID, slug string) *store.Agent {
	t.Helper()
	a := makeAgent(projectID, slug)
	a.Phase = "stopped"
	a.Activity = ""
	require.NoError(t, s.CreateAgent(ctx, a))
	code := 137
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{ExitCode: &code, ExitReason: "crashed"}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ExitCode)
	require.Equal(t, "crashed", got.ExitReason)
	return a
}

// A start whose provisional starting write landed but whose started-status
// write did not: the new run's first running report clears the previous
// run's exit code and reason (ptone/scion#5384).
func TestUpdateAgentStatus_PreRunningToRunningClearsExit(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := seedExitedAgent(t, ctx, s, projectID, "pre-running-clear")

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "starting", IfPhase: "stopped"}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ExitCode, "the provisional starting write keeps the exit code")
	assert.Equal(t, "crashed", got.ExitReason, "the provisional starting write keeps the exit reason")

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase: "running", ReportSource: store.StatusReportSourceRuntime,
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "running", got.Phase)
	assert.Nil(t, got.ExitCode, "the first running write clears the previous run's exit code")
	assert.Empty(t, got.ExitReason, "the first running write clears the previous run's exit reason")
}

// A running to running write keeps a disruption reason recorded on the
// live agent.
func TestUpdateAgentStatus_RunningToRunningKeepsDisruptionReason(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := makeAgent(projectID, "running-keeps-reason")
	require.NoError(t, s.CreateAgent(ctx, a))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		ExitReason: "preempted", ReportSource: store.StatusReportSourceRuntime,
	}))

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase: "running", ReportSource: store.StatusReportSourceRuntime,
	}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "running", got.Phase)
	assert.Equal(t, "preempted", got.ExitReason)
}

func TestUpdateAgentStatus_StartWriteRunningClearsStaleCreatedContainerStatus(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	// StartWrite + PhaseRunning + empty ContainerStatus clears stale DB "created".
	a := makeAgent(projectID, "stale-created-clear")
	a.Phase = string(state.PhaseCreated)
	a.ContainerStatus = "created"
	require.NoError(t, s.CreateAgent(ctx, a))

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		StartWrite: true,
	}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.Empty(t, got.ContainerStatus, "StartWrite running with empty ContainerStatus must clear stale 'created'")

	// Non-StartWrite keeps existing ContainerStatus "created".
	b := makeAgent(projectID, "stale-created-non-startwrite")
	b.Phase = string(state.PhaseCreated)
	b.ContainerStatus = "created"
	require.NoError(t, s.CreateAgent(ctx, b))

	require.NoError(t, s.UpdateAgentStatus(ctx, b.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseRunning),
	}))
	got, err = s.GetAgent(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, "created", got.ContainerStatus, "non-StartWrite must not clear ContainerStatus")

	// StartWrite + PhaseRunning does not clear a non-"created" ContainerStatus.
	c := makeAgent(projectID, "stale-running-preserved")
	c.Phase = string(state.PhaseRunning)
	c.ContainerStatus = "Up 5 minutes"
	require.NoError(t, s.CreateAgent(ctx, c))

	require.NoError(t, s.UpdateAgentStatus(ctx, c.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		StartWrite: true,
	}))
	got, err = s.GetAgent(ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, "Up 5 minutes", got.ContainerStatus, "non-'created' ContainerStatus must be preserved")
}

// A start rolled back after its provisional starting write restores the
// prior phase with the previous run's exit fields intact.
func TestUpdateAgentStatus_RollbackAfterProvisionalStartingKeepsExit(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := seedExitedAgent(t, ctx, s, projectID, "rollback-keeps-exit")

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "starting", IfPhase: "stopped"}))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase: "stopped", IfPhase: "starting", Restore: true,
	}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.Phase)
	require.NotNil(t, got.ExitCode)
	assert.Equal(t, 137, *got.ExitCode)
	assert.Equal(t, "crashed", got.ExitReason)
}

// TestUpdateAgentStatus_ExitFieldsKeptOutsidePreRunningToRunning pins the
// writes the pre-running to running clear leaves alone: a running write
// from stopping or suspended, an exit code or reason given in the same
// update, and a broker heartbeat that halts a starting row.
func TestUpdateAgentStatus_ExitFieldsKeptOutsidePreRunningToRunning(t *testing.T) {
	exited := func(phase string) haltRow {
		r := defaultHaltRow()
		r.phase, r.activity = phase, ""
		r.exitCode, r.exitReason = intp(137), "crashed"
		return r
	}
	cases := []struct {
		name       string
		row        haltRow
		su         store.AgentStatusUpdate
		wantPhase  string
		wantCode   *int
		wantReason string
	}{
		{"stopping to running", exited("stopping"), heartbeat("running", "", nil), "running", intp(137), "crashed"},
		{"suspended to running", exited("suspended"), store.AgentStatusUpdate{Phase: "running"}, "running", intp(137), "crashed"},
		{"explicit code and reason", exited("starting"), heartbeat("running", "limits_exceeded", intp(2)), "running", intp(2), "limits_exceeded"},
		// The two partial rows also check the rule: the field not given is
		// cleared.
		{"explicit code", exited("starting"), heartbeat("running", "", intp(2)), "running", intp(2), ""},
		{"explicit reason", exited("starting"), heartbeat("running", "limits_exceeded", nil), "running", nil, "limits_exceeded"},
		{"heartbeat halts a starting row", exited("starting"), heartbeat("stopped", "preempted", intp(143)), "halted", intp(143), "preempted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, projectID := newTestAgentStore(t)
			id := newHaltAgent(t, ctx, s, projectID, "exit-kept", tc.row)
			apply(t, ctx, s, id, tc.su)
			got, err := s.GetAgent(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPhase, got.Phase)
			assert.Equal(t, tc.wantCode, got.ExitCode)
			assert.Equal(t, tc.wantReason, got.ExitReason)
		})
	}
}

// SetAgentWorkspacePlacement writes a live row, and leaves a soft-deleted
// row untouched with ErrNotFound.
func TestAgentStore_SetAgentWorkspacePlacementSkipsSoftDeleted(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "placement-soft-deleted")
	require.NoError(t, s.CreateAgent(ctx, a))
	require.NoError(t, s.SetAgentWorkspacePlacement(ctx, a.ID, "export"))

	softDeleteAgentAt(t, ctx, s, a.ID, time.Now())

	err := s.SetAgentWorkspacePlacement(ctx, a.ID, "local")
	assert.ErrorIs(t, err, store.ErrNotFound)
	row, err := s.client.Agent.Get(ctx, uuid.MustParse(a.ID))
	require.NoError(t, err)
	assert.Equal(t, "export", row.WorkspacePlacement, "a soft-deleted row is left unchanged")
	assert.NotNil(t, row.DeletedAt)

	assert.ErrorIs(t, s.SetAgentWorkspacePlacement(ctx, uuid.NewString(), "export"), store.ErrNotFound)
}

// SetAgentAnnotation sets and removes one key, keeps the others, does not
// bump state_version, and leaves a soft-deleted row untouched.
func TestAgentStore_SetAgentAnnotation(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "annotation-narrow")
	a.Annotations = map[string]string{"keep": "me"}
	require.NoError(t, s.CreateAgent(ctx, a))
	before, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)

	require.NoError(t, s.SetAgentAnnotation(ctx, a.ID, "scion.dev/test", `{"commits":2}`))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"keep": "me", "scion.dev/test": `{"commits":2}`}, got.Annotations)
	assert.Equal(t, before.StateVersion, got.StateVersion, "a narrow write does not bump state_version")

	require.NoError(t, s.SetAgentAnnotation(ctx, a.ID, "scion.dev/test", ""))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"keep": "me"}, got.Annotations)

	// Removing an absent key is a no-op.
	require.NoError(t, s.SetAgentAnnotation(ctx, a.ID, "absent", ""))

	softDeleteAgentAt(t, ctx, s, got.ID, time.Now())
	assert.ErrorIs(t, s.SetAgentAnnotation(ctx, a.ID, "scion.dev/test", "x"), store.ErrNotFound)
	assert.ErrorIs(t, s.SetAgentAnnotation(ctx, uuid.NewString(), "k", "v"), store.ErrNotFound)
}

func TestAgentStore_ListAgents_ActivityFilter(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	ownerA := uuid.NewString()
	ownerB := uuid.NewString()

	seed := func(name, ownerID, phase, activity string, deleted bool) *store.Agent {
		a := makeAgent(projectID, name)
		a.OwnerID = ownerID
		a.Phase = phase
		a.Activity = activity
		require.NoError(t, s.CreateAgent(ctx, a))
		if deleted {
			softDeleteAgentAt(t, ctx, s, a.ID, time.Now().UTC())
		}
		return a
	}

	waitingA := seed("waiting-a", ownerA, "running", "waiting_for_input", false)
	_ = seed("thinking-a", ownerA, "running", "thinking", false)
	_ = seed("stopped-a", ownerA, "stopped", "", false)
	_ = seed("deleted-waiting-a", ownerA, "running", "waiting_for_input", true)
	waitingB := seed("waiting-b", ownerB, "running", "waiting_for_input", false)

	// Activity alone matches all non-deleted waiting agents across owners.
	res, err := s.ListAgents(ctx, store.AgentFilter{Activity: "waiting_for_input"}, store.ListOptions{})
	require.NoError(t, err)
	gotIDs := make([]string, len(res.Items))
	for i, item := range res.Items {
		gotIDs[i] = item.ID
	}
	assert.ElementsMatch(t, []string{waitingA.ID, waitingB.ID}, gotIDs)
	assert.Equal(t, 2, res.TotalCount)

	// Combined with OwnerID and Phase, narrows to ownerA's live running waiting agent.
	filterA := store.AgentFilter{
		OwnerID:  ownerA,
		Phase:    "running",
		Activity: "waiting_for_input",
	}
	resA, err := s.ListAgents(ctx, filterA, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, resA.Items, 1)
	assert.Equal(t, waitingA.ID, resA.Items[0].ID)

	countA, err := s.CountAgents(ctx, filterA)
	require.NoError(t, err)
	assert.Equal(t, 1, countA)

	// Unset Activity omits the JSON key so existing list cursor bindings stay stable.
	emptyJSON, err := json.Marshal(store.AgentFilter{OwnerID: ownerA, Phase: "running"})
	require.NoError(t, err)
	assert.NotContains(t, string(emptyJSON), "Activity")
	withActivityJSON, err := json.Marshal(filterA)
	require.NoError(t, err)
	assert.Contains(t, string(withActivityJSON), `"Activity":"waiting_for_input"`)
}

// TestAgentStore_FailSoftDeletedAgentReincarnation_MoveRestore covers D4
// (ptone/scion#10732): FailSoftDeletedAgentReincarnation with a non-nil
// MoveRestore atomically restores source broker, runtime, workspace placement,
// and applied config on a soft-deleted agent without touching deleted_at or
// phase.
func TestAgentStore_FailSoftDeletedAgentReincarnation_MoveRestore(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "sd-move-restore")
	a.Phase = "provisioning"
	a.RuntimeBrokerID = "broker-target"
	a.Runtime = ""
	a.ReincarnationState = store.ReincarnationStateProvisioning
	a.AppliedConfig = &store.AgentAppliedConfig{Image: "target-image:v2", HarnessConfig: "claude"}
	require.NoError(t, s.CreateAgent(ctx, a))
	_, err := s.SetAgentRunID(ctx, a.ID, "run-target", nil)
	require.NoError(t, err)
	require.NoError(t, s.SetAgentWorkspacePlacement(ctx, a.ID, "local"))

	deletedAt := time.Now().UTC().Truncate(time.Microsecond)
	softDeleteAgentAt(t, ctx, s, a.ID, deletedAt)

	cur, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.False(t, cur.DeletedAt.IsZero())

	srcRuntime := "kubernetes"
	restoredCfg := &store.AgentAppliedConfig{Image: "source-image:v1", HarnessConfig: "claude"}
	now := time.Now().UTC().Truncate(time.Microsecond)
	newVer, err := s.FailSoftDeletedAgentReincarnation(ctx, cur.ID, cur.StateVersion, restoredCfg, now, &store.MoveRestore{
		RuntimeBrokerID:    "broker-source",
		Runtime:            &srcRuntime,
		WorkspacePlacement: "export",
	})
	require.NoError(t, err)
	assert.Equal(t, cur.StateVersion+1, newVer)

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.False(t, got.DeletedAt.IsZero(), "deleted_at must remain set")
	assert.Equal(t, "provisioning", got.Phase, "phase must remain untouched")
	assert.Equal(t, store.ReincarnationStateFailed, got.ReincarnationState)
	assert.Equal(t, "broker-source", got.RuntimeBrokerID)
	assert.Equal(t, "kubernetes", got.Runtime)
	assert.Equal(t, "export", got.WorkspacePlacement)
	require.NotNil(t, got.AppliedConfig)
	assert.Equal(t, "source-image:v1", got.AppliedConfig.Image)
}

func TestAgentStore_RoutineHeartbeatDoesNotOverwriteMessage(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := makeAgent(projectID, "hb-stale-msg")
	a.Phase = string(state.PhaseRunning)
	a.Activity = string(state.ActivityIdle)
	a.Message = "Harness ready"
	require.NoError(t, s.CreateAgent(ctx, a))

	// Routine running/idle heartbeat carrying a stale detail.message must not
	// overwrite the Hub's current message.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:        string(state.PhaseRunning),
		Heartbeat:    true,
		ReportSource: store.StatusReportSourceRuntime,
		Message:      "agent start refused: two weeks ago",
	}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "Harness ready", got.Message)

	// Even when the Hub cleared Message to "", a routine heartbeat must not
	// re-inject the old refusal text.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:                 string(state.PhaseRunning),
		ClearTerminalRemnants: true,
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Empty(t, got.Message)

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:        string(state.PhaseRunning),
		Activity:     string(state.ActivityIdle),
		Heartbeat:    true,
		ReportSource: store.StatusReportSourceRuntime,
		Message:      "agent start refused: two weeks ago",
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Empty(t, got.Message)

	// AUTH_LOST notices from a routine heartbeat are still accepted.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:        string(state.PhaseRunning),
		Heartbeat:    true,
		ReportSource: store.StatusReportSourceRuntime,
		Message:      "AUTH_LOST: Hub token expired",
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "AUTH_LOST: Hub token expired", got.Message)

	// A heartbeat that transitions activity (e.g. to harness_error) still
	// persists its message.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:        string(state.PhaseRunning),
		Activity:     string(state.ActivityHarnessError),
		Heartbeat:    true,
		ReportSource: store.StatusReportSourceRuntime,
		Message:      "model API error 500",
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "model API error 500", got.Message)
}

func TestUpdateAgentStatus_PreserveLastSeen(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewAgentStore(client)
	ps := NewProjectStore(client)

	proj := &store.Project{ID: uuid.NewString(), Name: "Preserve LastSeen", Slug: "preserve-lastseen"}
	require.NoError(t, ps.CreateProject(ctx, proj))

	ag := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "legacy-zero-lastseen",
		Name:            "legacy-zero-lastseen",
		ProjectID:       proj.ID,
		Phase:           string(state.PhaseRunning),
		ContainerStatus: "created",
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	require.True(t, got.LastSeen.IsZero(), "precondition: fresh legacy row has zero LastSeen")

	// PreserveLastSeen: true keeps zero LastSeen across PhaseStarting and Restore.
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:            string(state.PhaseStarting),
		IfPhase:          string(state.PhaseRunning),
		PreserveLastSeen: true,
	}))
	got, err = s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStarting), got.Phase)
	assert.True(t, got.LastSeen.IsZero(), "PreserveLastSeen must keep zero LastSeen on PhaseStarting")

	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:            string(state.PhaseRunning),
		IfPhase:          string(state.PhaseStarting),
		Restore:          true,
		PreserveLastSeen: true,
	}))
	got, err = s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.True(t, got.LastSeen.IsZero(), "PreserveLastSeen must keep zero LastSeen on Restore")

	// Default (PreserveLastSeen: false) stamps LastSeen.
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseRunning),
	}))
	got, err = s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	require.False(t, got.LastSeen.IsZero(), "default UpdateAgentStatus must stamp LastSeen")
	stamped := got.LastSeen

	// PreserveLastSeen: true also preserves a non-zero LastSeen unchanged.
	time.Sleep(5 * time.Millisecond)
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Message:          "bookkeeping note",
		PreserveLastSeen: true,
	}))
	got, err = s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, "bookkeeping note", got.Message)
	assert.True(t, got.LastSeen.Equal(stamped), "PreserveLastSeen must not advance non-zero LastSeen")
}
