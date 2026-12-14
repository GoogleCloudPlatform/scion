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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentStatus_StartupProvenanceSanitizedAndProjected(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("project-prov"), Name: "Provenance", Slug: "provenance"}
	require.NoError(t, s.CreateProject(ctx, project))
	agent := &store.Agent{
		ID:        tid("agent-prov"),
		Slug:      "agent-prov",
		Name:      "agent-prov",
		ProjectID: project.ID,
		Phase:     string(state.PhaseStarting),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	_, err := s.SetAgentRunID(ctx, agent.ID, "run-prov-1", nil)
	require.NoError(t, err)
	agent.RunID = "run-prov-1"

	// Record broker-side resolved image digest via HTTPAgentDispatcher helper;
	// invalid digests are ignored while a valid sha256 digest is persisted.
	disp := &HTTPAgentDispatcher{store: s, log: slog.Default()}
	disp.recordReportedImageDigest(ctx, agent, "run-prov-1", "not-a-digest")
	assert.Empty(t, agent.ReportedImageDigest)

	validDigest := "sha256:" + strings.Repeat("d", 64)
	disp.recordReportedImageDigest(ctx, agent, "run-prov-1", validDigest)
	assert.Equal(t, validDigest, agent.ReportedImageDigest)

	// POST initial startup status with control chars & invalid capabilities to
	// verify Hub-boundary sanitization.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/status", store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityInitializing),
		ReportedRuntime: &store.AgentReportedRuntime{
			ImageVersion:     "v0.12.0\x00\n",
			ImageRevision:    "1e823035\t",
			SciontoolVersion: "v0.12.1",
			Capabilities:     []string{"netns-setup", "INVALID_CAP", "netns-setup"},
		},
		StartupWarnings: []string{
			"Broker did not advertise git-token-remote\x00",
			"   \n",
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Periodic heartbeat omitting provenance/warnings must not clobber them.
	hbRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/status", store.AgentStatusUpdate{
		Heartbeat: true,
	})
	require.Equal(t, http.StatusOK, hbRec.Code, hbRec.Body.String())

	// Verify GET /api/v1/agents/{id} projects sanitized fields.
	getRec := doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+agent.ID, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var got store.Agent
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &got))
	require.NotNil(t, got.ReportedRuntime)
	assert.Equal(t, "v0.12.0", got.ReportedRuntime.ImageVersion)
	assert.Equal(t, "1e823035", got.ReportedRuntime.ImageRevision)
	assert.Equal(t, "v0.12.1", got.ReportedRuntime.SciontoolVersion)
	assert.Equal(t, []string{"netns-setup"}, got.ReportedRuntime.Capabilities)
	assert.Equal(t, validDigest, got.ReportedImageDigest)
	assert.Equal(t, []string{"Broker did not advertise git-token-remote"}, got.StartupWarnings)

	// Verify GET /api/v1/agents projects them as well.
	listRec := doRequest(t, srv, http.MethodGet, "/api/v1/agents", nil)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	var listed ListAgentsResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listed))
	var found *store.Agent
	for i := range listed.Agents {
		if listed.Agents[i].ID == agent.ID {
			found = &listed.Agents[i].Agent
			break
		}
	}
	require.NotNil(t, found, "agent not found in GET /api/v1/agents")
	require.NotNil(t, found.ReportedRuntime)
	assert.Equal(t, "1e823035", found.ReportedRuntime.ImageRevision)
	assert.Equal(t, validDigest, found.ReportedImageDigest)
	assert.Equal(t, []string{"Broker did not advertise git-token-remote"}, found.StartupWarnings)
}
