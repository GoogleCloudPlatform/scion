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

package hub

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/workspacemigrate"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

type stubWorkspaceMigrateProbe struct{}

func (stubWorkspaceMigrateProbe) ProbeRemote(_ context.Context, in workspacemigrate.RemoteProbeInput) (workspacemigrate.RemoteProbeResult, error) {
	branch := in.Branch
	if branch == "" {
		branch = workspacemigrate.DefaultBranch
	}
	return workspacemigrate.RemoteProbeResult{
		Reachable:      true,
		BranchExists:   true,
		ResolvedBranch: branch,
	}, nil
}

func (stubWorkspaceMigrateProbe) InspectWorkspace(_ context.Context, _ string) (workspacemigrate.WorkspaceGitStatus, error) {
	return workspacemigrate.WorkspaceGitStatus{}, nil
}

type failMoveMover struct {
	workspacemigrate.OSMover
	moveErr error
}

func (m *failMoveMover) Move(ctx context.Context, paths workspacemigrate.Paths) (bool, error) {
	if m.moveErr != nil {
		return false, m.moveErr
	}
	return m.OSMover.Move(ctx, paths)
}

func configureSharedStorageForMigrationTest(t *testing.T, srv *Server) string {
	t.Helper()
	mountRoot := t.TempDir()
	shareRoot := filepath.Join(mountRoot, "primary")
	if err := os.MkdirAll(shareRoot, 0o755); err != nil {
		t.Fatalf("mkdir shareRoot: %v", err)
	}
	srv.config.ProjectStorageConfig = &config.V1ProjectStorageConfig{
		Backend: config.WorkspaceStorageBackendNFS,
		NFS: &config.V1NFSConfig{
			MountRoot: mountRoot,
			Shares: []config.V1NFSShare{{
				ID:     "primary",
				Server: "127.0.0.1",
				Export: "/export",
			}},
		},
	}
	srv.workspaceMigrateSync = true
	srv.workspaceMigrateTestProbe = stubWorkspaceMigrateProbe{}
	return shareRoot
}

func TestProjectWorkspaceMigration_FullFlowAndGuards(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	srv.workstation = true
	shareRoot := configureSharedStorageForMigrationTest(t, srv)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Hub Native Project",
		Slug: "hub-native-proj",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Provision source workspace files on shared backend.
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "notes.md"), []byte("important workspace data"), 0o644); err != nil {
		t.Fatalf("write notes.md: %v", err)
	}

	// Add a stopped agent and a running agent on docker.
	agStopped := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "stopped-agent",
		Name:      "stopped-agent",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseStopped),
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDir,
			Image:     "scion-agent:test",
		},
	}
	agRunning := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "running-agent",
		Name:      "running-agent",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		Runtime:   "docker",
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDir,
			Image:     "scion-agent:test",
		},
	}
	for _, a := range []*store.Agent{agStopped, agRunning} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent %s: %v", a.Slug, err)
		}
	}

	// 1. With experiment OFF, both routes return 404.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
		"dryRun":     true,
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST while experiment off: status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/workspace-migrations/latest", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET latest while experiment off: status = %d, want 404", rec.Code)
	}

	// Enable hub.workspace_migration experiment.
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	// 2. Reject invalid reincarnate scope with 400.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode":  "clone-per-agent",
		"gitRemote":   "https://github.com/org/repo",
		"reincarnate": "bogus",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reincarnate=bogus: status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// 3. Dry-run returns 200 with preflight checks and creates no migration row.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
		"dryRun":     true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("dryRun: status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/workspace-migrations/latest", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET latest after dryRun: status = %d, want 404", rec.Code)
	}

	// 4. Running agent on docker with an unknown/remote broker OS (no embedded
	// broker registered) fails closed with 409 running_unsupported_runtime.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode":    "clone-per-agent",
		"gitRemote":     "https://github.com/org/repo",
		"defaultBranch": "main",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST with running unverified runtime: status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	var blockResp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &blockResp); err != nil || blockResp.Code != workspacemigrate.CheckRunningUnsupportedRuntime {
		t.Fatalf("expected %q block code, got %q (err=%v)", workspacemigrate.CheckRunningUnsupportedRuntime, blockResp.Code, err)
	}

	// Stop the running agent so the migration proceeds and rewrites both agents.
	if err := s.UpdateAgentStatus(ctx, agRunning.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}); err != nil {
		t.Fatalf("stop agRunning: %v", err)
	}

	// Capture pre-migration agent snapshot to verify stale PATCH conflicts
	// after the migration commits and leaves applied_config on GitClone.
	preMigAg, err := s.GetAgent(ctx, agStopped.ID)
	if err != nil {
		t.Fatalf("GetAgent agStopped before migration: %v", err)
	}

	// 5. Full migration flow on shared backend.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode":    "clone-per-agent",
		"gitRemote":     "https://github.com/org/repo",
		"defaultBranch": "main",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST migrate: status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/workspace-migrations/latest", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET latest: status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var latestResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &latestResp); err != nil {
		t.Fatalf("decode latest: %v", err)
	}
	if latestResp.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("migration state = %q (err=%s: %s), want completed",
			latestResp.Migration.State, latestResp.Migration.ErrorCode, latestResp.Migration.ErrorDetail)
	}

	// Verify moved files, project fields (git_remote, labels, sharedDirs), and
	// rewritten agents (including clone URL and branch).
	destFile := filepath.Join(shareRoot, "projects", proj.ID, "shared-dirs", "orig-workspace", "notes.md")
	gotBytes, err := os.ReadFile(destFile)
	if err != nil || string(gotBytes) != "important workspace data" {
		t.Fatalf("orig-workspace/notes.md = (%q, %v)", string(gotBytes), err)
	}
	migratedProj, err := s.GetProject(ctx, proj.ID)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	if migratedProj.SharingMode() != store.SharingModeClonePerAgent {
		t.Fatalf("SharingMode = %q, want clone-per-agent", migratedProj.SharingMode())
	}
	if migratedProj.GitRemote != "github.com/org/repo" {
		t.Fatalf("GitRemote = %q, want github.com/org/repo", migratedProj.GitRemote)
	}
	if migratedProj.Labels[store.LabelWorkspaceMode] != store.WorkspaceModePerAgent ||
		migratedProj.Labels[store.LabelCloneURL] != "https://github.com/org/repo.git" ||
		migratedProj.Labels[store.LabelSourceURL] != "https://github.com/org/repo" ||
		migratedProj.Labels[store.LabelDefaultBranch] != "main" {
		t.Fatalf("migrated labels = %v", migratedProj.Labels)
	}
	if len(migratedProj.SharedDirs) != 1 || migratedProj.SharedDirs[0].Name != "orig-workspace" || migratedProj.SharedDirs[0].ReadOnly {
		t.Fatalf("SharedDirs = %+v", migratedProj.SharedDirs)
	}
	for _, id := range []string{agStopped.ID, agRunning.ID} {
		ag, err := s.GetAgent(ctx, id)
		if err != nil {
			t.Fatalf("GetAgent %s: %v", id, err)
		}
		if ag.AppliedConfig.Workspace != "" || ag.AppliedConfig.Branch != "" || ag.AppliedConfig.GitClone == nil ||
			ag.AppliedConfig.GitClone.URL != "https://github.com/org/repo.git" || ag.AppliedConfig.GitClone.Branch != "main" {
			t.Fatalf("agent %s AppliedConfig not rewritten: %+v", ag.Slug, ag.AppliedConfig)
		}
		if id == agStopped.ID && ag.StateVersion <= preMigAg.StateVersion {
			t.Fatalf("agStopped StateVersion = %d, want > pre-migration %d", ag.StateVersion, preMigAg.StateVersion)
		}
	}

	// Stale PATCH using the pre-migration stateVersion must conflict, and a
	// stale store UpdateAgent with the pre-migration snapshot must also fail
	// with ErrVersionConflict while applied_config stays on GitClone with Workspace == "".
	stalePatchRec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agStopped.ID, map[string]any{
		"stateVersion": preMigAg.StateVersion,
		"taskSummary":  "stale patch after migration",
	})
	if stalePatchRec.Code != http.StatusConflict {
		t.Fatalf("stale PATCH /agents/{id} after migration: status=%d, want 409 (body=%s)", stalePatchRec.Code, stalePatchRec.Body.String())
	}
	staleAgSnap := *preMigAg
	staleAgSnap.TaskSummary = "stale update after migration"
	if err := s.UpdateAgent(ctx, &staleAgSnap); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("stale UpdateAgent after migration: err = %v, want ErrVersionConflict", err)
	}
	afterStalePatch, err := s.GetAgent(ctx, agStopped.ID)
	if err != nil {
		t.Fatalf("GetAgent agStopped after stale PATCH: %v", err)
	}
	if afterStalePatch.AppliedConfig == nil || afterStalePatch.AppliedConfig.Workspace != "" ||
		afterStalePatch.AppliedConfig.GitClone == nil || afterStalePatch.AppliedConfig.GitClone.URL != "https://github.com/org/repo.git" {
		t.Fatalf("agStopped AppliedConfig corrupted after stale PATCH: %+v", afterStalePatch.AppliedConfig)
	}

	// Stale-mode agent create straddling the commit (AppliedConfig resolved
	// for the pre-migration shared-plain workspace) must be rejected with
	// ErrVersionConflict and must not persist a shared-plain agent.
	staleAgentID := uuid.New().String()
	staleCreateErr := srv.commitAgentCreate(ctx, agentCreateWrite{
		Agent: &store.Agent{
			ID:        staleAgentID,
			Slug:      "stale-shared-ag",
			Name:      "stale-shared-ag",
			ProjectID: proj.ID,
			Phase:     string(state.PhaseCreated),
			AppliedConfig: &store.AgentAppliedConfig{
				Workspace: wsDir,
				Image:     "scion-agent:test",
			},
		},
		Slug:       "stale-shared-ag",
		Provenance: store.AuthorityProvenance{ProvenanceVersion: 1},
		Edge: &store.DelegationEdge{
			ID:            uuid.New().String(),
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   "dev-user",
			DelegateType:  store.DelegationPrincipalAgent,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       proj.ID,
			Role:          "agent-role-baseline",
		},
		Audit: &store.MutationAuditRecord{
			ID:                 uuid.New().String(),
			MutationType:       "agent.create",
			TargetType:         "agent",
			TargetID:           staleAgentID,
			ActorPrincipalKind: "user",
			ActorPrincipalID:   "dev-user",
		},
	})
	if !errors.Is(staleCreateErr, store.ErrVersionConflict) {
		t.Fatalf("stale-mode commitAgentCreate err = %v, want ErrVersionConflict", staleCreateErr)
	}
	if _, getErr := s.GetAgent(ctx, staleAgentID); !errors.Is(getErr, store.ErrNotFound) {
		t.Fatalf("stale agent should not have been persisted, getErr=%v", getErr)
	}

	// Authorization table with hub.workspace_migration enabled (pinned by
	// authzop catalog & bearer_disposition_matrix_test.go). Assert permitted
	// cases FIRST so denials are proven to come from authz, not preflight.
	ownerID := tid("wm-authz-owner")
	viewerID := tid("wm-authz-viewer")
	outsiderID := tid("wm-authz-outsider")
	otherProjID := tid("wm-authz-other-proj")
	createRS1Project(t, s, otherProjID, ownerID)
	createTestUserWithRole(t, s, viewerID, viewerID+"@test.com", store.UserRoleMember, store.SystemRoleHubMember)
	createTestUserWithRole(t, s, outsiderID, outsiderID+"@test.com", store.UserRoleMember, store.SystemRoleHubMember)
	ensureHubMembership(ctx, s, ownerID)
	ensureHubMembership(ctx, s, viewerID)
	ensureHubMembership(ctx, s, outsiderID)
	ownerRD, err := s.GetRoleDefinitionByName(ctx, "project-owner", store.RoleScopeProject)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName project-owner: %v", err)
	}
	viewerRD, err := s.GetRoleDefinitionByName(ctx, "project-viewer", store.RoleScopeProject)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName project-viewer: %v", err)
	}
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID, PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID: ownerID, ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: ownerID,
	}); err != nil {
		t.Fatalf("bind owner: %v", err)
	}
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: viewerRD.ID, PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID: viewerID, ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: ownerID,
	}); err != nil {
		t.Fatalf("bind viewer: %v", err)
	}

	mintUAT := func(uid string, b TokenBoundary, scopes ...string) string {
		key, _, mErr := srv.uatService.CreateTokenWithParams(rs4MintContext(uid), CreateTokenParams{
			UserID: uid, Name: "wm-uat-" + tid("k"), Boundary: b, Scopes: scopes,
		})
		if mErr != nil {
			t.Fatalf("CreateTokenWithParams(%s): %v", uid, mErr)
		}
		return key
	}
	ownerProjUpdateTok := mintUAT(ownerID, projectBoundary(proj.ID), "project:update")
	ownerHubUpdateTok := mintUAT(ownerID, hubBoundary(), "project:update")
	ownerProjReadOnlyTok := mintUAT(ownerID, projectBoundary(proj.ID), "project:read")
	ownerHubReadOnlyTok := mintUAT(ownerID, hubBoundary(), "project:read")
	ownerWrongProjTok := mintUAT(ownerID, projectBoundary(otherProjID), "project:update")
	viewerSessionTok, _, _, err := srv.userTokenService.GenerateTokenPair(viewerID, viewerID+"@test.com", "Viewer", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(viewer): %v", err)
	}
	outsiderSessionTok, _, _, err := srv.userTokenService.GenerateTokenPair(outsiderID, outsiderID+"@test.com", "Outsider", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(outsider): %v", err)
	}
	agentJWT, err := srv.GenerateAgentToken(agStopped.ID, proj.ID, nil, AgentRoleFull, nil)
	if err != nil {
		t.Fatalf("GenerateAgentToken: %v", err)
	}

	dryBody := map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
		"dryRun":     true,
	}
	authzCases := []struct {
		name       string
		token      string
		wantPost   int
		wantLatest int
	}{
		// Permitted cases first (proves route is live and reachable).
		{"owner project-boundary UAT with project:update", ownerProjUpdateTok, http.StatusOK, http.StatusOK},
		{"owner hub-boundary UAT with project:update", ownerHubUpdateTok, http.StatusOK, http.StatusOK},
		// Denied cases.
		{"owner project-boundary UAT without project:update", ownerProjReadOnlyTok, http.StatusForbidden, http.StatusForbidden},
		{"owner hub-boundary UAT without project:update", ownerHubReadOnlyTok, http.StatusForbidden, http.StatusForbidden},
		{"owner project-boundary UAT for wrong project", ownerWrongProjTok, http.StatusForbidden, http.StatusForbidden},
		{"project-viewer session lacking project.update", viewerSessionTok, http.StatusForbidden, http.StatusForbidden},
		{"non-member user session", outsiderSessionTok, http.StatusForbidden, http.StatusForbidden},
		{"agent JWT", agentJWT, http.StatusForbidden, http.StatusForbidden},
	}
	for _, tc := range authzCases {
		rPost := doRequestWithToken(t, srv, tc.token, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", dryBody)
		if rPost.Code != tc.wantPost {
			t.Fatalf("authz POST %s: status=%d, want %d (body=%s)", tc.name, rPost.Code, tc.wantPost, rPost.Body.String())
		}
		rGet := doRequestWithToken(t, srv, tc.token, http.MethodGet, "/api/v1/projects/"+proj.ID+"/workspace-migrations/latest", nil)
		if rGet.Code != tc.wantLatest {
			t.Fatalf("authz GET latest %s: status=%d, want %d (body=%s)", tc.name, rGet.Code, tc.wantLatest, rGet.Body.String())
		}
	}

	// 5. Writer guards and start double-check while claim is held on another project.
	proj2 := &store.Project{
		ID:   uuid.New().String(),
		Name: "Guarded Project",
		Slug: "guarded-proj",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj2); err != nil {
		t.Fatalf("CreateProject proj2: %v", err)
	}
	claim := &store.ProjectWorkspaceMigration{
		ProjectID:     proj2.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateMoving,
		Step:          store.WorkspaceMigrationStateMoving,
	}
	if err := s.CreateProjectWorkspaceMigration(ctx, claim); err != nil {
		t.Fatalf("seed claim: %v", err)
	}

	// PATCH /projects/{id} -> 409 workspace_migration_in_progress.
	rec = doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+proj2.ID, map[string]any{"name": "Renamed"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("PATCH while claimed: status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	// POST /projects/{id}/shared-dirs -> 409.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj2.ID+"/shared-dirs", map[string]any{"name": "extra"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST shared-dirs while claimed: status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	// DELETE /projects/{id} -> 409.
	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+proj2.ID, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("DELETE project while claimed: status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	// Start double-check via beginStartDispatch -> ErrWorkspaceMigrationInProgress.
	ag2 := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "ag-2",
		Name:      "ag-2",
		ProjectID: proj2.ID,
		Phase:     string(state.PhaseStopped),
	}
	if err := s.CreateAgent(ctx, ag2); err != nil {
		t.Fatalf("CreateAgent ag2: %v", err)
	}
	if _, err := srv.beginStartDispatch(ctx, ag2); !errors.Is(err, store.ErrWorkspaceMigrationInProgress) {
		t.Fatalf("beginStartDispatch while claimed: err = %v, want ErrWorkspaceMigrationInProgress", err)
	}
	// Phase must have been rolled back from starting to stopped.
	gotAg2, err := s.GetAgent(ctx, ag2.ID)
	if err != nil || gotAg2.Phase != string(state.PhaseStopped) {
		t.Fatalf("ag2 phase after aborted start = (%q, %v), want stopped", gotAg2.Phase, err)
	}

	// HTTP-level POST /api/v1/agents/{id}/start and POST /api/v1/agents/{id}/reincarnate
	// while a workspace migration claim is active must both return 409 with
	// error.code == "workspace_migration_in_progress", leaving phase stopped.
	disp := newReincarnateTestDispatcher()
	rSrv, rStore, rProj, rBroker := setupReincarnateTestServer(t, disp)
	rAgent := newReincarnateTestAgent(t, rStore, rProj, rBroker, func(a *store.Agent) {
		a.Phase = string(state.PhaseStopped)
	})
	if err := rStore.CreateProjectWorkspaceMigration(ctx, &store.ProjectWorkspaceMigration{
		ProjectID:     rProj.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateMoving,
		Step:          store.WorkspaceMigrationStateMoving,
	}); err != nil {
		t.Fatalf("seed claim on rProj: %v", err)
	}

	var apiErrResp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	startRec := doRequest(t, rSrv, http.MethodPost, "/api/v1/agents/"+rAgent.ID+"/start", nil)
	if startRec.Code != http.StatusConflict {
		t.Fatalf("HTTP POST /agents/{id}/start while claimed: status=%d, want 409 (body=%s)", startRec.Code, startRec.Body.String())
	}
	if err := json.Unmarshal(startRec.Body.Bytes(), &apiErrResp); err != nil || apiErrResp.Error.Code != "workspace_migration_in_progress" {
		t.Fatalf("HTTP POST /agents/{id}/start error code = %q (err=%v, body=%s), want workspace_migration_in_progress", apiErrResp.Error.Code, err, startRec.Body.String())
	}
	gotRAg, err := rStore.GetAgent(ctx, rAgent.ID)
	if err != nil || gotRAg.Phase != string(state.PhaseStopped) {
		t.Fatalf("rAgent phase after HTTP start 409 = (%q, %v), want stopped", gotRAg.Phase, err)
	}

	apiErrResp.Error.Code = ""
	reincRec := doRequest(t, rSrv, http.MethodPost, "/api/v1/agents/"+rAgent.ID+"/reincarnate", ReincarnateAgentRequest{})
	if reincRec.Code != http.StatusConflict {
		t.Fatalf("HTTP POST /agents/{id}/reincarnate while claimed: status=%d, want 409 (body=%s)", reincRec.Code, reincRec.Body.String())
	}
	if err := json.Unmarshal(reincRec.Body.Bytes(), &apiErrResp); err != nil || apiErrResp.Error.Code != "workspace_migration_in_progress" {
		t.Fatalf("HTTP POST /agents/{id}/reincarnate error code = %q (err=%v, body=%s), want workspace_migration_in_progress", apiErrResp.Error.Code, err, reincRec.Body.String())
	}

	apiErrResp.Error.Code = ""
	patchRec := doRequest(t, rSrv, http.MethodPatch, "/api/v1/agents/"+rAgent.ID, map[string]any{
		"taskSummary": "blocked during migration",
	})
	if patchRec.Code != http.StatusConflict {
		t.Fatalf("HTTP PATCH /agents/{id} while claimed: status=%d, want 409 (body=%s)", patchRec.Code, patchRec.Body.String())
	}
	if err := json.Unmarshal(patchRec.Body.Bytes(), &apiErrResp); err != nil || apiErrResp.Error.Code != "workspace_migration_in_progress" {
		t.Fatalf("HTTP PATCH /agents/{id} error code = %q (err=%v, body=%s), want workspace_migration_in_progress", apiErrResp.Error.Code, err, patchRec.Body.String())
	}
	gotRAgAfterPatch, err := rStore.GetAgent(ctx, rAgent.ID)
	if err != nil || gotRAgAfterPatch.TaskSummary == "blocked during migration" {
		t.Fatalf("rAgent after blocked PATCH = (%+v, %v), expected taskSummary unchanged", gotRAgAfterPatch, err)
	}
}

func TestProjectWorkspaceMigration_RollbackOnFaults(t *testing.T) {
	ctx := context.Background()
	srv, rawStore, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnCommitProjectWorkspaceMigration: func(_ context.Context, _ store.WorkspaceMigrationCommitInput) (*store.Project, *store.ProjectWorkspaceMigration, error) {
				return nil, nil, errors.New("injected commit DB error")
			},
		}
	})
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Rollback Project",
		Slug: "rollback-proj",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := rawStore.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "keep.txt"), []byte("stay intact"), 0o644); err != nil {
		t.Fatalf("write keep.txt: %v", err)
	}

	// 1. Fault injected at Move -> rolls back cleanly to failed, workspace untouched.
	srv.workspaceMigrateTestMover = &failMoveMover{moveErr: errors.New("injected move error")}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST move-fault: status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	latest, err := rawStore.GetLatestProjectWorkspaceMigration(ctx, proj.ID)
	if err != nil || latest.State != store.WorkspaceMigrationStateFailed || latest.ErrorCode != "move_failed" {
		t.Fatalf("after move fault: latest=(%+v, %v), want failed/move_failed", latest, err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "keep.txt")); err != nil {
		t.Fatalf("workspace lost after move fault: %v", err)
	}

	// 2. Fault injected at Commit -> move succeeds, commit fails, rollback restores workspace!
	srv.workspaceMigrateTestMover = nil
	fault.Arm()

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST commit-fault: status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	latest, err = rawStore.GetLatestProjectWorkspaceMigration(ctx, proj.ID)
	if err != nil || latest.State != store.WorkspaceMigrationStateFailed || latest.ErrorCode != "commit_failed" {
		t.Fatalf("after commit fault: latest=(%+v, %v), want failed/commit_failed", latest, err)
	}
	// Workspace must be restored to original path and orig-workspace must be gone.
	got, err := os.ReadFile(filepath.Join(wsDir, "keep.txt"))
	if err != nil || string(got) != "stay intact" {
		t.Fatalf("workspace not restored after commit rollback: (%q, %v)", string(got), err)
	}
	destDir := filepath.Join(shareRoot, "projects", proj.ID, "shared-dirs", "orig-workspace")
	if _, err := os.Stat(destDir); !os.IsNotExist(err) {
		t.Fatalf("orig-workspace should be gone after rollback, err=%v", err)
	}
	// Claim must be released.
	if _, err := rawStore.GetActiveProjectWorkspaceMigration(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("claim not released after rollback: err=%v", err)
	}
}

// TestProjectWorkspaceMigration_DispatchMergePreservesMigratedConfig verifies
// that post-dispatch writes (updateAgentAfterDispatch and persistAcceptedLaunch)
// whose in-memory dispatch snapshot predates a committed workspace migration
// never overwrite Workspace, GitClone, or Branch on the freshly read row.
func TestProjectWorkspaceMigration_DispatchMergePreservesMigratedConfig(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	shareRoot := configureSharedStorageForMigrationTest(t, srv)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Dispatch Merge Project",
		Slug: "dispatch-merge-project",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	ag := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "ag-dispatch",
		Name:      "ag-dispatch",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		AppliedConfig: &store.AgentAppliedConfig{
			Image:     "img:before",
			Workspace: wsDir,
			Branch:    "old-branch",
		},
	}
	if err := s.CreateAgent(ctx, ag); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// Capture two pre-migration in-memory dispatch snapshots simulating
	// dispatches that began before CommitProjectWorkspaceMigration ran.
	snapForUpdate, err := s.GetAgent(ctx, ag.ID)
	if err != nil {
		t.Fatalf("GetAgent snap1: %v", err)
	}
	snapForUpdate.TaskSummary = "from-update-after-dispatch"
	snapForUpdate.AppliedConfig.Image = "img:after-update"

	snapForAccepted, err := s.GetAgent(ctx, ag.ID)
	if err != nil {
		t.Fatalf("GetAgent snap2: %v", err)
	}
	snapForAccepted.TaskSummary = "from-persist-accepted-launch"
	snapForAccepted.AppliedConfig.Image = "img:after-accepted"

	// Commit a workspace migration on the project (rewriting AppliedConfig to
	// GitClone with Workspace == "" and Branch == "", and bumping StateVersion).
	mig := &store.ProjectWorkspaceMigration{
		ProjectID:     proj.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateCommitting,
		Step:          store.WorkspaceMigrationStateCommitting,
	}
	if err := s.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
	}
	depth := 1
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, _, err := s.CommitProjectWorkspaceMigration(ctx, store.WorkspaceMigrationCommitInput{
		MigrationID: mig.ID,
		ProjectID:   proj.ID,
		GitRemote:   "github.com/org/repo",
		Labels: map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
			store.LabelCloneURL:      "https://github.com/org/repo.git",
			store.LabelSourceURL:     "github.com/org/repo",
			store.LabelDefaultBranch: "main",
		},
		AppendSharedDir: api.SharedDir{Name: "orig-workspace", ReadOnly: false},
		AgentGitClone: &api.GitCloneConfig{
			URL:    "https://github.com/org/repo.git",
			Branch: "main",
			Depth:  &depth,
		},
		FinalState:  store.WorkspaceMigrationStateCompleted,
		CompletedAt: &now,
	}); err != nil {
		t.Fatalf("CommitProjectWorkspaceMigration: %v", err)
	}

	assertMigratedConfigPreserved := func(label, wantImage, wantSummary string) {
		t.Helper()
		got, gErr := s.GetAgent(ctx, ag.ID)
		if gErr != nil {
			t.Fatalf("%s: GetAgent: %v", label, gErr)
		}
		if got.AppliedConfig == nil {
			t.Fatalf("%s: AppliedConfig is nil", label)
		}
		if got.AppliedConfig.Workspace != "" {
			t.Fatalf("%s: Workspace = %q, want empty", label, got.AppliedConfig.Workspace)
		}
		if got.AppliedConfig.Branch != "" {
			t.Fatalf("%s: Branch = %q, want empty", label, got.AppliedConfig.Branch)
		}
		if got.AppliedConfig.GitClone == nil || got.AppliedConfig.GitClone.URL != "https://github.com/org/repo.git" || got.AppliedConfig.GitClone.Branch != "main" {
			t.Fatalf("%s: GitClone = %+v, want https://github.com/org/repo.git@main", label, got.AppliedConfig.GitClone)
		}
		if got.AppliedConfig.Image != wantImage || got.TaskSummary != wantSummary {
			t.Fatalf("%s: non-workspace fields not merged: Image=%q (want %q), TaskSummary=%q (want %q)",
				label, got.AppliedConfig.Image, wantImage, got.TaskSummary, wantSummary)
		}
	}

	// Caller 1: updateAgentAfterDispatch (hits ErrVersionConflict, re-reads, merges).
	if err := srv.updateAgentAfterDispatch(ctx, snapForUpdate); err != nil {
		t.Fatalf("updateAgentAfterDispatch: %v", err)
	}
	assertMigratedConfigPreserved("updateAgentAfterDispatch", "img:after-update", "from-update-after-dispatch")

	// Caller 2: persistAcceptedLaunch (re-reads latest, merges via mergeDispatchedConfig).
	if _, err := srv.persistAcceptedLaunch(ctx, snapForAccepted); err != nil {
		t.Fatalf("persistAcceptedLaunch: %v", err)
	}
	assertMigratedConfigPreserved("persistAcceptedLaunch", "img:after-accepted", "from-persist-accepted-launch")

	// Direct nil-dst edge case: mergeDispatchedAppliedConfig must never carry
	// Workspace, Branch, or GitClone from src even when dst.AppliedConfig is nil.
	nilDst := &store.Agent{}
	mergeDispatchedAppliedConfig(nilDst, &store.Agent{
		AppliedConfig: &store.AgentAppliedConfig{
			Image:     "img:only",
			Workspace: "/stale/ws",
			Branch:    "stale-branch",
			GitClone:  &api.GitCloneConfig{URL: "https://stale.example/repo.git", Branch: "stale"},
		},
	})
	if nilDst.AppliedConfig == nil || nilDst.AppliedConfig.Image != "img:only" ||
		nilDst.AppliedConfig.Workspace != "" || nilDst.AppliedConfig.Branch != "" || nilDst.AppliedConfig.GitClone != nil {
		t.Fatalf("mergeDispatchedAppliedConfig with nil dst carried workspace fields: %+v", nilDst.AppliedConfig)
	}
}

// TestProjectWorkspaceMigration_AgentPatchInTxClaimGuard injects an active
// workspace migration claim AFTER applyAgentUpdate's fast-fail check (inside
// the write transaction hook) so the in-transaction row-locked guard is
// exercised directly and cannot be masked by the fast-fail path.
func TestProjectWorkspaceMigration_AgentPatchInTxClaimGuard(t *testing.T) {
	ctx := context.Background()
	var projID string
	var seeded bool
	srv, rawStore, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnWithTx: func(txCtx context.Context, fn func(tx store.Store) error) error {
				if !seeded && projID != "" {
					seeded = true
					if err := inner.CreateProjectWorkspaceMigration(txCtx, &store.ProjectWorkspaceMigration{
						ProjectID:     projID,
						FromMode:      string(store.SharingModeSharedPlain),
						ToMode:        string(store.SharingModeClonePerAgent),
						GitRemote:     "https://github.com/org/repo",
						DefaultBranch: "main",
						PreserveAs:    "orig-workspace",
						State:         store.WorkspaceMigrationStateMoving,
						Step:          store.WorkspaceMigrationStateMoving,
					}); err != nil {
						return err
					}
				}
				return inner.WithTx(txCtx, fn)
			},
		}
	})

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "InTx Patch Guard Project",
		Slug: "intx-patch-guard-project",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := rawStore.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	projID = proj.ID

	ag := &store.Agent{
		ID:          uuid.New().String(),
		Slug:        "ag-intx-patch",
		Name:        "ag-intx-patch",
		ProjectID:   proj.ID,
		Phase:       string(state.PhaseStopped),
		TaskSummary: "original-summary",
	}
	if err := rawStore.CreateAgent(ctx, ag); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// Arm the hook so no claim exists during the handler's fast-fail check,
	// then OnWithTx inserts the active claim right before the write transaction.
	fault.Arm()
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID, map[string]any{
		"taskSummary": "mutated-during-claim",
	})

	if !seeded {
		t.Fatalf("expected OnWithTx hook to fire after fast-fail check")
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("PATCH /agents/{id} with claim injected before tx: status=%d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	var apiErrResp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &apiErrResp); err != nil || apiErrResp.Error.Code != "workspace_migration_in_progress" {
		t.Fatalf("PATCH /agents/{id} error code = %q (err=%v, body=%s), want workspace_migration_in_progress", apiErrResp.Error.Code, err, rec.Body.String())
	}
	got, err := rawStore.GetAgent(ctx, ag.ID)
	if err != nil {
		t.Fatalf("GetAgent after rolled-back PATCH: %v", err)
	}
	if got.TaskSummary != "original-summary" {
		t.Fatalf("agent TaskSummary = %q, want %q (write should have rolled back)", got.TaskSummary, "original-summary")
	}
}

// TestProjectWorkspaceMigration_RunningKubernetesNFSv3Allowed verifies that the
// hub wires SupportedRunningRuntimesForStorage into workspaceMigrationService:
// a running Kubernetes agent on an NFSv3-configured hub gets a running_agents
// warning (not a block) and completes migration, while NFSv4.1 blocks it.
func TestProjectWorkspaceMigration_RunningKubernetesNFSv3Allowed(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "K8s NFSv3 Running Project",
		Slug: "k8s-nfsv3-running-project",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir wsDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "note.txt"), []byte("k8s-live"), 0o644); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}
	agK8s := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "ag-k8s",
		Name:      "ag-k8s",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		Runtime:   "kubernetes",
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDir,
			Image:     "scion-agent:test",
		},
	}
	if err := s.CreateAgent(ctx, agK8s); err != nil {
		t.Fatalf("CreateAgent agK8s: %v", err)
	}

	// Inline NFS share without PVName must block even for kubernetes.
	inlineRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if inlineRec.Code != http.StatusConflict {
		t.Fatalf("POST with k8s on inline NFS (no PVName): status=%d, want 409 (body=%s)", inlineRec.Code, inlineRec.Body.String())
	}

	// Configure claim-backed PVName for PVC subPath mounts.
	srv.config.ProjectStorageConfig.NFS.Shares[0].PVName = "scion-nfs-pv"

	// NFSv4.1 mount_options must block even for kubernetes with PVName.
	srv.config.ProjectStorageConfig.NFS.MountOptions = "vers=4.1,hard"
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST with k8s on NFSv4.1: status=%d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}

	// Default NFSv3 mount_options with PVName allows running kubernetes (warn only) and completes.
	srv.config.ProjectStorageConfig.NFS.MountOptions = ""
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
		"dryRun":     true,
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dryRun with k8s on NFSv3: status=%d, want 200 (body=%s)", dryRec.Code, dryRec.Body.String())
	}
	var dryResp struct {
		Preflight []workspacemigrate.PreflightCheck `json:"preflight"`
	}
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode dryRun: %v", err)
	}
	sawRunningWarn := false
	for _, c := range dryResp.Preflight {
		if c.Check == workspacemigrate.CheckRunningUnsupportedRuntime && c.Status == workspacemigrate.CheckStatusBlock {
			t.Fatalf("unexpected running_unsupported_runtime block for k8s on NFSv3: %+v", c)
		}
		if c.Check == workspacemigrate.CheckRunningAgents && c.Status == workspacemigrate.CheckStatusWarn {
			sawRunningWarn = true
		}
	}
	if !sawRunningWarn {
		t.Fatalf("expected running_agents warn in dryRun preflight, got %+v", dryResp.Preflight)
	}

	startRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if startRec.Code != http.StatusAccepted {
		t.Fatalf("POST migrate with k8s on NFSv3: status=%d, want 202 (body=%s)", startRec.Code, startRec.Body.String())
	}
	latest, err := s.GetLatestProjectWorkspaceMigration(ctx, proj.ID)
	if err != nil || latest.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("latest after k8s NFSv3 migration = (%+v, %v), want completed", latest, err)
	}
}

type workspaceCaptureDispatcher struct {
	*reincarnateTestDispatcher
	captured []*store.AgentAppliedConfig
}

func (d *workspaceCaptureDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if agent != nil && agent.AppliedConfig != nil {
		cp := *agent.AppliedConfig
		if agent.AppliedConfig.GitClone != nil {
			gc := *agent.AppliedConfig.GitClone
			cp.GitClone = &gc
		}
		d.captured = append(d.captured, &cp)
	} else {
		d.captured = append(d.captured, nil)
	}
	return d.reincarnateTestDispatcher.DispatchAgentStart(ctx, agent, task, resume)
}

// TestProjectWorkspaceMigration_StaleStartSnapshotRefreshesAcrossCommit
// verifies that when a start, restart, or create-claim dispatch holds a stale
// pre-migration agent snapshot across a committed (and released) workspace
// migration, the shared freshness helper refreshes AppliedConfig.{Workspace,
// Branch, GitClone} from the stored row before broker dispatch.
func TestProjectWorkspaceMigration_StaleStartSnapshotRefreshesAcrossCommit(t *testing.T) {
	ctx := context.Background()
	baseDisp := newReincarnateTestDispatcher()
	capDisp := &workspaceCaptureDispatcher{reincarnateTestDispatcher: baseDisp}
	rSrv, rStore, rProj, rBroker := setupReincarnateTestServer(t, baseDisp)
	rSrv.SetDispatcher(capDisp)

	rAgent := newReincarnateTestAgent(t, rStore, rProj, rBroker, func(a *store.Agent) {
		a.Phase = string(state.PhaseStopped)
		a.AppliedConfig = &store.AgentAppliedConfig{
			Image:     "scion-agent:test",
			Workspace: "/old/shared/workspace",
			Branch:    "old-branch",
		}
	})

	// Capture three stale pre-migration snapshots BEFORE migration commits.
	snapStart, err := rStore.GetAgent(ctx, rAgent.ID)
	if err != nil {
		t.Fatalf("GetAgent snapStart: %v", err)
	}
	snapRestart, err := rStore.GetAgent(ctx, rAgent.ID)
	if err != nil {
		t.Fatalf("GetAgent snapRestart: %v", err)
	}
	snapCreateClaim, err := rStore.GetAgent(ctx, rAgent.ID)
	if err != nil {
		t.Fatalf("GetAgent snapCreateClaim: %v", err)
	}

	// Commit a workspace migration (rewriting AppliedConfig to GitClone with
	// Workspace == "" and Branch == "", bumping state_version, and releasing the claim).
	mig := &store.ProjectWorkspaceMigration{
		ProjectID:     rProj.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateCommitting,
		Step:          store.WorkspaceMigrationStateCommitting,
	}
	if err := rStore.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
	}
	depth := 1
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, _, err := rStore.CommitProjectWorkspaceMigration(ctx, store.WorkspaceMigrationCommitInput{
		MigrationID: mig.ID,
		ProjectID:   rProj.ID,
		GitRemote:   "github.com/org/repo",
		Labels: map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
			store.LabelCloneURL:      "https://github.com/org/repo.git",
			store.LabelSourceURL:     "github.com/org/repo",
			store.LabelDefaultBranch: "main",
		},
		AppendSharedDir: api.SharedDir{Name: "orig-workspace", ReadOnly: false},
		AgentGitClone: &api.GitCloneConfig{
			URL:    "https://github.com/org/repo.git",
			Branch: "main",
			Depth:  &depth,
		},
		FinalState:  store.WorkspaceMigrationStateCompleted,
		CompletedAt: &now,
	}); err != nil {
		t.Fatalf("CommitProjectWorkspaceMigration: %v", err)
	}

	assertMigrated := func(label string, cfg *store.AgentAppliedConfig) {
		t.Helper()
		if cfg == nil {
			t.Fatalf("%s: dispatched AppliedConfig is nil", label)
		}
		if cfg.Workspace != "" {
			t.Fatalf("%s: dispatched Workspace = %q, want empty", label, cfg.Workspace)
		}
		if cfg.Branch != "" {
			t.Fatalf("%s: dispatched Branch = %q, want empty", label, cfg.Branch)
		}
		if cfg.GitClone == nil || cfg.GitClone.URL != "https://github.com/org/repo.git" || cfg.GitClone.Branch != "main" {
			t.Fatalf("%s: dispatched GitClone = %+v, want https://github.com/org/repo.git@main", label, cfg.GitClone)
		}
	}

	// Funnel 1: startAgentCore -> beginStartDispatch (covers HTTP start, resume,
	// DM wake, command-run wake, and create-existing-agent start/resume/recovery).
	if err := rSrv.startAgentCore(ctx, snapStart, StartOpts{Kind: store.StartClaimUser}); err != nil {
		t.Fatalf("startAgentCore with stale snapshot: %v", err)
	}
	if len(capDisp.captured) != 1 {
		t.Fatalf("expected 1 captured DispatchAgentStart, got %d", len(capDisp.captured))
	}
	assertMigrated("startAgentCore(beginStartDispatch)", capDisp.captured[0])

	// Funnel 2: startAgentCore with a pre-reserved capacity hold (restart start leg).
	if err := rStore.UpdateAgentStatus(ctx, rAgent.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}); err != nil {
		t.Fatalf("reset phase to stopped: %v", err)
	}
	sd := &startDispatch{s: rSrv, agent: snapRestart}
	if err := rSrv.startAgentCore(ctx, snapRestart, StartOpts{Kind: store.StartClaimRestart, Dispatch: sd}); err != nil {
		t.Fatalf("startAgentCore(restart) with stale snapshot: %v", err)
	}
	if len(capDisp.captured) != 2 {
		t.Fatalf("expected 2 captured DispatchAgentStart calls, got %d", len(capDisp.captured))
	}
	assertMigrated("startAgentCore(restart Dispatch!=nil)", capDisp.captured[1])

	// Funnel 3: createUnderClaim (covers env-submit finalize, workspace sync-to-finalize, and create).
	var seenInCreateClaim *store.AgentAppliedConfig
	if _, err := rSrv.createUnderClaim(ctx, snapCreateClaim, createClaimOpts{}, func(_ context.Context) (*CreateDispatchResult, error) {
		if snapCreateClaim.AppliedConfig != nil {
			cp := *snapCreateClaim.AppliedConfig
			if snapCreateClaim.AppliedConfig.GitClone != nil {
				gc := *snapCreateClaim.AppliedConfig.GitClone
				cp.GitClone = &gc
			}
			seenInCreateClaim = &cp
		}
		return &CreateDispatchResult{}, nil
	}); err != nil {
		t.Fatalf("createUnderClaim with stale snapshot: %v", err)
	}
	assertMigrated("createUnderClaim", seenInCreateClaim)
}

// TestProjectWorkspaceMigration_RunningDockerLinuxLocalAllowedAndDarwinNFSv4Blocked
// verifies ptone/scion#11012 end-to-end through the Hub HTTP handlers:
//   - a running Docker agent on a remote/unknown broker fails closed (409);
//   - a running Docker agent on a co-located darwin broker fails closed (409);
//   - a running Docker agent on Linux NFSv4.1 fails closed (409);
//   - a running Docker agent on a co-located Linux local broker is allowed
//     (dry-run emits warn: running_agents, real run completes, orig-workspace
//     keeps .scion with an empty agents/ dir, and agents/* move back to
//     ~/.scion/projects/<slug>/.scion/agents/).
func TestProjectWorkspaceMigration_RunningDockerLinuxLocalAllowedAndDarwinNFSv4Blocked(t *testing.T) {
	ctx := context.Background()
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	srv, s := testServer(t)
	srv.config.ProjectStorageConfig = &config.V1ProjectStorageConfig{
		Backend: config.WorkspaceStorageBackendLocal,
	}
	srv.workspaceMigrateSync = true
	srv.workspaceMigrateTestProbe = stubWorkspaceMigrateProbe{}
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Docker Linux Local Project",
		Slug: "docker-linux-local-proj",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	wsDir := filepath.Join(homeDir, ".scion", "projects", proj.Slug)
	if err := os.MkdirAll(filepath.Join(wsDir, ".scion", "agents", "ag-docker", "home"), 0o755); err != nil {
		t.Fatalf("mkdir wsDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "note.txt"), []byte("docker-live"), 0o644); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".scion", "settings.yaml"), []byte("schema_version: '1'\n"), 0o644); err != nil {
		t.Fatalf("write settings.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".scion", "agents", "ag-docker", "home", "token.txt"), []byte("secret-tok"), 0o644); err != nil {
		t.Fatalf("write token.txt: %v", err)
	}

	embeddedBrokerID := "broker-embedded-1"
	remoteBrokerID := "broker-remote-1"
	srv.SetEmbeddedBrokerID(embeddedBrokerID)

	agDocker := &store.Agent{
		ID:              uuid.New().String(),
		Slug:            "ag-docker",
		Name:            "ag-docker",
		ProjectID:       proj.ID,
		Phase:           string(state.PhaseRunning),
		Runtime:         "docker",
		RuntimeBrokerID: remoteBrokerID,
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDir,
			Image:     "scion-agent:test",
		},
	}
	if err := s.CreateAgent(ctx, agDocker); err != nil {
		t.Fatalf("CreateAgent agDocker: %v", err)
	}

	// 1. Remote broker (unknown host OS) must block with 409 running_unsupported_runtime.
	srv.workspaceMigrateTestHostOS = "linux"
	remoteRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if remoteRec.Code != http.StatusConflict {
		t.Fatalf("POST with docker on remote broker: status=%d, want 409 (body=%s)", remoteRec.Code, remoteRec.Body.String())
	}
	var blockResp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(remoteRec.Body.Bytes(), &blockResp); err != nil || blockResp.Code != workspacemigrate.CheckRunningUnsupportedRuntime {
		t.Fatalf("remote broker block code = %q (err=%v), want %q", blockResp.Code, err, workspacemigrate.CheckRunningUnsupportedRuntime)
	}

	// Point agent at the hub's co-located embedded broker.
	agDocker.RuntimeBrokerID = embeddedBrokerID
	if err := s.UpdateAgent(ctx, agDocker); err != nil {
		t.Fatalf("UpdateAgent agDocker broker: %v", err)
	}

	// 2. Co-located darwin broker must block with 409 running_unsupported_runtime.
	srv.workspaceMigrateTestHostOS = "darwin"
	darwinRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if darwinRec.Code != http.StatusConflict {
		t.Fatalf("POST with docker on darwin local: status=%d, want 409 (body=%s)", darwinRec.Code, darwinRec.Body.String())
	}
	blockResp.Code = ""
	if err := json.Unmarshal(darwinRec.Body.Bytes(), &blockResp); err != nil || blockResp.Code != workspacemigrate.CheckRunningUnsupportedRuntime {
		t.Fatalf("darwin local block code = %q (err=%v), want %q", blockResp.Code, err, workspacemigrate.CheckRunningUnsupportedRuntime)
	}

	// 3. Co-located Linux broker on NFSv4.1 must block with 409 running_unsupported_runtime.
	srv.workspaceMigrateTestHostOS = "linux"
	nfsMountRoot := t.TempDir()
	srv.config.ProjectStorageConfig = &config.V1ProjectStorageConfig{
		Backend: config.WorkspaceStorageBackendNFS,
		NFS: &config.V1NFSConfig{
			MountRoot:    nfsMountRoot,
			MountOptions: "vers=4.1,hard",
			Shares:       []config.V1NFSShare{{ID: "primary", Server: "127.0.0.1", Export: "/export"}},
		},
	}
	nfsv4Rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if nfsv4Rec.Code != http.StatusConflict {
		t.Fatalf("POST with docker on Linux NFSv4.1: status=%d, want 409 (body=%s)", nfsv4Rec.Code, nfsv4Rec.Body.String())
	}
	blockResp.Code = ""
	if err := json.Unmarshal(nfsv4Rec.Body.Bytes(), &blockResp); err != nil || blockResp.Code != workspacemigrate.CheckRunningUnsupportedRuntime {
		t.Fatalf("Linux NFSv4.1 block code = %q (err=%v), want %q", blockResp.Code, err, workspacemigrate.CheckRunningUnsupportedRuntime)
	}

	// 4. Co-located Linux broker on local backend: dry-run emits warn: running_agents (no block).
	srv.config.ProjectStorageConfig = &config.V1ProjectStorageConfig{
		Backend: config.WorkspaceStorageBackendLocal,
	}
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
		"dryRun":     true,
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dryRun with docker on Linux local: status=%d, want 200 (body=%s)", dryRec.Code, dryRec.Body.String())
	}
	var dryResp struct {
		Preflight []workspacemigrate.PreflightCheck `json:"preflight"`
	}
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode dryRun: %v", err)
	}
	sawRunningWarn := false
	for _, c := range dryResp.Preflight {
		if c.Check == workspacemigrate.CheckRunningUnsupportedRuntime && c.Status == workspacemigrate.CheckStatusBlock {
			t.Fatalf("unexpected running_unsupported_runtime block for docker on Linux local: %+v", c)
		}
		if c.Check == workspacemigrate.CheckRunningAgents && c.Status == workspacemigrate.CheckStatusWarn {
			sawRunningWarn = true
		}
	}
	if !sawRunningWarn {
		t.Fatalf("expected running_agents warn in dryRun preflight, got %+v", dryResp.Preflight)
	}

	// 5. Real run completes and preserves always-copy .scion + empty orig-workspace/.scion/agents.
	startRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if startRec.Code != http.StatusAccepted {
		t.Fatalf("POST migrate with docker on Linux local: status=%d, want 202 (body=%s)", startRec.Code, startRec.Body.String())
	}
	latest, err := s.GetLatestProjectWorkspaceMigration(ctx, proj.ID)
	if err != nil || latest.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("latest after docker Linux local migration = (%+v, %v), want completed", latest, err)
	}

	destDir, err := projectRecordSharedDirPath(proj, workspacemigrate.DefaultPreserveAs)
	if err != nil {
		t.Fatalf("projectRecordSharedDirPath: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(destDir, "note.txt")); err != nil || string(data) != "docker-live" {
		t.Fatalf("orig-workspace/note.txt = (%q, %v), want docker-live", string(data), err)
	}
	if _, err := os.Stat(filepath.Join(destDir, ".scion", "settings.yaml")); err != nil {
		t.Fatalf("orig-workspace/.scion/settings.yaml missing: %v", err)
	}
	destAgentsEntries, err := os.ReadDir(filepath.Join(destDir, ".scion", "agents"))
	if err != nil {
		t.Fatalf("readdir orig-workspace/.scion/agents: %v", err)
	}
	if len(destAgentsEntries) != 0 {
		t.Fatalf("orig-workspace/.scion/agents must be empty, got %d entries", len(destAgentsEntries))
	}
	if data, err := os.ReadFile(filepath.Join(wsDir, ".scion", "agents", "ag-docker", "home", "token.txt")); err != nil || string(data) != "secret-tok" {
		t.Fatalf("restored agent token = (%q, %v), want secret-tok", string(data), err)
	}
}

func TestProjectWorkspaceMigration_GitSharedProjectFullFlow(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	srv, s := testServer(t)
	srv.workstation = true
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	// Use the REAL hub git probe (not the stub) against a local bare repo.
	srv.workspaceMigrateTestProbe = nil
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	backend := secret.NewLocalBackend(s, "wm-git-hub", "wm-git-secret")
	srv.SetSecretBackend(backend)

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	// Build a local bare repo with one commit on main, served over local TLS.
	httpRoot := t.TempDir()
	bareDir := filepath.Join(httpRoot, "org", "repo.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatalf("mkdir bareDir: %v", err)
	}
	runGit(bareDir, "init", "--bare", "-b", "main")

	seedDir := t.TempDir()
	runGit(seedDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(seedDir, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	runGit(seedDir, "add", "app.txt")
	runGit(seedDir, "commit", "-m", "initial commit")
	runGit(seedDir, "remote", "add", "origin", "file://"+bareDir)
	runGit(seedDir, "push", "-u", "origin", "main")
	runGit(bareDir, "update-server-info")

	const projToken = "wm-project-token-123"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+projToken))
	requireToken := true
	files := http.FileServer(http.Dir(httpRoot))
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requireToken && r.Header.Get("Authorization") != wantAuth {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(tlsSrv.Close)

	caDir := t.TempDir()
	caFile := filepath.Join(caDir, "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw}), 0o600); err != nil {
		t.Fatalf("write ca.pem: %v", err)
	}
	t.Setenv("GIT_SSL_CAINFO", caFile)

	remoteURL := tlsSrv.URL + "/org/repo.git"
	normRemote := util.NormalizeGitRemote(remoteURL)

	// Create a git shared-workspace project.
	proj := &store.Project{
		ID:        uuid.New().String(),
		Name:      "Git Shared Project",
		Slug:      "git-shared-proj",
		GitRemote: normRemote,
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
			store.LabelWorkspaceMode: store.WorkspaceModeShared,
			store.LabelCloneURL:      remoteURL,
			store.LabelDefaultBranch: "main",
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Provision the shared workspace as a git clone with dirty files and 2 unpushed commits.
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(filepath.Dir(wsDir), 0o755); err != nil {
		t.Fatalf("mkdir ws parent: %v", err)
	}
	runGit(filepath.Dir(wsDir), "clone", "file://"+bareDir, wsDir)
	for _, msg := range []string{"unpushed-1", "unpushed-2"} {
		if err := os.WriteFile(filepath.Join(wsDir, "app.txt"), []byte(msg+"\n"), 0o644); err != nil {
			t.Fatalf("write app.txt: %v", err)
		}
		runGit(wsDir, "add", "app.txt")
		runGit(wsDir, "commit", "-m", msg)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "app.txt"), []byte("dirty-work-in-progress\n"), 0o644); err != nil {
		t.Fatalf("write dirty app.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "untracked.log"), []byte("keep me\n"), 0o644); err != nil {
		t.Fatalf("write untracked.log: %v", err)
	}

	// 1. Auth required + no project secret + no user secret -> 409 remote_unreachable.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("no credentials: status=%d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	var blockResp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &blockResp); err != nil || blockResp.Code != workspacemigrate.CheckRemoteUnreachable {
		t.Fatalf("no credentials block code = %q, want %q (body=%s)", blockResp.Code, workspacemigrate.CheckRemoteUnreachable, rec.Body.String())
	}

	// 2a. User-scope GITHUB_TOKEN on a NON-ALLOWED host (default github.com !=
	//     127.0.0.1:<port>) must still BLOCK with remote_unreachable.
	if _, _, err := backend.Set(ctx, &secret.SetSecretInput{
		Name: "GITHUB_TOKEN", Value: "user-only-token", SecretType: store.SecretTypeEnvironment,
		Target: "GITHUB_TOKEN", Scope: store.ScopeUser, ScopeID: DevUserID,
		CreatedBy: DevUserID, UpdatedBy: DevUserID,
	}); err != nil {
		t.Fatalf("set user secret: %v", err)
	}
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("user-secret non-allowed host: status=%d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	blockResp.Code = ""
	if err := json.Unmarshal(rec.Body.Bytes(), &blockResp); err != nil || blockResp.Code != workspacemigrate.CheckRemoteUnreachable {
		t.Fatalf("user-secret non-allowed host code = %q, want %q", blockResp.Code, workspacemigrate.CheckRemoteUnreachable)
	}

	// 2b. Once tlsSrv.URL is the configured GitHub host, HTTP 401 with user-scope
	//     GITHUB_TOKEN (no project secret) warns credentials_unverified (not blocked!).
	srv.config.GitHubAppConfig.APIBaseURL = tlsSrv.URL
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"dryRun":     true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("user-secret dryRun: status=%d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var dryResp struct {
		Preflight []workspacemigrate.PreflightCheck `json:"preflight"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode user-secret dryRun: %v", err)
	}
	foundUnverified := false
	for _, c := range dryResp.Preflight {
		if c.Status == workspacemigrate.CheckStatusBlock {
			t.Fatalf("unexpected block with user-scope secret: %+v", c)
		}
		if c.Check == workspacemigrate.CheckCredentialsUnverified && c.Status == workspacemigrate.CheckStatusWarn {
			foundUnverified = true
		}
	}
	if !foundUnverified {
		t.Fatalf("expected credentials_unverified warn, got %+v", dryResp.Preflight)
	}

	// 2c. Transport failure (connection refused) on an ALLOWED host with a
	//     user-scope secret must still BLOCK with remote_unreachable, never warn.
	deadSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	deadURL := deadSrv.URL + "/org/repo.git"
	deadSrv.Close()
	deadProbe := &hubWorkspaceMigrationGitProbe{srv: srv}
	origAPIBase := srv.config.GitHubAppConfig.APIBaseURL
	srv.config.GitHubAppConfig.APIBaseURL = deadSrv.URL
	deadRes, deadErr := deadProbe.ProbeRemote(ctx, workspacemigrate.RemoteProbeInput{
		Project:          proj,
		InitiatorID:      DevUserID,
		RemoteURL:        deadURL,
		NormalizedRemote: util.NormalizeGitRemote(deadURL),
		Branch:           "main",
	})
	srv.config.GitHubAppConfig.APIBaseURL = origAPIBase
	if deadErr != nil {
		t.Fatalf("deadProbe.ProbeRemote err: %v", deadErr)
	}
	if deadRes.Reachable || deadRes.CredentialsUnverified {
		t.Fatalf("connection refused on allowed host = %+v, want Reachable=false CredentialsUnverified=false", deadRes)
	}

	// 3. Add project-scope GITHUB_TOKEN so authenticated ls-remote succeeds.
	if _, _, err := backend.Set(ctx, &secret.SetSecretInput{
		Name: "GITHUB_TOKEN", Value: projToken, SecretType: store.SecretTypeEnvironment,
		Target: "GITHUB_TOKEN", Scope: store.ScopeProject, ScopeID: proj.ID,
		CreatedBy: DevUserID, UpdatedBy: DevUserID,
	}); err != nil {
		t.Fatalf("set project secret: %v", err)
	}

	// 4. Missing branch -> 409 branch_missing.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode":    "clone-per-agent",
		"defaultBranch": "no-such-branch",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("missing branch: status=%d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	blockResp.Code = ""
	if err := json.Unmarshal(rec.Body.Bytes(), &blockResp); err != nil || blockResp.Code != workspacemigrate.CheckBranchMissing {
		t.Fatalf("missing branch code = %q, want %q", blockResp.Code, workspacemigrate.CheckBranchMissing)
	}

	// 5. Mismatched gitRemote -> 409 remote_invalid.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/other/repo",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("mismatched remote: status=%d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	blockResp.Code = ""
	if err := json.Unmarshal(rec.Body.Bytes(), &blockResp); err != nil || blockResp.Code != workspacemigrate.CheckRemoteInvalid {
		t.Fatalf("mismatched remote code = %q, want %q", blockResp.Code, workspacemigrate.CheckRemoteInvalid)
	}

	// 6. Dry-run with omitted gitRemote and omitted defaultBranch reports
	//    uncommitted_changes and unpushed_commits warnings and no blocks.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"dryRun":     true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("git dryRun: status=%d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	dryResp.Preflight = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode git dryRun: %v", err)
	}
	warns := map[string]string{}
	for _, c := range dryResp.Preflight {
		if c.Status == workspacemigrate.CheckStatusBlock {
			t.Fatalf("unexpected block in git dryRun: %+v", c)
		}
		if c.Status == workspacemigrate.CheckStatusWarn {
			warns[c.Check] = c.Detail
		}
	}
	if !strings.Contains(warns[workspacemigrate.CheckUncommittedChanges], "2 uncommitted") {
		t.Fatalf("uncommitted_changes warn = %q, want count 2", warns[workspacemigrate.CheckUncommittedChanges])
	}
	if !strings.Contains(warns[workspacemigrate.CheckUnpushedCommits], "2 unpushed") {
		t.Fatalf("unpushed_commits warn = %q, want count 2", warns[workspacemigrate.CheckUnpushedCommits])
	}

	// 7. Execute migration -> 202 -> completed.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST git migrate: status=%d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	latest, err := s.GetLatestProjectWorkspaceMigration(ctx, proj.ID)
	if err != nil || latest.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("latest migration = (%+v, %v), want completed", latest, err)
	}

	// Verify orig-workspace holds byte-identical content including .git, dirty
	// file, untracked file, and both unpushed commits, while remote was NOT pushed.
	destDir := filepath.Join(shareRoot, "projects", proj.ID, "shared-dirs", "orig-workspace")
	if b, err := os.ReadFile(filepath.Join(destDir, "app.txt")); err != nil || string(b) != "dirty-work-in-progress\n" {
		t.Fatalf("orig-workspace/app.txt = (%q, %v)", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(destDir, "untracked.log")); err != nil || string(b) != "keep me\n" {
		t.Fatalf("orig-workspace/untracked.log = (%q, %v)", string(b), err)
	}
	if _, err := os.Stat(filepath.Join(destDir, ".git", "HEAD")); err != nil {
		t.Fatalf("orig-workspace/.git missing: %v", err)
	}
	if gotCount := runGit(destDir, "rev-list", "--count", "HEAD"); gotCount != "3" {
		t.Fatalf("orig-workspace commit count = %q, want 3 (1 pushed + 2 unpushed)", gotCount)
	}
	if remoteCount := runGit(bareDir, "rev-list", "--count", "refs/heads/main"); remoteCount != "1" {
		t.Fatalf("remote bare repo commit count = %q, want 1 (nothing must be pushed)", remoteCount)
	}

	// Verify project transitioned to clone-per-agent and a newly created agent's
	// applied config clones the remote.
	migratedProj, err := s.GetProject(ctx, proj.ID)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	if migratedProj.SharingMode() != store.SharingModeClonePerAgent {
		t.Fatalf("SharingMode = %q, want clone-per-agent", migratedProj.SharingMode())
	}
	newAg := &store.Agent{
		ID:            uuid.New().String(),
		Slug:          "post-migrate-agent",
		Name:          "post-migrate-agent",
		ProjectID:     migratedProj.ID,
		AppliedConfig: &store.AgentAppliedConfig{},
	}
	if err := srv.populateAgentConfig(ctx, newAg, migratedProj, nil); err != nil {
		t.Fatalf("populateAgentConfig on migrated project: %v", err)
	}
	if newAg.AppliedConfig.Workspace != "" || newAg.AppliedConfig.GitClone == nil ||
		newAg.AppliedConfig.GitClone.URL != remoteURL || newAg.AppliedConfig.GitClone.Branch != "main" {
		t.Fatalf("new agent AppliedConfig = %+v (GitClone=%+v), want clone of %s@main",
			newAg.AppliedConfig, newAg.AppliedConfig.GitClone, remoteURL)
	}
}

func TestDeriveWorkspaceMigrationGitConfig_SSHCredentialsAndHostPort(t *testing.T) {
	// (a) Schemeless host:port/org/repo must NOT be misclassified as SSH.
	norm, labels, cloneCfg := deriveWorkspaceMigrationGitConfig("git.example.com:8443/org/repo", "main")
	if norm != "git.example.com:8443/org/repo" {
		t.Fatalf("host:port norm = %q, want git.example.com:8443/org/repo", norm)
	}
	if labels[store.LabelCloneURL] != "https://git.example.com:8443/org/repo.git" {
		t.Fatalf("host:port LabelCloneURL = %q, want https://git.example.com:8443/org/repo.git", labels[store.LabelCloneURL])
	}
	if cloneCfg == nil || cloneCfg.URL != "https://git.example.com:8443/org/repo.git" {
		t.Fatalf("host:port GitClone.URL = %+v, want https://git.example.com:8443/org/repo.git", cloneCfg)
	}

	// (b) ssh:// URL with embedded password must strip password everywhere.
	_, sshLabels, sshCloneCfg := deriveWorkspaceMigrationGitConfig("ssh://git:supersecret@github.com/org/repo.git", "main")
	for k, v := range sshLabels {
		if strings.Contains(v, "supersecret") {
			t.Fatalf("SSH secret leaked into label %s = %q", k, v)
		}
	}
	if sshLabels[store.LabelCloneURL] != "ssh://git@github.com/org/repo.git" {
		t.Fatalf("SSH LabelCloneURL = %q, want ssh://git@github.com/org/repo.git", sshLabels[store.LabelCloneURL])
	}
	if sshCloneCfg == nil || sshCloneCfg.URL != "ssh://git@github.com/org/repo.git" || strings.Contains(sshCloneCfg.URL, "supersecret") {
		t.Fatalf("SSH GitClone.URL = %+v, want ssh://git@github.com/org/repo.git without secret", sshCloneCfg)
	}

	// (c) Uppercase SSH:// scheme is lowercased and credentials are stripped.
	_, upperLabels, upperCloneCfg := deriveWorkspaceMigrationGitConfig("SSH://git:supersecret@github.com/org/repo.git", "main")
	if upperLabels[store.LabelCloneURL] != "ssh://git@github.com/org/repo.git" || upperCloneCfg.URL != "ssh://git@github.com/org/repo.git" {
		t.Fatalf("uppercase SSH:// = (%q, %+v), want ssh://git@github.com/org/repo.git", upperLabels[store.LabelCloneURL], upperCloneCfg)
	}

	// (d) SCP-style SSH remote is preserved as SSH.
	_, scpLabels, scpCloneCfg := deriveWorkspaceMigrationGitConfig("git@github.com:org/repo.git", "main")
	if scpLabels[store.LabelCloneURL] != "git@github.com:org/repo.git" || scpCloneCfg.URL != "git@github.com:org/repo.git" {
		t.Fatalf("SCP SSH = (%q, %+v), want git@github.com:org/repo.git", scpLabels[store.LabelCloneURL], scpCloneCfg)
	}
}

func TestIsLsRemoteAuthOrPrivateRepoError(t *testing.T) {
	authCases := []string{
		"fatal: Authentication failed for 'https://github.com/org/repo.git/'",
		"fatal: could not read Username for 'https://github.com': terminal prompts disabled",
		"remote: Repository not found.",
		"fatal: unable to access 'https://github.com/org/repo.git/': The requested URL returned error: 401",
		"fatal: unable to access 'https://github.com/org/repo.git/': The requested URL returned error: 403",
		"Permission denied (publickey).",
		// Multi-line GitLab-style banner preceding fatal auth error.
		"remote: Warning: notice banner\nremote: HTTP Basic: Access denied. If a password was provided...\nfatal: Authentication failed for 'https://gitlab.com/org/repo.git/'\n",
	}
	for _, msg := range authCases {
		if !isLsRemoteAuthOrPrivateRepoError(msg) {
			t.Errorf("isLsRemoteAuthOrPrivateRepoError(%q) = false, want true", msg)
		}
	}

	transportCases := []string{
		"",
		"fatal: unable to access 'https://githbu.com/org/repo.git/': Could not resolve host: githbu.com",
		"fatal: unable to access 'https://127.0.0.1:9999/org/repo.git/': Failed to connect to 127.0.0.1 port 9999: Connection refused",
		"fatal: unable to access 'https://github.com/org/repo.git/': SSL certificate problem: self-signed certificate",
		"fatal: unable to access 'https://github.com/org/repo.git/': The requested URL returned error: 502",
		"context deadline exceeded",
		// Multi-line banner preceding transport failure must still block.
		"remote: proxy banner\nfatal: unable to access 'https://gitlab.com/org/repo.git/': Could not resolve host: gitlab.com\n",
	}
	for _, msg := range transportCases {
		if isLsRemoteAuthOrPrivateRepoError(msg) {
			t.Errorf("isLsRemoteAuthOrPrivateRepoError(%q) = true, want false", msg)
		}
	}
}

func TestHasUserScopeGitSecret_FiltersNonProvisionSecretType(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	backend := secret.NewLocalBackend(s, "wm-type-hub", "wm-type-secret")
	srv.SetSecretBackend(backend)

	proj := &store.Project{
		ID:        uuid.New().String(),
		GitRemote: "github.com/org/repo",
		CreatedBy: DevUserID,
	}

	// Internal secret type must NOT qualify as a user-scope git credential.
	if _, _, err := backend.Set(ctx, &secret.SetSecretInput{
		Name: "GITHUB_TOKEN", Value: "internal-val", SecretType: store.SecretTypeInternal,
		Target: "GITHUB_TOKEN", Scope: store.ScopeUser, ScopeID: DevUserID,
		CreatedBy: DevUserID, UpdatedBy: DevUserID,
	}); err != nil {
		t.Fatalf("set internal secret: %v", err)
	}
	if srv.hasUserScopeGitSecret(ctx, proj, DevUserID) {
		t.Fatalf("hasUserScopeGitSecret = true for internal secret type, want false")
	}

	// Environment secret type qualifies on an allowed host.
	if _, _, err := backend.Set(ctx, &secret.SetSecretInput{
		Name: "GITHUB_TOKEN", Value: "env-val", SecretType: store.SecretTypeEnvironment,
		Target: "GITHUB_TOKEN", Scope: store.ScopeUser, ScopeID: DevUserID,
		CreatedBy: DevUserID, UpdatedBy: DevUserID,
	}); err != nil {
		t.Fatalf("set environment secret: %v", err)
	}
	if !srv.hasUserScopeGitSecret(ctx, proj, DevUserID) {
		t.Fatalf("hasUserScopeGitSecret = false for environment secret on allowed host, want true")
	}
}

func TestProjectWorkspaceMigration_LegacyProjectTokenHostBoundary(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	srv, s := testServer(t)
	// Workstation mode allows loopback so destination vetting does not short-circuit
	// the probe, isolating legacy project GITHUB_TOKEN host scoping.
	srv.workstation = true
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	srv.workspaceMigrateTestProbe = nil
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	backend := secret.NewLocalBackend(s, "wm-h1-hub", "wm-h1-secret")
	srv.SetSecretBackend(backend)

	proj := &store.Project{
		ID:        uuid.New().String(),
		Name:      "Non-Git With Token",
		Slug:      "nongit-with-token",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	const projectTok = "project-secret-do-not-send-to-other-host"
	if _, _, err := backend.Set(ctx, &secret.SetSecretInput{
		Name: "GITHUB_TOKEN", Value: projectTok, SecretType: store.SecretTypeEnvironment,
		Target: "GITHUB_TOKEN", Scope: store.ScopeProject, ScopeID: proj.ID,
		CreatedBy: DevUserID, UpdatedBy: DevUserID,
	}); err != nil {
		t.Fatalf("set project GITHUB_TOKEN: %v", err)
	}

	var mu sync.Mutex
	var authSeen []string
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Authorization"); h != "" {
			mu.Lock()
			authSeen = append(authSeen, h)
			mu.Unlock()
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(tlsSrv.Close)

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw}), 0o600); err != nil {
		t.Fatalf("write ca.pem: %v", err)
	}
	t.Setenv("GIT_SSL_CAINFO", caFile)

	// 1. Default configured GitHub host is github.com; caller supplies a non-GitHub
	//    remote on a non-git project. No Authorization header may be offered.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  tlsSrv.URL + "/org/repo.git",
		"dryRun":     true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("dryRun non-GitHub host: status=%d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	mu.Lock()
	gotAuth := append([]string(nil), authSeen...)
	mu.Unlock()
	if len(gotAuth) != 0 {
		t.Fatalf("legacy project GITHUB_TOKEN was offered to non-GitHub host: auth headers = %v", gotAuth)
	}

	// 2. When the remote matches the configured GitHub host, the project token IS offered.
	srv.config.GitHubAppConfig.APIBaseURL = tlsSrv.URL
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  tlsSrv.URL + "/org/repo.git",
		"dryRun":     true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("dryRun configured GitHub host: status=%d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	mu.Lock()
	gotAuth = append([]string(nil), authSeen...)
	mu.Unlock()
	if len(gotAuth) == 0 {
		t.Fatalf("expected project GITHUB_TOKEN to be offered when destination matches configured GitHub host")
	}
}

func TestProjectWorkspaceMigration_HostedDestinationVetting(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	srv, s := testServer(t)
	// Hosted mode (workstation=false).
	srv.workstation = false
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	srv.workspaceMigrateTestProbe = nil
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	proj := &store.Project{
		ID:        uuid.New().String(),
		Name:      "Hosted Non-Git",
		Slug:      "hosted-nongit",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	// Build a local bare repo served over local TLS.
	httpRoot := t.TempDir()
	bareDir := filepath.Join(httpRoot, "org", "repo.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit(bareDir, "init", "--bare", "-b", "main")
	seedDir := t.TempDir()
	runGit(seedDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(seedDir, "f.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seedDir, "add", "f.txt")
	runGit(seedDir, "commit", "-m", "init")
	runGit(seedDir, "remote", "add", "origin", "file://"+bareDir)
	runGit(seedDir, "push", "-u", "origin", "main")
	runGit(bareDir, "update-server-info")

	var mu sync.Mutex
	hits := 0
	files := http.FileServer(http.Dir(httpRoot))
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(tlsSrv.Close)

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", caFile)

	blockedRemotes := []string{
		tlsSrv.URL + "/org/repo.git",
		"https://[::1]:8443/org/repo.git",
		"https://169.254.169.254/org/repo.git",
		"https://10.0.0.1/org/repo.git",
		"https://192.168.1.10/org/repo.git",
		"https://172.16.0.5/org/repo.git",
		"https://localhost/org/repo.git",
		"https://metadata.internal.invalid/org/repo.git",
		"ssh://git@127.0.0.1/org/repo.git",
		"git@10.0.0.1:org/repo.git",
	}

	for _, remote := range blockedRemotes {
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
			"targetMode": "clone-per-agent",
			"gitRemote":  remote,
		})
		if rec.Code != http.StatusConflict {
			t.Fatalf("hosted remote %q: status=%d, want 409 (body=%s)", remote, rec.Code, rec.Body.String())
		}
		var resp struct {
			Code      string                            `json:"code"`
			Preflight []workspacemigrate.PreflightCheck `json:"preflight"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode hosted %q: %v", remote, err)
		}
		if resp.Code != workspacemigrate.CheckRemoteUnreachable {
			t.Fatalf("hosted remote %q: code=%q, want %q", remote, resp.Code, workspacemigrate.CheckRemoteUnreachable)
		}
		for _, c := range resp.Preflight {
			if c.Check == workspacemigrate.CheckRemoteUnreachable {
				if c.Detail != "remote unreachable" {
					t.Fatalf("hosted remote %q: detail=%q, want fixed category %q", remote, c.Detail, "remote unreachable")
				}
			}
		}
	}

	mu.Lock()
	hostedHits := hits
	mu.Unlock()
	if hostedHits != 0 {
		t.Fatalf("hosted destination vetting allowed %d outbound HTTP hit(s) to loopback TLS server, want 0", hostedHits)
	}

	// On a workstation hub, local loopback remote is allowed and reaches the bare repo.
	srv.workstation = true
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  tlsSrv.URL + "/org/repo.git",
		"dryRun":     true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("workstation dryRun loopback: status=%d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var dryResp struct {
		Preflight []workspacemigrate.PreflightCheck `json:"preflight"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode workstation dryRun: %v", err)
	}
	for _, c := range dryResp.Preflight {
		if c.Status == workspacemigrate.CheckStatusBlock {
			t.Fatalf("workstation loopback unexpectedly blocked: %+v", c)
		}
	}
	mu.Lock()
	wsHits := hits
	mu.Unlock()
	if wsHits == 0 {
		t.Fatalf("expected workstation hub to probe local bare repo, got 0 hits")
	}
}

// TestWorkspaceMigrationGitProbe_SSHStoreErrorScrubbed verifies that unexpected
// store/DB errors during SSH probe setup are returned as internal errors rather
// than copied verbatim into RemoteProbeResult.Detail, while known SSH policy
// sentinels keep their fixed user-facing messages.
func TestWorkspaceMigrationGitProbe_SSHStoreErrorScrubbed(t *testing.T) {
	ctx := context.Background()
	rawDBErr := errors.New("sqlite3: unable to open database file /var/lib/scion/hub.db")
	srv, s := testServer(t)
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetProjectGitSSHKey: func(_ context.Context, _ string) (*store.ProjectGitSSHKey, error) {
				return nil, rawDBErr
			},
		}
	})
	srv.workstation = true
	setServerExperimentDefault(t, srv, experiments.ProjectSSHKey, true)

	proj := &store.Project{
		ID:        uuid.New().String(),
		Slug:      "ssh-fault-proj",
		Name:      "SSH Fault Project",
		GitRemote: "github.com/org/repo",
		Labels:    map[string]string{store.LabelWorkspaceMode: store.WorkspaceModeShared},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Known sentinel (no project SSH key) returns fixed Detail with nil error.
	probe := &hubWorkspaceMigrationGitProbe{srv: srv}
	res, err := probe.ProbeRemote(ctx, workspacemigrate.RemoteProbeInput{
		Project:          proj,
		RemoteURL:        "git@github.com:org/repo.git",
		NormalizedRemote: "github.com/org/repo",
	})
	if err != nil {
		t.Fatalf("known sentinel returned unexpected err: %v", err)
	}
	if res.Reachable || res.Detail != errSSHCloneURLNoKey.Error() {
		t.Fatalf("known sentinel: got Reachable=%v Detail=%q, want false / %q", res.Reachable, res.Detail, errSSHCloneURLNoKey.Error())
	}

	// Unexpected store error must propagate as err (scrubbed 500 at HTTP layer),
	// never copied into RemoteProbeResult.Detail.
	fault.Arm()
	res, err = probe.ProbeRemote(ctx, workspacemigrate.RemoteProbeInput{
		Project:          proj,
		RemoteURL:        "git@github.com:org/repo.git",
		NormalizedRemote: "github.com/org/repo",
	})
	if !errors.Is(err, rawDBErr) {
		t.Fatalf("store fault: got err=%v, want %v", err, rawDBErr)
	}
	if res.Detail != "" {
		t.Fatalf("store fault leaked detail into RemoteProbeResult.Detail: %q", res.Detail)
	}
}

// TestWorkspaceMigrationGitProbe_VetRemoteHostMultiIPAndMappedIPv6 verifies
// vetRemoteHost rejects multi-record DNS responses containing any private IP,
// zone-scoped IP addresses, and IPv4-mapped IPv6 literals on hosted hubs, while
// allowing purely public resolutions.
func TestWorkspaceMigrationGitProbe_VetRemoteHostMultiIPAndMappedIPv6(t *testing.T) {
	ctx := context.Background()
	srv, _ := testServer(t)
	srv.workstation = false

	// 1. Multi-record DNS: one public IP + one private IP -> blocked.
	probeMixed := &hubWorkspaceMigrationGitProbe{
		srv: srv,
		lookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("10.0.0.1")},
			}, nil
		},
	}
	if _, err := probeMixed.vetRemoteHost(ctx, "https://mixed.example.com/org/repo.git"); err == nil {
		t.Fatalf("expected host with public + private IP records to be blocked")
	}

	// 2. Zone-scoped IP returned by resolver -> blocked.
	probeZone := &hubWorkspaceMigrationGitProbe{
		srv: srv,
		lookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("93.184.216.34"), Zone: "eth0"},
			}, nil
		},
	}
	if _, err := probeZone.vetRemoteHost(ctx, "https://zoned.example.com/org/repo.git"); err == nil {
		t.Fatalf("expected zone-scoped IP address to be blocked")
	}

	// 3. IPv4-mapped IPv6 literal -> blocked.
	if _, err := probeMixed.vetRemoteHost(ctx, "https://[::ffff:127.0.0.1]/org/repo.git"); err == nil {
		t.Fatalf("expected IPv4-mapped IPv6 loopback literal to be blocked")
	}

	// 4. Purely public IP resolution -> allowed and returns vetted IP.
	probePublic := &hubWorkspaceMigrationGitProbe{
		srv: srv,
		lookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("93.184.216.34")},
			}, nil
		},
	}
	vetted, err := probePublic.vetRemoteHost(ctx, "https://public.example.com/org/repo.git")
	if err != nil {
		t.Fatalf("expected purely public host to be allowed, got: %v", err)
	}
	if vetted.host != "public.example.com" || vetted.port != "443" || vetted.ip.String() != "93.184.216.34" {
		t.Fatalf("vetted = %+v, want host=public.example.com port=443 ip=93.184.216.34", vetted)
	}

	// 5. Cleartext git:// scheme -> blocked on hosted hubs even for public IPs.
	if _, err := probePublic.vetRemoteHost(ctx, "git://public.example.com/org/repo.git"); err == nil {
		t.Fatalf("expected git:// scheme to be blocked on hosted hub")
	}
}
func TestProjectWorkspaceMigration_ResolveAndReconciler(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	shareRoot := configureSharedStorageForMigrationTest(t, srv)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Reconcile Project",
		Slug: "reconcile-proj",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// 1. With experiment OFF: resolve returns 404, and reconciler skips when no active rows exist (§6).
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations/"+uuid.New().String()+"/resolve", map[string]any{
		"action": "abandon",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST resolve (flag off): status = %d, want 404", rec.Code)
	}
	if srv.shouldReconcileWorkspaceMigrations(ctx) {
		t.Fatal("expected shouldReconcileWorkspaceMigrations=false when flag is off and no active rows exist")
	}

	// 2. Crash recovery with experiment OFF when an active expired row exists (§6):
	// move already finished on disk -> reconciler still rolls it forward!
	destDir := filepath.Join(shareRoot, "projects", proj.ID, "shared-dirs", "orig-workspace")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "recovered.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatalf("write recovered.txt: %v", err)
	}
	expiredAt := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
	crashed := &store.ProjectWorkspaceMigration{
		ProjectID:      proj.ID,
		FromMode:       string(store.SharingModeSharedPlain),
		ToMode:         string(store.SharingModeClonePerAgent),
		GitRemote:      "https://github.com/org/repo",
		DefaultBranch:  "main",
		PreserveAs:     "orig-workspace",
		State:          store.WorkspaceMigrationStateMoving,
		Step:           store.WorkspaceMigrationStateMoving,
		LeaseOwner:     "dead-replica",
		LeaseExpiresAt: &expiredAt,
	}
	if err := s.CreateProjectWorkspaceMigration(ctx, crashed); err != nil {
		t.Fatalf("seed crashed row: %v", err)
	}
	if !srv.shouldReconcileWorkspaceMigrations(ctx) {
		t.Fatal("expected shouldReconcileWorkspaceMigrations=true when active row exists even with flag off")
	}
	srv.reconcileWorkspaceMigrations(ctx)

	afterRec, err := s.GetProjectWorkspaceMigration(ctx, crashed.ID)
	if err != nil || afterRec.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("after crash reconcile: got (%+v, %v), want completed", afterRec, err)
	}

	// 3. Multi-replica live lease prevents takeover.
	projLive := &store.Project{
		ID:   uuid.New().String(),
		Name: "Live Lease Project",
		Slug: "live-lease-proj",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, projLive); err != nil {
		t.Fatalf("CreateProject projLive: %v", err)
	}
	liveExp := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Microsecond)
	liveRow := &store.ProjectWorkspaceMigration{
		ProjectID:      projLive.ID,
		FromMode:       string(store.SharingModeSharedPlain),
		ToMode:         string(store.SharingModeClonePerAgent),
		GitRemote:      "https://github.com/org/repo",
		DefaultBranch:  "main",
		PreserveAs:     "orig-workspace",
		State:          store.WorkspaceMigrationStateMoving,
		Step:           store.WorkspaceMigrationStateMoving,
		LeaseOwner:     "other-replica",
		LeaseExpiresAt: &liveExp,
	}
	if err := s.CreateProjectWorkspaceMigration(ctx, liveRow); err != nil {
		t.Fatalf("seed liveRow: %v", err)
	}
	srv.reconcileWorkspaceMigrations(ctx)
	stillLive, err := s.GetProjectWorkspaceMigration(ctx, liveRow.ID)
	if err != nil || stillLive.State != store.WorkspaceMigrationStateMoving || stillLive.LeaseOwner != "other-replica" {
		t.Fatalf("live lease row was disturbed: (%+v, %v)", stillLive, err)
	}

	// 4. Enable experiment and test POST /workspace-migrations/{mid}/resolve authz and behavior.
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	projAttn := &store.Project{
		ID:   uuid.New().String(),
		Name: "Needs Attention Project",
		Slug: "needs-attn-proj",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, projAttn); err != nil {
		t.Fatalf("CreateProject projAttn: %v", err)
	}
	attnDest := filepath.Join(shareRoot, "projects", projAttn.ID, "shared-dirs", "orig-workspace")
	if err := os.MkdirAll(attnDest, 0o755); err != nil {
		t.Fatalf("mkdir attnDest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(attnDest, "data.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write data.txt: %v", err)
	}
	attnRow := &store.ProjectWorkspaceMigration{
		ProjectID:     projAttn.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateNeedsAttention,
		Step:          store.WorkspaceMigrationStateNeedsAttention,
		ErrorCode:     "rollback_failed",
		ErrorDetail:   "rollback failed",
	}
	if err := s.CreateProjectWorkspaceMigration(ctx, attnRow); err != nil {
		t.Fatalf("seed attnRow: %v", err)
	}

	resolveURL := "/api/v1/projects/" + projAttn.ID + "/workspace-migrations/" + attnRow.ID + "/resolve"

	// Authz: non-admin project owner session -> 403; admin scoped UAT -> 403 HOST_OPERATIONS.
	ownerID := tid("wm-res-owner")
	createTestUserWithRole(t, s, ownerID, ownerID+"@test.com", store.UserRoleMember, store.SystemRoleHubMember)
	ownerRD, err := s.GetRoleDefinitionByName(ctx, "project-owner", store.RoleScopeProject)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName: %v", err)
	}
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID, PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID: ownerID, ScopeType: store.RoleScopeProject, ScopeID: projAttn.ID, CreatedBy: ownerID,
	}); err != nil {
		t.Fatalf("bind owner: %v", err)
	}
	ownerTok, _, _, err := srv.userTokenService.GenerateTokenPair(ownerID, ownerID+"@test.com", "Owner", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(owner): %v", err)
	}
	rec = doRequestWithToken(t, srv, ownerTok, http.MethodPost, resolveURL, map[string]any{"action": "retry"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin owner POST resolve: status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}

	// Scoped hub-admin (UserRoleMember + SystemRoleHubAdmin) lacks
	// hub.maintenance.execute -> 403.
	hubAdminID := tid("wm-res-hubadmin")
	createTestUserWithRole(t, s, hubAdminID, hubAdminID+"@test.com", store.UserRoleMember, store.SystemRoleHubAdmin)
	hubAdminSessionTok, _, _, err := srv.userTokenService.GenerateTokenPair(hubAdminID, hubAdminID+"@test.com", "HubAdmin", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(hub-admin): %v", err)
	}
	rec = doRequestWithToken(t, srv, hubAdminSessionTok, http.MethodPost, resolveURL, map[string]any{"action": "retry"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("scoped hub-admin session POST resolve: status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}

	adminID := tid("wm-res-admin")
	createTestUserWithRole(t, s, adminID, adminID+"@test.com", store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	adminSessionTok, _, _, err := srv.userTokenService.GenerateTokenPair(adminID, adminID+"@test.com", "SuperAdmin", store.UserRoleAdmin, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(super-admin): %v", err)
	}
	adminUAT, _, err := srv.uatService.CreateTokenWithParams(rs4MintContext(adminID), CreateTokenParams{
		UserID: adminID, Name: "wm-res-uat", Boundary: hubBoundary(), Scopes: []string{"project:update"},
	})
	if err != nil {
		t.Fatalf("CreateTokenWithParams: %v", err)
	}
	rec = doRequestWithToken(t, srv, adminUAT, http.MethodPost, resolveURL, map[string]any{"action": "retry"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "HOST_OPERATIONS") {
		t.Fatalf("admin scoped UAT POST resolve: status = %d, want 403 HOST_OPERATIONS (body=%s)", rec.Code, rec.Body.String())
	}

	// Admin session with invalid action -> 400.
	rec = doRequest(t, srv, http.MethodPost, resolveURL, map[string]any{"action": "noop"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid action: status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// Admin session with retry on needs_attention -> 200, restores workspace, transitions to failed.
	rec = doRequest(t, srv, http.MethodPost, resolveURL, map[string]any{"action": "retry"})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin retry: status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var retryResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &retryResp); err != nil {
		t.Fatalf("decode retryResp: %v", err)
	}
	if retryResp.Migration.State != store.WorkspaceMigrationStateFailed {
		t.Fatalf("after retry state = %q, want failed", retryResp.Migration.State)
	}
	wsRestored := filepath.Join(shareRoot, "projects", projAttn.ID, "workspace", "data.txt")
	if got, err := os.ReadFile(wsRestored); err != nil || string(got) != "keep" {
		t.Fatalf("workspace not restored by resolve retry: (%q, %v)", string(got), err)
	}

	// Resolve outside needs_attention -> 409 Conflict.
	rec = doRequest(t, srv, http.MethodPost, resolveURL, map[string]any{"action": "abandon"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("resolve outside needs_attention: status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}

	// Real UserRoleAdmin session JWT with abandon on a second needs_attention row -> 200, transitions to failed, releases claim.
	attnRow2 := &store.ProjectWorkspaceMigration{
		ProjectID:     projAttn.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateNeedsAttention,
		Step:          store.WorkspaceMigrationStateNeedsAttention,
		ErrorCode:     "rollback_failed",
		ErrorDetail:   "manual fix done",
	}
	if err := s.CreateProjectWorkspaceMigration(ctx, attnRow2); err != nil {
		t.Fatalf("seed attnRow2: %v", err)
	}
	rec = doRequestWithToken(t, srv, adminSessionTok, http.MethodPost, "/api/v1/projects/"+projAttn.ID+"/workspace-migrations/"+attnRow2.ID+"/resolve", map[string]any{
		"action": "abandon",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin abandon: status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var abResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &abResp); err != nil {
		t.Fatalf("decode abResp: %v", err)
	}
	if abResp.Migration.State != store.WorkspaceMigrationStateFailed || abResp.Migration.ErrorCode != "abandoned_by_admin" {
		t.Fatalf("unexpected abandon response: %+v", abResp.Migration)
	}
	if _, err := s.GetActiveProjectWorkspaceMigration(ctx, projAttn.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("claim not released after abandon: err=%v", err)
	}
}

// perAgentFailDispatcher wraps reincarnateTestDispatcher to inject a start
// failure for one specific agent ID while succeeding for all others.
type perAgentFailDispatcher struct {
	*reincarnateTestDispatcher
	failStartAgentID string
	failStartErr     error
}

func (d *perAgentFailDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if agent != nil && agent.ID == d.failStartAgentID && d.failStartErr != nil {
		return d.failStartErr
	}
	return d.reincarnateTestDispatcher.DispatchAgentStart(ctx, agent, task, resume)
}

func setupBatchReincarnateBrokerAndProject(t *testing.T, srv *Server, s store.Store, shareRoot, slug string) (*store.Project, *store.RuntimeBroker, string) {
	t.Helper()
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:           uuid.New().String(),
		Name:         "broker-" + slug,
		Slug:         "broker-" + slug,
		Status:       store.BrokerStatusOnline,
		Endpoint:     "http://127.0.0.1:9999",
		Capabilities: &store.BrokerCapabilities{Sync: true, Attach: true, Reprovision: true},
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("CreateRuntimeBroker: %v", err)
	}
	srv.SetEmbeddedBrokerID(broker.ID)

	proj := &store.Project{
		ID:                     uuid.New().String(),
		Name:                   "Project " + slug,
		Slug:                   slug,
		DefaultRuntimeBrokerID: broker.ID,
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}); err != nil {
		t.Fatalf("AddProjectProvider: %v", err)
	}

	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("from shared workspace"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	return proj, broker, wsDir
}

func TestProjectWorkspaceMigration_BatchReincarnate(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	srv.workspaceMigrateSupportedRuntimes = map[string]bool{"docker": true}
	srv.workspaceMigrateTestHostOS = "linux"
	srv.workspaceMigrateReincarnatePollInterval = 5 * time.Millisecond

	baseDisp := &reincarnateTestDispatcher{}
	disp := &perAgentFailDispatcher{reincarnateTestDispatcher: baseDisp}
	srv.SetDispatcher(disp)

	// --- Scenario A: reincarnate=running + custom preserveAs + post-migration stopped agent reincarnate ---
	projA, brokerA, wsDirA := setupBatchReincarnateBrokerAndProject(t, srv, s, shareRoot, "batch-reinc-a")
	oldStart := time.Now().UTC().Add(-time.Hour)

	agRun1 := &store.Agent{
		ID:              uuid.New().String(),
		Slug:            "runner-1",
		Name:            "runner-1",
		ProjectID:       projA.ID,
		RuntimeBrokerID: brokerA.ID,
		Runtime:         "docker",
		Phase:           string(state.PhaseRunning),
		Generation:      1,
		StartedAt:       oldStart,
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDirA,
			Image:     "scion-agent:test",
		},
	}
	agRun2 := &store.Agent{
		ID:              uuid.New().String(),
		Slug:            "runner-2",
		Name:            "runner-2",
		ProjectID:       projA.ID,
		RuntimeBrokerID: brokerA.ID,
		Runtime:         "docker",
		Phase:           string(state.PhaseRunning),
		Generation:      1,
		StartedAt:       oldStart,
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDirA,
			Image:     "scion-agent:test",
		},
	}
	agStopped := &store.Agent{
		ID:              uuid.New().String(),
		Slug:            "sleeper-1",
		Name:            "sleeper-1",
		ProjectID:       projA.ID,
		RuntimeBrokerID: brokerA.ID,
		Runtime:         "docker",
		Phase:           string(state.PhaseStopped),
		Generation:      1,
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDirA,
			Image:     "scion-agent:test",
		},
	}
	for _, ag := range []*store.Agent{agRun1, agRun2, agStopped} {
		if err := s.CreateAgent(ctx, ag); err != nil {
			t.Fatalf("CreateAgent %s: %v", ag.Slug, err)
		}
	}

	// Experiment OFF -> POST .../{mid}/reincarnate returns 404.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/workspace-migrations/"+uuid.New().String()+"/reincarnate", map[string]any{
		"scope": "running",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST reincarnate while experiment off: status = %d, want 404", rec.Code)
	}

	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	// Migrate with reincarnate=running and custom preserveAs="legacy-ws".
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/workspace-migrations", map[string]any{
		"targetMode":  "clone-per-agent",
		"gitRemote":   "https://github.com/org/repo",
		"preserveAs":  "legacy-ws",
		"reincarnate": "running",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST migrate(reincarnate=running): status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var migResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &migResp); err != nil {
		t.Fatalf("decode migResp: %v", err)
	}
	if migResp.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("migration state = %q, want completed (error=%s: %s)", migResp.Migration.State, migResp.Migration.ErrorCode, migResp.Migration.ErrorDetail)
	}
	if migResp.Migration.StaleAgentCount != 0 {
		t.Fatalf("staleAgentCount = %d, want 0", migResp.Migration.StaleAgentCount)
	}
	if len(migResp.Migration.Reincarnations) != 2 {
		t.Fatalf("reincarnations len = %d, want 2: %+v", len(migResp.Migration.Reincarnations), migResp.Migration.Reincarnations)
	}

	// Both running agents became generation 2 on a clone with the exact handoff note.
	for _, r := range migResp.Migration.Reincarnations {
		if r.Outcome != store.WorkspaceMigrationReincarnationOutcomeCompleted || r.ReincarnationID == "" {
			t.Fatalf("unexpected reincarnation entry: %+v", r)
		}
		ag := waitForAgentGeneration(t, s, r.AgentID, 2)
		if ag.AppliedConfig == nil || ag.AppliedConfig.GitClone == nil || ag.AppliedConfig.Workspace != "" {
			t.Fatalf("agent %s applied_config not clone-per-agent: %+v", ag.Slug, ag.AppliedConfig)
		}
		reincRec, err := s.GetAgentReincarnation(ctx, r.ReincarnationID)
		if err != nil {
			t.Fatalf("GetAgentReincarnation %s: %v", r.ReincarnationID, err)
		}
		wantNote := workspacemigrate.HandoffNote("legacy-ws", ag.Slug)
		if reincRec.Handoff != wantNote {
			t.Fatalf("agent %s handoff:\n got: %q\nwant: %q", ag.Slug, reincRec.Handoff, wantNote)
		}
	}

	// Pre-existing stopped agent was NOT reincarnated by scope=running, stays gen 1,
	// and CAN be reincarnated after migration via POST .../{mid}/reincarnate {scope: "all"}.
	stoppedAfterMig, err := s.GetAgent(ctx, agStopped.ID)
	if err != nil || stoppedAfterMig.Generation != 1 {
		t.Fatalf("stopped agent after scope=running: gen=%d err=%v, want 1", stoppedAfterMig.Generation, err)
	}
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/workspace-migrations/"+migResp.Migration.ID+"/reincarnate", map[string]any{
		"scope": "all",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST reincarnate(all): status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	_ = waitForAgentGeneration(t, s, agStopped.ID, 2)

	// Route validation checks on POST .../{mid}/reincarnate: 405 on GET, 400 on scope=none, 404 on unknown mid.
	if rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/workspace-migrations/"+migResp.Migration.ID+"/reincarnate", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET reincarnate: status = %d, want 405", rec.Code)
	}
	if rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/workspace-migrations/"+migResp.Migration.ID+"/reincarnate", map[string]any{"scope": "none"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("POST reincarnate(none): status = %d, want 400", rec.Code)
	}
	if rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/workspace-migrations/"+uuid.New().String()+"/reincarnate", map[string]any{"scope": "running"}); rec.Code != http.StatusNotFound {
		t.Fatalf("POST reincarnate(unknown mid): status = %d, want 404", rec.Code)
	}

	// --- Scenario B: injected reincarnation failure -> completed_with_warnings, project stays migrated ---
	projB, brokerB, wsDirB := setupBatchReincarnateBrokerAndProject(t, srv, s, shareRoot, "batch-reinc-b")
	agGood := &store.Agent{
		ID: uuid.New().String(), Slug: "good-agent", Name: "good-agent",
		ProjectID: projB.ID, RuntimeBrokerID: brokerB.ID, Runtime: "docker",
		Phase: string(state.PhaseRunning), Generation: 1, StartedAt: oldStart,
		AppliedConfig: &store.AgentAppliedConfig{Workspace: wsDirB, Image: "scion-agent:test"},
	}
	agFail := &store.Agent{
		ID: uuid.New().String(), Slug: "bad-agent", Name: "bad-agent",
		ProjectID: projB.ID, RuntimeBrokerID: brokerB.ID, Runtime: "docker",
		Phase: string(state.PhaseRunning), Generation: 1, StartedAt: oldStart,
		AppliedConfig: &store.AgentAppliedConfig{Workspace: wsDirB, Image: "scion-agent:test"},
	}
	for _, ag := range []*store.Agent{agGood, agFail} {
		if err := s.CreateAgent(ctx, ag); err != nil {
			t.Fatalf("CreateAgent %s: %v", ag.Slug, err)
		}
	}
	disp.failStartAgentID = agFail.ID
	disp.failStartErr = errors.New("injected start failure")
	t.Cleanup(func() {
		disp.failStartAgentID = ""
		disp.failStartErr = nil
	})

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projB.ID+"/workspace-migrations", map[string]any{
		"targetMode":  "clone-per-agent",
		"gitRemote":   "https://github.com/org/repo",
		"reincarnate": "running",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST migrate(partial fail): status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var migBResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &migBResp); err != nil {
		t.Fatalf("decode migBResp: %v", err)
	}
	if migBResp.Migration.State != store.WorkspaceMigrationStateCompletedWithWarnings {
		t.Fatalf("migration B state = %q, want completed_with_warnings", migBResp.Migration.State)
	}
	if !strings.Contains(migBResp.Migration.ErrorDetail, "bad-agent") {
		t.Fatalf("migration B errorDetail = %q, want bad-agent", migBResp.Migration.ErrorDetail)
	}
	// Project stays migrated (no rollback).
	projBAfter, err := s.GetProject(ctx, projB.ID)
	if err != nil || projBAfter.SharingMode() != store.SharingModeClonePerAgent {
		t.Fatalf("project B after partial failure: mode=%q err=%v, want clone-per-agent", projBAfter.SharingMode(), err)
	}
	disp.failStartAgentID = ""
	disp.failStartErr = nil

	// --- Scenario C: per-agent permission skip (skipped and reported, not failed) + follow-up /reincarnate ---
	projC, brokerC, wsDirC := setupBatchReincarnateBrokerAndProject(t, srv, s, shareRoot, "batch-reinc-c")
	updaterID := tid("wm-reinc-updater")
	otherID := tid("wm-reinc-other")
	viewerID := tid("wm-reinc-viewer")
	createTestUserWithRole(t, s, updaterID, updaterID+"@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	createTestUserWithRole(t, s, otherID, otherID+"@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	createTestUserWithRole(t, s, viewerID, viewerID+"@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	ensureHubMembership(ctx, s, updaterID)
	ensureHubMembership(ctx, s, otherID)
	ensureHubMembership(ctx, s, viewerID)

	// Grant updaterID project.update on projC via a custom project role (without agent.lifecycle on other users' agents).
	updRole, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.New().String(),
		Name:        "wm-project-updater-" + tid("r"),
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "project.update"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition: %v", err)
	}
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: updRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      updaterID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projC.ID,
		CreatedBy:        updaterID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding: %v", err)
	}
	// Give otherID project-member on projC so agForeign is in good standing
	// when the admin reincarnates it, while updaterID still lacks agent.lifecycle on it.
	memberRD, err := s.GetRoleDefinitionByName(ctx, "project-member", store.RoleScopeProject)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName project-member: %v", err)
	}
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      otherID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projC.ID,
		CreatedBy:        otherID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(otherID): %v", err)
	}
	updaterToken, _, _, err := srv.userTokenService.GenerateTokenPair(updaterID, updaterID+"@example.com", "Updater", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(updater): %v", err)
	}
	nonUpdaterToken, _, _, err := srv.userTokenService.GenerateTokenPair(viewerID, viewerID+"@example.com", "Viewer", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(viewer): %v", err)
	}

	agOwned := &store.Agent{
		ID: uuid.New().String(), Slug: "owned-agent", Name: "owned-agent",
		ProjectID: projC.ID, RuntimeBrokerID: brokerC.ID, Runtime: "docker",
		Phase: string(state.PhaseRunning), Generation: 1, StartedAt: oldStart,
		OwnerID: updaterID, CreatedBy: updaterID,
		AppliedConfig: &store.AgentAppliedConfig{Workspace: wsDirC, Image: "scion-agent:test"},
	}
	agForeign := &store.Agent{
		ID: uuid.New().String(), Slug: "foreign-agent", Name: "foreign-agent",
		ProjectID: projC.ID, RuntimeBrokerID: brokerC.ID, Runtime: "docker",
		Phase: string(state.PhaseRunning), Generation: 1, StartedAt: oldStart,
		OwnerID: otherID, CreatedBy: otherID,
		AppliedConfig: &store.AgentAppliedConfig{Workspace: wsDirC, Image: "scion-agent:test"},
	}
	for _, ag := range []*store.Agent{agOwned, agForeign} {
		if err := s.CreateAgent(ctx, ag); err != nil {
			t.Fatalf("CreateAgent %s: %v", ag.Slug, err)
		}
	}

	rec = doRequestWithToken(t, srv, updaterToken, http.MethodPost, "/api/v1/projects/"+projC.ID+"/workspace-migrations", map[string]any{
		"targetMode":  "clone-per-agent",
		"gitRemote":   "https://github.com/org/repo",
		"reincarnate": "running",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST migrate(permission skip): status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var migCResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &migCResp); err != nil {
		t.Fatalf("decode migCResp: %v", err)
	}
	// Skipped agents are NOT failures: state is completed, agOwned completed, agForeign skipped.
	if migCResp.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("migration C state = %q, want completed (error=%s: %s)", migCResp.Migration.State, migCResp.Migration.ErrorCode, migCResp.Migration.ErrorDetail)
	}
	outcomes := map[string]store.WorkspaceMigrationReincarnation{}
	for _, r := range migCResp.Migration.Reincarnations {
		outcomes[r.AgentID] = r
	}
	if outcomes[agOwned.ID].Outcome != store.WorkspaceMigrationReincarnationOutcomeCompleted {
		t.Fatalf("agOwned outcome = %+v, want completed", outcomes[agOwned.ID])
	}
	if outcomes[agForeign.ID].Outcome != store.WorkspaceMigrationReincarnationOutcomeSkipped {
		t.Fatalf("agForeign outcome = %+v, want skipped", outcomes[agForeign.ID])
	}

	// GET .../latest exposes staleAgentCount=1 and staleAgentIds=[agForeign.ID].
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+projC.ID+"/workspace-migrations/latest", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET latest C: status = %d, want 200", rec.Code)
	}
	var latestC struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &latestC); err != nil {
		t.Fatalf("decode latestC: %v", err)
	}
	if latestC.Migration.StaleAgentCount != 1 || len(latestC.Migration.StaleAgentIDs) != 1 || latestC.Migration.StaleAgentIDs[0] != agForeign.ID {
		t.Fatalf("latestC stale = (%d, %v), want (1, [%s])", latestC.Migration.StaleAgentCount, latestC.Migration.StaleAgentIDs, agForeign.ID)
	}

	// Non-updater user gets 403 on POST .../{mid}/reincarnate.
	if rec := doRequestWithToken(t, srv, nonUpdaterToken, http.MethodPost, "/api/v1/projects/"+projC.ID+"/workspace-migrations/"+migCResp.Migration.ID+"/reincarnate", map[string]any{"scope": "running"}); rec.Code != http.StatusForbidden {
		t.Fatalf("POST reincarnate as non-updater: status = %d, want 403", rec.Code)
	}

	// Admin calls POST .../{mid}/reincarnate {scope: "running"} -> reincarnates agForeign and clears stale count.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projC.ID+"/workspace-migrations/"+migCResp.Migration.ID+"/reincarnate", map[string]any{
		"scope": "running",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST reincarnate as admin: status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var afterAdmin struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &afterAdmin); err != nil {
		t.Fatalf("decode afterAdmin: %v", err)
	}
	if afterAdmin.Migration.StaleAgentCount != 0 {
		t.Fatalf("afterAdmin staleAgentCount = %d, want 0", afterAdmin.Migration.StaleAgentCount)
	}
	_ = waitForAgentGeneration(t, s, agForeign.ID, 2)
}

func waitForAgentGeneration(t *testing.T, s store.Store, agentID string, wantGen int) *store.Agent {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(time.Second)
	var last *store.Agent
	for {
		ag, err := s.GetAgent(ctx, agentID)
		if err != nil {
			t.Fatalf("GetAgent %s: %v", agentID, err)
		}
		last = ag
		if ag.Generation == wantGen && ag.ReincarnationState == store.ReincarnationStateNone {
			return ag
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent %s did not reach generation=%d reincarnation_state=none within 1s (got gen=%d state=%q)",
				ag.Slug, wantGen, last.Generation, last.ReincarnationState)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClassifyReincarnateHTTPError_NonPermission403IsFailed(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantOutcome string
	}{
		{
			name:        "caller permission forbidden code is skipped",
			status:      http.StatusForbidden,
			body:        `{"error":{"code":"` + ErrCodeForbidden + `","message":"missing agent.lifecycle"}}`,
			wantOutcome: store.WorkspaceMigrationReincarnationOutcomeSkipped,
		},
		{
			name:        "caller permission empty code 403 is skipped",
			status:      http.StatusForbidden,
			body:        `{"message":"forbidden"}`,
			wantOutcome: store.WorkspaceMigrationReincarnationOutcomeSkipped,
		},
		{
			name:        "broker policy admin_managed_only 403 is failed",
			status:      http.StatusForbidden,
			body:        `{"error":{"code":"` + ErrCodeBrokerPolicyAdminManagedOnly + `","message":"broker is admin-managed only"}}`,
			wantOutcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
		},
		{
			name:        "identity_assign_denied 403 is failed",
			status:      http.StatusForbidden,
			body:        `{"error":{"code":"` + ErrCodeIdentityAssignDenied + `","message":"GCP service account not admissible"}}`,
			wantOutcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
		},
		{
			name:        "conflict 409 is failed",
			status:      http.StatusConflict,
			body:        `{"error":{"code":"conflict","message":"already pending"}}`,
			wantOutcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, detail := classifyReincarnateHTTPError(tc.status, []byte(tc.body))
			if outcome != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q (detail=%q)", outcome, tc.wantOutcome, detail)
			}
			if detail == "" {
				t.Fatal("expected non-empty detail")
			}
		})
	}
}

type wmDecisionAuditCapture struct {
	mu      sync.Mutex
	records []*store.DecisionAuditRecord
}

func (c *wmDecisionAuditCapture) EmitDecisionAudit(_ context.Context, r *store.DecisionAuditRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, r)
}

func (c *wmDecisionAuditCapture) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = nil
}

func (c *wmDecisionAuditCapture) snapshot() []*store.DecisionAuditRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*store.DecisionAuditRecord(nil), c.records...)
}

func assertNoLeaseOwnerInMigrationJSON(t *testing.T, body []byte) {
	t.Helper()
	var env struct {
		Migration map[string]any `json:"migration"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal response JSON: %v (body=%s)", err, string(body))
	}
	if _, present := env.Migration["leaseOwner"]; present {
		t.Fatalf("response JSON leaked leaseOwner key: %s", string(body))
	}
}

func createHubSharedPlainProjectForTest(t *testing.T, s store.Store, shareRoot, slug string) *store.Project {
	t.Helper()
	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: slug,
		Slug: slug,
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(context.Background(), proj); err != nil {
		t.Fatalf("CreateProject(%s): %v", slug, err)
	}
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	return proj
}

func TestProjectWorkspaceMigration_ResponseRedactionAndLeaseOwnerOmission(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	proj := createHubSharedPlainProjectForTest(t, s, shareRoot, tid("wm-redact"))
	ownerID := tid("wm-redact-owner")
	createTestUserWithRole(t, s, ownerID, ownerID+"@test.com", store.UserRoleMember, store.SystemRoleHubMember)
	ownerRD, err := s.GetRoleDefinitionByName(ctx, "project-owner", store.RoleScopeProject)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName: %v", err)
	}
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID, PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID: ownerID, ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: ownerID,
	}); err != nil {
		t.Fatalf("bind owner: %v", err)
	}
	ownerTok, _, _, err := srv.userTokenService.GenerateTokenPair(ownerID, ownerID+"@test.com", "Owner", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(owner): %v", err)
	}

	// Scoped hub-admin (lacks hub.maintenance.execute) with project-owner binding.
	hubAdminID := tid("wm-redact-hubadmin")
	createTestUserWithRole(t, s, hubAdminID, hubAdminID+"@test.com", store.UserRoleMember, store.SystemRoleHubAdmin)
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID, PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID: hubAdminID, ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: hubAdminID,
	}); err != nil {
		t.Fatalf("bind hubAdmin: %v", err)
	}
	hubAdminTok, _, _, err := srv.userTokenService.GenerateTokenPair(hubAdminID, hubAdminID+"@test.com", "HubAdmin", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(hubAdmin): %v", err)
	}

	// Super-admin holds hub.maintenance.execute.
	adminID := tid("wm-redact-admin")
	createTestUserWithRole(t, s, adminID, adminID+"@test.com", store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	adminTok, _, _, err := srv.userTokenService.GenerateTokenPair(adminID, adminID+"@test.com", "SuperAdmin", store.UserRoleAdmin, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(admin): %v", err)
	}

	// Seed a needs_attention row with host paths and a LeaseOwner value.
	hostSrc := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	hostDst := filepath.Join(shareRoot, "projects", proj.ID, "shared-dirs", "orig-workspace")
	rawNeedsAttnDetail := "original error (commit_failed): db down; rollback failed (source=" + hostSrc + ", dest=" + hostDst + "): ebusy"
	leaseExp := time.Now().UTC().Add(5 * time.Minute)
	naRow := &store.ProjectWorkspaceMigration{
		ProjectID:        proj.ID,
		FromMode:         string(store.SharingModeSharedPlain),
		ToMode:           string(store.SharingModeClonePerAgent),
		GitRemote:        "https://github.com/org/repo",
		DefaultBranch:    "main",
		PreserveAs:       "orig-workspace",
		ReincarnateScope: workspacemigrate.ReincarnateScopeNone,
		State:            store.WorkspaceMigrationStateNeedsAttention,
		Step:             store.WorkspaceMigrationStateNeedsAttention,
		ErrorCode:        "rollback_failed",
		ErrorDetail:      rawNeedsAttnDetail,
		LeaseOwner:       "hub-replica-secret:lease-1",
		LeaseExpiresAt:   &leaseExp,
	}
	if err := s.CreateProjectWorkspaceMigration(ctx, naRow); err != nil {
		t.Fatalf("seed naRow: %v", err)
	}

	// Install a decision audit capture to verify GET latest emits zero
	// hub.maintenance.execute audit records.
	auditCap := &wmDecisionAuditCapture{}
	prevAudit := srv.authzService.DecisionAuditEmitter()
	srv.authzService.SetDecisionAuditEmitter(auditCap)
	t.Cleanup(func() { srv.authzService.SetDecisionAuditEmitter(prevAudit) })

	latestURL := "/api/v1/projects/" + proj.ID + "/workspace-migrations/latest"
	startURL := "/api/v1/projects/" + proj.ID + "/workspace-migrations"

	// 1. Non-admin project.update caller on GET latest: redacted errorDetail, no leaseOwner, zero hub.maintenance.execute audit rows.
	auditCap.reset()
	rec := doRequestWithToken(t, srv, ownerTok, http.MethodGet, latestURL, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner GET latest: status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertNoLeaseOwnerInMigrationJSON(t, rec.Body.Bytes())
	var latestResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &latestResp); err != nil {
		t.Fatalf("decode owner latest: %v", err)
	}
	if latestResp.Migration.ErrorDetail != redactedNeedsAttentionDetail {
		t.Fatalf("owner GET latest errorDetail = %q, want %q", latestResp.Migration.ErrorDetail, redactedNeedsAttentionDetail)
	}
	if strings.Contains(rec.Body.String(), shareRoot) {
		t.Fatalf("owner GET latest leaked host path %q: %s", shareRoot, rec.Body.String())
	}
	for _, r := range auditCap.snapshot() {
		if r.Permission == "hub.maintenance.execute" || r.ResourceType == "hub" {
			t.Fatalf("GET latest emitted unexpected hub.maintenance.execute audit record: %+v", r)
		}
	}

	// 2. Scoped hub-admin (without hub.maintenance.execute) also sees redacted errorDetail.
	rec = doRequestWithToken(t, srv, hubAdminTok, http.MethodGet, latestURL, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("hubAdmin GET latest: status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertNoLeaseOwnerInMigrationJSON(t, rec.Body.Bytes())
	if strings.Contains(rec.Body.String(), shareRoot) {
		t.Fatalf("hubAdmin GET latest leaked host path: %s", rec.Body.String())
	}

	// 3. Non-admin caller hitting idempotent Replay (200 OK) on POST Start also sees redacted errorDetail and no leaseOwner.
	rec = doRequestWithToken(t, srv, ownerTok, http.MethodPost, startURL, map[string]any{
		"targetMode":    "clone-per-agent",
		"gitRemote":     "https://github.com/org/repo",
		"defaultBranch": "main",
		"preserveAs":    "orig-workspace",
		"reincarnate":   "none",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("owner POST replay: status=%d want 200 body=%s", rec.Code, rec.Body.String())
	}
	assertNoLeaseOwnerInMigrationJSON(t, rec.Body.Bytes())
	if strings.Contains(rec.Body.String(), shareRoot) {
		t.Fatalf("owner POST replay leaked host path: %s", rec.Body.String())
	}

	// 4. Caller with hub.maintenance.execute sees full needs_attention errorDetail, still without leaseOwner.
	auditCap.reset()
	rec = doRequestWithToken(t, srv, adminTok, http.MethodGet, latestURL, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin GET latest: status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertNoLeaseOwnerInMigrationJSON(t, rec.Body.Bytes())
	if err := json.Unmarshal(rec.Body.Bytes(), &latestResp); err != nil {
		t.Fatalf("decode admin latest: %v", err)
	}
	if latestResp.Migration.ErrorDetail != rawNeedsAttnDetail {
		t.Fatalf("admin GET latest errorDetail = %q, want full %q", latestResp.Migration.ErrorDetail, rawNeedsAttnDetail)
	}
	for _, r := range auditCap.snapshot() {
		if r.Permission == "hub.maintenance.execute" || r.ResourceType == "hub" {
			t.Fatalf("admin GET latest emitted unexpected hub.maintenance.execute audit record: %+v", r)
		}
	}

	// 5. POST resolve (abandon) response omits leaseOwner and transitions to path-free failed state.
	rec = doRequestWithToken(t, srv, adminTok, http.MethodPost, startURL+"/"+naRow.ID+"/resolve", map[string]any{
		"action": "abandon",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin POST resolve abandon: status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertNoLeaseOwnerInMigrationJSON(t, rec.Body.Bytes())
	if strings.Contains(rec.Body.String(), shareRoot) {
		t.Fatalf("abandoned migration response leaked host path: %s", rec.Body.String())
	}

	// 6. completed_with_warnings remains visible to non-admin project.update callers, and POST reincarnate omits leaseOwner.
	warnRow := &store.ProjectWorkspaceMigration{
		ProjectID:        proj.ID,
		FromMode:         string(store.SharingModeSharedPlain),
		ToMode:           string(store.SharingModeClonePerAgent),
		GitRemote:        "https://github.com/org/repo",
		DefaultBranch:    "main",
		PreserveAs:       "orig-workspace",
		ReincarnateScope: workspacemigrate.ReincarnateScopeRunning,
		State:            store.WorkspaceMigrationStateCompletedWithWarnings,
		Step:             store.WorkspaceMigrationStateCompletedWithWarnings,
		ErrorCode:        "reincarnate_requires_user",
		ErrorDetail:      "migration committed during background recovery without a user context",
		LeaseOwner:       "hub-replica-secret:lease-2",
	}
	if err := s.CreateProjectWorkspaceMigration(ctx, warnRow); err != nil {
		t.Fatalf("seed warnRow: %v", err)
	}
	rec = doRequestWithToken(t, srv, ownerTok, http.MethodGet, latestURL, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner GET latest (completed_with_warnings): status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertNoLeaseOwnerInMigrationJSON(t, rec.Body.Bytes())
	if !strings.Contains(rec.Body.String(), "migration committed during background recovery without a user context") {
		t.Fatalf("completed_with_warnings detail unexpectedly redacted: %s", rec.Body.String())
	}

	rec = doRequestWithToken(t, srv, ownerTok, http.MethodPost, startURL+"/"+warnRow.ID+"/reincarnate", map[string]any{
		"scope": "running",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("owner POST reincarnate: status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertNoLeaseOwnerInMigrationJSON(t, rec.Body.Bytes())

	// 7. POST Start (202 Accepted, async) omits leaseOwner even while lease is active.
	proj2 := createHubSharedPlainProjectForTest(t, s, shareRoot, tid("wm-redact-start"))
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID, PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID: ownerID, ScopeType: store.RoleScopeProject, ScopeID: proj2.ID, CreatedBy: ownerID,
	}); err != nil {
		t.Fatalf("bind owner on proj2: %v", err)
	}
	srv.workspaceMigrateSync = false
	rec = doRequestWithToken(t, srv, ownerTok, http.MethodPost, "/api/v1/projects/"+proj2.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("owner POST start (async): status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertNoLeaseOwnerInMigrationJSON(t, rec.Body.Bytes())
	srv.stopWorkspaceMigrationWork(ctx)
}

func TestProjectWorkspaceMigration_ResolveAuditLog(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	proj := createHubSharedPlainProjectForTest(t, s, shareRoot, tid("wm-audit"))
	adminID := tid("wm-audit-admin")
	adminEmail := adminID + "@test.com"
	createTestUserWithRole(t, s, adminID, adminEmail, store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	adminTok, _, _, err := srv.userTokenService.GenerateTokenPair(adminID, adminEmail, "SuperAdmin", store.UserRoleAdmin, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(admin): %v", err)
	}

	naRow := &store.ProjectWorkspaceMigration{
		ProjectID:     proj.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateNeedsAttention,
		Step:          store.WorkspaceMigrationStateNeedsAttention,
		ErrorCode:     "rollback_failed",
		ErrorDetail:   "rollback failed",
	}
	if err := s.CreateProjectWorkspaceMigration(ctx, naRow); err != nil {
		t.Fatalf("seed naRow: %v", err)
	}

	var logBuf bytes.Buffer
	origSlog := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	})

	resolveURL := "/api/v1/projects/" + proj.ID + "/workspace-migrations/" + naRow.ID + "/resolve"

	// Error path (invalid action -> 400).
	rec := doRequestWithToken(t, srv, adminTok, http.MethodPost, resolveURL, map[string]any{"action": "noop"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid action: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Success path (abandon -> 200).
	rec = doRequestWithToken(t, srv, adminTok, http.MethodPost, resolveURL, map[string]any{"action": "abandon"})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin abandon: status=%d body=%s", rec.Code, rec.Body.String())
	}

	var foundSuccess, foundError bool
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry["msg"] != "workspace migration admin resolve" {
			continue
		}
		if entry["actor_id"] != adminID || entry["actor_email"] != adminEmail || entry["project_id"] != proj.ID || entry["migration_id"] != naRow.ID {
			t.Fatalf("audit entry missing/mismatched actor or target fields: %+v", entry)
		}
		switch entry["action"] {
		case "abandon":
			if entry["result_state"] != store.WorkspaceMigrationStateFailed {
				t.Fatalf("abandon audit result_state = %v, want %q", entry["result_state"], store.WorkspaceMigrationStateFailed)
			}
			foundSuccess = true
		case "noop":
			if entry["error"] == nil || entry["error"] == "" {
				t.Fatalf("error audit entry missing error field: %+v", entry)
			}
			foundError = true
		}
	}
	if !foundSuccess {
		t.Fatalf("did not find success resolve audit log entry in:\n%s", logBuf.String())
	}
	if !foundError {
		t.Fatalf("did not find error resolve audit log entry in:\n%s", logBuf.String())
	}
}

// TestProjectWorkspaceMigration_RemoteProbeSecretOracleAndDryRunIsolation
// verifies that:
//  1. A collaborator without a personal token probing a private repo where only
//     project.CreatedBy has a personal token receives remote_unreachable (block)
//     rather than credentials_unverified (warn), eliminating the cross-user
//     secret-existence oracle.
//  2. DryRun against a project with a GitHub App installation never writes
//     project.GitHubAppStatus or emits PublishProjectUpdated.
func TestProjectWorkspaceMigration_RemoteProbeSecretOracleAndDryRunIsolation(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	srv, s := testServer(t)
	srv.workstation = true
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	srv.workspaceMigrateTestProbe = nil
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	backend := secret.NewLocalBackend(s, "wm-i6-hub", "wm-i6-secret")
	srv.SetSecretBackend(backend)

	// Private repo TLS server returning 401 Unauthorized to anonymous probes.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(tlsSrv.Close)

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", caFile)
	srv.config.GitHubAppConfig.APIBaseURL = tlsSrv.URL

	creatorID := uuid.New().String()
	collabID := uuid.New().String()
	if _, _, err := backend.Set(ctx, &secret.SetSecretInput{
		Name: "GITHUB_TOKEN", Value: "creator-personal-token", SecretType: store.SecretTypeEnvironment,
		Target: "GITHUB_TOKEN", Scope: store.ScopeUser, ScopeID: creatorID,
		CreatedBy: creatorID, UpdatedBy: creatorID,
	}); err != nil {
		t.Fatalf("set creator token: %v", err)
	}

	proj := &store.Project{
		ID:        uuid.New().String(),
		Name:      "Creator Secret Oracle Project",
		Slug:      "creator-secret-oracle",
		OwnerID:   creatorID,
		CreatedBy: creatorID,
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	probe := &hubWorkspaceMigrationGitProbe{srv: srv}
	normRemote := util.NormalizeGitRemote(tlsSrv.URL + "/org/private-repo.git")

	// Direct check: collaborator without personal token must NOT see creator's token.
	probeProj := *proj
	probeProj.GitRemote = normRemote
	if srv.hasUserScopeGitSecret(ctx, &probeProj, collabID) {
		t.Fatalf("hasUserScopeGitSecret returned true for collaborator without personal token")
	}
	if !srv.hasUserScopeGitSecret(ctx, &probeProj, creatorID) {
		t.Fatalf("hasUserScopeGitSecret returned false for initiator who has a personal token")
	}

	// End-to-end probe: collaborator sees Reachable=false, CredentialsUnverified=false.
	collabRes, err := probe.ProbeRemote(ctx, workspacemigrate.RemoteProbeInput{
		Project:          proj,
		InitiatorID:      collabID,
		RemoteURL:        tlsSrv.URL + "/org/private-repo.git",
		NormalizedRemote: normRemote,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("collaborator ProbeRemote: %v", err)
	}
	if collabRes.Reachable || collabRes.CredentialsUnverified {
		t.Fatalf("collaborator probe = %+v, want Reachable=false CredentialsUnverified=false", collabRes)
	}

	// Creator probing the same private repo still sees CredentialsUnverified=true.
	creatorRes, err := probe.ProbeRemote(ctx, workspacemigrate.RemoteProbeInput{
		Project:          proj,
		InitiatorID:      creatorID,
		RemoteURL:        tlsSrv.URL + "/org/private-repo.git",
		NormalizedRemote: normRemote,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("creator ProbeRemote: %v", err)
	}
	if !creatorRes.CredentialsUnverified {
		t.Fatalf("creator probe = %+v, want CredentialsUnverified=true", creatorRes)
	}

	// DryRun against a project with a GitHub App installation must never write
	// project.GitHubAppStatus or emit PublishProjectUpdated.
	var statusWrites atomic.Int32
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnUpdateProjectGitHubAppStatus: func(_ context.Context, _ string, _ *store.GitHubAppProjectStatus) error {
				statusWrites.Add(1)
				return errors.New("unexpected status write during dry-run")
			},
		}
	})
	fault.Arm()

	pub := &spyProjectUpdatePublisher{}
	srv.events = pub
	srv.config.GitHubAppConfig.AppID = 55555

	installID := int64(77777)
	proj.GitHubInstallationID = &installID
	if err := s.UpdateProject(ctx, proj); err != nil {
		t.Fatalf("UpdateProject: %v", err)
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  tlsSrv.URL + "/org/private-repo.git",
		"dryRun":     true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("dryRun with GitHub App installation: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if statusWrites.Load() != 0 {
		t.Fatalf("dryRun wrote project.GitHubAppStatus %d time(s), want 0", statusWrites.Load())
	}
	if pub.count.Load() != 0 {
		t.Fatalf("dryRun emitted PublishProjectUpdated %d time(s), want 0", pub.count.Load())
	}
}

// TestProjectWorkspaceMigration_HostedHTTPSPinnedConnectProxyAndGitSchemeRefusal
// verifies that on hosted hubs:
//  1. HTTPS probes route through the ephemeral loopback CONNECT proxy and dial
//     ONLY the vetted public IP (never re-resolving DNS to a rebound loopback
//     or metadata IP, and never bypassed by NO_PROXY=*).
//  2. Cleartext git:// probes are refused with remote_unreachable.
func TestProjectWorkspaceMigration_HostedHTTPSPinnedConnectProxyAndGitSchemeRefusal(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	srv, _ := testServer(t)
	srv.workstation = false

	// Build a local bare repo served over TLS with a cert valid for rebind.example.com.
	httpRoot := t.TempDir()
	bareDir := filepath.Join(httpRoot, "org", "repo.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit(bareDir, "init", "--bare", "-b", "main")
	seedDir := t.TempDir()
	runGit(seedDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(seedDir, "f.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seedDir, "add", "f.txt")
	runGit(seedDir, "commit", "-m", "init")
	runGit(seedDir, "remote", "add", "origin", "file://"+bareDir)
	runGit(seedDir, "push", "-u", "origin", "main")
	runGit(bareDir, "update-server-info")

	// Self-signed TLS cert with DNSName "rebind.example.com".
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "rebind.example.com"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"rebind.example.com"},
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}

	tlsSrv := httptest.NewUnstartedServer(http.FileServer(http.Dir(httpRoot)))
	tlsSrv.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)

	caFile := filepath.Join(t.TempDir(), "rebind-ca.pem")
	if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", caFile)
	// Ensure host NO_PROXY=* cannot bypass the per-probe pinned CONNECT proxy.
	t.Setenv("NO_PROXY", "*")
	t.Setenv("no_proxy", "*")

	_, srvPort, err := net.SplitHostPort(tlsSrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	var lookupCalls atomic.Int32
	var mu sync.Mutex
	var dialedAddrs []string

	probe := &hubWorkspaceMigrationGitProbe{
		srv: srv,
		lookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			if lookupCalls.Add(1) == 1 {
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			}
			// Simulate DNS rebinding on any subsequent lookup.
			return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
		},
		dialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialedAddrs = append(dialedAddrs, addr)
			mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, tlsSrv.Listener.Addr().String())
		},
	}

	// 1. Hosted HTTPS probe succeeds through the pinned CONNECT proxy and dials ONLY 93.184.216.34:<port>.
	res, err := probe.ProbeRemote(ctx, workspacemigrate.RemoteProbeInput{
		RemoteURL:        "https://rebind.example.com:" + srvPort + "/org/repo.git",
		NormalizedRemote: "rebind.example.com:" + srvPort + "/org/repo",
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("hosted HTTPS ProbeRemote: %v", err)
	}
	if !res.Reachable || !res.BranchExists || res.ResolvedBranch != "main" {
		t.Fatalf("hosted HTTPS probe = %+v, want Reachable=true BranchExists=true ResolvedBranch=main", res)
	}
	if got := lookupCalls.Load(); got != 1 {
		t.Fatalf("DNS lookup calls = %d, want 1 (no second unpinned lookup)", got)
	}
	mu.Lock()
	gotDialed := append([]string(nil), dialedAddrs...)
	mu.Unlock()
	wantAddr := "93.184.216.34:" + srvPort
	if len(gotDialed) == 0 {
		t.Fatalf("expected CONNECT proxy to dial %q, got 0 dials", wantAddr)
	}
	for _, a := range gotDialed {
		if a != wantAddr {
			t.Fatalf("CONNECT proxy dialed unexpected addr %q, want only %q", a, wantAddr)
		}
	}

	// 2. Hosted git:// probe is refused with remote_unreachable and triggers zero dials.
	mu.Lock()
	dialedAddrs = nil
	mu.Unlock()
	gitRes, err := probe.ProbeRemote(ctx, workspacemigrate.RemoteProbeInput{
		RemoteURL:        "git://rebind.example.com/org/repo.git",
		NormalizedRemote: "rebind.example.com/org/repo",
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("hosted git:// ProbeRemote: %v", err)
	}
	if gitRes.Reachable || gitRes.Detail != "remote unreachable" {
		t.Fatalf("hosted git:// probe = %+v, want Reachable=false Detail=%q", gitRes, "remote unreachable")
	}
	mu.Lock()
	if len(dialedAddrs) != 0 {
		t.Fatalf("hosted git:// probe triggered dials: %v", dialedAddrs)
	}
	mu.Unlock()
}

// TestProjectWorkspaceMigration_SSHProbeNoCreatorSecretOracleAndDryRunIsolation
// verifies that SSH-URL probes use project-only, dry-run-aware HTTPS token
// checks when refusing SSH URLs without a project SSH key:
//  1. A creator's user-scoped GITHUB_TOKEN never flips the SSH refusal message
//     to errSSHCloneURLProjectSecretHTTPSOnly / errSSHCloneURLProjectTokenHTTPSOnly.
//  2. Dry-run SSH probes on a project with a GitHub App installation never
//     write project.GitHubAppStatus or emit PublishProjectUpdated.
func TestProjectWorkspaceMigration_SSHProbeNoCreatorSecretOracleAndDryRunIsolation(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	srv.workstation = true

	backend := secret.NewLocalBackend(s, "wm-ssh-i6-hub", "wm-ssh-i6-secret")
	srv.SetSecretBackend(backend)

	creatorID := uuid.New().String()
	collabID := uuid.New().String()
	if _, _, err := backend.Set(ctx, &secret.SetSecretInput{
		Name: "GITHUB_TOKEN", Value: "creator-personal-token", SecretType: store.SecretTypeEnvironment,
		Target: "GITHUB_TOKEN", Scope: store.ScopeUser, ScopeID: creatorID,
		CreatedBy: creatorID, UpdatedBy: creatorID,
	}); err != nil {
		t.Fatalf("set creator token: %v", err)
	}

	proj := &store.Project{
		ID:        uuid.New().String(),
		Name:      "SSH Probe Oracle Project",
		Slug:      "ssh-probe-oracle",
		OwnerID:   creatorID,
		CreatedBy: creatorID,
		GitRemote: "github.com/org/repo",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	probe := &hubWorkspaceMigrationGitProbe{srv: srv}

	// 1a. ProjectSSHKey disabled: creator's personal token must NOT trigger errSSHCloneURLProjectSecretHTTPSOnly.
	setServerExperimentDefault(t, srv, experiments.ProjectSSHKey, false)
	res, err := probe.ProbeRemote(ctx, workspacemigrate.RemoteProbeInput{
		Project:          proj,
		InitiatorID:      collabID,
		RemoteURL:        "git@github.com:org/repo.git",
		NormalizedRemote: "github.com/org/repo",
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("SSH ProbeRemote (ProjectSSHKey off): %v", err)
	}
	if res.Reachable || res.Detail != errSSHCloneURLUnsupported.Error() {
		t.Fatalf("SSH probe (ProjectSSHKey off) = %+v, want Reachable=false Detail=%q", res, errSSHCloneURLUnsupported.Error())
	}

	// 1b. ProjectSSHKey enabled (no project SSH key): creator's personal token must NOT trigger errSSHCloneURLProjectTokenHTTPSOnly.
	setServerExperimentDefault(t, srv, experiments.ProjectSSHKey, true)
	res, err = probe.ProbeRemote(ctx, workspacemigrate.RemoteProbeInput{
		Project:          proj,
		InitiatorID:      collabID,
		RemoteURL:        "git@github.com:org/repo.git",
		NormalizedRemote: "github.com/org/repo",
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("SSH ProbeRemote (ProjectSSHKey on): %v", err)
	}
	if res.Reachable || res.Detail != errSSHCloneURLNoKey.Error() {
		t.Fatalf("SSH probe (ProjectSSHKey on) = %+v, want Reachable=false Detail=%q", res, errSSHCloneURLNoKey.Error())
	}

	// 2. Dry-run SSH probe on a project with a GitHub App installation must NOT
	// write project.GitHubAppStatus or emit PublishProjectUpdated.
	var statusWrites atomic.Int32
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnUpdateProjectGitHubAppStatus: func(_ context.Context, _ string, _ *store.GitHubAppProjectStatus) error {
				statusWrites.Add(1)
				return errors.New("unexpected status write during SSH dry-run probe")
			},
		}
	})
	fault.Arm()

	pub := &spyProjectUpdatePublisher{}
	srv.events = pub
	srv.config.GitHubAppConfig.AppID = 55555

	installID := int64(88888)
	proj.GitHubInstallationID = &installID
	if err := s.UpdateProject(ctx, proj); err != nil {
		t.Fatalf("UpdateProject: %v", err)
	}

	res, err = probe.ProbeRemote(ctx, workspacemigrate.RemoteProbeInput{
		Project:          proj,
		InitiatorID:      collabID,
		RemoteURL:        "git@github.com:org/repo.git",
		NormalizedRemote: "github.com/org/repo",
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("SSH dry-run ProbeRemote with GitHub App: %v", err)
	}
	if res.Reachable {
		t.Fatalf("expected SSH probe without project key to fail, got Reachable=true")
	}
	if statusWrites.Load() != 0 {
		t.Fatalf("SSH dry-run probe wrote project.GitHubAppStatus %d time(s), want 0", statusWrites.Load())
	}
	if pub.count.Load() != 0 {
		t.Fatalf("SSH dry-run probe emitted PublishProjectUpdated %d time(s), want 0", pub.count.Load())
	}
}
