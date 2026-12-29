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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/filterquery"
	"github.com/GoogleCloudPlatform/scion/pkg/filterquery/schemas"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/agentinterrupt"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/labels"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs/provisioner"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/google/uuid"
)

type ListProjectsResponse struct {
	Projects     []ProjectWithCapabilities `json:"projects"`
	NextCursor   string                    `json:"nextCursor,omitempty"`
	TotalCount   int                       `json:"totalCount"`
	Capabilities *Capabilities             `json:"_capabilities,omitempty"`
}

type CreateProjectRequest struct {
	ID        string `json:"id,omitempty"`
	Slug      string `json:"slug,omitempty"`
	Name      string `json:"name"`
	GitRemote string `json:"gitRemote,omitempty"`
	// WorkspaceMode is the create-only workspace sharing mode, stored as the
	// server-owned scion.dev/workspace-mode label. Git projects accept
	// "shared", "per-agent" (own git clone per agent) or "worktree-per-agent";
	// non-git (hub-managed) projects accept "shared" or "per-agent" (empty
	// private directory per agent). Absent means no label (non-git: shared).
	// Unknown values and worktree-per-agent without a git remote are 400s; a
	// raw Labels entry for the key must match this field (or is stripped when
	// this field is empty).
	WorkspaceMode string            `json:"workspaceMode,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	GitHubToken   string            `json:"githubToken,omitempty"`
}

type RegisterProjectRequest struct {
	ID        string                     `json:"id,omitempty"` // Client-provided project ID
	Name      string                     `json:"name"`
	GitRemote string                     `json:"gitRemote"`
	Path      string                     `json:"path,omitempty"`
	BrokerID  string                     `json:"brokerId,omitempty"` // Link to existing broker (two-phase flow)
	Broker    *RegisterProjectBrokerInfo `json:"broker,omitempty"`   // DEPRECATED: Use BrokerID with two-phase registration
	Profiles  []string                   `json:"profiles,omitempty"`
	Labels    map[string]string          `json:"labels,omitempty"`
}

type RegisterProjectBrokerInfo struct {
	ID           string                    `json:"id,omitempty"`
	Name         string                    `json:"name"`
	Version      string                    `json:"version,omitempty"`
	Capabilities *store.BrokerCapabilities `json:"capabilities,omitempty"`
}

type RegisterProjectResponse struct {
	Project     *store.Project           `json:"project"`
	Broker      *store.RuntimeBroker     `json:"broker,omitempty"`
	Created     bool                     `json:"created"`
	Matches     []hubclient.ProjectMatch `json:"matches,omitempty"`     // Populated when multiple projects share the same git remote
	BrokerToken string                   `json:"brokerToken,omitempty"` // DEPRECATED: use two-phase registration
	SecretKey   string                   `json:"secretKey,omitempty"`   // DEPRECATED: secrets only from /brokers/join; set only when this request minted the broker's first secret
}

// AddProviderRequest is the request for adding a broker as a project provider.
type AddProviderRequest struct {
	BrokerID  string `json:"brokerId"`
	LocalPath string `json:"localPath,omitempty"`
}

// AddProviderResponse is the response after adding a provider.
type AddProviderResponse struct {
	Provider *store.ProjectProvider `json:"provider"`
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listProjects(w, r)
	case http.MethodPost:
		s.createProject(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	if !checkAgentReadScope(w, r) {
		return
	}

	ctx := r.Context()
	query := r.URL.Query()
	identity := GetIdentityFromContext(ctx)

	// RS2: Unauthenticated callers get an empty list immediately.
	if identity == nil {
		writeJSON(w, http.StatusOK, ListProjectsResponse{
			Projects:   []ProjectWithCapabilities{},
			TotalCount: 0,
		})
		return
	}

	// RS2: Resolve authorization scope FIRST — before building filter or cursor
	// binding. This is the single authoritative scope decision for the request.
	// Resolution dependency failures fail closed with 500; None is a legitimate
	// authorization result producing an empty list without a broad query.
	scopeResult, err := s.authzService.ResolveListScopes(ctx, identity, "project.list")
	if err != nil {
		logAuthzCheckFault(ctx, nil, "list_projects_scope",
			"listProjects: authorization scope resolution failed (fail-closed)", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"unable to resolve authorization", nil)
		return
	}

	if scopeResult.Scopes.IsNone() {
		// Legitimate no-authority result. Return empty list without querying
		// the store. No broad resource query is issued for None.
		//
		// Scope capabilities are still computed and returned. The scope
		// resolved above is project.list — "which projects may you
		// enumerate" — and None is the right answer for a member of no
		// projects. But project.create is hub-scoped: it comes from a
		// system-scope role binding and does not depend on listing any
		// project. Omitting capabilities here conflated the two and hid
		// the "Create Project" button from every user until they somehow
		// obtained their first project, because _capabilities is
		// `omitempty` and the client's can() fails closed on undefined.
		writeJSON(w, http.StatusOK, ListProjectsResponse{
			Projects:     []ProjectWithCapabilities{},
			TotalCount:   0,
			Capabilities: s.authzService.ComputeScopeCapabilities(ctx, identity, "", "", "project"),
		})
		return
	}

	// Sanitize optional search parameter: trim whitespace, bound length,
	// and reject strings that are effectively empty after trimming.
	searchRaw := strings.TrimSpace(query.Get("search"))
	if len(searchRaw) > 200 {
		searchRaw = searchRaw[:200]
	}

	filter := store.ProjectFilter{
		OwnerID:   query.Get("ownerId"),
		GitRemote: util.NormalizeGitRemote(query.Get("gitRemote")),
		BrokerID:  query.Get("brokerId"),
		Name:      query.Get("name"),
		Slug:      query.Get("slug"),
		Search:    searchRaw,
	}

	// Template filtering: default to excluding template projects.
	// ?isTemplate=true returns only templates; absent or false excludes them.
	switch query.Get("isTemplate") {
	case "true":
		isTemplate := true
		filter.IsTemplate = &isTemplate
	case "false", "":
		isTemplate := false
		filter.IsTemplate = &isTemplate
	default:
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"isTemplate must be 'true' or 'false'", nil)
		return
	}

	// RS2: Push the authorized project predicate into the store filter.
	// This INTERSECTS with all other caller filters — it never replaces
	// or unions with them. For All, AuthorizedProjectIDs remains nil (no
	// filter restriction — the scope truly is system-wide), but project-
	// scoped constraint exclusions still apply.
	if !scopeResult.Scopes.IsAll() {
		filter.AuthorizedProjectIDs = canonicalizeStringSlice(scopeResult.Scopes.ProjectIDs())
	}
	if len(scopeResult.ExcludedProjectIDs) > 0 {
		filter.ExcludedProjectIDs = canonicalizeStringSlice(append([]string{}, scopeResult.ExcludedProjectIDs...))
	}

	classification, err := s.resolveProjectListClassification(
		ctx, identity, query.Get("scope"), query.Get("mine") == "true", scopeResult, "listProjects")
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"unable to resolve authorization", nil)
		return
	}
	filter.MemberOrOwnerIDs = classification.OwnedProjectIDs
	filter.MemberProjectIDs = classification.SharedProjectIDs
	filter.ExcludedProjectIDs = append(filter.ExcludedProjectIDs, classification.ExcludedOwnedProjectIDs...)

	limit := 500
	if l := query.Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	// Finding 8: Canonicalize all set-like filter fields before hashing.
	// ExcludedProjectIDs may have been appended to by Shared filter.
	if len(filter.ExcludedProjectIDs) > 0 {
		filter.ExcludedProjectIDs = canonicalizeStringSlice(filter.ExcludedProjectIDs)
	}
	if len(filter.MemberOrOwnerIDs) > 1 {
		filter.MemberOrOwnerIDs = canonicalizeStringSlice(filter.MemberOrOwnerIDs)
	}
	if len(filter.MemberProjectIDs) > 1 {
		filter.MemberProjectIDs = canonicalizeStringSlice(filter.MemberProjectIDs)
	}

	// RS2: Cursor binding computed AFTER authorization scope and all caller
	// filters are set. The binding includes the authorization predicate and
	// principal/credential context so a cursor minted before an authority,
	// group, constraint, or credential-scope change cannot be replayed.
	cursorBinding := scopedCursorBinding("projects", filter, identity)
	cursor := query.Get("cursor")
	if cursor != "" {
		if err := validateAuthorizedListCursor(cursor, cursorBinding); err != nil {
			writeInvalidCursor(w)
			return
		}
	}

	result, err := s.store.ListProjects(ctx, filter, store.ListOptions{Limit: limit, Cursor: cursor, CursorBinding: cursorBinding})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	items, nextCursor, totalCount := result.Items, result.NextCursor, result.TotalCount

	// RS2: Enrichment runs only after the authorized store result is obtained.
	// It must not trigger lookups for filtered-out resources.
	s.enrichProjectOwnerNames(ctx, items)

	// Compute per-item and scope capabilities for authorized items.
	projects := make([]ProjectWithCapabilities, 0, len(items))
	resources := make([]Resource, len(items))
	for i := range items {
		resources[i] = projectResource(&items[i])
	}
	for i, cap := range s.authzService.ComputeCapabilitiesBatch(ctx, identity, resources, "project") {
		projects = append(projects, ProjectWithCapabilities{Project: items[i], Cap: cap})
	}

	scopeCap := s.authzService.ComputeScopeCapabilities(ctx, identity, "", "", "project")

	writeJSON(w, http.StatusOK, ListProjectsResponse{
		Projects:     projects,
		NextCursor:   nextCursor,
		TotalCount:   totalCount,
		Capabilities: scopeCap,
	})
}

// applyNewProjectDefaults stamps Hub-level default shared directories and
// default agent authorization role annotations onto a newly created project
// when not already set. Shared by blank project create and project bundle
// import so both enforce the same create-time defaults.
func (s *Server) applyNewProjectDefaults(project *store.Project) {
	if len(project.SharedDirs) == 0 {
		project.SharedDirs = s.defaultProjectSharedDirs()
	}
	if defaults := s.hubAgentDefaults(); defaults.DefaultMaxAgentRole != "" || defaults.DefaultAgentRole != "" || defaults.DefaultInstallationAgentRole != "" {
		if project.Annotations == nil {
			project.Annotations = make(map[string]string)
		}
		if defaults.DefaultMaxAgentRole != "" {
			if _, exists := project.Annotations[projectSettingMaxAgentRole]; !exists {
				project.Annotations[projectSettingMaxAgentRole] = defaults.DefaultMaxAgentRole
			}
		}
		if defaults.DefaultAgentRole != "" {
			if _, exists := project.Annotations[projectSettingDefaultAgentRole]; !exists {
				project.Annotations[projectSettingDefaultAgentRole] = defaults.DefaultAgentRole
			}
		}
		if defaults.DefaultInstallationAgentRole != "" {
			if _, exists := project.Annotations[projectSettingDefaultInstallationAgentRole]; !exists {
				project.Annotations[projectSettingDefaultInstallationAgentRole] = defaults.DefaultInstallationAgentRole
			}
		}
	}
}

// reserveProjectCreateQuota checks and reserves a max_projects_per_user quota
// slot for creatorID/projectID. On failure it writes the HTTP error response
// and returns ok=false. On success it returns a release function safe for
// rollback stacks (using context.WithoutCancel).
func (s *Server) reserveProjectCreateQuota(ctx context.Context, w http.ResponseWriter, creatorID, projectID string) (func(), bool) {
	if s.quotaService == nil || creatorID == "" {
		return func() {}, true
	}
	if err := s.quotaService.CheckAndReserve(ctx, store.LimitMaxProjectsPerUser, creatorID, "system", "system", projectID); err != nil {
		if errors.Is(err, store.ErrQuotaExceeded) {
			writeError(w, http.StatusTooManyRequests, ErrCodeQuotaExceeded,
				"quota exceeded: max_projects_per_user", nil)
			return nil, false
		}
		if errors.Is(err, ErrQuotaLockContention) {
			writeError(w, http.StatusTooManyRequests, ErrCodeQuotaExceeded,
				"quota check temporarily unavailable, please retry", nil)
			return nil, false
		}
		writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError, "quota check failed", nil)
		return nil, false
	}
	return func() {
		rbCtx := context.WithoutCancel(ctx)
		s.quotaService.Release(rbCtx, store.LimitMaxProjectsPerUser, projectID)
	}, true
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// SECURITY-GATE: CheckAccess — verify project.create permission.
	// The project does not exist yet, so the request is a collection-level
	// create at the hub scope (hubCollectionEvidence). A token needs the
	// project:create selector on a hub boundary.
	if !s.authorizeProjectCreate(w, r) {
		return
	}

	var req CreateProjectRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	if req.Name == "" {
		ValidationError(w, "name is required", nil)
		return
	}

	if req.GitHubToken != "" {
		token, msg := validateProjectGitHubToken(req.GitHubToken)
		if msg != "" {
			ValidationError(w, msg, nil)
			return
		}
		req.GitHubToken = token
	}

	if msg := validateCloneURLLabelValue(req.Labels); msg != "" {
		ValidationError(w, msg, cloneURLLabelErrorDetails())
		return
	}
	normalizeADOCloneURLLabel(req.Labels)
	sanitizeSourceURLLabel(req.Labels)
	if vErr := validateDefaultBranchLabel(req.Labels); vErr != nil {
		ValidationError(w, vErr.message, vErr.details)
		return
	}

	normalizedRemote, msg := normalizeRequestGitRemote(req.GitRemote)
	if msg != "" {
		ValidationError(w, msg, map[string]interface{}{"field": "gitRemote"})
		return
	}

	// Workspace mode is create-only and server-owned: validate the requested
	// mode against the project's git-ness and set the label only from the
	// validated field (design #2703 §2.4).
	labels, err := resolveCreateWorkspaceModeLabels(req.WorkspaceMode, req.Labels, normalizedRemote != "")
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}
	if err := rejectProjectOriginLabel(labels); err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}
	req.Labels = labels

	// A client-supplied project ID is a canonical UUID: it keys the store row
	// and, on a shared backend, the project's directory tree.
	if !validClientProjectID(req.ID) {
		ValidationError(w, invalidClientProjectIDMessage, map[string]interface{}{"field": "id"})
		return
	}

	// Idempotency: if we have a client-provided ID, check for existing project
	if req.ID != "" {
		existing, err := s.store.GetProject(ctx, req.ID)
		if err == nil {
			// SECURITY-GATE: CheckAccess — require project-update authz on the
			// resolved project before this idempotent-create path performs any
			// mutation against it. The project.create check above only covers
			// provisioning a brand-new project; resolving an EXISTING project by
			// client-supplied id must not let any caller who merely holds
			// hub-scope project.create mutate a project they hold no binding on.
			if !s.authorize(w, r, projectResource(existing), ActionUpdate) {
				return
			}

			// Project already exists — ensure associated groups exist (backfill
			// for projects created before group support was added). The caller
			// is deliberately NOT granted membership here: this idempotent path
			// must not add the caller to the members group of a project that
			// already exists.
			s.createProjectGroup(ctx, existing)
			s.createProjectMembersGroup(ctx, existing)
			writeJSON(w, http.StatusOK, existing)
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			writeErrorFromErr(w, err, "")
			return
		}
		// Not found — proceed to create with this ID
	}

	projectID := req.ID
	if projectID == "" {
		projectID = api.NewUUID()
	}

	baseSlug := req.Slug
	if baseSlug == "" {
		baseSlug = api.Slugify(req.Name)
	} else if isReservedProjectSlug(baseSlug) {
		ValidationError(w, reservedProjectSlugMessage, map[string]interface{}{"field": "slug"})
		return
	} else if !requireProjectSlugFormat(w, baseSlug) {
		return
	}

	slug, err := s.nextAvailableUnreservedSlug(ctx, baseSlug)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	displayName := req.Name
	if slug != baseSlug {
		displayName = api.DisplayNameWithSerial(req.Name, slug, baseSlug)
	}

	// A project created on the hub is hub-managed (server-owned origin
	// label; the client cannot supply it, see rejectProjectOriginLabel).
	createLabels := maps.Clone(req.Labels)
	if createLabels == nil {
		createLabels = make(map[string]string, 1)
	}
	createLabels[store.LabelProjectOrigin] = store.ProjectOriginHub
	project := &store.Project{
		ID:        projectID,
		Name:      displayName,
		Slug:      slug,
		GitRemote: normalizedRemote,
		Labels:    createLabels,
	}

	// Set ownership from authenticated user
	if user := GetUserIdentityFromContext(ctx); user != nil {
		project.CreatedBy = user.ID()
		project.OwnerID = user.ID()
	}

	s.applyNewProjectDefaults(project)

	// When the operator clone-host allow-list is configured, refuse disallowed
	// project remotes before any database or filesystem work (covers both
	// shared-workspace and per-agent git projects).
	if len(s.config.AllowedCloneHosts) > 0 && (project.GitRemote != "" || project.Labels[store.LabelCloneURL] != "") {
		if err := checkHubProjectRemoteAndCloneURL(project.Labels[store.LabelCloneURL], project.GitRemote, s.config.AllowedCloneHosts); err != nil {
			if !writeSharedCloneSourceRefused(w, err) {
				InternalError(w)
			}
			return
		}
	}

	// The creator becomes the project owner: the request credential must
	// cover the owner role before anything is written.
	if !s.authorizeProjectOwnerGrant(w, ctx) {
		return
	}

	// Quota enforcement: check projects-per-user limit before creation.
	releaseQuota, ok := s.reserveProjectCreateQuota(ctx, w, project.CreatedBy, project.ID)
	if !ok {
		return
	}

	// Create the project and canonical project membership as a role binding
	// (PM1) in one transaction. The creator gets the project-owner role
	// binding, which is the sole source of truth for project membership. A
	// project without an owner binding is unusable, so a binding or audit
	// failure rolls back the project creation.
	if err := s.createProjectWithOwner(ctx, project, project.CreatedBy); err != nil {
		releaseQuota()
		if errors.Is(err, errProjectOwnerBinding) {
			s.projectsLogger().Error("CRITICAL: failed to create project owner role binding — project creation rolled back",
				"project_id", project.ID, "user_id", project.CreatedBy, "error", err)
			writeError(w, http.StatusInternalServerError, "ROLE_BINDING_FAILED",
				"Failed to create project owner binding; project creation rolled back", nil)
			return
		}
		if writeFixtureRootError(w, err) {
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Create the associated project_agents group (best-effort)
	s.createProjectGroup(ctx, project)

	// Create project members group and policy (best-effort).
	// This continues to create the group for collaboration and policy bindings.
	// The role binding above is now the canonical membership source.
	s.createProjectMembersGroup(ctx, project)

	// Ensure the #general chat topic exists for this project (best-effort).
	s.ensureProjectGeneralTopic(ctx, project)

	// For git projects, try to auto-associate a GitHub App installation so that
	// clone/pull operations can mint tokens. This covers the case where the app
	// was installed before the project was created (webhook already fired).
	if project.GitRemote != "" && project.GitHubInstallationID == nil {
		s.autoAssociateGitHubInstallation(ctx, project)
	}

	// Save the GitHub token as a project secret if provided.
	// This must happen before cloneSharedWorkspaceProject so that
	// resolveCloneToken can find it during the initial clone.
	// Only applies to git-backed projects (GitRemote != "").
	if req.GitHubToken != "" && s.secretBackend != nil && project.GitRemote != "" {
		tokenInput := projectGitHubTokenSecretInput(project.ID, req.GitHubToken, project.CreatedBy)
		if _, _, err := s.secretBackend.Set(ctx, tokenInput); err != nil {
			s.projectsLogger().Error("failed to save GitHub token as project secret",
				"project_id", project.ID, "error", err)
			// Cascade-delete role bindings before the project row to avoid
			// orphaned bindings referencing a deleted project (R1 review fix).
			if _, rbErr := s.store.DeleteRoleBindingsForScope(ctx, store.RoleScopeProject, project.ID); rbErr != nil {
				s.projectsLogger().Warn("failed to clean up role bindings after secret save failure",
					"project_id", project.ID, "error", rbErr)
			}
			if delErr := s.store.DeleteProject(ctx, project.ID); delErr != nil {
				s.projectsLogger().Warn("failed to clean up project record after secret save failure",
					"project_id", project.ID, "error", delErr)
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to save GitHub token: "+err.Error(), nil)
			return
		}
	}

	// rollbackCreatedProject undoes this request's project creation (secret,
	// role bindings, project row) after a workspace initialization failure.
	rollbackCreatedProject := func() {
		if req.GitHubToken != "" && s.secretBackend != nil && project.GitRemote != "" {
			if delErr := s.secretBackend.Delete(ctx, "GITHUB_TOKEN", secret.ScopeProject, project.ID); delErr != nil {
				s.projectsLogger().Warn("failed to clean up project secret after workspace init failure",
					"project_id", project.ID, "error", delErr)
			}
		}
		// Cascade-delete role bindings before the project row to avoid
		// orphaned bindings referencing a deleted project (R1 review fix).
		if _, rbErr := s.store.DeleteRoleBindingsForScope(ctx, store.RoleScopeProject, project.ID); rbErr != nil {
			s.projectsLogger().Warn("failed to clean up role bindings after workspace init failure",
				"project_id", project.ID, "error", rbErr)
		}
		if delErr := s.store.DeleteProject(ctx, project.ID); delErr != nil {
			s.projectsLogger().Warn("failed to clean up project record after workspace init failure",
				"project_id", project.ID, "error", delErr)
		}
		// Release the max_projects_per_user reservation taken above, like the
		// other rollbacks in this handler. Nothing reconciles project
		// reservations, so skipping this would leak a slot on every
		// rolled-back create (and a hung mount invites retries).
		if s.quotaService != nil && project.CreatedBy != "" {
			s.quotaService.Release(ctx, "max_projects_per_user", project.ID)
		}
	}

	// Initialize filesystem workspace for hub-managed projects and shared-workspace git projects.
	if project.IsSharedWorkspace() {
		// Shared-workspace git project: clone the repository into the workspace.
		// Clone failure is a creation failure — clean up the project record.
		if err := s.cloneSharedWorkspaceProject(ctx, project); err != nil {
			s.projectsLogger().Error("shared workspace clone failed, rolling back project creation",
				"project_id", project.ID, "slug", project.Slug, "error", err)
			rollbackCreatedProject()
			if writeSharedCloneSourceRefused(w, err) {
				return
			}
			// Workspace storage did not respond: 503, with no clone wording
			// and no filesystem path in the body.
			if writeWorkspaceStorageUnavailable(w, err) {
				return
			}
			// Use appropriate HTTP status based on the error kind
			statusCode := http.StatusInternalServerError
			var details map[string]interface{}
			var gitErr *util.GitError
			if errors.As(err, &gitErr) {
				if guidance := gitErr.UserGuidance(); guidance != "" {
					details = map[string]interface{}{"guidance": guidance}
				}
				switch gitErr.Kind {
				case util.GitErrAuth:
					statusCode = http.StatusUnprocessableEntity
				case util.GitErrNotFound:
					statusCode = http.StatusUnprocessableEntity
				}
			}
			writeError(w, statusCode, ErrCodeCloneFailed,
				"Failed to clone repository for shared workspace: "+err.Error(), details)
			return
		}
	} else if project.GitRemote == "" {
		// Hub-native project (no git remote): create workspace directory.
		if err := s.initHubManagedProject(ctx, project); err != nil {
			// Workspace storage did not respond: the workspace (and its
			// seeded .scion configuration) cannot be created, so roll back
			// like the clone failure above and answer 503. Other failures
			// stay best-effort, as before.
			if errors.Is(err, errWorkspaceStorageUnavailable) {
				s.projectsLogger().Error("project workspace storage did not respond, rolling back project creation",
					"project_id", project.ID, "slug", project.Slug, "error", err)
				rollbackCreatedProject()
				writeWorkspaceStorageUnavailable(w, err)
				return
			}
			s.projectsLogger().Warn("failed to initialize project workspace",
				"project_id", project.ID, "slug", project.Slug, "error", err)
		}
	} else {
		// Per-agent git project (clone-per-agent, worktree-per-agent): no
		// workspace is prepared at create, but on a shared backend brokers
		// still require <ProjectRoot>/.scion/{project-id,project-slug}.
		s.ensureSharedProjectIdentityBestEffort(project)
	}

	// Auto-link brokers that have auto_provide enabled (mirrors registerProject behavior).
	s.autoLinkProviders(ctx, project)

	s.events.PublishProjectCreated(ctx, project)

	writeJSON(w, http.StatusCreated, project)
}

// maxProjectGitHubTokenLen is the maximum length of a personal git token
// accepted on project create or project clone.
const maxProjectGitHubTokenLen = 500

// validateProjectGitHubToken trims and validates a personal git token supplied
// on project create or project clone. It returns the trimmed token or a
// constant user-facing validation message that never echoes the token value.
func validateProjectGitHubToken(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "GitHub token must not be blank"
	}
	if len(trimmed) > maxProjectGitHubTokenLen {
		return "", "GitHub token exceeds maximum length"
	}
	return trimmed, ""
}

// projectGitHubTokenSecretInput builds the secret-store input used by both
// project create and project clone so personal git tokens are stored
// identically as project-scoped GITHUB_TOKEN environment secrets.
func projectGitHubTokenSecretInput(projectID, token, createdBy string) *secret.SetSecretInput {
	return &secret.SetSecretInput{
		Name:          "GITHUB_TOKEN",
		Value:         token,
		SecretType:    secret.TypeEnvironment,
		Target:        "GITHUB_TOKEN",
		Scope:         secret.ScopeProject,
		ScopeID:       projectID,
		Description:   "GitHub token for repository access",
		InjectionMode: "always",
		CreatedBy:     createdBy,
		UpdatedBy:     createdBy,
	}
}

// createProjectGroup creates the implicit project_agents group for a project.
// This is a best-effort operation; failures are logged but don't fail the caller.
// If the group already exists (e.g., project was deleted and recreated with the same
// slug), the existing group is reused and its project ID association is updated.
func (s *Server) createProjectGroup(ctx context.Context, project *store.Project) {
	agentsSlug := "project:" + project.Slug + ":agents"
	projectGroup := &store.Group{
		ID:        api.NewUUID(),
		Name:      project.Name + " Agents",
		Slug:      agentsSlug,
		GroupType: store.GroupTypeProjectAgents,
		ProjectID: project.ID,
		CreatedBy: project.CreatedBy,
		Annotations: map[string]string{
			store.AnnotationProjectAgentsGroup: "true",
		},
	}
	stampProjectGroup(projectGroup, project)
	if err := s.store.CreateGroup(ctx, projectGroup); err != nil {
		if !errors.Is(err, store.ErrAlreadyExists) {
			s.projectsLogger().Warn("failed to create project group", "project_id", project.ID, "error", err.Error())
			return
		}
		// Slug conflict — look it up and validate before adopting.
		existing, lookupErr := s.store.GetGroupBySlug(ctx, agentsSlug)
		if lookupErr != nil {
			s.projectsLogger().Warn("failed to look up existing project agents group by slug",
				"project_id", project.ID, "slug", agentsSlug, "error", lookupErr.Error())
			return
		}
		if !isSystemProjectAgentsGroup(existing, project.ID) {
			s.projectsLogger().Warn("refusing to adopt colliding project agents group",
				"project_id", project.ID, "slug", agentsSlug, "group", existing.ID,
				"group_type", existing.GroupType, "existing_project_id", existing.ProjectID)
			return
		}
		if existing.GroupType != store.GroupTypeProjectAgents {
			s.projectsLogger().Warn("refusing to adopt project agents group with wrong group type",
				"project_id", project.ID, "slug", agentsSlug, "group", existing.ID,
				"expected_type", store.GroupTypeProjectAgents, "actual_type", existing.GroupType)
			return
		}
	}
}

// ensureProjectGeneralTopic creates the #general chat topic for a project if
// the webchat store is configured. Best-effort: failures are logged but do not
// block project creation. It is idempotent, so every creation path (create,
// register, clone, from-template) and the lazy backfill can call it. Project
// templates are not chat spaces and never get a #general topic.
func (s *Server) ensureProjectGeneralTopic(ctx context.Context, project *store.Project) {
	if project == nil || project.IsTemplate() {
		return
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		return
	}
	createdBy := project.CreatedBy
	if createdBy == "" {
		createdBy = "system"
	}
	topicID, created, err := wcs.EnsureGeneralTopic(ctx, project.ID, createdBy)
	if err != nil {
		// A cancelled or timed-out request is not a store failure: log it
		// at Debug and leave the Warn throttle alone.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			s.projectsLogger().Debug("#general topic ensure interrupted",
				"project_id", project.ID, "error", err)
			return
		}
		// Warn once per project per process; the lazy backfill retries on
		// every open of an empty space, so later failures log at Debug.
		// A failure racing a concurrent success can leave a stale entry
		// (Delete runs before LoadOrStore); that only downgrades the next
		// failure for this project to Debug, which is benign.
		if _, warned := s.generalTopicWarned.LoadOrStore(project.ID, struct{}{}); warned {
			s.projectsLogger().Debug("failed to create #general topic for project",
				"project_id", project.ID, "error", err)
		} else {
			s.projectsLogger().Warn("failed to create #general topic for project",
				"project_id", project.ID, "error", err)
		}
		return
	}
	s.generalTopicWarned.Delete(project.ID)

	// Only publish the created event when a new topic was actually inserted.
	// EnsureGeneralTopic is idempotent (ON CONFLICT DO NOTHING), so
	// re-calling it for an existing project must not emit a spurious event.
	if !created {
		return
	}
	topic, err := wcs.GetTopic(ctx, topicID)
	if err != nil || topic == nil {
		return
	}
	s.events.PublishChatTopicEvent(ctx, project.ID, "created", *topic)
}

// errProjectOwnerBinding marks a failure of the project-owner binding or its
// audit record inside a project-create transaction.
var errProjectOwnerBinding = errors.New("project owner binding")

// createProjectWithOwner creates project and, when ownerID is set, the
// project-owner role binding for ownerID and its audit record, in one
// transaction. A failure of the binding or its audit record rolls back the
// project row and is returned wrapping errProjectOwnerBinding.
//
// The project's creation-time provenance stamp is resolved from the
// request's principal inside the same transaction and overwrites anything
// the model carried (a clone copies its source's fields). A principal whose
// provenance cannot be resolved fails the create with an error wrapping
// errFixtureRootUnresolved.
func (s *Server) createProjectWithOwner(ctx context.Context, project *store.Project, ownerID string) error {
	if err := s.store.WithTx(ctx, func(tx store.Store) error {
		if err := stampProject(ctx, tx, project, fixturePrincipalFromContext(ctx)); err != nil {
			return err
		}
		if err := tx.CreateProject(ctx, project); err != nil {
			return err
		}
		if ownerID == "" {
			return nil
		}
		if err := s.createProjectOwnerRoleBindingTx(ctx, tx, project.ID, ownerID); err != nil {
			return fmt.Errorf("%w: %w", errProjectOwnerBinding, err)
		}
		return nil
	}); err != nil {
		return err
	}
	// Only refresh operational settings after create when the local cache held
	// a leftover override for this UUID, avoiding a full ListHubSettings read
	// on normal project creates while still clearing cached pre-fix leftovers.
	if ops := s.GetOperationalSettings(); ops != nil {
		if _, hasLeftover := ops.DecisionRetention().ProjectOverrides[project.ID]; hasLeftover {
			s.refreshDecisionRetentionAfterProjectChange(project.ID)
		}
	}
	return nil
}

// createProjectOwnerRoleBindingTx writes the project-owner role binding for
// userID on projectID and its project_member_add audit record on tx. A
// binding that already exists is left as is and writes no record.
func (s *Server) createProjectOwnerRoleBindingTx(ctx context.Context, tx store.Store, projectID, userID string) error {
	ownerRoleDef, err := tx.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	if err != nil {
		return fmt.Errorf("lookup project-owner role definition: %w", err)
	}
	_, err = tx.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRoleDef.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        userID,
	})
	if err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return nil // idempotent
		}
		return fmt.Errorf("create project-owner role binding: %w", err)
	}

	record := &store.MutationAuditRecord{
		MutationType: "project_member_add",
		TargetType:   "project_membership",
		TargetID:     projectID,
		AfterSummary: `{"userId":"` + userID + `","role":"owner"}`,
		Timestamp:    time.Now(),
	}
	s.buildAuditActorFromContext(ctx).ApplyActor(record)
	applyHubActorFallback(record)
	if err := tx.CreateMutationAudit(ctx, record); err != nil {
		return fmt.Errorf("audit project-owner role binding: %w", err)
	}
	return nil
}

// projectCreateDecision is the project.create admission shared by project
// create, project register and project clone. The new project does not
// exist yet, so the request is a collection-level create at the hub scope
// (hubCollectionEvidence): a token needs the project:create selector on a
// hub boundary and its holder needs live project.create authority. Session
// decisions do not depend on the evidence.
func (s *Server) projectCreateDecision(ctx context.Context, identity Identity) Decision {
	return s.authzService.CheckAccessWithEvidence(ctx, identity, Resource{Type: "project"}, ActionCreate, hubCollectionEvidence("project.create"))
}

// authorizeProjectCreate applies projectCreateDecision for the request
// identity and writes the same 401 and 403 responses as authorize.
func (s *Server) authorizeProjectCreate(w http.ResponseWriter, r *http.Request) bool {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return false
	}
	resource := Resource{Type: "project"}
	decision := s.projectCreateDecision(ctx, identity)
	if !decision.Allowed {
		logAuthzDenial(r, identity, resource, ActionCreate, decision.Reason)
		writeForbiddenStructuredDenialCause(w, "", resource.Type, ActionCreate, decision.DeniedBy, decision.AdoptionDetailsCause())
		return false
	}
	return true
}

// projectOwnerGrantDenial returns a reason when the request credential may
// not be granted the project-owner role of a project it creates, and "" when
// it may. A credential with a permission ceiling (a scoped user identity)
// must keep every permission of the project-owner role through the
// credential caveat intersection CanDelegate applies
// (intersectCredentialCaveats). Every other identity is unchanged: project
// create authorization gates it.
func (s *Server) projectOwnerGrantDenial(ctx context.Context) (string, error) {
	scoped, ok := GetIdentityFromContext(ctx).(*ScopedUserIdentity)
	if !ok || scoped == nil {
		return "", nil
	}
	rd, err := s.store.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	if err != nil {
		return "", fmt.Errorf("lookup project-owner role definition: %w", err)
	}
	if s.authzService == nil {
		return "cannot create binding: authorization is not available", nil
	}
	kept := make(map[string]bool, len(rd.Permissions))
	for _, p := range s.authzService.IntersectCredentialCaveats(scoped, rd.Permissions) {
		kept[p] = true
	}
	for _, p := range rd.Permissions {
		if !kept[p] {
			return "cannot create binding: the request credential does not cover permission " + p + " of the project owner role", nil
		}
	}
	return "", nil
}

// authorizeProjectOwnerGrant applies projectOwnerGrantDenial before any
// write of a project create, register or clone. It writes the response and
// returns false when the request may not continue.
func (s *Server) authorizeProjectOwnerGrant(w http.ResponseWriter, ctx context.Context) bool {
	reason, err := s.projectOwnerGrantDenial(ctx)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false
	}
	if reason != "" {
		writeForbiddenStructured(w, reason, "role_binding", Action("create"))
		return false
	}
	return true
}

func projectMembersGroupSlug(projectSlug string) string {
	return "project:" + projectSlug + ":members"
}

func isSystemProjectMembersGroup(group *store.Group, projectID string) bool {
	return group != nil &&
		group.ProjectID == projectID &&
		group.Annotations != nil &&
		group.Annotations[store.AnnotationProjectMembersGroup] == "true"
}

// hasProjectMembersGroupMarker reports whether g carries either
// project-members-group marker key and belongs to any project. It is used by
// the owner-clearing backfill, the group PATCH guards and the slug-rename
// migration (isRenamableProjectMembersGroup).
//
// Its semantics differ from isSystemProjectMembersGroup on purpose:
// isSystemProjectMembersGroup matches only the canonical key
// (store.AnnotationProjectMembersGroup) for one specific project, and
// decides whether createProjectMembersGroup may adopt a group. This
// predicate also accepts the legacy key
// (store.LegacyAnnotationProjectMembersGroup) for any project. The startup
// migration rewrites the legacy key, but an older binary may still write it
// during a rolling upgrade, so the guards keep protecting such a group
// (ptone/scion#2556).
func hasProjectMembersGroupMarker(g *store.Group) bool {
	return store.IsProjectMembersGroup(g)
}

var (
	projectMembersGroupMarkerKeys = []string{
		store.AnnotationProjectMembersGroup,
		store.LegacyAnnotationProjectMembersGroup,
	}
	projectAgentsGroupMarkerKeys = []string{
		store.AnnotationProjectAgentsGroup,
	}
)

func changesAnnotationKeys(stored, patched map[string]string, keys ...string) bool {
	for _, key := range keys {
		sv, sok := stored[key]
		pv, pok := patched[key]
		if sok != pok || sv != pv {
			return true
		}
	}
	return false
}

func setsAnnotationKeys(stored, patched map[string]string, keys ...string) bool {
	for _, key := range keys {
		pv, pok := patched[key]
		if !pok {
			continue
		}
		if sv, sok := stored[key]; !sok || sv != pv {
			return true
		}
	}
	return false
}

// changesProjectMembersGroupMarker reports whether replacing the stored
// annotations with patched would remove, add or change the value of either
// project-members-group marker key.
func changesProjectMembersGroupMarker(stored, patched map[string]string) bool {
	return changesAnnotationKeys(stored, patched, projectMembersGroupMarkerKeys...)
}

// setsProjectMembersGroupMarkerKey reports whether replacing the stored
// annotations with patched would add either project-members-group marker key
// or change its value. Unlike changesProjectMembersGroupMarker it ignores the
// removal of a key, so a PATCH may still drop a stray non-marking value from
// an unmarked group.
func setsProjectMembersGroupMarkerKey(stored, patched map[string]string) bool {
	return setsAnnotationKeys(stored, patched, projectMembersGroupMarkerKeys...)
}

// hasProjectAgentsGroupMarker reports whether g carries the
// project-agents-group marker key and belongs to a project.
func hasProjectAgentsGroupMarker(g *store.Group) bool {
	return g != nil &&
		g.ProjectID != "" &&
		g.Annotations != nil &&
		g.Annotations[store.AnnotationProjectAgentsGroup] == "true"
}

// changesProjectAgentsGroupMarker reports whether replacing the stored
// annotations with patched would remove, add or change the value of the
// project-agents-group marker key.
func changesProjectAgentsGroupMarker(stored, patched map[string]string) bool {
	return changesAnnotationKeys(stored, patched, projectAgentsGroupMarkerKeys...)
}

// setsProjectAgentsGroupMarkerKey reports whether replacing the stored
// annotations with patched would add the project-agents-group marker key or
// change its value. Unlike changesProjectAgentsGroupMarker it ignores the
// removal of a key, so a PATCH may still drop a stray non-marking value from
// an unmarked group.
func setsProjectAgentsGroupMarkerKey(stored, patched map[string]string) bool {
	return setsAnnotationKeys(stored, patched, projectAgentsGroupMarkerKeys...)
}

func isSystemProjectAgentsGroup(group *store.Group, projectID string) bool {
	return group != nil &&
		group.ProjectID == projectID &&
		group.Annotations != nil &&
		group.Annotations[store.AnnotationProjectAgentsGroup] == "true"
}

// createProjectMembersGroup creates the project's collaboration
// members group. The group exists for collaboration (chat, agent
// co-ownership) but carries NO authorization meaning — all authorization
// flows through project-scoped RoleBindings. It never creates role bindings.
//
// PM1 contract: project membership IS the set of project-scoped role bindings.
// The special project:<slug>:members group no longer has authorization meaning.
func (s *Server) createProjectMembersGroup(ctx context.Context, project *store.Project) {
	membersSlug := projectMembersGroupSlug(project.Slug)

	s.projectsLogger().Debug("ensuring project members group",
		"project_id", project.ID, "slug", project.Slug, "membersSlug", membersSlug)

	// Create project members group, or look up the existing one.
	// The group exists for collaboration purposes (chat, agent management)
	// but has no authorization meaning — membership is defined by RoleBindings.
	membersGroup := &store.Group{
		ID:        api.NewUUID(),
		Name:      project.Name + " Members",
		Slug:      membersSlug,
		GroupType: store.GroupTypeExplicit,
		ProjectID: project.ID,
		// OwnerID is deliberately left empty (ptone/scion#2599). The
		// owner/user/group relationship row grants group.* to Group.OwnerID,
		// and Project.OwnerID is display metadata that confers no authority
		// (ptone/scion#2586). Copying it here would let a creator removed
		// without an ownership transfer keep managing the members group.
		// Members are managed through the project members endpoints;
		// mutating this group through the group API is hub-admin-only.
		CreatedBy: project.CreatedBy,
		Annotations: map[string]string{
			store.AnnotationProjectMembersGroup: "true",
		},
	}
	stampProjectGroup(membersGroup, project)
	createErr := s.store.CreateGroup(ctx, membersGroup)
	if createErr != nil {
		if !errors.Is(createErr, store.ErrAlreadyExists) {
			s.projectsLogger().Warn("failed to create project members group", "project_id", project.ID, "error", createErr.Error())
			// Group creation failed with a non-duplicate error. The group was
			// never persisted, so its UUID is a phantom — skip all downstream
			// operations that reference the group ID to avoid creating dangling
			// group memberships or legacy policy bindings (R2 review fix).
			return
		}
		if errors.Is(createErr, store.ErrAlreadyExists) {
			// Slug conflict — look up existing group
			existing, lookupErr := s.store.GetGroupBySlug(ctx, membersSlug)
			if lookupErr != nil {
				s.projectsLogger().Warn("failed to look up existing project members group by slug",
					"project_id", project.ID, "slug", membersSlug, "error", lookupErr.Error())
				return
			} else if !isSystemProjectMembersGroup(existing, project.ID) {
				s.projectsLogger().Warn("refusing to adopt colliding project members group",
					"project_id", project.ID, "slug", membersSlug, "group", existing.ID)
				return
			} else {
				// Adopt the existing group as is. Its OwnerID is never
				// (re)filled from Project.OwnerID (ptone/scion#2599); the
				// startup backfill clears any legacy value.
				membersGroup = existing
			}
		}
	} else {
		s.projectsLogger().Info("created project members group",
			"project_id", project.ID, "group", membersGroup.ID, "slug", membersSlug)
		// Populate the newly created collaboration group from the project's
		// active membership-conferring role bindings (ptone/scion#2723).
		// Existing groups adopted above are not re-populated from
		// project.CreatedBy so a removed creator is never re-added on GET,
		// register, or idempotent re-create; all membership rows use
		// role=member (no stale role=owner semantics).
		if added, _, _, syncErr := reconcileProjectMembersGroup(ctx, s.store, project.ID, membersGroup, time.Now()); syncErr != nil {
			s.projectsLogger().Warn("failed to sync newly created project members group",
				"project_id", project.ID, "group", membersGroup.ID, "error", syncErr.Error())
		} else if added > 0 && project.CreatedBy != "" {
			s.InvalidatePooledGroupCacheForUser(project.CreatedBy)
		}
	}

	// This function deliberately does NOT create a project-owner role binding
	// for project.CreatedBy (ptone/scion#2554). It runs on GET, register,
	// the idempotent re-create of an existing project and clone, so granting
	// here would re-make a removed or demoted creator an owner on the next
	// read. The creator-owner binding is created only on genuine first
	// creation, by createProjectWithOwner (createProjectOwnerRoleBindingTx)
	// in the create, register and clone handlers; legacy projects with no
	// owner binding at all are backfilled at startup by
	// backfillProjectOwnerRoleBindings.

	// ── Legacy policy bridge (pre-CO1) ──────────────────────────────────
	// CO1 cutover: legacy project policies are no longer needed.
	// All authorization routes through AK1 kernel using RoleBindings.
}

// validateProjectSlug accepts only slugs that name a single directory directly
// under a projects root: non-empty, free of path separators, ":" and "..",
// not ".", and unchanged by path cleaning. The character rules apply the same
// way on every platform.
func validateProjectSlug(slug string) error {
	if slug == "" {
		return fmt.Errorf("project slug must not be empty")
	}
	if strings.ContainsAny(slug, "/\\:") || strings.Contains(slug, "..") {
		return fmt.Errorf("project slug contains invalid characters")
	}
	if slug == "." || filepath.Clean(slug) != slug || filepath.Base(slug) != slug {
		return fmt.Errorf("project slug must name a single directory directly under the projects root")
	}
	return nil
}

// localProjectPath returns the local-backend path of a hub-managed project
// workspace, ~/.scion/projects/<slug> (projectWorkspaceResolved on the local
// backend).
func localProjectPath(slug string) (string, error) {
	if err := validateProjectSlug(slug); err != nil {
		return "", err
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return "", fmt.Errorf("failed to get global dir: %w", err)
	}
	return filepath.Join(globalDir, "projects", slug), nil
}

// writeWorkspaceStorageUnavailable writes a 503 and returns true when err is
// a workspace storage failure (errWorkspaceStorageUnavailable: the hub's
// shared workspace storage cannot be used). Otherwise it writes nothing and
// returns false. The response does not include the path.
func writeWorkspaceStorageUnavailable(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errWorkspaceStorageUnavailable) {
		return false
	}
	writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
		"Workspace storage is not available; try again later", nil)
	return true
}

// initHubManagedProject seeds the workspace and project configuration of a
// hub-managed project: settings.yaml with the hub connection settings.
//
// On the local workspace backend it creates ~/.scion/projects/<slug>, writes
// the broker-private workspace record at ~/.scion/broker-workspaces/<slug>
// recording project.ID, and initializes the external project configuration at
// ~/.scion/project-configs/<slug>__<id8>/.scion/ with settings.yaml and hub
// connection settings — without placing a .scion regular file inside the
// workspace directory. On a shared backend it provisions the empty workspace
// leaf at <ProjectRoot(uuid)>/workspace (provisionHubNativeWorkspace: the leaf
// at mode 2775 with the default ACL, chowned to the Layout uid:gid, and the
// provisioning sentinel) and seeds the project configuration at
// <ProjectRoot(uuid)>/.scion beside workspace/, which no agent mounts.
//
// A shared workspace storage the hub cannot use, or a failed workspace
// provisioning, returns an error wrapping errWorkspaceStorageUnavailable;
// callers roll the create back.
func (s *Server) initHubManagedProject(ctx context.Context, project *store.Project) (err error) {
	if s.workspaceBackendShared() {
		createdRoot, err := s.provisionHubNativeWorkspace(ctx, project)
		if err != nil {
			return err
		}
		if createdRoot {
			// This create made the project root: a later storage failure rolls
			// the create back (the callers remove the row), so the tree goes too.
			defer func() {
				if errors.Is(err, errWorkspaceStorageUnavailable) {
					s.removeCreatedProjectRoot(project)
				}
			}()
		}
		scionDir, err := s.ensureSharedProjectConfigDir(project)
		if err != nil {
			return err
		}
		if err := s.seedSharedProjectIdentity(project, scionDir); err != nil {
			return err
		}
		return s.seedHubProjectSettings(project, scionDir)
	}

	workspacePath, err := localProjectPath(project.Slug)
	if err != nil {
		return err
	}
	globalDir := filepath.Dir(filepath.Dir(workspacePath))
	wsDir, err := scionfs.OpenCreate(filepath.Dir(globalDir), filepath.Join(filepath.Base(globalDir), "projects", project.Slug), 0o755, scionfs.Options{
		Policy: scionfs.PolicyPrivateState,
	})
	if err != nil {
		return fmt.Errorf("failed to create project workspace directory: %w", err)
	}
	_ = wsDir.Close()
	recordPath, err := config.BrokerWorkspaceRecordPath(project.Slug)
	if err != nil {
		return fmt.Errorf("failed to resolve broker workspace record path: %w", err)
	}
	if err := config.WriteWorkspaceRecord(recordPath, project.ID); err != nil {
		return fmt.Errorf("failed to write broker workspace record: %w", err)
	}
	externalScionDir, err := (config.ProjectMarker{
		ProjectID:   project.ID,
		ProjectSlug: project.Slug,
	}).ExternalProjectPath()
	if err != nil {
		return fmt.Errorf("failed to compute external project config path: %w", err)
	}
	relExternal, err := filepath.Rel(globalDir, externalScionDir)
	if err != nil {
		return fmt.Errorf("failed to resolve external project config dir: %w", err)
	}
	extDir, err := scionfs.OpenCreate(globalDir, relExternal, 0o755, scionfs.Options{
		Policy: scionfs.PolicyPrivateState,
	})
	if err != nil {
		return fmt.Errorf("failed to create project config directory: %w", err)
	}
	for _, sub := range []string{"agents", "templates"} {
		if err := extDir.MkdirAll(sub, 0o755); err != nil {
			_ = extDir.Close()
			return fmt.Errorf("failed to create project config directory: %w", err)
		}
	}
	_ = extDir.Close()
	if err := s.seedHubProjectSettings(project, externalScionDir); err != nil {
		return fmt.Errorf("failed to initialize project settings: %w", err)
	}
	return nil
}

// seedSharedProjectIdentity writes the project-id and project-slug files
// into a shared-backend project configuration directory; a no-op on the
// local backend, whose .scion keeps its existing form.
// A project-id naming another project is left unchanged and reported
// (ensureProjectConfigIdentity); the create goes on.
func (s *Server) seedSharedProjectIdentity(project *store.Project, scionDir string) error {
	if !s.workspaceBackendShared() {
		return nil
	}
	if _, err := s.ensureProjectConfigIdentity(project); err != nil {
		s.projectsLogger().Warn("failed to write the project identity files on shared workspace storage",
			"project_id", project.ID, "error", sanitizedStorageError(err))
		return fmt.Errorf("project configuration: %w", errWorkspaceStorageUnavailable)
	}
	return nil
}

// ensureSharedProjectIdentityBestEffort writes the project-id and
// project-slug files for a project whose create seeds no project
// configuration otherwise: a git project that is not a shared workspace
// (clone-per-agent or worktree-per-agent), and a project created by
// handleProjectRegister. A no-op on the local backend.
// Hub-native and shared-workspace projects are seeded by initHubManagedProject
// and cloneSharedWorkspaceProject (seedSharedProjectIdentity) and do not call
// this, so each project shape has exactly one seeding call site at create.
// Best-effort: a failure is logged and the create goes on (the hub-start
// pass ensureProjectConfigIdentities retries it); a project-id naming
// another project is left unchanged and reported by
// ensureProjectConfigIdentity, as for the other shapes.
func (s *Server) ensureSharedProjectIdentityBestEffort(project *store.Project) {
	if !s.workspaceBackendShared() {
		return
	}
	if _, err := s.ensureProjectConfigIdentity(project); err != nil {
		s.projectsLogger().Warn("failed to write the project identity files on shared workspace storage",
			"project_id", project.ID, "error", sanitizedStorageError(err))
	}
}

// invalidClientProjectIDMessage is the 400 text for a client-supplied
// project ID that is not a canonical UUID.
const invalidClientProjectIDMessage = "id must be a canonical lowercase UUID (for example 0b6f3e1a-2c4d-4e5f-8a9b-0c1d2e3f4a5b)"

// validClientProjectID reports whether id, a client-supplied project ID, is
// empty (the hub then generates one) or a canonical lowercase UUID, the form
// the hub and the CLI generate. Other forms uuid.Parse accepts (braces, urn:,
// upper case) are refused: the ID keys a directory tree on shared storage.
func validClientProjectID(id string) bool {
	if id == "" {
		return true
	}
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id
}

// sanitizedStorageError renders err for an operator log line without any
// path: the operation and the errno of the innermost path, link or syscall
// error, behind the outermost code-authored prefix when that holds no path
// separator. A deep OS error never carries a host path into the log.
func sanitizedStorageError(err error) string {
	if err == nil {
		return ""
	}
	prefix := ""
	if head, _, ok := strings.Cut(err.Error(), ":"); ok && !strings.ContainsAny(head, `/\`) {
		prefix = head + ": "
	}
	var pe *fs.PathError
	var le *os.LinkError
	var se *os.SyscallError
	switch {
	case errors.As(err, &pe):
		return prefix + pe.Op + ": " + pe.Err.Error()
	case errors.As(err, &le):
		return prefix + le.Op + ": " + le.Err.Error()
	case errors.As(err, &se):
		return prefix + se.Syscall + ": " + se.Err.Error()
	case errors.Is(err, errWorkspaceStorageUnavailable):
		return prefix + errWorkspaceStorageUnavailable.Error()
	}
	if prefix != "" {
		return strings.TrimSuffix(prefix, ": ")
	}
	return "storage error (details withheld: may name a path)"
}

// ensureSharedProjectConfigDir creates the project's configuration directory
// on shared workspace storage (<ProjectRoot(uuid)>/.scion, beside workspace/
// and inside no Mount) and returns it.
func (s *Server) ensureSharedProjectConfigDir(project *store.Project) (string, error) {
	layout, err := s.workspaceLayout()
	if err != nil {
		return "", err
	}
	dir, err := layout.EnsureProjectConfigDir(project.ID)
	if err != nil {
		s.projectsLogger().Warn("failed to create project configuration directory on shared workspace storage",
			"project_id", project.ID, "error", err)
		return "", fmt.Errorf("project configuration: %w", errWorkspaceStorageUnavailable)
	}
	return dir, nil
}

// writeProjectSlugFile writes the project-slug file in root.
func writeProjectSlugFile(root *os.Root, slug string) error {
	return writeRootFile(root, projectkeys.ProjectSlugFile, slug+"\n")
}

// seedHubProjectSettings seeds the default settings.yaml in scionDir when
// it has none and writes the hub connection settings into it.
func (s *Server) seedHubProjectSettings(project *store.Project, scionDir string) error {
	dir, err := scionfs.Open(scionDir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return fmt.Errorf("open project config dir: %w", err)
	}
	info, statErr := dir.Lstat("settings.yaml")
	_ = dir.Close()
	settingsPath := filepath.Join(scionDir, "settings.yaml")
	switch {
	case errors.Is(statErr, fs.ErrNotExist):
		defaultSettings, err := config.GetProjectDefaultSettingsYAML()
		if err != nil {
			return fmt.Errorf("failed to read default project settings: %w", err)
		}
		// Checked again under the settings lock, so a file another writer
		// has just created is not replaced.
		if err := config.CreateSettingsFileIfMissing(settingsPath, defaultSettings); err != nil {
			return fmt.Errorf("failed to seed settings.yaml: %w", err)
		}
	case statErr != nil:
		return fmt.Errorf("inspect settings.yaml: %w", statErr)
	case scionfs.IsSymlinkOrReparse(info.Mode()):
		return fmt.Errorf("inspect settings.yaml: %w", scionfs.ErrSymlink)
	case !info.Mode().IsRegular():
		return fmt.Errorf("inspect settings.yaml: %w", scionfs.ErrNotRegular)
	}
	s.writeHubConnectionSettings(project, scionDir)
	return nil
}

// writeHubConnectionSettings writes the hub connection settings into the
// project settings in scionDir (best-effort, logged). hub.project_id is the
// one v1 key for the project ID (the other project-ID key names map to it).
func (s *Server) writeHubConnectionSettings(project *store.Project, scionDir string) {
	settingsUpdates := map[string]string{
		"hub.enabled":                     "true",
		"hub.endpoint":                    s.HubEndpointFor(HubEndpointForProjectSettings),
		projectkeys.ConfigHubProjectIDKey: project.ID,
	}
	// On a shared backend scionDir is <ProjectRoot>/.scion, which holds the
	// project-id file: it is written in place (UpdateSettingInDir), never
	// resolved to an external project config directory on the hub's disk.
	shared := s.workspaceBackendShared()
	for key, value := range settingsUpdates {
		var err error
		if shared {
			err = config.UpdateSettingInDir(scionDir, key, value)
		} else {
			err = config.UpdateSetting(scionDir, key, value, false)
		}
		if err != nil {
			s.projectsLogger().Warn("failed to update hub-managed project setting",
				"project_id", project.ID, "key", key, "error", err.Error())
		}
	}
}

// provisionSharedWorkspace provisions a shared-workspace git project's
// workspace, or (with no clone) a hub-native project's empty workspace, on
// a shared backend through the layout authority's Provisioner
// (provisioner.Provisioner.ProvisionSharedWorkspace, the same path the
// brokers' shared-plain backstop takes): the uuid workspace leaf and the
// provisioning state directory created with the leaf contract, then
// provision.ProvisionShared with the sentinel and lock in
// <ProjectRoot>/provision only, uid/gid from the Layout, chown best-effort.
// The project's git token reaches only the clone command
// (ProvisionInput.CloneToken). An existing sentinel means no clone.
//
// Errors returned to the caller carry no host path: a storage failure
// wraps errWorkspaceStorageUnavailable, a clone failure is a *util.GitError
// with fixed text and the classified kind (details are logged).
// provisionSharedClone runs the hub's shared-workspace provisioning. A
// variable so tests can observe the input and clone a local fixture
// repository, which the URL check and the hardened clone refuse.
var provisionSharedClone = provision.ProvisionShared

// writeSharedCloneSourceRefused answers 422 (or 409 for an in-flight SSH key
// rotation) with fixed text when err is the refusal of a project's clone URL
// for a hub-side clone, and reports whether it wrote the response.
func writeSharedCloneSourceRefused(w http.ResponseWriter, err error) bool {
	var unpinned *sshHostKeyUnpinnedError
	switch {
	case errors.Is(err, provision.ErrHostCloneURLRefused):
		writeError(w, http.StatusUnprocessableEntity, ErrCodeInvalidRequest, provision.ErrHostCloneURLRefused.Error(), nil)
	case errors.Is(err, config.ErrCloneHostNotAllowed):
		writeError(w, http.StatusUnprocessableEntity, ErrCodeInvalidRequest, err.Error(), nil)
	case errors.Is(err, errSSHCloneURLUnsupported):
		writeError(w, http.StatusUnprocessableEntity, ErrCodeInvalidRequest, errSSHCloneURLUnsupported.Error(), nil)
	case errors.Is(err, errSSHCloneURLProjectSecretHTTPSOnly):
		writeError(w, http.StatusUnprocessableEntity, ErrCodeInvalidRequest, errSSHCloneURLProjectSecretHTTPSOnly.Error(), nil)
	case errors.Is(err, errSSHCloneURLProjectTokenHTTPSOnly):
		writeError(w, http.StatusUnprocessableEntity, ErrCodeInvalidRequest, errSSHCloneURLProjectTokenHTTPSOnly.Error(), nil)
	case errors.Is(err, errSSHCloneURLNoKey):
		writeError(w, http.StatusUnprocessableEntity, ErrCodeInvalidRequest, errSSHCloneURLNoKey.Error(), nil)
	case errors.As(err, &unpinned):
		writeError(w, http.StatusUnprocessableEntity, ErrCodeInvalidRequest, unpinned.Error(), nil)
	case errors.Is(err, ErrProjectSSHKeyRotating):
		writeError(w, http.StatusConflict, ErrCodeConflict, ErrProjectSSHKeyRotating.Error(), nil)
	default:
		return false
	}
	return true
}

// projectProvisioner returns the layout authority's Provisioner for layout, with
// the hub's provisioning function (provisionSharedClone).
func projectProvisioner(layout projectfs.Layout) provisioner.Provisioner {
	return provisioner.Provisioner{Layout: layout, ProvisionShared: provisionSharedClone}
}

func (s *Server) provisionSharedWorkspace(ctx context.Context, project *store.Project) error {
	// The clone URL is project-supplied and the clone runs on the hub host:
	// it is checked before any filesystem work, and refused (never
	// rewritten) unless it is an https, ssh or git URL.
	cloneCfg := sharedWorkspaceCloneConfig(project)
	if cloneCfg != nil {
		cloneURL := cloneCfg.URL
		if err := checkHubProjectCloneURL(cloneURL, s.config.AllowedCloneHosts); err != nil {
			return err
		}
	}
	layout, err := s.workspaceLayout()
	if err != nil {
		return err
	}
	// The project must have a hub-managed workspace Mount.
	if _, err := s.projectWorkspaceResolved(project); err != nil {
		return err
	}
	storageErr := func(step string, err error) error {
		s.projectsLogger().Warn("shared workspace provisioning: storage step failed",
			"project_id", project.ID, "step", step, "error", sanitizedStorageError(err))
		return fmt.Errorf("shared workspace provisioning: %w", errWorkspaceStorageUnavailable)
	}
	pr, err := layout.ProjectRoot(project.ID)
	if err != nil {
		return storageErr("project root", err)
	}

	// Resolve transport-appropriate credentials (D11): an SSH clone URL is
	// checked via refuseSSHCloneURL and, if admitted, loads only the project
	// SSH identity (never the HTTPS token or provider); a non-SSH clone URL
	// resolves only the HTTPS token bound to the project's recorded remote
	// (never the SSH key).
	var cloneToken, tokenRemote string
	var cloneProvider scm.Provider
	var cloneSSHIdentity *util.SSHIdentity
	var cloneSSHRemote string
	if cloneCfg != nil {
		cloneURL := cloneCfg.URL
		if err := s.refuseSSHCloneURL(ctx, project, cloneURL); err != nil {
			return err
		}
		if isSSHCloneURL(cloneURL) {
			_, h, err := s.resolveHostGitAccess(ctx, project, cloneURL)
			if err != nil {
				return err
			}
			cloneSSHIdentity = h.SSHIdentity
			cloneSSHRemote = project.GitRemote
		} else if project.GitRemote != "" {
			cloneProvider, cloneToken = s.resolveGitCredential(ctx, project)
			if cloneToken != "" {
				tokenRemote = project.GitRemote
			}
		}
	}
	createdRoot, err := projectProvisioner(layout).ProvisionSharedWorkspace(provisioner.SharedWorkspace{
		Ctx:              ctx,
		ProjectID:        project.ID,
		GitClone:         cloneCfg,
		CloneToken:       cloneToken,
		CloneTokenRemote: tokenRemote,
		CloneSSHIdentity: cloneSSHIdentity,
		CloneSSHRemote:   cloneSSHRemote,
		CloneProvider:    cloneProvider,
	})
	if err == nil {
		return nil
	}
	// A project root this create made is removed again, with everything
	// under it, when provisioning fails, as the local backend removes its
	// failed clone. A root that existed before this create is left as is.
	if createdRoot {
		if base, berr := pr.ResolvedHostBase(); berr != nil {
			s.projectsLogger().Warn("shared workspace provisioning: could not remove the failed project tree",
				"project_id", project.ID, "error", sanitizedStorageError(berr))
		} else if derr := shareddirs.DeleteProjectRoot(base, pr.SubPathRoot, project.ID); derr != nil {
			s.projectsLogger().Warn("shared workspace provisioning: could not remove the failed project tree",
				"project_id", project.ID, "error", sanitizedStorageError(derr))
		}
	}
	if errors.Is(err, provisioner.ErrStorage) {
		return storageErr("workspace", err)
	}
	s.projectsLogger().Warn("shared workspace provisioning failed",
		"project_id", project.ID, "error", sanitizedStorageError(err))
	if cloneCfg == nil {
		// No clone ran (a hub-native workspace): a storage failure, not a git one.
		return fmt.Errorf("shared workspace provisioning: %w", errWorkspaceStorageUnavailable)
	}
	return sharedWorkspaceCloneError(err, cloneCfg.URL)
}

// provisionHubNativeWorkspace provisions the empty workspace of a hub-native
// project (no git remote) on a shared backend at create, through the same
// provisionSharedWorkspace a shared-workspace git project uses, with no
// clone: the workspace leaf and the provisioning state directory through the
// confined EnsureLeaf walk (mode 2775, default ACL), PrepareStateDir, then
// provision.ProvisionShared (shared-plain, SentinelDir =
// <ProjectRoot>/provision, the Layout uid/gid), which chowns the leaf and
// writes the sentinel. A no-op on the local backend, for any git project,
// for an empty-per-agent project (no project workspace) and for the global
// project. Errors wrap errWorkspaceStorageUnavailable (no host path); a
// project root this call created is removed again on failure.
//
// It provisions only when this create makes the project root, and reports
// whether it did. A project root that already exists (a tree another hub on
// the same share made, or one left behind) is not touched here: its
// identity is unconfirmed until the project configuration is checked, so its
// leaf is left to the identity-confirmed startup backfill
// (backfillHubNativeWorkspace).
func (s *Server) provisionHubNativeWorkspace(ctx context.Context, project *store.Project) (createdRoot bool, err error) {
	if !s.hubNativeWorkspaceProject(ctx, project) {
		return false, nil
	}
	exists, err := s.sharedProjectRootExists(project)
	if err != nil {
		s.projectsLogger().Warn("hub-native workspace provisioning: could not check the project root",
			"project_id", project.ID, "error", sanitizedStorageError(err))
		return false, fmt.Errorf("shared workspace provisioning: %w", errWorkspaceStorageUnavailable)
	}
	if exists {
		s.projectsLogger().Info("hub-native workspace provisioning: the project root already exists; left to the startup backfill",
			"project_id", project.ID)
		return false, nil
	}
	if err := s.provisionSharedWorkspace(ctx, project); err != nil {
		return false, err
	}
	return true, nil
}

// hubNativeWorkspaceProject reports whether the hub provisions project's
// workspace itself (provisionHubNativeWorkspace, backfillHubNativeWorkspace):
// a shared backend and a hub-native project. This is the one predicate for
// "hub-native" here:
//   - never a git project (a hub-created leaf must not change a git project's
//     provisioning decision), an empty-per-agent project or the global project;
//   - never a project linked from an existing checkout (origin label linked);
//   - a project created on the hub (origin label hub) is hub-native;
//   - a project with no origin label (created before the label existed) is
//     hub-native only when no provider has a registered local path for it,
//     since a linked project is registered with one.
func (s *Server) hubNativeWorkspaceProject(ctx context.Context, project *store.Project) bool {
	if !s.workspaceBackendShared() || project == nil || project.GitRemote != "" ||
		project.IsEmptyPerAgent() || isGlobalHubProject(project.Slug) || project.IsLinkedOrigin() {
		return false
	}
	if project.Labels[store.LabelProjectOrigin] == store.ProjectOriginHub {
		return true
	}
	providers, err := s.store.GetProjectProviders(ctx, project.ID)
	if err != nil {
		return false
	}
	for _, p := range providers {
		if p.LocalPath != "" {
			return false
		}
	}
	return true
}

// sharedProjectRootExists reports whether project's root
// (<HostBase>/<subpath_root>/<uuid>) exists on the shared backend.
func (s *Server) sharedProjectRootExists(project *store.Project) (bool, error) {
	layout, err := s.workspaceLayout()
	if err != nil {
		return false, err
	}
	pr, err := layout.ProjectRoot(project.ID)
	if err != nil {
		return false, err
	}
	base, err := pr.ResolvedHostBase()
	if err != nil {
		return false, err
	}
	switch _, err := os.Lstat(filepath.Join(base, pr.RelPath)); {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

// removeCreatedProjectRoot removes the project root a failed create made,
// with everything under it, through the confined shareddirs.DeleteProjectRoot.
// Best-effort: a failure is logged with ids only.
func (s *Server) removeCreatedProjectRoot(project *store.Project) {
	if err := s.deleteSharedProjectRoot(project); err != nil {
		s.projectsLogger().Warn("project create rollback: could not remove the project tree this create made",
			"project_id", project.ID, "error", sanitizedStorageError(err))
	}
}

// deleteSharedProjectRoot removes project's root on the shared backend with
// everything under it (shareddirs.DeleteProjectRoot: the confined walk).
func (s *Server) deleteSharedProjectRoot(project *store.Project) error {
	layout, err := s.workspaceLayout()
	if err != nil {
		return err
	}
	pr, err := layout.ProjectRoot(project.ID)
	if err != nil {
		return err
	}
	base, err := pr.ResolvedHostBase()
	if err != nil {
		return err
	}
	return shareddirs.DeleteProjectRoot(base, pr.SubPathRoot, project.ID)
}

// sharedWorkspaceCloneError maps a provisioning failure to a *util.GitError
// with the classified kind and fixed text (no host path, no git output), so
// the create handler keeps its status mapping and guidance.
func sharedWorkspaceCloneError(err error, cloneURL string) error {
	classified := util.ClassifyGitErrorForURL(err.Error(), cloneURL)
	kind := classified.Kind
	msg := "the repository could not be cloned into the shared workspace"
	switch kind {
	case util.GitErrAuth:
		msg = "the repository did not accept the project's git credential, or it needs one"
	case util.GitErrNotFound:
		msg = "repository or branch not found (a private repository also reports this without access)"
	case util.GitErrNetwork:
		msg = "the repository could not be reached"
	}
	return &util.GitError{Kind: kind, Message: msg, RemoteHost: classified.RemoteHost}
}

// updateSharedProjectSlugFile rewrites <ProjectRoot>/.scion/project-slug
// with newSlug when that directory exists (it is created at project create
// or by the storage migration; a rename never creates it). Best-effort:
// failures are logged.
func (s *Server) updateSharedProjectSlugFile(project *store.Project, newSlug string) {
	layout, err := s.workspaceLayout()
	if err != nil {
		return
	}
	cfg, err := layout.ProjectConfig(project.ID)
	if err != nil {
		return
	}
	root, err := cfg.Open(false)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.projectsLogger().Warn("could not open the project configuration to update project-slug",
				"project_id", project.ID, "error", err)
		}
		return
	}
	defer func() { _ = root.Close() }()
	if err := writeProjectSlugFile(root, newSlug); err != nil {
		s.projectsLogger().Warn("failed to update project-slug in the project configuration",
			"project_id", project.ID, "error", err)
	}
}

// cloneSharedWorkspaceProject prepares a shared-workspace git project.
//
// On the local workspace backend it performs the host-side git clone into
// the hub-managed workspace (~/.scion/projects/<slug>) and seeds the .scion
// project structure on top; if the clone fails, the workspace directory is
// cleaned up and an error is returned (unchanged). The clone URL is checked
// first (provision.CheckHostCloneURL, refused with
// provision.ErrHostCloneURLRefused) and cloned with the hardened transport
// settings, as on a shared backend.
//
// On a shared backend the hub provisions the uuid workspace agents mount
// (provisionSharedWorkspace: the provisioning lock, the clone and the
// sentinel, exactly as the Kubernetes init container does, so every broker
// and pod then takes the reuse path) and seeds the project configuration
// at <ProjectRoot(uuid)>/.scion. Nothing is seeded into
// the workspace.
func (s *Server) cloneSharedWorkspaceProject(ctx context.Context, project *store.Project) error {
	if s.workspaceBackendShared() {
		if err := s.provisionSharedWorkspace(ctx, project); err != nil {
			return err
		}
		scionDir, err := s.ensureSharedProjectConfigDir(project)
		if err != nil {
			return err
		}
		if err := s.seedSharedProjectIdentity(project, scionDir); err != nil {
			return err
		}
		return s.seedHubProjectSettings(project, scionDir)
	}

	// The clone URL comes from the clone-url label or the project's git
	// remote, and the clone runs on the hub host: as on a shared backend it
	// is checked before any filesystem work, refused (never rewritten)
	// unless it is an https, ssh or git URL, and cloned with the hardened
	// transport settings and the token bound to the project's remote
	// (hostGitAccess).
	cloneURL := resolveCloneURL(project.Labels[store.LabelCloneURL], project.GitRemote)
	localFixture := localCloneFixtureAllowed(cloneURL)
	if !localFixture {
		if err := checkHubProjectCloneURL(cloneURL, s.config.AllowedCloneHosts); err != nil {
			return err
		}
	}

	workspacePath, err := localProjectPath(project.Slug)
	if err != nil {
		return err
	}

	defaultBranch := project.Labels[store.LabelDefaultBranch]
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	// Perform the clone. The project's token goes only to its own recorded
	// remote (hostGitAccess).
	var cloneErr error
	if localFixture {
		cloneErr = util.CloneSharedWorkspace(workspacePath, cloneURL, defaultBranch, "")
	} else {
		if err := s.refuseSSHCloneURL(ctx, project, cloneURL); err != nil {
			return err
		}
		token, hardening, err := s.resolveHostGitAccess(ctx, project, cloneURL)
		if err != nil {
			return err
		}
		cloneErr = util.CloneSharedWorkspaceHardened(workspacePath, cloneURL, defaultBranch, token, hardening)
	}
	if cloneErr != nil {
		// Clean up the workspace directory on failure — return to pre-creation state
		_ = util.RemoveAllSafe(workspacePath)
		return fmt.Errorf("shared workspace clone failed: %w", cloneErr)
	}

	// Agents provision from this clone, and provisioning requires
	// .scion/agents/ to be git-ignored. The explicit-target InitProject
	// below leaves the tracked .gitignore alone, so add the rule to the
	// clone's own exclude file instead. Without it no agent can start, so
	// a failure here fails the clone. The detailed error names host paths,
	// so it is logged here and the returned error (which reaches the API
	// response) is fixed text.
	if err := config.EnsureScionGitExclude(workspacePath); err != nil {
		s.projectsLogger().Warn("failed to set up the .scion/agents/ ignore rule in the shared workspace clone",
			"project_id", project.ID, "error", err.Error())
		_ = util.RemoveAllSafe(workspacePath)
		return errors.New("shared workspace clone failed: could not set up the .scion/agents/ ignore rule")
	}

	// Seed the .scion project on top of the cloned workspace, with the hub
	// project ID as the workspace project identity (replacing any identity
	// the repository carries). Without project initialization, agents fail
	// later with a 409 conflict, so a failure here fails the clone. The
	// detailed error may name host paths, so it is logged here and the
	// returned error (which reaches the API response) is fixed text.
	scionDir := filepath.Join(workspacePath, ".scion")
	if err := config.InitProject(scionDir, nil, config.InitProjectOpts{SkipRuntimeCheck: true, ProjectID: project.ID}); err != nil {
		s.projectsLogger().Warn("failed to initialize .scion in cloned workspace",
			"project_id", project.ID, "error", err.Error())
		_ = util.RemoveAllSafe(workspacePath)
		return errors.New("shared workspace clone failed: could not initialize .scion project")
	}

	s.writeHubConnectionSettings(project, scionDir)
	return nil
}

// autoAssociateGitHubInstallation searches active GitHub App installations for one
// that covers the project's repository and records it on the project, but
// only when the association is authorized (authorizeGitHubAppAssociation:
// the remote is on the configured GitHub host, the installation's account
// owns the repository, and the project creator's own GitHub identity has
// access to it). An owner/repo match alone never associates. This handles
// the case where a GitHub App was installed (and its webhook processed)
// before the project was created.
func (s *Server) autoAssociateGitHubInstallation(ctx context.Context, project *store.Project) {
	ownerRepo := s.githubOwnerRepo(project.GitRemote)
	if ownerRepo == "" {
		return
	}

	installations, err := s.store.ListGitHubInstallations(ctx, store.GitHubInstallationFilter{
		Status: store.GitHubInstallationStatusActive,
	})
	if err != nil {
		s.projectsLogger().Warn("failed to list GitHub App installations for auto-association",
			"project_id", project.ID, "error", err)
		return
	}

	for _, inst := range installations {
		if !installationListsRepo(inst, ownerRepo) {
			continue
		}
		installID := inst.InstallationID
		if _, authzErr := s.authorizeGitHubAppAssociation(ctx, project, installID); authzErr != nil {
			s.projectsLogger().Info("not auto-associating project with GitHub App installation: association not authorized",
				"project_id", project.ID, "installation_id", installID, "error", authzErr)
			continue
		}
		s.setGitHubInstallationAssociation(project, installID)
		if err := s.store.UpdateProject(ctx, project); err != nil {
			s.projectsLogger().Warn("failed to persist GitHub App installation association",
				"project_id", project.ID, "installation_id", installID, "error", err)
		} else {
			s.invalidateGitHubAssociation(project.ID)
			s.projectsLogger().Info("auto-associated project with GitHub App installation at creation time",
				"project_id", project.ID, "project_name", project.Name,
				"installation_id", installID, "account", inst.AccountLogin)
			s.events.PublishProjectUpdated(ctx, project)
		}
		return
	}
}

// installationListsRepo reports whether inst's recorded repositories include
// ownerRepo (case-insensitive). It only selects candidates; authorization is
// decided by authorizeGitHubAppAssociation.
func installationListsRepo(inst store.GitHubInstallation, ownerRepo string) bool {
	for _, repo := range inst.Repositories {
		if strings.EqualFold(repo, ownerRepo) {
			return true
		}
	}
	return false
}

// resolveGitCredential resolves the SCM provider and HTTPS git token for
// cloning or fetching a project's repository.
//
// When scm.multi_provider is disabled, it preserves legacy GitHub-only
// behavior verbatim: GitHub App installation token > project GITHUB_TOKEN >
// creator's user-level GITHUB_TOKEN (when personalTokenHostAllowed).
//
// When scm.multi_provider is enabled (design §3.7), precedence for a project
// remote R with known provider p is:
//  1. GitHub App installation token (when p == scm.GitHub)
//  2. Project-scope convention keys scmauth.Keys(R) (deepest-first; D4b)
//  3. Project-scope default key scmauth.DefaultKey(p)
//  4. Creator's user-scope default key scmauth.DefaultKey(p), only when
//     personalTokenHostAllowedForProvider(R, p, gitHubHost)
//
// Unknown providers get no token. Keys are built exclusively from the
// remote's own provider, and secret lookups apply isProvisionCredentialSecretType
// via credentialForImport.
func (s *Server) resolveGitCredential(ctx context.Context, project *store.Project) (scm.Provider, string) {
	if project == nil {
		return "", ""
	}
	if !s.experimentEnabled(experiments.SCMMultiProvider) {
		tok := s.resolveCloneTokenLegacy(ctx, project)
		if tok == "" {
			return "", ""
		}
		return scm.GitHub, tok
	}

	ghHost := s.personalTokenGitHubHost()
	repo, ok := parseProjectSCMRemote(project.GitRemote, ghHost)
	if !ok {
		return "", ""
	}
	p := repo.Provider

	// (1) GitHub App installation token for GitHub (unchanged).
	if p == scm.GitHub && project.GitHubInstallationID != nil {
		token, _, err := s.MintGitHubAppTokenForProject(ctx, project)
		if err == nil && token != "" {
			return p, token
		}
		if err != nil {
			s.projectsLogger().Warn("failed to mint GitHub App token for clone, trying secrets",
				"project_id", project.ID, "error", err.Error())
		}
	}

	// (2) Project-scope convention keys scmauth.Keys(R), deepest-first (D4b).
	if val, _ := s.scmConventionCredential(ctx, secret.ScopeProject, project.ID, repo); val != "" {
		return p, val
	}

	defaultKey := scmauth.DefaultKey(p)
	if defaultKey == "" {
		return p, ""
	}

	// (3) Project-scope default key.
	if val := s.credentialForImport(ctx, secret.ScopeProject, project.ID, defaultKey); val != "" {
		return p, val
	}

	// (4) Creator's user-scope default key, only when the recorded remote is
	// on the provider's allowed host.
	if project.CreatedBy != "" && personalTokenHostAllowedForProvider(project.GitRemote, p, ghHost) {
		if val := s.credentialForImport(ctx, secret.ScopeUser, project.CreatedBy, defaultKey); val != "" {
			s.projectsLogger().Info("using creator's git token for project clone",
				"project_id", project.ID, "user_id", project.CreatedBy, "provider", string(p))
			return p, val
		}
	}

	return p, ""
}

// resolveCloneTokenLegacy is the pre-multi-provider GitHub-only clone token
// resolver, retained verbatim for when scm.multi_provider is disabled.
func (s *Server) resolveCloneTokenLegacy(ctx context.Context, project *store.Project) string {
	// Try GitHub App token first
	if project.GitHubInstallationID != nil {
		token, _, err := s.MintGitHubAppTokenForProject(ctx, project)
		if err == nil && token != "" {
			return token
		}
		if err != nil {
			s.projectsLogger().Warn("failed to mint GitHub App token for clone, trying secrets",
				"project_id", project.ID, "error", err.Error())
		}
	}

	if s.secretBackend != nil {
		// Fall back to GITHUB_TOKEN from project secrets
		sv, err := s.secretBackend.Get(ctx, "GITHUB_TOKEN", "project", project.ID)
		if err == nil && sv != nil && sv.Value != "" {
			return sv.Value
		}

		// Fall back to the creating user's profile-level GITHUB_TOKEN. It
		// is a personal token, so it is used only when the project's
		// recorded remote is on the GitHub host: a project's remote is
		// chosen by its creator and inherited by a project clone, so it
		// cannot decide alone where a user's token goes.
		if project.CreatedBy != "" && personalTokenHostAllowed(project.GitRemote, s.personalTokenGitHubHost()) {
			sv, err = s.secretBackend.Get(ctx, "GITHUB_TOKEN", "user", project.CreatedBy)
			if err == nil && sv != nil && sv.Value != "" {
				s.projectsLogger().Info("using creator's GitHub token for project clone",
					"project_id", project.ID, "user_id", project.CreatedBy)
				return sv.Value
			}
		}
	}

	return ""
}

// backfillLinkedOrigin labels an existing non-git project as linked
// (store.LabelProjectOrigin) after a broker's provider link from register
// succeeded, when there is positive evidence that the project was linked
// from this checkout before the label existed: the same broker already had a
// provider row with the local path this request registers (priorPath ==
// requestedPath; register keeps an existing provider's path, so the request's
// own path is compared). It also requires:
//   - no origin label at all: projects created on the hub carry
//     store.ProjectOriginHub, and an existing label is never changed;
//   - the local backend, the only place the label matters
//     (workspaceOnRemoteBrokers);
//   - no hub workspace directory (~/.scion/projects/<slug>) for the project.
//
// The caller has already passed register's project-update gate and the
// broker-provide authorization. Best-effort: a failed write is logged and
// retried on the next register.
func (s *Server) backfillLinkedOrigin(ctx context.Context, project *store.Project, brokerID, priorPath, requestedPath string) {
	if priorPath == "" || requestedPath == "" || priorPath != requestedPath || project.GitRemote != "" || s.workspaceBackendShared() {
		return
	}
	if _, set := project.Labels[store.LabelProjectOrigin]; set {
		return
	}
	hubDir, err := localProjectPath(project.Slug)
	if err != nil {
		return
	}
	if _, err := os.Lstat(hubDir); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	if project.Labels == nil {
		project.Labels = map[string]string{}
	}
	project.Labels[store.LabelProjectOrigin] = store.ProjectOriginLinked
	if err := s.store.UpdateProject(ctx, project); err != nil {
		delete(project.Labels, store.LabelProjectOrigin)
		s.projectsLogger().Warn("register: could not backfill the project origin label",
			"project_id", project.ID, "broker_id", brokerID, "error", err)
		return
	}
	s.projectsLogger().Info("register: labeled a project linked before the origin label existed",
		"project_id", project.ID, "broker_id", brokerID)
}

func (s *Server) handleProjectRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	// SECURITY-GATE: CheckAccess — verify project.create permission.
	// Register may find an existing project or create a new one; either way
	// the caller must be allowed to provision projects at hub scope, as a
	// collection-level create (hubCollectionEvidence). Register checks
	// project.create; project.register is not checked.
	if !s.authorizeProjectCreate(w, r) {
		return
	}

	ctx := r.Context()

	var req RegisterProjectRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	// SECURITY-GATE: the embedded-broker form of register (req.Broker set)
	// creates or re-registers a broker and can return a newly minted secret
	// (never a stored one), so it is session-only (CREDENTIAL_MANAGEMENT):
	// every credential other than an interactive session or a dev
	// credential is refused before any lookup or write. A token registers
	// brokers through POST /api/v1/brokers.
	if req.Broker != nil {
		if _, ok := s.requireSessionCredentialFor(w, ctx, authzop.ReasonCredentialManagement); !ok {
			return
		}
	}

	if req.Name == "" {
		ValidationError(w, "name is required", nil)
		return
	}
	if !validClientProjectID(req.ID) {
		ValidationError(w, invalidClientProjectIDMessage, map[string]interface{}{"field": "id"})
		return
	}

	if msg := validateCloneURLLabelValue(req.Labels); msg != "" {
		ValidationError(w, msg, cloneURLLabelErrorDetails())
		return
	}
	normalizeADOCloneURLLabel(req.Labels)
	sanitizeSourceURLLabel(req.Labels)
	if vErr := validateDefaultBranchLabel(req.Labels); vErr != nil {
		ValidationError(w, vErr.message, vErr.details)
		return
	}

	normalizedRemote, msg := normalizeRequestGitRemote(req.GitRemote)
	if msg != "" {
		ValidationError(w, msg, map[string]interface{}{"field": "gitRemote"})
		return
	}

	// The workspace-mode label is server-owned (design #2703 §2.4): reject
	// values register cannot honour before any lookup or mutation.
	if err := resolveRegisterWorkspaceModeLabels(req.Labels, normalizedRemote != ""); err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}
	if err := rejectProjectOriginLabel(req.Labels); err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}

	// Try to find existing project
	var project *store.Project
	var created bool

	// resolvedBy records HOW an existing project was matched, so the
	// authorization gate below can distinguish an explicit request from an
	// incidental one: "id" (client-supplied project id), "gitremote" (a
	// single incidental git-remote match), or "slug" (the global-project
	// slug lookup).
	var resolvedBy string

	// First, try to look up by client-provided project ID
	if req.ID != "" {
		existingProject, err := s.store.GetProject(ctx, req.ID)
		if err == nil {
			project = existingProject
			resolvedBy = "id"
		} else if err != store.ErrNotFound {
			writeErrorFromErr(w, err, "")
			return
		}
	}

	// If not found by ID, try git remote lookup
	var gitRemoteMatches []*store.Project
	if project == nil && normalizedRemote != "" {
		// For projects with git remote, look up by git remote (may return multiple)
		matchingProjects, err := s.store.GetProjectsByGitRemote(ctx, normalizedRemote)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if len(matchingProjects) == 1 {
			// Backward compatible: single match auto-links
			project = matchingProjects[0]
			resolvedBy = "gitremote"
		} else if len(matchingProjects) > 1 {
			// Multiple matches — return the list for client-side disambiguation.
			gitRemoteMatches = matchingProjects
		}
	}

	// If still not found and no git remote, try by slug (for global projects)
	if project == nil && normalizedRemote == "" {
		// For projects without git remote (like global projects), look up by slug (case-insensitive)
		slug := api.Slugify(req.Name)
		existingProject, err := s.store.GetProjectBySlugCaseInsensitive(ctx, slug)
		if err == nil {
			project = existingProject
			resolvedBy = "slug"
		} else if err != store.ErrNotFound {
			writeErrorFromErr(w, err, "")
			return
		}
	}

	// SECURITY-GATE: CheckAccess — an EXISTING project resolved by an
	// explicit client-supplied id, or by the slug/global-project lookup,
	// requires project-update authorization before any mutation: a denial
	// returns 403 and performs no mutation.
	//
	// A project resolved only via an INCIDENTAL single git-remote match is
	// handled differently: the caller never named this project, so instead
	// of mutating — or outright blocking — a project someone else owns, a
	// denied git-remote match falls through to the ordinary create-new path
	// below and provisions a new caller-owned project carrying the same git
	// remote. This mirrors the existing disambiguation behavior for multiple
	// projects sharing a remote (GetProjectsByGitRemote already supports
	// more than one project per remote). The other project is left
	// untouched — no membership, no group backfill — and is never named in
	// the response; only the newly created project is returned.
	//
	// KNOWN LIMITATION: a denied slug/global-project match still 403s
	// outright rather than falling through. Broadening member registration
	// against the global project is a follow-up, not addressed here.
	if project != nil {
		identity := GetIdentityFromContext(ctx)
		if identity == nil {
			// Mirrors s.authorize's own contract for a nil identity. In
			// practice unreachable here — the project.create gate above
			// already requires an authenticated identity — but this keeps
			// the gate correct standalone rather than relying on that.
			Unauthorized(w)
			return
		}
		decision := s.authzService.CheckAccess(ctx, identity, projectResource(project), ActionUpdate)
		if !decision.Allowed {
			if resolvedBy == "gitremote" {
				project = nil
			} else {
				// Single decision, single write: this deliberately does NOT
				// call s.authorize (which would re-run CheckAccess). Re-running
				// it risked a second, differently-timed decision disagreeing
				// with the first — the deny path would then log nothing and
				// fall through to an empty 200. Emit exactly what s.authorize
				// emits on denial, from the one decision already computed.
				logAuthzDenial(r, identity, projectResource(project), ActionUpdate, decision.Reason)
				writeForbiddenStructured(w, "", "project", ActionUpdate)
				return
			}
		}
	}

	// A provider path must be absolute and outside the restricted system
	// directories, and a path that is the broker's global directory is only
	// valid for the global project (checkProviderLocalPath, shared with
	// POST /projects/{id}/providers). Checked before any project or
	// provider write.
	if req.Path != "" && (req.BrokerID != "" || req.Broker != nil) {
		// A project created by this request is the global project only when
		// it takes the reserved global slug, which only a register without a
		// git remote can do (and only while no project holds it: the slug
		// lookup above found none).
		targetName, targetSlug := req.Name, ""
		if normalizedRemote == "" {
			targetSlug = api.Slugify(req.Name)
		}
		if project != nil {
			targetName, targetSlug = project.Name, project.Slug
		}
		cleanPath, err := checkProviderLocalPath("path", targetName, targetSlug, req.Path)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "path"})
			return
		}
		req.Path = cleanPath
	}

	// SECURITY-GATE: CheckAccess — resolve the deprecated embedded-broker
	// path's target and decide authorization for it BEFORE any project
	// mutation below. Only the lookup and the authorization decision happen
	// here (no store writes); the actual broker overwrite/create and secret
	// mint still happen later, once the project exists, using the result
	// resolved here. Doing this first means a denial cannot leave a
	// caller-owned project — with a consumed quota slot and auto-linked
	// providers — behind it.
	//
	// This is independent of, and in addition to, the project-update gate
	// above: that gate authorizes mutating the resolved PROJECT; this one
	// authorizes mutating the resolved BROKER. A caller can hold
	// project-update on their own (new or existing) project while naming, by
	// ID, a broker recorded under someone else's project — neither gate
	// substitutes for the other.
	var embeddedBroker *store.RuntimeBroker
	if req.Broker != nil {
		// SECURITY-GATE: broker.create — the same gate createBrokerRegistration
		// (handlers_brokers.go) requires for every user-credential POST
		// /brokers path. This deprecated embedded-broker path creates a
		// broker record and mints its HMAC secret exactly like that endpoint
		// does, so it must clear the identical permission before the lookup
		// below (whether this turns out to be a brand-new broker or a
		// re-mint of an existing one) and before any project mutation.
		// Reusing authorizeBrokerCreate rather than a parallel check means a
		// caller cannot get broker-creation authority here that POST
		// /brokers would deny them. broker.create authorizes creating and
		// re-minting the broker's own credential only — it does not infer or
		// grant this project's sharing/default-provider status, which is
		// decided separately below.
		if !s.authorizeBrokerCreate(w, r) {
			return
		}
		// Test admin tier: only the co-located broker may register.
		if s.refuseTestAdminBrokerRegistration(w, req.Broker.ID) {
			return
		}

		embeddedBrokerID := req.Broker.ID
		var embeddedBrokerMatchedByID bool

		if embeddedBrokerID != "" {
			b, err := s.store.GetRuntimeBroker(ctx, embeddedBrokerID)
			if err != nil && err != store.ErrNotFound {
				writeErrorFromErr(w, err, "")
				return
			}
			if b != nil {
				embeddedBroker = b
				embeddedBrokerMatchedByID = true
			}
		}

		// If not found by ID, try to find by name (prevents duplicate brokers with same hostname).
		// Only legacy rows are candidates: a flat row is never adopted by name.
		if embeddedBroker == nil && req.Broker.Name != "" {
			b, err := s.store.GetLegacyRuntimeBrokerByName(ctx, req.Broker.Name)
			if err != nil && err != store.ErrNotFound {
				writeErrorFromErr(w, err, "")
				return
			}
			embeddedBroker = b
		}

		if embeddedBroker != nil {
			// Same target rule as a POST /brokers re-registration: the
			// caller's user must be the matched broker's creator, or a
			// super-admin presenting an interactive session or dev
			// credential.
			matched := embeddedBroker
			if !s.brokerRemintTargetAuthorized(ctx, GetUserIdentityFromContext(ctx), matched) {
				logAuthzDenial(r, GetIdentityFromContext(ctx), Resource{Type: "broker", ID: matched.ID}, ActionUpdate,
					"caller is not the broker's creator or a super-admin with an interactive or dev credential")
				if embeddedBrokerMatchedByID {
					// The caller named an explicit broker ID they do not
					// own: hard deny, before any project mutation.
					writeForbidden(w, "not authorized to modify this broker")
					return
				}
				// Matched only by name (names are not unique): leave the
				// matched broker untouched and treat this as no existing
				// match, same as the register git-remote fall-through. The
				// caller ends up with a new broker of their own instead of
				// being blocked by a name collision they don't control.
				embeddedBroker = nil
			}
		}

		// Flat Runtime Broker rows are never re-registered or shadowed by
		// this deprecated path (flat contract R4), decided before any
		// project mutation: a flat row found by ID is refused, and a new
		// row whose name or slug collides with a flat row is not created.
		if embeddedBroker.IsFlat() {
			writeRuntimeTargetRefusal(w, runtimeTargetChangedRefusal(embeddedBroker.ID, embeddedBroker.RuntimeTarget.ID, ""))
			return
		}
		if embeddedBroker == nil {
			if err := legacyRegistrationNameConflict(ctx, s.store, req.Broker.Name, api.Slugify(req.Broker.Name), req.Broker.ID); err != nil {
				if !writeRuntimeTargetRefusal(w, err) {
					writeErrorFromErr(w, err, "")
				}
				return
			}
		}

		// Enforce broker_policy.admin_managed_only on the deprecated embedded
		// broker registration path before any project mutation (ptone/scion#7829).
		if !s.authorizeEmbeddedBrokerRegistrationPolicy(w, r, embeddedBroker) {
			return
		}
	}

	// RegisterProject with brokerId never links a flat Runtime Broker: flat
	// rows are linked only through the project providers endpoint. A
	// read-only lookup, before any project is created or changed; legacy
	// rows keep the existing lookup and link below.
	if req.BrokerID != "" {
		if b, err := s.store.GetRuntimeBroker(ctx, req.BrokerID); err == nil && b.IsFlat() {
			writeRuntimeTargetRefusal(w, runtimeBrokerLinkPathUnsupportedRefusal(b.ID))
			return
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			writeErrorFromErr(w, err, "")
			return
		}
	}

	// SECURITY-GATE: broker-side consent for the brokerId branch below.
	// Linking an existing broker to the project requires broker.update on
	// that broker (its owner or a super-admin, see authorizeBrokerProvide)
	// in addition to project-side authority: an existing project already
	// passed the project-update gate above, and a new project is owned by
	// the caller. The lookup and decision run here, before any project
	// creation or mutation, so a denial leaves no project, quota slot or
	// group behind.
	var providedBroker *store.RuntimeBroker
	if req.BrokerID != "" {
		b, err := s.store.GetRuntimeBroker(ctx, req.BrokerID)
		if err != nil {
			if err == store.ErrNotFound {
				ValidationError(w, "brokerId not found: broker must be registered via POST /brokers and /brokers/join first", map[string]interface{}{
					"field":    "brokerId",
					"brokerId": req.BrokerID,
				})
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		if !s.authorizeBrokerProvide(w, r, b) {
			return
		}
		providedBroker = b
	}

	var priorProviderPath string
	// Create new project if not found
	if project == nil {
		// Use client-provided ID if available; fall back to random UUID.
		projectID := req.ID
		if projectID == "" {
			projectID = api.NewUUID()
		}

		// Only a register without a git remote (the CLI global-project
		// flow) may take the reserved global slug.
		baseSlug := api.Slugify(req.Name)
		nextSlug := s.store.NextAvailableSlug
		if normalizedRemote != "" {
			nextSlug = s.nextAvailableUnreservedSlug
		}
		slug, err := nextSlug(ctx, baseSlug)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}

		displayName := req.Name
		if slug != baseSlug {
			displayName = api.DisplayNameWithSerial(req.Name, slug, baseSlug)
		}

		// A project created by registration from an existing checkout is
		// a linked project (server-owned origin label).
		registerLabels := maps.Clone(req.Labels)
		if registerLabels == nil {
			registerLabels = make(map[string]string, 1)
		}
		registerLabels[store.LabelProjectOrigin] = store.ProjectOriginLinked
		if len(s.config.AllowedCloneHosts) > 0 && (normalizedRemote != "" || registerLabels[store.LabelCloneURL] != "") {
			if err := checkHubProjectRemoteAndCloneURL(registerLabels[store.LabelCloneURL], normalizedRemote, s.config.AllowedCloneHosts); err != nil {
				if !writeSharedCloneSourceRefused(w, err) {
					InternalError(w)
				}
				return
			}
		}
		project = &store.Project{
			ID:        projectID,
			Name:      displayName,
			Slug:      slug,
			GitRemote: normalizedRemote,
			Labels:    registerLabels,
		}

		// Set ownership from authenticated user
		if user := GetUserIdentityFromContext(ctx); user != nil {
			project.CreatedBy = user.ID()
			project.OwnerID = user.ID()
		}

		// Apply default shared dirs from hub settings (new projects only).
		if len(project.SharedDirs) == 0 {
			project.SharedDirs = s.defaultProjectSharedDirs()
		}

		// Apply hub-level default agent roles to new projects.
		if defaults := s.hubAgentDefaults(); defaults.DefaultMaxAgentRole != "" || defaults.DefaultAgentRole != "" || defaults.DefaultInstallationAgentRole != "" {
			if project.Annotations == nil {
				project.Annotations = make(map[string]string)
			}
			if defaults.DefaultMaxAgentRole != "" {
				if _, exists := project.Annotations[projectSettingMaxAgentRole]; !exists {
					project.Annotations[projectSettingMaxAgentRole] = defaults.DefaultMaxAgentRole
				}
			}
			if defaults.DefaultAgentRole != "" {
				if _, exists := project.Annotations[projectSettingDefaultAgentRole]; !exists {
					project.Annotations[projectSettingDefaultAgentRole] = defaults.DefaultAgentRole
				}
			}
			if defaults.DefaultInstallationAgentRole != "" {
				if _, exists := project.Annotations[projectSettingDefaultInstallationAgentRole]; !exists {
					project.Annotations[projectSettingDefaultInstallationAgentRole] = defaults.DefaultInstallationAgentRole
				}
			}
		}

		// The creator becomes the project owner: the request credential
		// must cover the owner role before anything is written.
		if !s.authorizeProjectOwnerGrant(w, ctx) {
			return
		}

		// Quota enforcement: check projects-per-user limit before creation.
		if s.quotaService != nil && project.CreatedBy != "" {
			if err := s.quotaService.CheckAndReserve(ctx, "max_projects_per_user", project.CreatedBy, "system", "system", project.ID); err != nil {
				if errors.Is(err, store.ErrQuotaExceeded) {
					writeError(w, http.StatusTooManyRequests, ErrCodeQuotaExceeded,
						"quota exceeded: max_projects_per_user", nil)
					return
				}
				if errors.Is(err, ErrQuotaLockContention) {
					writeError(w, http.StatusTooManyRequests, ErrCodeQuotaExceeded,
						"quota check temporarily unavailable, please retry", nil)
					return
				}
				writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError, "quota check failed", nil)
				return
			}
		}

		// Create the project and its owner role binding (PM1) in one
		// transaction.
		if err := s.createProjectWithOwner(ctx, project, project.CreatedBy); err != nil {
			if s.quotaService != nil && project.CreatedBy != "" {
				s.quotaService.Release(ctx, "max_projects_per_user", project.ID)
			}
			if errors.Is(err, errProjectOwnerBinding) {
				s.projectsLogger().Error("CRITICAL: failed to create project owner role binding during register — project creation rolled back",
					"project_id", project.ID, "user_id", project.CreatedBy, "error", err)
				writeError(w, http.StatusInternalServerError, "ROLE_BINDING_FAILED",
					"Failed to create project owner binding; project creation rolled back", nil)
				return
			}
			if writeFixtureRootError(w, err) {
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		created = true

		// Create the associated project_agents group (best-effort)
		s.createProjectGroup(ctx, project)

		// Create project members group (best-effort, for collaboration)
		s.createProjectMembersGroup(ctx, project)

		// Ensure the #general chat topic exists for this project (best-effort).
		s.ensureProjectGeneralTopic(ctx, project)

		// A registered project is dispatched by slug to every provider without a
		// registered local path (the auto-linked brokers below; brokerUsesSlugProjectDir),
		// and on a shared backend such a broker requires the project identity
		// files: write them now (best-effort), not at the next hub start.
		s.ensureSharedProjectIdentityBestEffort(project)

		// Auto-link brokers that have auto_provide enabled
		s.autoLinkProviders(ctx, project)
	} else {
		// Existing project, and the update-authz gate above already passed
		// (or this project was resolved by an incidental git-remote match,
		// which never reaches here — see the gate above). Ensure associated
		// groups exist (backfill for projects created before group support
		// was added). The caller is deliberately NOT granted membership
		// here: register must not add the caller to the members group of a
		// project that already exists.
		s.projectsLogger().Debug("ensuring groups for existing project during register",
			"project_id", project.ID, "slug", project.Slug)
		s.createProjectGroup(ctx, project)
		s.createProjectMembersGroup(ctx, project)
		// The registering broker's existing provider path, read before this
		// request links it again: evidence for backfillLinkedOrigin.
		if req.BrokerID != "" {
			if prior, err := s.store.GetProjectProvider(ctx, project.ID, req.BrokerID); err == nil {
				priorProviderPath = prior.LocalPath
			}
		}
	}

	// Handle broker linking - two paths:
	// 1. New flow (preferred): BrokerID provided - link to existing broker (no secret generation)
	// 2. Deprecated flow: Broker object provided - create/update broker AND generate secret
	var broker *store.RuntimeBroker
	var brokerToken string
	var secretKey string

	if req.BrokerID != "" {
		// NEW FLOW: Link to existing broker registered via two-phase /brokers + /brokers/join.
		// The broker was looked up and authorized (authorizeBrokerProvide)
		// before the project was created or mutated; see the SECURITY-GATE
		// block preceding "Create new project if not found".
		broker = providedBroker

		// Add as project provider.
		localPath, err := s.registerProviderLocalPath(ctx, project, broker.ID, req.Path, created)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		provider := &store.ProjectProvider{
			ProjectID:  project.ID,
			BrokerID:   broker.ID,
			BrokerName: broker.Name,
			LocalPath:  localPath,
			Status:     broker.Status,
			LinkedBy:   linkedByForProvider(GetUserIdentityFromContext(ctx)),
		}

		if err := s.linkProjectProvider(ctx, provider); err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		LogLinkEvent(ctx, s.auditLogger, broker.ID, broker.Name, project.ID, provider.LinkedBy, s.clientIP(r),
			mergeBrokerAuditDetails(brokerAuditCredentialDetails(ctx), "path", "project_register"))
		if !created {
			s.backfillLinkedOrigin(ctx, project, broker.ID, priorProviderPath, req.Path)
		}

		// For linked projects (local directory) on the embedded broker,
		// initialize the .scion directory structure so agents and templates
		// directories exist. Only the embedded broker shares the hub's
		// filesystem; other brokers manage their own. The broker's global
		// directory is left to global init.
		if localPath != "" && s.isEmbeddedBroker(broker.ID) {
			if scionDir, ok := linkedProjectInitDir(localPath); ok {
				if err := initLinkedProjectDir(scionDir, nil, config.InitProjectOpts{SkipRuntimeCheck: true}); err != nil {
					s.projectsLogger().Warn("failed to initialize .scion in linked project",
						"project_id", project.ID, "localPath", localPath, "error", err.Error())
				}
			}
		}

		// No secret returned - broker already has credentials from /brokers/join
	} else if req.Broker != nil {
		// DEPRECATED FLOW: Embedded broker registration (creates broker and generates secret)
		util.Debugf("Warning: embedded Broker field in project registration is deprecated. Use two-phase registration: POST /brokers + POST /brokers/join, then pass brokerId")

		brokerID := req.Broker.ID
		callerUser := GetUserIdentityFromContext(ctx)

		// existingBroker and its authorization were already resolved and
		// decided above, before the project was created/mutated — see the
		// SECURITY-GATE block preceding "Create new project if not found".
		// A denied match by ID already returned 403 there; a denied match by
		// name was cleared to nil there so it falls through to the create
		// branch below, leaving the matched broker untouched.
		existingBroker := embeddedBroker
		registerOperation := auditevent.BrokerRegisterNew

		if existingBroker != nil {
			registerOperation = auditevent.BrokerRegisterReregister
			// Update existing broker. The name and slug are set at
			// creation or through the update API, so they are kept.
			broker = existingBroker
			status := store.BrokerStatusOnline
			connState := "connected"
			patch := store.RuntimeBrokerFieldUpdate{
				Status:          &status,
				ConnectionState: &connState,
			}
			// An empty version (hubsync sends none) keeps the stored one;
			// see brokerVersionToken.
			if req.Broker.Version != "" {
				ver := brokerVersionToken(req.Broker.Version)
				broker.Version = ver
				patch.Version = &ver
			}
			broker.Status = status
			broker.ConnectionState = connState
			// A re-register that sends no capabilities keeps the stored
			// ones; capabilities it sends replace them.
			if req.Broker.Capabilities != nil {
				broker.Capabilities = req.Broker.Capabilities
				patch.Capabilities = req.Broker.Capabilities
			}

			if err := s.store.PatchRuntimeBroker(ctx, broker.ID, patch); err != nil {
				writeErrorFromErr(w, err, "")
				return
			}
		} else {
			// Create new broker
			if brokerID == "" {
				brokerID = api.NewUUID()
			}

			broker = &store.RuntimeBroker{
				ID:              brokerID,
				Name:            req.Broker.Name,
				Slug:            api.Slugify(req.Broker.Name),
				Version:         brokerVersionToken(req.Broker.Version),
				Status:          store.BrokerStatusOnline,
				ConnectionState: "connected",
				Capabilities:    req.Broker.Capabilities,
			}

			// Record ownership on the newly created broker so the overwrite
			// path gated above has a recorded owner to authorize against; a
			// broker with no recorded owner has nothing for that check to
			// match. ownerForNewBroker returns "" when the caller has no
			// real identity, so this never writes a non-empty CreatedBy for
			// an empty-ID caller.
			broker.CreatedBy = ownerForNewBroker(callerUser)

			if err := s.store.CreateRuntimeBrokerClearingCredentials(ctx, broker); err != nil {
				writeErrorFromErr(w, err, "")
				return
			}
			// A row created (or re-created after a deregistration) here gets
			// its agents' reservations back before the registration answers.
			s.BackfillBrokerOnRegistration(ctx, broker.ID)
		}
		// The embedded branch requires an authenticated session user, so the
		// actor is that user (an empty ID is a bug path; the audit envelope
		// is then dropped with a warning, R14).
		LogEmbeddedRegistrationEvent(ctx, s.auditLogger, broker.ID, broker.Name, project.ID, linkedByForProvider(callerUser), s.clientIP(r),
			registerOperation, mergeBrokerAuditDetails(brokerAuditCredentialDetails(ctx), "operation", string(registerOperation), "path", "embedded"))

		// Add as project provider.
		localPath, err := s.registerProviderLocalPath(ctx, project, broker.ID, req.Path, created)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		// The embedded path does not call authorizeBrokerProvide: the caller
		// either created this broker (and owns it) or passed
		// brokerRemintTargetAuthorized above (creator, or super-admin with an
		// interactive or dev credential), which
		// is at least as strict as the broker.update consent check.
		provider := &store.ProjectProvider{
			ProjectID:  project.ID,
			BrokerID:   broker.ID,
			BrokerName: broker.Name,
			LocalPath:  localPath,
			Status:     store.BrokerStatusOnline,
			LinkedBy:   linkedByForProvider(callerUser),
		}

		if err := s.linkProjectProvider(ctx, provider); err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		LogLinkEvent(ctx, s.auditLogger, broker.ID, broker.Name, project.ID, provider.LinkedBy, s.clientIP(r),
			mergeBrokerAuditDetails(brokerAuditCredentialDetails(ctx), "path", "embedded"))

		// Generate HMAC credentials for the broker if broker auth service is available
		// (deprecated flow only - new flow gets secrets from /brokers/join).
		// The response carries a secret only when BOTH hold:
		//  - transport policy: the request arrived over TLS or from this host
		//    (config.ConfidentialArrival), as for join and rotate. Otherwise the
		//    project and broker are still registered, no secret is minted or
		//    returned, and the broker gets its secret by joining;
		//  - this request minted the broker's first secret. A broker that already
		//    has a secret gets none back: its stored secret is never returned here,
		//    and a new one comes only from POST /brokers/{id}/rotate-secret or
		//    /brokers/join.
		if !config.ConfidentialArrival(r, s.transportTrustedNets) {
			slog.Warn("Project register: broker secret withheld; the request did not arrive over TLS or from this host",
				"brokerID", broker.ID, "remote_addr", r.RemoteAddr)
		} else if s.brokerAuthService != nil {
			var err error
			secretKey, _, err = s.brokerAuthService.MintSecretIfAbsent(ctx, broker.ID)
			if err != nil {
				// Log but don't fail - broker is registered, can complete join later
				util.Debugf("Warning: failed to generate broker secret: %v", err)
				// Fall back to simple token for backward compatibility
				brokerToken = "broker_" + api.NewShortID() + "_" + api.NewShortID()
			}
		} else {
			// No broker auth service - use simple token
			brokerToken = "broker_" + api.NewShortID() + "_" + api.NewShortID()
		}
	}

	// Build match list for client-side disambiguation when multiple
	// projects share the same git remote.
	var matches []hubclient.ProjectMatch
	if len(gitRemoteMatches) > 0 {
		matches = make([]hubclient.ProjectMatch, len(gitRemoteMatches))
		for i, g := range gitRemoteMatches {
			matches[i] = hubclient.ProjectMatch{
				ID:   g.ID,
				Name: g.Name,
				Slug: g.Slug,
			}
		}
	}

	// The node image registry is shown redacted (ptone/scion#3916), the
	// storage values only to a hub admin or the broker itself, and a flat Cloud
	// Run row's private GCP host pair only to updaters or pure broker self.
	if broker != nil {
		shown := s.registerProjectBrokerForDisplay(ctx, broker)
		broker = &shown
	}
	writeJSON(w, http.StatusOK, RegisterProjectResponse{
		Project:     project,
		Broker:      broker,
		Created:     created,
		Matches:     matches,
		BrokerToken: brokerToken,
		SecretKey:   secretKey,
	})
}

func (s *Server) registerProjectBrokerForDisplay(ctx context.Context, broker *store.RuntimeBroker) store.RuntimeBroker {
	self := false
	if brokerIdent := GetBrokerIdentityFromContext(ctx); brokerIdent != nil && brokerIdent.BrokerID() == broker.ID {
		self = true
	}
	pureSelf := self && GetUserIdentityFromContext(ctx) == nil
	detail := pureSelf
	if !detail {
		if ident := GetIdentityFromContext(ctx); ident != nil {
			caps := s.authzService.ComputeCapabilities(ctx, ident, brokerResource(broker))
			detail = caps != nil && capabilityAllows(caps, ActionUpdate)
		}
	}
	return brokerForDisplayWithDetail(s.brokerStorageForViewer(ctx, *broker, pureSelf), detail)
}

// handleProjectRoutes routes requests under /api/v1/projects/{projectId}/...
// It supports both the project resource endpoints and nested agent endpoints.
func (s *Server) handleProjectRoutes(w http.ResponseWriter, r *http.Request) {
	// Extract project ID and remaining path
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/projects/")

	if path == "" {
		NotFound(w, "Project")
		return
	}

	// Parse the project ID (supports both UUID and {uuid}__{slug} format)
	// The project ID may contain "__" so we need to find the first "/"
	parts := strings.SplitN(path, "/", 2)
	projectIDRaw := parts[0]
	subPath := ""
	if len(parts) > 1 {
		subPath = parts[1]
	}

	// Skip the register and import endpoints - they are handled separately
	if projectIDRaw == "register" || projectIDRaw == "import" {
		NotFound(w, "Project")
		return
	}

	// Only listed sub-route segments dispatch; any other first segment
	// after the project ID is not a project route.
	if !projectSubRouteListed(subPath) {
		NotFound(w, "Project route")
		return
	}

	// Parse project ID to extract UUID (supports {uuid}__{slug} format)
	projectID := resolveProjectID(projectIDRaw)

	// Check for nested /members path (PM1: project-scoped members API)
	if strings.HasPrefix(subPath, "members") {
		memberPath := strings.TrimPrefix(subPath, "members")
		memberPath = strings.TrimPrefix(memberPath, "/")
		memberPath = strings.TrimSuffix(memberPath, "/")
		// ptone/scion#2529 P1: …/members/principals/{principalType}/{principalId}
		// sits above handleProjectMemberByID's binding-ID dispatch — binding
		// IDs are UUIDs, so there is no collision with the literal
		// "principals" segment.
		if strings.HasPrefix(memberPath, "principals/") {
			principalPath := strings.TrimPrefix(memberPath, "principals/")
			parts := strings.SplitN(principalPath, "/", 2)
			// L6 (review r1): principalPath comes from r.URL.Path, which
			// net/http has already percent-decoded once — a further
			// url.PathUnescape here double-decoded it (e.g. a principal ID
			// that is literally "a%40b" was silently corrupted to "a@b").
			// Reject an ID containing "/" rather than accepting it as part
			// of a two-segment ID: SplitN(…, 2) otherwise lets
			// "principals/user/a/b" through as principalID "a/b".
			if len(parts) == 2 && parts[0] != "" && parts[1] != "" && !strings.Contains(parts[1], "/") {
				s.handleProjectMemberPrincipal(w, r, projectID, parts[0], parts[1])
			} else {
				NotFound(w, "Member principal")
			}
			return
		}
		// ptone/scion#2529 P2: read-only assignable-roles view. A literal
		// segment, so like "principals" it cannot collide with a UUID
		// binding ID.
		if memberPath == "assignable-roles" {
			s.handleProjectAssignableRoles(w, r, projectID)
			return
		}
		if memberPath == "" {
			s.handleProjectMembers(w, r, projectID)
		} else {
			s.handleProjectMemberByID(w, r, projectID, memberPath)
		}
		return
	}

	// Project visitor grants (ptone/scion#4603):
	// …/visitors and …/visitors/{visitorId}.
	if rest, ok := strings.CutPrefix(subPath, "visitors"); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		s.handleProjectVisitors(w, r, projectID, rest)
		return
	}

	// Project-private HTML artifact build-pack admin & consumer routes (ptone/scion#13231).
	if rest, ok := strings.CutPrefix(subPath, "admin/artifact-build-packs"); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		if !s.experimentEnabled(experiments.ArtifactBuildPacks) {
			NotFound(w, "route")
			return
		}
		s.artifactPackHandlers.HandleProjectAdmin(w, r, projectID, rest)
		return
	}
	if rest, ok := strings.CutPrefix(subPath, "artifact-build-packs"); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		if !s.experimentEnabled(experiments.ArtifactBuildPacks) {
			NotFound(w, "route")
			return
		}
		s.artifactPackHandlers.HandleProjectConsumer(w, r, projectID, rest)
		return
	}

	// Project self-leave (ptone/scion#7494).
	if subPath == "leave" {
		s.handleProjectLeave(w, r, projectID)
		return
	}

	// Project decisions page & answer log (ptone/scion#7799).
	if subPath == "decisions" {
		s.withDecisionsBellReconcile(func(w http.ResponseWriter, r *http.Request) {
			s.handleProjectDecisions(w, r, projectID)
		})(w, r)
		return
	}
	if subPath == "decisions/suggestions" {
		s.handleProjectDecisionSuggestions(w, r, projectID)
		return
	}
	if strings.HasPrefix(subPath, "decisions/") {
		NotFound(w, "Project decision route")
		return
	}

	// RS1: Atomic ownership transfer endpoint.
	if subPath == "transfer-ownership" {
		s.handleTransferOwnership(w, r, projectID)
		return
	}

	// Nested /agents paths: routeGuard resolved the agent sub-route.
	if subPath == "agents" || strings.HasPrefix(subPath, "agents/") {
		s.handleProjectAgents(w, r, projectID)
		return
	}

	// Check for nested /env path
	if strings.HasPrefix(subPath, "env") {
		envPath := strings.TrimPrefix(subPath, "env")
		envPath = strings.TrimPrefix(envPath, "/")
		if envPath == "" {
			s.handleProjectEnvVars(w, r, projectID)
		} else {
			s.handleProjectEnvVarByKey(w, r, projectID, envPath)
		}
		return
	}

	// Check for nested /secrets path
	if strings.HasPrefix(subPath, "secrets") {
		secretPath := strings.TrimPrefix(subPath, "secrets")
		secretPath = strings.TrimPrefix(secretPath, "/")
		if secretPath == "" {
			s.handleProjectSecrets(w, r, projectID)
		} else {
			s.handleProjectSecretByKey(w, r, projectID, secretPath)
		}
		return
	}

	// Check for nested /providers path
	if strings.HasPrefix(subPath, "providers") {
		providerPath := strings.TrimPrefix(subPath, "providers")
		providerPath = strings.TrimPrefix(providerPath, "/")
		s.handleProjectProviders(w, r, projectID, providerPath)
		return
	}

	// Every shared-dir operation — list/create, delete-by-name, archive
	// download, and the file operations (list, download, upload, write,
	// delete) — is dispatched through one entry point that authorizes before
	// it routes, the same single-entry-point shape used for the workspace
	// subtree below. A shared-dir path added later inherits the check by
	// construction instead of needing each leaf to remember one.
	if strings.HasPrefix(subPath, "shared-dirs") {
		sdPath := strings.TrimPrefix(subPath, "shared-dirs")
		sdPath = strings.TrimPrefix(sdPath, "/")
		s.handleProjectSharedDirRoutes(w, r, projectID, sdPath)
		return
	}

	if subPath == "workspace-migrations" || strings.HasPrefix(subPath, "workspace-migrations/") {
		wmPath := strings.TrimPrefix(subPath, "workspace-migrations")
		wmPath = strings.TrimPrefix(wmPath, "/")
		wmPath = strings.TrimSuffix(wmPath, "/")
		s.requireExperiment(experiments.WorkspaceMigration, func(w http.ResponseWriter, r *http.Request) {
			s.handleProjectWorkspaceMigrations(w, r, projectID, wmPath)
		})(w, r)
		return
	}

	// Check for nested /injected-skills path
	if strings.HasPrefix(subPath, "injected-skills") {
		siPath := strings.TrimPrefix(subPath, "injected-skills")
		siPath = strings.TrimPrefix(siPath, "/")
		siPath = strings.TrimSuffix(siPath, "/")
		if siPath == "" {
			s.handleProjectInjectedSkills(w, r, projectID)
		} else {
			s.handleProjectInjectedSkillByID(w, r, projectID, siPath)
		}
		return
	}

	// Check for nested /gcp-service-accounts path
	if strings.HasPrefix(subPath, "gcp-service-accounts") {
		saPath := strings.TrimPrefix(subPath, "gcp-service-accounts")
		saPath = strings.TrimPrefix(saPath, "/")
		if saPath == "" {
			s.handleProjectGCPServiceAccounts(w, r, projectID)
		} else {
			s.handleProjectGCPServiceAccountByID(w, r, projectID, saPath)
		}
		return
	}

	// Check for nested /message-logs path (project-level message audit log)
	if subPath == api.AgentActionMessageLogs {
		s.handleProjectMessageLogs(w, r, projectID)
		return
	}
	if subPath == api.AgentActionMessageLogsStream {
		s.handleProjectMessageLogsStream(w, r, projectID)
		return
	}

	// Check for nested /scheduled-events path
	if strings.HasPrefix(subPath, "scheduled-events") {
		eventPath := strings.TrimPrefix(subPath, "scheduled-events")
		eventPath = strings.TrimPrefix(eventPath, "/")
		s.handleScheduledEvents(w, r, projectID, eventPath)
		return
	}

	// Check for nested /schedules path (recurring schedules)
	if strings.HasPrefix(subPath, "schedules") {
		schedulePath := strings.TrimPrefix(subPath, "schedules")
		schedulePath = strings.TrimPrefix(schedulePath, "/")
		s.handleSchedules(w, r, projectID, schedulePath)
		return
	}

	// Check for nested /triggers, /trigger-events, and /webhook-endpoints paths (hub.triggers experiment)
	if subPath == "triggers" || strings.HasPrefix(subPath, "triggers/") {
		triggerPath := strings.TrimPrefix(subPath, "triggers")
		triggerPath = strings.TrimPrefix(triggerPath, "/")
		s.handleTriggers(w, r, projectID, triggerPath)
		return
	}
	if subPath == "trigger-events" || strings.HasPrefix(subPath, "trigger-events/") {
		eventPath := strings.TrimPrefix(subPath, "trigger-events")
		eventPath = strings.TrimPrefix(eventPath, "/")
		s.handleTriggerEvents(w, r, projectID, eventPath)
		return
	}
	if subPath == "trigger-fires" || strings.HasPrefix(subPath, "trigger-fires/") {
		firePath := strings.TrimPrefix(subPath, "trigger-fires")
		firePath = strings.TrimPrefix(firePath, "/")
		s.handleTriggerFires(w, r, projectID, firePath)
		return
	}
	if subPath == "webhook-endpoints" || strings.HasPrefix(subPath, "webhook-endpoints/") {
		endpointPath := strings.TrimPrefix(subPath, "webhook-endpoints")
		endpointPath = strings.TrimPrefix(endpointPath, "/")
		s.handleWebhookEndpoints(w, r, projectID, endpointPath)
		return
	}
	if subPath == "rule-proposals" || strings.HasPrefix(subPath, "rule-proposals/") {
		proposalPath := strings.TrimPrefix(subPath, "rule-proposals")
		proposalPath = strings.TrimPrefix(proposalPath, "/")
		s.handleRuleProposals(w, r, projectID, proposalPath)
		return
	}

	// Check for nested /metrics-summary path (lightweight project metrics summary)
	if subPath == "metrics-summary" {
		s.handleProjectMetricsSummary(w, r, projectID)
		return
	}

	// Tokenomics Track 1 project usage summary (GET /api/v1/projects/{id}/usage)
	// and token budgets (GET /api/v1/projects/{id}/usage/budgets,
	// POST /api/v1/projects/{id}/usage/budgets/{budgetId}:override).
	if subPath == "usage" {
		s.handleProjectUsage(w, r, projectID)
		return
	}
	if subPath == "usage/budgets" {
		s.handleProjectUsageBudgets(w, r, projectID)
		return
	}
	if budgetID, ok := parseUsageBudgetOverrideSubpath(subPath); ok {
		s.handleProjectUsageBudgetOverride(w, r, projectID, budgetID)
		return
	}
	if strings.HasPrefix(subPath, "usage/") {
		NotFound(w, "Project usage route")
		return
	}

	// Check for nested /metrics/summary path (DB-backed session metrics summary)
	if subPath == "metrics/summary" {
		s.handleProjectSessionMetricsSummary(w, r, projectID)
		return
	}

	// Check for nested /metrics path (project-scoped metrics dashboard)
	if subPath == "metrics" || strings.HasPrefix(subPath, "metrics/") {
		metricsPath := strings.TrimPrefix(subPath, "metrics")
		metricsPath = strings.TrimPrefix(metricsPath, "/")
		s.handleProjectMetricsDashboard(w, r, projectID, metricsPath)
		return
	}

	// Check for nested /pre-start-hooks path
	if subPath == "pre-start-hooks" || strings.HasPrefix(subPath, "pre-start-hooks/") {
		pshPath := strings.TrimPrefix(subPath, "pre-start-hooks")
		pshPath = strings.TrimPrefix(pshPath, "/")
		pshPath = strings.TrimSuffix(pshPath, "/")
		if pshPath == "" {
			s.handleProjectPreStartHooks(w, r, projectID)
		} else {
			s.handleProjectPreStartHookByID(w, r, projectID, pshPath)
		}
		return
	}

	// Check for nested /settings path
	if subPath == "settings" {
		s.handleProjectSettings(w, r, projectID)
		return
	}

	// Check for nested /settings/resolved path. Must be tested separately from
	// "settings" above rather than as a prefix: this is a distinct read-only
	// sub-resource with no PUT, not a mode of the settings endpoint.
	if subPath == "settings/resolved" {
		s.handleProjectSettingsResolved(w, r, projectID)
		return
	}

	// Check for nested /messaging-policy path (cross-project inbound policy)
	if subPath == "messaging-policy" {
		s.handleProjectMessagingPolicy(w, r, projectID)
		return
	}

	// Per-project System One hub instance allowlist (ptone/scion#8045, D1):
	// …/system-one/instances and …/system-one/instances/{name}.
	if rest, ok := strings.CutPrefix(subPath, "system-one/instances"); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		s.handleProjectSystemOneInstances(w, r, projectID, rest)
		return
	}

	// Read-only discovery summary of available Hub System One instances for
	// callers who already pass project System One binding authorization (A2):
	// …/system-one/available-instances.
	if subPath == "system-one/available-instances" {
		s.handleProjectSystemOneAvailableInstances(w, r, projectID)
		return
	}

	// Standalone System One evaluation (ptone/scion#10138):
	// …/system-one/evaluations.
	if subPath == "system-one/evaluations" {
		s.handleProjectSystemOneEvaluate(w, r, projectID)
		return
	}

	// Standalone System One evaluation instance discovery (ptone/scion#10139):
	// …/system-one/evaluation-instances.
	if subPath == "system-one/evaluation-instances" {
		s.handleProjectSystemOneEvaluationInstances(w, r, projectID)
		return
	}

	// Project message policies (ptone/scion#8047):
	// …/message-policies, …/message-policies/test, …/message-policies/decisions,
	// …/message-policies/{policyId}, …/message-policies/{policyId}/test, and
	// …/message-policies/{policyId}/decisions.
	if rest, ok := strings.CutPrefix(subPath, "message-policies"); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		s.handleProjectMessagePolicies(w, r, projectID, rest)
		return
	}

	// Check for nested /set-template path
	if subPath == "set-template" {
		s.handleSetTemplate(w, r, projectID)
		return
	}

	// Check for nested /clone path
	if subPath == "clone" {
		s.handleProjectClone(w, r, projectID)
		return
	}

	// Check for nested /export and /export-inventory paths (project template bundle export, ptone/scion#1174)
	if subPath == "export" {
		s.handleProjectExport(w, r, projectID)
		return
	}
	if subPath == "export-inventory" {
		s.handleProjectExportInventory(w, r, projectID)
		return
	}
	if subPath == "import-checklist" {
		s.handleProjectImportChecklist(w, r, projectID)
		return
	}
	if subPath == "app" || strings.HasPrefix(subPath, "app/") {
		s.handleProjectApp(w, r, projectID, strings.TrimPrefix(strings.TrimPrefix(subPath, "app"), "/"))
		return
	}
	if subPath == "desktops" {
		if !desktopSessionOnlyAllowed(w, r) {
			return
		}
		desktopsArea(s).HandleProjectDesktops(w, r, projectID)
		return
	}

	// Check for nested /discover-templates path
	if subPath == "discover-templates" {
		s.handleProjectDiscoverTemplates(w, r, projectID)
		return
	}

	// Check for nested /discover-harness-configs path
	if subPath == "discover-harness-configs" {
		s.handleProjectDiscoverHarnessConfigs(w, r, projectID)
		return
	}

	// Check for nested /import-templates path
	if subPath == "import-templates" {
		s.handleProjectImportTemplates(w, r, projectID)
		return
	}

	// Check for nested /import-harness-configs path
	if subPath == "import-harness-configs" {
		s.handleProjectImportHarnessConfigs(w, r, projectID)
		return
	}

	// Every subtree that reads or writes the project workspace — the file
	// API, the archive, pull, sync status and the cache endpoints — is
	// dispatched through one entry point that authorizes before it routes.
	//
	// These used to be seven sibling branches here, each calling straight into
	// its handler. None of them authorized, because authorization in this
	// dispatcher is done per leaf and these leaves were never given a gate:
	// control reaches them and returns long before it would arrive at
	// getProject or updateProject, which do gate correctly. A single entry
	// point means a workspace subtree added later inherits the check instead
	// of silently repeating the omission.
	if isProjectWorkspaceSubPath(subPath) {
		s.handleProjectWorkspaceRoutes(w, r, projectID, subPath)
		return
	}

	// Project GitHub App and git identity settings
	switch subPath {
	case "github", "github/options", "github-installation", "github-status", "github-permissions", "github-extra-repos", "git-identity":
		s.handleProjectGitHubRoutes(w, r, projectID, subPath)
		return
	}

	// Project Git SSH key and known_hosts management (ptone/scion#1421)
	if subPath == "git" || strings.HasPrefix(subPath, "git/") {
		s.handleProjectGitRoutes(w, r, projectID, subPath)
		return
	}

	// Project Git remote update (ptone/scion#469)
	if subPath == "git-remote" {
		s.handleProjectGitRemote(w, r, projectID)
		return
	}

	// Project Jira Cloud links, bindings, and verification (hub.jira_integration)
	if subPath == "jira" || strings.HasPrefix(subPath, "jira/") {
		s.handleProjectJiraRoutes(w, r, projectID, subPath)
		return
	}

	if subPath == "trigger-sources" || strings.HasPrefix(subPath, "trigger-sources/") {
		s.handleProjectTriggerSourcesRoutes(w, r, projectID, subPath)
		return
	}

	if subPath == "presence" {
		s.handleProjectPresence(w, r, projectID)
		return
	}

	// Otherwise handle as project resource
	s.handleProjectByIDInternal(w, r, projectID, subPath)
}

// handleProjectByIDInternal handles project resource operations
func (s *Server) handleProjectByIDInternal(w http.ResponseWriter, r *http.Request, projectID, subPath string) {
	// Only handle if no subpath (direct project resource)
	if subPath != "" {
		NotFound(w, "Project resource")
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.getProject(w, r, projectID)
	case http.MethodPatch:
		s.updateProject(w, r, projectID)
	case http.MethodDelete:
		s.deleteProject(w, r, projectID)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPatch, http.MethodDelete)
	}
}

// handleProjectAgents handles agent operations scoped to a project
// Path: /api/v1/projects/{projectId}/agents[/{agentId}[/{action}]]
func (s *Server) handleProjectAgents(w http.ResponseWriter, r *http.Request, projectID string) {
	ctx := r.Context()

	route, ok := requireAgentSubRoute(w, r)
	if !ok {
		return
	}
	if resolveProjectID(route.ProjectID) != projectID {
		NotFound(w, "Project")
		return
	}

	// Verify project exists
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if err == store.ErrNotFound {
			// A visitor gets the one refusal for an unknown project too
			// (admitVisitorSubRoute already refused it before here).
			if isVisitorIdentity(GetIdentityFromContext(ctx)) {
				writeVisitorRefusal(w)
				return
			}
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	agentIDRaw := route.AgentID
	switch route.RouteID {
	case ProjectAgentRouteStopAll:
		// POST /api/v1/projects/{projectId}/agents/stop-all
		s.handleStopAllAgents(w, r, project.ID)

	case ProjectAgentRouteCollection:
		// No agent ID - list or create agents in this project
		switch r.Method {
		case http.MethodGet:
			s.listProjectAgents(w, r, project.ID)
		case http.MethodPost:
			s.createProjectAgent(w, r, project.ID)
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodPost)
		}

	case ProjectAgentRouteRoot:
		// Agent by ID within project
		switch r.Method {
		case http.MethodGet:
			s.getProjectAgent(w, r, project.ID, agentIDRaw)
		case http.MethodPatch:
			s.updateProjectAgent(w, r, project.ID, agentIDRaw)
		case http.MethodDelete:
			s.deleteProjectAgent(w, r, project.ID, agentIDRaw)
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodPatch, http.MethodDelete)
		}

	case ProjectAgentRouteLabels:
		s.handleProjectAgentLabels(w, r, project.ID, agentIDRaw)

	default:
		action, ok := projectAgentRouteActions[route.RouteID]
		if !ok {
			NotFound(w, "Agent route")
			return
		}
		s.handleProjectAgentAction(w, r, project.ID, agentIDRaw, action)
	}
}

// projectAgentRouteActions maps project-form agent action routes to the
// action name handleProjectAgentAction dispatches on.
var projectAgentRouteActions = map[AgentSubRouteID]string{
	ProjectAgentRouteLogs:              api.AgentActionLogs,
	ProjectAgentRouteScreen:            api.AgentActionScreen,
	ProjectAgentRouteCloudLogs:         "cloud-logs",
	ProjectAgentRouteCloudLogsStream:   "cloud-logs/stream",
	ProjectAgentRouteMessageLogs:       api.AgentActionMessageLogs,
	ProjectAgentRouteMessageLogsStream: api.AgentActionMessageLogsStream,
	ProjectAgentRouteActionStatus:      api.AgentActionStatus,
	ProjectAgentRouteActionStart:       api.AgentActionStart,
	ProjectAgentRouteActionStop:        api.AgentActionStop,
	ProjectAgentRouteActionSuspend:     api.AgentActionSuspend,
	ProjectAgentRouteActionSnapshotTag: api.AgentActionSnapshotTag,
	ProjectAgentRouteActionRevert:      api.AgentActionRevert,
	ProjectAgentRouteActionRestart:     api.AgentActionRestart,
	ProjectAgentRouteActionMessage:     api.AgentActionMessage,
	ProjectAgentRouteActionInterrupt:   api.AgentActionInterrupt,
	ProjectAgentRouteActionExec:        api.AgentActionExec,
	ProjectAgentRouteActionRestore:     api.AgentActionRestore,
	ProjectAgentRouteActionEnv:         api.AgentActionEnv,
	ProjectAgentRouteActionOutbound:    api.AgentActionOutboundMessage,
	ProjectAgentRouteActionMessageMode: api.AgentActionSetMessageMode,
	ProjectAgentRouteActionReincarnate: api.AgentActionReincarnate,
	ProjectAgentRouteActionResetAuth:   api.AgentActionResetAuth,
	ProjectAgentRouteActionKeys:        api.AgentActionKeys,
}

// listProjectAgents lists agents within a specific project
func (s *Server) listProjectAgents(w http.ResponseWriter, r *http.Request, projectID string) {
	// A project visitor gets the visitor view only (routeGuard admitted it
	// through admitVisitorSubRoute for this request).
	if isVisitorIdentity(GetIdentityFromContext(r.Context())) {
		s.listProjectAgentsForVisitor(w, r, projectID)
		return
	}
	// An agent delegated credential takes its scope only from the delegated
	// list arm, narrowed to this project (.design/agent-delegation.md §11.8).
	// Its branch refuses sort= and ids= itself (delegated_list_sort_unsupported),
	// so it runs before the ids= format check below, as on the hub agent list.
	if d, ok := GetIdentityFromContext(r.Context()).(*DelegatedAgentIdentity); ok && d != nil {
		s.listProjectAgentsDelegated(w, r, d, projectID)
		return
	}
	// The ids= format check runs before any authorization or store call
	// this handler makes (see parseAgentListIDs).
	if q := r.URL.Query(); !validateAgentListIDs(w, q, agentListLimit(q), isSortedModeRequest(q)) {
		return
	}
	if !checkAgentReadScope(w, r) {
		return
	}
	// The listing performs no authorization-state writes, so one input memo
	// serves every authorization decision this request makes.
	r = r.WithContext(withAuthzInputMemo(r.Context()))

	ctx := r.Context()
	agentIdent := GetAgentIdentityFromContext(ctx)
	query := r.URL.Query()
	sorted := isSortedModeRequest(query)
	switch {
	case !sorted:
		perfSetEndpoint(ctx, perfEndpointAgentsProjectLegacy)
	case agentIdent != nil:
		perfSetEndpoint(ctx, perfEndpointAgentsProjectSortedAg)
	default:
		perfSetEndpoint(ctx, perfEndpointAgentsProjectSorted)
	}

	if agentIdent != nil {
		// checkAgentReadScope only checks that the token carries the
		// project:read scope bit; it never compared the token's own project
		// to the {id} in this URL. A token minted for one project could
		// therefore list a different project's agents -- their metadata
		// always, and (on rows a prior bug had polluted) their secrets too.
		// 404, matching the "Project" shape returned a few lines up for a
		// project that does not exist at all, so a token from another
		// project cannot distinguish "wrong project" from "no such project".
		if agentIdent.ProjectID() != projectID {
			NotFound(w, "Project")
			return
		}
	} else {
		// A user identity (or no identity) reached no gate at all here before
		// this fix: any authenticated hub user, project member or not, got
		// every agent record in the project. Require agent.list on the
		// project, returning 404 ("Project not found") on deny to match a
		// missing project (consistent with authorizeRead, ptone/scion#2084).
		gateDone := perfPhaseStart(ctx, perfPhaseListScopeAuthz)
		allowed := s.authorizeReadAction(w, r, Resource{Type: "agent", ParentType: "project", ParentID: projectID}, ActionList, "Project")
		gateDone()
		if !allowed {
			return
		}
	}

	filter, ok := projectAgentListFilter(w, query, projectID)
	if !ok {
		return
	}
	if !s.applyProjectAgentFilterQuery(ctx, w, query, GetIdentityFromContext(ctx), &filter) {
		return
	}

	limit := 500
	if l := query.Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	if sorted {
		params, ok := parseAgentListParams(w, query, limit)
		if !ok {
			return
		}
		if agentIdent != nil {
			// Agent-JWT sorted path: no per-item read filter, unlike the
			// user path.
			s.listProjectAgentsSortedAgentJWT(w, r, projectID, filter, params)
		} else {
			s.listProjectAgentsSorted(w, r, projectID, filter, params)
		}
		return
	}

	// Legacy mode. identity is resolved generically (user or agent) because
	// the new project cursor binding below covers both callers (it applies
	// in both legacy and sorted mode; the CLI walk test exercises both).
	identity := GetIdentityFromContext(ctx)
	cursorBinding := scopedCursorBinding(sortSuffix("project-agents:"+projectID, "", ""), filter, identity)
	cursor := query.Get("cursor")
	if cursor != "" {
		if err := validateAuthorizedListCursor(cursor, cursorBinding); err != nil {
			writeInvalidCursor(w)
			return
		}
	}

	// Agent-list rule (ptone/scion#3346): for a user caller, an agent appears
	// in an agent list, its pages and its totalCount only if the caller can
	// read that agent. listAgents and listProjectAgents both apply it, so the
	// two endpoints return the same set for the same project. Passing the
	// project-level agent.list gate above does not by itself make every
	// agent in the project readable. Agent callers are outside this rule and
	// keep the unfiltered sibling listing (listAgentsLegacyPage).
	result, err := s.listAgentsLegacyPage(ctx, identity, filter, cursor, cursorBinding, limit)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Enrich agents with project and broker names
	s.enrichAgents(ctx, result.Items)

	// Compute per-item and scope capabilities. Every item is rendered: the
	// user path above already holds only readable agents.
	capsDone := perfPhaseStart(ctx, perfPhaseCapabilities)
	resources := make([]Resource, len(result.Items))
	for i := range result.Items {
		resources[i] = agentResource(&result.Items[i])
	}
	caps := s.authzService.ComputeCapabilitiesBatch(ctx, identity, resources, "agent")
	agents := make([]AgentWithCapabilities, 0, len(result.Items))
	for i := range result.Items {
		item := result.Items[i]
		item.AppliedConfig, item.PendingConfig = s.redactAgentConfigsForResponse(item.AppliedConfig, item.PendingConfig, s.envViewAllowed(ctx, identity, &item, caps[i]))
		agents = append(agents, AgentWithCapabilities{Agent: item, Cap: caps[i]})
	}
	capsDone()
	// identity == nil is unreachable here: the authorize call above already
	// writes 401 for an unauthenticated non-agent caller before this point.

	var scopeCap *Capabilities
	if identity != nil {
		scopeCapDone := perfPhaseStart(ctx, perfPhaseScopeCapabilities)
		scopeCap = s.authzService.ComputeScopeCapabilities(ctx, identity, "project", projectID, "agent")
		scopeCapDone()
	}

	s.writeAgentList(ctx, w, legacyAgentListView(query), parseAgentListIncludes(query), ListAgentsResponse{
		Agents:                agents,
		NextCursor:            result.NextCursor,
		TotalCount:            result.TotalCount,
		TotalCountApproximate: result.TotalCountApproximate,
		ServerTime:            time.Now().UTC(),
		Capabilities:          scopeCap,
	})
}

// projectAgentListFilter builds the store filter of a project agent list
// from the caller's query: the project, broker, phase, deleted, attribute,
// relationship and label filters. It writes 400 and returns false for a
// malformed filter. listProjectAgents and its delegated branch share it.
func projectAgentListFilter(w http.ResponseWriter, query url.Values, projectID string) (store.AgentFilter, bool) {
	filter := store.AgentFilter{
		ProjectID:       projectID,
		RuntimeBrokerID: query.Get("runtimeBrokerId"),
		Phase:           query.Get("phase"),
		IncludeDeleted:  query.Get("includeDeleted") == "true",
	}
	if err := applyAgentAttributeAndRelationshipFilters(&filter, query); err != nil {
		BadRequest(w, err.Error())
		return store.AgentFilter{}, false
	}
	if labelParams := query["label"]; len(labelParams) > 0 {
		parsed, err := parseLabelFilters(labelParams)
		if err != nil {
			BadRequest(w, err.Error())
			return store.AgentFilter{}, false
		}
		filter.Labels = parsed
	}
	return filter, true
}

// applyProjectAgentFilterQuery parses and translates ?q= for project-scoped
// agent lists (using schemas.ProjectAgents, which excludes project: and is:).
func (s *Server) applyProjectAgentFilterQuery(ctx context.Context, w http.ResponseWriter, query url.Values, identity Identity, filter *store.AgentFilter) bool {
	rawQ := query.Get("q")
	if rawQ == "" {
		return true
	}
	parsed, fqErr := filterquery.Parse(rawQ, schemas.ProjectAgents.HasKey)
	if fqErr != nil {
		writeInvalidFilterQuery(w, fqErr)
		return false
	}
	if vErr := schemas.ProjectAgents.Validate(parsed); vErr != nil {
		writeInvalidFilterQuery(w, vErr)
		return false
	}
	translated := store.TranslateAgentQuery(parsed, s.buildAgentQueryResolver(ctx, identity, nil))
	filter.Query = translated.Terms
	return true
}

// createProjectAgent creates an agent within a specific project
func (s *Server) createProjectAgent(w http.ResponseWriter, r *http.Request, projectID string) {
	ctx := r.Context()

	// Authorization for every caller kind. This route had no gate at all before
	// #591: any agent token could create an agent in any project, and it is the
	// route the CLI uses for create/start/sync. The URL project implies no
	// isolation by itself. Authorize before reading the body so unauthorized
	// callers consume zero body bytes.
	if !s.authorizeAgentCreate(w, r, projectID) {
		return
	}

	var req CreateAgentRequest
	if !readBoundedCreateAgentRequest(w, r, &req, nil) {
		return
	}

	// Validate required fields
	if req.Name == "" {
		ValidationError(w, "name is required", nil)
		return
	}
	if req.CleanupMode != "" && req.CleanupMode != "strict" && req.CleanupMode != "force" {
		ValidationError(w, "cleanupMode must be 'strict' or 'force'", nil)
		return
	}
	if err := labels.Validate(req.Labels); err != nil {
		ValidationError(w, "Invalid labels: "+err.Error(), nil)
		return
	}

	// Resolve caller identity for creator tracking (attribution only — the
	// authorization decision is made above).
	attr, err := s.resolveAgentCreateAttribution(ctx)
	if err != nil {
		writeAgentCreateAttributionError(ctx, w, err)
		return
	}
	s.createAgentInProject(w, r, req, projectID, attr.CreatedBy, attr.CreatorName, attr.Ancestry, attr.NotifySubscriberType, attr.NotifySubscriberID)
}

// getProjectAgent gets an agent by ID within a specific project.
//
// This used to resolve the agent and serialize it directly with no
// authorization check at all for a user caller -- a non-member could read
// any agent's full record (including, before the AppliedConfig.Env response
// gate, its plaintext env). It now requires the same agent.read permission
// getAgent (handlers_agents_core.go) enforces for a user identity, and
// shares that function's writeAgentGetResponse for the response body itself,
// so the two routes cannot drift on what a single-agent response looks like.
//
// An agent-JWT caller reading itself is exempted from that permission check
// (TestReadEndpoint_ProjectScopedAgents_WithReadScope_Allowed): agent.read
// has no AgentScopes mapping, so the strict check would otherwise deny even
// an agent reading its own record. getAgent applies the same exemption.
// Reading a *different* agent in the caller's project goes through
// authorizeRead with agentStatusReadResource (which still enforces the
// launcher status-read rule for agent callers in authz_launcher_read.go).
// Both user/PAT and agent callers that are denied receive the same 404
// ("Resource not found") as a missing agent (ptone/scion#2084).
func (s *Server) getProjectAgent(w http.ResponseWriter, r *http.Request, projectID, agentID string) {
	// A project visitor gets the visitor view only (routeGuard admitted it
	// through admitVisitorSubRoute for this request).
	if isVisitorIdentity(GetIdentityFromContext(r.Context())) {
		s.getProjectAgentForVisitor(w, r, projectID, agentID)
		return
	}
	if !checkAgentReadScope(w, r) {
		return
	}

	ctx := r.Context()
	agent, err := s.resolveProjectAgent(ctx, projectID, agentID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	isSelf := false
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		if agentIdent.ProjectID() != projectID {
			writeAgentNotFound(w)
			return
		}
		isSelf = agentIdent.ID() == agent.ID
	}
	if !isSelf {
		if !s.authorizeRead(w, r, agentStatusReadResource(agent), "Resource") {
			return
		}
	}

	s.writeAgentGetResponse(w, r, agent)
}

// updateProjectAgent updates an agent within a specific project.
//
// This used to apply a hand-rolled subset of field updates (name/labels/
// annotations/taskSummary) with no authorization check at all -- any
// authenticated caller, project member or not, could rewrite any agent's
// metadata. It now resolves the agent the same way the other project-scoped
// agent routes do (resolveProjectAgent) and hands off to applyAgentUpdate,
// the same authorized update path PATCH /api/v1/agents/{id} uses, so both
// routes share one implementation of "what may be updated and who may update
// it" instead of two that can drift.
func (s *Server) updateProjectAgent(w http.ResponseWriter, r *http.Request, projectID, agentID string) {
	agent, err := s.resolveProjectAgent(r.Context(), projectID, agentID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	s.applyAgentUpdate(w, r, agent)
}

// deleteProjectAgent deletes an agent within a specific project
func (s *Server) deleteProjectAgent(w http.ResponseWriter, r *http.Request, projectID, agentID string) {
	ctx := r.Context()

	// Try to get by slug first to verify project membership
	agent, err := s.store.GetAgentBySlug(ctx, projectID, agentID)
	if err != nil {
		if err == store.ErrNotFound {
			// Try by UUID
			agent, err = s.store.GetAgent(ctx, agentID)
			if err != nil {
				writeErrorFromErr(w, err, "")
				return
			}
			if agent.ProjectID != projectID {
				NotFound(w, "Agent")
				return
			}
		} else {
			writeErrorFromErr(w, err, "")
			return
		}
	}

	s.performAgentDelete(w, r, agent)
}

// handleProjectAgentAction handles actions on agents within a project
func (s *Server) handleProjectAgentAction(w http.ResponseWriter, r *http.Request, projectID, agentID, action string) {
	// Agent logs relay (GET, proxied to broker); handle before the POST-only gate.
	if action == "logs" {
		resolvedAgent, err := s.resolveProjectAgent(r.Context(), projectID, agentID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		s.handleAgentLogs(w, r, resolvedAgent.ID)
		return
	}

	// Saved suspend screen (GET); handle before the POST-only gate.
	if action == api.AgentActionScreen {
		s.handleProjectAgentScreen(w, r, projectID, agentID)
		return
	}

	// Cloud-logs actions are GET endpoints; handle before the POST-only gate.
	if action == "cloud-logs" || action == "cloud-logs/stream" {
		resolvedAgent, err := s.resolveProjectAgent(r.Context(), projectID, agentID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if action == "cloud-logs" {
			s.handleAgentCloudLogs(w, r, resolvedAgent.ID)
		} else {
			s.handleAgentCloudLogsStream(w, r, resolvedAgent.ID)
		}
		return
	}

	// Message-logs actions are GET endpoints; handle before the POST-only gate.
	if action == api.AgentActionMessageLogs || action == api.AgentActionMessageLogsStream {
		resolvedAgent, err := s.resolveProjectAgent(r.Context(), projectID, agentID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if action == api.AgentActionMessageLogs {
			s.handleAgentMessageLogs(w, r, resolvedAgent.ID)
		} else {
			s.handleAgentMessageLogsStream(w, r, resolvedAgent.ID)
		}
		return
	}

	// NOTE: messages/stream is intentionally NOT routed here. The project-
	// scoped path only serves message-logs endpoints (Cloud Logging).
	// The hub-store-backed messages/stream is agent-scoped only
	// (/api/v1/agents/{id}/messages/stream), matching handleAgentByID.

	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	// --- Keys action: ExecuteAgentKeys (task 2.2, contract §3.1) ---
	// This is the sole authoritative operation for the keys action on this
	// route (see execute_agent_keys.go for the full flow): bounded strict
	// body decode, one minted operation ID, the agent-credential
	// cross-project refusal decided before any agent-target lookup
	// (invariant 4, AK-21c), target resolution via the same canonical
	// resolveProjectAgent the logs/cloud-logs/message-logs branches above
	// use, authorizeAgentKeys, admission and one typed dispatch. It writes
	// its own response for every outcome and never falls through to the
	// generic switch below.
	//
	// No separate nil-identity guard: authorizeAgentKeys already fails
	// closed (keys_denied) on a nil identity, and the shared auth
	// middleware answers an unauthenticated request with 401 before this
	// handler ever runs -- an extra guard here would either be dead code
	// or, placed after resolution, let an (unreachable) unauthenticated
	// caller learn whether the agent exists before being refused.
	if action == api.AgentActionKeys {
		s.handleAgentActionKeysProjectScoped(w, r, projectID, agentID)
		return
	}

	// Resolve agent ID
	agent, err := s.store.GetAgentBySlug(ctx, projectID, agentID)
	if err != nil {
		if err == store.ErrNotFound {
			agent, err = s.store.GetAgent(ctx, agentID)
			// For the message action, a caller who cannot read the target
			// agent's project gets exactly the unknown-agent answer for a
			// soft-deleted target; a reader keeps the answer it gets today.
			// canReadProject fails closed: a lookup fault counts as no read.
			if err == nil && (action == api.AgentActionMessage || action == api.AgentActionInterrupt) && (agent == nil ||
				(!agent.DeletedAt.IsZero() && !s.canReadProject(ctx, GetIdentityFromContext(ctx), agent.ProjectID))) {
				err = store.ErrNotFound
			}
			if (errors.Is(err, store.ErrNotFound) || (err == nil && agent.ProjectID != projectID)) && isVisitorIdentity(GetIdentityFromContext(ctx)) {
				// A visitor gets the one refusal for an unknown agent too
				// (admitVisitorSubRoute already refused it before here).
				writeVisitorRefusal(w)
				return
			}
			if err != nil {
				writeError(w, http.StatusNotFound, ErrCodeAgentNotFound,
					fmt.Sprintf("Agent %q not found in project", agentID),
					map[string]interface{}{"agent_slug": agentID, "project_id": projectID})
				return
			}
			if agent.ProjectID != projectID {
				writeError(w, http.StatusNotFound, ErrCodeAgentNotFound,
					fmt.Sprintf("Agent %q not found in project", agentID),
					map[string]interface{}{"agent_slug": agentID, "project_id": projectID})
				return
			}
		} else {
			writeErrorFromErr(w, err, "")
			return
		}
	}

	// set_message_mode action: own permission model (D7).
	if action == api.AgentActionSetMessageMode {
		s.handleSetMessageMode(w, r, agent.ID)
		return
	}

	// reincarnate action: own permission model (design §3.8, decision D2).
	// A self-reincarnation is allowed for any role with no scope check, which
	// the generic lifecycle-authz block below does not support.
	if action == api.AgentActionReincarnate {
		s.handleReincarnateAgent(w, r, agent.ID)
		return
	}

	// Message action: route through authorizeAgentMessage (D1/D8).
	if action == api.AgentActionMessage {
		identity := GetIdentityFromContext(r.Context())
		if identity == nil {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"This action requires user or agent authentication", nil)
			return
		}
		if !admitDelegatedAgentHandler(w, r, opAgentActionMessage, agent) {
			return
		}
		// Raw keystroke delivery through /message has been removed; see
		// the matching tombstone on the top-level route.
		if s.rejectRetiredRawMessageBody(w, r, rawIngressProjectAgentMessage,
			agentKeysAuditTarget{AgentID: agent.ID, ProjectID: agent.ProjectID},
			rawInputRemovedProjectReplacement, rawTombstonePreAuthMaxBodyBytes, "structured_message") {
			return
		}

		isSystemPlane := false
		allowed, reason, decision := s.authorizeAgentMessage(r.Context(), identity, agent, isSystemPlane)
		messaging.RecordStep(r.Context(), "message_authorized")
		if !allowed && isVisitorIdentity(identity) {
			// A visitor's refusal names no reason or message mode.
			writeVisitorRefusal(w)
			return
		}
		if !allowed {
			// Use typed denial code from the decision (agent path) or
			// fall back to generic forbidden code (user path).
			denialCode := ErrCodeForbidden
			if decision != nil && decision.Code != "" {
				denialCode = string(decision.Code)
			}
			slog.Warn("message authorization denied",
				"sender_type", identity.Type(),
				"sender_id", identity.ID(),
				"target_agent", agent.ID,
				"reason", reason,
			)
			writeError(w, http.StatusForbidden, denialCode,
				"Message delivery denied", nil)
			return
		}
		// Skip lifecycle authorization for messages — dispatch directly.
		s.handleAgentMessage(w, r, agent.ID)
		return
	}

	// Interrupt action: authorizeAgentMessage parity, excluding visitors and delegated agents.
	if action == api.AgentActionInterrupt {
		identity := GetIdentityFromContext(r.Context())
		if identity == nil {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"This action requires user or agent authentication", nil)
			return
		}
		if isVisitorIdentity(identity) {
			writeVisitorRefusal(w)
			return
		}
		if isDelegatedAgentIdentity(identity) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"Delegated agent credentials cannot interrupt agents", nil)
			return
		}
		allowed, reason, decision := s.authorizeAgentMessage(r.Context(), identity, agent, false)
		if !allowed {
			denialCode := ErrCodeForbidden
			if decision != nil && decision.Code != "" {
				denialCode = string(decision.Code)
			}
			slog.Warn("interrupt authorization denied",
				"sender_type", identity.Type(),
				"sender_id", identity.ID(),
				"target_agent", agent.ID,
				"reason", reason,
			)
			writeError(w, http.StatusForbidden, denialCode,
				"Message delivery denied", nil)
			return
		}
		senderClass := chatSenderHuman
		if _, ok := identity.(AgentIdentity); ok {
			senderClass = chatSenderAgent
		}
		if !s.allowChatSend(w, identity.ID(), senderClass) {
			return
		}
		agentinterrupt.Handle(w, r, agent, agentInterruptDeps(s))
		return
	}

	// For interactive actions, enforce lifecycle authorization for every caller
	// kind: users via policy, agents via ScopeAgentLifecycle within their own
	// project, everything else denied. authorizeAgentLifecycle logs the denial.
	switch action {
	case api.AgentActionStart, api.AgentActionStop, api.AgentActionSuspend, api.AgentActionRestart, api.AgentActionSnapshotTag, api.AgentActionRevert, api.AgentActionExec, api.AgentActionResetAuth, api.AgentActionEnv, api.AgentActionRestore:
		if !s.authorizeAgentLifecycle(w, r, agent, agentActionPermission(action)) {
			return
		}
	}

	switch action {
	case api.AgentActionStatus:
		s.updateAgentStatus(w, r, agent.ID)
	case api.AgentActionStart, api.AgentActionStop, api.AgentActionSuspend, api.AgentActionRestart:
		s.handleAgentLifecycle(w, r, agent.ID, action)
	case api.AgentActionSnapshotTag:
		s.handleAgentSnapshotTag(w, r, agent.ID)
	case api.AgentActionRevert:
		s.handleAgentRevert(w, r, agent.ID)
	case api.AgentActionExec:
		s.handleAgentExec(w, r, agent.ID)
	case api.AgentActionEnv:
		s.submitAgentEnv(w, r, projectID, agentID)
	case api.AgentActionRestore:
		s.restoreAgent(w, r, agent.ID)
	case api.AgentActionOutboundMessage:
		s.handleAgentOutboundMessage(w, r, agent.ID)
	case api.AgentActionResetAuth:
		s.handleAgentResetAuth(w, r, agent.ID)
	default:
		NotFound(w, "Action")
	}
}

// resolveProjectID extracts the UUID from a project ID that may be in {uuid}__{slug} format
func resolveProjectID(projectIDRaw string) string {
	id, _, ok := api.ParseProjectID(projectIDRaw)
	if ok {
		return id
	}
	// Not in hosted format - return as-is (may be just a UUID or slug)
	return projectIDRaw
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request, id string) {
	if !checkAgentReadScope(w, r) {
		return
	}

	ctx := r.Context()
	project, err := s.resolveProjectByIDOrSlug(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// An agent delegated credential is served only on the route routeGuard
	// admitted for project.read, for the project in its path
	// (.design/agent-delegation.md §11.1).
	if !admitDelegatedProjectHandler(w, r, opProjectRead, project) {
		return
	}

	// SECURITY-GATE: CheckAccess — verify read access to individual project
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		NotFound(w, "Project")
		return
	}
	if decision := s.authzService.CheckAccess(ctx, identity, projectResource(project), ActionRead); !decision.Allowed {
		NotFound(w, "Project")
		return
	}

	// Ensure associated groups exist (backfill for projects created before
	// group support was added). These calls are idempotent, and must remain
	// after the SECURITY-GATE CheckAccess check above so denied callers never
	// trigger store writes (ptone/scion#1393).
	s.createProjectGroup(ctx, project)
	s.createProjectMembersGroup(ctx, project)

	// Enrich owner display name
	if project.OwnerID != "" {
		if user, err := s.store.GetUser(ctx, project.OwnerID); err == nil {
			if user.DisplayName != "" {
				project.OwnerName = user.DisplayName
			} else {
				project.OwnerName = user.Email
			}
		}
	}

	resp := ProjectWithCapabilities{Project: *project, CloudLogging: s.logQueryService != nil}
	if identity := GetIdentityFromContext(ctx); identity != nil {
		resp.Cap = s.authzService.ComputeCapabilities(ctx, identity, projectResource(project))
		if user, ok := identity.(UserIdentity); ok && resp.Cap != nil {
			resp.Cap.CanLeave, resp.Cap.LeaveBlockedReason = s.projectLeaveCapabilities(ctx, user.ID(), project.ID)
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) updateProject(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	project, err := s.store.GetProject(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	if !s.authorize(w, r, projectResource(project), ActionUpdate) {
		return
	}

	var updates struct {
		Name                   string             `json:"name,omitempty"`
		Slug                   string             `json:"slug,omitempty"`
		Labels                 map[string]*string `json:"labels,omitempty"`
		Annotations            json.RawMessage    `json:"annotations,omitempty"`
		DefaultRuntimeBrokerID string             `json:"defaultRuntimeBrokerId,omitempty"`
		SharedDirs             json.RawMessage    `json:"sharedDirs,omitempty"`
		SharedDirsSnake        json.RawMessage    `json:"shared_dirs,omitempty"`
	}

	if err := readJSON(r, &updates); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	if len(updates.SharedDirs) > 0 || len(updates.SharedDirsSnake) > 0 {
		field := "sharedDirs"
		if len(updates.SharedDirs) == 0 {
			field = "shared_dirs"
		}
		ValidationError(w,
			"sharedDirs cannot be modified via project PATCH; use POST /api/v1/projects/{id}/shared-dirs or DELETE /api/v1/projects/{id}/shared-dirs/{name}",
			map[string]interface{}{"field": field})
		return
	}

	// Project PATCH does not currently apply annotations; this guard is defense in depth and must stay in place if it ever does.
	if len(updates.Annotations) > 0 {
		var patchedAnnotations map[string]string
		if err := json.Unmarshal(updates.Annotations, &patchedAnnotations); err != nil {
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
		if changesGitHubTriggerAnnotations(project.Annotations, patchedAnnotations) {
			writeError(w, http.StatusConflict, ErrCodeProtectedAnnotation,
				"project annotations under scion.dev/github-triggers. are managed via /trigger-sources/github and cannot be modified by project PATCH", nil)
			return
		}
		if changesBundleProvenanceAnnotations(project.Annotations, patchedAnnotations) {
			writeError(w, http.StatusConflict, ErrCodeProtectedAnnotation,
				"project annotations under scion.io/bundle- are server-managed import provenance and cannot be modified by project PATCH", nil)
			return
		}
	}

	// A default runtime broker must already be associated with the project
	// (a provider); associating one goes through the provider endpoints,
	// which require the broker owner's consent. Keeping the current default
	// needs no check.
	if updates.DefaultRuntimeBrokerID != "" && updates.DefaultRuntimeBrokerID != project.DefaultRuntimeBrokerID {
		if _, err := s.store.GetProjectProvider(ctx, project.ID, updates.DefaultRuntimeBrokerID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				ValidationError(w, "broker must be a provider of this project; provide it first", map[string]interface{}{
					"field":                  "defaultRuntimeBrokerId",
					"defaultRuntimeBrokerId": updates.DefaultRuntimeBrokerID,
				})
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
	}

	if updates.Slug != "" && updates.Slug != project.Slug {
		if isReservedProjectSlug(updates.Slug) {
			ValidationError(w, reservedProjectSlugMessage, map[string]interface{}{"field": "slug"})
			return
		}
		if !requireProjectSlugFormat(w, updates.Slug) {
			return
		}
	}

	var (
		updatedProject  *store.Project
		oldSlug         string
		slugConflict    string
		labelValErr     *projectLabelValidationError
		cloneHostRefErr error
	)

	txErr := s.store.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockProjectForMembership(ctx, project.ID); err != nil {
			return err
		}
		latest, err := tx.GetProject(ctx, project.ID)
		if err != nil {
			return err
		}
		oldSlug = latest.Slug

		if updates.Name != "" {
			latest.Name = updates.Name
		}
		if updates.Slug != "" && updates.Slug != oldSlug {
			existing, err := tx.GetProjectBySlug(ctx, updates.Slug)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err == nil && existing.ID != latest.ID {
				slugConflict = updates.Slug
				return errProjectPatchAborted
			}
			latest.Slug = updates.Slug
		}
		if updates.Labels != nil {
			merged, vErr := mergeProjectPatchLabels(latest.Labels, updates.Labels, latest.GitRemote)
			if vErr != nil {
				labelValErr = vErr
				return errProjectPatchAborted
			}
			if len(s.config.AllowedCloneHosts) > 0 {
				if _, present := updates.Labels[store.LabelCloneURL]; present {
					if err := checkHubProjectRemoteAndCloneURL(merged[store.LabelCloneURL], latest.GitRemote, s.config.AllowedCloneHosts); err != nil {
						cloneHostRefErr = err
						return errProjectPatchAborted
					}
				}
			}
			latest.Labels = merged
		}
		if updates.DefaultRuntimeBrokerID != "" {
			latest.DefaultRuntimeBrokerID = updates.DefaultRuntimeBrokerID
		}

		if err := tx.UpdateProject(ctx, latest); err != nil {
			return err
		}
		updatedProject = latest
		return nil
	})
	if errors.Is(txErr, errProjectPatchAborted) {
		if slugConflict != "" {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				fmt.Sprintf("A project with slug %q already exists", slugConflict), nil)
			return
		}
		if labelValErr != nil {
			ValidationError(w, labelValErr.message, labelValErr.details)
			return
		}
		if cloneHostRefErr != nil {
			if !writeSharedCloneSourceRefused(w, cloneHostRefErr) {
				InternalError(w)
			}
			return
		}
	}
	if txErr != nil {
		writeErrorFromErr(w, txErr, "")
		return
	}
	project = updatedProject
	s.invalidateGitHubAssociation(project.ID)

	// If the slug changed, update associated group slugs and filesystem paths.
	if project.Slug != oldSlug {
		s.migrateProjectSlug(ctx, project, oldSlug)
	}

	s.events.PublishProjectUpdated(ctx, project)

	writeJSON(w, http.StatusOK, project)
}

// isRenamableProjectAgentsGroup reports whether group, found at the
// project's old agents slug, is this project's system agents group and may be
// re-slugged on rename: matching ProjectID and the agents GroupType. The
// marker is deliberately not required. Only the system writes project_agents
// groups with a ProjectID (POST /groups rejects that type and no group API
// sets ProjectID or GroupType), so ProjectID + GroupType already identify the
// genuine group. Requiring the marker stranded an unmarked genuine group (for
// example after a PATCH replaced its annotations) at the old slug, and the
// next createProjectGroup then created a second project_agents group for the
// project, breaking every GroupType+ProjectID .Only() lookup.
func isRenamableProjectAgentsGroup(group *store.Group, projectID string) bool {
	return group != nil &&
		group.ProjectID == projectID &&
		group.GroupType == store.GroupTypeProjectAgents
}

// isRenamableProjectMembersGroup reports whether group, found at the
// project's old members slug, is this project's members group and may be
// re-slugged on rename. Unlike isSystemProjectMembersGroup it also accepts
// the legacy marker key: a rename is not an adoption decision, and skipping
// a legacy-marked group (e.g. if the startup marker migration has not run
// yet) would strand it at the old slug and let createProjectMembersGroup
// create a duplicate at the new one.
func isRenamableProjectMembersGroup(group *store.Group, projectID string) bool {
	return group != nil &&
		group.ProjectID == projectID &&
		hasProjectMembersGroupMarker(group)
}

// migrateProjectSlug updates group slugs and filesystem paths after a project slug change.
// This is best-effort: failures are logged but don't roll back the rename.
func (s *Server) migrateProjectSlug(ctx context.Context, project *store.Project, oldSlug string) {
	newSlug := project.Slug

	// Migrate the project agents group slug.
	oldAgentsSlug := "project:" + oldSlug + ":agents"
	newAgentsSlug := "project:" + newSlug + ":agents"
	// The group is found by slug, so check it is this project's system
	// agents group before re-slugging it (ptone/scion#2683).
	if group, err := s.store.GetGroupBySlug(ctx, oldAgentsSlug); err == nil && group != nil {
		if !isRenamableProjectAgentsGroup(group, project.ID) {
			s.projectsLogger().Warn("skipping project agents group slug migration: group at old slug is not this project's system agents group",
				"project_id", project.ID, "old_slug", oldAgentsSlug, "group_id", group.ID,
				"group_project_id", group.ProjectID, "group_type", group.GroupType)
		} else {
			group.Slug = newAgentsSlug
			group.Name = project.Name + " Agents"
			if err := s.store.UpdateGroup(ctx, group); err != nil {
				s.projectsLogger().Warn("failed to migrate project agents group slug",
					"project_id", project.ID, "old_slug", oldAgentsSlug, "new_slug", newAgentsSlug, "error", err)
			}
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		s.projectsLogger().Warn("failed to retrieve project agents group for migration",
			"project_id", project.ID, "old_slug", oldAgentsSlug, "error", err)
	}

	// Migrate the project members group slug.
	oldMembersSlug := "project:" + oldSlug + ":members"
	newMembersSlug := "project:" + newSlug + ":members"
	// The group is found by slug, so check it is this project's system
	// members group before re-slugging it (ptone/scion#2683).
	if group, err := s.store.GetGroupBySlug(ctx, oldMembersSlug); err == nil && group != nil {
		if !isRenamableProjectMembersGroup(group, project.ID) {
			s.projectsLogger().Warn("skipping project members group slug migration: group at old slug is not this project's system members group",
				"project_id", project.ID, "old_slug", oldMembersSlug, "group_id", group.ID,
				"group_project_id", group.ProjectID)
		} else {
			group.Slug = newMembersSlug
			group.Name = project.Name + " Members"
			if err := s.store.UpdateGroup(ctx, group); err != nil {
				s.projectsLogger().Warn("failed to migrate project members group slug",
					"project_id", project.ID, "old_slug", oldMembersSlug, "new_slug", newMembersSlug, "error", err)
			}
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		s.projectsLogger().Warn("failed to retrieve project members group for migration",
			"project_id", project.ID, "old_slug", oldMembersSlug, "error", err)
	}

	// CO1: Legacy policy migration removed. Policies are no longer the
	// source of authority; project-scoped RoleBindings are scope-keyed by
	// project ID (not slug), so no rename is needed.

	// On a shared backend the project tree is keyed by project ID and
	// nothing moves; only the project-slug file of its project
	// configuration is updated, when that directory exists (best-effort).
	if s.workspaceBackendShared() {
		s.updateSharedProjectSlugFile(project, newSlug)
	}

	// Migrate the hub-managed project workspace directory (best-effort).
	// Only the local workspace backend keys it by slug
	// (~/.scion/projects/<slug>). Derive newPath from oldPath's parent so
	// the renamed workspace stays alongside the original.
	if !s.workspaceBackendShared() {
		if oldPath, err := localProjectPath(oldSlug); err == nil {
			if _, statErr := os.Stat(oldPath); statErr == nil {
				newPath := filepath.Join(filepath.Dir(oldPath), newSlug)
				if _, statErr := os.Stat(newPath); os.IsNotExist(statErr) {
					if err := os.Rename(oldPath, newPath); err != nil {
						s.projectsLogger().Warn("failed to rename project workspace directory",
							"project_id", project.ID, "old_path", oldPath, "new_path", newPath, "error", err)
					}
				}
			}
		} else {
			s.projectsLogger().Warn("could not resolve project workspace directory; skipping rename, the directory may keep the old slug",
				"project_id", project.ID, "slug", oldSlug, "new_slug", newSlug, "error", err)
		}
	}

	// Migrate the project config directory (~/.scion/project-configs/<slug>__<short-uuid>/).
	oldMarker := &config.ProjectMarker{
		ProjectID:   project.ID,
		ProjectSlug: oldSlug,
	}
	newMarker := &config.ProjectMarker{
		ProjectID:   project.ID,
		ProjectSlug: newSlug,
	}
	if oldConfigPath, err := oldMarker.ExternalProjectPath(); err == nil {
		if newConfigPath, err := newMarker.ExternalProjectPath(); err == nil {
			oldConfigDir := filepath.Dir(oldConfigPath)
			newConfigDir := filepath.Dir(newConfigPath)
			if _, statErr := os.Stat(oldConfigDir); statErr == nil {
				if _, statErr := os.Stat(newConfigDir); os.IsNotExist(statErr) {
					var mkErr error
					if handled, err := config.EnsurePrivateStateDir(filepath.Dir(newConfigDir), 0o755); handled {
						mkErr = err
					} else {
						mkErr = os.MkdirAll(filepath.Dir(newConfigDir), 0755)
					}
					if mkErr == nil {
						if err := os.Rename(oldConfigDir, newConfigDir); err != nil {
							s.projectsLogger().Warn("failed to rename project config directory",
								"project_id", project.ID, "old_path", oldConfigDir, "new_path", newConfigDir, "error", err)
						}
					}
				}
			}
		}
	}

	// Migrate the broker-private workspace record (~/.scion/broker-workspaces/<slug>)
	// on the local backend when it belongs to this project.
	if !s.workspaceBackendShared() {
		if oldRec, err := config.BrokerWorkspaceRecordPath(oldSlug); err == nil {
			if recorded, readErr := config.ReadWorkspaceRecord(oldRec); readErr == nil && strings.TrimSpace(recorded) == project.ID {
				if newRec, err := config.BrokerWorkspaceRecordPath(newSlug); err == nil {
					if _, statErr := os.Stat(newRec); os.IsNotExist(statErr) {
						if err := os.Rename(oldRec, newRec); err != nil {
							s.projectsLogger().Warn("failed to rename broker workspace record",
								"project_id", project.ID, "old_slug", oldSlug, "new_slug", newSlug, "error", err)
						}
					}
				}
			}
		}
	}
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	// Resolve the authenticated actor — only user principals admitted.
	identity := GetIdentityFromContext(ctx)
	userIdentity, ok := identity.(UserIdentity)
	if !ok || userIdentity == nil {
		Forbidden(w)
		return
	}

	// RS3 R1: Pre-enumerate read-only effect inputs BEFORE authorization.
	// No destructive effects are emitted here — only data is gathered.
	// This ensures the handler has the information it needs to execute
	// effects post-authorization, after the service's transactional cascade
	// has already deleted the DB records.
	effectInputs := s.preEnumerateDeletionEffects(ctx, id)

	// RS3: Delegate to the bounded deletion service for complete
	// authorization composition (base permission, governance, actor status,
	// credential ceiling, TOCTOU re-check), transactional cascades, and
	// atomic audit. NO external effects are emitted before this call.
	if s.deletionService == nil {
		http.Error(w, "deletion service not configured", http.StatusInternalServerError)
		return
	}
	// force=true deletes the project even while agents remain whose
	// runtime deletion is not confirmed (ptone/scion#4811).
	req := ProjectDeleteRequest{
		ProjectID: id,
		Actor:     userIdentity,
		Force:     r.URL.Query().Get("force") == "true",
	}
	effectInputs.forced = req.Force
	result, decision := s.deletionService.Delete(ctx, req)
	if decision != nil {
		writeError(w, decision.HTTPStatus, decision.DenialCode, decision.Reason, decision.Details)
		return
	}

	// RS3: Post-authorization, post-commit external effects.
	// All effects are best-effort (fire_and_forget, log_and_continue).
	// Authorization is complete — the service has committed the deletion.
	deletedProject := result.Project
	s.invalidateGitHubAssociation(id)
	// Release the held values of the project's deleted pending secrets.
	s.dropPendingValues(ctx, result.PendingSecretValueRefs)
	// Best-effort external backend cleanup of deleted agents' agent-scoped
	// secrets (DB rows were deleted in the project deletion transaction).
	for agentID, keys := range result.AgentSecretKeys {
		s.removeAgentScopedSecrets(ctx, agentID, keys)
	}
	// Best-effort external backend cleanup of deleted project-scoped secrets
	// (including internal secrets such as SCION_GIT_SSH_KEY).
	s.removeProjectScopedSecrets(ctx, id, result.ProjectSecretKeys)
	kept := s.executePostDeletionEffects(ctx, id, deletedProject, effectInputs)

	// The Hub is the only remover of the project's tree on shared project
	// storage: when it cannot see that storage the tree is kept, and when a
	// Runtime Broker declines directory cleanup with 409 its local project
	// directory is kept too (ptone/scion#4474). Report kept storage (200 with
	// fixed, path-free items) instead of an unqualified 204.
	kept = append(kept, s.projectDeleteStorageKept(ctx, id)...)
	if len(kept) > 0 {
		writeJSON(w, http.StatusOK, projectDeleteResult{StorageKept: kept})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// RS3 external effect helpers
// ---------------------------------------------------------------------------

// deletionEffectInputs holds read-only data pre-enumerated before
// authorization for post-deletion external effects.
type deletionEffectInputs struct {
	agents    []store.Agent
	templates []store.Template
	harnesses []store.HarnessConfig
	providers []store.ProjectProvider
	project   *store.Project // may be nil if not found
	// forced is set for a forced delete (ProjectDeleteRequest.Force).
	forced bool
}

// preEnumerateDeletionEffects gathers read-only data needed for post-deletion
// external effects. This is called BEFORE authorization — no destructive
// effects are emitted. All reads are best-effort: failures result in empty
// data, which means the corresponding post-deletion effect is skipped.
func (s *Server) preEnumerateDeletionEffects(ctx context.Context, projectID string) deletionEffectInputs {
	var inputs deletionEffectInputs

	// Read project record for broker cleanup decisions.
	if p, err := s.store.GetProject(ctx, projectID); err == nil {
		inputs.project = p
	}

	// Enumerate all agents (including soft-deleted rows so purge-held and
	// retained-file agents on full-capture projects get capture-gap audit and
	// harvest records, P6.2 H3a). Paginate through all pages so a large number
	// of soft-deleted rows cannot crowd live agents out of the first page (O2).
	var cursor string
	for {
		result, err := s.store.ListAgents(ctx, store.AgentFilter{ProjectID: projectID, IncludeDeleted: true}, store.ListOptions{
			Limit:          1000,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			break
		}
		inputs.agents = append(inputs.agents, result.Items...)
		if result.NextCursor == "" || result.NextCursor == cursor || len(result.Items) == 0 {
			break
		}
		cursor = result.NextCursor
	}

	// Enumerate templates for storage file cleanup.
	if result, err := s.store.ListTemplates(ctx, store.TemplateFilter{
		Scope: store.ScopeProject, ScopeID: projectID,
	}, store.ListOptions{Limit: 1000}); err == nil {
		inputs.templates = result.Items
	}

	// Enumerate harness configs for storage file cleanup.
	if result, err := s.store.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
		Scope: store.ScopeProject, ScopeID: projectID,
	}, store.ListOptions{Limit: 1000}); err == nil {
		inputs.harnesses = result.Items
	}

	// Enumerate project providers for broker directory cleanup.
	if providers, err := s.store.GetProjectProviders(ctx, projectID); err == nil {
		inputs.providers = providers
	}

	return inputs
}

// executePostDeletionEffects runs all external effects after the deletion
// service has committed. All effects are best-effort: fire_and_forget
// delivery with log_and_continue on failure. It returns any fixed storageKept
// items reported synchronously by provider Runtime Brokers (ptone/scion#4474).
func (s *Server) executePostDeletionEffects(ctx context.Context, projectID string, project *store.Project, inputs deletionEffectInputs) []storageKeptItem {
	// Effect 0: GCP SA warnings (log-only, post-auth to avoid leaking
	// target-specific info for denied requests).
	s.warnManagedGCPServiceAccounts(ctx, projectID)

	// Effect 1: Record privileged capture-gap audits for full-capture projects
	// (Tokenomics P6.2 O1) and dispatch agent deletions to runtime brokers.
	s.recordProjectDeleteTrajectoryGaps(ctx, project, inputs.agents)
	s.dispatchAgentDeletions(ctx, inputs.agents)

	// Effect 2: Delete template storage files (GCS/local).
	s.deleteStorageFiles(ctx, projectID, inputs.templates, inputs.harnesses)

	// Effect 4 (runs before Effect 3, so slow broker calls cannot affect
	// it): Release quota reservation.
	if s.quotaService != nil {
		s.quotaService.Release(ctx, "max_projects_per_user", projectID)
	}

	// Effect 3: Notify provider brokers to clean up their local project
	// directories and project-configs entries and to release the project's
	// per-dir shared-dir claims. Each provider is filtered by
	// brokerUsesSlugProjectDir.
	var kept []storageKeptItem
	if s.cleanupBrokerProjectDirectoriesFromInputs(ctx, project, inputs.providers) {
		kept = append(kept, storageKeptItem{
			Code:    projectDeleteBrokerDirKeptCode,
			Message: projectDeleteBrokerDirKeptMessage,
		})
	}

	// Effect 5: Filesystem cleanup (hub-managed projects). On the local
	// workspace backend the hub-managed workspace is ~/.scion/projects/<slug>
	// (and the embedded broker's directory is that same one), removed here
	// as before. On a shared backend the hub's and the embedded broker's
	// ~/.scion/projects/<slug> is a legacy slug-keyed tree, removed by the
	// storage cleanup below only when its identity markers name this
	// project, never on its name alone.
	if !s.workspaceBackendShared() {
		if (project.GitRemote == "" || project.IsSharedWorkspace()) && project.Slug != "" {
			projectPath := s.removeHubManagedProjectDir(projectID, project.Slug)
			s.removeEmbeddedBrokerProjectDir(project.Slug, projectPath)
		} else if project.Slug != "" && s.embeddedBrokerUsesSlugProjectDir(project, inputs.providers) {
			// A git project the embedded broker served without a linked path
			// lives at ~/.scion/projects/<slug> on it (ptone/scion#2569).
			s.removeEmbeddedBrokerProjectDir(project.Slug, "")
		}
	}
	// Remove the project's storage the hub is the one deleter of, in the
	// background: its tree on the shared project storage (from the hub's
	// own mount, whatever provider rows exist), the legacy slug-keyed trees
	// whose markers name it, and its object-storage prefix.
	// A forced delete that found agent records may leave agents running on
	// their brokers: their project tree is not removed now but after a
	// grace (forcedDeleteGrace), by the maintenance pass.
	var deferUntil time.Time
	hasLiveAgents := false
	for i := range inputs.agents {
		if inputs.agents[i].DeletedAt.IsZero() {
			hasLiveAgents = true
			break
		}
	}
	if inputs.forced && hasLiveAgents {
		deferUntil = time.Now().Add(s.forcedDeleteGrace())
	}
	s.startProjectStorageCleanup(project, deferUntil)

	// Effect 7: Clean up external project config directory.
	if project.Slug != "" && project.ID != "" {
		marker := &config.ProjectMarker{
			ProjectID:   project.ID,
			ProjectSlug: project.Slug,
		}
		if configPath, err := marker.ExternalProjectPath(); err == nil {
			projectConfigDir := filepath.Dir(configPath)
			_, statErr := os.Lstat(projectConfigDir)
			err := config.RemoveProjectConfig(projectConfigDir)
			if err != nil && !os.IsNotExist(err) {
				s.projectsLogger().Warn("failed to remove project config directory",
					"project_id", projectID, "error_class", fsErrorClass(err))
			} else {
				err = nil
			}
			d := projectfs.Deletion{Tree: projectfs.TreeProjectConfig, Path: projectConfigDir, Outcome: projectfs.OutcomeDeleted}
			switch {
			case err != nil:
				d.Outcome, d.Err = projectfs.OutcomeFailed, err
			case os.IsNotExist(statErr):
				d.Outcome = projectfs.OutcomeAbsent
			}
			s.auditStorage(ctx, s.projectsLogger(), projectID, "", []projectfs.Deletion{d})
		}
	}

	// Effect 7b: Remove the starred messages and emoji reactions stored under
	// the project (its threads and the DMs with its agents). Best effort: the
	// read checks already hide them, star upkeep purges any stars left behind,
	// and chat retention purges deleted-conversation rows when enabled.
	s.deleteMessageStarsOfProject(ctx, projectID)
	s.deleteMessageReactionsOfProject(ctx, projectID)

	// Effect 8: Publish project-deleted event.
	s.events.PublishProjectDeleted(ctx, projectID)
	return kept
}

// removeHubManagedProjectDir removes the hub-managed workspace directory of a
// deleted project on the local workspace backend, ~/.scion/projects/<slug>,
// only when it is a direct child of that projects root. On a shared backend
// it removes nothing (the project tree is keyed by project ID and removed by
// startProjectStorageCleanup). When the slug fails the slug rule or the
// path cannot be resolved, nothing is removed and a warning is logged.
//
// It returns the local path it was asked to remove, or "" when nothing was
// considered.
func (s *Server) removeHubManagedProjectDir(projectID, slug string) string {
	if s.workspaceBackendShared() {
		return ""
	}
	if err := validateProjectSlug(slug); err != nil {
		s.projectsLogger().Warn("hub-managed project directory not removed: it is not a direct child of a projects root",
			"project_id", projectID, "error", err)
		return ""
	}
	projectPath, err := localProjectPath(slug)
	if err != nil {
		s.projectsLogger().Warn("could not resolve hub-managed project directory; skipping removal, the directory may be left behind",
			"project_id", projectID)
		return ""
	}
	s.removeProjectDirUnderProjectsRoot(projectID, projectPath)
	if recordPath, err := config.BrokerWorkspaceRecordPath(slug); err == nil {
		if recorded, readErr := config.ReadWorkspaceRecord(recordPath); readErr == nil && strings.TrimSpace(recorded) == projectID {
			_ = os.Remove(recordPath)
		}
	}
	return projectPath
}

// removeProjectDirUnderProjectsRoot removes projectPath only when it is a
// direct child of the local projects root (~/.scion/projects). Any other
// path is left in place and a warning is logged; no other path is tried
// instead.
func (s *Server) removeProjectDirUnderProjectsRoot(projectID, projectPath string) {
	var roots []string
	if globalDir, err := config.GetGlobalDir(); err == nil {
		roots = append(roots, filepath.Join(globalDir, "projects"))
	}
	if !isDirectChildOfAny(projectPath, roots) {
		s.projectsLogger().Warn("hub-managed project directory not removed: it is not a direct child of a projects root",
			"project_id", projectID)
		return
	}
	globalDir := filepath.Dir(filepath.Dir(projectPath))
	projectsDir, err := scionfs.OpenBelow(globalDir, "projects", scionfs.Options{
		Policy: scionfs.PolicyBrokerDelete,
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		s.projectsLogger().Warn("failed to open hub-managed projects root for removal",
			"project_id", projectID, "error_class", fsErrorClass(err))
		return
	}
	defer func() { _ = projectsDir.Close() }()
	if err := projectsDir.RemoveAll(filepath.Base(projectPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.projectsLogger().Warn("failed to remove hub-managed project directory",
			"project_id", projectID, "error_class", fsErrorClass(err))
	}
}

// isDirectChildOfAny reports whether target, once cleaned, is a direct child
// of one of roots: its parent is the cleaned root and it is not the root
// itself. Only absolute paths qualify: a target that is not absolute never
// matches, and a root that is empty or not absolute is never matched against.
func isDirectChildOfAny(target string, roots []string) bool {
	if !filepath.IsAbs(target) {
		return false
	}
	cleaned := filepath.Clean(target)
	for _, root := range roots {
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		cleanedRoot := filepath.Clean(root)
		if cleaned != cleanedRoot && filepath.Dir(cleaned) == cleanedRoot {
			return true
		}
	}
	return false
}

// removeEmbeddedBrokerProjectDir removes the co-located broker's local
// project directory, ~/.scion/projects/<slug>, after a project is deleted.
//
// The embedded broker shares this process's filesystem and materializes
// hub-native projects at that path whatever workspace storage backend the hub
// uses, and the broker cleanup step leaves this directory to the hub. With the
// default local backend the hub-managed path is that same directory, so it has
// already been removed (removedPath) and nothing more is done. With a
// configured backend the hub-managed path may be on the backend mount, and
// this removes the local directory as well. Only a single direct child of the
// projects root is removed. An absent directory is not an error.
func (s *Server) removeEmbeddedBrokerProjectDir(slug, removedPath string) {
	if !s.hasEmbeddedBroker() {
		return
	}
	if err := validateProjectSlug(slug); err != nil {
		return
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return
	}
	projectsRoot := filepath.Join(globalDir, "projects")
	localPath := filepath.Join(projectsRoot, slug)
	if filepath.Dir(localPath) != projectsRoot {
		return
	}
	// An empty removedPath means no hub-managed path was removed, so the
	// local directory is still to be removed.
	if removedPath != "" && localPath == filepath.Clean(removedPath) {
		return
	}
	projectsDir, err := scionfs.OpenBelow(globalDir, "projects", scionfs.Options{
		Policy: scionfs.PolicyBrokerDelete,
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		s.projectsLogger().Warn("embedded broker project directory removal did not complete")
		return
	}
	defer func() { _ = projectsDir.Close() }()
	if err := projectsDir.RemoveAll(slug); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.projectsLogger().Warn("embedded broker project directory removal did not complete")
	}
}

// recordProjectDeleteTrajectoryGaps records a privileged MutationAudit row and
// a terminal trajectory_harvests capture_gap row (trigger=force_delete,
// outcome=forced) for each agent when a full-capture project is deleted (or
// for any agent already held awaiting capture harvest), including soft-deleted
// purge-held and retained-file agents, before broker deletes are dispatched
// (Tokenomics P6.2 O1/H3a).
func (s *Server) recordProjectDeleteTrajectoryGaps(ctx context.Context, project *store.Project, agents []store.Agent) {
	fullCapture := s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) &&
		s.effectiveTrajectoryCapturePolicy(ctx, project) == telemetrycontract.TrajectoryCapturePolicyFull
	for i := range agents {
		agent := &agents[i]
		record := false
		if agent.DeletedAt.IsZero() {
			record = fullCapture || agent.IsUnderCaptureHold()
		} else {
			record = agent.IsUnderCaptureHold() || (fullCapture && agent.RuntimeBrokerID != "" && agent.RunID != "")
		}
		if record {
			if err := s.recordTrajectoryForceDeleteAuditAndGap(ctx, agent, "project_delete"); err != nil {
				s.agentLifecycleLog.Warn("failed to record trajectory capture gap during project deletion",
					"agent_id", agent.ID, "project_id", agent.ProjectID, "error", err)
			}
		}
	}
}

// dispatchAgentDeletions dispatches agent deletion to runtime brokers
// using pre-enumerated agent data. Best-effort: failures are logged.
func (s *Server) dispatchAgentDeletions(ctx context.Context, agents []store.Agent) {
	dispatcher := s.GetDispatcher()
	now := time.Now()
	for i := range agents {
		agent := &agents[i]
		if !agent.DeletedAt.IsZero() {
			continue
		}
		if dispatcher != nil && agent.RuntimeBrokerID != "" {
			// Usually the row is already gone with the project; record the
			// stop intent for any that remains.
			if _, err := s.recordRunIntent(ctx, agent, store.RunIntentStopped); err != nil && !errors.Is(err, store.ErrNotFound) {
				s.agentLifecycleLog.Warn("failed to record run intent during project deletion",
					"agent_id", agent.ID, "error", err)
			}
			if err := dispatcher.DispatchAgentDelete(ctx, agent, true, true, false, now); err != nil {
				if refusal, refused := placementRefusalOf(err); refused {
					// Nothing was sent: the agent's saved placement is
					// inconsistent. Its workload stays running on the
					// Runtime Broker with no agent record left.
					s.logProjectDeletePlacementRefusal(agent, refusal.Code)
				} else {
					s.agentLifecycleLog.Warn("failed to dispatch agent delete during project deletion",
						"agent_id", agent.ID, "broker", agent.RuntimeBrokerID, "error", err)
				}
			}
		} else if dispatcher != nil && agent.IsPinned() {
			// A pinned agent with no Runtime Broker assigned: its saved
			// placement is inconsistent (requirePinnedPlacement answers
			// runtime_target_pin_stale), so nothing is dispatched, and
			// any workload it has on the Runtime Broker it is pinned to
			// is left running with no agent record.
			s.logProjectDeletePlacementRefusal(agent, ErrCodeRuntimeTargetPinStale)
		}
		s.events.PublishAgentDeleted(ctx, agent.ID, agent.ProjectID)
	}
}

// logProjectDeletePlacementRefusal logs, at error, a project delete's agent
// that was not deleted on any Runtime Broker because its saved placement is
// inconsistent (code is the placement refusal's): the agent, its Runtime
// Broker and its pin, so an operator can remove the workload by hand.
func (s *Server) logProjectDeletePlacementRefusal(agent *store.Agent, code string) {
	s.agentLifecycleLog.Error("project deletion: agent delete refused for an inconsistent placement; its workload is left running on the Runtime Broker",
		"agent_id", agent.ID, "agent", agent.Slug, "project_id", agent.ProjectID, "code", code,
		"broker", agent.RuntimeBrokerID, "pinned_runtime_broker_id", agent.PinnedRuntimeBrokerID,
		"pinned_runtime_target_id", agent.PinnedRuntimeTargetID)
}

// deleteStorageFiles deletes external storage files for templates and
// harness configs using pre-enumerated data. Best-effort: failures are logged.
func (s *Server) deleteStorageFiles(ctx context.Context, projectID string, templates []store.Template, harnesses []store.HarnessConfig) {
	stor := s.GetStorage()
	if stor == nil {
		return
	}
	for i := range templates {
		tmpl := &templates[i]
		if tmpl.StoragePath != "" {
			if err := s.deleteTemplateStorage(ctx, stor, tmpl); err != nil {
				s.projectsLogger().Warn("failed to delete template storage files",
					"project_id", projectID, "template", tmpl.ID, "path", tmpl.StoragePath, "error", err)
			}
		}
	}
	for i := range harnesses {
		hc := &harnesses[i]
		if hc.StoragePath != "" {
			if err := s.deleteHarnessConfigStorage(ctx, stor, hc); err != nil {
				s.projectsLogger().Warn("failed to delete harness config storage files",
					"project_id", projectID, "harnessConfig", hc.ID, "path", hc.StoragePath, "error", err)
			}
		}
	}
}

// cleanupBrokerProjectDirectoriesFromInputs notifies provider brokers to
// remove local project directories using pre-enumerated provider data. It
// reports whether one or more brokers answered 409 Conflict (kept directory).
func (s *Server) cleanupBrokerProjectDirectoriesFromInputs(ctx context.Context, project *store.Project, providers []store.ProjectProvider) bool {
	if project.Slug == "" || len(providers) == 0 {
		return false
	}

	var client RuntimeBrokerClient
	if disp := s.GetDispatcher(); disp != nil {
		if httpDisp, ok := disp.(*HTTPAgentDispatcher); ok {
			client = httpDisp.GetClient()
		}
	}
	if client == nil {
		return false
	}

	kept := false
	for _, provider := range providers {
		if s.isEmbeddedBroker(provider.BrokerID) {
			continue
		}
		if !brokerUsesSlugProjectDir(project, provider) {
			continue
		}
		broker, err := s.store.GetRuntimeBroker(ctx, provider.BrokerID)
		if err != nil {
			s.projectsLogger().Warn("failed to get broker for project cleanup",
				"project_id", project.ID, "broker", provider.BrokerID, "error", err)
			continue
		}
		if err := client.CleanupProject(ctx, provider.BrokerID, broker.Endpoint, project.Slug, project.ID); err != nil {
			if isBrokerStatus(err, http.StatusConflict) {
				// The broker kept its project directory: it still has
				// agents of the project (a forced delete), or another
				// Runtime Broker instance of its host does. That is the
				// outcome, not a failure: the delete has committed and
				// stands.
				kept = true
				s.projectsLogger().Info("project directory kept on broker",
					"project_id", project.ID, "slug", project.Slug, "broker", provider.BrokerID)
				s.auditStorage(ctx, s.projectsLogger(), project.ID, "", []projectfs.Deletion{{
					Tree: projectfs.TreeProjectDir, Path: "projects/" + project.Slug, Outcome: projectfs.OutcomeKept,
					Reason: brokerProjectDirKeptReason(provider.BrokerID),
				}})
				continue
			}
			s.projectsLogger().Warn("failed to cleanup project on broker",
				"project_id", project.ID, "slug", project.Slug,
				"broker", provider.BrokerID, "endpoint", broker.Endpoint, "error", err)
		}
	}
	return kept
}

// brokerProjectDirKeptReason is the audit reason of a broker project
// directory the broker kept (it answered the cleanup with 409).
func brokerProjectDirKeptReason(brokerID string) string {
	return "kept on Runtime Broker " + brokerID + ": it still has agents of the project, or another instance of its host does"
}

// brokerUsesSlugProjectDir reports whether provider's broker keeps project
// in its conventional ~/.scion/projects/<slug> directory, so that the
// broker's project cleanup (which removes that directory and releases the
// project's shared-dir claims) applies to it. That holds for hub-managed projects (no
// git remote, or a shared-workspace git project) on every provider, and for
// any other git project on a provider with no registered local path: the
// hub then dispatches by slug (projectDispatchInfo.projectSlug in
// httpdispatcher.go) and the broker resolves that directory
// (pkg/runtimebroker: createAgent in handlers.go and buildStartContext in
// start_context.go). A git project linked at a local path on the broker is
// left alone there.
func brokerUsesSlugProjectDir(project *store.Project, provider store.ProjectProvider) bool {
	return project.GitRemote == "" || project.IsSharedWorkspace() || provider.LocalPath == ""
}

// embeddedBrokerUsesSlugProjectDir reports whether the embedded broker is
// one of providers and keeps project in ~/.scion/projects/<slug>
// (brokerUsesSlugProjectDir).
func (s *Server) embeddedBrokerUsesSlugProjectDir(project *store.Project, providers []store.ProjectProvider) bool {
	for _, provider := range providers {
		if s.isEmbeddedBroker(provider.BrokerID) && brokerUsesSlugProjectDir(project, provider) {
			return true
		}
	}
	return false
}

// NOTE: deleteProjectAgents was replaced by dispatchAgentDeletions in RS3 R1,
// which uses pre-enumerated agent data and runs only after full authorization.

// NOTE: deleteProjectTemplates was removed in RS3 R1. Template DB records
// are now cascade-deleted transactionally by ProjectDeletionService.
// Storage files are cleaned up by deleteStorageFiles using pre-enumerated data.

// warnManagedGCPServiceAccounts logs a warning for any hub-minted GCP service
// accounts that will be retained in GCP when a project is deleted.
func (s *Server) warnManagedGCPServiceAccounts(ctx context.Context, projectID string) {
	managed := true
	sas, err := s.store.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
		Scope:   store.ScopeProject,
		ScopeID: projectID,
		Managed: &managed,
	})
	if err != nil {
		s.projectsLogger().Warn("failed to list managed GCP SAs for project deletion warning",
			"project_id", projectID, "error", err)
		return
	}
	for _, sa := range sas {
		s.projectsLogger().Warn("project deletion: managed GCP service account retained in GCP — manual cleanup may be required",
			"project_id", projectID, "sa_email", sa.Email, "sa_id", sa.ID, "project_id", sa.ProjectID)
	}
}

// NOTE: deleteProjectHarnessConfigs was removed in RS3 R1. Harness config DB
// records are now cascade-deleted transactionally by ProjectDeletionService.
// Storage files are cleaned up by deleteStorageFiles using pre-enumerated data.

// NOTE: deleteProjectTemplateStorageFiles, deleteProjectHarnessConfigStorageFiles,
// and cleanupBrokerProjectDirectories were refactored in RS3 R1 into
// preEnumerateDeletionEffects + executePostDeletionEffects to ensure no
// destructive external effects execute before complete authorization.
