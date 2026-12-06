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
	"log/slog"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type onStartBrokerClient struct {
	*mockRuntimeBrokerClient
	onStart func()
}

func (c *onStartBrokerClient) StartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, error) {
	if c.onStart != nil {
		c.onStart()
	}
	return c.mockRuntimeBrokerClient.StartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
}

// TestCreateExisting_ConcurrentMetadataPatchDuringDispatch verifies
// ptone/scion#5725 across all three create-on-existing afterStart callbacks
// (suspended resume, stopped/error resume, and created start):
// concurrent metadata PATCHes bumping StateVersion while DispatchAgentStart is
// in flight must never cause a version conflict that drops the post-start
// running status / exit-field clear, nor clobber the concurrent PATCH edits.
func TestCreateExisting_ConcurrentMetadataPatchDuringDispatch(t *testing.T) {
	branches := []struct {
		name  string
		phase state.Phase
		body  map[string]any
	}{
		{"resume-suspended", state.PhaseSuspended, map[string]any{"resume": true}},
		{"resume-stopped", state.PhaseStopped, map[string]any{"resume": true}},
		{"force-recover", state.PhaseError, map[string]any{"resume": true, "forceResume": true}},
		{"start-created", state.PhaseCreated, nil},
	}

	for _, br := range branches {
		t.Run(br.name, func(t *testing.T) {
			ctx := context.Background()
			f := handleExistingAgentAuthzSetup(t)
			agent := f.agent(t, "cx-patch-race", string(br.phase))

			// Seed an assigned runtime broker (so afterStart takes the
			// status-only path), prior-generation exit remnants, and initial
			// TaskSummary.
			agent.RuntimeBrokerID = f.project.DefaultRuntimeBrokerID
			agent.TaskSummary = "before dispatch"
			require.NoError(t, f.store.UpdateAgent(ctx, agent))
			ec := 137
			require.NoError(t, f.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase:      string(br.phase),
				ExitCode:   &ec,
				ExitReason: string(state.ExitReasonCrashed),
				Message:    "oom killed",
			}))

			var patchStateVersion int64
			client := &onStartBrokerClient{
				mockRuntimeBrokerClient: &mockRuntimeBrokerClient{},
				onStart: func() {
					// Two concurrent metadata PATCHes while dispatch is in flight
					// bump StateVersion twice (defeating any single-retry CAS).
					rec1 := doRequestAsUser(t, f.srv, f.owner, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]any{
						"labels": map[string]string{"team": "platform"},
					})
					require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())

					rec2 := doRequestAsUser(t, f.srv, f.owner, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]any{
						"labels":      map[string]string{"team": "platform", "env": "staging"},
						"taskSummary": "updated during dispatch",
					})
					require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())

					patched, err := f.store.GetAgent(ctx, agent.ID)
					require.NoError(t, err)
					patchStateVersion = patched.StateVersion
				},
			}
			f.srv.SetDispatcher(NewHTTPAgentDispatcherWithClient(f.store, client, false, slog.Default()))

			req := map[string]any{"name": agent.Slug, "projectId": f.project.ID}
			for k, v := range br.body {
				req[k] = v
			}
			rec := doRequestAsUser(t, f.srv, f.owner, http.MethodPost, "/api/v1/agents", req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var resp CreateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.NotNil(t, resp.Agent)
			assert.Equal(t, string(state.PhaseRunning), resp.Agent.Phase)

			got, err := f.store.GetAgent(ctx, agent.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseRunning), got.Phase, "post-start running phase must not be dropped")
			assert.Nil(t, got.ExitCode, "prior exit code must be cleared")
			assert.Empty(t, got.ExitReason, "prior exit reason must be cleared")
			assert.Empty(t, got.Message, "prior exit message must be cleared")
			assert.Equal(t, "platform", got.Labels["team"], "concurrent PATCH labels must be preserved")
			assert.Equal(t, "staging", got.Labels["env"], "second concurrent PATCH label must be preserved")
			assert.Equal(t, "updated during dispatch", got.TaskSummary, "concurrent PATCH taskSummary must not be clobbered")
			assert.Equal(t, patchStateVersion, got.StateVersion, "status-only post-start write must not bump StateVersion via UpdateAgent")
		})
	}
}

// TestCreateExisting_ConcurrentMetadataPatchDuringDispatch_WithTask verifies
// that when a create-on-existing start also supplies a new req.Task while a
// concurrent metadata PATCH lands during dispatch, both the post-start status
// and AppliedConfig.Task are persisted without clobbering the PATCH's fields.
func TestCreateExisting_ConcurrentMetadataPatchDuringDispatch_WithTask(t *testing.T) {
	branches := []struct {
		name  string
		phase state.Phase
		body  map[string]any
	}{
		{"resume-stopped", state.PhaseStopped, map[string]any{"resume": true, "task": "run follow-up task"}},
		{"start-created", state.PhaseCreated, map[string]any{"task": "run initial task"}},
	}

	for _, br := range branches {
		t.Run(br.name, func(t *testing.T) {
			ctx := context.Background()
			f := handleExistingAgentAuthzSetup(t)
			agent := f.agent(t, "cx-task-race", string(br.phase))

			agent.TaskSummary = "before dispatch"
			require.NoError(t, f.store.UpdateAgent(ctx, agent))
			ec := 1
			require.NoError(t, f.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase:      string(br.phase),
				ExitCode:   &ec,
				ExitReason: string(state.ExitReasonCrashed),
				Message:    "prior failure",
			}))

			client := &onStartBrokerClient{
				mockRuntimeBrokerClient: &mockRuntimeBrokerClient{},
				onStart: func() {
					rec := doRequestAsUser(t, f.srv, f.owner, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]any{
						"labels":      map[string]string{"owner": "team-a"},
						"taskSummary": "concurrent summary",
					})
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				},
			}
			f.srv.SetDispatcher(NewHTTPAgentDispatcherWithClient(f.store, client, false, slog.Default()))

			req := map[string]any{"name": agent.Slug, "projectId": f.project.ID}
			for k, v := range br.body {
				req[k] = v
			}
			rec := doRequestAsUser(t, f.srv, f.owner, http.MethodPost, "/api/v1/agents", req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			got, err := f.store.GetAgent(ctx, agent.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseRunning), got.Phase)
			assert.Nil(t, got.ExitCode)
			assert.Empty(t, got.ExitReason)
			assert.Empty(t, got.Message)
			require.NotNil(t, got.AppliedConfig)
			assert.Equal(t, br.body["task"], got.AppliedConfig.Task)
			assert.Equal(t, "team-a", got.Labels["owner"])
			assert.Equal(t, "concurrent summary", got.TaskSummary)
		})
	}
}
