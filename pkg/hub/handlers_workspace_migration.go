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
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/workspacemigrate"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// checkWorkspaceMigrationClaimInStore is the single shared helper for §4's
// start-race double-check and background-writer skip: it reads whether
// projectID currently holds an active workspace migration claim and returns
// store.ErrWorkspaceMigrationInProgress if so.
func checkWorkspaceMigrationClaimInStore(ctx context.Context, st store.ProjectWorkspaceMigrationStore, projectID string) error {
	if projectID == "" || st == nil {
		return nil
	}
	_, err := st.GetActiveProjectWorkspaceMigration(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return store.ErrWorkspaceMigrationInProgress
}

// checkWorkspaceMigrationClaim checks whether projectID holds an active
// workspace migration claim on s.store.
func (s *Server) checkWorkspaceMigrationClaim(ctx context.Context, projectID string) error {
	return checkWorkspaceMigrationClaimInStore(ctx, s.store, projectID)
}

func (s *Server) workspaceMigrationService() *workspacemigrate.Service {
	gitProbe := s.workspaceMigrateTestProbe
	if gitProbe == nil {
		gitProbe = &hubWorkspaceMigrationGitProbe{srv: s}
	}
	return workspacemigrate.NewService(workspacemigrate.Deps{
		Projects:   s.store,
		Agents:     s.store,
		Migrations: s.store,
		ResolvePaths: func(_ context.Context, p *store.Project, preserveAs string) (workspacemigrate.Paths, error) {
			return s.resolveWorkspaceMigrationPaths(p, preserveAs)
		},
		ValidateGitRemote: validateCloneGitRemote,
		DeriveGitConfig:   deriveWorkspaceMigrationGitConfig,
		WithProvisionLock: s.withProjectWorkspaceMigrationLock,
		IsStorageMigrationRunning: func(ctx context.Context) (bool, error) {
			runs, err := s.store.ListMaintenanceRuns(ctx, "project-storage-migrate", 1)
			if err != nil {
				return false, err
			}
			return len(runs) > 0 && maintenanceRunInFlight(runs[0].Status), nil
		},
		PublishProjectUpdated: func(ctx context.Context, p *store.Project) {
			if s.events != nil && p != nil {
				s.events.PublishProjectUpdated(ctx, p)
			}
		},
		SupportedRunningRuntimes: workspacemigrate.SupportedRunningRuntimesForStorage(s.config.ProjectStorageConfig),
		BrokerOS: func(brokerID string) string {
			// The hub does not yet receive broker host OS in registration or
			// heartbeat data; fail closed for remote brokers and report the
			// hub's own runtime.GOOS only for its co-located embedded broker(s).
			if !s.isEmbeddedBroker(brokerID) {
				return ""
			}
			if s.workspaceMigrateTestHostOS != "" {
				return s.workspaceMigrateTestHostOS
			}
			return runtime.GOOS
		},
		Mover:         s.workspaceMigrateTestMover,
		GitProbe:      gitProbe,
		SyncExecution: s.workspaceMigrateSync,
	})
}

// isRawSSHRemote reports whether raw is an explicit SSH remote URL (ssh://,
// git+ssh://, ssh+git://) or an SCP-style login@host:path address. Schemeless
// canonical remotes with a port (e.g. git.example.com:8443/org/repo) return false.
func isRawSSHRemote(raw string) bool {
	u := strings.TrimSpace(raw)
	if scheme, _, ok := strings.Cut(u, "://"); ok {
		switch strings.ToLower(scheme) {
		case "ssh", "git+ssh", "ssh+git":
			return true
		}
		return false
	}
	_, _, _, ok := splitSCPRemote(u)
	return ok
}

// normalizeRawSSHScheme lowercases an explicit scheme prefix (e.g. SSH:// -> ssh://)
// while leaving SCP-style addresses unchanged.
func normalizeRawSSHScheme(raw string) string {
	if scheme, rest, ok := strings.Cut(raw, "://"); ok {
		return strings.ToLower(scheme) + "://" + rest
	}
	return raw
}

func deriveWorkspaceMigrationGitConfig(rawRemote, defaultBranch string) (string, map[string]string, *api.GitCloneConfig) {
	strippedRaw := util.StripGitURLCredentials(strings.TrimSpace(rawRemote))
	normRemote := util.NormalizeGitRemote(strippedRaw)
	cloneURL := util.ToHTTPSCloneURL(normRemote)
	if isRawSSHRemote(strippedRaw) {
		cloneURL = normalizeRawSSHScheme(strippedRaw)
	}
	sourceURL := util.SanitizeGitSourceURL(normRemote)
	if defaultBranch == "" {
		defaultBranch = workspacemigrate.DefaultBranch
	}
	labels := map[string]string{
		store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
		store.LabelCloneURL:      cloneURL,
		store.LabelDefaultBranch: defaultBranch,
	}
	if sourceURL != "" {
		labels[store.LabelSourceURL] = sourceURL
	}
	depth := 1
	cloneCfg := &api.GitCloneConfig{
		URL:    resolveCloneURL(cloneURL, normRemote),
		Branch: defaultBranch,
		Depth:  &depth,
	}
	return normRemote, labels, cloneCfg
}

func (s *Server) resolveWorkspaceMigrationPaths(project *store.Project, preserveAs string) (workspacemigrate.Paths, error) {
	wsResolved, err := s.projectWorkspaceResolved(project)
	if err != nil {
		return workspacemigrate.Paths{}, err
	}
	layout, err := s.projectStorageLayout()
	if err != nil {
		return workspacemigrate.Paths{}, err
	}
	sdLayout := layout.SharedDirLayout()
	crossFSSplit := layout.SharedDirs != nil && layout.Backend != sdLayout.Backend

	if !s.workspaceBackendShared() {
		destPath, err := projectRecordSharedDirPath(project, preserveAs)
		if err != nil {
			return workspacemigrate.Paths{}, err
		}
		return workspacemigrate.Paths{
			Source:           wsResolved.HostPath,
			Dest:             destPath,
			SharedDirsParent: filepath.Dir(destPath),
			LocalBackend:     true,
			CrossFSSplit:     crossFSSplit,
			OwnerGID:         -1,
		}, nil
	}

	sdResolved, err := sdLayout.Resolve(
		projectfs.Project{ID: project.ID, Slug: project.Slug}, "",
		projectfs.SharedDirMount(api.SharedDir{Name: preserveAs}, ""),
	)
	if err != nil {
		return workspacemigrate.Paths{}, fmt.Errorf("resolve shared dir destination: %w", err)
	}
	ownerGID := -1
	if sdLayout.GID > 0 {
		ownerGID = sdLayout.GID
	}
	return workspacemigrate.Paths{
		Source:           wsResolved.HostPath,
		Dest:             sdResolved.HostPath,
		SharedDirsParent: filepath.Dir(sdResolved.HostPath),
		LocalBackend:     false,
		CrossFSSplit:     crossFSSplit,
		OwnerGID:         ownerGID,
	}, nil
}

// handleProjectWorkspaceMigrations dispatches:
//   - POST /api/v1/projects/{id}/workspace-migrations
//   - GET  /api/v1/projects/{id}/workspace-migrations/latest
//
// Gated behind hub.workspace_migration; requires user identity with
// project.update on the project.
func (s *Server) handleProjectWorkspaceMigrations(w http.ResponseWriter, r *http.Request, projectID, subPath string) {
	ctx := r.Context()

	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return
	}
	userIdent, ok := identity.(UserIdentity)
	if !ok {
		Forbidden(w)
		return
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	decision := s.authzService.CheckAccess(ctx, userIdent, projectResource(project), ActionUpdate)
	if !decision.Allowed {
		Forbidden(w)
		return
	}

	switch subPath {
	case "":
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleStartProjectWorkspaceMigration(w, r, project, userIdent.ID())
	case "latest":
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleGetLatestProjectWorkspaceMigration(w, r, project)
	default:
		NotFound(w, "route")
	}
}

func (s *Server) handleStartProjectWorkspaceMigration(w http.ResponseWriter, r *http.Request, project *store.Project, initiatorID string) {
	var req workspacemigrate.Request
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	svc := s.workspaceMigrationService()
	if req.DryRun {
		res, err := svc.DryRun(r.Context(), project, initiatorID, req)
		if err != nil {
			if errors.Is(err, workspacemigrate.ErrInvalidRequest) {
				BadRequest(w, err.Error())
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}

	res, err := svc.Start(r.Context(), project, initiatorID, req)
	if err != nil {
		if errors.Is(err, workspacemigrate.ErrInvalidRequest) {
			BadRequest(w, err.Error())
			return
		}
		if errors.Is(err, workspacemigrate.ErrPreflightBlocked) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"code":      res.Preflight.BlockCode,
				"preflight": res.Preflight.Checks,
			})
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	status := http.StatusAccepted
	if res.Replay {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{
		"migration": res.Migration,
	})
}

func (s *Server) handleGetLatestProjectWorkspaceMigration(w http.ResponseWriter, r *http.Request, project *store.Project) {
	mig, err := s.store.GetLatestProjectWorkspaceMigration(r.Context(), project.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Workspace migration")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migration": mig,
	})
}
