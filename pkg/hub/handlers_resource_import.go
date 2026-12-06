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
	"net/http"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ImportTemplatesRequest is the request body for direct template import.
// Exactly one of SourceURL or WorkspacePath should be provided.
type ImportTemplatesRequest struct {
	SourceURL     string   `json:"sourceUrl"`
	WorkspacePath string   `json:"workspacePath"`
	Names         []string `json:"names,omitempty"`
}

// ImportFailure pairs a resource name with the reason it failed to import.
type ImportFailure struct {
	Name   string `json:"name"`
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason"`
}

// allFailuresHaveCode reports whether failures is non-empty and every entry
// carries the given error code.
func allFailuresHaveCode(failures []ImportFailure, code string) bool {
	if len(failures) == 0 {
		return false
	}
	for _, f := range failures {
		if f.Code != code {
			return false
		}
	}
	return true
}

// ReimportStatusNotRefreshed is returned in ImportTemplatesResponse.Status
// (and ResourceImportEvent.Status on the NDJSON done event) when a transient
// rate limit prevents refreshing a template and its prior commit is kept.
const ReimportStatusNotRefreshed = "not_refreshed"

// ImportTemplatesResponse is returned after a direct template import completes.
type ImportTemplatesResponse struct {
	Templates         []string        `json:"templates"`
	Count             int             `json:"count"`
	Failed            []ImportFailure `json:"failed,omitempty"`
	Status            string          `json:"status,omitempty"`
	Reason            string          `json:"reason,omitempty"`
	KeptCommit        string          `json:"keptCommit,omitempty"`
	RetryAfterSeconds int64           `json:"retryAfterSeconds,omitempty"`
}

// handleProjectImportTemplates imports templates directly from a remote URL into
// the project's template store without spawning a bootstrap container agent.
func (s *Server) handleProjectImportTemplates(w http.ResponseWriter, r *http.Request, projectID string) {
	s.handleProjectImportResources(w, r, projectID, projectImportOptions{
		kind:                    s.templateImportKind(),
		authzResourceType:       "template",
		scope:                   store.TemplateScopeProject,
		defaultWorkspacePath:    "/.scion/templates",
		storageLabel:            "Template",
		validationFailurePrefix: "config validation failed: ",
		response: func(imported []string, failures []ImportFailure) any {
			return ImportTemplatesResponse{Templates: imported, Count: len(imported), Failed: failures}
		},
	})
}

// ImportHarnessConfigsRequest is the request body for direct harness-config import.
// Exactly one of SourceURL or WorkspacePath should be provided.
type ImportHarnessConfigsRequest struct {
	SourceURL     string   `json:"sourceUrl"`
	WorkspacePath string   `json:"workspacePath"`
	Names         []string `json:"names,omitempty"`
}

// ImportHarnessConfigsResponse is returned after a direct harness-config import completes.
type ImportHarnessConfigsResponse struct {
	HarnessConfigs []string        `json:"harnessConfigs"`
	Count          int             `json:"count"`
	Failed         []ImportFailure `json:"failed,omitempty"`
}

// handleProjectImportHarnessConfigs imports harness-configs directly from a
// remote URL or workspace path into the project's harness-config store.
func (s *Server) handleProjectImportHarnessConfigs(w http.ResponseWriter, r *http.Request, projectID string) {
	s.handleProjectImportResources(w, r, projectID, projectImportOptions{
		kind:                    s.harnessConfigImportKind(),
		authzResourceType:       "harness_config",
		scope:                   store.HarnessConfigScopeProject,
		defaultWorkspacePath:    "/.scion/harness-configs",
		storageLabel:            "Harness-config",
		validationFailurePrefix: "config.yaml validation failed: ",
		response: func(imported []string, failures []ImportFailure) any {
			return ImportHarnessConfigsResponse{HarnessConfigs: imported, Count: len(imported), Failed: failures}
		},
	})
}

type projectImportRequest struct {
	SourceURL     string   `json:"sourceUrl"`
	WorkspacePath string   `json:"workspacePath"`
	Names         []string `json:"names,omitempty"`
}

type projectImportOptions struct {
	kind                    resourceImportKind
	authzResourceType       string
	scope                   string
	defaultWorkspacePath    string
	storageLabel            string
	validationFailurePrefix string
	response                func([]string, []ImportFailure) any
}

func (s *Server) handleProjectImportResources(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	options projectImportOptions,
) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()
	if !s.authorizeProjectImport(ctx, w, projectID, options.kind.noun, options.authzResourceType) {
		return
	}

	var req projectImportRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid request body", nil)
		return
	}

	if req.SourceURL == "" && req.WorkspacePath == "" {
		req.WorkspacePath = options.defaultWorkspacePath
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if err == store.ErrNotFound {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	if s.GetStorage() == nil {
		writeError(w, http.StatusServiceUnavailable, "storage_unavailable", options.storageLabel+" storage is not configured", nil)
		return
	}

	if req.WorkspacePath == "" && s.refuseImportSource(w, config.NormalizeTemplateSourceURL(req.SourceURL)) {
		return
	}

	// Agents can only create new project templates; existing templates and
	// bundled harness-configs are refused without writing.
	if options.authzResourceType == "template" && GetAgentIdentityFromContext(ctx) != nil {
		options.kind.createOnly = true
	}

	run := func(progress importProgressFunc) ([]string, error) {
		if req.WorkspacePath != "" {
			return s.importFromWorkspace(ctx, project, req.WorkspacePath, options.scope, options.kind, progress, req.Names)
		}
		sourceURL := config.NormalizeTemplateSourceURL(req.SourceURL)
		return s.importFromRemote(ctx, projectID, sourceURL, options.scope, options.kind, progress, req.Names)
	}

	if importAcceptsNDJSON(r) {
		s.streamImport(w, run)
		return
	}

	var failures []ImportFailure
	imported, err := run(failureCollector(&failures))
	if err != nil {
		if writeWorkspaceStorageUnavailable(w, err) {
			return
		}
		if writeImportContentRefusal(w, err) {
			return
		}
		if writeImportRateLimitError(w, err) {
			return
		}
		if writeImportBusyError(w, err) {
			return
		}
		writeError(w, http.StatusBadRequest, "import_failed", importFetchErrorMessage(err), nil)
		return
	}

	if len(imported) == 0 && len(failures) > 0 {
		reasons := make([]string, len(failures))
		for i, f := range failures {
			reasons[i] = f.Name + ": " + f.Reason
		}
		if allFailuresHaveCode(failures, ErrCodeInvalidAgentConfig) {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeInvalidAgentConfig,
				strings.Join(reasons, "; "), nil)
			return
		}
		if allFailuresHaveCode(failures, ErrCodeAppManaged) {
			writeError(w, http.StatusConflict, ErrCodeAppManaged, strings.Join(reasons, "; "), nil)
			return
		}
		writeError(w, http.StatusBadRequest, "import_failed",
			options.validationFailurePrefix+strings.Join(reasons, "; "), nil)
		return
	}

	writeJSON(w, http.StatusOK, options.response(imported, failures))
}

// ImportResourcesRequest is the body for the unified import endpoint
// (POST /api/v1/resources/import). It imports a single kind of resource from a
// remote source URL into the given scope.
type ImportResourcesRequest struct {
	// Kind is the resource kind: "template" or "harness-config".
	Kind string `json:"kind"`
	// Scope is "global" (hub-level) or "project".
	Scope string `json:"scope"`
	// ScopeID is the project id for project scope; empty for global scope.
	ScopeID string `json:"scopeId"`
	// SourceURL is the remote URL to import from. Workspace-path import is not
	// available on this endpoint (see the per-project endpoints for that).
	SourceURL string `json:"sourceUrl"`
	// Names optionally restricts which discovered resources to import.
	Names []string `json:"names,omitempty"`
}

// ImportResourcesResponse reports the result of a unified import.
type ImportResourcesResponse struct {
	Kind     string          `json:"kind"`
	Imported []string        `json:"imported"`
	Count    int             `json:"count"`
	Failed   []ImportFailure `json:"failed,omitempty"`
}

// userScopeImportResource returns the Resource for a new record of
// authzType ("template" or "harness_config") in the caller's own user
// scope.
func userScopeImportResource(authzType string, userIdent UserIdentity) Resource {
	if authzType == "harness_config" {
		return harnessConfigUserScopeResource(userIdent)
	}
	return templateUserScopeResource(userIdent)
}

// handleResourcesImport handles POST /api/v1/resources/import: a single,
// kind/scope-generic import endpoint sitting over the shared import driver
// (resource_import.go). Global-scope import requires hub-admin; project-scope
// import requires create access in the target project. URL is the only source
// (no workspace mode) — matching the hub-level import design.
func (s *Server) handleResourcesImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	var req ImportResourcesRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request body", nil)
		return
	}

	// Resolve the kind knobs and the authz resource type for the kind.
	var kind resourceImportKind
	var authzType string
	switch storage.ResourceKind(req.Kind) {
	case storage.ResourceKindTemplate:
		kind = s.templateImportKind()
		authzType = "template"
	case storage.ResourceKindHarnessConfig:
		kind = s.harnessConfigImportKind()
		authzType = "harness_config"
	default:
		writeError(w, http.StatusBadRequest, "invalid_request",
			"kind must be 'template' or 'harness-config'", nil)
		return
	}

	if req.SourceURL == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "sourceUrl is required", nil)
		return
	}

	if s.GetStorage() == nil {
		writeError(w, http.StatusServiceUnavailable, "storage_unavailable",
			"Resource storage is not configured", nil)
		return
	}

	sourceURL := config.NormalizeTemplateSourceURL(req.SourceURL)

	// Resolve scope-specific authz and bind the import call. All pre-flight
	// checks (authz, project existence) run here, before any response is
	// committed, so they can still return proper HTTP status codes even on the
	// streaming path.
	var projectID, scope string
	switch req.Scope {
	case "global", "":
		// Global import is hub-admin only. The create check on an ownerless,
		// parentless resource at the hub scope grants only through hub-wide
		// authority, which is exactly the hub-admin gate we want.
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
			return
		}
		decision := s.globalImportDecision(ctx, userIdent, authzType)
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"You don't have permission to import global "+kind.noun, nil)
			return
		}
		projectID, scope = "", "global"

	case "project":
		if req.ScopeID == "" {
			writeError(w, http.StatusBadRequest, "invalid_request",
				"scopeId (project id) is required for project scope", nil)
			return
		}
		if !s.authorizeProjectImport(ctx, w, req.ScopeID, kind.noun, authzType) {
			return
		}
		// Verify project exists before fetching.
		if _, perr := s.store.GetProject(ctx, req.ScopeID); perr != nil {
			if perr == store.ErrNotFound {
				NotFound(w, "Project")
				return
			}
			writeErrorFromErr(w, perr, "")
			return
		}
		projectID, scope = req.ScopeID, "project"

	case "user":
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized",
				"Authentication required", nil)
			return
		}
		if !requireProfileWriter(w, r) {
			return
		}
		// Import creates records in the caller's user scope: a user access
		// token needs the create selector of the kind (template:create or
		// harness_config:create) on a hub boundary.
		if !s.authzService.CheckAccess(ctx, userIdent, userScopeImportResource(authzType, userIdent), ActionCreate).Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"You don't have permission to import "+kind.noun+" into your user scope", nil)
			return
		}
		// projectID carries the user ID here. importFromRemote uses it for:
		// 1. The credential lookup in fetchRemoteForImport, which reads the
		//    user's own GH_ and GITHUB_TOKEN credentials (see importCredential).
		// 2. scopeID in importResourceDirs/Bootstrap — correctly uses the user
		//    ID as the template's scope identifier.
		projectID, scope = userIdent.ID(), "user"

	default:
		writeError(w, http.StatusBadRequest, "invalid_request",
			"scope must be 'global', 'project', or 'user'", nil)
		return
	}

	if s.refuseImportSource(w, sourceURL) {
		return
	}

	if authzType == "template" && scope == store.TemplateScopeProject && GetAgentIdentityFromContext(ctx) != nil {
		kind.createOnly = true
	}

	run := func(progress importProgressFunc) ([]string, error) {
		return s.importFromRemote(ctx, projectID, sourceURL, scope, kind, progress, req.Names)
	}

	if importAcceptsNDJSON(r) {
		s.streamImport(w, run)
		return
	}

	var failures []ImportFailure
	imported, err := run(failureCollector(&failures))
	if err != nil {
		if writeWorkspaceStorageUnavailable(w, err) {
			return
		}
		if writeImportContentRefusal(w, err) {
			return
		}
		if writeImportRateLimitError(w, err) {
			return
		}
		if writeImportBusyError(w, err) {
			return
		}
		writeError(w, http.StatusBadRequest, "import_failed", importFetchErrorMessage(err), nil)
		return
	}

	if len(imported) == 0 && len(failures) > 0 {
		reasons := make([]string, len(failures))
		for i, f := range failures {
			reasons[i] = f.Name + ": " + f.Reason
		}
		if allFailuresHaveCode(failures, ErrCodeInvalidAgentConfig) {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeInvalidAgentConfig,
				strings.Join(reasons, "; "), nil)
			return
		}
		if allFailuresHaveCode(failures, ErrCodeAppManaged) {
			writeError(w, http.StatusConflict, ErrCodeAppManaged, strings.Join(reasons, "; "), nil)
			return
		}
		writeError(w, http.StatusBadRequest, "import_failed",
			"config validation failed: "+strings.Join(reasons, "; "), nil)
		return
	}

	writeJSON(w, http.StatusOK, ImportResourcesResponse{
		Kind:     req.Kind,
		Imported: imported,
		Count:    len(imported),
		Failed:   failures,
	})
}

// failureCollector returns a progress callback that records ImportEventFailed
// events into the provided slice. The caller passes this to the import driver
// instead of nil so that per-resource validation failures are surfaced in the
// non-streaming JSON response.
func failureCollector(failures *[]ImportFailure) importProgressFunc {
	return func(ev ResourceImportEvent) {
		if ev.Type == ImportEventFailed {
			*failures = append(*failures, ImportFailure{Name: ev.Name, Code: ev.Code, Reason: ev.Reason})
		}
	}
}

// importAcceptsNDJSON reports whether the client opted into a streaming
// per-resource progress response via the Accept header.
func importAcceptsNDJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/x-ndjson")
}

// streamImport runs an import that may emit progress events, streaming them to
// the client as newline-delimited JSON (NDJSON). It writes a 200 and the stream
// headers up front, so per-resource and fetch errors are reported as an `error`
// event in-band rather than via HTTP status (the caller must do all pre-flight
// validation/authz before calling this). Events are serialized through a mutex
// so they remain correct once the per-resource loop is parallelized (Phase 4).
func (s *Server) streamImport(w http.ResponseWriter, run func(progress importProgressFunc) ([]string, error)) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming_unsupported", "streaming not supported", nil)
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	var mu sync.Mutex
	enc := json.NewEncoder(w)
	progress := func(ev ResourceImportEvent) {
		mu.Lock()
		defer mu.Unlock()
		_ = enc.Encode(ev) // Encode appends a newline → NDJSON framing.
		flusher.Flush()
	}

	if _, err := run(progress); err != nil {
		// The import failed before reaching the per-resource phase (e.g. fetch
		// failure or nothing found); report it in-band since the status line is
		// already committed.
		progress(importErrorEvent(err))
	}
}

// importErrorEvent builds the in-band error event for a failed streaming
// import. A refused harness-config event also carries the error code of the
// non-streaming answer (422 harness_config_unusable, ptone/scion#4214, or
// 400 hosted_config_refused); its Reason is the same public message
// err.Error() already gave.
func importErrorEvent(err error) ResourceImportEvent {
	var ierr *unusableProvisionerImportError
	if errors.As(err, &ierr) {
		return ResourceImportEvent{Type: ImportEventError, Code: harnessConfigUnusableErrorCode, Reason: ierr.publicMessage()}
	}
	var herr *hostedHarnessConfigImportError
	if errors.As(err, &herr) {
		return ResourceImportEvent{Type: ImportEventError, Code: hostedguard.ErrorCode, Reason: herr.Error()}
	}
	var invalidCfg *invalidAgentConfigError
	if errors.As(err, &invalidCfg) {
		return ResourceImportEvent{Type: ImportEventError, Code: ErrCodeInvalidAgentConfig, Reason: invalidCfg.PublicMessage()}
	}
	var ibe *importFetchBusyError
	if errors.As(err, &ibe) {
		return ResourceImportEvent{
			Type:              ImportEventError,
			Code:              ErrCodeImportFetchBusy,
			Reason:            ibe.Error(),
			RetryAfterSeconds: importFetchBusyRetryAfterSecs(ibe.RetryAfter),
		}
	}
	var ife *importFetchError
	if errors.As(err, &ife) {
		code := ""
		if ife.Kind == githubfetch.KindRateLimited {
			code = "rate_limited"
		}
		return ResourceImportEvent{Type: ImportEventError, Code: code, Reason: ife.Message}
	}
	var rfe *reimportFetchError
	if errors.As(err, &rfe) {
		code := ""
		if rfe.Kind == githubfetch.KindRateLimited {
			code = "rate_limited"
		}
		return ResourceImportEvent{Type: ImportEventError, Code: code, Reason: rfe.Message}
	}
	return ResourceImportEvent{Type: ImportEventError, Reason: err.Error()}
}

// authorizeProjectImport checks that the caller may import resources into the
// given project, mirroring the per-project import handlers. It writes the error
// response and returns false when access is denied.
func (s *Server) authorizeProjectImport(ctx context.Context, w http.ResponseWriter, projectID, noun, authzResourceType string) bool {
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		if authzResourceType == "template" {
			decision := s.projectImportDecision(ctx, agentIdent, projectID, authzResourceType)
			if !decision.Allowed {
				writeError(w, http.StatusForbidden, ErrCodeForbidden, decision.Reason, nil)
				return false
			}
			return true
		}
		if !agentIdent.HasScope(ScopeAgentCreate) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "Missing required scope: project:agent:create", nil)
			return false
		}
		if projectID != agentIdent.ProjectID() {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "Agents can only import "+noun+" within their own project", nil)
			return false
		}
		return true
	}
	if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
		if !s.projectImportDecision(ctx, userIdent, projectID, authzResourceType).Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"You don't have permission to import "+noun+" in this project", nil)
			return false
		}
		return true
	}
	writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
	return false
}

// projectImportDecision decides whether an identity (user or agent) may
// discover or import resources of authzResourceType ("template" or
// "harness_config") into an existing project. Both actions create catalog
// records in the project, so the check is the resource's create permission
// (template.create or harness_config.create) on a collection-level request
// inside that project. Any other resource type is refused.
func (s *Server) projectImportDecision(ctx context.Context, ident Identity, projectID, authzResourceType string) Decision {
	var target Resource
	var permissionID string
	switch authzResourceType {
	case "template":
		target, permissionID = templateScopeResource(store.TemplateScopeProject, projectID), "template.create"
	case "harness_config":
		target, permissionID = harnessConfigScopeResource(store.HarnessConfigScopeProject, projectID), "harness_config.create"
	default:
		return Decision{Allowed: false, Reason: "unsupported import resource type"}
	}
	return s.authzService.CheckAccessWithEvidence(ctx, ident, target, ActionCreate,
		projectCollectionEvidence(permissionID, projectID))
}

// globalImportDecision decides whether a user may discover or import
// resources of authzResourceType ("template" or "harness_config") into the
// global catalog. The check is the resource's global create permission
// (template.create_global or harness_config.create) on a collection-level
// request at the hub scope, so a user access token needs that selector on a
// hub boundary. The target is the global-scope collection resource built by
// templateScopeResource / harnessConfigScopeResource, the same target the
// direct global create routes check. Any other resource type is refused.
func (s *Server) globalImportDecision(ctx context.Context, user UserIdentity, authzResourceType string) Decision {
	var target Resource
	var action Action
	var permissionID string
	switch authzResourceType {
	case "template":
		target = templateScopeResource(store.TemplateScopeGlobal, "")
		action = catalogWriteAction(permissions.ResourceTemplate, store.TemplateScopeGlobal, ActionCreate)
		permissionID = "template.create_global"
	case "harness_config":
		target = harnessConfigScopeResource(store.HarnessConfigScopeGlobal, "")
		action = ActionCreate
		permissionID = "harness_config.create"
	default:
		return Decision{Allowed: false, Reason: "unsupported import resource type"}
	}
	return s.authzService.CheckAccessWithEvidence(ctx, user, target, action,
		hubCollectionEvidence(permissionID))
}

// DiscoverResourcesRequest is the body for discover endpoints. Exactly one of
// SourceURL or WorkspacePath should be provided.
type DiscoverResourcesRequest struct {
	SourceURL     string `json:"sourceUrl"`
	WorkspacePath string `json:"workspacePath"`
}

// DiscoverResourcesResponse lists the resources found at the given source.
type DiscoverResourcesResponse struct {
	Resources []string `json:"resources"`
	Skipped   []string `json:"skipped,omitempty"`
	Count     int      `json:"count"`
}

// handleProjectDiscoverTemplates handles POST /api/v1/projects/{id}/discover-templates:
// discovers templates at a remote URL or workspace path without importing them.
func (s *Server) handleProjectDiscoverTemplates(w http.ResponseWriter, r *http.Request, projectID string) {
	s.handleProjectDiscoverResources(w, r, projectID, s.templateImportKind(), "template", "Template")
}

// handleProjectDiscoverHarnessConfigs handles POST /api/v1/projects/{id}/discover-harness-configs:
// discovers harness-configs at a remote URL or workspace path without importing them.
func (s *Server) handleProjectDiscoverHarnessConfigs(w http.ResponseWriter, r *http.Request, projectID string) {
	s.handleProjectDiscoverResources(w, r, projectID, s.harnessConfigImportKind(), "harness_config", "Harness-config")
}

func (s *Server) handleProjectDiscoverResources(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	kind resourceImportKind,
	authzResourceType string,
	storageLabel string,
) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	if !s.authorizeProjectImport(ctx, w, projectID, kind.noun, authzResourceType) {
		return
	}

	var req DiscoverResourcesRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid request body", nil)
		return
	}

	if req.SourceURL == "" && req.WorkspacePath == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "sourceUrl or workspacePath is required", nil)
		return
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if err == store.ErrNotFound {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	if s.GetStorage() == nil {
		writeError(w, http.StatusServiceUnavailable, "storage_unavailable", storageLabel+" storage is not configured", nil)
		return
	}

	var names, skipped []string
	if req.WorkspacePath != "" {
		names, skipped, err = s.discoverFromWorkspace(ctx, project, req.WorkspacePath, kind)
	} else {
		req.SourceURL = config.NormalizeTemplateSourceURL(req.SourceURL)
		if s.refuseImportSource(w, req.SourceURL) {
			return
		}
		names, skipped, err = s.discoverFromRemote(ctx, store.TemplateScopeProject, projectID, req.SourceURL, kind)
	}
	if err != nil {
		if writeWorkspaceStorageUnavailable(w, err) {
			return
		}
		if writeImportRateLimitError(w, err) {
			return
		}
		if writeImportBusyError(w, err) {
			return
		}
		writeError(w, http.StatusBadRequest, ErrCodeDiscoverFailed, importFetchErrorMessage(err), nil)
		return
	}

	writeJSON(w, http.StatusOK, DiscoverResourcesResponse{
		Resources: names,
		Skipped:   skipped,
		Count:     len(names),
	})
}

// DiscoverResourcesUnifiedRequest is the body for the unified discover endpoint
// (POST /api/v1/resources/discover).
type DiscoverResourcesUnifiedRequest struct {
	Kind      string `json:"kind"`
	Scope     string `json:"scope"`
	ScopeID   string `json:"scopeId"`
	SourceURL string `json:"sourceUrl"`
}

// handleResourcesDiscover handles POST /api/v1/resources/discover: a unified,
// kind/scope-generic discover endpoint that returns discovered resource names
// without importing them.
func (s *Server) handleResourcesDiscover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	var req DiscoverResourcesUnifiedRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "Invalid request body", nil)
		return
	}

	var kind resourceImportKind
	var authzType string
	switch storage.ResourceKind(req.Kind) {
	case storage.ResourceKindTemplate:
		kind = s.templateImportKind()
		authzType = "template"
	case storage.ResourceKindHarnessConfig:
		kind = s.harnessConfigImportKind()
		authzType = "harness_config"
	default:
		writeError(w, http.StatusBadRequest, "invalid_request",
			"kind must be 'template' or 'harness-config'", nil)
		return
	}

	if req.SourceURL == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "sourceUrl is required", nil)
		return
	}

	if s.GetStorage() == nil {
		writeError(w, http.StatusServiceUnavailable, "storage_unavailable",
			"Resource storage is not configured", nil)
		return
	}

	sourceURL := config.NormalizeTemplateSourceURL(req.SourceURL)

	var scope, scopeID string
	switch req.Scope {
	case "global", "":
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
			return
		}
		decision := s.globalImportDecision(ctx, userIdent, authzType)
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"You don't have permission to discover global "+kind.noun, nil)
			return
		}
		scope = store.TemplateScopeGlobal

	case "project":
		if req.ScopeID == "" {
			writeError(w, http.StatusBadRequest, "invalid_request",
				"scopeId (project id) is required for project scope", nil)
			return
		}
		if !s.authorizeProjectImport(ctx, w, req.ScopeID, kind.noun, authzType) {
			return
		}
		if _, perr := s.store.GetProject(ctx, req.ScopeID); perr != nil {
			if perr == store.ErrNotFound {
				NotFound(w, "Project")
				return
			}
			writeErrorFromErr(w, perr, "")
			return
		}
		scope, scopeID = store.TemplateScopeProject, req.ScopeID

	case "user":
		userIdent := GetUserIdentityFromContext(ctx)
		if userIdent == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized",
				"Authentication required", nil)
			return
		}
		// Discovery for the caller's user scope needs the create permission
		// of the kind, as import does: a user access token needs
		// template:create or harness_config:create on a hub boundary.
		if !s.authzService.CheckAccess(ctx, userIdent, userScopeImportResource(authzType, userIdent), ActionCreate).Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"You don't have permission to discover "+kind.noun+" for your user scope", nil)
			return
		}
		// Discovery only fetches and walks directories; the fetch uses the
		// caller's own credentials (see importCredential).
		scope, scopeID = store.TemplateScopeUser, userIdent.ID()

	default:
		writeError(w, http.StatusBadRequest, "invalid_request",
			"scope must be 'global', 'project', or 'user'", nil)
		return
	}

	if s.refuseImportSource(w, sourceURL) {
		return
	}

	names, skipped, err := s.discoverFromRemote(ctx, scope, scopeID, sourceURL, kind)
	if err != nil {
		if writeWorkspaceStorageUnavailable(w, err) {
			return
		}
		if writeImportRateLimitError(w, err) {
			return
		}
		if writeImportBusyError(w, err) {
			return
		}
		writeError(w, http.StatusBadRequest, ErrCodeDiscoverFailed, importFetchErrorMessage(err), nil)
		return
	}

	writeJSON(w, http.StatusOK, DiscoverResourcesResponse{
		Resources: names,
		Skipped:   skipped,
		Count:     len(names),
	})
}

// handleMessageChannels handles GET /api/v1/message-channels.
func (s *Server) handleMessageChannels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	type channelInfo struct {
		Name     string `json:"name"`
		Status   string `json:"status"`
		Observer bool   `json:"observer,omitempty"`
	}

	bp := s.GetMessageBrokerProxy()
	if bp == nil {
		writeJSON(w, http.StatusOK, map[string]any{"channels": []channelInfo{}})
		return
	}

	channels := bp.ListChannels()
	result := make([]channelInfo, 0, len(channels))
	for _, ch := range channels {
		result = append(result, channelInfo{
			Name:     ch.Name,
			Status:   "registered",
			Observer: ch.Observer,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{"channels": result})
}
