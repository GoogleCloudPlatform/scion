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
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

type fakeAdoptRuntime struct {
	scionrt.Runtime
	name    string
	objects []api.AgentInfo
	deleted []scionrt.RunRef
}

func (f *fakeAdoptRuntime) Name() string { return f.name }

func (f *fakeAdoptRuntime) List(_ context.Context, _ map[string]string) ([]api.AgentInfo, error) {
	return append([]api.AgentInfo(nil), f.objects...), nil
}

func (f *fakeAdoptRuntime) Delete(_ context.Context, ref scionrt.RunRef) error {
	f.deleted = append(f.deleted, ref)
	return nil
}

type fakeSuspenderRuntime struct {
	fakeAdoptRuntime
}

var _ scionrt.Suspender = (*fakeSuspenderRuntime)(nil)

func (f *fakeSuspenderRuntime) SuspendSupported() bool                            { return true }
func (f *fakeSuspenderRuntime) Suspend(_ context.Context, _ scionrt.RunRef) error { return nil }
func (f *fakeSuspenderRuntime) Resume(_ context.Context, _ scionrt.RunRef) error  { return nil }

func TestPlan_SeparatesBlockingAndAdoptableSuspendedAgents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runtime-brokers/b-legacy":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       "b-legacy",
				"name":     "build-host",
				"profiles": []map[string]any{{"name": "build", "type": "docker"}},
			})
		case "/api/v1/runtime-brokers/b-legacy/settings":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"brokerId":  "b-legacy",
				"settings":  map[string]any{"maxAgents": 0},
				"effective": map[string]any{"maxAgents": map[string]any{"value": 0, "source": "broker", "inherited": map[string]any{"value": 25, "source": "default"}}},
			})
		case "/api/v1/runtime-brokers/b-legacy/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{"projects": []any{}})
		case "/api/v1/agents":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents": []map[string]any{
					{"id": "a-run", "name": "runner", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
					{"id": "a-sus", "name": "sleeper", "slug": "sleeper", "projectId": "p-1", "project": "web", "phase": "suspended", "appliedConfig": map[string]any{"profile": "build"}},
					{"id": "a-stop", "name": "done", "projectId": "p-1", "project": "web", "phase": "stopped"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	vs := &config.VersionedSettings{
		SchemaVersion: "1",
		Runtimes:      map[string]config.V1RuntimeConfig{"dock": {Type: "docker"}},
		Profiles:      map[string]config.V1ProfileConfig{"build": {Runtime: "dock"}},
	}
	p, err := BuildLocal(Input{Settings: vs})
	require.NoError(t, err)
	require.NoError(t, CollectHub(context.Background(), c, "b-legacy", p))

	require.NotNil(t, p.Agents)
	assert.Len(t, p.Agents.Items, 1)
	assert.Equal(t, "a-run", p.Agents.Items[0].ID)
	assert.Len(t, p.Agents.Adoptable, 1)
	assert.Equal(t, "a-sus", p.Agents.Adoptable[0].ID)
	assert.Equal(t, "docker", p.Agents.Adoptable[0].Instance)
	assert.Equal(t, 1, p.Agents.TerminalCount)
	assert.Equal(t, 1, p.Summary.Agents)
	assert.Equal(t, 1, p.Summary.AdoptableAgents)

	var buf bytes.Buffer
	require.NoError(t, WriteHuman(&buf, p, HumanOptions{}))
	out := buf.String()
	assert.Contains(t, out, "Adoptable (suspended")
	assert.Contains(t, out, "a-sus")
	assert.Contains(t, out, "build -> docker")
}

func TestCleanupAdoptedExitedContainers(t *testing.T) {
	t.Run("removes only strictly matched exited adopted containers; leaves unknown/unlabeled and flat-labeled untouched", func(t *testing.T) {
		rt := &fakeAdoptRuntime{
			name: "docker",
			objects: []api.AgentInfo{
				{
					ID:              "a-adopted",
					ContainerID:     "cid-adopted-exited",
					RunID:           "run-old",
					ContainerStatus: "Exited (0) 2 hours ago",
					Phase:           "stopped",
					Labels: map[string]string{
						"scion.agent":    "true",
						api.LabelAgentID: "a-adopted",
					},
				},
				{
					ID:              "a-unknown",
					ContainerID:     "cid-unknown-unlabeled",
					ContainerStatus: "Exited (0) 1 hour ago",
					Phase:           "stopped",
					Labels: map[string]string{
						"scion.agent":    "true",
						api.LabelAgentID: "a-unknown",
					},
				},
				{
					ID:              "a-adopted",
					ContainerID:     "cid-already-flat",
					ContainerStatus: "Exited (0) 10 minutes ago",
					Phase:           "stopped",
					Labels: map[string]string{
						"scion.agent":            "true",
						api.LabelAgentID:         "a-adopted",
						api.LabelRuntimeBrokerID: "b-flat-1",
					},
				},
			},
		}
		err := CleanupAdoptedExitedContainers(context.Background(), rt, map[string]bool{"a-adopted": true})
		require.NoError(t, err)
		require.Len(t, rt.deleted, 1)
		assert.Equal(t, scionrt.RunRef{ID: "cid-adopted-exited", RunID: "run-old"}, rt.deleted[0])
	})

	t.Run("refuses if an adopted agent still has a running container without deleting anything", func(t *testing.T) {
		rt := &fakeAdoptRuntime{
			name: "docker",
			objects: []api.AgentInfo{
				{
					ID:              "a-1",
					ContainerID:     "cid-exited",
					ContainerStatus: "Exited (0) 5 minutes ago",
					Phase:           "stopped",
					Labels:          map[string]string{"scion.agent": "true", api.LabelAgentID: "a-1"},
				},
				{
					ID:              "a-2",
					ContainerID:     "cid-running",
					ContainerStatus: "Up 3 minutes",
					Phase:           "running",
					Labels:          map[string]string{"scion.agent": "true", api.LabelAgentID: "a-2"},
				},
			},
		}
		err := CleanupAdoptedExitedContainers(context.Background(), rt, map[string]bool{"a-1": true, "a-2": true})
		assert.ErrorIs(t, err, ErrAdoptedContainerRunning)
		assert.Empty(t, rt.deleted)
	})

	t.Run("refuses native runtime.Suspender", func(t *testing.T) {
		rt := &fakeSuspenderRuntime{fakeAdoptRuntime: fakeAdoptRuntime{name: "docker"}}
		err := CleanupAdoptedExitedContainers(context.Background(), rt, map[string]bool{"a-1": true})
		assert.ErrorIs(t, err, ErrAdoptionUnsupported)
	})

	t.Run("refuses non-docker/podman runtime", func(t *testing.T) {
		rt := &fakeAdoptRuntime{name: "kubernetes"}
		err := CleanupAdoptedExitedContainers(context.Background(), rt, map[string]bool{"a-1": true})
		assert.ErrorIs(t, err, ErrAdoptionUnsupported)
	})
}

func TestApplyAndRollback_WithAdoptedSuspendedAgents(t *testing.T) {
	f := newApplyFixture(t)
	h, env := f.hub, f.env
	h.agents[applyLegacyID] = []map[string]any{
		{"id": "a-sus-1", "name": "sleeper-1", "slug": "sleeper-1", "projectId": "p-1", "project": "web", "phase": "suspended", "appliedConfig": map[string]any{"profile": "build"}},
	}
	_, in := f.plan()

	type fakeOwnRec struct {
		slug string
		runs int
	}
	ownRecords := map[string]*fakeOwnRec{}
	fakeRT := &fakeAdoptRuntime{
		name: "docker",
		objects: []api.AgentInfo{
			{
				ID:              "a-sus-1",
				ContainerID:     "cid-sus-1",
				ContainerStatus: "Exited (0) 1 hour ago",
				Phase:           "stopped",
				Labels:          map[string]string{"scion.agent": "true", api.LabelAgentID: "a-sus-1"},
			},
		},
	}

	env.SeedOwnership = func(brokerID, projectID, agentID, slug string) error {
		assert.Equal(t, applyInstanceID, brokerID)
		ownRecords[projectID+"/"+agentID] = &fakeOwnRec{slug: slug}
		return nil
	}
	env.CheckAdoptedNotResumed = func(brokerID, projectID, agentID string) (bool, error) {
		rec, ok := ownRecords[projectID+"/"+agentID]
		if !ok {
			return false, nil
		}
		return rec.runs > 0, nil
	}
	env.RemoveAdoptedOwnership = func(brokerID, projectID, agentID string) error {
		delete(ownRecords, projectID+"/"+agentID)
		return nil
	}
	env.CleanupAdoptedContainers = func(ctx context.Context, _ config.V1RuntimeBrokerInstanceConfig, adopted map[string]bool) error {
		return CleanupAdoptedExitedContainers(ctx, fakeRT, adopted)
	}

	// Simulate crash on Hub CAS repin first to test journal crash-resume idempotency.
	h.failNext["POST /api/v1/runtime-brokers/"+applyLegacyID+"/conversion-adoption/apply"] = http.StatusInternalServerError
	rep, err := Apply(context.Background(), env, in)
	require.Error(t, err)
	require.NotNil(t, rep.Refusal)
	assert.Equal(t, RefuseHubRequest, rep.Refusal.Code)

	j, err := LoadJournal(env.GlobalDir)
	require.NoError(t, err)
	require.Len(t, j.AdoptedAgents, 1)
	assert.Equal(t, StepDone, j.AdoptedAgents[0].OwnershipSeeded.State)
	assert.Equal(t, StepDone, j.AdoptedAgents[0].ContainerCleaned.State)
	assert.Equal(t, StepStarted, j.AdoptedAgents[0].HubRepinned.State)
	assert.True(t, j.HasStarted())
	assert.Len(t, fakeRT.deleted, 1)

	// Re-run Apply: resumes cleanly without re-cleaning containers, finishes Hub repin.
	rep, err = Apply(context.Background(), env, in)
	require.NoError(t, err)
	assert.Equal(t, JournalApplied, rep.State)
	assert.Len(t, fakeRT.deleted, 1, "container cleanup must not re-run once done")
	assert.Empty(t, h.agents[applyLegacyID])
	assert.Len(t, h.agents[applyInstanceID], 1)

	// Verify OwnershipStore record is active and has 0 runs.
	rec, ok := ownRecords["p-1/a-sus-1"]
	require.True(t, ok)
	assert.Equal(t, "sleeper-1", rec.slug)
	assert.Zero(t, rec.runs)

	// Rollback succeeds while adopted agent is still suspended with 0 runs.
	rbRep, err := Rollback(context.Background(), env)
	require.NoError(t, err)
	assert.Equal(t, JournalRolledBack, rbRep.State)
	assert.Len(t, h.agents[applyLegacyID], 1, "adopted agent must be reverted to legacy broker on Hub")
	assert.Empty(t, h.agents[applyInstanceID])
	_, ok = ownRecords["p-1/a-sus-1"]
	assert.False(t, ok, "seeded ownership record must be removed on rollback")
}

func TestRollback_RefusesIfAdoptedAgentHasRecordedRuns(t *testing.T) {
	f := newApplyFixture(t)
	h, env := f.hub, f.env
	h.agents[applyLegacyID] = []map[string]any{
		{"id": "a-sus-1", "name": "sleeper-1", "slug": "sleeper-1", "projectId": "p-1", "project": "web", "phase": "suspended", "appliedConfig": map[string]any{"profile": "build"}},
	}
	_, in := f.plan()

	runs := map[string]int{}
	env.SeedOwnership = func(_, projectID, agentID, _ string) error {
		runs[projectID+"/"+agentID] = 0
		return nil
	}
	env.CheckAdoptedNotResumed = func(_, projectID, agentID string) (bool, error) {
		return runs[projectID+"/"+agentID] > 0, nil
	}
	env.RemoveAdoptedOwnership = func(_, projectID, agentID string) error {
		delete(runs, projectID+"/"+agentID)
		return nil
	}
	env.CleanupAdoptedContainers = func(_ context.Context, _ config.V1RuntimeBrokerInstanceConfig, _ map[string]bool) error {
		return nil
	}

	_, err := Apply(context.Background(), env, in)
	require.NoError(t, err)

	// Simulate the adopted agent resuming on the flat instance (records a Run).
	runs["p-1/a-sus-1"] = 1

	rbRep, err := Rollback(context.Background(), env)
	require.Error(t, err)
	require.NotNil(t, rbRep.Refusal)
	assert.Equal(t, RefuseAdoptedAgentResumed, rbRep.Refusal.Code)
	assert.Len(t, h.agents[applyInstanceID], 1, "agent must remain on flat broker when rollback is refused")
}

func TestColocatedApply_WithAdoptedSuspendedAgents(t *testing.T) {
	f := newApplyFixture(t)
	h, env := f.hub, f.env
	h.agents[applyLegacyID] = []map[string]any{
		{"id": "a-sus-1", "name": "sleeper-1", "slug": "sleeper-1", "projectId": "p-1", "project": "web", "phase": "suspended", "appliedConfig": map[string]any{"profile": "build"}},
	}
	_, in := f.plan()

	seeded := map[string]bool{}
	cleaned := false
	env.SeedOwnership = func(_, projectID, agentID, _ string) error {
		seeded[projectID+"/"+agentID] = true
		return nil
	}
	env.CleanupAdoptedContainers = func(_ context.Context, _ config.V1RuntimeBrokerInstanceConfig, adopted map[string]bool) error {
		assert.True(t, adopted["a-sus-1"])
		cleaned = true
		return nil
	}

	serverUp := true
	ce := &ColocatedEnv{
		ServerUp: func(context.Context) bool { return serverUp },
		Q7: func(_ context.Context, _ *Journal) Q7Input {
			return Q7Input{
				Topology: TopologySingleSQLite,
				LegacyStore: func() (LegacyStoreFacts, error) {
					return LegacyStoreFacts{RowPresent: true, Agents: nil}, nil
				},
			}
		},
	}

	// Phase 1: ColocatedRunning (Hub is up) -> repins suspended agent on Hub.
	rep, err := ApplyColocated(context.Background(), env, ce, in)
	require.NoError(t, err)
	assert.Equal(t, JournalAwaitingStop, rep.State)
	assert.Empty(t, h.agents[applyLegacyID])
	assert.Len(t, h.agents[applyInstanceID], 1)
	assert.False(t, cleaned, "local container cleanup must wait until server is stopped")

	// Phase 2: ColocatedStopped (server is stopped) -> seeds OwnershipStore & cleans containers.
	serverUp = false
	after := env.now().Add(time.Minute)
	env.Now = func() time.Time { return after }
	rep, err = ApplyColocated(context.Background(), env, ce, in)
	require.NoError(t, err)
	assert.Equal(t, JournalApplied, rep.State)
	assert.True(t, cleaned)
	assert.True(t, seeded["p-1/a-sus-1"])
}

func TestColocatedApply_PostAdoptionDrainedStrictRefusesRemainingSuspended(t *testing.T) {
	f := newApplyFixture(t)
	h, env := f.hub, f.env
	h.agents[applyLegacyID] = []map[string]any{
		{"id": "a-sus-1", "name": "sleeper-1", "slug": "sleeper-1", "projectId": "p-1", "project": "web", "phase": "suspended", "appliedConfig": map[string]any{"profile": "build"}},
	}
	_, in := f.plan()

	// Inject a newly suspended agent on legacyID right after applyAdoptHub runs
	// (simulating an agent suspended mid-window or missed by initial collection).
	origHandler := h.Config.Handler
	h.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHandler.ServeHTTP(w, r)
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/runtime-brokers/"+applyLegacyID+"/conversion-adoption/apply" {
			h.mu.Lock()
			h.agents[applyLegacyID] = append(h.agents[applyLegacyID], map[string]any{
				"id": "a-sus-late", "name": "explorer", "slug": "explorer",
				"projectId": "p-global", "project": "global", "phase": "suspended",
				"appliedConfig": map[string]any{"profile": "build"},
			})
			h.mu.Unlock()
		}
	})

	ce := &ColocatedEnv{
		ServerUp: func(context.Context) bool { return true },
	}
	rep, err := ApplyColocated(context.Background(), env, ce, in)
	require.Error(t, err)
	require.NotNil(t, rep.Refusal)
	assert.Equal(t, RefuseNotDrained, rep.Refusal.Code)
	require.Len(t, rep.Refusal.Agents, 1)
	assert.Equal(t, "a-sus-late", rep.Refusal.Agents[0].ID)
	assert.Equal(t, "explorer", rep.Refusal.Agents[0].Name)
	assert.Equal(t, "global", rep.Refusal.Agents[0].Project)
	assert.Equal(t, "suspended", rep.Refusal.Agents[0].Phase)

	j, err := LoadJournal(env.GlobalDir)
	require.NoError(t, err)
	assert.Equal(t, JournalApplying, j.State, "journal must not advance to awaiting-stop when a suspended agent remains on legacy")
}

func TestApply_PostAdoptionDrainedStrictRefusesRemainingSuspended(t *testing.T) {
	t.Run("before step 3", func(t *testing.T) {
		f := newApplyFixture(t)
		f.env.WriteInstances = func(i []config.V1RuntimeBrokerInstanceConfig) error {
			if err := config.WriteRuntimeBrokerInstances(f.g, i); err != nil {
				return err
			}
			f.hub.mu.Lock()
			f.hub.agents[applyLegacyID] = []map[string]any{
				{"id": "a-sus-mid", "name": "late-sleeper", "slug": "late-sleeper", "projectId": "p-global", "project": "global", "phase": "suspended"},
			}
			f.hub.mu.Unlock()
			return nil
		}
		rep, err := f.apply()
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseNotDrained, rep.Refusal.Code)
		require.Len(t, rep.Refusal.Agents, 1)
		assert.Equal(t, "a-sus-mid", rep.Refusal.Agents[0].ID)
		assert.Equal(t, "suspended", rep.Refusal.Agents[0].Phase)
		assert.NotContains(t, f.hub.projects["p-1"].providers, applyInstanceID, "step 3 must not run")
	})

	t.Run("before switch", func(t *testing.T) {
		f := newApplyFixture(t)
		origHandler := f.hub.Config.Handler
		f.hub.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origHandler.ServeHTTP(w, r)
			if r.Method == http.MethodPatch && r.URL.Path == "/api/v1/projects/p-1" {
				f.hub.mu.Lock()
				f.hub.agents[applyLegacyID] = []map[string]any{
					{"id": "a-sus-post3", "name": "post-step3-sleeper", "slug": "post-step3-sleeper", "projectId": "p-global", "project": "global", "phase": "suspended"},
				}
				f.hub.mu.Unlock()
			}
		})
		rep, err := f.apply()
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseNotDrained, rep.Refusal.Code)
		require.Len(t, rep.Refusal.Agents, 1)
		assert.Equal(t, "a-sus-post3", rep.Refusal.Agents[0].ID)
		assert.Equal(t, "suspended", rep.Refusal.Agents[0].Phase)

		j, err := LoadJournal(f.g)
		require.NoError(t, err)
		assert.Equal(t, JournalApplying, j.State, "journal must not mark applied when a suspended agent remains on legacy")
	})
}

func TestApplyAndColocated_ReportListsAdoptedAndSkippedAgentsByName(t *testing.T) {
	f := newApplyFixture(t)
	h, env := f.hub, f.env
	h.agents[applyLegacyID] = []map[string]any{
		{"id": "a-sus-web", "name": "sleeper-web", "slug": "sleeper-web", "projectId": "p-1", "project": "web", "phase": "suspended", "appliedConfig": map[string]any{"profile": "build"}},
		{"id": "a-sus-global", "name": "explorer", "slug": "explorer", "projectId": "p-global", "project": "global", "phase": "suspended", "appliedConfig": map[string]any{"profile": "build"}},
		{"id": "a-stop-web", "name": "done-web", "slug": "done-web", "projectId": "p-1", "project": "web", "phase": "stopped"},
		{"id": "a-err-global", "name": "crashed-global", "slug": "crashed-global", "projectId": "p-global", "project": "global", "phase": "error"},
	}
	_, in := f.plan()

	env.SeedOwnership = func(_, _, _, _ string) error { return nil }
	env.CleanupAdoptedContainers = func(_ context.Context, _ config.V1RuntimeBrokerInstanceConfig, _ map[string]bool) error {
		return nil
	}

	rep, err := Apply(context.Background(), env, in)
	require.NoError(t, err)
	assert.Equal(t, JournalApplied, rep.State)

	require.Len(t, rep.AdoptedAgents, 2)
	assert.Equal(t, "explorer", rep.AdoptedAgents[0].Name)
	assert.Equal(t, "global", rep.AdoptedAgents[0].Project)
	assert.Equal(t, "a-sus-global", rep.AdoptedAgents[0].AgentID)
	assert.Equal(t, "sleeper-web", rep.AdoptedAgents[1].Name)
	assert.Equal(t, "web", rep.AdoptedAgents[1].Project)
	assert.Equal(t, "a-sus-web", rep.AdoptedAgents[1].AgentID)

	require.Len(t, rep.SkippedAgents, 2)
	assert.Equal(t, "crashed-global", rep.SkippedAgents[0].Name)
	assert.Equal(t, "global", rep.SkippedAgents[0].Project)
	assert.Equal(t, "error", rep.SkippedAgents[0].Phase)
	assert.Equal(t, SkippedReasonTerminal, rep.SkippedAgents[0].Reason)
	assert.Equal(t, "done-web", rep.SkippedAgents[1].Name)
	assert.Equal(t, "web", rep.SkippedAgents[1].Project)
	assert.Equal(t, "stopped", rep.SkippedAgents[1].Phase)
	assert.Equal(t, SkippedReasonTerminal, rep.SkippedAgents[1].Reason)

	require.NotNil(t, rep.PlannedAdoptable)
	assert.Equal(t, 2, *rep.PlannedAdoptable)

	var human bytes.Buffer
	require.NoError(t, WriteReportHuman(&human, rep))
	hOut := human.String()
	assert.Contains(t, hOut, "Adopted suspended agents (2 of 2 planned):")
	assert.Contains(t, hOut, "explorer (a-sus-global, project global)")
	assert.Contains(t, hOut, "sleeper-web (a-sus-web, project web)")
	assert.Contains(t, hOut, "Skipped agents (2):")
	assert.Contains(t, hOut, "crashed-global (a-err-global, project global): phase=error, reason=terminal_phase")
	assert.Contains(t, hOut, "done-web (a-stop-web, project web): phase=stopped, reason=terminal_phase")
	assert.NotContains(t, hOut, plantedApplyEnv)

	var js bytes.Buffer
	require.NoError(t, WriteReportJSON(&js, rep))
	assert.NotContains(t, js.String(), plantedApplyEnv)
	var decoded Report
	require.NoError(t, json.Unmarshal(js.Bytes(), &decoded))
	require.NotNil(t, decoded.PlannedAdoptable)
	assert.Equal(t, 2, *decoded.PlannedAdoptable)
	require.Len(t, decoded.AdoptedAgents, 2)
	assert.Equal(t, "explorer", decoded.AdoptedAgents[0].Name)
	assert.Equal(t, "global", decoded.AdoptedAgents[0].Project)
	require.Len(t, decoded.SkippedAgents, 2)
	assert.Equal(t, "crashed-global", decoded.SkippedAgents[0].Name)
	assert.Equal(t, SkippedReasonTerminal, decoded.SkippedAgents[0].Reason)

	// Status also surfaces plannedAdoptable, adopted, and skipped agents from the journal.
	statusRep, err := Status(context.Background(), env)
	require.NoError(t, err)
	require.NotNil(t, statusRep.PlannedAdoptable)
	assert.Equal(t, 2, *statusRep.PlannedAdoptable)
	assert.Len(t, statusRep.AdoptedAgents, 2)
	assert.Len(t, statusRep.SkippedAgents, 2)

	// Refusal.Error() falls back to ProjectID when Project name is unset (SQLite Q7 path).
	ref := refuse(RefuseNotDrained)
	ref.Agents = []AgentEntry{{ID: "a-1", Name: "explorer", ProjectID: "proj-uuid-1", Phase: "suspended"}}
	assert.Contains(t, ref.Error(), "agent explorer (a-1) in project proj-uuid-1, phase suspended")
}

func TestWriteReportHuman_AdoptedAgainstPlanVariants(t *testing.T) {
	zero := 0
	four := 4

	t.Run("zero planned and zero adopted on apply", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, WriteReportHuman(&buf, &Report{
			Mode:             ModeApply,
			PlannedAdoptable: &zero,
		}))
		assert.Contains(t, buf.String(), "Adopted suspended agents (0 of 0 planned):\n  (none)\n")
	})

	t.Run("planned four but zero adopted surfaces discrepancy", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, WriteReportHuman(&buf, &Report{
			Mode:             ModeApply,
			PlannedAdoptable: &four,
		}))
		assert.Contains(t, buf.String(), "Adopted suspended agents (0 of 4 planned):\n  (none)\n")
	})

	t.Run("legacy journal without plannedAdoptable preserves count-only heading", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, WriteReportHuman(&buf, &Report{
			Mode: ModeApply,
			AdoptedAgents: []AdoptedAgentLine{{
				AgentID: "a-1", Name: "sleeper", Project: "web", TargetInstanceKey: "docker",
				OwnershipSeeded: StepDone, ContainerCleaned: StepDone, HubRepinned: StepDone,
			}},
		}))
		assert.Contains(t, buf.String(), "Adopted suspended agents (1):\n")
		assert.NotContains(t, buf.String(), "planned")
	})

	t.Run("rollback with zero planned omits adopted section", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, WriteReportHuman(&buf, &Report{
			Mode:             ModeRollback,
			PlannedAdoptable: &zero,
		}))
		assert.NotContains(t, buf.String(), "Adopted suspended agents")
	})
}
