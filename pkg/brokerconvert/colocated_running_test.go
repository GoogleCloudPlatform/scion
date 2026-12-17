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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestCheckColocatedPlanRunningAgents(t *testing.T) {
	t.Run("refuses running agents on colocated host", func(t *testing.T) {
		p := &Plan{
			SchemaVersion: SchemaVersion,
			HostMode:      HostModeColocated,
			ProfileMap:    []ProfileMapping{{Profile: "build", Instance: "docker"}},
			Agents: &AgentsSection{
				Items: []AgentEntry{
					{ID: "a-exec", Name: "instance-investigator", Project: "ops", Phase: "running"},
				},
			},
			Projects: &ProjectsSection{},
		}
		p.summarize()

		ref := CheckColocatedPlanRunningAgents(p)
		require.NotNil(t, ref)
		assert.Equal(t, RefuseColocatedRunningAgents, ref.Code)
		assert.Equal(t, ExitBlocked, p.ExitCode())
		assert.Contains(t, ref.Error(), "instance-investigator")
		assert.Contains(t, ref.Error(), "outside this Hub's agents")

		var human bytes.Buffer
		require.NoError(t, WriteHuman(&human, p, HumanOptions{}))
		assert.Contains(t, human.String(), "Refused:")
		assert.Contains(t, human.String(), "instance-investigator")

		var js bytes.Buffer
		require.NoError(t, WriteJSON(&js, p))
		var doc struct {
			Refusal *Refusal `json:"refusal"`
		}
		require.NoError(t, json.Unmarshal(js.Bytes(), &doc))
		require.NotNil(t, doc.Refusal)
		assert.Equal(t, RefuseColocatedRunningAgents, doc.Refusal.Code)
		require.Len(t, doc.Refusal.Agents, 1)
		assert.Equal(t, "instance-investigator", doc.Refusal.Agents[0].Name)
	})

	t.Run("no refusal when nothing is running", func(t *testing.T) {
		p := &Plan{
			SchemaVersion: SchemaVersion,
			HostMode:      HostModeColocated,
			ProfileMap:    []ProfileMapping{{Profile: "build", Instance: "docker"}},
			Agents: &AgentsSection{
				Items:         []AgentEntry{},
				Adoptable:     []AgentEntry{{ID: "a-sus", Name: "sleeper", Project: "ops", Phase: "suspended"}},
				TerminalCount: 2,
			},
			Projects: &ProjectsSection{},
		}
		p.summarize()

		assert.Nil(t, CheckColocatedPlanRunningAgents(p))
		assert.Nil(t, p.Refusal)
		assert.Equal(t, ExitClean, p.ExitCode())
	})

	t.Run("does not trigger on remote host mode", func(t *testing.T) {
		p := &Plan{
			SchemaVersion: SchemaVersion,
			HostMode:      HostModeRemote,
			ProfileMap:    []ProfileMapping{{Profile: "build", Instance: "docker"}},
			Agents: &AgentsSection{
				Items: []AgentEntry{{ID: "a-1", Name: "worker", Project: "ops", Phase: "running"}},
			},
			Projects: &ProjectsSection{},
		}
		p.summarize()

		assert.Nil(t, CheckColocatedPlanRunningAgents(p))
		assert.Equal(t, ExitClean, p.ExitCode())
	})
}

func TestColocatedApply_RefusesRunningAgentsUpFront(t *testing.T) {
	t.Run("Pass 1 refuses running agent without creating journal", func(t *testing.T) {
		cf := newColocatedFixture(t)
		before := settingsBytes(t, cf.g)
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-exec", "name": "instance-investigator", "slug": "instance-investigator", "projectId": "p-1", "project": "ops", "phase": "running"},
		}

		rep, err := cf.applyC()
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseColocatedRunningAgents, rep.Refusal.Code)
		assert.Contains(t, err.Error(), "instance-investigator")
		assert.Contains(t, err.Error(), "outside this Hub's agents")
		assert.Equal(t, before, settingsBytes(t, cf.g))
		j, lerr := LoadJournal(cf.g)
		require.NoError(t, lerr)
		assert.Nil(t, j, "must not create journal when running agents refuse Pass 1")
	})

	t.Run("Pass 1 with --drain refuses when caller agent itself is running on legacy broker", func(t *testing.T) {
		cf := newColocatedFixture(t)
		cf.hub.agents[applyLegacyID] = []map[string]any{
			{"id": "a-exec", "name": "instance-investigator", "slug": "instance-investigator", "projectId": "p-1", "project": "ops", "phase": "running", "appliedConfig": map[string]any{"profile": "build"}},
		}
		_, in := cf.plan()
		in.Drain = true
		in.CallerAgentRefs = []string{"instance-investigator"}

		rep, err := ApplyColocated(context.Background(), cf.env, cf.ce(), in)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseColocatedRunningAgents, rep.Refusal.Code)
		assert.Contains(t, err.Error(), "instance-investigator")
		assert.Empty(t, cf.hub.suspended, "must not suspend the executor agent")
		j, lerr := LoadJournal(cf.g)
		require.NoError(t, lerr)
		assert.Nil(t, j)
	})

	t.Run("Pass 2 refuses when a running legacy container remains on local runtime", func(t *testing.T) {
		cf := newColocatedFixture(t)
		before := settingsBytes(t, cf.g)
		cf.toStopped()
		cf.q7 = Q7Input{
			Topology:        TopologySingleExternal,
			EndpointAnswers: func() (bool, error) { return false, nil },
		}
		cf.flag = true
		ce := cf.ce()
		ce.RunningLegacyContainers = func(context.Context, []config.V1RuntimeBrokerInstanceConfig) ([]AgentEntry, error) {
			return []AgentEntry{{ID: "a-exec", Name: "instance-investigator", ProjectID: "p-1", Phase: "running"}}, nil
		}

		_, in := cf.plan()
		in.LocalPlan = true
		rep, err := ApplyColocated(context.Background(), cf.env, ce, in)
		require.Error(t, err)
		require.NotNil(t, rep.Refusal)
		assert.Equal(t, RefuseColocatedRunningAgents, rep.Refusal.Code)
		assert.Contains(t, err.Error(), "instance-investigator")
		assert.Equal(t, before, settingsBytes(t, cf.g), "Pass 2 must not write settings while a legacy container is running")
		assert.Equal(t, JournalAwaitingStop, cf.journal().State)
	})

	t.Run("no refusal when nothing is running", func(t *testing.T) {
		cf := newColocatedFixture(t)
		ce := cf.ce()
		ce.RunningLegacyContainers = func(context.Context, []config.V1RuntimeBrokerInstanceConfig) ([]AgentEntry, error) {
			return nil, nil
		}
		_, in := cf.plan()
		rep, err := ApplyColocated(context.Background(), cf.env, ce, in)
		require.NoError(t, err)
		assert.Equal(t, JournalAwaitingStop, rep.State)
	})
}

func TestListRunningLegacyContainers(t *testing.T) {
	rt := &fakeAdoptRuntime{
		name: "docker",
		objects: []api.AgentInfo{
			{
				ID:              "a-exec",
				Name:            "instance-investigator",
				ContainerID:     "cid-exec",
				ContainerStatus: "Up 12 minutes",
				Phase:           "running",
				Labels: map[string]string{
					"scion.agent":      "true",
					api.LabelAgentID:   "a-exec",
					"scion.project_id": "p-1",
				},
			},
			{
				ID:              "a-exited",
				Name:            "done-agent",
				ContainerID:     "cid-exited",
				ContainerStatus: "Exited (0) 3 minutes ago",
				Phase:           "stopped",
				Labels: map[string]string{
					"scion.agent":    "true",
					api.LabelAgentID: "a-exited",
				},
			},
			{
				ID:              "a-flat",
				Name:            "flat-agent",
				ContainerID:     "cid-flat",
				ContainerStatus: "Up 2 minutes",
				Phase:           "running",
				Labels: map[string]string{
					"scion.agent":            "true",
					api.LabelAgentID:         "a-flat",
					api.LabelRuntimeBrokerID: "flat-broker-1",
				},
			},
		},
	}

	running, err := ListRunningLegacyContainers(context.Background(), rt)
	require.NoError(t, err)
	require.Len(t, running, 1)
	assert.Equal(t, "a-exec", running[0].ID)
	assert.Equal(t, "instance-investigator", running[0].Name)
	assert.Equal(t, "p-1", running[0].ProjectID)
	assert.Equal(t, "running", running[0].Phase)
}
