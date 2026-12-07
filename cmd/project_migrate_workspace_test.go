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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectMigrateWorkspace_DryRunTableAndUnknownCheckCodes(t *testing.T) {
	var gotReq hubclient.StartWorkspaceMigrationRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/projects/proj-1/workspace-migrations", r.URL.Path)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
			Migration: &hubclient.WorkspaceMigration{
				ProjectID:     "proj-1",
				ToMode:        "clone-per-agent",
				GitRemote:     gotReq.GitRemote,
				DefaultBranch: "main",
				PreserveAs:    "orig-workspace",
			},
			Preflight: []hubclient.WorkspaceMigrationPreflightCheck{
				{Check: "remote_reachable", Status: "ok", Detail: "origin/main verified"},
				{Check: "running_agents", Status: "warn", Detail: "running agents keep old mount until restart", Agents: []string{"agent-a", "agent-b"}},
				{Check: "future_slice2_check", Status: "warn", Detail: "3 uncommitted files"},
			},
		})
	}))
	defer srv.Close()

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	var out, errOut bytes.Buffer
	err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
		targetMode: "clone-per-agent",
		gitRemote:  "https://github.com/org/repo",
		dryRun:     true,
	}, workspaceMigrationIO{out: &out, errOut: &errOut})
	require.NoError(t, err)

	assert.True(t, gotReq.DryRun)
	assert.Equal(t, "none", gotReq.Reincarnate, "CLI must default reincarnate to none")

	text := out.String()
	assert.Contains(t, text, "STATUS")
	assert.Contains(t, text, "CHECK")
	assert.Contains(t, text, "DETAIL")
	assert.Contains(t, text, "OK")
	assert.Contains(t, text, "remote_reachable")
	assert.Contains(t, text, "WARN")
	assert.Contains(t, text, "running_agents")
	assert.Contains(t, text, "agent-a, agent-b")
	assert.Contains(t, text, "future_slice2_check")
	assert.Contains(t, text, "3 uncommitted files")
}

func TestProjectMigrateWorkspace_YesConfirmationAndPollingToCompletion(t *testing.T) {
	var postCount atomic.Int32
	var pollCount atomic.Int32
	var startReq hubclient.StartWorkspaceMigrationRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/workspace-migrations":
			var req hubclient.StartWorkspaceMigrationRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			n := postCount.Add(1)
			if req.DryRun {
				assert.Equal(t, int32(1), n)
				_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
					Migration: &hubclient.WorkspaceMigration{PreserveAs: "old-ws"},
					Preflight: []hubclient.WorkspaceMigrationPreflightCheck{
						{Check: "local_backend_single_broker", Status: "warn", Detail: "local backend only"},
					},
				})
				return
			}
			startReq = req
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
				Migration: &hubclient.WorkspaceMigration{
					ID:         "mig-100",
					ProjectID:  "proj-1",
					ToMode:     "clone-per-agent",
					PreserveAs: "old-ws",
					State:      hubclient.WorkspaceMigrationStateClaimed,
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/workspace-migrations/latest":
			p := pollCount.Add(1)
			mig := &hubclient.WorkspaceMigration{
				ID:            "mig-100",
				ProjectID:     "proj-1",
				ToMode:        "clone-per-agent",
				GitRemote:     "https://github.com/org/repo",
				DefaultBranch: "develop",
				PreserveAs:    "old-ws",
			}
			switch p {
			case 1:
				mig.State = hubclient.WorkspaceMigrationStateMoving
				mig.Step = "moving workspace"
			case 2:
				mig.State = hubclient.WorkspaceMigrationStateCommitting
			case 3:
				mig.State = hubclient.WorkspaceMigrationStateReincarnating
				mig.Reincarnations = []hubclient.WorkspaceMigrationReincarnation{
					{AgentID: "a1", ReincarnationID: "r1", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomeCompleted},
					{AgentID: "a2", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomePending},
				}
			default:
				mig.State = hubclient.WorkspaceMigrationStateCompleted
				mig.Reincarnations = []hubclient.WorkspaceMigrationReincarnation{
					{AgentID: "a1", ReincarnationID: "r1", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomeCompleted},
					{AgentID: "a2", ReincarnationID: "r2", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomeCompleted},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"migration": mig})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	confirmCalled := false
	var out, errOut bytes.Buffer
	err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
		targetMode:   "clone-per-agent",
		gitRemote:    "https://github.com/org/repo",
		branch:       "develop",
		preserveAs:   "old-ws",
		reincarnate:  "running",
		yes:          true,
		pollInterval: 1 * time.Millisecond,
	}, workspaceMigrationIO{
		out:    &out,
		errOut: &errOut,
		confirm: func(string) (bool, error) {
			confirmCalled = true
			return false, nil
		},
	})
	require.NoError(t, err)
	assert.False(t, confirmCalled, "--yes must skip confirmation prompt")
	assert.Equal(t, int32(2), postCount.Load())
	assert.GreaterOrEqual(t, pollCount.Load(), int32(4))
	assert.Equal(t, "running", startReq.Reincarnate)
	assert.Equal(t, "develop", startReq.DefaultBranch)
	assert.Equal(t, "old-ws", startReq.PreserveAs)

	text := out.String()
	assert.Contains(t, text, "local_backend_single_broker")
	assert.Contains(t, text, "Migration mig-100: claimed")
	assert.Contains(t, text, "Migration mig-100: moving (moving workspace)")
	assert.Contains(t, text, "Migration mig-100: committing")
	assert.Contains(t, text, "Migration mig-100: reincarnating [1/2 agent(s) processed]")
	assert.Contains(t, text, "Workspace migration mig-100 completed.")
	assert.Contains(t, text, "/scion-volumes/old-ws")
}

func TestProjectMigrateWorkspace_InteractiveAndNonInteractiveConfirmation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req hubclient.StartWorkspaceMigrationRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		if req.DryRun {
			_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
				Migration: &hubclient.WorkspaceMigration{PreserveAs: "orig-workspace"},
			})
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
			Migration: &hubclient.WorkspaceMigration{
				ID:    "mig-2",
				State: hubclient.WorkspaceMigrationStateCompleted,
			},
		})
	}))
	defer srv.Close()

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	t.Run("non-interactive without --yes fails", func(t *testing.T) {
		var out, errOut bytes.Buffer
		err := runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
			targetMode:  "clone-per-agent",
			interactive: false,
			yes:         false,
		}, workspaceMigrationIO{out: &out, errOut: &errOut})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--yes")
		assert.Equal(t, 1, exitCodeFor(err))
	})

	t.Run("interactive decline cancels cleanly", func(t *testing.T) {
		var out, errOut bytes.Buffer
		err := runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
			targetMode:  "clone-per-agent",
			interactive: true,
			yes:         false,
		}, workspaceMigrationIO{
			out:    &out,
			errOut: &errOut,
			confirm: func(string) (bool, error) {
				return false, nil
			},
		})
		require.NoError(t, err)
		assert.Contains(t, out.String(), "Migration cancelled.")
	})

	t.Run("interactive accept proceeds", func(t *testing.T) {
		var out, errOut bytes.Buffer
		err := runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
			targetMode:  "clone-per-agent",
			interactive: true,
			yes:         false,
		}, workspaceMigrationIO{
			out:    &out,
			errOut: &errOut,
			confirm: func(prompt string) (bool, error) {
				assert.Contains(t, prompt, "clone-per-agent")
				assert.Contains(t, prompt, "orig-workspace")
				return true, nil
			},
		})
		require.NoError(t, err)
		assert.Contains(t, out.String(), "Workspace migration mig-2 completed.")
	})
}

func TestProjectMigrateWorkspace_TerminalStateExitCodes(t *testing.T) {
	tests := []struct {
		name         string
		state        string
		errorCode    string
		errorDetail  string
		reinc        []hubclient.WorkspaceMigrationReincarnation
		wantExitCode int
		wantOutput   []string
	}{
		{
			name:         "completed exits 0",
			state:        hubclient.WorkspaceMigrationStateCompleted,
			wantExitCode: 0,
			wantOutput:   []string{"completed", "/scion-volumes/orig-workspace"},
		},
		{
			name:  "completed with skipped agent exits 0 and prints table",
			state: hubclient.WorkspaceMigrationStateCompleted,
			reinc: []hubclient.WorkspaceMigrationReincarnation{
				{AgentID: "a1", ReincarnationID: "r1", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomeCompleted},
				{AgentID: "a2", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomeSkipped, Detail: "caller lacks agent lifecycle permission"},
			},
			wantExitCode: 0,
			wantOutput:   []string{"completed", "AGENT", "OUTCOME", "DETAIL", "a2", "skipped", "caller lacks agent lifecycle permission"},
		},
		{
			name:  "completed_with_warnings exits 3",
			state: hubclient.WorkspaceMigrationStateCompletedWithWarnings,
			reinc: []hubclient.WorkspaceMigrationReincarnation{
				{AgentID: "a1", ReincarnationID: "r1", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomeCompleted},
				{AgentID: "a2", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomeFailed, Detail: "broker timeout"},
				{AgentID: "a3", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomeSkipped, Detail: "permission denied"},
			},
			wantExitCode: exitCodeMigrationCompletedWithWarnings,
			wantOutput:   []string{"completed with warnings", "DETAIL", "a2", "failed", "broker timeout", "a3", "skipped", "permission denied"},
		},
		{
			name:         "completed_with_warnings reincarnate_requires_user exits 3 and prints errorDetail",
			state:        hubclient.WorkspaceMigrationStateCompletedWithWarnings,
			errorCode:    "reincarnate_requires_user",
			errorDetail:  "migration committed during background recovery without a user context",
			wantExitCode: exitCodeMigrationCompletedWithWarnings,
			wantOutput: []string{
				"completed with warnings",
				"Error Code:   reincarnate_requires_user",
				"Error Detail: migration committed during background recovery without a user context",
				"scion project migrate-workspace --reincarnate-stale",
			},
		},
		{
			name:         "failed exits 4",
			state:        hubclient.WorkspaceMigrationStateFailed,
			errorCode:    "move_failed",
			errorDetail:  "permission denied",
			wantExitCode: exitCodeMigrationFailed,
			wantOutput:   []string{"failed", "move_failed", "permission denied"},
		},
		{
			name:         "needs_attention exits 5",
			state:        hubclient.WorkspaceMigrationStateNeedsAttention,
			errorCode:    "rollback_failed",
			errorDetail:  "manual intervention required",
			wantExitCode: exitCodeMigrationNeedsAttention,
			wantOutput:   []string{"needs admin attention", "rollback_failed", "manual intervention required"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					var req hubclient.StartWorkspaceMigrationRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					if req.DryRun {
						_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
							Migration: &hubclient.WorkspaceMigration{PreserveAs: "orig-workspace"},
						})
						return
					}
					w.WriteHeader(http.StatusAccepted)
					_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
						Migration: &hubclient.WorkspaceMigration{
							ID:    "mig-term",
							State: hubclient.WorkspaceMigrationStateClaimed,
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"migration": &hubclient.WorkspaceMigration{
						ID:             "mig-term",
						ProjectID:      "proj-1",
						ToMode:         "clone-per-agent",
						PreserveAs:     "orig-workspace",
						State:          tc.state,
						ErrorCode:      tc.errorCode,
						ErrorDetail:    tc.errorDetail,
						Reincarnations: tc.reinc,
					},
				})
			}))
			defer srv.Close()

			c, err := hubclient.New(srv.URL)
			require.NoError(t, err)

			var out, errOut bytes.Buffer
			err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
				targetMode:   "clone-per-agent",
				yes:          true,
				pollInterval: 1 * time.Millisecond,
			}, workspaceMigrationIO{out: &out, errOut: &errOut})

			if tc.wantExitCode == 0 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Equal(t, tc.wantExitCode, exitCodeFor(err))
			}
			for _, want := range tc.wantOutput {
				assert.Contains(t, out.String(), want)
			}
		})
	}
}

func TestProjectMigrateWorkspace_409ConflictPrintsChecksAndExitsNonZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req hubclient.StartWorkspaceMigrationRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		if req.DryRun {
			// Dry-run passes, then start races and returns 409.
			_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
				Migration: &hubclient.WorkspaceMigration{PreserveAs: "orig-workspace"},
			})
			return
		}
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "agents_transitioning",
			"preflight": []hubclient.WorkspaceMigrationPreflightCheck{
				{
					Check:  "agents_transitioning",
					Status: "block",
					Detail: "agents currently starting",
					Agents: []string{"worker-1"},
				},
				{
					Check:  "custom_unknown_block",
					Status: "block",
					Detail: "new check from later slice",
				},
			},
		})
	}))
	defer srv.Close()

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	var out, errOut bytes.Buffer
	err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
		targetMode: "clone-per-agent",
		yes:        true,
	}, workspaceMigrationIO{out: &out, errOut: &errOut})
	require.Error(t, err)
	assert.Equal(t, exitCodeMigrationPreflightBlocked, exitCodeFor(err))
	assert.Contains(t, out.String(), "BLOCK")
	assert.Contains(t, out.String(), "agents_transitioning")
	assert.Contains(t, out.String(), "worker-1")
	assert.Contains(t, out.String(), "custom_unknown_block")
	assert.Contains(t, out.String(), "new check from later slice")
}

func TestProjectMigrateWorkspace_404ExperimentOff(t *testing.T) {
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

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	var out, errOut bytes.Buffer
	err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
		targetMode: "clone-per-agent",
		dryRun:     true,
	}, workspaceMigrationIO{out: &out, errOut: &errOut})
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "experiment")
	assert.Contains(t, err.Error(), "hub.workspace_migration")
}

func TestProjectMigrateWorkspace_NoWait(t *testing.T) {
	var polled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			polled.Store(true)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req hubclient.StartWorkspaceMigrationRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if req.DryRun {
			_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
				Migration: &hubclient.WorkspaceMigration{PreserveAs: "orig-workspace"},
			})
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
			Migration: &hubclient.WorkspaceMigration{
				ID:    "mig-nowait",
				State: hubclient.WorkspaceMigrationStateClaimed,
			},
		})
	}))
	defer srv.Close()

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	var out, errOut bytes.Buffer
	err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
		targetMode: "clone-per-agent",
		yes:        true,
		noWait:     true,
	}, workspaceMigrationIO{out: &out, errOut: &errOut})
	require.NoError(t, err)
	assert.False(t, polled.Load(), "--no-wait must not poll /latest")
	assert.Contains(t, out.String(), "mig-nowait")
	assert.Contains(t, out.String(), "accepted")
}

func TestProjectMigrateWorkspace_ReincarnateStale(t *testing.T) {
	var gotScope string
	var latestCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/workspace-migrations/latest":
			n := latestCalls.Add(1)
			state := hubclient.WorkspaceMigrationStateCompleted
			if n == 2 {
				state = hubclient.WorkspaceMigrationStateReincarnating
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"migration": &hubclient.WorkspaceMigration{
					ID:              "mig-55",
					ProjectID:       "proj-1",
					PreserveAs:      "orig-workspace",
					State:           state,
					StaleAgentCount: 2,
					StaleAgentIDs:   []string{"agent-1", "agent-2"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/workspace-migrations/mig-55/reincarnate":
			var req hubclient.ReincarnateWorkspaceMigrationRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			gotScope = req.Scope
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"migration": &hubclient.WorkspaceMigration{
					ID:               "mig-55",
					ProjectID:        "proj-1",
					State:            hubclient.WorkspaceMigrationStateReincarnating,
					ReincarnateScope: req.Scope,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	var out, errOut bytes.Buffer
	err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
		reincarnateStale: true,
		yes:              true,
		pollInterval:     1 * time.Millisecond,
	}, workspaceMigrationIO{out: &out, errOut: &errOut})
	require.NoError(t, err)
	assert.Equal(t, "running", gotScope)
	assert.GreaterOrEqual(t, latestCalls.Load(), int32(3))
	assert.Contains(t, out.String(), "Workspace migration mig-55 completed.")
}

func TestProjectMigrateWorkspace_OptionValidation(t *testing.T) {
	assert.Error(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{}))
	assert.Error(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{targetMode: "shared-plain"}))
	assert.Error(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{targetMode: "clone-per-agent", reincarnate: "invalid"}))
	assert.Error(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{reincarnateStale: true, dryRun: true}))
	assert.Error(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{reincarnateStale: true, targetMode: "clone-per-agent"}))
	assert.Error(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{reincarnateStale: true, gitRemote: "https://github.com/org/repo"}))
	assert.Error(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{reincarnateStale: true, branch: "main"}))
	assert.Error(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{reincarnateStale: true, preserveAs: "orig-workspace"}))
	assert.Error(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{reincarnateStale: true, reincarnate: "none", reincarnateSet: true}))

	assert.NoError(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{targetMode: "clone-per-agent"}))
	assert.NoError(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{targetMode: "clone-per-agent", reincarnate: "running"}))
	assert.NoError(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{targetMode: "clone-per-agent", reincarnate: "all"}))
	assert.NoError(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{reincarnateStale: true}))
	assert.NoError(t, validateWorkspaceMigrationOptions(workspaceMigrationOptions{reincarnateStale: true, reincarnate: "all", reincarnateSet: true}))
}

func TestProjectMigrateWorkspace_ReincarnateStaleMigrationNotFound404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/workspace-migrations/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"migration": &hubclient.WorkspaceMigration{
					ID:              "mig-gone",
					ProjectID:       "proj-1",
					State:           hubclient.WorkspaceMigrationStateCompleted,
					StaleAgentCount: 1,
					StaleAgentIDs:   []string{"agent-1"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/workspace-migrations/mig-gone/reincarnate":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "not_found",
					"message": "Workspace migration not found",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	var out, errOut bytes.Buffer
	err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
		reincarnateStale: true,
		yes:              true,
	}, workspaceMigrationIO{out: &out, errOut: &errOut})
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "workspace migration not found")
	assert.NotContains(t, strings.ToLower(err.Error()), "experiment")
}

type failingJSONWriter struct{ err error }

func (w failingJSONWriter) Write([]byte) (int, error) { return 0, w.err }

func TestProjectMigrateWorkspace_PreflightBlockedJSONWriteErrorPropagated(t *testing.T) {
	writeBoom := errors.New("broken stdout pipe")

	t.Run("dry-run preflight block before start", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
				Migration: &hubclient.WorkspaceMigration{ProjectID: "proj-1", ToMode: "clone-per-agent"},
				Preflight: []hubclient.WorkspaceMigrationPreflightCheck{
					{Check: "preserve_dir_conflict", Status: "block", Detail: "conflict"},
				},
			})
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var errOut bytes.Buffer
		err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
			targetMode: "clone-per-agent",
			yes:        true,
			jsonOutput: true,
		}, workspaceMigrationIO{out: failingJSONWriter{err: writeBoom}, errOut: &errOut})
		require.ErrorIs(t, err, writeBoom)
	})

	t.Run("409 conflict on start POST", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req hubclient.StartWorkspaceMigrationRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			w.Header().Set("Content-Type", "application/json")
			if req.DryRun {
				_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
					Migration: &hubclient.WorkspaceMigration{PreserveAs: "orig-workspace"},
				})
				return
			}
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "agents_transitioning",
				"preflight": []hubclient.WorkspaceMigrationPreflightCheck{
					{Check: "agents_transitioning", Status: "block", Detail: "starting"},
				},
			})
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var errOut bytes.Buffer
		err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
			targetMode: "clone-per-agent",
			yes:        true,
			jsonOutput: true,
		}, workspaceMigrationIO{out: failingJSONWriter{err: writeBoom}, errOut: &errOut})
		require.ErrorIs(t, err, writeBoom)
	})
}

func TestProjectMigrateWorkspace_DryRunBlockedAndJSONOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.WorkspaceMigrationResponse{
			Migration: &hubclient.WorkspaceMigration{ProjectID: "proj-1", ToMode: "clone-per-agent"},
			Preflight: []hubclient.WorkspaceMigrationPreflightCheck{
				{Check: "preserve_dir_conflict", Status: "block", Detail: "orig-workspace already exists"},
			},
		})
	}))
	defer srv.Close()

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	var out, errOut bytes.Buffer
	err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
		targetMode: "clone-per-agent",
		dryRun:     true,
		jsonOutput: true,
	}, workspaceMigrationIO{out: &out, errOut: &errOut})
	require.Error(t, err)
	assert.Equal(t, exitCodeMigrationPreflightBlocked, exitCodeFor(err))
	assert.True(t, isReportedInJSON(err))

	var decoded hubclient.WorkspaceMigrationResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	require.Len(t, decoded.Preflight, 1)
	assert.Equal(t, "preserve_dir_conflict", decoded.Preflight[0].Check)
}

func TestProjectMigrateWorkspace_ReincarnateStaleAlignment(t *testing.T) {
	t.Run("already reincarnating follows progress without POSTing", func(t *testing.T) {
		var posted atomic.Bool
		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				posted.Store(true)
				w.WriteHeader(http.StatusConflict)
				return
			}
			n := polls.Add(1)
			mig := &hubclient.WorkspaceMigration{
				ID:         "mig-inprog",
				ProjectID:  "proj-1",
				PreserveAs: "orig-workspace",
				State:      hubclient.WorkspaceMigrationStateReincarnating,
				Reincarnations: []hubclient.WorkspaceMigrationReincarnation{
					{AgentID: "a1", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomePending},
					{AgentID: "a2", Outcome: hubclient.WorkspaceMigrationReincarnationOutcomePending},
				},
			}
			if n == 2 {
				mig.Reincarnations[0].Outcome = hubclient.WorkspaceMigrationReincarnationOutcomeCompleted
			} else if n >= 3 {
				mig.State = hubclient.WorkspaceMigrationStateCompleted
				mig.Reincarnations[0].Outcome = hubclient.WorkspaceMigrationReincarnationOutcomeCompleted
				mig.Reincarnations[1].Outcome = hubclient.WorkspaceMigrationReincarnationOutcomeCompleted
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"migration": mig})
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var out, errOut bytes.Buffer
		err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
			reincarnateStale: true,
			pollInterval:     1 * time.Millisecond,
		}, workspaceMigrationIO{out: &out, errOut: &errOut})
		require.NoError(t, err)
		assert.False(t, posted.Load(), "must not POST into a 409 when already reincarnating")
		text := out.String()
		assert.Contains(t, text, "already in progress")
		assert.Contains(t, text, "[0/2 agent(s) processed]")
		assert.Contains(t, text, "[1/2 agent(s) processed]")
		assert.Contains(t, text, "Workspace migration mig-inprog completed.")
	})

	t.Run("scope=running with staleAgentCount=0 exits 0 early without POST or prompt", func(t *testing.T) {
		var posted atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				posted.Store(true)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"migration": &hubclient.WorkspaceMigration{
					ID:              "mig-zero",
					ProjectID:       "proj-1",
					State:           hubclient.WorkspaceMigrationStateCompleted,
					StaleAgentCount: 0,
				},
			})
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		confirmCalled := false
		var out, errOut bytes.Buffer
		err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
			reincarnateStale: true,
			interactive:      true,
		}, workspaceMigrationIO{
			out:    &out,
			errOut: &errOut,
			confirm: func(string) (bool, error) {
				confirmCalled = true
				return true, nil
			},
		})
		require.NoError(t, err)
		assert.False(t, posted.Load())
		assert.False(t, confirmCalled)
		assert.Contains(t, out.String(), "No running agents are still on the old workspace.")
	})

	t.Run("scope=running with staleAgentCount>0 shows count and IDs in confirmation prompt", func(t *testing.T) {
		var gotPrompt string
		var gotScope string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"migration": &hubclient.WorkspaceMigration{
						ID:              "mig-stale",
						ProjectID:       "proj-1",
						State:           hubclient.WorkspaceMigrationStateCompleted,
						StaleAgentCount: 2,
						StaleAgentIDs:   []string{"agent-alpha", "agent-beta"},
					},
				})
				return
			}
			var req hubclient.ReincarnateWorkspaceMigrationRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			gotScope = req.Scope
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"migration": &hubclient.WorkspaceMigration{
					ID:    "mig-stale",
					State: hubclient.WorkspaceMigrationStateCompleted,
				},
			})
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var out, errOut bytes.Buffer
		err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
			reincarnateStale: true,
			interactive:      true,
		}, workspaceMigrationIO{
			out:    &out,
			errOut: &errOut,
			confirm: func(prompt string) (bool, error) {
				gotPrompt = prompt
				return true, nil
			},
		})
		require.NoError(t, err)
		assert.Contains(t, gotPrompt, "2 stale running agent(s)")
		assert.Contains(t, gotPrompt, "agent-alpha, agent-beta")
		assert.Equal(t, "running", gotScope)
	})

	t.Run("scope=all does not exit early when staleAgentCount=0", func(t *testing.T) {
		var gotScope string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"migration": &hubclient.WorkspaceMigration{
						ID:              "mig-all",
						ProjectID:       "proj-1",
						State:           hubclient.WorkspaceMigrationStateCompleted,
						StaleAgentCount: 0,
					},
				})
				return
			}
			var req hubclient.ReincarnateWorkspaceMigrationRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			gotScope = req.Scope
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"migration": &hubclient.WorkspaceMigration{
					ID:    "mig-all",
					State: hubclient.WorkspaceMigrationStateCompleted,
				},
			})
		}))
		defer srv.Close()

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var out, errOut bytes.Buffer
		err = runProjectMigrateWorkspace(context.Background(), c.Projects(), "proj-1", workspaceMigrationOptions{
			reincarnateStale: true,
			reincarnate:      "all",
			reincarnateSet:   true,
			yes:              true,
		}, workspaceMigrationIO{out: &out, errOut: &errOut})
		require.NoError(t, err)
		assert.Equal(t, "all", gotScope)
		assert.Contains(t, out.String(), "Workspace migration mig-all completed.")
	})
}

func TestProjectMigrateWorkspace_AgentModeDeniedAndWindowsAllowed(t *testing.T) {
	assert.False(t, agentAllowed["project.migrate-workspace"], "project.migrate-workspace must be denied in agent mode")
	assert.True(t, windowsAllowed["project.migrate-workspace"], "project.migrate-workspace must be allowed on Windows")

	// Verify all expected flags exist on projectMigrateWorkspaceCmd.
	for _, name := range []string{"to", "git-remote", "branch", "preserve-as", "reincarnate", "reincarnate-stale", "dry-run", "no-wait"} {
		require.NotNil(t, projectMigrateWorkspaceCmd.Flags().Lookup(name), "missing flag --%s", name)
	}
	assert.Equal(t, "none", projectMigrateWorkspaceCmd.Flags().Lookup("reincarnate").DefValue)
	require.NotNil(t, rootCmd.PersistentFlags().Lookup("yes"), "missing persistent --yes flag")
}
