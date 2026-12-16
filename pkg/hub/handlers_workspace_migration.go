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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/dryrun"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projectremote"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/workspacemigrate"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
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

// serverWorkspaceMover delegates to s.workspaceMigrateTestMover when set in
// tests, otherwise workspacemigrate.OSMover{}.
type serverWorkspaceMover struct {
	s *Server
}

func (m serverWorkspaceMover) inner() workspacemigrate.Mover {
	if m.s.workspaceMigrateTestMover != nil {
		return m.s.workspaceMigrateTestMover
	}
	return workspacemigrate.OSMover{}
}

func (m serverWorkspaceMover) DirExists(path string) (bool, error) {
	return m.inner().DirExists(path)
}

func (m serverWorkspaceMover) SameFilesystem(src, dstParent string) (bool, error) {
	return m.inner().SameFilesystem(src, dstParent)
}

func (m serverWorkspaceMover) CountIrregularPermissions(src string, gid int) (int, error) {
	return m.inner().CountIrregularPermissions(src, gid)
}

func (m serverWorkspaceMover) InspectMoveState(ctx context.Context, paths workspacemigrate.Paths) (workspacemigrate.MoveState, error) {
	return m.inner().InspectMoveState(ctx, paths)
}

func (m serverWorkspaceMover) Move(ctx context.Context, paths workspacemigrate.Paths) (bool, error) {
	return m.inner().Move(ctx, paths)
}

func (m serverWorkspaceMover) FinalizeMove(ctx context.Context, paths workspacemigrate.Paths) error {
	return m.inner().FinalizeMove(ctx, paths)
}

func (m serverWorkspaceMover) Rollback(ctx context.Context, paths workspacemigrate.Paths) error {
	return m.inner().Rollback(ctx, paths)
}

// serverWorkspaceGitProbe delegates to s.workspaceMigrateTestProbe when set in
// tests, otherwise &hubWorkspaceMigrationGitProbe{srv: s}.
type serverWorkspaceGitProbe struct {
	s *Server
}

func (p serverWorkspaceGitProbe) inner() workspacemigrate.GitProbe {
	if p.s.workspaceMigrateTestProbe != nil {
		return p.s.workspaceMigrateTestProbe
	}
	return &hubWorkspaceMigrationGitProbe{srv: p.s}
}

func (p serverWorkspaceGitProbe) ProbeRemote(ctx context.Context, in workspacemigrate.RemoteProbeInput) (workspacemigrate.RemoteProbeResult, error) {
	return p.inner().ProbeRemote(ctx, in)
}

func (p serverWorkspaceGitProbe) InspectWorkspace(ctx context.Context, workspaceDir string) (workspacemigrate.WorkspaceGitStatus, error) {
	return p.inner().InspectWorkspace(ctx, workspaceDir)
}

func (s *Server) workspaceMigrationService() *workspacemigrate.Service {
	s.workspaceMigrateSvcMu.Lock()
	defer s.workspaceMigrateSvcMu.Unlock()
	if s.workspaceMigrateSvc != nil {
		return s.workspaceMigrateSvc
	}
	s.workspaceMigrateSvc = workspacemigrate.NewService(workspacemigrate.Deps{
		Projects:   s.store,
		Agents:     s.store,
		Migrations: s.store,
		ResolvePaths: func(_ context.Context, p *store.Project, preserveAs string) (workspacemigrate.Paths, error) {
			return s.resolveWorkspaceMigrationPaths(p, preserveAs)
		},
		ValidateGitRemote: func(remote string) string {
			if msg := validateCloneGitRemote(remote); msg != "" {
				return msg
			}
			if len(s.config.AllowedCloneHosts) > 0 {
				derived := projectremote.DeriveGitConfigLenient(remote)
				cloneURL := resolveCloneURL(derived.CloneURL, derived.GitRemote)
				if err := checkHubProjectCloneURL(cloneURL, s.config.AllowedCloneHosts); err != nil {
					return err.Error()
				}
			}
			return ""
		},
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
		SupportedRunningRuntimesFn: func() map[string]bool {
			if s.workspaceMigrateSupportedRuntimes != nil {
				return s.workspaceMigrateSupportedRuntimes
			}
			return workspacemigrate.SupportedRunningRuntimesForStorage(s.config.ProjectStorageConfig)
		},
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
		Mover:           serverWorkspaceMover{s: s},
		GitProbe:        serverWorkspaceGitProbe{s: s},
		Reincarnator:    &hubAgentReincarnator{srv: s},
		LeaseOwner:      s.instanceID,
		SyncExecutionFn: func() bool { return s.workspaceMigrateSync },
	})
	return s.workspaceMigrateSvc
}

// shouldReconcileWorkspaceMigrations enforces design §6: the reconciler runs
// only when the hub.workspace_migration experiment is enabled, or when active
// resumable rows exist in the DB.
func (s *Server) shouldReconcileWorkspaceMigrations(ctx context.Context) bool {
	if s.experimentEnabled(experiments.WorkspaceMigration) {
		return true
	}
	hasActive, err := s.store.HasActiveProjectWorkspaceMigrations(ctx)
	if err != nil {
		slog.Warn("workspace migration reconciler: check active rows failed", "error", err)
		return false
	}
	return hasActive
}

func (s *Server) reconcileWorkspaceMigrations(ctx context.Context) {
	if s.store == nil {
		return
	}
	if !s.shouldReconcileWorkspaceMigrations(ctx) {
		return
	}
	n, err := s.workspaceMigrationService().Reconcile(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("workspace migration reconciler: sweep failed", "error", err)
		return
	}
	if n > 0 {
		slog.Info("workspace migration reconciler: processed expired migrations", "count", n, "instance_id", s.instanceID)
	}
}

func (s *Server) workspaceMigrationReconcileHandler() func(context.Context) {
	return func(ctx context.Context) {
		s.reconcileWorkspaceMigrations(ctx)
	}
}

func (s *Server) startWorkspaceMigrationStartupReconcile(ctx context.Context) {
	s.workspaceMigrateSvcMu.Lock()
	if s.workspaceMigrateStartupDone != nil {
		s.workspaceMigrateSvcMu.Unlock()
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	done := make(chan struct{})
	s.workspaceMigrateStartupCancel = cancel
	s.workspaceMigrateStartupDone = done
	s.workspaceMigrateSvcMu.Unlock()

	go func() {
		defer close(done)
		defer cancel()
		s.reconcileWorkspaceMigrations(rctx)
	}()
}

func (s *Server) stopWorkspaceMigrationWork(ctx context.Context) {
	s.workspaceMigrateSvcMu.Lock()
	startupCancel := s.workspaceMigrateStartupCancel
	startupDone := s.workspaceMigrateStartupDone
	s.workspaceMigrateSvcMu.Unlock()

	if startupCancel != nil {
		startupCancel()
	}
	if startupDone != nil {
		select {
		case <-startupDone:
		case <-ctx.Done():
		}
	}

	// Snapshot the service AFTER startup reconcile has finished so a lazily
	// initialized Service is never missed by Shutdown.
	s.workspaceMigrateSvcMu.Lock()
	svc := s.workspaceMigrateSvc
	s.workspaceMigrateSvcMu.Unlock()

	if svc != nil {
		if err := svc.Shutdown(ctx); err != nil {
			slog.Warn("workspace migration workers did not finish before shutdown deadline", "error", err)
		}
	}
}

const (
	defaultReincarnatePollInterval = 200 * time.Millisecond
	defaultReincarnateWaitTimeout  = 10 * time.Minute
)

// bufferedResponseWriter captures an in-process HTTP handler response without
// pulling net/http/httptest into production binaries.
type bufferedResponseWriter struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func newBufferedResponseWriter() *bufferedResponseWriter {
	return &bufferedResponseWriter{
		header: make(http.Header),
		status: http.StatusOK,
	}
}

func (b *bufferedResponseWriter) Header() http.Header         { return b.header }
func (b *bufferedResponseWriter) WriteHeader(statusCode int)  { b.status = statusCode }
func (b *bufferedResponseWriter) Write(p []byte) (int, error) { return b.body.Write(p) }

func extractAPIError(body []byte, status int) (code, msg string) {
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		code = envelope.Error.Code
		if code == "" {
			code = envelope.Code
		}
		msg = envelope.Error.Message
		if msg == "" {
			msg = envelope.Message
		}
		if msg != "" {
			return code, msg
		}
	}
	if txt := strings.TrimSpace(string(body)); txt != "" {
		return code, txt
	}
	return code, http.StatusText(status)
}

// classifyReincarnateHTTPError maps a non-202 response from
// handleReincarnateAgent to a batch outcome. Only caller-permission denials
// (HTTP 403 with ErrCodeForbidden or empty code) are classified as "skipped";
// non-permission 403s such as broker_policy.admin_managed_only and
// identity_assign_denied are genuine reincarnation failures.
func classifyReincarnateHTTPError(status int, body []byte) (outcome, detail string) {
	code, msg := extractAPIError(body, status)
	if status == http.StatusForbidden && (code == "" || code == ErrCodeForbidden) {
		return store.WorkspaceMigrationReincarnationOutcomeSkipped, msg
	}
	return store.WorkspaceMigrationReincarnationOutcomeFailed, msg
}

// hubAgentReincarnator adapts Server.handleReincarnateAgent to
// workspacemigrate.AgentReincarnator so batch reincarnation reuses the exact
// same authz, workspace-gate, capacity, and worker pipeline as single-agent
// reincarnation.
type hubAgentReincarnator struct {
	srv *Server
}

func (r *hubAgentReincarnator) pollInterval() time.Duration {
	if r.srv.workspaceMigrateReincarnatePollInterval > 0 {
		return r.srv.workspaceMigrateReincarnatePollInterval
	}
	return defaultReincarnatePollInterval
}

func (r *hubAgentReincarnator) ReincarnateAgent(ctx context.Context, agent store.Agent, handoff string) workspacemigrate.ReincarnateResult {
	payload, err := json.Marshal(ReincarnateAgentRequest{Handoff: handoff})
	if err != nil {
		return workspacemigrate.ReincarnateResult{
			Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
			Detail:  fmt.Sprintf("marshal reincarnate request: %v", err),
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/agents/"+agent.ID+"/reincarnate", bytes.NewReader(payload))
	if err != nil {
		return workspacemigrate.ReincarnateResult{
			Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
			Detail:  fmt.Sprintf("build reincarnate request: %v", err),
		}
	}
	req.Header.Set("Content-Type", "application/json")

	bw := newBufferedResponseWriter()
	r.srv.handleReincarnateAgent(bw, req, agent.ID)

	if bw.status != http.StatusAccepted {
		outcome, detail := classifyReincarnateHTTPError(bw.status, bw.body.Bytes())
		return workspacemigrate.ReincarnateResult{
			Outcome: outcome,
			Detail:  detail,
		}
	}

	var resp ReincarnateAgentResponse
	if err := json.Unmarshal(bw.body.Bytes(), &resp); err != nil || resp.ReincarnationID == "" {
		return workspacemigrate.ReincarnateResult{
			Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
			Detail:  "reincarnate accepted without reincarnationId",
		}
	}

	// Poll the reincarnation record until the background worker reaches a
	// terminal state (completed or failed).
	waitCtx, cancel := context.WithTimeout(ctx, defaultReincarnateWaitTimeout)
	defer cancel()

	ticker := time.NewTicker(r.pollInterval())
	defer ticker.Stop()

	for {
		rec, getErr := r.srv.store.GetAgentReincarnation(waitCtx, resp.ReincarnationID)
		if getErr == nil && rec != nil && !store.IsAgentReincarnationStateNonTerminal(rec.State) {
			if rec.State == store.AgentReincarnationStateCompleted {
				return workspacemigrate.ReincarnateResult{
					ReincarnationID: rec.ID,
					Outcome:         store.WorkspaceMigrationReincarnationOutcomeCompleted,
				}
			}
			return workspacemigrate.ReincarnateResult{
				ReincarnationID: rec.ID,
				Outcome:         store.WorkspaceMigrationReincarnationOutcomeFailed,
				Detail:          rec.Error,
			}
		}

		select {
		case <-waitCtx.Done():
			return workspacemigrate.ReincarnateResult{
				ReincarnationID: resp.ReincarnationID,
				Outcome:         store.WorkspaceMigrationReincarnationOutcomeFailed,
				Detail:          fmt.Sprintf("waiting for reincarnation %s: %v", resp.ReincarnationID, waitCtx.Err()),
			}
		case <-ticker.C:
		}
	}
}

func deriveWorkspaceMigrationGitConfig(rawRemote, defaultBranch string) (string, map[string]string, *api.GitCloneConfig) {
	derived := projectremote.DeriveGitConfigLenient(rawRemote)
	normRemote := derived.GitRemote
	cloneURL := derived.CloneURL
	sourceURL := derived.SourceURL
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
//   - POST /api/v1/projects/{id}/workspace-migrations/{mid}/resolve (admin only)
//   - POST /api/v1/projects/{id}/workspace-migrations/{mid}/reincarnate
//
// Gated behind hub.workspace_migration. Start/latest require user identity
// with project.update; resolve requires an interactive admin session with
// hub.maintenance.execute.
func (s *Server) handleProjectWorkspaceMigrations(w http.ResponseWriter, r *http.Request, projectID, subPath string) {
	// Dispatch admin-only /{mid}/resolve before project.update (authz-before-read).
	if parts := strings.Split(subPath, "/"); len(parts) == 2 && parts[0] != "" && parts[1] == "resolve" {
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleResolveProjectWorkspaceMigration(w, r, projectID, parts[0])
		return
	}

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
		s.handleStartProjectWorkspaceMigration(w, r, project, userIdent)
	case "latest":
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleGetLatestProjectWorkspaceMigration(w, r, project, userIdent)
	default:
		if strings.HasSuffix(subPath, "/reincarnate") {
			mid := strings.TrimSuffix(subPath, "/reincarnate")
			if mid != "" && !strings.Contains(mid, "/") {
				if r.Method != http.MethodPost {
					MethodNotAllowed(w, http.MethodPost)
					return
				}
				s.handleReincarnateProjectWorkspaceMigration(w, r, project, mid, userIdent)
				return
			}
		}
		NotFound(w, "route")
	}
}

const redactedNeedsAttentionDetail = "workspace migration requires hub administrator attention; contact an administrator to resolve"

// callerCanExecuteHubMaintenance evaluates whether user holds
// hub.maintenance.execute through a read-only AuthzService view so response
// redaction on polling routes never emits decision audit records.
func callerCanExecuteHubMaintenance(ctx context.Context, s *Server, user UserIdentity) bool {
	if s == nil || s.authzService == nil || s.store == nil || user == nil {
		return false
	}
	roSvc := s.authzService.ReadOnlyView(dryrun.NewReadOnlyStore(s.store))
	if roSvc == nil {
		return false
	}
	decision := roSvc.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   Resource{Type: "hub", ID: "hub"},
		Action:     Action("update"),
		Permission: "hub.maintenance.execute",
	})
	return decision.Allowed
}

// redactMigrationForCaller returns a response-safe projection of mig for user.
// When mig is in needs_attention and user lacks hub.maintenance.execute,
// ErrorDetail is replaced with a path-free message on a shallow copy.
func redactMigrationForCaller(ctx context.Context, s *Server, user UserIdentity, mig *store.ProjectWorkspaceMigration) *store.ProjectWorkspaceMigration {
	if mig == nil || mig.State != store.WorkspaceMigrationStateNeedsAttention {
		return mig
	}
	if callerCanExecuteHubMaintenance(ctx, s, user) {
		return mig
	}
	cp := *mig
	cp.ErrorDetail = redactedNeedsAttentionDetail
	return &cp
}

func (s *Server) handleStartProjectWorkspaceMigration(w http.ResponseWriter, r *http.Request, project *store.Project, userIdent UserIdentity) {
	initiatorID := userIdent.ID()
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
		"migration": redactMigrationForCaller(r.Context(), s, userIdent, res.Migration),
	})
}

func (s *Server) handleGetLatestProjectWorkspaceMigration(w http.ResponseWriter, r *http.Request, project *store.Project, userIdent UserIdentity) {
	mig, err := s.store.GetLatestProjectWorkspaceMigration(r.Context(), project.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Workspace migration")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if pErr := s.workspaceMigrationService().PopulateStaleAgents(r.Context(), mig); pErr != nil {
		slog.Warn("workspace migration: failed to populate stale agents",
			"migration_id", mig.ID, "project_id", mig.ProjectID, "error", pErr)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"migration": redactMigrationForCaller(r.Context(), s, userIdent, mig),
	})
}

func (s *Server) handleResolveProjectWorkspaceMigration(w http.ResponseWriter, r *http.Request, projectID, migrationID string) {
	ctx := r.Context()
	if _, ok := s.requireSessionCredentialFor(w, ctx, authzop.ReasonHostOperations); !ok {
		return
	}
	actor, ok := s.requireWritePermission(w, r, "hub.maintenance.execute")
	if !ok {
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

	var req workspacemigrate.ResolveRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	mig, err := s.workspaceMigrationService().Resolve(ctx, project, migrationID, req)
	if err != nil {
		slog.InfoContext(ctx, "workspace migration admin resolve",
			"actor_id", actor.ID(),
			"actor_email", actor.Email(),
			"project_id", project.ID,
			"migration_id", migrationID,
			"action", req.Action,
			"error", err,
		)
		if errors.Is(err, workspacemigrate.ErrInvalidRequest) {
			BadRequest(w, err.Error())
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Workspace migration")
			return
		}
		if errors.Is(err, workspacemigrate.ErrInvalidState) {
			Conflict(w, err.Error())
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	slog.InfoContext(ctx, "workspace migration admin resolve",
		"actor_id", actor.ID(),
		"actor_email", actor.Email(),
		"project_id", project.ID,
		"migration_id", migrationID,
		"action", req.Action,
		"result_state", mig.State,
	)

	writeJSON(w, http.StatusOK, map[string]any{
		"migration": mig,
	})
}

func (s *Server) handleReincarnateProjectWorkspaceMigration(w http.ResponseWriter, r *http.Request, project *store.Project, migrationID string, userIdent UserIdentity) {
	var req workspacemigrate.ReincarnateRequest
	if err := readJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	svc := s.workspaceMigrationService()
	mig, err := svc.ReincarnateBatch(r.Context(), project, migrationID, req)
	if err != nil {
		if errors.Is(err, workspacemigrate.ErrInvalidRequest) {
			BadRequest(w, err.Error())
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Workspace migration")
			return
		}
		if errors.Is(err, workspacemigrate.ErrReincarnationInProgress) || errors.Is(err, workspacemigrate.ErrMigrationNotCommitted) {
			Conflict(w, err.Error())
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"migration": redactMigrationForCaller(r.Context(), s, userIdent, mig),
	})
}
