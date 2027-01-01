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
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

// Status event cadence (ptone/scion#5233): heartbeats that change nothing a
// subscriber sees publish no status event; real changes still publish, and
// count as trigger=change.

// statusEventProbe wires a metered in-memory publisher into srv and counts
// the status events delivered on one agent's subject.
type statusEventProbe struct {
	t      *testing.T
	ch     <-chan Event
	counts func() map[string]int64
}

func newStatusEventProbe(t *testing.T, srv *Server, agentID string) *statusEventProbe {
	t.Helper()
	rec, reader := newPublishMetrics(t)
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	srv.SetEventStreamMetrics(rec)
	srv.SetEventPublisher(pub)
	ch, unsubscribe := pub.Subscribe("agent." + agentID + ".status")
	t.Cleanup(unsubscribe)
	return &statusEventProbe{t: t, ch: ch, counts: func() map[string]int64 { return publishedCounts(t, reader) }}
}

// drain returns the number of status events delivered so far. Delivery is
// synchronous with the request, so a short wait only guards against a
// scheduler hiccup.
func (p *statusEventProbe) drain() int {
	n := 0
	for {
		select {
		case <-p.ch:
			n++
		case <-time.After(50 * time.Millisecond):
			return n
		}
	}
}

func postAgentStatus(t *testing.T, srv *Server, agentID string, su store.AgentStatusUpdate) {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentID+"/status", su)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestAgentStatus_HeartbeatOnlyPublishesNothing(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	project := &store.Project{ID: tid("project-cad"), Name: "Cadence", Slug: "cadence"}
	require.NoError(t, s.CreateProject(ctx, project))
	agent := &store.Agent{
		ID: tid("agent-cad"), Slug: "agent-cad", Name: "agent-cad", ProjectID: project.ID,
		Phase: string(state.PhaseRunning), Activity: string(state.ActivityWaitingForInput),
		LastSeen: time.Now().Add(-time.Hour),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	probe := newStatusEventProbe(t, srv, agent.ID)

	for i := 0; i < 20; i++ {
		postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Heartbeat: true})
	}
	assert.Equal(t, 0, probe.drain(), "heartbeat-only reports publish no status event")
	assert.Empty(t, probe.counts(), "nothing counted on scion.hub.events.published")

	// The heartbeats still refresh last_seen (stall detection reads it).
	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), got.LastSeen, time.Minute)
	assert.Equal(t, string(state.ActivityWaitingForInput), got.Activity)

	// A real change publishes, as trigger=change.
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Activity: string(state.ActivityWorking)})
	assert.Equal(t, 1, probe.drain())
	// A heartbeat that carries a field still publishes, but does not emit a
	// waiting inbox hint because neither old nor new activity is waiting_for_input.
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Heartbeat: true, TaskSummary: "reading"})
	assert.Equal(t, 1, probe.drain())
	assert.Equal(t, map[string]int64{
		"agent.status/change":         2,
		"project.agent.status/change": 2,
		"user.inbox/change":           1,
	}, probe.counts())
}

func TestAgentStatus_NoOpUpdatePublishesNothing(t *testing.T) {
	srv, s := testServer(t)
	setInboxDashboardExperiment(t, srv, true)
	ctx := context.Background()
	project := &store.Project{ID: tid("project-noop"), Name: "NoOp", Slug: "noop"}
	require.NoError(t, s.CreateProject(ctx, project))
	ownerID := tid("owner-noop")
	createTestUserWithProjectRole(t, s, ownerID, "owner-noop@test.com", project.ID, store.ProjectRoleOwner)

	agent := &store.Agent{
		ID: tid("agent-noop"), Slug: "agent-noop", Name: "agent-noop", ProjectID: project.ID,
		OwnerID: ownerID, Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking),
		Message: "busy", TaskSummary: "doing work", ContainerStatus: "Up 1 minute",
		LastSeen: time.Now().Add(-time.Hour),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	probe := newStatusEventProbe(t, srv, agent.ID)

	// Guarded-field no-ops (same phase, same phase+message) and ContainerStatus-only
	// updates must not publish any status event or inbox hint.
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)})
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning), Message: "busy"})
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{ContainerStatus: "Up 2 minutes"})
	assert.Equal(t, 0, probe.drain(), "no-op status updates must publish no status event")
	assert.Empty(t, probe.counts(), "no-op status updates must not emit any events")

	// Visible non-waiting change publishes status event, but NO waiting inbox hint.
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Message: "still busy"})
	assert.Equal(t, 1, probe.drain())
	assert.Equal(t, map[string]int64{
		"agent.status/change":         1,
		"project.agent.status/change": 1,
	}, probe.counts(), "non-waiting update must not emit waiting inbox hint")

	// Entering waiting_for_input publishes status event AND waiting inbox hint.
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Activity: string(state.ActivityWaitingForInput)})
	assert.Equal(t, 1, probe.drain())
	assert.Equal(t, map[string]int64{
		"agent.status/change":         2,
		"project.agent.status/change": 2,
		"user.inbox/change":           1,
	}, probe.counts(), "entering waiting_for_input must emit waiting inbox hint")

	// Leaving waiting_for_input publishes status event AND waiting inbox hint.
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Activity: string(state.ActivityWorking)})
	assert.Equal(t, 1, probe.drain())
	assert.Equal(t, map[string]int64{
		"agent.status/change":         3,
		"project.agent.status/change": 3,
		"user.inbox/change":           2,
	}, probe.counts(), "leaving waiting_for_input must emit waiting inbox hint")

	// Routine non-waiting -> non-waiting transition publishes status event, but NO inbox hint.
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Activity: string(state.ActivityThinking)})
	assert.Equal(t, 1, probe.drain())
	assert.Equal(t, map[string]int64{
		"agent.status/change":         4,
		"project.agent.status/change": 4,
		"user.inbox/change":           2,
	}, probe.counts(), "routine non-waiting transition must not emit waiting inbox hint")
}

func TestAgentStatus_CrossReplicaLeaveWaitingEmitsInboxHint(t *testing.T) {
	srv, s := testServer(t)
	setInboxDashboardExperiment(t, srv, true)
	ctx := context.Background()
	project := &store.Project{ID: tid("project-xrep"), Name: "XRep", Slug: "xrep"}
	require.NoError(t, s.CreateProject(ctx, project))

	ownerID := tid("owner-xrep")
	teammateID := tid("teammate-xrep")
	createTestUserWithProjectRole(t, s, ownerID, "owner-xrep@test.com", project.ID, store.ProjectRoleOwner)
	createTestUserWithProjectRole(t, s, teammateID, "teammate-xrep@test.com", project.ID, store.ProjectRoleMember)

	// Seed agent already in waiting_for_input in the store without ever publishing
	// that state to pub — simulating a different Hub replica or a Hub restart.
	agent := &store.Agent{
		ID: tid("agent-xrep"), Slug: "agent-xrep", Name: "agent-xrep", ProjectID: project.ID,
		OwnerID: ownerID, Phase: string(state.PhaseRunning), Activity: string(state.ActivityWaitingForInput),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	srv.SetEventPublisher(pub)

	ownerCh, unsubOwner := pub.Subscribe("user." + ownerID + ".inbox")
	t.Cleanup(unsubOwner)
	teammateCh, unsubTeammate := pub.Subscribe("user." + teammateID + ".inbox")
	t.Cleanup(unsubTeammate)

	// Leaving waiting_for_input on a fresh replica must clear the hint for BOTH
	// the owner and project members.
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Activity: string(state.ActivityWorking)})

	select {
	case evt := <-ownerCh:
		var hint InboxHint
		require.NoError(t, json.Unmarshal(evt.Data, &hint))
		assert.Equal(t, InboxCategoryWaiting, hint.Category)
		assert.Equal(t, agent.ID, hint.AgentID)
		assert.Equal(t, string(state.ActivityWorking), hint.Activity)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for cross-replica leave-waiting owner inbox hint")
	}

	select {
	case evt := <-teammateCh:
		var hint InboxHint
		require.NoError(t, json.Unmarshal(evt.Data, &hint))
		assert.Equal(t, InboxCategoryWaiting, hint.Category)
		assert.Empty(t, hint.AgentID)
		assert.Empty(t, hint.Activity)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for cross-replica leave-waiting teammate inbox hint")
	}

	// Subsequent routine transition (working -> thinking) emits no inbox hint.
	postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Activity: string(state.ActivityThinking)})
	select {
	case evt := <-ownerCh:
		t.Fatalf("unexpected owner inbox hint on routine transition: %s", string(evt.Data))
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case evt := <-teammateCh:
		t.Fatalf("unexpected teammate inbox hint on routine transition: %s", string(evt.Data))
	case <-time.After(50 * time.Millisecond):
	}
}

func TestBrokerHeartbeat_PublishesOnlyVisibleChanges(t *testing.T) {
	f := newReconcileFixture(t)
	a := f.addAgent("cad-1", string(state.PhaseRunning), string(state.ActivityWorking),
		func(a *store.Agent) { a.ContainerStatus = "running" })
	probe := newStatusEventProbe(t, f.srv, a.ID)

	report := func(phase, activity, containerStatus string) {
		f.send(brokerHeartbeatRequest{
			Status:    store.BrokerStatusOnline,
			Inventory: completeInventory(),
			Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{{
				Slug: a.Slug, Phase: phase, Activity: activity, ContainerStatus: containerStatus, RuntimeTarget: "docker",
			}}}},
		})
	}

	// The broker reports what the hub already holds: no status event, ten
	// times over, while last_seen moves.
	for i := 0; i < 10; i++ {
		report(string(state.PhaseRunning), string(state.ActivityWorking), "running")
	}
	assert.Equal(t, 0, probe.drain(), "unchanged broker heartbeats publish no status event")
	assert.Empty(t, probe.counts())
	got := f.get(a.ID)
	assert.WithinDuration(t, time.Now(), got.LastSeen, time.Minute, "the heartbeat still refreshes last_seen")

	// Docker container uptime string ticks ("Up 1 minute" -> "Up 2 minutes" ->
	// "Up About an hour") persist ContainerStatus without publishing a status event
	// (ptone/scion#10336).
	for _, cs := range []string{"Up 1 minute", "Up 2 minutes", "Up 59 minutes", "Up About an hour"} {
		report(string(state.PhaseRunning), string(state.ActivityWorking), cs)
	}
	assert.Equal(t, 0, probe.drain(), "ContainerStatus uptime ticks must not publish status events")
	assert.Equal(t, "Up About an hour", f.get(a.ID).ContainerStatus, "ContainerStatus is still persisted")

	// A heartbeat that carries a real change publishes once, as
	// trigger=change (the phase 0 review: it was counted as heartbeat).
	report(string(state.PhaseRunning), string(state.ActivityWaitingForInput), "Up About an hour")
	assert.Equal(t, 1, probe.drain())
	assert.Equal(t, string(state.ActivityWaitingForInput), f.get(a.ID).Activity)
	assert.Equal(t, map[string]int64{
		"agent.status/change":         1,
		"project.agent.status/change": 1,
		"user.inbox/change":           1,
	}, probe.counts())

	// And the same report again is silent.
	report(string(state.PhaseRunning), string(state.ActivityWaitingForInput), "Up 2 hours")
	assert.Equal(t, 0, probe.drain())
}

func TestAgentStatusVisiblyChanged(t *testing.T) {
	base := func() *store.Agent {
		return &store.Agent{ID: "a1", ProjectID: "p1", Phase: "running", Activity: "working", ContainerStatus: "Up 1 minute"}
	}
	same := base()
	same.LastSeen = time.Now()
	same.Updated = time.Now()
	assert.False(t, agentStatusVisiblyChanged(base(), same), "last_seen and updated are not visible")

	uptimeTick := base()
	uptimeTick.ContainerStatus = "Up 2 minutes"
	assert.False(t, agentStatusVisiblyChanged(base(), uptimeTick), "containerStatus uptime tick alone is not a visible change")

	containerOnly := base()
	containerOnly.ContainerStatus = "exited (1)"
	assert.False(t, agentStatusVisiblyChanged(base(), containerOnly), "containerStatus alone without phase/activity change is not visible")

	for name, mutate := range map[string]func(*store.Agent){
		"phase":    func(a *store.Agent) { a.Phase = "stopped" },
		"activity": func(a *store.Agent) { a.Activity = "idle" },
		"message":  func(a *store.Agent) { a.Message = "hi" },
		"tool":     func(a *store.Agent) { a.ToolName = "Bash" },
		"activity event": func(a *store.Agent) {
			a.LastActivityEvent = time.Now()
		},
	} {
		changed := base()
		mutate(changed)
		assert.True(t, agentStatusVisiblyChanged(base(), changed), name)
	}
	assert.True(t, agentStatusVisiblyChanged(nil, base()))
}

// The broker heartbeat writes the HarnessAuth/Profile backfill,
// store.ApplyBrokerAgentConfig and the runtime-target record
// (recordHeartbeatRuntimeTarget) onto the agent it later compares with the
// re-read row, so a field those writers touch must never reach the status
// event or its badges; otherwise a change could go unpublished. The writers
// may also create a nil AppliedConfig, which must not count as a change
// either.
func TestAgentStatusEventIgnoresHeartbeatConfigWrites(t *testing.T) {
	writeAll := func(a *store.Agent) {
		if a.AppliedConfig == nil {
			a.AppliedConfig = &store.AgentAppliedConfig{}
		}
		a.AppliedConfig.HarnessAuth = "api-key"
		a.AppliedConfig.Profile = "default"
		store.ApplyBrokerAgentConfig(a, store.BrokerAgentConfig{
			Template: "t2", HarnessConfig: "hc2", HarnessAuth: "vertex-ai", HarnessConfigSource: "hub",
			Image: "img:2", Profile: "p2", Runtime: "kubernetes",
		})
		a.AppliedConfig.RuntimeTarget = "kubernetes/c1"
		a.AppliedConfig.RuntimeTargetCandidate = "kubernetes/c2"
	}
	for name, base := range map[string]func() *store.Agent{
		"applied config set": func() *store.Agent {
			return &store.Agent{
				ID: "a1", ProjectID: "p1", Phase: "running", Template: "t1", Runtime: "docker",
				AppliedConfig: &store.AgentAppliedConfig{Harness: "claude", ModelSize: "large"},
			}
		},
		"applied config nil": func() *store.Agent {
			return &store.Agent{ID: "a1", ProjectID: "p1", Phase: "running", Template: "t1", Runtime: "docker"}
		},
	} {
		written := base()
		writeAll(written)
		require.Equal(t, "t1", written.Template, "%s: hub-recorded template must not be overwritten", name)
		require.Equal(t, "kubernetes", written.Runtime, "%s: the writes took effect", name)
		require.Equal(t, "p2", written.AppliedConfig.Profile, "%s: the writes took effect", name)
		assert.False(t, agentStatusVisiblyChanged(base(), written), name)
	}
}

func TestAgentStatus_AgentIdentityNoOpPublishesNothing(t *testing.T) {
	srv, s := testServer(t)
	setInboxDashboardExperiment(t, srv, true)
	ctx := context.Background()
	project := &store.Project{ID: tid("project-agid-noop"), Name: "AgIDNoOp", Slug: "agid-noop"}
	require.NoError(t, s.CreateProject(ctx, project))
	ownerID := tid("owner-agid-noop")
	createTestUserWithProjectRole(t, s, ownerID, "owner-agid-noop@test.com", project.ID, store.ProjectRoleOwner)

	agent := &store.Agent{
		ID: tid("agent-agid-noop"), Slug: "agent-agid-noop", Name: "agent-agid-noop", ProjectID: project.ID,
		OwnerID: ownerID, Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking),
		Message: "busy", TaskSummary: "reading", ToolName: "Read", ContainerStatus: "Up 1 minute",
		LastSeen: time.Now().Add(-time.Hour),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	token, err := srv.issueAgentTokenForTest(ctx, agent)
	require.NoError(t, err)

	postAsAgent := func(su store.AgentStatusUpdate) {
		t.Helper()
		rec := doRequestWithAgentToken(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/status", su, token)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	probe := newStatusEventProbe(t, srv, agent.ID)

	// Unguarded-field no-ops from an AgentIdentity caller must publish nothing
	// (no status event and no inbox hint).
	postAsAgent(store.AgentStatusUpdate{ContainerStatus: "Up 2 minutes"})
	postAsAgent(store.AgentStatusUpdate{TaskSummary: "reading"})
	postAsAgent(store.AgentStatusUpdate{ToolName: "Read"})
	postAsAgent(store.AgentStatusUpdate{ContainerStatus: "Up 3 minutes", TaskSummary: "reading", ToolName: "Read"})
	// Guarded-field no-op from an AgentIdentity caller must also publish nothing.
	postAsAgent(store.AgentStatusUpdate{Phase: string(state.PhaseRunning), Message: "busy"})
	assert.Equal(t, 0, probe.drain(), "AgentIdentity no-op status updates must publish no status event")
	assert.Empty(t, probe.counts(), "AgentIdentity no-op status updates must not emit any events")

	// Visible unguarded-field change publishes a status event, but NO inbox hint.
	postAsAgent(store.AgentStatusUpdate{TaskSummary: "writing"})
	assert.Equal(t, 1, probe.drain())
	assert.Equal(t, map[string]int64{
		"agent.status/change":         1,
		"project.agent.status/change": 1,
	}, probe.counts(), "non-waiting AgentIdentity update must not emit waiting inbox hint")

	// Entering and leaving waiting_for_input emit status events + waiting inbox hints.
	// A no-op while in waiting_for_input must still publish nothing.
	postAsAgent(store.AgentStatusUpdate{Activity: string(state.ActivityWaitingForInput)})
	assert.Equal(t, 1, probe.drain())
	postAsAgent(store.AgentStatusUpdate{ContainerStatus: "Up 4 minutes"})
	assert.Equal(t, 0, probe.drain(), "no-op while waiting_for_input must publish nothing")
	postAsAgent(store.AgentStatusUpdate{Activity: string(state.ActivityWorking)})
	assert.Equal(t, 1, probe.drain())
	assert.Equal(t, map[string]int64{
		"agent.status/change":         3,
		"project.agent.status/change": 3,
		"user.inbox/change":           2,
	}, probe.counts())
}

// TestAgentStatus_CrossReplicaLeaveWaitingAllTransitions verifies that every
// Hub lifecycle/timeout/recovery path that transitions an agent out of
// waiting_for_input delivers the leave-waiting inbox hint to both the owner
// and project members on a fresh publisher (simulating a different Hub replica
// or Hub restart where in-memory waitingAgents is empty).
func TestAgentStatus_CrossReplicaLeaveWaitingAllTransitions(t *testing.T) {
	setupWaitingFixture := func(t *testing.T, suffix string, mutate func(*store.Agent)) (*Server, store.Store, *store.Project, *store.Agent, <-chan Event, <-chan Event) {
		t.Helper()
		srv, s := testServer(t)
		setInboxDashboardExperiment(t, srv, true)
		ctx := context.Background()
		project := &store.Project{ID: tid("proj-lw-" + suffix), Name: "LW-" + suffix, Slug: "lw-" + suffix}
		require.NoError(t, s.CreateProject(ctx, project))

		ownerID := tid("owner-lw-" + suffix)
		teammateID := tid("mate-lw-" + suffix)
		createTestUserWithProjectRole(t, s, ownerID, "owner-lw-"+suffix+"@test.com", project.ID, store.ProjectRoleOwner)
		createTestUserWithProjectRole(t, s, teammateID, "mate-lw-"+suffix+"@test.com", project.ID, store.ProjectRoleMember)

		agent := &store.Agent{
			ID:        tid("agent-lw-" + suffix),
			Slug:      "agent-lw-" + suffix,
			Name:      "agent-lw-" + suffix,
			ProjectID: project.ID,
			OwnerID:   ownerID,
			Phase:     string(state.PhaseRunning),
			Activity:  string(state.ActivityWaitingForInput),
			RunID:     "run-lw-" + suffix,
			LastSeen:  time.Now(),
		}
		if mutate != nil {
			mutate(agent)
		}
		require.NoError(t, s.CreateAgent(ctx, agent))
		_, err := s.SetAgentRunID(ctx, agent.ID, agent.RunID, nil)
		require.NoError(t, err)
		// Re-read so agent reflects persisted fields (e.g. RunID).
		persisted, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)

		pub := NewChannelEventPublisher()
		t.Cleanup(pub.Close)
		srv.SetEventPublisher(pub)

		ownerCh, unsubOwner := pub.Subscribe("user." + ownerID + ".inbox")
		t.Cleanup(unsubOwner)
		teammateCh, unsubTeammate := pub.Subscribe("user." + teammateID + ".inbox")
		t.Cleanup(unsubTeammate)

		return srv, s, project, persisted, ownerCh, teammateCh
	}

	assertLeaveWaitingHints := func(t *testing.T, agentID, wantActivity string, ownerCh, teammateCh <-chan Event) {
		t.Helper()
		select {
		case evt := <-ownerCh:
			var hint InboxHint
			require.NoError(t, json.Unmarshal(evt.Data, &hint))
			assert.Equal(t, InboxCategoryWaiting, hint.Category)
			assert.Equal(t, agentID, hint.AgentID)
			assert.Equal(t, wantActivity, hint.Activity)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for cross-replica leave-waiting owner inbox hint")
		}
		select {
		case evt := <-teammateCh:
			var hint InboxHint
			require.NoError(t, json.Unmarshal(evt.Data, &hint))
			assert.Equal(t, InboxCategoryWaiting, hint.Category)
			assert.Empty(t, hint.AgentID)
			assert.Empty(t, hint.Activity)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for cross-replica leave-waiting teammate inbox hint")
		}
	}

	t.Run("heartbeat_timeout", func(t *testing.T) {
		srv, _, _, agent, ownerCh, teammateCh := setupWaitingFixture(t, "hbto", func(a *store.Agent) {
			a.LastSeen = time.Now().Add(-10 * time.Minute)
		})
		srv.agentHeartbeatTimeoutHandler()(context.Background())
		assertLeaveWaitingHints(t, agent.ID, string(state.ActivityOffline), ownerCh, teammateCh)
	})

	t.Run("stop_all", func(t *testing.T) {
		srv, _, project, agent, ownerCh, teammateCh := setupWaitingFixture(t, "stopall", nil)
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/agents/stop-all", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertLeaveWaitingHints(t, agent.ID, "", ownerCh, teammateCh)
	})

	t.Run("restart_stopped", func(t *testing.T) {
		srv, _, _, agent, ownerCh, teammateCh := setupWaitingFixture(t, "restart", nil)
		ok := srv.recordRestartStopped(context.Background(), agent.ID, agent.RunID)
		require.True(t, ok)
		assertLeaveWaitingHints(t, agent.ID, "", ownerCh, teammateCh)
	})

	t.Run("held_agent_stop", func(t *testing.T) {
		srv, s, _, agent, ownerCh, teammateCh := setupWaitingFixture(t, "held", func(a *store.Agent) {
			a.RuntimeBrokerID = tid("broker-lw-held")
		})
		broker := &store.RuntimeBroker{ID: agent.RuntimeBrokerID, Name: "Broker Held", Slug: "broker-lw-held", Status: store.BrokerStatusOnline}
		require.NoError(t, s.CreateRuntimeBroker(context.Background(), broker))
		srv.SetDispatcher(&createAgentDispatcher{})
		require.NoError(t, srv.stopHeldAgent(context.Background(), agent.ID, 1))
		assertLeaveWaitingHints(t, agent.ID, "", ownerCh, teammateCh)
	})

	t.Run("budget_suspend", func(t *testing.T) {
		srv, _, _, agent, ownerCh, teammateCh := setupWaitingFixture(t, "budget", nil)
		require.NoError(t, srv.budgetSuspendAgent(context.Background(), agent, false))
		assertLeaveWaitingHints(t, agent.ID, "", ownerCh, teammateCh)
	})

	t.Run("idle_suspend_recovery", func(t *testing.T) {
		srv, s, _, agent, ownerCh, teammateCh := setupWaitingFixture(t, "idlerec", func(a *store.Agent) {
			a.Activity = string(state.ActivityIdle)
		})
		ctx := context.Background()
		db := s.(*entadapter.CompositeStore).DB()
		pastActivity := time.Now().Add(-20 * time.Minute).UTC()
		_, err := db.ExecContext(ctx, "UPDATE agents SET activity_since = ? WHERE id = ?", pastActivity, agent.ID)
		require.NoError(t, err)
		freshIdle, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		cond := store.IdleSuspendCondition{
			RunID:            freshIdle.RunID,
			Activity:         freshIdle.Activity,
			ActivitySince:    *freshIdle.ActivitySince,
			IdleSuspendAfter: 15 * time.Minute,
			HeartbeatRecency: 2 * time.Minute,
			ClaimTTL:         time.Minute,
		}
		_, _, _, err = s.ClaimIdleSuspend(ctx, freshIdle.ID, cond)
		require.NoError(t, err)
		// Expire the claim (shifting run_intent_at with it so IdleSuspendIntentIsOwn
		// stays true), move to stopping (which preserves activity while satisfying
		// checkIdleSuspendRecover), and place the row in waiting_for_input so
		// recovery transitions out of waiting.
		expired := time.Now().Add(-time.Minute).UTC()
		_, err = db.ExecContext(ctx, "UPDATE agents SET phase = ?, idle_suspend_claim_until = ?, run_intent_at = ?, activity = ? WHERE id = ?",
			string(state.PhaseStopping), expired, expired.Add(-time.Minute), string(state.ActivityWaitingForInput), agent.ID)
		require.NoError(t, err)
		fresh, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		srv.recoverIdleSuspendClaim(ctx, fresh)
		assertLeaveWaitingHints(t, agent.ID, "", ownerCh, teammateCh)
	})

	t.Run("limits_exceeded_stop", func(t *testing.T) {
		srv, s, _, agent, ownerCh, teammateCh := setupWaitingFixture(t, "limits", func(a *store.Agent) {
			a.RuntimeBrokerID = tid("broker-lw-limits")
		})
		ctx := context.Background()
		broker := &store.RuntimeBroker{ID: agent.RuntimeBrokerID, Name: "Broker Limits", Slug: "broker-lw-limits", Status: store.BrokerStatusOnline}
		require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
		srv.SetDispatcher(&createAgentDispatcher{})
		ok := srv.stopCurrentRun(ctx, agent.ID, agent.RunID, "limits_exceeded stop")
		require.True(t, ok)
		assertLeaveWaitingHints(t, agent.ID, "", ownerCh, teammateCh)
	})

	t.Run("managed_agent_message_delivery", func(t *testing.T) {
		srv, _, project, agent, ownerCh, teammateCh := setupWaitingFixture(t, "managed-msg", func(a *store.Agent) {
			a.Runtime = ManagedRuntimePrefix + "stub"
		})
		managedBackendMu.Lock()
		prevBackend := managedBackendInst
		managedBackendInst = stubManagedAgentBackend{}
		managedBackendMu.Unlock()
		t.Cleanup(func() {
			managedBackendMu.Lock()
			managedBackendInst = prevBackend
			managedBackendMu.Unlock()
		})

		rec := doRequest(t, srv, http.MethodPost,
			"/api/v1/projects/"+project.ID+"/agents/"+agent.Slug+"/message",
			MessageRequest{
				StructuredMessage: &messages.StructuredMessage{
					Version:   messages.Version,
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Sender:    "user:dev",
					SenderID:  agent.OwnerID,
					Recipient: "agent:" + agent.Slug,
					Msg:       "wake up managed agent",
					Type:      messages.TypeInstruction,
				},
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertLeaveWaitingHints(t, agent.ID, string(state.ActivityWorking), ownerCh, teammateCh)
	})

	t.Run("reincarnation_stopping_step", func(t *testing.T) {
		srv, _, _, agent, ownerCh, teammateCh := setupWaitingFixture(t, "reinc-stop", nil)
		ctx := context.Background()
		updated, err := srv.updateReincarnationStep(ctx, agent.ID, reincarnationStepUpdate{
			reincarnationState: store.ReincarnationStateStopping,
			phase:              string(state.PhaseStopping),
			activity:           reincarnateStrPtr(""),
			message:            reincarnateStrPtr("reincarnating to generation 2"),
			clearExit:          true,
			now:                time.Now(),
		}, reincarnationStepMaxAttempts)
		require.NoError(t, err)
		srv.publishReincarnationStepStatus(ctx, updated)
		assertLeaveWaitingHints(t, agent.ID, "", ownerCh, teammateCh)
	})

	t.Run("restart_start_unconfirmed", func(t *testing.T) {
		srv, s, _, agent, ownerCh, teammateCh := setupWaitingFixture(t, "restart-unconf", func(a *store.Agent) {
			a.RuntimeBrokerID = tid("broker-lw-restart-unconf")
			// ContainerStatus="created" + zero LastSeen causes beginStartDispatch
			// to mark PhaseStarting so startUnconfirmed rolls back to PhaseStopped
			// (clearing Activity) before handlers_agent_lifecycle.go calls publishAgentRow.
			a.ContainerStatus = "created"
			a.LastSeen = time.Time{}
		})
		ctx := context.Background()
		broker := &store.RuntimeBroker{ID: agent.RuntimeBrokerID, Name: "Broker Restart Unconf", Slug: "broker-lw-restart-unconf", Status: store.BrokerStatusOnline}
		require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
		setBrokerAgentCeiling(t, s, 3)
		srv.SetDispatcher(&ambiguousStartDispatcher{})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/restart", nil)
		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		persisted, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		require.Equal(t, string(state.PhaseStopped), persisted.Phase)
		require.Empty(t, persisted.Activity)
		assertLeaveWaitingHints(t, agent.ID, "", ownerCh, teammateCh)
	})

	t.Run("reconcile_inadmissible_gcp_sa", func(t *testing.T) {
		srv, s, _, agent, ownerCh, teammateCh := setupWaitingFixture(t, "reconcile-gcp", func(a *store.Agent) {
			a.RuntimeBrokerID = tid("broker-lw-reconcile-gcp")
		})
		ctx := context.Background()
		broker := &store.RuntimeBroker{ID: agent.RuntimeBrokerID, Name: "Broker Reconcile GCP", Slug: "broker-lw-reconcile-gcp", Status: store.BrokerStatusOnline}
		require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
		assignAgentGCPSA(t, s, agent, "lw-reconcile-gcp", false, store.GCPVerificationUnverified)
		persisted, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)

		refusalErr := srv.refuseDispatchForInadmissibleGCPSA(ctx, persisted, "restart", tid("disp-lw-reconcile-gcp"))
		require.Error(t, refusalErr)
		assertLeaveWaitingHints(t, agent.ID, "", ownerCh, teammateCh)
	})
}

type ambiguousStartDispatcher struct {
	createAgentDispatcher
}

func (d *ambiguousStartDispatcher) DispatchAgentStart(_ context.Context, _ *store.Agent, _ string, _ bool) error {
	return errors.New("simulated ambiguous start timeout")
}

func TestAgentStatus_ConcurrentLeaveWaitingSameSecondEmitsHint(t *testing.T) {
	t.Run("updateAgentStatus", func(t *testing.T) {
		ctx := context.Background()
		var injected atomic.Bool
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpdateAgentStatus: func(uctx context.Context, id string, su store.AgentStatusUpdate) error {
					// Simulate Request A committing working -> waiting_for_input
					// after Request B read before=working and before Request B
					// locked the row inside UpdateAgentStatus.
					if injected.CompareAndSwap(false, true) {
						if err := inner.UpdateAgentStatus(uctx, id, store.AgentStatusUpdate{
							Activity: string(state.ActivityWaitingForInput),
						}); err != nil {
							return err
						}
					}
					return inner.UpdateAgentStatus(uctx, id, su)
				},
			}
		})
		setInboxDashboardExperiment(t, srv, true)

		project := &store.Project{ID: tid("proj-race-lw"), Name: "RaceLW", Slug: "race-lw"}
		require.NoError(t, s.CreateProject(ctx, project))
		ownerID := tid("owner-race-lw")
		teammateID := tid("mate-race-lw")
		createTestUserWithProjectRole(t, s, ownerID, "owner-race-lw@test.com", project.ID, store.ProjectRoleOwner)
		createTestUserWithProjectRole(t, s, teammateID, "mate-race-lw@test.com", project.ID, store.ProjectRoleMember)

		agent := &store.Agent{
			ID: tid("agent-race-lw"), Slug: "agent-race-lw", Name: "agent-race-lw", ProjectID: project.ID,
			OwnerID: ownerID, Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking),
			LastActivityEvent: time.Now(),
		}
		require.NoError(t, s.CreateAgent(ctx, agent))

		pub := NewChannelEventPublisher()
		t.Cleanup(pub.Close)
		srv.SetEventPublisher(pub)
		ownerCh, unsubOwner := pub.Subscribe("user." + ownerID + ".inbox")
		t.Cleanup(unsubOwner)
		teammateCh, unsubTeammate := pub.Subscribe("user." + teammateID + ".inbox")
		t.Cleanup(unsubTeammate)

		// Request B reads before=(working, LastActivityEvent=now), then Request A
		// moves the row to waiting_for_input, then Request B writes working in
		// the same second. The leave-waiting hint must NOT be suppressed.
		fault.Arm()
		postAgentStatus(t, srv, agent.ID, store.AgentStatusUpdate{Activity: string(state.ActivityWorking)})
		require.True(t, injected.Load(), "concurrent transition hook must have fired")

		select {
		case evt := <-ownerCh:
			var hint InboxHint
			require.NoError(t, json.Unmarshal(evt.Data, &hint))
			assert.Equal(t, InboxCategoryWaiting, hint.Category)
			assert.Equal(t, agent.ID, hint.AgentID)
			assert.Equal(t, string(state.ActivityWorking), hint.Activity)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for owner inbox hint on concurrent same-second leave-waiting")
		}
		select {
		case evt := <-teammateCh:
			var hint InboxHint
			require.NoError(t, json.Unmarshal(evt.Data, &hint))
			assert.Equal(t, InboxCategoryWaiting, hint.Category)
			assert.Empty(t, hint.AgentID)
			assert.Empty(t, hint.Activity)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for teammate inbox hint on concurrent same-second leave-waiting")
		}
	})

	t.Run("brokerHeartbeat", func(t *testing.T) {
		f := newReconcileFixture(t)
		setInboxDashboardExperiment(t, f.srv, true)
		ownerID := tid("owner-hb-race")
		teammateID := tid("mate-hb-race")
		createTestUserWithProjectRole(t, f.s, ownerID, "owner-hb-race@test.com", f.projectID, store.ProjectRoleOwner)
		createTestUserWithProjectRole(t, f.s, teammateID, "mate-hb-race@test.com", f.projectID, store.ProjectRoleMember)

		var injected atomic.Bool
		_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnUpdateAgentStatus: func(uctx context.Context, id string, su store.AgentStatusUpdate) error {
					if injected.CompareAndSwap(false, true) {
						if err := inner.UpdateAgentStatus(uctx, id, store.AgentStatusUpdate{
							Activity: string(state.ActivityWaitingForInput),
						}); err != nil {
							return err
						}
					}
					return inner.UpdateAgentStatus(uctx, id, su)
				},
			}
		})

		// Seed ActivityThinking while the broker heartbeat reports ActivityWorking
		// and a concurrent writer injects ActivityWaitingForInput between pre-read
		// and UpdateAgentStatus. handleBrokerHeartbeat only writes Activity when
		// agentHB.Activity != agent.Activity, so a heartbeat leaving waiting_for_input
		// always differs from pre-read agent; this verifies that statusResult.PriorActivity
		// (from the locked row, not stale pre-read ActivityThinking) is passed to
		// withPriorAgentActivity so cross-replica leave-waiting hints still fire.
		a := f.addAgent("hb-race-1", string(state.PhaseRunning), string(state.ActivityThinking), func(a *store.Agent) {
			a.OwnerID = ownerID
			a.ContainerStatus = "running"
			a.LastActivityEvent = time.Now()
		})

		pub := NewChannelEventPublisher()
		t.Cleanup(pub.Close)
		f.srv.SetEventPublisher(pub)
		ownerCh, unsubOwner := pub.Subscribe("user." + ownerID + ".inbox")
		t.Cleanup(unsubOwner)
		teammateCh, unsubTeammate := pub.Subscribe("user." + teammateID + ".inbox")
		t.Cleanup(unsubTeammate)

		fault.Arm()
		f.send(brokerHeartbeatRequest{
			Status:    store.BrokerStatusOnline,
			Inventory: completeInventory(),
			Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{{
				Slug: a.Slug, Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking), ContainerStatus: "running", RuntimeTarget: "docker",
			}}}},
		})
		require.True(t, injected.Load(), "concurrent transition hook must have fired")

		select {
		case evt := <-ownerCh:
			var hint InboxHint
			require.NoError(t, json.Unmarshal(evt.Data, &hint))
			assert.Equal(t, InboxCategoryWaiting, hint.Category)
			assert.Equal(t, a.ID, hint.AgentID)
			assert.Equal(t, string(state.ActivityWorking), hint.Activity)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for owner inbox hint on concurrent same-second broker heartbeat leave-waiting")
		}
		select {
		case evt := <-teammateCh:
			var hint InboxHint
			require.NoError(t, json.Unmarshal(evt.Data, &hint))
			assert.Equal(t, InboxCategoryWaiting, hint.Category)
			assert.Empty(t, hint.AgentID)
			assert.Empty(t, hint.Activity)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for teammate inbox hint on concurrent same-second broker heartbeat leave-waiting")
		}
	})
}

// publishAgentStatusNoLeaveWaitingAllowlist lists every production
// PublishAgentStatus call site in pkg/hub/*.go that intentionally does NOT
// attach withPriorAgentActivity because it can never transition an agent out
// of waiting_for_input (or is a deletion-path publish governed by design §5.2).
// Any new PublishAgentStatus call site in pkg/hub/*.go must either pass
// withPriorAgentActivity or be explicitly audited and added here.
var publishAgentStatusNoLeaveWaitingAllowlist = map[string]string{
	"agent_delete_engine.go:publishStatus":                    "deletion engine publish; design §5.2 emits no waiting hint on deletion",
	"agent_delete_guards.go:claimStopStopping":                "sets phase=stopping without clearing activity; terminal stop/suspend clears waiting",
	"agent_delete_guards.go:rollbackStopStopping":             "rolls back stopping -> priorPhase; never leaves waiting_for_input",
	"agent_delete_hold.go:retryHeldLiveAgent":                 "deletion hold snapshot; design §5.2",
	"agent_delete_indoubt.go:finalizeInDoubtDelete":           "deletion in-doubt snapshot; design §5.2",
	"agent_delete_indoubt.go:recheckInDoubt":                  "deletion in-doubt snapshot; design §5.2",
	"fixture_purge.go:purgeFixtureAgent":                      "fixture purge deletion snapshot; design §5.2",
	"handlers_agent_launch_report.go:handleAgentLaunchReport": "async create/start/restart launch report (waiting already cleared at launch begin)",
	"handlers_agents_core.go:performAgentDelete":              "agent deletion snapshot; design §5.2",
	"idle_suspend_recovery.go:abandonStuckIdleSuspends":       "abandoned idle suspend; agent stays running with unchanged activity",
	"launch_reaper_handler.go:launchReaperTickHandler":        "reaps timed-out provisioning/starting launches",
	"user_deletion_reconciler.go:claimUserDeletionAgent":      "user deletion reconciler snapshot; design §5.2",
}

type publishAgentStatusCallSite struct {
	file         string
	line         int
	fnName       string
	carriesPrior bool
}

// collectPublishAgentStatusCallSites walks parsed Go file and returns every
// PublishAgentStatus call site along with whether its context argument carries
// prior activity via withPriorAgentActivity.
func collectPublishAgentStatusCallSites(fset *token.FileSet, fileName string, file *ast.File) []publishAgentStatusCallSite {
	cloneScope := func(m map[string]bool) map[string]bool {
		out := make(map[string]bool, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}

	var exprCarriesPrior func(expr ast.Expr, scope map[string]bool) bool
	exprCarriesPrior = func(expr ast.Expr, scope map[string]bool) bool {
		switch e := expr.(type) {
		case *ast.Ident:
			return scope[e.Name]
		case *ast.CallExpr:
			if ident, ok := e.Fun.(*ast.Ident); ok {
				if ident.Name == "withPriorAgentActivity" {
					return true
				}
				if ident.Name == "withSuppressIdleSuspendStopped" && len(e.Args) >= 1 {
					return exprCarriesPrior(e.Args[0], scope)
				}
			}
		}
		return false
	}

	var sites []publishAgentStatusCallSite

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}

		type lexicalScope struct {
			carries  map[string]bool
			declared map[string]bool
		}

		newChildScope := func(parent *lexicalScope) *lexicalScope {
			return &lexicalScope{
				carries:  cloneScope(parent.carries),
				declared: map[string]bool{},
			}
		}

		var checkExpr func(expr ast.Expr, scope *lexicalScope, onClobber func(string))
		var walkBlock func(block *ast.BlockStmt, parent *lexicalScope, onClobber func(string))
		var walkStmt func(stmt ast.Stmt, scope *lexicalScope, onClobber func(string))

		propagateClobber := func(scope *lexicalScope, name string, onClobber func(string)) {
			delete(scope.carries, name)
			if !scope.declared[name] && onClobber != nil {
				onClobber(name)
			}
		}

		checkExpr = func(expr ast.Expr, scope *lexicalScope, onClobber func(string)) {
			if expr == nil {
				return
			}
			ast.Inspect(expr, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.FuncLit:
					litScope := newChildScope(scope)
					if node.Type != nil && node.Type.Params != nil {
						for _, field := range node.Type.Params.List {
							for _, id := range field.Names {
								litScope.declared[id.Name] = true
								delete(litScope.carries, id.Name)
							}
						}
					}
					if node.Type != nil && node.Type.Results != nil {
						for _, field := range node.Type.Results.List {
							for _, id := range field.Names {
								litScope.declared[id.Name] = true
								delete(litScope.carries, id.Name)
							}
						}
					}
					litClobber := func(name string) {
						propagateClobber(scope, name, onClobber)
					}
					for _, stmt := range node.Body.List {
						walkStmt(stmt, litScope, litClobber)
					}
					return false
				case *ast.CallExpr:
					sel, ok := node.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "PublishAgentStatus" || len(node.Args) < 1 {
						return true
					}
					pos := fset.Position(node.Pos())
					sites = append(sites, publishAgentStatusCallSite{
						file:         fileName,
						line:         pos.Line,
						fnName:       fn.Name.Name,
						carriesPrior: exprCarriesPrior(node.Args[0], scope.carries),
					})
				}
				return true
			})
		}

		walkBlock = func(block *ast.BlockStmt, parent *lexicalScope, onClobber func(string)) {
			if block == nil {
				return
			}
			local := newChildScope(parent)
			childClobber := func(name string) {
				propagateClobber(parent, name, onClobber)
			}
			for _, stmt := range block.List {
				walkStmt(stmt, local, childClobber)
			}
		}

		walkStmt = func(stmt ast.Stmt, scope *lexicalScope, onClobber func(string)) {
			if stmt == nil {
				return
			}
			switch s := stmt.(type) {
			case *ast.BlockStmt:
				walkBlock(s, scope, onClobber)
			case *ast.AssignStmt:
				for _, rhs := range s.Rhs {
					checkExpr(rhs, scope, onClobber)
				}
				for i, lhs := range s.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok {
						continue
					}
					if s.Tok == token.DEFINE {
						scope.declared[id.Name] = true
						if len(s.Rhs) == len(s.Lhs) && exprCarriesPrior(s.Rhs[i], scope.carries) {
							scope.carries[id.Name] = true
						} else {
							delete(scope.carries, id.Name)
						}
					} else {
						if len(s.Rhs) == len(s.Lhs) && exprCarriesPrior(s.Rhs[i], scope.carries) {
							scope.carries[id.Name] = true
						} else {
							propagateClobber(scope, id.Name, onClobber)
						}
					}
				}
			case *ast.DeclStmt:
				gd, ok := s.Decl.(*ast.GenDecl)
				if !ok {
					return
				}
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, val := range vs.Values {
						checkExpr(val, scope, onClobber)
					}
					for i, id := range vs.Names {
						scope.declared[id.Name] = true
						if len(vs.Values) == len(vs.Names) && exprCarriesPrior(vs.Values[i], scope.carries) {
							scope.carries[id.Name] = true
						} else {
							delete(scope.carries, id.Name)
						}
					}
				}
			case *ast.ExprStmt:
				checkExpr(s.X, scope, onClobber)
			case *ast.GoStmt:
				checkExpr(s.Call, scope, onClobber)
			case *ast.DeferStmt:
				checkExpr(s.Call, scope, onClobber)
			case *ast.ReturnStmt:
				for _, r := range s.Results {
					checkExpr(r, scope, onClobber)
				}
			case *ast.SendStmt:
				checkExpr(s.Chan, scope, onClobber)
				checkExpr(s.Value, scope, onClobber)
			case *ast.IfStmt:
				ifScope := newChildScope(scope)
				ifClobber := func(name string) {
					propagateClobber(scope, name, onClobber)
				}
				walkStmt(s.Init, ifScope, ifClobber)
				checkExpr(s.Cond, ifScope, ifClobber)
				walkBlock(s.Body, ifScope, ifClobber)
				walkStmt(s.Else, ifScope, ifClobber)
			case *ast.ForStmt:
				forScope := newChildScope(scope)
				forClobber := func(name string) {
					propagateClobber(scope, name, onClobber)
				}
				walkStmt(s.Init, forScope, forClobber)
				checkExpr(s.Cond, forScope, forClobber)
				walkStmt(s.Post, forScope, forClobber)
				walkBlock(s.Body, forScope, forClobber)
			case *ast.RangeStmt:
				rangeScope := newChildScope(scope)
				rangeClobber := func(name string) {
					propagateClobber(scope, name, onClobber)
				}
				checkExpr(s.X, rangeScope, rangeClobber)
				walkBlock(s.Body, rangeScope, rangeClobber)
			case *ast.SwitchStmt:
				swScope := newChildScope(scope)
				swClobber := func(name string) {
					propagateClobber(scope, name, onClobber)
				}
				walkStmt(s.Init, swScope, swClobber)
				checkExpr(s.Tag, swScope, swClobber)
				for _, clause := range s.Body.List {
					cc, ok := clause.(*ast.CaseClause)
					if !ok {
						continue
					}
					for _, e := range cc.List {
						checkExpr(e, swScope, swClobber)
					}
					caseScope := newChildScope(swScope)
					caseClobber := func(name string) {
						propagateClobber(swScope, name, swClobber)
					}
					for _, cs := range cc.Body {
						walkStmt(cs, caseScope, caseClobber)
					}
				}
			case *ast.TypeSwitchStmt:
				swScope := newChildScope(scope)
				swClobber := func(name string) {
					propagateClobber(scope, name, onClobber)
				}
				walkStmt(s.Init, swScope, swClobber)
				walkStmt(s.Assign, swScope, swClobber)
				for _, clause := range s.Body.List {
					cc, ok := clause.(*ast.CaseClause)
					if !ok {
						continue
					}
					caseScope := newChildScope(swScope)
					caseClobber := func(name string) {
						propagateClobber(swScope, name, swClobber)
					}
					for _, cs := range cc.Body {
						walkStmt(cs, caseScope, caseClobber)
					}
				}
			case *ast.SelectStmt:
				for _, clause := range s.Body.List {
					cc, ok := clause.(*ast.CommClause)
					if !ok {
						continue
					}
					caseScope := newChildScope(scope)
					caseClobber := func(name string) {
						propagateClobber(scope, name, onClobber)
					}
					walkStmt(cc.Comm, caseScope, caseClobber)
					for _, cs := range cc.Body {
						walkStmt(cs, caseScope, caseClobber)
					}
				}
			case *ast.LabeledStmt:
				walkStmt(s.Stmt, scope, onClobber)
			}
		}

		rootScope := &lexicalScope{
			carries:  map[string]bool{},
			declared: map[string]bool{},
		}
		walkBlock(fn.Body, rootScope, nil)
	}

	return sites
}

func TestPublishAgentStatus_CallSitesDeclarePriorActivity(t *testing.T) {
	// pkgmove:scan-covers guardScanSubdirs
	// Reason: PublishAgentStatus call sites in pkg/hub or moved area subpackages must declare prior activity.
	entries, err := readGuardScanDirs(".")
	require.NoError(t, err)

	fset := token.NewFileSet()
	seenAllowlisted := map[string]bool{}

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		require.NoError(t, err, "parse %s", name)

		for _, site := range collectPublishAgentStatusCallSites(fset, name, file) {
			key := site.file + ":" + site.fnName
			if site.carriesPrior {
				if _, inAllow := publishAgentStatusNoLeaveWaitingAllowlist[key]; inAllow {
					t.Errorf("site %s is wired with withPriorAgentActivity and should be removed from publishAgentStatusNoLeaveWaitingAllowlist", key)
				}
				continue
			}
			if _, ok := publishAgentStatusNoLeaveWaitingAllowlist[key]; !ok {
				t.Errorf("%s:%d (%s): PublishAgentStatus call does not pass withPriorAgentActivity and is not in publishAgentStatusNoLeaveWaitingAllowlist",
					site.file, site.line, site.fnName)
			} else {
				seenAllowlisted[key] = true
			}
		}
	}

	for key := range publishAgentStatusNoLeaveWaitingAllowlist {
		if !seenAllowlisted[key] {
			t.Errorf("stale entry in publishAgentStatusNoLeaveWaitingAllowlist: %s no longer has an unwired PublishAgentStatus call", key)
		}
	}
}

func TestPublishAgentStatus_CallSiteGuardDetectsConditionalClobber(t *testing.T) {
	tests := []struct {
		name             string
		src              string
		wantCarriesPrior bool
	}{
		{
			name: "if branch clobbers outer ctx",
			src: `package p
func f(cond bool) {
	ctx := withPriorAgentActivity(base, prior)
	if cond {
		ctx = base
	}
	s.events.PublishAgentStatus(ctx, a)
}`,
			wantCarriesPrior: false,
		},
		{
			name: "else branch clobbers outer ctx",
			src: `package p
func f(cond bool) {
	ctx := withPriorAgentActivity(base, prior)
	if cond {
		_ = ctx
	} else {
		ctx = base
	}
	s.events.PublishAgentStatus(ctx, a)
}`,
			wantCarriesPrior: false,
		},
		{
			name: "switch case clobbers outer ctx",
			src: `package p
func f(x int) {
	ctx := withPriorAgentActivity(base, prior)
	switch x {
	case 1:
		ctx = base
	}
	s.events.PublishAgentStatus(ctx, a)
}`,
			wantCarriesPrior: false,
		},
		{
			name: "for body clobbers outer ctx",
			src: `package p
func f() {
	ctx := withPriorAgentActivity(base, prior)
	for i := 0; i < 2; i++ {
		ctx = base
	}
	s.events.PublishAgentStatus(ctx, a)
}`,
			wantCarriesPrior: false,
		},
		{
			name: "nested block clobbers outer ctx",
			src: `package p
func f() {
	ctx := withPriorAgentActivity(base, prior)
	{
		ctx = base
	}
	s.events.PublishAgentStatus(ctx, a)
}`,
			wantCarriesPrior: false,
		},
		{
			name: "shadowing short declaration in if does not clobber outer ctx",
			src: `package p
func f(cond bool) {
	ctx := withPriorAgentActivity(base, prior)
	if cond {
		ctx := base
		_ = ctx
	}
	s.events.PublishAgentStatus(ctx, a)
}`,
			wantCarriesPrior: true,
		},
		{
			name: "conditional wrapper preserving prior activity stays valid",
			src: `package p
func f(cond bool) {
	ctx := withPriorAgentActivity(base, prior)
	if cond {
		ctx = withSuppressIdleSuspendStopped(ctx)
	}
	s.events.PublishAgentStatus(ctx, a)
}`,
			wantCarriesPrior: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "sample.go", tc.src, 0)
			require.NoError(t, err)
			sites := collectPublishAgentStatusCallSites(fset, "sample.go", file)
			require.Len(t, sites, 1)
			assert.Equal(t, tc.wantCarriesPrior, sites[0].carriesPrior)
		})
	}
}

func TestPublishAgentStatus_ORsTrackedAndSuppliedPriorWaiting(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setInboxDashboardExperiment(t, srv, true)

	project := &store.Project{ID: tid("proj-or-wait"), Name: "ORWait", Slug: "or-wait"}
	require.NoError(t, s.CreateProject(ctx, project))
	ownerID := tid("owner-or-wait")
	teammateID := tid("mate-or-wait")
	createTestUserWithProjectRole(t, s, ownerID, "owner-or-wait@test.com", project.ID, store.ProjectRoleOwner)
	createTestUserWithProjectRole(t, s, teammateID, "mate-or-wait@test.com", project.ID, store.ProjectRoleMember)

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	srv.SetEventPublisher(pub)
	ownerCh, unsubOwner := pub.Subscribe("user." + ownerID + ".inbox")
	t.Cleanup(unsubOwner)
	teammateCh, unsubTeammate := pub.Subscribe("user." + teammateID + ".inbox")
	t.Cleanup(unsubTeammate)

	agent := &store.Agent{
		ID: tid("agent-or-wait"), Slug: "agent-or-wait", Name: "agent-or-wait", ProjectID: project.ID,
		OwnerID: ownerID, Phase: string(state.PhaseRunning), Activity: string(state.ActivityWaitingForInput),
	}
	// First publish records waiting_for_input in the local publisher's waitingAgents map.
	pub.PublishAgentStatus(ctx, agent)
	select {
	case <-ownerCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial owner waiting hint")
	}
	select {
	case <-teammateCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial teammate waiting hint")
	}

	// Subsequent leave-waiting publish supplies a stale non-waiting prior activity
	// on ctx. Local tracking still knows the agent was waiting, so the leave-waiting
	// hint must not be suppressed.
	agent.Phase = string(state.PhaseStopped)
	agent.Activity = ""
	pub.PublishAgentStatus(withPriorAgentActivity(ctx, string(state.ActivityWorking)), agent)

	select {
	case evt := <-ownerCh:
		var hint InboxHint
		require.NoError(t, json.Unmarshal(evt.Data, &hint))
		assert.Equal(t, InboxCategoryWaiting, hint.Category)
		assert.Equal(t, agent.ID, hint.AgentID)
		assert.Equal(t, "", hint.Activity)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for owner leave-waiting hint when tracked wasWaiting is true")
	}
	select {
	case evt := <-teammateCh:
		var hint InboxHint
		require.NoError(t, json.Unmarshal(evt.Data, &hint))
		assert.Equal(t, InboxCategoryWaiting, hint.Category)
		assert.Empty(t, hint.AgentID)
		assert.Empty(t, hint.Activity)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for teammate leave-waiting hint when tracked wasWaiting is true")
	}
}

type midRPCStopHookDispatcher struct {
	noopDispatcher
	onStop func(ctx context.Context, agent *store.Agent) error
}

func (d *midRPCStopHookDispatcher) DispatchAgentStop(ctx context.Context, agent *store.Agent) error {
	if d.onStop != nil {
		return d.onStop(ctx, agent)
	}
	return nil
}

func TestStopSuspend_MidRPCWaitingTransitionEmitsHint(t *testing.T) {
	setup := func(t *testing.T, slug, initialActivity string, mutateAgent func(*store.Agent)) (*Server, store.Store, *store.Agent, *midRPCStopHookDispatcher, <-chan Event, <-chan Event) {
		t.Helper()
		ctx := context.Background()
		srv, s := testServer(t)
		setInboxDashboardExperiment(t, srv, true)

		project := &store.Project{ID: tid("proj-midrpc-" + slug), Name: "MidRPC-" + slug, Slug: "midrpc-" + slug}
		require.NoError(t, s.CreateProject(ctx, project))
		ownerID := tid("owner-midrpc-" + slug)
		teammateID := tid("mate-midrpc-" + slug)
		createTestUserWithProjectRole(t, s, ownerID, "owner-"+slug+"@test.com", project.ID, store.ProjectRoleOwner)
		createTestUserWithProjectRole(t, s, teammateID, "mate-"+slug+"@test.com", project.ID, store.ProjectRoleMember)

		broker := &store.RuntimeBroker{
			ID:       tid("broker-midrpc-" + slug),
			Name:     "broker-" + slug,
			Slug:     "broker-" + slug,
			Status:   store.BrokerStatusOnline,
			Endpoint: "http://127.0.0.1:9999",
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  project.ID,
			BrokerID:   broker.ID,
			BrokerName: broker.Name,
			Status:     store.BrokerStatusOnline,
		}))

		agent := &store.Agent{
			ID:              tid("agent-midrpc-" + slug),
			Slug:            slug,
			Name:            slug,
			ProjectID:       project.ID,
			OwnerID:         ownerID,
			RuntimeBrokerID: broker.ID,
			RunID:           "run-1",
			Phase:           string(state.PhaseRunning),
			Activity:        initialActivity,
			ContainerStatus: "running",
			LastSeen:        time.Now(),
		}
		if mutateAgent != nil {
			mutateAgent(agent)
		}
		require.NoError(t, s.CreateAgent(ctx, agent))

		// Fresh publisher: waitingAgents map has NO local record of waiting_for_input,
		// proving that the caller passes the locked-row PriorActivity to PublishAgentStatus.
		pub := NewChannelEventPublisher()
		t.Cleanup(pub.Close)
		srv.SetEventPublisher(pub)
		ownerCh, unsubOwner := pub.Subscribe("user." + ownerID + ".inbox")
		t.Cleanup(unsubOwner)
		teammateCh, unsubTeammate := pub.Subscribe("user." + teammateID + ".inbox")
		t.Cleanup(unsubTeammate)

		disp := &midRPCStopHookDispatcher{
			onStop: func(dctx context.Context, a *store.Agent) error {
				return s.UpdateAgentStatus(dctx, a.ID, store.AgentStatusUpdate{
					Activity: string(state.ActivityWaitingForInput),
				})
			},
		}
		srv.SetDispatcher(disp)
		return srv, s, agent, disp, ownerCh, teammateCh
	}

	assertHints := func(t *testing.T, agentID string, ownerCh, teammateCh <-chan Event) {
		t.Helper()
		select {
		case evt := <-ownerCh:
			var hint InboxHint
			require.NoError(t, json.Unmarshal(evt.Data, &hint))
			assert.Equal(t, InboxCategoryWaiting, hint.Category)
			assert.Equal(t, agentID, hint.AgentID)
			assert.Equal(t, "", hint.Activity)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for owner leave-waiting inbox hint after mid-RPC waiting transition")
		}
		select {
		case evt := <-teammateCh:
			var hint InboxHint
			require.NoError(t, json.Unmarshal(evt.Data, &hint))
			assert.Equal(t, InboxCategoryWaiting, hint.Category)
			assert.Empty(t, hint.AgentID)
			assert.Empty(t, hint.Activity)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for teammate leave-waiting inbox hint after mid-RPC waiting transition")
		}
	}

	t.Run("handleAgentLifecycle_stop", func(t *testing.T) {
		srv, _, agent, _, ownerCh, teammateCh := setup(t, "lc-stop", string(state.ActivityThinking), nil)
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertHints(t, agent.ID, ownerCh, teammateCh)
	})

	t.Run("suspendAgent", func(t *testing.T) {
		srv, _, agent, _, ownerCh, teammateCh := setup(t, "suspend", string(state.ActivityThinking), nil)
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/suspend", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertHints(t, agent.ID, ownerCh, teammateCh)
	})

	t.Run("autoSuspendAgent", func(t *testing.T) {
		srv, s, agent, disp, ownerCh, teammateCh := setup(t, "autosuspend", string(state.ActivityStalled), func(a *store.Agent) {
			a.StalledFromActivity = string(state.ActivityWorking)
		})
		fresh, err := s.GetAgent(context.Background(), agent.ID)
		require.NoError(t, err)
		ok := srv.autoSuspendAgent(context.Background(), disp, fresh, state.SuspendReasonStalled)
		require.True(t, ok, "autoSuspendAgent must succeed")
		assertHints(t, agent.ID, ownerCh, teammateCh)
	})

	t.Run("handleManagedAgentLifecycle_stop", func(t *testing.T) {
		ctx := context.Background()
		managedBackendMu.Lock()
		prevBackend := managedBackendInst
		managedBackendInst = stubManagedAgentBackend{}
		managedBackendMu.Unlock()
		t.Cleanup(func() {
			managedBackendMu.Lock()
			managedBackendInst = prevBackend
			managedBackendMu.Unlock()
		})

		var injected atomic.Bool
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpdateAgentStatus: func(uctx context.Context, id string, su store.AgentStatusUpdate) error {
					if injected.CompareAndSwap(false, true) {
						if err := inner.UpdateAgentStatus(uctx, id, store.AgentStatusUpdate{
							Activity: string(state.ActivityWaitingForInput),
						}); err != nil {
							return err
						}
					}
					return inner.UpdateAgentStatus(uctx, id, su)
				},
			}
		})
		setInboxDashboardExperiment(t, srv, true)

		project := &store.Project{ID: tid("proj-midrpc-managed"), Name: "MidRPC-Managed", Slug: "midrpc-managed"}
		require.NoError(t, s.CreateProject(ctx, project))
		ownerID := tid("owner-midrpc-managed")
		teammateID := tid("mate-midrpc-managed")
		createTestUserWithProjectRole(t, s, ownerID, "owner-managed@test.com", project.ID, store.ProjectRoleOwner)
		createTestUserWithProjectRole(t, s, teammateID, "mate-managed@test.com", project.ID, store.ProjectRoleMember)

		agent := &store.Agent{
			ID:        tid("agent-midrpc-managed"),
			Slug:      "managed-stop",
			Name:      "managed-stop",
			ProjectID: project.ID,
			OwnerID:   ownerID,
			Runtime:   ManagedRuntimePrefix + "test",
			Phase:     string(state.PhaseRunning),
			Activity:  string(state.ActivityThinking),
		}
		require.NoError(t, s.CreateAgent(ctx, agent))

		pub := NewChannelEventPublisher()
		t.Cleanup(pub.Close)
		srv.SetEventPublisher(pub)
		ownerCh, unsubOwner := pub.Subscribe("user." + ownerID + ".inbox")
		t.Cleanup(unsubOwner)
		teammateCh, unsubTeammate := pub.Subscribe("user." + teammateID + ".inbox")
		t.Cleanup(unsubTeammate)

		fault.Arm()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, injected.Load(), "mid-stop waiting transition hook must have fired")
		assertHints(t, agent.ID, ownerCh, teammateCh)
	})
}

func TestBrokerHeartbeat_ABARaceStillEmitsLeaveWaitingHint(t *testing.T) {
	f := newReconcileFixture(t)
	setInboxDashboardExperiment(t, f.srv, true)
	ownerID := tid("owner-hb-aba")
	teammateID := tid("mate-hb-aba")
	createTestUserWithProjectRole(t, f.s, ownerID, "owner-hb-aba@test.com", f.projectID, store.ProjectRoleOwner)
	createTestUserWithProjectRole(t, f.s, teammateID, "mate-hb-aba@test.com", f.projectID, store.ProjectRoleMember)

	var injected atomic.Bool
	_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnUpdateAgentStatus: func(uctx context.Context, id string, su store.AgentStatusUpdate) error {
				if injected.CompareAndSwap(false, true) {
					// Writer 2 moves thinking -> waiting_for_input before the heartbeat's update locks the row.
					if err := inner.UpdateAgentStatus(uctx, id, store.AgentStatusUpdate{
						Activity: string(state.ActivityWaitingForInput),
					}); err != nil {
						return err
					}
					// Heartbeat writes waiting_for_input -> working.
					if err := inner.UpdateAgentStatus(uctx, id, su); err != nil {
						return err
					}
					// Writer 3 moves working -> thinking within the same second before
					// handleBrokerHeartbeat's post-update GetAgent runs, returning the row
					// to the exact visible state of the pre-read agent (ABA).
					return inner.UpdateAgentStatus(uctx, id, store.AgentStatusUpdate{
						Activity: string(state.ActivityThinking),
					})
				}
				return inner.UpdateAgentStatus(uctx, id, su)
			},
		}
	})

	a := f.addAgent("hb-aba-1", string(state.PhaseRunning), string(state.ActivityThinking), func(a *store.Agent) {
		a.OwnerID = ownerID
		a.ContainerStatus = "running"
		a.LastActivityEvent = time.Now()
	})

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)
	ownerCh, unsubOwner := pub.Subscribe("user." + ownerID + ".inbox")
	t.Cleanup(unsubOwner)
	teammateCh, unsubTeammate := pub.Subscribe("user." + teammateID + ".inbox")
	t.Cleanup(unsubTeammate)

	fault.Arm()
	f.send(brokerHeartbeatRequest{
		Status:    store.BrokerStatusOnline,
		Inventory: completeInventory(),
		Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{{
			Slug: a.Slug, Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking), ContainerStatus: "running", RuntimeTarget: "docker",
		}}}},
	})
	require.True(t, injected.Load(), "ABA interleaving hook must have fired")

	select {
	case evt := <-ownerCh:
		var hint InboxHint
		require.NoError(t, json.Unmarshal(evt.Data, &hint))
		assert.Equal(t, InboxCategoryWaiting, hint.Category)
		assert.Equal(t, a.ID, hint.AgentID)
		assert.Equal(t, string(state.ActivityThinking), hint.Activity)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for owner inbox hint on broker heartbeat ABA race")
	}
	select {
	case evt := <-teammateCh:
		var hint InboxHint
		require.NoError(t, json.Unmarshal(evt.Data, &hint))
		assert.Equal(t, InboxCategoryWaiting, hint.Category)
		assert.Empty(t, hint.AgentID)
		assert.Empty(t, hint.Activity)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for teammate inbox hint on broker heartbeat ABA race")
	}
}
