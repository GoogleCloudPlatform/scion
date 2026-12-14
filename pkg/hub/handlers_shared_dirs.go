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
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// handleProjectSharedDirRoutes is the single authorized entry point for the
// project shared-dirs subtree: list/create, delete-by-name, archive download,
// and the file operations (list, download, upload, write, delete) reached
// under /api/v1/projects/{projectId}/shared-dirs[/{name}[/archive|/files...]].
//
// The project is loaded once here and passed down, and the gate below runs
// before sdPath is parsed into a leaf call, so every arm reached through this
// dispatcher is authorized by construction. This is a floor: a leaf below may
// still apply a stricter check of its own (e.g. restricting a write to a
// UserIdentity caller), and this function does not relax any of those.
func (s *Server) handleProjectSharedDirRoutes(w http.ResponseWriter, r *http.Request, projectID, sdPath string) {
	ctx := r.Context()

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if err == store.ErrNotFound {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Project isolation runs before the authorization check so a cross-project
	// agent caller keeps its 404 and is not told the project exists.
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		if project.ID != agentIdent.ProjectID() {
			NotFound(w, "Project")
			return
		}
	}

	// SECURITY-GATE: CheckAccess — reuses projectWorkspaceAction's read/write
	// split (GET/HEAD/OPTIONS read, everything else update) rather than
	// inlining a second copy of the same method-to-action policy: listing,
	// downloading and archiving shared-dir contents exposes project data
	// without changing it, while every other method creates, overwrites or
	// removes files on disk.
	if !s.authorize(w, r, projectResource(project), projectWorkspaceAction(r.Method)) {
		return
	}

	if sdPath == "" {
		s.handleProjectSharedDirs(w, r, project)
		return
	}

	// Split into name and optional sub-path (e.g. "my-dir/files/some/path")
	parts := strings.SplitN(sdPath, "/", 2)
	name := parts[0]
	rest := ""
	if len(parts) > 1 {
		rest = parts[1]
	}
	switch {
	case rest == "archive":
		s.handleProjectSharedDirArchive(w, r, project, name)
	case strings.HasPrefix(rest, "files"):
		filePath := strings.TrimPrefix(rest, "files")
		filePath = strings.TrimPrefix(filePath, "/")
		s.handleSharedDirFiles(w, r, project, name, filePath)
	case rest == "uploads" || strings.HasPrefix(rest, "uploads/"):
		uploadSubPath := strings.TrimPrefix(rest, "uploads")
		uploadSubPath = strings.TrimPrefix(uploadSubPath, "/")
		s.handleProjectSharedDirUploads(w, r, project, name, uploadSubPath)
	case rest == "":
		s.handleProjectSharedDirByName(w, r, project, name)
	default:
		NotFound(w, "Resource")
	}
}

// handleProjectSharedDirs handles GET (list) and POST (create) on
// /api/v1/projects/{projectId}/shared-dirs. The project has already been
// loaded and authorized by handleProjectSharedDirRoutes; the checks below
// are additional to that gate, not a replacement for it.
//
// Backing-directory contract (ptone/scion#2879, ptone/scion#5834): POST
// records the declaration and then creates the leaf wherever the hub can
// resolve it (createSharedDirLeaf: the shared tree, or the hub host's local
// layout), through the layout authority's Provisioner with the brokers'
// leaf contract. A leaf the hub cannot resolve or create is logged and the
// declaration still stands: the backing directory is then created on first
// use, by each Runtime Broker when an agent of the project starts there
// (pkg/agent resolveSharedDirs, local layout or NFS export), or by the hub
// on the first file write/upload through the shared-dir file routes
// (openSharedDirRoot with createIfMissing). Reads never create it: listing
// a declared but not yet created shared dir answers 200 with an empty
// list, and reading a file in it answers 404.
//
// A hub write only reaches storage the hub itself can resolve
// (resolveSharedDirPath): the NFS export, a hub-managed project's local
// layout on the hub host, or a co-located broker's path for a git project.
// It never creates a remote broker's local copy, which exists only once an
// agent starts on that broker; for a git project with no co-located
// provider and no NFS export a hub write is rejected and creates nothing.
// Creation at agent start is the only path that reaches remote brokers,
// which is why first use, not POST, is the contract on every deployment.
func (s *Server) handleProjectSharedDirs(w http.ResponseWriter, r *http.Request, project *store.Project) {
	ctx := r.Context()

	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return
	}

	switch r.Method {
	case http.MethodGet:
		// Isolation and read access are both enforced by
		// handleProjectSharedDirRoutes before this leaf is ever reached; this
		// case has no check of its own left to duplicate that gate.
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"sharedDirs": sharedDirListEntries(project.SharedDirs),
		})

	case http.MethodPost:
		// Write access check. The UserIdentity guard is load-bearing — keep it
		// even though it duplicates part of the dispatcher's gate — because it
		// refuses agent principals outright, which projectResource's
		// CheckAccess alone would not do if an agent were ever granted
		// project.update through a role binding. Broker principals are
		// already refused unconditionally by CheckAccess itself (Decide
		// fails closed on PrincipalKindBroker), independent of any role
		// binding.
		if userIdent, ok := identity.(UserIdentity); ok {
			decision := s.authzService.CheckAccess(ctx, userIdent, projectResource(project), ActionUpdate)
			if !decision.Allowed {
				Forbidden(w)
				return
			}
		} else {
			Forbidden(w)
			return
		}

		var newDir api.SharedDir
		if err := readJSON(r, &newDir); err != nil {
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}

		// Validate
		if err := api.ValidateSharedDirs([]api.SharedDir{newDir}); err != nil {
			BadRequest(w, err.Error())
			return
		}

		// Check for duplicates
		for _, d := range project.SharedDirs {
			if d.Name == newDir.Name {
				BadRequest(w, "Shared directory "+newDir.Name+" already exists")
				return
			}
		}

		// Refuse colliding with a bound Scion Application's mountName (design §4.5, AC-9).
		if s.applicationsEnabled() {
			if binding, bindErr := s.store.GetProjectAppBinding(ctx, project.ID); bindErr == nil && binding != nil && binding.MountName == newDir.Name {
				writeError(w, http.StatusConflict, ErrCodeAppMountNameConflict,
					"Shared directory name \""+newDir.Name+"\" collides with bound application mountName",
					map[string]interface{}{"mountName": binding.MountName})
				return
			}
		}

		project.SharedDirs = append(project.SharedDirs, newDir)
		if err := s.store.UpdateProject(ctx, project); err != nil {
			writeErrorFromErr(w, err, "")
			return
		}

		s.createSharedDirLeaf(ctx, project, newDir)
		s.events.PublishProjectUpdated(ctx, project)
		writeJSON(w, http.StatusCreated, newDir)

	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// createSharedDirLeaf creates the backing directory of the shared dir sd
// just declared on project, where the hub can resolve it
// (resolveSharedDirPath), through provisioner.Provisioner.EnsureLeaf: on a
// shared backend the confined leaf walk with mode 2775 and the default ACL,
// on the local layout the directory created as the brokers create it. Best
// effort: a shared dir the hub cannot resolve (a git project with no
// co-located broker) or create is logged, and first use creates it.
func (s *Server) createSharedDirLeaf(ctx context.Context, project *store.Project, sd api.SharedDir) {
	resolution, err := s.resolveSharedDirPath(ctx, project, sd.Name)
	if err != nil {
		s.projectsLogger().Debug("shared dir leaf not created at declaration; it is created on first use",
			"project_id", project.ID, "shared_dir", sd.Name, "error", sanitizedStorageError(err))
		return
	}
	p, err := s.leafProvisioner(resolution.Resolved)
	if err == nil {
		_, err = p.EnsureLeaf(resolution.Resolved)
	}
	if err != nil {
		s.projectsLogger().Warn("failed to create the shared dir leaf at declaration; it is created on first use",
			"project_id", project.ID, "shared_dir", sd.Name, "error", sanitizedStorageError(err))
	}
}

// sharedDirListEntry is one shared dir in the GET /shared-dirs response: the
// declaration plus Target, the container path agents mount it at, computed by
// the layout authority (projectfs.SharedDirMount; ptone/scion#5827), so
// clients (terminal drag-drop) never build that path themselves. Target is
// response-only: it is never stored and never read from a request.
type sharedDirListEntry struct {
	api.SharedDir
	Target string `json:"target"`
}

// sharedDirListEntries returns the GET /shared-dirs entries of dirs, never
// nil.
func sharedDirListEntries(dirs []api.SharedDir) []sharedDirListEntry {
	out := make([]sharedDirListEntry, 0, len(dirs))
	for _, d := range dirs {
		out = append(out, sharedDirListEntry{SharedDir: d, Target: projectfs.SharedDirMount(d, "").Target})
	}
	return out
}

// handleProjectSharedDirByName handles DELETE on /api/v1/projects/{projectId}/shared-dirs/{name}.
// The project has already been loaded and authorized by
// handleProjectSharedDirRoutes; the check below is additional to that gate,
// not a replacement for it.
func (s *Server) handleProjectSharedDirByName(w http.ResponseWriter, r *http.Request, project *store.Project, name string) {
	// Method check first, ahead of this leaf's own identity/authorization
	// checks and ahead of the name lookup below, so the response for an
	// unsupported method is 405 regardless of the name's existence or the
	// caller's rights past the dispatcher gate. This runs strictly after
	// handleProjectSharedDirRoutes's authorization gate (the only path that
	// reaches this function at all): a caller not authorized for this
	// project still gets 403/404 from that gate on any method, before this
	// function is ever entered. Do not hoist this check into the dispatcher.
	if r.Method != http.MethodDelete {
		MethodNotAllowed(w, http.MethodDelete)
		return
	}

	ctx := r.Context()
	projectID := project.ID

	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return
	}

	// Write access check. The UserIdentity guard is load-bearing — keep it
	// even though it duplicates part of the dispatcher's gate — because it
	// refuses agent principals outright, which projectResource's
	// CheckAccess alone would not do if an agent were ever granted
	// project.update through a role binding. Broker principals are already
	// refused unconditionally by CheckAccess itself (Decide fails closed on
	// PrincipalKindBroker), independent of any role binding.
	if userIdent, ok := identity.(UserIdentity); ok {
		decision := s.authzService.CheckAccess(ctx, userIdent, projectResource(project), ActionUpdate)
		if !decision.Allowed {
			Forbidden(w)
			return
		}
	} else {
		Forbidden(w)
		return
	}

	found := false
	var removed api.SharedDir
	updated := make([]api.SharedDir, 0, len(project.SharedDirs))
	for _, d := range project.SharedDirs {
		if d.Name == name {
			found = true
			removed = d
			continue
		}
		updated = append(updated, d)
	}

	if !found {
		NotFound(w, "Shared directory")
		return
	}
	// The scratchpad is a Required Mount while the hub's default makes
	// every project have one (design OQ4): it cannot be undeclared.
	if name == attachmentSharedDirName && s.defaultScratchpadEnabled() {
		writeError(w, http.StatusConflict, ErrCodeConflict,
			"the scratchpad shared directory is required while the hub's project default scratchpad is on; disable project_defaults.default_scratchpad via PUT /api/v1/admin/project-defaults first to remove it", nil)
		return
	}

	project.SharedDirs = updated
	if err := s.store.UpdateProject(ctx, project); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Best-effort host directory cleanup. The CLI does this via
	// config.RemoveSharedDir(); the hub resolves the host path through
	// its co-located broker (or hub-managed project path) and removes
	// the directory directly. If the path cannot be resolved (e.g. no
	// co-located broker), we log and continue — the DB record is already
	// removed.
	resolution, resolveErr := s.resolveSharedDirMount(ctx, project, projectfs.SharedDirMount(removed, ""))
	switch {
	case resolveErr != nil:
		slog.WarnContext(ctx, "could not resolve shared directory host path for cleanup",
			"project_id", projectID, "name", name, "error", resolveErr)
	case !resolution.IsLocal:
		slog.WarnContext(ctx, "shared directory path is not local, skipping host cleanup",
			"project_id", projectID, "name", name)
	case resolution.Path == "" || resolution.Path == "/":
		slog.WarnContext(ctx, "resolved shared directory path is empty or root, skipping removal",
			"project_id", projectID, "name", name, "path", resolution.Path)
	case resolution.onSharedBackend():
		// Shared backend (server.project_storage): remove the leaf, as
		// on the local backend below, via DeleteSharedDir, an fd-based walk
		// (subPathRoot/projectID/shared-dirs/<name>) that refuses a
		// symlinked structural component and touches only this one
		// named leaf.
		hostBase, baseErr := resolution.Resolved.ResolvedHostBase()
		if baseErr != nil {
			slog.WarnContext(ctx, "failed to resolve NFS shared directory host base",
				"project_id", projectID, "name", name, "error", baseErr)
			break
		}
		if removeErr := shareddirs.DeleteSharedDir(hostBase, resolution.Resolved.SubPathRoot, project.ID, name); removeErr != nil {
			slog.WarnContext(ctx, "failed to remove NFS shared directory",
				"project_id", projectID, "name", name, "host_base", hostBase, "error", removeErr)
		}
	default:
		if removeErr := os.RemoveAll(resolution.Path); removeErr != nil {
			slog.WarnContext(ctx, "failed to remove shared directory host path",
				"project_id", projectID, "name", name, "path", resolution.Path, "error", removeErr)
		}
	}

	s.events.PublishProjectUpdated(ctx, project)
	w.WriteHeader(http.StatusNoContent)
}
