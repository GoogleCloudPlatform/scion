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

package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectService_WorkspaceMigration_DryRunAndStart(t *testing.T) {
	var gotMethod, gotPath string
	var gotReq StartWorkspaceMigrationRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		var req StartWorkspaceMigrationRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		gotReq = req
		w.Header().Set("Content-Type", "application/json")
		if req.DryRun {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(WorkspaceMigrationResponse{
				Migration: &WorkspaceMigration{
					ProjectID:     "proj-1",
					ToMode:        "clone-per-agent",
					GitRemote:     gotReq.GitRemote,
					DefaultBranch: "main",
					PreserveAs:    "orig-workspace",
				},
				Preflight: []WorkspaceMigrationPreflightCheck{
					{Check: "running_agents", Status: WorkspaceMigrationCheckWarn, Detail: "1 agent running", Agents: []string{"a1"}},
				},
			})
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(WorkspaceMigrationResponse{
			Migration: &WorkspaceMigration{
				ID:        "mig-1",
				ProjectID: "proj-1",
				ToMode:    "clone-per-agent",
				State:     WorkspaceMigrationStateClaimed,
			},
		})
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	dryResp, err := c.Projects().StartWorkspaceMigration(context.Background(), "proj-1", &StartWorkspaceMigrationRequest{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
		DryRun:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/api/v1/projects/proj-1/workspace-migrations", gotPath)
	assert.True(t, gotReq.DryRun)
	require.Len(t, dryResp.Preflight, 1)
	assert.Equal(t, "running_agents", dryResp.Preflight[0].Check)
	assert.Equal(t, []string{"a1"}, dryResp.Preflight[0].Agents)

	startResp, err := c.Projects().StartWorkspaceMigration(context.Background(), "proj-1", &StartWorkspaceMigrationRequest{
		TargetMode:  "clone-per-agent",
		GitRemote:   "https://github.com/org/repo",
		Reincarnate: "running",
	})
	require.NoError(t, err)
	assert.False(t, gotReq.DryRun)
	assert.Equal(t, "running", gotReq.Reincarnate)
	require.NotNil(t, startResp.Migration)
	assert.Equal(t, "mig-1", startResp.Migration.ID)
	assert.Equal(t, WorkspaceMigrationStateClaimed, startResp.Migration.State)
}

func TestProjectService_WorkspaceMigration_PreflightConflict(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "preserve_dir_conflict",
			"preflight": []WorkspaceMigrationPreflightCheck{
				{Check: "preserve_dir_conflict", Status: WorkspaceMigrationCheckBlock, Detail: "orig-workspace already exists"},
			},
		})
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	_, err = c.Projects().StartWorkspaceMigration(context.Background(), "proj-1", &StartWorkspaceMigrationRequest{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
	})
	require.Error(t, err)
	var preflightErr *WorkspaceMigrationPreflightError
	require.True(t, errors.As(err, &preflightErr))
	assert.Equal(t, "preserve_dir_conflict", preflightErr.Code)
	require.Len(t, preflightErr.Preflight, 1)
	assert.Equal(t, WorkspaceMigrationCheckBlock, preflightErr.Preflight[0].Status)
}

func TestProjectService_WorkspaceMigration_GetLatestAndReincarnate(t *testing.T) {
	var paths []string
	var gotScope string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/workspace-migrations/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"migration": &WorkspaceMigration{
					ID:              "mig-42",
					ProjectID:       "proj-1",
					State:           WorkspaceMigrationStateCompleted,
					StaleAgentCount: 2,
					StaleAgentIDs:   []string{"agent-1", "agent-2"},
					Reincarnations: []WorkspaceMigrationReincarnation{
						{AgentID: "agent-0", Outcome: WorkspaceMigrationReincarnationOutcomeSkipped, Detail: "caller lacks agent lifecycle permission"},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/workspace-migrations/mig-42/reincarnate":
			var req ReincarnateWorkspaceMigrationRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			gotScope = req.Scope
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"migration": &WorkspaceMigration{
					ID:               "mig-42",
					ProjectID:        "proj-1",
					State:            WorkspaceMigrationStateReincarnating,
					ReincarnateScope: req.Scope,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	latest, err := c.Projects().GetLatestWorkspaceMigration(context.Background(), "proj-1")
	require.NoError(t, err)
	assert.Equal(t, "mig-42", latest.ID)
	assert.Equal(t, WorkspaceMigrationStateCompleted, latest.State)
	assert.Equal(t, 2, latest.StaleAgentCount)
	assert.Equal(t, []string{"agent-1", "agent-2"}, latest.StaleAgentIDs)
	require.Len(t, latest.Reincarnations, 1)
	assert.Equal(t, "caller lacks agent lifecycle permission", latest.Reincarnations[0].Detail)

	reinc, err := c.Projects().ReincarnateWorkspaceMigration(context.Background(), "proj-1", "mig-42", &ReincarnateWorkspaceMigrationRequest{
		Scope: "running",
	})
	require.NoError(t, err)
	assert.Equal(t, "running", gotScope)
	assert.Equal(t, WorkspaceMigrationStateReincarnating, reinc.State)
	assert.Equal(t, []string{
		"GET /api/v1/projects/proj-1/workspace-migrations/latest",
		"POST /api/v1/projects/proj-1/workspace-migrations/mig-42/reincarnate",
	}, paths)
}

func TestProjectService_WorkspaceMigration_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"code":    "not_found",
				"message": "route not found",
			},
		})
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	_, err = c.Projects().StartWorkspaceMigration(context.Background(), "proj-1", &StartWorkspaceMigrationRequest{
		TargetMode: "clone-per-agent",
		DryRun:     true,
	})
	require.Error(t, err)
	assert.True(t, apiclient.IsNotFoundError(err))
}
