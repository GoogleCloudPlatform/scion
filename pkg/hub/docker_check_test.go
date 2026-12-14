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

package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestDockerCheckCapabilities(t *testing.T) {
	for _, first := range []bool{true, false} {
		agents := make([]AgentWithCapabilities, 2)
		for i := range agents {
			agents[i].ResolvedHarness = "pi"
			agents[i].Agent.AppliedConfig = &store.AgentAppliedConfig{HarnessConfig: "pi", DockerCheck: (i == 0) == first}
		}
		setAgentListCapabilities(agents)
		for _, a := range agents {
			if (a.HarnessCapabilities.Resume.Support == api.SupportNo) != a.Agent.IsDockerCheck() {
				t.Fatal("single-use status crossed the list capability cache")
			}
		}
	}
}

func TestDockerCheckIdentity(t *testing.T) {
	hash := "sha256:" + strings.Repeat("a", 64)
	pin := "sha256:" + strings.Repeat("b", 64)
	id := strings.Repeat("c", 64)
	deadline := time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	agent := &store.Agent{ID: "agent", Slug: "probe", RunID: "run", RuntimeBrokerID: "broker", ProjectID: "project", Runtime: "docker", Phase: string(state.PhaseRunning), RunIntent: store.RunIntentRunning,
		AppliedConfig: &store.AgentAppliedConfig{DockerCheck: true, AgentRole: string(AgentRoleReadOnly), Profile: "checks", Image: pin, HarnessConfig: "check", HarnessConfigHash: hash}}
	req := &RemoteCreateAgentRequest{RunID: agent.RunID, Config: &RemoteAgentConfig{DockerCheck: true, AgentRole: string(AgentRoleReadOnly), Profile: "checks", Image: pin, HarnessConfig: "check", HarnessConfigHash: hash}}
	info := api.AgentInfo{ID: agent.ID, Slug: agent.Slug, RunID: agent.RunID, ProjectID: agent.ProjectID, ContainerID: id, Image: pin,
		Runtime: "docker", Phase: agent.Phase, Profile: "checks", Harness: "pi", HarnessConfig: "check", HarnessConfigContentHash: hash,
		HarnessConfigRevision: "distinct-local-revision", EffectiveMaxDuration: "1m", EffectiveRunDeadline: deadline, DockerCheck: true, ConfigResolved: true}
	// Exercise the actual broker response and Hub wire types, including the
	// difference between a normalized Hub content hash and a local revision.
	fromBroker := func(i api.AgentInfo) RemoteAgentInfo {
		b, err := json.Marshal(runtimebroker.AgentInfoToResponse(i))
		if err != nil {
			t.Fatal(err)
		}
		var r RemoteAgentInfo
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	accepts := func(r RemoteAgentInfo) bool { return matchesDockerCheck(agent, req, &RemoteAgentResponse{Agent: &r}) }
	r := fromBroker(info)
	if !accepts(r) {
		t.Fatal("valid reply refused")
	}
	// Both the ID-only fallback and a richer start echo must stay private.
	dispatcher := NewHTTPAgentDispatcher(nil, false, nil)
	for _, runtimeState := range []string{"", "container:" + id} {
		echo := r
		echo.RuntimeState = runtimeState
		got, applied := *agent, *agent.AppliedConfig
		got.AppliedConfig = &applied
		got.RuntimeState = "stale"
		dispatcher.applyBrokerResponse(t.Context(), &got, &RemoteAgentResponse{Agent: &echo})
		if got.RuntimeState != "" {
			t.Fatal("check handle copied to public runtime state")
		}
	}
	if !isUnknownDispatchOutcome(errDockerCheckUnconfirmed) {
		t.Fatal("a mismatched reply must keep the attempt recoverable")
	}
	for _, mutate := range []func(*api.AgentInfo){
		func(i *api.AgentInfo) { i.ConfigResolved = false },
		func(i *api.AgentInfo) { i.DockerCheck = false },
		func(i *api.AgentInfo) { i.ID = "elsewhere" },
		func(i *api.AgentInfo) { i.ProjectID = "elsewhere" },
		func(i *api.AgentInfo) { i.RunID = "previous" },
		func(i *api.AgentInfo) { i.ContainerID = id[:12] },
		func(i *api.AgentInfo) { i.HarnessConfigContentHash = pin },
		func(i *api.AgentInfo) { i.Image = hash },
		func(i *api.AgentInfo) { i.Profile = "other" },
		func(i *api.AgentInfo) { i.Runtime = "other" },
		func(i *api.AgentInfo) { i.EffectiveRunDeadline = "invalid" },
	} {
		changed := info
		mutate(&changed)
		if accepts(fromBroker(changed)) {
			t.Fatalf("mismatched reply accepted: %+v", changed)
		}
	}
	eff, _ := brokerEffectiveConfigOf(&r, agent.RuntimeBrokerID, nil)
	eff.Source = store.EffectiveConfigSourceSync
	agent.EffectiveConfig = &eff
	if v := agentEffectiveConfigView(agent, true); v == nil || v.DockerCheck == nil || v.DockerCheck.ContainerID != id || v.DockerCheck.HarnessConfigHash != hash || v.DockerCheck.RunID != agent.RunID || v.DockerCheck.ImageID != pin || v.DockerCheck.RunDeadline != deadline {
		t.Fatal("missing or incorrect privileged identity")
	}
	if v := agentEffectiveConfigView(agent, false); v == nil || v.DockerCheck != nil || v.MaxDuration != "1m" {
		t.Fatal("viewer received handle or lost limits")
	}
	if b, err := json.Marshal(agent); err != nil || strings.Contains(string(b), id) {
		t.Fatal("agent serialization exposed private runtime handle")
	}
	for _, mutate := range []func(*store.Agent){
		func(a *store.Agent) { a.RunID = "next" },
		func(a *store.Agent) { a.RunIntent = store.RunIntentStopped },
		func(a *store.Agent) { a.RunIntent = "" },
		func(a *store.Agent) { a.Phase = string(state.PhaseStopped) },
		func(a *store.Agent) { a.DeletionState = store.DeletionStateHeld },
		func(a *store.Agent) { a.RuntimeBrokerID = "another" },
		func(a *store.Agent) { a.AppliedConfig.AgentRole = "baseline" },
		func(a *store.Agent) { a.AppliedConfig.HarnessConfigHash = pin },
		func(a *store.Agent) { a.AppliedConfig.DockerCheck = false },
		func(a *store.Agent) { a.EffectiveConfig.Source = store.EffectiveConfigSourceLaunchReport },
		func(a *store.Agent) { a.EffectiveConfig.RunDeadline = "2000-01-01T00:00:00Z" },
	} {
		a, ac, e := *agent, *agent.AppliedConfig, eff
		a.AppliedConfig = &ac
		a.EffectiveConfig = &e
		mutate(&a)
		if v := agentEffectiveConfigView(&a, true); v != nil && v.DockerCheck != nil {
			t.Fatal("stale launch identity visible")
		}
	}
}
