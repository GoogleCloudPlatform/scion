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

//go:build !windows

package brokerconvert

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func (cf *colocatedFixture) applyCWith(drain, force bool) (*Report, error) {
	cf.t.Helper()
	var in ApplyInput
	insts, err := cf.env.LoadInstances()
	require.NoError(cf.t, err)
	if len(insts) > 0 {
		in = cf.resumeInput()
	} else {
		_, in = cf.plan()
	}
	in.Drain = drain
	in.Force = force
	return ApplyColocated(context.Background(), cf.env, cf.ce(), in)
}

func TestColocatedApply_DrainAndPass3Wake(t *testing.T) {
	cf := newColocatedFixture(t)
	cf.env.SeedOwnership = func(brokerID, projectID, agentID, slug string) error { return nil }
	cf.env.CleanupAdoptedContainers = func(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, adoptedAgentIDs map[string]bool) error {
		return nil
	}
	cf.hub.agents[applyLegacyID] = []map[string]any{
		{"id": "a-run-1", "name": "worker-1", "slug": "worker-1", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		{"id": "a-run-2", "name": "worker-2", "slug": "worker-2", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		{"id": "a-sus-pre", "name": "sleeper", "slug": "sleeper", "projectId": "p-1", "project": "web", "phase": "suspended", "appliedConfig": map[string]any{"profile": "build"}},
		{"id": "a-stop", "name": "done", "slug": "done", "projectId": "p-1", "project": "web", "phase": "stopped"},
	}

	// Pass 1: --apply --drain suspends running agents, records WakeList, adopts all 3 suspended agents.
	rep, err := cf.applyCWith(true, false)
	require.NoError(t, err)
	assert.Equal(t, JournalAwaitingStop, rep.State)
	assert.Equal(t, []string{"a-run-1", "a-run-2"}, cf.hub.suspended)
	assert.False(t, cf.hub.suspendForced["a-run-1"])
	assert.False(t, cf.hub.suspendForced["a-run-2"])
	require.Len(t, rep.WakeList, 2)
	assert.Equal(t, StepDone, rep.WakeList[0].Drain)
	assert.Equal(t, StepPending, rep.WakeList[0].Wake)
	assert.Len(t, rep.AdoptedAgents, 3, "2 drained + 1 pre-suspended adopted")
	assert.Len(t, rep.SkippedAgents, 1, "1 stopped agent skipped")

	// Human & JSON output render wake list and adopted count against plan without leaking secrets.
	require.NotNil(t, rep.PlannedAdoptable)
	assert.Equal(t, 1, *rep.PlannedAdoptable)
	var human bytes.Buffer
	require.NoError(t, WriteReportHuman(&human, rep))
	assert.Contains(t, human.String(), "Adopted suspended agents (3 of 1 planned + 2 drained):")
	assert.Contains(t, human.String(), "Wake list (2):")
	assert.Contains(t, human.String(), "worker-1 (a-run-1, project web) -> docker: drain=done, wake=pending")
	assert.NotContains(t, human.String(), plantedApplyEnv)
	assert.NotContains(t, human.String(), plantedJoinSecret)

	// Pass 2: server stopped -> writes settings, reminds operator Pass 3 will wake drained agents.
	cf.serverUp = false
	_, err = cf.applyCWith(false, false)
	require.NoError(t, err)
	j := cf.journal()
	assert.Equal(t, JournalApplied, j.State)
	assert.False(t, j.HasStarted(), "pending wake items must not block server start")

	// Start-pending note while server is still down.
	rep, err = cf.applyCWith(false, false)
	require.NoError(t, err)
	assert.Contains(t, rep.Notes, NoteColocatedStartWithWake)

	// Pass 3 while flat instance is still offline: waits, does not wake yet.
	cf.serverUp = true
	cf.online = false
	rep, err = cf.applyCWith(false, false)
	require.NoError(t, err)
	assert.Contains(t, rep.Notes, NoteColocatedCleanupWaiting)
	assert.Empty(t, cf.hub.started, "must not wake agents before flat instance is online")

	// Pass 3 once flat instance is online: removes credentials AND wakes only drained agents.
	cf.online = true
	rep, err = cf.applyCWith(false, false)
	require.NoError(t, err)
	assert.Contains(t, rep.Notes, NoteColocatedDone)
	assert.Contains(t, rep.Notes, NoteWakeDone)
	assert.Equal(t, []string{"a-run-1", "a-run-2"}, cf.hub.started, "only drained agents resumed, pre-suspended stays suspended")
	for _, wl := range rep.WakeList {
		assert.Equal(t, StepDone, wl.Drain)
		assert.Equal(t, StepDone, wl.Wake)
	}

	// Subsequent Pass 3 is a no-op (ColocatedDone), zero duplicate starts.
	rep, err = cf.applyCWith(false, false)
	require.NoError(t, err)
	assert.Contains(t, rep.Notes, NoteColocatedDone)
	assert.Equal(t, []string{"a-run-1", "a-run-2"}, cf.hub.started)
}

func TestDrain_NeverSuspendRefusedUnlessForced(t *testing.T) {
	t.Run("refuses before suspending any agent when never-suspend present", func(t *testing.T) {
		cf := newColocatedFixture(t)
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-norm", "name": "normal", "projectId": "p-1", "project": "web", "phase": "running", "suspendPolicy": "auto", "appliedConfig": map[string]any{"profile": "build"}},
			{"id": "a-pin", "name": "pinned", "projectId": "p-1", "project": "web", "phase": "running", "suspendPolicy": "never", "appliedConfig": map[string]any{"profile": "build"}},
		}
		rep, err := cf.applyCWith(true, false)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseNeverSuspend, rep.Refusal.Code)
		require.Len(t, rep.Refusal.Agents, 1)
		assert.Equal(t, "a-pin", rep.Refusal.Agents[0].ID)
		assert.Empty(t, cf.hub.suspended, "must not suspend normal agent when never-suspend precheck refuses")
		j, lerr := LoadJournal(cf.g)
		require.NoError(t, lerr)
		assert.Nil(t, j, "must not create journal on precheck refusal")
	})

	t.Run("force overrides never-suspend and sends force=true to Hub", func(t *testing.T) {
		cf := newColocatedFixture(t)
		cf.env.SeedOwnership = func(brokerID, projectID, agentID, slug string) error { return nil }
		cf.env.CleanupAdoptedContainers = func(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, adoptedAgentIDs map[string]bool) error {
			return nil
		}
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-norm", "name": "normal", "projectId": "p-1", "project": "web", "phase": "running", "suspendPolicy": "auto", "appliedConfig": map[string]any{"profile": "build"}},
			{"id": "a-pin", "name": "pinned", "projectId": "p-1", "project": "web", "phase": "running", "suspendPolicy": "never", "appliedConfig": map[string]any{"profile": "build"}},
		}
		rep, err := cf.applyCWith(true, true)
		require.NoError(t, err)
		assert.Equal(t, JournalAwaitingStop, rep.State)
		assert.ElementsMatch(t, []string{"a-norm", "a-pin"}, cf.hub.suspended)
		assert.True(t, cf.hub.suspendForced["a-pin"], "force=true must be sent to Hub for never-suspend override")
		assert.Len(t, rep.WakeList, 2)
	})

	t.Run("Hub 409 agent_never_suspend maps to RefuseNeverSuspend without leaking Hub message", func(t *testing.T) {
		cf := newColocatedFixture(t)
		// Omit suspendPolicy in List so precheck passes and Hub enforces 409.
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-pin", "name": "pinned", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		}
		cf.hub.enforceNeverSuspend["a-pin"] = true
		rep, err := cf.applyCWith(true, false)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseNeverSuspend, rep.Refusal.Code)
		j := cf.journal()
		require.NotNil(t, j)
		require.Len(t, j.WakeList, 1)
		assert.Equal(t, StepPending, j.WakeList[0].Drain.State, "rejected suspend must remain pending, not started")
		assert.NotContains(t, j.WakeList[0].Drain.Error, "PLANTED-HUB-SECRET")
	})

	t.Run("Hub 403 force_suspend_forbidden maps to RefuseForceSuspendDenied", func(t *testing.T) {
		cf := newColocatedFixture(t)
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-pin", "name": "pinned", "projectId": "p-1", "project": "web", "phase": "running", "suspendPolicy": "never", "appliedConfig": map[string]any{"profile": "build"}},
		}
		cf.hub.forbidForceSuspend = true
		rep, err := cf.applyCWith(true, true)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseForceSuspendDenied, rep.Refusal.Code)
		j := cf.journal()
		require.NotNil(t, j)
		assert.Equal(t, StepPending, j.WakeList[0].Drain.State)
		assert.NotContains(t, j.WakeList[0].Drain.Error, "PLANTED-HUB-SECRET")
	})

	t.Run("Force without Drain refused in both Apply and ApplyColocated", func(t *testing.T) {
		cf := newColocatedFixture(t)
		rep, err := cf.applyCWith(false, true)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseForceWithoutDrain, rep.Refusal.Code)

		af := newApplyFixture(t)
		_, in := af.plan()
		in.Force = true
		rep, err = Apply(context.Background(), af.env, in)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseForceWithoutDrain, rep.Refusal.Code)
	})
}

func TestDrain_RefusesBeforeSuspendingOnPrecheckFailure(t *testing.T) {
	t.Run("non-running active phase blocks drain", func(t *testing.T) {
		cf := newColocatedFixture(t)
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-run", "name": "runner", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
			{"id": "a-start", "name": "booting", "projectId": "p-1", "project": "web", "phase": "starting", "appliedConfig": map[string]any{"profile": "build"}},
		}
		rep, err := cf.applyCWith(true, false)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseNotDrained, rep.Refusal.Code)
		require.Len(t, rep.Refusal.Agents, 1)
		assert.Equal(t, "a-start", rep.Refusal.Agents[0].ID)
		assert.Empty(t, cf.hub.suspended, "zero agents suspended when another agent is in starting phase")
	})

	t.Run("unsupported adoption runtime refuses before suspending", func(t *testing.T) {
		cf := newColocatedFixture(t)
		cf.env.CheckAdoptionRuntime = func(inst config.V1RuntimeBrokerInstanceConfig) error {
			return ErrAdoptionUnsupported
		}
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-run", "name": "runner", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		}
		rep, err := cf.applyCWith(true, false)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseAdoptionUnsupported, rep.Refusal.Code)
		assert.Empty(t, cf.hub.suspended, "zero agents suspended when target runtime does not support adoption")
	})
}

func TestRemoteApply_DrainAndWakeCommand(t *testing.T) {
	af := newApplyFixture(t)
	af.env.SeedOwnership = func(brokerID, projectID, agentID, slug string) error { return nil }
	af.env.CleanupAdoptedContainers = func(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, adoptedAgentIDs map[string]bool) error {
		return nil
	}
	serverRunning := true
	af.env.ServerRunning = func(context.Context) bool { return serverRunning }
	af.hub.legacy["status"] = "online"
	af.hub.legacy["lastHeartbeat"] = testNow
	af.hub.agents[applyLegacyID] = []map[string]any{
		{"id": "a-1", "name": "alpha", "slug": "alpha", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		{"id": "a-2", "name": "beta", "slug": "beta", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		{"id": "a-sus", "name": "gamma", "slug": "gamma", "projectId": "p-1", "project": "web", "phase": "suspended", "appliedConfig": map[string]any{"profile": "build"}},
	}

	// Step 1: remote --apply --drain while server is running suspends running agents and instructs stop.
	_, in := af.plan()
	in.Drain = true
	rep, err := Apply(context.Background(), af.env, in)
	require.NoError(t, err)
	assert.Equal(t, JournalApplying, rep.State)
	assert.Contains(t, rep.Notes, NoteRemoteDrainedAwaitingStop)
	assert.Equal(t, []string{"a-1", "a-2"}, af.hub.suspended)
	require.Len(t, rep.WakeList, 2)
	j, err := LoadJournal(af.g)
	require.NoError(t, err)
	assert.False(t, j.HasStarted())

	// Step 2: stop server, re-run --apply (without --drain) to finish conversion.
	serverRunning = false
	af.hub.legacy["status"] = "offline"
	_, in = af.plan()
	rep, err = Apply(context.Background(), af.env, in)
	require.NoError(t, err)
	assert.Equal(t, JournalApplied, rep.State)
	assert.Contains(t, rep.Notes, NoteSwitchWithWake)
	assert.Len(t, rep.AdoptedAgents, 3)

	// Step 3: convert --wake while flat instance is still offline refuses with RefuseWakeInstanceOffline.
	af.hub.instance["status"] = "offline"
	rep, err = Wake(context.Background(), af.env)
	require.Error(t, err)
	require.NotNil(t, rep.Refusal)
	assert.Equal(t, RefuseWakeInstanceOffline, rep.Refusal.Code)
	assert.Equal(t, []string{"docker"}, rep.Refusal.Keys)
	assert.Empty(t, af.hub.started)

	// Step 4: flat instance comes online -> convert --wake resumes a-1 and a-2 (not a-sus).
	af.hub.instance["status"] = "online"
	rep, err = Wake(context.Background(), af.env)
	require.NoError(t, err)
	assert.Equal(t, ModeWake, rep.Mode)
	assert.Contains(t, rep.Notes, NoteWakeDone)
	assert.Equal(t, []string{"a-1", "a-2"}, af.hub.started)
	for _, wl := range rep.WakeList {
		assert.Equal(t, StepDone, wl.Wake)
	}

	// Step 5: re-running convert --wake is idempotent (no duplicate /start calls).
	rep, err = Wake(context.Background(), af.env)
	require.NoError(t, err)
	assert.Contains(t, rep.Notes, NoteWakeDone)
	assert.Equal(t, []string{"a-1", "a-2"}, af.hub.started)
}

func TestWake_PartialFailureAndIdempotentRetry(t *testing.T) {
	af := newApplyFixture(t)
	af.hub.instance = map[string]any{"id": applyInstanceID, "name": "build-host-docker", "status": "online"}
	af.hub.agents[applyInstanceID] = []map[string]any{
		{"id": "a-1", "name": "alpha", "projectId": "p-1", "project": "web", "runtimeBrokerId": applyInstanceID, "phase": "suspended"},
		{"id": "a-2", "name": "beta", "projectId": "p-1", "project": "web", "runtimeBrokerId": applyInstanceID, "phase": "suspended"},
		{"id": "a-3", "name": "gamma", "projectId": "p-1", "project": "web", "runtimeBrokerId": applyInstanceID, "phase": "running"}, // already running
	}
	af.hub.failNext["POST /api/v1/agents/a-2/start"] = http.StatusInternalServerError

	j, err := NewJournal("digest-1", applyLegacyID, testNow)
	require.NoError(t, err)
	j.State = JournalApplied
	j.Register = []RegisterItem{{Key: "docker", Name: "build-host-docker", BrokerID: applyInstanceID, ItemStatus: ItemStatus{State: StepDone}}}
	j.WakeList = []WakeListItem{
		{AgentID: "a-1", Name: "alpha", ProjectID: "p-1", Project: "web", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
		{AgentID: "a-2", Name: "beta", ProjectID: "p-1", Project: "web", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
		{AgentID: "a-3", Name: "gamma", ProjectID: "p-1", Project: "web", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
	}
	require.NoError(t, SaveJournal(af.g, j, testNow))

	// First wake: a-1 starts, a-2 fails 500, a-3 is already running -> marked done without calling /start.
	rep, err := Wake(context.Background(), af.env)
	require.Error(t, err)
	require.NotNil(t, rep.Refusal)
	assert.Equal(t, RefuseWakeFailed, rep.Refusal.Code)
	assert.Equal(t, http.StatusInternalServerError, rep.Refusal.HTTPStatus)
	require.Len(t, rep.Refusal.Agents, 1)
	assert.Equal(t, "a-2", rep.Refusal.Agents[0].ID)
	assert.Equal(t, []string{"a-1"}, af.hub.started, "a-3 was already running so /start skipped")

	jAfter, err := LoadJournal(af.g)
	require.NoError(t, err)
	assert.Equal(t, StepDone, jAfter.WakeList[0].Wake.State)
	assert.Equal(t, StepPending, jAfter.WakeList[1].Wake.State)
	assert.NotContains(t, jAfter.WakeList[1].Wake.Error, "PLANTED-HUB-MSG")
	assert.Equal(t, StepDone, jAfter.WakeList[2].Wake.State)
	assert.False(t, jAfter.HasStarted())

	// Retry: only a-2 is started.
	rep, err = Wake(context.Background(), af.env)
	require.NoError(t, err)
	assert.Contains(t, rep.Notes, NoteWakeDone)
	assert.Equal(t, []string{"a-1", "a-2"}, af.hub.started)

	// JSON report carries no planted Hub message.
	var jb bytes.Buffer
	require.NoError(t, WriteReportJSON(&jb, rep))
	var parsed Report
	require.NoError(t, json.Unmarshal(jb.Bytes(), &parsed))
	assert.Len(t, parsed.WakeList, 3)
}

func TestWake_PreconditionsAndNonSuspendedAgent(t *testing.T) {
	t.Run("no journal", func(t *testing.T) {
		af := newApplyFixture(t)
		rep, err := Wake(context.Background(), af.env)
		require.Error(t, err)
		assert.Equal(t, RefuseNoJournal, rep.Refusal.Code)
	})

	t.Run("journal not applied", func(t *testing.T) {
		af := newApplyFixture(t)
		j, err := NewJournal("d", applyLegacyID, testNow)
		require.NoError(t, err)
		j.State = JournalAwaitingStop
		require.NoError(t, SaveJournal(af.g, j, testNow))
		rep, err := Wake(context.Background(), af.env)
		require.Error(t, err)
		assert.Equal(t, RefuseWakeNotApplied, rep.Refusal.Code)
	})

	t.Run("empty wake list", func(t *testing.T) {
		af := newApplyFixture(t)
		j, err := NewJournal("d", applyLegacyID, testNow)
		require.NoError(t, err)
		j.State = JournalApplied
		require.NoError(t, SaveJournal(af.g, j, testNow))
		rep, err := Wake(context.Background(), af.env)
		require.NoError(t, err)
		assert.Contains(t, rep.Notes, NoteWakeEmpty)
	})

	t.Run("manually stopped agent is refused rather than started fresh", func(t *testing.T) {
		af := newApplyFixture(t)
		af.hub.instance = map[string]any{"id": applyInstanceID, "name": "build-host-docker", "status": "online"}
		af.hub.agents[applyInstanceID] = []map[string]any{
			{"id": "a-stop", "name": "stopped-one", "projectId": "p-1", "project": "web", "runtimeBrokerId": applyInstanceID, "phase": "stopped"},
		}
		j, err := NewJournal("d", applyLegacyID, testNow)
		require.NoError(t, err)
		j.State = JournalApplied
		j.Register = []RegisterItem{{Key: "docker", Name: "build-host-docker", BrokerID: applyInstanceID, ItemStatus: ItemStatus{State: StepDone}}}
		j.WakeList = []WakeListItem{
			{AgentID: "a-stop", Name: "stopped-one", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
		}
		require.NoError(t, SaveJournal(af.g, j, testNow))
		rep, err := Wake(context.Background(), af.env)
		require.Error(t, err)
		assert.Equal(t, RefuseWakeFailed, rep.Refusal.Code)
		assert.Empty(t, af.hub.started, "must not call /start on a manually stopped agent")
	})
}

func TestJournal_HasStarted_WakeList(t *testing.T) {
	j, err := NewJournal("d", applyLegacyID, testNow)
	require.NoError(t, err)
	j.WakeList = []WakeListItem{{AgentID: "a-1", Drain: ItemStatus{State: StepStarted}, Wake: ItemStatus{State: StepPending}}}
	assert.True(t, j.HasStarted(), "mid-drain item must report HasStarted")

	j.WakeList[0].Drain.State = StepDone
	assert.False(t, j.HasStarted(), "drained item waiting for wake must not block server start")

	j.WakeList[0].Wake.State = StepStarted
	assert.False(t, j.HasStarted(), "in-flight wake must not block server start")
}

func TestWake_DeletedAgentSettlesToGoneWithoutWedging(t *testing.T) {
	t.Run("remote Wake settles 404 on Get and wakes remaining agent", func(t *testing.T) {
		af := newApplyFixture(t)
		af.hub.instance = map[string]any{"id": applyInstanceID, "name": "build-host-docker", "status": "online"}
		// a-gone is absent from af.hub.agents -> GET returns 404.
		af.hub.agents[applyInstanceID] = []map[string]any{
			{"id": "a-live", "name": "live-one", "projectId": "p-1", "project": "web", "runtimeBrokerId": applyInstanceID, "phase": "suspended"},
		}
		j, err := NewJournal("d", applyLegacyID, testNow)
		require.NoError(t, err)
		j.State = JournalApplied
		j.Register = []RegisterItem{{Key: "docker", Name: "build-host-docker", BrokerID: applyInstanceID, ItemStatus: ItemStatus{State: StepDone}}}
		j.WakeList = []WakeListItem{
			{AgentID: "a-gone", Name: "deleted-one", ProjectID: "p-1", Project: "web", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
			{AgentID: "a-live", Name: "live-one", ProjectID: "p-1", Project: "web", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
		}
		require.NoError(t, SaveJournal(af.g, j, testNow))

		rep, err := Wake(context.Background(), af.env)
		require.NoError(t, err)
		assert.Contains(t, rep.Notes, NoteWakeDone)
		assert.Equal(t, []string{"a-live"}, af.hub.started)
		require.Len(t, rep.WakeList, 2)
		assert.Equal(t, WakeOutcomeGone, rep.WakeList[0].Outcome)
		assert.Equal(t, StepDone, rep.WakeList[0].Wake)
		assert.Equal(t, WakeOutcomeWoken, rep.WakeList[1].Outcome)

		var human bytes.Buffer
		require.NoError(t, WriteReportHuman(&human, rep))
		assert.Contains(t, human.String(), "outcome=gone")

		// Subsequent Wake is a clean no-op.
		rep, err = Wake(context.Background(), af.env)
		require.NoError(t, err)
		assert.Contains(t, rep.Notes, NoteWakeDone)
		assert.Equal(t, []string{"a-live"}, af.hub.started)
	})

	t.Run("404 on Start (concurrent delete) settles to gone", func(t *testing.T) {
		af := newApplyFixture(t)
		af.hub.instance = map[string]any{"id": applyInstanceID, "name": "build-host-docker", "status": "online"}
		af.hub.agents[applyInstanceID] = []map[string]any{
			{"id": "a-race", "name": "raced", "projectId": "p-1", "project": "web", "runtimeBrokerId": applyInstanceID, "phase": "suspended"},
		}
		af.hub.failNext["POST /api/v1/agents/a-race/start"] = http.StatusNotFound
		j, err := NewJournal("d", applyLegacyID, testNow)
		require.NoError(t, err)
		j.State = JournalApplied
		j.Register = []RegisterItem{{Key: "docker", Name: "build-host-docker", BrokerID: applyInstanceID, ItemStatus: ItemStatus{State: StepDone}}}
		j.WakeList = []WakeListItem{
			{AgentID: "a-race", Name: "raced", ProjectID: "p-1", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
		}
		require.NoError(t, SaveJournal(af.g, j, testNow))

		rep, err := Wake(context.Background(), af.env)
		require.NoError(t, err)
		assert.Equal(t, WakeOutcomeGone, rep.WakeList[0].Outcome)
		assert.Equal(t, StepDone, rep.WakeList[0].Wake)
	})

	t.Run("co-located Pass 3 reaches ColocatedDone when a wake-list agent was deleted", func(t *testing.T) {
		cf := newColocatedFixture(t)
		cf.env.SeedOwnership = func(brokerID, projectID, agentID, slug string) error { return nil }
		cf.env.CleanupAdoptedContainers = func(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, adoptedAgentIDs map[string]bool) error {
			return nil
		}
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-1", "name": "one", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
			{"id": "a-2", "name": "two", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		}
		_, err := cf.applyCWith(true, false)
		require.NoError(t, err)
		cf.serverUp = false
		_, err = cf.applyCWith(false, false)
		require.NoError(t, err)

		// Delete a-1 on the Hub before Pass 3.
		cf.hub.agents[applyInstanceID] = cf.hub.agents[applyInstanceID][1:]
		cf.serverUp = true
		cf.online = true
		rep, err := cf.applyCWith(false, false)
		require.NoError(t, err)
		assert.Contains(t, rep.Notes, NoteColocatedDone)
		assert.Equal(t, []string{"a-2"}, cf.hub.started)
		assert.Equal(t, WakeOutcomeGone, rep.WakeList[0].Outcome)
		assert.Equal(t, WakeOutcomeWoken, rep.WakeList[1].Outcome)

		// Next Pass 3 is ColocatedDone no-op.
		phase, ref := NextColocatedApplyPhase(cf.journal(), true)
		require.Nil(t, ref)
		assert.Equal(t, ColocatedDone, phase)
	})
}

func TestDrain_InterruptedAndPolicyRefusedReconciliation(t *testing.T) {
	t.Run("interrupted drain (StepStarted) reconciled on resume without --drain", func(t *testing.T) {
		cf := newColocatedFixture(t)
		cf.env.SeedOwnership = func(brokerID, projectID, agentID, slug string) error { return nil }
		cf.env.CleanupAdoptedContainers = func(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, adoptedAgentIDs map[string]bool) error {
			return nil
		}
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-1", "name": "one", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
			{"id": "a-2", "name": "two", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		}
		// Simulate transient 500 on a-2 leaving Drain=StepStarted.
		cf.hub.failNext["POST /api/v1/agents/a-2/suspend"] = http.StatusInternalServerError
		_, err := cf.applyCWith(true, false)
		require.Error(t, err)
		jMid := cf.journal()
		assert.Equal(t, StepStarted, jMid.WakeList[1].Drain.State)
		assert.True(t, jMid.HasStarted())

		// Hub actually completed the suspend (or operator suspended a-2), then operator resumes WITHOUT --drain.
		cf.hub.agents[applyLegacyID][1]["phase"] = "suspended"
		rep, err := cf.applyCWith(false, false)
		require.NoError(t, err)
		assert.Equal(t, JournalAwaitingStop, rep.State)
		assert.False(t, cf.journal().HasStarted(), "reconciled drain must clear HasStarted before server stop")
		assert.Equal(t, StepDone, cf.journal().WakeList[1].Drain.State)

		// Pass 2 + Pass 3: both agents wake cleanly.
		cf.serverUp = false
		_, err = cf.applyCWith(false, false)
		require.NoError(t, err)
		assert.False(t, cf.journal().HasStarted(), "server start must not be blocked")
		cf.serverUp = true
		cf.online = true
		_, err = cf.applyCWith(false, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"a-1", "a-2"}, cf.hub.started)
	})

	t.Run("interrupted drain where agent was stopped/deleted settles to skipped on --drain (running=0 and running>0)", func(t *testing.T) {
		for _, withAnotherRunning := range []bool{false, true} {
			name := "running=0"
			if withAnotherRunning {
				name = "running>0"
			}
			t.Run(name, func(t *testing.T) {
				cf := newColocatedFixture(t)
				cf.env.SeedOwnership = func(brokerID, projectID, agentID, slug string) error { return nil }
				cf.env.CleanupAdoptedContainers = func(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, adoptedAgentIDs map[string]bool) error {
					return nil
				}
				cf.hub.agents[applyLegacyID] = []map[string]any{
					{"id": "a-1", "name": "one", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
					{"id": "a-2", "name": "two", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
				}
				cf.hub.failNext["POST /api/v1/agents/a-2/suspend"] = http.StatusInternalServerError
				_, err := cf.applyCWith(true, false)
				require.Error(t, err)

				// a-2 is now stopped (or deleted); optionally add a-3 still running.
				cf.hub.agents[applyLegacyID][1]["phase"] = "stopped"
				if withAnotherRunning {
					cf.hub.agents[applyLegacyID] = append(cf.hub.agents[applyLegacyID], map[string]any{
						"id": "a-3", "name": "three", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"},
					})
				}
				suspendedBefore := len(cf.hub.suspended)
				rep, err := cf.applyCWith(true, false)
				require.NoError(t, err)
				assert.Equal(t, JournalAwaitingStop, rep.State)
				assert.False(t, cf.journal().HasStarted())
				assert.Equal(t, WakeOutcomeSkipped, cf.journal().WakeList[1].Outcome)
				assert.Equal(t, StepDone, cf.journal().WakeList[1].Drain.State)
				assert.Equal(t, StepDone, cf.journal().WakeList[1].Wake.State)
				if withAnotherRunning {
					assert.Equal(t, []string{"a-3"}, cf.hub.suspended[suspendedBefore:])
				} else {
					assert.Len(t, cf.hub.suspended, suspendedBefore, "must not call /suspend on stopped a-2")
				}
			})
		}
	})

	t.Run("policy-refused agent (409) later manually suspended is NOT woken", func(t *testing.T) {
		cf := newColocatedFixture(t)
		cf.env.SeedOwnership = func(brokerID, projectID, agentID, slug string) error { return nil }
		cf.env.CleanupAdoptedContainers = func(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, adoptedAgentIDs map[string]bool) error {
			return nil
		}
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-1", "name": "one", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
			{"id": "a-2", "name": "pinned", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		}
		cf.hub.enforceNeverSuspend["a-2"] = true
		_, err := cf.applyCWith(true, false)
		require.Error(t, err)
		assert.Equal(t, StepDone, cf.journal().WakeList[0].Drain.State)
		assert.Equal(t, StepPending, cf.journal().WakeList[1].Drain.State)

		// Operator manually suspends a-2 and resumes without --drain.
		cf.hub.agents[applyLegacyID][1]["phase"] = "suspended"
		_, err = cf.applyCWith(false, false)
		require.NoError(t, err)
		assert.Equal(t, WakeOutcomeSkipped, cf.journal().WakeList[1].Outcome)

		// Pass 2 + Pass 3: only a-1 is woken; manually suspended a-2 stays suspended.
		cf.serverUp = false
		_, err = cf.applyCWith(false, false)
		require.NoError(t, err)
		cf.serverUp = true
		cf.online = true
		_, err = cf.applyCWith(false, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"a-1"}, cf.hub.started, "must not wake policy-refused agent that operator suspended manually")
	})
}

func TestWake_ChokePointValidation(t *testing.T) {
	t.Run("missing target instance in journal refuses WakeTargetInvalid even alongside valid item", func(t *testing.T) {
		af := newApplyFixture(t)
		j, err := NewJournal("d", applyLegacyID, testNow)
		require.NoError(t, err)
		j.State = JournalApplied
		j.Register = []RegisterItem{{Key: "docker", Name: "build-host-docker", BrokerID: applyInstanceID, ItemStatus: ItemStatus{State: StepDone}}}
		j.WakeList = []WakeListItem{
			{AgentID: "a-valid", Name: "valid", ProjectID: "p-1", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
			{AgentID: "a-1", Name: "alpha", ProjectID: "p-1", TargetInstanceKey: "bogus-key", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
		}
		require.NoError(t, SaveJournal(af.g, j, testNow))

		rep, err := Wake(context.Background(), af.env)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseWakeTargetInvalid, rep.Refusal.Code)
		assert.Equal(t, []string{"bogus-key"}, rep.Refusal.Keys)
		assert.Empty(t, af.hub.started)
	})

	t.Run("un-drained WakeList item (Drain=pending) is ignored by Wake choke point", func(t *testing.T) {
		af := newApplyFixture(t)
		af.hub.instance = map[string]any{"id": applyInstanceID, "name": "build-host-docker", "status": "online"}
		af.hub.agents[applyInstanceID] = []map[string]any{
			{"id": "a-undrained", "name": "undrained", "projectId": "p-1", "project": "web", "runtimeBrokerId": applyInstanceID, "phase": "suspended"},
		}
		j, err := NewJournal("d", applyLegacyID, testNow)
		require.NoError(t, err)
		j.State = JournalApplied
		j.Register = []RegisterItem{{Key: "docker", Name: "build-host-docker", BrokerID: applyInstanceID, ItemStatus: ItemStatus{State: StepDone}}}
		j.WakeList = []WakeListItem{
			{AgentID: "a-undrained", Name: "undrained", ProjectID: "p-1", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepPending}, Wake: ItemStatus{State: StepPending}},
		}
		require.NoError(t, SaveJournal(af.g, j, testNow))

		rep, err := Wake(context.Background(), af.env)
		require.NoError(t, err)
		assert.Contains(t, rep.Notes, NoteWakeDone)
		assert.Empty(t, af.hub.started, "Wake must never start an agent whose Drain.State != StepDone")
	})

	t.Run("broker binding mismatch refuses WakeBindingMismatch without starting", func(t *testing.T) {
		af := newApplyFixture(t)
		af.hub.instance = map[string]any{"id": applyInstanceID, "name": "build-host-docker", "status": "online"}
		af.hub.agents["b-other"] = []map[string]any{
			{"id": "a-1", "name": "alpha", "projectId": "p-1", "project": "web", "runtimeBrokerId": "b-other", "phase": "suspended"},
		}
		j, err := NewJournal("d", applyLegacyID, testNow)
		require.NoError(t, err)
		j.State = JournalApplied
		j.Register = []RegisterItem{{Key: "docker", Name: "build-host-docker", BrokerID: applyInstanceID, ItemStatus: ItemStatus{State: StepDone}}}
		j.WakeList = []WakeListItem{
			{AgentID: "a-1", Name: "alpha", ProjectID: "p-1", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
		}
		require.NoError(t, SaveJournal(af.g, j, testNow))

		rep, err := Wake(context.Background(), af.env)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseWakeBindingMismatch, rep.Refusal.Code)
		assert.Empty(t, af.hub.started)
	})

	t.Run("project binding mismatch refuses WakeBindingMismatch without starting", func(t *testing.T) {
		af := newApplyFixture(t)
		af.hub.instance = map[string]any{"id": applyInstanceID, "name": "build-host-docker", "status": "online"}
		af.hub.agents[applyInstanceID] = []map[string]any{
			{"id": "a-1", "name": "alpha", "projectId": "p-other", "project": "other", "runtimeBrokerId": applyInstanceID, "phase": "suspended"},
		}
		j, err := NewJournal("d", applyLegacyID, testNow)
		require.NoError(t, err)
		j.State = JournalApplied
		j.Register = []RegisterItem{{Key: "docker", Name: "build-host-docker", BrokerID: applyInstanceID, ItemStatus: ItemStatus{State: StepDone}}}
		j.WakeList = []WakeListItem{
			{AgentID: "a-1", Name: "alpha", ProjectID: "p-1", TargetInstanceKey: "docker", Drain: ItemStatus{State: StepDone}, Wake: ItemStatus{State: StepPending}},
		}
		require.NoError(t, SaveJournal(af.g, j, testNow))

		rep, err := Wake(context.Background(), af.env)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseWakeBindingMismatch, rep.Refusal.Code)
		assert.Empty(t, af.hub.started)
	})
}

func TestColocatedApply_Pass3PartialWakeFailureRetryAfterCredentialsDone(t *testing.T) {
	cf := newColocatedFixture(t)
	cf.env.SeedOwnership = func(brokerID, projectID, agentID, slug string) error { return nil }
	cf.env.CleanupAdoptedContainers = func(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, adoptedAgentIDs map[string]bool) error {
		return nil
	}
	cf.hub.agents[applyLegacyID] = []map[string]any{
		{"id": "a-1", "name": "one", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		{"id": "a-2", "name": "two", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
	}
	_, err := cf.applyCWith(true, false)
	require.NoError(t, err)
	cf.serverUp = false
	_, err = cf.applyCWith(false, false)
	require.NoError(t, err)

	// Pass 3 first attempt: credentials cleanup completes, a-1 wakes, a-2 fails 500.
	cf.serverUp = true
	cf.online = true
	cf.hub.failNext["POST /api/v1/agents/a-2/start"] = http.StatusInternalServerError
	rep, err := cf.applyCWith(false, false)
	require.Error(t, err)
	require.NotNil(t, rep.Refusal)
	assert.Equal(t, RefuseWakeFailed, rep.Refusal.Code)
	assert.Empty(t, credentialsCleanupPending(cf.journal()), "credentials cleanup already finished")
	assert.Len(t, wakeListPending(cf.journal()), 1, "a-2 still pending wake")

	// NextColocatedApplyPhase MUST still return ColocatedCleanup (not ColocatedDone).
	phase, ref := NextColocatedApplyPhase(cf.journal(), true)
	require.Nil(t, ref)
	assert.Equal(t, ColocatedCleanup, phase)

	// Pass 3 retry: resumes a-2 only and reaches ColocatedDone.
	rep, err = cf.applyCWith(false, false)
	require.NoError(t, err)
	assert.Contains(t, rep.Notes, NoteColocatedDone)
	assert.Contains(t, rep.Notes, NoteWakeDone)
	assert.Equal(t, []string{"a-1", "a-2"}, cf.hub.started)
	phase, ref = NextColocatedApplyPhase(cf.journal(), true)
	require.Nil(t, ref)
	assert.Equal(t, ColocatedDone, phase)
}
