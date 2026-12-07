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

//go:build !no_sqlite && unix

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProjectMigrateWorkspace_MergedHubE2E exercises the CLI and hubclient
// against the real merged Hub handlers (slices 1, 2, 3, 4, and 8) in-process,
// verifying wire-contract parity end to end.
func TestProjectMigrateWorkspace_MergedHubE2E(t *testing.T) {
	ctx := context.Background()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	s := newTestStore(t)
	devToken, err := apiclient.GenerateDevToken()
	require.NoError(t, err)

	embeddedBrokerID := "broker-embedded-e2e"
	srv, err := hub.New(hub.ServerConfig{
		HubID:        "wm-cli-e2e-hub",
		DevAuthToken: devToken,
	}, s)
	require.NoError(t, err)
	srv.SetEmbeddedBrokerID(embeddedBrokerID)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	ops := hub.NewOperationalSettings(s.(store.HubSettingStore), koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	client, err := hubclient.New(ts.URL, hubclient.WithBearerToken(devToken))
	require.NoError(t, err)

	// Create a hub-managed local-backend shared project with a real workspace dir.
	projID := uuid.NewString()
	projSlug := "wm-e2e-proj"
	wsDir := filepath.Join(tmpHome, ".scion", "projects", projSlug)
	require.NoError(t, os.MkdirAll(wsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("hello"), 0o644))
	// A corrupt .git file triggers slice 2's workspace_git_inspect_skipped warning.
	require.NoError(t, os.WriteFile(filepath.Join(wsDir, ".git"), []byte("gitdir: /nonexistent/invalid"), 0o644))

	proj := &store.Project{
		ID:   projID,
		Name: projSlug,
		Slug: projSlug,
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
			store.LabelWorkspaceMode: store.WorkspaceModeShared,
		},
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	// 1. Experiment OFF -> real Hub returns 404 route not found; CLI reports experiment off.
	t.Run("experiment off returns 404 message", func(t *testing.T) {
		var out, errOut bytes.Buffer
		err := runProjectMigrateWorkspace(ctx, client.Projects(), projID, workspaceMigrationOptions{
			targetMode: "clone-per-agent",
			gitRemote:  "https://github.com/org/repo",
			dryRun:     true,
		}, workspaceMigrationIO{out: &out, errOut: &errOut})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "hub.workspace_migration")
	})

	// Enable hub.workspace_migration on the live in-process Hub.
	expDoc := fmt.Sprintf(`{"overrides":{%q:true}}`, experiments.WorkspaceMigration)
	_, err = ops.Update(ctx, "experiments", json.RawMessage(expDoc), "test-admin", ops.SectionRevision("experiments"), "managed")
	require.NoError(t, err)

	// 2. Dry-run with running agents:
	//    - agent on embedded Linux broker with docker -> running_agents (warn, slice 8)
	//    - agent on unsupported runtime apple -> running_unsupported_runtime (block, slice 8)
	//    - corrupt .git in workspace -> workspace_git_inspect_skipped (warn, slice 2)
	//    - local backend -> local_backend_single_broker (warn, slice 1)
	t.Run("dry-run against real Hub prints slice 2 and slice 8 checks", func(t *testing.T) {
		now := time.Now().UTC()
		require.NoError(t, s.CreateAgent(ctx, &store.Agent{
			ID:              uuid.NewString(),
			Slug:            "docker-worker",
			Name:            "docker-worker",
			ProjectID:       projID,
			RuntimeBrokerID: embeddedBrokerID,
			Runtime:         "docker",
			Phase:           string(state.PhaseRunning),
			StartedAt:       now.Add(-5 * time.Minute),
			Created:         now.Add(-10 * time.Minute),
		}))
		require.NoError(t, s.CreateAgent(ctx, &store.Agent{
			ID:              uuid.NewString(),
			Slug:            "apple-worker",
			Name:            "apple-worker",
			ProjectID:       projID,
			RuntimeBrokerID: "remote-broker-1",
			Runtime:         "apple",
			Phase:           string(state.PhaseRunning),
			StartedAt:       now.Add(-5 * time.Minute),
			Created:         now.Add(-10 * time.Minute),
		}))

		var out, errOut bytes.Buffer
		err := runProjectMigrateWorkspace(ctx, client.Projects(), projID, workspaceMigrationOptions{
			targetMode: "clone-per-agent",
			gitRemote:  "not-a-valid-remote",
			dryRun:     true,
		}, workspaceMigrationIO{out: &out, errOut: &errOut})
		require.Error(t, err)
		assert.Equal(t, exitCodeMigrationPreflightBlocked, exitCodeFor(err))

		text := out.String()
		assert.Contains(t, text, "running_agents")
		assert.Contains(t, text, "docker-worker")
		assert.Contains(t, text, "running_unsupported_runtime")
		assert.Contains(t, text, "apple-worker")
		assert.Contains(t, text, "workspace_git_inspect_skipped")
		assert.Contains(t, text, "local_backend_single_broker")
		assert.Contains(t, text, "remote_invalid")
	})

	// 3. Committed migration with completed_with_warnings + reincarnate_requires_user
	//    + dynamically computed staleAgentCount/staleAgentIds from real Hub GET /latest.
	t.Run("GET latest and completed_with_warnings reincarnate_requires_user via real Hub", func(t *testing.T) {
		completedAt := time.Now().UTC()
		migID := uuid.NewString()
		require.NoError(t, s.CreateProjectWorkspaceMigration(ctx, &store.ProjectWorkspaceMigration{
			ID:               migID,
			ProjectID:        projID,
			FromMode:         string(store.SharingModeSharedPlain),
			ToMode:           string(store.SharingModeClonePerAgent),
			GitRemote:        "github.com/org/repo",
			DefaultBranch:    "main",
			PreserveAs:       "orig-workspace",
			State:            store.WorkspaceMigrationStateCompletedWithWarnings,
			ErrorCode:        "reincarnate_requires_user",
			ErrorDetail:      "migration committed during background recovery without a user context",
			ReincarnateScope: "running",
			Reincarnations: []store.WorkspaceMigrationReincarnation{
				{AgentID: "skipped-agent", Outcome: store.WorkspaceMigrationReincarnationOutcomeSkipped, Detail: "forbidden"},
			},
			CreatedAt:   completedAt.Add(-time.Minute),
			UpdatedAt:   completedAt,
			CompletedAt: &completedAt,
		}))

		latest, err := client.Projects().GetLatestWorkspaceMigration(ctx, projID)
		require.NoError(t, err)
		assert.Equal(t, migID, latest.ID)
		assert.Equal(t, hubclient.WorkspaceMigrationStateCompletedWithWarnings, latest.State)
		assert.Equal(t, "reincarnate_requires_user", latest.ErrorCode)
		assert.Equal(t, 2, latest.StaleAgentCount, "real Hub PopulateStaleAgents must count both running agents started before completedAt")
		assert.Len(t, latest.StaleAgentIDs, 2)

		var out bytes.Buffer
		err = finishWorkspaceMigration(latest, false, &out)
		require.Error(t, err)
		assert.Equal(t, exitCodeMigrationCompletedWithWarnings, exitCodeFor(err))
		assert.Contains(t, out.String(), "reincarnate_requires_user")
		assert.Contains(t, out.String(), "scion project migrate-workspace --reincarnate-stale")
		assert.Contains(t, out.String(), "skipped-agent")
		assert.Contains(t, out.String(), "forbidden")

		// Trigger POST .../{mid}/reincarnate via --reincarnate-stale --no-wait against real Hub.
		var reincOut, reincErr bytes.Buffer
		err = runProjectMigrateWorkspace(ctx, client.Projects(), projID, workspaceMigrationOptions{
			reincarnateStale: true,
			yes:              true,
			noWait:           true,
		}, workspaceMigrationIO{out: &reincOut, errOut: &reincErr})
		require.NoError(t, err)
		assert.Contains(t, reincOut.String(), migID)
		assert.Contains(t, strings.ToLower(reincOut.String()), "accepted")
	})

	// 4. needs_attention row round-tripped through real Hub GET /latest and CLI rendering.
	t.Run("needs_attention round-trip via real Hub", func(t *testing.T) {
		proj2ID := uuid.NewString()
		require.NoError(t, s.CreateProject(ctx, &store.Project{
			ID:   proj2ID,
			Name: "wm-e2e-needs-attn",
			Slug: "wm-e2e-needs-attn",
			Labels: map[string]string{
				store.LabelProjectOrigin: store.ProjectOriginHub,
				store.LabelWorkspaceMode: store.WorkspaceModeShared,
			},
		}))
		now := time.Now().UTC()
		mig2ID := uuid.NewString()
		require.NoError(t, s.CreateProjectWorkspaceMigration(ctx, &store.ProjectWorkspaceMigration{
			ID:          mig2ID,
			ProjectID:   proj2ID,
			FromMode:    string(store.SharingModeSharedPlain),
			ToMode:      string(store.SharingModeClonePerAgent),
			GitRemote:   "github.com/org/repo",
			PreserveAs:  "orig-workspace",
			State:       store.WorkspaceMigrationStateNeedsAttention,
			ErrorCode:   "rollback_failed",
			ErrorDetail: "rename back failed: EACCES",
			CreatedAt:   now,
			UpdatedAt:   now,
		}))

		latest, err := client.Projects().GetLatestWorkspaceMigration(ctx, proj2ID)
		require.NoError(t, err)
		assert.Equal(t, hubclient.WorkspaceMigrationStateNeedsAttention, latest.State)

		var out bytes.Buffer
		err = finishWorkspaceMigration(latest, false, &out)
		require.Error(t, err)
		assert.Equal(t, exitCodeMigrationNeedsAttention, exitCodeFor(err))
		assert.Contains(t, out.String(), "needs admin attention")
		assert.Contains(t, out.String(), "rollback_failed")
		assert.Contains(t, out.String(), "rename back failed: EACCES")
	})
}
